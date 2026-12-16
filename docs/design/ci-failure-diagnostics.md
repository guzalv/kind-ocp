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
| core-shard (×4) | `make integration-core-N` | 30m | 35 |
| integration-proofs | `make integration-proofs` | 150m | 155 |
| lint-verdict, core-verdict, proofs-verdict | the battery verdict, no go test | — | 5 |

Budgets against observed durations; §19 re-derived them from the
2026-12-16 hosted runs and shards the core row: the core share
measured 63.7 m serial now runs as four ~16 m shards, each on a 30 m
Go deadline under a 35 m job budget, with three wrapper jobs (5 m
each, no go test) reporting the battery verdict. The shard legs have
never run hostedly, so their cold-start costs are allowances until
the first sharded run records them. The proofs' 150 m is sized by
the local worst case, not the hosted number: the stackrox proof
alone is budgeted 120 m locally. `make integration` (the full local
suite, one binary) keeps its 180 m; CI does not run it. The sharded
jobs' own hosted timings land with the placement and retune nothing
without a recorded run.

Retune a budget only with a recorded run, and never above its job's
`timeout-minutes` minus headroom — the Go deadline must sit at most
there, and the contract test refuses any other shape.

### The proof split

(§19 supersedes the core half of this split: the core now runs as
four shard targets with parsed `-run` filters, and the wrappers
§19 adds are the one sanctioned `if:` carriers — a pinned
`always()`, since a wrapper must run its verdict even when a worker
fails. Everything below still describes the proofs' half and the
partition property.)

The two product proofs — the Compliance Operator fitness proof
(`TestComplianceOperatorFitness`) and the StackRox consumer proof
(`TestStackRoxSensorRoleDiscovery`) — run in their own job
(`integration-proofs`); every other test runs in `integration-core`.
The partition is by name alone: `integration-core`'s `-skip` pattern
equals `integration-proofs`'s `-run` pattern — both written once as
the Makefile's `PROOF_TESTS` variable, and pinned by the contract
test as the same literal quoted token in both targets' expanded
shapes, so the two halves cannot drift apart — and nothing else
changes: the same tests, never a weakened set. The contract test
expands both recipes through `make -n` and checks the pattern's two
names against the package's real tests — so a new proof or a rename
moves the guard's table and `PROOF_TESTS` in the same commit, never
silently. New tests join the core by default.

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
its floor (`hostFreeFloor`). Succeeded pods are skipped — a
completed Job is noise that cannot explain a red run, and thirty of
them will fill the pod cap before the pending pod that can — and a
pod waiting on an image pull renders ahead of every other pod line,
before the cap is applied, with the pull wait leading its own pod's
line as well (a line is bounded as a whole, and ordinary waits
joined ahead of it could push it past the cut), and with the reason
leading the image and message inside the entry (the entry has its
own cut, and a long image reference could bury the reason past it),
so benign volume cannot hide the one pull status that explains the
failure.

Mechanism: the client helpers (`testClientAt`,
`defaultProfileClient`) return a `diagnosticsClient` — a
`*kindocp.Client` whose `Delete` captures first when `t.Failed()`.
Hooking `Delete` is what makes the ordering structural: `t.Cleanup`
is LIFO, so a capture registered by the helpers would run after each
test's own cleanup delete, too late to see live clusters. The gate is
failure-only, so passing runs and expected-failure tests stay quiet.

Bounds: the whole capture runs under a 2-minute context — one
budget shared across the run's clusters, so a wedged first cluster's
API can consume it and leave later clusters' API queries degrading
at the deadline (a recorded limitation, review P2 deferred: the
capture is best-effort evidence, and a later cluster may show only
its record line and the degradations); events and pod lines are
capped at 30 each, event messages and whole waiting entries at 300
bytes, and a whole rendered pod line at 1000 bytes; every capture
error degrades to a log line.
Nothing prints kubeconfig contents — the state root holds
cluster-admin credentials. The section is best-effort evidence; the
delete is the guarantee.

