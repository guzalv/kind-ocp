# kind-ocp in GitHub Actions

Jobs in other repositories can stand up kind-ocp clusters through the
create/delete composite-action pair. `create` creates the clusters,
verifies them, and emits per-cluster kubeconfig paths and contexts —
never credential content. `delete` is self-sufficient (it installs
kind-ocp itself, so it works under `if: always()` even when create
failed during its own setup) and idempotent.

The pair lives in this repository under
`.github/actions/{create,delete}`; reference it at a release tag.
Inputs, defaults, outputs, and input validation are documented in the
actions' metadata:
[create](../.github/actions/create/action.yml) and
[delete](../.github/actions/delete/action.yml).

```yaml
jobs:
  e2e:
    runs-on: ubuntu-latest
    timeout-minutes: 45
    permissions:
      contents: read
    steps:
      - name: Create the kind-ocp clusters
        id: kindocp
        uses: guzalv/kind-ocp/.github/actions/create@v0.3.0
        with:
          count: '2'
          profile: full
          prefix: rox-e2e
          kind_ocp_version: v0.3.0
      - name: Consume the clusters
        env:
          CLUSTERS: ${{ steps.kindocp.outputs.clusters }}
        run: |
          set -euo pipefail
          # a malformed, empty, or wrong-shaped clusters output must fail the step, not skip the loop
          names="$(jq -er '
            if type == "object" and length > 0
               and all(.[]; (.kubeconfig | type == "string" and length > 0)
                           and (.context | type == "string" and length > 0))
            then keys[] else error("clusters output is not a non-empty object of {kubeconfig, context}") end
          ' <<<"$CLUSTERS")" || exit $?
          for name in $names; do
            kubeconfig="$(jq -r --arg n "$name" '.[$n].kubeconfig' <<<"$CLUSTERS")"
            context="$(jq -r --arg n "$name" '.[$n].context' <<<"$CLUSTERS")"
            kubectl --kubeconfig "$kubeconfig" --context "$context" get nodes
          done
      - name: Delete the clusters
        if: always() && steps.kindocp.outputs.prefix != ''
        uses: guzalv/kind-ocp/.github/actions/delete@v0.3.0
        with:
          prefix: ${{ steps.kindocp.outputs.prefix }}
          state_root: ${{ steps.kindocp.outputs.state_root }}
          kind_ocp_version: v0.3.0
```

Behavior the metadata does not spell out:

- The actions do not install a release asset: they build the
  `kind_ocp_version` tag from source with `go install`, so the input
  pin, not the action ref's tag, decides which kind-ocp runs. The
  v0.3.0 actions default to `v0.2.1`, which predates the service-ca
  layer — the example pins `v0.3.0` so `profile: full` includes it.
- `count` defaults to `'2'` in the action, deliberately independent of
  the release's built-in default. It is passed as `--count` only when
  non-empty, so a config file governs the count only when the caller
  sets `count: ''` (`profile` behaves the same way).
- Create and delete must run in the same job: the state-root default
  derives from `RUNNER_TEMP`, which differs across jobs.
- Keep `kind_ocp_version` and `go_version` aligned between create and
  delete.
- Ephemeral GitHub-hosted runners only. A name prefix is not
  isolation on a shared Docker daemon; two jobs on one self-hosted
  runner can collide.
- The runner's CPU, RAM, and disk bound the cluster count; `docker
  stats` and `docker system df` show the actual cost before raising
  it.
- No buildx setup step: GitHub-hosted ubuntu runners ship the buildx
  CLI plugin the full profile's image builds need.
- Do not cache the state root: it holds cluster-admin kubeconfigs,
  which a cache step would persist beyond the job.
