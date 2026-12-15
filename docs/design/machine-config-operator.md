# 15. Machine Config Operator layer — design record (§15)

Condensed from the PLAN.md §15 design record (2026-12-15); § numbering preserved for cross-references. History: docs/agent-worklog/machine-config-operator.md.

## Problem and stance

A consumer that *discovers node roles* in OpenShift mode needs the
machineconfiguration.openshift.io/v1 API plus real MachineConfigPool
objects. StackRox Sensor's compliance node-role discovery (ROX-34167,
gated on the Sensor by `ROX_COMPLIANCE_CUSTOM_NODE_ROLES`, default
off) lists MachineConfigPools and maps pool-selector role keys to
scan roles, reading only the pool objects.

The stance, settled with the user: reuse the real operator through
the service-ca round's rendered-manifests pattern, never a
reimplementation or a stub. The CVO-less probe produced the verdict:
the real machine-config-operator runs CVO-less and serves the pool
contract. The probe's machinery became the layer
(`internal/layers/machineconfig`, name `machine-config`, registered
after service-ca — its operand pods mount the serving-cert secrets
the service-ca signer mints — and before route-shim).

## Design

### Pins and sources

- Operator: `github.com/openshift/machine-config-operator` at commit
  `aa5d2b3b4a7c359c49b701a271b2acca44a1edf7` — the OKD/SCOS tracked
  payload's machine-config-operator component commit
  (`5.0.0-okd-scos.10`, probed 2026-12-15).
- Image:
  `quay.io/okd/scos-content@sha256:8726f93de442a4676fb66222c0e47c91ccefdb26be758005510285901ad44626`
  — the payload component's digest: a single-arch linux/amd64
  manifest, anonymously pullable. One image serves every operand:
  the 5.x MCO stopped shipping separate controller/daemon/server
  images, so the operator Deployment this layer applies and the
  controller, daemon, and server the operator self-applies all run
  it.
- Sidecar:
  `quay.io/brancz/kube-rbac-proxy@sha256:bb7c6fbfbb00cc2892e97fd102b8f01eb19eef09ce216385a7cf68ea7a9e7fac`
  (the v0.23.1 tag's linux/amd64 platform manifest — the tag's
  manifest-list digest is recorded beside it in pins.go) — the
  metrics sidecar the operator renders into its controller and daemon
  operand pods (the server DaemonSet carries none) and into every
  rendered node MachineConfig's on-node kube-rbac-proxy-crio pod. See
  Decisions for why this is neither the origin image nor the payload
  component.
- Payload version: `internal/payload.Version`
  (`5.0.0-okd-scos.10`), one constant shared with the service-ca
  layer. It rides the Deployment's `--payload-version` and
  RELEASE_VERSION env, the images.json and os-image ConfigMaps'
  releaseVersion, and the FeatureGate status entry's version. The
  operator compares by string equality throughout and refuses an
  images.json or os-image ConfigMap whose version differs from its
  own.

The eight committed sources are the pinned commit's `install/` files
(the CVO payload manifests), verbatim in the CVO's filename order:
the cluster-reader ClusterRole, the seven namespaces (the operator's
own plus the six on-prem platform infra namespaces — inert on
platform None, kept because excluding documents inside a file is a
worse edit than keeping them), the RBAC, the five Services (the
controller and daemon Services carry serving-cert annotations the
service-ca layer's signer honors), the images.json ConfigMap, the
operator Deployment, the os-image ConfigMap, and the ClusterOperator.

The render's rewrites are anchored, counted, and refused when an
anchor moves:

- the Deployment: the two floating image refs (the container image
  and the `--operator-image` arg) become the operator pin, and the
  two version sites (`--payload-version` and the RELEASE_VERSION
  env) become PayloadVersion.
- the images.json ConfigMap: the releaseVersion matched, the two
  running images pinned (`machineConfigOperator`, `kubeRbacProxy`),
  and every on-prem-only image emptied — nothing on platform None
  renders or pulls them, and empty is the honest statement where the
  alternative is a fake URL.
- the os-image ConfigMap: the releaseVersion matched, the OS image
  fields emptied (no public coreos image exists to pin, an empty
  osImageURL is the operator's own "do not touch the OS" value, and
  with the daemon down nothing reads it anyway).
- the ClusterOperator: the upstream status stub stripped — it
  carries name-less relatedObjects entries the real CRD refuses, and
  the operator's own status controller owns the whole status from
  its first sync. Spec-only is what a real cluster's object starts
  as.

A test proves rendering the committed sources reproduces the
committed asset byte-identically. `SourceDigests` pins every source
file's SHA-256.

Excluded, with reasons: the vSphere CredentialsRequest (the
cloud-credentials machinery is absent CVO-less, and platform None
needs no cloud credentials), `image-references` (replaced by digest
pinning, the service-ca precedent), the four `0000_90_*` monitoring
manifests (metrics-scraping plumbing, not the pool contract), and
the `0000_90` deletion manifest (upgrade-migration deletions — a
fresh install has none of the old objects).

The pools' rendered MachineConfig names move with the
kube-rbac-proxy pin and the FeatureGate gate set, deterministically:
every role's base MachineConfig embeds the sidecar image (its
on-node kube-rbac-proxy-crio pod), and the ControllerConfig embeds
the gate set. Same pin and same gates produce byte-identical rendered
names across runs.

