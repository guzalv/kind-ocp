# CI result identifies what broke

Standing design: [docs/design/ci-failure-diagnostics.md](../design/ci-failure-diagnostics.md)
(§18). This file records the change events.

## 2026-12-15 — deadline hierarchy, proof split, failure diagnostics, staged workflow (run_00mxpabc6k, branch cidiag-round)

**Status:** Committed on the round branch. The `.github` placement is
pending: the orchestrator performs it in a normal session after this
round's gates pass (design §18, "The staged placement").

### What
- `tools/ci/workflow-staging.yaml`: the next ci.yaml, staged at an
  unprotected path. The one integration job (90 m job deadline under
  a 180 m Go deadline — the inversion review must-4 flagged) becomes
  two jobs that inherit every trigger: `integration-core` (65 m) and
  `integration-proofs` (155 m), each running a Go deadline strictly
  under its job budget. The file's header records the intended
  placement and the placement step: a `git mv` that removes the
  staging copy, followed by the branch push whose hosted PR run is
  the live proof.
- `Makefile`: `integration-core` (`-skip` the two proofs, 60 m) and
  `integration-proofs` (`-run` exactly them, 150 m) join
  `integration` (the full local suite, 180 m, unchanged); `test`
  gained an explicit `-timeout 10m`, so every go-test recipe in the
  file states its deadline.
- `test/integration/ci_contract_test.go` (untagged — runs in
  `make test`, no Docker): pins the deadline hierarchy, the
  `-skip`/`-run` partition, the no-upload rule, the trigger set, and
  the read-only permission grant; a 17-case mutation table proves
  each refusal bites. The workflow it guards resolves at one of two
  paths — the staged copy wins while present, the placed file serves
  once the move lands, neither present fails naming both — so the
  orchestrator's `git mv` needs no test edit.
- `test/integration/failure_diagnostics_test.go`: `diagnosticsClient`
  wraps the suite's `*kindocp.Client`; a failing test's cleanup
  captures a bounded section (record status + layers, Warning
  events, waiting-container/image-pull status, host-disk headroom)
  into the log **before** Delete removes the clusters. The helpers
  `testClientAt`/`defaultProfileClient` (and the
  `overrideClient`/`assertDeploymentCarries` signatures) return the
  wrapper — one mechanism, no per-test code.

### Why
A red integration run must say what broke. Before: GitHub's deadline
could kill the job before Go reported (a red X, no test name), and a
failed proof left nothing in the log but its own one-line error — the
2026-12-14 nightly failed with the stackrox profile never reporting
and no evidence of *why* (root cause host-disk-full, refuted
diagnosis in the stackrox worklog).

### How
This is a restart of cancelled run_00mxp5821d. That round authored a
direct `.github/workflows/ci.yaml` edit and correctly stopped when the
session protection refused it — the refusal is honored here, not
evaded: this round never touches `.github`, and
`.github/workflows/ci.yaml` stays byte-identical to the old workflow.
Per the check-pins precedent (tools/check-pins/workflow.yaml →
pins-stale.yaml, a pure `git mv` by the authorized session), the new
content stages at `tools/ci/workflow-staging.yaml` and the contract
test resolves either path.

Partition by name only (`-skip`/`-run` with one shared pattern), not
file moves or build tags — same tests, never a weakened set. The
diagnostics hook sits on `Delete` because `t.Cleanup` is LIFO: a
helper-registered capture would run after each test's own cleanup
delete, too late to see live clusters. Capture bounds: one 2-minute
context, 30 event/pod lines, 300-byte messages; kubeconfig contents
never printed.

### Decisions & trade-offs
- Go's deadline is the reporting one; the job deadline is a backstop
  (+5 min headroom; the hosted overhead it covers measured seconds —
  build+test step 18 s, integration setup to first test ~10 s, run
  49568429343). The item's "the job deadline kills first" clause read
  as the drafting slip it is — its own acceptance bar says the
  opposite, and the contract test pins the correct direction.
- Proofs stay per-PR (public repo, free hosted minutes); the split is
  jobs, not cadence. The core reports first and cheap while the
  proofs pull on their own runner.
- The proofs' 150 m Go budget is sized by the *local* worst case
  (stackrox 120 m standalone + CO proof pulls); a hosted hang reports
  at 150 m instead of never.
- Budgets are one-per-target (no CI-vs-local knobs): the Makefile is
  shared, and the contract test compares the one budget each job runs.

### Testing / verification
- `go vet` clean, tagged and untagged; `make test` green; `make lint`
  0 issues; diagnostics unit tests
  (TestSummarizeEvents/Pods/Truncate) green under the tag, no daemon.
- The contract test reads the staged file and passes. Its fallback was
  proven live: with the staged copy temporarily moved aside, it read
  `.github/workflows/ci.yaml` and failed naming the 90/180 inversion
  verbatim — the guard bites on the old workflow exactly until the
  placement replaces it.
