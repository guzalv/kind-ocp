# kind-ocp

kind-ocp is a CLI that creates one or more kind clusters on one
Docker daemon and applies a configurable set of OpenShift layers to
each. It is not OpenShift — see
[Scope and limitations](docs/reference.md#scope-and-limitations).

Three boundaries are worth knowing before the first run, stated in
full in [Scope and limitations](docs/reference.md#scope-and-limitations):
the `scc-admission` layer injects a UID into pod creates, which is
not SCC enforcement; a Route's NodePort exposure is not an OpenShift
router (a Route with `alternateBackends` is refused, not split); and
the machine-config layer renders real MachineConfigs, but no kind
node is ever remediating.

## Quick start

The recipe below builds one cluster that answers a real OpenShift
API. It needs:

- a running Docker daemon and the `docker` CLI on PATH;
- `kubectl`, for the assertion below.

No layer in this recipe builds an image, so the buildx CLI plugin is
not needed; the full profile needs it (see
[More clusters, more layers](#more-clusters-more-layers)). A command
that needs a missing prerequisite aborts with what to fix: every
command checks the Docker CLI and daemon, and `create` requires the
buildx plugin only when a selected layer builds images.

Paste the whole block into one shell (bash or zsh). It installs
kind-ocp, writes the recipe config to a throwaway path, creates
one cluster, asserts, verifies, and deletes. The paste runs in a
subshell with its own scope, so it cannot touch an existing
kind-ocp setup or the shell it runs in, and any failed step stops
it before `delete`.

```bash
(
set -euo pipefail
# Run with the recipe's own scope: a stray KIND_OCP_* export left in
# the shell must not redirect any command below.
unset KIND_OCP_CONFIG KIND_OCP_PREFIX KIND_OCP_COUNT KIND_OCP_PROFILE
curl -fsSL https://raw.githubusercontent.com/guzalv/kind-ocp/main/install.sh | bash
ko="$HOME/.local/bin/kind-ocp"

# One cluster with the OpenShift API data surface: the
# config.openshift.io singletons plus the real OpenShift platform
# CRDs that supersede their placeholders. No layer builds an image;
# no operator payload is pulled. The recipe's own prefix and a
# throwaway config file keep it off any existing kind-ocp setup:
# delete is prefix-wide, so it only matches the cluster this paste
# created.
cfg="$(mktemp)"
trap 'rm -f "$cfg"' EXIT
cat > "$cfg" <<'EOF'
count: 1
prefix: kind-ocp-recipe
profile: api-surface
profiles:
  api-surface:
    layers: [config-openshift, openshift-api-crds]
EOF

"${ko}" create --config "$cfg"
export KUBECONFIG="$("${ko}" kubeconfig --config "$cfg" kind-ocp-recipe-1)"

# One assertion plain kind cannot answer: the real config.openshift.io
# API group serving the Infrastructure singleton with
# status.platformStatus — the field OpenShift-detecting components
# (StackRox Sensor among them) read.
kubectl get infrastructure cluster -o jsonpath='{.status.platformStatus.type}{"\n"}'

"${ko}" verify --config "$cfg"
"${ko}" delete --config "$cfg"
)
```

The assertion prints `None`. `verify` reports every check PASS
(one SKIP: the cross-cluster check needs a second cluster), and
`delete` removes the cluster and the state tree under it. A failed
step stops the paste: a `create` that never succeeded never
reaches `delete`, and what a failed `create` left behind is kept
for the cleanup command the failure prints.

### Measured cost

Measured cold on GitHub-hosted runners: five runs of the recipe,
one fresh `ubuntu-latest` runner per run (Ubuntu 26.04, image
`20261129.15.1`, x86_64). Each run built the binary from commit
`4502f41` rather than fetching a release through the install pipe
([the public run](https://github.com/guzalv/kind-ocp/actions/runs/49695191698)).

- Cold `create`: 41, 46, 49, 45, and 49 s. The timer covers the
  `create` command alone, start to exit, on a fresh runner — no
  cached node image, no prior kind-ocp state.
- Failure rate: 0 of 5 runs. Every run created the cluster, printed
  the assertion's `None`, passed `verify`, and deleted cleanly.
- Peak disk: 2445340, 2445936, 2447536, 2447404, and 2447648 KiB
  (about 2.3 GiB) — root-filesystem use above the runner's
  pre-create baseline (`df -k`, 1-KiB blocks), sampled every 5 s
  from `create` through `verify`.

The full profile is a different measurement:
[Comparisons](docs/comparisons.md) holds the pilot's full-profile
numbers. Runner pricing is GitHub's rule, not a measurement here:
[GitHub Actions
billing](https://docs.github.com/en/billing/concepts/product-billing/github-actions)
— standard hosted runners are free in public repositories; in
private ones they draw down the plan's included compute usage and
then bill per minute.

### More clusters, more layers

The recipe's profile is one point in the config's range. Profile
`full` (the default) applies every layer — including the three that
build images (`scc-admission`, `route-shim`, `monitoring`), which
need the buildx CLI plugin — and a custom profile selects any
subset ([the layers](docs/reference.md#the-layers)). `--count` and
per-cluster profile overrides drive multi-cluster creates in one
run. Complete recipes for real multi-cluster use:
[Strimzi](examples/strimzi) (Kafka operators with cross-cluster
replication) and [StackRox](examples/stackrox) (Central on one
cluster, Sensors on the others). In CI, see
[GitHub Actions](docs/github-actions.md).

## Install

In CI, do not pipe the fetch. A pipeline without `pipefail`
reports only the last process's status, so a failed download can
exit 0 with nothing installed — and a binary already on the runner
then runs instead of the pin. Fetch the script to a private file
and stop the step on every failure:

```sh
tmp="$(mktemp)" || exit $?
trap 'rm -f "$tmp"' EXIT
curl -fsSL -o "$tmp" \
  https://raw.githubusercontent.com/guzalv/kind-ocp/main/install.sh || exit $?
sh "$tmp" --version v0.4.0 || exit $?
export PATH="$HOME/.local/bin:$PATH"   # the pin: a kind-ocp already on PATH would shadow it
```

## Documentation

- [Reference](docs/reference.md)
- [Troubleshooting](docs/troubleshooting.md)
- [GitHub Actions](docs/github-actions.md)
- [Maintenance](docs/maintenance.md)
- [Comparisons — why kind-ocp instead of OpenShift, ROSA-HCP, CRC, MicroShift, MINC, SNO, or plain kind?](docs/comparisons.md)
- [Roadmap and design records — maintainers](docs/PLAN.md)

Examples: [Strimzi](examples/strimzi) (Kafka operators with
cross-cluster replication) and [StackRox](examples/stackrox) (Central
on one cluster, Sensors on the others).

License: [Apache-2.0](LICENSE).
