# 8. Consumer GitHub Actions — design record (§8)

Moved verbatim from docs/PLAN.md §8 in the 2026-12-15 docs split; the § number is preserved for cross-references.

The §7 roadmap item as built. Everything stages under `action/`
because `.github/` is protected for the automated sessions that
develop this repo; the authorized-session move (paths, the stale
STAGED FILE block in ci.yaml, the v0.1.2 tag, the remote self-test
dispatch) was executed per `action/MOVE.md`, removed once it
landed.

Components:

- `.github/actions/create/action.yml` — composite action: validate the
  inputs → resolve the scope → set up Go → `go install` the pinned
  release → `kind-ocp create` → emit the clusters output →
  `kind-ocp verify`.
- `.github/actions/delete/action.yml` — self-sufficient (its own setup and
  install steps), idempotent `kind-ocp delete --config '' --prefix
  <p> --state-root <r>`.
- `.github/actions/lib.sh` — the shared helper library every run step that
  validates an input or runs a tool sources through its ACTION_LIB
  env mapping (the runner-resolved action path plus `../lib.sh` —
  an environment value like every input, never an expression
  inside a run script): the log neutralizer, the two tool wrappers,
  and the two input validators. One implementation instead of a
  copy per step per action; the gate runs it under `bash -n` and
  exercises it directly.
- `.github/workflows/action-self-test.yaml` — the remote proof: dispatch + nightly,
  ubuntu-latest, create (count 2, full profile — the webhook image
  build included) → assert the output contract → delete under
  `if: always()` fed by create's outputs → assert the cleanup. Its
  `uses:` paths are the final operative ones (`./.github/actions/…`),
  so the move needs no content edits.
- `tools/local-gate.sh` — the local gate: runs the actions' own
  `run:` scripts, called by name, with test values supplied
  explicitly. It is not a runner emulator — it never resolves a
  ${{ }} expression — after a review round found the earlier
  partial-emulation design accepting a step that carried `if:
  false` and `continue-on-error: true`. Instead it records, for
  every run step of both actions, the exact wiring it expects
  (id, `shell: bash`, and the whole env mapping, verbatim) and
  asserts each action.yml carries exactly that before anything
  runs, so a removed mapping or a changed scope reference fails
  with empty defaults and nothing supplied; run steps carrying
  `if:`, `continue-on-error:`, or `working-directory:` are refused
  outright (the gate would silently ignore them). It then runs
  each named step's script with test values for exactly those env
  keys; step-to-step data flow is the scope step's own
  GITHUB_OUTPUT file read explicitly (what the asserted
  `${{ steps.scope.outputs.* }}` wiring delivers on a real
  runner), and inputs a scenario does not pin fall back to the
  action.yml's declared defaults. Its step arrays
  (CREATE_RUN_STEPS / DELETE_RUN_STEPS) are the single source of
  the call sequence — the `yaml` scenario asserts each array
  equals the action.yml's declared run steps, and the drivers
  iterate the arrays — so a step the action declares cannot
  silently never run: missing from the array fails `yaml`;
  present in the array but without a driver branch dies at the
  first run. Its `yaml` scenario also resolves every remote `uses:`
  pin against api.github.com — a correctly-shaped SHA can still
  name no commit, and a review round caught exactly such a typo in
  the delete action's setup-go pin — over the two actions and the
  self-test explicitly (a directory scan would lose the self-test
  after the move), and requires one SHA per repo across them, so
  the two setup-go pins cannot drift apart. Its `yaml` scenario
  also parses the shared lib under `bash -n` and holds it to the
  same no-`${{ }}` invariant (it is sourced into run scripts).
  Scenarios: `yaml`
  (parse; pins resolve; injection, wiring, and step-sequence
  invariants), `smoke` (exact per-step wiring and the action
  outputs mapping; supplied and default inputs behave; the default
  prefix is unique per invocation under one run id and every
  allocation is drawn and reserved by one mktemp -d call whose
  hex-encoded template suffix is the published 16-hex component; a
  failing allocator — mktemp PATH-shimmed, so the failure is
  deterministic — fails with a fixed message and publishes
  nothing; a CR/LF state_root, a multiline prefix, a multiline
  config path, a multiline or marker-carrying kind-ocp/go version,
  and a multiline delete-side prefix or state_root are refused
  without the raw value reaching the log; tool diagnostics stay
  inert on both log boundaries — harmless-marker probes against
  the real lib and through the real create step, carrying the
  Unicode whitespace the runner's TrimStart strips and sed's POSIX
  classes miss (a review round found exactly that blindness) plus
  the culture-ignorable legacy shapes, compare byte-exact (cmp)
  against a hand-authored expected log, a fixture that shares no
  machinery with the sanitizer, so a gap inside the character
  classes either side uses cannot hide, with tool exit statuses
  preserved; delete enforces its required prefix), `e2e` (default-input
  create of 2 full-profile clusters, the full output contract,
  verify-failure propagation via a sabotaged check, a
  credential-leak grep over step logs and outputs, the planted
  ambient GOBIN staying unused), `failure` (a create killed
  mid-run — its own process group only — still exposed
  prefix/state_root and emitted no clusters; a delete run from a
  fresh step context cleans the half-created prefix), and `spaced`
  (a state root containing a space keeps the JSON valid and the
  kubeconfigs usable). It plants ambient `KIND_OCP_*` values
  around every step to prove the scripts neutralize them, gives
  every run a fresh mktemp scratch root and a unique run id
  (derived prefixes never collide across runs or invocations),
  and keeps the
  scratch root for inspection on failure. Not used by CI; the move
  handoff moves it to `tools/`.

