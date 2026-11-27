// Package chartpins holds the StackRox example's Helm chart pins: the
// public chart repository the example fetches from and the two pinned
// charts it deploys. The pins live in their own package — the example
// itself is a command (package main), and tools/check-pins reads the
// same values it enforces.
//
// The chart tarballs are the pinned unit: each is fetched from the
// repository at a recorded version and verified against a reviewed
// SHA-256 digest before anything reads it (a chart repository, like a
// GitHub release asset, can re-publish the same version). The images
// the charts reference are the released public tags of the appVersion
// (quay.io/stackrox-io/main:5.0.0, central-db:5.0.0, …): the chart
// owns them, so a chart bump is an image bump.
//
// Bump procedure: pick a released version, take its digest from the
// repository's index.yaml (https://charts.stackrox.io/index.yaml),
// record both here, and run the example once. The two charts are
// released together per StackRox version and should stay on the same
// appVersion.
package chartpins

const (
	// Repository is StackRox's public chart repository.
	Repository = "https://charts.stackrox.io"

	// CentralChartVersion and CentralChartSHA256 pin the
	// stackrox-central-services chart: its version in the repository
	// and the SHA-256 of its tarball.
	CentralChartVersion = "500.0.0"
	CentralChartSHA256  = "4a39146348a3419e7024f18841a81c50a20cbccb4aa3263fedda7936942484c2"

	// SecuredChartVersion and SecuredChartSHA256 pin the
	// stackrox-secured-cluster-services chart the same way.
	SecuredChartVersion = "500.0.0"
	SecuredChartSHA256  = "db9a1f31dd48bd0f45610adadd74b3e541890df9111eaa4cbd619fac2254e788"
)
