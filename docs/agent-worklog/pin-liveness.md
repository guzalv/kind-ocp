# Pin liveness (release-tag coverage + create-time preflight)

Consumer-action wishlist item 1: consumers pin released kind-ocp tags
through `kind_ocp_version`, but a dead pinned digest surfaced as a
15-20m rollout timeout with no early warning — v0.4.2's machine-config
digest died while the v0.4.3-defaults self-test stayed green. This
topic closes both halves: create refuses fast (before provisioning),
and check-pins reports the latest published release's pin set (scoped
latest-only 2026-12-17, owner decision; selected from GitHub's
published releases — see the dated entries).

## 2026-12-18 — Review rework on PR #34: the latest tag is selected in one walk; the consumer design record carries the scope's why (round run_00mxs7sotf_063ecd49a87b, draft PR #34)

- Review's simplicity gate: discovery built a tag slice plus dedup
  map, then `latestReleaseTag` walked it — all to serve one caller
  that wants one tag. `discoverLatestReleaseTag` merges the two:
  the bounded published-release walk tracks the best canonical tag
  and returns it after the final page; the strict greater-than
  makes a duplicate tag inert, so the dedup map is gone. GitHub
  response type, pointer-flag validation, pagination, the
  at-the-bound error, and the numeric-semver rule (no int-triple
  selector; kind.go's own left alone) unchanged.
- Review's P1: docs/design/consumer-github-actions.md stated the
  latest-only scope without the why. Both spots — the failure-mode
  paragraph and the closed v0.4.2 open item — now state it: an old
  tag's dead digest has no remedy but retiring the release, which
  breaks pipelines still working through digest-only overrides,
  while the latest release is the upgrade path the nightly must
  protect; maintenance.md "Defaults and pins" linked for detail.
- Tests: TestDiscoverReleaseTags + TestLatestReleaseTag merged
  into TestDiscoverLatestReleaseTag (the walk: pagination, the
  draft/prerelease/shape traps under the winner v0.10.0 on page
  two) and TestDiscoverLatestReleaseTagComparison (the numeric
  table through the fake listing, plus the duplicate-tag row).
  Mutation-checked: a reversed comparison fails both tests;
  dropping semver.IsValid fails the zero-padded row.
- Verification 2026-12-18: `go test -count=1 ./...` 47 packages
  ok; `make lint` 0 issues; go vet and `vet -tags integration`
  clean; gofmt clean; TestCIContractHolds green (unit tests only,
  no SHARD_N_TESTS or ci_contract obligation). Live `make
  check-pins` exits 0 in 28.8s — 29 entries (17 current, 3
  drifted, 0 missing, 0 not-anonymously-pullable, 0 unknown, 9
  excluded), exactly one released-tag entry, v0.4.4 selected from
  the published releases, all 25 pins resolving. Evidence:
  /tmp/opencode/pinslatest-rev2-checkpins.log (VM, kept).

## 2026-12-18 — Security rework on PR #34: the latest release is selected from GitHub's published releases (round run_00mxs7sotf_063ecd49a87b, draft PR #34)

- Security gate's medium finding on 654b085: discovery read the Git
  tags listing, but a tag exists the moment it is pushed while its
  release is published only after build and validation
  (maintenance.md "Release binaries") — a higher tag awaiting
  publication, or a draft left by a failed release, would silently
  replace the only monitored tag, and the nightly could exit green
  over a dead digest in the latest published release.
- Fix: `discoverReleaseTags` walks the releases API listing — the
  house pattern the kind/olm/crane/strimzi checks share
  (`githubRelease` with pointer flags, so an omitted flag is refused
  rather than read as false; pages of 100; an at-the-bound error,
  because a truncated listing cannot prove the latest) — and skips
  draft and prerelease entries. Selection stays numeric semver over
  the published `tag_name`s, never `/releases/latest` (whose order
  proves nothing). Single-tarball scan, advisory unknowns, fail-loud,
  create-time preflight, and the override contract unchanged.
- Tests: TestRunFailsWhenAnUnpublishedTagCannotDisplaceThePublishedRelease
  (a draft and a canonical-named prerelease above published v9.8.7
  neither displace it nor have a tarball read, and the published
  release's dead digest fails run()); verified red on a sabotaged
  flag filter — the run-level fixtures exit nil, the exact
  green-over-a-dead-digest failure mode. The discovery test pins
  draft/prerelease exclusion and pagination; the selection-traps test
  asserts the winning tarball was requested and splits the count
  assertion from the state assertion (review P2); the canned listing's
  decoys carry canonical names above the winner, so a broken filter
  fails every run-level fixture.
- Docs: maintenance.md, the consumer design record, and PLAN
  increment-4 state the published-releases source; the 2026-12-17
  Increment 3 entry's standing-red wording marked superseded
  (review P3).
- Verification 2026-12-18: `go test -count=1 ./...` 47 packages ok;
  `make lint` 0 issues; go vet and `vet -tags integration` clean;
  gofmt clean; TestCIContractHolds green (no new or renamed
  integration test, no SHARD_N_TESTS change; no new Makefile target,
  no ci_contract pin). Live `make check-pins` exits 0 in 14.4s — 29
  entries (17 current, 3 drifted, 0 missing, 0 not-anonymously-
  pullable, 0 unknown, 9 excluded), exactly one released-tag entry,
  v0.4.4 selected from the published releases, all 25 pins
  resolving, all five known-dead digests absent. Evidence:
  /tmp/opencode/pinslatest-secrework-checkpins.log (VM, kept).

## 2026-12-18 — Latest-only scope: the coverage scans the newest tag alone (round run_00mxs7sotf_063ecd49a87b, draft PR #34, branch fix/check-pins-latest-only)

- Scope (owner decision 2026-12-17): the release-tag coverage scans
  the LATEST released tag only — the highest canonical
  MAJOR.MINOR.PATCH, selected with golang.org/x/mod/semver (numeric
  per component, no int-range loss; zero-padded names like v00.4.4
  pass the listing regex but are skipped as non-canonical; a tie is
  impossible — canonical semver spells each version one way, names
  are unique, pages dedup). Discovery, per-tag scan mechanics,
  main.go's fail-loud pass, and the advisory unknowns unchanged;
  create-time preflight, the digest-only override contract, main-tree
  drift semantics, and every other inventory entry untouched.
- Rationale: for an old tag the only reaction to a dead digest is
  retiring the release, which breaks pipelines that may still work —
  consumers keep old tags alive by overriding dead pins with live
  digests. The five known-dead v0.3.0–v0.4.2 digests (6 tag
  locations) are recorded knowledge, not job failures:
  docs/maintenance.md "Defaults and pins" names them with the remedy
  pointers (upgrade, or digest-only override).
- Standing every-tag claims corrected where they still stood:
  maintenance.md, docs/design/consumer-github-actions.md, PLAN.md
  (increment-2 superseded, increment-4 record), this file's header
  and two entries below (marked superseded).
- Tests: TestCheckReleaseTagPinsScansOnlyTheLatestTag (only the
  newest scanned, the older tarball never requested);
  TestCheckReleaseTagPinsSelectsCanonicalLatest (the zero-padded and
  past-int-range selection traps through the scan; no canonical tag
  discovered → advisory unknown); TestLatestReleaseTag;
  TestDiscoverReleaseTags' lexicographic trap. Unit-only — no
  SHARD_N_TESTS or ci_contract obligation; TestCIContractHolds green.
- Live 2026-12-18 (after the semver rework): `make check-pins`
  exits 0 — 29 entries, exactly one released-tag entry (v0.4.4, all
  pins resolving), no dead digest in the report. Evidence:
  /tmp/opencode/pinslatest-rework-checkpins.log (VM, kept).

## 2026-12-17 — Security rework on PR #30: fail-loud stderr details sanitized (round run_00mxrn7osr_be3db47604d2)

**Status:** Landed on the round branch  **Commits:** this rework's commit

### What
- The security gate's medium finding on c20985e: the fail-loud
  refusal repeated the failing details on stderr raw, outside
  render's escaping, and the details carry upstream-derived text —
  a released tag's tar member names, which a tag author controls.
  A forged member name could forge lines in the CI job log when a
  pin reported missing or unpullable. main.go's fail-loud pass now
  runs each detail through the report's own `sanitizeForReport`
  before joining; the join's and the template's line breaks are the
  formatter's own and stay literal. Log integrity only — the
  nightly's token is read-only.

### Testing / verification
- New regression TestRunFailLoudSanitizesUpstreamDetailText: a
  forged member name (`\n::error::`, ESC, `##[`) reaches the
  returned error and the rendered report only in their escaped
  forms. Verified it fails on the unfixed pass (raw forged lines on
  stderr) before landing the fix.
- `go test -count=1 ./...` green, `make lint` 0 issues,
  vet/gofmt clean.

## 2026-12-17 — Second review rework on PR #30: OLM operator image attributed per tag, lowercase pairs read, phantom pairs closed (round run_00mxrn7osr_be3db47604d2)

**Status:** Landed on the round branch  **Commits:** this rework's commit

### What
The review gate's findings on 80973b0:

- **P1 — the OLM operator image is attributed to every tag.** All 11
  tags pin OLM v0.46.0 by reviewed manifest digests; the image those
  bytes deploy (`quay.io/operator-framework/olm@sha256:4404599e…`)
  never appears as a tag literal, so a dead operator digest named no
  tag. The scan maps the reviewed `olm.yaml` digest it recognizes in a
  tag's source to `olm.DefaultOperatorImage` — the compiled mirror the
  current tree verified against those exact bytes, which the OLM
  source check re-verifies every run. No URL from tag source is
  fetched and no historical code runs. When `DefaultVersion` moves,
  the superseded digest→image pair must be carried along (the
  `shortcut:` comment at the map).
- **P1 — the oldest tags' lowercase pair spelling is read.** v0.1.0–
  v0.1.2's catalog tool (`tools/pin-compliance-catalog`) spells the
  pair fields `floating`/`digest`; the scan now opens the same slot
  for both spellings, so those tags' four compliance pairs are
  covered (their CSV deploys them; the catalog manifests are embedded
  YAML the scan rightly skips).
- **P2 — pairs form only inside one composite literal** (the brace
  clears the pending Floating, so an unclosed literal can no longer
  pair with a later Digest-bearing struct — the phantom-pin probe the
  verify gate reported), **and complete literals are always scanned**
  (a full reference under a Floating/Digest field name is still a
  pin).
- **P2 — the fail-loud wording states the registry result and the risk
  to workloads that must pull** (main.go's summary, the report header,
  and every missing/unpullable detail), replacing the unconditional
  "every create … fails at rollout" claim — the report also checks
  build and provenance inputs no create deploys; the per-tag details
  keep the kind_ocp_version attribution ("a create pinned to <tag> via
  kind_ocp_version that deploys this pin pulls it").

### Testing / verification
- `go test -count=1 ./...` green (47 pkgs), `make lint` 0 issues,
  vet/gofmt clean, `go vet -tags integration` clean.
- New regressions: TestCheckReleaseTagPinsOLMOperatorImage (a tagged
  fixture carrying the reviewed manifest digest reports the dead
  operator image under the tag and the OLM layer's file); the
  extraction test pins the lowercase pair, the cross-literal phantom
  staying out, and complete literals under pair field names.
- Live `make check-pins` (39s): the same 6 dead locations across
  v0.3.0–v0.4.2 / 5 unique digests — no new dead digests from the
  wider coverage; every tag's entry carries the OLM operator image
  (v0.4.4 at 25 pins), v0.1.0–v0.1.2 gain their four lowercase
  compliance pairs (9 pins each, all resolving, including the
  reviewer-named `compliance-operator-dev@sha256:db7d5554…`); the
  main-tree existence entry stays current (22/22). Evidence:
  /tmp/opencode/wl1-review2-checkpins.log (VM, kept).

## 2026-12-17 — Review rework on PR #30: pin-table pairs covered, per-pin impact reported (round run_00mxrn7osr_be3db47604d2)

**Status:** Landed on the round branch  **Commits:** this rework's commit

### What
The review gate's findings on 4089b92, plus its P2s:

- **P1 — the release scan now reads the pin tables' Floating/Digest
  pairs** (monitoring's and compliance's ImagePin) on top of complete
  literals: v0.4.4's deployed prometheus-operator and
  config-reloader pins were invisible to the literal-only scan while
  the main-tree existence gate checked them. The pair renders exactly
  the way the tag's own DigestRef deploys it (floating tag cut,
  digest appended); broken shapes — a digest that is not a full
  sha256, a Digest with no pending Floating, var/const identifier
  forms — stay out, and the render must still be the full
  host/repo@sha256:<64hex> shape or it is not a pin. No historical Go
  runs and no evaluator.
- **P1 — the missing/unpullable detail names the creates that deploy
  the dead pin**, not the tag as a whole: v0.4.2's built-in minimal
  profile selects no layers, so its dead machine-config digest never
  reaches such a create.
- The standing-red records corrected everywhere they claimed a new
  release clears the nightly (maintenance.md, PLAN's increment-2
  record, the report's bump line, this file's earlier entries): a new
  release lets consumers migrate; the scan reads every tag, so the
  red clears only by an owner tag-retirement decision (superseded
  2026-12-17: the scan reads the latest tag only — the dated entry
  above).
- Simplicity: the phase fetches, resolves, and reports each tag in
  one loop (the taggedPins intermediate is gone), and digestcheck
  matches the concrete `*StatusError` once per classification site —
  the StatusCoder interface and the StatusCode method are deleted;
  both fetchers return the one type.
- P2s: the extraction caps decompressed bytes (256 MiB — the 16 MiB
  HTTP cap does not bound gzip expansion) and honors the run context
  between tar entries; the red-override integration test requires
  `os.IsNotExist` for the absent state root.

### Testing / verification
- `go test -count=1 ./...` green (47 pkgs), `make lint` 0 issues,
  vet/gofmt clean, `go vet -tags integration` clean,
  TestCIContractHolds green (an existing integration test modified,
  none added or renamed).
- New regression: TestRunFailsWhenAReleasedTagPairDigestIsMissing —
  a tag whose only pin is a pair fails run() naming tag, pin-table
  file, and the rendered reference, with the floating tag absent; the
  extraction test pins the pair boundary and the cancelled-context
  walk.
- Live `make check-pins` (38.6s): the same 6 dead locations across
  v0.3.0–v0.4.2 / 5 unique digests, now carrying the per-pin impact
  wording; v0.4.4's entry grows 18 → 24 pins, gaining the
  prometheus-operator and config-reloader pairs plus the four
  compliance-table pairs, all resolving; the main-tree existence
  entry stays current (22/22). Evidence:
  /tmp/opencode/wl1-rework-checkpins.log (VM, kept).
- Hosted CI on the rework head (0aca5a2, run 50095825623): all four
  shards (shard 1 in 51s), the proofs, tls, and lint-unit green.

## 2026-12-17 — Round close: the red-override fixture died upstream; the test proves the preflight live (rounds run_00mxr0lbya_3f3fcc4eb955 → run_00mxrn7osr_be3db47604d2)

**Status:** Landed on the round branch  **Commits:** this change's commit

### What
- The first hosted CI run of the branch failed shard 1 in 1m13s:
  TestImageOverridesRedMachineConfigOperatorCreate's fixture digest
  (`origin-machine-config-operator@sha256:fadba34d…`, an origin-CI
  digest marked GC-prone) was garbage-collected upstream between
  main's last green run and this branch's first hosted run — the
  incident class this round closes, arriving mid-round. create's
  digest preflight refused the test's create in 482ms before
  anything was provisioned, so the rollout-era assertions (the
  setting-key override note, the applied Deployment) could no longer
  hold.
- The test now pins both correct outcomes. Dead digest: the fast
  refusal, naming the layer and the reference, leaving no state
  root — the standing live proof of create's digest preflight for a
  deployed override (the setting key the override rode is covered by
  the refusal's remedy sentence; the wiring-reached-the-workload
  proof rides the green override tests). A registry that cannot
  judge the digest (a throttled read classifies unknown, the create
  proceeds): the pre-preflight rollout failure with its override
  note and the applied Deployment, as on main.

### Testing / verification
- Live on the VM: the test refuses in 482ms and passes (1.19s), no
  state root left behind; `go vet -tags integration` clean; no
  SHARD_N_TESTS change (no test added or renamed).
- Hosted CI on the fix commit (8a6504c, run 50086994680): the whole
  battery green — shard 1 passes the fast-refusal path in 1m0s,
  shards 2–4 in ~17–18m, the proofs in 14m34s, lint-unit green.

## 2026-12-17 — Increment 3: standing docs (rounds run_00mxr0lbya_3f3fcc4eb955 → run_00mxrn7osr_be3db47604d2)

**Status:** Landed on the round branch  **Commits:** this change's commit

### What
- maintenance.md ("Defaults and pins") records the release-tag
  coverage: what it scans, the fail-loud rule identical to the
  checked-out tree's, the standing-red consequence (the nightly
  stays red until the owner acts; a new release lets consumers
  migrate, and the red clears only by a tag-retirement decision,
  never an edit to a tag — superseded 2026-12-17 by the latest-only
  scope, the dated entry above), and the advisory unknown rule for
  uncheckable tags.
- docs/design/consumer-github-actions.md: the failure-mode paragraph
  gains the preflight (a fast refusal naming layer, reference, and
  remedy on builds that carry it) and the nightly as the standing
  signal that names a released tag's dead digest before a consumer
  hits it; the stale v0.4.2 open item closes (the default is v0.4.4,
  the coverage reported v0.4.2's dead digest on day one, and the
  remedy stays a new kind-ocp release).
- reference.md's preflight paragraph carries the review P2s: the
  probe covers the layers selected on the plans provisioning a
  fresh cluster (an override on an unselected layer is never read),
  and a manifest read proves the registry's answer for the exact
  digest, not that the rollout will succeed.

### Testing / verification
- Docs-only, no behavior change; the README install block is
  untouched (tools/release tests not rerun). The check-pins package
  suite re-ran green as a sanity pass.

### Follow-ups
- Round close-out: rebase onto origin/main, draft PR, chait post.

## 2026-12-17 — Increment 2: release-tag pin coverage in check-pins (gap a) (rounds run_00mxr0lbya_3f3fcc4eb955 → run_00mxrn7osr_be3db47604d2)

**Status:** Landed on the round branch  **Commits:** this change's commit

### What
- One new phase in check-pins (`tools/check-pins/releasetags.go`):
  every `v<major>.<minor>.<patch>` tag is discovered from the GitHub
  API at run time — api.github.com lists (pages of 100, a short page
  ends the walk), codeload.github.com serves each tarball outside
  the API's per-IP request budget, both addressing the canonical
  stackrox/kind-ocp home. The daily job's shallow tagless checkout
  is irrelevant; both module eras are covered uniformly.
- Each tag's tarball is scanned for full `host/repo@sha256:<64hex>`
  string literals in non-test Go source: go/scanner yields literals
  and skips comments, so comments, test files, bare names (the kind
  node image), bare provenance digests, and non-Go files stay out —
  the main-tree gate's boundary. Refs resolve through
  internal/digestcheck, deduplicated across tags by canonical
  spelling (a riding tag is display provenance). One report entry
  per tag, naming tag, source file, digest; run() appends the
  entries after the inventory's own.
- Missing and not-anonymously-pullable in any tag fail the run
  through main.go's existing fail-loud pass. Everything uncheckable
  is advisory unknown with the reason: a throttled GitHub API, an
  unreadable tarball, a registry outside the reviewed three (the
  allowlist refuses before any request), a malformed historical
  ref. Check-only preserved: no self-update, no auto-PR, no
  workflow edit, no new Makefile target, no SHARD_N_TESTS /
  goTestTargets changes (unit tests only).
- Fake-transport tests: discovery (filter, sort, pagination, a
  throttled listing reads unknown), the extraction boundary, the
  per-tag classification with cross-tag deduplication asserted by
  request counts, and the run-level fail-loud — a dead released-tag
  digest fails run() naming tag, file, and digest while the
  checked-out tree stays current, the gap-a scenario end to end.

### Testing / verification
- `go test -count=1 ./...` green, `make lint` 0 issues, vet/gofmt
  clean, TestCIContractHolds green.
- Live day-one proof (2026-12-17 ~15:04Z): `make check-pins` exits
  non-zero with **6 dead pin locations across v0.3.0–v0.4.2** —
  v0.4.2's `origin-machine-config-operator@sha256:7e136f52…` among
  them, exactly the incident digest — while the checked-out tree's
  existence entry stays current (22/22 resolve) and the other 7
  tags report current. Whole run **41.5s** wall, far inside the
  15-minute budget (pins-stale.yaml keeps its 20-minute timeout).
- Day-one dead-digest fact base for the owner — 5 unique digests:
  `origin-service-ca-operator@9606cda7…` (v0.3.0);
  `origin-machine-config-operator@fb094b35…` and
  `origin-service-ca-operator@75533f05…` (v0.4.0); `@f4a234d9…` and
  `@75533f05…` (v0.4.1); `@7e136f52…` (v0.4.2). The nightly
  pins-stale job then exited non-zero every night while any covered
  tag carried a dead digest — that standing red was the gap-(a)
  signal working as designed, not a new incident; it cleared only by
  an owner decision on tag retirement (a new kind-ocp release lets
  consumers migrate; the scan kept reading every tag). Superseded
  2026-12-17 by the latest-only scope (the dated entry above): these
  digests are recorded knowledge in maintenance.md and no longer
  fail the job. PR-required checks are unaffected: check-pins runs
  only in the nightly job.

### Follow-ups
- Increment 3 (this round): maintenance.md and the consumer design
  record carry the standing rules and the remedy sentence.

## 2026-12-17 — Increment 1 review rework on the security rework: one status-error shape, throttle short-circuit before the token request (rounds run_00mxr0lbya_3f3fcc4eb955 → run_00mxrn7osr_be3db47604d2)

**Status:** Landed on the round branch  **Commits:** this change's commit

### What
- One shared status-error shape: `digestcheck.NewStatusError` builds
  the `*StatusError` both fetchers return — the preflight's own fetcher
  and check-pins' bounded client — so the shared resolution reads one
  error type whatever the caller's retry policy is. check-pins' local
  `fetchStatusError` (with its Error/StatusCode/Throttled trio) is
  deleted; its `retriableResponse` takes the read-once throttle signal
  as an argument instead of re-reading response headers.
- `ReadWithHandshake` short-circuits a throttled refusal before any
  token is requested: the token read faces the same limit, so it can
  only replace the advisory throttle with a denial. A direct throttled
  403 on the manifest read is one request, no token.
- `isThrottle` reads the throttle identity beside `StatusCode` in one
  helper shared by `Resolve` and `ReadWithHandshake`.

### Testing / verification
- `go test -count=1 ./...` green (46 pkgs), `make lint` 0 issues,
  `go vet`/`gofmt` clean on both touched packages, TestCIContractHolds
  green (unit-only change: no SHARD_N_TESTS / goTestTargets edits).
- New pinned sequences in digestcheck
  `TestResolveThrottledRefusalIsUnknown`: a direct 403 with
  Retry-After, a direct 403 with the X-RateLimit pair, and a direct
  429 — each wants exactly one manifest request and no token.

## 2026-12-17 — Increment 1 security rework: a throttled refusal is Unknown, never Unpullable (round run_00mxr0lbya_3f3fcc4eb955)

**Status:** Landed on the round branch  **Commits:** this change's commit

### What
The security gate's medium finding on d72f953: a rate-limited 403
was classified as an authorization denial, so a throttled registry
could abort a healthy fresh create (create preflight) and report a
live pin dead (existence gate).

- **Shared throttle detection** (`digestcheck.ThrottleSignal`, plus
  `digestcheck.RetryAfter` moved from check-pins so one parser
  serves the retry rule and the classification): a 429, or a 403
  carrying Retry-After or X-RateLimit-Remaining "0". A plain 403
  stays the anonymous-pull denial; a 5xx stays an outage.
- **Both fetchers keep the identity**: `digestcheck.StatusError` and
  check-pins' `fetchStatusError` carry `Throttled()` — the preflight
  fetcher reads it off the response before discarding the body, the
  checker keeps it past exhausted retries (its retriable rule now
  reads the same signal) — and `Resolve` classifies a throttled
  refusal Unknown with a fixed reason. The unknown-state reason in
  the existence gate names rate limiting.
- **P2 test hygiene** (review + verify): the stalled-probe test's
  gate is released by `t.Cleanup` (once-guarded) so a failing
  assertion cannot strand the fake; the once-per-create lookup wait
  is bounded at 10s instead of hanging to the suite timeout.

### Testing / verification
- New regressions: digestcheck
  `TestResolveThrottledRefusalIsUnknown` (token 200 → throttled 403
  with either signal, and a direct 429; request sequences pinned),
  `TestResolveUnpullableAfterTheHandshake` gains the plain-403
  denial case, the fetcher status-error test asserts the Throttled
  identity; check-pins keeps a throttled 403's identity past
  exhausted retries (the ordinary 403 carries none) and the existence
  gate reports the throttled target unknown, not unpullable.
- Battery: `go test -count=1 ./...` 46 packages green; vet/gofmt
  clean; `make lint` 0 issues; `-race -count=2` green on digestcheck,
  kindocp, config; TestCIContractHolds green; no SHARD_N_TESTS or
  goTestTargets touched.

### Follow-ups
- No live throttling run (a real throttle cannot be scheduled on
  demand); the fix is pinned by the transport fakes above.
- Increment 3's docs pass still carries the review P2 (reference.md
  193-204: preflight covers selected layers on fresh plans; a
  manifest read proves response shape, not rollout success) and the
  override-on-unselected-layer note.

## 2026-12-17 — Increment 1 review rework, round 7: mirror probing removed, the riding tag validated before stripping (round run_00mxr0lbya_3f3fcc4eb955)

**Status:** Landed on the round branch  **Commits:** this change's commit

### What
The review's two P1s on 02aa436, plus its P2s:

- **Mirror probing removed** (`probeMirrorRegistries` is gone —
  config.File, config.Config, resolve, kindocp, reference.md, PLAN
  §3.5, the PinnedImageLayer comment): the same YAML file supplies a
  mirror override and grants its probe, which is no separation, and a
  CLI-side verdict could block a create whose nodes pull from a
  different endpoint. A reference on a host outside the reviewed set
  (digestcheck.ReviewedRefHost) is always skipped: one warning naming
  layer and ref, no request, the pin advisory whatever its pull
  policy. The key was branch-only (never released), so its removal
  breaks no consumer config; strict decoding now refuses a stale
  `probeMirrorRegistries:` key like any other unknown field.
- **The riding tag is validated before it is stripped**
  (digestcheck.parsePinned): `repo:@sha256:<valid>` passed the
  settings regex, the preflight stripped the empty tag and probed the
  different, valid reference, and the configured spelling reached
  rollout to fail as docker's "invalid reference format". The tag
  must now match the pullers' grammar (`\w[\w.-]{0,127}`) or the
  reference is an error before any request — the empty tag included;
  valid `repo:tag@sha256:…` forms and port hosts keep working.
- **P2s:** the dead-pin refusal names the override remedy first
  (replace or drop the override — an upgrade never clears it) before
  the re-pin-on-main / newer-release remedy; the reconcile comment's
  inversion fixed ("not proof that a reconcile cannot converge",
  matching PLAN §3.5); the advisory-merge preflight test runs under a
  cancellable context so a failing assertion releases its fake
  collectors.

### Testing / verification
- digestcheck: empty-tag and invalid-tag cases run over the
  rejecting transport (a request would classify Unknown and fail the
  error assertion); the existing alias tests keep proving valid
  `tag@sha256` forms and port hosts.
- kindocp: `TestCreateProbesTheResolvedSettings` probes a reviewed
  registry's dead override (the refusal path with no opt-in
  involved); `TestCreateSkipsAMirrorOverride` (renamed) keeps the
  zero-resolver-calls proof.
