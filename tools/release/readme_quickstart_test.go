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
)

// The Quick start recipe is pasted unconditionally, so one
// table-driven test runs the block exactly as extracted from
// examples/readme.md, under bash and under zsh (the two shells
// its prose documents), in a shell that already holds kind-ocp
// state: a
// kind-ocp.yaml in the working directory, inherited KIND_OCP_*
// scope exports (the install-base override among them — it steers
// the install pipe's origin, and the paste runs what the pipe
// installs), a KUBECONFIG of the user's own, a stale kind-ocp
// at the install path, and leftover clusters — one at the default
// prefix, one under the recipe's own name shape. The zsh legs run
// the script on a clean interactive zsh's stdin: no rc files, so
// INTERACTIVE_COMMENTS stays off — the strictest documented paste
// environment, where a comment line in the block breaks its parse.
// curl, kubectl, and date are shims: the curl shim serves an
// installer that copies the stub kind-ocp to the install path,
// and the date shim pins the clock, so the
// second-paste leg's prefix-freshness demand can only be met by
// entropy from outside the clock and the shell. What is under
// test is the block's own shell mechanics — scope isolation, step
// order, fail-closed prerequisites, cleanup — while install.sh
// keeps its own contract tests in install_test.go. The stub
// models clusters as marker files named <prefix>-N: create writes
// one, delete removes every <prefix>-* file, so a paste whose
// prefix is not fresh to that paste deletes a pre-existing marker
// and fails the leg. The stub and the shims check each step's
// contract themselves — no inherited KIND_OCP_* scope at the stub,
// no inherited install base at the installer, the
// paste's recipe config, the config's own cluster named in the
// kubeconfig lookup, the recipe's own assertion in the kubectl
// argv — and record one trace of step names; the child shell's
// TMPDIR is the working directory, so a leaked throwaway config
// fails the sentinel assertion in every leg. The legs assert the
// trace, the exit statuses, the surviving clusters, and the outer
// shell.

// recipeFile is the document carrying the Quick start recipe.
const recipeFile = "../../examples/readme.md"

