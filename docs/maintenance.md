# kind-ocp — maintenance and CI

## Defaults and pins

`make check-pins` ([tools/check-pins](../tools/check-pins)) is the
inventory of every pinned external input — the product's, the
examples', and the CO proof's. It compares each pin against its
upstream source and prints one report: every entry current, drifted,
unknown, or excluded with its recorded reason, with the bump
instructions for each entry. The [pins-stale
workflow](../.github/workflows/pins-stale.yaml) runs it weekly; the
report lives in the job's run log.

The job is advisory: `make check-pins` exits 0 whenever it produced
a complete report — drift never fails the job. A non-zero exit means
a structural failure: the report could not be produced at all. An
upstream outage reports the entry as unknown, never as drift.

The defaults live in [config/defaults.go](../config/defaults.go)
(the globals), the layers' own constants, and the consumer actions'
[create](../.github/actions/create/action.yml) and
[delete](../.github/actions/delete/action.yml) metadata. A released
binary carries its tag's defaults, which can lag this checkout's.
The example recipes and the CO proof carry their own pinned inputs,
documented where they live:
[Strimzi](../examples/strimzi#pins-and-determinism) and
[StackRox](../examples/stackrox#pins-and-determinism).

## Bump steps the report does not cover

- **service-ca operator (layer)**: the report names `OperatorCommit`
  and `OperatorImage`; the bump also moves `OperatorImageTag` in the
  same edit, and `OperatorBranch` when it crosses release lines (a
  same-cycle bump keeps it — the staleness check compares the pinned
  commit against that branch). Re-fetching `manifests/sources` keeps
  the servicecas CRD excluded (the openshift-api-crds layer owns
  it). Re-record
  `tools/check-pins/testdata/service-ca-<tag>-manifest-list.json`
  from the registry. Read the new commit's starter and
  config-observation code for the feature gates it queries and make
  the layer's FeatureGate status entry register exactly those
  (library-go's `Enabled` panics on an unregistered name). Scan the
  new image's executable — `crane export` the pinned digest, `go
  version` and `go version -m` on `usr/bin/service-ca-operator` for
  the toolchain and module versions, `govulncheck -mode binary` for
  the findings with their reachability reasoned — and record the
  result in PLAN §14.
- **monitoring catalog (layer)**: a bundle whose operator Deployment
  changes shape needs the splice and the validator revisited
  together — the regeneration tool and the layer's assembly both
  validate through `ValidateManifests` in
  [catalog.go](../internal/layers/monitoring/catalog/catalog.go).
- **Strimzi catalog (example)**: run `make test` after
  `make pin-strimzi-catalog` — only the catalog assembly test proves
  the regenerated stream fits its ConfigMap's 1MiB bound.
- **consumer actions**: the `kind_ocp_version` input default is kept
  identical in
  [create](../.github/actions/create/action.yml) and
  [delete](../.github/actions/delete/action.yml); `go_version` must
  satisfy the pinned release's go.mod minimum; the referenced
  actions are SHA-pinned with a version comment, the same discipline
  as [ci.yaml](../.github/workflows/ci.yaml). A bump is: edit the
  files, run [tools/local-gate.sh](../tools/local-gate.sh) `all`
  (needs Docker and network), and dispatch the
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
