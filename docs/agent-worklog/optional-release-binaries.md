# Optional release binaries for consumer actions

2026-12-17: timed the direct v0.4.4 `kind-ocp-linux-amd64` release
asset download plus its same-release `SHA256SUMS` retrieval and local
SHA-256 verification. The direct endpoint was
`https://github.com/stackrox/kind-ocp/releases/download/v0.4.4/`.
The binary was 74,344,321 bytes; the manifest was 350 bytes. Both
downloaded from GitHub's release-asset host. Total elapsed time was
2.677 seconds, below the owner's 32-second cutoff (64.87-second
median cold `go install`; 2x minimum). An independent re-run measured
1.65 seconds. The calculated checksum
`1d4e4208d9b453690c4265f56d32df8bab592587a449e1134a6d365d15730791`
matched the v0.4.4 manifest entry, so the owner's gate passed and
implementation proceeded.

Added `use_release_binary` to the staged create/delete actions.
Omitted input keeps source installation as the default. The opt-in
step reuses the repository's root `install.sh` with an explicit
`--version` and a runner-local `--bin-dir` — no second installer:
platform mapping, pinned-asset and manifest download, and SHA-256
verification stay in the one script whose contract
`tools/release/install_test.go` already pins. The opt-in clears any
ambient `KIND_OCP_INSTALL_BASE` so a calling workflow cannot redirect
the download, runs the installer through `ko_run_tool` so its output
is log-sanitized, and fails without a `go install` fallback.
`ACTION_INSTALLER` resolves the installer as
`${{ github.action_path }}/../../../install.sh`, correct in the
final `.github/actions/` layout; the staging gate maps it onto the
same repo-root file. The validation step refuses a `kind_ocp_version`
that is not one URL path (no `.`, `..`, or empty segments), because
the tag is interpolated into install.sh's download URL.

Review round 8 removed the parallel installer and its Python contract
suite (`action/install-release.sh`, `action/test-install-release.py`)
in favor of the reuse above, and replaced grep-only branch checks
with an executable probe of both actions' real install steps
(`tools/local-gate.sh` smoke probe 14): the default branch invokes
only `go`, the opt-in branch invokes only `install.sh` with the tag
and bin dir pinned and the ambient base cleared, and a corrupted
asset fails the step without a `go` fallback or a `GITHUB_PATH`
write. The gate no longer needs python3.

Verified locally on 2026-12-17: `tools/local-gate.sh yaml` and
`smoke` passed, including probe 14 against the real step scripts and
the real `install.sh` over a local `file://` fixture release tree;
`go test ./tools/release/` passed. The roadmap box stays open:
hosted Linux runner validation remains pending placement of the
staged action under `.github/actions/`, an authorized self-test
update to select the opt-in, and a green run of that self-test.

Authorized placement on 2026-12-17: copied the staged create,
delete, and lib.sh over the operative `.github/actions/` files and
removed the staged copies, so the gate resolves the operative tree.
Enabled `use_release_binary: 'true'` on both the create and delete
steps of `.github/workflows/action-self-test.yaml` — that dispatch
is the hosted Linux proof. Clarified in `docs/github-actions.md`
that the input needs an action ref that carries it (the v0.4.4
manifests predate the input). The three untracked round-8 leftovers
under `action/` (`install-release.sh`, `test-install-release.py`,
`__pycache__/`) stay untracked and out of the PR.

Hosted proof on 2026-12-17: `action-self-test` run 50110364222 on
branch `wishlist5-release-binaries` (PR #31) succeeded in 5m54s —
the create and delete steps both installed the v0.4.4 release
binary through the checksum-verified path, the clusters output
carried exactly two Ready-node clusters, and the deletion left no
containers, list rows, or state directory. Roadmap box checked.
