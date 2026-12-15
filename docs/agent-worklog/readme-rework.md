# README rework: general value, CO-neutral defaults

Retroactive backfill (2026-12-15): reconstructed from git history, design records, and the ledger; not written at implementation time.

## 2026-12-01 — security and review rounds on the CI install example (readme round, run_00mx588293)

**Status:** Landed  **Commits:** `9966d29`, `e507345`, `720c753`

### What
Three gate rounds on the README's pinned CI install example. The
interactive quickstart pipe stayed (explicitly requested); only the
CI block changed. Full rationale: docs/design/readme-rework.md (§12),
"The security round on the README's CI install example".

### Why
- `9966d29` (security): a POSIX pipeline reports the last process's
  status, so a failed script fetch left the whole `curl | sh` line at
  0 — a CI job then ran a previously installed binary instead of the
  pin.
- `e507345` (review): errexit exempts the left side of `&&`, so the
  gated block still let follow-on commands run and exit 0.
- `720c753` (review): the block installed the pin but never put
  `~/.local/bin` on PATH, so a later bare `kind-ocp` in the same step
  ran whatever binary the runner already carried.

### How
The documented block fetches to a private `mktemp` file, every line
propagates its own failure (`|| exit $?`), an EXIT trap removes the
file, and the last line exports
`PATH="$HOME/.local/bin:$PATH"`. Tests extract the README's own block
so the tested text cannot drift from the documented one:
`TestReadmeCIInstallExampleFailsClosed` (runs the block against a
404ing fixture plus a follow-on marker under plain `sh` and
`bash -e -o pipefail`) and `TestReadmeCIInstallExampleRunsThePin`
(decoy binary ahead of the install dir; the follow-on must run the
pin). All mutations restored bit-exact.

### Testing / verification
At each fix: `go vet` clean, `go test -count=1 ./...` all 33
packages ok, `-race` ok on tools/release, golangci-lint 0 issues.
The failure shapes were reproduced live against the real URL (which
404ed until the branch landed).

### Follow-ups
Round's last bounce; the round integrated 2026-12-01 (main pushed
`2495882..720c753`, authorized session), install.sh live, the pipe
validated against the published v0.2.0 release.

## 2026-12-01 — four review rounds on install.sh

**Status:** Landed  **Commits:** `41f2919`, `4d8b5ff`, `4594913`, `563c967`

### What
Successive review rounds on the quickstart's install.sh and its
contract tests. Rationale: docs/design/readme-rework.md (§12), "The
review round on install.sh" through "The fourth review round".

### Why
Each round reproduced a real failure: umask 002 bricked the first
`kind-ocp` command (`41f2919`); the verified binary published
group-writable for the mv-to-chmod interval, and a caller's
`.curlrc` with `location` broke the latest probe (`4d8b5ff`); a
cross-filesystem `mv` destroyed a working binary on ENOSPC
(`4594913`); a directory appearing at the target mid-download
reported false success (`563c967`).

### How
- Missing install directories created under `umask 022`; the binary
  `chmod 0755` in staging before the move so it never crosses at
  0664; existing directories never chmodded.
- The redirect probe carries `--no-location`; assets download from
  one resolved tag, not per-asset `latest`.
- Staging lives inside the bin directory
  (`mktemp -d "$bin_dir/.kind-ocp-install.XXXXXX"`), so the final
  `mv` is a same-filesystem atomic rename; the directory-target
  guard runs immediately before it.
- Sequence: mkdir → staging → download → checksum → chmod → guard →
  `mv`.

### Testing / verification
Every fix pinned by a named test (umask safety, leaves-existing-dirs
alone, resolves-latest-once, curlrc redirects, stages-inside-bin-dir,
failed-staging-write preserves the existing binary, refuses
directory target in both before-run and mid-download subtests).
Every guard proven to bite by mutation, and the ENOSPC and
directory-target shapes reproduced live (Ubuntu 24.04 tmpfs; a 3 MiB
HFS+ disk image on the development Mac).

