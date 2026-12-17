package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/stackrox/kind-ocp/internal/layers/machineconfig"
	"github.com/stackrox/kind-ocp/internal/layers/monitoring/monitoringpins"
	"github.com/stackrox/kind-ocp/internal/layers/olm"
	"github.com/stackrox/kind-ocp/internal/layers/routeshim"
	"github.com/stackrox/kind-ocp/internal/layers/sccadmission"
	"github.com/stackrox/kind-ocp/internal/layers/serviceca"
	"github.com/stackrox/kind-ocp/internal/payload"
	"github.com/stackrox/kind-ocp/internal/verify/compliance"
	"github.com/stackrox/kind-ocp/internal/verify/stackrox"
)

// The digest-existence gate (review P1-1): every registry image
// digest pinned under internal/ must resolve, by digest, against its
// registry in the same run — a pin whose bytes are gone is not a
// staleness signal but breakage: every create using it fails at
// rollout, exactly the way the origin CI tag garbage-collections of
// 2026-12 killed creates between daily runs. The states are distinct:
//
//   - resolvable: the registry serves a manifest for the digest (200,
//     proven a manifest or manifest index — a registry can answer 200
//     with an error document, and that is unknown, not existence);
//   - missing: the registry answers 404 / manifest unknown;
//   - not-anonymously-pullable: 401/403 even after the anonymous
//     token handshake — the token grants no pull action, and kind
//     nodes pull anonymously, so the pin fails every create anyway;
//   - unknown: the registry could not be consulted (network, 5xx,
//     429) — advisory, like every other unknown.
//
// Missing and not-anonymously-pullable fail the run (main.go's
// fail-loud pass); drift and unknown stay advisory.
//
// Boundary: the gate covers the digest references internal/ deploys
// or derives provenance from. The tag-provenance manifest-list
// digest that remains (the kube-rbac-proxy sidecar's
// KubeRbacProxyImageListDigest) stays on the advisory same-tag
// check's path — it records where a tag's content came from, nothing
// pulls it, and its death is already reported as drift when the tag
// is re-published.
//
// Every ref is validated before any request is issued: a malformed
// pin, or a pin on a registry outside the table below, is a broken
// repo-side pin and fails the run before the network is touched — the
// same refusal discipline the other registry reads hold.

// pinnedImage is one digest-pinned image reference the gate resolves:
// where the pin lives (for the failure message) and the reference
// itself.
type pinnedImage struct {
	what string // the layer and constant that hold the pin
	ref  string // the digest-pinned image reference
}

// existenceTargets is every digest-pinned registry image under
// internal/, read from the code that enforces each pin — the single
// source, so a new pin lands here only by editing the enforcing
// constant's package into this table.
func existenceTargets() []pinnedImage {
	targets := []pinnedImage{
		{what: "internal/payload (TrackedPayload)", ref: payload.TrackedPayload},
		{what: "internal/layers/serviceca (OperatorImage)", ref: serviceca.OperatorImage},
		{what: "internal/layers/machineconfig (OperatorImage)", ref: machineconfig.OperatorImage},
		{what: "internal/layers/machineconfig (KubeRbacProxyImage)", ref: machineconfig.KubeRbacProxyImage},
		{what: "internal/layers/olm (DefaultConfigmapRegistryImage)", ref: olm.DefaultConfigmapRegistryImage},
		{what: "internal/layers/monitoring (BundleImage)", ref: monitoringpins.BundleImage},
		{what: "internal/layers/monitoring (CatalogServerImage)", ref: monitoringpins.CatalogServerImage},
		{what: "internal/layers/monitoring (PrometheusImage)", ref: monitoringpins.PrometheusImage},
		{what: "internal/layers/monitoring (BuilderImage)", ref: monitoringpins.BuilderImage},
		{what: "internal/layers/sccadmission (DefaultBuilderImage)", ref: sccadmission.DefaultBuilderImage},
		{what: "internal/layers/routeshim (DefaultBuilderImage)", ref: routeshim.DefaultBuilderImage},
		{what: "internal/verify/compliance (DefaultCatalogServerImage)", ref: compliance.DefaultCatalogServerImage},
		{what: "internal/verify/compliance (BundleImage)", ref: compliance.BundleImage},
		{what: "internal/verify/stackrox (MainImage)", ref: stackrox.MainImage},
		{what: "internal/verify/stackrox (CentralDBImage)", ref: stackrox.CentralDBImage},
	}
	for _, pin := range monitoringpins.ImagePins {
		targets = append(targets, pinnedImage{what: "internal/layers/monitoring (ImagePins)", ref: pin.DigestRef()})
	}
	for _, pin := range compliance.ImagePins {
		targets = append(targets, pinnedImage{what: "internal/verify/compliance (ImagePins)", ref: pin.DigestRef()})
	}
	return targets
}

