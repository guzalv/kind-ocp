package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fixturePins reads the testdata fixtures — deliberately different
// values from the checked-in action files, so any test that sees them
// proves the reading is real, not a hardcoded pin.
func fixturePins(t *testing.T) consumerActionPins {
	t.Helper()
	pins, err := readConsumerActionPins(
		"testdata/create.action.yml",
		"testdata/delete.action.yml",
		"testdata/self-test.yaml",
	)
	if err != nil {
		t.Fatalf("readConsumerActionPins(fixtures): %v", err)
	}
	return pins
}

// TestReadConsumerActionPins pins the fixture read: both input
// defaults per composite action, in file order, and every remote
// action reference with the files that pin it. The local uses: paths
// of the self-test fixture must not appear (AC-1.2: the values come
// from the files, and they differ from the checked-in ones).
func TestReadConsumerActionPins(t *testing.T) {
	pins := fixturePins(t)

	wantRelease := []inputDefault{
		{value: "v9.9.9-fixture", file: "testdata/create.action.yml"},
		{value: "v9.9.9-fixture", file: "testdata/delete.action.yml"},
	}
	if got := pins.kindOCPRelease; len(got) != len(wantRelease) {
		t.Fatalf("kindOCPRelease = %v, want %v", got, wantRelease)
	} else if got[0] != wantRelease[0] || got[1] != wantRelease[1] {
		t.Errorf("kindOCPRelease = %v, want %v", got, wantRelease)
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

// TestReadConsumerActionPinsRefusesAMissingPin: an action without the
// pinned input default is a structural failure — the enforcing
// location of a reported pin is gone.
func TestReadConsumerActionPinsRefusesAMissingPin(t *testing.T) {
	dir := t.TempDir()
	broken := filepath.Join(dir, "broken.action.yml")
	if err := os.WriteFile(broken, []byte("name: broken\ninputs:\n  go_version:\n    default: '1.99.0'\n"), 0o600); err != nil {
		t.Fatalf("writing the fixture: %v", err)
	}
	if _, err := readConsumerActionPins(broken, "testdata/delete.action.yml", "testdata/self-test.yaml"); err == nil {
		t.Fatal("readConsumerActionPins succeeded without a kind_ocp_version default, want a structural failure")
	}
}

// TestReadConsumerActionPinsRefusesMalformedYAML: a consumer-action
// file that does not parse is a structural failure — the pin source
// cannot be read (the verify round's probe; pinned here).
func TestReadConsumerActionPinsRefusesMalformedYAML(t *testing.T) {
	dir := t.TempDir()
	broken := filepath.Join(dir, "broken.action.yml")
	if err := os.WriteFile(broken, []byte("name: broken\nruns: [unclosed\n"), 0o600); err != nil {
		t.Fatalf("writing the fixture: %v", err)
	}
	if _, err := readConsumerActionPins(broken, "testdata/delete.action.yml", "testdata/self-test.yaml"); err == nil {
		t.Fatal("readConsumerActionPins succeeded against malformed YAML, want a structural failure")
	}
}

// TestReadConsumerActionPinsRefusesAnUnreadableFile pins the
// missing-file side of the structural failure.
func TestReadConsumerActionPinsRefusesAnUnreadableFile(t *testing.T) {
	if _, err := readConsumerActionPins("testdata/no-such.action.yml", "testdata/delete.action.yml", "testdata/self-test.yaml"); err == nil {
		t.Fatal("readConsumerActionPins succeeded against a missing file, want a structural failure")
	}
}

// TestReadConsumerActionPinsReadsTheRealActions checks the reader
// against the repository's real consumer actions: the pins must be
// present, and the two kind_ocp_version defaults must agree — the
// delete action documents the alignment, and a divergence would make
// the two actions install different releases. The values themselves
// are the files' to hold, not duplicates here.
func TestReadConsumerActionPinsReadsTheRealActions(t *testing.T) {
	pins, err := readConsumerActionPins(
		"../../.github/actions/create/action.yml",
		"../../.github/actions/delete/action.yml",
		"../../.github/workflows/action-self-test.yaml",
	)
	if err != nil {
		t.Fatalf("readConsumerActionPins(real actions): %v", err)
	}
	if len(pins.kindOCPRelease) != 2 || pins.kindOCPRelease[0].value == "" || pins.kindOCPRelease[1].value == "" {
		t.Fatalf("kindOCPRelease = %+v, want one default per action", pins.kindOCPRelease)
	}
	if pins.kindOCPRelease[0].value != pins.kindOCPRelease[1].value {
		t.Errorf("the kind_ocp_version defaults diverge: %s pins %s, %s pins %s — keep them aligned",
			pins.kindOCPRelease[0].file, pins.kindOCPRelease[0].value,
			pins.kindOCPRelease[1].file, pins.kindOCPRelease[1].value)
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
