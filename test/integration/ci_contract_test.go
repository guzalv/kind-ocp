package integration

// No build tag: this file runs in `make test` (no Docker) and in the
// tagged suites alike. It guards the CI configuration itself — the
// deadline hierarchy, the proof split, and the state-root upload ban —
// so a change that breaks "a red run says what broke" fails lint-unit
// in seconds, not an integration job after an hour.
//
// The workflow it guards resolves at one of two paths: workflow nodes
// cannot edit .github (the session protection refuses it), so the new
// ci.yaml content stages at an unprotected path until the orchestrator
// moves it into place — a pure git mv that removes the staging copy —
// in a normal session after this round's gates pass. readCIWorkflow
// picks the staged copy while it exists and falls back to the placed
// file once the move lands, so the move needs no test edit.
//
// The Makefile side is not parsed by hand: the guard expands each
// known go-test target through `make -n` (dry run — variables and $$
// resolved, nothing executed) and validates the expanded command, so
// the budgets it checks are exactly the ones make would run. That is
// also what makes the headroom check exact: durations are compared as
// durations, never truncated to whole minutes, and a `-timeout` that
// is missing, unit-less, or zero (which disables Go's deadline
// outright) is refused.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	// stagedWorkflowPath, placedWorkflowPath, and makefilePath are
	// relative to this package's directory: go test runs the test
	// binary with the package directory as the working directory,
	// tagged or not.
	stagedWorkflowPath = "../../tools/ci/workflow-staging.yaml"
	placedWorkflowPath = "../../.github/workflows/ci.yaml"
	makefilePath       = "../../Makefile"

	// coreTarget and proofsTarget are the split the integration suite
	// runs on: everything but the two product proofs, and exactly
	// those two. Named here so renaming one fails this guard loudly
	// instead of silently stranding a job.
	coreTarget   = "integration-core"
	proofsTarget = "integration-proofs"

	// jobHeadroomMinutes is the slack every job's timeout-minutes must
	// hold above the Go deadline of the tests it runs: checkout,
	// setup-go, the build, and the test binary's compile all happen
	// outside the go test -timeout clock. Observed hosted overhead
	// (2026-12-15, run 49568429343): the lint-unit build+test step ran
	// 18 s; the integration job reached its first running test ~10 s
	// after the job started. Five minutes is orders of magnitude above
	// that, so the deadline that fires on a hang is Go's own, which
	// names the running test — never the job's, which reports only a
	// red X.
	jobHeadroomMinutes = 5
)

// goTestTargets are the Makefile targets that run go test. They are
// enumerated, not discovered: the guard expands each through make -n
// and validates what comes back, so a target that stops running go
// test, stops expanding, or takes an unrecognized shape is a refusal,
// never a silent gap.
var goTestTargets = []string{"test", "integration", coreTarget, proofsTarget}

// ciStepShape is the subset of a workflow step the guard asserts.
type ciStepShape struct {
	Uses string `yaml:"uses"`
	Run  string `yaml:"run"`
}

// ciJobShape is the subset of a workflow job the guard asserts.
// TimeoutMinutes stays a raw any: decoding into an int would silently
// coerce `20.5` and `2e1` to 20, so the decoded scalar's type is
// asserted instead — missing decodes as nil, a quoted one as a
// string, and both fail.
type ciJobShape struct {
	TimeoutMinutes any           `yaml:"timeout-minutes"`
	If             string        `yaml:"if"`
	Steps          []ciStepShape `yaml:"steps"`
}

// ciShape is the subset of a workflow document the guard asserts.
type ciShape struct {
	On          map[string]any        `yaml:"on"`
	Permissions map[string]string     `yaml:"permissions"`
	Jobs        map[string]ciJobShape `yaml:"jobs"`
}

