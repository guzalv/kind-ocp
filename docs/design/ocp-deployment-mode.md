# 13. OpenShift deployment-mode enablement — design record (§13)

History: docs/agent-worklog/ocp-deployment-mode.md. §13 numbering
kept for cross-references.

The problem this item solved: a consumer that *deploys* in
OpenShift mode could not run here. The StackRox charts auto-detect
OpenShift from the served `config.openshift.io/v1`, then apply
ServiceMonitor and PrometheusRule into `openshift-monitoring`;
the served API rejected them because no `monitoring.coreos.com/v1`
CRDs existed. The motivation is CI parity: the substrate runs the
same `env.openshift=true` values real OpenShift CI runs, so the
code path under test is the production one.

## Design

### The standard SCC set

`UpstreamSCCNames` in `internal/layers/platformobjects/pins.go`
holds 13 SCCs, alphabetical:

    anyuid, hostaccess, hostmount-anyuid, hostmount-anyuid-v2,
    hostnetwork, hostnetwork-v2, nested-container, nonroot, nonroot-v2,
    privileged, restricted, restricted-v2, restricted-v3

Membership rule: every `scc-*` manifest the pinned
kube-apiserver-operator commit's bootkube bindata ships, no
curation — that directory is what OpenShift itself installs at the
pinned commit. There is no plain "hostmount" SCC.

`AssembleSCCsAsset` takes the whole set as a name-keyed map: every
entry must be present and pass `ValidateSCCManifest`, and an entry
outside the set is refused — a caller/pin-table drift is an error,
not a silent drop. tools/regenerate, tools/check-pins, and the
layer's fixture tests all read the one constant, so they cannot
drift apart.

The `crb-*` manifests beside them (system:authenticated bound to
restricted-v2 and restricted-v3) stay out: without SCC admission
the bindings are inert, and the charts bind to nonroot-v2 through
Roles, which needs only the SCC object to exist.

### The Route CRD

`routes.route.openshift.io` is one row of the openshift-api-crds
layer's `CRDSources`, in the route group (last). The pinned
openshift/api module carries the real manifest at
`route/v1/zz_generated.crd-manifests/routes.crd.yaml`, and the
existing machinery covers it with no new sourcing code: pin-file
digest, per-commit cache, Established wait, real-schema Verify,
weekly Cincinnati comparison.

The layer stays CRD-only: it reads nothing from platform-objects
and creates no objects, so a custom profile running
openshift-api-crds without platform-objects keeps working. The
IngressController-domain dependency the route-shim layer has lives
in that layer alone.

### The Route shim