### CRD prerequisites

Thirteen CRDs from the repo's pinned openshift/api module, owned by
the openshift-api-crds layer's CRDSources table:
machineconfigpools, machineconfigs, controllerconfigs,
kubeletconfigs, containerruntimeconfigs, machineosconfigs,
machineosbuilds, pinnedimagesets, machineconfignodes,
internalreleaseimages, machineconfigurations, dnses, nodes. Each
entry is demanded by an informer set — the operator's, the controller
operand's (the node controller blocks its whole queue without
machineosbuilds), or the operator's live MachineConfigNode list.
osimagestreams is deliberately absent: its informers are gated behind
the OSStreams feature, which the FeatureGate entry registers
disabled.

Three of the thirteen belong to other groups, so the layer's errors
call them the operator's CRD prerequisites, never "the
machineconfiguration CRDs". A hermetic test pins the layer's
`requiredCRDs` against `CRDSources` so the two tables cannot drift
apart silently.

### CVO-less preconditions

Each was read from the pinned source first, then confirmed live:

1. `openshift-machine-api` — the operator's per-pool userdata
   Secrets land there, and its first run degraded naming exactly this
   missing namespace.
2. `openshift-config/pull-secret`, an empty dockerconfigjson Secret —
   the controller operand's template controller fails its whole
   ControllerConfig sync without it. This substrate pulls public
   images with no credentials, which is what an empty auths map
   states. The layer never overwrites or adopts a foreign secret:
   `ensurePullSecret` is create-only, an existing secret is accepted
   exactly when it is the empty fixture (a re-run's own write), and
   anything else is refused without quoting its data. Upstream embeds
   the secret verbatim in every node's MachineConfig ignition, so
   overwriting would destroy a real credential and adopting would
   smuggle unknown bytes into that ignition.
3. The Infrastructure status's `apiServerInternalURI` (the JSON
   spelling — the Go field is APIServerInternalURL), written live from
   the kubernetes Service's ClusterIP — every role's base
   MachineConfig renders it through urlHost/urlPort, which error on
   an empty URL.
