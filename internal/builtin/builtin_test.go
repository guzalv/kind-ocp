package builtin

import (
	"slices"
	"testing"

	"github.com/guzalv/kind-ocp/layers"
)

// Registration order is the apply order for profile "full"; pinned so
// every added layer extends it deliberately.
func TestRegistrationOrder(t *testing.T) {
	reg := NewRegistry()
	want := []string{"config-openshift", "node-labels", "olm", "openshift-api-crds", "platform-objects", "scc-admission", "service-ca", "machine-config", "route-shim", "monitoring"}
	if got := reg.Names(); !slices.Equal(got, want) {
		t.Errorf("builtin registry = %v, want %v", got, want)
	}
	for _, name := range want {
		if _, ok := reg.Get(name); !ok {
			t.Errorf("layer %q is not registered", name)
		}
	}
	if _, ok := reg.Get("no-such-layer"); ok {
		t.Error("Get(no-such-layer) reported found")
	}
	if _, err := layers.LayerNamesForProfile(reg, layers.ProfileFull, nil); err != nil {
		t.Errorf("resolving profile full: %v", err)
	}
}

// Exactly the three layers that build images carry the
// ImageBuildingLayer marker: create's buildx gate fires on the
// marker, so a new image-building layer without it would silently
// skip the check.
func TestImageBuildingLayers(t *testing.T) {
	reg := NewRegistry()
	want := []string{"monitoring", "route-shim", "scc-admission"}
	var got []string
	for _, name := range reg.Names() {
		l, _ := reg.Get(name)
		if _, ok := l.(layers.ImageBuildingLayer); ok {
			got = append(got, name)
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("image-building layers = %v, want %v", got, want)
	}
}