- Battery: `go test ./...` 46 packages green; vet/gofmt clean;
  `make lint` 0 issues; `-race -count=2` green on kindocp,
  digestcheck, config; no SHARD_N_TESTS/goTestTargets touched
  (unit-only rename, TestCIContractHolds green).
- Live (docker 29.1.3): a config with `probeMirrorRegistries: true`
  fails at load ("field probeMirrorRegistries not found"); an
  empty-tag service-ca override refuses the create naming the tag
  error, 0 containers; a dead quay.io override refuses in 0.79s with
  the override remedy first, 0 containers; a mirror-hosted dead
  override logs the skip warning (no opt-in hint) and the create
  proceeds into provisioning (control-plane container Up; run killed,
  plain delete refused the unbound record as designed, `delete
  --recover` clean, 0 containers after). `make check-pins` exits 0:
  28 entries, 0 missing, 0 unpullable, 0 unknown.

### Follow-ups
- The security rework's "Increment 3's docs pass should note the
  opt-in" follow-up is moot: there is no opt-in. Increment 3 records
  the never-read-mirror behavior in the consumer design record's
  failure-mode paragraph.

## 2026-12-17 — Increment 1 security rework: reviewed-host egress, reference grammar, classified preflight logs (round run_00mxr0lbya_3f3fcc4eb955)

