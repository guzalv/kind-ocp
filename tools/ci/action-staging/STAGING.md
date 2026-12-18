# Pre-merge placement map (authorized session, this branch)

`.github/` is authorized-session-only for the automated sessions
that develop this repo (docs/design/consumer-github-actions.md,
"Constraints"), so this round's replacements for the create and
delete actions and their shared `lib.sh` wait here. The staged
files are location-independent — nothing in them names its own
location; every path they touch is runner-resolved
(`github.action_path`-relative) — so the placement is a pure copy
with no content edit.

The gate and the check-pins readers already hold the OPERATIVE
tree (this round's last commit flipped them and added the leftover
refusal), so the branch's gates pass only once this map has run.
Run every step below on `version-single-source` (draft PR #39)
BEFORE that PR is merged — a merged tree still carrying the old
action files would resolve `kind_ocp_version` from the old static
default, contradicting the contract docs/github-actions.md states.

1. Integrate the parallel item-3 round (draft PR #37,
   `origin/lb-traffic-legs`): `git merge origin/lb-traffic-legs`.
   The merge is clean at the shared base 00690e9: the operative
   action files keep their current defaults (that round never
   changed them), the self-test workflow gains its LoadBalancer
   traffic-leg steps, and the docs take both rounds' edits. If a
   conflict appears anyway, keep both rounds' intent and stop for
   the room rather than dropping either.
2. Copy each staged file over its operative path:
   `cp tools/ci/action-staging/create/action.yml .github/actions/create/action.yml`
   `cp tools/ci/action-staging/delete/action.yml .github/actions/delete/action.yml`
   `cp tools/ci/action-staging/lib.sh .github/actions/lib.sh`
3. Remove this directory: `git rm -r tools/ci/action-staging`.
4. Commit, push to the draft PR, and rerun the gates on the placed
   tree, requiring green: `tools/local-gate.sh all` (the bump
   procedure's own battery), `go test -count=1 ./tools/check-pins/`,
   `make check-pins`, `go test ./test/integration/ -run TestSelfTest`
   (the merge moved the self-test workflow, so its contract guard
   must rerun too).
5. Dispatch the combined self-test on the branch while VERSION
   still names the published v0.5.1 and require green:
   `gh workflow run action-self-test.yaml --ref version-single-source`.
   The round's dev records the run URL in the worklog.
