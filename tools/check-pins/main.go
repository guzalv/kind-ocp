// Command check-pins compares every pinned external input against its
// upstream source and reports drift: a weekly, advisory, check-only
// staleness report. It runs from the CI job in
// `.github/workflows/pins-stale.yaml` (and from `make check-pins`);
// it is deliberately not part of PR CI, which stays network-free.
//
// The inventory is the README "Defaults and pins" table plus the
// examples' and the CO proof's tooling pins. Every pin is read from
// the code that enforces it — never duplicated here, so the report
// cannot drift from the pins it reports on. Entries with no reviewed
// source policy appear as excluded with the recorded reason; nothing
// is silently absent.
//
// Every checkable source reports exactly one of current, drifted, or
// unknown. An outage is unknown with the reason, never drift, and
// never fails the run. The source checks speak upstream only through
// the bounded HTTP client (see httpclient.go).
//
// Exit status: 0 whenever the tool produced a complete report,
// whatever the classifications — drift persists until a human merges a
// bump anyway. Non-zero only on structural failure: an unexpected
// argument, an unreadable inventory, a report that cannot be produced,
// or a broken tool constant. The tool performs no writes outside its
// own output; the recorded future policy for issue writes is a design
// record in docs/PLAN.md, not code.
package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

// runBudget bounds the whole run: each request is individually bounded
// and the count is fixed by the inventory, but a pathologically slow
// source could stretch the sum; the cutoff is reported as unknown
// results so the report still completes.
const runBudget = 15 * time.Minute

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), runBudget)
	defer cancel()
	if err := run(ctx, os.Stdout, os.Args[1:], repoFiles{
		gomod:    "go.mod",
		create:   ".github/actions/create/action.yml",
		delete:   ".github/actions/delete/action.yml",
		selfTest: ".github/workflows/action-self-test.yaml",
	}, http.DefaultTransport); err != nil {
		fmt.Fprintf(os.Stderr, "check-pins: %v\n", err)
		os.Exit(1)
	}
}

// repoFiles names the files the inventory reads its pins from, in
// addition to the imported constants. Paths resolve from the working
// directory — run from the repository root, or via make check-pins.
type repoFiles struct {
	gomod, create, delete, selfTest string
}

// run produces one complete report on w. It fails on any argument
// (check-pins defines none) before anything is read or rendered, and
// takes the HTTP transport the source checks run over (tests replay
// canned responses through a fake). Otherwise it fails only on
// structural problems — see the package doc for the exit semantics.
func run(ctx context.Context, w io.Writer, args []string, files repoFiles, transport http.RoundTripper) error {
	if len(args) > 0 {
		return fmt.Errorf("unexpected argument %q: check-pins takes no arguments or flags", args[0])
	}
	gomod, err := os.ReadFile(files.gomod)
	if err != nil {
		return fmt.Errorf("reading %s (run from the repository root, or via make check-pins): %w", files.gomod, err)
	}
	kindLibrary, err := kindLibraryVersion(string(gomod))
	if err != nil {
		return err
	}
	actions, err := readConsumerActionPins(files.create, files.delete, files.selfTest)
	if err != nil {
		return err
	}
	entries := inventory(kindLibrary, actions)
	for i := range entries {
		sc := entries[i].check
		if sc == nil {
			continue
		}
		res, err := sc.check(ctx, newBoundedClient(transport, sc.hosts...))
		if err != nil {
			return err
		}
		entries[i].outcome = res
	}
	return render(w, time.Now().UTC(), entries)
}
