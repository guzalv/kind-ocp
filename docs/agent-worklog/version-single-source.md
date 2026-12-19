# Single-source the repository version (VERSION file)

## 2026-12-18 — Review rework: published-ref examples, direct operative paths (draft PR #39)

**Status:** Landed on the round branch — review's P1 and simplicity orders applied; docs and gate plumbing only, no action, lib.sh, VERSION, or check-pins change.  **Commits:** this commit on `version-single-source`. Draft PR: https://github.com/stackrox/kind-ocp/pull/39

### What
- docs/github-actions.md: the four copyable `uses:` refs (create, delete, start-load-balancer, stop-load-balancer) move from the unpublished `v0.6.0` to the published `v0.5.1`; `kind_ocp_version` stays omitted. The inline comment, the tested-pair paragraph, and the pre-file caveat state both resolution mechanisms: the pinned v0.5.1 ref decides through its manifest's static `kind_ocp_version` default (`v0.5.1`), a published ref whose tree bundles the VERSION file resolves its own file, and the explicit input overrides either. The caveat's parenthetical becomes "every release tag through v0.5.1" (was "before v0.6.0").
- docs/maintenance.md: step 2's citation places each pointer next to what it names — "does not land on main (step 6) until the release is published (step 5)" (review's non-blocking item; the conciseness gate's suggested phrasing).
- tools/local-gate.sh: `action_yml_dir` and `action_lib_path` are gone. Their seven call sites use `$OPERATIVE_ACTIONS/$action/action.yml` and `$OPERATIVE_ACTIONS/lib.sh` directly — every resolved path, refusal, and pass string is unchanged. check_step's `lib` local goes with its one use. The shared runtime resolver, the Go reader, and the test-only VERSION path override stay, as review ordered.

### Why
Review P1: `@v0.6.0` returned 404 — the tag does not exist — so the example was not runnable, and its inline warning said so instead of fixing it. The published v0.5.1 create and delete manifests carry `kind_ocp_version` `default: 'v0.5.1'` (verified from the tag this session), so the omitted input resolves through that static default — disproving the "permanent refusal" claim this file's runtime-default entry recorded: that claim assumed the new resolver runs on the old tree, but a tree predating the VERSION file never reaches it. The simplicity order: both helpers returned the same value for every argument, and the dispatch's unknown-action die branch was dead code — every caller passes a fixed literal.

### How
Refs and prose only in the docs; advancing the refs to a VERSION-bundling tag belongs to the release round. In local-gate.sh the two functions and their comments are deleted and the call sites inline the constants.

### Decisions & trade-offs
- A runnable example on the newest published tag beats a forward-looking one on an unpublished tag; the release round advances all four refs together.
- The disproven claim is corrected here, not rewritten in place — entries are the dated record of what each change set held.
- The unknown-action die branch is dropped rather than kept inline: a wrong name now fails at the yq read of the nonexistent action.yml, same effect.

### Testing / verification
- `tools/local-gate.sh yaml`: ALL PASS, 10 PASS lines. One run hit the documented GitHub API 403 quota transient (repeated live check-pins and yaml runs spent the unauthenticated hourly budget; `api.github.com/rate_limit` core remaining 0); it passed unchanged after the window reset.
- `tools/local-gate.sh smoke`: ALL PASS — run_step's inlined ACTION_LIB/ACTION_VERSION_FILE exports resolve the operative lib.sh; the empty-`kind_ocp_version` install probes resolve the fixture VERSION file through both branches.
- `make lint`: 0 issues (golangci-lint v2.15.0, the CI pin — the two staticcheck fixes hold). `make build test`: ok, 47 packages.
- `go test -count=1 ./tools/check-pins/`: ok. Live `make check-pins`: exit 0 — "pinned: VERSION v0.5.1", 29 entries, 0 missing, 0 not-anonymously-pullable, all 25 pinned digests current.
- No `.github` path written; the actions, lib.sh, VERSION, and check-pins are untouched — their diffs vs bce379a stay zero.

### Follow-ups
- The release round advances the four example refs to the tag that bundles the VERSION file and re-checks the caveat's parenthetical if that tag is not v0.6.0.
- PR #39 stays draft; this round never marks it ready, merges, or tags.
- The .github placement handoff from the conciseness cuts stands (lib.sh history clause, delete action.yml double pointer).

