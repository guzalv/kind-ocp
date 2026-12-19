# yaml scenario of the local gate, sourced by tools/local-gate.sh
# (which carries the harness design and the usage text); this
# file runs under that script's set -euo pipefail. Full record:
#
#   yaml    A: staged YAML parses; the shared lib parses; remote
#             pins resolve on GitHub; injection, pin-shape, and
#             step-sequence invariants hold — over the four actions
#             and the self-test explicitly, so nothing is lost when
#             MOVE.md or STAGING.md relocates them

gate_yaml() {
  echo "=== yaml: staged files parse and hold their invariants"
  local f
  for f in "$CREATE_YML" "$DELETE_YML" "$START_YML" "$STOP_YML" "$SELF_TEST_YML"; do
    yq eval '.' "$f" >/dev/null
  done
  pass "all staged YAML parses"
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
  [ -f "$ACTIONS_DIR/lib.sh" ] || die "the shared lib $ACTIONS_DIR/lib.sh is missing — the actions source it through ACTION_LIB"
  bash -n "$ACTIONS_DIR/lib.sh" || die "$ACTIONS_DIR/lib.sh does not parse under bash -n"
  if grep -Fq '${{' "$ACTIONS_DIR/lib.sh"; then
    die "$ACTIONS_DIR/lib.sh carries a \${{ }} expression — it is sourced into run: scripts"
  fi
  pass "the shared lib is present, parses, and holds the no-\${{ }} invariant"
  # The trigger and pin checks below run over the four actions and
  # the self-test EXPLICITLY: a directory scan would lose the staged
  # pair (it lives under action/ during a round) or the self-test
  # (staged under action/workflows/ during the round, operative
  # under .github/workflows/ after the placement) — SELF_TEST_YML
  # resolves to whichever copy the tree holds.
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
    yml="$ACTIONS_DIR/$action/action.yml"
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
    grep -Fq -- '--version "${INPUT_KIND_OCP_VERSION:?kind_ocp_version input is empty}"' <<<"$install_run" \
      || die "$yml: the opt-in branch must pin the tag on install.sh"
    grep -Fq 'ko_run_tool env GOBIN="$install_dir" go install' <<<"$install_run" \
      || die "$yml: the default source-install branch is missing"
  done
  pass "source installation stays default; the opt-in branch reuses the repository's install.sh through the log wrapper"
}

