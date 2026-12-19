# Consumer GitHub Actions — the create/delete composite pair

Retroactive backfill (2026-12-15): reconstructed from git history, design records, and the ledger; not written at implementation time.

Standing rationale, contract decisions, and the local-gate design live in the design record: [docs/design/consumer-github-actions.md](../design/consumer-github-actions.md) (§8). This file records the change events.

## 2026-12-19 — local-gate split: a dispatcher plus per-scenario files (no behavior change)

**Status:** Draft PR #43, branch `local-gate-split`; full gate green on it. **Commits:** `9ca4817` (the split), plus the worklog commit.

### What
- `tools/local-gate.sh` (3475 lines) becomes a 126-line entry point sourcing `tools/local-gate/lib.sh` (startup checks, recorded step wiring, step runner, action drivers, shared fixtures — scenario-free by construction) and one file per scenario under `tools/local-gate/` (`yaml`, `smoke`, `e2e`, `failure`, `verifykill`, `spaced`, `lb`), each carrying its full prose record in its own header. `gate_lb` alone was 1351 lines of the old file.
- Invocation (`tools/local-gate.sh <scenario> | all`), the usage text (the dispatcher header keeps condensed scenario gists; the full records live in the scenario files), and every scenario's behavior are unchanged.

### Why
- Single-file reviewability: three quarters of the gate sat in two scenario functions (smoke 589, lb 1351 lines); a per-scenario split makes each independently reviewable without touching the fail-closed design (§8).

### How
- Pure code movement: every region extracted from the old file with `sed` and verified byte-identical against the parent commit (`cmp` over each moved range) before anything ran. Only the dispatcher's condensed gists, the lib/scenario file headers, and the `source` lines are new text. No reformatting, no renames — deliberately, so the diff reads as movement only. Built twice: first against `00690e9`, then redone against `35c85e1` after main moved (#41 changed 300 lines of the gate), because a rebase could not apply a file restructuring over those changes.

