# Pin liveness (release-tag coverage + create-time preflight)

Consumer-action wishlist item 1: consumers pin released kind-ocp tags
through `kind_ocp_version`, but a dead pinned digest surfaced as a
15-20m rollout timeout with no early warning — v0.4.2's machine-config
digest died while the v0.4.3-defaults self-test stayed green. This
topic closes both halves: create refuses fast (before provisioning),
and check-pins reports every supported release tag's pin set.

## 2026-12-17 — Increment 1 review rework, round 2: override fetch, host-pull policy, concurrent probes (round run_00mxr0lbya_3f3fcc4eb955)

**Status:** Landed on the round branch  **Commits:** this change's commit

### What
The review gate's three P1 findings on fdcf511:

- An `olm.version` override contributes its real probe targets now:
  the preflight fetches the override's own olm.yaml through Apply's
  bounded retry (`preflightFetchWindow`, 30s), verifies it against
  the settings' reviewed digest, and reads the Deployment images out
  (`overrideReleaseImages` / `deploymentImages` — containers and
  initContainers, digest-pinned refs only). A fetch failure is
  advisory (no verdict on unread bytes; Apply refetches with its own
  bounds); a digest mismatch or decode failure of verified bytes
  refuses. The compiled mirror stays the default release's target
  alone.
- Builders moved to a new `layers.HostPulledImageLayer` capability:
  the host's `docker build` pulls them with its own credential store,
  so an anonymous Unpullable is advisory there (WARN, create
  proceeds) while deployed pins keep the refusal — kind nodes pull
  anonymously. Missing refuses for both. scc-admission (its
  RegistryImages is gone — it deploys no registry image), route-shim,
  and monitoring's exporter builder moved; the full-profile probe set
  is unchanged (9 unique refs).
- The probes run concurrently with no shared budget: each is bounded
  by its own per-request timeouts, a stalled registry holds only its
  own probe, and the first conclusive refusal returns immediately
  (one error naming layer, ref, and remedy) cancelling the rest — no
  aggregate, so a confirmed failure never waits behind unrelated
  reads. `preflightBudget` is gone.

### Why
v0.45.0's manifest deploys a different operator digest than the
compiled mirror; skipping overrides left exactly that image
unchecked. A private builder pinned by digest is denied anonymously
but builds fine with the host's credentials — refusing it failed
healthy creates. And four stalled serial reads could exhaust the 60s
budget before later refs were ever requested, hiding a reachable
registry's dead pin behind an unrelated outage.

### Testing / verification
- `go test ./...` green; `go vet` clean; `make lint` 0 issues;
  TestCIContractHolds passes (no new integration tests). `-race`
  green on kindocp, olm, sccadmission, routeshim, monitoring.
- Hermetic boundary: the override-fixture test pins extraction
  (dedupe across the release's three Deployments, initContainers in,
  floating tag / configmap-registry arg / CatalogSource out,
  olm.yaml-only fetch); collection-boundary test pins the 9-ref set
  and the host-pulled flags; policy tests pin build-vs-node
  Unpullable separately; the stalled-first-ref test pins
  refusal-without-waiting and all-refs-attempted.
- Live, the reviewer's scenario: the real v0.45.0 override's preflight
  extracted `quay.io/operator-framework/olm@sha256:f228c7a6…` in 77ms
  and the production resolver classifies it Resolvable; create with
  the override installed OLM v0.45.0 (45s, 2 layers), verify all-PASS,
  delete clean.
- Live refusals: an override whose olmManifestsDigest does not match
  the fetched bytes refuses in **0.175s** (fetch+verify moved ahead of
  provisioning); a dead deploy pin (service-ca override) refuses in
  **0.513s** naming layer, digest, 404, remedy — zero containers, no
  state root on both.
- Live regression: full-profile create **3m33s** (10 layers), verify
  all-PASS, delete clean; `make check-pins` exits 0 (23.6s).

## 2026-12-17 — Increment 1 review rework: puller-true references, OLM's deployed image, no retry engine (round run_00mxr0lbya_3f3fcc4eb955)

**Status:** Landed on the round branch  **Commits:** this change's commit

