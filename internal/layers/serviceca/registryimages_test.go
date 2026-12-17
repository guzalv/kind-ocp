package serviceca

import (
	"slices"
	"testing"

	"github.com/stackrox/kind-ocp/layers"
)

// RegistryImages feeds create's digest preflight: the effective
// operator image — the compiled pin or the configured images.operator
// override — which the operator Deployment and its operand both run.
func TestRegistryImagesCarryTheEffectiveOperatorImage(t *testing.T) {
	refs, err := Layer{}.RegistryImages(layers.Env{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(refs, []string{OperatorImage}) {
		t.Errorf("RegistryImages = %v, want the compiled pin", refs)
	}
	env := layers.Env{Settings: settingsFor(t,
		"service-ca:\n  images:\n    operator: "+operatorOverride+"\n")}
	refs, err = Layer{}.RegistryImages(env)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(refs, []string{operatorOverride}) {
		t.Errorf("RegistryImages = %v, want the configured override", refs)
	}
}
