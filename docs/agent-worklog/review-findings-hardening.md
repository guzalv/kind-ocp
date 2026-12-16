# Review findings hardening

Findings from the 2026-12-15 production-readiness review
(~/ai/current-work/kind-ocp-review-2026-12-15.md on the author's
machine; kind-ocp-review.md on the review-findings branch), addressed
one gated increment per roadmap item (docs/PLAN.md §7).

## 2026-12-16 — the paste clears the install-base override; the hint prints a shell expression (should-6 security fixes, round 5)

**Status:** Landed  **Commits:** this change (round run_00mxpgwjl2_1d49fd1ff779, branch recipe-round)

### What
- The paste's unset now covers `KIND_OCP_INSTALL_BASE` too. That
  override names the origin of both the executable and its
  checksum, so with it inherited the checksum cannot establish
  GitHub provenance — and the paste immediately runs what the
  pipe installs. The prose around the block names the five
  overrides the paste clears (the four CLI scope variables and
  the install base) instead of claiming a generic `KIND_OCP_*`
  sweep, and states why the install base is on the list.
- The wrong-answer hint no longer splices the expanded install
  path into shell source. It prints the literal quoted expression
  `"$HOME/.local/bin/kind-ocp"` with printf — the format string is
  single-quoted, so nothing in it expands — and a repaste
  re-expands `$HOME` in the reader's shell. That holds where the
  printed path and the repasting shell's `$HOME` differ, the shape
  the review's `$`-in-path probe broke.
- The installer shim the harness serves fails the paste when an
  inherited `KIND_OCP_INSTALL_BASE` reaches it, the box's hostile
  environment exports one (`http://127.0.0.1:9/releases`) so the
  assertion has something to catch, and the outer probe checks the
  outer shell still carries it after the pastes (exit 98). The
  hint assertion demands the literal expression and fails on the
  expanded path. install.sh, its fixture support, the pinned CI
  block, and install_test.go are unchanged.

