package monitoring

import (
	"context"
	"slices"
	"testing"

	"github.com/stackrox/kind-ocp/internal/digestcheck"
	"github.com/stackrox/kind-ocp/internal/layers/monitoring/monitoringpins"
	"github.com/stackrox/kind-ocp/layers"
)

// PinnedImages feeds create's digest preflight: the images the kind
// nodes pull plus the host-pulled builder. BundleImage stays outside:
// create never pulls it.
func TestPinnedImagesCarryTheDeployedPinsAndTheHostPulledBuilder(t *testing.T) {
	images, err := Layer{}.PinnedImages(context.Background(), layers.Env{})
	if err != nil {
		t.Fatal(err)
	}
	want := []layers.PinnedImage{
		{Ref: monitoringpins.CatalogServerImage},
		{Ref: monitoringpins.PrometheusImage},
		{Ref: monitoringpins.OperatorImagePin.DigestRef()},
		{Ref: monitoringpins.ReloaderImagePin.DigestRef()},
		{Ref: monitoringpins.BuilderImage, HostPulled: true},
	}
	if !slices.Equal(images, want) {
		t.Fatalf("PinnedImages = %v, want %v", images, want)
	}
	for _, img := range images {
		if _, _, _, err := digestcheck.PinnedDigestURL(img.Ref); err != nil {
			t.Errorf("the pinned ref %q does not resolve to a digest URL: %v", img.Ref, err)
		}
	}
	if slices.ContainsFunc(images, func(img layers.PinnedImage) bool {
		return img.Ref == monitoringpins.BundleImage
	}) {
		t.Error("PinnedImages carries BundleImage, which create never pulls")
	}
}