## 2026-12-18 — Conciseness cuts: one standing home per fact (draft PR #39)

**Status:** Landed on the round branch — docs and gate comments only; no behavior, gate scenario, or action change.  **Commits:** this commit on `version-single-source`. Draft PR: https://github.com/stackrox/kind-ocp/pull/39

### What
- docs/design/consumer-github-actions.md: the `kind_ocp_version` bullet keeps the design decisions — no YAML default, run-time resolution, the ACTION_VERSION_FILE mapping discipline, refuse-never-fallback with the install.sh empty-`--version` note — and points at the canonical homes for the rest: `ko_resolve_version` in `.github/actions/lib.sh` (accepted shape, guards, byte-wise checks), `readVersionFile` in `tools/check-pins/actionpins.go` (reader parity), maintenance.md "Cutting a release" (release ordering).
- docs/PLAN.md: the checked item keeps its objective-level description and the worklog pointer; the five increment retellings and the round-coordination sentence are gone (this file is their designated home).
- tools/local-gate.sh: comments only. The 8c block keeps the scenario contract and the payload note, dropping the lib.sh-mechanics retelling; the operative-tree comment drops the two provenance parentheticals ("the MOVE.md handoff", "this round's placement vehicle"). No scenario, refusal, pass, or die string changed.
- docs/github-actions.md: the self-test paragraph points at maintenance.md "Cutting a release" for the release ordering instead of restating it.
- docs/maintenance.md: step 6's "The release published first" cites (step 5), the publish step — the conciseness gate flagged the citation for verification, and the list's own numbering settles it.

### Why
The conciseness gate's P1: the round's rationale chains were retold at full length across standing homes, against docs/README.md's "Link, don't restate" rule — lib.sh's byte-wise mechanics near-verbatim in the design record and the gate's comments, maintenance.md's publish-before-land ordering restated in two other docs, review-round provenance and round coordination in PLAN.md. Round history lives here; the standing docs keep standing decisions plus pointers.

### How
Text deletions and pointer rewrites only. Each kept fact retains exactly one standing home: the byte-wise contract in lib.sh's resolver comment, the publish-before-land ordering in maintenance.md, the reader parity in actionpins.go, round history in this worklog.

### Decisions & trade-offs
- PLAN.md's increment lines are removed whole, not stubbed: a bare "- [x] Increment N" carries nothing forward, and the decomposition is recorded here.
- maintenance.md's other step citation — step 2's "until the release is published (step 6)" — is left as is: it cites the bump's landing step, which step 6 is; only the flagged citation changed.
- The gate comment cuts stop at the named P1 lines; the per-probe one-liners (NUL, extra-line, CR, trailing-LF override) stay as placed.

### Testing / verification
- `make lint`: 0 issues (golangci-lint v2.15.0, the CI pin) — the two staticcheck fixes hold.
- `make build test`: exit 0, 47 packages ok.
- `go test -count=1 ./tools/check-pins/...`: ok. Live `go run ./tools/check-pins`: exit 0 — 29 entries, 0 missing, 0 not-anonymously-pullable; the two drifted entries are advisory and external (Strimzi, the documented blocked bump; the CO `:master` feed, whose tag was re-published upstream after the pin-drifts round pinned it — no pin file in this change set moved); the kind-ocp entry reads "pinned: VERSION v0.5.1".
- `tools/local-gate.sh yaml`: ALL PASS, exit 0 (10 PASS) — the edited comments are no scenario's grep target; the remote-pin resolution and the empty-input VERSION wiring hold over the operative tree.
- No `.github` path was written; the round diff still touches only the round's own files (no config/, no per-family pins). One earlier `yaml` run failed on GitHub API 403 rate limiting (the unauthenticated hourly quota was spent); it passed unchanged after the window reset.

### Follow-ups
- Placement handoff for the next authorized `.github` session (this session cannot write `.github`), two conciseness P2/P3 findings: (a) `.github/actions/lib.sh` — drop the history clause "an override ending in a newline is refused exactly as the old validate step refused it" (the standing invariant — the guards run on the raw input before any substitution can strip it — stays); (b) `.github/actions/delete/action.yml` — the `kind_ocp_version` comment carries two pointers, "the same single source the create action reads" and "ko_resolve_version in lib.sh holds the contract"; keep one.
- PR #39 stays draft; this round never marks it ready, merges, or tags.

