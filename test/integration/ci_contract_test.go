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
// pinned go-test target through `make -n` (dry run — variables and $$
// resolved, nothing executed) and checks the expansion against the
// exact token sequence it carries for that target, so the budgets it
// checks are exactly the ones make would run — and a recipe that
// would run no test cannot pass as one. Three probes were green
// against a flag-scanning guard: dropping `-tags integration` runs
// zero tagged tests and exits 0 on "[no tests to run]"; adding
// `-skip` beside the proofs' `-run` matches nothing and exits 0 the
// same way; a `&& go test` tail adds a second, unbudgeted command
// under the same job. The anchor closes all three structurally: only
// the -timeout value is free, and the split targets' filter must be
// the guard's own pinned pattern. That is also what makes the
// headroom check exact: durations are compared as durations, never
// truncated to whole minutes.
//
// The workflow side is the same discipline: a fixed job-to-command
// mapping, not target discovery. A job that stops matching — renamed,
// collapsed into another, reconditioned onto a trigger, or carrying
// extra invocations — is a refusal naming the job, so the nightly
// cannot silently stop covering a leg of the split suite.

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

// The two free slots in a pinned recipe: the -timeout value (budgets
// retune with recorded runs, so it is parsed as a duration and
// compared as one) and the split targets' quoted filter (validated
// against the pinned proof set below).
const (
	specTimeout = "<duration>"
	specPattern = "<proof-pattern>"
)

// proofNames are the two product proofs the split design names — the
// Compliance Operator fitness proof and the StackRox consumer proof.
// The split recipes' filter must select exactly these two, anchored,
// so a rename or a third proof is a contract change that moves this
// table and the Makefile's PROOF_TESTS together, never a silent
// partition drift.
var proofNames = []string{"TestComplianceOperatorFitness", "TestStackRoxSensorRoleDiscovery"}

// proofPattern is the filter value the split recipes must carry,
// built from proofNames so the anchored pattern and the name list
// cannot drift apart.
var proofPattern = anchoredAlternation(proofNames)

func anchoredAlternation(names []string) string {
	anchored := make([]string, len(names))
	for i, name := range names {
		anchored[i] = "^" + name + "$"
	}
	return strings.Join(anchored, "|")
}

// goTestTargets pins every Makefile target that runs go test: not
// just that it expands, but the exact command it must expand to.
// Everything but the -timeout value (and the split targets' filter,
// which must equal proofPattern) is a literal token — the tag that
// makes the integration tests exist, `-count=1` (a cached "ok" is not
// evidence of a passing environment), `-v`, the package pattern, and
// which filter flag the target carries. Any deviation — a dropped
// tag, an extra filter, a shell tail, a reordered flag — is a refusal
// naming the target and both shapes.
var goTestTargets = []struct {
	target string
	spec   []string
}{
	{"test", []string{"go", "test", "-timeout", specTimeout, "./..."}},
	{"integration", []string{"go", "test", "-tags", "integration", "-count=1", "-v", "-timeout", specTimeout, "./test/integration/..."}},
	{coreTarget, []string{"go", "test", "-tags", "integration", "-count=1", "-v", "-timeout", specTimeout, "-skip", specPattern, "./test/integration/..."}},
	{proofsTarget, []string{"go", "test", "-tags", "integration", "-count=1", "-v", "-timeout", specTimeout, "-run", specPattern, "./test/integration/..."}},
}

// jobContract is the fixed job-to-command mapping the workflow must
// hold: the three jobs the split design defines, each running exactly
// one make invocation. The guard checks this mapping directly instead
// of discovering targets in run steps: a proof step that merely
// mentions its target while an `if:` skips it on the nightly, or both
// split targets collapsed into one job, must be refusals naming the
// job — a mention would pass while breaking the split the nightly
// exists to cover. Changing a job or what it runs means changing this
// table in the same commit.
var jobContract = []struct {
	job     string
	command string
}{
	{"lint-unit", "make build test"},
	{"integration-core", "make " + coreTarget},
	{"integration-proofs", "make " + proofsTarget},
}

