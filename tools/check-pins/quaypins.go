package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/guzalv/kind-ocp/internal/verify/compliance"
)

// The CO-proof workload image pins source: the quay.io registry API,
// read through the same registry-manifest machinery the OLM checker
// already has — the quay.io-only URL builder, the descriptor
// validation before any digest comparison, and the same Accept set —
// reused, not forked. The signal is same-tag digest change only: the
// pins ride development feeds whose floating tag is :master, and a
// floating development feed has no "newer release" concept — movement
// is the digest change.
//
// One difference from the OLM checker's registry read: the
// redhat-user-workloads namespace serves its manifests only against a
// bearer token, so the checker performs the registry's anonymous
// token handshake when the direct read is refused — fetch a token for
// the repository's pull scope from quay.io's auth endpoint, then
// re-read the manifest with it. The handshake is the one docker and
// crane perform; it carries no credentials (the tool holds none), and
// the token is sent only as the Authorization header of that
// repository's own manifest read, over the same reviewed allowlist
// every other request runs under.
//
// Every pin must be read and proven a manifest or manifest index
// before any digest is compared: one unreadable pin makes the whole
// entry unknown — an incomplete comparison never classifies — and a
// 200 body that is not the tag's record (a registry error page) is
// unknown too, never digest drift.
const (
	// quayAuthService and quayAuthEndpoint are the registry's
	// anonymous token endpoint — the fixed, documented quay.io
	// location the WWW-Authenticate challenge names. The scope is
	// built per repository from the pin being read; quay.io's
	// anonymous endpoint answers one scope per request.
	quayAuthService  = "quay.io"
	quayAuthEndpoint = "https://quay.io/v2/auth"
)

// registryAuth is one registry's anonymous-read shape: the endpoint
// and service name its bearer-token handshake uses. The pinned-image
// existence gate reads three registries through this shape
// (existence.go); the tag reads use the quay entry.
type registryAuth struct {
	endpoint string
	service  string
}

// quayRegistryAuth is quay.io's anonymous handshake.
var quayRegistryAuth = registryAuth{endpoint: quayAuthEndpoint, service: quayAuthService}

// quayPinsHosts lists exactly the hosts the Quay :master check
// consults: the quay.io registry API — both the manifest reads and
// the anonymous auth endpoint its token handshake uses (manifest
// reads do not redirect to the blob CDN, so no *.quay.io entries are
// needed).
var quayPinsHosts = []string{"quay.io"}

// checkQuayPins runs the CO-proof image-pins source check over the
// production pin table. It returns an error only for broken repo-side
// pins, which fail the run before any request is issued; every
// upstream problem is an unknown result.
func checkQuayPins(ctx context.Context, c *boundedClient) (result, error) {
	return checkQuayPinsAgainst(ctx, c, compliance.ImagePins)
}

// checkQuayPinsAgainst is checkQuayPins with the pin table as a
// parameter, so the tests compare against caller-built tables the way
// the OLM checker's tests do — the production pins bind the real
// registry bytes, which the unit suite does not embed.
func checkQuayPinsAgainst(ctx context.Context, c *boundedClient, pins []compliance.ImagePin) (result, error) {
	if len(pins) == 0 {
		return result{}, fmt.Errorf("the ImagePins table carries no pins — the CO proof's rewrite table is empty, and an empty comparison would report a vacuous current")
	}
	// Every pin is validated — and its manifest URL built — before
	// any fetch: a malformed entry is a broken repo-side pin, and the
	// refusal must fail the run before a request exists to issue.
	type readPin struct {
		floating     string
		manifestURL  string
		repository   string
		pinnedDigest string
	}
	toRead := make([]readPin, 0, len(pins))
	for _, pin := range pins {
		name, tag, err := splitFloatingImage(pin.Floating)
		if err != nil {
			return result{}, err
		}
		manifestURL, err := registryManifestURL(name, tag)
		if err != nil {
			return result{}, err
		}
		if !validDescriptorDigest(pin.Digest) {
			return result{}, fmt.Errorf("the pinned image %q carries digest %q, not sha256:<64 hex characters> — a malformed pin in the ImagePins table", pin.Floating, pin.Digest)
		}
		// registryManifestURL has already refused any host but
		// quay.io, so cutting it here yields the repository path the
		// token scope names.
		repository := strings.TrimPrefix(name, "quay.io/")
		toRead = append(toRead, readPin{
			floating:     pin.Floating,
			manifestURL:  manifestURL,
			repository:   repository,
			pinnedDigest: strings.TrimPrefix(pin.Digest, "sha256:"),
		})
	}

	var details []driftDetail
	for _, pin := range toRead {
		manifest, err := fetchQuayManifest(ctx, c, pin.manifestURL, pin.repository)
		if err != nil {
			return unknownResult("reading the pinned %s tag on the registry: %v", pin.floating, err), nil
		}
		if err := validateRegistryManifest(manifest); err != nil {
			return unknownResult("the pinned %s tag's registry record: %v", pin.floating, err), nil
		}
		if got := sha256HexOf(manifest); got != pin.pinnedDigest {
			details = append(details, driftDetail{
				kind: driftSameTagDigest,
				text: fmt.Sprintf("the pinned tag %s now resolves to sha256:%s, not the pinned sha256:%s — the tag was re-published", pin.floating, got, pin.pinnedDigest),
			})
		}
	}

	if len(details) == 0 {
		return result{
			state:  stateCurrent,
			reason: fmt.Sprintf("all %d pinned :master tags' manifests on the registry still hash to their pinned digests (each read through the registry's anonymous token)", len(toRead)),
		}, nil
	}
	return result{state: stateDrifted, details: details}, nil
}

