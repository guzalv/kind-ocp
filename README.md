# kind-ocp — N OCP-like kind clusters

`kind-ocp` is a Go CLI and importable library that turns one Docker
daemon into N (default 1) OCP-like clusters in minutes: each is a plain
kind cluster plus a configurable set of OpenShift layers — the real
`openshift/api` CRDs, OLM, the platform singletons and SCCs, and
SCC-style UID admission. Work that targets OpenShift — operators,
charts and manifests, admission behavior, CI jobs — gets a cheap,
fast, disposable place to run against the OpenShift API surface. It
exists because multi-cluster OpenShift e2e work has nowhere cheap to
run.

## Quickstart

```sh
curl -fsSL https://raw.githubusercontent.com/guzalv/kind-ocp/main/install.sh | bash
export PATH="$HOME/.local/bin:$PATH"   # default install dir; the installer prints this hint when it is off PATH
kind-ocp create                    # 1 cluster: kind-ocp-1, profile full
kubectl --kubeconfig "$(kind-ocp kubeconfig kind-ocp-1)" get nodes
```

```sh
NAME                       STATUS   ROLES                  AGE   VERSION
kind-ocp-1-control-plane   Ready    control-plane,master   91s   v1.36.4
```

```sh
kubectl --kubeconfig "$(kind-ocp kubeconfig kind-ocp-1)" get clusterversion
```

```sh
NAME      VERSION   AVAILABLE   PROGRESSING   SINCE   STATUS
version
```

`clusterversion` — every real OpenShift's upgrade object — resolving
at all is the point: the config.openshift.io API surface is served.

```sh
kind-ocp verify                    # per-check PASS/FAIL/SKIP across all clusters
kind-ocp list                      # name, context, state, layers per cluster
kind-ocp delete                    # removes the clusters and all state
```

The repo creates clusters; it deploys nothing. What deploys on them is
the consumer's business. The repo's own recipes prove the substrate on
exactly these clusters: [Strimzi](examples/strimzi) (Kafka operators
with cross-cluster replication), [StackRox](examples/stackrox)
(Central on one cluster, Sensors on the others), and the [Compliance
Operator fitness proof](#the-compliance-operator-proof) (a real
operator driving real compliance scans). They run outside the create
path by design — examples and proofs, not product functionality.

The install line pipes a script from this repository's `main` branch
into `bash` (it is plain POSIX sh, so `sh` works too). The script
detects the platform, resolves the newest published release once
through GitHub's `releases/latest` redirect, downloads that release's
binary and `SHA256SUMS`, and installs only after the checksum verifies
(to `~/.local/bin` by default, created non-group-writable if missing,
with the PATH hint above when it is not on PATH; it never uses sudo
and refuses unknown platforms). `--version <tag>` pins the release
the script installs — the binary and its `SHA256SUMS` — not the
script itself: that is always whatever `main` serves at the moment.
`--bin-dir <dir>` overrides the destination. In CI, do not pipe the
fetch. A pipeline reports only the last process's status, so a
failed download can exit 0 with nothing installed — and a binary
already on the runner then runs instead of the pin. Fetch the script
to a private file and stop the step on every failure:

```sh
tmp="$(mktemp)" || exit $?
trap 'rm -f "$tmp"' EXIT
curl -fsSL -o "$tmp" \
  https://raw.githubusercontent.com/guzalv/kind-ocp/main/install.sh || exit $?
sh "$tmp" --version v0.2.0 || exit $?
export PATH="$HOME/.local/bin:$PATH"   # the pin: a kind-ocp already on PATH would shadow it
```

A failed `mktemp`, fetch, or install stops the step with the failing
command's own status. The installer never runs after a failed fetch,
and the trap removes the file either way. The explicit `|| exit $?`
is load-bearing: `set -e` exempts the left side of `&&`, so a
`curl … && sh …` line lets the commands after it run — the step exits
0 after a failed fetch.

The `export PATH` line decides what the step's later `kind-ocp`
commands run. The installer cannot change its caller's PATH, and a
`kind-ocp` already on the runner — preinstalled on the image, or left
by an earlier setup step — comes earlier on PATH than the fresh
install: a bare `kind-ocp` runs it, with the pin sitting unused
beside it. The export does not outlive the step. Every GitHub
Actions step runs in a fresh shell, so a later step must export again
or invoke `$HOME/.local/bin/kind-ocp` by its full path. With
`--bin-dir <dir>`, prepend that directory instead.

