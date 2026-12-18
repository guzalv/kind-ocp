# 13. OpenShift deployment-mode enablement — design record (§13)

History: docs/agent-worklog/ocp-deployment-mode.md. §13 numbering
kept for cross-references.

Problem: the StackRox charts auto-detect OpenShift from the served
`config.openshift.io/v1` and apply ServiceMonitor/PrometheusRule
into `openshift-monitoring`; the served API rejected them because
no `monitoring.coreos.com/v1` CRDs existed. The point is CI
parity: the substrate runs the same `env.openshift=true` values
real OpenShift CI runs, so the code path under test is the
production one.

## Design

### The standard SCC set

`UpstreamSCCNames` (`internal/layers/platformobjects/pins.go`) is
every `scc-*` manifest the pinned kube-apiserver-operator commit's
bootkube bindata ships — no curation, because a curated list can
lag a release. There is no plain "hostmount" SCC.
`AssembleSCCsAsset` refuses an entry outside the set: caller or
pin-table drift is an error, not a silent drop. tools/regenerate,
tools/check-pins, and the fixture tests read the one constant, so
they cannot drift apart. The `crb-*` manifests stay out: without
SCC admission the bindings are inert, and the charts bind
nonroot-v2 through Roles, which needs only the SCC object to
exist.

### The Route CRD

The layer stays CRD-only: no platform-objects reads, no object
creates, so a custom profile running openshift-api-crds without
platform-objects keeps working. The IngressController-domain
dependency lives in the route-shim layer alone.

### The Route shim

Built at create from a digest-pinned builder, content-hash tag,
`imagePullPolicy: Never`, scratch final stage — the image exists
only locally. Only setting: `watchedNamespaces` (default
`[default]`, created if absent). The controller polls (2 s, list
per watched namespace, no watch stream), so backend and domain
changes converge within one interval.

