package main

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/guzalv/kind-ocp/config"
	"github.com/guzalv/kind-ocp/examples/stackrox/chartpins"
	"github.com/guzalv/kind-ocp/internal/layers/olm"
	"github.com/guzalv/kind-ocp/internal/layers/openshiftapicrds"
	"github.com/guzalv/kind-ocp/internal/layers/platformobjects"
	"github.com/guzalv/kind-ocp/internal/layers/sccadmission"
	"github.com/guzalv/kind-ocp/internal/verify/compliance"
)

// state is one inventory entry's outcome against its upstream.
type state int

const (
	// stateCurrent: the upstream matches the pin.
	stateCurrent state = iota
	// stateDrifted: the upstream moved (any drift kind).
	stateDrifted
	// stateUnknown: the source could not be checked — an outage with
	// the reason, or the checker not implemented yet.
	stateUnknown
	// stateExcluded: no reviewed source policy; the entry carries the
	// recorded reason instead of a checker.
	stateExcluded
)

// driftKind labels what moved, keeping same-tag digest changes
// separate from newer releases wherever both can occur.
type driftKind string

const (
	// driftSameTagDigest: the pinned tag or version now resolves to
	// different bytes (a registry or release-asset re-publish).
	driftSameTagDigest driftKind = "same-tag digest change"
	// driftNewerRelease: a newer upstream release exists.
	driftNewerRelease driftKind = "newer release"
	// driftContent: the consumed upstream content itself changed (the
	// openshift/api CRDs, the platform-objects managed content).
	driftContent driftKind = "content change"
)

// driftDetail is one drift line: its kind and its specifics.
type driftDetail struct {
	kind driftKind
	text string
}

// result is one entry's checked outcome. A checker never fails: a
// source that cannot be checked reports unknown with the reason in
// reason — an outage is not drift, and never fails the run.
type result struct {
	state   state
	reason  string        // unknown: why; excluded: the recorded reason
	details []driftDetail // drifted: what moved, per drift kind
}

// checker compares one entry's pins against its upstream source,
// honoring the request bounds the job's rules fix (per-request
// timeout, bounded retries with backoff, rate-limit headers, capped
// bodies — increment 2).
type checker func(ctx context.Context) result

// entry is one pinned external input.
type entry struct {
	name      string   // report heading
	pins      []string // the pinned values, read from the enforcing code
	enforcing string   // the file(s) and constant(s) that hold the pin
	bump      string   // the exact edits a bump needs, per docs/maintenance.md

	// Exactly one of the following is set: a checker (the source
	// policy is implemented), an exclusion reason (no reviewed source
	// policy), or a pending note (the checker lands with a later
	// increment of this roadmap item).
	check    checker
	excluded string
	pending  string
}

// entryResult is one inventory entry with its evaluated outcome.
type entryResult struct {
	entry
	result
}

// evaluate runs every entry to its outcome. Excluded entries carry
// their recorded reason; entries whose checker is pending report
// unknown with that note; everything else runs its checker. Checkers
// cannot fail the run — their failures are unknown results.
func evaluate(ctx context.Context, entries []entry) []entryResult {
	out := make([]entryResult, 0, len(entries))
	for _, e := range entries {
		r := result{state: stateUnknown, reason: e.pending}
		switch {
		case e.excluded != "":
			r = result{state: stateExcluded, reason: e.excluded}
		case e.check != nil:
			r = e.check(ctx)
			if r.state == stateUnknown && r.reason == "" {
				r.reason = "no reason recorded"
			}
		}
		out = append(out, entryResult{entry: e, result: r})
	}
	return out
}

