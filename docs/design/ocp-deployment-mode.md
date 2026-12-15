# 13. OpenShift deployment-mode enablement — design record (§13)

Condensed from the PLAN.md §13 design record (2026-12-15); § numbering preserved for cross-references. History: docs/agent-worklog/ocp-deployment-mode.md.

The problem this item solved: a consumer that *deploys* in OpenShift
mode could not run here. The StackRox charts auto-detect OpenShift
from the served `config.openshift.io/v1`, then apply ServiceMonitor
and PrometheusRule into `openshift-monitoring`. The served API
rejected those objects because no `monitoring.coreos.com/v1` CRDs
existed. The motivation is CI parity: the substrate runs the same
`env.openshift=true` values real OpenShift CI runs, so the code path
under test is the production one. The substrate's OpenShift-ness
already served monitored workloads. This item made it serve deploying
ones.

## Design

### The standard SCC set

`UpstreamSCCNames` in `internal/layers/platformobjects/pins.go` holds
the set: 13 SCCs, alphabetical.

    anyuid, hostaccess, hostmount-anyuid, hostmount-anyuid-v2,
    hostnetwork, hostnetwork-v2, nested-container, nonroot, nonroot-v2,
    privileged, restricted, restricted-v2, restricted-v3

The membership rule: every `scc-*` manifest the pinned
kube-apiserver-operator commit's bootkube bindata ships, no curation.
That directory is what OpenShift itself installs at the pinned commit,
so the set is the standard set by construction. There is no plain
"hostmount" SCC. A scoping brief once said 14. The first regeneration
refused the phantom 14th manifest with a 404.

`AssembleSCCsAsset` takes the whole set as a name-keyed map. Every
`UpstreamSCCNames` entry must be present and pass
`ValidateSCCManifest`. An entry outside the set is refused, so a
caller and the pin table drifting apart is an error, not a silent
drop. The assembled stream is validated to decode to exactly the set.
tools/regenerate fetches the manifests, tools/check-pins compares
them against upstream, and the layer's fixture tests pin them. All
three read the one constant, so they cannot drift apart.

The `crb-*` manifests beside them (system:authenticated bound to
restricted-v2 and restricted-v3) stay out. Without SCC admission the
bindings are inert. No grounded consumer need has appeared. The
charts bind to nonroot-v2 through Roles, which needs only the SCC
object to exist.

### The Route CRD

`routes.route.openshift.io` is one row of the openshift-api-crds
layer's `CRDSources`, in the route group (last, after config,
machineconfiguration, operator, and security). The pinned
openshift/api module carries the real manifest at
`route/v1/zz_generated.crd-manifests/routes.crd.yaml`. The existing
machinery covers it with no new sourcing code: the pin file records
its digest, the per-commit cache stages it, the Established wait polls
it, Verify's real-schema check reads it, and the weekly Cincinnati
comparison fetches it.

The layer stays CRD-only. It reads nothing from platform-objects and
creates no objects. A custom profile running openshift-api-crds
without platform-objects keeps working. The IngressController-domain
dependency the route-shim layer has lives in that layer alone.

### The Route shim

The layer is `internal/layers/routeshim`. The controller source is
`assets/route-shim`: a standalone stdlib-only module, built at create
from a digest-pinned builder (`DefaultBuilderImage`, the layer's own
constant), tagged by content hash
(`localhost/kind-ocp/route-shim:sha256-…`), `imagePullPolicy: Never`,
scratch final stage. The only setting is `watchedNamespaces`
(default `[default]`, the consumer-neutral Kubernetes namespace,
created if absent. The StackRox example sets `stackrox`, where its
charts release). There is no `builderImage` setting.

Mechanics: the shim is a per-Route NodePort Service, not a router
Deployment. Each admitted Route gets `<route-name>-route-shim` — type
NodePort, the target Service's pod selector copied, the resolved
backend port — owned through an ownerReference naming the Route's UID
with `controller: true`. The apiserver's GC removes it with the Route.
Updates carry the stored clusterIP and the allocated nodePort. Deletes
are UID-preconditioned. `status.ingress` is written through the status
subresource: host (`spec.host`, else `<name>-<namespace>.<domain>`
read live from the `IngressController default` object in
openshift-ingress-operator), routerName "default", wildcardPolicy,
the Admitted condition. The write is skipped when the stored status
already says it, so a settled cluster costs the poll nothing but
reads.