// expandedTarget is one Makefile target as make itself expands it:
// the dry-run recipe lines, and — when the recipe runs go test — the
// deadline and partition flags the guard validates.
type expandedTarget struct {
	lines []string
	// hasGoTest reports that the recipe runs one `go test` invocation
	// in the supported shape; goTimeout is its explicit -timeout.
	hasGoTest   bool
	goTimeout   time.Duration
	skipPattern string
	runPattern  string
}

// expandMakeTarget runs `make -n` for one target and validates the
// expanded recipe. GO is forced on the command line so a stray GO in
// the environment cannot change what the guard reads. Dry run means
// nothing executes: make prints the commands it would run, variables
// and $$ already expanded.
func expandMakeTarget(mkPath, target string) (*expandedTarget, error) {
	out, err := exec.Command("make", "-n", "-f", mkPath, "GO=go", target).Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return nil, fmt.Errorf("make -n %s failed: %s", target, firstStderrLine(ee.Stderr))
		}
		return nil, fmt.Errorf("make -n %s failed: %v", target, err)
	}
	var lines []string
	for _, l := range strings.Split(string(out), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) == 0 {
		// No recipe to validate (a target with only prerequisites,
		// say): it runs no go test and carries no deadline.
		return &expandedTarget{lines: lines}, nil
	}
	if len(lines) > 1 {
		return nil, fmt.Errorf("target %s expands to %d recipe lines — the ci contract does not recognize that shape", target, len(lines))
	}
	et := &expandedTarget{lines: lines}
	fields := strings.Fields(lines[0])
	if len(fields) < 2 || fields[0] != "go" || fields[1] != "test" {
		// A recipe that runs something else: no go test, no deadline.
		return et, nil
	}
	et.hasGoTest = true
	timeout, err := findGoTimeout(fields)
	if err != nil {
		return nil, fmt.Errorf("target %s: %v", target, err)
	}
	et.goTimeout = timeout
	for i, f := range fields {
		switch f {
		case "-skip":
			if i+1 >= len(fields) {
				return nil, fmt.Errorf("target %s: -skip with no value", target)
			}
			et.skipPattern = strings.Trim(fields[i+1], `'"`)
		case "-run":
			if i+1 >= len(fields) {
				return nil, fmt.Errorf("target %s: -run with no value", target)
			}
			et.runPattern = strings.Trim(fields[i+1], `'"`)
		}
	}
	return et, nil
}

// findGoTimeout extracts the -timeout of an expanded go test command.
// An explicit, unit-ful, positive budget is required: the guard exists
// to keep every Go deadline visible and under its job's, and Go's
// implicit default is invisible in the file the guard reads while a
// zero value disables the deadline outright — the one case where a
// hang reports nothing at all.
func findGoTimeout(fields []string) (time.Duration, error) {
	for i, f := range fields {
		if f != "-timeout" {
			continue
		}
		if i+1 >= len(fields) {
			return 0, fmt.Errorf("go test carries -timeout with no value")
		}
		d, err := parseGoDuration(fields[i+1])
		if err != nil {
			return 0, fmt.Errorf("parsing the go test -timeout %q: %v", fields[i+1], err)
		}
		if d <= 0 {
			return 0, fmt.Errorf("the go test -timeout %q is not a positive duration — a zero deadline disables Go's timeout, and the job's backstop would report a hang as a bare red X", fields[i+1])
		}
		return d, nil
	}
	return 0, fmt.Errorf("go test without an explicit -timeout — every Go deadline must be stated so the guard can keep it under its job's")
}

// parseGoDuration reads a go test -timeout spelling: time.ParseDuration
// forms with a unit ("60m", "1h30m", "90s"). A bare integer is legal Go
// (seconds) but reads exactly like a unit-typo, so it is refused rather
// than guessed.
func parseGoDuration(s string) (time.Duration, error) {
	if d, err := time.ParseDuration(s); err == nil {
		return d, nil
	}
	return 0, fmt.Errorf("not a duration with a unit (s/m/h) — a bare integer is seconds and reads like a typo")
}

