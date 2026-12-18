# Pin drifts — the CO dev-feed repin and the StackRox chart pins

Retroactive backfill (2026-12-15): reconstructed from git history, design records, and the ledger; not written at implementation time.

No single design record covers this topic. The roadmap item's execution record
(docs/PLAN.md §7, "Pin drifts: the CO dev-feed repin and the StackRox chart
pins", from the 2026-12-10 record) holds the full observation log. This file
records the change event. The per-layer emergency repins of machine-config and
service-ca belong to those layers' own topics and are not covered here.

## 2026-12-18 — round close: the Strimzi re-check holds the block; gate P2/P3 doc fixes (PR #36, run_00mxsqe8lf_5ed3194fc1af)

**Status:** Landed on the round branch  **Commits:** this change's commit

### What
Increment 3's documented procedure re-run at the round's close: the
operatorhubio bundle tag listing still has no plain v1.4.0 — v1.4.0-0
and its timestamped re-publish only, both sha256:f68d79e2…, across all
154 active tags. The increment stays externally blocked; no pin moved,
no policy change. Folded in the gates' non-blocking findings: the
manifests README's content row re-pointed at the live digest (its bump
procedure now names the table), this file's and PLAN's round records
re-attributed the 0.4.8 → 0.4.9 tag move to the fact image (collector
5.0.1 → 5.0.2) and reworded the pre-GA policy note to the recorded
recommendation with its open owner question, and the example README's
pins prose now calls the chart SHA-256 the drift reference the code
implements (mismatch warns, run proceeds).

### Why
The router's pass brief: run the unblock re-check, fold the gate P2s.

### How
Docs-only. The fact/collector attribution verified against the
500.0.1 and 500.0.2 secured-chart tarballs (50-images.yaml,
templates/collector.yaml); the drift-reference wording against
examples/stackrox/charts.go.

### Testing / verification
- `make check-pins` exit 0 — 19 current, 1 drifted (the blocked Strimzi
  advisory), 9 excluded; no new drift (docs-only change).

### Follow-ups
- Strimzi unblock path unchanged; PLAN increment 3 holds it.

## 2026-12-18 — the round: StackRox charts 500.0.2 + CO content-dev re-pin (run_00mxsqe8lf_5ed3194fc1af, draft PR #36, branch fix/advisory-pin-bumps)

**Status:** increments 1-2 implemented and verified; draft PR #36 open for this round's gates; Strimzi externally blocked (see below)
**Commits:** `e3cbc43` (chart bump), `591354c` (CO re-pin); draft PR: https://github.com/stackrox/kind-ocp/pull/36

### What
Two of the three drifted entries the 2026-12-18 v0.5.0 release-cut
check-pins report named, one round, each per its own documented bump
procedure:
- **StackRox charts**: both charts 500.0.1 → 500.0.2 on one appVersion
  5.0.2 (central `d0a5db4a…`, secured `4169fc88…`, recorded from the
  index after the tarballs hashed to it). Version-named consumers moved
  with the pins: the example README's pins table (its recorded digests
  were stale from the 500.0.1 re-publish), §3.9, the proof pin-file
  comment.
- **CO content-dev re-pin**: exactly the one drifted `:master` feed
  (`95705837…` → `7755596a…`; operator, openscap, must-gather
  re-verified unchanged at edit time). `make pin-compliance-catalog`
  regenerated the CSV with the pin edit: five digest occurrences moved,
  no install-shape change, CSV still `compliance-operator.v1.11.0-dev`.

### Why
The daily pins-stale report named the drifts; the report's documented
bump text is the authority for each move.

### How
- Chart diff reviewed like vendored content over every values key the
  example and the proof generate: version labels, default image tags
  (fact 0.4.8 → 0.4.9 behind `collector.famEnabled`, collector
  5.0.1 → 5.0.2 — the example renders neither), and one
  template change **reported, not silently bumped**: the scanner-v4 DB
  env rename `POSTGRES_PASSWORD_FILE` → `POSTGRES_PASS_FILE`
  (ROX-39749), unreachable for the example (`scannerV4.disable: true`
  in both charts).
- Discovery escalation check re-run at bump time: 5.0.2 does not carry
  ROX-7596 — `sensor/common/events/node_role_change.go` exists on
  stackrox master, 404 at the 5.0.2 tag — so the master-build family
  override stays; removing it is the owner call.

