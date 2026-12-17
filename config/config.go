// Package config defines kind-ocp's configuration: the on-disk file
// format, the built-in defaults, and the single resolution path merging
// defaults, file, environment, and flags.
//
// Precedence, highest first: flags, KIND_OCP_* environment, the config
// file, built-in defaults; only the winning value of each key is parsed.
// Resolve validates only the shared scope (the prefix); create-only
// values are validated by Config.ValidateCreate, so they never block
// delete, list, verify, or kubeconfig.
package config

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// File is the on-disk YAML configuration. Zero values mean "not set".
// Count is a pointer so an explicit `count: 0` is distinguishable from
// an omitted count (a validation error, not a silent default).
type File struct {
	Prefix        string                     `yaml:"prefix"`
	Count         *int                       `yaml:"count"`
	Profile       string                     `yaml:"profile"`
	KindNodeImage string                     `yaml:"kindNodeImage"`
	StateRoot     string                     `yaml:"stateRoot"`
	Timeouts      Timeouts                   `yaml:"timeouts"`
	Clusters      map[string]ClusterOverride `yaml:"clusters"`
	Profiles      map[string]Profile         `yaml:"profiles"`
	Layers        map[string]yaml.Node       `yaml:"layers"`
	// ProbeMirrorRegistries opts create's digest preflight in to read
	// image overrides hosted outside the reviewed registries (quay.io,
	// ghcr.io, docker.io) — and to trust what it reads there. A mirror
	// is the consumer's trust decision: without the opt-in the
	// preflight issues no request to it and treats its pins as
	// advisory. Config-file only, deliberately: an opt-in that changes
	// what kind-ocp will refuse a create over belongs to the reviewed
	// file, not to a transient environment value.
	ProbeMirrorRegistries bool `yaml:"probeMirrorRegistries"`
}

// Timeouts carries wait timeouts. Durations are YAML strings ("5m") to
// match kubectl and kind.
type Timeouts struct {
	NodeReady Duration `yaml:"nodeReady"`
}

// ClusterOverride overrides settings for one cluster, keyed by the
// generated cluster name (for example "kind-ocp-1").
type ClusterOverride struct {
	Profile string `yaml:"profile"`
	// Workers is the cluster's worker node count. Zero (the default,
	// also what an omitted entry means) keeps the single
	// control-plane-node shape every kind-ocp cluster has always had;
	// a positive count adds kind worker-role nodes on the same node
	// image. Opt-in: no other consumer's create changes shape.
	Workers int `yaml:"workers"`
}

// Profile is a named, user-defined set of layers.
type Profile struct {
	Layers []string `yaml:"layers"`
}

// Config is the fully-resolved configuration for one kind-ocp invocation.
type Config struct {
	Prefix        string
	Count         int
	Profile       string
	KindNodeImage string
	StateRoot     string // absolute
	Timeouts      TimeoutsConfig
	Clusters      map[string]ClusterOverride
	Profiles      map[string]Profile
	Layers        map[string]yaml.Node
	// ProbeMirrorRegistries carries File's opt-in; see there.
	ProbeMirrorRegistries bool
}

// TimeoutsConfig is the resolved form of Timeouts.
type TimeoutsConfig struct {
	NodeReady time.Duration
}

// Clone returns an independent deep copy of the resolved configuration:
// value fields, the maps, the nested profile slices, and the YAML node
// graphs. Consumers that hold a Config across mutations (kindocp.New
// snapshots its Config) use this so a later mutation cannot re-scope
// an already-built client.
func (c *Config) Clone() *Config {
	clone := *c
	clone.Clusters = maps.Clone(c.Clusters)
	clone.Profiles = make(map[string]Profile, len(c.Profiles))
	for name, p := range c.Profiles {
		clone.Profiles[name] = Profile{Layers: slices.Clone(p.Layers)}
	}
	clone.Layers = make(map[string]yaml.Node, len(c.Layers))
	// One memo for all entries: YAML aliases can share a target across
	// layer entries, and those aliases must share one clone too.
	memo := make(map[*yaml.Node]*yaml.Node)
	for name, node := range c.Layers {
		clone.Layers[name] = *cloneNode(memo, &node)
	}
	return &clone
}

