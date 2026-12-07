# kind-ocp troubleshooting

## Recovery paths

`delete` removes every cluster named `<prefix>-<i>` — including
clusters kind-ocp did not create — and the prefix's state directory,
even when no matching container remains. Where a path below says to
run it, first confirm every matching cluster on the daemon and the
prefix's state directory are yours to remove; if one is not, leave
it in place and create under a different `--prefix`.

1. **`create` failed during layer apply** — the cluster's layers were
   partially applied and its record is `pending` but *bound* to the
   live cluster instance. Correct the failure's cause, then re-run
   the same `create` command: a matching bound record is reused, the
   layers apply again in order, and the record completes. `create`
   never deletes a failed cluster — it stays in place for the retry.
   To start over instead, run the `kind-ocp delete` command the
   failed run printed.
2. **`create` failed before the record was bound, or the record is
   unbound or was replaced** — a failed provisioning can leave a
   cluster with no record at all; a node-ready failure on a fresh
   cluster leaves a pending record with no instance binding (a retry
   of a bound record keeps its binding); and a cluster re-created
   under the same name is a different instance. create refuses to
   reuse any of these ("not bound to a cluster instance", "no state
   record", "different instance", or an
   image/profile mismatch) — kind-ocp never removes or upgrades
   applied layers, so it refuses to adopt a cluster it cannot prove
   is the one it recorded. If the blocking cluster is this prefix's
   own leftover, run `kind-ocp delete`, then `create` again. If it is
   someone else's same-named cluster, leave it and create under a
   different `--prefix`.
3. **`delete` stopped on the first error** — re-run `kind-ocp delete`.
   It is idempotent: already-deleted clusters and absent state are not
   errors, so a re-run continues where the stopped one left off.
4. **An unsafe state root blocks cleanup** — delete refuses to run at
   all when the per-prefix state directory exists but does not verify
   as kind-ocp's (wrong owner or permissions, symlinks, no state
   marker). The refusal names the exact problem and path; resolve what
   it names (fix ownership or modes, move an unrelated directory
   aside, point `--state-root` at the intended root), then re-run
   `delete`. Nothing is removed until the directory and its marker
   verify.

A cluster that vanished *entirely* — no container, no state record —
is caught by whole-prefix `verify` (run with no cluster names): its
count assertion compares the inventory against the expected count
create persisted, and FAILs naming the missing cluster. Re-run the
**original** `create` command — same prefix,
configuration, and `--count`: clusters still present are reused when
they match and the missing one is built fresh. A create with a
*smaller* `--count` is a supported downscope, but it clears the
failure only when the smaller count excludes every missing cluster
(`<prefix>-1` is excluded by none).

## A group-writable state root blocks create

The state tree holds cluster-admin kubeconfigs, so kind-ocp refuses a
group- or world-writable ancestor of its state root unless it carries
the sticky bit (which is what makes `/tmp` acceptable in the chain).
Other tools can leave `~/.local` group-writable. When create fails
with "is group-writable", either tighten the directory the error names
(`chmod g-w ~/.local`) or point the state root at a private location
(`--state-root`, or `XDG_STATE_HOME`).

## macOS pitfalls

- `/var/run/docker.sock`, when present on macOS, is usually a symlink
  to the Docker Desktop daemon's socket, and that symlink's target has
  been observed to change. If the default endpoint misbehaves, pin it
  explicitly:
  `export DOCKER_HOST=unix://$HOME/.docker/run/docker.sock`.
- buildx must be discoverable in the same shell `create` runs from:
  `docker buildx version` must succeed there. When `DOCKER_CONFIG` is
  set, Docker looks for CLI plugins under `${DOCKER_CONFIG}/cli-plugins`
  instead of `~/.docker/cli-plugins`; the system plugin directories
  and any `cliPluginsExtraDirs` are still searched, so a
  `DOCKER_CONFIG` tree without buildx only breaks the lookup when no
  other searched directory carries the plugin. If the command fails,
  check which directory actually holds it.
- Source builds on macOS must keep cgo enabled (the default): a
  `CGO_ENABLED=0` darwin build fails closed on the state tree's
  extended-ACL checks.
- The service-ca layer's operator image is linux/amd64-only: on
  Apple-Silicon hosts its pods run only where the daemon supports
  amd64 emulation. Docker Desktop ships the qemu interpreters (the
  configuration the layer is tested on); the rollout waits cover the
  slower emulation path.

## `kubectl get scc` does not work

The pinned upstream SCC CRD declares no `shortNames`, and adding one
would diverge from the digest-verified bytes kind-ocp applies. Use the
full resource name: `kubectl get securitycontextconstraints`.
