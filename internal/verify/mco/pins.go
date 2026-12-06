package mco

// The upstream provenance of the proof's managed content. The
// operator is the real origin machine-config-operator at a full
// 40-hex commit (the release-5.2 branch head), and its image is
// digest-pinned. Unlike the pre-5.2 service-ca pins, the two pins
// here ARE bound to each other by the image's own build metadata:
// its vcs-ref label names OperatorCommit (read from the image config
// 2026-12-06), the pairing the service-ca security round established.
// To bump either, edit here, re-fetch the sources at the new commit,
// re-render the operator asset, and review the diff like any vendored
// content.
const (
	// OperatorRepo is the repository behind the rendered manifests.
	OperatorRepo = "github.com/openshift/machine-config-operator"

	// OperatorCommit pins OperatorRepo: the release-5.2 branch head,
	// probed 2026-12-06, and the same commit the pinned image's
	// vcs-ref label names. Every source under manifests/sources is
	// this commit's bytes, and every digest in SourceDigests was
	// computed from them.
	OperatorCommit = "b995189b23e29ddfe6919c5bdd6972b01fd4f9e6"

	// OperatorImage is the digest-pinned image every MCO operand
	// runs: the operator Deployment this proof applies, and the
	// machine-config-controller, -daemon, and -server the operator
	// self-applies (all four share one image; the 5.2 MCO stopped
	// shipping separate operand images). Re-probed 2026-12-06.
	//
	// The digest is the linux/amd64 PLATFORM MANIFEST digest inside
	// the 5.2 tag's manifest list — not the list digest recorded in
	// OperatorImageListDigest — because the image is amd64-only and
	// containerd refuses to pull a manifest-list digest whose
	// platforms do not include the node's. A single-manifest digest
	// pulls on any node: natively on amd64, under binfmt emulation on
	// arm64 (the dev machine), where the proof must show the pods
	// Ready or record emulation as the blocker.
	OperatorImage = "quay.io/openshift/origin-machine-config-operator@sha256:fb094b35ff52822c28325ed90a4be33ae4b5f5fd55a85f3c98b3d600bffee42c"

	// OperatorImageListDigest is the 5.2 tag's manifest-list digest,
	// recorded for provenance: the list whose only platform manifest
	// is the one OperatorImage pins. Both the 5.2 and 5.2.0 tags
	// serve this list (re-probed 2026-12-06). Not the digest to
	// deploy — see OperatorImage.
	OperatorImageListDigest = "sha256:b2b28fa47a8725c44e7735e1239984437d009d8a4b48600ac735351e1f6525df"

	// KubeRbacProxyImage is the digest-pinned metrics sidecar the
	// operator renders into its controller and daemon operand pods
	// (the server DaemonSet carries no sidecar at the pinned commit).
	// The security round repinned it off the origin 5.2 image: that
	// build (openshift/kube-rbac-proxy at 75554a03, a carry of the
	// same project's v0.23.0) ships Go 1.26.10 and x/net v0.58.0,
	// open to the pre-auth HTTP/2 denial-of-service findings the
	// proxy's own shape makes reachable — it terminates HTTP/2 on the
	// metrics port and authenticates in the handler, after protocol
	// processing (GO-2026-6611/CVE-2026-78669, GO-2026-6617,
	// GO-2026-6612, GO-2026-6603, all fixed in x/net v0.60.0). The
	// pin is the same project's next patch release, upstream v0.23.1
	// (commit 0766d1db, whose changelog names exactly those five as
	// fixed, at Go 1.27.3 and x/net v0.61.0), re-probed 2026-12-06:
	// the brancz registry's linux/amd64 platform manifest inside the
	// v0.23.1 tag's manifest list, so the bytes every host pulls are
	// the bytes the security round scanned (the list also carries
	// other architectures — pinning the platform manifest, the
	// OperatorImage convention, keeps the executed binary identical
	// across hosts instead of per-host). The list digest is recorded
	// beside it. Residual scan findings and their reachability
	// reasoning: docs/PLAN.md §15's security round.
	KubeRbacProxyImage           = "quay.io/brancz/kube-rbac-proxy@sha256:bb7c6fbfbb00cc2892e97fd102b8f01eb19eef09ce216385a7cf68ea7a9e7fac"
	KubeRbacProxyImageListDigest = "sha256:c280684dd23793fb2f287d1f4efc84b7800b3e01205d770b98694827bfe514cb"

	// PayloadVersion is the version every version-matched surface of
	// the run carries: the operator Deployment's --payload-version,
	// the images.json and os-image ConfigMaps' releaseVersion, and
	// the FeatureGate status entry's version — one constant so they
	// cannot drift apart, because the operator refuses to read a
	// images.json or os-image ConfigMap whose version differs from
	// its own, and its FeatureGate accessor blocks on a status entry
	// matching this version.
	PayloadVersion = "5.2.0"
)

