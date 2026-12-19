#!/usr/bin/env bash
# local-gate.sh — gates the consumer actions by running their own
# `run:` scripts, called by name, with test values supplied
# explicitly, against the local Docker daemon. NOT part of CI: the
# remote self-test (self-test.yaml, moved to
# .github/workflows/action-self-test.yaml by MOVE.md) is the
# operative Linux-runner proof; this gate covers what a macOS +
# Docker Desktop machine can prove (docs/PLAN.md §8).
#
# Design: the gate is NOT a runner emulator. It never resolves a
# ${{ }} expression and never builds a runner context. It records,
# for every run step of both actions, the EXACT wiring it expects
# that step to declare — id, shell, and the whole env mapping,
# verbatim — and asserts each action.yml carries exactly that
# wiring before anything runs (a purely static check: it fails with
# empty default inputs and nothing supplied). It then runs each
# named step's own script with test values supplied explicitly for
# exactly those env keys. Step-to-step data flow — the scope step's
# outputs feeding the later steps — is read from the scope step's
# own GITHUB_OUTPUT file and passed on explicitly, which is what
# the asserted `${{ steps.scope.outputs.* }}` env wiring delivers
# on a real runner. Steps that source the shared lib get ACTION_LIB
# supplied the same way — the operative lib.sh, the gate-side
# equivalent of the asserted `${{ github.action_path }}/../lib.sh`
# mapping, still never a resolved expression. Inputs a scenario
# does not pin fall back to the action.yml's declared default,
# read straight from the YAML — except kind_ocp_version, which
# declares none: the empty value a runner feeds an unset input is
# supplied as-is, and the action's own scripts resolve the bundled
# VERSION file (GATE_ACTION_VERSION_FILE below overrides it per
# scenario).
#
# Run steps carrying `if:`, `continue-on-error:`, or
# `working-directory:` are refused outright: the gate executes
# every step unconditionally in its own scratch directory and takes
# every failure, so a condition, override, or working directory it
# would silently ignore must fail statically instead.
#
# From the runner interface it takes only: per-step GITHUB_OUTPUT
# files, one cumulative GITHUB_PATH per action run, GITHUB_RUN_ID /
# RUNNER_TEMP. The `uses:` steps are skipped (Go is provided by the
# harness instead of actions/setup-go). Ambient KIND_OCP_* and GOBIN
# values are planted around every step: the scripts must neutralize
# the first and override the second. GATE_PATH_PREPEND (a
# gate-internal variable, never exported into a step's env) places
# scenario shims — a failing mktemp, a marker-emitting kind-ocp —
# ahead of a step's PATH, which is how the allocator-failure and
# sanitizer probes stay deterministic.
#
# The step arrays (CREATE_RUN_STEPS / DELETE_RUN_STEPS /
# START_RUN_STEPS / STOP_RUN_STEPS) are the single source of the
# gate's call sequence: the yaml scenario asserts each array equals
# the action.yml's declared run steps, and the drivers iterate the
# arrays, so a step the action declares is either missing from its
# array (yaml fails) or has no driver branch (the run dies) — it
# cannot silently never run.
#
# Scenarios (argument; `all` runs them in order):
#   yaml    A: the action YAML parses; the shared lib parses;
#             remote pins resolve on GitHub; injection, pin-shape,
#             and step-sequence invariants hold — over the four
#             actions and the self-test explicitly, by name
#   smoke   A: exact per-step wiring (id, shell, env mapping, no
#             conditions or overrides) and the action outputs
#             mapping; supplied and default inputs behave; the
#             default prefix is unique per invocation under one
#             run id, each allocation drawn AND reserved by one
#             mktemp -d call whose hex-encoded template suffix is
#             the published 16-hex component; a failing allocator
#             (mktemp PATH-shimmed, so the failure is scripted,
#             not awaited) fails with a fixed message and
#             publishes nothing; the Emit step's clusters-file
#             allocation fails the same fixed-message way with
#             mktemp's own stderr discarded; a CR/LF state_root, a
#             multiline prefix, a multiline config path, a
#             multiline or marker-carrying kind-ocp/go version,
#             and a multiline delete-side prefix or state_root are
#             refused without the raw value reaching the log; an
#             empty kind_ocp_version resolves the bundled VERSION
#             file — a missing, blank, multiline, NUL-carrying, or
#             extra-line file, and an explicit override ending in
#             LF, are fixed refusals in the validate step with the
#             file's bytes never reaching the log, and a fixture
#             VERSION drives both install branches end to end (go's
#             module@tag operand, install.sh's --version through
#             the checksum-verified fixture release); tool
#             diagnostics stay inert on both log boundaries —
#             harmless-marker probes against the real lib and
#             through the real create step, carrying the Unicode
#             whitespace the runner's TrimStart strips and sed's
#             POSIX classes miss plus the culture-ignorable legacy
#             shapes, compare byte-exact (cmp) against a
#             hand-authored expected log, a fixture that shares no
#             machinery with the sanitizer, with tool exit
#             statuses preserved; delete enforces its required
#             prefix
#   e2e     B+D: a default-input create of 2 full-profile clusters
#             through the create action's own scripts, the output
#             contract, verify-failure propagation, delete, clean
#   failure C: a create killed mid-run (its own process group only)
#             still exposed prefix/state_root; the v0.4.4 delete
#             contract refuses the half-created prefix (no state
#             record, so no ownership proof: the refusal names the
#             prefix, deletes nothing, offers the scoped --recover
#             command), and the documented --recover path cleans it
#   verifykill C2: a create killed mid-verify (its own process
#             group only) still exposed prefix/state_root and the
#             clusters output; the self-sufficient always() delete
#             proves ownership of the written records and cleans
#             the prefix (complements failure C: records bound vs
#             unproven candidates)
#   spaced  D: a state root containing a space keeps the clusters
#             JSON valid and usable
#   lb      E: the opt-in LoadBalancer pair. Static wiring of both
#             staged actions; the runner-banner guard pinned by
#             fixtures in every expression form and applied to the
#             docs and the post-placement self-test workflow;
#             clusters_file
#             path/content refusals (empty, multiline, malformed,
#             wrong shape, credential-looking in raw bytes AND in
#             decoded values — a duplicate key jq would discard
#             cannot hide it —, two same-line JSON documents,
#             decoded control characters in the values) never echo
#             the raw value;
#             the first step reads the caller's file once, into a
#             private snapshot (mktemp under RUNNER_TEMP, mode
#             600), and validates and un-excludes from that
#             snapshot only: a cat stand-in rewrites the caller's
#             file right after the copy, and the recorded kubectl
#             argv is byte-exact the validated call — the changed
#             entries reach neither kubectl nor the log; a failing
#             credential
#             scan (grep PATH-shimmed to exit 2 after dumping the
#             scanned bytes to stderr) fails closed with the fixed
#             message and no scan byte reaches the log; a failing
#             snapshot allocation (mktemp PATH-shimmed) fails the
#             same fixed-message way and publishes nothing;
#             kubectl diagnostics stay inert through the real
#             first step (marker probe, byte-exact); a tampered
#             download (curl PATH-shimmed) and an unsupported
#             platform (uname PATH-shimmed) fail with fixed
#             messages and start nothing; the pgrep pattern and the
#             ownership verification (the kernel's own record of
#             the executable: /proc/<pid>/exe, " (deleted)"
#             stripped) are probed in an ubuntu:24.04 container
#             with THREE executables planted — the recorded path,
#             an unrelated same-named one, and the spaced
#             path-collision the review's P1 named (the old ps
#             args= prefix compare is asserted to own the collider
#             too, proving the fixture) — the hosted-runner image,
#             where all share the truncated comm; then the
#             lifecycle on one minimal cluster: create → start
#             (with the exclusion label re-added gate-side so the
#             removal runs for real; scope + marker recorded, the
#             scope naming the inspected daemon's Docker server ID)
#             → a LoadBalancer Service gains a
#             non-pending EXTERNAL-IP and a kindccm-* container →
#             stop → no provider process, no kindccm-* container,
#             the captured log emitted sanitized, the evidence
#             retired → a live planted provider makes the FULL
#             start action refuse at its first step BEFORE any
#             mutation (label intact, nothing installed, the plant
#             untouched) and the launch step refuse again at its
#             own gate → the macOS path-prefix collision leg
#             (only the executable at the recorded path is
#             signaled; the collider survives) →
#             partial-failure legs on the same cluster: a provider
#             SIGKILLed with its containers left behind, then two
#             daemon-binding refusals before the real cleanup (a
#             stop run whose docker answers to a different daemon
#             removes nothing, keeps its records, and fails — the
#             identity lookup its only docker call; an
#             unidentifiable daemon likewise), then the real stop
#             (cleans the containers and retires its evidence), a
#             repeated stop beside a planted labeled container
#             (retired authority removes nothing), a full start
#             beside that labeled container (the launch-step
#             refusal: upstream's shutdown sweep cannot preserve
#             foreign labeled objects), and a provider that dies at
#             once (the launch step fails after recording both
#             records; stop still succeeds, nothing signaled, the
#             log emitted sanitized, evidence retired) →
#             stop-without-start beside a live unrelated same-comm
#             process and a pre-existing labeled container (both
#             untouched), then the same plants beside a
#             hand-written marker without the scope record (nothing
#             signaled, nothing removed, the marker unconsumed),
#             and beside a scope record without the marker (the
#             interrupted-between-writes shape: nothing signaled,
#             nothing removed, the record untouched) → delete,
#             clean
#
# Needs on PATH: bash, go, docker, jq, yq (mikefarah), kubectl,
# pgrep, ps, and curl (pin resolution only). The lb scenario additionally
# needs network for the provider download and its Envoy image pull, and
# the machine must not already run a cloud-provider-kind: start refuses
# a second provider. Each run gets a
# fresh mktemp -d scratch root and a unique run id (so the derived
# ko-<run id>-<random> prefixes never collide with another run's
# or invocation's scope); the root is removed on success and kept
# for inspection on failure.

set -euo pipefail

REPO="$(cd "$(dirname "$0")/.." && pwd)"

# The operative action tree: create, delete, the LoadBalancer pair,
# and the shared lib live here, and nothing remains under a
# repo-root action/ directory or under tools/ci/action-staging — a
# leftover at either must not flip the gate onto a layout GitHub no
# longer runs. The self-test workflow is operative beside it.
OPERATIVE_ACTIONS="$REPO/.github/actions"
SELF_TEST_YML="$REPO/.github/workflows/action-self-test.yaml"
SELF_TEST_STAGED_YML="$REPO/tools/ci/action-self-test-staging.yaml"
STAGED_ACTIONS="$REPO/tools/ci/action-staging"
CREATE_YML="$OPERATIVE_ACTIONS/create/action.yml"
DELETE_YML="$OPERATIVE_ACTIONS/delete/action.yml"
START_YML="$OPERATIVE_ACTIONS/start-load-balancer/action.yml"
STOP_YML="$OPERATIVE_ACTIONS/stop-load-balancer/action.yml"

die() {
  echo "FAIL: $*" >&2
  echo "gate root kept for inspection: $GATE_ROOT" >&2
  exit 1
}
pass() { echo "PASS: $*"; }

# Fresh scratch space, always self-created (never a caller-selected
# root) and removed only by this run's success path; unique run id
# per gate run.
GATE_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/kind-ocp-gate.XXXXXXXX")"
mkdir -p "$GATE_ROOT/ambient-gobin"
RUN_ID="$$${RANDOM}"

# Fail fast, before any scenario runs: a staging entry beside the
# placed files would make the gate check a tree GitHub no longer
# runs. -L beside -e so a dangling symlink (which -e misses) refuses
# too.
if [ -e "$STAGED_ACTIONS" ] || [ -L "$STAGED_ACTIONS" ]; then
  die "an entry exists at the staging path $STAGED_ACTIONS — the placement (tools/ci/action-staging/STAGING.md) removed that path, and an entry there must never shadow the operative tree $OPERATIVE_ACTIONS"
fi
pass "no action-staging entry shadows the operative action tree"
if [ -e "$SELF_TEST_STAGED_YML" ] || [ -L "$SELF_TEST_STAGED_YML" ]; then
  die "an entry exists at the staging path $SELF_TEST_STAGED_YML — the placement removed that path, and an entry there must never shadow the placed workflow $SELF_TEST_YML"
fi
pass "no self-test staging copy shadows the placed workflow"
# The PATH every step starts from: the tools the steps themselves
# need, and deliberately NOT $(go env GOPATH)/bin — an install
# step's GITHUB_PATH write is the only thing that puts kind-ocp on
# it, which is exactly what the runner does. GATE_PATH_PREPEND
# (scenario shims; see the header) is unset except where a probe
# sets it.
GATE_PATH_BASE="/usr/bin:/bin:/usr/sbin:/sbin"
GATE_PATH_PREPEND=""
# GATE_ACTION_VERSION_FILE: a scenario's override of the VERSION
# file the steps' default resolution reads (a fixture carrying a
# different tag, or a missing path for the refusal probe); unset
# means the live tree's repo-root file, what the runner-resolved
# ACTION_VERSION_FILE mapping delivers.
GATE_ACTION_VERSION_FILE=""
for t in go docker jq yq kubectl curl pgrep ps; do
  command -v "$t" >/dev/null 2>&1 || die "required tool not on PATH: $t"
  GATE_PATH_BASE="$(dirname "$(command -v "$t")"):$GATE_PATH_BASE"
done

# DOCKER_HOST is pinned per docs/PLAN.md §5.1 when unset and the
# Docker Desktop socket exists.
export DOCKER_HOST="${DOCKER_HOST:-}"
if [ -z "$DOCKER_HOST" ] && [ -S "$HOME/.docker/run/docker.sock" ]; then
  export DOCKER_HOST="unix://$HOME/.docker/run/docker.sock"
fi

# The only expression forms the gate's recorded expectations carry
# (checked against the declared inputs, step ids, and the staged
# lib — never resolved).
P_INPUTS='${{ inputs.'
P_STEPS='${{ steps.'
P_ACTION_PATH='${{ github.action_path }}'
P_END=' }}'

# The provider process-name pattern every `pgrep -x` call of the
# LoadBalancer pair must carry verbatim: the gate asserts it against
# both action.yml files and runs its own provider checks with it, so
# the actions and the gate cannot drift apart. Linux's kernel comm
# holds at most 15 characters, so the provider's 19-character
# executable name survives only as its prefix ("cloud-provider-"),
# while macOS's process name keeps the full basename
# ("cloud-provider-kind"); the optional tail makes the regex's
# minimum match the 15-char comm, so one pattern covers both.
PROVIDER_PATTERN='cloud-provider-(k|kind)?'

# The GITHUB_RUN_ID of the current action run.
CURRENT_RUN_ID="$RUN_ID"

# gate_owned_provider_pid EXE — the pid of the provider process
# whose kernel-recorded executable is exactly EXE ('' when none),
# mirroring the stop action's ownership check as it runs on this
# macOS host: pgrep finds candidates by name, and ps -ww -o comm=
# reports the path as exec'd, spaces included (the Linux
# /proc/<pid>/exe half of the check is proven in-container by the
# lb scenario's probe). The canonical form covers a symlinked work
# dir. The gate runs its own provider probes through this helper so
# the actions and the gate cannot drift apart.
gate_owned_provider_pid() {
  local pid exe real d
  real=""
  if [ -e "$1" ]; then
    d="$(cd "$(dirname "$1")" 2>/dev/null && pwd -P)" || d=""
    if [ -n "$d" ]; then real="$d/$(basename "$1")"; fi
  fi
  for pid in $(pgrep -x "$PROVIDER_PATTERN" || true); do
    # Identity by the kernel's own record, the stop action's contract:
    # Linux comm truncates at 15 chars (never the full path), so
    # /proc/<pid>/exe is the only reliable compare there; ps -ww -o
    # comm= reports the exec'd path on macOS.
    exe=""
    if [ -r "/proc/$pid/exe" ]; then
      exe="$(readlink "/proc/$pid/exe" 2>/dev/null || true)"
      exe="${exe% (deleted)}"
    else
      exe="$(ps -p "$pid" -ww -o comm= 2>/dev/null || true)"
    fi
    if [ "$exe" = "$1" ] || { [ -n "$real" ] && [ "$exe" = "$real" ]; }; then
      printf '%s\n' "$pid"; return 0
    fi
  done
  return 1
}

# wait_plant PID LOG LABEL — bounded condition wait for a planted
# provider: poll until the pid is alive AND the provider pattern
# discovers THAT PID, dying as soon as the plant dies or at the
# deadline with the plant's log. The pid itself must match: the
# collision leg plants two same-comm processes, and a pattern-only
# check returns on the first one — stop could then run before the
# collider is discoverable and pass without exercising the
# isolation. Replaces the fixed sleep-2 fixture waits: the probe
# starts the moment the plant is discoverable, and a plant that
# never execs its real comm fails fast instead of passing a
# one-shot check that ran before the exec.
wait_plant() {
  local pid="$1" log="$2" label="$3" waited=0
  while :; do
    kill -0 "$pid" 2>/dev/null \
      || die "$label died before the probe (log: $log)"
    pgrep -x "$PROVIDER_PATTERN" | grep -qx -- "$pid" && return 0
    sleep 1
    waited=$((waited + 1))
    [ "$waited" -ge 30 ] \
      && die "$label never became discoverable by the provider pattern — the probe cannot work (log: $log)"
  done
}

# The gate's step sequences: every run step of each action, by
# name, in order — the single source of the call sequence. The
# yaml scenario asserts each array equals the action.yml's run
# steps; the drivers iterate the arrays.
CREATE_RUN_STEPS=(
  "Validate the inputs"
  "Resolve the scope"
  "Install kind-ocp"
  "Create the clusters"
  "Emit the clusters output"
  "Verify the clusters"
)
DELETE_RUN_STEPS=(
  "Validate the inputs"
  "Install kind-ocp"
  "Delete the clusters"
)
START_RUN_STEPS=(
  "Validate the inputs and unexclude the cluster nodes"
  "Install the cloud provider"
  "Start the cloud provider"
)
STOP_RUN_STEPS=(
  "Stop the cloud provider"
  "Clean up the load balancer containers"
)

# ------------------------------------------------- recorded expectations

# expected_step_id ACTION STEP — the id the named run step must
# declare ('': none). The later steps' env and the create action's
# outputs reference steps.scope / steps.clusters, so the ids are
# part of the wiring the gate asserts.
expected_step_id() {
  case "$1/$2" in
    create/"Resolve the scope") echo "scope" ;;
    create/"Emit the clusters output") echo "clusters" ;;
    *) echo "" ;;
  esac
}

# expected_step_env ACTION STEP — the exact env mapping the named
# run step must declare: one KEY=VALUE line per entry, the VALUE
# verbatim from the action.yml. The gate asserts the actions carry
# exactly this wiring and supplies test values for exactly these
# keys; no expression is ever resolved. ACTION_LIB and
# ACTION_INSTALLER are the non-input mappings: the runner-resolved
# paths of the shared lib beside the action directories and of the
# repository's root install.sh, carried as environment values like
# every input.
expected_step_env() {
  case "$1/$2" in
    create/"Validate the inputs")
      printf '%s\n' \
        'INPUT_CONFIG=${{ inputs.config }}' \
        'INPUT_KIND_OCP_VERSION=${{ inputs.kind_ocp_version }}' \
        'INPUT_GO_VERSION=${{ inputs.go_version }}' \
        'INPUT_USE_RELEASE_BINARY=${{ inputs.use_release_binary }}' \
        'ACTION_LIB=${{ github.action_path }}/../lib.sh' \
        'ACTION_VERSION_FILE=${{ github.action_path }}/../../../VERSION'
      ;;
    create/"Resolve the scope")
      printf '%s\n' \
        'INPUT_PREFIX=${{ inputs.prefix }}' \
        'INPUT_STATE_ROOT=${{ inputs.state_root }}'
      ;;
    create/"Install kind-ocp" | delete/"Install kind-ocp")
      printf '%s\n' \
        'INPUT_KIND_OCP_VERSION=${{ inputs.kind_ocp_version }}' \
        'INPUT_USE_RELEASE_BINARY=${{ inputs.use_release_binary }}' \
        'ACTION_LIB=${{ github.action_path }}/../lib.sh' \
        'ACTION_VERSION_FILE=${{ github.action_path }}/../../../VERSION' \
        'ACTION_INSTALLER=${{ github.action_path }}/../../../install.sh'
      ;;
    create/"Create the clusters")
      printf '%s\n' \
        'INPUT_COUNT=${{ inputs.count }}' \
        'INPUT_PROFILE=${{ inputs.profile }}' \
        'INPUT_CONFIG=${{ inputs.config }}' \
        'KIND_OCP_ACTION_PREFIX=${{ steps.scope.outputs.prefix }}' \
        'KIND_OCP_ACTION_STATE_ROOT=${{ steps.scope.outputs.state_root }}' \
        'ACTION_LIB=${{ github.action_path }}/../lib.sh'
      ;;
    create/"Emit the clusters output" | create/"Verify the clusters")
      printf '%s\n' \
        'INPUT_CONFIG=${{ inputs.config }}' \
        'KIND_OCP_ACTION_PREFIX=${{ steps.scope.outputs.prefix }}' \
        'KIND_OCP_ACTION_STATE_ROOT=${{ steps.scope.outputs.state_root }}' \
        'ACTION_LIB=${{ github.action_path }}/../lib.sh'
      ;;
    start-load-balancer/"Validate the inputs and unexclude the cluster nodes")
      printf '%s\n' \
        'INPUT_CLUSTERS_FILE=${{ inputs.clusters_file }}' \
        'ACTION_LIB=${{ github.action_path }}/../lib.sh'
      ;;
    start-load-balancer/"Install the cloud provider" | \
    start-load-balancer/"Start the cloud provider" | \
    stop-load-balancer/"Stop the cloud provider" | \
    stop-load-balancer/"Clean up the load balancer containers")
      printf '%s\n' \
        'ACTION_LIB=${{ github.action_path }}/../lib.sh'
      ;;
    delete/"Validate the inputs")
      printf '%s\n' \
        'INPUT_PREFIX=${{ inputs.prefix }}' \
        'INPUT_STATE_ROOT=${{ inputs.state_root }}' \
        'INPUT_KIND_OCP_VERSION=${{ inputs.kind_ocp_version }}' \
        'INPUT_GO_VERSION=${{ inputs.go_version }}' \
        'INPUT_USE_RELEASE_BINARY=${{ inputs.use_release_binary }}' \
        'ACTION_LIB=${{ github.action_path }}/../lib.sh' \
        'ACTION_VERSION_FILE=${{ github.action_path }}/../../../VERSION'
      ;;
    delete/"Delete the clusters")
      printf '%s\n' \
        'INPUT_PREFIX=${{ inputs.prefix }}' \
        'INPUT_STATE_ROOT=${{ inputs.state_root }}' \
        'ACTION_LIB=${{ github.action_path }}/../lib.sh'
      ;;
    *)
      die "no recorded expectation for $1 step '$2' — the gate's recorded wiring is stale"
      ;;
  esac
}

# expected_action_outputs ACTION — the exact outputs section the
# action must declare (KEY=VALUE lines, the VALUE verbatim); the
# delete action and the LoadBalancer pair declare none.
expected_action_outputs() {
  case "$1" in
    create)
      printf '%s\n' \
        'prefix=${{ steps.scope.outputs.prefix }}' \
        'state_root=${{ steps.scope.outputs.state_root }}' \
        'clusters=${{ steps.clusters.outputs.clusters }}' \
        'clusters_file=${{ steps.clusters.outputs.clusters_file }}'
      ;;
    delete | start-load-balancer | stop-load-balancer) : ;;
  esac
}

# --------------------------------------------------------- static checks

# check_step ACTION STEP_JSON YML — asserts ONE run step carries
# exactly the gate's recorded wiring, before anything runs (it
# fails with empty default inputs and nothing supplied):
#   - shell: bash exactly;
#   - no `if:` condition, no `continue-on-error:` override, no
#     `working-directory:` — the gate runs every step
#     unconditionally in its own scratch directory and takes every
#     failure, so anything it would silently ignore fails here;
#   - the step's id and its whole env mapping equal the recorded
#     expectation, verbatim (YAML mappings are unordered, so both
#     sides are sorted before the compare);
#   - every INPUT_* the script references is a key of the recorded
#     env — an unmapped reference would be an unset variable on a
#     real runner (composite run steps get no automatic INPUT_*
#     variables; GitHub documents this);
#   - every `${{ inputs.<name> }}` / `${{ steps.<id>.… }}` value in
#     the recorded env names a declared input / step id of that
#     action — a renamed input or id would leave the reference
#     empty on a real runner while still passing a literal compare.
check_step() {
  local action="$1" step_json="$2" yml="$3"
  local name shell id expected got env_keys ref val iname sid
  local declared_inputs declared_ids
  name="$(jq -r '.name // "(unnamed)"' <<<"$step_json")"
  shell="$(jq -r '.shell // ""' <<<"$step_json")"
  [ "$shell" = "bash" ] \
    || die "$yml: step '$name' must declare shell: bash (got '${shell:-none}') — the gate runs scripts through bash"
  if jq -e 'has("if")' <<<"$step_json" >/dev/null; then
    die "$yml: step '$name' carries an if: condition — the gate runs every step unconditionally and would ignore it"
  fi
  if jq -e 'has("continue-on-error")' <<<"$step_json" >/dev/null; then
    die "$yml: step '$name' carries continue-on-error: — the gate takes every failure and would ignore the override"
  fi
  if jq -e 'has("working-directory")' <<<"$step_json" >/dev/null; then
    die "$yml: step '$name' carries working-directory: — the gate runs every step in its own scratch directory and would ignore it"
  fi
  id="$(jq -r '.id // ""' <<<"$step_json")"
  expected="$(expected_step_id "$action" "$name")"
  [ "$id" = "$expected" ] \
    || die "$yml: step '$name' declares id '${id:-none}', expected '${expected:-none}'"
  expected="$(expected_step_env "$action" "$name" | LC_ALL=C sort)"
  got="$(jq -r '(.env // {}) | to_entries[] | "\(.key)=\(.value)"' <<<"$step_json" | LC_ALL=C sort)"
  [ "$expected" = "$got" ] \
    || die "$yml: step '$name' env mapping differs from the gate's recorded expectation:
--- recorded ---
$expected
--- declared ---
$got"
  env_keys="$(expected_step_env "$action" "$name" | sed 's/=.*//')"
  while read -r ref; do
    [ -n "$ref" ] || continue
    grep -Fxq "$ref" <<<"$env_keys" \
      || die "$yml: step '$name' references \$$ref, but its recorded env maps nothing onto it — composite run steps get no automatic INPUT_* variables and no ACTION_LIB, so the script would never see it on a real runner"
  done < <(jq -r '.run' <<<"$step_json" | grep -oE '(INPUT_[A-Z0-9_]+|ACTION_LIB|ACTION_INSTALLER)' | sort -u || true)
  declared_inputs="$(yq -r '.inputs // {} | keys | join("\n")' "$yml")"
  declared_ids="$(yq -r '[.runs.steps[] | select(.id != null) | .id] | join("\n")' "$yml")"
  while read -r val; do
    [ -n "$val" ] || continue
    case "$val" in
      "$P_INPUTS"*"$P_END")
        iname="${val#"$P_INPUTS"}"; iname="${iname%"$P_END"}"
        grep -Fxq "$iname" <<<"$declared_inputs" \
          || die "$yml: the recorded env maps a value from inputs.$iname, which is not a declared input"
        ;;
      "$P_STEPS"*.outputs.*"$P_END")
        sid="${val#"$P_STEPS"}"; sid="${sid%%.outputs.*}"
        grep -Fxq "$sid" <<<"$declared_ids" \
          || die "$yml: the recorded env references $val, but no step declares the id '$sid'"
        ;;
      "$P_ACTION_PATH"*)
        case "$val" in
          "$P_ACTION_PATH/../lib.sh")
            [ -f "$OPERATIVE_ACTIONS/lib.sh" ] \
              || die "$yml: ACTION_LIB points at the shared lib, but $OPERATIVE_ACTIONS/lib.sh does not exist"
            ;;
          "$P_ACTION_PATH/../../../VERSION")
            # The repository's root VERSION file, three levels up
            # from the action directory — the single source the
            # empty kind_ocp_version input resolves at run time.
            [ -f "$REPO/VERSION" ] \
              || die "$yml: ACTION_VERSION_FILE points at the repository's root VERSION file, but $REPO/VERSION does not exist"
            ;;
          "$P_ACTION_PATH/../../../install.sh")
            # The repository's root installer, three levels up from
            # the action directory in the final .github/actions/
            # layout. It never moves with the actions, so the gate
            # maps the reference onto the same repo-root file in the
            # staged action/ layout.
            [ -f "$REPO/install.sh" ] \
              || die "$yml: ACTION_INSTALLER points at the repository's root install.sh, but $REPO/install.sh does not exist"
            ;;
          *) die "$yml: unsupported github.action_path reference '$val'" ;;
        esac
        ;;
      *)
        die "internal: recorded env value is neither an inputs, steps, nor action_path reference: $val"
        ;;
    esac
  done < <(expected_step_env "$action" "$name" | sed 's/^[^=]*=//')
}

