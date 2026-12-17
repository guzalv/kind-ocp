package integration

// No build tag: this file runs in `make test` (no Docker) and in the
// tagged suites alike. It guards the action self-test workflow —
// .github/workflows/action-self-test.yaml, the one GitHub runs — the
// same way ci_contract_test.go guards ci.yaml: a break fails lint-unit
// in seconds, not the 04:41 nightly after two full-profile clusters.
//
// Round staging: workflow files under .github are owner-session-only
// (session protection), so a round authors its self-test change at
// tools/ci/action-self-test-staging.yaml — never
// tools/ci/workflow-staging.yaml, ci.yaml's reserved slot, which
// readCIWorkflow refuses any entry at. While the staging copy exists
// it is the file this guard validates; the operative file below it
// is the pre-round content and never a silent shadow. The placement —
// a byte-identical git mv performed by the owner session — removes
// the staging copy, and the follow-up commit on the branch flips this
// guard to the placed file alone, exactly as readCIWorkflow was
// flipped for ci.yaml (docs/design/ci-sharding.md): from then on any
// entry at the staging path is a refusal naming both paths.
//
// The contract itself, fail-closed:
//   - triggers are dispatch + nightly only — pull_request and
//     pull_request_target never reach this workflow (no untrusted
//     code path), and the permission grant is exactly contents: read;
//   - one job, one pinned 30-minute budget, on ubuntu-latest — the
//     hosted-Linux proof the local gate cannot provide;
//   - the step sequence is pinned: checkout, the create action, the
//     green-path assert, the forced-failure leg (a sabotage step, a
//     continue-on-error verify whose failure is REAL, the two
//     outcome-conditioned asserts), the always() delete, and the
//     deletion assert — teardown after a mid-job failure is the
//     leg's whole point, so the conditions are pinned verbatim;
//   - continue-on-error is the real-failure mechanism on the
//     sabotage-verify step ALONE; anywhere else it masks a failure
//     the nightly must report;
//   - no upload-artifact step ever (the state root holds
//     cluster-admin kubeconfigs) and no ${{ }} inside a run: script
//     (values cross through env: mappings, never script language);
//   - every steps.<id>. reference the pinned conditions carry names
//     an id the workflow declares: GitHub evaluates a reference to a
//     missing id as null, so a renamed id silently skips the leg
//     instead of failing it;
//   - every run: script parses under bash -n, so a typo'd leg fails
//     here, not at the nightly's first dispatch.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	// selfTestStagedPath and selfTestPlacedPath are relative to this
	// package's directory: go test runs the test binary with the
	// package directory as the working directory, tagged or not.
	selfTestStagedPath = "../../tools/ci/action-self-test-staging.yaml"
	selfTestPlacedPath = "../../.github/workflows/action-self-test.yaml"

	// selfTestJobName is the one job the workflow may hold: the
	// guard's decoded step sequence hangs off it.
	selfTestJobName = "self-test"

	// selfTestTimeoutMinutes is the recorded hosted budget (the
	// nightly's own wall clock, docs/agent-worklog/
	// consumer-github-actions.md). Retuning it is a contract change
	// that moves this constant in the same commit.
	selfTestTimeoutMinutes = 30
)

// selfTestStepSpec is one pinned step of the self-test job: what the
// step must declare for name, id, uses, if:, continue-on-error, and
// with. The empty string pins absence; a nil with pins no with block
// at all. Run bodies are not pinned — the hosted run proves behavior
// — but they must parse (bash -n below) and carry no ${{ }}.
type selfTestStepSpec struct {
	name            string
	id              string
	uses            string
	ifCond          string
	continueOnError any
	with            map[string]any
}