### Why
Round-5 security review: the Medium — the paste promised to clear
inherited `KIND_OCP_*` exports but left `KIND_OCP_INSTALL_BASE`
set, and that override controls the origin of both the executable
and its checksum, so the checksum could not establish GitHub
provenance for a binary the paste then ran. The Low (also the
review's P2) — the cleanup hint embedded the expanded install
path in double quotes, which a repaste reinterprets.

### How
- `unset` on a variable the shell does not carry is not an error
  under `set -u` in either shell (only expansions fail), so the
  fifth name costs nothing when nothing is exported.
- The printf hint carries the two single-quoted literal quote runs
  as format arguments (`"''"` and `"'$prefix'"`), and the prefix
  is the only substitution; the paste generated it from
  /dev/urandom hex, so it cannot carry a quote.
- The shim assertion sits at the point the hazard lives — the
  installer. The refused-fetch leg still passes an unset-dropping
  mutation (curl exits 22 before the installer runs); the eight
  installer-reaching legs fail it.

### Testing / verification
- 10 subtests green (5 legs × bash + zsh), `go test -count=1
  ./...` exit 0, `make lint` 0 issues, gofmt clean; install_test.go
  and install.sh zero-diff against HEAD; the CI install block
  byte-identical (sha-verified) with its pin tests green.
- Test-the-test, each mutation failing for the named reason:
  dropping only `KIND_OCP_INSTALL_BASE` from the unset fails the
  eight installer-reaching legs on `fake installer: saw inherited
  KIND_OCP_INSTALL_BASE`; dropping the whole unset fails the same
  eight legs the same way; reverting the hint to the expanded
  `"$ko"` echo, and to a bare `kind-ocp`, each fail exactly the
  two hint-bearing legs on the literal-expression assertion; the
  `$RANDOM` revert fails the zsh second-paste leg 3/3 under the
  pinned clock, naming the exact shared prefix (the harness edit
  did not disturb it). The README was sha-verified pristine after
  every probe.
- Live (Docker 28.1.1, the real install pipe fetching v0.4.3,
  real kubectl behind a once-AWS shim). Control probe first: the
  raw pipe with `KIND_OCP_INSTALL_BASE=http://127.0.0.1:9/releases`
  exported and no unset fails at release resolution (`install.sh:
  resolving the newest release failed`, exit 1, the installed
  binary untouched) — the inherited override does steer the real
  installer. Then both pastes fed to ONE `zsh -f -i` session with
  the hostile exports — the install base among them — a sentinel
  kind-ocp.yaml in the working directory, and the two leftovers
  (`kind-ocp-1`, `kind-ocp-recipe-1`, both re-verified "all checks
  passed" before and after): each paste's pipe downloaded from
  github.com/guzalv/kind-ocp/releases/download/v0.4.3 despite the
  override. Paste 1 created
  `kind-ocp-recipe-45e993301db9058f5cb54a51-1`, printed AWS,
  exited 1, kept its cluster, and printed the hint with the
  literal `"$HOME/.local/bin/kind-ocp"` expression; paste 2 in the
  same session got a distinct prefix, printed None, verified
  all-PASS plus the cross-cluster SKIP, and deleted only its own
  cluster and state tree. The session survived (OUTER-SURVIVED,
  exit 0) with every export intact, the install base included;
  the sentinel stayed byte-identical and the working directory
  held nothing else. The printed hint's command, pasted verbatim
  into a fresh `zsh -f -i` with the same exports, removed exactly
  the kept cluster and cleared only its state tree. The installed
  binary's sha256 equals the v0.4.3 darwin-arm64 release asset
  before and after. The leftovers were then deleted with
  kind-ocp's own delete; daemon and state root are empty (the
  `kind` docker network lingers with no containers — it predates
  this round).
- The review's `$`-in-path probe was not repeated live: the
  guardrails deny HOME overrides in the shell. The property is
  structural now — the hint's format string is single-quoted, so
  no expansion can enter the printed text, and the test asserts
  the literal expression and fails on the expanded path.
- Environment note: the parallel round's `kindocp-it-*` container
  left the shared daemon mid-round; no command this round names
  that prefix (every create and delete this round issued names
  kind-ocp, kind-ocp-recipe, or a kind-ocp-recipe-<hex> prefix),
  recorded because the daemon is shared. A first hint-repaste
  attempt fed the whole printed line including the `clean up: `
  prose prefix and exited 127; the command portion after it is
  the repasteable part, and that is what was verified.

### Follow-ups
- Unchanged and still orchestrator-owned: the branch-removal of
  .github/workflows/recipe-measure.yaml and the staged copy
  tools/recipe-measure/workflow.yaml before the round's final
  gates (both still sha256 e2c6f56e…, untouched by this round).
- Carried over, unchanged: the round-4 entry's follow-up list.

## 2026-12-16 — the paste parses in a stock interactive zsh (should-6 review fixes, round 4)

**Status:** Landed  **Commits:** this change (round run_00mxpgwjl2_1d49fd1ff779, branch recipe-round)

### What
- The Quick start block carries no comment lines. A stock
  interactive zsh leaves INTERACTIVE_COMMENTS off, so it parsed
  `#` as a word and stopped at the first apostrophe — reproduced
  exactly as the review described (`zsh -f -i` on the round-3
  block: `zsh: unmatched '`, the paste never reached its first
  command). Every note the comments carried moved into the prose
  around the block: the no-comments constraint itself, the
  api-surface profile, the unset/prefix/entropy rationale, and
  the assertion's meaning.
- The zsh legs run the script on a clean interactive zsh's stdin
  (`zsh -f -i`: no rc files, INTERACTIVE_COMMENTS off) — the
  strictest documented paste environment — and both pastes of
  the second-paste leg share that one session. bash keeps `-c`;
  the block has no comments, so bash parses it identically
  either way.
- Simplicity gate: the child shell's TMPDIR is the sandbox
  working directory, so the sentinel assertion catches a leaked
  throwaway config in every leg, even one where no kind-ocp
  command ran; the Go-side config bookkeeping (`traceConfig` and
  the per-step stat loop) is gone. The shims trace step names —
  the stub records `<step> prefix=<prefix>`, the kubectl shim
  records `kubectl` — and hold their argv contracts themselves
  (the kubectl shim fails a paste whose assertion is not the
  recipe's own). The separate wrong-answer leg is gone: the
  two-paste leg already checks the wrong answer's exit, output,
  hint, stopped trace, and kept cluster. 626 lines vs 632.
- A structural check fails the test if the extracted block grows
  a comment line again, so the regression is caught even where
  zsh is not installed (the legs skip zsh there).

### Why
Round-4 review: P1 (the README promises a paste into zsh, but a
stock interactive zsh cannot parse the block's comments; the
reviewer's `zsh -f -i` probe never reached a curl stub) and the
simplicity gate on the harness's argv bookkeeping and the
duplicated wrong-answer leg.

### How
- The interactive run is not just a different flag. A stdin-fed
  `zsh -f -i` honors errexit (observed: a top-level `set -e;
  false` ends the shell), so the probe's bare `false` still
  proves no leaked errexit in the zsh legs, and the probe's exit
  codes propagate as the process status (observed: exit 91), so
  the cmd.Run check keeps its meaning.
- The $RANDOM canary holds in the interactive mode: sibling
  subshells in one stdin-fed `zsh -f -i` process read the same
  `$RANDOM` (observed twice), so with the pinned clock the
  `$RANDOM` mutation stays deterministic.
- TMPDIR redirection is portable: macOS and GNU mktemp create
  the throwaway config under TMPDIR (observed on macOS; GNU
  mktemp documents it).

### Testing / verification
- 10 subtests green (5 legs × bash + zsh), `go test -count=1
  ./...` exit 0 (44 packages), `make lint` 0 issues, gofmt
  clean; install_test.go and the CI install block untouched.
- Test-the-test, each mutation failing for the named reason: a
  comment line restored (with the structural check disabled)
  fails the zsh legs on `zsh: unmatched '` and missing paste
  exits while the bash legs still pass, isolating the catch; the
  `$RANDOM` revert fails the zsh second-paste leg 3/3 naming the
  exact shared prefix (`kind-ocp-recipe-1700000000-…`); the bare
  `kind-ocp` hint fails exactly the two-paste legs in both
  shells on the installed-path assertion; dropping the unset
  fails every kind-ocp-reaching leg on the stub's `saw inherited
  KIND_OCP_CONFIG`; a fixed `kind-ocp-recipe` prefix fails with
  the leftover `kind-ocp-recipe-1` deleted; dropping the trap
  fails the sentinel with the leaked `tmp.*` named in the working
  directory; a kubectl argv mutation fails the paste on the
  shim's `the assertion is not the recipe's own`.
- Live (Docker 28.1.1, real install pipe fetching v0.4.3 — the
  installed binary's sha256 identical before and after — real
  kubectl behind a once-AWS shim): both pastes fed to ONE
  `zsh -f -i` session via stdin, in a working directory holding
  a hostile kind-ocp.yaml, with `KIND_OCP_*` and `KUBECONFIG`
  exports set in the session. Paste 1 created
  `kind-ocp-recipe-1f5d4a23…-1`, printed AWS, exited 1, kept its
  cluster, and printed the hint naming
  `/Users/gualvare/.local/bin/kind-ocp`; paste 2 in the same
  session created `kind-ocp-recipe-dc605b8b…-1` (distinct
  prefix), printed None, verified all-PASS plus the
  cross-cluster SKIP, and deleted only its own cluster and state
  tree. The session survived (`OUTER-SURVIVED`, exit 0) with its
  exports intact; the sentinel stayed byte-identical and the
  working directory held nothing else; the leftovers
  `kind-ocp-1` and `kind-ocp-recipe-1` (both re-verified "all
  checks passed" before the pastes) survived everything; the
  printed hint, pasted verbatim, removed exactly the kept
  cluster. The leftovers were then deleted by hand; daemon and
  state root are empty.
- Environment note: a mutation run's restore `cp` landed in
  `tools/` by mistake and created an untracked `tools/README.md`
  (a pristine copy, sha-verified); one `git clean` was denied by
  the node guardrail and the stray was moved out to the session
  temp dir instead. The tree now carries exactly the two intended
  files.

### Follow-ups
- Unchanged and still orchestrator-owned: the branch-removal of
  .github/workflows/recipe-measure.yaml and the staged copy
  tools/recipe-measure/workflow.yaml before the round's final
  gates.
- Carried over, unchanged: the round-3 entry's follow-up list.

## 2026-12-16 — OS entropy, the installed path in every hint, one trace (should-6 review fixes, round 3)

**Status:** Landed  **Commits:** this change (round run_00mxpgwjl2_1d49fd1ff779, branch recipe-round)

(Superseded in part by the round-4 entry above, as landed: the
block carries no comments now — a stock interactive zsh cannot
parse them, so every note lives in the prose around it — and the
separate wrong-answer leg folded into the two-paste leg.)

### What
- The fresh prefix ends in OS entropy, not shell state:
  `kind-ocp-recipe-$(od -An -N12 -tx1 /dev/urandom | tr -d ' \n')`
  — 12 bytes as 24 lowercase hex, so the whole prefix is exactly
  40 chars, config.ValidatePrefix's exact bound. zsh hands
  sibling subshells the same `$RANDOM` (observed 3/3 identical in
  one zsh process), so the round-2 `$(date +%s)-$RANDOM` suffix
  could repeat across two pastes into one shell — the round-3
  review reproduced exactly that. The block's comment states the
  invariant.
- The second-paste leg runs both pastes in ONE outer shell — no
  sleep, no separate shell processes — with a `date` shim pinning
  the box's clock (the review's "same simulated second"): the
  first paste stops at the assertion (the answer file is consumed
  by its one kubectl call) keeping its cluster; the second paste
  must get its own prefix and its prefix-wide delete must spare
  the first paste's kept cluster.
- P2: the recipe's wrong-answer hint prints the installed path —
  `clean up: "$ko" delete --config '' --prefix '<prefix>'` —
  because the paste never puts `~/.local/bin` on PATH; the
  closing prose tells readers to run kind-ocp's own
  failed-`create` hint (which starts with a bare `kind-ocp`) as
  `"$HOME/.local/bin/kind-ocp"`.
- Simplicity gate: the harness is one trace of steps. The stub
  checks each step's contract itself — inherited KIND_OCP_* scope,
  the recipe config, the kubeconfig lookup naming the config's own
  cluster — so a violation fails the paste; the separate
  invocation/env logs, the per-command config copies, the generic
  scenario callbacks, and the per-run shell processes are gone.
  One case table, common assertions for exit statuses, step order,
  per-paste prefix freshness, trap-cleaned configs, surviving
  clusters, the sentinel, and the outer shell. The file is 632
  lines vs 622: the review-named machinery is gone, and the
  growth is this round's demands (the pinned-clock shim, the
  same-shell double-paste machinery) plus the stub's self-checks
  replacing the Go-side assertions.

### Why
Round-3 review: P1 (zsh repeats `$RANDOM` across sibling
subshells, so the fresh prefix was probabilistic, not
fresh-by-construction), the simplicity gate on the 622-line
harness, and P2 (cleanup hints invoked bare `kind-ocp` while the
recipe deliberately works without `~/.local/bin` on PATH).

### How
- `od` + `tr` over `/dev/urandom`: a POSIX pair present on macOS
  and Linux; a failing pipeline fails the assignment under
  `set -e`, so the paste stays fail-closed. 16 + 24 = 40, the
  exact ValidatePrefix bound — live-accepted by the released
  binary (`kind-ocp-recipe-a0a20a6eb619579a614c3db5`).
- The `date` shim pins the clock so a regressed block's clock-based
  entropy reads the same second for both pastes: the leg's failure
  is deterministic (the $RANDOM mutation failed 2 of 3 runs before
  the shim, 3 of 3 after it).
- bash reseeds `$RANDOM` per subshell (observed: sibling subshells
  differ), so the zsh legs are the canary for a `$RANDOM`-class
  regression — and both shells' legs run in every suite run.

### Testing / verification
- 12 subtests green (6 legs × bash + zsh), `go test -count=1
  ./...` exit 0, `make lint` 0 issues, gofmt clean; install_test.go
  and the CI install block byte-identical (28 pin subtests green).
- Test-the-test, each mutation failing for the named reason:
  reverting the prefix to `$(date +%s)-$RANDOM` fails the zsh
  second-paste leg 3/3 with `two pastes shared the prefix
  "kind-ocp-recipe-1700000000-32360"` (bash legs pass — bash
  reseeds; the zsh leg is the canary); reverting the hint to bare
  `kind-ocp` fails exactly the two hint-bearing legs in both
  shells; dropping the `unset` line fails the happy leg in both
  shells on the stub's `saw inherited KIND_OCP_CONFIG`; a fixed
  `kind-ocp-recipe` prefix fails the happy leg with the leftover
  `kind-ocp-recipe-1` deleted.
- Live (Docker 28.1.1, the real install pipe and released binary):
  a leftover `kind-ocp-recipe-1` verified "all checks passed"
  before and after. Two pastes into ONE zsh process with hostile
  exports and a once-AWS kubectl shim: paste 1 created
  `kind-ocp-recipe-a0a20a6eb619579a614c3db5-1`, printed AWS,
  exited 1, and printed the hint naming
  `/Users/gualvare/.local/bin/kind-ocp`; paste 2 created
  `kind-ocp-recipe-88cdbbb9dc3b59f4f1a06bde-1` — a distinct
  prefix in the same shell — printed None, verified all-PASS plus
  the cross-cluster SKIP, and deleted only its own cluster and
  state tree. Paste 1's kept cluster and the leftover survived;
  the outer shell's KUBECONFIG and KIND_OCP_* exports were
  intact with no leaked variables; the sentinel kind-ocp.yaml
  stayed byte-identical. The printed hint, pasted verbatim,
  removed exactly the kept cluster and cleared only its state
  tree. A clean bash happy paste round-tripped exit 0. Daemon and
  state root empty afterwards.
- Environment note: a `kindocp-it-*` integration container present
  on the shared daemon at round start disappeared mid-round; no
  command this round ran names that prefix (every create/delete
  this round issued is quoted above), so it is parallel-round
  activity, recorded here because the daemon is shared.

### Follow-ups
- Unchanged and still orchestrator-owned: the branch-removal of
  .github/workflows/recipe-measure.yaml and the staged copy
  tools/recipe-measure/workflow.yaml before the round's final
  gates.
- The live pastes replaced ~/.local/bin/kind-ocp through the
  install pipe again (same release; the pre-round binary is backed
  up in the round's temp dir).
- Carried over, unchanged: the rest of the round-2 entry's
  follow-up list.

## 2026-12-16 — the paste owns only what it created (should-6 review fixes, round 2)

**Status:** Landed  **Commits:** this change (round run_00mxpgwjl2_1d49fd1ff779, branch recipe-round)

(Superseded in part by the round-3 entry above, as landed: the
prefix's `$(date +%s)-$RANDOM` suffix is now 24 hex characters of
OS entropy, the wrong-answer hint names the installed binary's
path instead of bare `kind-ocp`, and the harness runs both pastes
of the second-paste leg in one outer shell with the clock pinned,
one trace of steps, and the stub checking scope and config
itself.)

### What
- Every paste gets a prefix fresh to that paste —
  `kind-ocp-recipe-$(date +%s)-$RANDOM` — used for both the config
  and the cluster name (`"${prefix}-1"`). The fixed
  `kind-ocp-recipe` let a second paste, or a leftover kept from an
  earlier failed verify, collide with `kind-ocp-recipe-1` and
  delete it: on v0.4.3 delete selects any pre-existing
  exact-prefix sibling regardless of count, and even HEAD deletes
  proven same-prefix leftovers (TestDeleteProvesOwnership). A fresh
  prefix confines the prefix-wide delete to the cluster this paste
  created.
- The kubeconfig lookup is assigned, not exported:
  `kubeconfig="$("${ko}" kubeconfig …)"` fails the paste with the
  lookup's own status, and kubectl receives `--kubeconfig
  "$kubeconfig"` explicitly. `export KUBECONFIG="$(…)"` reports
  export's own status and masked the failure — the round's review
  ran those exact lines with create up and kubeconfig failing, and
  both bash and zsh continued to kubectl with an empty KUBECONFIG.
- The assertion is compared, not just printed —
  `[ "$platform" = None ] || { …; exit 1; }` before verify and
  delete, the shape the hosted workflow already used
  (`test "$got" = "None"`). A wrong answer keeps the cluster, and
  the failure names the pasteable
  `kind-ocp delete --config '' --prefix '<fresh prefix>'`.
- The prose claim is narrowed to what the paste spares — existing
  clusters, their state, the shell it runs in — and discloses the
  one replacement it makes: the install pipe puts the newest
  released kind-ocp at ~/.local/bin/kind-ocp.
- The Measured cost block now also states the hosted runs named
  their cluster at the default prefix (`kind-ocp-1`): the paste's
  fresh prefix changes the name, not the measured steps.
- readme_quickstart_test.go is one table-driven test
  (TestReadmeQuickstartRecipePaste) against small curl and kubectl
  shims, per the simplicity gate: the curl shim serves a
  three-line installer that places the stub kind-ocp, so the
  release fixture, HTTP server, and platform shim are gone — the
  installer's own contract stays pinned in the untouched
  install_test.go. Six legs × two shells (bash and zsh, the two
  the README documents; the zsh legs close the coverage gap the
  verify node flagged) run the block verbatim in a hostile shell.
  The stub models clusters as marker files named `<prefix>-N`, so
  the legs prove pre-existing default-prefix and recipe-prefix
  clusters survive, a second paste gets a different prefix, a
  refused fetch never runs the stale binary (exit 22), a failed
  create stops before delete (exit 1), a failed kubeconfig stops
  before the assertion (exit 17), and a wrong assertion answer
  stops before verify and delete (exit 1) keeping the cluster.
  The old export-KUBECONFIG harness was 428 lines serving the real
  install.sh through a fixture release; the new file is longer by
  lines but carries none of that machinery — what grew is the
  coverage this round demanded (four more properties, the second
  shell, the outer-shell probe on failure legs).

### Why
Round-2 review: two P1s — the fixed recipe prefix could delete a
cluster the paste did not create, and the exported KUBECONFIG
masked a failed lookup — plus the simplicity gate on the harness.

### How
- Disclosure over a private `--bin-dir` install (the review offered
  either): a failed create's printed cleanup command must stay
  runnable after the paste ends, and a scratch-dir binary would be
  trap-removed with the config, orphaning that command. The
  replacement of ~/.local/bin/kind-ocp is disclosed in the prose
  instead.
- Plain assignment propagates the command substitution's status
  under `set -e` in both bash and zsh (probed before writing the
  block); export does not.
- The prefix fits config.ValidatePrefix (lowercase, digits, '-',
  ≤40 chars): 16 + 11 + 1 + up to 5 = ≤33.

### Testing / verification
- 12 subtests green under `go test -count=1 ./tools/release/`
  (6 legs × bash + zsh), about 7 s.
- Test-the-test: against the reviewed block (6c43a5d) the four legs
  this round is about FAIL in both shells — happy and second-paste
  (the fixed prefix deletes the leftover recipe-prefix cluster; a
  re-paste reuses it), failed-kubeconfig (exit 0, want 17 — the
  export masked the failure), wrong-answer (exit 0, want 1 —
  nothing compared the value). The two legs whose properties
  6c43a5d already had (pipefail on the refused fetch, errexit on
  the failed create) still pass against it.
- Live (Docker 28.1.1, darwin/arm64): a leftover cluster created
  the way an earlier paste would leave it (count 1, prefix
  kind-ocp-recipe, profile api-surface; "all checks passed" before
  the paste). The new block, extracted verbatim from the README
  and byte-identical to the shipping text, run under bash with the
  hostile exports (KIND_OCP_CONFIG=<sentinel>, PREFIX=kind-ocp,
  COUNT=8, PROFILE=full, KUBECONFIG=/pre-existing) and the real
  install pipe: created exactly one fresh-prefix cluster, printed
  `platformStatus.type: None`, verified 4 PASS + the cross-cluster
  SKIP, deleted its own cluster and state tree, exited 0 — the
  leftover survived untouched (still "all checks passed"), the
  sentinel stayed byte-identical, the outer shell's KUBECONFIG and
  variables unchanged. A second paste with a kubectl shim
  answering AWS exited 1 before verify, kept its own cluster,
  spared the leftover, and printed the cleanup command; pasted
  verbatim, that command removed exactly the kept cluster. The
  daemon and state root were empty afterwards.
- Gates (observed): `go test -count=1 ./...` exit 0; `make lint`
  0 issues; the CI install block and its pins are untouched
  (byte-identical sha256 against HEAD).

### Follow-ups
- Unchanged and still orchestrator-owned: the branch-removal of
  .github/workflows/recipe-measure.yaml and the staged copy
  tools/recipe-measure/workflow.yaml before the round's final
  gates.
- The round-1 entry below describes the block as it landed in
  6c43a5d; a pointer note marks what this entry superseded.
- Carried over, unchanged: the rest of the round-1 entry's
  follow-up list.

## 2026-12-16 — the unconditional paste made safe (should-6 review fixes)

**Status:** Landed  **Commits:** this change (round run_00mxpgwjl2_1d49fd1ff779, branch recipe-round)

(Superseded in part by the round-2 entry above, as landed: the
fixed `kind-ocp-recipe` prefix is now fresh per paste, the
kubeconfig is assigned and passed to kubectl explicitly instead of
exported, the assertion's answer is compared, and the two-test
release-install harness is one table-driven test with shims.)

### What
- The Quick start block now survives an unconditional paste into a
  shell that already holds kind-ocp state. It runs in a subshell
  with `set -euo pipefail` (the fence is now `bash`; the prose says
  bash or zsh), unsets the four KIND_OCP_* scope variables, writes
  its config to a `mktemp` path an EXIT trap removes, and runs
  under its own prefix `kind-ocp-recipe`. A failed step stops the
  paste — a `create` that never succeeded cannot reach `delete` —
  and pipefail makes a failed install fetch fail the paste with
  curl's own status instead of running a stale binary at the
  install path.
- Two tests pin the properties
  (tools/release/readme_quickstart_test.go), executing the
  extracted block under bash with the real install.sh serving a
  stub kind-ocp through the fixture release:
  - the happy paste spares the pre-existing kind-ocp.yaml
    byte-for-byte, leaves the working directory otherwise empty,
    runs create → kubeconfig → kubectl → verify → delete in order,
    every kind-ocp command resolves the isolated scope from the
    config the paste wrote (prefix kind-ocp-recipe, count 1,
    profile api-surface) and sees no KIND_OCP_* scope at all, the
    trap removes the throwaway config, the assertion runs with the
    paste's exported KUBECONFIG, and the outer shell's variables,
    KUBECONFIG, and errexit state are unchanged;
  - both failure legs (refused install fetch, failed create) stop
    the paste with the failing command's own status, run nothing
    after it, and still spare the sentinel and trap-clean the
    config.
- The Measured cost block now states the hosted runs built the
  binary instead of fetching a release through the install pipe,
  labels the `df -k` samples KiB (about 2.3 GiB, not 2.4 GB), and
  no longer claims docs/comparisons.md covers runner pricing: it
  links Comparisons for the pilot's full-profile aggregate and
  GitHub's billing docs for the public-free / private-metered
  rule. The previous entry's summary claimed the same coverage;
  its bullet is corrected in place.
- The CI install block is byte-identical; PLAN §7 is untouched.

### Why
The round's review returned two P1s on the landed recipe: the
pasted block truncated an existing kind-ocp.yaml and reached the
prefix-wide delete even after create, kubeconfig, and verify
failed — with the install pipe fetching the latest release
(v0.4.3), whose delete matches every exact-prefix cluster without
an ownership proof, and even HEAD deleting proven same-prefix
clusters. And both the README and this worklog claimed
docs/comparisons.md discusses public-vs-private runner pricing,
which the page never does.

### How
- Scope pinning rides the config file's `prefix` key — present in
  v0.4.3's File, verified against the tag before relying on it —
  plus the unset of KIND_OCP_CONFIG/PREFIX/COUNT/PROFILE inside
  the subshell. One unset line covers every command, including a
  later edit that drops a --config; per-command --prefix flags
  could be forgotten on one of four invocations.
- The subshell is what keeps every shell change local: options,
  variables, KUBECONFIG, and the unset itself, plus a leaked
  errexit cannot kill the user's interactive shell.
- The live run below exercised the real install pipe, so the
  released v0.4.3 is the binary the hardened recipe was proven
  on — the hosted runs and 3273efe both used branch builds.

### Testing / verification
- Live (Docker 28.1.1, darwin/arm64): the block extracted
  verbatim from the README, run in a directory holding a
  pre-existing kind-ocp.yaml, with the hostile environment
  exported (KIND_OCP_CONFIG=<sentinel>, KIND_OCP_PREFIX=kind-ocp,
  KIND_OCP_COUNT=8, KIND_OCP_PROFILE=full,
  KUBECONFIG=/pre-existing). The pipe installed v0.4.3; create
  built exactly one cluster, kind-ocp-recipe-1 (the inherited
  count and prefix did not apply); the assertion printed None;
  verify reported 4 PASS plus the cross-cluster SKIP, "all checks
  passed"; delete removed the cluster and cleared
  ~/.local/state/kind-ocp/kind-ocp-recipe; exit 0; zero
  containers before and after; the sentinel byte-identical; the
  outer shell's KUBECONFIG and variables unchanged.
- Test-the-test: both new tests were also run against the
  pre-hardening block (HEAD's block re-fenced as bash) — all three
  legs fail there: the happy paste exits 91 (ko leaked into the
  outer shell), the refused fetch exits 0 (no pipefail), the
  failed create exits 0 (no errexit; delete ran). The same tests
  pass on the hardened block.
- Gates (observed): `go test -count=1 ./...` green; `make lint`
  0 issues; `go test -count=1 ./tools/release/` green, including
  the new tests and the unchanged CI-example pins
  (TestReadmeCIInstallExampleFailsClosed, RunsThePin).

### Follow-ups
- Unchanged and still orchestrator-owned: the branch-removal of
  .github/workflows/recipe-measure.yaml and the staged copy
  tools/recipe-measure/workflow.yaml (byte-identical, a clean
  two-file deletion) before the round's final gates.
- The live paste replaced the dev-built kind-ocp at
  ~/.local/bin/kind-ocp with the released v0.4.3 (the old binary
  was backed up first) — the recipe's documented behavior; noted
  in case a later round expected the dev build there.
- Carried over, unchanged: the rest of the previous entry's
  follow-up list.

## 2026-12-16 — one copyable, low-cost recipe first, measured cold (should-6)

**Status:** Landed  **Commits:** recipe half 3273efe, measurements half this change (round run_00mxpgwjl2_1d49fd1ff779, branch recipe-round)

### What
- README Quick start leads with one paste-able block (3273efe): the
  kept install pipe, a two-layer `api-surface` profile
  (config-openshift + openshift-api-crds), the platformStatus
  assertion, `verify`, `delete`. The multi-cluster story moved below
  it ("More clusters, more layers").
- A "Measured cost" block follows the recipe's closing paragraph:
  five cold hosted runs with every value published, what the timer
  and the disk number cover, the 0-of-5 failure rate, the runner
  class, provenance, and links to docs/comparisons.md for the
  pilot's full-profile aggregate plus GitHub's billing docs for
  runner pricing — linked, not duplicated. (Pricing-link wording
  corrected by the review-fix entry above: the first draft claimed
  comparisons.md covers public-vs-private pricing, which it never
  does.)
- The recipe's profile is the smallest whose assertion reads the
  real pinned infrastructure CRD, and it passes must-3's plan-time
  validation: the create ran on every hosted leg, and 3273efe's
  negative probes refused at plan time with no state created.
- The measurements, taken by the workflow the orchestrator placed
  at .github/workflows/recipe-measure.yaml (push trigger and
  registration deviation: the Node note below). Run
  [49695191698](https://github.com/guzalv/kind-ocp/actions/runs/49695191698),
  binary built at 4502f41d2ee71766f5d4e2946adae81deb3f7ded, five
  matrix jobs, `fail-fast: false`:

  | leg | job id | create s | assertion | peak-disk-kb | job wall clock |
  |-----|----------------|---------:|-----------|-------------:|----------------|
  | 1 | 153078567175 | 41 | None | 2445340 | 1m58s |
  | 2 | 153078566864 | 46 | None | 2445936 | 1m48s |
  | 3 | 153078567388 | 49 | None | 2447536 | 2m7s |
  | 4 | 153078567260 | 45 | None | 2447404 | 1m48s |
  | 5 | 153078567297 | 49 | None | 2447648 | 1m54s |

- What each column covers:
  - create s — the `create` command alone, start to exit. Every leg
    was fully cold: fresh ephemeral runner, node image pulled not
    cached, no state root (the openshift-api-crds cache refetched,
    fromCache=false), setup-go cache disabled so even the binary
    build was cold. That build precedes the timer.
  - assertion — `kubectl get infrastructure cluster -o
    jsonpath='{.status.platformStatus.type}'`; the step fails on
    any other value.
  - peak-disk-kb — root-filesystem use above the runner's
    pre-create baseline (read after the build step, so build
    artifacts are excluded), sampled every 5 s (`df -k`, so the
    unit is 1-KiB blocks) from `create` through `verify`.
    `delete` is outside the window.
  - job wall clock — checkout and build included.
- Failure rate: 0 of 5 legs. Create, assertion, `verify`, and
  `delete` exited 0 on every leg; a failed leg would have published
  anyway (`fail-fast: false`).
- Runner class: GitHub-hosted `ubuntu-latest`, ImageOS ubuntu26,
  image 20261129.15.1, x86_64, one fresh runner per leg.
- PLAN §7 should-6 checked and collapsed to a pointer.

### Why
Review should-6: the README led with the full profile's story, so
the cheapest useful recipe — one cluster answering one real
OpenShift API assertion — was buried under it. The item also
demands the recipe's own honest measurements from hosted runs:
repeated cold-run times, failure rate, runner class, peak disk.

### How
- This is the round's third node attempt. The two dead attempts'
  drafts landed as 3273efe (recipe) and 26c5f43 (the item's
  measurements extension); the tree was clean at 4502f41 and every
  kept line re-verified against the current README.
- The recipe's assertion reads `status.platformStatus.type` off the
  Infrastructure singleton — the field OpenShift-detecting
  components (StackRox Sensor among them) read, and plain kind
  cannot answer.
- The workflow mirrors ci.yaml's posture: SHA-pinned actions,
  `contents: read`, no secrets, ephemeral runner, nothing uploaded
  (the state root holds cluster-admin kubeconfigs). A 5 s `df`
  sampler runs around the create-verify window; the binary builds
  from the pushed ref.
- Provenance honesty: the measured binary is the branch build at
  4502f41, not the released v0.4.0 — the README names the commit.

### Decisions & trade-offs
- Per-leg values live here; the README publishes every value too,
  with n stated in both. The worklog adds the job ids and wall
  clocks.
- The recipe block itself, install.sh, comparisons.md, and
  reference.md are untouched by the measurements half. The install
  block stays byte-identical and fail-closed.
- buildx: the README claims the recipe needs no buildx plugin. The
  hosted runs cannot prove that — the ubuntu26 image ships
  Docker-Buildx 0.39.1. The claim's evidence is the recipe's layer
  set: create's buildx gate fires only on layers carrying the
  ImageBuildingLayer marker (kindocp.go), and
  TestImageBuildingLayers pins that set to exactly monitoring,
  route-shim, scc-admission. Neither recipe layer is in it.

### Testing / verification
Every recipe-half claim, re-verified against the hosted logs:
- assertion prints `None` — `RECIPE_MEASURE assertion-output=None`
  on all five legs.
- `verify` all-PASS plus one SKIP, exit 0 — cluster-count PASS,
  nodes-ready PASS, layer:config-openshift PASS,
  layer:openshift-api-crds PASS, cross-cluster-nodeport SKIP ("no
  other verified cluster in this prefix"), "all checks passed", on
  all five legs.
- `delete` removes the cluster — "deleted kind-ocp-1" and "state
  cleared under /home/runner/.local/state/kind-ocp/kind-ocp" on all
  five legs, step exit 0.
- state-tree removal — the hosted line above, the tested delete
  semantics (TestDeleteProvesOwnership and the pinned tree tests),
  and 3273efe's local run (its commit message records the create
  through delete verified on the branch binary).
- Every published number was extracted from the raw job logs by
  this node (the `RECIPE_MEASURE` lines, five legs) and matches the
  scope summary: create 41/46/49/45/49, assertion None ×5, disk
  2445340/2445936/2447536/2447404/2447648.
- Gates (observed): `go test -count=1 ./...` green; `make lint`
  0 issues; `go test -count=1 ./tools/release/` green — the
  measurements block adds no sh block, so the install pins are
  untouched.

### Follow-ups
- Reproduction: `workflow_dispatch` against recipe-round is
  registered now (the placement run registered it). The workflow's
  removal from the branch — and the staged copy
  tools/recipe-measure/workflow.yaml — stays with the orchestrator.
- Remaining unchecked in PLAN §7: should-10 and the P0-2 per-layer
  image-override increment, both other rounds'.
- Carried over, unchanged: the 0640-seeded "group-writable kubeconfig"
  subtest name; weight-0 primary reporting before the alternates
  error; the integration cleanup swallow
  (test/integration/route_shim_test.go:125,705); security's
  future-refusal candidates (spec.httpHeaders.actions, spec.path);
  the CLI failure-hint printing `--config ''` verbatim.

## 2026-12-15 — stackrox test portability + developer-machine limits (should-10)

**Status:** Landed  **Commits:** this change (round run_00mxp586nf_3c9920adb798, branch portab-round)

### What
- `internal/verify/stackrox` gets a TestMain wired to `testscratch.Main`
  (new main_test.go, mirroring internal/state/main_test.go). Production
  permission checks unchanged.
- testscratch's doc list now names all ten TestMain callers, and the
  "walk state trees" framing is dropped for "scratch under
  t.TempDir()" — examples/strimzi and examples/strimzi/proof were
  already unlisted callers, and they scratch kubeconfigs, not state
  trees.
- reference.md's Scope and limitations states the developer-machine
  limits: the four-binary release matrix, the three linux/amd64
  single-arch pins, and the profile-to-emulation mapping (full and any
  custom profile selecting `service-ca` or `machine-config` emulates on
  arm64; minimal and selections without them run natively).

### Why
Review should-10: the stackrox verify package resolves the example's
state root through fscheck.ResolveDir, so a cold machine (umask 0002, a
user-owned group-writable non-sticky TMPDIR) failed its hermetic suite —
it was the one fscheck-resolving package without a TestMain. And
reference.md said nothing about arm64, though the release ships arm64
binaries and those two layers' defaults are amd64-only.

### How
- main_test.go is the standing pattern verbatim; no new testscratch
  behavior.
- Every claim in the limits statement was re-verified live at write
  time by anonymous registry reads, not sourced from the pins' stale
  "natively on amd64 (this machine…)" parentheticals: kindest/node@
  sha256:099e0493… and operator-framework/olm@sha256:4404… are manifest
  lists carrying linux/amd64 and linux/arm64; scos-content@
  sha256:e830d67b…, scos-content@sha256:8726f93d…, and brancz/
  kube-rbac-proxy@sha256:bb7c6fbf… are single-arch linux/amd64
  manifests (config blobs read: os linux, architecture amd64). The
  arm64 payload gap is the design record's fact
  (docs/design/released-payload-pins.md).

### Decisions & trade-offs
- The doc list is completed, not appended — an incomplete list invites
  the next package to copy it.
- OLM's configmap-registry pin (sha256:c59709ea…, also amd64-only) is
  recorded in the statement as never running (nothing shipped uses
  ConfigMap-based CatalogSources), keeping the "multi-arch except two
  layers" claim honest.
- internal/verify/compliance and internal/centralapi get no TestMain:
  their credential tests check the file only (CheckPrivateFile), no
  ancestor walk, and both suites pass under the hostile environment —
  verified, not assumed.

### Testing / verification
- Failure reproduced before the fix: umask 0002, TMPDIR and GOTMPDIR
  pointed at a user-owned 0775 non-sticky directory, `go test -count=1
  ./internal/verify/stackrox/` failed the three admin-password tests
  (values_test.go:78, :101, :125), each "unsafe ancestor directory …
  group-writable (mode 0775)". The same run passes with the fix.
- `go test -count=1 ./...` green under a normal umask (exit 0, 44
  packages). `make lint` clean (0 issues).

### Follow-ups
- The pins' stale "natively on amd64 (this machine…)" parentheticals
  (internal/layers/serviceca/pins.go, internal/layers/machineconfig/
  pins.go) predate this round and are left alone here.

## 2026-12-15 — atomic record.json writes (should-8)

**Status:** Landed  **Commits:** this change (round run_00mxoqyeex_30b19b5db2cb, branch review-findings-fixes)

### What
- `WriteRecord` stages the record in an exclusively created temp file
  (0600) inside the record's own directory and renames it over
  record.json — the SetExpectedClusters pattern: a reader sees the
  previous complete record or the new one, never partial JSON. The
  CheckWriteTarget preflight and its refusal semantics are unchanged;
  a failed write leaves the previous record intact and no temp file
  behind.
- Folded from the should-7 gates (no new increments opened): the
  stale `DefaultVersion` comment (P2) now states the digest rule
  should-7 enforces; check-pins' bump-guidance parenthetical (P3)
  likewise; install.sh refuses an explicitly empty `--bin-dir` (P3,
  security's new finding — the same explicitly-empty class as
  `--version`).

### Why
Review should-8: WriteRecord wrote record.json with a plain
os.WriteFile, so a crash mid-write left partial JSON — a record every
reader must then treat as corrupt, for a file create rewrites twice
per run.

### How
- WriteRecord mirrors SetExpectedClusters line for line: CreateTemp in
  dir, unconditional deferred remove, write, close, rename. The rename
  never crosses a filesystem; the final file carries the temp's 0600
  (an existing record previously kept its old mode — 0400 and 0600
  both passed the preflight; 0600 is the policy mode).
- The mid-write failure probe (state_linux_test.go) lowers RLIMIT_FSIZE
  to 8 bytes: the empty temp file is created, the record's bytes fail
  mid-write, and only the deferred remove can clean up. Verified
  empirically first: the write fails EFBIG and the Go runtime swallows
  SIGXFSZ (the process stays alive).

### Decisions & trade-offs
- The rlimit probe is Linux-only: it needs a deterministic mid-write
  failure, and RLIMIT_FSIZE gives it on Linux, while darwin's
  Setrlimit restore semantics can clobber the hard limit for the rest
  of the process. The other two probes run everywhere.
- No failure-injection seam for the rename step: within one directory,
  create and rename need identical permissions, so no black-box test
  can split them; the rlimit probe covers the write/close/rename paths
  that share the deferred remove.

### Testing / verification
- internal/state: `TestWriteRecordFailedWritePreservesRecord` (a 0500
  cluster directory injected after the preflight — the previous record
  intact and readable, no staging file, the tree still removable),
  `TestWriteRecordReplacesTheRecordAtomically` (SameFile identity
  changes, 0600 mode, complete content, no staging file),
  `TestWriteRecordMidWriteFailureLeavesNoStagingFile` (the rlimit
  probe — previous record intact, no staging file).
- Gates (observed, umask 022): `go test -count=1 ./...` green (exit 0,
  no FAIL); `make lint` 0 issues; `go vet -tags integration
  ./test/integration/...` clean; TestDeleteProvesOwnership (13
  subtests) and TestCreateEagerValidation pass unmodified.
- tools/release: `TestInstallScriptEmptyBinDirRefused` pins the new
  refusal (names the flag, fetches nothing, creates nothing — the
  run's HOME untouched).
- Live daemon (Docker, umask 022): `go test -tags integration
  -count=1 -run TestCreateDeleteLifecycleMinimal` PASS (75 s) —
  create writes the PENDING record, the rewrite lands COMPLETE, reuse
  reads it, delete proves ownership through it. The suite reclaimed my
  container; the parallel round's container untouched.

### Follow-ups
- Remaining unchecked in PLAN §7, in resume order: should-10, should-6.
- Carried over, unchanged: the 0640-seeded "group-writable kubeconfig"
  subtest name; weight-0 primary reporting before the alternates
  error; the integration cleanup swallow
  (test/integration/route_shim_test.go:125,705); security's
  future-refusal candidates (spec.httpHeaders.actions, spec.path); the
  CLI failure-hint printing `--config ''` verbatim.

## 2026-12-15 — reproducible explicitly-selected inputs (should-7)

**Status:** Landed  **Commits:** this change (round run_00mxoqyeex_30b19b5db2cb, branch review-findings-fixes)

### What
- `install.sh` refuses an explicitly empty `--version` value — an
  unquoted empty variable, a failed substitution — instead of
  silently resolving the newest release; an absent flag still
  resolves latest.
- The olm layer's version override is reproducible: two new settings,
  `crdManifestsDigest` and `olmManifestsDigest`, carry the reviewed
  sha256 digests of the release's two manifest files. A non-default
  version without both digests is refused with the remedy (the keys,
  the files they name, or dropping the override); a malformed digest
  (not 64 lowercase hex) is refused; digest settings beside the
  default version are refused too — that release keeps the compiled,
  reviewed table.
- Every fetched OLM manifest is digest-verified, whatever the
  version: `fetchRelease` verifies against the settings' effective
  table before anything is decoded or applied. The old "an overridden
  version is trusted as pinned" skip is gone.

### Why
Review should-7: explicitly selected inputs must be reproducible.
install.sh `--version ''` resolved latest (something the caller did
not ask for), and an OLM version override applied unverified bytes
with cluster-admin credentials — GitHub release assets are mutable
under a tag, and these manifests are exactly those bytes.

### How
- install.sh: the `--version` case rejects an empty `$2` before
  assigning; no separate "was set" flag needed.
- olm: `settings.validateDigests` (plan-time, pure — no fetch, no
  hashing; the bytes are compared only when fetched at apply time)
  runs inside `decodeSettings`, so must-3's plan-time validation
  covers it for free; `settings.manifestDigests` picks the effective
  table; `fetchRelease` takes the settings instead of a bare version;
  `verifyReviewedDigest` lost its version skip and keeps its
  missing-entry fail-closed.

### Decisions & trade-offs
- Digests are only valid with a non-default version: an ignored
  setting is never the answer (must-3's rule), and the default
  release already has the compiled review.
- Bare hex digests, the shape the compiled table stores and
  `sha256sum` prints — not `sha256:`-prefixed strings; the refusal
  names the shape.
- The override digests are the consumer's trust decision, like the
  image overrides: nothing re-reviews what they point at; the failure
  mode is loud (a mismatch refuses before any apply).

### Testing / verification
- tools/release: `TestInstallScriptEmptyVersionRefused` (the refusal
  names the flag, fetches nothing, installs nothing;
  absent-flag-still-resolves-latest stays pinned by the existing
  platform-mapping test). `go test ./tools/release/` green after the
  edit; the README install block is untouched.
- olm unit: decode subtests (override without digests, one digest
  only, malformed hex, digests beside the default — all refused; a
  valid override decodes); fetch subtests (an override is verified
  against its digests — correct digests decode, a wrong digest fails
  closed at the first file; the default-path and retry subtests
  re-based on the settings signature);
  `TestVerifyReviewedDigest`'s "trusted as pinned" subtest replaced
  by "a non-default version verifies against the table it is given";
  `TestApplyRejectsBadSettingsBeforeAnyWork` gains the
  override-without-digests refusal at both Apply and Verify.
- kindocp: `TestCreateEagerValidation` gains three subtests —
  override without digests and digests beside the default both fail
  create with zero provisioner calls and no state tree
  (`assertNothingStarted`); a valid override plans (the
  false-rejection guard).
- Gates (observed, umask 022): `go test -count=1 ./...` green (44
  packages); `make lint` 0 issues; `go vet -tags integration
  ./test/integration/...` clean.
- CLI proof (real binary, umask 022): both refusal configs exit 1
  with the remedy text and leave no state tree; a valid override
  plans and proceeds to provisioning (killed at 20 s; the killed run
  left no container — `delete --recover` cleared its state; the
  daemon's only container was the parallel round's, untouched).
- Live daemon (Docker, umask 022): `go test -tags integration
  -count=1 -run TestCreateWithOLMLayer` PASS (63 s) — the default
  path through the refactored `fetchRelease` creates, verifies, and
  reconciles, and the suite's settings-flow step refuses
  `version: latest` through the real create path. That step's stale
  apply-time comment corrected (the refusal has been plan-time since
  must-3); its assertion is unchanged.

### Follow-ups
- Remaining unchecked in PLAN §7, in resume order: should-8,
  should-10, should-6.
- Carried over, unchanged: the 0640-seeded "group-writable kubeconfig"
  subtest name; weight-0 primary reporting before the alternates
  error; the integration cleanup swallow
  (test/integration/route_shim_test.go:125,705); security's
  future-refusal candidates (spec.httpHeaders.actions, spec.path);
  the CLI failure-hint printing `--config ''` verbatim.

## 2026-12-15 — validate the requested feature set before provisioning (must-3)

**Status:** Landed  **Commits:** this change (round run_00mxoqyeex_30b19b5db2cb, branch review-findings-fixes)

### What
- `planClusters` rejects, before any provisioner call and before any
  state exists: (1) `layers:` sections naming no registered layer —
  the error lists every registered layer, so `layers.scc-admisson` is
  a fixable typo, not a silently ignored key; (2) invalid or unknown
  settings of *selected* layers, decoded strictly with the layer's
  defaults pre-filled; (3) compositions missing a prerequisite — the
  error names the cluster, the profile, the layer, and the missing
  layer, and states that kind-ocp never adds it.
- Two optional Layer capabilities in the layers package, mirroring
  `ImageBuildingLayer`: `SettingsValidatingLayer` (plan-time section
  validation through each layer's own Apply-time decode — one decode
  path, no duplication) and `PrerequisiteLayer` (the layers Apply
  assumes).
- The four settings-less layers that had no validator
  (config-openshift, node-labels, openshift-api-crds,
  platform-objects) implement a rejecting `ValidateSettings` — any
  key under their section is an error, generalizing the one
  monitoring (the fifth settings-less layer) already carried.
- Prerequisites declared, each edge traced to builtin.go's documented
  rationale: platform-objects, route-shim, service-ca, machine-config
  → openshift-api-crds; service-ca → scc-admission; machine-config →
  node-labels and service-ca; monitoring → olm.
- docs/reference.md's create-validation paragraph updated (plan-time
  decode, the prerequisite list).
- PLAN §7 reordered to the resume order (should-7, should-8,
  should-10, should-6 after this item).

### Why
Review must-3: unknown sections and invalid settings were silently
ignored or failed only after the cluster existed; a composition
missing a prerequisite failed mid-apply with a half-built cluster.

### How
- `validatePlanLayers` builds the Env Apply decodes from (Settings +
  LayerNames — scc-admission's decode is composition-dependent) and
  runs each selected layer's `ValidateSettings`; unselected layers'
  settings stay apply-time, per the round's non-goal.
- Each settings-bearing layer's `ValidateSettings` is its existing
  `decodeSettings` verbatim.

### Decisions & trade-offs
- **olm→node-labels is NOT a prerequisite** — the review asked to
  verify it, and the repo refutes it: the olm-only and OLM+monitoring
  integration profiles prove live that OLM schedules without the
  master label, and monitoring's proof instance pins kind's own
  control-plane label. Declaring it would have broken two passing
  integration tests. builtin.go's ordering note corrected; a unit
  subtest pins `[olm]` as a valid composition.
- machine-config's three edges kept: machineconfig_test.go states
  them as the reason full converges ("the CRD prerequisites ride the
  openshift-api-crds layer's table, the master label rides
  node-labels, and the operand pods' serving-cert secrets ride the
  service-ca layer's signer").
- "scc-admission" spelled literally in serviceca's Prerequisites
  (import cycle: scc-admission imports service-ca for its operand
  namespace).
- Layers without `SettingsValidatingLayer` keep their sections
  apply-time — the public embedding API's contract (an out-of-tree
  layer self-serves through `Env.DecodeSettings`,
  TestPublicAPILayerSettings). A first cut fail-closed on any
  settings-less layer's section and broke that contract; replaced
  with explicit rejecting validators on the four in-tree layers.

### Testing / verification
- `TestCreateEagerValidation` gains: unknown layers section (names
  the section and the registered layers); unknown setting key of a
  selected layer; invalid setting value (machine-config floating
  tag); settings-less layer with a section; null section of a
  settings-less layer accepted; missing prerequisite (monitoring
  without olm); olm plans without node-labels. Every failing subtest
  asserts zero provisioner calls and no state tree.
- `TestPlanFullProfileValidates`: the full profile — every builtin
  layer with prerequisites present — plans with realistic route-shim
  and scc-admission sections; guards the declared edges against
  typo'd names and false rejections.
- Gates (observed, umask 022): `go build ./...` clean; `go test
  -count=1 ./...` green including test/publicapi; `make lint`
  0 issues.
- CLI proof (real binary, umask 022, no Docker — plan refusals
  precede all daemon work; the parallel round's cluster untouched):
  bad-section → `layers section "scc-admisson" matches no registered
  layer (registered: …)`; bad-prereq → `profile "mo" selects layer
  "monitoring", which requires layer "olm" — add "olm" to the
  profile; kind-ocp never adds a layer you did not select`;
  bad-key → `field channel not found in type olm.settings`. No state
  directory created in any case.

### Follow-ups
- Remaining unchecked in PLAN §7, in resume order: should-7,
  should-8, should-10, should-6.
- Carried over, unchanged: the 0640-seeded "group-writable kubeconfig"
  subtest name; weight-0 primary reporting before the alternates
  error; the integration cleanup swallow
  (test/integration/route_shim_test.go:125,705); security's
  future-refusal candidates (spec.httpHeaders.actions, spec.path).
- Integration profiles were hand-audited against the declared edges
  (all pass plan-time); the tester's live gate exercises provisioning.

## 2026-12-15 — refuse what the shim cannot provide (must-2)

**Status:** Landed  **Commits:** this change (round run_00mxoqyeex_30b19b5db2cb, branch review-findings-fixes)

### What
- A Route with non-empty `spec.alternateBackends` is refused at the
  decision core, as a face refusal: `Admitted=False`, reason
  `UnsupportedAlternateBackends`, message naming the field, the
  behavior the NodePort cannot provide (splitting traffic between
  backends by weight is router behavior), and the way out (remove the
  field). No weighted routing implemented.
- Because the refusal is on the Route's face, the loop resolves it
  before any read: a standing exposure is revoked without the backend
  or domain reads, the same invariant every face refusal holds.
- The same commit pins the five must-1 P3 scenarios as
  `TestDeleteProvesOwnership` subtests (recorded under must-1's
  Testing section below).
- Boundary notes where a new reader meets them: README (before the
  quick start) and docs/reference.md#scope-and-limitations now state
  that UID injection is not SCC enforcement, a NodePort is not an
  OpenShift router (alternateBackends refused), and a rendered
  MachineConfig is never a remediated node.

### Why
Review must-2: the shim admitted a weighted Route as primary-only,
so `verify` could pass while the Route's canary split silently
dropped the alternate backends' traffic. Refusing names the
distinction instead.

### How
- `route.Spec` gains `AlternateBackends []routeBackendRef`; `To` and
  the new field share the `routeBackendRef` type (same kind/name/
  weight shape, same pointer-weight semantics). The entries are
  decoded only to count them — nothing else is ever resolved or
  fetched.
- `routeOnlyRefusal` refuses a non-empty list; an explicitly empty
  list is admitted (the API's "no alternates").

### Decisions & trade-offs
- Presence-based refusal, not weight-based: an unweighted alternate
  still splits (the CRD defaults every weight to 100), so any entry
  refuses; reading the weights would suggest a weighted split the
  shim will never implement.
- A face refusal (`routeOnlyRefusal`) over a backend-level check: no
  cluster input can change the verdict, so revocation never waits on
  a read that could fail.

### Testing / verification
- Decision level: `TestDecide` gains the 50/50 refusal, the
  unweighted-alternate refusal, and the explicitly-empty admission;
  `TestRouteOnlyRefusal` pins the face-refusal boundary both ways;
  `TestAlternateBackendsRefusalNamesTheCause` pins the message.
- Reconcile level: `TestLoopAlternateBackendsRouteIsNeverAdmitted`
  (50/50 Route: no Service created, no POST on the wire,
  Admitted=False naming the field) and
  `TestLoopAlternateBackendsRefusalRemovesTheOwnedNodePort` (an
  admitted Route edited to split loses its exposure).
- `TestDeleteProvesOwnership` grows the five pinned must-1 subtests
  (13 total).
- Unit (`go test -count=1 ./...`, umask 022) green; `make lint`
  clean; `go test ./tools/release/` green after the README edit (the
  install block's fail-closed pins are untouched).
- Live daemon exercise (`go test -tags integration -count=1 -run
  TestCreateWithRouteShimLayer`, umask 022, Docker 29.1.3): PASS
  (117 s). The rebuilt controller admits the primary-only probe
  Route (no regression) and refuses the live 50/50 Route — an
  `alternateBackends` entry pointing at a Service that never exists,
  proving the refusal needs no read — with `Admitted=False`, reason
  `UnsupportedAlternateBackends`, and no owned Service left behind.
  Observation for the test-hygiene backlog: the test's cleanup
  delete (`_, _ = client.Delete(...Recover)`) failed silently after
  the pass and left the cluster on the daemon; reclaimed by hand
  (`docker rm -f` + `docker network rm kind`) — the swallow pattern
  predates this round and the delete path is untouched by it.

### Follow-ups
- The remaining five roadmap items (must-3, should-8, should-10,
  should-7, should-6) are unchecked in PLAN §7 with their acceptance
  criteria.
- Test hygiene: the integration suite's post-test cleanup deletes
  swallow their errors (`_, _ =`), so a passing run can leave its
  cluster on the daemon (observed with this round's live run);
  failing loudly — or asserting a clean daemon after cleanup — is a
  small follow-up outside this round's scope.

## 2026-12-15 — delete proves ownership before removing anything (must-1)

**Status:** Landed  **Commits:** this change (round run_00mxoo3ykg_f4a6bd556014, branch review-findings-fixes)

### What
- `kindocp.Delete` is proof-required: a live `<prefix>-<n>` cluster is
  deleted only when its state record exists and
  `record.InstanceID` equals the live kube-system UID, read through the
  state-tree kubeconfig. Every matching cluster is proven before
  anything is deleted — the run is all-or-nothing.
- Refusals (each wrapping the new `kindocp.ErrUnproven`): no record,
  unbound record with a live cluster, unreadable identity, instance
  mismatch. A refusal deletes nothing and leaves the state tree in
  place, naming the recovery path.
- `DeleteOptions{Recover: true}` (CLI: `delete --recover`) removes
  every generated-shape cluster without the proof; the boundary,
  pinned-tree, and exact-shape rules all still hold. The CLI prints
  the pasteable `--recover` command on a refusal.
- Create's refusals whose remedy a plain delete can no longer deliver
  (unmanaged cluster, unbound record, different instance) name
  `--recover`.

### Why
Review must-1: delete removed `p-1` with no ownership record (reproduced
through the fake provider), so a developer who switched Docker contexts
could erase another context's clusters and state. create already refused
to adopt foreign clusters; delete held no such proof.

### How
- `internal/state`: two read-only, tree-pinned accessors on `Removal` —
  `Record` and `CheckKubeconfig` — so the proof pass reads only, never
  creates state (the captured-root path stays delete-pass-only).
- `kindocp`: `Delete(ctx, opts ...DeleteOptions)` — variadic, so the
  public API stays source-compatible for existing callers; candidates
  are sorted so the first-refusal message is deterministic.
- `internal/cli/delete.go`: `--recover` flag; on `ErrUnproven` prints
  `kind-ocp delete --recover <scoped flags>` (the `--config ''` pin
  included, `scopeFlags` reused).
- Integration suite: cleanups registered before create now use
  `Recover` (they exist to reclaim clusters a failed create left
  unbound — exactly what plain delete now refuses); success-path
  delete assertions stay plain and keep proving normal delete. The
  replacement-hazard tests assert the new refusals before recovering.
- Docs: PLAN §3.4, the Delete doc comment, troubleshooting.md's
  Recovery paths.

### Decisions & trade-offs
- All-or-nothing per run (PO decision at scoping): one unproven
  candidate aborts, never a partial delete.
- Proof is the record-vs-live UID comparison through the state-tree
  kubeconfig (PO decision): two same-named clusters on two daemons
  both reachable from one host can still fool it — the kubeconfig
  answers for the recorded cluster, not necessarily the listed one.
  Accepted at scoping; the wrong-context cases the review described
  (other daemon unreachable or empty) refuse correctly.
- Records whose clusters are gone still ride along with a successful
  delete's tree removal, per the scoping decision — including the
  wrong-context case where the other daemon lists nothing: records
  are then removed without any cluster being touched. Distinguishing
  that from out-of-band removal is not possible from one host.
- The variadic options shape over a breaking signature change: ~45
  call sites (integration suite, publicapi) keep compiling, and the
  safe default propagates to all of them.

### Testing / verification
- Unit (`go test -count=1 ./...`, umask 022): green, including new
  `TestDeleteProvesOwnership` (8 subtests: proven deletes, no-record,
  foreign same-named, unreadable identity, all-or-nothing,
  unbound-yields-to-recover, bound leftovers, absent-cluster records)
  and the extended pinned tests (TestCreateReadinessTimeoutKeepsCluster,
  TestDeleteExactGeneratedShapeOnly, the mid-delete refusal series,
  the CLI cleanup-command test now pasting through the refusal to the
  printed --recover command).
- The 2026-12-15 review's five non-blocking P3 scenarios, verified by
  the tester only with throwaway repros, are pinned as five more
  `TestDeleteProvesOwnership` subtests (added with the must-2
  commit): recover keeps the exact-shape filter with foreign names
  present (p-01/p-1a/p-dev-1/px-1 survive in recover mode too); proof
  is identity, not node-readiness (a NotReady node with the matching
  UID still deletes); recover still refuses a group-writable
  kubeconfig with the 0600 remedy; a bound PENDING record with a
  matching live instance deletes via plain delete (only the unbound
  shape needs --recover); the no-record refusal leaves no state
  created.
- The umask 0002 stackrox failures (should-10) reproduce exactly as
  the review described, with and without this change — that package
  is untouched; its fix is the should-10 increment.
- `make lint` clean; `go vet -tags integration ./test/integration/...`
  clean.
- Live daemon exercise (`go test -tags integration -count=1`, umask 022,
  Docker 29.1.3): `TestCreateDeleteLifecycleMinimal` (the foreign state
  root's plain delete refused with ErrUnproven and the owning root's
  delete still removed the cluster),
  `TestSameNameReplacementRejected` and
  `TestInterruptedCreateReplacementRejected` (plain deletes through the
  foreign/unbound roots refused; the `--recover` runs removed the
  clusters) — all three PASS (229 s for the set); `docker ps -aq`
  empty afterward (cleanups reclaimed everything).

### Follow-ups
- The remaining six roadmap items (must-2, must-3, should-8, should-10,
  should-7, should-6) are unchecked in PLAN §7 with their acceptance
  criteria. must-2 has since landed (above).

### Orchestrator note — measurement workflow placed (2026-12-16)
The pending `.github write blocked` question is answered with option 2
(the check-pins/cidiag precedent): the orchestrator placed the staged
file unchanged at `.github/workflows/recipe-measure.yaml` on
recipe-round. Dispatch the workflow against recipe-round, record the
five cold-run measurements (cold-create-seconds, peak-disk-kb,
assertion output) in this worklog, and leave the branch-removal step
to the orchestrator. Do not write `.github` from the node session.

### Node note — dispatch 404s until the workflow has run once (2026-12-16)
The dispatch the note prescribes is impossible as placed:
`workflow_dispatch` against recipe-round answers 404 (path, name,
and CLI all tried), because GitHub registers a dispatch-only
workflow only after it has run at least once and the file exists on
no default branch. The cited precedents do not carry over: ci.yaml
dispatched against cidiag-round works because main registers ci.yaml,
and repro-stackrox dispatched against ci-investigation only after its
push-triggered runs had registered it. Remedy, staged in
`tools/recipe-measure/workflow.yaml` and moved into
`.github/workflows/recipe-measure.yaml` by the orchestrator: the
placed copy gains a push trigger scoped to
`branches: [recipe-round]` and
`paths: [.github/workflows/recipe-measure.yaml]`, so the placement
commit itself registers the workflow and fires the five cold runs —
one deviation from the brief's "workflow_dispatch only", which stays
for post-registration retries. The trigger fires on exactly that one
commit; every later push to the branch changes other files. The
posture is unchanged: SHA-pinned actions, `contents: read`, no
secrets, ephemeral runner, nothing uploaded.
## 2026-12-16 — should-8 follow-up: the RLIMIT probe poisons the testlog

The first hosted run of the landed tree (nightly 49682070538) failed
`internal/state` in lint+unit with `testing: can't write .../testlog.txt:
file too large` printed after `PASS` — every test green, the package red.
Root cause (reproduced 3/3, each verdict confirmed by an independent
subagent): under plain `go test` the testing framework collects a
per-open/getenv log via `-test.testlogfile`, and
`TestWriteRecordMidWriteFailureLeavesNoStagingFile` lowers the
process-wide `RLIMIT_FSIZE` to 8 bytes — every testlog write in that
window returns EFBIG and fails the package. `-count=1` (no testlog) is
why local runs and the gates never caught it; the same failure then
surfaced on the cidiag PR once it merged main in (run 49737122628).

Fix: the probe now runs in a subprocess — the parent re-execs the test
binary with a guard env var and without the framework's testlog flag, so
the lowered limit poisons nothing but the child; child failures surface
through `CombinedOutput`. Repro chain verified: `go clean -testcache &&
go test ./internal/state/` now passes where it failed deterministically
before the fix, and a deliberately broken probe fails the parent with
the child's detail.
