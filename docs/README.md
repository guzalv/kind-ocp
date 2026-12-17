# kind-ocp docs

- `PLAN.md` — objective, design decisions, architecture, testing
  strategy, risks, and the roadmap (§7). Lean by design:
  high-level items only.
- `design/<topic>.md` — standing design record per topic: what a
  maintainer needs to work on that topic (formerly the §8–§17
  appendix of PLAN.md; § numbering preserved for cross-references).
- `agent-worklog/<topic>.md` — traceability: one dated entry per
  landed change.
- `reference.md` — user-facing configuration reference.
- `qualification.md` — the contract a downstream product test must
  satisfy to move its presubmit from OCP to kind-ocp; the parity
  protocol and the periodic OCP lane.
- `maintenance.md` — maintainer procedures (releases, pin bumps).
- `troubleshooting.md`, `comparisons.md`, `github-actions.md` — as named.

## Writing rules

Docs keep only what is relevant going forward: the current design,
binding decisions and the reason they hold, constraints, procedures,
and open items.

Change history — what landed when, review-round fixes, refuted
hypotheses, round narratives — lives only in `docs/agent-worklog/`.

Link, don't restate: point at the design record, the worklog, or the
code instead of copying content. Short sentences, one idea each; no
marketing adjectives; preserve hedges.
