# 10. Strimzi operator starter — design record (§10)

History: docs/agent-worklog/strimzi-operator-starter.md. §10
numbering kept for cross-references.

## Design

### The bundle source and its pins

- The bundle source is the OperatorHub community feed: the
  `operatorhubio-catalog` CatalogSource references the
  strimzi-kafka-operator bundle by digest under
  `quay.io/operatorhubio/strimzi-kafka-operator` — v1.3.2,
  `@sha256:85796fd7…` (the `strimzi-1.x` channel head), recorded in
  `strimizipins` as the digest the catalog itself records, so what
  the example commits is what OperatorHub ships.
- The bundle image is single-platform (linux/amd64) on purpose: it
  is a content source the regeneration tool reads, never executed
  on any cluster, and hash-verified against the pin before pulling.
  Everything that must run everywhere — every image the CSV carries
  plus the catalog server image — is a manifest list with
  linux/amd64 and linux/arm64, so the Apple-Silicon live gate is
  itself an arm64 proof.
- Determinism contract: the run refuses before anything is applied
  when any CSV image reference — `relatedImages`, the Deployment's
  STRIMZI_* env values, init containers included — is not an
  immutable digest.
- One shared CSV validator (`ValidateManifests`,
  examples/strimzi/catalog) serves the assembly and the
  regeneration tool, so committed content, tool output, and the pin
  table cannot drift apart. Its standing refusals: a recognized
  image env (OLM's `RELATED_IMAGE_*`, the Strimzi `STRIMZI_*IMAGE[S]`
  envs, `STRIMZI_DEFAULT_MAVEN_BUILDER`) must hold every reference
  as a nonempty literal digest — `valueFrom`, empty, or
  whitespace-only is refused; map envs are parsed with the
  Strimzi operator's own delimiters (tokenize on commas and
  whitespace, split at first `=`, refuse delimiters inside a
  reference); a CSV whose STRIMZI_KAFKA_IMAGES map lacks the pin
  table's Kafka version and image pair is refused. Non-image envs
  keep their `valueFrom`.
- Manifest-list verification is structural: an OCI index or Docker
  manifest list, schemaVersion 2, every entry a well-formed
  descriptor. A platform counts as covered only when a concrete
  image manifest carries it — a platform-labeled nested index names
  no image and does not pass.
- `internal/crane` holds the shared pinned read path (isolated
  credential environment, hash-bound reads, structural
  verification, committed-manifest writer) for
  pin-compliance-catalog and pin-strimzi-catalog; the two tools
  keep their own bundle policies (multi-platform compare-and-rewrite
  vs single-platform verbatim commit).
- The CSV carries no nodeSelector and no tolerations: nothing
  assumes worker nodes, and the single control-plane node schedules
  it.

### The catalog server

- The catalog server image is `quay.io/operator-framework/opm:v1.73.0`
  (digest-pinned in `strimizipins`): the OLM release's own
  configmap-registry image publishes no arm64 build, while the plain
  opm image is multi-arch and serves the catalog file, the ConfigMap
  delivery, and the gRPC health probe from one image.
- The assembled catalog (~605 KB) fits one ConfigMap with headroom,
  and the size is pinned by test with a 64 KiB margin — a bundle
  bump approaching the 1 MiB ConfigMap cap fails the bump (the
  moment to split the delivery) instead of failing a run on a
  cluster.
- The delivery is bound to the bytes it serves: the ConfigMap is
  `immutable: true`, and the server pod's spec carries the assembled
  stream's SHA-256 (`KIND_OCP_CATALOG_SHA256`). The binding gate
  reads both before anything is applied and refuses — with the one
  always-safe remedy, delete and re-create — a reused or foreign
  pod, a mutable ConfigMap, different bytes, or a pod whose
  ConfigMap is gone. The gate is needed because a same-version
  bundle respin keeps the CSV and Deployment names every wait
  checks, and a subPath mount is a snapshot the kubelet never
  refreshes: without the gate a re-run could re-apply new bytes
  under a Ready old server and report the old install as converged.
- The both-absent shape (catalog pod and ConfigMap gone) is settled
  by the install's own OLM objects: a Subscription or CSV left
  behind means a surviving install whose every name-keyed wait would
  be satisfied on names alone, so the gate requires both to be
  absent before allowing the fresh-install shape. A foreign-named
  CSV beside a fresh install is not adoption — the run's CSV is
  created by OLM from this run's catalog.