## 2026-12-18 — Lint fix: two staticcheck findings in check-pins (draft PR #39)

**Status:** Landed on the round branch — the PR's ci lint-unit red is resolved; PR #39 stays draft.  **Commits:** this fix commit on `version-single-source`. Draft PR: https://github.com/stackrox/kind-ocp/pull/39

### What
- `readVersionFile`'s one-terminal-LF trim is `strings.TrimSuffix(v, "\n")` (staticcheck S1017 flagged the manual `HasSuffix`/slice form), and `isReleaseTagToken`'s charset check is in De Morgan form (QF1001 flagged the negated disjunction). Both transforms are behavior-identical; the accepted-shape contracts and the comments above them are unchanged.

### Why
The PR's ci lint-unit (golangci-lint v2.15.0, the committed config) ran red on every push of this round — runs 50302330030 (head `f383871`) and 50306635945 (head `459802c`); the three wrapper contexts echo it by aggregation. The two findings sit on lines this round added (`4c0f976`, `397da93`). No round gate ran golangci-lint — the batteries held go vet, gofmt, go test, `make check-pins`, and `local-gate` only — so the regression surfaced only in the hosted battery.

### How
Exactly the two flagged expressions in `tools/check-pins/actionpins.go` change; nothing else. Full-repo `make lint` with the same pinned v2.15.0 is the pre-push proxy for the CI Lint step, and `make build test` for the job's other step.

### Decisions & trade-offs
- Fix-forward in place over rework: style findings on otherwise-verified code, and the transforms are provably behavior-identical, so no test, gate, or contract changes with them.