Every query that can reach a wedged daemon runs under that context
through a path that honors it. The live inventory is the subtle one:
kind's library List ignores its context (the provider checks ctx,
then calls context-free kind methods), so the capture enumerates the
prefix's clusters through the preflight's cancellable docker CLI
probe instead — `docker ps -a` over kind's cluster label, the same
query kind itself makes, killed at the context's deadline. The
kubeconfig for a cluster's API queries comes from the state cache
only (`CachedKubeconfig`): create exports it before any layer runs,
a missing cache degrades to the daemon-side state, and
`Kubeconfig()`'s re-export would run through kind's context-free
path — the one bound this capture exists to keep. The state records
and the host-disk headroom are local reads that need no bound, and
both render whatever the daemon did: the record lines name how far
the create got even while the inventory stalls, and the disk
headroom is reported unconditionally — a listing error must not
starve the one measurement that is always available. Init
containers are rendered beside regular ones: an init image's pull
failure lives in InitContainerStatuses, and its Warning event may
have rotated away. The Dockerless regression
(TestFailureDiagnosticsBoundsAndOrder) drives the real Delete
wrapper with a stalling, erroring, and answering PATH shim over the
docker CLI plus a recording provisioner, and pins the degradation
lines, the budget, and capture-before-delete ordering. The kube API
path gets the same treatment without a daemon: a planted cached
kubeconfig points the clientset at a black-hole listener (accepts,
never answers) — both API listings must degrade to the context
deadline inside the budget while the delete still completes — and at
an answering HTTP server, which must render the event with its count
and both waiting pods by image and reason with zero degradation
lines.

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
`make test` (lint-unit) with no Docker, and in the tagged suites. It
parses the workflow the dual-path resolution returns — the staged
copy this round, the placed file after the move — and expands the
Makefile's four go-test targets through `make -n` (dry run:
variables and `$$` resolved, nothing executed, `GO` forced so the
environment cannot change what the guard reads), so the budgets it
validates are exactly the ones make would run. The expanded command
must match the exact token sequence the guard pins for that target —
the integration tag, `-count=1`, `-v`, the package pattern, which
filter flag the target carries, and the split targets' quoted filter
itself — with only the `-timeout` value free (parsed as a positive
unit-ful duration; zero disables Go's deadline outright, and a hang
then reports nothing at all). The filter token is a literal: the
guard's own pattern, single quotes included — an unquoted
alternation would make the shell read `|` as a pipe and run
different commands than the guard validated. The anchoring is the
point, and each escape it closes was a green probe against the
earlier flag-scanning guard: a recipe without `-tags integration`
runs zero tagged tests and exits 0 on `[no tests to run]`; a `-skip`
beside the proofs' `-run` matches nothing and exits 0 the same way; a
`&& go test` tail adds a second, unbudgeted command under the same
job. A target the guard does not pin as a go-test target (`build`)
may not run `go test` at all. All three probes are committed
mutations.

The workflow side is a fixed job-to-command mapping, not target
discovery: exactly the jobs of the split design, each running exactly
its one make invocation (`lint-unit` → `make build test`,
`integration-core` → `make integration-core`, `integration-proofs` →
`make integration-proofs`). §19 grows the job set to six — the core
job becomes the four-leg `core-shard` matrix, and three wrapper jobs
own the required contexts — with the guard pinning the whole shape. A job that stops matching — renamed,
collapsed into another, carrying extra invocations, or a job the
mapping does not know — is a refusal naming the job, so the split
cannot silently lose a leg while its target is still mentioned
somewhere. Job budgets are checked against what their command
actually runs: integer `timeout-minutes` at least the expanded Go
deadline plus headroom, compared as durations, so 60m59s under 65m
has 4m1s of headroom and fails, where minute truncation would pass
it. No job and no step may carry an `if:` — every job inherits the
workflow's triggers, and the nightly must keep covering the full
suite; a step skipped on a trigger would drop a leg while still
naming its target. Also refused: an artifact-upload step; a trigger
set other than the standing three; any permissions other than
`contents: read`; a pinned proof name that is no real test; and any
deviation from a target's pinned shape — a split filter that is not
the guard's pattern, an unquoted one, or a target expanding to more
than one recipe line. Its mutation table proves
each refusal bites against scratch Makefiles expanded by the same
make path, and its resolution test pins the
staged-wins / placed-fallback / neither-present behavior (neither
present fails naming both paths — the guard never passes vacuously).
The guard needs `make` on PATH and fails closed without it: a run
that skipped it would be a green pass that proved nothing.

## The staged placement

Workflow nodes cannot edit `.github` — the session protection
refuses it (the first attempt at this item stopped at exactly that
refusal, as it must) — so the new ci.yaml content authors at an
unprotected staging path: `tools/ci/workflow-staging.yaml`, whose
header comment records the intended placement. After this round's
gates pass, the orchestrator performs the placement in a normal
session:

    git mv -f tools/ci/workflow-staging.yaml .github/workflows/ci.yaml

The `-f` is required, not optional: the destination is a tracked
file that already exists (the old workflow), and git-mv(1) refuses
to overwrite an existing destination without it. The placement is a
MOVE, not a copy — the staging copy must not survive it — and the
orchestrator verifies exactly that after the move: a copy left at
the staging path would silently shadow the live workflow for the
contract test, which prefers the staged path while it exists. The
branch push that follows makes the hosted PR run the live proof,
and the move itself needs no test edit (the contract test resolves
the workflow at either path). Until the move lands,
`.github/workflows/ci.yaml` stays byte-identical to the old
workflow — which the contract test's fallback refuses for its job
set: both split jobs missing, the old single `integration` job
unknown to the guard.

The hosted evidence is two deliberate probes, and both belong in the
worklog's evidence slot:

1. A normal test failure — any assertion failing — proves the
   capture runs before cleanup: the red run's log carries the
   diagnostics section naming record status, Warning events, waiting
   pods with their images, and host-disk headroom, for clusters that
   are gone by the time anyone reads it.
2. A hard Go timeout — a test that hangs past its target's
   `-timeout` — proves the hierarchy's reporting direction: Go's
   panic names the hung test and its stack while the job is still
   inside its `timeout-minutes`, so the red never arrives as a bare
   deadline-killed X. A Go timeout panic skips cleanups by Go's own
   design (above), so this probe proves the deadline reports — the
   capture does not run in it.
