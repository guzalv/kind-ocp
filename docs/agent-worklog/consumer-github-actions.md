# Consumer GitHub Actions — the create/delete composite pair

Retroactive backfill (2026-12-15): reconstructed from git history, design records, and the ledger; not written at implementation time.

Standing rationale, contract decisions, and the local-gate design live in the design record: [docs/design/consumer-github-actions.md](../design/consumer-github-actions.md) (§8). This file records the change events.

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
