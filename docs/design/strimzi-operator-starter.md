# 10. Strimzi operator starter — design record (§10)

Moved verbatim from docs/PLAN.md §10 in the 2026-12-15 docs split; the § number is preserved for cross-references.

Grounded decisions for the increments above. Live-probe dates inline;
every claim was read from the named source, not assumed.

### The bundle source and its pins

- The OperatorHub community feed is the bundle source, exactly as the
  roadmap's "pinned community catalog" asks: the operatorhub.io
  catalog (the `operatorhubio-catalog` CatalogSource the olm layer
  drops; sqlite-backed at `quay.io/operatorhubio/catalog`) references
  every strimzi-kafka-operator bundle by digest under
  `quay.io/operatorhubio/strimzi-kafka-operator`. Pinned:
  v1.3.2, `@sha256:85796fd7…` (the `strimzi-1.x` default channel's
  head, live-probed 2026-11-30; community-operators committed the
  1.3.2 entry 2026-11-20 — a real catalog entry ahead of Strimzi's
  own GitHub release listing, whose newest is 1.3.1). The pin is the
  bundle's digest as the catalog itself records it, so what the
  example commits is what OperatorHub ships.
- The bundle image is a single-platform (linux/amd64) Docker v2
  manifest, not a manifest list — measured 2026-11-30. This deviates
  from the CO proof's bundle extraction, which requires byte-identical
  `/manifests` across linux/amd64 and linux/arm64, and the deviation
  is deliberate: the bundle image is a content source the
  regeneration tool reads (never executed on any cluster), its
  `/manifests` are platform-independent YAML, and the tool
  hash-verifies its manifest against the pin before pulling the exact
  pinned digest. What must run everywhere is verified the CO-proof
  way: every image the CSV carries plus the catalog server image is a
  manifest list carrying linux/amd64 and linux/arm64 (all ten
  measured multi-arch, 2026-11-30), so the Apple-Silicon live gate is
  itself an arm64 proof.
- The OperatorHub strimzi bundle already pins every image by digest:
  `relatedImages` and the operator Deployment's `STRIMZI_KAFKA_IMAGES`
  / `STRIMZI_KAFKA_CONNECT_IMAGES` /
  `STRIMZI_KAFKA_MIRROR_MAKER_2_IMAGES` / `STRIMZI_DEFAULT_*` env
  values all carry `@sha256:` references (the CO-proof pattern's
  rewrite table has nothing to rewrite). The example's assembly keeps
  the other half of the CO proof's determinism contract: the refusal
  that fails the run before anything is applied when any CSV image
  reference is not an immutable digest, extended to the
  STRIMZI_*_IMAGES env shapes.
- One shared CSV validator (examples/strimzi/catalog,
  `ValidateManifests`) serves the assembly and the regeneration tool,
  so the committed content, the tool's output, and the pin table
  cannot drift apart (review round, 2026-11-30). It validates every
  token of a recognized image env — a `version=reference` pair's
  reference, or the whole value of a single-image env — instead of
  guessing from punctuation: a reference whose digest was stripped
  carries no `:` and used to slip past the extraction silently. The
  recognized names are OLM's `RELATED_IMAGE_*`, the Strimzi
  `STRIMZI_*IMAGE[S]` envs, and `STRIMZI_DEFAULT_MAVEN_BUILDER` (the
  one image-carrying Strimzi env whose name ends in neither, read
  from the pinned CSV; `relatedImages` also carries it). The
  deployment's init containers are read as well as its containers,
  and the validator refuses a CSV whose STRIMZI_KAFKA_IMAGES map does
  not carry the pin table's Kafka version and image pair. A
  recognized image env must also hold its references as a nonempty
  literal (second review round, 2026-11-30): an env that resolves its
  value through `valueFrom`, or carries an empty or whitespace-only
  value the tokenizer reads no tokens from, changes what the cluster
  runs with no pin vouching for it, so both are refusals naming the
  env. Non-image envs keep their `valueFrom` — the committed CSV's
  STRIMZI_NAMESPACE and friends read run-time fields through
  fieldRefs. The map envs are parsed with the delimiters the Strimzi
  operator itself uses (security round, 2026-11-30): `Util.parseMap`
  tokenizes the `STRIMZI_*_IMAGES` envs on commas and whitespace
  alike and splits each record at its first `=`, so the validator
  splits on exactly that set and validates every record
  independently, while the digest rule refuses the delimiters
  themselves (comma, equals — both illegal in a repository name)
  inside a reference: a comma-joined value whose first record floated
  while its last carried the digest used to pass validation as one
  combined literal while Strimzi's own map held the floating operand.
  Single-image env values are validated as whole references, never
  cut at `=` — the operands read those values whole, so
  `version=reference` syntax there would run a string the digest rule
  never saw.
- The manifest-list verification a pin must pass is structural, not
  label-deep (review round, 2026-11-30): the fetched manifest must
  carry an OCI index or Docker manifest list media type, and every
  child entry a well-formed image descriptor (a sha256 digest and a
  concrete-manifest or nested-index media type), before the platform
  coverage counts. A JSON document with two platform labels and no
  image descriptors used to meet the check. The structure rule was
  completed in the second review round (2026-11-30): the list must
  declare schemaVersion 2 and every entry a positive size — the
  required fields of both index shapes — and a required platform
  counts only when a concrete image manifest carries it: a
  platform-labeled nested index names no image itself and no longer
  passes as coverage (nested indexes remain legal as extra entries).
  Grounded: quay.io serves the strimzi images as OCI indexes and the
  CO images as Docker manifest lists, both with top-level media types
  and concrete children (measured 2026-11-30), so the structural
  requirement costs nothing real — both live regeneration targets
  produced byte-identical output under the completed check.
- The pinned-crane read path — the private workspace, the isolated
  credential environment, the hash-bound registry reads, the
  structural manifest-list verification, the pull-then-export bundle
  extraction, and the committed-manifest writer — lives in
  internal/crane, shared by pin-compliance-catalog and
  pin-strimzi-catalog (review round, 2026-11-30; the strimzi tool had
  copied the compliance tool's implementation whole). The two tools
  keep their own bundle policies: the CO proof's multi-platform
  compare-and-rewrite against the Strimzi tool's single-platform
  verbatim commit.
- The bundle's CSV carries no nodeSelector and no tolerations (the
  scope watch item, resolved: nothing assumes worker nodes, and the
  single control-plane node with the empty master label schedules
  it).

### The catalog server

- The catalog server image is `quay.io/operator-framework/opm:v1.73.0`
  (digest-pinned), the operator-registry release the pinned OLM
  release's own configmap-registry image rides (`v1.73.0` in
  `DefaultConfigmapRegistryImage`). The configmap-operator-registry
  image itself publishes no arm64 build (the olm layer's recorded
  finding), while the plain opm image is multi-arch (amd64, arm64,
  ppc64le, s390x — measured 2026-11-30) and carries `/usr/bin/opm`,
  `/usr/bin/grpc_health_probe`, and busybox `cat`/`sh` under
  `/busybox` with a non-root USER 1001: one image serves the catalog's
  single served file, its ConfigMap delivery, and the gRPC health
  probe.
- The assembled file-based catalog measures 605,061 bytes against the
  pinned bundle (2026-11-30: the bundle's 14 manifests, 889 KB of
  YAML, compact to ~530 KB of canonical JSON before the base64 of the
  `olm.bundle.object` properties) — inside one ConfigMap with ~443 KB
  of headroom, so the delivery keeps the CO proof's exact shape: one
  ConfigMap, one key, subPath-mounted as the single file inside an
  otherwise-empty served directory. The size is pinned by test with a
  64 KiB headroom margin, so a bundle bump that approaches the 1 MiB
  ConfigMap cap fails the bump — the moment to split the delivery —
  instead of failing a run on a cluster.
- The delivery is verifiably bound to the bytes it serves (security
  round, 2026-11-30). The ConfigMap is `immutable: true`, so its data
  can never change under a running server — a changed catalog can
  only arrive as a new object, never as an in-place relabel of the
  one a running server snapshotted — and the catalog server pod's
  immutable spec carries the assembled stream's SHA-256
  (`KIND_OCP_CATALOG_SHA256`), bound at creation and uneditable
  after. The install's binding gate reads both, through the
  preflight's budget, before anything is applied: a reused pod whose
  identity is absent or foreign, a mutable ConfigMap, different
  bytes, or a pod whose ConfigMap is gone is refused with the one
  remedy that is always safe — delete and re-create — and a refusal
  applies nothing at all. The gate closes the gap the CSV-name tie
  could not: a same-version bundle respin keeps the CSV and
  Deployment names every wait checks, and a subPath mount is a
  snapshot the kubelet never refreshes, so without the gate a re-run
  could re-apply new bytes under a Ready old server and report the
  old install as converged (the finding's exact shape — reproduced
  hermetically: with the gate compiled out, a Ready pod staged from
  respin bytes over an immutable respin ConfigMap, beside a resolved
  Subscription, a Succeeded same-named CSV, and a rolled-out
  same-named Deployment, installs "successfully").

- The delivery's both-absent shape — catalog pod and ConfigMap both
  gone — is settled by the install's own OLM objects, not by the
  catalog pair (review round, 2026-11-30). That shape is a fresh
  cluster, and also a cluster whose catalog was deleted out from
  under a live install: the Subscription stays resolved, the CSV
  Succeeded, the Deployment rolled out, and every later wait would
  be satisfied by the old objects on names alone — a run that staged
  a fresh catalog beside them would report the old install as
  converged. The gate therefore reads the Subscription this example
  renders and the CSV the committed catalog publishes — exactly the
  objects a surviving install leaves behind — before allowing the
  fresh-install shape, and either one existing is the
  delete-and-recreate refusal: an install whose catalog is gone can
  no longer be traced to the bytes it resolved from, and no upgrade
  mechanism is built to re-bind it. Both absent is the fresh install
  and passes; the namespaces, CatalogSource, Service, and
  OperatorGroup a half-cleaned cluster still carries are converged by
  the applies and prove nothing either way, and a foreign-named CSV
  beside a fresh install is not adoption — the run's CSV is created
  by OLM from this run's catalog, and the resolution wait already
  refuses a Subscription resolved to any other name. Hermetic proof:
  the both-absent refusals (Subscription surviving; only the CSV
  surviving, a half-cleaned cluster) apply nothing, and the
  fresh-cluster world drives through staging and the install applies
  to the resolution wait with every gate read recorded before the
  first apply; with the surviving-install read compiled out, the
  Subscription-surviving world — whose re-created server the fake
  reports Ready post-apply — installs successfully, the exact false
  success the read refuses. Live proof 2026-11-30, on the converged
  two-cluster prefix: cluster 2's catalog pod and ConfigMap deleted
  under the surviving install, the run refused on cluster 2 naming
  the Subscription with every resourceVersion unchanged (nothing
  applied) and exit 1; deleting the Subscription and CSV (OLM
  garbage-collects the Deployment with it) put the cluster into the
  fresh shape, and the next run passed the gate, reinstalled, and
  converged (exit 0), leaving the delivery bound again on both
  clusters with a no-op re-run in 7.9 s.

