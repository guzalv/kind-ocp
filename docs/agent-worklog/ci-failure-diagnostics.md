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
  `git mv tools/ci/workflow-staging.yaml .github/workflows/ci.yaml`,
  push the branch, hosted PR run as the live proof.
- Branch protection on main names the old `integration (Docker)`
  check; the maintainer must add `integration core (Docker)` and
  `integration proofs (Docker)` at merge.
- Re-check hosted split-job durations after the first nightly on
  main; retune budgets only with a recorded run (the contract test
  enforces the invariant whatever the numbers).
