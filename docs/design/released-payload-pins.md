# 17. Released-payload pins — design record (§17)

Condensed from the PLAN.md §17 design record (2026-12-15); § numbering preserved for cross-references. History: docs/agent-worklog/released-payload-pins.md.

## Design

The service-ca and machine-config layers pin their operator images
from a released payload, never from origin CI tags. CI tag digests are
garbage-collected upstream: four same-tag GCs in one week, each
killing creates between daily check-pins runs. The owner's 2026-12-11
ruling binds this record — pin released versions only, no CI builds,
no CI-build mirroring. A released payload digest is immutable. A
pinned digest cannot vanish.

### The tracked payload

[internal/payload](../../internal/payload/payload.go) records the
tracked identity on the OKD/SCOS stable stream:

- `TrackedChannel` `stable-5.0`, resolved at
  `https://updates.okd.io/api/updates/graph?channel=stable-5.0` (the
  OCP-style graph path 404s on that host).
- `TrackedVersion` `5.0.0-okd-scos.10`.
- `TrackedPayload` `quay.io/okd/scos-release@sha256:5832475a…` (the
  full digest lives in the constant).
- `Version` equals `TrackedVersion`, pinned by a unit test. The
  emulated release and the tracked payload are one identity. Every
  version-matched surface rides the one constant: the MCO's
  `--payload-version`, the images.json and os-image ConfigMap
  `releaseVersion`, and the shared FeatureGate status entry.

The payload's component metadata lives in
`release-manifests/image-references`, the last layer of the payload
image. check-pins reads it through
`https://quay.io/v2/okd/scos-release` (blob reads redirect to CDN
hosts the `*.quay.io` allowlist covers), verifies every fetched byte
against the digest that addressed it, and refuses a multi-arch
manifest index. The tracked payload maps:

| component | commit | image |
|---|---|---|
| service-ca-operator | `ed872ba1…` | `quay.io/okd/scos-content@sha256:e830d67b…` |
| machine-config-operator | `aa5d2b3b…` | `quay.io/okd/scos-content@sha256:8726f93d…` |
| kube-rbac-proxy | `14b6905a…` | `quay.io/okd/scos-content@sha256:31494a07…` |

The components build from the same source commits as the OCP 5.0.4
payload. The scos-content digests are single-arch linux/amd64 docker
manifests that serve anonymous pulls, so the layers deploy exactly the
payload's component digests with no platform-manifest split.

The OKD version grammar is `X.Y.Z-okd-scos.N` and nothing else.
check-pins filters nodes to the tracked minor (the live graph mixes a
4.22.0-okd-scos.10 node into the channel), orders the suffix
numerically (.9 < .10), and treats one version string carrying two
different payloads as unknown — never a guess. The plain-X.Y.Z regex
the OCP walk uses matches zero OKD nodes. The recorded live graph is
committed at
[tools/check-pins/testdata/okd-stable-5.0-graph.json](../../tools/check-pins/testdata/okd-stable-5.0-graph.json).

Two stable-channel constants coexist deliberately:
`trackedStableChannel` in
[tools/check-pins/cincinnati.go](../../tools/check-pins/cincinnati.go)
serves the openshift/api CRD check on the OCP stream
(api.openshift.com). `TrackedChannel` serves the tracked payload on
the OKD stream (updates.okd.io). Both are `stable-5.0` today. Each
entry's report names the channel it consulted.

### The check-pins entries

[tools/check-pins](../../tools/check-pins) carries this design in
three entries:

- **Payload provenance** (cincinnati.go): resolves the tracked channel
  and asserts the tracked payload is the channel's newest. A newer
  node drifts advisively, naming the new payload and its components —
  the bump signal. Nothing auto-promotes.
- **Deployed-image binding** (binding.go): proves both layers'
  deployed `OperatorImage` digests are the tracked payload's
  components, in one anonymous walk. The graph names the tracked
  version's node, the node's payload digest is cross-checked against
  the recorded `TrackedPayload` (a mismatch is unknown, never a
  comparison), the image-references name the component digests, and
  those are compared against the deployed pins. The entry reads only
  the tracked version's own node, so a newer release cannot flip it.
  Provenance drift is the bump signal. Binding drift means a bump
  moved the tracked identity without the coupled re-pin, or a layer
  pin was mis-edited away from the payload's image-references.
  kube-rbac-proxy is read as the sidecar decision's evidence and
  deliberately unbound.
