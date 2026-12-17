package sccadmission

import (
	"context"
	"slices"
	"testing"

	"github.com/stackrox/kind-ocp/layers"
)

// PinnedImages feeds create's digest preflight: the webhook build's
// effective pinned builder — the compiled pin or the configured
// builderImage override — pulled by the host's docker build, not by
// the cluster's nodes, so it carries HostPulled. The webhook itself is
// built locally and never pulled.
func TestPinnedImagesCarryTheEffectiveBuilderImage(t *testing.T) {
	images, err := Layer{}.PinnedImages(context.Background(), envWithSettings(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(images, []layers.PinnedImage{{Ref: DefaultBuilderImage, HostPulled: true}}) {
		t.Errorf("PinnedImages = %v, want the compiled pin host-pulled", images)
	}
	const mirror = "registry.example.com/mirror/golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280"
	images, err = Layer{}.PinnedImages(context.Background(), envWithSettings(t, "scc-admission:\n  builderImage: "+mirror+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(images, []layers.PinnedImage{{Ref: mirror, HostPulled: true}}) {
		t.Errorf("PinnedImages = %v, want the configured override host-pulled", images)
	}
}
