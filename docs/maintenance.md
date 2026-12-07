# kind-ocp — maintenance and CI

## Defaults and pins

The defaults live in [config/defaults.go](../config/defaults.go)
(the globals), the layers' own constants, and the consumer actions'
[create](../.github/actions/create/action.yml) and
[delete](../.github/actions/delete/action.yml) metadata. A released
binary carries its tag's defaults, which can lag this checkout's. The
example recipes and the
CO proof carry their own pinned inputs, documented where they live:
[Strimzi](../examples/strimzi#pins-and-determinism),
[StackRox](../examples/stackrox#pins-and-determinism), and the CO
catalog's bump procedure below. All of them are covered by the same
weekly [staleness report](#pins-staleness-job-weekly).

Digests shown abbreviated (`…`) are identifiers for cross-reference;
the full digests live in the source constants.

| Input | Default (pin) | Override |
|---|---|---|
| kind node image | `kindest/node:v1.36.4@sha256:099e049362a1526b2db71494e1947aae99bd16290d7c895f2b7ea312e3cbfaed` | `kindNodeImage` — [config/defaults.go](../config/defaults.go) |
| OLM release | `v0.46.0` (release manifests verified against reviewed SHA-256 digests `2ecd51a3…`, `3a6cd5ca…`) | `layers.olm.version` (an override has no reviewed digest) — [internal/layers/olm/olm.go](../internal/layers/olm/olm.go) |
| OLM configmap registry image | `quay.io/operator-framework/configmap-operator-registry:v1.73.0@sha256:c59709ea…` | `layers.olm.configmapRegistryImage` — [internal/layers/olm/olm.go](../internal/layers/olm/olm.go) |
| openshift/api CRDs | the exact commit go.mod pins (`v0.0.0-20261017154047-f94a02c852f1`), manifests digest-verified at fetch | [go.mod](../go.mod) + `make generate` — deliberately not a config knob |
| platform-objects content | regenerated from upstream commits `51052506…` (kube-apiserver-operator) and `cd45079d…` (kube-controller-manager-operator) | [internal/layers/platformobjects/pins.go](../internal/layers/platformobjects/pins.go) + `make regenerate` |
| service-ca operator (layer) | `github.com/openshift/service-ca-operator@65de774e…` (release-5.2), image `origin-service-ca-operator@sha256:9606cda7…`, payload version `5.2.0`; source manifests committed under `internal/layers/serviceca/manifests/sources`, SHA-pinned in `SourceDigests` | constants in [internal/layers/serviceca/pins.go](../internal/layers/serviceca/pins.go) — see the service-ca bullet below |
| scc-admission builder image | `docker.io/library/golang:1.27.4-alpine@sha256:70bd7dde…` | `layers.scc-admission.builderImage` (must be digest-pinned) — [internal/layers/sccadmission/render.go](../internal/layers/sccadmission/render.go) |
| scc-admission scope | watched namespaces `scc-probe` and `openshift-service-ca`, injected UID `1001` | `layers.scc-admission.*` — [internal/layers/sccadmission/render.go](../internal/layers/sccadmission/render.go) |
| route-shim builder image | `docker.io/library/golang:1.27.4-alpine@sha256:70bd7dde…` | [internal/layers/routeshim/render.go](../internal/layers/routeshim/render.go) — deliberately not a config knob |
| route-shim scope | watched namespace `default` | `layers.route-shim.*` — [internal/layers/routeshim/render.go](../internal/layers/routeshim/render.go) |
| monitoring catalog (layer) | the operatorhub.io bundle `prometheus@sha256:edcb67e4…` (CSV `0.70.0`), served by `opm:v1.73.0@sha256:e5a62206…`; manifests committed under `internal/layers/monitoring/catalog` | constants in [internal/layers/monitoring/monitoringpins](../internal/layers/monitoring/monitoringpins) — `make pin-monitoring-catalog` |
| monitoring proof exporter builder | `docker.io/library/golang:1.27.4-alpine@sha256:70bd7dde…` | [internal/layers/monitoring/monitoringpins](../internal/layers/monitoring/monitoringpins) — deliberately not a config knob |
| kind-ocp release (consumer actions) | `v0.2.1` via `go install` | `kind_ocp_version` action input — [create](../.github/actions/create/action.yml) and [delete](../.github/actions/delete/action.yml) action.yml |
| Go toolchain (consumer actions) | `1.27.4` (the pinned release's go.mod minimum) | `go_version` action input — [create](../.github/actions/create/action.yml) and [delete](../.github/actions/delete/action.yml) action.yml |
| actions used by the consumer actions | `actions/setup-go v7.1.0` (create + delete), `actions/checkout v7.0.1` (self-test), SHA-pinned | edit [create](../.github/actions/create/action.yml) and [delete](../.github/actions/delete/action.yml) action.yml and [action-self-test.yaml](../.github/workflows/action-self-test.yaml) (see the consumer-actions bullet below) |

## Bump and maintenance policy

- **Node image**: edit the pin (config or default) and the matching
  `sigs.k8s.io/kind` requirement in [go.mod](../go.mod) together —
  the node image is the kind release's, and the library kind-ocp
  embeds must be that release — then `make test` and `make
  integration`. A node-image bump means new clusters — kind-ocp
  does not upgrade nodes in place; `delete` and re-create.
- **OLM release**: bump `DefaultVersion` in
  [internal/layers/olm/olm.go](../internal/layers/olm/olm.go), review
  the new release's
  `crds.yaml` and `olm.yaml` assets and record their digests in the
  `reviewedReleaseDigests` table (the old digests fail the bump),
  retie `DefaultConfigmapRegistryImage` to that release, then
  `make test` and `make integration`. An overridden version has no
  reviewed digest.
- **openshift/api**: bump the go.mod requirement, then `make generate`
  (regenerates the build-time pin file: commit digests and the expected
  manifest digests). The pin file and go.mod are kept in sync by test.
  A bump to a commit that renamed manifest paths (the weekly check
  reports manifests absent at the payload's commit) needs
  `CRDSources` in `internal/layers/openshiftapicrds` updated to the
  new paths in the same edit, or `make generate` cannot derive the
  pin file. When a bump moves the module to a newer release cycle,
  also move `trackedStableChannel` in `tools/check-pins/cincinnati.go`
  to that cycle's stable minor — the weekly staleness check compares
  the pin against that channel's newest payload.
- **platform-objects**: edit the two commit pins in
  [internal/layers/platformobjects/pins.go](../internal/layers/platformobjects/pins.go),
  then `make regenerate` — it refetches the pinned upstream commits,
  splices between the managed markers, and records fixtures. Review
  the diff like any vendored content.
- **service-ca operator (layer)**: every pin lives in
  [internal/layers/serviceca/pins.go](../internal/layers/serviceca/pins.go),
  and the constants' comments carry the probing and provenance rules.
  A bump is: edit `OperatorCommit`, `OperatorImage`,
  `OperatorImageListDigest`, `OperatorImageTag`, and `PayloadVersion`
  together — and `OperatorBranch` when the bump crosses release lines
  (a same-cycle bump keeps it; the staleness check compares the pinned
  commit against that branch); re-probe the new commit's release tag
  on quay.io and record its linux/amd64 platform-manifest digest with
  the
  tag's list digest beside it; re-record
  `tools/check-pins/testdata/service-ca-<tag>-manifest-list.json`
  from the registry; re-fetch the rendered source manifests at the new
  commit into `internal/layers/serviceca/manifests/sources` (the
  servicecas CRD stays excluded — the openshift-api-crds layer owns
  it), rewrite `SourceDigests` from them, and re-render
  `manifests/operator.yaml`; read the new commit's starter and
  config-observation code for the feature gates it queries and make
  the layer's FeatureGate status entry register exactly those
  (library-go's Enabled panics on an unregistered name); scan the new
  image's executable (`crane export` the pinned digest, `go version`
  and `go version -m` on `usr/bin/service-ca-operator` for the
  toolchain and module versions, `govulncheck -mode binary` for the
  findings with their reachability reasoned) and record the result in
  PLAN §14; review the manifest diff like any vendored content; then
  `make test` and `make integration` (the live layer proof).
- **CO catalog**: `make pin-compliance-catalog` re-derives the committed
  manifests from the pinned bundle/image digests (through a pinned crane,
  digest-verifying every read); a bump is a new bundle digest plus a
  regenerated catalog, run through `make integration`. Reassess the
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
  `make pin-strimzi-catalog` expecting byte-identical output.
- **Monitoring catalog (layer)**: every pin lives in
  [internal/layers/monitoring/monitoringpins](../internal/layers/monitoring/monitoringpins)
  and moves with the bundle. A bundle bump is: resolve the new
  operatorhub.io bundle digest (the prometheus package's beta channel
  head), edit `BundleImage` and `OperatorVersion` together with the
  CSV image digests in `OperatorImagePin` and `ReloaderImagePin`,
  read the new bundle's operator compatibility-matrix default for the
  operand (`PrometheusImage` and `PrometheusImageTag` move together),
  run `make pin-monitoring-catalog`, commit the regenerated
  `internal/layers/monitoring/catalog` manifests, run `make test`,
  then delete and re-create the clusters before running create again
  — the layer's binding gate refuses a delivery staged from different
  bytes. The regeneration tool and the layer's assembly both validate
  through `ValidateManifests` in
  [catalog.go](../internal/layers/monitoring/catalog/catalog.go); a
  bundle whose operator Deployment changes shape needs the splice and
  the validator revisited together.
  `CatalogServerImage` is retied only when the OLM release moves (the
  operator-registry release that release's go.mod names);
  `CraneVersion` bumps alone, re-running
  `make pin-monitoring-catalog` expecting byte-identical output.
- **Layer builder images (scc-admission, route-shim, monitoring)**:
  the three Docker Hub golang builder pins are each layer's own
  constant (see the table rows), deliberately independent and
  bumpable alone, and move with go.mod's Go version — the built
  controllers and the proof exporter compile with the toolchain that
  tests them. A bump is: edit the layer's constant, run `make test`
  and `make integration`. The route-shim and monitoring image tags
  derive from the rendered build context, so a bump rolls the built
  image.
- **Consumer actions**: the `kind_ocp_version` input default
  (kept identical in `.github/actions/create/action.yml` and
  `.github/actions/delete/action.yml`), the `go_version` default (must satisfy
  the pinned release's go.mod minimum), and the SHA-pinned
  `actions/setup-go` / `actions/checkout` commits there — the same pin
  discipline as ci.yaml (commit SHA plus version comment). Inputs,
  defaults, and the validation contract are documented in the
  [create](../.github/actions/create/action.yml) and
  [delete](../.github/actions/delete/action.yml) action metadata; the
  validation itself and the tool log wrappers live in the shared
  `.github/actions/lib.sh`. A bump is: edit the files, run
  [tools/local-gate.sh](../tools/local-gate.sh) `all` (needs Docker
  and network), and dispatch the
  [self-test workflow](../.github/workflows/action-self-test.yaml)
  remotely and require green.

## Release binaries

Every `v*` tag push runs the
[release-binaries workflow](../.github/workflows/release-binaries.yaml).
It builds the four platform binaries
(`kind-ocp-{linux,darwin}-{amd64,arm64}`), smokes each on its
platform, assembles
`SHA256SUMS`, and creates a DRAFT release of the tag carrying the
five files. It never publishes and never updates: it refuses a tag
that already has a release and a tag that no longer names the commit
the run built. Release tags must never be moved; fix forward with a
new tag.

Cutting a release:

1. Land everything the release carries; the default branch's CI is
   green.
2. Tag and push: `git tag vX.Y.Z && git push origin vX.Y.Z`.
3. Watch the `release-binaries` run for the tag (Actions tab). A
   failure there leaves no release behind unless it happened after
   the create (see below).
4. Validate the draft before publishing: download the five assets;
   verify the manifest (`sha256sum -c SHA256SUMS` on linux, `shasum
   -a 256 -c SHA256SUMS` on macOS); only then `chmod +x` the four
   binaries (browser downloads land without the execute bit); and
   smoke each artifact on its platform — the smokes
   [tools/release/local-gate.sh](../tools/release/local-gate.sh)
   runs are the reference; on a macOS machine with a Docker daemon,
   run the darwin state-walk smoke (the workflow's own darwin smoke
   is `--help` only: hosted macOS runners ship no daemon). Confirm
   the tag still names the commit the draft's notes record:
   `git ls-remote origin "refs/tags/vX.Y.Z" "refs/tags/vX.Y.Z^{}"`
   — the peeled `^{}` line is the commit an annotated tag marks, and
   a lightweight tag has no `^{}` line (its own ref names the
   commit). If the tag names another commit, delete the draft and
   fix forward with a new tag — never move a release tag. The draft
   must carry exactly the five files.
5. Publish: `gh release edit vX.Y.Z --draft=false`, or the release
   page's publish button.

A failed run: fix the cause and re-run the failed jobs. A run that
failed after the create leaves a draft behind, and the next run
refuses it — delete that draft before re-running: open the
repository's Releases page, find the draft for the tag, open it,
confirm it is the one marked Draft, and delete it there. Do not
delete by tag name from the CLI: a tag can carry both a draft and a
published release, and a tag-scoped delete can hit either. Never
delete a published release to re-run a build: a published release
was validated by a human; fix forward with a new tag.

## Lint toolchain

`make lint` needs a golangci-lint binary built with a Go at least as
new as the module's language version — the minor version of the `go`
directive in go.mod. A binary built with an older minor refuses
to load the module. Check yours with `golangci-lint --version`, which
prints the Go it was built with; when it is too old, build the version
CI pins (the golangci-lint-action input in
[ci.yaml](../.github/workflows/ci.yaml)) from source with a current
local toolchain
(`go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@<version>`).

## CI

CI is [ci.yaml](../.github/workflows/ci.yaml).

## Pins-staleness job (weekly)

`make check-pins` ([tools/check-pins](../tools/check-pins)) compares
every pinned external input against its upstream source and prints
one report: every entry current, drifted, unknown, or excluded with
its recorded reason. The
[pins-stale workflow](../.github/workflows/pins-stale.yaml) runs it;
the report lives in the job's run log. Bump instructions for every
drifted pin are in the report itself, one per entry.

Exit semantics: the job is advisory. `make check-pins` exits 0
whenever it produced a complete report — drift never fails the job.
A non-zero exit means a structural failure: the report could not be
produced at all. An upstream outage reports the entry as unknown,
never as drift.
