# kind-ocp — maintenance and CI

How to bump the pinned external inputs, and the CI that guards them.
The pin table itself lives in the root README ("Defaults and pins").

## Bump and maintenance policy

- **Node image / OLM release**: change the pin (config or default), run
  `make test` and the integration suite. A node-image bump means new
  clusters — kind-ocp does not upgrade nodes in place; `delete` and
  re-create.
- **openshift/api**: bump the go.mod requirement, then `make generate`
  (regenerates the build-time pin file: commit digests and the expected
  manifest digests). The pin file and go.mod are kept in sync by test.
  A bump to a commit that renamed manifest paths (the weekly check
  reports manifests absent at the payload's commit — two paths moved
  for 4.22.22) needs `CRDSources` in `internal/layers/openshiftapicrds`
  updated to the new paths in the same edit, or `make generate` cannot
  derive the pin file. When a bump moves the module to a newer release
  cycle, also move `trackedStableChannel` in
  `tools/check-pins/cincinnati.go` to that cycle's stable minor — the
  weekly staleness check compares the pin against that channel's
  newest payload.
- **platform-objects**: `make regenerate` refetches the pinned upstream
  commits, splices between the managed markers, and records fixtures;
  review the diff like any vendored content.
- **CO catalog**: `make pin-compliance-catalog` re-derives the committed
  manifests from the pinned bundle/image digests (through a pinned crane,
  digest-verifying every read); a bump is a new bundle digest plus a
  regenerated catalog, run through the integration suite. Reassess the
  recorded GO-2026-6865 advisory at the crane pin on every crane or bundle
  bump.
- **StackRox charts (example)**: record the new version and digest from
  `https://charts.stackrox.io/index.yaml` in `examples/stackrox/chartpins`
  and run the example once.