The layer is `internal/layers/routeshim`. The controller source is
`assets/route-shim`: a standalone stdlib-only module, built at
create from a digest-pinned builder (`DefaultBuilderImage`, the
layer's own constant), tagged by content hash
(`localhost/kind-ocp/route-shim:sha256-…`), `imagePullPolicy:
Never`, scratch final stage. The only setting is
`watchedNamespaces` (default `[default]`, created if absent; the
StackRox example sets `stackrox`). There is no `builderImage`
setting.

Mechanics: a per-Route NodePort Service, not a router Deployment.
Each admitted Route gets `<route-name>-route-shim` — type NodePort,
the target Service's pod selector copied, the resolved backend
port — owned via ownerReference to the Route's UID with
`controller: true`, so the apiserver's GC removes it with the
Route. Updates carry the stored clusterIP and allocated nodePort;
deletes are UID-preconditioned. `status.ingress` is written through
the status subresource: host (`spec.host`, else
`<name>-<namespace>.<domain>` read live from the
`IngressController default` object in openshift-ingress-operator),
routerName "default", wildcardPolicy, the Admitted condition. The
write is skipped when the stored status already says it.

The controller polls at 2 s — a list per watched namespace, no
watch stream, no resourceVersion bookkeeping — so backend and
domain changes converge within one interval. Readiness (`/healthz`
on 8081) turns ready only after one full pass over every watched
namespace. The verdict core (`assets/route-shim/reconcile.go`) is
pure: Route, target Service, and domain in; verdict, Service
shape, and status shape out.

RBAC is exactly what the reconcile issues: get/list routes, update
routes/status, get/create/update/delete services per watched
namespace, plus get on `ingresscontrollers/default` alone
(`resourceNames`). No Secrets, no pods, no watch verbs. The
domain-read Role and binding carry their own name
(`route-shim-controller-domain`) so they cannot collide with the
watched-namespace pair when a namespace is both.

The refusal set (`decide`, one source of truth):

- edge termination — `UnsupportedTermination`: the shim cannot
  terminate TLS and an edge Route's backend port is plain HTTP, so
  the HTTPS contract is unservable. Refused, not silently
  forwarded.
- selectorless backend — `UnsupportedBackend` (the shim routes by
  pod selector, not Endpoints); missing backend — `BackendNotFound`.
- unresolved targetPort, including no `spec.port` over a
  multi-port Service — one NodePort per Route, ambiguity refused.
- non-TCP protocol on the selected backend port —
  `UnsupportedProtocol` (TCP only; the transport is part of
  `serviceMatches`, so drift under an owned Service is repaired).
- non-Service target kind.
- backend name that cannot be a Service name —
  `UnsupportedBackend`: the CRD requires only that `spec.to.name`
  be nonempty, and the reconcile interpolates that value into its
  authenticated Service GET, so the loop reads the backend only
  under a name passing `validDNS1123Label`. Decision layer and
  request path each carry the check; weakening either cannot open
  the lookup.
- explicit zero `spec.to.weight` — `UnsupportedBackend`: the
  weight decodes as a pointer, so omitted (stored default 100) and
  explicit zero stay distinct; a disabled backend is refused.
- Route name too long for the derived Service name —
  `UnsupportedRouteName`.
- hostless Route with no domain source — `NoDomainSource`, naming
  the IngressController default. The shim never invents a domain.
- foreign Service under the derived name — `ServiceNameCollision`,
  never modified; Service still owned by a previous Route instance
  of the same name — `StaleOwnedService`, the garbage collector's
  to remove.

A refusal removes the owned NodePort first — never admitted with
an exposure standing. Refusals resolve in loop order (Route's
face, then backend, then domain source), each settled by inputs
the earlier ones already read; read errors stay distinct from
absence. A doubly-broken hostless Route reports the backend's
reason, the author-actionable one.

A failed domain read leaves no stale exposure. The resolved
backend feeds `resolveFailedDomainRead`: the Service this Route's
UID owns is compared against it (`ownedExposureDrifts`,
ownership-gated). A mismatch is revoked with status
`DomainSourceReadFailed` (distinct from `NoDomainSource`); a match
is left standing. A stored `Admitted=True` with no owned exposure
is re-derived and re-PUT with a fresh resourceVersion until the
write lands, so one 409 cannot leave a stale admission standing
through a domain outage.

The controller never decodes Route TLS key material: its route
type carries only `spec.tls.termination`, so certificate and key
fields can never be logged. Route read access still includes them
— CI credentials should be disposable.

The client fetch retries dial-phase failures (connection never
established) within a bounded 30 s window, 250 ms apart; an HTTP
answer is a verdict and is never retried. A fresh NodePort can
refuse first connections for seconds (the kube-proxy/endpoints
programming window), so the retry is what makes a first-fetch
probe reliable.

The self-test probe (Apply and Verify, per watched namespace) is
the exposure path itself: a serving pod and Service, a throwaway
Route with an explicit host (so the probe passes in any profile —
the hostless domain path is the integration suite's proof), a
bounded wait for admission and the owned NodePort, a client pod
fetching through nodeIP:nodePort, and a cleanup that deletes every
probe object under a UID precondition and waits for the GC. Probe
objects carry a `route-shim.kind-ocp.io/self-test` label whose run
token derives the names too; the create-returned UID is the
cleanup's whole authority, and the age-gated leftover sweep (old,
labeled, reserved names, well-formed token) never touches a
concurrent run's fresh objects. Verify also reads the stored RBAC
back and fails on drift from the rendered shape (a broadened Role
is security-relevant drift a passing probe says nothing about),
requires the Deployment's `controller`-named container to run
`imageRef()` exactly — by name, not position, not prefix — and
binds its probe to the cluster instance.

A namespace that leaves `watchedNamespaces` keeps its Role and
objects, merely unwatched. The layer never deletes a namespace.

Route-shim fidelity, recorded honestly: the shim is not
openshift/router — no host-network router pods, no host
multiplexing. Every Route gets its own NodePort, reached at
`nodeIP:nodePort` with any Host header, so every Route is
effectively passthrough: edge and reencrypt termination,
`insecureEdgeTerminationPolicy`, and TLS management do not happen
(the charts' `central-reencrypt` Route is still admitted — the
NodePort carries the backend's own TLS untouched). Exposure
authorization follows the reachability model: whoever can create a
Route in a watched namespace can expose any same-namespace Service
the Route can name, through a NodePort reachable from outside the
cluster. Route creation is itself the exposure grant; the layer's
RBAC grants Route creation to no one, so who may expose what is
the consumer's grant to make.

### The monitoring layer

What runs: the prometheus operator v0.70.0 in `openshift-monitoring`
(installed through OLM), the ten `monitoring.coreos.com/v1` CRDs
riding the CSV's bundle, one Prometheus instance `prometheus-k8s`
in `openshift-monitoring`, the layer's own proof exporter in the
workload namespace `stackrox`, the operator-created governing
Service `prometheus-operated`, and the kube-system Service the
operator's kubelet controller still writes.

Sourcing: the bundle is the operatorhub.io catalog's `prometheus`
package, `beta` channel head `prometheusoperator.v0.70.0`,
digest-pinned, `/manifests` committed. The CSV ships two floating
image references (the operator's own image and the config-reloader
injected into every Prometheus pod), closed through a rewrite
table whose two rows are `OperatorImagePin` and `ReloaderImagePin`.
`make pin-monitoring-catalog` re-resolves every floating tag and
refuses one that moved under its pin; same-tag drift is a respin,
not a silent rewrite. Every CSV image reference must verify an
immutable digest and multi-arch (linux/amd64 and linux/arm64 — the
arm64 gate). The channel head, not the newest GitHub release, is
the choice: the operatorhub.io feed is what a real OLM consumer
would resolve. The pin is a set, not a race.

Watch scope: the committed CSV carries
`--namespaces=openshift-monitoring` on its operator container,
inserted by the regeneration tool's byte-level splice beside the
reloader argument line. The shared catalog validator
(`monitoring/catalog/catalog.go`) fails closed on the whole process
shape: no init containers, exactly one operator container, the
image's own entrypoint, exactly the pinned bundle's three
arguments, and slot-exact image pins (operator container =
operator pin, reloader argument = reloader pin, so a role swap is
an assembly-time refusal). A regenerated bundle committed without
the transform, or a hand edit removing the argument, fails at
assembly time.

Catalog delivery: a self-assembled file-based catalog (801,637
bytes at this pin) in one immutable ConfigMap, one key,
subPath-mounted as the single file in an otherwise-empty served
directory, the opm server pod, the `olm.catalogSource` pod label,
the gRPC health probe. Delivery gates: the identity env
(`KIND_OCP_CATALOG_SHA256`) in the pod's immutable spec; the
immutable-ConfigMap-plus-bytes binding read before anything is
applied; the both-absent surviving-install check (the Subscription
and CSV a live install leaves behind); the retained CatalogSource
`spec.image` refusal (checked first — the unpinned registry pod
OLM would run deletes the delivery the binding gate reads); and
the retained Subscription `spec.config` refusal. The opm pin is
the layer's own constant, bumpable alone.

The OperatorGroup is OwnNamespace-scoped to `openshift-monitoring`.
OLM binds the CSV's clusterPermissions cluster-wide regardless of
scope, so the operator's cluster-wide watches work under it.

The instance: `prometheus-k8s` is the name real OpenShift's
cluster-monitoring gives its platform instance and the
ServiceAccount name the StackRox charts bind their workload-namespace
scrape Role to, so the consumer's own RoleBinding grants this
instance verbatim. `spec.image` is the digest-pinned
`quay.io/prometheus/prometheus` at v2.48.0 — the operator's
compatibility-matrix default at this bundle pin — so the operand
never floats. Label selectors are empty maps, not nil (nil selects
nothing, empty selects everything). The namespace selectors carry
the well-known `kubernetes.io/metadata.name` label naming
`openshift-monitoring` (cluster-monitoring's
`openshift.io/cluster-monitoring` tenant label is not
reimplemented). `arbitraryFSAccessThroughSMs.deny` is set: the
operator refuses a selected ServiceMonitor whose endpoints carry a
`bearerTokenFile` or a TLS config naming files — the channel to
the files the Prometheus pod reads, its mounted ServiceAccount
token among them. Secret-backed credentials and every other
endpoint field stay the writer's to choose.

Discovery: the operator at this pin generates `kubernetes_sd_configs`
with the **endpoints** role (`endpointSliceSupported` is
hard-false at v0.70.0), so scrape discovery is the Prometheus
pods' own API access. Verified live that k8s 1.36 still populates
the deprecated Endpoints API for selector Services (mirrored),
which is what makes the path work. The proof therefore includes
the chart's own RBAC shape: a Role in the workload namespace
granting get/list/watch on services, endpoints, and pods to the
layer's `prometheus-k8s` ServiceAccount.

Ingress boundary: the pinned operand v2.48.0 is an affected
release of CVE-2026-42154 — the remote-read endpoint allocates
from a snappy-declared length before validation, an
unauthenticated denial of service rated High. No fixed release
exists inside the pinned operator's compatibility matrix. The
boundary is the advisory's own workaround: a NetworkPolicy in
`openshift-monitoring` selecting the governing Service's own pod
selector (`app.kubernetes.io/name: prometheus`, from the pinned
operator's `makeStatefulSetService`), policing Ingress, carrying
no ingress rule at all (any rule is an allowance; a rule with no
`from` matches every source). Node-local paths that must survive
the deny — kubelet probes, the apiserver's service proxy, the
verifier's read path — need no allowance on this substrate:
kindnet's nftables table queues pod-destined traffic to a
userspace verdict and its `meta skuid 0 accept` rule exempts the
node's own root processes. The policy applies in its own apply
before the proof objects, so a failed boundary apply writes no
proof object. Presence is not enforcement — the CNI programs the
rule in its own time; the live probe proves closure once the
instance runs.

The boundary probe: one throwaway pod, generated name, in the
workload namespace outside the bounded one, running the layer's
own exporter image in dial mode (local image, `imagePullPolicy:
Never`, stdlib-only). It dials two targets sharing its networking:
the exporter's own Service (must connect — the instrument check)
and the governing Service's web port (the boundary must refuse).
The exit code is the verdict, read from the termination result —
never log parsing; the pod's log API is never read: 0
held, 3 open (both connected — the one refusal a just-applied
policy's node enforcement can converge out of), 1 broken
instrument; anything else fails immediately. An open boundary is
re-probed within a dedicated 5-minute budget, 10 s apart, the loop
deriving its own deadline so every wait expires strictly inside
it. `TerminationMessagePolicy: FallbackToLogsOnError` puts the
classified dial lines into the termination message; a DNS timeout
classifies `resolve-failed`, never a pass. The probe never deletes
anything it did not create — the created pod's UID is the whole
authority for its UID-preconditioned, read-confirmed removal.

Proof objects: chart-shaped, grounded in the pinned chart tarballs.
ServiceMonitor in `openshift-monitoring` with
`namespaceSelector.matchNames: [stackrox]`, a `selector` on the
workload's component label, a `/metrics` endpoint at 30 s.
PrometheusRule in `openshift-monitoring` carrying a recording-rule
group. One recorded divergence: the charts' endpoint carries
service-ca TLS with certificate files mounted inside the platform
Prometheus pod — machinery that exists only in cluster-monitoring
— so the proof endpoint scrapes plain HTTP. The proof target is
the layer's own exporter (one gauge on `/metrics`), so the scrape
assertion depends on nothing the layer does not own and the gauge
is the content check: a scrape that delivered no content cannot
pass as one that did.

Assertions run through the Prometheus HTTP API behind the
apiserver's service proxy — `ProxyGet` on `http`,
`prometheus-operated:web`; no extra client pod, no port-forward.
Four conditions under one bounded wait: target `up` = 1, exporter
gauge = 1, rule group loaded (`/api/v1/rules`), recorded series
evaluates to 1 — the last two prove the rule path is real, not
merely CRD-accepted.

The rollout wait is the runtime-inputs proof: the expected side is
the CSV's declared pod template plus OLM's one
`OPERATOR_CONDITION_NAME` env append (containers only) — nothing
else, because this CSV declares no command, env, envFrom, volumes,
mounts, or init containers and the apiserver adds nothing to the
compared fields. It compares every container's image, command
(semantic equality, never quoted — any live entry is an injection),
args by position (the reloader digest lives here), env, envFrom,
volume mounts, and the pod spec's volumes (ordered; entry names
only, never contents). A future bundle needing more defaulting
fails the wait closed, named.

Verify's catalog-delivery check states what a read-only check
owes: the pod present, non-terminating, Ready, content identity
matching the assembled stream, its `catalog`-named container
running the pinned opm image (by name, not position); the ConfigMap
present, immutable, byte-identical; the Service the CatalogSource's
address resolves to present, ClusterIP-typed, carrying the catalog
port over TCP, forwarding to the pinned numeric targetPort, and
selecting the server pod (an equality-based selector naming an
absent key selects nothing). The retained `spec.image`/`spec.config`
fields are Verify findings too. The boundary's shape findings —
policy present, selecting the governing Service's pod set (labels
equal, no expressions), policing Ingress, zero ingress rules — run
beside the live probe. The exporter image read in Verify is the
locally derived `imageRef()`, so a drifted deployment fails before
the probe could run against an image the cluster does not carry.

Settings: none. Everything the layer applies is pinned content or
fixed identity; any key under `layers.monitoring` is a validation
error.

Monitoring fidelity, recorded honestly: the stack is not
cluster-monitoring — no `openshift.io/cluster-monitoring` selector
policy, no Alertmanager, no telemetry stack, no user-workload
monitoring split, a plain-HTTP proof endpoint where the charts
carry service-ca TLS. One Prometheus instance takes its
ServiceMonitor and PrometheusRule inputs from `openshift-monitoring`
alone, and the operator's watch is scoped to the same namespace —
whoever can create either object there controls what this instance
scrapes and evaluates, so a multi-tenant consumer must treat
monitoring.coreos.com creation in `openshift-monitoring` as any
other write grant in that namespace. The operator keeps its
cluster-wide RBAC and its kubelet controller still writes its
kube-system Service: the watch scope bounds what the operator
reconciles, not what its identity may do. RBAC governs what the
Prometheus pods can discover through the Kubernetes API, never
what credentials a scrape configuration may use or what HTTP
destinations it may reach. Real OpenShift authenticates the
platform Prometheus's web endpoint; this substrate bounds the same
endpoint at ingress, because nothing in the layer can stand in
front of the listener — so whoever can write a NetworkPolicy in
`openshift-monitoring` can re-open what the boundary closed. The
`arbitraryFSAccessThroughSMs.deny` denial is the layer's one
divergence from the platform instance's own posture: the charts'
file-referencing monitor is accepted by the served CRDs here but
refused at selection — the service-ca fidelity gap recorded under
Open items.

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
  registration order (ten at this writing); the minimal profile is
  empty. kind-ocp never adds layers to a live cluster: a
  full-profile cluster created before this item refuses reuse after
  the upgrade — delete and re-create, by design.
- **Image and object sizes.** The three local layer images
  (scc-admission webhook, route-shim controller, monitoring
  exporter) total ~43 MB. The assembled catalog is 801,637 bytes
  in one ConfigMap — ~181 KB of headroom over the delivery's
  64 KiB safety margin under the ConfigMap size limit, so a bundle
  bump that grows the catalog must re-check the shape. The
  openshift-api-crds manifest size bound is 196,809 bytes; the
  Route manifest is 39,673.
- **Budget figures are stale** (measured before service-ca and
  machine-config existed; re-measure before quoting). Standing
  shape: no-op re-run ~20 s, verify ~27 s, delete ~1 s; a cold
  full-profile 2-cluster create ~5 min, dominated by in-node image
  pulls; idle ~1.8–2.0 GiB RAM and ~10 % of one CPU per node
  container.
- **Endpoints-role discovery.** The operator v0.70.0's scrape
  discovery depends on the served Kubernetes still populating the
  deprecated Endpoints API (verified at k8s 1.36). A future k8s
  that stops mirroring Endpoints breaks the path — revisit at a
  bundle bump that carries `endpointSliceSupported`.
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
