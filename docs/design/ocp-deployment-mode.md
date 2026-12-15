# 13. OpenShift deployment-mode enablement — design record (§13)

Moved verbatim from docs/PLAN.md §13 in the 2026-12-15 docs split; the § number is preserved for cross-references.

The §7 roadmap item as built. The problem it solves: a consumer that
*deploys* in OpenShift mode cannot run here. The StackRox charts with
`env.openshift` unset auto-detect OpenShift from the served
`config.openshift.io/v1`, then apply the objects that follow —
observed live: ServiceMonitor and PrometheusRule into
`openshift-monitoring`, rejected because no `monitoring.coreos.com/v1`
CRDs exist. The motivation is CI parity: promoting this substrate to
carry part of StackRox's real-OCP verification means running the same
`env.openshift=true` values real OpenShift CI runs, so the code path
under test is the production one. The substrate's OpenShift-ness
until now serves monitored workloads (the CO proof); this item makes
it serve deploying ones.

Standing decisions, made up front:

- **SCC set membership** — every `scc-*` manifest the pinned
  kube-apiserver-operator commit's bootkube bindata ships (13:
  anyuid, hostaccess, hostmount-anyuid, hostmount-anyuid-v2,
  hostnetwork, hostnetwork-v2, nested-container, nonroot, nonroot-v2,
  privileged, restricted, restricted-v2, restricted-v3 — there is no
  plain "hostmount" SCC; the scoping brief's "14" counted a manifest
  the commit does not carry, caught at the first regeneration).
  Grounding: that directory is what OpenShift itself installs at the
  pinned commit, so the set is "the standard set" by construction, not
  a curated list that can lag a release. The `crb-*` manifests beside
  them (system:authenticated bound to restricted-v2/restricted-v3)
  stay out: without SCC admission the bindings are inert, and no
  grounded consumer need has appeared. The charts bind to nonroot-v2
  through Roles, which needs only the SCC object to exist.
- **Route CRD sourcing** — `routes.route.openshift.io` rides the
  openshift-api-crds layer's existing fetch pattern (CRDSources entry
  + generated digests + cache), because the pinned openshift/api
  module already carries the real manifest
  (`route/v1/zz_generated.crd-manifests/routes.crd.yaml`) and the
  layer's Established-plus-real-schema Verify already exists. No new
  sourcing machinery.
- **Route shim mechanics** — the shim is a per-Route NodePort
  Service, not a router Deployment. Each Route's backing Service is
  named `<route-name>-route-shim`, carries the target Service's pod
  selector and the Route's resolved backend port, is type NodePort,
  and is owned by the Route through an ownerReference (the
  apiserver's GC removes it when the Route goes). `status.ingress` is
  populated the way the real router shapes it — host, routerName
  "default" (the IngressController the domain is read from),
  wildcardPolicy, the Admitted condition — through the status
  subresource. The domain comes from the `IngressController default`
  object the platform-objects layer already applies
  (`apps.kind-platform.example.com`): that object is the router's own
  configuration, so the shim and the platform agree on one domain
  source instead of the layer adding a second one.
- **Route shim fidelity, recorded honestly** — the shim is not
  openshift/router. It runs no host-network router pods and
  multiplexes nothing by host: every Route gets its own NodePort, so
  a client reaches the backend at `nodeIP:nodePort` with any Host
  header, not through the DNS name in `status.ingress` (the kind
  node's IP is what resolves; the ingress host is the name a real
  cluster would publish). Every Route is effectively passthrough:
  edge and reencrypt termination, `insecureEdgeTerminationPolicy`,
  and TLS certificate management do not happen — the grounded
  consumer's default Route (StackRox central) is passthrough. A
  target Service with no pod selector (manually managed Endpoints)
  is refused with Admitted=False naming the reason: the shim routes
  by selector, not by endpoints. The charts' `central-reencrypt`
  Route (termination reencrypt) is still admitted — the NodePort
  carries the backend's own TLS untouched, which is exactly
  passthrough semantics applied to a reencrypt Route; recorded as
  the gap it is. The exposure authorization follows from the
  reachability model: whoever can create a Route in a watched
  namespace can expose any same-namespace Service the Route can
  name, through a NodePort reachable from outside the cluster —
  Route creation is itself the exposure grant, where real OpenShift
  stands the router's admission and cluster network policy between.
  The layer's own RBAC grants Route creation to no one (the
  controller reads and updates; the self-test probe's throwaway
  Route is applied through the admin credentials, not a grant), so
  who may expose what is the consumer's grant to make.
- **Monitoring sourcing** — the prometheus operator comes through
  OLM from a pinned operatorhub.io community-operators bundle, the
  Strimzi pattern whole: bundle digest pinned, `/manifests`
  committed, every CSV image reference verified an immutable digest
  and multi-arch (linux/amd64 and linux/arm64 — the arm64 gate), a
  self-assembled file-based catalog served by the pinned opm image,
  CatalogSource + OperatorGroup + Subscription, the bounded waits and
  the delivery gates. The monitoring.coreos.com/v1 CRDs ride the
  CSV's bundle — the OLM-native path, what a real cluster does —
  rather than a second pinned fetch: one sourcing story for the
  whole monitoring surface, and the CRDs are exactly the ones the
  pinned operator ships.
- **Monitoring namespace** — `openshift-monitoring`, because that is
  where the charts' OpenShift mode lands its ServiceMonitors and
  PrometheusRules (their templates name it literally), so the layer's
  proof objects and the consumer's objects meet in the namespace the
  consumer's templates already target.
- **Monitoring proof shape** — the proof ServiceMonitor and
  PrometheusRule are shaped like the charts' OpenShift mode (grounded
  in the pinned chart tarballs): ServiceMonitor in
  `openshift-monitoring` with a `namespaceSelector` naming the
  workload namespace, a `selector` on the workload's component label,
  a `/metrics` endpoint with a 30s interval; PrometheusRule in
  `openshift-monitoring` carrying a recording-rule group. The proof
  target is a tiny exporter the layer itself builds (the scc-admission
  precedent: embedded stdlib-only source, digest-pinned builder,
  content-hashed tag) — not a third-party image, so the scrape
  assertion depends on nothing the layer does not own. The
  assertions run through the Prometheus HTTP API
  (`/api/v1/query` for the target's `up`, `/api/v1/rules` for the
  rule group), queried host-side through the apiserver's service
  proxy — no extra client pod, no port-forward.
- **Monitoring fidelity, recorded honestly** — the monitoring stack
  is not cluster-monitoring. One Prometheus instance serves the
  cluster, taking its ServiceMonitor and PrometheusRule inputs from
  `openshift-monitoring` alone (namespace selectors on the
  well-known `kubernetes.io/metadata.name` label —
  cluster-monitoring's `openshift.io/cluster-monitoring` tenant
  label is not reimplemented), and the operator's watch is scoped to
  the same namespace through the committed CSV's `--namespaces`
  argument, so the instance's input surface is exactly the trusted
  namespace: whoever can create a ServiceMonitor or PrometheusRule
  in `openshift-monitoring` controls what this instance scrapes and
  which rules it evaluates, and a multi-tenant consumer must treat
  monitoring.coreos.com creation there as it treats any other write
  grant in that namespace. What that scoping does not bound is
  recorded plainly: RBAC governs what the Prometheus pods can
  discover through the Kubernetes API, never what credentials a
  scrape configuration may use or what HTTP destinations it may
  reach — a writer inside the scope can point the instance's
  scrapes at anything the Prometheus pod can connect to. The
  instance denies file-backed scrape credentials
  (`arbitraryFSAccessThroughSMs.deny`: the operator refuses a
  selected ServiceMonitor whose endpoints carry a `bearerTokenFile`
  or a TLS config naming files — the channel to the files the
  Prometheus pod reads, its mounted ServiceAccount token among
  them), while secret-backed credentials and every other endpoint
  field stay the writer's to choose. The operator keeps its
  cluster-wide RBAC (the CSV's clusterPermissions, which OLM binds
  with a ClusterRoleBinding regardless of the OperatorGroup's
  scope) and its kubelet controller still writes its kube-system
  Service: the watch scope bounds what the operator reconciles, not
  what its identity may do, so `openshift-monitoring` itself must
  be a trusted namespace on any consumer cluster. The denial is
  the layer's one divergence from the platform instance's own
  posture: real OpenShift's `prometheus-k8s` leaves it unset,
  because the service-ca file machinery its pod mounts is exactly
  what the charts' ServiceMonitors name — so the charts'
  file-referencing monitor is accepted by the served CRDs here but
  refused at selection, which is the service-ca fidelity gap
  recorded below, not a half-imitation. The proof endpoint scrapes
  plain HTTP (the charts' ServiceMonitor endpoints carry service-ca
  TLS with certificate files mounted inside the platform Prometheus
  pod — machinery that exists only in cluster-monitoring, so the TLS
  shape is the recorded gap, not a half-imitation), and there is no
  Alertmanager, no telemetry stack, no user-workload monitoring
  split. What is proven: the CRDs the charts apply exist and accept
  their objects, a ServiceMonitor of the charts' shape is selected
  and scraped, and a PrometheusRule of the charts' shape is loaded.
- **Layer wiring** — registration order grows to
  config-openshift, node-labels, olm, openshift-api-crds,
  platform-objects, scc-admission, route-shim, monitoring:
  route-shim needs only the Route CRD (openshift-api-crds precedes
  it), monitoring needs olm. Both sit after scc-admission, which
  stays "last by convention" no longer — the convention becomes
  "dependency-safe order, documented at the registration site". The
  full profile grows by two layers; the minimal profile is unchanged.
  Existing full-profile clusters refuse reuse after the upgrade
  (kind-ocp never adds layers to a live cluster) — delete and
  re-create, by design.

Per-increment sections land below as the increments land.

### The standard SCC set (increment 1)

- The set is `UpstreamSCCNames` in `internal/layers/platformobjects`
  (pins.go): 13 SCCs, alphabetical. The scoping brief's "14 scc-*
  manifests at that commit" was off by one — there is no plain
  "hostmount" SCC in the bootkube bindata (the live directory listing
  names 13 `scc-*` files plus two `crb-*` ones), and the first
  regeneration fetch refused the phantom 14th with a 404. The
  membership rule stands unchanged: everything the directory ships
  under `scc-*`, no curation.
- `AssembleSCCsAsset` now takes the whole set (a name-keyed map):
  every `UpstreamSCCNames` entry must be present and pass
  `ValidateSCCManifest`, entries outside the set are refused (a
  caller and the pin table drifting apart is an error, not a silent
  drop), the manifests are assembled in set order, and the assembled
  stream is validated to decode to exactly the set — the
  lost-terminal-newline class of breakage still dies at assembly
  time. The header lists every source path.
- tools/regenerate fetches the 13 manifests (fixtures
  `scc-<name>.yaml`, 11 new), assembles through the shared function,
  and writes; tools/check-pins serves the same list —
  `managedSCCNames` is now the pins package's own list, so the
  checker, the writer, and the layer's fixture tests read one
  constant. The committed `sccs.yaml` carries the 13 documents.
- The layer's Apply and Verify needed no structural change — the
  create-semantics loop and the per-object field check were already
  generic over the asset's contents; the wording that said "two SCCs"
  is updated everywhere it appeared (package doc, README layer table
  included, so no false claim survives the increment).
- Verified live (2026-12-01, Docker Desktop 28.1.1): `make regenerate`
  produced the asset and fixtures from the pinned commit; the
  hermetic suite passes (`go test ./...`, golangci-lint 0 issues);
  the Docker-gated integration test `TestCreateWithPlatformObjectsLayer`
  passed (108 s) — create installs all 13 ("installed the
  SecurityContextConstraints sccs=13 recreated=13" on the reconcile
  run, 12 after the tamper regression deletes one), verify passes,
  and the tamper-recovery path converges; `make check-pins` exits 0
  with the platform-objects entry reporting current over the
  13-manifest comparison in both directions. The create-cost delta
  of the larger set is unmeasurable in the layer's apply step
  (~100 ms for 13 creates and status writes); §5.2's re-measure
  stays with increment 5, where the layers that actually cost
  (two image builds, an OLM install) land.

### The Route CRD (increment 2)

- `routes.route.openshift.io` is the 19th row of the
  openshift-api-crds layer's `CRDSources` — the route group last,
  after config, operator, and security, matching the table's
  group-ordered comment. The pinned openshift/api module carries the
  real manifest at
  `route/v1/zz_generated.crd-manifests/routes.crd.yaml`, so the
  existing machinery covers it with no new sourcing code: the
  regenerated pin file records its digest, the per-commit cache
  stages it, the Established wait polls it, Verify's real-schema
  check reads it, and the weekly Cincinnati comparison fetches it
  with the rest. The size bound is unchanged (196809 bytes — the
  Route manifest is 39673, well under the largest).
- The layer stays CRD-only. It reads nothing from platform-objects
  and creates no objects; the IngressController-domain dependency
  the route-shim layer (increment 3) has lives in that layer alone,
  so a custom profile running openshift-api-crds without
  platform-objects keeps working. The increment-3 checklist now
  defines the no-domain case (a Route with no `spec.host` and no
  `IngressController default` to read: Admitted=False naming the
  missing domain source — the shim never invents a domain).
- The Route CRD supersedes no placeholder — config-openshift serves
  no Route API — so it installs fresh over nothing. The
  downgrade-realness regression keeps covering the config group's
  CRDs; the Route entry's realness rides the same per-version schema
  check (TestCRDSourcesAgainstModule runs realCRDSchema over the
  module's Route manifest).
- Every "18 CRDs" reference in code, comments, and docs is now 19:
  the layer's doc comments, the cache's, the pin tool's, check-pins'
  inventory entry name ("openshift/api CRDs (19 consumed
  manifests)") and its test fixtures, the integration test's
  independent name list, README (network endpoints, layer table,
  pins table), and this plan. README's "no Route API is applied"
  limitation claim became false the moment this landed, so it is
  rewritten to the true claim (the API is applied, no router serves
  it — reachability is increment 3's); the Strimzi example's
  equivalent claim got the same rewording — increment 3 reworks both
  again for the shim's NodePort reachability, per increment 5.
- The integration test grew one live use beyond the table: a
  passthrough Route of the shape a deploying consumer's OpenShift
  mode creates round-trips through the served schema (spec.host
  preserved, `status.ingress` empty — nothing serves Routes yet),
  then is deleted. The route-shim layer's self-test probe (a Route
  reached through its NodePort) is the increment-3 proof.
- Folded in from the increment-1 gates: `AssembleSCCsAsset`'s two
  drift refusals (a missing set member, a manifest outside the set)
  now have direct subtests naming the culprit; the SCC membership
  assertion in the layer's asset tests is anchored independently of
  `UpstreamSCCNames` (the recorded `scc-*.yaml` fixture inventory on
  disk — a name dropped from the list and regenerated leaves a
  stale fixture behind, which now fails the test); the stale
  two-SCC embed comment on `assets.PlatformObjectsSCCs` names the
  13-manifest set it actually embeds.
- Verified live (2026-12-01, Docker Desktop 28.1.1): `go generate`
  rewrote the pin file (19 digests, largest manifest 196809 bytes)
  with the Route digest matching an independent hash of the module's
  manifest bytes; the hermetic suite passes (`go test ./...`,
  golangci-lint 0 issues); the Docker-gated integration test
  `TestCreateWithOpenshiftAPICRDsLayer` passed (44.5 s) — the cold
  run fetches and applies `crds=19` from the pinned commit, the
  reconcile run serves them `fromCache=true`, the smoke Route
  round-trips, and the downgrade regression still FAILs Verify and
  recovers; `go run ./tools/check-pins` exits 0 with the
  openshift/api entry reporting "19 CRD manifest digests, verified
  at fetch" over a live 19-manifest comparison (its drift verdict —
  5 changed manifests at the newest stable payload's commit — is
  the same signal the 18-manifest comparison already reported, with
  the Route manifest among the unchanged).

### The Route shim (increment 3)

- The layer is `internal/layers/routeshim`, registered after
  scc-admission (the Route CRD it needs precedes it; the registration
  comment at `internal/builtin` now documents dependency-safe order
  instead of "scc-admission last by convention"). The controller
  source is `assets/route-shim` — a standalone stdlib-only module
  (main, kubehttp, reconcile, loop), in place a normal tested package
  of this repo, copied into the docker build context the way
  scc-admission's webhook source is: digest-pinned builder (its own
  constant, same digest as scc-admission's today, bumpable alone),
  content-hashed tag (`localhost/kind-ocp/route-shim:sha256-…`),
  `imagePullPolicy: Never`, scratch final stage.
- The controller polls (2 s interval, a list per watched namespace —
  no watch stream, so no resourceVersion bookkeeping), and every
  reconcile re-reads the Route's own inputs, so backend and domain
  changes converge within one interval. Readiness (`/healthz` on
  8081) turns ready only after one full pass over every watched
  namespace succeeds. Its RBAC is exactly what the reconcile issues:
  get/list routes, update routes/status, get/create/update/delete
  services in each watched namespace, plus get on
  ingresscontrollers/default alone (`resourceNames`) in
  openshift-ingress-operator. No Secrets, no pods, no watch verbs.
  The domain-read Role and its binding carry their own name
  (`route-shim-controller-domain`), distinct from the
  watched-namespace pair's: a watched namespace may legitimately be
  the domain-read namespace itself, and the two Roles then coexist
  there instead of colliding on one object (one object cannot carry
  two rule sets, and the drift check would fail both readings of
  it).
