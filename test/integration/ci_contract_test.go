package integration

// No build tag: this file runs in `make test` (no Docker) and in the
// tagged suites alike. It guards the CI configuration itself — the
// deadline hierarchy, the shard+proofs partition, and the state-root
// upload ban — so a change that breaks "a red run says what broke"
// fails lint-unit in seconds, not an integration job after an hour.
//
// The workflow it guards is the placed file alone:
// .github/workflows/ci.yaml, the one GitHub runs. The sharded
// content was authored at an unprotected staging path (workflow
// nodes cannot edit .github — the session protection refuses it)
// until a normal session moved it into place with a git mv that
// removed the staging copy. A staging copy that exists — left over
// or reintroduced — is a readPlacedWorkflow refusal naming both paths:
// never a silent shadow of the file GitHub runs.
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
// the -timeout value is free — the proofs' quoted filter is a fixed
// token, the guard's own pinned pattern, quotes included, and the
// shard targets' quoted -run filters are parsed anchored alternations
// whose names the partition check below validates against the
// package's real test functions. That is also what makes the headroom
// check exact: durations are compared as durations, never truncated
// to whole minutes.
//
// The workflow side is the same discipline: a fixed job set — three
// workers, each running exactly one make invocation (the core worker
// is a four-leg shard matrix), and three wrapper jobs that own the
// required contexts and report the whole battery's verdict. A job
// that stops matching — renamed, collapsed into another,
// reconditioned onto a trigger, chained to another worker through
// `needs:`, duplicated behind a stray matrix, or carrying extra
// invocations — is a refusal naming the job, so the nightly cannot
// silently stop covering a leg of the split suite.

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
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

	// proofsTarget is the proofs' half of the suite split: exactly the
	// two product proofs. Named here so renaming it fails this guard
	// loudly instead of silently stranding a job.
	proofsTarget = "integration-proofs"

	// coreShardJob is the workflow's matrix job: four legs, one per
	// shard target, each on its own ephemeral runner and Docker
	// daemon.
	coreShardJob = "core-shard"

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

	// shardContentFloorMinutes is the minimum Go deadline a core
	// shard target may carry: the cross-run worst shard content
	// (16.84 m, runs 49757584125 and 49688400819) plus the
	// cold-start allowance a serial run never paid (the ~1 m
	// node-image pull every shard makes, plus up to 3 m of re-pulled
	// layer families where its tests overlap another leg's) — 21 m.
	// A deadline under its own content greens nothing: the shard
	// would die mid-content on every red-leaning run while its job
	// budget cleared the headroom rule.
	shardContentFloorMinutes = 21

	// alwaysIf is the one sanctioned `if:` literal: every wrapper
	// carries it at the job and the step level, because a required
	// context must be set by a step that RUNS whatever the workers
	// reported — GitHub accepts conditionally skipped required jobs,
	// and expressing the verdict as a skip false-greens.
	alwaysIf = "always()"
)

// specTimeout marks the one free slot in a pinned recipe: the
// -timeout value, parsed as a duration and compared as one (budgets
// retune with recorded runs). The proofs' quoted filter is not a
// second free slot — it is a fixed token carrying the guard's own
// pinned pattern, quotes included. The shard targets' quoted -run
// filter is a second free slot (re-balancing edits it), but a
// constrained one: specFilter, parsed below as an anchored
// alternation and validated against the package's real tests.
const (
	specTimeout = "<duration>"
	specFilter  = "<shard-filter>"
)

// proofNames are the two product proofs the split design names — the
// Compliance Operator fitness proof and the StackRox consumer proof.
// The proofs' filter must select exactly these two, anchored, so a
// rename or a third proof is a contract change that moves this
// table and the Makefile's PROOF_TESTS together, never a silent
// partition drift.
var proofNames = []string{"TestComplianceOperatorFitness", "TestStackRoxSensorRoleDiscovery"}

// proofPattern is the filter value the proofs recipe must carry,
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

// shardTargets are the four Makefile targets the core-shard matrix
// legs run, one shard each, in shard-number order. The guard pins the
// count and the names: re-sharding to another count is a contract
// change that moves this list, the workflow's matrix, and the
// Makefile together.
var shardTargets = []string{"integration-core-1", "integration-core-2", "integration-core-3", "integration-core-4"}

// shardSpec is the pinned shape every shard target expands to: the
// same token spine as the proofs' recipe, with the -run filter as the
// parsed free slot specFilter. The Makefile's SHARD_N_TESTS variables
// feed it; the partition check below validates their contents.
var shardSpec = []string{"go", "test", "-tags", "integration", "-count=1", "-v", "-timeout", specTimeout, "-run", specFilter, "./test/integration/..."}

// goTestTargets pins every Makefile target that runs go test: not
// just that it expands, but the exact command it must expand to.
// Everything but the free slots is a literal token — the tag that
// makes the integration tests exist, `-count=1` (a cached "ok" is not
// evidence of a passing environment), `-v`, the package pattern,
// which filter flag the target carries, and the proofs' filter value
// itself, single-quoted (unquoted, the shell reads the alternation's
// | as a pipe and runs different commands than the guard validated).
// Any deviation — a dropped tag, an extra filter, a shell tail, a
// reordered flag, a filter that is not the shape the guard pins — is
// a refusal naming the target and both shapes.
type goTestTargetSpec struct {
	target string
	spec   []string
}

var goTestTargets = []goTestTargetSpec{
	{"test", []string{"go", "test", "-timeout", specTimeout, "./..."}},
	{"integration", []string{"go", "test", "-tags", "integration", "-count=1", "-v", "-timeout", specTimeout, "./test/integration/..."}},
	{shardTargets[0], shardSpec},
	{shardTargets[1], shardSpec},
	{shardTargets[2], shardSpec},
	{shardTargets[3], shardSpec},
	{proofsTarget, []string{"go", "test", "-tags", "integration", "-count=1", "-v", "-timeout", specTimeout, "-run", "'" + proofPattern + "'", "./test/integration/..."}},
	{"integration-tls", []string{"go", "test", "-tags", "integration", "-count=1", "-v", "-timeout", specTimeout, "./internal/provider/kind"}},
}

// workerJobs is the fixed job-to-command mapping the workflow must
// hold: the jobs that run the battery's make invocations, each
// running exactly one. The guard checks this mapping directly instead
// of discovering targets in run steps: a step that merely mentions its
// target while an `if:` skips it on the nightly, or two targets
// collapsed into one job, must be refusals naming the job — a mention
// would pass while breaking the split the nightly exists to cover.
// integration-tls is a worker by the same rules (budget, steps,
// triggers) but is deliberately absent from wrapperNeeds: it is a
// non-required lane, so the wrappers aggregate the battery without
// it. preRun is the exact single run step a worker must run BEFORE
// its target command (empty = no pre-step): it exists only for the
// stale runner-image Docker Hub credential (actions/runner-images
// #15549, 2026-12-16) and is removed with the future-work item once
// GitHub fixes the image. Changing a job or what it runs means
// changing this table in the same commit. goTargets are the make
// targets whose Go deadlines the job's budget must cover — summed for
// a plain job, and the maximum for the matrix job, whose every leg
// runs exactly one.
const logoutPreRun = "docker logout"

