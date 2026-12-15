# 16. Daemon-preflight narrowing — design record (§16)

Moved verbatim from docs/PLAN.md §16 in the 2026-12-15 docs split; the § number is preserved for cross-references.

The §7 roadmap item as built. The problem it solves: the preflight
the test-hygiene round added (§9, 2026-12-10) failed closed on ANY
container under kind-ocp's name families and on a reclaimable store
over 16 GiB. That is the right contract on a dedicated daemon and
the wrong one on the fat shared daemon this machine actually runs:
the gate cannot tell its own leftovers from another engineer's live
clusters — both match the family — so it blocks the owner's own
kind-ocp work whenever any round, or any other kind-ocp consumer,
holds containers on the same daemon; and its store ceiling trips on
a reclaimable store that is, on a shared daemon, mostly other
users' data the suite cannot attribute or safely remedy. The owner
decision (2026-12-14, recorded in the ledger): kind-ocp must stay
usable on shared machines. The refuted profile-loss diagnosis (§9's
correction, same day) supplied the missing check at the same time:
the daemon-side checks stayed green while a 100%-full HOST disk
wedged Central's postgres — the daemon-reclaimable gate cannot see
host-disk pressure — so the host-disk free-space warning (advisory,
16 GiB floor, the only calibrated green point) rides this round,
exactly as the correction queued it.

### The run token

A fresh random 8-byte token per test binary, embedded in every
prefix this binary draws (`kindocp-it-<runToken>-<testHex>`; the
per-test part keeps its 4 random bytes), matched — and only matched
— by the orphan check. Per-test prefixes are unknowable at
preflight time, so the run needs the binary-wide identity; fresh
random per binary is what makes the same-token refusal attributable:
the preflight runs before this binary creates anything, so a
same-family match implies a shared token — an earlier invocation of
the same command, or a concurrent run sharing the override.
Deterministic tokens (host, uid, checkout derived) are rejected by
design: they would re-block parallel local rounds, the exact
shared-machine failure this round retires. `KIND_OCP_IT_RUN_TOKEN`
overrides the token without source edits — the preflight-proof
shape, and the deliberate-rerun shape for a crashed invocation. The
preflight logs this run's family once per binary, so an operator
reading a shared daemon can attribute which containers are this
run's. kind accepts the longer cluster names (proved live, 38-char
cluster name, 52-char container name).

### What still fails, what only warns

Fail-closed, unchanged in shape: a leftover under this run's own
family (any state), and a `docker ps` that errors or wedges past the
bound — a gate that cannot list containers guesses about nothing.
Warn-only: foreign kind-ocp containers (the CLI default family and
other suites' kindocp-it tokens — named, with this run's family, so
the operator can attribute), a store over the 16 GiB ceiling or
unreadable (`docker system df` error, timeout, unparseable rows —
the warning keeps the ownership-safe remedy verbatim), and host-disk
free space under the 16 GiB floor (or an unreadable source) on the
filesystems holding `/` and the state-root tmpdir — one filesystem
checked under two paths warns once. The short-circuit is kept: a
refusal consults nothing else, and its docker call log stays exactly
`ps -a --format {{.Names}}`; the once-per-binary structure, the 30 s
query bound, and the pipe grace are unchanged. The refusal text
keeps the recorded-incident remedy (the creating run's Docker
context, explicit verified `--prefix`/`--state-root`, the
prefix-wide blast radius, the dedicated-daemon offer) and drops only
the family-wide-matching claims that are now false — the matched
name now carries the creating run's exact prefix.

### The incidents, retold

The 2026-12-09 incident (four orphans from a pin-death run holding
~6-7 of the 7.65 GiB daemon, starving the next suite's
peak-memory tests) and the 2026-12-10 one (64.34 GB reclaimable
stretching a 1-second build to 10m04s) are what the gate was built
on; under the new semantics they mean this. The 12-09 shape as it
actually happened — orphans from a DIFFERENT crashed run — now
warns, because on a shared daemon it is indistinguishable from a
live foreign run; the refusal covers it only when tokens collide
(the override's proof shape, or a deliberate rerun). Daemon memory
contention is therefore no longer preflight-blocked: a round that
starves beside foreign clusters fails at its own tests, not at a
gate that could not attribute the memory. The 12-10 store evidence
stays, demoted to advice with its remedy intact — the thrashing it
records is real, but on a shared daemon the store is not this
suite's to refuse over.

### The accepted trade-off

Cross-run orphans warn, never fail — the explicit consequence of
the shared-machine rationale: a name match proves nothing about
ownership, and refusing would re-create the blocking the owner
retired. The same-token refusal is the attributable invariant, and
its near-unreachability with fresh tokens (2^-64 collision) is by
design: it exists for the proof, for deliberate reruns, and as the
record that the 12-09 cost stays covered where ownership IS
provable. Non-goals held: no CLI delete/cleanup semantics change,
no round-cleanup discipline change (the t.Cleanup registrations are
untouched), the `df` check stays (advisory), no `.github/`/CI or
StackRox/CO changes, once-per-binary structure stays. §9's
test-hygiene record describes the preflight as family-wide; that
description is superseded by this record, not rewritten — history
stays. Gates and live proofs: the roadmap item's Delivered
paragraph above.