# check_action_outputs ACTION YML — the action's outputs section
# equals the gate's recorded expectation, verbatim: this is the
# mapping a consumer's steps.<id>.outputs.<name> reads, so a wrong
# step id or key here breaks consumers while every step still runs
# green.
check_action_outputs() {
  local expected got
  expected="$(expected_action_outputs "$1" | LC_ALL=C sort)"
  got="$(yq -r '(.outputs // {}) | to_entries[] | .key + "=" + .value.value' "$2" | LC_ALL=C sort)"
  [ "$expected" = "$got" ] \
    || die "$2: the outputs section differs from the gate's recorded expectation:
--- recorded ---
$expected
--- declared ---
$got"
}

# ------------------------------------------------------------ execution

# github_output_get FILE KEY — prints KEY's value from a
# GITHUB_OUTPUT file. The actions emit single-line key=value
# directives only (their scripts refuse CR/LF inputs), so this
# parser is deliberately that simple.
github_output_get() {
  awk -F= -v want="$2" '
    index($0, "=") > 1 && substr($0, 1, index($0, "=") - 1) == want {
      print substr($0, index($0, "=") + 1); exit
    }
  ' "$1"
}

# gate_path WORK — the PATH a step runs with: GATE_PATH_BASE plus
# everything earlier steps appended to WORK/github-path (prepended,
# the way the runner applies it).
gate_path() {
  local p="$GATE_PATH_BASE" line
  if [ -f "$1/github-path" ]; then
    while IFS= read -r line; do
      [ -n "$line" ] || continue
      case ":$p:" in
        *":$line:"*) ;;
        *) p="$line:$p" ;;
      esac
    done <"$1/github-path"
  fi
  printf '%s\n' "$p"
}

# fresh_work DIR — a fresh action-run context: empty GITHUB_PATH,
# empty step-output directory, new RUNNER_TEMP. Called only on
# subpaths of this run's GATE_ROOT.
fresh_work() {
  rm -rf "$1"
  mkdir -p "$1/logs" "$1/runner-temp" "$1/step-outputs"
  : >"$1/github-path"
}

# declared_default YML NAME — the action.yml's declared default for
# NAME ('' when it declares none), read the way a runner feeds an
# input a consumer's `with:` leaves unset.
declared_default() {
  yq -r ".inputs.\"$2\".default // \"\"" "$1"
}

# with_input YML NAME [WITH...] — the value a consumer's `with:`
# sets for NAME: the override when one is given, else the declared
# default.
with_input() {
  local yml="$1" name="$2" ov
  shift 2
  for ov in "$@"; do
    if [ "${ov%%=*}" = "$name" ]; then printf '%s' "${ov#*=}"; return 0; fi
  done
  declared_default "$yml" "$name"
}

# posix_word VALUE — VALUE rendered as the single POSIX shell word
# kind-ocp prints inside its paste-safe command hints (internal/
# shell: shell-safe words bare, anything else single-quoted with
# embedded quotes escaped). For byte-matching a rendered line,
# never for executing one.
posix_word() {
  case "$1" in
    ''|*[!A-Za-z0-9_@%+=:,./-]*)
      printf "'%s'" "${1//\'/\'\\\'\'}" ;;
    *)
      printf '%s' "$1" ;;
  esac
}

# cli_path PATH — PATH the way kind-ocp prints a state root: the
# absolute, lexically cleaned form of Go's filepath.Abs. The
# directory exists by the time the guard runs (the create resolved
# it), so Bash's logical cd/pwd does the cleaning — a TMPDIR ending
# in / leaves a doubled slash in the gate's mktemp root, which the
# CLI collapses when it prints the root, and pwd -L keeps symlink
# spelling like Go's lexical Abs. Bash retains a leading '//' that
# Go collapses, so that run is stripped to one slash too.
cli_path() {
  local p slashes
  p="$(cd -L -- "$1" && pwd -L)" || die "cli_path: '$1' does not exist"
  slashes="${p%%[!/]*}"
  printf '%s\n' "/${p#"$slashes"}"
}

# run_step ACTION NAME WORK TAG ENV... — runs ONE named run step's
# own script under the gate's step environment. check_step's static
# assertions run first; the script then runs with exactly the
# caller-supplied env values, which must cover exactly the recorded
# key set (no extras, none missing) — the gate supplies test values,
# it never resolves an expression. TAG keeps re-runs of the same
# step from overwriting the first log. Returns the step's exit
# status.
run_step() {
  local action="$1" want="$2" work="$3" tag="$4"
  shift 4
  local yml step script id out log rc=0 kv
  local expected_keys supplied_keys
  yml="$OPERATIVE_ACTIONS/$action/action.yml"
  # Name selection: ONE yq query by name — strenv reads GATE_STEP
  # from this command's environment. Wrapping the matches in an
  # array yields a single JSON document, and requiring EXACTLY one
  # match makes a duplicated step name fail here instead of
  # silently running whichever answered first.
  step="$(GATE_STEP="$want" yq -o=json \
    '[.runs.steps[] | select(.name == strenv(GATE_STEP))]' "$yml")" \
    || die "cannot read the steps of $yml"
  [ "$(jq 'length' <<<"$step")" -eq 1 ] \
    || die "$yml: expected exactly one step named '$want' (found $(jq 'length' <<<"$step"))"
  step="$(jq -c '.[0]' <<<"$step")"
  check_step "$action" "$step" "$yml"
  script="$(jq -r '.run' <<<"$step")"
  id="$(jq -r '.id // ""' <<<"$step")"
  out="$work/step-outputs/${id:-$(printf '%s' "$want" | tr ' /' '__')}.output"
  # The supplied values must cover exactly the recorded key set.
  # Keys are taken per argument (values may span lines — the CR/LF
  # probe supplies one), so a missing or extra mapping is a gate-side
  # bug, not a silent empty. ACTION_LIB, ACTION_VERSION_FILE, and
  # ACTION_INSTALLER are recorded wiring but are supplied by the
  # harness itself, never by the scenario, so they are not part of
  # the caller-supplied set.
  expected_keys="$(expected_step_env "$action" "$want" | sed 's/=.*//' | grep -Ev '^ACTION_(LIB|INSTALLER|VERSION_FILE)$' | LC_ALL=C sort)"
  supplied_keys="$(for kv in "$@"; do printf '%s\n' "${kv%%=*}"; done | LC_ALL=C sort)"
  [ "$expected_keys" = "$supplied_keys" ] \
    || die "run_step '$want': the supplied values must cover exactly the recorded env keys
--- recorded ---
$expected_keys
--- supplied ---
$supplied_keys"
  : >"$out"
  log="$work/logs/$tag$(printf '%s' "$want" | tr ' /' '__').log"
  echo "--- step: $want"
  (
    for kv in "$@"; do
      export "${kv%%=*}=${kv#*=}"
    done
    export GITHUB_OUTPUT="$out" GITHUB_PATH="$work/github-path"
    export GITHUB_RUN_ID="${CURRENT_RUN_ID:?CURRENT_RUN_ID is not set}" RUNNER_TEMP="$work/runner-temp"
    # ACTION_LIB, ACTION_VERSION_FILE, and ACTION_INSTALLER are
    # supplied only when the step's recorded wiring maps them: a
    # script that references one without the mapping must fail under
    # set -u here exactly as it would on a real runner — an
    # unconditional export would mask that bug.
    case "$(expected_step_env "$action" "$want")" in
      *ACTION_LIB=*) export ACTION_LIB="$OPERATIVE_ACTIONS/lib.sh" ;;
    esac
    case "$(expected_step_env "$action" "$want")" in
      *ACTION_VERSION_FILE=*) export ACTION_VERSION_FILE="${GATE_ACTION_VERSION_FILE:-$REPO/VERSION}" ;;
    esac
    case "$(expected_step_env "$action" "$want")" in
      *ACTION_INSTALLER=*) export ACTION_INSTALLER="$REPO/install.sh" ;;
    esac
    # One shared GOPATH so the pinned-release download happens once.
    # GOBIN points at a directory the install steps must override
    # (they pin their own under RUNNER_TEMP); scenarios assert this
    # one stays empty.
    export GOPATH="$GATE_ROOT/gopath" GOBIN="$GATE_ROOT/ambient-gobin"
    # Ambient KIND_OCP_* the scripts must neutralize: if they did
    # not, the e2e assertions (exactly 2 clusters, no config lookup)
    # fail.
    export KIND_OCP_PREFIX=ambient-prefix-junk
    export KIND_OCP_CONFIG=/nonexistent/ambient-config.yaml
    export KIND_OCP_COUNT=7 KIND_OCP_PROFILE=minimal
    # Ambient provider knobs only the start action's launch step must
    # neutralize (create/delete steps never see them — kind itself
    # reads the first two, so planting them around create would break
    # the e2e): if the launch script did not unset them, the provider
    # would honor a podman override, a foreign Docker network, and a
    # mirror registry, and the lb scenario's EXTERNAL-IP wait would
    # never succeed.
    case "$action/$want" in
      start-load-balancer/"Start the cloud provider")
        export KIND_EXPERIMENTAL_PROVIDER=podman
        export KIND_EXPERIMENTAL_DOCKER_NETWORK=ambient-junk-network
        export CLOUD_PROVIDER_KIND_REGISTRY_URL=ambient-registry.invalid
        ;;
    esac
    export PATH="${GATE_PATH_PREPEND:+${GATE_PATH_PREPEND}:}$(gate_path "$work")"
    cd "$work" || exit 1
    bash -c "$script"
  ) >"$log" 2>&1 || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "     step failed (exit $rc); log: $log (last lines follow)" >&2
    tail -n 5 "$log" | sed 's/^/       /' >&2
  fi
  return "$rc"
}

# run_create_action WORK RUN_ID [WITH...] — the create action's run
# steps, in CREATE_RUN_STEPS order. The array is the single source
# of the call sequence (see its comment); this driver iterates it,
# and a step of the array without a branch below dies instead of
# never running. (Set up Go is uses:; the harness provides Go,
# standing in for actions/setup-go.) WITH entries (KEY=VALUE)
# stand for a consumer's `with:`; inputs without an override fall
# back to the action.yml's declared defaults. The scope step's own
# outputs feed the later steps, exactly what the asserted
# `${{ steps.scope.outputs.* }}` env wiring delivers on a real
# runner. Returns the first failing step's exit status, or 0.
run_create_action() {
  local work="$1" yml="$CREATE_YML" step
  CURRENT_RUN_ID="$2"
  shift 2
  fresh_work "$work"
  local prefix state_root count profile config version go_version
  prefix="$(with_input "$yml" prefix "$@")" || return 1
  state_root="$(with_input "$yml" state_root "$@")" || return 1
  count="$(with_input "$yml" count "$@")" || return 1
  profile="$(with_input "$yml" profile "$@")" || return 1
  config="$(with_input "$yml" config "$@")" || return 1
  version="$(with_input "$yml" kind_ocp_version "$@")" || return 1
  go_version="$(with_input "$yml" go_version "$@")" || return 1
  local use_release_binary
  use_release_binary="$(with_input "$yml" use_release_binary "$@")" || return 1
  local scope_prefix scope_root scope_env
  for step in "${CREATE_RUN_STEPS[@]}"; do
    case "$step" in
      "Validate the inputs")
        run_step create "$step" "$work" "" \
          "INPUT_CONFIG=$config" "INPUT_KIND_OCP_VERSION=$version" \
          "INPUT_GO_VERSION=$go_version" "INPUT_USE_RELEASE_BINARY=$use_release_binary" || return $?
        ;;
      "Resolve the scope")
        run_step create "$step" "$work" "" \
          "INPUT_PREFIX=$prefix" "INPUT_STATE_ROOT=$state_root" || return $?
        scope_prefix="$(github_output_get "$work/step-outputs/scope.output" prefix)" || return 1
        scope_root="$(github_output_get "$work/step-outputs/scope.output" state_root)" || return 1
        [ -n "$scope_prefix" ] || die "the scope step emitted no prefix"
        [ -n "$scope_root" ] || die "the scope step emitted no state_root"
        scope_env=(
          "KIND_OCP_ACTION_PREFIX=$scope_prefix"
          "KIND_OCP_ACTION_STATE_ROOT=$scope_root"
        )
        ;;
      "Install kind-ocp")
        run_step create "$step" "$work" "" \
          "INPUT_KIND_OCP_VERSION=$version" "INPUT_USE_RELEASE_BINARY=$use_release_binary" || return $?
        ;;
      "Create the clusters")
        run_step create "$step" "$work" "" \
          "INPUT_COUNT=$count" "INPUT_PROFILE=$profile" "INPUT_CONFIG=$config" \
          "${scope_env[@]}" || return $?
        ;;
      "Emit the clusters output" | "Verify the clusters")
        run_step create "$step" "$work" "" \
          "INPUT_CONFIG=$config" "${scope_env[@]}" || return $?
        ;;
      *)
        die "create step '$step' has no driver branch — the gate's recorded call sequence is stale"
        ;;
    esac
  done
}

# run_delete_action WORK PREFIX STATE_ROOT [EXPECT_REFUSAL] — the
# delete action's run steps, in DELETE_RUN_STEPS order (the single
# source of the call sequence, as with run_create_action), from a
# fresh step context (empty GITHUB_PATH, so kind-ocp resolves only
# through the delete action's own install step), fed like the
# consumer's if: always() pattern: create's outputs as inputs.
# EXPECT_REFUSAL (any non-empty value) flips the last step's
# expectation: the v0.4.4 ownership contract makes "Delete the
# clusters" fail on a half-created prefix (its containers match the
# generated shape but carry no state record, so no ownership proof),
# so the step must exit non-zero — the function dies when the step
# instead succeeds.
run_delete_action() {
  local work="$1" prefix="$2" state_root="$3" expect_refusal="${4:-}" \
    yml="$DELETE_YML" version go_version use_release_binary step
  CURRENT_RUN_ID="${RUN_ID}9"
  fresh_work "$work"
  version="$(declared_default "$yml" kind_ocp_version)" || return 1
  go_version="$(declared_default "$yml" go_version)" || return 1
  use_release_binary="$(declared_default "$yml" use_release_binary)" || return 1
  for step in "${DELETE_RUN_STEPS[@]}"; do
    case "$step" in
      "Validate the inputs")
        run_step delete "$step" "$work" "" \
          "INPUT_PREFIX=$prefix" "INPUT_STATE_ROOT=$state_root" \
          "INPUT_KIND_OCP_VERSION=$version" "INPUT_GO_VERSION=$go_version" \
          "INPUT_USE_RELEASE_BINARY=$use_release_binary" \
          || die "the delete action failed at '$step' (see the step log above)"
        ;;
      "Install kind-ocp")
        run_step delete "$step" "$work" "" \
          "INPUT_KIND_OCP_VERSION=$version" "INPUT_USE_RELEASE_BINARY=$use_release_binary" \
          || die "the delete action failed at '$step' (see the step log above)"
        ;;
      "Delete the clusters")
        local rc=0
        run_step delete "$step" "$work" "" \
          "INPUT_PREFIX=$prefix" "INPUT_STATE_ROOT=$state_root" || rc=$?
        if [ -n "$expect_refusal" ]; then
          [ "$rc" -ne 0 ] \
            || die "the delete step succeeded where the v0.4.4 contract refuses: a half-created prefix carries no ownership proof"
        else
          [ "$rc" -eq 0 ] || die "the delete action failed at '$step' (see the step log above)"
        fi
        ;;
      *)
        die "delete step '$step' has no driver branch — the gate's recorded call sequence is stale"
        ;;
    esac
  done
}

# run_start_action WORK RUN_ID CLUSTERS_FILE — the start action's run steps,
# in START_RUN_STEPS order (the single source of the call sequence, as
# with run_create_action). CLUSTERS_FILE is what the consumer's guarded
# pattern feeds: the create action's path output. The first step reads
# the path itself — validation and the kubectl drive share one script,
# so no snapshot path or JSON crosses a runner-visible env: value
# between them. Returns the first failing step's exit status, or 0.
run_start_action() {
  local work="$1" clusters_file="$3" step
  CURRENT_RUN_ID="$2"
  fresh_work "$work"
  for step in "${START_RUN_STEPS[@]}"; do
    case "$step" in
      "Validate the inputs and unexclude the cluster nodes")
        run_step start-load-balancer "$step" "$work" "" \
          "INPUT_CLUSTERS_FILE=$clusters_file" || return $?
        ;;
      "Install the cloud provider" | "Start the cloud provider")
        run_step start-load-balancer "$step" "$work" "" || return $?
        ;;
      *)
        die "start step '$step' has no driver branch — the gate's recorded call sequence is stale"
        ;;
    esac
  done
}

# run_start_validation_probe WORK TAG CONTENT — put test content in a
# file, then pass only its path through the action's env mapping. The
# runner never sees the JSON bytes in a with: or env: value.
run_start_validation_probe() {
  local work="$1" tag="$2" content="$3" file="$1/$2.json"
  printf '%s' "$content" >"$file"
  run_step start-load-balancer "Validate the inputs and unexclude the cluster nodes" "$work" "-$tag" \
    "INPUT_CLUSTERS_FILE=$file"
}

# raw_clusters_output_wiring FILE — true when a consumer-facing value
# references create's raw clusters JSON output. GitHub can print `with:`
# and `env:` values before validation, and both GitHub expression
# forms count: the dot form (steps.x.outputs.clusters) and the bracket
# form (steps.x.outputs['clusters']). The clusters_file path wiring
# matches neither — the dot form requires a non-identifier byte after
# the name, and the bracket form requires the quotes to close there.
raw_clusters_output_wiring() {
  grep -Eq "outputs\\.clusters([^[:alnum:]_]|$)|outputs\\[[[:space:]]*['\"]clusters['\"][[:space:]]*\\]" "$1"
}

# run_stop_action WORK — the stop action's run steps, in STOP_RUN_STEPS
# order, against the SAME work dir start used: stop derives every path
# from RUNNER_TEMP, which the shared work dir keeps identical, so it
# stays self-sufficient exactly as on a real runner. A FRESH work dir
# models the start-never-ran shape (stop-without-start). The caller
# decides; this driver never resets the work dir itself.
run_stop_action() {
  local work="$1" step
  CURRENT_RUN_ID="${RUN_ID}8"
  for step in "${STOP_RUN_STEPS[@]}"; do
    case "$step" in
      "Stop the cloud provider" | "Clean up the load balancer containers")
        run_step stop-load-balancer "$step" "$work" "" || return $?
        ;;
      *)
        die "stop step '$step' has no driver branch — the gate's recorded call sequence is stale"
        ;;
    esac
  done
}

# assert_clean WORK PREFIX STATE_ROOT — no <prefix>-* containers, no
# data rows in kind-ocp list (resolved through WORK's PATH), no
# per-prefix state directory. Docker's listing is captured first:
# a Docker failure must fail the gate, not read as "no containers
# left".
assert_clean() {
  local work="$1" prefix="$2" state_root="$3" left rows names
  names="$(docker ps -a --format '{{.Names}}')" \
    || die "docker ps failed while checking leftovers for prefix $prefix"
  left="$(grep "^${prefix}-" <<<"$names" || true)"
  [ -z "$left" ] || die "containers remain under prefix $prefix:"$'\n'"$left"
  rows="$(PATH="$(gate_path "$work")" kind-ocp list --config '' --prefix "$prefix" --state-root "$state_root" \
    | tail -n +2 | wc -l | tr -d '[:space:]')"
  [ "$rows" = 0 ] || die "kind-ocp list still reports $rows row(s) for prefix $prefix"
  [ ! -e "$state_root/$prefix" ] || die "state directory remains: $state_root/$prefix"
  pass "prefix $prefix cleaned (no containers, no list rows, no state dir)"
}

# assert_gobin_unused — the planted ambient GOBIN stayed empty: the
# install steps pinned their own under RUNNER_TEMP.
assert_gobin_unused() {
  if [ -n "$(ls -A "$GATE_ROOT/ambient-gobin")" ]; then
    die "an install step used the ambient GOBIN instead of pinning its own: $(ls -A "$GATE_ROOT/ambient-gobin")"
  fi
  pass "ambient GOBIN untouched: install steps pin GOBIN under RUNNER_TEMP"
}

# write_marker_fixtures PAYLOAD EXPECTED — the byte-exact marker probe
# pair shared by the smoke and lb scenarios. PAYLOAD carries every
# shape the old sanitizer missed: the Unicode whitespace the runner's
# TrimStart strips but sed's POSIX [[:space:]] does not match (U+0085
# NEL at a bare-CR boundary — the exact review-round-7 finding — plus
# NBSP, U+2028, U+202F, and an ideographic space), ASCII leading
# whitespace, and the culture-sensitive legacy shapes (a soft hyphen
# U+00AD, ignorable in .NET's culture-sensitive IndexOf, joining the
# '#'s). The markers are harmless (set-output / add-mask text that
# would have to be parsed as commands to matter); the assertions are
# on shape, not on damage. EXPECTED is the neutralization authored BY
# HAND from the payload — CR split into its own line, every '#'
# backslash-escaped, every line prefixed — and compared byte-exact
# (cmp), so the probe shares no machinery with the sanitizer: a gap
# inside the character classes either side uses cannot hide, and any
# deviation (a missed line, a dropped escape, one byte) fails.
write_marker_fixtures() {
  # %s carries the lines that hold escaped '#'s (a single-quoted %s
  # argument keeps every backslash literal); \xHH escapes carry the
  # multibyte whitespace bytes.
  local soft=$'\xc2\xad'
  {
    printf 'config file cfg: yaml: line 2: did not find expected key ##[set-output name=pwned]injected\n'
    printf 'progress, carriage return follows\r'
    printf '\xc2\x85::set-output::prefix=pwned\n'
    printf '\xc2\xa0::add-mask::injected\n'
    printf 'text\xe3\x80\x80::debug::injected\n'
    printf '\xe2\x80\xa8::group::injected\n'
    printf '\xe2\x80\xaf::warning::injected\n'
    printf '#\xc2\xad#[set-output name=pwned]soft-hyphen\n'
    printf '##\xc2\xad[save-state name=pwned]after-soft-hyphen\n'
    printf '  ::add-path::injected\n'
    printf 'clean line\n'
  } >"$1"
  # The neutralization of the payload above, written out by hand: the
  # bare CR ends its line and the NEL-led marker becomes its own
  # prefixed line; every '#' carries the escape; the two leading spaces
  # of the add-path line survive after the prefix.
  {
    printf '%s\n' 'kind-ocp| config file cfg: yaml: line 2: did not find expected key \#\#[set-output name=pwned]injected'
    printf 'kind-ocp| progress, carriage return follows\n'
    printf 'kind-ocp| \xc2\x85::set-output::prefix=pwned\n'
    printf 'kind-ocp| \xc2\xa0::add-mask::injected\n'
    printf 'kind-ocp| text\xe3\x80\x80::debug::injected\n'
    printf 'kind-ocp| \xe2\x80\xa8::group::injected\n'
    printf 'kind-ocp| \xe2\x80\xaf::warning::injected\n'
    printf '%s\n' "kind-ocp| \#${soft}\#[set-output name=pwned]soft-hyphen"
    printf '%s\n' "kind-ocp| \#\#${soft}[save-state name=pwned]after-soft-hyphen"
    printf 'kind-ocp|   ::add-path::injected\n'
    printf 'kind-ocp| clean line\n'
  } >"$2"
}

# ---------------------------------------------------------------- checks

preflight_docker() {
  docker version >/dev/null 2>&1 || die "no Docker daemon (DOCKER_HOST=$DOCKER_HOST)"
  # The full profile builds the scc-admission webhook image; the
  # buildx CLI plugin must be discoverable together with
  # DOCKER_HOST (docs/PLAN.md §5.1).
  if [ -n "${DOCKER_CONFIG:-}" ] && [ ! -x "$DOCKER_CONFIG/cli-plugins/docker-buildx" ]; then
    die "DOCKER_CONFIG is set but carries no cli-plugins/docker-buildx (docs/PLAN.md §5.1)"
  fi
  if [ ! -x "${DOCKER_CONFIG:-$HOME/.docker}/cli-plugins/docker-buildx" ]; then
    die "buildx CLI plugin not discoverable at ${DOCKER_CONFIG:-$HOME/.docker}/cli-plugins/docker-buildx (docs/PLAN.md §5.1)"
  fi
}

