package main

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/guzalv/kind-ocp/config"
	"github.com/guzalv/kind-ocp/examples/stackrox/chartpins"
	"github.com/guzalv/kind-ocp/examples/strimzi/strimizipins"
	"github.com/guzalv/kind-ocp/internal/layers/machineconfig"
	"github.com/guzalv/kind-ocp/internal/layers/monitoring/monitoringpins"
	"github.com/guzalv/kind-ocp/internal/layers/olm"
	"github.com/guzalv/kind-ocp/internal/layers/openshiftapicrds"
	"github.com/guzalv/kind-ocp/internal/layers/platformobjects"
	"github.com/guzalv/kind-ocp/internal/layers/routeshim"
	"github.com/guzalv/kind-ocp/internal/layers/sccadmission"
	"github.com/guzalv/kind-ocp/internal/layers/serviceca"
	"github.com/guzalv/kind-ocp/internal/payload"
	"github.com/guzalv/kind-ocp/internal/verify/compliance"
)

// fixtureInventory builds the inventory over the testdata fixtures,
// whose pin values deliberately differ from the checked-in ones. No
// source checker runs here: the entries carry their placeholder
// outcomes, the shape the driver sees before it runs the checks.
func fixtureInventory(t *testing.T) []entry {
	t.Helper()
	return inventory("v0.33.0", fixturePins(t))
}

