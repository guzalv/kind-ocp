# 17. Released-payload pins — design record (§17)

Moved verbatim from docs/PLAN.md §17 in the 2026-12-15 docs split; the § number is preserved for cross-references.

The §7 roadmap item as scoped (run_00mxn9n0al, 2026-12-14). The
problem: the service-ca and machine-config layers pin origin CI tag
digests on the unreleased release-5.2 stream, and upstream
garbage-collects them — four same-tag GCs in one week, each one
killing creates between daily check-pins runs. The owner's 2026-12-11
ruling: pin released versions only — no CI builds, no CI-build
mirroring. The fix's shape: both layers' operator pins come from a
released payload — stable-5.0's 5.0.4, the same payload the
openshift/api CRDs already render from — so pinned digests are
immutable release digests that do not vanish.

### The verified facts (all probed live)

1. stable-5.0's newest payload is 5.0.4,
   `quay.io/openshift-release-dev/ocp-release@sha256:561d781f…`,
   anonymously pullable (200). The graph also carries 5.0.0, 5.0.1,
   5.0.3.
2. Its imageReferences map all three components to public commits,
   with images in `quay.io/openshift-release-dev/ocp-v5.0-art-dev`:
   service-ca-operator ed872ba1 → sha256:0d52a930…,
   machine-config-operator aa5d2b3b → sha256:c77801f7…,
   kube-rbac-proxy 14b6905a → sha256:c3a8b314…. Both operator
   commits are public on github.com/openshift, both render sets exist
   at those commits, and the payload's own release-manifests carry
   the components' rendered manifests (the re-render cross-check).
3. ocp-v5.0-art-dev DENIES anonymous pulls: the anonymous token
   carries `actions: []`, and the manifest read returns 401 before
   and after the handshake. kind nodes pull anonymously (the
   machine-config layer's pull-secret fixture is an empty
   dockerconfigjson), so the payload digests cannot be the deployed
   images as-is.
4. The OKD fallback is exhausted: every OKD channel probed (four
   channels, the origin release-controller graph, okd-content) is
   empty or 4.10/4.15-era.
5. The interim origin CI pins are alive today (MCO fadba34d,
   service-ca af43e397, kube-rbac-proxy bb7c6fbf, all 200): the round
   is preventive, not an outage. Until the re-pin lands, the
   maintenance.md origin-CI procedure is the emergency path if an
   interim pin dies.

### The one open decision — the STOP

The constraint set {pin released payload digests, kind nodes pull
anonymously, no CI-build mirroring} is satisfiable only if the
payload component images are served somewhere anonymous pulls can
read. The branches:

