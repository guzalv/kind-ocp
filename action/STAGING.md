# Staged actions awaiting placement

`.github/` is authorized-session-only for the automated sessions that
develop this repo, so the opt-in LoadBalancer pair
(`docs/PLAN.md` §7) is staged here. The staged files are
location-independent by construction — nothing in them names their own
location; the shared lib is referenced as
`${{ github.action_path }}/../lib.sh`, which resolves identically one
directory up from either tree — so the placement is a pure `git mv`
with no content edit:

    git mv action/start-load-balancer .github/actions/start-load-balancer
    git mv action/stop-load-balancer .github/actions/stop-load-balancer
    git rm action/STAGING.md

`lib.sh` needs no move: the pair sources the existing
`.github/actions/lib.sh`, which this round leaves byte-identical.

After the move, run `tools/local-gate.sh all`: the gate resolves the
pair's location itself (staged under `action/` first, operative under
`.github/actions/` after) and refuses a tree where both exist, so a
leftover staging copy cannot silently shadow the operative one.

The first kind-ocp release tag cut after the placement carries the
pair; consumers reference `stackrox/kind-ocp/.github/actions/{start,stop}-load-balancer@<that tag>`
(docs/github-actions.md). The v0.4.4 tag predates them.
