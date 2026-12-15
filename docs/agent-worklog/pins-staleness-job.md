# Pins-staleness CI job (tools/check-pins, .github/workflows/pins-stale.yaml)

Retroactive backfill (2026-12-15): reconstructed from git history, design records, and the ledger; not written at implementation time.

Standing rationale, the per-source policies, and the workflow contract live in
the design record: [docs/design/pins-staleness-job.md](../design/pins-staleness-job.md)
(§9). This file records the change events.

## 2026-12-15 — OKD/SCOS stream tracked; deployed-image binding entry added (5b6893a)

**Status:** Landed  **Commits:** `5b6893a` (pushed 2026-12-15 alongside the coupled re-pin `32c1cca`)

### What
The tracked-payload provenance walk moved to the OKD stream: the graph resolves
at `updates.okd.io/api/updates/graph`, the payload validates as
`quay.io/okd/scos-release@sha256:…`, and the OKD version grammar
`X.Y.Z-okd-scos.N` is parsed (tracked-minor filter, numeric suffix ordering,
non-grammar nodes skipped). `internal/payload`'s tracked identity moved to
5.0.0-okd-scos.10 / `scos-release@sha256:5832475a…` — `Version` stays 5.2.0
until the coupled re-pin. A new deployed-image binding entry compares the
payload's service-ca and machine-config component digests against the layers'
deployed OperatorImage pins. kube-rbac-proxy is read but deliberately unbound.

### Why
§17 branch (d) groundwork, landed while the deployed pins were still
origin-CI: the advisory drift state is true and named, so the machinery's live
proof stays separate from the re-pin's review.

### How
The binding entry is advisory drift with both digests named per layer while
the origin-CI pins stand (the re-pin-pending state), and current only when both
layers deploy the payload's components. It reads only the tracked version's
node, so a newer release cannot flip it. The moved TrackedPayload rides the
digest-existence gate. Parser and binding tests run against the recorded live
graph (`testdata/okd-stable-5.0-graph.json`), not a hand-invented one.

### Testing / verification
- Live `make check-pins` exit 0: 28 entries, provenance current, binding
  drifted advisively naming both layers, zero missing, zero unpullable. Unit
  suite 43/43, lint clean.

## 2026-12-14 — Tracked-payload provenance, digest-existence gate, newer-payload detector (fcac2fb)

**Status:** Landed  **Commits:** `fcac2fb`

### What
`internal/payload` records the tracked payload identity — the Cincinnati
channel (stable-5.0), the version (5.0.4), and the digest-pinned ocp-release
image whose imageReferences map three components to public commits — while
`payload.Version` stays 5.2.0. check-pins gained three things: a
payload-provenance entry (Cincinnati machinery reused, component commits
resolved from imageReferences), a newer-payload detector (advisory bump
signal), and the digest-existence gate (review P1-1): all 21 `internal/` image
digests must resolve by digest against their registry. Missing (404) and
not-anonymously-pullable (401/403) fail the run naming pin, layer, and mode.
Drift and outages stay advisory.

### Why
Branch-independent groundwork for the released-payload re-pin. Owner decision
2026-12-11: pin released versions only, no CI builds. The increment landed
first under every §17 branch because the deployed-image source decision was
still blocked.

### How
The workflow itself was untouched — all changes sit in the tool and
`internal/payload`, so the protected workflow file needed no authorized edit.

### Testing / verification
- Live `make check-pins` exit 0 in 15–32 s: 16 current, 2 drifted (pre-existing
  CO-proof feed drift), 0 missing, 0 unpullable. `make test` 43/43, lint 0.

### Follow-ups
- Increment 2 (the coupled both-layer re-pin) was STOP-gated on the owner's
  deployed-image source decision. The owner decided branch (d), the OKD/SCOS
  stable stream, on 2026-12-15 — the decision record rode `56aa656`, pushed
  with this commit.
