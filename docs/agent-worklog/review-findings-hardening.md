# Review findings hardening

Findings from the 2026-12-15 production-readiness review
(~/ai/current-work/kind-ocp-review-2026-12-15.md on the author's
machine; kind-ocp-review.md on the review-findings branch), addressed
one gated increment per roadmap item (docs/PLAN.md §7).

## 2026-12-15 — stackrox test portability + developer-machine limits (should-10)

**Status:** Landed  **Commits:** this change (round run_00mxp586nf_3c9920adb798, branch portab-round)

### What
- `internal/verify/stackrox` gets a TestMain wired to `testscratch.Main`
  (new main_test.go, mirroring internal/state/main_test.go). Production
  permission checks unchanged.
- testscratch's doc list now names all ten TestMain callers, and the
  "walk state trees" framing is dropped for "scratch under
  t.TempDir()" — examples/strimzi and examples/strimzi/proof were
  already unlisted callers, and they scratch kubeconfigs, not state
  trees.
- reference.md's Scope and limitations states the developer-machine
  limits: the four-binary release matrix, the three linux/amd64
  single-arch pins, and the profile-to-emulation mapping (full and any
  custom profile selecting `service-ca` or `machine-config` emulates on
  arm64; minimal and selections without them run natively).

### Why
Review should-10: the stackrox verify package resolves the example's
state root through fscheck.ResolveDir, so a cold machine (umask 0002, a
user-owned group-writable non-sticky TMPDIR) failed its hermetic suite —
it was the one fscheck-resolving package without a TestMain. And
reference.md said nothing about arm64, though the release ships arm64
binaries and those two layers' defaults are amd64-only.

### How
- main_test.go is the standing pattern verbatim; no new testscratch
  behavior.
- Every claim in the limits statement was re-verified live at write
  time by anonymous registry reads, not sourced from the pins' stale
  "natively on amd64 (this machine…)" parentheticals: kindest/node@
  sha256:099e0493… and operator-framework/olm@sha256:4404… are manifest
  lists carrying linux/amd64 and linux/arm64; scos-content@
  sha256:e830d67b…, scos-content@sha256:8726f93d…, and brancz/
  kube-rbac-proxy@sha256:bb7c6fbf… are single-arch linux/amd64
  manifests (config blobs read: os linux, architecture amd64). The
  arm64 payload gap is the design record's fact
  (docs/design/released-payload-pins.md).

### Decisions & trade-offs
- The doc list is completed, not appended — an incomplete list invites
  the next package to copy it.
- OLM's configmap-registry pin (sha256:c59709ea…, also amd64-only) is
  recorded in the statement as never running (nothing shipped uses
  ConfigMap-based CatalogSources), keeping the "multi-arch except two
  layers" claim honest.
- internal/verify/compliance and internal/centralapi get no TestMain:
  their credential tests check the file only (CheckPrivateFile), no
  ancestor walk, and both suites pass under the hostile environment —
  verified, not assumed.

### Testing / verification
- Failure reproduced before the fix: umask 0002, TMPDIR and GOTMPDIR
  pointed at a user-owned 0775 non-sticky directory, `go test -count=1
  ./internal/verify/stackrox/` failed the three admin-password tests
  (values_test.go:78, :101, :125), each "unsafe ancestor directory …
  group-writable (mode 0775)". The same run passes with the fix.
- `go test -count=1 ./...` green under a normal umask (exit 0, 44
  packages). `make lint` clean (0 issues).

### Follow-ups
- The pins' stale "natively on amd64 (this machine…)" parentheticals
  (internal/layers/serviceca/pins.go, internal/layers/machineconfig/
  pins.go) predate this round and are left alone here.

## 2026-12-15 — atomic record.json writes (should-8)

**Status:** Landed  **Commits:** this change (round run_00mxoqyeex_30b19b5db2cb, branch review-findings-fixes)