Piping the script executes repository-controlled code — whatever
`main` serves at that moment — and that code chooses both what to
download and which manifest to verify against. The checksum is
transport integrity, not a bound on the repository: it guarantees the
installed file is byte-identical to the one its release's `SHA256SUMS`
names, so a corrupted or mixed-release download never installs. The
trust decision is the same one behind any pipe-to-shell install from a
repository you rely on. Manual download and verification, and the
release binaries' platform details, are in
[Release binaries](#release-binaries).

Or use it as a library — the CLI is a thin skin over the same façade:

```go
cfg, _ := config.Resolve(config.Flags{}, config.Env{})
client, _ := kindocp.New(kindocp.Options{Config: cfg, Log: slog.Default()})
records, _ := client.Create(ctx)   // create-or-reuse, layers applied
```

## Prerequisites

- **The Docker client and a running Docker daemon.** `create` needs no
  other runtime tool — no kind CLI, no kubectl to create, no jq, no
  openssl, no python.
- **The buildx CLI plugin** for full-profile create: the scc-admission
  layer builds its webhook image with `docker build` (profile `minimal`
  does not build images and needs no buildx).
- **Go 1.27.4 or newer** to build from a checkout — the install line
  and the release binaries need no Go toolchain. The `go.mod`
  directive pins 1.27.4 as the minimum toolchain; an older one is
  refused.
- **`kubectl`** for the inspection commands the quickstart itself shows
  (kind-ocp does not need or use it).
- **Network access** for the endpoints `create` fetches from:
  `docker.io` (the pinned kind node image and the scc-admission builder
  image), `quay.io` (the OLM operator image; the machine-config layer's
  operator and kube-rbac-proxy images, in the openshift and brancz
  repositories), `github.com` (the OLM
  release manifests, on every full-profile create), and
  `raw.githubusercontent.com` (the 33 OpenShift API CRDs, at the pinned
  `openshift/api` commit). The install line uses `github.com` and
  `raw.githubusercontent.com` for the same content.
- **umask 002** (the Debian `usergroups` default): other tooling on
  such systems leaves `~/.local` 0775, and kind-ocp refuses a
  group-writable ancestor of its state root — the default is
  `${XDG_STATE_HOME:-~/.local/state}/kind-ocp`, and the tree holds
  cluster-admin kubeconfigs. A fresh machine is fine — kind-ocp
  creates a missing `~/.local` 0700 and `install.sh` creates it 0755;
  neither leaves it group-writable. When create fails with "is
  group-writable", either tighten the directory the error names
  (`chmod g-w ~/.local`) or point the state root at a private location
  (`--state-root`, or `XDG_STATE_HOME`) — the error carries both
  remedies.
- Platforms: linux/amd64 and macOS (Docker Desktop). On macOS the
  Linux-only host tunings degrade to notes, never failures. The
  service-ca and machine-config layers' operator images are
  linux/amd64-only: on Apple-Silicon hosts their pods run under Docker
  Desktop's built-in qemu emulation — nothing to install, but the
  rollout waits cover the slower emulation path.
- **macOS pitfalls** (environment constraints, not kind-ocp defects):
  - `/var/run/docker.sock` is a symlink to the Docker Desktop daemon's
    socket, and that symlink's target has been observed to change (it
    once pointed at a rootless podman machine, which kind refuses). If
    the default endpoint misbehaves, pin it explicitly:
    `export DOCKER_HOST=unix://$HOME/.docker/run/docker.sock`.
  - buildx must be discoverable *together with* `DOCKER_HOST`:
    `~/.docker/cli-plugins/docker-buildx` must exist, and when
    `DOCKER_CONFIG` is set it must point at a directory carrying that
    same `cli-plugins/docker-buildx` entry — one without the other fails
    the webhook image build with either "docker buildx not found" or a
    daemon-mismatch error.
  - Source builds on macOS must keep cgo enabled (the default): a
    `CGO_ENABLED=0` darwin build fails closed on the state tree's
    extended-ACL checks.

## What is proven

Each recipe proves a different slice of "deploy and work properly" on
these clusters; the round trip between the StackRox and CO slices is
proven by neither:

- The **Compliance Operator proof** (integration test) installs a real
  Compliance Operator through OLM on every cluster and drives
  operator-driven `ocp4-cis` scans to real PASS and FAIL results.
- The **StackRox example** deploys Central on one cluster and Sensor on
  the others, and proves deployment, cross-cluster NodePort
  reachability, and Sensors registered and reporting HEALTHY in Central.
  The example runs StackRox itself in OpenShift mode
  (`env.openshift: true` for both charts): the service-ca layer mints
  the serving-cert secrets the mode's central and sensor pods mount —
  without it the pods never start.
- The **service-ca layer's check** proves the service-serving-cert
  annotation contract live on every full-profile cluster: an annotated
  Service's minted secret chains cryptographically to the published
  CA, and an annotated ConfigMap's injected bundle anchors it — from
  a fixture namespace the check removes before returning.
- The **machine-config layer's check** proves the pool contract live
  on every full-profile cluster: the `machineconfiguration.openshift.io/v1`
  API served, both built-in pools managed with rendered MachineConfigs
  generated by exactly the pinned controller commit, both workload
  sidecars proven running exactly the pinned kube-rbac-proxy image —
  on the workloads' own live pods, selected by controlling owner
  reference and held to the container's running state and image ID,
  not only the pod templates — and a
  custom pool driven through its whole lifecycle (created, rendered,
  deleted with its rendered config) in a probe-owned pool the check
  removes before returning — with a leftover sweep for interrupted
  runs, all deletes UID-preconditioned.
- The **Strimzi example** deploys the Strimzi Kafka operator through
  OLM from its own pinned community catalog on every cluster, a source
  Kafka on cluster 1, and a target Kafka plus one MirrorMaker 2 on
  every cluster 2..N, and proves the replication end to end: a topic
  produced on cluster 1's source Kafka is readable — exactly this
  run's messages — from every target cluster's own Kafka.