4. Network/cluster carrying the cluster's real service CIDR
   (10.96.0.0/12, kind's default, never overridden by this provider)
   — the ControllerConfig assembly derives the cluster DNS IP from
   it and refuses an empty one.
5. DNS/cluster — the assembly embeds it, and a nil object breaks its
   setGVK.
6. Image/cluster — read unconditionally for registry CA bundles (the
   kind is `Image`, the CRD's singular name).
7. Scheduler/cluster with `mastersSchedulable: true` — the node
   controller aborts its per-node reconcile without the object,
   leaving every pool's machine count at zero. True is the
   substrate's own truth: the node schedules every workload.
8. FeatureGate/cluster with a status entry for the payload version
   registering the union of gates both deployed operators query, at
   their Default-feature-set states — one entry built once in
   `internal/payload` and shared with the service-ca layer (both
   layers pin the same version key, and a server-side apply of the
   `status.featureGates` list is all-or-nothing). The one recorded
   deviation is under Constraints.
9. `kube-system/root-ca` and
   `openshift-config/initial-kube-apiserver-server-ca`, carrying the
   cluster's real kube CA bytes (read from kube-system/kube-root-ca.crt)
   — the operator takes exactly this path while no bootstrap-complete
   marker exists, and this substrate has none.
10. `openshift-config` and `openshift-config-managed`.

What the operator does NOT need CVO-less: no ClusterVersion status at
all. The FeatureGateAccess derives its desired version from the
operator's own `--payload-version` whenever that differs from the
build marker, so the MCO never consults the ClusterVersion and the
service-ca layer's synthetic status stands untouched. And no SCC
admission: the operator Deployment sets its own runAsUser (65534),
and the controller, daemon, and server pods run as root by upstream
design (the required-scc annotations are advisory), so no pod needs a
UID injected at admission.

### The daemon and the server: deploy and degrade

The operator deploys the full operand set — the machine-config-daemon
and machine-config-server DaemonSets are its own applies — and the
layer records what they do rather than excluding them.

The daemon pod crash-loops at `failed to re-exec: permission denied`:
the daemon re-execs itself chrooted into the node's root filesystem,
and the exec is refused on kind's Ubuntu-container nodes. Observed
under qemu emulation on an arm64 host. The exact failure mode on
native amd64 is unrecorded. The consequence is upstream's own
bootstrap gap: an annotation-less node counts as unavailable for
updates, so the node controller never targets it, and the master pool
stays Updating with machines=1, updated=0 forever. Node annotations
and the MCD state never exist.

The server pod never leaves ContainerCreating: its
`machine-config-server-tls` secret is install-time bootstrap content,
and the in-cluster rotator that would mint it runs only where the
machine API exists ("No cert rotators needed, shutting down"). The
layer never seeds that secret to force the rollout — a host-network
bootstrap server serves ignition that can include a bootstrap
credential, so its review is a separate decision that never rides in
on a layer convergence.

Neither degradation is refused: the Sensor contract this layer serves
reads only the pool objects. On this substrate the operator's own
sync therefore never fully settles — the master pool never completes,
so the RequiredPools poll blocks, and the server rollout degrades the
sync as MachineConfigServerFailed until the next sync's no-wait pass
clears it. That is why the layer's waits and Verify record the
ClusterOperator's conditions instead of requiring health.

### Worker nodes

`clusters.<name>.workers` (default 0, capped at 16) adds real kind
worker-role nodes on the same pinned node image. The count is part of
the cluster identity: a create reusing an existing cluster refuses a
Workers mismatch — delete and re-create. Worker-bearing clusters carry
one kubeadm patch the default shape must not:
`InitConfiguration.nodeRegistration.taints: []`. kind removes the
control-plane taint itself, but only after create and only on
single-node clusters, and its removal step fails when the taint is
already absent. With worker nodes the taint would otherwise stay, and
OpenShift's operators tolerate the master-keyed taint, not kind's
control-plane-keyed one. The node-labels layer labels every node
carrying neither the control-plane nor the master role
`node-role.kubernetes.io/worker=""` — the worker MachineConfigPool
selects that label. The extension is inert on the default shape.

On worker-bearing clusters the monitoring layer's proof Prometheus is
pinned to the control-plane node (kindnet's ingress-boundary
exemption is per node, so a proxied read arriving at a worker as a
remote node IP is dropped) — see internal/layers/monitoring.

Three mechanisms the worker shape needs:

- **The readiness gate**: create holds open until the requested node
  count exists and is Ready. Every-present-node-Ready alone is
  satisfied by the control plane, so a worker-bearing create could
  otherwise run its layers before the worker registered — and the
  one-pass node-labels layer would miss it, leaving the worker pool
  forever at zero.
- **The operand-image pre-pull** (`provider.ImagePuller`): one crictl
  pull per node through the node's own containerd, before the layers
  run, refused loudly when the runtime lacks the capability. The
  operator's daemon rollout wait passes only while every daemon pod
  is simultaneously available, and on this substrate each daemon pod
  is available only for the window between its container start and
  its re-exec crash. The pre-pull removes the stagger so the windows
  coincide.
- **The daemon-pod re-synchronization** (`resyncStuckDaemonPods`):
  the recovery for a chain that loses the first-window race. On a
  worker-bearing bootstrap, when the ControllerConfig is still absent
  past `daemonResyncGrace` (2 minutes — far past a healthy chain's
  half-minute, so it never fires on one), the daemon DaemonSet
  reports unavailable pods, and its pod cohort is complete and
  settled — one active (not terminating), bound, UID-owned pod on
  each node the layer's pre-bootstrap node list recorded, each
  showing the kubelet's own CrashLoopBackOff mark (a first non-zero
  exit is not evidence) — the wait deletes every pod the DaemonSet
  owns, UID-preconditioned, restarting them together and recreating
  the coinciding window. The ControllerConfig appears only through
  the controller sync that runs after the daemon rollout wait passes,
  so the race is real. The recovery is stage-gated on the
  machine-config-controller Deployment's absence (the operator applies
  operands in order, so a present Deployment means the daemon stage
  already cleared, and the GET sits immediately before the first
  delete — the narrowest window the API offers), scoped to the
  DaemonSet's own
  pods, deadline-bounded at every checkpoint (tick entry, recovery
  entry, immediately before every delete — `kube.PastDeadline`, the
  same predicate the shared poll consults), and unreachable on the
  single-node shape. The deletion changes no operator object: the
  DaemonSet recreates the pods, the kubelet genuinely starts them,
  and the daemon genuinely crashes again.