- **(a) Project-controlled public mirror serving the payload digests
  unchanged.** A digest-preserving copy (skopeo/crane copy) keeps the
  manifest digest, so the pinned digest remains the payload's
  immutable release digest. Owner actions: create the public repo,
  pull the three digests with an authenticated read of
  ocp-v5.0-art-dev (requires Red Hat registry access — if the owner
  cannot read that repo even authenticated, this branch dies too),
  push, set retention, name the repo. Adopting (a) revises the
  recorded reading of the 12-11 ruling ("rules out the
  mirror-registry option" — a ruling that targeted CI builds). That
  revision is the owner's to confirm; this round must not make it by
  inference.
- **(b) Keep origin CI images.** Contradicts "no CI builds";
  rejected by the objective's own words, listed for completeness.
- **(c) Land only the branch-independent work and park the re-pin.**
  Contradicts the re-affirmed goal, but keeps every deliverable that
  does not depend on the decision.

**STOP rule (the re-pin increment's FIRST action, before any other
work): confirm the branch.** Under (a) the confirmation must name the
mirror repository, and the round probes it anonymously for all three
payload digests. If the branch is unconfirmed, or the mirror does not
exist and serve all three digests to anonymous pulls, the round
reports blocked with the decision request. Never work around: no
CI-build images, no pull secrets, no silent substitution, no partial
work. If the owner confirms (b) or (c), the re-pin does not run and
the round ends after the docs record.

Decision (2026-12-15, owner — branch (d), a fourth option the
original analysis missed). Pin the OKD/SCOS stable stream:
`updates.okd.io` stable-5.0, newest 5.0.0-okd-scos.10
(`scos-release@sha256:5832475a…`), components anonymously pullable
from `quay.io/okd/scos-content` (service-ca `sha256:e830d67b…`, MCO
`sha256:8726f93d…`, kube-rbac-proxy `sha256:31494a07…`), built from
the same source commits as the OCP 5.0.4 payload. The 12-11 ruling's
substance holds — released stream, no CI builds, no mirroring — but
its recorded reading widens from "OCP payload digests" to "released
digests from a Cincinnati-served release stream". Rationale: the
origin-CI pins in place today are ALREADY CentOS Stream 10 bytes
(same glibc, same Go toolchain, byte-identical crypto/CA NEVRAs —
impact study), so SCOS trades unstable CI bytes for released bytes
of the same distro; the RHEL-bytes option was never actually in
play. Evidence: /tmp/opencode/{stable-digest-options,
scos-vs-rhel-impact,build-our-own-study}.md and the adversarial sol
review /tmp/opencode/sol-okd-review.md (PROCEED, conditions: bind
deployed digests to the verified payload, triage the govulncheck
regressions in the exact binaries, prove the retained brancz proxy
on a fresh anonymous cluster — all are the round's normal gates).
Self-build stays the documented fallback: trial builds from the
exact payload commits succeeded (two-line base substitutions,
~70 min total).

The structural correction to the original objective: its suggested
service-ca-then-MCO order cannot gate green separately, so the re-pin
is ONE coupled increment covering both layers — payload.Version is
shared, the 5.2 MCO refuses an images.json or os-image ConfigMap
whose version differs from its own, and the 5.0.4 service-ca operator
blocks until a FeatureGate status entry matches its version. A
staggered move leaves one layer's live gate red between increments.
The "smaller render set first" order survives as the work order
inside the increment (service-ca's render set first, then the MCO's
eight manifests).

### What increment 1 landed (2026-12-14)

- internal/payload records the tracked identity: TrackedChannel
  (stable-5.0), TrackedVersion (5.0.4), TrackedPayload (the
  digest-pinned ocp-release image). Version stays 5.2.0 — the
  tracked payload is the provenance source the re-pin derives from;
  Version is the emulated release the layers deploy, and it moves
  only with the re-pin.
- check-pins' payload-provenance entry: resolves the tracked channel
  through the existing Cincinnati machinery, reads
  release-manifests/image-references out of the payload layer, and
  asserts exactly one tag per tracked source location with a full
  40-hex commit and a digest-addressed image (zero or several
  matches is unknown, never a guess). Current names the channel,
  version, payload digest, and all three components; a newer payload
  drifts (advisory) naming the same for the new payload — the bump
  signal.
- The digest-existence gate (review P1-1): every registry image
  digest pinned under internal/ resolves by digest against its
  registry in the same run — 21 pins across quay.io, ghcr.io, and
  docker.io (registry-1.docker.io API, auth.docker.io handshake).
  The states are distinct: resolvable (200, proven a manifest),
  missing (404 — fails the run), not-anonymously-pullable (401/403
  even with the anonymous token — fails the run), unreachable
  (network/5xx — unknown, advisory). The failing pin, its layer, and
  the failure mode appear on stderr and in the report. Live proof:
  exit 0 in 32 s, all 21 resolve, provenance current with fact 2's
  values. §9's exit-semantics description ("exits 0 on any complete
  report, non-zero only on structural failure") is superseded by
  this record, not rewritten — history stays.
- Boundaries the gate deliberately draws: only digest references
  (deployed or provenance) — the tag-provenance manifest-list digests
  (OperatorImageListDigest and kin) stay on the advisory same-tag
  checks' path, because nothing pulls them and a re-published tag
  already reports their deaths as drift; and internal/ only — the
  kind node image pin (config/defaults.go) keeps its own
  release-notes comparison. Two channel constants coexist
  deliberately: cincinnati.go's trackedStableChannel (the
  openshift/api comparison) and internal/payload's TrackedChannel
  (the provenance source) are both stable-5.0 today, each reported
  with the channel it consulted; when the re-pin moves the layers,
  TrackedChannel moves with them.

### What the OKD round's increment 1 landed (2026-12-15)

The §7 checklist item "OKD/SCOS stream as tracked provenance". All
facts below probed live from this machine the day of landing.

- The tracked-payload provenance walk moved to the OKD stream. Its
  graph resolves at `https://updates.okd.io/api/updates/graph?channel=stable-5.0`
  (the OCP-style path 404s on that host — a second endpoint constant,
  not a host swap); `updates.okd.io` entered the host allowlist
  beside api.openshift.com, which the openshift/api CRD check keeps
  (that check and its OCP graph are unchanged — settled decision). The
  payload validates as `quay.io/okd/scos-release@sha256:<64 hex>` and
  reads through `quay.io/v2/okd/scos-release` (blob reads redirect to
  CDN hosts the existing `*.quay.io` entry covers). The report names
  the endpoint and channel it consulted.
- The OKD version grammar: `X.Y.Z-okd-scos.N` only. Nodes outside the
  grammar are skipped; selection filters to the tracked minor derived
  from TrackedVersion; the suffix orders numerically (.9 < .10 — both
  exist in the live graph); one version string carrying two different
  payloads is unknown. The live traps are real: today's stable-5.0
  graph carries 11 nodes including a 4.22.0-okd-scos.10 mixed into the
  channel, and the plain-X.Y.Z regex the OCP walk uses matches zero
  OKD nodes — the parser work was mandatory, not optional. The
  recorded live graph is committed as
  tools/check-pins/testdata/okd-stable-5.0-graph.json and the parser
  and binding tests run against it (mutations of the recording pin
  the ordering, minor-filter, and duplicate-refusal rules); the walk
  fixtures re-render the recording with the tracked node's payload
  re-addressed to digest-self-consistent fixture bytes, since no
  fixture body can hash to a real payload digest.
- internal/payload's tracked identity moved: TrackedVersion
  "5.0.0-okd-scos.10", TrackedPayload
  `quay.io/okd/scos-release@sha256:5832475ad52f…0aaf`, TrackedChannel
  stays "stable-5.0". Version stays 5.2.0 — it moves only with the
  coupled re-pin. The newer-payload detector now watches the OKD
  stream: a newer node (a future .11) drifts advisively naming the
  new payload and its components — the bump signal; nothing
  auto-promotes. The tracked payload's image-references, verified
  live: service-ca-operator ed872ba1 → scos-content@sha256:e830d67b…,
  machine-config-operator aa5d2b3b → sha256:8726f93d…, kube-rbac-proxy
  14b6905a → sha256:31494a07… — the same source commits as the OCP
  5.0.4 payload, and the scos-content digests are single-arch docker
  manifests that serve anonymous pulls (so a future re-pin deploys
  exactly the payload component digests — no platform-manifest split).
- The deployed-image binding entry (sol condition 1) carries the
  whole chain in one anonymous walk: the OKD graph names the tracked
  version's node, the node's payload digest resolves at the registry,
  that payload's image-references name the component digests, and
  those are compared against the layers' deployed OperatorImage pins
  by digest. While the origin-CI pins stand it drifts advisively with
  both digests named per layer — the re-pin-pending state — and it
  reads only the tracked version's own node (not the channel's
  newest), so a newer release cannot flip it: provenance drift stays
  the bump signal, binding drift stays re-pin-pending. kube-rbac-proxy
  stays in the image-references read as the sidecar re-decision's
  evidence and is deliberately unbound to the deployed brancz pin.