// firstStderrLine renders the first line of make's stderr: enough to
// name the failure without the whole make dump.
func firstStderrLine(b []byte) string {
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			return l
		}
	}
	return "no diagnostic output"
}

// checkCIContract asserts the whole contract and returns every
// violation it finds. It takes the workflow's bytes and the Makefile's
// path (the mutation test points that at scratch Makefiles) plus the
// set of test names that exist in this package, so the mutation test
// can feed deliberate breaks; the real-files test passes the
// repository's own.
func checkCIContract(ciBody, makefilePath string, knownTests map[string]bool) []string {
	var violations []string
	addf := func(format string, args ...any) {
		violations = append(violations, fmt.Sprintf(format, args...))
	}

	// Every target is expanded at most once; a nil cache entry marks an
	// expansion that already failed and was reported.
	expanded := map[string]*expandedTarget{}
	expand := func(target string) *expandedTarget {
		if et, ok := expanded[target]; ok {
			return et
		}
		et, err := expandMakeTarget(makefilePath, target)
		if err != nil {
			addf("Makefile: %v", err)
			expanded[target] = nil
			return nil
		}
		expanded[target] = et
		return et
	}
	for _, target := range goTestTargets {
		expand(target)
	}

	var ci ciShape
	if err := yaml.Unmarshal([]byte(ciBody), &ci); err != nil {
		return append(violations, fmt.Sprintf("ci.yaml must parse as YAML: %v", err))
	}

	// Trigger set: the shift-left cadence — every PR, manual dispatch,
	// and the nightly — is a standing decision; every job inherits
	// these triggers, so the nightly covers the full suite. A job-level
	// `if:` would break that coverage, so none may carry one.
	wantTriggers := []string{"pull_request", "workflow_dispatch", "schedule"}
	if len(ci.On) != len(wantTriggers) {
		addf("ci.yaml triggers: exactly %v must be declared (jobs inherit them; the nightly must keep covering the full suite), got %d", wantTriggers, len(ci.On))
	}
	for _, want := range wantTriggers {
		if _, ok := ci.On[want]; !ok {
			addf("ci.yaml triggers: %s is missing — the cadence is a standing decision, and jobs inherit the workflow's triggers", want)
		}
	}
	if len(ci.Permissions) != 1 || ci.Permissions["contents"] != "read" {
		addf("ci.yaml permissions: the workflow-level grant must be exactly contents: read, got %v", ci.Permissions)
	}

	// The proof split: the core skips exactly what the proofs run, and
	// both name real tests in this package. Equality of the patterns
	// is what makes the partition a partition — the nightly, running
	// both jobs, covers every test exactly once.
	core, proofs := expand(coreTarget), expand(proofsTarget)
	if core == nil || !core.hasGoTest {
		addf("Makefile: no %s target running go test — the integration split is gone", coreTarget)
	}
	if proofs == nil || !proofs.hasGoTest {
		addf("Makefile: no %s target running go test — the integration split is gone", proofsTarget)
	}
	if core != nil && proofs != nil && core.hasGoTest && proofs.hasGoTest {
		if core.skipPattern == "" || core.skipPattern != proofs.runPattern {
			addf("Makefile: %s's -skip and %s's -run must be the same pattern — the partition must cover every proof exactly once (core -skip %q, proofs -run %q)",
				coreTarget, proofsTarget, core.skipPattern, proofs.runPattern)
		}
		for _, name := range splitTestPattern(core.skipPattern) {
			if !knownTests[name] {
				addf("Makefile: %s's -skip names %s, which is no test in this package — a typo strands the proof it meant to split out", coreTarget, name)
			}
		}
	}

	// runsTarget records which Makefile targets some workflow job runs:
	// the split targets must be wired into the workflow, or the split
	// exists only in the Makefile and the nightly silently stops
	// covering the proofs.
	runsTarget := map[string]bool{}
	jobNames := make([]string, 0, len(ci.Jobs))
	for name := range ci.Jobs {
		jobNames = append(jobNames, name)
	}
	sort.Strings(jobNames)
	for _, jobName := range jobNames {
		job := ci.Jobs[jobName]
		// Every job gets an explicit integer budget, whatever it runs:
		// the deadline hierarchy has no room for GitHub's 360m default
		// silently backing a job.
		timeout, isInt := job.TimeoutMinutes.(int)
		if !isInt {
			addf("ci.yaml job %s: timeout-minutes must be an explicit integer, got %T %#v", jobName, job.TimeoutMinutes, job.TimeoutMinutes)
			continue
		}
		if job.If != "" {
			addf("ci.yaml job %s: carries an `if:` — jobs inherit the workflow's triggers so the nightly covers the full suite; condition the triggers instead", jobName)
		}
		goTotal := time.Duration(0)
		for _, step := range job.Steps {
			if strings.Contains(step.Uses, "upload-artifact") {
				addf("ci.yaml job %s: step uses %s — nothing may upload artifacts: the integration state root holds cluster-admin kubeconfigs", jobName, step.Uses)
			}
			if step.Run == "" {
				continue
			}
			fields := strings.Fields(step.Run)
			if len(fields) < 2 || fields[0] != "make" {
				addf("ci.yaml job %s: run step %q is not a make invocation — the guard only knows make targets", jobName, step.Run)
				continue
			}
			for _, targetName := range fields[1:] {
				et := expand(targetName)
				if et == nil {
					continue // expansion failure already reported
				}
				runsTarget[targetName] = true
				if et.hasGoTest {
					goTotal += et.goTimeout
				}
			}
		}
		// The hierarchy itself, compared as durations — never truncated
		// to whole minutes: 60m59s of Go deadline under 65m of job
		// budget has 4m1s of headroom and must not pass as if it had
		// five. Go's -timeout firing first is what makes a red run name
		// the running test; the job deadline is a backstop.
		if time.Duration(timeout)*time.Minute < goTotal+time.Duration(jobHeadroomMinutes)*time.Minute {
			addf("ci.yaml job %s: timeout-minutes %d must be at least the Go deadline it runs (%s) plus %d min of headroom — Go's timeout must fire first and name the running test, never the job's deadline",
				jobName, timeout, goTotal, jobHeadroomMinutes)
		}
	}
	for _, target := range []string{coreTarget, proofsTarget} {
		if !runsTarget[target] {
			addf("ci.yaml: no job runs make %s — the proof split is gone from the workflow while the Makefile target remains", target)
		}
	}
	return violations
}

