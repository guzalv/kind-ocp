# kind-ocp reference

For recovery paths see [troubleshooting](troubleshooting.md); for CI
usage see [github-actions.md](github-actions.md).

## The layers

`create` builds each cluster as a plain kind cluster, then applies the
configured layers in order. Profile `full` (the default) applies
every layer. Profile `minimal` applies none — a plain kind cluster. A custom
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
`machine-config` needs `openshift-api-crds` (its thirteen CRD
prerequisites, checked Established at preflight), `node-labels` (its
operator and controller Deployments select the master node label),
and `service-ca` (its operand Services' serving-cert annotations
mint their secrets from the CA that layer publishes);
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
| 3 | `olm` | upstream OLM: the release's two manifests, verified against reviewed SHA-256 digests — the compiled table for the default release, the `crdManifestsDigest`/`olmManifestsDigest` settings a non-default version must carry; the catalog-operator's registry image pinned, the release's community CatalogSource dropped | both deployments Available; `operators.coreos.com/v1alpha1` served |
| 4 | `openshift-api-crds` | the real OpenShift CRDs, fetched at create time over HTTPS from the `openshift/api` commit go.mod pins, digest-verified, cached under the prefix's state directory | every CRD Established and carrying the real schema's shape — properties defined, no unknown fields preserved — not the placeholder's; the served schema is the check, not the pinned bytes |
| 5 | `platform-objects` | platform singletons and the standard SCC set, regenerated from pinned upstream commits | the SCC set, the control-plane ConfigMaps, populated singleton status |
| 6 | `scc-admission` | a Go mutating webhook emulating SCC UID injection (see below) | a probe pod in a watched namespace runs with the injected UID |
| 7 | `service-ca` | the OKD payload's service-ca-operator, installed without the CVO | deployments Available; the ClusterOperator Available=True, Degraded=False; the published CA valid; the serving-cert annotation contract live — an annotated Service's minted secret chains to the published CA, and an annotated ConfigMap's injected bundle is that CA and anchors the certificate |
| 8 | `machine-config` | the OKD payload's machine-config-operator rendered from its own pinned upstream install/ manifests, every running image digest-pinned, installed CVO-less (the layer applies what the operator needs beyond its manifests: the global-config singletons, the FeatureGate status entry, the namespaces, the pull-secret) | the `machineconfiguration.openshift.io/v1` API served; the operator and controller Deployments Available at the pinned image; the daemon and server DaemonSets deployed, the kube-rbac-proxy sidecar compared by image against the pin on the pod templates of both workloads that carry it — the controller Deployment and the daemon DaemonSet — and proven Running on those workloads' own live pods; the master and worker pools Managed with rendered MachineConfigs from exactly the pinned controller; a probe-owned custom pool driven through its full lifecycle and removed; the ClusterOperator's conditions recorded — Degraded is this substrate's expected state, never required healthy |
| 9 | `route-shim` | a Go controller giving Routes in its watched namespaces a NodePort exposure path (one NodePort Service per Route, owned by the Route) | in each watched namespace, `verify` fetches the expected HTTP response through a temporary Route's NodePort, then removes the probe resources |
| 10 | `monitoring` | the `monitoring.coreos.com/v1` CRDs, the prometheus operator through a pinned OLM catalog, one Prometheus in `openshift-monitoring` | the exporter scraped through a chart-shaped ServiceMonitor; a rule group loaded and evaluated; a probe pod in another namespace cannot connect to the web listener |

- **scc-admission** is an *emulation*, not an implementation, of
  OpenShift SCC admission. It reads only pod-level
  `spec.securityContext` on pod creates in its watched namespaces.
  When that field sets `runAsUser`, the pod is left untouched.
  Otherwise the webhook sets `runAsUser` and fills `runAsGroup` and
  `fsGroup` where the pod left them unset. It never denies a pod,
  and it does not evaluate `runAsNonRoot` (the pod-side gate that
  pairs with it in real OpenShift). Its default
  watched namespace is `scc-probe` alone; wherever the applied
  composition includes the `service-ca` layer, that layer's operand
  namespace `openshift-service-ca` is appended to the effective list
  automatically (its pods need a UID injected to run), and an
  override replaces only the user part of the list. The webhook's
  `failurePolicy`
  is `Ignore`: a failed webhook call does not block pod creation —
  the pod is admitted unmutated.
- **service-ca** mints service-serving-cert secrets (the
  `service.beta.openshift.io/serving-cert-secret-name` annotation
  contract). Reserve both of its namespaces — `openshift-service-ca`
  and `openshift-service-ca-operator` — for admins and managed
  components: the upstream manifests grant the operator cluster-admin
  and enforce no admin-only namespace boundary, and the operand
  mounts the cluster's signing key.