// imageRegistry is one registry a pinned image can live on: the API
// host the manifest read goes to, and the anonymous token handshake
// its 401 challenges resolve through. The hosts are the three
// registries internal/ pins carry today; a pin naming any other host
// is a source-policy change the URL builder refuses.
type imageRegistry struct {
	api  string       // the https host serving the /v2 registry API
	auth registryAuth // the anonymous token handshake
}

// pinnedImageRegistries maps each pinned reference's host to its
// registry API and handshake. docker.io's API is served on
// registry-1.docker.io and its tokens come from auth.docker.io; the
// other two serve both on their own host. All three endpoints are
// fixed, documented locations — the same discipline the quay
// handshake's constants hold.
var pinnedImageRegistries = map[string]imageRegistry{
	"quay.io":   {api: "https://quay.io", auth: quayRegistryAuth},
	"ghcr.io":   {api: "https://ghcr.io", auth: registryAuth{endpoint: "https://ghcr.io/token", service: "ghcr.io"}},
	"docker.io": {api: "https://registry-1.docker.io", auth: registryAuth{endpoint: "https://auth.docker.io/token", service: "registry.docker.io"}},
}

// existenceHosts lists exactly the hosts the existence gate consults:
// the three registries' API hosts and docker.io's separate token
// endpoint. quay.io and ghcr.io serve their own tokens.
var existenceHosts = []string{"quay.io", "ghcr.io", "registry-1.docker.io", "auth.docker.io"}

// digestResolution is one pinned digest's resolution outcome.
type digestResolution int

const (
	digestResolvable digestResolution = iota
	digestMissing
	digestUnpullable
	digestUnknown
)

// checkImageDigests runs the existence gate over the production pin
// table. It returns an error only for broken repo-side pins; every
// upstream problem classifies the target (unknown is a classification,
// not a failure of the run).
func checkImageDigests(ctx context.Context, c *boundedClient) (result, error) {
	return checkImageDigestsAgainst(ctx, c, existenceTargets())
}

// checkImageDigestsAgainst is checkImageDigests with the target table
// as a parameter, so the tests run the states against small fixture
// tables — the production refs address registry bytes the unit suite
// cannot embed.
func checkImageDigestsAgainst(ctx context.Context, c *boundedClient, targets []pinnedImage) (result, error) {
	if len(targets) == 0 {
		return result{}, fmt.Errorf("the existence gate's target table carries no pins — every registry image digest under internal/ would go unchecked")
	}
	// Every ref is parsed and its URL built before any fetch: a
	// malformed pin fails the run before a request exists to issue.
	type probe struct {
		target      pinnedImage
		manifestURL string
		repository  string
		auth        registryAuth
	}
	probes := make([]probe, 0, len(targets))
	for _, target := range targets {
		manifestURL, repository, reg, err := pinnedDigestURL(target.ref)
		if err != nil {
			return result{}, err
		}
		probes = append(probes, probe{target: target, manifestURL: manifestURL, repository: repository, auth: reg.auth})
	}

	var missing, unpullable, unknowns []driftDetail
	resolved := 0
	for _, p := range probes {
		resolution, reason := resolvePinnedDigest(ctx, c, p.manifestURL, p.repository, p.auth)
		switch resolution {
		case digestResolvable:
			resolved++
		case digestMissing:
			missing = append(missing, driftDetail{kind: driftMissingDigest, text: fmt.Sprintf("%s: %s no longer resolves — the registry answers that the manifest is unknown (404): every create using it fails at rollout", p.target.what, p.target.ref)})
		case digestUnpullable:
			unpullable = append(unpullable, driftDetail{kind: driftUnpullableDigest, text: fmt.Sprintf("%s: %s is not anonymously pullable — the registry refuses the read even with the anonymous token, and kind nodes pull anonymously: every create using it fails at rollout", p.target.what, p.target.ref)})
		case digestUnknown:
			unknowns = append(unknowns, driftDetail{kind: driftUnreachableDigest, text: fmt.Sprintf("%s: %s could not be classified: %s", p.target.what, p.target.ref, reason)})
		}
	}
	total := len(probes)
	switch {
	case len(missing) > 0 || len(unpullable) > 0:
		details := append(append(missing, unpullable...), unknowns...)
		state := stateMissing
		reason := fmt.Sprintf("%d of %d pinned image digests resolve; %d missing, %d not anonymously pullable, %d unknown",
			resolved, total, len(missing), len(unpullable), len(unknowns))
		if len(missing) == 0 {
			state = stateUnpullable
		}
		return result{state: state, reason: reason, details: details}, nil
	case len(unknowns) > 0:
		return result{
			state:   stateUnknown,
			reason:  fmt.Sprintf("%d of %d pinned image digests resolve; %d could not be classified (registry unreachable or serving 5xx)", resolved, total, len(unknowns)),
			details: unknowns,
		}, nil
	}
	return result{
		state:  stateCurrent,
		reason: fmt.Sprintf("all %d pinned image digests resolve at their registry (quay.io, ghcr.io, docker.io), each read anonymously by digest", total),
	}, nil
}

