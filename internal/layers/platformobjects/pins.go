package platformobjects

// The upstream provenance of this layer's managed content: the two
// OpenShift operator repositories the assets are regenerated from and
// the commits pinned there. tools/regenerate rewrites exactly the
// managed content these coordinates address, and tools/check-pins
// compares the same content against the same upstreams — the pins live
// here so both read one source.
//
// The commits are full 40-hex SHAs, never a branch: both repos'
// default branch is "main", and "master" only resolves through
// GitHub's post-rename redirect. To bump a pin, edit it here and
// re-run `make regenerate` (or resolve the repo's latest commit and
// do both); review the resulting asset diff like any vendored content.
const (
	// KubeAPIServerOperatorRepo is the repository behind both SCC
	// manifests and the apiServerArguments default.
	KubeAPIServerOperatorRepo = "cluster-kube-apiserver-operator"

	// KubeControllerManagerOperatorRepo is the repository behind the
	// extendedArguments default.
	KubeControllerManagerOperatorRepo = "cluster-kube-controller-manager-operator"
)

// The pinned upstream commits (recorded as each repo's main HEAD when
// the pin was taken; see the comment on each).
const (
	// KubeAPIServerOperatorCommit pins cluster-kube-apiserver-operator:
	// the source of both SCC manifests and of the apiServerArguments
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

	// UpstreamSCCPathTemplate is the path template of the two SCC
	// manifests in the kube-apiserver-operator's bootkube assets, named
	// "restricted-v2" and "privileged".
	UpstreamSCCPathTemplate = "bindata/bootkube/scc-manifests/0000_20_kube-apiserver-operator_00_scc-%s.yaml"
)
