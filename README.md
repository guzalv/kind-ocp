# kind-ocp

kind-ocp is a Go CLI and importable library that creates kind clusters
on one Docker daemon and applies a configurable set of OpenShift
layers to each: the real `openshift/api` CRDs, OLM, the platform
singletons and SCCs, and a mutating webhook that emulates SCC-style
UID admission. Work that targets OpenShift — operators, charts and
manifests, admission behavior, CI jobs — runs against that API surface
without an OpenShift cluster. It is not OpenShift; see
[Scope and limitations](docs/reference.md#scope-and-limitations).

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
- **Platforms**: linux/amd64 and macOS with Docker Desktop.

## Quick start

```sh
curl -fsSL https://raw.githubusercontent.com/guzalv/kind-ocp/main/install.sh | bash
export PATH="$HOME/.local/bin:$PATH"   # default install dir; the installer prints this hint when it is off PATH
kind-ocp create                    # 1 cluster: kind-ocp-1, profile full
kubectl --kubeconfig "$(kind-ocp kubeconfig kind-ocp-1)" get nodes
kubectl --kubeconfig "$(kind-ocp kubeconfig kind-ocp-1)" get clusterversion   # the config.openshift.io API is served
```

```sh
kind-ocp verify                    # one PASS/FAIL/SKIP line per check
kind-ocp list                      # name, context, state, layers per cluster
kind-ocp delete                    # deletes all clusters with the prefix and clears all state
```

## Install

The quickstart's line pipes `install.sh` from this repository's `main`
branch into `bash` (it is plain POSIX sh, so `sh` works too). The
script detects the platform, resolves the newest published release
through GitHub's `releases/latest` redirect, and installs the
checksum-verified binary to `~/.local/bin` — never with sudo; unknown
platforms are refused. `--version <tag>` pins the release the script
installs — the binary and its `SHA256SUMS` — not the script itself:
that is always whatever `main` serves at the moment. `--bin-dir <dir>`
overrides the destination. Piping the script executes
repository-controlled code, and that code chooses both what to
download and which manifest to verify against; the checksum is
transport integrity, not a bound on the repository.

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
download and verification: `sha256sum -c --ignore-missing SHA256SUMS`
(macOS: `shasum -a 256 -c --ignore-missing SHA256SUMS`), then
`chmod +x` the binary. `--ignore-missing` skips the artifacts you did
not download.

## Documentation

- [Reference](docs/reference.md) — the layers, configuration, state
  and verify, what is proven, scope and limitations, resource budget,
  building from source.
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
