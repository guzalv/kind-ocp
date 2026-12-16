package machineconfig

// The upstream provenance of the layer's managed content. The
// operator is the real openshift machine-config-operator at a full
// 40-hex commit, and its image is the OKD/SCOS payload's
// machine-config-operator component digest: both derive from the
// tracked release payload's image-references (docs/PLAN.md §17's
// branch (d), the 2026-12-15 decision), which map the component to
// its source commit and its quay.io/okd/scos-content image. The
// check-pins deployed-image binding entry proves the binding live.
// To bump, follow the newer-payload detector's drift report:
// re-derive the commit and digest from the new payload's
// image-references, re-fetch the sources at the new commit,
// re-render the operator asset, re-scan both executables
// (docs/maintenance.md's machine-config procedure), and review the
// diff like any vendored content.

import "github.com/stackrox/kind-ocp/internal/payload"

const (
	// OperatorRepo is the repository behind the rendered manifests.
	OperatorRepo = "github.com/openshift/machine-config-operator"

	// OperatorCommit pins OperatorRepo at the OKD payload's
	// machine-config-operator component commit (the
	// image-references io.openshift.build.commit.id of the
	// 5.0.0-okd-scos.10 scos-release payload, probed 2026-12-15).
	// Every source under manifests/sources is this commit's bytes,
	// and every digest in SourceDigests was computed from them.
	OperatorCommit = "aa5d2b3b4a7c359c49b701a271b2acca44a1edf7"

	// OperatorImage is the digest-pinned image every MCO operand
	// runs: the operator Deployment this layer applies, and the
	// machine-config-controller, -daemon, and -server the operator
	// self-applies (all four share one image). It is the tracked
	// payload's machine-config-operator component — a single-arch
	// linux/amd64 manifest in quay.io/okd/scos-content, anonymously
	// pullable (verified live 2026-12-15: a 200 manifest read with
	// the anonymous token). A single-manifest digest pulls on any
	// node: natively on amd64, under binfmt emulation on arm64,
	// where the rollout waits must show the pods Ready or fail
	// naming.
	OperatorImage = "quay.io/okd/scos-content@sha256:8726f93de442a4676fb66222c0e47c91ccefdb26be758005510285901ad44626"

	// KubeRbacProxyImage is the digest-pinned metrics sidecar the
	// operator renders into its controller and daemon operand pods
	// (the server DaemonSet carries no sidecar at the pinned commit),
	// and into every rendered node MachineConfig's on-node
	// kube-rbac-proxy-crio pod — which is why the pools' rendered
	// MachineConfig names move with this pin. It is deliberately
	// NEITHER the origin 5.2 image NOR the SCOS payload's
	// kube-rbac-proxy component, and both refusals are recorded
	// decisions:
	//
	// The origin image (the pre-re-pin state) shipped x/net v0.58.0,
	// open to the pre-auth HTTP/2 denial-of-service set
	// (GO-2026-6603/6610/6611/6612/6617) the proxy's own shape makes
	// reachable: it terminates HTTP/2 on the metrics port and
	// authenticates in the handler, after protocol processing —
	// the finding set the §15 security round triaged as reachable
	// (docs/PLAN.md §15).
	//
	// The SCOS payload's kube-rbac-proxy component (the OKD
	// stream's own build, commit 14b6905a…, image
	// quay.io/okd/scos-content@sha256:31494a07…) vendors exactly
	// the same vulnerable x/net v0.58.0 — the source vintage, not
	// the registry, carries the finding set — so moving the sidecar
	// onto the payload component would restore a reachable-CVE
	// regression the brancz pin exists to eliminate, with no
	// compensating gain (the SCOS image is also 116 MB against the
	// brancz build's 17.9 MB). The re-pin's owner decision
	// (docs/PLAN.md §17, 2026-12-15) keeps the brancz registry's
	// v0.23.1, the release whose changelog names exactly those
	// findings as fixed and whose binary ships x/net v0.61.0 — the
	// fixed set. check-pins' binding entry reads the payload's
	// kube-rbac-proxy component as this decision's evidence,
	// deliberately unbound.
	//
	// The pin is the brancz registry's linux/amd64 platform manifest
	// inside the v0.23.1 tag's manifest list — a second registry
	// beside quay.io — with the list digest recorded beside it. The
	// executable scan and the residual findings' reachability triage
	// live in docs/PLAN.md §15's security round; every repin
	// re-scans the executable (docs/maintenance.md), and the layer's
	// Verify compares the live controller and daemon sidecar images
	// against this pin.
	KubeRbacProxyImage = "quay.io/brancz/kube-rbac-proxy@sha256:bb7c6fbfbb00cc2892e97fd102b8f01eb19eef09ce216385a7cf68ea7a9e7fac"

	// KubeRbacProxyImageTag is the brancz registry tag the pinned
	// sidecar digests were read from — the tag the daily same-tag
	// digest check re-reads.
	KubeRbacProxyImageTag = "v0.23.1"

	// KubeRbacProxyImageListDigest is the v0.23.1 tag's manifest-list
	// digest, recorded for provenance. The list also carries arm,
	// arm64, ppc64le, and s390x manifests, deliberately not what the
	// pin selects — the platform manifest keeps the executed binary
	// identical across hosts (under emulation on arm64, like every
	// other pinned image).
	KubeRbacProxyImageListDigest = "sha256:c280684dd23793fb2f287d1f4efc84b7800b3e01205d770b98694827bfe514cb"

	// PayloadVersion is the version every version-matched surface of
	// the run carries: the operator Deployment's --payload-version,
	// the images.json and os-image ConfigMaps' releaseVersion, and
	// the FeatureGate status entry's version. One source with the
	// service-ca layer's pin — internal/payload's Version — because
	// both layers write the same version-keyed FeatureGate entry and
	// their versions cannot move apart. The operator compares by
	// string equality throughout (it refuses to read an images.json
	// or os-image ConfigMap whose version differs from its own, and
	// its FeatureGate accessor blocks on a status entry matching
	// this version), and the tracked payload's own version string
	// is what the deployed operators carry.
	PayloadVersion = payload.Version
)

// SourceDigests is the SHA-256 of every committed source manifest,
// keyed by its file name under manifests/sources. The render test
// pins the committed bytes against this table — a hand-edit or a bad
// re-fetch fails the build, not a create run — and the daily
// staleness check re-reads the pinned commit's bytes against it, so
// a pin bumped without re-fetching the sources is reported, not
// silently honored. A bump of OperatorCommit re-fetches the sources
// and rewrites this table.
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
