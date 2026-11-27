package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestReportRendering pins the report format against fixed input:
// every state, multi-line pins, drift detail bullets with their
// kinds, and the standing advisory note (AC-1.4, AC-2.1, AC-2.3).
func TestReportRendering(t *testing.T) {
	results := []entryResult{
		{
			entry: entry{
				name:      "current entry",
				pins:      []string{"pin one", "pin two"},
				enforcing: "somewhere.go (SomeConst)",
				bump:      "edit it, then make test",
			},
			result: result{state: stateCurrent},
		},
		{
			entry: entry{
				name:      "drifted entry",
				pins:      []string{"pin"},
				enforcing: "somewhere.go (SomeConst)",
				bump:      "edit it, then make test",
			},
			result: result{
				state: stateDrifted,
				details: []driftDetail{
					{kind: driftSameTagDigest, text: "the pinned tag now resolves to sha256:aa…"},
					{kind: driftNewerRelease, text: "upstream v2.0.0 exists"},
				},
			},
		},
		{
			entry: entry{
				name:      "content-drifted entry",
				pins:      []string{"pin"},
				enforcing: "somewhere.go (SomeConst)",
				bump:      "edit it, then make test",
			},
			result: result{
				state:   stateDrifted,
				details: []driftDetail{{kind: driftContent, text: "3 of the 18 consumed manifests changed"}},
			},
		},
		{
			entry: entry{
				name:      "unknown entry",
				pins:      []string{"pin"},
				enforcing: "somewhere.go (SomeConst)",
				bump:      "edit it, then make test",
			},
			result: result{state: stateUnknown, reason: "upstream unreachable after bounded retries"},
		},
		{
			entry: entry{
				name:      "excluded entry",
				pins:      []string{"pin"},
				enforcing: "somewhere.go (SomeConst)",
				bump:      "edit it, then make test",
			},
			result: result{state: stateExcluded, reason: "no reviewed source policy"},
		},
	}

	var b strings.Builder
	generated := time.Date(2026, 11, 27, 17, 0, 0, 0, time.UTC)
	if err := render(&b, generated, results); err != nil {
		t.Fatalf("render: %v", err)
	}
	want := `kind-ocp pins staleness report — 2026-11-27T17:00:00Z

Weekly, advisory, check-only. Drift means an upstream moved, not that
anything broke — every digest-pinned input keeps working as pinned.
Bumps are human-merged; this tool edits nothing.

5 entries: 1 current, 2 drifted, 1 unknown, 1 excluded

current entry
  pinned:    pin one
             pin two
  enforcing: somewhere.go (SomeConst)
  bump:      edit it, then make test
  status:    current

drifted entry
  pinned:    pin
  enforcing: somewhere.go (SomeConst)
  bump:      edit it, then make test
  status:    drifted
    - same-tag digest change: the pinned tag now resolves to sha256:aa…
    - newer release: upstream v2.0.0 exists

content-drifted entry
  pinned:    pin
  enforcing: somewhere.go (SomeConst)
  bump:      edit it, then make test
  status:    drifted
    - content change: 3 of the 18 consumed manifests changed

unknown entry
  pinned:    pin
  enforcing: somewhere.go (SomeConst)
  bump:      edit it, then make test
  status:    unknown — upstream unreachable after bounded retries

excluded entry
  pinned:    pin
  enforcing: somewhere.go (SomeConst)
  bump:      edit it, then make test
  status:    excluded — no reviewed source policy
`
	if got := b.String(); got != want {
		t.Errorf("report mismatch\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}

// TestReportCoversEveryInventoryEntry runs the real inventory through
// evaluate and render and checks the report names every entry, every
// recorded exclusion reason, and every pending-checker note, with a
// summary computed from the inventory itself (AC-1.1, AC-1.3).
func TestReportCoversEveryInventoryEntry(t *testing.T) {
	entries := inventory("v0.33.0")
	results := evaluate(context.Background(), entries)

	var b strings.Builder
	generated := time.Date(2026, 11, 27, 17, 0, 0, 0, time.UTC)
	if err := render(&b, generated, results); err != nil {
		t.Fatalf("render: %v", err)
	}
	got := b.String()

	counts := make(map[state]int)
	for _, r := range results {
		counts[r.state]++
		if !strings.Contains(got, r.name) {
			t.Errorf("the report is missing the entry %q", r.name)
		}
		if r.state == stateExcluded && !strings.Contains(got, r.excluded) {
			t.Errorf("the report is missing the recorded exclusion reason for %q", r.name)
		}
		if r.state == stateUnknown && r.pending != "" && !strings.Contains(got, r.pending) {
			t.Errorf("the report is missing the pending-checker note for %q", r.name)
		}
	}
	wantSummary := fmt.Sprintf("%d entries: %d current, %d drifted, %d unknown, %d excluded",
		len(results), counts[stateCurrent], counts[stateDrifted], counts[stateUnknown], counts[stateExcluded])
	if !strings.Contains(got, wantSummary) {
		t.Errorf("the report summary is missing %q", wantSummary)
	}
}
