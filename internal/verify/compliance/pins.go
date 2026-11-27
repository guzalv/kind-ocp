package compliance

import "strings"

// The provenance pins of the proof's committed catalog
// (internal/verify/compliance/catalog/manifests): the inputs
// tools/pin-compliance-catalog re-derives that content from. They live
// here, next to the proof's own server-image pin, so the regeneration
// tool, the proof, and tools/check-pins all read one source.
//
// All pins are immutable digests or exact versions, verified for both
// linux/amd64 and linux/arm64 before anything is written.
const (
	// CraneModule and CraneVersion pin the one external tool the
	// regeneration reads the registries through. `go install` with
	// GOBIN pointed at a private directory resolves exactly that
	// version and verifies its checksums against the module proxy's
	// database, so the invocation is as reproducible as a committed
	// binary without adding anything to this repo's module graph.
	// Bumping it is a maintenance decision: read the release notes,
	// bump, and re-run `make pin-compliance-catalog` expecting
	// byte-identical output. The pinned graph carries a known advisory
	// (GO-2026-6865, klauspost/compress, fixed in v1.20.2) with no
	// reachable path in this use — no layer bytes reach the affected
	// decoder unverified — and it must be reassessed at the next bump
	// of this pin or the bundle.
	CraneModule  = "github.com/google/go-containerregistry/cmd/crane"
	CraneVersion = "v0.21.5"

	// BundleImage is the digest-pinned bundle image the committed
	// catalog manifests are extracted from. The tag the upstream
	// catalog floats on (:latest) resolved to this digest when this
	// pin was recorded; the extraction requires the /manifests content
	// to be byte-identical across linux/amd64 and linux/arm64, so the
	// committed catalog is platform-independent.
	BundleImage = "ghcr.io/complianceascode/compliance-operator-bundle@sha256:7dcfa003c4a47886a24e46234fd4c4598100de769e61e6d949cbff3af230e78d"
)

// ImagePin rewrites one floating image reference, wherever it appears
// in the bundle manifests, to an immutable digest. The floating shape
// is the reference the bundle's CSV carries; the digest is the manifest
// list that reference resolved to when this pin was recorded.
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

// ImagePins is the rewrite table. Every entry's digest is verified to
// be a manifest list carrying linux/amd64 and linux/arm64 before the
// rewritten manifests are written.
var ImagePins = []ImagePin{
	{
		Floating: "quay.io/redhat-user-workloads/ocp-isc-tenant/compliance-operator-dev:master",
		Digest:   "sha256:db7d55544de2621d0c5c423763b8cba1d41538e00307b9cf66358c0258d9939c",
	},
	{
		Floating: "quay.io/redhat-user-workloads/ocp-isc-tenant/compliance-operator-openscap-dev:master",
		Digest:   "sha256:f031084ff31a17f33c8e58a0566665d1c1325ed8928c26d679a0985165b32036",
	},
	{
		Floating: "quay.io/redhat-user-workloads/ocp-isc-tenant/compliance-operator-content-dev:master",
		Digest:   "sha256:d798f32ebb3e726e2f0231364e583d5d10485ac7d7396d5bdb34206c89a1f6e2",
	},
	{
		Floating: "quay.io/redhat-user-workloads/ocp-isc-tenant/compliance-operator-must-gather-dev:master",
		Digest:   "sha256:32ee7fd9c5aeaba83d4bd81f51806bb6a9779cc30f1c0bfd384898d495f9db90",
	},
}
