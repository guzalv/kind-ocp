# Staged actions awaiting placement

`.github/` is authorized-session-only for the automated sessions that
develop this repo, so three pieces are staged here: the create action
replacement (adds the `clusters_file` path output), the opt-in
LoadBalancer pair (`docs/PLAN.md` §7), and the self-test workflow
migration (its create-output assertion consumes `clusters_file` from
disk, so the raw clusters JSON never crosses a runner-visible `env:`
value the runner prints before the step runs). The pair is new and
location-independent: its shared lib path
`${{ github.action_path }}/../lib.sh` resolves one directory up from
either tree. The create action and the workflow are staged
replacements for operative files.

After authorization, land the three in ONE placement commit — the
migrated workflow's assertion reads the `clusters_file` output only
the replaced create emits, so a nightly firing between two separate
commits would fail that step loudly. Copy each replacement over the
operative file, then remove the staged copy; move the new pair with
`git mv`. `git rm` and `git mv` stage their own changes, but `cp`
updates only the working tree — the two `git add` lines are what
stage the copied replacements, so the commit carries all three
pieces:

    cp action/create/action.yml .github/actions/create/action.yml
    git add .github/actions/create/action.yml
    git rm action/create/action.yml
    cp action/workflows/action-self-test.yaml .github/workflows/action-self-test.yaml
    git add .github/workflows/action-self-test.yaml
    git rm action/workflows/action-self-test.yaml
    git mv action/start-load-balancer .github/actions/start-load-balancer
    git mv action/stop-load-balancer .github/actions/stop-load-balancer
    git rm action/STAGING.md

`lib.sh` needs no move: the staged create action and pair source the
existing `.github/actions/lib.sh`, which this round leaves byte-identical.

After the move, run `tools/local-gate.sh all` on an idle daemon,
from the clean placement commit — the commit is what ships, so that
is the tree the gate must pass on: the gate resolves the
pair's location itself (staged under `action/` first, operative under
`.github/actions/` after) and refuses a tree where both exist, so a
leftover staging copy cannot silently shadow the operative one. The
create action and the self-test workflow follow the pair's location
through the same resolution, and the runner-banner guard runs over
the resolved workflow — a placement that moves the pair but misses
the workflow migration fails the gate.

The first kind-ocp release tag cut after placement carries the
`clusters_file` output, the LoadBalancer pair, and the migrated
self-test; consumers reference
`stackrox/kind-ocp/.github/actions/{start,stop}-load-balancer@<that tag>`
(docs/github-actions.md). The v0.4.4 tag predates them.
