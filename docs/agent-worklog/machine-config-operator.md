# Machine Config Operator layer (reuse the real MCO)

Retroactive backfill (2026-12-15): reconstructed from git history, design records, and the ledger; not written at implementation time.

## 2026-12-15 — re-pin onto the OKD/SCOS payload (`32c1cca`)

**Status:** Landed  **Commits:** `32c1cca` (with `5b6893a`, the check-pins
OKD-stream machinery, and `56aa656`, the §17 decision record)

### What
The machine-config side of the coupled both-layer re-pin (§17 branch
(d)): the operator moves onto the tracked payload's scos-content
component (`aa5d2b3b…`/`8726f93d…`); `payload.Version` 5.2.0 →
`5.0.0-okd-scos.10`; the FeatureGate table re-derived (11 gates);
kube-rbac-proxy keeps brancz v0.23.1 with the reason recorded (the SCOS
kbrp vendors the reachable x/net set).

### Why
The origin-CI 5.2 tag was re-published and its digests GC'd roughly
daily (five same-class events in a week; the entries below).

### How
MCO three sources changed at the new commit — images.json dropped
frrK8s/kubeVip and renamed the haproxy placeholder; render rewrites
shrank to match. Full rationale:
[released-payload-pins design record](../design/released-payload-pins.md);
change narrative in the
[released-payload-pins worklog](released-payload-pins.md). The service-ca
side: [service-serving-cert](service-serving-cert.md).

### Testing / verification
- Fresh-cluster proof: `TestMachineConfigLayer` PASS, sidecar ready at
  the brancz pin, pools managed by the pinned controller.

## 2026-12-14 — emergency repin: the 5.2 tag GC'd the 12-11 publish (`2bb661b`)

**Status:** Landed  **Commits:** `2bb661b`

