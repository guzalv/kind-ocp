package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fixturePins reads the testdata fixtures — deliberately different
// values from the checked-in files, so any test that sees them
// proves the reading is real, not a hardcoded pin.
func fixturePins(t *testing.T) consumerActionPins {
	t.Helper()
	pins, err := readConsumerActionPins(
		"testdata/VERSION",
		"testdata/create.action.yml",
		"testdata/delete.action.yml",
		"testdata/self-test.yaml",
	)
	if err != nil {
		t.Fatalf("readConsumerActionPins(fixtures): %v", err)
	}
	return pins
}

// TestReadConsumerActionPins pins the fixture read: the kind-ocp
// release from the fixture VERSION file, both go_version input
// defaults per composite action in file order, and every remote
// action reference with the files that pin it. The local uses: paths
// of the self-test fixture must not appear (AC-1.2: the values come
// from the files, and they differ from the checked-in ones).
func TestReadConsumerActionPins(t *testing.T) {
	pins := fixturePins(t)

	if pins.kindOCPVersion != "v9.9.9-fixture" {
		t.Errorf("kindOCPVersion = %q, want the fixture VERSION file's v9.9.9-fixture", pins.kindOCPVersion)
	}

	wantGo := []inputDefault{
		{value: "1.99.0", file: "testdata/create.action.yml"},
		{value: "1.99.0", file: "testdata/delete.action.yml"},
	}
	if got := pins.goVersion; len(got) != len(wantGo) {
		t.Fatalf("goVersion = %v, want %v", got, wantGo)
	} else if got[0] != wantGo[0] || got[1] != wantGo[1] {
		t.Errorf("goVersion = %v, want %v", got, wantGo)
	}

	// The same reference in two files is one entry carrying both;
	// the self-test's local uses are absent.
	wantUses := []actionUse{
		{ref: "actions/setup-go@ffffffffffffffffffffffffffffffffffffffff", files: []string{"testdata/create.action.yml", "testdata/delete.action.yml"}},
		{ref: "actions/checkout@eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", files: []string{"testdata/self-test.yaml"}},
	}
	if len(pins.actionUses) != len(wantUses) {
		t.Fatalf("actionUses = %+v, want %+v", pins.actionUses, wantUses)
	}
	for i, want := range wantUses {
		got := pins.actionUses[i]
		if got.ref != want.ref || strings.Join(got.files, ",") != strings.Join(want.files, ",") {
			t.Errorf("actionUses[%d] = %+v, want %+v", i, got, want)
		}
	}
}

// TestReadVersionFile pins the VERSION-file read: the value is the
// file's single token, one trailing newline allowed (all of them
// trimmed the way the action's command substitution trims), and a
// missing, unreadable, blank, multiline, CR-carrying, non-token, or
// traversal-shaped file is a structural failure naming the file and
// the run-from-root remedy.
func TestReadVersionFile(t *testing.T) {
	if got, err := readVersionFile("testdata/VERSION"); err != nil {
		t.Errorf("readVersionFile(fixture): %v", err)
	} else if got != "v9.9.9-fixture" {
		t.Errorf("readVersionFile(fixture) = %q, want v9.9.9-fixture", got)
	}

	dir := t.TempDir()
	cases := []struct {
		name    string
		content string
		mode    os.FileMode
	}{
		{name: "blank", content: "", mode: 0o600},
		{name: "newline-only", content: "\n", mode: 0o600},
		{name: "multiline", content: "v9.9.9\nv9.8.7\n", mode: 0o600},
		{name: "multiline without trailing newline", content: "v9.9.9\nv9.8.7", mode: 0o600},
		{name: "carriage return", content: "v9.9.9\r\n", mode: 0o600},
		{name: "embedded carriage return", content: "v9.9.9\rtag\n", mode: 0o600},
		{name: "whitespace inside", content: "v9 9.9\n", mode: 0o600},
		{name: "workflow-command byte", content: "v9.9.9::set-output::x\n", mode: 0o600},
		{name: "empty path segment", content: "v9.9.9//evil\n", mode: 0o600},
		{name: "dot segment", content: "v9.9.9/./evil\n", mode: 0o600},
		{name: "dotdot segment", content: "v9.9.9/../evil\n", mode: 0o600},
		{name: "unreadable", content: "v9.9.9\n", mode: 0o000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.mode == 0o000 && os.Geteuid() == 0 {
				t.Skip("running as root: the mode bit cannot make the file unreadable")
			}
			path := filepath.Join(dir, tc.name)
			if err := os.WriteFile(path, []byte(tc.content), tc.mode); err != nil {
				t.Fatalf("writing the fixture: %v", err)
			}
			if _, err := readVersionFile(path); err == nil {
				t.Fatalf("readVersionFile succeeded against %s, want a structural failure", tc.name)
			} else if !strings.Contains(err.Error(), "run from the repository root") {
				t.Errorf("the refusal does not name the run-from-root remedy: %v", err)
			}
		})
	}
	if _, err := readVersionFile(filepath.Join(dir, "no-such-VERSION")); err == nil {
		t.Error("readVersionFile succeeded against a missing file, want a structural failure")
	} else if !strings.Contains(err.Error(), "run from the repository root") {
		t.Errorf("the missing-file refusal does not name the run-from-root remedy: %v", err)
	}

	// One trailing newline is the file's, not a second line — and
	// so are several, matching the action's command substitution.
	for name, content := range map[string]string{
		"no trailing newline": "v9.9.9",
		"one trailing newline": "v9.9.9\n",
		"blank lines after":   "v9.9.9\n\n",
	} {
		path := filepath.Join(dir, "ok-"+strings.ReplaceAll(name, " ", "-"))
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("writing %s: %v", name, err)
		}
		if got, err := readVersionFile(path); err != nil {
			t.Errorf("readVersionFile(%s): %v", name, err)
		} else if got != "v9.9.9" {
			t.Errorf("readVersionFile(%s) = %q, want v9.9.9", name, got)
		}
	}
}