// SourceDigests is the SHA-256 of every committed source manifest,
// keyed by its file name under manifests/sources. The render test
// pins the committed bytes against this table — a hand-edit or a bad
// re-fetch fails the build, not a proof run. A bump of
// OperatorCommit re-fetches the sources and rewrites this table.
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

// CRDDigests is the SHA-256 of every committed CRD manifest, keyed
// by the CRD's metadata.name (the file name under manifests/crds
// repeats it). The CRDs are the pinned openshift/api module's bytes —
// the same module the openshift-api-crds layer pins — applied by the
// proof itself because increment 1 changes no layer; the layer
// increment moves them into CRDSources.
//
// The set is exactly what the operator and its controller operand
// require to run, each entry pinned to the live failure or the
// source read that demanded it: the machineconfiguration kinds their
// informers must sync (pools, configs, controllerconfigs, kubelet-
// and containerruntime-configs, machineosconfigs, machineconfignodes,
// machineosbuilds and pinnedimagesets — the node controller blocks
// its whole queue without machineosbuilds, and a dedicated controller
// waits on pinnedimagesets), internalreleaseimages (the operator's
// always-required informer), the operator knob object, and the two
// config.openshift.io kinds no other layer serves (dnses, nodes).
// Deliberately absent: osimagestreams — the repo's pinned openshift/api
// predates its v1 promotion, its informers are feature-gated behind
// OSStreams (kept disabled, recorded in the package doc), and nothing
// else queries the kind.
var CRDDigests = map[string]string{
	"containerruntimeconfigs.machineconfiguration.openshift.io": "a6d9b935e3cc91db2481581d9ad2d3a3dd8cacdc339c74e3f57e9854fb77a9fa",
	"controllerconfigs.machineconfiguration.openshift.io":       "9e560ddb641b88489e216c90df5605005e8f39127f1a947e8cf35ae654a13eef",
	"dnses.config.openshift.io":                                 "9af7fa174d226a05451b7feaaaf8084f71f83ebb9d5b7aa291cd4646249995a6",
	"internalreleaseimages.machineconfiguration.openshift.io":   "67f5c671e326090e0162f92e5e33d7e6bdfb7f89b053a8093f23919761af334f",
	"kubeletconfigs.machineconfiguration.openshift.io":          "deafd9e7eb130fce2bafcfdf36316d1b15b891359dd7f80492a2634bd45f40af",
	"machineconfignodes.machineconfiguration.openshift.io":      "6341654acd5faec042ae62ea601dd163666c919c65634ced3ca25ab44be2881b",
	"machineconfigpools.machineconfiguration.openshift.io":      "1f30fa0ab4d3a04cecff98b5355baeee08b3b270bd2f406520d4a2eb0cfed20a",
	"machineconfigs.machineconfiguration.openshift.io":          "7068bd39e59218fec99b82c2eb8c60f93e81696e3142e05f05b0b2a7552d34b5",
	"machineconfigurations.operator.openshift.io":               "f66c86e63a6768922ab56c14af4f90d8309c4b6f6c5b73df0b5baa3477eb4ce1",
	"machineosbuilds.machineconfiguration.openshift.io":         "33b2556fc457b033c159df2b23868f2dc2b3f1c1eb8d53ebcce8893ab2a4d73a",
	"machineosconfigs.machineconfiguration.openshift.io":        "d7deceec3e184f506e09f51a7cf50fe8f2733813a14af59ed6692687dfc29345",
	"nodes.config.openshift.io":                                 "3827cc47e10aede3e972c2b11a665a96e90f02d31b4751005af92ab47ec7e580",
	"pinnedimagesets.machineconfiguration.openshift.io":         "374ebe8e956359a829007863b7d6d1e57af8ac3329f4ec6e4a3b3941cfc35f31",
}
