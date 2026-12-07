# kind-ocp

kind-ocp is a CLI that creates N kind clusters (default 1) on one
Docker daemon and applies a configurable set of OpenShift layers to
each. It is not OpenShift — see
[Scope and limitations](docs/reference.md#scope-and-limitations).

## Prerequisites

- **Docker**: a running daemon. `create` needs no other runtime tool —
  no kind CLI, no kubectl, no jq, no openssl, no python.
- **The buildx CLI plugin** for layers that build images
  (scc-admission, route-shim, monitoring). Profile `minimal` builds
  nothing and needs no buildx.
- **kubectl** for the quickstart's inspection commands (kind-ocp
  itself does not use it).
- **Network access**: the layers pull images from Docker Hub and
  quay.io and fetch upstream manifests from GitHub.
- **Platforms**: linux/amd64 and macOS with Docker Desktop.

## Quick start

The install line pipes `install.sh` from this repository's `main`
branch into `bash`. Piping it executes repository-controlled code, and
that code chooses both what to download and which manifest to verify
against; the checksum is transport integrity, not a bound on the
repository. The script resolves the newest published release and
installs the checksum-verified binary to `~/.local/bin`.

```sh
curl -fsSL https://raw.githubusercontent.com/guzalv/kind-ocp/main/install.sh | bash
export PATH="$HOME/.local/bin:$PATH"
kind-ocp create                    # 1 cluster: kind-ocp-1, profile full
kubectl --kubeconfig "$(kind-ocp kubeconfig kind-ocp-1)" get nodes
kubectl --kubeconfig "$(kind-ocp kubeconfig kind-ocp-1)" get clusterversion   # the config.openshift.io API is served
```

```sh
kind-ocp verify
kind-ocp list
kind-ocp delete                    # deletes every <prefix>-<i> cluster and the prefix's state directory
```

## Install

`--version <tag>` pins the release the script installs — the binary
and its `SHA256SUMS` — not the script itself: that is always whatever
`main` serves at the moment. `--bin-dir <dir>` overrides the
destination.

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

The `export PATH` line decides what the step's later `kind-ocp`
commands run: the installer cannot change its caller's PATH, and a
`kind-ocp` already on the runner comes earlier on PATH than the fresh
install. The export does not outlive the step; a later step must
export again or invoke `$HOME/.local/bin/kind-ocp` by its full path.
With `--bin-dir <dir>`, prepend that directory instead.

Each tag's [GitHub release](https://github.com/guzalv/kind-ocp/releases)
carries the four platform binaries
(`kind-ocp-{linux,darwin}-{amd64,arm64}`) and `SHA256SUMS` for manual
download.

## Documentation

- [Reference](docs/reference.md) — the layers, configuration, state
  and verify, what is proven, scope and limitations, building from
  source.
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

License: Apache-2.0.
