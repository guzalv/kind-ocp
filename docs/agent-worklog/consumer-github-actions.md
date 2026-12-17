# Consumer GitHub Actions — the create/delete composite pair

Retroactive backfill (2026-12-15): reconstructed from git history, design records, and the ledger; not written at implementation time.

Standing rationale, contract decisions, and the local-gate design live in the design record: [docs/design/consumer-github-actions.md](../design/consumer-github-actions.md) (§8). This file records the change events.

## 2026-12-17 — Copyable multi-cluster example, tested-together pair, ownership (draft PR #27)

**Status:** Draft — PR #27 pending the round's gates; this round never merges itself.  **Commits:** `e308b2b`, `12d8562`, `b134c43`, `4f30f73`, `c362111`; rework pass: merge of `origin/main` plus that commit; re-gate pass: this commit. Draft PR: https://github.com/stackrox/kind-ocp/pull/27

### What
- docs/github-actions.md: a standalone `workflow_dispatch` example — create and delete pinned to reviewed commit `e1c49a8` (`kind_ocp_version: v0.4.4`, `use_release_binary: 'true'`; no release tag carries the input yet), strict consume probe, best-effort diagnostics before delete, delete reusing the early `prefix`/`state_root` outputs; "The tested-together pair" and "Ownership and support" sections. Docs-only round — no runtime, workflow, or `.github/` change.
- Review fixes (`b134c43`): standalone trigger, 30s probe bounds, corrected shell claim.
- Security-gate fix (`4f30f73`): both run scripts pipe tool output through an inline `sanitize` (CR→LF, `#` escaped, `diag| ` prefix — the `.github/actions/lib.sh` pattern); timeouts capped TERM 30s / KILL 35s; issues split from SECURITY.md's private reporting.
- Rework pass (after main merged `use_release_binary` and the review/security gates failed):
  - Tested-together section restated from the merged self-test: checkout action code plus the checksum-verified `v0.4.4` release binary (both steps set `use_release_binary: 'true'`); the example then pinned `@v0.4.4` source-build, which that pass called an untested combination — the re-gate pass below corrects both points.
  - Caveats bullet keeps the core point the merge dropped: the `kind_ocp_version` input, not the action ref's tag, decides which kind-ocp runs.
  - Both run scripts emit raw `echo "::remove-matcher owner=go::"` before any probe output (load-bearing while the example source-built: create's setup-go registers the job-wide Go matcher, whose regexp matches prefixed lines, so cluster text could forge annotations despite `sanitize`).
  - Ownership states the P2 fact: no doc names a triage owner or SLA for ordinary consumer issues; CODEOWNERS (`@guzalv`, all paths) is the only standing assignment.
  - Diagnostics extraction drops entries whose value is not an object, so a malformed `clusters` output degrades instead of aborting with jq's exit 5 (tester P3; unreachable through create's real output shape).
- Re-gate pass (this commit; gates ran tester PASS, review FAIL, security FAIL):
  - Security MEDIUM: both example steps pin `e1c49a8` and set `use_release_binary: 'true'`, so neither action runs setup-go (`if: inputs.use_release_binary != 'true'` in both merged manifests) and no Go problem matcher registers anywhere in the job — at `v0.4.4` the create/verify probes interpolate cluster-controlled Route condition messages into timeout errors and delete can propagate API errors, all matcher-annotatable. The `remove-matcher` echo stays as defense-in-depth for a future action ref that re-adds a matcher. A commit, not a tag: `git tag --contains 1c308e9` is empty; the doc says to prefer a release tag once one is cut.
  - Review: "rejects" corrected in both spots — the v0.4.4 manifests do not support the input (their inputs end at `go_version`); the runner logs `Unexpected input(s)` as a warning and continues, and the action still builds from source.
  - Review: the source-build pair is not untested — nightly run 50039723929 (2026-12-17, HEAD `f33e0e6`, `.github` identical to the `v0.4.4` tag, self-test predating the input) source-built CLI `v0.4.4` green. The doc keeps this as history; the remote `uses:` invocation and the example scripts were never exercised.
  - Review P3: the diagnostics jq comment states exactly what the filter drops (non-object values; a missing `kubeconfig`/`context` still passes and fails its own guarded kubectl), and the strict consume filter gains `type == "object"` so mixed shapes hit the fixed error wording instead of jq's raw "Cannot index string" (tester note).
  - Review P3: PLAN.md's wishlist-4 entry trimmed to outcome, tested pair, ownership, and history links.

