# Per-layer image overrides through layer settings

## 2026-12-15 — integration proof of a real override (increment 2; greenfield run_00mxoqy74t_de3bc1bceaa6)

**Status:** Landed  **Commits:** this change (increment 2);
`d1809c1` (increment 1, backfilled below)

### What
Three live creates in `test/integration/image_overrides_test.go`
prove a real override reaches real workloads: a green create under a
`kubeRbacProxy` override, a red create under the machine-config
`operator` override, and a green create under the service-ca
`operator` override. Plus the two review findings fixed in
increment 1's landed code, and the PLAN increment-2 wording
re-written to the observed truth.

### Why
Increment 1 wired the override end to end but proved it only
hermetically; the roadmap item's second increment demanded a live
proof. The committed wording ("both layers' Verify passes against
them … a green rollout" in one create) was unsatisfiable as written
for the operator keys — the parent scope brief's AC-6(b)
reconciliation replaced it, and the live observations below shaped
the final text.

### How
- Each proof is its own create with its own config through the same
  raw `layers:` YAML node a consumer's config file produces
  (`layerSettings`), decoded by the layer's own `DecodeSettings`.
- Green sidecar create: full-profile create under
  `quay.io/brancz/kube-rbac-proxy:v0.23.0@sha256:5e224d8c…` (the
  tag-carrying form deliberately — the runtime's image ID strips the
  tag, live-exercising finding 1's digest-only comparison). Verifies
  every layer check under the override config, reads the pod
  templates, live pod specs and image IDs, proves the pools' rendered
  provenance still names the pinned controller, and proves the
  default-config Verify fails the `layer:machine-config` drift alone
  naming both images — through the fixed default client (the
  state-root bug the blocked pass left: the client now gets the base
  state root, not the store's per-prefix root).
- Red machine-config create: the 5.2-stream origin operator
  (`fadba34d…`) — no green fixture can exist for this key, because
  the layer's pinned-provenance bar refuses every other commit's
  rendered pool forever. Observed mode (live): the operator rolls
  out, renders a valid pool (`rendered-master-6712477…`), and the
  pool wait's provenance check refuses it by controller version
  (`e9c9c326…` vs pinned `aa5d2b3b…`) until the 15m bound expires;
  the joined error names the layer, `images.operator`, and the
  override, and the live Deployment carries the override.
- Green service-ca create: the parent brief classified the 5.2-stream
  origin operator (`af43e397…`) as a red fixture on version-coherence
  grounds. Observed live, it rolls out GREEN — the re-opened PLAN
  wording records that, and the test carries the green shape: every
  layer check passes under the override config, the operator and
  operand Deployments both carry the override, and the default-config
  Verify fails the `layer:service-ca` drift alone naming both images.
  The failure-path error naming for this layer stays hermetic (the
  override note rides every Apply wait, unit-tested) — the
  machine-config red proves the note mechanism reaches the joined
  create error live.
- The rendered-MC SHOULD (AC-1), resolved by observation: the
  override digest IS in both pools' rendered MachineConfigs — as the
  on-node kube-rbac-proxy-crio static-pod manifest
  (`/etc/kubernetes/manifests/criometricsproxy.yaml`), an ignition
  storage file under `spec.config.storage.files`, percent-encoded in
  a `data:` URL. The blocked pass's "no digest" observation was
  path-only: rendered MCs leave `spec.config.files` empty, and the
  file path matches neither "rbac" nor "brancz" — only the content
  does. The assertion lands in the true form (decode the data URL,
  require the effective reference); the six claim sites that say the
  sidecar reaches every rendered node MachineConfig
  (pins.go, machineconfig.go, reference.md ×2, design
  machine-config-operator.md ×2) stand as written. Wiring
  live-confirmed end to end: the ControllerConfig's
  `spec.images.kubeRbacProxyImage` carries the tag-carrying override.
- Cross-cluster determinism, live: the rendered names were
  byte-identical across three separate clusters
  (`rendered-master-5fad2cac…`, `rendered-worker-5c727e7b…`). Source
  proof: the pinned MCO's `pkg/controller/render/hash.go` hashes only
  `config.Spec` with a fixed salt; the spec embeds no per-cluster
  randoms (the API Service IP 10.96.0.1 and DNS 10.96.0.10 are kind
  constants, no certs/UUIDs/timestamps in the spec). The blocked
  pass's "names vary across clusters (they embed the Service IP)"
  premise was wrong — same pin and same gates do reproduce rendered
  names across runs.
- Finding fix 1 (runtime identity): `liveSidecarProblem` compares the
  digest portion only (`referenceDigest`); the pod-spec check keeps
  full-string equality. A runtime reports `repo@sha256…` with the tag
  stripped, so the previous whole-string comparison failed a
  tag-carrying override running the requested bytes.
- Finding fix 2 (provenance names the override): `provenanceProblem`
  under an operator override also names the override reference and
  the same-build requirement; both layers' Apply waits append
  `operatorOverrideNote()` so any failing wait names the configured
  override.

### Decisions & trade-offs
- Service-ca's red premise dropped on live observation, not absorbed:
  the brief's own rule ("an unexpectedly green red-create fails the
  test and re-opens the PLAN wording") fired, and the proof took the
  green shape. A fixture hunt for a genuinely red-rolling
  service-ca-operator build was rejected: every real build plausibly
  rolls green on this substrate (the operator is compatible with the
  synthetic payload), the hunt is unbounded, and the green proof is
  the stronger wiring evidence anyway.
- A deliberately-dead digest as a red service-ca fixture was
  rejected: it would prove only the note text the unit tests already
  pin, at a 15m wait cost, and violates the fixture constraint
  (anonymously pullable, probed 200).
- The fixture digests stay out of `make check-pins` (test fixtures,
  not default-create content) — parent brief AC-9.

### Testing / verification
- Live, this pass (each its own `go test` invocation, this VM):
  green sidecar PASS 5m43s (create 4m34s; earlier passing runs 5m02s
  and 4m47s — one run flaked in the monitoring layer's proof window,
  `connection refused` on the apiserver's mapped port, clean on
  re-run); red mco PASS 16m50s; green sco PASS 5m40s (create 4m20s;
  first observed green 5m04s under the red guard). Zero kindocp-it
  containers left after each run.
- Hermetic: `make test`, `make lint`, `make check-pins` green (the
  three pre-existing advisories only).
- Suite budget (recorded for the owner per the PO ruling; the
  90-minute CI integration-job cap predates this round and is not
  touched): default-path suite baseline ~34m + the three creates
  ~28m ≈ 62m projected full-suite — inside the Makefile's
  `-timeout 180m` with headroom, at or past the 90m CI cap when
  waits burn their bounds (recent nightlies already cancel there).
  Raising the cap, splitting the job, or gating the override tests
  nightly-only is an authorized-session decision.

### Follow-ups
- The monitoring-layer flake (connection refused on the apiserver's
  mapped port inside the 10m proof window) is worth watching if the
  gates hit it; one occurrence in four green-shape runs here.
- Fixture lifetime: the origin-CI digests are GC-prone; the test file
  documents the death mode (pre-pull/pull failure naming the dead
  digest) and the re-pick rule per key.

## 2026-12-15 — override mechanism + wiring (increment 1) — backfill

**Status:** Landed  **Commits:** `d1809c1`

Retroactive backfill (2026-12-15): this increment landed before the
worklog convention covered it; reconstructed from the commit, the
scope briefs, and the design records.

### What
Digest-only `images:` settings for the machine-config
(`operator`, `kubeRbacProxy`) and service-ca (`operator`) layers:
strict `DecodeSettings` validation, apply-time substitution into the
decoded assets, the pre-pull, the synthetic ClusterVersion status,
and Verify deriving the effective image. reference.md's
Configuration section documents both layers' keys.

### Why
Review P0-2's escape hatch: consumers with restricted networks or
their own registries had no way to redirect the layers' images, and a
`layers.machine-config:` section was silently ignored. Digest-only by
§3.2 policy — a drifted tag fails silently while a dead digest fails
loudly.

### How
Settings default to the compiled pins, so the default path is
byte-identical (committed assets, `SourceDigests`, check-pins
fixtures untouched). The override is the consumer's trust decision: a
`kubeRbacProxy` override bypasses the recorded brancz security
decision (§17) — documented, never a silent knob. Design details:
[design/machine-config-operator.md](../design/machine-config-operator.md)
and [design/service-serving-cert.md](../design/service-serving-cert.md).

### Testing / verification
Hermetic AC-1..AC-4 (decode refusals naming layer and key,
substitution surfaces, occurrence-count drift refusal, two-sided
verify proof) plus the default-path suite green at land time; all
three gates approved.