The controller polls at a 2 s interval — a list per watched
namespace, no watch stream, no resourceVersion bookkeeping. Every
reconcile re-reads the Route's own inputs, so backend and domain
changes converge within one interval. Readiness (`/healthz` on 8081)
turns ready only after one full pass over every watched namespace
succeeds. The verdict core (`assets/route-shim/reconcile.go`) is
pure: Route, target Service, and domain in. Verdict, Service shape,
and status shape out.

RBAC is exactly what the reconcile issues: get/list routes, update
routes/status, get/create/update/delete services in each watched
namespace, plus get on `ingresscontrollers/default` alone
(`resourceNames`) in openshift-ingress-operator. No Secrets, no
pods, no watch verbs. The domain-read Role and its binding carry
their own name, `route-shim-controller-domain`, distinct from the
watched-namespace pair. A watched namespace may legitimately be the
domain-read namespace itself, and the two Roles then coexist there
instead of colliding on one object.

The refusal set (`decide`, one source of truth):

- edge termination — `UnsupportedTermination`. The shim cannot
  terminate TLS, and an edge Route's backend port is plain HTTP, so
  the Route's HTTPS contract is unservable. Refused rather than
  silently forwarded.
- a selectorless backend — `UnsupportedBackend`. The shim routes by
  the Service's pod selector, not by Endpoints.
- a missing backend — `BackendNotFound`.
- an unresolved targetPort, including no `spec.port` over a
  multi-port Service — one NodePort per Route, so ambiguity is
  refused, not guessed.
- a selected backend port that speaks a non-TCP protocol —
  `UnsupportedProtocol`. The shim forwards TCP only. The transport is
  part of `serviceMatches` too, so protocol drift under an owned
  Service is repaired, not kept admitted.
- a non-Service target kind.
- a backend name that cannot be a Service name — `UnsupportedBackend`.
  The CRD requires only that `spec.to.name` be nonempty, and the
  reconcile interpolates that value into its authenticated Service
  GET, so the loop reads the backend only under a name that passes
  `validDNS1123Label`. The decision layer and the request path each
  carry the check, so weakening either cannot open the lookup.
- an explicit zero `spec.to.weight` — `UnsupportedBackend`. The
  weight decodes as a pointer, so omitted (the CRD's stored default
  100) and explicit zero stay distinct. A disabled backend is
  refused, never exposed.
- a Route name too long for the derived Service name —
  `UnsupportedRouteName`.
- a hostless Route with no domain source — `NoDomainSource`, the
  message naming the IngressController default. The shim never
  invents a domain.
- a foreign Service under the derived name — `ServiceNameCollision`.
  Never modified.
- a Service still owned by a previous Route instance of the same
  name — `StaleOwnedService`. The garbage collector's to remove.

