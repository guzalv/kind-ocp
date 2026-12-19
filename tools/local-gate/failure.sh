# failure scenario of the local gate, sourced by tools/local-gate.sh
# (which carries the harness design and the usage text); this
# file runs under that script's set -euo pipefail. Full record:
#
#   failure C: a create killed mid-run (its own process group only)
#             still exposed prefix/state_root; the v0.4.4 delete
#             contract refuses the half-created prefix (no state
#             record, so no ownership proof: the refusal names the
#             prefix, deletes nothing, offers the scoped --recover
#             command), and the documented --recover path cleans it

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
    | (source "$ACTIONS_DIR/lib.sh" && ko_neutralize_log))" \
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

