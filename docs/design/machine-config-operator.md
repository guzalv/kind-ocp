# 15. Machine Config Operator layer — design record (§15)

Moved verbatim from docs/PLAN.md §15 in the 2026-12-15 docs split; the § number is preserved for cross-references.

The §7 roadmap item as built. The problem it solves: a consumer that
*discovers node roles* in OpenShift mode needs the
machineconfiguration.openshift.io/v1 API plus real MachineConfigPool
objects — StackRox Sensor's compliance node-role discovery (ROX-34167,
gated on the Sensor by ROX_COMPLIANCE_CUSTOM_NODE_ROLES, default off)
lists MachineConfigPools and maps pool-selector role keys
to scan roles, reading only the pool objects. The stance, settled with
the user 2026-12-06: reuse the real operator through the service-ca
round's rendered-manifests pattern, never a reimplementation or a
stub. This is the record of every increment of the item — the
CVO-less probe (1), the layer that absorbed it (2), the opt-in
worker node (3a), and the consumer proof (3b) — landed and gated.

### The CVO-less probe (increment 1)

The verdict the increment exists to produce: **the real
machine-config-operator runs CVO-less and serves the pool contract.**
The probe lives in `internal/verify/mco` — a deployment proof in the
pre-layer service-ca probe's shape (own field manager, unreachable
from the create path, enforced by an import-boundary test; one
consumer, the tagged integration test `TestMCOCVOLessProof`).

The pins, as landed (all re-probed 2026-12-06):

- repo `github.com/openshift/machine-config-operator`, commit
  `b995189b23e29ddfe6919c5bdd6972b01fd4f9e6` — the release-5.2 branch
  head, and the same commit the image's vcs-ref label names: the
  image↔manifests binding the service-ca security round established,
  not an era convention;
- image
  `quay.io/openshift/origin-machine-config-operator@sha256:fb094b35ff52822c28325ed90a4be33ae4b5f5fd55a85f3c98b3d600bffee42c`
  — the 5.2 tag's linux/amd64 platform manifest (the tag's manifest
  list is `sha256:b2b28fa4…`, amd64-only, and both the 5.2 and 5.2.0
  tags serve it). Every operand runs this one image — the 5.2 MCO
  stopped shipping separate controller/daemon/server images;
- `quay.io/brancz/kube-rbac-proxy@sha256:bb7c6fbfbb00cc2892e97fd102b8f01eb19eef09ce216385a7cf68ea7a9e7fac`
  — the metrics sidecar the operator renders into its controller and
  daemon operand pods (the server DaemonSet carries none), and into
  every rendered node MachineConfig's on-node kube-rbac-proxy-crio
  pod — which is why the rendered-config names below move with this
  pin. The security round's repin off the origin 5.2 image; the
  v0.23.1 tag's linux/amd64 platform manifest (list digest
  `sha256:c280684d…` recorded beside it; the list also carries other
  architectures, deliberately not what the pin selects);
- payload version `5.2.0` — one constant behind the Deployment's
  `--payload-version`, the images.json and os-image ConfigMaps'
  releaseVersion, and the FeatureGate status entry's version; the
  operator refuses to read either ConfigMap at a version mismatch
  with its own.

The render set: eight of the pinned commit's `install/` files (the
CVO payload manifests) verbatim in the CVO's filename order — the
cluster-reader ClusterRole, the seven namespaces (the operator's own
plus the six on-prem platform infra namespaces, inert on platform
None and kept because excluding documents inside a file is a worse
edit than keeping them), the RBAC (SA, cluster-admin binding, metrics
and host-networking roles), the five Services (the controller and
daemon Services carry serving-cert annotations the service-ca layer's
signer honors — the operand pods mount the secrets those mint), the
images.json ConfigMap, the operator Deployment, the os-image
ConfigMap, and the ClusterOperator. The render's four rewrites, each
anchored, counted, and refused when an anchor moves: the Deployment's
two floating image refs → the operator pin, and its two payload
version sites → `5.2.0`; the images.json's two running images pinned
and its nine on-prem-only images emptied; the os-image ConfigMap's
version matched and its OS image fields emptied; the ClusterOperator
status stub stripped. Excluded, with reasons: the vSphere
CredentialsRequest (the cloud-credentials machinery is absent CVO-less
and platform None needs no cloud credentials), `image-references`
(replaced by the digest pinning, the service-ca precedent), the four
`0000_90_*` monitoring manifests (metrics-scraping plumbing, not the
pool contract), and the `0000_90` deletion manifest (upgrade-migration
deletions; a fresh install has none of the old objects).

The CRD set the probe applies itself (increment 1 changes no layer;
increment 2 moves it into the openshift-api-crds CRDSources table per
the servicecas precedent): thirteen CRDs from the repo's pinned
openshift/api module — machineconfigpools, machineconfigs,
controllerconfigs, kubeletconfigs, containerruntimeconfigs,
machineosconfigs, machineosbuilds, pinnedimagesets, machineconfignodes,
internalreleaseimages, machineconfigurations, dnses, nodes — each
entry demanded by a live failure or a source read: the operator's
informer set, the controller operand's informer set (the node
controller blocks its whole queue without machineosbuilds — the
probe's first CRD set excluded it and every pool's machine count
stayed zero until it was added; a dedicated controller waits on
pinnedimagesets), and the operator's live MachineConfigNode list.
Deliberately absent: osimagestreams — the repo's pinned openshift/api
predates the osimagestreams v1 promotion, and every informer for it
is gated behind the OSStreams feature.

The beyond-manifests requirements, each discovered by reading the
pinned source first and then confirmed live on a full-profile kind-ocp
cluster (two of them as real first-run failures the operator itself
named):

1. the `openshift-machine-api` namespace — the operator's per-pool
   userdata Secrets land there, and its first run degraded naming
   exactly this ("namespaces \"openshift-machine-api\" not found",
   ClusterOperator reason MachineConfigPoolsFailed);
2. `openshift-config/pull-secret`, an empty dockerconfigjson Secret —
   the controller operand's template controller fails its whole
   ControllerConfig sync without it ("secrets \"pull-secret\" not
   found"), and this substrate pulls public images with no
   credentials, which is what an empty auths map states;
3. the Infrastructure status's `apiServerInternalURI` (the JSON
   spelling — the Go field is APIServerInternalURL), written live from
   the kubernetes Service's ClusterIP — every role's base
   MachineConfig template renders it through urlHost/urlPort, which
   error on an empty URL; written under the proof's manager beside
   the config-openshift layer's status, the service-ca probe's
   ClusterVersion arrangement;