A refusal removes the owned NodePort first. Never admitted with an
exposure standing. The Route-only refusals (`routeOnlyRefusal`,
`decide`'s head: name, kind, weight, termination, derived-name) are
resolved before any cluster input is read. The backend refusals
(`backendRefusal`, `decide`'s middle) are resolved right after the
backend read and before the domain read. `decide`'s refusal order is
the loop's resolution order — the Route's face, then the backend,
then the domain source — so each refusal is settled by inputs the
ones before it already read. Read errors stay distinct from absence
on both reads. A doubly-broken hostless Route reports the backend's
reason, the author-actionable one.

A failed domain read does not leave a stale exposure standing. The
resolved backend feeds `resolveFailedDomainRead`: under a failed
read, the Service this Route's UID owns is compared against the
resolved backend (`ownedExposureDrifts`, the same `serviceMatches`
the admit path converges through, ownership-gated). A mismatched
exposure is revoked and the status records `DomainSourceReadFailed`,
distinct from `NoDomainSource` (a source read and found empty). A
matching exposure is legitimate and left standing. A stored
`Admitted=True` with no owned exposure is a claim the shim no longer
backs: every later pass re-derives the refusal and re-PUTs it with a
fresh resourceVersion until the write lands, so a single 409 on the
status write cannot leave the stale admission standing for the rest
of a domain outage.

The controller never decodes Route TLS key material. Its route type
carries `spec.tls.termination` and nothing else under `spec.tls`, so
certificate and key fields can never be logged. Route read access
still includes those fields. CI credentials should be disposable.

The client fetch retries a dial-phase failure — a connection never
established — within a bounded 30 s window, 250 ms apart. An HTTP
answer is a verdict and is never retried. Every attempt carries the
remaining window as its request deadline. `waitForPodSucceeded`
stops on the terminal Failed phase and names the fetch's exit. A
fresh NodePort can refuse the first connections for seconds (the
kube-proxy/endpoints programming window), so the retry is what makes
a first-fetch probe reliable.

The self-test probe (Apply and Verify, per watched namespace) is the
exposure path itself: a serving pod and Service, a throwaway Route
with an explicit host (so the probe passes in any profile, including
one without platform-objects — the hostless domain path is the
integration suite's proof), a bounded wait for admission and the
owned NodePort, a client pod fetching the response through
nodeIP:nodePort, and a cleanup that deletes every probe object under
a UID precondition and then waits for the GC to remove the owned
Service. Probe objects carry a `route-shim.kind-ocp.io/self-test`
label whose value is the run's token (eight lowercase hex
characters). The token derives the object names as well as the
labels. The create-returned UID is the cleanup's whole authority: a
create that failed or was never attempted leaves the name entirely
alone, however it is labeled. The leftover sweep is age-gated (only
labeled objects older than one run's budget plus the GC wait, at the
reserved, kind-specific probe names, under a well-formed token), so a
concurrent run's fresh objects are never touched. The reserved names
are the probe's reservation: a workload that takes one and labels
itself with the matching token is impersonating the probe, and no
check can tell it from a leftover. A crashed probe can therefore
neither wedge the next one nor leak an exposure. Verify also reads
the stored RBAC back and fails on drift from the rendered shape
(server-side apply preserves a foreign manager's fields, and a
broadened Role is a security-relevant drift a passing probe says
nothing about), requires the Deployment's `controller`-named
container to run `imageRef()` exactly — by name, not position, not
prefix — and binds its probe to the cluster instance the way
scc-admission does.

A namespace that leaves `watchedNamespaces` keeps its Role and
objects, merely unwatched. The layer never deletes a namespace.

Route-shim fidelity, recorded honestly: the shim is not
openshift/router. It runs no host-network router pods and
multiplexes nothing by host. Every Route gets its own NodePort, so a
client reaches the backend at `nodeIP:nodePort` with any Host header.
The kind node's IP is what resolves. The ingress host is the name a
real cluster would publish. Every Route is effectively passthrough:
edge and reencrypt termination, `insecureEdgeTerminationPolicy`, and
TLS certificate management do not happen. The charts'
`central-reencrypt` Route is still admitted — the NodePort carries
the backend's own TLS untouched, which is passthrough semantics
applied to a reencrypt Route. Recorded as the gap it is. The exposure
authorization follows from the reachability model: whoever can create
a Route in a watched namespace can expose any same-namespace Service
the Route can name, through a NodePort reachable from outside the
cluster. Route creation is itself the exposure grant, where real
OpenShift stands the router's admission and cluster network policy
between. The layer's RBAC grants Route creation to no one, so who
may expose what is the consumer's grant to make.

### The monitoring layer

What runs, where: the prometheus operator v0.70.0 in
`openshift-monitoring` (installed through OLM), the ten
`monitoring.coreos.com/v1` CRDs riding the CSV's bundle, one
Prometheus instance `prometheus-k8s` in `openshift-monitoring`, the
layer's own proof exporter in the workload namespace `stackrox`, the
operator-created governing Service `prometheus-operated`, and the
kube-system Service the operator's kubelet controller still writes.

Sourcing: the bundle is the operatorhub.io catalog's `prometheus`
package, `beta` channel head `prometheusoperator.v0.70.0`,
digest-pinned, `/manifests` committed. The CSV ships two floating
image references — the operator's own image and, inside the operator
Deployment's args, the config-reloader injected into every Prometheus
pod — so the committed manifests are closed through a rewrite table
whose two rows are the named definitions `OperatorImagePin` and
`ReloaderImagePin` (`ImagePins` derives from them, so the
regeneration table and the checks read one source). The regeneration
tool (`make pin-monitoring-catalog`) re-resolves every floating tag
and refuses one that moved under its pin. Same-tag drift is a respin,
not a silent rewrite. Every CSV image reference must verify an
immutable digest and multi-arch (linux/amd64 and linux/arm64 — the
arm64 gate). The choice is the channel head, not the newest
prometheus-operator GitHub release: the operatorhub.io feed is what a
real OLM consumer would resolve. The feed lags the project's releases
(0.70.0 is a 2024-04 release). The lag is accepted. The pin is a set,
not a race.

Watch scope: the committed CSV carries
`--namespaces=openshift-monitoring` on its operator container,
inserted by the regeneration tool's byte-level splice beside the
reloader argument line. The shared catalog validator
(`monitoring/catalog/catalog.go`) fails closed on the whole process
shape: no init containers, exactly one operator container, the
image's own entrypoint, exactly the pinned bundle's three arguments
(the kubelet-endpoints Service target, the reloader image argument,
and the watch scope), and slot-exact image pins — the operator
container's image must be exactly the operator pin's digest, the
reloader argument exactly the reloader pin's, so a role swap between
the slots is a refusal at assembly time. The pinned operator's
operand-specific namespace flags
(`--prometheus-instance-namespaces` and its siblings) take precedence
over the allow list for their operand's custom resources, so no
namespace argument may ride beside the scope. A regenerated bundle
committed without the transform, or a hand edit removing the
argument, fails at assembly time.

Catalog delivery: a self-assembled file-based catalog (801,637 bytes
at this pin) in one immutable ConfigMap, one key, subPath-mounted as
the single file in an otherwise-empty served directory, the opm
server pod, the `olm.catalogSource` pod label, the gRPC health
probe. The delivery gates: the identity env
(`KIND_OCP_CATALOG_SHA256`) in the pod's immutable spec, the
immutable-ConfigMap-plus-bytes binding read before anything is
applied, the both-absent surviving-install check (the Subscription
and the CSV a live install leaves behind), the retained CatalogSource
`spec.image` refusal (checked first, because the unpinned registry
pod OLM would run deletes the delivery the binding gate reads), and
the retained Subscription `spec.config` refusal. The opm pin is the
layer's own constant, bumpable alone.

The OperatorGroup is OwnNamespace-scoped to `openshift-monitoring`.
OLM binds the CSV's clusterPermissions with a ClusterRoleBinding
regardless of the group's scope, so the operator's cluster-wide
watches work under it.

The instance: `prometheus-k8s` is the name real OpenShift's
cluster-monitoring gives its platform instance, and the
ServiceAccount name the StackRox charts bind their workload-namespace
scrape Role to (`central-prometheus-k8s` binds `prometheus-k8s` from
`openshift-monitoring`), so the consumer's own RoleBinding grants
this instance its scrape access verbatim. `spec.image` is the
digest-pinned `quay.io/prometheus/prometheus` at v2.48.0 — the
operator's compatibility-matrix default at this bundle pin — so the
operand never floats. The label selectors are empty maps, not nil: a
nil selector selects nothing, an empty map selects everything. The
`serviceMonitorNamespaceSelector` and `ruleNamespaceSelector` carry
the well-known `kubernetes.io/metadata.name` label naming
`openshift-monitoring` (cluster-monitoring's
`openshift.io/cluster-monitoring` tenant label is not reimplemented).
`arbitraryFSAccessThroughSMs.deny` is set: the operator refuses a
selected ServiceMonitor whose endpoints carry a `bearerTokenFile` or
a TLS config naming files — the channel to the files the Prometheus
pod reads, its mounted ServiceAccount token among them. Secret-backed
credentials and every other endpoint field stay the writer's to
choose.

Discovery: the operator at this pin generates `kubernetes_sd_configs`
with the **endpoints** role for ServiceMonitors
(`endpointSliceSupported` is hard-false at v0.70.0), so scrape
discovery is the Prometheus pods' own API access. Verified live that
k8s 1.36 still populates the deprecated Endpoints API for selector
Services (mirrored), which is what makes the whole path work. The
proof therefore includes the chart's own RBAC shape: a Role in the
workload namespace granting get/list/watch on services, endpoints,
and pods to the layer's `prometheus-k8s` ServiceAccount.

Ingress boundary: the pinned operand v2.48.0 is an affected release
of CVE-2026-42154 — the remote-read endpoint allocates from a
snappy-declared length before validation, an unauthenticated
denial of service rated High. No fixed release exists inside the
pinned operator's compatibility matrix (its last entry is 2.48.0
itself; the fixes are 3.5.3 and 3.11.3 only, both outside the
matrix). The advisory's own workaround is a firewall in front of the
endpoint, which is what the boundary is: a NetworkPolicy in
`openshift-monitoring` selecting the governing Service's own pod
selector (`app.kubernetes.io/name: prometheus`, read from the pinned
operator's `makeStatefulSetService` — the pods the affected listener
is reachable through are exactly the pods it bounds), policing
Ingress, carrying no ingress rule at all (any rule is an allowance,
and a rule with no `from` matches every source). The node-local
paths that must survive the deny — the kubelet's probes and the
apiserver's service proxy, the verifier's own read path — need no
allowance on this substrate: kindnet's nftables table queues
pod-destined traffic to a userspace verdict and its `meta skuid 0
accept` rule exempts the node's own root processes. The policy is
applied in its own apply before the proof objects' apply, so the
Prometheus CR cannot be written before the policy object exists and
a failed boundary apply writes no proof object at all. The object's
presence is not its enforcement — the CNI programs the rule in its
own time. The live probe proves the closure once the instance runs.

The boundary probe (standing constraints): one throwaway pod, a
generated name (so no run can collide with a pod another run or
workload holds), in the workload namespace outside the bounded one,
running the layer's own exporter image in dial mode (the cluster's
own local image, `imagePullPolicy: Never`, stdlib-only). The one pod
dials two targets sharing its networking: the exporter's own Service,
which must connect (the instrument check — a probe that cannot
connect anywhere certifies nothing), and the governing Service's web
port, which the boundary must refuse. Each dial resolves its target
first, then dials, printing one classified line (`control`/`verdict`
plus `connected`/`timeout`/`refused`/`resolve-failed`/`error`). The
exit code is the verdict, read from the pod's termination result:
0, the boundary held. 3, the boundary is open (both dials connected)
— the one refusal a just-applied policy's node enforcement can still
converge out of. 1, a broken instrument. Every other refusal fails
immediately. An open boundary is re-probed within a dedicated
5-minute budget, 10 s apart, and the convergence loop derives its own
deadline so every probe's wait expires strictly inside it (a policy
the API accepted is not enforced on the node until the policy
controller converges, slower on a loaded CI runner). The probe
container runs with `TerminationMessagePolicy: FallbackToLogsOnError`,
so the kubelet puts the probe's log tail — the classified lines, the
exporter's own words for which dial failed and how — into the
termination message a non-zero exit surfaces. A DNS timeout reads
"i/o timeout" in its raw error but classifies `resolve-failed`, a
broken probe and never a pass. The pod's log API is never read. The
probe never deletes anything it did not create: the created pod's UID
is the whole authority for its UID-preconditioned, read-confirmed
removal.

