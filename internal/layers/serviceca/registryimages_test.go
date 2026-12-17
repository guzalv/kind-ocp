package serviceca

import (
	"context"
	"slices"
	"testing"

	"github.com/stackrox/kind-ocp/layers"
)

// PinnedImages feeds create's digest preflight: the effective operator
// image — the compiled pin or the configured images.operator override
// — which the operator Deployment and its operand both run. The kind
// nodes pull it at rollout, so it never carries HostPulled.
func TestPinnedImagesCarryTheEffectiveOperatorImage(t *testing.T) {
	images, err := Layer{}.PinnedImages(context.Background(), layers.Env{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(images, []layers.PinnedImage{{Ref: OperatorImage}}) {
		t.Errorf("PinnedImages = %v, want the compiled pin", images)
	}
	env := layers.Env{Settings: settingsFor(t,
		"service-ca:\n  images:\n    operator: "+operatorOverride+"\n")}
	images, err = Layer{}.PinnedImages(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(images, []layers.PinnedImage{{Ref: operatorOverride}}) {
		t.Errorf("PinnedImages = %v, want the configured override", images)
	}
}