gate_yaml() {
  echo "=== yaml: the action files parse and hold their invariants"
  local f
  for f in "$CREATE_YML" "$DELETE_YML" "$START_YML" "$STOP_YML" "$SELF_TEST_YML"; do
    yq eval '.' "$f" >/dev/null
  done
  pass "all action YAML parses"
  # By design the actions keep ${{ }} out of run: scripts (values
  # cross as environment variables); the self-test keeps it out of
  # run: too — its env: blocks do use it, which is safe.
  for f in "$CREATE_YML" "$DELETE_YML" "$START_YML" "$STOP_YML"; do
    if yq -r '.runs.steps[] | select(.run != null) | .run' "$f" | grep -Fq '${{'; then
      die "$f carries a \${{ }} expression inside a run: script"
    fi
  done
  if yq -r '.jobs["self-test"].steps[] | select(.run != null) | .run' "$SELF_TEST_YML" | grep -Fq '${{'; then
    die "the self-test carries a \${{ }} expression inside a run: script"
  fi
  pass "no \${{ }} expressions inside run: scripts"
  # The shared lib the actions source through ACTION_LIB: present,
  # parseable, and carrying no ${{ }} either — it is sourced into
  # run: scripts, so the same rule covers it.
  [ -f "$OPERATIVE_ACTIONS/lib.sh" ] || die "the shared lib $OPERATIVE_ACTIONS/lib.sh is missing — the actions source it through ACTION_LIB"
  bash -n "$OPERATIVE_ACTIONS/lib.sh" || die "$OPERATIVE_ACTIONS/lib.sh does not parse under bash -n"
  if grep -Fq '${{' "$OPERATIVE_ACTIONS/lib.sh"; then
    die "$OPERATIVE_ACTIONS/lib.sh carries a \${{ }} expression — it is sourced into run: scripts"
  fi
  pass "the shared lib is present, parses, and holds the no-\${{ }} invariant"
  # The trigger and pin checks below run over the four actions and
  # the self-test EXPLICITLY: the named files are the whole set a
  # directory scan could lose.
  for f in "$CREATE_YML" "$DELETE_YML" "$START_YML" "$STOP_YML" "$SELF_TEST_YML"; do
    if grep -v '^[[:space:]]*#' "$f" | grep -q 'pull_request_target'; then
      die "pull_request_target in $f"
    fi
  done
  pass "no pull_request_target in the actions or the self-test"
  # Every non-local uses: is SHA-pinned with a version comment.
  local uses bad=""
  for f in "$CREATE_YML" "$DELETE_YML" "$START_YML" "$STOP_YML" "$SELF_TEST_YML"; do
    while read -r uses; do
      [ -n "$uses" ] || continue
      bad+="$f: $uses"$'\n'
    done < <(grep -E '^[[:space:]]*-?[[:space:]]*uses:' "$f" \
      | grep -v 'uses: \./' \
      | grep -vE 'uses: [^@[:space:]]+@[0-9a-f]{40} # .+$' || true)
  done
  if [ -n "$bad" ]; then
    die "uses: lines not SHA-pinned with a version comment:
$bad"
  fi
  pass "every remote uses: is SHA-pinned with a version comment (actions and self-test)"
  # Every remote pin also RESOLVES on GitHub — a correctly-shaped
  # SHA can still name no commit (a typo), and such a pin loads
  # nowhere on a runner — and each repo is pinned at ONE SHA across
  # the actions and the self-test, so the two setup-go pins cannot
  # drift apart.
  local refs ref repo sha code repos
  refs="$( { grep -hoE 'uses: [^@[:space:]]+@[0-9a-f]{40}' \
      "$CREATE_YML" "$DELETE_YML" "$START_YML" "$STOP_YML" "$SELF_TEST_YML" || true; } \
    | awk '{print $2}' | sort -u)"
  [ -n "$refs" ] || die "no SHA-pinned uses: found (setup-go and checkout pins expected)"
  while read -r ref; do
    [ -n "$ref" ] || continue
    repo="${ref%@*}"; sha="${ref#*@}"
    code="$(curl -s -o /dev/null -w '%{http_code}' "https://api.github.com/repos/$repo/commits/$sha")" \
      || die "could not reach api.github.com to resolve $ref (the pin check needs network)"
    [ "$code" = 200 ] \
      || die "uses: pin $ref does not resolve on GitHub (HTTP $code) — a runner could not load it"
  done <<<"$refs"
  repos="$(awk -F@ '{print $1}' <<<"$refs" | uniq -d)"
  [ -z "$repos" ] || die "one repo pinned at multiple SHAs across the actions and the self-test:
$repos"
  pass "every remote pin resolves on GitHub; one SHA per repo across the actions and the self-test"
  # The gate's step arrays are the single source of the driver
  # call sequence (the drivers iterate them): a step the action
  # declares is either missing from its array — fails HERE — or
  # has no driver branch — dies at the first run. It cannot
  # silently never run.
  local declared
  declared="$(yq -r '.runs.steps[] | select(.run != null) | .name' "$CREATE_YML")"
  [ "$declared" = "$(printf '%s\n' "${CREATE_RUN_STEPS[@]}")" ] \
    || die "$CREATE_YML: the declared run steps and the gate's CREATE_RUN_STEPS differ:
$declared"
  declared="$(yq -r '.runs.steps[] | select(.run != null) | .name' "$DELETE_YML")"
  [ "$declared" = "$(printf '%s\n' "${DELETE_RUN_STEPS[@]}")" ] \
    || die "$DELETE_YML: the declared run steps and the gate's DELETE_RUN_STEPS differ:
$declared"
  declared="$(yq -r '.runs.steps[] | select(.run != null) | .name' "$START_YML")"
  [ "$declared" = "$(printf '%s\n' "${START_RUN_STEPS[@]}")" ] \
    || die "$START_YML: the declared run steps and the gate's START_RUN_STEPS differ:
$declared"
  declared="$(yq -r '.runs.steps[] | select(.run != null) | .name' "$STOP_YML")"
  [ "$declared" = "$(printf '%s\n' "${STOP_RUN_STEPS[@]}")" ] \
    || die "$STOP_YML: the declared run steps and the gate's STOP_RUN_STEPS differ:
$declared"
  pass "the step arrays (the drivers' call sequence, iterated) equal the declared run steps, in order"
  local yml default setup_if install_run
  for action in create delete; do
    yml="$OPERATIVE_ACTIONS/$action/action.yml"
    default="$(yq -r '.inputs.use_release_binary.default // ""' "$yml")"
    [ "$default" = false ] \
      || die "$yml: use_release_binary must default to false, got '$default'"
    setup_if="$(yq -r '.runs.steps[] | select(.name == "Set up Go") | .if // ""' "$yml")"
    [ "$setup_if" = "inputs.use_release_binary != 'true'" ] \
      || die "$yml: setup-go must run only when release-binary installation is not selected"
    # Shape only: the executable branch contract (which installer
    # runs, and what a checksum failure does) is probe 14 in smoke.
    install_run="$(yq -r '.runs.steps[] | select(.name == "Install kind-ocp") | .run' "$yml")"
    grep -Fq 'if [ "${INPUT_USE_RELEASE_BINARY:-false}" = true ]; then' <<<"$install_run" \
      || die "$yml: the install step must branch on the opt-in input"
    grep -Fq 'ko_run_tool sh "${ACTION_INSTALLER:?ACTION_INSTALLER is not set}"' <<<"$install_run" \
      || die "$yml: the opt-in branch must run install.sh through the log wrapper"
    grep -Fq 'kind_ocp_version="$(ko_resolve_version kind_ocp_version "${INPUT_KIND_OCP_VERSION:-}" "${ACTION_VERSION_FILE:?ACTION_VERSION_FILE is not set}")"' <<<"$install_run" \
      || die "$yml: the install step must resolve the empty kind_ocp_version input from the bundled VERSION file"
    grep -Fq -- '--version "$kind_ocp_version"' <<<"$install_run" \
      || die "$yml: the opt-in branch must pin the resolved tag on install.sh"
    grep -Fq 'ko_run_tool env GOBIN="$install_dir" go install' <<<"$install_run" \
      || die "$yml: the default source-install branch is missing"
    # The single-source invariant: kind_ocp_version declares no YAML
    # default; the input stays (the explicit override).
    default="$(yq -r '.inputs.kind_ocp_version.default // ""' "$yml")"
    [ -z "$default" ] \
      || die "$yml: the kind_ocp_version input must declare no default (got '$default') — the repository-root VERSION file is the single source, and a YAML default would shadow it"
    yq -e '.inputs.kind_ocp_version' "$yml" >/dev/null \
      || die "$yml: the kind_ocp_version input is missing — the explicit override is the action's contract"
  done
  pass "source installation stays default; the opt-in branch reuses the repository's install.sh through the log wrapper; the empty kind_ocp_version input resolves the bundled VERSION file"
}

gate_smoke() {
  echo "=== smoke: exact step wiring; supplied/default inputs; reserved default prefix; input refusals; inert tool diagnostics; the install step's branch contract"
  local create_yml="$CREATE_YML" delete_yml="$DELETE_YML"

  # 1. Static wiring, per step and per action — purely structural,
  #    it fails with empty default inputs and nothing supplied:
  #    every run step must carry exactly the gate's recorded wiring
  #    (shell, no if:/continue-on-error:/working-directory:, id, the
  #    whole env mapping, every INPUT_* and ACTION_LIB the script
  #    references covered), and the action-level outputs must map
  #    exactly as recorded.
  local action yml n i
  for action in create delete; do
    yml="$OPERATIVE_ACTIONS/$action/action.yml"
    n="$(yq '[.runs.steps[] | select(.run != null)] | length' "$yml")"
    for ((i = 0; i < n; i++)); do
      check_step "$action" "$(yq -o=json "[.runs.steps[] | select(.run != null)] | .[$i]" "$yml")" "$yml"
    done
    check_action_outputs "$action" "$yml"
  done
  pass "every run step carries exactly the recorded wiring; the outputs sections map exactly"

  # 2. Supplied inputs reach the script through the mappings.
  local sw="$GATE_ROOT/smoke-supplied"
  fresh_work "$sw"
  CURRENT_RUN_ID="${RUN_ID}5"
  run_step create "Resolve the scope" "$sw" "-supplied" \
    "INPUT_PREFIX=smokeprefix" "INPUT_STATE_ROOT=$sw/custom state root" \
    || die "the scope step failed under supplied inputs"
  [ "$(github_output_get "$sw/step-outputs/scope.output" prefix)" = "smokeprefix" ] \
    || die "the supplied prefix did not reach the scope step through its env mapping"
  [ "$(github_output_get "$sw/step-outputs/scope.output" state_root)" = "$sw/custom state root" ] \
    || die "the supplied state_root did not reach the scope step (a space must be kept)"
  pass "supplied inputs reach the scripts through the env mappings (space kept)"

  # 3. Empty inputs: the scripts derive the documented defaults.
  #    The default prefix is unique per INVOCATION, not per run:
  #    two resolutions under the same run id (two default creates
  #    in one job) must not share a scope — the second would reuse
  #    the first's clusters, and either delete would target both
  #    sets. Uniqueness is enforced by RESERVATION, not by
  #    entropy: each published prefix is the hex encoding of one
  #    mktemp -d reservation in the job-local reservation root
  #    (draw and O_EXCL reserve are one primitive), so the
  #    reservations root proves the published value cannot exist
  #    without its own directory. The state-root default stays
  #    deterministic (the delete action derives the same one, and
  #    the state store isolates scopes in per-prefix directories
  #    under it).
  local dw="$GATE_ROOT/smoke-default" rid="${RUN_ID}6" pa pb p e tok hex i
  fresh_work "$dw"
  CURRENT_RUN_ID="$rid"
  run_step create "Resolve the scope" "$dw" "-default-a" \
    "INPUT_PREFIX=" "INPUT_STATE_ROOT=" \
    || die "the scope step failed under empty inputs"
  pa="$(github_output_get "$dw/step-outputs/scope.output" prefix)"
  run_step create "Resolve the scope" "$dw" "-default-b" \
    "INPUT_PREFIX=" "INPUT_STATE_ROOT=" \
    || die "the scope step failed under empty inputs (second resolution)"
  pb="$(github_output_get "$dw/step-outputs/scope.output" prefix)"
  for p in "$pa" "$pb"; do
    [[ "$p" =~ ^ko-$rid-[0-9a-f]{16}$ ]] \
      || die "default prefix not derived from the run id plus 16 hex chars: '$p'"
  done
  [ "$pa" != "$pb" ] \
    || die "two scope resolutions under run id $rid derived the same prefix ($pa) — the default is not invocation-unique"
  # Exactly two reservations, and hex-encoding each one's template
  # suffix reproduces a published prefix: the published scopes and
  # the reservations are the same set.
  local entries
  entries="$(ls -A "$dw/runner-temp/kind-ocp-scope-reservations")"
  [ "$(wc -l <<<"$entries" | tr -d '[:space:]')" = 2 ] \
    || die "expected exactly 2 reservations after two default resolutions, saw:"$'\n'"$entries"
  while read -r e; do
    [ -n "$e" ] || continue
    tok="${e#scope.}"
    hex=""
    for ((i = 0; i < ${#tok}; i++)); do
      hex+="$(printf '%02x' "'${tok:i:1}")"
    done
    if [ "ko-$rid-$hex" != "$pa" ] && [ "ko-$rid-$hex" != "$pb" ]; then
      die "reservation '$e' does not correspond to a published prefix (it encodes to ko-$rid-$hex)"
    fi
  done <<<"$entries"
  [ "$(github_output_get "$dw/step-outputs/scope.output" state_root)" = "$dw/runner-temp/kind-ocp" ] \
    || die "default state_root not derived from RUNNER_TEMP"
  pass "empty inputs derive ko-<run id>-<16 hex> per invocation, each from its own mktemp reservation; the state root from RUNNER_TEMP"

  # 4. Deterministic allocator failure: mktemp is PATH-shimmed to
  #    fail, so the failure path is scripted, not awaited. The
  #    step must fail with the fixed message and publish NOTHING
  #    (no half-published scope for an if: always() delete to act
  #    on), and the reservation root must gain no entry.
  local fw="$GATE_ROOT/smoke-allocfail" fakes rc=0 left
  fresh_work "$fw"
  CURRENT_RUN_ID="$rid"
  fakes="$fw/fakebin"
  mkdir -p "$fakes"
  cat >"$fakes/mktemp" <<'FAKE_MKTEMP'
#!/usr/bin/env bash
# Deterministic mktemp stand-in: fails the way an exhausted
# allocator would, without creating anything.
exit 1
FAKE_MKTEMP
  chmod +x "$fakes/mktemp"
  GATE_PATH_PREPEND="$fakes"
  run_step create "Resolve the scope" "$fw" "-allocfail" \
    "INPUT_PREFIX=" "INPUT_STATE_ROOT=" || rc=$?
  unset GATE_PATH_PREPEND
  [ "$rc" -ne 0 ] || die "the scope step survived a failing allocator"
  grep -q 'could not reserve a unique default prefix' "$fw/logs/"*allocfail*Resolve*.log \
    || die "the allocator failure failed without the fixed message (see $fw/logs)"
  [ ! -s "$fw/step-outputs/scope.output" ] \
    || die "the failed allocation still published output directives:"$'\n'"$(cat "$fw/step-outputs/scope.output")"
  left="$(ls -A "$fw/runner-temp/kind-ocp-scope-reservations")"
  [ -z "$left" ] \
    || die "the failed allocation left reservations behind:"$'\n'"$left"
  pass "a failing default-prefix allocator fails the step with a fixed message and publishes nothing"

  # 5. Negative: a state_root carrying a newline is refused before
  #    any output directive is written (output injection).
  local nw="$GATE_ROOT/smoke-newline"
  fresh_work "$nw"
  CURRENT_RUN_ID="$rid"
  rc=0
  run_step create "Resolve the scope" "$nw" "-newline" \
    "INPUT_PREFIX=" "INPUT_STATE_ROOT=$nw/line1
line2" || rc=$?
  [ "$rc" -ne 0 ] || die "a state_root containing a newline was accepted"
  grep -q 'state_root must be a single line' "$nw/logs/"*Resolve*.log \
    || die "the scope step failed without the expected single-line refusal (see $nw/logs)"
  [ ! -s "$nw/step-outputs/scope.output" ] \
    || die "the refused scope step still wrote output directives:"$'\n'"$(cat "$nw/step-outputs/scope.output")"
  pass "state_root containing a newline is refused; no output directives are written"

  # 6. Negative: a prefix carrying a newline is refused the same
  #    way — and the refusal never echoes the raw value. The runner
  #    parses :: workflow commands from stderr too, so a rejected
  #    multiline prefix echoed back could inject a set-output past
  #    the GITHUB_OUTPUT guard (workflow-command injection).
  local pw="$GATE_ROOT/smoke-prefix-multiline"
  fresh_work "$pw"
  CURRENT_RUN_ID="$rid"
  rc=0
  run_step create "Resolve the scope" "$pw" "-prefix" \
    "INPUT_PREFIX=ko-inject
::set-output::prefix=pwned" "INPUT_STATE_ROOT=" || rc=$?
  [ "$rc" -ne 0 ] || die "a prefix containing a newline was accepted"
  grep -q 'prefix is not a valid cluster name prefix' "$pw/logs/"*Resolve*.log \
    || die "the scope step failed without the expected prefix refusal (see $pw/logs)"
  [ ! -s "$pw/step-outputs/scope.output" ] \
    || die "the refused scope step still wrote output directives:"$'\n'"$(cat "$pw/step-outputs/scope.output")"
  if grep -q 'pwned' "$pw/logs/"*Resolve*.log || grep -q 'ko-inject' "$pw/logs/"*Resolve*.log; then
    die "the refused prefix was echoed to the log — a workflow-command injection surface:"$'\n'"$(cat "$pw/logs/"*Resolve*.log)"
  fi
  pass "prefix containing a newline is refused; no directives; the raw value never reaches the log"

  # 7. Negative: a multiline config path is refused by the create
  #    action's validation step — the single validation point that
  #    replaced the guards the Create/Emit/Verify steps each used
  #    to repeat (review round 6). kind-ocp renders the config path
  #    unquoted in its own diagnostics, so the refusal stays as
  #    defense in depth on top of the log sanitizer.
  local tw="$GATE_ROOT/smoke-toolguards"
  fresh_work "$tw"
  CURRENT_RUN_ID="$rid"
  rc=0
  run_step create "Validate the inputs" "$tw" "-cfg" \
    "INPUT_CONFIG=cfg-missing
::set-output::prefix=pwned" \
    "INPUT_KIND_OCP_VERSION=$(declared_default "$create_yml" kind_ocp_version)" \
    "INPUT_GO_VERSION=$(declared_default "$create_yml" go_version)" \
    "INPUT_USE_RELEASE_BINARY=$(declared_default "$create_yml" use_release_binary)" || rc=$?
  [ "$rc" -ne 0 ] || die "a config containing a newline was accepted"
  grep -q 'config must be a single line' "$tw/logs/"*cfg*Validate*.log \
    || die "the validation step failed without the expected config refusal (see $tw/logs)"
  if grep -q 'pwned' "$tw/logs/"*cfg*Validate*.log || grep -q 'cfg-missing' "$tw/logs/"*cfg*Validate*.log; then
    die "the refused config path was echoed to the log — a workflow-command injection surface:"$'\n'"$(cat "$tw/logs/"*cfg*Validate*.log)"
  fi
  pass "config containing a newline is refused by the validation step; the raw value never reaches the log"

  # 8. Negative: the version inputs are held to the version-token
  #    charset — go_version because setup-go logs the spec
  #    verbatim in its own (unsanitizable) step, kind_ocp_version
  #    because go renders the module@version operand unquoted. A
  #    CR/LF value and a value carrying the legacy mid-line
  #    introducer are both refused, with fixed messages that never
  #    echo the raw value.
  rc=0
  run_step create "Validate the inputs" "$tw" "-ver" \
    "INPUT_CONFIG=" \
    "INPUT_KIND_OCP_VERSION=v0.1.1
::set-output::prefix=pwned" \
    "INPUT_GO_VERSION=$(declared_default "$create_yml" go_version)" \
    "INPUT_USE_RELEASE_BINARY=$(declared_default "$create_yml" use_release_binary)" || rc=$?
  [ "$rc" -ne 0 ] || die "a kind_ocp_version containing a newline was accepted"
  grep -q 'kind_ocp_version may contain only' "$tw/logs/"*ver*Validate*.log \
    || die "the validation step failed without the expected kind_ocp_version refusal (see $tw/logs)"
  if grep -q 'pwned' "$tw/logs/"*ver*Validate*.log || grep -q 'v0.1.1' "$tw/logs/"*ver*Validate*.log; then
    die "the refused kind-ocp version was echoed to the log — a workflow-command injection surface:"$'\n'"$(cat "$tw/logs/"*ver*Validate*.log)"
  fi
  rc=0
  run_step create "Validate the inputs" "$tw" "-gover" \
    "INPUT_CONFIG=" \
    "INPUT_KIND_OCP_VERSION=$(declared_default "$create_yml" kind_ocp_version)" \
    "INPUT_GO_VERSION=1.27.4 ##[set-output name=pwned]x" \
    "INPUT_USE_RELEASE_BINARY=$(declared_default "$create_yml" use_release_binary)" || rc=$?
  [ "$rc" -ne 0 ] || die "a go_version carrying the legacy workflow-command introducer was accepted"
  grep -q 'go_version may contain only' "$tw/logs/"*gover*Validate*.log \
    || die "the validation step failed without the expected go_version refusal (see $tw/logs)"
  if grep -q 'pwned' "$tw/logs/"*gover*Validate*.log || grep -q '1.27.4' "$tw/logs/"*gover*Validate*.log; then
    die "the refused go_version was echoed to the log — a workflow-command injection surface:"$'\n'"$(cat "$tw/logs/"*gover*Validate*.log)"
  fi
  pass "kind_ocp_version and go_version are refused unless single tokens of the safe charset; the raw values never reach the log"

  # 8b. Negative: a kind_ocp_version that is a safe token but not one
  #     URL path (the token charset allows '/') is refused — the
  #     opt-in install path interpolates the tag into install.sh's
  #     download URL, so traversal or empty segments would address a
  #     different path than the tag names. Fixed message, never the
  #     raw value.
  rc=0
  run_step create "Validate the inputs" "$tw" "-tagshape" \
    "INPUT_CONFIG=" \
    "INPUT_KIND_OCP_VERSION=v0.4.4/../../evil" \
    "INPUT_GO_VERSION=$(declared_default "$create_yml" go_version)" \
    "INPUT_USE_RELEASE_BINARY=$(declared_default "$create_yml" use_release_binary)" || rc=$?
  [ "$rc" -ne 0 ] || die "a kind_ocp_version carrying path traversal was accepted"
  grep -q 'kind_ocp_version must be a release tag' "$tw/logs/"*tagshape*Validate*.log \
    || die "the validation step failed without the expected release-tag refusal (see $tw/logs)"
  if grep -q 'evil' "$tw/logs/"*tagshape*Validate*.log; then
    die "the refused tag was echoed to the log — a workflow-command injection surface:"$'\n'"$(cat "$tw/logs/"*tagshape*Validate*.log)"
  fi
  pass "a kind_ocp_version that is not one URL path is refused; the raw value never reaches the log"

  # 8c. Negative: the VERSION-file default resolution. An empty
  #     kind_ocp_version input resolves the bundled VERSION file, and
  #     a malformed file — missing, unreadable, blank, multiline,
  #     NUL-carrying, or carrying a second line — is a fixed refusal
  #     that never echoes the file's bytes, the same injection
  #     discipline as every input refusal, fired in the validate step
  #     before any tool runs. The multiline fixture carries a
  #     workflow-command payload to prove the refusal stays inert.
  local vw="$GATE_ROOT/smoke-versionfile"
  fresh_work "$vw"
  CURRENT_RUN_ID="$rid"
  rc=0
  GATE_ACTION_VERSION_FILE="$vw/no-such-VERSION"
  run_step create "Validate the inputs" "$vw" "-verfile-missing" \
    "INPUT_CONFIG=" "INPUT_KIND_OCP_VERSION=" \
    "INPUT_GO_VERSION=$(declared_default "$create_yml" go_version)" \
    "INPUT_USE_RELEASE_BINARY=$(declared_default "$create_yml" use_release_binary)" || rc=$?
  unset GATE_ACTION_VERSION_FILE
  [ "$rc" -ne 0 ] || die "the validation step accepted an empty kind_ocp_version with no readable VERSION file"
  grep -q 'the VERSION file bundled with this action is missing or unreadable' "$vw/logs/"*verfile-missing*Validate*.log \
    || die "the missing-file refusal did not use its fixed message (see $vw/logs)"
  printf 'v9.9.9-gate\n::set-output::prefix=pwned\n' >"$vw/VERSION"
  rc=0
  GATE_ACTION_VERSION_FILE="$vw/VERSION"
  run_step create "Validate the inputs" "$vw" "-verfile-multi" \
    "INPUT_CONFIG=" "INPUT_KIND_OCP_VERSION=" \
    "INPUT_GO_VERSION=$(declared_default "$create_yml" go_version)" \
    "INPUT_USE_RELEASE_BINARY=$(declared_default "$create_yml" use_release_binary)" || rc=$?
  unset GATE_ACTION_VERSION_FILE
  [ "$rc" -ne 0 ] || die "a multiline VERSION file was accepted"
  grep -q 'the VERSION file bundled with this action must carry exactly one release tag' "$vw/logs/"*verfile-multi*Validate*.log \
    || die "the multiline refusal did not use its fixed message (see $vw/logs)"
  if grep -q 'pwned' "$vw/logs/"*verfile-multi*Validate*.log || grep -q 'v9.9.9-gate' "$vw/logs/"*verfile-multi*Validate*.log; then
    die "the refused VERSION file content reached the log — a workflow-command injection surface:"$'\n'"$(cat "$vw/logs/"*verfile-multi*Validate*.log)"
  fi
  : >"$vw/VERSION"
  rc=0
  GATE_ACTION_VERSION_FILE="$vw/VERSION"
  run_step create "Validate the inputs" "$vw" "-verfile-blank" \
    "INPUT_CONFIG=" "INPUT_KIND_OCP_VERSION=" \
    "INPUT_GO_VERSION=$(declared_default "$create_yml" go_version)" \
    "INPUT_USE_RELEASE_BINARY=$(declared_default "$create_yml" use_release_binary)" || rc=$?
  unset GATE_ACTION_VERSION_FILE
  [ "$rc" -ne 0 ] || die "a blank VERSION file was accepted"
  grep -q 'the VERSION file bundled with this action is blank' "$vw/logs/"*verfile-blank*Validate*.log \
    || die "the blank refusal did not use its fixed message (see $vw/logs)"

  # A NUL byte the command substitution would silently drop.
  printf 'v9.9.9-nul\0\n' >"$vw/VERSION"
  rc=0
  GATE_ACTION_VERSION_FILE="$vw/VERSION"
  run_step create "Validate the inputs" "$vw" "-verfile-nul" \
    "INPUT_CONFIG=" "INPUT_KIND_OCP_VERSION=" \
    "INPUT_GO_VERSION=$(declared_default "$create_yml" go_version)" \
    "INPUT_USE_RELEASE_BINARY=$(declared_default "$create_yml" use_release_binary)" || rc=$?
  unset GATE_ACTION_VERSION_FILE
  [ "$rc" -ne 0 ] || die "a NUL-carrying VERSION file was accepted"
  grep -q 'a NUL byte is not part of one' "$vw/logs/"*verfile-nul*Validate*.log \
    || die "the NUL refusal did not use its fixed message (see $vw/logs)"

  # A second line the command substitution would silently strip.
  printf 'v9.9.9-extra\n\n' >"$vw/VERSION"
  rc=0
  GATE_ACTION_VERSION_FILE="$vw/VERSION"
  run_step create "Validate the inputs" "$vw" "-verfile-extraline" \
    "INPUT_CONFIG=" "INPUT_KIND_OCP_VERSION=" \
    "INPUT_GO_VERSION=$(declared_default "$create_yml" go_version)" \
    "INPUT_USE_RELEASE_BINARY=$(declared_default "$create_yml" use_release_binary)" || rc=$?
  unset GATE_ACTION_VERSION_FILE
  [ "$rc" -ne 0 ] || die "a VERSION file with a trailing blank line was accepted"
  grep -q 'no extra lines' "$vw/logs/"*verfile-extraline*Validate*.log \
    || die "the extra-line refusal did not use its fixed message (see $vw/logs)"

  # A CR the trailing-LF trim would hide behind.
  printf 'v9.9.9-cr\r\n' >"$vw/VERSION"
  rc=0
  GATE_ACTION_VERSION_FILE="$vw/VERSION"
  run_step create "Validate the inputs" "$vw" "-verfile-crlf" \
    "INPUT_CONFIG=" "INPUT_KIND_OCP_VERSION=" \
    "INPUT_GO_VERSION=$(declared_default "$create_yml" go_version)" \
    "INPUT_USE_RELEASE_BINARY=$(declared_default "$create_yml" use_release_binary)" || rc=$?
  unset GATE_ACTION_VERSION_FILE
  [ "$rc" -ne 0 ] || die "a CRLF VERSION file was accepted"
  grep -q 'no CR or LF inside' "$vw/logs/"*verfile-crlf*Validate*.log \
    || die "the CR refusal did not use its fixed message (see $vw/logs)"
  if grep -q 'v9.9.9' "$vw/logs/"*verfile-nul*Validate*.log "$vw/logs/"*verfile-extraline*Validate*.log "$vw/logs/"*verfile-crlf*Validate*.log; then
    die "the refused VERSION file content reached the log — a workflow-command injection surface:"$'\n'"$(cat "$vw/logs/"*verfile-*.log)"
  fi

  # An explicit override ending in LF: the guards must see the raw
  # value before the command substitution strips it. The fixture
  # file is valid, so a fall-through to the file path would exit 0
  # and a stripped-LF acceptance would exit 0 — only the refusal on
  # the raw value fails the step.
  printf 'v9.8.7-resolve\n' >"$vw/VERSION"
  rc=0
  GATE_ACTION_VERSION_FILE="$vw/VERSION"
  run_step create "Validate the inputs" "$vw" "-override-lf" \
    "INPUT_CONFIG=" "INPUT_KIND_OCP_VERSION=v9.9.9-override
" \
    "INPUT_GO_VERSION=$(declared_default "$create_yml" go_version)" \
    "INPUT_USE_RELEASE_BINARY=$(declared_default "$create_yml" use_release_binary)" || rc=$?
  unset GATE_ACTION_VERSION_FILE
  [ "$rc" -ne 0 ] || die "an explicit kind_ocp_version ending in a newline was accepted"
  grep -q 'kind_ocp_version may contain only' "$vw/logs/"*override-lf*Validate*.log \
    || die "the trailing-LF override did not hit the version-token refusal (see $vw/logs)"
  if grep -q 'v9.9.9-override' "$vw/logs/"*override-lf*Validate*.log; then
    die "the refused override was echoed to the log — a workflow-command injection surface:"$'\n'"$(cat "$vw/logs/"*override-lf*Validate*.log)"
  fi
  pass "an empty kind_ocp_version resolves the bundled VERSION file; missing, blank, multiline, NUL-carrying, and extra-line files and a trailing-LF override are refused without the raw bytes reaching the log"

  rc=0
  run_step create "Validate the inputs" "$tw" "-release-bool" \
    "INPUT_CONFIG=" \
    "INPUT_KIND_OCP_VERSION=$(declared_default "$create_yml" kind_ocp_version)" \
    "INPUT_GO_VERSION=$(declared_default "$create_yml" go_version)" \
    "INPUT_USE_RELEASE_BINARY=maybe" || rc=$?
  [ "$rc" -ne 0 ] || die "use_release_binary accepted a non-boolean value"
  grep -q 'use_release_binary must be true or false' "$tw/logs/"*-release-bool*Validate*.log \
    || die "the boolean input refusal did not use its fixed error message"
  pass "use_release_binary accepts only true or false"

  # 9. Negative: delete's validation step refuses a multiline
  #     prefix and a multiline state_root before kind-ocp runs.
  #     kind-ocp prints the state root unquoted (`state cleared
  #     under <root>`) and os errors carry paths verbatim.
  rc=0
  run_step delete "Validate the inputs" "$tw" "-delpfx" \
    "INPUT_PREFIX=ko-inject
::set-output::prefix=pwned" "INPUT_STATE_ROOT=" \
    "INPUT_KIND_OCP_VERSION=$(declared_default "$delete_yml" kind_ocp_version)" \
    "INPUT_GO_VERSION=$(declared_default "$delete_yml" go_version)" \
    "INPUT_USE_RELEASE_BINARY=$(declared_default "$delete_yml" use_release_binary)" || rc=$?
  [ "$rc" -ne 0 ] || die "delete accepted a prefix containing a newline"
  grep -q 'prefix must be a single line' "$tw/logs/"*delpfx*Validate*.log \
    || die "delete failed without the expected prefix refusal (see $tw/logs)"
  if grep -q 'pwned' "$tw/logs/"*delpfx*Validate*.log || grep -q 'ko-inject' "$tw/logs/"*delpfx*Validate*.log; then
    die "the refused delete prefix was echoed to the log — a workflow-command injection surface:"$'\n'"$(cat "$tw/logs/"*delpfx*Validate*.log)"
  fi
  rc=0
  run_step delete "Validate the inputs" "$tw" "-delroot" \
    "INPUT_PREFIX=delguard" "INPUT_STATE_ROOT=$tw/root-a
::set-output::state_root=pwned" \
    "INPUT_KIND_OCP_VERSION=$(declared_default "$delete_yml" kind_ocp_version)" \
    "INPUT_GO_VERSION=$(declared_default "$delete_yml" go_version)" \
    "INPUT_USE_RELEASE_BINARY=$(declared_default "$delete_yml" use_release_binary)" || rc=$?
  [ "$rc" -ne 0 ] || die "delete accepted a state_root containing a newline"
  grep -q 'state_root must be a single line' "$tw/logs/"*delroot*Validate*.log \
    || die "delete failed without the expected state_root refusal (see $tw/logs)"
  if grep -q 'pwned' "$tw/logs/"*delroot*Validate*.log || grep -q 'root-a' "$tw/logs/"*delroot*Validate*.log; then
    die "the refused delete state_root was echoed to the log — a workflow-command injection surface:"$'\n'"$(cat "$tw/logs/"*delroot*Validate*.log)"
  fi
  pass "delete's validation step refuses a multiline prefix and a multiline state_root; the raw values never reach the log"

  # 10. The log wrappers, unit level against the REAL lib. The
  #     marker payload carries every shape the old sanitizer
  #     missed: the Unicode whitespace the runner's TrimStart
  #     strips but sed's POSIX [[:space:]] does not match (U+0085
  #     NEL at a bare-CR boundary — the exact review-round-7
  #     finding — plus NBSP, U+2028, U+202F, and an ideographic
  #     space), ASCII leading whitespace, and the culture-sensitive
  #     legacy shapes (a soft hyphen U+00AD, ignorable in .NET's
  #     culture-sensitive IndexOf, joining the '#'s). The markers
  #     are harmless (set-output / add-mask text that would have
  #     to be parsed as commands to matter); the assertions are on
  #     shape, not on damage. The expected log is authored BY HAND
  #     from the payload — CR split into its own line, every '#'
  #     backslash-escaped, every line prefixed — and compared
  #     byte-exact (cmp), so the probe shares no machinery with
  #     the sanitizer: a gap inside the character classes either
  #     side uses cannot hide, and any deviation (a missed line, a
  #     dropped escape, one byte) fails. Both wrappers are held to
  #     it, with the tool's exit status surviving the pipe and
  #     ko_capture_tool keeping captured stdout raw.
  local payload="$GATE_ROOT/marker-payload" expected="$GATE_ROOT/marker-expected" lw="$GATE_ROOT/smoke-lib"
  write_marker_fixtures "$payload" "$expected"
  fresh_work "$lw"
  (
    source "$OPERATIVE_ACTIONS/lib.sh"
    llog="$(mktemp "$lw/wrapped.XXXXXXXX")"
    lrc=0
    ko_run_tool bash -c 'cat "$1"; exit 3' bash "$payload" \
      >"$llog" 2>&1 || lrc=$?
    [ "$lrc" -eq 3 ] || { echo "FAIL: ko_run_tool lost the tool's exit status (got $lrc)"; exit 1; }
    cmp -s "$llog" "$expected" \
      || { echo "FAIL: the streamed log is not the exact neutralized payload: $(cmp "$llog" "$expected" 2>&1 || true)"; exit 1; }
    lcaperr="$(mktemp "$lw/capture-stderr.XXXXXXXX")"
    lrc=0
    lcap="$(ko_capture_tool bash -c 'printf "raw stdout line\n"; cat "$1" >&2; exit 4' bash "$payload" 2>"$lcaperr")" || lrc=$?
    [ "$lrc" -eq 4 ] || { echo "FAIL: ko_capture_tool lost the tool's exit status (got $lrc)"; exit 1; }
    [ "$lcap" = "raw stdout line" ] \
      || { echo "FAIL: ko_capture_tool mangled captured stdout (it is data, not log): $lcap"; exit 1; }
    cmp -s "$lcaperr" "$expected" \
      || { echo "FAIL: the replayed stderr is not the exact neutralized payload: $(cmp "$lcaperr" "$expected" 2>&1 || true)"; exit 1; }
  ) || die "the log wrappers failed their unit-level checks (messages above)"
  pass "log wrappers: the marker payload (Unicode whitespace, CR boundary, culture-ignorable legacy shapes) neutralizes to the hand-authored expected log byte-exact on both log paths; statuses preserved; captured stdout raw"

  # 11. The sanitizer, step level with harmless markers: a fake
  #     kind-ocp whose diagnostics emit the full marker payload
  #     (modeling a config-file parse error quoting
  #     attacker-controlled content — the Unicode-whitespace
  #     modern-introducer shapes, the bare-CR boundary, and the
  #     culture-ignorable legacy shapes) runs through the REAL
  #     create step; the step succeeds, its log is byte-exact the
  #     hand-authored neutralized payload, and nothing reaches
  #     GITHUB_OUTPUT. The fixture rides along under a fixed
  #     relative name in the step's working directory, and the
  #     fake's source is a QUOTED heredoc: no gate path is ever
  #     baked into shell source, so a scratch root whose own path
  #     contains a literal '$' cannot bend the fake at execution,
  #     and a failed cat fails the fake (exit 9) instead of
  #     hiding behind the scripted exit status.
  local mw="$GATE_ROOT/smoke-markers" fakekc mlog mout
  fresh_work "$mw"
  CURRENT_RUN_ID="$rid"
  fakekc="$mw/fakebin"
  mkdir -p "$fakekc"
  cp "$payload" "$mw/marker-payload"
  cat >"$fakekc/kind-ocp" <<'FAKE_KO'
#!/usr/bin/env bash
# Harmless-marker kind-ocp stand-in: cats the marker payload from
# the step's working directory (every Unicode-whitespace
# modern-introducer shape, the bare-CR boundary, and the
# culture-sensitive legacy shapes). Exit status is scriptable; a
# missing payload fails the fake instead of masquerading as
# success.
cat ./marker-payload || exit 9
exit "${KO_FAKE_KIND_OCP_EXIT:-0}"
FAKE_KO
  chmod +x "$fakekc/kind-ocp"
  GATE_PATH_PREPEND="$fakekc"
  run_step create "Create the clusters" "$mw" "-markers" \
    "INPUT_COUNT=" "INPUT_PROFILE=" "INPUT_CONFIG=" \
    "KIND_OCP_ACTION_PREFIX=markerprobe" \
    "KIND_OCP_ACTION_STATE_ROOT=$mw/runner-temp/kind-ocp" \
    || die "the create step failed while running the marker-emitting fake kind-ocp (see the step log above)"
  unset GATE_PATH_PREPEND
  mlog="$mw/logs/-markersCreate_the_clusters.log"
  mout="$mw/step-outputs/Create_the_clusters.output"
  cmp -s "$mlog" "$expected" \
    || die "the create step's log is not the exact neutralized payload: $(cmp "$mlog" "$expected" 2>&1 || true)"
  [ ! -s "$mout" ] \
    || die "the create step wrote output directives while running the fake kind-ocp:"$'\n'"$(cat "$mout")"
  pass "tool diagnostics stay inert through the create step: the step log is byte-exact the hand-authored neutralized payload; nothing written to GITHUB_OUTPUT"

  # 12. Tool exit statuses survive the sanitizer at step level: the
  #     fake kind-ocp exits 3, and the create step fails with 3.
  rc=0
  KO_FAKE_KIND_OCP_EXIT=3
  export KO_FAKE_KIND_OCP_EXIT
  GATE_PATH_PREPEND="$fakekc"
  run_step create "Create the clusters" "$mw" "-status" \
    "INPUT_COUNT=" "INPUT_PROFILE=" "INPUT_CONFIG=" \
    "KIND_OCP_ACTION_PREFIX=markerprobe" \
    "KIND_OCP_ACTION_STATE_ROOT=$mw/runner-temp/kind-ocp" || rc=$?
  unset GATE_PATH_PREPEND KO_FAKE_KIND_OCP_EXIT
  [ "$rc" -eq 3 ] \
    || die "the create step reported exit $rc for a tool exiting 3 — the sanitizer pipe swallowed the status"
  pass "a tool's non-zero exit survives the sanitizer (step exit 3 for a tool exiting 3)"

  # 13. Negative: the Emit step's clusters-file allocation fails the
  #     same fixed-message way, and its mktemp stand-in is REALISTIC:
  #     the real mktemp writes a path diagnostic to stderr before
  #     exiting non-zero, and the step must DISCARD that stderr
  #     (2>/dev/null in the action), so the log carries the fixed
  #     message only. A kind-ocp stand-in lists nothing, so the step
  #     reaches the allocation with json='{}' and the failure
  #     publishes no directive.
  local ew="$GATE_ROOT/smoke-emit-allocfail" ebin
  fresh_work "$ew"
  CURRENT_RUN_ID="$rid"
  ebin="$ew/fakebin"
  mkdir -p "$ebin"
  cat >"$ebin/kind-ocp" <<'FAKE_KO_LIST'
#!/usr/bin/env bash
# Emit-step kind-ocp stand-in: list prints the table header only.
printf 'NAME READY STATUS\n'
FAKE_KO_LIST
  cat >"$ebin/mktemp" <<'FAKE_MKTEMP_EMIT'
#!/usr/bin/env bash
# Realistic mktemp stand-in: only the clusters-file allocation
# fails — with the path diagnostic the real mktemp writes to stderr
# before exiting non-zero — while every other mktemp call (the
# lib's stderr-capture files) delegates to the real binary, so the
# probe fails the step exactly where the action's own allocation
# sits.
case "${1:-}" in
  *kind-ocp-clusters*)
    echo "mktemp: mkstemp failed on $1: Permission denied" >&2
    exit 1
    ;;
esac
exec "${KO_REAL_MKTEMP:?KO_REAL_MKTEMP is not set}" "$@"
FAKE_MKTEMP_EMIT
  chmod +x "$ebin/kind-ocp" "$ebin/mktemp"
  rc=0
  KO_REAL_MKTEMP="$(command -v mktemp)"
  export KO_REAL_MKTEMP
  GATE_PATH_PREPEND="$ebin"
  run_step create "Emit the clusters output" "$ew" "-emitalloc" \
    "INPUT_CONFIG=" \
    "KIND_OCP_ACTION_PREFIX=emitalloc" \
    "KIND_OCP_ACTION_STATE_ROOT=$ew/runner-temp/kind-ocp" || rc=$?
  unset GATE_PATH_PREPEND KO_REAL_MKTEMP
  [ "$rc" -ne 0 ] || die "the Emit step survived a failing clusters-file allocator"
  grep -q 'internal error: could not create the clusters file' "$ew/logs/"*emitalloc*Emit*.log \
    || die "the Emit-step allocation failure failed without the fixed message (see $ew/logs)"
  if grep -q 'mkstemp failed' "$ew/logs/"*emitalloc*Emit*.log; then
    die "mktemp's own stderr reached the Emit step's log — the step must discard it (see $ew/logs)"
  fi
  [ ! -s "$ew/step-outputs/clusters.output" ] \
    || die "the failed Emit step still published output directives:"$'\n'"$(cat "$ew/step-outputs/clusters.output")"
  pass "a failing clusters-file allocator fails the Emit step with the fixed message; mktemp's own stderr is discarded; nothing published"

  # 14. delete enforces its required prefix through its own mapping.
  local dlw="$GATE_ROOT/smoke-delete"
  fresh_work "$dlw"
  CURRENT_RUN_ID="$rid"
  rc=0
  run_step delete "Delete the clusters" "$dlw" "-noprefix" \
    "INPUT_PREFIX=" "INPUT_STATE_ROOT=" || rc=$?
  [ "$rc" -ne 0 ] || die "delete ran without its required prefix"
  grep -q 'prefix input is required' "$dlw/logs/"*Delete*.log \
    || die "delete failed without the expected required-prefix error (see $dlw/logs)"
  pass "delete refuses a missing prefix (required input enforced through the mapping)"

  # 14. The install step's branch contract, executable on BOTH
  #     actions' real step scripts: the default installs from source
  #     (only go runs), the opt-in installs only through the
  #     repository's install.sh (which checksum-verifies against a
  #     local file:// fixture release tree), and a corrupted asset
  #     fails the step without any go fallback and without publishing
  #     GITHUB_PATH. A recording go stand-in and a recording sh
  #     stand-in sit on PATH: the markers are the proof of which
  #     installer each branch invoked, and the sh stand-in restores
  #     the fixture base the step itself clears (install.sh's
  #     KIND_OCP_INSTALL_BASE test hook) before exec'ing the real sh
  #     on the real installer — and records a leak if the step failed
  #     to clear an ambient base — so the platform mapping, exact-tag
  #     URLs, and checksum gate under test stay the repository's own
  #     code. Platform, pin, and manifest behavior live in
  #     tools/release/install_test.go.
  local fiw fdir fakes tag="v9.8.7" fpayload fos farch fasset
  local iw mgod msh bin rc=0
  case "$(uname -s)" in Darwin) fos=darwin ;; Linux) fos=linux ;; *) die "the install probe needs Darwin or Linux" ;; esac
  case "$(uname -m)" in x86_64) farch=amd64 ;; arm64 | aarch64) farch=arm64 ;; *) die "the install probe needs a published architecture" ;; esac
  fasset="kind-ocp-$fos-$farch"
  fiw="$GATE_ROOT/smoke-install-branch"
  fdir="$fiw/releases/download/$tag"
  mkdir -p "$fdir"
  fpayload="install-fixture kind-ocp $tag $fasset"$'\n'
  printf '%s' "$fpayload" >"$fdir/$fasset"
  if command -v sha256sum >/dev/null 2>&1; then
    printf '%s  %s\n' "$(sha256sum "$fdir/$fasset" | awk '{print $1}')" "$fasset" >"$fdir/SHA256SUMS"
  else
    printf '%s  %s\n' "$(shasum -a 256 "$fdir/$fasset" | awk '{print $1}')" "$fasset" >"$fdir/SHA256SUMS"
  fi
  fakes="$fiw/fakebin"
  mkdir -p "$fakes"
  cat >"$fakes/go" <<'FAKE_GO'
