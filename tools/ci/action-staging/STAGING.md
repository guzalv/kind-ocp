# Action-tree placement map

`.github/` is authorized-session-only for the automated sessions
that develop this repo (docs/design/consumer-github-actions.md,
"Constraints"), so this round's replacements for the create and
delete actions and their shared `lib.sh` wait here. The staged
files are location-independent — nothing in them names its own
location; every path they touch is runner-resolved
(`github.action_path`-relative) — so the placement is a pure copy
with no content edit.

The readers resolve the staged copies while this directory exists
and the operative files after it is gone:

- `tools/local-gate.sh` (`OPERATIVE_ACTIONS`/`STAGED_ACTIONS`:
  create, delete, and lib.sh resolve here; the LoadBalancer pair
  and the self-test stay operative — this round does not touch
  them).
- `tools/check-pins/main.go` (`repoFiles.create`/`delete`),
  `tools/check-pins/actionpins_test.go` (the real-actions test),
  `tools/check-pins/main_test.go` (`realRepoFiles`).

Placement (authorized session, one commit):

1. Verify the operative tree still matches what this round
   branched from, so the placement cannot clobber a parallel
   round's landed change:
   `git diff f280b70 -- .github/actions` must be empty.
2. Copy each staged file over its operative path:
   `cp tools/ci/action-staging/create/action.yml .github/actions/create/action.yml`
   `cp tools/ci/action-staging/delete/action.yml .github/actions/delete/action.yml`
   `cp tools/ci/action-staging/lib.sh .github/actions/lib.sh`
3. Remove this directory (`git rm -r tools/ci/action-staging`).
4. Flip the readers to the operative paths and add the leftover
   refusal — the same discipline the self-test staging path
   carries:
   - `tools/local-gate.sh`: the `STAGED_ACTIONS` branches
     (`action_yml_dir`, `action_lib_path`, `CREATE_YML`,
     `DELETE_YML`) resolve `$OPERATIVE_ACTIONS` alone, and an
     entry at `tools/ci/action-staging` (file, directory, or
     symlink) fails the gate naming both paths.
   - `tools/check-pins`: `repoFiles.create`/`delete`, the
     real-actions test, and `realRepoFiles` point at
     `.github/actions/…` again.
5. Re-run the gates on the placed tree and require green:
   `tools/local-gate.sh yaml && tools/local-gate.sh smoke`,
   `go test ./tools/check-pins/`, `make check-pins`, and — if the
   self-test workflow changed on integration —
   `go test ./test/integration/ -run TestSelfTest`.
