# Moving the pins-stale workflow into place

The pins-staleness workflow is staged at
`tools/check-pins/workflow.yaml` because `.github/` is protected for
the automated sessions that develop this repository. This file
records the authorized-session steps that move it to its operative
path and remove this file once the move lands — the same shape as
the consumer-actions move (PLAN.md §8, executed per
`action/MOVE.md`, removed once it landed).

Everything happens in one authorized session, in order:

1. Move the file. A pure move — the workflow's content is
   location-independent by construction (nothing in it names the
   staged path; the job works from the repository root through
   `make check-pins`, and the contract test enforces that no edit is
   needed):

       git mv tools/check-pins/workflow.yaml .github/workflows/pins-stale.yaml

2. Post-move touch-ups, small and in the same session (the
   precedent's move session also edited other files):

   - `docs/maintenance.md`: the pins-staleness section's "staged at
     `tools/check-pins/workflow.yaml`" sentence names the operative
     path (`.github/workflows/pins-stale.yaml`) instead; drop the
     staging note and the MOVE.md reference.
   - `tools/check-pins/main.go`: the package doc's "the CI job staged
     in workflow.yaml beside this tool" wording names the operative
     path instead.
   - `tools/check-pins/workflow_test.go`: nothing — the contract test
     resolves the workflow at either known path
     (`tools/check-pins/workflow.yaml` or
     `.github/workflows/pins-stale.yaml`) and fails only when both or
     neither exists, so the move keeps it green with no edit.
   - `docs/PLAN.md` §9: the opening's staging sentence ("stages at
     `tools/check-pins/workflow.yaml`") names the operative path,
     past tense — the same edit the §8 record got in its move
     session.

3. Verify the move: run `make build test lint` (the contract test
   follows the workflow to the operative path on its own), commit
   and push, dispatch the workflow once (`workflow_dispatch`), and
   confirm the run is green with the complete report in the job log —
   exit 0, the inventory's 12 entries, every entry classified
   current, drifted, or excluded, zero unknown, no "checker
   pending". Confirm the Actions tab shows the weekly schedule
   (Wednesdays 04:23 UTC).

4. Remove this file in the same session once the move has landed
   (the precedent: `action/MOVE.md` was removed after its move):

       git rm tools/check-pins/MOVE.md