### Testing / verification
- `bash -n` over all nine files; `tools/local-gate.sh all` ALL PASS on Docker Desktop (darwin/arm64) on an idle daemon — 68 PASS lines against `00690e9`, 70 against `35c85e1` (the delta is #41's three new legs, all exercised through the split). Two environmental interruptions during verification, both unrelated to the split: (a) a first run died in e2e on kind-ocp's route-shim verify probe — its garbage-collector wait for the probe Service timed out on a daemon carrying a parallel round's clusters (cleaned up via the logged `kind-ocp delete`, then green on a re-run; the standing idle-daemon practice); (b) the `yaml` pin check's unauthenticated api.github.com calls hit the 60-requests/hour limit after repeated runs — a second run within an hour fails with HTTP 403 until the limit resets.

### Follow-ups
- An independent architecture review (GPT-6.2 Sol, 2026-12-18; all claims verified against code) recommends keeping bash for the action drivers; remaining next steps: ShellCheck for the gate files, and extracting the offline YAML wiring checks into Go beside `test/integration/selftest_contract_test.go` (hosted LB coverage and the lb assertion hardening it ranked have since landed in #37/#41). Two fidelity gaps it verified still stand: the lb scenario's ubuntu:24.04 probe re-implements the `/proc/<pid>/exe` ownership scan rather than running the stop action's Linux branch, and `run_step` asserts wiring per invocation, so steps a scenario never reaches are not statically checked.
- The yaml pin check could honor a `GITHUB_TOKEN` to escape the unauthenticated rate limit.


## 2026-12-18 — LoadBalancer pair lifecycle fixes: final launch probe, outstanding-launch guard, lb-gate hardening, reserved-substring docs (CodeRabbit #32 merge-risk findings 1–4; round run_00mxsz6k3z_f11063492791, continuing run_00mxsr5cjy_5943bc1a0559 and run_00mxsxlyad_83457c09fd2b)

**Status:** Landed on branch `fix/lb-lifecycle`. A hung round split the planned one-commit close: `5dd74c8` carries the finished round-WIP (increment 2's docs, this entry's first shape, the low fix, the gate scaffold, the PLAN flips), and the close commit adds the medium fix and this correction. Draft PR, never ready — the number lives in the round room record, not here (writing it back would need a second records commit). **Commits:** `f67a559` (increment 1), `4d4dea4` (merge of origin/main 1f6b1e9), `7c15de0` (gate portability), `5dd74c8` (round WIP), plus the close commit

### What
- Finding 1 — start reported success after the provider exited during its own liveness poll: every in-loop probe ran before its sleep, so a provider dying during the last sleep passed. The launch step gained one final probe after the last sleep. A provider dying there now fails the launch with the same fixed diagnostic.
- Finding 2 — a retry start against a different daemon after a crash overwrote the cleanup scope and stranded the first daemon's containers. Start now refuses while a prior launch's marker remains: the first step checks ahead of every mutation, and the launch step re-checks immediately before the scope write. Both refusals name the stop remedy; naming the daemon the record carries is displayability-gated (the security-review medium below). A marker without a readable scope record still refuses.
- Finding 3 — several lb-gate assertions passed vacuously: a failed kubectl or an empty `docker ps` listing read as success. Tool status is now checked before output in the label-removal and leftover checks, every gate-side kubectl call carries `--request-timeout`, and the three fixed sleep-2 fixture waits became bounded condition waits. Two new legs: a delayed-exit stand-in (alive through every in-loop probe, dead by the final one) must fail the launch and stay stop-authorized; a two-daemon retry (the crashed lifecycle's records naming daemon A, the retry's docker answering to clean daemon B) must refuse at both of start's own gates without overwriting the scope or mutating the clusters — the surviving records keep the real stop authorized.
- Finding 4 — the reserved substrings behind the `clusters_file` credential scan were undocumented, so a valid custom `state_root` path could be refused with a credential message. docs/github-actions.md now documents the scan in the start-load-balancer bullet: the snapshot is raw-scanned before parsing; `client-certificate-data`, `client-key-data`, and `token:` are reserved; any occurrence anywhere in the file — including inside a kubeconfig path, which embeds `state_root` (`<state_root>/<prefix>/clusters/<name>/kubeconfig`) — is refused as credential content; the default hosted `state_root` (`$RUNNER_TEMP/kind-ocp`) is unaffected. Document only — the scan and its two layers (the raw grep, the reserialized jq test) stay unchanged.
- Security review, medium — the outstanding-launch refusals echoed the cleanup-scope record behind only a control-character guard, but the runner parses workflow commands anywhere on a log line: the daemon ID is now displayed only when every byte is `[A-Za-z0-9-]` (an inline case-pattern byte class in each guard — lib.sh and its existing refusals stay untouched), anything else keeps a fixed refusal that names no ID, and crafted-record probes at both of the start action's gates assert the record's bytes never reach the log.
- Security review, low — the collision fixture wait matched any provider-named process, so stop could run before the collider was discoverable and pass without exercising the isolation: `wait_plant` now pins the supplied PID itself in the pattern match.

### Why
CodeRabbit's merge-risk review of draft PR #32 carried four verified findings against the placed pair; the round's security review added the log-safety and pid-pin hardening below. Stop/create/delete contracts, the hosted one-provider one-daemon flow, every existing refusal leg, and the v0.12.0 checksums stay unchanged.

### How
Increment 1 landed as `f67a559`, then the merge `4d4dea4`, then `7c15de0`: the gate's owned-provider check moved from `ps -ww -o comm=` to the kernel's executable record (`readlink /proc/<pid>/exe` on Linux), because Linux comm truncates at 15 chars and never equals the recorded executable path — the first Linux lb run failed every ownership assert while the provider ran healthy. Increment 2 is the docs paragraph in the start-load-balancer bullet, placed where the snapshot validation is already described.

### Decisions & trade-offs
- One probe after the last sleep over a loop redesign: the finding names a one-window gap, and the fixed diagnostic already exists.
- The outstanding-launch guard refuses rather than recovers: a scope record naming daemon A is cleanup authority for A, and a start against daemon B that overwrote it would strand A's containers. Refusal with the stop remedy is the contract stop already guarantees.
- The #37 coordination check (the merge gate's standing question): nothing off. The placed self-test's probe steps carry no `if:` (default success() condition, so they skip when start fails the step), wrap the kubectl and runner curl calls in `kc()` (capped, stderr-suppressed), wait on an elapsed deadline with a failed probe as a fixed refusal, and stop under `if: always()` strictly before the sabotage leg. A provider dying after start succeeded polls bounded at 240s — the designed wait.

### Testing / verification
- Dev gates on the final tree (Linux/amd64, Docker 29.1.3): `yaml` ALL PASS, `smoke` ALL PASS, `lb` ALL PASS exit 0 with 30 PASS lines including the delayed-exit, two-daemon-retry, and crafted-scope legs; `make check-pins` exit 0 (all 25 pinned image digests current). The increment-1 head `7c15de0` recorded the same set with 29 lines, before the crafted-scope scaffold existed.
- The docs edit kept every file-level check over docs/github-actions.md green inside the lb run: the runner-banner guard still passes the file (no raw clusters JSON wiring), and both exact `clusters_file` wiring lines are present.
- Environmental note for gate runners: the lb scenario needs umask 022. Under this VM's default 0002 the gate's work dir comes out group-writable and kind-ocp's state-root safety check refuses the create — the refusal is the product working, not a gate defect.

### Follow-ups
- The gate could set its own umask so a 0002 shell cannot waste a run — out of scope this round.

## 2026-12-18 — Hosted self-test LB traffic legs: runner→LB and cross-cluster pod→LB (item 3, round run_00mxsqf79l_626b4fea78c4)

**Status:** Landed on branch `lb-traffic-legs`, draft PR https://github.com/stackrox/kind-ocp/pull/37  **Commits:** this round's commits on `lb-traffic-legs` (branch base 00690e9; the VM defaults-fix head and the v0.5.1 tag/release belong to a parallel workstream the orchestrator integrates after this round)

### What
The placed `.github/workflows/action-self-test.yaml` gained five steps between the create-output assert and the sabotage leg, exercising the opt-in start/stop LoadBalancer pair against the same green-path clusters:

- `Start the load balancer provider` — `./.github/actions/start-load-balancer` under `if: steps.create.outputs.clusters_file != ''`, fed the clusters_file PATH output (never the raw clusters JSON), exactly the docs example's guarded consumption.
- `Create the load-balancer probe service` — in `<prefix>-1`, a selectorless LoadBalancer Service plus a hand-written EndpointSlice pointing at the cluster's own apiserver: the backend kindocp/nodeport.go's cross-cluster NodePort check uses, present on every cluster regardless of profile and pulled from nowhere. The step asserts the slice carries a ready endpoint (jq over the API's own view) before anything reaches it.
- `Reach the load balancer from the runner` — a bounded elapsed-time wait (`deadline=$((SECONDS + 240))`; the loop continues only while `deadline - SECONDS >= 40`, reserving one capped 35s probe plus one 5s sleep, so a stalled poll consumes the budget instead of multiplying it) for a non-empty `status.loadBalancer.ingress[0].ip`; only a successful pending result retries — a failed probe is a fixed refusal, never a pending poll; the assigned address passes a whole-value IPv4 shape check before any echo; then `timeout -k 5s 30s curl --fail --silent --insecure https://<ip>:443/healthz` must answer exactly `ok`. Hard assert.
- `Reach the load balancer from a pod in the second cluster` — a pod `<prefix>-2` schedules (so traffic crosses the shared kind network through the provider's envoy — the envoy→NodePort path, not the direct NodePort path verify already proves), running the machine-config layer's pinned operand image (`quay.io/okd/scos-content@sha256:8726f93…`, the image the layer already pulls into every full-profile cluster) with `imagePullPolicy: Never` and a capped curl one-shot (`--max-time 25`, so a hung connection fails the pod instead of holding it to the wait's deadline) against the re-read assigned address (the same whole-value check); the pod must finish `Succeeded` and its logs must read exactly `ok`. Hard assert.
- `Stop the load balancer provider` — `./.github/actions/stop-load-balancer` under `if: always()`, strictly before the sabotage leg and the delete step, so the failure leg stays providerless and no provider watches dying clusters.

Triggers, permissions, budget, and every existing step are byte-identical; no new remote `uses:`, no artifacts, no secrets, no second job.

### Why
The named followup in the design record and PLAN.md: the local gate proves the pair's darwin rootless lifecycle only — the gate's lb scenario never curls through the load balancer, so no hosted surface ever proved a LoadBalancer Service reachable through its assigned address, from the runner or across clusters. Wishlist item 3's remaining half.

### How
Backend choice (pre-authorized): the apiserver selectorless-Service+EndpointSlice pattern over an existing workload — zero image pulls, zero layer couplings, `/healthz` answering `ok` to an anonymous client is the pre-declared evidence both legs assert. Client choice: the machine-config layer's OperatorImage over a new digest pin — the layer pulls it into both clusters already, `imagePullPolicy: Never` fails loudly (ErrImageNeverPull) if that ever stops, and the new contract cross-check ties the workflow's reference to the layer's pin so they move together or lint-unit reddens. Zero new pins landed. Raw clusters JSON still crosses no runner-visible value (the steps read the clusters_file path); every external call in the legs goes through `kc()` — capped `timeout -k 5s 30s` (TERM 30s/KILL 35s), stderr suppressed, exit status checked so a failed call is a fixed refusal — so no tool stderr reaches the job log; every echoed value is a fixed string or a shape-validated IP; the provider log reaches the job log only through stop's sanitized emission.

The `.github/` placement was made by the orchestrator in a normal session (this node's protected-paths guard denies every write path): the staged content at `/private/var/folders/yj/…/opencode/lbpre/stage/action-self-test.yaml` (sha256 476f7d5d62a556ce02569d2dc55e341f6574cbb4c04b2648c7a52937da4a45a5) was placed byte-identical into `.github/workflows/action-self-test.yaml` and verified. The review fix followed the same path: staged content `action-self-test-reviewfix.yaml` (sha256 bb8c9b896dcbd89830dee6043028295362d9c1e9e81c809a6876015eba5ab2d9, 30168 bytes) placed byte-identical by the orchestrator and re-verified before the gates ran.

### Decisions & trade-offs
- Placement after the green-path asserts and stop right after the legs (the scoping recommendation): the failure leg stays providerless, and a failed LB leg still gets `if: always()` stop before delete teardown.
- The runner leg asserts the assigned address directly — the hosted Linux shape (the kind network is routable from the runner). The darwin port-mapping shape diverges and is recorded below; the workflow deliberately implements the hosted shape.
- The cross-cluster client re-reads the assigned address from the first cluster's Service instead of crossing a step output — steps stay independent, no outputs cross step boundaries, matching the workflow's existing style.
- A first-draft YAML bug was caught by the guard itself before placement: heredoc bodies written flush-left terminate the `run: |` block scalar, truncating the decoded step list — TestSelfTestContractHolds refused with "pinned step 6 is missing". The bodies sit at the script's own indentation, which the block scalar strips back to column 0 where bash needs the heredoc.

### Testing / verification
- Local pre-proof on the laptop Docker daemon (darwin/arm64, prefix `lbpre`, 2026-12-18, harness under `/private/var/folders/yj/…/opencode/lbpre/`): 2 full-profile clusters created through the create action's own scripts (release-binary install of v0.5.0, the published release at the time); the probe Service + ready EndpointSlice behind the apiserver at 172.18.0.3:6443; start action launched the pinned provider; the Service gained EXTERNAL-IP 172.18.0.4 within seconds with a `kindccm-*` envoy container (name `kindccm-34e1759f11fd` — v0.12.0 names it with a random tail, which cannot false-positive the deletion assert's `^<prefix>-` anchor).
- Darwin reachability shape, resolved empirically (the gate never curled): the macOS host CANNOT reach the assigned address directly (`curl -k https://172.18.0.4:443/healthz` times out, rc=28 — the address lives in the Docker Desktop VM); port-mapping mode publishes the service port on the host (`docker port` shows `443/tcp -> 0.0.0.0:49268`), and `curl -k https://localhost:49268/healthz` answers `ok` with HTTP 200 through the full envoy→NodePort→apiserver chain. The hosted default mode keeps upstream's shape where the runner reaches the container IP directly; the workflow asserts that shape.
- Cross-cluster leg, hosted shape exactly: a pod in `lbpre-2` running the machine-config layer's pinned image (`imagePullPolicy: Never`, zero pulls, arm64 under binfmt emulation) reached `https://172.18.0.4:443/healthz` through the assigned address and finished `Succeeded` in ~3s with logs `ok`.
- Stop action clean: no provider process, no `kindccm-*` container, the captured provider log emitted sanitized (`kind-ocp| ` prefix).
- Failure-leg interference, with all LB leftovers still in place (provider stopped, probe namespace/Service/EndpointSlice/pod present): the sabotage still makes `kind-ocp verify` exit 1 with exactly one FAIL row — `lbpre-1  layer:node-labels  FAIL  … (node-role.kubernetes.io/master label missing)` — matching the workflow's grep, and the three-literal credential scan stays clean.
- Delete action clean: no `lbpre-*` containers, zero `kind-ocp list` rows, state directory gone.
- Contract suite green against the placed file in the real tree: `go test -run 'TestSelfTest|TestCIContractHolds|TestPlacedWorkflow' ./test/integration/` — TestSelfTestContractHolds pins the five new steps order-exact; TestSelfTestContractMutations runs 32 cases including seven new ones (stop's `always()` dropped; the stop block relocated after delete — built at runtime from the baseline's block boundaries so it cannot rot; the start step's with-block wired to the raw clusters JSON; the clusters_file input dropped; `${{ }}` inside a leg script; a bash syntax error in a leg script; the client image drifted from the machine-config pin); TestSelfTestLoadBalancerLegs executes the three leg scripts against state-driven stub kubectl/curl binaries across sixteen cases (ready-endpoint gate, malformed endpoint refusals, pending-then-assigned wait, wrong-evidence refusals that never publish the wrong answer, unreachable-balancer refusal, failed-pod refusal; the review fix added six: failing read/create/probe calls whose benign stub stderr must never publish, and multi-line addresses refused unpublished in both legs) — the timeout stub asserts the exact caps (`-k 5s 30s`, refusing any other shape), the stubs record argv and the create stdin so the cases pin the cluster context, the created manifest (pinned operand image, `imagePullPolicy: Never`, the capped curl at the validated address), and the probed URL, and every refusal is a fixed string, free-form stub content never reaches the step log.
- `^TestSelfTestLoadBalancerLegs$$` joined SHARD_1_TESTS in the Makefile in the same commit.

### Testing / verification (hosted)
- Review-fix re-dispatch: `workflow_dispatch` run 50288721371 (https://github.com/stackrox/kind-ocp/actions/runs/50288721371) from `lb-traffic-legs` at `294bdb1` (elapsed-time waits, kc()-wrapped stderr-suppressed probes, whole-value IPv4 checks), conclusion **success** in 7m27s — `the probe service gained the assigned address 172.18.0.4`, `reached the load balancer at 172.18.0.4:443 from the runner; the apiserver answered /healthz`, `a pod in ko-50288721371-5759456744633554-2 reached the load balancer at 172.18.0.4:443; the apiserver answered /healthz`, stop still emitting only `cloud-provider-kind log (sanitized):`, the sabotage leg green beside the legs with its diagnostics assert intact, teardown asserts passed. Run 50267079322 below is the pre-fix proof: it went green carrying the pre-fix leg scripts, so the review findings were latent robustness gaps rather than live red runs. The guard's six new cases fail against those pre-fix scripts (the negative run stalled 496s on the `|| true` retries and published benign stub stderr) and pass against these.
- `workflow_dispatch` run 50267079322 (https://github.com/stackrox/kind-ocp/actions/runs/50267079322) from `lb-traffic-legs` at `af826c4`, conclusion **success** in 7m26s (09:32:02Z–09:39:28Z) — under the 8m03s the leg-less tree recorded, so no `timeout-minutes` retune (30m stays).
- The tested-together pair this run proves: the branch's checkout action code plus the checksum-verified `v0.4.4` release binary through `use_release_binary: 'true'` (the branch base's default — the defaults-fix head that moves it to v0.5.1 is the parallel workstream), logged sanitized as `kind-ocp| Downloading …/v0.4.4/kind-ocp-linux-amd64`.
- Leg 1, hosted shape exactly as designed: `the probe service gained the assigned address 172.18.0.4` then `reached the load balancer at 172.18.0.4:443 from the runner; the apiserver answered /healthz` — the runner reached the envoy container's kind-network address directly (default mode), ~5s after the step started.
- Leg 2: `a pod in ko-50267079322-6e57683271617476-2 reached the load balancer at 172.18.0.4:443; the apiserver answered /healthz` — the cross-cluster client finished in ~6s, zero pulls (the machine-config layer's image, `imagePullPolicy: Never`).
- Stop emitted `cloud-provider-kind log (sanitized):` (the provider log through the sanitizer, the only surface it reaches).
- Failure leg untouched and green beside the legs: the sabotage dropped the master label from `ko-…-1-control-plane`, the verify step recorded its failed outcome (`##[error] Process completed with exit code 1.` — the annotation is GitHub's record under `continue-on-error`), the diagnostics assert printed `failure diagnostics hold: one FAIL row binds cluster ko-…-1, the layer:node-labels check, and the missing master label; the capture stays on the runner`, and the false-green refusal step stayed skipped.
- Teardown asserts passed (`Assert the deletion` green): no `ko-…-*` containers, zero list rows, state directory gone.
- Round gates on the branch: `make test` green (contract suite included), `make lint` green (one staticcheck QF1001 fixed before commit), `tools/local-gate.sh all` ALL PASS on an idle Docker Desktop daemon (the lb scenario re-proved the pair's lifecycle, the runner-banner guard over the placed workflow, the one-kill-call-site and pgrep-pattern asserts, and stop-without-start against the placed tree).
- Review-fix gates on the final bytes: the focused `TestSelfTest` suite (32 mutation cases, 16 leg cases), `make test`, and `make lint` (0 issues) green in the real tree; `tools/local-gate.sh yaml` ALL PASS including the remote pin-resolution check (the earlier anonymous-API 403 was quota, not content); the lb scenario passed against these exact bytes in the scratch harness, byte-identity verified at placement.

### Follow-ups
- None for this round. The design record's and PLAN.md's named followup (hosted LB-traffic proof) is checked off with this evidence; docs/maintenance.md's "the self-test does not exercise the pair yet" is updated — the self-test now exercises the pair end to end nightly. Open items that stay open: wishlist item 1's pin-liveness monitor and the provider-checksum monitor (out of scope, unchanged).

## 2026-12-17 — Copyable multi-cluster example, tested-together pair, ownership (draft PR #27)

**Status:** Draft — pending the round's gates; this round never merges itself.  **Commits:** branch `wl4/multi-cluster-docs`, squash-merged as PR #27. Draft PR: https://github.com/stackrox/kind-ocp/pull/27

### What
- docs/github-actions.md: a standalone `workflow_dispatch` example — create and delete pinned to reviewed commit `e1c49a8` (`kind_ocp_version: v0.4.4`, `use_release_binary: 'true'`), a strict consume probe over the `clusters` output, best-effort diagnostics before delete using the early `prefix`/`state_root` outputs — plus the tested-together-pair and ownership sections. docs/PLAN.md: the wishlist-4 increment checked off. Docs-only — no runtime, workflow, or `.github/` change.

### Why
Wishlist #4: consumers had no copyable multi-cluster example, no statement of what the self-test proves runs together, and no ownership boundary for consumer support.

### How
- Both run scripts inline a `sanitize` (CR→LF, `#` escaped, `diag| ` prefix — the actions' own `lib.sh` pattern; inlined because a consumer pinning the actions has no checkout of the repo) and cap every API call (TERM 30s, KILL 35s). They print paths and cluster state only, never kubeconfig file contents.
- Consume is strict — a malformed `clusters` output fails the step with a fixed message. Diagnostics degrade — non-object entries drop, exit 0 — because they run `if: always()` and must never mask the delete.

### Decisions & trade-offs
- Pin a commit, not a tag: no release tag carries `use_release_binary` (`git tag --contains 1c308e9` is empty) and the `v0.4.4` manifests predate the input — the runner logs `Unexpected input(s)` and still builds from source. Prefer a release tag once one is cut.
- No matcher handling in the example: on the release-binary path setup-go is gated out of both actions, so no Go problem matcher registers in the job. Keeping `remove-matcher` echoes as defense-in-depth was rejected — a future ref that source-builds registers the matcher inside the composite where the echoes cannot reach, and v0.4.4's probes interpolate cluster-controlled text into matcher-annotatable errors; the pin is the fix.
- Ownership kept factual: no doc names a triage owner or SLA for ordinary consumer issues; CODEOWNERS (`@guzalv`, all paths) is the only standing assignment; SECURITY.md's private route is referenced, not restated.

### Testing / verification
- Static, per the round brief (docs-only): actionlint on the example fence; `bash -n` + shellcheck on both extracted scripts; run under GitHub's `bash --noprofile --norc -eo pipefail` with stub `kubectl`/`kind-ocp` — per-cluster probes fire with the right kubeconfig/context, forged `::error::`/`##[`/CR-smuggled markers arrive prefixed and `#`-escaped, strict consume rejects bad shapes with the fixed messages, diagnostics exit 0 on malformed input, a probe failure fails the consume step, TERM-ignoring hangs stop at 35s.
- Facts traced to the merged `.github` files (read-only this round), the `v0.4.4` tag, and run 50039723929 (`gh run view`: nightly, success, head `f33e0e6`, `.github` identical to the tag) — the hosted proof for the source-built pair. Ownership claims traced to maintenance.md, SECURITY.md, CODEOWNERS.

### Follow-ups
- The self-test never exercises the example's fixed ref, its remote `uses:` invocation, or its diagnostics; record actual consumer experience there.
- Per the merge protocol, any agent may mark PR #27 ready and squash-merge once all CI checks and the round's gates are green.

## 2026-12-17 — Security rework: fixed-string diagnostics publication (round run_00mxrn7oy1_3e1b65ff704d, draft PR #28)

**Status:** Landed on the round branch  **Commits:** `ae6035a` (security rework) + `8fc08a9` (owner-session placement, pure `git mv -f`)

### What
- The security gate (medium, on head 3250a77): the diagnostics
  assert could publish free-form verify output to the job log — it
  replayed the whole capture on a missing row and printed the
  matched row on success; the three-literal credential scan is not
  redaction, and v0.4.4's verify details quote Kubernetes API
  errors verbatim.
- The step now publishes only fixed strings over the validated
  prefix and the known check and label, on every branch: success
  echoes `failure diagnostics hold: one FAIL row binds cluster
  <prefix>-1 …`; a missing row refuses with the fixed reason
  (verify's FAIL-row contract changed, or the sabotage missed) and
  never the capture; the credential scan stays as a fail-closed
  canary on the product (fixed refusal message). The
  `ko_neutralize_log` sourcing and the `ACTION_LIB` env mapping are
  gone — nothing published needs neutralizing.
- Review P2 folded in: `TestSelfTestFalseGreenRefusal` executes the
  fail-closed step's script and proves its exit status (1) — the
  one outcome no hosted run reaches (the sabotage genuinely fails
  verify). Joined SHARD_1_TESTS in the same commit.
- Review P3 + the room's citation nit folded in: PLAN drops the
  stale-header named followup (3250a77 closed it) and F3's Done note
  carries the re-proof run 50122829907.

### Why
Verify output is tool output at a trust boundary: its detail is
free-form (Kubernetes API errors verbatim) and cannot be validated
by a three-literal scan. GitHub job logs are the publication
surface, so the step's contract is "nothing from the file reaches
the log, ever" — fixed strings only. Teardown (`if: always()`
delete + deletion asserts) and the artifact ban are untouched.

### How
`.github` stays owner-session-only: the fixed workflow content is
staged at `tools/ci/action-self-test-staging.yaml` (the placement
vehicle, exactly F1/bc5c0ea's mechanism; the guard and gate refuse
a staging entry by design until the owner session's `git mv -f`
removes it) and the owner session moves it over the placed file
byte-identically. The guard tests assert the post-placement state.

### Testing / verification
- Probe tree (worktree at the security-rework commit with the staged
  content placed): untagged `go test ./test/integration/`, the
  tagged `^TestSelfTest|^TestCIContract|^TestPlacedWorkflow` suite,
  `local-gate.sh yaml`, actionlint, `make lint`, gofmt, `go vet` —
  all green. TestSelfTestDiagnosticsScript now forbids the synthetic
  Kubernetes API error (no blocked marker) on both the success and
  mismatch branches, and forbids `kind-ocp|` outright — the old
  replay-the-capture shape fails the new forbids.
- The staged window behaved as designed: with the staging entry
  present, TestSelfTestContractHolds and the gate refused naming
  both paths; the refusal cleared with the placement.
- Placed head `8fc08a9` (byte-identity verified against the staged
  copy before the move landed): `local-gate.sh yaml` + `smoke` ALL
  PASS, untagged and tagged contract suites green, actionlint
  clean, `make lint` 0 issues, gofmt/vet clean.
- Hosted proof, run
  [50140515463](https://github.com/stackrox/kind-ocp/actions/runs/50140515463)
  on `wl3/hosted-self-test` at `8fc08a9`, job green in 7m55s (30m
  budget): the sabotage-verify step carries GitHub's failure
  annotation (exit 1) with an EMPTY step log; the diagnostics
  assert's only output line is the fixed diagnostic binding
  `ko-50140515463-6d49476b455a526c-1`, `layer:node-labels`, and the
  missing master label — no row text, no node name, no
  `kind-ocp|` prefix; the fail-closed step stayed skipped; the
  `if: always()` delete and "Assert the deletion" ended success;
  exactly one failure annotation in the whole log, zero artifacts.

### Follow-ups
- LB-traffic legs stay blocked on the cloud-provider-kind companion
  action (wishlist item 2, still absent from main 2026-12-17).
- Review P2/P3 on `66aeb5f`, open by choice (any code/test edit
  invalidates the head's gate approvals; the merge-protocol
  integration is docs-only): `TestSelfTestDiagnosticsScript` checks
  selected forbidden fragments per branch — compare the complete
  combined output instead; the capture comment in the placed
  workflow and its guard mirror still imply the capture is
  published after it is checked (it never is).

## 2026-12-17 — Main integration: #31's release-binary opt-in through the failure leg (round run_00mxrn7oy1_3e1b65ff704d, draft PR #28)

**Status:** Landed on the round branch  **Commits:** `d70ff41` (merge of main `1c308e9`), then the merges of main `e1c49a8` (#30, #29) and `d5a5c4b` (#27) in the same entry

### What
- Review P1 fix: main advanced to `1c308e9` (#31, optional
  checksum-verified release binaries) and PR #28 turned dirty. The
  placed workflow merged clean — its create and delete steps gain
  `use_release_binary: 'true'`, so the hosted self-test now also
  proofs the release-binary install path (setup-go skipped,
  `install.sh` against `kind_ocp_version`'s release assets), not
  just the default source install.
- `tools/local-gate.sh` conflicted only in the layout header: the
  merged gate keeps the F2 placed-only resolution and staging-path
  refusal verbatim and takes #31's `use_release_binary` /
  `ACTION_INSTALLER` wiring, shape checks, and install-branch
  probes unchanged (all layout-independent: the installer maps to
  `$REPO/install.sh` in the live layout too).
- `test/integration/selftest_contract_test.go`: the pinned create
  and delete `with` maps gain `"use_release_binary": "true"` — the
  two new entries are pinned, the exact comparison is not loosened.
- Main advanced again the same day (`3f72cdc` #30 digest preflight
  + release-tag pin coverage, `e1c49a8` #29 MCD rollout-race
  bound). No `.github` path, no `tools/local-gate.sh`, no
  `Makefile`, and no test/integration file this branch pins changed;
  the one conflict was PLAN.md's completed-items list (both sides
  appended an entry — both kept). The placed workflow and the
  actions blobs are byte-identical to `d70ff41`, whose dispatch run
  50122829907 below stays the hosted proof — a re-dispatch would
  repeat a byte-identical experiment (the install steps pull the
  v0.4.4 module, never the local tree).
- Main advanced a third time the same day (`d5a5c4b` #27, the
  copyable multi-cluster example — docs-only: PLAN,
  docs/github-actions.md, this worklog). Both conflicts were
  docs-only — PLAN's completed-items list and this file — both
  sides' entries kept, newest-first. No `.github` path, gate,
  Makefile, or test/integration file changed; the placed workflow
  blob stays `b6bedc13`, so the `66aeb5f` gate approvals and
  hosted run 50140515463 transfer.

### Why
The review's three-way preview: #31's input additions reach the
combined workflow's create/delete `with` blocks, so the contract's
exact `with` comparison would reject both steps after integration —
and the gate's legacy-layout fallback (deleted here in F2) conflicted
with #31's own header edit.

### Testing / verification
- `tools/local-gate.sh yaml` ALL PASS (staging refusal plus #31's
  opt-in shape checks) and `smoke` ALL PASS — including the
  install-branch contract probe: default invokes only `go`, the
  opt-in only `install.sh` with tag and bin dir pinned and the
  ambient base cleared, and a corrupted asset fails without go
  fallback or a GITHUB_PATH write.
- Untagged `go test ./test/integration/` and the tagged
  `^TestSelfTest|^TestCIContract|^TestPlacedWorkflow` suite green
  (re-run after the second merge, plus `./kindocp/` and
  `./internal/digestcheck/` from main's #30); `make test`;
  `make lint` 0 issues; gofmt/go vet clean; actionlint clean on
  the placed workflow.
- Hosted evidence on the integrated head: `workflow_dispatch` run
  [50122829907](https://github.com/stackrox/kind-ocp/actions/runs/50122829907)
  on `wl3/hosted-self-test` at `d70ff41`, job green in 8m03s (30m
  budget). The sabotage-verify step carries GitHub's own failure
  record (`##[error]Process completed with exit code 1.`) with an
  EMPTY step log; the diagnostics assert published the neutralized
  FAIL row binding `ko-50122829907-7633366948425a6d-1` to
  `layer:node-labels` and the missing master label; the fail-closed
  step stayed skipped; the `if: always()` delete and "Assert the
  deletion" both ended success. The release-binary path this run
  now also proofs: both actions' Set up Go steps recorded
  `outcome=skipped`, and both installed
  `…/releases/download/v0.4.4/kind-ocp-linux-amd64` through
  `install.sh` (checksum-verified).
- ci battery on `d70ff41` green (run 50117582524: shards 1-4,
  proofs, tls, lint-unit).
- Third merge (`d5a5c4b`, docs-only): untagged `go test
  ./test/integration/` and the tagged
  `^TestSelfTest|^TestCIContract|^TestPlacedWorkflow` suite re-run
  green; the placed workflow blob verified `b6bedc13` at the
  integration head.


## 2026-12-17 — Review fixes (one placed-workflow reader, live-layout gate) + F3 forced-failure proof, local and hosted (round run_00mxrn7oy1_3e1b65ff704d, draft PR #28)

**Status:** Landed on the round branch  **Commits:** `6a4110a` (review fixes; the F3 evidence this entry records needed no code change)

### What
- Review fixes on F2's gate output: `tools/local-gate.sh` drops the
  obsolete staged-layout fallback (a leftover `action/create`
  directory could flip the gate onto `action/self-test.yaml`, a file
  GitHub never runs); the gate now resolves the live actions dir and
  live self-test workflow unconditionally, staging-path refusal
  unchanged. One shared `readPlacedWorkflow` (renamed from
  `readCIWorkflow`) serves both workflow guards;
  `readSelfTestWorkflow` and `TestSelfTestResolutionPaths` are deleted;
  the surviving path-matrix test is `TestPlacedWorkflowResolutionPaths`;
  SHARD_1_TESTS follows in the same commit.
- F3 local sabotage proof (prefix `hs-`): a one-layer `node-labels`
  profile cluster `hs-f3-1`; control verify green (`layer:node-labels`
  PASS, exit 0); after dropping `node-role.kubernetes.io/master` from
  the control-plane node, `kind-ocp verify` exits 1 with
  `hs-f3-1  layer:node-labels  FAIL  … (node-role.kubernetes.io/master label missing)`
  — the row matches the workflow's own diagnostics grep — and delete
  leaves no `hs-f3-*` containers, 0 list rows, no state dir, empty
  daemon.
- F3 hosted evidence: `workflow_dispatch` run
  [50107636126](https://github.com/stackrox/kind-ocp/actions/runs/50107636126)
  on `wl3/hosted-self-test` at `6a4110a`, job green in 8m41s (30m
  budget — no pressure, the pin stays). The sabotage-verify step
  carries GitHub's own failure record (failure-level annotation
  "Process completed with exit code 1."); the diagnostics assert
  passed and published the neutralized FAIL row binding
  `ko-50107636126-765673767a49394e-1` to `layer:node-labels` and the
  missing master label; the fail-closed step stayed skipped (the
  sabotage did fail verify); the `if: always()` delete and "Assert the
  deletion" (no containers, no list rows, no state dir) both ended
  success.

### Why
The F2 review refused the duplicate resolver and the gate's legacy
layout fallback; F3 is the increment's acceptance — prove the failure
path's diagnostics and teardown, not just the green path.

### How
The local proof used a custom one-layer `node-labels` profile so the
sabotaged check is verified without paying for a full-profile cluster;
the hosted proof is the placed workflow itself, dispatched once from
the PR branch.

### Testing / verification
- Untagged `go test ./test/integration/` and the tagged
  `^TestSelfTest|^TestCIContract|^TestPlacedWorkflow` suite green;
  `make test`; `make lint` 0 issues; gofmt/go vet clean; actionlint
  clean on the placed workflow; `tools/local-gate.sh yaml` ALL PASS —
  including with a planted legacy `action/create` layout, which no
  longer changes what the gate checks.
- Hosted: self-test run 50107636126 green (above); ci battery on the
  round head green (see PR #28 checks).

### Follow-ups
- Named followup (PLAN): the placed workflow's stale `# Staged copy:`
  header comment needs a comment-only owner-session fix (`.github` is
  protected; no guard pins move).
- LB-traffic legs stay blocked on the cloud-provider-kind companion
  action (wishlist item 2, unpushed 2026-12-17).


## 2026-12-17 — F2 placement landed + the readSelfTestWorkflow flip to the placed file (round run_00mxrn7oy1_3e1b65ff704d, F2)

**Status:** Landed on the round branch (draft PR #28)  **Commits:** placement `bc5c0ea` (owner session, pure `git mv -f`), flip `3d0b1a8`

### What
- Placement (`bc5c0ea`, pushed by the owner session after the chait
  request): `git mv -f tools/ci/action-self-test-staging.yaml
  .github/workflows/action-self-test.yaml` — a pure move, nothing
  else in the commit. Byte-identity verified on the pulled tree: the
  placed file's blob is `57e788a9`, exactly the staged copy's blob at
  `a41a051`, and the staging path no longer exists.
- `test/integration/selftest_contract_test.go`:
  `readSelfTestWorkflow` serves the placed file alone. Any entry at
  the staging path — a file, a directory, even a dangling symlink,
  which a read would report as absence (the Lstat probe, the lesson
  from readCIWorkflow's review) — is a refusal naming both paths,
  whether the placed file exists or not; the staged body is never
  returned. `TestSelfTestResolutionPaths` pins all the shapes:
  staging alone, staging beside placed, dangling symlink, directory,
  placed alone (serves), neither.
- `tools/local-gate.sh`: the staged-wins resolution is gone; the gate
  resolves the placed workflow and dies at setup if any entry (a
  symlink included) exists at the staging path — the same
  placed-file-only refusal.
- Docs: the design record's guard paragraph drops the stale
  staged-wins wording; PLAN.md checks F2.

### Testing / verification
- Expected-red before the pull (staging copy still present):
  `TestSelfTestContractHolds` refused naming both paths, and
  `tools/local-gate.sh yaml` died at setup with the same refusal —
  the flip bites on the exact leftover shape it exists to refuse.
- Green after the pull, against the real placed state:
  `go test ./test/integration/` untagged and the tagged
  `TestSelfTest|TestCIContractHolds` suite; `make test`;
  `make lint` (0 issues); gofmt/go vet clean; `actionlint` clean on
  the placed workflow; `tools/local-gate.sh yaml` ALL PASS.

### Follow-ups
- F3: pre-dispatch local `hs-` sabotage proof, then one hosted
  `workflow_dispatch` from the PR branch recording the run URL, the
  FAIL row, the failed step's outcome, and clean teardown asserts
  here.

## 2026-12-17 — Review rework 2: job-level continue-on-error ban, behavioral verify-step confinement (round run_00mxrn7oy1_3e1b65ff704d, F1)

**Status:** Landed on the round branch (draft PR #28)  **Commits:** `cd5adbd` (review-fix change set)

### What
Two guard gaps from F1's second review, closed in
`test/integration/selftest_contract_test.go` alone (the staged
workflow is unchanged): a job-level `continue-on-error` — which
lets the run pass while the self-test job is red — is banned next
to the job-level `if`/`permissions` bans with its own mutation
case; and the verify step's pinned redirect fragment is replaced by
`TestSelfTestVerifyConfinement`, which executes the step's real
script against a stub kind-ocp (exit status 37 preserved, empty
combined step output, both stub streams in the
`sabotage-verify.log` capture). `TestSelfTestDiagnosticsScript` now
decodes through the guard's own `selfTestShape` projection (shared
`selfTestStepRun` helper). `TestSelfTestVerifyConfinement` joined
SHARD_1_TESTS.

### Testing / verification
- Non-vacuity, each against the real staged copy then restored
  (tree clean, all green after): job-level `continue-on-error:
  true` reddens `TestSelfTestContractHolds` ("job-level
  continue-on-error is banned"); the reviewer's exact counterexample
  — redirect kept, capture replayed with `cat` on failure, exit
  status preserved — passes the old contract checks and reddens
  `TestSelfTestVerifyConfinement` on the empty-step-log assert
  alone; a `tee` reddens it the same way.
- `make test` green; `make lint` 0 issues; `TestCIContractHolds`
  green (union assertion over the five self-test tests);
  `actionlint` clean on the unchanged staged copy.

### Follow-ups
- F2/F3 unchanged: owner-session placement + guard flip; local
  `hs-` sabotage proof, then one hosted dispatch recording the run
  URL, FAIL row, failed-step outcome, and teardown asserts.

## 2026-12-17 — Review rework: single-row sabotage evidence, checked-before-published failure output, job-contract pins (round run_00mxrn7oy1_3e1b65ff704d, F1)

**Status:** Landed on the round branch (draft PR #28)  **Commits:** `eedd8c2` (review-fix change set)

### What
Three review findings on the F1 leg, fixed in the staged copy and
the guard: (1) the diagnostics assert binds the sabotaged cluster,
the `layer:node-labels` check, the FAIL status, and the missing
master label to ONE row — a split match (the FAIL row from one
cluster, the missing-label text from another's) is refused; (2)
`kind-ocp verify`'s output goes to a runner-local file only, the
credential check runs before anything from the file is published,
and only the matched row crosses `ko_neutralize_log` (the step
sources lib.sh through an `ACTION_LIB` env mapping); (3) the guard
pins the nightly cron, bans job-level `if` and `permissions`
overrides, and pins the verify step's output redirect. The guard's
duplicate scans (second continue-on-error loop, ID-reference scan,
trigger/action ban scans) and the mutation fixture were removed:
the ordered step projection and mutations over the real workflow
cover the same cases. New `TestSelfTestDiagnosticsScript` executes
the diagnostics step's actual script against synthetic logs (joined
SHARD_1_TESTS).

### Testing / verification
- `TestSelfTestDiagnosticsScript`: sabotage row → exit 0 with the
  neutralized row alone; split match → refused; a credential marker
  → refused with nothing from the file echoed; empty capture →
  refused. Proven non-vacuous: temporarily reverting the workflow's
  grep to the old split shape reddens exactly the split-match case
  (restored after).
- `make test` green; `make lint` 0 issues; `actionlint` clean on the
  staged copy (SC1090 directive on the ACTION_LIB source);
  `tools/local-gate.sh yaml` ALL PASS.

## 2026-12-17 — Self-test failure-cleanup leg: staged workflow + fail-closed guard (round run_00mxrn7oy1_3e1b65ff704d, F1)

**Status:** Landed on the round branch (F2 placement and F3 hosted dispatch follow; review rework in the entry above)  **Commits:** `a01cbcd` (F1, draft PR #28)

### What
The action self-test gains a forced verification-failure scenario,
staged at `tools/ci/action-self-test-staging.yaml` (`.github` is
owner-session-only): after the green-path asserts, the job
sabotages one node's master label, `kind-ocp verify` genuinely
fails under `continue-on-error:` (job stays green), the failure
diagnostics are asserted, a false-green sabotage reddens the job,
and the `if: always()` delete still cleans containers and state. A
new untagged guard (`test/integration/selftest_contract_test.go`)
pins the contract fail-closed; the local gate's yaml scenario
resolves the staged copy while it exists. Design and mechanics:
docs/design/consumer-github-actions.md ("Failure-cleanup leg").

### Testing / verification
- `make test` green (includes the guard); `make lint` clean;
  `TestCIContractHolds` green with the new tests in SHARD_1_TESTS
  (union assertion).
- `tools/local-gate.sh yaml` ALL PASS over the staged copy. yq
  (mikefarah) was missing on this VM; v4.55.1 installed to
  `~/go/bin` for the gate run.

### Follow-ups
- F2: owner-session placement `git mv` (byte-identical) + guard flip
  to the placed file alone; F3: pre-dispatch local sabotage proof on
  this VM (prefix `hs-`), then one hosted `workflow_dispatch` from
  the PR branch recording the run URL, the FAIL row, the failed
  step's outcome, and clean teardown asserts here.
- Named followup (out of scope, blocked): hosted LB-traffic proof
  (runner→LB Service, cross-cluster pod→LB Service) — needs the
  cloud-provider-kind companion action on main (wishlist item 2; its
  round's commits were still unpushed 2026-12-17).

## 2026-12-17 — one step validates and un-excludes; byte-exact TOCTOU probe (LoadBalancer continuation, round run_00mxroi9yz_977eea737572)

**Status:** Landed  **Commits:** this round's commits on main

### What
`start-load-balancer`'s first run step now validates the
`clusters_file` input and un-excludes the cluster nodes in one
script. The private snapshot (one `mktemp` allocation, mode 600,
under `RUNNER_TEMP`) and the fail-closed raw credential scan are
unchanged; the caller's file is still read exactly once and every
check plus the kubectl drive still consumes only the snapshot. The
removed pieces: the `validated` step id, the `clusters_snapshot`
output, the `CLUSTERS_SNAPSHOT` env mapping, and the second jq
parse of the snapshot — the validation pass itself now emits the
entries the drive consumes (a failed validation is a fixed word;
a valid document emits one compact JSON object per entry, so the
failure words cannot collide with entry lines). Nothing about the
clusters crosses a runner-visible `with:` or `env:` value anymore,
not even a path between the action's own steps.

### Why
Review's blocking simplicity finding: the cross-step handoff was an
interface no requirement needs — no runner-visible boundary exists
between validation and label removal. And a P2 in the gate's TOCTOU
probe: the negative check passed the recorded trace as a grep file
operand instead of input, so the rejection branch read grep's
status 2 (cannot open) as success — a trace carrying both the
validated and the changed entries passed the probe.

### How
One step, checks in the old order: single-line and readable-file
refusals, snapshot allocation and copy, raw scan, one slurping jq
pass that validates and emits the entries, the one-provider-per-job
pgrep refusal (still ahead of every mutation — the label removal now
sits in the same step), then the kubectl drive over the emitted
entries. The gate's recorded wiring shrinks with the action: the
step arrays, the `expected_step_env` entries, and the
`run_start_action` driver lose the handoff; the marker probe runs
the one real step instead of validation-then-unexclude. The TOCTOU
probe now proves the property inside the single step: a `cat`
stand-in delegates the snapshot copy to the real cat and then
rewrites the caller's file (every later reopen sees the changed
entries), a recording kubectl stand-in writes each call's complete
argv to its own file, and the probe compares that trace byte-exact
against the expected validated get-nodes call and asserts the step
log stays empty — separately, so neither assertion can mask the
other. The snapshot's privacy stays pinned by template glob (mode
600, validated bytes) now that the step no longer publishes its
path. Docs follow: the action header, the §8 design record, and
github-actions.md's one-provider bullet ("its first step checks").

### Testing / verification
- Bite-proof for the rewritten probe, standalone: the real script
  through the probe harness records byte-exact the validated call
  (probe passes); a defect variant whose entry parse reopens the
  caller's file records the changed entries (probe dies); a
  synthetic trace holding both calls also fails the compare. The
  old check passed all three.
- `tools/local-gate.sh yaml`, `smoke`, `failure`, `spaced`, `lb`
  ALL PASS on Docker Desktop darwin/arm64 beside the parallel
  round's two active clusters (2026-12-17): lb exit 0, 26 PASS
  lines — the rewritten TOCTOU, scan-fault, snapshot-alloc, and
  marker probes among them — and the live lifecycle: create
  emitted the mode-600 `clusters_file`, start removed the re-added
  exclusion label, a LoadBalancer Service reached EXTERNAL-IP
  172.18.0.5 through kindccm-b295547993dd, stop left no provider
  process and no kindccm container. All runs exited 0 and removed
  their scratch roots.

## 2026-12-17 — start validates and consumes one private clusters snapshot; fail-closed scan (LoadBalancer continuation, round run_00mxroi9yz_977eea737572)

**Status:** Landed  **Commits:** this round's commits on main

### What
`start-load-balancer`'s validation step now reads the caller's
`clusters_file` exactly once, into a private snapshot (one `mktemp`
allocation, mode 600, under `RUNNER_TEMP`). The raw-byte credential
scan, the jq shape validation, and the unexclude step's kubectl
drive all read the snapshot; the caller's path is never reopened.
Only the snapshot's path crosses between the steps, through the
validation step's new `clusters_snapshot` output (the unexclude
step maps `steps.validated.outputs.clusters_snapshot`), so the
JSON never crosses a runner-visible `with:` or `env:` value. The
credential scan now fails closed: only grep's no-match status (1)
continues — a match (0) is the credential refusal, any other
status is the fixed `internal error: could not scan the clusters
file` diagnostic, with grep's stderr discarded.

### Why
Security review found two P2s in the file handoff. First, the
caller's path was opened three separate times (the scan, the jq
validation, the kubectl drive), so a file changed between the
openings could supply kubeconfig or context values that never
passed validation. Second, quiet mode suppresses matches, not
errors: `if grep -q` treated an I/O error (exit 2) as no match,
failing open.

### How
The validation step allocates the snapshot with mktemp after the
readable-file check, copies with `cat -- ... 2>/dev/null`, and
publishes the path directive only after every check passes — a
refusal publishes nothing (allocation and copy failures likewise
refuse with fixed messages, tool stderr discarded). The gate's
recorded wiring follows: `id: validated`, and the unexclude step's
env mapping swaps `INPUT_CLUSTERS_FILE` for
`CLUSTERS_SNAPSHOT=${{ steps.validated.outputs.clusters_snapshot }}`;
`run_start_action` reads the step's output file and feeds the
unexclude step, exactly the handoff the asserted mapping delivers
on a real runner. Three lb probes pin the behavior: a TOCTOU
regression (validate, replace the caller's file with different
entries, run the unexclude step with a recording kubectl stand-in —
it must see the validated entries only, and nothing from the
changed file may reach the log), a fault-injected failing scan
(grep PATH-shimmed to exit 2 after dumping the scanned bytes and
its own diagnostic to stderr — the step log must be the fixed
message alone, nothing published), and a failing snapshot
allocation (a realistic mktemp stand-in that fails only the
snapshot template and delegates the lib's own calls). The marker
probe now runs the real validation step first, so the snapshot
handoff it exercises is the real one. Docs follow: the action
header, the §8 design record, github-actions.md (which now also
states the security round's nonblocking scope note explicitly: the
path handoff removes the `with:`/`env:` banner exposure, not all
logging — the runner logs `GITHUB_OUTPUT` values when step debug
logging is enabled, the compatibility `clusters` output among
them), PLAN §7 prose (the staged-vs-operative create distinction
the review asked for, the snapshot in the lifecycle bullet, the
pending post-placement `all`), and STAGING.md (the `git add` lines
that stage the copied replacements — `cp` updates only the working
tree — and the gate run from the clean placement commit).

### Testing / verification
- `tools/local-gate.sh yaml`, `smoke`, `failure`, `spaced`, `lb`
  ALL PASS on Docker Desktop darwin/arm64 beside the parallel
  round's two clusters (2026-12-17; logs under
  /private/var/folders/yj/mxgnddj96p105pd5cnf5fc400000gn/T/opencode/security-fix/):
  lb exit 0, 26 PASS lines — the three new probes among them — the
  marker probe byte-exact through the real handoff, and the live
  lifecycle leg emitting the mode-600 `clusters_file` and a
  LoadBalancer Service gaining the non-pending EXTERNAL-IP
  172.18.0.5 before a clean stop/delete.
- `all` still not rerun: the daemon carries the parallel round's
  clusters and the e2e leg needs more VM memory than free.
  Standing pre-release item: run `all` on an idle daemon after the
  placement (STAGING.md).
- No `ko-`/`kindccm` containers and no provider process left
  behind; `.github` byte-untouched; no tags or history changes.

## 2026-12-17 — the self-test reads `clusters_file` from disk; Emit-step mktemp stderr (LoadBalancer continuation, round run_00mxroi9yz_977eea737572)

**Status:** Landed  **Commits:** this round's commits on main

### What
The staged bundle gained a third piece:
`action/workflows/action-self-test.yaml`, a staged replacement for
the operative self-test whose create-output assertion reads the
clusters JSON from the `clusters_file` path on disk
(`CLUSTERS="$(<"$CLUSTERS_FILE")"`) instead of receiving the raw
JSON through an `env:` value. The Emit step's clusters-file
allocation now discards mktemp's own stderr (`2>/dev/null` inside
the substitution), so its failure log carries the fixed message
only. The step's assertions, the workflow's steps, and its
triggers are byte-identical otherwise.

### Why
Review P1: the GitHub runner (v2.338.2) prints resolved `env:`
values before a step's script runs, so the old wiring logged the
compatibility JSON before the step's own credential grep could
refuse it. A wiring migration, not self-test expansion. Review P2
(tester-confirmed): the Emit step's comment claimed mktemp's
stderr never reaches the log; it does — the mkstemp diagnostic
lands beside the fixed message. The wrapper now makes the claim
true instead of weakening it.

### How
The gate resolves the self-test workflow from the pair's location,
like the create action: the staged copy is scanned while the pair
is staged (every yaml invariant — parse, no `${{` in run:, pin
shape and resolution — plus the runner-banner guard), the
operative file after the placement; a staged copy missing beside
the staged pair dies, and a copy left behind after the placement
dies naming both locations. The banner guard runs over the
resolved workflow, so a placement that moves the pair but misses
the workflow migration fails the gate, not the nightly log; a
positive grep pins the `CLUSTERS_FILE` env wiring. STAGING.md now
maps the three-piece placement and lands the create and workflow
copies in ONE commit — the migrated assertion reads the
`clusters_file` output only the replaced create emits, so a
nightly between two commits fails that step loudly. The smoke
scenario gained an Emit-step allocator-failure probe whose mktemp
stand-in is realistic — it writes the path diagnostic to stderr
like the real one — asserting the fixed message, no mktemp stderr
in the log, and no published directive. The stand-in delegates
non-clusters-template calls to the real binary: the first probe
version intercepted the lib's own stderr-capture `mktemp` and
killed the step before its allocation, which is exactly the kind
of imprecision the probe exists to catch.

### Testing / verification
- `tools/local-gate.sh yaml`, `smoke`, `lb` ALL PASS on Docker
  Desktop darwin/arm64 beside a parallel round's clusters
  (2026-12-17; lb log:
  /private/var/folders/yj/mxgnddj96p105pd5cnf5fc400000gn/T/opencode/gate-lb-selftest-migration.log):
  lb exit 0, 23 PASS lines, the runner-banner-guard line now
  covering the self-test workflow; the live create leg emitted
  `clusters_file` under `RUNNER_TEMP` at mode 600 with content
  equal to the compatibility output, and a LoadBalancer Service
  gained the non-pending EXTERNAL-IP 172.18.0.5 before a clean
  stop/delete.
- The missed-migration shape is proven against the real operative
  file: the guard regex flags `.github/workflows/action-self-test.yaml`
  (which still carries the old wiring until the placement) and
  passes the staged copy — post-placement the same check runs over
  the operative file.
- The staged-file diff is confined to the `env:` mapping (plus its
  comment) and the one read line; the extracted migrated step
  script parses (`bash -n`) and fails loudly with a path-only
  diagnostic when the clusters_file is absent.
- Die-probe: with the staged workflow moved aside, `yaml` dies
  with "the self-test workflow is not staged beside the pair". The
  post-placement shapes (operative-pair scan, leftover-staged-copy
  refusal) are blocked by this node's `.github`-write denial and
  were verified by code read; the placement's mandated `all`
  exercises them for real.
- `tools/local-gate.sh all` still not rerun: the daemon carries a
  parallel round's clusters and the e2e/failure/spaced legs need
  more VM memory than free. Standing pre-release item: run `all`
  on an idle daemon after the placement.

## 2026-12-17 — `clusters_file`: the pair's path-based handoff (LoadBalancer continuation, round run_00mxroi9yz_977eea737572)

**Status:** Landed  **Commits:** this round's commits on main

### What
The staged create action gained a `clusters_file` output — the same
single-line clusters JSON written to a mode-0600 `mktemp` file under
`RUNNER_TEMP` — and `start-load-balancer` switched its input from the
raw JSON `clusters` value to the `clusters_file` PATH. The
compatibility `clusters` JSON output stays. `docs/github-actions.md`
teaches the path form in both `with:` and `env:`.

### Why
Review found the GitHub runner logs resolved `with:`/`env:` values
before action validation, so the raw clusters JSON crossed a
runner-visible surface. Owner decision: emit a file path instead and
preserve `clusters` for compatibility.

### How
Create's Emit step writes the JSON to `mktemp
"${RUNNER_TEMP}/kind-ocp-clusters.XXXXXXXX"` (private by mktemp's own
mode, fixed-message failure like the scope step's reservation) and
emits only its path beside the unchanged `clusters` directive.
Start's validation holds the path to the single-line and
readable-file rules, then refuses credential-looking content through
two layers: a silent raw-byte grep of the file BEFORE jq parses it —
jq keeps one value per duplicated key, so a marker hidden in a
discarded duplicate never reaches the reserialized test — and the
reserialized marker test, which catches markers that only appear
after JSON escape decoding in retained values. The gate's create
action now follows the pair's location: staged beside the staged
pair, operative once the pair is operative, refusing a leftover
staged copy that would shadow a missed create placement. The
runner-banner guard covers both GitHub expression forms (dot and
bracket), pinned by unsafe and safe fixtures on both `with:` and
`env:` — the self-grepped synthetic banner is gone.

### Testing / verification
- `tools/local-gate.sh yaml`, `smoke`, `lb` ALL PASS on Docker
  Desktop darwin/arm64 (2026-12-17; the lb run beside a parallel
  round's clusters on the same daemon; log:
  /private/var/folders/yj/mxgnddj96p105pd5cnf5fc400000gn/T/opencode/gate-lb-final.log):
  23 PASS lines, structurally identical to the pre-review-fix run.
  The lb scenario now covers the duplicate-key and JSON-escaped-marker
  refusals (both layers of the credential check), and the
  banner-guard fixtures in every expression form; its lifecycle leg
  ran the modified create live — `clusters_file` under `RUNNER_TEMP`
  at mode 600, content equal to the `clusters` output, a
  LoadBalancer Service gaining the non-pending EXTERNAL-IP 172.18.0.5.
- Standalone probes (2026-12-17): the extracted validation step
  refuses the duplicate-key document with the fixed message and no
  marker in the log (jq 1.8.2 keeps the LAST duplicate value — the
  pre-fix validator returned "valid" for it, reproducing the review's
  P1); the create-selection block resolves all five tree shapes —
  staged, placed, leftover staging copy → refusal, staged pair
  without staged create → refusal, operative pair without create →
  refusal.
- `tools/local-gate.sh all` was NOT rerun this pass: the Docker
  daemon carries an active parallel round's clusters, and the
  e2e/failure/spaced legs would need more than the free VM memory.
  STAGING.md already mandates `all` after the placement move; rerun
  it on an idle daemon before release.

## 2026-12-17 — Opt-in LoadBalancer support: the start/stop companion pair (consumer-action wishlist item 2)

**Status:** Landed  **Commits:** this round's commits on main

### What
The `start-load-balancer`/`stop-load-balancer` composite pair, staged
under `action/` with a `STAGING.md` placement map: `start` takes
create's `clusters` output (validated as exactly one JSON document
whose values carry no control characters), removes the
`node.kubernetes.io/exclude-from-external-load-balancers` label from
every node of the passed clusters, downloads cloud-provider-kind
v0.12.0 with its per-asset SHA256 verified against repo-carried pin
data, refuses the launch when the daemon already carries a
provider-labeled container, and otherwise runs the provider detached
with its log captured under `RUNNER_TEMP` and the cleanup scope (the
inspected daemon's Docker server ID) plus
launch recorded before it happens; `stop` (its
own action — composites cannot define `post:`) stops only the
provider the pair launched (launch evidence plus per-candidate
kernel-record verification of the executable), emits the captured log
sanitized, and removes the provider's `kindccm-*` containers through
the recorded cleanup scope — retiring both records on success —
ordered before delete
under `if: always()`. `tools/local-gate.sh` gained a `lb` scenario
(recorded wiring, input refusals including two same-line JSON
documents and decoded control characters, a Linux comm-shape and
ownership container probe planting THREE executables — the recorded
path, an unrelated same-named one, and the spaced path-collision
fixture —, a
tampered-download probe, an unsupported-platform probe, the
lifecycle, a pre-mutation one-provider refusal plus the launch-gate
re-check, the macOS path-prefix collision leg, a SIGKILLed provider
with a repeated stop, a full start beside a pre-existing labeled
container, a dead-on-arrival provider, and
stop-without-start beside a foreign same-comm process, a
pre-existing labeled container, a marker without the scope, and a
scope without the marker) and dual-location resolution for the
staged pair. `create`, `delete`, and `lib.sh` untouched.

### Why
Consumers needing LoadBalancer Services ran their own provider today
— the piece StackRox still supplies locally. Opt-in keeps the default
create path untouched: nothing in the existing pair references the
provider.

### How
One design deviation from the wishlist sketch, evidence in the design
record: the provider runs with `--gateway-channel disabled` (the
default channel would install Gateway API CRDs into every cluster the
provider watches — a mutation the consumer did not request) and, on
darwin only, `--enable-lb-port-mapping` (upstream's darwin
auto-detection picks tunnel mode, which hard-errors without root;
port-mapping is the rootless path the macOS gate proves). The
provider's launch is recorded before it happens — start writes the
installed executable's path to the `launched` file under
`<RUNNER_TEMP>/cloud-provider-kind/` immediately before launching —
and stop signals a process
only when its own command line names that recorded executable
(`pgrep -x 'cloud-provider-(k|kind)?'` finds candidates — its
optional tail matches both Linux's comm ("cloud-provider-", the
kernel's 15-char truncation of the name) and macOS's full basename
("cloud-provider-kind") — and `ps -p <pid> -o args=` proves which
candidate is the launch), so a same-named unrelated process is never
signaled and a start killed before the launch leaves no evidence —
it authorizes nothing.
All three empirical unknowns from the scoping brief resolved in the
provider's and gate's favor: rootless darwin works, the graceful
SIGTERM removes the kindccm-* containers themselves (stop's own
removal pass covers the SIGKILLed shape), and the provider honors a
pinned `DOCKER_HOST` (it drives everything through the `docker`
CLI).

### Testing / verification
- `tools/local-gate.sh lb` ALL PASS on Docker Desktop (darwin/arm64):
  a LoadBalancer Service gained the non-pending EXTERNAL-IP
  172.18.0.5 with a live kindccm-* container; after stop, no provider
  process, no kindccm-* container, the captured log emitted with the
  sanitizer prefix on every line. The checksum and platform refusal
  probes start nothing; stop-without-start is a no-op success; a
  SIGKILLed provider's leftovers are cleaned by stop.
- `tools/local-gate.sh all` ALL PASS (see the round's gate log) —
  including the create/delete scenarios unchanged in their
  assertions.
- The provider pattern's Linux half is proven in an ubuntu:24.04
  container (the gate host is macOS and cannot produce it): a
  planted cloud-provider-kind process reads comm
  "cloud-provider-", and the pair's exact pattern matches it with
  empty stderr (procps 4.0.4; 3.3.17 verified by hand — both
  match, neither warns).
- Both review defects were reproduced against the exact landed code
  before the fix (2026-12-17): the old jq filter returned exit 0
  for an invalid-shape document followed by a valid one on the
  same line, and the unexclude step's query then emitted
  {kubeconfig, context} pairs from BOTH documents; a
  JSON-escaped newline-only kubeconfig value decoded through
  command substitution to an empty shell argument.
- The review-fix round's gate run (2026-12-17, Docker Desktop
  darwin/arm64, log:
  /private/var/folders/yj/mxgnddj96p105pd5cnf5fc400000gn/T/opencode/gate-all-reviewfix.log):
  `tools/local-gate.sh all` ALL PASS, exit 0, 48 PASS lines — a
  PASS-line diff against the previous round's verified log shows
  the 46→48 delta is exactly the split one-provider legs and the
  two new stop legs, with every other line byte-identical after
  run-id normalization. The lb scenario now observes: the FULL
  start action refusing at its validation step beside a live
  planted provider — exclusion label intact, nothing installed,
  no launch recorded, the plant untouched; the launch step's own
  gate refusing the same way; a SIGKILLed provider's leftovers
  cleaned through its live launch marker; a provider that dies at
  once failing the launch step after recording the marker, with
  stop succeeding, signaling nothing, and emitting the captured
  log sanitized; stop-without-start leaving BOTH a live unrelated
  same-comm process and a pre-existing labeled container
  untouched; and a hand-written marker naming a binary that never
  ran signaling nothing while still authorizing the labeled
  container's removal. The ubuntu:24.04 probe plants TWO
  executables named cloud-provider-kind: both read comm
  "cloud-provider-", the pattern matches both with empty stderr,
  and the ps-args ownership scan isolates exactly the recorded
  one. The clusters-input refusals additionally cover two
  same-line JSON documents and decoded control characters (LF,
  CR, NUL, a newline-only value), all with fixed messages and no
  raw-value echo.
- The review-round-two fix's gate run (2026-12-17, Docker Desktop
  darwin/arm64, log:
  /private/var/folders/yj/mxgnddj96p105pd5cnf5fc400000gn/T/opencode/gate-all-reviewfix2.log):
  `tools/local-gate.sh all` ALL PASS, exit 0, 52 PASS lines — the
  48→52 PASS-line diff against the previous verified run is
  exactly the reversal of the hand-written-marker leg (the
  planted labeled container now SURVIVES), the three new legs
  (macOS path-prefix collision, repeated stop, start beside a
  pre-existing labeled container, scope-without-marker), and the
  strengthened SIGKILL/dead-on-arrival lines (evidence
  retirement); every other line is byte-identical after run-id
  normalization, and create/delete/e2e/failure/spaced are
  unchanged. Both review defects were reproduced against the
  landed code before the fix (standalone probes on macOS and in
  ubuntu:24.04): the exact spaced-path fixture was SIGTERMed by
  the old args= compare on both platforms, and a marker alone
  removed a pre-existing labeled container — twice, for a
  container created after the first stop.
- The review-round-three fix's gate run (2026-12-17, Docker
  Desktop darwin/arm64, log:
  /private/var/folders/yj/mxgnddj96p105pd5cnf5fc400000gn/T/opencode/gate-all-round3.log):
  `tools/local-gate.sh all` ALL PASS, exit 0, 53 PASS lines — the
  52→53 diff against the previous verified run is exactly the one
  new daemon-binding PASS line (plus the failure scenario's
  run-specific process-group pid); nothing removed or weakened,
  create/delete/e2e/failure/spaced unchanged. The P1 was
  reproduced against the landed code first with the review's
  two-mock-daemon fixture (launch vs A wrote both records; the
  stop run against B `docker rm -f`d B's pre-existing labeled
  container and retired the records, exit 0), and the fixed
  scripts refuse the same fixture (exit 1, the identity lookup
  B's only docker call, records retained) and complete against A
  (exit 0, retired). The gate's new sub-legs prove it on the real
  daemon end to end: after a SIGKILLed provider leaves its
  kindccm-* container behind, a stop run whose docker answers to
  a foreign daemon removes nothing (its call log shows
  `docker info` as the only call), keeps both records, and fails
  with the fixed message; an unidentifiable daemon behaves the
  same; the real stop run then — still authorized by the retained
  records — cleans the containers and retires the evidence. The
  lifecycle's scope-content assert now pins the scope to the
  inspected daemon's Docker server ID.

### Decisions & trade-offs
- **Stop touches only what the pair's own launch evidence
  authorizes (review round P1, 2026-12-17).** The first landing
  found the provider by process name alone: on Ubuntu 24.04 an
  unrelated executable named cloud-provider-kind shares the
  truncated Linux comm `cloud-provider-`, so stop killed it, and
  with no start state at all stop still requested removal of a
  mocked, pre-existing provider-labeled container — the promised
  no-op was not one. The landed design records the launch BEFORE
  it happens (the executable's path, under `RUNNER_TEMP`), gates
  both stop steps on that evidence, and verifies every pgrep
  candidate through its own command line
  (`ps -p <pid> -o args=`, first word = the recorded executable —
  one mechanism on procps and BSD ps, proven with two same-named
  executables planted in an ubuntu:24.04 container). The
  one-provider-per-job refusal stays start's own check and now
  fires in its validation step, ahead of any cluster mutation or
  binary replacement, and again at the launch. The pidfile is
  gone: nothing at runtime read it. The same review round found
  the clusters-input validation passing a second JSON document on
  the same line (jq without `-s` reports only the last document's
  filter result, so a valid tail made the whole input pass, and
  the unexclude step then selected pairs from both documents) and
  decoded control characters reaching kubectl as empty arguments
  (a JSON-escaped newline-only value strips to `""`): the filter
  now slurps and requires `length == 1` — the same shape the docs
  example's consumer loop asserts — and rejects values carrying
  any control character.
- **Ownership is the kernel's record of the executable, and
  cleanup is a scope start establishes before the launch (review
  round two P1s, 2026-12-17).** Round one's fix verified pgrep
  candidates through `ps -p <pid> -o args=` — but args flattens
  the executable and its arguments into one line, so a space
  inside an executable path is indistinguishable from an argument
  boundary: reproduced on macOS and in ubuntu:24.04 with the
  review's exact fixture (a marker naming `<dir>/
  cloud-provider-kind` while a second executable ran at `<dir>/
  cloud-provider-kind isolated/cloud-provider-kind`), the old
  prefix compare SIGTERMed both. The landed check compares the
  kernel's own record — Linux `/proc/<pid>/exe` (with
  " (deleted)" stripped, so a replaced-binary start still owns
  its process) and macOS `ps -ww -o comm=` (the path as exec'd,
  spaces included, argv[0]-derived and so spoofable only through
  `exec -a` — outside the threat model, stated in the design
  record) — against the recorded path and its canonical form.
  The same round found the cleanup still unauthorized-but-active:
  a marker alone (a fixture provider that never contacted Docker)
  got a pre-existing labeled container `docker rm -f`d, and
  because nothing retired the marker a repeat stop removed a
  container created after the first stop. The landed design gives
  cleanup its own record: the launch step refuses to launch when
  the daemon already carries a container labeled
  `io.x-k8s.cloud-provider-kind.cluster` — necessary because
  upstream's own shutdown sweep (v0.12.0 `Controller.cleanup`,
  verified in source: a bare-key `ListByLabel` presence filter,
  any value) deletes every one of them, so a foreign lifecycle's
  labeled objects cannot be preserved — writes the scope record
  beside the launch marker (scope first, marker last, both before
  the launch), and stop's cleanup runs only while BOTH records
  exist, removing the labeled containers and deleting both
  records on success (a failed cleanup keeps them for a retry).
- **The provider pattern's Linux half is proven, not assumed.** The
  first landing matched the provider with
  `pgrep -x 'cloud-provider-(k|kind)'` and a comment claiming
  Linux's comm was "cloud-provider-k" — a 16-char value comm can
  never hold. The verify round caught it in an ubuntu container:
  Linux comm is the 15-char "cloud-provider-", so the pattern
  matched nothing on the target platform (stop silently no-opped
  while the provider ran on; start's one-provider-per-job refusal
  never fired), and the macOS-only gate could not see it because
  macOS matches the full basename. The landed pattern is
  `cloud-provider-(k|kind)?`: the optional tail makes the regex's
  minimum match the 15-char comm, so one pattern covers both
  platforms. The gate now carries the Linux half — an ubuntu:24.04
  container probe plants a cloud-provider-kind process, asserts
  the comm is the 15-char truncation and the pair's exact pattern
  matches it with empty stderr — and a static check ties every
  `pgrep -x` call in both action.yml files to the same recorded
  pattern the gate itself uses, so the actions and the gate cannot
  drift apart.
- **Cleanup authority is bound to the launch-inspected daemon, and
  every signal re-verifies ownership at signal time (review round
  three, 2026-12-17).** The round-two fix made stop's removal
  require the launch marker AND the cleanup scope — but the
  scope's payload was a constant label, so the record proved a
  scope had been established without naming WHICH daemon had been
  inspected. The review reproduced the consequence with two mock
  daemons, and the reproduction was repeated against the landed
  code before the fix: a launch against an empty mock daemon A
  (a die-at-once provider) recorded both evidence files, and a
  stop pointed at a mock daemon B carrying a pre-existing
  provider-labeled container listed it, `docker rm -f`d it, and
  retired the records — exit 0, an authorized deletion on a daemon
  the pair never verified. The landed scope payload is the
  inspected daemon's Docker server ID (`docker info --format
  '{{.ID}}'`, read in the launch step right after the
  labeled-container check and refused if unreadable), and stop's
  cleanup step re-reads the current daemon's ID before removing
  anything: a mismatch or a lookup failure deletes nothing, keeps
  both records for a retry against the right daemon, and fails the
  step (the cleanup this action owes did not happen — a silent
  no-op would hide the leak). The same round's P2s: the SIGKILL
  escalation now signals only through one helper that re-verifies
  the kernel executable record immediately before every kill (the
  old force loop signaled a pid list captured before its final
  one-second sleep — a provider exiting during that sleep could
  have its pid reused, and the stale list would hit the reuse),
  with a gate assert that the stop action holds exactly one kill
  call site; and the stop header no longer claims "either record
  missing means nothing is signaled" — the marker alone authorizes
  signaling (it proves the launch), the scope adds removal
  authority only, and the two are documented as distinct.
- **The gate's `failure` scenario was re-pointed** (the one change
  outside the pair): it killed the create at cluster 2's container
  appearance and expected the plain delete to clean the half-created
  prefix. Since the delete-ownership hardening (review must-1,
  2026-12-15) that shape is an `ErrUnproven` refusal by design —
  kind's label-based listing makes a half-created cluster a delete
  candidate, and unproven candidates abort the run naming
  `--recover`. No consumer-gate run is recorded after the hardening,
  so nothing caught it; this round's first `all` run did (refusal
  text: "cluster …-1 matches the generated shape … but has no
  kind-ocp state record"). The scenario now kills mid-verify — both
  clusters' records are written and bound, the shape the `if:
  always()` delete actually cleans — asserts the scope AND clusters
  outputs survived, and dies loudly if the kill misses the run. The
  interrupted-provisioning `--recover` contract stays owned by
  kind-ocp's integration suite.

### Follow-ups
- The hosted LoadBalancer proof (runner traffic, cross-cluster
  traffic, failure cleanup through the pair) is wishlist item 3; it
  needs this landed first.
- The provider's binary-checksum pin is not covered by `make
  check-pins`; a release-binary checksum monitor is a possible
  follow-up (noted in the design record's open items).

## 2026-12-15 — Nightly action-self-test red: the released binary's machine-config pin died upstream

**Status:** Skipped (fix is a new release cut, an owner decision; not cut)  **Commits:** none

### What
Three action-self-test runs failed at the machine-config layer (runs 49019744232,
49153332079, 49397633016). The 2026-12-14 nightly installed kind-ocp v0.4.2 and
died waiting 0/1 replicas on the machine-config-operator Deployment pinned to
`sha256:7e136f52…` (saved log: /tmp/ci-selftest-49397633016.log).

### Why
Upstream re-published the 5.2 tag at 20:06Z on 2026-12-10 and garbage-collected
the digests v0.4.2 pins (404 confirmed, ledger 2026-12-11). Main had already
moved through the 2026-12-11 and 2026-12-14 emergency repins (`e5f43bd`, `2bb661b`).

### How
The parallel CI-investigation round confirmed the dead-pin mechanism as its
secondary target (ledger, 2026-12-15). The action pair itself is healthy: the
failure sits in the released binary's pinned input, not in the actions.

### Decisions & trade-offs
- Fix = cut a new release carrying the live pins. The CI-investigation round
  deliberately cut none — an owner decision, per the round's scope.

### Follow-ups
- Same mechanism and precedent as v0.4.1/v0.4.2 (dead pin → patch release →
  default bump): see the 2026-12-10 entry below.

## 2026-12-10 — kind_ocp_version defaults to v0.4.1, then v0.4.2 (37bab8a, d1785cd)

**Status:** Landed  **Commits:** `37bab8a`, `d1785cd`

### What
Two same-day default bumps: v0.4.0 → v0.4.1 (`37bab8a`, the MCO repin release),
then v0.4.1 → v0.4.2 (`d1785cd`, the service-ca repin release).

### Why
Upstream digest GCs killed each previous release's machine-config pin. Fresh
runner creates through the actions failed until the default named a release
with live pins.

### How
Authorized `.github/` edits to both `action.yml` files, per the established
"bump and release" instruction. Local gate ALL PASS after each bump.

### Testing / verification
- Remote self-test GREEN after each bump: run 48465312255 (v0.4.1), run
  48573438154 (v0.4.2). Each fresh hosted runner created and deleted a
  full-profile cluster pair through the newly pinned release.

### Follow-ups
- The 20:06Z 5.2 tag re-publish killed v0.4.2's machine-config pin hours after
  the self-test went green — the root of the 2026-12-15 failures above.

## 2026-12-09 — kind_ocp_version defaults to v0.4.0 (490eed6)

**Status:** Landed  **Commits:** `490eed6`

### What
Default `kind_ocp_version` v0.2.1 → v0.4.0 in both `action.yml` files
(`go_version` 1.27.4 still satisfied the release's Go requirement).

### Why
v0.4.0 was published at 07:07:48Z; the actions default tracks the current
release so consumers get the machine-config layer and parallel create.

### How
Authorized `.github/` edit, local gate ALL PASS, pushed as 490eed6.

### Testing / verification
- Remote self-test GREEN (run 48250727706, conclusion success) — the v0.4.0
  release and consumer-action bump complete end to end.

## 2026-12-04 — count input default pinned to 2; kind_ocp_version defaults to v0.2.1 (93c1fce, cebe4af)

**Status:** Landed  **Commits:** `93c1fce`, `cebe4af`

### What
- `93c1fce`: the create action's `count` input default pinned to `2`. The CLI's
  own default moved to 1 that morning; the action kept the two-cluster contract
  the self-test and output contract assert.
- `cebe4af`: default `kind_ocp_version` v0.1.1 → v0.2.1 in both actions, after
  v0.2.1 was published (11:27:37Z).

### Why
The CLI default change would otherwise have silently changed the action's
behavior. The version bump followed the "no self-update" rule: an authorized
edit, never an automatic one.

### How
Authorized `.github/` edits; local gate ALL PASS (the create leg installed
v0.2.1 end to end).

### Testing / verification
- Remote self-test GREEN twice: run 47315559104 (count default), run 47329741337
  (v0.2.1 default).

## 2026-11-27 — Authorized move into .github/, v0.1.2 tag, remote self-test green (faebf1a)

**Status:** Landed  **Commits:** `faebf1a`, `a271580`

### What
Staged files moved to their operative paths: `.github/actions/{create,delete}/`
plus `lib.sh`, the self-test to `.github/workflows/action-self-test.yaml`, the
local gate to `tools/local-gate.sh`. Stale STAGED FILE blocks and staging
references cleaned. Tag v0.1.2 cut and pushed. Roadmap item checked off
(`a271580`).

### Why
`.github/` is protected from the automated sessions that develop this repo. The
move was planned from the start as authorized-session work per `action/MOVE.md`
(removed once it landed).

### How
Pure relocation plus reference cleanup — no content edits, because the staged
`uses:` paths were already the final operative ones. Local gate ALL PASS on the
operative paths.

### Testing / verification
- Remote self-test dispatched with the guarded script: GREEN in 3m11s on the
  v0.1.2 tag. Consumers reference the actions at that tag.

## 2026-11-26 – 2026-11-27 — The pair built and self-tested under action/ (round run_00mwxfl16r_7a5a85896512)

**Status:** Landed  **Commits:** `1c60127`, `7331f20`, `2e52a34`, `ce4add1`, `b3a6c0d`, `a8a4943`, `38c3921`, `7dd2673`

### What
The `create`/`delete` composite pair, the shared `lib.sh`, the staged
dispatch+nightly self-test workflow, the local gate, `action/MOVE.md`, a README
consumer section, and the §8 design record — 8 files, +1197 lines, all staged
under `action/`.

### Why
Roadmap item: let GitHub-Actions jobs in other repos (StackRox, Compliance
Operator) stand up kind-ocp clusters. Prow consumers were dropped — they cannot
use composite actions.

### How
One evidence-backed deviation from the roadmap sketch: no buildx setup step
(evidence in the design record). Six review-fix rounds then hardened the pair:
resolvable pins and exact gate wiring, real-runner inputs and single-line
outputs, dispatch-run gating, the invocation-unique reserved default prefix
(one mktemp call both draws and reserves it), single-line input refusals, and
the classification-independent log neutralizer against both runner
workflow-command parsers.

### Decisions & trade-offs
- Staging under `action/` with an authorized move after gating, rejected
  developing directly in `.github/` — the plugin's protectedPaths guard blocks
  every automated run from that tree.
- Local gate asserts exact step wiring instead of emulating `${{ }}`
  expressions — a partial-emulation design had accepted a step that could never
  run (design record).

### Testing / verification
- Local gate scenarios yaml/smoke/e2e/failure/spaced ALL PASS on Docker
  Desktop. The e2e created two full-profile clusters through the actions' own
  scripts installing the published v0.1.1, asserted the clusters JSON contract,
  a credential-leak grep, and clean delete.

### Follow-ups
- Round 14 died on a provider outage mid-verify (network, not a defect); round
  15 re-gated green. The authorized move is the 2026-11-27 entry above.