// fetchQuayManifest reads one manifest from quay.io, performing the
// registry's anonymous bearer handshake when the direct read is
// refused: a 401 is the challenge, and the retry carries the token
// obtained for that repository's pull scope.
func fetchQuayManifest(ctx context.Context, c *boundedClient, manifestURL, repository string) ([]byte, error) {
	body, err := c.getWith(ctx, manifestURL, manifestAccept)
	if err == nil {
		return body, nil
	}
	var status *fetchStatusError
	if !errors.As(err, &status) || status.status != http.StatusUnauthorized {
		return nil, err
	}
	token, err := quayAnonymousToken(ctx, c, repository)
	if err != nil {
		return nil, err
	}
	return c.getAuthorized(ctx, manifestURL, manifestAccept, "Bearer "+token)
}

// quayAnonymousToken obtains one anonymous read token for a
// repository's pull scope from the registry's auth endpoint — no
// credentials, the handshake docker and crane perform. The token
// value crosses only into the Authorization header of the retry; it
// is never quoted in a diagnostic.
func quayAnonymousToken(ctx context.Context, c *boundedClient, repository string) (string, error) {
	return registryAnonymousToken(ctx, c, quayRegistryAuth, repository)
}

// registryAnonymousToken is quayAnonymousToken over any registry the
// pinned-image table names: one anonymous pull-scoped token from the
// registry's fixed token endpoint. The endpoint is a reviewed
// constant per registry, not read from a WWW-Authenticate challenge —
// the same fixed-endpoint discipline the quay handshake holds.
func registryAnonymousToken(ctx context.Context, c *boundedClient, auth registryAuth, repository string) (string, error) {
	body, err := c.get(ctx, anonymousTokenURL(auth, repository))
	if err != nil {
		return "", fmt.Errorf("obtaining the registry's anonymous read token: %w", err)
	}
	var token struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &token); err != nil || token.Token == "" {
		return "", errors.New("the registry's auth endpoint did not answer a usable token")
	}
	return token.Token, nil
}

// anonymousTokenURL renders the anonymous token request URL for one
// registry and repository.
func anonymousTokenURL(auth registryAuth, repository string) string {
	q := url.Values{
		"service": {auth.service},
		"scope":   {"repository:" + repository + ":pull"},
	}
	return auth.endpoint + "?" + q.Encode()
}

// quayTokenURL renders the anonymous token request URL for one
// repository — the checker's and the tests' one spelling of it, so a
// fixture can never drift from the handshake.
func quayTokenURL(repository string) string {
	return anonymousTokenURL(quayRegistryAuth, repository)
}

