package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestReportRendering pins the report format against fixed input:
// every state, multi-line pins, drift detail bullets with their
// kinds, and the standing advisory note (AC-1.4, AC-2.1, AC-2.3).
// The current and drifted states have no inventory entry yet — no
// checker has landed — but the format they will render in is pinned
// here ahead of the checkers.
func TestReportRendering(t *testing.T) {
	entries := []entry{
		{
			name:      "current entry",
			pins:      []string{"pin one", "pin two"},
			enforcing: "somewhere.go (SomeConst)",
			bump:      "edit it, then make test",
			outcome:   result{state: stateCurrent},
		},
		{
			name:      "current entry with a reason",
			pins:      []string{"pin"},
			enforcing: "somewhere.go (SomeConst)",
			bump:      "edit it, then make test",
			outcome: result{
				state:  stateCurrent,
				reason: "the newest stable payload in stable-4.22 is 4.22.22, and it ships the pinned module's openshift/api commit f94a02c8…",
			},
		},
		{
			name:      "drifted entry",
			pins:      []string{"pin"},
			enforcing: "somewhere.go (SomeConst)",
			bump:      "edit it, then make test",
			outcome: result{
				state: stateDrifted,
				details: []driftDetail{
					{kind: driftSameTagDigest, text: "the pinned tag now resolves to sha256:aa…"},
					{kind: driftNewerRelease, text: "upstream v2.0.0 exists"},
					{kind: driftVersionMismatch, text: "the release names v1.74.0, the pinned image tag is v1.73.0"},
				},
			},
		},
		{
			name:      "content-drifted entry",
			pins:      []string{"pin"},
			enforcing: "somewhere.go (SomeConst)",
			bump:      "edit it, then make test",
			outcome: result{
				state:   stateDrifted,
				details: []driftDetail{{kind: driftContent, text: "3 of the 33 consumed manifests changed"}},
			},
		},
		{
			name:      "missing entry",
			pins:      []string{"pin"},
			enforcing: "somewhere.go (SomeConst)",
			bump:      "edit it, then make test",
			outcome: result{
				state:  stateMissing,
				reason: "20 of 21 pinned image digests resolve; 1 missing, 0 not anonymously pullable, 0 unknown",
				details: []driftDetail{
					{kind: driftMissingDigest, text: "somewhere.go (SomeConst): quay.io/repo/image@sha256:aa… no longer resolves — every workload that must pull it fails"},
				},
			},
		},
		{
			name:      "not-anonymously-pullable entry",
			pins:      []string{"pin"},
			enforcing: "somewhere.go (SomeConst)",
			bump:      "edit it, then make test",
			outcome: result{
				state:  stateUnpullable,
				reason: "20 of 21 pinned image digests resolve; 0 missing, 1 not anonymously pullable, 0 unknown",
				details: []driftDetail{
					{kind: driftUnpullableDigest, text: "somewhere.go (SomeConst): quay.io/repo/image@sha256:aa… is not anonymously pullable — kind nodes pull anonymously: every workload that must pull it fails"},
				},
			},
		},
		{
			name:      "unknown entry",
			pins:      []string{"pin"},
			enforcing: "somewhere.go (SomeConst)",
			bump:      "edit it, then make test",
			outcome:   result{state: stateUnknown, reason: "upstream unreachable after bounded retries"},
		},
		{
			name:      "excluded entry",
			pins:      []string{"pin"},
			enforcing: "somewhere.go (SomeConst)",
			bump:      "edit it, then make test",
			outcome:   result{state: stateExcluded, reason: "no reviewed source policy"},
		},
	}

	var b strings.Builder
	generated := time.Date(2026, 11, 27, 17, 0, 0, 0, time.UTC)
	if err := render(&b, generated, entries); err != nil {
		t.Fatalf("render: %v", err)
	}
	want := `kind-ocp pins staleness report — 2026-11-27T17:00:00Z

Daily, advisory-about-drift, check-only. Drift means a pin no longer matches its
source — an upstream moved, or the repo's own pins came untied — not
that anything was updated. Bumps are human-merged; this tool edits nothing.
A same-tag digest change is also an integrity signal: the enforcing
code refuses bytes that no longer match a reviewed digest.
One exception is not advisory: a pinned image digest that no longer
resolves (missing, or not anonymously pullable) fails the run — every
workload that must pull one fails.

8 entries: 2 current, 2 drifted, 1 missing, 1 not-anonymously-pullable, 1 unknown, 1 excluded

current entry
  pinned:    pin one
             pin two
  enforcing: somewhere.go (SomeConst)
  bump:      edit it, then make test
  status:    current

current entry with a reason
  pinned:    pin
  enforcing: somewhere.go (SomeConst)
  bump:      edit it, then make test
  status:    current — the newest stable payload in stable-4.22 is 4.22.22, and it ships the pinned module's openshift/api commit f94a02c8…

drifted entry
  pinned:    pin
  enforcing: somewhere.go (SomeConst)
  bump:      edit it, then make test
  status:    drifted
    - same-tag digest change: the pinned tag now resolves to sha256:aa…
    - newer release: upstream v2.0.0 exists
    - version mismatch: the release names v1.74.0, the pinned image tag is v1.73.0

content-drifted entry
  pinned:    pin
  enforcing: somewhere.go (SomeConst)
  bump:      edit it, then make test
  status:    drifted
    - content change: 3 of the 33 consumed manifests changed

missing entry
  pinned:    pin
  enforcing: somewhere.go (SomeConst)
  bump:      edit it, then make test
  status:    missing — 20 of 21 pinned image digests resolve; 1 missing, 0 not anonymously pullable, 0 unknown
    - missing digest: somewhere.go (SomeConst): quay.io/repo/image@sha256:aa… no longer resolves — every workload that must pull it fails

not-anonymously-pullable entry
  pinned:    pin
  enforcing: somewhere.go (SomeConst)
  bump:      edit it, then make test
  status:    not anonymously pullable — 20 of 21 pinned image digests resolve; 0 missing, 1 not anonymously pullable, 0 unknown
    - not anonymously pullable: somewhere.go (SomeConst): quay.io/repo/image@sha256:aa… is not anonymously pullable — kind nodes pull anonymously: every workload that must pull it fails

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

// TestReportEscapesControlCharacters pins the renderer's chokepoint:
// upstream-derived reason and detail text carrying control characters
// — a forged line break, a carriage return, a terminal escape — or a
// runner workflow-command introducer renders with every control
// character escaped and every # doubled, so no line of the report is
// forged and no command sequence survives whole (the runner parses
// ::name:: at a line start and ##[name] anywhere on a line).
func TestReportEscapesControlCharacters(t *testing.T) {
	entries := []entry{
		{
			name:      "drifted entry",
			pins:      []string{"pin"},
			enforcing: "somewhere.go (SomeConst)",
			bump:      "edit it, then make test",
			outcome: result{
				state: stateDrifted,
				details: []driftDetail{{
					kind: driftContent,
					text: "upstream says:\r\n::error::forged\n\x1b[31mred\x1b[0m",
				}},
			},
		},
		{
			name:      "unknown entry",
			pins:      []string{"pin"},
			enforcing: "somewhere.go (SomeConst)",
			bump:      "edit it, then make test",
			outcome: result{
				state:  stateUnknown,
				reason: "5xx after retries (body: ##[error]injected\x00)",
			},
		},
	}
	var b strings.Builder
	generated := time.Date(2026, 11, 27, 17, 0, 0, 0, time.UTC)
	if err := render(&b, generated, entries); err != nil {
		t.Fatalf("render: %v", err)
	}
	got := b.String()
	// No control character survives raw, and no workflow-command
	// introducer stays whole: every # is doubled, so ##[ cannot
	// re-form, and every newline is escaped, so :: can never start a
	// line the renderer did not write.
	for _, raw := range []string{"\r", "\n\n\n,", "\x1b", "\x00"} {
		if strings.Contains(got, raw) {
			t.Errorf("the report carries the raw control character %q:\n%s", raw, got)
		}
	}
	if strings.Contains(got, "##[") {
		t.Errorf("the report carries an unescaped legacy command introducer:\n%s", got)
	}
	// The escapes are visible, not silent.
	for _, escaped := range []string{`\u000a`, `\u000d`, `\u001b`, `\u0000`, `\#\#`} {
		if !strings.Contains(got, escaped) {
			t.Errorf("the report does not show the escape %q:\n%s", escaped, got)
		}
	}
	// Every line still starts where the renderer put it: no forged
	// report lines, no command-shaped line starts.
	for _, line := range strings.Split(got, "\n") {
		trimmed := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trimmed, "::") || strings.HasPrefix(trimmed, "##[") {
			t.Errorf("a forged workflow-command line survived: %q", line)
		}
	}
}

