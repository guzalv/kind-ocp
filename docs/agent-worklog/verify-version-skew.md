# Verify version skew — creator/verifier version diagnosis

Standing behavior lives in PLAN.md §3.4 (the record's `creatorVersion`)
and §3.6 (the skew line) once the round lands. This file records the
change events.

## 2026-12-17 — the round: version command, creator stamping, skew-named diagnosis (run_00mxrazk4j_1ec86f97933a, branch fix/verify-version-skew)

**Status:** In progress — D1 of 3 done  **Commits:** see the branch; PR cited here when the draft opens

### What
`kind-ocp version` (one version source shared by the CLI and the
kindocp library: the main module's version in Go's build info — the
tag at a release tag, which the release workflow's clean tag checkout
already yields, a commit-naming pseudo-version on any other checkout);
create
records the creating build's version in the state record; verify emits
an advisory skew-naming WARN row per cluster on mismatch; the
routeshim and
monitoring drift errors name creator/verifier skew as a possible cause;
examples/stackrox/README.md ties the recipe's library link to the
installed binary. Roadmap item and increment checklist: PLAN.md §7.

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
