# Staged actions awaiting placement

`.github/` is authorized-session-only for the automated sessions that
develop this repo, so the create action handoff and opt-in LoadBalancer
pair (`docs/PLAN.md` §7) are staged here. The create action is a staged
replacement for the existing `.github/actions/create/action.yml`. The
LoadBalancer pair is new and location-independent: its shared lib path
`${{ github.action_path }}/../lib.sh` resolves one directory up from
either tree.

After authorization, copy the staged create metadata over the existing
file, then remove the staged copy. Move the new pair with `git mv`:

    cp action/create/action.yml .github/actions/create/action.yml
    git rm action/create/action.yml
    git mv action/start-load-balancer .github/actions/start-load-balancer
    git mv action/stop-load-balancer .github/actions/stop-load-balancer
    git rm action/STAGING.md

`lib.sh` needs no move: the staged create action and pair source the
existing `.github/actions/lib.sh`, which this round leaves byte-identical.

After the move, run `tools/local-gate.sh all`: the gate resolves the
pair's location itself (staged under `action/` first, operative under
`.github/actions/` after) and refuses a tree where both exist, so a
leftover staging copy cannot silently shadow the operative one.

The first kind-ocp release tag cut after placement carries the
`clusters_file` output and LoadBalancer pair; consumers reference
`stackrox/kind-ocp/.github/actions/{start,stop}-load-balancer@<that tag>`
(docs/github-actions.md). The v0.4.4 tag predates them.
