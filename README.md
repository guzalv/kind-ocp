# kind-ocp

kind-ocp is a Go CLI and importable library that creates kind clusters
on one Docker daemon and applies a configurable set of OpenShift
layers to each: the real `openshift/api` CRDs, OLM, the platform
singletons and SCCs, and a mutating webhook that emulates SCC-style
UID admission. Work that targets OpenShift — operators, charts and
manifests, admission behavior, CI jobs — runs against that API surface
without an OpenShift cluster. It is not OpenShift; see
[Scope and limitations](docs/reference.md#scope-and-limitations).

## Quick start

```sh
curl -fsSL https://raw.githubusercontent.com/guzalv/kind-ocp/main/install.sh | bash
export PATH="$HOME/.local/bin:$PATH"   # default install dir; the installer prints this hint when it is off PATH
kind-ocp create                    # 1 cluster: kind-ocp-1, profile full
kubectl --kubeconfig "$(kind-ocp kubeconfig kind-ocp-1)" get nodes
```

```sh
NAME                       STATUS   ROLES                  AGE     VERSION
kind-ocp-1-control-plane   Ready    control-plane,master   2m14s   v1.36.4
```

```sh
kubectl --kubeconfig "$(kind-ocp kubeconfig kind-ocp-1)" get clusterversion
```

```sh
NAME      VERSION   AVAILABLE   PROGRESSING   SINCE   STATUS
version
```

`clusterversion` — every real OpenShift's upgrade object — resolving
at all is the point: the `config.openshift.io` API surface is served.

```sh
kind-ocp verify                    # one PASS/FAIL/SKIP line per check
kind-ocp list                      # name, context, state, layers per cluster
kind-ocp delete                    # removes the clusters and all state
```

The repo creates clusters; it deploys nothing on them. The repo's own
recipes — [Strimzi](examples/strimzi) and
[StackRox](examples/stackrox) — and the
[Compliance Operator proof](docs/reference.md#what-is-proven) run
against exactly these clusters. They are examples and proofs, not
product functionality.

Or use it as a library — the CLI is a thin skin over the same façade
(`github.com/guzalv/kind-ocp/{config,kindocp}`):

```go
cfg, _ := config.Resolve(config.Flags{}, config.Env{})
client, _ := kindocp.New(kindocp.Options{Config: cfg, Log: slog.Default()})
records, _ := client.Create(ctx)   // create-or-reuse, layers applied
```

## Install

The quickstart's line pipes `install.sh` from this repository's `main`
branch into `bash` (it is plain POSIX sh, so `sh` works too). The
script detects the platform (Darwin/Linux, x86_64/arm64), resolves the
newest published release once through GitHub's `releases/latest`
redirect, downloads that release's binary and `SHA256SUMS`, and
installs only after the checksum verifies — to `~/.local/bin` by
default, never with sudo; unknown platforms are refused. `--version
<tag>` pins the release the script installs — the binary and its
`SHA256SUMS` — not the script itself: that is always whatever `main`
serves at the moment. `--bin-dir <dir>` overrides the destination.
Piping the script executes repository-controlled code, and that code
chooses both what to download and which manifest to verify against;
the checksum is transport integrity, not a bound on the repository.

In CI, do not pipe the fetch. A pipeline reports only the last
process's status, so a failed download can exit 0 with nothing
installed — and a binary already on the runner then runs instead of
the pin. Fetch the script to a private file and stop the step on every
failure:

```sh
tmp="$(mktemp)" || exit $?
trap 'rm -f "$tmp"' EXIT
curl -fsSL -o "$tmp" \
  https://raw.githubusercontent.com/guzalv/kind-ocp/main/install.sh || exit $?
sh "$tmp" --version v0.2.0 || exit $?
export PATH="$HOME/.local/bin:$PATH"   # the pin: a kind-ocp already on PATH would shadow it
```

Each line stops the step with the failing command's own status, and
the trap removes the file either way. The `export PATH` line decides
what the step's later `kind-ocp` commands run: the installer cannot
change its caller's PATH, and a `kind-ocp` already on the runner —
preinstalled on the image, or left by an earlier setup step — comes
earlier on PATH than the fresh install. The export does not outlive
the step; a later step must export again or invoke
`$HOME/.local/bin/kind-ocp` by its full path. With `--bin-dir <dir>`,
prepend that directory instead.

Each tag's GitHub release carries five files —
`kind-ocp-{linux,darwin}-{amd64,arm64}` and `SHA256SUMS` — for manual
download and verification:

```sh
base="https://github.com/guzalv/kind-ocp/releases/download/<tag>"
curl -fsSLO "$base/kind-ocp-darwin-arm64"   # or your platform's artifact
curl -fsSLO "$base/SHA256SUMS"
shasum -a 256 -c --ignore-missing SHA256SUMS   # linux: sha256sum -c --ignore-missing SHA256SUMS
chmod +x kind-ocp-darwin-arm64
```

`--ignore-missing` lets a directory holding only some of the five
files verify the ones present. The linux binaries are static ELF; the
darwin binaries are cgo builds (the macOS ACL privacy checks require
one). The release procedure is in
[docs/maintenance.md](docs/maintenance.md).

## Prerequisites

- **Docker**: a running daemon. `create` needs no other runtime tool —
  no kind CLI, no kubectl, no jq, no openssl, no python.
- **The buildx CLI plugin** for the full profile: the scc-admission
  layer builds its webhook image with `docker build`. Profile
  `minimal` builds nothing and needs no buildx.
- **kubectl** for the quickstart's inspection commands (kind-ocp
  itself does not use it).
- **Network access** to `docker.io`, `quay.io`, `github.com`, and
  `raw.githubusercontent.com` — the node and builder images, the OLM
  operator image and release manifests, and the OpenShift CRDs.
- **Go 1.27.4 or newer** to build from a checkout; the install line
  and the release binaries need no Go toolchain.
- **Platforms**: linux/amd64 and macOS with Docker Desktop.
- **State**: create writes
  `${XDG_STATE_HOME:-~/.local/state}/kind-ocp` and stores
  cluster-admin kubeconfigs there (tree 0700, files 0600, verified on
  every access). A group-writable ancestor is refused — see
  [troubleshooting](docs/troubleshooting.md#a-group-writable-state-root-blocks-create).

## Documentation

- [Reference](docs/reference.md) — the layers, configuration, state
  and verify, what is proven, scope and limitations, resource budget.
- [Troubleshooting](docs/troubleshooting.md) — recovery paths, the
  group-writable state root, macOS pitfalls.
- [GitHub Actions](docs/github-actions.md) — kind-ocp clusters in
  consumer CI.
- [Maintenance](docs/maintenance.md) — the pin inventory, bump and
  release procedures, CI.
- [docs/PLAN.md](docs/PLAN.md) — architecture and design record.

Examples: [Strimzi](examples/strimzi) (Kafka operators with
cross-cluster replication) and [StackRox](examples/stackrox) (Central
on one cluster, Sensors on the others).

kind-ocp is a productized port of the multi-cluster kind proof in
stackrox PR #23841; the porting map is in docs/PLAN.md §4.

License: Apache-2.0.
