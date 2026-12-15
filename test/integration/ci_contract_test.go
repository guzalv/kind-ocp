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

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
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

// makeTarget is one Makefile target the guard parsed.
type makeTarget struct {
	// goTimeout is the target's go test -timeout; zero when the target
	// runs no go test.
	goTimeout time.Duration
	// goTestLines counts recipe lines that run go test: more than one
	// is a shape this parser does not recognize.
	goTestLines int
	// skipPattern and runPattern carry the -skip/-run values verbatim
	// (with Makefile $$ escaping left in place — both sides of the
	// partition comparison read the same file).
	skipPattern string
	runPattern  string
}

// parseMakefile reads the targets that can run from a recipe line. The
// parse is strict on purpose: a recipe shape it does not recognize is
// an error, never a guess — the guard's whole value is failing loudly
// when the shape changes.
func parseMakefile(body string) (map[string]*makeTarget, error) {
	targets := map[string]*makeTarget{}
	var current string
	for _, raw := range strings.Split(body, "\n") {
		switch {
		case strings.HasPrefix(raw, "\t"):
			// A recipe line of the current target.
			if current == "" {
				return nil, fmt.Errorf("Makefile: recipe line before any target: %q", strings.TrimSpace(raw))
			}
			t := targets[current]
			fields := strings.Fields(raw)
			runsGoTest := false
			for i, f := range fields {
				if f != "test" || i == 0 {
					continue
				}
				if prev := fields[i-1]; prev == "$(GO)" || prev == "go" {
					runsGoTest = true
					break
				}
			}
			if !runsGoTest {
				continue
			}
			t.goTestLines++
			if t.goTestLines > 1 {
				return nil, fmt.Errorf("Makefile: target %s runs go test in more than one recipe line — a shape the ci contract does not recognize", current)
			}
			timeout, err := findGoTimeout(fields)
			if err != nil {
				return nil, fmt.Errorf("Makefile: target %s: %v", current, err)
			}
			t.goTimeout = timeout
			for i, f := range fields {
				switch f {
				case "-skip":
					if i+1 >= len(fields) {
						return nil, fmt.Errorf("Makefile: target %s: -skip with no value", current)
					}
					t.skipPattern = strings.Trim(fields[i+1], `'"`)
				case "-run":
					if i+1 >= len(fields) {
						return nil, fmt.Errorf("Makefile: target %s: -run with no value", current)
					}
					t.runPattern = strings.Trim(fields[i+1], `'"`)
				}
			}
		case raw != "" && !strings.HasPrefix(raw, "\t") && !strings.HasPrefix(raw, " ") && !strings.HasPrefix(raw, "#"):
			name, _, isTarget := strings.Cut(raw, ":")
			if !isTarget || name == "" || strings.ContainsAny(name, "=$") {
				// An assignment, a directive, or not a target line.
				continue
			}
			current = strings.TrimSpace(name)
			if _, ok := targets[current]; ok {
				return nil, fmt.Errorf("Makefile: target %s defined twice", current)
			}
			targets[current] = &makeTarget{}
		}
	}
	return targets, nil
}

// findGoTimeout extracts the -timeout a go test recipe line carries.
// An explicit budget is required: the guard exists to keep every Go
// deadline visible and under its job's, and Go's implicit default is
// invisible in the file the guard reads.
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

