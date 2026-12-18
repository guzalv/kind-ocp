# 8. Consumer GitHub Actions — design record (§8)

History: docs/agent-worklog/consumer-github-actions.md. §8
numbering kept for cross-references.

## Design

A create/delete composite-action pair for ephemeral GitHub-hosted
runners, plus the shared library, the remote self-test, and the
local gate:

- `.github/actions/create/action.yml` — validate the inputs →
  resolve the scope → set up Go → `go install` the pinned release
  → `kind-ocp create` → emit the clusters output →
  `kind-ocp verify`.
- `.github/actions/delete/action.yml` — self-sufficient (its own
  setup and install steps), idempotent `kind-ocp delete --config
  '' --prefix <p> --state-root <r>`. The `prefix` input is
  required: delete never derives a scope, so it cleans exactly the
  scope create published.
- `.github/actions/lib.sh` — the shared helpers (log neutralizer,
  two tool wrappers, two input validators) that every run step
  sources through its `ACTION_LIB` env mapping.
- `.github/workflows/action-self-test.yaml` — the Linux-runner
  proof: it consumes the pair end to end on ubuntu-latest (create
  count 2 full profile, assert the output contract, delete under
  `if: always()`, assert cleanup). The local gate runs on macOS +
  Docker Desktop, so only this workflow proves hosted-Linux
  behavior. Dispatch + nightly only, never `pull_request` or
  `pull_request_target`.
- `tools/local-gate.sh` — the local gate. It runs the actions'
  own `run:` scripts with test values supplied explicitly; it
  never resolves a `${{ }}` expression (not a runner emulator).
  It asserts every run step's exact wiring (id, shell, the whole
  env mapping) before anything runs, refuses steps carrying `if:`,
  `continue-on-error:`, or `working-directory:`, resolves every
  remote `uses:` pin against api.github.com (one SHA per repo
  across the actions and the self-test), and holds lib.sh to the
  same no-`${{ }}` invariant under `bash -n`. Its step arrays are
  the single source of the call sequence, so a declared step
  cannot silently never run. Scenarios: `yaml`, `smoke`, `e2e`,
  `failure`, `spaced`. Not used by CI.

### Failure-cleanup leg

After the green-path asserts, the self-test proves the failure path
(the local gate's e2e sabotage model runs on macOS only; this leg is
the hosted-Linux proof):

- Sabotage: drop `node-role.kubernetes.io/master` from the first
  cluster's first node. The node-labels verify check FAILs on
  exactly that deviation, so the failure is deterministic and its
  row identifiable.
- Real failure, green job: the verify step runs `kind-ocp verify`
  under `continue-on-error: true` and fails with the tool's own
  exit status, so GitHub records a failed step outcome ahead of the
  delete step while the nightly stays green. Its output lands in a
  runner-local file, never the step log: nothing from it is
  published until the diagnostics step has checked it.
