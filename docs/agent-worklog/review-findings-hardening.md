# Review findings hardening

## 2026-12-16 — delete ownership: the TLS regression joins the gate that runs it (review P1 × 2 + simplicity, twenty-sixth pass)

**Status:** Landed  **Commits:** b480098, f03c69a (round run_00mxq8onzk_bc4b7aee323b — the review gate's two P1s and simplicity finding on the twenty-fifth pass, fixed forward on main)

### What
- **`make integration` now runs `./internal/provider/kind` alongside
  `./test/integration/...`.** The gate's first P1: the TLS regression
  was invisible to both standard gates — the unit gate cannot see
  tagged files, and the integration recipe stopped at test/integration
  — so a future endpoint-only pin regression could pass CI's own
  `make integration`. The recipe's comment now says what the second
  package adds: the real CLI against a loopback TLS listener in an
  isolated DOCKER_CONFIG — no daemon, no cluster, seconds not hours,
  skipped where the docker CLI is missing. The test stays
  package-local and tagged, and the workflow file itself needs no
  change — CI calls the recipe.
- **The fixture clears `DOCKER_TLS`.** The gate's second P1,
  reproduced before the fix: with ambient `DOCKER_TLS=1` the `-H`
  probe negotiated TLS and succeeded, because the fixture's own CA
  and client certificate sit in the config dir the CLI's default
  cert path resolves to — the inherited switch handed even the
  plaintext verdicts the context's TLS material. `DOCKER_TLS` joins
  `DOCKER_HOST`, `DOCKER_CONTEXT`, `DOCKER_TLS_VERIFY`, and
  `DOCKER_CERT_PATH` in the cleared set, with the corner-case reason
  as a comment in the test. Empty-string `DOCKER_TLS` behaves as
  unset — the rerun below is the proof: had it counted as set, the
  plaintext verdicts would have negotiated TLS and failed.
- **The simplicity finding: duplicated state gone.** The fixture's
  `cluster` field was never read, and the `overTLS` event field
  duplicated what the listener already guarantees — `ServeTLS` with
  `RequireAndVerifyClientCert` only completes handshakes the fixture
  CA signed, with the context's client certificate, so every recorded
  event arrived over verified mutual TLS by construction. The field,
  its recording, and its assertion loop are removed; the sequence and
  request checks (label filter, force-and-volumes flags) prove the
  same requirements.

### Why
A regression only guards the pin if something runs it. The
twenty-fifth pass built the real-TLS proof but left it outside every
gate CI runs; this pass puts it inside one and makes the fixture's
isolation real against the one ambient variable it had left open.

### How
- The pin, the removal guards, the refusal wording, and `--recover`
  are untouched: `kindocp/` has a zero-line diff this pass, and the
  production `internal/provider/kind` code is unchanged — the diff is
  the Makefile recipe and the test file only.

### Testing / verification (observed)
- Reproduced the gate's finding at HEAD before the fix:
  `DOCKER_TLS=1 go test -tags integration -count=1 -run
  TestVerifiedDeleteThroughANamedTLSContext ./internal/provider/kind`
  FAIL — "docker -H tcp://… against the TLS listener succeeded".
- After the fix, that exact case PASS (0.27 s); a hostile ambient
  environment (DOCKER_TLS=1, DOCKER_TLS_VERIFY=1,
  DOCKER_CERT_PATH=/nonexistent, unreachable DOCKER_HOST, set
  DOCKER_CONTEXT) PASS (0.19 s).
- The recipe's expansion: `make -n integration` prints the new
  package pair; running that exact pair with a `-run` filter matching
  only the TLS test shows test/integration "[no tests to run]" and
  the kind package PASS (0.21 s) — both package patterns build under
  the tag.
- Gates at HEAD: `go test -count=1 ./...` 45 packages ok / 0 FAIL;
  `go test -tags integration -count=1 ./internal/provider/kind` ok;
  `-race` clean on internal/provider/kind, kindocp, internal/state;
  `make lint` 0 issues and `golangci-lint run --build-tags
  integration` on the kind package 0 issues; `go vet` and
  `go vet -tags integration` clean; gofmt clean; `git diff --check`
  clean.
- Store hygiene after every run: `docker context ls` unchanged
  (default + desktop-linux, desktop-linux current), 0 containers.

### Follow-ups
- Carried over, outside this round: untracked
  `scratch/exporter_probe_test.go` must sit behind the integration
  tag if ever committed; local main needs a push owner.

## 2026-12-16 — delete ownership: one pin form, proven against a live TLS listener (review P1 + simplicity + P2, twenty-fifth pass)

**Status:** Landed  **Commits:** 418e29b, bb32eeb (round run_00mxq8onzk_bc4b7aee323b — the review gate's P1 and simplicity gate on the twenty-fourth pass, fixed forward on main; the gate's P2 comment precision folded in)

### What
- **`internal/provider/kind`: the pin collapses to one form — the
  context's name — and the `dockerPin` type is gone.** The gate's
  simplicity finding: neither caller needed the type or its `argv`
  method. `resolveDockerPin` now returns the two `--context` argv
  elements directly and `pinnedDockerRunner` prepends them
  (`slices.Concat`), for every connection shape: a set DOCKER_HOST
  makes the CLI itself resolve `default`, whose endpoint and TLS
  settings it then reads from the inherited environment
  (live-verified on 28.1.1 before coding: `docker context inspect
  --format '{{.Name}}'` returns `default` with DOCKER_HOST set even
  while the store's currentContext is a named context and
  DOCKER_CONTEXT is set; `--context default` dials the DOCKER_HOST
  endpoint and beats DOCKER_CONTEXT; empty-string DOCKER_HOST and
  DOCKER_CONTEXT behave as unset). The `-H` branch froze an address
  the environment had already frozen for the process's life — the
  twenty-fourth pass's own rationale said it "changes nothing
  there" — so unification loses no property and drops a branch.
  The empty-name refusal, the failing-resolution refusal, and the
  resolve → ps → rm → ps sequence are unchanged.
- **The fake TLS regression is replaced by a Docker-CLI integration
  regression** (`internal/provider/kind/kind_tls_integration_test.go`,
  behind the integration tag — the standing rule: tests that run
  real Docker sit behind it): an isolated DOCKER_CONFIG (the user's
  store is never read or written), a Go-generated CA and dual-use
  leaf (server + client auth, SAN 127.0.0.1), and a loopback
  listener that only completes handshakes the CA signs and that
  requires the context's client certificate. Three verdicts, in
  order: `docker -H <tls-endpoint> ps` fails before selection
  (plaintext to TLS — the endpoint-only pin the review named); the
  pinned handoff succeeds end to end (resolution → TLS selection →
  per-ID removals with `force=1&v=1` → confirming read), with a
  `docker context use` flip landing inside the first selection's
  response so the rm and the confirmation can only reach the
  listener through the pin — the store's current context is the
  decoy (a dead endpoint) from the rm on, and the test proves the
  flip landed; and a DOCKER_HOST shape without env TLS fails before
  selection carrying the listener's plaintext-mismatch response —
  any other failure shape would mean the resolution left the CLI's
  own DOCKER_HOST rule.
- **The gate's P2, folded in:** the pin's comments now say what the
  pin resists — a change of the active context selection
  (`docker context use`) — and what it follows: an edit of the
  selected context in the store, an endpoint re-point included. The
  daemon-identity residuals stay out of scope, as before.

### Why
A fake recorder cannot speak TLS: the twenty-fourth pass's TLS
"regression" asserted argv the preceding argv subtest already
asserted, while the TLS semantics lived only in one-off probes.
The regression now runs the real CLI against a real TLS listener
in the gate, and the flip inside it turns the pin's own threat — a
mid-handoff context switch — into the very thing the pass depends
on. And one pin form is one story to test and document, not two.

### How
- The zero-exit/no-acknowledgment refusal, the post-rm confirmation
  read, the genuinely-gone cleanup, and `--recover` are untouched:
  `kindocp/` has a zero-line diff this pass. The refusal wording is
  unchanged ("cannot resolve the Docker connection").
- The unit subtests now dispatch through `resolvingRecorder`, which
  answers the resolution once; the eleven former `-H` subtests
  assert the `--context` pin, and the provider makes no
  environment-based branch anymore — the unit suite is
  ambient-env-insensitive by construction (verified: hostile and
  empty ambient DOCKER_HOST/DOCKER_CONTEXT both pass).
- Docs follow: the provider contract (`provider/provider.go`
  Delete), the kind `Delete`/`deleteVerified`/`resolveDockerPin`/
  `pinnedDockerRunner` comments, PLAN §3.4, and troubleshooting
  item 3 state the one pin form.

### Testing / verification (observed)
- `TestDeleteWithAVerifiedTarget` 14 RUN / 0 FAIL (the fake TLS
  subtest is the one removed; every other refusal shape kept).
- `TestVerifiedDeleteThroughANamedTLSContext` PASS (0.28 s, real
  CLI, no daemon). Discrimination, both ways, snapshot restored
  byte-identical (cmp-verified): the pin degraded to the
  twenty-third pass's `-H <endpoint>` form fails the regression
  with the plaintext-mismatch error at the selection and fails 11
  unit subtests; the pin dropped entirely fails the regression with
  the rm dialing the flipped decoy (`Cannot connect … tcp://
  127.0.0.1:1`) — the mid-run reroute the pin exists to close.
  Restored, both suites pass.
- Gates at HEAD: `go test -count=1 ./...` 45 packages ok / 0 FAIL;
  `-race` clean on internal/provider/kind, kindocp, internal/state;
  `make lint` 0 issues and `golangci-lint --build-tags integration`
  on the kind package 0 issues (the tagged file is invisible to the
  plain lint gate); `go vet` and `go vet -tags integration` clean;
  gofmt clean; `git diff --check` clean.
- Live daemon, staggered (0 containers before and after every run):
  with DOCKER_HOST pinned per §5.1, `TestCreateDeleteLifecycleMinimal`
  PASS 73.7 s — a PATH-shim argv log of the run shows the provider's
  exact calls: `context inspect --format {{.Name}}`, then
  `--context default ps -a --no-trunc …` → `--context default rm
  -f -v <full 64-hex ID>` → confirming `--context default ps`,
  twice, with zero `-H` invocations in the whole 175-call log
  (kind's own library calls resolve unpinned, as before). Again
  with DOCKER_HOST unset: PASS 64.5 s, the same shape pinned to
  `--context desktop-linux`. `TestDeleteOutOfBandRemovalCleansRecords`
  PASS 27.0 s — the genuinely-gone cleanup intact.
- Store hygiene after every run: `docker context ls` unchanged
  (default + desktop-linux, desktop-linux current), 0 containers.

### Follow-ups
- Carried over, outside this round: untracked
  `scratch/exporter_probe_test.go` must sit behind the integration
  tag if ever committed; local main needs a push owner.

## 2026-12-16 — delete ownership: the pin keeps the context's TLS material (review P1 + P2, twenty-fourth pass)

**Status:** Landed  **Commits:** c35d783, 9f726ec (round run_00mxq8onzk_bc4b7aee323b — the review gate's P1 on the twenty-third pass, fixed forward on main; the gate's P2 folded in)

### What
- **`internal/provider/kind`: the verified removal's pin keeps the
  selected context's TLS material.** The review gate's P1 on the
  twenty-third pass: pinning the resolved endpoint with `-H` drops
  the context's CA, client credentials, and TLS verification
  settings, so the CLI connects plaintext to a TLS daemon and fails
  before selecting any IDs. `resolveDockerPin` now returns the
  connection, not the address: `-H` with DOCKER_HOST's endpoint —
  still the right pin there, since that branch's TLS, when present,
  rides DOCKER_TLS_VERIFY and DOCKER_CERT_PATH in the inherited
  environment, fixed for the process's life — or `--context` with
  the active context's NAME, resolved once through
  `docker context inspect --format '{{.Name}}'` exactly as the CLI
  itself resolves it, and pinned onto every call. `--context`
  overrides DOCKER_HOST, DOCKER_CONTEXT, and the store's current
  context (all verified live), so the mid-run `docker context use`
  reroute the twenty-third pass closed stays closed, and the
  context's TLS material travels with every call.
- **Fail-closed on the empty name:** `--context ""` is silently
  ignored by the CLI (verified live: exit 0 against the live
  daemon, the pin would un-bind), so a context that reports no name
  refuses before any selection, like the failing resolution already
  did. The refusal follows the new shape: "refusing to delete …
  cannot resolve the Docker connection to bind the removal to …".
- **The gate's P2, folded in:** the twenty-third pass's re-point
  claim is corrected in place — flips before the rm fail closed
  through the empty-acknowledgment gate, but a flip between the rm
  and the confirming read is not closed (the acknowledgment can
  come from one daemon, the confirming read's emptiness from
  another). The residual stands for both pin forms: neither an
  address nor a context name is daemon identity.

### Why
The twenty-third pass froze the address, but the connection a
context describes is more than its address: its CA, client
credentials, and verification settings live in the context store,
and only the context's name reaches them. A pin that drops them is
a pin to a daemon the CLI cannot talk to.

### How
- The zero-exit/no-acknowledgment refusal, the post-removal
  confirmation read, the genuinely-gone cleanup, and `--recover`
  are untouched: the change is confined to what
  `resolveDockerPin`/`pinnedDockerRunner` put in front of the same
  resolve → ps → rm → ps sequence.
- Docs follow: the provider contract (`provider/provider.go`
  Delete), the kind `Delete`/`deleteVerified` comments, PLAN §3.4,
  and troubleshooting item 3 state the two pin forms and quote the
  new refusal wording.

### Decisions & trade-offs
- The context path pins the NAME, not the context's definition: a
  context edited in the store mid-run is followed (the review gate
  accepted this residual — `-H` froze the address but dropped TLS,
  and a frozen address that cannot carry the connection is no pin).
- The DOCKER_HOST branch keeps `-H`: with the env var set the
  resolution makes no docker call at all, every unpinned call would
  resolve the same endpoint, and `-H` beats DOCKER_HOST and
  DOCKER_CONTEXT alike, so the pinned calls equal the unpinned ones.
  [Twenty-fifth pass: superseded — the pin is `--context <name>`
  for every shape now; a set DOCKER_HOST makes the CLI itself
  resolve `default`, whose endpoint and env TLS it reads per call
  (live-verified), so the branch's freeze survives with one less
  pin form.]

### Testing / verification (observed)
- Live premises, Docker 28.1.1, before coding: `--context <named>`
  beats a set DOCKER_HOST (ps against the live daemon exits 0 with
  DOCKER_HOST pointed at a dead address); DOCKER_HOST beats
  DOCKER_CONTEXT (the same ps dials the dead address); `-H` beats
  DOCKER_CONTEXT; no-arg `docker context inspect` resolves the
  effective context (the DOCKER_CONTEXT one when set, "default"
  carrying DOCKER_HOST's endpoint when that is set); `--context ""`
  is silently ignored (exit 0 against the live daemon).
- Live TLS fixture, the P1 reproduced and the fix's premise proven
  in one pair: a context with a CA pointing at a live
  `openssl s_server` TLS listener — `docker --context … ps` fails
  with `error during connect: Get "https://…": tls: failed to
  verify certificate: x509 …` (the CA loaded, verification
  attempted), while `docker -H tcp://… ps` fails with `Get
  "http://…": EOF` (plaintext, TLS dropped). The probe context was
  removed afterwards and the store verified back to its two
  entries.
- `TestDeleteWithAVerifiedTarget` 15 RUN / 0 FAIL. The eleven
  DOCKER_HOST subtests still assert the `-H` pin argv and dispatch;
  [twenty-fifth pass: those subtests now resolve and assert the
  `--context` pin, and the TLS coverage moved to a real-CLI
  regression behind the integration tag;] the
  context-path subtests now resolve the name (`{{.Name}}`) and
  assert `--context <name>` on the selection, the rm, and the
  confirmation; a new regression exercises a named TLS context —
  the fixture's active context is a TLS-bearing one, its calls
  dispatch only through the `--context` pin, and no recorded argv
  may carry `-H`, the pin form the live fixture proved cannot
  reach a TLS daemon.
- Discrimination, recorded: with the context-path pin temporarily
  reverted to `-H <name>` (file snapshotted, restored
  byte-identical, cmp-verified), exactly the two context-path
  subtests fail — the TLS regression names the exact argv
  ("unexpected docker call [-H kindocp-test-tls-ctx ps -a
  --no-trunc …]") — and the other 13 pass (the DOCKER_HOST branch
  is unchanged, and the failing/nameless-resolution refusals fire
  before any pin exists). Restored, all 15 pass.
- Determinism: the focused suite passes with the ambient DOCKER_HOST
  unreachable, with DOCKER_CONTEXT set, with both set, and with
  both unset.
- Gates (observed): `go test -count=1 ./...` 45 packages ok, 0
  FAIL; `-race` clean on internal/provider/kind, kindocp, and
  internal/state; `make lint` 0 issues; `go vet` and `go vet
  -tags integration` clean; gofmt clean; `git diff --check` clean.
- Live daemon, staggered (0 containers before and after): with
  DOCKER_HOST pinned to the Desktop socket per §5.1,
  `TestCreateDeleteLifecycleMinimal` PASS 70.13 s — the verified
  delete ran selection → rm → confirming selection all pinned
  through `-H`, the real rm echoing every requested ID, tree
  cleared. Again with DOCKER_HOST unset (the context path, active
  context desktop-linux): PASS 60.36 s, and a PATH shim recording
  the argv shows the provider's exact pinned calls —
  `context inspect --format {{.Name}}`, then `--context
  desktop-linux ps -a --no-trunc --filter label=… --format {{.ID}}`,
  `--context desktop-linux rm -f -v <full 64-hex ID>`, and the
  confirming `--context desktop-linux ps` — twice, one per delete
  cycle, while kind's own calls in the same log resolve the
  context unpinned. `TestDeleteOutOfBandRemovalCleansRecords` PASS
  26.08 s — the genuinely-gone cleanup still erases the tree.

### Follow-ups
- Carried over, outside this round: untracked
  `scratch/exporter_probe_test.go` must sit behind the integration
  tag if ever committed; local main needs a push owner.

## 2026-12-16 — delete ownership: one endpoint binds the verified removal (review P1 + P2, twenty-third pass)

**Status:** Landed  **Commits:** 17f284b, ca5b401 (round run_00mxq8onzk_bc4b7aee323b — the review gate's P1 on the twenty-second pass, fixed forward on main; the gate's P2 folded in)

### What
- **`internal/provider/kind`: the verified removal resolves one Docker
  endpoint and pins its selection, rm, and confirmation to it.** The
  review gate's P1 on the twenty-second pass: the CLI echoes the rm's
  argument after a successful remove response, and Moby resolves an
  argument that matches no container ID by name (ID-shaped names
  included), so an rm a context change rerouted to another daemon
  could remove a different object there and still echo the requested
  IDs — the argument echo satisfied the acknowledgment check, and
  that daemon's empty confirmation list let the caller erase state
  while the verified cluster remained. `deleteVerified` now resolves
  the endpoint once — DOCKER_HOST when set, else the current
  context's endpoint through `docker context inspect`, which
  resolves DOCKER_CONTEXT and the default context exactly the way
  the CLI itself does (verified live on 28.1.1) — and
  `pinnedDockerRunner` puts `-H <endpoint>` on every call, which
  overrides the CLI's own resolution (verified live: `-H` beats a
  set DOCKER_HOST), so a context change mid-run can no longer move
  any of the three calls. An empty resolution refuses rather than
  pin: `-H ""` is silently ignored by the CLI (verified live), which
  would un-bind the calls it was meant to bind.
- **Verified success rests on the pinned daemon's fresh selection,
  with the echo kept as the positive-confirmation gate:** the
  confirming read on the same pinned endpoint is the verdict — none
  of the removed IDs may appear in it — and the rm's stdout
  acknowledgment still requires every requested ID, so a zero-exit
  rm that removed nothing (containers gone out of band mid-run)
  keeps refusing. The residue, read-error, truncated-line,
  empty-selection, and ErrTargetReplaced refusals are unchanged;
  the sequence stays resolve → ps → rm → ps.
- **The gate's P2, folded in:** the unacknowledged-refusal message
  says the listed IDs are unconfirmed rather than that the command
  removed nothing (a partial acknowledgment can follow a partial
  removal), and the post-rm comment no longer promises a re-run
  completes a pending removal — the re-run is the remedy, never a
  promise.
- **Docs:** the provider contract (`provider/provider.go` Delete),
  the kind `Delete`/`deleteVerified` comments, PLAN §3.4, and
  troubleshooting item 3 state the binding and drop the "another
  daemon's answer" explanation the binding removes; the kindocp
  handoff comments now say the proof and the handoff each resolve
  the active context on their own.

### Why
The twenty-second pass gated the rm's own answer, but the echo is
the argument, not the removed identity: against a separately
resolved invocation it can acknowledge a removal the selection's
daemon never did. Only the shared endpoint makes the echo and the
confirming read mean one daemon.

### How
- The resolution failure is a plain refusal before any selection —
  "refusing to delete … cannot resolve the Docker endpoint …"
  [wording since the twenty-fourth pass: "cannot resolve the
  Docker connection"] —
  flowing through kindocp's existing non-ErrTargetReplaced branch,
  keeping the tree; `--recover`, the genuinely-gone cleanup, and
  the rm non-zero path are untouched.
- `nodeContainerIDs` and the dockerRecorder seam are unchanged: the
  pin is argv (`-H <endpoint>` first), the fakes dispatch through
  `pinnedSubcommand`, and an unpinned call lands in the
  unexpected-call error — the pin is asserted on every call by
  construction.

### Decisions & trade-offs
- Env-first resolution, matching the CLI's own precedence
  (DOCKER_HOST > context store): with the env var set the
  resolution makes no docker call at all, and the pinned `-H`
  equals what every call would resolve anyway — the protective
  value is the context-store path, where `docker context use` can
  rewrite the store between two unpinned calls.
- The empty-selection refusal still names the context-change
  remedy: the proof (outside the handoff) still resolves its
  context on its own, so proof and handoff can disagree — the
  binding closes the within-handoff gap the review named, not the
  proof-to-handoff one that refusal guards.
- The pinned endpoint is an address, not a daemon instance: a
  socket that re-points mid-run still fails closed while the flip
  lands before the rm — the acknowledgment and residue checks
  disagree across the flip and refuse. [Corrected in the
  twenty-fourth pass: a flip between the rm and the confirming
  read is not closed — the rm's acknowledgment can come from one
  daemon while the confirming read's emptiness comes from another;
  neither an address nor a context name is daemon identity.]

### Testing / verification (observed)
- Live premise, Docker 28.1.1, before coding: `docker info
  --format '{{.ClientInfo.Host}}'` does not exist in 28.1.1 (the
  clientInfo fields carry no Host), so the resolution uses
  `docker context inspect --format '{{.Endpoints.docker.Host}}'`,
  which resolves DOCKER_CONTEXT=default to unix:///var/run/docker.sock
  and the desktop context to its own socket; `-H <host> ps`
  round-trips, `-H` beats a set DOCKER_HOST, and `-H ""` is
  silently ignored (the empty-resolution refusal's reason).
- Live sequence with a throwaway labeled container, through the
  exact pinned argv the code issues: the context-inspect resolution
  returned the desktop socket, the `-H`-pinned `ps -a --no-trunc
  --filter label=…` returned the full 64-hex ID, the `-H`-pinned
  `rm -f -v <full-id>` echoed that ID, and the pinned confirming
  ps listed nothing; 0 containers before and after.
- `TestDeleteWithAVerifiedTarget` 14 RUN / 0 FAIL. The eleven
  docker-touching subtests now assert the pin on every call (the
  recorded argv and the dispatch by construction); three new
  subtests pin the context-path resolution (inspect, then ps/rm/ps
  all pinned to the resolved endpoint), the failing resolution
  (plain refusal naming the cluster, only the inspect call ran),
  and the empty resolution.
- Determinism pinned: the suite passes with the ambient DOCKER_HOST
  set to an unreachable address, with DOCKER_CONTEXT set, and with
  both unset — the subtests set their own env through t.Setenv.
- Discrimination, recorded: with the binding temporarily reverted
  (file snapshotted, restored byte-identical, cmp-verified), 12 of
  14 subtests fail, each naming the unpinned argv ("unexpected
  docker call [ps -a --no-trunc …]"); the two that pass never reach
  docker (the truncated-binding refusal and the cancelled context).
  Restored, all 14 pass.
- Gates (observed): `go test -count=1 ./...` 45 packages ok, 0
  FAIL; `-race` clean on internal/provider/kind, kindocp, and
  internal/state; `make lint` 0 issues; `go vet` and `go vet
  -tags integration` clean; gofmt clean.
- Live daemon, staggered (0 containers before and after, DOCKER_HOST
  pinned to the Desktop socket per §5.1):
  `TestCreateDeleteLifecycleMinimal` PASS 68.86 s — the verified
  delete resolved the endpoint from DOCKER_HOST and ran selection →
  rm → confirming selection all pinned to it, the real rm echoing
  every requested ID, tree cleared;
  `TestDeleteOutOfBandRemovalCleansRecords` PASS 26.46 s — the
  genuinely-gone cleanup still erases the tree.

### Follow-ups
- The untracked `scratch/exporter_probe_test.go` remains untracked
  (passed this round's full run; it must sit behind the integration
  tag if a future round commits it — carried from the last passes).
- The local-main/origin-main divergence is unchanged and still
  needs an owner outside this round.

## 2026-12-16 — delete ownership: the rm's own output must acknowledge the removal (review P1 + P2, twenty-second pass)

**Status:** Landed  **Commits:** 6ffb6b8, 4f07345 (round run_00mxq8onzk_bc4b7aee323b — the review gate's P1 on the twenty-first pass, fixed forward on main; the gate's P2 folded in)

### What
- **`internal/provider/kind`: a verified removal now requires the rm's
  own stdout to acknowledge every requested ID.** The review gate's P1
  on the twenty-first pass: every docker CLI call resolves the active
  context on its own, so after the selection proved the target the rm
  could run on another daemon — and on that daemon Docker 28.1.1's
  `rm -f` suppresses NotFound, prints no removal IDs to stdout, and
  exits zero, while the confirmation selection on the same wrong
  daemon lists nothing. Two reads of one wrong answer stood in for
  positive confirmation: `deleteVerified` returned nil and the caller
  erased the state tree while the verified cluster lived on the
  original daemon. The twenty-first pass's happy-path fake reproduced
  the masking sequence exactly (zero exit, empty stdout, empty list).
  Now the rm's stdout is the daemon's per-removal acknowledgment —
  the CLI prints each argument only after a successful remove
  response — and a requested full ID missing from it refuses before
  the residue verdict is evaluated. The single post-rm read and its
  read-error, truncated-line, and residue refusals are unchanged; the
  sequence stays ps → rm → ps in every zero-exit case.
- **The gate's P2, folded in:** the refusal messages no longer promise
  that a re-run completes the removal. With a worker-only residue the
  control plane is already gone, kind still lists the cluster by its
  worker label, and the next run's ownership proof cannot find the
  control plane — so the re-run refuses toward `--recover` instead of
  completing. The re-run and daemon-inspection guidance (in that
  order) stays; the promise is gone from the residue refusal, the
  kind comments, PLAN §3.4, and troubleshooting item 3.
- **Docs:** the provider contract (`provider/provider.go` Delete),
  the kind `Delete`/`deleteVerified` comments, PLAN §3.4, and
  troubleshooting.md item 3 — which now names both post-rm refusal
  shapes — state the rule: zero exit is acceptance, not completion;
  the rm's stdout must acknowledge every removed ID, and one fresh
  selection must report none of them.

### Why
The twenty-first pass gated the post-rm answer for the daemon that
ran the rm; the review showed the rm and the confirmation selection
can still agree on the wrong daemon. The rm's stdout is the one
answer that cannot come from a daemon that did not do the removal.

### How
- The acknowledgment is per ID: a stdout that names the worker but
  not the control plane refuses naming the control plane — one
  acknowledgment is not every acknowledgment.
- A line that equals no requested full ID (garbage, a truncated
  echo) acknowledges nothing, so the missing-ID refusal covers it
  without a separate shape check on the rm's output.
- The refusal is a plain error, never `provider.ErrTargetReplaced`,
  flowing through kindocp's existing non-ErrTargetReplaced branch
  (`return deleted, err`), keeping the tree — no kindocp, CLI, or
  fake change.
- Unchanged, as scoped: the rm's non-zero path, the
  `--recover`/name-only path, the genuinely-gone cleanup, and every
  pre-rm refusal.

### Decisions & trade-offs
- The confirmation read still runs when acknowledgments are missing
  (the sequence is always ps → rm → ps): the regression pins that an
  empty confirmation list cannot stand in for the confirmation —
  exactly the composition that masked the finding.
- Fail-closed on the vanish-mid-run shape: a container removed
  out-of-band between the selection and the rm leaves its ID
  unacknowledged (NotFound is suppressed under `-f`), so the
  deletion refuses even though the fresh selection lists nothing.
  The re-run heals: with every node container gone, the next run
  starts with no candidates and the genuinely-gone cleanup erases
  the records.
- The refusal still does not name `--recover` (carried from the
  twenty-first pass): the target is proven, and a re-run either
  completes the cleanup or refuses with the proof refusal, which
  names `--recover` itself.

### Testing / verification (observed)
- Docker 28.1.1 behavior verified live before the fix: a real
  `docker rm -f -v <full-id>` echoes the ID on stdout (exit 0);
  `docker rm -f -v <unknown IDs>` exits 0 with EMPTY stdout (the
  "No such container" error rides stderr, which `exec.Output()`
  discards on success); a mixed argv acks only the containers that
  existed.
- `TestDeleteWithAVerifiedTarget` 11 RUN / 0 FAIL: the happy path
  and the residue, truncated-confirmation, and failing-read
  subtests now run over an rm that acknowledges both IDs like the
  real CLI; the new subtests pin the finding's exact shape (zero
  exit, no acknowledgments, empty confirmation list → the plain
  refusal, `ErrTargetReplaced` absent, remedy ordered re-run →
  `docker ps -a`, calls exactly ps/rm/ps) and the per-ID semantics
  (a partial acknowledgment refuses naming the unacknowledged
  control plane).
- Discrimination both ways, recorded: with the acknowledgment block
  temporarily reverted (file snapshotted, restored
  byte-identical), exactly the two new subtests fail in the
  finding's shape ("verified Delete over an unacknowledged removal
  = nil, want the refusal"; "… a partially acknowledged removal =
  <nil>, want the plain refusal"); the residue and happy-path
  subtests still pass there, pinning the other gates. Restored,
  all pass.
- Gates (observed): `go test -count=1 ./...` 45 packages ok, 0
  FAIL; `-race` clean on internal/provider/kind and kindocp; `make
  lint` 0 issues; `go vet` and `go vet -tags integration` clean;
  gofmt clean. One transient: the untracked scratch/exporter_probe
  test failed once in the first full run (its control arm's docker
  inspect raced the daemon under 45-package load); it passed twice
  alone and in a second full run, and it touches only the exporter
  boundary this round never edits.
- Live daemon, staggered (0 containers before and after,
  DOCKER_HOST pinned to the Desktop socket per §5.1):
  `TestCreateDeleteLifecycleMinimal` PASS 63.62 s — two verified
  deletes against the real daemon ran selection → rm → confirming
  selection with the rm echoing every requested ID, tree cleared;
  `TestDeleteOutOfBandRemovalCleansRecords` PASS 27.23 s — the
  genuinely-gone cleanup still erases the tree.

### Follow-ups
- The untracked `scratch/exporter_probe_test.go` remains untracked
  and runs Docker in a plain `go test ./...` with no build tag; its
  one observed flake under full-suite load is another reason it
  must sit behind the integration tag if a future round commits it
  (carried from the last passes).
- The local-main/origin-main divergence flagged by earlier gates is
  unchanged and still needs an owner outside this round.

## 2026-12-16 — delete ownership: the unconfirmed removal refuses (review P1, twenty-first pass)

**Status:** Landed  **Commits:** eb0a833, 5d0ef89 (round run_00mxq8onzk_bc4b7aee323b — the continuation of the P1 delete-ownership round run_00mxpslp24, which ended one cycle short of convergence on its step budget; main fix-forward; closes the reviewer's ninth and final feedback)

### What
- **`internal/provider/kind`: a verified removal reports the cluster
  deleted only on a confirming read.** `deleteVerified` ran
  `docker rm -f -v <ids>` and returned nil on a zero exit. A zero exit
  is the daemon accepting the removal, not completing it — the
  containers can still be listed (a removal in progress, a wedged
  force-removal). nil let `kindocp.Delete` count the cluster deleted
  and `removal.Remove()` erase the state tree, while the verified
  cluster's containers lived on the daemon with no local records.
  After the rm, exactly one fresh selection of the same labels
  (`nodeContainerIDs`: labeled `docker ps -a --no-trunc`) runs, and
  the deletion reports success only when none of the removed IDs
  appears in it. A surviving ID refuses with a plain error naming the
  cluster, the surviving IDs, and the remedy in order: re-run delete
  first, inspect the daemon (`docker ps -a`) second. No second rm
  runs.
- **Fail-closed on the confirmation itself:** a selection that errors
  surfaces that error, never nil; a line that is not a full container
  ID refuses (a prefix can be one of the removed containers, so
  absence cannot be proven) — the same `isFullContainerID` discipline
  as the pre-rm selection.
- **Docs:** the provider contract (`provider/provider.go` Delete), the
  kind `Delete`/`deleteVerified` comments, PLAN §3.4, and
  troubleshooting.md's delete-refusal list (item 3, the idempotent
  resumption) state the rule: zero exit is acceptance, not
  completion; verified deletion reports only on a fresh selection
  confirming the removed IDs gone.

### Why
The reviewer's ninth and final feedback: verified removal trusted a
zero exit status even when Docker confirms no removal. This was the
last open hole in the handoff — the empty-selection refusal (twentieth
pass) guarded the pre-rm answer, and this guards the post-rm one. The
shape it closes: the run proved the cluster, the daemon accepted the
rm, the containers stayed, and the caller erased its records anyway.

### How
- The confirmation reuses `nodeContainerIDs` unchanged — the same
  labeled, context-resolving `docker ps -a --no-trunc` — so it sees
  what the pre-rm selection saw, on whatever context the CLI resolves
  then.
- The refusal is a plain error, never `provider.ErrTargetReplaced`:
  the verified target still matches, so the replaced-target remedies
  (context switch, re-prove, `--recover`) do not apply. It flows
  through `kindocp.Delete`'s existing non-ErrTargetReplaced branch
  unchanged (kindocp.go's `return deleted, err`), keeping the tree and
  surfacing the provider message — no client, CLI, or fake change.
- Unchanged, as scoped: the rm's non-zero path keeps its error; the
  `--recover`/name-only path gains no confirmation; the
  genuinely-gone cleanup (a run that starts with no candidates, which
  never reaches a handoff) is untouched.

### Decisions & trade-offs
- One confirmation read, no bounded retry or wait: a removal that
  needs another beat completes on the re-run the refusal prescribes;
  one that never completes is exactly the shape that must refuse. The
  live happy-path test could refuse on a daemon slower than one read
  — fail-closed by design, one re-run completes — flagged at scoping
  for the gates; it did not flake here (observed below).
- The refusal does not name `--recover`: the target is proven and a
  plain re-run completes the removal, while `--recover` waives the
  proof and cannot complete a wedged rm either; a removal that
  survives a re-run is a daemon problem, which the `docker ps -a`
  inspection addresses.
- Rollout: the new refusal can appear where the twentieth pass
  reported success — only when Docker genuinely did not complete the
  removal, the shape that previously erased records for a live
  cluster.

### Testing / verification (observed)
- Discrimination both ways, recorded: with the confirmation block
  temporarily reverted, the new subtest fails in the finding's exact
  shape ("verified Delete over an unconfirmed removal = nil, want the
  refusal"), the truncated-confirmation and failing-read subtests
  fail (both nil), and the happy-path subtest fails its 3-call pin
  (ps, rm — no confirming ps); with the fix restored, all pass.
- `TestDeleteWithAVerifiedTarget` 9 RUN / 0 FAIL: the happy path now
  pins the exact sequence ps → `rm -f -v <ids>` → ps (empty), still
  with no container names in argv; the new subtests pin the
  residue refusal (calls exactly ps/rm/ps, message per the
  criteria, `ErrTargetReplaced` absent, re-run ordered before
  `docker ps -a`), the truncated-confirmation-line refusal, and the
  failing-read refusal; the empty-selection, replacement, and
  truncated-ID refusals still refuse before any rm.
- Gates (observed): `go test -count=1 ./...` 45 packages ok, 0 FAIL
  (the untracked scratch probe included); `-race` clean on
  internal/provider/kind and kindocp; `make lint` 0 issues (one
  staticcheck S1003 in a new test fixed: `strings.Contains` over
  `strings.Index < 0`); `go vet` and `go vet -tags integration`
  clean; gofmt clean.
- Live daemon, staggered (0 containers before and after, DOCKER_HOST
  pinned to the Desktop socket per §5.1): `TestCreateDeleteLifecycleMinimal`
  PASS 66.91 s — the verified handoff ran proof → selection → rm →
  confirming selection → tree cleared against a real cluster;
  `TestDeleteOutOfBandRemovalCleansRecords` PASS 27.67 s — the
  genuinely-gone cleanup still erases the tree. The daemon preflight
  warned (Docker store 69 GB reclaimable, advisory only) and carried
  past it as designed.

### Follow-ups
- The verify gate's `scratch/exporter_probe_test.go` remains untracked
  and runs Docker in a plain `go test ./...` with no build tag; if a
  future round commits it, its Docker arm must sit behind the
  integration tag (carried over from the last four passes).
- The local-main/origin/main divergence flagged by earlier gates is
  unchanged and still needs an owner outside this round.

## 2026-12-16 — delete ownership: an empty handoff selection refuses (review P1 + P3, twentieth pass)

**Status:** Landed  **Commits:** 6565d4d, c6d9288 (round run_00mxpslp24_d0d0d0604c12's third review-gate fix pass, main fix-forward; closes the P1 and the P3 the review found against cecddc1)

### What
- **`internal/provider/kind`: a verified removal refuses on an empty
  node selection.** `deleteVerified` returned success when the
  selection reported no containers, before it checked the verified
  container — and every docker CLI call resolves the active context on
  its own, so a context switched to an empty daemon between the proof
  and the removal turned that success into "the cluster is gone":
  `Client.Delete` reported the cluster removed and erased the state
  tree while the verified cluster still answered on the original
  daemon. The empty-selection success branch is deleted; the existing
  missing-target refusal now covers both empty and nonmatching
  selections, names the context-change possibility, and tells the
  operator to select the intended `DOCKER_HOST` or docker context and
  re-run. The refusal wraps `ErrTargetReplaced`, as the provider
  contract already required ("unless the verified container is among
  them" — an empty selection never contains it).
- **`kindocp`: the handoff refusal names the context change.** The
  `ErrTargetReplaced` mapping at the handoff now says the verified
  container "is not among the containers the removal selected" and
  offers all three remedies in order: select the intended context and
  re-run, re-run delete to re-prove what remains, or `--recover`.
- **Docs:** PLAN §3.4 states the empty-selection refusal (the
  genuinely-gone cleanup is the run that starts with no candidates,
  which never reaches a handoff); PLAN §3.4's enumeration-basis
  sentence now says kubeconfig-file presence (the P3 — it still
  carried 2b39c2e's record-file wording after the nineteenth pass
  moved the enumeration to `KubeconfigNames`); troubleshooting.md's
  wrong-context list gains the new refusal shape.

### Why
The P1 the review's third pass found: the verified handoff is the last
guard between the proof and the tree erasure, and its empty-selection
branch reported a verified cluster as removed on the strength of an
answer that proved nothing — the selection that found nothing ran on
whatever context the docker CLI resolved at that moment, not
necessarily the one the proof verified against. Must-1's bar — the
wrong context leaves both the cluster and the local records intact —
was open on exactly that shape.

### How
- The refusal branch in `deleteVerified` is unchanged in kind; only
  the `len(ids) == 0` early success before it is removed, so the
  `slices.Contains` gate sees the empty slice and refuses. No new
  probe, configuration, or provider method.
- The genuinely-gone shapes are untouched: a run that starts with no
  candidates never reaches a handoff (its cleanup is the
  empty-candidate probe's business), and `--recover` still deletes
  name-only with no verified target, so an absent cluster remains its
  idempotent no-op.
- The kindocp fake provisioner now models the contract the smoke and
  CLI fakes already modeled: a verified handoff over a cluster the
  selection cannot find refuses, instead of succeeding as "the no-op a
  missing cluster is".

### Decisions & trade-offs
- One refusal message for both empty and nonmatching selections: the
  client cannot tell a context switch from a mid-run replacement (both
  arrive as `ErrTargetReplaced` with the provider's text replaced), so
  the message names the possibilities and orders the remedies — the
  intended-context re-run first, `--recover` last, matching the
  standing warning that `--recover` erases records while the cluster
  may live elsewhere.
- A genuinely-removed-mid-run candidate now refuses where it used to
  no-op: the tree stays for one re-run, which finds no candidates and
  cleans up. One extra command over erasing on an unproven answer.
- The provider contract doc spells the empty-selection refusal out
  instead of leaving it to "unless the verified container is among
  them" — the deleted branch was that ambiguity read as a no-op.

### Testing / verification (observed)
- Discrimination both ways: with the empty-selection success branch
  restored, the rewritten provider subtest fails ("verified Delete
  over an empty selection = nil, want the ErrTargetReplaced refusal")
  and the new client regression fails in the finding's exact shape
  (`Delete with an empty handoff selection = ([p-1], <nil>), want the
  handoff refusal` — the cluster reported removed, the tree erased);
  with the fix both pass, asserting nothing was removed, no `rm` ran,
  and the tree and record survive.
- The client regression lands the context switch at the
  `proofClientset` seam — after the proof's identity reads, before the
  handoff — because no in-process event can move the daemon between
  the two; the mutation models the external switch, and the fake's
  refusal proves the run never treats the empty answer as a verdict.
- New and updated pins, all green: `TestDeleteWithAVerifiedTarget`
  6 RUN / 0 FAIL ("an empty selection after verification refuses and
  removes nothing" replaces the no-op subtest; the replacement,
  truncated-ID, and cancelled-context refusals unchanged);
  `TestDeleteProvesOwnership` 45 RUN / 0 FAIL ("an empty handoff after
  the proof keeps the tree" joins; the mid-run swap subtest pins the
  new refusal wording).
- Gates (observed): `go test -count=1 ./...` 45 packages ok, 0 FAIL
  (the untracked scratch probe included; its one transient failure on a
  first pass was daemon contention, green on re-run); `-race` clean on
  kindocp, internal/state, internal/provider/kind; `make lint` 0
  issues; `go vet` and `go vet -tags integration` clean; gofmt clean.
- Live daemon, staggered (0 containers before and after, DOCKER_HOST
  pinned per §5.1, the parallel recipe round not holding the daemon):
  `TestCreateDeleteLifecycleMinimal` PASS 65.3 s — the verified
  handoff ran through the changed selection gate against a real
  cluster (proof → selection carries the verified container → rm →
  tree cleared); `TestDeleteOutOfBandRemovalCleansRecords` PASS
  24.2 s — the genuinely-gone cleanup still erases the tree with
  nothing live and nothing answering.
- The empty-selection refusal itself stays fake-tested: no second
  daemon exists in this environment.

### Follow-ups
- The local-main/origin/main divergence flagged by earlier gates is
  unchanged and still needs an owner outside this round.
- The verify gate's `scratch/exporter_probe_test.go` remains untracked
  and runs Docker in a plain `go test ./...` with no build tag; if a
  future round commits it, its Docker arm must sit behind the
  integration tag (carried over from the last three passes).

## 2026-12-16 — delete ownership: the record-less cache joins the empty-daemon probe (review P1 + simplicity, nineteenth pass)

**Status:** Landed  **Commits:** b20f37a, 8e12d3f (round run_00mxpslp24_d0d0d0604c12's second review-gate fix pass, main fix-forward; closes the P1 and the simplicity gate the review found against 750c0d1)

### What
- **`kindocp` + `internal/state`: the empty-daemon probe sees a
  record-less cache.** The fresh path publishes its export before the
  record write, so an interrupted or failed first create can leave an
  answering cache with no record naming it. The probe enumerated
  records (`Removal.RecordNames`), skipped that directory, and the
  cleanup erased the only local export of a cluster that still
  answered. The enumeration is now `Removal.KubeconfigNames` — every
  cluster directory that holds a kubeconfig file, recorded or not —
  and an answer refuses the cleanup with the wrong-context remedy.
- **`kindocp`: the fresh path publishes its staged bytes once.** The
  identity-checked publish after the record bind ran on both paths,
  but on the fresh path it re-installed the exact bytes the state
  write had already published — the checks in between only read the
  staged file. The publish now runs on the reuse path only.

### Why
The cleanup's invariant is that the tree is erased as "genuinely gone"
only when nothing in it still reaches a live cluster. Enumerating
records made that invariant depend on the record write having landed,
but the publish deliberately lands first (the eighteenth pass) — the
order that keeps a failed publish from arming the cleanup is the same
order that can leave an answering cache record-less. The probe had to
read what the cleanup erases: caches, not records. The second fresh
publish was a leftover of that same ordering work — one write and one
failure point that never changed which bytes the cache held.

### How
- `KubeconfigNames` keeps `RecordNames`' pinning and per-directory
  walk and changes only the enumeration basis: kubeconfig-file
  presence decides. The record keeps its tamper check — present means
  it must pass the private-file policy, else the enumeration refuses —
  and is still never decoded, so a damaged record does not strand a
  genuinely-gone tree. A directory with no kubeconfig is skipped: a
  record whose kubeconfig is absent stays dead by absence.
- The guard is `refuseWhenCachedClustersLive`; its refusal names "the
  kubeconfig cached for %s" and closes with "nothing was deleted and
  the state tree is intact", because the refusal preserves caches, not
  just records. Five delete-side test assertions follow the new
  wording; the create-side guard's messages are unchanged.

### Decisions & trade-offs
- Enumeration by kubeconfig presence, not by `CheckPrivateFile`: an
  unsafe (shared or symlinked) kubeconfig stays dead to the probe —
  the standing behavior for recorded clusters — instead of becoming an
  enumeration refusal, so the genuinely-gone cleanup keeps working
  over unsafe caches. The record keeps its tamper refusal; the
  kubeconfig does not gain one at the probe.
- The refusal stays a plain error, not ErrUnproven: `--recover` still
  erases the tree — an answering cache included — without removing any
  cluster, so the wrong-context remedy remains the only real fix and
  the recovery contract is unchanged.
- The mid-write interruption shapes, restated against the landed order:
  a failed record write on a first create leaves the live cache
  record-less (now refused by the probe); on a re-create it leaves the
  previous record beside the new live cache, and the record's probe
  reads that new cache (refused); a failed publish leaves the previous
  dead cache, or none — the genuinely-gone shape a plain delete keeps
  cleaning up. Both doc claims that said otherwise are corrected
  (PLAN §3.4, §3.5 step 3).

### Testing / verification (observed)
- Discrimination: the new regression was written against pre-fix HEAD
  and failed in the finding's shape — plain `Delete` over the
  answering record-less cache succeeded and erased the tree; with the
  fix it refuses (a plain error, not ErrUnproven) and keeps the cache
  bytes and the tree.
- New pins, all green: `TestDeleteProvesOwnership` grows to 45 RUN /
  0 FAIL — "wrong context: an empty daemon with a live record-less
  cache keeps the tree" (the P1 regression, seeded through the same
  publish the interrupted create used), "a record-less dead cache
  still cleans up" (genuinely-gone retained through the new
  enumeration), "recover still erases a live record-less cache's tree"
  (the `--recover` contract retained).
- `TestRemovalRecordNames` is reworked as `TestRemovalKubeconfigNames`
  (6 RUN / 0 FAIL): the record-less cache enumerates, the record-only
  directory is skipped, the damaged record still enumerates while
  `Record` refuses it, the shared record still refuses the enumeration
  with its 0600 remedy, and the pinning refusals (replacement, vanished
  root, restored root, recreated root, post-Remove read) are unchanged.
- Retained green: `go test -count=1 ./...` 45 packages ok, 0 FAIL (the
  44 committed plus the verify gate's untracked scratch probe);
  `-race` clean on internal/kube, kindocp, internal/state; `make lint`
  0 issues; `go vet` and `go vet -tags integration` clean; gofmt
  clean. The create-side families that pin the publish order pass
  unchanged: `TestUnprovenCandidatesNeverTouchTheRecordedCache` 12 RUN,
  `TestCreateReadinessFailureKeepsAProbeableCache` 5 RUN,
  `TestCreateFreshAfterInventoryChangeRequiresACacheVerdict` 6 RUN,
  `TestCreatePublishFailureKeepsThePreviousRecord` — 0 FAIL across the
  set.
- Live daemon, staggered (0 containers before and after; DOCKER_HOST
  pinned per §5.1): `TestCreateDeleteLifecycleMinimal` PASS 59.7 s,
  `TestDeleteOutOfBandRemovalCleansRecords` PASS 25.1 s,
  `TestSameNameReplacementRejected` PASS 52.6 s — the single fresh-path
  publish and the cache-based probe both run through the real create
  and delete.

### Docs
- PLAN §3.4: the empty-daemon guard paragraph now states the
  cache-based probe (recorded or not, the interrupted-first-create
  provenance included) and the writers' presumption is reworded to
  every cache naming its exported cluster's endpoint; the
  failure-shape claim is corrected (a failed publish leaves the
  genuinely-gone shape; a failed record write is refused because the
  probe reads caches). §3.5 step 3 carries the same correction; step 5
  scopes the identity-checked publish to the reuse path.
  troubleshooting.md's two delete passages follow the cache wording.

### Follow-ups
- The local-main/origin-main divergence flagged by earlier gates is
  unchanged (local main now 43 commits ahead of origin/main d3e8250,
  overlapping the worklog via the parallel recipe round) and still
  needs an owner outside this round.
- The verify gate's `scratch/exporter_probe_test.go` remains untracked
  and runs Docker in a plain `go test ./...` with no build tag; if a
  future round commits it, its Docker arm must sit behind the
  integration tag (carried over from the last two passes).

## 2026-12-16 — delete ownership: the publish before the record, the boundary's silence (review P1 × 2 + simplicity, eighteenth pass)

**Status:** Landed  **Commits:** bbc6f72, fd26f3a (round run_00mxpslp24_d0d0d0604c12's review-gate fix pass, main fix-forward; closes the two P1s and the simplicity gate the review found against 9b0935c)

### What
- **`kindocp`: a failed cache publish no longer leaves the new pending
  record beside the old cache.** The fresh path wrote its pending
  record before publishing the cache, and a failed publish left the
  previous cache in place — so the new record sat beside a dead
  leftover kubeconfig, and a later plain delete from an empty daemon
  read the pair as genuinely gone and erased the tree while the
  cluster this run provisioned still answered. The publish now runs
  before the record write: a failed publish leaves the record and the
  cache exactly as they were, and a failed record write leaves the
  previous record beside this run's own live export — a cache that
  answers, so both failure shapes refuse a later plain delete on any
  daemon instead of arming the empty-daemon cleanup.
- **`internal/provider/kind`: the exporter's upstream detail reaches
  no channel.** The seventeenth pass kept the upstream error text out
  of the returned error but logged it for the operator — and the CLI
  wires the provider's log to the same stderr its refusals print to,
  so the text surfaced there verbatim anyway. The failure path now
  logs nothing: the returned error keeps the cluster name and the
  inspection remedy, and the upstream detail is dropped at the
  boundary entirely.

### How
- The publish is unconditional on the fresh path, because every path
  there holds the same dead-cache verdict: the guard's, or the one the
  fresh path requires when the daemon's cluster set changed between
  the guard's list and the provider's own existence check — an
  answering cache refused the create at one of those probes, so only a
  dead or absent cache is ever displaced. The `os.Stat` conditional
  that gated the publish could never suppress it (the same verdict
  always held) and is gone with the review's simplicity finding.
- The two probe helpers (`refuseWhenCachedClusterLive`'s probe half
  and `requireFreshCacheVerdict`) collapse into one shared probe,
  `requireCacheDead`, behind a single guard bit (`staleCache` — true
  exactly when the guard probed and read the cache dead; false means
  the daemon listed the name and the fresh path must require the
  verdict itself). The refusal wording keeps its two variants: nothing
  was created (before provisioning), or nothing was written and the
  unrecorded cluster the provider provisioned is named with its
  kind-CLI remedy (after). The record read the guard performed ahead
  of its daemon list now lives inside the probe, so it runs only when
  a probe runs; a daemon that lists the name still gets the record
  from the reuse check it already read.

### Decisions & trade-offs
- Publish-first is chosen over record-first by the failure shapes, not
  by cost: a failed record write leaves an unpaired export — a
  record-less leftover cache, the shape the sixteenth pass's guard
  already covers — where record-first left the erasing pair. Both
  orders write the record before anything slow runs; the honest-marker
  property is unchanged.
- The upstream detail is not demoted to a quieter log level: no level
  the CLI could hand this provider keeps the text out of stderr, so
  the boundary keeps none of it. The operator's remedy is inspecting
  the control-plane container, as the diagnostic says.
- The probe still runs exactly once per fresh create (the guard's, or
  the required one when the guard has no verdict); the reuse path
  still never probes — unchanged from the standing design.

### Testing / verification (observed)
- New pin: `TestCreatePublishFailureKeepsThePreviousRecord` — the
  genuinely-gone re-create (complete record, dead cache, empty
  daemon) whose staged export carries a shared mode, so the publish
  gate refuses it before any write: the previous record stays
  complete and bound, the dead cache keeps its bytes, the tree
  survives.
- `TestExportKubeconfigFailureIsAFixedDiagnostic` now captures the
  real upstream failure through the same seam the wrapper calls (a
  harmless missing-cluster error) and asserts it reaches neither the
  log (empty — the handler has the CLI's own shape) nor the returned
  error (still exactly the fixed diagnostic); the export path stays
  unwritten.
- Discrimination (observed): with 9b0935c's `kindocp.go` swapped in,
  the publish-failure pin fails in the finding's shape — the record is
  the new pending one (`Status:pending`, unbound), the cache
  unchanged; with 9b0935c's `kind.go` swapped in, the export pin fails
  both ways — the log carries the upstream Warn text verbatim on the
  CLI-shaped handler, and the returned error still says "see the log
  above". With the fix both pass; the whole
  `TestCreateFreshAfterInventoryChangeRequiresACacheVerdict` family
  (5 subtests) passes unchanged.
- Retained green: `go test -count=1 ./...` 45 packages ok (the 44
  committed plus the verify gate's untracked scratch probe), zero
  FAIL; `-race` clean on internal/kube, kindocp, internal/state; `make
  lint` 0 issues; `go vet` and `go vet -tags integration` clean;
  gofmt clean; `TestDeleteProvesOwnership` 42 RUN / 0 FAIL; the cache
  family 11 and the readiness family 4 subtests pass; the probe suite
  11 subtests pass; no provider List call added.
- Live daemon, staggered (0 containers before and after;
  DOCKER_HOST pinned per §5.1): `TestCreateDeleteLifecycleMinimal`
  PASS 60.4 s, `TestDeleteOutOfBandRemovalCleansRecords` PASS 24.8 s,
  `TestSameNameReplacementRejected` PASS 51.7 s — the fresh path's
  reordered write runs through the real create and the export
  boundary's silence holds against kind's real exporter.

### Docs
- PLAN §3.4's restricted-reader paragraph records the boundary's
  silence (log included) and the cache-writer paragraph the
  publish-before-record order with both failure shapes; §3.5 steps 2–3
  record the unconditional verdict-backed publish (this entry's docs
  commit); the roadmap box stays checked (PLAN §7).

### Follow-ups
- Remaining unchecked in PLAN §7: should-10 (stackrox test
  portability), should-6 (README recipe). The split-daemon inventory
  limitation stays out of scope (PLAN §3.4).

## 2026-12-16 — delete ownership: the two-read window closed at the fresh-path state write (security P1 + P2, seventeenth pass)

**Status:** Landed  **Commits:** d2a0787, 811e4bc (round run_00mxpslp24_d0d0d0604c12's security-gate pass, main fix-forward; closes the P1 and P2 the round's security gate found against 3bfafad)

### What
- **`kindocp`: a fresh create the guard never probed requires the cache
  verdict before its first state write.** The guard's daemon list and
  the provider's own existence check inside `Create` are two reads of
  the same daemon. When the cluster set changes between them the
  provider reports a fresh create although the guard's list carried the
  name — and the guard had probed nothing (a daemon that lists the name
  keeps the reuse path's checks). The fresh path then wrote its pending
  record and displaced the cache with no verdict at all: a readiness
  failure left the new record paired with an old, unanswered kubeconfig
  (the plain delete from an empty daemon then read the pair as
  genuinely gone and erased the tree while the new cluster answered),
  and a successful run replaced a cache it had never probed at the
  identity-checked publish. `createCluster` now requires the verdict
  (`requireFreshCacheVerdict`) after provisioning and before any state
  write: an answer refuses with the record and cache exactly as they
  were, naming the unrecorded cluster the provider provisioned (the
  disposition is only knowable after `Create`) and its remedy; a dead
  or absent cache carries the guard's `staleCache` verdict into the
  pre-readiness publish, so the pending record is still paired with
  this run's own export. The reverse conflict — the guard probed, the
  provider reuses — was already owned by `checkReuseCompatible`'s
  identity checks; the guard's doc comment had claimed the window was
  covered, and now the claim holds.
- **`internal/provider/kind`: the kubeconfig export boundary returns a
  fixed diagnostic.** kind's exporter parses the node's admin.conf with
  a YAML v3 parser whose diagnostics quote the input — credential
  material the delete proof's restricted reader refuses once loaded,
  but a forwarded error surfaced it before any reader ran (the delete
  refusal prints the error verbatim). `ExportKubeconfig` now returns a
  fixed, bounded message carrying the cluster name and the operator's
  next step; the upstream detail goes to the operator's log alone (the
  same channel that already carries kind's own progress output). Every
  caller — create's reconcile re-export, the delete proof, the
  kubeconfig command — crosses the same boundary.

### How
- `refuseWhenCachedClusterLive` returns whether a probe ran
  (`cacheProbed`) beside its `staleCache` verdict; `createCluster` runs
  `requireFreshCacheVerdict` when the provider reports a fresh create
  without one, and its dead-or-absent outcome sets the same
  `staleCache` the guard would have returned. The record read inside
  the helper only picks the refusal's wording (each shape names what it
  preserves), and a caller-left probe is a refusal, never a verdict of
  death.
- The fake provisioner gained two seams: `createFreshNames` (List
  reports the cluster while Create takes the fresh path — the changed
  inventory) and `createHook` (canceling the run after the guard's
  list, before the verdict).

### Decisions & trade-offs
- The refusal is post-provisioning by necessity: the disposition is
  only knowable after `Create` returns, so the operator is left with an
  unrecorded cluster the message names. Removing it is kind's own CLI
  under the same context; `delete --recover` is not that remedy,
  because it erases the records the refusal just preserved.
- The verdict probe runs only when the guard has none (the daemon
  listed the name); every normal fresh create still probes exactly
  once at the guard, and the reuse path still never probes — unchanged
  from the standing design.
- The changed-inventory shapes stay fake-tested (no second daemon or
  mid-run inventory change exists in this environment) while their
  primitives — the guard's probe, the pre-readiness publish, the
  wrong-context delete refusal — run live through the three
  integration tests.

### Testing / verification (observed)
- New pins: `TestCreateFreshAfterInventoryChangeRequiresACacheVerdict`
  (5 subtests) — an answering cache refuses before any state write
  (record and cache intact, the provisioned cluster named, plain
  error); the record-less arm keeps its bytes and writes no record; a
  dead cache carries the verdict through a readiness failure (the
  pending record paired with this run's export at 0600, the
  wrong-context plain delete refusing, cluster and tree intact) and
  through a successful create (bound record, this run's export); a
  caller left before the verdict is an interruption refusal with
  nothing written. `TestExportKubeconfigFailureIsAFixedDiagnostic`
  drives kind's real exporter against a cluster that does not exist
  through the real docker CLI: the returned error equals the fixed
  diagnostic exactly, the log carries the upstream detail, and the
  export path stays unwritten.
- Discrimination (observed): with 3bfafad's `kindocp.go` swapped in,
  exactly the four verdict subtests fail in the finding's shapes — the
  answering-cache creates succeeded (`<nil>` error: the pending record
  written and the answering cache displaced with no verdict), the
  dead-cache shape kept the dead leftover bytes and the wrong-context
  delete erased the tree while the new cluster answered, and the
  canceled run wrote its pending record and failed later at readiness.
  The successful-create subtest passes both ways (the final publish's
  retained behavior); with the fix, all 5 pass.
- The review gate's P2 test nit closed in passing: the cache-mode
  assertions split their stat error from the mode check (the Errorf
  arguments dereferenced a nil FileInfo when the stat failed).
- Retained green: `go test -count=1 ./...` all 44 packages ok, zero
  FAIL; `-race` clean on internal/kube, kindocp, internal/state; `make
  lint` 0 issues; `go vet` and `go vet -tags integration` clean;
  gofmt clean; `TestDeleteProvesOwnership` 42 RUN / 0 FAIL; the cache
  family 11 and the readiness family 4 subtests pass; the probe suite
  11 subtests pass.

- Live daemon: staggered, not run this pass — the parallel recipe
  round held the daemon throughout (three `kindocp-it-…` containers,
  pinned DOCKER_HOST per §5.1, polled for ~45 minutes, never 0
  containers; a concurrent run would break that round's own
  before/after daemon checks). The re-proof is deferred to the verify
  gate, which re-checks and staggers per its standing discipline. What
  the deferral costs is bounded: the new verdict branch is unreachable
  in those tests even on a free daemon (they cannot change the
  inventory between the guard's list and the provider's existence
  check), so the three integration tests remain a no-regression check
  of paths this pass did not touch; the export boundary's changed
  branch ran against the real docker CLI and kind's real exporter in
  `TestExportKubeconfigFailureIsAFixedDiagnostic`; and the sixteenth
  pass's live results below still cover the unchanged paths, one code
  commit below this pass's.

### Docs
- PLAN §3.4's restricted-reader paragraph records the export boundary's
  fixed diagnostic; the cache-writer paragraph and §3.5 steps 1–3
  record the two-read window and the required verdict (this entry's
  docs commit); the roadmap box stays checked (PLAN.md §7).

### Follow-ups
- Remaining unchecked in PLAN §7: should-10 (stackrox test
  portability), should-6 (README recipe). The split-daemon inventory
  limitation stays out of scope (PLAN §3.4).

Findings from the 2026-12-15 production-readiness review
(~/ai/current-work/kind-ocp-review-2026-12-15.md on the author's
machine; kind-ocp-review.md on the review-findings branch), addressed
one gated increment per roadmap item (docs/PLAN.md §7).

## 2026-12-16 — the paste clears the install-base override; the hint prints a shell expression (should-6 security fixes, round 5)

**Status:** Landed  **Commits:** this change (round run_00mxpgwjl2_1d49fd1ff779, branch recipe-round)

### What
- The paste's unset now covers `KIND_OCP_INSTALL_BASE` too. That
  override names the origin of both the executable and its
  checksum, so with it inherited the checksum cannot establish
  GitHub provenance — and the paste immediately runs what the
  pipe installs. The prose around the block names the five
  overrides the paste clears (the four CLI scope variables and
  the install base) instead of claiming a generic `KIND_OCP_*`
  sweep, and states why the install base is on the list.
- The wrong-answer hint no longer splices the expanded install
  path into shell source. It prints the literal quoted expression
  `"$HOME/.local/bin/kind-ocp"` with printf — the format string is
  single-quoted, so nothing in it expands — and a repaste
  re-expands `$HOME` in the reader's shell. That holds where the
  printed path and the repasting shell's `$HOME` differ, the shape
  the review's `$`-in-path probe broke.
- The installer shim the harness serves fails the paste when an
  inherited `KIND_OCP_INSTALL_BASE` reaches it, the box's hostile
  environment exports one (`http://127.0.0.1:9/releases`) so the
  assertion has something to catch, and the outer probe checks the
  outer shell still carries it after the pastes (exit 98). The
  hint assertion demands the literal expression and fails on the
  expanded path. install.sh, its fixture support, the pinned CI
  block, and install_test.go are unchanged.

### Why
Round-5 security review: the Medium — the paste promised to clear
inherited `KIND_OCP_*` exports but left `KIND_OCP_INSTALL_BASE`
set, and that override controls the origin of both the executable
and its checksum, so the checksum could not establish GitHub
provenance for a binary the paste then ran. The Low (also the
review's P2) — the cleanup hint embedded the expanded install
path in double quotes, which a repaste reinterprets.

### How
- `unset` on a variable the shell does not carry is not an error
  under `set -u` in either shell (only expansions fail), so the
  fifth name costs nothing when nothing is exported.
- The printf hint carries the two single-quoted literal quote runs
  as format arguments (`"''"` and `"'$prefix'"`), and the prefix
  is the only substitution; the paste generated it from
  /dev/urandom hex, so it cannot carry a quote.
- The shim assertion sits at the point the hazard lives — the
  installer. The refused-fetch leg still passes an unset-dropping
  mutation (curl exits 22 before the installer runs); the eight
  installer-reaching legs fail it.

### Testing / verification
- 10 subtests green (5 legs × bash + zsh), `go test -count=1
  ./...` exit 0, `make lint` 0 issues, gofmt clean; install_test.go
  and install.sh zero-diff against HEAD; the CI install block
  byte-identical (sha-verified) with its pin tests green.
- Test-the-test, each mutation failing for the named reason:
  dropping only `KIND_OCP_INSTALL_BASE` from the unset fails the
  eight installer-reaching legs on `fake installer: saw inherited
  KIND_OCP_INSTALL_BASE`; dropping the whole unset fails the same
  eight legs the same way; reverting the hint to the expanded
  `"$ko"` echo, and to a bare `kind-ocp`, each fail exactly the
  two hint-bearing legs on the literal-expression assertion; the
  `$RANDOM` revert fails the zsh second-paste leg 3/3 under the
  pinned clock, naming the exact shared prefix (the harness edit
  did not disturb it). The README was sha-verified pristine after
  every probe.
- Live (Docker 28.1.1, the real install pipe fetching v0.4.3,
  real kubectl behind a once-AWS shim). Control probe first: the
  raw pipe with `KIND_OCP_INSTALL_BASE=http://127.0.0.1:9/releases`
  exported and no unset fails at release resolution (`install.sh:
  resolving the newest release failed`, exit 1, the installed
  binary untouched) — the inherited override does steer the real
  installer. Then both pastes fed to ONE `zsh -f -i` session with
  the hostile exports — the install base among them — a sentinel
  kind-ocp.yaml in the working directory, and the two leftovers
  (`kind-ocp-1`, `kind-ocp-recipe-1`, both re-verified "all checks
  passed" before and after): each paste's pipe downloaded from
  github.com/guzalv/kind-ocp/releases/download/v0.4.3 despite the
  override. Paste 1 created
  `kind-ocp-recipe-45e993301db9058f5cb54a51-1`, printed AWS,
  exited 1, kept its cluster, and printed the hint with the
  literal `"$HOME/.local/bin/kind-ocp"` expression; paste 2 in the
  same session got a distinct prefix, printed None, verified
  all-PASS plus the cross-cluster SKIP, and deleted only its own
  cluster and state tree. The session survived (OUTER-SURVIVED,
  exit 0) with every export intact, the install base included;
  the sentinel stayed byte-identical and the working directory
  held nothing else. The printed hint's command, pasted verbatim
  into a fresh `zsh -f -i` with the same exports, removed exactly
  the kept cluster and cleared only its state tree. The installed
  binary's sha256 equals the v0.4.3 darwin-arm64 release asset
  before and after. The leftovers were then deleted with
  kind-ocp's own delete; daemon and state root are empty (the
  `kind` docker network lingers with no containers — it predates
  this round).
- The review's `$`-in-path probe was not repeated live: the
  guardrails deny HOME overrides in the shell. The property is
  structural now — the hint's format string is single-quoted, so
  no expansion can enter the printed text, and the test asserts
  the literal expression and fails on the expanded path.
- Environment note: the parallel round's `kindocp-it-*` container
  left the shared daemon mid-round; no command this round names
  that prefix (every create and delete this round issued names
  kind-ocp, kind-ocp-recipe, or a kind-ocp-recipe-<hex> prefix),
  recorded because the daemon is shared. A first hint-repaste
  attempt fed the whole printed line including the `clean up: `
  prose prefix and exited 127; the command portion after it is
  the repasteable part, and that is what was verified.

### Follow-ups
- Unchanged and still orchestrator-owned: the branch-removal of
  .github/workflows/recipe-measure.yaml and the staged copy
  tools/recipe-measure/workflow.yaml before the round's final
  gates (both still sha256 e2c6f56e…, untouched by this round).
- Carried over, unchanged: the round-4 entry's follow-up list.

## 2026-12-16 — the paste parses in a stock interactive zsh (should-6 review fixes, round 4)

**Status:** Landed  **Commits:** this change (round run_00mxpgwjl2_1d49fd1ff779, branch recipe-round)

### What
- The Quick start block carries no comment lines. A stock
  interactive zsh leaves INTERACTIVE_COMMENTS off, so it parsed
  `#` as a word and stopped at the first apostrophe — reproduced
  exactly as the review described (`zsh -f -i` on the round-3
  block: `zsh: unmatched '`, the paste never reached its first
  command). Every note the comments carried moved into the prose
  around the block: the no-comments constraint itself, the
  api-surface profile, the unset/prefix/entropy rationale, and
  the assertion's meaning.
- The zsh legs run the script on a clean interactive zsh's stdin
  (`zsh -f -i`: no rc files, INTERACTIVE_COMMENTS off) — the
  strictest documented paste environment — and both pastes of
  the second-paste leg share that one session. bash keeps `-c`;
  the block has no comments, so bash parses it identically
  either way.
- Simplicity gate: the child shell's TMPDIR is the sandbox
  working directory, so the sentinel assertion catches a leaked
  throwaway config in every leg, even one where no kind-ocp
  command ran; the Go-side config bookkeeping (`traceConfig` and
  the per-step stat loop) is gone. The shims trace step names —
  the stub records `<step> prefix=<prefix>`, the kubectl shim
  records `kubectl` — and hold their argv contracts themselves
  (the kubectl shim fails a paste whose assertion is not the
  recipe's own). The separate wrong-answer leg is gone: the
  two-paste leg already checks the wrong answer's exit, output,
  hint, stopped trace, and kept cluster. 626 lines vs 632.
- A structural check fails the test if the extracted block grows
  a comment line again, so the regression is caught even where
  zsh is not installed (the legs skip zsh there).

### Why
Round-4 review: P1 (the README promises a paste into zsh, but a
stock interactive zsh cannot parse the block's comments; the
reviewer's `zsh -f -i` probe never reached a curl stub) and the
simplicity gate on the harness's argv bookkeeping and the
duplicated wrong-answer leg.

### How
- The interactive run is not just a different flag. A stdin-fed
  `zsh -f -i` honors errexit (observed: a top-level `set -e;
  false` ends the shell), so the probe's bare `false` still
  proves no leaked errexit in the zsh legs, and the probe's exit
  codes propagate as the process status (observed: exit 91), so
  the cmd.Run check keeps its meaning.
- The $RANDOM canary holds in the interactive mode: sibling
  subshells in one stdin-fed `zsh -f -i` process read the same
  `$RANDOM` (observed twice), so with the pinned clock the
  `$RANDOM` mutation stays deterministic.
- TMPDIR redirection is portable: macOS and GNU mktemp create
  the throwaway config under TMPDIR (observed on macOS; GNU
  mktemp documents it).

### Testing / verification
- 10 subtests green (5 legs × bash + zsh), `go test -count=1
  ./...` exit 0 (44 packages), `make lint` 0 issues, gofmt
  clean; install_test.go and the CI install block untouched.
- Test-the-test, each mutation failing for the named reason: a
  comment line restored (with the structural check disabled)
  fails the zsh legs on `zsh: unmatched '` and missing paste
  exits while the bash legs still pass, isolating the catch; the
  `$RANDOM` revert fails the zsh second-paste leg 3/3 naming the
  exact shared prefix (`kind-ocp-recipe-1700000000-…`); the bare
  `kind-ocp` hint fails exactly the two-paste legs in both
  shells on the installed-path assertion; dropping the unset
  fails every kind-ocp-reaching leg on the stub's `saw inherited
  KIND_OCP_CONFIG`; a fixed `kind-ocp-recipe` prefix fails with
  the leftover `kind-ocp-recipe-1` deleted; dropping the trap
  fails the sentinel with the leaked `tmp.*` named in the working
  directory; a kubectl argv mutation fails the paste on the
  shim's `the assertion is not the recipe's own`.
- Live (Docker 28.1.1, real install pipe fetching v0.4.3 — the
  installed binary's sha256 identical before and after — real
  kubectl behind a once-AWS shim): both pastes fed to ONE
  `zsh -f -i` session via stdin, in a working directory holding
  a hostile kind-ocp.yaml, with `KIND_OCP_*` and `KUBECONFIG`
  exports set in the session. Paste 1 created
  `kind-ocp-recipe-1f5d4a23…-1`, printed AWS, exited 1, kept its
  cluster, and printed the hint naming
  `/Users/gualvare/.local/bin/kind-ocp`; paste 2 in the same
  session created `kind-ocp-recipe-dc605b8b…-1` (distinct
  prefix), printed None, verified all-PASS plus the
  cross-cluster SKIP, and deleted only its own cluster and state
  tree. The session survived (`OUTER-SURVIVED`, exit 0) with its
  exports intact; the sentinel stayed byte-identical and the
  working directory held nothing else; the leftovers
  `kind-ocp-1` and `kind-ocp-recipe-1` (both re-verified "all
  checks passed" before the pastes) survived everything; the
  printed hint, pasted verbatim, removed exactly the kept
  cluster. The leftovers were then deleted by hand; daemon and
  state root are empty.
- Environment note: a mutation run's restore `cp` landed in
  `tools/` by mistake and created an untracked `tools/README.md`
  (a pristine copy, sha-verified); one `git clean` was denied by
  the node guardrail and the stray was moved out to the session
  temp dir instead. The tree now carries exactly the two intended
  files.

### Follow-ups
- Unchanged and still orchestrator-owned: the branch-removal of
  .github/workflows/recipe-measure.yaml and the staged copy
  tools/recipe-measure/workflow.yaml before the round's final
  gates.
- Carried over, unchanged: the round-3 entry's follow-up list.

## 2026-12-16 — OS entropy, the installed path in every hint, one trace (should-6 review fixes, round 3)

**Status:** Landed  **Commits:** this change (round run_00mxpgwjl2_1d49fd1ff779, branch recipe-round)

(Superseded in part by the round-4 entry above, as landed: the
block carries no comments now — a stock interactive zsh cannot
parse them, so every note lives in the prose around it — and the
separate wrong-answer leg folded into the two-paste leg.)

### What
- The fresh prefix ends in OS entropy, not shell state:
  `kind-ocp-recipe-$(od -An -N12 -tx1 /dev/urandom | tr -d ' \n')`
  — 12 bytes as 24 lowercase hex, so the whole prefix is exactly
  40 chars, config.ValidatePrefix's exact bound. zsh hands
  sibling subshells the same `$RANDOM` (observed 3/3 identical in
  one zsh process), so the round-2 `$(date +%s)-$RANDOM` suffix
  could repeat across two pastes into one shell — the round-3
  review reproduced exactly that. The block's comment states the
  invariant.
- The second-paste leg runs both pastes in ONE outer shell — no
  sleep, no separate shell processes — with a `date` shim pinning
  the box's clock (the review's "same simulated second"): the
  first paste stops at the assertion (the answer file is consumed
  by its one kubectl call) keeping its cluster; the second paste
  must get its own prefix and its prefix-wide delete must spare
  the first paste's kept cluster.
- P2: the recipe's wrong-answer hint prints the installed path —
  `clean up: "$ko" delete --config '' --prefix '<prefix>'` —
  because the paste never puts `~/.local/bin` on PATH; the
  closing prose tells readers to run kind-ocp's own
  failed-`create` hint (which starts with a bare `kind-ocp`) as
  `"$HOME/.local/bin/kind-ocp"`.
- Simplicity gate: the harness is one trace of steps. The stub
  checks each step's contract itself — inherited KIND_OCP_* scope,
  the recipe config, the kubeconfig lookup naming the config's own
  cluster — so a violation fails the paste; the separate
  invocation/env logs, the per-command config copies, the generic
  scenario callbacks, and the per-run shell processes are gone.
  One case table, common assertions for exit statuses, step order,
  per-paste prefix freshness, trap-cleaned configs, surviving
  clusters, the sentinel, and the outer shell. The file is 632
  lines vs 622: the review-named machinery is gone, and the
  growth is this round's demands (the pinned-clock shim, the
  same-shell double-paste machinery) plus the stub's self-checks
  replacing the Go-side assertions.

### Why
Round-3 review: P1 (zsh repeats `$RANDOM` across sibling
subshells, so the fresh prefix was probabilistic, not
fresh-by-construction), the simplicity gate on the 622-line
harness, and P2 (cleanup hints invoked bare `kind-ocp` while the
recipe deliberately works without `~/.local/bin` on PATH).

### How
- `od` + `tr` over `/dev/urandom`: a POSIX pair present on macOS
  and Linux; a failing pipeline fails the assignment under
  `set -e`, so the paste stays fail-closed. 16 + 24 = 40, the
  exact ValidatePrefix bound — live-accepted by the released
  binary (`kind-ocp-recipe-a0a20a6eb619579a614c3db5`).
- The `date` shim pins the clock so a regressed block's clock-based
  entropy reads the same second for both pastes: the leg's failure
  is deterministic (the $RANDOM mutation failed 2 of 3 runs before
  the shim, 3 of 3 after it).
- bash reseeds `$RANDOM` per subshell (observed: sibling subshells
  differ), so the zsh legs are the canary for a `$RANDOM`-class
  regression — and both shells' legs run in every suite run.

### Testing / verification
- 12 subtests green (6 legs × bash + zsh), `go test -count=1
  ./...` exit 0, `make lint` 0 issues, gofmt clean; install_test.go
  and the CI install block byte-identical (28 pin subtests green).
- Test-the-test, each mutation failing for the named reason:
  reverting the prefix to `$(date +%s)-$RANDOM` fails the zsh
  second-paste leg 3/3 with `two pastes shared the prefix
  "kind-ocp-recipe-1700000000-32360"` (bash legs pass — bash
  reseeds; the zsh leg is the canary); reverting the hint to bare
  `kind-ocp` fails exactly the two hint-bearing legs in both
  shells; dropping the `unset` line fails the happy leg in both
  shells on the stub's `saw inherited KIND_OCP_CONFIG`; a fixed
  `kind-ocp-recipe` prefix fails the happy leg with the leftover
  `kind-ocp-recipe-1` deleted.
- Live (Docker 28.1.1, the real install pipe and released binary):
  a leftover `kind-ocp-recipe-1` verified "all checks passed"
  before and after. Two pastes into ONE zsh process with hostile
  exports and a once-AWS kubectl shim: paste 1 created
  `kind-ocp-recipe-a0a20a6eb619579a614c3db5-1`, printed AWS,
  exited 1, and printed the hint naming
  `/Users/gualvare/.local/bin/kind-ocp`; paste 2 created
  `kind-ocp-recipe-88cdbbb9dc3b59f4f1a06bde-1` — a distinct
  prefix in the same shell — printed None, verified all-PASS plus
  the cross-cluster SKIP, and deleted only its own cluster and
  state tree. Paste 1's kept cluster and the leftover survived;
  the outer shell's KUBECONFIG and KIND_OCP_* exports were
  intact with no leaked variables; the sentinel kind-ocp.yaml
  stayed byte-identical. The printed hint, pasted verbatim,
  removed exactly the kept cluster and cleared only its state
  tree. A clean bash happy paste round-tripped exit 0. Daemon and
  state root empty afterwards.
- Environment note: a `kindocp-it-*` integration container present
  on the shared daemon at round start disappeared mid-round; no
  command this round ran names that prefix (every create/delete
  this round issued is quoted above), so it is parallel-round
  activity, recorded here because the daemon is shared.

### Follow-ups
- Unchanged and still orchestrator-owned: the branch-removal of
  .github/workflows/recipe-measure.yaml and the staged copy
  tools/recipe-measure/workflow.yaml before the round's final
  gates.
- The live pastes replaced ~/.local/bin/kind-ocp through the
  install pipe again (same release; the pre-round binary is backed
  up in the round's temp dir).
- Carried over, unchanged: the rest of the round-2 entry's
  follow-up list.

## 2026-12-16 — the paste owns only what it created (should-6 review fixes, round 2)

**Status:** Landed  **Commits:** this change (round run_00mxpgwjl2_1d49fd1ff779, branch recipe-round)

(Superseded in part by the round-3 entry above, as landed: the
prefix's `$(date +%s)-$RANDOM` suffix is now 24 hex characters of
OS entropy, the wrong-answer hint names the installed binary's
path instead of bare `kind-ocp`, and the harness runs both pastes
of the second-paste leg in one outer shell with the clock pinned,
one trace of steps, and the stub checking scope and config
itself.)

### What
- Every paste gets a prefix fresh to that paste —
  `kind-ocp-recipe-$(date +%s)-$RANDOM` — used for both the config
  and the cluster name (`"${prefix}-1"`). The fixed
  `kind-ocp-recipe` let a second paste, or a leftover kept from an
  earlier failed verify, collide with `kind-ocp-recipe-1` and
  delete it: on v0.4.3 delete selects any pre-existing
  exact-prefix sibling regardless of count, and even HEAD deletes
  proven same-prefix leftovers (TestDeleteProvesOwnership). A fresh
  prefix confines the prefix-wide delete to the cluster this paste
  created.
- The kubeconfig lookup is assigned, not exported:
  `kubeconfig="$("${ko}" kubeconfig …)"` fails the paste with the
  lookup's own status, and kubectl receives `--kubeconfig
  "$kubeconfig"` explicitly. `export KUBECONFIG="$(…)"` reports
  export's own status and masked the failure — the round's review
  ran those exact lines with create up and kubeconfig failing, and
  both bash and zsh continued to kubectl with an empty KUBECONFIG.
- The assertion is compared, not just printed —
  `[ "$platform" = None ] || { …; exit 1; }` before verify and
  delete, the shape the hosted workflow already used
  (`test "$got" = "None"`). A wrong answer keeps the cluster, and
  the failure names the pasteable
  `kind-ocp delete --config '' --prefix '<fresh prefix>'`.
- The prose claim is narrowed to what the paste spares — existing
  clusters, their state, the shell it runs in — and discloses the
  one replacement it makes: the install pipe puts the newest
  released kind-ocp at ~/.local/bin/kind-ocp.
- The Measured cost block now also states the hosted runs named
  their cluster at the default prefix (`kind-ocp-1`): the paste's
  fresh prefix changes the name, not the measured steps.
- readme_quickstart_test.go is one table-driven test
  (TestReadmeQuickstartRecipePaste) against small curl and kubectl
  shims, per the simplicity gate: the curl shim serves a
  three-line installer that places the stub kind-ocp, so the
  release fixture, HTTP server, and platform shim are gone — the
  installer's own contract stays pinned in the untouched
  install_test.go. Six legs × two shells (bash and zsh, the two
  the README documents; the zsh legs close the coverage gap the
  verify node flagged) run the block verbatim in a hostile shell.
  The stub models clusters as marker files named `<prefix>-N`, so
  the legs prove pre-existing default-prefix and recipe-prefix
  clusters survive, a second paste gets a different prefix, a
  refused fetch never runs the stale binary (exit 22), a failed
  create stops before delete (exit 1), a failed kubeconfig stops
  before the assertion (exit 17), and a wrong assertion answer
  stops before verify and delete (exit 1) keeping the cluster.
  The old export-KUBECONFIG harness was 428 lines serving the real
  install.sh through a fixture release; the new file is longer by
  lines but carries none of that machinery — what grew is the
  coverage this round demanded (four more properties, the second
  shell, the outer-shell probe on failure legs).

### Why
Round-2 review: two P1s — the fixed recipe prefix could delete a
cluster the paste did not create, and the exported KUBECONFIG
masked a failed lookup — plus the simplicity gate on the harness.

### How
- Disclosure over a private `--bin-dir` install (the review offered
  either): a failed create's printed cleanup command must stay
  runnable after the paste ends, and a scratch-dir binary would be
  trap-removed with the config, orphaning that command. The
  replacement of ~/.local/bin/kind-ocp is disclosed in the prose
  instead.
- Plain assignment propagates the command substitution's status
  under `set -e` in both bash and zsh (probed before writing the
  block); export does not.
- The prefix fits config.ValidatePrefix (lowercase, digits, '-',
  ≤40 chars): 16 + 11 + 1 + up to 5 = ≤33.

### Testing / verification
- 12 subtests green under `go test -count=1 ./tools/release/`
  (6 legs × bash + zsh), about 7 s.
- Test-the-test: against the reviewed block (6c43a5d) the four legs
  this round is about FAIL in both shells — happy and second-paste
  (the fixed prefix deletes the leftover recipe-prefix cluster; a
  re-paste reuses it), failed-kubeconfig (exit 0, want 17 — the
  export masked the failure), wrong-answer (exit 0, want 1 —
  nothing compared the value). The two legs whose properties
  6c43a5d already had (pipefail on the refused fetch, errexit on
  the failed create) still pass against it.
- Live (Docker 28.1.1, darwin/arm64): a leftover cluster created
  the way an earlier paste would leave it (count 1, prefix
  kind-ocp-recipe, profile api-surface; "all checks passed" before
  the paste). The new block, extracted verbatim from the README
  and byte-identical to the shipping text, run under bash with the
  hostile exports (KIND_OCP_CONFIG=<sentinel>, PREFIX=kind-ocp,
  COUNT=8, PROFILE=full, KUBECONFIG=/pre-existing) and the real
  install pipe: created exactly one fresh-prefix cluster, printed
  `platformStatus.type: None`, verified 4 PASS + the cross-cluster
  SKIP, deleted its own cluster and state tree, exited 0 — the
  leftover survived untouched (still "all checks passed"), the
  sentinel stayed byte-identical, the outer shell's KUBECONFIG and
  variables unchanged. A second paste with a kubectl shim
  answering AWS exited 1 before verify, kept its own cluster,
  spared the leftover, and printed the cleanup command; pasted
  verbatim, that command removed exactly the kept cluster. The
  daemon and state root were empty afterwards.
- Gates (observed): `go test -count=1 ./...` exit 0; `make lint`
  0 issues; the CI install block and its pins are untouched
  (byte-identical sha256 against HEAD).

### Follow-ups
- Unchanged and still orchestrator-owned: the branch-removal of
  .github/workflows/recipe-measure.yaml and the staged copy
  tools/recipe-measure/workflow.yaml before the round's final
  gates.
- The round-1 entry below describes the block as it landed in
  6c43a5d; a pointer note marks what this entry superseded.
- Carried over, unchanged: the rest of the round-1 entry's
  follow-up list.

## 2026-12-16 — the unconditional paste made safe (should-6 review fixes)

**Status:** Landed  **Commits:** this change (round run_00mxpgwjl2_1d49fd1ff779, branch recipe-round)

(Superseded in part by the round-2 entry above, as landed: the
fixed `kind-ocp-recipe` prefix is now fresh per paste, the
kubeconfig is assigned and passed to kubectl explicitly instead of
exported, the assertion's answer is compared, and the two-test
release-install harness is one table-driven test with shims.)

### What
- The Quick start block now survives an unconditional paste into a
  shell that already holds kind-ocp state. It runs in a subshell
  with `set -euo pipefail` (the fence is now `bash`; the prose says
  bash or zsh), unsets the four KIND_OCP_* scope variables, writes
  its config to a `mktemp` path an EXIT trap removes, and runs
  under its own prefix `kind-ocp-recipe`. A failed step stops the
  paste — a `create` that never succeeded cannot reach `delete` —
  and pipefail makes a failed install fetch fail the paste with
  curl's own status instead of running a stale binary at the
  install path.
- Two tests pin the properties
  (tools/release/readme_quickstart_test.go), executing the
  extracted block under bash with the real install.sh serving a
  stub kind-ocp through the fixture release:
  - the happy paste spares the pre-existing kind-ocp.yaml
    byte-for-byte, leaves the working directory otherwise empty,
    runs create → kubeconfig → kubectl → verify → delete in order,
    every kind-ocp command resolves the isolated scope from the
    config the paste wrote (prefix kind-ocp-recipe, count 1,
    profile api-surface) and sees no KIND_OCP_* scope at all, the
    trap removes the throwaway config, the assertion runs with the
    paste's exported KUBECONFIG, and the outer shell's variables,
    KUBECONFIG, and errexit state are unchanged;
  - both failure legs (refused install fetch, failed create) stop
    the paste with the failing command's own status, run nothing
    after it, and still spare the sentinel and trap-clean the
    config.
- The Measured cost block now states the hosted runs built the
  binary instead of fetching a release through the install pipe,
  labels the `df -k` samples KiB (about 2.3 GiB, not 2.4 GB), and
  no longer claims docs/comparisons.md covers runner pricing: it
  links Comparisons for the pilot's full-profile aggregate and
  GitHub's billing docs for the public-free / private-metered
  rule. The previous entry's summary claimed the same coverage;
  its bullet is corrected in place.
- The CI install block is byte-identical; PLAN §7 is untouched.

### Why
The round's review returned two P1s on the landed recipe: the
pasted block truncated an existing kind-ocp.yaml and reached the
prefix-wide delete even after create, kubeconfig, and verify
failed — with the install pipe fetching the latest release
(v0.4.3), whose delete matches every exact-prefix cluster without
an ownership proof, and even HEAD deleting proven same-prefix
clusters. And both the README and this worklog claimed
docs/comparisons.md discusses public-vs-private runner pricing,
which the page never does.

### How
- Scope pinning rides the config file's `prefix` key — present in
  v0.4.3's File, verified against the tag before relying on it —
  plus the unset of KIND_OCP_CONFIG/PREFIX/COUNT/PROFILE inside
  the subshell. One unset line covers every command, including a
  later edit that drops a --config; per-command --prefix flags
  could be forgotten on one of four invocations.
- The subshell is what keeps every shell change local: options,
  variables, KUBECONFIG, and the unset itself, plus a leaked
  errexit cannot kill the user's interactive shell.
- The live run below exercised the real install pipe, so the
  released v0.4.3 is the binary the hardened recipe was proven
  on — the hosted runs and 3273efe both used branch builds.

### Testing / verification
- Live (Docker 28.1.1, darwin/arm64): the block extracted
  verbatim from the README, run in a directory holding a
  pre-existing kind-ocp.yaml, with the hostile environment
  exported (KIND_OCP_CONFIG=<sentinel>, KIND_OCP_PREFIX=kind-ocp,
  KIND_OCP_COUNT=8, KIND_OCP_PROFILE=full,
  KUBECONFIG=/pre-existing). The pipe installed v0.4.3; create
  built exactly one cluster, kind-ocp-recipe-1 (the inherited
  count and prefix did not apply); the assertion printed None;
  verify reported 4 PASS plus the cross-cluster SKIP, "all checks
  passed"; delete removed the cluster and cleared
  ~/.local/state/kind-ocp/kind-ocp-recipe; exit 0; zero
  containers before and after; the sentinel byte-identical; the
  outer shell's KUBECONFIG and variables unchanged.
- Test-the-test: both new tests were also run against the
  pre-hardening block (HEAD's block re-fenced as bash) — all three
  legs fail there: the happy paste exits 91 (ko leaked into the
  outer shell), the refused fetch exits 0 (no pipefail), the
  failed create exits 0 (no errexit; delete ran). The same tests
  pass on the hardened block.
- Gates (observed): `go test -count=1 ./...` green; `make lint`
  0 issues; `go test -count=1 ./tools/release/` green, including
  the new tests and the unchanged CI-example pins
  (TestReadmeCIInstallExampleFailsClosed, RunsThePin).

### Follow-ups
- Unchanged and still orchestrator-owned: the branch-removal of
  .github/workflows/recipe-measure.yaml and the staged copy
  tools/recipe-measure/workflow.yaml (byte-identical, a clean
  two-file deletion) before the round's final gates.
- The live paste replaced the dev-built kind-ocp at
  ~/.local/bin/kind-ocp with the released v0.4.3 (the old binary
  was backed up first) — the recipe's documented behavior; noted
  in case a later round expected the dev build there.
- Carried over, unchanged: the rest of the previous entry's
  follow-up list.

## 2026-12-16 — one copyable, low-cost recipe first, measured cold (should-6)

**Status:** Landed  **Commits:** recipe half 3273efe, measurements half this change (round run_00mxpgwjl2_1d49fd1ff779, branch recipe-round)

### What
- README Quick start leads with one paste-able block (3273efe): the
  kept install pipe, a two-layer `api-surface` profile
  (config-openshift + openshift-api-crds), the platformStatus
  assertion, `verify`, `delete`. The multi-cluster story moved below
  it ("More clusters, more layers").
- A "Measured cost" block follows the recipe's closing paragraph:
  five cold hosted runs with every value published, what the timer
  and the disk number cover, the 0-of-5 failure rate, the runner
  class, provenance, and links to docs/comparisons.md for the
  pilot's full-profile aggregate plus GitHub's billing docs for
  runner pricing — linked, not duplicated. (Pricing-link wording
  corrected by the review-fix entry above: the first draft claimed
  comparisons.md covers public-vs-private pricing, which it never
  does.)
- The recipe's profile is the smallest whose assertion reads the
  real pinned infrastructure CRD, and it passes must-3's plan-time
  validation: the create ran on every hosted leg, and 3273efe's
  negative probes refused at plan time with no state created.
- The measurements, taken by the workflow the orchestrator placed
  at .github/workflows/recipe-measure.yaml (push trigger and
  registration deviation: the Node note below). Run
  [49695191698](https://github.com/guzalv/kind-ocp/actions/runs/49695191698),
  binary built at 4502f41d2ee71766f5d4e2946adae81deb3f7ded, five
  matrix jobs, `fail-fast: false`:

  | leg | job id | create s | assertion | peak-disk-kb | job wall clock |
  |-----|----------------|---------:|-----------|-------------:|----------------|
  | 1 | 153078567175 | 41 | None | 2445340 | 1m58s |
  | 2 | 153078566864 | 46 | None | 2445936 | 1m48s |
  | 3 | 153078567388 | 49 | None | 2447536 | 2m7s |
  | 4 | 153078567260 | 45 | None | 2447404 | 1m48s |
  | 5 | 153078567297 | 49 | None | 2447648 | 1m54s |

- What each column covers:
  - create s — the `create` command alone, start to exit. Every leg
    was fully cold: fresh ephemeral runner, node image pulled not
    cached, no state root (the openshift-api-crds cache refetched,
    fromCache=false), setup-go cache disabled so even the binary
    build was cold. That build precedes the timer.
  - assertion — `kubectl get infrastructure cluster -o
    jsonpath='{.status.platformStatus.type}'`; the step fails on
    any other value.
  - peak-disk-kb — root-filesystem use above the runner's
    pre-create baseline (read after the build step, so build
    artifacts are excluded), sampled every 5 s (`df -k`, so the
    unit is 1-KiB blocks) from `create` through `verify`.
    `delete` is outside the window.
  - job wall clock — checkout and build included.
- Failure rate: 0 of 5 legs. Create, assertion, `verify`, and
  `delete` exited 0 on every leg; a failed leg would have published
  anyway (`fail-fast: false`).
- Runner class: GitHub-hosted `ubuntu-latest`, ImageOS ubuntu26,
  image 20261129.15.1, x86_64, one fresh runner per leg.
- PLAN §7 should-6 checked and collapsed to a pointer.

### Why
Review should-6: the README led with the full profile's story, so
the cheapest useful recipe — one cluster answering one real
OpenShift API assertion — was buried under it. The item also
demands the recipe's own honest measurements from hosted runs:
repeated cold-run times, failure rate, runner class, peak disk.

### How
- This is the round's third node attempt. The two dead attempts'
  drafts landed as 3273efe (recipe) and 26c5f43 (the item's
  measurements extension); the tree was clean at 4502f41 and every
  kept line re-verified against the current README.
- The recipe's assertion reads `status.platformStatus.type` off the
  Infrastructure singleton — the field OpenShift-detecting
  components (StackRox Sensor among them) read, and plain kind
  cannot answer.
- The workflow mirrors ci.yaml's posture: SHA-pinned actions,
  `contents: read`, no secrets, ephemeral runner, nothing uploaded
  (the state root holds cluster-admin kubeconfigs). A 5 s `df`
  sampler runs around the create-verify window; the binary builds
  from the pushed ref.
- Provenance honesty: the measured binary is the branch build at
  4502f41, not the released v0.4.0 — the README names the commit.

### Decisions & trade-offs
- Per-leg values live here; the README publishes every value too,
  with n stated in both. The worklog adds the job ids and wall
  clocks.
- The recipe block itself, install.sh, comparisons.md, and
  reference.md are untouched by the measurements half. The install
  block stays byte-identical and fail-closed.
- buildx: the README claims the recipe needs no buildx plugin. The
  hosted runs cannot prove that — the ubuntu26 image ships
  Docker-Buildx 0.39.1. The claim's evidence is the recipe's layer
  set: create's buildx gate fires only on layers carrying the
  ImageBuildingLayer marker (kindocp.go), and
  TestImageBuildingLayers pins that set to exactly monitoring,
  route-shim, scc-admission. Neither recipe layer is in it.

### Testing / verification
Every recipe-half claim, re-verified against the hosted logs:
- assertion prints `None` — `RECIPE_MEASURE assertion-output=None`
  on all five legs.
- `verify` all-PASS plus one SKIP, exit 0 — cluster-count PASS,
  nodes-ready PASS, layer:config-openshift PASS,
  layer:openshift-api-crds PASS, cross-cluster-nodeport SKIP ("no
  other verified cluster in this prefix"), "all checks passed", on
  all five legs.
- `delete` removes the cluster — "deleted kind-ocp-1" and "state
  cleared under /home/runner/.local/state/kind-ocp/kind-ocp" on all
  five legs, step exit 0.
- state-tree removal — the hosted line above, the tested delete
  semantics (TestDeleteProvesOwnership and the pinned tree tests),
  and 3273efe's local run (its commit message records the create
  through delete verified on the branch binary).
- Every published number was extracted from the raw job logs by
  this node (the `RECIPE_MEASURE` lines, five legs) and matches the
  scope summary: create 41/46/49/45/49, assertion None ×5, disk
  2445340/2445936/2447536/2447404/2447648.
- Gates (observed): `go test -count=1 ./...` green; `make lint`
  0 issues; `go test -count=1 ./tools/release/` green — the
  measurements block adds no sh block, so the install pins are
  untouched.

### Follow-ups
- Reproduction: `workflow_dispatch` against recipe-round is
  registered now (the placement run registered it). The workflow's
  removal from the branch — and the staged copy
  tools/recipe-measure/workflow.yaml — stays with the orchestrator.
- Remaining unchecked in PLAN §7: should-10 and the P0-2 per-layer
  image-override increment, both other rounds'.
- Carried over, unchanged: the 0640-seeded "group-writable kubeconfig"
  subtest name; weight-0 primary reporting before the alternates
  error; the integration cleanup swallow
  (test/integration/route_shim_test.go:125,705); security's
  future-refusal candidates (spec.httpHeaders.actions, spec.path);
  the CLI failure-hint printing `--config ''` verbatim.

## 2026-12-15 — stackrox test portability + developer-machine limits (should-10)

**Status:** Landed  **Commits:** this change (round run_00mxp586nf_3c9920adb798, branch portab-round)

### What
- `internal/verify/stackrox` gets a TestMain wired to `testscratch.Main`
  (new main_test.go, mirroring internal/state/main_test.go). Production
  permission checks unchanged.
- testscratch's doc list now names all ten TestMain callers, and the
  "walk state trees" framing is dropped for "scratch under
  t.TempDir()" — examples/strimzi and examples/strimzi/proof were
  already unlisted callers, and they scratch kubeconfigs, not state
  trees.
- reference.md's Scope and limitations states the developer-machine
  limits: the four-binary release matrix, the three linux/amd64
  single-arch pins, and the profile-to-emulation mapping (full and any
  custom profile selecting `service-ca` or `machine-config` emulates on
  arm64; minimal and selections without them run natively).

### Why
Review should-10: the stackrox verify package resolves the example's
state root through fscheck.ResolveDir, so a cold machine (umask 0002, a
user-owned group-writable non-sticky TMPDIR) failed its hermetic suite —
it was the one fscheck-resolving package without a TestMain. And
reference.md said nothing about arm64, though the release ships arm64
binaries and those two layers' defaults are amd64-only.

### How
- main_test.go is the standing pattern verbatim; no new testscratch
  behavior.
- Every claim in the limits statement was re-verified live at write
  time by anonymous registry reads, not sourced from the pins' stale
  "natively on amd64 (this machine…)" parentheticals: kindest/node@
  sha256:099e0493… and operator-framework/olm@sha256:4404… are manifest
  lists carrying linux/amd64 and linux/arm64; scos-content@
  sha256:e830d67b…, scos-content@sha256:8726f93d…, and brancz/
  kube-rbac-proxy@sha256:bb7c6fbf… are single-arch linux/amd64
  manifests (config blobs read: os linux, architecture amd64). The
  arm64 payload gap is the design record's fact
  (docs/design/released-payload-pins.md).

### Decisions & trade-offs
- The doc list is completed, not appended — an incomplete list invites
  the next package to copy it.
- OLM's configmap-registry pin (sha256:c59709ea…, also amd64-only) is
  recorded in the statement as never running (nothing shipped uses
  ConfigMap-based CatalogSources), keeping the "multi-arch except two
  layers" claim honest.
- internal/verify/compliance and internal/centralapi get no TestMain:
  their credential tests check the file only (CheckPrivateFile), no
  ancestor walk, and both suites pass under the hostile environment —
  verified, not assumed.

### Testing / verification
- Failure reproduced before the fix: umask 0002, TMPDIR and GOTMPDIR
  pointed at a user-owned 0775 non-sticky directory, `go test -count=1
  ./internal/verify/stackrox/` failed the three admin-password tests
  (values_test.go:78, :101, :125), each "unsafe ancestor directory …
  group-writable (mode 0775)". The same run passes with the fix.
- `go test -count=1 ./...` green under a normal umask (exit 0, 44
  packages). `make lint` clean (0 issues).

### Follow-ups
- The pins' stale "natively on amd64 (this machine…)" parentheticals
  (internal/layers/serviceca/pins.go, internal/layers/machineconfig/
  pins.go) predate this round and are left alone here.
## 2026-12-16 — delete ownership: the record-less leftover cache joins the guard (review P1, sixteenth pass)

**Status:** Landed  **Commits:** 3cd4c0d (round run_00mxpslp24_d0d0d0604c12, main fix-forward; closes the P1 the round's review gate found against 6c0d330)

### What
- **`kindocp`: a fresh create over a cache with no record keeps the
  new pending record paired with its own kubeconfig.** The
  `kubeconfig` command can export a cache for a cluster kind-ocp does
  not manage, and a cluster gone out of band leaves its cache behind —
  a cache at a generated name with nothing recorded beside it. The
  guard returned without probing that shape: the fresh create wrote
  its pending record, skipped the pre-readiness publish (the old file
  existed, no dead verdict), and a readiness failure left the new
  record paired with the leftover's dead kubeconfig. The plain delete
  from an empty daemon then probed that dead pair, read the record as
  genuinely gone, and erased the tree while the cluster this run
  created answered — the same records-erasure gap, one setting
  removed. The guard (`refuseWhenCachedClusterLive`, renamed: the
  probe is no longer record-gated) now probes the fresh path's cache
  whether or not a record exists: an answer refuses the create and
  preserves the exported kubeconfig; a dead or absent cache carries
  the same `staleCache` verdict into the pre-readiness publish, so
  the pending record is paired from its first write with the endpoint
  of the cluster this run created. No new flag, provider method, or
  state shape; the provider packages are untouched.

### How
- The record read stops short-circuiting the guard: the daemon list
  still runs first (a daemon that lists the name keeps the reuse
  path's checks, so an unmanaged cluster on the selected daemon keeps
  `checkReuseCompatible`'s recovery message instead of the
  wrong-context one), and the probe runs on the fresh path either
  way. The refusal message branches on the record's presence so each
  shape names what it preserves — "the record and its cache" or "the
  cached kubeconfig" alone.
- The displacement boundary is unchanged from the fifteenth pass,
  extended to the record-less shape: an answering cache refuses
  before anything is provisioned; a reused candidate's cache never
  reaches the early publish; the list-then-create window keeps the
  absent-only rule; an absent or unusable cache reads dead and
  authorizes displacement, consistent with `EndpointAnswered`'s
  "names no endpoint to deny" contract.
- The guard's fresh-path daemon list now also runs when no record
  exists (it decides fresh-vs-reuse before the probe), which one CLI
  fixture observed: `newListFixture`'s create leaves one `List` call
  on the provisioner, so the fixture zeroes the counter it uses to
  pin what the command under test touched.

### Decisions & trade-offs
- An answering record-less cache refuses with the same plain error
  and the same wrong-context remedy as the recorded shape; no
  create-side bypass exists, by design (a plain delete over an empty
  daemon removes the tree and the leftover cache with it when the
  operator truly wants the name back).
- The wrong-daemon refusal shapes stay fake-tested (no second daemon
  in this environment); the record-less displacement with a readiness
  failure is fake-pinned end to end while its primitives run live
  through the three integration tests.

### Testing / verification (observed)
- New pins: `TestCreateReadinessFailureKeepsAProbeableCache` gains the
  review's demanded companion — a leftover cache with no record, a
  fresh create whose readiness fails, then the cache holds this run's
  own export at 0600 and the plain Delete from a separate empty
  provider refuses with the answering-record message, deleting
  nothing, leaving the pending record, the newly created cluster, and
  the tree intact. `TestUnprovenCandidatesNeverTouchTheRecordedCache`
  gains the guard's record-less refusal: an answering cache with no
  record fails the create before anything is provisioned, keeps its
  bytes, and leaves no record behind.
- Discrimination observed both ways: with 6c0d330's `kindocp.go`
  swapped in, the companion FAILs in the review's exact shape (the
  cache kept the dead leftover bytes, and the wrong-context delete
  succeeded and erased the tree while the new cluster answered) and
  the refusal subtest FAILs with a nil error (no refusal; the
  answering cache would have been displaced at the identity-checked
  publish); with the fix, all 4 subtests of the readiness family and
  all 11 of the cache family pass.
- Retained green: `TestDeleteProvesOwnership` 42 RUN entries / 0 FAIL;
  `TestEndpointAnswered` 11 subtests / 0 FAIL; the answering-original
  refusal and the genuinely-gone re-create pass unchanged.
- Gates: `go test -count=1 ./...` all 44 packages ok, zero FAIL;
  `-race` clean on internal/kube, kindocp, internal/state;
  `make lint` 0 issues; `go vet` and `go vet -tags integration`
  clean; gofmt clean.
- Live daemon, staggered against the parallel recipe round
  (DOCKER_HOST pinned per §5.1; the daemon listed 0 containers before
  and after each run): `TestCreateDeleteLifecycleMinimal` PASS 65.7 s
  — the full CLI create/list/verify/delete loop through the guarded
  fresh path, whose daemon list and probe now also run with no record
  — `TestDeleteOutOfBandRemovalCleansRecords` PASS 25.7 s (the
  genuinely-gone cleanup intact), `TestSameNameReplacementRejected`
  PASS 53.8 s (the wrong-context refusal and `--recover` contract
  unchanged).

### Docs
- PLAN §3.4's cache-writer paragraph and §3.5 steps 1–3 record the
  record-less arm (this entry's docs commit); the roadmap box stays
  checked (PLAN.md §7).

## 2026-12-16 — delete ownership: the guard-cleared stale cache displaced before readiness (review P1, fifteenth pass)

**Status:** Landed  **Commits:** ca5a8e1 (round run_00mxpslp24_d0d0d0604c12, main fix-forward; closes the P1 the round's review gate found against c57dab5)

### What
- **`kindocp`: the genuinely-gone re-create's pending record stays
  paired with its own kubeconfig.** The fresh path's pre-readiness
  publish (eleventh pass) ran only when no cache existed, and the
  fourteenth pass's guard closed the answering shape — a record whose
  cache answers refuses the create — but the shape the guard *clears*
  still carried the old dead cache through the pending write: a record
  whose cache reads dead lets the create proceed, the pending record
  is written beside that dead cache, and a readiness failure leaves
  the pair in place while the new cluster answers. The plain delete
  from an empty daemon then probed the dead pair, read the record as
  genuinely gone, and erased the tree while the cluster this run
  created answered — the records-erasure gap this round exists to
  close, one step removed. `refuseWhenRecordedClusterLive` now returns
  its verdict (`staleCache`), and `createCluster`'s pre-readiness
  publish runs when no cache exists **or** when the guard probed the
  existing cache dead: the pending record is paired from its first
  write with the endpoint of the cluster this run created.

### How
- The guard's return is the same dead verdict that let the create
  proceed; carrying it into the publish adds no new probe, flag,
  provider method, or state shape. The displacement boundary is the
  guard's reach: an answering cache refuses the create before anything
  is provisioned; a daemon that lists the name takes the reuse path
  (`created` false), so a reused candidate's cache never reaches the
  early publish; a record-less leftover cache and the list-then-create
  window both keep the absent-only rule — `staleCache` is false there
  by construction, and the identity-checked publish stays their only
  gate.
- The duplicated call-site rationale is gone (the review's
  non-blocking): the guard's doc comment is the single canonical
  explanation, the call site a five-line pointer.
- PLAN §3.4's cache-writer paragraph and §3.5 steps 2–3 record the new
  arm.

### Decisions & trade-offs
- An absent or unusable cache reads dead to the guard and therefore
  authorizes displacement — consistent with `EndpointAnswered`'s
  contract (it names no endpoint to deny).
- The window shape (guard saw the name, provider reports a fresh
  create) keeps the old behavior: no early displacement without the
  guard's verdict. Every outcome of that window remains a shape the
  existing paths handle.
- The wrong-daemon refusal stays fake-tested (no second daemon in this
  environment); the guard-cleared re-create with a readiness failure is
  fake-pinned end to end (create, publish, refusal, survival) while its
  primitives run live through the three integration tests.

### Testing / verification (observed)
- The leftover-cache case in
  `TestCreateReadinessFailureKeepsAProbeableCache` is reworked into the
  review's demanded chain: a complete record bound to a previous
  instance plus its dead cached kubeconfig, a fresh create whose
  readiness fails — then the cache holds this run's own export naming
  the live endpoint at 0600, and the plain Delete from a separate
  empty provider refuses with the answering-record message, deleting
  nothing, leaving the pending record, the newly created cluster, and
  the tree intact.
- Discrimination observed both ways: with c57dab5's `kindocp.go`
  swapped in, the reworked subtest FAILs exactly as the review traced —
  the cache kept the dead leftover bytes and the wrong-context delete
  succeeded (the tree erased while the new cluster answered); with the
  fix, all 3 subtests of the family pass.
- Retained green: `TestUnprovenCandidatesNeverTouchTheRecordedCache`
  10 subtests (the answering-original refusal and the genuinely-gone
  re-create) and `TestDeleteProvesOwnership` 42 PASS / 0 FAIL.
- Gates: `go test -count=1 ./...` all 44 packages ok; `-race` clean on
  internal/kube, kindocp, internal/state; `make lint` 0 issues;
  `go vet` and `go vet -tags integration` clean; gofmt clean.
- Live daemon, staggered against the parallel recipe round
  (DOCKER_HOST pinned per §5.1; the daemon listed 0 containers before
  and after each run): `TestCreateDeleteLifecycleMinimal` PASS 61.6 s —
  the full CLI create/list/verify/delete loop through the guarded
  create path and the verdict-carrying early publish —
  `TestDeleteOutOfBandRemovalCleansRecords` PASS 26.8 s (the
  genuinely-gone cleanup intact), `TestSameNameReplacementRejected`
  PASS 55.0 s (the wrong-context refusal and `--recover` contract
  unchanged).

### Follow-ups
- Remaining unchecked in PLAN §7: should-10 (stackrox test
  portability), should-6 (README recipe).

## 2026-12-16 — delete ownership: the fresh create's answering-record guard, the probe docs qualified (review P1 + P2, fourteenth pass)

**Status:** Landed  **Commits:** 8d3503c, 66d0a36 (round run_00mxpslp24_d0d0d0604c12, main fix-forward; closes the P1 and the P2 the round's review gate found against f324ac3)

### What
- **`kindocp`: a fresh create refuses over an answering record.** The
  provider reports a fresh create exactly when the selected daemon
  lists no cluster with the name, and the fresh path replaced the
  existing record (its pending write) and — after its identity checks
  bound the new cluster — the cache, with no comparison against what
  the old record described. On a wrong daemon that lost the record of
  a cluster that still answered elsewhere, and once the new cluster
  disappeared too, the empty-daemon delete probed the replacement
  cache, read the original as genuinely gone, and erased the tree
  while the original endpoint still answered — the same
  cache-preservation invariant §3.4 records for the other writers.
  `refuseWhenRecordedClusterLive` (kindocp.go), called from
  `createCluster` before anything is provisioned, probes the recorded
  cache with the delete-side header-receipt liveness check when a
  record exists and the daemon lists no such name: an answer refuses
  the create (a plain error naming the wrong-context remedy, matching
  the delete-side refusal — `--recover` delivers nothing there), a
  dead or absent cache proceeds as the genuinely-gone re-create, and
  a daemon that lists the name keeps the reuse path's identity
  checks.
- **`internal/kube`: the empty-kubeconfig subtest pins the raw-config
  invariant; the probe docs qualify proxy and client-certificate
  behavior.** The ambient-fallback subtest served a plain-HTTP
  fixture behind the ambient variables, but client-go's in-cluster
  fallback dials an https URL the ambient service-account CA must
  verify, so no environment a self-contained test can build would
  ever see that fallback answer — the subtest pinned the contract and
  discriminated nothing. It now asserts the invariant where it lives
  — `probeConfig` refuses an empty file for its own shape with the
  ambient variables pointing at a live TLS endpoint — and names the
  credential-helper subtest (pre-fix failure observed, thirteenth
  pass) as the discriminating regression probe. The `probeConfig` and
  `EndpointAnswered` doc comments now record what the review asked
  for: the operator's ambient proxy settings still govern the dial
  (environment the kubeconfig's writer cannot set; both verdict
  directions land in the connection-failure-as-dead contract), and
  the embedded client-certificate pair is offered to the TLS handshake
  as connection material — no external credential is resolved or
  executed, and no application-layer credential is sent.

### How
- The guard reads the record through the operation's pinned tree,
  lists the daemon through the existing `provider.Provisioner.List`
  (the same name-existence check the provider's own Create runs
  internally), and probes through `kube.EndpointAnswered` — no new
  flag, provider method, or state shape.
- Ordering: the guard runs after the tree binding and the cache-path
  resolution and before the staging path exists — a refusal
  provisions nothing, leaves no orphan cluster, and touches neither
  the record nor the cache.

### Decisions & trade-offs
- The refusal is a plain error, not `ErrUnproven`, matching the
  delete-side empty-daemon refusal: `--recover` would erase the
  records without removing any cluster from the selected daemon, no
  create-side bypass exists, and the remedy the refusal names —
  selecting the owning daemon or context — is the only real one.
- The list-then-create window: the daemon's cluster set can change
  between the guard's list and the provider's own existence check.
  Every outcome is a shape the existing paths handle — a cluster
  that appeared takes the reuse path's identity checks, and one that
  vanished leaves the genuinely-gone re-create. The one residual
  needs a same-named foreign cluster to vanish between two adjacent
  daemon reads while the recorded cluster answers elsewhere.
- A record whose cache answers still blocks a create from a context
  that cannot reach the owning daemon, exactly as it blocks the
  plain delete — the recorded wall, unchanged.

### Testing / verification (observed)
- New subtests in `TestUnprovenCandidatesNeverTouchTheRecordedCache`
  (now 10): an empty daemon with an answering record refuses the
  create with nothing provisioned, the record and cache
  byte-identical, and the later plain delete still refusing with the
  tree intact; a genuinely-gone record over an empty daemon
  re-creates, binds the new instance and container, and replaces the
  dead cache with the new cluster's export.
- Discrimination observed both ways: with f324ac3's `kindocp.go`
  swapped in, the fresh-create subtest FAILs — the create succeeded
  and logged the orphan's creation on the empty daemon — while the
  genuinely-gone subtest passes (the preserved contract); with the
  fix, all 10 pass.
- The reworked ambient subtest passes; the probe suite
  (`TestEndpointAnsweredPinsTheRealTransport`) is 11 subtests, all
  passing.
- Gates: `go test -count=1 ./...` all 44 packages ok; `-race` clean
  on internal/kube, kindocp, internal/state; `make lint` 0 issues;
  `go vet` and `go vet -tags integration` clean; gofmt clean;
  `TestDeleteProvesOwnership` unchanged at 42 PASS / 0 FAIL.
- Live daemon, staggered against the parallel recipe round
  (DOCKER_HOST pinned per §5.1; the daemon listed 0 containers
  before and after each run): `TestDeleteOutOfBandRemovalCleansRecords`
  PASS 32.3 s — the create ran with the guard compiled in, the probe
  answered against the live cluster's real cache, read dead after
  the out-of-band removal, and the genuinely-gone cleanup removed
  the tree; `TestSameNameReplacementRejected` PASS 55.2 s — the
  wrong-context refusal and `--recover` contract unchanged;
  `TestCreateDeleteLifecycleMinimal` PASS 60.5 s — the full CLI
  create/list/verify/delete loop through the guarded create path.
- The wrong-daemon refusal itself stays fake-tested: no second daemon
  exists in this environment.

### Follow-ups
- Remaining unchecked in PLAN §7: should-10 (stackrox test
  portability), should-6 (README recipe).

## 2026-12-16 — delete ownership: the probe's static transport, the legacy record's untouched cache (review P1 × 2, thirteenth pass)

**Status:** Landed  **Commits:** 1d6b971, 4de824e (round run_00mxpslp24_d0d0d0604c12, main fix-forward; closes the two P1s the round's review gate found against 866405d)

### What
- **`internal/kube`: the delete probe's transport comes from the cached
  kubeconfig's static connection data alone.**
  `EndpointAnswered` loaded the state kubeconfig through
  `kube.RESTConfig` — client-go's general config loader and transport.
  `probeConfig` (kube.go) replaces that load: the file is parsed as raw
  data (`clientcmd.LoadFromFile`, the restricted reader's parse), and
  the config is built from the current context's server endpoint and
  the embedded TLS material — the certificate authority, the client
  certificate/key pair, the insecure flag, the TLS server name — and
  nothing else. The user entry contributes its embedded pair only; an
  exec credential plugin or auth provider in it is inert bytes, a
  token or a file reference is never read, and a proxy-url is never
  honored. The header-receipt verdict, the one-RoundTrip shape, and
  cancellation are unchanged.
- **`kindocp`: a record that predates the container binding no longer
  replaces an existing cache.** `verifyCluster`'s publish gate
  (kindocp.go) now publishes the staged kubeconfig for such a record
  only where no cache exists. The UID-only check stays: a legacy
  record whose candidate serves the recorded UID still verifies, but
  the match is candidate-served data, not authorization to publish.
  The layers and the cross-cluster check read the cache that stayed.
- **`test/integration`: the out-of-band removal test probes the real
  kind cache on both sides.**
  `TestDeleteOutOfBandRemovalCleansRecords` asserts
  `EndpointAnswered` answers against the live cluster's published
  cache (kind's export shape) and reads dead after the out-of-band
  removal — the probe's verdicts pinned against a real kubeconfig,
  not just the fakes.
- Docs: PLAN §3.4's container-binding paragraph, its cache-writer
  paragraph, and its probe paragraph; §3.6's verify-model clause.

### Why
The review gate's two P1s against 866405d, both in the empty-candidate
flow:

1. The probe went through the general config loader. In the pinned
   client-go (v0.37.4), a kubeconfig that carries nothing falls back
   to in-cluster configuration when the environment offers one
   (`DeferredLoadingClientConfig.ClientConfig`, merged_client_builder.go
   — `Possible()` needs the ambient variables and the service-account
   token file), so an ambient in-cluster endpoint answering behind an
   empty cache would block the genuinely-gone cleanup. And the
   transport resolved credentials: a credential helper named in the
   cached kubeconfig's user entry — foreign-influenced data, since
   kind's export preserves the admin.conf user fields — would execute
   on this machine during the request, before the transport returned a
   verdict and outside the request's deadline.
2. The verify path skipped the container check for a record predating
   the binding but still published the candidate export over the
   cache. A same-named restore serving the recorded UID could replace
   the original cache; once that candidate was gone, the
   empty-candidate delete probed the replacement's dead endpoint and
   cleared the original records while the original endpoint still
   answered.

### How
- `probeConfig` refuses — reads as dead, "names no endpoint to deny" —
  when the file is absent, unsafe, unparsable, or has no current
  context, no cluster, or no server. Everything else about the probe
  is unchanged.
- The publish gate keys off `os.Stat` of the walk-verified cache path:
  `publish = os.IsNotExist(statErr)` for a legacy record, `true` for a
  bound one (whose container check above still gates and FAIL-stops).
  `PublishKubeconfig`'s own destination preflight still guards the
  race where a cache appears between the stat and the publish.
- No new flag, provider method, or state-shape change; the restricted
  reader, the removal-by-full-container-ID path, and `--recover` are
  untouched.

### Decisions & trade-offs
- Lenient parse, not the restricted reader's refusal discipline: a
  kind-ocp-written cache is always kind's export shape, and the
  probe's verdict errs toward "answered" (records kept, the safe
  direction). Off-shape fields that would route or read elsewhere —
  proxy-url, certificate-authority file references, token files — are
  ignored, never honored; embedded TLS material is.
- The probe sends no credential at all: receipt of headers is the
  verdict, so a 401 is an answer and an authenticated read is never
  needed. A missing or partial client pair sends no client
  certificate; an endpoint that then refuses the handshake never
  answers, which reads as dead — the verdict the general loader
  produced for an unusable credential.
- A legacy record with no cache still publishes: creating a cache
  displaces nothing, and it keeps verify's layers and the
  cross-cluster check reading a kubeconfig at all. The carve-out
  narrows to replacing an existing cache, where the protection the
  cache provides would be destroyed.
- The layers and the cross-cluster check read the kept cache for a
  legacy record. It names the endpoint the record described when that
  cache was published — the same endpoint the delete probe protects —
  so the checks run against the cluster the record describes rather
  than the candidate that merely matched its UID.

### Testing / verification
- New probe subtests (`TestEndpointAnsweredPinsTheRealTransport`):
  an empty kubeconfig reads dead with the ambient in-cluster variables
  pointing at a live server (no loader exists, so no fallback exists;
  on this machine the pre-fix code also reads dead because
  `Possible()` requires the service-account token file, so this one
  pins the contract and discriminates in an in-cluster environment);
  a credential helper in the kubeconfig's user entry never runs — an
  https endpoint with the embedded CA (the general loader only reads
  the auth information for a TLS endpoint, so an http fixture would
  not exercise the pre-fix path).
- Discrimination check (observed): with the pre-fix `kube.go` swapped
  back in, the credential-helper subtest FAILS — the helper ran and
  its output left the live endpoint read dead; with the fix, all 11
  probe subtests pass.
- New `TestUnprovenCandidatesNeverTouchTheRecordedCache` subtests: a
  legacy record whose candidate serves the recorded UID keeps the
  original cache through verify, and the later empty-daemon delete
  still refuses with the tree intact; a legacy record with no cache
  publishes the staged export (the positive control).
- Discrimination check (observed): with the pre-fix `kindocp.go`
  swapped back in, the legacy subtest FAILs exactly as reported — the
  verify replaced the live-endpoint cache and the later delete erased
  the tree; with the fix, all 8 subtests pass.
- Gates (observed): `go test -count=1 ./...` — all 44 packages ok;
  `go test -count=1 -race` on internal/kube, kindocp, internal/state
  ok; `make lint` 0 issues; `go vet ./...` and
  `go vet -tags integration ./...` clean; gofmt clean.
- Live daemon, staggered against the parallel recipe round (the daemon
  listed 0 containers before and after each run; `DOCKER_HOST` pinned
  per PLAN §5.1): `TestDeleteOutOfBandRemovalCleansRecords` PASS
  (35.1 s) — the probe answered against the live cluster's real cache,
  read dead after the out-of-band removal, and the genuinely-gone
  cleanup kept working; `TestSameNameReplacementRejected` PASS
  (54.4 s) — the wrong-context refusal and `--recover`'s contract
  unchanged.
- The wrong-context refusals stay fake-tested for the daemon-switching
  shapes: no second daemon exists in this environment.

### Follow-ups
- Remaining unchecked in PLAN §7: should-10 (stackrox test
  portability), should-6 (README recipe).

## 2026-12-16 — delete ownership: create's complete-status write joins the tree binding (verify-gate residual, twelfth pass)

**Status:** Landed  **Commits:** 56d66f4 (round run_00mxpn2lpk_564825c62569's third implement pass, main fix-forward; closes the tree-binding residual the round's verify gate found against 7d43fae)

### What
- **Create's complete-status record write resolves through the pinned
  tree.** The eleventh pass bound create's and verify's reads, writes,
  and publishes to the `state.Tree` the operation opens — but missed
  one write: the record rewrite that closes a successful create (the
  `rec.Status = complete` tail of `createCluster`) still resolved
  through the configured state root. A state root re-pointed during the
  layer phase — after the binding write and the identity-checked
  publish, before that final write — let create succeed with no
  refusal and overwrote the decoy tree's `record.json` with this run's
  complete bound record: a planted false ownership proof, because a
  later verify through that tree passes every identity check against
  the live cluster and publishes its cache there, after which a plain
  delete through the decoy removes the live cluster without
  `--recover` — two trees vouching for one cluster. The write now goes
  through the tree and meets the same moved-root refusal every other
  write meets, naming both trees; the verified tree keeps the honest
  bound-pending state a retry reconciles from, and the decoy keeps its
  own record and cache byte-identical.

### How
- One line in `kindocp`: `createCluster`'s complete-status write is
  `tree.WriteRecord(rec)`, so `requirePinned` re-checks the configured
  resolution before the write. With it, no create or verify write
  resolves through the configured root; the remaining store uses are
  reads (`List`, verify's expected-count line, the `kubeconfig`
  command's own pre-existing moved-root discipline), the pre-fan-out
  `EnsureRoot`/`SetExpectedClusters` pair (the recorded trade-off), and
  delete's `Removal` discipline.
- The verify gate's scratch repro (a layer that re-points the state
  root's ancestor alias mid-Apply) is formalized as
  `TestCreateRefusesStateRootMovedMidLayers`, sitting beside the other
  moved-root tests: the refusal naming both trees, the decoy's record
  and cache byte-identical, the verified tree bound-pending with its
  published cache. The scratch file itself is gone from the tree.
- The eleventh-pass entry below is corrected where it claimed the
  binding for that final write.

### Testing / verification (observed)
- The handed-off repro failed on the committed tree exactly as
  reported: create returned nil over the re-pointed alias and the
  decoy's `record.json` was overwritten with the complete bound record
  (run through its build tag before the fix).
- Discrimination: with the pre-fix `c.store.WriteRecord` overlaid back
  at the tail, the new test fails in exactly that shape (create
  succeeds, `<nil>`); reverted, it passes and the committed tree
  carries no overlay (grep clean).
- Gates on the committed tree: `go test -count=1 ./...` exit 0 (44
  packages ok, zero FAIL); `make lint` 0 issues; `go vet -tags
  integration ./...` exit 0; gofmt clean; `go mod tidy` no changes.
  Focused families: 61 subtests PASS, zero FAIL (the three moved-root
  tests, unproven-candidates, readiness-failure,
  `TestDeleteProvesOwnership`'s 42, the two replacement tests), plus
  `TestTreeRefusesStateRootMovedMidOperation` green in `internal/state`.
- Live, staggered against the parallel recipe round (DOCKER_HOST
  pinned per PLAN §5.1, the daemon listed 0 containers before and
  after every run, context unchanged): `TestCreateDeleteLifecycleMinimal`
  PASS 62.2 s — the real create/verify/reconcile/delete lifecycle ran
  green with the complete-status write through the pinned tree, the
  reconcile reusing through it and the plain delete removing the
  cluster — then `TestDeleteOutOfBandRemovalCleansRecords` PASS 25.0 s
  (the genuinely-gone cleanup intact). Nothing left behind.

## 2026-12-16 — delete ownership: the tree binding, verify's container gate, the early publish (review P1 × 3, eleventh pass)

**Status:** Landed  **Commits:** c6db91a, 9f08935, e1a4c69 (round run_00mxpn2lpk_564825c62569's second implement pass, main fix-forward; closes the three cache-path P1s the round's own review gate raised against 8b4a26a..6b0f971)

### What
- **Create and verify bind their whole per-cluster operation to one
  verified tree** (c6db91a). The store's publish gate walked the
  configured state root again, ignoring the destination the operation
  had preflighted and the record it had read: an ancestor alias
  re-pointed mid-verify — after the record read, during the identity
  request — carried bytes approved against one tree's record into
  another tree's cache, whose own record never approved them; a decoy
  cache overwritten that way later reads as "genuinely gone" to the
  empty-daemon delete, which erases the decoy's records behind a tree
  its record never vouched for. Create had the same shape through its
  record writes and staged publish. Both now open `state.Tree` once
  per operation: every record read, record write, and kubeconfig
  publish resolves below the pinned root (`walkResolved`, no alias
  following, never the configured alias again), and every write
  re-checks first that the configured root still resolves to exactly
  that tree, refusing with both trees named. [Correction, twelfth
  pass: this pass missed one write — create's complete-status record
  write kept resolving through the configured root; the verify gate's
  drift repro caught it, and the twelfth pass (56d66f4) closed it.]
  `Store.PublishKubeconfig`
  moved onto the Tree (its only callers), the dir-local write cores
  are shared with the Store methods, and the duplicated private
  staging setup is factored into `stageKubeconfig` (the review's
  simplicity note).
- **Verify gates its publish on the recorded control-plane container**
  (9f08935). The UID the identity check compared is data the
  candidate served through its own export: a same-named cluster
  restored from the same Kubernetes data can report the recorded UID
  under a different control-plane container, and verify then replaced
  the live original cache — once the candidate went away, the
  empty-daemon delete read the dead endpoint as "genuinely gone" and
  erased the original records. A bound record must now also carry the
  live container before the staged kubeconfig is published: a mismatch
  (or an unresolvable container) FAILs `control-plane-container` and
  stops the cluster's remaining checks — the same binding create's
  reuse and delete's proof require. A record predating the binding
  keeps the UID-only check: verify can no more establish the container
  than create can on reuse.
- **A fresh create keeps a probeable cache across a readiness
  failure** (e1a4c69). Staging closed the unproven-candidate hole but
  opened this one: a fresh create whose API answered but whose nodes
  never went Ready discarded the only kubeconfig naming the live
  cluster's endpoint, so the pending record's absent cache read as
  "genuinely gone" to the empty-daemon cleanup, which erased the
  records while the cluster still answered. The fresh path now
  publishes this run's own export before the readiness wait — only
  when no cache exists yet, so nothing is displaced before proof and
  the identity-checked publish stays the only gate for every other
  shape, reuse included. A dead endpoint keeps the genuinely-gone
  cleanup working.

### How
- `internal/state`: `Tree` (`OpenTree`, `Root`, `KubeconfigPath`,
  `Record`, `WriteRecord`, `PublishKubeconfig`) with `requirePinned`
  in front of every creating or writing method;
  `walkResolved` gained a creating form below the pinned root;
  `readRecordIn`/`writeRecordIn`/`publishKubeconfigIn` are the
  dir-local cores the Store, the Tree, and `Removal.Record` share.
- `kindocp`: `createCluster` and `verifyCluster` open the Tree first
  and resolve everything below it; `checkReuseCompatible` reads the
  record through it; verify's container gate sits between
  `checkRecordIdentity` and the publish, `vc.kubeconfigPath` still set
  only after every gate passes; create's early publish sits between
  the pending write and the readiness wait, gated on `created` and the
  cache's absence.
- PLAN §3.4 records the tree binding, the renamed publish gate, and
  verify's container gate; §3.5 records step 3's early publish and
  step 2's publish rule; §3.6 records the `control-plane-container`
  check; `Verify`'s doc names it.

### Testing / verification (observed)
- The demanded regressions:
  `TestUnprovenCandidatesNeverTouchTheRecordedCache` gained the
  matching-UID/foreign-container verify subtest (cache and record
  untouched, the empty-daemon delete still refuses);
  `TestCreateReadinessFailureKeepsAProbeableCache` walks a fresh
  readiness failure into the wrong-context delete (answering endpoint
  → refusal with the tree intact; dead endpoint → the cleanup keeps
  working; leftover cache → never displaced);
  `TestVerifyRefusesStateRootMovedMidVerify` and
  `TestCreateRefusesStateRootMovedMidCreate` pin the alias-repointed
  shapes (both trees' caches and records byte-identical, the refusal
  names both trees, pointing the alias back recovers);
  `TestTreeRefusesStateRootMovedMidOperation` pins the Tree's own
  contract (publish, record write, pinned record read, unmoved-root
  round trip).
- Discrimination, by overlaying the pre-fix shapes back in: with the
  Tree methods walking the configured root and skipping the
  re-check, the moved-root verify test fails exactly as the review
  described — the decoy's cache is replaced with bytes its record
  never approved — and the moved-root create test writes its bound
  record and kubeconfig into the decoy; with the container gate
  removed, the matching-UID subtest fails exactly as the review
  described — the foreign candidate's kubeconfig is published and the
  subsequent empty-daemon delete erases the records; with the early
  publish removed, the readiness-failure subtest fails — no cache
  exists, and the wrong-context erase goes through. Every overlay was
  reverted; the committed tree carries none.
- Gates on the committed tree: `go test -count=1 ./...` exit 0 (44
  packages ok, zero FAIL); `make lint` 0 issues; `go vet -tags
  integration ./test/integration/...` exit 0; gofmt clean.
- Live, staggered against the parallel recipe round (the daemon listed
  0 containers before and after every run; DOCKER_HOST pinned per
  PLAN §5.1, context unchanged): `TestCreateDeleteLifecycleMinimal`
  PASS 64.9 s — a real create published its export (early and
  identity-checked) through the pinned tree, verify passed the
  container gate and published through it, the plain delete removed
  the cluster, the reconcile reused through it, and the
  wrong-state-root refusals held — then
  `TestDeleteOutOfBandRemovalCleansRecords` PASS 25.8 s (the
  genuinely-gone cleanup intact) and
  `TestSameNameReplacementRejected` PASS 51.0 s (the reuse-binding and
  wrong-context refusals live over the Tree's record read). Nothing
  left behind.

### Decisions & trade-offs
- The Tree holds no open handle, unlike delete's Removal: create and
  verify publish into the tree, so the pin is the resolved path plus
  the re-resolution check before every write. A replacement at the
  pinned path is caught the same way — by the re-check, not the
  handle.
- Verify's container gate applies to bound records, the reviewer's
  stated scope. An unbound record predates the binding and keeps the
  UID-only check — the same shape the `kubeconfig` command's
  re-export gate keeps.
- The early publish displaces nothing: fresh path only, and only when
  no cache exists. A leftover cache keeps its bytes until the
  identity-checked publish — displacing prior state before proof is
  the shape the staging change closed.
- Verify's expected-count assertion still reads through the configured
  root: it is an output line, not a write, and the record-and-publish
  binding is what the P1 guarded.

## 2026-12-16 — delete ownership: full container IDs, staged kubeconfig publishes (review P1 × 2 + simplicity, tenth pass)

**Status:** Landed  **Commits:** 8b4a26a, a6c3c38, 1d008c3 (round run_00mxpn2lpk_564825c62569's implement pass, main fix-forward; closes the two P1s the landing round's review gate raised against a05ac3b..ed731d0)

### What
- **The ownership lookups and the verified removal use full container
  IDs** (8b4a26a). Both lookups the delete flow trusts — the
  control-plane identity and the verified deletion's node-container
  selection — ran `docker ps --format {{.ID}}` without `--no-trunc`, so
  the docker CLI printed its 12-character prefix form, and the verified
  removal compared and removed by those prefixes: the CLI resolves a
  prefix to whichever container matches, so the removal was never
  actually bound to the exact container the proof verified. Both
  lookups now pass `--no-trunc`, and the verified boundary fails closed
  on any ID that is not a full 64-hex one — a truncated verified
  binding (a record written by an older kind-ocp) refuses before any
  docker call runs, a truncated selection line refuses before any `rm`
  runs, and prior short bindings are never prefix-matched (the proof's
  full-vs-short comparison refuses as a mismatch). The probe paths
  share the lookup and get full IDs too.
- **The candidate's kubeconfig is staged, never cached unproven**
  (a6c3c38). Create's reconcile, verify's export, and the `kubeconfig`
  command's re-export all wrote the same-named live candidate's
  kubeconfig into the recorded cluster's cache before any identity
  check ran; kind's merge replaces the same-name entries, so a foreign
  candidate displaced the recorded cluster's endpoint, and once that
  candidate disappeared the empty-daemon cleanup read its dead endpoint
  as "genuinely gone" and erased the records of the cluster that still
  answers elsewhere — exactly the wrong-context gap this round exists
  to close. Create and verify now hand the provider a staging path
  outside the state tree (a private per-cluster subdirectory of a
  fresh temp dir), read every identity through the staged file, and
  publish the bytes into the cache only after the record's identity
  checks approve them — through one new gate,
  `state.Store.PublishKubeconfig` (source re-verified private,
  destination preflighted, exclusive-create temp-and-rename copy). A
  refused create no longer rewrites the record either: the pending
  marker is written up front only on the fresh path, where no earlier
  record exists to preserve; on reuse the first write is the bound
  pending record at the bind step, so every reuse refusal leaves the
  record exactly as it was. The `kubeconfig` command's re-export
  refuses outright when the record is bound to a control-plane
  container the live cluster does not carry.
- **The scratch handoff is allocated only for `--recover`** (1d008c3,
  the review's simplicity note). The verified removal removes
  containers by ID and reads no kubeconfig, so the plain run's
  per-run temp-dir allocation had no consumer; only the recovery
  path — kind's own name-only delete, which attempts its kubeconfig
  work against the path it is handed — needs it. The plain run now
  hands the provider no path at all, and the handoff rationales that
  repeated across the provider's Delete doc and the deletion loop are
  trimmed to one statement each.

### How
- `internal/provider/kind`: `--no-trunc` on `nodeContainerIDs` and the
  shared `controlPlaneContainerID` helper; `isFullContainerID` (64
  lowercase hex) and the two fail-closed checks in `deleteVerified`;
  the Delete doc's handoff text trimmed and the full-ID contract
  recorded in `provider.Provisioner.Delete`/`ControlPlaneContainerID`.
- `kindocp`: `createCluster` and `verifyCluster` stage under
  `kind-ocp-{create,verify}-staging-*/<cluster>/kubeconfig` (the
  per-cluster subdirectory keeps the staged path attributable and
  pre-empts kind's 0755 parent creation), publish after the bind step
  and after `checkRecordIdentity` respectively; the pending write
  moved behind the `created` flag; `Kubeconfig`'s re-export branch
  gained the container-binding refusal. Verify's cache write preflight
  still runs before any provider call (an unsafe existing cache refuses
  without an export), and the cross-cluster check still reads the
  published cache path, now set only after the identity checks pass.
- `internal/state`: `PublishKubeconfig`, the single path by which
  provider output becomes tree content.

### Testing / verification (observed)
- The demanded fake-provider regression,
  `TestUnprovenCandidatesNeverTouchTheRecordedCache`, walks the whole
  chain: a foreign same-named candidate (serving the recorded UID, the
  worst case) refuses create at the bind step and fails verify's
  instance-id check with the original cache and record intact, and the
  subsequent plain delete over the now-empty daemon still refuses
  because the untouched cache still names a live endpoint; the
  `kubeconfig` re-export refuses and leaves no cache behind; two
  positive controls pin that a matching reuse and a matching verify do
  publish the staged bytes at 0600.
- Discrimination, by overlaying the pre-fix shapes back in: with
  `Create` writing straight into the cache, the create subtest fails
  exactly as the review described — the refusal leaves the foreign
  candidate's kubeconfig in the cache; with verify's export aimed at
  the cache, the verify subtest fails the same way. Both overlays were
  reverted; the committed tree carries none.
- `internal/provider/kind`: `TestControlPlaneContainerID` and
  `TestDeleteWithAVerifiedTarget` pin `--no-trunc` in both lookups'
  argv and use realistic 64-hex IDs; new subtests refuse a truncated
  verified binding (no docker call at all) and a truncated selection
  line (no rm). `TestDeleteProvesOwnership`'s malformed-cache subtests
  now pin the plain run's no-handoff shape, and a new recover subtest
  keeps `assertScratchHandoff` honest.
- Gates on the committed tree: `go test -count=1 ./...` exit 0 (44
  packages ok, zero FAIL); `make lint` 0 issues; `go vet -tags
  integration ./...` exit 0; gofmt clean; `go mod tidy` no changes.
- Live, staggered against the parallel recipe round (the daemon listed
  0 containers before and after every run; DOCKER_HOST pinned per
  PLAN §5.1): `TestCreateDeleteLifecycleMinimal` PASS 64.3 s — a real
  create staged its kubeconfig and published it into the cache, and
  the plain delete removed the cluster through the full-ID verified
  selection with no handoff allocated — then
  `TestDeleteOutOfBandRemovalCleansRecords` and
  `TestSameNameReplacementRejected` PASS (78.4 s combined; the
  replacement test re-run verbose, PASS 53.4 s): the genuinely-gone
  cleanup still works, and the live wrong-context refusal still keeps
  the foreign cluster and the records. Nothing left behind.

### Decisions & trade-offs
- The staging path carries the cluster's name in a per-cluster
  subdirectory: it keeps every kubeconfig attributable to one cluster
  (operationally, and for the test fakes that resolve a clientset by
  path), and it is created private here because kind would create a
  missing parent 0755, which the provider's post-write check refuses.
- The `kubeconfig` command keeps its export for records it cannot
  disprove (unbound, or predating the container binding): only the
  provably-foreign shape (bound record, mismatching live container)
  refuses. Unmanaged clusters keep today's export — that command's
  documented purpose — but verify no longer caches anything for them:
  the export is staged and no record ever approves a publish.
- Scope held to the review's two P1s and its simplicity note; the
  recorded follow-ups (daemon pinning, should-10, should-6) are
  untouched.

## 2026-12-16 — delete ownership: the binding never re-established, the removal never resolves a name (review P1 × 2, ninth pass)

**Status:** Landed  **Commits:** 712cc18, c5dce0f (round run_00mxpab6j1_8ed2146eae6e's implement pass, main fix-forward)

### What
- **Create reuse checks the container binding, never replaces it**
  (712cc18). The eighth pass bound the record to the control-plane
  container at create and let the bind step overwrite it on reuse. The
  review gate's P1: the reuse check accepts a cluster on the instance
  UID read through the kubeconfig the provider's reconcile export had
  just written from the candidate, so the UID is data the candidate
  served — the same wrong-context hole the delete fix closed — and the
  overwrite meant reuse could authorize a foreign container that plain
  delete refused, re-binding the record to it. The bind step now
  resolves the live container and compares it against the recorded
  binding on every reuse; a mismatch refuses before any layer runs,
  naming the confirm-context step and the recovery.
- **The migration path for pre-binding records is closed.** A record
  whose create predates the container binding used to gain it on the
  next create. It now refuses the reuse (and the plain delete's
  refusal stopped pointing at re-running create): only candidate-served
  data could vouch for the container, so the only safe fallback is
  explicit recovery after confirming the Docker context — `--recover`,
  then re-create.
- **The verified target rides through the destructive call itself**
  (c5dce0f). Until c5dce0f the deletion loop compared the verified
  container, then handed kind a name; kind's own delete lists the nodes
  by kind's labels and removes them by their mutable container name, so
  a same-name replacement created after the caller's recheck was
  removed and the records erased behind the proof. The review gate's
  second P1. `provider.Provisioner.Delete` now takes the expected full
  container ID: the verified path selects the cluster's node containers
  as immutable IDs in one `docker ps -a`, refuses with
  `provider.ErrTargetReplaced` unless the verified container is among
  them, and removes exactly those IDs with `docker rm -f -v` (kind's
  own node-removal command) — no name is resolved between the
  validation and the removal. The name-only path (expected ID empty,
  `--recover`) keeps kind's own delete unchanged; the caller-side
  re-resolve recheck is gone, subsumed by the selection's validation.
  The verified path runs nothing kubeconfig-shaped at all: kind's
  kubeconfig work against the never-existing scratch path was already
  a no-op.

### How
- The reuse comparison lives at the bind step (the last read before the
  record is rewritten), the same place the mid-run instance comparison
  already lived: a container swapped between the reuse check and the
  bind step is caught there, and the refusal leaves the pending record
  with the original bindings.
- The kind provider's selection is one `docker ps -a --filter
  label=io.x-k8s.kind.cluster=<name> --format {{.ID}}`; an empty
  selection is the missing-cluster no-op, and the expected-ID
  membership check is the same `{{.ID}}` output the proof's
  role-filtered lookup recorded, so both sides of the comparison are
  the runtime's own full ID.
- `kindocp.Delete` maps `provider.ErrTargetReplaced` to the
  re-run-or-`--recover` refusal (plain error, so the CLI's
  `ErrUnproven`-keyed hint composition is unchanged); every other
  provider error surfaces as-is with the partial-progress slice.

### Decisions & trade-offs
- The caller-side recheck was removed rather than kept beside the
  provider's validation: two lookups with a race between them buy
  nothing over one selection that both validates and supplies the
  removal set (the review's own simplicity note).
- Pre-d0fc3e1 records refuse the plain delete and the create reuse
  once, with the remedy named — the deliberate one-time migration cost
  the eighth pass documented now runs the other way: the silent
  re-bind was the unsafe half.
- Scoping unchanged from the eighth pass: the selection removes every
  same-label container (kind's own removal set), an attacker with
  Docker access to the daemon hosting the recorded container remains
  out of scope, and multi-control-plane candidates still fail closed
  through the proof's first-line comparison.

### Testing / verification
- Regressions demanded by the review: `TestCreateBindsTheControlPlaneContainer`
  gained "a reconcile refuses to re-bind a record that predates the
  binding" and "reuse over a foreign container keeps the recorded
  binding and still refuses plain delete" (the matching-UID foreign
  container refuses before any layer runs, the record keeps its
  original binding, and the follow-up plain delete still refuses with
  the container mismatch). `TestSameNameReplacementRejected`'s and the
  bind-time-replacement seeds now carry the container binding.
- P1#2 coverage at both levels: the kindocp mid-run swap subtest now
  proves the verified target rode through (its handoff record carries
  the container the proof verified) and stops inside the provider's
  deletion; `TestDeleteWithAVerifiedTarget` (kind provider, docker
  recorder, no daemon) pins the argv — one label-filtered `ps -a` then
  one `rm -f -v` carrying only IDs, never names — plus the
  replacement-after-verification refusal (no rm runs), the empty
  selection no-op, and the cancelled-context guard.
- Discrimination observed for both fixes, by overlaying the pre-fix
  code back in and restoring from a copy: with the reuse comparisons
  overlaid out, exactly the two new subtests fail as reuse succeeding
  (`<nil>`) over the foreign container and the legacy record; with the
  caller discarding the verified target, the mid-run swap subtest
  fails as `[p-1 p-2]` deleted behind the proof; with the provider's
  membership check overlaid out, the provider subtest fails as the
  replacement's containers actually `rm`'d. The committed tree carries
  no overlay remnants (grep DISCRIMINATION empty).
- Gates on the committed tree: `go test -count=1 ./...` — 44 packages
  ok, zero FAIL; `make lint` 0 issues; `go vet -tags integration` on
  the integration tree clean; gofmt clean; `go mod tidy` no changes.
- Live, staggered against the parallel recipe round (0 containers
  before the run; the one `kind-ocp-1` container present afterward
  came up after the run ended and is that round's): `TestCreateDeleteLifecycleMinimal`
  PASS 62.95 s — the real create bound both identities and the plain
  delete removed the cluster through the new ID-based selection — plus
  `TestDeleteOutOfBandRemovalCleansRecords` 25.05 s,
  `TestSameNameReplacementRejected` 52.80 s,
  `TestInterruptedCreateReplacementRejected` 34.07 s, all PASS
  (desktop-linux socket pinned per PLAN §5.1).

### Follow-ups
- The verify gate's two non-blocking coverage notes are closed by this
  pass's shape: the unresolvable-container proof refusal keeps its
  committed subtest path through the proof's lookup error (ErrUnproven),
  and the loop's mid-run re-resolve no longer exists to cover — the
  provider's selection refusal carries it, with committed coverage at
  both levels.
- Daemon pinning for the delete flow remains the recorded follow-up
  (seventh pass); the stable-context requirement is unchanged.

## 2026-12-16 — delete ownership: the proof bound to the Docker objects it deletes (review P1 + P2, eighth pass)

**Status:** Landed  **Commits:** d0fc3e1, f8b2126 (round run_00mxpab6j1_8ed2146eae6e's implement pass, main fix-forward)

### What
- **The delete proof now binds the cluster it verifies to the Docker
  objects it deletes.** Until d0fc3e1 the proof accepted a matching
  kube-system UID from whatever endpoint the candidate's export named.
  kind derives that endpoint and CA from the candidate's own
  control-plane container — v0.33.0's `GetAPIServerEndpoint` takes the
  endpoint from the `desktop.docker.io/ports/<6443>/tcp` container
  label when present (verified in the pinned source) — so a foreign
  candidate could authenticate against its own CA, serve the recorded
  UID, and the delete would remove its containers and erase the
  records behind that answer. The UID is data the candidate serves;
  it is not a binding to what this run removes.
- `provider.Provisioner` gains `ControlPlaneContainerID`: the
  control-plane node's runtime-assigned identity (the Docker container
  ID), resolved through kind's labels in one `docker ps -a` — stopped
  containers included, because kind lists stopped clusters as
  candidates and a stopped cluster is still deletable. The probe paths
  keep their stricter running-only lookup (the helper grew an
  `allStates` flag). Docker assigns the ID at container creation;
  nothing the cluster serves can change it.
- `state.Record` gains `ControlPlaneContainerID`, bound by create
  together with the instance UID and re-bound on reuse — a record from
  before the binding gains it on the next `create` (the reuse check
  has already proven the live cluster is the recorded instance).
- The proof, per candidate and in order: record exists → instance
  bound → container bound → live container ID (from the runtime, not
  from anything the candidate exports) equals the recorded one →
  export loaded through the restricted reader → UID equals the
  recorded one. A container mismatch refuses before the export is even
  requested. A record that predates the binding refuses with the
  re-bind remedy (re-run create) and the `--recover` fallback.
- The verified container rides through to the deletion loop, which
  re-compares it before every handoff — the same
  check-before-the-destructive-step shape as the pinned-tree check —
  so a candidate replaced mid-run (after its proof, or between one
  deletion and the next) stops the run instead of being deleted by
  name behind the proof. `--recover` carries no verified target and
  skips the re-check, keeping its contract: it waives the whole proof.
- **P2 from the same review:** the restricted reader's load failures
  carry a fixed diagnostic (`the file does not parse as a kubeconfig;
  its content is untrusted and is not quoted`) instead of the
  decoder's words — `clientcmd.LoadFromFile`'s duplicate-name
  conversion error prints every colliding entry whole, credentials
  included, and that error rode the `ErrUnproven` wrapper the CLI
  prints.

### Why
The review of 7be660d (P1): the restricted reader closed
credential resolution, but the delete proof still trusted an endpoint
and CA supplied through the candidate — the UID it verified was not
necessarily from the Docker cluster it deletes. The demanded binding:
an immutable Docker identity recorded at create, carried through the
handoff, never URL validation or a matching API response alone. The
P2: the load-failure path contradicted the reader's own
names-not-values invariant (the verify gate's scratch repro measured
2911 bytes of spew for a minimal duplicate-name export).

### How
- `internal/provider/kind`: `ControlPlaneContainerID` (public method)
  and the `allStates` flag on the shared lookup helper; the
  empty-answer error now names the cluster without claiming it was
  running.
- `kindocp`: the create bind step reads the container ID after the
  instance UID and writes both in one record rewrite (a failure there
  leaves the pending record unbound — the existing recover shape);
  `proveOwnership` returns the verified-target map the loop
  re-compares; every refusal keeps the `ErrUnproven` wrapper, so the
  CLI's hint composition is unchanged.
- Docs: PLAN §3.4 (the record's fields, the create binding, the
  two-identity proof, the carried target), troubleshooting.md
  (recovery path 4 names the container mismatch and the pre-binding
  record), the delete command's long help.
- The in-test provisioners implement the new method: the kindocp fake
  (a `controlPlaneIDs` map plus a serve hook for the mid-run swap
  test), the CLI fake, the publicapi smoke provisioners, the examples
  stub. `seedManagedRecord` plants the matching container ID.

### Testing / verification (observed)
- Discrimination, both fixes. Container comparisons overlaid out (the
  pre-fix shape): the new subtests fail exactly in the review's shape
  — `Delete over a foreign control-plane container = <nil>` (the
  candidate was deleted behind its matching UID) and `Delete with a
  mid-run swap = ([p-1 p-2], <nil>)` (the replacement deleted behind
  the proof). Old load-error wrapping overlaid back in: the
  duplicate-name error prints `super-secret-duplicate-token` verbatim
  at both the kube level and inside Delete's refusal. With the fixes,
  all pass.
- New coverage: kindocp — a matching UID over a foreign
  control-plane container refuses (`ErrUnproven`, wrong-context +
  `--recover` remedies, nothing deleted, records intact, no export
  requested); a pre-binding record refuses with the re-bind remedy and
  `--recover` still removes both halves; a mid-run swap stops at its
  handoff (partial progress reported, tree kept); create binds both
  identities, and a reconcile re-binds a pre-binding record.
  internal/kube — duplicate-name and binary-garbage exports refuse
  with the fixed diagnostic and the planted credential absent.
  internal/provider/kind — the lookup argv (`ps -a`, kind's labels,
  `{{.ID}}`), the empty-answer error naming the cluster, a cancelled
  context starting no lookup.
- `go test -count=1 ./...` exit 0 (44 packages ok); `make lint` 0
  issues; `go vet -tags integration ./...` clean; gofmt clean.
- Live daemon, staggered against the parallel recipe round (0
  containers before and after, desktop-linux): `TestCreateDeleteLifecycleMinimal`
  (61 s) and `TestDeleteOutOfBandRemovalCleansRecords` (26 s) — the
  plain delete proved ownership through the real container ID and the
  real kind export, and the genuinely-gone cleanup still works;
  `TestSameNameReplacementRejected` (53 s) and
  `TestInterruptedCreateReplacementRejected` (33 s) — the
  replacement-hazard refusals and the `--recover` removals hold with
  the container comparison live. All PASS.

### Follow-ups
- Records created before d0fc3e1 refuse the plain delete once (their
  container binding is missing); the refusal names the one-command
  remedy (re-run create to re-bind), and `--recover` removes both
  halves for clusters that are being dismantled anyway.
- The daemon-pinning follow-up recorded in the seventh pass stays
  open: the proof assumes the selected daemon stays selected
  (PLAN §3.4 states the stable-context requirement).


## 2026-12-16 — delete ownership: the proof's export loaded as untrusted data (security High, seventh pass)

**Status:** Landed  **Commits:** this change (round run_00mxpab6j1_8ed2146eae6e's implement pass, main fix-forward)

### What
- **The delete proof no longer loads the candidate's exported
  kubeconfig as trusted client-go configuration.** Until d942718,
  `candidateInstanceID` exported the candidate's kubeconfig and read
  its identity through `kube.NewClientset` — the full
  `clientcmd.BuildConfigFromFlags` path, which resolves credentials: an
  `exec` credential plugin, a `tokenFile`/`client-certificate`/
  `client-key` file reference, or an `auth-provider` in the export
  executed, read, or dialed on the machine running kind-ocp before the
  UID comparison refused the delete. The export is foreign data — kind
  v0.33.0 reads `/etc/kubernetes/admin.conf` from the selected
  control-plane node and preserves its user fields (verified in the
  pinned source), so a candidate on the wrong daemon controlled all of
  them.
- `internal/kube`: `NewRestrictedClientset` — the proof's loader. It
  applies the same private-file bar, parses the file as raw data
  (`clientcmd.LoadFromFile`, no credential resolution), resolves the
  current context's cluster and user, refuses every field outside the
  shape kind's export writes, and builds the `rest.Config` by hand from
  only the accepted fields: the https server endpoint, the embedded
  `certificate-authority-data`, and the embedded
  `client-certificate-data`/`client-key-data`. The clientset reuses the
  no-redirect HTTP client, so the proof's GET cannot be re-sent to a
  target a redirect chose. The refused field is named; its value is not
  (a refused field can carry a credential).
- `kindocp`: `Client.proofClientset` — a second clientset seam whose
  production default is the restricted reader; `clientset` keeps the
  create/verify paths, which load caller-owned state kubeconfigs.
- Test fixtures: the CLI and publicapi fake API servers now serve over
  TLS and hand out the exact kind shape (https server, embedded CA,
  embedded client pair) instead of a plain-HTTP kubeconfig with an
  empty user. The restricted reader refuses that old shape, correctly:
  kind never writes it.
- P2 from the review of d942718: the probe's docs and the
  `EndpointAnswered` comment say "one RoundTrip, no redirects" instead
  of implying exactly one transmission (the standard transport may
  retry an idempotent request after certain connection errors).

### Why
The security review of d942718 (High): a candidate on the wrong Docker
daemon could cause execution on the machine running kind-ocp before
the ownership check refuses. kind's export preserves admin.conf's user
fields, and client-go v0.37.4 accepts exec credential plugins by
default and reads referenced host token files while building the REST
config — before any UID comparison.

### How
- `restrictedConfigFrom` validates the current context's entries field
  by field: context (exists, no namespace, no extensions), cluster
  (https server with a host, no insecure-skip-tls-verify, no
  tls-server-name, no proxy-url, no disable-compression, no
  extensions, no certificate-authority file reference,
  certificate-authority-data required), user (no exec, no
  auth-provider, no token or tokenFile, no basic auth, no
  impersonation, no extensions, no client-certificate/client-key file
  references, embedded pair required). Entries the current context does
  not name are inert bytes and are never resolved, so they are not
  validated either.
- The refusal rides the existing `ErrUnproven` wrapper ("reading the
  identity of p-1 through the kubeconfig the provider exported for it
  failed: …; nothing was deleted; re-run delete with --recover …"), so
  the CLI's hint composition is unchanged.

### Testing / verification (observed)
- Discrimination: a scratch probe against unmodified HEAD ran
  `/usr/bin/touch` through the export's exec plugin — the command
  executed and answered, client-go rejecting only its output version
  (the High finding reproduces); with the fix the same shape refuses
  at load and the sentinel never exists. Overlaying the trusted loader
  back in (one-line wiring swap), the four committed hostile-shape
  subtests fail exactly there: exec and tokenFile delete the cluster
  behind hostile data, proxy-url dials the candidate's proxy (1 hit),
  and insecure-skip-tls-verify refuses only through client-go's
  internal CA-versus-insecure conflict — never naming the field.
- New `kindocp/delete_proof_test.go`
  (`TestDeleteProofLoadsTheExportAsUntrustedData`, 6 subtests): the kind
  shape proves and deletes end-to-end through the real restricted
  reader against a TLS apiserver double; exec, tokenFile, proxy-url,
  and insecure-skip-tls-verify exports each refuse with `ErrUnproven`,
  nothing deleted, records intact, no request reaching the double (and
  no dial through the proxy), the exec plugin's sentinel absent;
  `--recover` deletes without ever requesting the export.
- New `internal/kube/restricted_test.go`: the kind shape accepted and
  the kube-system UID read through it (exactly 1 request); a 23-row
  refusal table (exec, auth-provider, token, tokenFile, cert/key file
  references, missing pair, basic auth, impersonation, insecure, CA
  file reference, missing CA data, proxy-url, tls-server-name,
  disable-compression, extensions, namespace, absent/unknown current
  context, missing cluster/user, plain-http server) asserting the field
  named, planted values not disclosed, and no request made; the
  private-file bar applies.
- Existing delete tests moved to the `proofClientset` seam (the fakes
  they planted were the proof's); the create-path `clientset` fakes are
  untouched.
- `go test -count=1 ./...` exit 0; `make lint` 0 issues;
  `go vet -tags integration ./...` clean; `go mod tidy` no changes;
  gofmt clean.
- Live daemon, staggered against the parallel recipe round (0
  containers before and after): `TestCreateDeleteLifecycleMinimal`
  (56 s) and `TestDeleteOutOfBandRemovalCleansRecords` (26 s) both
  PASS — the plain delete proved ownership through the real kind export
  (the restricted reader accepted it, read the UID over TLS, matched,
  deleted), and the genuinely-gone cleanup still works.

### Follow-ups
- The security review's advisories, both accepted as documented
  behavior without code change: the empty-daemon probe also honors exec
  and file references, but its input is the caller's own state tree,
  not newly imported foreign data; and the delete flow requires the
  Docker context/daemon to stay selected between proof and deletion
  (kind's subprocesses resolve it independently) — daemon pinning for
  the operation stays a possible follow-up.

## 2026-12-16 — delete ownership: the probe's single request, no redirect machinery (review P1, sixth pass)

**Status:** Landed  **Commits:** this change (round run_00mxpab6j1_8ed2146eae6e's implement pass, main fix-forward)

### What
- **The liveness probe sends one request and owns no redirect
  machinery.** The fifth pass's probe ran an `http.Client` with
  `CheckRedirect` = `http.ErrUseLastResponse`. `Client.do` parses a
  redirect's `Location` before it runs any `CheckRedirect` hook, so a
  307 with an unparseable Location made the Client close the response
  it already held and return an error — the probe read `(false, nil)`
  and the empty-daemon path erased the records of a live endpoint.
  `kube.EndpointAnswered` now builds the transport with
  `rest.TransportFor` (the same TLS, auth, and proxy wiring the
  kubeconfig's own client-go stack produces) and issues one
  context-bounded `RoundTrip`: a 3xx arrives as any other answer,
  nothing parses its Location, and the probe's bound (10 s, package
  var) rides the request context — dial, TLS handshake, and the wait
  for headers alike. The request URL is normalized by
  `rest.DefaultServerUrlFor`, client-go's own server-URL
  normalization, never the raw `cfg.Host`. Verdicts are unchanged:
  headers received is the whole answer taxonomy, caller cancellation
  stays the separate fail-closed branch, and every kept check
  (valid-307 no-follow, closed port, untrusted-TLS dead, hung
  endpoint bounded, cancellation as `context.Canceled`) passes
  unmodified.
- P2: the 401/403 empty-daemon subtest's comments no longer claim the
  fixture uses TLS and `kube.NewClientset` — it is plain httptest
  HTTP and `Delete` probes through `kube.EndpointAnswered` directly.

### Why
The review gate at ba0fc35 traced the installed Go source
(net/http/client.go: the redirect hop parses `Location` at the top of
the loop, before `checkRedirect` runs) and found the one answer shape
that still escaped: a final HTTP response whose redirect metadata
cannot be parsed became a transport error, reading a live endpoint
dead. The direction is structural again — stop owning redirect
decisions at all; a bare RoundTrip cannot follow, refuse, or trip on a
redirect.

### How
- `EndpointAnswered` builds `cfg` through `RESTConfig` (unchanged),
  then `rest.TransportFor(cfg)` and `rest.DefaultServerUrlFor(cfg)`;
  the GET runs under `context.WithTimeout(ctx, probeTimeout)` through
  `transport.RoundTrip`. A RoundTrip error returns the caller's
  `ctx.Err()` when the caller left (fail closed) and dead otherwise —
  same rule as before, now covering the probe's own deadline too.

### Testing / verification (observed)
- `go test -count=1 ./...` exit 0 (44 packages); `make lint` 0 issues;
  `go vet -tags integration ./...` clean; `go mod tidy` no changes.
- Discrimination: with ba0fc35's `internal/kube/kube.go` overlaid on
  this tree, exactly the two new subtests fail in the review's shape —
  `TestEndpointAnsweredPinsTheRealTransport/a_redirect_whose_Location_cannot_be_parsed_is_an_answer`
  returns `(false, <nil>)` against a live endpoint, and
  `TestDeleteProvesOwnership/an_answer_whose_redirect_Location_cannot_be_parsed_still_keeps_the_records`
  sees `Delete` succeed as `([], <nil>)` with the records erased; with
  the fix both pass and every kept subtest passes under the overlay
  too.
- The kube-level subtest also pins exactly one request reaching the
  endpoint (no redirect hop exists to send a second).

## 2026-12-16 — delete ownership: header-receipt liveness and the pre-handoff pin check (review P1, fifth pass)

**Status:** Landed  **Commits:** this change (round run_00mxpab6j1_8ed2146eae6e's implement pass, main fix-forward)

### What
- **The empty-daemon probe judges liveness by receipt of HTTP response
  headers, not by typed client decoding.** `kube.IsAPIAnswer`
  classified the error a client-go read returned, and two real answer
  shapes do not surface as `apierrors.StatusError`: a 403 whose body
  dies mid-transmission (client-go fails reading the body) and a 200
  whose body nothing could decode (client-go surfaces the decode
  error). Both read as "no answer", so the records were erased while
  the endpoint was live — the review gate reproduced both through a
  real TLS endpoint. `kube.EndpointAnswered` replaces the classifier:
  one bounded GET through the kubeconfig's own client-go transport,
  no redirects followed (a 3xx is the recorded endpoint's own
  answer), body closed without reading it — receipt of headers is the
  entire verdict. Connection refused, no route, a failed TLS
  handshake, and silence past the probe's own bound still read dead;
  caller cancellation stays a separate fail-closed branch. No UID is
  read through the state kubeconfig at all anymore, so no answer's
  content can flip the verdict.
- **A read-only pin check gates every destructive handoff.** The
  scratch handoff removed the tree write that implicitly re-verified
  the pin before `prov.Delete`, so a state root replaced during the
  proof's UID read was discovered only at cleanup — after the
  clusters were already deleted (the review gate's probe deleted p-1
  before the refusal; d3bf300 stopped before deleting anything).
  `Removal.CheckPinned` re-checks the held directory identity and the
  configured resolution, creating and reading nothing, and `Delete`
  calls it immediately before each `prov.Delete` — plain runs and
  `--recover` alike, so a swap mid-proof or between two handoffs
  stops the run with zero (or no further) provider calls.
- P2: stale comments removed — the orphaned doc lines naming the
  retired `TestDeleteCyclicCacheRefusesWhole` in the integration
  test, the "kind reads and rewrites it" framing and "write preflight"
  wording in kindocp tests (the cache preflight is metadata-only and
  kind never sees the package-owned cache), and `fakeKindKubeconfig`'s
  "preflight's decode accepts" description (nothing decodes the cache
  anymore).

### Why
The review gate re-reviewed the whole delete flow at 2b39c2e and
reproduced two P1s independently: a trusted-CA TLS endpoint answering
403-with-truncated-body or 200-with-undecodable-JSON erased the
records (both errors escape the StatusError taxonomy the classifier
maintained), and a state root swapped during the proof's UID read
reached the provider delete before any pin check noticed. The
reviewer's direction is structural in both cases: stop maintaining an
error taxonomy — the headers themselves are the evidence — and check
the pin *before* the destructive handoff, not only at cleanup.

### How
- `internal/kube.EndpointAnswered(ctx, kubeconfigPath)` builds the
  client from `rest.HTTPClientFor` (the kubeconfig's own TLS, auth,
  and proxy wiring), overrides `Timeout` (10 s, package var so the
  pinned test shortens it) and `CheckRedirect`
  (`http.ErrUseLastResponse`), and GETs `cfg.Host`. Any response
  closes the body and answers; a request error returns the caller's
  `ctx.Err()` when the caller left (fail closed) and dead otherwise;
  a kubeconfig that cannot produce a request reads dead, matching the
  documented "absent, unverifiable" rule.
- `kindocp.refuseWhenRecordedClustersLive` probes each recorded
  cluster's verified kubeconfig with it (sorted order, first refusal
  short-circuits, plain error with the wrong-context remedy);
  `Removal.CheckPinned` composes `requirePinnedRoot` (held-handle
  identity) with `requirePinnedResolution` (configured resolution)
  and sits at the top of `Delete`'s candidate loop.

### Testing / verification (observed)
- `go test -count=1 ./...` exit 0; `make lint` 0 issues;
  `go vet -tags integration ./test/integration/...` clean.
- Discrimination: with 2b39c2e's `kindocp.go`, `internal/kube/kube.go`,
  and `internal/kube/kube_test.go` overlaid on this tree, exactly the
  new tests fail in the review's shapes — the truncated-403 answer
  and the 200-garbage answer erase the records (want refusal), and
  both pre-handoff pin tests delete clusters before refusing; with
  the fix all pass.
- `TestEndpointAnsweredPinsTheRealTransport` pins eight verdicts
  through the real transport: decoded Status 403, truncated 403 over
  trusted-CA TLS, undecodable 200, an unfollowed 307 (target never
  hit), refused connection, untrusted-TLS handshake (dead — the
  documented residual), a hung endpoint dead within the shortened
  bound, and caller cancellation as `context.Canceled`.
- kindocp: the empty-daemon subtests now drive real local endpoints
  through real kubeconfigs (the clientset override can no longer
  fake an answer — the probe bypasses it): 200-garbage keeps records,
  foreign-UID 200 keeps records (no identity is read), 401/403 keep
  records, truncated 403 keeps records, closed port cleans up,
  damaged record + dead cache cleans up, damaged record + answering
  cache refuses, cancellation mid-probe keeps records with the
  context error, sorted-order refusal names p-10. The old
  clientset-override "does not answer still cleans up" subtest is
  subsumed by the real-transport closed-port one and removed.
  `TestDeleteRefusesReplacedStateRootBeforeTheHandoff` (plain; the
  swap lands during the proof's export, asserts zero provider calls)
  and `TestDeleteRecoverRefusesReplacedStateRootBetweenHandoffs`
  (recover; the swap lands between two handoffs, p-2 never handed
  over) pin the new check; `TestRemovalCheckPinned` pins its five
  verdicts at the state level. The pre-existing mid-delete tests
  pass unchanged (their swap lands inside the provider call, where
  the cleanup's own re-verification still catches it).

## 2026-12-16 — delete ownership: the scratch handoff, answer-based liveness, and presence-only enumeration (review P1, fourth pass)

**Status:** Landed  **Commits:** this change (round run_00mxpab6j1_8ed2146eae6e's implement pass, main fix-forward)

### What
- **The delete handoff never touches the package-owned cache.** The
  provider's delete is handed an explicit scratch kubeconfig path in a
  fresh private temp directory (created before any deletion, removed
  after the run), whose kubeconfig file never exists: kind's own
  delete locks and reads the path it is given first, removes the nodes
  even when that work fails, and returns the saved error only
  afterwards — so a cache kind can read but not rewrite (a null-keyed
  unknown mapping, a read-only mode, a stale lock) deleted the nodes
  and then failed the run, and no read-side preflight could foretell
  the rewrite. Reading the cache's content no longer gates anything;
  the whole tree is removed on success anyway. `--recover` hands over
  the same scratch path (its contract is otherwise unchanged).
- **The cached-kubeconfig preflight is metadata-only and covers both
  modes.** One pass before any deletion refuses an existing cache
  that is not a private, caller-owned regular file (missing caches
  stay fine) — plain and `--recover` runs alike, so `--recover` keeps
  hitting that wall. `CheckKubeconfigReadable` and its
  `cachedKubeconfig` mirror are deleted, and with them the
  `go.yaml.in/yaml/v3` direct dependency the shape-parity fix
  promoted (back to indirect, same version).
- **The empty-daemon probe is answer-based, not read-based.** A 401 or
  403 from the recorded kubeconfig's endpoint is an answer —
  `kube.IsAPIAnswer` classifies the real client-go transport's errors:
  every HTTP response becomes an apierrors.StatusError (a Status body
  or an undecodable one alike), while an absent/unreachable endpoint
  fails in the transport and does not. A successful read of any UID
  still refuses; cancellation stays a separate, fail-closed branch.
- **That refusal is a plain error, not `ErrUnproven`.** `--recover`
  would erase the records without removing any cluster from the
  selected daemon, so `ErrUnproven` (whose contract is "recover
  removes exactly what these refusals protect") no longer wraps it and
  the CLI accordingly prints no `--recover` command for it; the
  refusal's own text carries the wrong-context remedy.
- **`RecordNames` enumerates by presence, not content.** Each cluster
  directory in the pinned tree counts when its private record file
  exists; the record is not decoded. A truncated record no longer
  strands a genuinely-gone tree behind a JSON error, while candidate
  ownership keeps the strict parse (`Removal.Record`), and an unsafe
  record file still refuses.
- **The dead write-path machinery is gone.** `Removal.KubeconfigPath`,
  `prepareRoot`, the `captured` flag, and fscheck's `ExclusiveRoot`
  walk option existed to let delete write into (or prepare) a tree it
  would then remove; with the scratch handoff delete writes nothing
  into the tree at all, so they are removed with their tests. Pin
  checks that remain: the up-front `RemovableRoot` verification, the
  held-handle comparison before every tree read, and `Remove()`'s
  full re-verification (resolution, identity, chain, marker).
- Docs: PLAN §3.4 rewritten for the scratch handoff (kind's kubeconfig
  work first, nodes removed even on its failure — the old text had the
  order backwards), the 401/403 answer rule, the plain-error class,
  and the presence-only enumeration; troubleshooting.md's recovery
  paths updated (no malformed-cache remedy to print; `--recover`
  never offered for the empty-daemon refusal).

### Why
The round's review gate probed three P1 failures against d3bf300: an
answering-403 endpoint was read as "no answer" and the records were
erased; a cache kind could read but not rewrite reached kind's delete,
which removed the nodes before failing the run (the read-parity mirror
could not see the rewrite coming — exact-read parity is not
rewrite-parity); and a truncated record made `RecordNames` fail, so a
genuinely-gone tree was left in place where the pre-round base cleaned
it. A P2 noted the docs' wrong ordering claim for kind's kubeconfig
work and the CLI presenting `--recover` as the empty-daemon refusal's
remedy. All four are closed by construction rather than by another
mirror: kind never sees the package-owned cache, the probe never
reads liveness off a successful UID fetch, the enumeration never
decodes, and the CLI hint now fires only where `--recover` delivers
what it promises.

### How
- `kindocp.Delete` preflights every candidate's cache metadata, runs
  the proof (plain mode), then deletes through
  `<scratch>/kubeconfig`; `Removal.CheckKubeconfig`'s missing-tree
  error wraps `fs.ErrNotExist`, so the preflight tolerates absent
  caches and absent trees without creating anything.
- `kube.IsAPIAnswer` lives beside the clientset builder that produces
  the errors it classifies; the kindocp probe consults it after
  cancellation, so a canceled run still refuses as interrupted.
- `RecordNames` walks each cluster directory through the pinned tree
  (`walkResolved`, no symlinks, no creation) and stats the record file
  through the same `CheckPrivateFile` policy `Record` enforces.

### Testing / verification (observed)
- `go test -count=1 ./...` exit 0; `make lint` 0 issues;
  `go vet -tags integration ./test/integration/...` clean.
- `TestIsAPIAnswerPinsTheRealTransport` drives `NewClientset` against
  a real local HTTP server: a decoded Status 403, an undecodable 503
  body, and a refused connection classify answer/answer/not-answer.
- kindocp: the malformed-cache subtest flips — all five shapes
  (undecodable YAML, cyclic anchor, cycle in an unknown key, alias
  bomb, null-keyed mapping) delete cleanly, and the recorded handoff
  pins the scratch path: outside the state tree, private directory
  prepared before the provider call, file absent at handoff time.
  Real-transport empty-daemon subtests: 401 and 403 refuse (plain
  error, no `ErrUnproven`, wrong-context remedy, tree intact); a
  closed port cleans up. Damaged record + dead cache cleans up;
  damaged record + answering cache refuses. `TestDeleteHandsKindAPreparedScratchDir`
  replaces the tree-ensure test (no state is created at all now).
- state: `RecordNames` enumerates a truncated record while `Record`
  still refuses it; a shared record file refuses enumeration.
- Live daemon (idle before and after, staggered against the parallel
  recipe round): `TestDeleteOverACorruptCacheHandsKindAScratchPath`
  (the rewritten round-3 repro, now planting both the cyclic anchor
  and the null-key shape) deletes cleanly with a sentinel
  `$KUBECONFIG` untouched — kind's fallback chain proves never taken;
  `TestCreateDeleteLifecycleMinimal` and
  `TestDeleteOutOfBandRemovalCleansRecords` pass (112.9 s for the
  set); `TestSameNameReplacementRejected` and
  `TestInterruptedCreateReplacementRejected` pass (87.9 s) — the
  recover path's scratch handoff live. Zero containers and no
  leaked handoff or proof temp dirs afterward.
- Environment note, not a code issue: the integration preflight
  still warns the Docker store is effectively full (25.9 GB
  reclaimable over the 16 GiB ceiling; mostly Local Volumes) —
  advisory, it gated nothing.

### Follow-ups
- Residuals that remain, now narrowed: the preflight-to-deletion
  TOCTOU window (a cache swapped between them changes only metadata
  fitness, and nothing reads it); a per-read timeout with the caller
  present still reads as dead (deliberate — the genuinely-gone
  cleanup must survive a downed original daemon).
- Remaining unchecked in PLAN §7: should-10 (stackrox test
  portability), should-6 (README recipe).

## 2026-12-16 — delete ownership: the decode mirror's shape parity (verification P1, third pass)

**Status:** Landed  **Commits:** this change (round run_00mxpab6j1_8ed2146eae6e's verify pass, main fix-forward)

### What
- `internal/provider/kind`: the `CheckKubeconfigReadable` decode
  target now carries kind v0.33.0's inline catch-all maps —
  `OtherFields map[string]any` under `yaml:",inline,omitempty"` on
  the Config, Cluster, and Context shapes, exactly where kind has
  them — and decodes with kind's own parser: the import moved from
  `gopkg.in/yaml.v3` to `go.yaml.in/yaml/v3 v3.0.4` (promoted from
  indirect to direct; no version change, no new module), the parser
  already behind kind's reader.
- Tests pin both directions. `TestCheckKubeconfigReadable` refuses
  the guard shapes (a cyclic anchor beside a kind-written kubeconfig,
  a cycle inside `clusters[0].cluster.<unknown key>`, a 30-level
  alias bomb) and accepts benign anchors, scalar aliases, and a
  valid-but-partial truncation. The kindocp malformed-cache subtest
  runs all four refusal shapes through the two-candidate scenario —
  each refusing with zero provider deletions, no `ErrUnproven`, the
  bad-cache remedy, and a remedy-delivers re-run — plus a new
  truncation subtest proving the must-not-block direction.

### Why
The round's verification falsified the previous entry's parity claim
with a live counterexample of exactly the barred class: a private,
existing cache — a valid kind kubeconfig plus `a: &x\n  b: *x` —
decoded under the mirror (which skipped unknown keys instead of
materializing them) and passed the preflight, and kind's delete
removed the node containers before failing the run with `failed to
read kubeconfig to remove KIND entry: yaml: anchor 'x' value contains
itself` — cluster gone, underreported, state tree stranded. Same
class for a 30-level alias bomb (`document contains excessive
aliasing`). Materializing unknown keys into the inline maps is what
fires the parser's cyclic-anchor and excessive-aliasing guards: the
maps are load-bearing, not round-tripping sugar. A 2x2 attribution
(the parser version crossed with the type shape, ~50 corpus shapes)
pinned the divergence on the shape — with the full shape both
parsers rejected identically, and kind's parser into the old minimal
shape still accepted the cycle.

### How
- The mirror now equals kind's read target field for field and uses
  its parser, so "reject exactly what kind's delete would fail on"
  holds by construction rather than by a probed corpus. On a kind
  bump the module graph moves both readers to one parser version,
  and the pinned guard shapes re-check the shape.
- The new integration test `TestDeleteCyclicCacheRefusesWhole`
  formalizes the live repro against a real kind-written cache — the
  seam a kind bump must re-check, now automated instead of reviewed
  by hand.

### Testing / verification (observed)
- `go test -count=1 ./...` exit 0; `make lint` 0 issues;
  `go vet -tags integration ./...` clean.
- Discrimination: with the pre-fix `kind.go` overlaid in, exactly the
  new tests fail — and in the P1 shape (the malformed subtests see
  `Delete` succeed over the cyclic cache); with the fix, all pass.
- Differential probe (the verifier's ~50-shape corpus): zero
  accept/reject divergence between the fixed mirror and kind's exact
  read shape, including the live trigger.
- Live daemon (idle before and after, staggered against the parallel
  recipe round): `TestDeleteCyclicCacheRefusesWhole` (27.3 s) PASS —
  the plain delete over the corrupted real cache refused naming the
  file and remedy with nothing deleted and the node containers
  alive, and removing the cache let the re-run delete cleanly;
  `TestCreateDeleteLifecycleMinimal` (59.3 s) and
  `TestDeleteOutOfBandRemovalCleansRecords` (25.9 s) PASS. No
  containers or proof temp dirs left behind.

### Follow-ups
- Residuals unchanged: the preflight-to-handoff TOCTOU window (a
  cache swapped between the two still hits kind's mid-delete error),
  and `--recover`'s contract (it skips the decode check and fails
  mid-deletion on kind's own error after the nodes are gone).
- Remaining unchecked in PLAN §7: should-10 (stackrox test
  portability), should-6 (README recipe).

## 2026-12-16 — delete ownership: the malformed-cache preflight (review P1, second review pass)

**Status:** Landed  **Commits:** this change (round run_00mxpab6j1_8ed2146eae6e's review pass, main fix-forward)

### What
- `internal/provider/kind`: `CheckKubeconfigReadable` reports whether
  kind's delete can read a kubeconfig file, by decoding it into a
  mirror of kind v0.33.0's own read target
  (pkg/cluster/internal/kubeconfig/internal/kubeconfig: same fields,
  same types; kind's round-trip catch-all maps omitted — a parity
  claim this round's verification falsified for cyclic-anchor and
  alias-bomb shapes; corrected by the "decode mirror's shape parity"
  entry above). A missing file reads as empty, the way kind's reader
  treats it.
- `kindocp`: the delete proof's handoff preflight decodes every
  existing cached kubeconfig with that check, after the private-file
  check and before the identity export. A private but malformed cache
  no longer reaches kind: kind's delete strips the deleted cluster's
  entries from the cached file once that cluster's nodes are already
  gone and fails the run with the read's error — the plain run
  reported the earlier candidate alone and never attempted the rest.
  The refusal is a plain error naming the file and its remedy (remove
  it; the deletion does not need the cache). `--recover` keeps its
  contract: it skips the decode check as it always skipped the proof.
- P2 qualifications from the same review: the empty-daemon refusal
  says the selected Docker daemon or context may be the wrong one (an
  answer does not prove which daemon owns the cluster, or that its
  identity matches the record) instead of asserting liveness
  elsewhere; the cancellation abort is documented as a check before
  the cleanup, not a guarantee against a cancel landing inside it.
- Docs: PLAN §3.4 (the decode preflight, the probe qualification, the
  cancellation wording), troubleshooting.md items 3/4 (the check
  before the cleanup; the malformed-cache remedy and why `--recover`
  is not it).

### Why
The review gate's P1: at a05ac3b the same cache failed the proof
before any provider deletion; the provider-view proof (79db3e1)
removed that incidental guard, and the metadata preflight (3804d0f)
did not restore it — kind v0.33.0 deleted the cluster's nodes and
only then failed on the undecodable cache, so `Client.Delete`
underreported and stranded the state tree.

### How
- The decode mirrors kind's reader rather than client-go's: kind's
  reader accepts files `clientcmd.Load` rejects (a foreign
  apiVersion, unknown keys, unvalidated user data) and rejects at
  least one shape `clientcmd.Load` accepts (duplicate YAML keys), so
  a clientcmd-based preflight would both block deletes kind completes
  and leave the dup-key shape open. Parity was probed empirically
  (14 shapes, kind's exact type vs the minimal fork: identical
  accept/reject — a corpus that missed the cyclic-anchor and
  alias-bomb shapes; see the "decode mirror's shape parity" entry
  above), and the provider unit tests pin both directions —
  including the tolerant shapes, so the check never imports clientcmd
  semantics. The go.mod pin makes the mirror a reviewed step on every
  kind bump.
- The preflight sits in `proveOwnership` between the metadata check
  and the identity export — the cache is still never the identity
  channel. A `--recover` run with a malformed cache fails
  mid-deletion on kind's own error: pre-existing recover behavior,
  unchanged by this commit.

### Testing / verification (observed)
- `TestDeleteProvesOwnership` grows 22 → 23 subtests: two proven
  candidates with a private malformed cache on p-2 — the refusal
  names the file and its remedy, wraps no `ErrUnproven`, zero
  provider deletions, both clusters and the tree intact, and removing
  the file lets the re-run delete both. The seeded fixtures
  (`seedManagedRecord`, the fake provisioner's exports) now plant
  decodable kubeconfigs; the genuinely-gone subtest plants its
  unparseable cache explicitly.
- `internal/provider/kind`: `TestCheckKubeconfigReadable` — a
  kind-written shape passes; kind-tolerant shapes (no gvk, a foreign
  apiVersion or kind, unknown top-level keys, unvalidated user data,
  JSON, an empty mapping) pass; missing and empty files pass;
  kind-rejected shapes (a scalar, a sequence, invalid YAML, tab
  indentation, duplicate keys, clusters-as-string, a user that is not
  a mapping, a server that is not a string, an undefined anchor)
  refuse.
- `internal/cli`: `TestDeleteMalformedCacheRefusesWithItsOwnRemedy` —
  the CLI output carries the refusal's own remedy and never the
  `--recover` command, the cluster survives, and no identity export
  happens (exports = 0: the refusal precedes the export).
- Discrimination (observed): with the pre-fix `kindocp.go` overlaid
  in, exactly the two new tests fail — the malformed subtest sees the
  delete "succeed" (the P1 shape); with the fix, all pass.
- Gates: `go test -count=1 ./...` exit 0; `make lint` 0 issues;
  `go vet -tags integration ./...` clean.
- Live daemon (idle before and after, staggered against the parallel
  recipe round): `TestCreateDeleteLifecycleMinimal` (59.7 s) and
  `TestDeleteOutOfBandRemovalCleansRecords` (25.3 s) PASS — the real
  kind-written cache flows through the decode preflight and deletes
  cleanly, and the genuinely-gone path is unchanged. A throwaway live
  probe (preserved at
  `$TMPDIR/scratch-verify-backup/scratch_malformed_cache_live_test.go`,
  not committed) proved both halves against the daemon: the plain
  delete over the malformed cache refused with nothing deleted and
  the node container alive, and kind's own delete on the same cache
  removed the node containers and then failed with "failed to update
  kubeconfig: failed to read kubeconfig to remove KIND entry" — the
  premise observed live. No containers or proof temp dirs left
  behind.

### Follow-ups
- Residual (recorded, unchanged): a cache swapped between the
  preflight and the handoff still hits kind's mid-delete error — the
  same TOCTOU window the review already noted for the pre-cleanup
  check.
- Remaining unchecked in PLAN §7: should-10 (stackrox test
  portability), should-6 (README recipe).

## 2026-12-16 — delete ownership: the review gate's edge cases (cancellation, partial delete, mismatch remedy)

**Status:** Landed  **Commits:** this change (round run_00mxpab6j1_8ed2146eae6e's review pass, main fix-forward)

### What
- `kindocp`: a canceled plain delete no longer erases records. The
  empty-candidates probe reads a failed identity read as
  "interrupted, not dead" once the caller's context ended
  (fail-closed with the context error, naming the record) and stops
  probing; `Delete` also refuses to run its cleanup when the context
  is done. A connection failure or per-read timeout with the caller
  still present still reads as dead, so the genuinely-gone cleanup
  is unchanged. `--recover` keeps its contract: the checks are part
  of the proof it waives.
- `kindocp`: each candidate's cached kubeconfig is preflighted as a
  handoff target before anything is deleted (the pinned read-only
  `CheckKubeconfig`; a missing cache is fine, an existing one must
  be private). The provider-view identity proof is unchanged — an
  unsafe cached kubeconfig now refuses the whole run up front instead
  of failing the first handoff after earlier candidates are already
  gone. The refusal is a plain error, not `ErrUnproven`: `--recover`
  hits the same wall at its own handoff.
- `kindocp`: the instance-mismatch refusal names both remedies:
  select the original `DOCKER_HOST` or docker context and re-run for
  the wrong-context shape, `--recover` for intentional removal.
- `internal/state`: `RecordNames` drops its final sort (os.ReadDir is
  sorted); `TestRemovalRecordNames` now exercises its cache claim with
  a recordless kubeconfig directory and a plain sibling file instead
  of a kubeconfig under an already-recorded cluster.
- Docs: PLAN §3.4 qualifies the wrong-context guarantee (the probe
  runs only beside an empty candidate list; the mixed-daemon shape
  stays out of scope; an answer proves the cluster is live through
  the kubeconfig's endpoint, never which daemon owns it) and records
  the preflight and the cancellation abort; troubleshooting.md item 3
  covers the canceled run, item 4 leads with the refusal's own
  remedy.

### Why
The round's review gate (P1 ×3): caller cancellation could bypass the
empty-daemon guard — a UID read failing solely because the parent
context ended read as "no answer", and `Remove` still erased the
records of a possibly-live cluster; a static unsafe cached kubeconfig
could turn the all-or-nothing run into a partial delete (p-1 deleted,
p-2 refused at the write preflight) where the pre-provider-view proof
had refused up front; and the mismatch refusal named wrong context as
a cause but offered only `--recover` as the action.

### How
- The probe checks `ctx.Err()` before each record and after each
  failed read: a done parent context turns the "no answer" verdict
  into an interruption refusal wrapping the context error.
- `Delete` re-checks `ctx.Err()` between the deletion loop and
  `Remove()` on the plain path only — a canceled run's remedy is a
  re-run, and the CLI already says one is safe.
- The preflight sits in the candidates proof between the
  bound-record check and the export, so it never reads identity
  through the state kubeconfig — only its writability.

### Testing / verification (observed)
- Four new/extended `TestDeleteProvesOwnership` subtests (19 → 22):
  canceled mid-probe (context error, tree and record intact, nothing
  deleted — the clientset seam cancels and serves the context error
  the way a real transport would); canceled before the cleanup (the
  proven deletion ran, tree kept); unsafe cached kubeconfig with two
  proven candidates (0600 remedy, zero provider deletions, both
  clusters and the tree intact); the mismatch subtest also asserts
  the `DOCKER_HOST` / docker context remedy.
- Discrimination (observed): with the pre-round `kindocp.go` checked
  back in, exactly those four subtests fail; with the fix, all 22
  pass.
- Gates: `go test -count=1 ./...` exit 0; `make lint` 0 issues;
  `go vet -tags integration ./...` clean.
- Live daemon (idle before and after, staggered against the parallel
  recipe round): `go test -tags integration -count=1 -run
  'TestCreateDeleteLifecycleMinimal|TestDeleteOutOfBandRemovalCleansRecords'
  ./test/integration/` PASS (86 s) — the plain delete proved through
  the provider-view export with the preflight in the path, and the
  genuinely-gone cleanup still reads dead kubeconfigs as dead. No
  proof temp dirs left in TMPDIR.

## 2026-12-16 — delete ownership: the wrong-context proof (P1 from the landing's review gate)

**Status:** Landed  **Commits:** this change (round run_00mxpab6j1_8ed2146eae6e, main fix-forward)

### What
- `kindocp`: the delete proof reads each candidate's identity through
  the provider's own view of it — `ExportKubeconfig` writes the
  candidate's kubeconfig on the selected daemon into a private temp
  directory outside the state tree, the kube-system UID is read
  through it, and the temp is removed on every path, refusal
  included. The state-tree kubeconfig stops being the identity
  channel for candidates: it can still reach the recorded cluster on
  another daemon, so a match through it proved nothing about what
  delete would remove.
- `kindocp`: the empty-candidates guard — when the selected daemon
  lists no cluster of the prefix's generated shape, a record whose
  state kubeconfig still answers refuses the run (wrapping
  `ErrUnproven`, naming the answering record and the wrong-context
  remedy) instead of letting `Remove()` erase the records while the
  clusters stay live elsewhere. The probe is answer-based: an answer
  refuses whatever UID it carries, and an absent, unverifiable,
  unparsable, or unanswered kubeconfig counts as dead, so the
  genuinely-gone cleanup keeps working — a downed original daemon
  included.
- `internal/state`: `Removal.RecordNames` — the tree-pinned records
  enumeration behind the probe (the `Record`/`CheckKubeconfig`
  precedent): sorted, records only, and a replaced root is a refusal
  instead of a silent read of whatever now sits at the pinned path.
- `internal/cli` tests: `cliFakeProvisioner.ExportKubeconfig` now
  writes the kubeconfig it claims to export — a provider that reports
  export success must have written the file, because the export is
  now the proof's identity channel (the full lifecycle CLI test reads
  the identity through it against the fake API server).
- Docs: PLAN §3.4's delete-proof paragraph, the `Delete` and
  `proveOwnership` doc comments, troubleshooting.md's recovery paths
  (the new refusal, its remedy, and when `--recover` is the wrong
  tool for it), the roadmap box checked.

### Why
The P1 the landing's review gate found: the landed proof verified the
recorded cluster instead of the cluster the provisioner would delete,
and it erased the local records when the selected daemon listed no
matching candidates. Both break must-1's bar — "the wrong context or
a same-named foreign cluster leaves both the cluster and the local
records intact".

### How
- The candidates loop keeps the record checks (exists, bound) and
  swaps the identity read: `candidateInstanceID` (export → temp →
  `clusterInstanceID` → deferred `RemoveAll`) replaces
  `CheckKubeconfig` + the state-path read.
- `proveOwnership` falls through to `refuseWhenRecordedClustersLive`
  only when the candidate list is wholly empty; the probe walks the
  sorted record names, short-circuits on the first answer, and treats
  a failed enumeration as a plain error — fail-closed, but not
  `ErrUnproven`: a tree-substitution failure is not an ownership
  question, and `--recover` would hit the same refusal.
- `DeleteOptions.Recover` skips both the candidates proof and the
  probe, keeping its contract (preflights and pinned-tree discipline
  unchanged).

### Decisions & trade-offs
- Answer-based probe, no UID comparison: the recorded kubeconfig
  reaching any live cluster means erasing the records could strand
  one; a foreign UID answering is still an answer (safe direction —
  `--recover` cleans up).
- The probe runs only when the candidate list is wholly empty: the
  mixed case is covered by the all-or-nothing candidates proof — a
  proven candidate means the selected daemon holds the recorded
  cluster, so a same-named foreign candidate refuses before any
  record is judged.
- The empty-daemon refusal names the wrong-context remedy
  (`DOCKER_HOST` / docker context), not `--recover`; the CLI keeps
  printing `--recover` on every `ErrUnproven` refusal (the recorded
  non-goal), and troubleshooting.md says when it is the wrong tool.
- The export temp holds a cluster-admin credential: a private
  `MkdirTemp` dir outside the state tree, kind's own post-export
  verification (`verifyKubeconfig`) applies unchanged, removed on
  every path; refuse, never repair.
- Daemon-liveness detection stays out of scope: a downed original
  daemon plus empty candidates still cleans records.

### Testing / verification
- `kindocp`: four new `TestDeleteProvesOwnership` subtests for the
  two holes and the probe's edges (wrong-context empty daemon keeps
  the records; answer-based refusal on a foreign UID; first offender
  named in sorted order; recover with empty candidates still erases
  the tree) plus three genuinely-gone subtests (absent kubeconfig,
  unparsable kubeconfig, unanswered kubeconfig) and the moved
  unreadable-identity seam (an export or identity read that fails
  refuses). The foreign same-named subtest is path-keyed: the state
  kubeconfig answers as the recorded instance and the exported temp
  as the foreign one, so a proof through the state kubeconfig would
  match and fail the test; it also asserts the exported credential
  and its directory are gone after the refusal.
- Discrimination check (observed): with the pre-fix `kindocp.go`
  stashed back in, exactly the four wrong-context subtests fail;
  with the fix, all 19 pass.
- `internal/state`: `TestRemovalRecordNames` (no state holds no
  records; sorted, records only — a kubeconfig without a record is a
  cache, not a recorded cluster; replaced root refuses).
- Gates (observed): `go test -count=1 ./...` green; `make lint`
  0 issues; `go vet -tags integration ./test/integration/...` clean.
- Live daemon, staggered against the parallel recipe round (its
  containers absent before the run): `go test -tags integration
  -count=1 -run 'TestCreateDeleteLifecycleMinimal|
  TestDeleteOutOfBandRemovalCleansRecords' ./test/integration/` PASS
  (84 s). The plain delete proved ownership through the provider-view
  export against the real daemon (export → UID read → match →
  delete, state cleared, a re-create after delete starts clean). The
  new `TestDeleteOutOfBandRemovalCleansRecords` removed the cluster
  out-of-band (`docker rm -f` on the node container), then the plain
  delete read the dead kubeconfig as genuinely-gone and removed the
  records: nothing deleted, tree gone, second delete a no-op.
- The wrong-context refusals stay fake-tested: no second daemon
  exists in this environment.

### Follow-ups
- Remaining unchecked in PLAN §7: should-10 (stackrox test
  portability), should-6 (README recipe).
## 2026-12-15 — atomic record.json writes (should-8)

**Status:** Landed  **Commits:** this change (round run_00mxoqyeex_30b19b5db2cb, branch review-findings-fixes)

### What
- `WriteRecord` stages the record in an exclusively created temp file
  (0600) inside the record's own directory and renames it over
  record.json — the SetExpectedClusters pattern: a reader sees the
  previous complete record or the new one, never partial JSON. The
  CheckWriteTarget preflight and its refusal semantics are unchanged;
  a failed write leaves the previous record intact and no temp file
  behind.
- Folded from the should-7 gates (no new increments opened): the
  stale `DefaultVersion` comment (P2) now states the digest rule
  should-7 enforces; check-pins' bump-guidance parenthetical (P3)
  likewise; install.sh refuses an explicitly empty `--bin-dir` (P3,
  security's new finding — the same explicitly-empty class as
  `--version`).

### Why
Review should-8: WriteRecord wrote record.json with a plain
os.WriteFile, so a crash mid-write left partial JSON — a record every
reader must then treat as corrupt, for a file create rewrites twice
per run.

### How
- WriteRecord mirrors SetExpectedClusters line for line: CreateTemp in
  dir, unconditional deferred remove, write, close, rename. The rename
  never crosses a filesystem; the final file carries the temp's 0600
  (an existing record previously kept its old mode — 0400 and 0600
  both passed the preflight; 0600 is the policy mode).
- The mid-write failure probe (state_linux_test.go) lowers RLIMIT_FSIZE
  to 8 bytes: the empty temp file is created, the record's bytes fail
  mid-write, and only the deferred remove can clean up. Verified
  empirically first: the write fails EFBIG and the Go runtime swallows
  SIGXFSZ (the process stays alive).

### Decisions & trade-offs
- The rlimit probe is Linux-only: it needs a deterministic mid-write
  failure, and RLIMIT_FSIZE gives it on Linux, while darwin's
  Setrlimit restore semantics can clobber the hard limit for the rest
  of the process. The other two probes run everywhere.
- No failure-injection seam for the rename step: within one directory,
  create and rename need identical permissions, so no black-box test
  can split them; the rlimit probe covers the write/close/rename paths
  that share the deferred remove.

### Testing / verification
- internal/state: `TestWriteRecordFailedWritePreservesRecord` (a 0500
  cluster directory injected after the preflight — the previous record
  intact and readable, no staging file, the tree still removable),
  `TestWriteRecordReplacesTheRecordAtomically` (SameFile identity
  changes, 0600 mode, complete content, no staging file),
  `TestWriteRecordMidWriteFailureLeavesNoStagingFile` (the rlimit
  probe — previous record intact, no staging file).
- Gates (observed, umask 022): `go test -count=1 ./...` green (exit 0,
  no FAIL); `make lint` 0 issues; `go vet -tags integration
  ./test/integration/...` clean; TestDeleteProvesOwnership (13
  subtests) and TestCreateEagerValidation pass unmodified.
- tools/release: `TestInstallScriptEmptyBinDirRefused` pins the new
  refusal (names the flag, fetches nothing, creates nothing — the
  run's HOME untouched).
- Live daemon (Docker, umask 022): `go test -tags integration
  -count=1 -run TestCreateDeleteLifecycleMinimal` PASS (75 s) —
  create writes the PENDING record, the rewrite lands COMPLETE, reuse
  reads it, delete proves ownership through it. The suite reclaimed my
  container; the parallel round's container untouched.

### Follow-ups
- Remaining unchecked in PLAN §7, in resume order: should-10, should-6.
- Carried over, unchanged: the 0640-seeded "group-writable kubeconfig"
  subtest name; weight-0 primary reporting before the alternates
  error; the integration cleanup swallow
  (test/integration/route_shim_test.go:125,705); security's
  future-refusal candidates (spec.httpHeaders.actions, spec.path); the
  CLI failure-hint printing `--config ''` verbatim.

## 2026-12-15 — reproducible explicitly-selected inputs (should-7)

**Status:** Landed  **Commits:** this change (round run_00mxoqyeex_30b19b5db2cb, branch review-findings-fixes)

### What
- `install.sh` refuses an explicitly empty `--version` value — an
  unquoted empty variable, a failed substitution — instead of
  silently resolving the newest release; an absent flag still
  resolves latest.
- The olm layer's version override is reproducible: two new settings,
  `crdManifestsDigest` and `olmManifestsDigest`, carry the reviewed
  sha256 digests of the release's two manifest files. A non-default
  version without both digests is refused with the remedy (the keys,
  the files they name, or dropping the override); a malformed digest
  (not 64 lowercase hex) is refused; digest settings beside the
  default version are refused too — that release keeps the compiled,
  reviewed table.
- Every fetched OLM manifest is digest-verified, whatever the
  version: `fetchRelease` verifies against the settings' effective
  table before anything is decoded or applied. The old "an overridden
  version is trusted as pinned" skip is gone.

### Why
Review should-7: explicitly selected inputs must be reproducible.
install.sh `--version ''` resolved latest (something the caller did
not ask for), and an OLM version override applied unverified bytes
with cluster-admin credentials — GitHub release assets are mutable
under a tag, and these manifests are exactly those bytes.

### How
- install.sh: the `--version` case rejects an empty `$2` before
  assigning; no separate "was set" flag needed.
- olm: `settings.validateDigests` (plan-time, pure — no fetch, no
  hashing; the bytes are compared only when fetched at apply time)
  runs inside `decodeSettings`, so must-3's plan-time validation
  covers it for free; `settings.manifestDigests` picks the effective
  table; `fetchRelease` takes the settings instead of a bare version;
  `verifyReviewedDigest` lost its version skip and keeps its
  missing-entry fail-closed.

### Decisions & trade-offs
- Digests are only valid with a non-default version: an ignored
  setting is never the answer (must-3's rule), and the default
  release already has the compiled review.
- Bare hex digests, the shape the compiled table stores and
  `sha256sum` prints — not `sha256:`-prefixed strings; the refusal
  names the shape.
- The override digests are the consumer's trust decision, like the
  image overrides: nothing re-reviews what they point at; the failure
  mode is loud (a mismatch refuses before any apply).

### Testing / verification
- tools/release: `TestInstallScriptEmptyVersionRefused` (the refusal
  names the flag, fetches nothing, installs nothing;
  absent-flag-still-resolves-latest stays pinned by the existing
  platform-mapping test). `go test ./tools/release/` green after the
  edit; the README install block is untouched.
- olm unit: decode subtests (override without digests, one digest
  only, malformed hex, digests beside the default — all refused; a
  valid override decodes); fetch subtests (an override is verified
  against its digests — correct digests decode, a wrong digest fails
  closed at the first file; the default-path and retry subtests
  re-based on the settings signature);
  `TestVerifyReviewedDigest`'s "trusted as pinned" subtest replaced
  by "a non-default version verifies against the table it is given";
  `TestApplyRejectsBadSettingsBeforeAnyWork` gains the
  override-without-digests refusal at both Apply and Verify.
- kindocp: `TestCreateEagerValidation` gains three subtests —
  override without digests and digests beside the default both fail
  create with zero provisioner calls and no state tree
  (`assertNothingStarted`); a valid override plans (the
  false-rejection guard).
- Gates (observed, umask 022): `go test -count=1 ./...` green (44
  packages); `make lint` 0 issues; `go vet -tags integration
  ./test/integration/...` clean.
- CLI proof (real binary, umask 022): both refusal configs exit 1
  with the remedy text and leave no state tree; a valid override
  plans and proceeds to provisioning (killed at 20 s; the killed run
  left no container — `delete --recover` cleared its state; the
  daemon's only container was the parallel round's, untouched).
- Live daemon (Docker, umask 022): `go test -tags integration
  -count=1 -run TestCreateWithOLMLayer` PASS (63 s) — the default
  path through the refactored `fetchRelease` creates, verifies, and
  reconciles, and the suite's settings-flow step refuses
  `version: latest` through the real create path. That step's stale
  apply-time comment corrected (the refusal has been plan-time since
  must-3); its assertion is unchanged.

### Follow-ups
- Remaining unchecked in PLAN §7, in resume order: should-8,
  should-10, should-6.
- Carried over, unchanged: the 0640-seeded "group-writable kubeconfig"
  subtest name; weight-0 primary reporting before the alternates
  error; the integration cleanup swallow
  (test/integration/route_shim_test.go:125,705); security's
  future-refusal candidates (spec.httpHeaders.actions, spec.path);
  the CLI failure-hint printing `--config ''` verbatim.

## 2026-12-15 — validate the requested feature set before provisioning (must-3)

**Status:** Landed  **Commits:** this change (round run_00mxoqyeex_30b19b5db2cb, branch review-findings-fixes)

### What
- `planClusters` rejects, before any provisioner call and before any
  state exists: (1) `layers:` sections naming no registered layer —
  the error lists every registered layer, so `layers.scc-admisson` is
  a fixable typo, not a silently ignored key; (2) invalid or unknown
  settings of *selected* layers, decoded strictly with the layer's
  defaults pre-filled; (3) compositions missing a prerequisite — the
  error names the cluster, the profile, the layer, and the missing
  layer, and states that kind-ocp never adds it.
- Two optional Layer capabilities in the layers package, mirroring
  `ImageBuildingLayer`: `SettingsValidatingLayer` (plan-time section
  validation through each layer's own Apply-time decode — one decode
  path, no duplication) and `PrerequisiteLayer` (the layers Apply
  assumes).
- The four settings-less layers that had no validator
  (config-openshift, node-labels, openshift-api-crds,
  platform-objects) implement a rejecting `ValidateSettings` — any
  key under their section is an error, generalizing the one
  monitoring (the fifth settings-less layer) already carried.
- Prerequisites declared, each edge traced to builtin.go's documented
  rationale: platform-objects, route-shim, service-ca, machine-config
  → openshift-api-crds; service-ca → scc-admission; machine-config →
  node-labels and service-ca; monitoring → olm.
- docs/reference.md's create-validation paragraph updated (plan-time
  decode, the prerequisite list).
- PLAN §7 reordered to the resume order (should-7, should-8,
  should-10, should-6 after this item).

### Why
Review must-3: unknown sections and invalid settings were silently
ignored or failed only after the cluster existed; a composition
missing a prerequisite failed mid-apply with a half-built cluster.

### How
- `validatePlanLayers` builds the Env Apply decodes from (Settings +
  LayerNames — scc-admission's decode is composition-dependent) and
  runs each selected layer's `ValidateSettings`; unselected layers'
  settings stay apply-time, per the round's non-goal.
- Each settings-bearing layer's `ValidateSettings` is its existing
  `decodeSettings` verbatim.

### Decisions & trade-offs
- **olm→node-labels is NOT a prerequisite** — the review asked to
  verify it, and the repo refutes it: the olm-only and OLM+monitoring
  integration profiles prove live that OLM schedules without the
  master label, and monitoring's proof instance pins kind's own
  control-plane label. Declaring it would have broken two passing
  integration tests. builtin.go's ordering note corrected; a unit
  subtest pins `[olm]` as a valid composition.
- machine-config's three edges kept: machineconfig_test.go states
  them as the reason full converges ("the CRD prerequisites ride the
  openshift-api-crds layer's table, the master label rides
  node-labels, and the operand pods' serving-cert secrets ride the
  service-ca layer's signer").
- "scc-admission" spelled literally in serviceca's Prerequisites
  (import cycle: scc-admission imports service-ca for its operand
  namespace).
- Layers without `SettingsValidatingLayer` keep their sections
  apply-time — the public embedding API's contract (an out-of-tree
  layer self-serves through `Env.DecodeSettings`,
  TestPublicAPILayerSettings). A first cut fail-closed on any
  settings-less layer's section and broke that contract; replaced
  with explicit rejecting validators on the four in-tree layers.

### Testing / verification
- `TestCreateEagerValidation` gains: unknown layers section (names
  the section and the registered layers); unknown setting key of a
  selected layer; invalid setting value (machine-config floating
  tag); settings-less layer with a section; null section of a
  settings-less layer accepted; missing prerequisite (monitoring
  without olm); olm plans without node-labels. Every failing subtest
  asserts zero provisioner calls and no state tree.
- `TestPlanFullProfileValidates`: the full profile — every builtin
  layer with prerequisites present — plans with realistic route-shim
  and scc-admission sections; guards the declared edges against
  typo'd names and false rejections.
- Gates (observed, umask 022): `go build ./...` clean; `go test
  -count=1 ./...` green including test/publicapi; `make lint`
  0 issues.
- CLI proof (real binary, umask 022, no Docker — plan refusals
  precede all daemon work; the parallel round's cluster untouched):
  bad-section → `layers section "scc-admisson" matches no registered
  layer (registered: …)`; bad-prereq → `profile "mo" selects layer
  "monitoring", which requires layer "olm" — add "olm" to the
  profile; kind-ocp never adds a layer you did not select`;
  bad-key → `field channel not found in type olm.settings`. No state
  directory created in any case.

### Follow-ups
- Remaining unchecked in PLAN §7, in resume order: should-7,
  should-8, should-10, should-6.
- Carried over, unchanged: the 0640-seeded "group-writable kubeconfig"
  subtest name; weight-0 primary reporting before the alternates
  error; the integration cleanup swallow
  (test/integration/route_shim_test.go:125,705); security's
  future-refusal candidates (spec.httpHeaders.actions, spec.path).
- Integration profiles were hand-audited against the declared edges
  (all pass plan-time); the tester's live gate exercises provisioning.

## 2026-12-15 — refuse what the shim cannot provide (must-2)

**Status:** Landed  **Commits:** this change (round run_00mxoqyeex_30b19b5db2cb, branch review-findings-fixes)

### What
- A Route with non-empty `spec.alternateBackends` is refused at the
  decision core, as a face refusal: `Admitted=False`, reason
  `UnsupportedAlternateBackends`, message naming the field, the
  behavior the NodePort cannot provide (splitting traffic between
  backends by weight is router behavior), and the way out (remove the
  field). No weighted routing implemented.
- Because the refusal is on the Route's face, the loop resolves it
  before any read: a standing exposure is revoked without the backend
  or domain reads, the same invariant every face refusal holds.
- The same commit pins the five must-1 P3 scenarios as
  `TestDeleteProvesOwnership` subtests (recorded under must-1's
  Testing section below).
- Boundary notes where a new reader meets them: README (before the
  quick start) and docs/reference.md#scope-and-limitations now state
  that UID injection is not SCC enforcement, a NodePort is not an
  OpenShift router (alternateBackends refused), and a rendered
  MachineConfig is never a remediated node.

### Why
Review must-2: the shim admitted a weighted Route as primary-only,
so `verify` could pass while the Route's canary split silently
dropped the alternate backends' traffic. Refusing names the
distinction instead.

### How
- `route.Spec` gains `AlternateBackends []routeBackendRef`; `To` and
  the new field share the `routeBackendRef` type (same kind/name/
  weight shape, same pointer-weight semantics). The entries are
  decoded only to count them — nothing else is ever resolved or
  fetched.
- `routeOnlyRefusal` refuses a non-empty list; an explicitly empty
  list is admitted (the API's "no alternates").

### Decisions & trade-offs
- Presence-based refusal, not weight-based: an unweighted alternate
  still splits (the CRD defaults every weight to 100), so any entry
  refuses; reading the weights would suggest a weighted split the
  shim will never implement.
- A face refusal (`routeOnlyRefusal`) over a backend-level check: no
  cluster input can change the verdict, so revocation never waits on
  a read that could fail.

### Testing / verification
- Decision level: `TestDecide` gains the 50/50 refusal, the
  unweighted-alternate refusal, and the explicitly-empty admission;
  `TestRouteOnlyRefusal` pins the face-refusal boundary both ways;
  `TestAlternateBackendsRefusalNamesTheCause` pins the message.
- Reconcile level: `TestLoopAlternateBackendsRouteIsNeverAdmitted`
  (50/50 Route: no Service created, no POST on the wire,
  Admitted=False naming the field) and
  `TestLoopAlternateBackendsRefusalRemovesTheOwnedNodePort` (an
  admitted Route edited to split loses its exposure).
- `TestDeleteProvesOwnership` grows the five pinned must-1 subtests
  (13 total).
- Unit (`go test -count=1 ./...`, umask 022) green; `make lint`
  clean; `go test ./tools/release/` green after the README edit (the
  install block's fail-closed pins are untouched).
- Live daemon exercise (`go test -tags integration -count=1 -run
  TestCreateWithRouteShimLayer`, umask 022, Docker 29.1.3): PASS
  (117 s). The rebuilt controller admits the primary-only probe
  Route (no regression) and refuses the live 50/50 Route — an
  `alternateBackends` entry pointing at a Service that never exists,
  proving the refusal needs no read — with `Admitted=False`, reason
  `UnsupportedAlternateBackends`, and no owned Service left behind.
  Observation for the test-hygiene backlog: the test's cleanup
  delete (`_, _ = client.Delete(...Recover)`) failed silently after
  the pass and left the cluster on the daemon; reclaimed by hand
  (`docker rm -f` + `docker network rm kind`) — the swallow pattern
  predates this round and the delete path is untouched by it.

### Follow-ups
- The remaining five roadmap items (must-3, should-8, should-10,
  should-7, should-6) are unchecked in PLAN §7 with their acceptance
  criteria.
- Test hygiene: the integration suite's post-test cleanup deletes
  swallow their errors (`_, _ =`), so a passing run can leave its
  cluster on the daemon (observed with this round's live run);
  failing loudly — or asserting a clean daemon after cleanup — is a
  small follow-up outside this round's scope.

## 2026-12-15 — delete proves ownership before removing anything (must-1)

**Status:** Landed  **Commits:** this change (round run_00mxoo3ykg_f4a6bd556014, branch review-findings-fixes)

### What
- `kindocp.Delete` is proof-required: a live `<prefix>-<n>` cluster is
  deleted only when its state record exists and
  `record.InstanceID` equals the live kube-system UID, read through the
  state-tree kubeconfig. Every matching cluster is proven before
  anything is deleted — the run is all-or-nothing.
- Refusals (each wrapping the new `kindocp.ErrUnproven`): no record,
  unbound record with a live cluster, unreadable identity, instance
  mismatch. A refusal deletes nothing and leaves the state tree in
  place, naming the recovery path.
- `DeleteOptions{Recover: true}` (CLI: `delete --recover`) removes
  every generated-shape cluster without the proof; the boundary,
  pinned-tree, and exact-shape rules all still hold. The CLI prints
  the pasteable `--recover` command on a refusal.
- Create's refusals whose remedy a plain delete can no longer deliver
  (unmanaged cluster, unbound record, different instance) name
  `--recover`.

### Why
Review must-1: delete removed `p-1` with no ownership record (reproduced
through the fake provider), so a developer who switched Docker contexts
could erase another context's clusters and state. create already refused
to adopt foreign clusters; delete held no such proof.

### How
- `internal/state`: two read-only, tree-pinned accessors on `Removal` —
  `Record` and `CheckKubeconfig` — so the proof pass reads only, never
  creates state (the captured-root path stays delete-pass-only).
- `kindocp`: `Delete(ctx, opts ...DeleteOptions)` — variadic, so the
  public API stays source-compatible for existing callers; candidates
  are sorted so the first-refusal message is deterministic.
- `internal/cli/delete.go`: `--recover` flag; on `ErrUnproven` prints
  `kind-ocp delete --recover <scoped flags>` (the `--config ''` pin
  included, `scopeFlags` reused).
- Integration suite: cleanups registered before create now use
  `Recover` (they exist to reclaim clusters a failed create left
  unbound — exactly what plain delete now refuses); success-path
  delete assertions stay plain and keep proving normal delete. The
  replacement-hazard tests assert the new refusals before recovering.
- Docs: PLAN §3.4, the Delete doc comment, troubleshooting.md's
  Recovery paths.

### Decisions & trade-offs
- All-or-nothing per run (PO decision at scoping): one unproven
  candidate aborts, never a partial delete.
- Proof is the record-vs-live UID comparison through the state-tree
  kubeconfig (PO decision): two same-named clusters on two daemons
  both reachable from one host can still fool it — the kubeconfig
  answers for the recorded cluster, not necessarily the listed one.
  Accepted at scoping; the wrong-context cases the review described
  (other daemon unreachable or empty) refuse correctly.
- Records whose clusters are gone still ride along with a successful
  delete's tree removal, per the scoping decision — including the
  wrong-context case where the other daemon lists nothing: records
  are then removed without any cluster being touched. Distinguishing
  that from out-of-band removal is not possible from one host.
- The variadic options shape over a breaking signature change: ~45
  call sites (integration suite, publicapi) keep compiling, and the
  safe default propagates to all of them.

### Testing / verification
- Unit (`go test -count=1 ./...`, umask 022): green, including new
  `TestDeleteProvesOwnership` (8 subtests: proven deletes, no-record,
  foreign same-named, unreadable identity, all-or-nothing,
  unbound-yields-to-recover, bound leftovers, absent-cluster records)
  and the extended pinned tests (TestCreateReadinessTimeoutKeepsCluster,
  TestDeleteExactGeneratedShapeOnly, the mid-delete refusal series,
  the CLI cleanup-command test now pasting through the refusal to the
  printed --recover command).
- The 2026-12-15 review's five non-blocking P3 scenarios, verified by
  the tester only with throwaway repros, are pinned as five more
  `TestDeleteProvesOwnership` subtests (added with the must-2
  commit): recover keeps the exact-shape filter with foreign names
  present (p-01/p-1a/p-dev-1/px-1 survive in recover mode too); proof
  is identity, not node-readiness (a NotReady node with the matching
  UID still deletes); recover still refuses a group-writable
  kubeconfig with the 0600 remedy; a bound PENDING record with a
  matching live instance deletes via plain delete (only the unbound
  shape needs --recover); the no-record refusal leaves no state
  created.
- The umask 0002 stackrox failures (should-10) reproduce exactly as
  the review described, with and without this change — that package
  is untouched; its fix is the should-10 increment.
- `make lint` clean; `go vet -tags integration ./test/integration/...`
  clean.
- Live daemon exercise (`go test -tags integration -count=1`, umask 022,
  Docker 29.1.3): `TestCreateDeleteLifecycleMinimal` (the foreign state
  root's plain delete refused with ErrUnproven and the owning root's
  delete still removed the cluster),
  `TestSameNameReplacementRejected` and
  `TestInterruptedCreateReplacementRejected` (plain deletes through the
  foreign/unbound roots refused; the `--recover` runs removed the
  clusters) — all three PASS (229 s for the set); `docker ps -aq`
  empty afterward (cleanups reclaimed everything).

### Follow-ups
- The remaining six roadmap items (must-2, must-3, should-8, should-10,
  should-7, should-6) are unchecked in PLAN §7 with their acceptance
  criteria. must-2 has since landed (above).

### Orchestrator note — measurement workflow placed (2026-12-16)
The pending `.github write blocked` question is answered with option 2
(the check-pins/cidiag precedent): the orchestrator placed the staged
file unchanged at `.github/workflows/recipe-measure.yaml` on
recipe-round. Dispatch the workflow against recipe-round, record the
five cold-run measurements (cold-create-seconds, peak-disk-kb,
assertion output) in this worklog, and leave the branch-removal step
to the orchestrator. Do not write `.github` from the node session.

### Node note — dispatch 404s until the workflow has run once (2026-12-16)
The dispatch the note prescribes is impossible as placed:
`workflow_dispatch` against recipe-round answers 404 (path, name,
and CLI all tried), because GitHub registers a dispatch-only
workflow only after it has run at least once and the file exists on
no default branch. The cited precedents do not carry over: ci.yaml
dispatched against cidiag-round works because main registers ci.yaml,
and repro-stackrox dispatched against ci-investigation only after its
push-triggered runs had registered it. Remedy, staged in
`tools/recipe-measure/workflow.yaml` and moved into
`.github/workflows/recipe-measure.yaml` by the orchestrator: the
placed copy gains a push trigger scoped to
`branches: [recipe-round]` and
`paths: [.github/workflows/recipe-measure.yaml]`, so the placement
commit itself registers the workflow and fires the five cold runs —
one deviation from the brief's "workflow_dispatch only", which stays
for post-registration retries. The trigger fires on exactly that one
commit; every later push to the branch changes other files. The
posture is unchanged: SHA-pinned actions, `contents: read`, no
secrets, ephemeral runner, nothing uploaded.
## 2026-12-16 — should-8 follow-up: the RLIMIT probe poisons the testlog

The first hosted run of the landed tree (nightly 49682070538) failed
`internal/state` in lint+unit with `testing: can't write .../testlog.txt:
file too large` printed after `PASS` — every test green, the package red.
Root cause (reproduced 3/3, each verdict confirmed by an independent
subagent): under plain `go test` the testing framework collects a
per-open/getenv log via `-test.testlogfile`, and
`TestWriteRecordMidWriteFailureLeavesNoStagingFile` lowers the
process-wide `RLIMIT_FSIZE` to 8 bytes — every testlog write in that
window returns EFBIG and fails the package. `-count=1` (no testlog) is
why local runs and the gates never caught it; the same failure then
surfaced on the cidiag PR once it merged main in (run 49737122628).

Fix: the probe now runs in a subprocess — the parent re-execs the test
binary with a guard env var and without the framework's testlog flag, so
the lowered limit poisons nothing but the child; child failures surface
through `CombinedOutput`. Repro chain verified: `go clean -testcache &&
go test ./internal/state/` now passes where it failed deterministically
before the fix, and a deliberately broken probe fails the parent with
the child's detail.
