# 10. Strimzi operator starter — design record (§10)

Condensed from the PLAN.md §10 design record (2026-12-15); § numbering preserved for cross-references. History: docs/agent-worklog/strimzi-operator-starter.md.

## Design

### The bundle source and its pins

- The OperatorHub community feed is the bundle source: the
  `operatorhubio-catalog` CatalogSource the olm layer drops references
  every strimzi-kafka-operator bundle by digest under
  `quay.io/operatorhubio/strimzi-kafka-operator`. Pinned: v1.3.2,
  `@sha256:85796fd7…` (the `strimzi-1.x` channel head), recorded in
  `strimizipins`. The pin is the digest as the catalog itself records
  it, so what the example commits is what OperatorHub ships.
- The bundle image is a single-platform (linux/amd64) Docker v2
  manifest, not a manifest list. This deviates deliberately from the
  CO proof's multi-platform requirement: the bundle image is a content
  source the regeneration tool reads (never executed on any cluster),
  and the tool hash-verifies its manifest against the pin before
  pulling the exact pinned digest. What must run everywhere is
  verified the CO-proof way: every image the CSV carries plus the
  catalog server image is a manifest list carrying linux/amd64 and
  linux/arm64, so the Apple-Silicon live gate is itself an arm64
  proof.
- The OperatorHub strimzi bundle already pins every image by digest:
  `relatedImages` and the operator Deployment's
  `STRIMZI_KAFKA_IMAGES` / `STRIMZI_KAFKA_CONNECT_IMAGES` /
  `STRIMZI_KAFKA_MIRROR_MAKER_2_IMAGES` / `STRIMZI_DEFAULT_*` env
  values all carry `@sha256:` references. The assembly keeps the other
  half of the CO proof's determinism contract: the run refuses before
  anything is applied when any CSV image reference is not an immutable
  digest, extended to the STRIMZI_*_IMAGES env shapes.
- One shared CSV validator (`ValidateManifests`,
  examples/strimzi/catalog) serves the assembly and the regeneration
  tool, so the committed content, the tool's output, and the pin table
  cannot drift apart. Standing rules:
  - Every token of a recognized image env is validated — a
    `version=reference` pair's reference, or the whole value of a
    single-image env — instead of guessing from punctuation.
    Recognized names: OLM's `RELATED_IMAGE_*`, the Strimzi
    `STRIMZI_*IMAGE[S]` envs, and `STRIMZI_DEFAULT_MAVEN_BUILDER`
    (read from the pinned CSV; `relatedImages` also carries it). The
    deployment's init containers are read as well as its containers.
  - The validator refuses a CSV whose STRIMZI_KAFKA_IMAGES map does
    not carry the pin table's Kafka version and image pair.
  - A recognized image env must hold its references as a nonempty
    literal: an env resolving through `valueFrom`, or carrying an
    empty or whitespace-only value, is a refusal naming the env.
    Non-image envs keep their `valueFrom` (the committed CSV reads
    run-time fields through fieldRefs).
  - Map envs are parsed with the delimiters the Strimzi operator
    itself uses: tokenize on commas and whitespace alike, split each
    record at its first `=`, validate every record independently, and
    refuse the delimiters (comma, equals — both illegal in a
    repository name) inside a reference. Single-image env values are
    validated as whole references, never cut at `=`.
- The manifest-list verification a pin must pass is structural: the
  fetched manifest must carry an OCI index or Docker manifest list
  media type, declare schemaVersion 2, and every entry must be a
  well-formed descriptor (a sha256 digest, a concrete-manifest or
  nested-index media type, a positive size). A platform counts only
  when a concrete image manifest carries it — a platform-labeled
  nested index names no image and does not pass as coverage (nested
  indexes remain legal as extra entries). Grounded: quay.io serves
  the strimzi images as OCI indexes and the CO images as Docker
  manifest lists, both with concrete children.
