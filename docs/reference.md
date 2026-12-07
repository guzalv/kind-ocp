# kind-ocp reference

For recovery paths see [troubleshooting](troubleshooting.md); for CI
usage see [github-actions.md](github-actions.md).

## The layers

`create` builds each cluster as a plain kind cluster, then applies the
configured layers in order. Profile `full` (the default) applies all
nine. Profile `minimal` applies none — a plain kind cluster. A custom
profile selects any subset, applied in registry order — the
dependency-safe order of the table below, not the listed order — and
per-cluster overrides can run one cluster differently. The subset
contains exactly the layers it names: prerequisites are not added
automatically. `olm` needs `node-labels`; `platform-objects`,
`route-shim`, and `service-ca` need `openshift-api-crds`; `service-ca`
also needs `config-openshift` (its preconditions read the
ClusterVersion singleton that layer applies), `node-labels` (both of
its Deployments select the master node label, checked at preflight),
and `scc-admission` (its operand pods rely on the UID injection);
`monitoring` installs through `olm`. route-shim admits a hostless
Route only when `IngressController/default` in
`openshift-ingress-operator` carries a `spec.domain` — the object
`platform-objects` applies. The shim reads the object, not the
profile: without the domain it refuses the Route (`Admitted=False`,
reason `NoDomainSource`). route-shim's own verify probe sets an
explicit host, so it does not test hostless admission.

