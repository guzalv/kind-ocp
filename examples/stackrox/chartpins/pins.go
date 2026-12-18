// Package chartpins holds the StackRox example's Helm chart pins, in
// their own package so tools/check-pins reads the same values it
// reports. The chart version is the pin; the recorded SHA-256 is a
// drift reference, logged as a warning when the fetched tarball does
// not match (upstream re-publishes tarballs under the same version,
// and the charts deploy tag-floating images, so the digest never
// bounded the deployed bytes; digest enforcement only produced dead
// pins, and silent chart drift is the accepted risk until upstream
// proves the version contract worth more). Bump: record the version
// and digest from https://charts.stackrox.io/index.yaml. The two
// charts release together and stay on the same appVersion.
package chartpins

const (
	// Repository is StackRox's public chart repository.
	Repository = "https://charts.stackrox.io"

	// CentralChartVersion and CentralChartSHA256 pin the
	// stackrox-central-services chart: the version is the pin, the
	// SHA-256 is a recorded drift reference. 500.0.2 (appVersion
	// 5.0.2); under the version pin a re-publish logs a drift
	// warning and proceeds instead of failing the run.
	CentralChartVersion = "500.0.2"
	CentralChartSHA256  = "d0a5db4a1e775293185532a6f40d7722539109a92b60d6f18ebe00c6f3b46b9c"

	// SecuredChartVersion and SecuredChartSHA256 pin the
	// stackrox-secured-cluster-services chart the same way (version
	// pin, drift-reference digest), bumped with the central chart's
	// 500.0.2 (one appVersion).
	SecuredChartVersion = "500.0.2"
	SecuredChartSHA256  = "4169fc8847ae798e0a4de374f53dc9640269d2021288d527fde5032a5cf2d732"
)
