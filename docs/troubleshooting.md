# kind-ocp troubleshooting

## Recovery paths

`delete` removes every cluster named `<prefix>-<i>` **that kind-ocp can
prove it owns**, and the prefix's state directory. A live cluster is
deleted only when its state record exists and matches the live cluster
two ways: the control-plane container the runtime reports for it must
be the one create recorded, and the instance UID its exported
kubeconfig serves must match the record — both read through the
candidate on the selected daemon, so a
same-named cluster on another daemon is never mistaken for the
recorded one. Every matching cluster is proven
before anything is deleted, so one unproven cluster aborts the run
with nothing deleted. When the selected daemon lists no matching
cluster at all, a cached kubeconfig that still answers — recorded or
not — refuses the run too: the endpoint it names is live, so the
selected daemon or context may be the wrong one, and the state tree
stays in place; `--recover` would erase that tree — an answering cache
included — without removing any cluster from the
selected daemon, so the remedy is the `DOCKER_HOST` or docker context
the refusal names, never `--recover`. `delete --recover`
removes every `<prefix>-<i>`
cluster without the ownership proof — the path for a candidate the
refusal named: kind-ocp's own leftover from an interrupted create (a
half-created cluster carries no record; a create that died before the
API answered leaves an unbound one), or a same-named foreign cluster
whose owner has been checked with. Where a path below says to run it,
first confirm every matching cluster on the daemon and the prefix's
state directory are yours to remove; if one is not, leave it in place
and create under a different `--prefix`.

`delete` resolves its own prefix and state root, so a cleanup must
carry the failed run's scope. Run the `kind-ocp delete` command the
failed create printed, if it printed one — a create that fails
before its configuration loads prints no cleanup command — otherwise
pass that run's effective `--prefix` and `--state-root` with
`--config ''`, against the same Docker daemon. Retry a failed delete
with the same scoped command.

1. **`create` failed during layer apply** — the cluster's layers were
   partially applied and its record is `pending` but *bound* to the
   live cluster instance. Correct the failure's cause, then re-run
   the same `create` command: a matching bound record is reused, the
   layers apply again in order, and the record completes. `create`
   never deletes a failed cluster — it stays in place for the retry.
   To start over instead, run the printed delete command.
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
   own leftover, run the scoped delete with `--recover`, then
   `create` again. If it is someone else's same-named cluster, leave
   it and create under a different `--prefix`.
3. **`delete` stopped on the first error** — it is idempotent:
   already-deleted clusters and absent state are not errors, so a
   re-run continues where the stopped one left off. A plain delete
   that was canceled or timed out also stops at its check before the
   cleanup — its records may still back live clusters — and
   re-running the same command resumes it. A refusal reporting the
   cluster's node containers as still listed after the daemon
   accepted their removal ("refusing to report cluster … deleted …
   still lists its node containers"), or as unacknowledged by the
   removal ("… did not acknowledge removing its node containers"),
   is the same stop: a zero exit from `docker rm` is the daemon
   accepting the removal, not completing it — the rm prints each
   container it removes, a forced removal of containers the daemon
   does not know exits zero and prints nothing (containers removed
   out of band mid-run, or a removal that has not reached them),
   and an unacknowledged ID is unconfirmed, not proven gone — so
   delete confirms the removal on the rm's own output plus one
   fresh selection, both against one Docker connection resolved once
   up front and pinned onto every call (the active context's name
   through `--context`, resolved as the CLI itself resolves it and
   keeping the context's own TLS material) so a `docker context
   use` mid-run cannot reroute any
   of them, before reporting the cluster deleted, and keeps the
   records while the removal is unconfirmed. A delete that cannot
   resolve that connection ("refusing to delete … cannot resolve the
   Docker connection …") is the same stop before anything runs. Re-run
   delete, and if the containers remain after the re-run, inspect
   the daemon (`docker ps -a`) — a removal that never completes is
   a daemon problem, not a proof problem.
4. **`delete` refused to prove ownership** — a matching cluster has
   no record, an unbound record, or an identity that does not match
   its record (a different Docker context, a foreign cluster, or an
   interrupted create). Identity is checked two ways: the cluster's
   control-plane container must be the one create recorded, and the
   instance UID its export serves must match the record — the export's
   endpoint and CA come from the candidate's own container, so a
   matching UID alone is data the candidate can serve, while the
   container ID was assigned by the runtime at create. A record whose
   create predates the container binding refuses too; the refusal says
   so — create does not establish the binding on reuse (a matching
   instance ID is data the live cluster served, not proof of the
   container behind the name), so select the `DOCKER_HOST` or docker
   context it was created in if the selected one is wrong, or remove
   the cluster with `--recover` and re-create. Nothing was deleted.
   Read the
   refusal's
   remedy before reaching for `--recover`. When it names the
   `DOCKER_HOST` or docker context — for a kubeconfig in the state
   tree that "still answers" (recorded or not; any answer counts: a
   response the credential cannot read from — an unauthorized or
   forbidden one, a redirect, a body that dies mid-transfer, a payload
   nothing could decode — still proves the endpoint live), or a live
   cluster
   that is "a different instance" than its record or whose
   "control-plane container does not match" it, or for a removal that
   reports the verified container "is not among the containers the
   removal selected" (the run proved the cluster and then its
   selection found nothing: the cluster was removed mid-run, or the
   active Docker context changed between the proof and the removal
   with every docker call resolving it on its own, so an empty
   selection is never evidence the cluster is gone) — the selected
   daemon may be the wrong one: an answer does not prove which daemon
   owns the cluster, or that its identity matches the record. Select
   the `DOCKER_HOST` or docker context that cluster was created in
   and re-run the delete there. `--recover` erases the records while
   the cluster stays live on the other daemon, so it is the wrong
   tool for those refusals unless losing the records is the goal.
   When the refusal says the kubeconfig cached for a cluster is not
   a private, caller-owned file, fix what it names (permissions,
   ownership) or remove that file — `--recover` hits the same
   refusal. A cache whose *content* is damaged no longer blocks the
   delete: nothing decodes it, and the whole tree is removed on
   success.
5. **An unsafe state root blocks cleanup** — delete refuses to run at
   all when the per-prefix state directory exists but does not verify
   as kind-ocp's (wrong owner or permissions, symlinks, no state
   marker). The refusal names the exact problem and path; resolve what
   it names (fix ownership or modes, move an unrelated directory
   aside, point `--state-root` at the intended root), then re-run
   the scoped delete.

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

## `kubectl get scc` does not work

The pinned upstream SCC CRD declares no `shortNames`, and adding one
would diverge from the digest-verified bytes kind-ocp applies. Use the
full resource name: `kubectl get securitycontextconstraints`.