- `internal/crane` holds the shared pinned read path — private
  workspace, isolated credential environment, hash-bound registry
  reads, structural manifest-list verification, pull-then-export
  bundle extraction, committed-manifest writer — used by
  pin-compliance-catalog and pin-strimzi-catalog. The two tools keep
  their own bundle policies: the CO proof's multi-platform
  compare-and-rewrite against the Strimzi tool's single-platform
  verbatim commit.
- The bundle's CSV carries no nodeSelector and no tolerations:
  nothing assumes worker nodes, and the single control-plane node
  with the empty master label schedules it.

### The catalog server

- The catalog server image is
  `quay.io/operator-framework/opm:v1.73.0` (digest-pinned in
  `strimizipins`), the operator-registry release the pinned OLM
  release's own configmap-registry image rides. The
  configmap-operator-registry image publishes no arm64 build; the
  plain opm image is multi-arch and carries `/usr/bin/opm`,
  `/usr/bin/grpc_health_probe`, and busybox `cat`/`sh` under
  `/busybox` with a non-root USER 1001 — one image serves the
  catalog's single file, its ConfigMap delivery, and the gRPC health
  probe.
- The assembled file-based catalog measures ~605 KB against the
  pinned bundle, inside one ConfigMap with ~443 KB of headroom. The
  delivery keeps the CO proof's exact shape: one ConfigMap, one key,
  subPath-mounted as the single file inside an otherwise-empty served
  directory. The size is pinned by test with a 64 KiB headroom
  margin, so a bundle bump that approaches the 1 MiB ConfigMap cap
  fails the bump — the moment to split the delivery — instead of
  failing a run on a cluster.
- The delivery is verifiably bound to the bytes it serves. The
  ConfigMap is `immutable: true` (a changed catalog can only arrive
  as a new object, never an in-place relabel of one a running server
  snapshotted), and the catalog server pod's immutable spec carries
  the assembled stream's SHA-256 (`KIND_OCP_CATALOG_SHA256`), bound
  at creation and uneditable after. The install's binding gate reads
  both before anything is applied and refuses — with the one remedy
  that is always safe, delete and re-create, applying nothing — a
  reused pod whose identity is absent or foreign, a mutable
  ConfigMap, different bytes, or a pod whose ConfigMap is gone. The
  gate closes the gap the CSV-name tie cannot: a same-version bundle
  respin keeps the CSV and Deployment names every wait checks, and a
  subPath mount is a snapshot the kubelet never refreshes, so without
  the gate a re-run could re-apply new bytes under a Ready old server
  and report the old install as converged.
- The both-absent shape — catalog pod and ConfigMap both gone — is
  settled by the install's own OLM objects, not the catalog pair.
  That shape is a fresh cluster, and also a cluster whose catalog was
  deleted out from under a live install (the Subscription stays
  resolved, the CSV Succeeded, the Deployment rolled out, and every
  later wait would be satisfied on names alone). The gate therefore
  reads the Subscription this example renders and the CSV the
  committed catalog publishes — exactly the objects a surviving
  install leaves behind — before allowing the fresh-install shape;
  either one existing is the delete-and-recreate refusal, because an
  install whose catalog is gone can no longer be traced to the bytes
  it resolved from. Both absent is the fresh install and passes; the
  namespaces, CatalogSource, Service, and OperatorGroup a
  half-cleaned cluster still carries are converged by the applies and
  prove nothing either way, and a foreign-named CSV beside a fresh
  install is not adoption — the run's CSV is created by OLM from this
  run's catalog.

### The OLM install

- The operator namespace is `strimzi`, OwnNamespace mode: the
  OperatorGroup, Subscription, and CSV live where the example's Kafka
  workloads will land, and the CSV's STRIMZI_NAMESPACE (which reads
  `olm.targetNamespaces` through a fieldRef) then watches exactly the
  namespace the example shapes. The install's field manager is its
  own (`kind-ocp/strimzi-example`), so its applies own exactly the
  fields they render.