### Decisions & trade-offs
- **Strimzi (increment 3) deferred as externally blocked.** GitHub
  stable is 1.4.0 (GA 2026-12-14), but the OperatorHub strimzi-1.x
  channel head is bundle tag v1.4.0-0 (CSV 1.4.0-0; no plain v1.4.0
  bundle; the first "-0" tag in the repo's 154-tag history). Pinning it
  is a dead end from both sides: check-pins's `parseReleaseVersion`
  refuses a non-plain-X.Y.Z OperatorVersion (cincinnati.go), semver
  1.4.0-0 < 1.4.0 keeps the drift, and pin-strimzi-catalog refuses a
  bundle whose CSV version disagrees with OperatorVersion. Accepting
  pre-GA channel heads was recommended as a policy change but not
  made — outside the documented procedure; the owner question stays
  open. Unblock: watch the bundle tag listing for
  plain v1.4.0, then the bundle entry's procedure (Kafka 4.4.0 rides
  the 1.4.0-0 CSV's image map).
- No check-pins policy change, no master-build override change, no
  other pin moves, no `.github/` edit — the round's recorded non-goals.

### Testing / verification
- Static (2026-12-18): `make test` green, `go vet` clean, lint 0
  issues, `make check-pins` exit 0 — 19 current, 1 drifted (the blocked
  Strimzi advisory), 9 excluded; both bumped entries current, no new
  drift.
- Live: one `go run -buildvcs=true ./examples/stackrox` exit 0 — charts
  fetched at 500.0.2 with digests matching (no drift warning), Sensor
  cluster HEALTHY in Central. `make integration-proofs` green under
  `umask 022` (the suite's t.TempDir state trees refuse this VM's
  ambient 002 umask — the same fact the unchecked test-portability
  roadmap item records): TestComplianceOperatorFitness PASS 558.85 s
  (ProfileBundles ocp4/rhcos4 VALID, one ocp4-cis scan to real results
  pass=17 fail=3); TestStackRoxSensorRoleDiscovery PASS 820.20 s
  (Sensor pod on the pinned master-build image with the discovery gate
  on, node-role discovery tracked the custom-pool lifecycle add/role-key
  change/remove, Central HEALTHY, then the CO integration active with
  its own ocp4-cis results).

### Follow-ups
- Strimzi 1.4.0: re-checked at the round's close (2026-12-18) — all 154
  active tags, still only v1.4.0-0 and its timestamped re-publish; PLAN
  increment 3 holds the full unblock procedure.
- The master-build family override removal stays the owner call until a
  released chart's appVersion carries ROX-7596.

## 2026-12-10 — The pin-drift round landed (run_00mxh79bb6, worktree kind-ocp-pindrifs; reviewed, security-gated, merged 5bacc63)

**Status:** Landed  **Commits:** `dd10a5b` (roadmap item), `3dc0c91` (the repins), `5bacc63` (merge)

### What
Two of the three drifted entries the daily pins-stale report named, one round,
each following its own recorded maintenance procedure:
- **CO dev-feed repin**: exactly two of the four `:master` feeds moved
  (operator `4a0c057e…`, content `95705837…`; openscap and must-gather
  unchanged). ImagePins carried the new digests, the catalog CSV regenerated —
  eight digests moved, no install-shape change, CSV still
  `compliance-operator.v1.11.0-dev`.
- **StackRox charts**: both charts 500.0.0 → 500.0.1 on one appVersion 5.0.1
  (central `f8f833ae…`, secured `b6fe4a97…`), tarballs fetched and
  hash-verified against the index digests before the pins were written.

### Why
The daily pins-stale report named the drifts. The diffs are reviewed like
vendored content — a chart whose new version changed the example's contract
would get its own analysis, never a silent bump.

### How
- CO: first executable-side scan of the operator binary. Four govulncheck
  findings triaged against the vcs-ref commit's 120 own non-vendor,
  non-test Go files: GO-2026-6859 (no body-limited handler exists),
  GO-2026-6974/6975 (vendored paths only, no own-code otel wiring),
  GO-2022-0451 (indirect ignition module, no VMware bootstrap datasource on
  this substrate).
- Charts: the escalation check held — 5.0.1 does not carry the master-only
  role-discovery feature (663 commits of master absent from the tag), so the
  example's master-build override stayed and only the released-chart pin
  moved. The 500.0.0-vs-500.0.1 diff was reviewed over every values key the
  example generates: defaults and version labels only, every template
  byte-identical, and the example renders only the main image.
- Version-naming consumers moved with the pins: the example README's pins
  table, §3.9, and the proof's pin-file comment.

### Decisions & trade-offs
- Carried fix outside the two pins: `TestPinsStaleWorkflowContract` realigned
  to the daily cron the `54066dc` CI session had moved. The test is the local
  mirror of the protected workflow file, so the mirror was realigned: the
  weekday literal is now refused as the weekly relic. No `.github/` edit, no
  inventory change.

### Testing / verification
- Static gates (2026-12-10): full hermetic suite fresh (`-count=1`, 43
  packages, zero failures), vet clean plain and integration-tagged, lint 0
  issues, `make check-pins` exit 0 with both entries current.
- Live proofs on the shared daemon: TestComplianceOperatorFitness PASS
  261.66 s (operator at v1.11.0-dev on the repinned feeds, ProfileBundles
  VALID, one ocp4-cis scan to real results). One `go run ./examples/stackrox`
  exit 0 — charts fetched and hash-verified at 500.0.1, `cluster healthy in
  Central … status=HEALTHY`. TestStackRoxSensorRoleDiscovery PASS 460.99 s.
  These ran after the round's machine-config extension landed (see below).

### Follow-ups
- The merge `5bacc63` also absorbed the machine-config re-pin #3 — the round's
  recorded non-goal, superseded mid-round when the third same-tag GC in a week
  made the round's own live gates unreachable. That re-pin is the
  machine-config topic's record, not this one's.
- The round's pins rode the v0.4.2 release (published 14:44:24Z the same day).
- Residual recorded at the time: the released v0.4.1 and the actions' default
  still named a dead machine-config digest. v0.4.2 closed it — until the
  20:06Z 5.2 re-publish killed that pin too (see consumer-github-actions.md,
  2026-12-15).