## Decisions

- **kube-rbac-proxy: keep the brancz v0.23.1 pin.** The proxy's own
  shape makes the pre-auth HTTP/2 denial-of-service set reachable: it
  terminates HTTP/2 on its metrics port (the server explicitly
  configures x/net/http2) and authenticates in the HTTP handler,
  after protocol processing. The rendered controller and daemon
  Services expose TCP/9001, the operator's
  `allow-machine-config-controller` NetworkPolicy permits any-source
  ingress on that port, and the daemon pod is hostNetwork, putting
  its 9001 beyond namespace policy. Both the origin 5.2 image and the
  SCOS payload's own kube-rbac-proxy component (commit `14b6905a…`,
  `scos-content@sha256:31494a07…`) vendor x/net v0.58.0, open to that
  set (GO-2026-6603/6610/6611/6612/6617) — the source vintage, not
  the registry, carries it. The brancz v0.23.1 changelog names
  exactly that set as fixed, and its binary ships x/net v0.61.0, at
  17.9 MB against the SCOS build's 116 MB. Moving the sidecar onto
  the payload component would restore a reachable regression with no
  compensating gain. check-pins' binding entry reads the payload's
  kube-rbac-proxy component as this decision's evidence, deliberately
  unbound. A payload bump re-decides from evidence, per
  maintenance.md.
- **The pinning model** — see the
  [released-payload-pins design record](released-payload-pins.md).
  Same as the service-ca layer's: the pins derive from the tracked
  OKD/SCOS payload's image-references, the check-pins binding entry
  proves them live, and released digests are immutable. A bump is one
  coupled increment with the service-ca layer: `payload.Version` is
  shared, and a staggered move leaves one layer's live gate red
  between increments. Every repin re-scans both executables. The
  scan triage lives in §17's re-pin record, the procedure in
  maintenance.md. The emergency path if a payload digest ever stops
  resolving is maintenance.md's self-build fallback.
- **The trust boundary**: the rendered RBAC is upstream's own grant —
  the operator's ServiceAccount is bound to cluster-admin, and the
  daemon DaemonSet is privileged by design (hostPID, hostNetwork, a
  writable hostPath mount of the node's root filesystem, running as
  root), because its job is to rewrite the node's OS. The managed
  namespaces (the operator's own, the six on-prem infra namespaces,
  openshift-config, openshift-config-managed, openshift-machine-api)
  are reserved for admins on disposable clusters. The daemon's re-exec
  failure is a fidelity limit, never containment: the refusal it dies
  at is an accident of the container node's permissions, not a
  security control.
- **The operator container's writable root filesystem**: the OKD
  commit's Deployment drops the readOnlyRootFilesystem
  securityContext the 5.2 commit carried. Accepted posture change,
  recorded in §17 — the render does not restore what upstream
  dropped, and the operator is a cluster-admin workload on a
  disposable cluster.