#!/usr/bin/env bash
# Recording go stand-in: its marker is the probe's only proof of a
# source-install invocation, so a fallback after a verification
# failure cannot hide.
printf '%s\n' "$*" >>"${KO_GO_STUB_MARKER:?KO_GO_STUB_MARKER is not set}"
exit "${KO_FAKE_GO_EXIT:-0}"
FAKE_GO
  cat >"$fakes/sh" <<'FAKE_SH'
#!/bin/sh
# Recording sh stand-in. The step under test clears the fixture base
# install.sh would read, so it is restored here before exec'ing the
# real sh on the real installer: the download and its checksum gate
# stay the repository's own code, only the release host is a fixture.
# A leak line records that the step did NOT clear the base — an
# ambient value from the calling workflow must not redirect the
# download.
printf '%s\n' "$*" >>"${KO_SH_STUB_MARKER:?KO_SH_STUB_MARKER is not set}"
[ -z "${KIND_OCP_INSTALL_BASE:-}" ] || printf 'leaked base\n' >>"${KO_SH_STUB_MARKER}"
KIND_OCP_INSTALL_BASE="${STEP_TEST_FIXTURE_BASE:?STEP_TEST_FIXTURE_BASE is not set}" \
  exec /bin/sh "$@"
FAKE_SH
  chmod +x "$fakes/go" "$fakes/sh"
  export STEP_TEST_FIXTURE_BASE="file://$fiw/releases"
  for action in create delete; do
    # Default: only go runs, with the pinned module, and the bin dir
    # is published.
    iw="$GATE_ROOT/smoke-install-$action-default"
    fresh_work "$iw"
    mgod="$iw/go-invoked" msh="$iw/sh-invoked"
    export KO_GO_STUB_MARKER="$mgod" KO_SH_STUB_MARKER="$msh"
    CURRENT_RUN_ID="$rid"
    rc=0
    GATE_PATH_PREPEND="$fakes"
    run_step "$action" "Install kind-ocp" "$iw" "-install-default" \
      "INPUT_KIND_OCP_VERSION=v0.4.4" "INPUT_USE_RELEASE_BINARY=false" || rc=$?
    unset GATE_PATH_PREPEND
    [ "$rc" -eq 0 ] || die "the default install step failed (see $iw/logs)"
    [ -s "$mgod" ] || die "the default branch never invoked go"
    grep -Fq -- 'install github.com/stackrox/kind-ocp/cmd/kind-ocp@v0.4.4' "$mgod" \
      || die "the default branch's go invocation did not carry the pinned module: $(cat "$mgod")"
    [ ! -e "$msh" ] || die "the default branch invoked the release installer"
    [ "$(cat "$iw/github-path")" = "$iw/runner-temp/kind-ocp-bin" ] \
      || die "the default branch did not publish exactly the bin dir: $(cat "$iw/github-path")"

    # Opt-in: only install.sh runs — tag and bin dir pinned on it,
    # ambient base cleared — and it installs the checksum-verified
    # fixture binary into the published bin dir.
    iw="$GATE_ROOT/smoke-install-$action-release"
    fresh_work "$iw"
    mgod="$iw/go-invoked" msh="$iw/sh-invoked"
    export KO_GO_STUB_MARKER="$mgod" KO_SH_STUB_MARKER="$msh" KIND_OCP_INSTALL_BASE="ambient-poison-base"
    KO_FAKE_GO_EXIT=44
    export KO_FAKE_GO_EXIT
    rc=0
    GATE_PATH_PREPEND="$fakes"
    run_step "$action" "Install kind-ocp" "$iw" "-install-release" \
      "INPUT_KIND_OCP_VERSION=$tag" "INPUT_USE_RELEASE_BINARY=true" || rc=$?
    unset GATE_PATH_PREPEND KO_FAKE_GO_EXIT KIND_OCP_INSTALL_BASE
    [ "$rc" -eq 0 ] || die "the opt-in install step failed against the fixture (see $iw/logs)"
    [ -s "$msh" ] || die "the opt-in branch never invoked the release installer"
    grep -Fq -- "--version $tag" "$msh" \
      || die "the opt-in branch did not pin the tag on install.sh: $(cat "$msh")"
    grep -Fq -- "--bin-dir $iw/runner-temp/kind-ocp-bin" "$msh" \
      || die "the opt-in branch did not pin the bin dir on install.sh: $(cat "$msh")"
    if grep -q 'leaked base' "$msh"; then
      die "the opt-in branch let an ambient KIND_OCP_INSTALL_BASE reach the installer"
    fi
    [ ! -e "$mgod" ] || die "the opt-in branch invoked go"
    [ "$(cat "$iw/github-path")" = "$iw/runner-temp/kind-ocp-bin" ] \
      || die "the opt-in branch did not publish exactly the bin dir: $(cat "$iw/github-path")"
    bin="$iw/runner-temp/kind-ocp-bin/kind-ocp"
    [ -x "$bin" ] || die "the verified binary was not installed executable"
    cmp -s "$bin" "$fdir/$fasset" \
      || die "the installed bytes are not the checksum-verified fixture asset"

    # Corrupted asset: the step fails, nothing is installed, go is
    # never invoked, and GITHUB_PATH is never written.
    printf 'tampered asset bytes that cannot verify\n' >"$fdir/$fasset"
    iw="$GATE_ROOT/smoke-install-$action-corrupt"
    fresh_work "$iw"
    mgod="$iw/go-invoked" msh="$iw/sh-invoked"
    export KO_GO_STUB_MARKER="$mgod" KO_SH_STUB_MARKER="$msh" KIND_OCP_INSTALL_BASE="ambient-poison-base"
    KO_FAKE_GO_EXIT=44
    export KO_FAKE_GO_EXIT
    rc=0
    GATE_PATH_PREPEND="$fakes"
    run_step "$action" "Install kind-ocp" "$iw" "-install-corrupt" \
      "INPUT_KIND_OCP_VERSION=$tag" "INPUT_USE_RELEASE_BINARY=true" || rc=$?
    unset GATE_PATH_PREPEND KO_FAKE_GO_EXIT KIND_OCP_INSTALL_BASE
    [ "$rc" -ne 0 ] || die "a corrupted release asset installed successfully"
    grep -q 'checksum mismatch' "$iw/logs/"*install-corrupt*Install*.log \
      || die "the corrupted run's failure does not name the checksum mismatch (see $iw/logs)"
    [ -s "$msh" ] || die "the corrupted run never invoked the release installer"
    [ ! -e "$mgod" ] || die "the failed verification fell back to go install"
    [ ! -s "$iw/github-path" ] \
      || die "the failed verification still published GITHUB_PATH: $(cat "$iw/github-path")"
    [ ! -e "$iw/runner-temp/kind-ocp-bin/kind-ocp" ] \
      || die "a binary was installed despite the checksum mismatch"
    # Restore the verifying asset for the next action's runs.
    printf '%s' "$fpayload" >"$fdir/$fasset"

    # Default resolution: an EMPTY kind_ocp_version input resolves the
    # fixture VERSION file (a deliberately different tag), and the
    # resolved tag drives both install branches.
    printf '%s\n' "$tag" >"$fiw/VERSION-fixture"
    iw="$GATE_ROOT/smoke-install-$action-resolve-src"
    fresh_work "$iw"
    mgod="$iw/go-invoked" msh="$iw/sh-invoked"
    export KO_GO_STUB_MARKER="$mgod" KO_SH_STUB_MARKER="$msh"
    CURRENT_RUN_ID="$rid"
    rc=0
    GATE_PATH_PREPEND="$fakes"
    GATE_ACTION_VERSION_FILE="$fiw/VERSION-fixture"
    run_step "$action" "Install kind-ocp" "$iw" "-install-resolve-src" \
      "INPUT_KIND_OCP_VERSION=" "INPUT_USE_RELEASE_BINARY=false" || rc=$?
    unset GATE_PATH_PREPEND GATE_ACTION_VERSION_FILE
    [ "$rc" -eq 0 ] || die "the source install failed on a resolved empty input (see $iw/logs)"
    [ -s "$mgod" ] || die "the resolved source install never invoked go"
    grep -Fq -- "install github.com/stackrox/kind-ocp/cmd/kind-ocp@$tag" "$mgod" \
      || die "go did not carry the version resolved from the fixture VERSION file: $(cat "$mgod")"
    [ ! -e "$msh" ] || die "the source branch invoked the release installer"
    [ "$(cat "$iw/github-path")" = "$iw/runner-temp/kind-ocp-bin" ] \
      || die "the resolved source install did not publish exactly the bin dir: $(cat "$iw/github-path")"

    iw="$GATE_ROOT/smoke-install-$action-resolve-rel"
    fresh_work "$iw"
    mgod="$iw/go-invoked" msh="$iw/sh-invoked"
    export KO_GO_STUB_MARKER="$mgod" KO_SH_STUB_MARKER="$msh" KIND_OCP_INSTALL_BASE="ambient-poison-base"
    KO_FAKE_GO_EXIT=44
    export KO_FAKE_GO_EXIT
    rc=0
    GATE_PATH_PREPEND="$fakes"
    GATE_ACTION_VERSION_FILE="$fiw/VERSION-fixture"
    run_step "$action" "Install kind-ocp" "$iw" "-install-resolve-rel" \
      "INPUT_KIND_OCP_VERSION=" "INPUT_USE_RELEASE_BINARY=true" || rc=$?
    unset GATE_PATH_PREPEND GATE_ACTION_VERSION_FILE KO_FAKE_GO_EXIT KIND_OCP_INSTALL_BASE
    [ "$rc" -eq 0 ] || die "the opt-in install failed on a resolved empty input (see $iw/logs)"
    [ -s "$msh" ] || die "the resolved opt-in branch never invoked the release installer"
    grep -Fq -- "--version $tag" "$msh" \
      || die "install.sh did not carry the version resolved from the fixture VERSION file: $(cat "$msh")"
    grep -Fq -- "--bin-dir $iw/runner-temp/kind-ocp-bin" "$msh" \
      || die "the resolved opt-in branch did not pin the bin dir on install.sh: $(cat "$msh")"
    [ ! -e "$mgod" ] || die "the resolved opt-in branch invoked go"
    bin="$iw/runner-temp/kind-ocp-bin/kind-ocp"
    [ -x "$bin" ] || die "the resolved release binary was not installed executable"
    cmp -s "$bin" "$fdir/$fasset" \
      || die "the resolved install's bytes are not the checksum-verified fixture asset"
  done
  unset KO_GO_STUB_MARKER KO_SH_STUB_MARKER STEP_TEST_FIXTURE_BASE
  pass "install step branch contract (both actions): default invokes only go; opt-in invokes only install.sh with tag and bin dir pinned and the ambient base cleared; a corrupted asset fails without go fallback or GITHUB_PATH; an empty kind_ocp_version resolves the fixture VERSION file through both branches"
}

