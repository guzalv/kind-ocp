package release

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The Quick start recipe is pasted unconditionally, so one
// table-driven test runs the block exactly as extracted from the
// README, under bash and under zsh (the two shells the README
// documents), in a shell that already holds kind-ocp state: a
// kind-ocp.yaml in the working directory, inherited KIND_OCP_*
// scope exports, a KUBECONFIG of the user's own, a stale kind-ocp
// at the install path, and leftover clusters — one at the default
// prefix, one under the recipe's own name shape. curl and kubectl
// are shims: the curl shim serves a three-line installer that
// copies the stub kind-ocp to the install path, so what is under
// test is the block's own shell mechanics — scope isolation, step
// order, fail-closed prerequisites, cleanup — while install.sh
// keeps its own contract tests in install_test.go. The stub
// kind-ocp models clusters as marker files named <prefix>-N:
// create writes one, delete removes every <prefix>-* file, so a
// paste whose prefix is not fresh to that paste deletes a
// pre-existing marker and fails the leg.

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

const (
	// recipePreExistingConfig is the working directory's
	// kind-ocp.yaml before the paste; the block must leave it
	// byte-identical.
	recipePreExistingConfig = "count: 9\nprefix: precious\n# a config the paste must not touch\n"
	// recipePreExistingKubeconfig is the KUBECONFIG the shell
	// carries into the paste and must still hold after it.
	recipePreExistingKubeconfig = "/pre-existing/kubeconfig"
)

// recipeLeftovers are clusters earlier runs left on the daemon: one
// at the default prefix (where an inherited KIND_OCP_PREFIX=kind-ocp
// would steer commands) and one under the recipe's name shape (what
// an earlier paste left behind after a failed verify). The paste
// must spare both.
var recipeLeftovers = []string{"kind-ocp-1", "kind-ocp-recipe-1"}

// recipeCurlShim serves the fake installer for the README's
// documented install.sh URL (any other URL fails with curl's own
// 22), and fails the same way when the leg's refuse-fetch marker
// exists — the failure pipefail must catch.
const recipeCurlShim = `#!/bin/sh
url=
for a in "$@"; do url=$a; done
if [ "$url" != "$RECIPE_INSTALL_URL" ] || [ -f "$RECIPE_STUB_DIR/refuse-fetch" ]; then
  printf 'curl shim: refusing %s\n' "$url" >&2
  exit 22
fi
cat "$RECIPE_FAKE_INSTALLER"
`

// recipeFakeInstaller is what the curl shim serves as install.sh:
// the one installer behavior the paste depends on. Checksums,
// platform mapping, and latest-release resolution stay in
// install_test.go.
const recipeFakeInstaller = `mkdir -p "$HOME/.local/bin"
cp "$RECIPE_STUB_KIND_OCP" "$HOME/.local/bin/kind-ocp"
chmod 0755 "$HOME/.local/bin/kind-ocp"
`

// recipeStubKindOcp is the kind-ocp the fake installer installs.
// Every invocation is recorded with its arguments, the KIND_OCP_*
// values it actually saw, and a copy of the --config file it was
// passed. The fail-create and fail-kubeconfig markers turn their
// commands into the failures the paste must stop at; clusters are
// modeled as marker files, so a non-fresh prefix deletes a
// pre-existing marker and fails the leg.
const recipeStubKindOcp = `#!/bin/sh
printf '%s\n' "invocation:$*" >> "$RECIPE_STUB_DIR/invocations"
printf '%s\n' "$1 KIND_OCP_CONFIG=${KIND_OCP_CONFIG-unset} KIND_OCP_PREFIX=${KIND_OCP_PREFIX-unset} KIND_OCP_COUNT=${KIND_OCP_COUNT-unset} KIND_OCP_PROFILE=${KIND_OCP_PROFILE-unset}" >> "$RECIPE_STUB_DIR/env"
cfg=
prev=
for a in "$@"; do
  if [ "$prev" = "--config" ]; then cfg=$a; fi
  prev=$a
done
[ -n "$cfg" ] && cp "$cfg" "$RECIPE_STUB_DIR/config-$1"
prefix=$(sed -n 's/^prefix: //p' "$cfg")
case $1 in
create)
  if [ -f "$RECIPE_STUB_DIR/fail-create" ]; then
    echo "simulated create failure" >&2
    exit 1
  fi
  mkdir -p "$RECIPE_STUB_DIR/clusters"
  printf x > "$RECIPE_STUB_DIR/clusters/$prefix-1"
  ;;
kubeconfig)
  if [ -f "$RECIPE_STUB_DIR/fail-kubeconfig" ]; then
    echo "simulated kubeconfig failure" >&2
    exit 17
  fi
  echo stub-kubeconfig-path
  ;;
delete)
  rm -f "$RECIPE_STUB_DIR"/clusters/"$prefix"-*
  ;;
esac
exit 0
`