**Status:** Landed on the round branch  **Commits:** this change's commit

### What
The security gate's two findings on 8e2753a:

- **Medium (probe egress):** `digestcheck.parsePinned` now validates
  the split name against the pullers' reference grammar (domain-host
  with optional port or bracketed IPv6 — single-label hosts included,
  the splitDockerDomain rule round 5 pinned; lowercase-alphanumeric
  repository components) before any request URL is built, so a
  settings name carrying `?`, `#`, `%`, an uppercase repository, or a
  malformed port is an error and never a steered request. The create
  preflight reads a reference on any host outside the reviewed
  registries (the `digestcheck` handshake table: quay.io, ghcr.io,
  docker.io, registry-1.docker.io — every host the compiled pins use)
  only when the config file opts in with the new
  `probeMirrorRegistries: true`; without the opt-in no request leaves
  the machine, the target stays advisory (one warning naming the
  layer, ref, and the opt-in), and the create proceeds. Config-file
  only, deliberately: an opt-in that changes what a create is refused
  over belongs to the reviewed file.
- **Low (preflight logs):** the OLM preflight's release-manifest
  fetch failure logs a fixed class plus the numeric status
  (`preflightFetchReason`), never the raw error — a non-200 body
  excerpt or a refused redirect's Location (signed query) can no
  longer reach a log line that runs before Apply ever does.
  `kube.FetchManifest` redirects are confined to the initial host
  plus the caller's reviewed hosts (OLM passes
  release-assets.githubusercontent.com, observed live: github.com
  serves the OLM release asset from there with a signed query), the
  Referer net/http derives on each hop is deleted, and refusals carry
  `kube.ErrRedirectRefused` without the redirect target's bytes.

