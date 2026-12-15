# Review findings hardening

Findings from the 2026-12-15 production-readiness review
(~/ai/current-work/kind-ocp-review-2026-12-15.md on the author's
machine; kind-ocp-review.md on the review-findings branch), addressed
one gated increment per roadmap item (docs/PLAN.md §7).

## 2026-12-15 — delete proves ownership before removing anything (must-1)

**Status:** Landed  **Commits:** this change (round run_00mxoo3ykg_f4a6bd556014, branch review-findings-fixes)

### What
- `kindocp.Delete` is proof-required: a live `<prefix>-<n>` cluster is
  deleted only when its state record exists and
  `record.InstanceID` equals the live kube-system UID, read through the
  state-tree kubeconfig. Every matching cluster is proven before
  anything is deleted — the run is all-or-nothing.
- Refusals (each wrapping the new `kindocp.ErrUnproven`): no record,
  unbound record with a live cluster, unreadable identity, instance
  mismatch. A refusal deletes nothing and leaves the state tree in
  place, naming the recovery path.
- `DeleteOptions{Recover: true}` (CLI: `delete --recover`) removes
  every generated-shape cluster without the proof; the boundary,
  pinned-tree, and exact-shape rules all still hold. The CLI prints
  the pasteable `--recover` command on a refusal.
- Create's refusals whose remedy a plain delete can no longer deliver
  (unmanaged cluster, unbound record, different instance) name
  `--recover`.

### Why
Review must-1: delete removed `p-1` with no ownership record (reproduced
through the fake provider), so a developer who switched Docker contexts
could erase another context's clusters and state. create already refused
to adopt foreign clusters; delete held no such proof.

### How
- `internal/state`: two read-only, tree-pinned accessors on `Removal` —
  `Record` and `CheckKubeconfig` — so the proof pass reads only, never
  creates state (the captured-root path stays delete-pass-only).
- `kindocp`: `Delete(ctx, opts ...DeleteOptions)` — variadic, so the
  public API stays source-compatible for existing callers; candidates
  are sorted so the first-refusal message is deterministic.
- `internal/cli/delete.go`: `--recover` flag; on `ErrUnproven` prints
  `kind-ocp delete --recover <scoped flags>` (the `--config ''` pin
  included, `scopeFlags` reused).
- Integration suite: cleanups registered before create now use
  `Recover` (they exist to reclaim clusters a failed create left
  unbound — exactly what plain delete now refuses); success-path
  delete assertions stay plain and keep proving normal delete. The
  replacement-hazard tests assert the new refusals before recovering.
- Docs: PLAN §3.4, the Delete doc comment, troubleshooting.md's
  Recovery paths.

### Decisions & trade-offs
- All-or-nothing per run (PO decision at scoping): one unproven
  candidate aborts, never a partial delete.
- Proof is the record-vs-live UID comparison through the state-tree
  kubeconfig (PO decision): two same-named clusters on two daemons
  both reachable from one host can still fool it — the kubeconfig
  answers for the recorded cluster, not necessarily the listed one.
  Accepted at scoping; the wrong-context cases the review described
  (other daemon unreachable or empty) refuse correctly.
- Records whose clusters are gone still ride along with a successful
  delete's tree removal, per the scoping decision — including the
  wrong-context case where the other daemon lists nothing: records
  are then removed without any cluster being touched. Distinguishing
  that from out-of-band removal is not possible from one host.
- The variadic options shape over a breaking signature change: ~45
  call sites (integration suite, publicapi) keep compiling, and the
  safe default propagates to all of them.

### Testing / verification
- Unit (`go test -count=1 ./...`, umask 022): green, including new
  `TestDeleteProvesOwnership` (8 subtests: proven deletes, no-record,
  foreign same-named, unreadable identity, all-or-nothing,
  unbound-yields-to-recover, bound leftovers, absent-cluster records)
  and the extended pinned tests (TestCreateReadinessTimeoutKeepsCluster,
  TestDeleteExactGeneratedShapeOnly, the mid-delete refusal series,
  the CLI cleanup-command test now pasting through the refusal to the
  printed --recover command).
- The umask 0002 stackrox failures (should-10) reproduce exactly as
  the review described, with and without this change — that package
  is untouched; its fix is the should-10 increment.
- `make lint` clean; `go vet -tags integration ./test/integration/...`
  clean.
- Live daemon exercise (`go test -tags integration -count=1`, umask 022,
  Docker 29.1.3): `TestCreateDeleteLifecycleMinimal` (the foreign state
  root's plain delete refused with ErrUnproven and the owning root's
  delete still removed the cluster),
  `TestSameNameReplacementRejected` and
  `TestInterruptedCreateReplacementRejected` (plain deletes through the
  foreign/unbound roots refused; the `--recover` runs removed the
  clusters) — all three PASS (229 s for the set); `docker ps -aq`
  empty afterward (cleanups reclaimed everything).

### Follow-ups
- The remaining six roadmap items (must-2, must-3, should-8, should-10,
  should-7, should-6) are unchecked in PLAN §7 with their acceptance
  criteria.
