// Command check-pins compares every pinned external input against its
// upstream source and reports drift: a weekly, advisory, check-only
// staleness report for the kind-ocp maintainer. It runs from the CI
// job staged in workflow.yaml beside this tool (and from
// `make check-pins`); it is deliberately not part of PR CI, which
// stays network-free.
//
// The inventory is the README "Defaults and pins" table plus the CO
// proof's tooling pins. Every pin is read from the code that enforces
// it — imported package constants, go.mod for the kind library, or
// the consumer actions' YAML for their input defaults and SHA-pinned
// actions — never duplicated here, so the report cannot drift from
// the pins it reports on. Entries with no reviewed source policy
// appear as excluded with the recorded reason; nothing is silently
// absent.
//
// Every checkable source reports exactly one of current, drifted, or
// unknown. An outage — an unreachable host, rate-limit exhaustion, a
// 5xx after bounded retries, an unparseable upstream payload — is
// unknown with the reason, never drift, and never fails the run.
// Same-tag digest changes are reported as a drift kind separate from
// newer releases wherever both can occur. The source checks speak
// upstream only through the bounded HTTP client (see httpclient.go):
// reviewed https destinations, per-request timeouts, bounded retries
// honoring the rate-limit conventions, size-capped bodies.
//
// Exit status: 0 whenever the tool produced a complete report,
// whatever the classifications — the report is advisory, and drift
// persists until a human merges a bump anyway. Non-zero only on
// structural failure: an unexpected argument (the tool defines no
// arguments and no flags), an unreadable inventory (go.mod, the
// consumer actions' YAML, a reshaped committed asset the checker
// cannot read), a report that cannot be produced, or a broken tool
// constant (a source policy refusal, such as a Cincinnati channel
// that is not stable-<minor>). The tool performs no writes outside
// its own output: no edits, no commits, no pull requests, no issue
// writes. The recorded future policy for issue
// writes — one fixed serialized issue, edited only on material
// change, never closed on partial results, promoted only once the
// signal proves useful — is a design record in docs/PLAN.md, not
// code.
package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

// runBudget bounds the whole run: every request is individually
// bounded (per-request timeout, retry cap), and the request count is
// fixed by the inventory, but a pathologically slow source could still
// stretch the sum; the budget cuts that off, and the checkers report
// the cutoff as unknown results — the report still completes.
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
// addition to the imported constants: the module file behind the kind
// library pin and the three consumer GitHub Actions files behind the
// excluded entries' pins. Paths resolve from the working directory —
// run from the repository root, or via make check-pins.
type repoFiles struct {
	gomod, create, delete, selfTest string
}

// run produces one complete report on w. It takes the program's
// arguments (main passes os.Args[1:]) and fails on any of them —
// check-pins defines no arguments and no flags — before anything is
// read or rendered. It takes the HTTP transport the source checks run
// over (main passes the default one; tests replay canned responses
// through a fake, keeping them network-free). Otherwise it fails only
// on structural problems — see the package doc for the exit
// semantics; upstream failures are unknown results inside the report.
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
	apiClient := newOpenShiftAPIClient(transport)
	platformClient := newPlatformObjectsClient(transport)
	entries := inventory(kindLibrary, actions, checkers{
		openshiftAPI: func(ctx context.Context) (result, error) {
			return checkOpenShiftAPI(ctx, apiClient)
		},
		platformObjects: func(ctx context.Context) (result, error) {
			return checkPlatformObjects(ctx, platformClient)
		},
	})
	for i := range entries {
		if entries[i].check == nil {
			continue
		}
		res, err := entries[i].check(ctx)
		if err != nil {
			return err
		}
		entries[i].outcome = res
	}
	return render(w, time.Now().UTC(), entries)
}
