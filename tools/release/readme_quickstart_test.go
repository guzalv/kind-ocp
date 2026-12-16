package release

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The Quick start recipe is pasted unconditionally, so the block
// must be safe to paste into a shell that already holds kind-ocp
// state: an existing kind-ocp.yaml in the working directory, a
// stale kind-ocp at the install path, inherited KIND_OCP_* scope
// exports, and a KUBECONFIG of the user's own. The two tests below
// run the block as extracted from the README, under bash, with the
// real install.sh serving a stub kind-ocp through the fixture
// release — the same harness shape as the CI install example tests.

// readmeFencedBlocks returns the contents of every fenced block in
// the README tagged with the given language, in document order.
func readmeFencedBlocks(t *testing.T, lang string) []string {
	t.Helper()
	body, err := os.ReadFile(readmeFile)
	if err != nil {
		t.Fatalf("reading README.md: %v", err)
	}
	var blocks []string
	var cur []string
	inBlock := false
	for _, line := range strings.Split(string(body), "\n") {
		switch {
		case strings.HasPrefix(line, "```"+lang):
			inBlock, cur = true, nil
		case inBlock && strings.HasPrefix(line, "```"):
			inBlock = false
			blocks = append(blocks, strings.Join(cur, "\n")+"\n")
		case inBlock:
			cur = append(cur, line)
		}
	}
	return blocks
}

// recipeBlock extracts the README's Quick start block: the only
// bash-fenced block, and the only one that pipes install.sh (the CI
// example fetches the script without a pipe).
func recipeBlock(t *testing.T) string {
	t.Helper()
	for _, b := range readmeFencedBlocks(t, "bash") {
		if strings.Contains(b, "install.sh") {
			return b
		}
	}
	t.Fatal("README.md carries no bash block piping install.sh")
	return ""
}

// recipeScopeKeys are the environment variables that outrank the
// config file (KIND_OCP_PREFIX, COUNT, PROFILE) or redirect config
// lookup (KIND_OCP_CONFIG). The paste must neutralize all four.
var recipeScopeKeys = []string{"KIND_OCP_CONFIG", "KIND_OCP_PREFIX", "KIND_OCP_COUNT", "KIND_OCP_PROFILE"}

// recipePreExistingConfig is the working directory's kind-ocp.yaml
// before the paste. The block must leave it byte-identical — the
// pre-hardening recipe truncated it with `cat > kind-ocp.yaml`.
const recipePreExistingConfig = "count: 9\nprefix: precious\n# a config the paste must not touch\n"

// recipePreExistingKubeconfig is the KUBECONFIG the shell carries
// into the paste; it must still hold that value after it.
const recipePreExistingKubeconfig = "/pre-existing/kubeconfig"

// recipeSubcommands are the kind-ocp commands the paste runs, in order.
var recipeSubcommands = []string{"create", "kubeconfig", "verify", "delete"}

// recipeStubKindOcp is the kind-ocp the fixture release serves as
// the linux-amd64 artifact, so the paste's install pipe installs a
// script the test can observe. Every invocation is recorded with its
// arguments, the KIND_OCP_* values it actually saw, and a copy of
// the --config file it was passed; `kubeconfig` prints a fixed path;
// `create` exits 1 when a fail-create marker exists — the failure
// the paste must stop at.
const recipeStubKindOcp = `#!/bin/sh
printf '%s\n' "invocation:$*" >> "$RECIPE_STUB_DIR/invocations"
printf '%s\n' "$1 KIND_OCP_CONFIG=${KIND_OCP_CONFIG-unset} KIND_OCP_PREFIX=${KIND_OCP_PREFIX-unset} KIND_OCP_COUNT=${KIND_OCP_COUNT-unset} KIND_OCP_PROFILE=${KIND_OCP_PROFILE-unset}" >> "$RECIPE_STUB_DIR/env"
prev=
for a in "$@"; do
  if [ "$prev" = "--config" ]; then cp "$a" "$RECIPE_STUB_DIR/config-$1"; fi
  prev=$a
done
if [ "$1" = create ] && [ -f "$RECIPE_STUB_DIR/fail-create" ]; then
  echo "simulated create failure" >&2
  exit 1
fi
if [ "$1" = kubeconfig ]; then
  echo stub-kubeconfig-path
fi
exit 0
`

