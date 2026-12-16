# Parallelize the Docker-gated CI battery

Standing design: [docs/design/ci-sharding.md](../design/ci-sharding.md)
(§19). This file records the change events.

## 2026-12-16 — force-cancel probe: the wrappers never report, merging blocked by the unsatisfied ruleset (run_00mxq4lkp9_69590fc958de, branch ci-parallel)

**Status:** Committed on the round branch. Review P1 on the prior
pass: run 49818244516 was an ordinary `gh run cancel` — the ordinary
endpoint, not the force endpoint — and the entry below is corrected
in 2ef67b8. This pass force-cancels a fresh run and records the
state at its SHA.

- Probe — run 49825872729 at 2ef67b8 (docs-only tip, the battery
  unchanged):
  https://github.com/guzalv/kind-ocp/actions/runs/49825872729.
  All six workers started 14:56:08Z and were running when
  `gh run cancel --force 49825872729` was submitted at 14:56:32Z —
  acknowledgment "✓ Request to force cancel workflow 49825872729
  submitted.", exit 0. Every worker concluded CANCELLED at
  14:56:33Z (immediate kill, no grace) and the run at 14:56:34Z.
- Observed, and different from ordinary cancellation: the three
  always() wrappers were never scheduled. The SHA's check-runs API
  holds exactly six check runs — the workers, all github-actions,
  all conclusion cancelled — and zero for the required context
  names; the PR rollup at that head shows the same six. Run
  49818244516 (ordinary cancel) scheduled its wrappers after the
  cancellation and they reported FAILURE; force-cancel does not.
  The reviewer's concern was correct: ordinary cancellation's red
  wrappers do not prove the force case.
- Merging stays blocked, check-specifically: ruleset 29592739
  (ci-required-on-main, enforcement active) requires exactly
  "lint and unit tests", "integration core (Docker)",
  "integration proofs (Docker)" (integration_id 15368). At 2ef67b8
  none of the three exists as a check run, let alone SUCCESS — the
  ruleset is unsatisfied, so any non-bypass merge is refused. §19's
  allowance holds: a force-cancel need not produce a wrapper
  verdict as long as merging stays blocked.
- Exit condition: this commit's run — the new tip's — must be green
  (verified post-push, recorded by the gates against the live run).
  The prior tip's run 49819020173 (103c4b5) verified green, 9/9,
  20 m 55 s (createdAt 14:23:57Z → last job 14:44:52Z). Longest
  green run so far: 24 m 28 s (49802792989 at 116d9a8, 13:02:03Z →
  13:26:31Z). No green run has reached 25 m; the 788 re-shard item
  stays closed.
- Follow-up for a pass touching test/integration/ci_contract_test.go:
  review P2 (ENOTDIR refusal shape) and P3 (comment trim) remain.

## 2026-12-16 — red-path probes: failing shard and ordinary cancellation redden the required contexts (run_00mxq4lkp9_69590fc958de, branch ci-parallel)

**Status:** Committed on the round branch. Two probe commits pushed to
PR #15 and reverted; the restored tip is the revert commit 30a90dd
(empty tree diff against 79d99eb). Merging-blocked evidence is
GitHub's check data at the exact probe SHAs, not the draft's BLOCKED
mergeStateStatus: the CLI identity is the ruleset's PR bypass actor,
and a draft is BLOCKED regardless of checks.