// splitTestPattern splits a go test -run/-skip alternation into its
// test names: "^A$|^B$" → ["A", "B"]. The expansion has already
// flattened Make's $$; anything not in that anchored shape comes back
// whole, so the known-tests lookup fails loudly on it.
func splitTestPattern(pattern string) []string {
	if pattern == "" {
		return nil
	}
	var names []string
	for _, alt := range strings.Split(pattern, "|") {
		alt = strings.TrimPrefix(alt, "^")
		alt = strings.TrimSuffix(alt, "$")
		names = append(names, alt)
	}
	return names
}

// knownIntegrationTests scans this package's test files for the test
// functions they declare — tagged files included, since the guard runs
// untagged but the proofs it names are behind the tag.
func knownIntegrationTests(t *testing.T) map[string]bool {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("listing this package's files: %v", err)
	}
	known := map[string]bool{}
	for _, f := range files {
		body, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("reading %s: %v", f, err)
		}
		for _, line := range strings.Split(string(body), "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "func Test") {
				continue
			}
			name, _, ok := strings.Cut(strings.TrimPrefix(line, "func "), "(")
			if ok {
				known[name] = true
			}
		}
	}
	return known
}

// readCIWorkflow returns the CI workflow bytes the contract guards:
// the staged copy while the placement is pending, the placed file
// once the orchestrator's move lands. The staged copy wins while it
// exists — this checkout deliberately holds both the staged file and
// the old (inverted) ci.yaml it replaces, and after the move the
// staging copy is gone. Neither file present is an error naming both
// paths: the guard must never pass vacuously on a missing workflow.
func readCIWorkflow(staged, placed string) ([]byte, error) {
	if body, err := os.ReadFile(staged); err == nil {
		return body, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("reading %s: %v", staged, err)
	}
	if body, err := os.ReadFile(placed); err == nil {
		return body, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("reading %s: %v", placed, err)
	}
	return nil, fmt.Errorf("no CI workflow to guard: neither the staged %s nor the placed %s exists — one of them must", staged, placed)
}