- **Digest-existence gate** (existence.go): every registry image
  digest pinned under internal/ must resolve by digest against its
  registry in the same run, anonymously — kind nodes carry no pull
  secret (the machine-config layer's pull-secret fixture is an empty
  dockerconfigjson). The states are distinct: resolvable (200, proven
  a manifest), missing (404 — fails the run), not-anonymously-pullable
  (401/403 even with the anonymous token — fails the run), unknown
  (network/5xx — advisory). The failing pin, its layer, and the
  failure mode are named on stderr and in the report. A missing
  digest is that pin's emergency path
  ([docs/maintenance.md](../maintenance.md), "The self-build
  fallback"). Boundary: internal/ digest references only. The
  kube-rbac-proxy tag-provenance manifest-list digest stays on the
  advisory same-tag check's path. The kind node image pin keeps its
  release-notes comparison.

The origin-CI checks retired with the CI pins: branch-head staleness,
operator tag re-reads, and the era-tag manifest-list fixtures. The
newer-payload detector is the staleness signal. The binding entry is
the digest authority.

## Decisions

- **Branch (d) — the OKD/SCOS stable stream (owner, 2026-12-15).** The
  constraint set {pin released payload digests, kind nodes pull
  anonymously, no CI-build mirroring} is satisfiable only where the
  payload's component images serve anonymous pulls. The OCP payload's
  components (`quay.io/openshift-release-dev/ocp-v5.0-art-dev`) deny
  anonymous pulls. The OKD scos-content digests serve them, and
  GC-resistance there was probed back to 2022-era digests. SCOS serves
  CentOS Stream bytes, not RHEL payload bytes — accepted because the
  origin-CI pins already ran CentOS Stream 10 (same glibc, same Go
  toolchain), so the trade is unstable CI bytes for released bytes of
  the same distro.
- **Never swap a digest pin for a tag.** Operator pins are
  digest-addressed by construction. Render tests refuse tag-shaped
  bumps. The binding and existence gates read digests only.
- **kube-rbac-proxy stays brancz v0.23.1, deliberately not the
  payload's component.** The SCOS payload's kube-rbac-proxy
  (`14b6905a…`, `scos-content@sha256:31494a07…`) vendors the same
  vulnerable x/net v0.58.0 the origin image did. The source vintage,
  not the registry, carries the pre-auth HTTP/2 finding set
  (GO-2026-6603/6610/6611/6612/6617), reachable in the proxy's
  shape: h2 terminated on the metrics port, auth in the handler.
  Moving the sidecar onto the payload component would restore a
  triaged reachable regression with no compensating gain (116 MB
  against the brancz build's 17.9 MB). The brancz v0.23.1 binary
  ships x/net v0.61.0, the fixed set. The reason is recorded beside the pin
  ([internal/layers/machineconfig/pins.go](../../internal/layers/machineconfig/pins.go)).
  The binding entry reads the payload's component as the decision's
  evidence, deliberately unbound. Every bump re-decides the sidecar on
  evidence. It is never moved by default.
- **OSStreams is disabled, deviating from a real 5.0 cluster.** Its
  only readers are the operator's osimagestream informers, which this
  very registration gates off. The openshift-api-crds layer installs
  no osimagestreams CRD. See `FeatureGateStatus` in
  [internal/payload](../../internal/payload/payload.go).
- **The MCO operator container runs with a writable root filesystem.**
  The pinned commit's Deployment dropped `readOnlyRootFilesystem`
  upstream. Upstream-faithful bytes are the re-pin's contract. The
  render does not restore what upstream dropped. The operator is a
  cluster-admin workload on a disposable cluster.
- **amd64-only status quo.** The scos-content digests are linux/amd64
  single-arch manifests: native on amd64 hosts and CI runners, under
  binfmt emulation on arm64 hosts. No arm64 payload exists to pin.
- **Trust basis.** The OKD publishing pipeline — the updates.okd.io
  graph, the quay.io/okd registries, the payload's own
  image-references — probed anonymously and bound by digest. No
  signature chain exists to verify. Digest integrity is bound.
  Publisher identity is trusted-but-recorded.
- **Self-build fallback (emergency path).** If the SCOS stream ever
  GCs a pinned digest or stalls, the fallback is building the
  component images from the payload's public commits
  (build-our-own-study, trial-proven 2026-12-15). A named owner
  decision is required before use. It is never an agent's own call.
  The mechanics and costs live in
  [docs/maintenance.md](../maintenance.md) ("The self-build
  fallback").

## Procedures

### The coupled two-layer bump (branch (d))

Both operator layers and the tracked identity move in ONE coupled
increment — never one alone. `Version` is shared: the MCO refuses an
images.json or os-image ConfigMap whose `releaseVersion` differs from
its own, and the service-ca operator blocks until a FeatureGate status
entry matches its version. A staggered move leaves one layer's live
gate red between increments.

1. Start from the newer-payload detector's drift report (the
   provenance entry names the newer payload and its components). A
   bump is owner-approved, never automatic, and never starts from a
   registry tag.
2. Move `TrackedChannel`, `TrackedVersion`, `TrackedPayload`, and
   `Version` together (`Version == TrackedVersion`, unit-pinned).
3. Re-derive both layers' `OperatorCommit` and `OperatorImage` from
   the new payload's image-references.
4. Re-fetch the sources at the new commits, re-record `SourceDigests`,
   and re-render the operator assets (render tests pin them
   byte-for-byte). The version-matched surfaces ride `Version` and
   need no separate edit.
5. Re-derive the FeatureGate status entry: the union of gates both
   deployed operators query at their Default-feature-set state, read
   from the new commits' own code. library-go's `Enabled` panics on an
   unregistered name, so the entry must register exactly that union.
6. Re-decide the kube-rbac-proxy sidecar against the new payload's
   kube-rbac-proxy component on scan evidence — never by default.
7. Re-scan the executables per the executable-scan procedure below,
   and record the triage in this record.
8. Run `make test`, then the integration suite on a fresh kind
   cluster with anonymous pulls.

The per-layer details live in
[docs/maintenance.md](../maintenance.md) ("Bump steps the report does
not cover").

### The executable scan

For each deployed image: `crane export` the pinned digest. Run `go
version` and `go version -m` on the operator binary for the toolchain
and module versions. Run `govulncheck -mode binary` for the findings,
with each finding's reachability reasoned against the deployed shape.
Record the result here — this record is the scan triage's home, and
the reasoning is re-done at every repin: a stripped-binary scan cannot
prove symbol-level reachability the way a source scan can.

The standing triage for the current pins (2026-12-15 scans, exact
deployed digests):

- Toolchains: the three SCOS binaries carry go1.26.10. The brancz
  kube-rbac-proxy binary carries go1.27.3.
- The x/net pre-auth HTTP/2 set (GO-2026-6603/6610/6611/6612/6617) is
  unreachable in the deployed shapes. The service-ca operator never
  enables h2: library-go defaults HTTP2 off, and its apiserver serves
  through `Serve(tls.NewListener)`. The MCO's own servers set empty
  `TLSNextProto` maps. The MCS is not deployed. No component relays h2
  downstream (6610's client-side framing bug).
- The stdlib advisories fixed in go1.26.11/12 (7052/7051/7049/7039/
  7037, 6859): no reverse proxy served, no IDNA processing of
  untrusted host names, no HTTPS proxy env in the pods, no multipart
  parsing of untrusted input, no MaxBytesReader handler.
- The otel set (6975/6974/6505/5158): no propagator, TracerProvider,
  or exporter configured.
- grpc: 6441's xDS RBAC filter builders are present-but-unused in the
  MCO operator, controller, and daemon alike (nothing configures an
  xDS server or client). 6348/6443 reach the MCO binaries and the
  service-ca operator through vendored k8s.io/apiserver paths, with no
  served endpoint in either. 6061 is service-ca-only (xDS RBAC engine
  and h2 transport server, grpc v1.79.3). The MCO binaries carry its
  fixed version (v1.82.1).
- The Moby set (7067/4883/4887/5617/5668/5746) targets daemon-side
  features of a Moby the MCO does not run. GO-2026-6778 targets the
  distribution registry client's pull verification. The MCO vendors
  only the reference parser, and `baseOSContainerImage` is empty on
  this substrate.
- The x/crypto/ssh set (6303/6354/6355): no own-code import, no SSH
  endpoint. GO-2026-5932 is separate — the openpgp unmaintained-package
  advisory, imported only by containers/image's signature mechanism,
  inert on this substrate.
- GO-2026-6860/6866 (x/net html): the only importer is
  k8s.io/apimachinery's proxy transport. No component serves a reverse
  proxy that would parse untrusted HTML.
- GO-2026-6629 (x/text/secure/precis) is a scan artifact: precis is
  not vendored at the pinned commit, and no precis symbols exist in
  the deployed binaries' function tables.
- GO-2026-5970 (x/text norm): the only runtime importers are
  x/net/idna and x/text/cases — the no-untrusted-hostname reasoning
  above.
- The brancz kube-rbac-proxy binary's own triage lives in
  [§15](machine-config-operator.md): x/net v0.61.0 holds, no new
  reachable class.

## Open items

- The pins-stale workflow's header comment still describes the old
  advisory-only exit semantics. The objective authorized the
  comment-only update, but the workflow-session guard refuses edits
  under the workflows directory. A normal session applies this
  verbatim (the workflow contract test pins no comment text):

      # Pins-staleness CI (PLAN.md §7, design record §9): a daily,
      # advisory-about-drift, check-only job that compares every pinned
      # external input against its upstream source and prints the drift
      # report into this job's log. Drift never fails the run. One thing
      # besides structural failure does: a pinned image digest that no
      # longer resolves at its registry — missing, or not anonymously
      # pullable — because every create using it fails at rollout
      # (docs/maintenance.md, "Pins-staleness job").

  The same edit retires the header's stale "weekly" — the schedule has
  been daily since 2026-12-10.
