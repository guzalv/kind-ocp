# 18. CI result identifies what broke — design record (§18)

History: docs/agent-worklog/ci-failure-diagnostics.md.

## The problem this record retires

The pre-§18 shape inverted the invariant: the job's `timeout-minutes`
(90) sat under the Go deadline of the suite it ran (180 m), so a hang
or slow run ended as GitHub's kill first — a red X with no failing
test name and nothing naming the broken layer.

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

The core row is §19's: the measured 63.7 m serial share now runs as
four ~16 m shards, each on a 30 m Go deadline under a 35 m job
budget, with three wrapper jobs (5 m each, no go test) reporting the
battery verdict. The proofs' 150 m is sized by the local worst case,
not the hosted number: the StackRox proof alone is budgeted 120 m
locally. `make integration` (the full local suite, one binary) keeps
its 180 m; CI does not run it. Retune a budget only with a recorded
run, and never above its job's `timeout-minutes` minus headroom — the
contract test refuses any other shape.

### The proof split

(§19 supersedes the core half of this split: the core now runs as
four shard targets with parsed `-run` filters, and the wrappers §19
adds are the one sanctioned `if:` carriers — a pinned `always()`,
since a wrapper must run its verdict even when a worker fails.
Everything below still describes the proofs' half and the partition
property.)

The two product proofs — the Compliance Operator fitness proof
(`TestComplianceOperatorFitness`) and the StackRox consumer proof
(`TestStackRoxSensorRoleDiscovery`) — run in their own job
(`integration-proofs`); every other test runs in `integration-core`.
The partition is by name alone: `integration-core`'s `-skip` pattern
equals `integration-proofs`'s `-run` pattern — both written once as
the Makefile's `PROOF_TESTS` variable, and pinned by the contract
test as the same literal quoted token in both targets' expanded
shapes, so the two halves cannot drift apart. The contract test
expands both recipes through `make -n` and checks the pattern's two
names against the package's real tests, so a new proof or a rename
moves the guard's table and `PROOF_TESTS` in the same commit, never
silently. New tests join the core by default. Both jobs inherit the
workflow's triggers (`pull_request`, `workflow_dispatch`, `schedule`),
so the nightly covers the full suite; no job may carry an `if:` (the
contract test refuses one — it would break nightly coverage).

### The failure diagnostics capture

Before any cleanup deletes a failing run's clusters, a bounded
diagnostics section lands in the job log: per cluster — record status
and layer list (against the create error in the log, this names how
far the run got), Warning events, and the pods that are not running
or whose containers wait (image-pull failures carry the image in
reason and message) — plus host-disk free space through the
preflight's own source (`hostDisk`) against its floor
(`hostFreeFloor`). Benign volume must not hide the one pull status
that explains the failure: succeeded pods are skipped (a completed
Job is noise that cannot explain a red run, and thirty of them will
fill the pod cap before the pending pod that can), a pod waiting on
an image pull renders ahead of every other pod line, before the cap
is applied, and the reason leads the image and message inside the
entry (each line and entry is bounded as a whole, and a long image
reference could bury the reason past the cut).

Mechanism: the client helpers (`testClientAt`,
`defaultProfileClient`) return a `diagnosticsClient` — a
`*kindocp.Client` whose `Delete` captures first when `t.Failed()`.
Hooking `Delete` is what makes the ordering structural: `t.Cleanup`
is LIFO, so a capture registered by the helpers would run after each
test's own cleanup delete, too late to see live clusters. The gate is
failure-only, so passing runs and expected-failure tests stay quiet.

Bounds: the whole capture runs under a 2-minute context — one budget
shared across the run's clusters, so a wedged first cluster's API can
consume it and leave later clusters degrading at the deadline (a
recorded limitation: the capture is best-effort evidence, and a later
cluster may show only its record line and the degradations); events
and pod lines are capped at 30 each, event messages and whole waiting
entries at 300 bytes, and a whole rendered pod line at 1000 bytes;
every capture error degrades to a log line. Nothing prints kubeconfig
contents — the state root holds cluster-admin credentials. The
section is best-effort evidence; the delete is the guarantee.