// resolvePinnedDigest classifies one pinned digest against its
// registry: a direct read, then — on a 401/403 challenge — the
// registry's anonymous token handshake and one authorized retry. The
// final status classifies: 200 (proven a manifest) resolvable, 404
// missing, 401/403 after the token not-anonymously-pullable, anything
// else unknown. The reason is only set for the unknown class; the
// failing classes describe themselves in the report detail.
func resolvePinnedDigest(ctx context.Context, c *boundedClient, manifestURL, repository string, auth registryAuth) (digestResolution, string) {
	body, err := c.getWith(ctx, manifestURL, manifestAccept)
	if err == nil {
		if verr := validateRegistryManifest(body); verr != nil {
			return digestUnknown, fmt.Sprintf("the registry's answer is not a manifest: %v", verr)
		}
		return digestResolvable, ""
	}
	body, err = retryWithAnonymousToken(ctx, c, manifestURL, repository, auth, err)
	if err == nil {
		if verr := validateRegistryManifest(body); verr != nil {
			return digestUnknown, fmt.Sprintf("the registry's answer is not a manifest: %v", verr)
		}
		return digestResolvable, ""
	}
	var status *fetchStatusError
	switch {
	case errors.As(err, &status) && status.status == http.StatusNotFound:
		return digestMissing, ""
	case errors.As(err, &status) && (status.status == http.StatusUnauthorized || status.status == http.StatusForbidden):
		// The anonymous token was already tried: what the registry
		// still refuses, anonymous pulls cannot read.
		return digestUnpullable, ""
	default:
		return digestUnknown, err.Error()
	}
}

// retryWithAnonymousToken performs the anonymous handshake and one
// authorized retry when err is a 401/403 challenge; any other error
// returns unchanged (no token is requested for a missing manifest or
// an outage).
func retryWithAnonymousToken(ctx context.Context, c *boundedClient, manifestURL, repository string, auth registryAuth, err error) ([]byte, error) {
	var status *fetchStatusError
	if !errors.As(err, &status) || (status.status != http.StatusUnauthorized && status.status != http.StatusForbidden) {
		return nil, err
	}
	token, terr := registryAnonymousToken(ctx, c, auth, repository)
	if terr != nil {
		// The handshake itself failed: the manifest's pullability is
		// unknown, not refused — the auth endpoint being down must not
		// read as an unpullable pin.
		return nil, terr
	}
	return c.getAuthorized(ctx, manifestURL, manifestAccept, "Bearer "+token)
}

// pinnedDigestURL builds the registry API URL that resolves one
// pinned image reference by digest, plus the repository path the
// token scope names. A reference naming a host outside the registry
// table, a malformed digest, or a path carrying empty, ".", or ".."
// segments is a broken repo-side pin the caller fails the run on.
func pinnedDigestURL(ref string) (manifestURL, repository string, reg imageRegistry, err error) {
	name, digestPart, found := strings.Cut(ref, "@")
	if !found {
		return "", "", reg, fmt.Errorf("the pinned image reference %q carries no @sha256 digest: a malformed pin in the existence gate's table", ref)
	}
	hex, ok := strings.CutPrefix(digestPart, "sha256:")
	if !ok || !digestHex.MatchString(hex) {
		return "", "", reg, fmt.Errorf("the pinned image reference %q carries digest %q, not sha256:<64 hex characters>: a malformed pin in the existence gate's table", ref, digestPart)
	}
	// A tag riding along in the pin is display provenance; the digest
	// addresses the content. Tags only appear after the repository's
	// last path segment, and none of the pinned hosts carries a port.
	if i := strings.LastIndex(name, ":"); i >= 0 && !strings.Contains(name[i:], "/") {
		name = name[:i]
	}
	host, path, ok := strings.Cut(name, "/")
	if !ok {
		return "", "", reg, fmt.Errorf("the pinned image reference %q carries no repository path", ref)
	}
	var known bool
	reg, known = pinnedImageRegistries[host]
	if !known {
		return "", "", reg, fmt.Errorf("the pinned image %q is not on a registry the existence gate reads (quay.io, ghcr.io, docker.io): a pin on another registry is a source-policy change, not a bump", ref)
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", "", reg, fmt.Errorf("the pinned image %q carries the path segment %q: the registry read refuses it", ref, segment)
		}
	}
	return reg.api + "/v2/" + path + "/manifests/sha256:" + hex, path, reg, nil
}
