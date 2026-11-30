// Package crane is the pinned-crane read path the catalog pinning
// tools (tools/pin-compliance-catalog, tools/pin-strimzi-catalog)
// share: building one pinned crane into a private workspace, running
// it in an explicitly empty credential environment, digest-verified
// registry reads, manifest-list verification, bundle extraction, and
// the committed-manifest writer. The two tools keep their own bundle
// policies on top of it.
//
// The registry reads go through a pinned crane, built per run into a
// private directory. Every index the tools trust is bound to its pin
// by this package's own hash of the exact bytes `crane manifest`
// printed, because the pinned crane's fetcher substitutes the
// registry's Docker-Content-Digest header for its own computation on
// signed schema-1 responses. Blobs are read as pull-then-export so
// their digest check cannot be skipped, and no tag is ever resolved.
// What the tools vouch for is their own hashes on the content that
// matters, not every byte crane exchanges.
package crane

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// Runner runs the pinned crane with the given arguments and returns
// its stdout. The read-path helpers take it as a parameter so the
// tests can supply a fake without a network.
type Runner func(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error)

// RunnerFor binds one workspace into a crane runner: every invocation
// is the built binary, executed directly — not through `go run` — so
// an expired context kills crane itself rather than a wrapper whose
// child keeps the output pipes open.
func RunnerFor(ws *Workspace) Runner {
	return func(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
		cmd := NewCmd(ctx, ws, args...)
		cmd.Stdin = stdin
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("crane %s: %w: %s", strings.Join(args, " "), err, truncate(stderr.Bytes(), 500))
		}
		return stdout.Bytes(), nil
	}
}

// NewCmd builds one crane invocation in the workspace's isolated
// credential environment.
func NewCmd(ctx context.Context, ws *Workspace, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, ws.bin, args...)
	cmd.Env = childEnv(os.Environ(), ws)
	return cmd
}

// Workspace is the pinned crane's private per-run world: the built
// binary and the isolated credential environment every crane
// invocation runs in.
type Workspace struct {
	bin          string
	dockerConfig string
	home         string
	xdgRuntime   string
}

// NewWorkspace lays out the workspace under root: the private bin
// directory and the empty credential locations every crane invocation
// reads.
func NewWorkspace(root string) (*Workspace, error) {
	ws := &Workspace{
		bin:          filepath.Join(root, "bin", "crane"),
		dockerConfig: filepath.Join(root, "docker-config"),
		home:         filepath.Join(root, "home"),
		xdgRuntime:   filepath.Join(root, "xdg-runtime"),
	}
	for _, dir := range []string{filepath.Join(root, "bin"), ws.dockerConfig, ws.home, ws.xdgRuntime} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("creating the crane workspace's %s: %w", dir, err)
		}
	}
	// The Docker config must exist and be valid, not merely be pointed
	// at: the pinned keychain treats an absent config as "look
	// somewhere else" (the home config, then the Podman files).
	if err := os.WriteFile(filepath.Join(ws.dockerConfig, "config.json"), []byte("{}\n"), 0o600); err != nil {
		return nil, fmt.Errorf("writing the empty Docker config: %w", err)
	}
	return ws, nil
}

// Build builds the pinned crane into the workspace's private bin
// directory. The build keeps the maintainer's environment — it talks
// to the module proxy, never to the image registries.
func Build(ctx context.Context, ws *Workspace, module, version string) error {
	cmd := exec.CommandContext(ctx, "go", "install", module+"@"+version)
	cmd.Env = append(os.Environ(), "GOBIN="+filepath.Dir(ws.bin))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("building the pinned crane %s: %w: %s", version, err, truncate(stderr.Bytes(), 500))
	}
	return nil
}

// envPassthrough is the allowlist of environment variables the crane
// subprocess inherits: what it needs to reach the registries — PATH,
// the temporary directory, proxy configuration, and CA bundle
// locations — and nothing else.
var envPassthrough = []string{
	"PATH",
	"TMPDIR",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY",
	"http_proxy", "https_proxy", "no_proxy", "all_proxy",
	"SSL_CERT_FILE", "SSL_CERT_DIR",
}

// childEnv builds the environment the crane subprocess runs in: the
// passthrough allowlist, with every variable the pinned crane's
// credential lookup reads replaced by a private, empty counterpart.
// The keychain reads $HOME/.docker/config.json, $DOCKER_CONFIG,
// $REGISTRY_AUTH_FILE, and $XDG_RUNTIME_DIR/containers/auth.json, and
// the root command adds the Docker config's HTTPHeaders to every
// request. HOME is replaced rather than dropped because the keychain's
// home lookup falls back to querying the operating system when the
// variable is empty. A registry's auth challenge therefore cannot be
// answered with the maintainer's credentials — though crane can still
// obtain anonymous bearer tokens, so what the tools trust is their own
// hashes on the verified manifests and layers.
func childEnv(parent []string, ws *Workspace) []string {
	var env []string
	for _, entry := range parent {
		name, _, _ := strings.Cut(entry, "=")
		if slices.Contains(envPassthrough, name) {
			env = append(env, entry)
		}
	}
	return append(env,
		"HOME="+ws.home,
		"DOCKER_CONFIG="+ws.dockerConfig,
		"XDG_RUNTIME_DIR="+ws.xdgRuntime,
	)
}

// Dedupe returns refs without duplicates, first occurrence first.
func Dedupe(refs []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(refs))
	for _, ref := range refs {
		if seen[ref] {
			continue
		}
		seen[ref] = true
		out = append(out, ref)
	}
	return out
}

func truncate(body []byte, limit int) string {
	if len(body) <= limit {
		return string(body)
	}
	return string(body[:limit]) + "…"
}
