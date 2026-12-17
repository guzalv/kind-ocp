package routeshim

import (
	"slices"
	"testing"
)

// RegistryImages feeds create's digest preflight: the controller
// build's pinned builder. The builder is the layer's own digest pin,
// not a setting, so the probe always reads the compiled constant.
func TestRegistryImagesCarryTheCompiledBuilder(t *testing.T) {
	refs, err := Layer{}.RegistryImages(envWithSettings(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(refs, []string{DefaultBuilderImage}) {
		t.Errorf("RegistryImages = %v, want the compiled pin", refs)
	}
}
