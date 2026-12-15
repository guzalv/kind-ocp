# Docs split — lean PLAN.md and the agent worklog

Retroactive backfill note: this entry is the convention's first entry, written
with the change itself.

## 2026-12-15 — forward-only pass: roadmap collapsed to pointers, design records condensed

**Status:** Landed (branch `docs/plan-split`)  **Commits:** this branch, after `61ce049`

### What
PLAN.md 3175 → ~820 lines: §7's twenty completed items collapse to one-line
pointers (design record + worklog); unchecked items keep full text. The ten
design records were condensed by a rewrite team to standing knowledge only.
`docs/README.md` codifies the writing rules; the worklog is the sole home of
change history.

### Why
Owner direction: docs must contain only what is relevant going forward —
review-round fix logs, increment landing narratives, and refuted-diagnosis
retellings were noise for anyone working on a topic next month.

### Decisions & trade-offs
- Checked items keep their exact checkbox + title so the conductor's
  increment gating is unchanged; the per-item spec text of completed items
  is history and lives in the worklog.
- New rounds' scope nodes write new items in full per the §7 intro.
- The worklog keeps its dense historical entries deliberately — traceability
  is its purpose; conciseness applies to PLAN and design records.

### Follow-ups
- Wire the rules into the round agents (`.opencode/agents/dev.md`,
  `writer.md`, `docs-reviewer.md`) once the in-flight P3 round completes.

## 2026-12-15 — PLAN.md split into lean roadmap + topic design records; agent worklog adopted (fb21116)

**Status:** Landed (branch `docs/plan-split`)  **Commits:** `fb21116`

### What
`docs/PLAN.md` went from 12710 to 3174 lines. §1–§7 stay; the ten §8–§17
design-record bodies moved verbatim to `docs/design/<topic>.md`; each leaves
a one-line stub keeping its § number. The three appended roadmap blocks
(inside old §8 and §9 ranges) consolidated into one contiguous §7.
`docs/agent-worklog/` adopted with `README.md` as format source.

### Why
PLAN.md had become a 12.7k-line file mixing roadmap, architecture, and ten
appended design records. The conductor and the queue watcher only need the
roadmap; humans need topic-scoped records.

### How
Deterministic slicing (heading segments; first roadmap-checkbox line splits
§8/§9 bodies from the appended blocks) with a byte-exact reconstruction
assert — zero content loss by construction.

### Decisions & trade-offs
- Kept §1–§7 and all § numbering intact: every `docs/PLAN.md §N` reference
  in code comments, check-pins user-facing strings, and workflow comments
  still resolves via the stubs. Rejected rewriting those references —
  churn in code/tests/`.github/` for no reader benefit.
- Kept the roadmap item text verbatim (including long checked-off specs):
  the conductor reads those items semantically; trimming them changes
  round behavior. Rejected a "summary-only" roadmap.
- Worklog entries cite PR numbers where the change landed through a PR
  (the rule everywhere once development moves to the StackRox monorepo);
  historical direct-to-main landings cite commits/run IDs.

### Testing / verification
Byte-exact reconstruction assert passed; 20 roadmap checkboxes preserved;
junctions reviewed; `git diff --check` clean.

### Follow-ups
- Wire the worklog mandate into the round agents (`.opencode/agents/dev.md`)
  after the in-flight P3 round completes — not mid-round.
- The writer agent's "read PLAN.md §12" pointer must become
  `docs/design/readme-rework.md`.
- P3's roadmap item and §17 appends (landing on main in parallel) will
  conflict-merge into the consolidated §7 — expected, owner accepted.
