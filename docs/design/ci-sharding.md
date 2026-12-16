# 19. Parallelize the Docker-gated CI battery — design record (§19)

Added 2026-12-16 (ci-parallel round). History:
docs/agent-worklog/ci-sharding.md. The deadline hierarchy, the failure
diagnostics, and the staged placement are §18's; this record only adds
the sharding.

## The problem

The green PR battery runs 64 minutes, and one job owns almost all of
it: `integration core (Docker)` held 64 m 12 s in the baseline run
(2026-12-16, run 49757584125). The suite inside that job is serial —
one runner, one Docker daemon, one test at a time. Full test signal on
every PR (shift-left) is the standing commitment; the serial execution
is the cost. The fix is to shard the core across GitHub-hosted runners
(public repo: hosted standard jobs are free, ~20 concurrent). Lint-unit
(2 m) and the proofs (15.5 m) already run beside the core, so the core
is the only lever that moves the battery's wall clock.

Non-goals: sharding lint-unit or the proofs; any suite change for speed
(caching, shared clusters, fewer installs); self-hosted or larger
runners; ruleset or required-context changes; edits to other
workflows; any change to the nightly cadence or the pinned-input
determinism signal.

## The measurement (2026-12-16, run 49757584125)

Source: the `integration core (Docker)` job's `go test -v` log (green,
branch cidiag-round, commit 1d19b3e). The commit's test set is
identical to main abcd4b7 — the test-function lists diff empty. The
suite is serial (no `t.Parallel`), so shard content is additive.

| slice | duration |
|---|---|
| per-test sum, 46 top-level tests (43 tagged core + 3 untagged contract) | 3820.2 s = 63.67 m |
| test step wall (compile + run) | 3840.2 s |
| job wall | 3852 s = 64 m 12 s |

The ~20 s between the sum and the step is the tagged test binary's
compile plus framework overhead. The ~12 s outside the step is
checkout and setup-go. The sum reconciles with the job wall clock, and
the run's `ok` line totals 3820.212 s — the per-test sum is exact.

One caveat the serial numbers carry: a single daemon served all 46
tests, so every image was pulled once per job. Each shard's daemon
starts cold and pays costs its serial number does not include — the
node-image pull (~1 m hosted) in its first cluster-creating test, and
re-pulls of layer-image families another test pulled first (the MCO
images: shard 1 pulls them for the floor test, shard 3 pulls them
again for its machine-config pair). These allowances are estimates
until the first hosted sharded run records them (increment 3).

