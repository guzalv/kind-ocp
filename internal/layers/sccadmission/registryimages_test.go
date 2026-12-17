package sccadmission

import (
	"slices"
	"testing"
)

// RegistryImages feeds create's digest preflight: the webhook build's
// effective pinned builder — the compiled pin or the configured
// builderImage override. The webhook itself is built locally and
// never pulled.
func TestRegistryImagesCarryTheEffectiveBuilderImage(t *testing.T) {
	refs, err := Layer{}.RegistryImages(envWithSettings(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(refs, []string{DefaultBuilderImage}) {
		t.Errorf("RegistryImages = %v, want the compiled pin", refs)
	}
	const mirror = "registry.example.com/mirror/golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280"
	refs, err = Layer{}.RegistryImages(envWithSettings(t, "scc-admission:\n  builderImage: "+mirror+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(refs, []string{mirror}) {
		t.Errorf("RegistryImages = %v, want the configured override", refs)
	}
}