- The pins-stale header-comment edit stayed blocked by the workflow-node guard.
  Exact replacement text staged in PLAN §17 "Pending authorized-session edit".

## 2026-12-10 — Weekly schedule moved to daily (54066dc)

**Status:** Landed  **Commits:** `54066dc`

### What
Cron `23 4 * * 3` → `23 4 * * *`. docs/maintenance.md updated; the workflow
comment records the reason.

### Why
Two same-tag digest GCs in four days. The weekly job learned of them only when
creates failed. Daily runs surface a dead pin while the old one still pulls —
the drift-to-death window was measured at roughly 60–90 minutes.

### How
Authorized `.github/` edit (workflow sessions cannot touch the file), local
yaml gate PASS.

### Follow-ups
- The workflow contract test still mirrored the weekly shape. The same day's
  pin-drift round realigned it (`3dc0c91`): day-of-week must be `*`, the
  literal weekday now refused as the weekly relic.

## 2026-11-30 — Increment 5, authorized move, job shipped (rounds 16–22 complete)

**Status:** Landed  **Commits:** `c59f4e3`, `d4d0b1b`, `a8a990c`, `28c5eda`

### What
Increment 5: the staged workflow (`tools/check-pins/workflow.yaml`), MOVE.md,
docs/maintenance.md job documentation, and the §9 design record. Authorized
activation per MOVE.md: pure `git mv` to `.github/workflows/pins-stale.yaml`,
staging references cleaned, MOVE.md removed (`28c5eda`).

### Why
`.github/` is protected for workflow sessions, so the workflow staged until
the gates passed — zero production risk while staged.

### How
Nothing in the file names its own location, so the move needed no content
edit. The contract test resolves the workflow at either known path and fails
when both or neither exist.

### Testing / verification
- Review rounds on the contract test: the timeout decodes as a raw scalar whose
  type is asserted (`a8a990c`), and minute-collision comparisons parse minute
  numbers with fixture-anchored mutations (`d4d0b1b`).
- Dispatched verification run on the remote (run 46406767707): green. Weekly
  Wednesdays 04:23 UTC, check-only, report in the job log.

## 2026-11-27 – 2026-11-28 — Tool built in four increments (rounds 16–21)

**Status:** Landed  **Commits:** `c98fc8e`, `55a869f`, `72a6d37`, `2d649fd`, `5407ae8`, `275b1fe`, `2c189d4`, `df5c98f`, `6e961b0`

### What
`tools/check-pins` (`make check-pins`) in four increments: skeleton with the
full inventory and single-source pin reading (`c98fc8e`), content-comparison
sources — Cincinnati CRDs and platform-objects (`55a869f`), release-metadata
sources — kind and OLM (`72a6d37`), and registry-index plus CO-proof sources
(`6e961b0`). Behavior-preserving moves made every main-package pin table
importable first (platformobjects, verify/compliance, chartpins).

### Why
Roadmap item: a scheduled advisory report over every pinned external input,
deliberately check-only. Humans merge bumps; no self-update, no auto-PR.

### How
Every source reports current, drifted, or unknown — an outage is unknown,
never drift. Same-tag digest changes stay a distinct drift kind from newer
releases. Exit 0 on any complete report, non-zero only on structural failure.

### Decisions & trade-offs
- The opm server image resolved to EXCLUDED, not checked: live probe 2026-11-28
  found no stable upstream tag, only `latest` and per-commit `sha-*` tags —
  movement on every push is noise, not signal (design record).
- Release listings use the GitHub releases API, not the Atom feed — the bounded
  client already implements the rate-limit conventions.

### Testing / verification
- Four review rounds hardened the bounded client and the source readers
  (`2d649fd`, `5407ae8`, `275b1fe`, `2c189d4`, `df5c98f`): listing-based
  newest-release walks, full OCI descriptor validation, asset-shape provenance
  before same-tag digest drift. Unit tests run against fakes, no network.

### Follow-ups
- Increment 5 (the staged workflow) is the 2026-11-30 entry above.
