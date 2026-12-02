package crane

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The workspace and writer tests are hermetic: no crane is built, no
// network is touched, and the environment fixtures carry hostile
// credentials the subprocess boundary must not pass through.

// leakingDockerConfig is a Docker config carrying a usable credential
// for quay.io and a custom HTTP header, the material the crane
// subprocess must never see.
var leakingDockerConfig = []byte(`{"auths":{"quay.io":{"auth":"aG9zdGlsZTptYWludGFpbmVyLXNlY3JldA=="}},"HttpHeaders":{"X-Maintainer":"leak"}}`) // # notsecret

// hostileParentEnv builds a maintainer environment in which every
// credential-bearing variable the pinned crane's keychain reads
// points at a real file carrying leakingDockerConfig.
func hostileParentEnv(t *testing.T) []string {
	t.Helper()
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".docker"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".docker", "config.json"), leakingDockerConfig, 0o600); err != nil {
		t.Fatal(err)
	}
	dockerConfig := t.TempDir()
	if err := os.WriteFile(filepath.Join(dockerConfig, "config.json"), leakingDockerConfig, 0o600); err != nil {
		t.Fatal(err)
	}
	xdgRuntime := t.TempDir()
	if err := os.MkdirAll(filepath.Join(xdgRuntime, "containers"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(xdgRuntime, "containers", "auth.json"), leakingDockerConfig, 0o600); err != nil {
		t.Fatal(err)
	}
	registryAuthFile := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(registryAuthFile, leakingDockerConfig, 0o600); err != nil {
		t.Fatal(err)
	}
	return []string{
		"HOME=" + home,
		"DOCKER_CONFIG=" + dockerConfig,
		"XDG_RUNTIME_DIR=" + xdgRuntime,
		"REGISTRY_AUTH_FILE=" + registryAuthFile,
		"DOCKER_AUTH_CONFIG=maintainer-secret",
		"PATH=/usr/bin:/bin",
		"TMPDIR=/tmp",
		"HTTPS_PROXY=http://proxy.corp.example:3128",
		"no_proxy=.corp.example",
		"UNRELATED=maintainer-secret",
	}
}

