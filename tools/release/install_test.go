package release

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// installScript is the repository-root installer the README's
// quickstart pipes to bash. The contract it must hold is the
// README-rework roadmap item's: platform detection over the four
// published artifacts, newest-release resolution through the
// releases/latest/download redirect (no API token, no gh), checksum
// verification against the same release's SHA256SUMS before anything
// is installed, a bin directory defaulting to ~/.local/bin (created
// if missing) with a PATH hint when it is not on PATH, --version and
// --bin-dir overrides, refusal — never guessing — on unknown
// platforms, and no privilege escalation anywhere. The tests run the
// real script under sh against a fixture release tree served from
// localhost; the only knob they need is KIND_OCP_INSTALL_BASE, the
// script's documented test hook.
const installScript = "../../install.sh"

// fixtureAssets are the four published artifact names, in the
// release's manifest order.
var fixtureAssets = []string{
	"kind-ocp-linux-amd64",
	"kind-ocp-linux-arm64",
	"kind-ocp-darwin-amd64",
	"kind-ocp-darwin-arm64",
}

// fixtureRelease serves a release tree shaped like the repository's
// GitHub releases: one tree per tag under /releases/download/<tag>/,
// and /releases/latest/download/<asset> redirecting to the newest
// tag — the redirect GitHub serves for "latest". Every request path
// is recorded so the tests can assert which artifact was fetched and
// through which URL shape.
type fixtureRelease struct {
	mu       sync.Mutex
	requests []string
	trees    map[string]map[string][]byte
	sums     map[string]string
	latest   string
}

func newFixtureRelease() *fixtureRelease {
	f := &fixtureRelease{
		trees:  map[string]map[string][]byte{},
		sums:   map[string]string{},
		latest: "v0.2.0",
	}
	for _, tag := range []string{"v0.1.0", "v0.2.0"} {
		tree := map[string][]byte{}
		var sums strings.Builder
		for _, name := range fixtureAssets {
			tree[name] = []byte("fixture kind-ocp binary " + tag + " " + name + "\n")
			sum := sha256.Sum256(tree[name])
			fmt.Fprintf(&sums, "%s  %s\n", hex.EncodeToString(sum[:]), name)
		}
		f.trees[tag] = tree
		f.sums[tag] = sums.String()
	}
	return f
}

func (f *fixtureRelease) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, r.URL.Path)
		f.mu.Unlock()
		rest, ok := strings.CutPrefix(r.URL.Path, "/releases/")
		if !ok {
			http.NotFound(w, r)
			return
		}
		if asset, ok := strings.CutPrefix(rest, "latest/download/"); ok {
			http.Redirect(w, r, "/releases/download/"+f.latest+"/"+asset, http.StatusFound)
			return
		}
		tagAndAsset, ok := strings.CutPrefix(rest, "download/")
		if !ok {
			http.NotFound(w, r)
			return
		}
		tag, asset, ok := strings.Cut(tagAndAsset, "/")
		if !ok || f.trees[tag] == nil {
			http.NotFound(w, r)
			return
		}
		if asset == "SHA256SUMS" {
			_, _ = fmt.Fprint(w, f.sums[tag])
			return
		}
		if b := f.trees[tag][asset]; b != nil {
			_, _ = w.Write(b)
			return
		}
		http.NotFound(w, r)
	})
}

// installResult is one completed run of the real script: the run's
// HOME (so a test can assert where the default bin directory landed),
// both output streams, and the run error.
type installResult struct {
	home   string
	stdout string
	stderr string
	err    error
}

// installRun is one run of the real install.sh: the platform uname
// reports (both empty: the machine's real uname), directories
// prepended to PATH (before the uname shim, if any), and the script's
// arguments.
type installRun struct {
	unameS, unameM string
	extraPath      []string
	args           []string
}