## 2026-12-01 — increment 2: the README rework proper (quickstart, install.sh)

**Status:** Landed  **Commits:** `5f2b489` (spec: `e3c501d`, `6de5bc1`)

### What
The general-value intro; StackRox/CO reframed as recipes alongside
Strimzi; the quickstart (statement → install line → `create` → real
`kubectl get nodes` / `get clusterversion` output, captured live); a
new POSIX-sh `install.sh` at the repo root with contract tests in
`tools/release/install_test.go`; the pins table dropping the
proof/example rows; two fresh performance anchors (`--count 1` 54 s,
`--count 6` 109 s) replacing the count×profile rows.

### Why
The README was framed by StackRox/CO — the intro's second sentence
was their dependency list. Roadmap points 1–5 (docs/PLAN.md §7,
"README rework").

### How
- install.sh resolves the newest published release by following the
  `releases/latest/download` redirect (no gh CLI, no token), maps
  platforms via `uname`, verifies the artifact against SHA256SUMS,
  refuses unknown platforms, never uses sudo. `--version` pins,
  `--bin-dir` overrides, `KIND_OCP_INSTALL_BASE` is the single test
  hook.
- Scope addition flagged for review: the CLI root command's `--help`
  description carried the old StackRox/CO framing and was reframed
  with the intro.
- The spec's install line changed twice by user request before
  implementation: platform-substituting one-liner (`e3c501d`) →
  install.sh pattern (`6de5bc1`).

### Decisions & trade-offs
- Checkout vs released defaults stated under the pins table: the
  v0.2.0 tag predates `scc-probe`, so a released binary's defaults
  can lag the checkout's.
- Serving from `main` makes the script mutable; the README states
  the trust boundary plainly (piping executes repository-controlled
  code; the checksum is transport integrity).

### Testing / verification
Contract tests execute the real script against a localhost fixture
tree: platform mapping (PATH-shimmed uname), checksum refusal
(mutation-proven), pinning, bin-dir override, `sh -n`, and a
byte-level sudo ban. Live-validated against the published v0.2.0
release; the six-cluster anchor ran with all clusters verified and
zero FAIL/SKIP lines.

### Follow-ups
- The quickstart URL 404ed until the branch landed on main (no push
  authorized in the round); validated live right after integration.
- The docs round later condensed the README again (`e0fcef6`,
`f364165`, 2026-12-07).

## 2026-12-01 — increment 1: de-CO the scc-admission default (scc-probe)

**Status:** Landed  **Commits:** `4d05476`, `3174596`

### What
The scc-admission layer's `defaultWatchedNamespace` became
`scc-probe`: a plainly-generic namespace the live probe still
mutates, so full-profile `verify` keeps proving admission end to end
out of the box. `openshift-compliance` survives only as the CO
proof's install namespace. Rationale: docs/design/readme-rework.md
(§12), "The scc-admission default namespace".

### Why
The old default baked the Compliance Operator's namespace into the
general product's default. Roadmap point 6 (docs/PLAN.md §7).

### How
The proof's linkage became explicit instead of defaulted:
`internal/verify/compliance` exports `OperatorNamespace`, and the
proof's consumer creates its clusters with
`layers.scc-admission.watchedNamespaces` pointing there. The review
round (`3174596`) built the proof's test through `testClientAt`
plus a config tweak and de-overstated the sccadmission package doc.

### Decisions & trade-offs
Upgrade note recorded: a cluster created under the old default
carries a registration scoped to `[openshift-compliance]`; the next
`create` converges the scope to `[scc-probe]`, and a stale-config
`verify` FAILs naming the drifted scope, by design.

### Testing / verification
Unit tests follow the new default; the scc-admission integration
test asserts the new scope. Review-round re-run:
TestComplianceOperatorFitness PASS (172 s, both clusters real
ocp4-cis results).