// recipeStaleKindOcp sits at the install path before the paste; a
// paste that runs past a failed fetch executes it and fails the leg
// on the record it leaves.
const recipeStaleKindOcp = `#!/bin/sh
printf 'stale kind-ocp ran\n' >> "$RECIPE_STUB_DIR/stale-ran"
`

// recipeKubectlShim records the KUBECONFIG it saw and its arguments
// — the paste must pass --kubeconfig explicitly — and answers the
// assertion with the leg's answer file, or None.
const recipeKubectlShim = `#!/bin/sh
printf '%s\n' "kubectl KUBECONFIG=${KUBECONFIG-unset} args:$*" >> "$RECIPE_STUB_DIR/invocations"
if [ -f "$RECIPE_STUB_DIR/answer" ]; then
  cat "$RECIPE_STUB_DIR/answer"
else
  printf 'None\n'
fi
`

// recipeKubectlInvocation is the assertion as the kubectl shim
// records it: the paste's own kubeconfig passed explicitly, over
// the shell's inherited one.
const recipeKubectlInvocation = "kubectl KUBECONFIG=" + recipePreExistingKubeconfig +
	" args:--kubeconfig stub-kubeconfig-path get infrastructure cluster -o jsonpath={.status.platformStatus.type}"

// recipeHappySequence is one successful paste's recorded steps, in
// order; the temp config path varies per run, so each entry is a
// prefix of the recorded line.
var recipeHappySequence = []string{
	"invocation:create --config ",
	"invocation:kubeconfig --config ",
	recipeKubectlInvocation,
	"invocation:verify --config ",
	"invocation:delete --config ",
}

// recipeOuterProbe runs after the paste in the same outer shell,
// proving it survived with its own state — no leaked variables, no
// leaked errexit (the bare false would end the script if it had),
// KUBECONFIG and the inherited KIND_OCP_* exports intact — and
// reporting the paste's own exit status.
func recipeOuterProbe() string {
	return fmt.Sprintf(`
paste_status=$?
test "${ko+set}" != set || exit 91
test "${prefix+set}" != set || exit 92
test "${cfg+set}" != set || exit 95
test "${kubeconfig+set}" != set || exit 96
test "${platform+set}" != set || exit 97
test "$KUBECONFIG" = %s || exit 93
test "${KIND_OCP_PREFIX-}" = kind-ocp || exit 94
false
echo "PASTE-EXIT=$paste_status"
`, recipePreExistingKubeconfig)
}

// recipeBox is one leg's sandbox: a HOME holding the stale binary,
// a working directory holding the pre-existing kind-ocp.yaml, a
// stub directory the shims record into (pre-seeded with the leftover
// cluster markers), and a PATH directory holding the shims.
type recipeBox struct {
	home    string
	workdir string
	stubDir string
	shimDir string
}

func recipeMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newRecipeBox(t *testing.T) recipeBox {
	t.Helper()
	b := recipeBox{
		home:    t.TempDir(),
		workdir: t.TempDir(),
		stubDir: t.TempDir(),
		shimDir: t.TempDir(),
	}
	recipeMust(t, os.WriteFile(filepath.Join(b.shimDir, "curl"), []byte(recipeCurlShim), 0o755))
	recipeMust(t, os.WriteFile(filepath.Join(b.shimDir, "kubectl"), []byte(recipeKubectlShim), 0o755))
	recipeMust(t, os.WriteFile(filepath.Join(b.stubDir, "kind-ocp-stub"), []byte(recipeStubKindOcp), 0o755))
	recipeMust(t, os.WriteFile(filepath.Join(b.stubDir, "fake-installer"), []byte(recipeFakeInstaller), 0o644))
	recipeMust(t, os.MkdirAll(filepath.Join(b.stubDir, "clusters"), 0o755))
	for _, name := range recipeLeftovers {
		recipeMust(t, os.WriteFile(filepath.Join(b.stubDir, "clusters", name), []byte("x"), 0o644))
	}
	recipeMust(t, os.WriteFile(filepath.Join(b.workdir, "kind-ocp.yaml"), []byte(recipePreExistingConfig), 0o644))
	recipeMust(t, os.MkdirAll(filepath.Join(b.home, ".local", "bin"), 0o755))
	recipeMust(t, os.WriteFile(filepath.Join(b.home, ".local", "bin", "kind-ocp"), []byte(recipeStaleKindOcp), 0o755))
	return b
}