- Diagnostics assert (runs only on
  `steps.sabotage-verify.outcome == 'failure'` — GitHub's own
  record, not an inverted rc assert): the captured file is checked
  for credential-looking content FIRST (a refusal echoes a fixed
  message, never the file); then ONE row must bind the sabotaged
  cluster, the `layer:node-labels` check, the FAIL status, and the
  missing-master detail — a split match (the FAIL row from one
  cluster, the missing-label text from another's) does not satisfy
  it. The capture never crosses to a step log on any branch: verify
  details are free-form tool output (they can quote Kubernetes API
  errors verbatim), and the three-literal credential scan is a
  fail-closed canary on the product, not a redaction — so the step
  publishes only fixed strings over the validated prefix and the
  known check and label, on success and on every refusal alike
  (security review 2026-12-17; the earlier shape replayed the
  capture, neutralized, on a missing row).
- Fail-closed (runs only on `sabotage.outcome == 'success'` and a
  non-failure verify outcome): a sabotage that fails to fail verify
  reddens the job — the one unacceptable outcome is a false green.
  A failed or skipped sabotage never reaches it; the job is already
  red and the delete step still cleans.
- Teardown: the delete step and the deletion asserts are unchanged
  and run under `if: always()` after the failed step. Cost: ~2–5
  runner-minutes per nightly run (same job, same clusters). No
  artifact steps — the raw failure output never leaves the runner —
  no new `uses:` steps, triggers unchanged.

Guard: `test/integration/selftest_contract_test.go` pins the
contract fail-closed over the placed file alone,
`.github/workflows/action-self-test.yaml` — the failure-cleanup
content was authored at `tools/ci/action-self-test-staging.yaml`
(`tools/ci/workflow-staging.yaml` is ci.yaml's reserved slot, never
this file's) until the placement `git mv` removed that copy, and any
entry there now, left over or reintroduced, is a refusal naming
both paths, exactly as ci.yaml's guard does
(docs/design/ci-sharding.md). The local gate resolves the same
placed-file-only way and dies on a staging entry. One ordered step
projection pins names, ids, action references, conditions,
continue-on-error, and with blocks — no separate scans duplicate
those cases; around it the guard pins the trigger set and the
nightly cron, the workflow-level `contents: read` with job-level
`if`/`continue-on-error`/`permissions` bans, the ubuntu-latest
runner and 30-minute budget, the no-`${{ }}`-in-run rule, and
`bash -n` over every run body. Mutations run against the real
workflow, not a fixture. Two steps' scripts are executed rather
than pinned as text: `TestSelfTestVerifyConfinement` runs the
verify step against a stub kind-ocp — the tool's exit status
survives to the step, the step's own log stays empty, and both
streams land in the runner-local capture, so a tee or a
failure-time replay of the capture fails it — and
`TestSelfTestDiagnosticsScript` runs the diagnostics step against
synthetic logs (single-row binding, fixed-string publication — the
capture never crosses to the step log on any branch, so a synthetic
Kubernetes API error carrying none of the blocked markers stays
private) and `TestSelfTestFalseGreenRefusal` proves the fail-closed
step's exit status, which no hosted run reaches.

## Decisions

- Input names use underscores (`state_root`): the step `env:`
  mappings publish them as `INPUT_<NAME>`, and
  `INPUT_STATE-ROOT` would be unreferenceable in bash.
- No `${{ }}` inside any `run:` script. Composite run steps get no
  automatic INPUT_* variables, so every input and step-resolved
  value crosses through a step `env:` mapping. Input bytes are
  environment values, never script language, and the scripts quote
  every expansion. `ACTION_LIB` follows the same rule.
- The default prefix `ko-<run id>-<16 hex>` is RESERVED, not just
  drawn: one `mktemp -d` call in a job-local reservation root
  draws and reserves the name atomically. Two default creates in
  one job must never share a scope — a shared prefix would let one
  delete target both sets. A failed mktemp fails with a fixed
  message and publishes nothing. An explicit prefix is preserved
  verbatim and not reserved; the caller manages that scope.
- The prefix is validated with shell globs mirroring
  `config.ValidatePrefix`, never a line-oriented regex: a value
  containing a newline could pass one clean line and inject
  arbitrary lines into GITHUB_OUTPUT. kind-ocp re-validates; the
  mirror is the early, clear refusal.
- `prefix` and `state_root` are written to GITHUB_OUTPUT before
  anything that can fail, so an `if: always()` delete can clean a
  half-created prefix even when create dies during setup. Outputs
  are single-line `key=value` directives: a CR/LF `state_root` is
  refused, and the `clusters` JSON is asserted single-line before
  it is written. The state-root default `<RUNNER_TEMP>/kind-ocp`
  is runner-private and wiped between jobs.
- Each action validates its inputs once, in its first run step,
  before any tool or third-party action runs. The config path and
  the delete-side prefix and state root are refused unless
  single-line. `go_version` and `kind_ocp_version` are refused
  unless one token of `[A-Za-z0-9._~^+<>/=-]`: setup-go logs the
  version spec verbatim and go renders the module@version operand
  unquoted — output the action cannot sanitize, so the charset
  that cannot form a workflow-command introducer is the defense.
  Refusals use fixed messages and never echo the value.
- Every tool byte bound for the runner log passes lib.sh's
  `ko_neutralize_log`. The runner parses workflow commands
  (actions/runner v2.338.2) as `::name::` at the start of a
  trimmed line and `##[name]` anywhere on a line, and neither
  comparison is byte-wise (.NET TrimStart strips the full Unicode
  whitespace set; the culture-sensitive searches skip ignorable
  characters). The defenses are classification-independent: every
  `#` becomes `\#`, and every CR/LF-delimited line is prefixed
  `kind-ocp| ` — covering config-file CONTENT that kind-ocp's
  parse errors can embed. Tool exit statuses are preserved through
  the wrappers: `ko_run_tool` returns `PIPESTATUS[0]`;
  `ko_capture_tool` keeps stdout raw and replays stderr sanitized.
- The install steps pin `GOBIN` to
  `<RUNNER_TEMP>/kind-ocp-bin` and publish that directory through
  GITHUB_PATH: an ambient GOBIN must not decide where the binary
  lands or which one runs.
- `use_release_binary` defaults to `false`, preserving the source
  install. When true, setup-go is skipped and the opt-in step reuses
  the repository's root `install.sh` — the same checksum-verifying
  installer the README quickstart pipes to bash — with an explicit
  `--version` and a runner-local `--bin-dir`. Any download or
  verification failure stops the action; there is no fallback to
  `go install`. `kind_ocp_version` must be one URL path (no `.`,
  `..`, or empty segments) because the tag is interpolated into
  install.sh's download URL, and the step clears an ambient
  `KIND_OCP_INSTALL_BASE` so a calling workflow cannot redirect the
  download.
- `clusters` is composed by the action (`jq -c`) from
  `kind-ocp list` and `kind-ocp kubeconfig`, with `context` =
  `kind-<name>` (kind's naming invariant, asserted against live
  clusters by the self-test). Adding `--json` to the CLI is a
  non-goal. It is emitted after create succeeds and before verify
  runs, so a failed verify still leaves it populated for
  debugging steps.
- Ambient `KIND_OCP_*` is unset in every script that invokes
  kind-ocp: the action's contract is its inputs, not the runner's
  environment. `--config ''` is passed whenever no config input is
  given; `prefix` and `state_root` are always explicit flags;
  `count` and `profile` are added only when non-empty, so the
  config file or built-in defaults govern them.
- No buildx setup step: GitHub-hosted ubuntu runners ship the
  buildx CLI plugin, and plain `docker build` uses the default
  builder.
- Third-party actions are SHA-pinned with version comments
  (setup-go v7.1.0 in both actions, checkout v7.0.1 in the
  self-test — ci.yaml's commits). The gate resolves every pin
  against api.github.com, so a typo'd or drifted pin fails gating
  locally. `setup-go` runs with `cache: false`: the caller need
  not be a Go project.
- `kind_ocp_version` names a released kind-ocp tag. Both install paths
  use the input pin, not the action ref's tag, to select the kind-ocp
  version that runs. Keep
  `kind_ocp_version` and `go_version` aligned between create and
  delete. Failure mode: a release's own embedded image pins can be
  garbage-collected upstream, and every fresh create through the
  actions then fails at the layer that pins them. kind-ocp builds
  carrying the create-time digest preflight refuse fast instead —
  the probe names the layer, the reference, and the remedy before
  anything is provisioned — and the nightly pins-stale run names
  the latest published release's dead digest the day it dies, so
  the failure is known before a consumer hits it. That coverage is
  scoped to the latest published release only (owner decision
  2026-12-17): an older tag's dead digest has no remedy but
  retiring the release, which breaks pipelines still working —
  consumers keep old tags alive by overriding dead pins with live
  digests — while the latest release is the upgrade path every
  remedy points at, the one the nightly must protect (detail:
  [maintenance.md](../maintenance.md), "Defaults and pins"). The
  action pair itself is healthy in that failure; the remedy is a new
  kind-ocp release plus a default bump, never an action change.

## Constraints

- `.github/` is authorized-session-only for the automated sessions
  that develop this repo. A file staged outside `.github/` for
  those sessions must be location-independent by construction —
  nothing in it names its own location — so the authorized move is
  a pure `git mv` with no content edit.

## Procedures

- Bumping the pair: edit both `action.yml` files (defaults
  aligned), run `tools/local-gate.sh all`, then dispatch the
  self-test remotely and require green — local gating cannot prove
  Linux-runner behavior. Details in docs/maintenance.md
  ("consumer actions").

## Open items

- The v0.4.2 default's machine-config pin died upstream. Closed
  2026-12-17: the default is v0.4.4 now, the nightly pins-stale run
  verifies the latest published release's pin set (the release-tag
  coverage, which reported v0.4.2's dead digest the day it landed;
  scoped latest-only the same day — an old tag's dead digest has no
  remedy but retiring the release, which breaks pipelines still
  working through digest-only overrides, while the latest release
  is the upgrade path the nightly must protect; older tags'
  known-dead digests are recorded in docs/maintenance.md), and
  kind-ocp builds carrying the create-time preflight refuse fast on
  a dead pinned digest. A released tag's dead pin is repaired only
  by a new kind-ocp release; history: docs/agent-worklog/pin-liveness.md.