// selfTestSteps pins the whole step sequence, order-exact. The leg's
// steps carry the conditions that make a hosted run's record itself
// the evidence: the diagnostics assert runs only on
// steps.sabotage-verify.outcome == 'failure', the fail-closed step
// only on the false-green shape, and the delete step under always() —
// after the failed step, whatever it left behind. Changing any of it
// means changing this table in the same commit, in the open.
var selfTestSteps = []selfTestStepSpec{
	{
		name: "Check out the repository",
		uses: "actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1",
		// persist-credentials: false keeps the token off the runner;
		// nothing after the checkout needs it.
		with: map[string]any{"persist-credentials": false},
	},
	{
		name: "Create the clusters",
		id:   "create",
		uses: "./.github/actions/create",
		// count 2 full profile: the cost decision the leg rides on —
		// reusing the green path's clusters costs ~2–5 runner-minutes,
		// a second job would double the nightly's creation cost.
		with: map[string]any{"count": "2", "profile": "full"},
	},
	{name: "Assert the create output"},
	{name: "Sabotage one node's master role label", id: "sabotage"},
	{
		name:            "Verify the sabotaged prefix (expected to fail)",
		id:              "sabotage-verify",
		continueOnError: true,
	},
	{
		name:   "Assert the verify-failure diagnostics",
		ifCond: "always() && steps.sabotage-verify.outcome == 'failure'",
	},
	{
		name:   "Refuse a sabotage that failed to fail verify",
		ifCond: "always() && steps.sabotage.outcome == 'success' && steps.sabotage-verify.outcome != 'failure'",
	},
	{
		name:   "Delete the clusters",
		id:     "delete",
		uses:   "./.github/actions/delete",
		ifCond: "always() && steps.create.outputs.prefix != ''",
		with: map[string]any{
			"prefix":     "${{ steps.create.outputs.prefix }}",
			"state_root": "${{ steps.create.outputs.state_root }}",
		},
	},
	{
		name:   "Assert the deletion",
		ifCond: "always() && steps.delete.outcome == 'success'",
	},
}

// selfTestStepShape is the subset of a workflow step the guard
// asserts. ContinueOnError and With stay `any`/map[string]any so a
// missing key and an explicit false, or a quoted '2' and a bare 2,
// compare as distinct values, never silently coerced.
type selfTestStepShape struct {
	Name            string         `yaml:"name"`
	ID              string         `yaml:"id"`
	Uses            string         `yaml:"uses"`
	If              string         `yaml:"if"`
	Run             string         `yaml:"run"`
	ContinueOnError any            `yaml:"continue-on-error"`
	With            map[string]any `yaml:"with"`
}

// selfTestJobShape and selfTestShape are the subsets of a workflow
// job and document the guard asserts.
type selfTestJobShape struct {
	RunsOn         string              `yaml:"runs-on"`
	TimeoutMinutes any                 `yaml:"timeout-minutes"`
	Steps          []selfTestStepShape `yaml:"steps"`
}

type selfTestShape struct {
	On          map[string]any              `yaml:"on"`
	Permissions map[string]string           `yaml:"permissions"`
	Jobs        map[string]selfTestJobShape `yaml:"jobs"`
}

// selfTestIDRef matches the steps.<id>. references a pinned condition
// or with value may carry.
var selfTestIDRef = regexp.MustCompile(`steps\.([A-Za-z0-9_-]+)\.`)

// readSelfTestWorkflow returns the self-test workflow bytes the guard
// validates: the staged copy while it exists — .github is protected,
// so a round authors its change at the staging path and the operative
// file below it stays the pre-round content — else the placed file.
// Neither is an error naming both paths: the guard must never pass
// vacuously on a missing workflow. The staged body is returned in
// preference to the placed one, never merged with it. (The placement
// commit flips this to the placed file alone, refusing any staging
// entry, as readCIWorkflow does for ci.yaml.)
func readSelfTestWorkflow(staged, placed string) ([]byte, error) {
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
	return nil, fmt.Errorf("no self-test workflow to guard: neither the staged %s nor the placed %s exists — one of them must", staged, placed)
}

// bashSyntaxError parses one run: script through `bash -n` and
// returns "" when it parses. A missing bash is reported as an error —
// fail closed, the stance requireMake takes for the Makefile
// expansion: a run that skipped the check would be a green pass that
// proved nothing.
func bashSyntaxError(script string) string {
	cmd := exec.Command("bash", "-n")
	cmd.Stdin = strings.NewReader(script)
	err := cmd.Run()
	if err == nil {
		return ""
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return "does not parse under bash -n — a typo'd step script must fail here, not at the nightly's first dispatch"
	}
	return fmt.Sprintf("could not run bash -n: %v", err)
}