| # | Layer | What it applies | What verify checks |
|---|---|---|---|
| 1 | `config-openshift` | the 13 `config.openshift.io` CRDs as placeholders (superseded by the real schemas in `openshift-api-crds`) and the APIServer, Infrastructure, and ClusterVersion singletons | `Infrastructure/cluster` readable with `status.platformStatus` |
| 2 | `node-labels` | `node-role.kubernetes.io/master=""` on control-plane nodes (the value OLM's CSV nodeSelectors match) | every control-plane node carries the label |
| 3 | `olm` | upstream OLM: the default release's manifests, verified against reviewed SHA-256 digests (a version override has no reviewed digest); the catalog-operator's registry image pinned, the release's community CatalogSource dropped | both deployments Available; `operators.coreos.com/v1alpha1` served |
| 4 | `openshift-api-crds` | the real OpenShift CRDs, fetched at create time over HTTPS from the `openshift/api` commit go.mod pins, digest-verified, cached under the prefix's state directory | every CRD Established and carrying the real schema's shape — properties defined, no unknown fields preserved — not the placeholder's; the served schema is the check, not the pinned bytes |
| 5 | `platform-objects` | platform singletons and the standard SCC set, regenerated from pinned upstream commits | the SCC set, the control-plane ConfigMaps, populated singleton status |
| 6 | `scc-admission` | a Go mutating webhook emulating SCC UID injection (see below) | a probe pod in a watched namespace runs with the injected UID |
| 7 | `service-ca` | upstream service-ca-operator, installed without the CVO | deployments Available; the ClusterOperator Available=True, Degraded=False; the published CA valid; the serving-cert annotation contract live — an annotated Service's minted secret chains to the published CA, and an annotated ConfigMap's injected bundle is that CA and anchors the certificate |
| 8 | `route-shim` | a Go controller giving Routes in its watched namespaces a NodePort exposure path (one NodePort Service per Route, owned by the Route) | in each watched namespace, a temporary Route is fetched back through its NodePort, then cleaned up |
| 9 | `monitoring` | the `monitoring.coreos.com/v1` CRDs, the prometheus operator through a pinned OLM catalog, one Prometheus in `openshift-monitoring` | the exporter scraped through a chart-shaped ServiceMonitor; a rule group loaded and evaluated; a probe pod in another namespace cannot connect to the web listener |

- **scc-admission** is an *emulation*, not an implementation, of
  OpenShift SCC admission. It reads only pod-level
  `spec.securityContext` on pod creates in its watched namespaces.
  When that field sets `runAsUser`, the pod is left untouched.
  Otherwise the webhook sets `runAsUser` and fills `runAsGroup` and
  `fsGroup` where the pod left them unset. It never denies a pod,
  and it does not evaluate `runAsNonRoot` (the pod-side gate that
  pairs with it in real OpenShift). Its default
  watched namespaces are `scc-probe` and `openshift-service-ca` (the
  service-ca layer's operand, whose pods need a UID injected to run);
  an override replaces the whole list. The webhook's `failurePolicy`
  is `Ignore`: a failed webhook call does not block pod creation —
  the pod is admitted unmutated.
- **service-ca** mints service-serving-cert secrets (the
  `service.beta.openshift.io/serving-cert-secret-name` annotation
  contract). Reserve both of its namespaces — `openshift-service-ca`
  and `openshift-service-ca-operator` — for admins and managed
  components: the upstream manifests grant the operator cluster-admin
  and enforce no admin-only namespace boundary, and the operand
  mounts the cluster's signing key.
- **monitoring**'s NetworkPolicy provides default-deny ingress for
  the governing Service's pod set. Verify checks that policy and
  probes from one unrelated workload; another policy can allow
  ingress for other sources without changing either result, so
  restrict who can write NetworkPolicies in `openshift-monitoring`.
- **route-shim** boundaries are under
  [Scope and limitations](#scope-and-limitations).

## Configuration

Config file (YAML, passed with `--config` or `KIND_OCP_CONFIG`), env
(`KIND_OCP_PREFIX`, `KIND_OCP_COUNT`, `KIND_OCP_PROFILE`), and flags
(`--prefix`, `--count`, `--profile`, `--state-root`) resolve in that
order: flag over env over file over default. The whole file is decoded
before any value is overlaid, so a file that fails to decode — a YAML
syntax error, an unknown field outside the per-layer settings (those
are decoded when the layer applies), a value of the wrong type such
as `count: not-a-number` — fails every command, `list` and `delete`
included. `--count` and `--profile` are read by `create` alone: the
other commands never read their flag values or their env variables, so
a malformed `KIND_OCP_COUNT` is ignored by them. Flag syntax is still
parsed on every command — `--count=abc` fails `list` too. For
`create`, an env value is skipped only when its flag was passed: a
malformed `KIND_OCP_COUNT` does not fail a run that passes a valid
`--count`. A file value is always decoded, overridden or not.
`--config ''` disables file lookup entirely — it is what
makes the commands kind-ocp prints paste-safe.

```yaml
prefix: kind-ocp            # clusters are <prefix>-<i>; contexts kind-<name>
count: 2
profile: full               # full | minimal | a custom profile below
kindNodeImage: ""           # default: the pinned node image in config/defaults.go
stateRoot: ""               # default: ${XDG_STATE_HOME:-~/.local/state}/kind-ocp
timeouts:
  nodeReady: 5m
clusters:                   # per-cluster overrides, keyed by full cluster name
  kind-ocp-1:
    profile: minimal        # e.g. the co-located Central pattern
profiles:                   # custom profiles
  olm-only:
    layers: [olm, node-labels]
layers:                     # per-layer settings; each layer documents its own
  scc-admission:
    watchedNamespaces: [scc-probe, openshift-service-ca]
    runAsUser: 1001
```

Wherever the service-ca layer also applies, keep
`openshift-service-ca` in `watchedNamespaces`: that layer's operand
pods need a UID injected at admission, and a rollout without it
fails naming this cause.

`create` validates up front: `count` between 1 and 64, a positive
`timeouts.nodeReady`, custom profiles
that shadow neither `full` nor `minimal`, layer lists that name only
registered layers (in every defined profile, selected or not), and
cluster overrides that reference generated names only. Per-layer
settings are decoded when the layer applies, so a bad layer setting
can fail after the cluster is provisioned. `delete`, `list`, `verify`,
and `kubeconfig` skip create's up-front validation, but still decode
the config file and parse flag syntax; `verify` also decodes the
settings of the layers it checks, so a bad layer setting can fail
verify too.

The pinned external inputs behind these defaults, and each one's
bump procedure, are inventoried by `make check-pins` — see
[maintenance.md](maintenance.md#defaults-and-pins).

## Create, state, and verify

- `create` runs cluster 1 alone (it establishes the shared kind
  network and pulls the node image) and clusters 2..N concurrently.
- State lives under
  `${XDG_STATE_HOME:-~/.local/state}/kind-ocp/<prefix>/` — kubeconfigs
  (cluster-admin credentials) at 0600, directories 0700. Every access
  verifies the path it uses, from the filesystem root down. The
  per-prefix directory and everything below it must be caller-owned,
  private, and symlink-free, with macOS extended ACLs checked too.
  Its ancestors — the state root included — may be shared and may be
  symlinks, each checked and resolved hop by hop.
- Each record binds to the cluster's instance ID (the kube-system
  namespace UID) once the nodes are Ready and before any layer
  applies. `create` refuses to reuse a same-named cluster that is a
  different instance, and `verify` fails its `instance-id` check on
  the same mismatch. The `kubeconfig` command does not check
  instance identity.

## Scope and limitations

- **Not OpenShift.** No OAuth, console, marketplace, image builds,
  MachineConfig remediation, OpenShift routing, or integrated image
  registry. The registry's operator and API are not applied at all.
  `rhcos4-*` node scans cannot work on kind nodes.
- **Route exposure runs through route-shim, not a router.** The
  `Route` CRD is the real one, digest-verified. The shim reconciles
  Routes only in the namespaces `layers.route-shim.watchedNamespaces`
  lists — `default` alone unless overridden. There is no
  router-side TLS termination: `edge` Routes are refused, and a
  `reencrypt` Route is admitted with passthrough semantics, so the
  client sees the backend's own certificate. The shim does not
  configure DNS — a client reaches the Route through a node IP and
  the NodePort of the Service it owns. The verify probe fetches from
  a pod inside the cluster, so a passing verify does not prove that
  path reachable from outside the cluster.
- No StackRox or Compliance Operator deployment as product
  functionality (examples and verification only).
- verify proves the service-ca layer's initial signing path, not CA
  rotation.
- The substrate mints no cluster-monitoring client certificates, so
  the StackRox charts' authenticated ServiceMonitor TLS scrape never
  runs (the monitors are created but never scraped), and no test
  drives a scan from Central — the scans that run are
  operator-driven ([the example's own
  scope](../examples/stackrox#what-this-run-proves--and-what-it-does-not)).
- No cluster upgrades or Kubernetes version management beyond what
  kind provides.
- Docker is the only supported runtime.
- kind is consumed as a pinned Go library (`sigs.k8s.io/kind`, see
  go.mod), not through the kind CLI.
- Linux host tunings (inotify instance limits) are best-effort with a
  warning; on macOS they are notes.
- `kubectl get scc` does not work — see
  [troubleshooting](troubleshooting.md#kubectl-get-scc-does-not-work).

## Building from source

Build the CLI from a checkout with a Go toolchain at least as new as
the `go` directive in [go.mod](../go.mod): `go build ./cmd/kind-ocp`.
The install line and the release binaries need no Go toolchain.

On macOS, cgo must be enabled in the build: a darwin build without
cgo cannot check the state tree's extended ACLs and refuses state
access. Go defaults cgo off when no C compiler is on PATH, so on a
checkout without the macOS SDK and C toolchain (Xcode Command Line
Tools) build explicitly: `CGO_ENABLED=1 go build ./cmd/kind-ocp`.
