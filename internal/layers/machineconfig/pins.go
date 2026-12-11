package machineconfig

// The upstream provenance of the layer's managed content. The
// operator is the real origin machine-config-operator at a full
// 40-hex commit (the release-5.2 branch head), and its image is
// digest-pinned. The two pins ARE bound to each other by the image's
// own build metadata: its vcs-ref label names OperatorCommit, the
// pairing the service-ca security round established. To bump either,
// edit here, re-fetch the sources at the new commit, re-render the
// operator asset, re-scan both executables (docs/maintenance.md's
// machine-config procedure), and review the diff like any vendored
// content.

import "github.com/guzalv/kind-ocp/internal/payload"

const (
	// OperatorRepo is the repository behind the rendered manifests.
	OperatorRepo = "github.com/openshift/machine-config-operator"

	// OperatorBranch is the release branch the pin tracks — the branch
	// the daily staleness check compares the pinned commit against
	// (a bump inside the same release cycle picks up its changes;
	// the job moved weekly→daily after two same-tag re-publishes
	// garbage-collected pinned digests within four days).
	OperatorBranch = "release-5.2"

	// OperatorCommit pins OperatorRepo: the release-5.2 branch head,
	// probed 2026-12-11, and the same commit the pinned image's
	// vcs-ref label names. Every source under manifests/sources is
	// this commit's bytes, and every digest in SourceDigests was
	// computed from them.
	OperatorCommit = "ae173b5c8b5180fba9944182f86d4db3d03e619e"

	// OperatorImage is the digest-pinned image every MCO operand
	// runs: the operator Deployment this layer applies, and the
	// machine-config-controller, -daemon, and -server the operator
	// self-applies (all four share one image; the 5.2 MCO stopped
	// shipping separate operand images). Re-probed 2026-12-11, the
	// third MCO emergency repin: the 5.2 tag was re-published again
	// the evening of 2026-12-10 and the second same-day repin's
	// platform manifest garbage-collected with it — the fourth
	// same-tag GC in one week across this layer and service-ca (the
	// 2026-12-06 digests, the first and second 2026-12-10 MCO
	// repins', the 12-08 and 12-10 service-ca repins' predecessors)
	// — the origin-CI-tag hazard the service-ca layer's pin records,
	// watched by the daily pins-stale check since the weekly cadence
	// learned of each death only when creates failed.
	//
	// The digest is the linux/amd64 PLATFORM MANIFEST digest inside
	// the 5.2 tag's manifest list — not the list digest recorded in
	// OperatorImageListDigest — because the image is amd64-only and
	// containerd refuses to pull a manifest-list digest whose
	// platforms do not include the node's. A single-manifest digest
	// pulls on any node: natively on amd64, under binfmt emulation on
	// arm64 (the dev machine), where the rollout waits must show the
	// pods Ready or fail naming.
	OperatorImage = "quay.io/openshift/origin-machine-config-operator@sha256:a54a0f0c36177d6994b8ac02f7ba9104c8cbba42e2195aacad97bf0847c382c1"

	// OperatorImageTag is the quay.io tag the pinned operator digests
	// were read from — the tag the daily same-tag digest check
	// re-reads.
	OperatorImageTag = "5.2"

	// OperatorImageListDigest is the 5.2 tag's manifest-list digest,
	// recorded for provenance: the list whose only platform manifest
	// is the one OperatorImage pins. Both the 5.2 and 5.2.0 tags
	// serve this list (re-probed 2026-12-11, after the evening
	// 12-10 re-publish garbage-collected the list the second
	// same-day repin recorded). Not the digest to deploy — see
	// OperatorImage.
	OperatorImageListDigest = "sha256:dd66a6669148b17fa8454f29ff8f8dee8607176508597840a3faae80c23b51fb"

	// KubeRbacProxyImage is the digest-pinned metrics sidecar the
	// operator renders into its controller and daemon operand pods
	// (the server DaemonSet carries no sidecar at the pinned commit),
	// and into every rendered node MachineConfig's on-node
	// kube-rbac-proxy-crio pod — which is why the pools' rendered
	// MachineConfig names move with this pin. It is deliberately NOT
	// the origin 5.2 image: that build ships x/net v0.58.0, open to
	// the pre-auth HTTP/2 denial-of-service set the proxy's own shape
	// makes reachable (it terminates HTTP/2 on the metrics port and
	// authenticates in the handler, after protocol processing), so
	// the pin is the same project's v0.23.1, the release whose
	// changelog names exactly those findings as fixed. The pin is the
	// brancz registry's linux/amd64 platform manifest inside the
	// v0.23.1 tag's manifest list — a second registry beside
	// quay.io/openshift — with the list digest recorded beside it.
	// The repin history, the executable scan, and the residual
	// findings' reachability triage live in docs/PLAN.md §15's
	// security round; every repin re-scans the executable
	// (docs/maintenance.md), and the layer's Verify compares the live
	// controller and daemon sidecar images against this pin.
	KubeRbacProxyImage = "quay.io/brancz/kube-rbac-proxy@sha256:bb7c6fbfbb00cc2892e97fd102b8f01eb19eef09ce216385a7cf68ea7a9e7fac"

	// KubeRbacProxyImageTag is the brancz registry tag the pinned
	// sidecar digests were read from.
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
	// their versions cannot move apart. The operator refuses to read
	// an images.json or os-image ConfigMap whose version differs from
	// its own, and its FeatureGate accessor blocks on a status entry
	// matching this version.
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
	"0000_80_machine-config_02_images.configmap.yaml":          "31e3773e9bac9ffe22e66e7fe166ba8f6c26265274de0b884b24a4fcd4527331",
	"0000_80_machine-config_04_deployment.yaml":                "60b7d4802759d53e16419ec7b00ecf8de387053b5f2283d5b63373e34af6112d",
	"0000_80_machine-config_05_osimageurl.yaml":                "95bf0ea75ffccd2be9bea85f2bd3dfaa10167f9d7b65220f3af6b85d07c494fc",
	"0000_80_machine-config_06_clusteroperator.yaml":           "cb368c2e51d20137116eec385b4d51b271b796a6173f6cabc0a719282988c6f3",
}