- The moved TrackedPayload rides the digest-existence gate unchanged:
  missing or not-anonymously-pullable fails the run.
- Live gate (2026-12-15): `make check-pins` exits 0 — 28 entries, the
  provenance entry current naming stable-5.0 on updates.okd.io,
  5.0.0-okd-scos.10, the tracked digest, and all three components;
  the binding entry drifted advisively naming both layers (deployed
  af43e397…/fadba34d… vs payload e830d67b…/8726f93d…); zero missing,
  zero unpullable. The two other drifted entries are pre-existing
  advisory drift (the CO-proof dev feed, a newer Strimzi release).
  Gates: full unit suite green, vet clean, lint 0 issues.

### What the OKD round's increment 2 landed (2026-12-15)

The coupled re-pin itself — the §7 item "The coupled service-ca +
machine-config re-pin (§17 branch (d))". All facts below probed live
from this machine the day of landing; the scan artifacts live under
/tmp/opencode/scan-increment2/.

**The re-pin.** Both layers' operator pins moved onto the tracked
payload's components, and internal/payload's Version moved with them:
service-ca OperatorCommit ed872ba1… with OperatorImage
`quay.io/okd/scos-content@sha256:e830d67b…`; machine-config
OperatorCommit aa5d2b3b… with OperatorImage
`quay.io/okd/scos-content@sha256:8726f93d…`; Version
"5.0.0-okd-scos.10" — the tracked payload's own version string, now
equal to TrackedVersion by construction. The version-matched surfaces
all ride the one constant and compare by string equality in the
operators' own code (verified at the pinned commits: the MCO's
`optr.vStore.Get("operator")` is `--payload-version` verbatim and its
images.json/os-image ConfigMap reads refuse a mismatched releaseVersion;
the service-ca operator's FeatureGate accessor derives its desired
version from the ClusterVersion status the layer writes, because the
upstream OPERATOR_IMAGE_VERSION env stays the "0.0.1-snapshot"
placeholder). The service-ca render set was byte-identical at the new
commit — all 13 sources and SourceDigests unchanged — so only the
header and the two pinned image refs changed in its asset. The MCO
render set changed in three of eight sources: the images.json dropped
`frrK8sImage` and `kubeVipImage` and renamed the haproxy placeholder
tag (`haproxy-router-haproxy32` → `haproxy-router`), the Deployment
lost the readOnlyRootFilesystem securityContext and its memory request
moved 180Mi → 50Mi, and the ClusterOperator status stub shrank — all
anchor shapes held, and the render's rewrites shrank to match (two
fewer on-prem empties, one placeholder tag renamed). The Deployment's
lost readOnlyRootFilesystem is an accepted posture change, recorded
as such: the operator container now runs with a writable root
filesystem — upstream-faithful bytes were the re-pin's contract, the
render does not restore what upstream dropped, and the operator is a
cluster-admin workload on a disposable cluster (the drop was
reviewed with the security gate, which found no compensating
exposure). ParseGeneric
verified against the MCO's vendored apimachinery at the pinned commit:
"5.0.0-okd-scos.10" parses (5.0.0) where the boot-image skew
comparisons need it.