Variance cross-check: between the two runs of this suite —
49688400819 (red — the 60 m Go deadline killed it with two of its 46
tests unrun, one mid-run, one never started) and 49757584125, seven
hours apart — no cluster-bound test (≥ 30 s) moved more than +18 %,
the worst upward movers being the green-sidecar image-override create
(+12.4 %) and, in the proofs job, the StackRox proof (+14.5 %). The
floor test is stable at 961 s in both. Run 49568429343
(green, an older commit's single-job suite) agrees on shared tests.
The full per-test table below carries the cross-run max per test; the
sums over the final assignment give the per-shard worst case.

## The balance: four shards

The floor is a single test:
`TestImageOverridesRedMachineConfigOperatorCreate`, 961 s. It pulls the
origin-MCO override image into the node and waits out the refusal, and
no partition can put any shard under that test's own duration. So
~16 m is the wall-clock floor of any shard count.

Four shards put every shard at the floor. The measured core content
(63.67 m) divides into 15.87–16.02 m per shard. Three shards balance
at 21.1–21.4 m of content per shard (LPT over the same durations) —
23–25 m once overhead and cold-start land, the bar gone. Five or more
cannot beat the 16 m floor (at N=5 LPT still leaves the floor test's
shard the maximum) and buy nothing for a runner each.

The assignment: longest-processing-time over the measured durations —
sort descending, fill the least-loaded shard — with the floor test's
shard also taking the three untagged contract tests (0.24 s, no
Docker, and re-validating the same workflow in every shard would be
redundant: lint-unit runs them too). Re-balance the same way from a
fresh hosted run's `-v` log whenever tests are added: edit the shard
variables (below), nothing else.

| shard | tests | measured | cross-run max |
|---|---:|---:|---:|
| 1 | 4 | 16.02 m | 16.02 m |
| 2 | 11 | 15.89 m | 16.02 m |
| 3 | 22 | 15.87 m | 16.84 m |
| 4 | 9 | 15.89 m | 16.17 m |

Union of the four shards plus the proofs is every test in the package,
each exactly once (asserted against the package's test functions; the
per-test table below records the assignment).

## Job structure

Three workers run the battery; three wrappers own the required
contexts. The round item in PLAN.md §7 is binding: the three exact
context names keep "reporting from wrapper jobs over the shard
matrix" — never from a direct job, never from a worker.

```yaml
  core-shard:
    name: integration core shard ${{ matrix.shard }} (Docker)
    runs-on: ubuntu-latest
    timeout-minutes: 35
    strategy:
      fail-fast: false
      matrix:
        shard: [1, 2, 3, 4]
    steps:                       # checkout + setup-go, SHA-pinned, as today
      - name: Run the integration core shard
        run: make integration-core-${{ matrix.shard }}

  lint-verdict:                  # core-verdict and proofs-verdict:
    name: lint and unit tests    # identical, except their name: lines
    needs: [lint-unit, core-shard, integration-proofs]
    if: always()
    runs-on: ubuntu-latest
    timeout-minutes: 5
    steps:
      - name: Aggregate the battery verdict
        if: always()
        run: |
          if [ "${{ needs.lint-unit.result }}" != "success" ]; then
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
```

- The workers `lint-unit` and `integration-proofs` keep their ids,
  steps, and budgets exactly as today, minus their `name:` lines: the
  required context strings move to the wrappers, and no two jobs may
  own one context. `core-shard` (matrix, four legs): each leg is a
  plain `make integration-core-N` on its own ephemeral runner and
  Docker daemon. Its pinned display name
  `integration core shard ${{ matrix.shard }} (Docker)` carries the
  shard number, so no shard leg can collide with a required context.
- The wrappers — `lint-verdict`, `core-verdict`, `proofs-verdict` —
  own the required contexts `lint and unit tests`,
  `integration core (Docker)`, `integration proofs (Docker)`. They
  are identical except `name:`: each needs all three workers, always
  runs (`if: always()`), and runs one verdict step (also
  `if: always()`) that succeeds only when every worker's aggregate
  result is exactly `success`. Each checks out nothing, uses no
  actions, holds no secrets.
- Each required context is therefore the whole battery's verdict: no
  worker failure, cancellation, or unexpected skip can leave a
  required check green or unreported. Ruleset 29592739 keeps binding
  the three exact context names to the Actions app, so main protection
  stays satisfiable with no ruleset change. Every job inherits the
  workflow's three triggers (`pull_request`, `workflow_dispatch`,
  `schedule`), so the nightly runs the same sharded battery.

### The wrapper verdict (binding)

A wrapper must run a verdict step, never express the verdict as a
wrapper skip: GitHub accepts conditionally skipped required jobs, and
that false-greens. Hence the pinned `if: always()` at both the job and
the step — the job runs whatever the workers did, and the step is the
only thing that can set the context's verdict.

- Succeed only when all three of `needs.lint-unit.result`,
  `needs.core-shard.result`, and `needs.integration-proofs.result`
  are exactly `success` — GitHub's own aggregates (for the matrix,
  over all four legs), not a matrix output (a last-written output is
  not proof of anything). Each required context is then the whole
  battery's verdict.
- Fail on any worker failure, cancellation, or unexpected skip
  (`failure`, `cancelled`, `skipped` all fail the step, naming the
  worker and its result). The empty-selection allowance (aggregate
  `skipped` on a deliberately empty matrix) is deliberately not
  implemented: sharding always runs all shards, so a skipped aggregate
  is unexpected and must fail.
- A wrapper whose `needs` shrinks — `proofs-verdict` dropping the
  matrix, say — would hold its context green while the sharded core
  burns. The guard pins each wrapper's `needs` to exactly the three
  workers.
- No `continue-on-error` anywhere; nothing may mask a worker failure.
- A force-cancel need not produce a wrapper verdict. Merging must stay
  blocked in that case — the placement verifies it (the required
  contexts never report success on a cancelled run).
- `lint and unit tests` stays unconditional twice over: its worker is
  a plain job (no `if:`, no `needs:`) that runs on every trigger, and
  its wrapper's only condition is the pinned `always()` — never a skip
  condition.

`fail-fast: false` is a deliberate choice: a red battery reports every
failing shard, not just the first. The cost is bounded (at most four
shards × their budgets) and paid only on red. must-4 holds either way —
each shard is a plain `go test` run whose Go deadline names the running
test.

## Budgets

| job | runs | Go deadline | timeout-minutes |
|---|---|---|---|
| lint-unit (worker) | `make build test` | 10m | 15 |
| core-shard (worker, ×4) | `make integration-core-N` | 30m | 35 |
| integration-proofs (worker) | `make integration-proofs` | 150m | 155 |
| the wrappers (×3) | verdict step, no go test | — | 5 |

