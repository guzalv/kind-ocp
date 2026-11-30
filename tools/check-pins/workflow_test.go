package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The pins-stale workflow's structural contract (PLAN.md §7,
// increment 5): the workflow staged beside this tool must be exactly
// the job the authorized session will move into .github/workflows/ —
// one weekly job, read-only permissions, no secrets, ci.yaml's own
// SHA-pinned actions — and nothing in it may depend on where it
// lives, so the move stays a pure git mv.
//
// Two network-free tests hold that contract (only committed files
// are read):
//
//   - TestPinsStaleWorkflowContract is the one real-file comparison:
//     it checks the workflow, at whichever path it occupies, against
//     the repository's real ci.yaml, read at test time the same way
//     actionpins_test.go reads the real consumer actions (reading
//     .github is allowed; writing it is what these sessions must
//     not do).
//   - TestPinsStaleWorkflowContractMutations proves every invariant
//     the check asserts actually bites, by breaking a fixed valid
//     fixture of the workflow and requiring the check to refuse each
//     break naming the broken invariant. The breaks anchor to the
//     fixture's constant text, never to the live files' current
//     spellings, so valid maintenance edits of the real files — a
//     timeout increase, a coordinated action-pin bump alongside
//     ci.yaml — leave the table green.

// workflowCandidates are the two paths the pins-stale workflow can
// occupy: staged beside the tool before the authorized move, at its
// operative filename under .github/workflows after. Holding both
// keeps the contract check valid across the move with no test edit —
// the "nothing" MOVE.md records under post-move touch-ups.
var workflowCandidates = []string{
	"workflow.yaml",
	"../../.github/workflows/pins-stale.yaml",
}

// workflowStepShape is the subset of a workflow job step the
// contract asserts: the action reference (empty for run steps), the
// run script, and the with mapping.
type workflowStepShape struct {
	Uses string         `yaml:"uses"`
	Run  string         `yaml:"run"`
	With map[string]any `yaml:"with"`
}

// workflowJobShape is the subset of a workflow job the contract
// asserts. TimeoutMinutes stays a raw any on purpose: decoding into
// an int silently coerces `20.5` and `2e1` to 20 with no error, so
// the integer-ness is asserted on the decoded scalar — a missing one
// decodes as nil and a quoted one as a string, both below the floor.
type workflowJobShape struct {
	RunsOn         string              `yaml:"runs-on"`
	TimeoutMinutes any                 `yaml:"timeout-minutes"`
	Permissions    map[string]string   `yaml:"permissions"`
	Steps          []workflowStepShape `yaml:"steps"`
}

// workflowShape is the subset of a workflow document the contract
// asserts. On maps trigger names to their raw decoded values: the
// trigger-name set is the assertion, and workflow_dispatch's value is
// inspected for inputs (a bare `workflow_dispatch:` decodes as nil —
// present, no inputs).
type workflowShape struct {
	Name        string                      `yaml:"name"`
	On          map[string]any              `yaml:"on"`
	Permissions map[string]string           `yaml:"permissions"`
	Jobs        map[string]workflowJobShape `yaml:"jobs"`
}

// ciFacts is the contract's ci.yaml side: the action pins the
// pins-stale workflow must reuse byte-for-byte (trimmed uses: lines,
// version comment included) and the schedule minutes it must never
// share, parsed to numbers — `017` and `17` name the same minute,
// so spellings must not be compared as strings.
type ciFacts struct {
	checkoutPin string
	setupGoPin  string
	minutes     []int
}