gate_e2e() {
  local work="$GATE_ROOT/e2e" rid="${RUN_ID}1"
  echo "=== e2e: create 2 full-profile clusters through the create action's own scripts (default inputs)"
  run_create_action "$work" "$rid" \
    || die "the create action failed (see the step log above)"
  pass "the create action ran clean (scope, install, create, emit, verify) with default inputs"

  export PATH="$(gate_path "$work")"

  # The action's outputs, read from the step output files the
  # asserted outputs: section maps: prefix/state_root from the scope
  # step's own file, clusters from the clusters step's.
  local prefix state_root clusters
  prefix="$(github_output_get "$work/step-outputs/scope.output" prefix)"
  state_root="$(github_output_get "$work/step-outputs/scope.output" state_root)"
  clusters="$(github_output_get "$work/step-outputs/clusters.output" clusters)"

  # Acceptance C, first half: the scope step emitted prefix and
  # state_root into ITS OWN output file — exactly what a consumer's
  # steps.scope.outputs.* reads — and clusters exists only in the
  # clusters step's file.
  [[ "$prefix" =~ ^ko-$rid-[0-9a-f]{16}$ ]] \
    || die "default prefix not derived from the run id plus a per-invocation component: '$prefix'"
  [ "$state_root" = "$work/runner-temp/kind-ocp" ] || die "unexpected default state root: '$state_root'"
  [ -z "$(github_output_get "$work/step-outputs/scope.output" clusters)" ] \
    || die "the scope step emitted a clusters directive"
  pass "prefix/state_root are the scope step's own outputs; clusters is the clusters step's"

  # Acceptance B: the output contract. Exactly 2 clusters proves the
  # ambient KIND_OCP_COUNT=7 planted around every step is inert.
  jq -e . >/dev/null <<<"$clusters" || die "clusters output is not valid JSON"
  [ "$(jq 'length' <<<"$clusters")" = 2 ] \
    || die "expected 2 clusters (ambient KIND_OCP_COUNT=7 must be neutralized), got $(jq 'length' <<<"$clusters")"
  jq -e 'to_entries | all(.value | (keys | sort) == ["context", "kubeconfig"])' <<<"$clusters" >/dev/null \
    || die "clusters values carry more than the two documented keys"
  if grep -Eq 'client-certificate-data|client-key-data|token:' <<<"$clusters"; then
    die "credential-looking content in the clusters output"
  fi
  local listed
  listed="$(kind-ocp list --config '' --prefix "$prefix" --state-root "$state_root" | awk 'NR>1 {print $1}' | sort)"
  [ "$listed" = "$(jq -r 'keys[]' <<<"$clusters" | sort)" ] || die "clusters keys differ from kind-ocp list names"
  local name kc ctx kcout nodes total ready
  for name in $(jq -r 'keys[]' <<<"$clusters"); do
    kc="$(jq -r --arg n "$name" '.[$n].kubeconfig' <<<"$clusters")"
    ctx="$(jq -r --arg n "$name" '.[$n].context' <<<"$clusters")"
    [ "$ctx" = "kind-$name" ] || die "context for $name is '$ctx', expected kind-$name"
    kcout="$(kind-ocp kubeconfig --config '' --prefix "$prefix" --state-root "$state_root" "$name")"
    [ "$kc" = "$kcout" ] || die "kubeconfig path for $name differs from kind-ocp kubeconfig output"
    test -f "$kc" || die "kubeconfig file missing for $name: $kc"
    nodes="$(kubectl --kubeconfig "$kc" --context "$ctx" get nodes --no-headers)"
    total="$(wc -l <<<"$nodes" | tr -d '[:space:]')"
    ready="$(awk '$2 == "Ready"' <<<"$nodes" | wc -l | tr -d '[:space:]')"
    [ "$total" -gt 0 ] || die "no nodes reported for $name"
    [ "$ready" -eq "$total" ] || die "nodes not all Ready on $name ($ready/$total)"
  done
  pass "output contract holds: JSON valid, 2 clusters, keys == list, paths == kubeconfig, contexts serve Ready nodes"

  # Acceptance D: no kubeconfig credential material in outputs or
  # logs; the planted ambient GOBIN stayed unused.
  if grep -RE 'client-certificate-data|client-key-data' "$work/logs" "$work/step-outputs"; then
    die "kubeconfig credential material leaked into step logs or outputs"
  fi
  pass "no kubeconfig credential material in step logs or outputs"
  assert_gobin_unused

  # Acceptance D: verify's non-zero exit propagates. Sabotage the
  # node-labels check (drop the master label from one node), re-run
  # just the verify step, and require the step to fail.
  echo "=== e2e: sabotage a verify check, then prove the failure propagates"
  local node rc=0 config
  name="$(jq -r 'keys[0]' <<<"$clusters")"
  kc="$(jq -r --arg n "$name" '.[$n].kubeconfig' <<<"$clusters")"
  node="$(kubectl --kubeconfig "$kc" --context "kind-$name" get nodes -o name | head -1 | cut -d/ -f2)"
  kubectl --kubeconfig "$kc" --context "kind-$name" label node "$node" node-role.kubernetes.io/master- >/dev/null
  config="$(declared_default "$CREATE_YML" config)"
  CURRENT_RUN_ID="$rid"
  run_step create "Verify the clusters" "$work" "-rerun" \
    "INPUT_CONFIG=$config" \
    "KIND_OCP_ACTION_PREFIX=$prefix" "KIND_OCP_ACTION_STATE_ROOT=$state_root" || rc=$?
  [ "$rc" -ne 0 ] || die "the verify step did not fail after the sabotage"
  grep -q 'FAIL' "$work/logs/"*rerun*Verify*.log || die "the re-run verify log shows no FAIL line"
  pass "verify's non-zero exit propagates (step exit $rc with a FAIL line)"

  echo "=== e2e: delete through the delete action's own scripts"
  run_delete_action "$GATE_ROOT/e2e-delete" "$prefix" "$state_root"
  assert_clean "$work" "$prefix" "$state_root"
}

gate_failure() {
  local work="$GATE_ROOT/failure" rid="${RUN_ID}2"
  echo "=== failure: kill a create mid-run; delete must refuse the half-created prefix, then --recover must clean it"
  # Backgrounded in its own process group (set -m), so the kill
  # below reaches exactly the run this gate started — nothing else
  # on the daemon that happens to match a kind-ocp command line.
  set -m
  (
    run_create_action "$work" "$rid" "profile=minimal"
  ) &
  local pid=$!
  # The scope step (first of the run) resolves the invocation-
  # unique default prefix — not predictable from the run id alone
  # — so read it from the scope step's own output file once it
  # appears, then wait on that prefix's containers.
  local prefix waited=0 names
  while :; do
    if [ -s "$work/step-outputs/scope.output" ]; then
      prefix="$(github_output_get "$work/step-outputs/scope.output" prefix)"
      if [ -n "$prefix" ]; then break; fi
    fi
    sleep 2
    waited=$((waited + 2))
    if [ "$waited" -ge 300 ]; then
      kill -9 -- "-$pid" 2>/dev/null || true
      die "the scope step never exposed a prefix (waited ${waited}s)"
    fi
  done
  # Let the run get underway: wait for cluster 2's node container
  # (the concurrent wave), then kill the run the way a cancelled job
  # dies. Docker's listing is captured first: a Docker failure must
  # fail the gate, not read as "not yet".
  waited=0
  while :; do
    names="$(docker ps -a --format '{{.Names}}')" \
      || { kill -9 -- "-$pid" 2>/dev/null || true; die "docker ps failed while waiting for ${prefix}-2"; }
    grep -q "^${prefix}-2" <<<"$names" && break
    sleep 5
    waited=$((waited + 5))
    if [ "$waited" -ge 900 ]; then
      kill -9 -- "-$pid" 2>/dev/null || true
      die "cluster 2's container never appeared under $prefix (waited ${waited}s)"
    fi
  done
  kill -9 -- "-$pid" 2>/dev/null || kill -9 "$pid" 2>/dev/null || true
  wait "$pid" 2>/dev/null || true
  set +m
  pass "create killed mid-run (after cluster 2's container appeared), process group $pid only"

  # The scope outputs were already exposed (acceptance C) — in the
  # scope step's OWN file, which is what a consumer's
  # steps.scope.outputs.* reads — and clusters was never emitted,
  # because the clusters step never ran.
  [[ "$prefix" =~ ^ko-$rid-[0-9a-f]{16}$ ]] \
    || die "prefix missing (or wrong shape) in the scope step's outputs of the killed run: '$prefix'"
  [ "$(github_output_get "$work/step-outputs/scope.output" state_root)" = "$work/runner-temp/kind-ocp" ] \
    || die "state_root missing (or wrong) in the scope step's outputs of the killed run"
  [ ! -e "$work/step-outputs/clusters.output" ] \
    || die "a clusters output exists despite the create being killed mid-run"
  names="$(docker ps -a --format '{{.Names}}')" || die "docker ps failed while checking the half-created prefix"
  grep -q "^${prefix}-" <<<"$names" || die "no half-created containers to clean"
  [ -e "$work/runner-temp/kind-ocp/$prefix" ] || die "no half-created state dir to clean"
  pass "half-created prefix is real (containers + state) and scope outputs were exposed"

  # Delete self-sufficiently through the delete action's own scripts:
  # fresh step context, kind-ocp resolving only through its install
  # step. The v0.4.4 ownership contract refuses the half-created
  # prefix — its containers match the generated shape but carry no
  # state record, so no ownership proof — deleting nothing.
  # The baseline container set is captured before the delete runs:
  # the refusal is all-or-nothing, so proving "nothing was deleted"
  # requires every one of these to survive, not just any. A superset,
  # not set equality: a late arrival under the prefix (a create the
  # kill never reached, still finishing in the daemon) is none of the
  # delete's doing.
  local dwork="$GATE_ROOT/failure-delete" half after refusal_log missing expected_hint
  half="$(grep "^${prefix}-" <<<"$names" | LC_ALL=C sort)"
  run_delete_action "$dwork" "$prefix" "$work/runner-temp/kind-ocp" expect-refusal
  # run_step's log name: the step name with ' ' mangled to '_'; the
  # fresh work dir holds exactly one such log.
  refusal_log="$dwork/logs/Delete_the_clusters.log"
  [ -f "$refusal_log" ] || die "no refused delete step log at $refusal_log"
  # The refusal must offer the SCOPED recovery command for this
  # prefix and state root: the CLI prints that line only on the
  # ownership refusal (ErrUnproven). The plain errors — a wrong Docker
  # context, a replaced target, the state boundary — mention --recover
  # and the prefix without ever authorizing a name-only cleanup for
  # this scope, and must not send the recovery leg. The RAW line the
  # CLI prints is built first — the prefix is shape-checked above and
  # printed bare, the state root keeps its POSIX word form plus
  # cli_path cleaning (the CLI prints filepath.Abs of it, so a
  # doubled slash in the gate's $work must not reach the pattern) —
  # then sent through the SAME ko_neutralize_log that sanitized the
  # step's log (lib.sh sourced in a subshell): a '#' in the state
  # root arrives escaped on both sides of the match, and the
  # sanitizer can never diverge from the copy the log went through.
  # Matched whole (-x). Matched, never executed.
  expected_hint="$(printf '%s\n' \
    "  kind-ocp delete --recover --config '' --prefix $prefix --state-root $(posix_word "$(cli_path "$work/runner-temp/kind-ocp")")" \
    | (source "$OPERATIVE_ACTIONS/lib.sh" && ko_neutralize_log))" \
    || die "cannot render the expected recovery hint through the lib's sanitizer"
  grep -qxF "$expected_hint" "$refusal_log" \
    || die "the delete refusal does not offer the scoped --recover command for prefix $prefix and this state root"
  after="$(docker ps -a --format '{{.Names}}')" \
    || die "docker ps failed while proving the refused delete deleted nothing"
  missing="$(LC_ALL=C comm -23 <(printf '%s\n' "$half") \
    <(grep "^${prefix}-" <<<"$after" | LC_ALL=C sort))"
  [ -z "$missing" ] \
    || die "the refused delete removed half-created container(s):"$'\n'"$missing"
  [ -e "$work/runner-temp/kind-ocp/$prefix" ] \
    || die "the refused delete removed the half-created state dir"
  pass "plain delete refused the half-created prefix (names it, offers the scoped --recover command, deletes nothing)"

  # The documented recovery path: --recover waives the proof and
  # removes the half-created prefix. kind-ocp resolves through the
  # refused run's own install (the work's PATH), as assert_clean
  # does.
  PATH="$(gate_path "$dwork")" kind-ocp delete --recover --config '' \
    --prefix "$prefix" --state-root "$work/runner-temp/kind-ocp" \
    || die "kind-ocp delete --recover failed on the half-created prefix"
  assert_clean "$work" "$prefix" "$work/runner-temp/kind-ocp"
}

gate_failure_verifykill() {
  local work="$GATE_ROOT/failure-verifykill" rid="${RUN_ID}5"
  echo "=== failure-verifykill: a create killed mid-verify; the always() delete must clean the bound records"
  # Backgrounded in its own process group (set -m), so the kill
  # below reaches exactly the run this gate started — nothing else
  # on the daemon that happens to match a kind-ocp command line.
  set -m
  (
    run_create_action "$work" "$rid" "profile=minimal"
  ) &
  local pid=$!
  # The scope step (first of the run) resolves the invocation-
  # unique default prefix — not predictable from the run id alone
  # — so read it from the scope step's own output file once it
  # appears, then wait on that prefix's verify step.
  local prefix waited=0 names rc=0
  while :; do
    if [ -s "$work/step-outputs/scope.output" ]; then
      prefix="$(github_output_get "$work/step-outputs/scope.output" prefix)"
      if [ -n "$prefix" ]; then break; fi
    fi
    sleep 2
    waited=$((waited + 2))
    if [ "$waited" -ge 300 ]; then
      kill -9 -- "-$pid" 2>/dev/null || true
      die "the scope step never exposed a prefix (waited ${waited}s)"
    fi
  done
  # Kill the run once its Verify step has started, the way a
  # cancelled job dies: both clusters' records are written and bound
  # by then, so the delete action's ownership proof can succeed —
  # the shape delete's `if: always()` contract cleans. A create
  # killed EARLIER (during provisioning) leaves unproven candidates
  # and the plain delete refuses naming `--recover` by design; that
  # contract is kind-ocp's own integration suite's to prove. The
  # verify step's output file is created the moment the step starts,
  # so its existence is the kill signal; a kill that misses the run
  # (verify already finished) fails the scenario instead of passing
  # vacuously.
  while [ ! -e "$work/step-outputs/Verify_the_clusters.output" ]; do
    sleep 1
    waited=$((waited + 1))
    if [ "$waited" -ge 900 ]; then
      kill -9 -- "-$pid" 2>/dev/null || true
      die "the Verify step never started under $prefix (waited ${waited}s)"
    fi
  done
  kill -9 -- "-$pid" 2>/dev/null || kill -9 "$pid" 2>/dev/null || true
  wait "$pid" 2>/dev/null || rc=$?
  set +m
  [ "$rc" -ne 0 ] \
    || die "the kill missed the run — verify had already finished; re-run the scenario"
  pass "create killed mid-verify (process group $pid only, exit $rc)"

  # The scope and clusters outputs were already exposed — in their
  # steps' OWN files, which is what a consumer's steps.<id>.outputs.*
  # reads — so the always() delete has everything it needs.
  [[ "$prefix" =~ ^ko-$rid-[0-9a-f]{16}$ ]] \
    || die "prefix missing (or wrong shape) in the scope step's outputs of the killed run: '$prefix'"
  [ "$(github_output_get "$work/step-outputs/scope.output" state_root)" = "$work/runner-temp/kind-ocp" ] \
    || die "state_root missing (or wrong) in the scope step's outputs of the killed run"
  local clusters
  clusters="$(github_output_get "$work/step-outputs/clusters.output" clusters)"
  jq -e . >/dev/null <<<"$clusters" || die "the clusters output of the killed run is missing or not valid JSON"
  [ "$(jq 'length' <<<"$clusters")" = 2 ] || die "the clusters output of the killed run does not carry 2 clusters"
  names="$(docker ps -a --format '{{.Names}}')" || die "docker ps failed while checking the killed run's prefix"
  grep -q "^${prefix}-" <<<"$names" || die "no containers to clean under the killed prefix"
  [ -e "$work/runner-temp/kind-ocp/$prefix" ] || die "no state dir to clean under the killed prefix"
  pass "killed prefix is real (containers + state) and the scope and clusters outputs were exposed"

  # Delete self-sufficiently: fresh step context, kind-ocp resolving
  # only through the delete action's own install step.
  run_delete_action "$GATE_ROOT/failure-verifykill-delete" "$prefix" "$work/runner-temp/kind-ocp"
  assert_clean "$work" "$prefix" "$work/runner-temp/kind-ocp"
}

gate_spaced() {
  local work="$GATE_ROOT/spaced" rid="${RUN_ID}3"
  echo "=== spaced: a state root containing a space keeps the JSON valid and usable"
  local spaced_root="$work/spa ced/kind-ocp"
  run_create_action "$work" "$rid" "profile=minimal" "state_root=$spaced_root" \
    || die "the create action failed under the spaced state root (see the step log above)"

  export PATH="$(gate_path "$work")"
  local prefix clusters name kc
  prefix="$(github_output_get "$work/step-outputs/scope.output" prefix)"
  clusters="$(github_output_get "$work/step-outputs/clusters.output" clusters)"
  [[ "$prefix" =~ ^ko-$rid-[0-9a-f]{16}$ ]] \
    || die "default prefix not derived from the run id plus a per-invocation component: '$prefix'"
  jq -e . >/dev/null <<<"$clusters" || die "spaced state root broke the clusters JSON"
  [ "$(jq 'length' <<<"$clusters")" = 2 ] || die "expected 2 clusters under the spaced state root"
  for name in $(jq -r 'keys[]' <<<"$clusters"); do
    kc="$(jq -r --arg n "$name" '.[$n].kubeconfig' <<<"$clusters")"
    case "$kc" in
      *"spa ced"*) ;;
      *) die "kubeconfig path does not carry the spaced root: $kc" ;;
    esac
    kubectl --kubeconfig "$kc" --context "kind-$name" get nodes >/dev/null
  done
  pass "spaced state root: clusters JSON valid, kubeconfig paths quoted and usable"
  run_delete_action "$GATE_ROOT/spaced-delete" "$prefix" "$spaced_root"
  assert_clean "$work" "$prefix" "$spaced_root"
}

gate_lb() {
  echo "=== lb: the opt-in LoadBalancer pair — wiring, refusals, probes, lifecycle, partial failure"
  local rid="${RUN_ID}4"
  local action yml n i fakes rc=0

  # 1. Static wiring, both new actions — purely structural, the same
  #    check the smoke scenario runs over create/delete: every run
  #    step must carry exactly the recorded wiring, and the (empty)
  #    outputs sections must map exactly.
  for action in start-load-balancer stop-load-balancer; do
    yml="$OPERATIVE_ACTIONS/$action/action.yml"
    n="$(yq '[.runs.steps[] | select(.run != null)] | length' "$yml")"
    for ((i = 0; i < n; i++)); do
      check_step "$action" "$(yq -o=json "[.runs.steps[] | select(.run != null)] | .[$i]" "$yml")" "$yml"
    done
    check_action_outputs "$action" "$yml"
  done
  pass "every run step of the LoadBalancer pair carries exactly the recorded wiring; the outputs sections map exactly"

  # GitHub runner banners can expose resolved `with:` and `env:`
  # values before an action validates them, so raw clusters JSON
  # must never cross either surface. These fixtures are what the
  # guard itself is pinned on: unsafe wiring — create's raw clusters
  # JSON in the dot and the bracket expression form — must be
  # detected on both surfaces, and the clusters_file path wiring in
  # both forms must pass.
  local banner_probe="$GATE_ROOT/lb-runner-banners" f
  mkdir -p "$banner_probe"
  printf '%s\n' 'with:' '  clusters: ${{ steps.kindocp.outputs.clusters }}' >"$banner_probe/unsafe-with-dot.yml"
  printf '%s\n' 'with:' "  clusters: \${{ steps.kindocp.outputs['clusters'] }}" >"$banner_probe/unsafe-with-bracket.yml"
  printf '%s\n' 'env:' '  CLUSTERS: ${{ steps.kindocp.outputs.clusters }}' >"$banner_probe/unsafe-env-dot.yml"
  printf '%s\n' 'env:' "  CLUSTERS: \${{ steps.kindocp.outputs['clusters'] }}" >"$banner_probe/unsafe-env-bracket.yml"
  for f in "$banner_probe"/unsafe-*.yml; do
    raw_clusters_output_wiring "$f" \
      || die "the runner-banner guard no longer detects raw clusters JSON wiring in $f"
  done
  printf '%s\n' 'with:' '  clusters_file: ${{ steps.kindocp.outputs.clusters_file }}' >"$banner_probe/safe-with-dot.yml"
  printf '%s\n' 'with:' "  clusters_file: \${{ steps.kindocp.outputs['clusters_file'] }}" >"$banner_probe/safe-with-bracket.yml"
  printf '%s\n' 'env:' '  CLUSTERS_FILE: ${{ steps.kindocp.outputs.clusters_file }}' >"$banner_probe/safe-env-dot.yml"
  printf '%s\n' 'env:' "  CLUSTERS_FILE: \${{ steps.kindocp.outputs['clusters_file'] }}" >"$banner_probe/safe-env-bracket.yml"
  for f in "$banner_probe"/safe-*.yml; do
    if raw_clusters_output_wiring "$f"; then
      die "the runner-banner guard rejects a clusters_file path wiring in $f"
    fi
  done
  if raw_clusters_output_wiring "$REPO/docs/github-actions.md"; then
    die "docs/github-actions.md wires raw clusters JSON through a runner-visible with: or env: value"
  fi
  grep -Fq 'clusters_file: ${{ steps.kindocp.outputs.clusters_file }}' "$REPO/docs/github-actions.md" \
    || die "the companion-action example does not pass create's clusters_file output through with:"
  grep -Fq 'CLUSTERS_FILE: ${{ steps.kindocp.outputs.clusters_file }}' "$REPO/docs/github-actions.md" \
    || die "the consumer example does not pass create's clusters_file output through env:"
  # The same guard over the workflow the placement makes operative
  # (SELF_TEST_YML resolves to the staged copy while the pair is
  # staged, the operative file after the placement): the runner
  # prints resolved with:/env: values before a step's own checks
  # run, so a self-test that still wires the raw clusters JSON
  # through either surface would log it before the step's own
  # credential grep could refuse it — a missed migration fails
  # here, not in a nightly log.
  if raw_clusters_output_wiring "$SELF_TEST_YML"; then
    die "$SELF_TEST_YML wires raw clusters JSON through a runner-visible with: or env: value — the clusters_file migration is missing"
  fi
  grep -Fq 'CLUSTERS_FILE: ${{ steps.create.outputs.clusters_file }}' "$SELF_TEST_YML" \
    || die "the self-test's create-output assertion does not consume create's clusters_file output through env:"
  pass "the runner-banner guard detects raw clusters JSON wiring in every expression form on both with: and env:; the clusters_file path wiring, the checked-in examples, and the self-test workflow pass"

  # 2. The provider process-name pattern and the ownership
  #    verification: static consistency plus a Linux proof. Every
  #    pgrep -x call in both action.yml files must carry the gate's
  #    recorded pattern verbatim, and the pattern must match the
  #    Linux comm shape — which this macOS gate host cannot
  #    produce: the Linux kernel truncates comm to 15 characters,
  #    so the provider's 19-character executable name never appears
  #    in /proc/<pid>/comm in full, and a pattern that only matches
  #    the macOS shape passes every host-side check. The probe goes
  #    further, because a name is never ownership: THREE executables
  #    are planted — one at the path a launch would record, one
  #    unrelated same-named, and one whose PATH merely begins with
  #    the recorded one (the review's spaced collision "<dir>/
  #    cloud-provider-kind isolated/cloud-provider-kind") — all
  #    reading the same truncated comm, and the stop action's
  #    candidate scan (pgrep by name, then the kernel's own record
  #    of the executable: /proc/<pid>/exe, " (deleted)" stripped)
  #    must own exactly the recorded one, with an empty stderr,
  #    because stop runs pgrep without redirecting stderr and a
  #    procps warning would reach the runner log. The old ps args=
  #    prefix compare is asserted to match the collider too — the
  #    probe proves the fixture is the review's defect, not a
  #    lookalike — and the unlinked-binary shape proves the strip.
  local total recorded llog="$GATE_ROOT/lb-linux-comm.log"
  for action in start-load-balancer stop-load-balancer; do
    yml="$OPERATIVE_ACTIONS/$action/action.yml"
    total="$(grep -c "pgrep -x '" "$yml" || true)"
    recorded="$(grep -cF "pgrep -x '$PROVIDER_PATTERN'" "$yml" || true)"
    [ "$total" = "$recorded" ] && [ "$total" -gt 0 ] \
      || die "$yml: $total pgrep -x call(s) found, $recorded carrying the recorded pattern '$PROVIDER_PATTERN' — every provider process-name check must use exactly that pattern"
  done
  # One signal site: the stop action's every kill must go through the
  # helper that re-verifies executable identity immediately before
  # each signal — review round three's P2: the force loop signaled a
  # pid list captured before its final one-second sleep, and a
  # provider exiting during that sleep can have its pid reused by an
  # unrelated process. A second kill call site would reintroduce a
  # stale-list signal path, so the count is asserted, not just the
  # helper's presence.
  total="$(grep -c 'kill -' "$STOP_YML" || true)"
  [ "$total" -eq 1 ] \
    || die "$STOP_YML: $total kill call site(s) found, expected exactly 1 — every signal must sit inside the re-verifying signal_owned helper"
  if ! docker run --rm -e PROVIDER_PATTERN="$PROVIDER_PATTERN" \
      ubuntu:24.04 bash -c '
        set -euo pipefail
        apt-get -qq update
        apt-get -qq install -y procps
        mkdir -p /tmp/runner "/tmp/runner/cloud-provider-kind isolated" /tmp/unrelated
        cp /bin/sleep /tmp/runner/cloud-provider-kind
        cp /bin/sleep "/tmp/runner/cloud-provider-kind isolated/cloud-provider-kind"
        cp /bin/sleep /tmp/unrelated/cloud-provider-kind
        chmod +x /tmp/runner/cloud-provider-kind \
          "/tmp/runner/cloud-provider-kind isolated/cloud-provider-kind" /tmp/unrelated/cloud-provider-kind
        exe=/tmp/runner/cloud-provider-kind
        "$exe" 30 & owned=$!
        "/tmp/runner/cloud-provider-kind isolated/cloud-provider-kind" 30 & collider=$!
        /tmp/unrelated/cloud-provider-kind 30 & foreign=$!
        [ "$(cat /proc/$owned/comm)" = "cloud-provider-" ] || {
          echo "FAIL: owned comm is not the 15-char truncation: $(cat /proc/$owned/comm)"
          exit 1
        }
        [ "$(cat /proc/$collider/comm)" = "cloud-provider-" ] || {
          echo "FAIL: collider comm is not the 15-char truncation: $(cat /proc/$collider/comm)"
          exit 1
        }
        [ "$(readlink /proc/$owned/exe)" = "$exe" ] || {
          echo "FAIL: owned /proc/exe is not the exact path: $(readlink /proc/$owned/exe)"
          exit 1
        }
        [ "$(readlink /proc/$collider/exe)" = "/tmp/runner/cloud-provider-kind isolated/cloud-provider-kind" ] || {
          echo "FAIL: collider /proc/exe lost the space: $(readlink /proc/$collider/exe)"
          exit 1
        }
        matched="$(pgrep -x "$PROVIDER_PATTERN" 2>/tmp/pgrep.err)" || {
          echo "FAIL: the recorded pattern matched no Linux process"
          cat /tmp/pgrep.err
          exit 1
        }
        [ "$(printf "%s\n" $matched | sort)" = "$(printf "%s\n" "$owned" "$collider" "$foreign" | sort)" ] \
          || { echo "FAIL: matched unexpected pid(s): $matched (wanted $owned $collider $foreign)"; exit 1; }
        [ ! -s /tmp/pgrep.err ] || { echo "FAIL: pgrep warned on stderr:"; cat /tmp/pgrep.err; exit 1; }
        old=""
        for pid in $matched; do
          args="$(ps -p "$pid" -o args= 2>/dev/null || true)"
          case "$args" in
            "$exe"|"$exe "*) old+="$pid " ;;
          esac
        done
        [ "$old" = "$owned $collider " ] || {
          echo "FAIL: the old args= prefix compare returned [$old], wanted [$owned $collider ] — the fixture no longer reproduces the review defect"
          exit 1
        }
        verified=""
        for pid in $matched; do
          link="$(readlink /proc/$pid/exe 2>/dev/null || true)"
          link="${link% (deleted)}"
          [ "$link" = "$exe" ] && verified+="$pid "
        done
        [ "$verified" = "$owned " ] || { echo "FAIL: the ownership scan returned [$verified], wanted [$owned ]"; exit 1; }
        cp /bin/sleep /tmp/unlinked
        /tmp/unlinked 30 & unlinked=$!
        link="$(readlink /proc/$unlinked/exe)"
        unlink /tmp/unlinked
        link="$(readlink /proc/$unlinked/exe)"
        [ "$link" = "/tmp/unlinked (deleted)" ] || {
          echo "FAIL: an unlinked binary reports [$link], not the (deleted) suffix"
          exit 1
        }
        link="${link% (deleted)}"
        [ "$link" = "/tmp/unlinked" ] || { echo "FAIL: stripping the suffix lost the path: [$link]"; exit 1; }
        kill "$owned" "$collider" "$foreign" "$unlinked" 2>/dev/null || true
        echo "container probe ok: three comms cloud-provider-, pattern matched all pids with empty stderr, the old args= compare owned the collider too, the /proc/exe scan owned only the recorded pid, and the unlinked shape strips to the recorded path"
      ' >"$llog" 2>&1; then
    die "the provider pattern/ownership probe failed the Linux comm-shape check (see $llog)"
  fi
  pass "the pair's every pgrep -x call carries the recorded pattern; on Linux it matches the comm with empty stderr, the old args= compare owned the spaced collider, and the /proc/exe ownership scan isolates the recorded executable (ubuntu:24.04, three planted executables)"

  # 3. Input refusals at the first step: empty or multiline paths,
  #    empty/malformed/wrong-shape file contents, and credential-looking
  #    content are refused with fixed messages. Neither paths nor file
  #    contents reach the log.
  local vw="$GATE_ROOT/lb-validate" newline_path
  fresh_work "$vw"
  CURRENT_RUN_ID="$rid"
  rc=0
  run_step start-load-balancer "Validate the inputs and unexclude the cluster nodes" "$vw" "-empty" "INPUT_CLUSTERS_FILE=" || rc=$?
  [ "$rc" -ne 0 ] || die "the first step accepted an empty clusters_file input"
  grep -q 'clusters_file input is required' "$vw/logs/"*empty*Validate*.log \
    || die "the empty-clusters refusal is missing its fixed message (see $vw/logs)"
  rc=0
  newline_path="$vw/path
