package compliance

import "strings"

// The provenance pins of the proof's committed catalog: the inputs
// tools/pin-compliance-catalog re-derives that content from. They live
// here, next to the proof's own server-image pin, so the regeneration
// tool, the proof, and tools/check-pins all read one source. All pins
// are immutable digests or exact versions, verified for both
// linux/amd64 and linux/arm64 before anything is written.
const (
	// CraneModule and CraneVersion pin the one external tool the
	// regeneration reads the registries through. `go install` with
	// GOBIN pointed at a private directory resolves exactly that
	// version and verifies its checksums against the module proxy's
	// database. The pinned graph carries a known advisory
	// (GO-2026-6865, klauspost/compress) with no reachable path in
	// this use — it must be reassessed at the next bump of this pin
	// or the bundle. Reassessed at v0.22.1, 2026-12-04: the release
	// still pins compress v1.19.2 (fix is v1.20.2), and the
	// no-reachable-path claim holds — the advisory's fse/huff0
	// symbols are zstd codecs, every layer the regeneration reads is
	// gzip (checked in every pinned image's manifest on both
	// platforms), and govulncheck's trace into the symbols enters
	// through the `crane blob` subcommand the tools never run.
	CraneModule  = "github.com/google/go-containerregistry/cmd/crane"
	CraneVersion = "v0.22.1"

	// BundleImage is the digest-pinned bundle image the committed
	// catalog manifests are extracted from. The extraction requires
	// the /manifests content to be byte-identical across
	// linux/amd64 and linux/arm64, so the committed catalog is
	// platform-independent.
	BundleImage = "ghcr.io/complianceascode/compliance-operator-bundle@sha256:7dcfa003c4a47886a24e46234fd4c4598100de769e61e6d949cbff3af230e78d"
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

// ImagePins is the rewrite table. Every entry's digest is verified to
// be a manifest list carrying linux/amd64 and linux/arm64 before the
// rewritten manifests are written.
var ImagePins = []ImagePin{
	{
		Floating: "quay.io/redhat-user-workloads/ocp-isc-tenant/compliance-operator-dev:master",
		Digest:   "sha256:28fe3dde52e0bb827a68ea64630200fa54dc6d4113df776d1703c84465be6d1d",
	},
	{
		Floating: "quay.io/redhat-user-workloads/ocp-isc-tenant/compliance-operator-openscap-dev:master",
		Digest:   "sha256:3392d8001a4c100b888cb381bbc92442f5e0e44f1939273e92e9ba0d6f7db1e3",
	},
	{
		Floating: "quay.io/redhat-user-workloads/ocp-isc-tenant/compliance-operator-content-dev:master",
		Digest:   "sha256:0f284805ded014b7ad84b2774dce9ac823983787b95f22a159d8308aa2c33f52",
	},
	{
		Floating: "quay.io/redhat-user-workloads/ocp-isc-tenant/compliance-operator-must-gather-dev:master",
		Digest:   "sha256:32ee7fd9c5aeaba83d4bd81f51806bb6a9779cc30f1c0bfd384898d495f9db90",
	},
}