- **Not proven by anything**: CA rotation on the service-ca layer (the
  automated 13-month rotation and intermediate-CA bridge are untested;
  the initial signing path is what the check proves); node management
  on the machine-config layer (the daemon crash-loops on kind's
  Ubuntu-container nodes — its re-exec into the node root is
  permission-denied, a fidelity limit rather than containment, so node
  annotations and the MCD state never exist and the master pool stays
  Updating; the machine-config-server never serves — its TLS secret is
  bootstrap content the in-cluster rotator mints only where the
  machine API exists, and the layer never seeds it; and the rendered
  MachineConfigs are real operator output that nothing applies to
  nodes); and the
  StackRox charts' authenticated ServiceMonitor TLS scrape against the
  platform's cluster-monitoring client certs (the serving-cert minting
  and CA-bundle injection it assumes are proven; the scrape itself is
  unsupported here — the substrate mints no such client certs and its
  monitoring layer's Prometheus refuses file-referencing TLS configs at
  selection, so the monitors are created but never scraped). A
  Central-driven scan-to-results round
  trip (a user requesting a scan in Central and Compliance results
  flowing back). No test drives a scan from Central. The scans that run
  in the proofs are operator-driven, not Central-driven.

The scc-admission layer is an *emulation*, not an implementation, of
OpenShift SCC admission. It defaults `runAsUser`, `runAsGroup`, and
`fsGroup` on pod creates in its watched namespaces, each only where the
pod left it unset; an explicit `runAsUser` always wins. It never denies
a pod, and it does not evaluate `runAsNonRoot` (the pod-side gate that
pairs with it in real OpenShift). Real OpenShift SCC admission can
reject pods; the shim cannot.

## Architecture

### Where things live

The public surface is at the repo root: `kindocp/` (the provisioning
façade), `config/`, `layers/` (the layer framework), and `provider/`
(the runtime boundary future runtimes plug into). Implementations are
under `internal/`: kind-as-library (`internal/provider/kind/`, pinned in
go.mod), state, kube helpers, and `internal/layers/<name>/` for the
nine builtin layers. Supporting trees: `assets/` (embedded manifests +
webhook and controller source), `tools/` (regeneration and pinning
tools), `test/integration/`, `examples/stackrox` and `examples/strimzi`
(example only), and
`internal/verify/` (the CO proof, imported only by tests, never by
create).

### The ten layers (profile `full`, in apply order)

| # | Layer | What it does | Verify check |
|---|---|---|---|
| 1 | `config-openshift` | 13 placeholder `config.openshift.io` CRDs + the 3 singletons (APIServer, Infrastructure, ClusterVersion), Infrastructure status via the status subresource | `Infrastructure/cluster` readable with `status.platformStatus` |
| 2 | `node-labels` | labels control-plane nodes `node-role.kubernetes.io/master=""` (the exact value OLM's CSV nodeSelectors match) | every control-plane node carries the label |
| 3 | `olm` | upstream OLM (digest-verified release manifests, SSA for the CRDs, rollout waits); drops the floating community catalog and pins the catalog-operator's `:latest` image reference | both deployments Available, `operators.coreos.com/v1alpha1` served |
| 4 | `openshift-api-crds` | the 33 real OpenShift CRDs (config, machineconfiguration, operator, security, and route groups), fetched at create time over HTTPS from the `openshift/api` commit go.mod pins, cached per state root | all 33 Established **and** carrying the real schema (a placeholder swap FAILs) |
| 5 | `platform-objects` | ~20 singleton objects (namespaces, ConfigMaps, ClusterOperators…) + the standard SCC set (13, `nonroot-v2` included), ported from OpenShift and regenerable from pinned upstream commits | every SCC of the set, the four control-plane ConfigMaps, singletons with populated status |
| 6 | `scc-admission` | a Go mutating webhook that emulates SCC UID injection — see [What is proven](#what-is-proven); its image is built at create time and loaded into each cluster; its default watched namespaces are the neutral `scc-probe` and `openshift-service-ca` (the service-ca layer's operand, whose pods need a UID injected to run — an override replaces the whole list) | a probe pod in a watched namespace runs with the injected UID |
| 7 | `service-ca` | the real origin service-ca-operator rendered verbatim from its pinned upstream manifests (both image refs digest-pinned onto the image containing the GO-2026-6090 TLS fix), installed CVO-less — the FeatureGate/ClusterVersion status its startup blocks on and the namespaces it writes into are the layer's own applies; operators must reserve both service-ca namespaces for admins and managed components, because the manifests grant the operator cluster-admin and enforce no admin-only namespace boundary (the deliberate upstream grant is what CVE-2026-92828 tracks; the operand mounts the cluster's signing key) | both Deployments Available with their rollout complete and at least one available replica each, on the pinned image, the ClusterOperator reporting Available=True and Degraded=False explicitly, the published CA bundle a valid in-window CA, and the annotation contract proven live in a fixture namespace the check removes |
| 8 | `machine-config` | the real origin machine-config-operator rendered verbatim from its pinned upstream install manifests (operator and kube-rbac-proxy sidecar images digest-pinned — the sidecar onto the HTTP/2-fixed v0.23.1), installed CVO-less: the global-config singletons, FeatureGate status entry, pull-secret fixture (created only when absent, never overwritten), and namespaces its controllers write into are the layer's own applies; it serves the `machineconfiguration.openshift.io/v1` API plus real managed master/worker MachineConfigPools — the contract StackRox Sensor's compliance node-role discovery reads. Operators must reserve the managed namespaces for admins on disposable clusters: the upstream manifests bind the operator's ServiceAccount to cluster-admin, and the daemon DaemonSet is privileged by design (hostPID, hostNetwork, a writable hostPath of the node root, running as root). The daemon deploys and degrades on kind's Ubuntu-container nodes (its re-exec into the node root is permission-denied — a fidelity limit, not containment); the master pool stays Updating and the machine-config-server never serves | the machineconfiguration API served, both Deployments Available on exactly the pinned image, both operand DaemonSets deployed with the pinned sidecar in their pod templates, the master and worker pools managed with rendered MachineConfigs generated by exactly the pinned controller commit, and a custom pool driven through its lifecycle in a probe-owned pool the check removes |
| 9 | `route-shim` | a Go controller that gives Routes a NodePort exposure path (one NodePort Service per Route, owned by the Route; `status.ingress` populated the way the real router shapes it); its image is built at create time and loaded into each cluster | a throwaway Route over a serving pod is fetched back through its NodePort, and everything is cleaned up |
| 10 | `monitoring` | the `monitoring.coreos.com/v1` CRDs plus the prometheus operator through a pinned OLM catalog, and one kind-scale Prometheus instance in `openshift-monitoring` — the surface a deploying consumer's OpenShift mode needs (the StackRox charts' ServiceMonitors and PrometheusRules land there); the instance's web listener is closed to workloads by a default-deny NetworkPolicy on the governing Service's pod set (the pinned operand's CVE-2026-42154 has no fixed release inside the pinned operator's matrix — the boundary is the compensating control) | a proof exporter is scraped through a chart-shaped ServiceMonitor, a chart-shaped PrometheusRule's group is loaded and evaluated, both read through the Prometheus HTTP API, and the web listener's closure is proven live: one benign dialer pod from the workload namespace runs a control dial that must connect and a verdict dial the boundary must refuse |