Proof objects: chart-shaped, grounded in the pinned chart tarballs.
ServiceMonitor in `openshift-monitoring` with
`namespaceSelector.matchNames: [stackrox]`, a `selector` on the
workload's component label, a `/metrics` endpoint at a 30 s interval.
PrometheusRule in `openshift-monitoring` carrying a recording-rule
group. One recorded divergence: the charts' endpoint carries
service-ca TLS with certificate files mounted inside the platform
Prometheus pod — machinery that exists only in cluster-monitoring —
so the proof endpoint scrapes plain HTTP. The proof target is the
layer's own exporter (embedded stdlib-only source, digest-pinned
builder, content-hashed tag, `imagePullPolicy: Never`), one gauge
served on `/metrics`. The scrape assertion depends on nothing the
layer does not own, and the gauge is the content check: a scrape
that delivered no content cannot pass as one that did.

Assertions run through the Prometheus HTTP API behind the apiserver's
service proxy — `ProxyGet` on `http`, `prometheus-operated:web` — no
extra client pod, no port-forward. Four conditions under one bounded
wait: the target's `up` is 1, the exporter's gauge is 1, the rule
group is loaded (`/api/v1/rules`), and the recorded series evaluates
to 1. The last two prove the rule path is real, not merely
CRD-accepted. The client is the redirect-refusing construction
(`NewNoRedirectClientFromConfig`), one client for the whole layer.