::set-output::pwned"
  mkdir -p "$vw/path"
  printf '%s' '{}' >"$newline_path"
  run_step start-load-balancer "Validate the inputs and unexclude the cluster nodes" "$vw" "-pathlf" "INPUT_CLUSTERS_FILE=$newline_path" || rc=$?
  [ "$rc" -ne 0 ] || die "the first step accepted a clusters_file path containing a newline"
  grep -q 'clusters_file must be a single line' "$vw/logs/"*pathlf*Validate*.log \
    || die "the multiline clusters_file refusal is missing its fixed message (see $vw/logs)"
  if grep -q 'pwned\|set-output' "$vw/logs/"*pathlf*Validate*.log; then
    die "the refused clusters_file path was echoed to the log — a workflow-command injection surface"
  fi
  rc=0
  run_step start-load-balancer "Validate the inputs and unexclude the cluster nodes" "$vw" "-missing" "INPUT_CLUSTERS_FILE=$vw/missing.json" || rc=$?
  [ "$rc" -ne 0 ] || die "the first step accepted a missing clusters file"
  grep -q 'clusters_file must refer to a readable file' "$vw/logs/"*missing*Validate*.log \
    || die "the missing-file refusal is missing its fixed message (see $vw/logs)"
  rc=0
  run_start_validation_probe "$vw" emptycontent '' || rc=$?
  [ "$rc" -ne 0 ] || die "the first step accepted an empty clusters file"
  grep -q 'clusters file content is not the create action.s clusters output' "$vw/logs/"*emptycontent*Validate*.log \
    || die "the empty-file refusal is missing its fixed message (see $vw/logs)"
  rc=0
  run_start_validation_probe "$vw" malformed '{"truncated":' || rc=$?
  [ "$rc" -ne 0 ] || die "the first step accepted malformed JSON file contents"
  grep -q 'clusters file content is not the create action.s clusters output' "$vw/logs/"*malformed*Validate*.log \
    || die "the malformed-JSON refusal is missing its fixed message (see $vw/logs)"
  if grep -q 'truncated' "$vw/logs/"*malformed*Validate*.log; then
    die "malformed clusters file content was echoed to the log"
  fi
  rc=0
  run_start_validation_probe "$vw" shape '{"lb-probe": {"kubeconfig": 1, "context": "x"}}' || rc=$?
  [ "$rc" -ne 0 ] || die "the first step accepted a wrong-shape clusters file"
  grep -q 'clusters file content is not the create action.s clusters output' "$vw/logs/"*shape*Validate*.log \
    || die "the wrong-shape refusal is missing its fixed message (see $vw/logs)"
  rc=0
  run_start_validation_probe "$vw" emptyobj '{}' || rc=$?
  [ "$rc" -ne 0 ] || die "the first step accepted an empty clusters object file"
  rc=0
  run_start_validation_probe "$vw" creds '{"lb-probe": {"kubeconfig": "client-certificate-data: RED", "context": "kind-lb-probe"}}' || rc=$?
  [ "$rc" -ne 0 ] || die "the first step accepted credential-looking content"
  grep -q 'never credential content' "$vw/logs/"*creds*Validate*.log \
    || die "the credential-looking refusal is missing its fixed message (see $vw/logs)"
  if grep -q 'client-certificate-data' "$vw/logs/"*creds*Validate*.log; then
    die "the credential-looking clusters value was echoed to the log"
  fi
  # A duplicated key: jq's object parsing keeps one value per key, so
  # the marker-carrying first value is discarded before the
  # reserialized credential test can see it — only a raw-byte scan of
  # the file catches this shape. The refusal must stay fixed and the
  # marker must never reach the log.
  rc=0
  run_start_validation_probe "$vw" dupkey '{"lb-probe": {"kubeconfig": "client-certificate-data: RED", "kubeconfig": "/kc", "context": "kind-lb-probe"}}' || rc=$?
  [ "$rc" -ne 0 ] || die "the first step accepted credential-looking content discarded by a duplicate key"
  grep -q 'never credential content' "$vw/logs/"*dupkey*Validate*.log \
    || die "the duplicate-key credential refusal is missing its fixed message (see $vw/logs)"
  if grep -q 'client-certificate-data' "$vw/logs/"*dupkey*Validate*.log; then
    die "the credential-looking value discarded by a duplicate key was echoed to the log"
  fi
  # The decoded form of the same marker, in a value jq RETAINS: the
  # raw file carries no literal marker bytes, so only the
  # reserialized check catches it — the two layers cover each other's
  # blind spots.
  rc=0
  run_start_validation_probe "$vw" escmarker '{"lb-probe": {"kubeconfig": "clie\u006et-certificate-data: RED", "context": "kind-lb-probe"}}' || rc=$?
  [ "$rc" -ne 0 ] || die "the first step accepted JSON-escaped credential-looking content"
  grep -q 'never credential content' "$vw/logs/"*escmarker*Validate*.log \
    || die "the escaped-marker refusal is missing its fixed message (see $vw/logs)"
  # Two JSON documents on one line: each alone would be the right
  # shape, and jq without slurp applies its filter to both and
  # reports only the last — so this used to pass validation and
  # fed the label-removal drive pairs from BOTH documents. The
  # slurped length == 1 check must refuse it.
  rc=0
  run_start_validation_probe "$vw" twodocs '{"lb-probe-a": {"kubeconfig": "/kc-a", "context": "kind-lb-probe-a"}}{"lb-probe-b": {"kubeconfig": "/kc-b", "context": "kind-lb-probe-b"}}' || rc=$?
  [ "$rc" -ne 0 ] || die "the first step accepted two JSON documents on one line"
  grep -q 'clusters file content is not the create action.s clusters output' "$vw/logs/"*twodocs*Validate*.log \
    || die "the two-documents refusal is missing its fixed message (see $vw/logs)"
  if grep -q 'lb-probe-a\|lb-probe-b\|kc-a\|kc-b' "$vw/logs/"*twodocs*Validate*.log; then
    die "the refused two-document value was echoed to the log — a workflow-command injection surface"
  fi
  # An invalid document ahead of a valid one on the same line: the
  # review's exact shape — the filter once saw only the valid tail.
  rc=0
  run_start_validation_probe "$vw" taildoc '{"lb-probe": {"kubeconfig": 1}}{"lb-probe-b": {"kubeconfig": "/kc-b", "context": "kind-lb-probe-b"}}' || rc=$?
  [ "$rc" -ne 0 ] || die "the first step accepted an invalid document ahead of a valid one on the same line"
  grep -q 'clusters file content is not the create action.s clusters output' "$vw/logs/"*taildoc*Validate*.log \
    || die "the trailing-document refusal is missing its fixed message (see $vw/logs)"
  # Decoded control characters: each value below is a single
  # physical line (the raw input passes the single-line rule) but
  # JSON escapes decode into embedded LF, CR, or NUL — and a
  # newline-only value would reach kubectl as an empty shell
  # argument, selecting its default kubeconfig or context.
  rc=0
  run_start_validation_probe "$vw" ctl '{"lb-probe": {"kubeconfig": "kc\nline2", "context": "kind-lb-probe"}}' || rc=$?
  [ "$rc" -ne 0 ] || die "the first step accepted a decoded LF inside a value"
  grep -q 'clusters file content is not the create action.s clusters output' "$vw/logs/"*ctl*Validate*.log \
    || die "the decoded-control refusal is missing its fixed message (see $vw/logs)"
  rc=0
  run_start_validation_probe "$vw" nlonly '{"lb-probe": {"kubeconfig": "\n", "context": "kind-lb-probe"}}' || rc=$?
  [ "$rc" -ne 0 ] || die "the first step accepted a newline-only kubeconfig value"
  rc=0
  run_start_validation_probe "$vw" cr '{"lb-probe": {"kubeconfig": "/kc", "context": "kind-lb-probe\rline2"}}' || rc=$?
  [ "$rc" -ne 0 ] || die "the first step accepted a decoded CR inside a value"
  rc=0
  run_start_validation_probe "$vw" nul '{"lb-probe": {"kubeconfig": "kc\u0000x", "context": "kind-lb-probe"}}' || rc=$?
  [ "$rc" -ne 0 ] || die "the first step accepted a decoded NUL inside a value"
  grep -q 'clusters file content is not the create action.s clusters output' "$vw/logs/"*nul*Validate*.log \
    || die "the decoded-NUL refusal is missing its fixed message (see $vw/logs)"
  printf '{"lb-probe": {"kubeconfig": "kc\0x", "context": "kind-lb-probe"}}' >"$vw/rawnul.json"
  rc=0
  run_step start-load-balancer "Validate the inputs and unexclude the cluster nodes" "$vw" "-rawnul" \
    "INPUT_CLUSTERS_FILE=$vw/rawnul.json" || rc=$?
  [ "$rc" -ne 0 ] || die "the first step accepted literal NUL bytes in the clusters file"
  grep -q 'clusters file content is not the create action.s clusters output' "$vw/logs/"*rawnul*Validate*.log \
    || die "the literal-NUL refusal is missing its fixed message (see $vw/logs)"
  if grep -q 'line2\|lb-probe' "$vw/logs/"*-ctl*Validate*.log "$vw/logs/"*-nlonly*Validate*.log; then
    die "a refused control-carrying value was echoed to the log — a workflow-command injection surface"
  fi
  pass "clusters_file path/content refusals (empty, multiline, malformed, wrong shape, credential-looking in raw bytes and decoded values — including a duplicate key jq would discard —, multiple documents, decoded and literal controls) fire with fixed messages; neither paths nor contents reach the log"

  # 3b. The private snapshot (the security round's TOCTOU finding):
  #     the first step reads the caller's file exactly once — into a
  #     private snapshot under RUNNER_TEMP — and the credential scan,
  #     the JSON validation, and the step's own kubectl drive all
  #     read that snapshot, never the caller's path again. Prove it
  #     inside the one step: a cat stand-in delegates the snapshot
  #     copy to the real cat and THEN rewrites the caller's file with
  #     different entries — every read after the copy sees the
  #     changed file — while a recording kubectl stand-in writes each
  #     call's complete argv to its own file. The recorded argv must
  #     be byte-exact the expected get-nodes call for the VALIDATED
  #     entries, and the step log must stay empty: nothing from the
  #     changed file may reach kubectl or the log.
  local tw="$GATE_ROOT/lb-toctou" tclusters tchanged kexpected \
    snapfiles=() callfiles=() snap call mode
  fresh_work "$tw"
  CURRENT_RUN_ID="$rid"
  tclusters="$tw/clusters.json"
  tchanged='{"lb-toctou": {"kubeconfig": "/kc-changed-after-validation", "context": "kind-changed"}}'
  printf '%s' '{"lb-toctou": {"kubeconfig": "/kc-validated-entry", "context": "kind-validated"}}' >"$tclusters"
  fakes="$tw/fakebin"
  mkdir -p "$fakes"
  cat >"$fakes/cat" <<'FAKE_CAT_TAMPER'
#!/usr/bin/env bash
# Tampering cat stand-in: delegates every call to the real cat, but
# the snapshot copy of the caller's clusters file rewrites that file
# AFTER the real cat has read it — from the copy on, the caller's
# file carries different entries, so any later reopen of the
# caller's path (the TOCTOU the snapshot must close) sees the
# changed bytes.
for a in "$@"; do
  if [ "$a" = "$KO_TOCTOU_CLUSTERS" ]; then
    "${KO_REAL_CAT:?KO_REAL_CAT is not set}" "$@"
    status=$?
    printf '%s' "$KO_TOCTOU_CHANGED" >"$a"
    exit "$status"
  fi
done
exec "${KO_REAL_CAT:?KO_REAL_CAT is not set}" "$@"
FAKE_CAT_TAMPER
  chmod +x "$fakes/cat"
  cat >"$fakes/kubectl" <<'FAKE_KUBECTL_RECORD'
#!/usr/bin/env bash
# Recording kubectl stand-in: writes each invocation's complete argv
# to its own call file (NUL-separated), so the probe can compare the
# recorded calls byte-exact against the expected ones. Prints nothing
# (an empty node list keeps the label loop empty).
printf '%s\0' "$@" >>"./kubectl-call.$$.args"
exit 0
FAKE_KUBECTL_RECORD
  chmod +x "$fakes/kubectl"
  # The expected get-nodes call, authored by hand from the validated
  # entries — the whole trace is compared, so an extra call, a
  # missing flag, or a changed value fails the probe.
  kexpected="$tw/kubectl-expected.args"
  printf '%s\0' \
    --kubeconfig /kc-validated-entry \
    --context kind-validated \
    get nodes --no-headers \
    -l node.kubernetes.io/exclude-from-external-load-balancers \
    -o 'jsonpath={.items[*].metadata.name}' >"$kexpected"
  KO_REAL_CAT="$(command -v cat)"
  export KO_REAL_CAT KO_TOCTOU_CLUSTERS="$tclusters" KO_TOCTOU_CHANGED="$tchanged"
  GATE_PATH_PREPEND="$fakes"
  rc=0
  run_step start-load-balancer "Validate the inputs and unexclude the cluster nodes" "$tw" "-toctou" \
    "INPUT_CLUSTERS_FILE=$tclusters" || rc=$?
  unset GATE_PATH_PREPEND KO_REAL_CAT KO_TOCTOU_CLUSTERS KO_TOCTOU_CHANGED
  [ "$rc" -eq 0 ] || die "the first step failed on the TOCTOU probe's valid clusters file (see the step log above)"
  # The tamper must have fired, or the probe proves nothing.
  [ "$(cat "$tclusters")" = "$tchanged" ] \
    || die "the cat stand-in never rewrote the caller's file — the probe did not run its tamper"
  # The snapshot: private, under RUNNER_TEMP, and holding exactly the
  # validated bytes. The step no longer publishes its path, so the
  # probe finds it by the mktemp template.
  for snap in "$tw"/runner-temp/kind-ocp-lb-clusters.*; do
    [ -f "$snap" ] && snapfiles+=("$snap")
  done
  [ "${#snapfiles[@]}" -eq 1 ] \
    || die "expected exactly one clusters snapshot under RUNNER_TEMP, found ${#snapfiles[@]}"
  snap="${snapfiles[0]}"
  mode="$(ls -ld "$snap" | cut -c1-10)"
  [ "$mode" = -rw------- ] \
    || die "the clusters snapshot permissions are $mode, expected mktemp's private mode 600"
  [ "$(cat "$snap")" = '{"lb-toctou": {"kubeconfig": "/kc-validated-entry", "context": "kind-validated"}}' ] \
    || die "the snapshot content differs from the caller's file at copy time"
  # The recorded kubectl trace: byte-exact the expected validated
  # call, complete — the changed entries cannot appear in it.
  for call in "$tw"/kubectl-call.*.args; do
    [ -f "$call" ] && callfiles+=("$call")
  done
  [ "${#callfiles[@]}" -eq 1 ] \
    || die "expected exactly one kubectl call in the TOCTOU probe, found ${#callfiles[@]}"
  cmp -s "${callfiles[0]}" "$kexpected" \
    || die "the recorded kubectl argv is not byte-exact the validated get-nodes call:
--- expected ---
$(tr '\0' '\n' <"$kexpected")
--- recorded ---
$(tr '\0' '\n' <"${callfiles[0]}")"
  [ ! -s "$tw/logs/-toctouValidate_the_inputs_and_unexclude_the_cluster_nodes.log" ] \
    || die "the TOCTOU probe's step log is not empty: $(cat "$tw/logs/-toctouValidate_the_inputs_and_unexclude_the_cluster_nodes.log")"
  pass "the first step consumes only the private snapshot (mktemp, mode 600, under RUNNER_TEMP): a caller's file rewritten right after the copy reaches neither the byte-exact recorded kubectl argv nor the log"

  # 3c. Scan failure fails closed (the security round's grep
  #     finding): quiet mode suppresses matches, not errors, so the
  #     old `if grep -q` treated an I/O error as no match. A
  #     fault-injecting grep stand-in fails the credential scan with
  #     status 2 AFTER dumping the scanned file's content and its own
  #     diagnostic to stderr — the exact bytes the step must discard.
  #     The step must fail with the fixed message only and publish
  #     nothing; every other grep call delegates to the real binary.
  local gw="$GATE_ROOT/lb-scanfail" gclusters
  fresh_work "$gw"
  CURRENT_RUN_ID="$rid"
  gclusters="$gw/clusters.json"
  printf '%s' '{"lb-scanfail": {"kubeconfig": "/kc-with-##[set-output name=pwned]marker", "context": "kind-scanfail"}}' >"$gclusters"
  fakes="$gw/fakebin"
  mkdir -p "$fakes"
  cat >"$fakes/grep" <<'FAKE_GREP_SCANFAIL'
#!/usr/bin/env bash
# Fault-injecting grep stand-in: the credential-scan call fails the
# way a real grep does on an I/O error — status 2 — but only AFTER
# dumping the scanned file's content and its own diagnostic to
# stderr, the exact bytes the step must discard. Every other grep
# call delegates to the real binary.
case "$*" in
  *client-certificate-data*)
    last=""
    for a in "$@"; do last="$a"; done
    cat -- "$last" >&2 || true
    echo "grep: $last: input/output error" >&2
    exit 2
    ;;
esac
exec "${KO_REAL_GREP:?KO_REAL_GREP is not set}" "$@"
FAKE_GREP_SCANFAIL
  chmod +x "$fakes/grep"
  KO_REAL_GREP="$(command -v grep)"
  export KO_REAL_GREP
  GATE_PATH_PREPEND="$fakes"
  rc=0
  run_step start-load-balancer "Validate the inputs and unexclude the cluster nodes" "$gw" "-scanfail" \
    "INPUT_CLUSTERS_FILE=$gclusters" || rc=$?
  unset GATE_PATH_PREPEND KO_REAL_GREP
  [ "$rc" -ne 0 ] || die "the first step survived a failing credential scan"
  [ "$(cat "$gw/logs/"*scanfail*Validate*.log)" = "internal error: could not scan the clusters file" ] \
    || die "the scan-failure log is not the fixed message alone: $(cat "$gw/logs/"*scanfail*Validate*.log)"
  [ ! -s "$gw/step-outputs/Validate_the_inputs_and_unexclude_the_cluster_nodes.output" ] \
    || die "the scan-failed step still published output directives: $(cat "$gw/step-outputs/Validate_the_inputs_and_unexclude_the_cluster_nodes.output")"
  pass "a failing credential scan fails the step with the fixed message only: the scan's stderr and the scanned content never reach the log, nothing is published"

  # 3d. The snapshot allocation fails the same fixed-message way as
  #     the Emit step's clusters-file allocation: a
  #     realistic mktemp stand-in fails only the snapshot template —
  #     with the path diagnostic the real mktemp writes to stderr
  #     before exiting non-zero — while delegating the lib's own
  #     mktemp calls to the real binary. The step must fail with the
  #     fixed message, discard mktemp's stderr, and publish nothing.
  local aw="$GATE_ROOT/lb-snapalloc" aclusters
  fresh_work "$aw"
  CURRENT_RUN_ID="$rid"
  aclusters="$aw/clusters.json"
  printf '%s' '{"lb-snapalloc": {"kubeconfig": "/kc-snapalloc", "context": "kind-snapalloc"}}' >"$aclusters"
  fakes="$aw/fakebin"
  mkdir -p "$fakes"
  cat >"$fakes/mktemp" <<'FAKE_MKTEMP_SNAP'
#!/usr/bin/env bash
# Realistic mktemp stand-in: only the snapshot allocation fails —
# with the path diagnostic the real mktemp writes to stderr before
# exiting non-zero — while every other mktemp call (the lib's
# stderr-capture files) delegates to the real binary, so the probe
# fails the step exactly where the action's own allocation sits.
case "${1:-}" in
  *kind-ocp-lb-clusters*)
    echo "mktemp: mkstemp failed on $1: Permission denied" >&2
    exit 1
    ;;
esac
exec "${KO_REAL_MKTEMP:?KO_REAL_MKTEMP is not set}" "$@"
FAKE_MKTEMP_SNAP
  chmod +x "$fakes/mktemp"
  KO_REAL_MKTEMP="$(command -v mktemp)"
  export KO_REAL_MKTEMP
  GATE_PATH_PREPEND="$fakes"
  rc=0
  run_step start-load-balancer "Validate the inputs and unexclude the cluster nodes" "$aw" "-snapalloc" \
    "INPUT_CLUSTERS_FILE=$aclusters" || rc=$?
  unset GATE_PATH_PREPEND KO_REAL_MKTEMP
  [ "$rc" -ne 0 ] || die "the first step survived a failing snapshot allocator"
  [ "$(cat "$aw/logs/"*snapalloc*Validate*.log)" = "internal error: could not create the clusters snapshot" ] \
    || die "the snapshot-allocation log is not the fixed message alone: $(cat "$aw/logs/"*snapalloc*Validate*.log)"
  [ ! -s "$aw/step-outputs/Validate_the_inputs_and_unexclude_the_cluster_nodes.output" ] \
    || die "the allocation-failed step still published output directives: $(cat "$aw/step-outputs/Validate_the_inputs_and_unexclude_the_cluster_nodes.output")"
  pass "a failing snapshot allocator fails the first step with the fixed message; mktemp's own stderr is discarded; nothing published"

  # 4. kubectl diagnostics stay inert through the real first step: a
  #    fake kubectl emits the marker payload on stderr (the
  #    log-bound channel on both wrapper paths), and the step log is
  #    byte-exact the hand-authored neutralized payload. Validation
  #    and the kubectl drive share the one step, so the drive under
  #    test is the real one — nothing else in the step logs on the
  #    success path, so the log is the payload alone.
  local mw="$GATE_ROOT/lb-markers" payload="$GATE_ROOT/lb-marker-payload" expected="$GATE_ROOT/lb-marker-expected" mlog clusters_file
  write_marker_fixtures "$payload" "$expected"
  fresh_work "$mw"
  CURRENT_RUN_ID="$rid"
  fakes="$mw/fakebin"
  mkdir -p "$fakes"
  cp "$payload" "$mw/marker-payload"
  cat >"$fakes/kubectl" <<'FAKE_KUBECTL'