- The catalog server pod names its binaries by absolute path
  (`/usr/bin/opm`, `/usr/bin/grpc_health_probe`) rather than trusting
  a PATH, and `opm serve` needs no `--cache-dir` in v1.73.0 (the
  file-based catalog is served from memory), so the pod needs no
  writable cache volume.
- The Subscription resolution wait is tied to the committed catalog's
  own CSV name, with no fallback: this catalog is self-assembled and
  its single channel entry names exactly the CSV the assembly embeds,
  so the wait requires `status.currentCSV` to name exactly that CSV
  and requires the named CSV to exist (OLM sets `currentCSV` when it
  resolves, then creates the CSV; both orders of arrival are waited
  through). A `currentCSV` naming any other CSV fails the wait naming
  both names rather than installing something adjacent.
- The rollout wait polls Deployment names derived from the validated
  CSV's install strategy, never a hardcoded name: OLM creates the
  CSV's deployments under their CSV-declared names, which carry the
  operator version with dashes
  (`strimzi-cluster-operator-v1.3.2` today, where the CSV itself is
  `strimzi-cluster-operator.v1.3.2`), so a hardcoded name would break
  on every bundle bump. A CSV declaring no deployments, or one with
  an empty name, is refused before the cluster is touched. One
  assembly (`catalog.Assemble`) serves the whole install — the
  delivered stream, the CSV identity the resolution wait requires,
  and the Deployment names the rollout wait polls — so the delivery
  and the waits cannot drift apart.
- A pin bump is delete-and-recreate, not an in-place upgrade, and the
  delivery enforces it from three sides: the ConfigMap is immutable
  (an apply with changed bytes is refused by the API server), the
  binding gate refuses a reused server it cannot bind to the new
  bytes, and the resolution wait refuses a Subscription that resolved
  a different CSV name. The regeneration instructions in the pins
  package and the tool say so; no in-place upgrade support exists or
  is planned.
- Cluster driving goes through the public kindocp façade
  (`config.Resolve` with an empty Env, so no ambient config can
  change what it deploys; `kindocp.New`/`Create`/`Kubeconfig`), while
  the install itself reuses `internal/kube`'s hardened client,
  apply, and wait machinery. Per-cluster installs are sequential, so
  a failure's attribution stays trivial and the clusters stay in
  place.
- The example's `--count` carries `config.DefaultCount` rather than
  a zero sentinel: an explicit `--count 0` is a real zero the ≥2
  guard refuses. Shell quoting reuses `internal/shell.Quote`.

### The pre-apply gates

- The binding gate and the surviving-install read (above) run
  through the preflight's budget before anything is applied; every
  refusal applies nothing at all.
