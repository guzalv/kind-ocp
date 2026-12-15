# 11. Release binaries — design record (§11)

Condensed from the PLAN.md §11 design record (2026-12-15); § numbering preserved for cross-references. History: docs/agent-worklog/release-binaries.md.

## Design

Every `v*` tag push runs `.github/workflows/release-binaries.yaml`
(moved into place by the authorized session as a pure `git mv`).
Three jobs:

- **build-linux** — a matrix on native runners (amd64 on
  ubuntu-24.04, arm64 on ubuntu-24.04-arm). CGO_ENABLED=0: the
  linux ACL path is pure Go, so the artifacts are static ELF and
  run on musl. Each artifact is smoked on its own arch: the usage
  banner, plus a container probe that must refuse with the Docker
  requirement.
- **build-darwin** — runs on macOS, because cgo needs the macOS
  toolchain: darwin cannot be cross-built from linux. The
  universal SDK builds both darwin arches on one host; the amd64
  smoke runs under Rosetta. The workflow's own darwin smoke is
  `--help` only — hosted macOS runners ship no Docker daemon — so
  the darwin state-walk cgo proof stays with the local release
  gate (`tools/release/local-gate.sh`).
- **release** — needs both build jobs, downloads the artifacts,
  assembles the checksum manifest, and creates a DRAFT release of
  the tag. It holds the workflow's only `contents: write` grant;
  the workflow level is `contents: read`. It never publishes and
  never updates.

Five files ship per tag: the four
`kind-ocp-{linux,darwin}-{amd64,arm64}` binaries plus
`SHA256SUMS` — four `<64 hex>  <name>` lines, one per artifact.

## Decisions

- **The darwin-cgo constraint.** `internal/fscheck`'s macOS
  extended-ACL checks exist only in a cgo build; the build tags
  split three ways (`acl_darwin.go`, `acl_darwin_nocgo.go`,
  `acl_other.go`), and the nocgo variant is a fail-closed stub
  that refuses the state walk outright. Silently skipping the
  checks would reopen the hole they close, so darwin keeps
  CGO_ENABLED=1 and the gate proves the discriminator in both
  directions.
- **Checksums are assembly-only.** `make release-checksums` hashes
  exactly the four artifact names (never a glob of whatever else
  dist/ holds), invokes no build, refuses a missing artifact, and
  renames a temp file into place only after the hashing succeeds.
  The release job regenerates the manifest over downloaded
  artifacts through the same target, so a missing upload fails the
  job before any release is created.
- **Draft-only, one create, no mutation.** The release job refuses
  any release already present for the tag — draft or published —
  before creating, then creates the draft with all five files in
  one `gh release create --draft --verify-tag` call. A rerun that
  replaced assets on an existing release would bypass the human
  validation between draft and publish. The existence check lists
  every release of the repository through
  `gh api --paginate repos/{owner}/{repo}/releases` — the one
  endpoint that serves drafts to the job's write-scoped token —
  and refuses on an exact tag match (`grep -Fx`) or a failed
  listing, never read as an empty list. The grep carries no `-q`
  on purpose: `-q` exits at the first match, and a listing larger
  than the pipe buffer would SIGPIPE the feeding printf under
  `pipefail`, inverting the refusal into a duplicate draft.
- **Two runs for one tag cannot race.** The release job holds a
  per-tag concurrency group with `cancel-in-progress: false`, so a
  queued run waits and then refuses on the first run's draft; a
  running upload is never canceled.
- **The tag must still name the built commit at create time.**
  Three layers: every job's pinned checkout fails unless the tag
  peels to the event commit (`GITHUB_SHA` is what every job
  builds); the attach step resolves the tag on the remote
  immediately before the create — one authenticated
  `git ls-remote --exit-code` for the tag's exact direct and
  peeled refs, preferring the peeled ref, refusing any failed
  lookup, a non-exact match, or a sha other than `GITHUB_SHA`
  (git ref patterns, never a REST path interpolating the raw tag
  name, because "#", quotes, and percent signs are legal in tag
  names); and the operator confirms before publishing that the
  tag still names the draft's recorded commit
  (docs/maintenance.md, "Release binaries"). Release tags must
  never be moved — fix forward with a new tag.

## Procedures

- Tag discipline, the cutting procedure, leftover-draft removal
  (delete the draft on the Releases page, never by tag name from
  the CLI — a tag can carry both a draft and a published
  release), and the pre-publish validation live in
  docs/maintenance.md ("Release binaries"). Nothing here
  restates them.
- `.github/` is authorized-session-only for the automated
  sessions; a workflow staged outside it must be
  location-independent so the move is a pure `git mv` (see §8).

## Verification division of labor

The local gate proves the build contract and every artifact on
this host: formats, embedded CGO settings, manifest shape and
verify, all four platform smokes, and the darwin state-walk cgo
proof with its negative control. The Go tests in `tools/release/`
prove the workflow's structure (a contract test with a mutation
table over the real file) and execute the real attach script
against stub `gh`/`git` binaries, covering every refusal path and
both tag-resolution paths offline. No local test proves the
workflow on hosted runners; that validation is the operator's
step on the remote draft (docs/maintenance.md, "Release
binaries").
