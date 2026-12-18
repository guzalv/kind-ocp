# kind-ocp — maintenance and CI

## Defaults and pins

`make check-pins` ([tools/check-pins](../tools/check-pins)) reports
the tracked product, example, proof, and consumer-action pins. It
compares each pin against its upstream source and prints one report:
every entry current, drifted, unknown, or excluded with its recorded
reason, with the bump instructions for each entry — and, since the
digest-existence gate, a pinned image digest that no longer resolves
reports the entry missing or not-anonymously-pullable instead. The
[pins-stale
workflow](../.github/workflows/pins-stale.yaml) runs it daily; the
report lives in the job's run log.

The job is advisory about drift: `make check-pins` exits 0 on any
complete report whose pinned image digests all resolve — drift never
fails the job, because a bump is a human decision. A non-zero exit
means either a structural failure (the report could not be produced
at all) or a pinned image digest that no longer resolves at its
registry: missing (the registry answers 404 — a released-payload
digest should never, which is why one that does is the emergency
path below) or not-anonymously-pullable (401/403 even
after the anonymous token handshake; kind nodes pull anonymously, so
a pin only an authenticated pull can read fails every workload that
must pull it). The failing pin, its layer, and the failure mode are named
on stderr and in the report; an upstream outage reports the entry as
unknown, never as drift and never a failed run.