### Why
Wishlist #4: consumers lacked a copyable multi-cluster example, a statement of what the self-test actually proves runs together, and an ownership boundary. Gates: review (stale tested-together claim, ownership P2, worklog P3), security (matcher annotation hole), tester (acceptance held). Re-gates: tester PASS; review FAIL (rejects claim, untested claim, jq comment P3, PLAN trim P3); security FAIL (matcher-free pins MEDIUM, rejects LOW).

### How
- The consumer probe stays strict (validation fails the step on a bad clusters shape) and times out at 30s; diagnostics are guarded and best effort under GitHub's `bash -e`, never printing kubeconfig file contents. The sanitizer is inlined per step, not sourced from the repo: a consumer pinning the actions has no checkout of it.
- Facts traced to the merged `.github/` files (read-only this round): the self-test invokes `./.github/actions/{create,delete}` with `use_release_binary: 'true'` and the `kind_ocp_version` default `v0.4.4`; both action manifests default `use_release_binary` to `'false'`; setup-go runs `if: inputs.use_release_binary != 'true'` (pinned `d8cbb80` v7.1.0).

### Testing / verification
- Static only, per the round brief (docs-only; no clusters, Docker, or dispatch): actionlint on the example fence; `bash -n` + shellcheck on both extracted scripts; ownership claims traced to maintenance.md, SECURITY.md, CODEOWNERS, and the action metadata.
- Forgery harness (stubs emitting `::error::`, `::add-mask::`, `##[error]`, CR-smuggled markers on stdout+stderr): every marker arrives prefixed and `#`-escaped, no line starts with `::`, no adjacent `##`, kubeconfig sentinel never printed.
- Behavior matrix under GitHub's `bash --noprofile --norc -eo pipefail`: all-tools-fail, missing binaries, empty clusters, unparseable clusters → diagnostics exit 0; a probe failure fails the consume step; hanging API → exit 124 at 30.0s; a TERM-ignoring stub stops at 35s per call.
- Re-gate pass: actionlint re-run on the re-pinned fence; `bash -n` + shellcheck re-run; the strict filter's mixed-shape case now emits the fixed error wording; every changed claim traced to the merged `.github` files, the `v0.4.4` tag, and run 50039723929 (`gh run view`: success, head `f33e0e6`).

### Follow-ups
- Per the merge protocol, any agent may mark PR #27 ready and squash-merge once all CI checks and the round's gates are green.

## 2026-12-15 — Nightly action-self-test red: the released binary's machine-config pin died upstream

**Status:** Skipped (fix is a new release cut, an owner decision; not cut)  **Commits:** none

### What
Three action-self-test runs failed at the machine-config layer (runs 49019744232,
49153332079, 49397633016). The 2026-12-14 nightly installed kind-ocp v0.4.2 and
died waiting 0/1 replicas on the machine-config-operator Deployment pinned to
`sha256:7e136f52…` (saved log: /tmp/ci-selftest-49397633016.log).

### Why
Upstream re-published the 5.2 tag at 20:06Z on 2026-12-10 and garbage-collected
the digests v0.4.2 pins (404 confirmed, ledger 2026-12-11). Main had already
moved through the 2026-12-11 and 2026-12-14 emergency repins (`e5f43bd`, `2bb661b`).

### How
The parallel CI-investigation round confirmed the dead-pin mechanism as its
secondary target (ledger, 2026-12-15). The action pair itself is healthy: the
failure sits in the released binary's pinned input, not in the actions.

### Decisions & trade-offs
- Fix = cut a new release carrying the live pins. The CI-investigation round
  deliberately cut none — an owner decision, per the round's scope.

### Follow-ups
- Same mechanism and precedent as v0.4.1/v0.4.2 (dead pin → patch release →
  default bump): see the 2026-12-10 entry below.

## 2026-12-10 — kind_ocp_version defaults to v0.4.1, then v0.4.2 (37bab8a, d1785cd)

**Status:** Landed  **Commits:** `37bab8a`, `d1785cd`

### What
Two same-day default bumps: v0.4.0 → v0.4.1 (`37bab8a`, the MCO repin release),
then v0.4.1 → v0.4.2 (`d1785cd`, the service-ca repin release).

### Why
Upstream digest GCs killed each previous release's machine-config pin. Fresh
runner creates through the actions failed until the default named a release
with live pins.

### How
Authorized `.github/` edits to both `action.yml` files, per the established
"bump and release" instruction. Local gate ALL PASS after each bump.

### Testing / verification
- Remote self-test GREEN after each bump: run 48465312255 (v0.4.1), run
  48573438154 (v0.4.2). Each fresh hosted runner created and deleted a
  full-profile cluster pair through the newly pinned release.

### Follow-ups
- The 20:06Z 5.2 tag re-publish killed v0.4.2's machine-config pin hours after
  the self-test went green — the root of the 2026-12-15 failures above.

