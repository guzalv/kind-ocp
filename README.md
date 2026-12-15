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

Paste the whole block into one shell. It installs kind-ocp, writes
the recipe config, creates one cluster, asserts, verifies, and
deletes.

```sh
curl -fsSL https://raw.githubusercontent.com/guzalv/kind-ocp/main/install.sh | bash
ko="$HOME/.local/bin/kind-ocp"

# One cluster with the OpenShift API data surface: the
# config.openshift.io singletons plus the real OpenShift platform
# CRDs that supersede their placeholders. No layer builds an image;
# no operator payload is pulled.
cat > kind-ocp.yaml <<'EOF'
count: 1
profile: api-surface
profiles:
  api-surface:
    layers: [config-openshift, openshift-api-crds]
EOF

"${ko}" create --config kind-ocp.yaml
export KUBECONFIG="$("${ko}" kubeconfig kind-ocp-1)"

# One assertion plain kind cannot answer: the real config.openshift.io
# API group serving the Infrastructure singleton with
# status.platformStatus — the field OpenShift-detecting components
# (StackRox Sensor among them) read.
kubectl get infrastructure cluster -o jsonpath='{.status.platformStatus.type}{"\n"}'

"${ko}" verify --config kind-ocp.yaml
"${ko}" delete --config kind-ocp.yaml
unset KUBECONFIG
```

The assertion prints `None`. `verify` reports every check PASS
(one SKIP: the cross-cluster check needs a second cluster), and
`delete` removes the cluster and the state tree under it.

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