// requireMake fails closed when make is missing: the guard expands the
// Makefile's recipes through make -n, and a run that skipped it would
// be a green pass that proved nothing — exactly what this suite
// refuses everywhere else.
func requireMake(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("make"); err != nil {
		t.Fatalf("make is not on PATH — the ci contract guard expands the Makefile's recipes through `make -n`, and a run without make proves nothing: %v", err)
	}
}

// TestCIContractHolds pins the CI configuration — the workflow
// readCIWorkflow resolves (staged now, placed after the move) and the
// real Makefile, expanded by make itself — to the deadline hierarchy,
// the proof split, and the state-root upload ban.
func TestCIContractHolds(t *testing.T) {
	requireMake(t)
	ciBody, err := readCIWorkflow(stagedWorkflowPath, placedWorkflowPath)
	if err != nil {
		t.Fatal(err)
	}
	if violations := checkCIContract(string(ciBody), makefilePath, knownIntegrationTests(t)); len(violations) > 0 {
		t.Errorf("the CI contract is violated:\n  %s", strings.Join(violations, "\n  "))
	}
}

// TestReadCIWorkflowPaths pins the dual-path resolution against temp
// directories instead of the repository's real files: the staged copy
// wins while both exist (this round's checkout state), the placed file
// serves once the staging copy is gone (post-move), and neither
// present fails naming both paths.
func TestReadCIWorkflowPaths(t *testing.T) {
	dir := t.TempDir()
	staged := filepath.Join(dir, "workflow-staging.yaml")
	placed := filepath.Join(dir, "ci.yaml")

	if err := os.WriteFile(staged, []byte("staged body\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(placed, []byte("placed body\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	body, err := readCIWorkflow(staged, placed)
	if err != nil || string(body) != "staged body\n" {
		t.Fatalf("with both files present the staged copy must win: body=%q err=%v", body, err)
	}

	if err := os.Remove(staged); err != nil {
		t.Fatal(err)
	}
	body, err = readCIWorkflow(staged, placed)
	if err != nil || string(body) != "placed body\n" {
		t.Fatalf("with the staging copy gone the placed file must serve: body=%q err=%v", body, err)
	}

	if err := os.Remove(placed); err != nil {
		t.Fatal(err)
	}
	_, err = readCIWorkflow(staged, placed)
	if err == nil {
		t.Fatal("the resolution passed with neither file present — the guard must never pass vacuously")
	}
	for _, path := range []string{staged, placed} {
		if !strings.Contains(err.Error(), path) {
			t.Errorf("the neither-present error must name %s: %v", path, err)
		}
	}
}

// mutationMakefile is the smallest Makefile in the real file's shape:
// the four go-test targets, one shared proof pattern, and the build
// target a lint job runs. The mutation table below breaks it — or the
// workflow fixture — one invariant at a time and requires the check to
// refuse each break naming it.
const mutationMakefile = `GO ?= go

.PHONY: build test integration integration-core integration-proofs

build:
	$(GO) build -o bin/x ./cmd/x

test:
	$(GO) test -timeout 10m ./...

integration:
	$(GO) test -tags integration -count=1 -v -timeout 180m ./test/integration/...

PROOF_TESTS := ^TestProof$$

integration-core:
	$(GO) test -tags integration -count=1 -v -timeout 60m -skip '$(PROOF_TESTS)' ./test/integration/...

integration-proofs:
	$(GO) test -tags integration -count=1 -v -timeout 150m -run '$(PROOF_TESTS)' ./test/integration/...
`

const mutationCI = `name: ci

on:
  pull_request:
  workflow_dispatch:
  schedule:
    - cron: "17 4 * * *"

permissions:
  contents: read

jobs:
  lint-unit:
    runs-on: ubuntu-latest
    timeout-minutes: 15
    steps:
      - run: make build test
  integration-core:
    runs-on: ubuntu-latest
    timeout-minutes: 65
    steps:
      - run: make integration-core
  integration-proofs:
    runs-on: ubuntu-latest
    timeout-minutes: 155
    steps:
      - run: make integration-proofs
`

// withMakefile writes body to a scratch Makefile and calls fn with its
// path: each mutation case gets its own file, so cases cannot leak
// into each other, and the mutated recipes expand exactly like the
// real ones do.
func withMakefile(t *testing.T, body string, fn func(mkPath string)) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "Makefile")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	fn(path)
}