### Testing / verification
- `golangci-lint run ./tools/check-pins/` and full-repo `make lint`: 0 issues on v2.15.0 (CI's pinned version, committed config).
- `make build test` ok; `go test -count=1 ./tools/check-pins/` ok (`TestReadVersionFile` included); `go test -count=1 ./test/integration/ -run TestSelfTest` ok.
- `tools/local-gate.sh yaml` ALL PASS; `tools/local-gate.sh smoke` ALL PASS — the byte-wise VERSION refusal probes over the operative action tree are unaffected.

### Follow-ups
- PR #39 stays draft; this round never marks it ready, merges, or tags.
- A round gate that runs `make lint` would have caught both findings pre-push; adding one is a workflow choice, not a code defect.

## 2026-12-18 — Placement executed and verified end-to-end (draft PR #39, run 50302319427)

**Status:** Landed on the round branch — the placement and its verification are complete; PR #39 stays draft for review.  **Commits:** `e558753` (merge `origin/lb-traffic-legs` @ `1ee4eee`), `3fde2b1` (placement), `f383871` (merge `origin/main`). Draft PR: https://github.com/stackrox/kind-ocp/pull/39

### What
- The authorized session executed the placement map on this branch: merge `e558753` brought in the item-3 traffic legs, `3fde2b1` placed the VERSION-resolving create/delete actions and lib.sh over the operative tree and removed `tools/ci/action-staging`, and merge `f383871` folded `origin/main` (pin-bumps `9f426e6` plus the PR #37 squash `1f6b1e9`; the `docs/PLAN.md` conflict kept both rounds' roadmap entries).
- The combined hosted self-test ran green while `VERSION` names the published v0.5.1: https://github.com/stackrox/kind-ocp/actions/runs/50302319427 — run 50302319427, job 155159184338 ("action self-test (create, consume, delete)"), `workflow_dispatch` on head `f383871`, 13:11:47Z→13:19:15Z, success in 7m28s.

### Why
The placement ends the window in which the branch's readers pointed at staged copies while GitHub would run the operative files. The verification had to prove two things: the operative tree resolves the file, and a hosted pair with `kind_ocp_version` unset installs exactly the release the `VERSION` file names.

### How
- `3fde2b1` is the pure placement: the three operative action files change and the four staged files go, nothing else. The self-test was dispatched while `VERSION` still names the published v0.5.1 (published 2026-12-18T09:38:42Z), so the tested pair is HEAD action code plus the v0.5.1 release binary — the publish-before-land invariant exercised end-to-end.

### Decisions & trade-offs
- The `docs/PLAN.md` merge conflict was resolved by keeping both rounds' roadmap entries — integration never drops either round's intent.
- The run's single exit-code-1 annotation is the designed continue-on-error sabotage-verify step, not a failure: "Assert the verify-failure diagnostics" passed and "Refuse a sabotage that failed to fail verify" was correctly skipped.

### Testing / verification
- Orchestrator's battery over the placed tree: `tools/local-gate.sh all` green (one lb-scenario FAIL was a transient SSL timeout, ALL PASS on rerun), `local-gate.sh yaml` 10 PASS, `go test ./tools/check-pins/` ok, live `make check-pins` exit 0 with 25 digests current and the VERSION-file entry live, `TestSelfTest` ok.
- Dev re-verification on the same tree: `local-gate.sh yaml` ALL PASS (no staging shadow, the empty-input-resolves-VERSION wiring over the operative files), `go test -count=1 ./tools/check-pins/` ok, `go test -count=1 ./test/integration/ -run TestSelfTest` ok. The operative `create/action.yml`, `delete/action.yml`, and `lib.sh` carry no `kind_ocp_version` YAML default, both validate and install steps resolve through `ko_resolve_version` with the version-token and release-tag guards, and the byte-wise file refusals (NUL via `tr`/`cmp` self-compare, line count read from the file, CR/LF). `VERSION` is exactly 7 bytes — `v0.5.1` plus one terminal LF.
- Hosted self-test (run 50302319427): both actions ran with `kind_ocp_version` unset and `use_release_binary: 'true'` — no `Set up Go` step ran, so the release-binary install path resolved the bundled `VERSION` to v0.5.1 end-to-end. Create, load-balancer legs, sabotage-verify, and delete all green.

### Follow-ups
- PR #39 stays draft; this round never marks it ready, merges, or tags.
- The example's `@v0.6.0` ref becomes resolvable when the next release is tagged; if the next release is not v0.6.0, update the one ref (and the caveat's cutoff) in the release round.

## 2026-12-18 — Review rework: validate before normalization; one action tree on the PR (draft PR #39)

**Status:** On the round branch — the pre-merge placement (STAGING.md) needs the authorized session; the branch's gates pass only once it has run.  **Commits:** this round's rework commits on `version-single-source`. Draft PR: https://github.com/stackrox/kind-ocp/pull/39

### What
- `ko_resolve_version` now validates instead of normalizing: the version-token and release-tag guards live inside the resolver (the validate and install steps both check what they consume), the explicit input is guarded BEFORE the caller's command substitution can strip a trailing LF (an override ending in a newline is refused exactly as the old validate step refused it — the staged resolver had come to accept it), and the VERSION file is accepted as one release-tag token with at most one terminal LF, checked byte-wise where shell reading would lie: a NUL via a `tr`/`cmp` self-compare (command substitution drops NUL bytes) and the line count read from the file itself (the substitution strips every trailing LF — an extra blank line had passed both readers).
- check-pins' `readVersionFile` trims exactly one terminal LF — the same accepted shape as the resolver, no stricter and no weaker. `TestReadVersionFile` flips the extra-blank-line case to refused and adds NUL cases; the smoke battery gains the NUL-file, extra-blank-line, CRLF-file, and trailing-LF-override probes.
- The gate and check-pins readers hold the operative `.github/actions` tree alone (review P1: a passing gate over staged copies proves nothing GitHub runs): the staged-wins resolution and the staged-file preflight are gone, and any entry at `tools/ci/action-staging` is a refusal naming both paths. The staged files stay as the authorized session's handoff content only; STAGING.md is now the pre-merge map — merge the item-3 round, copy the staged files over the operative tree, remove the staging directory, rerun the gates, dispatch the combined self-test while VERSION still names the published v0.5.1.
- docs/github-actions.md states the pre-v0.6.0 behavior correctly (review P2): those tags carry static defaults — v0.5.1's tree defaults to v0.5.1, the last static default; an unset input there was never a refusal — and the v0.6.0 example is marked resolvable only once that tag is published. maintenance.md states the publish-before-land invariant once (step 2 holds the rationale). The design record drops its stale "staged until the placement" clauses and records the one-token-one-terminal-LF contract.

### Why
Review round one's two P1s: the gates ran over staged copies while GitHub would run the operative files, and the resolver normalized malformed values (trailing LF, NUL, extra blank line) before any guard saw them. The guardrails deny this workflow node every `.github` write ("make the change in a normal session"), so the placement is a coordinated authorized-session step on the draft PR — before merge, not a post-merge follow-up, so a merged tree can never carry the old static defaults with readers pointing at a staging directory.

### How
- Guard placement: the resolver calls `ko_require_version_token`/`ko_require_release_tag` on the raw explicit value and on the resolved file token before printing; the two action validate steps dropped their post-substitution guard calls, and the install steps resolve through the same guarded helper.
- NUL check: `tr -d '\0' <"$file" | cmp -s - "$file"` — the substitution that drops NULs never decides; a NUL is refused with a fixed message that never echoes file bytes. Line count: `(( $(wc -l <"$file") > 1 ))` refuses a second line the substitution would strip.
- The reader flip is committed by this round (local-gate.sh, check-pins main.go/main_test.go/actionpins_test.go); between the flip and the authorized placement the branch's gates are red by design — the placement map ends that window in one session.

### Testing / verification
- 15-case probe matrix against the real staged lib.sh: explicit override clean/trailing-LF/traversal; file one-LF/no-LF/two-LFs/NUL/CRLF/newline-only/empty/two-lines/whitespace-token/traversal-token/missing/directory — every malformed case a fixed-message refusal, both accepted shapes resolve `v0.5.1`.
- `tools/local-gate.sh yaml` ALL PASS; `tools/local-gate.sh smoke` exit 0 twice (19 PASS lines, including the new combined VERSION-refusal line — NUL, extra-line, CRLF, trailing-LF override — with the raw bytes never reaching a log).
- `go test -count=1 ./tools/check-pins/` ok; live `make check-pins` exit 0 (entry `VERSION v0.5.1`, excluded no-self-update); `go test ./test/integration/ -run TestSelfTest` ok; `go vet` and gofmt clean on the touched packages.
- The placement's own green battery (gates over the operative tree + the combined hosted self-test) is STAGING.md's step 4–5; it ran green — https://github.com/stackrox/kind-ocp/actions/runs/50302319427 (recorded in the placement entry above).

### Follow-ups
- The authorized session runs STAGING.md on this branch before PR #39 merges; on resume the round's dev re-verifies the placed tree (`tools/local-gate.sh all`, the check-pins suite, the self-test contract, and the dispatched self-test green) and records the run URL above.
- The example's `@v0.6.0` ref becomes resolvable when the next release is tagged; if the next release is not v0.6.0, update the one ref (and the caveat's cutoff) in the release round.

