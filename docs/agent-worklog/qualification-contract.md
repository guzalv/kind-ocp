# Product-test qualification contract

## 2026-12-17 — the must-5 kind-ocp-side half: rubric, admission steps, OCP lane (draft PR #26, round run_00mxrhxtnw_f16251bb3ce0, branch must5/qualification-rubric)

**Status:** Open as draft PR #26; the round never merges to main
itself — any agent readies and squash-merges once all CI checks are
green (protocol note, 2026-12-17).

### What
- **docs/qualification.md** — the contract a downstream product
  test is judged against before its presubmit may run on kind-ocp:
  terms, the five-criterion rubric (each criterion judged against a
  named repo section), the first-suite admission steps (StackRox:
  Sensor role discovery plus compliance-profile delivery), the
  periodic OCP lane requirement, and the worked examples. The
  stackrox-side half — agreement table, parity run, presubmit
  wiring, the OCP lane itself — is named out of scope in the doc.
- **The layer→API map fixed (docs/reference.md#the-layers).** The
  openshift-api-crds row now names its five API groups
  (config, machineconfiguration, operator, security, route
  .openshift.io — 33 CRDs, source:
  `internal/layers/openshiftapicrds/openshiftapicrds.go`), and a new
  bullet records the `compliance.openshift.io/v1alpha1` serving
  story: no kind-ocp layer owns it; the product/proof deploys the
  Compliance Operator through `olm` with its own digest-pinned feeds
  (`internal/verify/compliance/pins.go`), which `make check-pins`
  reports.
- **Cross-links + bookkeeping.** docs/README.md index line;
  reference.md#scope-and-limitations links to the contract; PLAN §7
  carries the round's item (unchecked, with the sub-increment
  checklist).

### Why
Review must-5 asked what qualifies a downstream product test to run
its presubmit on kind-ocp instead of OCP. The kind-ocp-side half is
the contract, not the parity run: the rubric document the agreement
table is judged against. Source draft:
`~/ai/future-work/kind-ocp-must5-qualification-rubric.md` (this
worklog's doc is the canonical copy it feeds). The draft's
criterion-1 parenthetical named "compliance" among kind-ocp's
digest-pinned operators — imprecise: the CO is product/proof-deployed
through `olm`. The map now states that story instead.

### How
The contract is a standalone doc at docs/ root (precedent:
github-actions.md), not a reference.md section — its audience is a
downstream product team. Per docs rules it links, never restates:
the create/delete action pair (github-actions.md), the deadline
hierarchy (design/ci-failure-diagnostics.md), the disk-headroom
preflight (design/daemon-preflight.md), the pin inventory
(maintenance.md#defaults-and-pins), and §3.4 for delete-ownership
and atomic records. The rubric was not weakened anywhere; the map
was fixed where it had holes.

### Decisions & trade-offs
- Standalone doc over a reference.md section: reference.md is the
  configuration reference; the contract's audience is a downstream
  product team (same reasoning as github-actions.md).
- The roadmap item stays unchecked: the round lands as a draft PR;
  the local-orchestrator merges through the ruleset and collapses
  the item.
- The chartpins version-is-the-pin citation stays a commit sha
  (85b3747) beside the maintenance pointer: no standing doc section
  carries that decision yet.
- Mid-round the round session (workflow-run) implemented the same
  handoff in parallel, then stood down and handed the checkout to
  this node; its branch rebase onto e45a7ff (PR #25) preceded all
  tracked edits here, and its unstaged saves cost this node one
  round of reference/README edits. Its substance was verified
  against the code and kept: the failure-diagnostics sentence in
  criterion 3 (PLAN §3.7), the cluster-monitoring client-certificates
  item in criterion 2 (grounded in reference.md's
  scope-and-limitations and the StackRox example's proof scope), the
  `openshift-compliance` watchedNamespaces note in admission step 3
  (the example's `--compliance` flag,
  `internal/verify/compliance/compliance.go`), and the Acceptance
  section (the source draft's closing). Two overlapping reference
  bullets were merged into one ("Operator-delivered API groups");
  a second pointer to the contract at the end of the layers section
  was dropped — the scope-and-limitations pointer is the one the
  round requires.
- The 85b3747 citation was restored to criterion 5 after the
  parallel edit dropped it: the scope requires the drift-warning
  anchor, and the sha is its decision record.

### Testing / verification
- Docs-only diff: `git diff --stat` touches docs/ alone; no test,
  Makefile target, or .github/ path changed (no SHARD_N_TESTS or
  goTestTargets implications).
- Every criterion-2 item was checked verbatim against
  reference.md#scope-and-limitations before writing the criterion;
  nothing was invented.
- Every anchor cited in docs/qualification.md was resolved against
  the target file's headings (scripted check in the round's
  verification, see the draft PR).
- The first suite's API surface was checked against the code:
  `machineconfiguration.openshift.io/v1` MachineConfigPool and
  `compliance.openshift.io/v1alpha1` ScanSetting
  (internal/verify/stackrox/lifecycle.go), and the five CRD groups
  against the openshiftapicrds package doc.

### Follow-ups
- Stackrox-side half (tracked in the product's repo, not here): the
  agreement table, the parity run, the portable subset's presubmit
  wiring, the OCP lane itself.
- Wishlist items 3 and 5 stay deferred pending the wishlist-1
  round.