// TestCIContractMutations proves every invariant the contract check
// asserts actually bites: each case is a deliberate break of the
// fixture — the Makefile through make -n, the workflow as bytes — and
// the check must refuse it naming the broken invariant. A case whose
// break leaves the fixtures unchanged is caught too, so the table's
// anchors cannot rot silently.
func TestCIContractMutations(t *testing.T) {
	requireMake(t)
	known := map[string]bool{"TestProof": true}

	withMakefile(t, mutationMakefile, func(mkPath string) {
		if violations := checkCIContract(mutationCI, mkPath, known); len(violations) > 0 {
			t.Fatalf("the mutation fixture must itself satisfy the contract:\n  %s", strings.Join(violations, "\n  "))
		}
	})

	cases := []struct {
		name string
		ci   string
		mk   string
		want string // a substring of some violation the break must produce
	}{
		{name: "job timeout equals the Go deadline", ci: strings.Replace(mutationCI, "timeout-minutes: 65", "timeout-minutes: 60", 1), mk: mutationMakefile, want: "plus 5 min of headroom"},
		{name: "job timeout under the Go deadline", ci: strings.Replace(mutationCI, "timeout-minutes: 155", "timeout-minutes: 100", 1), mk: mutationMakefile, want: "must fire first"},
		{name: "job headroom fractional and short", mk: strings.Replace(mutationMakefile, "-timeout 60m -skip", "-timeout 60m59s -skip", 1), want: "must be at least the Go deadline"},
		{name: "job timeout dropped", ci: strings.Replace(mutationCI, "    timeout-minutes: 65\n", "", 1), want: "an explicit integer"},
		{name: "job timeout fractional", ci: strings.Replace(mutationCI, "timeout-minutes: 65", "timeout-minutes: 65.5", 1), want: "an explicit integer"},
		{name: "zero go timeout with a unit disables the deadline", mk: strings.Replace(mutationMakefile, "-timeout 10m", "-timeout 0s", 1), want: "not a positive duration"},
		{name: "zero go timeout without a unit", mk: strings.Replace(mutationMakefile, "-timeout 10m", "-timeout 0", 1), want: "not a positive duration"},
		{name: "go test without an explicit -timeout", mk: strings.Replace(mutationMakefile, " -timeout 10m", "", 1), want: "an explicit -timeout"},
		{name: "-timeout without a unit on a job's target", mk: strings.Replace(mutationMakefile, "-timeout 60m", "-timeout 60", 1), want: "reads like a typo"},
		{name: "artifact upload step appears", ci: strings.Replace(mutationCI, "      - run: make integration-core", "      - uses: actions/upload-artifact@ffff # v9\n      - run: make integration-core", 1), mk: mutationMakefile, want: "cluster-admin kubeconfigs"},
		{name: "run step not a make invocation", ci: strings.Replace(mutationCI, "run: make build test", "run: go test ./...", 1), mk: mutationMakefile, want: "not a make invocation"},
		{name: "run step names a target make cannot expand", ci: strings.Replace(mutationCI, "run: make integration-core", "run: make nosuchtarget", 1), want: "make -n nosuchtarget failed"},
		{name: "job gains an if:", ci: strings.Replace(mutationCI, "    runs-on: ubuntu-latest\n    timeout-minutes: 65", "    runs-on: ubuntu-latest\n    if: github.event_name != 'schedule'\n    timeout-minutes: 65", 1), mk: mutationMakefile, want: "the nightly covers the full suite"},
		{name: "nightly trigger dropped", ci: strings.Replace(mutationCI, "  schedule:\n    - cron: \"17 4 * * *\"\n", "", 1), mk: mutationMakefile, want: "schedule is missing"},
		{name: "permissions escalated", ci: strings.Replace(mutationCI, "contents: read", "contents: write", 1), mk: mutationMakefile, want: "exactly contents: read"},
		{name: "proofs job dropped from the workflow", ci: strings.Replace(mutationCI, `  integration-proofs:
    runs-on: ubuntu-latest
    timeout-minutes: 155
    steps:
      - run: make integration-proofs
`, "", 1), mk: mutationMakefile, want: "no job runs make integration-proofs"},
		{name: "core step no longer runs the split target", ci: strings.Replace(mutationCI, "run: make integration-core", "run: make integration", 1), mk: mutationMakefile, want: "no job runs make integration-core"},
		{name: "core -skip diverges from proofs -run", mk: strings.Replace(mutationMakefile, "-skip '$(PROOF_TESTS)'", "-skip '^TestOther$$'", 1), want: "must be the same pattern"},
		{name: "core -skip emptied", mk: strings.Replace(mutationMakefile, " -skip '$(PROOF_TESTS)'", "", 1), want: "must be the same pattern"},
		{name: "split target renamed in the Makefile", mk: strings.Replace(mutationMakefile, "integration-core:", "integration-lite:", 1), want: "no integration-core target running go test"},
		{name: "two recipe lines in one go-test target", mk: strings.Replace(mutationMakefile, "\t$(GO) test -timeout 10m ./...\n", "\t$(GO) test -timeout 10m ./...\n\t$(GO) test -timeout 10m ./test/integration/...\n", 1), want: "does not recognize that shape"},
		{name: "proof name is no real test", mk: strings.Replace(mutationMakefile, "TestProof$$", "TestPrufe$$", 1), want: "no test in this package"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.ci == mutationCI && tc.mk == mutationMakefile {
				t.Fatal("the mutation did not change either fixture — the table's target text drifted; update the mutation with the contract")
			}
			// A case that mutates one side runs the other side's
			// fixture unmutated: a Makefile-only break still faces the
			// workflow's jobs, and vice versa.
			ci, mk := tc.ci, tc.mk
			if ci == "" {
				ci = mutationCI
			}
			if mk == "" {
				mk = mutationMakefile
			}
			withMakefile(t, mk, func(mkPath string) {
				violations := checkCIContract(ci, mkPath, known)
				if len(violations) == 0 {
					t.Fatal("the contract check accepted a deliberately broken CI configuration — the invariant is not asserted")
				}
				if !strings.Contains(strings.Join(violations, "\n"), tc.want) {
					t.Fatalf("the check refused the break for the wrong reason:\nwant a violation containing %q\ngot:\n  %s", tc.want, strings.Join(violations, "\n  "))
				}
			})
		})
	}
}
