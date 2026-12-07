# kind-ocp troubleshooting

## Recovery paths

Four failure shapes, each resting on a documented behavior:

1. **`create` failed mid-run** — a cluster's layers were partially
   applied and its record is `pending` but *bound* to the live cluster
   instance. Re-run the same `create` command: a matching bound record
   is reused, every layer re-applies under the same field manager
   (server-side apply converges), and the record completes. Failed
   clusters are never deleted by kind-ocp — they stay in place for
   exactly this retry. To start over instead, run the `kind-ocp
   delete` command the failed run printed.
2. **A cluster is unbound or was replaced** — create refuses to reuse
   it ("not bound to a cluster instance", "different instance", or an
   image/profile mismatch). kind-ocp never removes or upgrades applied
   layers, so it refuses to adopt a cluster it cannot prove is the one
   it recorded. Run `kind-ocp delete`, then `create` again.
3. **`delete` stopped on the first error** — re-run `kind-ocp delete`.
   It is idempotent: already-deleted clusters and absent state are not
   errors, so a re-run continues where the stopped one left off.
4. **An unsafe state root blocks cleanup** — delete refuses to run at
   all when the per-prefix state directory exists but does not verify
   as kind-ocp's (wrong owner or permissions, symlinks, no state
   marker). The refusal names the exact problem and path; resolve what
   it names (fix ownership or modes, remove the unrelated directory,
   point `--state-root` at the right place), then re-run `delete`.
   Nothing is removed until the tree verifies.

A cluster that vanished *entirely* — no container, no state record —
is caught by `verify`'s cluster-count assertion (it FAILs naming the
cluster). Re-run the **original** `create` command — same prefix,
configuration, and `--count`: clusters still present are reused when
they match and the missing one is built fresh. A create with a
*smaller* `--count` is a supported downscope, but it clears the
failure only when the smaller count excludes every missing cluster
(`<prefix>-1` is excluded by none). Match the count the FAIL line
reports.

## A group-writable state root blocks create

The state tree holds cluster-admin kubeconfigs, so kind-ocp refuses a
group-writable ancestor of its state root. Systems with umask 002 (the
Debian `usergroups` default) leave `~/.local` 0775, and other tooling
can do the same. When create fails with "is group-writable", either
tighten the directory the error names (`chmod g-w ~/.local`) or point
the state root at a private location (`--state-root`, or
`XDG_STATE_HOME`) — the error carries both remedies. A fresh machine
is fine: kind-ocp creates a missing `~/.local` 0700 and `install.sh`
creates it 0755; neither leaves it group-writable.

## macOS pitfalls

Environment constraints, not kind-ocp defects:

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
- The service-ca layer's operator image is linux/amd64-only: on
  Apple-Silicon hosts its pods run under Docker Desktop's built-in
  qemu emulation — nothing to install, but the rollout waits cover the
  slower emulation path.

## `kubectl get scc` does not work

The pinned upstream SCC CRD declares no `shortNames`, and adding one
would diverge from the digest-verified bytes kind-ocp applies. Use the
full resource name: `kubectl get securitycontextconstraints`.
