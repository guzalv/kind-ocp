package main

import (
	"fmt"
	"io"
	"strings"
	"time"
)

// render writes the full report for the entries, in inventory order —
// every entry appears, whatever its state; nothing is silently
// absent. The format is pinned by TestReportRendering. Every
// interpolated field passes through sanitizeForReport: reason and
// drift-detail text carry upstream-derived strings, and the report is
// pasted into CI job logs, so no control character — a line break
// that would forge report lines, a terminal escape, a runner
// workflow-command sequence — can survive in them.
func render(w io.Writer, generated time.Time, entries []entry) error {
	var b strings.Builder
	fmt.Fprintf(&b, "kind-ocp pins staleness report — %s\n\n", generated.Format(time.RFC3339))
	b.WriteString("Daily, advisory-about-drift, check-only. Drift means a pin no longer matches its\n")
	b.WriteString("source — an upstream moved, or the repo's own pins came untied — not\n")
	b.WriteString("that anything was updated. Bumps are human-merged; this tool edits nothing.\n")
	b.WriteString("A same-tag digest change is also an integrity signal: the enforcing\n")
	b.WriteString("code refuses bytes that no longer match a reviewed digest.\n")
	b.WriteString("One exception is not advisory: a pinned image digest that no longer\n")
	b.WriteString("resolves (missing, or not anonymously pullable) fails the run — every\n")
	b.WriteString("workload that must pull one fails.\n\n")

	counts := make(map[state]int)
	for _, e := range entries {
		counts[e.outcome.state]++
	}
	fmt.Fprintf(&b, "%d entries: %d current, %d drifted, %d missing, %d not-anonymously-pullable, %d unknown, %d excluded\n\n",
		len(entries), counts[stateCurrent], counts[stateDrifted], counts[stateMissing], counts[stateUnpullable], counts[stateUnknown], counts[stateExcluded])

	for i, e := range entries {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "%s\n", sanitizeForReport(e.name))
		for j, pin := range e.pins {
			if j == 0 {
				fmt.Fprintf(&b, "  pinned:    %s\n", sanitizeForReport(pin))
			} else {
				fmt.Fprintf(&b, "             %s\n", sanitizeForReport(pin))
			}
		}
		fmt.Fprintf(&b, "  enforcing: %s\n", sanitizeForReport(e.enforcing))
		fmt.Fprintf(&b, "  bump:      %s\n", sanitizeForReport(e.bump))
		switch e.outcome.state {
		case stateCurrent:
			if e.outcome.reason != "" {
				fmt.Fprintf(&b, "  status:    current — %s\n", sanitizeForReport(e.outcome.reason))
			} else {
				b.WriteString("  status:    current\n")
			}
		case stateDrifted:
			b.WriteString("  status:    drifted\n")
		case stateMissing:
			fmt.Fprintf(&b, "  status:    missing — %s\n", sanitizeForReport(e.outcome.reason))
		case stateUnpullable:
			fmt.Fprintf(&b, "  status:    not anonymously pullable — %s\n", sanitizeForReport(e.outcome.reason))
		case stateUnknown:
			fmt.Fprintf(&b, "  status:    unknown — %s\n", sanitizeForReport(e.outcome.reason))
		case stateExcluded:
			fmt.Fprintf(&b, "  status:    excluded — %s\n", sanitizeForReport(e.outcome.reason))
		}
		for _, d := range e.outcome.details {
			fmt.Fprintf(&b, "    - %s: %s\n", d.kind, sanitizeForReport(d.text))
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// sanitizeForReport renders s safe for a CI job log: every control
// character is escaped as its \u00XX form, and every # is doubled.
// Without this, upstream-derived text containing CR, LF, ESC, or
// another control character could forge report lines, and a literal
// ::name:: or ##[name] could surface as a runner workflow command —
// the modern parser fires on a line-leading :: after whitespace
// trimming (a forged line needs a forged newline, which the control
// escaping prevents), and the legacy parser matches ##[ anywhere on a
// line (which the # doubling prevents).
func sanitizeForReport(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, "\\u%04x", r)
		case r == '#':
			b.WriteString("\\#")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
