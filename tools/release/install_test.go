package release

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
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
// releases/latest/download redirect — once, so the binary and its
// manifest come from one release even across a mid-install rollover
// (no API token, no gh), checksum verification against that release's
// SHA256SUMS before anything is installed, a bin directory defaulting
// to ~/.local/bin (created if missing, never group-writable: it is an
// ancestor of kind-ocp's state root, whose safety checks refuse
// group-writable ancestors) with a PATH hint when it is not on PATH,
// --version and --bin-dir overrides, refusal — never guessing — on
// unknown platforms, and no privilege escalation anywhere. The tests
// run the real script under sh against a fixture release tree served
// from localhost; the only knob they need is KIND_OCP_INSTALL_BASE,
// the script's documented test hook.
const installScript = "../../install.sh"

// readmeFile, readmeScriptURL, and readmePinnedVersion locate the
// README's install examples — the quickstart's interactive pipe and
// the CI example beside it — and the release tag that example pins.
const (
	readmeFile          = "../../README.md"
	readmeScriptURL     = "https://raw.githubusercontent.com/guzalv/kind-ocp/main/install.sh"
	readmePinnedVersion = "v0.4.0"
)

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
	// latestRequests counts requests served under /releases/latest/,
	// so a test can flip the latest pointer after the first one.
	latestRequests int
}