## 2026-12-18 — VERSION file: runtime default, check-pins source, single-edit bump (draft PR #39)

**Status:** Draft — pending the round's gates and the authorized `.github` placement; this round never merges itself.  **Commits:** `c7ed95a` (actions + gate), `397da93` (check-pins), `39fa9d8` (docs), plus the worklog/PLAN commit; branch `version-single-source`. Draft PR: https://github.com/stackrox/kind-ocp/pull/39

### What
- One repository-root `VERSION` file (`v0.5.1`, one line) becomes the single source of the kind-ocp release the consumer actions install. Both actions' `kind_ocp_version` input drops its static default and resolves unset-or-empty at run time through the `ACTION_VERSION_FILE` mapping (`${{ github.action_path }}/../../../VERSION`); an explicit non-empty input overrides verbatim. check-pins reads the same file for the kind-ocp-release entry. docs/github-actions.md examples drop the redundant input; maintenance.md's bump is the one VERSION edit plus the release-round ordering.

### Why
The release was hardcoded in the create/delete defaults and spelled again in the docs, and it lagged every release (v0.5.0 shipped defaulting v0.4.4; PR #35 was a whole round just moving the default). Composite-action input defaults are parse-time YAML and cannot read a file, so the default must resolve at run time — the one place a runner can read the tree it checked out.

### How
- `ko_resolve_version` in lib.sh: the explicit value when non-empty, else the file's single token; missing/unreadable/blank/multiline is a fixed refusal that never echoes file bytes (the value crosses into a go install operand and install.sh's download URL). No fallback to the newest published release — install.sh already refuses an empty `--version` for exactly that reason. The resolved value passes the same `ko_require_version_token` + `ko_require_release_tag` guards as an explicit input; the validate and install steps resolve independently (identical file, seconds apart) instead of adding a step-id/output handoff.
- `.github/` is authorized-session-only (docs/design/consumer-github-actions.md, "Constraints" — enforced by the session tooling besides), so the three action files wait under `tools/ci/action-staging/` with a `STAGING.md` placement map; local-gate.sh (`action_yml_dir`/`action_lib_path`/`CREATE_YML`/`DELETE_YML`) and check-pins (`repoFiles`, the real-actions test, `realRepoFiles`) resolve the staged copies until the placement, which is a pure copy (the staged files are location-independent) plus the reader flip and a leftover refusal. The staged copies were verified byte-identical to the operative files before editing (sha256).
- check-pins: `readVersionFile` holds the file to the same token+URL-path rule lib.sh enforces at run time — no stricter, no weaker; a `kind_ocp_version` default re-introduced in an action YAML is a structural failure (it would shadow the file for unset inputs and defeat the single source).
- local-gate.sh mirrors the resolution: `GATE_ACTION_VERSION_FILE` lets scenarios point the steps at a fixture VERSION or a missing path; smoke gains the missing/blank/multiline refusal probes and a default-resolution install probe driving both branches (fake go records `module@v9.8.7`; install.sh gets `--version v9.8.7` against the checksum-verifying fixture release tree). yaml pins the new install-step shape and asserts the no-default invariant.
- Release-round discipline (maintenance.md, "Cutting a release"): the bump commits and tags off a branch, the release publishes, and only then does the bump land on main — main HEAD's VERSION always names a published release, so the nightly's default-resolved self-test never reaches for an unpublished tag; the tagged tree's VERSION names its own tag, so `uses: …@vX.Y.Z` resolves its own binary. The pre-publish window is an ordering discipline, not code.

