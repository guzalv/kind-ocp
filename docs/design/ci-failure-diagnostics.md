# 18. CI result identifies what broke — design record (§18)

Added 2026-12-15 (review must-4). History: docs/agent-worklog/ci-failure-diagnostics.md.

## The problem this record retires

Until 2026-12-15 the integration job gave GitHub 90 minutes
(`timeout-minutes: 90`) for a Go suite whose own deadline was 180
minutes (`-timeout 180m`). The invariant was inverted: on a hang or a
slow run, GitHub killed the job first — a red X with no failing test
name and nothing naming the broken layer. The failing nightly runs of
2026-12-08..14 ran 59–68 minutes against that 90-minute backstop; one
slow pull away from the kill.

## Design

### Deadline hierarchy (the invariant)

Every job that runs Go tests carries `timeout-minutes` strictly above
the Go deadline of the tests it runs, plus headroom (5 minutes, pinned
by the contract test below) for checkout, `setup-go`, the build, and
the test binary's compile — all outside the `go test -timeout` clock.
Go's deadline is the one that reports: it fires first and names the
running test with its stack. The job deadline is a never-reached
backstop.

| job | runs | Go deadline | job timeout-minutes |
|---|---|---|---|
| lint-unit | `make build test` | 10m (explicit default, per package) | 15 |
| integration-core | `make integration-core` | 60m | 65 |
| integration-proofs | `make integration-proofs` | 150m | 155 |

Budgets against observed durations. The split jobs have never run
hostedly — the placement (below) is still pending — so their shares
derive from a green single-job hosted run (2026-12-15, run
49568429343: integration job 50 m 36 s, lint-unit 34 s): the
per-test durations it logged put the two proofs at 14.2 m together
(CO proof 323.8 s, stackrox proof 529.7 s) and everything else —
the core — at ~36 m. The core's 60 m budget covers that with room
for slow pulls; the proofs' 150 m is sized by the local worst case,
not the hosted number: the stackrox proof alone is budgeted 120 m
locally. `make integration` (the full local suite, one binary) keeps
its 180 m; CI does not run it. The split jobs' own hosted timings
land with the placement and retune nothing without a recorded run.

Retune a budget only with a recorded run, and never below its job's
`timeout-minutes` minus headroom — the contract test refuses that
shape.

### The proof split

The two product proofs — the Compliance Operator fitness proof
(`TestComplianceOperatorFitness`) and the StackRox consumer proof
(`TestStackRoxSensorRoleDiscovery`) — run in their own job
(`integration-proofs`); every other test runs in `integration-core`.
The partition is by name alone: `integration-core`'s `-skip` pattern
equals `integration-proofs`'s `-run` pattern, and nothing else
changes — the same tests, never a weakened set. The contract test
pins the two patterns equal and pins that they name real tests, so a
new proof moves only by editing both patterns (and the guard names
the second edit you forgot). New tests join the core by default.

Both jobs inherit the workflow's triggers (`pull_request`,
`workflow_dispatch`, `schedule`), so the nightly covers the full
suite; no job may carry an `if:` (the contract test refuses one — it
would break nightly coverage).

### The failure diagnostics capture

Before any cleanup deletes a failing run's clusters, a bounded
diagnostics section lands in the job log:
per cluster — record status and layer list (against the create error
in the log, this names how far the run got), Warning events, and the
pods that are not running or whose containers wait (image-pull
failures carry the image in reason and message) — plus host-disk
free space through the preflight's own source (`hostDisk`) against
its floor (`hostFreeFloor`).

Mechanism: the client helpers (`testClientAt`,
`defaultProfileClient`) return a `diagnosticsClient` — a
`*kindocp.Client` whose `Delete` captures first when `t.Failed()`.
Hooking `Delete` is what makes the ordering structural: `t.Cleanup`
is LIFO, so a capture registered by the helpers would run after each
test's own cleanup delete, too late to see live clusters. The gate is
failure-only, so passing runs and expected-failure tests stay quiet.

Bounds: the whole capture runs under a 2-minute context; events and
pod lines are capped at 30 each and messages at 300 bytes; every
capture error degrades to a log line. Nothing prints kubeconfig
contents — the state root holds cluster-admin credentials. The
section is best-effort evidence; the delete is the guarantee.

A Go timeout panic skips cleanups by Go's own design, so the capture
serves test failures, not deadline kills; the deadline hierarchy is
what makes those two outcomes distinct in the first place.

### The state root is never uploaded

Standing constraint, now asserted: no step in ci.yaml may use an
artifact-upload action; the contract test refuses one appearing. The
state root holds cluster-admin kubeconfigs and never leaves the
ephemeral runner.

### The contract test

`test/integration/ci_contract_test.go` is untagged: it runs in
`make test` (lint-unit) with no Docker, and in the tagged suites.
It parses the workflow the dual-path resolution returns — the
staged copy this round, the placed file after the move — and the
real `Makefile`, and refuses:
a job whose `timeout-minutes` is missing, non-integer, or under its
Go deadline plus headroom; a `go test` recipe without an explicit
unit-ful `-timeout`; a run step that is not a make invocation or
names no Makefile target; an artifact-upload step; a job-level `if:`;
a trigger set other than the standing three; any permissions other
than `contents: read`; a `-skip`/`-run` partition mismatch or a
pattern naming no real test; and Makefile shapes it does not
recognize. Its mutation table proves each refusal bites, and its
resolution test pins the staged-wins / placed-fallback / neither-
present behavior (neither present fails naming both paths — the
guard never passes vacuously).

## The staged placement

Workflow nodes cannot edit `.github` — the session protection
refuses it (the first attempt at this item stopped at exactly that
refusal, as it must) — so the new ci.yaml content authors at an
unprotected staging path: `tools/ci/workflow-staging.yaml`, whose
header comment records the intended placement. After this round's
gates pass, the orchestrator performs the placement in a normal
session:

    git mv tools/ci/workflow-staging.yaml .github/workflows/ci.yaml

The placement is a MOVE, not a copy — the staging copy must not
survive it — and the branch push that follows makes the hosted PR
run the live proof. The contract test resolves the workflow at
either path (the staged copy wins while present; the placed file
serves once the staging copy is gone), so the move needs no test
edit. Until the move lands, `.github/workflows/ci.yaml` stays
byte-identical to the old workflow — the inversion the contract
test's fallback still names.