// paste runs the Quick start block once under the given shell in
// the box's hostile environment, with the outer-shell probe
// appended after it, and returns the streams plus the paste's own
// exit status as the probe captured it. Any failure of the outer
// shell itself fails the test here.
func (b recipeBox) paste(t *testing.T, shell, block string) (stdout, stderr string, pasteExit int) {
	t.Helper()
	var out, errOut strings.Builder
	cmd := exec.Command(shell, "-c", block+recipeOuterProbe())
	cmd.Dir = b.workdir
	cmd.Env = append(cmd.Environ(),
		"HOME="+b.home,
		"RECIPE_STUB_DIR="+b.stubDir,
		"RECIPE_FAKE_INSTALLER="+filepath.Join(b.stubDir, "fake-installer"),
		"RECIPE_STUB_KIND_OCP="+filepath.Join(b.stubDir, "kind-ocp-stub"),
		"RECIPE_INSTALL_URL="+readmeScriptURL,
		"PATH="+b.shimDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		// The inherited scope the paste must run without.
		"KIND_OCP_CONFIG="+filepath.Join(b.workdir, "kind-ocp.yaml"),
		"KIND_OCP_PREFIX=kind-ocp",
		"KIND_OCP_COUNT=8",
		"KIND_OCP_PROFILE=full",
		"KUBECONFIG="+recipePreExistingKubeconfig,
	)
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	if err := cmd.Run(); err != nil {
		t.Fatalf("the outer %s did not survive the paste with its own state: %v\nstdout:\n%s\nstderr:\n%s", shell, err, out.String(), errOut.String())
	}
	stdout, stderr = out.String(), errOut.String()
	var status string
	for _, line := range strings.Split(stdout, "\n") {
		if v, ok := strings.CutPrefix(line, "PASTE-EXIT="); ok {
			status = v
		}
	}
	if status == "" {
		t.Fatalf("the probe did not report the paste's exit status; stdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	pasteExit, err := strconv.Atoi(status)
	if err != nil {
		t.Fatalf("the probe reported a non-numeric paste exit status %q: %v", status, err)
	}
	return stdout, stderr, pasteExit
}

// read returns one recorded file, failing when it does not exist.
func (b recipeBox) read(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(b.stubDir, name))
	if err != nil {
		t.Fatalf("the paste never produced %s (%v)", name, err)
	}
	return string(body)
}

// lines returns one recorded file as lines; a file that was never
// written — nothing ran to write it — reads as empty.
func (b recipeBox) lines(t *testing.T, name string) []string {
	t.Helper()
	if _, err := os.Stat(filepath.Join(b.stubDir, name)); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	trimmed := strings.TrimRight(b.read(t, name), "\n")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

// kubeconfigNames returns the cluster-name argument of every
// recorded kubeconfig lookup, in order: one per paste, each
// carrying that paste's prefix.
func (b recipeBox) kubeconfigNames(t *testing.T) []string {
	t.Helper()
	var names []string
	for _, line := range b.lines(t, "invocations") {
		if !strings.HasPrefix(line, "invocation:kubeconfig --config ") {
			continue
		}
		fields := strings.Fields(line)
		names = append(names, fields[len(fields)-1])
	}
	return names
}

// configPrefix returns the prefix carried by the config copy the
// named subcommand resolved.
func (b recipeBox) configPrefix(t *testing.T, sub string) string {
	t.Helper()
	for _, line := range strings.Split(b.read(t, "config-"+sub), "\n") {
		if v, ok := strings.CutPrefix(line, "prefix: "); ok {
			return v
		}
	}
	t.Fatalf("the %s command's config carries no prefix; it saw:\n%s", sub, b.read(t, "config-"+sub))
	return ""
}

// assertClusters requires the stub's cluster set to be exactly the
// named markers: the leftovers survive, and everything the paste
// created but did not delete is still there.
func (b recipeBox) assertClusters(t *testing.T, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(b.stubDir, "clusters"))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	sorted := slices.Clone(want)
	slices.Sort(got)
	slices.Sort(sorted)
	if !slices.Equal(got, sorted) {
		t.Fatalf("the clusters the paste left behind are %v, want exactly %v", got, sorted)
	}
}

// assertSentinelIntact requires the working directory to hold only
// the pre-existing kind-ocp.yaml, byte-identical to what it held
// before the paste.
func (b recipeBox) assertSentinelIntact(t *testing.T) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(b.workdir, "kind-ocp.yaml"))
	if err != nil {
		t.Fatalf("kind-ocp.yaml is gone from the working directory: %v", err)
	}
	if !bytes.Equal(got, []byte(recipePreExistingConfig)) {
		t.Fatalf("the paste rewrote the pre-existing kind-ocp.yaml; it now holds %q", got)
	}
	entries, err := os.ReadDir(b.workdir)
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