// readCIFacts extracts ci.yaml's pins and schedule minutes at test
// time. A ci.yaml whose jobs carry different pins for the same
// action, no schedule, or a non-literal schedule minute is itself a
// failure: the contract would be comparing against an ambiguous
// reference.
func readCIFacts(t *testing.T) ciFacts {
	t.Helper()
	body, err := os.ReadFile("../../.github/workflows/ci.yaml")
	if err != nil {
		t.Fatalf("reading ci.yaml: %v", err)
	}
	var ci workflowShape
	if err := yaml.Unmarshal(body, &ci); err != nil {
		t.Fatalf("parsing ci.yaml: %v", err)
	}
	var facts ciFacts
	for _, cron := range scheduleCrons(ci) {
		fields := strings.Fields(cron)
		if len(fields) != 5 {
			t.Fatalf("ci.yaml's cron %q does not carry five fields", cron)
		}
		minute, err := strconv.Atoi(fields[0])
		if err != nil {
			t.Fatalf("ci.yaml's cron minute %q is not a literal integer; minute disjointness compares literal minutes", fields[0])
		}
		facts.minutes = append(facts.minutes, minute)
	}
	if len(facts.minutes) == 0 {
		t.Fatal("ci.yaml carries no schedule cron entry; the minute-disjointness invariant has nothing to compare against")
	}
	for _, line := range usesLines(string(body)) {
		var slot *string
		switch {
		case strings.HasPrefix(line, "uses: actions/checkout@"):
			slot = &facts.checkoutPin
		case strings.HasPrefix(line, "uses: actions/setup-go@"):
			slot = &facts.setupGoPin
		}
		if slot == nil {
			continue
		}
		if *slot != "" && *slot != line {
			t.Fatalf("ci.yaml carries two different pins for the same action:\n  %s\n  %s", *slot, line)
		}
		*slot = line
	}
	if facts.checkoutPin == "" || facts.setupGoPin == "" {
		t.Fatal("ci.yaml carries no actions/checkout or actions/setup-go pin to mirror")
	}
	return facts
}

// scheduleCrons collects every cron expression of a workflow's
// schedule trigger, in declaration order.
func scheduleCrons(wf workflowShape) []string {
	sched, _ := wf.On["schedule"].([]any)
	var crons []string
	for _, item := range sched {
		if m, ok := item.(map[string]any); ok {
			if cron, ok := m["cron"].(string); ok {
				crons = append(crons, cron)
			}
		}
	}
	return crons
}

// usesLines returns every line of body that declares an action
// reference (`uses:` at any indentation), trimmed and in file order.
// The trimmed line carries the repo@SHA and the version comment, so
// comparing lines compares the whole pin.
func usesLines(body string) []string {
	var lines []string
	for _, line := range strings.Split(body, "\n") {
		if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, "uses:") {
			lines = append(lines, trimmed)
		}
	}
	return lines
}

// parseLiteralInt reports whether field is one plain integer in
// [lo, hi] — the weekly-cron contract for minute, hour, and weekday:
// no `*`, no list, no range, no step — and returns the parsed
// number.
func parseLiteralInt(field string, lo, hi int) (int, bool) {
	n, err := strconv.Atoi(field)
	if err != nil || n < lo || n > hi {
		return 0, false
	}
	return n, true
}

// resolveWorkflow returns the path and bytes of the one existing
// pins-stale workflow. Both candidates existing means the authorized
// move left a copy behind: the staged copy is inert — GitHub
// schedules only .github/workflows — but it is dead text that would
// drift from the live file, and the move was to be a pure git mv.
// Neither existing means the workflow is gone and the contract is
// vacuous.
func resolveWorkflow(t *testing.T) (string, []byte) {
	t.Helper()
	var found []string
	for _, path := range workflowCandidates {
		if _, err := os.Stat(path); err == nil {
			found = append(found, path)
		} else if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("stat %s: %v", path, err)
		}
	}
	switch len(found) {
	case 1:
	case 0:
		t.Fatalf("the pins-stale workflow exists at none of %v", workflowCandidates)
	default:
		t.Fatalf("the pins-stale workflow exists at every one of %v — the authorized move must be a pure git mv, not a copy", found)
	}
	body, err := os.ReadFile(found[0])
	if err != nil {
		t.Fatalf("reading %s: %v", found[0], err)
	}
	return found[0], body
}

