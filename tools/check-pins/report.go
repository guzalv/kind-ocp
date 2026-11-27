package main

import (
	"fmt"
	"io"
	"strings"
	"time"
)

// render writes the full report for the entries, in inventory order —
// every entry appears, whatever its state; nothing is silently
// absent. The format is pinned by TestReportRendering.
func render(w io.Writer, generated time.Time, entries []entry) error {
	var b strings.Builder
	fmt.Fprintf(&b, "kind-ocp pins staleness report — %s\n\n", generated.Format(time.RFC3339))
	b.WriteString("Weekly, advisory, check-only. Drift means an upstream moved, not that\n")
	b.WriteString("anything broke — every digest-pinned input keeps working as pinned.\n")
	b.WriteString("Bumps are human-merged; this tool edits nothing.\n\n")

	counts := make(map[state]int)
	for _, e := range entries {
		counts[e.outcome.state]++
	}
	fmt.Fprintf(&b, "%d entries: %d current, %d drifted, %d unknown, %d excluded\n\n",
		len(entries), counts[stateCurrent], counts[stateDrifted], counts[stateUnknown], counts[stateExcluded])

	for i, e := range entries {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "%s\n", e.name)
		for j, pin := range e.pins {
			if j == 0 {
				fmt.Fprintf(&b, "  pinned:    %s\n", pin)
			} else {
				fmt.Fprintf(&b, "             %s\n", pin)
			}
		}
		fmt.Fprintf(&b, "  enforcing: %s\n", e.enforcing)
		fmt.Fprintf(&b, "  bump:      %s\n", e.bump)
		switch e.outcome.state {
		case stateCurrent:
			b.WriteString("  status:    current\n")
		case stateDrifted:
			b.WriteString("  status:    drifted\n")
		case stateUnknown:
			fmt.Fprintf(&b, "  status:    unknown — %s\n", e.outcome.reason)
		case stateExcluded:
			fmt.Fprintf(&b, "  status:    excluded — %s\n", e.outcome.reason)
		}
		for _, d := range e.outcome.details {
			fmt.Fprintf(&b, "    - %s: %s\n", d.kind, d.text)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}