// splitFloatingImage splits a floating name:tag reference into its
// name and tag — the reference shape the ImagePins table's Floating
// entries carry. The tag is validated with the same rule
// splitPinnedImage applies, so it cannot smuggle path or query
// material into a URL. The name's host is not validated here: the
// registry URL builder applies its own quay.io-only rule, which is
// where a port-carrying or foreign name is refused.
func splitFloatingImage(ref string) (name, tag string, err error) {
	i := strings.LastIndex(ref, ":")
	if i < 0 {
		return "", "", fmt.Errorf("the pinned floating reference %q carries no :<tag>", ref)
	}
	name, tag = ref[:i], ref[i+1:]
	if name == "" || tag == "" {
		return "", "", fmt.Errorf("the pinned floating reference %q carries an empty name or tag", ref)
	}
	if !pinnedTagPattern.MatchString(tag) {
		return "", "", fmt.Errorf("the pinned floating reference %q carries tag %q, not a well-formed image tag", ref, tag)
	}
	return name, tag, nil
}

// quayImagePin is one digest-pinned image tag a layer check re-reads
// on quay.io — the shape every layer checker's image half drives, the
// service-ca and machine-config checks alike.
type quayImagePin struct {
	// repo is the registry repository (for example
	// "openshift/origin-machine-config-operator").
	repo string
	// tag is the pinned tag the digests were read from.
	tag string
	// list is the tag's recorded manifest-list digest (provenance).
	list string
	// platform is the pinned linux/amd64 platform-manifest digest the
	// layer deploys.
	platform string
	// what names the image in drift messages.
	what string
	// commitBound marks the pair whose tag is bound to the operator
	// commit's release line (origin CI tags are not commit-mapped, so
	// a re-publish means re-probe and re-pin together); an upstream
	// release tag (the brancz sidecar) is re-pinned on its own
	// cadence.
	commitBound bool
}

// quayImageManifestList is the subset of a tag's manifest list the
// image check reads: the per-platform entries.
type quayImageManifestList struct {
	Manifests []struct {
		Digest   string `json:"digest"`
		Platform struct {
			Architecture string `json:"architecture"`
			OS           string `json:"os"`
		} `json:"platform"`
	} `json:"manifests"`
}

// checkQuayImagePin re-reads one pinned image tag on quay.io and
// compares both recorded digests: the manifest list's own digest and
// the linux/amd64 platform manifest's digest — the one the layer
// deploys, because the images are amd64-only and a manifest-list
// digest whose platforms do not include the node's is refused at pull
// time. The caller keeps the component-specific re-pin path through
// the pin's what and commitBound fields.
func checkQuayImagePin(ctx context.Context, c *boundedClient, pin quayImagePin) (*driftDetail, error) {
	manifestURL := "https://quay.io/v2/" + pin.repo + "/manifests/" + pin.tag
	body, err := fetchQuayManifest(ctx, c, manifestURL, pin.repo)
	if err != nil {
		return nil, fmt.Errorf("reading the pinned %s tag of the %s on the registry: %v", pin.tag, pin.what, err)
	}
	if err := validateRegistryManifest(body); err != nil {
		return nil, fmt.Errorf("the pinned %s tag's registry record (%s): %v", pin.tag, pin.what, err)
	}
	var problems []string
	if got := "sha256:" + sha256HexOf(body); got != pin.list {
		problems = append(problems, fmt.Sprintf("the tag's manifest list now hashes to %s, not the pinned %s", abbrev(got), abbrev(pin.list)))
	}
	var list quayImageManifestList
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("the pinned %s tag's manifest list (%s) does not parse: %v", pin.tag, pin.what, err)
	}
	wantPlatform := strings.TrimPrefix(pin.platform, "quay.io/"+pin.repo+"@")
	found := false
	for _, m := range list.Manifests {
		if m.Platform.OS != "linux" || m.Platform.Architecture != "amd64" {
			continue
		}
		found = true
		if m.Digest != wantPlatform {
			problems = append(problems, fmt.Sprintf("the tag's linux/amd64 platform manifest is now %s, not the pinned %s the layer deploys", abbrev(m.Digest), abbrev(wantPlatform)))
		}
	}
	if !found {
		problems = append(problems, "the tag's manifest list carries no linux/amd64 platform manifest — the pinned platform digest no longer resolves inside it")
	}
	if len(problems) == 0 {
		return nil, nil
	}
	fix := "re-pin the sidecar from the upstream release line and re-scan its executable per the §14 procedure"
	if pin.commitBound {
		fix = "the tag is not commit-mapped (origin CI tags), so re-probe both digests and re-pin together with the operator commit"
	}
	return &driftDetail{
		kind: driftSameTagDigest,
		text: fmt.Sprintf("the %s's pinned tag %s was re-published: %s — %s", pin.what, pin.tag, strings.Join(problems, "; "), fix),
	}, nil
}
