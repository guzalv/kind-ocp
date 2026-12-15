# Core feature rounds — list JSON, parallel create, scc-admission scope, openshift/api pin

Retroactive backfill (2026-12-15): reconstructed from git history, design records, and the ledger; not written at implementation time.

## 2026-12-10 — scc-admission watched-namespaces + CO-proof serving-cert fixes (coscc round, merged `4ee807c`)

**Status:** Landed (reviewed, security-gated)  **Commits:** `cc0e382`, `4f4df8a`, `3703577`; roadmap item `1496954`; round run_00mxg00cvt (fresh restart after a machine suspension; the initial run's post-suspension resume failed and was not reused)

### What
Two fixes in one round because both touch the compliance stack's
service-ca interplay. (1) One effective watched list: the user's
`watchedNamespaces` (default `[scc-probe]`) plus
`openshift-service-ca` appended iff the applied composition includes
the service-ca layer, carried through `layers.Env`. (2) The CO
proof's `createServingCert` became conditional: the platform service
ca mints the real serving cert when its signing bundle is present;
the local mint survives only without service-ca.

### Why
(1) The `watchedNamespaces` override replaced the whole list, so a
consumer adding its own namespace dropped `openshift-service-ca` and
the operand — which relies on the UID injection — never rolled out
(observed on the StackRox-side consumer). (2) The unconditional
local mint masked the annotation path the proof exists to exercise.

### How
- The composition fact rides `LayerNames` from the create plan and
  the state record; the append runs after validation, dedups in
  order, and feeds the namespaces, selector render, registration
  drift check, and both probe loops.
- The proof decides its path by reading the live `signing-cabundle`:
  present → no local mint, a bounded 15-min wait, then chain
  validation against the bundle (`tls.X509KeyPair`, `x509.Verify`,
  server-auth EKU, distinct root). Absent → corroborated against
  BOTH service-ca Deployments before the local mint (operator-only
  is a partial install, not a removed service-ca — review round 2).
- The wait sits between the CSV resolution and the CSV's Succeeded,
  so a signer that never answers fails in the secret wait's own
  message. One shared validator: `serviceca.VerifyKeypairChain`
  (review round 2 made `ParseCerts` private again).

### Testing / verification
`go test -race ./...` green, vet plain and integration-tagged,
lint 0 issues. Integration 2026-12-09 (Docker 28.1.1, darwin/arm64):
TestCreateWithSCCAdmissionLayer PASS (53.98 s, plus a new assertion
that a service-ca-free composition gains no extra namespace),
TestComplianceOperatorFitness PASS (253.52 s — the consumer-bug
regression: override naming only `openshift-compliance`, the operand
rolling out anyway, the secret chained to the live service CA, scan
54 PASS/13 FAIL), TestServiceCALayer PASS, TestStackRoxSensorRoleDiscovery
PASS, TestCreateDefaultCountFullProfileAndVerify PASS. After the
review fixes the two affected tests re-ran green; round 2 adopted
the QA probes as regressions (TestCreateWithDuplicatedWatchedNamespaces
et al.).

### Follow-ups
Compat note: a pre-existing service-ca-free cluster created under an
older binary carries the old scope; verify under this binary FAILs
the scc-admission drift check naming the scope — re-run create
converges it.

## 2026-12-09 — openshift/api pin bumped to the stable-5.0 payload (apipin round, merged `6cbeb4e`)

**Status:** Landed (reviewed, security-gated)  **Commits:** `bd2519e`, `d2f1e5b`, `b7b5beb`, `dbdbdd4`; roadmap item `1496954`; round run_00mxgp4vc3 (third run after two restarts)

### What
go.mod `github.com/openshift/api` moved to
`v0.0.0-20261109214721-7a9ff1ebb38f` (commit 7a9ff1eb, the component
commit the stable-5.0 channel's newest payload 5.0.4,
`ocp-release@sha256:561d781f…`, serves — resolved live 2026-12-09;
up from the 4.22.24-era f94a02c852f1). `make generate` re-derived
pin_gen.go (33 digests, largest manifest 207,340 bytes);
`CRDSources` moved 9 renamed manifest paths in the same edit;
`trackedStableChannel` moved to stable-5.0.

### Why
The CRD pin tracked the stable-4.22 era while both real-operator
layers (service-ca, machine-config) pinned release-5.2 — a fidelity
gap, fidelity-only in effect.

### How
Diff reviewed like vendored content: 17 of the 33 consumed manifests
changed bytes, the other 16 byte-identical; description-only,
additive-schema, and constraint changes that bind nothing the repo
applies. Review (`d2f1e5b`) and security (`b7b5beb`) rounds
corrected the §7 record's field/consumer identifications and
qualified its headline claim: containerruntimeconfigs'
`additional*Stores` and machineconfigurations'
`irreconcilableValidationOverrides` ARE effective against the
shipped MCO — newly accepted effective cluster-scoped configuration
(the consuming gates were enabled before the bump). `dbdbdd4`
completed the three-field behavior analysis.

### Decisions & trade-offs
The item spec's "20 consumed manifests" was stale — 33 since the MCO
round; the delivered note says so.

### Testing / verification
43 packages `-count=1` green, vet both tag sets, lint 0, gofmt,
`git diff --check`, `make check-pins` exit 0 (current naming
stable-5.0). Integration: dev's 19/20 had one failure explained by
the coscc round running the same StackRox test concurrently on the
shared daemon; it passed alone in 473 s, and the acceptance
verifier's clean run was 20/20 (exit 0, 2937 s, daemon idle).

## 2026-12-09 — fully parallel create: all clusters in one wave (parallel round, merged `bfb9b42`)

**Status:** Landed (reviewed, security-gated)  **Commits:** `13fe55e`, `996c1dc`, `fe37e9f`; roadmap item `4210b91`; box ticked at merge `c378b65`; round run_00mxf8brb8

### What
`create --count N` runs all N clusters in one concurrent wave (the
`plans[0]` special case is gone). The once-per-run prelude —
cancellation check, profile resolution, state-root ensure,
expected-count persist, host-limit raise — stays before the
fan-out. The early-stop-on-cluster-1-failure contract is
deliberately retired: every cluster starts, failures aggregate in
plan order, global preflight still stops the run before any cluster
exists, and the keep-for-debugging and cleanup-hint contracts are
unchanged. The openshift-api-crds cold fetch runs under a
single-flight per cache directory.

### Why
The old sequencing cost every run about twice one cluster's time.
Both reasons it existed were refuted by measurement: kind's
`ensureNetwork` is concurrency-safe by design, and the Docker daemon
deduplicates concurrent same-digest pulls (3 concurrent pulls of the
pinned node image: 16 s wall vs 11.4 s for one, measured 2026-12-07).

### How
Review fix `996c1dc`: the flight shares the attempt's outcome — a
failed one included — with overlapping callers, waiters are
context-aware, the flight entry is deleted when the attempt ends,
and a later call retries fresh. Tests: the early-stop test replaced
by cluster-1-failure + second-failure + successful-sibling;
`recordingLayer`'s unsynchronized appends mutex-guarded; layer order
asserted within each cluster only; `go test -race ./...` green
across all 40 packages.

### Decisions & trade-offs
- Accepted pre-existing race, not fixed: kind releases its chosen
  API port before `docker run` binds it. Do not switch to
  daemon-assigned ports (kind documents those can change on
  restart).
- No concurrency limiter, no pre-pull or network pre-creation steps
  (non-goals in the item).

### Testing / verification
Cold-daemon gate (kind network and node image removed, verified
absent): TestCreateCountThreeConcurrent PASS, three `Creating
cluster` lines within 116 ms. Timings, three full-profile clusters,
create phase, 2026-12-08: cold 6m15s → 3m9s, warm 5m56s → 3m15s;
the §5 timings stay labeled historical for their era. Docs updated
in the same change: Create doc comment, Provisioner interface
comment, reference.md's create semantics.

### Follow-ups
The later MCO merge (c752e09) found wave-exposed test fixtures on
main — positional createOpts lookups, plan-ordered pull records, an
unsynchronized pulled flag — fixed in `4beb250`. This is why the
main-side gate runs the full suite before a push.

## 2026-12-07 — `list -o json` (jsonlist round, merged `7b2532b`)

**Status:** Landed (reviewed, security-gated)  **Commits:** `2a5181a`, `5ef0934`, `9f02490`, `a14cc87`; roadmap item `a9e37d8`; round run_00mxdfzv8x (worktree kind-ocp-jsonlist, branch list-json-round)

### What
An `-o json` flag on `list`: one object per cluster carrying the
table's fields — name, context, state, record status, profile,
layers — plus `kubeconfig`, the state copy's walk-verified path via
the new `kindocp.Client.CachedKubeconfig`. Identical to what the
`kubeconfig` command prints when the copy exists, null when it does
not. The default table is byte-identical.

### Why
The first consumer (stackrox/stackrox#23841,
`.github/actions/create-kind-ocp-clusters`) assembled the inventory
itself: looping the deterministic `<prefix>-<i>` names with one
`kubeconfig` call per cluster and guessing the context as
`kind-<name>` — a guess at kind's convention kind-ocp itself knows
authoritatively.

### How
- Field set is a consumer contract from the first release that
  carries it: pinned by a unit golden across the cluster classes and
  by integration assertions (JSON parses, agrees with the table's
  cluster set, exactly seven fields, carries the `kubeconfig`
  command's path).
- `list` never re-exports and never contacts the provisioner for the
  kubeconfig path. A copy that exists but does not verify fails the
  whole command closed; so does a copy whose verified path is not
  valid UTF-8 (`a14cc87` — the JSON encoder would replace such
  bytes and name a path the state checks never verified).
- The settled kubeconfig semantics are documented on the flag's help
  text, pinned by test. Non-goals: no `verify` output flag, no
  changes under `.github/`.

### Testing / verification
The branch's own gates ran the unit golden and integration
assertions. The merge (one README conflict — the docs round had
rewritten it) was resolved by taking the docs-round README and
porting the JSON-semantics paragraph into docs/reference.md;
build + unit + a smoke (`list -o json` → `[]` on empty state)
gated the merge.

### Follow-ups
The actions' own JSON assembly simplifies in an authorized session
once the flag ships — deliberately a separate change (non-goal
above).
