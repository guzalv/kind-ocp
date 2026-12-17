# Consumer GitHub Actions — the create/delete composite pair

Retroactive backfill (2026-12-15): reconstructed from git history, design records, and the ledger; not written at implementation time.

Standing rationale, contract decisions, and the local-gate design live in the design record: [docs/design/consumer-github-actions.md](../design/consumer-github-actions.md) (§8). This file records the change events.

## 2026-12-17 — Copyable multi-cluster example, tested-together pair, ownership (draft PR #27)

**Status:** Draft — pending the round's gates; this round never merges itself.  **Commits:** branch `wl4/multi-cluster-docs`, squash-merged as PR #27. Draft PR: https://github.com/stackrox/kind-ocp/pull/27

### What
- docs/github-actions.md: a standalone `workflow_dispatch` example — create and delete pinned to reviewed commit `e1c49a8` (`kind_ocp_version: v0.4.4`, `use_release_binary: 'true'`), a strict consume probe over the `clusters` output, best-effort diagnostics before delete using the early `prefix`/`state_root` outputs — plus the tested-together-pair and ownership sections. docs/PLAN.md: the wishlist-4 increment checked off. Docs-only — no runtime, workflow, or `.github/` change.

### Why
Wishlist #4: consumers had no copyable multi-cluster example, no statement of what the self-test proves runs together, and no ownership boundary for consumer support.

