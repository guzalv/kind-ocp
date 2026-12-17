// Package layers is kind-ocp's layer framework. A Layer is one discrete
// OpenShift-ness concern applied to a cluster; profiles select sets of
// layers; the Registry holds the implementations. Adding a layer means
// implementing the interface and registering it; the provisioning loop
// never changes.
package layers

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"

	"github.com/stackrox/kind-ocp/config"
	"gopkg.in/yaml.v3"
)

// Layer is one discrete OpenShift-ness concern behind one interface.
// Implementations must be safe to construct once and use for many
// clusters.
type Layer interface {
	// Name is the stable identifier used in profiles and config. It
	// must be a safe state-tree name (internal/safename): it becomes a
	// cache-directory name, and case-differing names are one directory
	// on a case-insensitive filesystem.
	Name() string
	// Apply converges the cluster towards the layer's desired state; it
	// must be idempotent. May be called concurrently on one instance
	// for different clusters, so cross-call state must be guarded; env
	// carries everything that differs per cluster.
	Apply(ctx context.Context, env Env) error
	// Verify checks the layer's postconditions. It must leave no state
	// behind: transient state must be removed within the check, and a
	// cleanup failure is an error, never a PASS. Runs sequentially, one
	// cluster at a time.
	Verify(ctx context.Context, env Env) error
}

// ImageBuildingLayer is an optional capability of Layer: the layer's
// Apply builds images through Env.BuildImage. Every layer that
// builds MUST implement it — create probes the image-building
// prerequisite once, before the first cluster, only when the
// resolved layer set includes such a layer, so a profile that builds
// nothing (minimal) never depends on it. An out-of-tree layer that
// builds without the marker silently skips that preflight; the
// preflight itself runs only under a provisioner implementing
// provider.BuildPrereqChecker.
type ImageBuildingLayer interface {
	// BuildsImages marks the layer as image-building.
	BuildsImages()
}

// PinnedImage is one digest-pinned registry reference create's
// preflight resolves, tagged with the pull policy its use implies.
type PinnedImage struct {
	// Ref is the resolved digest-pinned reference.
	Ref string
	// HostPulled marks a reference the host container runtime pulls
	// (a build's FROM base), never the cluster's nodes.
	HostPulled bool
}

// PinnedImageLayer is an optional capability of Layer: the
// digest-pinned registry image references the layer's resolved
// settings produce, each tagged with the pull policy its use
// implies. The kind nodes pull deployed pins anonymously at rollout,
// so a registry that will not serve them anonymously fails every
// create — unless the fresh clusters provision a custom kind node
// image (its preloaded cache may satisfy the pull) or the reference
// lives on a host outside the reviewed registries and the config did
// not opt in to probing it (probeMirrorRegistries): both stay
// advisory. The host runtime pulls a build's FROM base with its own
// credential store, so there an anonymous denial is advisory. create
// asks once per invocation — for the plans that will provision a
// fresh cluster, before the first cluster is provisioned — collecting
// once per selected layer name, with Env.LayerNames carrying the
// union of the fresh plans' compositions: the returned pin set must
// not vary by composition (no built-in layer's does), so a shared
// layer's release fetch runs once however many clusters and profiles
// select it. The call receives the caller's context and may run
// concurrently with other layers' calls: a layer that fetches
// bytes (an OLM override's release manifest) must honor cancellation,
// and a stalled fetch never holds back another layer's refs. Cluster
// fields are unset, and implementations must not touch a cluster. An
// out-of-tree layer that deploys registry images without the marker
// silently skips the preflight for them.
type PinnedImageLayer interface {
	// PinnedImages returns the layer's resolved digest-pinned image
	// references with their pull policies.
	PinnedImages(ctx context.Context, env Env) ([]PinnedImage, error)
}

// SettingsValidatingLayer is an optional capability of Layer: the
// layer's config-file section, validated before anything is
// provisioned. create calls ValidateSettings for every selected layer
// with an Env carrying the raw sections (Settings) and the resolved
// composition (LayerNames) — the inputs Apply decodes from — so an
// unknown key or an invalid value fails create with zero provisioner
// calls. Implementations reuse their Apply-time decode; they must not
// touch a cluster, and the Env's cluster fields are unset. A layer
// that does not implement this capability keeps its section
// apply-time (an out-of-tree layer may consume one through
// Env.DecodeSettings); every in-tree settings-less layer implements
// it to refuse any section, so a typo'd key is an error, never a
// silently ignored knob.
type SettingsValidatingLayer interface {
	// ValidateSettings checks the layer's section from env.Settings.
	ValidateSettings(env Env) error
}

// PrerequisiteLayer is an optional capability of Layer: the layers
// whose presence in the composition this layer's Apply assumes.
// create refuses a composition that selects the layer without a
// prerequisite, naming the missing layer — kind-ocp never adds a
// layer the config did not select.
type PrerequisiteLayer interface {
	// Prerequisites lists layer names the composition must also select.
	Prerequisites() []string
}