`minimal` applies none (a plain kind cluster). Custom profiles select any
subset; per-cluster overrides can run one cluster differently (for example
Central-only). Adding a layer is one package under `internal/layers/` plus
one registration line — the provisioning loop never changes.

### Provisioning, state, and verify

- `create` validates everything up front, then runs cluster 1 alone (it
  establishes the shared kind network and pulls the node image) and
  clusters 2..N concurrently. Failures name the cluster and step and keep
  the clusters in place, with the exact cleanup command printed.
- State lives under `${XDG_STATE_HOME:-~/.local/state}/kind-ocp/<prefix>/`
  — kubeconfigs (cluster-admin credentials) at `0600`, the tree `0700`,
  verified on every access: ownership, privacy, and no symlinks, with
  macOS extended ACLs checked too.
- Every record carries the cluster's instance ID (the kube-system
  namespace UID); a same-named replacement cluster is never trusted.
- `verify` runs global checks (nodes Ready, cross-cluster NodePort
  reachability through the shared network) plus every enabled layer's
  check, one PASS/FAIL/SKIP line per check. With no cluster names it
  also asserts the persisted cluster count: a cluster whose container
  and record both vanished FAILs by name.

### The Compliance Operator proof

`internal/verify/compliance` — run by the tagged integration suite,
never reachable from `create` — installs a real Compliance Operator
through OLM from a catalog committed in this repo (every image
digest-pinned) and waits for real scan results: ProfileBundles `VALID`,
one `ocp4-cis` scan with PASS and FAIL ComplianceCheckResults. It is the
strictest OpenShift-emulation test kind-ocp has.

## When something goes wrong

Four branches, each resting on a documented behavior:

1. **`create` failed mid-run** — a cluster's layers were partially
   applied and its record is `pending` but *bound* to the live cluster
   instance. Re-run the same `create` command: a matching bound record
   is reused, every layer re-applies under the same field manager
   (server-side apply converges), and the record completes. Failed
   clusters are never deleted by kind-ocp — they stay in place for
   exactly this retry. If you would rather start over, the failed run
   printed the exact `kind-ocp delete` command.
2. **A cluster is unbound or was replaced** — create refuses to reuse it
   ("not bound to a cluster instance", "different instance", or an
   image/profile mismatch). Run `kind-ocp delete`, then `create` again.
   kind-ocp never removes or upgrades applied layers, so it refuses to
   adopt a cluster it cannot prove is the one it recorded; delete and
   re-create is the only safe convergence.
3. **`delete` stopped on the first error** — re-run `kind-ocp delete`.
   It is idempotent and retryable: already-deleted clusters and absent
   state are not errors, so a re-run continues where the stopped one
   left off.
4. **An unsafe state root blocks cleanup** — delete refuses to run at
   all when the per-prefix state directory exists but does not verify as
   kind-ocp's (wrong owner or permissions, symlinks, no state marker).
   The refusal names the exact problem and path; resolve what it names
   (fix ownership or modes, remove the unrelated directory, point
   `--state-root` at the right place), then re-run `delete`. Nothing is
   removed until the tree verifies.