Every query that can reach a wedged daemon runs under that context
through a path that honors it. kind's library List ignores its
context, so the capture enumerates the prefix's clusters through the
preflight's cancellable docker CLI probe instead — `docker ps -a`
over kind's cluster label, the same query kind itself makes, killed
at the context's deadline. A cluster's kubeconfig comes from the
state cache only (`CachedKubeconfig`): `Kubeconfig()`'s re-export
would run through kind's context-free path — the one bound this
capture exists to keep. The host-disk headroom is a local read that
needs no bound and is reported unconditionally — a listing error must
not starve the one measurement that is always available. Init
containers are rendered beside regular ones: an init image's pull
failure lives in InitContainerStatuses, and its Warning event may
have rotated away. The Dockerless regression
(TestFailureDiagnosticsBoundsAndOrder) and its planted-kubeconfig
kube-API variant pin the degradation lines, the budget,
capture-before-delete ordering, and the rendered shapes.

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
parses the placed workflow and expands the Makefile's go-test targets
through `make -n` (dry run: variables and `$$` resolved, nothing
executed, `GO` forced so the environment cannot change what the guard
reads), so the budgets it validates are exactly the ones make would
run.

The expanded command must match the exact token sequence the guard
pins for that target — the integration tag, `-count=1`, `-v`, the
package pattern, which filter flag the target carries, and the split
targets' quoted filter itself — with only the `-timeout` value free
(parsed as a positive unit-ful duration; zero disables Go's deadline
outright, and a hang then reports nothing at all). The filter token
is a literal: the guard's own pattern, single quotes included — an
unquoted alternation would make the shell read `|` as a pipe and run
different commands than the guard validated. Each escape the exact
shape closes was a green probe against the earlier flag-scanning
guard: a recipe without `-tags integration` runs zero tagged tests
and exits 0 on `[no tests to run]`; a `-skip` beside the proofs'
`-run` matches nothing and exits 0 the same way; a `&& go test` tail
adds a second, unbudgeted command under the same job. A target the
guard does not pin as a go-test target (`build`) may not run `go
test` at all.

The workflow side is a fixed job-to-command mapping, not target
discovery: exactly the jobs of the split design, each running exactly
its one make invocation — §19 grows the job set to six with the guard
pinning the whole shape — so the split cannot silently lose a leg
while its target is still mentioned somewhere. Job budgets are
checked against what their command actually runs: integer
`timeout-minutes` at least the expanded Go deadline plus headroom,
compared as durations, so 60m59s under 65m has 4m1s of headroom and
fails, where minute truncation would pass it. Also refused: an `if:`
on any job or step (every job inherits the workflow's triggers, and
the nightly must keep covering the full suite; a step skipped on a
trigger would drop a leg while still naming its target); an
artifact-upload step; a trigger set other than the standing three;
any permissions other than `contents: read`; a pinned proof name that
is no real test; and any deviation from a target's pinned shape. Its
mutation table proves each refusal bites against scratch Makefiles
expanded by the same make path. The staging-path refusal is
entry-sensitive: a staging copy — alone or beside the placed file —
is a refusal naming both paths, and so is any other entry at the
staging path — a directory, even a dangling symlink, which a read
would report as absence (the probe is lstat; only a missing entry
falls through, and a failed lookup refuses too). The staged body is
never returned, and neither file present fails the same way — the
guard never passes vacuously. The guard needs `make` on PATH and
fails closed without it: a run that skipped it would be a green pass
that proved nothing.

## The staged placement

Workflow nodes cannot edit `.github` — the session protection refuses
it — so the new ci.yaml content was authored at an unprotected
staging path, `tools/ci/workflow-staging.yaml`, until the gates
passed; a normal session then performed the placement:

    git mv -f tools/ci/workflow-staging.yaml .github/workflows/ci.yaml

The `-f` is required, not optional: git-mv(1) refuses to overwrite an
existing tracked destination without it. The placement is a MOVE, not
a copy — the staging copy did not survive it. The contract test reads
the placed file alone and refuses a staging copy beside it: a copy
left at the staging path would otherwise silently shadow the live
workflow for the guard — a file GitHub never runs.

The hosted evidence is two deliberate probes:

1. A normal test failure — any assertion failing — proves the
   capture runs before cleanup: the red run's log carries the
   diagnostics section for clusters that are gone by the time anyone
   reads it.
2. A hard Go timeout — a test that hangs past its target's
   `-timeout` — proves the hierarchy's reporting direction: Go's
   panic names the hung test and its stack while the job is still
   inside its `timeout-minutes`, so the red never arrives as a bare
   deadline-killed X. A Go timeout panic skips cleanups by Go's own
   design (above), so this probe proves the deadline reports — the
   capture does not run in it.