func (r installRun) run(t *testing.T, base string) installResult {
	t.Helper()
	home := t.TempDir()
	path := os.Getenv("PATH")
	if r.unameS != "" || r.unameM != "" {
		s, m := r.unameS, r.unameM
		if s == "" {
			s = "Linux"
		}
		if m == "" {
			m = "x86_64"
		}
		shimDir := t.TempDir()
		script := "#!/bin/sh\n" +
			"if [ \"$1\" = -s ]; then printf '%s\\n' '" + s + "'; exit 0; fi\n" +
			"if [ \"$1\" = -m ]; then printf '%s\\n' '" + m + "'; exit 0; fi\n" +
			"exit 1\n"
		if err := os.WriteFile(filepath.Join(shimDir, "uname"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		path = shimDir + string(os.PathListSeparator) + path
	}
	for _, d := range r.extraPath {
		path = d + string(os.PathListSeparator) + path
	}
	env := mergedEnv(map[string]string{
		"KIND_OCP_INSTALL_BASE": base,
		"HOME":                  home,
		"PATH":                  path,
	})
	cmd := exec.Command("sh", append([]string{installScript}, r.args...)...)
	cmd.Env = env
	var out, errOut strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	err := cmd.Run()
	return installResult{home: home, stdout: out.String(), stderr: errOut.String(), err: err}
}

// mergedEnv returns os.Environ with the overrides applied, deduped:
// an environment carrying two values for one key resolves them
// libc-side, which the first match wins — a plain append would leave
// the override losing to the ambient value.
func mergedEnv(overrides map[string]string) []string {
	env := make([]string, 0, len(os.Environ())+len(overrides))
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if _, ok := overrides[k]; !ok {
			env = append(env, kv)
		}
	}
	for k, v := range overrides {
		env = append(env, k+"="+v)
	}
	return env
}

// TestInstallScriptPlatformMapping runs the real installer for every
// uname pair that maps to a published artifact, against a fixture
// tree whose newest tag is v0.2.0: the mapped artifact is fetched
// through the latest/download redirect, checksum-verified, and
// installed executable into --bin-dir, with the PATH hint printed for
// a bin directory that is not on PATH.
func TestInstallScriptPlatformMapping(t *testing.T) {
	for _, tc := range []struct{ unameS, unameM, asset string }{
		{"Darwin", "x86_64", "kind-ocp-darwin-amd64"},
		{"Darwin", "arm64", "kind-ocp-darwin-arm64"},
		{"Linux", "x86_64", "kind-ocp-linux-amd64"},
		{"Linux", "aarch64", "kind-ocp-linux-arm64"},
	} {
		t.Run(tc.unameS+"/"+tc.unameM, func(t *testing.T) {
			f := newFixtureRelease()
			srv := httptest.NewServer(f.handler())
			defer srv.Close()
			binDir := t.TempDir()
			res := installRun{unameS: tc.unameS, unameM: tc.unameM, args: []string{"--bin-dir", binDir}}.run(t, srv.URL+"/releases")
			if res.err != nil {
				t.Fatalf("install failed: %v\nstderr:\n%s", res.err, res.stderr)
			}
			installed := filepath.Join(binDir, "kind-ocp")
			b, err := os.ReadFile(installed)
			if err != nil {
				t.Fatalf("reading the installed binary: %v", err)
			}
			if want := f.trees[f.latest][tc.asset]; !bytes.Equal(b, want) {
				t.Fatalf("the installed bytes are not the %s artifact of %s", tc.asset, f.latest)
			}
			if fi, err := os.Stat(installed); err != nil || fi.Mode()&0o111 == 0 {
				t.Fatalf("the installed binary is not executable (stat error: %v)", err)
			}
			for _, want := range []string{
				"/releases/latest/download/" + tc.asset,
				"/releases/latest/download/SHA256SUMS",
			} {
				if !containsRequest(f, want) {
					t.Fatalf("the installer never requested %s; requests: %v", want, f.requests)
				}
			}
			if !strings.Contains(res.stdout, "not on your PATH") {
				t.Fatalf("no PATH hint printed for a bin dir that is not on PATH; stdout:\n%s", res.stdout)
			}
		})
	}
}

// TestInstallScriptChecksumRefusal corrupts the artifact the run
// requests — its bytes no longer match the SHA256SUMS served beside
// it — and requires the refusal: a non-zero exit naming the checksum
// mismatch, and nothing installed.
func TestInstallScriptChecksumRefusal(t *testing.T) {
	f := newFixtureRelease()
	f.trees[f.latest]["kind-ocp-linux-amd64"] = []byte("tampered bytes\n")
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	binDir := t.TempDir()
	res := installRun{unameS: "Linux", unameM: "x86_64", args: []string{"--bin-dir", binDir}}.run(t, srv.URL+"/releases")
	if res.err == nil {
		t.Fatalf("a corrupted artifact installed successfully; stdout:\n%s", res.stdout)
	}
	if !strings.Contains(res.stderr, "checksum mismatch") {
		t.Fatalf("the failure does not name the checksum mismatch; stderr:\n%s", res.stderr)
	}
	if _, err := os.Stat(filepath.Join(binDir, "kind-ocp")); err == nil {
		t.Fatal("a binary was installed despite the checksum mismatch")
	}
}

// TestInstallScriptVersionPinning pins an older tag with --version and
// requires the pinned tree to be what installs, fetched directly from
// its download path with no latest-redirect resolution — and, with no
// --bin-dir, that the default (~/.local/bin under the run's HOME) is
// created and used.
func TestInstallScriptVersionPinning(t *testing.T) {
	f := newFixtureRelease()
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	res := installRun{unameS: "Linux", unameM: "x86_64", args: []string{"--version", "v0.1.0"}}.run(t, srv.URL+"/releases")
	if res.err != nil {
		t.Fatalf("pinned install failed: %v\nstderr:\n%s", res.err, res.stderr)
	}
	installed := filepath.Join(res.home, ".local", "bin", "kind-ocp")
	b, err := os.ReadFile(installed)
	if err != nil {
		t.Fatalf("reading the binary at the default bin dir %s: %v", installed, err)
	}
	if want := f.trees["v0.1.0"]["kind-ocp-linux-amd64"]; !bytes.Equal(b, want) {
		t.Fatal("the pinned install did not install the v0.1.0 artifact")
	}
	if !containsRequest(f, "/releases/download/v0.1.0/kind-ocp-linux-amd64") {
		t.Fatalf("the pinned install never fetched from the tag's download path; requests: %v", f.requests)
	}
	for _, req := range f.requests {
		if strings.Contains(req, "/latest/") {
			t.Fatalf("the pinned install resolved through the latest redirect: %v", f.requests)
		}
	}
}

// TestInstallScriptPathHint complements the platform-mapping runs
// (which assert the hint prints when the bin dir is off PATH): with
// the bin dir on PATH, no hint.
func TestInstallScriptPathHint(t *testing.T) {
	f := newFixtureRelease()
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	binDir := t.TempDir()
	res := installRun{unameS: "Linux", unameM: "x86_64", extraPath: []string{binDir}, args: []string{"--bin-dir", binDir}}.run(t, srv.URL+"/releases")
	if res.err != nil {
		t.Fatalf("install failed: %v\nstderr:\n%s", res.err, res.stderr)
	}
	if strings.Contains(res.stdout, "not on your PATH") {
		t.Fatalf("PATH hint printed for a bin dir that is on PATH; stdout:\n%s", res.stdout)
	}
}

// TestInstallScriptRefusals requires the two guess-free refusals: an
// unknown platform (operating system or architecture) names it and
// fetches nothing, and an unknown argument names it and fetches
// nothing.
func TestInstallScriptRefusals(t *testing.T) {
	for _, tc := range []struct {
		name    string
		run     installRun
		namedIn string
	}{
		{"unknown operating system", installRun{unameS: "FreeBSD", unameM: "x86_64"}, "FreeBSD"},
		{"unknown architecture", installRun{unameS: "Linux", unameM: "riscv64"}, "riscv64"},
		{"unknown argument", installRun{unameS: "Linux", unameM: "x86_64", args: []string{"--frobnicate"}}, "--frobnicate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixtureRelease()
			srv := httptest.NewServer(f.handler())
			defer srv.Close()
			res := tc.run.run(t, srv.URL+"/releases")
			if res.err == nil {
				t.Fatalf("the run installed successfully instead of being refused; stdout:\n%s", res.stdout)
			}
			if !strings.Contains(res.stderr, tc.namedIn) {
				t.Fatalf("the refusal does not name %q; stderr:\n%s", tc.namedIn, res.stderr)
			}
			if len(f.requests) != 0 {
				t.Fatalf("the refused run still fetched from the release tree: %v", f.requests)
			}
		})
	}
}

// TestInstallScriptStaticContract holds the script's byte-level
// invariants: it parses under sh (POSIX, no bashisms on the syntax
// level — the contract tests run it under sh on both CI platforms,
// where sh is dash), and it nowhere carries a privilege-escalation
// command. The ban fails closed: a stray match refuses the file, so a
// comment can only cause a spurious refusal, never a spurious pass.
func TestInstallScriptStaticContract(t *testing.T) {
	if err := exec.Command("sh", "-n", installScript).Run(); err != nil {
		t.Fatalf("install.sh does not parse under sh: %v", err)
	}
	body, err := os.ReadFile(installScript)
	if err != nil {
		t.Fatalf("reading install.sh: %v", err)
	}
	if strings.Contains(string(body), "sudo") {
		t.Fatal("install.sh carries a privilege-escalation command")
	}
}

func containsRequest(f *fixtureRelease, path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.requests {
		if r == path {
			return true
		}
	}
	return false
}