A cluster that vanished *entirely* — no container, no state record — is
caught by `verify`'s cluster-count assertion (it FAILs naming the
cluster). Re-run the **original** `create` command — same prefix,
configuration, and `--count`: clusters still present are reused when
they match and the missing one is built fresh. A create with a *smaller*
`--count` is a supported downscope that rewrites the persisted
expectation, but it clears the failure only when the smaller count
excludes every missing cluster (`<prefix>-1` is excluded by none).
Match the count the FAIL line reports.

## Configuration

Config file (YAML, passed with `--config` or `KIND_OCP_CONFIG`), env
(`KIND_OCP_PREFIX`, `KIND_OCP_COUNT`, `KIND_OCP_PROFILE`), and flags
(`--prefix`, `--count`, `--profile`, `--state-root`) resolve in that
order under flag > env > file > default. Only the winning value of each
key is parsed. `--config ''` disables file lookup entirely (it is how the
commands kind-ocp prints stay paste-safe).

```yaml
prefix: kind-ocp            # clusters are <prefix>-<i>; contexts kind-<name>
count: 2
profile: full               # full | minimal | a custom profile below
kindNodeImage: kindest/node:v1.36.4@sha256:099e…   # digest-pinned default
stateRoot: ""               # default: ${XDG_STATE_HOME:-~/.local/state}/kind-ocp
timeouts:
  nodeReady: 5m
clusters:                   # per-cluster overrides, keyed by full cluster name
  kind-ocp-1:
    profile: minimal        # e.g. the co-located Central pattern
    workers: 1              # opt-in worker nodes (default 0: the single-node shape)
profiles:                   # custom profiles
  olm-only:
    layers: [olm, node-labels]
layers:                     # per-layer settings; each layer documents its own
  olm:
    version: v0.46.0
  scc-admission:
    watchedNamespaces: [scc-probe, openshift-service-ca]
    runAsUser: 1001
```

Unknown keys, unknown layers in profiles, `count: 0`, and overrides for
ungenerated cluster names are validation errors. `delete`, `list`,
`verify`, and `kubeconfig` never read create-only values, so a create-only
mistake never blocks cleanup.

## GitHub Actions (consumer CI)

Jobs in other repositories can stand up kind-ocp clusters through the
create/delete composite-action pair. `create` installs the pinned
kind-ocp release with `go install`, creates the clusters, verifies
them, and emits per-cluster kubeconfig paths and contexts — never
credential content. `delete` is self-sufficient (it installs kind-ocp
itself, so it works under `if: always()` even when create failed
during its own setup) and idempotent. Both actions validate their
inputs up front and neutralize workflow-command markers in tool
diagnostics before they reach the runner log, so caller-controlled
values cannot inject runner commands. The pair ships in the v0.1.2
release (`guzalv/kind-ocp/.github/actions/{create,delete}@v0.1.2`),
gated by [tools/local-gate.sh](tools/local-gate.sh) and an
ubuntu-latest self-test workflow (dispatch + nightly).

```yaml
jobs:
  e2e:
    runs-on: ubuntu-latest
    timeout-minutes: 45
    permissions:
      contents: read
    steps:
      - uses: actions/checkout@<sha> # your repository's pin
        with:
          persist-credentials: false
      - name: Create the kind-ocp clusters
        id: kindocp
        uses: guzalv/kind-ocp/.github/actions/create@v0.1.2
        with:
          count: '2'
          profile: full
          prefix: rox-e2e # optional; default ko-<run id>-<random>
      - name: Consume the clusters
        env:
          # One cluster, directly:
          KUBECONFIG_1: ${{ fromJSON(steps.kindocp.outputs.clusters)['rox-e2e-1'].kubeconfig }}
          # Or every cluster:
          CLUSTERS: ${{ steps.kindocp.outputs.clusters }}
        run: |
          set -euo pipefail
          kubectl --kubeconfig "$KUBECONFIG_1" --context kind-rox-e2e-1 get nodes
          for name in $(jq -r 'keys[]' <<<"$CLUSTERS"); do
            kubeconfig="$(jq -r --arg n "$name" '.[$n].kubeconfig' <<<"$CLUSTERS")"
            kubectl --kubeconfig "$kubeconfig" --context "kind-$name" get nodes
          done
      - name: Delete the clusters
        if: always() && steps.kindocp.outputs.prefix != ''
        uses: guzalv/kind-ocp/.github/actions/delete@v0.1.2
        with:
          prefix: ${{ steps.kindocp.outputs.prefix }}
          state_root: ${{ steps.kindocp.outputs.state_root }}
```

### `create` inputs and outputs

| Input | Default | Notes |
|---|---|---|
| `count` | `''` | Empty passes no `--count`; the config file or the built-in default (2) governs. |
| `profile` | `''` | Empty passes no `--profile` (default `full`). |
| `prefix` | `''` | Empty derives `ko-<run id>-<16 hex>`, atomically reserved per invocation (two default creates in one job never share a scope). Lowercase alphanumeric and `-`, 1-40 chars. |
| `state_root` | `''` | Empty derives `<RUNNER_TEMP>/kind-ocp`. Always wins over the config file. Must be a single line (CR/LF refused). |
| `config` | `''` | Path to a kind-ocp config file, resolved against the GitHub workspace — the directory composite-action steps run in; a job-level `defaults.run.working-directory` does not reach them. Empty disables file lookup. Must be a single line (CR/LF refused). |
| `kind_ocp_version` | `v0.1.1` | The released version `go install` builds. Must be a single token of letters, digits, and `. _ ~ ^ + < > / = -` (CR/LF and every workflow-command byte refused). |
| `go_version` | `1.27.4` | Must satisfy the release's go.mod minimum. Same single-token rule as `kind_ocp_version`: setup-go logs the spec verbatim in its own step. |

