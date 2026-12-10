# kind-ocp

kind-ocp is a CLI that creates one or more kind clusters on one
Docker daemon and applies a configurable set of OpenShift layers to
each. It is not OpenShift — see
[Scope and limitations](docs/reference.md#scope-and-limitations).

## Install

The install line needs `curl`, `bash`, and a SHA-256 tool
(`sha256sum` or `shasum`). It pipes [install.sh](install.sh) from
this repository's `main` branch into `bash`; the pipe executes
whatever `main` serves, so read the script before running it. The
script resolves the newest published release and installs the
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

In CI, do not pipe the fetch. A pipeline without `pipefail`
reports only the last process's status, so a failed download can
exit 0 with nothing installed — and a binary already on the runner
then runs instead of the pin. Fetch the script to a private file
and stop the step on every failure:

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

The quick start needs:

- a running Docker daemon and the `docker` CLI on PATH;
- the buildx CLI plugin, for the layers that build images
  (scc-admission, route-shim, monitoring);
- `kubectl`, for the inspection commands below;
- network access: the layers pull images from Docker Hub and
  quay.io and fetch upstream manifests from GitHub.

A command that needs a missing prerequisite aborts with what to
fix: every command checks the Docker CLI and daemon, and `create`
requires the buildx plugin only when a selected layer builds
images (profile `minimal` builds nothing). The remaining items —
kubectl, network access — are on you.

Platforms: linux/amd64 and macOS with Docker Desktop. On arm64 hosts
the full profile's service-ca image is amd64-only and runs only
where the daemon emulates amd64.

Use the latest release for this quick start. The commands also
assume a shell with no `KIND_OCP_*` variables set and the default
`kind-ocp` prefix unused in Docker and in the state root. With no
arguments, `create` builds one cluster — `kind-ocp-1` — with the
full profile. `delete` removes every cluster named `<prefix>-<i>` —
including clusters kind-ocp did not create — and the prefix's state
directory even when no matching container remains. Where the daemon
or the state root is shared with other kind users, pass an unused
`--prefix` to every kind-ocp command below and use the cluster name
it prints (`<prefix>-1`) in the `kind-ocp kubeconfig` line.

```sh
kind-ocp create &&
kubeconfig="$(kind-ocp kubeconfig kind-ocp-1)" &&
kubectl --kubeconfig "$kubeconfig" get nodes &&
kubectl --kubeconfig "$kubeconfig" get clusterversion
```

A failed `create` can leave a live cluster with a working
kubeconfig, so a successful inspection would not mean a working
cluster. An empty `--kubeconfig` value would make kubectl fall back
to the ambient kubeconfig.

```sh
kind-ocp verify
kind-ocp delete
```

## Documentation

- [Reference](docs/reference.md)
- [Troubleshooting](docs/troubleshooting.md)
- [GitHub Actions](docs/github-actions.md)
- [Maintenance](docs/maintenance.md)
- [Comparisons — why kind-ocp instead of OpenShift, ROSA-HCP, CRC, MicroShift, MINC, SNO, or plain kind?](docs/comparisons.md)
- [Roadmap and design records — maintainers](docs/PLAN.md)

Examples: [Strimzi](examples/strimzi) (Kafka operators with
cross-cluster replication) and [StackRox](examples/stackrox) (Central
on one cluster, Sensors on the others).

License: [Apache-2.0](LICENSE).
