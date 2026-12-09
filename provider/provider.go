// Package provider defines the cluster-provisioning boundary between
// kind-ocp and the runtime that creates its clusters; kind is currently
// the only implementation.
package provider

import (
	"context"
	"net/netip"
)

// Provisioner creates and manages the clusters layers are applied to.
// One instance serves a whole create run, whose clusters are all
// provisioned concurrently: methods must be safe for concurrent calls
// on different clusters.
type Provisioner interface {
	// Create creates the cluster named in opts if absent and reports
	// whether it was newly created; an existing cluster is reused and
	// its kubeconfig re-exported to opts.KubeconfigPath. Node readiness
	// is the caller's job (kind's wait reports a timeout as success).
	// A failed create keeps the cluster for debugging.
	Create(ctx context.Context, opts CreateOptions) (created bool, err error)

	// Delete removes the cluster; idempotent. A non-empty kubeconfigPath
	// is cleaned up too.
	Delete(ctx context.Context, name string, kubeconfigPath string) error

	// List returns the names of all clusters known to the provisioner.
	List(ctx context.Context) ([]string, error)

	// ExportKubeconfig writes the cluster's kubeconfig to path.
	ExportKubeconfig(ctx context.Context, name string, path string) error
}

// ImageLoader is an optional capability: loading an image from the
// local daemon into a cluster without a registry. The framework binds
// the layers.Env service only when implemented, so a layer needing it
// refuses to run rather than the provider stubbing the method.
type ImageLoader interface {
	// LoadImage loads a locally present image into the named cluster's
	// runtime; never builds or pulls; idempotent per exact reference.
	LoadImage(ctx context.Context, cluster string, imageRef string) error
}

// ImageBuilder is an optional capability: building an image from a
// build-context directory onto the local daemon, bound like ImageLoader.
// No layer may invoke a container-runtime CLI directly, so a podman
// implementation is a drop-in replacement.
type ImageBuilder interface {
	// BuildImage builds the image tagged ref from contextDir, which is
	// read but never modified. Bounded by ctx.
	BuildImage(ctx context.Context, ref, contextDir string) error
}

// BuildPrereqChecker is an optional capability for runtimes whose
// image builds need a prerequisite beyond the daemon itself (the
// docker runtime's buildx CLI plugin): create probes it once, before
// the first cluster, and only when a selected layer builds images.
// The probe verifies that the prerequisite responds — not that every
// flag the runtime's own BuildImage passes is supported; a runtime
// whose build command differs must verify what that command needs.
type BuildPrereqChecker interface {
	// CheckBuildPrereq verifies everything BuildImage will need that
	// BuildImage itself would report only mid-build, carrying its own
	// remedy in the error. Bounded by ctx; a canceled context is
	// returned as-is, never labeled a missing prerequisite.
	CheckBuildPrereq(ctx context.Context) error
}

// ImagePuller is an optional capability: pulling an image onto every
// node of a named cluster through the node runtime the kubelet itself
// uses, ahead of the kubelet's own pulls. A pod referencing the image
// then starts without the pull delay that would otherwise stagger
// nodes' first pods apart — the property the machine-config layer's
// daemon-rollout convergence on worker-bearing clusters needs. Unlike
// ImageLoader this fetches from the image's registry; like it, the
// pull is idempotent per exact reference.
type ImagePuller interface {
	// PullImage pulls imageRef on every node of the named cluster.
	// Bounded by ctx; a failure names the node it failed on.
	PullImage(ctx context.Context, cluster string, imageRef string) error
}

// HostLimitRaiser is an optional capability for runtimes whose clusters
// are containers on this host: kind implements it for
// fs.inotify.max_user_instances, whose default (often 128) runs short
// with several clusters. Best-effort: implementations never fail the
// run. Called once, before the first cluster.
type HostLimitRaiser interface {
	RaiseHostLimits(ctx context.Context)
}

// TCPProber is an optional capability: opening a TCP connection from a
// cluster's node, so the cross-cluster NodePort check needs no image
// pull. Without it the check is skipped, never failed.
type TCPProber interface {
	// ProbeTCPFromNode opens one TCP connection from the named cluster's
	// control-plane node to addr:port, retrying briefly. Bounded by ctx.
	ProbeTCPFromNode(ctx context.Context, cluster string, addr netip.Addr, port int) error
}

// ControlPlaneAPIEndpointResolver is an optional capability: reporting
// where a cluster's apiserver listens, as the runtime itself knows it.
// The NodePort check binds its Service backend only to a matching
// endpoint: the endpoint reported inside the cluster is editable, and a
// TCP connect proves a listener answered, never which one.
type ControlPlaneAPIEndpointResolver interface {
	// ControlPlaneAPIEndpoints returns the named cluster's apiserver
	// endpoints; the caller treats the set as the apiserver's identity.
	// Bounded by ctx.
	ControlPlaneAPIEndpoints(ctx context.Context, cluster string) ([]netip.AddrPort, error)
}

// CreateOptions describes one cluster creation.
type CreateOptions struct {
	// Name is the cluster name (also the node container name prefix).
	Name string
	// NodeImage is the kind node image; the default is digest-pinned.
	NodeImage string
	// KubeconfigPath is where the kubeconfig is written; its parent
	// must exist.
	KubeconfigPath string
	// Workers is the count of worker-role nodes to create beside the
	// one control-plane node: 0 (the default) is the single-node
	// shape; workers join on the same NodeImage. The caller validates
	// the range.
	Workers int
}