The rollout wait is the runtime-inputs proof: the expected side is
the CSV's declared pod template plus OLM's one
`OPERATOR_CONDITION_NAME` env append (containers only) — nothing
else, because this CSV declares no command, env, envFrom, volumes,
mounts, or init containers and the apiserver adds nothing to the
compared fields. The comparison covers every container's image,
command (one field, semantic equality, never quoted — the declaration
is pinned to the image's entrypoint, so any live entry is an
injection), args (by position — the reloader digest lives here), env,
envFrom, and volume mounts, and the pod spec's volumes — ordered,
reporting entry names only, never contents. A future bundle needing
more defaulting fails the wait closed, named.

Verify's catalog-delivery check states the absolute requirements a
read-only check owes: the pod present, non-terminating, Ready, its
content identity matching the assembled stream, its `catalog`-named
container running the pinned opm image (by name, not position), the
ConfigMap present, immutable, byte-identical. The Service the
CatalogSource's address resolves to must be present, ClusterIP-typed,
carry the catalog port over TCP, forward to the numeric targetPort
the render pins, and select the server pod — selector keys must
exist on the pod's labels with equal values, because an
equality-based selector naming an absent key selects nothing. The
CatalogSource must be present and address the layer's server exactly.
The retained `spec.image`/`spec.config` fields are Verify findings
too. The boundary's shape findings — the policy present, selecting
the governing Service's pod set (labels equal, no expressions —
either half can broaden the selected pod set), policing Ingress,
zero ingress rules — run beside the live probe after the problems
gate. The exporter image read in Verify is the locally derived
`imageRef()`, so a drifted deployment fails before the probe could
run against an image the cluster does not carry. The wiring checks
claim exactly what they read: the expected wiring behind the address,
not an end-to-end probe.

