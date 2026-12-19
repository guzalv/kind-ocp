# kind-ocp in GitHub Actions

Reference the actions at a commit or release tag. `create` creates the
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
on: workflow_dispatch

jobs:
  e2e:
    runs-on: ubuntu-latest
    timeout-minutes: 45
    permissions:
      contents: read
    steps:
      - name: Create the kind-ocp clusters
        id: kindocp
        # The pinned v0.5.1 tree predates the VERSION file, so the
        # manifest's static kind_ocp_version default (v0.5.1)
        # decides which kind-ocp runs. A published ref whose tree
        # bundles the VERSION file resolves its own file.
        # kind_ocp_version overrides either mechanism.
        uses: stackrox/kind-ocp/.github/actions/create@v0.5.1
        with:
          count: '2'
          profile: full
          use_release_binary: 'true'
      - name: Consume the clusters
        env:
          CLUSTERS_FILE: ${{ steps.kindocp.outputs.clusters_file }}
        shell: bash
        run: |
          set -euo pipefail
          # Tool output can carry cluster-controlled text; raw log
          # lines could forge workflow commands (::error::, ##[).
          # sanitize mirrors the actions' own lib.sh: CR becomes
          # LF, every # is escaped, every line gets a prefix.
          sanitize() { tr '\r' '\n' | sed -e 's/#/\\#/g' -e 's/^/diag| /'; }
          # the clusters file must be exactly one JSON document of
          # non-empty {kubeconfig, context} strings, or the step fails
          # before the loop runs
          entries="$(jq -sce '
            if length != 1 then error("clusters output is not exactly one JSON document") else .[0] end
            | if type == "object" and length > 0
                 and all(.[]; type == "object"
                             and (.kubeconfig | type == "string" and length > 0)
                             and (.context | type == "string" and length > 0))
              then to_entries[] | {kubeconfig: .value.kubeconfig, context: .value.context}
              else error("clusters output is not a non-empty object of {kubeconfig, context}") end
          ' -- "${CLUSTERS_FILE:?}")" || exit $?
          while IFS= read -r entry; do
            kubeconfig="$(jq -r '.kubeconfig' <<<"$entry")"
            context="$(jq -r '.context' <<<"$entry")"
            # strict: pipefail carries a probe failure through the
            # sanitizer, so the step still fails
            timeout -k 5s 30s kubectl --kubeconfig "$kubeconfig" --context "$context" get nodes 2>&1 | sanitize
          done <<<"$entries"
      - name: Collect diagnostics before deletion
        # Same scope guard as delete: without the prefix output,
        # create never resolved a scope, so there is nothing to
        # diagnose.
        if: always() && steps.kindocp.outputs.prefix != ''
        env:
          # Same rule as the consume step: the runner prints
          # resolved env: values before Bash starts, so the
          # clusters JSON crosses no runner-visible value.
          CLUSTERS_FILE: ${{ steps.kindocp.outputs.clusters_file }}
          PREFIX: ${{ steps.kindocp.outputs.prefix }}
          STATE_ROOT: ${{ steps.kindocp.outputs.state_root }}
        shell: bash
        run: |
          set -u
          # Tool output can carry cluster-controlled text; raw log
          # lines could forge workflow commands (::error::, ##[).
          # sanitize mirrors the actions' own lib.sh: CR becomes
          # LF, every # is escaped, every line gets a prefix.
          sanitize() { tr '\r' '\n' | sed -e 's/#/\\#/g' -e 's/^/diag| /'; }
          # Best effort: GitHub runs this shell with -e, so the API
          # commands are guarded and capped (TERM at 30s, KILL at
          # 35s). The per-field jq reads are unguarded under -e;
          # the extraction drops only entries whose value is not
          # an object — one missing kubeconfig or context still
          # passes and fails its own guarded kubectl. Paths and
          # cluster state only, never kubeconfig file contents.
          echo "== kind-ocp list (prefix: ${PREFIX}, state root: ${STATE_ROOT})"
          { timeout -k 5s 30s kind-ocp list --config '' --prefix "$PREFIX" --state-root "$STATE_ROOT" 2>&1 || true; } | sanitize
          CLUSTERS="$(<"$CLUSTERS_FILE" 2>/dev/null || true)"
          entries="$(jq -c 'to_entries[] | select(.value | type == "object")' <<<"$CLUSTERS")" || entries=''
          while IFS= read -r entry; do
            [ -n "$entry" ] || continue
            name="$(jq -r '.key' <<<"$entry")"
            kubeconfig="$(jq -r '.value.kubeconfig' <<<"$entry")"
            context="$(jq -r '.value.context' <<<"$entry")"
            echo "== ${name}: nodes"
            { timeout -k 5s 30s kubectl --kubeconfig "$kubeconfig" --context "$context" get nodes -o wide 2>&1 || true; } | sanitize
            echo "== ${name}: pods"
            { timeout -k 5s 30s kubectl --kubeconfig "$kubeconfig" --context "$context" get pods -A 2>&1 || true; } | sanitize
          done <<<"$entries"
      - name: Delete the clusters
        if: always() && steps.kindocp.outputs.prefix != ''
        uses: stackrox/kind-ocp/.github/actions/delete@v0.5.1
        with:
          prefix: ${{ steps.kindocp.outputs.prefix }}
          state_root: ${{ steps.kindocp.outputs.state_root }}
          use_release_binary: 'true'
