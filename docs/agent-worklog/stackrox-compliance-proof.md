# StackRox compliance-profile proof

Retroactive backfill (2026-12-15): reconstructed from git history, design records, and the ledger; not written at implementation time.

## 2026-12-17 — the profiles wait reads an empty body as not-yet-reported (run_00mxr0kkhh)

**Status:** Landed  **Commits:** `0086b1f`, review revisions `69707d3`, `941e1c8`

### What
The profiles poll's empty answer reads as what it is. `centralapi.Do` returns an error wrapping one sentinel, `ErrEmptyAnswer`, for a 200 answer with no body to parse (whitespace-only joins it; the wrapper keeps the call's method and path), instead of json.Unmarshal's bare "unexpected end of JSON input" — the byte-identical final observation behind the 12-10..12-14 red nightlies, which read as Central never answering. The profiles wait, `waitProfilesReported`, matches the sentinel with `errors.Is` and returns the not-yet observation ("the compliance integration has not reported the cluster's profiles yet"), polling on it inside the same single `kube.WaitForCondition` call, same 10m bound, same cadence, extracted so the hermetic regression drives the production wait. Every other Central call — `clusters()`, `clusterID()`, `createScanConfig`, the example's — still errors on an empty answer, never a silent zero value. A body that never populates still fails at the same bound, now naming the real condition: the notMet text plus the not-yet observation.

### Why
Owner decision 2026-12-17: an empty profiles body is a not-yet state — the integration has not reported — not a protocol failure. This round closes the misread the reds' error text left behind. It does not fix a live red: the read-cap fix (`d03f9ba`, 12-15) un-reded the proof, and nightly 49831339557 (12-16) ran `integration proofs` green.

### How
One wrapped sentinel in `Do`, matched with `errors.Is` in the wait, the wait extracted for the regression. The first cut carried a typed `*EmptyAnswerError` plus a predicate, translated in `clusterProfiles` into a second error whose identity nobody checked; the review's simplicity gate collapsed both into the one sentinel (`69707d3`). A second simplicity pass collapsed the regression's TLS fixture the same way: the minted CA, its separately signed serving leaf, and three fixture helpers became one self-signed certificate carrying Central's chart DNS name, serving the test peer and anchoring `centralapi.New` (`941e1c8`). Non-goals held: no new waits or loosened bounds anywhere (the 10m wait, the cadence, the proofs' 150m/155m deadline hierarchy, ci.yaml, the Makefile, and the ci contract test are untouched); no re-pin and no Sensor/Central build change; the proof's shape unchanged; the single `/v1/clusters` read stays single-shot; no tag edits — the commits land after v0.4.4 and ride the next release.

### Testing / verification
The hermetic regression (`internal/verify/stackrox/profiles_test.go`, Dockerless, untagged) drives the production wait through a TLS test server whose one self-signed certificate — carrying Central's chart DNS name — serves the peer and anchors `centralapi.New`: two empty answers then the populated list carrying `ocp4-cis-node` completes the wait with at least one empty answer asserted; a body that stays empty fails a short-bound run carrying the notMet text, "within <bound>", and the not-yet observation; `{"profiles":[]}` keeps the distinct "central knows 0 profiles" reading. Mutation-checked: dropping the wait's sentinel match fails the timeout-shape test naming the missing reading (re-checked after the fixture collapse, the mutant built outside the module through `go test -overlay` — an in-module mutant trips the proof-boundary test). `internal/centralapi`'s unit test pins `Do`'s sentinel (zero-byte, whitespace-only) and that a non-empty unparseable answer stays a parse error. Gates re-run on the revised tree: `make test` (the full hermetic suite) ok; `make lint` 0 issues; `go vet` and `gofmt` clean tagged and untagged; `-race` on both changed packages ok; the untagged ci contract test green unmodified.

### Follow-ups
- Closes the 12-14 entry's open line below.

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
- **Closed 2026-12-17** (was open, awaiting the owner): `TestStackRoxSensorRoleDiscovery`'s public-runner reds (all three completed nightlies since landing 12-09: 48629949824@`2048a0a`, 48872517268@`e5f43bd`, 49388413302@`c358dde`, byte-identical final observation on `/v2/compliance/profiles`) are root-caused as the 1 MiB read cap cutting the ~1.5 MiB profile list mid-JSON (`d03f9ba`, 12-15): the first post-fix nightly, 49831339557 (12-16), ran `integration proofs` green, so "NEVER passed in CI" stopped holding the day the cap fix landed. The CI-investigation round's resource-exhaustion hypothesis (run_00mxofld85, branch `ci-investigation`, worktree `~/sw/kind-ocp-invest`: a 4 vCPU/16 GB public runner against the suite's peak load) was never confirmed and is superseded by the cap root cause plus the green post-fix nightly. The owner's pending decision — what Central's genuinely empty 200 answer means — landed 2026-12-17: a not-yet state the same bounded wait polls on (see the 2026-12-17 entry).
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