## 2026-12-09 — kind_ocp_version defaults to v0.4.0 (490eed6)

**Status:** Landed  **Commits:** `490eed6`

### What
Default `kind_ocp_version` v0.2.1 → v0.4.0 in both `action.yml` files
(`go_version` 1.27.4 still satisfied the release's Go requirement).

### Why
v0.4.0 was published at 07:07:48Z; the actions default tracks the current
release so consumers get the machine-config layer and parallel create.

### How
Authorized `.github/` edit, local gate ALL PASS, pushed as 490eed6.

### Testing / verification
- Remote self-test GREEN (run 48250727706, conclusion success) — the v0.4.0
  release and consumer-action bump complete end to end.

## 2026-12-04 — count input default pinned to 2; kind_ocp_version defaults to v0.2.1 (93c1fce, cebe4af)

**Status:** Landed  **Commits:** `93c1fce`, `cebe4af`

### What
- `93c1fce`: the create action's `count` input default pinned to `2`. The CLI's
  own default moved to 1 that morning; the action kept the two-cluster contract
  the self-test and output contract assert.
- `cebe4af`: default `kind_ocp_version` v0.1.1 → v0.2.1 in both actions, after
  v0.2.1 was published (11:27:37Z).

### Why
The CLI default change would otherwise have silently changed the action's
behavior. The version bump followed the "no self-update" rule: an authorized
edit, never an automatic one.

### How
Authorized `.github/` edits; local gate ALL PASS (the create leg installed
v0.2.1 end to end).

### Testing / verification
- Remote self-test GREEN twice: run 47315559104 (count default), run 47329741337
  (v0.2.1 default).

## 2026-11-27 — Authorized move into .github/, v0.1.2 tag, remote self-test green (faebf1a)

**Status:** Landed  **Commits:** `faebf1a`, `a271580`

### What
Staged files moved to their operative paths: `.github/actions/{create,delete}/`
plus `lib.sh`, the self-test to `.github/workflows/action-self-test.yaml`, the
local gate to `tools/local-gate.sh`. Stale STAGED FILE blocks and staging
references cleaned. Tag v0.1.2 cut and pushed. Roadmap item checked off
(`a271580`).

### Why
`.github/` is protected from the automated sessions that develop this repo. The
move was planned from the start as authorized-session work per `action/MOVE.md`
(removed once it landed).

### How
Pure relocation plus reference cleanup — no content edits, because the staged
`uses:` paths were already the final operative ones. Local gate ALL PASS on the
operative paths.

### Testing / verification
- Remote self-test dispatched with the guarded script: GREEN in 3m11s on the
  v0.1.2 tag. Consumers reference the actions at that tag.

## 2026-11-26 – 2026-11-27 — The pair built and self-tested under action/ (round run_00mwxfl16r_7a5a85896512)

**Status:** Landed  **Commits:** `1c60127`, `7331f20`, `2e52a34`, `ce4add1`, `b3a6c0d`, `a8a4943`, `38c3921`, `7dd2673`

### What
The `create`/`delete` composite pair, the shared `lib.sh`, the staged
dispatch+nightly self-test workflow, the local gate, `action/MOVE.md`, a README
consumer section, and the §8 design record — 8 files, +1197 lines, all staged
under `action/`.

### Why
Roadmap item: let GitHub-Actions jobs in other repos (StackRox, Compliance
Operator) stand up kind-ocp clusters. Prow consumers were dropped — they cannot
use composite actions.

### How
One evidence-backed deviation from the roadmap sketch: no buildx setup step
(evidence in the design record). Six review-fix rounds then hardened the pair:
resolvable pins and exact gate wiring, real-runner inputs and single-line
outputs, dispatch-run gating, the invocation-unique reserved default prefix
(one mktemp call both draws and reserves it), single-line input refusals, and
the classification-independent log neutralizer against both runner
workflow-command parsers.

### Decisions & trade-offs
- Staging under `action/` with an authorized move after gating, rejected
  developing directly in `.github/` — the plugin's protectedPaths guard blocks
  every automated run from that tree.
- Local gate asserts exact step wiring instead of emulating `${{ }}`
  expressions — a partial-emulation design had accepted a step that could never
  run (design record).

### Testing / verification
- Local gate scenarios yaml/smoke/e2e/failure/spaced ALL PASS on Docker
  Desktop. The e2e created two full-profile clusters through the actions' own
  scripts installing the published v0.1.1, asserted the clusters JSON contract,
  a credential-leak grep, and clean delete.

### Follow-ups
- Round 14 died on a provider outage mid-verify (network, not a defect); round
  15 re-gated green. The authorized move is the 2026-11-27 entry above.
