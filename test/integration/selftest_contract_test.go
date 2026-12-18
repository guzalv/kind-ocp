package integration

// No build tag: this file runs in `make test` (no Docker) and in the
// tagged suites alike. It guards the action self-test workflow —
// .github/workflows/action-self-test.yaml, the one GitHub runs — the
// same way ci_contract_test.go guards ci.yaml: a break fails lint-unit
// in seconds, not the 04:41 nightly after two full-profile clusters.
//
// The workflow it guards is the placed file alone:
// .github/workflows/action-self-test.yaml, the one GitHub runs. The
// failure-cleanup content was authored at an unprotected staging
// path, tools/ci/action-self-test-staging.yaml — never
// tools/ci/workflow-staging.yaml, ci.yaml's reserved slot, which
// the shared readPlacedWorkflow reader refuses any entry at — until
// the owner session moved it into place with a git mv that removed
// the staging copy. A staging copy that exists — left over or
// reintroduced — is a readPlacedWorkflow refusal naming both paths:
// never a silent shadow of the file GitHub runs.
//
// The contract itself, fail-closed. One ordered projection
// (selfTestSteps) pins the step sequence — exact names, ids, action
// references, conditions, continue-on-error, and with blocks — so it
// alone rejects a renamed id, a changed condition, an extra step (an
// artifact upload, a second action), a stray continue-on-error, and a
// wrong action reference; no separate scans duplicate those cases.
// Around that projection:
//   - triggers are exactly workflow_dispatch and schedule — so
//     pull_request and pull_request_target never reach this
//     workflow — and the nightly cron itself is pinned;
//   - the permission grant is exactly the workflow-level
//     contents: read; a job-level if is banned (it can skip the
//     whole job while the workflow stays green) and so are
//     job-level continue-on-error (it lets the run pass while the
//     job is red, hiding a failed diagnostics or teardown
//     assertion) and a job-level permissions override (it replaces
//     the grant wholesale);
//   - one job, one pinned 30-minute budget, on ubuntu-latest — the
//     hosted-Linux proof the local gate cannot provide;
//   - no ${{ }} inside a run: script (values cross through env:
//     mappings, never script language);
//   - every run: script parses under bash -n, so a typo'd leg fails
//     here, not at the nightly's first dispatch.
// Three steps' actual scripts are executed, never pinned as text:
// TestSelfTestVerifyConfinement runs the sabotage-verify step against
// a stub kind-ocp — the tool's exit status must survive to the step,
// the step's own output must stay empty, and both of the tool's
// streams must land in the runner-local capture — so any shape that
// leaks unchecked tool output (a tee, a failure-time replay of the
// capture) fails the test where a fragment pin would pass.
// TestSelfTestDiagnosticsScript runs the diagnostics assert against
// synthetic logs: the evidence must bind to ONE FAIL row, and the
// capture never crosses to the step log on any branch — only fixed
// strings over the validated prefix and the known check and label
// are printed, so unrelated free-form detail (a Kubernetes API error
// quoted verbatim, carrying none of the three blocked markers) stays
// private in the file. TestSelfTestFalseGreenRefusal runs the
// fail-closed step's script and proves its exit status: a sabotage
// that fails to fail verify must redden the job, and the hosted
// proof never reaches that step. TestSelfTestLoadBalancerLegs runs
// the three LoadBalancer leg scripts against stub kubectl and curl:
// the pre-declared evidence ("ok") must gate each leg's exit status,
// the assigned address must clear a whole-value IPv4 shape check
// before any echo, and only a successful pending poll may retry — a
// failed probe is a fixed refusal, never a pending poll. Free-form
// stub content (the endpointslice JSON, a wrong answer, benign
// stderr from a failing call) never reaches the step log. The stubs
// record their argv and stdin, so the cases pin what each leg
// actually passed the tools: the cluster context, the created
// manifest (the pinned operand image, imagePullPolicy: Never, the
// capped in-pod curl at the validated address), and the probed URL.
// The legs' client image is
// cross-checked against the machine-config layer's pin: the workflow
// and internal/layers/machineconfig must carry the same OperatorImage
// reference, or a bump that forgets the workflow reddens lint-unit
// here, not a hosted ErrImageNeverPull.

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/stackrox/kind-ocp/internal/layers/machineconfig"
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

	// selfTestNightlyCron pins the schedule entry: nightly at
	// 04:41 UTC, the deliberate offset from ci.yaml's 04:17 so the
	// two never collide on a runner burst. Retuning it is a contract
	// change that moves this constant in the same commit.
	selfTestNightlyCron = "41 4 * * *"
)

// selfTestStepSpec is one pinned step of the self-test job: what the
// step must declare for name, id, uses, if:, continue-on-error, and
// with. The empty string pins absence; a nil with pins no with block
// at all. Run bodies are not pinned as text — the hosted run proves
// behavior — but they must parse (bash -n below), carry no ${{ }},
// and the sabotage-verify and diagnostics steps' scripts are
// executed against stubs (TestSelfTestVerifyConfinement,
// TestSelfTestDiagnosticsScript) because publication safety cannot
// wait for a nightly to prove it.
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
		// use_release_binary: the hosted run must also proof the
		// opt-in release-binary install path (#31), not just the
		// default source install.
		with: map[string]any{"count": "2", "profile": "full", "use_release_binary": "true"},
	},
	{name: "Assert the create output"},
	{
		name:   "Start the load balancer provider",
		uses:   "./.github/actions/start-load-balancer",
		ifCond: "steps.create.outputs.clusters_file != ''",
		// The clusters_file PATH output, never the raw clusters JSON:
		// the runner prints with: values before the action runs.
		with: map[string]any{"clusters_file": "${{ steps.create.outputs.clusters_file }}"},
	},
	{name: "Create the load-balancer probe service"},
	{name: "Reach the load balancer from the runner"},
	{name: "Reach the load balancer from a pod in the second cluster"},
	{
		name: "Stop the load balancer provider",
		uses: "./.github/actions/stop-load-balancer",
		// always(): the provider must not watch the clusters the
		// delete step tears down, and a failed leg still gets its
		// stop ahead of teardown. Stop precedes the sabotage leg,
		// so the failure leg stays providerless.
		ifCond: "always()",
	},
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
			// Matching the create step: the delete action's own
			// opt-in install path is part of what the run proofs.
			"use_release_binary": "true",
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
// job and document the guard asserts. If, ContinueOnError, and
// Permissions stay `any`/map so a job-level `if: false` or
// `continue-on-error: false` (booleans GitHub accepts and honors)
// decodes as a present value, not a decode error.
type selfTestJobShape struct {
	RunsOn          string              `yaml:"runs-on"`
	If              any                 `yaml:"if"`
	ContinueOnError any                 `yaml:"continue-on-error"`
	Permissions     map[string]string   `yaml:"permissions"`
	TimeoutMinutes  any                 `yaml:"timeout-minutes"`
	Steps           []selfTestStepShape `yaml:"steps"`
}

