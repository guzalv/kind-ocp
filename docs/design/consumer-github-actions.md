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
  `pull_request_target`; the create-output assertion reads the JSON
  from the `clusters_file` path.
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
  `failure`, `spaced`, `lb`. Not used by CI.
- `.github/actions/{start,stop}-load-balancer/` — the opt-in
  LoadBalancer pair, one companion to create/delete per §7's
  roadmap entry:
  - `start-load-balancer` — validate the `clusters_file` input (a
    path to exactly one JSON document of the create output's
    shape, values free of
    control characters) → remove
    `node.kubernetes.io/exclude-from-external-load-balancers` from
    every node of every passed cluster → download
    cloud-provider-kind v0.12.0 with per-asset SHA256 verified
    against checksums recorded in the action (the release is
    mutable upstream) → refuse the launch when the daemon already
    carries a provider-labeled container and otherwise run it
    detached with its log appended to
    `<RUNNER_TEMP>/cloud-provider-kind/provider.log`, the cleanup
    scope (the inspected daemon's Docker server ID) and the launch
    (the executable's path) recorded beside the log BEFORE the
    provider starts.
  - `stop-load-balancer` — the `if: always()` half (composites
    cannot define `post:`): stop the provider the pair launched
    (SIGTERM, bounded wait, SIGKILL — a candidate process counts
    only when the kernel's own record of its executable is the
    recorded path, and every signal re-verifies that record
    immediately before it fires), emit the captured log through
    `ko_neutralize_log`, and remove the containers the launch's
    recorded cleanup scope authorizes (the provider's own kindccm-*
    envoy containers, only from the daemon whose Docker server ID
    the scope carries; a successful cleanup retires the evidence, a
    failed one keeps it for a retry, a mismatched or
    unidentifiable daemon deletes nothing and keeps it too).
    Ordered before delete; with the marker missing it is a no-op
    that touches nothing (the scope alone authorizes nothing:
    signaling needs the marker, removal needs the marker and the
    scope).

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
  debugging steps. The create action also writes the same JSON to a
  mode-0600 file under `RUNNER_TEMP` and emits its path as
  `clusters_file`.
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
- `kind_ocp_version` names a released kind-ocp tag, and declares no
  YAML default: composite-action input defaults are parse-time YAML
  and cannot read a file, so the default resolves at run time from
  the repository-root VERSION file bundled with the action (the
  ACTION_VERSION_FILE mapping, `${{ github.action_path }}`/../../../VERSION —
  the same non-input mapping discipline as ACTION_LIB). Unset and
  empty are indistinguishable on a runner, so both resolve the
  file; an explicit non-empty input overrides it verbatim. The file
  carries one release-tag token with at most one terminal LF — a
  missing, unreadable, blank, NUL-carrying, or multiline file is a
  fixed refusal in the validate step, before any tool or third-party
  action runs — and there is no
  fallback to the newest published release (install.sh already
  refuses an empty `--version` for exactly that reason). The
  byte-wise checks live in the shared resolver (lib.sh's
  ko_resolve_version), not the callers: command substitution drops
  embedded NUL bytes and strips every trailing LF, so the file is
  compared against itself (tr/cmp) and its line count read
  directly, the explicit input is held to the version-token and
  release-tag guards before the caller's substitution can strip a
  trailing LF (an override ending in a newline is refused exactly
  as the validate step always refused it), and the resolved value
  passes the same guards — so the validate and the install steps
  check what they consume. Both install paths use the resolved
  value to select the kind-ocp version that runs; check-pins reads
  the same file and holds it to the same one-token-one-terminal-LF
  rule, so the report
  line and the runtime default cannot drift apart. Leave the input
  unset in both actions and the pair stays aligned. A tagged
  tree's VERSION names its own tag, so `uses: …@vX.Y.Z` resolves
  its own binary; main HEAD's VERSION always names a published
  release — the release publishes before the bump lands on main
  (docs/maintenance.md, "Cutting a release") — so the nightly's
  default-resolved self-test never reaches for an unpublished tag.
  Failure mode: a release's own embedded image pins can be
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
  kind-ocp release plus the VERSION bump, never an action change.

## Decisions — the LoadBalancer pair

- The provider version and its per-asset SHA256s are repo data in
  the start action's install step, never inputs: the
  cloud-provider-kind release is mutable upstream (GitHub release
  API `immutable: false`), so a checksum fetched from the release
  would verify the release against itself. An overridable version
  without a checksum path would break the §3.2 never-trust-a-tag
  rule. A mismatch, a missing pin entry, or an unsupported
  platform is a hard error with a fixed message — no fallback
  (no `go install`, no mirror). This also keeps the pair free of
  third-party `uses:` and of a Go toolchain: kubectl, docker,
  curl, jq are preinstalled on hosted runners.
- `clusters_file` (the path output by create) is the pair's only
  input. The file carries exactly what label removal needs
  (kubeconfig paths and contexts), so the pair needs no kind-ocp
  install, no prefix, and no state root. Stop needs no inputs at all:
  every path it touches derives from `RUNNER_TEMP`, which is
  per-job. The path crosses through `with:` and each action step's
  `env:` mapping. Do not pass the compatibility `clusters` JSON
  output through either surface: GitHub runner banners may log
  those values before action validation. Start's first step reads
  the caller's file exactly once, into a private snapshot (one
  mktemp allocation, mode 600, under RUNNER_TEMP); the raw-byte
  credential scan, the jq validation, and the step's own kubectl
  drive all read the snapshot, so a file changing after the copy
  cannot supply kubeconfig or context values that never passed
  validation. Validation and unexclusion share that one step: the
  validation pass produces the entries the drive consumes — no
  second parse, no cross-step handoff — so nothing about the
  clusters ever crosses a runner-visible value, not even a path
  between the action's own steps. The step reads the
  snapshot directly with jq, so shell command substitution cannot
  alter literal NUL bytes. jq slurps the content and requires
  exactly one JSON document, a non-empty object of non-empty
  kubeconfig/context strings without control characters.
  Credential-looking content is refused by two layers: a silent
  raw-byte scan of the snapshot before jq parses anything, and a
  marker check over jq's reserialized object. Both are load-bearing
  — jq keeps only one value per duplicated key, so a marker hidden
  in a discarded duplicate is visible only to the raw scan, while a
  marker that appears only after JSON escape decoding is visible
  only to the reserialized check. The scan accepts only grep's
  no-match status: a match is the credential refusal, and any scan
  error fails closed with a fixed diagnostic — quiet mode suppresses
  matches, not errors. The consumer-side loop in
  docs/github-actions.md asserts the same one-document shape. The
  hosted self-test consumes the path the same way: its
  create-output assertion reads the file from disk, so the raw
  JSON never appears in its `env:` mapping, and the gate's
  runner-banner guard holds the resolved workflow to that.
- Stop signals and deletes only what start's own pre-launch
  records authorize, and start refuses to establish either record
  when it cannot do so safely. Start writes TWO records in its
  launch step, scope first and marker last: the launch marker (the
  installed executable's path) and the cleanup scope beside it
  (written after the launch step proved the daemon carries no
  container labeled `io.x-k8s.cloud-provider-kind.cluster` — it
  refuses the launch outright when one exists, because upstream's
  own shutdown sweep deletes every such container, whatever its
  value, so another lifecycle's labeled objects cannot be
  preserved through this pair — and after it captured that
  daemon's Docker server ID through `docker info --format
  '{{.ID}}'`, so the scope names the exact daemon the check ran
  against; a daemon whose ID cannot be read is a launch refusal,
  because the cleanup would be unauthorized). Both are written
  BEFORE the provider starts, so the evidence survives an
  interrupted start and a crashed provider alike; writing the
  scope first means an interrupted start may leave a scope without
  a marker (authorizing nothing) but never a marker without a
  scope. The two records carry two distinct authorities, and the
  stop steps honor the distinction: the signal step treats a
  missing or empty marker as "nothing of ours" — no process is
  signaled — while a marker alone still authorizes signaling (the
  launch is proven; the executable record is its own proof of
  which process is this pair's). The cleanup step requires BOTH
  records AND the same daemon: it re-reads the current daemon's
  server ID and compares it against the scope's; on a mismatch —
  or a lookup failure — it deletes nothing and keeps both records,
  so a stop against the right daemon can retry. Without the
  records no labeled container is removed — a pre-existing labeled
  container is somebody else's. After a successful cleanup both
  records are deleted (retiring the authority: a repeated stop, or
  a stop beside a container that appeared in the meantime, touches
  nothing); after a failed cleanup both remain, so a repeated stop
  retries. (Review round one's P1: stop once killed an unrelated
  process on Ubuntu 24.04 because both executables share the
  truncated Linux comm, and requested removal of a mocked
  pre-existing labeled container, with no start state at all.
  Review round two's P1: a marker alone still authorized removal —
  a fixture provider that never contacted Docker got a
  pre-existing labeled container `docker rm -f`d — and the marker
  persisted after success, so a repeat stop removed a container
  created after the first stop. Review round three's P1: the
  scope's payload was a constant label, so the record proved
  nothing about WHICH daemon had been inspected — a launch against
  a mock daemon A and a stop pointed at a mock daemon B got B's
  pre-existing labeled container `docker rm -f`d and the records
  retired, exit 0; reproduced against the landed code with the
  review's exact two-daemon fixture before the fix.)
- With the marker present, ownership is proven per candidate
  through the kernel's own record of the executable, not from a
  name and not from the flattened command line:
  `pgrep -x 'cloud-provider-(k|kind)?'` finds candidates — the
  pattern matches the provider's process name on both runner
  platforms (Linux's kernel comm holds at most 15 characters, so
  the 19-character executable name survives only as its prefix
  "cloud-provider-", while macOS keeps the full basename
  "cloud-provider-kind"; the pattern's optional tail makes its
  minimum match the 15-char comm, so one pattern covers both) —
  and a candidate counts only when that record is exactly the
  recorded path: Linux resolves `/proc/<pid>/exe` (appending
  " (deleted)" once the binary was unlinked — stripped, so a
  replaced-binary start still owns its process), and macOS
  `ps -p <pid> -ww -o comm=` reports the path as exec'd, spaces
  included. An `args=` compare cannot do this: ps flattens the
  executable and its arguments into one line, so a space inside an
  executable path is indistinguishable from an argument boundary —
  review round two's fixture (an executable at
  `<dir>/cloud-provider-kind isolated/cloud-provider-kind` beside
  a recorded `<dir>/cloud-provider-kind`) matched the old prefix
  compare and was SIGTERMed on macOS and Ubuntu 24.04 alike. The
  recorded path is also compared in canonical form (symlinks
  resolved via `pwd -P`), because `/proc/<pid>/exe` resolves them
  and RUNNER_TEMP may carry one. On macOS the compare is
  argv[0]-derived (`comm=` follows a forged `exec -a`), which is
  outside the threat model: everything under RUNNER_TEMP is
  job-private, so a spoof requires code execution on the runner
  itself, and the defect both review rounds found was accidental
  collision, not impersonation; Linux's `/proc/<pid>/exe` is
  kernel truth. A candidate whose executable cannot be read —
  another user's process — is simply not owned, so a stale marker
  cannot reach an innocent process; a recycled PID cannot
  impersonate the launch either. Every signal goes through one
  helper that re-scans and re-verifies the kernel record
  immediately before each `kill`: the wait loops after
  SIGTERM/SIGKILL rescan once per second, so a pid list captured
  before a loop's final sleep is stale by the time the loop exits
  — a provider that exits during that sleep can have its pid
  reused by an unrelated process, and signaling the stale list
  would hit the reuse (review round three's P2: the force loop
  used exactly that pre-sleep list). A same-named foreign process
  appearing mid-wait is neither awaited nor forced, and the gate
  asserts the stop action holds exactly one kill call site, so a
  future edit cannot quietly re-add a stale-list signal path.
  `pgrep -x` compares process names only, so a script's
  own `bash -c` text (which names the binary) can never match
  itself, which a `pgrep -f` pattern would. This keeps the
  one-provider-per-job refusal — start's own check, fired in its
  first step ahead of any mutation and again at the launch —
  separate from stop's permission to stop. No PID file exists:
  nothing at runtime reads one.
- The provider runs with `--gateway-channel disabled`: the feature
  this pair serves is LoadBalancer Services, and the default
  channel would install Gateway API CRDs into every cluster the
  provider watches — a mutation the consumer did not request. On
  darwin only, the provider runs with `--enable-lb-port-mapping`:
  upstream's auto-detection selects tunnel mode there, which
  hard-errors without root (`sudo` is not available to GitHub
  jobs), and port-mapping mode is the rootless path. Hosted linux
  runners keep upstream's default mode, where the kind network is
  directly routable from the runner.
- Start unsets `KIND_EXPERIMENTAL_PROVIDER`,
  `KIND_EXPERIMENTAL_DOCKER_NETWORK`, and
  `CLOUD_PROVIDER_KIND_REGISTRY_URL` before launching: the
  provider honors all three (a podman override, a foreign Docker
  network, a mirror registry for its envoy image), and the action's
  contract is its inputs, not the runner's ambient environment.
  The gate plants all three around the launch step to prove it.
- The exclusion-label removal is idempotent and pre-selected: the
  step queries nodes labeled
  `node.kubernetes.io/exclude-from-external-load-balancers` and
  removes the label from exactly those, so the default single-node
  shape (where kind itself already removed it — kind#3506/#3507)
  runs zero label calls, and worker-bearing shapes (where kubeadm's
  label survives) get their control-plane nodes back as load
  balancer backends.
- Stop's container removal is scoped by the pair's own records, not
  by the label alone: the label `io.x-k8s.cloud-provider-kind.cluster`
  (which only the provider's kindccm-* envoy containers carry —
  upstream applies it in one place, createLoadBalancer) selects the
  candidates, but removal runs only when the launch marker AND the
  cleanup scope both exist AND the daemon stop sees is the one the
  scope names — the launch step wrote the scope (the daemon's
  Docker server ID) only after it verified that daemon carried no
  labeled container (refusing the launch otherwise), so the
  identity comparison binds removal to the exact daemon the
  launch-time check ran against; a `DOCKER_HOST` change between
  start and stop cannot redirect it. The provider removes its own
  containers on a graceful SIGTERM (verified: the provider traps
  SIGTERM, cancels its context, and deletes its kindccm-* containers
  within seconds); stop's own removal pass guarantees the end state
  after a SIGKILLed or crashed provider, then retires both records
  on success so the authority is single-shot. A daemon mismatch or
  lookup failure at stop time is a refusal, not a no-op: nothing is
  deleted, both records stay for a retry against the right daemon,
  and the step fails — the cleanup this action owes did not
  happen. Docker failures in stop are machinery failures and fail
  the action; "nothing to stop" is a no-op success, the same
  contract delete has for absent clusters.
- The provider is an untrusted output source like kind-ocp: its
  stdout/stderr append to a deterministic log under `RUNNER_TEMP`,
  which only stop reads, and only through `ko_neutralize_log`.
  Start polls the launched provider's liveness for five seconds
  and fails the step if it died (the log stays for stop to emit).
- The pair is location-independent by construction — nothing in it
  names its own location — so the authorized placement was a pure
  copy with no content edit. The gate holds the invariants — the
  runner-banner guard included — over the operative files and dies
  on any entry at a staging path naming both paths, so a staging
  copy can never silently shadow the operative tree.

## Empirical findings — cloud-provider-kind v0.12.0 (2026-12-17)

- Runs rootless on darwin in port-mapping mode
  (`--enable-lb-port-mapping`): no sudo anywhere in the local
  gate's lifecycle (Docker Desktop, darwin/arm64). The tunnel mode
  upstream's docs prescribe sudo for is auto-selected on darwin
  WITHOUT the flag, and hard-errors — the flag is what makes the
  rootless path deterministic.
- A Service of type LoadBalancer gets its non-pending EXTERNAL-IP
  (the envoy container's address on the `kind` Docker network)
  within seconds, with no endpoints behind the Service — the
  provider creates the envoy container on Service sync.
- The provider discovers clusters and drives everything through
  the `docker` CLI, so it honors the gate's pinned `DOCKER_HOST`
  (verified against Docker Desktop's socket).
- `docker info --format '{{.ID}}'` reports a per-daemon server ID
  (a UUID on Docker Desktop) that stop can compare against the
  scope record: stable for a running daemon, different for a
  different daemon, and an unreadable one is a lookup failure —
  the three outcomes the cleanup step distinguishes. Probed with
  two mock daemons plus the real one: a launch against mock A
  records A's ID; a stop against mock B refuses before any
  listing; a stop against A completes and retires the records.
- On SIGTERM the provider exits within ~2s and deletes every
  container carrying `io.x-k8s.cloud-provider-kind.cluster` — not
  only its own kindccm-* containers: verified against the v0.12.0
  source, `Controller.Run` defers `Controller.cleanup()`, whose
  final pass lists by the BARE label key
  (`container.ListByLabel(constants.NodeCCMLabelKey)`, a docker
  presence filter matching any value) and `docker rm -f`s every
  match; the per-cluster cancelFn above it is value-scoped, the
  final sweep is not. Two consequences the pair's design carries:
  a labeled container that predates the launch cannot survive the
  pair's lifecycle (the start action refuses that setup before
  launching — the review's "refuse that setup" conditional), and
  on SIGKILL the containers remain for stop's own scoped removal
  (verified: the SIGKILLed-provider gate leg).
- Executable identity, per platform (probed on darwin/arm64 and in
  ubuntu:24.04): macOS `ps -p <pid> -ww -o comm=` reports the full
  path as exec'd — spaces included, no trailing padding, unchanged
  after the binary is unlinked, and unresolved through symlinked
  directories (an as-exec'd string, so the recorded path compares
  raw); it follows a forged `exec -a` argv[0]. Linux
  `/proc/<pid>/exe` is kernel truth: the fully resolved path, with
  " (deleted)" appended once the binary is unlinked (a RENAME
  instead moves the link to the new path), and unreadable for
  another user's process — which stop maps to "not owned". The old
  `ps -o args=` first-word/prefix compare signaled the
  spaced-collision fixture on BOTH platforms (reproduced: the
  review's exact probe); the kernel-record compare isolates the
  recorded executable on both.
- The provider's process name is platform-shaped: macOS's pgrep
  matches the full basename (`cloud-provider-kind`), while Linux's
  kernel comm truncates the 19-character name to
  `cloud-provider-` (15 characters, TASK_COMM_LEN) — a full-name
  pattern matches nothing on Linux, and procps 4.0.4 warns that it
  cannot (3.3.17 fails the same literal silently, rc=1, empty
  stderr). The landed pattern `cloud-provider-(k|kind)?` (optional
  tail — its minimum match is the 15-char comm) matches the Linux
  comm on procps 3.3.17 and 4.0.4 with empty stderr (stop runs
  pgrep without redirecting stderr) and the macOS basename; the
  gate probes the Linux half in an ubuntu:24.04 container because
  its host-side checks all run on macOS.
- A process's executable identity is available on both platforms
  without parsing argv: Linux `/proc/<pid>/exe` readlink and macOS
  `ps -p <pid> -ww -o comm=` both report the path, so the
  ownership check is one mechanism on both. Verified with three
  executables planted in an ubuntu:24.04 container — the recorded
  path, an unrelated same-named one, and the spaced path-collision
  fixture (all reading comm `cloud-provider-`, pgrep -x finding
  all three): the kernel-record compare isolates exactly the
  recorded one, while the old `ps -o args=` first-word/prefix
  compare — which review round two showed signals a process whose
  executable path merely begins with the recorded one — matched
  the collider too (the gate asserts both directions so the
  fixture keeps proving the defect it exists for).
- jq without `-s` applies its filter to every JSON document in the
  input, and `-e` reports only the LAST output's truth — so
  `{"bad": 1}{"good": …}` on one line passed the first landing's
  validation (reproduced: exit 0) while the unexclude step's
  `to_entries` then selected pairs from both documents. The fixed
  filter slurps and requires `length == 1`, the same shape the
  docs example's consumer loop asserts. Separately, JSON escapes
  decode a single-line input into values with embedded CR/LF/NUL
  (jq's `test("[[:cntrl:]]")` sees all of them, NUL included), and
  a decoded newline-only value becomes an empty shell argument
  after command substitution — kubectl would fall back to its
  default kubeconfig or context.

## Constraints

- `.github/` is authorized-session-only for the automated sessions
  that develop this repo. A file staged outside `.github/` for
  those sessions must be location-independent by construction —
  nothing in it names its own location — so the authorized
  placement is a pure move or copy with no content edit: `git mv`
  for the pair, a copy over the operative file plus staging
  removal for the create action and the self-test workflow, both
  in one placement commit.

## Procedures

- Bumping the pair: edit the repository-root VERSION file (the
  single source the actions resolve; move `go_version`'s default in
  both `action.yml` files only when the pinned release's go.mod
  minimum moved), run `tools/local-gate.sh all`, then dispatch the
  self-test remotely and require green — local gating cannot prove
  Linux-runner behavior. The release-round ordering that keeps main
  HEAD's VERSION naming a published release is in docs/maintenance.md
  ("Cutting a release").
- Bumping the LoadBalancer pair's provider: re-record the version
  and all four per-asset SHA256s in the start action's install
  step. Details in docs/maintenance.md ("consumer actions").

## Open items

- The v0.4.2 release's machine-config pin died upstream. Closed
  2026-12-17: the nightly pins-stale run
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
- The hosted LoadBalancer proof (LB traffic from the runner, cross-cluster traffic) was
  wishlist item 3's remaining half: the local gate proved the darwin rootless
  lifecycle only, and the self-test did not exercise the pair. Closed
  2026-12-18 (round run_00mxsqf79l, draft PR #37): the placed self-test
  exercises the pair nightly — runner→LB and cross-cluster pod→LB traffic
  legs with hard asserts, hosted run 50267079322 green
  (docs/agent-worklog/consumer-github-actions.md, 2026-12-18 entry). The
  darwin divergence is recorded there too: the runner leg asserts the
  hosted default-mode shape (the assigned address directly), while the
  darwin port-mapping mode publishes the port and the macOS host cannot
  reach the assigned address.
- The provider's binary-checksum pin is not covered by
  `make check-pins` (which tracks image digests). A
  pin-resolvability monitor for release-binary checksums is a
  possible follow-up to wishlist item 1's machinery.