- The verdict core (`assets/route-shim/reconcile.go`) is pure —
  Route, target Service, and domain in; verdict, Service shape, and
  status shape out — and the refusal set is: edge termination (the
  shim cannot terminate TLS, and an edge Route's backend port is
  plain HTTP, so the Route's HTTPS contract is unservable — refused
  rather than silently forwarded), a selectorless backend (the shim
  routes by the Service's pod selector, not by Endpoints), a missing
  backend, an unresolved targetPort (including no spec.port over a
  multi-port Service — one NodePort per Route, so ambiguity is
  refused, not guessed), a selected backend port that speaks a
  non-TCP protocol (UDP, SCTP — reason `UnsupportedProtocol`; the
  shim forwards TCP only, the transport the real router forwards,
  so it never admits a UDP backend behind a TCP NodePort — the
  transport is part of `serviceMatches` too, so protocol drift
  under an owned Service is repaired rather than kept admitted with
  the wrong transport), a non-Service target kind, a backend name
  that is not a Service name (the CRD requires only that
  `spec.to.name` be nonempty — no pattern — and the reconcile
  interpolates that value into its authenticated Service GET, so the
  loop reads the backend only under a name that can be a Service
  name, every real Service name passing that check, and decide
  refuses everything else before any request is built), an explicit
  zero `spec.to.weight` (the API's "send no traffic to this backend"
  — the weight decodes as a pointer so omitted, the CRD's stored
  default of 100, and explicit zero stay distinct; a disabled
  backend is refused, never exposed), a Route name too
  long for the derived Service name, a hostless Route with no domain
  source (Admitted=False, reason `NoDomainSource`, message naming the
  IngressController default in openshift-ingress-operator — the shim
  never invents a domain), a foreign Service under the derived name
  (never modified, reason `ServiceNameCollision`), and a Service
  still owned by a previous Route instance of the same name (the
  garbage collector's to remove, reason `StaleOwnedService`). A
  refusal removes the owned NodePort first — never admitted with an
  exposure standing. The Route-only refusals (`routeOnlyRefusal`,
  `decide`'s head — the name, kind, weight, termination, and
  derived-name checks) are resolved by the loop before any cluster
  input is read, so a read that fails for its own reasons cannot
  leave standing an exposure the Route itself already refuses. The
  no-domain refusal leaving no owned NodePort
  is unit-tested at both levels (the verdict and the loop against
  the fake apiserver).
- Admitted Routes get the owned Service `<route-name>-route-shim`
  (type NodePort, the target Service's selector copied, the
  spec.port.targetPort resolved against that Service's ports — a
  name matches a Service port name and carries its pod targetPort
  through, a number matches a pod port, an unset spec.port takes a
  single-port Service's one port), owned through an ownerReference
  naming the Route's UID with `controller: true`, so the apiserver's
  GC removes it with the Route and a recreated Route can never
  inherit the predecessor's Service. Updates carry the stored
  clusterIP and the allocated nodePort (an update that dropped them
  would churn the exposure or be rejected); deletes are
  UID-preconditioned. `status.ingress` is written through the status
  subresource — host (spec.host, else `<name>-<namespace>.<domain>`
  read live from the IngressController default), routerName
  "default", wildcardPolicy, the Admitted condition — and the write
  is skipped when the stored status already says it, so a settled
  cluster costs the poll nothing but reads.
- The controller never decodes Route TLS key material: its route
  type carries `spec.tls.termination` and nothing else under
  spec.tls (a render_test pins this against the embedded source), so
  certificate and key fields can never be logged. Route read access
  still includes those fields — CI credentials should be disposable,
  the same caution the CRD's schema implies.
- The self-test probe (Apply and Verify, per watched namespace) is
  the exposure path itself: a serving pod and Service, a throwaway
  Route with an explicit host (so the probe passes in any profile,
  including one without platform-objects — the hostless domain path
  is the integration suite's proof), a bounded wait for admission
  and the owned NodePort, a client pod fetching the response through
  nodeIP:nodePort, and a cleanup that deletes every probe object
  under a UID precondition and then waits for the GC to remove the
  owned Service with the deleted Route — the ownership design's
  live proof. Probe objects carry a `route-shim.kind-ocp.io/
  self-test` label whose value is the run's token; an interrupted
  run's leftovers are removed by the next run before anything is
  created — but only once no live run can still own them (an age
  gate: one run's objects live at most its budget plus the GC wait,
  so only older labeled objects are swept, and a concurrent run's
  fresh objects are never touched; a missing creation timestamp is
  never stale), and a cleanup deletes an object only under the UID
  its create returned, as the delete's precondition — a create
  that failed (an AlreadyExists names a name collision) or was
  never attempted leaves the name entirely alone, deletion and
  wait both, however it is labeled: the token derives the object
  names as well as the labels, so a read of the label cannot tell
  another run under the same token from this one. A crashed probe
  can therefore neither wedge the next one nor leak an exposure,
  and two overlapping probes (Verify against a running Apply,
  say) cannot delete each other's objects even on a token
  collision. Verify also reads
  the stored RBAC back and fails on drift from the rendered shape
  (the scc-admission registration precedent: server-side apply
  preserves a foreign manager's fields, and a broadened Role is a
  security-relevant drift a passing probe says nothing about), and
  binds its probe to the cluster instance exactly as scc-admission
  does.
- Scope: `watchedNamespaces` (default `[default]` — the consumer-
  neutral Kubernetes namespace, created if absent; a consumer
  releasing its Routes elsewhere overrides it, and the StackRox
  example sets `stackrox`, where its charts release). The RBAC, the
  poll, and the probe are all scoped to that list. A namespace that
  leaves the list keeps its Role and objects, merely unwatched —
  the layer never deletes a namespace (the scc-admission
  precedent).
- The strimzi example's workload wording carry-over from
  increment 2's review was left for increment 5's README/docs pass;
  the smoke-Route assertions carry-over (backend name, passthrough
  termination, NestedSlice type errors) is folded into
  `TestCreateWithOpenshiftAPICRDsLayer`.
- Verified live (2026-12-01, Docker Desktop 28.1.1): the hermetic
  suite passes (`go test ./...`, golangci-lint 0 issues), including
  the controller's decision table (every refusal), the loop against
  a fake apiserver (create, converge, idempotence, refusal-removes,
  collision, stale-owner, backend update, preconditioned delete),
  and the layer's converge/verify against a fake that simulates
  kubelet, controller, and GC. The Docker-gated integration test
  `TestCreateWithRouteShimLayer` passed (71.9 s) on the
  three-layer profile [openshift-api-crds, platform-objects,
  route-shim]: the controller image built at create (3.9 s) and
  loaded, verify passes, and independently of the layer's own probe
  the test proved the controller Deployment Available with the
  content-hashed image, the hostless Route admitted with the
  domain-derived host (`it-route-shim-stackrox.apps.
  kind-platform.example.com`), the owned Service's shape (NodePort,
  copied selector, resolved port 80→8080, the Route's
  ownerReference), the response `route-shim self-test ok` fetched
  through nodeIP:nodePort by a client pod, both live refusals (edge
  → `UnsupportedTermination`, selectorless backend →
  `UnsupportedBackend`) leaving no owned Service, and the GC
  removing the owned Service with the deleted Route.
- Acceptance round 2026-12-01 (the probe-reliability fix): the
  round's only blocking finding was the probe's own client. The
  fetch was one non-retried GET in a Never-restart pod through a
  freshly programmed NodePort, and a fresh NodePort can refuse the
  first connections for seconds — the kube-proxy/endpoints
  programming window. Observed live: the instrumented first fetch
  through a freshly admitted Route's NodePort was refused in 2 of 2
  runs (`connect: connection refused`), and the layer's Verify
  probe failed on 2 of 3 runs in the no-domain profile, each failure
  landing right after Apply's probe had released its nodePort (port
  reuse the likely window) — create and verify intermittently
  failing healthy clusters. `waitForPodSucceeded` compounded it:
  it kept polling a permanently Failed pod until the whole budget
  burned, so each flake also cost the full two minutes. The fix, at
  the controller side so the layer's probe and the integration
  suite's fetches are covered together: the fetch mode retries a
  connection that was never established (a dial-phase failure — a
  retry cannot repeat a delivered request) within a bounded 30 s
  window, 250 ms apart, while an HTTP answer is a verdict and is
  never retried; the content-hashed tag rolled the image
  automatically. `waitForPodSucceeded` now stops on the terminal
  Failed phase and names the fetch's exit in seconds. Hermetic
  regressions, each proven to bite by mutation: the refused-then-
  serving fetch (with the retry compiled out it fails exactly as
  observed), the non-retried HTTP answer (exactly one request), the
  bounded give-up, and the fast-failing probe against the fake
  apiserver (with the stop-on-Failed reverted, the failure burns the
  whole budget). The round's throwaway no-domain repro was promoted
  into the suite as `TestRouteShimWithoutPlatformObjects`: the
  custom profile [openshift-api-crds, route-shim] creates and
  verifies (Verify's probe running at the flake's own timing, right
  after Apply's probe released its nodePort), the hostless Route is
  refused live with the reason and the message naming the
  IngressController default and no owned Service left, the
  explicit-host Route is admitted and its response fetched through
  the fresh NodePort at the probe's own timing, and the GC collects
  the owned Service with the deleted Route. One reading note for
  anyone asserting on the refusal status: unstructured's
  NestedString cannot index a slice with string keys in this
  apimachinery — read the conditions through the marshaled status
  JSON, or the message reports missing what is present. Re-verified
  live (Docker Desktop 28.1.1): the hermetic suite and lint clean,
  `TestCreateWithRouteShimLayer` PASS (68.1 s, the rebuilt image),
  `TestRouteShimWithoutPlatformObjects` PASS twice (60.1 s, 60.2 s —
  the flake's timing passing repeatedly), and
  `TestCreateDefaultCountFullProfileAndVerify` PASS (148.3 s) with
  all seven layers on both clusters.
- Review round 2026-12-01 (three P1 findings and one simplicity
  finding, all fixed):

  1. *Probe overlap.* The leftover sweep deleted every
     probe-labeled object regardless of age or owning run, so two
     overlapping probes deleted each other's objects (the reviewer's
     live repro: Verify B started once Verify A's serving pod
     appeared; B passed, A timed out on a Route that no longer
     existed). Separately, the cleanup deleted by name whenever a
     create returned no UID — including on an AlreadyExists — so a
     foreign object under one of the probe's names could be deleted
     by a failed run. Fixes: the sweep is age-gated (one run's
     objects live at most its budget plus the GC wait, so only
     labeled objects older than that bound are swept — a concurrent
     run's fresh objects are never touched, and a missing creation
     timestamp is never stale, because the sweep deletes only what
     it can prove no run owns), and a cleanup without a
     create-returned UID deletes only after a read proves the object
     carries this run's token (the label's value), preconditioned on
     the UID that read observed; anything else under the probe's
     names is foreign and is left entirely alone, deletion and wait
     both, and the owned-Service wait runs only when this run owned
     and deleted its Route. Regressions, each proven to bite by
     mutation: the concurrent run's fresh objects survive (with the
     age gate removed they are swept — the reviewer's exact
     observation), the crashed run's stale leftovers are still swept
     (with the sweep disabled they survive), foreign objects under
     every probe name survive a cleanup that cannot prove ownership
     while token-carrying ones are removed (with the proof reverted
     to delete-by-name, all four foreign objects are deleted), and
     the failed-create path end to end (a foreign pod holds the
     probe's serving-pod name; the probe fails naming the
     conflicting create and the foreign pod survives). The fake
     apiserver now stamps creationTimestamp on create — the apiserver
     behavior the age gate reads — and reads a bare label-selector
     key as existence, the way the real apiserver does.
  2. *A non-TCP backend was admitted as TCP.* The decision read the
     selected Service port's protocol and discarded it; live, a
     UDP-only Service on 53→5353 got Admitted=True and a TCP NodePort
     to 5353. Fixes: the selected non-TCP port is refused (reason
     `UnsupportedProtocol`, message naming the transport, the port,
     and `spec.port.targetPort` as the way out; an unset protocol is
     the API's TCP default and is admitted), the refusal removes any
     previously owned NodePort through the existing refusal path, and
     `serviceMatches` includes the transport so protocol drift under
     an owned Service is rewritten instead of kept admitted with the
     wrong transport. Regressions at both levels, mutation-checked:
     the decide table (UDP, SCTP, the mixed-protocol Service with
     its TCP port selected and its UDP port selected, the
     unset-protocol default), the loop against the fake apiserver
     (the refusal removes the exposure, the backend returning to TCP
     converges, a corrupted stored protocol is repaired), and the
     integration suite's live refusal table grows the UDP case.
  3. *A valid setting collided the RBAC.* `watchedNamespaces:
     [openshift-ingress-operator]` rendered the domain Role and the
     Route Role with the same namespace and name; the stored object
     carries one rule set, so the drift check failed both readings
     and Apply could never succeed. Fix: the domain Role and its
     binding carry their own name,
     `route-shim-controller-domain`; the drift check reads both
     names, and a watched namespace that is the domain-read one
     simply holds both. Regressions, mutation-checked (reverting the
     name fails them): the render-level distinctness and
     no-duplicate-object tests, and converge end to end with the
     domain namespace watched.
  4. *Simplicity gate.* The `builderImage` setting is gone — a
     caller-supplied builder added a Dockerfile input, a reference
     parser, tests, and docs that no requirement needed. The pin
     stays the layer's own constant (`DefaultBuilderImage`,
     bumpable alone; the image tag still derives from the rendered
     build context, so a bump rolls the image), and the unknown key
     is rejected like any other. Status comparison and serialization
     now share one typed desired ingress (`desiredIngress`):
     transition times, idempotence, and the wire shape preserved
     without the marshal-then-unmarshal on every settled Route poll.
     scc-admission's `builderImage` setting — from its own gated
     increment — is untouched; the same argument would apply there,
     but that layer's configuration is not this increment's to
     change.
  5. *P2, the exact fetch budget.* The retry window now bounds the
     whole fetch mode: every attempt carries the remaining window as
     its request deadline, so a final attempt started just before
     the deadline — a port that starts accepting but never answers —
     is cut at the deadline instead of spending a whole request
     timeout beyond it. Regression: with the old loop the new test
     fails at 30.25 s; with the fix it finishes inside its 300 ms
     window. The dial-only retry and the terminal-Failed behavior
     are unchanged.

  Verified live (2026-12-01, Docker Desktop 28.1.1): the hermetic
  suite fresh (`-count=1`) passes, golangci-lint reports 0 issues,
  `go vet` is clean including the integration tag, and check-pins
  exits 0. `TestCreateWithRouteShimLayer` PASS (66.6 s, the rebuilt
  content-hashed image `sha256-7b5094361ab8214c`, the live UDP
  refusal in the table), `TestRouteShimWithoutPlatformObjects` PASS
  (61.4 s), and `TestCreateDefaultCountFullProfileAndVerify` PASS
  (151.9 s) with all seven layers on both clusters.
- Re-review round 2026-12-01 (one P1, one simplicity finding, one
  P2, all fixed):

  1. *The token proved the wrong thing.* The same 32-bit token
     supplied the probe's object names and its ownership proof, so
     two runs that minted the same token were indistinguishable to
     the cleanup: the second run's serving-pod create failed with
     AlreadyExists, and its cleanup then read the first run's
     label, matched its own token, and deleted the first run's
     objects — including names the second run had never attempted
     to create. The UID precondition protected against replacement,
     not mistaken ownership. Fix: the create-returned UID is the
     cleanup's whole authority. An object is deleted only under
     the UID its own create returned (the delete preconditioned on
     it, the removal confirmed by read); a create that failed or
     was never attempted leaves the name entirely alone, however
     it is labeled — the crashed-run leftovers those names may
     hold are the next run's age-gated sweep's business,
     unchanged. The token now only names and labels. The fake
     apiserver honors the apiserver's UID precondition on deletes,
     so the preserved mechanism is pinned at the fake level too.
     Regressions, each proven to bite by mutation (the pre-fix
     token proof restored in a scratch copy): the same-token
     collision end to end — a planted concurrent run under the
     probe's pinned token survives the failed probe, no delete
     issued — and the cleanup's three cases: no create-returned UID
     deletes nothing and attempts nothing, create-returned UIDs
     delete, and a create-returned UID the stored object no longer
     carries is rejected by the precondition (with the
     precondition removed from deletePod, the replaced object is
     silently deleted and the cleanup reports success — the exact
     hole the mechanism closes).
  2. *Simplicity gate: one delete path, one cancellation detach.*
     `resolveUID`/`deleteIfOurs` needed their own set of
     resource-specific GET closures although the delete helpers
     already carried the same GETs; the create-returned-UID rule
     removes the read-based ownership proof entirely, and with it
     both layers — the cleanup is now four guarded,
     UID-preconditioned deletes plus the owned-Service wait.
     `deleteNamed` no longer detaches from its parent's
     cancellation: the sweep's deletes run under the probe's own
     deadline and stop with its cancellation (previously a sweep
     delete outlived both the probe's deadline and the cleanup's
     enclosing one, contradicting the age gate's lifetime bound),
     while the cleanup path still detaches — once, at its entry.
     Regression, proven to bite by mutation (`WithoutCancel`
     restored in `deleteNamed`): a sweep cancelled mid-delete
     aborts the in-flight delete and names it — the mutated sweep
     finishes the delete and dies on the next list instead, which
     the test distinguishes by requiring the failure to be the
     delete's, not the list's.
  3. *P2: the drift recovery named the wrong object.* The message
     named both RBAC pairs but the sample delete command always
     selected the watched pair's name — for drift on the domain
     pair it was a command for the wrong object. The command now
     carries a placeholder for the drifted object's name, as the
     failing lines name it. Regression: the drift test asserts the
     message never embeds one pair's name in the command (it fails
     against the old text).

  Verified live (2026-12-01, Docker Desktop 28.1.1, the daemon
  idle — the prior verify round's note about concurrent sessions
  checked first): the hermetic suite fresh (`-count=1`) passes,
  golangci-lint reports 0 issues, `go vet` is clean including the
  integration tag, and check-pins exits 0.
  `TestCreateWithRouteShimLayer` PASS (68.2 s),
  `TestRouteShimWithoutPlatformObjects` PASS (60.8 s), and
  `TestCreateDefaultCountFullProfileAndVerify` PASS (141.3 s) with
  all seven layers on both clusters. The controller image's
  content hash is unchanged (`sha256-7b5094361ab8214c`): the round
  touches the host-side probe and an error message, not the
  controller source.
- Second re-review round 2026-12-01 (one P1, one P2, both fixed):

  1. *The sweep treated label presence as ownership.* The leftover
     sweep listed everything carrying the probe label and deleted
     what was old; for an unrelated workload object carrying the
     label the sweep read and used that very object's UID, so the
     precondition succeeded — it prevented deleting a replacement,
     not deleting the wrong object. Fix: the sweep takes an object
     only at the reserved, kind-specific probe names its own label
     token derives — `probeName(token)` for the Service, the Route,
     and the serving pod; `probeClientName(token)` for the fetch
     client pod, a pod's name alone, which no Service or Route ever
     takes — and only under a well-formed token: eight lowercase hex
     characters, the only shapes `probeToken` mints. The age gate and
     the UID preconditions are unchanged, and the reserved names are
     documented as the probe's reservation: a workload that takes one
     and labels itself with the matching token is impersonating the
     probe, and no check can tell it from a leftover. The planted
     runs in the sweep tests now mint valid tokens, so those tests
     pin the age gate for correctly named objects, not the token
     gate. Regression (`TestTheSweepSparesLabeledNonProbeObjects`),
     with every gate proven to bite by mutation in a scratch copy:
     aged labeled non-probe objects — an arbitrary name under a valid
     token, a probe-shaped name under a value no run can mint, a
     probe-shaped name under another run's token, the client pod's
     reserved name on a Service, arbitrary Service and Route names —
     all survive alongside the genuine leftovers removed, with the
     sweep issuing exactly the genuine run's four deletes (with both
     checks removed — label presence alone restored — all six
     impostors are swept, ten deletes; with token validity alone
     removed, the non-token impostor is swept; with the name check
     alone removed, the arbitrary-name and cross-kind impostors are
     swept).
  2. *P2: the cancellation regression depended on HTTP response
     scheduling.* The test released the fake apiserver's parked
     DELETE immediately after cancelling, so the sweep's return could
     ride on the released response rather than the client's
     cancellation — a sweep that completed its delete server-side
     and failed on the next read would pass the same assertion. Fix:
     the parked response is held until the sweep returns or the test
     times out, then released unconditionally (the parked handler
     completes its delete then, and the test's server cleanup does
     not wait on it): the only way the sweep can return is the client
     aborting the request on the probe's cancellation, which is the
     asserted behavior, without implying that an already-submitted
     Kubernetes delete is rolled back. Regression, proven to bite by
     mutation (`WithoutCancel` restored in `deleteNamed`): the
     detached sweep never returns while the response is held — the
     test fails at its timeout instead of passing through the
     released response. Two hundred race iterations pass.

  Verified live (2026-12-01, Docker Desktop 28.1.1, the daemon
  idle — 0 containers — checked before the runs): the hermetic suite
  fresh (`-count=1`) passes, golangci-lint reports 0 issues, `go
  vet` is clean including the integration tag, and check-pins exits
  0. `TestCreateWithRouteShimLayer` PASS (73.1 s),
  `TestRouteShimWithoutPlatformObjects` PASS (61.2 s), and
  `TestCreateDefaultCountFullProfileAndVerify` PASS (138.6 s) with
  all seven layers on both clusters. The controller image's content
  hash is unchanged (`sha256-7b5094361ab8214c`): the round touches
  the host-side sweep and its tests only — `assets/route-shim` is
  untouched in the diff.