### The OLM install

- The operator namespace is `strimzi`, OwnNamespace mode: the CSV's
  STRIMZI_NAMESPACE reads `olm.targetNamespaces` through a fieldRef
  and watches exactly where the Kafka workloads land. The install's
  field manager is its own (`kind-ocp/strimzi-example`).
- The Subscription resolution wait is tied to the committed
  catalog's own CSV name with no fallback: `status.currentCSV` must
  name exactly the CSV the assembly embeds, and a name naming
  anything else fails the wait naming both names rather than
  installing something adjacent.
- The rollout wait derives Deployment names from the validated CSV's
  install strategy, never a hardcoded name: OLM creates them under
  CSV-declared names carrying the operator version with dashes, so a
  hardcoded name would break on every bundle bump. One assembly
  (`catalog.Assemble`) serves delivered stream, CSV identity, and
  Deployment names, so delivery and waits cannot drift apart.
- A pin bump is delete-and-recreate, not an in-place upgrade,
  enforced from three sides: the immutable ConfigMap (changed bytes
  refused by the API server), the binding gate (refuses a reused
  server it cannot bind to new bytes), and the resolution wait
  (refuses a Subscription that resolved a different CSV name). No
  in-place upgrade support exists or is planned.
- Cluster driving goes through the public kindocp façade
  (`config.Resolve` with an empty Env, so no ambient config changes
  what it deploys) while the install reuses `internal/kube`'s
  hardened client and wait machinery. Per-cluster installs are
  sequential, so failure attribution stays trivial.
- `--count` carries `config.DefaultCount` rather than a zero
  sentinel: an explicit `--count 0` is a real zero the ≥2 guard
  refuses.

### The pre-apply gates

- The binding gate and the surviving-install read run through the
  preflight's budget; every refusal applies nothing at all.
- The install refuses a live Subscription carrying a retained
  `spec.config` (presence only): the pinned OLM v0.46.0 injects it
  into the operator Deployment's env, and the Strimzi image maps are
  env values — a retained config could make the operator run images
  the committed catalog never vouched for while every name-keyed
  wait reported the committed names. The refusal reports the object
  and the field, never the config's contents (possibly
  credential-bearing). Remedy: remove the field in place and re-run,
  or start from a clean cluster.
- The install refuses a live CatalogSource carrying a nonempty
  retained `spec.image`, first among the pre-apply gates: the pinned
  OLM then runs its own registry pod from that image — never pinned
  or verified here — and deletes catalog pods by the
  `olm.catalogSource` label the example's serving pod carries. Only a
  nonempty value is refused; the empty string selects the address
  reconciler and changes nothing.

### The rollout wait's runtime-inputs proof

- The rollout wait proves the effective runtime inputs, not just
  rollout status: the Deployment must be rolled out AND carry
  exactly the pod spec the committed CSV declares. An injection from
  a removed Subscription config or a direct edit can survive OLM's
  reconciles (its loop compares its own spec-hash label, never the
  live object); a rollout-only wait would report such a cluster
  converged.
- The comparison is typed end to end, and the expected side models
  exactly the deltas the live Deployments carry over the committed
  CSV (OLM's `OPERATOR_CONDITION_NAME` env appended into regular
  containers only; defaulted fieldRef apiVersion, defaultMode, and
  token expirationSeconds). A field the apiserver defaults beyond
  the modeled set — or an OLM merge branch the committed CSV does
  not exercise — fails the wait closed, named, never silently
  forgiven.
- Refusals name the field, the container, and the entry's name,
  never the contents (foreign data). The readiness gate's consumer
  capture is bounded at 1 MiB; a cut capture is refused as an
  incomplete read, and foreign messages are counted, never quoted.

### Topology decisions

- Listener auth is PLAINTEXT: the transport is the shared kind
  Docker network the clusters already trust, and the example creates
  no credentials at all. The trust boundary is documented in the
  example README — synthetic data on a trusted, disposable host; a
  kind prefix is not a network isolation boundary.
- Cross-cluster transport is a `nodeport`-type listener on cluster 1
  with `advertisedHost` set at run time to the cluster-1
  control-plane node's InternalIP, so broker advertisement does not
  depend on the operator's own node-address selection. The target
  Kafka on clusters 2..N listens only internally.
