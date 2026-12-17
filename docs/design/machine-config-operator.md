# 15. Machine Config Operator layer — design record (§15)

History: docs/agent-worklog/machine-config-operator.md. §15
numbering kept for cross-references.

## Problem and stance

A consumer that *discovers node roles* in OpenShift mode needs the
machineconfiguration.openshift.io/v1 API plus real MachineConfigPool
objects. StackRox Sensor's compliance node-role discovery (ROX-34167,
gated by `ROX_COMPLIANCE_CUSTOM_NODE_ROLES`, default off) lists
MachineConfigPools and maps pool-selector role keys to scan roles,
reading only the pool objects.

The stance: reuse the real operator through the service-ca round's
rendered-manifests pattern, never a reimplementation or a stub.
The CVO-less probe proved the real machine-config-operator runs
CVO-less and serves the pool contract; the probe's machinery became
the layer (`internal/layers/machineconfig`, name `machine-config`,
registered after service-ca — its operand pods mount the
serving-cert secrets the service-ca signer mints — and before
route-shim).

## Design

### Pins and sources

- Operator: `github.com/openshift/machine-config-operator` at
  commit `aa5d2b3b4a7c359c49b701a271b2acca44a1edf7` — the OKD/SCOS
  tracked payload's component commit.
- Image:
  `quay.io/okd/scos-content@sha256:8726f93de442a4676fb66222c0e47c91ccefdb26be758005510285901ad44626`
  — the payload component's digest: single-arch linux/amd64,
  anonymously pullable. One image serves every operand: the 5.x
  MCO stopped shipping separate controller/daemon/server images.
- Sidecar:
  `quay.io/brancz/kube-rbac-proxy@sha256:bb7c6fbfbb00cc2892e97fd102b8f01eb19eef09ce216385a7cf68ea7a9e7fac`
  (v0.23.1's linux/amd64 platform manifest; the tag's manifest-list
  digest is recorded beside it in pins.go) — the metrics sidecar
  rendered into the controller and daemon operand pods and every
  rendered node MachineConfig's on-node kube-rbac-proxy-crio pod.
  The server DaemonSet carries none. See Decisions for why it is
  neither the origin image nor the payload component.
- Payload version: `internal/payload.Version`
  (`5.0.0-okd-scos.10`), shared with the service-ca layer. It
  rides the Deployment's `--payload-version` and RELEASE_VERSION
  env, the images.json and os-image ConfigMaps' releaseVersion, and
  the FeatureGate status entry's version. The operator compares by
  string equality and refuses a ConfigMap whose version differs
  from its own.

The eight committed sources are the pinned commit's `install/`
files, verbatim in the CVO's filename order: the cluster-reader
ClusterRole, the seven namespaces (the operator's own plus six
on-prem platform infra namespaces — inert on platform None, kept
because excluding documents inside a file is a worse edit), the
RBAC, the five Services (the controller and daemon Services carry
serving-cert annotations the service-ca signer honors), the
images.json ConfigMap, the operator Deployment, the os-image
ConfigMap, and the ClusterOperator.

Render rewrites are anchored, counted, and refused when an anchor
moves:

- Deployment: the two floating image refs (container image,
  `--operator-image` arg) become the operator pin; the two version
  sites (`--payload-version`, RELEASE_VERSION env) become
  PayloadVersion.
- images.json: releaseVersion matched; the two running images
  pinned (`machineConfigOperator`, `kubeRbacProxy`); every
  on-prem-only image emptied — nothing on platform None renders or
  pulls them, and empty is honest where the alternative is a fake
  URL.
- os-image ConfigMap: releaseVersion matched; OS image fields
  emptied (no public coreos image exists to pin; an empty
  osImageURL is the operator's own "do not touch the OS" value;
  with the daemon down nothing reads it).
- ClusterOperator: the upstream status stub stripped — it carries
  name-less relatedObjects entries the real CRD refuses, and the
  operator's status controller owns the whole status from its
  first sync.

A test proves rendering the committed sources reproduces the
committed asset byte-identically. `SourceDigests` pins every
source file's SHA-256.

Excluded, with reasons: the vSphere CredentialsRequest
(cloud-credentials machinery absent CVO-less; platform None needs
no cloud credentials), `image-references` (replaced by digest
pinning), the four `0000_90_*` monitoring manifests (metrics
plumbing, not the pool contract), and the `0000_90` deletion
manifest (upgrade-migration deletions; a fresh install has none).