- The install refuses a live Subscription carrying a retained
  `spec.config` (presence only — an empty stanza like a filled one).
  The pinned OLM v0.46.0 injects a Subscription config into the
  operator Deployment it renders (env merged into every container,
  new values replacing the CSV's by name), and the Strimzi image
  maps are env values, so a retained config could make the operator
  run images the committed catalog never vouched for while every
  name-keyed wait reported the committed names. The refusal reports
  the object and the field, never the config's contents (another
  manager's, possibly credential-bearing). Remedy: whoever manages
  the field removes it in place and re-runs, or the demo starts from
  a clean cluster; OLM re-renders the operator Deployment once the
  field is gone.
- The install refuses a live CatalogSource carrying a nonempty
  retained `spec.image`, first among the pre-apply gates (the
  wreckage OLM leaves behind — the example's server deleted — is
  what the delivery gates would otherwise report as their own
  finding). The example's CatalogSource renders no image and
  addresses its own serving Service; the pinned OLM selects its
  image reconciler for a grpc CatalogSource whenever spec.image is
  nonempty, runs its own registry pod from that image — never pinned
  or verified here — and deletes catalog pods by the
  `olm.catalogSource` label the example's serving pod carries. Only
  a nonempty value is refused: the empty string selects the address
  reconciler and changes nothing.

### The rollout wait's runtime-inputs proof

- The rollout wait proves the effective runtime inputs, not just
  rollout status: it requires the Deployment to be rolled out AND to
  carry exactly the pod spec the committed CSV declares — volumes and
  every regular and init container's env, envFrom, volumeMounts, and
  image. An injection from a removed Subscription config stays on
  the Deployment until OLM's next CSV reconcile re-renders it, and a
  direct edit can survive even that reconcile (OLM's ordinary loop
  compares its own spec-hash label, never the live object; its
  reinstall path, taken when it observes the Deployment without
  minimum availability, does re-render); a rollout-only wait would
  report such a cluster converged.
- The comparison is typed end to end: the CSV's deployment spec
  parses through sigs.k8s.io/yaml into `appsv1.DeploymentSpec` (the
  validator, the proof, and the test fixtures share the one typed
  declaration), and the live entries compare directly and in order
  (`apiequality.Semantic` per entry). The expected side is built
  once before the wait polls (a pure function of the committed
  declaration) and models exactly the deltas the live Deployments
  carry over the committed CSV:
  - OLM's `OPERATOR_CONDITION_NAME` env appended after every regular
    container's own entries, into containers only, never init
    containers. The merge's replace-by-name branch is unmodeled (the
    committed CSV declares no such env); a future bundle declaring
    one fails the wait closed until modeled.
  - An omitted env fieldRef's apiVersion defaulted to v1.
  - A configMap volume's defaultMode defaulted to 420.
  - A projected serviceAccountToken's expirationSeconds defaulted
    to 3600.
  A field the apiserver defaults beyond that set makes a converged
  Deployment differ, which fails the wait closed, named — never
  silently forgiven. Branches no current declaration reaches were
  dropped with the separate defaulting helpers; every other
  defaultable field is explicit in the committed CSV or absent from
  it.
- Refusals name the field, the container, and the entry's name —
  never the contents (foreign data) — and carry the in-place remedy
  (whoever manages the field removes it and re-runs, or a clean
  cluster).
- The readiness gate's consumer capture is bounded at 1 MiB (every
  tool call is bounded in time; the capture bounds it in memory), a
  cut capture is refused as an incomplete read, and foreign messages
  are counted, never quoted.

### Topology decisions

- Listener auth is PLAINTEXT, the scope's dev's-choice branch: the
  transport is the shared kind Docker network the clusters already
  trust, and the example creates no host-side or cluster-side
  credentials at all. The trust boundary is documented in the example
  README: the listeners are for synthetic data on a trusted,
  disposable Docker host and network; a kind prefix is not a network
  isolation boundary even though Docker publishes only the
  API-server ports.
- Cross-cluster transport is a `nodeport`-type listener on cluster 1,
  with `advertisedHost` set at run time to the cluster-1
  control-plane node's InternalIP on the kind network, so broker
  advertisement does not depend on the operator's own node-address
  selection. The target Kafka on clusters 2..N listens only
  internally; MirrorMaker 2 dials cluster 1's bootstrap NodePort and
  its own cluster's bootstrap service.
- The proof topic is run-unique per run, so the consumer's comparison
  is exact — exactly this run's messages, nothing from a prior run —
  and re-runs re-prove the gate with their own new messages without
  accumulating state.
- The entity operator (topic/user operators) is not deployed: the
  example shapes no KafkaUser, the topic's lifecycle is the proof's
  own, and one more pod stays off the kind-scale budget. The absence
  is also pin policy: Strimzi's EntityTopicOperator falls back to the
  floating `quay.io/strimzi/operator:latest` when
  `STRIMZI_DEFAULT_TOPIC_OPERATOR_IMAGE` is absent from the operator
  deployment and a Kafka CR enables the topic operator. The pinned
  CSV carries that env at a literal digest
  (`quay.io/strimzi/operator@sha256:55460ee2…`), but the env is the
  CSV's content, not a contract this example controls: any future
  change that enables the entity operator must first re-verify that
  env's literal digest pin in the validated CSV — the workload
  layer's refusal carries that note.

