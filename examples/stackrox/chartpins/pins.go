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
	// 500.0.1 (appVersion 5.0.1), recorded 2026-12-15 from the
	// index's current entries per the bump procedure above — the
	// third recording of 500.0.1: upstream re-published the same
	// version 2026-12-10 (after the 500.0.0 re-publish of 12-08)
	// and again on 12-15; each re-publish replaces the tarball
	// bytes under the same version, so this pin is expected to die
	// whenever StackRox churns the repo again.
	CentralChartVersion = "500.0.1"
	CentralChartSHA256  = "00d6bda75d69291a1cb86b0a787f2990a79dd157548dd2227ca12b65c102e9b3"

	// SecuredChartVersion and SecuredChartSHA256 pin the
	// stackrox-secured-cluster-services chart the same way, bumped
	// with the central chart's 500.0.1 (one appVersion, recorded
	// 2026-12-15 with the central chart's re-publish).
	SecuredChartVersion = "500.0.1"
	SecuredChartSHA256  = "59258cc6f34dfb4543cfa7285e42770fff05f88fe418ef1b2d2614f700f479b5"
)
