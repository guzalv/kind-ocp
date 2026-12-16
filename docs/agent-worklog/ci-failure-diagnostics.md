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

## 2026-12-16 — third review pass: anchored recipe shapes, pull-failure priority, API-path regressions (run_00mxpabc6k, branch cidiag-round)

**Status:** Review returned changes_requested on 7b912d1 with two
P1s and a P2; this entry lands the fixes. The `.github` placement
stays pending exactly as before.

### What
- `test/integration/ci_contract_test.go`: the flag-scanning parser
  is gone. Each go-test target now carries the exact expanded
  command it must hold (`goTestTargets`' pinned specs) — every token
  literal except the `-timeout` value, which is parsed and compared
  as a duration. The three review probes are committed mutations and
  were reproduced live against the real Makefile: a proofs recipe
  without `-tags integration` (zero tagged tests, exit 0 on
  `[no tests to run]`), a `-skip` beside the proofs' `-run` (nothing
  matches, same silent green), and a `&& go test` tail on the core
  recipe (a second, unbudgeted command under the same job) — each
  now refused naming the target, the pinned shape, and the
  deviation. The split targets' filter is pinned to the two proofs
  the guard itself carries (`proofNames`; a rename or a third proof
  moves the guard and the Makefile's `PROOF_TESTS` together), those
  names are checked against the package's real tests, a target
  outside the pinned set (`build`) may not run `go test` at all, and
  the filter must stay single-quoted (unquoted, the shell reads the
  alternation's `|` as a pipe and runs different commands than the
  guard validated). The mutation table holds 33 cases.
- `test/integration/failure_diagnostics_test.go`:
  `summarizePods` skips Succeeded pods — the review's probe: 30
  Succeeded pods followed by one pending ImagePullBackOff pod
  printed only the Succeeded lines plus the overflow line, erasing
  the only pull failure — and renders pods waiting on an image pull
  (`ErrImagePull`, `ImagePullBackOff`, `InvalidImageName`) ahead of
  every other pod line, before the 30-line cap is applied; the
  overflow line now counts the pods actually held back, not the
  skipped ones. New regression
  `TestSummarizePodsCannotHidePullFailures` pins both priority
  rules. The verify node's two kube-API probes are adopted as
  committed subtests of `TestFailureDiagnosticsBoundsAndOrder` (the
  committed suite covered the docker-CLI inventory paths but not the
  API paths): a planted cached kubeconfig points the clientset at a
  black-hole listener — both API listings degrade to the context
  deadline inside the budget while the delete still completes — and
  at an answering HTTP server, which must render the event with its
  count and both waiting pods by image and reason with zero
  degradation lines.
- `Makefile`: the `PROOF_TESTS` comment records the pin — a new
  proof or a rename moves the guard's `proofNames` in the same
  commit. Recipes untouched.
- design §18: the contract-test section rewritten to the anchored
  shapes (including the three probes and the build-target refusal);
  the capture section records the Succeeded skip, the pull-failure
  priority, and the API-path regressions; the proof-split section
  records that a new proof moves the guard's table and the Makefile
  variable together; the placement section fixes the stale fallback
  sentence (the old placed workflow is refused for its job set — two
  missing split jobs plus one unknown job — not the 90/180 inversion)
  and spells out the two hosted probes: a normal test failure proves
  capture-before-cleanup, and a hard Go timeout proves Go names the
  hung test before the job's deadline — running no cleanups, as the
  design already notes.

### Verification (Dockerless; the parallel recipe round holds the daemon)
- `make test` 45 packages ok / 0 FAIL; `make lint` 0 issues; `go
  vet` clean tagged and untagged; `gofmt` clean; `actionlint` clean
  on the untouched staged workflow.
- Contract: `TestCIContractHolds` green against the real staged
  workflow and real Makefile (10m<15, 60m<65, 150m<155 with 5 min
  headroom); all 33 mutation cases bite with the expected violation
  text. The three review probes were additionally reproduced live
  against the real Makefile (mutate, fail, restore clean): each was
  refused with the pinned-shape message naming the target.
- The dual-path fallback re-proven live on the new guard: staged
  copy aside, the guard read the placed `.github/workflows/ci.yaml`
  (the old workflow) and refused it with exactly the three
  documented job-set violations; green again on restore.
- Diagnostics: `TestFailureDiagnosticsBoundsAndOrder` green — the
  stalled-inventory case degrades within the 750 ms test budget with
  the record and host-disk lines rendered and capture-before-delete
  ordering pinned; the black-hole API case degrades at the context
  deadline (0.76 s against the 750 ms budget) with both listing
  degradations naming `context deadline exceeded`; the
  answering-API case renders the event with its count and both
  waiting pods (init containers included) by image and reason with
  zero degradation lines; a passing run asks the CLI nothing.
  `TestSummarizePodsCannotHidePullFailures` green: 35 Succeeded pods
  plus one pull failure renders exactly the pull failure, and 35
  pending pods plus one pull failure at the end renders the pull
  failure first with the overflow line counting exactly the 6 pods
  held back.

### Hosted evidence (unchanged slot)
- Still pending the placement: the two hosted probes (a normal test
  failure's captured diagnostics; a hung test's Go-timeout panic
  naming the test) plus the split-job durations — recorded here by
  the orchestrator or a follow-up round, per design §18's placement
  section.

## 2026-12-16 — fourth review pass: within-pod pull priority, filter as a pinned token (run_00mxpabc6k, branch cidiag-round)

**Status:** Review returned changes_requested on 831ce87 with one P1
and a simplicity gate, plus a non-blocking P2 (deferred, recorded
below); this entry lands the two required fixes. The `.github`
placement stays pending exactly as before.

### What
- `test/integration/failure_diagnostics_test.go`: `summarizePods`
  renders a pod's pull waits first within the pod's own line, not
  only pod-first across pods. The review's same-pod probe: a pod
  with four sidecars waiting in CreateContainerConfigError followed
  by one app in ImagePullBackOff joined the entries in scan order,
  and the 1000-byte line bound cut the pull entry — the only signal
  that explained the failure — while the sidecar noise survived.
  The pull wait now leads its line; the entry format (reason ahead
  of the variable-length message) and every bound are unchanged.
  New regression subtest in TestSummarizePodsCannotHidePullFailures
  pins the probe: the pull image and reason render, ahead of every
  ordinary wait, under the cut.
- `test/integration/ci_contract_test.go` (simplicity gate): the
  split targets' filter is a fixed token in each target's pinned
  spec — the guard's own `proofPattern`, single quotes included —
  instead of a second parsed slot. The exact token comparison now
  checks the quotes and the complete filter and displays the
  literal expected token on deviation; `specPattern`,
  `unquoteFilter`, `expandedTarget.pattern`, and the separate
  pattern-equality check are gone. The unquoted-filter and
  partition-drift mutations now expect the shape refusal, which
  carries the expected token verbatim; case count unchanged (33),
  and `make -n`, the duration check, and the missing-tag /
  extra-filter / shell-tail mutations are untouched.
- design §18: the proof-split and contract-test sections record the
  literal-token pin; the capture section records the within-line
  pull priority; the bounds paragraph now states the shared-budget
  limitation honestly (see Deferred).

### Verification (Dockerless; the parallel recipe round holds the daemon)
- The new regression was run red first against the unfixed renderer
  and reproduced the review's probe verbatim: the only rendered line
  named the four sidecars and omitted both `example.test/app:v1`
  and `ImagePullBackOff`. Green after the fix; the two prior
  subtests and TestSummarizePodsNamesPullProblems,
  TestFailureDiagnosticsBoundsAndOrder, TestTruncateCutsAndMarks
  stay green under the tag without a daemon.
- `make test` 45 packages ok / 0 FAIL; the changed package re-run
  untagged and uncached, ok; `make lint` 0 issues; `go vet` clean
  tagged and untagged; `gofmt` clean; `actionlint` clean on the
  untouched staged workflow.
- Contract: TestCIContractHolds green against the real staged
  workflow and real Makefile (10m<15, 60m<65, 150m<155 with 5 min
  headroom); all 33 mutation cases bite with the expected violation
  text. Live probe against the real Makefile (mutate → refuse →
  restore clean): with the core recipe's filter unquoted, the guard
  refused naming the target and both shapes, the expected one
  carrying the literal quoted token
  `-skip '^TestComplianceOperatorFitness$|^TestStackRoxSensorRoleDiscovery$'`.

### Deferred (review P2, non-blocking)
- The capture's 2-minute budget is shared across the run's clusters:
  a stalled first cluster's API consumes it and later clusters'
  queries degrade at the deadline. Recorded in design §18's bounds
  paragraph. Hardening later means a per-cluster budget split plus a
  stalled-first/answering-second regression under the same total
  bound (the review's suggested shape).

### Hosted evidence (unchanged slot)
- Still pending the placement: the two hosted probes (a normal test
  failure's captured diagnostics; a hung test's Go-timeout panic
  naming the test) plus the split-job durations — recorded here by
  the orchestrator or a follow-up round, per design §18's placement
  section.

## 2026-12-16 — fifth review pass: the reason leads inside the entry (run_00mxpabc6k, branch cidiag-round)

**Status:** Review returned changes_requested on 934ef5b with one P1
(the per-entry cut could erase the only image-pull reason when the
image reference is long); this entry lands it. The `.github`
placement stays pending exactly as before.

### What
- `test/integration/failure_diagnostics_test.go`: a waiting entry
  now renders the reason before the variable-length image and
  message (`container app waiting ImagePullBackOff image …: …`). The
  review's probe: a valid-length 287-byte digest reference put the
  entry's only waiting reason past the 300-byte entry cut — the
  rendered line named a clipped digest and no reason at all. Labels,
  bounds, and the truncation marker are unchanged; the same-pod
  regression's pinned substring and the answering-API regression's
  two pinned lines move to the new order. New subtest in
  TestSummarizePodsCannotHidePullFailures ("a pull failure's reason
  survives a long image reference") pins the probe: the reason,
  recognizable image text, the cut marker, and the line bound.
- design §18: the capture section records the entry-internal
  reason-first order, and the bounds paragraph now names the 300-byte
  cap as covering whole waiting entries (not only event messages).

### Verification (Dockerless; the parallel recipe round holds the daemon)
- The new subtest was run red first against the unfixed renderer and
  reproduced the review's probe verbatim: the only rendered line
  began `stackrox/admission container app image registry.example.test/stackrox/abcd…`
  and continued into a clipped digest with no waiting reason anywhere
  in it. Green after the reorder, with the reason leading and the
  image's registry prefix recognizable under the marker. All other
  tagged
  diagnostics regressions green uncached
  (TestSummarizePodsNamesPullProblems, the three prior
  TestSummarizePodsCannotHidePullFailures subtests,
  TestSummarizeEventsBoundsAndTruncates, TestTruncateCutsAndMarks,
  TestFailureDiagnosticsBoundsAndOrder — the answering-API case pins
  both waiting pods in the new order with zero degradation lines).
- `make test` 45 packages ok / 0 FAIL; `make lint` 0 issues; `go
  vet` clean tagged and untagged; `gofmt` clean; `actionlint` clean
  on the untouched staged workflow.
- Contract: TestCIContractHolds green uncached against the real
  staged workflow and real Makefile (10m<15, 60m<65, 150m<155); all
  33 mutation cases green. Neither the Makefile nor the staged
  workflow changed this pass.
- `.github` carries no working-tree change (git status names only
  the test file and the two docs).

### Deferred (review P2, non-blocking, unchanged)
- The capture's 2-minute budget is shared across the run's clusters:
  a stalled first cluster's API consumes it and later clusters'
  queries degrade at the deadline. Recorded in design §18's bounds
  paragraph. Hardening later means a per-cluster budget split plus a
  stalled-first/answering-second regression under the same total
  bound (the review's suggested shape).

### Hosted evidence (unchanged slot)
- Still pending the placement: the two hosted probes (a normal test
  failure's captured diagnostics; a hung test's Go-timeout panic
  naming the test) plus the split-job durations — recorded here by
  the orchestrator or a follow-up round, per design §18's placement
  section.