### Why
A configured image reference is consumer input, not a reviewed
destination: unreviewed, it must not direct HTTPS egress from the CLI
machine, and a verdict read over the CLI's network path must not veto
a create whose nodes pull over their own. The OLM preflight log is
written on runs that never reach Apply, so it must hold the same
no-upstream-text discipline the digest fetcher already had.

### Testing / verification
- digestcheck: grammar cases in the malformed-refusal suite run over
  a rejecting transport (a request would classify Unknown and fail
  the error assertion); `ReviewedRefHost` covers every table spelling
  plus mirror/localhost:5000/[::1]:5000/uppercase-host cases.
- kindocp: `TestCreateSkipsAMirrorOverrideWithoutTheProbeOptIn` proves
  zero resolver calls (the fake records every ref), the create
  proceeds, and the warning is logged;
  `TestCreateProbesTheResolvedSettings` now sets the opt-in and keeps
  proving the probe-and-refuse path through it.
- kube: the redirect suite pins the reviewed-host refusal (unreviewed
  hop never reaches the transport, refusal names the host but not the
  Location's query) and the per-hop Referer deletion; olm: a
  synthetic marker in a non-200 body and in a redirect Location never
  reaches the captured preflight log, while the fixed class does.
- Battery: `go test ./...` green; vet/gofmt clean; `make lint` 0
  issues; TestCIContractHolds passes (unit-only change, no
  SHARD_N_TESTS/goTestTargets entries touched); `-race -count=2`
  green on kindocp, digestcheck, olm, kube, config; live
  `make check-pins` exits 0 — all 22 pinned image digests still
  resolve under the grammar (0 missing, 0 unpullable).

### Follow-ups
- GitHub serving a release asset from a host outside the reviewed
  set is a loud refusal naming the host; the remedy is a one-line
  `releaseAssetHosts` bump. Objects.githubusercontent.com is
  deliberately absent: not observed serving these assets.
- Increment 3's docs pass should note the opt-in in the consumer
  design record's failure-mode paragraph alongside the preflight.
  The `PinnedImageLayer` capability comment now carries both
  advisory exceptions (custom node image, unreviewed host without
  opt-in); PLAN §3.5's paragraph was updated here, so only the
  design record's paragraph remains for that pass.

## 2026-12-17 — Increment 1 review rework, round 6: an advisory merge does not end the preflight (round run_00mxr0lbya_3f3fcc4eb955)

**Status:** Landed on the round branch  **Commits:** this change's commit

### What
The review gate's P1 on 2125bdf:

- The merge that upgrades a host-pulled target to its deployed use
  re-ran the verdict with an unconditional `return` — over a custom
  kind node image the re-run verdict is an advisory (nil), so the
  merge ended the whole preflight and cancelled collectors still
  out: a pending collector error or malformed pin was skipped, and
  `Create` provisioned behind an incomplete preflight. The merge now
  uses the same guarded pattern as the verdict channel
  (`if err := …; err != nil { return err }`): an advisory keeps the
  loop waiting for every collector still out.

### Why
An advisory is "not proven dead", never "proven alive": ending the
preflight on one let a later collector's confirmed failure — or a
layer bug — vanish behind a create that proceeded anyway.

### Testing / verification
- New `TestCreateWaitsForRemainingCollectorsAfterAnAdvisoryMerge`
  (both refusable answers): over a custom node image the preflight
  sees the host advisory, then the deployed use's advisory merge,
  and still waits for a held independent collector whose error
  refuses the create — nothing provisioned. Verified red on the
  unconditional `return` (both subtests fail) and green on the fix.
- `go test ./...` green (46 packages); `go vet`/`gofmt` clean;
  `make lint` 0 issues; TestCIContractHolds passes (unit test only,
  no SHARD_N_TESTS/goTestTargets changes); `-race -count=2` green on
  kindocp, digestcheck, provider/kind; `git diff --check 6ed9e59`
  clean.

### Follow-ups
- The review's P2s stay queued for increment 3's docs pass, per the
  review's own routing: PLAN.md §increment-1 and the
  `PinnedImageLayer` capability comment still describe deployed-pin
  refusals without the custom-node exception. (The kind.go CRLF note
  needs no change: no valid generated cluster name contains a CR.)

## 2026-12-17 — Increment 1 review rework, round 5: verbatim cluster labels, puller-true repository rule, custom-node-image advisories (round run_00mxr0lbya_3f3fcc4eb955)

**Status:** Landed on the round branch  **Commits:** this change's commit

### What
The review gate's three P1 findings on 671d61e, plus its P2:

- The bounded listing keeps cluster-label values verbatim: a label
  `p-1 ` is the cluster `p-1 `, exactly the string kind's own
  `exists` compares, so the preflight's freshness classification and
  the live-cache guard see the same name the provider's create path
  sees (trimming let a same-inventory drift skip a probe and then
  provision the cluster). The P2 companion test now asserts the
  runner receives the listing's own 10s deadline under a background
  parent, not just that a shorter caller deadline cuts it.
- The probe queries the repository the node will pull, per the
  pullers' splitDockerDomain: a first segment carrying any uppercase
  character is a registry host (`Registry/service-ca-operator` reads
  the host `Registry` directly — previously it was misrouted to
  Docker Hub, whose 401→token→401 became a hard refusal of a valid
  override), and a pin spelled with `registry-1.docker.io` keeps its
  host and path (`registry-1.docker.io/golang` is not
  `docker.io/library/golang`; the puller fails the former). Only
  `docker.io` and its legacy alias `index.docker.io` gain `library/`;
  the API endpoint mapping stays separate (registry-1.docker.io is a
  fourth table key sharing docker.io's handshake).
- Refusable answers stay advisory when the fresh clusters provision a
  custom kind node image: a custom image can carry preloaded images
  and the layers' pods pull IfNotPresent, so a fresh node may start a
  Deployment from its own image cache after the registry removed the
  digest — the probe cannot see a node image's contents. The stock
  node image keeps the fast hard refusal. No new flag: the policy is
  `cfg.kindNodeImage != DefaultKindNodeImage` (one setting for every
  cluster, so the policy is the whole preflight's), and each advisory
  logs its own reason (host build input vs custom node image).

### Why
The preflight must not invent cluster names the daemon never had, must
not refuse a create over a repository the node never pulls from, and
must not refuse a create whose nodes can start the pin from their own
image cache — each was a false refusal of a working create.

### Testing / verification
- `go test ./...` green (46 packages); `go vet` clean; `gofmt` clean;
  `make lint` 0 issues; TestCIContractHolds passes (no new
  integration tests, no SHARD_N_TESTS/goTestTargets changes, no
  `.github/` writes); `-race -count=2` green on kindocp, digestcheck,
  provider/kind; `git diff --check 6ed9e59` clean.
- New discriminators: `TestResolveProbesTheRepositoryTheNodePulls`
  (both forms assert the exact request sequences and canonical keys —
  the uppercase host reads directly with no handshake, the
  registry-1 spelling keeps repo `golang` through its own handshake);
  `TestCreateGovernsRefusableAnswersByTheFreshNodeImage` (the same
  missing deployed pin × both resolutions: stock node image refuses
  with nothing provisioned, custom node image proceeds with the pin
  probed and the cluster created); `TestList`'s verbatim fixture and
  the background-parent deadline subtest.
- Live, real Docker Hub at the current `library/golang` digest
  (`69a66737…`): `docker.io/library/golang@…` Resolvable;
  `registry-1.docker.io/library/golang@…` Resolvable (canonical key
  keeps the API host);
  `registry-1.docker.io/golang@…` **Unpullable** — the repository the
  puller would fail;
  `Registry/service-ca-operator@…` **Unknown**, reason showing the
  direct read of `https://Registry/v2/…` — no Docker Hub routing, no
  handshake, advisory (the misrouted request answered Unpullable
  before).
- Live, real docker 29.1.3: a container labeled `io.x-k8s.kind.cluster=p-1 `
  — `docker ps --format {{.Label …}}` prints `p-1 ` verbatim, and the
  fixed provider `List` returns `["p-1 "]` (trimmed at 671d61e it
  would have reported `p-1`, a name kind's exists does not
  recognize). Scratch probe files ran via `go test -overlay` and
  never entered the tree; the container was removed.

## 2026-12-17 — Increment 1 review rework, round 4: bounded listing, host-only advisories, docker.io bare names, once-per-layer collection (round run_00mxr0lbya_3f3fcc4eb955)

**Status:** Landed on the round branch  **Commits:** this change's commit

### What
The review gate's four P1 findings on 6ed5908:

- The preflight's daemon read is bounded and honest: the kind
  provider's `List` no longer goes through kind's ListClusters (which
  ignores its context — a stalled daemon held the preflight open with
  no cancellation); it is one context-aware `docker ps` performing
  kind's own selection (the cluster label, stopped containers
  included) under a 10s deadline. A listing that cannot answer refuses
  the create with the listing error instead of treating unknown
  clusters as fresh — the old fail-closed would have refused a healthy
  reconcile over pins it may never pull.
- A host-only 404 is advisory too: BuildKit's default resolver can use
  the exact digest already stored locally when the remote lookup
  fails, so both Missing and Unpullable stay advisory for host-pulled
  build inputs. Both stay conclusive for a deployed use of the same
  reference, regardless of which use the preflight sees first — the
  merge's reclassification covers both answers by re-running the
  verdict policy on the upgraded target.
- A dotted bare name (`example.builder@sha256:…`) reads as
  `docker.io/library/example.builder` — the pullers' rule — instead of
  being refused as a registry with no repository. Only a slash makes
  the first segment a registry; `quay.io/@sha256:…` still fails, as an
  empty path segment.
- Collection is once per selected layer name, not once per
  (composition, layer) pair: one slice-plus-error result per collector
  and a verdict channel (two channels; the per-image streaming, call
  keys, and composition-keyed call types are gone). No built-in pin
  set varies by composition (scc-admission reads the composition for
  watched namespaces only; OLM reads global settings), so the union
  composition stands in for every plan's and a shared OLM override
  fetch runs once across clusters and profiles alike. The
  `PinnedImageLayer` contract now states the union-Env rule.

### Why
A remote daemon that stalls after the initial Docker check blocked
even a reachable registry's dead-pin verdict; treating an unlistable
daemon's clusters as fresh refused healthy reconciles; the host
builder could build fine from a locally-held digest the anonymous
read reports dead; a valid one-component Docker name hard-failed
before the correct registry was ever consulted; and the
composition-keyed streaming carried call types and state no current
layer needed.

### Testing / verification
- `go test ./...` green (46 packages); `go vet` clean; `make lint`
  0 issues; TestCIContractHolds passes (no new integration tests, no
  SHARD_N_TESTS/goTestTargets changes); `-race` green ×5 on kindocp,
  digestcheck, provider/kind, olm. `git diff --check 6ed9e59` clean.
- New hermetic discriminators: provider-level `TestList` (argv mirrors
  kind's selection; a stalled listing cut by its own short deadline;
  caller cancellation; a cancelled context runs nothing); the kindocp
  listing refusal (a daemon that cannot list refuses with the listing
  error while a dead pin sits in the probe set, proving no probe
  verdict surfaces and nothing is probed); the dotted-bare-name
  resolution test (canonical manifest/token URLs under
  docker.io/library/); the two-composition shared-lookup test (p-1
  full, p-2 narrow — one release fetch; the per-composition code this
  round replaces fetched twice). The host-pull advisory test now
  covers both refusable answers; the shared-reference test
  parameterizes both arrival orders × both answers.
- Operator incident: an owner-side probe reset this worktree to
  6ed5908 mid-verification; the edits were re-applied from session
  context and the whole battery re-run from the restored tree
  (TestCIContractHolds confirms the restored ci.yaml).
- Live bounded listing: a docker shim that answers `docker info` /
  `buildx version` and stalls on `ps` — create refuses in exactly
  **10s** with the listing error ("could not list the provisioner's
  clusters … signal: killed"), zero containers, no state root.
- Live regression: full-profile create green in **4m16s** through the
  reworked preflight (bounded List, once-per-layer collection, 9 refs
  all resolvable); the reuse re-run logs `digest preflight skipped`
  and reconciles in **31s**; verify all-PASS (10 layers + the expected
  single-cluster SKIP); delete clean, zero containers.
- Live dead deployed pin: `images.operator` overridden to a dead
  digest under the v0.4.2 pin's `7e136f52` prefix refuses in **<1s**
  naming layer, digest, 404, remedy — zero containers, no state root.
- Live dotted bare name: `builderImage: example.builder@sha256:<64hex>`
  — the preflight warns and proceeds, and Docker's own build resolves
  the identical form (BuildKit: "failed to resolve source metadata
  for docker.io/library/example.builder@sha256:…"); at 6ed5908 this
  create died at the preflight as a malformed reference.
- `make check-pins` exits 0 (**27s**).

## 2026-12-17 — Increment 1 review rework, round 3: fresh-only gating, one pull-policy capability, collection off the serial path (round run_00mxr0lbya_3f3fcc4eb955)

**Status:** Landed on the round branch  **Commits:** this change's commit

### What
The review gate's three P1 findings on 23749b5, plus its P2:

- The preflight holds a verdict only on plans that will provision a
  fresh cluster, classified by one provider `List` before anything is
  provisioned. A fresh cluster's nodes must pull every planned pin
  anonymously at rollout, so a dead pin there is a certain failure the
  probe converts into a fast refusal; an existing cluster's layers
  re-apply over images its nodes may already hold (the service-ca
  operator runs IfNotPresent), and a registry refusal alone is not
  proof a reconcile cannot converge — reuse plans are not probed at
  all (skipped with a log line). A provider that cannot list fails
  closed: every plan is probed as fresh. The reuse path's ownership
  checks are unchanged.
- One capability, `layers.PinnedImageLayer`, replaces
  `RegistryImageLayer` + `HostPulledImageLayer`: `PinnedImages(ctx,
  env)` returns refs each tagged `HostPulled`, and carries the
  caller's context. The merge keeps the strictest use per canonical
  ref regardless of arrival order: a deployed use arriving after a
  host-pulled use upgrades the target — the already-warned anonymous
  denial then refuses, and the deployed layer names the refusal; a
  host-pulled use never downgrades a deployed one. Exactly one probe
  runs per canonical ref.
- The capability calls run concurrently with the probes they feed: one
  goroutine per distinct (profile composition, layer) pair, so a
  shared profile's OLM override release fetch runs once per create
  (not once per cluster, previously up to 64 serial 30s windows) and
  is cancellable through the caller's context. A stalled release
  fetch never holds back another layer's pins; the first conclusive
  refusal returns immediately and cancels the lookup.
- docs/PLAN.md §3.5 and the increment-1 record now describe the
  single capability, the fresh-only policy, and the
  once-per-composition collection (the P2: the standing design no
  longer describes an unconditional refusal through two capabilities).

### Why
A pure-reuse create whose pods are Running with cached images
converges after the registry garbage-collects the digest; the
unconditional refusal broke that supported path. A first-seen
host-build use could suppress a deployed-use refusal (order mattered).
And a stalled GitHub/CDN release fetch sat on the serial path to
every other verdict — 30s per cluster, uncancellable.

### Testing / verification
- `go test ./...` green (46 packages); `go vet` clean; `make lint`
  0 issues; TestCIContractHolds passes (no new integration tests);
  `-race` green on kindocp, olm, monitoring, sccadmission, routeshim,
  serviceca, machineconfig, layers (kindocp ×5 runs).
- New hermetic discriminators: the stalled-lookup test (two plans,
  one lookup, prompt refusal, cancellation observed — a serial
  implementation trips the timeout); the shared-ref both-orders test
  (log-capture proves the advisory was warned before the deployed use
  arrived, then the refusal; one probe either way); the fresh/reuse
  test (matching existing cluster reconciles with zero probes, same
  verdict refuses a fresh request, a fresh sibling keeps the refusal).
- Live refusal: fresh create with a dead `service-ca` images.operator
  digest exits 1 in **0.68s** naming layer, digest, 404, remedy —
  zero containers, no state root created.
- Live regression: default full-profile create green (**3m56s**, 10
  layers), verify all-PASS, delete clean.
- Live reuse (the new gating): re-running the same create takes the
  reuse path, logs `digest preflight skipped: every planned cluster
  already exists`, reconciles all 10 layers green in **32s** (no
  probe, no pulls) — at 23749b5 this run probed all 9 refs and a dead
  pin would have refused the healthy reconcile.
- Live override: 2-cluster create with the v0.45.0 OLM override green
  in **52s**; both clusters' three OLM Deployments run exactly the
  override's `f228c7a6…` digest, verify all-PASS including
  cross-cluster NodePort, delete clean. `make check-pins` exits 0
  (27.5s).
- Boundary found, not this round's scope: full profile + a
  non-default OLM version fails at the monitoring layer — v0.45.0's
  catalog-operator cannot dial the catalog server's ClusterIP
  (`i/o timeout` on 50051; Service and Endpoints present), so the
  Subscription never resolves a CSV within its 10m wait. Reproduced
  single-clustered; the default OLM on the same binary is green, and
  the preflight is a read-only registry probe that cannot affect
  in-cluster networking. The combination was never live-tested before
  (earlier override evidence used a 2-layer profile). Left for the
  owner: decide whether non-default OLM versions are a supported
  full-profile combination or carry a documented boundary.

## 2026-12-17 — Increment 1 review rework, round 2: override fetch, host-pull policy, concurrent probes (round run_00mxr0lbya_3f3fcc4eb955)

**Status:** Landed on the round branch  **Commits:** this change's commit

### What
The review gate's three P1 findings on fdcf511:

- An `olm.version` override contributes its real probe targets now:
  the preflight fetches the override's own olm.yaml through Apply's
  bounded retry (`preflightFetchWindow`, 30s), verifies it against
  the settings' reviewed digest, and reads the Deployment images out
  (`overrideReleaseImages` / `deploymentImages` — containers and
  initContainers, digest-pinned refs only). A fetch failure is
  advisory (no verdict on unread bytes; Apply refetches with its own
  bounds); a digest mismatch or decode failure of verified bytes
  refuses. The compiled mirror stays the default release's target
  alone.
- Builders moved to a new `layers.HostPulledImageLayer` capability:
  the host's `docker build` pulls them with its own credential store,
  so an anonymous Unpullable is advisory there (WARN, create
  proceeds) while deployed pins keep the refusal — kind nodes pull
  anonymously. Missing refuses for both. scc-admission (its
  RegistryImages is gone — it deploys no registry image), route-shim,
  and monitoring's exporter builder moved; the full-profile probe set
  is unchanged (9 unique refs).
- The probes run concurrently with no shared budget: each is bounded
  by its own per-request timeouts, a stalled registry holds only its
  own probe, and the first conclusive refusal returns immediately
  (one error naming layer, ref, and remedy) cancelling the rest — no
  aggregate, so a confirmed failure never waits behind unrelated
  reads. `preflightBudget` is gone.

### Why
v0.45.0's manifest deploys a different operator digest than the
compiled mirror; skipping overrides left exactly that image
unchecked. A private builder pinned by digest is denied anonymously
but builds fine with the host's credentials — refusing it failed
healthy creates. And four stalled serial reads could exhaust the 60s
budget before later refs were ever requested, hiding a reachable
registry's dead pin behind an unrelated outage.

### Testing / verification
- `go test ./...` green; `go vet` clean; `make lint` 0 issues;
  TestCIContractHolds passes (no new integration tests). `-race`
  green on kindocp, olm, sccadmission, routeshim, monitoring.
- Hermetic boundary: the override-fixture test pins extraction
  (dedupe across the release's three Deployments, initContainers in,
  floating tag / configmap-registry arg / CatalogSource out,
  olm.yaml-only fetch); collection-boundary test pins the 9-ref set
  and the host-pulled flags; policy tests pin build-vs-node
  Unpullable separately; the stalled-first-ref test pins
  refusal-without-waiting and all-refs-attempted.
- Live, the reviewer's scenario: the real v0.45.0 override's preflight
  extracted `quay.io/operator-framework/olm@sha256:f228c7a6…` in 77ms
  and the production resolver classifies it Resolvable; create with
  the override installed OLM v0.45.0 (45s, 2 layers), verify all-PASS,
  delete clean.
- Live refusals: an override whose olmManifestsDigest does not match
  the fetched bytes refuses in **0.175s** (fetch+verify moved ahead of
  provisioning); a dead deploy pin (service-ca override) refuses in
  **0.513s** naming layer, digest, 404, remedy — zero containers, no
  state root on both.
- Live regression: full-profile create **3m33s** (10 layers), verify
  all-PASS, delete clean; `make check-pins` exits 0 (23.6s).

## 2026-12-17 — Increment 1 review rework: puller-true references, OLM's deployed image, no retry engine (round run_00mxr0lbya_3f3fcc4eb955)

**Status:** Landed on the round branch  **Commits:** this change's commit

### What
The review gate's five P1 findings on 3d665e6, plus its P2:

- References normalize to the pullers' spelling before the request
  URL and before deduplication (`digestcheck.CanonicalRef` /
  `parsePinned`): a name with no host means docker.io, a
  single-segment docker.io repository is an official image under
  `library/`, and docker.io's aliases (index.docker.io,
  registry-1.docker.io) are one registry. The preflight deduplicates
  on the canonical form.
- A failure of the anonymous token handshake itself classifies
  Unknown (`digestcheck.AuthError`, deliberately non-wrapping):
  before, a token-endpoint 404 read as Missing and a token-endpoint
  401/403 as Unpullable — refusals no authorized manifest request
  ever backed.
- The create-only fetcher holds no retry machinery: one bounded
  attempt per handshake step (transient failures are advisory, so a
  retry only defers the verdict). One wall-clock budget
  (`preflightBudget`, 60s) bounds the whole probe instead; refs the
  budget exhausts classify Unknown and the create proceeds.
- Cancellation during the probe is honored before the state writes:
  `Create` re-checks the context after the preflight, before
  `EnsureRoot`/`SetExpectedClusters`, so a cancelled run cannot
  rewrite the expectation verify holds clusters to.
- OLM's preflight set is what the release deploys: the operator
  image every Deployment Apply waits on (compiled mirror
  `DefaultOperatorImage`, bump-together with DefaultVersion and the
  reviewed digests), not the configmap-registry image no built-in
  target ever pulls (which stays in the staleness gate). An
  overridden release's operator image rides its own digest-verified
  manifests and contributes no probe target — nothing can read it at
  plan time.
- The staleness gate resolves the new operator pin like every other
  tree pin (existence table: 22 targets).

### Why
The probe must neither refuse healthy creates nor wave dead ones
through. A bare `golang:…@sha256:` builder override (valid Docker
syntax) was refused as malformed; `docker.io/golang@sha256:` read
unpullable because Docker Hub serves official images only under
`library/` (401 for `/v2/golang`, 200 for `/v2/library/golang`).
Token-endpoint outages manufactured refusals. Serial retries let one
stalled registry defer a confirmed dead pin's verdict for minutes.
And OLM probed an image creates never pull while the image every
rollout waits on went unchecked.

### How
- `parsePinned` implements the Docker host rule (first segment is a
  registry only with a dot, a port, or as localhost); quay.io/ghcr.io
  refs are unchanged, foreign mirror hosts stay direct-only.
- `AuthError` carries a fixed reason and no Unwrap, so the auth
  endpoint's status can never masquerade as the manifest request's.
- OLM: the default release's olm.yaml pins
  `quay.io/operator-framework/olm@sha256:4404599e…` in olm-operator,
  catalog-operator, and packageserver; the compiled mirror names it.
- Test boundary pinned by `TestCreateFullProfileProbesTheBuiltinsPins`
  (9 unique refs: configmap-registry out, operator in).

### Testing / verification
- `go test ./...` green, `make lint` 0 issues, `go vet` clean,
  TestCIContractHolds passes (no new integration tests, so no
  SHARD_N_TESTS / goTestTargets changes).
- Live: bare `golang:1.27.4-alpine@sha256:70bd…`, `docker.io/golang@…`,
  and the fully-qualified form all resolve Resolvable and share one
  canonical form; the OLM operator pin resolves live; v0.4.2's dead
  machine-config digest still classifies Missing.
- Live refusal: dead-digest `images.operator` override exits 1 in
  **2.06s** naming layer service-ca + digest + remedy, zero
  containers, no state root; a dead digest under the bare `golang:`
  alias exits 1 in **2.6s** naming scc-admission (previously the
  malformed-refusal path).
- Live end-to-end: full-profile create **3m49s** (10 layers, the
  probed operator image pulled and rolled out), verify all-PASS,
  delete clean, zero containers left.
- Live `make check-pins` exits 0 with 22 pinned digests resolving.

## 2026-12-17 — Increment 1: shared digest resolution + create preflight (round run_00mxr0lbya_3f3fcc4eb955, draft PR pending)

**Status:** Landed on the round branch  **Commits:** this increment's commit

### What
`internal/digestcheck` owns the one four-state digest resolution
(resolvable / missing / not-anonymously-pullable / unknown) over
quay.io, ghcr.io, docker.io — moved out of tools/check-pins, which now
reads it through its bounded client (the Fetcher interface). The
`layers.RegistryImageLayer` optional capability exposes each selected
layer's resolved digest-pinned registry images; `kindocp.Create`
probes their deduplicated union once per invocation, after plan
validation and the build-prerequisite probe, before the state root is
ensured and before the first cluster is provisioned. Missing or
not-anonymously-pullable refuses the create naming layer and digest;
unknown logs a warning and proceeds.

### Why
Gap (b) of the wishlist item: a dead digest's failure tax is a rollout
timeout 15-20 minutes into a create. The probe converts it to a
seconds-fast, actionable refusal. Sharing one resolution with the
staleness gate (B4) means the daily job and the create cannot disagree
about a state.

### How
- The resolution core (registry table, URL builder, anonymous token
  handshake, manifest-shape validation, four-state classification)
  moved from `tools/check-pins/existence.go` + `quaypins.go` +
  `olm.go` into `internal/digestcheck`. check-pins keeps its richer
  bounded client and its report semantics; `existence.go` shrinks to
  the gate's boundary (the pin table, the pre-fetch structural
  refusals, the report aggregation). Request sequences are unchanged.
- A host outside the three-registry table (a layer setting's mirror
  override) is read directly and anonymously: a challenge there reads
  unknown, never unpullable — the pullers complete handshakes the
  probe cannot, and a refusal would fail a create whose images pull
  fine. check-pins keeps its stricter source-policy refusal (a pin on
  a foreign registry fails the run).
- create's own bounded fetcher (`digestcheck.NewFetcher`): 15s
  per-attempt timeout, 2 fixed-backoff retries (transport errors, 429,
  5xx only — a 401/404 is deterministic), 4 MiB body cap, redirects
  refused, no Referer, fixed diagnostics that quote no upstream text.
- Probe boundary: the deployed pins plus the three builders' pinned
  builder images — 11 pins, 9 unique refs on a full-profile create
  (the three builders share one digest today; the dedup is by
  reference). The kind node image stays outside (kind fails fast on
  it) and monitoring's BundleImage stays outside (create never pulls
  it — its death would not fail a create, so probing it would refuse
  healthy creates). The OLM release assets' own operator images stay
  outside: they ride digest-verified fetched bytes, not layer
  settings.

### Decisions & trade-offs
- Deduplicated union, one resolution per unique ref: the probe cost is
  bounded by the pin set, not the cluster count. A ref shared by
  layers is reported under the first layer that names it.
- The preflight runs on pure-reuse creates too (layers redeploy on
  every apply) — same rule the build-prerequisite probe holds.
- No new integration test: a live refusal test would depend on quay.io
  answering, and a quay outage would flip it (unknown never refuses a
  create, so the assertion would fail for the wrong reason). The
  refusal path is unit-tested with a fake resolver; the live evidence
  below covers the real path.

### Testing / verification
- `go test ./...` green, `make lint` clean, `go vet ./...` clean.
- Live refusal: `kind-ocp create` with `images.operator` overridden to
  v0.4.2's dead `origin-machine-config-operator@sha256:7e136f52…`
  exits 1 in **1.2s**, names layer service-ca and the digest, and
  provisions nothing (no containers, no state root created).
- Live healthy-path probe cost: the 9-unique-ref full-profile set
  resolved against the real registries in **1.86s** (all resolvable).
- Live end-to-end: a full-profile `create --count 1` succeeded in
  4m14s with the probe in the path; `verify` all-PASS (10 layers);
  `delete` cleaned everything.

### Follow-ups
- Increment 2 (this round): check-pins covers each supported release
  tag's pin set, fail-loud — the protection for consumers already
  pinned to old tags, since the preflight only ships in future
  releases.
- Increment 3 (this round): maintenance.md and the consumer design
  record's failure-mode paragraph.