// checkSelfTestContract asserts the whole contract and returns every
// violation it finds. It takes the workflow's bytes so the mutation
// test can feed deliberate breaks; the real-files test passes the
// staged copy readSelfTestWorkflow resolves.
func checkSelfTestContract(body string) []string {
	var violations []string
	addf := func(format string, args ...any) {
		violations = append(violations, fmt.Sprintf(format, args...))
	}

	// Merge keys are refused on the raw text, before the decode:
	// yaml.v3 accepts `<<:` (and folds the mapping) while GitHub's
	// workflow parser rejects it — without this the guard could stay
	// green on a workflow GitHub cannot run.
	if strings.Contains(body, "<<:") {
		addf("action-self-test.yaml carries a YAML merge key (`<<:`) — GitHub's workflow parser rejects merge keys while yaml.v3 accepts them; inline the mapping")
	}

	var wf selfTestShape
	if err := yaml.Unmarshal([]byte(body), &wf); err != nil {
		return append(violations, fmt.Sprintf("action-self-test.yaml must parse as YAML: %v", err))
	}

	// Triggers: dispatch + nightly only. pull_request and
	// pull_request_target would hand untrusted code a workflow that
	// holds cluster-admin kubeconfigs in its state root. Key presence
	// is the test — `workflow_dispatch:` decodes with a nil value.
	_, hasDispatch := wf.On["workflow_dispatch"]
	_, hasSchedule := wf.On["schedule"]
	if len(wf.On) != 2 || !hasDispatch || !hasSchedule {
		addf("action-self-test.yaml triggers: exactly workflow_dispatch and schedule must be declared (dispatch + nightly; the triggers are a standing decision), got %d keys", len(wf.On))
	}
	for _, banned := range []string{"pull_request", "pull_request_target"} {
		if _, ok := wf.On[banned]; ok {
			addf("action-self-test.yaml triggers: %s is banned — dispatch and schedule only, so no untrusted code path reaches this workflow", banned)
		}
	}

	if len(wf.Permissions) != 1 || wf.Permissions["contents"] != "read" {
		addf("action-self-test.yaml permissions: the workflow-level grant must be exactly contents: read, got %v", wf.Permissions)
	}

	if len(wf.Jobs) != 1 {
		var names []string
		for name := range wf.Jobs {
			names = append(names, name)
		}
		sort.Strings(names)
		addf("action-self-test.yaml must hold exactly one job, %s — got %d: %v", selfTestJobName, len(wf.Jobs), names)
	}
	job, ok := wf.Jobs[selfTestJobName]
	if !ok {
		addf("action-self-test.yaml: job %s is missing — the self-test must stay wired into the workflow", selfTestJobName)
		return violations
	}
	if job.RunsOn != "ubuntu-latest" {
		addf("job %s: runs-on must be exactly ubuntu-latest — the hosted-Linux proof the local gate cannot provide — got %q", selfTestJobName, job.RunsOn)
	}
	timeout, isInt := job.TimeoutMinutes.(int)
	if !isInt || timeout != selfTestTimeoutMinutes {
		addf("job %s: timeout-minutes must be exactly %d (the recorded hosted budget), got %T %v — retuning it is a contract change that moves this guard", selfTestJobName, selfTestTimeoutMinutes, job.TimeoutMinutes, job.TimeoutMinutes)
	}

	// The pinned step sequence, order-exact.
	if len(job.Steps) > len(selfTestSteps) {
		addf("job %s: the workflow carries %d steps beyond the pinned %d — a step the guard does not pin (an artifact upload? an extra action?) is a contract change that must move selfTestSteps in the same commit", selfTestJobName, len(job.Steps), len(selfTestSteps))
	}
	specByName := map[string]selfTestStepSpec{}
	for _, spec := range selfTestSteps {
		specByName[spec.name] = spec
	}
	declaredIDs := map[string]bool{}
	for _, s := range job.Steps {
		if s.ID != "" {
			declaredIDs[s.ID] = true
		}
	}
	for i, spec := range selfTestSteps {
		if i >= len(job.Steps) {
			addf("job %s: pinned step %d (%s) is missing — the sequence ends early; the failure leg cannot silently vanish", selfTestJobName, i+1, spec.name)
			break
		}
		got := job.Steps[i]
		var diffs []string
		if got.Name != spec.name {
			diffs = append(diffs, fmt.Sprintf("name %q, want %q", got.Name, spec.name))
		}
		if got.ID != spec.id {
			diffs = append(diffs, fmt.Sprintf("id %q, want %q", got.ID, spec.id))
		}
		if got.Uses != spec.uses {
			diffs = append(diffs, fmt.Sprintf("uses %q, want %q", got.Uses, spec.uses))
		}
		if got.If != spec.ifCond {
			diffs = append(diffs, fmt.Sprintf("if %q, want %q", got.If, spec.ifCond))
		}
		if !reflect.DeepEqual(got.ContinueOnError, spec.continueOnError) {
			diffs = append(diffs, fmt.Sprintf("continue-on-error %v, want %v", got.ContinueOnError, spec.continueOnError))
		}
		if !reflect.DeepEqual(got.With, spec.with) {
			diffs = append(diffs, fmt.Sprintf("with %v, want %v", got.With, spec.with))
		}
		if len(diffs) > 0 {
			addf("job %s: step %d breaks the pinned step shape: %s — change selfTestSteps in the same commit", selfTestJobName, i+1, strings.Join(diffs, "; "))
		}
	}

	// continue-on-error is the real-failure mechanism on ONE step:
	// anywhere else it masks a failure the nightly must report (a
	// dead `false` today is a masked failure one edit away).
	for i, s := range job.Steps {
		if s.ContinueOnError == nil {
			continue
		}
		spec, known := specByName[s.Name]
		if !known || spec.continueOnError == nil {
			addf("job %s: step %d (%s) carries continue-on-error — only the sabotage-verify step may mask a failure; the outcome assert steps must redden the job", selfTestJobName, i+1, s.Name)
		}
	}

	for i, s := range job.Steps {
		if strings.Contains(s.Uses, "upload-artifact") {
			addf("job %s: step %d (%s) uses %s — nothing may upload artifacts: the state root holds cluster-admin kubeconfigs", selfTestJobName, i+1, s.Name, s.Uses)
		}
		if strings.Contains(s.Run, "${{") {
			addf("job %s: step %d (%s) carries a ${{ }} expression inside a run: script — values cross through env: mappings, never script language", selfTestJobName, i+1, s.Name)
		}
		if s.Run != "" {
			if errText := bashSyntaxError(s.Run); errText != "" {
				addf("job %s: step %d (%s): the run script %s", selfTestJobName, i+1, s.Name, errText)
			}
		}
	}

	// Every steps.<id>. reference the pinned conditions and with
	// values carry must name a declared id: GitHub evaluates a
	// reference to a missing id as null, so a renamed id silently
	// skips the condition (null == 'failure' is false) instead of
	// failing the job.
	refs := map[string]bool{}
	for _, spec := range selfTestSteps {
		texts := []string{spec.ifCond}
		for _, v := range spec.with {
			if s, ok := v.(string); ok {
				texts = append(texts, s)
			}
		}
		for _, text := range texts {
			for _, m := range selfTestIDRef.FindAllStringSubmatch(text, -1) {
				refs[m[1]] = true
			}
		}
	}
	var unknown []string
	for id := range refs {
		if !declaredIDs[id] {
			unknown = append(unknown, id)
		}
	}
	sort.Strings(unknown)
	for _, id := range unknown {
		addf("the pinned conditions reference steps.%s, but no step in the workflow declares that id — a renamed id makes GitHub evaluate the reference as null, so the condition silently skips instead of failing", id)
	}

	return violations
}