Each admitted Route gets a per-Route NodePort Service, owned via
ownerReference to the Route's UID so the apiserver's GC removes it
with the Route. A refusal removes the owned NodePort first —
never admitted with an exposure standing. Refusals resolve in
loop order (Route's face, then backend, then domain source); read
errors stay distinct from absence. RBAC is exactly what the
reconcile issues (no Secrets, no pods, no watch verbs); the
domain-read Role carries its own name so it cannot collide with
the watched-namespace pair when a namespace is both.

The refusal set (`decide`):

- edge termination — `UnsupportedTermination`: the shim cannot
  terminate TLS, and an edge Route's backend port is plain HTTP,
  so the HTTPS contract is unservable.
- selectorless or non-Service backend, missing backend —
  `UnsupportedBackend` / `BackendNotFound` (the shim routes by
  pod selector, not Endpoints).
- unresolved targetPort, including no `spec.port` over a
  multi-port Service — one NodePort per Route, ambiguity refused.
- non-TCP protocol on the selected port — `UnsupportedProtocol`.
- backend name that cannot be a Service name —
  `UnsupportedBackend`: the CRD requires only that `spec.to.name`
  be nonempty, and the reconcile interpolates that value into its
  authenticated Service GET. The `validDNS1123Label` check exists
  in both decision layer and request path, so weakening either
  cannot open the lookup.
- explicit zero `spec.to.weight` — `UnsupportedBackend`: the
  weight decodes as a pointer, so omitted (stored default 100)
  and explicit zero stay distinct; a disabled backend is refused.
- Route name too long for the derived Service name —
  `UnsupportedRouteName`.
- hostless Route with no domain source — `NoDomainSource`: the
  shim never invents a domain.
- foreign Service under the derived name — `ServiceNameCollision`,
  never modified; Service owned by a previous Route instance of
  the same name — `StaleOwnedService`, the garbage collector's
  to remove.

Domain handling: a failed domain read leaves no stale exposure.
When the owned Service drifts from the resolved backend the
exposure is revoked with `DomainSourceReadFailed` (distinct from
`NoDomainSource`); a match is left standing. A stored
`Admitted=True` with no owned exposure is re-derived and re-PUT
with a fresh resourceVersion until the write lands, so one 409
cannot leave a stale admission standing through a domain outage.

The controller never decodes Route TLS key material (its type
carries only `spec.tls.termination`), so key material can never be
logged — Route read access still includes it, so CI credentials
should be disposable.

The client retries dial-phase failures within a bounded 30 s: a
fresh NodePort can refuse first connections for seconds (the
kube-proxy/endpoints programming window). An HTTP answer is a
verdict and is never retried.

The self-test probe (Apply and Verify, per watched namespace) uses
a throwaway Route with an explicit host, so it passes in any
profile — the hostless domain path is the integration suite's
proof. Cleanup deletes every probe object under a UID
precondition; the create-returned UID is the whole authority, and
the age-gated leftover sweep never touches a concurrent run's
fresh objects. Verify reads the stored RBAC back and fails on
drift from the rendered shape — a broadened Role is
security-relevant drift a passing probe says nothing about — and
requires the Deployment's `controller`-named container to run
`imageRef()` exactly, by name not position.

A namespace that leaves `watchedNamespaces` keeps its objects,
merely unwatched; the layer never deletes a namespace.

Fidelity: the shim is not openshift/router — no host-network
router pods, no host multiplexing. Every Route gets its own
NodePort at `nodeIP:nodePort` with any Host header, so every Route
is effectively passthrough: edge and reencrypt termination,
`insecureEdgeTerminationPolicy`, and TLS management do not happen.
Exposure authorization: whoever can create a Route in a watched
namespace can expose any same-namespace Service the Route can
name, through a NodePort reachable from outside the cluster.
Route creation is itself the exposure grant; the layer's RBAC
grants Route creation to no one, so who may expose what is the
consumer's grant to make.

### The monitoring layer

Sourcing: the operatorhub.io catalog's `prometheus` package, beta
channel head, digest-pinned. The channel head, not the newest
GitHub release, is the choice — it is what a real OLM consumer
would resolve. The CSV ships two floating image references closed
through a rewrite table; `make pin-monitoring-catalog` refuses a
tag that moved under its pin — same-tag drift is a respin, not a
silent rewrite. Every CSV image reference must verify an immutable
digest and multi-arch (linux/amd64 and linux/arm64).

The committed CSV carries `--namespaces=openshift-monitoring`
spliced in by the regeneration tool. The shared catalog validator
fails closed on the whole process shape: no init containers,
exactly one operator container, the image's own entrypoint,
exactly the pinned bundle's three arguments, and slot-exact image
pins (operator container = operator pin, reloader argument =
reloader pin, so a role swap is an assembly-time refusal). A
regenerated bundle committed without the transform, or a hand edit
removing the argument, fails at assembly time.

Catalog delivery: the assembled catalog in one immutable
ConfigMap, subPath-mounted as the single served file, plus the opm
server pod. Gates: the identity env (`KIND_OCP_CATALOG_SHA256`) in
the pod's immutable spec; the bytes binding read before anything
is applied; the retained CatalogSource `spec.image` refusal
checked first — the unpinned registry pod OLM would run deletes
the delivery the binding gate reads; the retained Subscription
`spec.config` refusal; and the both-absent surviving-install
check (the Subscription and CSV a live install leaves behind).

The OperatorGroup is OwnNamespace-scoped; OLM binds the CSV's
clusterPermissions cluster-wide regardless of scope, so the
operator's cluster-wide watches work under it.

The instance is named `prometheus-k8s` because that is the
ServiceAccount name the StackRox charts bind their
workload-namespace scrape Role to — the consumer's own
RoleBinding grants this instance verbatim. `spec.image` is the
digest-pinned `quay.io/prometheus/prometheus` at the operator's
compatibility-matrix default, so the operand never floats. Label
selectors are empty maps, not nil (nil selects nothing, empty
selects everything). Namespace selectors carry
`kubernetes.io/metadata.name` (cluster-monitoring's
`openshift.io/cluster-monitoring` tenant label is not
reimplemented). `arbitraryFSAccessThroughSMs.deny` is set: the
operator refuses a selected ServiceMonitor whose endpoints carry a
`bearerTokenFile` or a TLS config naming files — the channel to
the files the Prometheus pod reads, its mounted ServiceAccount
token among them.

Discovery: the operator v0.70.0 generates `kubernetes_sd_configs`
with the endpoints role (`endpointSliceSupported` is hard-false),
so scrape discovery is the Prometheus pods' own API access. This
depends on the served Kubernetes still populating the deprecated
Endpoints API for selector Services (verified at k8s 1.36; a
future k8s that stops mirroring breaks the path), which is why
the proof includes the chart's own RBAC shape — a Role in the
workload namespace granting get/list/watch on services, endpoints,
and pods to the layer's `prometheus-k8s` ServiceAccount.

Ingress boundary: the pinned operand v2.48.0 is an affected
release of CVE-2026-42154 — unauthenticated remote-read denial of
service, rated High; no fixed release exists inside the pinned
operator's compatibility matrix. The boundary is the advisory's
own workaround: a NetworkPolicy in `openshift-monitoring`
selecting the governing Service's own pod selector, policing
Ingress, carrying no ingress rule at all — any rule is an
allowance, and a rule with no `from` matches every source.
Node-local paths that must survive the deny (kubelet probes, the
apiserver's service proxy, the verifier's read path) need no
allowance on this substrate: kindnet's nftables table queues
pod-destined traffic to a userspace verdict and its
`meta skuid 0 accept` rule exempts the node's own root processes.
The policy applies before the proof objects, so a failed boundary
apply writes no proof object. Presence is not enforcement — the
CNI programs the rule in its own time; the live probe proves
closure once the instance runs.

The boundary probe: one throwaway pod, generated name, in the
workload namespace outside the bounded one, running the layer's
exporter image in dial mode. It dials the exporter's own Service
(must connect — the instrument check) and the governing Service's
web port (the boundary must refuse). The exit code is the verdict,
read from the termination result — never log parsing: 0 held,
3 open (re-probed within a dedicated 5-minute budget, the loop
deriving its own deadline), 1 broken instrument; anything else
fails immediately. The probe never deletes anything it did not
create — the created pod's UID is the whole authority for its
UID-preconditioned removal.

Proof objects: chart-shaped, grounded in the pinned chart
tarballs — a ServiceMonitor on the workload namespace and a
PrometheusRule carrying a recording-rule group. Recorded
divergence: the charts' endpoint carries service-ca TLS with
certificate files mounted inside the platform Prometheus pod —
machinery that exists only in cluster-monitoring — so the proof
endpoint scrapes plain HTTP. The proof target is the layer's own
exporter, so the scrape assertion depends on nothing the layer
does not own; the gauge is the content check — a scrape that
delivered no content cannot pass as one that did. Assertions run
through the Prometheus HTTP API behind the apiserver's service
proxy (no extra client pod): target `up`, exporter gauge, rule
group loaded, recorded series evaluates — the last two prove the
rule path is real, not merely CRD-accepted.

The rollout wait is the runtime-inputs proof: the CSV's declared
pod template plus OLM's one `OPERATOR_CONDITION_NAME` env append,
nothing else. Command comparison is semantic equality, never
quoted — any live entry is an injection. A future bundle needing
more defaulting fails the wait closed, named.

Verify's catalog-delivery check: content identity matching the
assembled stream, the `catalog`-named container running the pinned
opm image (by name, not position); the ConfigMap immutable and
byte-identical; the Service ClusterIP-typed, carrying the catalog
port over TCP, forwarding to the pinned numeric targetPort, and
selecting the server pod (an equality-based selector naming an
absent key selects nothing). The retained `spec.image`/`spec.config`
fields are Verify findings; the boundary's shape findings run
beside the live probe. The exporter image read in Verify is the
locally derived `imageRef()`, so a drifted deployment fails before
the probe could run against an image the cluster does not carry.

Settings: none — everything applied is pinned content or fixed
identity; any key under `layers.monitoring` is a validation error.

Fidelity: not cluster-monitoring — no Alertmanager, no telemetry
stack, no user-workload monitoring split, a plain-HTTP proof
endpoint where the charts carry service-ca TLS. Whoever can create
a ServiceMonitor or PrometheusRule in `openshift-monitoring`
controls what this instance scrapes and evaluates, so a
multi-tenant consumer must treat monitoring.coreos.com creation
there as any other write grant in that namespace. The operator
keeps its cluster-wide RBAC and its kubelet controller still
writes its kube-system Service: the watch scope bounds what the
operator reconciles, not what its identity may do. Real OpenShift
authenticates the platform Prometheus's web endpoint; this
substrate bounds the same endpoint at ingress, because nothing in
the layer can stand in front of the listener — so whoever can
write a NetworkPolicy in `openshift-monitoring` can re-open what
the boundary closed. `arbitraryFSAccessThroughSMs.deny` is the
layer's one divergence from the platform instance's posture;
see Open items.

## Decisions

Binding decisions whose rationale the design sections above do
not already carry:

- **SCC membership is the bindata's whole `scc-*` directory** — a
  curated list can lag a release.
- **The boundary is a selector-scoped default-deny with no allow
  list, not a node ipBlock allow list** — node/pod-CIDR discovery
  machinery is its own failure surface.
- **Registration order is dependency-safe, documented at the
  registration site** (`internal/builtin`): config-openshift,
  node-labels, olm, openshift-api-crds, platform-objects,
  scc-admission, service-ca, machine-config, route-shim,
  monitoring. route-shim needs the Route CRD; monitoring needs
  olm.
- **Builder pins are per-layer constants, deliberately
  independent** (same value today, each bumpable alone) — the
  check-pins inventory maps every pinned input to its enforcing
  file, and a shared entry would blur which bump procedure each
  builder carries.
- **The OLM release-manifest fetch retries delivered statuses,
  not only dial failures** (dial failures, 408, 429, 5xx, and 618
  — the observed GitHub CDN `618 jwt:expired` answers). Retrying a
  delivered GET is safe: every 200 is verified against the
  reviewed digest before anything is applied.

## Constraints

- **Profiles.** The full profile is every registered layer in
  registration order; the minimal profile is empty. kind-ocp never
  adds layers to a live cluster: a full-profile cluster created
  before this item refuses reuse after the upgrade — delete and
  re-create, by design.
- **Image and object sizes.** The three local layer images
  (scc-admission webhook, route-shim controller, monitoring
  exporter) total ~43 MB. The assembled catalog is 801,637 bytes
  in one ConfigMap — ~181 KB of headroom over the delivery's
  64 KiB safety margin under the ConfigMap size limit, so a bundle
  bump that grows the catalog must re-check the shape. The
  openshift-api-crds manifest size bound is 196,809 bytes; the
  Route manifest is 39,673.
- **Budget figures are stale** (measured before service-ca and
  machine-config existed; re-measure before quoting).
- **Endpoints-role discovery.** The operator's scrape discovery
  depends on the served Kubernetes still populating the deprecated
  Endpoints API (verified at k8s 1.36). Revisit at a bundle bump
  that carries `endpointSliceSupported`.
- **Mutation overlays never live in the tree as `.go` files** —
  the compliance proof's import-boundary test walks every `.go`
  file. Overlays carry a `.mutation` suffix; the runner copies each
  to a real `.go` file in its throwaway overlay directory.
- **Route-shim and monitoring images are built at create** from
  embedded stdlib-only source with digest-pinned builders and
  content-hashed tags, `imagePullPolicy: Never`, scratch final
  stage. The buildx CLI plugin is required under the full profile.

## Procedures

- Bump procedures live in [maintenance.md](../maintenance.md): the
  monitoring-catalog bump (bundle, CSV version,
  `OperatorImagePin`/`ReloaderImagePin`, and the operand move
  together; `CatalogServerImage` reties only when the OLM release
  moves) and the three-builder entry (the scc-admission,
  route-shim, and monitoring builder pins move with go.mod's Go
  version; a bump rolls the built image through the content-hashed
  tag).
- `make pin-monitoring-catalog` round-trips: the committed manifest
  set minus the scope line, spliced, is the committed set
  byte-for-byte. The property is pinned hermetically; a bundle bump
  relies on it.
- check-pins reads 22 inventory entries for this surface. The
  monitoring crane, catalog-server image, and Prometheus operand
  are wired checks; the bundle and CSV image digests and the two
  builder images are excluded with recorded reasons (the bundle
  digest is a multi-gigabyte read the weekly check does not make;
  the builders are per-layer constants the inventory's rule maps
  to their enforcing files).
- Anyone asserting on a Route refusal status through
  unstructured: `NestedString` cannot index a slice with string
  keys in this apimachinery — read the conditions through the
  marshaled status JSON, or the message reports missing what is
  present.

## Open items

- **CVE-2026-42154.** No fixed release exists inside the pinned
  operator's compatibility matrix. Reassess at every bundle bump; a
  bundle whose matrix includes a fixed release should take it and
  record whether the boundary stays.
- **The service-ca scrape gap.** The charts' ServiceMonitors carry
  file-referencing TLS (service-ca certificate files). They are
  accepted by the served CRDs but refused at selection by
  `arbitraryFSAccessThroughSMs.deny`, and nothing on this
  substrate mints the platform client certificates, so the monitors
  are created but never scraped. The serving half that does work
  is [service-serving-cert](service-serving-cert.md)'s.
