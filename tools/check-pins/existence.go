package main

import (
	"context"
	"fmt"

	"github.com/stackrox/kind-ocp/internal/digestcheck"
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
// 2026-12 killed creates between daily runs. The states and the
// classification are internal/digestcheck's — the same resolution
// create's preflight runs, so the gate and the probe cannot disagree
// — and this file holds the gate's boundary: which refs the table
// carries, and what each state means for the report.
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
// pin, or a pin on a registry outside the three the resolution reads,
// is a broken repo-side pin and fails the run before the network is
// touched — the same refusal discipline the other registry reads
// hold.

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
		{what: "internal/layers/olm (DefaultOperatorImage)", ref: olm.DefaultOperatorImage},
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

// existenceHosts lists exactly the hosts the existence gate consults:
// the three registries' API hosts and docker.io's separate token
// endpoint. quay.io and ghcr.io serve their own tokens.
var existenceHosts = []string{"quay.io", "ghcr.io", "registry-1.docker.io", "auth.docker.io"}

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
	// Every ref is parsed and its registry checked before any fetch:
	// a malformed pin, or a pin on a registry the resolution holds no
	// handshake constants for, fails the run before a request exists
	// to issue.
	for _, target := range targets {
		_, _, auth, err := digestcheck.PinnedDigestURL(target.ref)
		if err != nil {
			return result{}, err
		}
		if auth == nil {
			return result{}, fmt.Errorf("the pinned image %q is not on a registry the existence gate reads (quay.io, ghcr.io, docker.io): a pin on another registry is a source-policy change, not a bump", target.ref)
		}
	}

	var missing, unpullable, unknowns []driftDetail
	resolved := 0
	for _, target := range targets {
		resolution, reason, err := digestcheck.Resolve(ctx, c, target.ref)
		if err != nil {
			return result{}, err
		}
		switch resolution {
		case digestcheck.Resolvable:
			resolved++
		case digestcheck.Missing:
			missing = append(missing, driftDetail{kind: driftMissingDigest, text: fmt.Sprintf("%s: %s no longer resolves — the registry answers that the manifest is unknown (404): every create using it fails at rollout", target.what, target.ref)})
		case digestcheck.Unpullable:
			unpullable = append(unpullable, driftDetail{kind: driftUnpullableDigest, text: fmt.Sprintf("%s: %s is not anonymously pullable — the registry refuses the read even with the anonymous token, and kind nodes pull anonymously: every create using it fails at rollout", target.what, target.ref)})
		case digestcheck.Unknown:
			unknowns = append(unknowns, driftDetail{kind: driftUnreachableDigest, text: fmt.Sprintf("%s: %s could not be classified: %s", target.what, target.ref, reason)})
		}
	}
	total := len(targets)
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
			reason:  fmt.Sprintf("%d of %d pinned image digests resolve; %d could not be classified (registry unreachable, serving 5xx, or rate-limiting the read)", resolved, total, len(unknowns)),
			details: unknowns,
		}, nil
	}
	return result{
		state:  stateCurrent,
		reason: fmt.Sprintf("all %d pinned image digests resolve at their registry (quay.io, ghcr.io, docker.io), each read anonymously by digest", total),
	}, nil
}