### What
- `WriteRecord` stages the record in an exclusively created temp file
  (0600) inside the record's own directory and renames it over
  record.json — the SetExpectedClusters pattern: a reader sees the
  previous complete record or the new one, never partial JSON. The
  CheckWriteTarget preflight and its refusal semantics are unchanged;
  a failed write leaves the previous record intact and no temp file
  behind.
- Folded from the should-7 gates (no new increments opened): the
  stale `DefaultVersion` comment (P2) now states the digest rule
  should-7 enforces; check-pins' bump-guidance parenthetical (P3)
  likewise; install.sh refuses an explicitly empty `--bin-dir` (P3,
  security's new finding — the same explicitly-empty class as
  `--version`).

### Why
Review should-8: WriteRecord wrote record.json with a plain
os.WriteFile, so a crash mid-write left partial JSON — a record every
reader must then treat as corrupt, for a file create rewrites twice
per run.

### How
- WriteRecord mirrors SetExpectedClusters line for line: CreateTemp in
  dir, unconditional deferred remove, write, close, rename. The rename
  never crosses a filesystem; the final file carries the temp's 0600
  (an existing record previously kept its old mode — 0400 and 0600
  both passed the preflight; 0600 is the policy mode).
- The mid-write failure probe (state_linux_test.go) lowers RLIMIT_FSIZE
  to 8 bytes: the empty temp file is created, the record's bytes fail
  mid-write, and only the deferred remove can clean up. Verified
  empirically first: the write fails EFBIG and the Go runtime swallows
  SIGXFSZ (the process stays alive).

### Decisions & trade-offs
- The rlimit probe is Linux-only: it needs a deterministic mid-write
  failure, and RLIMIT_FSIZE gives it on Linux, while darwin's
  Setrlimit restore semantics can clobber the hard limit for the rest
  of the process. The other two probes run everywhere.
- No failure-injection seam for the rename step: within one directory,
  create and rename need identical permissions, so no black-box test
  can split them; the rlimit probe covers the write/close/rename paths
  that share the deferred remove.

### Testing / verification
- internal/state: `TestWriteRecordFailedWritePreservesRecord` (a 0500
  cluster directory injected after the preflight — the previous record
  intact and readable, no staging file, the tree still removable),
  `TestWriteRecordReplacesTheRecordAtomically` (SameFile identity
  changes, 0600 mode, complete content, no staging file),
  `TestWriteRecordMidWriteFailureLeavesNoStagingFile` (the rlimit
  probe — previous record intact, no staging file).
- Gates (observed, umask 022): `go test -count=1 ./...` green (exit 0,
  no FAIL); `make lint` 0 issues; `go vet -tags integration
  ./test/integration/...` clean; TestDeleteProvesOwnership (13
  subtests) and TestCreateEagerValidation pass unmodified.
