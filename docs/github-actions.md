# kind-ocp in GitHub Actions

Reference the actions at a release tag. `create` creates the
clusters, writes the clusters output — per-cluster kubeconfig paths
and contexts, never credential content — then verifies them, so a
failed verify still leaves the output populated for debugging steps
under `if: always()`. `delete` is self-sufficient (it installs
kind-ocp itself) and idempotent, so it works under `if: always()`
even when create failed during its own setup — once create has
emitted the `prefix` output. `create`'s input validation can fail
before that output exists, hence the `prefix != ''` guard on the
example's delete step.

Inputs, defaults, outputs, and input validation are documented in
the actions' metadata:
[create](../.github/actions/create/action.yml) and
[delete](../.github/actions/delete/action.yml). To install a release
asset in your own step instead of using the actions, see
[Install](../README.md#quick-start) in the README.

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
        uses: stackrox/kind-ocp/.github/actions/create@v0.4.4
        with:
          count: '2'
          profile: full
          kind_ocp_version: v0.4.4
      - name: Consume the clusters
        env:
          CLUSTERS: ${{ steps.kindocp.outputs.clusters }}
        shell: bash
        run: |
          set -euo pipefail
          # the clusters output must be exactly one JSON document of
          # non-empty {kubeconfig, context} strings, or the step fails
          # before the loop runs
          entries="$(jq -sce '
            if length != 1 then error("clusters output is not exactly one JSON document") else .[0] end
            | if type == "object" and length > 0
                 and all(.[]; (.kubeconfig | type == "string" and length > 0)
                             and (.context | type == "string" and length > 0))
              then to_entries[] | {kubeconfig: .value.kubeconfig, context: .value.context}
              else error("clusters output is not a non-empty object of {kubeconfig, context}") end
          ' <<<"$CLUSTERS")" || exit $?
          while IFS= read -r entry; do
            kubeconfig="$(jq -r '.kubeconfig' <<<"$entry")"
            context="$(jq -r '.context' <<<"$entry")"
            kubectl --kubeconfig "$kubeconfig" --context "$context" get nodes
          done <<<"$entries"
      - name: Delete the clusters
        if: always() && steps.kindocp.outputs.prefix != ''
        uses: stackrox/kind-ocp/.github/actions/delete@v0.4.4
        with:
          prefix: ${{ steps.kindocp.outputs.prefix }}
          state_root: ${{ steps.kindocp.outputs.state_root }}
          kind_ocp_version: v0.4.4
```

## Caveats

- By default, the actions build the `kind_ocp_version` tag from
  source with `go install`. Set `use_release_binary: 'true'` in both
  create and delete to use the binary attached to that exact release
  instead. The optional path reuses the repository's `install.sh`:
  it selects the runner's OS and architecture, verifies the binary
  against that release's `SHA256SUMS`, and fails without falling back
  to source installation if download or verification fails. It
  supports Linux and macOS on amd64 and arm64. `go_version` is used
  only by the default source-install path, but it is validated in
  both modes. The input must come from an action ref that itself
  includes it: reference a commit or release tag carrying
  `use_release_binary`. Pinning `kind_ocp_version: v0.4.4` is not
  enough on its own — the v0.4.4 action manifests predate the input,
  so `uses: …@v0.4.4` rejects it as unknown.
- `count` and `profile` are passed as flags only when non-empty.
  `count` defaults to `2` in the action, so a config file governs it
  only when the caller sets the input empty. `profile` defaults
  empty, so a config file governs it unless the caller supplies a
  non-empty profile.
- An explicit `prefix` overrides the action's per-invocation
  reservation. To run this pair more than once in one job, omit
  `prefix`, give each create a distinct step `id`, and feed its
  outputs to its own delete: the default prefix is drawn and
  reserved uniquely per create. Two creates sharing an explicit
  prefix collide — one copy's delete removes the other's clusters.
- Create, the consumers, and delete must run in one job: hosted
  jobs do not share the runner's Docker daemon or local kubeconfig
  files.
- Keep `kind_ocp_version` and `go_version` aligned between create
  and delete.
- Ephemeral GitHub-hosted runners only. A name prefix is not
  isolation on a shared Docker daemon; two jobs on one self-hosted
  runner can collide.
- Do not cache the state root: it holds cluster-admin kubeconfigs,
  which a cache step would persist beyond the job.