// ciStepShape is the subset of a workflow step the guard asserts. If
// is kept as a raw string and refused non-empty on every step of the
// mapped jobs: a step skipped on a trigger would silently drop a leg
// of the split suite while still mentioning the target a mention-scan
// would count.
type ciStepShape struct {
	Uses string `yaml:"uses"`
	If   string `yaml:"if"`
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

// expandedTarget is one pinned Makefile target as make itself expands
// it: the deadline and filter the anchor extracted. A target the
// guard does not pin as a go-test target expands to the zero value.
type expandedTarget struct {
	hasGoTest bool
	// goTimeout is the pinned target's explicit -timeout; pattern is
	// its extracted filter value, quotes stripped.
	goTimeout time.Duration
	pattern   string
}

// expandMakeTarget runs `make -n` for one target and validates the
// expansion. GO is forced on the command line so a stray GO in the
// environment cannot change what the guard reads. Dry run means
// nothing executes: make prints the commands it would run, variables
// and $$ already expanded. A target the guard pins as a go-test
// target must expand to exactly its pinned shape; any other target a
// mapped job runs (build, say) must not run go test at all — a test
// run there would sit outside the deadline hierarchy.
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
	spec, isGoTest := goTestSpec(target)
	if !isGoTest {
		for _, line := range lines {
			if runsGoTest(line) {
				return nil, fmt.Errorf("target %s is no go-test target the guard pins, but its recipe runs go test — a test run there sits outside the deadline hierarchy; pin its exact shape in the guard or drop the test run", target)
			}
		}
		return &expandedTarget{}, nil
	}
	return validateExpandedRecipe(target, lines, spec)
}

// goTestSpec returns the pinned shape for target and whether the
// guard knows it as a go-test target at all.
func goTestSpec(target string) ([]string, bool) {
	for _, gt := range goTestTargets {
		if gt.target == target {
			return gt.spec, true
		}
	}
	return nil, false
}

// validateExpandedRecipe checks one pinned target's expansion against
// its exact token sequence: same length, same tokens, the -timeout
// slot a positive unit-ful duration, the filter slot a single-quoted
// pattern. Anything else — the three probe shapes included — is a
// refusal naming the target and both shapes.
func validateExpandedRecipe(target string, lines []string, spec []string) (*expandedTarget, error) {
	if len(lines) != 1 {
		return nil, fmt.Errorf("target %s must expand to exactly one recipe line, got %d — the guard pins one command per go-test target", target, len(lines))
	}
	words := strings.Fields(lines[0])
	if len(words) != len(spec) {
		return nil, recipeShapeError(target, spec, lines[0])
	}
	et := &expandedTarget{hasGoTest: true}
	for i, want := range spec {
		got := words[i]
		switch want {
		case specTimeout:
			d, err := parseGoDuration(got)
			if err != nil {
				return nil, fmt.Errorf("target %s: parsing the go test -timeout %q: %v", target, got, err)
			}
			if d <= 0 {
				return nil, fmt.Errorf("target %s: the go test -timeout %q is not a positive duration — a zero deadline disables Go's timeout, and the job's backstop would report a hang as a bare red X", target, got)
			}
			et.goTimeout = d
		case specPattern:
			p, err := unquoteFilter(got)
			if err != nil {
				return nil, fmt.Errorf("target %s: %v", target, err)
			}
			et.pattern = p
		default:
			if got != want {
				return nil, recipeShapeError(target, spec, lines[0])
			}
		}
	}
	return et, nil
}

// recipeShapeError names the target, the pinned shape, and the
// expansion that broke it — the message a contract change must carry
// to be fixable.
func recipeShapeError(target string, spec []string, line string) error {
	return fmt.Errorf("target %s: the recipe must expand to exactly `%s` — got `%s`; only the -timeout value may vary, every other token is pinned", target, strings.Join(spec, " "), line)
}

