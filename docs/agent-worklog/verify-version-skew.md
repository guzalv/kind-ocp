# Verify version skew — creator/verifier version diagnosis

Standing behavior lives in PLAN.md §3.4 (the record's `creatorVersion`)
and §3.6 (the skew line) once the round lands. This file records the
change events.

## 2026-12-17 — the round: version command, creator stamping, skew-named diagnosis (run_00mxrazk4j_1ec86f97933a, branch fix/verify-version-skew)

**Status:** All increments implemented, empirically verified, and gate-hardened (D1 repro, D2 `kind-ocp version`, D3+D4+D5, two review-gate fix rounds); draft PR #25 is open for local-orchestrator's merge review  **Commits:** see the branch; draft PR: https://github.com/stackrox/kind-ocp/pull/25

### What
`kind-ocp version` (one version source shared by the CLI and the
kindocp library: the kind-ocp module's version in Go's build info —
Main's for a binary built from this module, the kind-ocp dependency's
for a downstream embedding, never the host application's; the tag at
a release tag, which the release workflow's clean tag checkout
already yields, a commit-naming pseudo-version on any other checkout);
create
records the creating build's version in the state record; verify emits
an advisory skew-naming WARN row per cluster on mismatch; the
routeshim and
monitoring drift errors name creator/verifier skew as a possible cause;
examples/stackrox/README.md ties the recipe's library link to the
installed binary, and the documented example commands carry
`go run -buildvcs=true` (a plain `go run` build records no version).
Roadmap item and increment checklist: PLAN.md §7.

### Why
A cluster created through one kind-ocp build and verified through another
fails the image-building layers' drift checks without naming version skew
— the cascade reads as three separate problems — and no command can show
which build created a cluster. Spec:
~/ai/future-work/kind-ocp-verify-version-skew.md (outside this repo).

### Testing / verification
- D1 repro (before any fix code), 2026-12-17: a HEAD build
  (vcs.revision 1f55b48, dirty) created vskew-1, full profile; the
  checksum-verified v0.4.3 linux-amd64 binary verified it: layer:route-shim
  and layer:monitoring FAIL with "want exactly the locally built" — the
  live refs are HEAD's sha256-a0e8e1afa7b98152 / sha256-b7851e6311f5f030,
  the expected ones v0.4.3's sha256-6106676bba772d96 /
  sha256-af041601a7793a54 — nothing names skew, the route-shim line
  concatenates the probe-refusal sub-failure, every other applicable
  check PASS (cross-cluster-nodeport SKIPs by design with one
  cluster, in both runs), exit 1. Control: the HEAD binary verifying
  the same cluster, all PASS,
  exit 0. Cluster, volumes, and state tree removed afterwards (verified
  empty). Raw logs kept in the round's evidence directory
  (/tmp/opencode/verify-skew-evidence/), not in the repo.
- D2, 2026-12-17: `kind-ocp version` prints `internal/version`'s
  value — the main module's version from Go's build info — one line,
  exit 0, no config, state, or Docker (unit tests pin all three).
  No Makefile change: the go command records the version itself.
  Verified per build mode on the pinned toolchain (go1.27.4):
  `go build` and in-module `go install` print the commit-naming
  pseudo-version (`v0.4.5-0.20261217091437-3bd7aa4dde94+dirty` here),
  identical across rebuilds; the release workflow builds exactly this
  way in a clean tag checkout, and the archived v0.4.3 artifact's
  build info records `mod … v0.4.3` — release and checkout builds of
  a tag agree by construction (checkout side verified live: a detached
  worktree build at v0.4.3 records `mod … v0.4.3`, binary kept at
  /tmp/opencode/verify-skew-evidence/tagcheck-bin; the verify gate ran
  it). `go install pkg@version` prints the version (verified live:
  @v0.4.4 installs and its binary records `mod … v0.4.4`, binary kept
  at /tmp/opencode/verify-skew-evidence/tester-atversion/). Plain
  `go run`, `go test`, and `-buildvcs=false` record nothing and print
  `(unknown)` — the toolchain loads run/test packages without VCS
  metadata (cmd/go/internal/run/run.go sets no AutoVCS), verified by
  probe binary. CORRECTION at D3's review gate: `go run
  -buildvcs=true` DOES record the version (the reviewer's live probe,
  re-confirmed below at D3), so the documented example commands carry
  the flag and a recipe build stamps its creator version; the
  comparison-skip stands only for builds that recorded nothing.
  Raw logs:
  /tmp/opencode/verify-skew-evidence/d2-build-modes.log (exit codes
  captured).
- D3+D4+D5, 2026-12-17: implemented as PLAN §7/1180 — state.Record
  gains `creatorVersion` (stamped on create's fresh and reuse paths,
  unit-pinned); verify emits one advisory `version-skew` WARN row per
  cluster (unit-pinned: leading position, both versions named, no
  FAIL, no row for same-version/unrecorded creators); routeshim and
  monitoring drift errors append the skew hint (scc-admission
  untouched); PLAN §3.4/§3.6 updated; the stackrox README bridges the
  recipe's library link to the installed binary and both examples'
  commands carry `-buildvcs=true`. Version() now selects the kind-ocp
  module in the build info (Main or Deps) instead of assuming it is
  the main module — the review's downstream probe caught it reporting
  the host application's version; a local replacement records no
  version. Unit tests pin the selection on synthesized build info
  with distinct host/dependency versions. `make test` PASS, `make
  lint` 0 issues; no new integration tests or Makefile targets, so
  no SHARD_N_TESTS/goTestTargets obligations.
- D3 empirical, 2026-12-17 (prefix `vskewd3`, scratch state root,
  distinct from wl-*): `go run -buildvcs=true ./cmd/kind-ocp create`
  — the documented recipe mechanism — created vskewd3-1 (full
  profile, 10 layers, exit 0) and stamped `creatorVersion:
  v0.4.5-0.20261217092513-c28d4f18e76f+dirty` into the record; the
  same command without the flag prints `(unknown)` (both captured in
  the same session). A `go build` from the same tree prints the
  identical string, and that binary's verify of the cluster emits NO
  version-skew row, all checks PASS, exit 0 — same-source builds
  never warn. The recipe-binary half of the documented-recipe
  acceptance: `go build -buildvcs=true ./examples/stackrox` records
  the same pseudo-version (build-info probe, no cluster needed — the
  recipe's create path is the same kindocp.Create that stamped the
  CLI's). Raw logs: d3-create-gorun.log, d3-verify-same.log,
  d3-buildvcs-probes.log in the evidence directory.
- D3 empirical matrix, 2026-12-17 (two fresh full-profile creates via
  `go run -buildvcs=true`, verifiers built clean at dd735b4 and as
  +dirty variants; true exit codes captured with pipefail — the
  earlier tee pipelines masked them, the re-runs did not):
  different recorded version, same embedded source → the WARN row
  leads ("cluster created by kind-ocp …, verify runs …"), every check
  still PASSes, exit 0 (d3-verify-clean.log) — advisory only, the
  drift checks stay fail-closed on their own;
  different embedded route-shim source → WARN row + a route-shim
  drift FAIL whose error names both versions, exit 1
  (d3-verify-drift.log); different embedded monitoring-exporter
  source → the same cascade for monitoring with route-shim PASSing
  beside it (d3-verify-drift-mon.log, exit 1) — the skew diagnosis is
  per-layer accurate; the record's field absent (a pre-field binary's
  shape) or `(unknown)` → no row, today's behavior exactly
  (d3-verify-prefield.log, d3-verify-unknown.log). Both clusters and
  their state trees deleted afterwards; the daemon carries no
  vskewd3 containers.
- Review-gate fixes, 2026-12-17: Version() records a versioned
  replacement at another path as `path@version` — the gate's probe
  had upstream and a fork sharing tag v0.4.4 with different linked
  source both printing the bare `v0.4.4`, hiding the skew. Unit-pinned
  with a same-tag collision case (plus canonical-path replacement
  keeping the bare form; directory replacements keep `(unknown)`).
  Re-proven empirically with a hermetic module-proxy probe
  (dev-p1-fork-collision.log in the evidence directory): the fork
  prints `example.com/fork@v0.4.4` against upstream's `v0.4.4` with
  the fixed helper and `v0.4.4` with the pre-fix helper. The skew
  unit test now fails on a duplicate version-skew row instead of
  keeping the last. The stackrox README qualifies the warning
  promise (verifiers that record a version only; advisory) and
  recommends re-verifying from the recipe checkout to rule out skew.
  `make test` 46 packages ok, `make lint` 0 issues.
- Review-gate fixes (2), 2026-12-17: the version-skew WARN moved below
  verify's two identity checks (record instance, control-plane
  container) — a record that fails them describes a different cluster,
  and its creator version must not misdiagnose the live one. The
  replacement-rejection and foreign-container tests now seed differing
  creator/verifier versions and pin the absent row; each fails against
  the pre-fix order (verified by stash-reverting kindocp.go and
  re-running). The stackrox README qualifies `kind-ocp version` and
  the WARN as features of releases that stamp versions, and says a
  different build "may expect" different image refs. `make test` zero
  FAIL/panic, `make lint` 0 issues.