Per shard, measured content is 15.87–16.02 m and the cross-run worst
case is 16.84 m. The cold-start allowance above is one additive
budget — the ~1 m node-image pull every shard makes plus up to 3 m of
re-pulled layer families where its tests overlap another leg's —
4 m at the top. The 30 m Go deadline covers all of that with room for
pull variance and the ≤2 m failure-diagnostics capture on a red run,
while a hang still reports by Go's own deadline at 30 m. The job's
35 m never fires first (§18's hierarchy; the 5 m headroom is pinned by
the contract test). A deadline under its own content greens nothing,
so the guard adds a content floor for the shard targets: 21 m, the
cross-run worst content (16.84 m) plus the 4 m cold-start upper
allowance. The wrappers run no go test, and their 5 m meets the
guard's headroom floor for a zero-Go-deadline job.

## Concurrency and wall clock

One battery is 9 job instances but never more than 6 concurrent: the
three workers — lint-unit, integration-proofs, and the four core-shard
legs — run together, and the wrappers need all three, so they run only
after the last worker finishes, seconds each. Two overlapping
batteries peak at 12; a third at 18 — under the ~20 hosted standard
jobs, and the nightly (04:17 UTC) rarely overlaps a human's PR.

Expected wall clock: the slowest shard carries ~16 m of content
(cross-run worst 16.84 m), ~0.6 m of job overhead (checkout,
setup-go, the tagged binary's compile, teardown — ~32 s measured in
the baseline), and the cold-start allowance (the same additive budget
as the floor: ~1 m node-image pull plus up to 3 m of re-pulls where
its families overlap another leg's): expected ~18 m, upper estimate
~21 m. The proofs (15.5 m from job start to the ok line in the
baseline, 15.8 m in the red run's green proofs job — their own cold
start already inside both) and lint (2 m) finish under it, and the
wrappers add seconds after the last worker. Expected battery ~19 m,
upper estimate ~22 m — the <25 m bar holds. The three contexts report
together at battery end, so PR merge latency is unchanged: the core
was always the long pole. These are estimates from serial data; the
first hosted sharded run is the proof and the retune point.

## Nightly and determinism

Unchanged. The union of the four shard patterns plus the proofs
pattern is every test in the package, each exactly once, so the
nightly covers the full suite exactly as before. Its green remains the
determinism signal for the pinned inputs (node image, OLM release, CO
catalog), none of which sharding touches.

## Security posture

Unchanged — §18's standing constraints all still hold: SHA-pinned
actions only; `permissions: contents: read` and no job grants more;
plain `pull_request`, never `pull_request_target`; no secrets on
test jobs; nothing uploads artifacts. The wrappers use no actions at
all — no checkout, no setup step, one shell verdict each.

What the contract guard enforces of this: the trigger set, the
workflow-level permission grant, the upload-artifact ban, and the
whole job structure above. It does not check SHA pins, job-level
permission grants, or secret references — those are review-enforced.
Before placement the orchestrator re-reviews them explicitly:
job-level `permissions` on every job and `persist-credentials: false`
on every checkout.

## The Makefile and the guard (increment 2)

- `SHARD_1_TESTS` … `SHARD_4_TESTS`: per-shard anchored alternations,
  the same make-escaped shape as `PROOF_TESTS`. Four targets:
  `integration-core-1` … `integration-core-4`, each
  `go test -tags integration -count=1 -v -timeout 30m -run '$(SHARD_N_TESTS)' ./test/integration/...`.
  The old `integration-core` target is deleted (no wrapper job runs a
  make target, so the target would be dead weight the guard cannot
  pin). `make integration` (the full local suite, 180 m) and
  `make integration-proofs` are unchanged. One command runs one shard
  locally: `make integration-core-2`.
- Two standing comments are corrected in the same increment. The
  Makefile's note on run 49688400819 says it went one test short — it
  went two (the deadline killed TestCreateWithDuplicatedWatchedNamespaces
  at 23 s mid-run; TestServiceCALayer never started). The staged
  workflow's header keeps the standing posture block minus the dead
  `BRIEF §10.3` pointer (removed from the BRIEF in 5af4410); the
  shift-left contract lives in the header itself.
- Re-balancing edits the shard variables alone. The guard does not pin
  shard contents: it expands each shard target through `make -n`,
  requires the pinned token shape with the filter slot a single-quoted
  anchored alternation, parses the names, and enforces the partition
  against the package's real test functions — union over shards plus
  proofs is every test, pairwise disjoint, no shard empty. An
  unassigned new test fails lint-unit in seconds naming the test. A
  doubly-assigned one names both shards.
- The guard pins structure, not contents: the matrix is exactly one
  key, `shard`, with the values `[1, 2, 3, 4]` — a dropped value
  strands a shard's tests, a fifth names a target that need not
  exist, and an exclude entry removes a leg without changing the
  list; each shard leg runs exactly
  `make integration-core-${{ matrix.shard }}`; `fail-fast: false`
  pinned; the fixed job set grows to {lint-unit, core-shard,
  integration-proofs, lint-verdict, core-verdict, proofs-verdict};
  `lint-unit` and `integration-proofs` carry no display `name:`, no
  `if:`, and no `strategy:` (a worker name can collide with a
  required context; a matrix on a plain worker runs its steps once
  per leg and breaks the exact-once partition), while `core-shard`'s
  display name is pinned to the shard-numbered string above; no
  worker carries `needs:` — the wrappers alone aggregate, and a
  worker that needs another is skipped when it burns, dropping its
  tests from a red run; each wrapper's display `name:` is pinned to
  its exact required context string, its `needs` pinned to exactly
  the three workers, and its two `always()` literals and verdict-step
  text pinned (one text — one anchored `steps:` list in the workflow
  file, aliased by the other two wrappers). The no-`if:` rule keeps
  holding everywhere except the wrappers' pinned `always()` literals;
  `continue-on-error` appears nowhere. The shard targets carry the
  21 m content floor from the budget section beside §18's headroom
  rule.
- Mutation cases, each refusing with its own message: a test in two
  shards; a test in no shard; a shard naming no real test; an empty
  shard; a dropped shard target; a dropped matrix value (the excluded
  shard's tests never run); a fifth matrix value; a matrix exclusion
  (same values list, one leg fewer); a shard leg with a step-level
  `if:`; a wrapper's `if:` removed (the verdict-as-skip false-green
  shape); the verdict step replaced with an unconditional exit 0; a
  wrapper's `needs` reduced below the three workers (a green context
  over a burning battery); a wrapper's display name changed off its
  required string; a worker regaining a display name that collides
  with a required context; the shard matrix job's display name
  changed off its shard-numbered string; a shard's Go deadline set
  under the 21 m content floor while its timeout-minutes still clears
  deadline plus headroom; `continue-on-error` added to any job; a
  worker that needs another worker (its tests skipped whenever the
  dependency burns); a plain worker behind a matrix (its steps run
  once per leg, running its share of the suite twice); an
  unknown job; a wrapper job dropped (its context can no longer
  report); a YAML merge key in the workflow text (yaml.v3 folds `<<:`
  while GitHub's parser rejects it — without the refusal the guard
  would stay green on a workflow GitHub cannot run).