- Hosted durations: no split job has run hostedly yet. The budget
  numbers derive from a green single-job hosted run (2026-12-15, run
  49568429343: integration job 50 m 36 s, lint-unit 34 s; per-test
  durations put the proofs at 14.2 m together and the core at ~36 m).
  The failing nightlies of 2026-12-08..14 ran 59–68 m against the old
  90-minute backstop.
- Hosted evidence after the placement (run URLs, split-job durations,
  the deliberately-failing run naming its test and diagnostics):
  recorded here by the orchestrator or a follow-up round.

### Follow-ups
- Placement (orchestrator, normal session):
  `git mv -f tools/ci/workflow-staging.yaml .github/workflows/ci.yaml`
  (the `-f` is required — the destination is a tracked file that
  exists; corrected 2026-12-16, see the next entry), verify the
  staging path is gone, push the branch, hosted PR run as the live
  proof.
- Branch protection on main names the old `integration (Docker)`
  check; the maintainer must add `integration core (Docker)` and
  `integration proofs (Docker)` at merge.
- Re-check hosted split-job durations after the first nightly on
  main; retune budgets only with a recorded run (the contract test
  enforces the invariant whatever the numbers).

## 2026-12-16 — review fixes: bounded capture, make-expanded contract, executable placement (run_00mxpabc6k, branch cidiag-round)

**Status:** Review returned changes_requested on e757523 with three
P1s and a P2; this entry lands the fixes. The `.github` placement
stays pending exactly as before.

