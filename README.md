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

The quick start needs:

- a running Docker daemon and the `docker` CLI on PATH;
- the buildx CLI plugin, for the layers that build images
  (scc-admission, route-shim, monitoring) — nothing, under profile
  `minimal`;
- `kubectl`, for the inspection commands below.

A command that needs a missing prerequisite aborts with what to
fix: every command checks the Docker CLI and daemon, and `create`
requires the buildx plugin only when a selected layer builds
images.

```sh
$ curl -fsSL https://raw.githubusercontent.com/guzalv/kind-ocp/main/install.sh | bash
kind-ocp installed to /Users/myuser/.local/bin/kind-ocp

$ ko="$HOME/.local/bin/kind-ocp"
$ ${ko} create
... # Some logs removed for clarity
time=2026-12-09T11:43:21.239+01:00 level=INFO msg="created kind cluster" cluster=kind-ocp-1
time=2026-12-09T11:43:37.408+01:00 level=INFO msg="applied layer" cluster=kind-ocp-1 layer=config-openshift
time=2026-12-09T11:43:37.417+01:00 level=INFO msg="applied layer" cluster=kind-ocp-1 layer=node-labels
time=2026-12-09T11:43:46.779+01:00 level=INFO msg="applied layer" cluster=kind-ocp-1 layer=olm
time=2026-12-09T11:43:55.833+01:00 level=INFO msg="applied layer" cluster=kind-ocp-1 layer=openshift-api-crds
time=2026-12-09T11:43:57.989+01:00 level=INFO msg="applied layer" cluster=kind-ocp-1 layer=platform-objects
time=2026-12-09T11:44:04.332+01:00 level=INFO msg="applied layer" cluster=kind-ocp-1 layer=scc-admission
time=2026-12-09T11:44:14.590+01:00 level=INFO msg="applied layer" cluster=kind-ocp-1 layer=service-ca
time=2026-12-09T11:44:57.375+01:00 level=INFO msg="applied layer" cluster=kind-ocp-1 layer=machine-config
time=2026-12-09T11:46:56.665+01:00 level=INFO msg="applied layer" cluster=kind-ocp-1 layer=monitoring
created kind-ocp-1 (context kind-kind-ocp-1, profile full, 10 layer(s))
kubeconfig: kind-ocp kubeconfig <name> --config '' --prefix kind-ocp --state-root /Users/myuser/.local/state/kind-ocp

# Cluster is ready. Example commands
$ export KUBECONFIG="$("${ko}" kubeconfig kind-ocp-1)"
$ kubectl get nodes
NAME                       STATUS   ROLES                         AGE   VERSION
kind-ocp-1-control-plane   Ready    control-plane,master,worker   10m   v1.36.4

$ kubectl -n openshift-marketplace get packagemanifests
NAME         CATALOG                                           AGE
prometheus   Prometheus Operator (kind-ocp monitoring layer)   13m

$ "${ko}" verify
CLUSTER      CHECK                      STATUS   DETAIL
kind-ocp     cluster-count              PASS     all 1 cluster(s) the last create expected are in the inventory
kind-ocp-1   nodes-ready                PASS     1 node(s) Ready
kind-ocp-1   layer:config-openshift     PASS
kind-ocp-1   layer:node-labels          PASS
kind-ocp-1   layer:olm                  PASS
kind-ocp-1   layer:openshift-api-crds   PASS
kind-ocp-1   layer:platform-objects     PASS
kind-ocp-1   layer:scc-admission        PASS
kind-ocp-1   layer:service-ca           PASS
kind-ocp-1   layer:machine-config       PASS
kind-ocp-1   layer:route-shim           PASS
kind-ocp-1   layer:monitoring           PASS
kind-ocp-1   cross-cluster-nodeport     SKIP     no other verified cluster in this prefix; the check needs at least two clusters
all checks passed

$ "${ko}" delete
time=2026-12-09T12:01:22.843+01:00 level=INFO msg="Deleted nodes: [\"kind-ocp-1-control-plane\"]"
time=2026-12-09T12:01:22.843+01:00 level=INFO msg="deleted kind cluster" cluster=kind-ocp-1
deleted kind-ocp-1
```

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
