package main

import (
	"fmt"
	"io"
	"strings"
	"time"
)

// render writes the full report for the evaluated entries, in
// inventory order — every entry appears, whatever its state; nothing
// is silently absent. The format is pinned by TestReportRendering.
func render(w io.Writer, generated time.Time, results []entryResult) error {
	var b strings.Builder
	fmt.Fprintf(&b, "kind-ocp pins staleness report — %s\n\n", generated.Format(time.RFC3339))
	b.WriteString("Weekly, advisory, check-only. Drift means an upstream moved, not that\n")
	b.WriteString("anything broke — every digest-pinned input keeps working as pinned.\n")
	b.WriteString("Bumps are human-merged; this tool edits nothing.\n\n")

	counts := make(map[state]int)
	for _, r := range results {
		counts[r.state]++
	}
	fmt.Fprintf(&b, "%d entries: %d current, %d drifted, %d unknown, %d excluded\n\n",
		len(results), counts[stateCurrent], counts[stateDrifted], counts[stateUnknown], counts[stateExcluded])

	for i, r := range results {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "%s\n", r.name)
		for j, pin := range r.pins {
			if j == 0 {
				fmt.Fprintf(&b, "  pinned:    %s\n", pin)
			} else {
				fmt.Fprintf(&b, "             %s\n", pin)
			}
		}
		fmt.Fprintf(&b, "  enforcing: %s\n", r.enforcing)
		fmt.Fprintf(&b, "  bump:      %s\n", r.bump)
		switch r.state {
		case stateCurrent:
			b.WriteString("  status:    current\n")
		case stateDrifted:
			b.WriteString("  status:    drifted\n")
		case stateUnknown:
			fmt.Fprintf(&b, "  status:    unknown — %s\n", r.reason)
		case stateExcluded:
			fmt.Fprintf(&b, "  status:    excluded — %s\n", r.reason)
		}
		for _, d := range r.details {
			fmt.Fprintf(&b, "    - %s: %s\n", d.kind, d.text)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}
