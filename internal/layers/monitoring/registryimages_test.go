package monitoring

import (
	"slices"
	"testing"

	"github.com/stackrox/kind-ocp/internal/digestcheck"
	"github.com/stackrox/kind-ocp/internal/layers/monitoring/monitoringpins"
	"github.com/stackrox/kind-ocp/layers"
)

// RegistryImages feeds create's digest preflight: the catalog server
// and Prometheus the layer deploys, the operator and reloader digests
// the committed CSV carries, and the exporter build's pinned builder.
// BundleImage — the content source the committed catalog was extracted
// from — stays outside: create never pulls it.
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
		monitoringpins.BuilderImage,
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
}