// runsGoTest reports whether a recipe line invokes go test anywhere in
// it — as the command or behind a shell tail (`… && go test …`).
func runsGoTest(line string) bool {
	fields := strings.Fields(line)
	for i := 0; i+1 < len(fields); i++ {
		if fields[i] == "go" && fields[i+1] == "test" {
			return true
		}
	}
	return false
}

// unquoteFilter extracts the filter value from its single-quoted
// token: the recipes quote the pattern because the shell would
// otherwise read the alternation's | as a pipe and run a different
// command than the one the guard validated.
func unquoteFilter(tok string) (string, error) {
	if len(tok) < 2 || !strings.HasPrefix(tok, "'") || !strings.HasSuffix(tok, "'") {
		return "", fmt.Errorf("the filter %s must be single-quoted — unquoted, the shell reads the alternation's | as a pipe and runs different commands than the guard validated", tok)
	}
	return tok[1 : len(tok)-1], nil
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
	for _, gt := range goTestTargets {
		expand(gt.target)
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
	// both filters must be the guard's own pinned pattern — the two
	// named proofs, anchored. That pin, plus the known-tests check
	// below, is what makes the partition a partition the nightly
	// covers exactly once, whatever else changes around it.
	core, proofs := expand(coreTarget), expand(proofsTarget)
	if core == nil {
		addf("Makefile: no %s target running go test — the integration split is gone", coreTarget)
	}
	if proofs == nil {
		addf("Makefile: no %s target running go test — the integration split is gone", proofsTarget)
	}
	if core != nil && proofs != nil {
		if core.pattern != proofPattern || proofs.pattern != proofPattern {
			addf("Makefile: the split targets' filter must be exactly %q — the two proofs the guard carries; core -skip %q, proofs -run %q (a new proof or a rename moves the guard's proofNames and the Makefile's PROOF_TESTS together)",
				proofPattern, core.pattern, proofs.pattern)
		}
	}
	// The pin is against this package's real tests, not just the
	// Makefile's text: a proof renamed in the test files strands the
	// split, and the guard must say so.
	for _, name := range proofNames {
		if !knownTests[name] {
			addf("Makefile: the split names %s, which is no test in this package — the guard's proofNames and the package's tests must move together", name)
		}
	}

	// The workflow must hold exactly the three jobs of the split
	// design, each running exactly its mapped make invocation. A job
	// the mapping does not know is a refusal too: every job must be
	// one the guard validates (its budget, its steps, its triggers),
	// so adding or renaming a job means updating this table in the
	// same commit, in the open.
	jobNames := make([]string, 0, len(ci.Jobs))
	for _, jc := range jobContract {
		if _, ok := ci.Jobs[jc.job]; !ok {
			addf("ci.yaml: job %s is missing — it must run `%s`; the split must stay wired into the workflow", jc.job, jc.command)
		}
	}
	for name := range ci.Jobs {
		known := false
		for _, jc := range jobContract {
			if name == jc.job {
				known = true
				break
			}
		}
		if !known {
			jobNames = append(jobNames, name)
		}
	}
	sort.Strings(jobNames)
	for _, name := range jobNames {
		addf("ci.yaml: job %s matches no job the guard knows — the guard validates a fixed job set; change the guard and the workflow together", name)
	}
	for _, jc := range jobContract {
		job, ok := ci.Jobs[jc.job]
		if !ok {
			continue // the missing-job violation is reported above
		}
		// Every job gets an explicit integer budget, whatever it runs:
		// the deadline hierarchy has no room for GitHub's 360m default
		// silently backing a job.
		timeout, isInt := job.TimeoutMinutes.(int)
		if !isInt {
			addf("ci.yaml job %s: timeout-minutes must be an explicit integer, got %T %#v", jc.job, job.TimeoutMinutes, job.TimeoutMinutes)
			continue
		}
		if job.If != "" {
			addf("ci.yaml job %s: carries an `if:` — jobs inherit the workflow's triggers so the nightly covers the full suite; condition the triggers instead", jc.job)
		}
		var runSteps []string
		for _, step := range job.Steps {
			if strings.Contains(step.Uses, "upload-artifact") {
				addf("ci.yaml job %s: step uses %s — nothing may upload artifacts: the integration state root holds cluster-admin kubeconfigs", jc.job, step.Uses)
			}
			if step.If != "" {
				addf("ci.yaml job %s: a step carries an `if:` — every job inherits every trigger, so its steps must run on all of them; the nightly must keep covering the full suite", jc.job)
			}
			if step.Run != "" {
				runSteps = append(runSteps, step.Run)
			}
		}
		if len(runSteps) != 1 || runSteps[0] != jc.command {
			addf("ci.yaml job %s: must run exactly one run step, `%s` — got %d run step(s) %q", jc.job, jc.command, len(runSteps), runSteps)
			continue
		}
		goTotal := time.Duration(0)
		for _, targetName := range strings.Fields(jc.command)[1:] {
			if et := expand(targetName); et != nil && et.hasGoTest {
				goTotal += et.goTimeout
			}
		}
		// The hierarchy itself, compared as durations — never truncated
		// to whole minutes: 60m59s of Go deadline under 65m of job
		// budget has 4m1s of headroom and must not pass as if it had
		// five. Go's -timeout firing first is what makes a red run name
		// the running test; the job deadline is a backstop.
		if time.Duration(timeout)*time.Minute < goTotal+time.Duration(jobHeadroomMinutes)*time.Minute {
			addf("ci.yaml job %s: timeout-minutes %d must be at least the Go deadline it runs (%s) plus %d min of headroom — Go's timeout must fire first and name the running test, never the job's deadline",
				jc.job, timeout, goTotal, jobHeadroomMinutes)
		}
	}
	return violations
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
// the four go-test targets with the guard's pinned recipes, the pinned
// proof pattern (make-escaped: $$ expands to $), and the build target
// a lint job runs. The mutation table below breaks it — or the
// workflow fixture — one invariant at a time and requires the check
// to refuse each break naming it.
var mutationMakefile = `GO ?= go

.PHONY: build test integration integration-core integration-proofs

build:
	$(GO) build -o bin/x ./cmd/x

test:
	$(GO) test -timeout 10m ./...

integration:
	$(GO) test -tags integration -count=1 -v -timeout 180m ./test/integration/...

PROOF_TESTS := ` + makeEscape(proofPattern) + `

integration-core:
	$(GO) test -tags integration -count=1 -v -timeout 60m -skip '$(PROOF_TESTS)' ./test/integration/...

integration-proofs:
	$(GO) test -tags integration -count=1 -v -timeout 150m -run '$(PROOF_TESTS)' ./test/integration/...
`

// makeEscape doubles $ for a Makefile literal: proofPattern's $ is a
// regex anchor here, and make would read a bare $ as a variable
// reference.
func makeEscape(s string) string {
	return strings.ReplaceAll(s, "$", "$$")
}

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
	knownProofs := map[string]bool{"TestComplianceOperatorFitness": true, "TestStackRoxSensorRoleDiscovery": true}

	withMakefile(t, mutationMakefile, func(mkPath string) {
		if violations := checkCIContract(mutationCI, mkPath, knownProofs); len(violations) > 0 {
			t.Fatalf("the mutation fixture must itself satisfy the contract:\n  %s", strings.Join(violations, "\n  "))
		}
	})

	cases := []struct {
		name string
		ci   string
		mk   string
		// known overrides the known-tests oracle; nil means both
		// pinned proofs are real tests.
		known map[string]bool
		want  string // a substring of some violation the break must produce
	}{
		{name: "job timeout equals the Go deadline", ci: strings.Replace(mutationCI, "timeout-minutes: 65", "timeout-minutes: 60", 1), mk: mutationMakefile, want: "plus 5 min of headroom"},
		{name: "job timeout under the Go deadline", ci: strings.Replace(mutationCI, "timeout-minutes: 155", "timeout-minutes: 100", 1), mk: mutationMakefile, want: "must fire first"},
		{name: "job headroom fractional and short", mk: strings.Replace(mutationMakefile, "-timeout 60m -skip", "-timeout 60m59s -skip", 1), want: "must be at least the Go deadline"},
		{name: "job timeout dropped", ci: strings.Replace(mutationCI, "    timeout-minutes: 65\n", "", 1), want: "an explicit integer"},
		{name: "job timeout fractional", ci: strings.Replace(mutationCI, "timeout-minutes: 65", "timeout-minutes: 65.5", 1), want: "an explicit integer"},
		{name: "zero go timeout with a unit disables the deadline", mk: strings.Replace(mutationMakefile, "-timeout 10m", "-timeout 0s", 1), want: "not a positive duration"},
		{name: "zero go timeout without a unit", mk: strings.Replace(mutationMakefile, "-timeout 10m", "-timeout 0", 1), want: "not a positive duration"},
		{name: "-timeout without a unit on a job's target", mk: strings.Replace(mutationMakefile, "-timeout 60m", "-timeout 60", 1), want: "reads like a typo"},
		// The three review probes: each was green against the
		// flag-scanning guard, and each must be a shape refusal now.
		{name: "proofs recipe without the integration tag", mk: strings.Replace(mutationMakefile, "integration-proofs:\n\t$(GO) test -tags integration", "integration-proofs:\n\t$(GO) test", 1), want: "target integration-proofs: the recipe must expand to exactly"},
		{name: "proofs recipe carries -skip beside -run", mk: strings.Replace(mutationMakefile, "-run '$(PROOF_TESTS)' ./test/integration/...", "-run '$(PROOF_TESTS)' -skip '$(PROOF_TESTS)' ./test/integration/...", 1), want: "target integration-proofs: the recipe must expand to exactly"},
		{name: "shell tail on the core recipe", mk: strings.Replace(mutationMakefile, "-skip '$(PROOF_TESTS)' ./test/integration/...", "-skip '$(PROOF_TESTS)' ./test/integration/... && go test ./test/integration/...", 1), want: "target integration-core: the recipe must expand to exactly"},
		// Older traps, refused by the same anchor.
		{name: "second -timeout on the line", mk: strings.Replace(mutationMakefile, "-timeout 10m", "-timeout 10m -timeout 0", 1), want: "target test: the recipe must expand to exactly"},
		{name: "unknown go test flag in the recipe", mk: strings.Replace(mutationMakefile, "-timeout 10m", "-timeout 10m -json", 1), want: "target test: the recipe must expand to exactly"},
		{name: "recipe without a package pattern", mk: strings.Replace(mutationMakefile, "-timeout 10m ./...", "-timeout 10m", 1), want: "target test: the recipe must expand to exactly"},
		{name: "go test without an explicit -timeout", mk: strings.Replace(mutationMakefile, " -timeout 10m", "", 1), want: "target test: the recipe must expand to exactly"},
		{name: "two recipe lines in one go-test target", mk: strings.Replace(mutationMakefile, "\t$(GO) test -timeout 10m ./...\n", "\t$(GO) test -timeout 10m ./...\n\t$(GO) test -timeout 10m ./test/integration/...\n", 1), want: "must expand to exactly one recipe line"},
		{name: "build target quietly runs go test", mk: strings.Replace(mutationMakefile, "$(GO) build -o bin/x ./cmd/x", "$(GO) test ./cmd/x", 1), want: "sits outside the deadline hierarchy"},
		{name: "filter unquoted", mk: strings.Replace(mutationMakefile, "-skip '$(PROOF_TESTS)'", "-skip $(PROOF_TESTS)", 1), want: "must be single-quoted"},
		{name: "core -skip emptied", mk: strings.Replace(mutationMakefile, " -skip '$(PROOF_TESTS)'", "", 1), want: "target integration-core: the recipe must expand to exactly"},
		{name: "core -skip diverges from the pinned pattern", mk: strings.Replace(mutationMakefile, "-skip '$(PROOF_TESTS)'", "-skip '^TestOther$$'", 1), want: "the split targets' filter must be exactly"},
		{name: "a proof the guard pins is no real test", known: map[string]bool{"TestComplianceOperatorFitness": true}, want: "no test in this package"},
		{name: "split target renamed in the Makefile", mk: strings.Replace(mutationMakefile, "integration-core:", "integration-lite:", 1), want: "no integration-core target running go test"},
		{name: "artifact upload step appears", ci: strings.Replace(mutationCI, "      - run: make integration-core", "      - uses: actions/upload-artifact@ffff # v9\n      - run: make integration-core", 1), mk: mutationMakefile, want: "cluster-admin kubeconfigs"},
		{name: "lint-unit's run step replaced by a bare go test", ci: strings.Replace(mutationCI, "run: make build test", "run: go test ./...", 1), mk: mutationMakefile, want: "must run exactly one run step, `make build test`"},
		{name: "core's run step runs a target outside the mapping", ci: strings.Replace(mutationCI, "run: make integration-core", "run: make nosuchtarget", 1), want: "must run exactly one run step, `make integration-core`"},
		{name: "job gains an if:", ci: strings.Replace(mutationCI, "    runs-on: ubuntu-latest\n    timeout-minutes: 65", "    runs-on: ubuntu-latest\n    if: github.event_name != 'schedule'\n    timeout-minutes: 65", 1), mk: mutationMakefile, want: "the nightly covers the full suite"},
		{name: "proof step skipped on the nightly", ci: strings.Replace(mutationCI, "      - run: make integration-proofs", "      - if: github.event_name != 'schedule'\n        run: make integration-proofs", 1), mk: mutationMakefile, want: "the nightly must keep covering the full suite"},
		{name: "nightly trigger dropped", ci: strings.Replace(mutationCI, "  schedule:\n    - cron: \"17 4 * * *\"\n", "", 1), mk: mutationMakefile, want: "schedule is missing"},
		{name: "permissions escalated", ci: strings.Replace(mutationCI, "contents: read", "contents: write", 1), mk: mutationMakefile, want: "exactly contents: read"},
		{name: "proofs job dropped from the workflow", ci: strings.Replace(mutationCI, `  integration-proofs:
    runs-on: ubuntu-latest
    timeout-minutes: 155
    steps:
      - run: make integration-proofs
`, "", 1), mk: mutationMakefile, want: "job integration-proofs is missing"},
		{name: "both split targets collapsed into the core job", ci: strings.Replace(
			strings.Replace(
				strings.Replace(mutationCI, `  integration-proofs:
    runs-on: ubuntu-latest
    timeout-minutes: 155
    steps:
      - run: make integration-proofs
`, "", 1),
				"run: make integration-core", "run: make integration-core integration-proofs", 1),
			"timeout-minutes: 65", "timeout-minutes: 215", 1), want: "job integration-proofs is missing"},
		{name: "an extra job the guard does not know", ci: strings.Replace(mutationCI, "  integration-core:", "  extra-job:\n    runs-on: ubuntu-latest\n    timeout-minutes: 15\n    steps:\n      - run: make integration\n\n  integration-core:", 1), mk: mutationMakefile, want: "matches no job the guard knows"},
		{name: "core step no longer runs the split target", ci: strings.Replace(mutationCI, "run: make integration-core", "run: make integration", 1), mk: mutationMakefile, want: "must run exactly one run step, `make integration-core`"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.ci == mutationCI && tc.mk == mutationMakefile && tc.known == nil {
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
			known := knownProofs
			if tc.known != nil {
				known = tc.known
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
