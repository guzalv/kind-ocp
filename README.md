# kind-ocp

kind-ocp is a CLI that creates one or more kind clusters on one
Docker daemon and applies a configurable set of OpenShift layers to
each. It is not OpenShift — see
[Scope and limitations](docs/reference.md#scope-and-limitations).

## Prerequisites

- **Docker**: a running daemon and the `docker` CLI on PATH —
  kind-ocp drives Docker through the CLI.
- **The buildx CLI plugin** for layers that build images
  (scc-admission, route-shim, monitoring). Profile `minimal` builds
  nothing and needs no buildx.
- **kubectl** for the quickstart's inspection commands.
- **The install line** needs `curl`, `bash`, and a SHA-256 tool
  (`sha256sum` or `shasum`).
- **Network access**: the layers pull images from Docker Hub and
  quay.io and fetch upstream manifests from GitHub.
- **Platforms**: linux/amd64 and macOS with Docker Desktop. The
  linux/arm64 binary is published and smoke-tested, but the full
  profile's service-ca image is amd64-only and runs on arm64 hosts
  only where the daemon emulates amd64 — on macOS, see
  [pitfalls](docs/troubleshooting.md#macos-pitfalls).

## Install

The install line pipes [install.sh](install.sh) from this
repository's `main` branch into `bash`; the pipe executes whatever
`main` serves, so read the script before running it. The script
resolves the newest published release and installs the
checksum-verified binary to `~/.local/bin`:

```sh
curl -fsSL https://raw.githubusercontent.com/guzalv/kind-ocp/main/install.sh | bash
export PATH="$HOME/.local/bin:$PATH"
```

Published [releases](https://github.com/guzalv/kind-ocp/releases)
carry the four platform binaries
(`kind-ocp-{linux,darwin}-{amd64,arm64}`) and `SHA256SUMS` for manual
download. `--version <tag>` pins the release the script installs —
the binary and its `SHA256SUMS` — not the script itself: that is
always whatever `main` serves at the moment. `--bin-dir <dir>`
overrides the destination.

In CI, do not pipe the fetch. A pipeline reports only the last
process's status, so a failed download can exit 0 with nothing
installed — and a binary already on the runner then runs instead of
the pin. Fetch the script to a private file and stop the step on
every failure:

```sh
tmp="$(mktemp)" || exit $?
trap 'rm -f "$tmp"' EXIT
curl -fsSL -o "$tmp" \
  https://raw.githubusercontent.com/guzalv/kind-ocp/main/install.sh || exit $?
sh "$tmp" --version v0.2.0 || exit $?
export PATH="$HOME/.local/bin:$PATH"   # the pin: a kind-ocp already on PATH would shadow it
```

The `export PATH` line does not outlive the step: a later step must
export again or call `$HOME/.local/bin/kind-ocp` by full path. With
`--bin-dir <dir>`, prepend that directory instead.

## Quick start

The commands below assume a shell with no `KIND_OCP_*` variables set
and a daemon where the default `kind-ocp` prefix is unused. `delete`
removes every cluster named `<prefix>-<i>` — including clusters
kind-ocp did not create — and the prefix's state directory, so on a
daemon shared with other kind users pass an unused `--prefix` to
every kind-ocp command below and use the cluster name it prints
(`<prefix>-1`) in the kubeconfig lines.

```sh
kind-ocp create                    # 1 cluster: kind-ocp-1, profile full
kubectl --kubeconfig "$(kind-ocp kubeconfig kind-ocp-1)" get nodes
kubectl --kubeconfig "$(kind-ocp kubeconfig kind-ocp-1)" get clusterversion   # the config.openshift.io API is served
```

```sh
kind-ocp verify
kind-ocp delete
```

## Documentation

- [Reference](docs/reference.md) — the layers, configuration, state
  and verify, what is proven, scope and limitations, building from
  source.
- [Troubleshooting](docs/troubleshooting.md) — recovery paths, the
  group-writable state root, macOS pitfalls.
- [GitHub Actions](docs/github-actions.md) — kind-ocp clusters in
  consumer CI.
- [Maintenance](docs/maintenance.md) — the pin inventory, bump and
  release procedures.
- [docs/PLAN.md](docs/PLAN.md) — architecture and design record.

Examples: [Strimzi](examples/strimzi) (Kafka operators with
cross-cluster replication) and [StackRox](examples/stackrox) (Central
on one cluster, Sensors on the others).

License: Apache-2.0.
