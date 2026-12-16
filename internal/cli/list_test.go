package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stackrox/kind-ocp/internal/state"
)

// newListFixture builds, under one prefix and state root, every cluster
// class list distinguishes:
//
//   - t-1: created by kind-ocp — running, complete, kubeconfig cached
//   - t-2: pending record with its kubeconfig cached (a create that died
//     mid-layer got that far)
//   - t-3: unmanaged live cluster (no record, no state)
//   - t-4: missing cluster (record without a container, no kubeconfig)
//   - t-5: running and complete, but the kubeconfig copy is absent
//   - t-6: unmanaged live cluster whose kubeconfig the kubeconfig
//     command exported — that export creates no record
func newListFixture(t *testing.T) (*cliFakeProvisioner, string) {
	t.Helper()
	stateRoot := filepath.Join(t.TempDir(), "state")
	prov := &cliFakeProvisioner{clusters: map[string]bool{}, api: newFakeAPIServer(t, true)}
	if _, _, err := runCommand(t, prov, "create", "--prefix", "t", "--count", "1",
		"--profile", "minimal", "--state-root", stateRoot); err != nil {
		t.Fatalf("fixture create failed: %v", err)
	}
	// Live clusters kind-ocp holds no record for.
	prov.clusters["t-3"] = true
	prov.clusters["t-5"] = true
	prov.clusters["t-6"] = true

	store := state.Open(filepath.Join(stateRoot, "t"))
	for _, rec := range []state.Record{
		{Name: "t-2", Context: "kind-t-2", Profile: "minimal",
			Layers: []string{"scc-admission", "olm"}, KindNodeImage: "kindest/node:test",
			Status: state.StatusPending},
		{Name: "t-4", Context: "kind-t-4", Profile: "full",
			Layers: []string{"olm"}, KindNodeImage: "kindest/node:test",
			Status: state.StatusComplete},
		{Name: "t-5", Context: "kind-t-5", Profile: "minimal",
			KindNodeImage: "kindest/node:test", Status: state.StatusComplete},
	} {
		if err := store.WriteRecord(rec); err != nil {
			t.Fatalf("writing record %s: %v", rec.Name, err)
		}
	}
	// t-2's create got far enough to cache its kubeconfig, and t-6's was
	// left by the kubeconfig command's export; t-4's and t-5's copies
	// stay absent.
	kc, err := store.KubeconfigPath("t-2")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kc, []byte("kubeconfig"), 0o600); err != nil {
		t.Fatal(err)
	}
	kc6, err := store.KubeconfigPath("t-6")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kc6, []byte("kubeconfig"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The counter pins what the command under test touches, so the
	// fixture's own create does not count: create's fresh-path guard
	// legitimately lists the daemon before probing the cache.
	prov.lists = 0
	return prov, stateRoot
}

