// Package monitoringpins holds the monitoring layer's pins, in their
// own package so the layer, its catalog assembly, the regeneration
// tool (tools/pin-monitoring-catalog), and tools/check-pins read the
// same values. All pins are immutable digests or exact versions; the
// regeneration tool verifies every image that runs on a cluster (and
// the exporter's builder) carries linux/amd64 and linux/arm64 before
// it writes anything.
//
// Bump: resolve the new operatorhub.io bundle digest (the prometheus
// package's beta channel head in the operatorhub.io catalog), edit the
// constants below, run `make pin-monitoring-catalog`, commit the
// regenerated manifests, then delete and re-create the clusters before
// running create again: the layer's binding gate refuses a cluster
// whose catalog server was staged from different bytes, so a pin bump
// is delete-and-recreate by design. The CSV version and the image
// digests must move together: the tool refuses a bundle whose CSV
// version disagrees with OperatorVersion, and the assembly refuses
// committed manifests whose image references disagree with ImagePins.
package monitoringpins

import "strings"

const (
	// CraneModule and CraneVersion pin the one external tool the
	// regeneration reads the registries through. `go install` with
	// GOBIN pointed at a private directory resolves exactly that
	// version and verifies its checksums against the module proxy's
	// database. The value matches the CO proof's and the Strimzi
	// example's crane pins (same tool, same GO-2026-6865 advisory, no
	// reachable path in this use); this layer carries its own copy so
	// the three pins can bump independently, and each is covered by
	// its own staleness entry. The advisory was reassessed at
	// v0.22.1, 2026-12-04: the release still pins compress v1.19.2
	// (fix is v1.20.2), and this layer's reads stay gzip-only, so the
	// claim holds.
	CraneModule  = "github.com/google/go-containerregistry/cmd/crane"
	CraneVersion = "v0.22.1"

	// BundleImage is the digest-pinned operatorhub.io bundle the
	// committed catalog manifests are extracted from — the digest the
	// operatorhub.io catalog itself records for the prometheus
	// package's beta channel head (prometheusoperator.v0.70.0,
	// live-probed 2026-12-02). The bundle is a single-platform content
	// source the regeneration tool reads, never an image a cluster
	// runs; its /manifests content is platform-independent YAML, and
	// the extraction hash-verifies the manifest bytes against this
	// digest before anything is pulled.
	BundleImage = "quay.io/operatorhubio/prometheus@sha256:edcb67e47492dd9455a46340ebecd848abf0549911a94722be0510e28c89bdf8"

	// OperatorVersion is the CSV version inside the pinned bundle. The
	// regeneration tool refuses a bundle whose CSV version disagrees
	// with it, and the catalog assembly refuses committed manifests
	// that disagree, so the pin table cannot drift from the committed
	// content.
	OperatorVersion = "0.70.0"

	// CatalogServerImage is the digest-pinned image the layer's
	// catalog server runs: the operator-registry release the pinned
	// OLM release's own configmap-registry image rides (the plain opm
	// image — multi-arch where the configmap-operator-registry image
	// publishes no arm64), carrying /usr/bin/opm and
	// /usr/bin/grpc_health_probe as a non-root user. The same pin the
	// Strimzi example and the CO proof run; this layer's own constant,
	// bumpable alone.
	CatalogServerImage = "quay.io/operator-framework/opm:v1.73.0@sha256:e5a6220603fb4504d58c6e3e488386b817e3695c906a62ee0370b5faedc3799a"

	// PrometheusImage is the digest-pinned Prometheus the layer's one
	// instance runs. The operator's compatibility matrix at this
	// bundle pin resolves v2.48.0 (its last matrix entry, read from
	// the pinned operator's source), so the image and the operator's
	// own default version agree; the render sets spec.image to this
	// reference so the operand never floats. PrometheusImageTag
	// records the floating form for the staleness check.
	PrometheusImage    = "quay.io/prometheus/prometheus@sha256:b440bc0e8aa5bab44a782952c09516b6a50f9d7b2325c1ffafac7bc833298e2e"
	PrometheusImageTag = "v2.48.0"

	// BuilderImage is the pinned builder stage of the proof exporter
	// image's docker build — the image's only pinned external input.
	// The digest is the multi-arch index of the golang toolchain this
	// module builds with, so the exporter compiles with the toolchain
	// that tests it. This layer's own pin, independent of
	// scc-admission's and route-shim's (same value today, bumpable
	// alone). Bump it together with go.mod's Go version; the image tag
	// derives from the rendered Dockerfile, so a bump rolls the image.
	BuilderImage = "docker.io/library/golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280"
)

// ImagePin rewrites one floating image reference, wherever it appears
// in the bundle manifests, to an immutable digest.
type ImagePin struct {
	Floating string
	Digest   string
}

// DigestRef renders one pin as the immutable reference it rewrites to.
func (p ImagePin) DigestRef() string {
	rest, _, _ := strings.Cut(p.Floating, "@")
	rest, _, _ = strings.Cut(rest, ":")
	return rest + "@" + p.Digest
}

// OperatorImagePin is the operator Deployment's own image: the
// binary the CSV's one container runs. Named, not only a row of the
// rewrite table, because the slot carries exactly this pin — the
// catalog validator requires the committed CSV's operator container
// to run this digest, so a role swap (the reloader's digest in the
// operator slot) is a refusal at assembly time, not a silently wrong
// binary.
var OperatorImagePin = ImagePin{
	Floating: "quay.io/prometheus-operator/prometheus-operator:v0.70.0",
	Digest:   "sha256:5ce078d4cd5d0b39bbb2d323a7902eb05680276e25a041115db9128f61b451c8",
}

// ReloaderImagePin is the config-reloader image, carried inside the
// operator Deployment's args (--prometheus-config-reloader): the
// image injected into every Prometheus pod the operator creates.
// Named for the same reason as OperatorImagePin — the argument's
// value carries exactly this pin, and the validator refuses any
// other digest behind it.
var ReloaderImagePin = ImagePin{
	Floating: "quay.io/prometheus-operator/prometheus-config-reloader:v0.70.0",
	Digest:   "sha256:e20576b76ffd85d2a28d62809092f47b339737320e80646ec6d0e7ac0f4c8e43",
}

// ImagePins is the rewrite table: the CSV's floating image references,
// closed to immutable digests in the committed manifests before
// anything is applied — the CO proof's compare-and-rewrite pattern.
// Every entry's digest is verified to be a manifest list carrying
// linux/amd64 and linux/arm64 before the rewritten manifests are
// written, and verified again to be what the floating tag resolves to
// today (same-tag drift is a refusal, not a silent rewrite).
var ImagePins = []ImagePin{OperatorImagePin, ReloaderImagePin}