// TestSelfTestContractHolds pins the self-test workflow — the staged
// copy readSelfTestWorkflow resolves while one exists, the placed
// file after the placement — to the failure-cleanup contract.
func TestSelfTestContractHolds(t *testing.T) {
	body, err := readSelfTestWorkflow(selfTestStagedPath, selfTestPlacedPath)
	if err != nil {
		t.Fatal(err)
	}
	if violations := checkSelfTestContract(string(body)); len(violations) > 0 {
		t.Errorf("the action self-test contract is violated:\n  %s", strings.Join(violations, "\n  "))
	}
}

// TestSelfTestResolutionPaths pins the staged-wins resolution against
// temp directories instead of the repository's real files: with both
// present (the round state — the operative file is protected, the
// staged copy is the change) the staged body serves, staged alone
// serves, placed alone serves once the staging copy is gone, and
// neither present fails naming both paths — never a vacuous pass.
// The placement commit flips these semantics; that flip rewrites
// this test the way readCIWorkflow's flip rewrote its paths test.
func TestSelfTestResolutionPaths(t *testing.T) {
	dir := t.TempDir()
	staged := filepath.Join(dir, "action-self-test-staging.yaml")
	placed := filepath.Join(dir, "action-self-test.yaml")

	mustServe := func(state, want string) {
		t.Helper()
		body, err := readSelfTestWorkflow(staged, placed)
		if err != nil || string(body) != want {
			t.Fatalf("%s: the resolution must serve %q: body=%q err=%v", state, want, body, err)
		}
	}

	if err := os.WriteFile(staged, []byte("staged body\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(placed, []byte("placed body\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustServe("with both the staged copy and the placed workflow (the round state)", "staged body\n")

	if err := os.Remove(placed); err != nil {
		t.Fatal(err)
	}
	mustServe("with the staged copy alone", "staged body\n")

	if err := os.Remove(staged); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(placed, []byte("placed body\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustServe("with the placed workflow alone (the placed state)", "placed body\n")

	if err := os.Remove(placed); err != nil {
		t.Fatal(err)
	}
	body, err := readSelfTestWorkflow(staged, placed)
	if err == nil {
		t.Fatalf("with neither file: the resolution served a body — it must refuse: body=%q", body)
	}
	if len(body) != 0 {
		t.Errorf("with neither file: a refusal must return no body: body=%q", body)
	}
	for _, path := range []string{staged, placed} {
		if !strings.Contains(err.Error(), path) {
			t.Errorf("with neither file: the refusal must name %s: %v", path, err)
		}
	}
}

// selfTestFixture is the smallest workflow in the real file's pinned
// shape: the same steps, conditions, and wiring, with the run bodies
// cut to a stub (the guard checks structure, not bodies — but the
// stubs still parse under bash -n). The mutation table below breaks
// it one invariant at a time and requires the check to refuse each
// break naming it.
const selfTestFixture = `name: action-self-test

on:
  workflow_dispatch:
  schedule:
    - cron: "41 4 * * *"

permissions:
  contents: read

jobs:
  self-test:
    name: action self-test (create, consume, delete)
    runs-on: ubuntu-latest
    timeout-minutes: 30
    steps:
      - name: Check out the repository
        uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1
        with:
          persist-credentials: false
      - name: Create the clusters
        id: create
        uses: ./.github/actions/create
        with:
          count: '2'
          profile: full
      - name: Assert the create output
        run: |
          set -euo pipefail
      - name: Sabotage one node's master role label
        id: sabotage
        run: |
          set -euo pipefail
      - name: Verify the sabotaged prefix (expected to fail)
        id: sabotage-verify
        continue-on-error: true
        run: |
          set -euo pipefail
      - name: Assert the verify-failure diagnostics
        if: always() && steps.sabotage-verify.outcome == 'failure'
        run: |
          set -euo pipefail
      - name: Refuse a sabotage that failed to fail verify
        if: always() && steps.sabotage.outcome == 'success' && steps.sabotage-verify.outcome != 'failure'
        run: |
          set -euo pipefail
      - name: Delete the clusters
        id: delete
        if: always() && steps.create.outputs.prefix != ''
        uses: ./.github/actions/delete
        with:
          prefix: ${{ steps.create.outputs.prefix }}
          state_root: ${{ steps.create.outputs.state_root }}
      - name: Assert the deletion
        if: always() && steps.delete.outcome == 'success'
        run: |
          set -euo pipefail
`

// TestSelfTestContractMutations proves every invariant the contract
// check asserts actually bites: each case is a deliberate break of
// the fixture and the check must refuse it naming the broken
// invariant. A case whose break leaves the fixture unchanged is
// caught too, so the table's anchors cannot rot silently.
func TestSelfTestContractMutations(t *testing.T) {
	if violations := checkSelfTestContract(selfTestFixture); len(violations) > 0 {
		t.Fatalf("the mutation fixture must itself satisfy the contract:\n  %s", strings.Join(violations, "\n  "))
	}

	cases := []struct {
		name string
		body string
		want string // a substring of some violation the break must produce
	}{
		{name: "artifact upload step appears", body: strings.Replace(selfTestFixture, "      - name: Assert the create output\n", "      - uses: actions/upload-artifact@ffff # v9\n      - name: Assert the create output\n", 1), want: "cluster-admin kubeconfigs"},
		{name: "pull_request_target trigger added", body: strings.Replace(selfTestFixture, "on:\n  workflow_dispatch:", "on:\n  pull_request_target:\n  workflow_dispatch:", 1), want: "no untrusted code path reaches this workflow"},
		{name: "pull_request trigger added", body: strings.Replace(selfTestFixture, "on:\n  workflow_dispatch:", "on:\n  pull_request:\n  workflow_dispatch:", 1), want: "no untrusted code path reaches this workflow"},
		{name: "nightly schedule dropped", body: strings.Replace(selfTestFixture, "  schedule:\n    - cron: \"41 4 * * *\"\n", "", 1), want: "exactly workflow_dispatch and schedule"},
		{name: "permissions escalated", body: strings.Replace(selfTestFixture, "contents: read", "contents: write", 1), want: "exactly contents: read"},
		{name: "continue-on-error added to the sabotage step", body: strings.Replace(selfTestFixture, "        id: sabotage\n", "        id: sabotage\n        continue-on-error: true\n", 1), want: "only the sabotage-verify step may mask a failure"},
		{name: "continue-on-error dropped from the verify step", body: strings.Replace(selfTestFixture, "        continue-on-error: true\n", "", 1), want: "breaks the pinned step shape"},
		{name: "continue-on-error: false on the verify step", body: strings.Replace(selfTestFixture, "continue-on-error: true", "continue-on-error: false", 1), want: "breaks the pinned step shape"},
		{name: "the fail-closed step's sabotage guard dropped", body: strings.Replace(selfTestFixture, "if: always() && steps.sabotage.outcome == 'success' && steps.sabotage-verify.outcome != 'failure'", "if: always() && steps.sabotage-verify.outcome != 'failure'", 1), want: "breaks the pinned step shape"},
		{name: "the diagnostics step's condition inverted", body: strings.Replace(selfTestFixture, "if: always() && steps.sabotage-verify.outcome == 'failure'", "if: always() && steps.sabotage-verify.outcome == 'success'", 1), want: "breaks the pinned step shape"},
		{name: "the verify step's id renamed without the conditions", body: strings.Replace(selfTestFixture, "id: sabotage-verify", "id: sabotage-verify-renamed", 1), want: "no step in the workflow declares that id"},
		{name: "the delete step's always() dropped", body: strings.Replace(selfTestFixture, "        if: always() && steps.create.outputs.prefix != ''\n", "", 1), want: "breaks the pinned step shape"},
		{name: "the deletion assert no longer checks the delete outcome", body: strings.Replace(selfTestFixture, "if: always() && steps.delete.outcome == 'success'", "if: always()", 1), want: "breaks the pinned step shape"},
		{name: "job timeout dropped", body: strings.Replace(selfTestFixture, "    timeout-minutes: 30\n", "", 1), want: "timeout-minutes must be exactly 30"},
		{name: "job timeout halved", body: strings.Replace(selfTestFixture, "timeout-minutes: 30", "timeout-minutes: 15", 1), want: "timeout-minutes must be exactly 30"},
		{name: "a second job appears", body: strings.Replace(selfTestFixture, "jobs:\n  self-test:", "jobs:\n  extra:\n    runs-on: ubuntu-latest\n  self-test:", 1), want: "must hold exactly one job"},
		{name: "a merge key merges into the job", body: strings.Replace(selfTestFixture, "    name: action self-test (create, consume, delete)\n", "    <<: *job-base\n    name: action self-test (create, consume, delete)\n", 1), want: "merge key"},
		{name: "${{ }} inside a run: script", body: strings.Replace(selfTestFixture, "      - name: Assert the create output\n        run: |\n          set -euo pipefail\n", "      - name: Assert the create output\n        run: |\n          echo \"${{ steps.create.outputs.clusters }}\"\n", 1), want: "inside a run: script"},
		{name: "a run step carries a bash syntax error", body: strings.Replace(selfTestFixture, "      - name: Assert the deletion\n        if: always() && steps.delete.outcome == 'success'\n        run: |\n          set -euo pipefail\n", "      - name: Assert the deletion\n        if: always() && steps.delete.outcome == 'success'\n        run: |\n          if [ -n \"unclosed\n", 1), want: "does not parse under bash -n"},
		{name: "checkout keeps its token on the runner", body: strings.Replace(selfTestFixture, "persist-credentials: false", "persist-credentials: true", 1), want: "breaks the pinned step shape"},
		{name: "create count dropped to one cluster", body: strings.Replace(selfTestFixture, "count: '2'", "count: '1'", 1), want: "breaks the pinned step shape"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.body == selfTestFixture {
				t.Fatal("the mutation did not change the fixture — the table's target text drifted; update the mutation with the contract")
			}
			violations := checkSelfTestContract(tc.body)
			if len(violations) == 0 {
				t.Fatal("the contract check accepted a deliberately broken self-test — the invariant is not asserted")
			}
			if !strings.Contains(strings.Join(violations, "\n"), tc.want) {
				t.Fatalf("the check refused the break for the wrong reason:\nwant a violation containing %q\ngot:\n  %s", tc.want, strings.Join(violations, "\n  "))
			}
		})
	}
}