- Standing docs that the new shape stales are updated in the same
  increment: §18's budget table (the core row becomes the wrappers and
  the shards), PLAN.md §2's CI-cadence row and §5's duration mention.

## Staged placement and hosted proof (increment 3)

Same mechanism as §18: workflow nodes cannot edit `.github` — the
session protection refuses it — so the new ci.yaml was authored at
`tools/ci/workflow-staging.yaml`, and the contract test preferred
the staged copy while both existed. The placement was a
normal-session move (this round never merges to main itself):

    git mv -f tools/ci/workflow-staging.yaml .github/workflows/ci.yaml

The `-f` overwrites the tracked old workflow; the staging path must
not survive the move. The committing session pushed `ci-parallel`
and opened draft PR #15 (commit 4888408). The follow-up commit on
the branch flipped the contract test's `readCIWorkflow` to the
placed file alone: a staging copy existing — or reappearing — beside
the live workflow is a refusal naming both paths, never a silent
shadow of the file GitHub runs.

The hosted battery is the proof: green, wall clock under ~25 m, with
the run URL and timings recorded in docs/agent-worklog/ci-sharding.md.
Two red-path checks on hosted runs: a failing shard must redden all
three required contexts (merging blocked, the failing shard still
named by its own check), and a force-cancelled run must leave merging
blocked.

## Per-test durations (the assignment record)

`49757584125 (s)` is the 2026-12-16 baseline run (core job 64 m 12 s,
proofs job 15 m 32 s). `max (s)` is the slowest of every hosted run
that ran the test (49757584125, 49688400819, 49568429343). Shard is
the assignment the balance section derives; a shard-1 row's contract
tests are the untagged `ci_contract_test.go` tests (0.24 s together).