// recipeStubKubectl stands in for kubectl: it records the
// KUBECONFIG the paste exported and answers the assertion. printf,
// not echo: the assertion's jsonpath argument carries a literal \n
// that some sh echo implementations (macOS among them) would turn
// into a real newline.
const recipeStubKubectl = `#!/bin/sh
printf '%s\n' "kubectl KUBECONFIG=${KUBECONFIG-unset} args: $*" >> "$RECIPE_STUB_DIR/invocations"
printf '%s\n' None
`

// recipeRun is one execution of the extracted Quick start block
// under bash: the fixture serves the real install.sh and installs
// the stub kind-ocp as the linux-amd64 artifact of the latest
// release; kubectl is a shim on PATH; the paste runs in a working
// directory that already holds kind-ocp.yaml; a stale kind-ocp sits
// at the exact install path; and the environment carries every
// inherited value the paste must neutralize. refuseInstall fails the
// install.sh fetch; failCreate makes the stub's create exit 1.
type recipeRun struct {
	refuseInstall bool
	failCreate    bool
}

// recipeResult is one completed paste: the sandbox's directories and
// streams, and the run error.
type recipeResult struct {
	home    string
	workdir string
	stubDir string
	stdout  string
	stderr  string
	err     error
}

// run executes block (plus an optional probe script appended after
// it) and returns what the paste did. The probe runs in the same
// outer shell, so it observes what the paste left behind there.
func (r recipeRun) run(t *testing.T, block, probe string) recipeResult {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not installed; the Quick start block is documented for bash")
	}
	f := newFixtureRelease()
	f.setArtifact(f.latest, "kind-ocp-linux-amd64", []byte(recipeStubKindOcp))
	installer, err := os.ReadFile(installScript)
	if err != nil {
		t.Fatalf("reading install.sh: %v", err)
	}
	inner := f.handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/main/install.sh" {
			if r.refuseInstall {
				http.NotFound(w, req)
				return
			}
			_, _ = w.Write(installer)
			return
		}
		inner.ServeHTTP(w, req)
	}))
	defer srv.Close()

	// The uname shim fixes the platform the installer maps, so the
	// stub is the artifact it installs.
	shimDir := t.TempDir()
	uname := "#!/bin/sh\n" +
		"if [ \"$1\" = -s ]; then printf '%s\\n' 'Linux'; exit 0; fi\n" +
		"if [ \"$1\" = -m ]; then printf '%s\\n' 'x86_64'; exit 0; fi\n" +
		"exit 1\n"
	if err := os.WriteFile(filepath.Join(shimDir, "uname"), []byte(uname), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shimDir, "kubectl"), []byte(recipeStubKubectl), 0o755); err != nil {
		t.Fatal(err)
	}

	home := t.TempDir()
	stubDir := t.TempDir()
	workdir := t.TempDir()
	sentinel := filepath.Join(workdir, "kind-ocp.yaml")
	if err := os.WriteFile(sentinel, []byte(recipePreExistingConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	if r.failCreate {
		if err := os.WriteFile(filepath.Join(stubDir, "fail-create"), []byte(""), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The stale kind-ocp already sitting at the install path: a paste
	// that runs past a failed step runs it instead of nothing.
	if err := os.MkdirAll(filepath.Join(home, ".local", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".local", "bin", "kind-ocp"), []byte(recipeStubKindOcp), 0o755); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(block, readmeScriptURL) {
		t.Fatalf("the Quick start block does not fetch %s; update the test constant to the documented URL", readmeScriptURL)
	}
	block = strings.ReplaceAll(block, readmeScriptURL, srv.URL+"/main/install.sh")

	var out, errOut strings.Builder
	cmd := exec.Command(bash, "-c", block+probe)
	cmd.Dir = workdir
	cmd.Env = append(cmd.Environ(),
		"HOME="+home,
		"CURL_HOME="+home,
		"XDG_CONFIG_HOME="+home,
		"KIND_OCP_INSTALL_BASE="+srv.URL+"/releases",
		"RECIPE_STUB_DIR="+stubDir,
		"PATH="+shimDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		// The inherited scope the paste must run without.
		"KIND_OCP_CONFIG="+sentinel,
		"KIND_OCP_PREFIX=kind-ocp",
		"KIND_OCP_COUNT=8",
		"KIND_OCP_PROFILE=full",
		"KUBECONFIG="+recipePreExistingKubeconfig,
	)
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	err = cmd.Run()
	return recipeResult{
		home:    home,
		workdir: workdir,
		stubDir: stubDir,
		stdout:  out.String(),
		stderr:  errOut.String(),
		err:     err,
	}
}

// outerShellProbe runs after the paste in the same outer shell and
// fails unless the paste left the shell as it found it: the block's
// variables stay subshell-local, KUBECONFIG keeps the value the
// shell had, and errexit did not leak (the bare `false` would end
// the script if it had, so the marker would never appear).
func outerShellProbe() string {
	return fmt.Sprintf(`
test "${ko+set}" != set || exit 91
test "${cfg+set}" != set || exit 92
test "$KUBECONFIG" = %s || exit 93
false
printf 'ok' > "$RECIPE_STUB_DIR/outer-shell-clean"
`, recipePreExistingKubeconfig)
}

// recipeRecorded reads one recorded file, failing when it does not
// exist.
func recipeRecorded(t *testing.T, res recipeResult, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(res.stubDir, name))
	if err != nil {
		t.Fatalf("the paste never produced %s (%v); stdout:\n%s\nstderr:\n%s", name, err, res.stdout, res.stderr)
	}
	return string(b)
}

// recipeLines reads one recorded file as lines.
func recipeLines(t *testing.T, res recipeResult, name string) []string {
	t.Helper()
	return strings.Split(strings.TrimRight(recipeRecorded(t, res, name), "\n"), "\n")
}

// recipeAssertSentinelIntact requires the working directory's
// kind-ocp.yaml to be byte-identical to what it held before the
// paste, and the directory to hold nothing else.
func recipeAssertSentinelIntact(t *testing.T, res recipeResult) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(res.workdir, "kind-ocp.yaml"))
	if err != nil {
		t.Fatalf("kind-ocp.yaml is gone from the working directory: %v", err)
	}
	if !bytes.Equal(got, []byte(recipePreExistingConfig)) {
		t.Fatalf("the paste rewrote the pre-existing kind-ocp.yaml; it now holds %q", got)
	}
	entries, err := os.ReadDir(res.workdir)
	if err != nil {
		t.Fatalf("reading the working directory: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "kind-ocp.yaml" {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("the paste left the working directory holding %v, want only the untouched kind-ocp.yaml", names)
	}
}

// TestReadmeQuickstartRecipeSparesExistingSetup runs the extracted
// Quick start block end to end in the hostile shell it must survive:
// a pre-existing kind-ocp.yaml in the working directory, inherited
// KIND_OCP_* scope exports for every setting, a KUBECONFIG of the
// user's own, and a stale kind-ocp at the install path. The block
// must install and run the stub through its own pipe, execute
// create → kubeconfig → kubectl → verify → delete in that order with
// the recipe's own scope (prefix kind-ocp-recipe, count 1, profile
// api-surface — every command resolves it from the config the paste
// wrote, not from the environment), see no KIND_OCP_* scope at all,
// trap-clean its throwaway config, leave the working directory and
// the outer shell untouched, and answer the assertion.
func TestReadmeQuickstartRecipeSparesExistingSetup(t *testing.T) {
	res := recipeRun{}.run(t, recipeBlock(t), outerShellProbe())
	if res.err != nil {
		t.Fatalf("the paste failed: %v\nstdout:\n%s\nstderr:\n%s", res.err, res.stdout, res.stderr)
	}
	recipeAssertSentinelIntact(t, res)

	invocations := recipeLines(t, res, "invocations")
	wantSequence := []string{
		"invocation:create --config ",
		"invocation:kubeconfig --config ",
		"kubectl KUBECONFIG=stub-kubeconfig-path args: ",
		"invocation:verify --config ",
		"invocation:delete --config ",
	}
	if len(invocations) != len(wantSequence) {
		t.Fatalf("the paste recorded %d invocations, want the %d of the recipe; recorded:\n%s",
			len(invocations), len(wantSequence), strings.Join(invocations, "\n"))
	}
	for i, want := range wantSequence {
		if !strings.HasPrefix(invocations[i], want) {
			t.Fatalf("invocation %d is %q, want it to start with %q", i, invocations[i], want)
		}
	}
	if !strings.Contains(invocations[1], "kind-ocp-recipe-1") {
		t.Fatalf("the kubeconfig invocation did not name the recipe's cluster: %q", invocations[1])
	}

	// Every kind-ocp invocation ran without any inherited scope, and
	// with the recipe's own config content — that is what confines
	// the prefix-wide delete to the cluster this paste created.
	envLines := recipeLines(t, res, "env")
	if len(envLines) != len(recipeSubcommands) {
		t.Fatalf("the stub recorded %d invocations, want %d", len(envLines), len(recipeSubcommands))
	}
	for i, line := range envLines {
		for _, key := range recipeScopeKeys {
			if !strings.Contains(line, key+"=unset") {
				t.Fatalf("invocation %d still saw an inherited %s: %q", i, key, line)
			}
		}
	}
	for _, sub := range recipeSubcommands {
		cfg := recipeRecorded(t, res, "config-"+sub)
		for _, want := range []string{
			"count: 1",
			"prefix: kind-ocp-recipe",
			"profile: api-surface",
			"layers: [config-openshift, openshift-api-crds]",
		} {
			if !strings.Contains(cfg, want) {
				t.Fatalf("the %s command resolved a config without %q; it saw:\n%s", sub, want, cfg)
			}
		}
	}

	// The throwaway config is gone: the trap removed it on the way
	// out of the paste's subshell.
	cfgPath := strings.TrimPrefix(invocations[0], wantSequence[0])
	if _, err := os.Stat(cfgPath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the paste's throwaway config %s survived (stat error: %v)", cfgPath, err)
	}

	// The outer shell the paste ran in keeps its own state.
	if _, err := os.Stat(filepath.Join(res.stubDir, "outer-shell-clean")); err != nil {
		t.Fatalf("the outer shell did not continue past the paste with its own state: %v", err)
	}
	if !strings.Contains(res.stdout, "None") {
		t.Fatalf("the assertion did not print None; stdout:\n%s", res.stdout)
	}
}

// TestReadmeQuickstartRecipeFailsClosed holds the failure halves of
// the paste's contract: a refused install fetch fails the whole
// paste with curl's own status (pipefail — the empty-reading bash
// would otherwise exit 0 and the paste would run the stale kind-ocp
// at the install path), and a failed create stops the paste before
// kubeconfig, the assertion, verify, and delete — nothing later
// runs, so a create that never succeeded can never reach the
// prefix-wide delete. Both legs must leave the pre-existing
// kind-ocp.yaml byte-identical and trap-clean the throwaway config.
func TestReadmeQuickstartRecipeFailsClosed(t *testing.T) {
	t.Run("refused install fetch", func(t *testing.T) {
		res := recipeRun{refuseInstall: true}.run(t, recipeBlock(t), "")
		var ee *exec.ExitError
		if !errors.As(res.err, &ee) || ee.ExitCode() != 22 {
			t.Fatalf("a refused install fetch must fail the paste with curl's own status (22); got %v\nstdout:\n%s\nstderr:\n%s", res.err, res.stdout, res.stderr)
		}
		if _, err := os.Stat(filepath.Join(res.stubDir, "invocations")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatal("kind-ocp ran despite the refused fetch — the paste did not stop at the pipe")
		}
		recipeAssertSentinelIntact(t, res)
	})
	t.Run("failed create stops before delete", func(t *testing.T) {
		res := recipeRun{failCreate: true}.run(t, recipeBlock(t), "")
		var ee *exec.ExitError
		if !errors.As(res.err, &ee) || ee.ExitCode() != 1 {
			t.Fatalf("a failed create must fail the paste with create's own status; got %v\nstdout:\n%s\nstderr:\n%s", res.err, res.stdout, res.stderr)
		}
		if !strings.Contains(res.stderr, "simulated create failure") {
			t.Fatalf("the stub's create never ran; stderr:\n%s", res.stderr)
		}
		invocations := recipeLines(t, res, "invocations")
		if len(invocations) != 1 || !strings.HasPrefix(invocations[0], "invocation:create --config ") {
			t.Fatalf("the paste ran past the failed create; recorded:\n%s", strings.Join(invocations, "\n"))
		}
		if _, err := os.Stat(filepath.Join(res.stubDir, "config-delete")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatal("delete ran despite the failed create")
		}
		if strings.Contains(res.stdout, "None") {
			t.Fatal("the assertion ran despite the failed create")
		}
		// The trap cleaned the throwaway config on the failure path too.
		cfgPath := strings.TrimPrefix(invocations[0], "invocation:create --config ")
		if _, err := os.Stat(cfgPath); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the throwaway config %s survived the failed paste (stat error: %v)", cfgPath, err)
		}
		recipeAssertSentinelIntact(t, res)
	})
}