// cloneNode returns a deep copy of a YAML node graph using the caller's
// memo, which spans every graph the caller copies. Parsed node graphs
// are not trees: a self-referencing alias parses into a cycle, and one
// anchor aliased several times into shared nodes. The memo terminates
// cycles and keeps shared nodes shared in the copy.
func cloneNode(memo map[*yaml.Node]*yaml.Node, n *yaml.Node) *yaml.Node {
	if n == nil {
		return nil
	}
	if out, ok := memo[n]; ok {
		return out
	}
	out := *n
	memo[n] = &out
	out.Alias = cloneNode(memo, n.Alias)
	if len(n.Content) > 0 {
		out.Content = make([]*yaml.Node, len(n.Content))
		for i, child := range n.Content {
			out.Content[i] = cloneNode(memo, child)
		}
	}
	return &out
}

// ClusterNames returns the generated cluster names, <prefix>-1 through
// <prefix>-N. The one name generator: create plans with it and verify
// builds its expected names with it, so the two cannot drift apart.
func (c *Config) ClusterNames() []string {
	names := make([]string, 0, c.Count)
	for i := 1; i <= c.Count; i++ {
		names = append(names, fmt.Sprintf("%s-%d", c.Prefix, i))
	}
	return names
}

// IsCreatableCount reports whether count is one create can set out to
// build: exactly the range ValidateCreate enforces. Verify uses it to
// classify a persisted expectation no create could have written as
// corrupt state; exported so both share one bound.
func IsCreatableCount(count int) bool {
	return count >= 1 && count <= maxCount
}

// IsGeneratedClusterName reports whether name is one this prefix
// generates: exactly <prefix>-<positive integer>, no leading zeros. The
// single matcher behind delete, list, and lookup, so scope operations
// never touch another prefix's clusters ("team" must not match
// "team-dev-1").
func IsGeneratedClusterName(prefix, name string) bool {
	rest, ok := strings.CutPrefix(name, prefix+"-")
	if !ok || rest == "" {
		return false
	}
	if rest[0] < '1' || rest[0] > '9' {
		return false
	}
	for i := 1; i < len(rest); i++ {
		if rest[i] < '0' || rest[i] > '9' {
			return false
		}
	}
	return true
}

// ProfileFor returns the effective profile for a cluster: the
// per-cluster override if set, else the global default.
func (c *Config) ProfileFor(cluster string) string {
	if o, ok := c.Clusters[cluster]; ok && o.Profile != "" {
		return o.Profile
	}
	return c.Profile
}

// WorkersFor returns the effective worker node count for a cluster:
// the per-cluster override's value, 0 when unset — the opt-in default.
func (c *Config) WorkersFor(cluster string) int {
	return c.Clusters[cluster].Workers
}

// ValidateCreate checks the invariants only create needs: a usable
// count, a non-empty profile and node image, positive timeouts, custom
// profiles that do not shadow the built-in names, and cluster
// overrides that reference generated names. The scope-only commands
// never call it, so a create-only mistake never blocks cleanup.
func (c *Config) ValidateCreate() error {
	if !IsCreatableCount(c.Count) {
		return fmt.Errorf("count must be between 1 and %d, got %d", maxCount, c.Count)
	}
	if c.Profile == "" {
		return errors.New("profile must not be empty")
	}
	if c.KindNodeImage == "" {
		return errors.New("kindNodeImage must not be empty")
	}
	for name := range c.Profiles {
		if name == "full" || name == "minimal" {
			return fmt.Errorf("profiles entry %q collides with a built-in profile name", name)
		}
	}
	if c.Timeouts.NodeReady <= 0 {
		return fmt.Errorf("timeouts.nodeReady must be positive, got %s", c.Timeouts.NodeReady)
	}
	names := c.ClusterNames()
	valid := make(map[string]bool, len(names))
	for _, n := range names {
		valid[n] = true
	}
	for name, o := range c.Clusters {
		if !valid[name] {
			return fmt.Errorf("clusters override for unknown cluster %q (generated clusters: %s)",
				name, strings.Join(names, ", "))
		}
		if o.Workers < 0 || o.Workers > maxWorkersPerCluster {
			return fmt.Errorf("clusters override for %s: workers must be between 0 and %d, got %d — worker nodes are full kind node containers on the same Docker daemon, and a typo would boot that many",
				name, maxWorkersPerCluster, o.Workers)
		}
	}
	return nil
}
