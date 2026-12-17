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
- Security fix (round security node): the refusal assert requires
  the CLI's scoped recovery command for this prefix and state root
  (`kind-ocp delete --recover --config '' --prefix … --state-root
  …`), printed only on the ownership refusal (`ErrUnproven`). A
  plain error that merely mentions `--recover` and the prefix — a
  wrong Docker context, a replaced target, the state boundary — can
  no longer send the recovery leg.
- Review fix (P2, round review node): the survival comparison's
  `comm` runs in the C locale, matching its two `LC_ALL=C`-sorted
  inputs (review reproduced an unsorted-input error under
  en_US.utf8). The scenario's pass line and the gate header now
  name the scoped `--recover` command the assert requires.
- Review fix (round review, second pass): the scoped-command assert
  matches the COMPLETE sanitized hint line (`grep -qxF`, the
  sanitizer's `kind-ocp| ` prefix included), with the prefix and
  state root rendered the way kind-ocp renders them — the gate's
  new `posix_word` mirrors internal/shell (safe words bare,
  anything else POSIX-single-quoted). The previous substring match
  both rejected valid paths needing quotes (a spaced state root
  renders quoted) and accepted wrong paths extending the expected
  one. The line is matched, never executed.
- Review-fix completion (same finding, the cleaned-path case): the
  hint's state root is compared as the CLI PRINTS it —
  `filepath.Abs`, i.e. absolute and lexically cleaned. The gate's
  new `cli_path` mirrors that cleaning, so a TMPDIR ending in `/`
  (GNU mktemp keeps the doubled slash in `$work`) no longer breaks
  the byte-match: the CLI collapses the slash, the gate's expected
  line must too. The scope-step assert stays literal: that step
  echoes its state root raw (action.yml), only the CLI cleans.
- Review fix (round review, third pass): the expected hint line is
  built raw (the state root `cli_path`-cleaned), then run through
  the SAME transformation the step log passed through (lib.sh
  `ko_neutralize_log`: CR splits, `#` escapes, fixed prefix) before
  the whole-line match — a `#` in the state root (found live under
  a `#`-bearing TMPDIR) no longer breaks the byte-match.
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
  `expect-refusal` passed to `run_delete_action`; the scenario
  matches the refused step's sanitized log against the complete
  scoped recovery command line, byte-exact (`grep -qxF` with the
  gate's `posix_word` rendering — the CLI prints it only on
  `ErrUnproven`), the state root `cli_path`-cleaned first because
  the CLI prints `filepath.Abs` of it.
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
- Environment on the round VM (not product behavior): the gate's
  preflight needs the buildx CLI plugin discoverable — the Ubuntu
  package lives outside `$HOME/.docker`, so run with
  `DOCKER_CONFIG=<dir>/cli-plugins/docker-buildx` symlinked to
  `/usr/libexec/docker/cli-plugins/docker-buildx`; and the default
  umask 0002 makes the gate's work dirs group-writable, which the
  state-root safety check refuses — run under `umask 022` (same
  environmental note as the mcd-rollout-race round).
- Review-fix teeth: offline, the exact superset expression passes
  the untouched set and a late arrival, and fails 2→1 and all-gone
  naming the missing. Live, a locally injected `docker rm` of one
  baseline container (never committed) failed the `failure`
  scenario before recovery, naming the removed container; the
  leftover was cleaned through `kind-ocp delete --recover` (the
  documented path).
- Security-fix teeth: offline, a target-replaced diagnostic (a
  plain error mentioning `--recover` and the prefix, no scoped
  command) passes the old loose greps — the gap the security node
  found — and fails the new assert, while the real ownership
  refusal passes it. Rerun of the `failure` scenario with the
  scoped assert: ALL PASS live (the refusal carried the scoped
  command; `--recover` cleaned; `assert_clean` held).
- Whole-line-fix teeth: `posix_word` verified byte-faithful against
  internal/shell's rule (bare safe words, quoted spaced paths,
  `'\''`-escaped embedded quotes); the `grep -qxF` match passes the
  real refusal line, rejects a root or prefix extending the
  expected bytes, matches a spaced root in its quoted form while
  rejecting the bare form, and still rejects the target-replaced
  diagnostic. `failure` scenario rerun on the whole-line assert:
  ALL PASS live.