### How
- Both run scripts inline a `sanitize` (CR→LF, `#` escaped, `diag| ` prefix — the actions' own `lib.sh` pattern; inlined because a consumer pinning the actions has no checkout of the repo) and cap every API call (TERM 30s, KILL 35s). They print paths and cluster state only, never kubeconfig file contents.
- Consume is strict — a malformed `clusters` output fails the step with a fixed message. Diagnostics degrade — non-object entries drop, exit 0 — because they run `if: always()` and must never mask the delete.

### Decisions & trade-offs
- Pin a commit, not a tag: no release tag carries `use_release_binary` (`git tag --contains 1c308e9` is empty) and the `v0.4.4` manifests predate the input — the runner logs `Unexpected input(s)` and still builds from source. Prefer a release tag once one is cut.
- No matcher handling in the example: on the release-binary path setup-go is gated out of both actions, so no Go problem matcher registers in the job. Keeping `remove-matcher` echoes as defense-in-depth was rejected — a future ref that source-builds registers the matcher inside the composite where the echoes cannot reach, and v0.4.4's probes interpolate cluster-controlled text into matcher-annotatable errors; the pin is the fix.
- Ownership kept factual: no doc names a triage owner or SLA for ordinary consumer issues; CODEOWNERS (`@guzalv`, all paths) is the only standing assignment; SECURITY.md's private route is referenced, not restated.

### Testing / verification
- Static, per the round brief (docs-only): actionlint on the example fence; `bash -n` + shellcheck on both extracted scripts; run under GitHub's `bash --noprofile --norc -eo pipefail` with stub `kubectl`/`kind-ocp` — per-cluster probes fire with the right kubeconfig/context, forged `::error::`/`##[`/CR-smuggled markers arrive prefixed and `#`-escaped, strict consume rejects bad shapes with the fixed messages, diagnostics exit 0 on malformed input, a probe failure fails the consume step, TERM-ignoring hangs stop at 35s.
- Facts traced to the merged `.github` files (read-only this round), the `v0.4.4` tag, and run 50039723929 (`gh run view`: nightly, success, head `f33e0e6`, `.github` identical to the tag) — the hosted proof for the source-built pair. Ownership claims traced to maintenance.md, SECURITY.md, CODEOWNERS.

### Follow-ups
- The self-test never exercises the example's fixed ref, its remote `uses:` invocation, or its diagnostics; record actual consumer experience there.
- Per the merge protocol, any agent may mark PR #27 ready and squash-merge once all CI checks and the round's gates are green.

## 2026-12-17 — Security rework: fixed-string diagnostics publication (round run_00mxrn7oy1_3e1b65ff704d, draft PR #28)

**Status:** Landed on the round branch  **Commits:** `ae6035a` (security rework) + `8fc08a9` (owner-session placement, pure `git mv -f`)

### What
- The security gate (medium, on head 3250a77): the diagnostics
  assert could publish free-form verify output to the job log — it
  replayed the whole capture on a missing row and printed the
  matched row on success; the three-literal credential scan is not
  redaction, and v0.4.4's verify details quote Kubernetes API
  errors verbatim.
- The step now publishes only fixed strings over the validated
  prefix and the known check and label, on every branch: success
  echoes `failure diagnostics hold: one FAIL row binds cluster
  <prefix>-1 …`; a missing row refuses with the fixed reason
  (verify's FAIL-row contract changed, or the sabotage missed) and
  never the capture; the credential scan stays as a fail-closed
  canary on the product (fixed refusal message). The
  `ko_neutralize_log` sourcing and the `ACTION_LIB` env mapping are
  gone — nothing published needs neutralizing.
- Review P2 folded in: `TestSelfTestFalseGreenRefusal` executes the
  fail-closed step's script and proves its exit status (1) — the
  one outcome no hosted run reaches (the sabotage genuinely fails
  verify). Joined SHARD_1_TESTS in the same commit.
- Review P3 + the room's citation nit folded in: PLAN drops the
  stale-header named followup (3250a77 closed it) and F3's Done note
  carries the re-proof run 50122829907.

### Why
Verify output is tool output at a trust boundary: its detail is
free-form (Kubernetes API errors verbatim) and cannot be validated
by a three-literal scan. GitHub job logs are the publication
surface, so the step's contract is "nothing from the file reaches
the log, ever" — fixed strings only. Teardown (`if: always()`
delete + deletion asserts) and the artifact ban are untouched.

### How
`.github` stays owner-session-only: the fixed workflow content is
staged at `tools/ci/action-self-test-staging.yaml` (the placement
vehicle, exactly F1/bc5c0ea's mechanism; the guard and gate refuse
a staging entry by design until the owner session's `git mv -f`
removes it) and the owner session moves it over the placed file
byte-identically. The guard tests assert the post-placement state.

### Testing / verification
- Probe tree (worktree at the security-rework commit with the staged
  content placed): untagged `go test ./test/integration/`, the
  tagged `^TestSelfTest|^TestCIContract|^TestPlacedWorkflow` suite,
  `local-gate.sh yaml`, actionlint, `make lint`, gofmt, `go vet` —
  all green. TestSelfTestDiagnosticsScript now forbids the synthetic
  Kubernetes API error (no blocked marker) on both the success and
  mismatch branches, and forbids `kind-ocp|` outright — the old
  replay-the-capture shape fails the new forbids.
- The staged window behaved as designed: with the staging entry
  present, TestSelfTestContractHolds and the gate refused naming
  both paths; the refusal cleared with the placement.
- Placed head `8fc08a9` (byte-identity verified against the staged
  copy before the move landed): `local-gate.sh yaml` + `smoke` ALL
  PASS, untagged and tagged contract suites green, actionlint
  clean, `make lint` 0 issues, gofmt/vet clean.
- Hosted proof, run
  [50140515463](https://github.com/stackrox/kind-ocp/actions/runs/50140515463)
  on `wl3/hosted-self-test` at `8fc08a9`, job green in 7m55s (30m
  budget): the sabotage-verify step carries GitHub's failure
  annotation (exit 1) with an EMPTY step log; the diagnostics
  assert's only output line is the fixed diagnostic binding
  `ko-50140515463-6d49476b455a526c-1`, `layer:node-labels`, and the
  missing master label — no row text, no node name, no
  `kind-ocp|` prefix; the fail-closed step stayed skipped; the
  `if: always()` delete and "Assert the deletion" ended success;
  exactly one failure annotation in the whole log, zero artifacts.

### Follow-ups
- LB-traffic legs stay blocked on the cloud-provider-kind companion
  action (wishlist item 2, still absent from main 2026-12-17).
- Review P2/P3 on `66aeb5f`, open by choice (any code/test edit
  invalidates the head's gate approvals; the merge-protocol
  integration is docs-only): `TestSelfTestDiagnosticsScript` checks
  selected forbidden fragments per branch — compare the complete
  combined output instead; the capture comment in the placed
  workflow and its guard mirror still imply the capture is
  published after it is checked (it never is).

## 2026-12-17 — Main integration: #31's release-binary opt-in through the failure leg (round run_00mxrn7oy1_3e1b65ff704d, draft PR #28)

**Status:** Landed on the round branch  **Commits:** `d70ff41` (merge of main `1c308e9`), then the merges of main `e1c49a8` (#30, #29) and `d5a5c4b` (#27) in the same entry

### What
- Review P1 fix: main advanced to `1c308e9` (#31, optional
  checksum-verified release binaries) and PR #28 turned dirty. The
  placed workflow merged clean — its create and delete steps gain
  `use_release_binary: 'true'`, so the hosted self-test now also
  proofs the release-binary install path (setup-go skipped,
  `install.sh` against `kind_ocp_version`'s release assets), not
  just the default source install.
- `tools/local-gate.sh` conflicted only in the layout header: the
  merged gate keeps the F2 placed-only resolution and staging-path
  refusal verbatim and takes #31's `use_release_binary` /
  `ACTION_INSTALLER` wiring, shape checks, and install-branch
  probes unchanged (all layout-independent: the installer maps to
  `$REPO/install.sh` in the live layout too).
- `test/integration/selftest_contract_test.go`: the pinned create
  and delete `with` maps gain `"use_release_binary": "true"` — the
  two new entries are pinned, the exact comparison is not loosened.
- Main advanced again the same day (`3f72cdc` #30 digest preflight
  + release-tag pin coverage, `e1c49a8` #29 MCD rollout-race
  bound). No `.github` path, no `tools/local-gate.sh`, no
  `Makefile`, and no test/integration file this branch pins changed;
  the one conflict was PLAN.md's completed-items list (both sides
  appended an entry — both kept). The placed workflow and the
  actions blobs are byte-identical to `d70ff41`, whose dispatch run
  50122829907 below stays the hosted proof — a re-dispatch would
  repeat a byte-identical experiment (the install steps pull the
  v0.4.4 module, never the local tree).
- Main advanced a third time the same day (`d5a5c4b` #27, the
  copyable multi-cluster example — docs-only: PLAN,
  docs/github-actions.md, this worklog). Both conflicts were
  docs-only — PLAN's completed-items list and this file — both
  sides' entries kept, newest-first. No `.github` path, gate,
  Makefile, or test/integration file changed; the placed workflow
  blob stays `b6bedc13`, so the `66aeb5f` gate approvals and
  hosted run 50140515463 transfer.

### Why
The review's three-way preview: #31's input additions reach the
combined workflow's create/delete `with` blocks, so the contract's
exact `with` comparison would reject both steps after integration —
and the gate's legacy-layout fallback (deleted here in F2) conflicted
with #31's own header edit.

### Testing / verification
- `tools/local-gate.sh yaml` ALL PASS (staging refusal plus #31's
  opt-in shape checks) and `smoke` ALL PASS — including the
  install-branch contract probe: default invokes only `go`, the
  opt-in only `install.sh` with tag and bin dir pinned and the
  ambient base cleared, and a corrupted asset fails without go
  fallback or a GITHUB_PATH write.
- Untagged `go test ./test/integration/` and the tagged
  `^TestSelfTest|^TestCIContract|^TestPlacedWorkflow` suite green
  (re-run after the second merge, plus `./kindocp/` and
  `./internal/digestcheck/` from main's #30); `make test`;
  `make lint` 0 issues; gofmt/go vet clean; actionlint clean on
  the placed workflow.
- Hosted evidence on the integrated head: `workflow_dispatch` run
  [50122829907](https://github.com/stackrox/kind-ocp/actions/runs/50122829907)
  on `wl3/hosted-self-test` at `d70ff41`, job green in 8m03s (30m
  budget). The sabotage-verify step carries GitHub's own failure
  record (`##[error]Process completed with exit code 1.`) with an
  EMPTY step log; the diagnostics assert published the neutralized
  FAIL row binding `ko-50122829907-7633366948425a6d-1` to
  `layer:node-labels` and the missing master label; the fail-closed
  step stayed skipped; the `if: always()` delete and "Assert the
  deletion" both ended success. The release-binary path this run
  now also proofs: both actions' Set up Go steps recorded
  `outcome=skipped`, and both installed
  `…/releases/download/v0.4.4/kind-ocp-linux-amd64` through
  `install.sh` (checksum-verified).
- ci battery on `d70ff41` green (run 50117582524: shards 1-4,
  proofs, tls, lint-unit).
- Third merge (`d5a5c4b`, docs-only): untagged `go test
  ./test/integration/` and the tagged
  `^TestSelfTest|^TestCIContract|^TestPlacedWorkflow` suite re-run
  green; the placed workflow blob verified `b6bedc13` at the
  integration head.


## 2026-12-17 — Review fixes (one placed-workflow reader, live-layout gate) + F3 forced-failure proof, local and hosted (round run_00mxrn7oy1_3e1b65ff704d, draft PR #28)

**Status:** Landed on the round branch  **Commits:** `6a4110a` (review fixes; the F3 evidence this entry records needed no code change)

### What
- Review fixes on F2's gate output: `tools/local-gate.sh` drops the
  obsolete staged-layout fallback (a leftover `action/create`
  directory could flip the gate onto `action/self-test.yaml`, a file
  GitHub never runs); the gate now resolves the live actions dir and
  live self-test workflow unconditionally, staging-path refusal
  unchanged. One shared `readPlacedWorkflow` (renamed from
  `readCIWorkflow`) serves both workflow guards;
  `readSelfTestWorkflow` and `TestSelfTestResolutionPaths` are deleted;
  the surviving path-matrix test is `TestPlacedWorkflowResolutionPaths`;
  SHARD_1_TESTS follows in the same commit.
- F3 local sabotage proof (prefix `hs-`): a one-layer `node-labels`
  profile cluster `hs-f3-1`; control verify green (`layer:node-labels`
  PASS, exit 0); after dropping `node-role.kubernetes.io/master` from
  the control-plane node, `kind-ocp verify` exits 1 with
  `hs-f3-1  layer:node-labels  FAIL  … (node-role.kubernetes.io/master label missing)`
  — the row matches the workflow's own diagnostics grep — and delete
  leaves no `hs-f3-*` containers, 0 list rows, no state dir, empty
  daemon.
- F3 hosted evidence: `workflow_dispatch` run
  [50107636126](https://github.com/stackrox/kind-ocp/actions/runs/50107636126)
  on `wl3/hosted-self-test` at `6a4110a`, job green in 8m41s (30m
  budget — no pressure, the pin stays). The sabotage-verify step
  carries GitHub's own failure record (failure-level annotation
  "Process completed with exit code 1."); the diagnostics assert
  passed and published the neutralized FAIL row binding
  `ko-50107636126-765673767a49394e-1` to `layer:node-labels` and the
  missing master label; the fail-closed step stayed skipped (the
  sabotage did fail verify); the `if: always()` delete and "Assert the
  deletion" (no containers, no list rows, no state dir) both ended
  success.

### Why
The F2 review refused the duplicate resolver and the gate's legacy
layout fallback; F3 is the increment's acceptance — prove the failure
path's diagnostics and teardown, not just the green path.

### How
The local proof used a custom one-layer `node-labels` profile so the
sabotaged check is verified without paying for a full-profile cluster;
the hosted proof is the placed workflow itself, dispatched once from
the PR branch.

### Testing / verification
- Untagged `go test ./test/integration/` and the tagged
  `^TestSelfTest|^TestCIContract|^TestPlacedWorkflow` suite green;
  `make test`; `make lint` 0 issues; gofmt/go vet clean; actionlint
  clean on the placed workflow; `tools/local-gate.sh yaml` ALL PASS —
  including with a planted legacy `action/create` layout, which no
  longer changes what the gate checks.
- Hosted: self-test run 50107636126 green (above); ci battery on the
  round head green (see PR #28 checks).

### Follow-ups
- Named followup (PLAN): the placed workflow's stale `# Staged copy:`
  header comment needs a comment-only owner-session fix (`.github` is
  protected; no guard pins move).
- LB-traffic legs stay blocked on the cloud-provider-kind companion
  action (wishlist item 2, unpushed 2026-12-17).


## 2026-12-17 — F2 placement landed + the readSelfTestWorkflow flip to the placed file (round run_00mxrn7oy1_3e1b65ff704d, F2)

**Status:** Landed on the round branch (draft PR #28)  **Commits:** placement `bc5c0ea` (owner session, pure `git mv -f`), flip `3d0b1a8`

### What
- Placement (`bc5c0ea`, pushed by the owner session after the chait
  request): `git mv -f tools/ci/action-self-test-staging.yaml
  .github/workflows/action-self-test.yaml` — a pure move, nothing
  else in the commit. Byte-identity verified on the pulled tree: the
  placed file's blob is `57e788a9`, exactly the staged copy's blob at
  `a41a051`, and the staging path no longer exists.
- `test/integration/selftest_contract_test.go`:
  `readSelfTestWorkflow` serves the placed file alone. Any entry at
  the staging path — a file, a directory, even a dangling symlink,
  which a read would report as absence (the Lstat probe, the lesson
  from readCIWorkflow's review) — is a refusal naming both paths,
  whether the placed file exists or not; the staged body is never
  returned. `TestSelfTestResolutionPaths` pins all the shapes:
  staging alone, staging beside placed, dangling symlink, directory,
  placed alone (serves), neither.
- `tools/local-gate.sh`: the staged-wins resolution is gone; the gate
  resolves the placed workflow and dies at setup if any entry (a
  symlink included) exists at the staging path — the same
  placed-file-only refusal.
- Docs: the design record's guard paragraph drops the stale
  staged-wins wording; PLAN.md checks F2.

### Testing / verification
- Expected-red before the pull (staging copy still present):
  `TestSelfTestContractHolds` refused naming both paths, and
  `tools/local-gate.sh yaml` died at setup with the same refusal —
  the flip bites on the exact leftover shape it exists to refuse.
- Green after the pull, against the real placed state:
  `go test ./test/integration/` untagged and the tagged
  `TestSelfTest|TestCIContractHolds` suite; `make test`;
  `make lint` (0 issues); gofmt/go vet clean; `actionlint` clean on
  the placed workflow; `tools/local-gate.sh yaml` ALL PASS.

### Follow-ups
- F3: pre-dispatch local `hs-` sabotage proof, then one hosted
  `workflow_dispatch` from the PR branch recording the run URL, the
  FAIL row, the failed step's outcome, and clean teardown asserts
  here.

## 2026-12-17 — Review rework 2: job-level continue-on-error ban, behavioral verify-step confinement (round run_00mxrn7oy1_3e1b65ff704d, F1)

**Status:** Landed on the round branch (draft PR #28)  **Commits:** `cd5adbd` (review-fix change set)

### What
Two guard gaps from F1's second review, closed in
`test/integration/selftest_contract_test.go` alone (the staged
workflow is unchanged): a job-level `continue-on-error` — which
lets the run pass while the self-test job is red — is banned next
to the job-level `if`/`permissions` bans with its own mutation
case; and the verify step's pinned redirect fragment is replaced by
`TestSelfTestVerifyConfinement`, which executes the step's real
script against a stub kind-ocp (exit status 37 preserved, empty
combined step output, both stub streams in the
`sabotage-verify.log` capture). `TestSelfTestDiagnosticsScript` now
decodes through the guard's own `selfTestShape` projection (shared
`selfTestStepRun` helper). `TestSelfTestVerifyConfinement` joined
SHARD_1_TESTS.

### Testing / verification
- Non-vacuity, each against the real staged copy then restored
  (tree clean, all green after): job-level `continue-on-error:
  true` reddens `TestSelfTestContractHolds` ("job-level
  continue-on-error is banned"); the reviewer's exact counterexample
  — redirect kept, capture replayed with `cat` on failure, exit
  status preserved — passes the old contract checks and reddens
  `TestSelfTestVerifyConfinement` on the empty-step-log assert
  alone; a `tee` reddens it the same way.
- `make test` green; `make lint` 0 issues; `TestCIContractHolds`
  green (union assertion over the five self-test tests);
  `actionlint` clean on the unchanged staged copy.

### Follow-ups
- F2/F3 unchanged: owner-session placement + guard flip; local
  `hs-` sabotage proof, then one hosted dispatch recording the run
  URL, FAIL row, failed-step outcome, and teardown asserts.

## 2026-12-17 — Review rework: single-row sabotage evidence, checked-before-published failure output, job-contract pins (round run_00mxrn7oy1_3e1b65ff704d, F1)

**Status:** Landed on the round branch (draft PR #28)  **Commits:** `eedd8c2` (review-fix change set)

### What
Three review findings on the F1 leg, fixed in the staged copy and
the guard: (1) the diagnostics assert binds the sabotaged cluster,
the `layer:node-labels` check, the FAIL status, and the missing
master label to ONE row — a split match (the FAIL row from one
cluster, the missing-label text from another's) is refused; (2)
`kind-ocp verify`'s output goes to a runner-local file only, the
credential check runs before anything from the file is published,
and only the matched row crosses `ko_neutralize_log` (the step
sources lib.sh through an `ACTION_LIB` env mapping); (3) the guard
pins the nightly cron, bans job-level `if` and `permissions`
overrides, and pins the verify step's output redirect. The guard's
duplicate scans (second continue-on-error loop, ID-reference scan,
trigger/action ban scans) and the mutation fixture were removed:
the ordered step projection and mutations over the real workflow
cover the same cases. New `TestSelfTestDiagnosticsScript` executes
the diagnostics step's actual script against synthetic logs (joined
SHARD_1_TESTS).

### Testing / verification
- `TestSelfTestDiagnosticsScript`: sabotage row → exit 0 with the
  neutralized row alone; split match → refused; a credential marker
  → refused with nothing from the file echoed; empty capture →
  refused. Proven non-vacuous: temporarily reverting the workflow's
  grep to the old split shape reddens exactly the split-match case
  (restored after).
- `make test` green; `make lint` 0 issues; `actionlint` clean on the
  staged copy (SC1090 directive on the ACTION_LIB source);
  `tools/local-gate.sh yaml` ALL PASS.

## 2026-12-17 — Self-test failure-cleanup leg: staged workflow + fail-closed guard (round run_00mxrn7oy1_3e1b65ff704d, F1)

**Status:** Landed on the round branch (F2 placement and F3 hosted dispatch follow; review rework in the entry above)  **Commits:** `a01cbcd` (F1, draft PR #28)

### What
The action self-test gains a forced verification-failure scenario,
staged at `tools/ci/action-self-test-staging.yaml` (`.github` is
owner-session-only): after the green-path asserts, the job
sabotages one node's master label, `kind-ocp verify` genuinely
fails under `continue-on-error:` (job stays green), the failure
diagnostics are asserted, a false-green sabotage reddens the job,
and the `if: always()` delete still cleans containers and state. A
new untagged guard (`test/integration/selftest_contract_test.go`)
pins the contract fail-closed; the local gate's yaml scenario
resolves the staged copy while it exists. Design and mechanics:
docs/design/consumer-github-actions.md ("Failure-cleanup leg").

### Testing / verification
- `make test` green (includes the guard); `make lint` clean;
  `TestCIContractHolds` green with the new tests in SHARD_1_TESTS
  (union assertion).
- `tools/local-gate.sh yaml` ALL PASS over the staged copy. yq
  (mikefarah) was missing on this VM; v4.55.1 installed to
  `~/go/bin` for the gate run.

### Follow-ups
- F2: owner-session placement `git mv` (byte-identical) + guard flip
  to the placed file alone; F3: pre-dispatch local sabotage proof on
  this VM (prefix `hs-`), then one hosted `workflow_dispatch` from
  the PR branch recording the run URL, the FAIL row, the failed
  step's outcome, and clean teardown asserts here.
- Named followup (out of scope, blocked): hosted LB-traffic proof
  (runner→LB Service, cross-cluster pod→LB Service) — needs the
  cloud-provider-kind companion action on main (wishlist item 2; its
  round's commits were still unpushed 2026-12-17).

## 2026-12-15 — Nightly action-self-test red: the released binary's machine-config pin died upstream

**Status:** Skipped (fix is a new release cut, an owner decision; not cut)  **Commits:** none

### What
Three action-self-test runs failed at the machine-config layer (runs 49019744232,
49153332079, 49397633016). The 2026-12-14 nightly installed kind-ocp v0.4.2 and
died waiting 0/1 replicas on the machine-config-operator Deployment pinned to
`sha256:7e136f52…` (saved log: /tmp/ci-selftest-49397633016.log).

### Why
Upstream re-published the 5.2 tag at 20:06Z on 2026-12-10 and garbage-collected
the digests v0.4.2 pins (404 confirmed, ledger 2026-12-11). Main had already
moved through the 2026-12-11 and 2026-12-14 emergency repins (`e5f43bd`, `2bb661b`).

### How
The parallel CI-investigation round confirmed the dead-pin mechanism as its
secondary target (ledger, 2026-12-15). The action pair itself is healthy: the
failure sits in the released binary's pinned input, not in the actions.

### Decisions & trade-offs
- Fix = cut a new release carrying the live pins. The CI-investigation round
  deliberately cut none — an owner decision, per the round's scope.

### Follow-ups
- Same mechanism and precedent as v0.4.1/v0.4.2 (dead pin → patch release →
  default bump): see the 2026-12-10 entry below.

## 2026-12-10 — kind_ocp_version defaults to v0.4.1, then v0.4.2 (37bab8a, d1785cd)

**Status:** Landed  **Commits:** `37bab8a`, `d1785cd`

### What
Two same-day default bumps: v0.4.0 → v0.4.1 (`37bab8a`, the MCO repin release),
then v0.4.1 → v0.4.2 (`d1785cd`, the service-ca repin release).

### Why
Upstream digest GCs killed each previous release's machine-config pin. Fresh
runner creates through the actions failed until the default named a release
with live pins.

### How
Authorized `.github/` edits to both `action.yml` files, per the established
"bump and release" instruction. Local gate ALL PASS after each bump.

### Testing / verification
- Remote self-test GREEN after each bump: run 48465312255 (v0.4.1), run
  48573438154 (v0.4.2). Each fresh hosted runner created and deleted a
  full-profile cluster pair through the newly pinned release.

### Follow-ups
- The 20:06Z 5.2 tag re-publish killed v0.4.2's machine-config pin hours after
  the self-test went green — the root of the 2026-12-15 failures above.

## 2026-12-09 — kind_ocp_version defaults to v0.4.0 (490eed6)

**Status:** Landed  **Commits:** `490eed6`

### What
Default `kind_ocp_version` v0.2.1 → v0.4.0 in both `action.yml` files
(`go_version` 1.27.4 still satisfied the release's Go requirement).

### Why
v0.4.0 was published at 07:07:48Z; the actions default tracks the current
release so consumers get the machine-config layer and parallel create.

### How
Authorized `.github/` edit, local gate ALL PASS, pushed as 490eed6.

### Testing / verification
- Remote self-test GREEN (run 48250727706, conclusion success) — the v0.4.0
  release and consumer-action bump complete end to end.

## 2026-12-04 — count input default pinned to 2; kind_ocp_version defaults to v0.2.1 (93c1fce, cebe4af)

**Status:** Landed  **Commits:** `93c1fce`, `cebe4af`

### What
- `93c1fce`: the create action's `count` input default pinned to `2`. The CLI's
  own default moved to 1 that morning; the action kept the two-cluster contract
  the self-test and output contract assert.
- `cebe4af`: default `kind_ocp_version` v0.1.1 → v0.2.1 in both actions, after
  v0.2.1 was published (11:27:37Z).

### Why
The CLI default change would otherwise have silently changed the action's
behavior. The version bump followed the "no self-update" rule: an authorized
edit, never an automatic one.

### How
Authorized `.github/` edits; local gate ALL PASS (the create leg installed
v0.2.1 end to end).

### Testing / verification
- Remote self-test GREEN twice: run 47315559104 (count default), run 47329741337
  (v0.2.1 default).

## 2026-11-27 — Authorized move into .github/, v0.1.2 tag, remote self-test green (faebf1a)

**Status:** Landed  **Commits:** `faebf1a`, `a271580`

### What
Staged files moved to their operative paths: `.github/actions/{create,delete}/`
plus `lib.sh`, the self-test to `.github/workflows/action-self-test.yaml`, the
local gate to `tools/local-gate.sh`. Stale STAGED FILE blocks and staging
references cleaned. Tag v0.1.2 cut and pushed. Roadmap item checked off
(`a271580`).

### Why
`.github/` is protected from the automated sessions that develop this repo. The
move was planned from the start as authorized-session work per `action/MOVE.md`
(removed once it landed).

### How
Pure relocation plus reference cleanup — no content edits, because the staged
`uses:` paths were already the final operative ones. Local gate ALL PASS on the
operative paths.

### Testing / verification
- Remote self-test dispatched with the guarded script: GREEN in 3m11s on the
  v0.1.2 tag. Consumers reference the actions at that tag.

## 2026-11-26 – 2026-11-27 — The pair built and self-tested under action/ (round run_00mwxfl16r_7a5a85896512)

**Status:** Landed  **Commits:** `1c60127`, `7331f20`, `2e52a34`, `ce4add1`, `b3a6c0d`, `a8a4943`, `38c3921`, `7dd2673`

### What
The `create`/`delete` composite pair, the shared `lib.sh`, the staged
dispatch+nightly self-test workflow, the local gate, `action/MOVE.md`, a README
consumer section, and the §8 design record — 8 files, +1197 lines, all staged
under `action/`.

### Why
Roadmap item: let GitHub-Actions jobs in other repos (StackRox, Compliance
Operator) stand up kind-ocp clusters. Prow consumers were dropped — they cannot
use composite actions.

### How
One evidence-backed deviation from the roadmap sketch: no buildx setup step
(evidence in the design record). Six review-fix rounds then hardened the pair:
resolvable pins and exact gate wiring, real-runner inputs and single-line
outputs, dispatch-run gating, the invocation-unique reserved default prefix
(one mktemp call both draws and reserves it), single-line input refusals, and
the classification-independent log neutralizer against both runner
workflow-command parsers.

### Decisions & trade-offs
- Staging under `action/` with an authorized move after gating, rejected
  developing directly in `.github/` — the plugin's protectedPaths guard blocks
  every automated run from that tree.
- Local gate asserts exact step wiring instead of emulating `${{ }}`
  expressions — a partial-emulation design had accepted a step that could never
  run (design record).

### Testing / verification
- Local gate scenarios yaml/smoke/e2e/failure/spaced ALL PASS on Docker
  Desktop. The e2e created two full-profile clusters through the actions' own
  scripts installing the published v0.1.1, asserted the clusters JSON contract,
  a credential-leak grep, and clean delete.

### Follow-ups
- Round 14 died on a provider outage mid-verify (network, not a defect); round
  15 re-gated green. The authorized move is the 2026-11-27 entry above.