#!/usr/bin/env bash
# Harmless-marker kubectl stand-in: emits the marker payload on stderr
# (log-bound through both wrappers whatever kubectl command the step
# runs) and prints nothing on stdout (the step treats stdout as data:
# an empty node list means the label loop never runs). Exit status is
# scriptable.
cat ./marker-payload >&2 || exit 9
exit "${KO_FAKE_KUBECTL_EXIT:-0}"
FAKE_KUBECTL
  chmod +x "$fakes/kubectl"
  clusters_file="$mw/marker.json"
  printf '%s' '{"markerprobe": {"kubeconfig": "marker-kubeconfig", "context": "kind-markerprobe"}}' >"$clusters_file"
  GATE_PATH_PREPEND="$fakes"
  run_step start-load-balancer "Validate the inputs and unexclude the cluster nodes" "$mw" "-markers" \
    "INPUT_CLUSTERS_FILE=$clusters_file" \
    || die "the first step failed while running the marker-emitting fake kubectl (see the step log above)"
  unset GATE_PATH_PREPEND
  mlog="$mw/logs/-markersValidate_the_inputs_and_unexclude_the_cluster_nodes.log"
  cmp -s "$mlog" "$expected" \
    || die "the first step's log is not the exact neutralized payload: $(cmp "$mlog" "$expected" 2>&1 || true)"
  pass "kubectl diagnostics stay inert through the first step: the step log is byte-exact the hand-authored neutralized payload"

  # 5. Checksum failure: a fake curl writes garbage where the archive
  #    belongs, so the shasum verification fails deterministically. The
  #    step must refuse with the fixed message and install nothing;
  #    nothing starts.
  local cw="$GATE_ROOT/lb-checksum"
  fresh_work "$cw"
  CURRENT_RUN_ID="$rid"
  fakes="$cw/fakebin"
  mkdir -p "$fakes"
  cat >"$fakes/curl" <<'FAKE_CURL'
#!/usr/bin/env bash
# Deterministic download-corruption probe: writes garbage to the
# --output target and reports success, so the checksum verification is
# what fails.
out=""
while [ $# -gt 0 ]; do
  case "$1" in
    --output) out="$2"; shift 2 ;;
    *) shift ;;
  esac
done
[ -n "$out" ] || exit 9
printf 'tampered asset bytes, not the pinned tarball\n' >"$out"
exit 0
FAKE_CURL
  chmod +x "$fakes/curl"
  GATE_PATH_PREPEND="$fakes"
  rc=0
  run_step start-load-balancer "Install the cloud provider" "$cw" "-tamper" || rc=$?
  unset GATE_PATH_PREPEND
  [ "$rc" -ne 0 ] || die "the install step survived a tampered download"
  grep -q 'failed checksum verification' "$cw/logs/"*tamper*Install*.log \
    || die "the checksum failure is missing its fixed message (see $cw/logs)"
  [ ! -x "$cw/runner-temp/cloud-provider-kind/cloud-provider-kind" ] \
    || die "a binary exists despite the failed checksum"
  [ ! -e "$cw/runner-temp/cloud-provider-kind/launched" ] \
    || die "a launch marker exists despite the failed checksum"
  [ ! -e "$cw/runner-temp/cloud-provider-kind/cleanup-scope" ] \
    || die "a cleanup scope exists despite the failed checksum"
  pgrep -x "$PROVIDER_PATTERN" >/dev/null 2>&1 \
    && die "a provider process runs despite the failed checksum" || true
  pass "a tampered download fails the fixed checksum refusal; nothing is installed and nothing starts"

  # 6. Unsupported platform: a fake uname answers an unsupported
  #    os/arch pair, and the install step refuses with the fixed
  #    message (the missing-pin-entry path — no fallback exists).
  local uw="$GATE_ROOT/lb-platform"
  fresh_work "$uw"
  CURRENT_RUN_ID="$rid"
  fakes="$uw/fakebin"
  mkdir -p "$fakes"
  cat >"$fakes/uname" <<'FAKE_UNAME'
#!/usr/bin/env bash
# Deterministic unsupported-platform probe: answers an os/arch pair no
# pin entry exists for.
case "$1" in
  -s) echo SunOS ;;
  -m) echo sun4u ;;
  *) /usr/bin/uname "$@" ;;
esac
FAKE_UNAME
  chmod +x "$fakes/uname"
  GATE_PATH_PREPEND="$fakes"
  rc=0
  run_step start-load-balancer "Install the cloud provider" "$uw" "-platform" || rc=$?
  unset GATE_PATH_PREPEND
  [ "$rc" -ne 0 ] || die "the install step survived an unsupported platform"
  grep -q 'unsupported platform for the pinned cloud-provider-kind binary' "$uw/logs/"*platform*Install*.log \
    || die "the unsupported-platform refusal is missing its fixed message (see $uw/logs)"
  [ ! -e "$uw/runner-temp/cloud-provider-kind" ] \
    || die "the install step created its directory despite the refused platform"
  pass "an unsupported platform is refused with the fixed message (missing pin entry, no fallback)"

  # 7. The lifecycle: create one minimal cluster, re-add the exclusion
  #    label gate-side (kind removes it on single-node clusters
  #    itself, so the probe must plant it to prove the removal), start
  #    the pair's provider, watch a LoadBalancer Service gain a
  #    non-pending EXTERNAL-IP and a kindccm-* container appear, then
  #    stop: no provider process, no kindccm-* container, the captured
  #    log emitted sanitized.
  local work="$GATE_ROOT/lb-lifecycle" sw="$GATE_ROOT/lb-start1"
  run_create_action "$work" "$rid" "count=1" "profile=minimal" \
    || die "the create action failed in the lb lifecycle (see the step log above)"
  local prefix state_root clusters clusters_file name kc ctx ip clog ccm waited mode \
    labeled names daemon_a
  prefix="$(github_output_get "$work/step-outputs/scope.output" prefix)"
  state_root="$(github_output_get "$work/step-outputs/scope.output" state_root)"
  clusters="$(github_output_get "$work/step-outputs/clusters.output" clusters)"
  clusters_file="$(github_output_get "$work/step-outputs/clusters.output" clusters_file)"
  jq -e . >/dev/null <<<"$clusters" || die "the clusters output is not valid JSON"
  [ -f "$clusters_file" ] && [ -r "$clusters_file" ] \
    || die "the clusters_file output does not point to a readable file"
  [ "$(cat "$clusters_file")" = "$clusters" ] \
    || die "the clusters_file content differs from the compatibility clusters output"
  mode="$(ls -ld "$clusters_file" | cut -c1-10)"
  [ "$mode" = -rw------- ] \
    || die "the clusters_file permissions are $mode, expected mktemp's private mode 600"
  case "$clusters_file" in
    "$work/runner-temp/"*) ;;
    *) die "the clusters_file output is outside the create action's RUNNER_TEMP" ;;
  esac
  pass "create emitted clusters_file under RUNNER_TEMP with mode 600; its content matches the compatible clusters JSON output"
  [ "$(jq 'length' <<<"$clusters")" = 1 ] || die "expected 1 cluster in the lb lifecycle"
  name="$(jq -r 'keys[0]' <<<"$clusters")"
  kc="$(jq -r --arg n "$name" '.[$n].kubeconfig' <<<"$clusters")"
  ctx="$(jq -r --arg n "$name" '.[$n].context' <<<"$clusters")"
  kubectl --request-timeout=30s --kubeconfig "$kc" --context "$ctx" label nodes --all \
    node.kubernetes.io/exclude-from-external-load-balancers= >/dev/null \
    || die "the gate could not re-add the exclusion label gate-side"
  labeled="$(kubectl --request-timeout=30s --kubeconfig "$kc" --context "$ctx" get nodes --no-headers \
    -l node.kubernetes.io/exclude-from-external-load-balancers \
    -o jsonpath='{.items[*].metadata.name}')" \
    || die "kubectl failed while checking the re-added exclusion label"
  grep -q . <<<"$labeled" \
    || die "the gate could not re-add the exclusion label gate-side — the removal probe cannot work"

  run_start_action "$sw" "$rid" "$clusters_file" \
    || die "the start action failed in the lb lifecycle (see the step log above)"
  # Tool status before content: a failed kubectl listing reads as an
  # empty answer, and an empty answer is the PASS here — so the
  # status is captured first and the content asserted after.
  labeled="$(kubectl --request-timeout=30s --kubeconfig "$kc" --context "$ctx" get nodes --no-headers \
    -l node.kubernetes.io/exclude-from-external-load-balancers \
    -o jsonpath='{.items[*].metadata.name}')" \
    || die "kubectl failed while checking the exclusion label after the start action"
  [ -z "$labeled" ] || die "the start action left the exclusion label on the nodes: $labeled"
  # The launch evidence: recorded before the launch, and recording the
  # installed executable's path — exactly what stop's ownership scan
  # verifies candidate processes against. The cleanup scope is
  # recorded beside it after the launch step proved the daemon
  # carried no provider-labeled container, and its payload is that
  # daemon's Docker server ID — the binding review round three's P1
  # asked for: stop removes labeled containers only from the daemon
  # this ID names.
  [ -f "$sw/runner-temp/cloud-provider-kind/launched" ] \
    || die "the start action wrote no launch marker"
  [ "$(cat "$sw/runner-temp/cloud-provider-kind/launched")" = "$sw/runner-temp/cloud-provider-kind/cloud-provider-kind" ] \
    || die "the launch marker does not record the installed executable's path"
  [ -f "$sw/runner-temp/cloud-provider-kind/cleanup-scope" ] \
    || die "the start action wrote no cleanup scope beside the launch marker"
  [ "$(cat "$sw/runner-temp/cloud-provider-kind/cleanup-scope")" = "$(docker info --format '{{.ID}}')" ] \
    || die "the cleanup scope record does not name the Docker daemon the launch step inspected"
  [ ! -e "$sw/runner-temp/cloud-provider-kind/provider.pid" ] \
    || die "a pidfile exists although nothing reads one"
  gate_owned_provider_pid "$sw/runner-temp/cloud-provider-kind/cloud-provider-kind" >/dev/null \
    || die "no live provider process owned by the launch marker after the start action"
  pass "start removed the re-added exclusion label, recorded the launch marker, and left a live owned provider"

  kubectl --request-timeout=30s --kubeconfig "$kc" --context "$ctx" apply -f - <<'LB_SERVICE' >/dev/null
apiVersion: v1
kind: Service
metadata:
  name: lb-probe
  namespace: default
spec:
  type: LoadBalancer
  selector:
    app: lb-probe
  ports:
  - port: 80
    targetPort: 8080
LB_SERVICE
  ip=""
  waited=0
  while [ -z "$ip" ]; do
    ip="$(kubectl --request-timeout=30s --kubeconfig "$kc" --context "$ctx" get svc lb-probe \
      -o jsonpath='{.status.loadBalancer.ingress[0].ip}' 2>/dev/null || true)"
    [ -n "$ip" ] && break
    sleep 5
    waited=$((waited + 5))
    if [ "$waited" -ge 240 ]; then
      die "the LoadBalancer Service never gained an EXTERNAL-IP (${waited}s; provider log: $(tail -n 5 "$sw/runner-temp/cloud-provider-kind/provider.log" 2>/dev/null || true))"
    fi
  done
  ccm="$(docker ps --format '{{.Names}}' | grep '^kindccm-' || true)"
  [ -n "$ccm" ] || die "no kindccm-* container while the provider ran"
  pass "a LoadBalancer Service gained the non-pending EXTERNAL-IP $ip with a kindccm-* container ($ccm)"

  run_stop_action "$sw" || die "the stop action failed in the lb lifecycle (see the step log above)"
  if gate_owned_provider_pid "$sw/runner-temp/cloud-provider-kind/cloud-provider-kind" >/dev/null; then
    die "a provider process owned by the launch marker outlived the stop action"
  fi
  # Leftover checks capture the listing's status first: a failed
  # empty docker ps must read as the failure it is, never as clean.
  names="$(docker ps -a --format '{{.Names}}')" \
    || die "docker ps failed while checking kindccm leftovers after the stop action"
  ccm="$(grep '^kindccm-' <<<"$names" || true)"
  [ -z "$ccm" ] || die "kindccm-* containers remain after the stop action: $ccm"
  labeled="$(docker ps -aq --filter label=io.x-k8s.cloud-provider-kind.cluster)" \
    || die "docker ps failed while checking provider-labeled leftovers after the stop action"
  [ -z "$labeled" ] || die "containers carrying the provider label remain after the stop action"
  [ ! -e "$sw/runner-temp/cloud-provider-kind/launched" ] \
    || die "a successful stop left the launch marker behind — a repeated stop would still be authorized"
  [ ! -e "$sw/runner-temp/cloud-provider-kind/cleanup-scope" ] \
    || die "a successful stop left the cleanup scope behind — a repeated stop would still be authorized"
  clog="$sw/logs/Clean_up_the_load_balancer_containers.log"
  grep -q '^kind-ocp| ' "$clog" \
    || die "the stop step emitted no sanitized provider log lines (see $clog)"
  if grep -v '^kind-ocp| ' "$clog" | grep -v '^cloud-provider-kind log (sanitized):$' | grep -q .; then
    die "the stop step emitted lines outside the sanitizer: $(grep -v '^kind-ocp| ' "$clog" | grep -v '^cloud-provider-kind log (sanitized):$')"
  fi
  grep -q 'FLAG: --gateway-channel="disabled"' "$clog" \
    || die "the sanitized provider log carries no provider content (see $clog)"
  pass "stop ended the lifecycle: no provider process, no kindccm-* container, the captured log emitted sanitized"

  # 9. One provider per job, refused BEFORE any mutation: plant a
  #    live provider beside the stopped one's clusters — the real
  #    binary the lifecycle just downloaded, pointed at podman (an
  #    uninstalled runtime), so it stays alive, lists nothing, and
  #    touches nothing. The FULL start action must refuse at its
  #    first step — before it un-excludes a node or replaces a
  #    binary — and the launch step must refuse again at its own gate
  #    (a provider could appear between the two). Neither refusal
  #    signals anything: the plant must outlive both. Planting a copy
  #    of a system binary would not work on macOS: Apple's
  #    platform-signed binaries are SIGKILLed when run from a copied
  #    path, so the probe reuses the provider binary.
  local pw="$GATE_ROOT/lb-second" plantedpid
  mkdir -p "$pw"
  mkdir -p "$GATE_ROOT/lb-provider-bin"
  cp "$sw/runner-temp/cloud-provider-kind/cloud-provider-kind" \
    "$GATE_ROOT/lb-provider-bin/cloud-provider-kind"
  KIND_EXPERIMENTAL_PROVIDER=podman \
    "$GATE_ROOT/lb-provider-bin/cloud-provider-kind" \
    --gateway-channel disabled --enable-lb-port-mapping \
    >>"$pw/planted.log" 2>&1 &
  plantedpid=$!
  wait_plant "$plantedpid" "$pw/planted.log" "the planted provider"
  # Probe A, the full action: re-add the exclusion label gate-side
  # (so the no-mutation assertion bites), run every start step, and
  # require the refusal at the first step with nothing mutated.
  kubectl --request-timeout=30s --kubeconfig "$kc" --context "$ctx" label nodes --all \
    node.kubernetes.io/exclude-from-external-load-balancers= >/dev/null \
    || die "the gate could not re-add the exclusion label for the second-provider probe"
  local pwfull="$GATE_ROOT/lb-second-full"
  rc=0
  run_start_action "$pwfull" "$rid" "$clusters_file" || rc=$?
  [ "$rc" -ne 0 ] || die "the full start action ran beside a live provider (the one-provider-per-job refusal did not fire)"
  grep -q 'only one provider per job' "$pwfull/logs/"*Validate*.log \
    || die "the pre-mutation second-provider refusal is missing from the first step (see $pwfull/logs)"
  labeled="$(kubectl --request-timeout=30s --kubeconfig "$kc" --context "$ctx" get nodes --no-headers \
    -l node.kubernetes.io/exclude-from-external-load-balancers \
    -o jsonpath='{.items[*].metadata.name}')" \
    || die "kubectl failed while checking the exclusion label after the refused start"
  grep -q . <<<"$labeled" \
    || die "the refused start still mutated the clusters (the exclusion label is gone)"
  [ ! -e "$pwfull/runner-temp/cloud-provider-kind" ] \
    || die "the refused start still installed or replaced a binary"
  [ ! -e "$pwfull/runner-temp/cloud-provider-kind/launched" ] \
    || die "the refused start still recorded a launch"
  kill -0 "$plantedpid" 2>/dev/null \
    || die "the refused start signaled the planted provider — a refusal must never signal"
  pass "a live provider makes the full start action refuse at its first step, before any mutation; the plant is untouched"
  # Probe B, the launch gate alone: the last check before the launch.
  local pwstep="$GATE_ROOT/lb-second-step"
  fresh_work "$pwstep"
  rc=0
  run_step start-load-balancer "Start the cloud provider" "$pwstep" "-second" || rc=$?
  [ "$rc" -ne 0 ] || die "the launch step ran beside a live provider (its own one-provider gate did not fire)"
  grep -q 'only one provider per job' "$pwstep/logs/"*second*Start*.log \
    || die "the launch-gate refusal is missing its fixed message (see $pwstep/logs)"
  [ ! -e "$pwstep/runner-temp/cloud-provider-kind/launched" ] \
    || die "the refused launch step still recorded a launch"
  [ ! -e "$pwstep/runner-temp/cloud-provider-kind/cleanup-scope" ] \
    || die "the refused launch step still recorded a cleanup scope"
  kill -0 "$plantedpid" 2>/dev/null \
    || die "the refused launch step signaled the planted provider — a refusal must never signal"
  kill "$plantedpid" 2>/dev/null || true
  wait "$plantedpid" 2>/dev/null || true
  pgrep -x "$PROVIDER_PATTERN" >/dev/null 2>&1 \
    && die "a provider process outlived the probe" || true
  pass "the launch step's own gate refuses too, before recording a launch; nothing was launched"

  # 9.5 Executable identity, the path-prefix collision (the review
  #     P1): the marker names a file path P, and beside the owned
  #     provider at exactly P runs a second copy of the binary whose
  #     executable PATH merely begins with P plus a space
  #     ("<P> isolated/cloud-provider-kind" — a directory whose name
  #     is the recorded path plus " isolated"). The old args= prefix
  #     compare flattened argv and matched BOTH (reproduced in the
  #     design record); the kernel-identity compare (Darwin ps -ww
  #     -o comm=) must signal ONLY the owned one — and must still
  #     kill it.
  local colw="$GATE_ROOT/lb-collide" colbin ownedpid colliderpid
  fresh_work "$colw"
  colbin="$colw/runner-temp/prefix-dir/cloud-provider-kind"
  mkdir -p "$colw/runner-temp/cloud-provider-kind" "$colw/runner-temp/prefix-dir/cloud-provider-kind isolated"
  cp "$GATE_ROOT/lb-provider-bin/cloud-provider-kind" "$colbin"
  cp "$GATE_ROOT/lb-provider-bin/cloud-provider-kind" "$colw/runner-temp/prefix-dir/cloud-provider-kind isolated/cloud-provider-kind"
  printf '%s\n' "$colbin" >"$colw/runner-temp/cloud-provider-kind/launched"
  KIND_EXPERIMENTAL_PROVIDER=podman "$colbin" \
    --gateway-channel disabled --enable-lb-port-mapping \
    >>"$colw/owned.log" 2>&1 &
  ownedpid=$!
  KIND_EXPERIMENTAL_PROVIDER=podman \
    "$colw/runner-temp/prefix-dir/cloud-provider-kind isolated/cloud-provider-kind" \
    --gateway-channel disabled --enable-lb-port-mapping \
    >>"$colw/collider.log" 2>&1 &
  colliderpid=$!
  wait_plant "$ownedpid" "$colw/owned.log" "the owned provider"
  wait_plant "$colliderpid" "$colw/collider.log" "the collider"
  run_stop_action "$colw" || die "stop failed in the collision probe (see the step log above)"
  grep -q 'no cloud-provider-kind launch by this action to clean up after' "$colw/logs/"*Clean_up*.log \
    || die "the collision probe's cleanup ran without a scope record (see $colw/logs)"
  kill -0 "$ownedpid" 2>/dev/null \
    && die "stop failed to signal the provider at the recorded path"
  kill -0 "$colliderpid" 2>/dev/null \
    || die "stop signaled the collider — its executable path only begins with the recorded one"
  wait "$ownedpid" 2>/dev/null || true
  kill "$colliderpid" 2>/dev/null || true
  wait "$colliderpid" 2>/dev/null || true
  pgrep -x "$PROVIDER_PATTERN" >/dev/null 2>&1 \
    && die "a provider process outlived the collision probe" || true
  pass "the path-prefix collision is rejected: only the executable at the recorded path is signaled; the spaced-path collider survives"

  # 10. Partial failure, SIGKILLed provider: start again (the label
  #    step is now the idempotent no-op path), let the provider
  #    recreate the envoy container, then SIGKILL it — the killed-step
  #    shape: a dead provider, its launch marker still recorded,
  #    containers left behind. Two daemon-binding refusals (10a
  #    below) run before the real cleanup: stop must refuse removal
  #    against any daemon but the recorded one. The real stop must
  #    then clean the containers itself, retire its evidence, and
  #    leave a planted post-stop labeled container alone on a
  #    repeated run (the review's repeated-stop defect: the marker
  #    used to persist, so a second stop removed whatever had
  #    appeared in the meantime).
  local sw2="$GATE_ROOT/lb-start2" provider_pid repeat_container="gate-lb-repeat-probe"
  labeled="$(docker ps -aq --filter label=io.x-k8s.cloud-provider-kind.cluster)" \
    || die "docker ps failed while checking for pre-existing labeled containers"
  [ -z "$labeled" ] \
    || die "labeled containers pre-exist the SIGKILL leg's start — the refusal probe below would never run"
  run_start_action "$sw2" "$rid" "$clusters_file" \
    || die "the start action failed in the SIGKILL leg (see the step log above)"
  [ -f "$sw2/runner-temp/cloud-provider-kind/cleanup-scope" ] \
    || die "the SIGKILL leg's start wrote no cleanup scope"
  waited=0
  while :; do
    ccm="$(docker ps --format '{{.Names}}' | grep '^kindccm-' || true)"
    [ -n "$ccm" ] && break
    sleep 5
    waited=$((waited + 5))
    if [ "$waited" -ge 240 ]; then
      die "the provider never recreated the kindccm-* container (${waited}s)"
    fi
  done
  provider_pid="$(gate_owned_provider_pid "$sw2/runner-temp/cloud-provider-kind/cloud-provider-kind")" \
    || die "no owned provider process to SIGKILL in the SIGKILL leg"
  kill -KILL "$provider_pid" 2>/dev/null || true
  waited=0
  while kill -0 "$provider_pid" 2>/dev/null; do
    sleep 1
    waited=$((waited + 1))
    [ "$waited" -ge 30 ] && die "the SIGKILLed provider is somehow still alive"
  done
  ccm="$(docker ps -a --format '{{.Names}}' | grep '^kindccm-' || true)"
  [ -n "$ccm" ] || die "no kindccm-* container survived the SIGKILLed provider — the cleanup probe has nothing to clean"

  # 10a. Daemon-bound cleanup (review round three's P1): the
  #      SIGKILLed provider's containers sit on the daemon the
  #      launch step recorded — the real one. A stop run whose
  #      docker CLI answers to a DIFFERENT daemon (a PATH shim
  #      serving its own server ID and a pre-existing labeled
  #      container, b7ea7b7ea7b7) must refuse removal: delete
  #      nothing, keep both records for a retry, fail the job with
  #      the fixed message — and the shim's call log must show the
  #      identity lookup as the ONLY docker call, so no listing or
  #      removal against B ever happened. The old code asked only
  #      whether the scope FILE existed (its payload was a constant
  #      label), so this exact fixture used to rm -f B's labeled
  #      container and retire the records (reproduced against the
  #      landed code before the fix, with two mock daemons). A stop
  #      run whose daemon cannot be identified at all (the shim's
  #      docker info fails) is the same refusal. The real stop run
  #      below then cleans up on the recorded daemon — the retained
  #      records kept it authorized.
  local dbin="$GATE_ROOT/lb-daemon-b"
  mkdir -p "$dbin"
  cat >"$dbin/docker" <<'FAKE_DOCKER_B'
#!/usr/bin/env bash
# Daemon-B stand-in: a foreign Docker server with its own ID and a
# pre-existing provider-labeled container (b7ea7b7ea7b7). Logs every
# invocation so the leg can assert the identity refusal fires before
# any listing or removal.
printf '%s\n' "docker $*" >>./docker-calls.log
case "$1" in
  info) printf '%s\n' '11111111-2222-3333-4444-555555555555' ;;
  ps)   printf '%s\n' 'b7ea7b7ea7b7' ;;
  *)    exit 0 ;;
esac
FAKE_DOCKER_B
  chmod +x "$dbin/docker"
  : >"$sw2/docker-calls.log"
  GATE_PATH_PREPEND="$dbin"
  rc=0
  run_stop_action "$sw2" || rc=$?
  unset GATE_PATH_PREPEND
  [ "$rc" -ne 0 ] || die "a stop run against a different daemon claimed success"
  grep -q 'is not the one the launch step recorded' "$sw2/logs/"*Clean_up*.log \
    || die "the daemon-mismatch refusal is missing its fixed message (see $sw2/logs)"
  [ "$(cat "$sw2/docker-calls.log")" = "docker info --format {{.ID}}" ] \
    || die "the mismatched stop made docker calls beyond the identity lookup: $(cat "$sw2/docker-calls.log")"
  [ -f "$sw2/runner-temp/cloud-provider-kind/launched" ] \
    || die "the mismatched stop retired the launch marker — the records must stay for a retry"
  [ -f "$sw2/runner-temp/cloud-provider-kind/cleanup-scope" ] \
    || die "the mismatched stop retired the cleanup scope — the records must stay for a retry"
  ccm="$(docker ps -a --format '{{.Names}}' | grep '^kindccm-' || true)"
  [ -n "$ccm" ] || die "the real daemon's kindccm-* containers vanished during the mismatched stop"
  cat >"$dbin/docker" <<'FAKE_DOCKER_DOWN'
