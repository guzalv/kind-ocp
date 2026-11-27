// Command check-pins compares every pinned external input against its
// upstream source and reports drift: a weekly, advisory, check-only
// staleness report for the kind-ocp maintainer. It runs from the CI
// job staged in workflow.yaml beside this tool (and from
// `make check-pins`); it is deliberately not part of PR CI, which
// stays network-free.
//
// The inventory is the README "Defaults and pins" table plus the CO
// proof's tooling pins. Every pin is read from the code that enforces
// it — imported package constants, or go.mod for the kind library —
// never duplicated here, so the report cannot drift from the pins it
// reports on. Entries with no reviewed source policy appear as
// excluded with the recorded reason; nothing is silently absent.
//
// Every checkable source reports exactly one of current, drifted, or
// unknown. An outage — an unreachable host, rate-limit exhaustion, a
// 5xx after bounded retries, an unparseable upstream payload — is
// unknown with the reason, never drift, and never fails the run.
// Same-tag digest changes are reported as a drift kind separate from
// newer releases wherever both can occur.
//
// Exit status: 0 whenever the tool produced a complete report,
// whatever the classifications — the report is advisory, and drift
// persists until a human merges a bump anyway. Non-zero only on
// structural failure: an unreadable inventory (go.mod), a report that
// cannot be produced. The tool performs no writes outside its own
// output: no edits, no commits, no pull requests, no issue writes.
// The recorded future policy for issue writes — one fixed serialized
// issue, edited only on material change, never closed on partial
// results, promoted only once the signal proves useful — is a design
// record in docs/PLAN.md, not code.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"
)

func main() {
	if err := run(os.Stdout, "go.mod"); err != nil {
		fmt.Fprintf(os.Stderr, "check-pins: %v\n", err)
		os.Exit(1)
	}
}

// run produces one complete report on w. It fails only on structural
// problems — see the package doc for the exit semantics.
func run(w io.Writer, gomodPath string) error {
	gomod, err := os.ReadFile(gomodPath)
	if err != nil {
		return fmt.Errorf("reading %s (run from the repository root, or via make check-pins): %w", gomodPath, err)
	}
	kindLibrary, err := kindLibraryVersion(string(gomod))
	if err != nil {
		return err
	}
	results := evaluate(context.Background(), inventory(kindLibrary))
	return render(w, time.Now().UTC(), results)
}
