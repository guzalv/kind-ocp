// Package chartpins holds the StackRox example's Helm chart pins, in
// their own package so tools/check-pins reads the same values it
// enforces. The chart tarballs are the pinned unit — the repository
// can re-publish the same version — so each is verified against a
// recorded SHA-256 digest, and a chart bump is an image bump (the
// chart owns the appVersion's public image tags). Bump: record the
// version and digest from https://charts.stackrox.io/index.yaml. The
// two charts release together and stay on the same appVersion.
package chartpins

const (
	// Repository is StackRox's public chart repository.
	Repository = "https://charts.stackrox.io"

	// CentralChartVersion and CentralChartSHA256 pin the
	// stackrox-central-services chart: version and tarball SHA-256.
	CentralChartVersion = "500.0.0"
	CentralChartSHA256  = "4a39146348a3419e7024f18841a81c50a20cbccb4aa3263fedda7936942484c2"

	// SecuredChartVersion and SecuredChartSHA256 pin the
	// stackrox-secured-cluster-services chart the same way.
	SecuredChartVersion = "500.0.0"
	SecuredChartSHA256  = "db9a1f31dd48bd0f45610adadd74b3e541890df9111eaa4cbd619fac2254e788"
)
