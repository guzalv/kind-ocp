package main

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/stackrox/kind-ocp/config"
	"github.com/stackrox/kind-ocp/examples/stackrox/chartpins"
	"github.com/stackrox/kind-ocp/examples/strimzi/strimizipins"
	"github.com/stackrox/kind-ocp/internal/layers/machineconfig"
	"github.com/stackrox/kind-ocp/internal/layers/monitoring/monitoringpins"
	"github.com/stackrox/kind-ocp/internal/layers/olm"
	"github.com/stackrox/kind-ocp/internal/layers/openshiftapicrds"
	"github.com/stackrox/kind-ocp/internal/layers/platformobjects"
	"github.com/stackrox/kind-ocp/internal/layers/routeshim"
	"github.com/stackrox/kind-ocp/internal/layers/sccadmission"
	"github.com/stackrox/kind-ocp/internal/layers/serviceca"
	"github.com/stackrox/kind-ocp/internal/payload"
	"github.com/stackrox/kind-ocp/internal/verify/compliance"
	"github.com/stackrox/kind-ocp/internal/verify/stackrox"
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
	// stateMissing: a pinned image digest no longer resolves at its
	// registry (the existence gate; 404 / manifest unknown) — not
	// staleness but breakage: every workload that must pull it fails,
	// so the run fails loudly.
	stateMissing
	// stateUnpullable: a pinned image digest is served only to
	// authenticated pulls (the existence gate; 401/403 even with the
	// anonymous token) — kind nodes pull anonymously, so every
	// workload that must pull it fails and the run fails loudly.
	stateUnpullable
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
	// driftVersionMismatch: the pinned image's version no longer
	// matches the version its own release names (the configmap
	// registry image untied from the OLM release's go.mod) — which
	// pin moved is not implied, so it is not a newer release.
	driftVersionMismatch driftKind = "version mismatch"
	// driftUnboundImage: a deployed operator image is not the tracked
	// payload's component (docs/PLAN.md §17) — a bump moved the
	// tracked identity without the coupled re-pin, or a layer pin was
	// edited away from the payload's image-references: the §17
	// procedure re-derives both layers' pins from the tracked payload.
	driftUnboundImage driftKind = "unbound deployed image"
	// The existence gate's detail kinds label resolution failures, not
	// staleness: the pinned bytes are gone or unreadable, so every
	// workload that must pull them fails.
	driftMissingDigest     driftKind = "missing digest"
	driftUnpullableDigest  driftKind = "not anonymously pullable"
	driftUnreachableDigest driftKind = "unreachable"
)

// driftDetail is one drift line: its kind and its specifics.
type driftDetail struct {
	kind driftKind
	text string
}

// result is one entry's outcome against its upstream. A checker
// never fails: a source that cannot be checked reports unknown with
// the reason in reason. A current result may carry a reason naming
// what was verified; an excluded entry carries the recorded reason.
type result struct {
	state   state
	reason  string        // current: what was verified; unknown: why; excluded: the recorded reason
	details []driftDetail // drifted: what moved, per drift kind
}

// checkFunc runs one entry's source check over the bounded client the
// driver builds for it. It returns an error only for a broken tool
// constant; every upstream problem is an unknown result.
type checkFunc func(ctx context.Context, c *boundedClient) (result, error)

// sourceCheck is one landed source check: the checker function and
// the reviewed hosts its client is built from. The driver builds the
// bounded client over the injected transport and the entry's
// allowlist, so a checker's allowlist never widens another's. The one
// exception: a checker whose pin lives in a file run() reads (the
// kind library version, from go.mod) binds that one pin value when
// the inventory is built — a pin value, never a transport or an
// allowlist.
type sourceCheck struct {
	check checkFunc
	hosts []string
}

// entry is one pinned external input with its outcome. An entry whose
// source checker has landed carries it in check; entries whose
// checker has not landed carry the pending-checker note instead, and
// excluded entries carry the recorded reason.
type entry struct {
	name      string   // report heading
	pins      []string // the pinned values, read from the enforcing code
	enforcing string   // the file(s) and constant(s) that hold the pin
	bump      string   // the exact edits a bump needs, per docs/maintenance.md

	check   *sourceCheck // nil: no checker landed yet
	outcome result       // placeholder until the driver runs check
}