The pools' rendered MachineConfig names move with the
kube-rbac-proxy pin and the FeatureGate gate set, deterministically:
every role's base MachineConfig embeds the sidecar image and the
ControllerConfig embeds the gate set, so same pin and same gates
produce byte-identical rendered names across runs.

### CRD prerequisites

Thirteen CRDs from the pinned openshift/api module, owned by the
openshift-api-crds layer's CRDSources table: machineconfigpools,
machineconfigs, controllerconfigs, kubeletconfigs,
containerruntimeconfigs, machineosconfigs, machineosbuilds,
pinnedimagesets, machineconfignodes, internalreleaseimages,
machineconfigurations, dnses, nodes. Each is demanded by an
informer set — the operator's, the controller operand's (the node
controller blocks its whole queue without machineosbuilds), or the
operator's live MachineConfigNode list. osimagestreams is
deliberately absent: its informers are gated behind the OSStreams
feature, registered disabled.

Three of the thirteen belong to other groups, so the layer's
errors call them the operator's CRD prerequisites, never "the
machineconfiguration CRDs". A hermetic test pins `requiredCRDs`
against `CRDSources` so the tables cannot drift apart silently.

### CVO-less preconditions

1. `openshift-machine-api` — the operator's per-pool userdata
   Secrets land there; its first run degraded naming exactly this
   missing namespace.
2. `openshift-config/pull-secret`, an empty dockerconfigjson Secret
   — the controller operand's template controller fails its whole
   ControllerConfig sync without it. This substrate pulls public
   images with no credentials, which is what an empty auths map
   states. `ensurePullSecret` is create-only: an existing secret
   is accepted exactly when it is the empty fixture, anything else
   refused without quoting its data. Upstream embeds the secret
   verbatim in every node's MachineConfig ignition, so
   overwriting would destroy a real credential and adopting would
   smuggle unknown bytes into that ignition.
3. The Infrastructure status's `apiServerInternalURI` (JSON
   spelling; the Go field is APIServerInternalURL), written live
   from the kubernetes Service's ClusterIP — every role's base
   MachineConfig renders it through urlHost/urlPort, which error
   on an empty URL.