// TestReadConsumerActionPinsRefusesAMissingInput: an action without
// the kind_ocp_version input is a structural failure — the explicit
// override is the action's contract, so its enforcing location is
// gone.
func TestReadConsumerActionPinsRefusesAMissingInput(t *testing.T) {
	dir := t.TempDir()
	broken := filepath.Join(dir, "broken.action.yml")
	if err := os.WriteFile(broken, []byte("name: broken\ninputs:\n  go_version:\n    default: '1.99.0'\n"), 0o600); err != nil {
		t.Fatalf("writing the fixture: %v", err)
	}
	if _, err := readConsumerActionPins("testdata/VERSION", broken, "testdata/delete.action.yml", "testdata/self-test.yaml"); err == nil {
		t.Fatal("readConsumerActionPins succeeded without a kind_ocp_version input, want a structural failure")
	}
}

// TestReadConsumerActionPinsRefusesADefault: a kind_ocp_version
// default sneaking back into the action YAML is a structural
// failure — the repository-root VERSION file is the single source,
// and a YAML default would shadow it for unset inputs.
func TestReadConsumerActionPinsRefusesADefault(t *testing.T) {
	dir := t.TempDir()
	broken := filepath.Join(dir, "broken.action.yml")
	if err := os.WriteFile(broken, []byte("name: broken\ninputs:\n  kind_ocp_version:\n    default: 'v9.9.9'\n  go_version:\n    default: '1.99.0'\n"), 0o600); err != nil {
		t.Fatalf("writing the fixture: %v", err)
	}
	_, err := readConsumerActionPins("testdata/VERSION", broken, "testdata/delete.action.yml", "testdata/self-test.yaml")
	if err == nil {
		t.Fatal("readConsumerActionPins succeeded with a kind_ocp_version default, want a structural failure")
	}
	if !strings.Contains(err.Error(), "single source") {
		t.Errorf("the refusal does not name the single-source rule: %v", err)
	}
}

// TestReadConsumerActionPinsRefusesAMalformedVERSION: a VERSION file
// that is not one release-tag token is a structural failure — the
// pin source cannot be read.
func TestReadConsumerActionPinsRefusesAMalformedVERSION(t *testing.T) {
	dir := t.TempDir()
	broken := filepath.Join(dir, "VERSION")
	if err := os.WriteFile(broken, []byte("v9.9.9\nnot-one-token\n"), 0o600); err != nil {
		t.Fatalf("writing the fixture: %v", err)
	}
	if _, err := readConsumerActionPins(broken, "testdata/create.action.yml", "testdata/delete.action.yml", "testdata/self-test.yaml"); err == nil {
		t.Fatal("readConsumerActionPins succeeded against a multiline VERSION file, want a structural failure")
	}
}

// TestReadConsumerActionPinsRefusesMalformedYAML: a consumer-action
// file that does not parse is a structural failure — the pin source
// cannot be read.
func TestReadConsumerActionPinsRefusesMalformedYAML(t *testing.T) {
	dir := t.TempDir()
	broken := filepath.Join(dir, "broken.action.yml")
	if err := os.WriteFile(broken, []byte("name: broken\nruns: [unclosed\n"), 0o600); err != nil {
		t.Fatalf("writing the fixture: %v", err)
	}
	if _, err := readConsumerActionPins("testdata/VERSION", broken, "testdata/delete.action.yml", "testdata/self-test.yaml"); err == nil {
		t.Fatal("readConsumerActionPins succeeded against malformed YAML, want a structural failure")
	}
}

// TestReadConsumerActionPinsRefusesAnUnreadableFile pins the
// missing-file side of the structural failure.
func TestReadConsumerActionPinsRefusesAnUnreadableFile(t *testing.T) {
	if _, err := readConsumerActionPins("testdata/VERSION", "testdata/no-such.action.yml", "testdata/delete.action.yml", "testdata/self-test.yaml"); err == nil {
		t.Fatal("readConsumerActionPins succeeded against a missing file, want a structural failure")
	}
}

// TestReadConsumerActionPinsReadsTheRealActions checks the reader
// against the repository's real consumer actions — the staged
// replacements while they wait for the authorized placement, the
// operative files after it (the placement flips these paths):
// the kind_ocp_version input must be present with no default (the
// VERSION file is the single source; a default would shadow it for
// unset inputs), and the go_version defaults must hold their
// values. The values themselves are the files' to hold, not
// duplicates here.
func TestReadConsumerActionPinsReadsTheRealActions(t *testing.T) {
	pins, err := readConsumerActionPins(
		"../../VERSION",
		"../../tools/ci/action-staging/create/action.yml",
		"../../tools/ci/action-staging/delete/action.yml",
		"../../.github/workflows/action-self-test.yaml",
	)
	if err != nil {
		t.Fatalf("readConsumerActionPins(real actions): %v", err)
	}
	if pins.kindOCPVersion == "" {
		t.Fatal("kindOCPVersion is empty; the real VERSION file did not read")
	}
	for _, d := range pins.goVersion {
		if d.value == "" {
			t.Errorf("%s carries an empty go_version default", d.file)
		}
	}
	if len(pins.actionUses) == 0 {
		t.Error("the real actions carry no remote action references; the reader lost the SHA pins")
	}
	for _, u := range pins.actionUses {
		if !strings.Contains(u.ref, "@") {
			t.Errorf("the action reference %q carries no ref", u.ref)
		}
	}
}