```

## The tested-together pair

The [action self-test](../.github/workflows/action-self-test.yaml)
is the hosted proof of this pair, and it fixes what runs with what.
It invokes the actions from its own checkout
(`uses: ./.github/actions/create`), never a released action ref:
the nightly schedule runs the default branch's HEAD, a dispatch
runs the selected ref. Both the create and the delete step set
`use_release_binary: 'true'` and leave `kind_ocp_version` unset,
so each action resolves the checkout's bundled VERSION file and
installs the checksum-verified binary that file names instead of
building it from source. The tested-together pair is therefore:
the action code at the checkout commit, plus the release binary
its VERSION file names through the release-binary install path.
The example above matches that install mode but pins a released
ref rather than a checkout: v0.5.1's tree predates the VERSION
file, so its static default names the same release the pinned ref
installs. A published ref that bundles the VERSION file resolves
its own file under the same omitted input. The self-test never
exercises the example's fixed ref, its remote `uses:` invocation,
or its consume and diagnostics scripts. Main HEAD's VERSION always names a published
release — the ordering lives in [docs/maintenance.md](maintenance.md),
"Cutting a release" — so the nightly's default-resolved pair never
reaches for an unpublished tag. That install mode also keeps
setup-go — and its
job-wide Go problem matcher — out of both actions; a matcher's
regexp would match even the sanitized `diag| `-prefixed lines,
letting cluster-influenced probe errors forge annotations. The
default source install has hosted proof too:
until the input landed, the nightly ran the same `v0.4.4`-tag
action code with a source-built `v0.4.4` CLI (run 50039723929,
2026-12-17, HEAD `f33e0e6`) — with the same blind spots.

## Caveats

- By default — `kind_ocp_version` unset or empty, which are
  indistinguishable on a runner — the actions resolve the VERSION
  file bundled with the action's repository root and build that tag
  from source with `go install`. Set `kind_ocp_version` to override
  the file. Refs whose trees predate the file (every release tag
  through v0.5.1) keep their static default instead — v0.5.1's tree
  defaults to v0.5.1, the last static default, and older tags
  lagged — with the same override. Set
  `use_release_binary: 'true'` in both
  create and delete to use the binary attached to that exact release
  instead. The optional path reuses the repository's `install.sh`:
  it selects the runner's OS and architecture, verifies the binary
  against that release's `SHA256SUMS`, and fails without falling back
  to source installation if download or verification fails. It
  supports Linux and macOS on amd64 and arm64. `go_version` is used
  only by the default source-install path, but it is validated in
  both modes. The input must come from an action ref that itself
  includes it: reference a commit or release tag carrying
  `use_release_binary` (any tag from v0.5.0 on). Pinning
  `kind_ocp_version` alone is not enough on its own with an older
  ref — the v0.4.x action manifests predate the
  input: `uses: …@v0.4.4` does not support it, the runner logs an
  `Unexpected input(s)` warning and continues, and the action
  still builds from source. In both modes the resolved kind-ocp
  version — the input when set, else the ref's bundled VERSION
  file, else the ref's static default — decides which kind-ocp
  runs.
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
- Leave `kind_ocp_version` unset in both create and delete and the
  pair stays aligned — both resolve the same bundled VERSION file;
  when you set it, set it in both. On
  the release-binary path `go_version` is unused (setup-go is
  gated out) but still token-validated, defaulting to `1.27.4`.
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
        # the same release tag as the create/delete steps above;
        # v0.4.4 predates these actions
        uses: stackrox/kind-ocp/.github/actions/start-load-balancer@v0.5.1
        with:
          clusters_file: ${{ steps.kindocp.outputs.clusters_file }}
      # ... consumer steps that create or exercise LoadBalancer
      # Services ...
      - name: Stop the load balancer provider
        if: always()
        uses: stackrox/kind-ocp/.github/actions/stop-load-balancer@v0.5.1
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
  changing after validation cannot reach kubectl. Before parsing, the
  snapshot is raw-scanned for credential markers:
  `client-certificate-data`, `client-key-data`, and `token:` are
  reserved substrings, and any occurrence anywhere in the file —
  including inside a kubeconfig path — is refused as credential
  content (a second test re-checks the retained values of a valid
  document, so markers that reach a value only through JSON escape
  decoding are caught too). The kubeconfig paths are the ones create
  emitted, fully resolved
  (`<state_root>/<prefix>/clusters/<name>/kubeconfig`), so a custom
  `state_root` whose resolved path carries a reserved substring is
  refused with the credential message — a component resolution
  removes (a `..` segment) is never scanned. The default state_root
  (`$RUNNER_TEMP/kind-ocp` on hosted runners) never carries them. It
  removes the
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
  concurrent one — before it touches anything (its first step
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
- The `start-load-balancer` and `stop-load-balancer` actions exist
  from the v0.5.0 release tag on; the example above pins the same
  v0.5.1 ref as the create/delete example.

## Ownership and support

The actions ship in this repository — there is no separate
action-release pipeline. A consumer pins the action code with a
repo ref in `uses:`; the CLI version is the ref's bundled VERSION
file unless the `kind_ocp_version` input overrides it. The repo
maintainers cut kind-ocp releases per
[docs/maintenance.md](maintenance.md), which also fixes the
consumer-actions bump procedure: the single VERSION edit, the
local gate, and a green dispatched
self-test. Ordinary consumer issues go to this repository's
GitHub issues; no doc names a triage owner or SLA for them — the
repository's [CODEOWNERS](../CODEOWNERS) (`@guzalv`, maintainer
for all paths) is the only standing assignment. Security reports
are not issues:
[SECURITY.md](../SECURITY.md) routes them through GitHub's
private vulnerability reporting — never a public issue, maintainer
triage, no SLA yet. The support boundary is the
actions' documented inputs and outputs (the two `action.yml`
files) and the released kind-ocp tags they install.