// TestChildEnvBlocksInheritedCredentials pins the security boundary
// around the crane subprocess: the environment it runs in carries
// none of the credential settings the maintainer's environment may
// hold, so a compromised registry's auth challenge cannot be answered
// with the maintainer's credential.
func TestChildEnvBlocksInheritedCredentials(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	env := childEnv(hostileParentEnv(t), ws)
	joined := strings.Join(env, "\n")

	values := map[string]string{}
	for _, entry := range env {
		name, value, _ := strings.Cut(entry, "=")
		values[name] = value
	}
	for name, want := range map[string]string{
		"HOME":            ws.home,
		"DOCKER_CONFIG":   ws.dockerConfig,
		"XDG_RUNTIME_DIR": ws.xdgRuntime,
		"PATH":            "/usr/bin:/bin",
		"TMPDIR":          "/tmp",
		"HTTPS_PROXY":     "http://proxy.corp.example:3128",
		"no_proxy":        ".corp.example",
	} {
		if values[name] != want {
			t.Errorf("the crane child's %s = %q, want %q", name, values[name], want)
		}
	}
	for _, name := range []string{"REGISTRY_AUTH_FILE", "DOCKER_AUTH_CONFIG", "UNRELATED"} {
		if _, ok := values[name]; ok {
			t.Errorf("the crane child's env carries the inherited %s", name)
		}
	}
	// The fixture's credential password, shared by the canary values
	// above: base64 cannot carry it, so any appearance is an inherited
	// value leaking.
	if strings.Contains(joined, "maintainer-secret") {
		t.Error("the crane child's env carries material from the maintainer's credential settings")
	}

	// The replacements are real and empty where the keychain reads
	// them: the Docker config is explicitly empty, and the home and
	// runtime directories carry no auth files.
	config, err := os.ReadFile(filepath.Join(ws.dockerConfig, "config.json"))
	if err != nil {
		t.Fatalf("reading the workspace's config.json: %v", err)
	}
	if string(config) != "{}\n" {
		t.Errorf("the workspace's config.json = %q, want the explicitly empty Docker config", config)
	}
	if _, err := os.Stat(filepath.Join(ws.home, ".docker")); !os.IsNotExist(err) {
		t.Errorf("the workspace's HOME carries a .docker entry: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ws.xdgRuntime, "containers")); !os.IsNotExist(err) {
		t.Errorf("the workspace's XDG_RUNTIME_DIR carries a containers entry: %v", err)
	}
}

// TestNewCmdRunsCraneInTheIsolatedEnvironment pins the wiring: the
// command carries the isolated credential environment — not the
// process's own, which would inherit the hostile variables this test
// sets.
func TestNewCmdRunsCraneInTheIsolatedEnvironment(t *testing.T) {
	for _, entry := range hostileParentEnv(t) {
		name, value, _ := strings.Cut(entry, "=")
		t.Setenv(name, value)
	}

	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	ref := "quay.io/org/repo@sha256:" + strings.Repeat("a", 64)
	cmd := NewCmd(context.Background(), ws, "manifest", ref)

	if cmd.Path != ws.bin {
		t.Errorf("the crane command's path = %q, want the workspace binary %q", cmd.Path, ws.bin)
	}
	if len(cmd.Args) != 3 || cmd.Args[0] != ws.bin || cmd.Args[1] != "manifest" || cmd.Args[2] != ref {
		t.Errorf("the crane command's args = %q, want the binary, manifest, and the reference", cmd.Args)
	}
	values := map[string]string{}
	for _, entry := range cmd.Env {
		name, value, _ := strings.Cut(entry, "=")
		values[name] = value
	}
	if values["HOME"] != ws.home || values["DOCKER_CONFIG"] != ws.dockerConfig || values["XDG_RUNTIME_DIR"] != ws.xdgRuntime {
		t.Errorf("the crane command's credential variables = HOME %q DOCKER_CONFIG %q XDG_RUNTIME_DIR %q, want the workspace's private replacements", values["HOME"], values["DOCKER_CONFIG"], values["XDG_RUNTIME_DIR"])
	}
	if _, ok := values["REGISTRY_AUTH_FILE"]; ok {
		t.Error("the crane command's env carries the inherited REGISTRY_AUTH_FILE")
	}
	if strings.Contains(strings.Join(cmd.Env, "\n"), "maintainer-secret") {
		t.Error("the crane command's env carries material from the maintainer's credential settings")
	}
}

// TestWriteManifestsWritesAndCleans pins the writer's happy path: a
// re-run with unchanged content is a no-op, and a file the new set no
// longer carries is removed.
func TestWriteManifestsWritesAndCleans(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "manifests")
	summary, err := WriteManifests(dir, map[string][]byte{"a.yaml": []byte("a: 1\n")})
	if err != nil {
		t.Fatalf("WriteManifests: %v", err)
	}
	if summary.Files != 1 || summary.Bytes != 5 {
		t.Errorf("summary = %d files %d bytes, want 1 and 5", summary.Files, summary.Bytes)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "a.yaml")); err != nil || string(got) != "a: 1\n" {
		t.Errorf("a.yaml = %q %v, want the written content", got, err)
	}

	// Unchanged content: a no-op that still counts.
	if summary, err = WriteManifests(dir, map[string][]byte{"a.yaml": []byte("a: 1\n")}); err != nil || summary.Files != 1 {
		t.Errorf("rewriting unchanged content = %d files, %v; want the no-op", summary.Files, err)
	}

	// A stale file is removed; a non-YAML file is not.
	if err := os.WriteFile(filepath.Join(dir, "b.yaml"), []byte("b: 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteManifests(dir, map[string][]byte{"a.yaml": []byte("a: 1\n")}); err != nil {
		t.Fatalf("WriteManifests (clean): %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "b.yaml")); !os.IsNotExist(err) {
		t.Errorf("the stale b.yaml survived: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "README.md")); err != nil {
		t.Errorf("the non-YAML README.md did not survive: %v", err)
	}
}

// TestWriteManifestsRefusesUnsafeNames pins the write gate: the
// refusal must come before anything is written — not even the
// directory may appear.
func TestWriteManifestsRefusesUnsafeNames(t *testing.T) {
	for _, name := range []string{
		"sub/dir.yaml",   // a subdirectory the embed would drop
		"../escape.yaml", // a path escape
		"sub/../escape.yaml",
		"plain.txt",      // not YAML
		"/absolute.yaml", // an absolute path
		".hidden.yaml",   // the embed pattern does not match dotfiles
	} {
		dir := filepath.Join(t.TempDir(), "out")
		if _, err := WriteManifests(dir, map[string][]byte{name: []byte("a: 1\n")}); err == nil {
			t.Errorf("WriteManifests accepted %q, want the flat-name refusal", name)
		} else if _, statErr := os.Stat(dir); !os.IsNotExist(statErr) {
			t.Errorf("WriteManifests(%q) created %s before refusing: %v", name, dir, statErr)
		}
	}
}

// TestDedupe pins the helper the effective-reference verification
// depends on: first-occurrence order without duplicates.
func TestDedupe(t *testing.T) {
	deduped := Dedupe([]string{"a", "b", "a", "c", "b"})
	if strings.Join(deduped, ",") != "a,b,c" {
		t.Errorf("Dedupe = %v, want first-occurrence order without duplicates", deduped)
	}
}
