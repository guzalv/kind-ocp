package main

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/guzalv/kind-ocp/config"
	"github.com/guzalv/kind-ocp/examples/stackrox/chartpins"
	"github.com/guzalv/kind-ocp/internal/layers/olm"
	"github.com/guzalv/kind-ocp/internal/layers/openshiftapicrds"
	"github.com/guzalv/kind-ocp/internal/layers/platformobjects"
	"github.com/guzalv/kind-ocp/internal/layers/sccadmission"
	"github.com/guzalv/kind-ocp/internal/verify/compliance"
)

// fixtureInventory builds the inventory over the testdata fixtures,
// whose pin values deliberately differ from the checked-in ones. No
// source checker is wired: the entries carry their placeholder
// outcomes, the shape the driver sees before it runs the checks.
func fixtureInventory(t *testing.T) []entry {
	t.Helper()
	return inventory("v0.33.0", fixturePins(t), checkers{})
}

// TestInventoryEntrySet pins the inventory: every entry the report
// must carry, in order, each well-formed. Removing or renaming an
// entry fails here (AC-1.1, AC-1.4).
func TestInventoryEntrySet(t *testing.T) {
	want := []string{
		"openshift/api CRDs (18 consumed manifests)",
		"kind node image and kind library",
		"OLM release and its configmap registry image",
		"platform-objects managed content",
		"StackRox charts (example)",
		"CO proof workload image pins (Quay :master feed)",
		"CO proof catalog server image",
		"CO proof crane (registry reader)",
		"CO proof bundle image (GHCR :latest feed)",
		"scc-admission builder image",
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
		// Checkers not yet landed (increments 3-4): every entry is
		// unknown with the note naming its increment, or excluded
		// with the recorded reason; a wired entry carries the
		// not-run placeholder its driver overwrites.
		switch e.outcome.state {
		case stateUnknown, stateExcluded:
			if e.outcome.reason == "" {
				t.Errorf("%s: outcome %d carries no reason", e.name, e.outcome.state)
			}
		default:
			t.Errorf("%s: outcome is %v; without running a checker it must be unknown or excluded", e.name, e.outcome.state)
		}
		if len(e.outcome.details) != 0 {
			t.Errorf("%s: outcome carries drift details with no checker run", e.name)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("inventory entries:\n got  %v\n want %v", got, want)
	}
}

// TestInventoryWiresTheLandedCheckers pins the checker wiring: the two
// landed source checks are attached to their entries, and only those
// (an excluded or pending entry wires no checker).
func TestInventoryWiresTheLandedCheckers(t *testing.T) {
	var ranOpenshiftAPI, ranPlatformObjects bool
	entries := inventory("v0.33.0", fixturePins(t), checkers{
		openshiftAPI: func(context.Context) (result, error) {
			ranOpenshiftAPI = true
			return result{state: stateCurrent}, nil
		},
		platformObjects: func(context.Context) (result, error) {
			ranPlatformObjects = true
			return result{state: stateCurrent}, nil
		},
	})
	for _, e := range entries {
		if e.check == nil {
			continue
		}
		res, err := e.check(context.Background())
		if err != nil {
			t.Fatalf("%s: its wired checker failed: %v", e.name, err)
		}
		if res.state != stateCurrent || e.outcome.state != stateUnknown {
			t.Errorf("%s: the driver has not run its checker yet, but the outcomes are %v then %v", e.name, res.state, e.outcome.state)
		}
	}
	if !ranOpenshiftAPI || !ranPlatformObjects {
		t.Errorf("the wired checkers did not both run through the inventory entries (api=%v platform=%v)", ranOpenshiftAPI, ranPlatformObjects)
	}
	// Exactly the two landed entries carry checkers.
	wired := 0
	for _, e := range entries {
		if e.check != nil {
			wired++
		}
	}
	if wired != 2 {
		t.Errorf("%d inventory entries carry a wired checker, want the two landed ones", wired)
	}
}

// TestInventoryNamesExactEnforcingFiles pins the bump-path precision
// (AC-4.1): the enforcing lines name the exact file each moved pin
// lives in, not the package directory around it.
func TestInventoryNamesExactEnforcingFiles(t *testing.T) {
	cases := []struct{ entry, file string }{
		{"OLM release and its configmap registry image", "internal/layers/olm/olm.go"},
		{"platform-objects managed content", "internal/layers/platformobjects/pins.go"},
		{"StackRox charts (example)", "examples/stackrox/chartpins/pins.go"},
		{"CO proof workload image pins (Quay :master feed)", "internal/verify/compliance/pins.go"},
		{"CO proof catalog server image", "internal/verify/compliance/compliance.go"},
		{"CO proof crane (registry reader)", "internal/verify/compliance/pins.go"},
		{"CO proof bundle image (GHCR :latest feed)", "internal/verify/compliance/pins.go"},
		{"scc-admission builder image", "internal/layers/sccadmission/render.go"},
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

	assertContains("openshift/api CRDs (18 consumed manifests)",
		openshiftapicrds.ModuleVersion+" (commit "+openshiftapicrds.ModuleCommit+")")
	assertContains("openshift/api CRDs (18 consumed manifests)",
		strconv.Itoa(len(openshiftapicrds.ModuleDigests))+" CRD manifest digests")
	assertContains("kind node image and kind library", config.DefaultKindNodeImage)
	assertContains("kind node image and kind library", "sigs.k8s.io/kind v0.33.0")
	assertContains("OLM release and its configmap registry image", olm.DefaultVersion)
	assertContains("OLM release and its configmap registry image", olm.DefaultConfigmapRegistryImage)
	for file, digest := range olm.ReviewedReleaseDigests() {
		assertContains("OLM release and its configmap registry image", file+" "+digest[:8]+"…")
	}
	assertContains("platform-objects managed content", platformobjects.KubeAPIServerOperatorCommit)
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
