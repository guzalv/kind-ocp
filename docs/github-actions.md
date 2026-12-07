# kind-ocp in GitHub Actions

Jobs in other repositories can stand up kind-ocp clusters through the
create/delete composite-action pair. `create` installs the pinned
kind-ocp release with `go install`, creates the clusters, verifies
them, and emits per-cluster kubeconfig paths and contexts — never
credential content. `delete` is self-sufficient (it installs kind-ocp
itself, so it works under `if: always()` even when create failed
during its own setup) and idempotent.

The pair lives in this repository under `.github/actions/{create,delete}`;
reference it at a release tag (every release since v0.2.0 carries it),
gated by [tools/local-gate.sh](../tools/local-gate.sh) and an
ubuntu-latest self-test workflow (dispatch + nightly). Both actions
validate their inputs up front and neutralize workflow-command markers
in tool diagnostics before they reach the runner log, so
caller-controlled values cannot inject runner commands.

```yaml
jobs:
  e2e:
    runs-on: ubuntu-latest
    timeout-minutes: 45
    permissions:
      contents: read
    steps:
      - uses: actions/checkout@<sha> # your repository's pin
        with:
          persist-credentials: false
      - name: Create the kind-ocp clusters
        id: kindocp
        uses: guzalv/kind-ocp/.github/actions/create@v0.3.0
        with:
          count: '2'
          profile: full
          prefix: rox-e2e # optional; default ko-<run id>-<16 hex>
      - name: Consume the clusters
        env:
          # One cluster, directly:
          KUBECONFIG_1: ${{ fromJSON(steps.kindocp.outputs.clusters)['rox-e2e-1'].kubeconfig }}
          # Or every cluster:
          CLUSTERS: ${{ steps.kindocp.outputs.clusters }}
        run: |
          set -euo pipefail
          kubectl --kubeconfig "$KUBECONFIG_1" --context kind-rox-e2e-1 get nodes
          for name in $(jq -r 'keys[]' <<<"$CLUSTERS"); do
            kubeconfig="$(jq -r --arg n "$name" '.[$n].kubeconfig' <<<"$CLUSTERS")"
            kubectl --kubeconfig "$kubeconfig" --context "kind-$name" get nodes
          done
      - name: Delete the clusters
        if: always() && steps.kindocp.outputs.prefix != ''
        uses: guzalv/kind-ocp/.github/actions/delete@v0.3.0
        with:
          prefix: ${{ steps.kindocp.outputs.prefix }}
          state_root: ${{ steps.kindocp.outputs.state_root }}
```

## `create` inputs and outputs

| Input | Default | Notes |
|---|---|---|
| `count` | `'2'` | Pinned in the action, so its behavior does not follow the release's built-in default (1 since v0.2.1). Passed as `--count` only when non-empty: a config file governs the count only when the caller sets `count: ''`. |
| `profile` | `''` | Empty passes no `--profile` (default `full`). |
| `prefix` | `''` | Empty derives `ko-<run id>-<16 hex>`, atomically reserved per invocation (two default creates in one job never share a scope). Lowercase alphanumeric and `-`, 1-40 chars. |
| `state_root` | `''` | Empty derives `<RUNNER_TEMP>/kind-ocp`. Always wins over the config file. Must be a single line (CR/LF refused). |
| `config` | `''` | Path to a kind-ocp config file, resolved against the GitHub workspace — the directory composite-action steps run in; a job-level `defaults.run.working-directory` does not reach them. Empty disables file lookup. Must be a single line (CR/LF refused). |
| `kind_ocp_version` | `v0.2.1` | The released version `go install` builds. Must be a single token of letters, digits, and `. _ ~ ^ + < > / = -` (CR/LF and every workflow-command byte refused). |
| `go_version` | `1.27.4` | Must satisfy the release's go.mod minimum. Same single-token rule as `kind_ocp_version`: setup-go logs the spec verbatim in its own step. |

| Output | Value |
|---|---|
| `prefix` | The effective cluster name prefix. |
| `state_root` | The effective state root. |
| `clusters` | Single-line JSON keyed by cluster name: `{"<name>": {"kubeconfig": <path>, "context": <name>}}`. Emitted after create succeeds, before verify runs. |

`delete` takes `prefix` (required), `state_root`, `kind_ocp_version`,
and `go_version` (same defaults), and produces no outputs. `prefix`
and `state_root` must be single lines (CR/LF refused); the two
version inputs follow the same single-token rule as their create-side
counterparts.

## Caveats

- Ephemeral GitHub-hosted runners only. A name prefix is not
  isolation on a shared Docker daemon; two jobs on one self-hosted
  runner can collide.
- Create and delete must run in the same job: the state-root default
  derives from `RUNNER_TEMP`, which differs across jobs. The pattern
  above feeds create's outputs to delete and needs nothing else.
- Keep `kind_ocp_version` and `go_version` aligned between create and
  delete (the defaults are).
- The actions do not install a release asset: they build the
  `kind_ocp_version` tag from source with `go install`. The input pin,
  not the action ref's tag, decides which kind-ocp runs — and a
  released binary carries its tag's defaults, which can lag a newer
  action ref's.
- The runner's CPU, RAM, and disk bound the cluster count; see the
  [resource budget](reference.md#resource-budget).
- Do not cache the state root: it holds cluster-admin kubeconfigs,
  which a cache step would persist beyond the job.
- `clusters` is emitted once create succeeds, before verify: a failed
  verify still leaves it populated for debugging steps under
  `if: always()`; the step fails either way.
- `prefix` and `state_root` inputs always win over any config-file
  values. `profile` passes through only when non-empty, so its
  default `''` lets a config file govern it; `count` passes through
  at its default `'2'`, so a config file governs the count only when
  the caller sets `count: ''`.
- No buildx setup step: GitHub-hosted ubuntu runners ship the buildx
  CLI plugin the full profile's webhook build needs.
- Nothing beyond the job's default runtime token is used; a
  `contents: read` job works.
