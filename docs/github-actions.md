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
          # create's setup-go (this example's source-install path)
          # registers the job-wide Go problem matcher; its regexp
          # matches prefixed lines too, so cluster text could forge
          # annotations. Removing an unregistered matcher is a
          # no-op. Raw echo — never through sanitize.
          echo "::remove-matcher owner=go::"
          # Tool output can carry cluster-controlled text; raw log
          # lines could forge workflow commands (::error::, ##[).
          # sanitize mirrors the actions' own lib.sh: CR becomes
          # LF, every # is escaped, every line gets a prefix.
          sanitize() { tr '\r' '\n' | sed -e 's/#/\\#/g' -e 's/^/diag| /'; }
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
          CLUSTERS: ${{ steps.kindocp.outputs.clusters }}
          PREFIX: ${{ steps.kindocp.outputs.prefix }}
          STATE_ROOT: ${{ steps.kindocp.outputs.state_root }}
        shell: bash
        run: |
          set -u
          # Same matcher removal as the consume step: create may
          # have failed after its setup-go ran, and this step runs
          # under if: always(). No-op when no matcher is
          # registered. Raw echo — never through sanitize.
          echo "::remove-matcher owner=go::"
          # Tool output can carry cluster-controlled text; raw log
          # lines could forge workflow commands (::error::, ##[).
          # sanitize mirrors the actions' own lib.sh: CR becomes
          # LF, every # is escaped, every line gets a prefix.
          sanitize() { tr '\r' '\n' | sed -e 's/#/\\#/g' -e 's/^/diag| /'; }
          # Best effort: GitHub runs this shell with -e, so the API
          # commands are guarded and capped (TERM at 30s, KILL at
          # 35s). The per-field jq reads are unguarded under -e;
          # they are safe because the extraction drops entries
          # whose value is not an object, so a malformed clusters
          # output yields none. Paths and cluster
          # state only, never kubeconfig file contents.
          echo "== kind-ocp list (prefix: ${PREFIX}, state root: ${STATE_ROOT})"
          { timeout -k 5s 30s kind-ocp list --config '' --prefix "$PREFIX" --state-root "$STATE_ROOT" 2>&1 || true; } | sanitize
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
        uses: stackrox/kind-ocp/.github/actions/delete@v0.4.4
        with:
          prefix: ${{ steps.kindocp.outputs.prefix }}
          state_root: ${{ steps.kindocp.outputs.state_root }}
          kind_ocp_version: v0.4.4
```

## The tested-together pair

The [action self-test](../.github/workflows/action-self-test.yaml)
is the hosted proof of this pair, and it fixes what runs with what.
It invokes the actions from its own checkout
(`uses: ./.github/actions/create`), never a released action ref:
the nightly schedule runs the default branch's HEAD, a dispatch
runs the selected ref. Both the create and the delete step set
`use_release_binary: 'true'` and keep the `kind_ocp_version`
default, so each action installs the checksum-verified binary
attached to that default — `v0.4.4` in both actions at the time of
writing — instead of building it from source. The tested-together
pair is therefore: the action code at the checkout commit, plus
the `v0.4.4` release binary through the release-binary install
path. The example above runs a different, untested combination:
`uses: …@v0.4.4` with `kind_ocp_version: v0.4.4` builds that
release from source with `go install`, because `use_release_binary`
defaults to false (and the v0.4.4 action manifests reject the
input anyway — see Caveats).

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
  so `uses: …@v0.4.4` rejects it as unknown. In both modes the
  `kind_ocp_version` input, not the action ref's tag, decides which
  kind-ocp runs.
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

## Ownership and support

The actions ship in this repository — there is no separate
action-release pipeline. A consumer pins the action code with a
repo ref in `uses:` and the CLI with the `kind_ocp_version` input.
The repo maintainers cut kind-ocp releases per
[docs/maintenance.md](maintenance.md), which also fixes the
consumer-actions bump procedure: defaults kept aligned between
create and delete, the local gate, and a green dispatched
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