Contract decisions:

- Input names use underscores (`state_root`), never dashes: the
  step `env:` mappings below publish them as `INPUT_<NAME>`
  environment variables, and `INPUT_STATE-ROOT` would be
  unreferenceable in bash.
- No `${{ }}` inside any `run:` script. Composite run steps get no
  automatic INPUT_* variables (GitHub documents this), so every
  input crosses through a step `env:` mapping
  (`INPUT_<NAME>: ${{ inputs.<name> }}`) and every value resolved
  by an earlier step through `env:` as well — input bytes are
  environment values, never script language, and the scripts quote
  every expansion. ACTION_LIB follows the same rule: the
  runner-resolved path of the bundled lib.sh crosses as an env
  value and is sourced, never an expression inside a script.
  `local-gate.sh yaml` enforces the no-`${{ }}`
  invariant (over the run scripts and the lib they source); the
  gate's `smoke` scenario fails if a mapping is
  removed or points at the wrong input.
- The prefix default is `ko-<run id>-<16 hex>` and it is RESERVED,
  not just drawn: one `mktemp -d "$reservations/scope.XXXXXXXX"`
  call inside `<RUNNER_TEMP>/kind-ocp-scope-reservations`
  (job-local) both draws the random name and reserves it
  atomically — the O_EXCL-dir creation and the internal retry are
  mktemp's own contract, so the action owns no draw loop, retry
  count, or draw validation (a review round rejected exactly that
  owned machinery). The eight template characters (mixed-case
  alnum) are hex-encoded — 16 lowercase hex chars, fixed width, no
  case collapse — to keep the published shape and the fixed-width
  property review round 6 added against concatenation ambiguity;
  the encoding is injective, so distinct reservations publish
  distinct prefixes. Random draws alone are not a uniqueness
  guarantee, and the run id alone is not invocation-unique: two
  default creates in one job would share a scope — the second
  reusing the first's clusters, either delete targeting both sets.
  A failed mktemp fails the step with a fixed message and
  publishes nothing. An explicit prefix is preserved verbatim and
  is not reserved — the caller manages that scope; a name prefix
  is not isolation, and on an ephemeral runner run identity plus a
  reserved per-invocation draw is all the uniqueness a default
  needs. The scope step validates it by mirroring
  `config.ValidatePrefix` with shell globs — not a line-oriented
  regex, which could let a value containing a newline match one
  clean line and inject arbitrary lines into GITHUB_OUTPUT.
  kind-ocp re-validates; the mirror is the early, clear refusal.
