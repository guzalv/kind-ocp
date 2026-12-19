# verifykill scenario of the local gate, sourced by tools/local-gate.sh
# (which carries the harness design and the usage text); this
# file runs under that script's set -euo pipefail. Full record:
#
#   verifykill C2: a create killed mid-verify (its own process
#             group only) still exposed prefix/state_root and the
#             clusters output; the self-sufficient always() delete
#             proves ownership of the written records and cleans
#             the prefix (complements failure C: records bound vs
#             unproven candidates)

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

