# Daemon-preflight narrowing

Retroactive backfill (2026-12-15): reconstructed from git history, design records, and the ledger; not written at implementation time.

## 2026-12-14 — preflight fails closed only on this run's own family; store and host-disk checks advisory (run_00mxn667nu)

**Status:** Landed  **Commits:** `c358dde` (round merge; carries the §7 item and the §16 design record), `dd10a5b` (2026-12-10 roadmap item whose part (3) created the preflight being narrowed)

### What
- Fresh random 8-byte run token per test binary (`KIND_OCP_IT_RUN_TOKEN` overrides); prefixes become `kindocp-it-<runToken>-<testHex>`.
- Orphan check fails closed only on same-token leftovers; foreign kind-ocp containers (CLI default family, other suites' tokens) warn and pass.
- The 16 GiB daemon-store ceiling goes advisory; a new advisory host-disk free-space warning (16 GiB floor) fires on the filesystems holding `/` and the state-root tmpdir.

### Why
Owner decision 2026-12-14: kind-ocp must stay usable on fat shared machines — the family-wide orphan check blocked the owner's own kind-ocp work while rounds ran, and the store ceiling tripped on other users' data the suite cannot attribute. The same day's refuted profile-loss diagnosis showed the daemon-side checks miss host-disk pressure (a 100% host disk wedged Central's postgres). Standing rationale: [docs/design/daemon-preflight.md](../design/daemon-preflight.md) (§16).

### How
Preflight only — no CLI delete/cleanup semantics or round-cleanup discipline change. The once-per-binary structure, the 30 s query bound, the pipe grace, the short-circuit, and the failed-verdict never-mutates invariant are unchanged. Unit tests pinning the old family-wide semantics were reworked, not deleted; new tests pin the foreign-token warning and the host-disk advisory shapes. Files: `test/integration/preflight_test.go` (635-line rework), `test/integration/lifecycle_test.go`, `docs/PLAN.md`.

### Decisions & trade-offs
- Cross-run orphans warn, never fail: a name match proves nothing about ownership on a shared daemon; the same-token refusal stays as the attributable invariant (design record's accepted trade-off).
- Deterministic tokens (host/uid/checkout-derived) rejected by design — they would re-block parallel local rounds, the exact failure this round retires.

### Testing / verification
Live on the shared daemon at `c358dde`: foreign container present → `TestCreateDeleteLifecycleMinimal` PASS end to end (104.2 s) with the foreign and host-disk warnings in the log; token overridden onto a leftover → refusal in 0.18 s, no cluster created; host-disk warning fired live (12.7 GiB < 16 GiB floor); 11 preflight unit tests fresh `-count=1` green. The full 180 m integration suite was NOT run — host disk sat at 13G free, under the suite's own calibrated 16G green floor; nightly CI exercises it.

### Follow-ups
- Gated tests need `umask 022`: the flowgraph session shell's 0002 makes `t.TempDir()` group-writable and the CLI's unsafe-ancestor check correctly fails the gated test.
- §9's test-hygiene record still describes the preflight as family-wide; superseded by the §16 design record, deliberately not rewritten.
