# 11. Release binaries — design record (§11)

Moved verbatim from docs/PLAN.md §11 in the 2026-12-15 docs split; the § number is preserved for cross-references.

Delivered by the three increments of the §7 roadmap item. The
product surfaces: the make release targets and the local gate
(tools/release/local-gate.sh), the staged workflow
(tools/release/workflow.yaml, moved into .github/workflows/ by the
authorized session per tools/release/MOVE.md), the README "Release
binaries" section, and the release procedure in docs/maintenance.md.
This record holds the decisions and their evidence.

**What ships.** Five files per `v*` tag: `kind-ocp-linux-amd64`,
`kind-ocp-linux-arm64`, `kind-ocp-darwin-amd64`,
`kind-ocp-darwin-arm64`, and `SHA256SUMS` — four `<64 hex>  <name>`
lines, one per artifact. `make release-checksums` is assembly-only:
it hashes exactly those four names (never a glob of whatever else
dist/ holds), invokes no build, refuses a missing artifact and a
directory at the manifest path, and assembles under a mktemp-unique
temp name renamed into place only after the hashing succeeds — a
failure never trades a valid manifest for a partial one. The
workflow's release job regenerates the manifest over downloaded
artifacts through the same target, so a missing upload fails the job
before any release is created.

**The darwin-cgo decision.** Linux builds with CGO_ENABLED=0: the
linux ACL path is pure Go, and the artifacts come out static ELF —
no dynamic loader, so they run on musl (proven by the gate's
alpine:3.20 container smoke). Darwin builds keep CGO_ENABLED=1.
The reason is `internal/fscheck`: the macOS extended-ACL checks
exist only in a cgo build, and the build tags split three ways —
`acl_darwin.go` (cgo), `acl_darwin_nocgo.go` (`darwin && !cgo`),
`acl_other.go`. The nocgo file was read before being relied on, not
assumed: it is a fail-closed stub whose `checkManagedACL` and
`checkAncestorACL` both return "the macOS ACL privacy checks require
a cgo build" for every path — silently skipping the checks would
reopen exactly the hole they close, so a CGO_ENABLED=0 darwin
binary refuses the state walk outright. The gate proves the
discriminator in both directions: its negative control builds a
deliberately CGO_ENABLED=0 darwin/arm64 binary and requires the same
smoke to fail with exactly that cgo refusal, and its positive
darwin smokes (the darwin pair walking a fresh state root through
the macOS extended-ACL checks, ending "no state record and no live
cluster") must not print it. Consequence: darwin cannot be
cross-built from linux. The workflow's darwin job runs on macOS,
where the universal SDK builds both darwin arches on one host (the
amd64 artifact verified through Rosetta's `arch -x86_64`); the
local gate does the same on this machine.

**Staging and the authorized move.** `.github/` is protected for
workflow sessions, so the workflow is staged under tools/release/
(the pins-stale precedent). Nothing in the file names its own
location — the contract test refuses the string "tools/release" in
it — so the move is a pure `git mv` to
`.github/workflows/release-binaries.yaml`; the contract test
resolves the file at either path and fails if both exist (the move
must not leave a copy behind). The authorized session's steps, in
order: the git mv, `make test lint`, commit and push to the default
branch, then the tag push; MOVE.md is the runbook.

**Draft-only, one create, no mutation.** The release job refuses
any release already present for the tag — draft or published —
before creating, then creates the draft with all five files in one
`gh release create --draft --verify-tag` call. Two earlier designs
were rejected in review. The first updated the existing draft with
`gh release upload --clobber`: `--clobber` deletes old assets before
uploading, the existence check did not distinguish a draft from a
published release, and a rerun would have replaced published assets —
bypassing the human validation between draft and publish. The second
guarded the create with `gh release view`, discriminating a missing
release from a lookup failure by gh's stderr. That guard is unsound
twice over: the by-tag endpoint `gh release view` resolves through
serves published releases only (GitHub's REST docs for "Get a
release by tag name"), and in hosted gh a failed REST lookup plus a
negative draft lookup can still print exactly "release not found"
(cli/cli#15101) — the script would then create over an existing
release. Its claimed API backstop is also false: GitHub permits
duplicate drafts, including for a tag that already has a published
release (cli/cli#6493), so a second create does not fail
`already_exists`. The delivered lookup asks the one endpoint that
answers the question: `gh api --paginate` over
`repos/{owner}/{repo}/releases`, which lists drafts to the push
access the job's write-scoped token holds (GitHub's REST docs for
"List releases"), printing every `tag_name` — one raw name per line,
with complete pagination and exit 1 on HTTP error, each verified
read-only against gh 2.102.1 (213 of a public test repo's 213
releases listed; a missing resource fails with the error on stderr).
The script matches the tag exactly (`grep -Fx`, whole line, fixed
string) and refuses on the match — a near-miss name, a longer name
ending in the tag, or an empty list is a missing release — while a
failed listing refuses too, never read as an empty list. The
match's grep carries no `-q`, and that is load-bearing: `-q` exits
at the first match, a listing larger than the pipe buffer (from
roughly 5,000 releases on) then SIGPIPEs the printf feeding it,
and `set -o pipefail` reads that 141 as no-match — the refusal
would invert into a duplicate draft (found by adversarial probing
of the shipped script in review). Without `-q` grep drains the
pipe, so the pipeline's status is grep's own; the attach test
pins the regression with a listing past the buffer and the tag
first;
`--verify-tag` refuses a tag missing on the remote. The remaining
race — two runs for one tag, the second run's listing landing before
the first run's create — is closed by serialization, not detection:
the release job holds a concurrency group keyed on the tag with
`cancel-in-progress: false`, so the queued run waits and then
refuses on the first run's draft; a running upload is never
canceled. The failed-run discipline is documented, not automated: a
run that fails after the create leaves a draft; the next run refuses
it; the operator deletes that draft on the repository's Releases
page after opening it and confirming it is the one marked Draft —
never by tag name from the CLI, because a tag can carry both a
draft and a published release and a tag-scoped delete can hit
either; a published release is never deleted to re-run a build —
fix forward with a new tag.

**Tag fidelity: the tag must still name the built commit.** The
per-tag concurrency serializes release jobs, not tag updates, and
`gh release create --verify-tag` checks only that the tag name
exists on the remote — a tag force-pushed to another commit after
the release job's checkout would attach one commit's binaries to
another commit's tag. Three layers close it. First, the checkouts
themselves: the pinned actions/checkout fetches the tag ref and
fails the job unless it peels to the event commit ("The ref ...
does not point to the expected commit ... may have been updated
after the workflow was triggered" — read from the action's source
at the pinned SHA), so a move before any job's checkout never
builds a draft, and the event commit, `GITHUB_SHA`, is what every
job builds. Second, the attach step resolves the tag as the remote
holds it immediately before the create — one authenticated `git
ls-remote --exit-code origin "refs/tags/<tag>" "refs/tags/<tag>^{}"`
— taking the peeled ref's sha when the remote reports one, else the
direct ref's, and refusing a failed lookup (any non-zero exit, the
missing tag's exit 2 included), a lookup that matched no exact ref,
and any sha other than `GITHUB_SHA`. The resolution goes through git
ref patterns rather than gh's REST API because a REST path
interpolates the raw tag name, and "#", quotes, and percent signs
are all legal in a tag name — found in review and verified live,
read-only: `gh api .../git/ref/tags/v2.60.0#not-a-real-tag` against
cli/cli returns the PREFIX tag v2.60.0's ref (a matching prefix tag
could satisfy the commit guard while the release tag points
elsewhere), while `git ls-remote` with the same name matches
nothing and exits 2, and a "%" could inject an encoding the server
decodes differently. A ref pattern matches the name literally — ref
names cannot contain the pattern characters — and one round trip
replaces the earlier two (ref lookup plus tag-object peel), peeling
server-side and recursively: a nested annotated tag marking the
built commit now resolves to it where the earlier type-walk refused
the shape, and a tag naming a tree or a blob is refused by the
comparison itself, its sha not being a commit's. Patterns also
tail-match longer ref names (verified: the pattern refs/tags/v1.0.0
also matches a ref named refs/tags/refs/tags/v1.0.0), so the
selection is on the exact ref. The one request authenticates with
the job token through git's environment config — the same
Authorization extraheader checkout uses, scoped to github.com, in
no config file and no process arguments — because anonymous git
from a hosted runner is rate-limited. Third, the residual window
— the instant between the attach step's resolution and its create
— is closed by the operator: the draft's notes record the built
commit, and the release procedure (MOVE.md step 4,
docs/maintenance.md) has the operator confirm the remote tag still
names it before publishing, querying both of the tag's refs and
preferring the peeled line when one appears (the repository's own
tags are lightweight — confirmed against v0.1.2 — for which a
peeled-only query prints nothing). The ref shapes were verified
read-only (cli/cli's v2.60.0 is a lightweight tag naming its
commit directly; git/git's v2.45.0 is annotated, its direct ref
naming the tag object and its peeled ref the commit), and the
attach test proves both resolution paths and every refusal offline
against the stub. Release tags must never be moved; fix forward
with a new tag.

**Verification division of labor.** The local gate proves the build
contract and every artifact on this host: formats, embedded
CGO_ENABLED settings, checksum manifest shape and verify, the
checksum target's failure contract, all four platform smokes, the
darwin state-walk cgo proof, and its negative control. The two Go
tests in tools/release/ prove the staged file: the contract test
holds its structure (trigger, matrix, dependencies, per-tag
serialization, permission scope, pins,
no-publish/no-secret/location-independence) with a focused mutation
table over the real file — parsed assertions only, plus byte-level
bans that fail closed, since substring requirements on script text
can be satisfied by comments — and the attach-step test executes the
real attach script against a stub gh and a stub git, proving the
draft discipline as behavior: an exact-tag match refused with no
write attempted (the fixture holds the tag twice — a draft and a
published release may share one — among near-miss names, and a tag
containing a double quote is matched literally; a further fixture
lists the tag first in a listing larger than the pipe buffer,
pinning the match-grep's no-`-q` drain), a failed listing refused
with its error shown, near-miss names and an empty list becoming a
missing release, the tag resolution holding through both the
lightweight and the annotated path to exactly one draft create with
`--draft`, `--verify-tag`, the five files, and the built commit in
its notes — the resolution asked for by the tag's full name,
"#"-carrying names included, never a prefix — and a moved tag, a
failed or missing lookup, a lookup that matched no exact ref (even
one whose only line carries the built commit's sha), and a failed
create all refused with the failing tool's error visible. What no
local test can prove is
the workflow's execution on hosted runners; that validation is the
authorized session's step on the remote draft (MOVE.md steps 3–4),
including the darwin state-walk cgo proof on a daemon-bearing macOS
machine — hosted macOS runners ship no Docker daemon, which is why
the workflow's own darwin smoke is `--help` only.