### The workload layer

- The layer is `examples/strimzi/workload`, the olm package's shape:
  fixed-name objects (source Kafka `source`, target `target`, node
  pool `kafka`, MirrorMaker 2 `mirror`, all in the operator
  namespace), one field manager shared with the operator layer
  (`olm.FieldManager`), bounded waits over `internal/kube`'s hardened
  client and poll machinery, and hermetic rendering tests that pin
  the object contract.
- The nodeport listener's NodePorts are pinned constants (32100
  bootstrap, 32101 broker 0), not allocations: the rendering stays a
  pure function of the node address, the targets' MirrorMaker 2 dial
  the same port every run, and a re-run applies the same bytes. A
  collision with a dynamically allocated NodePort fails the Service
  apply loudly instead of drifting. `advertisedHost` is the
  cluster-1 control-plane node's InternalIP resolved at run time
  through the Kubernetes API (IPv4 preferred, IPv6 bracketed);
  `DeploySource` returns the composed bootstrap endpoint so the
  brokers' advertisement and the targets' dial cannot drift apart.
- The Kafka CRs carry `spec.kafka.version` and nothing else the node
  pool owns: the 1.x API moved pod shaping (replicas, storage,
  resources, JVM options) onto `KafkaNodePool` — `spec.kafka` has no
  replicas or storage fields at all — so the kind-scale requests
  (250m CPU, 1Gi memory) and heap (512m) live on the pool, KRaft
  combined mode (`roles: [controller, broker]`, one replica,
  ephemeral storage). The Kafka CR's config pins every replication
  factor to 1 (a single-broker cluster cannot satisfy Kafka's
  defaults), sets `auto.create.topics.enable: false`
  (auto-recreated MM2 internal topics carry the broker default
  `cleanup.policy=delete` and permanently break the worker boot;
  Connect must create them compact), and bounds
  `max.decompressed.message.bytes` at 10 MiB: Kafka 4.3.2 validates a
  record's declared decompressed size (CVE-2026-114349) but the
  default limit is an effectively unlimited ~2 GiB, so the bound must
  be set explicitly. The operator applies the key dynamically with no
  broker roll.