### Decisions & trade-offs
- Resolve per step (validate and install each read the file) over a validate-step output handoff: no new step id or output, and the file cannot disagree with itself between steps seconds apart.
- The docs example pins `@v0.6.0` — the first release tag that bundles the VERSION file — instead of keeping `@v0.5.1` with the input spelled: `@v0.5.1` without the input is a permanent refusal (that tree carries no VERSION file), while `@v0.6.0` is unresolvable only until the next tag is cut, then correct forever. The caveats state the old-ref rule explicitly.
- check-pins refuses a re-introduced YAML default rather than only reading the file: nothing else catches the second spelling (local-gate asserts wiring, not defaults), and it would silently defeat the single source for unset inputs.
- install.sh and the README stay untouched (install.sh resolves the newest published release; the README's `--version` example is a consumer's explicit pin, owned by the README-recipe round and fail-closed pinned by tools/release/install_test.go). External dependency pins stay per-family in their enforcing files.

### Testing / verification
- `tools/local-gate.sh yaml` ALL PASS (staged-wins resolution, new install-step literals, no-default invariant).
- `tools/local-gate.sh smoke` ALL PASS on Docker Desktop darwin/arm64: the new 8c probes (missing/blank/multiline VERSION refusals, fixed messages, payload never in the log) and the new install-resolution legs (both actions, both branches) pass beside the existing battery.
- `go test ./tools/check-pins/` green (new `TestReadVersionFile` shapes; fixture `testdata/VERSION` carries `v9.9.9-fixture`).
- Live `make check-pins` exits 0 with the entry present — `VERSION v0.5.1`, excluded no-self-update — every pinned digest resolving; the run also proves the reader resolves the staged copies (the operative files still carrying a default would fail structurally).
- The self-test workflow is untouched: its steps leave `kind_ocp_version` unset and stay default-resolving, so the nightly's tested-together pair is HEAD action code + the v0.5.1 binary — identical to today's.

### Follow-ups
- The authorized placement (STAGING.md): copy the three staged files over the operative tree, remove the staging directory, flip the readers, re-run `yaml` + `smoke`, `go test ./tools/check-pins/`, `make check-pins`.
- Expected integration conflict with the parallel item-3 round on `action-self-test.yaml` — this round's delta there is zero; on integration, combine both rounds' intent, never drop either, and re-run the gates per the round brief.
- The example's `@v0.6.0` ref becomes resolvable when the next release is tagged; if the next release is not v0.6.0, update the one ref (and the caveats' cutoff) in the release round.