// TestListJSONGolden pins the JSON output's field set — a consumer
// contract from the first release that ships it — across every cluster
// class: key order, the RECORD column's values, layers in apply order
// ([] never null), and the kubeconfig path (null when no state copy).
func TestListJSONGolden(t *testing.T) {
	prov, stateRoot := newListFixture(t)
	out, errOut, err := runCommand(t, prov, "list", "--prefix", "t",
		"--state-root", stateRoot, "-o", "json")
	if err != nil {
		t.Fatalf("list -o json failed: %v (stderr: %s)", err, errOut)
	}
	resolved, err := filepath.EvalSymlinks(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	kubeconfig := func(name string) string {
		return filepath.Join(resolved, "t", "clusters", name, "kubeconfig")
	}
	// jsonStr marshals the way the output encoder does (HTML escaping
	// included), so a TMPDIR carrying & or < cannot break the golden.
	jsonStr := func(s string) string {
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	want := fmt.Sprintf(`[
  {
    "name": "t-1",
    "context": "kind-t-1",
    "state": "running",
    "record": "complete",
    "profile": "minimal",
    "layers": [],
    "kubeconfig": %s
  },
  {
    "name": "t-2",
    "context": "kind-t-2",
    "state": "missing",
    "record": "pending",
    "profile": "minimal",
    "layers": [
      "scc-admission",
      "olm"
    ],
    "kubeconfig": %s
  },
  {
    "name": "t-3",
    "context": "kind-t-3",
    "state": "running",
    "record": "unmanaged",
    "profile": "",
    "layers": [],
    "kubeconfig": null
  },
  {
    "name": "t-4",
    "context": "kind-t-4",
    "state": "missing",
    "record": "complete",
    "profile": "full",
    "layers": [
      "olm"
    ],
    "kubeconfig": null
  },
  {
    "name": "t-5",
    "context": "kind-t-5",
    "state": "running",
    "record": "complete",
    "profile": "minimal",
    "layers": [],
    "kubeconfig": null
  },
  {
    "name": "t-6",
    "context": "kind-t-6",
    "state": "running",
    "record": "unmanaged",
    "profile": "",
    "layers": [],
    "kubeconfig": %s
  }
]
`, jsonStr(kubeconfig("t-1")), jsonStr(kubeconfig("t-2")), jsonStr(kubeconfig("t-6")))
	if out != want {
		t.Errorf("list -o json output =\n%s\nwant\n%s", out, want)
	}
}

// TestListTableIsTheDefaultOutput pins the table as byte-identical
// across the default and both explicit spellings, against the bytes the
// GitHub actions parse (the trailing spaces are tabwriter padding the
// pinned output carries).
func TestListTableIsTheDefaultOutput(t *testing.T) {
	prov, stateRoot := newListFixture(t)
	want := strings.Join([]string{
		"NAME   CONTEXT    STATE     RECORD      PROFILE   LAYERS",
		"t-1    kind-t-1   running   complete    minimal   ",
		"t-2    kind-t-2   missing   pending     minimal   scc-admission,olm",
		"t-3    kind-t-3   running   unmanaged             ",
		"t-4    kind-t-4   missing   complete    full      olm",
		"t-5    kind-t-5   running   complete    minimal   ",
		"t-6    kind-t-6   running   unmanaged             ",
	}, "\n") + "\n"

	for _, args := range [][]string{
		{"list", "--prefix", "t", "--state-root", stateRoot},
		{"list", "--prefix", "t", "--state-root", stateRoot, "-o", "table"},
		{"list", "--prefix", "t", "--state-root", stateRoot, "--output", "table"},
		{"list", "--prefix", "t", "--state-root", stateRoot, "--output=table"},
	} {
		out, _, err := runCommand(t, prov, args...)
		if err != nil {
			t.Fatalf("%v failed: %v", args, err)
		}
		if out != want {
			t.Errorf("%v output =\n%q\nwant\n%q", args, out, want)
		}
	}
}

func TestListJSONEmptyInventory(t *testing.T) {
	prov := &cliFakeProvisioner{clusters: map[string]bool{}}
	out, _, err := runCommand(t, prov, "list", "--prefix", "t",
		"--state-root", filepath.Join(t.TempDir(), "state"), "-o", "json")
	if err != nil {
		t.Fatalf("list -o json on an empty prefix failed: %v", err)
	}
	if out != "[]\n" {
		t.Errorf("empty inventory JSON = %q, want \"[]\\n\"", out)
	}
}

// An invalid -o value is rejected at flag-parse time: the command fails
// with nothing on stdout and no work done (no client, no provisioner
// contact).
func TestListRejectsInvalidOutputFormat(t *testing.T) {
	for _, bad := range []string{"yaml", "table2", ""} {
		prov, stateRoot := newListFixture(t)
		out, errOut, err := runCommand(t, prov, "list", "--prefix", "t",
			"--state-root", stateRoot, "-o", bad)
		if err == nil {
			t.Errorf("list -o %q must fail", bad)
		}
		if out != "" {
			t.Errorf("list -o %q wrote %q to stdout, want nothing", bad, out)
		}
		if !strings.Contains(errOut, `must be "table" or "json"`) {
			t.Errorf("list -o %q stderr = %q, want the accepted values named", bad, errOut)
		}
		if prov.lists != 0 {
			t.Errorf("list -o %q contacted the provisioner %d times, want none (parsing failed first)", bad, prov.lists)
		}
	}
	// The long spelling carries the same rejection.
	prov, stateRoot := newListFixture(t)
	if out, _, err := runCommand(t, prov, "list", "--prefix", "t",
		"--state-root", stateRoot, "--output", "bogus"); err == nil || out != "" {
		t.Errorf("list --output bogus = (%q, %v), want a failure with empty stdout", out, err)
	}
}

// A kubeconfig that exists but does not verify as private must fail the
// JSON output closed — nothing on stdout — while the table, which never
// reads the kubeconfig, still renders. The broken copy is the last
// sorted row's: every record before it validates first, so the empty
// stdout proves the command wrote nothing even after records passed,
// not that it failed before building any.
func TestListJSONFailsClosedOnUnverifiedKubeconfig(t *testing.T) {
	prov, stateRoot := newListFixture(t)
	resolved, err := filepath.EvalSymlinks(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	kc := filepath.Join(resolved, "t", "clusters", "t-6", "kubeconfig")
	if err := os.Chmod(kc, 0o644); err != nil {
		t.Fatal(err)
	}

	out, _, err := runCommand(t, prov, "list", "--prefix", "t", "--state-root", stateRoot)
	if err != nil {
		t.Fatalf("the table must not read the kubeconfig: %v", err)
	}
	for _, row := range []string{"t-1", "t-6"} {
		if !strings.Contains(out, row) {
			t.Errorf("table = %q, want the %s row", out, row)
		}
	}

	out, errOut, err := runCommand(t, prov, "list", "--prefix", "t",
		"--state-root", stateRoot, "-o", "json")
	if err == nil {
		t.Fatal("list -o json must fail on a kubeconfig that does not verify")
	}
	if out != "" {
		t.Errorf("stdout = %q, want no partial output", out)
	}
	if !strings.Contains(errOut, "group and other access must be off") {
		t.Errorf("stderr = %q, want the state boundary's remedy", errOut)
	}
}

// A valid private cache can sit at a path whose bytes JSON cannot carry
// unchanged: the configured state root is valid UTF-8 end to end, but a
// trusted alias resolves it into a directory whose name is not valid
// UTF-8 — legal in Linux paths. The JSON output must refuse rather
// than let the encoder replace the bytes and name a path kind-ocp
// never verified, while the table and the kubeconfig command, which
// print or read the raw path, are unchanged.
func TestListJSONRefusesKubeconfigPathJSONCannotCarry(t *testing.T) {
	base := t.TempDir()
	// 0xff is not valid UTF-8. Filesystems that refuse such names
	// (macOS's does, with EILSEQ) cannot host this fixture, and no
	// walk-verified path can carry the bytes there; the refusal runs
	// where such names are legal.
	bad := filepath.Join(base, "d\xff")
	if err := os.Mkdir(bad, 0o700); err != nil {
		t.Skipf("this filesystem refuses names that are not valid UTF-8 (%v), so no verified path can carry them here", err)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(bad, alias); err != nil {
		t.Fatal(err)
	}
	stateRoot := filepath.Join(alias, "state")

	prov := &cliFakeProvisioner{clusters: map[string]bool{}, api: newFakeAPIServer(t, true)}
	if _, _, err := runCommand(t, prov, "create", "--prefix", "t", "--count", "1",
		"--profile", "minimal", "--state-root", stateRoot); err != nil {
		t.Fatalf("fixture create failed: %v", err)
	}

	// The kubeconfig command still hands out the copy, bytes and all:
	// its stdout is not JSON, so the raw path needs no encoding.
	kcOut, _, err := runCommand(t, prov, "kubeconfig", "t-1",
		"--prefix", "t", "--state-root", stateRoot)
	if err != nil {
		t.Fatalf("kubeconfig t-1 failed: %v", err)
	}
	want := filepath.Join(bad, "state", "t", "clusters", "t-1", "kubeconfig")
	if got := strings.TrimSuffix(kcOut, "\n"); got != want {
		t.Errorf("kubeconfig t-1 = %q, want the resolved path %q", got, want)
	}

	// The table never reads the kubeconfig.
	out, _, err := runCommand(t, prov, "list", "--prefix", "t", "--state-root", stateRoot)
	if err != nil {
		t.Fatalf("the table must not read the kubeconfig: %v", err)
	}
	if !strings.Contains(out, "t-1") {
		t.Errorf("table = %q, want the t-1 row", out)
	}

	out, errOut, err := runCommand(t, prov, "list", "--prefix", "t",
		"--state-root", stateRoot, "-o", "json")
	if err == nil {
		t.Fatalf("list -o json must fail on a kubeconfig path JSON cannot carry unchanged; it succeeded and printed %q", out)
	}
	if out != "" {
		t.Errorf("stdout = %q, want no partial output", out)
	}
	if !strings.Contains(errOut, "not valid UTF-8") {
		t.Errorf("stderr = %q, want the refusal to name the problem", errOut)
	}
}

// The help text documents the settled kubeconfig semantics.
func TestListOutputFlagHelpDocumentsKubeconfigSemantics(t *testing.T) {
	prov := &cliFakeProvisioner{clusters: map[string]bool{}}
	out, _, err := runCommand(t, prov, "list", "--help")
	if err != nil {
		t.Fatalf("list --help failed: %v", err)
	}
	// Flatten whitespace: pflag indents the usage's continuation lines.
	flat := strings.Join(strings.Fields(out), " ")
	for _, want := range []string{
		`output format: "table" or "json"`,
		`which is the path of the kubeconfig copy in kind-ocp's state directory`,
		`the same path "kind-ocp kubeconfig NAME" prints when that copy exists`,
		"It is null when no copy exists",
		"An unmanaged cluster can hold a copy",
		"For example: one the kubeconfig command exported (that export creates no record)",
		"one left behind when a managed cluster's record was lost",
		"That command re-exports from the live cluster when the copy is missing",
		"The value does not promise an existing file, and list never re-exports it",
		"A copy that exists but does not verify as private and caller-owned fails the whole command",
		"a copy whose verified path is not valid UTF-8: JSON cannot carry such a path without changing it",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("list --help output lacks %q:\n%s", want, out)
		}
	}
	// The flag renders with a format metavariable, not pflag's raw
	// "func" type name.
	if !strings.Contains(out, "--output format") {
		t.Errorf("list --help must render the flag as \"--output format\":\n%s", out)
	}
}

// The JSON kubeconfig value is the identical string the kubeconfig
// command prints for a cluster whose state copy exists.
func TestListJSONKubeconfigMatchesKubeconfigCommand(t *testing.T) {
	prov, stateRoot := newListFixture(t)
	base := []string{"--prefix", "t", "--state-root", stateRoot}
	out, _, err := runCommand(t, prov, append([]string{"list", "-o", "json"}, base...)...)
	if err != nil {
		t.Fatalf("list -o json failed: %v", err)
	}
	var records []struct {
		Name       string  `json:"name"`
		Kubeconfig *string `json:"kubeconfig"`
	}
	if err := json.Unmarshal([]byte(out), &records); err != nil {
		t.Fatalf("parsing %q: %v", out, err)
	}
	for _, rec := range records {
		if rec.Kubeconfig == nil {
			continue
		}
		kcOut, _, err := runCommand(t, prov, append([]string{"kubeconfig", rec.Name}, base...)...)
		if err != nil {
			t.Fatalf("kubeconfig %s failed: %v", rec.Name, err)
		}
		if printed := strings.TrimSuffix(kcOut, "\n"); *rec.Kubeconfig != printed {
			t.Errorf("cluster %s: JSON kubeconfig %q != kubeconfig command %q", rec.Name, *rec.Kubeconfig, printed)
		}
	}
}

// list never exports a kubeconfig, in either output format: the JSON
// field reads the state copy only.
func TestListNeverExportsKubeconfig(t *testing.T) {
	prov, stateRoot := newListFixture(t)
	for _, extra := range [][]string{{}, {"-o", "table"}, {"-o", "json"}} {
		args := append([]string{"list", "--prefix", "t", "--state-root", stateRoot}, extra...)
		if _, _, err := runCommand(t, prov, args...); err != nil {
			t.Fatalf("%v failed: %v", args, err)
		}
	}
	if prov.exports != 0 {
		t.Errorf("list invoked ExportKubeconfig %d times; the kubeconfig field is read from state only", prov.exports)
	}
}

// failWriter is a stdout that cannot be written.
type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errString("stdout cannot be written") }

// An output that cannot be written is a failed command, not a silent
// success: the JSON encoder's write error must fail the run the way the
// table's flush already does.
func TestListOutputFailsWhenStdoutCannotBeWritten(t *testing.T) {
	prov, stateRoot := newListFixture(t)
	for _, format := range []string{"json", "table"} {
		root := newRootCmd(fakeClientBuilder(prov))
		root.SetOut(failWriter{})
		root.SetErr(&bytes.Buffer{})
		root.SetArgs([]string{"list", "--prefix", "t", "--state-root", stateRoot, "-o", format})
		if err := root.Execute(); err == nil {
			t.Errorf("list -o %s must fail when stdout cannot be written", format)
		}
	}
}