// checkWorkflowContract asserts the pins-stale workflow's structural
// contract against ci.yaml's facts, returning the first violation it
// finds (nil when the contract holds). It takes the workflow's bytes
// so the mutation test can feed deliberate breaks of each invariant:
// a mutation that produces no violation means the invariant is
// asserted in name only.
func checkWorkflowContract(body []byte, ci ciFacts) error {
	// Byte-level invariants, whatever the parse does.
	if strings.Contains(string(body), "secrets.") {
		return fmt.Errorf("the workflow must not reference secrets — the checks read public upstream APIs only")
	}
	if strings.Contains(string(body), "tools/check-pins") {
		return fmt.Errorf(`the workflow must not contain the string "tools/check-pins" — the job works from the repository root through make, and the authorized move must stay a pure git mv`)
	}

	var wf workflowShape
	if err := yaml.Unmarshal(body, &wf); err != nil {
		return fmt.Errorf("the workflow must parse as YAML: %v", err)
	}

	if wf.Name != "pins-stale" {
		return fmt.Errorf("name: the workflow name must be pins-stale (the target filename), got %q", wf.Name)
	}

	// Triggers: schedule + workflow_dispatch, nothing else — no
	// push, no pull_request.
	_, hasSchedule := wf.On["schedule"]
	_, hasDispatch := wf.On["workflow_dispatch"]
	if len(wf.On) != 2 || !hasSchedule || !hasDispatch {
		return fmt.Errorf("triggers: the workflow must run on schedule and workflow_dispatch only (no push, no pull_request), got %d triggers (schedule present: %v, workflow_dispatch present: %v)", len(wf.On), hasSchedule, hasDispatch)
	}
	switch dispatch := wf.On["workflow_dispatch"].(type) {
	case nil:
		// A bare `workflow_dispatch:` — present, no inputs.
	case map[string]any:
		if inputs, ok := dispatch["inputs"].(map[string]any); ok && len(inputs) > 0 {
			return fmt.Errorf("workflow_dispatch: must carry no inputs, got %d", len(inputs))
		}
	default:
		return fmt.Errorf("workflow_dispatch: must carry no inputs, got %v", dispatch)
	}

	// One weekly cron entry: a literal minute and hour (never `*`, a
	// list, or a range), `*` day-of-month and month, exactly one
	// weekday — on a minute none of ci.yaml's crons uses, so the
	// nightly and the weekly never share a slot.
	crons := scheduleCrons(wf)
	if len(crons) != 1 {
		return fmt.Errorf("schedule: exactly one cron entry, got %d", len(crons))
	}
	fields := strings.Fields(crons[0])
	if len(fields) != 5 {
		return fmt.Errorf("schedule: the cron %q must carry five space-separated fields", crons[0])
	}
	minute, hour, dom, month, dow := fields[0], fields[1], fields[2], fields[3], fields[4]
	minuteNum, ok := parseLiteralInt(minute, 0, 59)
	if !ok {
		return fmt.Errorf("schedule: the cron minute must be a literal integer 0-59, got %q", minute)
	}
	if _, ok := parseLiteralInt(hour, 0, 23); !ok {
		return fmt.Errorf("schedule: the cron hour must be a literal integer 0-23, got %q", hour)
	}
	if dom != "*" {
		return fmt.Errorf("schedule: the cron day-of-month must stay * on a weekly schedule, got %q", dom)
	}
	if month != "*" {
		return fmt.Errorf("schedule: the cron month must stay * on a weekly schedule, got %q", month)
	}
	if _, ok := parseLiteralInt(dow, 0, 7); !ok {
		return fmt.Errorf("schedule: the cron day-of-week must be exactly one literal weekday 0-7, got %q", dow)
	}
	// Compare parsed minute numbers, not spellings: `017` and `17`
	// name the same minute, so a zero-padded spelling of ci.yaml's
	// minute must not slip past the disjointness invariant.
	if slices.Contains(ci.minutes, minuteNum) {
		return fmt.Errorf("schedule: the cron minute %s collides with ci.yaml's schedule minute(s) %v — the two jobs must never share a slot", minute, ci.minutes)
	}

	// Permissions: exactly the workflow-level contents: read.
	if len(wf.Permissions) != 1 || wf.Permissions["contents"] != "read" {
		return fmt.Errorf("permissions: the workflow-level grant must be exactly contents: read, got %v", wf.Permissions)
	}

	job, hasJob := wf.Jobs["pins-stale"]
	if !hasJob || len(wf.Jobs) != 1 {
		return fmt.Errorf("jobs: the workflow must carry exactly one job named pins-stale, got %d jobs (pins-stale present: %v)", len(wf.Jobs), hasJob)
	}
	if job.RunsOn != "ubuntu-latest" {
		return fmt.Errorf("runs-on: the job must run on ubuntu-latest, got %q", job.RunsOn)
	}
	// The timeout must be an explicit integer of at least 20: the
	// decoded scalar's type is checked first, because yaml.v3 would
	// coerce `20.5` or `2e1` into an int field as 20, no error.
	timeout, isInt := job.TimeoutMinutes.(int)
	if !isInt || timeout < 20 {
		return fmt.Errorf("timeout-minutes: the job must set an explicit integer timeout of at least 20 (the tool's own run budget is 15 minutes), got %T %#v", job.TimeoutMinutes, job.TimeoutMinutes)
	}
	if len(job.Permissions) > 0 {
		return fmt.Errorf("permissions: the job must not grant its own permissions — the workflow-level contents: read is the whole grant, got %v", job.Permissions)
	}

	// Steps: checkout, setup-go, the make run — exactly three, in
	// that order, nothing else.
	if len(job.Steps) != 3 {
		return fmt.Errorf("steps: the job must carry exactly three steps (checkout, setup-go, the make run), got %d", len(job.Steps))
	}
	s := job.Steps[0]
	if !strings.HasPrefix(s.Uses, "actions/checkout@") {
		return fmt.Errorf("step 1: must be the actions/checkout step, got %q", s.Uses)
	}
	if !reflect.DeepEqual(s.With, map[string]any{"persist-credentials": false}) {
		return fmt.Errorf("step 1: the checkout must run with exactly persist-credentials: false, got %v", s.With)
	}
	if s.Run != "" {
		return fmt.Errorf("step 1: must not carry a run script, got %q", s.Run)
	}
	s = job.Steps[1]
	if !strings.HasPrefix(s.Uses, "actions/setup-go@") {
		return fmt.Errorf("step 2: must be the actions/setup-go step, got %q", s.Uses)
	}
	if !reflect.DeepEqual(s.With, map[string]any{"go-version-file": "go.mod"}) {
		return fmt.Errorf("step 2: setup-go must run with exactly go-version-file: go.mod, got %v", s.With)
	}
	if s.Run != "" {
		return fmt.Errorf("step 2: must not carry a run script, got %q", s.Run)
	}
	s = job.Steps[2]
	if s.Uses != "" {
		return fmt.Errorf("step 3: must be a run step, not an action, got %q", s.Uses)
	}
	if s.Run != "make check-pins" {
		return fmt.Errorf("step 3: the run must be exactly make check-pins, got %q", s.Run)
	}
	if len(s.With) > 0 {
		return fmt.Errorf("step 3: the run step must carry no with mapping, got %v", s.With)
	}

	// The action pins must byte-equal ci.yaml's — repo, SHA, and
	// version comment — and nothing else may run: every uses: line of
	// the workflow, trimmed, must be one of ci.yaml's two lines.
	got := usesLines(string(body))
	want := []string{ci.checkoutPin, ci.setupGoPin}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		return fmt.Errorf("action pins: every uses: line must byte-equal ci.yaml's actions/checkout and actions/setup-go pins (repo, SHA, version comment) and no other action may run, got:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}

	return nil
}

// TestPinsStaleWorkflowContract holds the staged (or, after the
// authorized move, operative) pins-stale workflow to its structural
// contract against the repository's real ci.yaml.
func TestPinsStaleWorkflowContract(t *testing.T) {
	path, body := resolveWorkflow(t)
	if err := checkWorkflowContract(body, readCIFacts(t)); err != nil {
		t.Fatalf("%s violates the pins-stale workflow contract:\n%s", path, err)
	}
}

// mutationWorkflow is the mutation table's subject: a small, fixed,
// valid pins-stale workflow in the real document's shape — the same
// names, steps, and fields the contract asserts — with placeholder
// SHA pins nothing outside this file references.
const mutationWorkflow = `name: pins-stale

on:
  schedule:
    - cron: "23 4 * * 3"
  workflow_dispatch:

permissions:
  contents: read

jobs:
  pins-stale:
    runs-on: ubuntu-latest
    timeout-minutes: 20
    steps:
      - name: Check out the repository
        uses: actions/checkout@1111111111111111111111111111111111111111 # v7.0.1
        with:
          persist-credentials: false
      - name: Set up Go
        uses: actions/setup-go@2222222222222222222222222222222222222222 # v7.1.0
        with:
          go-version-file: go.mod
      - name: Report pinned-input staleness
        run: make check-pins
`

// mutationCI is the ci.yaml side the fixture is valid against: pins
// byte-equal to the fixture's uses: lines, and a nightly minute (17)
// the fixture's weekly minute (23) does not share.
var mutationCI = ciFacts{
	checkoutPin: "uses: actions/checkout@1111111111111111111111111111111111111111 # v7.0.1",
	setupGoPin:  "uses: actions/setup-go@2222222222222222222222222222222222222222 # v7.1.0",
	minutes:     []int{17},
}

// TestPinsStaleWorkflowContractMutations proves every invariant the
// contract check asserts actually bites. Each case is a deliberate
// break of the fixture; the check must refuse it, naming the broken
// invariant. A case whose mutation leaves the fixture unchanged is
// caught too, so the table's anchors cannot rot silently.
func TestPinsStaleWorkflowContractMutations(t *testing.T) {
	if err := checkWorkflowContract([]byte(mutationWorkflow), mutationCI); err != nil {
		t.Fatalf("the mutation fixture must itself satisfy the contract:\n%s", err)
	}

	// withCron rewrites the fixture's schedule line.
	withCron := func(fields ...string) string {
		return strings.Replace(mutationWorkflow, `cron: "23 4 * * 3"`, `cron: "`+strings.Join(fields, " ")+`"`, 1)
	}

	cases := []struct {
		name   string
		mutate func() string
		want   string // a substring of the violation the break must produce
	}{
		{name: "workflow renamed", mutate: func() string {
			return strings.Replace(mutationWorkflow, "name: pins-stale", "name: pins", 1)
		}, want: "the workflow name must be pins-stale"},
		{name: "push trigger added", mutate: func() string {
			return strings.Replace(mutationWorkflow, "on:\n", "on:\n  push:\n", 1)
		}, want: "must run on schedule and workflow_dispatch only"},
		{name: "workflow_dispatch dropped", mutate: func() string {
			return strings.Replace(mutationWorkflow, "  workflow_dispatch:\n", "", 1)
		}, want: "must run on schedule and workflow_dispatch only"},
		{name: "workflow_dispatch gains an input", mutate: func() string {
			return strings.Replace(mutationWorkflow, "  workflow_dispatch:\n", "  workflow_dispatch:\n    inputs:\n      note:\n        description: probe\n", 1)
		}, want: "workflow_dispatch: must carry no inputs"},
		{name: "second cron entry", mutate: func() string {
			return strings.Replace(mutationWorkflow, `cron: "23 4 * * 3"`, `cron: "23 4 * * 3"`+"\n    - cron: \"31 5 * * 4\"", 1)
		}, want: "exactly one cron entry"},
		{name: "cron minute wildcarded", mutate: func() string {
			return withCron("*", "4", "*", "*", "3")
		}, want: "the cron minute must be a literal integer"},
		{name: "cron minute equals ci.yaml's", mutate: func() string {
			return withCron("17", "4", "*", "*", "3")
		}, want: "collides with ci.yaml's schedule minute"},
		{name: "cron minute zero-padded onto ci.yaml's", mutate: func() string {
			return withCron("017", "4", "*", "*", "3")
		}, want: "collides with ci.yaml's schedule minute"},
		{name: "cron hour wildcarded", mutate: func() string {
			return withCron("23", "*", "*", "*", "3")
		}, want: "the cron hour must be a literal integer"},
		{name: "cron day-of-month pinned", mutate: func() string {
			return withCron("23", "4", "1", "*", "3")
		}, want: "day-of-month must stay *"},
		{name: "cron month pinned", mutate: func() string {
			return withCron("23", "4", "*", "1", "3")
		}, want: "month must stay *"},
		{name: "cron weekday wildcarded (daily)", mutate: func() string {
			return withCron("23", "4", "*", "*", "*")
		}, want: "day-of-week must be exactly one literal weekday"},
		{name: "cron field dropped", mutate: func() string {
			return withCron("23", "4", "*", "3")
		}, want: "five space-separated fields"},
		{name: "timeout below the floor", mutate: func() string {
			return strings.Replace(mutationWorkflow, "timeout-minutes: 20", "timeout-minutes: 19", 1)
		}, want: "timeout of at least 20"},
		{name: "timeout dropped", mutate: func() string {
			return strings.Replace(mutationWorkflow, "    timeout-minutes: 20\n", "", 1)
		}, want: "timeout of at least 20"},
		{name: "timeout fractional", mutate: func() string {
			return strings.Replace(mutationWorkflow, "timeout-minutes: 20", "timeout-minutes: 20.5", 1)
		}, want: "timeout of at least 20"},
		{name: "permissions escalated", mutate: func() string {
			return strings.Replace(mutationWorkflow, "permissions:\n  contents: read", "permissions:\n  contents: write", 1)
		}, want: "must be exactly contents: read"},
		{name: "job-level permissions added", mutate: func() string {
			return strings.Replace(mutationWorkflow, "    runs-on: ubuntu-latest\n", "    runs-on: ubuntu-latest\n    permissions:\n      contents: read\n", 1)
		}, want: "must not grant its own permissions"},
		{name: "runner changed", mutate: func() string {
			return strings.Replace(mutationWorkflow, "runs-on: ubuntu-latest", "runs-on: ubuntu-24.04", 1)
		}, want: "must run on ubuntu-latest"},
		{name: "second job added", mutate: func() string {
			return mutationWorkflow + "  extra:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo hi\n"
		}, want: "exactly one job named pins-stale"},
		{name: "checkout pin SHA changed", mutate: func() string {
			return strings.Replace(mutationWorkflow, "1111111111111111111111111111111111111111", "1111111111111111111111111111111111111112", 1)
		}, want: "must byte-equal ci.yaml's"},
		{name: "checkout version comment changed", mutate: func() string {
			return strings.Replace(mutationWorkflow, "# v7.0.1", "# v7.0.2", 1)
		}, want: "must byte-equal ci.yaml's"},
		{name: "setup-go pin SHA changed", mutate: func() string {
			return strings.Replace(mutationWorkflow, "2222222222222222222222222222222222222222", "2222222222222222222222222222222222222223", 1)
		}, want: "must byte-equal ci.yaml's"},
		{name: "credentials persisted", mutate: func() string {
			return strings.Replace(mutationWorkflow, "persist-credentials: false", "persist-credentials: true", 1)
		}, want: "exactly persist-credentials: false"},
		{name: "go version pinned by hand", mutate: func() string {
			return strings.Replace(mutationWorkflow, "go-version-file: go.mod", "go-version: 1.99.0", 1)
		}, want: "exactly go-version-file: go.mod"},
		{name: "run step changed", mutate: func() string {
			return strings.Replace(mutationWorkflow, "run: make check-pins", "run: make test", 1)
		}, want: "the run must be exactly make check-pins"},
		{name: "extra action step added", mutate: func() string {
			return mutationWorkflow + "      - name: Lint\n        uses: golangci/golangci-lint-action@3333333333333333333333333333333333333333 # v9.3.0\n"
		}, want: "exactly three steps"},
		{name: "secret referenced", mutate: func() string {
			return mutationWorkflow + "        env:\n          TOKEN: ${{ secrets.GITHUB_TOKEN }}\n"
		}, want: "must not reference secrets"},
		{name: "staged path named in the file", mutate: func() string {
			return mutationWorkflow + "# staged at tools/check-pins/workflow.yaml\n"
		}, want: `must not contain the string "tools/check-pins"`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mutated := tc.mutate()
			if mutated == mutationWorkflow {
				t.Fatal("the mutation did not change the fixture — the table's target text drifted; update the mutation with the contract")
			}
			err := checkWorkflowContract([]byte(mutated), mutationCI)
			if err == nil {
				t.Fatal("the contract check accepted a deliberately broken workflow — the invariant is not asserted")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("the check refused the break for the wrong reason:\nwant a violation containing %q\ngot:\n%s", tc.want, err)
			}
		})
	}
}