#!/usr/bin/env bash
# Unidentifiable-daemon stand-in: the identity lookup itself fails,
# which must refuse removal exactly like a mismatch.
printf '%s\n' "docker $*" >>./docker-calls.log
exit 1
FAKE_DOCKER_DOWN
  chmod +x "$dbin/docker"
  : >"$sw2/docker-calls.log"
  GATE_PATH_PREPEND="$dbin"
  rc=0
  run_stop_action "$sw2" || rc=$?
  unset GATE_PATH_PREPEND
  [ "$rc" -ne 0 ] || die "a stop run that could not identify the daemon claimed success"
  grep -q 'cannot identify the Docker daemon' "$sw2/logs/"*Clean_up*.log \
    || die "the unidentifiable-daemon refusal is missing its fixed message (see $sw2/logs)"
  [ "$(cat "$sw2/docker-calls.log")" = "docker info --format {{.ID}}" ] \
    || die "the unidentifiable stop made docker calls beyond the identity lookup: $(cat "$sw2/docker-calls.log")"
  [ -f "$sw2/runner-temp/cloud-provider-kind/launched" ] && [ -f "$sw2/runner-temp/cloud-provider-kind/cleanup-scope" ] \
    || die "the unidentifiable stop retired the records — they must stay for a retry"
  ccm="$(docker ps -a --format '{{.Names}}' | grep '^kindccm-' || true)"
  [ -n "$ccm" ] || die "the real daemon's kindccm-* containers vanished during the unidentifiable stop"
  pass "cleanup authority is bound to the launch-inspected daemon: against a different daemon (or an unidentifiable one) stop removes nothing, keeps its records, and fails; the records kept the real daemon's cleanup authorized"

  # 10a1. The outstanding-launch guard, the start side of the same
  #       crashed lifecycle: the killed provider's records are still
  #       in place — marker and scope naming THIS daemon, its
  #       kindccm containers still on it — and a retry start whose
  #       docker now answers to the clean daemon B must refuse at
  #       its FIRST step while the marker remains. The old code
  #       passed every check, overwrote the cleanup scope at the
  #       launch (rebinding stop's removal authority to B), and
  #       stranded A's containers. The refusal names the daemon the
  #       scope record carries and the stop remedy, and mutates
  #       nothing — the surviving records keep the real stop below
  #       authorized. The launch step alone gets the same probe:
  #       planted records, B clean, and the guard must fire before
  #       the scope write it guards.
  daemon_a="$(docker info --format '{{.ID}}')" \
    || die "docker info failed while reading the real daemon's ID for the retry probe"
  kubectl --request-timeout=30s --kubeconfig "$kc" --context "$ctx" label nodes --all \
    node.kubernetes.io/exclude-from-external-load-balancers= >/dev/null \
    || die "the gate could not re-add the exclusion label for the retry probe"
  cat >"$dbin/docker" <<'FAKE_DOCKER_B_RETRY'
#!/usr/bin/env bash
# Daemon-B stand-in for the retry probe: a clean foreign daemon —
# its own server ID, no provider-labeled containers — so the old
# code's labeled-container check passed and the scope overwrite
# happened; the guard under test must refuse before that write.
printf '%s\n' "docker $*" >>./docker-calls.log
case "$1" in
  info) printf '%s\n' '99999999-8888-7777-6666-555555555555' ;;
  *)    exit 0 ;;
esac
FAKE_DOCKER_B_RETRY
  chmod +x "$dbin/docker"
  CURRENT_RUN_ID="$rid"
  GATE_PATH_PREPEND="$dbin"
  rc=0
  run_step start-load-balancer "Validate the inputs and unexclude the cluster nodes" "$sw2" "-retry" \
    "INPUT_CLUSTERS_FILE=$clusters_file" || rc=$?
  unset GATE_PATH_PREPEND
  [ "$rc" -ne 0 ] \
    || die "a start ran although a prior launch's marker was outstanding — the outstanding-launch refusal did not fire"
  grep -q 'still outstanding' "$sw2/logs/"*-retry*Validate*.log \
    || die "the outstanding-launch refusal is missing its fixed message (see $sw2/logs)"
  grep -qF "$daemon_a" "$sw2/logs/"*-retry*Validate*.log \
    || die "the outstanding-launch refusal does not name the daemon the scope record carries"
  [ "$(cat "$sw2/runner-temp/cloud-provider-kind/cleanup-scope")" = "$daemon_a" ] \
    || die "the refused retry rebound the cleanup scope to another daemon"
  [ -f "$sw2/runner-temp/cloud-provider-kind/launched" ] \
    || die "the refused retry retired the outstanding launch marker"
  labeled="$(kubectl --request-timeout=30s --kubeconfig "$kc" --context "$ctx" get nodes --no-headers \
    -l node.kubernetes.io/exclude-from-external-load-balancers \
    -o jsonpath='{.items[*].metadata.name}')" \
    || die "kubectl failed while checking the exclusion label after the refused retry"
  grep -q . <<<"$labeled" \
    || die "the refused retry still mutated the clusters (the exclusion label is gone)"
  pgrep -x "$PROVIDER_PATTERN" >/dev/null 2>&1 \
    && die "the refused retry started a provider" || true
  names="$(docker ps -a --format '{{.Names}}')" \
    || die "docker ps failed while checking the SIGKILL leg's containers during the retry probe"
  ccm="$(grep '^kindccm-' <<<"$names" || true)"
  [ -n "$ccm" ] \
    || die "the real daemon's kindccm-* containers vanished during the retry probe"
  local rstep="$GATE_ROOT/lb-retry-step"
  fresh_work "$rstep"
  mkdir -p "$rstep/runner-temp/cloud-provider-kind"
  printf '%s\n' "$rstep/runner-temp/cloud-provider-kind/cloud-provider-kind" \
    >"$rstep/runner-temp/cloud-provider-kind/launched"
  printf '%s\n' "$daemon_a" >"$rstep/runner-temp/cloud-provider-kind/cleanup-scope"
  CURRENT_RUN_ID="$rid"
  GATE_PATH_PREPEND="$dbin"
  rc=0
  run_step start-load-balancer "Start the cloud provider" "$rstep" "-retry" || rc=$?
  unset GATE_PATH_PREPEND
  [ "$rc" -ne 0 ] \
    || die "the launch step ran although an earlier launch's marker was outstanding"
  grep -q 'still outstanding' "$rstep/logs/"*-retry*Start*.log \
    || die "the launch step's outstanding-launch refusal is missing its fixed message (see $rstep/logs)"
  grep -qF "$daemon_a" "$rstep/logs/"*-retry*Start*.log \
    || die "the launch step's refusal does not name the daemon the scope record carries"
  [ "$(cat "$rstep/runner-temp/cloud-provider-kind/cleanup-scope")" = "$daemon_a" ] \
    || die "the refused launch overwrote the cleanup scope — a retry must never rebind cleanup authority"
  [ "$(cat "$rstep/runner-temp/cloud-provider-kind/launched")" = "$rstep/runner-temp/cloud-provider-kind/cloud-provider-kind" ] \
    || die "the refused launch modified the outstanding marker"
  pgrep -x "$PROVIDER_PATTERN" >/dev/null 2>&1 \
    && die "the refused launch started a provider" || true
  pass "an outstanding launch refuses the retry at both of the start action's own gates — the first step ahead of every mutation, the launch step ahead of the scope write — naming the recorded daemon, mutating nothing, and keeping every record intact"

  # 10a2. The refusals' log safety: the scope record's content is
  #       untrusted bytes, and the runner parses workflow commands
  #       anywhere on a log line — a crafted record must never reach
  #       the log as its own bytes, only as the fixed refusal that
  #       names no ID. Both gates get the probe, because the display
  #       rule is duplicated in both steps.
  local cscope='99999999-8888-7777-6666-555555555555##[add-mask::forged] ::stop-commands::forged'
  local cw="$GATE_ROOT/lb-crafted-scope"
  fresh_work "$cw"
  mkdir -p "$cw/runner-temp/cloud-provider-kind"
  printf '%s\n' "$cw/runner-temp/cloud-provider-kind/cloud-provider-kind" \
    >"$cw/runner-temp/cloud-provider-kind/launched"
  printf '%s\n' "$cscope" >"$cw/runner-temp/cloud-provider-kind/cleanup-scope"
  CURRENT_RUN_ID="$rid"
  rc=0
  run_step start-load-balancer "Validate the inputs and unexclude the cluster nodes" "$cw" "-crafted" \
    "INPUT_CLUSTERS_FILE=$clusters_file" || rc=$?
  [ "$rc" -ne 0 ] \
    || die "a start ran although the outstanding scope record was crafted — the refusal did not fire"
  grep -q 'still outstanding' "$cw/logs/"*-crafted*Validate*.log \
    || die "the crafted-scope refusal is missing its fixed message (see $cw/logs)"
  grep -q 'not a displayable daemon ID' "$cw/logs/"*-crafted*Validate*.log \
    || die "the crafted scope record was not refused as non-displayable (see $cw/logs)"
  grep -qF '##[add-mask' "$cw/logs/"*-crafted*Validate*.log \
    && die "the refusal echoed the crafted record — the runner parses workflow commands from the log" || true
  grep -qF '::stop-commands' "$cw/logs/"*-crafted*Validate*.log \
    && die "the refusal echoed the crafted record — the runner parses workflow commands from the log" || true
  [ "$(cat "$cw/runner-temp/cloud-provider-kind/cleanup-scope")" = "$cscope" ] \
    || die "the refused start overwrote the crafted scope record"
  [ -f "$cw/runner-temp/cloud-provider-kind/launched" ] \
    || die "the refused start retired the outstanding launch marker"
  local cwstep="$GATE_ROOT/lb-crafted-scope-step"
  fresh_work "$cwstep"
  mkdir -p "$cwstep/runner-temp/cloud-provider-kind"
  printf '%s\n' "$cwstep/runner-temp/cloud-provider-kind/cloud-provider-kind" \
    >"$cwstep/runner-temp/cloud-provider-kind/launched"
  printf '%s\n' "$cscope" >"$cwstep/runner-temp/cloud-provider-kind/cleanup-scope"
  CURRENT_RUN_ID="$rid"
  GATE_PATH_PREPEND="$dbin"
  rc=0
  run_step start-load-balancer "Start the cloud provider" "$cwstep" "-crafted" || rc=$?
  unset GATE_PATH_PREPEND
  [ "$rc" -ne 0 ] \
    || die "the launch step ran although the outstanding scope record was crafted — its refusal did not fire"
  grep -q 'still outstanding' "$cwstep/logs/"*-crafted*Start*.log \
    || die "the launch step's crafted-scope refusal is missing its fixed message (see $cwstep/logs)"
  grep -q 'not a displayable daemon ID' "$cwstep/logs/"*-crafted*Start*.log \
    || die "the launch step did not refuse the crafted record as non-displayable (see $cwstep/logs)"
  grep -qF '##[add-mask' "$cwstep/logs/"*-crafted*Start*.log \
    && die "the launch step's refusal echoed the crafted record — the runner parses workflow commands from the log" || true
  grep -qF '::stop-commands' "$cwstep/logs/"*-crafted*Start*.log \
    && die "the launch step's refusal echoed the crafted record — the runner parses workflow commands from the log" || true
  [ "$(cat "$cwstep/runner-temp/cloud-provider-kind/cleanup-scope")" = "$cscope" ] \
    || die "the refused launch overwrote the crafted scope record — a crafted record must never rebind cleanup authority"
  [ "$(cat "$cwstep/runner-temp/cloud-provider-kind/launched")" = "$cwstep/runner-temp/cloud-provider-kind/cloud-provider-kind" ] \
    || die "the refused launch modified the outstanding marker"
  pass "a crafted cleanup-scope record is refused at both of the start action's gates as non-displayable, its bytes never reaching the log, and every record survives"

  run_stop_action "$sw2" || die "the stop action failed in the SIGKILL leg (see the step log above)"
  if gate_owned_provider_pid "$sw2/runner-temp/cloud-provider-kind/cloud-provider-kind" >/dev/null; then
    die "a provider process outlived the stop action"
  fi
  names="$(docker ps -a --format '{{.Names}}')" \
    || die "docker ps failed while checking kindccm leftovers after the SIGKILL leg's stop"
  ccm="$(grep '^kindccm-' <<<"$names" || true)"
  [ -z "$ccm" ] || die "kindccm-* containers remain after the SIGKILL leg's stop: $ccm"
  [ ! -e "$sw2/runner-temp/cloud-provider-kind/launched" ] && [ ! -e "$sw2/runner-temp/cloud-provider-kind/cleanup-scope" ] \
    || die "the SIGKILL leg's stop left its evidence behind — a repeated stop would still be authorized"
  pass "a SIGKILLed provider's leftovers (leftover containers) are fully cleaned by stop, and the evidence is retired"

  # 10b. The repeated stop: a labeled container appears after the
  #      successful stop, and a second stop run must touch neither
  #      it nor anything else — the retired evidence authorizes
  #      nothing, whatever carries the label now.
  docker run -d --name "$repeat_container" \
    --label io.x-k8s.cloud-provider-kind.cluster=repeat-probe \
    ubuntu:24.04 sleep 300 >/dev/null \
    || die "could not plant the post-stop labeled container"
  run_stop_action "$sw2" || die "the repeated stop failed (see the step log above)"
  grep -q 'no cloud-provider-kind launch by this action to stop' "$sw2/logs/"*Stop_the_cloud_provider.log \
    || die "the repeated stop's signaling step is missing its no-launch note"
  grep -q 'no cloud-provider-kind launch by this action to clean up after' "$sw2/logs/"*Clean_up*.log \
    || die "the repeated stop's cleanup step is missing its no-launch note"
  [ -n "$(docker ps -aq --filter "name=$repeat_container")" ] \
    || die "the repeated stop removed a labeled container that appeared after the first stop — retired authority must remove nothing"
  pass "a repeated stop is a full no-op: the post-stop labeled container survives and both steps report no launch"

  # 10c. Start refuses beside provider-labeled containers: upstream's
  #      own shutdown sweep (v0.12.0 Controller.cleanup, verified in
  #      the design record) lists by the bare label key and deletes
  #      EVERY container carrying it, whatever its value — so this
  #      pair cannot preserve another lifecycle's labeled objects,
  #      and the launch step must refuse that setup BEFORE it writes
  #      any evidence or launches anything. The full action runs
  #      against the repeated-stop plant still on the daemon: fixed
  #      refusal message, plant untouched, no evidence, no provider.
  local rw="$GATE_ROOT/lb-refuse"
  rc=0
  run_start_action "$rw" "$rid" "$clusters_file" || rc=$?
  [ "$rc" -ne 0 ] || die "the full start action ran although the daemon carried provider-labeled containers"
  grep -q 'already carries cloud-provider-kind load balancer containers' "$rw/logs/"*Start_the_cloud_provider.log \
    || die "the labeled-containers refusal is missing from the launch step (see $rw/logs)"
  [ ! -e "$rw/runner-temp/cloud-provider-kind/launched" ] \
    || die "the refused launch still recorded a launch"
  [ ! -e "$rw/runner-temp/cloud-provider-kind/cleanup-scope" ] \
    || die "the refused launch still recorded a cleanup scope"
  pgrep -x "$PROVIDER_PATTERN" >/dev/null 2>&1 \
    && die "the refused launch still started a provider" || true
  [ -n "$(docker ps -aq --filter "name=$repeat_container")" ] \
    || die "the refused start removed the foreign labeled container — a refusal must never delete"
  docker rm -f "$repeat_container" >/dev/null \
    || die "could not remove the planted repeat container after the refusal probe"
  pass "a start beside provider-labeled containers refuses at its launch step with the fixed message; the plant survives and no evidence is written"

  # 11. Partial failure, provider dead on arrival: a fake provider
  #     binary that emits one log line and exits at once. The launch
  #     step records the marker, launches, and fails its own liveness
  #     poll — the start-killed-shortly-after-the-launch shape. Stop
  #     must still succeed: no owned process to signal, the captured
  #     log emitted sanitized, and (no provider ever reconciled) no
  #     containers to remove.
  local iw="$GATE_ROOT/lb-deadonarrival"
  fresh_work "$iw"
  CURRENT_RUN_ID="$rid"
  mkdir -p "$iw/runner-temp/cloud-provider-kind"
  cat >"$iw/runner-temp/cloud-provider-kind/cloud-provider-kind" <<'FAKE_PROVIDER'
#!/usr/bin/env bash
# Dies-at-once provider stand-in: one log line, then exit 1.
echo "fake provider: launched and dying at once"
exit 1
FAKE_PROVIDER
  chmod +x "$iw/runner-temp/cloud-provider-kind/cloud-provider-kind"
  rc=0
  run_step start-load-balancer "Start the cloud provider" "$iw" "-dead" || rc=$?
  [ "$rc" -ne 0 ] || die "the launch step survived a provider that dies at once"
  grep -q 'exited immediately after launch' "$iw/logs/"*dead*Start*.log \
    || die "the dead-on-arrival launch is missing its fixed message (see $iw/logs)"
  [ -f "$iw/runner-temp/cloud-provider-kind/launched" ] \
    || die "the launch step wrote no marker before launching — stop would be left unauthorized"
  [ -f "$iw/runner-temp/cloud-provider-kind/cleanup-scope" ] \
    || die "the launch step wrote no cleanup scope before launching — stop's cleanup would be left unauthorized"
  run_stop_action "$iw" || die "the stop action failed after a dead-on-arrival provider (see the step log above)"
  grep -q 'no cloud-provider-kind process to stop' "$iw/logs/"*Stop_the_cloud_provider.log \
    || die "the dead-on-arrival stop is missing its no-process note (see $iw/logs)"
  grep -q 'kind-ocp| fake provider: launched and dying at once' "$iw/logs/"*Clean_up*.log \
    || die "the dead-on-arrival stop did not emit the captured log sanitized (see $iw/logs)"
  [ ! -e "$iw/runner-temp/cloud-provider-kind/launched" ] && [ ! -e "$iw/runner-temp/cloud-provider-kind/cleanup-scope" ] \
    || die "the dead-on-arrival stop left its evidence behind — a repeated stop would still be authorized"
  pass "a provider that dies at once fails the launch step after recording both records; stop succeeds, signals nothing, emits the log sanitized, and retires its evidence"

  # 11a. Partial failure, delayed exit: a stand-in alive through
  #      every in-loop probe (each runs before its sleep) that dies
  #      inside the last sleep — the exact shape the loop alone
  #      reported as success. The final probe after the last sleep
  #      must fail the launch with the same fixed diagnostic; the
  #      records are already written, so stop stays authorized, and
  #      the stop after it succeeds and retires them (mirrors the
  #      dead-on-arrival leg). Deterministic: the stand-in dies at
  #      4.5s — after the fifth in-loop probe (~4s), before the
  #      final probe (five sleeps run at least five seconds).
  local dw="$GATE_ROOT/lb-delayedexit"
  fresh_work "$dw"
  CURRENT_RUN_ID="$rid"
  mkdir -p "$dw/runner-temp/cloud-provider-kind"
  cat >"$dw/runner-temp/cloud-provider-kind/cloud-provider-kind" <<'FAKE_PROVIDER_DELAYED'
#!/usr/bin/env bash
# Delayed-exit provider stand-in: alive through every in-loop probe
# (each runs before its sleep), then dies inside the last one —
# only the final probe after the last sleep can catch it.
echo "fake provider: alive through the poll, dying at 4.5s"
sleep 4.5
exit 1
FAKE_PROVIDER_DELAYED
  chmod +x "$dw/runner-temp/cloud-provider-kind/cloud-provider-kind"
  rc=0
  run_step start-load-balancer "Start the cloud provider" "$dw" "-delayed" || rc=$?
  [ "$rc" -ne 0 ] \
    || die "the launch step survived a provider that dies during the last poll sleep — the final liveness probe is missing"
  grep -q 'exited immediately after launch' "$dw/logs/"*delayed*Start*.log \
    || die "the delayed-exit launch is missing its fixed message (see $dw/logs)"
  [ -f "$dw/runner-temp/cloud-provider-kind/launched" ] \
    || die "the delayed-exit launch step wrote no marker before launching — stop would be left unauthorized"
  [ -f "$dw/runner-temp/cloud-provider-kind/cleanup-scope" ] \
    || die "the delayed-exit launch step wrote no cleanup scope before launching — stop's cleanup would be left unauthorized"
  run_stop_action "$dw" || die "the stop action failed after a delayed-exit provider (see the step log above)"
  grep -q 'no cloud-provider-kind process to stop' "$dw/logs/"*Stop_the_cloud_provider.log \
    || die "the delayed-exit stop is missing its no-process note (see $dw/logs)"
  grep -q 'kind-ocp| fake provider: alive through the poll, dying at 4.5s' "$dw/logs/"*Clean_up*.log \
    || die "the delayed-exit stop did not emit the captured log sanitized (see $dw/logs)"
  [ ! -e "$dw/runner-temp/cloud-provider-kind/launched" ] && [ ! -e "$dw/runner-temp/cloud-provider-kind/cleanup-scope" ] \
    || die "the delayed-exit stop left its evidence behind — a repeated stop would still be authorized"
  pass "a provider that outlives every in-loop probe but dies during the last sleep still fails the launch step; stop succeeds and retires its evidence"

  # 12. Stop without start, beside foreign look-alikes (the review
  #     regression): no marker in this work dir, but the machine
  #     carries a live unrelated same-comm provider process (a second
  #     copy of the real binary, podman-pointed, alive and touching
  #     nothing) and the daemon carries a pre-existing container with
  #     the provider's own label. Stop must touch NEITHER: the old
  #     behavior killed anything the name matched and removed any
  #     labeled container, with no launch evidence at all.
  local nw="$GATE_ROOT/lb-nostart" plantedpid planted_container="gate-lb-foreign-probe"
  fresh_work "$nw"
  KIND_EXPERIMENTAL_PROVIDER=podman \
    "$GATE_ROOT/lb-provider-bin/cloud-provider-kind" \
    --gateway-channel disabled --enable-lb-port-mapping \
    >>"$nw/planted.log" 2>&1 &
  plantedpid=$!
  docker run -d --name "$planted_container" \
    --label io.x-k8s.cloud-provider-kind.cluster=foreign-probe \
    ubuntu:24.04 sleep 300 >/dev/null \
    || die "could not plant the pre-existing labeled container"
  wait_plant "$plantedpid" "$nw/planted.log" "the planted provider"
  run_stop_action "$nw" || die "stop failed when start never ran (see the step log above)"
  grep -q 'no cloud-provider-kind launch by this action to stop' "$nw/logs/"*Stop_the_cloud_provider.log \
    || die "the stop-without-start log is missing its no-launch note (see $nw/logs)"
  grep -q 'no cloud-provider-kind launch by this action to clean up after' "$nw/logs/"*Clean_up*.log \
    || die "the stop-without-start cleanup log is missing its no-launch note (see $nw/logs)"
  kill -0 "$plantedpid" 2>/dev/null \
    || die "stop signaled the unrelated same-comm process — no launch evidence authorized that"
  [ -n "$(docker ps -aq --filter "name=$planted_container")" ] \
    || die "stop removed the pre-existing labeled container — no launch evidence authorized that"
  pass "stop without start is a no-op that touches nothing: the same-comm process and the pre-existing labeled container survive"

  # 13. Marker without the scope record, candidate foreign: a
  #     hand-written marker naming a binary that never ran, beside
  #     the same live foreign candidate and labeled container. Stop
  #     must signal NOTHING — the candidate's kernel-recorded
  #     executable is a different path — and remove NOTHING: the
  #     cleanup authority needs the scope record too, and without
  #     it the labeled container is somebody else's (the review's
  #     reversed expectation: this leg used to require the plant's
  #     removal). The stop must not consume the marker either —
  #     retirement happens only on the authorized path.
  local ow="$GATE_ROOT/lb-foreigncandidate"
  fresh_work "$ow"
  mkdir -p "$ow/runner-temp/cloud-provider-kind"
  printf '%s\n' "$ow/runner-temp/cloud-provider-kind/cloud-provider-kind" \
    >"$ow/runner-temp/cloud-provider-kind/launched"
  run_stop_action "$ow" || die "stop failed with a marker and a foreign candidate (see the step log above)"
  grep -q 'no cloud-provider-kind process to stop' "$ow/logs/"*Stop_the_cloud_provider.log \
    || die "the foreign-candidate stop is missing its no-process note (see $ow/logs)"
  grep -q 'no cloud-provider-kind launch by this action to clean up after' "$ow/logs/"*Clean_up*.log \
    || die "the foreign-candidate cleanup is missing its no-launch note (see $ow/logs)"
  kill -0 "$plantedpid" 2>/dev/null \
    || die "stop signaled the foreign same-comm process — its kernel-recorded executable is a different path"
  [ -n "$(docker ps -aq --filter "name=$planted_container")" ] \
    || die "stop removed the labeled container although no scope record authorized a cleanup"
  [ -e "$ow/runner-temp/cloud-provider-kind/launched" ] \
    || die "the unauthorized stop consumed the hand-written marker — retirement belongs to the authorized path only"
  pass "a marker without the scope record signals nothing (the foreign candidate survives) and removes nothing (the labeled container survives)"

  # 13a. Scope without the marker: the shape an interrupted start
  #      leaves when it is killed between the scope write and the
  #      marker write (start writes the scope first on purpose).
  #      Neither stop step may act on it: nothing signaled, nothing
  #      removed, the scope record untouched.
  local sow="$GATE_ROOT/lb-scopeonly"
  fresh_work "$sow"
  mkdir -p "$sow/runner-temp/cloud-provider-kind"
  docker info --format '{{.ID}}' >"$sow/runner-temp/cloud-provider-kind/cleanup-scope"
  run_stop_action "$sow" || die "stop failed with a scope record but no marker (see the step log above)"
  grep -q 'no cloud-provider-kind launch by this action to stop' "$sow/logs/"*Stop_the_cloud_provider.log \
    || die "the scope-only stop is missing its no-launch note (see $sow/logs)"
  grep -q 'no cloud-provider-kind launch by this action to clean up after' "$sow/logs/"*Clean_up*.log \
    || die "the scope-only cleanup is missing its no-launch note (see $sow/logs)"
  [ -e "$sow/runner-temp/cloud-provider-kind/cleanup-scope" ] \
    || die "the unauthorized stop consumed the scope record — retirement belongs to the authorized path only"
  [ -n "$(docker ps -aq --filter "name=$planted_container")" ] \
    || die "the scope-only stop removed the labeled container — no marker means no authority"
  kill "$plantedpid" 2>/dev/null || true
  wait "$plantedpid" 2>/dev/null || true
  docker rm -f "$planted_container" >/dev/null \
    || die "could not remove the planted labeled container after the stop legs"
  pgrep -x "$PROVIDER_PATTERN" >/dev/null 2>&1 \
    && die "a provider process outlived the stop-without-start legs" || true
  pass "a scope record without the marker (the interrupted-between-writes shape) stops and removes nothing, and the record survives untouched"

  # 14. Delete the cluster through the delete action, then assert the
  #     whole prefix is gone.
  run_delete_action "$GATE_ROOT/lb-delete" "$prefix" "$state_root"
  assert_clean "$work" "$prefix" "$state_root"
}

usage() {
  # The whole header comment block, self-locating: print comment
  # lines from line 2 and stop at the first line that is not one,
  # so header edits cannot silently fall outside a fixed range.
  awk 'NR>1 && /^#/ {sub(/^# ?/, ""); print; next} NR>1 {exit}' "$0"
}

case "${1:-}" in
  yaml) gate_yaml ;;
  smoke) gate_smoke ;;
  e2e) preflight_docker; gate_e2e ;;
  failure) preflight_docker; gate_failure ;;
  verifykill) preflight_docker; gate_failure_verifykill ;;
  spaced) preflight_docker; gate_spaced ;;
  lb) preflight_docker; gate_lb ;;
  all) gate_yaml; gate_smoke; preflight_docker; gate_e2e; gate_failure; gate_failure_verifykill; gate_spaced; gate_lb ;;
  *) usage; exit 2 ;;
esac
# go marks its module cache read-only (0444 files, 0555 dirs); make
# the shared GOPATH user-writable so the scratch root is removable,
# then drop it. Only this run's self-created tree is touched.
chmod -R u+w "$GATE_ROOT/gopath" 2>/dev/null || true
rm -rf "$GATE_ROOT"
echo "ALL PASS"
