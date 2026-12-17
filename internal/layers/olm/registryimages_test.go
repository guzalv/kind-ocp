package olm

import (
	"slices"
	"strings"
	"testing"
)

// RegistryImages feeds create's digest preflight: the operator image
// the release's Deployments actually pull — the compiled mirror for
// the default release. The configmap-registry image never enters the
// probe set: no built-in target creates a ConfigMap-based
// CatalogSource, so a create never pulls it (the staleness gate still
// resolves the pin).
func TestRegistryImagesCarryTheDeployedOperatorImage(t *testing.T) {
	refs, err := Layer{}.RegistryImages(envWithSettings(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(refs, []string{DefaultOperatorImage}) {
		t.Errorf("RegistryImages = %v, want the compiled operator pin %q", refs, DefaultOperatorImage)
	}

	// A configmap-registry override is not a probe target: the probe
	// set stays the operator image alone.
	const mirror = "quay.io/example/mirror-configmap-registry@sha256:0000000000000000000000000000000000000000000000000000000000000000"
	refs, err = Layer{}.RegistryImages(envWithSettings(t, "olm:\n  configmapRegistryImage: "+mirror+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(refs, []string{DefaultOperatorImage}) {
		t.Errorf("RegistryImages = %v, want the operator pin alone (the configmap-registry override is never pulled)", refs)
	}
	if slices.Contains(refs, mirror) {
		t.Errorf("RegistryImages carries the configmap-registry override %q, which create never pulls", mirror)
	}
}

// An overridden release's operator image rides its own digest-verified
// manifests, which nothing can read at plan time, so an override
// contributes no probe target — the compiled mirror belongs to the
// default release alone, and probing it for an override would refuse
// healthy creates when the default's image dies.
func TestRegistryImagesSkipAnOverriddenRelease(t *testing.T) {
	override := "olm:\n  version: v0.28.0\n  crdManifestsDigest: " + strings.Repeat("a", 64) + "\n  olmManifestsDigest: " + strings.Repeat("b", 64) + "\n"
	refs, err := Layer{}.RegistryImages(envWithSettings(t, override))
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 0 {
		t.Errorf("RegistryImages = %v, want no probe target for an overridden release", refs)
	}
}