// recipeLeg is one paste scenario. wantSequence is the exact list
// of recorded invocation prefixes the run must match; wantStdout
// and wantStderr are substrings the last paste's streams must
// carry; keepCluster expects the paste's own cluster to survive
// (create ran, delete did not).
type recipeLeg struct {
	name          string
	runs          int
	files         map[string]string
	wantPasteExit int
	wantSequence  []string
	wantStdout    []string
	wantStderr    []string
	keepCluster   bool
	check         func(t *testing.T, b recipeBox, stdout, stderr string)
}

var recipeLegs = []recipeLeg{
	{
		name:          "happy",
		wantPasteExit: 0,
		wantSequence:  recipeHappySequence,
		wantStdout:    []string{"platformStatus.type: None\n"},
		check: func(t *testing.T, b recipeBox, _, _ string) {
			// The lookup names the cluster this paste's config built:
			// one prefix for the config and the cluster name.
			prefix := b.configPrefix(t, "create")
			if names := b.kubeconfigNames(t); len(names) != 1 || names[0] != prefix+"-1" {
				t.Fatalf("the kubeconfig lookup did not name the config's own cluster: got %v, want [%s]", names, prefix+"-1")
			}
			// Every kind-ocp command resolved the isolated scope from
			// the config the paste wrote — that is what confines the
			// prefix-wide delete to the cluster this paste created.
			for _, sub := range []string{"create", "kubeconfig", "verify", "delete"} {
				cfg := b.read(t, "config-"+sub)
				for _, want := range []string{
					"count: 1",
					"prefix: " + prefix,
					"profile: api-surface",
					"layers: [config-openshift, openshift-api-crds]",
				} {
					if !strings.Contains(cfg, want) {
						t.Fatalf("the %s command resolved a config without %q; it saw:\n%s", sub, want, cfg)
					}
				}
			}
		},
	},
	{
		// A re-paste must not reuse the first paste's prefix: delete
		// is prefix-wide, so a shared prefix would let the second
		// paste delete a cluster it did not create.
		name:          "second paste gets a fresh prefix",
		runs:          2,
		wantPasteExit: 0,
		wantSequence:  append(append([]string(nil), recipeHappySequence...), recipeHappySequence...),
		check: func(t *testing.T, b recipeBox, _, _ string) {
			names := b.kubeconfigNames(t)
			if len(names) != 2 {
				t.Fatalf("two pastes recorded %d kubeconfig lookups, want 2", len(names))
			}
			if names[0] == names[1] {
				t.Fatalf("the second paste reused the first paste's prefix: %q", names[0])
			}
		},
	},
	{
		// pipefail makes the failed fetch fail the paste with curl's
		// own status; nothing later runs — in particular not the
		// stale kind-ocp already at the install path.
		name:          "refused install fetch",
		files:         map[string]string{"refuse-fetch": ""},
		wantPasteExit: 22,
		check: func(t *testing.T, b recipeBox, _, _ string) {
			if _, err := os.Stat(filepath.Join(b.stubDir, "stale-ran")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatal("the paste ran the stale kind-ocp despite the refused fetch")
			}
		},
	},
	{
		name:          "failed create stops before delete",
		files:         map[string]string{"fail-create": ""},
		wantPasteExit: 1,
		wantSequence:  []string{"invocation:create --config "},
		wantStderr:    []string{"simulated create failure"},
	},
	{
		// The kubeconfig path is assigned, not exported, so the
		// lookup's own failure status must stop the paste before the
		// assertion runs against an empty path.
		name:          "failed kubeconfig stops before the assertion",
		files:         map[string]string{"fail-kubeconfig": ""},
		wantPasteExit: 17,
		wantSequence: []string{
			"invocation:create --config ",
			"invocation:kubeconfig --config ",
		},
		wantStderr:  []string{"simulated kubeconfig failure"},
		keepCluster: true,
	},
	{
		// The assertion is compared, not just printed: a wrong answer
		// stops the paste before verify and delete, keeping the
		// cluster and naming the cleanup command.
		name:          "wrong assertion answer stops before delete",
		files:         map[string]string{"answer": "AWS\n"},
		wantPasteExit: 1,
		wantSequence: []string{
			"invocation:create --config ",
			"invocation:kubeconfig --config ",
			recipeKubectlInvocation,
		},
		wantStdout:  []string{"platformStatus.type: AWS"},
		wantStderr:  []string{`want platformStatus.type None, got "AWS"; cluster kept`},
		keepCluster: true,
		check: func(t *testing.T, b recipeBox, _, stderr string) {
			if want := "kind-ocp delete --config '' --prefix '" + b.configPrefix(t, "create") + "'"; !strings.Contains(stderr, want) {
				t.Fatalf("the failure did not name the cleanup command with this paste's prefix; want %q; stderr:\n%s", want, stderr)
			}
		},
	},
}

