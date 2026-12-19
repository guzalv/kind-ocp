# lib.sh — the local gate's harness: startup checks (paths, staged
# files, scratch root), the recorded step wiring, the step runner,
# the action drivers, and the shared fixtures. Sourced by
# tools/local-gate.sh, which sets REPO and runs everything under its
# own `set -euo pipefail`; never executed standalone.

# The MOVE.md handoff landed: the actions and the self-test live in
# the live tree, and nothing remains under action/. The gate checks
# exactly the files GitHub runs; a leftover action/create directory
# must not flip it onto a layout GitHub no longer runs.
ACTIONS_DIR="$REPO/.github/actions"
SELF_TEST_YML="$REPO/.github/workflows/action-self-test.yaml"
# The self-test change was staged under tools/ci/ while .github was
# owner-session-only; the placement git mv removed that copy, so the
# placed file resolved above is the one this gate checks. Any entry
# at the staging path — a leftover or a reappearance — must never
# shadow it; the check after GATE_ROOT dies naming both paths, the
# same placed-file-only refusal test/integration's self-test contract
# guard applies.
SELF_TEST_STAGED_YML="$REPO/tools/ci/action-self-test-staging.yaml"
CREATE_YML="$ACTIONS_DIR/create/action.yml"
DELETE_YML="$ACTIONS_DIR/delete/action.yml"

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

# The LoadBalancer pair is operative under .github/actions/ after
# the STAGING.md placement; nothing remains staged, and the gate
# checks exactly the files GitHub runs.
START_YML="$ACTIONS_DIR/start-load-balancer/action.yml"
STOP_YML="$ACTIONS_DIR/stop-load-balancer/action.yml"
[ -f "$START_YML" ] || die "the start-load-balancer action is missing operative ($START_YML)"
[ -f "$STOP_YML" ] || die "the stop-load-balancer action is missing operative ($STOP_YML)"

# Fail fast, before any scenario runs: a staging copy beside the
# placed workflow would make the gate check a file GitHub never runs.
# -L beside -e so a dangling symlink (which -e misses) refuses too.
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
        'ACTION_LIB=${{ github.action_path }}/../lib.sh'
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
        'ACTION_LIB=${{ github.action_path }}/../lib.sh'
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
            [ -f "$ACTIONS_DIR/lib.sh" ] \
              || die "$yml: ACTION_LIB points at the shared lib, but $ACTIONS_DIR/lib.sh does not exist"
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

# action_yml_dir ACTION — the directory the named action's action.yml
# lives in: the whole action tree is operative under .github/actions/
# after the placement, so every action resolves there (the create and
# delete tree also carries the shared lib.sh all of them source).
action_yml_dir() {
  printf '%s\n' "$ACTIONS_DIR"
}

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
  yml="$(action_yml_dir "$action")/$action/action.yml"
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
  # bug, not a silent empty. ACTION_LIB and ACTION_INSTALLER are
  # recorded wiring but are supplied by the harness itself (the
  # staged lib's path, and the repo-root install.sh the final
  # layout's action_path reference resolves to — the gate-side
  # equivalent of the runner-resolved mappings), never by the
  # scenario, so they are not part of the caller-supplied set.
  expected_keys="$(expected_step_env "$action" "$want" | sed 's/=.*//' | grep -Ev '^ACTION_(LIB|INSTALLER)$' | LC_ALL=C sort)"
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
    # ACTION_LIB and ACTION_INSTALLER are supplied only when the
    # step's recorded wiring maps them: a script that references
    # either without the mapping must fail under set -u here exactly
    # as it would on a real runner — an unconditional export would
    # mask that bug.
    case "$(expected_step_env "$action" "$want")" in
      *ACTION_LIB=*) export ACTION_LIB="$ACTIONS_DIR/lib.sh" ;;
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