4. Network/cluster carrying the cluster's real service CIDR
   (10.96.0.0/12, kind's default, never overridden by this provider)
   — the ControllerConfig assembly derives the cluster DNS IP from it
   and refuses an empty one;
5. DNS/cluster — the assembly embeds it and a nil object breaks it
   (its `setGVK` errors on nil);
6. Image/cluster — the operator reads it unconditionally for registry
   CA bundles (the kind is `Image`, the CRD's singular name — the
   probe's first run failed mapping "Images");
7. Scheduler/cluster with `mastersSchedulable: true` — the node
   controller aborts its per-node reconcile without the object
   ("cluster scheduler couldn't be found") leaving every pool's
   machine count at zero, and true is the single-node substrate's own
   truth (the node schedules every workload; false would cordon it);
8. FeatureGate/cluster with a status entry for 5.2.0 registering
   every gate the operator, controller, and daemon query at its
   Default-feature-set state (four enabled, ten disabled) — the entry
   is keyed by version, so it coexists with the service-ca layer's
   own entry for its payload version;
9. `kube-system/root-ca` and
   `openshift-config/initial-kube-apiserver-server-ca`, carrying the
   cluster's real kube CA bytes (read from kube-system/kube-root-ca.crt)
   — the operator takes exactly this path while no bootstrap-complete
   marker exists, and this substrate has none;
10. the `openshift-config` and `openshift-config-managed` namespaces
    (the latter receives the merged image-registry CA bundle the
    operator publishes; the former holds the initial serving CA).

What the operator does NOT need CVO-less — simpler than service-ca in
one respect: no ClusterVersion status write at all. The
FeatureGateAccess derives its desired version from the operator's own
`--payload-version` whenever that differs from the build marker
("0.0.1-snapshot"), so the MCO never consults the ClusterVersion; the
service-ca layer's synthetic status stands untouched. And no SCC
admission dependency: the operator Deployment sets its own runAsUser
(65534), and the controller, daemon, and server pods run as root by
upstream design (the required-scc annotations are advisory), so no
pod needs a UID injected at admission — the full profile converges
without pointing scc-admission anywhere new.

The daemon question, answered with live evidence: **deploy and
degrade.** The operator deploys the full operand set — the
machine-config-daemon and machine-config-server DaemonSets are its
own applies — and the proof records what they do rather than
excluding them. The daemon pod crash-loops at `failed to re-exec:
permission denied`: the daemon re-execs itself chrooted into the
node's root filesystem (it copies its binary to /run/bin inside the
node and execs it), and the exec is refused on kind's
Ubuntu-container nodes — the daemon never reaches the kube-apiserver
and never writes a single node annotation. (The refusal was observed
under qemu emulation on an arm64 host; the exact failure mode on
native amd64 is unrecorded.) The consequence is
upstream's own bootstrap gap, not a misconfiguration: an
annotation-less node counts as unavailable for updates
(`IsUnavailableForUpdate` — not Done, not failing), so the node
controller never targets it, and the master pool stays Updating with
machines=1, updated=0 forever. The server pod never leaves
ContainerCreating: its `machine-config-server-tls` secret is
install-time bootstrap content on real clusters, and the in-cluster
rotator that would mint it runs only where the machine API exists
("No cert rotators needed, shutting down"). Neither degradation is
refused by the proof — the Sensor contract this layer serves reads
only the pool objects, and both are recorded as fidelity limits
below.

The operator's own blocking, observed: its syncFuncs run in order and
each operand apply waits for that operand's rollout when it changes
something. The daemon rollout is a race — on a fresh cluster the
poll passes before the kubelet marks the crash-looping pod
unavailable, and on a later re-apply it fails after ten minutes (the
safety valve then keeps the ControllerConfig rendered); the server
rollout always fails (the pod never starts), degrading the sync as
MachineConfigServerFailed until the next sync's no-wait pass clears
it; and the RequiredPools poll blocks ten minutes per master node
because the master pool never completes — Progressing stays True. The
ClusterOperator was observed in three states — Available=True
Degraded=False Progressing=True (settled between syncs),
Degraded=True(MachineConfigServerFailed) Available=True (mid-wait),
and an empty conditions list (read before the status controller's
first write, observed on the fast post-review run) — and the proof
records the conditions it reads, never requiring health: the pool
contract is the bar.

What the probe observed live (Docker Desktop 28.1.1, aarch64 host,
kind node v1.36.4 arm64, full-profile cluster, all eight layers,
2026-12-06): the development run — cluster create, eight layers,
thirteen CRDs, preconditions, the 31-object asset, operator,
ControllerConfig, controller, both operand DaemonSets, both pools
rendered, the custom pool's full lifecycle, and the operator
recreating a deleted built-in pool — passed in 783.6 s (`go test
-tags integration -run TestMCOCVOLessProof`). Deleting the worker
pool was answered by the operator recreating it on its next sync
(~10 min, its RequiredPools cadence) and re-rendering it to the
same config — the strongest "managed" evidence available: the pool
is owned, not merely rendered against. A review round kept that
observation here as one-off evidence and removed the delete/recreate
step from the repeatable proof: on a fresh cluster the proof never
authors master or worker, so both pools referencing
controller-generated MachineConfigs with their source lists already
proves creation and management, the custom pool independently
exercises reconciliation, and the step cost roughly ten minutes of
operator cadence per run. The proof as it stands (recreation step
removed, fixed timeout constants) passed fresh on the same substrate
(2026-12-06): the whole test in 202.25 s with warm Docker image
caches — cluster create and the eight layers about 2 min 45 s, the
proof itself about 35 s. The managed-pool evidence: master
targeting `rendered-master-dafedc414eb1d447c684c6ca80f1eee8` from
four source MachineConfigs (00-master, 01-master-container-runtime,
01-master-kubelet, 98-master-generated-kubelet — the template
controller's own renders, every one carrying the
generated-by-controller-version annotation
`b995189b23e29ddfe6919c5bdd6972b01fd4f9e6`); worker targeting
`rendered-worker-f4beecf1f4c0ab9c32cab9b4cb06d8f1` with zero
matching nodes — the pool po's scope decision called for, zero
nodes being a complete state for a single-control-plane cluster.
The rendered-config names, source lists, and generated-by
annotation are deterministic across runs at one pin (byte-identical
on the verify round's independent fresh run; the security round's
sidecar repin below moved them, because the on-node crio metrics
proxy embeds that image); the status counts and
conditions beside them are timing-dependent snapshots — where the
node controller's sync sits when the proof reads them varies
between runs (machines=1 updating, machines=0 with
RenderDegraded=False, and machines=0 with no conditions were all
observed on master; Updated=True, RenderDegraded=False, and no
conditions on worker), which is why the proof requires the rendered
config and records the status. The custom
pool `mco-proof` (worker-inheriting, the upstream admission
policy's requirement for custom pools, selecting the proof's own
role label on the control-plane node) was rendered to
`rendered-mco-proof-f4beecf1f4c0ab9c32cab9b4cb06d8f1`, stayed at
machine count zero (the operator defers a node matching master and
a custom pool to master — its own documented single-node behavior),
and on deletion both the pool and its rendered MachineConfig were
gone (the rendered object carries the pool's owner reference, so the
apiserver removes it — the render controller's own collection policy
is a documented no-op upstream). The arbiter pool never appears
(controlPlaneTopology HighlyAvailable is not ArbiterMode), matching
upstream's own gate.

The guards, proven to bite via working-tree mutations (three, each
restaged and the tree verified clean after): weakening the digest-ref
pattern to accept tags fails the undigested-pin refusal and the
tagged-asset validation tests; dropping one gate from the FeatureGate
entry fails the gate-coverage test (library-go's accessor panics on
an unregistered name, so the registration is load-bearing); removing
the ClusterOperator status strip fails the render byte-identity test.
The hermetic suite (eleven tests: per-file source and CRD digests, the
byte-identity render, the pin shapes, the undigested-pin, anchor,
missing-and-extra-source, and tagged-ref refusals, the FeatureGate
coverage, the precondition object shapes, and the import boundary)
passes fresh (`-count=1`), `go vet` is clean plain and with the
integration tag, golangci-lint reports 0 issues repo-wide, and the
package passes under `-race`.

Fidelity limits, recorded with their reasons: the machine-config
daemon never manages a node (its re-exec into the kind node's
Ubuntu-container root is refused; node annotations and the MCD state
never exist, and the master pool stays Updating at updated=0); the
machine-config-server never serves (its TLS secret is bootstrap
content the in-cluster rotator only mints on machine-API clusters);
the rendered MachineConfigs are real operator output but nothing
applies them to nodes; the OS-image fields are empty (no public
origin coreos image exists to pin, and an empty osImageURL is the
operator's own "do not touch the OS" value — with the daemon down
nothing reads it anyway); the images.json's nine on-prem-only images
are empty (nothing on platform None renders or pulls them); the
FeatureGate entry is synthetic in content and deviates from a real
5.2 SelfManaged cluster on two of the fourteen registered gates —
OSStreams (Default-enabled upstream; disabled here because the
repo's pinned openshift/api, the CRD source, predates the
osimagestreams v1 promotion the gate's informers require, and the
OS-stream path serves no consumer of this layer) and
UnifiedClusterManagedDNSAndLB (enabled upstream through the
SelfManaged cluster profile; its only effect gates SNO CoreDNS
rendering, which platform-None and HighlyAvailable never take); the
ClusterVersion carries no history (the operator's boot-image skew
check reads 0.0.0 and reports Upgradeable=False — recorded noise);
and the controller operand's informers log 404 noise against the
kinds no layer serves (imagecontentsourcepolicies, the mirror-set
and image-policy kinds, criocredentialproviderconfigs) — noise only,
nothing blocks on them.

Scope held: the probe package, its committed sources, CRDs, and
rendered asset, the tagged integration test, this record, and the §7
checkbox — no layer, registry, profile, example, or tooling changes.
The checklist's carried items land in increment 2: the CRDs into
CRDSources (and every "20 CRDs" reference updated), the check-pins
inventory and README/maintenance entries, the node-labels worker
extension — which increment 1's evidence shows is NOT needed: the
worker pool is fully managed at zero matching nodes, so no worker
node label is required for the pool contract — and the asset
validator's image coverage extended to the fields it advertises:
every Deployment container and the os-image ConfigMap's image
fields, in the decode pass the layer already uses for apply.

### The security round (increment 1, the repin onto the HTTP/2-fixed
### sidecar)

The security review blocked increment 1 on one P1: the pinned origin
sidecar image ships Go 1.26.10 and x/net v0.58.0, affected by the
pre-auth HTTP/2 denial-of-service set — GO-2026-6611
(CVE-2026-78669, excessive CPU from repeated initial-window changes;
Red Hat's public record rates it Important, CVSS 7.5 — the Jira
severity was not verified: the security round's connector had no DNS
and its local client no valid token, so the public record is the
cited authority), GO-2026-6617 (HPACK encoder
race crash), GO-2026-6612 (double flow-control refund), and
GO-2026-6603 (Trailer-header memory exhaustion), all fixed in x/net
v0.60.0. The proxy's own shape makes them reachable without
credentials: it terminates HTTP/2 on its metrics port (the server
explicitly configures x/net/http2) and authenticates in the HTTP
handler, after protocol processing. The exposure on this substrate,
read from the operator's own applies: the rendered controller and
daemon Services expose TCP/9001, the operator's
`allow-machine-config-controller` NetworkPolicy permits any-source
ingress on that port (an ingress rule carrying only the port, no
source restriction — read at the pinned commit's
pkg/operator/network_policy.go), and the daemon pod is hostNetwork,
putting its 9001 on the node's own network namespace where namespace
policy does not reach. The finding was reproduced independently this
round before anything changed: crane-extracted the pinned origin
binary, read `go version -m` (go1.26.10 Red Hat, x/net v0.58.0,
module `github.com/brancz/kube-rbac-proxy
v0.3.2-0.20260928140003-75554a0355eb+dirty`, ldflags gitVersion
v0.23.0 — the origin image is a downstream carry of the same
project), and binary-mode govulncheck reports the four findings plus
GO-2026-6610.

**The remedy, per the security round's own preference order: a
digest-pinned executable verified to contain the fix.** The origin
5.2 line has none to pin: the 5.2 tag was rebuilt 2026-12-03 and the
rebuild still carries the vulnerable pair (the image's own labels
name openshift/kube-rbac-proxy master `75554a03`, a September-28
carry of v0.23.0, on the CentOS Stream 10 base). The pin moves to the
same project's next patch release, upstream v0.23.1:
`quay.io/brancz/kube-rbac-proxy@sha256:bb7c6fbfbb00cc2892e97fd102b8f01eb19eef09ce216385a7cf68ea7a9e7fac`
(commit `0766d1db`, released 2026-10-23, created 2026-10-25). Its
changelog names exactly the flagged set — "Update golang.org/x/net
to v0.61.0 (fixes GO-2026-6603, GO-2026-6610, GO-2026-6611,
GO-2026-6612, GO-2026-6617)" beside "Update Go to 1.27.3". The
digest is the v0.23.1 tag's linux/amd64 platform manifest, the
OperatorImage convention: the platform manifest, not the tag's
multi-arch list, so every host pulls the exact bytes the scan read
(the list `sha256:c280684d…` also carries arm, arm64, ppc64le, and
s390x manifests; it is recorded beside the pin for provenance, and
the arm64 native manifest is deliberately not what runs — on the
arm64 dev host the sidecar executes under emulation like every other
pinned image).

**The scan of the actual executable** (the standing repin procedure,
§14's shape): the binary reports module
`github.com/brancz/kube-rbac-proxy v0.23.1`, `go1.27.3`, x/net
`v0.61.0`, k8s.io `v0.37.1`. Binary-mode govulncheck no longer
reports the four server findings or GO-2026-6610. Six findings
remain, each triaged against the v0.23.1 source (27 non-test files
outside vendor/, of which the proxy's own code is the 14 under cmd/
and pkg/):

- GO-2026-6975 (CVE-2026-128086, memory amplification in otel's W3C
  baggage parsing): `go mod why` puts otel/baggage in the module
  graph only through `k8s.io/apiserver/pkg/server/options`; the
  proxy's own code references no otel, wires no baggage propagator,
  and no Extract runs on served request headers — the path needs a
  propagator the binary never constructs.
- GO-2026-6974 (CVE-2026-128085, the otel trace SDK's
  AttributeValueLengthLimit bypass): reachable only through span
  attribute recording under a TracerProvider; none is wired — otel
  reaches the binary only through two k8s.io paths, neither of which
  the proxy exercises: the baggage and trace SDK modules through
  `k8s.io/apiserver/pkg/server/options` (and the SDK further through
  `k8s.io/component-base/tracing`), and the trace API through
  `k8s.io/component-base/metrics`.
- GO-2026-6866 and GO-2026-6860 (x/net/html raw-text namespace
  transitions; quadratic text-node coalescing): `go mod why
  golang.org/x/net/html` answers that the main module does not need
  the package — it is outside the import graph entirely, the proxy
  parses no HTML, and the stripped-binary symbol match is the only
  signal.
- GO-2026-6859 (CVE-2026-97054, net/http MaxBytesReader header race,
  fixed in go1.27.4): needs a handler that limits request bodies
  with MaxBytesReader and concurrently reads the body while writing
  the response header; the proxy's handlers reference no MaxBytes —
  the same finding and the same triage the service-ca round
  recorded.
- GO-2026-5932 (x/crypto/openpgp unmaintained): `go mod why` again —
  not in the import graph; the advisory targets a package the binary
  does not use.

The stripped-binary caveat stands beside them: a scan of a stripped
executable cannot prove symbol-level reachability the way a source
scan can, which is why the reasoning above is recorded with the scan
and re-done at every repin.

**Operand compatibility, established before the live run and then by
it.** Statically: the two binaries' `--help` outputs carry identical
flag sets (run side by side under emulation), so v0.23.1 accepts
every flag the MCO's controller and daemon renderings pass —
`--secure-listen-address`, `--config-file`, `--tls-cipher-suites`,
`--tls-min-version`, `--tls-curve-preferences`, `--upstream`,
`--tls-cert-file`, `--tls-private-key-file`, and klog's
`--logtostderr`, which v0.23.1 registers as an accepted deprecated
flag; the authorization config schema the operator's kube-rbac-proxy
ConfigMaps write (`authorization.resourceAttributes`) is unchanged;
and the v0.23.0 → v0.23.1 changelog is dependency and toolchain
updates only. The origin carry's `--help` was taken from inside its
own image (the Red Hat strict-FIPS build is glibc-linked; the brancz
build is static and musl-runnable). Dynamically: the proof now
requires the sidecar's start — `recordDaemonState` gained
`requireDaemonSidecar`, a five-minute bounded wait for the daemon
pod's kube-rbac-proxy container to become ready. The controller
Deployment's own rollout gate already requires its sidecar (a
rollout needs every container of its pods ready); no rollout gate
can cover the daemon pod, whose daemon container crash-loops on this
substrate, so the proof waits for the sidecar itself. The daemon's
own degradation stays recorded, not refused — the sidecar is the one
exception because it is the security-sensitive surface the
images.json pin renders, it is independent of the daemon's re-exec
failure, and one that never starts means the pinned image or the
rendered flags are wrong. The sidecar carries no readiness probe at
the pinned commit, so Ready means running; the wait's guard is the
live proof, like every other live-only wait in the package.

Live evidence (Docker Desktop 28.1.1, aarch64 host, kind node v1.36.4
arm64, full-profile cluster, all eight layers, 2026-12-06, daemon
idle — 0 containers — before and after, zero leftover containers
after cleanup): `TestMCOCVOLessProof` PASS in 191.99 s, the proof
body ~38 s — consistent with the two prior post-review runs (190.54 s
and 202.25 s). The sidecar wait passed with the brancz image: the
daemon pod's recorded state is `kube-rbac-proxy=ready` beside
`machine-config-daemon=waiting(CrashLoopBackOff)`, the same
lastTermination as before ("Invoking re-exec /run/bin/machine-config-daemon"
→ "failed to re-exec: permission denied", the version string naming
the pinned commit `b995189b…`); the controller sidecar is behind its
rollout gate. The pool contract unchanged: 13 CRDs served, master →
`rendered-master-8297ea4e4ee113db9848e0f1dac4a4e9`, worker →
`rendered-worker-120365ffa83cc420557b28b444e81df9`, the custom pool
`mco-proof` → `rendered-mco-proof-120365ff…` appeared, was managed,
and disappeared with its rendered MachineConfig. The rendered-config
names differ from the three prior runs (`dafedc41…`/`f4beecf1…`)
for a recorded reason: every role's base MachineConfig embeds the
sidecar image in its on-node kube-rbac-proxy-crio pod
(templates/*/01-*-kubelet/_base/files/criometricsproxy.yaml), so the
repin moves the rendered digests — deterministic per pin, the same
mechanism a real cluster's payload bump exercises, and the reason
the §15 pins list says the rendered names move with this pin. The
status snapshots this run: master machines=0 conditions=[], worker
machines=0 conditions=[RenderDegraded=False], ClusterOperator
conditions empty (the third enumerated variant above). Hermetic
suite green (eleven tests, `-count=1`, `-race`), `go vet` clean
plain and with the integration tag, golangci-lint 0 issues
repo-wide, the full unit suite 41 packages ok.

Scope held: the sidecar pin with its provenance comment, the
re-rendered asset (two lines: the header's pin and images.json's
kubeRbacProxy), the sidecar wait and its timeout constant, the
empty-conditions variant above, this record, and the §7 carried
list — no layer, registry, profile, example, or tooling changes
(the check-pins inventory and the maintenance entries stay
increment 2's carried items). The review and security rounds' P2s
are carried into the §7 checklist so planning from it alone cannot
drop them: the layer's reusable Verify creates its own probe-owned
custom pool (unique name, UID-preconditioned cleanup, never a
fixed-name object a user may own) and compares the rendered configs'
generated-by-controller-version annotation against OperatorCommit
when it claims pinned-controller provenance; the cluster-admin
binding and the daemon's privileged, writable node-root mount are
documented as the deliberate upstream grants they are, with the
standing instruction that the managed namespaces stay admin-only and
that the observed arm64 re-exec failure is a fidelity limit, not
containment; and the asset validator's single-decode extension
covers init containers beside every Deployment container and the
os-image ConfigMap's image fields.

### The layer (increment 2)

The verdict the increment exists to produce: **the machine-config
layer is the create path's own work, and the pool contract is
verified on every full-profile cluster.** The layer lives in
`internal/layers/machineconfig` (name `machine-config`), registered
after service-ca — its operand pods mount the serving-cert secrets
the service-ca signer mints — and before route-shim. The probe's
machinery moved into the layer rather than being forked — the eight
committed sources, the render and its byte-identity pin, the pins,
the CVO-less preconditions, the waits — and the proof package
(`internal/verify/mco`) is deleted: its subject became a layer, and
two installers of one operator is duplication nothing needed. With
it went the import-boundary test (a layer is shipped code by design)
and the committed CRD copies. The tagged integration test is
rewritten as `TestMachineConfigLayer`: a default full-profile create
— no layer settings, the consumer's exact path — with every layer
check asserted present, the machineconfiguration API independently
discovered served, and both pools' provenance independently read
(rendered-config name, controller-version annotation, source count).

The CRD move, landed as the round's first commit: the thirteen
prerequisites entered the openshift-api-crds layer's `CRDSources`
(20 → 33), every entry byte-identical to the proof's committed
`CRDDigests` (verified before the move). The layer's preflight reads
all thirteen Established and names the openshift-api-crds layer when
one is missing; a hermetic test pins every name of the layer's
`requiredCRDs` against `CRDSources` so the two tables cannot drift
apart silently. internalreleaseimages and machineconfignodes ship no
plain-Default variant (SelfManagedHA and SelfManagedHA-Default are
the kind cluster's), recorded in the table's comment. The layer's
error messages call the thirteen the operator's CRD prerequisites,
never "the machineconfiguration CRDs" — three belong to other groups.

The pull-secret, the security round's P2: the layer never reuses a
forced server-side apply for `openshift-config/pull-secret`.
`ensurePullSecret` is create-only — the empty `{"auths":{}}` fixture
is created when the secret is absent; an existing secret is accepted
exactly when it is that fixture (a re-run's own write); anything
else — a populated secret, a wrong type, a missing key — is refused
without quoting its data, because upstream embeds the secret's
contents verbatim in every node's MachineConfig ignition
(`templates/common/_base/files/pull-secret.yaml`): overwriting would
destroy a real credential, and adopting would smuggle unknown bytes
into that ignition. Unit-proven at all four paths, including that a
populated secret survives the refusal byte-identical. The
machine-config-server's TLS secret is never seeded to force its
rollout — recorded in the package doc as a standing decision (a
host-network bootstrap server serves ignition that can include a
bootstrap credential; its review is a separate decision).

Apply: preflight refusals (the config APIs served, the master node
label, the service-ca CA bundle published, the thirteen CRD
prerequisites Established), the preconditions, the validated decoded
asset (one decode for both the validation and the apply), the
operator and controller rollout waits, the daemon and server state
recorded (`requireDaemonSidecar` kept as the startup check on the
pinned sidecar image — Ready means running at the pinned commit, no
readiness probe exists; provenance is Verify's image comparison, and
the five-minute budget proved generous and was kept as is), and the
two pools' managed waits — which now require the rendered
MachineConfigs' `generated-by-controller-version` annotation to
equal `OperatorCommit` exactly, never merely be nonempty: the layer
claims pinned-controller provenance, so a config rendered by any
other controller is drift. The comparison is unit-pinned and
regression-tested at the Verify level.

Verify: read-only gates — the machineconfiguration API served (the
consumer's vantage on the CRD prerequisites, whose Established state
and real schema remain the openshift-api-crds layer's own check);
both Deployments Available with completed rollouts and at least one
available replica on exactly the pinned image; both operand
DaemonSets present, with the daemon pod template's kube-rbac-proxy
sidecar on exactly `KubeRbacProxyImage` — the image comparison is
the repin's provenance check, and container Ready is not — and the
controller Deployment's sidecar likewise; both pools managed with
pinned-commit provenance; and the ClusterOperator's conditions
recorded, never required (Degraded is this substrate's expected
verdict, observed in three timing-dependent shapes across runs).
Then the cluster-instance binding, then the custom-pool lifecycle
probe: a worker-inheriting pool under a token-derived name
(`mco-verify-<8-hex>`) the check creates labeled for the sweep,
drives to a rendered config, and removes with its rendered
MachineConfig — UID-preconditioned deletes throughout, the cleanup
detached from the caller's cancellation, and a leftover sweep gated
on label + token-derived name + age + UID, the service-ca layer's
namespace-sweep pattern at pool granularity. No node is labeled:
the probe pool's nodeSelector targets a probe-owned role key no node
carries, because a pool at zero matching nodes is rendered all the
same — the worker pool's shape on every cluster this layer serves
(an empty selector, by contrast, is skipped by the node controller
with a SelectingAll event — read at the pinned commit) — so Verify
mutates nothing but its own pool. The whole check is driven against
a fake apiserver through the public Verify in the unit suite (the
service-ca/monitoring pattern), with regressions for every refusal
path: a drifted operator image, a drifted sidecar in either
workload, an unmanaged pool, foreign controller provenance, a
replaced cluster, a render that never manages the probe pool, a
failing cleanup, a mid-probe cancellation, and the sweep's decision
table.

The asset validator's image coverage extended to the fields it
advertises (the carried checklist item): every Deployment container
and init container image, plus the os-image ConfigMap's three image
fields (`baseOSContainerImage`, `baseOSExtensionsContainerImage`,
`osImageURL` — each must be an exact digest ref or the honest empty
value), in the decode pass the layer already uses for apply.
Regression-tested by mutating the decoded asset: a tagged
init-container image and a non-digest os-image field are refused;
an emptied os-image field stays accepted.

**The FeatureGate collision, found live and fixed before landing.**
The first integration run failed — not on the machine-config check
but on service-ca's: its operator Deployment reported
MinimumReplicasUnavailable minutes after its own healthy Apply. The
live read found the cause: both layers write a status entry for the
version key `5.2.0` into the same FeatureGate singleton, and a
server-side apply of the `status.featureGates` list is
all-or-nothing — the last writer takes the whole list. The MCO's
14-gate entry had replaced the service-ca layer's 3-gate entry, and
the service-ca operator's feature-gate detector read it ~90 s later,
found `ShortCertRotation` unregistered, and died (exit 1, "graceful
termination failed, controllers terminated prematurely"),
crash-looping until the check caught the window. The increment-1
record's "the entry is keyed by version, so it coexists" claim held
only for different version keys — both layers pin payload version
5.2.0, so they are the same entry. The fix is the CVO's own shape: the payload-wide
union (the MCO's fourteen gates plus `ShortCertRotation`;
`ConfigurablePKI` and `TLSGroupPreferences` already overlapped), built
once in `internal/payload` — one source for the version key and the
gate table, applied by both layers under their own field managers —
with each layer's test pinning the gates its own pinned operator
queries against the one entry. Convergence proven live three ways on
one cluster: after the fix, a create re-run converged both entries to
the union, both operators recovered, an identical second re-run
restarted nothing, and `verify` passed every check including
service-ca and machine-config together. The union moves the pools'
rendered MachineConfig names (the ControllerConfig embeds the gate
set, so every role config re-renders): master →
`rendered-master-63e608dd…`, worker →
`rendered-worker-ed813759…` — deterministic per gate set, the same
mechanism a payload bump exercises, and the reason the pins list
says the rendered names move with the FeatureGate entry too. The
one-time transition restarted the MCO operator and controller once
each (exit 0, recovered within a minute) — operator-internal
behavior on a config change, not observed on the identical re-run.

The check-pins inventory gained the machine-config entry with a
wired checker: the eight committed manifests hashed against the
pinned commit (integrity) and the release-5.2 branch (staleness),
plus both image pairs re-read from the pinned tags — the operator
from quay.io/openshift and the sidecar from quay.io/brancz, the
second registry whose executable is re-scanned on every repin per
the §14 procedure. The drift messages carry the distinct re-pin
paths: the origin tag is not commit-mapped (re-probe and re-pin
together with the commit); the sidecar's tag is an upstream release
(re-pin from the release line and re-scan the executable). Both
tags' live manifest lists are recorded as testdata fixtures (their
bytes hash to the pinned list digests, asserted by the loader);
every refusal path is fixture-tested. The live report classifies
the entry current (24 entries; the one drifted entry is the CO
proof's Quay :master development feed, a pre-existing exclusion of
drift, not this round's). README carries the layer row (ten
layers), the pins row, the What-is-proven and Not-proven entries,
and the network-endpoint and emulation notes; maintenance.md
carries the bump procedure with the §14 executable re-scan, the otel
import paths named, and the FeatureGate union rule.

The trust boundary, documented before the layer registered (the
security round's P2): the rendered RBAC is upstream's own grant —
the operator's ServiceAccount is bound to cluster-admin, and the
daemon DaemonSet is privileged by design (hostPID, hostNetwork, and
a writable hostPath mount of the node's root filesystem, running as
root), because its job is to rewrite the node's OS. The managed
namespaces (the operator's own, the six on-prem infra namespaces,
openshift-config, openshift-config-managed, openshift-machine-api)
are reserved for admins on disposable clusters; the arm64 re-exec
failure is recorded as a fidelity limit, never containment.

The node-labels worker extension is not needed (the increment-1
evidence stands: the worker pool is fully managed at zero matching
nodes), and the probe's zero-node custom pool reuses exactly that
shape.

Live evidence (Docker Desktop 28.1.1, aarch64 host, kind node
v1.36.4 arm64, fresh full-profile cluster, all ten layers,
2026-12-06): `TestMachineConfigLayer` PASS in 208.40 s — the create
and ten layers, every layer check present and passing, the layer's
own Apply body ~30 s (operator rollout under emulation, the
ControllerConfig rendered, the controller rolled out, both
DaemonSets present, the daemon sidecar ready), both pools managed
(master → `rendered-master-63e608dda8b34db7fd1ce728cf9a9e22`,
worker → `rendered-worker-ed8137597de5d889c77105cb2eb273a3`, both
generated by exactly `b995189b…` from four source MachineConfigs
each), the daemon state recorded (`kube-rbac-proxy=ready` beside
`machine-config-daemon=waiting(CrashLoopBackOff)`, the last
termination the recorded re-exec refusal naming the pinned commit,
the node carrying no MCD annotations, the server pod pending in
ContainerCreating), and the custom-pool lifecycle probe run by the
same code the `verify` command runs. Hermetic suite green
(`-count=1`), `go vet` clean plain and with the integration tag,
golangci-lint 0 issues repo-wide, and the full unit suite passes.

Fidelity limits carried into the layer's record with their reasons:
the daemon never manages a node (its re-exec into the kind node's
Ubuntu-container root is refused; node annotations and the MCD
state never exist, and the master pool stays Updating at updated=0);
the machine-config-server never serves (its TLS secret is bootstrap
content the in-cluster rotator mints only where the machine API
exists, and the layer never seeds it); the rendered MachineConfigs
are real operator output that nothing applies to nodes; the OS-image
fields and the images.json's on-prem-only images are empty (nothing
on platform None renders or pulls them); the FeatureGate entry is
synthetic in content (the OSStreams and
UnifiedClusterManagedDNSAndLB deviations stand, recorded above);
and the rendered-config names move with the FeatureGate union and
the sidecar pin, deterministically.

Scope held: the CRD-table commit and the layer commit, the
check-pins entry and fixtures, the README/maintenance rows, the
service-ca layer's FeatureGate entry (the union fix — the one
cross-layer edit, forced by the collision above), and this record.
Increment 3 (the consumer contract: Sensor role discovery against
the real pools) is untouched this pass.

**The review round (increment 2's gate).** The review's two P1s,
both fixed. (1) The pull-secret's create-only discipline covered the
read path but not the race: `AlreadyExists` from the fixture create
proved only that someone won the race, not what landed — the winner
is now read back and held to the exact-fixture check (a fixture
winner is converged on and never replaced; an incompatible winner is
refused without quoting its data; both proven by unit regressions
driving the race with a first-read-NotFound reactor), and the fixture
check itself now rejects extra data keys. (2) Verify's sidecar
provenance was template-only: the named sidecars are now compared
against the pin on the live pods of both workloads that render them
(the controller Deployment's and the daemon DaemonSet's, listed by
their `k8s-app` labels), without requiring the daemon pod to become
Ready. The first live run of that check refused on every pod, and the
refusal was the check's own bug, not drift: it compared the container
status's image field, which the containerd runtime reports as the
image's ID — its config digest, a different form of the same bytes
(the pods reported `sha256:57fc683c…`, verified against the registry
to be the config digest of the pinned platform manifest). The check
then compared each live pod's own spec — the per-pod copy of the
workload template, where a pod that predates a repin carries the
previous reference until the rollout replaces it, the exact staleness
the review named. (The premise that this copy is immutable was wrong
— Kubernetes allows in-place updates of `spec.containers[*].image` —
and the next review round replaced the spec-only proof with the
running-state proof; see the second review round below.) A pinned template with a
stale live pod, a live pod whose spec declares no sidecar, and a
workload with no pods are all regression-tested refusals. The simplicity findings: the FeatureGate
status entry is built once in `internal/payload` (one source for the
version key and the gate table — the cross-layer equality test it
replaced compared gate names only and could pass with different
version keys), with both layers' `PayloadVersion` pins aliasing
`payload.Version`; and the check-pins quay image-pin comparison
(manifest-list decode plus both digest comparisons) is shared
between the service-ca and machine-config checkers, with the
component-specific re-pin paths kept. P3s: the landing note's
duplicated clause removed; the layers share one entry, not two
coexisting ones (the wrong claim in the deleted `featureGateName`
comment). Hermetic suite green after each fix; the live proof of
record is increment 2's, refreshed by this round's re-run: the
integration suite passed on a fresh full-profile cluster with every
fix in place (TestMachineConfigLayer PASS), the rendered bytes
unchanged (the union entry both layers write is byte-identical to the
one the increment-2 convergence already converged the cluster to).

**The second review round (increment 2's gate).** One P1: the live-pod proof accepted a matching pod spec without
proving the named sidecar running on a pod the workload owns — a
pinned spec is desired state, not running bytes (Kubernetes allows
in-place updates of `spec.containers[*].image`), and the `k8s-app`
label the check listed pods by is a list filter, not ownership, so an
unrelated pod carrying it could satisfy the daemon half while no
DaemonSet-owned pod existed. Fixed on both axes. (1) Ownership: the
check now lists the namespace's pods unfiltered and keeps only the
workloads' own, by controlling owner reference — Pod → DaemonSet for
the daemon, Pod → ReplicaSet → Deployment for the controller (the
ReplicaSet hop resolves the chain the Deployment's pods actually
hang from; a ReplicaSet that is gone means the pod is not the
Deployment's, and a ReplicaSet controlled by another Deployment
fails the UID comparison). A workload that owns no pods is a named
refusal. (2) Running state: each owned pod's sidecar must report a
container status that is Running — the sidecar's own state, never the
pod's readiness (the daemon container crash-loops beside a running
sidecar) — and whose `imageID` is exactly the pinned reference. The
`imageID` field is the one the substrate's containerd reports the
resolved `quay.io/…@sha256:…` reference in, confirmed live on both
operand pods before the check was written against it; the status's
`image` field beside it carries the config digest
(`sha256:57fc683c…` for the sidecar, `sha256:218f7e76…` for the
operator image), the form the first round's bug came from — the two
fields are inverted against the usual CRI shape on this runtime, and
the check's doc records the observation. A pod that reports no
container status for the sidecar — mid-creation, mid-replacement, or
an image the kubelet has not applied — is a named refusal, so the
spec-pinned-but-unstarted and spec-pinned-but-foreign-bytes states
both fail; the custom-pool probe stays withheld behind every one of
them, regression-tested per direction (missing status, not running,
foreign image ID, foreign label-matching pods on both ownership
chains, beside the kept stale-spec regression).

Live proof, both directions, on a full-profile cluster: with the
node's kubelet SIGSTOPped and the daemon pod force-deleted, the
DaemonSet controller's replacement pod (pinned spec, no container
status, `phase=Pending`) was refused by name with the probe withheld;
with the sidecar's image patched in place to the pre-repin v0.23.0
tag and the kubelet resumed to apply it (the container running
`…@sha256:a6075902…`), then the spec restored to the pin under a
frozen kubelet, the check refused on the image ID alone, naming both
references — the exact spec-pinned, foreign-bytes state the review
named. Both wedges self-healed once the kubelet resumed (the DS
controller replaces daemon pods within seconds, and the kubelet
restarts a container whose image drifted from the pod spec), and the
full CLI verify passed after each cycle. Two fidelity notes from
those probes, recorded per the verification round's observations:
daemon pods never become Ready on this substrate but the DaemonSet
controller still replaces them on template drift, so the
pinned-template-with-stale-live-pod state self-heals fast on a
healthy cluster — the check guards the wedge (a frozen controller or
kubelet) and the verification-during-rollout window, which is when
nothing else surfaces it; and the DaemonSet controller reaps
foreign selector-matching pods sub-second, so a planted foreign pod
cannot exercise the ownership filter live — the unit regressions
carry that direction, and the frozen-rollout probes are the only
faithful live reproductions. (The probes' one piece of collateral is
recorded for the substrate's file: a pod admitted while the
scc-admission webhook was unreachable — the node tainted NotReady by
the frozen kubelet, the webhook's own pod evicted with it — kept
`runAsNonRoot` without the webhook's injected `runAsUser` and wedged
in `CreateContainerConfigError` on an image that declares no user;
recreating the pod once the webhook was back healed it. Admission is
create-time only; the layer's own checks were never involved.)

**The third review round (increment 2's gate).** One P1: the
ReplicaSet hop resolved the pod's owner reference by name only —
after a same-name recreation of the ReplicaSet, a leftover pod
referencing the deleted original satisfied the controller half's
runtime gate even though the current Deployment owned no pods (the
reviewer's reproduction: Verify returned nil and created a probe
pool). The hop now treats a UID mismatch like NotFound, the same
identity discipline the DaemonSet and Deployment hops already held:
the owner reference's UID, never its name, is the identity at every
hop. Regression-extended per the review's spec: a pinned, running pod
referencing the current ReplicaSet's name under an old UID is refused
by name with the probe withheld and zero pool creations — red on the
parent commit (`Verify = <nil>`), green on the fix — beside the kept
foreign-pod, missing-status, not-running, foreign-image-ID, and
stale-spec directions; the ownership assertion now names the workload
each case refuses. The P2 landed with it: the closure table over the
two workloads is one pass over the namespace's pods now, dispatched
by the controlling owner kind (DaemonSet-owned pods checked directly,
ReplicaSet-owned pods through the chain to the Deployment, anything
else skipped without a read) — the same pods take the same reads as
the closure form, with the missing-pod refusals and both runtime
checks unchanged. Hermetic suite green (`-count=1`, 41 packages), vet
clean plain and integration-tagged, golangci-lint 0 issues, gofmt
clean. Canonical live proof re-run with the fix: `TestMachineConfigLayer`
PASS in 226.26 s on a fresh full-profile cluster — the layer's whole
Verify, the restructured live-pod check included, ran live over the
operator namespace's real pod set (the operator's ReplicaSet-owned
pod and the server DaemonSet's pods excluded by ownership), both
pools managed at the unchanged rendered names
(`rendered-master-63e608dd…`, `rendered-worker-ed813759…`) by the
pinned commit `b995189b…`. The replaced-ReplicaSet direction is
unit-proven only, like the foreign-pod direction before it: on a live
cluster the apiserver's garbage collector collects a pod whose
controlling ReplicaSet is gone, so the stale-reference state the fix
refuses exists only in the GC's collection window. Increment 3
(Sensor role discovery) remains the open checklist item.

**Increment 3a: the opt-in worker node.** The per-cluster knob, the
provider's node shape, and the two substrate mechanisms the canonical
gate needed — all landed together, gated by the canonical run below.
The public surface: `clusters.<name>.workers`, default 0 (an omitted
entry and an explicit 0 are the same shape), capped at 16 by the
same typo guard `count` has, and a create reusing an existing cluster
refuses on a Workers mismatch (`kind-ocp does not add or remove nodes
on reuse — delete and re-create`) exactly as it refuses a node-image
mismatch. The default-0 shape is byte-identical to the cluster
kind-ocp has always created: the kind config carries worker nodes
only when the count is positive, so nothing else in the cluster
config changes (regression-held by the provider's shape test). The
provider creates real kind worker-role nodes on the same pinned node
image, and worker-bearing clusters carry one kubeadm patch that the
default shape must not: `InitConfiguration.nodeRegistration.taints:
[]`. kind removes kubeadm's `node-role.kubernetes.io/control-plane`
taint itself, but only after create and only on single-node clusters
— and its removal step fails when the taint is already absent, which
is why the patch never applies at workers 0. With worker nodes the
taint would stay on the control-plane node, and OpenShift's operators
tolerate the master-keyed taint, not kind's control-plane-keyed one
(the service-ca operator among them): the substrate's control-plane
node is the schedulable master the profile schedules against — the
same truth the machine-config layer's `mastersSchedulable=true`
Scheduler object records. The node-labels layer gained its worker
half (hazard 5): every node carrying neither the control-plane nor
the master role gets `node-role.kubernetes.io/worker=""` — kind's
worker nodes join with no role label at all, and the worker
MachineConfigPool selects that label. The extension is inert on the
default shape (every node carries the control-plane role), and a
node carrying the master role without the control-plane one is
someone's deliberate configuration, never relabeled by the layer.

Three mechanisms beyond the checklist, recorded with their live
evidence:

- **The worker-node readiness gate** (create holds open until the
  requested nodes exist). kind joins worker nodes after the control
  plane answers, and the old readiness gate — every present node
  Ready — was satisfied by the control plane alone, so a
  worker-bearing create could run its layers before the worker
  registered; the one-pass node-labels layer would then miss it and
  the worker pool would never count it. The gate now requires the
  node count the create asked for (control plane plus workers), so
  the worker's registration and readiness are part of the create,
  bounded by the same `nodeReady` timeout; the single-node shape is
  unchanged (one node asked, one node required).
- **The operand-image pre-pull** (`provider.ImagePuller`, one crictl
  pull per node through the node's own containerd, implemented by the
  kind provisioner and refused when a runtime lacks it). The
  operator's daemon rollout wait passes only while every daemon pod
  is simultaneously available, and on this substrate each daemon pod
  is available only for the window between its container start and
  its re-exec crash; a node whose image pull starts its pod seconds
  after its peers' never coincides with them. The pre-pull removes
  the stagger — observed live, both pods of a two-node cluster
  started within the same second with both images already present.
- **The daemon-pod re-synchronization** (the ControllerConfig wait's
  recovery). The pre-pull aligns the pods' first start, but the
  first window is itself a race the chain can lose: the canonical
  run of 2026-12-07 lost it — both pods' containers started within
  the same second (events: Scheduled, Pulled already-present,
  Created, Started, all at :47), the operator's ten-minute
  `waitForDaemonsetRollout` still never saw
  `status.numberUnavailable` at zero, and the operands past the
  daemon sync were never applied. The operator's wait (read from the
  pinned commit) polls the DaemonSet every second and passes only at
  `numberUnavailable == 0`; the daemon pods carry no readiness probe
  (the pinned manifest has none), so a pod is Ready exactly while
  its containers run, and once CrashLoopBackOff staggers the two
  nodes' windows they never coincide again. The recovery: on a
  worker-bearing bootstrap (the single-node shape cannot fire it —
  the layer counts the create's worker nodes once and passes the flag
  down), when the ControllerConfig is still absent
  `daemonResyncGrace` (two minutes — far past a healthy chain's
  half-minute, so it never fires on one) and the daemon DaemonSet
  reports unavailable pods and its pod cohort is complete and
  settled — one active, bound pod it controls by UID on each node the
  layer's pre-bootstrap node list recorded (the list is read once at
  the layer's start, after the create's readiness gate made the node
  set final; the DaemonSet's separately reconciled
  `status.desiredNumberScheduled` is not proof of coverage), each
  showing the kubelet's own crash-loop verdict (the daemon container
  waiting in CrashLoopBackOff; a first non-zero exit is the pod's
  window ending, which the operator's own wait may still catch, so it
  is never evidence) — the wait deletes every pod the DaemonSet owns,
  each delete UID-preconditioned on the listed pod (a pod replaced
  under the same name between the list and the delete is the
  DaemonSet's own replacement, not removed), which restarts them
  together — pre-pulled, so no pull stagger — and recreates the
  coinciding window. A rollout still placing pods — a desired node
  without its pod, a pod terminating, unbound, or duplicated on one
  node — is left alone: restarting an incomplete cohort is a partial
  restart, not a re-synchronization. Measured live on
  the stuck cluster: a synchronized restart held `numberReady=2`
  with `numberUnavailable=0` for about a second and a half, the
  operator's running poll caught it, and the chain completed —
  ControllerConfig created, controller rolled out, server DaemonSet
  applied. The deletion changes no operator object: the DaemonSet
  recreates the pods, the kubelet genuinely starts them, and the
  daemon genuinely crashes again; nothing about the pools or the
  rendered configs is authored by anything but the operator. The
  wait itself is one poll through the kube package's shared bounded
  wait, so its deadline is real: every API call runs under the
  poll's deadline context, a condition reported met after the
  deadline is rejected, and the re-synchronization — a mutation
  inside the observation — cannot start once the deadline has
  passed. The wait is hermetically tested end to end (the stuck
  worker-bearing chain recovering through the deletion, the healthy
  chain never deleting, the single-node chain never re-synchronizing,
  the never-converging chain failing with the recorded refusal, a
  stalled read abandoned at the deadline with its late answer
  refused, and no delete starting past the deadline) beside the
  re-synchronization's own refusals (exactly the DaemonSet's own
  pods deleted, each with the listed pod's UID as the delete
  precondition — a same-label foreign pod, an orphan, and a
  stale-owner pod referencing a replaced DaemonSet all survive; a
  rollout still in progress untouched; a healthy rollout untouched;
  an absent DaemonSet not an error; a pod vanishing before its
  delete and a pod replaced under its name both tolerated).

One live-found bug in the monitoring layer, fixed on the way to the
canonical gate: on a worker-bearing cluster the scheduler put
Prometheus on the worker node, and the layer's proof — the query read
through the apiserver's service proxy — timed out forever
(`dial tcp 10.244.1.13:9090: i/o timeout`) while every other worker
pod answered cross-node from the control-plane node (measured live,
pod by pod) and node-local reads answered 200. The cause is the
ingress boundary's own design: the default-deny's only survivors are
the node's own root processes, and kindnet's exemption is per node —
the apiserver's proxied connection arrives at the worker as a remote
node IP, which the boundary drops. The fix pins the proof Prometheus
instance to the control-plane node (`nodeSelector
node-role.kubernetes.io/control-plane=""` — kind's own bootstrap
label, present on every kind cluster whatever layers the profile
carries, so an OLM+monitoring profile without the node-labels layer
stays valid; the master label that layer converges remains what the
substrate's own operator Deployments select), so the read path
shares the apiserver's node on every node count; the boundary is
unchanged — a workload's connection is refused from any node, local
or remote, because its source is a pod, not the node's root. Verify
now holds the pin as drift (a missing, emptied or wrong-key selector
is a named refusal — the check requires the exact key and value,
because a map read collapses a missing key into the empty value —
regression-tested beside the existing scope refusals), and the
rendered shape test asserts it independently. On the single-node
shape the pin changes nothing — Prometheus was already on the
control-plane node.

The canonical gate (fresh full-profile cluster, `workers: 1`,
2026-12-07): `TestMachineConfigLayerWithWorkerNode` PASS in 267.20 s,
re-run PASS in 248.31 s — the node shape read directly (exactly one
control-plane node carrying the master label and one worker node
carrying the worker label with neither control-plane nor master; no
control-plane NoSchedule taint on either node, the patch's effect
read live), every registered layer's check present and passing
(machine-config's Verify including the worker node's daemon pod in
the live sidecar proof), one daemon pod per node, both pools at
`status.machineCount=1` within the bounded wait (master and worker —
the MCO counts a node only toward its primary pool, so the worker
pool counting its machine is the increment's own gate), and both
pools' provenance exact: `rendered-master-63e608dd…` and
`rendered-worker-ed813759…`, each generated by exactly
`b995189b23e29ddfe6919c5bdd6972b01fd4f9e6` from four source
MachineConfigs, read from `spec.configuration` (the authoritative
link; `status.configuration` stays an empty object on this substrate
— the render controller's first pool write raced the node controller
and recovered on spec, so assertions read spec, never status). Two
readings recorded, never asserted: the MCO's own node controller
adds the worker label to the control-plane node
(`makeMasterNodeSchedulable`, the `mastersSchedulable=true` object's
effect — the pool counting is unaffected either way, master defers
over worker), and the daemon pods crash-loop exactly as on the
single-node shape (the re-exec refusal, the recorded fidelity limit).
The regression beside it: `TestMachineConfigLayer` (single-node,
default shape) PASS in 236.09 s with the unchanged rendered names —
the monitoring pin a no-op there. Hermetic suite green (`-count=1`),
`go vet` clean plain and integration-tagged, golangci-lint 0 issues,
gofmt clean. The worker-bearing cluster's create cost: one extra
kind node join (~6 s) plus the pre-pull (~30 s) inside the layer's
existing budgets. The cleanup-delete failures observed on two failed
runs (a failed create's cluster surviving the test's discarded
`Delete` error) are hygiene notes, not gates — the passing runs'
cleanups deleted their clusters, and the failing runs' leftovers
were deleted by hand; the test cleanups now log the delete error
instead of discarding it.

The review round that gated the increment hardened all of the above,
and the canonical gates were re-run on the corrected tree: the
re-synchronization now deletes only pods the daemon DaemonSet
controls by UID (each delete UID-preconditioned on the listed pod, so
a same-name replacement survives it) and only when every owned pod
shows the recorded crash loop (a slow or pending rollout is left
alone), it activates only on a worker-bearing bootstrap, and the
ControllerConfig wait it rides on is one poll through the kube
package's shared bounded wait (a stalled read abandoned at the
deadline, a late success refused, no delete past the deadline — all
hermetically tested); the create's readiness gate requires the
requested node count (a Ready control plane alone no longer opens a
worker-bearing cluster's layers); the monitoring pin keys on kind's
own `node-role.kubernetes.io/control-plane` label instead of the
node-labels layer's master label, so an OLM+monitoring profile
without node-labels is valid — the monitoring slice's integration
test now runs exactly that profile and passed — and Verify requires
the exact key and value (a wrong-key singleton selector is a named
refusal, because a map read collapses a missing key into the empty
value); the integration test's direct role assertions check label
presence rather than collapsing absent into empty, its daemon
per-node tally counts only the DaemonSet's own pods by controlling
UID, and the pool-count STOP gate's read runs under the poll's
context so its five-minute bound is real. On the corrected tree:
`TestMachineConfigLayerWithWorkerNode` PASS in 260.96 s (natural
window won again — the recovery armed and unfired, the monitoring
proof passing on the control-plane pin), `TestMachineConfigLayer`
(single-node regression) PASS in 223.53 s with the unchanged rendered
names and both worker mechanisms inert, and
`TestCreateWithMonitoringLayer` PASS in 291.75 s on the
node-labels-less profile. Hermetic suite green (`-count=1`), `go
vet` clean plain and integration-tagged, golangci-lint 0 issues,
gofmt clean.

The second review round re-hardened the recovery itself, on two
findings reproduced with scratch overlays against the passing
canonical runs (its P1s), and the canonical gates were re-run on the
corrected tree. First, the recovery could restart an incomplete
rollout: it checked every owned pod the list returned but never
required a pod on every expected node, so a staged desired=2 with
one placed crash-looping pod drew a single-pod delete — a partial
restart, not a re-synchronization. The gate now requires a complete
and settled cohort before the first delete: one active (not
terminating), bound (node-assigned), UID-owned pod per node, alone on
it, covering exactly the DaemonSet's desired count
(`status.desiredNumberScheduled`, the DaemonSet controller's own
count of the nodes a daemon pod belongs on). And a single non-zero
exit is no longer crash-loop evidence: only the kubelet's
CrashLoopBackOff mark is, because a first failure is the pod's
available window ending, which the operator's own wait may still
catch. Second, the shared poll checked the deadline only on entry to
the callback, so a pod LIST that started in budget could return a
decoded result after cancellation and the deletes followed it past
the deadline; the deadline is now re-checked before entering recovery
(an observation decoded late never authorizes it — proven by the
recovery's own reads never happening) and immediately before every
delete (an expiry between deletes stops the attempt where it is).
The deadline predicate is one exported helper beside the shared poll
(`kube.PastDeadline`, timestamp beside ctx.Err), so the mutation
gates cannot drift from the wait that bounds them. Hermetic proof:
each new refusal direction was verified red against its pre-fix code
before landing — the four incomplete-cohort shapes (a desired node
without its pod, a terminating pod, duplicate pods on one node, an
unbound pod), the first-failure-before-CrashLoopBackOff shape, and
the three deadline shapes (a ControllerConfig read decoding after
the deadline, a late pod LIST, expiry between deletes). The P2s
landed with them: the recovery and pre-pull comments now carry the
standing invariants with the measured trial history kept here, and
the ControllerConfig comments state what the pinned commit actually
does — read at b995189b: the operator's safety controllerconfig sync
re-renders an existing ControllerConfig and errors when none exists
(it cannot bootstrap one), so on this substrate the ControllerConfig
appears only through the controller sync that runs after the daemon
rollout wait passes — exactly the race the pre-pull and the
re-synchronization exist to win. On the corrected tree:
`TestMachineConfigLayerWithWorkerNode` PASS in 239.22 s (natural
window won again — the recovery armed and unfired, the pre-pull fired
at workerNodes=1, both pools at machineCount=1 through the STOP-gate
wait) and `TestMachineConfigLayer` (single-node regression) PASS in
221.11 s, both with the unchanged rendered names
(`rendered-master-63e608dd…`, `rendered-worker-ed813759…`) and the
pinned controller provenance. Hermetic suite green (`-count=1`), `go
vet` clean plain and integration-tagged, golangci-lint 0 issues,
gofmt clean. Increment 3b (the consumer proof) remains the open
checklist item.

The third review round found two correctness failures — both
reproduced with scratch overlays against the passing canonical runs —
and re-hardened the two mechanisms above on the corrected tree. First,
the recovery's "expected nodes" truth was still the DaemonSet's own
status: `status.desiredNumberScheduled` is reconciled separately from
the node set the create built, so a staged desired=1 with one
crash-looping pod and a missing worker pod drew a single-pod delete —
a partial restart the count called complete. The cohort coverage now
holds to the layer's own pre-bootstrap node LIST: the one list that
already counted the workers (renamed `listBootstrapNodes`) also keeps
every node's name, and the recovery requires one active, bound,
UID-owned crash-looping pod on each recorded node before deleting
anything — no second node LIST, and the DaemonSet status is consulted
only for existence, unavailable pods, and the ownership UID. Three
new refusal directions, each verified red against the pre-fix gate
before the fix landed: the status undercount (desired=1, one placed
pod, two recorded nodes) is inert; an equal-count cohort on the wrong
nodes (two crash-looping pods, one on a node the list never recorded)
is inert — equal count is not coverage; and a pod the DaemonSet owns
on a node outside the recorded set restarts with the cohort when
every recorded node is covered, because skipping it would stagger the
very restart the recovery exists to synchronize (this direction is
red pre-fix too: the old count comparison held it inert). Second,
verify reported `nodes-ready PASS` after a recorded worker
disappeared, because the check asked only the nodes that answered the
LIST. The readiness check now requires at least the state record's
`Workers` plus one — the record snapshot read after selection drives
it (the same one read that drives every record-derived check; an
unreadable or missing record degrades to the one-node minimum and
fails `managed-state`, and a legacy record without the field degrades
the same way, never a false FAIL) — and the missing-worker shape
(`Workers=1`, only the Ready control plane) was verified red against
the pre-fix check before the fix landed, with both-nodes-Ready as the
positive control. The P2 landed with them: the shared poll now uses
the `kube.PastDeadline` predicate literally — on entry to every tick
and after every observation, where it previously checked the
timestamp only at entry and only `ctx.Err` after — so the poll and
the mutation gates share one definition with no drift, and the
predicate's own unit test pins its truth table including the
deadline-past-timer-not-fired state (a hand-rolled context, because
the stdlib fires the timer at once). On the corrected tree:
`TestMachineConfigLayerWithWorkerNode` PASS in 267.75 s (natural
window won again — the recovery armed and unfired, zero
re-synchronized lines, the pre-pull at workerNodes=1, both pools
managed with the unchanged rendered names and the pinned controller
provenance, the cleanup deleting both nodes) and
`TestMachineConfigLayer` (single-node regression) PASS in 215.68 s
(no pre-pull, no re-synchronization, rendered names byte-identical).
Hermetic suite green (`-count=1`), `go vet` clean plain and
integration-tagged, golangci-lint 0 issues, gofmt clean.

The fourth review round found two more correctness failures in the
same two mechanisms and confirmed the coverage-only rule for pods on
nodes outside the recorded set. First, the cohort gate checked
`deletionTimestamp` but not phase: a terminal pod — the exact shape
the pod garbage collector produces by patching the phase to Failed
while preserving the rest of the status before its own deletion —
still carried its CrashLoopBackOff verdict, passed every gate check,
and authorized deleting the live pod beside it. The gate now treats
Failed and Succeeded as inactive: a terminal pod's kubelet no longer
restarts its containers, so the crash-loop verdict its status retains
is stale evidence and the cohort is mid-transition, not settled. The
refusal direction was verified red against the pre-fix gate before
the fix landed (one Running crash-looping pod plus one bound UID-owned
Failed pod retaining CrashLoopBackOff with no deletion timestamp drew
both deletes); the refusal holds for extra owned pods on unrecorded
nodes too, since every owned pod meets the same active, bound,
unique, crash-looping checks, and the active-cohort positive control
now stages Running pods (the test helper's phase). Second, the third
round's fix had moved the record snapshot ahead of the readiness
LIST, opening a staleness window the review reproduced through public
Verify: a record removed during the LIST let the stale snapshot drive
everything — the readiness check ran with the vanished record's
worker expectation, the identity check ran, and the layer checks
passed, with no `managed-state` FAIL. The ordering is restored: the
readiness LIST runs first and returns its result and its Ready count,
the record is read once after it, and the record's `Workers`+1
minimum is applied to the collected result — only to a passing
result, so the read-error, not-Ready, and zero-nodes details keep
their precedence — with one LIST and one record read throughout. The
removal-during-the-LIST shape was verified red against the pre-fix
ordering (nodes-ready FAILed on the vanished record's `Workers=1`,
`layer:one` PASSed, no managed-state FAIL, the kube-system identity
query ran); after the fix the readiness result comes from the
one-node floor, managed-state FAILs, and verify stops there. The
simplicity finding landed with them: the single-use
`controllerConfigExists` adapter is inlined into the ControllerConfig
wait's poll closure — one GET and a switch on success, NotFound, and
other errors, preserving all three outcomes — and the pre-pull and
wait comments now carry the standing invariants only, with the
measured-trial history kept here. On the corrected tree:
`TestMachineConfigLayerWithWorkerNode` PASS in 260.86 s (pre-pull at
workerNodes=1, the recovery armed and unfired with zero
re-synchronized lines, both pools managed with the unchanged rendered
names and the pinned controller provenance, the cleanup deleting both
nodes) and `TestMachineConfigLayer` (single-node regression) PASS in
223.98 s (no pre-pull, no re-synchronization, rendered names
byte-identical, the cleanup deleting the cluster). The first
worker-gate attempt this round failed on an environmental blip —
Docker Desktop's embedded DNS returned NXDOMAIN for quay's CDN host
while the host resolver and public resolvers answered — and the
unchanged tree passed on retry once the embedded DNS recovered.
Hermetic suite green (`-count=1`), `go vet` clean plain and
integration-tagged, golangci-lint 0 issues, gofmt clean,
`git diff --check` clean. The commit and the roadmap tick remain
gated on review and security, per the PO's ordering.

The fifth review round found one more correctness failure in the same
mechanism: the re-synchronization treated an absent ControllerConfig
plus a settled crash-looping cohort as proof the daemon rollout was
stuck, but the operator's syncs apply the operands in order — the
controller Deployment appears only after the daemon rollout wait
passes, and the ControllerConfig only after that Deployment's own
rollout wait (up to ten minutes) — and the daemon pods sit in
CrashLoopBackOff through that later wait exactly as a stuck rollout's
do. The recovery could therefore restart every daemon pod on a chain
that had already cleared the daemon stage; the review reproduced it
with a full-wait overlay staging an existing, not-yet-rolled-out
Deployment beside the crash-looping cohort. The fix is a stage gate
at the top of `resyncStuckDaemonPods`: GET the machine-config-
controller Deployment under the wait's own poll deadline — present,
the pods are left alone and the wait keeps waiting for the
ControllerConfig; a read failure other than NotFound is carried as
the attempt's problem, so an unreadable stage cannot authorize
deletes; only NotFound lets the stuck-rollout checks proceed. All
three refusal directions were verified red against the pre-fix tree
before the fix landed: the Deployment-present shape drew both
UID-preconditioned deletes, the unreadable-Deployment shape drew
them and returned no problem (no Deployment read existed to fail),
and the full-wait regression — the Deployment present and not ready,
the ControllerConfig absent past the grace, one grace-armed attempt
at the poll's 1 s tick under a 1500 ms budget — drew both deletes
with the stage gate never consulted; after the fix all three hold
with zero deletes, the gate provably consulted, and the
absent-Deployment positive control still firing. The non-blocking
comment fix landed with it: the kind provider's negative-worker-count
note claimed make and range-over-int panic on a negative count — the
loop yields zero iterations and the `max` keeps make's capacity
non-negative — and the comment now records that. On the fixed tree:
`TestMachineConfigLayerWithWorkerNode` PASS in 259.94 s (pre-pull at
workerNodes=1, zero re-synchronized lines, the operator rendered its
ControllerConfig, the machine-config-controller running, daemon
desired=2 with the recorded re-exec crash on both nodes, both pools
managed — `rendered-master-63e608dd…`/`rendered-worker-ed813759…`,
byte-identical to every prior round — the cleanup deleting both
nodes) and `TestMachineConfigLayer` (single-node regression) PASS in
311.50 s (no pre-pull, zero re-synchronization, rendered names
byte-identical, the cleanup deleting the cluster). Hermetic suite
green (`-count=1`), `go vet` clean plain and integration-tagged,
golangci-lint 0 issues, gofmt clean, `git diff --check` clean. The
commit and the roadmap tick remain gated on review and security, per
the PO's ordering.

The interlude between the fifth round and the landing: the
service-ca layer's pinned operator digest was garbage-collected
upstream (the pin death recorded in §14's emergency repin,
`84ce706` on main), and with it every fresh full-profile create —
including this increment's gates — failed before the layers ran.
The 3a tree was preserved whole as one WIP commit (`fcecf81`) and
main merged in (`5c9b40a`: the repin, a docs round, and the
`list -o json` feature; the merge's own record documents its
conflict resolutions). The PO ordered the live gates re-run on
the merged tree rather than citing the fifth round's timings,
because that evidence ran against the dead pin's substrate.

The merged-tree gates (2026-12-08, `5c9b40a`): static gates
green — build, the full hermetic suite fresh (`-count=1`, 41
packages), `go vet` clean plain and integration-tagged,
golangci-lint 0 issues, gofmt clean, `git diff --check` clean.
The three live gates, each on a fresh cluster:
`TestMachineConfigLayerWithWorkerNode` PASS in 271.82 s (the
pre-pull at workerNodes=1, the recovery armed and unfired with
zero re-synchronized lines, the operator rendering its
ControllerConfig, the machine-config-controller running, both
pools at `status.machineCount=1` through the STOP gate with the
unchanged rendered names
`rendered-master-63e608dd…`/`rendered-worker-ed813759…` and the
pinned `b995189b…` provenance, the daemon desired=2 with the
recorded re-exec crash on both nodes, the cleanup deleting both
nodes), `TestMachineConfigLayer` PASS in 238.04 s (single-node,
no pre-pull, zero re-synchronization, rendered names
byte-identical, the cleanup deleting the cluster), and
`TestCreateWithMonitoringLayer` PASS in 320.61 s (the
node-labels-less OLM+monitoring profile, the control-plane pin's
own test, the cleanup deleting the cluster). No clusters left
behind: each run's cleanup deleted its own, and the only other
clusters on the daemon during the runs belonged to an unrelated
in-flight integration run from another session (which cleaned up
after itself) — a concurrency note, recorded because two of the
three gates shared the Docker daemon with it and passed anyway.

The security round — the first over the 3a diff, run after the
live gates per the PO's ordering — found nothing to fix. Verified
by reading the `8d3ac34..fcecf81` diff against the live tree and
by first-hand checks: the re-synchronization's deletes are
deadline-bounded on all three checkpoints (tick entry, recovery
entry, immediately before every delete — `kube.PastDeadline`, the
same predicate the shared poll consults), scoped twice to the
DaemonSet's own pods (controlling-owner UID in the candidate
filter, per-pod UID delete preconditions), stage-gated on the
controller Deployment's absence, unreachable on the single-node
shape, and hermetically proven in every refusal direction the
record claims; the ImagePuller surface is one `docker exec …
crictl pull <ref>` argv array per node container (no shell, no
user-controllable string — the refs are the two pinned digest
constants), refused loudly when the runtime lacks the capability
and never wired in Verify; the control-plane-taint patch is a
constant kubeadm patch applied only at workers > 0, the default
shape byte-identical; the node-labels worker extension is an
add-only server-side apply claiming exactly one label key, never
touching a node that carries the master role without the
control-plane one; the monitoring control-plane pin is placement
only (the ingress boundary unchanged) with Verify requiring the
exact single-key selector; the readiness check runs its LIST
before the record read and applies the `Workers`+1 minimum only
to a passing result. Supply chain: the 3a diff adds no image
reference, registry, or digest — the two pre-pulled refs are the
operator and sidecar pins that predate it, whose executable scans
are already recorded — and `make check-pins` on the merged tree
reports every 3a-relevant entry current (the three drifted
entries are the known informational ones: the openshift/api
module, the StackRox chart 500.0.1 release, the CO `:master`
feed). The merge interaction is disjoint: `list -o json` emits
its own pinned field set (the `workers` record field does not
leak into it), `CachedKubeconfig` is additive, and the create
JSON carries `workers` with `omitempty`, so the default shape's
output is unchanged. The integration tests removed no assertions;
the monitoring test strengthened (it now proves the pin on a
profile without node-labels). With that, §7's 3a is ticked and
the increment is committed; 3b (the consumer proof) remains the
open checklist item.

The review round over the landed 3a (2026-12-09, on `816b548`)
found one P1 and reproduced it before reporting: the
re-synchronization read the controller Deployment stage gate
before it read the DaemonSet and listed the pods, so a Deployment
the operator applied during those reads — the daemon stage
clearing under the recovery's own observation — was missed, and
the recovery deleted both daemon pods after the chain had already
passed the stage the gate exists to protect. The fix moves the
existing GET after the cohort validation, immediately before the
first delete: no new API call, the same fail-closed read handling
(an unreadable Deployment is carried as the attempt's problem,
never guessed past), the same UID-preconditioned deletes, the same
deadline check before every delete. The doc comment states what
the move does and does not buy: it orders the check against the
mutation — the narrowest window the API offers — and is not an
atomic guard across the two resources. The regression is its own
direction in TestResyncStuckDaemonPods (a pod-LIST reactor that
stages the controller Deployment mid-LIST; the expectation is zero
deletes and both pods surviving), and it was proven against the
pre-fix tree before landing: on the stashed pre-fix source it
fails with exactly the reviewer's shape — two UID-preconditioned
deletes (`pod-a-uid`, `pod-b-uid`) issued after the Deployment had
landed. The absent-Deployment positive control (the stuck rollout
deleting exactly the DaemonSet's own two pods) is unchanged and
passing. The review's P2 — yaml.v3 silently truncating fractional
floats in int config fields (`workers: 1.5` resolves to 1, a
behavior `count` already had; wrong types are refused loudly and
the 0..16 bound holds) — is deferred to a separate follow-up by
the review's own instruction, recorded in future-work as
`kind-ocp-strict-int-yaml`.

The gates on the fixed tree (2026-12-09): build exit 0; the full
hermetic suite fresh (`-count=1`, 41 packages, zero failures);
`go vet` clean plain and integration-tagged; golangci-lint 0
issues; gofmt clean; `git diff --check` clean. The worker live
gate on a fresh cluster, the Docker daemon otherwise idle before
and after: `TestMachineConfigLayerWithWorkerNode` PASS in 239.63 s
— the pre-pull at workerNodes=1 (both pinned digests), the
recovery armed and unfired with zero re-synchronized lines, the
operator rendering its ControllerConfig, the machine-config-
controller running, the daemon desired=2 with the recorded re-exec
crash on both nodes and the sidecar ready on both, no MCD
annotations on either node, both pools managed with the
byte-identical rendered names
(`rendered-master-63e608dd…`/`rendered-worker-ed813759…`,
controller `b995189b…`, 4 sources each), both pools through the
five-minute STOP gate at `status.machineCount=1`, the per-node
daemon tally at one owned pod per node, every registered layer's
Verify passing on the worker-bearing cluster, and the cleanup
deleting the cluster. The single-node gate was not re-run: the
recovery is unreachable on that shape (`workerBearing=false`), and
the reorder touches only the recovery's own body — the hermetic
suite covers the single-node directions unchanged.

**Increment 3b: the consumer proof.** The last open increment,
landed as the proof package `internal/verify/stackrox` and the
tagged integration test `TestStackRoxSensorRoleDiscovery`, plus the
smallest example surface the proof needs. The consumer bar —
StackRox Sensor's compliance node-role discovery (ROX-34167) seeing
the real pools, including custom-pool add/role-key-change/remove —
is proven live end to end: the test drives the example with
`--count 2 --sensor-workers 1 --compliance` and the proof's two
values overrides, then proves the contract on what the example
built.

The example's two opt-in flags, both off by default (the non-goals
held: the chart pin stays 500.0.0, the example stays compliance-off
and installs no operator, no worker nodes for anyone else):

- `--sensor-workers N` sets the worker count on every Sensor
  cluster through kind-ocp's own per-cluster `workers` knob — the
  one increment 3a landed — scoped to the recipe's topology split
  (Central stays single-node). Reuse refuses a shape mismatch, so
  the flag is part of the cluster identity, exactly as 3a recorded.
- `--compliance` scopes the scc-admission layer's watched namespaces
  to the union its consumers need: the layer's documented default
  list plus `openshift-compliance`, the Compliance Operator's
  namespace, whose scanner pods need the same UID injection the
  layer performs. The whole-list-replaces-the-default rule is why
  the defaults are spelled out at the flag, and the setting is
  prefix-wide (one layer configuration per prefix; the extra
  namespace is inert on the Central cluster, where nothing creates
  it).

The chart repin: both 500.0.0 tarballs were re-published upstream
on 2026-12-08 (the day 500.0.1 shipped), moving the same-tag bytes
under the committed pins — the security round's 3b prerequisite,
resolved as the documented procedure directs: the digests
re-recorded from the repository's `index.yaml`
(`c5b54741…`/`549496a0…`, 2026-12-09), the version kept at 500.0.0,
the same-tag re-publish noted beside the pins and in the README's
table. The live gate verified the repinned archives end to end
(the example's fetch verifies before extraction, and it fetched and
verified both).

The proof's image pins: one public master-build family,
digest-pinned in `internal/verify/stackrox/pins.go` — the discovery
feature ships on stackrox master only (merged as #24020, with the
empty-pool skip in #24396), so the proof points both charts at the
CI build of a master commit descending from both: tag
`5.1.x-834-g15d36bd596` (commit `15d36bd596…`, the origin/master
head at probe time, 2026-12-08) on both `quay.io/stackrox-io/main`
(manifest list `sha256:899a9327…`) and
`quay.io/stackrox-io/central-db` (`sha256:f732627c…`), each list
verified at pin time to carry linux/amd64 and linux/arm64 children
(recorded in the pin comments) so every host pulls its own platform
natively — the CO proof's pin discipline, not the MCO layer's
single-platform one, because this family is multi-arch by design.
The values overrides are rendered from the pins at run time (the
Central override pinning `central.image` and `central.db.image`,
the Sensor override pinning `image.main` and setting
`ROX_COMPLIANCE_CUSTOM_NODE_ROLES=true` through
`customize.sensor.envVars` — the merged feature's Sensor-side gate,
default off), written 0600 outside the trees the example rewrites.
The pins' nature (a development feed, one commit's bytes
deliberately), expiry (re-probe when the live gate next runs), and
removal note (retire the whole override once a released chart's
appVersion carries the feature) live in the pin file; check-pins
carries the family as its own entry (a same-tag digest check
against the registry, exactly what the 500.0.0 re-publish makes
worth checking) with the maintenance row beside it.

The proof itself, on the substrate the example built:

1. **The Sensor pod** — the chart's sensor Deployment's own pod (the
   owner chain resolved: Pod → ReplicaSet → Deployment), its spec
   carrying exactly the pinned reference, its container status
   Running with `imageID` exactly the pinned manifest-list
   reference (the form this substrate's containerd reports the
   resolved reference in, the MCO round's observation holding for a
   list digest too), and the discovery gate `true` in its
   environment.
2. **The Compliance Operator** — installed through
   `internal/verify/compliance` (never the example), the existing
   fitness proof whole: CSV `compliance-operator.v1.11.0-dev`
   Succeeded, the operator Deployment rolled out, the default
   ProfileBundles VALID, and one ocp4-cis scan to real results
   (54 PASS, 13 FAIL — a first-both-present snapshot of the
   in-flight aggregation, not a terminal tally; the counts vary run
   to run) — the compliance increment's own contract
   riding along, not an assertion of this one. The scan is also the
   live proof the scc-admission watching works: the scanner pods
   run non-root without a UID and only the layer's injection makes
   them run.
3. **Central's live API** — over a localhost port-forward to the
   Central pod, TLS verified against the CA the chart's install
   hook wrote (read through the authenticated Kubernetes API),
   basic auth as the admin the example provisioned (read from the
   example's documented work directory, verified private first).
   The Sensor cluster's registration read by name; the compliance
   integration waited active (Central knowing the `ocp4-cis-node`
   profile for the cluster — the scan config's creation validates
   it); the scan configuration created through the v2 API with no
   explicit roles, the unique node profile `ocp4-cis-node` (unique
   against the compliance proof's own ocp4-cis scan-setting
   binding, which Central's external-binding conflict check would
   refuse), and a valid daily schedule — a configuration without
   one wedges the Sensor's connection instead of failing loudly.
4. **The ScanSetting** — the sensor-written, stackrox-labeled
   object in `openshift-compliance` (the three
   `app.kubernetes.io/*` sensor labels checked, so only an object
   the Sensor wrote can satisfy the proof), its top-level `roles`
   (the CRD inlines its settings) compared as a set — the Sensor
   writes them in its own order, observed live as `[worker
   master]` against the proof's sorted expectation in the first
   gate attempt. The expected set is always computed from the live
   pools — the union over pools with `machineCount ≥ 1` of
   nodeSelector role keys ∪ MC-selector role values, the merged
   discovery's own rule — so the assertion binds the third-party
   consumer to the real operator's real state, never to a
   hand-written expectation.
5. **The custom-pool lifecycle** — a probe-owned pool (token-named,
   worker-inheriting MC selector, UID-preconditioned delete,
   cleanup on every path restoring the node's probe labels), driven
   through add, role-key change, and remove on the dual-labeled
   worker node. Each step first gates on the substrate (the MCO's
   own machineCounts, read live: the custom pool counting exactly
   the one worker node as its primary, the master pool unchanged),
   then requires the live-computed expected set to be the step's
   named set, then waits for the ScanSetting to converge to exactly
   it.

Two substrate truths the lifecycle's design had to respect, both
read from the pinned MCO commit's source and confirmed live:

- The MCO's node controller ignores node-label updates on this
  substrate: `updateNode` gates on `isNodeManaged`, which requires
  the daemon's `currentConfig` annotation — the annotation the
  crash-looping daemon never writes (3a's "no MCD annotations on
  either node"). Pool counts therefore move only through
  node-registration and pool-object events: the probe labels the
  worker node BEFORE creating the pool and BEFORE moving the pool's
  selector, so the pool's own creation/render/spec-update events
  are what count it. The order is pinned by a hermetic test (the
  create reactor refuses a pool whose node does not yet carry the
  role key).
- The worker pool's machineCount is therefore stale (it keeps its
  last count while the custom pool holds the node) — the direct
  consequence of the recorded daemon fidelity limit, and the reason
  the step gates require the custom and master counts but never the
  worker pool's. The oracle handles both worlds: the union is
  `{master, worker, custom}` whether "worker" comes from the stale
  worker pool or — as on real OCP, the checklist's own parenthetical
  — from the custom pool's worker-inheriting MC selector while the
  worker pool is empty.

The canonical gate (fresh clusters, Docker idle before and after,
2026-12-09): `TestStackRoxSensorRoleDiscovery` PASS in 753.52 s.
The example's phases: both full-profile clusters created (the
worker-bearing Sensor cluster with the pre-pull at workerNodes=1,
the 3a machinery unchanged), both repinned charts fetched and
verified, Central deployed from the master-build family (~2 min),
the Sensor deployed and HEALTHY. The proof's phases: the Sensor pod
pinned with the gate on; the Compliance Operator proven fit
(~92 s); the integration active and the scan configuration created
the moment after; the ScanSetting reporting the standing roles
`{master, worker}` one second after the create; and the lifecycle —
add converging to `{master, stackrox-3b-…, worker}` in 5 s, the
role-key change to `{master, stackrox-3b-…r, worker}` in 6 s, the
remove back to `{master, worker}` in 5 s — the Sensor's five-second
reconcile debounce visible in every step. The cleanup deleted both
clusters. Two earlier gate attempts failed on the proof's own
assertions, not the substrate: the first compared the roles as a
sorted string (the Sensor's map-iteration order), the second gated
on the worker pool re-counting to zero — real-OCP behavior the
substrate's daemon fidelity limit cannot produce; both fixes are
hermetically pinned, and the substrate truths they encode are
recorded above.

Fidelity limits recorded: the daemon crash-loop keeps pools
Updating/updated=0 (machineCount unaffected — the standing shape
this proof reads); the MCO ignores node-label updates (the
`isNodeManaged` annotation gate), so pool counts move only through
pool-object events and the worker pool's count is stale while a
custom pool holds the node; the discovery feature is absent from
the pinned chart (master-build images only, the pin's removal note
in the pin file); the master-build family is a development feed
whose bytes are one commit's, deliberately — upstream movement
mints a new tag, and the check-pins entry compares the pinned tag's
digest, not the family's head.

Static gates on the landed tree: build exit 0; the full hermetic
suite fresh (`-count=1`, zero failures); `go vet` clean plain and
integration-tagged; golangci-lint 0 issues; gofmt clean;
`git diff --check` clean; `make check-pins` complete — the family
entry current against the live registry, the charts entry carrying
only the known informational newer-release note (500.0.1 published
above the pinned 500.0.0). The integration target's timeout moved
60 m → 180 m for the suite that now includes this proof (two
full-profile clusters, the CO proof, and the lifecycle on top of
everything the suite already ran). The review round's non-blocking
comment fix rode along: the re-synchronization's doc comments now
keep one stage-gate explanation at the GET, saying the Deployment's
absence permits the recovery when the other checks pass — never
that it proves the operator is still inside its daemon wait (it can
clear that wait before creating the Deployment).

**The review round over the landed 3b** (2026-12-09, on `f7133eb`)
returned two P1s, a simplicity gate, and a P2; all four are fixed on
the tree this record describes.

The first P1 — the role-key change's gate could pass on the add
step's count. Immediately after the selector update the pool exposes
the new spec with a `machineCount` computed for the previous
generation (the apiserver bumps `metadata.generation` at the update;
the MCO recomputes the status later), and both the proof's oracle and
the Sensor read that same object — so both could agree on a role set
the MCO never counted under the renamed selector. The fix: the add
and change steps' substrate gate (`poolCountState`) requires the
probe pool's `status.observedGeneration` to cover its
`metadata.generation` before accepting its count. The mechanism was
verified against the pinned MCO's source before writing the gate: the
node controller's `updateStatus`
(`pkg/controller/node/status.go` at `b995189b`) writes
`ObservedGeneration: pool.Generation` and `MachineCount` in the same
status update, and its pool watch enqueues every pool spec update, so
the gate converges on this substrate. (Superseded by the next round,
the same day: the fresh-pool read that stamps the generation happens
after the node selection, so a count and a generation on one object
can come from different selector generations — the second review
round's record below replaces this gate with an observed count
transition.) The check stays out of the role
oracle (the oracle remains the discovery's own rule, unchanged) and
the worker pool's count stays deliberately ungated. Hermetically
pinned: `TestPoolCountStateRequiresTheCountedGeneration` stages the
post-rename pairing both ways — the stale count
(`observedGeneration` 1 behind spec generation 2) is rejected, the
refreshed count (2) accepted — and the test was proven against the
pre-fix gate before landing: with the generation check neutered it
fails with exactly "accepted a count computed for the previous
generation". The change step's label-before-update order — previously
documented and only live-gate-asserted — is now pinned by
`TestChangeRoleKeyLabelsTheNodeBeforeTheSelectorUpdate` (an update
reactor refuses the selector update while the node still carries the
old key or does not yet carry the new one), closing the gap the
verify round noted. `poolCountState` also lost its vestigial
`wantCustom` parameter (both gates want exactly the one worker node;
unparam flagged it once the generation check restructured the
function).

The second P1 — `--sensor-workers` allocated one override per
cluster before anything validated the count. `Resolve` checks scope
only, so `--count 250000 --sensor-workers 1` built its override map
(the reviewer measured ~30 MB of peak growth at `--count 250000`)
before kind-ocp's own `ValidateCreate` refused it at create. The fix:
the workers branch validates through `cfg.ValidateCreate()` before
allocating — every other check `ValidateCreate` makes is already
guaranteed at that point by `Resolve`'s defaults, so the refusal is
the count's and no other behavior moves — and the name generation is
`cfg.ClusterNames()[1:]`, the config's own generator, not a second
one. Pinned by
`TestResolveConfigRefusesAnOutOfRangeCountWithSensorWorkers` (0, 65,
and 250000 with workers on); the workers-off path keeps its pinned
behavior (an explicit zero still resolves, for the recipe's own ≥2
guard to refuse).

The simplicity gate — the proof's `central.go` replicated the
example's port-forward, CA loading, TLS policy, admin authentication,
and JSON request path: a second credential-bearing implementation.
The fix: `internal/centralapi`, the concrete Central connection both
consumers share — the chart-mandated names (the release namespace,
the pod label and port, the TLS secret and CA key, the serving
certificate's DNS name; the namespace is pinned by the certificate's
own SAN, which is why it is one constant and not one per consumer),
the `PortForward` (the example's fuller cause-carrying
implementation), the `API` (`New`, `Do`, and `Ping` — the one
unauthenticated call the surface offers), `APIError` with
`IsUnauthorized`/`IsConflict`, `CAPEM`, and `PodName`. Each consumer
loads its own kubeconfig (the example the consumer way through
`clientcmd`, the proof through kind-ocp's loader with its privacy
check) and hands the loaded pieces in, so the loading policy stays
with the caller. The example keeps its recipe calls as a `centralAPI`
wrapper over `*centralapi.API` (zero call-site churn; `main.go` now
builds the central clientset once and reuses it for the endpoint, the
CA, and the forward); the proof's three API calls (`clusterID`,
`clusterProfiles`, `createScanConfig`) are plain functions over the
shared API, and the proof's unused status plumbing is gone
(`clusterSummary` carries the identity fields only — the example
already waited for the cluster's health). The connection-level tests
moved with the code (TLS peer verification, refused redirect, non-200
surfacing, the port-forward startup semantics, `CAPEM`, `PodName`);
the example's test scaffolding stays for its recipe tests, which now
also drive `generateCRS` against an untrusted peer end to end. The
example's doc comment and README name both internal imports. Nothing
shipped imports the new package — the proof's import-boundary test is
unchanged and passing, and the boundary's rule (the proof is imported
only by the tagged test and check-pins) is untouched by the proof
importing a helper.

The P2 — the tagged test registered its cleanup only after the
example succeeded, so a Helm or readiness failure inside the example
left both full-profile clusters running while `t.TempDir` reaped the
workspace and the kubeconfigs. The fix: the façade client and its
cleanup delete are registered before the example runs (the suite's
own pattern — every other test registers cleanup before create), and
a helm preflight (`exec.LookPath`) fails the test before any cluster
exists. The first live-gate attempt exercised the new ordering on a
real failure: Docker Desktop's DNS resolver failed the operator image
pre-pull (`cdn01.quay.io … server misbehaving`), the example exited
1, and the registered cleanup deleted both clusters — nothing
stranded, the failure message naming the cleanup. The reviewer's
CI-budget note is recorded rather than applied: the Makefile's 180 m
suite budget exceeds the integration job's 90 m ceiling, and the
one-line `ci.yaml` raise (the job must outlive the suite's own
timeout, which is what produces the failure output) is blocked from
this session by the protected-path policy on `.github`; the test's
doc comment states the requirement, and a normal session must make
that edit before the full suite is validated in CI.

The gates on the fixed tree (2026-12-09): build exit 0; the full
hermetic suite fresh (`-count=1`, 43 packages — the new
`internal/centralapi` among them — zero failures); `go vet` clean
plain and integration-tagged; golangci-lint 0 issues; gofmt clean;
`git diff --check` clean; `make check-pins` exit 0 — the family entry
current against the live registry, the charts entry carrying only the
known 500.0.1 advisory. The live gate on fresh clusters, Docker idle
before and after: `TestStackRoxSensorRoleDiscovery` PASS in 707.45 s
— both full-profile clusters created (Sensor with workers=1), both
repinned charts fetched and verified at 500.0.0, Central deployed, the
Sensor cluster HEALTHY, the sensor pod at the pinned digest with the
gate on, the Compliance Operator proven fit (v1.11.0-dev), the
integration active, the scan configuration created, the ScanSetting
reporting the standing roles `{master, worker}`, and the lifecycle —
add converging to `{master, stackrox-3b-7bea54b3, worker}` in 5 s,
the role-key change to `{master, stackrox-3b-7bea54b3r, worker}` with
the substrate gate now holding the step until the MCO recomputed the
count for the renamed selector's generation (the ScanSetting was
already converged when the gate opened — the wait moved to before
the judgment, which is the fix's whole point), the remove back to
`{master, worker}` in 5 s. The cleanup deleted both clusters. The
verify round's routing note stands outside this increment's scope:
the Compliance Operator proof's own `:master` feed images re-published
under the same tags (check-pins reports the two drifted digests), a
maintenance action for the CO increment's procedure
(`make pin-compliance-catalog`) with review, not a 3b change — the
proof still deploys and verifies the pinned digest bytes, which this
run demonstrated live.

**The second review round over the 3b fix** (2026-12-09, on `4480bc0`)
returned one P1: the rename gate still admitted an old-selector
count. The reviewer reproduced it with a temporary test overlay —
"accepted old-selector machineCount=1 with the new generation
stamped on it" — and the mechanism checks out against the pinned
source itself (verified again this round against `b995189b`; the
local reference checkout's `pkg/controller/node` is byte-identical
there): `syncStatusOnly` selects the nodes it counts from the pool
object its sync read at its start (`status.go:27`), then reads a
fresh pool for the status write (`status.go:44`), and
`calculateStatus` stamps that fresh pool's generation over a count
computed from the first read (`status.go:95`, `:175-177`). A sync
that selected the node under the old role key — before the relabel —
and reaches its fresh read after the selector update publishes
exactly the pairing the generation gate accepted: the old selector's
count of one, `observedGeneration` covering the spec. No field
pairing on the pool object can prove which selector produced its
count.

The fix is the observable count transition the review prescribed,
not another generation check. The role-key change is now two phases
(`renamePhases`): the first relabels the node and bumps a probe-owned
recount annotation on the pool — a metadata-only update, so the pool
keeps its old selector and its generation — and its gate waits for
that old selector's `machineCount` to reach zero; the second moves
the selector and its gate waits for the count to come back to one.
Three pinned-controller facts make the sequence sound, each verified
in the pinned source this round: the pool watch enqueues every pool
update unconditionally (`node_controller.go:712-718`), so the
annotation is a deliberate enqueue that forces a recount under the
unchanged selector (annotation-only updates leave `metadata.generation`
alone); the node controller serializes syncs per pool key
(`worker`/`processNextWorkItem`, the code's own comment: "It
enforces that the syncHandler is never invoked concurrently with the
same key"), so once the old selector's zero commits, every sync that
selected nodes under the old role key has finished — none is still in
flight to publish its count after the zero; and node relabels do not
enqueue anything on this substrate (`updateNode`'s `isNodeManaged`
gate, the standing fidelity note), so the annotation is the only
recount trigger between the relabel and the selector move. (The
"only" is over-strong — corrected by the third round's record: the
same unconditional watch also enqueues the MCO's own status writes,
so the annotation is the deliberate trigger, not necessarily the
only one; the invariant the gate rests on is that any later sync
still using the old selector reads the relabeled node and cannot
restore the count of one.) Any count
of one published after an observed zero was therefore selected under
the selector the pool carried when its sync read it: the new one. The
Sensor is judged only after that real zero-to-one recount and is
never required to observe the intermediate zero; the worker pool's
count stays ungated; the proof writes no status. The generation
machinery is gone from `poolCountState` — the count is the whole
gate, the ordering is the proof — and the add step keeps the same
counting gate (its pool never carried another selector, so its first
count of one is that selector's own).

Hermetically pinned both ways. `TestPoolCountStateGatesOnTheCountAlone`
stages the reviewer's exact pairing and asserts the premise plainly:
the counting gate takes it in isolation — the observed zero in front
of it is the gate, never the object's fields. The regression,
`TestRoleKeyChangePinsOnTheOldSelectorsZero`, drives the real phase
sequence against a racy controller that never recounts to zero (its
status writes keep the old selector's count, and stamp the new
generation over it once the selector has moved) with the ScanSetting
staged to agree with the racy object, so a flow that judged the
Sensor on the stale count would converge and pass: the fixed flow
fails at the zero gate and the selector never moves. The test was
bite-proven against the pre-fix shape before landing — with the
zero gate replaced by the one-phase rename, it fails with exactly
"the role-key change passed on the old selector's count — the zero
gate did not hold". `TestRoleKeyChangeRecountsThroughZeroToTheNewSelector`
drives the positive path through the real phases against a controller
that recounts honestly (annotation update → zero, selector move →
one at the new generation) to the step's convergence.
`TestRelabelAndRecountLeavesTheSelectorAlone` and
`TestRelabelPrecedesTheRecountEnqueue` pin the first phase's shape
and its label-before-annotation order (the annotation is what
enqueues the count, so the node must already carry the new key when
that count runs). The generation-gate test
(`TestPoolCountStateRequiresTheCountedGeneration`) is gone with the
gate it pinned. The record corrections rode along: the previous
round's mechanism claim now carries the supersession note (above),
and the ocp4-cis PASS/FAIL figures are annotated as a
first-both-present snapshot of the in-flight aggregation, not a
terminal tally — the counts vary run to run (this round's live gate
observed 44 PASS/13 FAIL).

The gates on the fixed tree (2026-12-09): build exit 0; the full
hermetic suite fresh (`-count=1`, 43 packages, zero failures); `go
vet` clean plain and integration-tagged; golangci-lint 0 issues;
gofmt clean; `git diff --check` clean; `make check-pins` exit 0 —
the family entry current against the live registry, the charts entry
carrying only the known 500.0.1 advisory. The live gate on fresh
clusters, Docker idle before and after:
`TestStackRoxSensorRoleDiscovery` PASS in 646.42 s — both
full-profile clusters created (Sensor with workers=1), the MCO at
the pinned digest `fb094b35…`/`b995189b` on both, charts fetched and
verified at 500.0.0, the Sensor cluster HEALTHY in Central, the
sensor pod at the pinned image with the discovery gate on, the
Compliance Operator proven fit (v1.11.0-dev, ProfileBundles VALID,
one ocp4-cis scan to real results), the scan configuration created
through Central's live API, the ScanSetting reporting the standing
roles `{master, worker}`, and the lifecycle — add converging to
`{master, stackrox-3b-f3ca4471, worker}` in 5 s, the role-key change
to `{master, stackrox-3b-f3ca4471r, worker}` through the two gated
phases (the log timings show the substrate work the fix added: the
annotation recount held the zero gate the ~5 s of the MCO's own
update delay, the selector move's recount held the one gate another
~5 s, then the Sensor converged in its usual 5 s), the remove back
to `{master, worker}` in 5 s. The cleanup deleted both clusters.
The round's non-blocking notes stand as recorded: the CI
reconciliation (the `.github` protected-path edit), the CO feed-image
repin (the CO increment's maintenance procedure), and the
`mco-3b-consumer-proof` tag pointing at the increment commit rather
than a review fix (the 3a precedent, a PO decision).

**The third review round over the 3b fix** (2026-12-09, on `64748d1`)
returned the simplicity gate and no correctness finding — the
reviewer's own summary: "The observed zero-to-one recount closes the
stale-generation acceptance path on the pinned MCO. I found no new P1
correctness issue." The finding: the phase runner (`lifecyclePhase`
and `renamePhases`) replaced the mutation-plus-gate contract for all
three steps, though only the rename needs an intermediate gate. The
fix restores the original `step(mutate, poolState)` contract verbatim
(the `4480bc0` shape): the rename is now one mutation —
`relabelAndRecount`, the wait for the old selector's zero, then the
selector move — with `waitForPoolCountingTheNode` as the step's
single gate. Every requirement survives unchanged: the bounded waits,
the zero-before-selector invariant, the cleanup-on-error path, the
Sensor judged only after the new count, and the shared pool-update
retry (`updatePool`, serving the annotation bump and the selector
move with the same conflict behavior). `changeRoleKey` — a wrapper
that existed only to feed the phase list — is gone with the runner.
Both rename tests now drive the production path (`l.step(…,
l.rename, l.waitForPoolCountingTheNode, …)`), and the stale-count
regression was bite-proven again after the re-pointing: with the zero
wait removed from the rename, it fails with exactly "the role-key
change passed on the old selector's count — the zero gate did not
hold". The round's non-blocking record correction rode along in the
paragraph above, and the code's soundness comment now states the
invariant directly instead of the only-trigger claim: any later sync
still using the old selector reads the relabeled node and cannot
restore the count of one.

The gates on the fixed tree (2026-12-09): build exit 0; the full
hermetic suite fresh (`-count=1`, 43 packages, zero failures); `go
vet` clean plain and integration-tagged; golangci-lint 0 issues;
gofmt clean; `git diff --check` clean; `make check-pins` exit 0 —
three advisory drifts, all outside this increment's pins: the
openshift/api payload content (stable-4.22's newest is 4.22.25, two
consumed manifests moved), the stackrox charts (500.0.1 newer
releases), and the CO proof's two re-published `:master` digests. The
live gate on fresh clusters, Docker idle before and after:
`TestStackRoxSensorRoleDiscovery` PASS in 668.66 s — both
full-profile clusters created (Sensor with workers=1), the MCO at
the pinned digest `fb094b35…`/`b995189b` on both (the daemon's own
version string confirms the bytes), charts fetched and verified at
500.0.0, the Sensor cluster HEALTHY in Central, the sensor pod at the
pinned image with the discovery gate on, the Compliance Operator
proven fit (v1.11.0-dev, ProfileBundles VALID, one ocp4-cis scan to
real results — 28 PASS/6 FAIL, another run-varying snapshot), the
scan configuration created through Central's live API, the ScanSetting
reporting the standing roles `{master, worker}`, and the lifecycle —
add converging to `{master, stackrox-3b-0b4ca641, worker}` in 5 s,
the role-key change to `{master, stackrox-3b-0b4ca641r, worker}`
through the rename's own two gated recounts (the log timings carry
the same signature the two-phase shape produced: ~10 s between the
add step's convergence and the rename's convergence wait — the
annotation recount holding the zero gate and the selector move's
recount holding the one gate, each the ~5 s of the MCO's own update
delay — before the Sensor's usual 5 s convergence; the waits simply
live inside the mutation now), the remove back to `{master, worker}`
in 5 s. The cleanup deleted both clusters. The round's carried
non-blocking notes stand unchanged: the CI reconciliation (the
protected `.github` edit), the CO feed-image repin (the CO
increment's maintenance procedure), and the `mco-3b-consumer-proof`
tag pointing at the increment commit rather than the review fixes
(the 3a precedent, a PO decision).

**The 2026-12-10 emergency repin.** Upstream re-published the 5.2
tag of the origin machine-config-operator and garbage-collected the
2026-12-06 digest: every cold-daemon pull of `fb094b35…` failed
"not found" — first observed live by the post-merge integration
gate (five tests failing at the machine-config layer, four of them
bounded at the operator-outrollout refusal and the worker gate's
pre-pull failing fast on the registry 404; the service-ca layer
rolled out fine minutes before each, so no other change was
implicated). New pins, probed 2026-12-10: OperatorCommit
`6fec2b27…` (release-5.2 head; the new image's vcs-ref labels the
same commit), OperatorImage platform `f4a234d9…`, list
`173ea844…` (both the 5.2 and 5.2.0 tags serve it). The twelve
upstream commits between the pins are firstboot-failure-reporting
work plus a MAPI bootimage fix: server-only code and tests, and the
one manifest delta is the machine-config-server DaemonSet gaining
`--tls-min-version={{.TLSMinVersion}}` — the operator's own bindata,
tolerated by the layer (no exact operand-args assertion). All eight
render-set sources are byte-identical at the new commit
(SourceDigests unchanged, no change to committed sources, no
manifest diff); the
feature-gate set the code queries is identical at both commits (14
gates, the registered union already covers them); PayloadVersion
stays 5.2.0; the kube-rbac-proxy sidecar pin (brancz v0.23.1) is a
different registry and re-probed alive. The rendered asset
regenerated (header, images.json, container image, --operator-image)
and the check-pins fixture re-recorded from the registry's exact
bytes; the stackrox verification's comment reference moved to the
new commit.

**The operator-binary scan, recorded for the first time** — the
round's security record covers the sidecar exhaustively, but the
operator image's own executable was never scan-recorded; this repin
establishes the baseline. The binary reports `mod
github.com/openshift/machine-config-operator
v0.0.1-0.20261209235201-6fec2b2713ea+dirty`, go1.26.10 (Red Hat
1.26.10-1.el9_8), x/net v0.62.0, k8s.io/apiserver v0.37.1. Binary
GO-2026-6090 clean (the toolchain carries it). Eleven symbol
findings, plus the module-only advisory GO-2022-0451 / CVE-2022-1706
(named and triaged at the second repin's re-scan below, the module
surface identical), each symbol finding triaged at the pinned
commit's source rather than waived: the four
`github.com/docker/docker` findings (GO-2026-5746, -5668,
-5617, -4887, -4883's module) match daemon-side symbols
(`daemon.Daemon.*`, `authorization.Ctx`, plugin paths) while `go mod
why github.com/docker/docker` answers "main module does not need
package" — outside the import graph, stripped-binary symbol match
only, the class the sidecar record already triaged; GO-2026-6778
(docker/distribution) matches `client.manifests.Get`, a package no
MCO code imports — its own imports are `registry/api/errcode` and
`registry/api/v2` types in the imagepruner's error classification,
and no registry-client session is ever constructed; the otel pair
GO-2026-6975/-6974 reaches the binary only through vendored
kubernetes paths — no MCO file outside vendor/ references otel, no
propagator or TracerProvider is wired, the same triage the
service-ca operator carries; GO-2026-6859 (MaxBytesReader header
race) has a live precondition for the first time — the
machine-config-server's new firstboot failure-reporting handler
wraps its body in MaxBytesReader — but the handler is sequential:
it decodes the whole body before writing any response header, and
the race needs the header write concurrent with the read, so the
precondition is present and the race is not; the two grpc findings
GO-2026-6441 (xDS RBAC filter bypass — a proxy-server configuration
the binary never bootstraps) and GO-2026-6348 (HTTP/2 DATA-frame
fragmentation against a grpc SERVER — the binary serves no grpc
listener; its one live session is pkg/daemon/cri's outbound CRI
client to the node's own containerd socket, a node-local trusted
peer, and on this substrate the daemon operand crashes at re-exec
before any CRI session anyway). The stripped-binary caveat stands:
the reasoning is recorded with the scan and re-done at every repin.

**The second 2026-12-10 emergency repin.** Hours after the first,
upstream re-published the 5.2 tag again and garbage-collected that
repin's digests too — the third same-tag GC in a week. The registry
answered `MANIFEST_UNKNOWN` for the just-pinned platform
`f4a234d9…` (list `173ea844…`); observed live as the parallel
hygiene round's integration cluster carrying its
machine-config-operator pod in `ImagePullBackOff`, 0/1 for six
minutes. New pins, re-probed the same day: OperatorCommit
`ba21f8f6c851c0dddcefbc93a16f9730b70a6710` (release-5.2 head; the
new image's vcs-ref label names the same commit, the image
created 07:11:47Z 2026-12-10), OperatorImage platform
`sha256:7e136f52bc7d5b65242d12273b61cc5dd41cd16cc9a18ac152614807131edc17`,
list
`sha256:a5b7faf938074d9633087eb0288d4a181d38787d58f5a5ff0d176cbe28ed10ee`
(the list differs from the previous one only in the platform-digest
field; the child manifest's size 921 unchanged; both the 5.2 and 5.2.0
tags serve it). The kube-rbac-proxy sidecar pair re-probed alive
and untouched — its scan stands. The five upstream commits between
the pins are OCPBUGS-149748 (compare skopeo release versions for
Sigstore — daemon-side, a `strings.Cut` on `skopeo version` output
before the semver parse), its test-clarity follow-up,
OCPBUGS-115146 (deduplicate the OperatorDegraded warning at the
event source — operator/status in-process dedup), and the two
merges: no `install/` or bindata file appears in the range, all
eight render-set sources fetched from the new commit hash
byte-identical to the pin table (SourceDigests unchanged, no
change to committed sources, no manifest diff beyond the render's
own pin sites), the
feature-gate set the code queries is identical (the same 14 gates
verified by a full `Enabled(` sweep of both commits' pkg/ and
cmd/; the payload union already registers them), and
PayloadVersion stays 5.2.0 — internal/payload untouched. The
rendered asset regenerated (header commit and image lines, the
images.json operator entry, the container image, the
--operator-image arg; the sidecar line, the payload versions, and
every emptied field unchanged), and the check-pins fixture
re-recorded from the registry's exact bytes — the 402-byte body
now hashing to the new list digest the fixture loader asserts. The
stackrox verification's comment reference moved with the commit.

**The operator-binary re-scan** — the repin procedure's step,
re-run on the new image's `usr/bin/machine-config-operator`: go1.26.10
(Red Hat 1.26.10-1.el9_8, `X:strictfipsruntime`) — GO-2026-6090
still fixed by the toolchain; mod
`github.com/openshift/machine-config-operator
v0.0.1-0.20261210070248-ba21f8f6c851+dirty` — the binary names the
pinned commit; x/net v0.62.0, otel v1.44.0, k8s.io/apiserver
v0.37.1, grpc v1.82.2, docker v28.5.2 (`// indirect` in go.mod),
distribution v2.8.3+incompatible — the same module surface as the
previous pin's scan, as the source range predicts. Eleven symbol
findings, the identical set, plus one module-only advisory:
GO-2022-0451 / CVE-2022-1706 (GHSA-hj57-j5cw-2mwp, "Ignition
config accessible to unprivileged software on VMware") against
`github.com/coreos/ignition` v0.35.0, a module its line never
fixed. The advisory sits at Module Results only — none of its
symbols match in the binary. Plain `-mode binary` output, this
scan's shape, only counts it in its footer, unnamed, so the
repin records keep `-show verbose` (or structured) output. It
is not applicable on this substrate: the module reaches the
binary only through ignition-config parsing and validation —
pkg/controller/common/helpers.go:28–31 imports
config/shared/errors, config/v2_x types, and config/validate —
and the vendored v0.35.0 package set at the pinned commit is
config/* alone, with no provisioning provider of any kind,
VMware or otherwise (vendor/modules.txt at ba21f8f6). The
advisory's subject — the VMware guestinfo/OVF bootstrap
datasource of an ignition-provisioned VM — does not exist on
this substrate's kind nodes (the §7 CO scan's triage of the
same advisory reached the same conclusion), and the separately
linked `github.com/coreos/ignition/v2` v2.26.0 sits above the
advisory's v2.14.0 fix. Red Hat rates it Moderate (its CSAF
record's aggregate severity). The Jira severity is uncertain —
authenticated Jira access was unavailable. Each symbol finding
re-triaged against the new commit's source: the docker quartet
(GO-2026-5746, -5668, -5617, -4887) and
GO-2026-4883's module match daemon-side symbols while the module
stays indirect — import-graph-negative, stripped-binary symbol
match only; GO-2026-6778 (docker/distribution `client.manifests.Get`)
— the sole non-vendor import of the module is the imagepruner's
`registry/api/errcode` and `registry/api/v2` types, no registry
client session is constructed, and the new skopeo change parses a
version string rather than opening one; the otel pair
GO-2026-6975/-6974 — no pkg/ or cmd/ file outside vendor references
otel, no TracerProvider, no propagator, no otelgrpc (swept at the
new commit); GO-2026-6859 (MaxBytesReader header race) — the one
body-limited handler, pkg/server/api.go's firstboot
failure-reporting handler, decodes the whole body before any
response-header write (pkg/server is byte-identical between the
pins), so the concurrency the race needs is absent; the grpc pair
GO-2026-6441 (xDS RBAC — no proxy-server configuration is ever
bootstrapped) and GO-2026-6348 (no grpc listener exists; the one
CRI session is pkg/daemon/cri's outbound client to the node-local
containerd socket, unchanged). The stripped-binary caveat stands:
a binary scan matches symbol presence, not call paths — the
reasoning is re-done at every repin.

Gates (2026-12-10, the repinned tree): the hermetic suite fresh
(`-count=1`, 43 packages, zero failures — the render's
byte-identity, the sources' pin-table match, the fixture's
list-digest assertion, and the gate registration all included);
`go vet` clean plain and integration-tagged; golangci-lint 0
issues; gofmt clean; `git diff --check` clean; `make check-pins`
exit 0 with the machine-config entry current — the 8 pinned
manifests hash to the table, the release-5.2 branch serves
byte-identical bytes, and both pinned tags on quay.io resolve to
both pinned digests. The live gates, staggered on the shared
daemon (the parallel hygiene round's containers untouched, every
heavy sequence behind a `docker ps` check): the layer, the
worker-node layer, the Sensor role-discovery consumer proof, the
Compliance Operator fitness proof, and one example run — all five
PASS with their numbers in §7's closing record; the first
observed evidence that the previously failing cold-daemon
full-profile create converges again on the new pin.

**The 2026-12-11 repin — the fourth same-tag GC in one week, found by
a review before it failed a create.** The evening 2026-12-10
re-publish of the 5.2 tag garbage-collected the second same-day
repin's digests (platform `7e136f52…`, list `a5b7faf9…`): the pinned
platform manifest stopped resolving between the pins-stale check's
12-10 probe and the 2026-12-11 production-readiness review, whose
registry probes named the pin dead on `main` (the review's P0-1;
P0-2 records the origin-CI-tag dependency as the root cause). This
repin is the interim remedy: the released-payload re-pin that
retires the origin-CI-tag dependency for good is planned work, not
landed. New pins, probed 2026-12-11: commit `ae173b5c…` (the
release-5.2 branch head, verified against the branch API; the same
commit the new image's vcs-ref label names), platform manifest
`a54a0f0c…` (linux/amd64, the list's only manifest), list
`dd66a666…` — both the 5.2 and 5.2.0 tags serve it. The two commits
between the pins are OWNERS_ALIASES-only (an Edge owners offboarding
merge): no install/, bindata, or source change — all eight render
sources byte-identical against the pin table (SourceDigests
unchanged), payload version 5.2.0 and the 14-gate FeatureGate
registration unchanged, the rendered asset moved at its five pin
sites only. The sidecar `bb7c6fbf…` re-probed alive (its scan
stands).

**The 2026-12-11 operator-binary re-scan** — the same build, a moved
database. The binary reports mod
`github.com/openshift/machine-config-operator
v0.0.1-0.20261210195914-ae173b5c8b51+dirty`, go1.26.10 (Red Hat
1.26.10-1.el9_8, `X:strictfipsruntime`) — byte-for-byte the previous
pin's toolchain and module set (x/net v0.62.0, otel v1.44.0,
k8s.io/apiserver v0.37.1, grpc v1.82.2, docker v28.5.2 `// indirect`,
distribution v2.8.3+incompatible). Eighteen symbol findings, not the
previous eleven: the seven new advisories (GO-2026-7037, -7038,
-7039, -7049, -7051, -7052, -7067) entered the OSV feed after the
2026-12-10 scan — the module surface is unchanged, so the database
moved, not the binary. Triage at the pinned source:
GO-2026-7067 (docker Swarm overlay frame injection) joins the
import-graph-negative docker class — `github.com/docker/docker`
stays `// indirect` in the pinned go.mod, the matched symbols are
daemon and authorization machinery, and no daemon runs in the
operator (upstream fix: none published yet). GO-2026-7052
(ReverseProxy trailer CPU burn), -7051 (IDNA CPU burn), -7049 (HTTPS
proxy HTTP/2 pooling), and -7039 (multipart Content-Disposition
memory pin) are symbol-presence matches only: no pkg/ or cmd/ file
outside vendor references httputil, http2, Trailer, idna, or
mime/multipart (the one api_test.go match is a test, not the
binary), and none of the operator's HTTP shapes declares trailers,
parses multipart forms, dials through an HTTPS proxy, or
IDNA-processes hostnames — its endpoints are cluster-internal DNS
names. GO-2026-7037 (media type parsing allocations) and -7038
(encoding/json unused-error memory) are the same Red Hat go1.26.10
stdlib DoS class as the toolchain advisory GO-2026-6090 the record
already carries: the fixes land in go1.26.12 / go1.27.5, which
upstream picks up at its next publish — nothing a kind-ocp pin
change does. The eleven previous findings re-triaged identically,
the source range being OWNERS-only (the sweeps re-run: no otel
reference outside vendor, the docker quartet's daemon-side symbols,
no grpc listener, no registry client session, the firstboot handler
decoding the whole body before any header write). The module-only
advisory GO-2022-0451 carries verbatim: the vendored ignition v0.35.0
set at the pinned commit is config/* alone (vendor/modules.txt), no
provisioning provider of any kind exists. The stripped-binary caveat
stands: a binary scan matches symbol presence, not call paths.

Gates (2026-12-11, the repinned tree): the hermetic suite fresh
(`-count=1`, 43 packages, zero failures — the render's byte-identity,
the sources' pin-table match, and the fixture's list-digest assertion
included); `go vet` clean plain and integration-tagged;
golangci-lint 0 issues; gofmt clean; `git diff --check` clean;
`make check-pins` exit 0 with the machine-config entry current — the
8 pinned manifests hash to the table, the release-5.2 branch serves
byte-identical bytes, and both pinned tags resolve to both pinned
digests (the fixture's bytes hash to the recorded list digest; the
only drift in the report is the CO `:master` dev-feed, recorded, not
chased). The live machine-config gates on this VM's shared daemon,
after the owner approved removing the two legacy origin-run clusters
the daemon preflight refused (kind-ocp-1/2, 2 weeks old, deleted via
the prefix-scoped `kind-ocp delete`, state cleared): the layer PASS
327.33s, the worker-node layer PASS 287.07s, cleanup honored, no
orphans. (One environment note for this VM: the shipped umask is 002,
under which internal/verify/stackrox's values tests fail the state
root's group-writable-ancestor refusal — environmental, the review's
P2-15 records the class; the gates above ran under umask 022.)

**The 2026-12-14 repin — the fifth same-tag GC in one week, found by
a create this time.** The 12-11 repin's platform manifest
(`a54a0f0c…`) stopped resolving on quay.io: the 5.2 tag was
re-published for the `e9c9c326…` merge (release-5.2 head, merged
2026-12-11T23:22Z, image built 23:35Z) and the 12-11 digests
garbage-collected with it. First observed here as a hard create
failure on the live consumer-proof gate (both clusters: the
operator's rollout bound expired on cluster 1 with 0/1 replicas,
cluster 2's pre-pull answered `not found`), then confirmed at the
registry (`docker manifest inspect` names the pin dead; the tag
serves the new list). New pins, probed 2026-12-14: commit
`e9c9c326…` (the release-5.2 branch head, verified against the
branch API; the same commit the new image's vcs-ref label names),
platform manifest `fadba34d…` (linux/amd64, the list's only
manifest), list `629e3d0b…` — both the 5.2 and 5.2.0 tags serve it.
The three commits between the pins are one PR
(OCPBUGS-126565: kube-rbac-proxy `readOnlyRootFilesystem` plus
volume mounts, in the MCD operand DaemonSet and the three role
templates' crio-metrics-proxy files — runtime-rendered operand
content, no install/ change): all eight render sources
byte-identical against the pin table (SourceDigests unchanged),
payload version 5.2.0 and the 14-gate FeatureGate registration
unchanged, the rendered asset moved at its five pin sites only, and
the sidecar `bb7c6fbf…` untouched (its scan stands). The fixture
`openshift-origin-machine-config-operator-5.2-manifest-list.json`
re-recorded from the registry (its bytes hash to the new list
digest).

**The 2026-12-14 operator-binary re-scan** — the same module set, a
moved database. The binary reports mod
`github.com/openshift/machine-config-operator
v0.0.1-0.20261211232248-e9c9c326bb33+dirty`, go1.26.10 (Red Hat
1.26.10-1.el9_8, `X:strictfipsruntime`) — the recorded toolchain and
module set verbatim (x/net v0.62.0, otel v1.44.0, grpc v1.82.2,
docker v28.5.2 `// indirect`, distribution v2.8.3+incompatible).
Seventeen symbol findings, not the 12-11 scan's eighteen: the module
surface is unchanged, and the one delta is GO-2026-7038 no longer
reported — the database moved, not the binary. Every remaining
finding carries its recorded triage verbatim: the docker
import-graph-negative class (GO-2026-7067, -5746, -5668, -5617,
-4887, -4883, all daemon-side symbols, no daemon in the operator),
the x/net symbol-presence pair (GO-2026-7052, -7051), the Red Hat
go1.26.10 stdlib DoS class (GO-2026-7049, -7039, -7037, -6859 — the
fixes land in go1.26.11/12, which upstream picks up at its next
publish), the otel pair (GO-2026-6975, -6974), the distribution
digest advisory (GO-2026-6778), and the grpc pair (GO-2026-6441,
-6348). The stripped-binary caveat stands: a binary scan matches
symbol presence, not call paths.

Gates (2026-12-14, the repinned tree): the hermetic suite fresh
(`-count=1`, umask 022, zero failures — the render's byte-identity,
the sources' pin-table match, and the fixture's list-digest assertion
included); `go vet` clean plain and integration-tagged;
golangci-lint 0 issues; gofmt clean; `git diff --check` clean;
`make check-pins` exit 0 with the machine-config entry current (the
live report: the 8 pinned manifests hash to the table, the
release-5.2 branch serves byte-identical bytes, both pinned tags
resolve to both pinned digests). The live machine-config gates on
this VM's shared daemon: the layer PASS 282.72s, the worker-node
layer PASS 310.01s, cleanup honored, no orphans (the two clusters
the same gates always build — the repinned operator rolled out and
the pools counted on both). The StackRox consumer proof — the gate
that surfaced the dead pin — re-runs on the repinned tree with the
install-order round below; its number lands in that round's §7
record. One round-hygiene note beside the gates: the 12-11 diagnosis
round's uncommitted investigation tool
(`test/integration/profile_informer_repro_test.go`, a fixed-prefix,
no-cleanup repro the ledger's "reverted" missed because it was never
tracked) was deleted — it broke gofmt and would have joined the
integration suite as a live test.


**The 2026-12-14 operator-binary re-scan** — the same module set, a
moved database. The binary reports mod
`github.com/openshift/machine-config-operator
v0.0.1-0.20261211232248-e9c9c326bb33+dirty`, go1.26.10 (Red Hat
1.26.10-1.el9_8, `X:strictfipsruntime`) — the recorded toolchain and
module set verbatim (x/net v0.62.0, otel v1.44.0, grpc v1.82.2,
docker v28.5.2 `// indirect`, distribution v2.8.3+incompatible).
Seventeen symbol findings, not the 12-11 scan's eighteen: the module
surface is unchanged, and the one delta is GO-2026-7038 no longer
reported — the database moved, not the binary. Every remaining
finding carries its recorded triage verbatim: the docker import-graph
-negative class (GO-2026-7067, -5746, -5668, -5617, -4887, -4883,
all daemon-side symbols, no daemon in the operator), the x/net
symbol-presence pair (GO-2026-7052, -7051), the Red Hat go1.26.10
stdlib DoS class (GO-2026-7049, -7039, -7037, -6859 — the fixes land
in go1.26.11/12, which upstream picks up at its next publish), the
otel pair (GO-2026-6975, -6974), the distribution digest advisory
(GO-2026-6778), and the grpc pair (GO-2026-6441, -6348). The
stripped-binary caveat stands: a binary scan matches symbol presence,
not call paths.

Gates (2026-12-14, the repinned tree): the hermetic suite fresh
(`-count=1`, umask 022, zero failures — the render's byte-identity,
the sources' pin-table match, and the fixture's list-digest assertion
included); `go vet` clean plain and integration-tagged;
golangci-lint 0 issues; gofmt clean; `git diff --check` clean;
`make check-pins` exit 0 with the machine-config entry current (the
live report: the 8 pinned manifests hash to the table, the
release-5.2 branch serves byte-identical bytes, both pinned tags
resolve to both pinned digests). The live gates run with the
consumer-proof round below: the two machine-config layer gates and
the StackRox consumer proof together prove the repinned image on two
fresh full-profile clusters (their numbers in the round's closing
record). One round-hygiene note beside the gates: the 12-11
diagnosis round's uncommitted investigation tool
(`test/integration/profile_informer_repro_test.go`, a fixed-prefix,
no-cleanup repro the ledger's "reverted" missed because it was never
tracked) was deleted — it broke gofmt and would have joined the
integration suite as a live test.
