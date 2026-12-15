# Strimzi operator starter example

Retroactive backfill (2026-12-15): reconstructed from git history, design records, and the ledger; not written at implementation time.

## 2026-12-01 — post-item security/review rounds on the install's proof (round 23, run_00mx42xuf9)

**Status:** Landed  **Commits:** `870b1a3`, `3ada81b`, `ab36f5d`, `e035dff`, `2b8b4d1`

### What
Five gate rounds landed after increment 5, hardening the OLM install's
proofs. Each found a field or drift that bypassed every pin the
waits check. Rationale and live-proof detail:
docs/design/strimzi-operator-starter.md (§10), "The OLM install".

### Why
The gates kept finding false-success shapes on reused clusters:
retained Subscription `spec.config`, retained CatalogSource
`spec.image`, settled image/envFrom/volume drift on the operator
Deployment, and unbounded proof capture.

### How
- `870b1a3`: exec transport moved off the deprecated SPDY wrapper
  (`k8s.io/streaming` + client-go's upgrader bridge); render-side
  armor dropped — the rendering tests pin the render invariant
  through the same table the adoption gate reads live objects with.
- `3ada81b`: pre-apply gate refuses a retained Subscription
  `spec.config`; rollout wait proves the operator Deployment's env;
  Kafka config bounds `max.decompressed.message.bytes` at 10 MiB.
- `ab36f5d`: the proof's scope grew to the pod spec's whole runtime
  input set — volumes, env, envFrom, volumeMounts — compared typed
  end to end against the CSV declaration plus apiserver defaulting.
- `e035dff`: expected PodSpec built once before polling, pinned by a
  second independently written expectation.
- `2b8b4d1`: pre-apply gate (first among them) refuses a retained
  CatalogSource `spec.image`; rollout wait compares every container's
  image exactly; proof capture bounded at 1 MiB, cut reads refused.

### Testing / verification
Hermetic suites with mutations proven to bite per round. Live proofs
on the converged two-cluster arm64 prefix (2026-12-01): each finding
staged for real (foreign field managers, suspend-patch-settle-restore
for the image drift), refused with nothing applied, and the in-place
remedy converged the next run.

### Follow-ups
This was the round's last work; the whole round landed on main
2026-12-01 as one activation push `cded3e5..2b8b4d1`.

## 2026-12-01 — increment 5: pins inventory and docs — roadmap item completes

**Status:** Landed  **Commits:** `0792734`

### What
check-pins inventory entries for every new pinned input: three wired
checkers (Strimzi release via the GitHub listing walk, opm server
image via the quay.io same-tag rule, the example's crane pin) and one
recorded exclusion (bundle/CSV image digests — digest-only channel
head). The example README, the root README's pins table, and
docs/maintenance.md's bump procedure all carry the example. The
roadmap checkbox moved only now that all five increments had landed.

### How
The Strimzi release walk gained a plain `X.Y.Z` tag spelling beside
the existing `vX.Y.Z` (parameter, not a fork). Every pin is read from
`strimizipins`, the single source. The README gained two operational
warnings from the review rounds: never delete a node pool by itself
(it holds the KRaft controller role), and editing a pool's pod
template rolls the broker and discards ephemeral data.

### Testing / verification
Live check-pins report 2026-12-01: exit 0, 16 entries (6 current,
4 drifted, 0 unknown, 6 excluded). Both crane entries report the
pre-existing v0.22.1-vs-v0.21.5 advisory drift.

## 2026-12-01 — increment 4: readiness gate — run-unique topic, cross-cluster consume proof

**Status:** Landed  **Commits:** `ae65146`, `98dd520`

### What
`examples/strimzi/proof`: a run-unique topic and five run-unique
messages produced on cluster 1, then a consumer on every target
cluster reading exactly this run's messages from that cluster's own
Kafka within a bounded wait. Converging re-runs re-prove the gate
with their own new messages.

### Why
The end-to-end proof the roadmap item specified: topic produced on
cluster 1, replicated by MirrorMaker 2, consumable from cluster 2.

### How
The proof runs the Kafka CLI tools the broker image carries, inside
the broker pod through the exec subresource — zero cluster objects
left behind, argv-only (no shell), every call bounded. The exec
transport is SPDY through client-go's redirect-rejecting executor,
with a context-bound dial because the stock transport stalls past
every bound on a withheld upgrade response. Only completed reads
prove: a failed or cut call's output proves nothing (`98dd520`).

### Testing / verification
Hermetic fake-execer scenario tests pin argv, stdin, retry shape,
duplicate tolerance, foreign-message refusal, and per-call bounds.
Live 2026-12-01 on the converged arm64 prefix: five messages
consumed from cluster 2 under `source.<topic>`, exit 0; the re-run
minted its own topic; an independent kubectl read confirmed no
cross-run contamination.

## 2026-11-30 — increment 3: Kafka and MirrorMaker 2 workloads + adoption-gate rounds

**Status:** Landed (gate rounds ran into 2026-12-01)  **Commits:** `580581e`, `1888eb9`, `a9904fd`, `6089045`, `5a8e776`, `8978d6a`, `2efd822`, `6b891f9`, `435f811`

### What
The workload layer `examples/strimzi/workload`: source Kafka on
cluster 1 with a `nodeport`-type PLAINTEXT listener advertising the
cluster-1 node's address (pinned NodePorts 32100/32101), an
internal-only target Kafka, and MirrorMaker 2 on clusters 2..N.
KafkaNodePool shape: KRaft combined mode, single broker, kind-scale
requests and 512m heap. No Route, ingress, or loadbalancer listeners
anywhere; no entity operator.

### Why
The multi-cluster demo topology itself — replication over the shared
kind network's NodePorts, the same cross-cluster proof the StackRox
example makes, for a different audience.

### How
- The Kafka wait reads a fourth thing: the running broker pods
  themselves, required to run the rendered heap and requests. This
  closes the status-write window the pinned operator's reconcile
  chain opens (`a9904fd` pinned the ordering in the operator's
  bytecode; `6089045` made the rendered pool the comparison's source
  of truth).
- The adoption gate (`5a8e776`→`435f811`): one refused-spec-field
  table read from the committed CRDs refuses retained image
  overrides, operand stanzas, and pod templates on live objects
  before any apply, plus foreign pools labeled `strimzi.io/cluster`.
- The refusal's remedy never deletes the object: the pool holds the
  KRaft controller role, and a bare deletion strands the quorum
  (observed live in QA; `6b891f9`, `435f811`).

### Decisions & trade-offs
- No entity operator: the topic's lifecycle is the proof's own, and
  Strimzi's floating `operator:latest` fallback for a dropped env is
  a recorded future risk, not the current state.
- Topic auto-creation rendered off after a live roll showed
  auto-created internal topics permanently crash-looping the MM2
  worker. Increment 4 creates its topic explicitly.
- MM2 offset-syncs topic pinned to `location: target` so each
  target's connector keeps its own.

### Testing / verification
Hermetic rendering tests pin the object contract and the render
invariant. Live proofs on the converged arm64 prefix (2026-11-30):
source Ready ~33 s, target ~34 s, MM2 ~62 s, converging re-run 8.6 s.
Every gate round staged its finding live (heap divergence, integer
CPU limit, foreign pools, retained stanzas) and proved the refusal
applies nothing.

## 2026-11-30 — increment 2: OLM install and operator readiness

**Status:** Landed  **Commits:** `7b56561`, `e140bba`, `341ee8a`, `4c53935`, `9309623`

### What
The recipe's OLM install: cluster driving through the public kindocp
façade, a catalog server pod in the `olm` namespace, and
CatalogSource + OwnNamespace OperatorGroup + Subscription in the
`strimzi` namespace, with bounded CSV resolve/succeed and Deployment
rollout waits. Failures exit non-zero naming cluster, phase, and
cause, and leave the clusters in place.

### Why
OLM removes the community catalog, so the example supplies its own —
the pinned catalog from increment 1, served by the pinned opm image.

### How
- Subscription resolution tied to the committed catalog's own CSV
  name, no fallback; Deployment names derived from the validated
  CSV's install strategy, never hardcoded (`e140bba`). One assembly
  (`catalog.Assemble`) serves the stream, the CSV identity, and the
  rollout names, so they cannot drift apart.
- Security round `4c53935`: verifiable catalog binding — the
  ConfigMap is immutable and the pod's immutable spec carries the
  assembled stream's SHA-256; a pre-apply gate binds the two and
  refuses anything it cannot, with delete-and-re-create as the one
  remedy. `9309623` closed the both-absent gap: a surviving
  Subscription or CSV on a half-cleaned cluster is refused, not
  adopted.
- Cluster driving uses `config.Resolve` with an empty Env (no
  ambient config) and `config.DefaultCount` for `--count`, so an
  explicit `--count 0` is a real zero the ≥2 guard refuses. Installs
  are sequential per cluster (the stackrox Sensor-loop shape).

### Testing / verification
Hermetic rendering tests. Live proofs 2026-11-30 on a verified
full-profile two-cluster arm64 prefix: catalog pod Ready ~15 s per
cluster, CSV Succeeded, Deployment 1/1, operator running the pinned
digest; a second run converged in 9.8 s. The security round's live
proof staged a sabotaged ConfigMap and a pod without its ConfigMap,
both refused with nothing applied.

## 2026-11-30 — increment 1: pins package, committed catalog, regeneration tool (round 23 started, run_00mx384g64)

**Status:** Landed  **Commits:** `4d21b6c`, `afb7856`, `b0126f6`, `bdbf48d`, `ce3665e`

### What
`examples/strimzi/strimizipins` holds the pin table (OperatorHub
community-operators bundle v1.3.2 `@sha256:85796fd7…`, Kafka 4.3.2
plus its image digest, opm v1.73.0 digest-pinned, pinned crane
v0.21.5). The committed catalog manifests are the bundle's 14
manifests, regenerated by `tools/pin-strimzi-catalog`
(`make pin-strimzi-catalog`). The example's assembly embeds the
manifests and renders the file-based-catalog stream.

### Why
First increment of the roadmap item "Operator starter: Strimzi
(Kafka)": a second tested example for a workload unrelated to
StackRox/CO, proving the substrate serves the general OCP-reliant
audience. Pinned inputs are the precondition for everything after.

### How
- The assembly validates the same digest rule at run time, before
  anything is applied, and refuses a catalog stream its ConfigMap
  cannot carry: 605,061 bytes against the 1 MiB cap, with a 64
  KiB-headroom tripwire test so a bundle bump fails the bump, not a
  run (`afb7856`).
- Review rounds: one shared CSV validator serves the assembly and
  the tool so they cannot drift (`b0126f6`); structural
  manifest-list verification and the image-env literal rule
  (`bdbf48d`); the STRIMZI_*_IMAGES map envs parsed with Strimzi's
  own delimiters (`ce3665e`).
- Pinned-crane machinery extracted to `internal/crane`, shared with
  `pin-compliance-catalog` (strimzi tool 719→146 lines).

### Decisions & trade-offs
- The single-platform (linux/amd64) bundle image is a content source
  only, never executed. Every image that runs on a cluster — all ten
  CSV images plus the catalog server — is verified a manifest list
  on linux/amd64 and linux/arm64, so the Apple-Silicon live gate is
  itself an arm64 proof.
- The pin is the catalog's 1.3.2, which is ahead of Strimzi's own
  GitHub release listing (newest 1.3.1) — what the example commits
  is what OperatorHub ships.

### Testing / verification
Hermetic unit tests cover the pin table, assembly, digest refusal,
and size budget. Live: `make pin-strimzi-catalog` re-run
byte-identical; `make pin-compliance-catalog` 32 files byte-identical
after the refactor; `make check-pins` exit 0.
