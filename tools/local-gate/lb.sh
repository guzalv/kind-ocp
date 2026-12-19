# lb scenario of the local gate, sourced by tools/local-gate.sh
# (which carries the harness design and the usage text); this
# file runs under that script's set -euo pipefail. Full record:
#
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

gate_lb() {
  echo "=== lb: the opt-in LoadBalancer pair — wiring, refusals, probes, lifecycle, partial failure"
  local rid="${RUN_ID}4"
  local action yml n i fakes rc=0

  # 1. Static wiring, both new actions — purely structural, the same
  #    check the smoke scenario runs over create/delete: every run
  #    step must carry exactly the recorded wiring, and the (empty)
  #    outputs sections must map exactly.
  for action in start-load-balancer stop-load-balancer; do
    yml="$(action_yml_dir "$action")/$action/action.yml"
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
    yml="$(action_yml_dir "$action")/$action/action.yml"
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

