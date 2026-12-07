# kind-ocp reference

What kind-ocp applies, how it is configured, and what it does and
does not prove. For recovery paths see
[troubleshooting](troubleshooting.md); for CI usage see
[github-actions.md](github-actions.md).

## The layers

`create` builds each cluster as a plain kind cluster, then applies the
configured layers in order. Profile `full` (the default) applies all
nine. Profile `minimal` applies none — a plain kind cluster. A custom
profile selects any subset, and per-cluster overrides can run one
cluster differently.

| # | Layer | What it applies | What verify checks |
|---|---|---|---|
| 1 | `config-openshift` | 13 `config.openshift.io` CRDs and the APIServer, Infrastructure, and ClusterVersion singletons | `Infrastructure/cluster` readable with `status.platformStatus` |
| 2 | `node-labels` | `node-role.kubernetes.io/master=""` on control-plane nodes (the value OLM's CSV nodeSelectors match) | every control-plane node carries the label |
| 3 | `olm` | upstream OLM, digest-verified release manifests, pinned catalog | both deployments Available; `operators.coreos.com/v1alpha1` served |
| 4 | `openshift-api-crds` | the real OpenShift CRDs, fetched at create time over HTTPS from the `openshift/api` commit go.mod pins, digest-verified, cached per state root | every CRD Established with the real schema |
| 5 | `platform-objects` | platform singletons and the standard SCC set, regenerated from pinned upstream commits | the SCC set, the control-plane ConfigMaps, populated singleton status |
| 6 | `scc-admission` | a Go mutating webhook emulating SCC UID injection (see below) | a probe pod in a watched namespace runs with the injected UID |
| 7 | `service-ca` | the origin service-ca-operator rendered verbatim from its pinned upstream manifests, installed CVO-less | deployments Available; the ClusterOperator Available=True, Degraded=False; the published CA valid; the serving-cert annotation contract live |
| 8 | `route-shim` | a Go controller giving Routes a NodePort exposure path (one NodePort Service per Route, owned by the Route) | a throwaway Route is fetched back through its NodePort, then cleaned up |
| 9 | `monitoring` | the `monitoring.coreos.com/v1` CRDs, the prometheus operator through a pinned OLM catalog, one kind-scale Prometheus in `openshift-monitoring` | the exporter scraped through a chart-shaped ServiceMonitor; a rule group loaded and evaluated; the web listener closed to workloads |

Notes on individual layers:

- **scc-admission** is an *emulation*, not an implementation, of
  OpenShift SCC admission. It defaults `runAsUser`, `runAsGroup`, and
  `fsGroup` on pod creates in its watched namespaces, each only where
  the pod left it unset; an explicit `runAsUser` always wins. It never
  denies a pod, and it does not evaluate `runAsNonRoot` (the pod-side
  gate that pairs with it in real OpenShift). Its default watched
  namespaces are `scc-probe` and `openshift-service-ca` (the
  service-ca layer's operand, whose pods need a UID injected to run);
  an override replaces the whole list. The webhook's `failurePolicy`
  is `Ignore` — a wedged webhook degrades to OpenShift-absent behavior
  rather than blocking pod creation.
- **service-ca** mints service-serving-cert secrets (the
  `service.beta.openshift.io/serving-cert-secret-name` annotation
  contract). Operators must reserve both service-ca namespaces for
  admins and managed components: the upstream manifests grant the
  operator cluster-admin and enforce no admin-only namespace boundary
  (the deliberate upstream grant is what CVE-2026-92828 tracks), and
  the operand mounts the cluster's signing key.
- **monitoring** closes the Prometheus instance's web listener to
  workloads with a default-deny NetworkPolicy on the governing
  Service's pod set. The pinned operand's CVE-2026-42154 has no fixed
  release inside the pinned operator's matrix; the boundary is the
  compensating control, and verify proves it live.
- **route-shim** boundaries are under
  [Scope and limitations](#scope-and-limitations).

Adding a layer is one package under `internal/layers/` plus one
registration line; the provisioning loop never changes.

## Configuration

Config file (YAML, passed with `--config` or `KIND_OCP_CONFIG`), env
(`KIND_OCP_PREFIX`, `KIND_OCP_COUNT`, `KIND_OCP_PROFILE`), and flags
(`--prefix`, `--count`, `--profile`, `--state-root`) resolve in that
order: flag over env over file over default. Only the winning value of
each key is parsed. `--config ''` disables file lookup entirely — it
is what makes the commands kind-ocp prints paste-safe.

```yaml
prefix: kind-ocp            # clusters are <prefix>-<i>; contexts kind-<name>
count: 2
profile: full               # full | minimal | a custom profile below
kindNodeImage: kindest/node:v1.36.4@sha256:099e…   # digest-pinned default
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
  olm:
    version: v0.46.0
  scc-admission:
    watchedNamespaces: [scc-probe, openshift-service-ca]
    runAsUser: 1001
```

Unknown keys, unknown layers in profiles, `count: 0`, and overrides
for ungenerated cluster names are validation errors. `delete`,
`list`, `verify`, and `kubeconfig` never read create-only values, so a
create-only mistake never blocks cleanup.

The pinned external inputs behind these defaults, and how to override
or bump each, are in
[maintenance.md](maintenance.md#defaults-and-pins).

## Create, state, and verify

- `create` validates everything up front, then runs cluster 1 alone
  (it establishes the shared kind network and pulls the node image)
  and clusters 2..N concurrently. Failures name the cluster and step
  and keep the clusters in place, with the exact cleanup command
  printed.
- State lives under
  `${XDG_STATE_HOME:-~/.local/state}/kind-ocp/<prefix>/` — kubeconfigs
  (cluster-admin credentials) at 0600, the tree 0700, verified on
  every access: ownership, privacy, and no symlinks, with macOS
  extended ACLs checked too.
- Every record carries the cluster's instance ID (the kube-system
  namespace UID); a same-named replacement cluster is never trusted.
- `verify` runs global checks (nodes Ready, cross-cluster NodePort
  reachability through the shared network) plus every enabled layer's
  check, one PASS/FAIL/SKIP line per check, and exits non-zero when
  any check fails. With no cluster names it also asserts the persisted
  cluster count: a cluster whose container and record both vanished
  FAILs by name.

## What is proven

- The **Compliance Operator proof** — the tagged integration suite,
  never reachable from `create` — installs a real Compliance Operator
  through OLM from a catalog committed in this repo (every image
  digest-pinned) and waits for real scan results: ProfileBundles
  `VALID`, one `ocp4-cis` scan with PASS and FAIL
  ComplianceCheckResults.
- The **service-ca check** proves the serving-cert annotation contract
  live on every full-profile cluster: an annotated Service's minted
  secret chains cryptographically to the published CA, and an
  annotated ConfigMap's injected bundle anchors it — from a fixture
  namespace the check removes before returning.
- The **[Strimzi example](../examples/strimzi)** deploys the Strimzi
  Kafka operator through OLM from its own pinned community catalog on
  every cluster and proves cross-cluster MirrorMaker 2 replication end
  to end: a topic produced on cluster 1's source Kafka is readable
  from every target cluster's own Kafka.
- The **[StackRox example](../examples/stackrox)** deploys Central on
  one cluster and Sensor on the others and proves deployment,
  cross-cluster NodePort reachability, and Sensors registered and
  reporting HEALTHY in Central.

Not proven: CA rotation on the service-ca layer (the automated
13-month rotation and intermediate-CA bridge are untested; the initial
signing path is what the check proves); the StackRox charts'
authenticated ServiceMonitor TLS scrape against the platform's
cluster-monitoring client certs (the substrate mints no such client
certs, so the monitors are created but never scraped); and a
Central-driven scan-to-results round trip (no test drives a scan from
Central — the scans in the proofs are operator-driven).

## Scope and limitations

- **Not OpenShift.** No OAuth, console, marketplace, image builds,
  MachineConfig remediation, OpenShift routing, or integrated image
  registry. The `Route` API is served (the real CRD, digest-verified)
  and a Route carries real reachability — but through the route-shim:
  no router-side TLS termination (`edge` Routes are refused; a
  `reencrypt` Route is admitted with passthrough semantics, so the
  client sees the backend's own certificate), the published host is a
  name only (no DNS resolves it; the reachable address is the
  NodePort), and nothing stands between Route creation and exposure
  the way the router's admission and cluster network policy do on a
  real cluster. The registry's operator and API are not applied at
  all. `rhcos4-*` node scans cannot work on kind nodes.
- No StackRox or Compliance Operator deployment as product
  functionality (examples and verification only). Consumers own their
  e2e test suites.
- No cluster upgrades or Kubernetes version management beyond what
  kind provides.
- Docker only today. The runtime boundary (`provider.ImageBuilder` and
  friends) does not assume Docker; a podman implementation is a
  follow-up.
- kind-as-library is pinned (`sigs.k8s.io/kind v0.33.0`); its API is
  less stable than a CLI's, contained by the thin provider wrapper.
- Linux host tunings (inotify instance limits) are best-effort with a
  warning; on macOS they are notes.
- `kubectl get scc` does not work: the pinned upstream SCC CRD
  declares no `shortNames`, and adding one would diverge from the
  digest-verified bytes kind-ocp applies. Use the full resource name:
  `kubectl get securitycontextconstraints`.

## Resource budget

Measured on the development machine (Apple M4 Pro, Docker Desktop
with 14 CPUs and 7.65 GiB RAM): `create --count 1` with profile
`full` and images cached takes about 2 minutes (2026-12-07); `delete`
under 1 second. Idle, each cluster costs about **1.8–2.0 GiB RAM**,
8–20 % of one CPU, and **~1.8 GB** of in-node containerd storage
(etcd, logs, and the images every fresh node pulls). The pinned node
image (~1.3 GB) and the three locally built layer images
(scc-admission, route-shim, monitoring exporter, ~43 MB together) are
shared once per daemon.

`--count` is hard-capped at 64; create refuses a larger count up
front. The daemon's CPU, RAM, and disk — not the cap — are the
practical limit. Check `docker system df` before raising the count.
