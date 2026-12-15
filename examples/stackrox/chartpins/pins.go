// Package chartpins holds the StackRox example's Helm chart pins, in
// their own package so tools/check-pins reads the same values it
// reports. The chart version is the pin; the recorded SHA-256 is a
// drift reference, logged as a warning when the fetched tarball does
// not match (upstream re-publishes tarballs under the same version,
// so digest enforcement only produced dead pins — and the charts
// deploy tag-floating images, so the digest never bounded the
// deployed bytes). Digest enforcement was dropped by decision
// 2026-12-15: silent chart drift is the accepted risk until upstream
// proves the version contract worth more. Bump: record the version
// and digest from https://charts.stackrox.io/index.yaml. The two
// charts release together and stay on the same appVersion.
package chartpins

const (
	// Repository is StackRox's public chart repository.
	Repository = "https://charts.stackrox.io"

	// CentralChartVersion and CentralChartSHA256 pin the
	// stackrox-central-services chart: the version is the pin, the
	// SHA-256 is a recorded drift reference. 500.0.1 (appVersion
	// 5.0.1), recorded 2026-12-15 from the index's current entries.
	// Upstream re-published 500.0.1 on 12-10 and 12-15 (and 500.0.0 on
	// 12-08); under the version pin a re-publish logs a drift warning
	// and proceeds instead of failing the run.
	CentralChartVersion = "500.0.1"
	CentralChartSHA256  = "00d6bda75d69291a1cb86b0a787f2990a79dd157548dd2227ca12b65c102e9b3"

	// SecuredChartVersion and SecuredChartSHA256 pin the
	// stackrox-secured-cluster-services chart the same way (version
	// pin, drift-reference digest), bumped with the central chart's
	// 500.0.1 (one appVersion, recorded 2026-12-15 with the central
	// chart's re-publish).
	SecuredChartVersion = "500.0.1"
	SecuredChartSHA256  = "59258cc6f34dfb4543cfa7285e42770fff05f88fe418ef1b2d2614f700f479b5"
)
