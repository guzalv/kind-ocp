# Agent Worklog

Traceability record for changes made by agents (flowgraph rounds and
session work). One file per topic (`<topic>.md`, kebab-case). Every change
set — a PR, a round's merge commit, or an authorized-session push —
appends an entry here, committed **with the same change** it describes.

When a change lands through a PR (the rule everywhere once development
moves to the StackRox monorepo), cite the PR number and its merge commit.
For the historical direct-to-main landings in this repo, cite short
commit shas and the round's run id where known.

## Why this exists

Agent-driven changes land on `main` without a durable explanation of
*what* was done, *why*, and *which decisions/trade-offs* were taken.
Commit messages and PLAN.md increment records say what landed, not the
reasoning behind it. `docs/PLAN.md` now holds only the high-level roadmap;
the per-topic design records live in `docs/design/`. This directory is
the source of truth for per-change rationale, living next to the code.

## Format

One topic = one file. Append a dated entry per landed change (newest at
top). Template:

```markdown
# <Topic title>

## <YYYY-MM-DD> — <short headline> (<PR #NNN, or commits / round run id>)

**Status:** Landed | Reverted | Skipped  **Commits:** `<sha>` (…)

### What
Concise summary of the change.

### Why
Problem/motivation it addresses.

### How
Key implementation details — files, approach, anything non-obvious.
Deeper design rationale belongs in the topic's `docs/design/` record;
link it instead of restating it.

### Decisions & trade-offs
- Decision taken, and the alternative rejected (and why).

### Testing / verification
What was tested, including live-system checks.

### Follow-ups
Open items, debt deliberately avoided, links to related topics.
```

Keep entries terse but complete enough to reconstruct intent months later.
If a `docs/design/<topic>.md` record exists, link it and do not duplicate
its content — the worklog entry records the *change event*; the design
record holds the *standing rationale*. Style follows `docs/README.md`.

## Note on retroactive entries

The first batch of entries (committed 2026-12-15) was reconstructed from
git history, the `docs/design/` records, and the project ledger, to
backfill traceability for changes that landed before this convention
existed. They are accurate to the recorded history but were not written
at implementation time.