func newFixtureRelease() *fixtureRelease {
	f := &fixtureRelease{
		trees:  map[string]map[string][]byte{},
		sums:   map[string]string{},
		latest: "v0.4.0",
	}
	for _, tag := range []string{"v0.1.0", "v0.2.0", "v0.4.0"} {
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

// setArtifact replaces one asset's bytes in a tag's tree and rebuilds
// that tag's manifest, so a test can serve an artifact its assertions
// can execute.
func (f *fixtureRelease) setArtifact(tag, name string, body []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.trees[tag][name] = body
	var sums strings.Builder
	for _, n := range fixtureAssets {
		sum := sha256.Sum256(f.trees[tag][n])
		fmt.Fprintf(&sums, "%s  %s\n", hex.EncodeToString(sum[:]), n)
	}
	f.sums[tag] = sums.String()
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
// reports (a shim always shadows the real uname), the script's
// arguments, one directory prepended to PATH (empty: none), the umask
// the run inherits (empty: the test process's own), and the contents
// of the run's ~/.curlrc (empty: none).
type installRun struct {
	unameS, unameM string
	args           []string
	pathPrepend    string
	umask          string
	curlrc         string
}

func (r installRun) run(t *testing.T, base string) installResult {
	t.Helper()
	home := t.TempDir()
	shimDir := t.TempDir()
	shim := "#!/bin/sh\n" +
		"if [ \"$1\" = -s ]; then printf '%s\\n' '" + r.unameS + "'; exit 0; fi\n" +
		"if [ \"$1\" = -m ]; then printf '%s\\n' '" + r.unameM + "'; exit 0; fi\n" +
		"exit 1\n"
	if err := os.WriteFile(filepath.Join(shimDir, "uname"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	if r.curlrc != "" {
		if err := os.WriteFile(filepath.Join(home, ".curlrc"), []byte(r.curlrc), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	path := shimDir + string(os.PathListSeparator) + os.Getenv("PATH")
	if r.pathPrepend != "" {
		path = r.pathPrepend + string(os.PathListSeparator) + path
	}
	args := append([]string{installScript}, r.args...)
	if r.umask != "" {
		// The wrapper shell sets the umask and execs the installer,
		// which inherits it; the test process's umask is untouched.
		args = append([]string{"-c", "umask " + r.umask + " && exec sh \"$@\"", "sh"}, args...)
	}
	cmd := exec.Command("sh", args...)
	// os/exec resolves duplicate environment keys last-wins, so these
	// entries override any ambient value for the same key. CURL_HOME
	// and XDG_CONFIG_HOME pin curl's config-file candidates to the
	// run's home, so an ambient .curlrc cannot leak into a run.
	cmd.Env = append(cmd.Environ(),
		"KIND_OCP_INSTALL_BASE="+base,
		"HOME="+home,
		"PATH="+path,
		"CURL_HOME="+home,
		"XDG_CONFIG_HOME="+home,
	)
	var out, errOut strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	err := cmd.Run()
	return installResult{home: home, stdout: out.String(), stderr: errOut.String(), err: err}
}

// TestInstallScriptPlatformMapping runs the real installer for every
// uname pair that maps to a published artifact, against a fixture
// tree whose newest tag is v0.2.0: the mapped artifact is fetched
// from the resolved tag's download path (the tag resolved once
// through the latest/download redirect), checksum-verified, and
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
			fi, err := os.Stat(installed)
			if err != nil {
				t.Fatalf("stat the installed binary: %v", err)
			}
			if got := fi.Mode().Perm(); got != 0o755 {
				t.Fatalf("the installed binary is %04o, want 0755", got)
			}
			for _, want := range []string{
				"/releases/latest/download/SHA256SUMS",
				"/releases/download/" + f.latest + "/" + tc.asset,
				"/releases/download/" + f.latest + "/SHA256SUMS",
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

// TestInstallScriptEmptyVersionRefused pins the refusal of an
// explicitly empty --version value: it is a mistake (an unquoted
// empty variable, a failed substitution), and silently resolving the
// newest release would install something the caller did not ask for.
// The refusal names the flag, fetches nothing, and installs nothing;
// an absent flag still resolves latest (TestInstallScriptPlatformMapping).
func TestInstallScriptEmptyVersionRefused(t *testing.T) {
	f := newFixtureRelease()
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	binDir := t.TempDir()
	res := installRun{unameS: "Linux", unameM: "x86_64", args: []string{"--version", "", "--bin-dir", binDir}}.run(t, srv.URL+"/releases")
	if res.err == nil {
		t.Fatalf("the run installed successfully despite --version ''; stdout:\n%s", res.stdout)
	}
	if !strings.Contains(res.stderr, "--version must not be empty") {
		t.Fatalf("the refusal does not name the empty --version; stderr:\n%s", res.stderr)
	}
	if len(f.requests) != 0 {
		t.Fatalf("the refused run still fetched from the release tree: %v", f.requests)
	}
	if _, err := os.Stat(filepath.Join(binDir, "kind-ocp")); err == nil {
		t.Fatal("a binary was installed despite the refusal")
	}
}

// TestInstallScriptEmptyBinDirRefused pins the refusal of an explicitly
// empty --bin-dir value — the same explicitly-empty mistake class as
// an empty --version. Silently falling back to the default would
// install into a location the caller did not ask for; the refusal
// names the flag, fetches nothing, and creates nothing.
func TestInstallScriptEmptyBinDirRefused(t *testing.T) {
	f := newFixtureRelease()
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	res := installRun{unameS: "Linux", unameM: "x86_64", args: []string{"--bin-dir", ""}}.run(t, srv.URL+"/releases")
	if res.err == nil {
		t.Fatalf("the run installed successfully despite --bin-dir ''; stdout:\n%s", res.stdout)
	}
	if !strings.Contains(res.stderr, "--bin-dir must not be empty") {
		t.Fatalf("the refusal does not name the empty --bin-dir; stderr:\n%s", res.stderr)
	}
	if len(f.requests) != 0 {
		t.Fatalf("the refused run still fetched from the release tree: %v", f.requests)
	}
	if _, err := os.Stat(filepath.Join(res.home, ".local")); err == nil {
		t.Fatal("the default bin directory was created despite the refusal")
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
	res := installRun{unameS: "Linux", unameM: "x86_64", pathPrepend: binDir, args: []string{"--bin-dir", binDir}}.run(t, srv.URL+"/releases")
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

// readmeShBlocks returns the contents of every fenced sh block in
// the README, in document order.
func readmeShBlocks(t *testing.T) []string {
	t.Helper()
	return readmeFencedBlocks(t, readmeFile, "sh")
}

// TestReadmeCIInstallExampleFailsClosed runs the README's pinned CI
// install example against a fixture that refuses the script fetch —
// the script URL 404s until the branch serving it lands on main. The example must fail closed both
// as a standalone script and composed into a CI step with commands
// after it. A POSIX pipeline reports only the last process's status,
// so piping the fetch can exit 0 with nothing installed, and a CI job
// then runs a previously installed binary instead of the pin. And
// `set -e` exempts the left side of `&&`, so a `curl … && sh …` block
// does not stop a step with commands after it — the step runs them
// and exits 0 after a failed fetch. The block is extracted from the
// README so the test cannot drift from the documented text, and its
// URL is rewritten onto the fixture only after the test proves the
// documented URL is the one rewritten. With -f, curl exits 22 on a
// 404 and writes no body, but mktemp has already created the output
// file — so every regression that stops gating the invocation on
// curl's success exits 0: the pipe form reports the empty-reading
// shell's status, and an ungated sh runs the empty file as a no-op
// script. Only curl's own 22 proves the gate held, and only a
// follow-on command that never ran proves the step stopped. The
// composed script runs under plain sh — no errexit to lean on, the
// block must stop itself — and, when bash is installed, under
// `bash -e -o pipefail -c`, the CI step shape the composition
// failure was demonstrated in.
func TestReadmeCIInstallExampleFailsClosed(t *testing.T) {
	f := newFixtureRelease()
	srv := httptest.NewServer(f.handler())
	defer srv.Close()

	var block string
	for _, b := range readmeShBlocks(t) {
		if strings.Contains(b, "install.sh") && strings.Contains(b, "--version") {
			block = b
			break
		}
	}
	if block == "" {
		t.Fatal("README.md carries no sh block pinning a release through install.sh --version")
	}
	for _, pipe := range []string{"| sh", "| bash"} {
		if strings.Contains(block, pipe) {
			t.Fatalf("the CI install example pipes the fetch into a shell (%q); a failed fetch could then exit 0 with nothing installed", pipe)
		}
	}
	if !strings.Contains(block, readmeScriptURL) {
		t.Fatalf("the CI install example does not fetch %s; update the test constant to the documented URL", readmeScriptURL)
	}
	block = strings.ReplaceAll(block, readmeScriptURL, srv.URL+"/main/install.sh")

	// A CI step composes the block with the commands that follow it.
	// Each runner gets its own HOME and marker file, so one runner's
	// follow-on cannot leak into the other's assertions — the marker
	// must never exist after a failed fetch.
	type shellRunner struct {
		name string
		argv func(script string) []string
	}
	runners := []shellRunner{
		{"sh", func(script string) []string { return []string{"sh", "-c", script} }},
	}
	if bash, err := exec.LookPath("bash"); err == nil {
		runners = append(runners, shellRunner{"bash-e-pipefail", func(script string) []string {
			return []string{bash, "-e", "-o", "pipefail", "-c", script}
		}})
	} else {
		t.Log("bash not installed; running the composed script under sh only")
	}
	for _, r := range runners {
		t.Run(r.name, func(t *testing.T) {
			home := t.TempDir()
			marker := filepath.Join(t.TempDir(), "follow-on-ran")
			script := block + `printf ran > "$MARKER"` + "\n"
			f.mu.Lock()
			f.requests = nil
			f.mu.Unlock()
			var out, errOut strings.Builder
			argv := r.argv(script)
			cmd := exec.Command(argv[0], argv[1:]...)
			// Same isolation as installRun, plus KIND_OCP_INSTALL_BASE
			// so even a regression that executes the installer stays
			// on the fixture.
			cmd.Env = append(cmd.Environ(),
				"HOME="+home,
				"CURL_HOME="+home,
				"XDG_CONFIG_HOME="+home,
				"KIND_OCP_INSTALL_BASE="+srv.URL+"/releases",
				"MARKER="+marker,
			)
			cmd.Stdout = &out
			cmd.Stderr = &errOut
			err := cmd.Run()
			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.ExitCode() != 22 {
				t.Fatalf("the CI install example must fail with curl's own status (22) when the script fetch fails; got %v\nstdout:\n%s\nstderr:\n%s", err, out.String(), errOut.String())
			}
			if _, err := os.Stat(marker); !errors.Is(err, fs.ErrNotExist) {
				t.Fatal("the step continued past the failed fetch: the follow-on command ran")
			}
			if len(f.requests) != 1 || f.requests[0] != "/main/install.sh" {
				t.Fatalf("the failed fetch must be the example's only request; served: %v", f.requests)
			}
			if _, err := os.Stat(filepath.Join(home, ".local", "bin", "kind-ocp")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("a failed fetch must install nothing; stat: %v", err)
			}
		})
	}
}

// TestReadmeCIInstallExampleRunsThePin holds the other half of the
// CI example's contract: what a later kind-ocp in the same step runs.
// The block installs a pinned release into ~/.local/bin, but the
// installer cannot change its caller's PATH — a kind-ocp already on
// the runner, preinstalled on the image or left by an earlier setup
// step, sits earlier on PATH than the fresh install, so a bare
// kind-ocp after the block runs the stale binary with the pin unused
// beside it. The block's export PATH line is the fix. The test
// extracts the block with the fail-closed test's rule, proves the
// documented URL and pin are present, and rewrites only the URL onto
// a fixture that serves the real install.sh beside a release tree
// whose pinned artifact is an executable script — the pin's
// observable effect. A decoy kind-ocp is planted on PATH ahead of the
// install directory (which is not on PATH at all until the export
// puts it there), a follow-on bare kind-ocp is appended, and the
// composed script runs under plain sh: the follow-on must run the
// pin, never the decoy. Dropping the export line from the README
// makes the decoy win and the test fail.
func TestReadmeCIInstallExampleRunsThePin(t *testing.T) {
	f := newFixtureRelease()
	f.setArtifact(readmePinnedVersion, "kind-ocp-linux-amd64",
		[]byte("#!/bin/sh\necho \"the pinned kind-ocp ran\"\n"))
	installer, err := os.ReadFile(installScript)
	if err != nil {
		t.Fatalf("reading install.sh: %v", err)
	}
	inner := f.handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/main/install.sh" {
			_, _ = w.Write(installer)
			return
		}
		inner.ServeHTTP(w, r)
	}))
	defer srv.Close()

	var block string
	for _, b := range readmeShBlocks(t) {
		if strings.Contains(b, "install.sh") && strings.Contains(b, "--version") {
			block = b
			break
		}
	}
	if block == "" {
		t.Fatal("README.md carries no sh block pinning a release through install.sh --version")
	}
	if !strings.Contains(block, readmeScriptURL) {
		t.Fatalf("the CI install example does not fetch %s; update the test constant to the documented URL", readmeScriptURL)
	}
	if !strings.Contains(block, "--version "+readmePinnedVersion) {
		t.Fatalf("the CI install example does not pin %s; update the test constant to the documented pin", readmePinnedVersion)
	}
	block = strings.ReplaceAll(block, readmeScriptURL, srv.URL+"/main/install.sh")

	// The uname shim fixes the platform the installer maps — and so
	// the artifact name the pin is served under — regardless of the
	// host running the test.
	shimDir := t.TempDir()
	uname := "#!/bin/sh\n" +
		"if [ \"$1\" = -s ]; then printf '%s\\n' 'Linux'; exit 0; fi\n" +
		"if [ \"$1\" = -m ]; then printf '%s\\n' 'x86_64'; exit 0; fi\n" +
		"exit 1\n"
	if err := os.WriteFile(filepath.Join(shimDir, "uname"), []byte(uname), 0o755); err != nil {
		t.Fatal(err)
	}
	// The decoy is the kind-ocp the runner already had: on PATH,
	// ahead of the install directory.
	decoyDir := t.TempDir()
	decoy := "#!/bin/sh\necho \"the stale kind-ocp on PATH ran\"\n"
	if err := os.WriteFile(filepath.Join(decoyDir, "kind-ocp"), []byte(decoy), 0o755); err != nil {
		t.Fatal(err)
	}

	home := t.TempDir()
	var out, errOut strings.Builder
	cmd := exec.Command("sh", "-c", block+"kind-ocp\n")
	// Same isolation as installRun: KIND_OCP_INSTALL_BASE keeps the
	// installer on the fixture, and the pinned-down PATH carries the
	// uname shim and the decoy ahead of the ambient PATH — the
	// install directory joins it only through the block's export.
	cmd.Env = append(cmd.Environ(),
		"HOME="+home,
		"CURL_HOME="+home,
		"XDG_CONFIG_HOME="+home,
		"KIND_OCP_INSTALL_BASE="+srv.URL+"/releases",
		"PATH="+shimDir+string(os.PathListSeparator)+decoyDir+string(os.PathListSeparator)+os.Getenv("PATH"),
	)
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	if err := cmd.Run(); err != nil {
		t.Fatalf("the composed CI install example failed: %v\nstdout:\n%s\nstderr:\n%s", err, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "the pinned kind-ocp ran") {
		t.Fatalf("the follow-on kind-ocp did not run the installed pin; stdout:\n%s", out.String())
	}
	if strings.Contains(out.String(), "the stale kind-ocp on PATH ran") {
		t.Fatalf("the follow-on kind-ocp ran the stale decoy planted ahead of the install dir; stdout:\n%s", out.String())
	}
}

// TestInstallScriptUmaskSafety runs the installer with the default
// bin directory under umask 002 — the Debian usergroups default, and
// the environment the released binary's state checks were observed
// failing in. A fresh install must not leave ~/.local (or bin)
// group-writable: ~/.local is an ancestor of kind-ocp's default state
// root, whose safety checks refuse group-writable ancestors, so an
// installer creating it 0775 bricks the fresh-install path. The
// installed binary must be exactly 0755 at publication — the moment
// it appears at the public path, not only at script exit — because
// mv preserves the source mode and the download's umask-born mode
// would be 0664; an mv shim on PATH records a mode-preserving copy
// (cp -p) of what crosses, so the assertion sees the publication
// mode even though the script keeps running.
func TestInstallScriptUmaskSafety(t *testing.T) {
	f := newFixtureRelease()
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	recordDir := t.TempDir()
	shimDir := t.TempDir()
	// mv -f SRC DST: record SRC's bytes and mode, then run the real mv.
	// SRC is the first non-flag operand that is an existing file.
	shim := "#!/bin/sh\n" +
		"for f in \"$@\"; do\n" +
		"case \"$f\" in -*) continue ;; esac\n" +
		"if [ -f \"$f\" ]; then cp -p \"$f\" '" + filepath.Join(recordDir, "published") + "'; break; fi\n" +
		"done\n" +
		"exec /bin/mv \"$@\"\n"
	if err := os.WriteFile(filepath.Join(shimDir, "mv"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	res := installRun{unameS: "Linux", unameM: "x86_64", pathPrepend: shimDir, umask: "002"}.run(t, srv.URL+"/releases")
	if res.err != nil {
		t.Fatalf("install under umask 002 failed: %v\nstderr:\n%s", res.err, res.stderr)
	}
	for _, dir := range []string{
		filepath.Join(res.home, ".local"),
		filepath.Join(res.home, ".local", "bin"),
	} {
		fi, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("the installer did not create %s: %v", dir, err)
		}
		if !fi.IsDir() {
			t.Fatalf("%s is not a directory", dir)
		}
		if fi.Mode().Perm()&0o020 != 0 {
			t.Fatalf("the installer created %s group-writable (%04o); kind-ocp refuses a group-writable ancestor of its state root", dir, fi.Mode().Perm())
		}
	}
	installed := filepath.Join(res.home, ".local", "bin", "kind-ocp")
	fi, err := os.Stat(installed)
	if err != nil {
		t.Fatalf("the binary was not installed at %s: %v", installed, err)
	}
	if got := fi.Mode().Perm(); got != 0o755 {
		t.Fatalf("the installed binary is %04o, want 0755", got)
	}
	published, err := os.Stat(filepath.Join(recordDir, "published"))
	if err != nil {
		t.Fatalf("the mv shim never saw the artifact move: %v", err)
	}
	if got := published.Mode().Perm(); got != 0o755 {
		t.Fatalf("the artifact crossed into the public bin dir with mode %04o, want 0755 at publication", got)
	}
}

// TestInstallScriptStagesInsideBinDir pins the staging location: the
// private staging directory is created inside the chosen bin
// directory, so the final mv is a same-filesystem rename — atomic,
// all-or-nothing — and the run leaves the bin directory holding only
// the installed binary.
func TestInstallScriptStagesInsideBinDir(t *testing.T) {
	f := newFixtureRelease()
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	binDir := t.TempDir()
	recordDir := t.TempDir()
	shimDir := t.TempDir()
	// mv -f SRC DST: record SRC's path, then run the real mv. SRC is
	// the first non-flag operand that is an existing file.
	shim := "#!/bin/sh\n" +
		"for f in \"$@\"; do\n" +
		"case \"$f\" in -*) continue ;; esac\n" +
		"if [ -f \"$f\" ]; then printf '%s\\n' \"$f\" > '" + filepath.Join(recordDir, "srcpath") + "'; break; fi\n" +
		"done\n" +
		"exec /bin/mv \"$@\"\n"
	if err := os.WriteFile(filepath.Join(shimDir, "mv"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	res := installRun{unameS: "Linux", unameM: "x86_64", pathPrepend: shimDir, args: []string{"--bin-dir", binDir}}.run(t, srv.URL+"/releases")
	if res.err != nil {
		t.Fatalf("install failed: %v\nstderr:\n%s", res.err, res.stderr)
	}
	src, err := os.ReadFile(filepath.Join(recordDir, "srcpath"))
	if err != nil {
		t.Fatalf("the mv shim never saw the artifact move: %v", err)
	}
	stagingDir := filepath.Dir(strings.TrimRight(string(src), "\n"))
	if rel, err := filepath.Rel(binDir, stagingDir); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		t.Fatalf("the artifact was staged in %s, outside the bin dir %s - the final mv would cross filesystems", stagingDir, binDir)
	}
	entries, err := os.ReadDir(binDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "kind-ocp" {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("the successful run left the bin dir holding %v, want only kind-ocp", names)
	}
}

// TestInstallScriptFailedStagingWritePreservesExisting pins the
// failure half of the staging contract: a download that fails partway
// (a curl shim writes a truncated artifact into staging and exits the
// way curl does on a mid-transfer error) must leave an
// already-installed binary untouched in content and mode, and leave
// no staging residue.
func TestInstallScriptFailedStagingWritePreservesExisting(t *testing.T) {
	f := newFixtureRelease()
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	binDir := t.TempDir()
	existing := filepath.Join(binDir, "kind-ocp")
	want := []byte("the working binary that must survive a failed install\n")
	if err := os.WriteFile(existing, want, 0o755); err != nil {
		t.Fatal(err)
	}
	shimDir := t.TempDir()
	shim := "#!/bin/sh\n" +
		"out=\n" +
		"prev=\n" +
		"for a in \"$@\"; do\n" +
		"if [ \"$prev\" = -o ]; then out=$a; fi\n" +
		"prev=$a\n" +
		"done\n" +
		"case \"$out\" in\n" +
		"*kind-ocp-linux-amd64) printf 'partial bytes that will never verify\\n' > \"$out\"; exit 1 ;;\n" +
		"esac\n" +
		"exec /usr/bin/curl \"$@\"\n"
	if err := os.WriteFile(filepath.Join(shimDir, "curl"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	res := installRun{unameS: "Linux", unameM: "x86_64", pathPrepend: shimDir, args: []string{"--bin-dir", binDir}}.run(t, srv.URL+"/releases")
	if res.err == nil {
		t.Fatalf("the run succeeded despite the failed staging write; stdout:\n%s", res.stdout)
	}
	if !strings.Contains(res.stderr, "downloading kind-ocp-linux-amd64 failed") {
		t.Fatalf("the failure does not name the failed download; stderr:\n%s", res.stderr)
	}
	got, err := os.ReadFile(existing)
	if err != nil {
		t.Fatalf("the existing binary is gone: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("the failed staging write replaced the existing binary; it now holds %q", got)
	}
	fi, err := os.Stat(existing)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o755 {
		t.Fatalf("the existing binary's mode is %04o, want 0755", perm)
	}
	entries, err := os.ReadDir(binDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "kind-ocp" {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("the failed run left the bin dir holding %v, want only kind-ocp", names)
	}
}

// TestInstallScriptLeavesExistingDirsAlone pins the other half of the
// mkdir contract: directories that already exist keep their modes.
// The installer must not chmod a user's directories — not even a
// group-writable one, which is the user's to fix (the README's
// prerequisites say how).
func TestInstallScriptLeavesExistingDirsAlone(t *testing.T) {
	f := newFixtureRelease()
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	binDir := t.TempDir()
	if err := os.Chmod(binDir, 0o777); err != nil {
		t.Fatal(err)
	}
	res := installRun{unameS: "Linux", unameM: "x86_64", args: []string{"--bin-dir", binDir}}.run(t, srv.URL+"/releases")
	if res.err != nil {
		t.Fatalf("install failed: %v\nstderr:\n%s", res.err, res.stderr)
	}
	fi, err := os.Stat(binDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o777 {
		t.Fatalf("the installer changed the existing bin dir mode to %04o, want 0777 untouched", got)
	}
	if fi, err := os.Stat(filepath.Join(binDir, "kind-ocp")); err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("the binary was not installed 0755 (stat error: %v)", err)
	}
}

// TestInstallScriptRefusesDirectoryTarget pins the install-step
// refusal for a directory at the destination path: mv would move the
// artifact inside it and report success. The refusal must hold both
// when the directory is there before the run and when it appears
// while the artifact downloads. Either way the run exits nonzero
// naming the directory and leaves it empty — mv preserves the
// artifact's platform basename (kind-ocp-<os>-<arch>), so emptiness
// is asserted, not any one name.
func TestInstallScriptRefusesDirectoryTarget(t *testing.T) {
	assertRefused := func(t *testing.T, res installResult, target string) {
		t.Helper()
		if res.err == nil {
			t.Fatalf("the installer reported success with a directory at the target; stdout:\n%s", res.stdout)
		}
		if !strings.Contains(res.stderr, "is a directory") {
			t.Fatalf("the refusal does not name the directory; stderr:\n%s", res.stderr)
		}
		entries, err := os.ReadDir(target)
		if err != nil {
			t.Fatalf("reading the directory target: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("the refusal left %d entries inside the directory target", len(entries))
		}
	}
	t.Run("already present", func(t *testing.T) {
		f := newFixtureRelease()
		srv := httptest.NewServer(f.handler())
		defer srv.Close()
		binDir := t.TempDir()
		target := filepath.Join(binDir, "kind-ocp")
		if err := os.Mkdir(target, 0o755); err != nil {
			t.Fatal(err)
		}
		res := installRun{unameS: "Linux", unameM: "x86_64", args: []string{"--bin-dir", binDir}}.run(t, srv.URL+"/releases")
		assertRefused(t, res, target)
	})
	t.Run("appears during download", func(t *testing.T) {
		f := newFixtureRelease()
		binDir := t.TempDir()
		target := filepath.Join(binDir, "kind-ocp")
		// The fixture creates the target directory as the artifact
		// GET arrives — after any guard that ran before the
		// downloads — and serves the checksum-valid artifact anyway.
		inner := f.handler()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/releases/download/"+f.latest+"/kind-ocp-linux-amd64" {
				_ = os.Mkdir(target, 0o755)
			}
			inner.ServeHTTP(w, r)
		}))
		defer srv.Close()
		res := installRun{unameS: "Linux", unameM: "x86_64", args: []string{"--bin-dir", binDir}}.run(t, srv.URL+"/releases")
		assertRefused(t, res, target)
	})
}

// TestInstallScriptResolvesLatestOnce proves the single-resolution
// contract against a mid-install release rollover: the fixture flips
// its latest pointer right after serving the first redirect, so a
// script that followed latest per asset would fetch the binary and
// the manifest from two different releases and fail the checksum.
// The resolved run installs exactly the release the resolution saw,
// with one request through latest.
func TestInstallScriptResolvesLatestOnce(t *testing.T) {
	f := newFixtureRelease()
	inner := f.handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inner.ServeHTTP(w, r)
		if !strings.HasPrefix(r.URL.Path, "/releases/latest/") {
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.latestRequests++
		if f.latestRequests == 1 {
			f.latest = "v0.1.0"
		}
	}))
	defer srv.Close()
	binDir := t.TempDir()
	res := installRun{unameS: "Linux", unameM: "x86_64", args: []string{"--bin-dir", binDir}}.run(t, srv.URL+"/releases")
	if res.err != nil {
		t.Fatalf("install failed across a simulated mid-install release rollover: %v\nstderr:\n%s", res.err, res.stderr)
	}
	b, err := os.ReadFile(filepath.Join(binDir, "kind-ocp"))
	if err != nil {
		t.Fatalf("reading the installed binary: %v", err)
	}
	if want := f.trees["v0.4.0"]["kind-ocp-linux-amd64"]; !bytes.Equal(b, want) {
		t.Fatal("the install did not serve the release the resolution saw")
	}
	if n := countRequests(f, "/releases/latest/"); n != 1 {
		t.Fatalf("the installer hit the latest redirect %d times, want 1; requests: %v", n, f.requests)
	}
}

func TestInstallScriptLatestAfterOwnerTransfer(t *testing.T) {
	const oldOwner = "/guzalv/kind-ocp"
	const newOwner = "/stackrox/kind-ocp"
	const latestPath = "/releases/latest/download/SHA256SUMS"
	f := newFixtureRelease()
	moved := http.StripPrefix(newOwner, f.handler())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == oldOwner+latestPath {
			http.Redirect(w, r, newOwner+latestPath, http.StatusMovedPermanently)
			return
		}
		if r.URL.Path == newOwner+latestPath {
			http.Redirect(w, r, newOwner+"/releases/download/"+f.latest+"/SHA256SUMS", http.StatusFound)
			return
		}
		moved.ServeHTTP(w, r)
	}))
	defer srv.Close()

	binDir := t.TempDir()
	res := installRun{unameS: "Linux", unameM: "x86_64", args: []string{"--bin-dir", binDir}}.run(t, srv.URL+oldOwner+"/releases")
	if res.err != nil {
		t.Fatalf("install failed after the owner transfer: %v\nstderr:\n%s", res.err, res.stderr)
	}
	b, err := os.ReadFile(filepath.Join(binDir, "kind-ocp"))
	if err != nil {
		t.Fatal(err)
	}
	if want := f.trees[f.latest]["kind-ocp-linux-amd64"]; !bytes.Equal(b, want) {
		t.Fatal("the install did not use the new owner's tagged release")
	}
}

// TestInstallScriptRejectsForeignOriginMoveRedirect pins the
// move-acceptance case's negative: a redirect off the trusted origin
// — however plausible its path looks — falls through to the fail-closed
// tag case, so the pipe never follows a stranger's server.
func TestInstallScriptRejectsForeignOriginMoveRedirect(t *testing.T) {
	const oldOwner = "/guzalv/kind-ocp"
	const latestPath = "/releases/latest/download/SHA256SUMS"
	f := newFixtureRelease()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == oldOwner+latestPath {
			http.Redirect(w, r, "https://kind-ocp-attacker.example.com/stackrox/kind-ocp"+latestPath, http.StatusMovedPermanently)
			return
		}
		f.handler().ServeHTTP(w, r)
	}))
	defer srv.Close()

	binDir := t.TempDir()
	res := installRun{unameS: "Linux", unameM: "x86_64", args: []string{"--bin-dir", binDir}}.run(t, srv.URL+oldOwner+"/releases")
	if res.err == nil {
		t.Fatal("install followed a foreign-origin move redirect")
	}
	if !strings.Contains(res.stderr, "cannot find the newest release tag") {
		t.Fatalf("wrong failure: %v\nstderr:\n%s", res.err, res.stderr)
	}
	if _, err := os.Stat(filepath.Join(binDir, "kind-ocp")); err == nil {
		t.Error("a failed resolution still wrote a binary")
	}
}

// TestInstallScriptLatestProbeIgnoresCurlrcRedirects reproduces the
// user environment the resolution probe must survive: a ~/.curlrc
// with `location` (curl's config file, applied to every invocation).
// The probe reads the tag out of %{redirect_url}; a curl that follows
// the redirect itself lands on the manifest body and reports an empty
// redirect_url, failing the install. The probe's --no-location
// overrides the config file — command-line options win — so the
// install succeeds.
func TestInstallScriptLatestProbeIgnoresCurlrcRedirects(t *testing.T) {
	f := newFixtureRelease()
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	binDir := t.TempDir()
	res := installRun{unameS: "Linux", unameM: "x86_64", args: []string{"--bin-dir", binDir}, curlrc: "location\n"}.run(t, srv.URL+"/releases")
	if res.err != nil {
		t.Fatalf("install failed with a location directive in ~/.curlrc: %v\nstderr:\n%s", res.err, res.stderr)
	}
	if fi, err := os.Stat(filepath.Join(binDir, "kind-ocp")); err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("the binary was not installed 0755 (stat error: %v)", err)
	}
}

func containsRequest(f *fixtureRelease, path string) bool {
	return countRequests(f, path) > 0
}

func countRequests(f *fixtureRelease, prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if strings.HasPrefix(r, prefix) {
			n++
		}
	}
	return n
}