- The Kafka wait reads a fourth thing per poll — the running brokers
  themselves. The pinned operator's reconcile chain writes the pool's
  status (observedGeneration, through updateStatusAsync) and awaits
  that write before it reconciles the listeners, re-renders the pod
  set, rolls, and waits for podsReady; in the window between the
  pool's status write and the pod set's re-render every status is
  green and stale at once (Kafka CR `Ready=True` at its generation,
  the pool observed at its new generation, the pod set still at its
  previous generation with `pods`=`currentPods`=`readyPods`, the old
  broker still serving the previous settings). The wait therefore
  lists the pool's pods by the label selector the pool's status
  reports and requires exactly `spec.replicas` of them, each Ready,
  each running the rendered pool's JVM heap (`KAFKA_HEAP_OPTS`) and
  resource requests, compared as quantities so a value's spelling
  cannot fake a match. The rendered pool is the comparison's source
  of truth, never the live pool: a live-pool field the run does not
  render (an independently managed integer resource limit, valid per
  the CRD's int-or-string quantities) can never hold the wait, while
  a live pool drifted from the render after the apply still does —
  the wait serves this run's deployment. A ready broker already
  running the rendered settings satisfies the read with no roll
  demanded. For other pool settings (storage, roles) the pod set's
  counts gate only after the operator has re-rendered the pod set —
  before that re-render the counts describe the previous revision.
  Single broker + ephemeral storage produce Warning conditions beside
  Ready (Strimzi's own notice that a restart loses messages) —
  expected for a disposable demo; the readiness signal is Ready, not
  Warnings.
- MirrorMaker 2's wait stays on its CR alone (it owns no pools). Its
  Connect version is the pins package's Kafka version, resolved
  through the CSV's pinned STRIMZI_KAFKA_MIRROR_MAKER_2_IMAGES map —
  the operator errors on an unmapped version rather than floating, so
  a version-pin drift fails loudly at the Ready wait. Its internal
  topics live on its own single-broker target at replication factor 1
  (the Connect worker's three storage topics through
  `spec.target.config`, the mirrored topics and the offset-syncs
  topic through the source connector's config), with the offset-syncs
  topic pinned to `offset-syncs.topic.location: target`: Kafka's
  default writes it on the source cluster named for the target alias
  (`mm2-offset-syncs.target.internal`), which every target's
  connector would share at N>2 even though their target offsets are
  independent. The source connector's topic refresh is 10 s because
  the readiness gate's run-unique topic is created after the workload
  is Ready — the operator's 600 s default would make the gate wait
  ten minutes for a topic the connector can discover in seconds.
- The refused-spec-field table (examples/strimzi/workload/gate.go) is
  one source of truth for the adoption gate and the render invariant,
  its set read from the committed CRDs, not memory:
  - Kafka: `spec.kafka.image` and `spec.kafka.brokerRackInitImage`
    (overrides that take precedence over the version→digest maps the
    committed CSV pins), the operand stanzas `spec.entityOperator`
    (presence is the enabling — an empty stanza is refused like a
    filled one), `spec.cruiseControl`, `spec.kafkaExporter`, and the
    pod template `spec.kafka.template.pod` refused whole (pod-template
    volumes that mount an OCI image are copied into the generated
    pods).
  - MirrorMaker 2: `spec.image`, `spec.clientRackInitImage`, and
    `spec.template.pod` refused whole. `template.buildPod` carries
    image-accepting volumes, but this CRD version has no `spec.build`
    at all, so it stays outside the table with the build feature it
    belongs to.
  - KafkaNodePool: its pod template `spec.template.pod` alone — the
    CRD carries no image-override field of its own. The container
    templates carry only env, securityContext, and volumeMounts on
    every kind, so no image can arrive through a container template.
- The render invariant (no rendered object carries a refused path) is
  pinned directly by the rendering tests: the renders are this
  package's own static content and the forbidden fields cannot come
  from CLI input, so no production self-check runs at deploy time.
  Both armor faces share the one table, so the render invariant and
  the live policy cannot drift apart.
- The adoption gate — the table's one production face — reads the
  live Kafka and MirrorMaker 2 objects a run is about to apply onto
  and refuses any refused path before the first apply: a server-side
  apply owns exactly the fields its render carries, so a field
  another manager left survives the apply untouched. Reading the live
  object rather than a merged dry-run is deliberate: the render
  carries none of the refused paths and no revision of this example
  ever rendered them, so no live occurrence is a field this run's
  apply would remove, and the hardened client keeps a single apply
  path. The gate also lists the node pools by the `strimzi.io/cluster`
  label — the same selector the pinned reconciler uses — and refuses
  every pool name this run does not render, whether or not the live
  Kafka exists (a labeled pool exists independently of the Kafka CR
  and is adopted by the first run that creates the Kafka). Pools
  labeled for another Kafka never match the selector and are not the
  run's to judge. Benign foreign fields on the pool (an independently
  managed limit) are preserved and never read. The guard reads no CSV
  at all: the catalog validator already vets every image-carrying CSV
  env as literal digest references.
- Every retained-path refusal carries one remedy: whoever manages the
  stanza removes it in place and re-runs, or the demo starts from a
  clean cluster (`kind-ocp delete`). Never delete a node pool or the
  Kafka object bare — the pool runs the KRaft controller role, and a
  bare deletion strands the quorum (the dynamic voter set keeps the
  departed voter; the single remaining voter cannot reach majority;
  recovery is deleting the whole Kafka and re-running).
- Hermetic rendering tests pin the contract without a cluster: the
  source's cross-cluster listener (PLAINTEXT nodeport, the advertised
  node address, the pinned NodePorts, single-broker config), the
  target's internal-only listener, the kind-scale pools, MM2's
  single-replication shape, version pin, and per-target offset-syncs
  location, the exposure invariants (every listener internal or
  nodeport; no object kind but Kafka, KafkaNodePool,
  KafkaMirrorMaker2), the render invariant, and the readiness readers
  (the status-write window, a broker on old settings, a drifted
  request, the no-roll acceptance, the integer-limit acceptance).
  Tests decode rendered objects through apimachinery's JSON — the
  dynamic client's own decode, where integral numbers arrive as
  int64 — so number assertions read the shape the waits observe. A
  non-string request fails the deploy loudly before any wait (a
  renderer bug); a non-string heap is skipped where the request fails
  loudly because the CRDs differ (jvmOptions -Xms/-Xmx are plain
  type:string fields the API server rejects at apply time, while
  requests are x-kubernetes-int-or-string).

### The readiness gate

- The gate is `examples/strimzi/proof`, the recipe's proof layer over
  the workload layer. `Produce` mints one run's identity — a
  run-unique topic (`gate-<unix>-<crypto/rand hex>`) and a bounded
  set of five run-unique single-line synthetic messages derived from
  it — creates the topic explicitly on the source (`--if-not-exists`;
  auto-creation is off on every broker this example renders, so a
  producer alone cannot bring a topic into being) and produces the
  messages through the source's internal listener. `Consume` then
  waits, bounded, until a consumer reading one target cluster's own
  Kafka — that cluster's own bootstrap service, from the beginning,
  under the mirrored name `<source alias>.<topic>` — receives exactly
  this run's messages, but only from a call that completed: the
  consumer's own idle exit (`--timeout-ms`) is the tool's normal
  end-of-read path and ends a completed call with exit 0, so a call
  that failed or was cut off is not a read — its output proves
  nothing however much of it arrived, and the wait's failure names
  the call's cause. Every message present, nothing foreign.
  Duplicates collapse (a rebalance can re-print a line); a foreign
  message fails the proof naming it; the timeout names the messages
  still missing.
- The proof drives the Kafka the workloads serve with the Kafka CLI
  tools the broker image carries (`/opt/kafka/bin/kafka-topics.sh`,
  `kafka-console-producer.sh`, `kafka-console-consumer.sh`, by
  absolute path — the broker pod's PATH is not the example's to
  assume), run in the broker pod itself through the Kubernetes exec
  subresource: zero cluster objects left behind, the pinned image
  already running the broker, direct argument passing (argv, no
  shell), every call bounded. The exec transport is SPDY over the
  exec subresource through client-go's
  `NewSPDYExecutorRejectRedirects` built from the same hardened
  `rest.Config` the reads use, with one deliberate divergence from
  client-go's own `RoundTripperFor`: the SPDY round tripper reads the
  upgrade response off the raw connection with no deadline, and
  `StreamWithContext` does not select on the context until that
  negotiation returns, so an API server that accepts the exec request
  and then stalls would outlive every bound. The transport therefore
  dials through a `DialContext` of its own that returns connections
  bound to the request's context — the context closes the connection,
  which ends the read at the bound. TLS verification is unchanged
  (the kubeconfig's own CA and client certificate; a config with no
  TLS material gets an empty config — system roots — never an
  unverified one). The broker pod is the one the workload layer's
  node pool reports (`workload.BrokerPods`, the same read the Kafka
  wait verifies brokers with), and a cluster without the workload
  layer is refused in seconds naming the layer, not at a wait's
  timeout. The bootstrap addresses are the workload layer's own
  `SourceBootstrapService`/`TargetBootstrapService` and the mirrored
  prefix the render's `MirrorSourceAlias` — one source of truth.
- Every budget is fixed and every call is bounded: each produce-side
  tool call carries a 2-minute deadline; each consume attempt is a
  fresh consumer exec with the console consumer's own idle exit
  (`--timeout-ms 10000`) under a 1-minute outer bound that catches a
  hang; the whole per-target wait is 5 minutes over the shared
  `WaitForCondition` poll machinery. A fresh exec is a fresh consumer
  group reading the topic from the beginning, so retries are
  idempotent full reads. The gate's only residue is the run's topics
  and consumer groups, both removed by `kind-ocp delete` with the
  cluster.
- Hermetic proof: a fake execer replaces the SPDY boundary no fake
  apiserver can speak, and the scenario tests pin every tool call's
  argv, the producer's stdin (exactly this run's messages), the
  retry-until-complete shape, duplicate tolerance, the foreign-message
  refusal, the missing-messages timeout, the completed-read rule, and
  the per-call bound (a never-exiting consumer is cut at the call
  budget and the wait still ends at its own). The two abstracted
  boundaries each get their own test against a real client path: the
  broker-pod discovery runs against a fake apiserver (including a
  withheld-response server proving the discovery bound), and the exec
  transport runs against HTTP servers that pin the real request
  (POST on the exec subresource, the direct argv, the kafka
  container, the SPDY upgrade headers) and its bounds — a withheld
  upgrade is refused at the call's own bound, a redirect refused.
  Payload fidelity is table-tested: the consumer's stdout lines are
  payloads with nothing normalized away — a blank line is a blank
  payload and a carriage return is payload bytes — so nothing foreign
  can be normalized into matching this run's messages or into
  vanishing.

