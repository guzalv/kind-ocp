package olm

import (
	"slices"
	"testing"
)

// RegistryImages feeds create's digest preflight: the effective
// configmap registry image — the compiled pin or the configured
// override — is what the probe resolves.
func TestRegistryImagesCarryTheEffectiveConfigmapRegistryImage(t *testing.T) {
	refs, err := Layer{}.RegistryImages(envWithSettings(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(refs, []string{DefaultConfigmapRegistryImage}) {
		t.Errorf("RegistryImages = %v, want the compiled pin", refs)
	}
	const mirror = "quay.io/example/mirror-configmap-registry@sha256:0000000000000000000000000000000000000000000000000000000000000000"
	refs, err = Layer{}.RegistryImages(envWithSettings(t, "olm:\n  configmapRegistryImage: "+mirror+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(refs, []string{mirror}) {
		t.Errorf("RegistryImages = %v, want the configured override", refs)
	}
}
