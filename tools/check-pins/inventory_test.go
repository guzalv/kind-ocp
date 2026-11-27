package main

import (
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
	entries := inventory("v0.33.0")
	var got []string
	for _, e := range entries {
		got = append(got, e.name)
		if len(e.pins) == 0 {
			t.Errorf("%s: no pinned values recorded", e.name)
		}
		if e.enforcing == "" || e.bump == "" {
			t.Errorf("%s: enforcing location and bump instructions must both be set", e.name)
		}
		set := 0
		for _, field := range []bool{e.check != nil, e.excluded != "", e.pending != ""} {
			if field {
				set++
			}
		}
		if set != 1 {
			t.Errorf("%s: exactly one of check, excluded, or pending must be set (got %d)", e.name, set)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("inventory entries:\n got  %v\n want %v", got, want)
	}
}

// TestInventoryReadsEnforcingCode pins the single-source rule
// (AC-1.2): every entry's pin lines are built from the enforcing
// constants, so a duplicated literal here drifts from its constant at
// the next bump and fails this test first.
func TestInventoryReadsEnforcingCode(t *testing.T) {
	pinsFor := func(name string) string {
		for _, e := range inventory("v0.33.0") {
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
	for file, digest := range olm.ReviewedReleaseDigests {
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
}
