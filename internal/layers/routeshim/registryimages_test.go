package routeshim

import (
	"slices"
	"testing"
)

// HostPulledImages feeds create's digest preflight: the controller
// build's pinned builder, pulled by the host's docker build. The
// builder is the layer's own digest pin, not a setting, so the probe
// always reads the compiled constant.
func TestHostPulledImagesCarryTheCompiledBuilder(t *testing.T) {
	refs, err := Layer{}.HostPulledImages(envWithSettings(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(refs, []string{DefaultBuilderImage}) {
		t.Errorf("HostPulledImages = %v, want the compiled pin", refs)
	}
}