// TestReadmeQuickstartRecipePaste runs the extracted Quick start
// block through every leg under every documented shell. Each leg
// checks the paste's own exit status, the exact sequence of steps
// it ran, that every kind-ocp command ran without any inherited
// KIND_OCP_* scope, that the trap removed the throwaway config,
// that the working directory's kind-ocp.yaml stayed byte-identical,
// and that the leftover clusters survived; the leg's declarative
// expectations and check hold the rest.
func TestReadmeQuickstartRecipePaste(t *testing.T) {
	block := recipeBlock(t)
	if !strings.Contains(block, readmeScriptURL) {
		t.Fatalf("the Quick start block does not fetch %s; update the test constant to the documented URL", readmeScriptURL)
	}
	for _, shell := range recipeShells(t) {
		for _, leg := range recipeLegs {
			t.Run(shell+" paste: "+leg.name, func(t *testing.T) {
				b := newRecipeBox(t)
				for name, body := range leg.files {
					recipeMust(t, os.WriteFile(filepath.Join(b.stubDir, name), []byte(body), 0o644))
				}
				var stdout, stderr string
				for run := 0; run < max(leg.runs, 1); run++ {
					if run > 0 {
						// A second between pastes keeps their date +%s
						// distinct, so the freshness check cannot flake
						// on $RANDOM repeating.
						time.Sleep(time.Second)
					}
					var exit int
					stdout, stderr, exit = b.paste(t, shell, block)
					if exit != leg.wantPasteExit {
						t.Fatalf("paste %d exited %d, want %d\nstdout:\n%s\nstderr:\n%s", run+1, exit, leg.wantPasteExit, stdout, stderr)
					}
					b.assertSentinelIntact(t)
				}
				got := b.lines(t, "invocations")
				if len(got) != len(leg.wantSequence) {
					t.Fatalf("the paste recorded %d invocations, want %d:\n%s", len(got), len(leg.wantSequence), strings.Join(got, "\n"))
				}
				for i, want := range leg.wantSequence {
					if !strings.HasPrefix(got[i], want) {
						t.Fatalf("invocation %d is %q, want it to start with %q", i, got[i], want)
					}
				}
				for _, line := range b.lines(t, "env") {
					for _, key := range recipeScopeKeys {
						if !strings.Contains(line, key+"=unset") {
							t.Fatalf("a kind-ocp invocation still saw an inherited %s: %q", key, line)
						}
					}
				}
				for _, line := range got {
					if !strings.HasPrefix(line, "invocation:create --config ") {
						continue
					}
					cfg := strings.TrimPrefix(line, "invocation:create --config ")
					if _, err := os.Stat(cfg); !errors.Is(err, fs.ErrNotExist) {
						t.Fatalf("the throwaway config %s survived the paste (stat error: %v)", cfg, err)
					}
				}
				wantClusters := append([]string(nil), recipeLeftovers...)
				if leg.keepCluster {
					wantClusters = append(wantClusters, b.configPrefix(t, "create")+"-1")
				}
				b.assertClusters(t, wantClusters...)
				for _, want := range leg.wantStdout {
					if !strings.Contains(stdout, want) {
						t.Fatalf("the paste's stdout does not carry %q; stdout:\n%s", want, stdout)
					}
				}
				for _, want := range leg.wantStderr {
					if !strings.Contains(stderr, want) {
						t.Fatalf("the paste's stderr does not carry %q; stderr:\n%s", want, stderr)
					}
				}
				if leg.check != nil {
					leg.check(t, b, stdout, stderr)
				}
			})
		}
	}
}

// recipeShells returns the shells the README documents that this
// machine carries. The legs run under each; a missing shell skips
// (zsh is not preinstalled on every CI image).
func recipeShells(t *testing.T) []string {
	t.Helper()
	var shells []string
	for _, name := range []string{"bash", "zsh"} {
		if _, err := exec.LookPath(name); err == nil {
			shells = append(shells, name)
		} else {
			t.Logf("%s is not installed; the Quick start legs skip it (the README documents bash or zsh)", name)
		}
	}
	return shells
}
