# Pin liveness (release-tag coverage + create-time preflight)

Consumer-action wishlist item 1: consumers pin released kind-ocp tags
through `kind_ocp_version`, but a dead pinned digest surfaced as a
15-20m rollout timeout with no early warning — v0.4.2's machine-config
digest died while the v0.4.3-defaults self-test stayed green. This
topic closes both halves: create refuses fast (before provisioning),
and check-pins reports every supported release tag's pin set.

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