- **Strimzi catalog (example)**: the bundle, CSV version, Kafka
  version/image, and catalog server image all live in
  `examples/strimzi/strimizipins` and move together. A bump is: resolve
  the new OperatorHub community-operators bundle digest for the
  strimzi-1.x channel head, edit `BundleImage` (and with it
  `OperatorVersion`, `KafkaVersion`, `KafkaImage` — the values the
  pinned CSV's image map carries), run `make pin-strimzi-catalog` (it
  hash-verifies the bundle against its pin, refuses non-digest image
  references, and verifies linux/amd64 and linux/arm64 before writing),
  commit the regenerated `examples/strimzi/catalog/manifests`, run
  `make test` (the generator validates the CSV's images before
  writing, but only the catalog assembly test proves the regenerated
  stream fits its ConfigMap's 1MiB bound with headroom), then
  delete and re-create the clusters before running the example — the
  install's binding gate refuses a cluster whose catalog server was
  staged from different bytes. `CatalogServerImage` is retied only when
  the OLM release moves (the operator-registry release that release's
  go.mod names); `CraneVersion` bumps alone, re-running
  `make pin-strimzi-catalog` expecting byte-identical output. The
  weekly staleness report covers the release (GitHub listing), the
  catalog server image (quay same-tag), and the crane pin; the
  bundle/Kafka digests are recorded exclusions there (digest-only,
  re-derived by the regeneration).
- **Monitoring catalog (layer)**: the bundle, CSV version, the CSV
  image digests, the Prometheus operand, the catalog server image,
  the crane pin, and the proof exporter's builder all live in
  `internal/layers/monitoring/monitoringpins` and move with the
  bundle. A bundle bump is: resolve the new operatorhub.io bundle
  digest (the prometheus package's beta channel head), edit
  `BundleImage` and `OperatorVersion` together with the CSV image
  digests in `OperatorImagePin` and `ReloaderImagePin` (`ImagePins`
  is built from the two, and the validator binds each slot to its
  own pin, so editing only the table would not update the check),
  read the new bundle's operator
  compatibility-matrix default for the operand (`PrometheusImage`
  and `PrometheusImageTag` move together), run
  `make pin-monitoring-catalog` (it hash-verifies the bundle against
  its pin, rewrites through the table, scopes the operator
  Deployment's watch to `catalog.WatchNamespace` — the watch-scope
  splice, one argument line inserted beside the reloader argument
  line, checked by the shared CSV validator, which requires the
  operator Deployment's exact process shape — no init containers (a
  restartable one runs beside the operator as a native sidecar,
  unseen by the argument checks), the one operator container, the
  image's own entrypoint, and the three pinned arguments — and binds
  each of the two image slots to its own named pin
  (`OperatorImagePin` in the container, `ReloaderImagePin` behind
  the reloader argument), so a floating reference, a foreign digest,
  or a role swap between the pins is a refusal, and refuses
  everything beyond the process shape (an operand-specific namespace
  override, which at the pin takes precedence over the allow list
  for its operand's custom resources, among the arguments: revisit
  the splice and the check then), re-resolves every floating
  tag and refuses one that moved under its pin, and verifies
  linux/amd64 and linux/arm64 for every image that runs on a cluster
  plus the exporter's builder before writing), commit the
  regenerated `internal/layers/monitoring/catalog` manifests, run
  `make test`, then delete and re-create the clusters before
  running create again — the layer's binding gate refuses a delivery
  staged from different bytes. `CatalogServerImage` is retied only
  when the OLM release moves (the operator-registry release that
  release's go.mod names); `CraneVersion` bumps alone, re-running
  `make pin-monitoring-catalog` expecting byte-identical output.
  The weekly staleness report covers the crane pin (GitHub listing),
  the catalog server image and the Prometheus operand (quay
  same-tag, the operand against the tag the pin records); the
  bundle/CSV digests are a recorded exclusion there (re-derived by
  the regeneration, bound to the committed manifests at assembly
  time in both directions).
- **Layer builder images (scc-admission, route-shim, monitoring)**:
  the three Docker Hub golang builder pins are each layer's own
  constant, deliberately independent (same digest today, bumpable
  alone), and move with go.mod's Go version — the built controllers
  and the proof exporter compile with the toolchain that tests them.
  A bump is: edit the layer's constant, run `make test` and the
  integration suite. The route-shim and monitoring image tags derive
  from the rendered build context, so a bump rolls the built image;
  the weekly staleness report carries all three as recorded
  exclusions (no reviewed Docker Hub source policy).
- **Consumer actions**: the `kind_ocp_version` input default
  (kept identical in `.github/actions/create/action.yml` and
  `.github/actions/delete/action.yml`), the `go_version` default (must satisfy
  the pinned release's go.mod minimum), and the SHA-pinned
  `actions/setup-go` / `actions/checkout` commits there — the same pin
  discipline as ci.yaml (commit SHA plus version comment). Both
  actions source their shared helpers from `.github/actions/lib.sh` (each
  step's ACTION_LIB env mapping), so input validation and the tool
  log wrappers live there, not per step. Inputs
  reach the `run:` scripts only through step `env:` mappings
  (`INPUT_<NAME>: ${{ inputs.<name> }}`) — composite run steps get no
  automatic INPUT_* variables — and outputs are single-line
  `key=value` directives with CR/LF inputs refused and the version
  inputs held to the single-token charset; keep those invariants
  when editing. A bump is: edit the files, run
  `tools/local-gate.sh all` (needs Docker, and network: its `yaml`
  scenario resolves every `uses:` pin against api.github.com; its
  `smoke` scenario fails if any step's env wiring drifts from the
  gate's recorded expectation — a removed mapping or a changed
  scope reference fails with empty defaults), and dispatch the
  self-test workflow remotely and require green.

## Lint toolchain

`make lint` needs a golangci-lint binary built with a Go at least as
new as the module's language version — the minor version of the `go`
directive, currently 1.27. The patch release is not the boundary: a
binary built with go1.27.2 lints this go1.27.4 module fine (the
language is the same, and the go command switches to the module's
toolchain via GOTOOLCHAIN). A binary built with an older minor refuses
to load the module — the v0.1.0 clean-machine install test hit exactly
that with a golangci-lint built with go1.25. Check yours with
`golangci-lint --version`, which prints the Go it was built with; when
it is too old, build the pinned version from source with a current
local toolchain
(`go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0`)
— the reliable way to control the build Go, since a prebuilt release
carries whatever Go its maintainers built it with. CI installs the
pinned version through the golangci-lint action (see the workflow).

## CI

Lint + unit on every PR; the Docker-gated integration suite (multi-cluster
create/verify plus the Compliance Operator proof) on PRs carrying the
`integration` label, on manual dispatch, and nightly. Nightly CI is the
determinism signal for all pins: it re-creates clusters from the pins on
a cold runner. Actions are SHA-pinned, permissions are `contents: read`,
no secrets. The workflow lives at `.github/workflows/ci.yaml`.

## Pins-staleness job (weekly)

`make check-pins` (tools/check-pins) compares every pinned external
input against its upstream source and prints one report: every entry
current, drifted, or excluded with its recorded reason — unknown only
on upstream trouble, never on drift. The pins-stale workflow runs it
weekly, Wednesdays 04:23 UTC (`23 4 * * 3`, a minute that never
shares ci.yaml's nightly 04:17 slot), plus manual dispatch. The
workflow lives at `.github/workflows/pins-stale.yaml`.

The report lives in the job's run log — the stdout of
`make check-pins`. Nothing else is written: no issue, no pull
request, no edit (the recorded future policy for issue writes is in
PLAN.md §9). Excluded entries carry their reasons in the same
output, so the exclusion count is read there, not hard-coded here.

Exit semantics: the job is advisory. `make check-pins` exits 0 on
any complete report — drift never fails the job. A non-zero exit
means structural failure: refused arguments or an unreadable pin
inventory. An upstream outage reports unknown entries, never drift.
Bump instructions for every drifted pin are in the report itself,
one per entry.