// TestInventoryEntrySet pins the inventory: every entry the report
// must carry, in order, each well-formed. Removing or renaming an
// entry fails here (AC-1.1, AC-1.4).
func TestInventoryEntrySet(t *testing.T) {
	want := []string{
		"openshift/api CRDs (33 consumed manifests)",
		"tracked release payload (the operator layers' provenance source)",
		"deployed operator images bound to the tracked payload",
		"kind node image and kind library",
		"OLM release and its configmap registry image",
		"platform-objects managed content",
		"service-ca operator (layer)",
		"machine-config operator (layer)",
		"pinned image digest existence (internal/)",
		"StackRox charts (example)",
		"StackRox master-build family (consumer proof)",
		"CO proof workload image pins (Quay :master feed)",
		"CO proof catalog server image",
		"CO proof crane (registry reader)",
		"CO proof bundle image (GHCR :latest feed)",
		"Strimzi operator release (example)",
		"Strimzi catalog server image (example)",
		"Strimzi crane (registry reader)",
		"Strimzi bundle and CSV image digests (example)",
		"monitoring crane (registry reader)",
		"monitoring catalog server image",
		"monitoring Prometheus operand image",
		"monitoring bundle and CSV image digests",
		"scc-admission builder image",
		"route-shim builder image",
		"monitoring builder image",
		"kind-ocp release (consumer actions)",
		"consumer-action toolchain pins (setup-go, checkout, go_version)",
	}
	entries := fixtureInventory(t)
	var got []string
	for _, e := range entries {
		got = append(got, e.name)
		if len(e.pins) == 0 {
			t.Errorf("%s: no pinned values recorded", e.name)
		}
		if e.enforcing == "" || e.bump == "" {
			t.Errorf("%s: enforcing location and bump instructions must both be set", e.name)
		}
		// Without running a checker, every entry is either unknown
		// with the not-run placeholder its driver overwrites, or
		// excluded with the recorded reason. No entry may carry a
		// lands-with-increment note anymore: increment 4's completion
		// goal is that every entry carries a real classification or
		// a recorded exclusion.
		switch e.outcome.state {
		case stateUnknown, stateExcluded:
			if e.outcome.reason == "" {
				t.Errorf("%s: outcome %d carries no reason", e.name, e.outcome.state)
			}
		default:
			t.Errorf("%s: outcome is %v; without running a checker it must be unknown or excluded", e.name, e.outcome.state)
		}
		if strings.Contains(e.outcome.reason, "increment") {
			t.Errorf("%s: outcome reason %q still names a pending increment — no checker-pending entries remain", e.name, e.outcome.reason)
		}
		if len(e.outcome.details) != 0 {
			t.Errorf("%s: outcome carries drift details with no checker run", e.name)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("inventory entries:\n got  %v\n want %v", got, want)
	}
}

// TestInventoryRecordsTheCatalogServerExclusion pins increment 4's
// recorded decision: the catalog server image's entry is excluded —
// no checker wired — with a reason naming the evidence (no stable
// upstream tag; latest plus per-commit sha-* tags, a CI development
// feed) and the re-derivation path (the CO-proof pins bump).
func TestInventoryRecordsTheCatalogServerExclusion(t *testing.T) {
	var catalog entry
	for _, e := range fixtureInventory(t) {
		if e.name == "CO proof catalog server image" {
			catalog = e
			break
		}
	}
	if catalog.name == "" {
		t.Fatal("no inventory entry named \"CO proof catalog server image\"")
	}
	if catalog.check != nil {
		t.Error("the catalog server image entry wires a checker; the recorded decision is an exclusion")
	}
	if catalog.outcome.state != stateExcluded {
		t.Fatalf("the catalog server image outcome is %v, want excluded", catalog.outcome.state)
	}
	for _, want := range []string{"no stable upstream tag", "latest", "sha-", "development feed", "re-derived"} {
		if !strings.Contains(catalog.outcome.reason, want) {
			t.Errorf("the exclusion reason does not name %q: %s", want, catalog.outcome.reason)
		}
	}
}

// TestInventoryRecordsTheStrimziCSVDigestExclusion pins the Strimzi
// bundle entry's recorded decision: the bundle and CSV image digests
// are excluded — no checker wired — with a reason naming the evidence
// (digest-only references with no tag to compare, derived from the
// operatorhub.io catalog's channel head and the pinned bundle's own
// CSV) and the re-derivation path (make pin-strimzi-catalog).
func TestInventoryRecordsTheStrimziCSVDigestExclusion(t *testing.T) {
	var bundle entry
	for _, e := range fixtureInventory(t) {
		if e.name == "Strimzi bundle and CSV image digests (example)" {
			bundle = e
			break
		}
	}
	if bundle.name == "" {
		t.Fatal("no inventory entry named \"Strimzi bundle and CSV image digests (example)\"")
	}
	if bundle.check != nil {
		t.Error("the Strimzi bundle entry wires a checker; the recorded decision is an exclusion")
	}
	if bundle.outcome.state != stateExcluded {
		t.Fatalf("the Strimzi bundle entry outcome is %v, want excluded", bundle.outcome.state)
	}
	for _, want := range []string{"digest-only", "no tag to compare", "operatorhub.io catalog", "make pin-strimzi-catalog", "re-derives"} {
		if !strings.Contains(bundle.outcome.reason, want) {
			t.Errorf("the exclusion reason does not name %q: %s", want, bundle.outcome.reason)
		}
	}
}

// TestInventoryRecordsTheMonitoringBundleExclusion pins the
// monitoring bundle entry's recorded decision: the bundle and CSV
// image digests are excluded — no checker wired — with a reason
// naming the evidence (the operatorhub.io catalog's channel head,
// digest-only, multi-gigabyte read) and the re-derivation path (make
// pin-monitoring-catalog, which re-resolves every floating tag and
// refuses one that moved under its pin).
func TestInventoryRecordsTheMonitoringBundleExclusion(t *testing.T) {
	var bundle entry
	for _, e := range fixtureInventory(t) {
		if e.name == "monitoring bundle and CSV image digests" {
			bundle = e
			break
		}
	}
	if bundle.name == "" {
		t.Fatal("no inventory entry named \"monitoring bundle and CSV image digests\"")
	}
	if bundle.check != nil {
		t.Error("the monitoring bundle entry wires a checker; the recorded decision is an exclusion")
	}
	if bundle.outcome.state != stateExcluded {
		t.Fatalf("the monitoring bundle entry outcome is %v, want excluded", bundle.outcome.state)
	}
	for _, want := range []string{"operatorhub.io catalog", "digest-only", "no tag to compare", "make pin-monitoring-catalog", "re-derives", "both directions"} {
		if !strings.Contains(bundle.outcome.reason, want) {
			t.Errorf("the exclusion reason does not name %q: %s", want, bundle.outcome.reason)
		}
	}
}

// TestInventoryRecordsTheBuilderExclusions pins the two new builder
// entries' recorded decision: the route-shim and monitoring builder
// images are excluded per-pin — not folded into the scc-admission
// entry — because each pin is its own layer's constant, deliberately
// independent (same value today, bumpable alone), and each exclusion
// names the scc-admission decision it follows.
func TestInventoryRecordsTheBuilderExclusions(t *testing.T) {
	cases := []struct{ name, enforcing string }{
		{"route-shim builder image", "internal/layers/routeshim/render.go"},
		{"monitoring builder image", "internal/layers/monitoring/monitoringpins/pins.go"},
	}
	for _, tc := range cases {
		var builder entry
		for _, e := range fixtureInventory(t) {
			if e.name == tc.name {
				builder = e
				break
			}
		}
		if builder.name == "" {
			t.Fatalf("no inventory entry named %q", tc.name)
		}
		if builder.check != nil {
			t.Errorf("%s: the entry wires a checker; the recorded decision is an exclusion", tc.name)
		}
		if builder.outcome.state != stateExcluded {
			t.Fatalf("%s: the entry outcome is %v, want excluded", tc.name, builder.outcome.state)
		}
		if !strings.Contains(builder.enforcing, tc.enforcing) {
			t.Errorf("%s: enforcing %q does not name %q", tc.name, builder.enforcing, tc.enforcing)
		}
		for _, want := range []string{"no reviewed source policy", "scc-admission builder exclusion", "bumpable alone"} {
			if !strings.Contains(builder.outcome.reason, want) {
				t.Errorf("%s: the exclusion reason does not name %q: %s", tc.name, want, builder.outcome.reason)
			}
		}
	}
}

// TestInventoryWiresTheLandedCheckers pins the checker wiring: the
// landed source checks are attached to their entries with their own
// host allowlists, and only those. Each wired checker runs through
// the driver's own construction against the canned sources, and
// classifies: eleven current against the real pinned bytes; OLM, the
// Quay :master pins, the tracked payload, the stackrox master-build
// family, the Strimzi catalog server image, and the monitoring
// catalog server and Prometheus operand images drifted — their
// synthetic canned bodies cannot hash to the production reviewed
// digests; and the deployed-image binding unknown — the canned
// graph's tracked node carries the fixture payload, not the
// production recorded identity, and the cross-check refuses to
// compare a deployed pin against an unverified payload.
func TestInventoryWiresTheLandedCheckers(t *testing.T) {
	entries := inventory("v0.33.0", fixturePins(t))
	tr := cannedSourcesTransport(t)
	wantState := map[string]state{
		"openshift/api CRDs (33 consumed manifests)":                       stateCurrent,
		"tracked release payload (the operator layers' provenance source)": stateDrifted,
		"deployed operator images bound to the tracked payload":            stateUnknown,
		"kind node image and kind library":                                 stateCurrent,
		"OLM release and its configmap registry image":                     stateDrifted,
		"platform-objects managed content":                                 stateCurrent,
		"service-ca operator (layer)":                                      stateCurrent,
		"machine-config operator (layer)":                                  stateCurrent,
		"pinned image digest existence (internal/)":                        stateCurrent,
		"StackRox charts (example)":                                        stateCurrent,
		"StackRox master-build family (consumer proof)":                    stateDrifted,
		"CO proof workload image pins (Quay :master feed)":                 stateDrifted,
		"CO proof crane (registry reader)":                                 stateCurrent,
		"Strimzi operator release (example)":                               stateCurrent,
		"Strimzi catalog server image (example)":                           stateDrifted,
		"Strimzi crane (registry reader)":                                  stateCurrent,
		"monitoring crane (registry reader)":                               stateCurrent,
		"monitoring catalog server image":                                  stateDrifted,
		"monitoring Prometheus operand image":                              stateDrifted,
	}
	var wired []string
	for _, e := range entries {
		sc := e.check
		if sc == nil {
			continue
		}
		wired = append(wired, e.name)
		res, err := sc.check(context.Background(), newBoundedClient(tr, sc.hosts...))
		if err != nil {
			t.Fatalf("%s: its wired checker failed: %v", e.name, err)
		}
		if res.state != wantState[e.name] {
			t.Errorf("%s: the wired checker classified %v, want %v (reason %q, details %+v)", e.name, res.state, wantState[e.name], res.reason, res.details)
		}
		if e.outcome.state != stateUnknown {
			t.Errorf("%s: the driver has not run its checker yet, but the entry outcome is %v", e.name, e.outcome.state)
		}
	}
	want := []string{
		"openshift/api CRDs (33 consumed manifests)",
		"tracked release payload (the operator layers' provenance source)",
		"deployed operator images bound to the tracked payload",
		"kind node image and kind library",
		"OLM release and its configmap registry image",
		"platform-objects managed content",
		"service-ca operator (layer)",
		"machine-config operator (layer)",
		"pinned image digest existence (internal/)",
		"StackRox charts (example)",
		"StackRox master-build family (consumer proof)",
		"CO proof workload image pins (Quay :master feed)",
		"CO proof crane (registry reader)",
		"Strimzi operator release (example)",
		"Strimzi catalog server image (example)",
		"Strimzi crane (registry reader)",
		"monitoring crane (registry reader)",
		"monitoring catalog server image",
		"monitoring Prometheus operand image",
	}
	if !slices.Equal(wired, want) {
		t.Errorf("entries carrying a wired checker:\n got  %v\n want %v", wired, want)
	}
}

// TestInventoryNamesExactEnforcingFiles pins the bump-path precision
// (AC-4.1): the enforcing lines name the exact file each moved pin
// lives in, not the package directory around it.
func TestInventoryNamesExactEnforcingFiles(t *testing.T) {
	cases := []struct{ entry, file string }{
		{"openshift/api CRDs (33 consumed manifests)", "internal/layers/openshiftapicrds/pin_gen.go"},
		{"openshift/api CRDs (33 consumed manifests)", "internal/layers/openshiftapicrds/openshiftapicrds.go"},
		{"tracked release payload (the operator layers' provenance source)", "internal/payload/payload.go"},
		{"tracked release payload (the operator layers' provenance source)", "tools/check-pins/cincinnati.go"},
		{"deployed operator images bound to the tracked payload", "internal/payload/payload.go"},
		{"deployed operator images bound to the tracked payload", "internal/layers/serviceca/pins.go"},
		{"deployed operator images bound to the tracked payload", "internal/layers/machineconfig/pins.go"},
		{"deployed operator images bound to the tracked payload", "tools/check-pins/binding.go"},
		{"OLM release and its configmap registry image", "internal/layers/olm/olm.go"},
		{"platform-objects managed content", "internal/layers/platformobjects/pins.go"},
		{"service-ca operator (layer)", "internal/layers/serviceca/pins.go"},
		{"machine-config operator (layer)", "internal/layers/machineconfig/pins.go"},
		{"pinned image digest existence (internal/)", "internal/payload/payload.go"},
		{"pinned image digest existence (internal/)", "internal/layers/sccadmission/render.go"},
		{"pinned image digest existence (internal/)", "internal/verify/compliance/compliance.go"},
		{"StackRox charts (example)", "examples/stackrox/chartpins/pins.go"},
		{"StackRox master-build family (consumer proof)", "internal/verify/stackrox/pins.go"},
		{"CO proof workload image pins (Quay :master feed)", "internal/verify/compliance/pins.go"},
		{"CO proof catalog server image", "internal/verify/compliance/compliance.go"},
		{"CO proof crane (registry reader)", "internal/verify/compliance/pins.go"},
		{"CO proof bundle image (GHCR :latest feed)", "internal/verify/compliance/pins.go"},
		{"Strimzi operator release (example)", "examples/strimzi/strimizipins/pins.go"},
		{"Strimzi catalog server image (example)", "examples/strimzi/strimizipins/pins.go"},
		{"Strimzi crane (registry reader)", "examples/strimzi/strimizipins/pins.go"},
		{"Strimzi bundle and CSV image digests (example)", "examples/strimzi/strimizipins/pins.go"},
		{"monitoring crane (registry reader)", "internal/layers/monitoring/monitoringpins/pins.go"},
		{"monitoring catalog server image", "internal/layers/monitoring/monitoringpins/pins.go"},
		{"monitoring Prometheus operand image", "internal/layers/monitoring/monitoringpins/pins.go"},
		{"monitoring bundle and CSV image digests", "internal/layers/monitoring/monitoringpins/pins.go"},
		{"scc-admission builder image", "internal/layers/sccadmission/render.go"},
		{"route-shim builder image", "internal/layers/routeshim/render.go"},
		{"monitoring builder image", "internal/layers/monitoring/monitoringpins/pins.go"},
		{"kind-ocp release (consumer actions)", ".github/actions/create/action.yml"},
		{"consumer-action toolchain pins (setup-go, checkout, go_version)", ".github/workflows/action-self-test.yaml"},
	}
	for _, tc := range cases {
		var enforcing string
		for _, e := range fixtureInventory(t) {
			if e.name == tc.entry {
				enforcing = e.enforcing
				break
			}
		}
		if enforcing == "" {
			t.Fatalf("no inventory entry named %q", tc.entry)
		}
		if !strings.Contains(enforcing, tc.file) {
			t.Errorf("%s: enforcing %q does not name the exact file %q", tc.entry, enforcing, tc.file)
		}
	}
}

// The split the openshift/api enforcing line must keep: the generated
// pin file carries ModuleVersion, ModuleCommit, and ModuleDigests,
// while CRDSources is hand-maintained in openshiftapicrds.go — a
// review round found the line attributing CRDSources to pin_gen.go,
// sending the maintainer to the wrong file.
func TestInventoryAttributesCRDSourcesToItsFile(t *testing.T) {
	var enforcing string
	for _, e := range fixtureInventory(t) {
		if e.name == "openshift/api CRDs (33 consumed manifests)" {
			enforcing = e.enforcing
			break
		}
	}
	if enforcing == "" {
		t.Fatal("no inventory entry named \"openshift/api CRDs (33 consumed manifests)\"")
	}
	if !strings.Contains(enforcing, "openshiftapicrds.go (CRDSources)") {
		t.Errorf("the enforcing line does not attribute CRDSources to openshiftapicrds.go: %q", enforcing)
	}
	if strings.Contains(enforcing, "ModuleDigests, CRDSources") {
		t.Errorf("the enforcing line still lists CRDSources among the generated pin file's constants: %q", enforcing)
	}
}

// TestInventoryOLMBumpNamesTheDigestTable pins the OLM bump path
// (AC-4.1): the reviewed digests live in the reviewedReleaseDigests
// table — the read path for this tool is the ReviewedReleaseDigests
// accessor, but the maintainer's edit path is the table — and a
// release bump is three edits kept together: DefaultVersion, both
// manifest digests, and DefaultConfigmapRegistryImage tied to that
// release.
func TestInventoryOLMBumpNamesTheDigestTable(t *testing.T) {
	var olmEntry entry
	for _, e := range fixtureInventory(t) {
		if e.name == "OLM release and its configmap registry image" {
			olmEntry = e
		}
	}
	if olmEntry.name == "" {
		t.Fatal("no inventory entry named \"OLM release and its configmap registry image\"")
	}
	for _, want := range []string{"DefaultVersion", "reviewedReleaseDigests", "DefaultConfigmapRegistryImage"} {
		if !strings.Contains(olmEntry.enforcing, want) {
			t.Errorf("OLM enforcing %q does not name %q", olmEntry.enforcing, want)
		}
	}
	for _, want := range []string{
		"DefaultVersion",
		"reviewedReleaseDigests",
		"crds.yaml",
		"olm.yaml",
		"DefaultConfigmapRegistryImage",
		"quay.io",
	} {
		if !strings.Contains(olmEntry.bump, want) {
			t.Errorf("OLM bump %q does not name %q", olmEntry.bump, want)
		}
	}
	// The accessor is this tool's read path, not the maintainer's
	// edit path: pointing the bump at ReviewedReleaseDigests sends the
	// maintainer to a read-only function while the digests stay stale
	// in the table (the review round's finding).
	if strings.Contains(olmEntry.enforcing+olmEntry.bump, "ReviewedReleaseDigests") {
		t.Errorf("the OLM row names the read-only accessor ReviewedReleaseDigests; the digests live in the reviewedReleaseDigests table: enforcing %q, bump %q", olmEntry.enforcing, olmEntry.bump)
	}
}

// TestInventoryReadsEnforcingCode pins the single-source rule
// (AC-1.2): every entry's pin lines are built from the enforcing
// constants, so a duplicated literal here drifts from its constant at
// the next bump and fails this test first. The consumer-action
// entries assert the fixture values — different from the checked-in
// ones — proving those lines come from the files, not from here.
func TestInventoryReadsEnforcingCode(t *testing.T) {
	entries := fixtureInventory(t)
	pinsFor := func(name string) string {
		for _, e := range entries {
			if e.name == name {
				return strings.Join(e.pins, "\n")
			}
		}
		t.Fatalf("no inventory entry named %q", name)
		return ""
	}
	assertContains := func(name, want string) {
		t.Helper()
		if got := pinsFor(name); !strings.Contains(got, want) {
			t.Errorf("%s: pins do not carry the enforcing value %q", name, want)
		}
	}

	assertContains("openshift/api CRDs (33 consumed manifests)",
		openshiftapicrds.ModuleVersion+" (commit "+openshiftapicrds.ModuleCommit+")")
	assertContains("openshift/api CRDs (33 consumed manifests)",
		strconv.Itoa(len(openshiftapicrds.ModuleDigests))+" CRD manifest digests")
	assertContains("tracked release payload (the operator layers' provenance source)", payload.TrackedChannel)
	assertContains("tracked release payload (the operator layers' provenance source)",
		payload.TrackedVersion+" "+payload.TrackedPayload)
	assertContains("deployed operator images bound to the tracked payload",
		payload.TrackedVersion+" "+payload.TrackedPayload)
	assertContains("deployed operator images bound to the tracked payload", serviceca.OperatorImage)
	assertContains("deployed operator images bound to the tracked payload", machineconfig.OperatorImage)
	for _, target := range existenceTargets() {
		assertContains("pinned image digest existence (internal/)", target.ref)
	}
	assertContains("kind node image and kind library", config.DefaultKindNodeImage)
	assertContains("kind node image and kind library", "sigs.k8s.io/kind v0.33.0")
	assertContains("OLM release and its configmap registry image", olm.DefaultVersion)
	assertContains("OLM release and its configmap registry image", olm.DefaultConfigmapRegistryImage)
	for file, digest := range olm.ReviewedReleaseDigests() {
		assertContains("OLM release and its configmap registry image", file+" "+digest[:8]+"…")
	}
	assertContains("platform-objects managed content", platformobjects.KubeAPIServerOperatorCommit)
	assertContains("machine-config operator (layer)", machineconfig.OperatorCommit)
	assertContains("machine-config operator (layer)", machineconfig.OperatorImage)
	assertContains("machine-config operator (layer)", machineconfig.KubeRbacProxyImage)
	assertContains("platform-objects managed content", platformobjects.KubeControllerManagerOperatorCommit)
	assertContains("StackRox charts (example)",
		chartpins.CentralChartVersion+" (sha256 "+chartpins.CentralChartSHA256+")")
	assertContains("StackRox charts (example)",
		chartpins.SecuredChartVersion+" (sha256 "+chartpins.SecuredChartSHA256+")")
	for _, pin := range compliance.ImagePins {
		assertContains("CO proof workload image pins (Quay :master feed)", pin.Floating+" -> "+pin.Digest)
	}
	assertContains("CO proof catalog server image", compliance.DefaultCatalogServerImage)
	assertContains("CO proof crane (registry reader)", compliance.CraneModule+" "+compliance.CraneVersion)
	assertContains("CO proof bundle image (GHCR :latest feed)", compliance.BundleImage)
	assertContains("scc-admission builder image", sccadmission.DefaultBuilderImage)
	assertContains("Strimzi operator release (example)", strimizipins.OperatorVersion)
	assertContains("Strimzi catalog server image (example)", strimizipins.CatalogServerImage)
	assertContains("Strimzi crane (registry reader)", strimizipins.CraneModule+" "+strimizipins.CraneVersion)
	assertContains("Strimzi bundle and CSV image digests (example)", strimizipins.BundleImage)
	assertContains("Strimzi bundle and CSV image digests (example)", strimizipins.KafkaVersion+" -> "+strimizipins.KafkaImage)
	assertContains("monitoring crane (registry reader)", monitoringpins.CraneModule+" "+monitoringpins.CraneVersion)
	assertContains("monitoring catalog server image", monitoringpins.CatalogServerImage)
	assertContains("monitoring Prometheus operand image", monitoringpins.PrometheusImage+" ("+monitoringpins.PrometheusImageTag+")")
	assertContains("monitoring bundle and CSV image digests", monitoringpins.BundleImage)
	assertContains("monitoring bundle and CSV image digests", monitoringpins.OperatorVersion)
	for _, pin := range monitoringpins.ImagePins {
		assertContains("monitoring bundle and CSV image digests", pin.Floating+" -> "+pin.Digest)
	}
	assertContains("route-shim builder image", routeshim.DefaultBuilderImage)
	assertContains("monitoring builder image", monitoringpins.BuilderImage)

	// The consumer-action pins come from the fixture files, whose
	// values differ from the checked-in ones.
	assertContains("kind-ocp release (consumer actions)", "kind_ocp_version default v9.9.9-fixture (testdata/create.action.yml)")
	assertContains("kind-ocp release (consumer actions)", "kind_ocp_version default v9.9.9-fixture (testdata/delete.action.yml)")
	assertContains("consumer-action toolchain pins (setup-go, checkout, go_version)", "go_version default 1.99.0 (testdata/delete.action.yml)")
	assertContains("consumer-action toolchain pins (setup-go, checkout, go_version)",
		"actions/setup-go@ffffffffffffffffffffffffffffffffffffffff (testdata/create.action.yml, testdata/delete.action.yml)")
	assertContains("consumer-action toolchain pins (setup-go, checkout, go_version)",
		"actions/checkout@eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee (testdata/self-test.yaml)")
}