| test | 49757584125 (s) | max (s) | shard |
|---|---:|---:|---|
| `TestImageOverridesRedMachineConfigOperatorCreate` | 961.08 | 961.08 | 1 |
| `TestStackRoxSensorRoleDiscovery` | 491.56 | 563.06 | proofs |
| `TestComplianceOperatorFitness` | 416.84 | 416.84 | proofs |
| `TestCreateCountThreeConcurrent` | 385.45 | 385.45 | 2 |
| `TestImageOverridesGreenSidecarCreate` | 305.06 | 342.76 | 3 |
| `TestCreateWithMonitoringLayer` | 295.97 | 303.04 | 4 |
| `TestImageOverridesGreenServiceCAOperatorCreate` | 249.51 | 251.71 | 4 |
| `TestMachineConfigLayer` | 239.23 | 239.23 | 3 |
| `TestCreateDefaultCountFullProfileAndVerify` | 220.58 | 224.92 | 2 |
| `TestMachineConfigLayerWithWorkerNode` | 217.32 | 233.84 | 3 |
| `TestServiceCALayer` | 203.46 | 207.07 | 4 |
| `TestCreateWithRouteShimLayer` | 82.74 | 82.74 | 2 |
| `TestSameNameReplacementRejected` | 64.37 | 64.37 | 2 |
| `TestCreateDeleteLifecycleMinimal` | 64.23 | 68.04 | 4 |
| `TestRouteShimWithoutPlatformObjects` | 62.41 | 64.98 | 2 |
| `TestCreateWithPlatformObjectsLayer` | 55.17 | 55.17 | 3 |
| `TestCreateWithConfigOpenshiftAndNodeLabels` | 52.25 | 52.25 | 4 |
| `TestCreateWithSCCAdmissionLayer` | 51.73 | 51.73 | 2 |
| `TestCreateWithOpenshiftAPICRDsLayer` | 50.70 | 51.14 | 3 |
| `TestCreateWithOLMLayer` | 47.80 | 47.80 | 4 |
| `TestInterruptedCreateReplacementRejected` | 46.02 | 46.02 | 2 |
| `TestCreateWithDuplicatedWatchedNamespaces` | 39.02 | 39.78 | 3 |
| `TestSecondCreateWithoutCacheAndNetwork` | 36.74 | 39.38 | 3 |
| `TestFailedCreateCleanupLeavesNothing` | 33.05 | 33.05 | 4 |
| `TestLayerFailureRetryConvergesSameInstance` | 31.04 | 32.07 | 2 |
| `TestDaemonPreflightBoundedQueryFailsClosed` | 5.51 | 5.51 | 3 |
| `TestAssertRuleGroupLoadedRetriesTransientFailure` | 5.01 | 5.01 | 2 |
| `TestDaemonPreflightWedgedStoreQueryWarnsOnly` | 5.00 | 5.00 | 4 |
| `TestFailureDiagnosticsBoundsAndOrder` | 3.52 | 3.52 | 3 |
| `TestAssertRuleGroupLoadedDeadlineNamesLoadedGroups` | 2.00 | 2.00 | 4 |
| `TestAssertRuleGroupLoadedDeadlineNamesReadError` | 2.00 | 2.00 | 2 |
| `TestAssertRuleGroupLoadedBoundsStalledRead` | 2.00 | 2.00 | 2 |
| `TestCIContractMutations` | 0.23 | 0.30 | 1 |
| `TestCIContractHolds` | 0.01 | 0.01 | 1 |
| `TestTruncateCutsAndMarks` | 0.00 | 0.00 | 3 |
| `TestSummarizePodsNamesPullProblems` | 0.00 | 0.00 | 3 |
| `TestSummarizePodsCannotHidePullFailures` | 0.00 | 0.00 | 3 |
| `TestSummarizeEventsBoundsAndTruncates` | 0.00 | 0.00 | 3 |
| `TestParseDockerSize` | 0.00 | 0.00 | 3 |
| `TestHostDiskHeadroomAdvisory` | 0.00 | 0.00 | 3 |
| `TestDaemonPreflightWarnsOnLowHostDisk` | 0.00 | 0.00 | 3 |
| `TestDaemonPreflightWarnsOnForeignSuiteToken` | 0.00 | 0.00 | 3 |
| `TestDaemonPreflightShortCircuitsOnOrphan` | 0.00 | 0.00 | 3 |
| `TestDaemonPreflightOrphanRemedyRejectsUnscopedDelete` | 0.00 | 0.00 | 3 |
| `TestDaemonPreflightIgnoresForeignPrefixes` | 0.00 | 0.00 | 3 |
| `TestDaemonPreflightFailedVerdictNeverMutates` | 0.00 | 0.00 | 3 |
| `TestDaemonHeadroomNamesVolumeRemedy` | 0.00 | 0.00 | 3 |
| `TestReadCIWorkflowPaths` | 0.00 | 0.00 | 1 |