// checkCIContract asserts the whole contract and returns every
// violation it finds. It takes the two files' bytes (and the set of
// test names that exist in this package) so the mutation test can feed
// deliberate breaks; the real-files test passes the repository's own.
func checkCIContract(ciBody, makefileBody string, knownTests map[string]bool) []string {
	var violations []string
	addf := func(format string, args ...any) {
		violations = append(violations, fmt.Sprintf(format, args...))
	}

	targets, err := parseMakefile(makefileBody)
	if err != nil {
		return append(violations, err.Error())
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
	core, hasCore := targets[coreTarget]
	if !hasCore {
		addf("Makefile: no %s target — the integration split is gone", coreTarget)
	}
	proofs, hasProofs := targets[proofsTarget]
	if !hasProofs {
		addf("Makefile: no %s target — the integration split is gone", proofsTarget)
	}
	if hasCore && hasProofs {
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
		goMinutes := 0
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
				target, ok := targets[targetName]
				if !ok {
					addf("ci.yaml job %s: runs make %s, which is no Makefile target", jobName, targetName)
					continue
				}
				if target.goTestLines == 1 {
					goMinutes += int(target.goTimeout.Minutes())
				}
			}
		}
		// The hierarchy itself: Go's deadline strictly below the job's,
		// with headroom. Go's -timeout firing first is what makes a red
		// run name the running test; the job deadline is a backstop.
		if timeout < goMinutes+jobHeadroomMinutes {
			addf("ci.yaml job %s: timeout-minutes %d must be at least the Go deadline it runs (%d min) plus %d min of headroom — Go's timeout must fire first and name the running test, never the job's deadline",
				jobName, timeout, goMinutes, jobHeadroomMinutes)
		}
	}
	return violations
}