- Failing shard — run 49814322100 at 4079a62:
  https://github.com/guzalv/kind-ocp/actions/runs/49814322100.
  The probe commit (4 insertions, one t.Fatalf) failed exactly one
  test, shard 2's TestAssertRuleGroupLoadedRetriesTransientFailure —
  the sole red in the leg's log; the guard, lint-unit, shards 1/3/4
  and the proofs worker all stayed green, fail-fast false letting
  every shard report. All three required contexts reported FAILURE
  with GraphQL CheckRun.isRequired(pullRequestNumber:15) = true —
  "lint and unit tests", "integration core (Docker)",
  "integration proofs (Docker)" — rollup FAILURE: the checks the
  ruleset requires on PR #15 all failed at the head SHA, so merging
  is blocked for any non-bypass actor. The verdict steps ran, not
  skipped ("battery red: the integration core shards reported
  failure"), and the failing shard stayed named by its own red check,
  "integration core shard 2 (Docker)". Wall clock 17 m 27 s
  (14:01:32Z → 14:18:59Z).
- Ordinary cancellation — run 49818244516 at 30a90dd, cancelled 95 s
  in: https://github.com/guzalv/kind-ocp/actions/runs/49818244516.
  The completed tool call was `gh run cancel` without `--force` —
  the ordinary cancel endpoint, not the force endpoint. All six
  workers concluded CANCELLED; the three required contexts still ran
  and reported FAILURE (isRequired = true, rollup FAILURE), the
  verdict step naming the cancelled workers ("battery red: the lint
  and unit tests worker reported cancelled"). Observed: GitHub
  scheduled the always() wrappers after the workers' cancellation,
  so an ordinary cancel reddens the contexts outright — stronger
  than the contract's allowance for a force-cancel, which only
  requires merging to stay blocked with the contexts never green.
  The required checks failed at the head SHA; merging stays blocked.
  The force-cancel probe (`gh run cancel --force`, a different
  endpoint) stays open; the entry above records it.
- Exit condition: the battery at the restored tip is byte-identical
  to 79d99eb, and this commit's run — the tip's latest — must be
  green (verified post-push, recorded by the gates against the live
  run).

## 2026-12-16 — hosted green proof: 19 m 57 s at the PR #15 tip (run_00mxq4lkp9_69590fc958de, branch ci-parallel)

**Status:** Committed on the round branch. Docs-only pass — evidence
recording; no code, workflow, or Makefile change.

- Evidence run 49805625516 — `pull_request` on PR #15 at e100ed7,
  the tip carrying the Lstat guard fix:
  https://github.com/guzalv/kind-ocp/actions/runs/49805625516.
  All 9 jobs green. Wall clock 19 m 57 s (createdAt 13:16:51Z →
  final job completed_at 13:36:48Z) — inside §19's ~19 m estimate,
  under the 25 m bar.
- Per-job: lint-unit 2 m 04 s; core shard 1 16 m 50 s, shard 2
  16 m 33 s, shard 3 15 m 53 s, shard 4 19 m 32 s (long pole);
  integration-proofs 14 m 42 s; wrappers — lint and unit tests 5 s,
  integration core 3 s, integration proofs 3 s, each reporting after
  all workers.
- The three required contexts report success at e100ed7 via the
  github-actions app: "lint and unit tests", "integration core
  (Docker)", "integration proofs (Docker)", beside the four shard
  checks and both worker checks.
- Corroboration: 49800152292 (4888408) 21 m 50 s and 49802792989
  (116d9a8) 24 m 28 s, both all-green (same measure: run createdAt →
  final job completed_at). The long pole moves between
  runs (shard 3: 24 m 16 s there, 15 m 53 s here) — hosted runtime
  variance; these timings alone do not show where the added time went.
  No green run reached 25 m; the
  conditional re-shard increment closes as not triggered.
- Follow-up for a pass touching test/integration/ci_contract_test.go:
  review P2 (ENOTDIR refusal shape) and P3 (comment trim) remain.

## 2026-12-16 — staging-probe review fix: any entry at the staging path refuses (run_00mxq4lkp9_69590fc958de, branch ci-parallel)

**Status:** Committed on the round branch. Review P1 on the flip:
the staging probe read the file, so a dangling symlink at the
staging path read as `ErrNotExist` — treated as absence — and a
directory there failed naming only the staged path.

- `readCIWorkflow`'s staging probe is `os.Lstat`: any entry at the
  staging path is the refusal naming both paths; only a clean
  `ErrNotExist` falls through; any other lookup error is the same
  refusal, also naming both paths. The placed-file side is
  unchanged.
- `TestReadCIWorkflowPaths` pins the two shapes the read-based
  probe mishandled: a dangling staging symlink beside the placed
  workflow, and a directory at the staging path. Both reuse
  refusalMustNameBoth. The 54 mutation cases are untouched.
- Red-green proof (throwaway detached worktree at 116d9a8, test
  edits only): the symlink probe reddened the old code by serving
  the placed body; the directory probe reddened it by omitting the
  placed path from the error.
- Design §18's contract-test paragraph now states the any-entry
  rule (lstat probe, only a missing entry falls through).

Verified under umask 0022: TestCIContractHolds,
TestReadCIWorkflowPaths, TestCIContractMutations 54/54 green —
tagged and untagged; `make build test`, `go vet` untagged and
`-tags integration`, `make lint` (0 issues), gofmt clean.

## 2026-12-16 — flip repair: TestCIContractHolds call order restored (run_00mxq4lkp9_69590fc958de, branch ci-parallel)

**Status:** Committed on the round branch; a4bc7e4 as pushed failed
its own guard.

- a4bc7e4 swept up a concurrent edit to the TestCIContractHolds call
  site — the arguments swapped against the unchanged (staged, placed)
  signature — so the pushed tip read the placed file as a "staging
  copy" and refused it: TestCIContractHolds red locally, lint-unit
  failure on run 49802215467 (cancelled as superseded).
- Repair: the call reads (stagedWorkflowPath, placedWorkflowPath)
  again; nothing else changes. Verified under umask 0022:
  TestCIContractHolds, TestCIContractMutations (54/54),
  TestReadCIWorkflowPaths green; go vet untagged and -tags
  integration; gofmt clean.
- B's evidence run is the post-repair push's run; 49802215467 never
  qualified.

## 2026-12-16 — placement landed (4888408, PR #15, recorded after the cancelled run) + the readCIWorkflow flip to the placed file (run_00mxq4lkp9_69590fc958de, branch ci-parallel)

**Status:** Both committed on the round branch. The placement landed
in a normal session after run run_00mxpzmxu4_4bb73c284022 was
cancelled at step 19 — this entry records it because the cancelled
run's entry was never written. Not merged; PR #15 stays draft.

### What
- Placement (4888408): `git mv -f tools/ci/workflow-staging.yaml
  .github/workflows/ci.yaml`; the staging path is gone, the branch
  pushed, draft PR #15 opened. First sharded run 49800152292 was
  in flight on that commit as this pass started.
- `test/integration/ci_contract_test.go`: `readCIWorkflow` serves
  the placed file alone. A staging copy at the old path is a
  refusal naming both paths — with the placed file present or not —
  and the staged body is never returned.
  `TestReadCIWorkflowPaths` pins all four shapes: staging alone,
  both present, placed alone (serves), neither. The file-header and
  function comments now state the placed-file-only contract.
- Docs: §19's staged-placement paragraph records the landed move
  and flip (and its "authored" typo); §18's record
  (docs/design/ci-failure-diagnostics.md) drops the stale
  staged-wins resolution wording and the stale "four go-test
  targets" count (seven since the sharding increment); PLAN.md §7
  splits the third sub-increment — placement+flip checked, the
  hosted green proof, the red-path probes, and the conditional
  re-shard left open.

### Why
A staging copy left beside the placed workflow would make the guard
validate a file GitHub never runs — the silent-shadow shape the
design record refuses. With the placement landed, preferring the
staged copy is no longer the move's convenience; it is a hole, and
the flip closes it with a refusal.

### How
`readCIWorkflow` reads the staged path first: any successful read
is the refusal; `ErrNotExist` falls through to the placed file; any
other read error fails closed. Neither file present fails naming
both paths. On this checkout the resolution is placed-serves —
`TestCIContractHolds` green against the placed file is that proof.

### Testing / verification
- `go test ./test/integration/ -run 'TestCIContractHolds|
  TestReadCIWorkflowPaths'` under umask 0022: green.
- `TestCIContractMutations`: 54/54 subtests refuse their breaks
  (counted from -v output).
- `make build test`, `go vet ./...`, `go vet -tags integration
  ./...`, `make lint` (0 issues), gofmt clean — all under umask
  0022.

### Follow-ups
- Hosted green proof on PR #15: the flip commit's pull_request run
  green, wall clock under 25 m, run URL and per-job timings here.
- Red-path probes: a single failing shard reddens all three
  required contexts; a force-cancelled run leaves merging blocked.
- Re-shard only if the green proof runs 25 m or more.

## 2026-12-16 — increment 3 (dev share): origin/main merged, merge-key refusal added; placement handed to a normal session (run_00mxpzmxu4_4bb73c284022, branch ci-parallel)

**Status:** Committed on the round branch, local only — the placement
`git mv` needs a normal session: the session protection refuses
workflow nodes writing `.github`, exactly as the design record said.

### What
- `origin/main` d3e8250 (PRs #13/#14 + the P1 endgame) merged into
  `ci-parallel` (856ddb3). The round brief's expected
  `test/integration/preflight_test.go` conflict did not materialize;
  only `docs/PLAN.md` §7 conflicted and auto-merged with both sides'
  items intact. Main touched nothing under `test/`, `Makefile`,
  `.github/`, or `tools/ci` that this round changes.
- Full local battery on the merged tree, before and after this
  change set: contract guard + mutations, `make build test`,
  `go vet ./...`, `make lint` — all green.
- `test/integration/ci_contract_test.go`: the guard refuses a literal
  `<<:` in the workflow text before the yaml.v3 decode (verify's
  close: yaml.v3 folds merge keys, GitHub's parser rejects them —
  the guard would otherwise stay green on a workflow GitHub cannot
  run). Mutation table 53 → 54. Review P3 folded in: the one-caller
  `withoutTests` helper inlined at the lost-proof case.
- `tools/ci/workflow-staging.yaml`: the header's staged-placement
  paragraph deleted — stale history after the move, and `.github`
  edits are normal-session-only then.
- Design records updated to the landed placement mechanism
  (docs/design/ci-sharding.md §"Staged placement and hosted proof",
  docs/design/ci-failure-diagnostics.md §"The staged placement"):
  the move, the follow-up `readCIWorkflow` flip to the placed file
  alone, and the hosted proof obligations.

### Why
The placement increment's precondition was the origin/main merge
(main had moved 24 commits past the branch point). The merge-key
refusal closes the one guard gap the verify node named: the guard
must never stay green on a workflow GitHub cannot parse.

### How
The merge was clean apart from `docs/PLAN.md` (auto-merge kept both
sides). The merge-key check runs on the raw workflow bytes before
the decode so it fires even when yaml.v3 can parse the file — the
exact false-green shape.

### Testing / verification
Guard + 54 mutations, `make build test`, `go vet ./...`,
`make lint` — all observed green on the merged tree at this change
set. The hosted proof is still pending: it requires the placed
workflow.

### Follow-ups
- Normal session (the handoff): `git mv -f
  tools/ci/workflow-staging.yaml .github/workflows/ci.yaml`, commit,
  push `ci-parallel`, open the PR as a draft.
- Follow-up dev pass on the branch: flip `readCIWorkflow` to the
  placed file alone (refusing a surviving or reintroduced staging
  copy), run the hosted red-path probes (a single-shard failure
  reddens all three required contexts; a force-cancel leaves merging
  blocked), record the green run URL and timings here, tick the
  PLAN.md increment.
- The `needs: []`-vs-"nonempty" wording nit from triage was not
  locatable in tracked files (it describes the round brief, which is
  untracked); not taken.

## 2026-12-16 — increment 2 review fixes: worker independence enforced, verdict defined once (run_00mxpzmxu4_4bb73c284022, branch ci-parallel)

**Status:** Committed on the round branch, local only — not pushed
(the increment-2 placement gate stands: the live workflow still runs
the deleted `make integration-core`).

### What
- `test/integration/ci_contract_test.go`: review P1 — no worker may
  carry `needs:`, and `strategy:` only on the shard job. The two
  probes that passed the old guard are refusal cases: `lint-unit`
  needing `core-shard` (lint skipped whenever a shard burns) and
  `integration-proofs` behind a matrix (both proofs run per leg).
  Review P2 — the missing-proof mutation now removes only the one
  proof from the oracle (the shard names stay) and asserts the
  proof-specific diagnostic, so it cannot pass on an unrelated shard
  refusal. Mutation table 51 → 53 (the increment-2 entry's "52" was
  off by one; corrected to the verify node's count).
- `tools/ci/workflow-staging.yaml`: review simplicity item — the
  three wrappers' identical step lists collapse to one anchored
  `steps: &verdict-steps`, aliased by `core-verdict` and
  `proofs-verdict`. GitHub Actions documents anchor/alias support
  ("Reusing workflow configurations" in the Actions docs); no
  context, dependency, or diagnostic changes.
- `docs/design/ci-sharding.md` §19: the guard-spec enumeration and
  the mutation list gain the two worker pins; the "one text" note
  now says the workflow file itself carries one anchored steps list;
  the proofs' 15.5 m is labeled start-to-ok-line, not job wall (the
  jobs-API wall is 15 m 52 s).

### Why
The guard decoded worker `needs` and `strategy` but never checked
them, so a workflow that gates lint on a shard or duplicates the
proofs behind a matrix passed green — breaking the
unconditional-lint and exact-once coverage contracts (§19) with the
guard silent.

### Testing / verification
- `go test ./test/integration/ -run 'TestCIContractHolds|
  TestReadCIWorkflowPaths'` under umask 0022: green — the guard
  accepts the anchored workflow, so yaml.v3 resolves the alias into
  three identical pinned verdict steps. PyYAML resolves it the same
  way independently.
- `TestCIContractMutations`: 53/53 subtests refuse their breaks with
  the intended messages (counted from the run output).
- `make build test` green under umask 0022; `go vet` untagged and
  `-tags integration` clean; gofmt clean; `make lint` 0 issues.

### Follow-ups
- Increment 3 (placement) unchanged and still the push point. While
  re-verifying against the merged tree, also consider verify's P3:
  cross-check the tagged binary's `go test -tags integration -list`
  against the guard's text scan, closing the narrower-build-tag gap.

## 2026-12-16 — increment 2: shard targets, staged workflow, guard extension (run_00mxpzmxu4_4bb73c284022, branch ci-parallel)

**Status:** Committed on the round branch, local only — not pushed.
The live workflow still runs `make integration-core`, which this
increment deletes, so the branch must not reach a hosted runner
before the placement (increment 3).

### What
- Makefile: `integration-core` (90m, `-skip`) replaced by
  `integration-core-1..4` (30m each, `-run` over `SHARD_1..4_TESTS`,
  the §19 LPT assignment), `.PHONY` updated, the PROOF_TESTS comment
  re-anchored to the new partition, and the run-49688400819 note
  corrected: the red run died two tests short, not one
  (`TestCreateWithDuplicatedWatchedNamespaces` killed at 23 s
  mid-run; `TestServiceCALayer` never started).
- `tools/ci/workflow-staging.yaml` (new): the six-job workflow —
  workers `lint-unit`, `core-shard` (4-leg matrix, `fail-fast:
  false`), `integration-proofs` (both minus their display names;
  core-shard keeps the pinned shard-numbered one) — and wrappers
  `lint-verdict` / `core-verdict` / `proofs-verdict` owning the three
  required contexts, each `if: always()` at job and step with the
  shared verdict script. Header keeps the posture block minus the
  dead `BRIEF §10.3` pointer.
- `test/integration/ci_contract_test.go`: the guard grows from three
  jobs to six. New pins: the whole matrix shape (exactly
  `shard: [1, 2, 3, 4]`, `fail-fast: false`, no exclude/include),
  the wrapper shape (exact display name, exact three-worker needs,
  the two `always()` literals, the verbatim verdict text, exactly one
  step, no actions), the worker name ban (lint-unit /
  integration-proofs carry no display name; core-shard's is pinned),
  `continue-on-error` banned at job and step, and the shard partition
  — the four `-run` filters are parsed anchored alternations checked
  against the package's real tests: union over shards plus proofs is
  every test, pairwise disjoint, no shard empty, every shard deadline
  ≥ the 21 m content floor. The mutation table grows from 31 to 51
  cases (every §19 case plus the matrix-exclusion,
  wrapper-dropped, and matrix-name cases the gates asked for).
- Docs: design §19 fixes from the gates (display-name conflict
  resolved by pinning the example's shard-numbered name and
  forbidding display names on the other two workers; one additive
  cold-start allowance — ~1 m node-image pull plus up to 3 m of
  re-pulls — putting the content floor at 21 m; the security section
  now says exactly what the guard enforces and what stays
  review-enforced; "worst upward movers"); §18's budget table and
  stale claims; PLAN §2 CI-cadence row and §5 duration mention; the
  lifecycle package comment names the shard targets.

### Why
Increment 2 of the §19 plan: the shard balance, job structure, and
verdict contract become executable and guarded before anything
touches the live workflow. The gates' P2s (display-name conflict,
cold-start arithmetic, the overstated guard claim) were folded in
while editing the same files.

### How
The staged file is what `readCIWorkflow` prefers while it exists, so
the extended guard validates the staged six-job shape against the
real Makefile in `make test` — the live `.github/workflows/ci.yaml`
is untouched and ignored until the orchestrator's `git mv`. Shard
contents live only in the Makefile's `SHARD_*_TESTS`; the guard
reads them through `make -n` expansion, so re-balancing stays a
one-file edit. The mutation fixtures are rebuilt for the six-job
shape with fixture-local shard names (TestShardOne…TestShardFour),
so the mutation test never goes stale when the real package gains a
test.

### Decisions & trade-offs
- 21 m content floor (review P2): the cold-start costs are additive
  (node-image pull + re-pulls), so the floor is 16.84 m + 4 m
  rounded to 21 m, not 20 m. The 30 m Go deadline clears either.
- core-shard keeps a pinned display name; lint-unit and
  integration-proofs must carry none (review P2): the shard-numbered
  name cannot collide with a required context, while a plain worker
  name could — refusing it wholesale is simpler than screening
  worker names against the context list.
- The matrix is pinned as a whole map, not just the values list:
  an `exclude:` removes a leg without changing the list, and a
  values-only pin would not see it (review P2 + security).
- Wrapper `needs` is pinned as a set: reordering the three workers
  is cosmetic and must not refuse.

### Testing / verification
- `go test ./test/integration/ -run 'TestCIContractHolds|
  TestCIContractMutations|TestReadCIWorkflowPaths'`: all green.
  TestCIContractHolds passes with the real Makefile and the staged
  workflow — the 48 package tests partition 4+11+22+9 across the
  shards plus the 2 proofs, each exactly once, every shard deadline
  30 m ≥ the 21 m floor, all six jobs matching their pins. All 51
  mutation subtests refuse their breaks with the intended messages.
- `go vet ./test/integration/` and `go vet -tags integration
  ./test/integration/` clean; `gofmt` clean; `golangci-lint run`
  reports 0 issues.
- `make test` green under umask 0022 (the CI umask). Under this
  VM's umask 0002, `internal/verify/stackrox` fails on
  group-writable `t.TempDir()` ancestors — pre-existing and
  unrelated to this diff (the package is untouched; the failure
  cites /tmp modes, and it reproduces without these changes).
- `make -n integration-core-N` expands to the exact pinned one-line
  recipe for all four shards.

### Follow-ups
- Increment 3 (orchestrator): merge `origin/main` into `ci-parallel`,
  re-verify the balance and guard against the merged tree, placement
  `git mv -f tools/ci/workflow-staging.yaml .github/workflows/ci.yaml`,
  push, PR, hosted green battery under ~25 m with run URL recorded
  here; verify a failing shard reddens all three required contexts
  and a force-cancelled run leaves merging blocked; explicitly
  review job-level permissions and `persist-credentials: false` on
  every checkout (the guard does not check those).

## 2026-12-16 — increment 1 revision: wrappers own all three required contexts, measurement corrections (run_00mxpzmxu4_4bb73c284022, branch ci-parallel)

**Status:** Committed on the round branch (review-fix pass; docs-only,
no workflow, Makefile, or test edit).

### What
- `docs/design/ci-sharding.md` (§19): all three required contexts
  become wrapper jobs over the workers — the shard matrix included —
  replacing increment 1's core-only wrapper. Worker/wrapper job split,
  budget table with a 20 m shard content floor, concurrency (9 job
  instances, 6 concurrent peak), wall clock, and the increment-2
  guard spec with its extended mutation list.
- Two measurement corrections, re-derived from the fetched hosted
  logs: the StackRox proof's cross-run max is 563.06 s (run
  49688400819's green proofs job), not 529.70 s; the worst cross-run
  movers are the green-sidecar create (+12.4 %) and the StackRox
  proof (+14.5 %), not the route-shim and machine-config creates.

### Why
The round's review (P1) and the round item in PLAN.md §7 require the
three exact context names to report from wrapper jobs that need the
matrix; increment 1's record wrapped only the core and left lint and
proofs as direct jobs holding their contexts. Direct jobs are
structurally unskippable, but the binding texts are explicit, so the
record moves to the uniform aggregate topology instead of the simpler
per-suite one.

### How
Six jobs: workers `lint-unit`, `core-shard` (matrix, 4 legs),
`integration-proofs` — today's jobs minus their display names — and
wrappers `lint-verdict`, `core-verdict`, `proofs-verdict` owning the
required context strings. Each wrapper needs all three workers, always
runs (`if: always()` at job and step), and its verdict step succeeds
only when all three `needs.*.result` are exactly `success`. Every
required context is therefore the whole battery's verdict.

### Decisions & trade-offs
- Uniform aggregation over per-suite wrappers: a wrapper over one
  unskippable worker guards nothing its worker does not, and a
  partial-needs wrapper can hold a context green while another worker
  burns. The guard pins each wrapper's `needs` to exactly the three
  workers.
- The lint context now reports at battery end (~18 m) instead of
  ~2 m. Merge latency is unchanged — the core was always the long
  pole.
- The 20 m shard content floor (16.84 m cross-run worst content plus
  the 3 m cold-start upper allowance): a 10 m Go deadline behind a
  35 m timeout passes the deadline hierarchy yet greens nothing; the
  guard must refuse it.

### Testing / verification
- Docs-only; nothing to run. The corrections were recomputed from the
  raw hosted logs fetched for increment 1: `TestStackRoxSensorRoleDiscovery`
  passed at 563.06 s in run 49688400819 vs 491.56 s in 49757584125;
  `TestImageOverridesGreenSidecarCreate` at 342.76 s vs 305.06 s; the
  red run's proofs `ok` line totals 923.379 s (15 m 49 s from job
  start to the ok line; the jobs API wall is 15 m 52 s).
- Concurrency recomputed for the 9-instance graph: wrappers cannot
  run alongside the workers they need, so a battery peaks at 6
  concurrent jobs (1 lint + 4 shards + 1 proofs), 18 for three
  overlapping batteries.

### Follow-ups
- Increment 2 implements §19 as revised: Makefile shard targets,
  staged 9-instance workflow, guard extension with the extended
  mutation list, plus the two standing-comment corrections §19 names
  (the Makefile's "one test short" note on run 49688400819 — two
  tests were unrun — and the staged header's dead `BRIEF §10.3`
  pointer).
- Increment 3 (orchestrator) unchanged; see §19's staged-placement
  section.

## 2026-12-16 — increment 1: per-test measurement, shard design record (run_00mxpzmxu4_4bb73c284022, branch ci-parallel)

**Status:** Committed on the round branch. No workflow, Makefile, or
test edit in this increment — the objective orders measurement and
design before any workflow change.

### What
- `docs/design/ci-sharding.md` (§19): the standing design — the
  measurement with its reconciliation, the four-shard balance and its
  assignment table, the job structure (shard matrix, wrapper, required
  contexts), the binding wrapper-verdict contract, the budget table,
  concurrency and wall-clock arithmetic, the Makefile/guard plan, and
  the staged-placement plan.
- `docs/PLAN.md` §7: the round's roadmap item with the
  three-increment checklist. Increment 1 is checked.

### Why
The green PR battery runs 64 minutes and `integration core (Docker)`
owns 64 m 12 s of it (run 49757584125). The suite inside that job is
serial. The battery must land in tens of minutes without dropping the
shift-left commitment.

### How
Measurement source: the baseline run's core-job `go test -v` log,
fetched through `gh` (already hosted, green, free). Parsed the 46
top-level per-test durations; the sum (3820.2 s = 63.67 m) is exact —
the run's `ok` line totals 3820.212 s — and reconciles with the test
step (3840.2 s) and the job wall clock (3852 s = 64 m 12 s). The ~20 s
gap is the tagged binary's compile plus framework overhead; ~12 s is
checkout and setup-go. Cross-checked against runs 49688400819 (red,
deadline overrun — it died with two of its 46 tests unrun, one killed
mid-run, one never started) and 49568429343 (green, older suite):
between the two runs of this suite, no cluster-bound test (≥ 30 s)
moved more than +18 %, and the 961 s floor test is stable in both runs
that ran it. The serial numbers hide per-shard cold-start costs
(node-image pull ~1 m, re-pulled layer families); §19 carries them as
allowances in the wall-clock estimate.

### Decisions & trade-offs
- N = 4: the 961 s floor test bounds every shard count from below, and
  63.67 m / 4 ≈ 16 m puts each shard at that floor. N = 3 balances at
  21.1–21.4 m of content per shard (LPT over the same durations) —
  23–25 m with overhead and cold start, the bar gone; N ≥ 5 cannot
  beat the floor (LPT still leaves the floor test's shard the maximum)
  and buys nothing per runner.
- `fail-fast: false`: a red battery reports every failing shard, not
  just the first. Bounded cost, paid only on red. must-4 holds either
  way.
- Shard map in Makefile variables, partition validated dynamically by
  the guard against the package's real test functions (single edit
  point for re-balancing), over guard-pinned shard tables (two edit
  points for every re-balance). The guard still pins structure: shard
  count, matrix values, job wiring, the wrapper shape.
- 30 m Go deadline / 35 m timeout per shard: covers the cross-run
  worst content (16.84 m) plus the cold-start allowances with slack,
  so pull variance cannot turn a green run red, and a hang still
  reports by Go's own deadline (§18's hierarchy).

### Testing / verification
- Docs-only increment; no code to run. The measurement parse itself was
  verified: the 46 parsed test names equal the package's test functions
  minus the two proofs (diff empty), the precomputed partition over all
  48 package tests is complete and pairwise disjoint (asserted in the
  parse script), and the run's commit (1d19b3e) carries a test set
  identical to main abcd4b7 (diff empty).
- Numbers as committed in §19: shards 16.02 / 15.89 / 15.87 / 15.89 m
  measured, 16.02 / 16.02 / 16.84 / 16.17 m cross-run max; proofs
  15.14 m content in a 15 m 32 s job; expected battery ~19 m, upper
  estimate ~22 m with the cold-start allowances — under the 25 m bar.
  All LPT figures (N = 3, 4, 5) were recomputed from the parsed
  durations and match the record.

### Follow-ups
- Increment 2: Makefile shard targets + staged workflow +
  guard extension, per design §19 (including the §18/§2/§5 doc
  updates the new shape stales).
- Increment 3 (orchestrator): merge `origin/main` into `ci-parallel`,
  placement `git mv`, PR, hosted green proof under ~25 m with run URL
  and timings recorded here; verify a force-cancelled run leaves
  merging blocked.