**The FeatureGate table re-derived.** The union of gates the two
deployed operators query at their Default-feature-set state, read
from the pinned commits' own code and vendored openshift/api:
service-ca queries two (ShortCertRotation, ConfigurablePKI — the
5.2 line's TLSGroupPreferences observer does not exist at ed872ba1);
the MCO queries ten (every `Enabled(features.…)` in its pkg/ and
cmd/: AdditionalStorageConfig, BootImageSkewEnforcement,
ConfigurablePKI, CRIOCredentialProviderConfig,
ImageModeStatusReporting, IrreconcilableMachineConfig,
ManagedBootImagesCPMS, NoRegistryClusterInstall, OSStreams,
SigstoreImageVerification). Eleven gates, one overlap. Seven enabled
at Default per the vendored declarations (the old table's four plus
BootImageSkewEnforcement, NoRegistryClusterInstall,
SigstoreImageVerification), four disabled (ConfigurablePKI,
ImageModeStatusReporting, ShortCertRotation — and OSStreams, the one
recorded deviation: Default-enabled upstream, disabled here because
its only readers are the osimagestream informers that this very
registration gates off, and the openshift-api-crds layer installs no
osimagestreams CRD). The old table's BGP/CAPI/Gomaxprocs/TLS entries
left with the 5.2 commit's code that queried them; the tests pin the
new counts.

**kube-rbac-proxy: keep brancz v0.23.1 — the recorded decision.**
The SCOS payload's kube-rbac-proxy component (14b6905a…,
scos-content@sha256:31494a07…) vendors the same vulnerable x/net
v0.58.0 the origin image did — the source vintage, not the registry,
carries the pre-auth HTTP/2 finding set
(GO-2026-6603/6610/6611/6612/6617), reachable in the proxy's shape
(h2 terminated on the metrics port, auth in the handler). Moving the
sidecar onto the payload component would restore a triaged reachable
regression with no compensating gain (116 MB vs 17.9 MB). The brancz
v0.23.1 binary ships x/net v0.61.0 — the fixed set (re-verified in
this round's scan). The reason is recorded in the provenance
(machineconfig/pins.go) and the binding entry reads the payload's
kbrp component as the decision's evidence, deliberately unbound.

**The executable scans (sol condition 2), exact deployed digests.**
Toolchains first: all three SCOS binaries carry go1.26.10 (Red Hat
1.26.10-1.el9_8) — the same toolchain the origin images carried, so
the stdlib halves of the advisories are unchanged from before; kbrp
brancz carries go1.27.3. Binary-mode govulncheck: service-ca SCOS 20
findings (origin 9), MCO operator 26 / controller 30 / daemon 30 /
server 23 (origin 17/18), kbrp 12 (unchanged pin, x/net v0.61.0 —
the five-finding set absent). The delta is the older module vintage
of the 5.0 source, triaged per-binary against the deployed shape:

- The five-finding set (6603/6610/6611/6612/6617): the server-side
  members are unreachable — the service-ca operator never enables h2
  (library-go ControllerCommandConfig defaults HTTP2 off; its
  apiserver serves through Serve(tls.NewListener), which never
  auto-configures h2), the MCO's own servers set empty TLSNextProto
  maps (pkg/server/api.go:349, pkg/controller/common/metrics.go:159),
  and the MCS is not deployed in this render (inert Service, no
  pods). GO-2026-6610 (the client-side h2 Transport framing bug —
  response smuggling when relaying h2 to a non-strict HTTP/1
  downstream) is not reachable: no component relays; the operators'
  h2 clients talk only to the cluster's own API server.
- The stdlib advisories new since the origin scans (7052/7051/7049/
  7039/7037 fixed go1.26.12; 6859 fixed go1.26.11): 7052 needs an
  httputil.ReverseProxy (none serves), 7051/5026 need IDNA
  processing of untrusted host names (the metrics/healthz servers
  parse none), 7049 needs an HTTPS proxy env the pods do not carry,
  7039/7037 need multipart parsing of untrusted input (none), 6859
  needs a MaxBytesReader handler (none — the standing triage).
- The otel set (6975/6974/6505/5158): the standing triage holds — no
  propagator, no TracerProvider, no exporter configured; otel
  reaches the binaries only through vendored component-base.
- The grpc advisories: 6441's vulnerable symbols are grpc's xDS
  RBAC filter builders (rbac.builder.ParseFilterConfig/
  ParseFilterConfigOverride) — present-but-unused in the operator,
  the controller, AND the daemon scans alike (grpc v1.82.1; the
  server, sco, and kbrp scans carry none of it); nothing configures
  an xDS server or client in any of them, and the daemon's CRI
  client — a unix-socket client to the node's own trusted runtime —
  never invokes xDS filter code, so the finding is dead code in all
  three, not a daemon-only CRI-client path; 6348/6443 reach the
  MCO binaries AND the service-ca operator, through vendored k8s.io/apiserver
  paths (the etcd3 storage and cacher code its library-go apiserver
  vendors) — the no-served-endpoint conclusion holds for both,
  because the sco's apiserver serves through Serve(tls.NewListener)
  and the MCO's own servers set empty TLSNextProto maps; 6061 is
  sco-ONLY (xDS RBAC engine and h2 transport server, grpc v1.79.3)
  — the MCO binaries already carry its fixed version (v1.82.1),
  and the sco's copy falls under the same no-served-endpoint
  triage; the Moby set (7067/4883/4887/5617/5668/5746)
  targets daemon-side features of a Moby the MCO does not run (the
  module reaches the binary through imagebuilder's parser);
  GO-2026-6778 targets the distribution registry client's pull
  verification, while the MCO vendors only the reference parser, and
  on this substrate baseOSContainerImage is empty — nothing pulls a
  layered OS image; the x/crypto/ssh set (6303/6354/6355) has no
  own-code import and no SSH endpoint in any operand.
- GO-2026-5932 is NOT part of that ssh set: it is the openpgp
  unmaintained-package advisory, and its only importer in the MCO's
  vendor tree is containers/image's signature mechanism
  (signature/mechanism_openpgp.go) — the same inert
  container-signature path 6778's registry-client finding sits in
  (nothing on this substrate verifies a container signature).
- GO-2026-6860/6866 (x/net html) appear in all four MCO binaries;
  the only importer is k8s.io/apimachinery's
  util/proxy/transport.go, and no component serves a reverse proxy
  that would parse untrusted HTML. kbrp carries the same pair
  through vendored paths, per its own triage below.
- GO-2026-6629 (x/text/secure/precis panic, listed by binary-mode
  govulncheck in all four MCO binaries) is a scan artifact, not a
  deployed finding: the precis package is not vendored at
  aa5d2b3b (vendor/modules.txt carries x/text/secure/bidirule
  only), and zero precis symbols exist in the deployed binaries'
  function tables — govulncheck's module-level x/text match lists
  symbols the stripped binaries cannot contain.
- GO-2026-5970 (x/text norm infinite loop, the sco binary): norm is
  present, but its only runtime importers at ed872ba1 are
  x/net/idna and x/text/cases — the same no-untrusted-hostname
  reasoning as 7051/5026 (the operator dials cluster-internal names
  from in-cluster config).
- kbrp's 12 findings are the classes §15 already triaged for this
  pin (stdlib 7052/7051/7049/7039/7038/7037 on go1.27.3, otel
  6975/6974, html 6866/6860 through vendored paths, 6859, openpgp
  module-level 5932): no new reachable class, x/net v0.61.0 holds.

The binary-mode caveat stands: a stripped-binary scan cannot prove
symbol-level reachability the way a source scan can, which is why the
reasoning is recorded with the scan and re-done at every repin.

**The fresh-cluster proof (sol condition 3).** TestMachineConfigLayer
(full profile, fresh kind cluster, anonymous pulls — no pull secret)
PASS in 258.75s on this amd64 host: the service-ca operator and
operand Running at
scos-content@sha256:e830d67b… within 13s of apply, ClusterOperator
Available=True; the MCO Deployment applied at
scos-content@sha256:8726f93d…, the daemon pod reporting `Version:
26bfcc90 (aa5d2b3b4a7c359c49b701a271b2acca44a1edf7)` — the exact
pinned commit — with `kube-rbac-proxy=ready` (the brancz sidecar
Running beside it); both built-in pools managed with rendered configs
generated by exactly the pinned controller (rendered-master-88d1…,
rendered-worker-7314…, 4 sources each); every registered layer's
verify check PASS including layer:machine-config and layer:service-ca
(the sidecar image comparison and the cert-injection contract). The
daemon's `failed to re-exec: permission denied` termination on kind's
Ubuntu-container node is the recorded substrate limit, byte-identical
to the origin-pin run's (§15) — the MCS stays Pending for the same
recorded reason.

**check-pins coherence (sol condition 3, continued).** The origin-CI
halves retired with the CI pins: both layers' branch-head staleness
comparisons and the origin operator tag re-reads are gone (no entry
describes a stream a deployed pin no longer comes from), the retired
constants (OperatorBranch, OperatorImageTag,
OperatorImageListDigest) left the layers' pins.go, and the two origin
manifest-list fixtures left testdata — the brancz sidecar's tag check
is the one tag-based comparison left, because the sidecar is the one
pin that still comes from a tag. The staleness signal is now the
provenance entry's newer-payload detector; the digest authority is
the binding entry, hardened in this increment with both approvers'
P2s: the graph's node for the tracked version is cross-checked
against the RECORDED payload identity (a mismatch is unknown, never a
comparison — binding-current provably means bound to the recorded
payload), and the components are looked up by their literal
source-location strings, not table position. The scos-content
deployed digests ride the digest-existence gate unchanged (it reads
the layers' OperatorImage constants), and the fixtures re-recorded:
live `make check-pins` exits 0 — 28 entries, 17 current, 2 drifted
(both pre-existing: the CO-proof dev feed, a newer Strimzi release),
0 missing, 0 not-anonymously-pullable, 0 unknown; the provenance
entry current naming stable-5.0 on updates.okd.io and all three
components; the binding entry current — the deployed digests are the
recorded payload's components; all 21 pinned image digests resolve
anonymously.

**Limits and trust basis.** The scos-content digests are
linux/amd64 single-arch manifests: native on this machine and the
CI runners (the amd64-only limit is the status quo the impact study
recorded — under binfmt emulation on arm64 hosts, as before). The
trust basis is the OKD publishing pipeline itself — the
updates.okd.io graph, the quay.io/okd registries, and the payload's
own image-references — probed anonymously and bound by digest; no
signature chain exists to verify (the sol review's condition 3
recorded that gap for the owner). Digest integrity is bound, publisher
identity is trusted-but-recorded. The self-build fallback
(trial-proven, /tmp/opencode/build-our-own-study.md) stays the
documented emergency path if the SCOS stream ever GCs a pinned digest
or stalls; recording it in docs/maintenance.md is the next increment's
work, together with the bump-procedure rewrite for the OKD stream
(the origin-CI interim-pin procedure there is superseded by this
record until then).

### What the OKD round's increment 3 landed (2026-12-15)

The docs record — the round's last §7 item. Everything below was
probed or run the day of landing.

- **maintenance.md**: both operator layers' bump procedures
  rewritten for the OKD stream — a bump starts from the
  newer-payload detector's report, moves internal/payload's tracked
  identity and Version together, and re-derives every layer pin from
  the new payload's image-references; the executable-scan procedure
  and its §17 record destination are now part of both bullets; the
  kbrp sidecar's re-decision rule (evidence, never default) is
  written down where the pins' comments point. The origin-CI
  interim-pin procedure retired with the constants it described
  (OperatorBranch, OperatorImageTag, era-tag re-probes, the
  manifest-list fixture re-record — none exist anymore). The
  self-build fallback is recorded as the emergency path: the named
  owner decision it requires, the trial-proven mechanics (public
  vendored commits; CI-registry FROM lines substituted with
  docker.io/library/golang and quay.io/centos/centos:stream10; the
  MCO builder's one added apt line; GHCR hosting; the label-based
  provenance check that replaces the payload binding), and the
  honest one-time and recurring cost. The gate's "missing" failure
  mode now points at it.
- **reference.md**: both layers' entries name the OKD source and
  5.0.0-okd-scos.10 with the digest chain (graph → scos-release
  payload → image-references → the deployed scos-content digests)
  and the kbrp exception. The machine-config row was ADDED to the
  layer table — a pre-existing gap this increment closed: the
  registry's eighth layer (builtin order: …service-ca,
  machine-config, route-shim…) was missing from the table entirely,
  so reference.md documented nine of ten layers. The row states what
  the layer applies and what verify checks, the dependency text
  gains machine-config's prerequisites (openshift-api-crds,
  node-labels, service-ca), and the scope note now says the daemon
  never manages a kind node instead of reading as if no
  machine-config layer existed.
- **The gate-folded cleanups (both approvers' P3s)**: the dead
  commitBound machinery is gone (quaypins.go's field, its branch,
  and the origin-CI fix text — the brancz sidecar's fix text is
  unconditional and names the maintenance procedure); the
  Version == TrackedVersion invariant has its unit pin
  (internal/payload's first test file — a bump moving one constant
  without the other now fails `make test`, not only the live
  binding entry); binding.go's three lookups share named constants
  with the provenance table (cincinnati.go), so a table edit can no
  longer leave the binding reading zero-value components.
- **The scan record completed (the security gate's required
  items)**: 6629 and 5970 triage lines, the 5932 openpgp split from
  the ssh set, the grpc set's sco reach through vendored
  k8s.io/apiserver paths, the 6860/6866 MCO importer named — all
  folded into the increment-2 record above, re-verified against the
  scan outputs and the pinned commits' vendor trees before writing.
  The verify gate afterwards caught two placement errors the grpc
  rewrite had introduced — 6441 listed daemon-only (its xDS RBAC
  filter builders sit present-but-unused in the operator,
  controller, and daemon alike) and 6061 listed as reaching the MCO
  binaries (it is sco-only; the MCO binaries carry its fixed grpc)
  — and a follow-up commit corrected the increment-2 record to
  match the scans. The readOnlyRootFilesystem drop is recorded as
  an accepted posture change, not just a byte delta.
- **Live gates**: `make check-pins` exits 0 — 28 entries, 17
  current, 2 drifted (the pre-existing advisory pair: the CO-proof
  dev feed, a newer Strimzi release), 0 missing, 0
  not-anonymously-pullable, 0 unknown in this run (the
  api.github.com rate-limit unknowns of the prior runs did not
  recur), 9 excluded; the provenance and binding entries current;
  all 21 pinned image digests resolve anonymously. gofmt clean, vet
  clean, the full unit suite green, lint 0 issues.
- **Hygiene**: the stray `trusting_joliot` container and the
  selfbuild study image left the shared daemon (the parallel
  CI-investigation round's containers were not touched); the round's
  /tmp bulk was cleaned — the extracted scan roots, the
  reachability-probe source trees and tarballs, and the self-build
  trees (the three working Dockerfiles are preserved under
  /tmp/opencode/selfbuild-dockerfiles/, the govulncheck outputs stay
  under /tmp/opencode/scan-increment2/, both ephemeral by nature:
  the durable record is this section and maintenance.md).

### Pending authorized-session edit

The pins-stale workflow's header comment still describes the old
advisory-only exit semantics; the objective authorized the
comment-only update, but the workflow-session guard refuses edits
under the workflows directory (the staged-move discipline, §8's
precedent). The exact replacement — a normal session applies it
verbatim, and the workflow contract test stays green (it pins no
comment text):

    # Pins-staleness CI (PLAN.md §7, design record §9): a daily,
    # advisory-about-drift, check-only job that compares every pinned
    # external input against its upstream source and prints the drift
    # report into this job's log. Drift never fails the run. One thing
    # besides structural failure does: a pinned image digest that no
    # longer resolves at its registry — missing, or not anonymously
    # pullable — because every create using it fails at rollout
    # (docs/maintenance.md, "Pins-staleness job").

(The same edit retires the header's stale "weekly" — the schedule has
been daily since 2026-12-10.) maintenance.md and the Makefile's
check-pins comment already describe the new semantics.
