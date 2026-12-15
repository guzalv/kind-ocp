# 14. Service-serving-cert layer — design record (§14)

Moved verbatim from docs/PLAN.md §14 in the 2026-12-15 docs split; the § number is preserved for cross-references.

The §7 roadmap item as built. The problem it solves: a consumer
that *deploys* in OpenShift mode needs platform service-serving
certificates — the StackRox charts' `env.openshift: true` mounts
`*-ocp-tls`/`monitoring-tls` secrets that only the platform's
service-ca creates from
`service.beta.openshift.io/serving-cert-secret-name` Service
annotations, and their ServiceMonitors assume the
`serving-certs-ca-bundle` ConfigMap CA-bundle injection (proven
live, 2026-12-03: the missing signer was the sole mode-specific
blocker). The stance, settled with the user 2026-12-03: reuse the
real operand, not a reimplementation. A minimal signer of our own
is the documented fallback only if the real operator refuses to run
CVO-less; §14's increment-1 record is where that verdict lands.

Standing decisions, made up front:

- **The pins and their limit** — the operator is
  `github.com/openshift/service-ca-operator` (renamed from
  cluster-service-ca-operator) at a full 40-hex commit on the
  release-5.2 branch, and the image is
  `quay.io/openshift/origin-service-ca-operator@sha256:…` (the 5.2
  tag's linux/amd64 platform-manifest digest, re-probed at pin time;
  see the architecture bullet for why the platform manifest and not
  the list). The two pins are NOT cryptographically bound to each
  other: origin CI tags are not commit-mapped. What binds them here
  is the image's own build metadata — its vcs-ref labels name
  `65de774e…`, the same commit the manifests are pinned at — a
  pairing the pre-5.2 "same-era tag" convention could not make (the
  4.22-era pins the record started with were paired by era alone;
  the 2026-12-04 security round moved both pins to the image's own
  commit, see its record below). The upstream operator
  manifests float TWO image references — the Deployment's
  `spec…image` and the `CONTROLLER_IMAGE` env the operand Deployment
  inherits (the operand is the same image, `service-ca-operator
  controller`) — and the render digest-pins both (§3.2
  never-trust-a-tag).
- **The image's architecture, corrected from the roadmap** — the
  roadmap called the image multi-arch; it is not. Every
  quay.io/openshift/origin-service-ca-operator tag probed
  (4.19–4.22, 4.22.0, 5.0–5.2, latest, 2026-12-03/04) is a Docker
  manifest list carrying linux/amd64 only. That fact cuts deeper
  than run speed: containerd refuses to PULL a manifest-list digest
  whose platforms do not include the node's — "no match for platform
  in manifest: not found", observed live on the arm64 kind node
  (2026-12-04), 15 minutes of ImagePullBackOff — so the render pins
  the linux/amd64 PLATFORM MANIFEST digest inside the pinned tag's
  list (the list digest stays recorded beside it for provenance). A
  single-manifest digest pulls on any node: native on amd64 (CI),
  under binfmt emulation on arm64 (Docker Desktop ships the qemu
  interpreters; the proof showed both pods Ready on Apple Silicon,
  below).
- **The render set** — the operator's own `manifests/` files the
  layer applies, verbatim from the pinned commit except the two
  digest-pinned image refs: the two namespaces (operator and
  operand), each namespace's NetworkPolicy pair, the cluster-admin
  ClusterRoleBinding, the operator ServiceAccount, the metrics
  Service, the operator-config ConfigMap, the operator Deployment,
  the ServiceCA `cluster` CR, and the ClusterOperator `service-ca`.
  Excluded, with reasons: `image-references` (the ImageStream is
  OpenShift's image-resolution machinery, replaced by our digest
  pinning), `05_deploy-ibm-cloud-managed.yaml` (a different
  platform's Deployment variant), `02_crd.yaml` (the servicecas CRD
  the 5.2 line added to the operator's own manifest set — the
  openshift-api-crds layer's CRDSources table owns that CRD, and one
  object has one owner; at the 2026-12-04 repin the two copies were
  verified byte-identical, so the split carries no schema drift
  today), and the three `0000_90_*`
  monitoring manifests (cluster-monitoring scraping plumbing —
  PrometheusRole/RoleBinding in openshift-monitoring and a
  ServiceMonitor — which serve metrics collection, not the signing
  contract this item is about).
- **The NetworkPolicies, included deliberately** — upstream ships a
  default-deny-all plus an allow policy per namespace, and kindnet
  enforces NetworkPolicy here (first-hand, §13's record). The allow
  policies' egress rules include an unrestricted rule (`- {}`, the
  "Kubernetes API server; no port restriction" entry), so the
  operand's and operator's needs — apiserver egress, DNS on kind's
  CoreDNS, no required ingress beyond metrics — survive enforcement.
  Excluding them would drift from what a real cluster runs for no
  gain; including them is what the probe proves live.
- **The servicecas CRD, in-probe for increment 1** — the operator's
  pre-required ServiceCA CR is `operator.openshift.io/v1` and needs
  the `servicecas.operator.openshift.io` CRD, which the pinned
  openshift/api module carries
  (`operator/v1/zz_generated.crd-manifests/0000_50_service-ca_02_servicecas.crd.yaml`)
  but the openshift-api-crds layer's 19-CRD table does not include.
  The probe applies the CRD itself — committed bytes, digest-pinned
  against the same openshift/api commit the repo already pins —
  because increment 1 changes no layer. Increment 2 (the layer)
  moves it into CRDSources per the Route-CRD precedent, updating
  every "19 CRDs" reference.
- **The CVO-less preconditions, read from the operator's source at
  the pinned commit** — beyond its own manifests the operator
  requires: the `servicecas` CRD (above); a ClusterVersion `version`
  whose status carries a desired version, and a FeatureGate
  `cluster` whose status carries a featureGates entry for that
  version — the library-go FeatureGateAccess the operator's startup
  blocks on exits empty-handed when either object is missing
  ("timed out waiting for FeatureGate detection" after one minute,
  a hard startup failure, not a degraded condition); and the
  `openshift-config-managed` namespace, the destination the
  operator's resource-sync controller publishes the CA bundle
  ConfigMap into (`openshift-config-managed/service-ca`, copied
  from `openshift-service-ca/signing-cabundle`). The probe
  pre-creates all of these; the config-openshift layer's spec-only
  ClusterVersion gets its status written through the status
  subresource under the probe's own field manager. The ClusterOperator
  `service-ca` is pre-created per the upstream manifest although the
  operator's status controller would create it itself; the
  `openshift-config` namespace the operator watches is created too
  (its informers tolerate absence, but the namespace exists on any
  real cluster).