Settings: none. Everything the layer applies is pinned content or
fixed identity. Any key under `layers.monitoring` is a validation
error.

Monitoring fidelity, recorded honestly: the monitoring stack is not
cluster-monitoring. No `openshift.io/cluster-monitoring` selector
policy, no Alertmanager, no telemetry stack, no user-workload
monitoring split, and the proof endpoint scrapes plain HTTP where the
charts' carry service-ca TLS. One Prometheus instance serves the
cluster, taking its ServiceMonitor and PrometheusRule inputs from
`openshift-monitoring` alone, and the operator's watch is scoped to
the same namespace — so whoever can create either object there
controls what this instance scrapes and which rules it evaluates. A
multi-tenant consumer must treat monitoring.coreos.com creation in
`openshift-monitoring` as any other write grant in that namespace.
The operator keeps its cluster-wide RBAC and its kubelet controller
still writes its kube-system Service: the watch scope bounds what the
operator reconciles, not what its identity may do, so
`openshift-monitoring` itself must be a trusted namespace. What the
scoping does not bound: RBAC governs what the Prometheus pods can
discover through the Kubernetes API, never what credentials a scrape
configuration may use or what HTTP destinations it may reach — a
writer inside the scope can point the instance's scrapes at anything
the Prometheus pod can connect to. Real OpenShift authenticates the
platform Prometheus's web endpoint (the bearer token
`cluster-monitoring-view` grants); this substrate bounds the same
endpoint at ingress, because nothing in the layer can stand in front
of the listener the way OCP's serving machinery does. Whoever can
write a NetworkPolicy in `openshift-monitoring` can re-open what the
boundary closed. The `arbitraryFSAccessThroughSMs.deny` denial is the
layer's one divergence from the platform instance's own posture: real
OpenShift's `prometheus-k8s` leaves it unset, because the service-ca
file machinery its pod mounts is exactly what the charts'
ServiceMonitors name — so the charts' file-referencing monitor is
accepted by the served CRDs here but refused at selection. That is
the service-ca fidelity gap recorded under Open items. What is
proven: the ten monitoring.coreos.com CRDs the charts apply exist and
accept their exact objects, a ServiceMonitor of the charts' shape is
selected and scraped, a PrometheusRule of the charts' shape is loaded
and evaluated, and the web listener is refused from an unrelated
workload while the verifier's apiserver-proxy reads keep answering.

