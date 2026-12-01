# Moving the release workflow into place

`workflow.yaml` beside this file is the release-binaries workflow,
staged here because `.github/` is protected for workflow sessions (the
same authorized-move pattern the pins-stale workflow used). It is
complete and operative as-is: nothing in it names its own location,
so the move changes no behavior, and the contract test
(`workflow_contract_test.go`) holds the file to the same invariants at
either path — `make test` stays green through the move. Once the move
is done, the workflow lives at `.github/workflows/release-binaries.yaml`
and the staging language below describes the pre-move state.

Steps for the authorized session (the only one that may edit
`.github/` and push):

1. Move the file and let the gates prove the move was pure:

       git mv tools/release/workflow.yaml .github/workflows/release-binaries.yaml
       make test lint

   The contract test resolves the workflow at the operative path now;
   both existing at once fails the test (the move must not leave a
   copy behind).

2. Commit and push to the default branch.

3. Push a `v*` tag. The workflow builds the four artifacts, smokes
   each on its platform, and creates a DRAFT release of the tag with
   the five files in one `gh release create --draft --verify-tag`
   call. It never publishes and never updates: before creating, the
   release job lists every release of the repository through
   `gh api --paginate` — the REST list serves drafts to the push
   access its write-scoped token holds, unlike `gh release view`,
   whose by-tag endpoint serves published releases only — and refuses
   if any release carries the tag exactly; a failed listing refuses
   too. The release job is serialized per tag (a queued run for the
   same tag waits; a running one is never canceled), so a re-run
   cannot race its listing past the first run's create, and
   `--verify-tag` refuses a tag missing on the remote. The tag must
   also still name the commit the run built when the draft is
   created: the job asks the remote for the tag's exact ref pair
   through one authenticated `git ls-remote` — the peeled `^{}`
   ref is the commit an annotated tag marks, and a lightweight
   tag's own ref is its commit — and refuses unless that is the
   event commit the checkouts verified and built. Release tags
   must never be moved; fix forward with a new tag.

4. Validate the draft on the remote before publishing:

   - Download the five assets of the draft release.
   - `chmod +x` the four downloaded binaries — browser downloads
     land without the execute bit.
   - Verify the manifest: `sha256sum -c SHA256SUMS` on linux,
     `shasum -a 256 -c SHA256SUMS` on macOS.
   - Smoke each artifact on its platform — the same smokes
     `local-gate.sh` runs: `--help` exits 0 with the usage banner for
     all four; the linux binaries also refuse a `kubeconfig` probe
     inside a socket-less `alpine:3.20` container with "kind-ocp
     requires Docker"; on a macOS machine with a Docker daemon, the
     darwin binaries also walk the state tree read-only (the cgo
     proof — hosted macOS runners ship no daemon, which is why the
     workflow's own darwin smoke is `--help` only).
   - Confirm the tag still names the build commit: the draft's notes
     record the commit the run built, and it must be what the tag on
     the remote names — `git ls-remote origin "refs/tags/<tag>"
     "refs/tags/<tag>^{}"` prints the tag's refs: a lightweight tag
     (what `git tag` creates) prints one line, its ref naming the
     commit, while an annotated tag prints two, its ref naming the
     tag object and the peeled `^{}` ref naming the commit — take
     the peeled line's sha when both appear, otherwise the single
     line's — or read the commit off the tag's page on the
     repository. If the tag names another commit, do not publish:
     delete the draft and fix forward with a new tag. Never move a
     release tag.
   - Check the draft's release notes and the artifact list on the
     release page: exactly the five files, no more.

5. Publish: `gh release edit <tag> --draft=false`, or the release
   page's publish button.

If a run fails, fix the cause and re-run the failed jobs. A run that
failed after the create leaves a draft behind, and the next run
refuses it — delete that draft before re-running: open the
repository's Releases page, find the draft for the tag, open it,
confirm it is the one marked Draft, and delete it there. Do not
delete by tag name from the CLI: a tag can carry both a draft and a
published release, and a tag-scoped delete can hit either. Never
delete a published release to re-run a build: a published release
was validated by a human; fix forward with a new tag. The same
procedure, written for the release cutter rather than the mover, is
in docs/maintenance.md ("Release binaries").