### The OLM install (increment 2)

- The operator namespace is `strimzi`, OwnNamespace mode: the
  OperatorGroup, Subscription, and CSV live where the example's Kafka
  workloads will land, and the CSV's STRIMZI_NAMESPACE (which reads
  `olm.targetNamespaces` through a fieldRef) then watches exactly the
  namespace the example shapes. The install's field manager is its
  own (`kind-ocp/strimzi-example`), distinct from every layer's, so
  its applies own exactly the fields they render.
- The catalog server pod is the CO proof's shape with its binaries
  addressed by absolute path: the pinned opm image carries
  `/usr/bin/opm` and `/usr/bin/grpc_health_probe` (read from the
  image, live-probed 2026-11-30), so the pod's command and probe name
  them exactly rather than trusting a PATH. `opm serve` needs no
  `--cache-dir` in v1.73.0 (the flag's own help: "if set, sync and
  persist server cache directory" — unset, the file-based catalog is
  served from memory), so the pod needs no writable cache volume.
- The Subscription resolution wait is tied to the committed catalog's
  own CSV name, with no fallback. The CO proof's fallback exists for
  an upstream catalog whose channel head named a CSV the catalog
  never created; this catalog is self-assembled — its single channel
  entry names exactly the CSV the assembly embeds — so the wait
  requires `status.currentCSV` to name exactly that CSV and requires
  the named CSV to exist (OLM sets `currentCSV` when it resolves,
  then creates the CSV, so both orders of arrival are waited
  through). A `currentCSV` naming any other CSV — a leftover install
  from another bundle on a reused cluster, or an assembly defect —
  fails the wait naming both names rather than installing something
  adjacent (review round, 2026-11-30: the earlier wait accepted any
  existing `currentCSV`, so a reused cluster with a different
  Succeeded CSV and a leftover ready Deployment could satisfy the
  install from objects the committed content never named).
- The rollout wait polls Deployment names derived from the validated
  CSV's install strategy, never a hardcoded name: OLM creates the
  CSV's deployments under their CSV-declared names, which carry the
  operator version with dashes (`strimzi-cluster-operator-v1.3.2`
  today, where the CSV itself is
  `strimzi-cluster-operator.v1.3.2`), so a hardcoded name would break
  on every bundle bump. An install whose CSV declares no deployments,
  or one with an empty name, is refused before the cluster is
  touched. One assembly (`catalog.Assemble`) serves the whole
  install — the stream the server delivers, the CSV identity the
  resolution wait requires, and the Deployment names the rollout wait
  polls — so the delivery and the waits cannot drift apart.
- A pin bump is delete-and-recreate, not an in-place upgrade, and the
  delivery enforces it from three sides: the ConfigMap is immutable
  (an apply with changed bytes is refused by the API server, never a
  silent relabel), the binding gate refuses a reused server it cannot
  bind to the new bytes, and the resolution wait refuses a
  Subscription that resolved a different CSV name. The security round
  completed the earlier construction argument (2026-11-30): the
  CSV-name tie alone refuses only a bump that changes the CSV's name
  — a same-version respin keeps every name the waits check, which is
  exactly the gap the binding gate closes. A bumped pin therefore
  wants `kind-ocp delete` and a fresh run; the regeneration
  instructions in the pins package and the tool say so, and no
  in-place upgrade support exists or is planned.
- The recipe's cluster driving goes through the public kindocp façade
  — `config.Resolve` with an empty Env (no ambient config can change
  what it deploys; the full profile is the package default it
  resolves), `kindocp.New`/`Create`/`Kubeconfig`, with reuse as the
  façade's own reconcile — while the install itself reuses
  internal/kube's hardened client, apply, and wait machinery, the
  stackrox example's precedent (it imports internal/fscheck for the
  credential workspace): reimplementing redirect-refusing clients,
  server-side apply, and deadline-correct polls inside the example
  would duplicate hardened code the module already tests. The
  per-cluster installs are sequential (the stackrox Sensor-loop
  shape), so a failure's attribution — cluster, phase, cause — stays
  trivial and the clusters stay in place.
- The example's `--count` carries kind-ocp's own default
  (`config.DefaultCount`) rather than a zero sentinel, so it always
  overlays and an explicit `--count 0` is a real zero the ≥2 guard
  refuses — the same strictness the product CLI gets from reading
  flag presence (review round, 2026-11-30: a zero sentinel silently
  turned an explicit `--count 0` into the default 2 and deployed two
  full clusters). The example's shell-quoting for printed commands
  reuses `internal/shell.Quote` rather than a local reimplementation.
- Live proof 2026-11-30, on a verified full-profile two-cluster
  prefix (arm64 — the Apple-Silicon gate): first run staged the
  catalog server (pod Ready in ~15s per cluster), resolved the
  Subscription, drove the CSV to Succeeded and the Deployment to 1/1
  on both clusters, with the operator pod running the pinned
  `quay.io/strimzi/operator@sha256:…` digest; the CatalogSource's
  connectionState reported READY (OLM's catalog-operator connected
  through the `olm.catalogSource`-labeled pod). A second run
  converged in 9.8s wall clock: every apply a no-op, every wait
  already satisfied.
- Security-round live proof 2026-11-30 (same machine and prefix,
  binary rebuilt from the remedy): run against the clusters the
  pre-remedy code had installed, the gate refused before any apply —
  the pod carried no identity — with the delete-and-recreate
  diagnostic; after delete, create, and a fresh install the delivery
  measured bound on both clusters (immutable ConfigMap; the sha256
  of the served catalog.json equal to the pod's identity env,
  c1c4617f…); a re-run converged in 9.4s with identical
  resourceVersions and pod UID (no-op applies, no pod recreation); a
  sabotaged cluster-2 ConfigMap recreated with different bytes under
  the still-Ready old pod — Subscription resolved, CSV Succeeded,
  Deployment 1/1, every pre-remedy wait satisfiable — was refused
  naming the different bytes with nothing applied, while the API
  server separately refused patching the immutable ConfigMap
  ("field is immutable when `immutable` is set"); a pod left without
  its ConfigMap was refused by that branch's own diagnostic; and
  deleting the sabotaged pod and ConfigMap let the next run converge
  the delivery again (both recreated, identity restored, every wait
  satisfied, exit 0).

- Security round 2026-12-01 (the Subscription-config round, on
  870b1a3): the review found the one field that bypasses every pin
  the install's waits check. The recipe's Subscription renders no
  spec.config, so its server-side apply never owns one — and a field
  another manager left on the live Subscription survives every
  re-apply. The pinned OLM v0.46.0 injects a Subscription config into
  the operator Deployment it renders (pkg/controller/operators/olm/
  overrides: env merged into every container, new values replacing
  the CSV's by name; a Subscription change requeues the installed
  CSV, whose deployment-spec-hash check re-renders the Deployment),
  and the Strimzi image maps are env values — so a retained
  spec.config could make the operator run images the committed
  catalog never vouched for while the CSV-name, phase, and rollout
  waits all reported the committed names. Two gates close it. Before
  any apply, the install reads the live Subscription and refuses a
  retained spec.config — presence only, an empty stanza like a filled
  one — reporting the object and the field and never the config's
  contents (another manager's, possibly credential-bearing: a proxy
  env); the remedy is the workload gate's (remove it in place and
  re-run, or a clean demo cluster), and the refusal records that OLM
  re-renders the operator Deployment once the field is gone. The
  rollout wait then proves the effective env: it requires the
  Deployment to be rolled out AND to carry exactly the env the
  committed CSV declares for its containers — the declared entries
  plus OLM's fixed OPERATOR_CONDITION_NAME addition (the pinned OLM
  injects env into containers only, never init containers, so init
  containers are compared against the declaration alone) — because a
  config injected earlier whose spec.config was then removed stays on
  the Deployment until OLM's next CSV reconcile re-renders it away,
  and a rollout-only wait would report that cluster converged.
  Folding the comparison into the wait covers the revert window the
  way the Kafka wait covers the operator's status-write window: the
  wait holds until OLM's re-render rolls the injection away, and
  fails at its own bound naming the env that never left — the
  container and the env name, never the value. The comparison
  normalizes the one apiserver defaulting inside an env entry (a
  fieldRef's apiVersion, defaulted to v1 where the CSV's declaration
  omits it) so entries equal under defaulting compare equal;
  everything else must match exactly, including every declared
  value. The declared env reaches the proof through the same single
  assembly everything else reads: the shared validator's Validated
  now carries each deployment's declared containers and env (the raw
  valueFrom included), and checkDeployments refuses a CSV whose
  deployments would give the proof nothing to compare (no
  deployments, a nameless deployment, a deployment with no
  containers, a nameless container).
  Hermetic proof: the retained-config regression stages a benign
  override (a foreign env name and value) on a Subscription whose
  catalog pair binds — the refusal names the object and spec.config,
  never the override's contents, and applies nothing; an empty config
  stanza is refused the same way. The removal-window regression
  stages the injected env on the Deployment itself with no
  Subscription config — an extra env, and the finding's own shape, a
  replaced STRIMZI_KAFKA_IMAGES value — and the install fails at the
  rollout bound naming the env, never the value. Both regressions
  were proven to bite by mutation: with the config gate compiled out,
  the retained-config world installs successfully; with the env
  comparison compiled out, the injected-env world installs
  successfully.
  Live proof 2026-12-01, on the converged default prefix (arm64): the
  gated binary's runs converged (exit 0, 33 s) with the rollout env
  proof passing against both live operator Deployments and a fresh
  cross-cluster proof. A benign spec.config (env
  QA_BENIGN_PROBE=qa-sentinel-value) merge-patched onto cluster 2's
  live Subscription under a foreign field manager was refused before
  any apply — exit 1 on cluster 2 after cluster 1's install passed,
  naming the Subscription, spec.config, the replace-by-name
  mechanism, and the in-place remedy, with the override's contents
  absent from the log and every resourceVersion and the example's
  managedFields times unchanged — while the OLM controller itself
  injected the probe env onto the operator Deployment, the mechanism
  observed live. The remedy's own path — the field removed in place
  by a JSON patch — had OLM re-render the injection away within ~1 s
  (its hash check), and the next run converged (exit 0, 33 s) holding
  its rollout wait through the operator's revert roll. The removal
  window itself was staged with OLM suspended on cluster 2 after the
  run's own reconcile had passed (the reconcile re-applies the olm
  layer, so a suspension staged before a run does not survive it —
  the first two attempts converged exactly that way, OLM restored and
  the injection re-rendered within seconds): an env injected directly
  onto the operator Deployment with no Subscription config passed
  every gate and every name-keyed wait and was refused by the env
  proof alone — exit 1 at the wait's full 10 m bound, naming the
  container and the env, never the value. Restoring OLM (and one
  CSV-annotation nudge to trigger its sync) reverted the injection,
  and the final run converged behind the revert (exit 0, 33 s) with
  another fresh cross-cluster proof.