// inventory is the full pin inventory, in report order. Every pin
// value is read from the code that enforces it — the single source —
// so a bump lands here without this tool noticing anything but the
// report text. kindLibrary is the sigs.k8s.io/kind requirement read
// from go.mod, the one pin whose enforcing location is a module file
// rather than a constant.
func inventory(kindLibrary string) []entry {
	olmReviewed := make([]string, 0, len(olm.ReviewedReleaseDigests))
	for file, digest := range olm.ReviewedReleaseDigests {
		olmReviewed = append(olmReviewed, fmt.Sprintf("%s %s", file, abbrev(digest)))
	}
	sort.Strings(olmReviewed)

	quayPins := make([]string, 0, len(compliance.ImagePins))
	for _, pin := range compliance.ImagePins {
		quayPins = append(quayPins, fmt.Sprintf("%s -> %s", pin.Floating, pin.Digest))
	}

	return []entry{
		{
			name: "openshift/api CRDs (18 consumed manifests)",
			pins: []string{
				fmt.Sprintf("module github.com/openshift/api %s (commit %s)", openshiftapicrds.ModuleVersion, openshiftapicrds.ModuleCommit),
				fmt.Sprintf("%d CRD manifest digests, verified at fetch", len(openshiftapicrds.ModuleDigests)),
			},
			enforcing: "go.mod (github.com/openshift/api) and internal/layers/openshiftapicrds/pin_gen.go (ModuleVersion, ModuleCommit, ModuleDigests)",
			bump:      "bump the go.mod github.com/openshift/api requirement, then make generate (re-derives the pin file); make test keeps the pin file and go.mod in sync",
			pending:   "the Cincinnati stable-channel source checker lands with increment 2 of this roadmap item",
		},
		{
			name: "kind node image and kind library",
			pins: []string{
				"node image " + config.DefaultKindNodeImage,
				"kind library sigs.k8s.io/kind " + kindLibrary,
			},
			enforcing: "config/defaults.go (DefaultKindNodeImage) and go.mod (sigs.k8s.io/kind)",
			bump:      "edit DefaultKindNodeImage and the go.mod sigs.k8s.io/kind requirement, then make test and the integration suite — a node-image bump means new clusters (delete and re-create)",
			pending:   "the kind release-notes source checker lands with increment 3 of this roadmap item",
		},
		{
			name: "OLM release and its configmap registry image",
			pins: []string{
				fmt.Sprintf("release %s (reviewed digests: %s)", olm.DefaultVersion, strings.Join(olmReviewed, ", ")),
				"configmap registry image " + olm.DefaultConfigmapRegistryImage,
			},
			enforcing: "internal/layers/olm/olm.go (DefaultVersion, ReviewedReleaseDigests, DefaultConfigmapRegistryImage)",
			bump:      "edit the constants in internal/layers/olm/olm.go, then make test and the integration suite (an overridden version has no reviewed digest)",
			pending:   "the OLM release source checker lands with increment 3 of this roadmap item",
		},
		{
			name: "platform-objects managed content",
			pins: []string{
				"cluster-kube-apiserver-operator@" + platformobjects.KubeAPIServerOperatorCommit,
				"cluster-kube-controller-manager-operator@" + platformobjects.KubeControllerManagerOperatorCommit,
			},
			enforcing: "internal/layers/platformobjects (KubeAPIServerOperatorCommit, KubeControllerManagerOperatorCommit)",
			bump:      "edit the two commit pins in internal/layers/platformobjects, then make regenerate; review the diff like vendored content",
			pending:   "the managed-content source checker lands with increment 2 of this roadmap item",
		},
		{
			name: "StackRox charts (example)",
			pins: []string{
				fmt.Sprintf("stackrox-central-services %s (sha256 %s)", chartpins.CentralChartVersion, chartpins.CentralChartSHA256),
				fmt.Sprintf("stackrox-secured-cluster-services %s (sha256 %s)", chartpins.SecuredChartVersion, chartpins.SecuredChartSHA256),
			},
			enforcing: "examples/stackrox/chartpins (CentralChartVersion, CentralChartSHA256, SecuredChartVersion, SecuredChartSHA256)",
			bump:      "record the new versions and digests from https://charts.stackrox.io/index.yaml in examples/stackrox/chartpins, then run the example once",
			pending:   "the charts-index source checker lands with increment 4 of this roadmap item",
		},
		{
			name:      "CO proof workload image pins (Quay :master feed)",
			pins:      quayPins,
			enforcing: "internal/verify/compliance (ImagePins)",
			bump:      "edit ImagePins in internal/verify/compliance, then make pin-compliance-catalog and the integration suite (the live proof)",
			pending:   "the Quay same-tag source checker lands with increment 4 of this roadmap item",
		},
		{
			name:      "CO proof catalog server image",
			pins:      []string{compliance.DefaultCatalogServerImage},
			enforcing: "internal/verify/compliance (DefaultCatalogServerImage)",
			bump:      "edit DefaultCatalogServerImage in internal/verify/compliance together with the bundle pin, then make pin-compliance-catalog and the integration suite",
			pending:   "the registry source checker (or its recorded exclusion) lands with increment 4 of this roadmap item",
		},
		{
			name:      "CO proof crane (registry reader)",
			pins:      []string{compliance.CraneModule + " " + compliance.CraneVersion},
			enforcing: "internal/verify/compliance (CraneModule, CraneVersion)",
			bump:      "read the release notes, bump CraneVersion in internal/verify/compliance, re-run make pin-compliance-catalog expecting byte-identical output; reassess the GO-2026-6865 advisory recorded on the pin",
			pending:   "the go-containerregistry release source checker lands with increment 4 of this roadmap item",
		},
		{
			name:      "CO proof bundle image (GHCR :latest feed)",
			pins:      []string{compliance.BundleImage},
			enforcing: "internal/verify/compliance (BundleImage)",
			bump:      "edit BundleImage in internal/verify/compliance, then make pin-compliance-catalog and the integration suite",
			excluded:  "a development feed (compliance-operator-bundle:latest), not a stable Red Hat CO release; the digest is re-derived when the CO-proof pins bump (roadmap-determined)",
		},
		{
			name:      "scc-admission builder image",
			pins:      []string{sccadmission.DefaultBuilderImage},
			enforcing: "internal/layers/sccadmission/render.go (DefaultBuilderImage)",
			bump:      "edit DefaultBuilderImage in internal/layers/sccadmission/render.go, then make test and the integration suite",
			excluded:  "no reviewed source policy; a Docker Hub same-tag check would be a seventh policy — promote one if wanted",
		},
		{
			name:      "kind-ocp release (consumer actions)",
			pins:      []string{"the kind_ocp_version input default (see the enforcing location)"},
			enforcing: ".github/actions/create/action.yml and .github/actions/delete/action.yml (kind_ocp_version)",
			bump:      "edit both action.yml defaults, run tools/local-gate.sh all, and dispatch the self-test workflow remotely (docs/maintenance.md)",
			excluded:  "the repository's own release; no self-update",
		},
		{
			name:      "consumer-action toolchain pins (setup-go, checkout, go_version)",
			pins:      []string{"actions/setup-go and actions/checkout commit SHAs, and the go_version default (see the enforcing locations)"},
			enforcing: ".github/actions/create/action.yml, .github/actions/delete/action.yml, .github/workflows/action-self-test.yaml",
			bump:      "edit the SHA-pinned actions and go_version there, then tools/local-gate.sh all and the remote self-test (docs/maintenance.md)",
			excluded:  "already resolved and gated by tools/local-gate.sh yaml against api.github.com; go_version follows the pinned release's go.mod minimum, not an upstream comparison",
		},
	}
}

// abbrev shortens a hex digest for a report line, README-style.
func abbrev(digest string) string {
	if len(digest) <= 8 {
		return digest
	}
	return digest[:8] + "…"
}