- `prefix` and `state_root` are written to GITHUB_OUTPUT before
  anything that can fail, so an `if: always()` delete can clean a
  half-created prefix even when create dies during setup. Outputs
  are single-line `key=value` directives: a `state_root` carrying
  CR or LF is refused outright (spaces stay supported), and the
  `clusters` JSON is asserted single-line before it is written, so
  no value can inject extra output lines. The state-root default
  is `<RUNNER_TEMP>/kind-ocp`: runner-private, wiped between jobs,
  and a location nothing should cache.
- Inputs whose value a tool echoes verbatim in its own diagnostics
  are defended twice, because review round 6 established that
  single-line refusals alone are not sufficient: the runner parses
  workflow commands in two formats (actions/runner v2.338.2,
  `ActionCommand.TryParse`/`TryParseV2`) — the modern `::name::`
  at the start of a line, after leading whitespace (the parser
  TrimStarts), and the legacy `##[name]` ANYWHERE on a line — so a
  single-line input is not a safe input and %q quoting is not a
  defense (an escaped-newline value arrives as one physical line,
  exactly the shape the legacy parser accepts mid-line). The
  defenses are the two decisions that follow: one validation point
  per action, and inert tool diagnostics.
- Each action validates its inputs once, in its first run step,
  before any tool or third-party action runs — the config check
  the Create/Emit/Verify steps each used to repeat lives only
  there now. The config path (kind-ocp renders
  `config file <path>: …` unquoted) and the delete-side prefix and
  state root (kind-ocp prints `state cleared under <root>`
  unquoted; os errors carry paths verbatim) are refused unless
  single-line. `go_version` and `kind_ocp_version` are refused
  unless they are one token of `[A-Za-z0-9._~^+<>/=-]`:
  `go_version` reaches actions/setup-go through `with:` and
  setup-go logs the spec verbatim in its own step (`Setup go
  version spec …`, setup-go v7.1.0 src/main.ts) — output the
  action cannot sanitize — so a charset that cannot form either
  introducer is the defense; `kind_ocp_version` gets the same rule
  (go renders the module@version operand unquoted). CR/LF is
  subsumed by the charset. Refusals use fixed messages and never
  echo the value. The prefix and state_root checks the scope step
  always had stay there: they gate what that step publishes.
