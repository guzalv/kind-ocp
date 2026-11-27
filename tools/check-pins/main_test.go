package main

import (
	"strings"
	"testing"
)

// TestRunProducesACompleteReport is the run-level contract: the real
// inventory, evaluated and rendered end to end against the real
// go.mod, produces the report header and exits nil — whatever the
// classifications (AC-5.3's exit-0 side).
func TestRunProducesACompleteReport(t *testing.T) {
	var b strings.Builder
	if err := run(&b, "../../go.mod"); err != nil {
		t.Fatalf("run: %v", err)
	}
	got := b.String()
	if !strings.HasPrefix(got, "kind-ocp pins staleness report — ") {
		t.Errorf("the report does not start with its header, got %q", firstLine(got))
	}
	if !strings.Contains(got, "this tool edits nothing") {
		t.Error("the report is missing the standing advisory note")
	}
}

// TestRunFailsOnAnUnreadableInventory pins the structural-failure
// side of the exit semantics: an unreadable go.mod fails the run
// (AC-5.3's non-zero side).
func TestRunFailsOnAnUnreadableInventory(t *testing.T) {
	var b strings.Builder
	if err := run(&b, "testdata/no-such-go.mod"); err == nil {
		t.Fatal("run succeeded against a missing go.mod, want a structural failure")
	}
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}