## The verify model

Apply: preflight refusals (the config APIs served, the master node
label, the service-ca CA bundle published, the thirteen CRD
prerequisites Established), the preconditions, the validated decoded
asset — one decode serves validation and apply, and every Deployment
container and init-container image plus the os-image ConfigMap's
image fields must be an exact digest ref or the honest empty value —
the operator and controller rollout waits, the daemon and server
state recorded, and the two pools' managed waits.

`requireDaemonSidecar` is the startup check on the pinned sidecar
image: a five-minute bounded wait for the daemon pod's kube-rbac-proxy
container to become Ready. Ready means running — the sidecar carries
no readiness probe at the pinned commit. The daemon's own crash is
the recorded fidelity limit, but the sidecar is the one exception:
it is the security-sensitive surface the images.json pin renders, it
is independent of the daemon's re-exec failure, and one that never
starts means the pinned image or the rendered flags are wrong.

Verify, read-only gates:

- The machineconfiguration API served — the consumer's vantage on the
  CRD prerequisites, whose Established state and real schema remain
  the openshift-api-crds layer's own check.
- Both Deployments Available with completed rollouts and at least one
  available replica each, on exactly the pinned image.
- Both operand DaemonSets present, with the sidecar proven on the
  workloads' own live pods — selected by controlling owner reference
  (Pod → DaemonSet for the daemon, Pod → ReplicaSet → Deployment for
  the controller, the UID at every hop, never the name: a
  list-filter label is not ownership, and a same-name recreation must
  not satisfy the gate), each owned pod's sidecar container status
  Running with `imageID` exactly the pinned reference. This
  substrate's containerd reports the resolved `quay.io/…@sha256:…`
  reference in `imageID` and the image's config digest in the
  status's `image` field — inverted against the usual CRI shape, and
  the form a spec-only comparison would wrongly trust. A pod with no
  container status for the sidecar, a not-running sidecar, a foreign
  image ID, or a workload that owns no pods is a named refusal.
- Both pools managed, with the rendered MachineConfigs'
  `generated-by-controller-version` annotation equal to
  `OperatorCommit` exactly — the layer claims pinned-controller
  provenance, so a config rendered by any other controller is drift.
- The ClusterOperator's conditions recorded, never required.

Then the cluster-instance binding, then the custom-pool lifecycle
probe: a worker-inheriting pool under a token-derived name
(`mco-verify-<8-hex>`) the check creates, drives to a rendered
config, and removes with its rendered MachineConfig. The deletes are
UID-preconditioned, the cleanup is detached from the caller's
cancellation, and an age-gated leftover sweep (label + token-derived
name + age + UID) removes the fixtures of interrupted runs. No node
is labeled: the probe pool's nodeSelector targets a probe-owned role
key no node carries, because a pool at zero matching nodes is
rendered all the same — the worker pool's shape on every cluster this
layer serves. An empty selector, by contrast, is skipped by the node
controller with a SelectingAll event. Verify mutates nothing but its
own pool. A cleanup failure is an error, never a PASS.

## The consumer proof

`internal/verify/stackrox` and the tagged integration test
`TestStackRoxSensorRoleDiscovery` prove Sensor's compliance node-role
discovery against the live pools, including custom-pool add,
role-key change, and remove. The example gains two opt-in flags, both
off by default (the chart pin stays released, the example installs no
operator, and no worker nodes appear for anyone else):
`--sensor-workers N` (worker nodes on every Sensor cluster through
the `workers` knob — Central stays single-node) and `--compliance`
(scc-admission watchedNamespaces scoped to the default list plus
`openshift-compliance`, whose scanner pods need the same UID
injection the layer performs).

The proof, on the substrate the example built:

1. The Sensor pod — resolved through the owner chain, its spec
   carrying exactly the pinned reference, its container Running with
   `imageID` the pinned manifest-list reference, and the discovery
   gate `true` in its environment.
2. The Compliance Operator, installed through
   `internal/verify/compliance` (never the example), its fitness
   proof whole — also the live proof that the scc-admission watching
   works: the scanner pods run non-root without a UID, and only the
   layer's injection makes them run.
