package machineconfig

// The upstream provenance of the layer's managed content: the operator
// and its image derive from the tracked release payload's
// image-references (docs/PLAN.md §17 branch (d)), which map the
// machine-config-operator component to its source commit and its
// quay.io/okd/scos-content image. To bump: re-derive the commit and
// digest from the newer payload, re-fetch the sources at the new
// commit, re-render the asset, re-scan both executables
// (docs/maintenance.md), and review the diff like any vendored content.

import "github.com/stackrox/kind-ocp/internal/payload"

const (
	OperatorRepo = "github.com/openshift/machine-config-operator"

	// OperatorCommit pins OperatorRepo at the OKD payload's
	// machine-config-operator component commit (the image-references
	// build.commit.id). Every source under manifests/sources is this
	// commit's bytes, and every digest in SourceDigests was computed
	// from them.
	OperatorCommit = "aa5d2b3b4a7c359c49b701a271b2acca44a1edf7"

	// OperatorImage is the digest-pinned image every MCO operand runs —
	// the operator Deployment this layer applies and the controller,
	// daemon, and server the operator self-applies all share one image.
	// It is the tracked payload's component: a single-arch linux/amd64
	// manifest, anonymously pullable. A single-manifest digest pulls on
	// any node — natively on amd64, under binfmt emulation on arm64,
	// where the rollout waits must show the pods Ready or fail naming
	// it.
	OperatorImage = "quay.io/okd/scos-content@sha256:8726f93de442a4676fb66222c0e47c91ccefdb26be758005510285901ad44626"

	// KubeRbacProxyImage is the digest-pinned metrics sidecar the
	// operator renders into its controller and daemon operand pods and
	// into every rendered node MachineConfig's on-node
	// kube-rbac-proxy-crio pod — which is why the pools' rendered
	// MachineConfig names move with this pin. It is deliberately
	// neither the origin 5.2 image nor the SCOS payload's own
	// kube-rbac-proxy component: both vendor the x/net v0.58.0 set open
	// to the pre-auth HTTP/2 denial-of-service findings
	// (GO-2026-6603/6610/6611/6612/6617), reachable in this proxy's
	// shape — it terminates HTTP/2 on the metrics port and
	// authenticates in the handler, after protocol processing
	// (docs/PLAN.md §15) — and the SCOS build ships the same
	// vulnerable x/net, so moving to it would restore the regression
	// with no compensating gain (its image is also 116 MB against the
	// brancz build's 17.9 MB). The brancz registry's v0.23.1 ships the
	// fixed x/net v0.61.0; the pin is its linux/amd64 platform
	// manifest. Every repin re-scans the executable
	// (docs/maintenance.md); Verify compares the live sidecar images
	// against this pin.
	KubeRbacProxyImage = "quay.io/brancz/kube-rbac-proxy@sha256:bb7c6fbfbb00cc2892e97fd102b8f01eb19eef09ce216385a7cf68ea7a9e7fac"

	// KubeRbacProxyImageTag is the tag the pinned sidecar digests were
	// read from — the tag the daily same-tag digest check re-reads.
	KubeRbacProxyImageTag = "v0.23.1"

	// KubeRbacProxyImageListDigest records the v0.23.1 tag's
	// manifest-list digest for provenance. The pin selects the platform
	// manifest, which keeps the executed binary identical across hosts
	// (under emulation on arm64, like every other pinned image).
	KubeRbacProxyImageListDigest = "sha256:c280684dd23793fb2f287d1f4efc84b7800b3e01205d770b98694827bfe514cb"

	// PayloadVersion is the version every version-matched surface of
	// the run carries. One source with the service-ca layer's pin —
	// both layers write the same version-keyed FeatureGate entry, and
	// the operator compares by string equality throughout: it refuses
	// an images.json or os-image ConfigMap whose version differs from
	// its own, and its FeatureGate accessor blocks on a status entry
	// matching this version.
	PayloadVersion = payload.Version
)

// SourceDigests is the SHA-256 of every committed source manifest,
// keyed by its file name under manifests/sources. The render test pins
// the committed bytes against this table — a hand-edit or a bad
// re-fetch fails the build, not a create run — and the daily
// staleness check re-reads the pinned commit's bytes against it, so a
// pin bumped without re-fetching the sources is reported, not silently
// honored. A bump of OperatorCommit re-fetches the sources and
// rewrites this table.
var SourceDigests = map[string]string{
	"0000_80_machine-config_00_clusterreader_clusterrole.yaml": "e4d068647f2e381b8f1aea16487b3635dd99e48c1d4f65e47df87f91f9259bff",
	"0000_80_machine-config_00_namespace.yaml":                 "b6ec71bb55ce647357b7fe480f5be734c83aa9786176a2894122f10139f45fd5",
	"0000_80_machine-config_00_rbac.yaml":                      "6a0d5d4da9ff7c8a3599fbcbc897dc9beb9ac87786c07e7d3a5cb1e3b35fb867",
	"0000_80_machine-config_00_service.yaml":                   "ff157c3cd61921aaa6e74428ab3c302f1b5bf2e82be025072048570a48261007",
	"0000_80_machine-config_02_images.configmap.yaml":          "73e27e895ced2807d0f7bb3cc0826e0aca9a24b75e9bcda960765c1b08cc9448",
	"0000_80_machine-config_04_deployment.yaml":                "7f9e61bc953f27f58f3587a669f86b3a575275f564bf90d6019c5fb97303ba0d",
	"0000_80_machine-config_05_osimageurl.yaml":                "95bf0ea75ffccd2be9bea85f2bd3dfaa10167f9d7b65220f3af6b85d07c494fc",
	"0000_80_machine-config_06_clusteroperator.yaml":           "87f54cf69c6ce40246cff4f34864f3983ed1ff210b2d63dc3cd530158684ae14",
}