- Every tool byte bound for the runner log passes lib.sh's
  `ko_neutralize_log`, making both introducers inert whatever the
  diagnostics quote — including config-file CONTENT that
  kind-ocp's parse errors can embed, which no input rule reaches.
  Neither runner parser compares bytes (verified against
  actions/runner v2.338.2 source): the modern parser TrimStart()s
  with the parameterless .NET method, which strips the full
  char.IsWhiteSpace set (U+0085, U+00A0, U+1680, U+2000-U+200A,
  U+2028, U+2029, U+202F, U+205F, U+3000 beyond ASCII — sed's
  locale-dependent [[:space:]] misses U+0085 on macOS in every
  locale, the exact gap a review round found in the first
  line-leading-`::` defense), and both parsers search with the
  culture-sensitive overloads (`IndexOf`/`StartsWith` without a
  StringComparison), which skip ignorable characters such as the
  soft hyphen U+00AD — so `#<U+00AD>#[` can match `##[`. The two
  defenses are therefore classification-independent: every `#`
  becomes `\#` (after which every `#` is preceded by a
  significant backslash that no collation equates with `#`, so
  `##[` cannot align in comparison space whatever the culture
  ignores between the hashes — the same backslash-insertion idea
  as the runner's own OutputManager, applied to every `#` rather
  than the byte sequence), and every CR/LF-delimited line is
  prefixed `kind-ocp| ` (a bare CR becomes a line break first,
  .NET line semantics, so the prefix lands on exactly the
  runner's lines; the line then starts with a letter, the
  TrimStart is a no-op, and the trimmed line can never start with
  `::`). Stated residual: no collation equates another character
  with `#` or `\`, or treats the prefix's characters as
  ignorable. Tool exit statuses are preserved through the
  wrappers: `ko_run_tool` returns `PIPESTATUS[0]` for log-bound
  runs; `ko_capture_tool` keeps stdout raw and replays captured
  stderr sanitized for runs whose stdout is data (kind-ocp
  list/kubeconfig in the clusters step). Both are errexit-safe —
  a bare call under `set -e` fails the step with the tool's own
  status, a checked call (`||`, `if !`) sees the status and
  decides.
- The install steps pin `GOBIN` to `<RUNNER_TEMP>/kind-ocp-bin`
  and publish that same directory through GITHUB_PATH: an ambient
  `GOBIN` (the calling workflow's, or the runner's) must not
  decide where the binary lands or which one runs. The local gate
  plants an ambient GOBIN around every step and asserts it stays
  empty.
- `clusters` is composed by the action (`jq -c`) from
  `kind-ocp list` (the keys) and `kind-ocp kubeconfig <name>` (the
  paths), with `context` = `kind-<name>` — kind's naming invariant,
  asserted against live clusters by the self-test. Adding `--json`
  to the CLI is a non-goal; the action consumes list's first column
  only, which is its name field by construction.
- `clusters` is emitted after create succeeds and before verify
  runs: a failed verify still leaves it populated for debugging
  steps, and the step's failure is the contract either way.
- Ambient `KIND_OCP_*` is unset in every script that invokes
  kind-ocp: the action's contract is its inputs, not the runner's
  environment. `--config ''` is passed whenever no config input is
  given. `prefix` and `state_root` are always explicit flags (they
  win over any config file); `count` and `profile` are added only
  when the inputs are non-empty, so the config file or the built-in
  defaults govern them.
- No buildx setup step — a deliberate deviation from the roadmap
  sketch. GitHub-hosted ubuntu runners ship the buildx CLI plugin
  preinstalled, and plain `docker build` (which the webhook build,
  `Provisioner.BuildImage`, runs with `--provenance=false` and no
  `--load`) uses the default builder that writes into the daemon
  store. This repo's own integration CI builds the webhook image
  on ubuntu-latest with no buildx setup — the same environment the
  self-test runs in — so a setup step would add a third-party
  action for nothing. (A caller that switches the default builder
  to a docker-container-driver builder changes where `docker
  build` puts images; that is the caller's configuration, not
  something this action needs to manage.)
- Every `run:` script sets `euo pipefail` and quotes every
  expansion; tool exit codes propagate through the log wrappers,
  which return the tool's own status (the sabotage re-run in the
  local gate proves verify's non-zero exit fails the step, and a
  smoke probe proves a tool exiting 3 fails the create step with
  exit 3).
- Third-party actions are SHA-pinned with version comments —
  `actions/setup-go` v7.1.0 inside both composite actions and
  `actions/checkout` v7.0.1 in the self-test, the same commits
  ci.yaml pins; the local gate resolves every pin against
  api.github.com and requires one SHA per repo, so a typo'd or
  drifted pin fails gating locally. `setup-go` runs with
  `cache: false`: the caller need not be a Go project, and keying
  a cache on the caller's go.sum is pointless on an ephemeral
  runner.
- The self-test grants `contents: read`, checks out with
  `persist-credentials: false`, runs dispatch + nightly only (no
  `pull_request`, never `pull_request_target`), and sets an explicit
  timeout. Its assertions avoid two `set -e` traps: the
  credential-absence and leftover-container checks use explicit
  failing branches (`! grep` never fails a step under `set -e`),
  and the container check captures Docker's listing first so a
  Docker failure stays fatal, matching on the literal prefix plus
  `-` instead of a `[0-9]+` pattern basic grep cannot express. Its
  post-delete assertions run only when the delete step itself
  succeeded, so a failed delete is reported as itself, not as a
  confusing assertion failure.
- Local gating cannot prove Linux-runner behavior; the handoff's
  final step dispatches the self-test remotely and requires green.
