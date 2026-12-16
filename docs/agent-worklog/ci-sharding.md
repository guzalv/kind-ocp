# Parallelize the Docker-gated CI battery

Standing design: [docs/design/ci-sharding.md](../design/ci-sharding.md)
(§19). This file records the change events.

## 2026-12-16 — increment 1: per-test measurement, shard design record (run_00mxpzmxu4_4bb73c284022, branch ci-parallel)

**Status:** Committed on the round branch. No workflow, Makefile, or
test edit in this increment — the objective orders measurement and
design before any workflow change.

### What
- `docs/design/ci-sharding.md` (§19): the standing design — the
  measurement with its reconciliation, the four-shard balance and its
  assignment table, the job structure (shard matrix, wrapper, required
  contexts), the binding wrapper-verdict contract, the budget table,
  concurrency and wall-clock arithmetic, the Makefile/guard plan, and
  the staged-placement plan.
- `docs/PLAN.md` §7: the round's roadmap item with the
  three-increment checklist. Increment 1 is checked.

### Why
The green PR battery runs 64 minutes and `integration core (Docker)`
owns 64 m 12 s of it (run 49757584125). The suite inside that job is
serial. The battery must land in tens of minutes without dropping the
shift-left commitment.

### How
Measurement source: the baseline run's core-job `go test -v` log,
fetched through `gh` (already hosted, green, free). Parsed the 46
top-level per-test durations; the sum (3820.2 s = 63.67 m) reconciles
with the test step (3840.2 s) and the job wall clock (3852 s =
64 m 12 s). The ~20 s gap is the tagged binary's compile plus
framework overhead; ~12 s is checkout and setup-go. Cross-checked
against runs 49688400819 (red, deadline overrun) and 49568429343
(green, older suite): per-test spread ≤ +18 % (the pull-heavy
machine-config tests), ≤ +6 % elsewhere, and the 961 s floor test
stable in both runs that ran it.

### Decisions & trade-offs
- N = 4: the 961 s floor test bounds every shard count from below, and
  63.67 m / 4 ≈ 16 m puts each shard at that floor. N = 3 forces
  19–24 m per shard (the <25 m bar gone on a bad-pull day); N ≥ 5
  cannot beat the floor and buys nothing per runner.
- `fail-fast: false`: a red battery reports every failing shard, not
  just the first. Bounded cost, paid only on red. must-4 holds either
  way.
- Shard map in Makefile variables, partition validated dynamically by
  the guard against the package's real test functions (single edit
  point for re-balancing), over guard-pinned shard tables (two edit
  points for every re-balance). The guard still pins structure: shard
  count, matrix values, job wiring, the wrapper shape.
- 30 m Go deadline / 35 m timeout per shard: 1.8× the cross-run worst
  case, so pull variance cannot turn a green run red, and a hang still
  reports by Go's own deadline (§18's hierarchy).

### Testing / verification
- Docs-only increment; no code to run. The measurement parse itself was
  verified: the 46 parsed test names equal the package's test functions
  minus the two proofs (diff empty), the precomputed partition over all
  48 package tests is complete and pairwise disjoint (asserted in the
  parse script), and the run's commit (1d19b3e) carries a test set
  identical to main abcd4b7 (diff empty).
- Numbers as committed in §19: shards 16.02 / 15.89 / 15.87 / 15.89 m
  measured, 16.02 / 16.02 / 16.84 / 16.17 m cross-run max; proofs
  15.14 m content in a 15 m 32 s job; expected battery ~17 m, worst
  measured-content bound ~18 m.

### Follow-ups
- Increment 2: Makefile shard targets + staged workflow +
  guard extension, per design §19 (including the §18/§2/§5 doc
  updates the new shape stales).
- Increment 3 (orchestrator): merge `origin/main` into `ci-parallel`,
  placement `git mv`, PR, hosted green proof under ~25 m with run URL
  and timings recorded here; verify a force-cancelled run leaves
  merging blocked.