- **service-ca** and **machine-config** deploy the OKD stable
  stream's release `5.0.0-okd-scos.10`, and their pins are the
  payload's own: the check-pins binding entry proves the chain live —
  the updates.okd.io stable-5.0 graph names the tracked payload
  (`quay.io/okd/scos-release@sha256:5832475a…`), that payload's
  image-references map the components to their public source commits
  and image digests, and the deployed operator images
  (`quay.io/okd/scos-content@sha256:e830d67b…` service-ca,
  `sha256:8726f93d…` machine-config) must equal them. The one
  deliberate exception is the machine-config layer's kube-rbac-proxy
  sidecar: it keeps the brancz v0.23.1 pin, a recorded security
  decision (PLAN §17; the bump procedure and its re-decision rule
  live in [maintenance.md](maintenance.md#defaults-and-pins)). Both
  layers' operator images and that sidecar are overridable by config,
  digest-only — see
  [Configuration](#configuration). A `kubeRbacProxy` override is the
  one that bypasses the recorded brancz decision: the consumer
  chooses it, and nothing re-evaluates the security record against
  the overridden image. It also moves every rendered MachineConfig's
  name — the render hashes the sidecar pin — so a cluster re-created
  with a different sidecar digest carries differently named rendered
  configurations.
- **monitoring**'s NetworkPolicy provides default-deny ingress for
  the governing Service's pod set. Verify checks that policy and
  probes from one unrelated workload; another policy can allow
  ingress for other sources without changing either result, so
  restrict who can write NetworkPolicies in `openshift-monitoring`.
- **route-shim** boundaries are under
  [Scope and limitations](#scope-and-limitations).

## Configuration

The whole config file is decoded before any value is overlaid, so a
file that fails to decode — a YAML syntax error, an unknown field
outside the per-layer settings, a value of the wrong type such as
`count: not-a-number` — is rejected by any operation that loads the
file, even one that ignores or overrides the field: `delete` does
not read `count`, and `create --count 3` cannot override it.
`--config ''` disables file lookup entirely — it is what makes the
commands kind-ocp prints paste-safe.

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
    workers: 1              # opt-in worker nodes (default 0: the single-node shape)
profiles:                   # custom profiles
  olm-only:
    layers: [olm, node-labels]
layers:                     # per-layer settings
  olm:
    version: v0.46.0        # default; a non-default version needs the digests below
    crdManifestsDigest: "0123…"   # only valid with a non-default version
    olmManifestsDigest: "0123…"   # only valid with a non-default version
  scc-admission:
    watchedNamespaces: [scc-probe]
    runAsUser: 1001
  machine-config:
    images:                  # digest-only overrides; defaults are the compiled pins
      operator: quay.io/your-registry/mco@sha256:<64-hex>
      kubeRbacProxy: quay.io/your-registry/kube-rbac-proxy@sha256:<64-hex>
  service-ca:
    images:
      operator: quay.io/your-registry/sco@sha256:<64-hex>
```

Wherever the `service-ca` layer also applies, `openshift-service-ca`
is part of the effective `watchedNamespaces` automatically: that
layer's operand pods need a UID injected at admission, and an
override that omits the name does not remove it (the override
replaces only the user part of the list). The effective list is
deduplicated in order — a name repeated in the override appears
once.

The `olm` layer's version override is reproducible by construction:
the release's two manifest files (`crds.yaml`, `olm.yaml`) are applied
with cluster-admin credentials, and GitHub release assets are mutable
under a tag, so every fetch is verified against reviewed SHA-256
digests before anything is decoded or applied. The default release is
verified against the compiled, reviewed table; a non-default `version`
must carry both `crdManifestsDigest` and `olmManifestsDigest` — bare
64-lowercase-hex sha256 values of the two files — or the settings are
refused with the remedy. Digest settings beside the default version
are refused too: that release already has the compiled review, and an
ignored setting is never the answer.

The `machine-config` and `service-ca` layers' `images` maps are the
escape hatch for consumers with restricted networks or their own
registries. Every value must be an exact digest reference,
`repository@sha256:<64 lowercase hex>`; a floating tag, a bare
repository, or a malformed digest is a validation error naming the
layer and key, and an unknown key under the section is an error
too. Tags are refused by design — the same policy as every other
pin: a drifted tag fails silently while a dead digest fails loudly.
(`repository:tag@sha256:…` is accepted; the digest is the pull
spec.) `machine-config`'s `operator` key reaches the operator
Deployment, its `--operator-image` arg, and the images.json entry
that drives every operand the operator self-applies;
`kubeRbacProxy` reaches the images.json entry rendered into the
controller and daemon pods and every rendered node MachineConfig;
`service-ca`'s `operator` reaches the operator Deployment, its
`CONTROLLER_IMAGE` env (the operand runs the same image), and the
synthetic ClusterVersion status.

The effective image — the override where configured, the compiled
pin otherwise — is what the layer applies everywhere the image runs
and what `verify` asserts: the applied manifests, the pre-pulled
images, the ClusterVersion status, and every image check derive
from it. `create` and `verify` must therefore run with the same
configuration: an overridden cluster verified with the default
config fails naming the drift, and the reverse. Nothing scans an
overridden executable — the scan discipline in
[maintenance.md](maintenance.md#defaults-and-pins) covers the
compiled defaults; an override is the consumer's trust decision,
and a non-pullable override fails the rollout naming it.

`create`'s digest preflight proves a pinned digest still resolves at
its registry before anything is provisioned, converting a dead-digest
rollout failure into a fast refusal naming the layer, the reference,
and the remedy. The probe covers the layers selected on the plans
that will provision a fresh cluster: an override set for a layer no
selected plan includes is never read, because it cannot affect this
create. The proof is a manifest read — it proves the registry serves
a manifest for the exact digest, not that the rollout will succeed;
a pull that fails after the manifest answers still fails at rollout.
The preflight reads the reviewed registries only — quay.io, ghcr.io,
and Docker Hub. An override on any other host (your own registry, a
mirror) is never read: the config file that names it
is not a review of its host, so no request leaves the machine, and
the pin stays advisory — a warning, never a refusal — because the
machine running kind-ocp may reach a registry the kind nodes cannot,
and the reverse. Every override must be a pullable image name — the
pullers' reference grammar — or the create refuses it before any
request.

`create` validates up front: `count` between 1 and 64, a positive
`timeouts.nodeReady`, custom profiles
that shadow neither `full` nor `minimal`, layer lists that name only
registered layers (in every defined profile, selected or not), `layers`
sections that name only registered layers, and cluster overrides that
reference generated names only. A selected layer's settings are
decoded — strictly, with the layer's defaults pre-filled — before
anything is provisioned, so a bad layer setting fails create with zero
provisioner calls; unselected layers' settings are decoded when the
layer applies, and `verify` decodes the settings of the layers it
checks. The `olm` layer's digest rule is one such setting: a
non-default version without both manifest digests, digest settings
beside the default version, or a malformed digest fails create at
plan time, before any state exists. A composition missing a
prerequisite is refused naming the
missing layer: `platform-objects`, `route-shim`, `service-ca`, and
`machine-config` require `openshift-api-crds` (the real openshift/api
CRDs), `service-ca` additionally requires `scc-admission` (its operand
pods need the SCC UID injection at admission), `machine-config`
additionally requires `node-labels` and `service-ca` (the master node
label and the serving-cert secrets), and `monitoring` requires `olm`
(it installs through OLM). kind-ocp never adds a layer the config did
not select. `delete`, `list`, and
`kubeconfig` skip create's up-front validation.

The pinned external inputs behind these defaults, and each one's
bump procedure, are inventoried by `make check-pins` — see
[maintenance.md](maintenance.md#defaults-and-pins).

## Create, state, and verify

- `create` provisions all clusters in one concurrent wave. A failure
  in any cluster stops nothing: the wave runs to completion and one
  aggregate error names every failing cluster and step, in cluster
  order. The Go API returns the successful clusters' records
  alongside that error; the CLI prints the error and its cleanup
  hint only.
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
- `list -o json` emits one object per cluster — the table's fields
  plus `kubeconfig`, the path of the kubeconfig copy in kind-ocp's
  state directory, or null when no copy exists. An unmanaged cluster
  can hold a copy: one `kind-ocp kubeconfig NAME` exported (that
  export creates no record), or one left behind when a managed
  cluster's record was lost. The `kubeconfig` command re-exports from
  the live cluster when the copy is missing; the JSON value does not
  promise an existing file, and `list` never re-exports it. A copy
  that exists but does not verify as private and caller-owned fails
  the whole command, and so does a copy whose verified path is not
  valid UTF-8: JSON cannot carry such a path without changing it.

## Scope and limitations

- **Not OpenShift.** No OAuth, console, marketplace, image builds,
  MachineConfig node remediation, OpenShift routing, or integrated
  image registry. The machine-config layer deploys the real operator
  and renders real MachineConfigs, but its daemon never manages a
  kind node — the substrate limit recorded in PLAN §15 — so a
  rendered MachineConfig is never a remediated node. The
  `scc-admission` layer injects a UID into pod creates, which is an
  emulation of one SCC behavior, not SCC enforcement: it never
  evaluates an SCC and never denies a pod (see
  [The layers](#the-layers)). The registry's operator and API are
  not applied at all. `rhcos4-*` node scans cannot work on kind
  nodes.
- **arm64 hosts run the `service-ca` and `machine-config` layers under
  emulation.** The release ships four binaries: linux and darwin, amd64
  and arm64. Every image the layers apply is multi-arch except those
  two layers' defaults. Multi-arch at the pinned digests: the kind
  node image (`kindest/node@sha256:099e0493…` lists linux/amd64 and
  linux/arm64), OLM's operators
  (`quay.io/operator-framework/olm@sha256:4404…`), the monitoring
  layer's images (the regeneration tool refuses one without both
  architectures), and the golang builder the locally built images
  (`scc-admission`, `route-shim`, monitoring's exporter and catalog
  server) compile through. Single-arch linux/amd64: the OKD payload's
  service-ca operator (`quay.io/okd/scos-content@sha256:e830d67b…`),
  its machine-config operator (`sha256:8726f93d…`), and that layer's
  kube-rbac-proxy sidecar
  (`quay.io/brancz/kube-rbac-proxy@sha256:bb7c6fbf…`). No arm64 payload
  of the OKD components exists to pin
  ([design](design/released-payload-pins.md)). The sidecar's tag
  carries an arm64 manifest the pin deliberately does not select, so
  the executed binary stays identical across hosts (PLAN §17). OLM's
  configmap-registry pin (`sha256:c59709ea…`) is amd64-only too, but
  it never runs: nothing kind-ocp ships uses ConfigMap-based
  CatalogSources. On an arm64 host the three single-arch images run
  under binfmt emulation. Profile `full` — and any custom profile
  selecting either layer — rolls those layers out slower. The rollout
  waits are unchanged: a workload reports Ready or the wait fails
  naming it. Profile `minimal` and every custom profile without those
  two layers run natively on arm64. The layers' digest-only image
  overrides ([Configuration](#configuration)) can replace the amd64
  defaults, but no arm64 build of the OKD operators exists upstream to
  point them at.
- **Route exposure runs through route-shim, not a router.** The
  `Route` CRD is the real one, digest-verified. The shim reconciles
  Routes only in the namespaces `layers.route-shim.watchedNamespaces`
  lists — `default` alone unless overridden. There is no
  router-side TLS termination: `edge` Routes are refused, and a
  `reencrypt` Route is admitted with passthrough semantics, so the
  client sees the backend's own certificate. A Route with
  `spec.alternateBackends` is refused too (`Admitted=False`, reason
  `UnsupportedAlternateBackends`): splitting traffic between backends
  by weight is router behavior a NodePort cannot provide, so the
  Route is refused rather than admitted primary-only with the split
  silently dropped. The shim does not configure DNS — a client reaches
  the Route through a node IP and the NodePort of the Service it
  owns. The verify probe fetches from a pod inside the cluster, so a
  passing verify does not prove that path reachable from outside the
  cluster.
- No StackRox or Compliance Operator deployment as product
  functionality (examples and verification only).
- verify proves the service-ca layer's initial signing path, not CA
  rotation.
- The substrate mints no cluster-monitoring client certificates. The
  [StackRox example's proof
  scope](../examples/stackrox#what-this-run-proves--and-what-it-does-not)
  lists what that run proves and does not.
- No cluster upgrades or Kubernetes version management beyond what
  kind provides.
- kind is consumed as a pinned Go library (`sigs.k8s.io/kind`, see
  go.mod), not through the kind CLI.
- `kubectl get scc` does not work — see
  [troubleshooting](troubleshooting.md#kubectl-get-scc-does-not-work).

## Building from source

Build the CLI from a checkout with a Go toolchain at least as new as
the `go` directive in [go.mod](../go.mod). The install line and the
release binaries need no Go toolchain.

- Linux: `go build ./cmd/kind-ocp`.
- macOS: install the macOS SDK and C toolchain (Xcode Command Line
  Tools), then run `CGO_ENABLED=1 go build ./cmd/kind-ocp` from the
  checkout. A darwin build without cgo cannot check the state tree's
  extended ACLs and refuses state access.