var workerJobs = []struct {
	job       string
	command   string
	goTargets []string
	matrix    bool
	preRun    string
}{
	{"lint-unit", "make build test", []string{"build", "test"}, false, ""},
	{coreShardJob, "make integration-core-${{ matrix.shard }}", shardTargets, true, logoutPreRun},
	{"integration-proofs", "make " + proofsTarget, []string{proofsTarget}, false, logoutPreRun},
	{"integration-tls", "make integration-tls", []string{"integration-tls"}, false, ""},
}

// coreShardName is the matrix job's pinned display name: it carries
// the shard number, so no leg's check name can collide with (and so
// satisfy the ruleset in place of) a required context.
const coreShardName = "integration core shard ${{ matrix.shard }} (Docker)"

// wrapperJobs own the three required contexts (ruleset 29592739):
// each wrapper reports its context as the whole battery's verdict, so
// no worker failure, cancellation, or unexpected skip can leave a
// required check green or unreported. The wrappers are identical
// except the pinned display name; changing one means changing this
// table and the workflow together.
var wrapperJobs = []struct {
	job     string
	context string
}{
	{"lint-verdict", "lint and unit tests"},
	{"core-verdict", "integration core (Docker)"},
	{"proofs-verdict", "integration proofs (Docker)"},
}

// wrapperNeeds is the exact needs list every wrapper carries: all
// three workers, never fewer — a wrapper that stops needing a worker
// would hold its context green while that worker burns.
var wrapperNeeds = []string{"lint-unit", coreShardJob, "integration-proofs"}

// verdictStepRun is the one verdict step every wrapper runs, pinned
// verbatim: it fails unless every worker's aggregate result is
// exactly success. The results are GitHub's own needs.* aggregates
// (for the matrix, over all four legs) — never a matrix output, a
// last-written output being no proof of anything. `failure`,
// `cancelled`, and `skipped` all fail it: the empty-selection
// allowance is deliberately absent because sharding always runs all
// shards, so a skipped aggregate is unexpected and must redden.
const verdictStepRun = `if [ "${{ needs.lint-unit.result }}" != "success" ]; then
  echo "battery red: the lint and unit tests worker reported ${{ needs.lint-unit.result }}" >&2
  exit 1
fi
if [ "${{ needs.core-shard.result }}" != "success" ]; then
  echo "battery red: the integration core shards reported ${{ needs.core-shard.result }}" >&2
  exit 1
fi
if [ "${{ needs.integration-proofs.result }}" != "success" ]; then
  echo "battery red: the integration proofs worker reported ${{ needs.integration-proofs.result }}" >&2
  exit 1
fi
echo "battery green: lint and unit tests, all four core shards, both product proofs"
`

// ciStepShape is the subset of a workflow step the guard asserts. If
// is kept as a raw string and refused non-empty on every step of the
// mapped jobs: a step skipped on a trigger would silently drop a leg
// of the split suite while still mentioning the target a mention-scan
// would count. ContinueOnError stays a raw any so an explicit `false`
// is refused exactly like `true` — continue-on-error appears nowhere,
// and a dead `false` today is a masked failure one edit away.
type ciStepShape struct {
	Name            string `yaml:"name"`
	Uses            string `yaml:"uses"`
	If              string `yaml:"if"`
	Run             string `yaml:"run"`
	ContinueOnError any    `yaml:"continue-on-error"`
}

// ciStrategyShape pins the matrix job's strategy. FailFast is a raw
// any because a missing key and an explicit false must differ: the
// missing key is GitHub's true, which cancels the other legs on the
// first failure — a red battery must report every failing shard.
// Matrix is the whole map so extra keys (an exclude that removes a
// leg without changing the values list, an include that adds one)
// are refusals, not silent legs.
type ciStrategyShape struct {
	FailFast any            `yaml:"fail-fast"`
	Matrix   map[string]any `yaml:"matrix"`
}

// ciJobShape is the subset of a workflow job the guard asserts.
// TimeoutMinutes and ContinueOnError stay a raw any: decoding into an
// int or bool would silently coerce `20.5`, `2e1`, and a missing
// false, so the decoded scalar's type is asserted instead — missing
// decodes as nil, a quoted one as a string, and both fail.
type ciJobShape struct {
	Name            string           `yaml:"name"`
	Needs           []string         `yaml:"needs"`
	If              string           `yaml:"if"`
	TimeoutMinutes  any              `yaml:"timeout-minutes"`
	ContinueOnError any              `yaml:"continue-on-error"`
	Strategy        *ciStrategyShape `yaml:"strategy"`
	Steps           []ciStepShape    `yaml:"steps"`
}

// ciShape is the subset of a workflow document the guard asserts.
type ciShape struct {
	On          map[string]any        `yaml:"on"`
	Permissions map[string]string     `yaml:"permissions"`
	Jobs        map[string]ciJobShape `yaml:"jobs"`
}

// expandedTarget is one pinned Makefile target as make itself expands
// it: the deadline the anchor extracted, and — for a shard target —
// the test names its -run alternation selects. A target the guard
// does not pin as a go-test target expands to the zero value.
type expandedTarget struct {
	hasGoTest bool
	// goTimeout is the pinned target's explicit -timeout.
	goTimeout time.Duration
	// filterNames are the names a shard target's -run alternation
	// selects, in written order. Empty for every other target.
	filterNames []string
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
	// The CI jobs run `make test` and friends, and a parent make exports
	// MAKELEVEL/MAKEFLAGS into recipe environments; make >= 4 then treats
	// the child as a sub-make and prints Entering/Leaving directory around
	// the recipe, which corrupts the one-recipe-line pin. The guard pins
	// the Makefile's expansion, never the invoking context, so the child
	// runs with the sub-make markers stripped and directory printing off.
	cmd := exec.Command("make", "-n", "--no-print-directory", "-f", mkPath, "GO=go", target)
	cmd.Env = append(os.Environ(), "MAKEFLAGS=", "MAKELEVEL=0")
	out, err := cmd.Output()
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
// slot a positive unit-ful duration, the shard-filter slot a
// single-quoted anchored alternation. Anything else — the three probe
// shapes included — is a refusal naming the target and both shapes.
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
		case specFilter:
			names, err := parseShardFilter(target, got)
			if err != nil {
				return nil, err
			}
			et.filterNames = names
		default:
			if got != want {
				return nil, recipeShapeError(target, spec, lines[0])
			}
		}
	}
	return et, nil
}