### What
The review gate's five P1 findings on 3d665e6, plus its P2:

- References normalize to the pullers' spelling before the request
  URL and before deduplication (`digestcheck.CanonicalRef` /
  `parsePinned`): a name with no host means docker.io, a
  single-segment docker.io repository is an official image under
  `library/`, and docker.io's aliases (index.docker.io,
  registry-1.docker.io) are one registry. The preflight deduplicates
  on the canonical form.
- A failure of the anonymous token handshake itself classifies
  Unknown (`digestcheck.AuthError`, deliberately non-wrapping):
  before, a token-endpoint 404 read as Missing and a token-endpoint
  401/403 as Unpullable — refusals no authorized manifest request
  ever backed.
- The create-only fetcher holds no retry machinery: one bounded
  attempt per handshake step (transient failures are advisory, so a
  retry only defers the verdict). One wall-clock budget
  (`preflightBudget`, 60s) bounds the whole probe instead; refs the
  budget exhausts classify Unknown and the create proceeds.
- Cancellation during the probe is honored before the state writes:
  `Create` re-checks the context after the preflight, before
  `EnsureRoot`/`SetExpectedClusters`, so a cancelled run cannot
  rewrite the expectation verify holds clusters to.
- OLM's preflight set is what the release deploys: the operator
  image every Deployment Apply waits on (compiled mirror
  `DefaultOperatorImage`, bump-together with DefaultVersion and the
  reviewed digests), not the configmap-registry image no built-in
  target ever pulls (which stays in the staleness gate). An
  overridden release's operator image rides its own digest-verified
  manifests and contributes no probe target — nothing can read it at
  plan time.
- The staleness gate resolves the new operator pin like every other
  tree pin (existence table: 22 targets).

### Why
The probe must neither refuse healthy creates nor wave dead ones
through. A bare `golang:…@sha256:` builder override (valid Docker
syntax) was refused as malformed; `docker.io/golang@sha256:` read
unpullable because Docker Hub serves official images only under
`library/` (401 for `/v2/golang`, 200 for `/v2/library/golang`).
Token-endpoint outages manufactured refusals. Serial retries let one
stalled registry defer a confirmed dead pin's verdict for minutes.
And OLM probed an image creates never pull while the image every
rollout waits on went unchecked.

### How
- `parsePinned` implements the Docker host rule (first segment is a
  registry only with a dot, a port, or as localhost); quay.io/ghcr.io
  refs are unchanged, foreign mirror hosts stay direct-only.
- `AuthError` carries a fixed reason and no Unwrap, so the auth
  endpoint's status can never masquerade as the manifest request's.
- OLM: the default release's olm.yaml pins
  `quay.io/operator-framework/olm@sha256:4404599e…` in olm-operator,
  catalog-operator, and packageserver; the compiled mirror names it.
- Test boundary pinned by `TestCreateFullProfileProbesTheBuiltinsPins`
  (9 unique refs: configmap-registry out, operator in).

### Testing / verification
- `go test ./...` green, `make lint` 0 issues, `go vet` clean,
  TestCIContractHolds passes (no new integration tests, so no
  SHARD_N_TESTS / goTestTargets changes).
- Live: bare `golang:1.27.4-alpine@sha256:70bd…`, `docker.io/golang@…`,
  and the fully-qualified form all resolve Resolvable and share one
  canonical form; the OLM operator pin resolves live; v0.4.2's dead
  machine-config digest still classifies Missing.
- Live refusal: dead-digest `images.operator` override exits 1 in
  **2.06s** naming layer service-ca + digest + remedy, zero
  containers, no state root; a dead digest under the bare `golang:`
  alias exits 1 in **2.6s** naming scc-admission (previously the
  malformed-refusal path).
- Live end-to-end: full-profile create **3m49s** (10 layers, the
  probed operator image pulled and rolled out), verify all-PASS,
  delete clean, zero containers left.
- Live `make check-pins` exits 0 with 22 pinned digests resolving.

## 2026-12-17 — Increment 1: shared digest resolution + create preflight (round run_00mxr0lbya_3f3fcc4eb955, draft PR pending)