The same report covers the LATEST published release a consumer can
pin through `kind_ocp_version` (the release-tag coverage): the
published releases are discovered from the GitHub API at run time —
the job's own checkout is shallow and tagless. Drafts and prereleases
are excluded: a tag is pushed before its release is published, and an
unpublished tag must not displace the release consumers can pin. Only
the highest `v<major>.<minor>.<patch>`, compared numerically per
component, is scanned (owner decision 2026-12-17). Older tags stay out
because the only
reaction their dead digests leave is retiring the release, and
retirement breaks pipelines that may still work: consumers keep old
tags alive by overriding dead pins with live digests
([reference.md, Configuration](reference.md#configuration)), and
every old-tag remedy (upgrade, override) is consumer-driven. The
latest release is the escape hatch every remedy points at, so its
pins are the ones the nightly verifies loudly. The scanned tag's own
non-test Go source is read for digest-pinned image references
(complete `host/repo@sha256:<64hex>` literals; the pin tables'
Floating/Digest pairs in either spelling — the oldest tags' catalog
tool spelled them lowercase — rendered the way the tag's own DigestRef
deploys them; and the OLM release's reviewed `olm.yaml` digest, mapped
to the operator image those verified bytes deploy because the tag's
source never names that image as a literal), reported as one entry
naming tag, source file, and digest, resolved through the same shared
resolution and deduplicated within the tag. The fail-loud rule is
identical there: a dead digest in the scanned tag fails the nightly
run, and the remedy is a new kind-ocp release (released tags never
move, ruleset 29674398). An uncheckable tag is advisory unknown with
the reason — a rate-limited GitHub API, a tarball that will not
serve, a registry outside the reviewed three — and never a failed
run by itself.

Known-dead digests in tags older than the latest (found 2026-12-17 by
the every-tag scan this coverage shipped with; recorded here
2026-12-18 when the scan was scoped latest-only, so they no longer
fail the job). Six tag locations, five unique digests:

- v0.3.0 — `quay.io/openshift/origin-service-ca-operator@sha256:9606cda7369488ccf9508de002ce90534546102b064e1cd6ad4e066d611dbf03` (`internal/layers/serviceca/pins.go`)
- v0.4.0 — `quay.io/openshift/origin-machine-config-operator@sha256:fb094b35ff52822c28325ed90a4be33ae4b5f5fd55a85f3c98b3d600bffee42c` (`internal/layers/machineconfig/pins.go`)
- v0.4.0 — `quay.io/openshift/origin-service-ca-operator@sha256:75533f05330969a75508d6017b33220aef2020993ef660aba4e2a3216b51986f` (`internal/layers/serviceca/pins.go`; the same digest is v0.4.1's)
- v0.4.1 — `quay.io/openshift/origin-machine-config-operator@sha256:f4a234d9671e56dc4edaa433ef85ff001d5211096052b66e2258867f4d527f66` (`internal/layers/machineconfig/pins.go`)
- v0.4.2 — `quay.io/openshift/origin-machine-config-operator@sha256:7e136f52bc7d5b65242d12273b61cc5dd41cd16cc9a18ac152614807131edc17` (`internal/layers/machineconfig/pins.go`)

A consumer pinned to one of these tags upgrades to a newer kind-ocp
release, or overrides the dead pin with a live digest — the image
overrides are digest-only
([reference.md, Configuration](reference.md#configuration)).

The defaults live in [config/defaults.go](../config/defaults.go)
(the globals), the layers' own constants, and the repository-root
[VERSION](../VERSION) file — the kind-ocp release the consumer
actions install. A released
binary carries its tag's defaults, which can lag this checkout's.
The example recipes' pins are documented where they live:
[Strimzi](../examples/strimzi#pins-and-determinism) and
[StackRox](../examples/stackrox#pins-and-determinism).

## Bump steps the report does not cover

Both operator layers (service-ca, machine-config) pin the OKD/SCOS
stable stream: `internal/payload`'s `TrackedChannel`/`TrackedVersion`/
`TrackedPayload` name the tracked release (updates.okd.io
stable-5.0's `5.0.0-okd-scos.10` today), and each layer's
`OperatorCommit` and `OperatorImage` are that payload's component —
the source commit and the `quay.io/okd/scos-content` image digest its
image-references name. A bump therefore never starts from a registry
tag: it starts from the newer-payload detector's drift report (the
check-pins provenance entry names the newer payload and its
components), and every derived value is re-derived from the NEW
payload's image-references. Both layers move in ONE coupled bump:
`payload.Version`, the FeatureGate status entry, and every
version-matched surface ride one constant shared by both layers, and
a staggered move leaves one layer's live gate red.

- **service-ca operator (layer)**: with `internal/payload`'s
  `TrackedVersion`/`TrackedPayload`/`Version` moved together
  (`Version` must equal `TrackedVersion` — a unit test pins it),
  re-derive `OperatorCommit` and `OperatorImage` from the new
  payload's image-references, re-fetch `manifests/sources` at the new
  commit (keeping the servicecas CRD excluded — the
  openshift-api-crds layer owns it), re-record `SourceDigests`, and
  re-render the operator asset (the render test pins it
  byte-for-byte). Re-derive the FeatureGate status entry: read the
  new commit's starter and config-observation code for the feature
  gates it queries and make the layer's entry register exactly those
  (library-go's `Enabled` panics on an unregistered name) — the entry
  is shared with the machine-config layer, so register the union both
  operators query. Scan the new image's executable — `crane export`
  the pinned digest, `go version` and `go version -m` on
  `usr/bin/service-ca-operator` for the toolchain and module
  versions, `govulncheck -mode binary` for the findings with their
  reachability reasoned — and record the result in the PLAN §17
  re-pin record. Then `make test` and the integration suite (the
  live layer proof).
- **machine-config operator (layer)**: same start and same payload
  move (both layers bump together). Re-derive `OperatorCommit` and
  `OperatorImage` from the new payload's image-references, re-fetch
  the install/ sources at the new commit, re-record `SourceDigests`,
  and re-render `manifests/operator.yaml` (the render test pins it
  byte-for-byte); the images.json, the os-image ConfigMap's
  `releaseVersion`, and `--payload-version` all ride
  `internal/payload`'s `Version` and need no separate edit. Re-read
  the new commit's source for the feature gates it queries (the
  shared FeatureGate entry). The kube-rbac-proxy sidecar is
  re-decided against the new payload's kube-rbac-proxy component on
  evidence, never moved by default: scan both executables per the
  executable-scan procedure and keep the brancz pin unless the
  payload's component clears the per-advisory triage (the standing
  decision keeps brancz v0.23.1 because the SCOS component vendors
  the reachable x/net set; the reason lives in
  `internal/layers/machineconfig/pins.go` and PLAN §17). Scan all
  four deployed binaries (operator, controller, daemon, server) and
  record the triage in the PLAN §17 re-pin record. Then `make test`
  and the integration suite.
- **monitoring catalog (layer)**: a bundle whose operator Deployment
  changes shape needs the splice and the validator revisited
  together — the regeneration tool and the layer's assembly both
  validate through `ValidateManifests` in
  [catalog.go](../internal/layers/monitoring/catalog/catalog.go).
- **Strimzi catalog (example)**: run `make test` after
  `make pin-strimzi-catalog` — the regeneration command does not
  check the assembled size, and the catalog's assembly fails a
  stream that does not fit its ConfigMap's 1MiB bound.
- **StackRox master-build family (consumer proof)**: the pins live in
  `internal/verify/stackrox/pins.go` — one family tag naming one
  stackrox master commit, with the manifest-list digests it resolves
  to on both `quay.io/stackrox-io/main` and
  `quay.io/stackrox-io/central-db`. A bump re-probes a current
  master head (verify the commit descends from the ROX-7596 discovery
  merge — the proof's contract depends on the feature being in the
  build), records the new tag, commit, and both digests (the
  per-platform children go in the pin comments), and runs the
  integration suite: the proof's values overrides and its sensor-pod
  check both read the pins, so a stale pin fails the live gate, not
  silently. The whole override retires once a released chart's
  appVersion carries the discovery feature — then the example runs
  released images and the entry leaves the inventory with the pin
  table.
- **consumer actions**: the repository-root
  [VERSION](../VERSION) file is the single source of the release
  the actions install: the `kind_ocp_version` input declares no
  default and resolves the file at run time (unset and empty are
  indistinguishable on a runner; an explicit input overrides), so
  a bump is the one VERSION edit — never an action.yml edit.
  `go_version` must satisfy the pinned release's go.mod minimum;
  edit its default in both
  [create](../.github/actions/create/action.yml) and
  [delete](../.github/actions/delete/action.yml) only when that
  minimum moved. The referenced actions are SHA-pinned with a
  version comment, the same discipline as
  [ci.yaml](../.github/workflows/ci.yaml). After the edit, run
  [tools/local-gate.sh](../tools/local-gate.sh) `all`
  (the script's header lists its prerequisites), and dispatch the
  [self-test workflow](../.github/workflows/action-self-test.yaml)
  remotely and require green.
- **consumer actions — the LoadBalancer pair's provider
  (cloud-provider-kind)**: the version and the four per-asset
  SHA256s live as reviewed data in the start action's install step
  (linux and darwin, amd64 and arm64) — never as inputs, because
  the release is mutable upstream. A bump is: pick the new release,
  re-record the version in the download URL and the four digests in
  the pin `case`, re-verifying each against the GitHub release API
  digest for that asset (they must match the release's own
  `checksums.txt`), update the provenance comment's date, then run
  [tools/local-gate.sh](../tools/local-gate.sh) `lb` (the real
  download and the full lifecycle) and `all`. The self-test
  exercises the pair end to end nightly (since 2026-12-18: the
  runner and cross-cluster traffic legs, draft PR #37), so a
  provider bump must also require a green hosted dispatch of the
  [self-test workflow](../.github/workflows/action-self-test.yaml)
  before it lands.

## The self-build fallback (emergency path)

If the SCOS stream ever GCs a pinned `scos-content` digest or stalls —
the daily digest-existence gate reports a deployed digest missing or
not-anonymously-pullable, and no newer payload in the tracked channel
can be re-pinned onto — the fallback is building the component images
ourselves from the payload's public commits. It is an EMERGENCY path
with a standing cost, so a named owner decision is required before
use; it is never an agent's own call. What the decision buys and
costs: the bytes become ours (a third variant matching neither the
OCP payload nor OKD's own build), the digests are immutable by
construction, every input is anonymously pullable — and kind-ocp
inherits the security-patch duty that OKD otherwise carries (~1–3
h/month once automated, with emergency spikes), plus ~2–3 focused
days of one-time setup.

The mechanics are proven end-to-end: all three images build from
the exact payload commits with every input pulled anonymously.

1. The payload's image-references still name the commits to build —
   the provenance half of check-pins keeps working; only the digest
   half of the binding changes. All three repos vendor their
   dependencies, so builds are offline after the clone.
2. Upstream Dockerfiles' FROM lines point at
   `registry.ci.openshift.org`, which denies anonymous pulls. The
   substitutions that work: builder `docker.io/library/golang` at the
   repo's go.mod version, runtime base
   `quay.io/centos/centos:stream10` (what OKD itself builds on; the
   MCO's runtime stage then dnf-installs nmstate, util-linux,
   buildah, fuse-overlayfs, and cpp from mirror.stream.centos.org).
   kube-rbac-proxy can alternatively build onto
   `gcr.io/distroless/static:nonroot-amd64`.
3. The MCO's builder stage needs one added RUN line —
   `apt-get install -y pkg-config libgpgme-dev` (cgo via
   containers/image); missing C headers of this class are the
   expected per-bump breakage on a plain-Debian builder. The other
   two images need only the FROM substitutions.
4. Host the results where anonymous pulls work and nothing
   auto-GCs: GHCR (a `GITHUB_TOKEN` with `packages:write` suffices,
   and GHCR keeps every version until explicitly deleted) or
   quay.io with tag-expiration explicitly disabled. Stamp
   `io.openshift.build.commit.id` and
   `io.openshift.build.source-location` labels like the CI builds
   do — the provenance entry needs them.
5. Provenance model change: the deployed-image binding entry can no
   longer compare against the payload's image-references. Replace it
   with a label-based check — the pinned digest resolves anonymously
   (the existence gate, unchanged), the image's commit label equals
   the payload's component commit, and the layer's pins.go matches
   both. Zero or several matches is unknown, never a guess.
6. Scan the executables per the executable-scan procedure above
   before any re-pin lands, and record the triage in the PLAN §17
   record.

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

1. Land everything the release carries except the VERSION bump;
   the default branch's CI is green. Main's
   [VERSION](../VERSION) still names the current published release,
   so the nightly self-test stays green (step 2 holds that
   ordering).
2. Bump VERSION to `vX.Y.Z` on a branch, not on main, and tag that
   commit: `git checkout -b release/vX.Y.Z main && echo vX.Y.Z >
   VERSION && git commit -am "VERSION vX.Y.Z" && git tag vX.Y.Z &&
   git push origin vX.Y.Z`. The tagged tree's VERSION names its own
   release, so a consumer's `uses: …@vX.Y.Z` resolves the `vX.Y.Z`
   binary through the bundled file. The bump does not land on main
   (step 6) until the release is published (step 5): between a
   landed bump and a published release, every default-resolved
   self-test on main would ask the download for an unpublished tag
   and fail.
3. Watch the `release-binaries` run for the tag (Actions tab).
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
6. Land the VERSION bump on main (merge or cherry-pick the tagged
   bump commit), then dispatch the
   [self-test workflow](../.github/workflows/action-self-test.yaml)
   remotely on the tagged ref and require green. The release
   published first (step 5), so both the nightly on main and the
   tagged-ref dispatch resolve a published release.

A run that failed after the create leaves a draft behind, and the
next run refuses it — delete that draft before re-running: open the
repository's Releases page, find the draft for the tag, open it,
confirm it is the one marked Draft, and delete it there. Do not
delete by tag name from the CLI: a tag can carry both a draft and a
published release, and a tag-scoped delete can hit either. Never
delete a published release to re-run a build — fix forward with a
new tag.

## Local gates under umask 002

Under a umask of 002 (some Linux setups ship it), the
`internal/verify/stackrox` values tests fail the state root's
group-writable-ancestor refusal. Run local gates with `umask 022`.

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
