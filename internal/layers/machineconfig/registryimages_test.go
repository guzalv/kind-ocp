package machineconfig

import (
	"slices"
	"testing"

	"github.com/stackrox/kind-ocp/layers"
)

// RegistryImages feeds create's digest preflight: the effective
// operator image and its kube-rbac-proxy sidecar — the compiled pins
// or the configured images.operator and images.kubeRbacProxy
// overrides.
func TestRegistryImagesCarryTheEffectiveImages(t *testing.T) {
	refs, err := Layer{}.RegistryImages(layers.Env{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(refs, []string{OperatorImage, KubeRbacProxyImage}) {
		t.Errorf("RegistryImages = %v, want the compiled pins", refs)
	}
	env := layers.Env{Settings: settingsFor(t,
		"machine-config:\n  images:\n    operator: "+operatorOverride+"\n    kubeRbacProxy: "+sidecarOverride+"\n")}
	refs, err = Layer{}.RegistryImages(env)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(refs, []string{operatorOverride, sidecarOverride}) {
		t.Errorf("RegistryImages = %v, want the configured overrides", refs)
	}
}