- Security round 2026-12-02 (three P2 findings, all fixed, plus the
  round's non-blocking test hygiene folded in):

  1. *The backend name reached the request path unvalidated.* The
     pinned Route CRD requires only that `spec.to.name` be nonempty
     — no pattern — and the reconcile interpolated that value
     straight into the authenticated Service GET. RBAC bounds what
     the account may read, but nothing enforced the
     same-namespace, single-Service lookup contract: a
     traversal-shaped name escapes the services collection, and
     under mutation (the guard removed) the GET was observed landing
     on `/api/v1/namespaces/secrets/kube-system`. Fix: the loop
     reads the backend only under a name that can be a Service name
     (`validDNS1123Label`, the existing helper — every real Service
     name passes it, the apiserver requires a stricter DNS label,
     and everything it rejects could never name the one Service the
     lookup means), and decide refuses everything else (reason
     `UnsupportedBackend`, message naming `spec.to.name` and the
     rule it broke), so the normal refusal path also removes a
     previously owned NodePort. Regressions at both levels,
     mutation-checked: the decide table (path separators, a dotted
     name, an over-long name), the message test, and a loop test
     asserting no recorded request carries the malformed name (with
     the loop guard removed it fails on the traversal GET; with the
     decide check removed it fails on the refusal reason).
  2. *A disabled backend was still exposed.* The route type dropped
     `spec.to.weight`, and the CRD defines an explicit zero as "no
     traffic to this backend" (default 100 when unset) — so a Route
     that had turned its backend off kept a live NodePort to it. Fix:
     the weight decodes as a pointer, so omitted (the CRD's default,
     stored as 100 by the apiserver) and explicit zero stay distinct;
     explicit zero is refused (`UnsupportedBackend`, message naming
     `spec.to.weight` and the no-traffic contract), and the refusal
     path removes a previously published NodePort. Regressions,
     mutation-checked (the check removed: a zero-weight Route owns a
     NodePort, and the enabled-to-disabled transition leaves it
     standing): the decide table (zero refused; a stored default 100
     and the smallest enabled weight 1 admitted), the message test,
     and two loop tests — the initial refusal (no create of any kind
     reaches the wire) and the enabled-to-disabled transition
     (exposure removed, condition False naming the weight).
  3. *Verify could launch a drifted image.* Verify accepted any
     first-container image carrying the local prefix and passed that
     Deployment field to the probe, which launches pods with pull
     policy Never: PullNever prevents a pull, not the execution of
     another image already on the node. Fix: the Deployment's image
     must equal `imageRef()` exactly — the reference this binary's
     embedded controller source and builder pin derive, the same
     drift-as-failure reading the stored-RBAC check takes — and the
     probe is handed `imageRef()` itself, never the Deployment's
     field, so a future loosening of the gate cannot turn the probe
     into a launcher for whatever a drifted Deployment names.
     Regression, mutation-checked (the prefix check restored: verify
     passes on the drifted image): a converged cluster whose
     Deployment is rewritten to a prefix-matching substitute fails
     verify naming both references, and the verify path issues no
     create at all.
  4. *Non-blocking hygiene from the round.* The fake apiserver's
     parked-DELETE channel is closed by a defer registered at its
     allocation (an early first-wait failure could previously leave
     a late handler parked past the test server's cleanup); the
     stale-leftover convergence fixture mints its token from
     `probeToken` itself instead of a hand-picked shape, so a
     generator change fails that test rather than silently sparing
     real leftovers; and that same coupling — `validProbeToken`'s
     shape rule accepting what the generator mints — is now
     test-pinned (a thousand minted tokens, all accepted) instead of
     comment-held. Its failure mode is under-reach (a surviving
     leftover), never a wrong deletion.

  Verified live (2026-12-02, Docker Desktop 28.1.1, the daemon idle
  — 0 containers — checked before the runs): the hermetic suite
  fresh (`-count=1`) passes, golangci-lint reports 0 issues, `go
  vet` is clean including the integration tag, and check-pins exits
  0; both changed packages pass under `-race`.
  `TestCreateWithRouteShimLayer` PASS (76.0 s),
  `TestRouteShimWithoutPlatformObjects` PASS (61.7 s), and
  `TestCreateDefaultCountFullProfileAndVerify` PASS (151.0 s) with
  all seven layers on both clusters, no leftover clusters after.
  The controller image's content hash rolled with the controller
  source, as the content-hashed tag is designed to make it:
  `sha256-7a0c44d3be8f45cc` (was `sha256-7b5094361ab8214c`).
- Review round 3 2026-12-02 (two P1 findings, both fixed, plus the
  carry-over live-refusal gap closed):

   1. *An unrelated lookup error could leave a disabled Route
      exposed.* The reconcile read its cluster inputs — the backend
      Service, and for a hostless Route the IngressController domain
      source — before deciding, so a Route whose own fields already
      refused it (an explicit zero weight, a malformed backend name)
      had its revocation held hostage by reads that cannot change the
      verdict: with the domain-read Role deleted (a 403, the Service
      and Route permissions still working), the pass errored out and a
      previously admitted NodePort stood. Fix: the Route-only checks
      moved into `routeOnlyRefusal` — `decide`'s head, the same checks
      and messages, one source of truth — and the loop resolves that
      refusal before either lookup, through the same removal and
      status path every refusal takes. The lookup guard at the backend
      read stays: the decision layer and the request path each carry
      their own name check, so weakening either cannot open the
      lookup. Regressions, mutation-checked (the early resolution
      removed: both tests fail on the 403 domain read exactly as the
      finding describes; `decide`'s head removed: every face-refusal
      decide-table entry and both message tests fail; the domain check
      swapped ahead of the head: the ordering entry fails alone): two
      loop tests — a disabled hostless Route and a name-corrupted
      hostless Route, each revoked and marked Admitted=False while the
      domain read fails, with no request consulting the source the
      verdict no longer needs — the face/input boundary itself pinned
      by `TestRouteOnlyRefusal` (an input-dependent refusal must not
      become a face refusal, or the loop would refuse without reading
      inputs that could yet heal), and a decide-table entry pinning
      that a face refusal outranks the missing-domain refusal.
   2. *Verify checked the first container, not the controller.* The
      image and pull-policy checks read `containers[0]`, so a sidecar
      carrying the expected image and policy in front of a drifted
      controller satisfied them — Verify could report it had checked
      the controller when it had checked another container, and probe
      beside it. Fix: the checks read the container named
      `controller` (`controllerContainerName`, the constant the
      Deployment render itself uses, so the two cannot drift apart),
      a Deployment carrying none is a failure naming it, and one local
      `want := imageRef()` serves both the comparison and the probe.
      Regressions, mutation-checked (position-based selection
      restored: both fail): a drifted controller behind a matching
      sidecar fails verify naming both references with no probe
      creates, and a renamed container fails verify naming the missing
      container, again with no probe creates.
   3. *The live refusal table gap, closed.* Both prior reviews
      observed that the explicit-zero and malformed-name refusals
      were proven hermetically and against the pinned CRD manifest
      but not against a served apiserver. Two table entries close it:
      the zeroweight entry proves the served CRD stores an explicit
      weight 0 verbatim (its default 100 applies only when the field
      is absent) rather than normalizing the disabled backend back
      on, and the badname entry proves the served CRD accepts a
      traversal-shaped `spec.to.name` (the pinned schema requires
      only nonempty) which the shim then refuses — no request ever
      carrying the name.

   Verified live (2026-12-02, Docker Desktop 28.1.1, the daemon idle
   — 0 containers — checked before the runs): the hermetic suite
   fresh (`-count=1`) passes, golangci-lint reports 0 issues, `go
   vet` is clean including the integration tag, check-pins exits 0
   (the four advisory drifts are the pre-existing ones — the
   openshift/api stable payload, the two crane versions, the CO
   content tag — untouched by this round), and both changed packages
   pass under `-race`. `TestCreateWithRouteShimLayer` PASS (68.8 s —
   the two new live refusal entries are inline in it, each required
   to be observed Admitted=False with reason UnsupportedBackend
   within its two-minute wait), `TestRouteShimWithoutPlatformObjects`
   PASS (59.7 s), and `TestCreateDefaultCountFullProfileAndVerify`
   PASS (149.2 s) with all seven layers on both clusters, no leftover
   clusters after. The controller image's content hash rolled with
   the controller source, as the content-hashed tag is designed to
   make it: `sha256-3aee2c55df33745a` (was
   `sha256-7a0c44d3be8f45cc`) — present in the live runs' build and
   load logs, with scc-admission's `sha256-d9685d286ef035bb`
   unchanged.
- Security round 2026-12-02, second (the revocation-ordering round:
  one P1, plus the P2 both gates named folded in):

   1. *A conclusively refused backend's revocation was held hostage by
      the domain read.* The loop read the backend Service and then,
      for a hostless Route, the IngressController domain — and a
      domain read that failed for its own reasons (the domain-read
      RoleBinding deleted, a 403, with the Route and Service
      permissions still working) exited the reconcile before decide
      could refuse. The owned NodePort carries a *copy* of the
      backend's old selector and is owned by the Route, not the
      backend, so deleting the backend Service left its pods exposed
      and the Route marked Admitted until the read recovered; a
      selectorless backend or an unresolved port had the same ordering
      problem. Fix: the backend checks moved into `backendRefusal` —
      decide's middle, the same checks and messages as before, one
      source of truth — and the loop resolves that refusal right after
      the backend read and before the domain read, through the same
      ownership-checked removal and status path every refusal takes.
      No domain value can change a verdict the backend's own state
      settles (every refusal's status carries no host), so the
      revocation no longer depends on an unrelated read's health at
      all. decide's refusal order became the loop's resolution order —
      the Route's face, then the backend, then the domain source — so
      each refusal is settled by inputs the ones before it already
      read; the one visible consequence is that a doubly-broken
      hostless Route (backend gone AND domain source missing) now
      reports the backend's reason, the author-actionable one, where
      it reported NoDomainSource before. Read errors stay distinct
      from absence on both reads: a backend GET that fails leaves the
      verdict unknown (the exposure may still be legitimate — the
      error propagates), and a domain GET that fails is an error,
      never a missing source. Regressions, each proven to bite by
      mutation via go test -overlay (the working tree untouched): with
      the early resolution removed, both new loop tests fail exactly
      as the finding describes — the reconcile fails on the 403 domain
      read and the previously admitted NodePort stands; with decide's
      order reverted (the no-domain check ahead of the backend
      checks), the new decide entry "a missing backend outranks a
      missing domain source" fails alone, returning NoDomainSource —
      the ordering contract pinned; with the no-domain check leaked
      into backendRefusal, the boundary test's healthy-backend entry
      fails ("refused by the backend ... want no backend refusal: the
      verdict needs the domain read") beside TestLoopCreatesAndConverges
      and every hostless loop test — the hole the boundary exists to
      prevent. The new tests: TestBackendRefusal (the face/input
      boundary pinned at the new level), and two loop regressions —
      TestLoopBackendLossIsRevokedWhenTheDomainReadFails (an admitted
      hostless Route, its backend Service deleted while domain reads
      403: revoked, Admitted=False/BackendNotFound, no domain GET
      issued, and both failures healing converges the Route back to
      Admitted=True, proving the early resolution leaves no wedge) and
      TestLoopSelectorlessBackendIsRevokedWhenTheDomainReadFails (the
      invalidation variant: a backend rewritten selectorless under a
      failing domain read, refused UnsupportedBackend with the owned
      NodePort gone).
   2. *P2, from both gates: any Service GET error proved absence in
      the integration suite.* The refusal table's owned-Service
      assertion, both garbage-collection waits, and the no-domain
      test's owned-Service assertion accepted any read error as proof
      the Service was gone, so a transient API failure could satisfy
      them. Every Service-absence assertion now requires
      apierrors.IsNotFound and reports any other failure (the sibling
      sites with the same shape were fixed with the two named ones:
      four sites in route_shim_test.go).
   3. *The live revocation-ordering proof.* TestCreateWithRouteShimLayer
      grows the security round's own shape, sequenced so it tests the
      ordering rather than the outcome: a fresh hostless Route over
      the existing backend is admitted first (the premise); the
      domain-read RoleBinding (`route-shim-controller-domain` in
      openshift-ingress-operator) is deleted and the controller's own
      log line ("reading the domain source") is waited for, proving
      the 403 is live before anything else changes; only then is the
      backend Service deleted — and the Route must be observed
      Admitted=False/BackendNotFound with its owned Service NotFound,
      while the domain read answers 403 throughout. Under the
      pre-remedy code the refusal wait times out (the finding's exact
      shape), which is what makes the PASS the proof.

   Verified live (2026-12-02, Docker Desktop 28.1.1, the daemon idle —
   0 containers — checked before the runs): the hermetic suite fresh
   (`-count=1`) passes, golangci-lint reports 0 issues, `go vet` is
   clean including the integration tag, check-pins exits 0 (the four
   advisory drifts are the pre-existing ones — the openshift/api
   stable payload, the two crane versions, the CO content tag —
   untouched by this round), and the changed package passes under
   `-race` (five repeated runs of the loop, decide, and boundary
   tests). `TestCreateWithRouteShimLayer` PASS (87.4 s — the live
   revocation-ordering section inline, each of its waits fatal within
   two minutes), `TestRouteShimWithoutPlatformObjects` PASS (61.5 s),
   and `TestCreateDefaultCountFullProfileAndVerify` PASS (141.3 s)
   with all seven layers on both clusters, no leftover clusters or
   containers after. The controller image's content hash rolled with
   the controller source, as the content-hashed tag is designed to
   make it: `sha256-9ef34cca889309f0` (was
   `sha256-3aee2c55df33745a`) — present in the live run's build and
   load logs, with scc-admission's hash unchanged. Scope held: the
   round touches exactly the controller's decision core and loop, its
   two test files, and the integration suite — no README, no pins, no
   examples, no `.github/`.
- Security round 2026-12-02 (the gate's P1, one residual gap in the
  round above, plus the P2s, all fixed):

   1. *A failed domain read still left a NodePort serving a backend
      the Route no longer selects.* The round above moved every
      conclusive refusal ahead of the domain read, but the
      changed-backend case is not a refusal: a Route retargeted from
      one valid Service to another passes `backendRefusal`, and the
      read error then exited `reconcileRoute` before the owned
      NodePort was ever inspected — the mismatch was already decidable
      (the resolved backend was in hand), yet the old exposure stood
      with its copied selector and the Route stayed Admitted=True
      until the read recovered. The verify gate's repro (committed
      folded into the house tests, below) demonstrated all three
      symptoms on the fake-apiserver harness. Fix: the resolved
      backend `backendRefusal` returns now feeds
      `resolveFailedDomainRead` — under a failed read, the Service
      this Route's UID owns is compared against it
      (`ownedExposureDrifts`, the same `serviceMatches` the admit path
      converges through, ownership-gated so a foreign or stale object
      under the derived name is decide's to refuse, never drift this
      path may revoke). A mismatched exposure is revoked through the
      same ownership-checked, UID-preconditioned removal every refusal
      takes, and the status records the failed read as its own
      refusal, `DomainSourceReadFailed` — distinct from
      `NoDomainSource`, which names a source that was read and found
      empty. Nothing is admitted in its place: the replacement's host
      is the value the failed read owed. A matching exposure is
      legitimate and left standing — the failed read blocks the
      replacement's admission, it does not revoke what still serves
      the backend the Route selects; the read's own error propagates
      for the next pass to retry, exactly as before. Regressions, each
      proven to bite by mutation via `go test -overlay` (the working
      tree untouched): `TestLoopChangedBackendIsRevokedWhenTheDomainReadFails`
      — the gate's repro folded into the house style, asserting the
      revocation while the read fails (Admitted=False/
      DomainSourceReadFailed, owned Service gone) and the heal onto
      the NEW backend's selector and port with the domain-derived host
      once the read recovers; with the drift resolution removed (the
      pre-fix plain error return) it fails alone, reproducing the
      finding's exact symptom — the reconcile dies on the 403 read
      while the old NodePort stands. `TestLoopUnchangedBackendKeepsItsNodePortWhenTheDomainReadFails`
      pins the gate's other edge — an unchanged backend keeps its
      exposure, its standing admission, and costs only reads while the
      read fails and after it recovers; with the drift gate removed
      (revoke on every failed read) it fails alone at the first
      assertion, proving the revocation is drift-gated, not
      read-failure-gated.
   2. *P2, both gates: the live revocation regression's premise and
      reads.* The premise wait now proves the specific Route owns an
      allocated NodePort (a NodePort-typed Service with one allocated
      port) before the RoleBinding and backend deletions run — the
      later NotFound assertion can no longer pass vacuously. The
      domain-read log wait matches the lost-backend Route's name,
      "reading the domain source", and the 403 on one log line, so a
      domain-read error from any other Route can no longer stand in
      for the proof. Every status-reading wait in the suite (and the
      served-Route host read after it) now goes through one shared
      checked read, `routeStatusIngress` — a malformed
      status.ingress or conditions shape fails with a diagnostic
      instead of panicking on the unchecked `[]any` casts.

   Verified live (2026-12-02, Docker Desktop 28.1.1, the daemon idle —
   0 containers — checked before the runs): the hermetic suite fresh
   (`-count=1`) passes, 38 packages, golangci-lint reports 0 issues,
   `go vet` is clean plain and with the integration tag, the changed
   package passes under `-race`, and check-pins exits 0 with the same
   four pre-existing advisory drifts. `TestCreateWithRouteShimLayer`
   PASS (81.6 s — the hardened revocation-ordering proof inline: the
   premise wait held the allocated NodePort, the same-line 403 log
   match held, the refusal and NotFound assertions held),
   `TestRouteShimWithoutPlatformObjects` PASS (60.0 s), and
   `TestCreateDefaultCountFullProfileAndVerify` PASS (275.5 s) with
   all eight layers on both clusters, no leftover clusters or
   containers after. The controller image's content hash rolled with
   the controller source: `sha256-fddfbd6c9932a267` (was
   `sha256-9ef34cca889309f0`), built and loaded in the live runs.
   Scope held: the controller's loop and its two test files, the
   integration suite, and this record — no README, no pins, no
   examples, no `.github/`.
- Review round 2026-12-02 (the gate's P1 on the security round above,
   plus the P2, all fixed):

   1. *A single conflict on the refusal's status write left the stale
      admission standing for the rest of the domain outage.* The
      revocation pass removes the drifted NodePort and PUTs
      `Admitted=False/DomainSourceReadFailed`; a 409 there (a Route
      edited under the controller's read) is swallowed and deferred to
      the next pass — but the next pass finds no owned Service, and
      the pre-fix `resolveFailedDomainRead` propagated the read error
      without re-deriving anything, so the stored `Admitted=True`
      outlived the exposure it claimed: the reviewer reproduced it on
      a fake apiserver — deletion succeeded, the 409 was consumed, and
      three more reconciles left the stale admission unchanged. Fix:
      the refusal is now reconciled from current state, with no new
      state
      and no retry loop — once no owned exposure stands (this pass
      revoked it, or none existed), a stored `Admitted=True`
      (`statusReportsAdmission`) is a claim this shim no longer backs,
      and every later pass re-derives the same refusal and re-PUTs it
      with the fresh resourceVersion until the write lands; a matching
      owned NodePort and its standing admission are kept exactly as
      before, and a settled refusal costs only reads plus the read's
      own propagating error. The same path was simplified per the
      review: one derived-Service lookup now drives the whole
      decision, and the inspected object is passed to the shared
      deletion (`deleteOwnedService`), so the drift verdict and the
      preconditions describe the same object — the previous second
      GET re-checked ownership but not drift on the object it
      actually deleted. The UID precondition is preserved and joined
      by the inspected shape's resourceVersion, so a Service
      rewritten under the read (same uid, moved version, a concurrent
      repair onto the new backend) fails the apiserver's precondition
      instead of being removed on stale knowledge; `removeOwnedService`
      (the fresh-read wrapper every other refusal takes) inherits
      both preconditions. Regressions, each proven to bite by
      mutation via `go test -overlay` (the working tree untouched):
      the changed-backend test now injects one 409 after the removal
      and requires `Admitted=False/DomainSourceReadFailed` on a later
      pass before the read recovers (with the re-derivation removed,
      it fails alone at that exact assertion — the reconcile dies on
      the 403 while the stale admission stands, the finding's
      symptom); the prior round's two mutation proofs were re-run
      after the restructure and still bite alone (drift resolution
      removed → the changed-backend test fails at the revocation pass;
      drift gate removed → the unchanged-backend test fails at its
      first assertion); the new
      `TestLoopDriftDeleteIsPreconditionedOnTheInspectedShape` pins
      the inspected-shape deletion (with the resourceVersion
      precondition removed, the rewritten matching Service is
      wrongly deleted and the test fails alone; with the one-lookup
      simplification reverted to a second fresh read, it fails alone
      on the read count — one inspection must drive both the decision
      and the deletion).
   2. *P2, non-blocking, folded in: the live proof's ownership
      premise and one swallowed error.* The lost-backend premise wait
      now requires the owned NodePort's ownerReference to name the
      created Route's UID before the RoleBinding and backend
      deletions run, so the wait proves this Route's exposure, not
      just a NodePort-typed Service under the derived name.
      `routeStatusIngress` reports the `NestedSlice` error instead of
      calling a malformed `status.ingress` absent.

   Verified live (2026-12-02, Docker Desktop 28.1.1, the daemon idle —
   0 containers — checked before each run): the hermetic suite fresh
   (`-count=1`) passes, 38 packages, golangci-lint reports 0 issues,
   `go vet` is clean plain and with the integration tag, the changed
   package passes under `-race` (three repeated runs), and check-pins
   exits 0 with the same four pre-existing advisory drifts.
   `TestCreateWithRouteShimLayer` PASS (81.7 s — the
   revocation-ordering proof inline, its premise now holding the
   ownerReference), `TestRouteShimWithoutPlatformObjects` PASS
   (62.4 s), and `TestCreateDefaultCountFullProfileAndVerify` PASS
   (309.3 s) with all eight layers on both clusters and the
   monitoring proof passed on both, no leftover clusters or
   containers after. The controller image's content hash rolled with
   the controller source: `sha256-4c76e9b2db070519` (was
   `sha256-fddfbd6c9932a267`), built and loaded in the live runs
   (recorded as `sha256-271a93635e4c8d29` at the time — the correct
   value for that commit was verified independently by two gates
   after the round, and this line now carries it).
   Scope held: the controller's loop and decision core, its two test
   files, the integration suite, and this record — no README, no
   pins, no examples, no `.github/`.

### The monitoring layer (increment 4)

- The bundle is the operatorhub.io catalog's `prometheus` package,
  `beta` channel head `prometheusoperator.v0.70.0`
  (`quay.io/operatorhubio/prometheus@sha256:edcb67e4…`,
  live-probed 2026-12-02 from the catalog's own published FBC — the
  same grounding the Strimzi pin used). The choice is the channel
  head, not the newest prometheus-operator GitHub release: the
  operatorhub.io feed is what a real OLM consumer would resolve, and
  the bundle's CSV is what the catalog vouches for. 0.70.0 is a
  2024-04 release; the feed lags the project's own releases, and the
  lag is accepted — the pin is a set, not a race.
- The CSV ships two floating image references — the operator's own
  image and, inside the operator Deployment's args, the
  config-reloader injected into every Prometheus pod — so the
  Strimzi verbatim-commit pattern alone cannot hold: the committed
  manifests are the bundle's `/manifests` closed through a
  compare-and-rewrite table (the CO proof's pattern,
  `monitoringpins.ImagePins`), and the regeneration tool re-resolves
  every floating tag and refuses one that moved under its pin
  (same-tag drift is a respin, not a silent rewrite). The shared
  validator binds the committed content to the table in the other
  direction too: every image reference the CSV carries must be one
  the table records, so a table edit without regeneration — or a
  regeneration committed without the table — fails at assembly time,
  before anything reaches a cluster. The validator reads the
  image-carrying arg by its exact `--prometheus-config-reloader=`
  name (the one such arg of this CSV, read from the committed
  content); the thanos reference inside the CSV's alm-examples
  annotation is documentation JSON, not an operational reference, and
  is outside the rule.
- The assembled file-based catalog measures 801,637 bytes against the
  pinned bundle (2026-12-02: the bundle's 12 manifests, ~26k lines of
  CRD YAML) — inside one ConfigMap with ~181 KB of headroom over the
  64 KiB margin, so the delivery keeps the CO proof's exact shape
  (one immutable ConfigMap, one key, subPath-mounted as the single
  file in an otherwise-empty served directory, the opm server pod,
  the `olm.catalogSource` pod label, the gRPC health probe). The
  delivery gates ride with it verbatim: the identity env
  (`KIND_OCP_CATALOG_SHA256`) in the pod's immutable spec, the
  immutable-ConfigMap-plus-bytes binding read before anything is
  applied, the both-absent surviving-install check (the Subscription
  and the CSV a live install leaves behind), the retained
  CatalogSource `spec.image` refusal (first, because the unpinned
  registry pod OLM would run deletes the delivery the binding gate
  reads), and the retained Subscription `spec.config` refusal. The
  opm pin is the same operator-registry release the CO proof and the
  Strimzi example run (the layer's own constant, bumpable alone).
- The OperatorGroup is OwnNamespace-scoped to `openshift-monitoring`
  (the cluster-monitoring-like shape), verified live: OLM v0.46.0
  binds the CSV's clusterPermissions with a ClusterRoleBinding
  regardless of the group's scope, so the operator's cluster-wide
  watches — which the charts' namespaceSelector shape needs — work
  under it.
- The Prometheus instance is `prometheus-k8s` in
  `openshift-monitoring`: the name real OpenShift's cluster-monitoring
  gives its platform instance, and the ServiceAccount name the
  StackRox charts bind their workload-namespace scrape Role to
  (`central-prometheus-k8s` binds `prometheus-k8s` from
  `openshift-monitoring`) — so the consumer's own RoleBinding grants
  this instance its scrape access verbatim. The render sets
  `spec.image` to the digest-pinned `quay.io/prometheus/prometheus`
  at v2.48.0 — the operator's compatibility-matrix default at this
  bundle pin, read from the pinned operator's source — so the operand
  never floats; the config-reloader sidecar is pinned through the
  CSV's rewritten arg. The selectors are empty maps, not nil: a nil
  selector selects nothing (LabelSelectorAsSelector semantics), and
  the empty map selects everything — one instance serving every
  ServiceMonitor and PrometheusRule in every namespace.
- The operator at this pin generates `kubernetes_sd_configs` with the
  **endpoints** role for ServiceMonitors (its `endpointSliceSupported`
  flag is hard-false at v0.70.0), so the scrape discovery is the
  Prometheus pods' own API access — verified live that k8s 1.36
  still populates the deprecated Endpoints API for selector Services
  (mirrored), which is what makes the whole path work. The proof
  therefore includes the chart's own RBAC shape: a Role in the
  workload namespace granting get/list/watch on services, endpoints,
  and pods to the layer's `prometheus-k8s` ServiceAccount — exactly
  what `central-prometheus-k8s` grants on a real cluster.
- The instance's web listener is closed to workloads by a
  NetworkPolicy in `openshift-monitoring` — the ingress boundary the
  2026-12 security round demanded (CVE-2026-42154: the pinned
  operand's remote-read endpoint allocates from a snappy-declared
  length before validation, an unauthenticated denial of service
  rated High, and no fixed release exists inside the pinned
  operator's compatibility matrix — its last entry is the pinned
  2.48.0 itself, read from the operator's source at the tag, while
  the fixes are 3.5.3 and 3.11.3 only; the advisory's own workaround
  is a firewall in front of the endpoint, which is what this is).
  The policy is a selector-scoped default-deny: it selects the
  governing Service's own pod selector (`app.kubernetes.io/name:
  prometheus`, read from the pinned operator's
  `makeStatefulSetService`), so the pods the affected listener is
  reachable through are exactly the pods it bounds, polices Ingress,
  and carries no ingress rule at all — any rule is an allowance, and
  a rule with no `from` matches every source. The node-local paths
  that must survive the deny — the kubelet's probes, which decide
  the pod's readiness, and the apiserver's service proxy, the
  verifier's own read path — need no allowance on this substrate:
  kindnet's nftables table queues pod-destined traffic to a
  userspace verdict and its `meta skuid 0 accept` rule exempts the
  node's own root processes (read from the node, and re-proven live
  with the default-deny itself — a cross-namespace client is refused
  through the Service and by pod IP while the proxy answers and the
  pod stays Ready with zero restarts). An earlier round carried a
  node allow list (each node's InternalIP and pod-CIDR gateway as
  single-host CIDRs) as the portable form; the review round removed
  it — no requirement for it exists on this substrate, the only
  provider the repo serves, and the discovery machinery it needed
  was its own failure surface. The policy is applied in its own
  apply, before the proof objects' apply and so before the Prometheus
  CR is written: the operator cannot be handed the instance ahead of
  the boundary that bounds it, and a boundary apply that fails writes
  no proof object at all — though the object's presence is not its
  enforcement (the CNI programs the rule in its own time), which is
  what the live probe proves once the instance runs. The layer proves
  the closure live on every create and every verify: its own exporter
  image, in a dial mode (the route-shim `fetch` precedent — the image
  the cluster already carries, pull policy Never), run as one
  throwaway pod in the workload namespace outside the bounded one —
  the pod's name is generated, so it collides with nothing another
  run or workload holds, and the probe never deletes anything it did
  not create: the created pod's UID is the whole authority for its
  UID-preconditioned, read-confirmed removal. The one pod dials two
  targets: the exporter's own Service, which must connect (the
  instrument check — a broken probe certifies nothing), and the
  governing Service's web port, which the boundary must refuse. The
  dial mode resolves each target before dialing it, prints one
  classified line per dial (`control`/`verdict` plus
  `connected`/`timeout`/`refused`/`resolve-failed`/`error`), and
  exits zero only over a held boundary — the control dial connected
  and the verdict dial failed as a dropped or rejected connection —
  so the verdict is the dial container's exit code, read from its
  termination result off the same UID-checked pod the wait polled:
  one verdict protocol, and the pod's log API is never read. The
  printed lines remain the diagnostic, not the verdict: the probe
  container runs with `TerminationMessagePolicy:
  FallbackToLogsOnError`, so the kubelet puts the probe's log tail
  into the termination message a non-zero exit surfaces — the
  exporter's own words for which dial failed and how, where a DNS
  timeout reads "i/o timeout" in its raw error but classifies
  `resolve-failed` and exits non-zero, a broken probe and never a
  pass. What the boundary is not is recorded with the fidelity
  limits below.
- The proof objects are the charts' shapes, grounded in the pinned
  chart tarballs (read 2026-12-02): the ServiceMonitor in
  `openshift-monitoring` with `namespaceSelector.matchNames`
  [stackrox], a `selector` on the workload's component label, a
  `/metrics` endpoint at a 30s interval; the PrometheusRule in
  `openshift-monitoring` carrying a recording-rule group. One
  recorded divergence: the charts' endpoint carries service-ca TLS
  (tlsConfig with certificate files mounted inside the platform
  Prometheus pod — machinery that exists only in cluster-monitoring),
  so the proof endpoint scrapes plain HTTP. The proof target is the
  layer's own exporter — embedded stdlib-only source, digest-pinned
  builder, content-hashed tag, imagePullPolicy Never (the
  scc-admission precedent), one gauge served on /metrics — so the
  scrape assertion depends on nothing the layer does not own, and
  the gauge is the content check: a scrape that delivered no content
  cannot pass as one that did.
- The proof's assertions run through the Prometheus HTTP API behind
  the apiserver's service proxy — through the operator-created
  `prometheus-operated` governing Service (observed live: the
  apiserver's proxy routes it, `ProxyGet` on `http`,
  `prometheus-operated:web`), no extra client pod, no port-forward.
  Four conditions under one bounded wait: the target's `up` is 1,
  the exporter's gauge is 1, the rule group is loaded (`/api/v1/rules`),
  and the recorded series evaluates to 1 — the last two proving the
  rule path is real, not merely CRD-accepted. The client is the
  redirect-refusing construction (`NewNoRedirectClientFromConfig`),
  one client for the whole layer.
- The rollout wait is the runtime-inputs proof, monitoring-shaped:
  the expected side is the CSV's declared pod template plus OLM's one
  `OPERATOR_CONDITION_NAME` env append (containers only) — nothing
  else, because this CSV declares no command, no env, envFrom,
  volumes, mounts, or init containers and the apiserver adds nothing
  to the compared fields (verified against the live Deployment the
  rehearsal staged; a future bundle needing more defaulting fails the
  wait closed, named). The comparison covers what the Strimzi rounds
  established: every container's image, command (one field, the
  validator pins the declaration to the image's own entrypoint so
  any live entry is an injection), args (the reloader digest lives
  here), env, envFrom, and volume mounts, and the pod spec's
  volumes — ordered, reporting entry names only, never contents.
  The args compare by position and are never quoted in an
  observation.
- The layer has no settings: everything it applies is pinned content
  or fixed identity, no grounded consumer need has appeared for a
  knob, and any key under `layers.monitoring` is a validation error.
  The proof exporter runs in `stackrox` — the grounded consumer's
  namespace, the route-shim precedent — so the ServiceMonitor's
  namespaceSelector exercises exactly the chart's cross-namespace
  path.
- Fidelity, recorded honestly: the monitoring stack is not
  cluster-monitoring. No `openshift.io/cluster-monitoring` selector
  policy (empty selectors select everything), no Alertmanager, no
  telemetry stack, no user-workload monitoring split, the proof
  endpoint scrapes plain HTTP where the charts' carry service-ca TLS,
  and the platform's scrape-RBAC shape is one Role in one workload
  namespace rather than cluster-monitoring's own machinery. The
  ingress boundary has its own divergences from the platform
  posture: real OpenShift's platform Prometheus requires
  authentication for its web endpoint (the bearer token the
  `cluster-monitoring-view` role grants), while this substrate
  bounds the same endpoint at ingress — a default-deny whose only
  survivors are the node's own root processes, an exemption this
  substrate's CNI grants them and not a property the layer controls
  — because nothing in the layer can stand in front of the listener
  the way OCP's serving machinery does; and whoever can write a
  NetworkPolicy in `openshift-monitoring` can re-open what the
  boundary closed (the same namespace trust the tenant-selector
  truth records — the namespace is the trust boundary, and a
  multi-tenant consumer must treat NetworkPolicy creation there as
  inside it). What is
  proven: the ten monitoring.coreos.com CRDs the charts apply exist
  and accept their exact objects (the integration suite applies the
  chart's own ServiceMonitor — tlsConfig included — and PrometheusRule
  shapes and reads the chart's rule group back through the loaded
  rules), a ServiceMonitor of the charts' shape is selected and
  scraped, a PrometheusRule of the charts' shape is loaded and
  evaluated, and the web listener is refused from an unrelated
  workload while the verifier's own apiserver-proxy reads keep
  answering.
- Verified live (2026-12-02, Docker Desktop 28.1.1): the design was
  rehearsed end to end on a throwaway cluster before the layer
  existed — the hand-assembled catalog served by opm, the
  OwnNamespace OperatorGroup, the CSV Succeeded, the operator
  Deployment running the digest-rewritten image and reloader arg
  verbatim (the live-vs-declaration diff that pinned the
  runtime-inputs model), the Prometheus instance running with the
  digest-pinned operand, the chart-shaped ServiceMonitor scraped
  (`up` 1, the target discovered through the mirrored Endpoints
  API), the chart-shaped PrometheusRule group loaded and its
  recording rule evaluated, and the Prometheus HTTP API answering
  through the apiserver's service proxy over the headless
  `prometheus-operated` Service. The layer's own runs followed: the
  hermetic suite fresh (`-count=1`) passes with the layer's 7 new
  test-bearing packages, golangci-lint reports 0 issues, `go vet` is
  clean including the integration tag, and the changed packages pass
  under `-race`. Four mutations, each proven to bite alone via
  `go test -overlay`: with the runtime-inputs comparison compiled
  out, all six injected-input rollout cases report an unexpected
  success; with the binding gate's identity check compiled out, both
  identity cases install; with the gauge content check compiled out,
  the gauge-not-delivered chain passes; with the validator's
  pin-table binding compiled out, the unrecorded-image case passes.
  `make check-pins` exits 0 with the same 16 entries as before the
  increment (the monitoring pins' inventory entries are increment
  5's). `go run ./tools/pin-monitoring-catalog` re-derived the
  committed manifests live from the registries — every pin verified
  multi-arch, every floating tag still resolving to its recorded
  digest — and the write was byte-identical to what is committed
  (a no-op). Live: `TestCreateWithMonitoringLayer` PASS (165 s) on
  the three-layer slice [node-labels, olm, monitoring] — the
  exporter image built at create (4.6 s) and loaded, the operator
  installed through the layer's catalog, the proof passed, and
  independently of the layer's own proof the test observed the CSV
  Succeeded, the operator Deployment running the pinned digest, the
  ten CRDs Established, the scrape proof's four conditions through
  the proxy, the pinned chart's exact ServiceMonitor (service-ca
  tlsConfig included) and PrometheusRule shapes accepted by the
  served CRDs with the chart's `rhacs.telemeter` rule group loaded
  beside the layer's own, and the exporter Deployment running the
  content-hashed local image;
  `TestCreateDefaultCountFullProfileAndVerify` PASS (245 s) with all
  eight layers on both clusters (monitoring's install and proof
  green on each, verify PASS); `TestCreateWithRouteShimLayer` PASS
  (75 s) and `TestRouteShimWithoutPlatformObjects` PASS (61 s) —
  the route-shim slice is unaffected, and the two layers coexist on
  the shared `stackrox` namespace (disjoint object names, one
  namespace object each applies under its own field manager). No
  leftover clusters or containers after the runs.
- **The Verify hardening round** — Verify's catalog check was the
  pre-apply gate's permissive read: a missing server pod beside a
  matching ConfigMap passed it, because the gate is about to stage
  the pod and Verify merely re-ran the gate. A PASS therefore
  certified a delivery whose server was gone — a surviving ConfigMap
  proves nothing about what serves the catalog bytes, and the
  retained `spec.image`/`spec.config` fields, which survive every
  re-apply, were not Verify findings at all. The round closes both:
  `verifyCluster` is now the cluster side of Verify behind the
  client construction (the same split `install` takes, so every
  Verify refusal is a regression through the Verify path itself
  against the fake apiserver), and `catalogDeliveryProblems` states
  the absolute requirements a read-only check owes: the pod present,
  its content identity matching the assembled stream, its
  `catalog`-named container running the pinned opm image (by name,
  not position — the scc-admission and route-shim rounds' lesson;
  the apply path gets both from the pod spec's immutability, while a
  read-only check must read them), and the ConfigMap present,
  immutable, and byte-identical. The two retained-field refusals the
  pre-apply gates take are Verify findings too: a PASS must not
  report a cluster whose CatalogSource would make OLM run an
  unpinned registry pod or whose Subscription would inject operator
  inputs the committed catalog never vouched for. The shared leaves
  (`podIdentityFinding`, `configMapFindings`,
  `configMapGoneFinding`) are one code path for the gate and Verify,
  so the two readings cannot drift apart. Two fidelity paragraphs
  were recorded beside the fixes: the route-shim section's exposure
  authorization (Route creation is itself the exposure grant under
  the NodePort reachability model — real OpenShift stands the
  router's admission and cluster network policy between), and the
  monitoring section's tenant-selector truth (there is no tenant
  selector policy at all: whoever can create a ServiceMonitor or
  PrometheusRule in any namespace has that object selected by this
  one instance — the pods' scrape reach is still bounded by their
  own RBAC — so a multi-tenant consumer must treat
  monitoring.coreos.com creation cluster-wide as the instance's
  input surface).
  Verified live (2026-12-02, Docker Desktop 28.1.1, the daemon idle
  — 0 containers, two stale clusters from an earlier aborted run
  deleted first — checked before each run): the hermetic suite fresh
  (`-count=1`) passes, 38 packages, golangci-lint reports 0 issues,
  `go vet` is clean plain and with the integration tag, the changed
  package passes under `-race`, and check-pins exits 0 with the
  same four pre-existing advisory drifts. Six mutations, each
  proven to bite alone via `go test -overlay` (the working tree
  untouched), each failing at exactly its own subtest and nothing
  else: the pod-required check compiled out → the
  catalog-server-gone case passes Verify; the identity finding
  compiled out → the no-identity and foreign-identity cases pass;
  the container check compiled out → the no-container-named-catalog
  and foreign-image cases pass; the ConfigMap block compiled out →
  the mutable, different-bytes, and ConfigMap-gone cases pass; the
  retained-image refusal compiled out of Verify → the
  retained-CatalogSource-image case passes; the retained-config
  refusal compiled out → the retained-Subscription-config case
  passes. Live: `TestCreateWithMonitoringLayer` PASS (168.8 s —
  verify PASS through the new path) and
  `TestCreateDefaultCountFullProfileAndVerify` PASS (279.7 s) with
  all eight layers on both clusters and the monitoring proof passed
  on both, no leftover clusters or containers after. The route-shim
  controller's doc comment for `resolveFailedDomainRead` was
  reworded to the shape the last round's code took (comment-only,
  no behavior change); because the image tag hashes the build
  context by bytes, the content hash rolls anyway —
  `sha256-6106676bba772d96` (was `sha256-4c76e9b2db070519`, the
  corrected value for the previous round's commit, whose message
  had recorded `sha256-271a93635e4c8d29` — two gates verified the
  correct value independently after that round) — built and loaded
  in this round's live runs, and the previous round's record above
  now carries the corrected value. The full-profile run exercised
  the route-shim layer on both clusters under the new hash with
  verify PASS. Scope held: the monitoring layer's Verify path and
  its two test files, the render's container-name constant, the
  route-shim loop's doc comment, and this record — no README, no
  pins, no examples, no `.github/`, and the `.mutations/` overlays
  plus the locally built `assets/route-shim/route-shim` binary stay
  uncommitted scratch.
- **The Verify liveness round** (the review round on the hardening
  round) — the review reproduced five false PASS cases through
  Verify's cluster path with fake-apiserver overlays: a failed
  catalog pod, a terminating one, a missing CatalogSource, a missing
  Service, and a CatalogSource pointing at the wrong port. The
  hardening round's delivery check read the pod's spec — identity,
  container, image — but never its liveness or the wiring behind the
  address: a pod that is not Ready passed, a pod under deletion
  passed (the verify gate's own P3: Kubernetes leaves the object
  present with deletionTimestamp set for the seconds the kubelet
  takes to kill it, and a Verify racing that window read a matching
  spec), the catalog Service was never read, and the CatalogSource
  was read only through the pre-apply guard, which treats absence as
  normal because it is about to apply one — an already-running
  Prometheus scrape cannot prove OLM still has a catalog. The fix
  states the liveness and wiring requirements in
  `catalogDeliveryProblems`: the pod must be non-terminating (a bare
  pod has no replacement path, so the deletion or drain removing it
  ends the delivery) and Ready (`podReady`, the leaf extracted from
  the install's wait so the two read the same condition and cannot
  drift — Apply's ready condition reused, not re-derived); the
  Service the CatalogSource's address resolves to must be present,
  carry the catalog port, and select the server pod
  (`serviceCarriesPort`, `serviceSelectsPod` — the wiring that
  routes the address's connections; an empty selector or one
  matching nothing is a dead end, not a delivery); and the
  CatalogSource must be present and address the layer's server
  exactly (`catalogAddress`). The retained-image finding moved into
  the same read as a shared leaf (`retainedCatalogSourceImageFinding`,
  extracted from the pre-apply gate): one GET carries both the
  delivery and the retained-field findings, the gate's
  absence-permissive rule is unchanged, and Verify's read is
  absolute. The review's blocking simplicity finding is taken the
  same way: `verifyCluster` is inlined into `Verify` — the split
  mirrored `install`, but `install` exists to skip the image build
  and load in tests and Verify has no such side effects, and the
  review's own overlay proved the public `Verify` runs whole against
  the fake. The fake apiserver now writes a private kubeconfig (mode
  0600 in `t.TempDir`) pointing at itself, so every Verify unit case
  drives the public `Verify` through the whole path, the kubeconfig
  load and client construction included. Seven new refusal cases
  (a terminating pod, a not-Ready pod, the Service gone, without the
  port, not selecting the pod, the CatalogSource gone, and one
  addressing another port) join the ten the hardening round pinned,
  each staged over the converged world and refused through the
  public path; the converged world's fixture gained the catalog
  Service and the pod's labels, the two objects the new checks read.
  The olm layer's in-flight retry test was rewritten for realism,
  the review's P2: the second attempt no longer returns
  `context.DeadlineExceeded` immediately, which proved nothing — a
  caller that handed the attempt an unbounded context would see the
  same error. The transport's new hang answer blocks on
  `req.Context().Done()` with a 5 s fail-safe, and the test requires
  `errors.Is(err, context.DeadlineExceeded)`: the window's deadline
  is what cut the attempt, and an attempt handed the parent context
  instead rides the fail-safe and fails the test on both the error
  and the elapsed time. Mutations, each proven to bite alone via
  `go test -overlay` (the working tree untouched), each failing at
  exactly its own subtests: the monitoring overlays regenerated
  against the new file — ten now, the pod-required, identity,
  container, and ConfigMap overlays re-derived, the terminating-,
  Ready-, Service-, and CatalogSource-block overlays new, and the
  image-refusal overlay renamed `verify-image-refusal` because its
  target moved from Verify's body into the delivery check (the
  config-refusal overlay still targets `monitoring.go`, the
  Subscription call Verify kept) — and in the olm layer the four
  prior overlays re-run plus the new `m5-parent-context` (the
  attempt handed the parent context), which fails the rewritten test
  at ~5 s through the fail-safe; `m4-unbounded` still hangs the
  first bounded-window test to the package timeout, the window
  remaining the only terminator of a never-clearing transient.
  Verified live (2026-12-02, Docker Desktop 28.1.1, the daemon idle
  — 0 containers, checked before and after each run): the hermetic
  suite fresh (`-count=1`) passes, 38 packages, golangci-lint
  reports 0 issues, `go vet` is clean plain and with the integration
  tag, the changed packages (monitoring, olm) pass under `-race`,
  and `make check-pins` exits 0 with the unchanged report (22
  entries, 8 current, 5 drifted, 0 unknown, 9 excluded — no new
  pins this round). `TestCreateWithMonitoringLayer` PASS (155.9 s)
  with verify PASS through the new path on the real converged
  cluster — the pod Ready and non-terminating, the Service present
  with the catalog port and selecting the pod, the CatalogSource
  addressing the layer's server — and
  `TestCreateDefaultCountFullProfileAndVerify` PASS (325.4 s) with
  all eight layers on both clusters, no leftover clusters or
  containers after. Both runs installed OLM through
  `fetchManifestWithRetry` against real GitHub; the olm layer's
  production code is unchanged this round, the change there being
  the test's realism. Scope held: the monitoring layer's Verify path
  and its two test files, the olm test's transport and in-flight
  case, the `.mutations/` overlays (uncommitted scratch), and this
  record — no README, no pins, no examples, no `.github/`, and the
  locally built `assets/route-shim/route-shim` binary stays
  uncommitted scratch.
- **The Verify routing round** (the review round on the liveness
  round) — the review reproduced the remaining false PASS live on a
  converged cluster: with only the catalog Service's `targetPort`
  changed from 50051 to 51551, the EndpointSlice advertised 51551
  for the Ready catalog pod and `layer:monitoring` still reported
  PASS. The liveness round's wiring check read the front port
  (`spec.ports[].port`) and the selector, but never where the port
  forwards — the link that routes the connection to the port the
  pod listens on — so a Service whose spec matched at the front
  while forwarding elsewhere certified a delivery whose address
  reached a port nothing listens on. The verify gate's same-family
  findings folded in: a `targetPort` naming a string resolves
  against a container port of that name (a name the pod does not
  carry routes nowhere), and a Service retyped `ExternalName` keeps
  the port and selector in its spec while the name it answers
  diverts the address's DNS elsewhere. The fix replaces the
  port-only predicate with `serviceRoutesPort`: one predicate over
  the Service's routing fields — the ClusterIP type (so
  ExternalName cannot satisfy it), the expected port over TCP, and
  the numeric targetPort the render pins to the same number —
  comparing only routing fields, not the whole defaulted Service
  (clusterIP and sessionAffinity are apiserver noise here). The
  check's claim is scoped honestly in its doc comment: it is the
  expected wiring behind the address, not an end-to-end probe — it
  proves the Service routes to the port the server listens on, the
  same claim the selector check makes about the pod. The converged
  world's fixture gained the routing fields the apiserver serves
  (the defaulted ClusterIP type and TCP protocol, the numeric
  targetPort), and four refusal cases join the table, each staged
  over the converged world and refused through the public path:
  the catalog port forwarded elsewhere (the review's live repro,
  51551), a targetPort naming a port the pod does not carry, a
  Service retyped ExternalName, and a port retyped UDP — beside the
  no-port case, restaged to drift only its port number. The
  review's P2 is taken with the gate's process note: the
  integration test's verify step asserted only the returned error,
  but a layer's verdict lands in the CheckResults with a nil
  error, so the step now reads them through
  `requireAllPassAndLayerChecks` (every check PASS, every profile
  layer's check ran) — and the same result read drives a committed
  live negative case in `TestCreateWithMonitoringLayer`: the test
  retargets the catalog Service's `targetPort` on the converged
  cluster, requires `layer:monitoring` to FAIL through its
  CheckResult naming the numeric targetPort while every other
  check passes, restores the wiring, and requires the full verify
  to PASS again — the review's live case (baseline PASS,
  broken-wiring FAIL) re-run as a regression, not a throwaway.
  Mutations, each proven to bite alone via `go test -overlay` (the
  tree untouched), each failing at exactly its own subtests: the
  ten monitoring verify overlays regenerated against the new file
  plus the new `verify-routing` (the routing finding removed, the
  read and selector check kept), which fails at exactly the five
  routing subtests while `TestVerifyPassesTheConvergedWorld` still
  passes under it; `verify-service` now fails at seven subtests
  (the Service block owns the routing and selector findings
  beside the gone case); the unchanged `monitoring-config-refusal`
  overlay re-run and still biting. Verified live (2026-12-02,
  Docker Desktop 28.1.1, the daemon idle — 0 containers, checked
  before and after each run): the hermetic suite fresh
  (`-count=1`) passes, 38 packages, `go vet` clean plain and with
  the integration tag, golangci-lint reports 0 issues, the
  monitoring packages pass under `-race`, and `make check-pins`
  exits 0 with the unchanged report (22 entries, 8 current, 5
  drifted, 0 unknown, 9 excluded — no new pins this round).
  `TestCreateWithMonitoringLayer` PASS (165.9 s) — the baseline
  verify PASS through the CheckResults, the broken-wiring FAIL
  naming the numeric targetPort with every other check passing,
  and the restored PASS — and
  `TestCreateDefaultCountFullProfileAndVerify` PASS (321.4 s) with
  all eight layers on both clusters and the full verify asserting
  every CheckResult Pass, including `layer:monitoring` through the
  new predicate against the real served Service, no leftover
  clusters or containers after. Scope held: the monitoring layer's
  Verify predicate and its two test files, the integration test's
  verify step, the `.mutations/` overlays (uncommitted scratch),
  and this record — no README, no pins, no examples, no
  `.github/`, and the locally built `assets/route-shim/route-shim`
  binary stays uncommitted scratch.
- **The Verify selector round** (the review round on the routing
  round) — the review reproduced the remaining false PASS live on a
  converged cluster: adding only `review-absent: ""` to the catalog
  Service's selector emptied the EndpointSlices (one endpoint to
  zero) while `layer:monitoring` still reported PASS. The routing
  round's selector check read each selector key with a
  single-result map lookup, where a key absent from the pod's
  labels reads as the empty string — so a selector naming a label
  the pod does not carry, at the empty value, read as a subset
  match. Kubernetes requires the key to exist: an equality-based
  selector naming an absent key selects nothing, which is what the
  empty EndpointSlices said. The fix is the two-result lookup —
  `serviceSelectsPod` now requires both presence and equality,
  keeping the subset matching (a selector naming a subset of the
  pod's labels still selects the pod) and the empty-selector
  guard, with the presence rule stated in the doc comment. The
  review's P3 folded in: the routing finding's message now carries
  the facts alone — the actual type and ports, the expected TCP
  port and numeric targetPort — where it used to narrate
  ExternalName and named-targetPort behavior even for a wrong
  protocol or a missing front port; the wiring-versus-probing
  distinction stays in the predicate's doc comment, where the
  explanations belong. Regressions: a new refusal case joins
  `TestVerifyRefusesBrokenDeliveries`, staged exactly as the
  review's live repro (the matching `app` key kept, one absent key
  at the empty value added) and refused through the public Verify
  path, and the same drift is a committed live negative case in
  `TestCreateWithMonitoringLayer` beside the targetPort one — the
  test patches the catalog Service's selector on the converged
  cluster, requires `layer:monitoring` to FAIL through its
  CheckResult naming the pod-labels finding while every other
  check passes, removes the key, and requires the full verify to
  PASS again (the shared result read refactored into
  `requireOnlyMonitoringLayerFails`, both live cases driving it).
  Mutations, each proven to bite alone via `go test -overlay` (the
  tree untouched), each failing at exactly its own subtests: the
  ten monitoring verify overlays regenerated against the new file
  plus the new `verify-selector` (the two-result lookup reverted
  to the single-result read), which fails at exactly the new
  absent-label subtest while
  `TestVerifyPassesTheConvergedWorld` still passes under it;
  `verify-service` now fails at eight subtests (the Service block
  owns the gone case, the five routing cases, and both selector
  refusals); the unchanged `monitoring-config-refusal` overlay
  re-run and still biting, and the five olm overlays re-run under
  this commit (m1/m2/m3 at their own subtests, m5-parent-context
  at 5 s, m4-unbounded hanging to the package timeout). Verified
  (2026-12-02): the hermetic suite fresh (`-count=1`) passes, 38
  packages, `go vet` clean plain and with the integration tag,
  golangci-lint reports 0 issues, the monitoring packages pass
  under `-race`, and `make check-pins` exits 0 with the unchanged
  report (22 entries, 8 current, 5 drifted, 0 unknown, 9 excluded
  — no new pins this round). Live on Docker Desktop 28.1.1 (the
  daemon idle — 0 containers and 0 clusters, checked before and
  after): `TestCreateWithMonitoringLayer` PASS (164.5 s — the
  baseline PASS, the broken-targetPort FAIL, the restored PASS,
  the broken-selector FAIL, and the restored PASS, all through the
  CheckResults) and
  `TestCreateDefaultCountFullProfileAndVerify` PASS (279.3 s) with
  all eight layers on both clusters and the full verify asserting
  every CheckResult Pass through the tightened selector, no
  leftover clusters or containers after. Beyond the committed
  tests, the review's live case reproduced first-hand through the
  real CLI on a fresh single-cluster monitoring profile: baseline
  all-PASS exit 0, the absent-key selector added (the
  EndpointSlices observed empty, one endpoint to zero), verify
  FAIL naming the pod-labels finding over the selector
  `map[app:prometheus-catalog review-absent:]`, the key removed
  and verify all-PASS exit 0 — and, closing the loop in the other
  direction, the pre-fix binary (built from the `verify-selector`
  mutation) run over the same broken selector reported
  `layer:monitoring` PASS, the false PASS itself observed live.
  Scope held: the monitoring layer's selector predicate and
  finding message, its two test files, the integration test's live
  negative case, the `.mutations/` overlays (uncommitted scratch),
  and this record — no README, no pins, no examples, no
  `.github/`, and the locally built `assets/route-shim/route-shim`
  binary stays uncommitted scratch.
- **The monitoring security round** (the security round on the
  selector round, closing its two findings on the layer's trust
  boundary) — the findings, both grounded in the committed
  configuration and the pinned operator's v0.70.0 source: the
  instance selected ServiceMonitors cluster-wide while leaving
  file-backed scrape credentials enabled, so a delegated
  ServiceMonitor writer could point the instance's scrapes at files
  the Prometheus pod reads — its mounted ServiceAccount token among
  them; and the operator, given no namespace arguments, defaults to
  NamespaceAll (`Namespaces.Finalize` inserts the all-namespaces
  wildcard when no allow list is given) while OLM binds the CSV's
  clusterPermissions cluster-wide regardless of the OperatorGroup's
  OwnNamespace scope, so a writer of a workload-generating
  monitoring CR in any other namespace could make the operator
  create workloads there without holding any workload-creation
  right of its own. Both fixes are the boundary real OpenShift
  draws, read from its own source: CMO scopes its operator with
  instance-namespace arguments, and its user-workload instance sets
  `arbitraryFSAccessThroughSMs.deny: true` (the platform instance
  deliberately does not, because the service-ca file machinery its
  pod mounts is exactly what the charts' ServiceMonitors name —
  the recorded reason this layer's denial is a divergence, not an
  imitation). The operator's watch is scoped through a checked
  catalog transform: the committed CSV now carries
  `--namespaces=openshift-monitoring` on its operator container —
  inserted by `make pin-monitoring-catalog`'s watch-scope transform
  as one new argument line beside the container's last argument
  (the splice is byte-level, so the rest of the file survives
  byte-for-byte; the live re-run over the pinned bundle produced
  exactly the one-line diff, and a second run was byte-identical),
  refused loudly on every shape it must not guess at (a deployment
  with more than the one operator container, a pre-existing
  namespace argument, a container with no arguments to anchor on) —
  and the shared CSV validator requires the argument on every
  container (exactly one `--namespaces` naming
  `catalog.WatchNamespace`, no `--deny-namespaces`, which the
  pinned binary refuses to run beside an allow list), so a
  regenerated bundle committed without the transform, or a hand
  edit removing the argument, fails at assembly time. The
  scoping is the operator's whole informer set — the Prometheus
  and PrometheusAgent custom resources, the ServiceMonitors,
  PodMonitors, Probes, and PrometheusRules, the Secrets and
  ConfigMaps, the StatefulSets — read from the v0.70.0 controller
  constructors; the kubelet controller still writes its
  kube-system Service (it is instantiated independent of the
  namespace arguments, unchanged behavior). The instance's input
  surface is scoped to match: `serviceMonitorNamespaceSelector`
  and `ruleNamespaceSelector` carry the well-known
  `kubernetes.io/metadata.name` label naming openshift-monitoring
  (the shape CMO's own instances use, on the name label because
  this layer labels no namespaces with a tenant label), the label
  selectors stay empty, and `arbitraryFSAccessThroughSMs.deny` is
  set — the operator's `SelectServiceMonitors` rejects a selected
  ServiceMonitor whose endpoints carry a `bearerTokenFile` or a
  TLS config naming files (read from `resource_selector.go` at the
  pin), so the credential channel is closed at selection. Verify
  gained the matching findings: the denial missing or false, and
  either namespace selector drifted from the render — through the
  same Prometheus read the image check uses, compared exactly
  against the render's shape. The §13 fidelity record is reworked
  to state what the scoping does not bound: RBAC governs what the
  Prometheus pods can discover through the Kubernetes API, never
  what credentials a scrape configuration may use or what HTTP
  destinations it may reach; secret-backed credentials and every
  other endpoint field stay the writer's to choose; the operator
  keeps its cluster-wide RBAC and the watch scope bounds
  reconciliation, not the identity's rights, so openshift-monitoring
  itself must be a trusted namespace. Regressions: four catalog
  refusal cases (the scope argument missing, naming another
  namespace, the deny list, doubled), the tool's transform test
  (the one-line insertion byte-exact, every refused shape), the
  layer-side seam test (the committed CSV's scope argument names
  the proof namespace — the catalog validator pins the argument
  to `catalog.WatchNamespace`, the seam test pins that namespace
  to the layer's), six Verify refusal cases over the converged
  world (the denial missing and false, each namespace selector
  absent, empty, and naming another namespace), and the committed
  live cases in `TestCreateWithMonitoringLayer`: the denial turned
  off and the selector retargeted each FAIL `layer:monitoring`
  through the CheckResults and restore PASSes again — one live
  discovery recorded in the test: the field is
  `x-kubernetes-map-type: atomic`, so a merge patch carrying the
  empty object is a no-op at the apiserver, and the broadening
  drift is staged by naming another namespace (the empty-map
  shape stays covered hermetically, through the body the fake
  serves) — plus the security round's two live negatives: a benign
  one-replica Prometheus CR in a throwaway namespace is ignored by
  the scoped operator (no StatefulSet, no pod, and no status
  condition — the operator writes conditions on everything it
  reconciles, so an empty status is its never having been
  enqueued; the witness that the operator reconciled in-scope
  objects created after it is the chart's rule group loading
  through the instance's serving config), and a ServiceMonitor of
  the layer's own shape except a `bearerTokenFile` naming the
  Prometheus pod's ServiceAccount token is refused at selection —
  the exporter's up query still returns exactly one sample, where
  a selected monitor pointing at the same exporter would scrape
  it twice; the chart's file-referencing monitor is still accepted
  by the served CRDs and now refused at selection, recorded as
  part of the service-ca gap. Mutations, each proven to bite alone
  via `go test -overlay` (the tree untouched), each failing at
  exactly its own subtests with
  `TestVerifyPassesTheConvergedWorld` passing under every one: the
  twelve monitoring verify overlays regenerated against the new
  file plus the new `verify-scope` (the scope findings compiled
  out, failing the six unscoped-instance subtests), the
  `monitoring-config-refusal` overlay re-run and still biting, a
  catalog overlay with the watch-scope check compiled out (failing
  the four scope refusals), and a tool overlay with the
  insertion removed (failing the transform test). Verified
  (2026-12-02): the hermetic suite fresh (`-count=1`) passes, 38
  packages, `go vet` clean plain and with the integration tag,
  golangci-lint reports 0 issues, the changed packages (monitoring,
  monitoring/catalog, pin-monitoring-catalog) pass under `-race`,
  and `make check-pins` exits 0 with the unchanged report (22
  entries, 8 current, 5 drifted, 0 unknown, 9 excluded — no new
  pins: the watch scope is repo-authored content, checked by the
  shared validator, not a pinned input). Live on Docker Desktop
  28.1.1, the daemon idle with 0 containers and 0 clusters checked
  before and after each run: `TestCreateWithMonitoringLayer` PASS
  (164.3 s — the baseline PASS through the CheckResults, the
  targetPort and selector regressions, the denial and
  input-surface drifts with their restores, the out-of-scope
  operand ignored, the file-credential monitor refused at exactly
  one up sample, and the full verify PASS after the cleanup) and
  `TestCreateDefaultCountFullProfileAndVerify` PASS (300.0 s) with
  all eight layers on both clusters and the full verify asserting
  every CheckResult Pass through the scope checks. Beyond the
  committed tests, the drift shapes reproduced first-hand through
  the real CLI on a fresh single-cluster monitoring profile: the
  selector naming another namespace FAILs naming the input-surface
  finding, the selector nulled FAILs, the denial false FAILs
  naming the arbitraryFSAccessThroughSMs finding, and restoring
  the rendered shape is all-PASS exit 0. Scope held: the monitoring
  layer's render, Verify, package doc, and its three test files,
  the catalog package's validator and the committed CSV (one line,
  regenerated by the tool against the pinned bundle), the
  regeneration tool and its tests, the integration test's live
  cases, docs/maintenance.md's monitoring-catalog procedure, the
  §13 fidelity record, and this record — no README, no pin values,
  no examples, no `.github/`, and the `.mutations/` overlays plus
  the locally built `assets/route-shim/route-shim` binary stay
  uncommitted scratch.
- **The monitoring watch-scope review round** (the code review on the
  security round, one blocking finding on the validator's closure
  and one on the regeneration tool's shape, both taken with the
  review's two non-blocking findings and the verify round's carried
  P3s) — the P1: the shared CSV validator required the
  `--namespaces` argument but accepted anything else beside it, and
  the pinned operator's operand-specific namespace flags
  (`--prometheus-instance-namespaces`,
  `--alertmanager-instance-namespaces`,
  `--alertmanager-config-namespaces`,
  `--thanos-ruler-instance-namespaces`, v0.70.0
  cmd/operator/main.go) each take precedence over the allow list for
  their operand's custom resources — so a CSV carrying one would run
  the operator normally while it reconciled Prometheuses wherever
  the override pointed, and the live rollout check would accept it,
  because it compares the live Deployment against the accepted CSV.
  The checked catalog now fails closed on the whole argument shape:
  the operator container must carry exactly the pinned bundle's
  three arguments (the kubelet-endpoints Service target, the
  config-reloader image argument — its digest still bound to the pin
  table by the image check — and the watch scope), the
  operand-specific overrides are refused in their own words (the
  precedence hazard is silent at run time, so the refusal names it),
  and the deny list keeps its named refusal; anything beyond the
  three, missing, doubled, or reordered, is a refusal. The blocking
  simplicity finding on the tool, the same closure from the other
  side: one argument line in one known CSV does not need a second
  CSV model, a YAML discovery pass, and a multi-deployment splice
  algorithm — the splice is now the checked byte-level edit the
  review independently reproduced the committed bytes with: find the
  reloader argument line (the prefix the validator itself requires,
  `catalog.ReloaderArgPrefix`, exported so the anchor and the
  required shape cannot drift apart), require exactly one across
  the manifest set, insert the scope line beside it at its own
  indentation. The structural questions the old transform screened
  itself (a second container, a pre-existing namespace argument, an
  argumentless container) are the shared validator's — which run()
  calls on the splice's output before anything is written, and
  which the exact-shape check now refuses with the container's name
  in the finding. Regressions: two new catalog refusal cases (the
  operand-specific override; a second container beside the
  operator, the coverage the tool's own test used to carry), the
  four scope cases restated against the exact-shape messages, the
  tool's splice test rewritten to the anchor's own refusals (no
  reloader line; the line twice in one file — the duplicate-anchor
  case the verify round asked to stage), and a round-trip proof
  over the committed manifests themselves: the committed set minus
  the scope line, spliced, is the committed set byte-for-byte —
  regeneration reproduces exactly the committed content, the
  property a bundle bump relies on, now pinned hermetically against
  the committed bytes instead of only re-proven live at each bump.
  The review's P2, taken: the integration test's file-credential
  case asserted only a one-shot up-sample count, which a newly
  accepted target that has not emitted its first sample would also
  satisfy — the rejection is now the operator's own, read from its
  log (one line naming the skip, the monitor's namespace/name, and
  the fs-access finding, the exact shape the pinned
  resource_selector.go logs at warn level on every selection pass),
  through a bounded poll after the rule-group witness that proves a
  selection pass has run; the up-sample count stays as the end
  state the rejection leaves. The review's P3, taken: the
  unscoped-instance test cases that labeled a nil namespace
  selector "cluster-wide" are renamed to the truth (the nil
  selector selects only the instance's own namespace — the pinned
  selection code says so — and equals the render's set only
  because the instance lives in the namespace the render names, so
  it is refused as drift, not as a broadening; the empty selector
  is and stays the cluster-wide one), and the verify round's two
  carried wording P3s are folded in (the catalog-Service selector
  finding carries the facts alone, the non-match with the catalog
  pod's labels; requireOnlyMonitoringLayerFails's comment claims
  only what the assertion reads — a missing layer:monitoring
  result, not a silently skipped sibling check). Verified
  (2026-12-02): hermetic suite fresh (`-count=1`) 38 packages ok,
  `go vet` clean plain and with the integration tag, golangci-lint
  0 issues, `-race` clean on the changed packages (monitoring,
  monitoring/catalog, pin-monitoring-catalog), `make check-pins`
  exit 0 with the unchanged report (22 entries, 8 current, 5
  drifted, 0 unknown, 9 excluded — no new pins: the argument-shape
  check and the splice are repo-authored content over the same
  pinned inputs, and the committed CSV itself is untouched, not
  regenerated). Live on Docker Desktop 28.1.1, the daemon idle
  with 0 containers and 0 clusters checked before and after:
  `TestCreateWithMonitoringLayer` PASS (153.6 s — the baseline PASS
  through the CheckResults, the targetPort and selector regressions
  with their restores, the denial and input-surface drifts with their
  restores, the out-of-scope operand ignored, the file-credential
  monitor refused with the operator's own skip line witnessed
  before the one-sample end state, and the full verify PASS after
  the cleanup) and `TestCreateDefaultCountFullProfileAndVerify`
  PASS (318.3 s) with all eight layers on both clusters and the
  full verify asserting every CheckResult Pass through the scope
  checks. Mutations, each proven to bite alone via `go test
  -overlay` with the tree untouched: the catalog watch-scope
  overlay regenerated against the new check (failing at all six
  scope subtests, the two new cases included, with the converged
  world and the seam test passing under it), a new catalog overlay
  with only the operand-override loop removed (the override case
  fails at its message, the exact-shape refusal still firing —
  proving the case pins the named hazard, not just any refusal),
  and the tool overlay with the insertion removed, regenerated
  against the new splice (failing the splice test and the round
  trip); the standing verify-scope, verify-selector, and
  monitoring-config-refusal overlays re-run and still biting at
  their own subtests under the renamed cases and the trimmed
  message. Scope held: the catalog
  package's validator and its tests, the regeneration tool's splice
  and its tests, the monitoring layer's selector finding message,
  the unscoped-instance test names and comment, the integration
  test's file-credential case and result-read comment,
  docs/maintenance.md's procedure, and this record — no README, no
  pin values, no committed CSV bytes, no examples, no `.github/`,
  and the `.mutations/` overlays plus the locally built
  `assets/route-shim/route-shim` binary stay uncommitted scratch.

- **The monitoring process-shape review round** (the code review on
  the watch-scope round, one P1 on the validator's closure and one
  blocking simplicity finding on its redundant diagnostics, both
  taken with the review's two non-blocking P3s) — the P1: the
  exact-argument check read only the operator *container*'s Args,
  while the pinned OLM v0.46.0 renders the CSV's declared pod spec
  into the live Deployment verbatim (read from its
  `deploymentForSpec`: the declared spec is carried whole, the only
  mutations being labels, annotations, owner refs, the
  Subscription-config initializers, and the one env addition), so a
  CSV carrying a restartable init container — `restartPolicy:
  Always`, a native sidecar since Kubernetes 1.33 and on the v1.36
  nodes this repo serves, starting before the operator container
  and running beside it for the pod's life without stalling the
  rollout — or an explicit `command` would pass validation, be
  rendered by OLM, roll out, and be vouched for by the live
  comparison, which compares only what the accepted CSV declares:
  operator code and a watch riding a container the argument
  predicate never read. The validator (now
  `operatorProcessShapeIsPinned`) requires the pinned bundle's
  whole process shape: no init containers, the one operator
  container, the image's own entrypoint, and the three pinned
  arguments — the digest check unchanged — and the rollout check
  compares Command too, one field (the declaration is pinned to
  the entrypoint, so any live entry is an injection; semantic
  equality, so an absent field and an empty list read the same),
  never quoting the value. The blocking simplicity finding, the
  same closure from the diagnostic side: the explicit
  operand-override prefix table, its nested scan, and the deny-list
  branch are gone — the exact-argument predicate already refuses
  every one of those inputs, so one finding states the required
  shape and carries the one explanation that is not sugar (the
  operand-specific namespace flags take precedence over the allow
  list for their operand's custom resources, so no namespace
  argument may ride beside the scope), the override test case now
  asserts the refusal like every other argument-shape case instead
  of redundant dedicated wording, and enforcing the one container
  directly dropped the per-container scope loop. Regressions:
  three new catalog refusal cases (the reordered arguments — the
  verify round's carried P3, the order-sensitivity claim now staged
  instead of only probed through the public API; the restartable
  init container with the pinned image, the review's own overlay
  shape, so every image check passes and the refusal is the init
  container alone; the explicit command), the live-drift sibling
  in the rollout-proof table (an injected command on the converged
  operator Deployment, refused through the install path), and the
  argument-shape cases restated against the one finding they now
  share. The round-trip test's premise check counts the lines it
  strips instead of scanning every file twice (the review's second
  P3). Verified (2026-12-02): hermetic suite fresh (`-count=1`)
  38 packages ok, `go vet` clean plain and with the integration
  tag, golangci-lint 0 issues, `-race` clean on the changed
  packages (monitoring, monitoring/catalog, pin-monitoring-catalog),
  `make check-pins` exit 0 with the unchanged report (22 entries,
  8 current, 5 drifted, 0 unknown, 9 excluded — no new pins: the
  process-shape check is repo-authored logic over the same pinned
  inputs, and the committed CSV is untouched, not regenerated, so
  pre-existing clusters stay reusable). Live on Docker Desktop
  28.1.1, the daemon idle with 0 containers and 0 clusters checked
  before and after: `TestCreateWithMonitoringLayer` PASS (197.2 s —
  the rollout wait holding with the new Command comparison against
  the real OLM-rendered Deployment, the file-credential monitor
  refused with the operator's own skip line, the inline negative
  cases with their restores, and the full verify PASS) and
  `TestCreateDefaultCountFullProfileAndVerify` PASS (301.8 s) with
  all eight layers on both clusters and the full verify asserting
  every CheckResult Pass. Mutations, each proven to bite alone via
  `go test -overlay` with the tree untouched: the catalog
  whole-check overlay regenerated against the new function (failing
  at all nine shape subtests — the six argument cases, the init
  container, the command, and the second container — with the
  committed-catalog assembly passing under it), three new per-arm
  catalog overlays (the init check removed fails exactly the
  restartable-init case; the container-count check removed exactly
  the second-container case; the command check removed exactly the
  explicit-command case), a new waits overlay with the rollout
  Command comparison removed (failing exactly the injected-command
  case, the converged-world install passing under it), and the
  standing tool-insert-removed overlay re-run and still failing
  the splice test and the round trip; the standing verify-scope and
  monitoring-config-refusal overlays re-run and still biting at
  their own subtests; the operand-override-removed overlay is
  retired with the check it mutated. Scope held: the catalog
  package's validator and its tests, the monitoring layer's rollout
  check and its test files, the regeneration tool's round-trip
  test, docs/maintenance.md's procedure, the §13 rollout-wait
  record, and this record — no README, no pin values, no committed
  CSV bytes, no examples (stackrox `env.openshift=false` intact),
  no `.github/`, and the `.mutations/` overlays plus the locally
  built `assets/route-shim/route-shim` binary stay uncommitted
  scratch.

- **The monitoring role-binding review round** (the code review on
  the process-shape round, one P1 on the image checks' closure and
  one blocking simplicity finding on the paths the supported shape
  had already subsumed, both taken) — the P1: the reloader argument
  was only prefix-checked and the image check read membership in an
  unordered pin set, so the review passed the committed manifests
  back through `ValidateManifests` with only the reloader changed to
  the operator digest, then with both image roles swapped — both
  validated, because both digests are in the rewrite table and the
  prefix was present; assembly would accept a catalog that runs the
  reloader as the operator or injects the operator binary into every
  Prometheus pod as its config reloader, and the live rollout
  comparison takes its expectation from the accepted CSV, so it is
  not an independent role check. The fix is the slot's own pin, not
  table membership: the two rewrite-table rows are now the named
  definitions `OperatorImagePin` and `ReloaderImagePin` (`ImagePins`
  is built from them, so the regeneration table and the checks read
  one source), and the validator's new `pinnedDeploymentImages`
  reads the two known image slots directly — the operator
  container's image must be exactly the operator pin's digest, the
  reloader argument's value exactly the reloader pin's — so a
  floating reference, a foreign digest, or a role swap between the
  slots is a refusal at assembly time. The blocking simplicity
  finding, the same closure from the diagnostic side: the deployment
  shape is validated first, the nonempty deployment list included
  and the name checks folded in, and the generic membership scan is
  gone with the digest-shape pattern and the init-container
  traversal it served — the zero-container check is subsumed by the
  one-container shape, and the slot reads index the one container
  and the three arguments the shape pinned (the call order is the
  contract, stated in both doc comments and guarded by the
  no-containers case, which fails loudly if a refactor ever reads
  the slots first). Regressions: four new catalog refusal cases
  (the review's two probes — the reloader argument carrying the
  operator image, and both image roles swapped, whose want is the
  clause both slot findings carry so either arm alone refuses the
  swap and the case fails only when both slot checks are gone; the
  operator container running the reloader image; a CSV with no
  install deployments, the vacuous pass the nonempty check closes),
  the floating reloader case restaged to drift only its value
  (three arguments kept, so it reaches the slot check instead of
  the argument shape), the floating-image and foreign-image cases
  restated against the slot finding, the no-containers case moved
  beside the second-container case at the table's end (the count
  arm's two sides together, the call-order guard last), and the
  committed-images test strengthened from table membership to
  exactly the two named pins in their slots. The tool's validation
  print names the slot binding, and the integration test's
  independent read of the live operator Deployment's image names
  `OperatorImagePin` instead of `ImagePins[0]`. Verified
  (2026-12-02): hermetic suite fresh (`-count=1`) 38 packages ok,
  `go vet` clean plain and with the integration tag, golangci-lint
  0 issues, `-race` clean on the changed packages (monitoring,
  monitoring/catalog, pin-monitoring-catalog), `make check-pins`
  exit 0 with the unchanged report (22 entries, 8 current, 5
  drifted, 0 unknown, 9 excluded — no new pins: the named pins are
  the same two rows the table already carried, and the committed
  CSV is untouched, not regenerated, so pre-existing clusters stay
  reusable). Live on Docker Desktop 28.1.1, the daemon idle with 0
  containers and 0 clusters checked before and after:
  `TestCreateWithMonitoringLayer` PASS (167.3 s — the converged
  install validating through the new slot checks with the rollout
  wait holding against the real OLM-rendered Deployment, the inline
  negative cases with their restores, and the full verify PASS) and
  `TestCreateDefaultCountFullProfileAndVerify` PASS (307.4 s) with
  all eight layers on both clusters and the full verify asserting
  every CheckResult Pass. Mutations, each proven to bite alone via
  `go test -overlay` with the tree untouched: the shape whole-check
  overlay regenerated and renamed (`shape-check-removed`, was
  `watch-scope-removed`) failing all ten shape subtests cleanly and
  aborting at the eleventh — the no-containers case, whose container
  read the removed check guards, the abort itself proof the check
  is load-bearing for the reads that follow it; the init, count,
  and command per-arm overlays regenerated (the count arm failing
  the second-container case and aborting at the no-containers case
  the same way); two new per-arm slot overlays (the operator-slot
  check removed fails exactly the three cases whose only refusing
  arm is the operator slot; the reloader-slot check removed exactly
  its two) and the image-slots whole-function overlay (failing all
  six image cases and the committed-images test); the
  tool-insert-removed overlay regenerated against the tool's new
  print, still failing the splice test and the round trip; and the
  standing rollout-command-removed, monitoring-config-refusal, and
  verify-scope overlays re-run and still biting at their own
  subtests — with both mutation runners now carrying per-overlay
  targets and default patterns, closing the verify round's carried
  note: the top-level run.sh had been targeting monitoring.go for
  the waits overlay and defaulting verify-scope to a pattern that
  never reaches its subtests (a silent no-op that reads as a pass),
  and the monitoring-catalog overlays gained a runner of their own
  that runs the whole package, so a stopped-biting overlay shows a
  bare ok with zero FAIL lines. The verify-selector overlay's
  staleness stays open as before — verify.go is untouched this
  round. Scope held: the pins package's named definitions, the
  catalog package's validator and its tests, the regeneration
  tool's validation print, the integration test's image read,
  docs/maintenance.md's procedure, and this record — no README, no
  pin values, no committed CSV bytes, no examples (stackrox
  `env.openshift=false` intact), no `.github/`, no pushes, no tags,
  and the `.mutations/` overlays plus the locally built
  `assets/route-shim/route-shim` binary stay uncommitted scratch.

- **The monitoring single-pass review round** (the code review on
  the role-binding round, one blocking simplicity finding and one
  P2, both taken) — the blocking finding: the shape check and the
  slot reads traversed the same deployments in two helpers, the
  second indexing `Containers[0]` and `Args[1]` without checking
  their lengths because the first had run earlier — a contract held
  by call order and doc comments, not by the code's own shape. The
  fix is one pass: `pinnedOperatorDeployments` checks each
  deployment's process shape, then checks and collects its two
  image slots in the same loop iteration, so the slot reads' bounds
  are the checks above them, not a call order elsewhere (the
  no-containers refusal case still guards the local ordering — a
  refactor that hoists the reads above the count check fails there,
  loudly). Every refusal message, the nonempty-list refusal, the
  exact role checks and their tests, and the live Command
  comparison are unchanged; no manifest or pin-value change. The
  P2: docs/maintenance.md and the check-pins inventory's monitoring
  bundle entry directed maintainers to edit `ImagePins`, which is
  now derived from the named definitions — both name
  `OperatorImagePin` and `ReloaderImagePin` as the edit points,
  stating why: the validator binds each slot to its own pin, so
  editing only the table would not update the check. Verified
  (2026-12-02): hermetic suite fresh (`-count=1`) 38 packages ok,
  `go vet` clean plain and with the integration tag, golangci-lint
  0 issues, `-race` clean on the changed packages (monitoring,
  monitoring/catalog, pin-monitoring-catalog), `make check-pins`
  exit 0 with the unchanged report (22 entries, 8 current, 5
  drifted, 0 unknown, 9 excluded — no new pins, the committed CSV
  untouched). Live on Docker Desktop 28.1.1, the daemon idle with 0
  containers and 0 clusters checked before, between, and after:
  `TestCreateWithMonitoringLayer` PASS (151.6 s) and
  `TestCreateDefaultCountFullProfileAndVerify` PASS (285.4 s) with
  all eight layers on both clusters. Mutations, each proven to bite
  alone via `go test -overlay` with the tree untouched, each
  regenerated against the merged function as a minimal
  single-check removal: shape-check-removed (the whole shape pass
  gone) failing all ten shape subtests and aborting at the
  no-containers case with index out of range — the abort itself
  proof the count check is load-bearing for the container read
  below it; the init, count, and command per-arm overlays failing
  exactly their own case (count aborting at no-containers the same
  way); the operator-slot overlay failing exactly its three cases
  and the reloader-slot overlay exactly its two, the both-swapped
  case passing under each single arm by design and failing only
  under image-slots-removed, which fails all six image cases and
  the committed-images test; and the standing tool-insert-removed,
  rollout-command-removed, verify-scope, and
  monitoring-config-refusal overlays re-run and still biting at
  their own subtests. The verify-selector overlay's staleness stays
  open as before — verify.go is untouched this round. Scope held:
  the catalog package's validator and its test comment,
  docs/maintenance.md's procedure, the check-pins inventory's
  monitoring bundle entry, and this record — no README, no pin
  values, no committed CSV bytes, no examples (stackrox
  `env.openshift=false` intact), no `.github/`, no pushes, no tags,
  and the `.mutations/` overlays plus the locally built
  `assets/route-shim/route-shim` binary stay uncommitted scratch.

- **The monitoring ingress-boundary security round** (the security
  review on the single-pass round, one blocking P1, taken) — the
  finding: the layer's Prometheus instance serves its web API with
  no authentication behind the operator-created governing Service,
  which every pod in the cluster can dial, and the pinned operand
  v2.48.0 is an affected release of CVE-2026-42154 (the remote-read
  endpoint allocates from a snappy-declared length before
  validation; unauthenticated denial of service, upstream High,
  CVSS 7.5 AV:N/AC:L/PR:N/UI:N/S:U/C:N/I:N/A:H). The preferred
  remedy — a fixed, digest-pinned release compatible with the
  pinned operator — does not exist: the operator v0.70.0's
  compatibility matrix (read from its source at the tag) tops out
  at the pinned 2.48.0 itself, and the advisory's fixed releases
  are 3.5.3 and 3.11.3 only, both outside the matrix and both
  postdating the operator pin by a year; the 2.x line has no fix.
  The boundary the advisory's own workaround names is what shipped:
  a NetworkPolicy in `openshift-monitoring` selecting the governing
  Service's own pod selector (`app.kubernetes.io/name: prometheus`,
  read from the pinned operator's `makeStatefulSetService` — the
  pods the affected listener is reachable through are exactly the
  pods the policy bounds) and allowing ingress only from the live
  nodes' addresses, each node's InternalIP and its pod-CIDR gateway
  as single-host CIDRs read from the cluster at apply time (the
  kubelet's probes and the apiserver's service proxy are the two
  node-local processes that must keep reaching the listener; a node
  missing either address is a loud refusal, not a skipped entry).
  Enforcement was established first-hand before the design was
  committed: on a minimal kind cluster, a default-deny selecting one
  pod blocked a cross-namespace client both through its Service and
  by direct pod IP, while the apiserver's service proxy answered
  and the kubelet's liveness probes kept the pod Ready — and
  kindnet's mechanism was read from the node's nftables table: the
  `kindnet-network-policies` table queues pod-destined traffic to a
  userspace verdict while `meta skuid 0 accept` exempts the node's
  own root processes (the kubelet and the apiserver), so the node
  paths survive regardless of the allow list and the ipBlock
  entries are the portable form of the rule rather than the
  load-bearing one on this substrate. The boundary is applied with
  the proof objects, before the instance exists, so no Prometheus
  pod is ever scheduled outside it; the rule carries no port filter
  (the node's processes are trusted, and a port list would couple
  the boundary to the operand's probe ports for no security gain —
  a coupling the reviewer would have to justify against nothing).
  The closure is proven live on every create and every verify, not
  merely rendered: the layer's own exporter image gained a dial
  mode (the route-shim `fetch` precedent — the cluster's own local
  image, pull policy Never, stdlib-only), and the probe runs it as
  a throwaway pod in the workload namespace outside the bounded
  one — first a control dial to the exporter's own Service (the
  instrument check: a probe that cannot connect anywhere
  certifies nothing), then the verdict dial to the governing
  Service's web port, required to fail as a policy verdict
  (`i/o timeout` or `connection refused` — never a name that does
  not resolve, which is a broken probe, and never a connection,
  which is the security finding itself); both pods are removed with
  UID-preconditioned deletes and confirmed removal, the
  scc-admission transient-probe precedent, and a leftover from an
  interrupted run is cleared at the next probe's start (the probe's
  leftovers are inert finished pods, not exposures — the route-shim
  age-gated sweep's machinery is not warranted, and a name
  collision with a concurrent run fails loudly at the wait, never
  with a wrong verdict). Verify gained the shape findings for the
  same contract — the policy present, selecting the governing
  Service's pod set, policing Ingress, and allowing exactly the
  live nodes' addresses (a broadened or foreign CIDR is the hole; a
  source set disagreeing with the live nodes either has the hole or
  would starve a node's own probes) — beside the live probe that
  runs after the problems gate, and the exporter image read in
  Verify is the locally derived `imageRef()`, so a drifted
  deployment fails before the probe could run against an image the
  cluster does not carry. The fidelity record states what the
  boundary is not: real OpenShift authenticates the platform
  Prometheus's web endpoint (the bearer token
  `cluster-monitoring-view` grants) where this substrate bounds the
  same endpoint at ingress, because nothing in the layer can stand
  in front of the listener the way OCP's serving machinery does;
  whoever can write a NetworkPolicy in `openshift-monitoring` can
  re-open what the boundary closed (the namespace is the trust
  boundary, the same truth the tenant-selector paragraph records);
  and a pod that could spoof a node's source address would pass
  the allow list — pod-level privileges this substrate's own
  workloads do not carry, the standard residual risk of an ipBlock
  allow list. The check-pins inventory's monitoring operand entry
  now carries the advisory the crane entries' style records
  (reassess at every bump; a bundle bump whose matrix includes a
  fixed release should take it and record whether the boundary
  stays), and the root README's layer table states the boundary
  and its live proof beside the layer's other claims. One carried
  note closed: the verify-selector overlay's staleness — verify.go
  changed this round, so all twelve standing `verify-*` overlays
  and `monitoring-config-refusal` (a full copy of the changed
  monitoring.go) were regenerated against the current files as
  minimal single-check removals, each re-proven to bite at exactly
  its own subtests with the converged world passing under every
  one. Regressions: seven Verify refusal cases (the boundary gone,
  selecting another pod set, not policing ingress, a foreign CIDR,
  a missing node address, a pod source, and a node the allow list
  never covered), the probe's verdict cases through both the public
  Verify and the install path (the verdict dial connecting, a
  failure that is not a policy verdict, the control dial broken,
  and a probe pod that never finishes), the source computation's
  shapes and refusals (single-host CIDR forms, the sort, the
  de-duplication, the missing-InternalIP, missing-pod-CIDR, and
  empty-node-list refusals), the rendered policy's shape, the
  install-path assertion that the boundary is among the applied
  objects, and the integration suite's boundary section — the
  policy's shape read independently against the live node list, a
  benign dialer pod (the exporter image, dial mode) proving the
  control connects and the governing Service's web port refuses,
  and the drift negative: the policy deleted FAILs layer:monitoring
  through the CheckResults naming the gone finding, restored it
  PASSes again. The fake apiserver gained what the probe needs —
  POST and DELETE handling (a create stores under its own name
  with a UID the cleanup's preconditions read; a delete removes
  the stored object and any fixed GET response, the apiserver's
  own 404-after-delete semantics), a registered-answer kubelet for
  created probe pods (a created pod with an answer lands in its
  terminal phase with its dial log; one without never finishes),
  and the nodes list — and its client builder now sets the JSON
  content type the way RESTConfig does for real kubeconfigs, the
  first typed-clientset request body in the layer's tests having
  arrived as protobuf otherwise. The exporter image's content hash
  rolled with the dial mode (the hash is the build context's). No
  new pinned input: the policy and the probe are repo-authored
  content. Verified: hermetic suite fresh (`-count=1`) 38 packages
  ok, `go vet` clean plain and with the integration tag,
  golangci-lint 0 issues, race ok on the changed packages
  (monitoring, monitoring-exporter), `make check-pins` exit 0 with
  the unchanged 22-entry report (8 current, 5 drifted, 0 unknown,
  9 excluded). Mutations, each proven to bite alone via `go test
  -overlay` with the tree untouched, each failing at exactly its
  own subtests with the converged world passing under every one:
  the new verify-boundary (the shape findings compiled out, failing
  the seven boundary refusals), the new boundary-verdict-removed
  (the verdict dial's discrimination removed, failing the
  connecting and not-a-policy-verdict cases through Verify and the
  open-boundary case through the install path, the control-dial
  and leftover cases still passing under it), the new
  boundary-apply-removed (the policy dropped from the applied set,
  failing the install-path assertion), and the twelve regenerated
  `verify-*` overlays plus the regenerated
  `monitoring-config-refusal` and the standing
  `rollout-command-removed` re-run and still biting at their own
  subtests. Live on Docker Desktop 28.1.1, the daemon idle with 0
  containers and 0 clusters checked before and after:
  `TestCreateWithMonitoringLayer` PASS 300.6 s — the create
  building and loading the rolled exporter image, the layer's
  boundary probe holding on the real cluster (the control dial
  connecting, the governing Service's web port refusing the
  workload-namespace dialer), the inline negative cases with their
  restores including the new boundary-deleted FAIL and restore
  PASS, and the test's own dialer pair confirming the refusal
  independently of the layer's probe — and
  `TestCreateDefaultCountFullProfileAndVerify` PASS 356.3 s with
  all eight layers on both clusters and the full verify asserting
  every CheckResult Pass, the boundary probe included on each, no
  leftover clusters or containers after. Scope held: the monitoring
  layer's render, Verify, install, and package doc, the new
  boundary probe, the exporter's dial mode and its tests, the test
  fakes, the integration test's boundary section, the check-pins
  inventory's operand entry, the root README's layer-table row, the
  §13 design and fidelity records, and this record — no pin values,
  no committed CSV bytes, no examples (stackrox `env.openshift=false`
  intact), no `.github/`, no pushes, no tags, and the `.mutations/`
  overlays plus the locally built `assets/route-shim/route-shim`
  binary stay uncommitted scratch.

- **The monitoring boundary review round** (the code review on the
  ingress-boundary round c1aa0c2, changes requested — three P1s and
  a blocking simplicity finding, all taken) — the findings, each
  grounded in the committed code: the boundary policy was applied
  appended after the proof objects, whose last item is the Prometheus
  CR, while `kube.Client.Apply` writes in slice order, so an operator
  could begin reconciling before the policy existed and a failed
  policy write did not prevent the CR write — contradicting the
  stated install invariant; the probe's pre-clean force-deleted any
  pod holding either fixed probe name with neither an ownership check
  nor a UID precondition, so Verify could delete a workload it did
  not create; and the shape check ignored selector expressions and
  skipped ingress rules carrying no sources — a rule with no `from`
  matches every source, so the check could PASS a wide-open policy —
  while the probe accepted any log containing "i/o timeout",
  including a DNS lookup timeout's raw error text, certifying closure
  before any TCP attempt. The simplicity finding: the node and
  pod-CIDR discovery had no demonstrated requirement on this
  substrate — the reviewer's own live test on the pinned kind node
  image showed a plain default-deny blocking a benign client through
  the Service and the pod IP while the authenticated API proxy
  answered and the workload stayed Ready with zero restarts. What
  shipped: the boundary is now a selector-scoped default-deny — the
  governing Service's pod selector, the Ingress policy type, and no
  ingress rule at all (any rule is an allowance, and one with no
  `from` matches every source) — and the whole node-source machinery
  (`nodeIngressSources`, `hostPrefix`, `podCIDRGateway`, the nodes
  list in the fake apiserver, and their tests) is gone: the
  node-local paths survive the deny because kindnet exempts the
  node's root processes, the behavior the previous round read from
  the node's nftables table and this round's default-deny re-proves
  live on every run. The policy is applied in its own apply before
  the proof objects' apply, so the Prometheus CR cannot be written
  before the policy object exists and a failed boundary apply writes
  no proof object at all — with the object-order truth stated
  honestly (the object's presence is not its enforcement; the CNI
  programs the rule in its own time, and the live probe after the
  instance is available is what proves the listener closed). The
  probe is one pod, not two: a generated name (`monitoring-boundary-`
  completed by the apiserver, so no run can collide with a pod
  another run or workload holds), run in the workload namespace,
  carrying both dials so they share one pod's networking — the
  control dial to the exporter's own Service and the verdict dial to
  the governing Service's web port. The arbitrary pre-deletion is
  gone entirely: the probe never deletes anything it did not create,
  the wait is bound to the created pod by UID (a name whose holder
  was replaced mid-wait is a loud refusal, never a verdict read from
  a foreign pod), and the cleanup is the UID-preconditioned,
  read-confirmed delete of the one created pod. The dial mode's
  protocol now distinguishes target resolution from TCP outcomes:
  each dial resolves its target first and dials the resolved
  address, printing one classified line (`control`/`verdict` plus
  `connected`/`timeout`/`refused`/`resolve-failed`/`error`), and the
  Go side reads the classes from the parsed lines, never from raw
  error text — a DNS timeout reads "i/o timeout" in its raw error
  but classifies `resolve-failed`, a broken probe and never a policy
  verdict; the classifier's DNS check is positional defense (the
  probe dials a resolved IP) and the exporter's unit test pins the
  timed-out lookup's classification directly. Verify's shape check
  reads the complete intended shape: the whole selector (labels
  equal to the governing Service's and no expressions — either half
  can broaden the selected pod set), Ingress among the policy types,
  and zero ingress rules. Regressions: the boundary shape cases
  restated for the default-deny (gone, another pod set, selecting
  through expressions, not policing ingress, an allow rule, and a
  rule with no source — the review's own false-PASS probe), the
  probe's verdict cases through both Verify and the install path
  (connecting, resolve-failed with the raw i/o timeout text staged
  in the line, a non-verdict error class, a broken control dial, a
  crashed pod, and a never-finishing pod), the install-path
  assertions (the boundary apply's request order ahead of the
  Prometheus CR, and no CR or exporter Deployment written when the
  boundary apply fails — the fake apiserver gained a staged-PATCH
  failure for exactly that), and the data-loss regression the review
  asked for: an unrelated pod in the workload namespace — including
  one holding each of the old fixed probe names — survives the probe
  untouched, asserted both by the recorded calls and by re-reading
  the pods. The integration test's independent dialer became the
  review's benign client over both exposure paths: one dialer pod
  per path (the governing Service, and the Prometheus pod's own IP
  read from the cluster), each running the two-dial protocol and
  required to connect its control and be refused its verdict. The
  carried P3s taken: the new narrative comments rewritten tight, and
  the `pinnedOperatorDeployments` comment in catalog.go shortened to
  its non-obvious rationale. The fake apiserver's create path now
  completes generated names server-side (the apiserver's own
  completion) and keys the registered kubelet answers on the pod's
  generateName; the nodes resource is gone from its discovery with
  the read that used it. The exporter image's content hash rolled
  with the dial mode. No new pinned input — the policy and the probe
  remain repo-authored content. Verified: hermetic suite fresh
  (`-count=1`) 38 packages ok, `go vet` clean plain and with the
  integration tag, golangci-lint 0 issues (the integration-tagged
  run's one QF1001 in lifecycle_test.go predates this round, present
  at HEAD), race ok on the changed packages (monitoring,
  monitoring-exporter), `make check-pins` exit 0 with the unchanged
  22-entry report (8 current, 5 drifted, 0 unknown, 9 excluded).
  Mutations, each proven to bite alone via `go test -overlay` with
  the tree untouched, each failing at exactly its own subtests with
  the converged world passing under every one that leaves it
  passing: the regenerated `boundary-apply-removed` (the boundary's
  apply call gone, failing the converged install's applied-set and
  order assertions and the new stops-on-failure test), the
  regenerated `boundary-verdict-removed` (the verdict discrimination
  gone with the control check kept, failing the connecting,
  resolve-failed, and non-verdict cases through Verify and the
  open-boundary case through the install path, the control-dial case
  still passing under it), the regenerated `verify-boundary` (the
  shape findings gone, failing all six boundary shape cases), and
  the twelve regenerated verify-* overlays plus the regenerated
  `monitoring-config-refusal`, the regenerated monitoring-catalog
  overlays (catalog.go's comment changed), and the standing
  `rollout-command-removed` and `tool-insert-removed` re-run and
  still biting at their own subtests. Live on Docker Desktop 28.1.1,
  the daemon idle with 0 containers and 0 clusters checked before
  and after: `TestCreateWithMonitoringLayer` PASS 277.7 s with the
  final tree — the create building and loading the rolled exporter
  image, the boundary applied in its own apply ahead of the proof
  objects (the log order visible), the layer's one-pod probe holding
  on the real cluster, the test's own dialers refused over both the
  governing Service and the pod IP with their control dials
  connecting, the inline negative cases with their restores
  including the boundary-deleted FAIL and restore PASS — and
  `TestCreateDefaultCountFullProfileAndVerify` PASS 363.3 s with all
  eight layers on both clusters and the full verify asserting every
  CheckResult Pass, the boundary shape findings and live probe
  included on each, no leftover clusters or containers after. Scope
  held: the monitoring layer's render, install, Verify, package doc,
  and boundary probe, the exporter's dial mode and its tests, the
  test fakes, the integration test's boundary section, catalog.go's
  comment, the root README's layer-table row, the §13 design and
  fidelity records, and this record — no pin values, no committed
  CSV bytes, no examples (stackrox `env.openshift=false` intact), no
  `.github/`, no pushes, no tags; the `.mutations/` overlays plus
  the locally built `assets/route-shim/route-shim` binary stay
  uncommitted scratch.

- **The boundary verdict-protocol round** (a standing simplification
  — no review input exists for this round, and unlike every prior
  round of this layer none is cited, because none was given: the
  probe's verdict read carried two protocols where one suffices, and
  that is the whole origin) — the verdict was the pod-log API read:
  the layer waited for the probe pod to finish, then streamed the
  pod's log and parsed the classified protocol lines, re-deriving in
  Go the discrimination the dial mode had already performed — the
  exporter prints its classified lines and exits zero only over a
  held boundary, so the parse read back what the process had
  already decided, through a second API the refusal paths then had
  to wrap (a log read that fails is its own error class, and a
  crashed pod's missing protocol lines needed their own refusals).
  What shipped: the verdict is the dial container's termination
  result, read from the same UID-checked pod the wait polled — exit
  code zero (the exporter exits zero only after the control dial
  connected and the verdict dial failed as a dropped or rejected
  connection) is the pass, and every other exit is a refusal naming
  the container, its exit code, and its termination message; the
  probe container runs with `TerminationMessagePolicy:
  FallbackToLogsOnError`, so the kubelet puts the probe's own log
  tail — the classified protocol lines, the exporter's words for
  which dial failed and how — into the termination message the
  refusal surfaces: a message naming the verdict dial connected is
  the boundary open, the security finding itself; one naming a
  resolution failure is a broken probe. The layer re-classifies
  nothing and never reads the pod's log API: one verdict protocol,
  the exit code. The classified lines stay printed — the
  integration test's independent dialers parse them over both
  exposure paths, and the exporter's own tests pin them — so the
  lines remain the probe's diagnostics while the exit code carries
  the verdict. A pod that finished with no termination result for
  the dial container certifies nothing: a loud refusal, the
  broken-status shape the old log read could not even express. The
  exporter's `lookupHost` and `dialTCP` became injectable vars so
  its tests stage resolution and dial outcomes hermetically (on
  loopback every port accepts or refuses, so a dropped packet's
  silence has no local form, and a resolution failure must not
  depend on the host's resolver): the held boundary's verdict dial
  is staged as the deadline's own timeout error with the deadline it
  ran under recorded — the bound is what ends a dropped packet's
  silence in the pod — and the open-boundary, broken-instrument,
  verdict-resolution-failure, non-verdict-failure, and refused
  shapes are staged the same way, the staged lookup's DNS timeout
  being the raw-"i/o timeout" false-PASS probe the boundary rounds
  pinned, now staged where the classification lives — and the old
  real black-hole dial (a TEST-NET address waited out under a
  shortened deadline) is gone with it: the staged error is the same
  shape the deadline produces, and the real packet drop stays where
  it can be produced, the live monitoring slice. The layer's cases
  follow the exit code: the fake apiserver's kubelet derives the
  terminal phase from the registered exit code the way the real one
  does (zero is Succeeded, anything else Failed) and leaves the
  message its log would, the verdict cases through both the public
  Verify and the install path stage the answer as exit code plus
  message with the refusals naming the failing dial exactly as the
  exporter words it, the no-termination-result case and the new
  foreign-pod-holder wait case sit beside them, the layer's old
  non-verdict-error case moved to the exporter's tests where the
  classification lives (the layer sees only the exit code), and a
  new install-path assertion pins the `FallbackToLogsOnError` policy
  itself — without it a live refusal names only the exit code, and
  which dial failed stays in a log nobody reads. Regressions: the
  exporter's dial cases restated for the seams and the exit code
  (the held boundary with its recorded deadline, the open boundary,
  the broken instrument, the verdict dial's resolution failure with
  the raw i/o timeout text, the non-verdict failure, and the refused
  verdict, each with the printed lines asserted beside the exit),
  the layer's Verify cases restated for the exit code (the verdict
  dial connecting, the verdict dial's target never resolved, the
  control dial not connecting, the pod finished without its dial's
  result, the pod crashed before reporting), the install-path cases
  (the open boundary failing the install through the message the
  termination carries, the FallbackToLogsOnError shape, the
  unrelated workload pod never deleted, the never-finishing probe
  pod), the wait's foreign-pod-holder case, and the fake apiserver's
  kubelet answer shape (exit code, message, and the no-result flag,
  with the generated-name creates kept aside for the pod-shape
  assertions because the cleanup's delete removes the pod from the
  store). The exporter image's content hash rolled
  with `main.go` (HEAD `sha256-9d1294b6…`, this round
  `sha256-effae2af…`, the hash being the build context's). No new
  pinned input — the probe remains repo-authored content. Verified:
  hermetic suite fresh (`-count=1`) 38 packages ok, `go vet` clean,
  golangci-lint 0 issues on the changed packages, race ok on the
  changed packages (monitoring, monitoring-exporter), `make
  check-pins` exit 0 with the unchanged 22-entry report (8 current,
  5 drifted, 0 unknown, 9 excluded). Mutations, each proven to bite
  alone via `go test -overlay` with the tree untouched, each
  failing at exactly its own subtests: the regenerated
  `boundary-apply-removed` (the boundary's apply call gone, failing
  the converged install's applied-set and order assertions and the
  stops-on-failure test), the regenerated `boundary-verdict-removed`
  (the exit-code refusal removed, failing the connecting,
  never-resolved, control-dial, and crashed-pod cases through Verify
  and the open-boundary case through the install path, the
  no-termination-result case still passing under it because the
  wait refuses that shape), and the regenerated
  `monitoring-config-refusal` (a full copy of the changed
  monitoring.go, failing the retained-Subscription-config case).
  Live on Docker Desktop 28.1.1, the daemon idle with 0 containers
  and 0 clusters checked before, between, and after:
  `TestCreateWithMonitoringLayer` PASS 278.9 s — the create building
  and loading the rolled exporter image (the new hash in the log),
  the boundary applied in its own apply ahead of the proof objects
  (the log order visible), the layer's one-pod probe holding on the
  real cluster through the exit-code verdict, the test's own
  dialers refused over both the governing Service and the pod IP
  with their control dials connecting, and the inline negative cases
  with their restores including the boundary-deleted FAIL and
  restore PASS — and `TestCreateDefaultCountFullProfileAndVerify`
  PASS 341.8 s with all eight layers on both clusters and the full
  verify asserting every CheckResult Pass, the boundary shape
  findings and live probe included on each, no leftover clusters or
  containers after. Scope held: the exporter's dial mode and its
  tests, the monitoring layer's boundary probe, Verify's doc
  comment, the layer's test files, the §13 design paragraph this
  round restated, and this record — no pin values, no committed CSV
  bytes, no examples (stackrox `env.openshift=false` intact), no
  `.github/`, no pushes, no tags; the `.mutations/` overlays plus
  the locally built `assets/route-shim/route-shim` binary stay
  uncommitted scratch.

### The pins inventory, docs, and budget round (the ocpmode item's increment 5)

- Six new check-pins inventory entries, every pin value read from
  the enforcing code. Three wired: the monitoring crane (the
  go-containerregistry listing walk over the layer's own copy,
  `checkCraneAgainst`), the monitoring catalog server image (the
  quay.io same-tag rule, the same read the Strimzi opm entry runs —
  the two layers pin the same operator-registry release today and
  carry independent constants), and the monitoring Prometheus
  operand image (the same rule over the reference composed from the
  digest pin and the tag the pin records for the check; the signal
  is same-tag digest change only, because the operand version
  follows the operator's compatibility matrix at the pinned bundle —
  a newer Prometheus release is the bundle bump's signal, not this
  entry's). Three excluded: the monitoring bundle and CSV image
  digests (the Strimzi shape — the bundle digest is the
  operatorhub.io catalog's beta channel head, digest-only, a
  multi-gigabyte read the weekly check does not make, and the CSV
  image digests ride it as one unit, bound to the committed
  manifests at assembly time in both directions and re-derived by
  `make pin-monitoring-catalog`, which re-resolves every floating
  tag and refuses one that moved under its pin) and the route-shim
  and monitoring builder images. The builder exclusions are
  per-pin, the recorded decision on the round's one open shape
  question: each pin is its own layer's constant, deliberately
  independent (same value today, bumpable alone), and the
  inventory's rule maps every pinned input to its enforcing file —
  one shared entry would blur which bump procedure each of the
  three carries. The report now reads 22 entries, 13 wired checks;
  live (2026-12-02) it classifies 8 current, 5 drifted, 0 unknown,
  9 excluded, exit 0 — the fifth drift is the monitoring crane
  entry's copy of the crane newer-release advisory the CO proof's
  and Strimzi's crane entries already carry (the pin is a set, not
  a race; the GO-2026-6865 reassessment is named in the bump line).
- The README fidelity lines, root and Strimzi only. The root
  Known-limitations entry now states the reachability truth: the
  Route API is served and a Route carries real reachability (a shim
  controller programs a NodePort Service behind each admitted
  Route, selecting the Route's backend, reachable on the cluster
  node's address) but it is not openshift/router — no router-side
  TLS termination (`edge` refused, `reencrypt` admitted with
  passthrough semantics so the client sees the backend's own
  certificate), the published host a name no DNS resolves, and
  nothing standing between Route creation and exposure the way the
  router's admission and cluster network policy do. The Strimzi
  README's two sections carry the same truth plus the example's own
  scope: the shim's default watched namespace is the consumer-
  neutral `default`, not the example's `strimzi`, and the example
  does not broaden it; the cross-cluster listener stays `nodeport`
  because the replication proof needs dialable advertised
  addresses. The root's
  `env.openshift: false` line about the StackRox example stays —
  the pin is unchanged, the recorded follow-up decision.
- docs/maintenance.md gained the monitoring-catalog bump procedure
  (the bundle, CSV version, ImagePins, and operand move together;
  `CatalogServerImage` reties only when the OLM release moves;
  `CraneVersion` bumps alone expecting byte-identical output) and
  the three-builder entry (the scc-admission, route-shim, and
  monitoring Docker Hub builder pins move with go.mod's Go version;
  the route-shim and monitoring tags derive from the build context,
  so a bump rolls the built image).
- §5.2 re-measured with all eight layers (2026-12-02, Docker
  Desktop 28.1.1, the daemon idle before each run): create 279 s
  cold and 273 s warm for the default 2-cluster full-profile run —
  cold and warm converged, because the dominant cost now sits
  inside the ephemeral node containers (every fresh node pulls the
  OLM, prometheus operator, reloader, and Prometheus images into
  its own containerd); three full clusters 239 s; a minimal pair
  52 s; a no-op re-run 20 s; verify 27 s; delete ~1 s; the cold
  integration suite 26.5 min (all 16 top-level tests PASS,
  1591 s). Idle: ~1.8–2.0 GiB RAM and 8–20 % of one CPU per node
  container (the monitoring stack roughly doubled the six-layer-era
  ~1 GiB), ~1.8 GB in-node containerd per node, the three local
  layer images ~43 MB. §5.1's suite duration updated to match.
- The OLM release-manifest fetch's bounded retry, folded into this
  increment (the increment text already carried it; one gated
  unit): `fetchManifestWithRetry` follows the route-shim fetch
  mode's pattern — one window bounds the whole sequence, attempts
  spaced, deadline-aware (the window's deadline is the attempt's
  context, so a final attempt started just before the deadline
  cannot spend a request timeout beyond it) — widened by one
  recorded difference: the fetch mode retries dial failures only,
  because there an HTTP answer is a verdict, while the observed
  create failures were delivered statuses (the GitHub CDN
  `618 jwt:expired`, §10's Strimzi-gate observation and one more
  within the week, each failing a run ~28 s in with the half-built
  cluster deleted), so a dial-only rule would not cover them. The
  retry set: dial failures, 408, 429, the 5xx class, and 618 (the
  observed nonstandard status, outside both classes). Retrying a
  delivered GET is safe because the GET is idempotent and every
  200 answer is verified against the reviewed digest before
  anything is applied. `kube.FetchManifest` now returns a typed
  `StatusError` carrying the code, so the classification reads the
  structure, not the message; the error text is unchanged.
- One house convention surfaced by the round and is now the
  overlays' rule: mutation overlays never live in the tree as
  `.go` files — the compliance proof's import-boundary test walks
  every `.go` file in the repository, and an overlay that copies a
  file importing the proof fails the suite from scratch space. The
  overlays carry a `.mutation` suffix and the runner copies each
  to a real `.go` file in its throwaway overlay directory.
- Verified (2026-12-02): the hermetic suite fresh (`-count=1`)
  passes, 38 packages, golangci-lint reports 0 issues, `go vet` is
  clean plain and with the integration tag, the changed packages
  (olm, kube, check-pins) pass under `-race`, and `make check-pins`
  exits 0 with the live report above. Eight mutations, each proven
  to bite alone via `go test -overlay` (the working tree
  untouched): in check-pins, the Prometheus composition without the
  tag fails the compose test; the tagless-image guard removed fails
  the refusal test's message; the monitoring opm entry's wired
  check dropped fails the wired-list and run-level report tests;
  the bundle exclusion reason weakened fails the exclusion-shape
  test. In the olm layer, the retry compiled out fails the
  transient-recovery and bounded-window tests; 618 dropped from the
  retry set fails them plus the classification case; the dial rule
  dropped fails the dial classification case; the window unbound
  (the sequence's context never times out) hangs the bounded-window
  test to its timeout — the window is the only thing that
  terminates a never-clearing transient. Live on Docker Desktop
  28.1.1 (the daemon idle, 0 containers, checked before and after
  each run): the full integration suite once over the whole tree —
  all 16 top-level tests PASS, 1591 s, no leftover clusters or
  containers — and after the OLM retry landed, `TestCreateWithOLMLayer`
  PASS (39.6 s, the release fetch through the retry path against
  real GitHub) and `TestCreateDefaultCountFullProfileAndVerify`
  PASS (266.5 s) with all eight layers on both clusters, no
  leftovers after. The stackrox example's `env.openshift: false`
  pin verified intact (examples/stackrox/helm.go). Scope held: the
  check-pins tool and its tests, the olm fetch path and its tests,
  the kube StatusError, the two READMEs' fidelity lines,
  docs/maintenance.md, §5.1, §5.2, the §7 checkboxes, and this
  record — no workflow config, no `.github/`, no example code
  changes, no new layers.