// splitTestPattern splits a go test -run/-skip alternation into its
// test names: "^A$|^B$" → ["A", "B"]. The Makefile's $$ escaping is
// undone per alternative; anything not in that anchored shape comes
// back whole, so the known-tests lookup fails loudly on it.
func splitTestPattern(pattern string) []string {
	if pattern == "" {
		return nil
	}
	var names []string
	for _, alt := range strings.Split(pattern, "|") {
		alt = strings.TrimPrefix(alt, "^")
		alt = strings.TrimSuffix(alt, "$$")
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

// TestCIContractHolds pins the CI configuration — the workflow
// readCIWorkflow resolves (staged now, placed after the move) and the
// real Makefile — to the deadline hierarchy, the proof split, and the
// state-root upload ban.
func TestCIContractHolds(t *testing.T) {
	ciBody, err := readCIWorkflow(stagedWorkflowPath, placedWorkflowPath)
	if err != nil {
		t.Fatal(err)
	}
	makefileBody, err := os.ReadFile(makefilePath)
	if err != nil {
		t.Fatalf("reading %s: %v", makefilePath, err)
	}
	if violations := checkCIContract(string(ciBody), string(makefileBody), knownIntegrationTests(t)); len(violations) > 0 {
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

// mutationMakefile and mutationCI are a minimal valid pair in the real
// files' shape: the mutation table below breaks them one invariant at
// a time and requires the check to refuse each break naming it.
const mutationMakefile = `GO ?= go

build:
	$(GO) build -o bin/x ./cmd/x

test:
	$(GO) test -timeout 10m ./...

integration-core:
	$(GO) test -tags integration -count=1 -v -timeout 60m -skip '^TestProof$$' ./test/integration/...

integration-proofs:
	$(GO) test -tags integration -count=1 -v -timeout 150m -run '^TestProof$$' ./test/integration/...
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

// TestCIContractMutations proves every invariant the contract check
// asserts actually bites: each case is a deliberate break of the
// fixture, and the check must refuse it naming the broken invariant.
// A case whose break leaves the fixture unchanged is caught too, so
// the table's anchors cannot rot silently.
func TestCIContractMutations(t *testing.T) {
	known := map[string]bool{"TestProof": true}
	if violations := checkCIContract(mutationCI, mutationMakefile, known); len(violations) > 0 {
		t.Fatalf("the mutation fixture must itself satisfy the contract:\n  %s", strings.Join(violations, "\n  "))
	}

	cases := []struct {
		name string
		ci   string
		mk   string
		want string // a substring of some violation the break must produce
	}{
		{name: "job timeout equals the Go deadline", ci: strings.Replace(mutationCI, "timeout-minutes: 65", "timeout-minutes: 60", 1), mk: mutationMakefile, want: "plus 5 min of headroom"},
		{name: "job timeout under the Go deadline", ci: strings.Replace(mutationCI, "timeout-minutes: 155", "timeout-minutes: 100", 1), mk: mutationMakefile, want: "must fire first"},
		{name: "job timeout dropped", ci: strings.Replace(mutationCI, "    timeout-minutes: 65\n", "", 1), want: "an explicit integer"},
		{name: "job timeout fractional", ci: strings.Replace(mutationCI, "timeout-minutes: 65", "timeout-minutes: 65.5", 1), want: "an explicit integer"},
		{name: "go test without an explicit -timeout", mk: strings.Replace(mutationMakefile, " -timeout 10m", "", 1), want: "an explicit -timeout"},
		{name: "-timeout without a unit on a job's target", mk: strings.Replace(mutationMakefile, "-timeout 60m", "-timeout 60", 1), want: "reads like a typo"},
		{name: "artifact upload step appears", ci: strings.Replace(mutationCI, "      - run: make integration-core", "      - uses: actions/upload-artifact@ffff # v9\n      - run: make integration-core", 1), mk: mutationMakefile, want: "cluster-admin kubeconfigs"},
		{name: "run step not a make invocation", ci: strings.Replace(mutationCI, "run: make build test", "run: go test ./...", 1), mk: mutationMakefile, want: "not a make invocation"},
		{name: "run step names an unknown target", ci: strings.Replace(mutationCI, "run: make integration-core", "run: make integration", 1), mk: mutationMakefile, want: "no Makefile target"},
		{name: "job gains an if:", ci: strings.Replace(mutationCI, "    runs-on: ubuntu-latest\n    timeout-minutes: 65", "    runs-on: ubuntu-latest\n    if: github.event_name != 'schedule'\n    timeout-minutes: 65", 1), mk: mutationMakefile, want: "the nightly covers the full suite"},
		{name: "nightly trigger dropped", ci: strings.Replace(mutationCI, "  schedule:\n    - cron: \"17 4 * * *\"\n", "", 1), mk: mutationMakefile, want: "schedule is missing"},
		{name: "permissions escalated", ci: strings.Replace(mutationCI, "contents: read", "contents: write", 1), mk: mutationMakefile, want: "exactly contents: read"},
		{name: "core -skip diverges from proofs -run", mk: strings.Replace(mutationMakefile, "-skip '^TestProof$$'", "-skip '^TestOther$$'", 1), want: "must be the same pattern"},
		{name: "core -skip emptied", mk: strings.Replace(mutationMakefile, " -skip '^TestProof$$'", "", 1), want: "must be the same pattern"},
		{name: "split target renamed", mk: strings.Replace(mutationMakefile, "integration-core:", "integration-lite:", 1), want: "the integration split is gone"},
		{name: "two go-test lines in one target", mk: strings.Replace(mutationMakefile, "\t$(GO) test -timeout 10m ./...\n", "\t$(GO) test -timeout 10m ./...\n\t$(GO) test -timeout 10m ./test/integration/...\n", 1), want: "does not recognize"},
		{name: "proof name is no real test", mk: strings.Replace(mutationMakefile, "TestProof$$", "TestPrufe$$", 1), want: "no test in this package"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.ci == mutationCI && tc.mk == mutationMakefile {
				t.Fatal("the mutation did not change either fixture — the table's target text drifted; update the mutation with the contract")
			}
			violations := checkCIContract(tc.ci, tc.mk, known)
			if len(violations) == 0 {
				t.Fatal("the contract check accepted a deliberately broken CI configuration — the invariant is not asserted")
			}
			if !strings.Contains(strings.Join(violations, "\n"), tc.want) {
				t.Fatalf("the check refused the break for the wrong reason:\nwant a violation containing %q\ngot:\n  %s", tc.want, strings.Join(violations, "\n  "))
			}
		})
	}
}
