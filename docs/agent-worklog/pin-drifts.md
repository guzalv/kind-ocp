# Pin drifts — the CO dev-feed repin and the StackRox chart pins

Retroactive backfill (2026-12-15): reconstructed from git history, design records, and the ledger; not written at implementation time.

No single design record covers this topic. The roadmap item's execution record
(docs/PLAN.md §7, "Pin drifts: the CO dev-feed repin and the StackRox chart
pins", from the 2026-12-10 record) holds the full observation log. This file
records the change event. The per-layer emergency repins of machine-config and
service-ca belong to those layers' own topics and are not covered here.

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