// inventory is the full pin inventory, in report order. Every pin
// value is read from the code that enforces it — the single source —
// so a bump lands here without this tool noticing anything but the
// report text.
func inventory(kindLibrary string, actions consumerActionPins) []entry {
	olmReviewed := make([]string, 0, len(olm.ReviewedReleaseDigests()))
	for file, digest := range olm.ReviewedReleaseDigests() {
		olmReviewed = append(olmReviewed, fmt.Sprintf("%s %s", file, abbrev(digest)))
	}
	sort.Strings(olmReviewed)

	quayPins := make([]string, 0, len(compliance.ImagePins))
	for _, pin := range compliance.ImagePins {
		quayPins = append(quayPins, fmt.Sprintf("%s -> %s", pin.Floating, pin.Digest))
	}

	monitoringImagePins := make([]string, 0, len(monitoringpins.ImagePins))
	for _, pin := range monitoringpins.ImagePins {
		monitoringImagePins = append(monitoringImagePins, fmt.Sprintf("%s -> %s", pin.Floating, pin.Digest))
	}

	existencePins := make([]string, 0, len(existenceTargets()))
	for _, target := range existenceTargets() {
		existencePins = append(existencePins, fmt.Sprintf("%s %s", target.what, target.ref))
	}

	return []entry{
		{
			name: "openshift/api CRDs (33 consumed manifests)",
			pins: []string{
				fmt.Sprintf("module github.com/openshift/api %s (commit %s)", openshiftapicrds.ModuleVersion, openshiftapicrds.ModuleCommit),
				fmt.Sprintf("%d CRD manifest digests, verified at fetch", len(openshiftapicrds.ModuleDigests)),
			},
			enforcing: "go.mod (github.com/openshift/api), internal/layers/openshiftapicrds/pin_gen.go (ModuleVersion, ModuleCommit, ModuleDigests), internal/layers/openshiftapicrds/openshiftapicrds.go (CRDSources), and tools/check-pins/cincinnati.go (trackedStableChannel, the stable minor compared against)",
			bump:      "bump the go.mod github.com/openshift/api requirement, then make generate (re-derives the pin file); make test keeps the pin file and go.mod in sync; when the bump moves to a commit that renamed manifest paths (the weekly check reports manifests absent at the payload's commit — observed for 4.22.22's), update CRDSources in internal/layers/openshiftapicrds to the new paths in the same edit, or make generate cannot derive the pin file; when the bump moves to a newer release cycle, move trackedStableChannel in tools/check-pins/cincinnati.go to that cycle's stable minor",
			check:     &sourceCheck{check: checkOpenShiftAPI, hosts: openshiftAPIHosts},
			outcome: result{
				state:  stateUnknown,
				reason: "the source check has not run",
			},
		},
		{
			name: "tracked release payload (the operator layers' provenance source)",
			pins: []string{
				fmt.Sprintf("channel %s", payload.TrackedChannel),
				fmt.Sprintf("payload %s %s", payload.TrackedVersion, payload.TrackedPayload),
			},
			enforcing: "internal/payload/payload.go (TrackedChannel, TrackedVersion, TrackedPayload), tools/check-pins/cincinnati.go (okdGraphURL, okdPayloadRegistry, trackedPayloadSourceLocations — the components the imageReferences lookup maps: service-ca-operator, machine-config-operator, kube-rbac-proxy)",
			bump:      "a newer payload is the bump signal, not a bump: re-derive the component commits and digests from the new payload's image-references (the drift detail names them), then re-pin both operator layers together per the §17 branch (d) procedure (docs/PLAN.md) — the owner-approved coupled re-pin; move TrackedChannel, TrackedVersion, and TrackedPayload together, and only with the re-pin that deploys them",
			check:     &sourceCheck{check: checkTrackedPayload, hosts: payloadHosts},
			outcome: result{
				state:  stateUnknown,
				reason: "the source check has not run",
			},
		},
		{
			name: "deployed operator images bound to the tracked payload",
			pins: []string{
				fmt.Sprintf("tracked payload %s %s", payload.TrackedVersion, payload.TrackedPayload),
				"service-ca operator image " + serviceca.OperatorImage,
				"machine-config operator image " + machineconfig.OperatorImage,
			},
			enforcing: "internal/payload/payload.go (TrackedChannel, TrackedVersion), internal/layers/serviceca/pins.go (OperatorImage), internal/layers/machineconfig/pins.go (OperatorImage), tools/check-pins/binding.go (the binding walk: the OKD graph names the tracked version's node, its payload's image-references name the component digests, the deployed pins are compared by digest)",
			bump:      "no bump procedure of its own: the entry is the deployed-image authority. It is current when both layers' OperatorImage digests equal the tracked payload's service-ca-operator and machine-config-operator components — bound to the recorded payload, proven by the whole anonymous chain; it drifts (advisory) when a deployed pin is not the payload's component, meaning a bump moved the tracked identity without the coupled re-pin or a layer pin was mis-edited — the §17 procedure (docs/PLAN.md) re-derives both layers' pins from the payload's image-references. kube-rbac-proxy is read as the recorded sidecar decision's evidence and deliberately not bound to the deployed brancz pin",
			check:     &sourceCheck{check: checkDeployedPayloadBinding, hosts: bindingHosts},
			outcome: result{
				state:  stateUnknown,
				reason: "the source check has not run",
			},
		},
		{
			name: "kind node image and kind library",
			pins: []string{
				"node image " + config.DefaultKindNodeImage,
				"kind library sigs.k8s.io/kind " + kindLibrary,
			},
			enforcing: "config/defaults.go (DefaultKindNodeImage) and go.mod (sigs.k8s.io/kind)",
			bump:      "edit DefaultKindNodeImage and the go.mod sigs.k8s.io/kind requirement, then make test and the integration suite — a node-image bump means new clusters (delete and re-create)",
			check: &sourceCheck{
				check: func(ctx context.Context, c *boundedClient) (result, error) {
					return checkKind(ctx, c, kindLibrary)
				},
				hosts: kindHosts,
			},
			outcome: result{
				state:  stateUnknown,
				reason: "the source check has not run",
			},
		},
		{
			name: "OLM release and its configmap registry image",
			pins: []string{
				fmt.Sprintf("release %s (reviewed digests: %s)", olm.DefaultVersion, strings.Join(olmReviewed, ", ")),
				"configmap registry image " + olm.DefaultConfigmapRegistryImage,
			},
			enforcing: "internal/layers/olm/olm.go (DefaultVersion, reviewedReleaseDigests, DefaultConfigmapRegistryImage)",
			bump:      "bump DefaultVersion, then review the new release's crds.yaml and olm.yaml assets and record their digests in the reviewedReleaseDigests table — the table verifies the fetched bytes, so leaving the old digests fails the bump; keep DefaultConfigmapRegistryImage tied to that release (the release's go.mod names the operator-registry version; the digest is that tag's manifest on quay.io), then make test and the integration suite (an override must instead carry its own reviewed digests in the layer settings)",
			check:     &sourceCheck{check: checkOLM, hosts: olmHosts},
			outcome: result{
				state:  stateUnknown,
				reason: "the source check has not run",
			},
		},
		{
			name: "platform-objects managed content",
			pins: []string{
				"cluster-kube-apiserver-operator@" + platformobjects.KubeAPIServerOperatorCommit,
				"cluster-kube-controller-manager-operator@" + platformobjects.KubeControllerManagerOperatorCommit,
			},
			enforcing: "internal/layers/platformobjects/pins.go (KubeAPIServerOperatorCommit, KubeControllerManagerOperatorCommit)",
			bump:      "edit the two commit pins in internal/layers/platformobjects/pins.go, then make regenerate; review the diff like vendored content",
			check:     &sourceCheck{check: checkPlatformObjects, hosts: platformObjectsHosts},
			outcome: result{
				state:  stateUnknown,
				reason: "the source check has not run",
			},
		},
		{
			name: "service-ca operator (layer)",
			pins: []string{
				fmt.Sprintf("%s@%s", serviceca.OperatorRepo, serviceca.OperatorCommit),
				"operator image " + serviceca.OperatorImage,
				fmt.Sprintf("payload version %s", serviceca.PayloadVersion),
			},
			enforcing: "internal/layers/serviceca/pins.go (OperatorCommit, OperatorImage, SourceDigests), internal/payload (Version, TrackedVersion, TrackedPayload, FeatureGateStatus — the payload-wide gate entry shared with the machine-config layer), internal/layers/serviceca/manifests/sources/*, and the check-pins deployed-image binding entry (the deployed digest must be the tracked payload's service-ca-operator component)",
			bump:      "a bump is the newer-payload detector's drift report, not a tag re-probe: re-derive the commit and image digest from the new payload's image-references, move TrackedVersion and TrackedPayload together with this layer's OperatorCommit and OperatorImage (the coupled re-pin, one increment with the machine-config layer — internal/payload's Version moves too), re-fetch manifests/sources at the new commit, rewrite SourceDigests, re-render the operator asset (the render test pins it byte-for-byte), and register in internal/payload's FeatureGateStatus every gate the new commit queries; review the manifest diff like vendored content; make test and the integration suite (the live layer proof)",
			check:     &sourceCheck{check: checkServiceCA, hosts: serviceCAHosts},
			outcome: result{
				state:  stateUnknown,
				reason: "the source check has not run",
			},
		},
		{
			name: "machine-config operator (layer)",
			pins: []string{
				fmt.Sprintf("%s@%s", machineconfig.OperatorRepo, machineconfig.OperatorCommit),
				"operator image " + machineconfig.OperatorImage,
				"kube-rbac-proxy sidecar " + machineconfig.KubeRbacProxyImage,
				fmt.Sprintf("sidecar tag %s manifest list %s (provenance; the brancz registry, a second quay repository)", machineconfig.KubeRbacProxyImageTag, machineconfig.KubeRbacProxyImageListDigest),
				fmt.Sprintf("payload version %s", machineconfig.PayloadVersion),
			},
			enforcing: "internal/layers/machineconfig/pins.go (OperatorCommit, OperatorImage, KubeRbacProxyImage, KubeRbacProxyImageTag, KubeRbacProxyImageListDigest, SourceDigests), internal/payload (Version, TrackedVersion, TrackedPayload, FeatureGateStatus — the payload-wide gate entry shared with the service-ca layer), internal/layers/machineconfig/manifests/sources/*, and the check-pins deployed-image binding entry (the deployed digest must be the tracked payload's machine-config-operator component)",
			bump:      "the operator and the sidecar move on separate cadences. The operator: a bump is the newer-payload detector's drift report, not a tag re-probe — re-derive the commit and image digest from the new payload's image-references, move TrackedVersion and TrackedPayload together with this layer's OperatorCommit and OperatorImage (the coupled re-pin, one increment with the service-ca layer — internal/payload's Version moves too), re-fetch manifests/sources at the new commit, rewrite SourceDigests, re-render the operator asset (the render test pins it byte-for-byte), and register in internal/payload's FeatureGateStatus every gate the new commit's operator/controller/daemon queries (library-go's Enabled panics on an unregistered name). The sidecar (quay.io/brancz/kube-rbac-proxy): re-pin only from the same project's releases, and re-scan the executable on every repin per the maintenance procedure — crane export the pinned digest, go version -m for the toolchain and module versions, govulncheck -mode binary for the findings with their reachability reasoned against the source (PLAN §15's security round is the shape to follow) — and note that the sidecar pin moves every pool's rendered MachineConfig names (each role's base config embeds it in its on-node crio metrics proxy); the payload's own kube-rbac-proxy component is read by the binding entry as the recorded decision's evidence and stays deliberately unbound. Both: re-record the tools/check-pins/testdata fixtures for any tag that moved (the path derives from the tag), review the manifest diff like vendored content, then make test and the integration suite (the live layer proof)",
			check:     &sourceCheck{check: checkMachineConfig, hosts: machineConfigHosts},
			outcome: result{
				state:  stateUnknown,
				reason: "the source check has not run",
			},
		},
		{
			name:      "pinned image digest existence (internal/)",
			pins:      existencePins,
			enforcing: "internal/payload/payload.go (TrackedPayload), internal/layers/serviceca/pins.go (OperatorImage), internal/layers/machineconfig/pins.go (OperatorImage, KubeRbacProxyImage), internal/layers/olm/olm.go (DefaultConfigmapRegistryImage, DefaultOperatorImage), internal/layers/monitoring/monitoringpins/pins.go (BundleImage, CatalogServerImage, PrometheusImage, BuilderImage, ImagePins), internal/layers/sccadmission/render.go (DefaultBuilderImage), internal/layers/routeshim/render.go (DefaultBuilderImage), internal/verify/compliance/compliance.go (DefaultCatalogServerImage), internal/verify/compliance/pins.go (BundleImage, ImagePins), internal/verify/stackrox/pins.go (MainImage, CentralDBImage) — every digest-pinned registry image under internal/, read by tools/check-pins/existence.go (existenceTargets). The one tag-provenance manifest-list digest left (KubeRbacProxyImageListDigest) is excluded by policy: nothing pulls it, and the same-tag check already reports its death as drift",
			bump:      "no bump procedure: the entry resolves what the pins already hold. A missing digest is that pin's emergency-repin procedure (docs/maintenance.md); a not-anonymously-pullable digest is a deployed-image source decision (docs/PLAN.md §17) — never a pull secret, never a silent substitution",
			check:     &sourceCheck{check: checkImageDigests, hosts: existenceHosts},
			outcome: result{
				state:  stateUnknown,
				reason: "the source check has not run",
			},
		},
		{
			name: "StackRox charts (example)",
			pins: []string{
				fmt.Sprintf("stackrox-central-services %s (sha256 %s)", chartpins.CentralChartVersion, chartpins.CentralChartSHA256),
				fmt.Sprintf("stackrox-secured-cluster-services %s (sha256 %s)", chartpins.SecuredChartVersion, chartpins.SecuredChartSHA256),
			},
			enforcing: "examples/stackrox/chartpins/pins.go (CentralChartVersion, CentralChartSHA256, SecuredChartVersion, SecuredChartSHA256)",
			bump:      "record the new versions and digests from https://charts.stackrox.io/index.yaml in examples/stackrox/chartpins/pins.go, then run the example once",
			check:     &sourceCheck{check: checkCharts, hosts: chartsHosts},
			outcome: result{
				state:  stateUnknown,
				reason: "the source check has not run",
			},
		},
		{
			name: "StackRox master-build family (consumer proof)",
			pins: []string{
				"main " + stackrox.MainImage,
				"central-db " + stackrox.CentralDBImage,
				fmt.Sprintf("family tag %s (the master build of %s)", stackrox.FamilyTag, abbrev(stackrox.FamilyCommit)),
			},
			enforcing: "internal/verify/stackrox/pins.go (MainImage, CentralDBImage, FamilyTag, FamilyCommit) — the values overrides the proof renders and its sensor-pod check both read them",
			bump:      "re-probe a current master-build family (both repositories carry the same tag): read the stackrox master head, pick its 5.1.x-N-g<commit> tag on quay.io/stackrox-io/main and quay.io/stackrox-io/central-db, verify the commit descends from the discovery merge, record both manifest-list digests and the tag/commit in internal/verify/stackrox/pins.go (the per-platform children are recorded in the pin comments), then run the integration suite (the live consumer proof). Remove the override entirely once a released chart's appVersion carries the discovery feature: the example then runs released images and this entry retires with the override",
			check:     &sourceCheck{check: checkStackroxFamily, hosts: quayPinsHosts},
			outcome: result{
				state:  stateUnknown,
				reason: "the source check has not run",
			},
		},
		{
			name:      "CO proof workload image pins (Quay :master feed)",
			pins:      quayPins,
			enforcing: "internal/verify/compliance/pins.go (ImagePins)",
			bump:      "edit ImagePins in internal/verify/compliance/pins.go, then make pin-compliance-catalog and the integration suite (the live proof)",
			check:     &sourceCheck{check: checkQuayPins, hosts: quayPinsHosts},
			outcome: result{
				state:  stateUnknown,
				reason: "the source check has not run",
			},
		},
		{
			name:      "CO proof catalog server image",
			pins:      []string{compliance.DefaultCatalogServerImage},
			enforcing: "internal/verify/compliance/compliance.go (DefaultCatalogServerImage)",
			bump:      "edit DefaultCatalogServerImage in internal/verify/compliance/compliance.go together with the bundle pin, then make pin-compliance-catalog and the integration suite",
			outcome: result{
				state:  stateExcluded,
				reason: "no stable upstream tag exists: the GHCR repository's tag set is latest plus per-commit sha-<40-hex> tags (a CI development feed, the bundle image's family), and the pin is digest-only, so no same-tag comparison exists — against latest or a sha-* tag the answer moves on every upstream push, which is noise, not signal; the digest is re-derived when the CO-proof pins bump (make pin-compliance-catalog)",
			},
		},
		{
			name:      "CO proof crane (registry reader)",
			pins:      []string{compliance.CraneModule + " " + compliance.CraneVersion},
			enforcing: "internal/verify/compliance/pins.go (CraneModule, CraneVersion)",
			bump:      "read the release notes, bump CraneVersion in internal/verify/compliance/pins.go, re-run make pin-compliance-catalog expecting byte-identical output; reassess the GO-2026-6865 advisory recorded on the pin",
			check:     &sourceCheck{check: checkCrane, hosts: craneHosts},
			outcome: result{
				state:  stateUnknown,
				reason: "the source check has not run",
			},
		},
		{
			name:      "CO proof bundle image (GHCR :latest feed)",
			pins:      []string{compliance.BundleImage},
			enforcing: "internal/verify/compliance/pins.go (BundleImage)",
			bump:      "edit BundleImage in internal/verify/compliance/pins.go, then make pin-compliance-catalog and the integration suite",
			outcome: result{
				state:  stateExcluded,
				reason: "a development feed (compliance-operator-bundle:latest), not a stable Red Hat CO release; the digest is re-derived when the CO-proof pins bump (roadmap-determined)",
			},
		},
		{
			name: "Strimzi operator release (example)",
			pins: []string{
				fmt.Sprintf("operator/CSV version %s", strimizipins.OperatorVersion),
			},
			enforcing: "examples/strimzi/strimizipins/pins.go (OperatorVersion)",
			bump:      "resolve the new OperatorHub community-operators bundle digest for the strimzi-1.x channel head, then follow the Strimzi bundle entry's bump below — the version and the bundle move together (the regeneration tool refuses a bundle whose CSV version disagrees with OperatorVersion)",
			check:     &sourceCheck{check: checkStrimzi, hosts: strimziHosts},
			outcome: result{
				state:  stateUnknown,
				reason: "the source check has not run",
			},
		},
		{
			name:      "Strimzi catalog server image (example)",
			pins:      []string{strimizipins.CatalogServerImage},
			enforcing: "examples/strimzi/strimizipins/pins.go (CatalogServerImage)",
			bump:      "retie CatalogServerImage in examples/strimzi/strimizipins/pins.go to the operator-registry release the pinned OLM release's go.mod names (the plain quay.io/operator-framework/opm image — multi-arch, unlike the configmap-operator-registry image), then make pin-strimzi-catalog and a fresh example run; the install's binding gate refuses a cluster whose catalog server was staged from different bytes, so the bump is delete-and-recreate for the clusters",
			check:     &sourceCheck{check: checkStrimziOPM, hosts: quayPinsHosts},
			outcome: result{
				state:  stateUnknown,
				reason: "the source check has not run",
			},
		},
		{
			name: "Strimzi crane (registry reader)",
			pins: []string{
				strimizipins.CraneModule + " " + strimizipins.CraneVersion,
			},
			enforcing: "examples/strimzi/strimizipins/pins.go (CraneModule, CraneVersion)",
			bump:      "read the release notes, bump CraneVersion in examples/strimzi/strimizipins/pins.go, re-run make pin-strimzi-catalog expecting byte-identical output; reassess the GO-2026-6865 advisory recorded on the pin (the example's copy is independent of the CO proof's)",
			check: &sourceCheck{
				check: func(ctx context.Context, c *boundedClient) (result, error) {
					return checkCraneAgainst(ctx, c, strimizipins.CraneModule, strimizipins.CraneVersion)
				},
				hosts: craneHosts,
			},
			outcome: result{
				state:  stateUnknown,
				reason: "the source check has not run",
			},
		},
		{
			name: "Strimzi bundle and CSV image digests (example)",
			pins: []string{
				strimizipins.BundleImage,
				fmt.Sprintf("Kafka %s -> %s", strimizipins.KafkaVersion, strimizipins.KafkaImage),
			},
			enforcing: "examples/strimzi/strimizipins/pins.go (BundleImage, KafkaVersion, KafkaImage)",
			bump:      "edit BundleImage (and with it OperatorVersion, KafkaVersion, KafkaImage) in examples/strimzi/strimizipins/pins.go, run make pin-strimzi-catalog, commit the regenerated manifests, then delete and re-create the clusters before running the example",
			outcome: result{
				state:  stateExcluded,
				reason: "digest-only references with no tag to compare: the bundle digest is the operatorhub.io catalog's strimzi-1.x channel head and the Kafka image is the pinned bundle's own CSV image-map value, so their comparison sources are the catalog image and the bundle — multi-gigabyte reads the weekly check does not make, and ones the regeneration already performs; make pin-strimzi-catalog re-derives both and refuses a CSV version or image map that disagrees with the pins, so the digests cannot drift from the committed content unnoticed",
			},
		},
		{
			name: "monitoring crane (registry reader)",
			pins: []string{
				monitoringpins.CraneModule + " " + monitoringpins.CraneVersion,
			},
			enforcing: "internal/layers/monitoring/monitoringpins/pins.go (CraneModule, CraneVersion)",
			bump:      "read the release notes, bump CraneVersion in internal/layers/monitoring/monitoringpins/pins.go, re-run make pin-monitoring-catalog expecting byte-identical output; reassess the GO-2026-6865 advisory recorded on the pin (the layer's copy is independent of the CO proof's and the Strimzi example's)",
			check:     &sourceCheck{check: checkMonitoringCrane, hosts: craneHosts},
			outcome: result{
				state:  stateUnknown,
				reason: "the source check has not run",
			},
		},
		{
			name:      "monitoring catalog server image",
			pins:      []string{monitoringpins.CatalogServerImage},
			enforcing: "internal/layers/monitoring/monitoringpins/pins.go (CatalogServerImage)",
			bump:      "retie CatalogServerImage in internal/layers/monitoring/monitoringpins/pins.go to the operator-registry release the pinned OLM release's go.mod names (the plain quay.io/operator-framework/opm image — multi-arch, unlike the configmap-operator-registry image), then make pin-monitoring-catalog and the integration suite; the layer's binding gate refuses a cluster whose catalog server was staged from different bytes, so the bump is delete-and-recreate for the clusters",
			check:     &sourceCheck{check: checkMonitoringOPM, hosts: quayPinsHosts},
			outcome: result{
				state:  stateUnknown,
				reason: "the source check has not run",
			},
		},
		{
			name: "monitoring Prometheus operand image",
			pins: []string{
				monitoringpins.PrometheusImage + " (" + monitoringpins.PrometheusImageTag + ")",
			},
			enforcing: "internal/layers/monitoring/monitoringpins/pins.go (PrometheusImage, PrometheusImageTag)",
			bump:      "the operand version follows the pinned operator's compatibility matrix, not the newest upstream release: read the matrix default at the new bundle pin from the pinned operator's source, edit PrometheusImage and PrometheusImageTag together in internal/layers/monitoring/monitoringpins/pins.go, then make pin-monitoring-catalog (verifies the digest is a multi-arch index the tag still resolves to) and the integration suite; reassess the CVE-2026-42154 advisory recorded on the pin (unauthenticated remote-read denial of service, fixed upstream only in 3.5.3/3.11.3 — both outside this operator pin's matrix, whose last entry is the pinned 2.48.0): the compensating control is the layer's ingress boundary NetworkPolicy plus its live dial probe (PLAN §11 records the design), and a bundle bump whose matrix includes a fixed release should take it and record whether the boundary stays",
			check:     &sourceCheck{check: checkMonitoringPrometheus, hosts: quayPinsHosts},
			outcome: result{
				state:  stateUnknown,
				reason: "the source check has not run",
			},
		},
		{
			name: "monitoring bundle and CSV image digests",
			pins: append([]string{
				monitoringpins.BundleImage,
				fmt.Sprintf("operator/CSV version %s", monitoringpins.OperatorVersion),
			}, monitoringImagePins...),
			enforcing: "internal/layers/monitoring/monitoringpins/pins.go (BundleImage, OperatorVersion, OperatorImagePin, ReloaderImagePin)",
			bump:      "resolve the new operatorhub.io bundle digest (the prometheus package's beta channel head), edit BundleImage and OperatorVersion together with the CSV image digests in OperatorImagePin and ReloaderImagePin (ImagePins is built from the two, and the validator binds each slot to its own pin, so editing only the table would not update the check), run make pin-monitoring-catalog, commit the regenerated manifests, then delete and re-create the clusters before running create again: the binding gate refuses a delivery staged from different bytes",
			outcome: result{
				state:  stateExcluded,
				reason: "the bundle digest is the operatorhub.io catalog's prometheus beta channel head — digest-only, no tag to compare, and the catalog image is a multi-gigabyte read the weekly check does not make — and the CSV image digests ride it as one unit: the assembly binds the committed manifests to the rewrite table in both directions, and make pin-monitoring-catalog re-derives the set (re-resolving every floating tag and refusing one that moved under its pin), so the digests cannot drift from the committed content unnoticed",
			},
		},
		{
			name:      "scc-admission builder image",
			pins:      []string{sccadmission.DefaultBuilderImage},
			enforcing: "internal/layers/sccadmission/render.go (DefaultBuilderImage)",
			bump:      "edit DefaultBuilderImage in internal/layers/sccadmission/render.go, then make test and the integration suite",
			outcome: result{
				state:  stateExcluded,
				reason: "no reviewed source policy; a Docker Hub same-tag check would be a seventh policy — promote one if wanted",
			},
		},
		{
			name:      "route-shim builder image",
			pins:      []string{routeshim.DefaultBuilderImage},
			enforcing: "internal/layers/routeshim/render.go (DefaultBuilderImage)",
			bump:      "edit DefaultBuilderImage in internal/layers/routeshim/render.go together with go.mod's Go version (the controller compiles with the toolchain that tests it), then make test and the integration suite; the image tag derives from the build context, so a bump rolls the controller Deployment",
			outcome: result{
				state:  stateExcluded,
				reason: "no reviewed source policy; the scc-admission builder exclusion's decision, same shape — a Docker Hub same-tag check would be one more policy, promote one if wanted. The pin is this layer's own constant, deliberately independent of the other two builders' (same value today, bumpable alone)",
			},
		},
		{
			name:      "monitoring builder image",
			pins:      []string{monitoringpins.BuilderImage},
			enforcing: "internal/layers/monitoring/monitoringpins/pins.go (BuilderImage)",
			bump:      "edit BuilderImage in internal/layers/monitoring/monitoringpins/pins.go together with go.mod's Go version (the exporter compiles with the toolchain that tests it), then make pin-monitoring-catalog and the integration suite",
			outcome: result{
				state:  stateExcluded,
				reason: "no reviewed source policy; the scc-admission builder exclusion's decision, same shape — a Docker Hub same-tag check would be one more policy, promote one if wanted. The pin is this layer's own constant, deliberately independent of the other two builders' (same value today, bumpable alone), and make pin-monitoring-catalog verifies the digest is a multi-arch index before writing",
			},
		},
		{
			name:      "kind-ocp release (consumer actions)",
			pins:      []string{fmt.Sprintf("VERSION %s", actions.kindOCPVersion)},
			enforcing: "VERSION (the repository root; the value an empty kind_ocp_version input resolves at run time through the ACTION_VERSION_FILE mapping) and .github/actions/create/action.yml, .github/actions/delete/action.yml (the kind_ocp_version input: declared, no default)",
			bump:      "edit VERSION, run tools/local-gate.sh all, and dispatch the self-test workflow remotely (docs/maintenance.md)",
			outcome: result{
				state:  stateExcluded,
				reason: "the repository's own release; no self-update",
			},
		},
		{
			name:      "consumer-action toolchain pins (setup-go, checkout, go_version)",
			pins:      append(inputDefaultLines(actions.goVersion, "go_version default"), actionUseLines(actions.actionUses)...),
			enforcing: ".github/actions/create/action.yml, .github/actions/delete/action.yml, .github/workflows/action-self-test.yaml",
			bump:      "edit the SHA-pinned actions and go_version there, then tools/local-gate.sh all and the remote self-test (docs/maintenance.md)",
			outcome: result{
				state:  stateExcluded,
				reason: "already resolved and gated by tools/local-gate.sh yaml against api.github.com; go_version follows the pinned release's go.mod minimum, not an upstream comparison",
			},
		},
	}
}

// inputDefaultLines renders one report pin line per input default:
// the value and the file that enforces it.
func inputDefaultLines(defaults []inputDefault, label string) []string {
	lines := make([]string, 0, len(defaults))
	for _, d := range defaults {
		lines = append(lines, fmt.Sprintf("%s %s (%s)", label, d.value, d.file))
	}
	return lines
}

// actionUseLines renders one report pin line per remote action
// reference: the reference and the files that pin it.
func actionUseLines(uses []actionUse) []string {
	lines := make([]string, 0, len(uses))
	for _, u := range uses {
		lines = append(lines, fmt.Sprintf("%s (%s)", u.ref, strings.Join(u.files, ", ")))
	}
	return lines
}

// abbrev shortens a hex digest for a report line, README-style.
func abbrev(digest string) string {
	if len(digest) <= 8 {
		return digest
	}
	return digest[:8] + "…"
}
