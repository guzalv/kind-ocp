# spaced scenario of the local gate, sourced by tools/local-gate.sh
# (which carries the harness design and the usage text); this
# file runs under that script's set -euo pipefail. Full record:
#
#   spaced  D: a state root containing a space keeps the clusters
#             JSON valid and usable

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

