package main

import (
	"strings"
	"testing"
)

// realRepoFiles points run at the repository's real pin sources,
// resolved from the package directory.
func realRepoFiles() repoFiles {
	return repoFiles{
		gomod:    "../../go.mod",
		create:   "../../.github/actions/create/action.yml",
		delete:   "../../.github/actions/delete/action.yml",
		selfTest: "../../.github/workflows/action-self-test.yaml",
	}
}

// TestRunProducesACompleteReport is the run-level contract: the real
// inventory, rendered end to end against the real go.mod and the real
// consumer-action YAML, produces the report header and exits nil —
// whatever the classifications (AC-5.3's exit-0 side).
func TestRunProducesACompleteReport(t *testing.T) {
	var b strings.Builder
	if err := run(&b, nil, realRepoFiles()); err != nil {
		t.Fatalf("run: %v", err)
	}
	got := b.String()
	if !strings.HasPrefix(got, "kind-ocp pins staleness report — ") {
		t.Errorf("the report does not start with its header, got %q", firstLine(got))
	}
	if !strings.Contains(got, "this tool edits nothing") {
		t.Error("the report is missing the standing advisory note")
	}
	// The consumer-action pins are read from the real files: their
	// lines carry values, not "see the enforcing location" (AC-1.2).
	for _, want := range []string{
		"kind_ocp_version default ",
		"go_version default ",
		"actions/setup-go@",
		"actions/checkout@",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the report is missing the consumer-action pin line prefix %q", want)
		}
	}
}

// TestRunFailsOnAnUnreadableInventory pins the structural-failure
// side of the exit semantics: an unreadable, unparseable, or
// ambiguous go.mod, or an unreadable consumer-action file, fails the
// run (AC-5.3's non-zero side).
func TestRunFailsOnAnUnreadableInventory(t *testing.T) {
	cases := []struct {
		name  string
		files repoFiles
	}{
		{
			name:  "missing go.mod",
			files: repoFiles{gomod: "testdata/no-such-go.mod"},
		},
		{
			name: "go.mod with a malformed requirement",
			files: repoFiles{
				gomod:    "testdata/malformed-go.mod",
				create:   "../../.github/actions/create/action.yml",
				delete:   "../../.github/actions/delete/action.yml",
				selfTest: "../../.github/workflows/action-self-test.yaml",
			},
		},
		{
			name: "go.mod with conflicting kind requirements",
			files: repoFiles{
				gomod:    "testdata/conflicting-go.mod",
				create:   "../../.github/actions/create/action.yml",
				delete:   "../../.github/actions/delete/action.yml",
				selfTest: "../../.github/workflows/action-self-test.yaml",
			},
		},
		{
			name: "missing consumer action file",
			files: repoFiles{
				gomod:    "../../go.mod",
				create:   "testdata/no-such.action.yml",
				delete:   "../../.github/actions/delete/action.yml",
				selfTest: "../../.github/workflows/action-self-test.yaml",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var b strings.Builder
			if err := run(&b, nil, tc.files); err == nil {
				t.Fatalf("run succeeded against %s, want a structural failure", tc.name)
			}
		})
	}
}

// TestRunReadsTheFixtureFiles pins that run's report carries the
// fixture files' pin values — different from the checked-in ones —
// proving the values cross from file to report (AC-1.2).
func TestRunReadsTheFixtureFiles(t *testing.T) {
	var b strings.Builder
	files := repoFiles{
		gomod:    "../../go.mod",
		create:   "testdata/create.action.yml",
		delete:   "testdata/delete.action.yml",
		selfTest: "testdata/self-test.yaml",
	}
	if err := run(&b, nil, files); err != nil {
		t.Fatalf("run: %v", err)
	}
	got := b.String()
	for _, want := range []string{
		"kind_ocp_version default v9.9.9-fixture (testdata/create.action.yml)",
		"go_version default 1.99.0 (testdata/delete.action.yml)",
		"actions/setup-go@ffffffffffffffffffffffffffffffffffffffff",
		"actions/checkout@eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee (testdata/self-test.yaml)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the report is missing the fixture pin line %q", want)
		}
	}
}

// TestRunRefusesArguments pins the no-arguments contract (AC-5.3):
// the tool defines no arguments and no flags, so any argument is a
// structural failure — refused before anything is read or rendered,
// with no report on stdout (the review round's probe: --bad-flag
// printed a full report and exited 0).
func TestRunRefusesArguments(t *testing.T) {
	var b strings.Builder
	err := run(&b, []string{"--bad-flag"}, realRepoFiles())
	if err == nil {
		t.Fatal("run accepted --bad-flag, want the refusal")
	}
	for _, want := range []string{"--bad-flag", "no arguments"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not say %q: %v", want, err)
		}
	}
	if b.Len() != 0 {
		t.Errorf("run wrote a report despite refusing the argument: %q", firstLine(b.String()))
	}

	// The refusal fires before the inventory read: a missing go.mod
	// must not shadow it (the run-from-subdir remedy stays reachable
	// for the no-argument case).
	var b2 strings.Builder
	err = run(&b2, []string{"--bad-flag"}, repoFiles{gomod: "testdata/no-such-go.mod"})
	if err == nil || !strings.Contains(err.Error(), "--bad-flag") {
		t.Errorf("the argument refusal must fire before the inventory read, got %v", err)
	}
	if b2.Len() != 0 {
		t.Errorf("run wrote output despite refusing the argument: %q", firstLine(b2.String()))
	}
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}
