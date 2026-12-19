# e2e scenario of the local gate, sourced by tools/local-gate.sh
# (which carries the harness design and the usage text); this
# file runs under that script's set -euo pipefail. Full record:
#
#   e2e     B+D: a default-input create of 2 full-profile clusters
#             through the create action's own scripts, the output
#             contract, verify-failure propagation, delete, clean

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

