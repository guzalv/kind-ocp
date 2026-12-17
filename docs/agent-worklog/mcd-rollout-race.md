# MCD rollout-race — bounding the single-node machine-config stall

Standing behavior lives in docs/design/machine-config-operator.md (the
daemon-pod re-synchronization section); this file records the change
events.

## 2026-12-17 — the round: the recovery un-gated, every shape gets it (run_00mxrn6jx3_356720e98ef3, draft PR #29, branch fix/mcd-rollout-race)

**Status:** implemented; draft PR #29 open for this round's gates and CI
**Commits:** see the branch; draft PR: https://github.com/stackrox/kind-ocp/pull/29

### What
- `waitForControllerConfig`/`waitForControllerConfigResync` lost their
  `workerBearing` parameter; `resyncStuckDaemonPods` (grace 2 m) now
  runs on every cluster shape, bounding a chain stuck in the
  operator's daemon rollout wait at ~2 m instead of the operator's
  ten-minute poll.
- The "a single-node chain never re-synchronizes" subtest became the
  single-node recovery proof (one-node world: DaemonSet desired 1,
  one owned crash-looping pod, controller Deployment absent → deletes
  exactly that pod, converges when the ControllerConfig appears).
- Comments stating the worker-bearing scope reworded (Apply's
  node-set comment, `waitForControllerConfig`'s doc, the resync
  test's header); docs/design/machine-config-operator.md records the
  decision and owner date.

### Why
The pinned operator's `waitForDaemonsetRollout` (1 s poll, 10 m
budget, passes only while `status.numberUnavailable == 0`) can lose
its sub-2 s availability-window race on any shape; the recorded
4m25 s stall (2026-12-09, `create --count 3`) was a single-node
chain. The recovery existed but was worker-gated, so the default
shape never got it. Owner decision 2026-12-17 supersedes the earlier
single-node exclusion. Diagnosis (outside this repo):
~/ai/current-work/kind-ocp-mcd-rollout-race.md.

### Decisions & trade-offs
- Gate removal over reducing `daemonResyncGrace`: the gate
  short-circuits before the grace check, so single-node stayed
  unreachable at any grace; the existing 2 m grace is the bound.
- No reproduction chase (owner decision): six create runs (18 layer
  instances) never reproduced the stall; the recovery bounds it
  regardless of which of the three candidate triggers fired.
- Grace stays 2 m; the operand-image pre-pull stays worker-only; the
  pinned operator and the daemon crash (expected substrate behavior)
  stay untouched.

### Testing / verification
- Hermetic: `TestWaitForControllerConfigResync` green — the new
  single-node subtest plus the nine existing subtests unchanged in
  meaning; `TestResyncStuckDaemonPods` unchanged and green.
- `make test` green (untagged CI contract guard included — no new or
  renamed test functions, so no SHARD_N_TESTS/goTestTargets change);
  `make lint` 0 issues.
- Integration (Docker, run family `kindocp-it-mc-rollout-race-*`,
  umask 022 — the default 0002 umask makes `t.TempDir()` state roots
  group-writable and the state-root check refuses them; environmental,
  not a product failure): SHARD_3's `TestMachineConfigLayer`
  (single-node, full profile) PASS 312.5 s and
  `TestMachineConfigLayerWithWorkerNode` PASS 303.8 s — both shapes
  converge end to end, the daemon pods show the recorded re-exec
  crash, and no containers or volumes remain afterwards.

### Follow-ups
- The stall's exact trigger (pod replacement, informer sync block, or
  node restart) stays undiagnosed by owner decision.