3. Central's live API over a localhost port-forward, TLS verified
   against the CA the chart's install hook wrote, basic auth as the
   admin the example provisioned. The scan configuration is created
   through the v2 API with the unique node profile and a valid
   schedule — a configuration without one wedges the Sensor's
   connection instead of failing loudly.
4. The ScanSetting — the sensor-written, stackrox-labeled object in
   `openshift-compliance` (the sensor labels checked, so only an
   object the Sensor wrote can satisfy the proof), its top-level
   `roles` compared as a set against an expectation always computed
   from the live pools: the union over pools with `machineCount ≥ 1`
   of nodeSelector role keys ∪ MC-selector role values, the merged
   discovery's own rule. The assertion binds the consumer to the real
   operator's real state, never to a hand-written expectation.
5. The custom-pool lifecycle — a probe-owned pool driven through
   add, role-key change, and remove on the worker node. Each step
   first gates on the substrate (the MCO's own live machineCounts),
   then requires the live-computed expected set, then waits for the
   ScanSetting to converge to exactly it.

Two substrate truths the lifecycle's design respects, both read from
the pinned source and confirmed live:

- The MCO's node controller ignores node-label updates on this
  substrate: `updateNode` gates on `isNodeManaged`, which requires the
  daemon's `currentConfig` annotation — the annotation the
  crash-looping daemon never writes. Pool counts move only through
  node-registration and pool-object events, so the probe labels the
  node BEFORE creating the pool and BEFORE moving the pool's
  selector (pinned by a hermetic test whose create reactor refuses a
  pool whose node does not yet carry the role key).
- The role-key change is gated on an observed zero-to-one count
  transition, never on object-field pairings: no field pairing on the
  pool object can prove which selector produced its count. The change
  is two gated phases — relabel the node plus a metadata-only recount
  annotation on the pool (the pool watch enqueues every pool update,
  and syncs serialize per pool key, so the annotation forces a
  recount under the unchanged selector), wait for the old selector's
  machineCount to reach zero. Then move the selector and wait for the
  count to come back to one. Any count of one published after an
  observed zero was selected under the new selector. The Sensor is
  judged only after that recount. The worker pool's count stays
  deliberately ungated — it is stale while the custom pool holds the
  node, the direct consequence of the daemon fidelity limit.

The proof's own image pins (`internal/verify/stackrox/pins.go`) are a
master-build family, digest-pinned: the discovery feature ships on
stackrox master only, and no released chart carries it. A development
feed whose bytes are one commit's, deliberately, multi-arch so every
host pulls natively. Remove the override — and the pin table with it —
once a released chart's appVersion carries the feature. check-pins
carries the family as its own entry.

## Constraints (fidelity limits)

- The daemon never manages a node: node annotations and the MCD state
  never exist, and the master pool stays Updating at updated=0.
- The machine-config-server never serves.
- The rendered MachineConfigs are real operator output that nothing
  applies to nodes.
- The OS-image fields and the images.json's on-prem-only images are
  empty.
- The FeatureGate entry is synthetic in content. One recorded
  deviation from a real SelfManaged cluster: OSStreams
  (Default-enabled upstream, disabled here because its only readers
  are the osimagestream informers this very registration gates off,
  and no consumer of this repo takes the OS-stream path).
- The ClusterVersion carries no history: the operator's boot-image
  skew check reads 0.0.0 and reports Upgradeable=False — recorded
  noise.
- The controller operand's informers log 404 noise against kinds no
  layer serves (imagecontentsourcepolicies, the mirror-set and
  image-policy kinds, criocredentialproviderconfigs) — noise only,
  nothing blocks on them.
- **amd64-only**: every pinned image (the operator, the sidecar, the
  payload components) is linux/amd64. Native on amd64 (this machine
  and the CI runners), under binfmt emulation on arm64, where the
  rollout waits must show pods Ready or fail naming.

## Open items

None. The CI-reconciliation item once listed here — the Makefile's
180 m integration budget over the ci.yaml job's 90-minute timeout,
with `.github` protected against agent sessions — is resolved by
§18, docs/design/ci-failure-diagnostics.md: the deadline hierarchy,
the proof split, and the staged placement the orchestrator performs
in a normal session.
