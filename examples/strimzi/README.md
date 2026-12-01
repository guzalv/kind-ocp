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
  root README's `DOCKER_HOST` note).
- Network access to the image registries the pins name (quay.io).
- A Go toolchain, to run the example from a checkout:

```
go run ./examples/strimzi [--prefix <p>] [--count <n>] [--state-root <r>]
```

The example creates the prefix's clusters itself (full profile, the
façade's own create-or-reconcile) and installs everything on top. It
creates no credentials at all. Re-running converges: the applies are
server-side applies of the same content, and the waits are already
satisfied — and the readiness gate runs on every re-run with its own
new topic and messages, so a converged cluster is re-proven, not
merely re-observed. The gate's messages are synthetic bytes the run
itself mints; the listeners are PLAINTEXT (see below), so nothing
real may ever ride them.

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

## What the run proves, and cleanup

The run prints what it proved — the run-unique topic, the message
count, and which cluster's Kafka the messages were read back from —
plus the exact cleanup command for its prefix and state root; the
shape is:

```
kind-ocp delete --config '' --prefix <p> --state-root <r>
```

Failures exit non-zero naming the cluster, the phase, and the cause,
and leave the clusters in place for debugging.