- **What the operator does NOT need CVO-less** — the operand is the
  same image's `controller` subcommand and needs only standard kube
  APIs (Services, Secrets, ConfigMaps, APIServices, CRDs, webhook
  configurations) plus the two volumes the operator itself creates
  (the `signing-key` Secret and the `signing-cabundle` ConfigMap in
  openshift-service-ca). The operand's ClusterVersion/FeatureGate/
  PKI informers exist only behind the ConfigurablePKI feature gate,
  which stays off. Two upstream manifest shapes, though, do not
  survive a CVO-less apply and the render rewrites them: the
  ClusterOperator carries no `spec`, which the real clusteroperators
  CRD requires (the CVO's own apply path supplies one on a real
  cluster; the render splices the same empty spec the
  platform-objects layer's ClusterOperator carries), and the
  ClusterVersion status write must satisfy the real CRD's required
  fields (desired, availableUpdates, observedGeneration,
  versionHash) once a status is written at all — discovered live,
  the first proof run failed on both. The operand Deployment the
  operator self-applies sets `runAsNonRoot` without a UID and the
  image has no USER directive, so on a real cluster the platform's
  SCC admission (the `openshift.io/required-scc: restricted-v2`
  annotation's target) must inject one — without it the kubelet
  refuses the container ("runAsNonRoot and image will run as root",
  observed live). The proof's consumer points the scc-admission
  layer's watchedNamespaces at the operand namespace when it creates
  the cluster, the same arrangement the Compliance Operator proof
  uses for its scanner pods; the operator Deployment itself carries
  an explicit runAsUser and needs nothing. The Deployment's
  `priorityClassName: system-cluster-critical` is a kube-apiserver
  built-in kind serves; the node selectors match the node-labels
  layer's `node-role.kubernetes.io/master: ""` label, and the
  Infrastructure status the config-openshift layer writes
  (controlPlaneTopology HighlyAvailable) keeps the operand on the
  master role label rather than clearing its selector.
- **The annotation contract the proof asserts** — a Service
  annotated `service.beta.openshift.io/serving-cert-secret-name`
  yields the named Secret with `tls.crt`/`tls.key` whose SANs are
  exactly `<service>.<namespace>.svc` and
  `<service>.<namespace>.svc.cluster.local` (the operand's
  `certSubjectsForService`, dnsSuffix `cluster.local`), and whose
  certificate cryptographically chains to the CA published in the
  `openshift-service-ca/signing-cabundle` ConfigMap's `ca-bundle.crt`
  key — verified as a chain, not as mere existence. A ConfigMap
  annotated `service.beta.openshift.io/inject-cabundle: "true"`
  gets the `service-ca.crt` key injected with the same bundle.
- **CA rotation stays untested** — the probe proves the initial
  signing path only. Rotation (the 13-month automated rotation, the
  intermediate CA bridge) is a fidelity gap recorded here, not
  something the probe claims.

### The CVO-less probe (increment 1)

The verdict the increment exists to produce: **the real
service-ca-operator runs CVO-less and serves the annotation
contract.** No fallback signer is needed. The probe lives in
`internal/verify/serviceca` — a deployment proof in the compliance
proof's shape (own field manager, unreachable from the create path,
enforced by an import-boundary test; one consumer, the tagged
integration test `TestServiceCACVOLessProof`). Every apply is an
idempotent server-side apply under the proof's own field manager and
the CRD is created only when absent, so the operator half re-applies
cleanly; the contract half proves in a fixture namespace it creates
itself and refuses to run where that name is already taken (the
review round replaced increment 1's delete-first reset — see the
review-round record below). The committed content: the 13
upstream source manifests verbatim (per-file SHA-256 pinned in
`SourceDigests`), the deterministic render's output committed beside
them (a test proves rendering the sources reproduces it
byte-identically), and the servicecas CRD from the same openshift/api
commit the repo already pins (digest-pinned).

The pins, as landed:

- repo `github.com/openshift/service-ca-operator`, commit
  `1c5d0ed7b268f2b091446dc0b7312f281354dd60` (release-4.22, probed
  2026-12-04);
- image
  `quay.io/openshift/origin-service-ca-operator@sha256:55908dffa0fd4194486f5c2415830e67e1d120cb265d0ebc8f971135e161c487`
  (the 4.22 tag's linux/amd64 platform manifest; the tag's manifest
  list is
  `sha256:01de9dfd326156e3a311012ee12ceb4f62ffc8986bb6e36362e727528784e8d6`,
  re-probed 2026-12-04 and carrying linux/amd64 only);
- payload version `4.22.0` — the version string the proof's
  ClusterVersion status and FeatureGate status entry share.

The render set (upstream filename order, the CVO's own): the operand
namespace and its two NetworkPolicies, the operator namespace and its
two, the cluster-admin ClusterRoleBinding, the metrics Service, the
operator-config ConfigMap, the ServiceCA CR, the operator
ServiceAccount, the operator Deployment, the ClusterOperator.
Excluded: `image-references` (replaced by digest pinning),
`05_deploy-ibm-cloud-managed.yaml` (another platform's variant), and
the three `0000_90_*` cluster-monitoring manifests (metrics-scraping
plumbing, not the signing contract). The render's two rewrites, both
refused rather than silently adapted when their anchors move: the
Deployment's exactly-two floating image refs → the platform digest,
and the ClusterOperator's spec-less status block → `spec: {}` (the
real CRD requires a spec; first live run failed on it).

The beyond-manifests requirements, each discovered by reading the
pinned source first and then confirmed live (two of them as real
first-run failures, the rest as passing behavior):

1. the `servicecas.operator.openshift.io` CRD (applied in-probe from
   the pinned openshift/api bytes — the choice for this increment;
   the layer increment moves it into CRDSources per the Route-CRD
   precedent and updates every "19 CRDs" reference);
2. ClusterVersion `version` status and FeatureGate `cluster` with a
   status entry for the same version — the library-go
   FeatureGateAccess the operator's startup blocks on returns
   empty-handed when either is missing, and the operator exits after
   one minute with "timed out waiting for FeatureGate detection";
   the FeatureGate entry registers ShortCertRotation and
   ConfigurablePKI as disabled (their Default-featureSet state, and
   the accessor's Enabled panics on unregistered names). The
   ClusterVersion status write must carry the CRD's full required
   set (desired, availableUpdates, observedGeneration, versionHash)
   — the first live run failed on the required fields;
3. the `openshift-config-managed` namespace (the resource-sync
   destination the operator publishes the CA bundle copy into,
   `openshift-config-managed/service-ca`) and `openshift-config`
   (watched; the operator tolerates its absence, but any real
   cluster has it);
4. SCC-admission UID injection over the operand namespace: the
   operand Deployment self-applied by the operator sets
   runAsNonRoot with no UID and the image runs as root, so the
   kubelet refuses the container without an injected UID — the
   proof's consumer points the scc-admission layer's
   watchedNamespaces at `openshift-service-ca` at cluster-create
   time, the compliance proof's own arrangement for its scanner
   pods.

What the probe observed live (Docker Desktop 28.1.1, aarch64 host,
kind node v1.36.4 arm64, 2026-12-04, full-profile cluster, all eight
layers including the monitoring proof): the operator Deployment
Ready ~8 s after apply — a 168 MB linux/amd64 image pulled and
started under qemu emulation — the operand Deployment the
operator self-applied from bindata Ready ~1 s later, ClusterOperator
`service-ca` reporting `Available=True Degraded=False Upgradeable=True`
(Progressing True at first read, False within a minute — the status
controller's own settle), the CA published as
`CN=openshift-service-serving-signer@1796388498` valid to
2029-02-01 (the 26-month/790-day lifetime the pinned source
computes) in `openshift-service-ca/signing-cabundle`, and both
contract halves proven within one poll interval: the annotated
Service's secret minted with tls.crt = leaf plus issuing CA (the
issuer's chain-writing, read from source and mirrored in the
contract tests), SANs exactly `proof.service-ca-proof.svc` and
`proof.service-ca-proof.svc.cluster.local`, x509 verification against
the published CA, the private key pairing with the leaf; the
annotated ConfigMap's `service-ca.crt` injected as the same
certificate set as the published bundle and verifying the minted
leaf. The whole test — cluster create, eight layers, operator,
operand, contract — 141.9 s. The integrated run log is the evidence
(`go test -tags integration -run TestServiceCACVOLessProof`).

The guards, proven to bite via working-tree mutations (three, each
restored, tree verified clean after): weakening the render's
exactly-two-refs check fails the changed-upstream-refs refusal test;
forcing the contract's cert-set comparison true fails the
foreign-chain refusal test; loosening the digest-ref pattern fails
four tests (the pin-shape, the undigested-pin refusal, the
tagged-asset refusal, and the byte-identity render). The hermetic
suite passes fresh (`-count=1`), `go vet` is clean plain and with
the integration tag, golangci-lint reports 0 issues repo-wide, and
the new package passes under `-race`. (An increment-1 note here
claimed `go test -overlay` was silently ignored by this Go install;
that was wrong — go1.27.4 darwin/arm64 honors the flag, re-proved
both by the verification pass and by the review round's mutations
below. Why the first overlay attempt appeared inert is unknown; the
working-tree mutation evidence was and remains valid.)

Fidelity limits, recorded: CA rotation (the 13-month automated
rotation, the intermediate-CA bridge, the stale-bundle client path
the issuer's chain-writing exists for) is untested; the
ClusterVersion/FeatureGate status the probe writes is synthetic
(it mirrors the CVO's shape, not its content); the operator's
metrics ServiceMonitor path is not applied; and the proof's cluster
carries the scc-admission layer watching the operand namespace,
which a default-created cluster does not — the layer increment must
decide whether that watching becomes part of the layer's default or
stays the consumer's setting.

Scope held: the probe package, its committed manifests, the tagged
integration test, this record, and the §7 checkbox — no layer,
registry, profile, example, or tooling changes, no signer code.

### The review round (increment 1)

The verification pass approved with four non-blocking record-accuracy
findings (all folded into this round: the overlay-method correction
above, the stale serviceca.go comment claiming fake-apiserver unit
tests — the struct it documented is now gone, the deferred-task
checklist now written into §7's increment 2, and the test-count
hygiene). The review requested changes: one P1 on the contract
checks, one simplicity gate. Both landed within the same scope.

**The P1: the leaf as its own CA.** The review reproduced a real hole
in both contract checks: the serving leaf itself — its real key, no
appended chain — offered as the published and injected bundle passed
both. Go's x509 verification accepts a one-certificate path when the
certificate sits in the trust pool (a pool cert is an anchor; no
signature is checked), so the leaf's presence in the bundle was
effectively self-anchoring. The fix is one helper both checks share
(`verifyServingPath`): the bundle must not carry the serving
certificate at all, the x509 path verification must succeed, and the
verified chain must end at a CA in the bundle that is distinct from
the leaf — `IsCA` and `BasicConstraintsValid`, which library-go's CA
template sets on the signer the operand mints (read at the pinned
commit, `pkg/operator/rotate.go` → `crypto.MakeSelfSignedCAConfigForSubject`
→ the CA template), so the genuine bundle pays nothing for the
requirement. The failing fixture is a committed regression test for
both halves, and the wrong-CA test now drives a leaf-only tls.crt so
its refusal must come from x509 signature verification rather than
the earlier cert-set comparison. The key-pairing check is
`tls.X509KeyPair` — the standard library pairs tls.key with tls.crt's
first certificate in every key form the operand writes — replacing
the package's own key parsing, which no requirement needed.

**The simplicity gate.** The budgets struct and the prove wrapper it
fed had no caller the package constants could not serve directly:
gone, with the stale comment about fake-apiserver unit tests. The
contract half no longer deletes-then-polls an arbitrary existing
namespace: it creates the fixed fixture namespace and fails if the
name is taken. The proof's consumer owns a disposable cluster, so an
existing `service-ca-proof` namespace is state this run did not
create — deleting it was destructive without ownership, and proving
into it could satisfy the contract waits with a stale secret. The
applies stay idempotent server-side applies under the proof's field
manager and the CRD is still created only when absent, so the
operator half re-applies cleanly; a same-cluster re-run now fails
fast at the namespace create instead of silently resetting it (the
verification pass's double-Probe re-runnability observation was made
against the old delete-first shape and is superseded). The asset
decodes once for validation and apply. The image validator enforces
the pinned wiring instead of sampling it: exactly one container, no
init containers, and both image paths — the container image and
exactly one CONTROLLER_IMAGE env — equal to the package's pin
(equality subsumes the digest shape, which a test pins on the
constant itself). The committed integration test now asserts the
full-profile Verify baseline on the created cluster before the proof
runs, so the proof is never what makes the cluster's own checks
pass.

Guard mutations under `go test -overlay` (the method this Go install
honors, per the correction above): a weakened `verifyServingPath` —
plain Verify, no distinct-CA requirement, no leaf-in-bundle refusal —
fails both leaf-as-own-CA regression tests while the wrong-CA test
still passes, proving that test's refusal comes from x509 signature
verification; deleting the validator's container-count check fails
the two-containers refusal; dropping the CONTROLLER_IMAGE count fails
the doubled-entry refusal. The hermetic suite after the round: 24
tests in the package, fresh `-count=1`; the repo suite green; `go
vet` clean plain and with the integration tag; golangci-lint 0
issues repo-wide; `-race` clean on the package.

Live re-run after the round (same host and method as increment 1,
2026-12-04, full profile, scc-admission watching the operand
namespace): the pre-probe verify baseline passes with every
registered layer's check run — the test asserts presence, not just
the absence of failures; the operator Ready ~9 s after apply, the
operand ~1 s later, ClusterOperator `Available=True
Degraded=False` (`Progressing=False` already settled at the first
read this run), the CA published as
`CN=openshift-service-serving-signer@1796392325` valid to
2029-02-01, and both contract halves verified under the strengthened
checks — the genuine signer CA satisfies the distinct-CA requirement,
as the source read said it would. 171.2 s including the cluster
create and the verify baseline; the run's cluster deleted in
cleanup, no leftover containers.

### The layer (increment 2)

The layer the probe's verdict bought: **the service-ca layer** —
`internal/layers/serviceca`, layer name `service-ca`, registered after
scc-admission and before route-shim. The probe's machinery moved into
it rather than being forked: the 13 committed source manifests, the
deterministic render and its byte-identity pin, the pins
(`OperatorCommit`, `OperatorImage`, `OperatorImageListDigest`,
`PayloadVersion`, `SourceDigests`), the CVO-less preconditions, and
the contract checks all relocated from `internal/verify/serviceca`,
and the proof package itself is gone — its subject became a layer, and
keeping both would have been two installers of one operator. With it
went the import-boundary test: a layer is shipped code by design, and
the boundary it enforced (a deployment proof must not ship in the
binary) has no subject left. The tagged integration test was rewritten
as `TestServiceCALayer`: a default full-profile create — no layer
settings, the exact path a consumer's `create --profile full` takes —
then every check passes with every registered layer's check asserted
present (`requireAllPassAndLayerChecks`, the review round's P3), and
the operator's own conditions read directly for the record.

What Apply does, all under the layer's own field manager: preflight
(config.openshift.io served, a master-labeled node, the servicecas CRD
Established — the fast refusals naming the missing platform layer),
the CVO-less preconditions (the FeatureGate/ClusterVersion status pair
and the two namespaces, exactly the probe's), the validated rendered
asset, the ClusterOperator status through the subresource, the two
rollout waits, and the ClusterOperator health wait. What Verify does:
the read-only gates (both Deployments Available with their rollout
complete and at least one available replica each, on exactly the
pinned image — a drifted reference, an incomplete rollout, or a
Deployment scaled to zero is refused, not probed; the ClusterOperator
verdict; the published CA bundle parsed and required to be an in-window
CA), the cluster-instance binding, and the live contract proof in a
fixture namespace the check creates (token-named, labeled), proves
both annotation halves in, and removes — with an age-gated leftover
sweep for runs interrupted before their cleanup (the route-shim probe
pattern, at namespace granularity: label plus token-derived reserved
name plus age gate, deletes UID-preconditioned), and a cleanup failure
an error, never a PASS.

**The scc-admission decision, settled: the watching became the
layer's default.** `scc-admission`'s default `watchedNamespaces` is
now `[scc-probe, openshift-service-ca]` — the neutral probe namespace
plus the service-ca layer's operand namespace. The plan's question was
"becomes the layer's default or stays the consumer's setting", and
"stays the consumer's setting" is not viable: the full profile must
converge with no consumer configuration, and the operand pod cannot
run without a UID injected at admission. The one alternative that
would have kept the default neutral — the layer pinning `runAsUser`
onto the operand Deployment itself under its own field manager — is
dead on arrival against this operator: read at the pinned commit, its
`ApplyDeploymentWithForce` (library-go `resourceapply`, the operand
Deployment's only writer) replaces the whole spec with the bindata
shape on every write it makes (`toWrite.Spec = *required.Spec.DeepCopy()`,
`pkg/operator/sync_common.go`), and a generation mismatch triggers
exactly that write — so a layer-owned `runAsUser` would survive one
operator sync at most and then be reverted, leaving the operand down
and the layer's own rollout wait a lie. Admission-time mutation is the
only injection the operator cannot fight (it never re-writes pods),
which is the webhook. The coupling the default accepts is one name,
documented in both layers' docs: `openshift-service-ca` is a platform
operand namespace that exists on every real cluster and is
SCC-covered there — not a consumer's namespace, the shape the
route-shim and scc-admission neutral-default rounds removed. The
override trap is real and documented the same places: an override
replaces the whole list, so a consumer setting `watchedNamespaces`
must keep `openshift-service-ca` in it wherever this layer is applied
(the compliance proof's integration test now sets the union; the
layer's operand rollout failure names the cause and the fix). The
scc-admission probe runs in the operand namespace under its
default-deny-all NetworkPolicy without trouble — the probe pod needs
no networking to reach Running.

**The review and security rounds' carried items, landed.** The P2:
the ClusterOperator wait — now the layer's health check, in both Apply
and Verify — requires Available=True *and* Degraded=False explicitly;
an absent or Unknown Degraded is a failure naming "the operator's
status controller has not written its full verdict", unit-tested at
the table level (absent, Unknown, True, and the Available variants)
and as a Verify-level regression (both cases FAIL with the probe
skipped). The security round's contract tightenings: a CA certificate
offered as the serving leaf is refused by name (not trusted because it
verifies), and SANs beyond the DNS names — IP, email, URI — are
refused rather than trusted on the one dimension the check constrains;
both carry committed regression tests. The admin-only boundary is the
package doc's and README's standing statement: the operator's
cluster-admin ClusterRoleBinding is upstream's own, the operand mounts
the cluster's signing key with cluster-wide Secret read/write, and
neither the upstream all-egress NetworkPolicies nor the SCC shim's UID
injection is tenant isolation. Persistent Verify and the mutating
install are separate by construction now: Verify's only mutation is
the transient fixture namespace, removed within the check, while the
install is the create path's Apply. The integration test's pre-delete
is gone (the P3 security note): the random prefix makes a collision
fail the create loudly instead of being deleted around.

**The carried checklist, closed.** The servicecas CRD moved into
`CRDSources` per the Route-CRD precedent (a separate commit:
`operator/v1/zz_generated.crd-manifests/0000_50_service-ca_02_servicecas.crd.yaml`,
the generated pin file's new entry `d5c09f53…` verified byte-identical
to the probe's committed copy before the move, every "19 CRDs"
current-state reference updated — layer docs, cache comments, the pin
test's count, check-pins' inventory name and fixtures, the cincinnati
and integration tests, README, this plan's standing records; historical
records keep the counts they observed). The check-pins inventory gained
the "service-ca operator (layer)" entry with a wired checker: the
pinned commit's 13 manifests re-hashed against `SourceDigests` (the
bump-without-refetch mistake), the same files at the `release-4.22`
branch head (staleness — a bump inside the cycle would pick it up),
and both quay digests under the 4.22 tag re-read through the registry
API (same-tag re-publish), each refusal path pinned by fixture tests
and the live tag's manifest list recorded as testdata. README and
docs/maintenance.md carry the pins table row, the layer table's ninth
row, the scc-admission scope row, and the bump procedure.

**The fidelity limits, revisited.** The synthetic
FeatureGate/ClusterVersion status stays, now as the layer's documented
behavior rather than the probe's trick: without a CVO nothing else
writes them, and the layer's synthetic content is the honest statement
(the desired version and payload image are the layer's own pins). The
three `0000_90_*` cluster-monitoring manifests stay excluded, with the
reason sharpened: they are selected by the real cluster-monitoring
stack's labels, which this substrate does not run, so applying them
would create dangling objects; the StackRox charts' ServiceMonitor TLS
scrape path therefore splits exactly as the plan's scope note demanded
— the CA-bundle injection its `caFile` assumes is what this layer
proves live (the inject-cabundle contract half), while the scrape
itself, which assumes the platform's cluster-monitoring client certs
this substrate does not mint, is recorded as unproven for increment
3's example run to confirm against. CA rotation stays untested (the
initial signing path is what the check proves).

Live evidence (Docker Desktop 28.1.1, aarch64 host, kind node v1.36.4
arm64, 2026-12-04, default full profile, no layer settings):
`TestServiceCALayer` PASS in 209.0 s — all nine layers applied (the
service-ca layer between scc-admission and route-shim), the operator
Ready ~8 s after apply, the operand ~1 s later, the ClusterOperator
reporting `Available=True Degraded=False` (`Progressing=True` at the
first read, `False` when the test read it for the record), every layer
check PASS with `layer:service-ca` asserted present — the read-only
gates plus the live contract proof in the removed fixture namespace —
and the CRD cache staging 20 entries. The compliance proof's
integration test, whose watchedNamespaces override now carries the
union, re-ran PASS in 229.8 s on the same default full profile with
the service-ca layer in it (ocp4-cis: 28 PASS, 8 FAIL results). Both
runs' clusters deleted in cleanup. Hermetic suite green
(`make test`), golangci-lint 0 issues repo-wide, `go vet` clean plain
and with the integration tag, the new package clean under `-race`.

Scope held: the layer package and its moved machinery, the
scc-admission default and its tests, the compliance test's override,
the rewritten integration test, the check-pins entry and checker, the
CRD-table move, README/maintenance/this record, and the §7 checkbox —
no example, profile, or consumer-action changes (increment 3 flips the
example's pin).

**The verify round's test-expectation fixes.** The increment's own
work verified clean; the tagged suite was red exactly where the
increment's report had flagged un-run risk — the full-profile tests
still pinned the eight-layer count and the singular `scc-probe`
default. All four regressions were test code; the layer and every
product path needed nothing. The multicluster records no longer pin a
count: both assertions compare the record's layers with the builtin
registry's names resolved through the same profile path create uses,
so a missing or extra layer is named, not miscounted — the
deliberate-extension pin stays where it already was, builtin_test.go's
registration-order test. The scc-admission test pins the two-name
default (`scc-probe` plus `openshift-service-ca`) beside the other
names it reads independently of the layer, and the drifted-scope
failure expects the default list the layer actually names. Live
(Docker Desktop 28.1.1, aarch64 host, 2026-12-04):
TestCreateDefaultCountFullProfileAndVerify PASS 197.4 s — the
default-count (one) full-profile cluster, nine layers — and
TestCreateWithSCCAdmissionLayer PASS 60.6 s;
TestCreateCountThreeConcurrent was not re-run, its layers assertion
being the same helper as the confirmed one, per the verify round's
instruction. Hermetic suite green (`make test`), `go vet` clean plain
and with the integration tag, golangci-lint 0 issues.

### The security round (increment 2, the repin onto the TLS-fixed
### image)

The security review blocked increment 2 on one P1: the deployed
image digest (`sha256:55908dff…`, built 2026-06-29) contains Go
1.25.9, an affected release of GO-2026-6090 / CVE-2026-56862 — a
malicious TLS client keeps sending post-handshake KeyUpdate messages
to force indefinite key-derivation work (server CPU exhaustion;
fixed in go1.25.13 and go1.26.6) — and the operator's metrics
listener is exactly such a server, reached by the reviewer without
credentials: a pod in the default namespace negotiated TLS 1.3 with
both service-ca pod IPs on 8443 and the operator metrics Service on
443, the any-source TCP/8443 ingress rules in both upstream
NetworkPolicies being the open door.

**The remedy, per the security round's own preference order: a
digest-pinned real service-ca image verified to contain the fix.**
The search, live 2026-12-04: the 4.22.22 OCP payload's ART component
(`ocp-v4.0-art-dev@sha256:54047c5b…`, commit `4ece8310…`) is not
anonymously pullable — quay answers UNAUTHORIZED, re-verified this
round with crane and skopeo — so it cannot be the pin of a hermetic
build. The origin 4.22 tag was re-published 2026-12-04 with its
digest unchanged (the same June 29 build; the same-tag digest check
would have flagged a change, there was none), so the 4.22 line has
no fixed public image. The 5.2 tag does: re-published 2026-12-03
from commit `65de774e…` (the head of release-5.2, release-5.1, and
main at probe time), built `2026-12-03T21:11:43Z` on the "OpenShift
Base RHEL10" base (CentOS Stream 10, build-date 20261130, buildah
1.39.7, origin CI build `ci-op-twj87yyg/service-ca-operator-amd64`),
carrying `go1.26.10 (Red Hat 1.26.10-1.el9_8,
X:strictfipsruntime)` — past the go1.26.6 fix. The repin moved BOTH
pins to that commit: the manifests to `65de774e` (release-5.2) and
the image to the 5.2 tag's linux/amd64 platform manifest
(`sha256:9606cda7…`; the tag's list `sha256:1bcd58b3…` recorded for
provenance, the check-pins fixture re-recorded from the registry and
asserted to hash to it), `PayloadVersion` to `5.2.0`. The pairing
the record carried as its provenance limit — "the 4.22-era
convention", tag-era but not commit-mapped — tightened with it: the
image's own build labels name vcs-ref `65de774e…`, the same commit
the manifests are pinned at. Still not a cryptographic binding; the
staleness check now tracks the release-5.2 branch.

**The scan of the actual executable, recorded as the supply-chain
P2 demands on every repin** (the standing procedure is now in
docs/maintenance.md): the binary reports
`mod github.com/openshift/service-ca-operator
v0.0.0-20261126130223-65de774e51f5+dirty`, `go1.26.10`, x/net
`v0.63.0`, k8s.io/apiserver `v0.37.2`. Binary-mode govulncheck:
GO-2026-6090 clean; CVE-2026-33814 (the x/net http2 transport
infinite loop on a zero SETTINGS_MAX_FRAME_SIZE, fixed in x/net
v0.53.0) clean at v0.63.0 — the June image carried v0.47.0 without
it, the security round's supply-chain note, an HTTP/2 *client* issue
for which no untrusted peer on the stock configuration was
established. Four findings remain, each recorded with its
reachability reasoning rather than waived: GO-2026-6859
(CVE-2026-97054, an HTTP/1 server crash racing MaxBytesReader's
"Connection: close" against a handler header write) needs a handler
that limits request bodies with MaxBytesReader/MaxBytesHandler and
reads the body concurrently with writing the response header — the
operator's 8443 server serves metrics and healthz through
k8s.io/component-base and uses neither; GO-2026-6975
(CVE-2026-128086, memory allocation amplification in otel's W3C
baggage parsing — `baggage.Parse`/`propagation.Baggage.Extract`) is
reachable only through a baggage propagator extracting headers on
served requests, and no such propagator is wired — the operator's
own code (the 46 Go files outside vendor/ and test/ at the pinned
commit, each checked) references no
otel at all; GO-2026-6974 (CVE-2026-128085, the otel trace SDK's
AttributeValueLengthLimit bypass via U+FFFD runes — the
`autoTracer.Start` and autoSpan attribute paths) is reachable only
through code recording attributes on spans under an otel
TracerProvider, and the operator wires no TracerProvider and creates
no spans — otel reaches the binary only through vendored
k8s.io/component-base; GO-2026-6505 (otlptrace
exporter config logging may leak endpoint URLs) needs an exporter
the operator does not configure. The binary-mode caveat stands
beside them: a stripped-binary scan cannot prove symbol-level
reachability the way a source scan can, which is why the reasoning
is recorded with the scan and re-done at every repin.

**What the new commit changed, read at `65de774e` before anything
landed.** Thirty-four commits sit between the old and new pins. The
manifest deltas are two lines: `03_cm.yaml` gains
`config.openshift.io/inject-tls: "true"` (the platform apiserver's
centralized-TLS injection into the operator-config ConfigMap on a
real cluster; CVO-less nobody injects, the ServiceCA CR's
observedConfig stays empty, and the operand's controller-config
keeps its defaults — `sync_common.go` sets only fields actually
observed) and `05_deploy.yaml` gains
`--terminate-on-files=/var/run/configmaps/config/operator-config.yaml`
(a restart trigger when the ConfigMap changes, inert unless it
does). The operand's bindata Deployment is unchanged where the
layer depends on it: `required-scc: restricted-v2`, `runAsNonRoot`
without a UID, the master node selector — the scc-admission default
and its tests carry over untouched. Upstream's manifest set gained
`02_crd.yaml` (the servicecas CRD, byte-identical to the
openshift-api-crds layer's copy from openshift/api `54a3998d` —
verified before the move, so the single-owner split carries no
schema drift today); it stays excluded from the render set, the
exclusion reason now recorded with the render-set decision above.
One new CVO-less precondition: the config observer the 5.2 line
added queries `TLSGroupPreferences` through library-go's
`featureGate.Enabled`, which panics on a name the FeatureGate
status entry does not register — the layer's entry now registers it
disabled alongside ShortCertRotation and ConfigurablePKI (all three
at their Default-featureSet state, read from the pinned commit's
vendored openshift/api: enable sets are DevPreview/TechPreview only,
ShortCertRotation none), pinned by a unit test whose guard mutation
(the gate dropped from the entry) fails it naming the panic
mechanic. The APIServer object the observer reads is tolerated
absent (`observe_tlssecurityprofile.go` warns and proceeds with an
empty spec), and the `apiservers.config.openshift.io` CRD is already
in the openshift-api-crds table. The ClusterOperator gained an
`EvaluationConditionsDetected=Unknown` condition (NoData) alongside
the verdict conditions — the health criterion is unchanged and the
live run reports all of them for the record.

**The cleanup P2, fixed with its regression.**
`deleteNamespaceAndWait` gave the fixture cleanup a fresh timeout
but inherited the caller's cancellation — a caller canceling after
the namespace create succeeded stranded the namespace until some
later run's age-gated sweep. The cleanup now runs under
`context.WithoutCancel(ctx)` with its own cleanupTimeout deadline:
detached from the caller's cancellation, still bounded, still
UID-preconditioned. The regression test cancels the caller exactly
between the fixture namespace's create and the next request (a hook
on the fake's Service-create path) and requires the cleanup to
still delete; under the reverted code it fails three ways — the
error names the cleanup failure, the namespace stays, the delete
never happened.

**The CVE-2026-92828 documentation** (the supply-chain P2's other
half): the deliberate upstream cluster-admin grant is now recorded
as the condition that CVE (OCPBUGS-111304, Important, assigned)
tracks — in the layer's package doc and the README layer-table row —
with the standing instruction that both service-ca namespaces stay
reserved for managed components.

The check-pins P3s taken in the same pass: the service-ca checker
compares pinned and branch bytes in the same iteration without
retaining two maps (the early unknown on any failed fetch preserved
— an incomplete comparison still never classifies), and the
`serviceCAManifestURL` comment no longer claims a validation the
plain concatenation never performed. The verify and review rounds'
doc corrections landed here: the verify-round record above now says
one full-profile cluster (the count default; the CLI action's
count-input default of 2 is a different knob), the README sample
config carries the two-name watchedNamespaces default (an override
replaces the whole list — without `openshift-service-ca` in it the
full profile cannot converge), the README platform section states
the amd64 emulation prerequisite, the README performance table
labels its pre-service-ca rows as eight-layer-era measurements, and
this file's trailing blank line is gone (`git diff --check` clean).

Live evidence (Docker Desktop 28.1.1, aarch64 host, kind node
v1.36.4 arm64, 2026-12-04, daemon checked idle — 0 containers, 0
clusters — before and after, the leftover container from a prior
node's crashed run removed as housekeeping): `TestServiceCALayer`
PASS in 195.6 s — the default full-profile create, all nine layers,
the pinned digest `9606cda7…` in the applied asset, the
preconditions applied at payloadVersion 5.2.0, the operator
Deployment Ready ~8 s after apply, the operand ~2 s later, the
ClusterOperator reporting `Available=True Degraded=False
Upgradeable=True` (`Progressing=True` at the apply-time read,
settled `False` five seconds later, the new
`EvaluationConditionsDetected=Unknown (NoData)` beside them), and
every check PASS with `layer:service-ca` present — the read-only
gates plus the live annotation-contract proof. The operator pod
restarts exactly once, ~80 s after its first start — upstream
design, not a crash: the operator bootstraps with self-signed
certs, the operand mints its serving-cert secret ~2 s in, the
kubelet projects it ~1 min later, and library-go's serving-cert
watcher exits 0 onto the platform-signed cert (the verify round
read the trigger from the pod log: "Restart triggered because of
file /var/run/secrets/serving-cert/tls.crt was created"). One-time,
self-healed, and not the `--terminate-on-files` path above — a
future `restarts=1` read is this restart, not a crash loop. A
second live proof
through the CLI path: `create --count 1` (full profile) 175.9 s,
`verify` 26.5 s with all checks passed, `delete` ~1.5 s, no
leftover containers or clusters. Hermetic suite green (`make test`,
40 packages), `go vet` clean plain and with the integration tag,
golangci-lint 0 issues repo-wide, `-race` clean on the changed
packages (serviceca, check-pins), `make check-pins` exit 0 with the
service-ca entry current (the pinned commit's 13 manifests hash to
the pin table, release-5.2 serves byte-identical manifests, the 5.2
tag resolves to both pinned digests). Guard mutations under
`go test -overlay`, each proven to bite alone at exactly its own
test: the TLSGroupPreferences registration dropped fails
TestFeatureGateStatusRegistersEveryQueriedGate; the WithoutCancel
reverted fails TestVerifyCleansUpWhenTheCallerCancelsAfterTheCreate
three ways; the OperatorImage mutated fails
TestRenderReproducesCommittedAsset (the standing render guard,
re-proven after the repin). One method note for whoever runs
mutations next: the overlay JSON needs the `{"Replace": {…}}`
envelope and absolute path keys — a flat top-level map is silently
ignored, with relative or absolute keys, which is the shape of
every inert-overlay surprise this repo has recorded.

Scope held: the layer's pins, its two changed sources and re-rendered
asset, the FeatureGate registration and its test, the cleanup
detachment and its regression, the check-pins checker's comparison
shape and re-recorded fixture, the package/README/maintenance/this
record, and the doc corrections above — no boundary NetworkPolicy
rendered (the preferred remedy made it unnecessary), no example,
profile, or consumer-action changes (increment 3 stays: the
StackRox pin flip and its live run).

**The review round on the repin, landed.** Its P1: Verify's
deployment check took an Available condition plus the pinned spec
reference as proof that the pinned image serves — mid-rollout both
hold while the old image's replica is the available one, and the
reviewer's fake-API overlay proved Verify PASSed and probed exactly
that shape (generation observed, 2 replicas, 1 updated, 1
available). `checkDeployment` now requires the completed rollout
besides the pin, reusing `kube.DeploymentRolledOut` — the same
condition Apply's rollout waits enforce — with the Available check
kept beside it. That Available check was then believed to refuse a
scale-to-zero rollout; the review round after this one disproved the
belief on the live kind node (a zero-replica Deployment reports
Available=True, `MinimumReplicasAvailable`, because zero available
satisfies zero desired) and its record below carries the
available-replica gate that closed it. The regression
(`TestVerifyFailsWhileAnOldReplicaIsStillAvailable`) seeds exactly
the reviewer's shape and requires FAIL, the probe unrun, no fixture
namespace; under the reverted code through `go test -overlay` it is
the package's only failing test. The P2s/P3s in the same pass: the
scan record above separates GO-2026-6974 (the otel trace SDK's
AttributeValueLengthLimit bypass — reachable only through span
creation under a TracerProvider) from GO-2026-6975 (the W3C
baggage-parsing amplification — reachable only through a baggage
propagator), grounded by reading the pinned commit's own Go files
outside vendor/ and test/ (46, each
checked): none references otel or component-base/tracing, so otel
reaches the binary only through vendored k8s.io/component-base; the
one-time serving-cert restart is recorded in the live-evidence
paragraph above; the README's performance section says re-measure,
not interpolate, where it pointed at eight-layer-era counts;
pins.go's provenance comment says platform-manifest digest where it
said manifest-list; and the maintenance procedure records
`OperatorBranch` on release-line crossings, with the check-pins
fixture path now derived from `OperatorImageTag` (the hardcoded
`service-ca-5.2-…` filename is gone). Live re-run of the check the
P1 gates (Docker Desktop 28.1.1, aarch64, daemon idle 0/0 before
and after): `TestServiceCALayer` PASS in 199.3 s — nine layers, the
pinned digest and commit in the applied asset, operator running ~8 s
after apply, operand ~1 s later, ClusterOperator
`Available=True Degraded=False` with `Progressing` settled False,
and the `layer:service-ca` check PASS through the verify path that
now carries the rollout gate. Hermetic suite green (`make test`, 40
packages), vet clean plain and with the integration tag,
golangci-lint 0 issues, `-race` clean on serviceca and check-pins,
`make check-pins` exit 0 with the service-ca entry current.

**The scale-to-zero review round, landed.** Its P1: the rollout gate
above still PASSed a pinned operator Deployment scaled to zero. The
reviewer proved it on the repository's own pinned kind node
(Kubernetes v1.36.4): a real zero-replica Deployment reports both a
completed rollout and `Available=True` (`MinimumReplicasAvailable`),
because zero available satisfies zero desired, and fed to Verify that
status returned nil and ran the annotation probe — the Available
condition is a liar at zero, exactly the shape the round before
believed it refused. The shared rollout helper is unchanged — a
rollout to zero is valid Kubernetes and other consumers of
`kube.DeploymentRolledOut` may legitimately wait one out — but it is
not a healthy service-ca. `checkDeployment` now requires
`Status.AvailableReplicas > 0` for each Deployment after the
Available condition and the rollout gate, before the pinned-image
reference is trusted and the probe may run. The new Verify-level
regression (`TestVerifyFailsWhenTheOperatorIsScaledToZero`) seeds
the reviewer's shape — operator at zero, generation observed,
`Available=True` carrying the reason a real cluster writes, operand
otherwise healthy — and requires FAIL with the probe unrun, proven
by the fake apiserver's namespace-POST count (zero). Under the
reverted code through `go test -overlay` (the scratch copy outside
the module tree, per the verify round's method note) the new test is
the package's only failing test, failing on Verify's nil return —
the reviewer's finding reproduced. The P2 in the same pass: the
old-replica regression proves "the probe never ran" the same way
now — by the POST count, not by namespaces left, which a probe that
ran and cleaned up also satisfies — and its comment states the
standing invariant rather than the review history that motivated it.
The summaries that name the gate chain (the package comment,
Verify's doc, the README's layer-table row, and the
What-Verify-does paragraph above) now say "at least one available
replica each" beside the rollout. Live re-run of the check the P1
gates (Docker Desktop, daemon idle 0/0 before and after):
`TestServiceCALayer` PASS in 198.4 s — nine layers, the pinned
digest and commit in the applied asset, operator running ~8 s after
apply, operand ~1 s later, ClusterOperator `Available=True
Degraded=False` with `Progressing` settled False, and the
`layer:service-ca` check PASS through the verify path that now
carries the zero-replica gate — the healthy cluster's
one-available-replica Deployments pass it, so the gate adds no false
positive. Hermetic suite green (`make test`, 40 packages), vet clean
plain and with the integration tag, golangci-lint 0 issues, `-race`
clean on serviceca and check-pins, `make check-pins` exit 0 with the
service-ca entry current.

### Increment 3: the example's pin flipped, and the end-to-end run

**The flip.** Both values writers in examples/stackrox/helm.go now
pin `env.openshift: true`, and `monitoring.openshift.enabled` stayed
true — the decision the increment left to "what the layer actually
proved". The mode's pod-blocking half is exactly the layer's
contract: with the flag on, the charts annotate their Services
(`central`/`central-ocp`/`sensor`/`sensor-proxy`/
`admission-control`, each
`service.beta.openshift.io/serving-cert-secret-name`) and mount the
named secrets, which nothing but a service-ca mints — the 2026-12-03
experiment's sole mode-specific blocker. The scrape half the flag
also turns on is recorded as unsupported, below, not claimed. The
pinned chart (500.0.0) carries the same machinery the live run
exercised (verified against the extracted chart's templates:
`01-central-15-ocp-service.yaml`, the `monitoring-tls`/`ocp-tls`
volume mounts, the `99-*-openshift-monitoring.yaml` ServiceMonitors
with `metrics-client-certs` TLS configs), so the flip applies to what
the example actually deploys. helm_test.go pins both flags true for
both charts (the old assertion pinned the false); both READMEs'
OpenShift-mode sections state the new mode and its limits.

**The end-to-end rerun, by the 2026-12-03 experiment's method** (a
temp copy of the user's `~/scripts/install-stackrox.sh` +
`stackrox-common.sh`, `--set env.openshift=true` and
`--set monitoring.openshift.enabled=true` on both charts,
`--latest`): on a fresh default full-profile cluster (`svcert3-1`,
all nine layers, every check PASS including `layer:service-ca`),
the chart detected OpenShift mode ("OpenShift Cluster: 4"), and:

- **Central rollout complete — the increment's bar.** `deployment
  "central" successfully rolled out` (the script's own rollout
  gate), central 1/1 Running on the multi-arch `--latest` CI images
  (main 5.1.x-783-g911218bbea, central-db 5.1.x-784), central-db
  2/2, config-controller 1/1. The script then ran to completion
  (exit 0, "Deployment complete."): the CRS revoked and regenerated
  through Central's live API over the port-forward, the sensor
  release installed, and the sensor cluster `remote` reports
  HEALTHY in Central (`/v1/clusters`, sensorHealthStatus HEALTHY) —
  the same end state the example's own run proves, in OpenShift
  mode. Central readiness and the sensor's health are workload
  facts; the TLS-scrape verdict is the separate fact below.
- **The service-ca layer minted every annotated secret the mode's
  pods mount.** All five Secrets exist as `kubernetes.io/tls`,
  created at the install minute, each `openssl verify`-clean against
  the published `openshift-service-ca/signing-cabundle` CA, each
  with exactly the operand's SAN shape (`<service>.stackrox.svc`
  and `.svc.cluster.local`), valid to 2028-12-03 (the 26-month
  service-ca lifetime): `central-monitoring-tls`,
  `central-ocp-tls` (the SNI Service the mode adds),
  `sensor-monitoring-tls`, `sensor-proxy-tls`,
  `admission-control-monitoring-tls`. This is the increment's
  causal claim made concrete: without the layer these secrets do
  not exist and the mode's pods never leave ContainerCreating.
- **The ServiceMonitor TLS scrape verdict: unsupported on this
  substrate, reported as such — nothing weakened.** The charts'
  ServiceMonitors and PrometheusRules landed in openshift-monitoring
  (`central-monitor-stackrox`, `sensor-monitor-stackrox`,
  `admission-control-monitor-stackrox`; `central-telemeter-*`,
  `sensor-telemeter-*`). Two independent facts close the scrape:
  the platform client certificates the monitors' `certFile`/
  `keyFile` assume do not exist (`secrets "metrics-client-certs"
  not found` in openshift-monitoring — nothing on this substrate
  mints them), and the monitoring layer's Prometheus instance
  refuses file-referencing TLS configurations at selection, so the
  monitors are created but never scraped — the pinned prometheus
  operator's own log line, verbatim: `skipping servicemonitor … "it
  accesses file system via tls config which Prometheus
  specification prohibits"` for all three chart monitors. Central's
  client-certificate authentication on its metrics endpoint (the
  `SeedMetricsAuthProvider` path that trusts the
  extension-apiserver-authentication client CA) is therefore
  unproven here, exactly as the review and security rounds directed:
  Central rollout and the authenticated scrape are recorded as two
  separate facts, and the scrape is not forced to a pass. The
  serving half the service-ca layer owns — the minted certificates,
  and the CA-bundle injection the `caFile` assumes — is what that
  layer's check proves live on every full-profile cluster.

**The script-side deviations the rerun needed, each a chart or
script property, not a substrate gap** (the same framing the
increment gave the stale image tag and the ~20.5 Gi requests —
the rerun applied the example's shrunk requests so the install
fits the 7.65 Gi daemon):

1. central-db's tag: `fetch_latest_tag`'s `limit=5` window over
   quay.io/stackrox-io/central-db currently holds only 4.11.x/5.0.x
   release-branch and arch-specific tags, so `DBS_TAG` resolved
   empty and central-db's image was `quay.io/stackrox-io/central-db:`
   (InvalidImageName). The temp copy widens that one fetch to
   `limit=100`; the first run's failure (central waiting on a DB
   that could never pull) is the script's, not the substrate's.
2. Expired certificates: the user's `generated-values.yaml` carries
   seven service certificates generated 2025-06-26 with one-year
   lifetimes — all expired 2026-06-26 (central's DB connection
   failed TLS verification against the DB's expired cert; the CA,
   valid to 2030, is fine). The temp values copy drops the seven
   blocks so the fresh install regenerates them, and the central
   release's re-runs set `central.{,db.}serviceTLS.generate=true`
   (the chart expects install-generated certs re-supplied on
   upgrade — that file is what it is for).
3. Env duplication on the current chart: the script's
   `customize.collector.envVars.ROX_METRICS_PORT` and
   `customize.sensor.envVars`/`customize.envVars.ROX_VIRTUAL_MACHINES`
   sets duplicate env entries the chart now hard-codes (the
   compliance container's `ROX_METRICS_PORT`, the sensor
   container's `ROX_VIRTUAL_MACHINES`), and helm's server-side
   apply refuses the release. The temp copy drops the colliding
   sets and uses the chart's own `virtualMachines.enabled` knob.

**The P3s from the passed gates, taken in the same pass** (both
non-blocking): verify.go's scale-to-zero diagnostic is shortened to
name the Deployment and its zero available replicas (the
Kubernetes explanation stays in the comment above it, and the
regression test's substring assertion still bites), and the README
layer-table row now says operators must reserve both service-ca
namespaces for admins and managed components because the manifests
grant the operator cluster-admin and enforce no admin-only
boundary.

Verified: the hermetic suite green (`make test`, 40 packages), `go
vet` clean plain and with the integration tag, golangci-lint 0
issues repo-wide, `-race` clean on the changed packages (stackrox
example, serviceca), and the example's values tests assert both
pins true for both charts. Live (Docker Desktop 28.1.1, aarch64,
daemon idle 0/0 before the run): the create ~2.5 min, all nine
layers, `verify` all checks PASS before and after the StackRox
install (the substrate's own checks green with the OpenShift-mode
workload on top), the script's full run as recorded above, the
cluster deleted in cleanup. Scope held: the example's two values
writers and their tests, the two READMEs' mode sections, the two
P3 wordings, this record, and the §7 checkboxes — no layer,
profile, pin, or workflow changes.

**The 2026-12-08 emergency repin.** Upstream re-published the 5.2
tag and garbage-collected the 2026-12-04 digest: every cold-daemon
pull of `9606cda…` failed "no such manifest" — v0.3.0's full
profile was broken for any daemon without the pinned bytes (every
CI runner), first observed live by the machine-config round's
verify node, whose integration gates failed bounded at the
service-ca rollout before that round's own layer applied. The repin
followed docs/maintenance.md's procedure exactly. New pins, probed
2026-12-08: OperatorCommit `2d72dc1b…` (release-5.2 head; the new
image's vcs-ref labels it the same commit, build date 20261130),
OperatorImage the 5.2 tag's linux/amd64 platform manifest
`75533f05…`, OperatorImageListDigest the tag's list
`ba918862…` — noting for the record that the tag moved twice in
two days (yesterday's probe saw list `5…`/platform `f…`, today's
`ba9188…`/`75533f…`): the 5.2 tag is a floating origin CI
artifact, and a same-tag re-publish remains a standing hazard the
weekly check watches. The three commits between the old and new
pins (OCPBUGS-153180, OCPBUGS-61981, both serving-cert operand
bugfixes — failure-counter reset on secret-name change, stale
error-annotation clearing) touch only controller Go code, tests,
and ARCHITECTURE.md: all 13 committed source manifests are
byte-identical at the new commit (SourceDigests unchanged, no
manifest diff to review), the FeatureGate set the code queries is
unchanged (ShortCertRotation, ConfigurablePKI, TLSGroupPreferences
— the registered three), and PayloadVersion stays 5.2.0 (no
version file moved; origin CI tags carry no git-side version).
The executable re-scan, recorded per the standing supply-chain
procedure: the binary reports `mod
github.com/openshift/service-ca-operator
v0.0.0-20261207200636-2d72dc1b20a9+dirty`, go1.26.10 (Red Hat
1.26.10-1.el9_8, GO-2026-6090 still fixed), x/net v0.63.0
(CVE-2026-33814 still fixed), k8s.io/apiserver v0.37.2. Binary-mode
govulncheck: the same four findings as the recorded scan —
GO-2026-6859, GO-2026-6975, GO-2026-6974, GO-2026-6505 — with the
same reachability reasoning carried over, re-checked against this
diff: the operand changes add no otel wiring, no TracerProvider,
no MaxBytesReader handler, and no otlp exporter, so none of the
four gains a path. The rendered asset regenerated (the header and
both image refs), the render test's byte-identity holds, and the
check-pins testdata re-recorded from the registry (the platform
manifest's size is unchanged at 921 — only the digest moved).

**The 2026-12-10 repin — the fifth same-tag GC in one week, and
the check that caught it before the pull did.** Upstream
re-published the service-ca 5.2 tag and garbage-collected the
2026-12-08 digest: pinned platform `75533f05…` stopped resolving
the same afternoon. The daily (since 2026-12-10) pins-stale check
had flagged the drift roughly an hour before the digest died —
the replacement was probed and recorded while the old pin still
pulled, so this repin started from findings rather than from a
failed gate. First observed live by the hygiene-merge live gate:
both machine-config gates failed at their service-ca layer
(0/1 replicas at the 15-minute bound — the operator image never
pulled), and the dedicated service-ca test hit the package
deadline behind them. New pins, probed 2026-12-10: OperatorCommit
`b7704309…` (release-5.2 head; the new image's vcs-ref labels the
same commit), platform `af43e397…`, list `f51d584a…` (both the 5.2
and 5.2.0 tags serve it). The five upstream commits between the
pins are a vendored library-go PKI API rework plus its adaptations
(PKI registry names, bridge-cert SignatureAlgorithm clearing).
All thirteen render-set sources byte-identical (SourceDigests
unchanged); the feature-gate set the code queries is identical at
both commits (the registered three); PayloadVersion stays 5.2.0.
The executable re-scan, per the standing procedure: the binary
reports `mod github.com/openshift/service-ca-operator
v0.0.0-20261210072631-b7704309af8f+dirty`, go1.26.10 (Red Hat
1.26.10-1.el9_8), x/net v0.63.0, k8s.io/apiserver v0.37.2 —
byte-for-byte the same toolchain and module set as the recorded
scan. Binary-mode govulncheck: the same four findings —
GO-2026-6859, GO-2026-6975, GO-2026-6974, GO-2026-6505 — and the
own-code diff between the pins greps clean against every recorded
precondition (otel, MaxBytesReader/Handler, grpc, http/2), so the
reachability reasoning carries verbatim. The rendered asset
regenerated and the check-pins fixture re-recorded from the
registry's exact bytes (its sha256 equals the recorded list
digest).
