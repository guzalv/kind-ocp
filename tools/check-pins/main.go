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
// source policy appear as excluded with the recorded reason. After
// the inventory's own entries, the release-tag coverage
// (releasetags.go) appends one entry for the latest released tag: the
// pin set a consumer pins through kind_ocp_version.
//
// Every checkable source reports exactly one of current, drifted, or
// unknown. An outage is unknown with the reason, never drift, and
// never fails the run. The source checks speak upstream only through
// the bounded HTTP client (see httpclient.go).
//
// Exit status: 0 whenever the tool produced a complete report whose
// pinned image digests all resolve — drift persists until a human
// merges a bump anyway, so drift stays advisory. Non-zero on
// structural failure, and on a pinned image digest that no longer
// resolves at its registry: missing or not anonymously pullable (kind
// nodes pull anonymously). That failure is the point of the existence
// gate: a pin whose bytes are gone fails every create at rollout, and
// the daily job must say so loudly, not report it as drift. The tool
// performs no writes outside its own output; the recorded future
// policy for issue writes is a design record in docs/PLAN.md, not
// code.
package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// runBudget bounds the whole run: each request is individually bounded
// and the count is fixed by the inventory, but a pathologically slow
// source could still stretch the sum; the cutoff is reported as
// unknown results so the report still completes.
const runBudget = 15 * time.Minute

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), runBudget)
	defer cancel()
	if err := run(ctx, os.Stdout, os.Args[1:], repoFiles{
		gomod:    "go.mod",
		create:   ".github/actions/create/action.yml",
		delete:   ".github/actions/delete/action.yml",
		selfTest: ".github/workflows/action-self-test.yaml",
		version:  "VERSION",
	}, http.DefaultTransport); err != nil {
		fmt.Fprintf(os.Stderr, "check-pins: %v\n", err)
		os.Exit(1)
	}
}

// The files the inventory reads its pins from, in addition to the
// imported constants. Paths resolve from the working directory — run
// from the repository root, or via make check-pins.
type repoFiles struct {
	gomod, create, delete, selfTest, version string
}

// Produces one complete report on w. Fails on any argument before
// anything is read or rendered, and takes the HTTP transport the
// source checks run over (tests replay canned responses through a
// fake). See the package doc for the exit semantics.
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
	actions, err := readConsumerActionPins(files.version, files.create, files.delete, files.selfTest)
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
	// One entry for the latest discovered tag, appended after the
	// checked-out tree's entries. The phase never fails the run by
	// itself, and its dead digests flow into the fail-loud pass below
	// like any other entry's.
	entries = append(entries, checkReleaseTagPins(ctx, transport)...)
	if err := render(w, time.Now().UTC(), entries); err != nil {
		return err
	}
	// The report is complete; fail loudly over any pinned image digest
	// that no longer resolves. The details carry upstream-derived text
	// (a released tag's source-file path) and land on stderr, outside
	// render's escaping, so each is sanitized the same way; the
	// newlines the join and the template add below are the
	// formatter's own and stay literal.
	var unresolvable []string
	for _, e := range entries {
		switch e.outcome.state {
		case stateMissing, stateUnpullable:
			for _, d := range e.outcome.details {
				switch d.kind {
				case driftMissingDigest, driftUnpullableDigest:
					unresolvable = append(unresolvable, sanitizeForReport(d.text))
				}
			}
		}
	}
	if len(unresolvable) > 0 {
		return fmt.Errorf("%d pinned image digest(s) no longer resolve at their registry — every workload that must pull one fails (the full report is above):\n%s",
			len(unresolvable), strings.Join(unresolvable, "\n"))
	}
	return nil
}
