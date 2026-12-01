# Moving the release workflow into place

`workflow.yaml` beside this file is the release-binaries workflow,
staged here because `.github/` is protected for workflow sessions (the
same authorized-move pattern the pins-stale workflow used). It is
complete and operative as-is: nothing in it names its own location,
so the move changes no behavior, and the contract test
(`workflow_contract_test.go`) holds the file to the same invariants at
either path — `make test` stays green through the move.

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
   each on its platform, and attaches them plus `SHA256SUMS` to a
   DRAFT release of the tag. It never publishes.

4. Validate the draft on the remote before publishing:

   - Download the five assets of the draft release.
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
   - Check the draft's release notes and the artifact list on the
     release page: exactly the five files, no more.

5. Publish: `gh release edit <tag> --draft=false`, or the release
   page's publish button.

If the draft is wrong, delete it and the tag, fix, and re-push the
tag; the workflow's `release` job also tolerates re-runs — it uploads
with `--clobber` into the existing draft.