- The proof topic is run-unique per run, so the consumer's
  comparison is exact and re-runs re-prove the gate without
  accumulating state.
- The entity operator is not deployed: the example shapes no
  KafkaUser, and one more pod stays off the kind-scale budget. The
  absence is also pin policy — Strimzi's EntityTopicOperator falls
  back to the floating `quay.io/strimzi/operator:latest` when
  `STRIMZI_DEFAULT_TOPIC_OPERATOR_IMAGE` is absent and a Kafka CR
  enables the topic operator. The pinned CSV carries that env at a
  literal digest, but the env is the CSV's content, not a contract
  this example controls: any change that enables the entity operator
  must first re-verify that literal pin.

### The workload layer

- The layer is `examples/strimzi/workload`, the olm package's shape:
  fixed-name objects, one field manager shared with the operator
  layer, bounded waits over `internal/kube`'s hardened client, and
  hermetic rendering tests that pin the object contract.
- The nodeport listener's NodePorts are pinned constants (32100
  bootstrap, 32101 broker 0), not allocations: the rendering stays a
  pure function of the node address, targets dial the same port
  every run, and a collision fails the Service apply loudly instead
  of drifting. `advertisedHost` is resolved at run time through the
  Kubernetes API, and `DeploySource` returns the composed bootstrap
  endpoint so the brokers' advertisement and the targets' dial
  cannot drift apart.
