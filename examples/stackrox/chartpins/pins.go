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
	// The 500.0.0 tarball was re-published upstream on 2026-12-08 (the
	// day 500.0.1 shipped), so the same-tag bytes moved under the pin;
	// these digests are the index's current entries for 500.0.0,
	// re-recorded 2026-12-09 per the bump procedure above.
	CentralChartVersion = "500.0.0"
	CentralChartSHA256  = "c5b54741ca4e47318731d95baab258bdbf5c22005c9b74633ed7ab6270d84bbd"

	// SecuredChartVersion and SecuredChartSHA256 pin the
	// stackrox-secured-cluster-services chart the same way, re-recorded
	// with the central chart's 2026-12-09 repin.
	SecuredChartVersion = "500.0.0"
	SecuredChartSHA256  = "549496a0801bd24475341ebb1844d998f2941d8a902ccf782573b9c7ca4a8c9d"
)