- Sanitized-expected teeth: `cli_path` collapses the doubled slash
  and absolutizes; a `#`-bearing root's sanitized log line (escaped
  `\#`, quoted root) matches through the sanitizer-piped expected
  line while the old raw pattern fails on it (the review's live
  finding, reproduced offline); extended-root and target-replaced
  stay rejected. Live under `TMPDIR=/tmp/opencode/kc#gate` (after
  `chmod g-w` — the made dir inherited umask 0002 and the
  state-root check refused it, the same environmental note as
  above): `failure` scenario ALL PASS, the refusal hint matched
  with the escaped, quoted root verbatim in the log.
- Final-head rerun (security fix + P2): `tools/local-gate.sh
  failure` ALL PASS live, exit 0 — the refusal carried the scoped
  command verbatim, `--recover` removed both half-created clusters,
  `assert_clean` held; `bash -n` clean, header window intact,
  daemon left at 0 containers.
- Merged main `33a428a` (wl3's hosted self-test): the gate
  auto-merged — the placed-only action layout and the staging-copy
  refusal land in the body, the failure-C scenario and its
  scoped-refusal assert are untouched, PLAN.md keeps both roadmap
  bullets. `failure` scenario rerun on the merged tree: ALL PASS
  live, exit 0; `bash -n` and the usage window re-checked.
- `bash -n` clean; usage()'s `sed -n '2,100p'` window still ends
  exactly at the header's last line (body-only edits) — update the
  window if header lines ever change. `tools/local-gate.sh all`
  PASS live on the final code head (7517e07, wrappers above, daemon
  left clean; only this worklog followed): all five scenarios in
  one run — the failure leg observed
  the v0.4.4 refusal verbatim (names cluster and prefix, "nothing
  was deleted", offers `--recover`), asserted the untouched
  containers + state, then `--recover` removed both half-created
  clusters and `assert_clean` held; e2e/spaced exercised the delete
  success mode through the same `run_delete_action` branch.
- Cleaned-root teeth (`/tmp/opencode/kc-impl4/teeth3.sh`): the
  synthetic hint lines were dumped by the repo's own
  `scopeFlags`+`filepath.Abs` (throwaway go test, package cli), so
  the predicate ran against real kind-ocp rendering. The completed
  guard accepts the genuine kept refusal line and the cleaned root
  under a `//` work path; the e00dca0 guard (no `cli_path`) rejects
  that same line — the gap, reproduced; a spaced root matches only
  its quoted form (bare rejected); a root extended with `-extra`
  is rejected whole-line; the target-replaced diagnostic stays
  rejected. `cli_path` unit-checked (identity, `//`, `..`, `.`,
  `/`, trailing slash, relative) and `posix_word` byte-checked
  (bare, empty, spaced, embedded quote).
- Live falsification of an over-broad model: a first live rerun
  under `TMPDIR=/tmp/opencode/` died at the scope assert — that
  run had also `cli_path`-cleaned the scope assert's expected
  side, but the scope step echoes its state root RAW (kept root
  `/tmp/opencode//kind-ocp-gate.B6stZl0a`, scope output carries
  the `//`), so raw==raw is the correct comparison there. The
  over-clean was reverted; `cli_path` applies to the guard only.
  The failed run's leftover half-created prefix was removed
  through the documented `kind-ocp delete --recover` (exit 0,
  daemon back to 0).
- Final live rerun under `TMPDIR=/tmp/opencode/` (trailing slash,
  so the doubled slash in `$work` is real): `tools/local-gate.sh
  failure` ALL PASS, exit 0 — the refusal's hint line printed the
  CLEANED single-slash state root while the gate's paths carried
  `//`, the whole-line assert matched it byte-exact, `--recover`
  removed both half-created clusters, `assert_clean` held; `bash
  -n` clean, usage window intact, daemon left at 0 containers.
  This run also live-validates the e00dca0 whole-line assert
  itself (earlier claimed, now observed). Evidence:
  `/tmp/opencode/kc-impl4/` (teeth3.sh, the go-dump, both live
  logs).
