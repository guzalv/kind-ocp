package machineconfig

import (
	"context"
	"slices"
	"testing"

	"github.com/stackrox/kind-ocp/layers"
)

// PinnedImages feeds create's digest preflight: the effective operator
// image and its kube-rbac-proxy sidecar — the compiled pins or the
// configured images.operator and images.kubeRbacProxy overrides. The
// kind nodes pull both at rollout, so neither carries HostPulled.
func TestPinnedImagesCarryTheEffectiveImages(t *testing.T) {
	images, err := Layer{}.PinnedImages(context.Background(), layers.Env{})
	if err != nil {
		t.Fatal(err)
	}
	want := []layers.PinnedImage{
		{Ref: OperatorImage},
		{Ref: KubeRbacProxyImage},
	}
	if !slices.Equal(images, want) {
		t.Errorf("PinnedImages = %v, want the compiled pins", images)
	}
	env := layers.Env{Settings: settingsFor(t,
		"machine-config:\n  images:\n    operator: "+operatorOverride+"\n    kubeRbacProxy: "+sidecarOverride+"\n")}
	images, err = Layer{}.PinnedImages(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	want = []layers.PinnedImage{
		{Ref: operatorOverride},
		{Ref: sidecarOverride},
	}
	if !slices.Equal(images, want) {
		t.Errorf("PinnedImages = %v, want the configured overrides", images)
	}
}