4. Network/cluster with the cluster's real service CIDR
   (10.96.0.0/12, kind's default, never overridden) — the
   ControllerConfig assembly derives the cluster DNS IP from it
   and refuses an empty one.
5. DNS/cluster — the assembly embeds it; a nil object breaks its
   setGVK.
6. Image/cluster — read unconditionally for registry CA bundles
   (the kind is `Image`, the CRD's singular name).
7. Scheduler/cluster with `mastersSchedulable: true` — the node
   controller aborts its per-node reconcile without the object,
   leaving every pool's machine count at zero. True is the
   substrate's own truth.
8. FeatureGate/cluster with a status entry for the payload version
   registering the union of gates both deployed operators query, at
   their Default-feature-set states — built once in
   `internal/payload`, shared with the service-ca layer (both pin
   the same version key; a server-side apply of the
   `status.featureGates` list is all-or-nothing). The one recorded
   deviation is under Constraints.
9. `kube-system/root-ca` and
   `openshift-config/initial-kube-apiserver-server-ca`, carrying
   the cluster's real kube CA bytes (from kube-system/kube-root-ca.crt)
   — the operator takes exactly this path while no
   bootstrap-complete marker exists, and this substrate has none.
10. `openshift-config` and `openshift-config-managed`.

NOT needed CVO-less: no ClusterVersion status (FeatureGateAccess
derives its desired version from the operator's own
`--payload-version`, so the service-ca layer's synthetic status
stands untouched) and no SCC admission (the operator Deployment
sets runAsUser 65534; controller, daemon, and server pods run as
root by upstream design, the required-scc annotations advisory).

### The daemon and the server: deploy and degrade

The operator deploys the full operand set — the machine-config-daemon
and machine-config-server DaemonSets are its own applies — and the
layer records what they do rather than excluding them.

The daemon pod crash-loops at `failed to re-exec: permission
denied`: the daemon re-execs itself chrooted into the node's root
filesystem, and the exec is refused on kind's Ubuntu-container
nodes (observed under qemu on arm64; native amd64 unrecorded). An
annotation-less node counts as unavailable for updates, so the
node controller never targets it and the master pool stays
Updating with machines=1, updated=0 forever. Node annotations and
the MCD state never exist.

The server pod never leaves ContainerCreating: its
`machine-config-server-tls` secret is install-time bootstrap
content, and the in-cluster rotator that would mint it runs only
where the machine API exists. The layer never seeds that secret —
a host-network bootstrap server serves ignition that can include a
bootstrap credential, so its review is a separate decision.

Neither degradation is refused: the Sensor contract reads only the
pool objects. The operator's own sync never settles on this
substrate — the RequiredPools poll blocks and the server rollout
degrades the sync as MachineConfigServerFailed until the next
sync's no-wait pass clears it. That is why the layer's waits and
Verify record the ClusterOperator's conditions instead of
requiring health.

### Worker nodes

`clusters.<name>.workers` (default 0, capped 16) adds real kind
worker-role nodes on the pinned node image. The count is part of
the cluster identity: a create reusing an existing cluster refuses
a Workers mismatch — delete and re-create. Worker-bearing clusters
carry one kubeadm patch the default shape must not:
`InitConfiguration.nodeRegistration.taints: []` — kind removes the
control-plane taint itself only after create and only on
single-node clusters, and its removal step fails when the taint is
already absent; OpenShift's operators tolerate the master-keyed
taint, not kind's control-plane-keyed one. The node-labels layer
labels every node carrying neither the control-plane nor the master
role `node-role.kubernetes.io/worker=""` — the worker
MachineConfigPool's selector. The extension is inert on the
default shape.

On worker-bearing clusters the monitoring layer's proof Prometheus
is pinned to the control-plane node (kindnet's ingress-boundary
exemption is per node, so a proxied read arriving at a worker as a
remote node IP is dropped).

Two mechanisms the worker shape needs:

- **The readiness gate**: create holds open until the requested
  node count exists and is Ready. Every-present-node-Ready alone is
  satisfied by the control plane, so layers could otherwise run
  before the worker registered and the one-pass node-labels layer
  would miss it, leaving the worker pool forever at zero.
- **The operand-image pre-pull** (`provider.ImagePuller`): one
  crictl pull per node through the node's own containerd before
  the layers run, refused loudly when the runtime lacks the
  capability. The daemon rollout wait passes only while every
  daemon pod is simultaneously available, and each daemon pod is
  available only between its container start and its re-exec
  crash; the pre-pull removes the stagger so the windows coincide.

**The daemon-pod re-synchronization** (`resyncStuckDaemonPods`)
runs on every cluster shape. Owner decision 2026-12-17, superseding
the earlier worker-only scope: the single-node shape — the default,
and the shape of the recorded stalled create — sat out the recovery
and waited out the operator's ten-minute poll; with the gate gone
the recovery bounds the stall at the grace on every shape.
Recovery for a chain that loses the first-window race. When the
ControllerConfig is still absent past `daemonResyncGrace`
(2 minutes — far past a healthy chain's half-minute, so it never
fires on one), the daemon DaemonSet reports unavailable pods,
and its pod cohort is complete and settled (one active, bound,
UID-owned pod per recorded node, each showing the kubelet's own
CrashLoopBackOff mark — a first non-zero exit is not evidence),
the wait deletes every pod the DaemonSet owns,
UID-preconditioned, restarting them together and recreating the
coinciding window. The ControllerConfig appears only through the
controller sync after the daemon rollout wait passes, so the race
is real. The recovery is stage-gated on the machine-config-controller
Deployment's absence, scoped to the DaemonSet's own pods,
deadline-bounded at every checkpoint, and changes no operator
object: the DaemonSet recreates the pods and the daemon genuinely
crashes again.

## Decisions

- **kube-rbac-proxy: keep the brancz v0.23.1 pin.** The proxy's
  shape makes the pre-auth HTTP/2 denial-of-service set reachable:
  it terminates HTTP/2 on its metrics port and authenticates in the
  handler, after protocol processing; the rendered Services expose
  TCP/9001, the operator's NetworkPolicy permits any-source ingress
  there, and the daemon pod is hostNetwork. Both the origin 5.2
  image and the SCOS payload's own component vendor x/net v0.58.0,
  open to that set (GO-2026-6603/6610/6612/6617 et al.) — the
  source vintage, not the registry, carries it. The brancz binary
  ships the fixed x/net v0.61.0 at 17.9 MB against the SCOS build's
  116 MB; moving the sidecar onto the payload component would
  restore a reachable regression with no compensating gain.
  check-pins' binding entry reads the payload component as this
  decision's evidence, deliberately unbound; every bump re-decides
  from evidence, per maintenance.md.
- **The pinning model** — see the
  [released-payload-pins design record](released-payload-pins.md).
  A bump is one coupled increment with the service-ca layer:
  `payload.Version` is shared, and a staggered move leaves one
  layer's live gate red between increments. Every repin re-scans
  both executables; the triage lives in §17, the procedure in
  maintenance.md. The emergency path if a payload digest stops
  resolving is maintenance.md's self-build fallback.
- **The trust boundary**: the rendered RBAC is upstream's own grant
  — the operator's ServiceAccount is bound to cluster-admin, and
  the daemon DaemonSet is privileged by design (hostPID,
  hostNetwork, writable hostPath of the node's root filesystem,
  running as root) because its job is to rewrite the node's OS.
  The managed namespaces are reserved for admins on disposable
  clusters. The daemon's re-exec failure is a fidelity limit,
  never containment: the refusal it dies at is an accident of the
  container node's permissions, not a security control.
- **The operator container's writable root filesystem**: the OKD
  commit's Deployment drops the readOnlyRootFilesystem
  securityContext the 5.2 commit carried. Accepted posture change,
  recorded in §17 — the render does not restore what upstream
  dropped.

## The verify model

Apply: preflight refusals (config APIs served, master node label,
service-ca CA bundle published, the thirteen CRD prerequisites
Established), the preconditions, the validated decoded asset (one
decode serves validation and apply; every Deployment container and
init-container image plus the os-image ConfigMap's image fields
must be an exact digest ref or the honest empty value), the
operator and controller rollout waits, the daemon and server state
recorded, and the two pools' managed waits.

`requireDaemonSidecar` is the startup check on the pinned sidecar:
a five-minute bounded wait for the daemon pod's kube-rbac-proxy
container to become Ready (Ready means running — no readiness
probe at the pinned commit). The daemon's own crash is the
recorded fidelity limit, but the sidecar is the one exception: it
is the security-sensitive surface the images.json pin renders,
independent of the re-exec failure, and one that never starts
means the pinned image or the rendered flags are wrong.

Verify, read-only gates:

- The machineconfiguration API served — the consumer's vantage on
  the CRD prerequisites, whose Established state and real schema
  remain the openshift-api-crds layer's own check.
- Both Deployments Available with completed rollouts and at least
  one available replica each, on exactly the pinned image.
- Both operand DaemonSets present, with the sidecar proven on the
  workloads' own live pods — selected by controlling owner
  reference (the UID at every hop, never the name: a list-filter
  label is not ownership, and a same-name recreation must not
  satisfy the gate), each owned pod's sidecar container Running
  with `imageID` exactly the pinned reference. This substrate's
  containerd reports the resolved `quay.io/…@sha256:…` reference
  in `imageID` and the config digest in the status's `image` field
  — inverted against the usual CRI shape, and the form a
  spec-only comparison would wrongly trust. No container status, a
  not-running sidecar, a foreign image ID, or a workload owning no
  pods is a named refusal.
- Both pools managed, with the rendered MachineConfigs'
  `generated-by-controller-version` annotation equal to
  `OperatorCommit` exactly — a config rendered by any other
  controller is drift.
- The ClusterOperator's conditions recorded, never required.

Then the cluster-instance binding, then the custom-pool lifecycle
probe: a worker-inheriting pool under a token-derived name
(`mco-verify-<8-hex>`) the check creates, drives to a rendered
config, and removes with its rendered MachineConfig. Deletes are
UID-preconditioned, cleanup is detached from the caller's
cancellation, and an age-gated leftover sweep removes the fixtures
of interrupted runs. No node is labeled: the probe pool's
nodeSelector targets a probe-owned role key no node carries,
because a pool at zero matching nodes is rendered all the same
(an empty selector, by contrast, is skipped with a SelectingAll
event). Verify mutates nothing but its own pool; a cleanup failure
is an error, never a PASS.

## The consumer proof

`internal/verify/stackrox` and the tagged integration test
`TestStackRoxSensorRoleDiscovery` prove Sensor's compliance
node-role discovery against the live pools, including custom-pool
add, role-key change, and remove. The example gains two opt-in
flags, both off by default: `--sensor-workers N` (worker nodes on
every Sensor cluster; Central stays single-node) and `--compliance`
(scc-admission watchedNamespaces scoped to the default list plus
`openshift-compliance`, whose scanner pods need the same UID
injection the layer performs).

The proof, on the substrate the example built:

1. The Sensor pod — resolved through the owner chain, spec carrying
   exactly the pinned reference, container Running with `imageID`
   the pinned manifest-list reference, discovery gate `true` in its
   environment.
2. The Compliance Operator, installed through
   `internal/verify/compliance` (never the example), its fitness
   proof whole — also the live proof that scc-admission watching
   works: the scanner pods run non-root without a UID, and only the
   layer's injection makes them run.
3. Central's live API over a localhost port-forward, TLS verified
   against the CA the chart's install hook wrote, basic auth as the
   provisioned admin. The scan configuration is created through
   the v2 API with the unique node profile and a valid schedule —
   a configuration without one wedges the Sensor's connection
   instead of failing loudly.
4. The ScanSetting — the sensor-written, stackrox-labeled object
   in `openshift-compliance` (the sensor labels checked, so only an
   object the Sensor wrote can satisfy the proof) — its top-level
   `roles` compared as a set against an expectation always computed
   from the live pools: the union over pools with `machineCount ≥ 1`
   of nodeSelector role keys ∪ MC-selector role values, the merged
   discovery's own rule. The assertion binds the consumer to the
   real operator's real state, never a hand-written expectation.
5. The custom-pool lifecycle — a probe-owned pool driven through
   add, role-key change, and remove on the worker node, each step
   gated on the MCO's own live machineCounts, then the live-computed
   expected set, then the ScanSetting converging to exactly it.

Two substrate truths the lifecycle's design respects:

- The MCO's node controller ignores node-label updates on this
  substrate: `updateNode` gates on `isNodeManaged`, which requires
  the daemon's `currentConfig` annotation — the annotation the
  crash-looping daemon never writes. Pool counts move only through
  node-registration and pool-object events, so the probe labels the
  node BEFORE creating the pool and BEFORE moving the pool's
  selector (pinned by a hermetic test whose create reactor refuses
  a pool whose node does not yet carry the role key).
- The role-key change is gated on an observed zero-to-one count
  transition, never on object-field pairings: no field pairing can
  prove which selector produced a count. Two gated phases — relabel
  the node plus a metadata-only recount annotation on the pool
  (forcing a recount under the unchanged selector, since the pool
  watch enqueues every pool update and syncs serialize per pool
  key), wait for the old selector's machineCount to reach zero;
  then move the selector and wait for the count to return to one.
  Any count of one published after an observed zero was selected
  under the new selector. The Sensor is judged only after that
  recount. The worker pool's count stays deliberately ungated — it
  is stale while the custom pool holds the node, the direct
  consequence of the daemon fidelity limit.

The proof's own image pins (`internal/verify/stackrox/pins.go`) are
a master-build family, digest-pinned: the discovery feature ships
on stackrox master only, no released chart carries it — a
development feed whose bytes are one commit's, deliberately,
multi-arch so every host pulls natively. Remove the override and
the pin table once a released chart's appVersion carries the
feature. check-pins carries the family as its own entry.

## Constraints (fidelity limits)

- The daemon never manages a node: node annotations and the MCD
  state never exist; the master pool stays Updating at updated=0.
- The machine-config-server never serves.
- The rendered MachineConfigs are real operator output that nothing
  applies to nodes.
- The OS-image fields and the images.json's on-prem-only images
  are empty.
- The FeatureGate entry is synthetic in content. One recorded
  deviation from a real SelfManaged cluster: OSStreams
  (Default-enabled upstream, disabled here because its only readers
  are the osimagestream informers this very registration gates
  off).
- The ClusterVersion carries no history: the operator's boot-image
  skew check reads 0.0.0 and reports Upgradeable=False — recorded
  noise.
- The controller operand's informers log 404 noise against kinds no
  layer serves (imagecontentsourcepolicies, mirror-set and
  image-policy kinds, criocredentialproviderconfigs) — nothing
  blocks on them.
- **amd64-only**: every pinned image is linux/amd64 — native on
  amd64 hosts and CI runners, binfmt emulation on arm64, where the
  rollout waits must show pods Ready or fail naming.

## Open items

None. The CI-reconciliation item once listed here — the Makefile's
180 m integration budget over the ci.yaml job's 90-minute timeout,
with `.github` protected against agent sessions — is resolved by
§18, docs/design/ci-failure-diagnostics.md: the deadline hierarchy,
the proof split, and the staged placement the orchestrator performs
in a normal session.