// CacheDirFunc returns the walk-verified directory the layer may cache
// fetched content in, creating it when absent. The pin ("" when the
// layer pins otherwise) must be a safe state-tree name
// (internal/safename): case-differing pins are one directory on a
// case-insensitive filesystem and are rejected.
type CacheDirFunc func(pin string) (string, error)

// Env is the execution environment handed to every layer: the target
// cluster and the layer's resolved configuration.
type Env struct {
	// ClusterName is the kind cluster name, for example "kind-ocp-2".
	ClusterName string
	// ContextName is the kubectl context, kind's rule: "kind-" + ClusterName.
	ContextName string
	// ClusterInstanceID is the cluster instance the embedding validated
	// for this cluster (the kube-system namespace UID), set only on the
	// verify path so a Verify that mutates the cluster can refuse a
	// replaced kubeconfig (a same-name replacement). Empty when no
	// binding is enforced or on the create path.
	ClusterInstanceID string
	// KubeconfigPath is the cluster-admin kubeconfig exported into the
	// state directory.
	KubeconfigPath string
	// Log is the cluster-scoped logger.
	Log *slog.Logger

	// CacheDir is the cache-directory service bound to the layer being
	// applied; per layer, so a layer can only reach its own cache, inside
	// kind-ocp's verified state boundary. Nil when the embedding provides
	// no state root (a layer needing a cache refuses to run) and always
	// nil in Verify: Verify leaves no state behind.
	CacheDir CacheDirFunc

	// LoadImage loads one image from the local daemon into the target
	// cluster. Nil when the provisioner lacks the capability (a layer
	// needing it refuses to run) and always nil in Verify: loading
	// mutates the cluster.
	LoadImage func(ctx context.Context, imageRef string) error

	// BuildImage builds one image from a build-context directory. Nil
	// when the provisioner lacks the capability (a layer needing it
	// refuses to run rather than invoke a container-runtime CLI) and
	// always nil in Verify: building is create-path work.
	BuildImage func(ctx context.Context, ref, contextDir string) error

	// PullImage pulls one image onto every node of the target cluster
	// through the node runtime the kubelet uses. Nil when the
	// provisioner lacks the capability (a layer needing it refuses to
	// run rather than invoke a container-runtime CLI) and always nil in
	// Verify: pulling mutates the cluster's nodes.
	PullImage func(ctx context.Context, imageRef string) error

	// Settings holds the raw per-layer configuration from the config
	// file, keyed by layer name; layers consume their section via
	// DecodeSettings.
	Settings map[string]yaml.Node

	// LayerNames is the applied layer composition, in apply order —
	// the same list the state record carries. Set on both the create
	// and verify paths, so a layer can make its behavior depend on
	// what else the composition includes (never on a new user
	// setting). Empty when the embedding applies layers without
	// resolving a composition.
	LayerNames []string

	// CreatorVersion is the kind-ocp version the state record says
	// created this cluster, set only on the verify path (create is
	// the creator). Empty or "(unknown)" when the creating build
	// recorded none; layers that derive expected image refs from the
	// binary's embedded source name creator/verifier skew in their
	// drift findings with it.
	CreatorVersion string
}

// DecodeSettings decodes the config-file section for the named layer
// into dst. dst should be pre-populated with the layer's defaults;
// only keys present in the file are overridden, and unknown keys are
// errors. A missing or null section leaves dst untouched.
func (e Env) DecodeSettings(layer string, dst any) error {
	node, ok := e.Settings[layer]
	if !ok || node.IsZero() || node.Tag == "!!null" {
		return nil
	}
	b, err := yaml.Marshal(&node)
	if err != nil {
		return fmt.Errorf("layer %s: re-encoding settings: %w", layer, err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("layer %s: invalid settings: %w", layer, err)
	}
	return nil
}

// Built-in profile names.
const (
	// ProfileFull selects every registered layer, in registration order.
	ProfileFull = "full"
	// ProfileMinimal selects no layers: a plain kind cluster.
	ProfileMinimal = "minimal"
)

// LayerNamesForProfile resolves a profile name to the ordered list of
// layer names to apply. "full" and "minimal" are built in; other names
// come from the config file. Custom profiles apply in registration
// order (dependency-safe), not listed order.
func LayerNamesForProfile(reg *Registry, profile string, custom map[string]config.Profile) ([]string, error) {
	switch profile {
	case ProfileFull:
		return reg.Names(), nil
	case ProfileMinimal:
		return nil, nil
	}
	p, ok := custom[profile]
	if !ok {
		return nil, fmt.Errorf("unknown profile %q (built-in: %q, %q; others come from the config file's profiles section)",
			profile, ProfileFull, ProfileMinimal)
	}
	for _, name := range p.Layers {
		if _, ok := reg.Get(name); !ok {
			return nil, fmt.Errorf("profile %q references unknown layer %q", profile, name)
		}
	}
	var out []string
	for _, name := range reg.Names() {
		if contains(p.Layers, name) {
			out = append(out, name)
		}
	}
	if len(out) != len(p.Layers) {
		return nil, fmt.Errorf("profile %q lists a layer more than once", profile)
	}
	return out, nil
}

func contains(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}
