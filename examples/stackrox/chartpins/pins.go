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
	// 500.0.1 (appVersion 5.0.1), recorded 2026-12-10 from the
	// index's current entries per the bump procedure above — the
	// first plain-version bump off 500.0.0, whose tarballs had
	// been re-published under the same tag 2026-12-08 and
	// re-recorded 2026-12-09 before this bump superseded them.
	CentralChartVersion = "500.0.1"
	CentralChartSHA256  = "f8f833aee8bffef40f84cf89d048492a04dfbd6436099d914036ad14a5b18440"

	// SecuredChartVersion and SecuredChartSHA256 pin the
	// stackrox-secured-cluster-services chart the same way, bumped
	// with the central chart's 500.0.1 (one appVersion, recorded
	// 2026-12-10).
	SecuredChartVersion = "500.0.1"
	SecuredChartSHA256  = "b6fe4a9753360f1b82be4e4822c133aee64735bf6c98f764d1d5e9bbefd0ff92"
)
