# Single-source the repository version (VERSION file)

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
