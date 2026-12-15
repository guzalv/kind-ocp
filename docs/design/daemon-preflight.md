# 16. Daemon-preflight narrowing — design record (§16)

Condensed from the PLAN.md §16 design record (2026-12-15); § numbering preserved for cross-references. History: docs/agent-worklog/daemon-preflight-narrowing.md.

## Design

The preflight (`test/integration/preflight_test.go`) gates the
heavyweight integration tests against the local Docker daemon. It
runs once per test binary. The binding decision (owner,
2026-12-14): kind-ocp must stay usable on shared machines. On a
shared daemon the preflight cannot tell its own leftovers from
another engineer's live clusters — both match a name family — so
it fails closed only on containers it can prove are this run's
own, and warns on everything else. A gate that cannot list
containers guesses about nothing: a `docker ps` that errors or
wedges past the bound also fails.

### The run token

- A fresh random 8-byte token per test binary, embedded in every
  prefix this binary draws:
  `kindocp-it-<runToken>-<testHex>` (the per-test part keeps its
  4 random bytes). The preflight fails closed only on this
  family. It logs the family once per binary so an operator can
  attribute containers on a shared daemon.
- `KIND_OCP_IT_RUN_TOKEN` overrides the token: the shape the
  preflight proofs use, and the deliberate-rerun shape for a
  crashed invocation.
- Deterministic tokens (host, uid, checkout derived) are rejected
  by design: they would re-block parallel local runs, the exact
  shared-machine failure this record retires.

### Fails closed vs warns

- **Fails closed:** a leftover under this run's own family (any
  state), or a container listing that cannot answer. The refusal
  consults nothing else; its docker call log stays exactly
  `ps -a --format {{.Names}}`. The refusal text requires the
  creating run's Docker context and an explicit, verified
  `--prefix`/`--state-root` (an unpinned delete resolves its
  prefix from the environment and could select another live
  prefix), states the prefix-wide blast radius, and offers a
  dedicated daemon whenever ownership or scope cannot be verified.
  The matched name carries the creating run's exact prefix.
- **Warns only:** foreign kind-ocp containers (the CLI default
  family and other suites' tokens — named, with this run's
  family, so the operator can attribute); a daemon store over the
  16 GiB ceiling or unreadable (`docker system df` error, timeout,
  unparseable rows — the ownership-safe remedy stays verbatim);
  host-disk free space under the 16 GiB floor (or an unreadable
  source) on the filesystems holding `/` and the state-root
  tmpdir — one filesystem checked under two paths warns once.

## Accepted trade-off

Cross-run orphans warn, never fail: a name match proves nothing
about ownership, and refusing would re-create the blocking the
owner decision retired. The same-token refusal is the attributable
invariant, and its near-unreachability with fresh tokens (2^-64
collision) is by design — it exists for the proofs, for
deliberate reruns, and as the record that orphan damage stays
covered where ownership is provable. Daemon memory contention is
therefore no longer preflight-blocked: a round starved beside
foreign clusters fails at its own tests, not at a gate that could
not attribute the memory. The store ceiling is demoted to advice
for the same reason: on a shared daemon the store is not this
suite's to refuse over.

Non-goals held: no CLI delete/cleanup semantics change, no
round-cleanup discipline change, the `df` check stays advisory,
no CI or StackRox/CO changes, the once-per-binary structure
stays.

The §9 test-hygiene record describes the preflight as
family-wide; that description is superseded by this record, not
rewritten — history stays.