// TestReportCoversEveryInventoryEntry runs the real inventory (over
// the fixtures) through render and checks the report names every
// entry, every recorded exclusion reason, and every pending-checker
// note, with a summary computed from the inventory itself (AC-1.1,
// AC-1.3).
func TestReportCoversEveryInventoryEntry(t *testing.T) {
	entries := fixtureInventory(t)

	var b strings.Builder
	generated := time.Date(2026, 11, 27, 17, 0, 0, 0, time.UTC)
	if err := render(&b, generated, entries); err != nil {
		t.Fatalf("render: %v", err)
	}
	got := b.String()

	counts := make(map[state]int)
	for _, e := range entries {
		counts[e.outcome.state]++
		if !strings.Contains(got, e.name) {
			t.Errorf("the report is missing the entry %q", e.name)
		}
		if e.outcome.state == stateExcluded && !strings.Contains(got, e.outcome.reason) {
			t.Errorf("the report is missing the recorded exclusion reason for %q", e.name)
		}
		if e.outcome.state == stateUnknown && !strings.Contains(got, e.outcome.reason) {
			t.Errorf("the report is missing the pending-checker note for %q", e.name)
		}
	}
	wantSummary := fmt.Sprintf("%d entries: %d current, %d drifted, %d missing, %d not-anonymously-pullable, %d unknown, %d excluded",
		len(entries), counts[stateCurrent], counts[stateDrifted], counts[stateMissing], counts[stateUnpullable], counts[stateUnknown], counts[stateExcluded])
	if !strings.Contains(got, wantSummary) {
		t.Errorf("the report summary is missing %q", wantSummary)
	}
}