| Output | Value |
|---|---|
| `prefix` | The effective cluster name prefix. |
| `state_root` | The effective state root. |
| `clusters` | Single-line JSON keyed by cluster name: `{"<name>": {"kubeconfig": <path>, "context": <name>}}`. Emitted after create succeeds, before verify runs. |

`delete` takes `prefix` (required), `state_root`, `kind_ocp_version`,
and `go_version` (same defaults), and produces no outputs. `prefix`
and `state_root` must be single lines (CR/LF refused); the two
version inputs follow the same single-token rule as their
create-side counterparts.

### Caveats

- Ephemeral GitHub-hosted runners only. A name prefix is not
  isolation on a shared Docker daemon; two jobs on one self-hosted
  runner can collide.
- Create and delete must run in the same job: the state-root default
  derives from `RUNNER_TEMP`, which differs across jobs. The pattern
  above feeds create's outputs to delete and needs nothing else.
- Keep `kind_ocp_version` and `go_version` aligned between create and
  delete (the defaults are).
- The actions do not install a release asset: they build the
  `kind_ocp_version` tag from source with `go install` (default
  `v0.1.1`), and the built binary carries that tag's defaults —
  which can lag the checkout's (see the note under
  [Defaults and pins](#defaults-and-pins)); the input pin, not the
  checkout, decides what runs.
- N > 2 clusters needs larger runners; the standard runner's CPU and
  RAM must absorb the per-cluster ~1 GiB RAM (see
  [Performance and resource budget](#performance-and-resource-budget)).
- No caching, deliberately: a restored state directory lacks kind-ocp's
  ownership marker, and the state store refuses an unmarked tree — the
  marker is what proves the tree is kind-ocp's to delete.
- `clusters` is emitted once create succeeds, before verify: a failed
  verify still leaves it populated for debugging steps under
  `if: always()`; the step fails either way.
- `prefix` and `state_root` inputs always win over any config-file
  values; `count` and `profile` pass through only when non-empty, so
  a config file can govern them.
- No buildx setup step: GitHub-hosted ubuntu runners ship the
  buildx CLI plugin the full profile's webhook build needs, and
  plain `docker build` runs against the default builder that writes
  into the daemon store — the same setup this repo's integration
  CI builds the webhook image with on ubuntu-latest.
- Nothing beyond the job's default runtime token is used; a
  `contents: read` job works.

## Release binaries

Each tag's GitHub release carries five files:
`kind-ocp-linux-amd64`, `kind-ocp-linux-arm64`,
`kind-ocp-darwin-amd64`, `kind-ocp-darwin-arm64`, and `SHA256SUMS`.
The linux binaries are static ELF — no dynamic loader, they run on
glibc and musl hosts alike. The darwin binaries are cgo builds (the
macOS ACL privacy checks require one). Download and verify (the
checksum commands are the same ones the release notes carry):

```sh
base="https://github.com/guzalv/kind-ocp/releases/download/<tag>"
curl -fsSLO "$base/kind-ocp-linux-arm64"   # or your platform's artifact
curl -fsSLO "$base/SHA256SUMS"
sha256sum -c --ignore-missing SHA256SUMS   # linux; on macOS: shasum -a 256 -c --ignore-missing SHA256SUMS
chmod +x kind-ocp-linux-arm64
```

`--ignore-missing` lets a directory holding only some of the five
files verify the ones present. `install.sh` — the [quickstart's](#quickstart)
install line — automates exactly this for the newest published
release, with `--version` to pin a tag. The release procedure — tag,
workflow, draft validation, publish — is in
[docs/maintenance.md](docs/maintenance.md).

## Defaults and pins

Every external input is pinned; every pin is overridable through config
(except the one noted). Defaults live in exactly two kinds of places —
`config/defaults.go` for the globals below, and each layer's settings
struct for its own. The example recipes and the CO proof carry their own
pinned inputs, documented where they live:
[Strimzi](examples/strimzi#pins-and-determinism),
[StackRox](examples/stackrox#pins-and-determinism), and
[docs/maintenance.md](docs/maintenance.md) for the CO catalog's bump
procedure. All of them are covered by the same weekly
[staleness report](docs/maintenance.md#pins-staleness-job-weekly).

| Input | Default (pin) | Override |
|---|---|---|
| kind node image | `kindest/node:v1.36.4@sha256:099e049362a1526b2db71494e1947aae99bd16290d7c895f2b7ea312e3cbfaed` | `kindNodeImage` |
| OLM release | `v0.46.0` (release manifests verified against reviewed SHA-256 digests `2ecd51a3…`, `3a6cd5ca…`) | `layers.olm.version` (an override has no reviewed digest) |
| OLM configmap registry image | `quay.io/operator-framework/configmap-operator-registry:v1.73.0@sha256:c59709ea…` | `layers.olm.configmapRegistryImage` |
| openshift/api CRDs (33) | the exact commit go.mod pins (`v0.0.0-20261017154047-f94a02c852f1`), manifests digest-verified at fetch | bump go.mod + `make generate` — deliberately not a config knob |
| platform-objects content | regenerated from upstream commits `51052506…` (kube-apiserver-operator) and `cd45079d…` (kube-controller-manager-operator) | `make regenerate` |
| service-ca operator (layer) | `github.com/openshift/service-ca-operator@65de774e…` (release-5.2 — the pinned image's own build labels name the same commit), image `origin-service-ca-operator@sha256:9606cda7…` (the 5.2 tag's linux/amd64 platform manifest, containing the GO-2026-6090 TLS fix — go1.26.10; the tag's manifest list `sha256:1bcd58b3…` recorded for provenance), payload version `5.2.0`; the 13 source manifests committed under `internal/layers/serviceca/manifests/sources`, SHA-pinned in `SourceDigests`, the rendered asset pinned byte-for-byte by its test | constants in `internal/layers/serviceca/pins.go` — see [docs/maintenance.md](docs/maintenance.md) |
| machine-config operator (layer) | `github.com/openshift/machine-config-operator@b995189b…` (release-5.2 — the pinned image's own build labels name the same commit), image `origin-machine-config-operator@sha256:fb094b35…` (the 5.2 tag's linux/amd64 platform manifest; the tag's manifest list `sha256:b2b28fa4…` recorded for provenance), the kube-rbac-proxy sidecar `quay.io/brancz/kube-rbac-proxy@sha256:bb7c6fbf…` (the v0.23.1 tag's linux/amd64 platform manifest — the security round's repin off the HTTP/2-vulnerable origin image; the brancz registry, a second quay repository; list digest `sha256:c280684d…` beside it), payload version `5.2.0`; the 8 source manifests committed under `internal/layers/machineconfig/manifests/sources`, SHA-pinned in `SourceDigests`, the rendered asset pinned byte-for-byte by its test | constants in `internal/layers/machineconfig/pins.go` — see [docs/maintenance.md](docs/maintenance.md) |
| scc-admission builder image | `docker.io/library/golang:1.27.4-alpine@sha256:70bd7dde…` (final stage: `FROM scratch`) | `layers.scc-admission.builderImage` (must be digest-pinned) |
| scc-admission scope | watched namespaces `scc-probe` and `openshift-service-ca` (the service-ca layer's operand — its pods need the UID injection to run; an override replaces the whole list), injected UID `1001` | `layers.scc-admission.*` |
| route-shim builder image | `docker.io/library/golang:1.27.4-alpine@sha256:70bd7dde…` (final stage: `FROM scratch`; the layer's own pin, bumpable independently of scc-admission's, bump it with go.mod's Go version) | deliberately not a config knob — the pin is the layer's constant |
| route-shim scope | watched namespace `default` (consumer-neutral; the StackRox example overrides it to `stackrox`, where its charts release) | `layers.route-shim.*` |
| monitoring catalog (layer) | the operatorhub.io bundle `prometheus@sha256:edcb67e4…` (CSV `0.70.0`; the operator and config-reloader images digest-pinned through its rewrite table, the Prometheus operand `v2.48.0` pinned beside them), served by `opm:v1.73.0@sha256:e5a62206…`; manifests committed under `internal/layers/monitoring/catalog` | constants in `internal/layers/monitoring/monitoringpins` — `make pin-monitoring-catalog` |
| monitoring proof exporter builder | `docker.io/library/golang:1.27.4-alpine@sha256:70bd7dde…` (final stage: `FROM scratch`; the layer's own pin, bumpable independently of scc-admission's and route-shim's, bump it with go.mod's Go version) | deliberately not a config knob — the pin is the layer's constant |
| kind-ocp release (consumer actions) | `v0.1.1` via `go install` | `kind_ocp_version` action input |
| Go toolchain (consumer actions) | `1.27.4` (the pinned release's go.mod minimum) | `go_version` action input |
| actions used by the consumer actions | `actions/setup-go v7.1.0` (create + delete), `actions/checkout v7.0.1` (self-test), SHA-pinned | edit `.github/actions/{create,delete}/action.yml` and
  `.github/workflows/action-self-test.yaml` (see [docs/maintenance.md](docs/maintenance.md)) |

Defaults in this table are this checkout's (`main`). A released binary
carries its tag's defaults: v0.2.0 and earlier still default the
scc-admission scope to `openshift-compliance` — the neutral `scc-probe`
default ships with the next release, as do the service-ca and
machine-config layers (and with them the `scc-probe` +
`openshift-service-ca` watched-namespace default and the two rows
above).

Bump procedures for every pin, and the CI policy, live in
[docs/maintenance.md](docs/maintenance.md).

## Performance and resource budget

Measured on this repo's development machine — Apple M4 Pro, macOS 27.2.1,
Docker Desktop (daemon 28.1.1, 14 CPUs, 7.65 GiB RAM, overlayfs) — with
`create --count 2` (profile `full`) unless noted. The count-2 and
count-6 rows were measured before the service-ca layer existed (the
eight-layer profile; the service-ca image pull and rollouts are not
in them) and at what was then the default count — re-measure before
quoting them against today's nine-layer profile. The default became 1
on 2026-12-04; the `create --count 1` row below is the nine-layer
default create (measured 2026-12-04, after the service-ca layer and
the TLS-fix repin landed; `verify` after it passes all checks in
26 s, `delete` takes ~1.5 s). Your numbers will
differ; the shape is what transfers.

| Operation | Measured |
|---|---|
| cold `create --count 2` (node + builder images pulled, fresh state root; eight-layer era) | 279 s |
| warm `create --count 2` (images cached, fresh state root; eight-layer era) | 273 s |
| re-run `create --count 2` over the same prefix (full reuse — the recovery path; eight-layer era) | 20 s |
| `delete` after `create --count 2` (2 clusters + all state) | ~1 s |
| `verify` after `create --count 2` (2 clusters, all checks; eight-layer era) | 27 s |
| `create --count 1` (profile `full`, all nine layers, node image cached, fresh state root) | 176 s |
| `create --count 6` (profile `full`, image-cached, fresh state root; eight-layer era) | 446 s |
| full integration suite, cold CO image pulls | ~26.5 min |

The `create` rows show the shape of scaling: cluster 1 is created
alone and clusters 2..N concurrently, so wall time grows with the
count but well under proportionally until the daemon's CPU and RAM
saturate. Re-measure rather than interpolate — only the count-1 row
is a nine-layer figure — and treat the daemon's capacity, not
kind-ocp's 64-count cap, as the real limit. Cold and warm have converged at this layer
count: the dominant cost sits inside the ephemeral node containers,
where every fresh node pulls the OLM, prometheus operator, reloader,
and Prometheus images into its own containerd — the daemon-level node
image is most of what cold adds.

Steady-state cost per cluster, measured with `docker stats` on idle
clusters: about **1.8–2.0 GiB RAM** and **8–20 % of one CPU** per node
container (of the 14 the daemon sees) — the monitoring stack (one
Prometheus, the operator, the catalog server, per cluster) roughly
doubled the six-layer-era ~1 GiB. A cluster with opt-in worker nodes
costs one more node container per worker at that same per-node budget
(worker-role nodes run the same pinned node image and the same
per-node operands, the machine-config daemon among them). Disk per cluster: **~1.8 GB** in-node
containerd storage (etcd, logs, and the images every fresh node pulls
— it grows with images loaded into the cluster) plus a **~4 MB**
container layer; the pinned node image (~1.3 GB) is pulled once and
shared by every cluster on the daemon, as are the three locally built
layer images (scc-admission, route-shim, monitoring exporter, ~43 MB
together).

A small disk caps the practical cluster count well below the
64 limit: budget the shared image set plus ~1.8 GB per cluster, and
check `docker system df` before raising `--count`. With the monitoring
stack's per-cluster RAM, the daemon's memory — not the 64-count cap —
is the binding limit well before six full clusters on a 7.65 GiB
daemon.

`--count` is **hard-capped at 64**: create refuses a larger count up
front. Within the cap, clusters 2..N are created concurrently with no
concurrency limiter, so the practical bound is the daemon's capacity.

## Known limitations

- Not OpenShift: no OAuth, console, marketplace, image builds,
  MachineConfig remediation, OpenShift routing, or integrated image
  registry. The `Route` API is served (the real CRD, digest-verified)
  and a Route carries real reachability — a shim controller programs
  a NodePort Service behind each admitted Route, selecting the
  Route's backend, reachable on the cluster node's address — but it
  is not openshift/router: no router-side TLS termination (`edge`
  Routes are refused; a `reencrypt` Route is admitted with
  passthrough semantics, so the client sees the backend's own
  certificate), the published host is a name only (no DNS resolves
  it; the reachable address is the NodePort), and nothing stands
  between Route creation and exposure the way the router's admission
  and cluster network policy do on a real cluster. The registry's
  operator and API are not applied at all. `rhcos4-*` node scans
  cannot work on kind nodes. The layers cover the API surface and
  admission behavior the targeted workloads need — no more.
- No StackRox Central/Sensor or Compliance Operator deployment as
  product functionality (example and verification only). Consumers own
  their e2e test suites.
- No cluster upgrades or Kubernetes version management beyond what
  kind provides.
- Docker only today. The runtime boundary (`provider.ImageBuilder` and
  friends) does not assume Docker; a podman implementation is a follow-up.
- kind-as-library is pinned (`sigs.k8s.io/kind v0.33.0`); its API is less
  stable than a CLI's, contained by the thin provider wrapper.
- Linux host tunings (inotify instance limits) are best-effort with a
  warning; on macOS they are notes.
- The scc-admission webhook's `failurePolicy` is `Ignore` (a wedged
  webhook degrades to OpenShift-absent behavior rather than blocking pod
  creation); its scope is the namespaces it is configured to watch.
- `kubectl get scc` does not work: the pinned upstream SCC CRD declares
  no `shortNames`, and adding one would diverge from the
  digest-verified bytes kind-ocp applies. Use the full resource name:
  `kubectl get securitycontextconstraints`.

## Repository layout and history

Docs: [docs/PLAN.md](docs/PLAN.md) (architecture and design record)
and [docs/maintenance.md](docs/maintenance.md) (bump procedures and CI).

kind-ocp is a productized port of the multi-cluster kind proof in
stackrox PR #23841. The porting map and preserved gotchas are in
docs/PLAN.md §4. The repo was built by an automated multi-agent
development workflow; docs/PLAN.md records the design decisions.

License: Apache-2.0.
