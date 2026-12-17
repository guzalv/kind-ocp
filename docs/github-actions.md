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
        uses: stackrox/kind-ocp/.github/actions/create@vX.Y.Z
        with:
          count: '2'
          profile: full
          kind_ocp_version: v0.4.4
      - name: Consume the clusters
        env:
          CLUSTERS_FILE: ${{ steps.kindocp.outputs.clusters_file }}
        shell: bash
        run: |
          set -euo pipefail
          # the clusters file must be exactly one JSON document of
          # non-empty {kubeconfig, context} strings, or the step fails
          # before the loop runs
          entries="$(jq -sce '
            if length != 1 then error("clusters output is not exactly one JSON document") else .[0] end
            | if type == "object" and length > 0
                 and all(.[]; (.kubeconfig | type == "string" and length > 0)
                             and (.context | type == "string" and length > 0))
              then to_entries[] | {kubeconfig: .value.kubeconfig, context: .value.context}
              else error("clusters output is not a non-empty object of {kubeconfig, context}") end
          ' -- "${CLUSTERS_FILE:?}")" || exit $?
          while IFS= read -r entry; do
            kubeconfig="$(jq -r '.kubeconfig' <<<"$entry")"
            context="$(jq -r '.context' <<<"$entry")"
            kubectl --kubeconfig "$kubeconfig" --context "$context" get nodes
          done <<<"$entries"
      - name: Delete the clusters
        if: always() && steps.kindocp.outputs.prefix != ''
        uses: stackrox/kind-ocp/.github/actions/delete@vX.Y.Z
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

## Opt-in LoadBalancer support

By default nothing in a kind cluster answers a Service of type
`LoadBalancer`: the `EXTERNAL-IP` stays `<pending>` unless a cloud
provider runs. The `start-load-balancer`/`stop-load-balancer` pair
runs the pinned
[`cloud-provider-kind`](https://github.com/kubernetes-sigs/cloud-provider-kind)
on the runner so LoadBalancer Services in the clusters get real
EXTERNAL-IPs. Opt-in only: add the two steps below to the example
above; `create`, `delete`, and the default create path never touch
the provider.

```yaml
      - name: Start the load balancer provider
        if: steps.kindocp.outputs.clusters_file != ''
        # reference the FIRST kind-ocp release tag that carries these
        # actions — v0.4.4 predates them
        uses: stackrox/kind-ocp/.github/actions/start-load-balancer@vX.Y.Z
        with:
          clusters_file: ${{ steps.kindocp.outputs.clusters_file }}
      # ... consumer steps that create or exercise LoadBalancer
      # Services ...
      - name: Stop the load balancer provider
        if: always()
        uses: stackrox/kind-ocp/.github/actions/stop-load-balancer@vX.Y.Z
      # the delete step from the example above, also under
      # if: always(), comes AFTER the stop step
```

- `start-load-balancer` takes create's `clusters_file` output — a
  path to the same JSON carried by the compatibility `clusters`
  output — and no other input. Pass the path, not the JSON, because
  GitHub runner banners can log values passed through `with:` or
  `env:` before the action validates them. The file is securely
  created under `RUNNER_TEMP`; the action needs no kind-ocp install.
  It reads the file once, into a private snapshot under `RUNNER_TEMP`
  (mode 600), and validates and consumes only the snapshot: the file
  changing after validation cannot reach kubectl. It removes the
  `node.kubernetes.io/exclude-from-external-load-balancers` label
  from every node of the passed clusters (kubeadm puts it on
  control-plane nodes and the provider honors it — an excluded node
  is not a load balancer backend; kind removes it itself on
  single-node clusters, so the step is what makes worker-bearing
  shapes work), then runs the provider detached with its log
  captured under `RUNNER_TEMP`.
- `stop-load-balancer` takes no inputs. Composites cannot define
  `post:`, so stop is its own action: run it under `if: always()`,
  ordered BEFORE the delete step — the provider watches Docker, and
  stopping first avoids reconciling against dying clusters. It is
  idempotent: when start never ran, it succeeds as a no-op. It
  stops only the provider its start step launched: start records
  the launch (the installed executable's path, under `RUNNER_TEMP`)
  before the provider starts, and stop signals a process only when
  the kernel's own record of its executable — Linux
  `/proc/<pid>/exe`, macOS `ps -ww -o comm=` — is exactly that
  recorded path, so a same-named or path-colliding unrelated
  process is never signaled. Container removal carries its own
  recorded authority, distinct from the marker's: start refuses to
  launch when the daemon already carries a container with the
  provider's label (upstream's own shutdown sweep deletes every one
  of them, whatever their value), and records that established
  scope beside the launch marker as the inspected daemon's Docker
  server ID; stop removes labeled containers only while both
  records exist and only from that same daemon — a changed
  `DOCKER_HOST` cannot redirect the removal: a mismatched or
  unidentifiable daemon deletes nothing and keeps the records, and
  a successful cleanup deletes them — so a repeated stop touches
  nothing that appeared in the meantime. It emits the captured log
  sanitized and removes the provider's `kindccm-*` containers,
  which the provider removes itself on a graceful shutdown — stop
  guarantees the end state after a crash or a killed step.

Caveats:

- The provider version and its per-asset SHA256 checksums are pinned
  repo data, never an input: the provider release is mutable
  upstream, so the start action verifies the download against
  checksums recorded in the repo and fails hard on mismatch, with no
  fallback. The bump procedure lives in
  [docs/maintenance.md](maintenance.md).
- Create keeps its `clusters` JSON output for compatibility. New
  consumers should use `clusters_file` in `with:` or `env:` instead,
  so runner-visible banners carry only a path. The path handoff
  removes the banner exposure, not all logging: with step debug
  logging enabled, the runner logs `GITHUB_OUTPUT` values — both
  outputs among them.
- One provider per job. The provider watches every kind cluster on
  the Docker daemon, so `start-load-balancer` refuses a second
  concurrent one — before it touches anything (its validation step
  checks, ahead of any label removal or binary replacement). And
  `stop-load-balancer` stops only the provider the pair itself
  launched; when the pair launched nothing (start skipped, or its
  `if:` guard failed), stop touches no process and no container,
  whatever their names or labels.
- Ephemeral GitHub-hosted runners only, like the create/delete pair:
  start refuses to launch when the daemon already carries a
  provider-labeled container (upstream's own shutdown sweep would
  delete it), but a labeled container another actor creates while
  the provider runs is indistinguishable from the provider's own —
  the provider has no namespace concept on a shared daemon.
- Hosted linux runners run the provider in upstream's default mode,
  where the assigned EXTERNAL-IP (an address on the `kind` Docker
  network) is directly reachable from the runner. The action selects
  the provider's rootless port-mapping mode on macOS (upstream's
  tunnel mode there needs `sudo`, which GitHub jobs do not have);
  this is the mode the local gate proves. Hosted macOS runners ship
  no Docker daemon — use ubuntu runners.
- The provider's Gateway API support is disabled in the action's
  invocation: the feature this pair serves is LoadBalancer Services,
  and the default channel would install Gateway API CRDs into every
  cluster the provider watches.
- These actions exist from the first kind-ocp release tag cut after
  they land; the example above must reference that tag, not v0.4.4.