- Review round 2026-12-01 (on 3ada81b): the review found the proof's
  scope one field short. The pinned OLM v0.46.0's deployment
  initializer injects a Subscription config's envFrom sources,
  volumes, and volume mounts into the operator Deployment
  independently of its env (read from the initializer and its inject
  package: each field merges on its own — envFrom appended per
  container, volumes replaced by name at pod level, mounts replaced by
  name per container), so with spec.config gone a rolled-out
  Deployment carrying a stale envFrom source or a replaced volume
  passed the env proof: a volume replaces the operator's mounted
  inputs without touching any image map or Deployment image. The proof
  now covers the runtime inputs whole — the pod spec's volumes and
  every container's env, envFrom, and volumeMounts — and the
  comparison went typed end to end: the CSV's deployment spec parses
  through the Kubernetes YAML utilities into `appsv1.DeploymentSpec`
  (sigs.k8s.io/yaml, promoted from an indirect dependency; the
  validator, the proof, and the test fixtures share the one typed
  declaration), the live entries compare directly and in order
  (`apiequality.Semantic` per entry — the pinned OLM preserves the
  CSV's entry order and appends its OPERATOR_CONDITION_NAME after the
  CSV's own env, its merge modeled exactly, into containers only),
  and the expected side carries the apiserver's defaulting for the
  compared fields, the set read from the k8s v1.36 defaults the
  clusters run and observed on the live operator Deployments: a
  fieldRef's apiVersion defaults to v1 (four declared env entries omit
  it), a secret/configMap/projected/downwardAPI volume's defaultMode
  defaults to 420 (the committed CSV's co-config-volume omits it), a
  projected serviceAccountToken's expirationSeconds defaults to 3600
  (the committed CSV's kube-api-access omits it), and a volume naming
  no source defaults to an emptyDir. A field the apiserver defaults
  beyond that set makes a converged Deployment differ, which fails the
  wait closed — named, never silently forgiven. The observation names
  the field, the container, and the entry's name, never the contents,
  and now carries the in-place remedy the spec.config refusal has
  (review P2): an injection from a removed Subscription config is
  re-rendered away by OLM's next CSV reconcile and the wait holds that
  window, while a field injected directly onto the Deployment can
  survive that reconcile — OLM's ordinary loop compares the spec-hash
  label it wrote with the spec it would render, never with the live
  object — though OLM's reinstall path (taken when it observes the
  Deployment without minimum availability) re-renders the Deployment
  and the injection with it; when the field persists, its own manager
  must remove it in place.
  Hermetic proof: four new regressions stage the removal window with
  no spec.config anywhere, matching env and rollout status — an
  envFrom source the CSV does not declare, a volume the CSV does not
  declare, a replaced volume under a declared name, and a volume mount
  the CSV does not declare — each refused naming the field and the
  entry, never the injected contents, each proven to bite by mutation
  (its comparison compiled out alone reproduces a false success); the
  env regressions and the pre-apply gate with its zero-write test are
  unchanged and were mutation-proven again beside them.
  Live proof 2026-12-01, on the converged default prefix (arm64): the
  rebuilt example converged first (exit 0, 30 s) — the typed comparison
  and the defaulting model against the real apiserver, with a fresh
  cross-cluster proof. A secret-referenced volume and an optional
  configMap envFrom, both benign and both injected directly onto
  cluster 2's operator Deployment under a foreign field manager with
  no Subscription config, were each refused at the wait's full 10 m
  bound — exit 1 naming the volume, then (after the volume's removal)
  the envFrom source and its container, never the secret's name or the
  envFrom's prefix, with the Deployment's resourceVersion frozen
  through each bound (the run never writes the object OLM owns) and
  the remedy sentence in each refusal. Each remedy — the field's
  manager removing it in place — converged the next run (exit 0, 25 s
  and 28 s) with fresh cross-cluster proofs, and the final state
  carries no staging residue (the three declared volumes, no envFrom,
  21 env entries, no spec.config, OLM healthy). Two staging mechanics
  observed and worth recording: a pod-template patch whose rollout the
  CSV controller observes mid-flight puts the CSV through Installing
  and OLM's installer re-renders the Deployment — with the CSV's
  deployment strategy Recreate at one replica, every pod-template
  patch dips the Deployment's availability while OLM runs, so a patch
  beside a running OLM is near-deterministically wiped this way (this
  wiped the first volume staging and the first envFrom staging — the
  re-render is the churn's remedy arriving early; the reliable staging
  path is suspend OLM, patch, settle, restore), while a settled
  injection beside a Succeeded CSV survives both steady-state OLM and
  a fresh OLM start
  (the run's own converge is a no-op apply that does not restart OLM);
  and a mid-run staging loses the race on a converged cluster — the
  waits pass in milliseconds, so the injection must be in place before
  the run reads the Deployment (one attempt converged that way, the
  staging landing after the proof had passed; re-staged pre-run, the
  refusal held).

- Review round 2026-12-01 (on ab36f5d): the review held the proof's
  scope, the typed comparison, and the zero-write gate, and asked the
  expected side built once, simpler, and proven independently. The
  expected PodSpec is now built once before the wait polls (it is a
  pure function of the committed declaration; the per-poll rebuild
  and the runtimeInputsObservation wrapper are gone), and the
  construction models exactly the deltas the live Deployments carry
  over the committed CSV — the review compared the committed CSV with
  both live Deployment templates after typed decoding and found four:
  OLM's OPERATOR_CONDITION_NAME env appended after every regular
  container's own entries (the merge's replace-by-name branch is
  unmodeled: the committed CSV declares no such env, and OLM's replace
  swaps the whole EnvVar — value and valueFrom together — so a future
  bundle declaring one fails the wait closed until modeled), an
  omitted env fieldRef's apiVersion defaulted to v1, a configMap
  volume's defaultMode defaulted to 420, and a projected
  serviceAccountToken's expirationSeconds defaulted to 3600. The
  branches no current declaration reaches — a secret, downwardAPI, or
  projected volume's own defaultMode, a downward-API item's fieldRef,
  a source-less volume's emptyDir — are gone together with the
  separate merge/defaulting helpers; every other defaultable field is
  explicit in the committed CSV or absent from it, and a future
  bundle needing a dropped branch fails the wait closed on a
  converged cluster, named. The hermetic fixture's blind spot closed
  with them: fakeDeployment builds the served world through the same
  servedRuntimeInputs the proof's expected side uses, so a regression
  inside the construction moved the world and the expectation
  together and no install case saw it; the new
  TestServedRuntimeInputsCarriesExactlyTheLiveDeltas pins the
  construction with a second, independently written expectation (the
  declaration plus the four deltas as direct typed edits, DeepEqual).
  The mount regression now redirects the path of a declared mount
  instead of appending a mount that names a volume the pod spec does
  not declare — the appended shape is a Deployment the real apiserver
  refuses, so the staged world stays a valid rolled-out Deployment
  and only the mount comparison can refuse it. The remedy's precision
  was fixed with it (review P2, on the acceptance round's live
  observation): a direct Deployment edit can survive OLM's ordinary
  reconcile — the loop compares its own spec-hash label with the spec
  it would render, never the live object — but OLM's reinstall path,
  taken when it observes the Deployment without minimum availability,
  re-renders the Deployment and the edit with it (observed live: a
  direct patch beside a running OLM wiped within ~30 s by a reconcile
  storm); the remedy keeps its advice — when the field persists, its
  manager removes it in place and the run re-runs.
  Hermetic proof: build/vet clean, lint 0 issues, all 32
  test-bearing packages -count=1. The new pin proven to bite by
  mutation: with the configMap defaultMode defaulting dropped from
  servedRuntimeInputs, every TestInstall case still passes — the
  fixture blindness the review named, reproduced — while the pin
  fails naming the diverging field. The redirected mount regression
  proven to bite alone: with the volumeMount comparison compiled out,
  exactly that case reports an unexpected success.
  Live proof 2026-12-01, on the converged default prefix (arm64): the
  rebuilt example converged (exit 0) with the simplified expected side
  passing the rollout wait against both live operator Deployments and
  a fresh cross-cluster proof — the construction still equals what
  the live apiserver serves.

- Security round 2026-12-01 (the catalog-image round, on e035dff):
  two P2 findings, both verified against the pinned OLM v0.46.0's
  source and then live before the fix landed. (1) The CatalogSource
  render carries no spec.image (it serves committed bytes through the
  example's own pod and points spec.address at it), and a server-side
  apply owns exactly the fields its render carries — so an image
  another manager left on the live CatalogSource survives every
  re-apply, and the live CRD has no mutual-exclusion rule to reject
  the pair. The pinned OLM's registry-reconciler factory selects the
  image reconciler for a grpc CatalogSource whenever spec.image is
  nonempty, and that reconciler runs its own registry pod from the
  image — an image this repo never pinned or verified — while
  listing and deleting catalog pods by the olm.catalogSource label
  (pkg/controller/registry/reconciler/{reconciler,grpc}.go), the very
  label the example's serving pod carries against OLM's default-deny
  ingress policy: the retained field does not sit beside the
  example's delivery, it makes OLM delete the delivery's server and
  run unpinned content. OLM's connection code still honors the
  explicit address, so the finding is the unpinned pod execution and
  the label-selected removal, not a claim that resolution follows
  the foreign registry. The gate: before any apply — and first among
  the pre-apply gates, because the wreckage OLM leaves behind (the
  example's server deleted) is what the delivery gates would
  otherwise report as their own finding, naming the symptom instead
  of the cause — the install reads the live CatalogSource and
  refuses a nonempty retained spec.image, reporting the object and
  the field and never the image value (another manager's content).
  Only a nonempty value is refused: the empty string selects the
  address reconciler and changes nothing. (2) The rollout wait's
  typed comparison skipped Container.Image: a settled image-only
  drift — the operator swapped for other code, or the same digest
  under another notation — left every compared field and every
  name-keyed wait unchanged. The comparison now requires every
  regular and init container's image to equal the committed CSV's
  declaration exactly (the apiserver never defaults an image, and
  the pinned CSV declares digest-pinned images), naming the
  container and the field, never the value. The proof round's P3
  landed with them: the readiness gate's consumer capture is bounded
  at 1 MiB (every tool call was already bounded in time; the capture
  now bounds it in memory, so a tool that prints without end cannot
  grow the proof either), a cut capture is refused as an incomplete
  read rather than mistaken for a complete one, and foreign messages
  are counted, never quoted — their contents are arbitrary foreign
  data.
  Hermetic proof: build/vet clean, lint 0 issues, all
  test-bearing packages -count=1, race clean on olm+catalog. Three
  mutations, each proven to bite alone: with the image gate compiled
  out, the retained-image world installs successfully; with the image
  comparison compiled out, the foreign-image fixture reports an
  unexpected success; with the cut check compiled out, the cut read
  is misreported as a foreign-message gap instead of naming the cut.
  The new regressions: the retained-image case (a benign foreign
  image asserted absent from the refusal, zero writes, plus the
  empty-value pass side), the foreign-image rollout case (a
  rolled-out fixture differing only in image), and the capture-bound
  pair (the bounded buffer's contract, and the refused cut read).
  The review round's P2 on the served-inputs pin landed too: the
  expectation is built before the construction runs, and OLM's env
  is named by the literal, so a rename of the shared constant or a
  mutating construction fails the pin.
  Live proof 2026-12-01, on the converged default prefix (arm64):
  the rebuilt example converged first (exit 0) with the image
  comparison passing against both live operator Deployments (the CSV
  declares the same digest string both run) and a fresh cross-cluster
  proof. A benign spec.image merge-patched onto cluster 2's live
  CatalogSource under a foreign field manager reproduced the finding
  whole, observed live: the pinned OLM created its own registry pod
  from the unpinned image and deleted the example's serving pod by
  the olm.catalogSource label, within seconds and with no action by
  the run. The run refused on cluster 2 (exit 1) naming the
  CatalogSource, spec.image, the registry-pod mechanism, and the
  in-place remedy, with the image value absent from the log and no
  staging line for the cluster — nothing applied. The remedy path —
  the field removed in place by a JSON patch, OLM's leftover
  registry pod, ServiceAccount, and two NetworkPolicies deleted —
  converged the next run (exit 0), re-creating the example's serving
  pod through the binding gate's ConfigMap path and restoring the
  pre-staging shape. The image-only drift was staged through the
  recorded path (suspend the CSV controller, patch, settle, restore):
  the operator Deployment's image patched to the same digest under
  the quay.io:443 notation — same bytes, different string, so the
  drifted pod runs and the Deployment stays rolled out — survived a
  fresh OLM start and steady state (resourceVersion frozen, CSV
  Succeeded), and the run refused at the rollout wait's full 10 m
  bound (exit 1) naming the Deployment, the container, and the
  image field with the in-place remedy, the foreign notation absent
  from the log; the pre-fix comparison would have passed that run.
  The in-place remedy — the image patched back to the declared
  string — converged the next run (exit 0) with another fresh
  cross-cluster proof. Two staging mechanics worth recording: the
  quay.io/strimzi/operator repository publishes no plain version tag
  (a :1.3.2 patch never becomes available and OLM's reinstall path
  wipes it), and a JSON merge patch on spec.template.spec.containers
  replaces the list atomically, wiping command and env — the
  image-only drift needs a strategic merge, which patches the one
  container by name.

### Topology decisions (increments 3–4 will carry them)

- Listener auth is PLAINTEXT, the scope's dev's-choice branch: the
  transport is the shared kind Docker network the clusters already
  trust, and the example creates no host-side or cluster-side
  credentials at all (the credential policy satisfied by creating
  none — no work directory exists in this example).
- Cross-cluster transport is a `nodeport`-type listener on cluster 1
  (the roadmap's "over the shared kind network's NodePorts"), with
  `advertisedHost` set at run time to the cluster-1 control-plane
  node's InternalIP on the kind network — the same address the
  stackrox example's Sensors and verify's cross-cluster check use —
  so broker advertisement does not depend on the operator's own
  node-address selection. The target Kafka on clusters 2..N listens
  only internally; MirrorMaker 2 dials cluster 1's bootstrap
  NodePort and its own cluster's bootstrap service.
- The topic is run-unique per run (created by the producer proof pod
  with `--if-not-exists`), so the consumer's comparison is exact —
  exactly this run's messages, nothing from a prior run — and
  re-runs re-prove the gate with their own new messages without
  accumulating state the comparison would have to filter. The entity
  operator (topic/user operators) is not deployed: the example
  shapes no KafkaUser and the topic's lifecycle is the proof's own,
  which keeps one more pod off the kind-scale budget. The absence is
  also pin policy: Strimzi's EntityTopicOperator falls back to the
  floating `quay.io/strimzi/operator:latest` when
  `STRIMZI_DEFAULT_TOPIC_OPERATOR_IMAGE` is absent from the operator
  deployment and a Kafka CR enables the topic operator (read from
  Strimzi's source, `EntityTopicOperator.fromCrd`; security round,
  2026-11-30). The pinned CSV carries that env at a literal digest
  (`quay.io/strimzi/operator@sha256:55460ee2…`, read from the
  committed CSV 2026-11-30), so the floating fallback is a risk a
  future bundle that drops the env would run, not the current
  state — the env is the CSV's content, not a contract this example
  controls. Any future change that enables the entity operator must
  first re-verify that env's literal digest pin in the validated CSV
  — the workload layer carries that refusal.

### The workload layer (increment 3)

- The layer is `examples/strimzi/workload`, the olm package's shape:
  fixed-name objects, one field manager shared with the operator
  layer (`olm.FieldManager` — the example's SSA identity, so its
  applies own exactly the fields its two layers render), bounded
  waits over `internal/kube`'s hardened client and poll machinery,
  and hermetic rendering tests that pin the object contract. Names:
  the source Kafka `source`, the target `target`, the node pool
  `kafka`, MirrorMaker 2 `mirror`, all in the operator namespace.
- The nodeport listener's NodePorts are pinned constants
  (32100 bootstrap, 32101 broker 0), not allocations: the rendering
  stays a pure function of the node address, the targets' MirrorMaker
  2 dial the same port every run, and a re-run applies the same
  bytes. A collision with a dynamically allocated NodePort (verify's
  cross-cluster check, the stackrox example) fails the Service apply
  loudly instead of drifting. `advertisedHost` is the cluster-1
  control-plane node's InternalIP resolved at run time through the
  Kubernetes API (the stackrox example's `controlPlaneNodeAddress`
  shape, re-implemented because that example is a package main),
  IPv4 preferred, IPv6 bracketed; `DeploySource` returns the composed
  bootstrap endpoint so the brokers' advertisement and the targets'
  dial cannot drift apart.
- The Kafka CRs carry `spec.kafka.version` and nothing else the node
  pool owns: the 1.x API moved pod shaping (replicas, storage,
  resources, JVM options) onto `KafkaNodePool` — `spec.kafka` has no
  replicas or storage fields at all — so the kind-scale requests
  (250m CPU, 1Gi memory) and heap (512m) live on the pool, KRaft
  combined mode (`roles: [controller, broker]`, one replica,
  ephemeral storage). The Kafka CR's config pins every replication
  factor to 1: a single-broker cluster cannot satisfy Kafka's
  defaults. The same config bounds
  `max.decompressed.message.bytes` at 10 MiB (security round,
  2026-12-01): Kafka 4.3.2 validates a record's declared decompressed
  size against the limit before allocating (CVE-2026-114349), but the
  limit defaults to an effectively unlimited 2147483639 (~2 GiB), so
  Apache's guidance is to set it — upgrading alone does not protect a
  broker. The operator applies the key dynamically (observed live
  2026-12-01: the effective broker config carries 10485760 as a
  DYNAMIC_DEFAULT_BROKER_CONFIG override, and no broker rolls), so
  the bound is live on both brokers the moment the run's apply
  lands — defense in depth beside the documented PLAINTEXT trust
  boundary, not a replacement for it. Observed live: the broker pod
  ran the pinned `strimizipins.KafkaImage` digest through the
  operator's STRIMZI_KAFKA_IMAGES map with the pool's requests and
  `-Xms512m -Xmx512m`.
- The KafkaNodePool status carries no conditions at all (observed
  live: `conditions: []`, with replicas, nodeIds, clusterId,
  observedGeneration, labelSelector), and a pool-only change never
  touches the Kafka CR: a live heap change on cluster 2's pool left
  the target Kafka CR at generation 1, `Ready=True`, throughout the
  roll — the Kafka CR's Ready alone cannot gate a pool change. The
  1.x operator runs a pool's brokers through a StrimziPodSet
  (`core.strimzi.io/v1`, named `<cluster>-<pool>`, owned by the
  pool), whose status carries `observedGeneration`, `pods`,
  `currentPods` ("pods … that have the current revision", per the
  CRD), and `readyPods` — but no ordering of those status reads
  closes the window a pool-only change opens: the operator's
  KafkaReconciler writes the pool's status (updateNodePoolStatuses,
  observedGeneration among it, through updateStatusAsync) and awaits
  that write before it reconciles the listeners, re-renders the pod
  set, rolls, and waits for podsReady — read in the bytecode of the
  pinned operator image (the reconcile chain composes
  updateNodePoolStatuses at lambda 12, listeners 13, podSet 18,
  rollingUpdate 19, podsReady 20). In the window between the pool's
  status write and the pod set's re-render, every status is green and
  stale at once: the Kafka CR `Ready=True` at its generation, the
  pool observed at its new generation, and the pod set still at its
  previous generation with `pods`=`currentPods`=`readyPods`=1 — while
  the old broker keeps serving the previous settings. The Kafka wait
  therefore reads a fourth thing per poll, the running brokers
  themselves: it lists the pool's pods by the label selector the
  pool's status reports and requires exactly `spec.replicas` of them,
  each Ready, each running the JVM heap and resource requests the
  pool object the run rendered pins — the kafka container's
  `KAFKA_HEAP_OPTS` (observed live: the rendered `{"-Xms": "512m",
  "-Xmx": "512m"}` ran as `-Xms512m -Xmx512m`) and its resource
  quantities, compared as quantities so a value's spelling cannot
  fake a match. The rendered pool is the comparison's source of
  truth, never the live pool: the pins are what this run applied, so
  a live-pool field the run does not render cannot hold the wait (an
  independently managed resource limit is valid per the CRD's
  integer-or-string quantities and unread), while a live pool drifted
  from the render after the apply still does — the wait serves this
  run's deployment. The direct read covers exactly the settings it
  compares, heap and requests; for other pool settings (storage,
  roles) the pod set's counts are the gate once the operator has
  re-rendered the pod set — before that re-render the counts still
  describe the previous revision and speak for no field. The reverse
  holds too: a ready broker already running the rendered settings
  satisfies the read with no roll demanded, so a pool change that
  renders what the broker already runs never waits for a roll.
  The live trace of the heap change pins the other holds:
  `currentPods=0` while the old broker kept serving (`readyPods=1`),
  the pod recreated with the new heap and `readyPods=0` for ~18 s,
  then all counts current — the Kafka CR stayed `Ready=True` the
  whole time. The MirrorMaker 2 wait stays on its CR alone: it owns
  no pools. Single broker + ephemeral storage produce Warning
  conditions beside Ready (Strimzi's own notice that a restart loses
  messages) — expected for a disposable demo, and the readiness
  signal is Ready, not Warnings.
- MirrorMaker 2's Connect version is the pins package's Kafka
  version, resolved through the CSV's pinned
  STRIMZI_KAFKA_MIRROR_MAKER_2_IMAGES map (observed live: the MM2 pod
  ran the same pinned digest as the brokers) — the operator errors on
  an unmapped version rather than floating, so a version-pin drift
  fails loudly at the Ready wait — probed live: an MM2 CR with
  version 9.9.9 went NotReady with InvalidResourceException ("Kafka
  version 9.9.9 is not supported. Supported versions are: 4.2.0,
  4.2.1, 4.2.2, 4.3.0, 4.3.1, 4.3.2.") and no pod created. Its internal topics live on its own
  single-broker target at replication factor 1 (the Connect worker's
  three storage topics through `spec.target.config`, the mirrored
  topics and the offset-syncs topic through the source connector's
  config), with the offset-syncs topic pinned to
  `offset-syncs.topic.location: target`: Kafka's default writes it on
  the source cluster named for the target alias
  (`mm2-offset-syncs.target.internal`, observed live on cluster 1),
  which every target's connector would share at N>2 even though
  their target offsets are independent — on its own target each
  connector keeps its own. The source connector's topic refresh is
  10 s because the readiness gate's run-unique topic is created
  after the workload is Ready — the operator's default (600 s) would
  make the gate wait ten minutes for a topic the connector can
  discover in seconds.
- The refused-spec-field table is one source of truth for the
  adoption gate and the render invariant (security round,
  2026-11-30; extended by its review rounds below). Its set was read
  from the committed CRDs, not memory: the
  Kafka CRD accepts `spec.kafka.image` and
  `spec.kafka.brokerRackInitImage` — overrides that take precedence
  over the version→digest maps the committed CSV pins — beside the
  optional-operand stanzas `spec.entityOperator`,
  `spec.cruiseControl`, and `spec.kafkaExporter`; the
  KafkaMirrorMaker2 CRD accepts `spec.image` and
  `spec.clientRackInitImage`; and every kind's pod template
  (`spec.kafka.template.pod` on the Kafka, `spec.template.pod` on the
  MirrorMaker 2 and the node pool) accepts volumes that mount an OCI
  image (`volumes[].image.reference`), which the operator copies into
  the pods it generates — so the pod-template stanza is refused
  whole: this example renders no pod template at all, and no retained
  template content is something a run vouches for. The KafkaNodePool
  CRD carries no image-override field of its own, so the pool's
  refused set is its pod template alone; the container templates carry
  only env, securityContext, and volumeMounts, so no image can arrive
  through a container template. The render invariant is pinned
  directly by the rendering tests — the renders are this package's
  own static content and the forbidden fields cannot come from CLI
  input, so no production self-check runs at deploy time; the
  entity-operator entry carries
  the policy note that the pinned CSV pins
  `STRIMZI_DEFAULT_TOPIC_OPERATOR_IMAGE` at a literal digest today
  (`quay.io/strimzi/operator@sha256:55460ee2…`) while that env is
  not a contract this example controls, so a future enabling must
  first re-verify the env's literal digest pin in the CSV. The
  adoption gate — the table's one production face — reads the live
  Kafka/MM2 objects a run is about to
  apply onto and refuses any of the same paths found there, before
  the first apply — the refusal's remedy is whoever manages the
  stanza removing it in place or the demo starting from a clean
  cluster, never a bare deletion of the object (the later rounds
  below carry the full story): a server-side
  apply owns exactly the fields its render carries, so a field
  another manager left on the live object survives the apply
  untouched — the finding's exact shape, a retained image override or
  operand stanza reporting Ready beside an image or pod the committed
  catalog never vouched for. Reading the live object is exactly
  reading the effective object here: the render carries none of the
  refused paths and no revision of this example ever rendered them,
  so no live occurrence is a field this run's apply would remove — a
  merged dry-run read could not forgive one, and reading live keeps
  the hardened client's apply path single. The node pool is read by
  the gate for its pod template alone, so its benign foreign fields
  — an independently managed resource limit, valid per the CRD's
  integer-or-string quantities, observed live as the JSON number `1`
  beside the recipe's string requests — are preserved and never read.
  Beside the rendered objects' own reads, the gate lists the node
  pools the operator would reconcile into the run's Kafka: the pinned
  Kafka reconciler selects pools by the `strimzi.io/cluster` label
  — every pool in the namespace carrying it, not only the one this
  example renders — so a foreign pool with the label is refused with
  the same remedy, while pools labeled for another Kafka never match
  the selector and are not the run's to judge. The guard reads no CSV
  at all: it is a policy on the
  example's own rendered and adopted content, and the catalog
  validator already vets every image-carrying env of the CSV as
  literal digest references, so no second CSV-reading API exists in
  the workload layer.
- Hermetic rendering tests pin the contract without a cluster: the
  source's cross-cluster listener (PLAINTEXT nodeport, the advertised
  node address, the pinned NodePorts, single-broker config), the
  target's internal-only listener, the kind-scale pools, MM2's
  single-replication shape, version pin, and per-target offset-syncs
  location, the exposure invariants
  (every listener internal or nodeport; no object kind but Kafka,
  KafkaNodePool, KafkaMirrorMaker2), and the refused-spec-field
  table's render invariant — no rendered object carries a refused
  path, checked through the same table the adoption gate enforces on
  live reads.
  The tests decode rendered objects through apimachinery's
  JSON — the dynamic client's own decode, where integral numbers
  arrive as int64 — so number assertions read the shape the waits
  observe. The readiness readers are table-tested directly: the CR
  reader for the generation guard and NotReady reasons, and the
  cluster reader for the pool-aware regression — a pool change the
  operator has not observed, the status-write window (the pool
  observed at its new generation, the pod set still at the previous
  one with every count current, the old broker still serving), a
  broker still on the old settings, a rolled-but-not-ready broker, a
  missing broker, a drifted resource request, a pod set claiming
  ready while the broker's own condition does not, a pool pinning
  neither heap nor resources, and the unchanged re-run that must stay
  a no-op — plus the pool changed to what the ready broker already
  runs, which must satisfy the reader with no roll demanded; the
  live pool carrying an independently managed integer resource limit
  (valid per the CRD, kept a JSON number by the API server), which
  must be accepted because the wait compares only what the run
  rendered; and the live pool drifted from the render after the
  apply, which must still hold for this run's settings. The settings
  source itself is tested at the parse: the heap flags and requests
  read out of the rendered pool object, a non-string request — the
  renderer's own bug — fails the deploy loudly before any wait, and
  a non-string heap is skipped where the request fails loudly
  because the CRDs differ: jvmOptions -Xms/-Xmx are plain type:
  string fields the API server rejects at apply time, while requests
  are x-kubernetes-int-or-string, which is why their parse must fail
  loudly.
- Live proof 2026-11-30 (arm64, the Apple-Silicon gate, on the
  converged default prefix): the first run deployed the source Kafka
  Ready in ~33 s, the target Kafka in ~34 s, and MirrorMaker 2 in
  ~62 s (2m20 s wall clock including the no-op operator layer on
  both clusters); the Kafka CR's status.listeners reported the cross
  listener at `172.18.0.2:32100`, the node's address on the shared
  kind network, and the NodePort Services carried the pinned ports
  (`source-kafka-cross-bootstrap` 9094:32100, `source-kafka-cross-0`
  9094:32101). A manual probe proved the data path before the gate
  increment lands: one message produced on cluster 1 through the
  internal listener was consumed from cluster 2's own Kafka under
  the mirrored name `source.<topic>`, with MM2's status.connectors
  reporting the `source->target.MirrorSourceConnector` RUNNING. A
  second run converged in 8.6 s: every apply a no-op, every wait
  already satisfied, no pod recreated (0 restarts, original pod ages
  unchanged), exit 0. The NodePorts stay on the shared kind network
  (only kind's own apiserver port is published to the host), no
  entity-operator pod exists, and the Route API is absent from both
  clusters outright.
- Review round 2026-11-30, live on the same converged prefix: a
  pool-only heap divergence (516m against the rendered 512m) on
  cluster 2, plus the broker-config change below, rolled both
  brokers; the three-object Kafka wait held each roll (the source
  Ready 36 s past its apply, the target 24 s) and the target broker
  came up running the rendered `-Xms512m -Xmx512m` — the exact
  scenario the old Kafka-only reader accepted on stale Ready=True.
  The roll exposed why topic auto-creation had to go: with it on, the
  wiped target's MM2 internal topics were auto-recreated with the
  broker default (`cleanup.policy=delete`, 1 partition) before
  Connect's TopicAdmin could create them, and every later worker boot
  refused (ConfigException on the offsets topic's cleanup policy,
  surfaced behind a misleading Jetty "Shared scheduler not started"
  stack — a permanent CrashLoopBackOff; deleting the miscreated
  topics and restarting the pod recovered it, observed live). With
  `auto.create.topics.enable: false` rendered, the same roll
  liveness-killed the worker (its /health blocks on the dead broker)
  and it self-healed: the fresh boot found the topics missing,
  Connect created them compact (observed: 25/5/1 partitions,
  `cleanup.policy=compact`), and MM2 reported Ready 95 s after its
  apply. The per-target offset-syncs topic landed on cluster 2 as
  `mm2-offset-syncs.source.internal` (compact, replication factor 1)
  with cluster 1 carrying no offset-syncs topic at all. The data path
  re-proven after the rolls: a topic created explicitly on cluster 1
  (auto-creation is off now), five messages produced through the
  internal listener, all five consumed from cluster 2's own Kafka
  under `source.<topic>`, consumer exit 0. The convergence re-run
  after that: exit 0, the MM2 wait satisfied in 5 ms, every pod
  byte-identical (same UIDs, start times, restart counts). Increment
  4's gate must create its run-unique topic explicitly — with
  auto-creation off, a producer alone cannot bring a topic into
  being.
- Second review round 2026-11-30: the review read the pinned
  operator's bytecode and found the wait's ordering assumption
  backwards — updateNodePoolStatuses writes the pool's
  observedGeneration (through updateStatusAsync) and the reconcile
  chain awaits that write before listeners, the pod set's
  re-render, the roll, and podsReady (composed at lambdas 12, 13,
  18, 19, 20). Re-verified independently in the same JAR running on
  cluster 2, then caught live with per-object-type watch traces: a
  pool-only converge-back (the out-of-band 516m divergence repaired
  by a recipe run) shows the pool's status write landing at
  t+13333 ms (gen 7 obs 7, pinning 512m) with the pod set still at
  generation 6 carrying `pods`=`currentPods`=`readyPods`=1, the old
  broker still serving `-Xms516m -Xmx516m`, and the Kafka CR
  `Ready=True` — a 26 ms window in which every status read was green
  and the change had not landed; the pod set's re-render followed at
  t+13359. The old predicate accepted exactly that window. The fix
  adds the fourth read the record above now describes — the running
  broker pods themselves, listed by the pool's status label
  selector, required to be exactly `spec.replicas`, each Ready, and
  each running the pool's pinned JVM heap (`KAFKA_HEAP_OPTS`) and
  resource requests (compared as quantities, so a value's spelling
  cannot fake a match). The regression table carries the exact
  window shape (rejected on the heap mismatch), the drifted
  resource request, the pod set claiming ready while the broker's
  own condition does not, the pool pinning neither heap nor
  resources, and the pool changed to what the ready broker already
  runs (accepted, no roll demanded). Live on the converged prefix
  (arm64): the unchanged re-run exited 0 in 13.4 s with the broker
  byte-identical (no roll demanded); the converge-back run held the
  Kafka wait ~23 s past its apply — through the status-write
  window, the pod set's re-render (`currentPods` 1→0), the old
  broker's readiness drop, and the new broker's boot — and released
  only when the new pod ran `-Xms512m -Xmx512m` Ready (exit 0, 71 s
  wall); the follow-up re-run exited 0 in 8.4 s with every pod
  byte-identical. The data path re-proven after the roll: a
  run-unique topic created explicitly on cluster 1, five messages
  produced through the internal listener, all five consumed from
  cluster 2's own Kafka under `source.<topic>`, consumer exit 0.
  The same round simplified the entity-operator refusal to field
  presence: `spec.entityOperator: {}` is refused like any filled
  stanza, because the field's presence is the enabling.
- Third review round 2026-11-30: the review verified with
  server-side dry-run that the committed KafkaNodePool CRD accepts
  integer quantities (`x-kubernetes-int-or-string` on both requests
  and limits) and the API server keeps `spec.resources.limits.cpu: 1`
  a JSON number on the pool — while the same quantity renders onto
  the Pod as the string `"1"`. The wait's generic live-pool resource
  parser (NestedStringMap over every request and limit) therefore
  rejected a valid, independently managed limit before any comparison:
  the recipe's managedFields own only the requests it renders, its
  apply cannot remove a foreign limit, and every poll held on the
  parse error while every status was green and the ready broker
  matched. The fix moves the comparison's source of truth to the
  rendered pool: `waitForKafkaCluster` now receives the KafkaNodePool
  object the run just applied, parses its heap flags and resource
  requests once before the poll (the rendered object is this
  package's own string content — a value that does not read or parse
  is a renderer bug that fails the deploy loudly, before any wait),
  and compares those against the running brokers; the live pool is
  read only for its status (observedGeneration, labelSelector) and
  its replica count, so a field this run does not render can never
  hold the wait, while a live pool drifted from the render after the
  apply still does — the wait serves this run's deployment. The
  generic live limits parser is gone; no current requirement checks
  limits the recipe never sets. The regression table adds the
  integer-limit acceptance (the live pool carrying
  `limits.cpu: int64(1)`, otherwise converged, accepted) and the
  drifted-live-pool rejection (the live pool settled on 516m after
  the run applied 512m, rejected on the rendered heap) beside the
  retained window and no-roll cases, and a parse test pins the
  settings source. The comment layering was trimmed per the same
  round: the code describes the direct evidence as covering exactly
  the settings it compares (heap and requests), with the pod set's
  counts gating the uninspected fields only after the operator
  re-renders the pod set; the status-write ordering evidence stays
  here. The round also closed the two carried lows: the fake
  apiserver's `patched` map duplicated the store's own apply marker
  (store membership is the marker now), and the binding refusal
  quotes the pod env value it echoes.
  Live on the converged prefix (arm64), before/after on the same
  state: the integer limit patched out-of-band onto cluster 2's
  target pool (read back as the JSON number `1` beside the recipe's
  string requests) rolled the target broker — new pod, the operator
  rendering the pool's integer onto the Pod as `"1"` — and the fixed
  recipe run exited 0 in 8.9 s, its Kafka wait holding the last ~2 s
  of the roll and releasing on the rendered settings with the limit
  present. The pre-fix binary built from the previous commit, run
  against that same settled green state (pool 18/18, pod set
  pods=current=ready=1, broker Ready and matching), held every poll
  for 75 s until interrupted, its last observation the exact
  mechanism: `reading the node pool strimzi/kafka resource limits:
  .spec.resources.limits accessor error: contains non-string value in
  the map under key "cpu": 1 is of the type int64, expected string`.
  The stale-window protection re-proven on the source: a 516m
  out-of-band divergence repaired by a recipe run held the source
  Kafka wait exactly 60 s past its apply and released only when the
  new broker (new pod) ran the rendered `-Xms512m -Xmx512m` Ready;
  the MM2 worker took one liveness restart on the roll and
  self-healed. The data path re-proven with a run-unique topic
  created explicitly on cluster 1 (auto-creation off), five messages
  produced through the source's internal listener, all five consumed
  from cluster 2's own Kafka under `source.<topic>` exactly once.
  No-op re-runs before and after the probes exited 0 (14.0 s and
  6.3 s) with every pod byte-identical — the foreign limit stays on
  cluster 2's pool, accepted by every later run.
- Security round 2026-11-30: the review found the workload layer's
  pin and topology checks inspecting only the render while the
  applies preserve fields other managers own — the Kafka and MM2
  CRDs accept explicit image overrides that take precedence over the
  catalog's version→digest maps, so a reused cluster carrying a
  retained override would report Ready beside an unreviewed image,
  and the render-only entity-operator check missed a retained stanza
  entirely. The remedy is the refused-spec-field table above: one
  table, read from the committed CRDs (the KafkaNodePool CRD carries
  no image field at all, and the container templates carry only env,
  securityContext, and volumeMounts, so no image can arrive through a
  template), serving the render-side armor and the live-read
  adoption gate. Reading the live object rather than a merged dry-run
  apply was a deliberate choice: the render carries none of the
  refused paths and no revision of this example ever rendered them,
  so no live occurrence is a field this run's apply would remove —
  the live object's refused fields are exactly the effective
  object's — and the hardened client keeps a single apply path. The
  same round corrected the entity-operator texts (the finding's
  second half): the committed CSV pins
  STRIMZI_DEFAULT_TOPIC_OPERATOR_IMAGE at the literal digest
  quay.io/strimzi/operator@sha256:55460ee2…, and both live operator
  Deployments carry it (read live 2026-11-30) — the floating
  operator:latest fallback is now recorded as the risk a future
  bundle that drops the env would run, not the current state — and
  the example README gained the PLAINTEXT trust boundary: the
  listeners are for synthetic data on a trusted, disposable Docker
  host and network, and a kind prefix is not a network isolation
  boundary even though Docker publishes only the API-server ports.
  Hermetic proof: the fake-apiserver drives (the olm harness's shape,
  scoped to the workload surface) pin the happy path's call order —
  the gate reads the live Kafka and MirrorMaker 2 before the first
  apply, the pool is read by no gate — the benign foreign integer
  pool limit preserved through a converging run, and the refusals:
  a retained broker image override and a retained rack init image on
  the source, a retained Connect image override on the MirrorMaker 2
  whose refusal lands before the target Kafka's apply, retained
  operand stanzas, and the retained empty entityOperator stanza —
  every refusal applying nothing at all.
  Live proof on the same converged arm64 prefix: the gated binary's
  no-op re-run exited 0 in 9.9 s with every resourceVersion unchanged
  and the foreign integer limit still on cluster 2's pool; an image
  override (quay.io/example/kafka:9.9.9-unreviewed) staged on the
  live source Kafka under a foreign field manager was refused before
  any workload apply — exit 1 naming spec.kafka.image, the precedence
  it takes, and the delete-and-recreate remedy, with this example's
  field manager's managedFields time unchanged and the Kafka CR's
  resourceVersion untouched — and removing the field let the next run
  converge with the Kafka wait holding ~4 m27 s through the broker's
  roll off the broken image and releasing only when the broker ran
  the rendered settings Ready (exit 0, 4 m33 s wall). An empty
  entityOperator stanza staged on cluster 2's target Kafka under a
  foreign field manager was refused the same way, nothing applied —
  and the operator was observed to deploy no operand for an empty
  stanza, so that refusal is exactly the adoption boundary: the
  stanza is a foreign field on the effective object, and a future
  fill of it would deploy unreviewed operands. After its removal the
  final no-op re-run exited 0 in 6.4 s; the MM2 worker's restart
  count stayed 13 through every probe.
- Adoption-gate review round 2026-11-30 (the security round's follow-up):
  the review found two holes in the round's table. First, image-backed
  pod volumes: the committed CRDs accept
  `spec.kafka.template.pod.volumes[].image.reference` on the Kafka and
  `spec.template.pod.volumes[].image.reference` on the MirrorMaker 2
  and the node pool, and the pinned operator's JAR passes pod-template
  volumes through `TemplateUtils` into the generated pods — the
  security round's "no image can arrive through a template" claim was
  true of the container templates and false of the pod templates, and
  the render carries none, so a retained one survived every apply. The
  stanza is now refused whole on all three kinds rather than per
  volume: this example renders no pod template at all, so no retained
  template content is something a run vouches for, and a plain path
  (`kafka.template.pod`, `template.pod`) needs no per-volume walker.
  The `templatedVolumes` array carries no `image` key and the
  container templates still carry only env, securityContext, and
  volumeMounts (read from the committed CRDs), so those stay outside
  the table; the MirrorMaker 2's `template.buildPod` does carry
  image-accepting volumes, but this CRD version has no `spec.build`
  at all — no build pod can ever render from it — so it stays
  outside the table with the build feature it belongs to. Second,
  foreign node pools: the pinned Kafka reconciler
  selects pools by the `strimzi.io/cluster` label, not by name, so an
  extra pool carrying the label would add brokers — and its own
  pod-template images — beside the workloads this run applies; the
  gate now lists the pools with that label (the same selector the
  operator uses) and refuses every name this run does not render,
  while pools labeled for another Kafka never match the selector and
  are not the run's to judge. The same round collapsed the gate's
  structure: one shared path checker over plain path lists with three
  contextual categories (image override, operand stanza, pod
  template) serves both armor faces, replacing the per-field
  diagnostic framework and the separate render/retain inspection
  loops; the delete remedy now states that deleting the demo Kafka or
  a node pool discards its ephemeral broker data with the pods. The
  hermetic suite was rebuilt to match: field-policy tables (the
  refusals above, every case asserting nothing was applied), and one
  request-order test whose fake apiserver refuses every apply so a
  passing deploy stops at its first PATCH — no wait is driven, no
  apply is modeled, and every test context is bounded to 30 s so a
  broken fixture fails fast instead of holding a 15-minute wait. The
  fake's fixed-response store no longer claims to prove server-side
  apply preserves the pool's foreign fields — that proof is the
  live no-op run below, where the foreign integer limit is read back
  after the run's real applies.
  Live proof on the same converged arm64 prefix: the rebuilt gate's
  no-op re-run exited 0 in 11.0 s with the foreign integer CPU limit
  still on cluster 2's pool and the pool's resourceVersion unchanged
  — the SSA-preservation check. An empty `spec.kafka.template.pod`
  staged on the live source Kafka under a foreign field manager was
  refused before any workload apply (exit 1 in 6.9 s, naming
  `spec.kafka.template.pod`, the volume-copying behavior, and the
  ephemeral-data remedy; this example's field manager's managedFields
  time and the pool's resourceVersion unchanged, the broker pod not
  rolled); an empty `spec.template.pod` staged on the live
  MirrorMaker 2 was refused the same way (7.8 s) with the target
  Kafka untouched — resourceVersion, managedFields time, and pool
  all unchanged, the refusal landing before the target Kafka's apply;
  an empty `spec.template.pod` staged on cluster 2's live node pool
  was refused naming the KafkaNodePool (7.7 s). A foreign
  `KafkaNodePool` named `extra`, labeled `strimzi.io/cluster=target`
  with `replicas: 0`, was staged on cluster 2: the operator's own log
  shows it taken into the target — "KafkaNodePool extra in namespace
  strimzi was MODIFIED" under `Kafka(strimzi/target)`, with a
  `StrimziPodSet(strimzi/target-extra)` reconciled — and the run
  refused it before any workload apply (exit 1 in 7.7 s naming the
  pool, the label, and the reconciler behavior; this example's
  managedFields times unchanged on all three workload objects), no
  broker pod materializing at `replicas: 0`. A pool labeled for
  another Kafka (`strimzi.io/cluster=someone-elses-kafka`) did not
  block the run: it converged to exit 0 in 7.3 s with the pool
  present. After every removal the final no-op re-run exited 0 in
  7.7 s with both Kafkas and the MirrorMaker 2 Ready, the foreign
  limit intact, no template anywhere, and the MM2 worker's restart
  count unchanged at 13 through every probe. The data path re-proven
  after the round: a run-unique topic created explicitly on cluster 1
  (auto-creation off), five messages produced through the source's
  internal listener, all five consumed from cluster 2's own Kafka
  under `source.<topic>`.
- Adoption-gate follow-up round 2026-12-01 (the review round on
  8978d6a/2efd822): three findings, all on the extra-pool check and
  its diagnostics. P1, the 404 skip: the gate ran the pool list only
  after a successful Kafka GET, but a KafkaNodePool labeled for the
  run's Kafka exists independently of the Kafka CR, and the pinned
  reconciler selects by that label the moment the Kafka appears — so
  a foreign pool staged on a Kafka-less cluster was adopted silently
  by the first run that created the Kafka. The list now runs whether
  or not the live Kafka exists, and the hermetic suite carries the
  regression (Kafka 404, a matching foreign pool in the collection,
  refusal before any PATCH; the case fails against the old gate,
  re-verified by mutation before committing). Simplicity, the
  blocking finding: the category type, the per-path metadata, the two
  diagnostic maps, and the separate formatters collapsed into plain
  full paths ("spec.kafka.image") each carrying one policy reason
  (image override, operand stanza, pod template) that both armor
  faces print verbatim — the faces differ in framing and remedy only
  — with the one entity-operator note kept explicit on its path, and
  the extra-pool check comparing against the single rendered pool
  (`renderedPool`) the Kafka wait already requires instead of a name
  set built across all objects. gate_test.go was rebuilt to the same
  shape: a path-policy table calling `refuseRetainedSpecFields`
  directly against the fake apiserver (the gate reads no status, so
  no case stamps any), the request-order test kept for both deploys,
  and representative refusals still driven through the real deploy
  functions — including the Kafka-404 regression — with every case
  asserting nothing was applied; no SSA is modeled in the fixture.
  P2, the remedy: QA's round had watched a controller-role foreign
  pool hard-deleted beside its living Kafka wedge the demo's KRaft
  quorum (the dynamic voter set kept the departed voter, the single
  remaining voter could not reach majority, the operator's roller
  could not recover; recovery was deleting the whole Kafka and
  re-running), so the foreign-pool refusal no longer presents
  deletion as a remedy at all — it names the observed failure mode,
  the clean-cluster path (`kind-ocp delete`), or a removal whose
  controller voter leaves the quorum first, and records that Strimzi
  documents node-pool scale-down for broker-only nodes (deploying
  guide §11.3.4, 1.3.x). The workload objects' own refusals kept the
  delete-and-recreate remedy in this round — a decision the next
  round reversed: the demo's own pool is a controller like any
  foreign one, and QA's recovery had deleted the whole Kafka, never
  the pool alone.
  Live on the same converged arm64 prefix: the baseline no-op run
  with the rebuilt gate exited 0 in 10.7 s. The P1 regression staged
  for real on cluster 2 — the target workload objects deleted (the
  MM2, the Kafka, and its pool; the operator tore the broker and the
  worker down), then a foreign `KafkaNodePool qa-extra` labeled
  `strimzi.io/cluster=target` at `replicas: 0` applied to the
  Kafka-less namespace, the operator's own log carrying it as
  "ADDED, but the Kafka cluster target to which it belongs does not
  exist" — and the run refused it (exit 1) naming the pool, the
  label, the reconciler behavior, and the new controller-aware
  remedy, with `kafka/target` still absent afterwards: the run
  applied nothing at all. After the pool's removal (safe at
  `replicas: 0`, no voter) the recovery run recreated everything and
  exited 0 in 1 m32 s — the fresh MM2 worker booting against the
  fresh target and creating its internal topics compact, the waits
  holding through it. The data path re-proven after the recreation:
  a run-unique topic created explicitly on cluster 1, five messages
  produced through the source's internal listener, all five consumed
  from cluster 2's own Kafka under `source.<topic>`. SSA preservation
  re-proven on the recreated pool: an integer `limits.cpu: 1` staged
  under a foreign field manager survived the run's server-side apply
  of the rendered requests, with the run exiting 0 in 22.7 s (the
  patch had bumped the pool's generation, and the Kafka wait held
  through the operator's re-reconcile). Final state: both clusters
  green, both Kafkas and the MM2 Ready, no template on any workload
  object, the foreign limit in place.
- Adoption-gate review round 2026-12-01, second round (on 6b891f9):
  two findings. P1, the unsafe remedy: the retained-path refusal told
  a user with a foreign stanza on the demo's own KafkaNodePool to
  delete the pool and re-run — but the pool is the demo's only
  controller and broker, the foreign-pool warning applies to
  controller removal regardless of pool ownership, and QA's recovery
  had deleted the whole Kafka, never the pool alone. The per-kind
  delete remedy is gone: one remedy on every retained-path refusal —
  whoever manages the stanza removes it in place and re-runs, or the
  demo starts from a clean cluster (kind-ocp delete, whose ephemeral
  broker data goes with it) — and it names the pool's combined
  controller and broker roles as the reason a bare deletion is not
  offered. §7's increment-3 text and the round above were corrected
  with it. The hermetic suite now rejects any "delete the object"
  advice in every deploy refusal, and the rejection was proven to
  bite by mutation: reintroducing the old remedy text failed all
  three gated-kind cases. Simplicity, the blocking finding: the
  per-path metadata collapsed one step further — the paths are bare
  strings grouped by shared reason within each kind, the single
  entity-operator note is appended explicitly by the render refusal,
  and beside the plain paths only the kind→GVR lookup and the shared
  presence checker remain. gate_test.go's exhaustive HTTP table is
  gone: the path policies are proven once, in memory, by the
  rendering tests' policy table both armor faces share, and the HTTP
  fixture keeps only what a request can prove — the
  reads-before-PATCH order on both deploys, the gate-level
  converged/benign-foreign/unrelated-pool pass, and one
  representative no-PATCH refusal per gated kind through the real
  deploy functions (the source Kafka, the target MirrorMaker 2, and
  the demo's own node pool) plus the foreign pool beside a live Kafka
  and with the Kafka absent (the 404 regression); the fixture models
  no server-side apply and drives no wait.
  Live proof on the same converged arm64 prefix: the baseline no-op
  run with the rebuilt gate exited 0. The P1 scenario staged for real
  — an empty `spec.template.pod` under a foreign field manager
  (`qa-remedy-probe`) on cluster 2's live node pool, the demo's own
  controller pool — and the run refused it (exit 1) naming the pool,
  the path, the volume-copying reason, and the new remedy: the
  in-place removal, the clean-cluster path, and the explicit
  do-not-delete-the-pool warning carrying the quorum wedge.
  Nothing was applied: the pool's, the target Kafka's, and the MM2's
  resourceVersions unchanged, the staged stanza and the foreign
  integer limit untouched, the source cluster untouched. One honest
  observation for whoever stages this probe again: an empty pod
  template on the node pool rolls the broker once (the operator
  reconciles the stanza's presence into the pod set), unlike the
  Kafka CR's own template stanza, which the earlier round observed
  rolling nothing — the roll is irrelevant to the gate, which reads
  before any apply, but it wipes the target's ephemeral broker data
  and leaves the MM2 worker to its documented liveness self-heal.
  Following the remedy's own path — the stanza removed in place, the
  JSON-patch removal taking the probe's ownership with it — the
  recovery run converged and exited 0 with every wait green. The
  foreign integer `limits.cpu: 1` survived the run's server-side
  apply of the rendered requests (SSA preservation re-proven). The
  data path re-proven after the wipe: a run-unique topic created
  explicitly on cluster 1, five messages produced through the
  source's internal listener, all five consumed from cluster 2's own
  Kafka under `source.<topic>`. Final state: both clusters green,
  both Kafkas and the MM2 Ready, no template on any workload object,
  the foreign limit in place.
- Review round 2026-12-01, third round (on 0792734): two findings.
  P1, the CI lint gate (golangci-lint 2.15.0, five findings): the
  proof's exec transport imported apimachinery's deprecated SPDY
  compat wrapper (SA1019), and the proof tests carried three
  unchecked in-memory writes (errcheck) and a De-Morgan-flavored
  comparison (QF1001). The transport now builds its round tripper
  from `k8s.io/streaming` — the package the wrapper deprecates into
  — and adapts its upgrader face through client-go's
  `NewUpgraderForStreaming`, the supported bridge between the
  streaming connection type and remotecommand's; the watched dial,
  the redirect refusal, and the stalled-upgrade cancellation are
  unchanged, and the tests that pin them still pass (the stalled
  upgrade still cut at its ~250 ms bound, the redirect still
  refused). The tests use `slices.Equal` for every argv comparison
  and discard the in-memory write results explicitly.
  Simplicity, the blocking finding: the render-side armor — a
  production self-check of the recipe's own static renders — is
  gone. The renders are this package's own content and the forbidden
  fields cannot come from CLI input, so the deploy-time check could
  only ever fire on a renderer change; the rendering tests now pin
  that invariant directly, through the same table the adoption gate
  reads live objects with, so the render invariant and the live
  policy cannot drift apart. The table's one production face is the
  live adoption gate, and the entity-operator §10 note moved with
  the refusing face onto the live refusal — whoever manages a
  retained stanza is exactly whoever a future enabling must reach.
  The shared CSV validator, the crane helpers, and the bounded exec
  path are untouched. P2, docs: the Strimzi bump procedure
  (maintenance.md) now runs `make test` between the regeneration and
  the cluster re-create — the generator validates the CSV's images
  before writing, but only the catalog assembly test proves the
  regenerated stream fits its ConfigMap's 1MiB bound with headroom.
  Live proof on the same converged arm64 prefix, with the rebuilt
  transport: two runs exited 0 (27.4 s, 24.1 s), each with a fresh
  run-unique topic and five messages produced on cluster 1 and
  consumed — exactly this run's messages — from cluster 2's own
  Kafka; every pod start time unchanged between the runs (true
  convergence, no workload recreated). The reworked gate's refusal
  was then staged for real: an empty `spec.entityOperator`
  merge-patched onto cluster 2's live target Kafka, and the next run
  refused it (exit 1) after cluster 1's deploy passed — naming the
  live Kafka, the path, the operand reason, the in-place remedy with
  the do-not-delete-the-pool warning, and the §10 enabling note
  printed by the live face — while the resourceVersions of every
  gated object stood unchanged (the refusal applied nothing). The
  remedy's own path — the stanza removed in place by a JSON patch —
  restored the run: exit 0 (28.2 s) with a third fresh cross-cluster
  proof, the target broker never rolled (the stanza governs a
  separate deployment, and no entity-operator pod was created), the
  MM2 pod unchanged.
### The readiness gate (increment 4)

- The gate is `examples/strimzi/proof`, the recipe's proof layer over
  the workload layer: `Produce` mints one run's identity — a
  run-unique topic (`gate-<unix>-<crypto/rand hex>`) and a bounded
  set of five run-unique single-line synthetic messages derived from
  it — creates the topic explicitly on the source Kafka
  (`--if-not-exists`; auto-creation is off on every broker this
  example renders, so a producer alone cannot bring a topic into
  being) and produces the messages through the source's internal
  listener; `Consume` then waits, bounded, until a consumer reading
  one target cluster's own Kafka — that cluster's own bootstrap
  service, from the beginning, under the mirrored name
  `<source alias>.<topic>` — receives exactly this run's messages,
  but only from a call that completed: the consumer's own idle exit
  (`--timeout-ms`) is the tool's normal end-of-read path and ends a
  completed call with exit 0 and no error, so a call that failed or
  was cut off is not a read — its output proves nothing however much
  of it arrived, and the wait's failure names the call's cause. Every
  message present, nothing foreign. Duplicates collapse (a consumer
  rebalance can re-print a line; the proof is what was read, not how
  many times), a foreign message fails the proof naming it, and the
  timeout names the messages still missing. The comparison needs no
  filtering of prior runs' state because the topic is run-unique, and
  a converging re-run re-proves the gate with its own new messages —
  the committed design, unchanged.
- The proof drives the Kafka the workloads serve with the Kafka CLI
  tools the broker image carries (`/opt/kafka/bin/kafka-topics.sh`,
  `kafka-console-producer.sh`, `kafka-console-consumer.sh`, by
  absolute path — the broker pod's PATH is not the example's to
  assume), run in the broker pod itself through the Kubernetes exec
  subresource. The earlier "producer proof pod" sketch above was
  superseded deliberately: exec-in-the-broker leaves zero cluster
  objects behind (a proof pod would need per-run names, completion
  waits, log reads, and deletions to keep converging re-runs from
  accumulating pods), the pinned image is already running the broker,
  and the security round's guidance sanctions exactly this shape —
  synthetic data only, direct argument passing (argv, no shell, so a
  run's bytes are an argument's bytes and nothing else), every call
  bounded. The exec transport is SPDY over the exec subresource
  through client-go's own redirect-rejecting executor
  (`NewSPDYExecutorRejectRedirects`) built from the same hardened
  `rest.Config` the reads use, with one deliberate divergence from
  client-go's own `RoundTripperFor`: the SPDY round tripper reads the
  upgrade response off the raw connection with no deadline, and
  `StreamWithContext` does not select on the context until that
  negotiation returns, so an API server that accepts the exec request
  and then stalls would outlive every bound the proof sets (verified
  against a withheld-response server: the stock transport stays
  blocked past a 250 ms context for at least 5 s, indefinitely). The
  transport therefore dials through a `DialContext` of its own that
  returns connections bound to the request's context — the context
  closes the connection, which ends the read at the bound. The
  kubeconfigs this proof loads point at the local kind API server,
  which no configured proxy serves (loopback is never proxied), so
  trading the proxied dial for this one changes nothing for them, and
  TLS verification is unchanged (the kubeconfig's own CA and client
  certificate; a config with no TLS material gets an empty config —
  system roots — never an unverified one). The broker pod is the one
  the workload layer's node pool reports (its status label selector —
  the same read the Kafka wait verifies brokers with, exported as
  `workload.BrokerPods`), and a cluster without the workload layer is
  refused in seconds naming the layer, not at a wait's timeout — the
  discovery reads run under their own bound for the same reason the
  upgrade read does. The bootstrap addresses are the workload layer's
  own `SourceBootstrapService`/`TargetBootstrapService` and the
  mirrored prefix the render's `MirrorSourceAlias`, so the proof
  dials and reads exactly what the workloads serve — one source of
  truth.
- Every budget is fixed and every call is bounded: each produce-side
  tool call carries a 2-minute deadline (the tools run in an
  already-running broker pod, so that is JVM boot plus metadata with
  ample headroom); each consume attempt is a fresh consumer exec with
  the console consumer's own idle exit (`--timeout-ms 10000`, the
  tool's normal end-of-read path — exit 0, diagnostics on stderr)
  under a 1-minute outer bound that catches a hang; the whole
  per-target wait is 5 minutes over the shared `WaitForCondition`
  poll machinery, and its message names the MirrorMaker 2 the
  replication rides on. A fresh exec is a fresh consumer group
  reading the topic from the beginning, so the wait's retries are
  idempotent full reads — the attempt that completes the set is the
  one that passes, and a partial read holds the wait naming what it
  is missing. The consumer's random group ids and this run's topics
  are the gate's only residue, both bounded by the run and both
  removed by `kind-ocp delete` with the cluster.
- Hermetic proof: a fake execer replaces the SPDY boundary no fake
  apiserver can speak, and the scenario tests build the cluster face
  directly around it — one injectable exec function — pinning the
  argv of every tool call (explicit topic creation with
  `--partitions 1 --replication-factor 1`; the producer's
  `--bootstrap-server`/`--topic`; the consumer's mirrored topic,
  `--from-beginning`, and the idle exit), the producer's stdin
  (exactly this run's messages), the retry-until-complete shape, the
  duplicate tolerance, the foreign-message refusal, the
  missing-messages timeout, the completed-read refusal (matching
  output from a failed call never passes), the exec-failure
  evidence, and the per-call bound (a never-exiting consumer is cut
  at the call budget and the wait still ends at its own). The two
  boundaries the fake execer abstracts each get their own test
  against a real client path: the broker-pod discovery runs against
  a fake apiserver serving the two reads it makes (the node pool
  carrying its status selector, and the pod collection that selector
  lists, filtered the way the real apiserver filters), including a
  withheld-response server proving the discovery bound; and the exec
  transport runs against HTTP servers that pin the real request
  (POST on the exec subresource, the direct argv in the query, the
  kafka container, the SPDY upgrade headers) and its bounds — a
  server that withholds the upgrade response is refused at the
  call's own bound (the stock client-go transport stays blocked
  there), and one that answers the POST with a redirect is refused.
  The comparison itself is table-tested, including payload fidelity:
  the consumer's stdout lines are payloads with nothing normalized
  away — a blank line is a blank payload and a carriage return is
  payload bytes — so nothing foreign can be normalized into matching
  this run's messages or into vanishing. The capture buffers the
  proof reads are mutex-guarded, because a canceled exec can return
  while client-go's copy goroutines still write (they are joined
  before a successful return only). The SPDY transport is
  live-proven below.
- Live proof 2026-12-01 (arm64, on the converged default prefix —
  every prior layer a no-op): the first run created the run-unique
  topic `gate-1796087394-39565b791cd90d7d` on cluster 1, produced
  five messages through the source's internal listener, and consumed
  all five from cluster 2's own Kafka under
  `source.gate-1796087394-39565b791cd90d7d` — the wait holding ~20 s
  through the window the topic was not yet replicated (the consumer's
  first attempts read nothing and exited at their own idle bound; the
  retry after MirrorMaker 2's 10 s topic refresh completed the set),
  exit 0, 34 s wall clock for the whole converged run. The re-run
  minted its own topic `gate-1796087433-cc532be225feec08` and
  re-proved the gate with its own five messages (exit 0). Verified
  independently through kubectl afterwards: both runs' topics exist
  on the source, and run 1's mirrored topic on cluster 2 carries
  exactly run 1's five messages — no cross-run contamination. No
  proof objects were created anywhere: the gate's only residue is the
  topics and the consumer groups, both per-run by design. A third
  run from the committed tree (d053ad4) re-proved the gate the same
  way, exit 0 — after one transient network failure that is worth
  naming because it is not the gate's: GitHub's edge answered the
  substrate's own olm-layer manifest fetch with a 618 jwt:expired
  twice (curl and a plain Go http.Get to the same URL answered 200
  before and after), the run refused before any example code ran,
  and the retry converged. The review round that followed (98dd520)
  re-proved the gate live twice more through the reworked transport
  — the run-unique topics `gate-1796090348-5ccefda48d288d69` and
  `gate-1796090381-e7a29f6c74d56a98`, exit 0 both times, ~29 s wall
  — and an independent kubectl read of the second run's mirrored
  topic on cluster 2 showed exactly its own five messages.

### The pins inventory and docs (increment 5)

- Four inventory entries, three wired checkers and one recorded
  exclusion, every pin read from `strimizipins` — the single source —
  so the report cannot drift from the pins it reports on. The
  operator release walks the GitHub release listing for
  `strimzi/strimzi-kafka-operator` with the established
  listing-walk machinery and one new spelling: Strimzi tags its
  releases with a plain `X.Y.Z` while every prior walk reads `vX.Y.Z`,
  so the walk's tag parser is now a parameter with two wrappers
  (`newestStableRelease`, `newestStablePlainRelease`) instead of a
  fork. The catalog server image reuses the quay.io same-tag
  machinery wholesale (URL builder, descriptor validation, Accept
  set, anonymous token handshake), reading the pinned
  `opm:v1.73.0` tag's manifest and hashing it against the pin. The
  example's crane pin is the go-containerregistry listing walk
  verbatim (`checkCraneAgainst` with the example's own module and
  version — the two crane pins bump independently, so each carries
  its own entry over the same walk). The bundle and CSV image
  digests are the recorded exclusion: digest-only references with no
  tag to compare, whose comparison sources are the operatorhub.io
  catalog image and the pinned bundle itself — reads the weekly
  check does not make and the regeneration already performs, with
  its own refusal of a CSV version or image map that disagrees with
  the pins.
- Live report 2026-12-01 (exit 0, 16 entries: 6 current, 4 drifted,
  0 unknown, 6 excluded): the release entry reports current — no
  Strimzi release newer than the pin (1.3.2) exists, the listing's
  newest stable being 1.3.1 — and the catalog server image reports
  current, the pinned tag's manifest still hashing to the pinned
  digest. Both crane entries report the same drift
  (go-containerregistry v0.22.1 against the pinned v0.21.5), which
  is the pre-existing CO-proof drift now visible for the example's
  independent copy too — the report is advisory and exit 0 either
  way.
- The example README grew the sections the increment lists
  (proves/does-not with the completed-read rule and the
  one-target-live caveat, prerequisites, pins table, secrets policy
  — none, by design —, `type: route` scope, where real OpenShift
  remains necessary, known limitations) plus the two operational
  warnings the review rounds asked to carry: never delete a node
  pool by itself (it runs the KRaft controller role; a bare deletion
  strands the quorum), and editing a node pool's pod template rolls
  the broker and discards its ephemeral data — which is also why the
  adoption gate refuses pod templates the recipe never renders. The
  root README's pins table, "what is proven", and layout references
  carry the example; docs/maintenance.md carries the bump procedure
  (the bundle, CSV version, Kafka version/image, and catalog server
  image move together; the binding gate makes a bump
  delete-and-recreate by design).