## Decisions

Binding decisions and the reason each holds:

1. **SCC membership is the bindata's whole `scc-*` directory.** A
   curated list can lag a release. The `crb-*` bindings stay out:
   without SCC admission they are inert.
2. **The Route CRD rides the existing CRDSources pattern.** The
   pinned module already carries the real manifest, and the
   Established-plus-real-schema Verify already exists. No new
   sourcing machinery.
3. **The shim is a per-Route NodePort Service, not a router
   Deployment.** Recorded honestly in the README and here.
4. **The domain comes from the `IngressController default` object
   the platform-objects layer applies.** The shim and the platform
   agree on one domain source. The shim never invents a domain: a
   hostless Route with no IngressController default is refused with
   `NoDomainSource`.
5. **The default watched namespace is the Kubernetes `default`
   namespace.** Consumer-neutral, created if absent. A consumer
   releasing its Routes elsewhere overrides it.
6. **Monitoring comes through OLM from the pinned operatorhub.io
   community bundle.** One sourcing story for the operator and the
   CRDs, and the CRDs are exactly the ones the pinned operator ships.
7. **The monitoring namespace is `openshift-monitoring`.** The
   charts' templates name it literally, so the layer's proof objects
   and the consumer's objects meet in the namespace the consumer's
   templates already target.
8. **The instance is named `prometheus-k8s`.** The ServiceAccount
   name the charts bind their scrape Role to, so the consumer's own
   RoleBinding grants this instance verbatim.
9. **`arbitraryFSAccessThroughSMs.deny` is set.** A deliberate
   divergence from the platform instance's own posture (see
   fidelity above): without SCC admission machinery, the file-backed
   credential channel is the one boundary the layer can close.
10. **The operator's watch is scoped through a checked CSV transform,
    not the OperatorGroup.** OLM binds the CSV's clusterPermissions
    cluster-wide regardless of the group's scope, so the
    OperatorGroup cannot bound what the operator reconciles — the
    `--namespaces` argument can.
11. **The boundary is a selector-scoped default-deny with no allow
    list, not a node ipBlock allow list.** The node-local paths
    survive through kindnet's own root-process exemption on this
    substrate, and node/pod-CIDR discovery machinery is its own
    failure surface.
12. **The probe's verdict is the dial container's exit code, never
    log parsing.** One verdict protocol. The classified lines stay
    printed as the diagnostic beside it.
13. **Registration order is dependency-safe, documented at the
    registration site** (`internal/builtin`): config-openshift,
    node-labels, olm, openshift-api-crds, platform-objects,
    scc-admission, service-ca, machine-config, route-shim,
    monitoring. route-shim needs the Route CRD (openshift-api-crds
    precedes it); monitoring needs olm. The old "scc-admission last
    by convention" is gone.
14. **Builder pins are per-layer constants, deliberately
    independent** (same value today, each bumpable alone). The
    check-pins inventory maps every pinned input to its enforcing
    file, and one shared entry would blur which bump procedure each
    builder carries.
15. **The OLM release-manifest fetch retries delivered statuses, not
    only dial failures** (dial failures, 408, 429, the 5xx class,
    and 618). The observed create failures were GitHub CDN
    `618 jwt:expired` answers, which a dial-only rule would not
    cover. Retrying a delivered GET is safe because every 200 answer
    is verified against the reviewed digest before anything is
    applied.

## Constraints

- **Profiles.** The full profile is every registered layer in
  registration order (ten at this writing). The minimal profile is
  empty. kind-ocp never adds layers to a live cluster: a full-profile
  cluster created before this item refuses reuse after the upgrade —
  delete and re-create, by design.
