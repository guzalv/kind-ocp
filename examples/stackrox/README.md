# StackRox Central + Sensor across kind-ocp clusters

This example deploys [StackRox](https://www.stackrox.io) across a kind-ocp
prefix: **Central on cluster 1, Sensor on clusters 2..N**, connected over a
NodePort service on the network kind gives every cluster in the prefix. It
is the multi-cluster topology the clusters exist to host, run end to end:
when the example finishes, Central reports every Sensor cluster registered
and healthy — which means a workload pod on one cluster reached a NodePort
service on another and stayed connected.

It is an example, not product functionality. The code drives kind-ocp
through its public surface as an outside consumer would (`package
main`, so nothing can import it); only its credential workspace and
the Central connection reach inside the module, reusing kind-ocp's
`internal/fscheck` (the state tree's filesystem policy) and
`internal/centralapi` — the Central REST connection (port-forward,
TLS trust, admin authentication, JSON requests) shared with the
consumer proof, so there is one credential-bearing implementation,
not one per consumer.

## What it does

1. Creates (or reuses) `<prefix>-1..N` clusters with profile `full`, through
   the same kind-ocp façade the CLI uses.
2. Deploys Central on cluster 1 from the pinned
   `stackrox-central-services` chart — scanner disabled, telemetry disabled,
   resource requests shrunk so Central, Central DB, and its sidecar
   deployments co-schedule on a single kind node, exposed through a NodePort
   service.
3. Resolves the endpoint the Sensors use: the central cluster's node address
   on the shared kind network plus Central's allocated NodePort.
4. Generates a cluster registration secret (CRS — the modern replacement
   for init bundles, which Central 5.0 deprecates) through Central's REST
   API, over a localhost port-forward to the Central pod. On a re-run the
   name is already taken, so the previous run's CRS is revoked and a fresh
   one generated.
5. Deploys Sensor on every remaining cluster from the pinned
   `stackrox-secured-cluster-services` chart — collector disabled
   (`collectionMethod: NO_COLLECTION`: no collector container; the
   compliance container stays, it serves the Compliance Operator
   integration), admission control scaled to one replica, each registered
   under its own cluster name.
6. Waits until Central reports every Sensor cluster `HEALTHY`.

The whole run is idempotent: re-running it converges the clusters
(kind-ocp reuse), the releases (`helm upgrade --install`), and the cluster
registration secret (revoked and regenerated under the recipe's name).

## Prerequisites

- Everything kind-ocp needs (see the
  [root README's quick start](../../README.md#quick-start)): Docker
  (client and daemon, plus the buildx CLI plugin for the full profile),
  Go 1.27.4 or newer.
- The `helm` CLI, v3 or newer.
- Network access to `charts.stackrox.io` (charts, verified against recorded
  SHA-256 digests) and `quay.io/stackrox-io` (the released public images the
  charts reference).

## Run

```sh
go run -buildvcs=true ./examples/stackrox
```

**Which kind-ocp build creates the clusters?** The recipe links the
kindocp library from your checkout and runs it in-process, so the
clusters are created by the checkout's build, not by an installed
`kind-ocp` binary. `-buildvcs=true` stamps that build's version into
each cluster's state record; releases that stamp also carry
`kind-ocp version`, which prints the version of any installed binary
you later verify with. Such a verifier warns about creator/verifier
version skew when the recorded versions differ; binaries that record
no version cannot, and differing versions may still ship identical
image refs, so the row is advisory. To rule out skew when `verify`
reports drift, re-run it with a build from the recipe checkout: the
route-shim and monitoring layers each build their images from the
binary's embedded source, so a different build may expect different
image refs.

Flags mirror kind-ocp's own: `--prefix` (default `kind-ocp`), `--count`
(default 2, minimum 2 — Central on 1, Sensor on 2..N), `--state-root`
(default `$XDG_STATE_HOME/kind-ocp`). Two optional flags overlay your own
helm values on the generated ones (see
[pointing the example at your own images](#pointing-the-example-at-your-own-images)):
`--central-values <file>` for the Central release and
`--sensor-values <file>` for every Sensor release. The example always
uses profile `full` and never reads a kind-ocp config file: it is a
recipe, and an ambient config changing what it deploys would be a
surprise, not a feature.

Two opt-in flags change the clusters' shape, both off by default (the
default run creates exactly the clusters it always has):

- `--sensor-workers <N>` gives every Sensor cluster (cluster 2..N) N
  kind worker nodes on the same pinned node image; Central stays
  single-node. This is kind-ocp's per-cluster `workers` knob surfaced
  through the recipe — and kind-ocp refuses a reuse whose shape
  differs, so the flag is part of the cluster identity: change it and
  you delete and re-create.
- `--compliance` prepares the clusters for the Compliance Operator
  integration the Sensor's compliance container serves: the
  scc-admission layer's watched namespaces gain
  `openshift-compliance` (the operator's scanner pods need a UID
  injected to run). The example itself never installs the operator,
  and the setting is prefix-wide — kind-ocp applies one layer
  configuration to every cluster.

On success the run prints the Central endpoint, the admin password's
location, a port-forward command for the Central UI, and the exact cleanup
command (`kind-ocp delete`).

## What this run proves — and what it does not

Proven, end to end: Central deployed and serving, cross-cluster NodePort
reachability (every Sensor is a workload pod on one cluster that reached
a NodePort service on another and stayed connected), and every Sensor
cluster registered and reporting `HEALTHY` in Central.

Not proven: the ServiceMonitors' authenticated TLS scrape — the
platform's cluster-monitoring client certificates, which this substrate
does not mint (see
[OpenShift mode and what it does not prove](#openshift-mode-and-what-it-does-not-prove))
— or a Central-driven scan-to-results round trip.

## Pointing the example at your own images

The pinned released charts stay the default path, fetched and
digest-verified exactly as before. When you are testing your own build —
a Sensor off an unmerged branch, say — pass a values file instead of
editing the repo:

```sh
# Create the values file private: it can carry secrets (image pull
# credentials, proxy passwords), and the example refuses a file other
# local users could read. umask 077 makes the shell write it 0600.
umask 077
cat > my-sensor.yaml <<'EOF'
# Point the Sensor at an engineer-built image. The chart composes every
# component image; `image.main` is the one Sensor, Admission Control,
# and Compliance run.
image:
  main:
    fullRef: my-registry.example.com/stackrox/main:my-branch
EOF
go run -buildvcs=true ./examples/stackrox --sensor-values my-sensor.yaml
```

helm merges the later file over the example's generated values, so only
the keys you set change; everything the recipe pins (the registration
secret, the shrunk resource requests, the disabled collector) stays.
`--central-values` works the same way for the Central release. Both
flags accept one file each, validated before the clusters are touched:
the file must be a private, caller-owned regular file outside the work
and state trees (the example's work directory and this prefix's kind-ocp
state directory, both rewritten by the run); see the root repo docs for
the full refusal policy. Nothing in the file is ever logged. Your images
must be pullable from every cluster.

## Enabling Scanner V4

The recipe ships Scanner V4 disabled (`scannerV4.disable: true`).
Enabling it is a values-sizing problem, not a structural one. The
pinned chart's defaults (indexer 3 replicas × 1000m/1500Mi, matcher
2 × 1000m/4Gi, DB 200m/2Gi plus a 50Gi PVC) total about 5.2 CPU and
14 Gi of memory requests — production sizing, aimed at multi-node
clusters. Whether they schedule in kind depends on how Docker and
the host are configured (a kind node's memory is capped by the
Docker VM on macOS, commonly ~8 GiB), so the smaller overlay below
is the better fit for this recipe: it co-schedules Scanner V4 beside
Central on one small node (peak use 3.76 of 7.65 GiB in the live
run) and keeps the DB volume at 10 Gi. Every key is live-tested
against the pinned chart (measured on a 14-core, 7.65 GiB single-node
kind run, 2026-12-17). The operator's `Tiny` resource profile serves
this purpose on operator deployments; the charts carry no profile
switch, only per-component values:

```sh
umask 077
cat > scanner-v4.yaml <<'EOF'
scannerV4:
  disable: false
  indexer:
    replicas: 1
    autoscaling: { disable: true }
    resources:
      requests: { cpu: 500m, memory: 512Mi }
      limits: { cpu: "2", memory: 2Gi }
  matcher:
    replicas: 1
    autoscaling: { disable: true }
    resources:
      requests: { cpu: 250m, memory: 512Mi }
  db:
    resources:
      requests: { cpu: 250m, memory: 1Gi }
    persistence:
      persistentVolumeClaim: { createClaim: true, size: 10Gi }
EOF
go run -buildvcs=true ./examples/stackrox --central-values scanner-v4.yaml
```

No other setting is needed. In OpenShift mode the indexer and matcher
run as the image's own non-root user (`runAsNonRoot: true`, no explicit
UID) and request no SCC (the `required-scc` annotation applies only to
`env.openshift` numeric 4, not the recipe's `true`), so the
scc-admission layer's watched namespaces do not matter. The DB's PVC
binds against the default StorageClass.

Two behaviors to expect once the run is green. The matcher needs about
30 minutes to import the vulnerability definitions from Central before
its store is ready; images Sensor reports during that window fail their
automatic scan and the failure is not retried — they keep
`MISSING_SCAN_DATA` until re-scanned, e.g. `POST /v1/images/scan` with
`{"image_name": "<image>", "force": true}`, which returns the full
result (`scannerVersion: "indexer=…&matcher=…"`, `dataSource:
"Scanner V4"`). And Central's cluster health does not cover Scanner V4:
readiness shows in the scan results, not the clusters API.

## Pins and determinism

The two chart tarballs are the pinned unit, fetched once per run from
StackRox's public chart repository; the version is the pin, and the
reviewed SHA-256 digests recorded in `chartpins/pins.go` are drift
references — a mismatch logs a warning and the run proceeds:

| Chart | Version | SHA-256 (prefix) |
|---|---|---|
| `stackrox-central-services` | 500.0.2 | `d0a5db4a…b46b9c` |
| `stackrox-secured-cluster-services` | 500.0.2 | `4169fc88…f2d732` |

The images the charts reference are the released public tags of the
appVersion (`quay.io/stackrox-io/main:5.0.2`, `central-db:5.0.2`, …). They
float by tag within the release the chart pins — that is what "released
public images" means here, and it is the documented trade-off: the chart
version is the pin (a re-published tarball logs a drift warning and the
run proceeds), the images it names are the vendor's released tags. Bumping the example to a new StackRox release means picking the new
version in the repository's `index.yaml`, recording its digest beside it in
`chartpins/pins.go`, and running once; the two charts are released together per
StackRox version and should stay on the same appVersion. The pins above are
the index's current 500.0.2 entries (appVersion 5.0.2), recorded 2026-12-18;
they supersede 500.0.1, whose tarballs had been re-published under the same
tag.

## Secrets handling

- The work directory sits beside kind-ocp's state root (default
  `~/.local/state/kind-ocp-stackrox-example/<prefix>/`), not under the
  system temporary directory: it holds persistent credentials, and a
  predictable temp path has parents another local user could substitute.
- The Central admin password is generated once (crypto/rand), stored
  `0600` in the work directory, reused across runs, and never printed or
  logged.
- The cluster registration secret rides in the Sensor values files,
  written `0600` and passed to helm with `-f` — never through argv,
  which other local users could read.
- helm's own output is discarded, not forwarded to the run's log: its
  diagnostics quote values-file content verbatim, and those files carry
  the admin password and the registration secret. A failed helm run
  reports the exit status and the full command line, shell-quoted, so
  copying it into a shell reproduces the run.

## Cleaning up

`kind-ocp delete` (the command the run prints) removes the clusters and
kind-ocp's state, but not the example's work directory: the admin
password and the Sensor values files stay on disk so a later re-run can
reuse them. When you are done with them, remove the work directory
itself — by default:

```sh
rm -rf ~/.local/state/kind-ocp-stackrox-example/<prefix>
```

## OpenShift mode and what it does not prove

The charts run in OpenShift mode (`env.openshift: true` for both). The
clusters serve the platform APIs that mode consumes — the SCC set, the
Route API, the `monitoring.coreos.com/v1` CRDs — and the full profile's
service-ca layer mints the service-serving certificates the mode's pods
mount: the charts annotate their Services
(`service.beta.openshift.io/serving-cert-secret-name`), and the layer's
operator turns each annotation into the `*-ocp-tls`/`monitoring-tls`
secret the central and sensor pods mount. Without that layer the pods
never start — the missing signer was the sole mode-specific blocker
before it landed.

What the mode's monitoring half does **not** get: the authenticated
TLS scrape. The charts' ServiceMonitors (created in
`openshift-monitoring`) assume real cluster-monitoring — a scraping
Prometheus carrying the platform's client certificates
(`metrics-client-certs`) and its CA-bundle mount. This substrate mints
no such client certificates, and its monitoring layer's Prometheus
instance refuses file-referencing TLS configurations at selection, so
the monitors are created but never scraped. Central's
client-certificate authentication on its metrics endpoint is therefore
unproven here — reported as unsupported, not weakened to a pass. The
serving half the service-ca layer owns (the minted certificates, the
CA-bundle injection the scrape's `caFile` assumes) is what that layer's
check proves live on every full-profile cluster.

## Known limitations

- With the collector disabled there is no runtime process-level signal
  collection; that is a deliberate scope cut for a topology example, not a
  supported deployment shape.
- Deleting the clusters (`kind-ocp delete`) removes Central's database with
  them; the example is a recipe, not a durable StackRox installation.

## The consumer proof

The Machine Config Operator layer this substrate serves exists for a
consumer: StackRox Sensor's compliance node-role discovery
(ROX-34167), which lists MachineConfigPools and maps pool selectors to
scan roles. That feature ships on stackrox `master` only — no released
chart carries it — so the repo's consumer proof
(`internal/verify/stackrox`, run by the tagged integration test
`TestStackRoxSensorRoleDiscovery`) drives this example with
`--sensor-workers 1 --compliance` and a proof-owned values override
pinning both charts' images to one public master-build family plus the
discovery gate (`ROX_COMPLIANCE_CUSTOM_NODE_ROLES=true` via
`customize.sensor.envVars`), then proves the contract live: the
sensor-written ScanSetting reports exactly the roles the cluster's
real pools select, and a probe-owned custom pool driven through add,
role-key change, and remove moves those roles with it. The proof's
image pins and their removal condition (a released chart carrying the
feature) live in `internal/verify/stackrox/pins.go`.
