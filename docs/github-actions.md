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
      - name: Consume the clusters
        env:
          CLUSTERS: ${{ steps.kindocp.outputs.clusters }}
        run: |
          set -euo pipefail
          # a malformed or empty clusters output must fail the step, not skip the loop
          jq -e 'length > 0' <<<"$CLUSTERS" > /dev/null
          for name in $(jq -r 'keys[]' <<<"$CLUSTERS"); do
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
```

Behavior the metadata does not spell out:

- The actions do not install a release asset: they build the
  `kind_ocp_version` tag from source with `go install`. The input pin,
  not the action ref's tag, decides which kind-ocp runs — and the
  binary built from the pinned tag carries that tag's defaults, which
  can lag a newer action ref's.
- `count` defaults to `'2'` in the action, deliberately independent of
  the release's built-in default (1 since v0.2.1). It is passed as
  `--count` only when non-empty, so a config file governs the count
  only when the caller sets `count: ''` (`profile` behaves the same
  way).
- Create and delete must run in the same job: the state-root default
  derives from `RUNNER_TEMP`, which differs across jobs. The pattern
  above feeds create's outputs to delete and needs nothing else.
- Keep `kind_ocp_version` and `go_version` aligned between create and
  delete (the defaults are).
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
- Nothing beyond the job's default runtime token is used; a
  `contents: read` job works.
