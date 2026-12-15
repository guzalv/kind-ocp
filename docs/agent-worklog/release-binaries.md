# Release binaries — the make release targets and the tag-push workflow

Retroactive backfill (2026-12-15): reconstructed from git history, design records, and the ledger; not written at implementation time.

Standing rationale — the darwin-cgo decision, the draft discipline, the
tag-fidelity layers, and the verification division of labor — lives in the
design record: [docs/design/release-binaries.md](../design/release-binaries.md)
(§11). This file records the change events.

## 2026-12-10 — v0.4.1 and v0.4.2 published (dead-pin patch releases)

**Status:** Landed  **Tags:** v0.4.1 → `3432fe8` (published 03:25:16Z, draft 476128136), v0.4.2 → `9f5050e` (published 14:44:24Z, draft 476821483)

### What
Two same-day patch releases. v0.4.1 = v0.4.0's feature set plus the live
machine-config pin (the emergency repin), the scc/CO fixes, the api 5.x pin,
the CRD-prerequisites round, and the reworked README. v0.4.2 = v0.4.1 plus
machine-config re-pin #3, the service-ca re-pin, the CO dev-feed repin, and
the StackRox 500.0.1 chart pins.

### Why
Upstream 5.2-tag digest GCs killed the previous release's pins. Every
cold-daemon full-profile create through the released binary failed at the
machine-config layer. Fix forward with a new tag — a published release is
never deleted or re-cut.

### How
Release sequence per docs/maintenance.md: push main, cut a lightweight tag
(ls-remote verified), let the release-binaries workflow build and create the
draft, validate the draft, then publish. v0.4.2 validation: 5 assets,
SHA256SUMS verifies, go1.27.4, CGO 1/1/0/0, `--help` smokes, darwin state-walk
both arches, alpine refusals, tag-names-commit.

### Testing / verification
- One workflow flake on v0.4.2: the darwin job was cancelled by runner infra
  at 15m1s (no failed step). `gh run rerun --failed` fixed it; all four jobs
  then green.
- Both releases' drafts fully validated before publish per the checklist.

## 2026-12-09 — v0.4.0 published

**Status:** Landed  **Tag:** v0.4.0 → `4beb250` (published 07:07:48Z)

### What
Release-binaries run 48248570514 success. Draft 474798380 fully validated:
5 assets, checksums verify, go contract go1.27.4 = go.mod, CGO_ENABLED 1 on
darwin / 0 on linux, `--help` smokes (darwin arm64 native plus amd64 under
Rosetta, linux in alpine), darwin state-walk cgo proof both arches, linux
docker-less refusal both arches, tag-names-commit.

### Why
Carried the machine-config layer (real MCO CVO-less, opt-in worker nodes, the
StackRox consumer proof), fully parallel create, `list -o json`, the docs
overhaul, and the service-ca emergency repin.

## 2026-12-01 – 2026-12-07 — v0.2.0, v0.2.1, v0.3.0 published through the new workflow

**Status:** Landed  **Tags:** v0.2.0 (2026-12-01, run 46651457269 — first binary release), v0.2.1 → `267aa04` (2026-12-04, run 47324402860, draft 469065463, published 11:27:37Z), v0.3.0 → `b705732` (2026-12-07, user-confirmed, draft 471930843, published 07:17:51Z)

### What
Each tag push: the workflow builds the four artifacts plus SHA256SUMS, smokes
per platform, and creates the draft. An authorized session then validates the
draft — 5 assets fetched by name, `shasum -c`, `file(1)` and `go version -m`
contracts, `--help` smokes, darwin state-walk cgo proof, tag-names-commit —
before `gh release edit --draft=false`.

### Decisions & trade-offs
- v0.3.0 was cut at the gated commit `b705732` while main carried one docs-only
  commit on top — the tag-below-main shape v0.2.1 also used. Release tags
  always name a gated commit.

## 2026-12-01 — The release round merged; workflow moved into .github/ (8278268, 2495882)

**Status:** Landed  **Commits:** `0574e7e`, `481df1e`, `5b3e3e1`, `c50a2de` (increments with review rounds), `ed3c0de`, `49d2269`, `b7b7184`, `0030610` (review rounds), merge `8278268`, authorized move `2495882`

### What
The product surfaces: `make release` targets (four binaries plus the
assembly-only `make release-checksums`), `tools/release/local-gate.sh`, the
staged tag-push workflow, the README "Release binaries" section, the
docs/maintenance.md release procedure, and the §11 design record.

### Why
Roadmap item: consumers need no Go toolchain. It unblocked the README's curl
install line.

### How
The round ran in the repo's first per-round worktree (branch `release-round`,
run_00mx4dxlx8_108d0fd7b277). The workflow staged under `tools/release/` —
`.github/` is protected, the pins-stale precedent — with location-independent
content, so the authorized move was a pure `git mv` per `tools/release/MOVE.md`
(removed once it landed).

### Decisions & trade-offs
- Review rounds rewrote the release job's draft discipline: listing-based
  refusal with the pipe-draining guard (`ed3c0de`, `b7b7184`), the tag-fidelity
  guard through `git ls-remote` exact-ref resolution (`49d2269`, `0030610`).
  Rejected designs — `gh release upload --clobber`, a `gh release view` guard —
  are recorded with their evidence in the design record.
- The `version` command increment 1 built was vetoed in review: `file(1)`,
  `go version -m`, and `--help` already prove platform identity and execution
  (`481df1e`).
- Linux builds CGO_ENABLED=0 (static ELF, runs on musl). Darwin keeps
  CGO_ENABLED=1 — the state tree's extended-ACL checks fail closed without
  cgo, so darwin cannot be cross-built from linux (design record).

### Testing / verification
- Local gate ALL PASS: formats, embedded CGO settings, the checksum target's
  failure contract, four platform smokes, the darwin state-walk cgo proof, and
  its negative control.
- Two no-network Go tests hold the staged workflow to its contract and execute
  the attach script's real script against a stub gh and a stub git.
- The merge into main was clean (disjoint PLAN.md regions).

### Follow-ups
- v0.2.0 was tagged the same day — the 2026-12-01 entry above.
