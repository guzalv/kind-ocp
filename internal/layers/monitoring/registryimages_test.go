package monitoring

import (
	"slices"
	"testing"

	"github.com/stackrox/kind-ocp/internal/digestcheck"
	"github.com/stackrox/kind-ocp/internal/layers/monitoring/monitoringpins"
	"github.com/stackrox/kind-ocp/layers"
)

// RegistryImages feeds create's digest preflight with the images the
// cluster's nodes pull: the catalog server and Prometheus the layer
// deploys, and the operator and reloader digests the committed CSV
// carries. BundleImage — the content source the committed catalog was
// extracted from — stays outside: create never pulls it. The
// exporter's pinned builder is a host pull (HostPulledImages).
func TestRegistryImagesCarryTheDeployedPins(t *testing.T) {
	refs, err := Layer{}.RegistryImages(layers.Env{})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		monitoringpins.CatalogServerImage,
		monitoringpins.PrometheusImage,
		monitoringpins.OperatorImagePin.DigestRef(),
		monitoringpins.ReloaderImagePin.DigestRef(),
	}
	if !slices.Equal(refs, want) {
		t.Fatalf("RegistryImages = %v, want %v", refs, want)
	}
	for _, ref := range refs {
		if _, _, _, err := digestcheck.PinnedDigestURL(ref); err != nil {
			t.Errorf("the pinned ref %q does not resolve to a digest URL: %v", ref, err)
		}
	}
	if slices.Contains(refs, monitoringpins.BundleImage) {
		t.Error("RegistryImages carries BundleImage, which create never pulls")
	}
	if slices.Contains(refs, monitoringpins.BuilderImage) {
		t.Error("RegistryImages carries the exporter builder, which the host's docker build pulls, not the cluster's nodes")
	}
}

// HostPulledImages feeds create's digest preflight with the exporter
// build's pinned builder: the host's docker build pulls it, whose
// credential store may authenticate where the probe's anonymous read
// cannot.
func TestHostPulledImagesCarryTheBuilder(t *testing.T) {
	refs, err := Layer{}.HostPulledImages(layers.Env{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(refs, []string{monitoringpins.BuilderImage}) {
		t.Errorf("HostPulledImages = %v, want the pinned builder", refs)
	}
}