### What
- `test/integration/failure_diagnostics_test.go`: the capture's
  daemon-reachable queries now run only through paths that honor the
  2-minute budget. The live inventory goes through the preflight's
  cancellable docker CLI probe (`docker ps -a` over kind's cluster
  label — the same query kind's own List makes; the label const is
  now exported as `provider/kind.KindClusterLabel`), because kind's
  library List ignores its context and a wedged daemon could hold
  cleanup past the budget. The kubeconfig comes from the state cache
  only (`CachedKubeconfig`); the capture never re-exports through
  kind's context-free path. The state records and host-disk headroom
  are local reads that render whatever the daemon did — a listing
  error no longer skips the disk measurement. Pod rendering includes
  InitContainerStatuses (an init image's pull failure) and bounds
  the whole rendered line at 1000 bytes. A committed Dockerless
  regression (TestFailureDiagnosticsBoundsAndOrder) drives the real
  Delete wrapper with stalling, erroring, and answering PATH shims
  over the docker CLI plus a recording provisioner, and pins the
  degradation lines, the budget, and capture-before-delete ordering;
  a passing run's silence is pinned too. The wrapper keeps the
  single Delete hook (the review's design note: a helper-registered
  capture runs too late under LIFO).
- `test/integration/ci_contract_test.go`: the custom Makefile parser
  is gone. The guard expands the four go-test targets
  (`test`, `integration`, `integration-core`, `integration-proofs`)
  through `make -n` — variables and `$$` resolved, nothing executed,
  `GO` forced — and validates the expanded command, so the budgets
  it checks are exactly the ones make would run. It now refuses
  `-timeout 0`/`0s` (which disables Go's deadline; a positive
  duration is required), headroom computed by minute truncation
  (durations are compared exactly: 60m59s under 65m fails with
  4m1s of headroom), and a workflow that runs no
  `make integration-core` or no `make integration-proofs` while the
  Makefile targets remain (the split must be wired into the
  workflow). The mutation table grew to 22 cases against scratch
  Makefiles expanded by the same make path, adding zero-timeout,
  fractional-headroom, missing-job, and missing-step mutations. The
  guard fails closed without `make` on PATH.
- `Makefile`: the two split recipes share one `PROOF_TESTS` variable
  instead of two literal copies of the pattern — the variable is
  what the make -n expansion reads, so the halves cannot drift.
- `tools/ci/workflow-staging.yaml`, design §18, and the follow-ups
  above: the placement command is now `git mv -f` — the destination
  is a tracked file that exists, and git-mv(1) refuses to overwrite
  an existing destination without `-f`; the plain `git mv` recorded
  before was not executable as written. All three places also record
  the post-move verification: the staging path must be gone, or a
  leftover copy would silently shadow the live workflow for the
  contract test.
- design §18: fixed the inverted budget wording — the Go deadline
  must sit at most (never above) its job's timeout-minutes minus
  headroom — and updated the capture and contract-test sections to
  the mechanism as it now stands.

### Verification (Dockerless; the parallel recipe round holds the daemon)
- `go vet` clean tagged and untagged; `gofmt` clean.
- Contract: TestCIContractHolds green reading the staged file against
  the real Makefile; all 22 mutations bite with the expected
  violation text. The dual-path fallback was re-proven live: with the
  staged copy moved aside the guard read `.github/workflows/ci.yaml`
  and failed naming the 90-minute-job / 180-minute-Go inversion
  verbatim, then passed again on restore.
- Diagnostics: TestFailureDiagnosticsBoundsAndOrder green — the
  stalled-inventory case completes its delete in ~0.8 s against a
  750 ms test budget, renders the record line and the host-disk line
  despite the stall, and proves capture-before-delete ordering in a
  shared event log; the error case degrades naming the docker
  failure; the working case scopes to the prefix and never
  re-exports a kubeconfig; the passing case asks the CLI nothing.
  Renderer unit tests green (init-container pull failure rendered;
  8-container flood line bounded at the 1000-byte cut plus marker).

### Hosted evidence (unchanged slot)
- Still pending the placement: run URLs, split-job durations, and a
  deliberately-failing run's captured diagnostics — recorded here by
  the orchestrator or a follow-up round.

## 2026-12-16 — second review pass: strict recipe shapes, fixed job mapping, provider untouched (run_00mxpabc6k, branch cidiag-round)

**Status:** Review returned changes_requested on d7211b4 with three
P1s and a P2; this entry lands the fixes. The `.github` placement
stays pending exactly as before.

### What
- `test/integration/ci_contract_test.go`:
  - The expanded `go test` command is parsed strictly
    (`parseGoTestCommand`): only the flags the recipes use
    (`-tags`/`-count`/`-v`/`-timeout`/`-skip`/`-run`), each at most
    once, exactly one positive unit-ful `-timeout`, a package
    pattern required. The old token scan read the FIRST `-timeout`;
    go's flag parsing runs the last, so `-timeout 10m -timeout 0`
    disabled the deadline while passing the guard (the review's
    probe, now a committed mutation).
  - The workflow is checked as a fixed job-to-command mapping
    (`jobContract`: `lint-unit` → `make build test`,
    `integration-core` → `make integration-core`, `integration-proofs`
    → `make integration-proofs`) instead of scanning run steps for
    target mentions. The mention-scan accepted a proof step skipped
    on the nightly by a step-level `if:` (steps carried no `if:`
    field) and accepted collapsing both split targets into one job
    with a big enough timeout; both are now refusals, as is any job
    outside the mapping and any step-level `if:` in a mapped job.
    Only the mapped command's targets are expanded and summed — no
    arbitrary-invocation discovery.
  - The mutation table holds 29 cases (was 22): added duplicate
    `-timeout`, unknown flag, dangling value-taking flag, missing
    package pattern, step-level `if:`, collapsed split, and a job
    outside the mapping.
- `internal/provider/kind/kind.go`: the kind cluster label is
  private again (`kindClusterLabel`). The item's non-goal — no
  product-code changes — bars the export the previous entry
  recorded; the integration harness carries its own copy of the
  label (kind's stable public contract, kept in kind's internal
  packages) next to the capture's docker CLI inventory.
- `test/integration/failure_diagnostics_test.go`: the cluster state
  renders `present`/`missing`, not `running`/`missing` —
  `docker ps -a` proves presence, not liveness, and a stopped
  container's API queries degrade to connection-error lines. The
  inventory-error regression checks `firstWith`'s result before
  indexing the event log (a missing degradation line used to panic
  with index −1 instead of failing the assertion).
- design §18: the contract-test section rewritten to the strict
  recipe shape and the fixed job mapping, including the step-`if:`
  and unknown-job refusals.

### Verification (Dockerless; the parallel recipe round holds the daemon)
- `go vet` clean tagged and untagged; `gofmt` clean; `make test`
  45 packages ok / 0 FAIL; `make lint` 0 issues.
- Contract: TestCIContractHolds green against the real staged
  workflow and the real Makefile (all four recipes parse strictly;
  budgets 10m<15, 60m<65, 150m<155 with 5 min headroom); all 29
  mutation cases bite with the expected violation text.
- The dual-path fallback re-proven live: with the staged copy moved
  aside the guard read the placed `.github/workflows/ci.yaml` (the
  old workflow) and refused it naming both missing split jobs and
  the old single `integration` job as unknown — the guard bites on
  the old workflow exactly until the placement replaces it. (The
  old 90/180 inversion itself is no longer named: an unknown job is
  refused before its budget is read.) Green again on restore.
- Diagnostics: TestFailureDiagnosticsBoundsAndOrder green — the
  stalled-inventory case degrades in 0.75 s against the 750 ms test
  budget with the record and host-disk lines rendered and
  capture-before-delete ordering pinned; the erroring case degrades
  naming the docker error without the −1 index; the working case
  renders `state=present`, scopes to the prefix, and never
  re-exports a kubeconfig; a passing run asks the CLI nothing.
- `.github` carries no working-tree change (git status clean over
  the whole tree; only the four files above are modified).

### Hosted evidence (unchanged slot)
- Still pending the placement: run URLs, split-job durations, and a
  deliberately-failing run's captured diagnostics — recorded here by
  the orchestrator or a follow-up round.