// readmeFencedBlocks returns the contents of every fenced block in
// the given document tagged with the given language, in document order.
func readmeFencedBlocks(t *testing.T, file, lang string) []string {
	t.Helper()
	body, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("reading %s: %v", file, err)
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

// recipeBlock extracts the Quick start block from examples/readme.md:
// the only bash-fenced block, and the only one that pipes install.sh.
func recipeBlock(t *testing.T) string {
	t.Helper()
	for _, b := range readmeFencedBlocks(t, recipeFile, "bash") {
		if strings.Contains(b, "install.sh") {
			return b
		}
	}
	t.Fatal(recipeFile + " carries no bash block piping install.sh")
	return ""
}

const (
	// recipePreExistingConfig is the working directory's
	// kind-ocp.yaml before the paste; the block must leave it
	// byte-identical.
	recipePreExistingConfig = "count: 9\nprefix: precious\n# a config the paste must not touch\n"
	// recipePreExistingKubeconfig is the KUBECONFIG the shell
	// carries into the paste and must still hold after it.
	recipePreExistingKubeconfig = "/pre-existing/kubeconfig"
	// recipeHostileInstallBase is the KIND_OCP_INSTALL_BASE the
	// shell carries into the paste: an origin the install pipe
	// must not be steered to (the paste unsets it in its
	// subshell), and must still carry after it.
	recipeHostileInstallBase = "http://127.0.0.1:9/releases"
)

// recipeLeftovers are clusters earlier runs left on the daemon: one
// at the default prefix (where an inherited KIND_OCP_PREFIX=kind-ocp
// would steer commands) and one under the recipe's own name shape
// (what a paste with a broken prefix generator would collide with).
// The paste must spare both.
var recipeLeftovers = []string{"kind-ocp-1", "kind-ocp-recipe-1"}

// recipeCurlShim serves the fake installer for the documented
// install.sh URL (any other URL fails with curl's own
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
// the one installer behavior the paste depends on, plus the
// provenance contract the paste owes the install pipe — an
// inherited KIND_OCP_INSTALL_BASE steers the real installer's
// fetch origin, so the shim fails the paste if the unset did not
// reach it. Checksums, platform mapping, and latest-release
// resolution stay in install_test.go.
const recipeFakeInstaller = `[ -z "${KIND_OCP_INSTALL_BASE+x}" ] || { echo "fake installer: saw inherited KIND_OCP_INSTALL_BASE" >&2; exit 1; }
mkdir -p "$HOME/.local/bin"
cp "$RECIPE_STUB_KIND_OCP" "$HOME/.local/bin/kind-ocp"
chmod 0755 "$HOME/.local/bin/kind-ocp"
`

// recipeStubKindOcp is the kind-ocp the fake installer installs. It
// holds each step's contract itself — a step that sees an inherited
// KIND_OCP_* scope, a --config that is not the paste's recipe
// config, or a kubeconfig lookup that does not name the config's
// own cluster fails the paste — and records every step's name and
// prefix to one trace. Clusters are marker files: create writes
// <prefix>-1, delete removes every <prefix>-* file.
const recipeStubKindOcp = `#!/bin/sh
dir=$RECIPE_STUB_DIR
cfg=
last=
prev=
for a in "$@"; do
  [ "$prev" = "--config" ] && cfg=$a
  last=$a
  prev=$a
done
[ -z "${KIND_OCP_CONFIG+x}" ] || { echo "kind-ocp shim: saw inherited KIND_OCP_CONFIG" >&2; exit 1; }
[ -z "${KIND_OCP_PREFIX+x}" ] || { echo "kind-ocp shim: saw inherited KIND_OCP_PREFIX" >&2; exit 1; }
[ -z "${KIND_OCP_COUNT+x}" ] || { echo "kind-ocp shim: saw inherited KIND_OCP_COUNT" >&2; exit 1; }
[ -z "${KIND_OCP_PROFILE+x}" ] || { echo "kind-ocp shim: saw inherited KIND_OCP_PROFILE" >&2; exit 1; }
[ -n "$cfg" ] || { echo "kind-ocp shim: $1 without --config" >&2; exit 1; }
prefix=$(sed -n 's/^prefix: //p' "$cfg")
[ -n "$prefix" ] || { echo "kind-ocp shim: the config carries no prefix" >&2; exit 1; }
want="count: 1
prefix: $prefix
profile: api-surface
profiles:
  api-surface:
    layers: [config-openshift, openshift-api-crds]"
[ "$(cat "$cfg")" = "$want" ] || {
  echo "kind-ocp shim: $1 resolved a config that is not the paste's recipe:" >&2
  cat "$cfg" >&2
  exit 1
}
printf 'kind-ocp %s prefix=%s\n' "$1" "$prefix" >> "$dir/trace"
case $1 in
create)
  if [ -f "$dir/fail-create" ]; then
    echo "simulated create failure" >&2
    exit 1
  fi
  mkdir -p "$dir/clusters"
  printf x > "$dir/clusters/$prefix-1"
  ;;
kubeconfig)
  [ "$last" = "$prefix-1" ] || {
    echo "kind-ocp shim: kubeconfig named '$last', not the config's own '$prefix-1'" >&2
    exit 1
  }
  if [ -f "$dir/fail-kubeconfig" ]; then
    echo "simulated kubeconfig failure" >&2
    exit 17
  fi
  echo stub-kubeconfig-path
  ;;
delete)
  rm -f "$dir"/clusters/"$prefix"-*
  ;;
esac
exit 0
`

// recipeStaleKindOcp sits at the install path before the paste; a
// paste that runs past a failed fetch executes it and leaves a
// trace line no leg expects.
const recipeStaleKindOcp = `#!/bin/sh
printf 'stale kind-ocp ran\n' >> "$RECIPE_STUB_DIR/trace"
`

// recipeDateShim pins the box's clock: any date-based entropy in
// the prefix reads the same second for every paste, so the
// second-paste leg's freshness demand can only be met by entropy
// from outside the clock and the shell. Nothing in the shipped
// block calls date.
const recipeDateShim = `#!/bin/sh
printf '1700000000\n'
`

// recipeKubectlShim traces its step, fails the paste unless the
// assertion is the recipe's own — --kubeconfig with the kubeconfig
// the stub returned, never the shell's inherited KUBECONFIG — and
// answers from the leg's answer file, consuming it, so a second
// paste in the same shell answers None.
const recipeKubectlShim = `#!/bin/sh
printf 'kubectl\n' >> "$RECIPE_STUB_DIR/trace"
want='--kubeconfig stub-kubeconfig-path get infrastructure cluster -o jsonpath={.status.platformStatus.type}'
[ "$*" = "$want" ] || {
  echo "kubectl shim: the assertion is not the recipe's own: $*" >&2
  exit 1
}
if [ -f "$RECIPE_STUB_DIR/answer" ]; then
  cat "$RECIPE_STUB_DIR/answer"
  rm -f "$RECIPE_STUB_DIR/answer"
else
  printf 'None\n'
fi
`

// recipeHappyTrace is one successful paste's recorded steps, in
// order, as the shims' step names.
var recipeHappyTrace = []string{
	"kind-ocp create prefix=",
	"kind-ocp kubeconfig prefix=",
	"kubectl",
	"kind-ocp verify prefix=",
	"kind-ocp delete prefix=",
}

// recipeStoppedTrace is a paste stopped by a wrong assertion
// answer: it created its cluster and read its kubeconfig, but never
// reached verify or delete.
var recipeStoppedTrace = []string{
	"kind-ocp create prefix=",
	"kind-ocp kubeconfig prefix=",
	"kubectl",
}

// recipeOuterProbe runs after the pastes in the same outer shell,
// proving it survived with its own state — no leaked variables, no
// leaked errexit (the bare false would end the shell if it had),
// KUBECONFIG and the inherited KIND_OCP_* exports intact, the
// install-base override included.
func recipeOuterProbe() string {
	return fmt.Sprintf(`
test "${ko+set}" != set || exit 91
test "${prefix+set}" != set || exit 92
test "${cfg+set}" != set || exit 95
test "${kubeconfig+set}" != set || exit 96
test "${platform+set}" != set || exit 97
test "$KUBECONFIG" = %s || exit 93
test "${KIND_OCP_PREFIX-}" = kind-ocp || exit 94
test "${KIND_OCP_INSTALL_BASE-}" = %s || exit 98
false
echo OUTER-SURVIVED
`, recipePreExistingKubeconfig, recipeHostileInstallBase)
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
	recipeMust(t, os.WriteFile(filepath.Join(b.shimDir, "date"), []byte(recipeDateShim), 0o755))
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

// paste runs the Quick start block the given number of times in one
// outer shell — the way a user re-pastes into the same session — in
// the box's hostile environment, with the outer-shell probe
// appended after the pastes. bash runs the script through -c; zsh
// runs it on a clean interactive shell's stdin, where a comment
// line does not parse. It returns the combined streams plus each
// paste's exit status, captured between the pastes. Any failure of
// the outer shell itself fails the test here.
func (b recipeBox) paste(t *testing.T, shell, block string, pastes int) (stdout, stderr string, exits []int) {
	t.Helper()
	var script strings.Builder
	for i := 0; i < pastes; i++ {
		script.WriteString(block)
		script.WriteString("\necho \"PASTE-EXIT=$?\"\n")
	}
	script.WriteString(recipeOuterProbe())
	var out, errOut strings.Builder
	cmd := exec.Command(shell, "-c", script.String())
	if shell == "zsh" {
		cmd = exec.Command(shell, "-f", "-i")
		cmd.Stdin = strings.NewReader(script.String())
	}
	cmd.Dir = b.workdir
	cmd.Env = append(cmd.Environ(),
		"HOME="+b.home,
		"RECIPE_STUB_DIR="+b.stubDir,
		"RECIPE_FAKE_INSTALLER="+filepath.Join(b.stubDir, "fake-installer"),
		"RECIPE_STUB_KIND_OCP="+filepath.Join(b.stubDir, "kind-ocp-stub"),
		"RECIPE_INSTALL_URL="+readmeScriptURL,
		"PATH="+b.shimDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		// The inherited scope the paste must run without: the
		// four CLI variables and the install-base override the
		// installer shim fails on.
		"KIND_OCP_CONFIG="+filepath.Join(b.workdir, "kind-ocp.yaml"),
		"KIND_OCP_PREFIX=kind-ocp",
		"KIND_OCP_COUNT=8",
		"KIND_OCP_PROFILE=full",
		"KIND_OCP_INSTALL_BASE="+recipeHostileInstallBase,
		"KUBECONFIG="+recipePreExistingKubeconfig,
		// The paste's throwaway config lands in the working
		// directory, so the sentinel assertion catches a paste
		// that leaks it.
		"TMPDIR="+b.workdir,
	)
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	if err := cmd.Run(); err != nil {
		t.Fatalf("the outer %s did not survive %d pastes with its own state: %v\nstdout:\n%s\nstderr:\n%s", shell, pastes, err, out.String(), errOut.String())
	}
	stdout, stderr = out.String(), errOut.String()
	for _, line := range strings.Split(stdout, "\n") {
		if v, ok := strings.CutPrefix(line, "PASTE-EXIT="); ok {
			exit, err := strconv.Atoi(v)
			if err != nil {
				t.Fatalf("the probe reported a non-numeric paste exit status %q: %v", v, err)
			}
			exits = append(exits, exit)
		}
	}
	if len(exits) != pastes {
		t.Fatalf("the probe reported %d paste exit statuses, want %d; stdout:\n%s\nstderr:\n%s", len(exits), pastes, stdout, stderr)
	}
	return stdout, stderr, exits
}

// lines returns one recorded file as lines; a file that was never
// written — nothing ran to write it — reads as empty.
func (b recipeBox) lines(t *testing.T, name string) []string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(b.stubDir, name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	recipeMust(t, err)
	trimmed := strings.TrimRight(string(body), "\n")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

// tracePrefix returns the config prefix a recorded kind-ocp step
// resolved; every kind-ocp trace line ends with it.
func tracePrefix(step string) string {
	for _, f := range strings.Fields(step) {
		if v, ok := strings.CutPrefix(f, "prefix="); ok {
			return v
		}
	}
	return ""
}

// assertClusters requires the stub's cluster set to be exactly the
// named markers: the leftovers survive, and everything the pastes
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
		t.Fatalf("the clusters the pastes left behind are %v, want exactly %v", got, sorted)
	}
}

// assertSentinelIntact requires the working directory to hold only
// the pre-existing kind-ocp.yaml, byte-identical to what it held
// before the paste. The child shell's TMPDIR is this directory, so
// the check also catches a leaked throwaway config in every leg —
// even one where no kind-ocp command ran.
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

// recipeLeg is one scenario: the block pasted leg.pastes times into
// one outer shell. wantTrace holds the exact step sequence across
// all pastes (each entry a prefix of the recorded line); wantStdout
// and wantStderr are substrings of the combined streams; keepFirst
// expects the first paste's cluster to survive every paste (its
// create ran, no delete ever named its prefix); wantHint expects
// the failure hint naming the installed binary as the literal
// quoted expression "$HOME/.local/bin/kind-ocp" — never the
// expanded path spliced into shell source — plus the first
// paste's prefix.
type recipeLeg struct {
	name       string
	pastes     int
	files      map[string]string
	wantExits  []int
	wantTrace  []string
	wantStdout []string
	wantStderr []string
	keepFirst  bool
	wantHint   bool
}

var recipeLegs = []recipeLeg{
	{
		name:       "happy",
		pastes:     1,
		wantExits:  []int{0},
		wantTrace:  recipeHappyTrace,
		wantStdout: []string{"platformStatus.type: None\n"},
	},
	{
		// zsh hands sibling subshells the same $RANDOM and the
		// box's date shim pins the clock, so clock- or
		// shell-state suffixes are not fresh per paste: both
		// pastes would read the same value. The first paste
		// stops at the assertion (its one kubectl call consumes
		// the answer file), keeping its cluster; the second
		// paste must then get its own prefix and its
		// prefix-wide delete must spare the first paste's
		// cluster.
		name:       "a second paste in the same shell spares the first's kept cluster",
		pastes:     2,
		files:      map[string]string{"answer": "AWS\n"},
		wantExits:  []int{1, 0},
		wantTrace:  append(slices.Clone(recipeStoppedTrace), recipeHappyTrace...),
		wantStdout: []string{"platformStatus.type: AWS\n", "platformStatus.type: None\n"},
		wantStderr: []string{`want platformStatus.type None, got "AWS"; cluster kept`},
		keepFirst:  true,
		wantHint:   true,
	},
	{
		// pipefail makes the failed fetch fail the paste with
		// curl's own status; nothing later runs — in particular
		// not the stale kind-ocp already at the install path,
		// whose trace line no leg expects.
		name:       "refused install fetch",
		pastes:     1,
		files:      map[string]string{"refuse-fetch": ""},
		wantExits:  []int{22},
		wantStderr: []string{"curl shim: refusing"},
	},
	{
		name:       "failed create stops before delete",
		pastes:     1,
		files:      map[string]string{"fail-create": ""},
		wantExits:  []int{1},
		wantTrace:  []string{"kind-ocp create prefix="},
		wantStderr: []string{"simulated create failure"},
	},
	{
		// The kubeconfig path is assigned, not exported, so the
		// lookup's own failure status must stop the paste before
		// the assertion runs against an empty path.
		name:      "failed kubeconfig stops before the assertion",
		pastes:    1,
		files:     map[string]string{"fail-kubeconfig": ""},
		wantExits: []int{17},
		wantTrace: []string{
			"kind-ocp create prefix=",
			"kind-ocp kubeconfig prefix=",
		},
		wantStderr: []string{"simulated kubeconfig failure"},
		keepFirst:  true,
	},
}

// TestReadmeQuickstartRecipePaste runs the extracted Quick start
// block through every leg under every documented shell. Each leg
// checks every paste's exit status, the exact sequence of steps
// across the pastes, that every prefix was fresh to its paste,
// that the working directory still holds only the byte-identical
// kind-ocp.yaml (it is the child's TMPDIR, so a leaked throwaway
// config fails too), and that the leftover clusters survived; the
// leg's declarative expectations hold the rest.
func TestReadmeQuickstartRecipePaste(t *testing.T) {
	block := recipeBlock(t)
	if !strings.Contains(block, readmeScriptURL) {
		t.Fatalf("the Quick start block does not fetch %s; update the test constant to the documented URL", readmeScriptURL)
	}
	// A stock interactive zsh leaves INTERACTIVE_COMMENTS off, so a
	// comment line breaks the block's parse; the notes belong in
	// the prose around it.
	for _, line := range strings.Split(block, "\n") {
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), "#") {
			t.Fatalf("the Quick start block carries the comment line %q; a stock interactive zsh cannot parse it", line)
		}
	}
	for _, shell := range recipeShells(t) {
		for _, leg := range recipeLegs {
			t.Run(shell+" paste: "+leg.name, func(t *testing.T) {
				b := newRecipeBox(t)
				for name, body := range leg.files {
					recipeMust(t, os.WriteFile(filepath.Join(b.stubDir, name), []byte(body), 0o644))
				}
				stdout, stderr, exits := b.paste(t, shell, block, leg.pastes)
				if !slices.Equal(exits, leg.wantExits) {
					t.Fatalf("the pastes exited %v, want %v\nstdout:\n%s\nstderr:\n%s", exits, leg.wantExits, stdout, stderr)
				}
				trace := b.lines(t, "trace")
				if len(trace) != len(leg.wantTrace) {
					t.Fatalf("the pastes recorded %d steps, want %d:\n%s", len(trace), len(leg.wantTrace), strings.Join(trace, "\n"))
				}
				for i, want := range leg.wantTrace {
					if !strings.HasPrefix(trace[i], want) {
						t.Fatalf("step %d is %q, want it to start with %q", i, trace[i], want)
					}
				}
				var prefixes []string
				for _, step := range trace {
					if strings.HasPrefix(step, "kind-ocp create ") {
						prefix := tracePrefix(step)
						if prefix == "" {
							t.Fatalf("the create step recorded no prefix: %q", step)
						}
						prefixes = append(prefixes, prefix)
					}
				}
				sorted := slices.Clone(prefixes)
				slices.Sort(sorted)
				for i := 1; i < len(sorted); i++ {
					if sorted[i] == sorted[i-1] {
						t.Fatalf("two pastes shared the prefix %q: the prefix is not fresh per paste", sorted[i])
					}
				}
				wantClusters := slices.Clone(recipeLeftovers)
				if leg.keepFirst {
					wantClusters = append(wantClusters, prefixes[0]+"-1")
				}
				b.assertClusters(t, wantClusters...)
				b.assertSentinelIntact(t)
				for _, want := range leg.wantStdout {
					if !strings.Contains(stdout, want) {
						t.Fatalf("the pastes' stdout does not carry %q; stdout:\n%s", want, stdout)
					}
				}
				for _, want := range leg.wantStderr {
					if !strings.Contains(stderr, want) {
						t.Fatalf("the pastes' stderr does not carry %q; stderr:\n%s", want, stderr)
					}
				}
				if leg.wantHint {
					want := `clean up: "$HOME/.local/bin/kind-ocp" delete --config '' --prefix '` + prefixes[0] + "'"
					if !strings.Contains(stderr, want) {
						t.Fatalf("the failure hint is not the literal quoted cleanup expression with this paste's prefix; want %q; stderr:\n%s", want, stderr)
					}
					if strings.Contains(stderr, filepath.Join(b.home, ".local", "bin", "kind-ocp")) {
						t.Fatalf("the failure hint embeds the expanded install path instead of the quoted expression; stderr:\n%s", stderr)
					}
				}
			})
		}
	}
}

// recipeShells returns the shells the recipe documents that this
// machine carries. The legs run under each; a missing shell skips
// (zsh is not preinstalled on every CI image).
func recipeShells(t *testing.T) []string {
	t.Helper()
	var shells []string
	for _, name := range []string{"bash", "zsh"} {
		if _, err := exec.LookPath(name); err == nil {
			shells = append(shells, name)
		} else {
			t.Logf("%s is not installed; the Quick start legs skip it (examples/readme.md documents bash or zsh)", name)
		}
	}
	return shells
}
