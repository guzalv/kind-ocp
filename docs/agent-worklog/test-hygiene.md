# Test hygiene — create-failure orphans, the monitoring poll, the daemon preflight

Retroactive backfill (2026-12-15): reconstructed from git history, design records, and the ledger; not written at implementation time.

## 2026-12-10 — hygiene round merged: cleanup before Create, deadline-bounded rules poll, daemon preflight (run_00mxh7972m)

**Status:** Landed (reviewed, security-gated)  **Commits:** `dd10a5b` (roadmap), `25f7bc1` (implement), `f249a32`, `a0f5edc`, `3978f4d`, `b57c35d`, `365af92`, `f74c4a2` (review/security iterations), merged by `31e68c7`

### What
Three test-side fixes, one round:
- (1) The five after-Create cleanup registrations moved before the Create they guard (serviceca ×1, machineconfig ×2, lifecycle's two clientB sites) — a failed Create no longer leaks clusters. Proof: `TestFailedCreateCleanupLeavesNothing` (a Create dying at flakyLayer's first apply, then no container, state dir, or listed cluster remains).
- (2) `assertRuleGroupLoaded` polls under `wait.PollUntilContextTimeout`: the ProxyGet read itself runs under the deadline context, PastDeadline guards reject deadline-racing answers while keeping the last read's diagnostics. Signature, caller bounds, 5 s cadence, first-success return unchanged.
- (3) `requireCleanDaemon` (`test/integration/preflight_test.go`): once per test binary (sync.Once), called by all 22 cluster-creating call sites; the orphan check is decisive alone; every preflight docker call under a shared 30 s bound with a 500 ms pipe grace (exec's WaitDelay).

### Why
Two live corruptions: 2026-12-09, four orphans from a pin-death run held ~6-7 GiB of the 7.65 GiB daemon and starved the next suite's peak-memory tests; 2026-12-10, 64.34 GB of reclaimable Docker artifacts stretched a 1-second image build to 10m04s and every late failure that day traces to that thrashing. Roadmap item: PLAN §7 "Test hygiene" (`dd10a5b`). Non-goals held: no product-code changes, no CI workflow edits.

### How
Six successive review/security iterations on the round branch hardened the remedy shapes: `f249a32` (deadline-bounded rules read, decisive-orphan preflight, targeted volume remedy), `a0f5edc` (pipe-grace the query bound, inherited-pipe wedge probe, evidence-scoped suite claim), `3978f4d` (shared-daemon remedy leads with `df -v`; the daemon-wide prune confined to a dedicated disposable daemon), `b57c35d` (builder prune confined to a dedicated disposable builder), `365af92` (orphan remedy owner-verified, no paste-ready delete), `f74c4a2` (no prefix inference; explicit verified `--prefix` and `--state-root` required). Merged clean against the parallel pindrifs round — disjoint file sets (hygiene touched only the integration harness + Makefile).

### Decisions & trade-offs
- The orphan remedy is never paste-ready and never prefix-inferred: a family match does not prove the creating run's prefix, and an unpinned delete resolves its prefix from env/config/default — a wrong-shell run can clear another live prefix's clusters and state.
- Remedies confined by blast radius: daemon-wide `system prune` only on a dedicated disposable daemon, builder prune only on a dedicated disposable builder; removal scoped to what the operator owns and confirms disposable.
- The 2026-12-10 `make integration` run (19 PASS + 4 FAIL, zero orphans) is not the green proof: all four FAILs trace to quay GC'ing the pinned machine-config digest `f4a234d9` mid-run — red through that blocker, not through hygiene; the standalone post-round reruns are the proof.

### Testing / verification
Proof test 26.6 s and the monitoring test through the new poll (302.4 s) re-ran green standalone on the real daemon; unit tests with a PATH-shim `docker` pin the short-circuit, the bound-kill through the fd-inheriting wedge, the wedged store query failing closed, the remedy wordings, and `TestParseDockerSize`. Post-merge unit 43/43; live gate re-ran the MCO and service-ca tests through the new cleanup/preflight paths.

### Follow-ups
- The preflight's family-wide fail-closed semantics were later narrowed to the run token (2026-12-14, `c358dde`) — see [daemon-preflight-narrowing.md](daemon-preflight-narrowing.md).
- Residuals recorded in the roadmap item: custom prefixes outside the two families are not orphan-checked (pinned by test); a concurrent second suite trips the orphan guard by design; the red tests needed the repin round, not hygiene.