### What
The tag was re-published for the `e9c9c326` merge (release-5.2 head,
2026-12-11T23:35Z) and the 12-11 repin's digests GC'd with it (fifth
same-tag GC in a week across this layer and service-ca): the pinned
platform `a54a0f0c` stopped resolving — first seen as a hard create
failure on the live consumer-proof gate, then named dead against the
registry. Re-pinned per `docs/maintenance.md`: commit `e9c9c326`
(release-5.2 head, the same commit the new image's vcs-ref names),
platform `fadba34d`, list `629e3d0b` (5.2 and 5.2.0 both serve it).

### How
The three intervening upstream commits are one PR (OCPBUGS-126565:
kube-rbac-proxy readOnlyRootFilesystem + volume mounts —
runtime-rendered operand content, no `install/` change): all 8 render
sources byte-identical, the 14-gate FeatureGate registration and
payload version 5.2.0 unchanged, sidecar `bb7c6fbf` untouched.
Operator binary re-scanned: seventeen symbol findings — the one delta
from the 12-11 scan is OSV database movement, not the binary; every
remaining finding carries its recorded triage verbatim.

### Decisions & trade-offs
- Landed alongside the cancelled install-order-reversal round: that
  round's uncommitted changes were discarded, the repin was kept and
  pushed.

## 2026-12-11 — emergency repin: the 5.2 tag GC'd the 12-10 evening publish (`e5f43bd`)

**Status:** Landed  **Commits:** `e5f43bd` (VM session, direct on main per
the review-response plan, phase 0)

### What
The tag was re-published ~20:06Z on 2026-12-10 and GC'd the 044f164
pins (`7e136f52`/`a5b7faf9`, 404 confirmed). Re-pinned per
`docs/maintenance.md`: commit `ae173b5c` (release-5.2 head, verified
against the branch API, the same commit the new image's vcs-ref names),
platform `a54a0f0c`, list `dd66a666` (5.2 and 5.2.0 both serve it).

### How
The two intervening upstream commits are OWNERS_ALIASES-only: all 8
render sources byte-identical (SourceDigests unchanged), the 14-gate
registration and payload 5.2.0 unchanged, sidecar `bb7c6fbf` re-probed
alive. Executable re-scan: same toolchain and module set, but the OSV
database moved — 18 findings, the 7 new triaged in the §15 record
(docker 7067 joins the import-graph-negative class; four
symbol-presence-only; 7037/7038 the Red Hat go1.26.10 stdlib DoS class
fixed in go1.26.12/1.27.5 — upstream's rebuild, not ours).

### Testing / verification
- Hermetic suite 43/43, check-pins exit 0 (machine-config current), live
  machine-config gates PASS 327.33 s and 287.07 s with cleanup honored.

## 2026-12-10 — the pin-drift round: second same-day repin (`5bacc63`, run `00mxh93gqh`)

**Status:** Landed (reviewed, security-gated)  **Commits:** `5bacc63`
(merge) + `044f164` `d5a69c8` (round scope also carried the CO dev-feed
repin and StackRox 500.0.1 chart pins — other topics)

### What
The morning repin's `f4a234d9` was GC'd within hours of landing and the
v0.4.1 publish (third same-tag GC in a week). The pindrifs round
absorbed the re-pin per authorization: commit `ba21f8f6` (release-5.2
head, the new image's vcs-ref), platform `7e136f52`, list `a5b7faf9`;
sidecar `bb7c6fbf` re-probed alive.

### How
The five intervening upstream commits are daemon/operator event-dedup
and skopeo-version work: no `install/` or bindata change, all 8 render
sources byte-identical, the 14-gate query set and payload 5.2.0
unchanged. Operator binary re-scanned (govulncheck binary mode): the
same eleven findings, each re-triaged at the new commit's source. The
round also recorded the module-only GO-2022-0451 advisory per security
(`d5a69c8`).

### Testing / verification
- Round live proofs all PASS, staggered behind docker ps checks:
  `TestMachineConfigLayer` 233 s, worker-node 227 s, Sensor 461 s, CO
  fitness 262 s, one full example run exit 0; post-merge hermetic 43/43.

### Follow-ups
- Post-merge check-pins surfaced a fourth event as advisory drift —
  service-ca's tag re-published while its deployed digest still
  resolved; that became the 12-10 service-ca emergency repin
  ([service-serving-cert](service-serving-cert.md)).

## 2026-12-10 — emergency repin: upstream GC'd the 2026-12-06 digest (`3432fe8`; v0.4.1)

**Status:** Landed  **Commits:** `3432fe8` (tag `v0.4.1`), `37bab8a`
(actions default `v0.4.1`)

### What
The post-merge integration suite failed 5/19 at the machine-config
layer: upstream re-published the 5.2 tag and GC'd the 2026-12-06 digest
`fb094b35` — the same origin-CI-tag hazard the service-ca pin records;
main broken for cold-daemon full-profile creates. Re-pinned per
`docs/maintenance.md`: commit `6fec2b27` (release-5.2 head, the new
image's vcs-ref), platform `f4a234d9`, list `173ea844` (5.2 and 5.2.0
both serve it).

### How
The twelve intervening upstream commits are server/test-only; the one
manifest delta (server DaemonSet `--tls-min-version`, bindata,
tolerated); all 8 sources byte-identical; sidecar brancz v0.23.1
re-probed alive. First operator-binary scan record in §15: eleven
findings triaged at the pinned source.

### Testing / verification
- The concurrent-create and Sensor consumer-proof gate failures during
  the rerun traced to leaked clusters and a full Docker disk, not the
  pin — both re-proven on a clean, pruned daemon (366 s / 519 s).
- Full integration suite 19 PASS after the repin; released as `v0.4.1`.

## 2026-12-09 — the MCO layer round (`c752e09`, run `00mxf8b7t2`; v0.4.0 era)

**Status:** Landed (reviewed, security-gated)  **Commits:** `c752e09`
(merge) + `0b7f7bb` `1b8e6fa` `3d37f40` `9379e1a` `538317d` `816b548`
`f7133eb` + 12 review/security round commits (`aef43aa`…`cdcb3fd`).
Roadmap item `b8d1d9e` (2026-12-06). Round started as run
`00mxbtgpyu_2f00948b5f8d` 2026-12-06, route-paused 12-07 (run
`00mxd9d2zv`) when upstream GC'd the service-ca pin, restarted 12-08,
completed 12-09 07:03.

### What
- Incr 1 (`0b7f7bb` + review `1b8e6fa` + security `3d37f40`): the
  pinned origin machine-config-operator (release-5.2 head `b995189b`,
  every operand digest-pinned) proven CVO-less in `internal/verify/mco`
  — pools managed by the real machine-config-controller, a custom pool
  appearing and disappearing with its rendered config. Verdict: the
  real operator runs CVO-less; the MCD degrades on kind's
  Ubuntu-container nodes (recorded, not refused — the Sensor contract
  reads only the pool objects). The security round repinned the
  kube-rbac-proxy sidecar off the origin 5.2 image onto upstream
  v0.23.1 (brancz `bb7c6fbf…`): the origin carry shipped an affected
  x/net (pre-auth HTTP/2 DoS set, GO-2026-6611/CVE-2026-78669 Important
  7.5 and siblings, fixed in x/net v0.60.0) and the metrics port is
  reachable unauthenticated — reproduced before changing anything.
- `9379e1a` + Incr 2 (`538317d`): the thirteen machineconfiguration CRD
  prerequisites join the openshift-api-crds CRDSources (20 → 33,
  byte-identical to the proof's committed digests); the
  `machine-config` layer lands (registered after service-ca — its
  operand pods mount the service-ca secrets — and before route-shim),
  absorbing the probe's machinery; the proof package is deleted.
- Incr 3a (`816b548`, review fixes `fcecf81` `cdab778`): opt-in worker
  nodes — the example gains a worker node with the pools the operator
  serves.
- Incr 3b (`f7133eb`, review fixes `4480bc0` `64748d1` `cdcb3fd`): the
  consumer proof — StackRox Sensor's compliance node-role discovery
  (ROX-34167) proven against the live pools; the example gains
  `--sensor-workers`/`--compliance` opt-in flags.
- Review P1 fixes along the way: pull-secret create-race winner,
  sidecar proven on the live pods (pod spec, not status image),
  owner identity by UID at the ReplicaSet hop; review-simplicity: one
  quay image-pin comparison (`c0c3a3f`), one FeatureGate status builder
  for both layers (`3d248b4`).

### Why
A consumer that *discovers node roles* in OpenShift mode needs the
`machineconfiguration.openshift.io/v1` API plus real MachineConfigPool
objects. Stance settled with the user 2026-12-06: reuse the real
operator through the service-ca round's rendered-manifests pattern,
never a reimplementation or a stub. Rationale:
[design record §15](../design/machine-config-operator.md).

### Decisions & trade-offs
- One image for every operand (the 5.2 MCO stopped shipping separate
  controller/daemon/server images); the sidecar pin moves the rendered
  node MachineConfigs' names with it.
- Render set: eight `install/` files verbatim in the CVO's filename
  order, four anchored rewrites (image refs, payload version 5.2.0,
  images.json/os-image fields); exclusions with reasons in §15
  (vSphere CredentialsRequest, image-references, `0000_90_*`
  monitoring, the `0000_90` deletion manifest).
- MCD degradation on kind nodes recorded, not refused: the pool
  contract is what the grounded consumer reads.

### Testing / verification
- Round completed green (implement → verify → review → security; three
  increments, $3.55). 3a's live gates re-proven on the merged tree:
  `WithWorkerNode` 271.82 s, single-node 238.04 s, monitoring 320.61 s,
  no leftover clusters. 3b's live gate `TestStackRoxSensorRoleDiscovery`
  PASS 753.52 s on fresh clusters.
- Post-merge: wave-exposed test fixtures fixed (`4beb250`, tagged
  `v0.4.0`), actions default bumped (`490eed6`), remote self-test green
  (run 48250727706).

### Follow-ups
- The machineconfig integration-test orphaned-cleanup finding (tester
  backlog note) — paired into the 12-10 hygiene round.
- The same-tag GC hazard drove the emergency repins above and, later,
  the §17 released-payload-pins decision — see the
  [released-payload-pins worklog](released-payload-pins.md).