- tools/release: `TestInstallScriptEmptyBinDirRefused` pins the new
  refusal (names the flag, fetches nothing, creates nothing — the
  run's HOME untouched).
- Live daemon (Docker, umask 022): `go test -tags integration
  -count=1 -run TestCreateDeleteLifecycleMinimal` PASS (75 s) —
  create writes the PENDING record, the rewrite lands COMPLETE, reuse
  reads it, delete proves ownership through it. The suite reclaimed my
  container; the parallel round's container untouched.

### Follow-ups
- Remaining unchecked in PLAN §7, in resume order: should-10, should-6.
- Carried over, unchanged: the 0640-seeded "group-writable kubeconfig"
  subtest name; weight-0 primary reporting before the alternates
  error; the integration cleanup swallow
  (test/integration/route_shim_test.go:125,705); security's
  future-refusal candidates (spec.httpHeaders.actions, spec.path); the
  CLI failure-hint printing `--config ''` verbatim.

## 2026-12-15 — reproducible explicitly-selected inputs (should-7)

**Status:** Landed  **Commits:** this change (round run_00mxoqyeex_30b19b5db2cb, branch review-findings-fixes)

### What
- `install.sh` refuses an explicitly empty `--version` value — an
  unquoted empty variable, a failed substitution — instead of
  silently resolving the newest release; an absent flag still
  resolves latest.
- The olm layer's version override is reproducible: two new settings,
  `crdManifestsDigest` and `olmManifestsDigest`, carry the reviewed
  sha256 digests of the release's two manifest files. A non-default
  version without both digests is refused with the remedy (the keys,
  the files they name, or dropping the override); a malformed digest
  (not 64 lowercase hex) is refused; digest settings beside the
  default version are refused too — that release keeps the compiled,
  reviewed table.
- Every fetched OLM manifest is digest-verified, whatever the
  version: `fetchRelease` verifies against the settings' effective
  table before anything is decoded or applied. The old "an overridden
  version is trusted as pinned" skip is gone.

### Why
Review should-7: explicitly selected inputs must be reproducible.
install.sh `--version ''` resolved latest (something the caller did
not ask for), and an OLM version override applied unverified bytes
with cluster-admin credentials — GitHub release assets are mutable
under a tag, and these manifests are exactly those bytes.

### How
- install.sh: the `--version` case rejects an empty `$2` before
  assigning; no separate "was set" flag needed.
- olm: `settings.validateDigests` (plan-time, pure — no fetch, no
  hashing; the bytes are compared only when fetched at apply time)
  runs inside `decodeSettings`, so must-3's plan-time validation
  covers it for free; `settings.manifestDigests` picks the effective
  table; `fetchRelease` takes the settings instead of a bare version;
  `verifyReviewedDigest` lost its version skip and keeps its
  missing-entry fail-closed.

### Decisions & trade-offs
- Digests are only valid with a non-default version: an ignored
  setting is never the answer (must-3's rule), and the default
  release already has the compiled review.
- Bare hex digests, the shape the compiled table stores and
  `sha256sum` prints — not `sha256:`-prefixed strings; the refusal
  names the shape.
- The override digests are the consumer's trust decision, like the
  image overrides: nothing re-reviews what they point at; the failure
  mode is loud (a mismatch refuses before any apply).

### Testing / verification
- tools/release: `TestInstallScriptEmptyVersionRefused` (the refusal
  names the flag, fetches nothing, installs nothing;
  absent-flag-still-resolves-latest stays pinned by the existing
  platform-mapping test). `go test ./tools/release/` green after the
  edit; the README install block is untouched.
- olm unit: decode subtests (override without digests, one digest
  only, malformed hex, digests beside the default — all refused; a
  valid override decodes); fetch subtests (an override is verified
  against its digests — correct digests decode, a wrong digest fails
  closed at the first file; the default-path and retry subtests
  re-based on the settings signature);
  `TestVerifyReviewedDigest`'s "trusted as pinned" subtest replaced
  by "a non-default version verifies against the table it is given";
  `TestApplyRejectsBadSettingsBeforeAnyWork` gains the
  override-without-digests refusal at both Apply and Verify.
- kindocp: `TestCreateEagerValidation` gains three subtests —
  override without digests and digests beside the default both fail
  create with zero provisioner calls and no state tree
  (`assertNothingStarted`); a valid override plans (the
  false-rejection guard).
- Gates (observed, umask 022): `go test -count=1 ./...` green (44
  packages); `make lint` 0 issues; `go vet -tags integration
  ./test/integration/...` clean.
- CLI proof (real binary, umask 022): both refusal configs exit 1
  with the remedy text and leave no state tree; a valid override
  plans and proceeds to provisioning (killed at 20 s; the killed run
  left no container — `delete --recover` cleared its state; the
  daemon's only container was the parallel round's, untouched).
- Live daemon (Docker, umask 022): `go test -tags integration
  -count=1 -run TestCreateWithOLMLayer` PASS (63 s) — the default
  path through the refactored `fetchRelease` creates, verifies, and
  reconciles, and the suite's settings-flow step refuses
  `version: latest` through the real create path. That step's stale
  apply-time comment corrected (the refusal has been plan-time since
  must-3); its assertion is unchanged.

### Follow-ups
- Remaining unchecked in PLAN §7, in resume order: should-8,
  should-10, should-6.
- Carried over, unchanged: the 0640-seeded "group-writable kubeconfig"
  subtest name; weight-0 primary reporting before the alternates
  error; the integration cleanup swallow
  (test/integration/route_shim_test.go:125,705); security's
  future-refusal candidates (spec.httpHeaders.actions, spec.path);
  the CLI failure-hint printing `--config ''` verbatim.

## 2026-12-15 — validate the requested feature set before provisioning (must-3)

**Status:** Landed  **Commits:** this change (round run_00mxoqyeex_30b19b5db2cb, branch review-findings-fixes)

### What
- `planClusters` rejects, before any provisioner call and before any
  state exists: (1) `layers:` sections naming no registered layer —
  the error lists every registered layer, so `layers.scc-admisson` is
  a fixable typo, not a silently ignored key; (2) invalid or unknown
  settings of *selected* layers, decoded strictly with the layer's
  defaults pre-filled; (3) compositions missing a prerequisite — the
  error names the cluster, the profile, the layer, and the missing
  layer, and states that kind-ocp never adds it.
- Two optional Layer capabilities in the layers package, mirroring
  `ImageBuildingLayer`: `SettingsValidatingLayer` (plan-time section
  validation through each layer's own Apply-time decode — one decode
  path, no duplication) and `PrerequisiteLayer` (the layers Apply
  assumes).
- The four settings-less layers that had no validator
  (config-openshift, node-labels, openshift-api-crds,
  platform-objects) implement a rejecting `ValidateSettings` — any
  key under their section is an error, generalizing the one
  monitoring (the fifth settings-less layer) already carried.
- Prerequisites declared, each edge traced to builtin.go's documented
  rationale: platform-objects, route-shim, service-ca, machine-config
  → openshift-api-crds; service-ca → scc-admission; machine-config →
  node-labels and service-ca; monitoring → olm.
- docs/reference.md's create-validation paragraph updated (plan-time
  decode, the prerequisite list).
- PLAN §7 reordered to the resume order (should-7, should-8,
  should-10, should-6 after this item).

### Why
Review must-3: unknown sections and invalid settings were silently
ignored or failed only after the cluster existed; a composition
missing a prerequisite failed mid-apply with a half-built cluster.

### How
- `validatePlanLayers` builds the Env Apply decodes from (Settings +
  LayerNames — scc-admission's decode is composition-dependent) and
  runs each selected layer's `ValidateSettings`; unselected layers'
  settings stay apply-time, per the round's non-goal.
- Each settings-bearing layer's `ValidateSettings` is its existing
  `decodeSettings` verbatim.

### Decisions & trade-offs
- **olm→node-labels is NOT a prerequisite** — the review asked to
  verify it, and the repo refutes it: the olm-only and OLM+monitoring
  integration profiles prove live that OLM schedules without the
  master label, and monitoring's proof instance pins kind's own
  control-plane label. Declaring it would have broken two passing
  integration tests. builtin.go's ordering note corrected; a unit
  subtest pins `[olm]` as a valid composition.
- machine-config's three edges kept: machineconfig_test.go states
  them as the reason full converges ("the CRD prerequisites ride the
  openshift-api-crds layer's table, the master label rides
  node-labels, and the operand pods' serving-cert secrets ride the
  service-ca layer's signer").
- "scc-admission" spelled literally in serviceca's Prerequisites
  (import cycle: scc-admission imports service-ca for its operand
  namespace).
- Layers without `SettingsValidatingLayer` keep their sections
  apply-time — the public embedding API's contract (an out-of-tree
  layer self-serves through `Env.DecodeSettings`,
  TestPublicAPILayerSettings). A first cut fail-closed on any
  settings-less layer's section and broke that contract; replaced
  with explicit rejecting validators on the four in-tree layers.

### Testing / verification
- `TestCreateEagerValidation` gains: unknown layers section (names
  the section and the registered layers); unknown setting key of a
  selected layer; invalid setting value (machine-config floating
  tag); settings-less layer with a section; null section of a
  settings-less layer accepted; missing prerequisite (monitoring
  without olm); olm plans without node-labels. Every failing subtest
  asserts zero provisioner calls and no state tree.
- `TestPlanFullProfileValidates`: the full profile — every builtin
  layer with prerequisites present — plans with realistic route-shim
  and scc-admission sections; guards the declared edges against
  typo'd names and false rejections.
- Gates (observed, umask 022): `go build ./...` clean; `go test
  -count=1 ./...` green including test/publicapi; `make lint`
  0 issues.
- CLI proof (real binary, umask 022, no Docker — plan refusals
  precede all daemon work; the parallel round's cluster untouched):
  bad-section → `layers section "scc-admisson" matches no registered
  layer (registered: …)`; bad-prereq → `profile "mo" selects layer
  "monitoring", which requires layer "olm" — add "olm" to the
  profile; kind-ocp never adds a layer you did not select`;
  bad-key → `field channel not found in type olm.settings`. No state
  directory created in any case.

### Follow-ups
- Remaining unchecked in PLAN §7, in resume order: should-7,
  should-8, should-10, should-6.
- Carried over, unchanged: the 0640-seeded "group-writable kubeconfig"
  subtest name; weight-0 primary reporting before the alternates
  error; the integration cleanup swallow
  (test/integration/route_shim_test.go:125,705); security's
  future-refusal candidates (spec.httpHeaders.actions, spec.path).
- Integration profiles were hand-audited against the declared edges
  (all pass plan-time); the tester's live gate exercises provisioning.

## 2026-12-15 — refuse what the shim cannot provide (must-2)

**Status:** Landed  **Commits:** this change (round run_00mxoqyeex_30b19b5db2cb, branch review-findings-fixes)

### What
- A Route with non-empty `spec.alternateBackends` is refused at the
  decision core, as a face refusal: `Admitted=False`, reason
  `UnsupportedAlternateBackends`, message naming the field, the
  behavior the NodePort cannot provide (splitting traffic between
  backends by weight is router behavior), and the way out (remove the
  field). No weighted routing implemented.
- Because the refusal is on the Route's face, the loop resolves it
  before any read: a standing exposure is revoked without the backend
  or domain reads, the same invariant every face refusal holds.
- The same commit pins the five must-1 P3 scenarios as
  `TestDeleteProvesOwnership` subtests (recorded under must-1's
  Testing section below).
- Boundary notes where a new reader meets them: README (before the
  quick start) and docs/reference.md#scope-and-limitations now state
  that UID injection is not SCC enforcement, a NodePort is not an
  OpenShift router (alternateBackends refused), and a rendered
  MachineConfig is never a remediated node.

### Why
Review must-2: the shim admitted a weighted Route as primary-only,
so `verify` could pass while the Route's canary split silently
dropped the alternate backends' traffic. Refusing names the
distinction instead.

### How
- `route.Spec` gains `AlternateBackends []routeBackendRef`; `To` and
  the new field share the `routeBackendRef` type (same kind/name/
  weight shape, same pointer-weight semantics). The entries are
  decoded only to count them — nothing else is ever resolved or
  fetched.
- `routeOnlyRefusal` refuses a non-empty list; an explicitly empty
  list is admitted (the API's "no alternates").

### Decisions & trade-offs
- Presence-based refusal, not weight-based: an unweighted alternate
  still splits (the CRD defaults every weight to 100), so any entry
  refuses; reading the weights would suggest a weighted split the
  shim will never implement.
- A face refusal (`routeOnlyRefusal`) over a backend-level check: no
  cluster input can change the verdict, so revocation never waits on
  a read that could fail.

### Testing / verification
- Decision level: `TestDecide` gains the 50/50 refusal, the
  unweighted-alternate refusal, and the explicitly-empty admission;
  `TestRouteOnlyRefusal` pins the face-refusal boundary both ways;
  `TestAlternateBackendsRefusalNamesTheCause` pins the message.
- Reconcile level: `TestLoopAlternateBackendsRouteIsNeverAdmitted`
  (50/50 Route: no Service created, no POST on the wire,
  Admitted=False naming the field) and
  `TestLoopAlternateBackendsRefusalRemovesTheOwnedNodePort` (an
  admitted Route edited to split loses its exposure).
- `TestDeleteProvesOwnership` grows the five pinned must-1 subtests
  (13 total).
- Unit (`go test -count=1 ./...`, umask 022) green; `make lint`
  clean; `go test ./tools/release/` green after the README edit (the
  install block's fail-closed pins are untouched).
- Live daemon exercise (`go test -tags integration -count=1 -run
  TestCreateWithRouteShimLayer`, umask 022, Docker 29.1.3): PASS
  (117 s). The rebuilt controller admits the primary-only probe
  Route (no regression) and refuses the live 50/50 Route — an
  `alternateBackends` entry pointing at a Service that never exists,
  proving the refusal needs no read — with `Admitted=False`, reason
  `UnsupportedAlternateBackends`, and no owned Service left behind.
  Observation for the test-hygiene backlog: the test's cleanup
  delete (`_, _ = client.Delete(...Recover)`) failed silently after
  the pass and left the cluster on the daemon; reclaimed by hand
  (`docker rm -f` + `docker network rm kind`) — the swallow pattern
  predates this round and the delete path is untouched by it.

### Follow-ups
- The remaining five roadmap items (must-3, should-8, should-10,
  should-7, should-6) are unchecked in PLAN §7 with their acceptance
  criteria.
- Test hygiene: the integration suite's post-test cleanup deletes
  swallow their errors (`_, _ =`), so a passing run can leave its
  cluster on the daemon (observed with this round's live run);
  failing loudly — or asserting a clean daemon after cleanup — is a
  small follow-up outside this round's scope.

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
- The 2026-12-15 review's five non-blocking P3 scenarios, verified by
  the tester only with throwaway repros, are pinned as five more
  `TestDeleteProvesOwnership` subtests (added with the must-2
  commit): recover keeps the exact-shape filter with foreign names
  present (p-01/p-1a/p-dev-1/px-1 survive in recover mode too); proof
  is identity, not node-readiness (a NotReady node with the matching
  UID still deletes); recover still refuses a group-writable
  kubeconfig with the 0600 remedy; a bound PENDING record with a
  matching live instance deletes via plain delete (only the unbound
  shape needs --recover); the no-record refusal leaves no state
  created.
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
  criteria. must-2 has since landed (above).

## 2026-12-16 — should-8 follow-up: the RLIMIT probe poisons the testlog

The first hosted run of the landed tree (nightly 49682070538) failed
`internal/state` in lint+unit with `testing: can't write .../testlog.txt:
file too large` printed after `PASS` — every test green, the package red.
Root cause (reproduced 3/3, each verdict confirmed by an independent
subagent): under plain `go test` the testing framework collects a
per-open/getenv log via `-test.testlogfile`, and
`TestWriteRecordMidWriteFailureLeavesNoStagingFile` lowers the
process-wide `RLIMIT_FSIZE` to 8 bytes — every testlog write in that
window returns EFBIG and fails the package. `-count=1` (no testlog) is
why local runs and the gates never caught it; the same failure then
surfaced on the cidiag PR once it merged main in (run 49737122628).

Fix: the probe now runs in a subprocess — the parent re-execs the test
binary with a guard env var and without the framework's testlog flag, so
the lowered limit poisons nothing but the child; child failures surface
through `CombinedOutput`. Repro chain verified: `go clean -testcache &&
go test ./internal/state/` now passes where it failed deterministically
before the fix, and a deliberately broken probe fails the parent with
the child's detail.
