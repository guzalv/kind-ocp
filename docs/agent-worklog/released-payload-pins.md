# Released-payload pins

Retroactive backfill (2026-12-15): reconstructed from git history, design records, and the ledger; not written at implementation time.

## 2026-12-15 — OKD/SCOS re-pin round: check-pins tracks the OKD stream; both operators re-pinned onto scos-content (run_00mxobdf1f)

**Status:** Landed (round completed, all gates green; main pushed through `1dc00e1`)  **Commits:** `5b6893a`, `32c1cca`, `bab8b6c`, `1dc00e1`

### What
- `5b6893a` (increment 1): check-pins tracked-payload walk moved to `updates.okd.io/api/updates/graph`; OKD version grammar `X.Y.Z-okd-scos.N` (tracked-minor filter, numeric suffix ordering, conflicting-payload refusal); `internal/payload` tracked identity → 5.0.0-okd-scos.10 / `scos-release@sha256:5832475a…` (Version stays 5.2.0 until the re-pin); new deployed-image binding entry (the sol review's condition 1).
- `32c1cca` (increment 2): the coupled service-ca + machine-config re-pin — payload.Version → "5.0.0-okd-scos.10"; both layers' OperatorCommit/OperatorImage onto the payload's scos-content components (service-ca `ed872ba1`/`e830d67b…`, MCO `aa5d2b3b`/`8726f93d…`); FeatureGate table re-derived (11 gates); kube-rbac-proxy kept at brancz v0.23.1 with the reason recorded in pins.go provenance; origin-CI branch/same-tag checks retired.
- `bab8b6c` (increment 3): maintenance.md bump procedures rewritten for the OKD stream, self-build fallback recorded as the emergency path, reference.md OKD source + digest chains (machine-config row added to the layer table). `1dc00e1` fixed two grpc-triage placement errors increment 3's verify gate caught in §17's increment-2 record.

### Why
The P2 phase of the review-response plan (review P0-2): origin CI tags are GC-prone (multiple same-tag digest GCs in a week). Owner decision 2026-12-11: pin released versions only, no CI builds. Verified facts and the STOP rule: [docs/design/released-payload-pins.md](../design/released-payload-pins.md) (§17).

### How
Both operators re-pinned as ONE increment (payload.Version is shared; a staggered move leaves one layer's live gate red). The sol review's three conditions were the gates: binary-mode govulncheck scans of the exact deployed binaries, a fresh kind cluster with anonymous pulls only, and check-pins coherence (provenance + binding current).

### Decisions & trade-offs
- Branch (d): SCOS serves CentOS Stream bytes, not RHEL payload bytes — accepted because today's origin-CI pins already run CentOS Stream 10 and the SCOS components build from the same source commits as OCP 5.0.4.
- kbrp kept brancz: the SCOS kbrp vendors the reachable x/net vulnerable set (116 MB vs 17.9 MB); moving needs a per-advisory triage plus a documented owner exception.
- Trust basis named in §17: OKD pipeline, no signature chain; amd64-only status quo.

### Testing / verification
Live `make check-pins` exit 0 (28 entries, 17 current, 2 drifted pre-existing advisory, 0 missing/unpullable, provenance + binding current); `TestMachineConfigLayer` on a fresh full-profile kind cluster with anonymous pulls PASS 258.75 s (sidecar Ready at the brancz pin, pools managed at `aa5d2b3b…`); unit/vet/lint/gofmt green under umask 022. Increment 3's verify gate failed on the two placement errors, fixed in `1dc00e1`; the security gate approved it after reproducing every placement fact from the scan outputs.

### Follow-ups
- Pending authorized-session edit: the pins-stale workflow header comment (exact text staged in PLAN §17) — workflow nodes cannot touch the workflows directory.
- Self-build stays the documented fallback (named owner decision required before use).
- P3 (per-layer image overrides) queued next as run_00mxoids0z.

## 2026-12-15 — §17 decision recorded: branch (d), the OKD/SCOS stable stream (56aa656)

**Status:** Landed  **Commits:** `56aa656` (pushed together with the still-local increment-1 commit `fcac2fb`)

### What
PLAN §17 decision record: pin the OKD/SCOS stable stream — updates.okd.io stable-5.0, 5.0.0-okd-scos.10, scos-content digests `e830d67b`/`8726f93d`/`31494a07` — resolving the increment-2 STOP. The parked P2 run was cancelled; a fresh OKD re-pin round started.

### Why
Three investigations (options study, SCOS-vs-RHEL impact, self-build study) plus an adversarial sol review: PROCEED with conditions (/tmp/opencode/sol-okd-review.md) — bind deployed digests to the verified payload, triage govulncheck findings in the exact binaries, prove the retained brancz proxy on a fresh anonymous cluster. All three became the re-pin round's gates. Decision context: [docs/design/released-payload-pins.md](../design/released-payload-pins.md) (§17).

### Decisions & trade-offs
- Branch (d) over mirror (a) / keep-CI (b) / park (c): scos-content digests pull anonymously, GC-resistance proven back to 2022-era digests, and released bytes of the same distro the CI pins already run.
- Self-build feasible (3/3 trial builds, ~70 min) but kept as documented fallback only.

## 2026-12-14 — P2 increment 1: provenance, digest-existence gate, newer-payload detector; the re-pin STOP-gated (run_00mxn9n0al)

**Status:** Landed  **Commits:** `fcac2fb` (pushed 2026-12-15 alongside `56aa656`)

### What
`internal/payload` records the tracked payload identity (TrackedChannel stable-5.0, TrackedVersion 5.0.4, TrackedPayload `ocp-release@sha256:561d781f…`; Version stays 5.2.0 until the re-pin). check-pins gains the payload-provenance entry (Cincinnati machinery reused), the newer-payload drift detector (advisory), and the review P1-1 digest-existence gate — missing and not-anonymously-pullable fail the run naming pin, layer, and mode; drift and outages stay advisory. PLAN §7 gains the three-increment checklist; §17 gains the design record with the STOP rule.

### Why
Branch-independent groundwork for the re-pin. The round's first run (run_00mxn7p1wx) blocked at its scope node: live probes proved the 5.0.4 payload maps service-ca, MCO, and kbrp to public commits (`ed872ba1`/`aa5d2b3b`/`14b6905a`) but the payload-referenced digests live in `quay.io/openshift-release-dev/ocp-v5.0-art-dev`, which denies anonymous pulls (kind nodes pull anonymously) — payload digests cannot be the deployed images. Every then-known OKD fallback channel was empty; interim pins were alive (preventive, not an outage). Verified facts and branches: [docs/design/released-payload-pins.md](../design/released-payload-pins.md) (§17).

### How
Re-scoped as a fresh run with a hard STOP at increment 2: the owner must confirm the deployed-image source branch (mirror / keep-CI / park) before any re-pin work — never a CI-build fallback, never a pull secret. Increment 2 reached the STOP as designed (zero re-pin work) and stopped the queue watcher for human triage — the designed path.

### Testing / verification
Live `make check-pins` exit 0 in 15-32 s (16 current, 2 drifted pre-existing advisory, 0 missing, 0 unpullable, all 21 internal/ digests anonymously resolvable); `make test` 43/43; lint 0 issues.

### Decisions & trade-offs
- Both operator re-pins planned as ONE increment: payload.Version is shared and a staggered move leaves one layer's gate red between increments.
- One deviation: the authorized pins-stale workflow header comment edit is blocked by the workflow-node guard; exact replacement text staged in PLAN §17 for a normal session.
