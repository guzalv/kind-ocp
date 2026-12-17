# Kill-create-mid-run gate scenario — the v0.4.4 delete contract

Standing behavior lives in docs/PLAN.md (the delete ownership-proof
contract) and docs/design/consumer-github-actions.md; this file
records the change events.

## 2026-12-17 — the round: the scenario expects refuse-then-recover (run_00mxrxks6o_3aa8a403f3be, draft PR #33, branch fix/kill-create-scenario)

**Status:** implemented; draft PR #33 open for this round's gates and CI
**Commits:** see the branch; draft PR: https://github.com/stackrox/kind-ocp/pull/33

### What
- `tools/local-gate.sh` failure C now runs the delete action on the
  killed create's half-created prefix expecting the v0.4.4 refusal:
  the "Delete the clusters" step exits non-zero, its log names the
  prefix and offers `--recover`, and the half-created containers and
  state dir are still in place afterwards. The scenario then cleans
  through the documented `kind-ocp delete --recover` path and
  asserts the prefix fully gone (containers, list rows, state).
- `run_delete_action` gained an optional EXPECT_REFUSAL mode (the
  delete step must exit non-zero); the success path (e2e, spaced
  scenarios) is unchanged.
- The gate header comment (usage text) and the scenario echo now
  state the v0.4.4 contract expectation.
- Review fix (P1, round review node): the "deletes nothing" assert
  requires every baseline container to survive the refusal: a
  per-prefix superset check (LC_ALL=C sorted; late arrivals
  allowed), not a survivor grep — a partial delete fails naming the
  removed container. The refused step's log is referenced directly
  (fresh work dir = one log), dropping the tag+glob indirection;
  the delete step branch finishes normally (no early return).
- `docs/PLAN.md` union-merged with main's `d5a5c4b` (the wishlist #4
  bullet) before ready+squash-merge.

### Why
The old expectation — a plain self-sufficient delete cleans the
half-created prefix — predates the v0.4.4 delete ownership-proof
contract (PRs #16/#17) and fails on pristine main. Owner decision
2026-12-17: the delete contract is not changing; the scenario is
stale. Delete deliberately refuses a half-created prefix (containers
match the generated shape but carry no state record, so no ownership
proof) and offers `--recover`. Pre-existence evidence (laptop repro
on pristine e45a7ff, 2026-12-17): `ko-72867262342-*` half-created
prefix; the delete refused naming the prefix, offered `--recover`,
deleted nothing.

### How
- The refusal leg runs through the delete action's own scripts — the
  consumer's `if: always()` view of the contract — with
  `expect-refusal` passed to `run_delete_action`; the scenario greps
  the refused step's sanitized log for the prefix and `--recover`
  (the CLI prints the hint only on `ErrUnproven`).
- The recovery leg runs `kind-ocp delete --recover` resolved through
  the refused run's installed binary (`gate_path`), the same
  resolution `assert_clean` uses for `kind-ocp list`; the action has
  no recover input, so the CLI is the documented recovery path.

### Decisions & trade-offs
- Scenario-only change per the round guard: the delete ownership
  contract, marker/scope/daemon checks, and the other scenarios are
  untouched; no Go test was added or renamed, so no SHARD_N_TESTS
  change.

### Testing / verification
- `bash -n tools/local-gate.sh` clean; header/usage line range
  updated for the three added header lines.
- Environment on the round VM (not product behavior): the gate's
  preflight needs the buildx CLI plugin discoverable — the Ubuntu
  package lives outside `$HOME/.docker`, so run with
  `DOCKER_CONFIG=<dir>/cli-plugins/docker-buildx` symlinked to
  `/usr/libexec/docker/cli-plugins/docker-buildx`; and the default
  umask 0002 makes the gate's work dirs group-writable, which the
  state-root safety check refuses — run under `umask 022` (same
  environmental note as the mcd-rollout-race round).
- Live rehearsal of the recovery leg on the killed run's leftovers
  (kept gate root from an earlier attempt): `kind-ocp delete
  --recover` removed both half-created clusters and cleared state.
- `tools/local-gate.sh failure` PASS live (shared daemon, idle,
  umask 022): create killed after cluster 2's container appeared;
  the delete action's step refused with the v0.4.4 message (names
  the cluster and prefix, "nothing was deleted", offers `--recover`)
  and the scenario asserted step exit 1, the log markers, and the
  untouched containers + state; the `--recover` run then removed
  both half-created clusters and `assert_clean` held (no containers,
  no list rows, no state dir).
- `tools/local-gate.sh spaced` PASS live — the delete success mode
  through the modified `run_delete_action` branch (the e2e path's
  same code); `yaml` and `smoke` PASS (step wiring, input refusals,
  sanitizer contract, install branch contract).
- `tools/local-gate.sh all` PASS live (round VM, umask 022, buildx
  wrapper, shared daemon idle): all five scenarios in one run,
  including `e2e` — the delete success mode on full-profile clusters
  through the modified branch.
- Review-fix teeth: offline, the exact superset expression passes
  the untouched set and a late arrival, and fails 2→1 and all-gone
  naming the missing. Live, a locally injected `docker rm` of one
  baseline container (never committed) failed the `failure`
  scenario before recovery, naming the removed container; the
  leftover was cleaned through `kind-ocp delete --recover` (the
  documented path). Full `tools/local-gate.sh all` PASS live on the
  final head (7517e07): all five scenarios, refusal + `--recover`
  + assert_clean included.
