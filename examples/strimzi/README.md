# Strimzi operator starter (example)

A recipe for a workload unrelated to StackRox and the Compliance
Operator, proving the kind-ocp substrate serves the general
OCP-reliant audience: N (default 2) OCP-like kind clusters, the
Strimzi Kafka operator installed on every one through OLM from the
example's own pinned community catalog, a source Kafka on cluster 1,
and on every cluster 2..N a target Kafka plus one MirrorMaker 2
replicating topics from the source across the clusters' shared kind
network — Kafka's own multi-cluster shape, on the same cross-cluster
transport the StackRox example's Sensors use. Every run ends with
the readiness gate: a run-unique topic and a bounded set of
run-unique synthetic messages produced on cluster 1's source Kafka,
and a consumer on every target cluster reading exactly that run's
messages from that cluster's own Kafka — the end-to-end proof that
replication works, re-proven with fresh messages by every re-run.

The design record is `docs/PLAN.md` §10; the roadmap item and its
increment checklist are §7.

## Prerequisites

- Docker (a running daemon; on macOS with Docker Desktop see the
  [macOS pitfalls](../../docs/troubleshooting.md#macos-pitfalls) for
  the `DOCKER_HOST` and buildx notes).
- Network access to the image registries the pins name (quay.io).
- A Go toolchain, to run the example from a checkout:

```
go run -buildvcs=true ./examples/strimzi [--prefix <p>] [--count <n>] [--state-root <r>]
```

`-buildvcs=true` stamps the running build's kind-ocp version into the
clusters' state records, so a later verify can name a creator/verifier
version skew (see the [StackRox example's
note](../stackrox/README.md#run)).

`--count` must be at least 2: the example puts the source Kafka on
cluster 1 and replicates to clusters 2..N, so a single cluster cannot
carry the topology.

The example creates the prefix's clusters itself (full profile, the
façade's own create-or-reconcile) and installs everything on top. It
creates no credentials at all. Re-running converges: the applies are
server-side applies of the same content, and the waits are already
satisfied — and the readiness gate runs on every re-run with its own
new topic and messages, so a converged cluster is re-proven, not
merely re-observed. The gate's messages are synthetic bytes the run
itself mints; the listeners are PLAINTEXT (see below), so nothing
real may ever ride them.

A reused cluster passes an adoption gate before any workload apply,
per cluster and ahead of that cluster's own apply — not as one
transaction across them: a live Kafka, MirrorMaker 2, or node pool
carrying a field another manager owns (an image override, an operand
stanza, a pod template the recipe never renders) is refused rather
than reported as converged, and so is a foreign node pool labeled for
the run's Kafka. The remedy is whoever manages the stanza removing it
in place, or starting from a clean disposable cluster — never
deleting the object (see the warnings below). The install carries the
same gates one layer down, both before anything is applied: a live
CatalogSource carrying a `spec.image` the recipe's CatalogSource does
not render is refused, because the recipe serves committed catalog
bytes through its own pod and points `spec.address` at it — a
retained image makes OLM run its own registry pod from content this
repo never pinned, while deleting catalog pods by the
`olm.catalogSource` label the recipe's server carries; and a live
Subscription carrying a `spec.config` the recipe's Subscription does
not render is refused because OLM injects a Subscription config into
the operator Deployment it renders — replacing the CSV's env values
by name (the Strimzi image maps are such values) and injecting
envFrom sources, volumes, and volume mounts beside them — so the
retained field is the one bypass of every pin the install's waits
check. The refusals name the object and the field, never the
retained contents.

## Security boundary: PLAINTEXT listeners

Listener auth is PLAINTEXT throughout — the source's internal and
cross-cluster listeners, the targets' internal listeners, and every
MirrorMaker 2 connection. That is acceptable **only for synthetic
data on a trusted, disposable Docker host and network**: every
listener accepts unauthenticated traffic from anything that can reach
it, and the example creates no credentials at all.

A kind prefix is **not** a network isolation boundary. All clusters
on one Docker daemon share the `kind` network, so every cluster (and
every workload on it) can reach every other cluster's NodePorts —
that reachability is what the example replicates over. Docker
publishing only the API-server ports to the host limits what the
*host* sees; it does not partition the clusters from each other. Do
not point this recipe at data you care about, and do not run it
beside untrusted tenants on the same daemon.

One bound is set beyond the trust boundary itself: the brokers cap
`max.decompressed.message.bytes` at 10 MiB, because Kafka 4.3.2
validates a record's declared decompressed size against that limit
(CVE-2026-114349) but leaves it effectively unlimited (~2 GiB) by
default. The cap keeps a producer on the shared network from
OOM-killing a broker with one compressed batch; it is defense in
depth, not a reason to run untrusted producers against these
listeners.

## What the run proves — and what it does not

Proven, end to end: the operator installed through OLM from exactly
the committed catalog bytes on every cluster, the operator
Deployment running exactly the runtime inputs the committed CSV
declares — every container's image, env, envFrom, and volume mounts,
and the pod spec's volumes (the rollout wait compares the live
Deployment against the CSV's own declaration, so a Subscription-config
override — injected, or injected and then removed — or a directly
patched image cannot pass as a converged rollout), every workload
Ready, and cross-cluster replication — a
topic created on cluster 1's source Kafka, five synthetic messages
produced through its internal listener, and exactly those messages
read back from every target cluster's own Kafka under the mirrored
name `source.<topic>`, which is possible only if MirrorMaker 2
replicated them over the shared kind network. A partial read never
passes (the gate compares the full set), a foreign message never
passes (the comparison is exact, and the failure counts foreign
messages without quoting their contents), and only a consumer call
that completed counts as a read.

Not proven: anything needing real OpenShift — see
[where real OpenShift remains necessary](#where-real-openshift-remains-necessary).
With the default `--count 2` there is one target cluster; the
per-target consume loop itself is shape-tested hermetically, and the
live proof on this repository's development runs covers the
one-target topology.

The run prints what it proved — the run-unique topic, the message
count, and which cluster's Kafka the messages were read back from —
plus the exact cleanup command for its prefix and state root; the
shape is:

```
kind-ocp delete --config '' --prefix <p> --state-root <r>
```

Failures exit non-zero naming the cluster, the phase, and the cause,
and leave the clusters in place for debugging.

## Pins and determinism

Every external input is pinned, and the pins live in
`examples/strimzi/strimizipins` — the same values the example
enforces and `make check-pins` reports on:

| Input | Pin |
|---|---|
| OperatorHub community bundle | `quay.io/operatorhubio/strimzi-kafka-operator@sha256:85796fd7…` (its `/manifests` content is committed under `examples/strimzi/catalog/manifests`) |
| Operator / CSV version | `1.3.2` |
| Kafka version and image | `4.3.2`, `quay.io/strimzi/kafka@sha256:bc23e15a…` (the digest the pinned CSV's image map carries) |
| Catalog server image | `quay.io/operator-framework/opm:v1.73.0@sha256:e5a62206…` |
| Regeneration crane | `go-containerregistry/cmd/crane v0.22.1` |

The committed catalog manifests are regenerated by
`make pin-strimzi-catalog`: the tool hash-verifies the bundle's
manifest against its pin, refuses any CSV image reference that is not
an immutable digest, and verifies every image the CSV carries plus
the catalog server image is a multi-arch manifest list (linux/amd64
and linux/arm64 — the example runs on Apple Silicon) before it
writes. An unchanged-pin re-run is byte-identical. Bump procedures
are in [docs/maintenance.md](../../docs/maintenance.md); the weekly
staleness report covers the release, the catalog server image, and
both crane pins, and records the digest-only pins as exclusions with
their reasons.

A pin bump is delete-and-recreate for the clusters by design: the
install's binding gate refuses a cluster whose catalog server was
staged from different bytes, because a running operator would keep
serving the old content otherwise.

## Secrets handling

There are none — that is the example's credential policy. The
transport is the clusters' own shared kind network, the listeners are
PLAINTEXT, and the readiness gate's messages are synthetic bytes the
run mints. Nothing real may ride this topology; anything that must
stay secret needs a different recipe (TLS listeners, authentication,
and credentials management are all outside it).

## Why `type: route` listeners are out of scope

The Route API is served on these clusters (the real CRD), and
reachability behind a Route is real where the route-shim layer
watches: the shim controller admits a Route by programming a
NodePort Service that selects the Route's backend, reachable on the
cluster node's address. Two things keep this example on `nodeport`
listeners all the same. The shim's default watched-namespace scope
is the consumer-neutral `default`, not this example's `strimzi`,
and the example does not broaden it. And the shim is not
openshift/router: a route listener's advertised hostnames are names
no DNS resolves (the reachable address is the NodePort), and there
is no router-side TLS termination — `edge` Routes are refused, and
a `reencrypt` Route is admitted with passthrough semantics, so the
client sees the backend's own certificate. The cross-cluster
listener is `nodeport` instead: the source's brokers advertise the
cluster-1 node's address on the shared kind network, which is
exactly the reachability the replication proves. `type: ingress`
and `type: loadbalancer` remain unservable (no ingress controller,
no load balancer on kind nodes), and the example creates no Route
objects anywhere.

## Where real OpenShift remains necessary

Real OpenShift for this workload means: `type: route` listeners
served by the cluster's router — TLS terminated at the router (an
`edge` or `reencrypt` Route ended there, certificates and
credentials managed with it) and resolvable wildcard-DNS hostnames
under the cluster's domain — the integrated image registry as an
image source, and cluster-administered storage classes beyond what
kind's default provides. The kind-ocp shim approximates the routing
reachability (a NodePort per admitted Route, the backend's TLS
carried untouched), not that contract. The registry and the storage
classes are not simulatable on kind nodes at all — the example
covers the operator/OLM and workload topology, not the routing and
registry stack.

## Handling the Kafka and node pool objects

Two operational warnings the workload layer's design records
(PLAN §10) deserve their own lines here:

- **Never delete a node pool by itself.** The node pool runs the
  KRaft controller role beside its living Kafka; deleting the pool
  without deleting the Kafka strands the quorum and wedges the
  operator's reconciliation for that cluster. Deleting the whole
  Kafka (which the recipe renders to own its pool) is the supported
  path, and `kind-ocp delete` removes everything with the cluster.
- **Editing the node pool's pod template rolls the broker.** A pod
  template change is a rolling restart of the broker pods, and the
  brokers' storage is ephemeral (emptyDir-scale on kind nodes) — the
  topic data goes with it. That is also why the adoption gate refuses
  pod templates the recipe never renders: an unexplained roll that
  discards data is exactly the kind of change the gate exists to
  surface.

## Known limitations

- Auto-creation is off on every broker the recipe renders: the
  KRaft-mode topic operator is not deployed (no entity operator), so
  a `KafkaTopic` would be unmanaged noise — the readiness gate
  creates its topic explicitly, and plain producers cannot bring
  topics into being. Enabling the topic operator in a future bundle
  first requires re-verifying that the CSV's
  `STRIMZI_DEFAULT_TOPIC_OPERATOR_IMAGE` env still carries a literal
  digest (PLAN §10 records the floating-fallback hazard).
- The brokers' storage is ephemeral by design; a broker pod restart
  (or a pod-template roll) discards its data. MirrorMaker 2
  re-replicates, but a source-broker restart means re-producing.
- The readiness gate's consumer groups are the gate's only residue
  beside its run-unique topics; both are removed by `kind-ocp
  delete` with the cluster.
