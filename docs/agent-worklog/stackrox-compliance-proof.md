# StackRox compliance-profile proof

Retroactive backfill (2026-12-15): reconstructed from git history, design records, and the ledger; not written at implementation time.

## 2026-12-14 — profile-loss diagnosis refuted: no upstream bug, root cause host-disk-full (58533f2)

**Status:** Landed  **Commits:** `58533f2`

### What
PLAN §7 record corrected: the 2026-12-12 diagnosis is REFUTED. The claimed mechanism is impossible — client-go v0.37.3's dynamic factory starts late-added informers (`dynamicinformer/informer.go` `Start()` tracks `startedInformers`, verified in the real module source). Two independent clean reproductions (kind-ocp in the ORIGINAL install order; a real cluster with the Sensor pod restarted before CO reinstall) deliver Profile CRs to Central the same second. The one reproduced symptom traced to the host disk at 100% wedging Central's postgres; a rerun with 16G free was fully green. The install-order reversal round started on the diagnosis was cancelled and its changes discarded; the §7-3b ordering stands; the box is checked with the refutation and the original evidence preserved. Full report: `~/ai/current-work/profile-informer-event-loss-report.md`.

### Why
Owner-mandated investigations refuted the 12-12 record before the reversal round's changes landed.

### Decisions & trade-offs
- No StackRox change or re-pin warranted; the wrong verdict kept as the record of an honestly-reached diagnosis, not rewritten.
- The host-disk warning rides the preflight-narrowing round (`c358dde`, same day), not this record.

### Testing / verification
Clean repros delivered profiles same-second in both shapes; the disk-full repro reproduced the 15+ minute zero-profile symptom; a 16G-free rerun was fully green.

### Follow-ups
- **Open, awaiting the owner:** `TestStackRoxSensorRoleDiscovery` still fails on public runners — it has NEVER passed in CI (failed all three completed nightlies since landing 12-09: 48629949824@`2048a0a`, 48872517268@`e5f43bd`, 49388413302@`c358dde`, byte-identical final observation: HTTP 200 with a zero-byte body on `/v2/compliance/profiles`). The CI-investigation round (run_00mxofld85, branch `ci-investigation`, worktree `~/sw/kind-ocp-invest`) holds the single falsifiable hypothesis — runner resource exhaustion: a public ubuntu-latest runner has 4 vCPU/16 GB RAM against the suite's peak load (2 kind clusters + Central + central-db + 2 Prometheus stacks + CO + Sensor), while the local 8-core/31 GB VM passes identical pinned bytes. The decision on the fix is the owner's, pending.
- Secondary, same round, also owner-decided: `action-self-test` fails because released v0.4.1's MCO pin is dead (GC'd); the fix is a v0.4.2 release cut — not cut in that round.
- Central-side silent profile loss under DB distress remains a candidate upstream observability ticket — the owner's call, not kind-ocp scope.

## 2026-12-12 — STOP the compliance-profile diagnosis: the report dies inside the pinned upstream Sensor (run_00mxjkxfcj, 0c88cd7)

**Status:** Landed (docs-only; the round's STOP branch — the box stayed unchecked)  **Commits:** `0c88cd7`

### What
PLAN §7 record (docs only, 187 lines): the full triage of `TestStackRoxSensorRoleDiscovery`'s dead profile leg. Delta table: every deployed input byte-identical to the 12-10 PASS except the service-ca image (the sole delta at the first failing CI run) and, from 12-11 on, the machine-config image. Five-link triage on four instrumented local reproductions: CO green (48 Profile CRs, ocp4-cis-node included), Central green and ingestion-capable, Sensor pinned with its CRD-watcher soft restart firing as designed, the channel alive — and the profile report dying silently between the apiserver and Central: three external watches received all 48 creations while the sensor's own second-wave profile informer dispatched zero. Verdict: the report dies inside the pinned upstream Sensor build (`899a9327`); no upstream fix exists to re-pin onto. STOP branch: no code change, evidence under `/tmp/opencode/sxdiag/evidence*/` handed to the owner.

### Why
The 12-11 empty-body round (run_00mxjc5nro) had disproved option (a) — Central serves a valid empty body for 16+ min, the report never arrives — so the owner ordered the diagnosis round over a hypothesis list instead.

### How
Non-goals held: no client-side retry or remap (disproven and dropped), no wait-bound change, no re-pin of inputs the delta table clears, no proof-shape change (a CO-before-Sensor reorder would reverse §7-3b's recorded decision — an owner decision, not a round default).

### Testing / verification
Four instrumented local reproductions all FAIL at the same 10-minute wait (1218.41/1239.15/1647.18/1206.02 s) with green pre-phases; registry probes proved the FamilyTag, both charts, all four CO feeds, and the node image serve their pinned bytes.

### Follow-ups
- The owner decided 2026-12-14 to reverse the install order (run_00mxn0rb7v started); cancelled the same day when the diagnosis was refuted — see the 2026-12-14 entry above.