**Status:** Landed on the round branch  **Commits:** this increment's commit

### What
`internal/digestcheck` owns the one four-state digest resolution
(resolvable / missing / not-anonymously-pullable / unknown) over
quay.io, ghcr.io, docker.io — moved out of tools/check-pins, which now
reads it through its bounded client (the Fetcher interface). The
`layers.RegistryImageLayer` optional capability exposes each selected
layer's resolved digest-pinned registry images; `kindocp.Create`
probes their deduplicated union once per invocation, after plan
validation and the build-prerequisite probe, before the state root is
ensured and before the first cluster is provisioned. Missing or
not-anonymously-pullable refuses the create naming layer and digest;
unknown logs a warning and proceeds.

### Why
Gap (b) of the wishlist item: a dead digest's failure tax is a rollout
timeout 15-20 minutes into a create. The probe converts it to a
seconds-fast, actionable refusal. Sharing one resolution with the
staleness gate (B4) means the daily job and the create cannot disagree
about a state.

### How
- The resolution core (registry table, URL builder, anonymous token
  handshake, manifest-shape validation, four-state classification)
  moved from `tools/check-pins/existence.go` + `quaypins.go` +
  `olm.go` into `internal/digestcheck`. check-pins keeps its richer
  bounded client and its report semantics; `existence.go` shrinks to
  the gate's boundary (the pin table, the pre-fetch structural
  refusals, the report aggregation). Request sequences are unchanged.
- A host outside the three-registry table (a layer setting's mirror
  override) is read directly and anonymously: a challenge there reads
  unknown, never unpullable — the pullers complete handshakes the
  probe cannot, and a refusal would fail a create whose images pull
  fine. check-pins keeps its stricter source-policy refusal (a pin on
  a foreign registry fails the run).
- create's own bounded fetcher (`digestcheck.NewFetcher`): 15s
  per-attempt timeout, 2 fixed-backoff retries (transport errors, 429,
  5xx only — a 401/404 is deterministic), 4 MiB body cap, redirects
  refused, no Referer, fixed diagnostics that quote no upstream text.
- Probe boundary: the deployed pins plus the three builders' pinned
  builder images — 11 pins, 9 unique refs on a full-profile create
  (the three builders share one digest today; the dedup is by
  reference). The kind node image stays outside (kind fails fast on
  it) and monitoring's BundleImage stays outside (create never pulls
  it — its death would not fail a create, so probing it would refuse
  healthy creates). The OLM release assets' own operator images stay
  outside: they ride digest-verified fetched bytes, not layer
  settings.

### Decisions & trade-offs
- Deduplicated union, one resolution per unique ref: the probe cost is
  bounded by the pin set, not the cluster count. A ref shared by
  layers is reported under the first layer that names it.
- The preflight runs on pure-reuse creates too (layers redeploy on
  every apply) — same rule the build-prerequisite probe holds.
- No new integration test: a live refusal test would depend on quay.io
  answering, and a quay outage would flip it (unknown never refuses a
  create, so the assertion would fail for the wrong reason). The
  refusal path is unit-tested with a fake resolver; the live evidence
  below covers the real path.

### Testing / verification
- `go test ./...` green, `make lint` clean, `go vet ./...` clean.
- Live refusal: `kind-ocp create` with `images.operator` overridden to
  v0.4.2's dead `origin-machine-config-operator@sha256:7e136f52…`
  exits 1 in **1.2s**, names layer service-ca and the digest, and
  provisions nothing (no containers, no state root created).
- Live healthy-path probe cost: the 9-unique-ref full-profile set
  resolved against the real registries in **1.86s** (all resolvable).
- Live end-to-end: a full-profile `create --count 1` succeeded in
  4m14s with the probe in the path; `verify` all-PASS (10 layers);
  `delete` cleaned everything.

### Follow-ups
- Increment 2 (this round): check-pins covers each supported release
  tag's pin set, fail-loud — the protection for consumers already
  pinned to old tags, since the preflight only ships in future
  releases.
- Increment 3 (this round): maintenance.md and the consumer design
  record's failure-mode paragraph.
