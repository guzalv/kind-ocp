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
// crane perform; it carries no credentials (the tool holds none — the
// parallel of tools/pin-compliance-catalog's crane, which runs under
// an explicitly empty credential environment and still obtains and
// sends anonymous tokens), and the token is sent only as the
// Authorization header of that repository's own manifest read, over
// the same reviewed allowlist every other request runs under.
//
// Every pin must be read and proven a manifest or manifest index
// before any digest is compared: one unreadable pin makes the whole
// entry unknown — an incomplete comparison never classifies (the
// openshift/api doctrine) — and a 200 body that is not the tag's
// record (a registry error page) is unknown too, never digest drift.
// The per-pin drift lines mirror the OLM checker's per-asset drift.
const (
	// quayAuthService and quayAuthEndpoint are the registry's
	// anonymous token endpoint — the fixed, documented quay.io
	// location the WWW-Authenticate challenge names. The scope is
	// built per repository from the pin being read; quay.io's
	// anonymous endpoint answers one scope per request.
	quayAuthService  = "quay.io"
	quayAuthEndpoint = "https://quay.io/v2/auth"
)

// quayPinsHosts lists exactly the hosts the Quay :master check
// consults: the quay.io registry API — both the manifest reads and
// the anonymous auth endpoint its token handshake uses (manifest
// reads do not redirect to the blob CDN, so no *.quay.io entries are
// needed). The driver builds the checker's bounded client over this
// allowlist.
var quayPinsHosts = []string{"quay.io"}

// checkQuayPins runs the CO-proof image-pins source check over the
// production pin table. It returns an error only for broken repo-side
// pins — an ImagePins table that is empty, or an entry whose floating
// reference or digest does not parse — which fail the run before any
// request is issued; every upstream problem is an unknown result.
func checkQuayPins(ctx context.Context, c *boundedClient) (result, error) {
	return checkQuayPinsAgainst(ctx, c, compliance.ImagePins)
}

// checkQuayPinsAgainst is checkQuayPins with the pin table as a
// parameter, so the tests compare against caller-built tables the way
// the OLM checker's tests do — the production pins bind the real
// registry bytes (four live manifests), which the unit suite does not
// embed; the current path is covered per-checker against synthetic
// pins whose digests the synthetic manifests hash to.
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
// obtained for that repository's pull scope. A read refused after the
// handshake is the error the caller classifies as unknown — a
// rate-limited or flapping auth service is an outage, never drift.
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
// is never quoted in a diagnostic, and every failure is a fixed
// reason (the parser's own diagnostic would quote upstream bytes).
func quayAnonymousToken(ctx context.Context, c *boundedClient, repository string) (string, error) {
	body, err := c.get(ctx, quayTokenURL(repository))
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

// quayTokenURL renders the anonymous token request URL for one
// repository — the checker's and the tests' one spelling of it, so a
// fixture can never drift from the handshake.
func quayTokenURL(repository string) string {
	q := url.Values{
		"service": {quayAuthService},
		"scope":   {"repository:" + repository + ":pull"},
	}
	return quayAuthEndpoint + "?" + q.Encode()
}

// splitFloatingImage splits a floating name:tag reference into its
// name and tag — the reference shape the ImagePins table's Floating
// entries carry (no digest; the digest is the table's other field).
// The tag is validated with the same rule splitPinnedImage applies,
// so it cannot smuggle path or query material into a URL. The name's
// host is not validated here: the registry URL builder applies its
// own quay.io-only rule, which is where a port-carrying or foreign
// name is refused.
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
