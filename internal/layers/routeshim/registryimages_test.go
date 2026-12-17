package routeshim

import (
	"context"
	"slices"
	"testing"

	"github.com/stackrox/kind-ocp/layers"
)

// PinnedImages feeds create's digest preflight: the controller build's
// pinned builder, pulled by the host's docker build. The builder is
// the layer's own digest pin, not a setting, so the probe always reads
// the compiled constant.
func TestPinnedImagesCarryTheCompiledBuilder(t *testing.T) {
	images, err := Layer{}.PinnedImages(context.Background(), envWithSettings(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(images, []layers.PinnedImage{{Ref: DefaultBuilderImage, HostPulled: true}}) {
		t.Errorf("PinnedImages = %v, want the compiled pin host-pulled", images)
	}
}
