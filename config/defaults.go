package config

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Built-in defaults: the only global defaults in the codebase; each
// layer owns its own settings' defaults. Overridable via the config
// file.
const (
	// DefaultPrefix names clusters <prefix>-<i>; kubectl contexts are
	// kind-<name>.
	DefaultPrefix = "kind-ocp"

	// DefaultCount is one cluster: the right out-of-the-box cost for
	// a first try. N remains available via --count, up to maxCount.
	DefaultCount = 1

	// DefaultProfile enables every registered layer.
	DefaultProfile = "full"

	// DefaultKindNodeImage is the kind v0.33 node image for Kubernetes
	// v1.36.4, digest-pinned (linux/amd64 and linux/arm64); the PoC's
	// floating-tag default must not be used.
	DefaultKindNodeImage = "kindest/node:v1.36.4@sha256:099e049362a1526b2db71494e1947aae99bd16290d7c895f2b7ea312e3cbfaed"

	defaultNodeReadyTimeout = 5 * time.Minute

	// maxCount is a safety cap: a typo like --count 100 would otherwise
	// attempt to boot 100 kind clusters on one Docker daemon.
	maxCount = 64

	// maxWorkersPerCluster caps a per-cluster worker count, the same
	// typo guard maxCount gives the cluster count: every worker is a
	// full kind node container on the same Docker daemon. Sixteen is
	// far above any multi-node need this substrate serves.
	maxWorkersPerCluster = 16
)

// DefaultStateRoot returns the default state root:
// $XDG_STATE_HOME/kind-ocp, falling back to ~/.local/state/kind-ocp.
func DefaultStateRoot() (string, error) {
	base, err := stateHome()
	if err != nil {
		return "", err
	}
	return base + "/kind-ocp", nil
}

// stateHome resolves the XDG state directory. kubeconfigs under it are
// cluster-admin credentials; keep the tree 0700.
func stateHome() (string, error) {
	if dir := os.Getenv("XDG_STATE_HOME"); dir != "" {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolving state home (set XDG_STATE_HOME or HOME): %w", err)
	}
	return filepath.Join(home, ".local", "state"), nil
}