- **Image and object sizes.** The three local layer images
  (scc-admission webhook, route-shim controller, monitoring exporter)
  total ~43 MB. The assembled catalog is 801,637 bytes in one
  ConfigMap — ~181 KB of headroom over the delivery's 64 KiB safety
  margin under the ConfigMap size limit, so a bundle bump that grows
  the catalog must re-check the shape. The openshift-api-crds
  manifest size bound is 196,809 bytes; the Route manifest is 39,673.
- **Budget** (measured 2026-12-02, Docker Desktop 28.1.1, at the
  then-eight-layer full profile — service-ca and machine-config
  postdate it, so re-measure before quoting): create 279 s cold and
  273 s warm for the default 2-cluster full-profile run (cold and
  warm converged, because the dominant cost sits inside the ephemeral
  node containers pulling the OLM, operator, reloader, and Prometheus
  images into each node's containerd); three full clusters 239 s; a
  minimal pair 52 s; a no-op re-run 20 s; verify 27 s; delete ~1 s;
  the cold integration suite ~26.5 min. Idle: ~1.8–2.0 GiB RAM and
  8–20 % of one CPU per node container (the monitoring stack roughly
  doubled the six-layer-era ~1 GiB), ~1.8 GB in-node containerd per
  node.
- **Endpoints-role discovery.** The operator v0.70.0's scrape
  discovery depends on the served Kubernetes still populating the
  deprecated Endpoints API (verified at k8s 1.36). A future k8s that
  stops mirroring Endpoints breaks the path — revisit at a bundle
  bump that carries `endpointSliceSupported`.
- **Mutation overlays never live in the tree as `.go` files.** The
  compliance proof's import-boundary test walks every `.go` file in
  the repository. Overlays carry a `.mutation` suffix and the runner
  copies each to a real `.go` file in its throwaway overlay
  directory.
- **Route-shim and monitoring images are built at create** from
  embedded stdlib-only source with digest-pinned builders and
  content-hashed tags, `imagePullPolicy: Never`, scratch final stage.
  The buildx CLI plugin is required under the full profile.

## Procedures

- Bump procedures live in [maintenance.md](../maintenance.md): the
  monitoring-catalog bump (the bundle, CSV version,
  `OperatorImagePin`/`ReloaderImagePin`, and the operand move
  together; `CatalogServerImage` reties only when the OLM release
  moves) and the three-builder entry (the scc-admission, route-shim,
  and monitoring builder pins move with go.mod's Go version; a bump
  rolls the built image through the content-hashed tag).
- `make pin-monitoring-catalog` round-trips: the committed manifest
  set minus the scope line, spliced, is the committed set
  byte-for-byte. The property is pinned hermetically; a bundle bump
  relies on it.
- check-pins reads 22 inventory entries for this surface. The
  monitoring crane, catalog-server image, and Prometheus operand are
  wired checks. The monitoring bundle and CSV image digests and the
  two builder images are excluded, each with its recorded reason (the
  bundle digest is a multi-gigabyte read the weekly check does not
  make; the builders are per-layer constants the inventory's rule
  maps to their enforcing files).
- Anyone asserting on a Route refusal status through unstructured:
  `NestedString` cannot index a slice with string keys in this
  apimachinery — read the conditions through the marshaled status
  JSON, or the message reports missing what is present.

## Open items

- **CVE-2026-42154.** No fixed release exists inside the pinned
  operator's compatibility matrix. Reassess at every bundle bump; a
  bundle whose matrix includes a fixed release should take it and
  record whether the boundary stays.
- **The service-ca scrape gap.** The charts' ServiceMonitors carry
  file-referencing TLS (service-ca certificate files). They are
  accepted by the served CRDs but refused at selection by
  `arbitraryFSAccessThroughSMs.deny`, and nothing on this substrate
  mints the platform client certificates, so the monitors are created
  but never scraped. The serving half that does work is
  [service-serving-cert](service-serving-cert.md)'s.
- **Monitoring fidelity limits are standing, not scheduled for
  closure:** no Alertmanager, no telemetry stack, no user-workload
  monitoring split, a plain-HTTP proof endpoint, an ingress-bounded
  web listener where the platform authenticates.
- **Route-shim fidelity limits are standing, not scheduled for
  closure:** no router-side TLS termination, the published host is a
  name no DNS resolves, `reencrypt` rides passthrough semantics.