type selfTestShape struct {
	On          map[string]any              `yaml:"on"`
	Permissions map[string]string           `yaml:"permissions"`
	Jobs        map[string]selfTestJobShape `yaml:"jobs"`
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
// placed workflow readPlacedWorkflow resolves.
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

	// Triggers: exactly workflow_dispatch and schedule — key presence
	// is the dispatch test, `workflow_dispatch:` decodes with a nil
	// value — so pull_request and pull_request_target can never reach
	// this workflow. The nightly entry is pinned too: exactly one
	// schedule, exactly the 04:41 cron.
	_, hasDispatch := wf.On["workflow_dispatch"]
	sched, hasSchedule := wf.On["schedule"]
	if len(wf.On) != 2 || !hasDispatch || !hasSchedule {
		addf("action-self-test.yaml triggers: exactly workflow_dispatch and schedule must be declared (dispatch + nightly; pull_request and pull_request_target must never reach this workflow), got %d keys", len(wf.On))
	}
	if hasSchedule {
		entries, ok := sched.([]any)
		if !ok || len(entries) != 1 {
			addf("action-self-test.yaml triggers: the schedule must hold exactly one entry, got %T", sched)
		} else if entry, ok := entries[0].(map[string]any); !ok || entry["cron"] != selfTestNightlyCron {
			addf("action-self-test.yaml triggers: the nightly cron must stay %q (the deliberate offset from ci.yaml's 04:17), got %v", selfTestNightlyCron, entries[0])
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
	// The job is pinned to RUN, unconditionally: a job-level if can
	// skip the whole self-test while the workflow stays green (GitHub
	// records a skipped job, not a red one), a job-level
	// continue-on-error lets the run pass when the job itself fails
	// (hiding a failed diagnostics or teardown assertion), and a
	// job-level permissions override replaces the workflow-level
	// grant wholesale — each silently voids the checks above.
	if job.If != nil {
		addf("job %s: a job-level if is banned — it can skip the whole self-test while the workflow stays green; the job must run on every dispatch and nightly, got %v", selfTestJobName, job.If)
	}
	if job.ContinueOnError != nil {
		addf("job %s: a job-level continue-on-error is banned — it lets the workflow run pass when the self-test job fails, hiding a failed diagnostics or teardown assertion, got %v", selfTestJobName, job.ContinueOnError)
	}
	if job.Permissions != nil {
		addf("job %s: a job-level permissions override is banned — it replaces the workflow-level contents: read wholesale, got %v", selfTestJobName, job.Permissions)
	}
	if job.RunsOn != "ubuntu-latest" {
		addf("job %s: runs-on must be exactly ubuntu-latest — the hosted-Linux proof the local gate cannot provide — got %q", selfTestJobName, job.RunsOn)
	}
	timeout, isInt := job.TimeoutMinutes.(int)
	if !isInt || timeout != selfTestTimeoutMinutes {
		addf("job %s: timeout-minutes must be exactly %d (the recorded hosted budget), got %T %v — retuning it is a contract change that moves this guard", selfTestJobName, selfTestTimeoutMinutes, job.TimeoutMinutes, job.TimeoutMinutes)
	}

	// The pinned step sequence, order-exact. This one projection
	// rejects an extra step, a renamed id, a changed condition, an
	// unknown action reference, and a stray continue-on-error;
	// no separate scans duplicate those cases.
	if len(job.Steps) > len(selfTestSteps) {
		addf("job %s: the workflow carries %d steps beyond the pinned %d — a step the guard does not pin (an artifact upload? an extra action?) is a contract change that must move selfTestSteps in the same commit", selfTestJobName, len(job.Steps), len(selfTestSteps))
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

	// The cross-cluster leg's client pod runs the machine-config
	// layer's pinned operand image (the layer pulls it into every
	// full-profile cluster, so imagePullPolicy: Never fails loudly
	// if that pull ever stops): the manifest's image line and the
	// layer's pin must carry the same bytes, not merely the same
	// digest somewhere in the file.
	if !strings.Contains(body, "image: "+machineconfig.OperatorImage+"\n") {
		addf("action-self-test.yaml: the cross-cluster leg must run the machine-config layer's pinned operand image %s — the image the layer already pulls into every full-profile cluster; a machine-config pin bump must move the workflow's reference in the same commit", machineconfig.OperatorImage)
	}

	// Run bodies otherwise stay unpinned as text (the hosted run
	// proves behavior; TestSelfTestVerifyConfinement and
	// TestSelfTestDiagnosticsScript execute the verify and
	// diagnostics steps' own scripts), but they must not carry ${{ }}
	// (values cross through env: mappings, never script language)
	// and must parse under bash -n.
	for i, s := range job.Steps {
		if strings.Contains(s.Run, "${{") {
			addf("job %s: step %d (%s) carries a ${{ }} expression inside a run: script — values cross through env: mappings, never script language", selfTestJobName, i+1, s.Name)
		}
		if s.Run != "" {
			if errText := bashSyntaxError(s.Run); errText != "" {
				addf("job %s: step %d (%s): the run script %s", selfTestJobName, i+1, s.Name, errText)
			}
		}
	}

	return violations
}

// TestSelfTestContractHolds pins the self-test workflow — the placed
// file readPlacedWorkflow resolves — to the failure-cleanup
// contract.
func TestSelfTestContractHolds(t *testing.T) {
	body, err := readPlacedWorkflow(selfTestStagedPath, selfTestPlacedPath)
	if err != nil {
		t.Fatal(err)
	}
	if violations := checkSelfTestContract(string(body)); len(violations) > 0 {
		t.Errorf("the action self-test contract is violated:\n  %s", strings.Join(violations, "\n  "))
	}
}

// TestSelfTestContractMutations proves every invariant the contract
// check asserts actually bites: each case is a deliberate break of
// the workflow readPlacedWorkflow serves — the real file, not a
// fixture, so the mutations cannot drift from what they guard — and
// the check must refuse it naming the broken invariant. A case whose
// anchors no longer match the file is caught too, so the table's
// anchors cannot rot silently.
func TestSelfTestContractMutations(t *testing.T) {
	body, err := readPlacedWorkflow(selfTestStagedPath, selfTestPlacedPath)
	if err != nil {
		t.Fatal(err)
	}
	baseline := string(body)
	if violations := checkSelfTestContract(baseline); len(violations) > 0 {
		t.Fatalf("the workflow the mutations break must itself satisfy the contract:\n  %s", strings.Join(violations, "\n  "))
	}

	// The stop-after-delete mutation relocates one whole step block
	// past five others, so its from/to are cut from the baseline at
	// runtime instead of embedded: the block boundaries are the step
	// headers the ordered projection pins, and a moved or renamed
	// header fails the ordering check below instead of silently
	// mutating something else.
	const (
		stopHeader     = "      - name: Stop the load balancer provider\n"
		sabotageHeader = "      - name: Sabotage one node's master role label\n"
		deleteHeader   = "      - name: Delete the clusters\n"
		deletionHeader = "      - name: Assert the deletion\n"
	)
	stopStart := strings.Index(baseline, stopHeader)
	sabotageStart := strings.Index(baseline, sabotageHeader)
	deleteStart := strings.Index(baseline, deleteHeader)
	deletionStart := strings.Index(baseline, deletionHeader)
	if stopStart < 0 || sabotageStart < 0 || deleteStart < 0 || deletionStart < 0 ||
		stopStart >= sabotageStart || sabotageStart >= deleteStart || deleteStart >= deletionStart {
		t.Fatal("the mutation anchors no longer match the workflow: the stop/sabotage/delete step headers moved — update the mutation with the contract")
	}
	stopBlock := baseline[stopStart:sabotageStart]
	failureAndDelete := baseline[sabotageStart:deletionStart]
	stopAfterDelete := failureAndDelete + stopBlock

	cases := []struct {
		name string
		from string
		to   string
		want string // a substring of some violation the break must produce
	}{
		{name: "an artifact upload step appears", from: "      - name: Assert the create output\n", to: "      - uses: actions/upload-artifact@0000000000000000000000000000000000000000 # v9\n      - name: Assert the create output\n", want: "beyond the pinned"},
		{name: "pull_request_target trigger added", from: "on:\n  workflow_dispatch:", to: "on:\n  pull_request_target:\n  workflow_dispatch:", want: "exactly workflow_dispatch and schedule must be declared"},
		{name: "pull_request trigger added", from: "on:\n  workflow_dispatch:", to: "on:\n  pull_request:\n  workflow_dispatch:", want: "exactly workflow_dispatch and schedule must be declared"},
		{name: "nightly schedule dropped", from: "  schedule:\n    # Nightly at 04:41 UTC: a quiet, arbitrary minute offset from\n    # ci.yaml's 04:17 so the two never collide on a runner burst.\n    - cron: \"41 4 * * *\"\n", to: "", want: "exactly workflow_dispatch and schedule must be declared"},
		{name: "nightly cron retuned to weekly", from: "- cron: \"41 4 * * *\"", to: "- cron: \"41 4 * * 1\"", want: "the nightly cron must stay"},
		{name: "workflow permissions escalated", from: "permissions:\n  contents: read\n", to: "permissions:\n  contents: write\n", want: "exactly contents: read"},
		{name: "job-level permissions override appears", from: "    timeout-minutes: 30\n", to: "    timeout-minutes: 30\n    permissions:\n      contents: write\n", want: "job-level permissions override is banned"},
		{name: "job-level if skips the job", from: "    timeout-minutes: 30\n", to: "    timeout-minutes: 30\n    if: false\n", want: "job-level if is banned"},
		{name: "job-level continue-on-error greens a failed job", from: "    timeout-minutes: 30\n", to: "    timeout-minutes: 30\n    continue-on-error: true\n", want: "job-level continue-on-error is banned"},
		{name: "continue-on-error added to the sabotage step", from: "        id: sabotage\n", to: "        id: sabotage\n        continue-on-error: true\n", want: "breaks the pinned step shape"},
		{name: "continue-on-error dropped from the verify step", from: "        continue-on-error: true\n", to: "", want: "breaks the pinned step shape"},
		{name: "continue-on-error: false on the verify step", from: "continue-on-error: true", to: "continue-on-error: false", want: "breaks the pinned step shape"},
		{name: "the fail-closed step's sabotage guard dropped", from: "if: always() && steps.sabotage.outcome == 'success' && steps.sabotage-verify.outcome != 'failure'", to: "if: always() && steps.sabotage-verify.outcome != 'failure'", want: "breaks the pinned step shape"},
		{name: "the diagnostics step's condition inverted", from: "if: always() && steps.sabotage-verify.outcome == 'failure'", to: "if: always() && steps.sabotage-verify.outcome == 'success'", want: "breaks the pinned step shape"},
		{name: "the verify step's id renamed", from: "id: sabotage-verify", to: "id: sabotage-verify-renamed", want: "breaks the pinned step shape"},
		{name: "the delete step's always() dropped", from: "        if: always() && steps.create.outputs.prefix != ''\n", to: "", want: "breaks the pinned step shape"},
		{name: "the deletion assert no longer checks the delete outcome", from: "if: always() && steps.delete.outcome == 'success'", to: "if: always()", want: "breaks the pinned step shape"},
		{name: "job timeout dropped", from: "    timeout-minutes: 30\n", to: "", want: "timeout-minutes must be exactly 30"},
		{name: "job timeout halved", from: "timeout-minutes: 30", to: "timeout-minutes: 15", want: "timeout-minutes must be exactly 30"},
		{name: "a second job appears", from: "jobs:\n  self-test:", to: "jobs:\n  extra:\n    runs-on: ubuntu-latest\n  self-test:", want: "must hold exactly one job"},
		{name: "a merge key merges into the job", from: "    name: action self-test (create, consume, delete)\n", to: "    <<: *job-base\n    name: action self-test (create, consume, delete)\n", want: "merge key"},
		{name: "${{ }} inside a run: script", from: "        run: |\n          set -euo pipefail\n          CLUSTERS=\"$(<\"$CLUSTERS_FILE\")\"\n          # The output parses as JSON and carries exactly two clusters.\n", to: "        run: |\n          echo \"${{ steps.create.outputs.clusters }}\"\n          set -euo pipefail\n          CLUSTERS=\"$(<\"$CLUSTERS_FILE\")\"\n          # The output parses as JSON and carries exactly two clusters.\n", want: "inside a run: script"},
		{name: "a run step carries a bash syntax error", from: "          # No <prefix>-* containers remain. The listing is captured", to: "          if [ -n \"unclosed", want: "does not parse under bash -n"},
		{name: "checkout keeps its token on the runner", from: "persist-credentials: false", to: "persist-credentials: true", want: "breaks the pinned step shape"},
		{name: "create count dropped to one cluster", from: "          count: '2'", to: "          count: '1'", want: "breaks the pinned step shape"},
		{name: "the stop step's always() dropped", from: "        if: always()\n", to: "", want: "breaks the pinned step shape"},
		{
			name: "the stop step moved after the delete step",
			from: stopBlock + failureAndDelete,
			to:   stopAfterDelete,
			want: "breaks the pinned step shape",
		},
		{name: "the start step's with block wired to the raw clusters JSON", from: "clusters_file: ${{ steps.create.outputs.clusters_file }}", to: "clusters_file: ${{ steps.create.outputs.clusters }}", want: "breaks the pinned step shape"},
		{name: "the start step's clusters_file input dropped", from: "          clusters_file: ${{ steps.create.outputs.clusters_file }}\n", to: "", want: "breaks the pinned step shape"},
		{name: "${{ }} inside a load-balancer leg's run script", from: "          # The probe's backend is the first cluster's own apiserver:\n", to: "          echo \"${{ steps.create.outputs.clusters }}\"\n          # The probe's backend is the first cluster's own apiserver:\n", want: "inside a run: script"},
		{name: "a load-balancer leg's run script carries a bash syntax error", from: "          echo \"the probe service carries a ready endpoint behind the first cluster's apiserver\"\n", to: "          if [ -n \"unclosed", want: "does not parse under bash -n"},
		{name: "the cross-cluster leg's client image drifted from the machine-config pin", from: machineconfig.OperatorImage, to: "quay.io/okd/scos-content@sha256:0000000000000000000000000000000000000000000000000000000000000000", want: "the machine-config layer's pinned operand image"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mutated := strings.Replace(baseline, tc.from, tc.to, 1)
			if mutated == baseline {
				t.Fatalf("the mutation did not change the workflow — the anchor %q no longer matches the file; update the mutation with the contract", tc.from)
			}
			violations := checkSelfTestContract(mutated)
			if len(violations) == 0 {
				t.Fatal("the contract check accepted a deliberately broken self-test — the invariant is not asserted")
			}
			if !strings.Contains(strings.Join(violations, "\n"), tc.want) {
				t.Fatalf("the check refused the break for the wrong reason:\nwant a violation containing %q\ngot:\n  %s", tc.want, strings.Join(violations, "\n  "))
			}
		})
	}
}

// selfTestStepRun returns the run: script of the named step in the
// workflow body readPlacedWorkflow serves, decoded through the
// same projection the contract check uses (selfTestShape) — never a
// second, drifting one.
func selfTestStepRun(t *testing.T, body []byte, stepName string) string {
	t.Helper()
	var wf selfTestShape
	if err := yaml.Unmarshal(body, &wf); err != nil {
		t.Fatalf("the self-test workflow must parse as YAML: %v", err)
	}
	job, ok := wf.Jobs[selfTestJobName]
	if !ok {
		t.Fatalf("job %s is missing from the workflow", selfTestJobName)
	}
	for _, s := range job.Steps {
		if s.Name != stepName {
			continue
		}
		if s.Run == "" {
			t.Fatalf("step %q carries no run: script — the pinned step table and this test must move together", stepName)
		}
		return s.Run
	}
	t.Fatalf("step %q is missing from the workflow — the pinned step table and this test must move together", stepName)
	return ""
}

// TestSelfTestVerifyConfinement executes the sabotage-verify step's
// real script with a stub kind-ocp on PATH, so the step's
// publication posture is proven behaviorally, not pinned as text:
// the stub's distinctive failure must leave the step's own exit
// status intact (GitHub records it as the failed step outcome), the
// step's combined output empty (nothing the tool printed reaches a
// log), and both of the stub's output streams in the runner-local
// capture the diagnostics step checks before publishing anything
// from it. A script that tees, replays the capture on failure,
// redirects one stream only, or masks the exit status fails one of
// the three asserts — a fragment pin would accept the first two.
// The verify and diagnostics steps stay separate steps: GitHub must
// record the failed step outcome before the diagnostics step reads
// it, and only the real two-step shape proves that.
func TestSelfTestVerifyConfinement(t *testing.T) {
	body, err := readPlacedWorkflow(selfTestStagedPath, selfTestPlacedPath)
	if err != nil {
		t.Fatal(err)
	}
	script := selfTestStepRun(t, body, "Verify the sabotaged prefix (expected to fail)")

	const (
		stubStdout = "stub-verify-stdout-row"
		stubStderr = "stub-verify-stderr-row"
		stubStatus = 37 // distinctive: neither 0 nor 1, so a wrapper's exit cannot pass for the tool's
	)
	dir := t.TempDir()
	stubDir := filepath.Join(dir, "stub-bin")
	if err := os.Mkdir(stubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stub := fmt.Sprintf("#!/bin/sh\necho %s\necho %s >&2\nexit %d\n", stubStdout, stubStderr, stubStatus)
	if err := os.WriteFile(filepath.Join(stubDir, "kind-ocp"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}

	// The step's env: PREFIX and STATE_ROOT satisfy the script's
	// set -u; RUNNER_TEMP names the capture directory; PATH puts the
	// stub kind-ocp ahead of any real one.
	var env []string
	for _, kv := range os.Environ() {
		switch {
		case strings.HasPrefix(kv, "PATH="), strings.HasPrefix(kv, "PREFIX="), strings.HasPrefix(kv, "RUNNER_TEMP="), strings.HasPrefix(kv, "STATE_ROOT="):
		default:
			env = append(env, kv)
		}
	}
	env = append(env,
		"PATH="+stubDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"PREFIX=st3",
		"STATE_ROOT="+dir,
		"RUNNER_TEMP="+dir,
	)
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = env
	out, err := cmd.CombinedOutput()

	// The step fails with the tool's own exit status.
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != stubStatus {
		t.Errorf("the step must fail with the stub's own exit status %d (GitHub records it as the failed step outcome), err=%v, output:\n%s", stubStatus, err, out)
	}
	// Nothing from the tool reaches the step log.
	if len(out) != 0 {
		t.Errorf("the step log must stay empty — the tool's output is published before the diagnostics step has checked it; output:\n%s", out)
	}
	// Both output streams land in the runner-local capture.
	capture, err := os.ReadFile(filepath.Join(dir, "sabotage-verify.log"))
	if err != nil {
		t.Fatalf("reading the capture the diagnostics step checks: %v", err)
	}
	for _, want := range []string{stubStdout, stubStderr} {
		if !strings.Contains(string(capture), want) {
			t.Errorf("the capture must hold %q (both of the tool's streams land in the file the diagnostics step checks); capture:\n%s", want, capture)
		}
	}
}

// TestSelfTestDiagnosticsScript runs the diagnostics step's actual
// script — extracted from the workflow readPlacedWorkflow serves —
// against synthetic verify logs, so the publication contract is
// proven, not just pinned:
//   - the evidence binds to ONE FAIL row: the sabotaged cluster, the
//     layer:node-labels check, the FAIL status, and the missing
//     master label on the same row — a FAIL row for the cluster with
//     any other detail, or the missing-label text on another
//     cluster's row, must not satisfy the assert (a split match);
//   - the capture never crosses to the step's log on ANY branch:
//     every line the script prints is a fixed string over the
//     validated prefix and the known check and label, so unrelated
//     free-form detail — a Kubernetes API error quoted verbatim,
//     carrying none of the three blocked credential markers — stays
//     in the file on the success branch and the refusal branches
//     alike; a replay of the capture (neutralized or not) or a
//     publish of the matched row fails the forbids.
func TestSelfTestDiagnosticsScript(t *testing.T) {
	body, err := readPlacedWorkflow(selfTestStagedPath, selfTestPlacedPath)
	if err != nil {
		t.Fatal(err)
	}
	script := selfTestStepRun(t, body, "Assert the verify-failure diagnostics")

	const prefix = "st3"
	// Unrelated free-form detail the synthetic logs carry beside the
	// rows: none of it holds a blocked credential marker, so only the
	// never-publish contract keeps it off the step log.
	const apiError = `Get "https://127.0.0.1:6443/api": context deadline exceeded`
	runScript := func(t *testing.T, log string) (string, error) {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "sabotage-verify.log"), []byte(log), 0o600); err != nil {
			t.Fatal(err)
		}
		var env []string
		for _, kv := range os.Environ() {
			switch {
			case strings.HasPrefix(kv, "PREFIX="), strings.HasPrefix(kv, "RUNNER_TEMP="):
			default:
				env = append(env, kv)
			}
		}
		cmd := exec.Command("bash", "-c", script)
		cmd.Env = append(env, "PREFIX="+prefix, "RUNNER_TEMP="+dir)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	cases := []struct {
		name     string
		log      string
		wantFail bool
		want     string   // substrings the combined output must carry
		forbid   []string // substrings the combined output must NOT carry
	}{
		{
			name: "the sabotage bound to one FAIL row",
			log: "CLUSTER  CHECK  STATUS  DETAIL\n" +
				prefix + "-1  global:nodes-ready  PASS  1 of 1 node Ready\n" +
				prefix + "-1  layer:node-labels  FAIL  " + prefix + "-1-control-plane (node-role.kubernetes.io/master label missing)\n" +
				prefix + "-2  layer:node-labels  PASS  every node carries its role labels\n" +
				"listing nodes: " + apiError + "\n" +
				"verification failed\n",
			want: "failure diagnostics hold: one FAIL row binds cluster " + prefix + "-1",
			// The success branch prints its fixed line alone: the
			// matched row, the other rows, and the API error quoted
			// from the cluster all stay in the runner-local file —
			// none of it carries a blocked credential marker.
			forbid: []string{
				prefix + "-1-control-plane",
				prefix + "-2  layer:node-labels",
				apiError,
				"kind-ocp|", // the neutralizer never sees this step's output
			},
		},
		{
			// The old two-grep assert accepted this: a FAIL row for
			// the cluster with an unrelated detail, and the missing
			// label on ANOTHER cluster's row. One row must carry all
			// the evidence or the assert refuses — with a fixed
			// reason; the old branch replayed the whole capture
			// here, publishing the API error below unchecked.
			name: "a split match does not satisfy the assert",
			log: "CLUSTER  CHECK  STATUS  DETAIL\n" +
				prefix + "-1  layer:node-labels  FAIL  listing nodes: " + apiError + "\n" +
				prefix + "-2  layer:node-labels  FAIL  " + prefix + "-2-control-plane (node-role.kubernetes.io/master label missing)\n",
			wantFail: true,
			want:     "no FAIL row binds cluster " + prefix + "-1",
			forbid:   []string{apiError, prefix + "-2-control-plane", "kind-ocp|"},
		},
		{
			name: "credential-looking content is refused before anything is published",
			log: "CLUSTER  CHECK  STATUS  DETAIL\n" +
				prefix + "-1  layer:node-labels  FAIL  " + prefix + "-1-control-plane (node-role.kubernetes.io/master label missing)\n" +
				"client-key-data: LS0tLS1CRUdJTiBQUklWQVRFIEtFWS0tLS0tCg==\n",
			wantFail: true,
			want:     "the verify failure output carries credential-looking content",
			forbid:   []string{"LS0t", prefix + "-1  layer:node-labels", "kind-ocp|"},
		},
		{
			name:     "an empty capture is refused",
			log:      "",
			wantFail: true,
			want:     "the failed verify step left no output",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runScript(t, tc.log)
			if (err != nil) != tc.wantFail {
				t.Fatalf("exit status: wantFail=%v err=%v, output:\n%s", tc.wantFail, err, out)
			}
			for _, want := range strings.Split(tc.want, "\n") {
				if !strings.Contains(out, want) {
					t.Errorf("the output must carry %q, output:\n%s", want, out)
				}
			}
			for _, forbid := range tc.forbid {
				if strings.Contains(out, forbid) {
					t.Errorf("the output must not carry %q (checked text published unchecked?), output:\n%s", forbid, out)
				}
			}
		})
	}
}

// TestSelfTestFalseGreenRefusal executes the fail-closed step's
// script: selfTestSteps pins its condition, but the step's whole
// purpose is its exit status — a false green must redden the job —
// and no hosted run ever reaches the step (the sabotage genuinely
// fails verify), so the refusal is proven here: exit 1, with its
// fixed diagnostic and nothing else on the log.
func TestSelfTestFalseGreenRefusal(t *testing.T) {
	body, err := readPlacedWorkflow(selfTestStagedPath, selfTestPlacedPath)
	if err != nil {
		t.Fatal(err)
	}
	script := selfTestStepRun(t, body, "Refuse a sabotage that failed to fail verify")

	out, err := exec.Command("bash", "-c", script).CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 1 {
		t.Errorf("the fail-closed step must exit 1 — a false green reddens the job — err=%v, output:\n%s", err, out)
	}
	if !strings.Contains(string(out), "the failure leg proved nothing") {
		t.Errorf("the fail-closed step must say the failure leg proved nothing, output:\n%s", out)
	}
}

// TestSelfTestLoadBalancerLegs executes the three LoadBalancer leg
// scripts the step table pins — the probe service, the runner reach,
// the cross-cluster pod reach — against state-driven stub kubectl
// and curl binaries, so the legs' behavior is proven, not pinned as
// text: the pre-declared evidence ("ok") gates each leg's exit
// status, the assigned address clears a whole-value IPv4 shape
// check before any echo, and only a successful pending poll
// retries — a failed probe is a fixed refusal, never a pending
// poll. Free-form stub content never reaches the step log, and the
// stubs record their argv and stdin, so each case also pins what
// the leg actually passed the tools: the cluster context, the
// created manifest (the pinned operand image, imagePullPolicy:
// Never, the capped in-pod curl at the validated address), and the
// probed URL. The stubs read their answers from STUB_STATE files
// so every case reuses one script pair, and the timeout stub
// refuses any invocation shape but timeout -k 5s 30s COMMAND..., so
// a changed cap fails here together with the workflow.
func TestSelfTestLoadBalancerLegs(t *testing.T) {
	body, err := readPlacedWorkflow(selfTestStagedPath, selfTestPlacedPath)
	if err != nil {
		t.Fatal(err)
	}
	probeScript := selfTestStepRun(t, body, "Create the load-balancer probe service")
	runnerScript := selfTestStepRun(t, body, "Reach the load balancer from the runner")
	crossScript := selfTestStepRun(t, body, "Reach the load balancer from a pod in the second cluster")

	const prefix = "lb3"
	const stubIP = "10.1.2.3"

	stubDir := filepath.Join(t.TempDir(), "stub-bin")
	if err := os.Mkdir(stubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeStub := func(name, script string) {
		if err := os.WriteFile(filepath.Join(stubDir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeStub("timeout", `#!/bin/sh
# The legs wrap every external call as timeout -k 5s 30s COMMAND...
# (TERM at 30s, KILL at 35s); this stand-in refuses any other shape
# and runs the command unchanged.
[ "$#" -ge 4 ] && [ "$1" = "-k" ] && [ "$2" = "5s" ] && [ "$3" = "30s" ] || {
  echo "stub timeout: unexpected argv" >&2
  exit 9
}
shift 3
exec "$@"
`)
	writeStub("kubectl", `#!/bin/sh
# State-driven kubectl stand-in: every call records its argv, the
# create -f - call records its stdin (the manifest under
# assertion), and a <op>-fails state file makes that call fail with
# benign stderr — the legs must refuse with a fixed message and
# never publish it.
printf '%s\n' "$*" >>"$STUB_STATE/kubectl-argv.log"
case "$*" in
  *"-n default get endpointslice"*)
    [ ! -f "$STUB_STATE/default-get-fails" ] || { echo "stub kubectl stderr: benign free-form detail" >&2; exit 1; }
    printf '{"items":[{"endpoints":[{"addresses":["%s"]}],"ports":[{"port":%s}]}]}' "$(cat "$STUB_STATE/default-addr")" "$(cat "$STUB_STATE/default-port")"
    exit 0 ;;
  *"-n lb-traffic-probe get endpointslice"*)
    cat "$STUB_STATE/probe-slice.json"
    exit 0 ;;
  *"-n lb-traffic-probe get svc lb-probe"*)
    [ ! -f "$STUB_STATE/svc-get-fails" ] || { echo "stub kubectl stderr: benign free-form detail" >&2; exit 1; }
    n="$(cat "$STUB_STATE/svc-calls" 2>/dev/null || echo 0)"
    n=$((n + 1))
    printf '%s' "$n" >"$STUB_STATE/svc-calls"
    if [ "$n" -lt "$(cat "$STUB_STATE/svc-empty-first" 2>/dev/null || echo 0)" ]; then
      exit 0
    fi
    cat "$STUB_STATE/svc-ip"
    exit 0 ;;
  *"-n lb-traffic-probe get pod lb-probe-client"*)
    [ ! -f "$STUB_STATE/pod-get-fails" ] || { echo "stub kubectl stderr: benign free-form detail" >&2; exit 1; }
    cat "$STUB_STATE/pod-phase"
    exit 0 ;;
  *"-n lb-traffic-probe logs lb-probe-client"*)
    cat "$STUB_STATE/pod-logs"
    exit 0 ;;
  *"create namespace lb-traffic-probe"*) exit 0 ;;
  *"-n lb-traffic-probe create -f -"*)
    [ ! -f "$STUB_STATE/create-fails" ] || { echo "stub kubectl stderr: benign free-form detail" >&2; exit 1; }
    cat >"$STUB_STATE/created-manifest.yaml"
    exit 0 ;;
  *)
    echo "stub kubectl: no recorded behavior for: $*" >&2
    exit 9 ;;
esac
`)
	writeStub("curl", `#!/bin/sh
printf '%s\n' "$*" >>"$STUB_STATE/curl-argv.log"
cat "$STUB_STATE/curl-body"
exit "$(cat "$STUB_STATE/curl-rc")"
`)

	// The clusters file the scripts read: two clusters over stub
	// kubeconfig paths. Its JSON never crosses a stub's output; the
	// forbids below prove the scripts never echo it either.
	clustersFile := filepath.Join(t.TempDir(), "clusters.json")
	clusters := fmt.Sprintf(`{"%s-1":{"kubeconfig":%q,"context":"kind-%s-1"},"%s-2":{"kubeconfig":%q,"context":"kind-%s-2"}}`,
		prefix, filepath.Join(stubDir, "kc1"), prefix,
		prefix, filepath.Join(stubDir, "kc2"), prefix)
	if err := os.WriteFile(clustersFile, []byte(clusters), 0o600); err != nil {
		t.Fatal(err)
	}

	// runLeg runs one leg script with a fresh stub state and returns
	// its combined output, the state dir (the stubs' records live
	// there), and its exit error.
	runLeg := func(t *testing.T, script string, state map[string]string) (string, string, error) {
		t.Helper()
		stateDir := t.TempDir()
		for k, v := range state {
			if err := os.WriteFile(filepath.Join(stateDir, k), []byte(v), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		var env []string
		for _, kv := range os.Environ() {
			switch {
			case strings.HasPrefix(kv, "PATH="), strings.HasPrefix(kv, "PREFIX="),
				strings.HasPrefix(kv, "CLUSTERS_FILE="), strings.HasPrefix(kv, "STUB_STATE="):
			default:
				env = append(env, kv)
			}
		}
		cmd := exec.Command("bash", "-c", script)
		cmd.Env = append(env,
			"PATH="+stubDir+string(os.PathListSeparator)+os.Getenv("PATH"),
			"PREFIX="+prefix,
			"CLUSTERS_FILE="+clustersFile,
			"STUB_STATE="+stateDir,
		)
		out, err := cmd.CombinedOutput()
		return string(out), stateDir, err
	}

	defaults := map[string]string{
		"default-addr":     "10.42.0.1",
		"default-port":     "6443",
		"probe-slice.json": `{"items":[{"endpoints":[{"addresses":["10.42.0.1"],"conditions":{"ready":true}}]}]}`,
		"svc-ip":           stubIP,
		"pod-phase":        "Succeeded",
		"pod-logs":         "ok",
		"curl-body":        "ok",
		"curl-rc":          "0",
		"svc-empty-first":  "0",
	}
	merge := func(overrides map[string]string) map[string]string {
		state := make(map[string]string, len(defaults)+len(overrides))
		for k, v := range defaults {
			state[k] = v
		}
		for k, v := range overrides {
			state[k] = v
		}
		return state
	}

	// stubWant names a file the stubs recorded under the state dir
	// and a substring it must carry: the records hold what the leg
	// actually passed the tools (argv, and the created manifest on
	// stdin), so a case pins the cluster context, the manifest
	// fields, and the probed URL.
	type stubWant struct {
		record string
		want   string
	}
	argvWant := func(want string) stubWant { return stubWant{record: "kubectl-argv.log", want: want} }
	manifestWant := func(want string) stubWant { return stubWant{record: "created-manifest.yaml", want: want} }
	curlWant := func(want string) stubWant { return stubWant{record: "curl-argv.log", want: want} }

	cases := []struct {
		name     string
		script   string
		state    map[string]string
		wantFail bool
		want     []string
		forbid   []string
		stubWant []stubWant
	}{
		{
			name:   "the probe service reaches a ready endpoint",
			script: probeScript,
			state:  merge(nil),
			want:   []string{"the probe service carries a ready endpoint behind the first cluster's apiserver"},
			forbid: []string{"10.42.0.1", "6443", "kc1", "kind-" + prefix},
			stubWant: []stubWant{
				argvWant("--context kind-" + prefix + "-1 -n default get endpointslice"),
				argvWant("--context kind-" + prefix + "-1 create namespace lb-traffic-probe"),
				argvWant("--context kind-" + prefix + "-1 -n lb-traffic-probe create -f -"),
				manifestWant("kind: Service"),
				manifestWant("type: LoadBalancer"),
				manifestWant("addressType: IPv4"),
				manifestWant("kubernetes.io/service-name: lb-probe"),
				manifestWant("ready: true"),
				manifestWant("- 10.42.0.1"),
				manifestWant("port: 6443"),
			},
		},
		{
			name:     "a probe service with no ready endpoint is refused",
			script:   probeScript,
			state:    merge(map[string]string{"probe-slice.json": `{"items":[{"endpoints":[{"addresses":["10.42.0.1"],"conditions":{"ready":false}}]}]}`}),
			wantFail: true,
			want:     []string{"the probe service has no ready endpoint"},
			forbid:   []string{"10.42.0.1"},
		},
		{
			name:     "an apiserver endpoint address that is not an IPv4 literal is refused",
			script:   probeScript,
			state:    merge(map[string]string{"default-addr": "junk:not-an-ip"}),
			wantFail: true,
			want:     []string{"the apiserver endpoint address is not an IPv4 literal"},
			forbid:   []string{"junk:not-an-ip"},
		},
		{
			name:     "a failing apiserver-EndpointSlice read is a fixed refusal",
			script:   probeScript,
			state:    merge(map[string]string{"default-get-fails": ""}),
			wantFail: true,
			want:     []string{"reading the apiserver EndpointSlice failed"},
			forbid:   []string{"benign free-form detail"},
		},
		{
			name:     "a failing probe-object create is a fixed refusal",
			script:   probeScript,
			state:    merge(map[string]string{"create-fails": ""}),
			wantFail: true,
			want:     []string{"creating the probe Service and EndpointSlice failed"},
			forbid:   []string{"benign free-form detail"},
		},
		{
			name:   "the runner reaches the assigned address after one pending poll",
			script: runnerScript,
			state:  merge(map[string]string{"svc-empty-first": "2"}),
			want:   []string{"the probe service gained the assigned address " + stubIP, "reached the load balancer at " + stubIP + ":443 from the runner"},
			stubWant: []stubWant{
				argvWant("--context kind-" + prefix + "-1 -n lb-traffic-probe get svc lb-probe"),
				curlWant("--fail --silent --insecure https://" + stubIP + ":443/healthz"),
			},
		},
		{
			name:     "a balancer answer without the health evidence is refused",
			script:   runnerScript,
			state:    merge(map[string]string{"curl-body": "wrong-evidence"}),
			wantFail: true,
			want:     []string{"answered without the apiserver health evidence"},
			forbid:   []string{"wrong-evidence"},
		},
		{
			name:     "an unreachable balancer is a fixed refusal",
			script:   runnerScript,
			state:    merge(map[string]string{"curl-rc": "7"}),
			wantFail: true,
			want:     []string{"the runner could not reach the load balancer at " + stubIP + ":443"},
		},
		{
			name:     "an assigned address that is not an IPv4 literal is refused unpublished",
			script:   runnerScript,
			state:    merge(map[string]string{"svc-ip": "junk; rm -rf"}),
			wantFail: true,
			want:     []string{"the assigned load balancer address is not an IPv4 literal"},
			forbid:   []string{"junk; rm -rf"},
		},
		{
			// The old grep -Eq accepted this: each line matched the
			// IPv4 pattern, so the whole two-line value passed the
			// check, was echoed, and would have been interpolated
			// into the next leg's manifest.
			name:     "a multi-line assigned address is refused unpublished",
			script:   runnerScript,
			state:    merge(map[string]string{"svc-ip": stubIP + "\n98.7.6.5"}),
			wantFail: true,
			want:     []string{"the assigned load balancer address is not an IPv4 literal"},
			forbid:   []string{stubIP, "98.7.6.5"},
		},
		{
			name:     "a failing service-status probe is a fixed refusal, not a pending poll",
			script:   runnerScript,
			state:    merge(map[string]string{"svc-get-fails": ""}),
			wantFail: true,
			want:     []string{"probing the probe service status failed"},
			forbid:   []string{"benign free-form detail"},
		},
		{
			name:   "a pod in the second cluster reaches the assigned address",
			script: crossScript,
			state:  merge(nil),
			want:   []string{"a pod in " + prefix + "-2 reached the load balancer at " + stubIP + ":443"},
			stubWant: []stubWant{
				argvWant("--context kind-" + prefix + "-1 -n lb-traffic-probe get svc lb-probe"),
				argvWant("--context kind-" + prefix + "-2 create namespace lb-traffic-probe"),
				argvWant("--context kind-" + prefix + "-2 -n lb-traffic-probe create -f -"),
				argvWant("--context kind-" + prefix + "-2 -n lb-traffic-probe get pod lb-probe-client"),
				argvWant("--context kind-" + prefix + "-2 -n lb-traffic-probe logs lb-probe-client"),
				manifestWant("image: " + machineconfig.OperatorImage),
				manifestWant("imagePullPolicy: Never"),
				manifestWant("restartPolicy: Never"),
				manifestWant(`"--max-time", "25"`),
				manifestWant("https://" + stubIP + ":443/healthz"),
			},
		},
		{
			name:     "a failed cross-cluster client pod is a fixed refusal",
			script:   crossScript,
			state:    merge(map[string]string{"pod-phase": "Failed"}),
			wantFail: true,
			want:     []string{"the cross-cluster client pod failed"},
		},
		{
			name:     "a cross-cluster answer without the health evidence is refused",
			script:   crossScript,
			state:    merge(map[string]string{"pod-logs": "not-ok"}),
			wantFail: true,
			want:     []string{"the cross-cluster client did not report the apiserver health evidence"},
			forbid:   []string{"not-ok"},
		},
		{
			name:     "a multi-line assigned address in the cross-cluster re-read is refused unpublished",
			script:   crossScript,
			state:    merge(map[string]string{"svc-ip": stubIP + "\n98.7.6.5"}),
			wantFail: true,
			want:     []string{"the assigned load balancer address is not an IPv4 literal"},
			forbid:   []string{stubIP, "98.7.6.5"},
		},
		{
			name:     "a failing client-pod status probe is a fixed refusal",
			script:   crossScript,
			state:    merge(map[string]string{"pod-get-fails": ""}),
			wantFail: true,
			want:     []string{"probing the cross-cluster client pod failed"},
			forbid:   []string{"benign free-form detail"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, stateDir, err := runLeg(t, tc.script, tc.state)
			if (err != nil) != tc.wantFail {
				t.Fatalf("exit status: wantFail=%v err=%v, output:\n%s", tc.wantFail, err, out)
			}
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("the output must carry %q, output:\n%s", want, out)
				}
			}
			for _, forbid := range tc.forbid {
				if strings.Contains(out, forbid) {
					t.Errorf("the output must not carry %q (unvalidated tool output published?), output:\n%s", forbid, out)
				}
			}
			for _, w := range tc.stubWant {
				recorded, err := os.ReadFile(filepath.Join(stateDir, w.record))
				if err != nil {
					t.Fatalf("reading the stubs' %s record: %v", w.record, err)
				}
				if !strings.Contains(string(recorded), w.want) {
					t.Errorf("the stubs' %s record must carry %q — what the leg passed the tools — recorded:\n%s", w.record, w.want, recorded)
				}
			}
		})
	}
}