### The pins inventory

- Four inventory entries, three wired checkers and one recorded
  exclusion, every pin read from `strimizipins` — the single source —
  so the report cannot drift from the pins it reports on. The
  operator release walks the GitHub release listing for
  `strimzi/strimzi-kafka-operator` with the established listing-walk
  machinery; Strimzi tags its releases with a plain `X.Y.Z` while
  every prior walk reads `vX.Y.Z`, so the walk's tag parser is a
  parameter with two wrappers (`newestStableRelease`,
  `newestStablePlainRelease`). The catalog server image reuses the
  quay.io same-tag machinery wholesale (URL builder, descriptor
  validation, anonymous token handshake), reading the pinned
  `opm:v1.73.0` tag's manifest and hashing it against the pin. The
  example's crane pin is the go-containerregistry listing walk
  verbatim; the two crane pins bump independently, so each carries
  its own entry over the same walk. The bundle and CSV image digests
  are the recorded exclusion: digest-only references with no tag to
  compare, whose comparison sources are the operatorhub.io catalog
  image and the pinned bundle itself — reads the weekly check does
  not make and the regeneration already performs, with its own
  refusal of a CSV version or image map that disagrees with the pins.
- The example README carries the standing sections: proves/does-not
  with the completed-read rule and the one-target-live caveat,
  prerequisites, pins table, secrets policy (none, by design),
  `type: route` scope (where real OpenShift remains necessary), known
  limitations, plus two operational warnings: never delete a node
  pool by itself (it runs the KRaft controller role; a bare deletion
  strands the quorum), and editing a node pool's pod template rolls
  the broker and discards its ephemeral data — which is also why the
  adoption gate refuses pod templates the recipe never renders.
- docs/maintenance.md carries the bump procedure: the bundle, CSV
  version, Kafka version/image, and catalog server image move
  together; the binding gate makes a bump delete-and-recreate by
  design; `make test` runs between the regeneration and the cluster
  re-create (only the catalog assembly test proves the regenerated
  stream fits its ConfigMap's 1 MiB bound with headroom).

## Open items

- None recorded. The crane pin was reassessed and bumped to v0.22.1
  (2026-12-04); the GO-2026-6865 advisory still has no reachable path
  in this use (gzip-only reads).
