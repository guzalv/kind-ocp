# 14. Service-serving-cert layer — design record (§14)

Condensed from the PLAN.md §14 design record (2026-12-15); § numbering preserved for cross-references. History: docs/agent-worklog/service-serving-cert.md.

## Problem and stance

A consumer that deploys in OpenShift mode needs platform
service-serving certificates. The StackRox charts' `env.openshift:
true` mounts `*-ocp-tls`/`monitoring-tls` secrets that only the
platform's service-ca creates from
`service.beta.openshift.io/serving-cert-secret-name` Service
annotations. Their ServiceMonitors assume the
`serving-certs-ca-bundle` ConfigMap CA-bundle injection. The missing
signer was the sole mode-specific blocker (proven live, 2026-12-03).

The stance, settled with the user: reuse the real operand — the
upstream service-ca-operator — never a reimplementation. A minimal
signer of our own is the documented fallback only. The CVO-less
probe produced the verdict: the real operator runs CVO-less and
serves the annotation contract, so no fallback signer is needed.
The probe's machinery became the layer (`internal/layers/serviceca`,
name `service-ca`, registered after scc-admission and before
machine-config) — one installer of one operator, never two.

## Design

### Pins and sources

- Operator: `github.com/openshift/service-ca-operator` (renamed from
  cluster-service-ca-operator) at commit
  `ed872ba14b615ca5726ae90e987268877a0b0b20` — the OKD/SCOS tracked
  payload's service-ca-operator component commit
  (`5.0.0-okd-scos.10`, probed 2026-12-15).
- Image:
  `quay.io/okd/scos-content@sha256:e830d67b8e4aaf7192384552afda182f0d427ff124aa956903929146edb2e0e8`
  — the payload component's digest: a single-arch linux/amd64
  manifest, anonymously pullable. One image serves both halves. The
  operand is the same image's `controller` subcommand (the
  `CONTROLLER_IMAGE` env the operator's render substitutes).
- Payload version: `internal/payload.Version`
  (`5.0.0-okd-scos.10`), one constant shared with the
  machine-config layer.

The 13 committed source manifests are the pinned commit's bytes,
per-file SHA-256 pinned in `SourceDigests`. The deterministic render
assembles them in the CVO's own filename order with two anchored,
counted rewrites: the Deployment's exactly-two floating image refs
become the digest pin (upstream floats a tag), and the
ClusterOperator's spec-less status block gains `spec: {}` (the real
clusteroperators CRD requires a spec once the object exists, and the
CVO's own apply path supplies one on a real cluster). A test proves
rendering the committed sources reproduces the committed asset
byte-identically. An anchor that does not appear exactly its counted
times fails the build.

Excluded from the render set, with reasons: `image-references` (the
ImageStream is OpenShift's image-resolution machinery, replaced by
digest pinning), `05_deploy-ibm-cloud-managed.yaml` (another
platform's Deployment variant), `02_crd.yaml` (the servicecas CRD —
the openshift-api-crds layer's CRDSources table owns it, and one
object has one owner), and the `0000_90_*` monitoring manifests (they
are selected by the real cluster-monitoring stack's labels, which
this substrate does not run, so applying them would create dangling
objects).

The NetworkPolicies are included deliberately. kindnet enforces
NetworkPolicy here, and the allow policies' egress rules include an
unrestricted apiserver rule, so the operator's and operand's needs
survive enforcement. Excluding them would drift from what a real
cluster runs for no gain.

### CVO-less preconditions

Beyond its own manifests the operator requires:

1. A ClusterVersion `version` whose status carries the desired
   version, and a FeatureGate `cluster` with a status entry for that
   version. The library-go FeatureGateAccess the operator's startup
   blocks on exits empty-handed when either object is missing
   ("timed out waiting for FeatureGate detection" after one minute —
   a hard startup failure, not a degraded condition). The
   ClusterVersion status must carry the real CRD's full required set
   (desired, availableUpdates, observedGeneration, versionHash) once
   a status is written at all. The layer writes both statuses through
   the status subresource under its own field manager. The synthetic
   content is the honest statement: without a CVO nothing else writes
   them, and the desired version and image are the layer's own pins.
2. The FeatureGate status entry registers every gate the operator
   queries, at its Default-feature-set state (ShortCertRotation and
   ConfigurablePKI at this commit). The registration is
   load-bearing: library-go's accessor panics on an unregistered
   name. The entry is the payload-wide union built once in
   `internal/payload` and shared with the machine-config layer —
   both layers write the same version-keyed entry, and a server-side
   apply of the `status.featureGates` list is all-or-nothing, so two
   separate entries would overwrite each other.
3. The `openshift-config-managed` namespace (the resource-sync
   destination the operator publishes the CA bundle copy into,
   `openshift-config-managed/service-ca`) and `openshift-config`
   (watched — the operator tolerates its absence, but any real
   cluster has it).
4. SCC-admission UID injection over the operand namespace. The
   operand Deployment the operator self-applies sets `runAsNonRoot`
   without a UID and the image has no USER directive, so the kubelet
   refuses the container without an injected UID ("runAsNonRoot and
   image will run as root"). The scc-admission layer appends
   `openshift-service-ca` to its watchedNamespaces automatically
   when the applied composition includes this layer, so an override
   can no longer drop the operand out from under the layer that
   needs it. The operator Deployment itself carries an explicit
   runAsUser and needs nothing.
5. The ClusterOperator `service-ca` (in the render set) and the
   servicecas CRD `servicecas.operator.openshift.io` (owned by the
   openshift-api-crds layer). The layer's preflight reads the CRD
   Established and refuses fast, naming the missing platform layer.

What the operand needs CVO-less: standard kube APIs only (Services,
Secrets, ConfigMaps, APIServices, CRDs, webhook configurations) plus
the two volumes the operator itself creates (the `signing-key`
Secret and the `signing-cabundle` ConfigMap in openshift-service-ca).
The operand's ClusterVersion/FeatureGate/PKI informers sit behind the
ConfigurablePKI feature gate, which stays off.

The operator Deployment's `priorityClassName:
system-cluster-critical` is a kube-apiserver built-in kind serves.
Its node selectors match the node-labels layer's master label, and
the config-openshift layer's Infrastructure status
(controlPlaneTopology HighlyAvailable) keeps the operand on the
master role label.

### The annotation contract

A Service annotated
`service.beta.openshift.io/serving-cert-secret-name` yields the named
Secret with `tls.crt`/`tls.key` whose SANs are exactly
`<service>.<namespace>.svc` and
`<service>.<namespace>.svc.cluster.local`, and whose certificate
cryptographically chains to the CA published in
`openshift-service-ca/signing-cabundle`'s `ca-bundle.crt` key. A
ConfigMap annotated
`service.beta.openshift.io/inject-cabundle: "true"` gets the
`service-ca.crt` key injected with the same bundle.

The contract checks refuse rather than miss. The verified chain must
end at a CA in the bundle distinct from the leaf: Go's x509
verification accepts a one-certificate path when the leaf itself
sits in the trust pool, so a leaf offered as its own bundle would be
self-anchored. A CA certificate offered as the serving leaf is
refused by name. SANs beyond the DNS names (IP, email, URI) are
refused. The key pairing is the standard library's `tls.X509KeyPair`.

## Decisions

- **The pinning model** — see the
  [released-payload-pins design record](released-payload-pins.md).
  The pins derive from the tracked OKD/SCOS payload's
  image-references. The check-pins deployed-image binding entry
  proves the chain live: the graph names the tracked version's node,
  the node's payload digest resolves, its image-references name this
  commit and this image digest, and the deployed pin must equal the
  component. Released payload digests are immutable, so the origin-CI
  same-tag GC hazard cannot recur. A bump follows maintenance.md's
  service-ca procedure (re-derive the pins from the new payload,
  re-fetch, re-render, re-scan the executable, review the diff). The
  emergency path if a payload digest ever stops resolving is
  maintenance.md's self-build fallback.
- **The standing toolchain fact**: the deployed image carries
  go1.26.10, past the GO-2026-6090 fix (TLS server CPU exhaustion)
  that the 2026-12-04 security round blocked on. The executable scan
  and its reachability triage live in §17's re-pin record, and every
  repin re-runs them per maintenance.md.
- **The operator restarts exactly once**, about 80 s after its first
  start. It bootstraps with self-signed certs, the operand mints its
  serving-cert secret, and library-go's serving-cert watcher exits 0
  onto the platform-signed cert. One-time, self-healed, upstream
  design — a future `restarts=1` read is this restart, not a crash
  loop.
- **Admin-only boundary**: the operator's cluster-admin
  ClusterRoleBinding is upstream's own, and the operand mounts the
  cluster's signing key with cluster-wide Secret read/write. Neither
  the upstream all-egress NetworkPolicies nor the SCC shim's UID
  injection is tenant isolation. Both service-ca namespaces stay
  reserved for managed components (the recorded condition
  CVE-2026-92828 / OCPBUGS-111304 tracks the grant).

## The verify model

Apply, all under the layer's own field manager: preflight (config
APIs served, a master-labeled node, the servicecas CRD Established —
fast refusals naming the missing platform layer), the CVO-less
preconditions, the validated rendered asset, the ClusterOperator
status through the subresource, the two rollout waits (operator and
operand), and the ClusterOperator health wait. The health criterion
requires Available=True and Degraded=False explicitly. An absent or
Unknown Degraded is a failure naming the unwritten verdict.

Verify: both Deployments Available with their rollout complete and
at least one available replica each, on exactly the pinned image. A
zero-replica Deployment reports both a completed rollout and
`Available=True` (zero available satisfies zero desired), so the
replica count is a separate gate. A drifted image reference, an
incomplete rollout, or a scale-to-zero is refused, not probed. Then
the ClusterOperator verdict, the published CA bundle parsed and
required to be an in-window CA, and the cluster-instance binding.

Then the live contract proof: a token-named fixture namespace the
check creates, proves both annotation halves in, and removes. The
deletes are UID-preconditioned, the cleanup runs under
`context.WithoutCancel` with its own deadline (a caller canceling
after the create must not strand the namespace), an age-gated
leftover sweep removes the fixtures of interrupted runs, and a
cleanup failure is an error, never a PASS. The probe is Verify's one
transient mutation.

## The consumer proof

The StackRox example pins `env.openshift: true` (both values
writers, all four chart sites) and keeps
`monitoring.openshift.enabled` true. With the
flag on, the charts annotate five Services
(`central`/`central-ocp`/`sensor`/`sensor-proxy`/
`admission-control`) and mount the named secrets, which nothing but a
service-ca mints. Proven end to end on a fresh full-profile cluster:
central rolled out, the sensor cluster HEALTHY in Central, and all
five Secrets `kubernetes.io/tls`, openssl-verified against the
published CA, with exactly the operand's SAN shape and the 26-month
service-ca lifetime.

The ServiceMonitor TLS scrape is unsupported on this substrate and
is reported as such, never forced to a pass. The platform client
certificates the monitors' `certFile`/`keyFile` assume do not exist
(nothing here mints them), and the pinned prometheus operator
refuses file-referencing TLS configurations at selection. The
serving half this layer owns — the minted certificates and the
CA-bundle injection the `caFile` assumes — is what the layer's check
proves live on every full-profile cluster.

## Constraints

- **amd64-only**: the pinned image is a single-arch linux/amd64
  manifest. A single-manifest digest pulls on any node: natively on
  amd64 (this machine and the CI runners), under binfmt emulation on
  arm64 (Docker Desktop ships the qemu interpreters). The rollout
  waits must show the pods Ready or fail naming the cause.
- **CA rotation untested**: the layer proves the initial signing
  path only. The 13-month automated rotation and the intermediate-CA
  bridge are fidelity gaps, recorded here, not claimed.

## Open items

None.
