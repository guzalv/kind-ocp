package platformobjects

// The upstream provenance of this layer's managed content: the two
// OpenShift operator repositories the assets are regenerated from and
// the commits pinned there. tools/regenerate and tools/check-pins both
// read these coordinates. The commits are full 40-hex SHAs, never a
// branch: both repos' default branch is "main", and "master" only
// resolves through GitHub's post-rename redirect. To bump a pin, edit
// it here and re-run `make regenerate`; review the resulting asset
// diff like any vendored content.
const (
	// KubeAPIServerOperatorRepo is the repository behind both SCC
	// manifests and the apiServerArguments default.
	KubeAPIServerOperatorRepo = "cluster-kube-apiserver-operator"

	// KubeControllerManagerOperatorRepo is the repository behind the
	// extendedArguments default.
	KubeControllerManagerOperatorRepo = "cluster-kube-controller-manager-operator"
)

// The pinned upstream commits (main HEAD when each pin was taken).
const (
	// KubeAPIServerOperatorCommit pins cluster-kube-apiserver-operator:
	// the source of the standard SCC set and of the apiServerArguments
	// default (main HEAD as of 2026-11-06).
	KubeAPIServerOperatorCommit = "5105250647f33a232b1bf2982372f7cc66580deb"

	// KubeControllerManagerOperatorCommit pins
	// cluster-kube-controller-manager-operator: the source of the
	// extendedArguments default (main HEAD as of 2026-11-06).
	KubeControllerManagerOperatorCommit = "cd45079d8bb7a391ba0eb3282d9ef75232fe425c"
)

// The upstream files the pins address.
const (
	// UpstreamDefaultConfigPath is each operator's rendered default
	// configuration — the file the two managed argument fields are
	// spliced from.
	UpstreamDefaultConfigPath = "bindata/assets/config/defaultconfig.yaml"

	// UpstreamSCCPathTemplate is the path template of each SCC
	// manifest in the kube-apiserver-operator's bootkube assets,
	// named by SCC (for example "restricted-v2").
	UpstreamSCCPathTemplate = "bindata/bootkube/scc-manifests/0000_20_kube-apiserver-operator_00_scc-%s.yaml"
)

// UpstreamSCCNames is the standard SCC set: every scc-* manifest the
// pinned kube-apiserver-operator commit's bootkube bindata ships (13 —
// what OpenShift itself installs at that commit; there is no plain
// "hostmount" SCC) in the fixed order the sccs.yaml asset carries
// them (alphabetical, so the order is obvious and stable).
// tools/regenerate fetches exactly this list, tools/check-pins
// compares exactly this list against upstream, and the layer's
// fixture tests pin it, so the three cannot drift apart. The crb-*
// manifests the same directory ships (system:authenticated bound to
// restricted) stay out: without SCC admission the bindings are inert.
var UpstreamSCCNames = []string{
	"anyuid",
	"hostaccess",
	"hostmount-anyuid",
	"hostmount-anyuid-v2",
	"hostnetwork",
	"hostnetwork-v2",
	"nested-container",
	"nonroot",
	"nonroot-v2",
	"privileged",
	"restricted",
	"restricted-v2",
	"restricted-v3",
}