- The Kafka CRs carry `spec.kafka.version` and nothing else the node
  pool owns: the 1.x API moved pod shaping onto `KafkaNodePool`
  (`spec.kafka` has no replicas or storage fields), so the
  kind-scale requests and heap live on the pool. Three config pins
  are load-bearing: every replication factor is 1 (a single-broker
  cluster cannot satisfy Kafka's defaults);
  `auto.create.topics.enable: false` (auto-recreated MM2 internal topics carry broker-default
  `cleanup.policy=delete` and permanently break the worker boot;
  Connect must create them compact); and
  `max.decompressed.message.bytes` bounded at 10 MiB (Kafka
  validates a record's declared decompressed size, CVE-2026-114349,
  but the default limit is an effectively unlimited ~2 GiB).
- The Kafka wait reads the running brokers as well as statuses: in
  the window between the pool's status write and the pod set's
  re-render, every status is green and stale at once, so the wait
  requires exactly `spec.replicas` Ready pods — each running the
  rendered pool's heap and requests, compared as quantities. The
  rendered pool, never the live pool, is the comparison's source of
  truth: a live-pool field the run does not render can never hold
  the wait. Warning conditions beside Ready are expected for a
  disposable single-broker cluster; the readiness signal is Ready.
- MirrorMaker 2's wait stays on its CR alone. Its Connect version
  resolves through the CSV's pinned STRIMZI_KAFKA_MIRROR_MAKER_2_IMAGES
  map — an unmapped version makes the operator error rather than
  float, so version-pin drift fails loudly at the Ready wait. The
  offset-syncs topic is pinned to
  `offset-syncs.topic.location: target` (Kafka's default writes it
  on the source cluster named for the target alias, which every
  target's connector would share at N>2 even though their offsets
  are independent), and the source connector's topic refresh is
  10 s (the gate's run-unique topic is created after Ready; the
  600 s default would make the gate wait ten minutes).
- The refused-spec-field table (examples/strimzi/workload/gate.go)
  is one source of truth for the adoption gate and the render
  invariant, its set read from the committed CRDs, not memory:
  Kafka `spec.kafka.image`, `spec.kafka.brokerRackInitImage` (they
  override the version→digest maps the CSV pins), `spec.entityOperator`,
  `spec.cruiseControl`, `spec.kafkaExporter`, and
  `spec.kafka.template.pod` (presence is the enabling — an empty
  stanza refuses like a filled one); MirrorMaker 2 `spec.image`,
  `spec.clientRackInitImage`, `spec.templates.pod`; KafkaNodePool
  `spec.template.pod`.
- The render invariant (no rendered object carries a refused path)
  is pinned by the rendering tests, with no production self-check
  at deploy time — the renders are static content and the forbidden
  fields cannot come from CLI input. Both armor faces share the one
  table, so the render invariant and the live policy cannot drift.
- The adoption gate — the table's production face — refuses any
  refused path on the live objects before the first apply: a
  server-side apply owns exactly the fields its render carries, so a
  field another manager left survives untouched. It also refuses
  every node pool the run does not render, listed by the
  `strimzi.io/cluster` label (the pinned reconciler's own selector;
  a labeled pool is adopted by the first run that creates the
  Kafka). The guard reads no CSV — the catalog validator already
  vets every image-carrying CSV env.
- Every retained-path refusal carries one remedy: remove the stanza
  in place and re-run, or start from a clean cluster
  (`kind-ocp delete`). Never delete a node pool or the Kafka object
  bare — the pool runs the KRaft controller role, and a bare
  deletion strands the quorum.
- Hermetic rendering tests pin the contract without a cluster,
  including the readiness readers (the status-write window, a
  drifted broker, the no-roll acceptance) and decode through
  apimachinery's JSON so number assertions read the shape the waits
  observe.

### The readiness gate

- The gate is `examples/strimzi/proof`. `Produce` mints a run-unique
  topic and five run-unique messages, creates the topic explicitly
  (auto-creation is off on every broker this example renders), and
  produces through the source's internal listener. `Consume` waits,
  bounded, until a consumer on a target cluster's own Kafka receives
  exactly this run's messages — but only from a call that completed:
  the console consumer's own idle exit (`--timeout-ms`) ends a
  completed call with exit 0, so a call that failed or was cut off
  is not a read, its output proves nothing, and the wait's failure
  names the call's cause. Duplicates collapse; a foreign message
  fails the proof naming it; the timeout names the messages still
  missing.
- The proof drives the brokers' own pinned image through the
  Kubernetes exec subresource — zero cluster objects left behind,
  argv with no shell, every call bounded, tools by absolute path.
  One transport hazard is handled deliberately: client-go's SPDY
  round tripper reads the upgrade response off the raw connection
  with no deadline and `StreamWithContext` does not select on the
  context until that negotiation returns, so a stalling API server
  would outlive every bound. The transport dials through its own
  `DialContext` that returns connections bound to the request's
  context. TLS verification is unchanged (a config with no TLS
  material gets an empty config, never an unverified one). The
  broker pod is the one the workload layer's `BrokerPods` read
  reports, and a cluster without the workload layer is refused in
  seconds naming the layer.
- Every budget is fixed: 2-minute produce calls, per-attempt
  consume execs under a 1-minute outer bound, a 5-minute per-target
  wait. A fresh exec is a fresh consumer group reading from the
  beginning, so retries are idempotent full reads. The gate's only
  residue is the run's topics and consumer groups, removed by
  `kind-ocp delete`.
- Hermetic proof tests replace the SPDY boundary with a fake execer
  and pin every refusal path, the completed-read rule, the
  per-call bound, and payload fidelity — consumer stdout lines are
  payloads with nothing normalized away, so nothing foreign can be
  normalized into matching or into vanishing.

### The pins inventory

- Four inventory entries, three wired checkers and one recorded
  exclusion, every pin read from `strimizipins` so the report cannot
  drift from the pins it reports on. The Strimzi release walk is
  parameterized because Strimzi tags plain `X.Y.Z` where every prior
  walk reads `vX.Y.Z`. The two crane pins bump independently, so
  each carries its own entry. The bundle and CSV image digests are
  the recorded exclusion: digest-only references with no tag to
  compare, whose comparison the regeneration already performs with
  its own refusal of a CSV version or image map that disagrees with
  the pins.
- The example README carries the standing sections (proves/
  does-not, prerequisites, pins table, secrets policy, `type: route`
  scope, known limitations) plus the two operational warnings: never
  delete a node pool by itself (it strands the KRaft quorum), and
  editing a pool's pod template rolls the broker and discards its
  ephemeral data — also why the adoption gate refuses pod templates
  the recipe never renders.
- docs/maintenance.md carries the bump procedure: the bundle, CSV
  version, Kafka version/image, and catalog server image move
  together; the binding gate makes a bump delete-and-recreate by
  design; `make test` runs between the regeneration and the cluster
  re-create (only the catalog assembly test proves the regenerated
  stream fits the ConfigMap's 1 MiB bound).

## Open items

- None recorded. The crane pin carries GO-2026-6865 with no
  reachable path in this use (gzip-only reads).
