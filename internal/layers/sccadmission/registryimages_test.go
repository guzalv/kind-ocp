package sccadmission

import (
	"slices"
	"testing"
)

// HostPulledImages feeds create's digest preflight: the webhook
// build's effective pinned builder — the compiled pin or the
// configured builderImage override — pulled by the host's docker
// build, not by the cluster's nodes. The webhook itself is built
// locally and never pulled.
func TestHostPulledImagesCarryTheEffectiveBuilderImage(t *testing.T) {
	refs, err := Layer{}.HostPulledImages(envWithSettings(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(refs, []string{DefaultBuilderImage}) {
		t.Errorf("HostPulledImages = %v, want the compiled pin", refs)
	}
	const mirror = "registry.example.com/mirror/golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280"
	refs, err = Layer{}.HostPulledImages(envWithSettings(t, "scc-admission:\n  builderImage: "+mirror+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(refs, []string{mirror}) {
		t.Errorf("HostPulledImages = %v, want the configured override", refs)
	}
}