// parseShardFilter reads a shard target's -run value: a single-quoted,
// non-empty anchored alternation of test names ('^A$|^B$'), returning
// the names. Everything else is a refusal: unquoted (the shell would
// read the alternation's | as a pipe and run different commands than
// the guard validated), unanchored (it would silently match renamed
// tests too), empty (Go's empty -run regex matches every test, so the
// shard would run the whole suite), or carrying an empty alternative.
func parseShardFilter(target, token string) ([]string, error) {
	if len(token) < 2 || !strings.HasPrefix(token, "'") || !strings.HasSuffix(token, "'") {
		return nil, fmt.Errorf("target %s: the -run filter %q must be a single-quoted anchored alternation — unquoted, the shell reads the | as a pipe and runs different commands than the guard validated", target, token)
	}
	inner := token[1 : len(token)-1]
	if inner == "" {
		return nil, fmt.Errorf("target %s: the -run filter is empty — an empty -run matches every test, so the shard would run the whole suite; name the shard's tests", target)
	}
	var names []string
	for _, alt := range strings.Split(inner, "|") {
		if !strings.HasPrefix(alt, "^") || !strings.HasSuffix(alt, "$") || len(alt) < 2 {
			return nil, fmt.Errorf("target %s: the -run filter alternative %q is not an anchored test name (^Name$) — unanchored, a filter silently matches renamed tests too", target, alt)
		}
		name := strings.TrimSuffix(strings.TrimPrefix(alt, "^"), "$")
		if name == "" {
			return nil, fmt.Errorf("target %s: the -run filter carries an empty alternative — an empty alternative matches every test, so the shard would run the whole suite", target)
		}
		names = append(names, name)
	}
	return names, nil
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

	// Merge keys are refused on the raw text, before the decode:
	// yaml.v3 accepts `<<:` (and folds the mapping) while GitHub's
	// workflow parser rejects it — without this the guard could stay
	// green on a workflow GitHub cannot run. Anchors and aliases
	// (`&verdict-steps` / `*verdict-steps`) are fine: both parsers
	// resolve them.
	if strings.Contains(ciBody, "<<:") {
		addf("ci.yaml: carries a YAML merge key (`<<:`) — GitHub's workflow parser rejects merge keys while yaml.v3, which this guard decodes with, accepts them; inline the mapping or alias a whole node as the verdict steps do")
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

	// The suite partition: the four shard targets plus the proofs must
	// be this package's whole test set, each test in exactly one
	// place. The guard reads the shard contents from the recipes make
	// expands — never a pinned table — so re-balancing edits the
	// Makefile's SHARD_*_TESTS variables alone; what is pinned is the
	// partition property itself.
	assignedTo := map[string][]string{}
	for i, target := range shardTargets {
		et := expand(target)
		if et == nil {
			addf("Makefile: shard %d is missing its target %s — the matrix leg running it would fail", i+1, target)
			continue
		}
		for _, name := range et.filterNames {
			if !knownTests[name] {
				addf("Makefile: shard %d names %s, which is no test in this package — a filter naming a missing test silently runs nothing for it", i+1, name)
			}
			assignedTo[name] = append(assignedTo[name], fmt.Sprintf("shard %d", i+1))
		}
		if et.goTimeout < time.Duration(shardContentFloorMinutes)*time.Minute {
			addf("Makefile: shard %d (%s): the go test -timeout %s is under the %d m shard content floor — the cross-run worst shard content (16.84 m) plus the cold-start allowance a serial run never paid; a deadline under its own content greens nothing", i+1, target, et.goTimeout, shardContentFloorMinutes)
		}
	}
	if expand(proofsTarget) == nil {
		addf("Makefile: no %s target running go test — the integration split is gone", proofsTarget)
	} else {
		for _, name := range proofNames {
			assignedTo[name] = append(assignedTo[name], "the proofs")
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
	var doubled []string
	for name, places := range assignedTo {
		if len(places) > 1 {
			doubled = append(doubled, fmt.Sprintf("Makefile: %s is assigned to both %s — every test must run in exactly one place; the nightly would run it twice", name, strings.Join(places, " and ")))
		}
	}
	sort.Strings(doubled)
	violations = append(violations, doubled...)
	var unassigned []string
	for name := range knownTests {
		if _, ok := assignedTo[name]; !ok {
			unassigned = append(unassigned, name)
		}
	}
	sort.Strings(unassigned)
	for _, name := range unassigned {
		addf("Makefile: %s is in no shard — union over the four shards plus the proofs must be every test in the package; new tests land in the least-loaded shard", name)
	}

	// The workflow must hold exactly the seven jobs of the sharded
	// design: four workers, each running exactly its mapped make
	// invocation (three battery workers plus the non-required TLS
	// lane), and three wrappers owning the required contexts. A
	// job the guard does not know is a refusal too: every job must be
	// one the guard validates (its budget, its steps, its triggers),
	// so adding or renaming a job means updating these tables in the
	// same commit, in the open.
	for _, w := range workerJobs {
		if _, ok := ci.Jobs[w.job]; !ok {
			addf("ci.yaml: job %s is missing — it must run `%s`; the split must stay wired into the workflow", w.job, w.command)
		}
	}
	for _, wr := range wrapperJobs {
		if _, ok := ci.Jobs[wr.job]; !ok {
			addf("ci.yaml: job %s is missing — it owns the required context %q; without it the context cannot report and main protection is unsatisfiable", wr.job, wr.context)
		}
	}
	knownJobs := map[string]bool{}
	for _, w := range workerJobs {
		knownJobs[w.job] = true
	}
	for _, wr := range wrapperJobs {
		knownJobs[wr.job] = true
	}
	var unknownJobs []string
	for name := range ci.Jobs {
		if !knownJobs[name] {
			unknownJobs = append(unknownJobs, name)
		}
	}
	sort.Strings(unknownJobs)
	for _, name := range unknownJobs {
		addf("ci.yaml: job %s matches no job the guard knows — the guard validates a fixed job set; change the guard and the workflow together", name)
	}

	for _, w := range workerJobs {
		job, ok := ci.Jobs[w.job]
		if !ok {
			continue // the missing-job violation is reported above
		}
		// The required contexts belong to the wrappers alone: a worker
		// display name can collide with one and satisfy the ruleset
		// without the battery. The matrix job's name is pinned instead
		// — it carries the shard number, so no leg can collide.
		if w.matrix {
			if job.Name != coreShardName {
				addf("ci.yaml job %s: the display name must be exactly %q so each leg's check name carries its shard number and cannot collide with a required context — got %q", w.job, coreShardName, job.Name)
			}
		} else if job.Name != "" {
			addf("ci.yaml job %s: a worker must carry no display `name:` (%q) — the required contexts belong to the wrapper jobs alone, and a worker name can collide with one", w.job, job.Name)
		}
		if job.If != "" {
			addf("ci.yaml job %s: carries an `if:` — jobs inherit the workflow's triggers so the nightly covers the full suite; condition the triggers instead", w.job)
		}
		if job.ContinueOnError != nil {
			addf("ci.yaml job %s: carries continue-on-error — nothing may mask a worker failure; the wrappers must be the ones to report it", w.job)
		}
		// Workers are independent: the wrappers alone aggregate the
		// battery. A worker that needs another is skipped when it
		// burns, so a red run reports less of what broke and the
		// battery no longer runs the same tests always.
		if len(job.Needs) > 0 {
			addf("ci.yaml job %s: a worker must carry no `needs:` — the wrappers alone aggregate the battery, and a worker that needs another is skipped when it burns, dropping its tests from a red run; got %v", w.job, job.Needs)
		}
		if w.matrix {
			if job.Strategy == nil {
				addf("ci.yaml job %s: the strategy matrix is missing — the shard legs are gone", w.job)
			} else {
				if v, ok := job.Strategy.FailFast.(bool); !ok || v {
					addf("ci.yaml job %s: strategy.fail-fast must be `false` — the default true cancels the other legs on the first failure, and a red battery must report every failing shard", w.job)
				}
				if !isShardMatrix(job.Strategy.Matrix) {
					addf("ci.yaml job %s: the matrix must be exactly one key `shard` with the values [1 2 3 4] — a dropped value strands a shard's tests, a fifth names a target that need not exist, and an exclude entry removes a leg without changing the list; got %v", w.job, job.Strategy.Matrix)
				}
			}
		} else if job.Strategy != nil {
			// The matrix job is the only fan-out: one on a plain
			// worker runs its steps once per leg, running the
			// worker's tests twice and breaking the exact-once
			// partition.
			addf("ci.yaml job %s: a plain worker must carry no `strategy:` — only the shard job is a matrix, and one here runs its steps once per leg, breaking the exact-once suite partition", w.job)
		}
		// Every job gets an explicit integer budget, whatever it runs:
		// the deadline hierarchy has no room for GitHub's 360m default
		// silently backing a job.
		timeout, isInt := job.TimeoutMinutes.(int)
		if !isInt {
			addf("ci.yaml job %s: timeout-minutes must be an explicit integer, got %T %#v", w.job, job.TimeoutMinutes, job.TimeoutMinutes)
			continue
		}
		var runSteps []string
		for _, step := range job.Steps {
			if strings.Contains(step.Uses, "upload-artifact") {
				addf("ci.yaml job %s: step uses %s — nothing may upload artifacts: the integration state root holds cluster-admin kubeconfigs", w.job, step.Uses)
			}
			if step.If != "" {
				addf("ci.yaml job %s: a step carries an `if:` — every job inherits every trigger, so its steps must run on all of them; the nightly must keep covering the full suite", w.job)
			}
			if step.ContinueOnError != nil {
				addf("ci.yaml job %s: a step carries continue-on-error — nothing may mask a worker failure; the wrappers must be the ones to report it", w.job)
			}
			if step.Run != "" {
				runSteps = append(runSteps, step.Run)
			}
		}
		want := []string{w.command}
		if w.preRun != "" {
			want = []string{w.preRun, w.command}
		}
		if len(runSteps) != len(want) {
			addf("ci.yaml job %s: must run exactly the pinned run step(s) %q — got %d run step(s) %q", w.job, want, len(runSteps), runSteps)
			continue
		}
		mismatch := false
		for i, ws := range want {
			if runSteps[i] != ws {
				addf("ci.yaml job %s: run step %d must be `%s` — got `%s`; the pre-step ordering is pinned so the logout cannot drift behind the tests it protects", w.job, i+1, ws, runSteps[i])
				mismatch = true
			}
		}
		if mismatch {
			continue
		}
		// The job's Go budget: the sum over the targets a plain job
		// runs, the maximum over the targets a matrix leg runs (each
		// leg runs exactly one shard).
		goTotal := time.Duration(0)
		for _, targetName := range w.goTargets {
			et := expand(targetName)
			if et == nil || !et.hasGoTest {
				continue
			}
			if w.matrix {
				if et.goTimeout > goTotal {
					goTotal = et.goTimeout
				}
			} else {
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
				w.job, timeout, goTotal, jobHeadroomMinutes)
		}
	}

	// The wrappers: each owns one required context, so the guard pins
	// its whole shape — the display name the ruleset binds, the exact
	// three-worker needs, the two always() literals, and the one
	// verdict step's text. A wrapper must RUN its verdict whatever the
	// workers reported: GitHub accepts conditionally skipped required
	// jobs, so expressing the verdict as a skip false-greens.
	for _, wr := range wrapperJobs {
		job, ok := ci.Jobs[wr.job]
		if !ok {
			continue // the missing-job violation is reported above
		}
		if job.Name != wr.context {
			addf("ci.yaml job %s: the display name must be exactly %q — ruleset 29592739 requires that context string and no other job may own it — got %q", wr.job, wr.context, job.Name)
		}
		if !sameMembers(job.Needs, wrapperNeeds) {
			addf("ci.yaml job %s: needs must be exactly the three workers %v — a wrapper that stops needing one holds its context green while that worker burns; got %v", wr.job, wrapperNeeds, job.Needs)
		}
		if job.If != alwaysIf {
			addf("ci.yaml job %s: must carry `if: %s` at the job level — GitHub accepts a conditionally skipped required job, and a wrapper that skips when a worker fails false-greens its context; got %q", wr.job, alwaysIf, job.If)
		}
		if job.ContinueOnError != nil {
			addf("ci.yaml job %s: carries continue-on-error — nothing may mask the verdict this job reports", wr.job)
		}
		timeout, isInt := job.TimeoutMinutes.(int)
		if !isInt {
			addf("ci.yaml job %s: timeout-minutes must be an explicit integer, got %T %#v", wr.job, job.TimeoutMinutes, job.TimeoutMinutes)
			continue
		}
		// A wrapper runs no go test; the headroom floor for a
		// zero-Go-deadline job still applies.
		if time.Duration(timeout)*time.Minute < time.Duration(jobHeadroomMinutes)*time.Minute {
			addf("ci.yaml job %s: timeout-minutes %d must be at least %d min of headroom over the nothing it runs", wr.job, timeout, jobHeadroomMinutes)
		}
		if len(job.Steps) != 1 {
			addf("ci.yaml job %s: must run exactly one step, the verdict — got %d steps", wr.job, len(job.Steps))
			continue
		}
		step := job.Steps[0]
		if step.Uses != "" {
			addf("ci.yaml job %s: the wrappers use no actions at all — no checkout, no setup step, one shell verdict each; step uses %q", wr.job, step.Uses)
		}
		if step.If != alwaysIf {
			addf("ci.yaml job %s: the verdict step must carry `if: %s` — the step is the only thing that can set the context's verdict, and one skipped on a worker failure false-greens it; got %q", wr.job, alwaysIf, step.If)
		}
		if step.Run != verdictStepRun {
			addf("ci.yaml job %s: the verdict step must be the pinned battery verdict — it fails unless every worker reported exactly success; a changed step can green a red battery; got %q", wr.job, step.Run)
		}
		if step.ContinueOnError != nil {
			addf("ci.yaml job %s: a step carries continue-on-error — nothing may mask the verdict this job reports", wr.job)
		}
	}
	return violations
}

// sameMembers reports whether a and b hold the same set of strings,
// order aside.
func sameMembers(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	counts := map[string]int{}
	for _, s := range a {
		counts[s]++
	}
	for _, s := range b {
		counts[s]--
		if counts[s] < 0 {
			return false
		}
	}
	return true
}

// isShardMatrix reports whether the decoded matrix is exactly one
// key, shard, whose values are the shard numbers 1..N — no exclusions
// removing a leg, no extra keys adding one.
func isShardMatrix(matrix map[string]any) bool {
	if len(matrix) != 1 {
		return false
	}
	values, ok := matrix["shard"].([]any)
	if !ok || len(values) != len(shardTargets) {
		return false
	}
	for i, v := range values {
		n, ok := v.(int)
		if !ok || n != i+1 {
			return false
		}
	}
	return true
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

// readPlacedWorkflow returns the workflow bytes a contract guard
// validates: the placed file, the one GitHub runs. Any entry at the
// pre-placement authoring path — a file, a directory, even a
// dangling symlink, which a read would report as absence — is a
// refusal naming both paths, whether the placed file exists or not:
// the placement git mv removed the staging copy, so an entry there
// now is a leftover or a reappearance that must never silently
// shadow the live workflow. The probe is os.Lstat, so only a clean
// ErrNotExist falls through; any other lookup error is the same
// refusal, also naming both paths. Neither file present is an error
// naming both paths: the guard must never pass vacuously on a
// missing workflow. The staged body is never returned. Both workflow
// guards — ci.yaml's and the self-test's — resolve through this one
// reader; there is no per-file copy to drift.
func readPlacedWorkflow(staged, placed string) ([]byte, error) {
	if _, err := os.Lstat(staged); err == nil {
		return nil, fmt.Errorf("an entry exists at the staging path %s — the placement removed that path, and an entry there must never shadow the placed workflow %s", staged, placed)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("checking the staging path %s: %v — refusing to guard the placed workflow %s while the check fails", staged, err, placed)
	}
	if body, err := os.ReadFile(placed); err == nil {
		return body, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("reading %s: %v", placed, err)
	}
	return nil, fmt.Errorf("no workflow to guard: neither the staged %s nor the placed %s exists — the placed file must", staged, placed)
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

// TestCIContractHolds pins the CI configuration — the placed workflow
// readPlacedWorkflow returns and the real Makefile, expanded by make
// itself — to the deadline hierarchy, the proof split, and the
// state-root upload ban.
func TestCIContractHolds(t *testing.T) {
	requireMake(t)
	ciBody, err := readPlacedWorkflow(stagedWorkflowPath, placedWorkflowPath)
	if err != nil {
		t.Fatal(err)
	}
	if violations := checkCIContract(string(ciBody), makefilePath, knownIntegrationTests(t)); len(violations) > 0 {
		t.Errorf("the CI contract is violated:\n  %s", strings.Join(violations, "\n  "))
	}
}

// TestPlacedWorkflowResolutionPaths pins the placed-file-only
// resolution — readPlacedWorkflow, shared by both workflow guards —
// against temp directories instead of the repository's real files: a
// staging copy is a refusal naming both paths whether the placed
// file exists (the shadow shape) or not, the placed file alone
// serves, and neither present fails the same way. The staging probe
// is pinned beyond a plain file: a dangling symlink (a read would
// report absence) and a directory are refusals too — only a missing
// entry falls through.
func TestPlacedWorkflowResolutionPaths(t *testing.T) {
	dir := t.TempDir()
	staged := filepath.Join(dir, "workflow-staging.yaml")
	placed := filepath.Join(dir, "ci.yaml")

	refusalMustNameBoth := func(state string) {
		t.Helper()
		body, err := readPlacedWorkflow(staged, placed)
		if err == nil {
			t.Fatalf("%s: the resolution served a body — it must refuse: body=%q", state, body)
		}
		if len(body) != 0 {
			t.Errorf("%s: a refusal must return no body: body=%q", state, body)
		}
		for _, path := range []string{staged, placed} {
			if !strings.Contains(err.Error(), path) {
				t.Errorf("%s: the refusal must name %s: %v", state, path, err)
			}
		}
	}

	if err := os.WriteFile(staged, []byte("staged body\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	refusalMustNameBoth("with the staging copy alone")

	if err := os.WriteFile(placed, []byte("placed body\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	refusalMustNameBoth("with a staging copy beside the placed workflow")

	if err := os.Remove(staged); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "nothing-at-this-target"), staged); err != nil {
		t.Fatal(err)
	}
	refusalMustNameBoth("with a dangling staging symlink beside the placed workflow")

	if err := os.Remove(staged); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(staged, 0o700); err != nil {
		t.Fatal(err)
	}
	refusalMustNameBoth("with a directory at the staging path")

	if err := os.Remove(staged); err != nil {
		t.Fatal(err)
	}
	body, err := readPlacedWorkflow(staged, placed)
	if err != nil || string(body) != "placed body\n" {
		t.Fatalf("with the staging copy gone the placed file must serve: body=%q err=%v", body, err)
	}

	if err := os.Remove(placed); err != nil {
		t.Fatal(err)
	}
	refusalMustNameBoth("with neither file")
}

// mutationMakefile is the smallest Makefile in the real file's shape:
// the seven go-test targets with the guard's pinned recipes, the
// pinned proof pattern and four synthetic shard patterns (make-escaped:
// $$ expands to $), and the build target a lint job runs. The mutation
// table below breaks it — or the workflow fixture — one invariant at a
// time and requires the check to refuse each break naming it. The
// shard names are fixture-local on purpose: the partition check runs
// against whatever known-tests oracle the caller passes, so this
// fixture never goes stale when the real package gains a test — only
// mutationKnown below must list what it names.
var mutationMakefile = `GO ?= go

.PHONY: build test integration integration-core-1 integration-core-2 integration-core-3 integration-core-4 integration-proofs integration-tls

build:
	$(GO) build -o bin/x ./cmd/x

test:
	$(GO) test -timeout 10m ./...

integration:
	$(GO) test -tags integration -count=1 -v -timeout 180m ./test/integration/...

PROOF_TESTS := ` + makeEscape(proofPattern) + `

SHARD_1_TESTS := ` + makeEscape(anchoredAlternation([]string{"TestShardOne"})) + `
SHARD_2_TESTS := ` + makeEscape(anchoredAlternation([]string{"TestShardTwoA", "TestShardTwoB"})) + `
SHARD_3_TESTS := ` + makeEscape(anchoredAlternation([]string{"TestShardThree"})) + `
SHARD_4_TESTS := ` + makeEscape(anchoredAlternation([]string{"TestShardFour"})) + `

integration-core-1:
	$(GO) test -tags integration -count=1 -v -timeout 30m -run '$(SHARD_1_TESTS)' ./test/integration/...

integration-core-2:
	$(GO) test -tags integration -count=1 -v -timeout 30m -run '$(SHARD_2_TESTS)' ./test/integration/...

integration-core-3:
	$(GO) test -tags integration -count=1 -v -timeout 30m -run '$(SHARD_3_TESTS)' ./test/integration/...

integration-core-4:
	$(GO) test -tags integration -count=1 -v -timeout 30m -run '$(SHARD_4_TESTS)' ./test/integration/...

integration-proofs:
	$(GO) test -tags integration -count=1 -v -timeout 150m -run '$(PROOF_TESTS)' ./test/integration/...

integration-tls:
	$(GO) test -tags integration -count=1 -v -timeout 10m ./internal/provider/kind
`

// makeEscape doubles $ for a Makefile literal: the patterns' $ are
// regex anchors here, and make would read a bare $ as a variable
// reference.
func makeEscape(s string) string {
	return strings.ReplaceAll(s, "$", "$$")
}

// mutationKnown is the known-tests oracle that makes mutationMakefile
// a satisfying partition: the two real proofs plus the five synthetic
// shard names its SHARD_*_TESTS carry.
var mutationKnown = map[string]bool{
	"TestComplianceOperatorFitness":   true,
	"TestStackRoxSensorRoleDiscovery": true,
	"TestShardOne":                    true,
	"TestShardTwoA":                   true,
	"TestShardTwoB":                   true,
	"TestShardThree":                  true,
	"TestShardFour":                   true,
}

// mutationWorkers is the workflow fixture's three workers, in the
// minimal shape: budgets and commands pinned, everything cosmetic
// dropped.
const mutationWorkers = `  lint-unit:
    runs-on: ubuntu-latest
    timeout-minutes: 15
    steps:
      - run: make build test
  core-shard:
    name: integration core shard ${{ matrix.shard }} (Docker)
    runs-on: ubuntu-latest
    timeout-minutes: 35
    strategy:
      fail-fast: false
      matrix:
        shard: [1, 2, 3, 4]
    steps:
      - run: docker logout
      - run: make integration-core-${{ matrix.shard }}
  integration-proofs:
    runs-on: ubuntu-latest
    timeout-minutes: 155
    steps:
      - run: docker logout
      - run: make integration-proofs
  integration-tls:
    runs-on: ubuntu-latest
    timeout-minutes: 15
    steps:
      - run: make integration-tls
`

// wrapperFixture renders one wrapper job for the workflow fixture,
// verbatim in the shape the guard pins, so the fixture cannot drift
// from verdictStepRun.
func wrapperFixture(job, context string) string {
	return fmt.Sprintf(`  %s:
    name: %s
    needs: [lint-unit, core-shard, integration-proofs]
    if: always()
    runs-on: ubuntu-latest
    timeout-minutes: 5
    steps:
      - name: Aggregate the battery verdict
        if: always()
        run: |
%s
`, job, context, indentLines(verdictStepRun, "          "))
}

// indentLines indents every line of s (one trailing newline dropped)
// with indent, for embedding verdictStepRun in a YAML literal block.
func indentLines(s, indent string) string {
	lines := strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = indent + l
	}
	return strings.Join(lines, "\n")
}

var mutationCI = `name: ci

on:
  pull_request:
  workflow_dispatch:
  schedule:
    - cron: "17 4 * * *"

permissions:
  contents: read

jobs:
` + mutationWorkers +
	wrapperFixture("lint-verdict", "lint and unit tests") +
	wrapperFixture("core-verdict", "integration core (Docker)") +
	wrapperFixture("proofs-verdict", "integration proofs (Docker)")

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

	withMakefile(t, mutationMakefile, func(mkPath string) {
		if violations := checkCIContract(mutationCI, mkPath, mutationKnown); len(violations) > 0 {
			t.Fatalf("the mutation fixture must itself satisfy the contract:\n  %s", strings.Join(violations, "\n  "))
		}
	})

	// The lost-proof oracle drops only the one proof its case removes:
	// the rest of the fixture's tests stay, so the expected diagnostic
	// cannot be matched by an unrelated shard refusal.
	lostProof := maps.Clone(mutationKnown)
	delete(lostProof, "TestStackRoxSensorRoleDiscovery")

	cases := []struct {
		name string
		ci   string
		mk   string
		// known overrides the known-tests oracle; nil means the
		// fixture's own seven tests.
		known map[string]bool
		want  string // a substring of some violation the break must produce
	}{
		{name: "job timeout equals the Go deadline", ci: strings.Replace(mutationCI, "timeout-minutes: 35", "timeout-minutes: 30", 1), mk: mutationMakefile, want: "plus 5 min of headroom"},
		{name: "job timeout under the Go deadline", ci: strings.Replace(mutationCI, "timeout-minutes: 155", "timeout-minutes: 100", 1), mk: mutationMakefile, want: "must fire first"},
		{name: "job headroom fractional and short", mk: strings.Replace(mutationMakefile, "-timeout 30m -run '$(SHARD_1_TESTS)'", "-timeout 30m59s -run '$(SHARD_1_TESTS)'", 1), want: "must be at least the Go deadline"},
		{name: "job timeout dropped", ci: strings.Replace(mutationCI, "    timeout-minutes: 35\n", "", 1), want: "an explicit integer"},
		{name: "job timeout fractional", ci: strings.Replace(mutationCI, "timeout-minutes: 35", "timeout-minutes: 35.5", 1), want: "an explicit integer"},
		{name: "zero go timeout with a unit disables the deadline", mk: strings.Replace(mutationMakefile, "-timeout 10m", "-timeout 0s", 1), want: "not a positive duration"},
		{name: "zero go timeout without a unit", mk: strings.Replace(mutationMakefile, "-timeout 10m", "-timeout 0", 1), want: "not a positive duration"},
		{name: "-timeout without a unit on a job's target", mk: strings.Replace(mutationMakefile, "-timeout 30m", "-timeout 30", 1), want: "reads like a typo"},
		// The three review probes: each was green against the
		// flag-scanning guard, and each must be a shape refusal now.
		{name: "proofs recipe without the integration tag", mk: strings.Replace(mutationMakefile, "integration-proofs:\n\t$(GO) test -tags integration", "integration-proofs:\n\t$(GO) test", 1), want: "target integration-proofs: the recipe must expand to exactly"},
		{name: "proofs recipe carries -skip beside -run", mk: strings.Replace(mutationMakefile, "-run '$(PROOF_TESTS)' ./test/integration/...", "-run '$(PROOF_TESTS)' -skip '$(PROOF_TESTS)' ./test/integration/...", 1), want: "target integration-proofs: the recipe must expand to exactly"},
		{name: "shell tail on a shard recipe", mk: strings.Replace(mutationMakefile, "-run '$(SHARD_1_TESTS)' ./test/integration/...", "-run '$(SHARD_1_TESTS)' ./test/integration/... && go test ./test/integration/...", 1), want: "target integration-core-1: the recipe must expand to exactly"},
		// Older traps, refused by the same anchor.
		{name: "second -timeout on the line", mk: strings.Replace(mutationMakefile, "-timeout 10m", "-timeout 10m -timeout 0", 1), want: "target test: the recipe must expand to exactly"},
		{name: "unknown go test flag in the recipe", mk: strings.Replace(mutationMakefile, "-timeout 10m", "-timeout 10m -json", 1), want: "target test: the recipe must expand to exactly"},
		{name: "recipe without a package pattern", mk: strings.Replace(mutationMakefile, "-timeout 10m ./...", "-timeout 10m", 1), want: "target test: the recipe must expand to exactly"},
		{name: "go test without an explicit -timeout", mk: strings.Replace(mutationMakefile, " -timeout 10m", "", 1), want: "target test: the recipe must expand to exactly"},
		{name: "two recipe lines in one go-test target", mk: strings.Replace(mutationMakefile, "\t$(GO) test -timeout 10m ./...\n", "\t$(GO) test -timeout 10m ./...\n\t$(GO) test -timeout 10m ./test/integration/...\n", 1), want: "must expand to exactly one recipe line"},
		{name: "build target quietly runs go test", mk: strings.Replace(mutationMakefile, "$(GO) build -o bin/x ./cmd/x", "$(GO) test ./cmd/x", 1), want: "sits outside the deadline hierarchy"},
		{name: "shard filter unquoted", mk: strings.Replace(mutationMakefile, "-run '$(SHARD_1_TESTS)'", "-run $(SHARD_1_TESTS)", 1), want: "must be a single-quoted anchored alternation"},
		{name: "shard -run dropped from the recipe", mk: strings.Replace(mutationMakefile, " -run '$(SHARD_1_TESTS)'", "", 1), want: "target integration-core-1: the recipe must expand to exactly"},
		{name: "an empty shard", mk: strings.Replace(mutationMakefile, "-run '$(SHARD_3_TESTS)'", "-run ''", 1), want: "the -run filter is empty"},
		{name: "proofs filter diverges from the pinned pattern", mk: strings.Replace(mutationMakefile, "-run '$(PROOF_TESTS)'", "-run '^TestOther$$'", 1), want: "target integration-proofs: the recipe must expand to exactly"},
		// The shard partition.
		{name: "a test in two shards", mk: strings.Replace(mutationMakefile, "SHARD_2_TESTS := ", "SHARD_2_TESTS := ^TestShardFour$$|", 1), want: "is assigned to both"},
		{name: "a test in no shard", mk: strings.Replace(mutationMakefile, "|^TestShardTwoB$$", "", 1), want: "is in no shard"},
		{name: "a shard naming no real test", mk: strings.Replace(mutationMakefile, "^TestShardThree$$", "^TestNoSuchTest$$", 1), want: "which is no test in this package"},
		{name: "a dropped shard target", mk: strings.Replace(mutationMakefile, "integration-core-2:\n\t$(GO) test -tags integration -count=1 -v -timeout 30m -run '$(SHARD_2_TESTS)' ./test/integration/...\n\n", "", 1), want: "shard 2 is missing its target"},
		{name: "shard deadline under the content floor, headroom intact", mk: strings.Replace(mutationMakefile, "-timeout 30m -run '$(SHARD_2_TESTS)'", "-timeout 10m -run '$(SHARD_2_TESTS)'", 1), want: "shard content floor"},
		{name: "a proof the guard pins is no real test", known: lostProof, want: "the guard's proofNames and the package's tests must move together"},
		{name: "split target renamed in the Makefile", mk: strings.Replace(mutationMakefile, "integration-core-2:", "integration-lite:", 1), want: "shard 2 is missing its target"},
		// The matrix shape: pinned whole, so a leg cannot vanish or
		// duplicate behind an unchanged values list.
		{name: "dropped matrix value", ci: strings.Replace(mutationCI, "shard: [1, 2, 3, 4]", "shard: [1, 2, 3]", 1), mk: mutationMakefile, want: "the matrix must be exactly one key"},
		{name: "a fifth matrix value", ci: strings.Replace(mutationCI, "shard: [1, 2, 3, 4]", "shard: [1, 2, 3, 4, 5]", 1), mk: mutationMakefile, want: "the matrix must be exactly one key"},
		{name: "a matrix exclusion removes a leg", ci: strings.Replace(mutationCI, "shard: [1, 2, 3, 4]", "shard: [1, 2, 3, 4]\n        exclude:\n          - shard: 4", 1), mk: mutationMakefile, want: "the matrix must be exactly one key"},
		{name: "fail-fast flips to true", ci: strings.Replace(mutationCI, "fail-fast: false", "fail-fast: true", 1), mk: mutationMakefile, want: "strategy.fail-fast must be `false`"},
		{name: "a shard leg gains a step-level if:", ci: strings.Replace(mutationCI, "      - run: make integration-core-${{ matrix.shard }}", "      - if: github.event_name != 'schedule'\n        run: make integration-core-${{ matrix.shard }}", 1), mk: mutationMakefile, want: "the nightly must keep covering the full suite"},
		// Worker independence: the wrappers alone aggregate, and only
		// the shard job is a matrix. Both probes passed the guard
		// before these pins existed.
		{name: "a worker needs another worker", ci: strings.Replace(mutationCI, "  lint-unit:\n    runs-on: ubuntu-latest", "  lint-unit:\n    needs: [core-shard]\n    runs-on: ubuntu-latest", 1), mk: mutationMakefile, want: "a worker must carry no `needs:`"},
		{name: "a plain worker behind a matrix", ci: strings.Replace(mutationCI, "  integration-proofs:\n    runs-on: ubuntu-latest", "  integration-proofs:\n    strategy:\n      matrix:\n        copy: [1, 2]\n    runs-on: ubuntu-latest", 1), mk: mutationMakefile, want: "a plain worker must carry no `strategy:`"},
		// The wrapper verdict: each false-green shape is its own
		// refusal.
		{name: "a wrapper's job-level always() removed", ci: strings.Replace(mutationCI, "    if: always()\n    runs-on: ubuntu-latest\n    timeout-minutes: 5", "    runs-on: ubuntu-latest\n    timeout-minutes: 5", 1), mk: mutationMakefile, want: "GitHub accepts a conditionally skipped required job"},
		{name: "the verdict step replaced with an unconditional exit 0", ci: strings.Replace(mutationCI, "if: always()\n        run: |\n", "if: always()\n        run: |\n          exit 0\n", 1), mk: mutationMakefile, want: "the verdict step must be the pinned battery verdict"},
		{name: "a wrapper's needs reduced below the three workers", ci: strings.Replace(mutationCI, "needs: [lint-unit, core-shard, integration-proofs]", "needs: [lint-unit, integration-proofs]", 1), mk: mutationMakefile, want: "needs must be exactly the three workers"},
		{name: "a wrapper's display name changed off its required context", ci: strings.Replace(mutationCI, "    name: integration core (Docker)\n", "    name: core battery\n", 1), mk: mutationMakefile, want: "ruleset 29592739 requires that context string"},
		{name: "a merge key merges shared keys into a wrapper", ci: strings.Replace(mutationCI, "  lint-verdict:\n    name: lint and unit tests", "  lint-verdict:\n    <<: *wrapper-base\n    name: lint and unit tests", 1), mk: mutationMakefile, want: "GitHub's workflow parser rejects merge keys"},
		{name: "a worker regains a display name that collides with a required context", ci: strings.Replace(mutationCI, "  lint-unit:\n    runs-on: ubuntu-latest", "  lint-unit:\n    name: integration core (Docker)\n    runs-on: ubuntu-latest", 1), mk: mutationMakefile, want: "a worker must carry no display"},
		{name: "the shard matrix job's display name changed", ci: strings.Replace(mutationCI, "    name: integration core shard ${{ matrix.shard }} (Docker)\n", "    name: core ${{ matrix.shard }}\n", 1), mk: mutationMakefile, want: "so each leg's check name carries its shard number"},
		{name: "continue-on-error added to a job", ci: strings.Replace(mutationCI, "  core-shard:\n    name:", "  core-shard:\n    continue-on-error: true\n    name:", 1), mk: mutationMakefile, want: "nothing may mask a worker failure"},
		// The workflow wiring, as before.
		{name: "artifact upload step appears", ci: strings.Replace(mutationCI, "      - run: make integration-core-${{ matrix.shard }}", "      - uses: actions/upload-artifact@ffff # v9\n      - run: make integration-core-${{ matrix.shard }}", 1), mk: mutationMakefile, want: "cluster-admin kubeconfigs"},
		{name: "lint-unit's run step replaced by a bare go test", ci: strings.Replace(mutationCI, "run: make build test", "run: go test ./...", 1), mk: mutationMakefile, want: "run step 1 must be `make build test`"},
		{name: "shard step no longer runs the shard target", ci: strings.Replace(mutationCI, "run: make integration-core-${{ matrix.shard }}", "run: make integration", 1), mk: mutationMakefile, want: "run step 2 must be `make integration-core-${{ matrix.shard }}`"},
		{name: "job gains an if:", ci: strings.Replace(mutationCI, "  integration-proofs:\n    runs-on: ubuntu-latest", "  integration-proofs:\n    if: github.event_name != 'schedule'\n    runs-on: ubuntu-latest", 1), mk: mutationMakefile, want: "the nightly covers the full suite"},
		{name: "proof step skipped on the nightly", ci: strings.Replace(mutationCI, "      - run: make integration-proofs", "      - if: github.event_name != 'schedule'\n        run: make integration-proofs", 1), mk: mutationMakefile, want: "the nightly must keep covering the full suite"},
		{name: "nightly trigger dropped", ci: strings.Replace(mutationCI, "  schedule:\n    - cron: \"17 4 * * *\"\n", "", 1), mk: mutationMakefile, want: "schedule is missing"},
		{name: "permissions escalated", ci: strings.Replace(mutationCI, "contents: read", "contents: write", 1), mk: mutationMakefile, want: "exactly contents: read"},
		{name: "proofs job dropped from the workflow", ci: strings.Replace(mutationCI, `  integration-proofs:
    runs-on: ubuntu-latest
    timeout-minutes: 155
    steps:
      - run: docker logout
      - run: make integration-proofs
`, "", 1), mk: mutationMakefile, want: "job integration-proofs is missing"},
		{name: "a wrapper job dropped from the workflow", ci: strings.Replace(mutationCI, wrapperFixture("core-verdict", "integration core (Docker)"), "", 1), mk: mutationMakefile, want: "job core-verdict is missing"},
		{name: "the proofs collapsed into the shard job", ci: strings.Replace(
			strings.Replace(mutationCI, `  integration-proofs:
    runs-on: ubuntu-latest
    timeout-minutes: 155
    steps:
      - run: docker logout
      - run: make integration-proofs
`, "", 1),
			"run: make integration-core-${{ matrix.shard }}", "run: make integration-core-${{ matrix.shard }} integration-proofs", 1), want: "job integration-proofs is missing"},
		{name: "an extra job the guard does not know", ci: strings.Replace(mutationCI, "  lint-unit:", "  extra-job:\n    runs-on: ubuntu-latest\n    timeout-minutes: 15\n    steps:\n      - run: make integration\n\n  lint-unit:", 1), mk: mutationMakefile, want: "matches no job the guard knows"},
		{name: "the logout pre-step dropped from the shard worker", ci: strings.Replace(mutationCI, "      - run: docker logout\n      - run: make integration-core-${{ matrix.shard }}", "      - run: make integration-core-${{ matrix.shard }}", 1), mk: mutationMakefile, want: "must run exactly the pinned run step(s)"},
		{name: "the logout pre-step moved after the target step", ci: strings.Replace(mutationCI, "      - run: docker logout\n      - run: make integration-core-${{ matrix.shard }}", "      - run: make integration-core-${{ matrix.shard }}\n      - run: docker logout", 1), mk: mutationMakefile, want: "the pre-step ordering is pinned"},
		{name: "the logout pre-step added to the TLS worker, which needs no pull", ci: strings.Replace(mutationCI, "  integration-tls:\n    runs-on: ubuntu-latest\n    timeout-minutes: 15\n    steps:\n      - run: make integration-tls", "  integration-tls:\n    runs-on: ubuntu-latest\n    timeout-minutes: 15\n    steps:\n      - run: docker logout\n      - run: make integration-tls", 1), mk: mutationMakefile, want: "must run exactly the pinned run step(s)"},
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
			known := mutationKnown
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
