# 12. README rework — design record (§12)

Moved verbatim from docs/PLAN.md §12 in the 2026-12-15 docs split; the § number is preserved for cross-references.

### The scc-admission default namespace

The neutral default is **`scc-probe`**. Requirements the roadmap item
sets: the default must keep a namespace the live probe mutates, so
full-profile `verify` proves admission end to end out of the box (an
empty default that skips the probe is not acceptable); it must name no
consumer (the old `openshift-compliance` baked the Compliance
Operator's namespace into the general product's default). `scc-probe`
names what the namespace is under the default configuration — the
target of the layer's own admission probe — and nothing else; it is a
valid DNS-1123 label, created if absent, and consumers with a real
namespace to watch set `watchedNamespaces` explicitly, which the
README's config example now shows.

The CO proof's linkage to the layer became explicit instead of
defaulted: `internal/verify/compliance` exports `OperatorNamespace`,
and the proof's consumer (the tagged integration test) creates its
clusters with `layers.scc-admission.watchedNamespaces` pointing at
that constant — exported so the test's config cannot drift from the
namespace the proof installs into. The proof's own comment no longer
claims the layer watches its namespace "by default"; it states the
dependency (the scan's scanner pods need the UID injection there) and
where the scope is set. `openshift-compliance` survives exactly
there: as the proof's install namespace — its identity inside one
cluster, matching the operator's own suggested namespace in the
committed catalog manifests — and nowhere in the product's defaults,
tests, or README.

**Upgrade note (release note).** A full-profile cluster created under
the old default carries a registration scoped to
`[openshift-compliance]`. The next `create` under the new default
converges the scope to `[scc-probe]` (the apply rewrites the selector
values; the retired `openshift-compliance` namespace is left in
place, merely unwatched — the layer never deletes a namespace). A
`verify` run from a configuration that still expects the old default
FAILs naming the drifted scope, by design — the same
namespace-switch behavior the scc-admission integration test covers.
Consumers relying on the old default must set
`watchedNamespaces: [openshift-compliance]` explicitly.

### The quickstart's install line (increment 2)

The install line is the kustomize/starship pattern — a POSIX-sh
`install.sh` served from the repository root, piped to the shell —
which a user request (2026-12-01) substituted for the round's earlier
platform-substituting one-liner spec. The objective's "use the real
release URL for v0.2.0 assets" reconciles with the pattern like this:
the script resolves the newest **published** release by following
GitHub's `releases/latest/download` redirect (no gh CLI, no API
token) and downloads the binary and `SHA256SUMS` from that same base,
so the newest published release **is** the URL the quickstart uses —
v0.2.0 today, verified live (the redirect's `Location` names
`releases/download/v0.2.0/…`, and a real run of the script installed
the v0.2.0 darwin-arm64 binary, checksum-verified, Mach-O arm64,
`--help` running). `--version <tag>` pins, so CI can hold an exact
release. Automatic platform selection is preserved inside the script:
`uname -s`/`uname -m` map Darwin/Linux and x86_64/arm64/aarch64 onto
the four published artifacts, and an unknown platform is refused,
never guessed. `KIND_OCP_INSTALL_BASE` is the script's single test
hook (the documented override the contract tests use to serve a
fixture release tree from localhost); the trust statement beside the
line is in the README by the spec's requirement (reworded by the
review round below to state the actual boundary — piping executes
repository-controlled code, and the checksum is transport integrity).

The contract tests live in `tools/release/install_test.go` (the
release-surface package's precedent of executing the real script,
like `attach_step_test.go` executes the real attach step): a fixture
release tree served over localhost HTTP with a real `latest`
redirect, two tags for pinning, PATH-shimmed `uname` for all four
platform mappings plus the `aarch64` spelling, the real `curl`
exercising the redirect, and assertions that the mapped artifact was
requested through the latest shape, checksum-verified, installed
executable into `--bin-dir` and into the `~/.local/bin` default, with
the PATH hint printed exactly when the bin dir is off PATH. A
corrupted artifact is refused with nothing installed — proven to
bite by mutation (the comparison compiled out alone reproduces a
false success). Unknown platforms and unknown arguments are refused
naming the input with zero requests served. `sh -n` must parse the
script and a byte-level ban refuses any `sudo` anywhere in it (the
workflow-contract precedent: a stray match refuses, so a comment can
only cause a spurious refusal).

**Publish-sequencing caveat.** No push is authorized in this session,
so `raw.githubusercontent.com/guzalv/kind-ocp/main/install.sh` does
not resolve until this branch lands on `main`; the line's URL shape
is the same raw-content pattern every other repository file is
served through, and the script's own download path is what was
validated live against the published release. The v0.2.0 release
itself is published (the draft state the round opened under is
gone), so nothing else blocks the line.

### The README moves (increment 2)

- **Pins table.** Three proof/example rows dropped — the CO catalog,
  the StackRox charts, and the Strimzi catalog. The roadmap text
  names the first two (the Strimzi row postdates it and is the same
  category, "example only"); all three move nowhere because the
  example READMEs already carry them in full
  (`examples/{stackrox,strimzi}/README.md` "Pins and determinism")
  and the CO catalog's bump procedure stays in docs/maintenance.md.
  The table now holds the product's own inputs only, with a pointer
  sentence to the recipes' pins.
- **Checkout vs released defaults.** The v0.2.0 tag names 2495882 and
  predates `scc-probe`, so a released binary's defaults can lag the
  checkout's. The README states this under the pins table (v0.2.0 and
  earlier still default the scc-admission scope to
  `openshift-compliance`; the neutral default ships with the next
  release) and in the consumer-actions caveats (the `kind_ocp_version`
  input pin, not the checkout, decides what runs). The action pins
  themselves are untouched.
- **Performance anchors.** The count×profile rows (2×minimal 58 s,
  3×full 89 s) are replaced by two anchors measured fresh on the
  development machine (image-cached, fresh state root, profile
  `full`): `--count 1` 54 s (53.6 s measured) and `--count 6`
  109 s (108.8 s measured, all six clusters verified with zero
  FAIL/SKIP lines, ~0.9 GiB RAM per idle node container). The
  6-cluster run fits the 7.65 GiB daemon — the risk the round
  carried never materialized — and §5.2 records the capacity
  observation. The cold/warm/re-run/delete/verify rows keep their
  operations and measurements.
- **Scope addition, flagged for review.** The CLI root command's own
  long description carried the old framing ("…so StackRox
  Central/Sensor and the Compliance Operator can be deployed and
  work properly"), visible in every `--help` — including the released
  binary's, which is where the observation came from. It was
  reframed with the intro's general-value wording. No numbered point
  asks for it, but point 2's "not the project's framing" has no
  meaning if the binary argues otherwise; no test pinned the old
  text.

### The review round on install.sh and the quickstart (increment 2)

Four review findings, all fixed in `install.sh`,
`tools/release/install_test.go`, and the README:

- **umask 002 broke fresh installs.** `mkdir -p` under the caller's
  umask left a fresh `~/.local` 0775, and the released binary refuses
  a group-writable ancestor of its state root — so the installer
  bricked the very first `kind-ocp` command. Missing install
  directories are now created under `umask 022` (0755, what a normal
  umask would produce; the binary's own bootstrap creates `~/.local`
  0700 — both pass the non-group-writable ancestor check), existing
  directories are never chmodded, and the installed binary gets
  `chmod 0755` — an exact mode, because `mv` preserves the download's
  umask-born 0664 and `chmod +x` would leave it 0775 under umask 002
  (a one-line extension of the same finding: the review scoped
  directories, and the binary carried the identical group-write
  leakage). `TestInstallScriptUmaskSafety` runs the real script under
  umask 002 with the default bin dir and pins both halves;
  `TestInstallScriptLeavesExistingDirsAlone` pins the no-chmod half
  (an existing 0777 bin dir stays 0777). Both proven to bite: a plain
  `mkdir -p` and a `chmod +x` each fail exactly one of them.
- **The quickstart did not run from a stock PATH.** The installer's
  PATH hint cannot update its caller's shell, so the bare `kind-ocp`
  after the pipe failed with "command not found" whenever
  `~/.local/bin` was off PATH. The quickstart block now exports
  `PATH="$HOME/.local/bin:$PATH"` between the install line and
  `create` — the same export the installer prints as its hint. The
  recipes paragraph moved from between the benefit statement and the
  quickstart to after it, restoring PLAN §7 point 3's "nothing between
  the statement and the install/create flow". Retested live end to
  end: fresh HOME, umask 002, PATH without `~/.local/bin` — install,
  export, `list`, `create`, both kubectl commands, `verify`, `list`,
  `delete` (see the session evidence; the fresh HOME covered the
  installer's own paths, while the documented buildx prerequisite
  reached the run through the ambient Docker configuration — a later
  verification round established that boundary).
- **A directory at the target reported false success.** With
  `<bin-dir>/kind-ocp/` already a directory, `mv` moved the artifact
  inside it and `chmod` acted on the directory. The script now refuses
  a directory at the target path before moving;
  `TestInstallScriptRefusesDirectoryTarget` pins nonzero exit and no
  nested artifact (proven to bite by deleting the check).
- **`latest` was followed per asset.** A release published between the
  two fetches produced a binary from one release and a manifest from
  another — a safe checksum refusal, but an avoidable one. The script
  now resolves the newest release's tag once (a `curl -w
  %{redirect_url}` probe of the `releases/latest/download/SHA256SUMS`
  redirect, verified live against the published v0.2.0 release) and
  fetches both files from that tag's download path;
  `TestInstallScriptResolvesLatestOnce` flips the fixture's latest
  pointer after the first redirect and requires the install to still
  serve the resolved release with exactly one request through
  `latest` (the mutation back to per-asset following fails it with the
  predicted cross-release checksum mismatch). The README's trust
  paragraph was also rewritten to the actual boundary: piping the
  script executes repository-controlled code that chooses what to
  download and which manifest to verify against, so the checksum is
  transport integrity — not a bound on the repository; and the text
  now says `bash` (what the quickstart pipes to) instead of `sh`.

The test helper was simplified as the review's blocking item asked:
`mergedEnv` is gone — overrides append to `cmd.Environ()`, which
`os/exec` resolves last-wins for duplicate keys — and with it the
unused real-uname mode, its fallback values, and the plural
extra-path API (a single `pathPrepend` serves the one PATH-hint
case). The umask hook is one `sh -c 'umask N && exec sh "$@"'` wrapper
that leaves the test process's umask untouched.

### The second review round on install.sh (increment 2)

Three findings, all fixed in `install.sh` and
`tools/release/install_test.go`:

- **The verified binary was published group-writable.** The round
  above set the mode after the `mv`, so under umask 002 the artifact
  sat at the public path with its umask-born 0664 for the interval
  between the move and the chmod — a group member who could traverse
  the path could modify the already-verified bytes. The `chmod 0755`
  now acts on the verified artifact in the private temp directory,
  before the move: `mv` preserves the source mode, so the binary
  appears at the public path already 0755, and a chmod failure leaves
  any existing binary in place (it happens before anything is
  replaced). `TestInstallScriptUmaskSafety` verifies the mode at
  publication, not only at script exit: an `mv` shim on PATH records
  a mode-preserving copy (`cp -p`) of the artifact at the moment it
  crosses into the bin directory, and under umask 002 that copy must
  be 0755. Proven to bite: reverting to mv-then-chmod fails exactly
  that assertion (recorded mode 0664) while the at-exit assertion
  still passes — the final-mode check was structurally blind to the
  interval. Verified live the same way: umask 002 plus an `mv`
  wrapper against the published v0.2.0 release shows the artifact
  crossing at 0755, byte-identical to the installed binary.
- **The redirect probe followed a caller's redirects.** curl applies
  `~/.curlrc` to every invocation, and a config file with `location`
  made the probe follow the `releases/latest` redirect itself: the
  final response was the manifest body, `%{redirect_url}` came back
  empty, and the install failed (reproduced live by the review). The
  probe now carries `--no-location`, which overrides the config file
  (command-line options win); the asset downloads keep following
  redirects as they always did. The new test
  `TestInstallScriptLatestProbeIgnoresCurlrcRedirects` runs the real
  script with a `location` `.curlrc` and requires a successful
  install, and the test helper pins `CURL_HOME`/`XDG_CONFIG_HOME` to
  the run's home so no ambient curl config can leak into any run. Proven to bite: removing
  `--no-location` fails it with the empty-redirect refusal, the same
  failure the review reproduced live against GitHub.
- **The directory-target test checked a name `mv` never produces.**
  `mv` preserves the artifact's platform basename, so a deleted guard
  would nest `kind-ocp-<os>-<arch>` inside the directory while the
  test looked only for a nested `kind-ocp` — a false pass. The test
  now asserts the directory remains empty. Proven to bite: deleting
  the guard fails it; the mutant run nests `kind-ocp-linux-amd64`
  under the hermetic test (which shims Linux/x86_64 uname) and
  `kind-ocp-darwin-arm64` under the live mutation run on the
  development Mac — either way a name the old check never looked for.

The round also settled the evidence qualification the review asked
for: a `create` from a truly fresh HOME cannot run, because
`BuildImage` invokes `docker build --provenance=false`
(`internal/provider/kind/kind.go`, pre-existing, unchanged by this
branch) and Docker resolves the buildx CLI plugin through
`$HOME/.docker/cli-plugins` — without it the legacy builder rejects
the flag at the scc-admission layer. The README's prerequisite list
already carries the plugin, so this is a boundary on what a fresh-HOME
retest proves, not a defect; the earlier round's claim above is
qualified accordingly.

### The third review round on install.sh (increment 2)

One P1, fixed in `install.sh` and `tools/release/install_test.go`,
plus a docs-precision nit the round's verification had flagged:

- **A failed cross-filesystem install destroyed a working binary.**
  `mktemp -d` staged under the system temp directory, which can live
  on a different filesystem than the bin directory; `mv` across
  filesystems must copy, and a copy that fails partway has already
  replaced the destination when `mv` reports the error. The review
  reproduced it on Ubuntu 24.04 (`/tmp` against a 1 MiB tmpfs
  `--bin-dir`): GNU `mv` reported ENOSPC, the installer exited 1, and
  the existing executable had been replaced by a 1,048,576-byte
  partial file at mode 0700. Reproduced live on this Mac as well: a
  3 MiB HFS+ disk image as `--bin-dir`, the real v0.2.0 darwin-arm64
  artifact (67 MiB), and the 4d8b5ff script — `mv` reported ENOSPC
  and the pre-existing binary came back as a 2,883,584-byte partial
  Mach-O at mode 0700. The fix is structural: the staging directory
  is created inside the chosen bin directory
  (`mktemp -d "$bin_dir/.kind-ocp-install.XXXXXX"`), after the bin
  directory exists, so the download, the checksum, and the second
  round's chmod-before-move all happen there and the final `mv` is a same-filesystem rename —
  atomic, all-or-nothing. The EXIT trap is reused unchanged; no flags
  or fallback copy were added (the review's scope). One ordering
  consequence: the bin directory is now created before the download
  instead of after the checksum, so a failed install can leave an
  empty created bin directory behind — mkdir's idempotence and
  never-touch-existing-dirs contract make that harmless.
- **The new regressions.** `TestInstallScriptStagesInsideBinDir`
  pins the structure: an `mv` shim records the source operand it is
  asked to move, and that path must live inside the bin directory;
  the successful run must leave the bin directory holding only
  `kind-ocp` (the trap removes the staging directory). Proven to
  bite: reverting to bare `mktemp -d` fails it exactly at the
  location assertion ("staged in $TMPDIR/…, outside the bin dir — the
  final mv would cross filesystems"), and deleting the trap fails
  both new tests on the leftover staging residue.
  `TestInstallScriptFailedStagingWritePreservesExisting` pins the
  consequence: a `curl` shim writes a truncated artifact into staging
  and exits the way curl does on a mid-transfer error, while the
  latest probe still runs the real curl (`/usr/bin/curl`, present on
  macOS and the Linux CI image); the run must refuse naming the
  download, an already-installed binary must survive byte- and
  mode-identical, and no staging residue may remain. Proven to bite:
  mutating the script to download straight to the public path (the
  pre-staging pattern) fails it. Verified live with the fixed script
  on the same two-filesystem setup: curl's write failed partway on
  the full volume (error 56, ENOSPC), the installer exited 1 naming
  the download, and the pre-existing binary kept its sha256 and 0755
  mode with the staging directory gone.
- **Docs precision.** The second-round directory-guard bullet above
  said the mutant run nests `kind-ocp-darwin-arm64`; that is the live
  Darwin mutation, while the hermetic test (Linux/x86_64 uname shim)
  nests `kind-ocp-linux-amd64`. The bullet now distinguishes the two,
  as the round's verification asked.

### The fourth review round on install.sh (increment 2)

One P1, fixed in `install.sh` and `tools/release/install_test.go`:

- **A directory appearing mid-download reported false success.** The
  same-filesystem fix moved the bin directory's creation — and with it
  the directory-target guard — in front of the downloads, because the
  staging directory lives inside the bin directory. A directory that
  appeared at `<bin-dir>/kind-ocp` while the assets downloaded was
  then never seen: `mv` moved the artifact inside it and the installer
  exited 0. The review reproduced it with a checksum-valid localhost
  fixture that created an empty target directory when the artifact GET
  arrived: 4594913 exited 0 and left `kind-ocp-darwin-arm64` nested
  inside the directory, while 4d8b5ff — whose guard ran after the
  downloads, since its staging lived in the system temp directory and
  the bin directory was only created at install time — exited 1 with
  the directory left empty. The fix is the review's exact scope: the
  guard moves to immediately before the final `mv` (after the
  chmod-in-staging), keeping the same-filesystem staging and adding no
  second guard, flags, or locking; the mkdir and the staging creation
  stay where they are, so the download-to-publication sequence is now
  mkdir → staging → download → checksum → chmod → guard → `mv`.
  `TestInstallScriptRefusesDirectoryTarget` now covers both scenarios
  as subtests: the directory already present before the run, and the
  directory created by the fixture as the artifact GET arrives — a
  checksum-valid download that must still be refused. Both assert a
  nonzero exit naming the directory and an empty target. The subtest
  bites in both directions: the 4594913 script (guard before the
  downloads) fails "appears during download" with a reported success;
  deleting the guard entirely fails both. Reproduced live the same
  way, against the real v0.2.0 darwin-arm64 artifact and its real
  SHA256SUMS served from a localhost fixture that creates the target
  directory as the artifact GET arrives: the 4594913 script exited 0
  and left the 70,250,498-byte `kind-ocp-darwin-arm64` nested inside
  the directory; the fixed script exited 1 naming the directory, left
  it empty, and left the bin directory holding only `kind-ocp` (the
  trap removed the staging directory). The fixed script's happy path
  was re-verified live in the same setup with the directory creation
  disabled: clean install, 0755, exit 0.
- **Test comments shortened to invariants (P2).** The two staging-test
  comments now state their contracts without the review-round
  narration (the Ubuntu ENOSPC reproduction, the mid-transfer curl
  error shape); that history lives here, in the third-round bullet
  above. The third-round bullet's sequence clause was also corrected
  when the guard moved — staging no longer follows the
  directory-target refusal.

### The security round on the README's CI install example (increment 2)

One medium, in the README's documentation rather than the script:

- **The pinned CI example could exit 0 without installing the pin.**
  The example piped the fetch:
  `curl -fsSL …/install.sh | sh -s -- --version v0.2.0`. A POSIX
  pipeline reports the last process's status, so a failed script
  fetch left the whole line at 0 — and a CI job then runs a
  previously installed binary instead of the pin. Security observed
  it live against the real URL (404 while this branch is unserved);
  reproduced in this round: the pipe line against the same real 404
  exits 0. The fix keeps the interactive quickstart pipe (explicitly
  requested) and changes only the CI example: fetch to a private
  `mktemp` file, run the script only after curl succeeds (`&&`
  gate), and an EXIT `trap` removes the file on either path. The
  prose now also states the pin's boundary, which the round asked to
  clarify: `--version` pins the release the script installs — the
  binary and its `SHA256SUMS` — while the script itself is always
  whatever `main` serves at the moment.
- **Why the test asserts curl's own status, not just nonzero.**
  Measured on this machine (curl 8.7.1): with `-f`, a direct
  localhost 404 exits 22 and writes no body — but `mktemp` has
  already created the output file, so every ungated variant exits 0:
  the pipe form reports the empty-reading shell's status, and an
  ungated `sh "$tmp"` runs the empty file as a no-op script. Only
  curl's own status proves the gate held. Live against the real URL
  the documented block exits nonzero (56 on this machine — the
  egress path's 404 shape; the property is "curl's own status", not
  a specific code), installs nothing under the isolated HOME, and
  the trap leaves the isolated TMPDIR empty.
- **The test.** `TestReadmeCIInstallExampleFailsClosed` (in
  `tools/release/install_test.go`, beside the script's own contract
  suite) extracts the README's CI block — the first fenced `sh`
  block carrying both `install.sh` and `--version`; the quickstart
  block has no `--version`, so document order alone disambiguates —
  so the tested text cannot drift from the documented one. It
  statically refuses `| sh`/`| bash` inside the block, proves the
  documented URL is present, rewrites only that URL onto a localhost
  fixture that 404s the script path, and runs the exact block text
  under `sh` with isolated `HOME`/`CURL_HOME`/`XDG_CONFIG_HOME` and
  `KIND_OCP_INSTALL_BASE` pointed at the fixture (a regression that
  executes the installer stays hermetic). Assertions: exit 22, the
  failed fetch is the only request the fixture serves, and nothing
  lands under the isolated `~/.local/bin`. Mutations, each restored
  bit-exact: the pipe form fails the static refusal; deleting the
  `&&` gate fails the status assertion with exit 0 (the empty
  mktemp file executed as a no-op; a backslash-joined variant failed
  the same assertion through curl's own `--version` flag exiting 0 —
  every shape that stops gating on curl's success is caught).
- **The review round's P2, fixed in passing.** The consumer-actions
  caveat claimed the actions "install a released binary at
  `kind_ocp_version`". They build the pinned tag from source —
  create's install step runs
  `GOBIN=… go install github.com/guzalv/kind-ocp/cmd/kind-ocp@<kind_ocp_version>`
  (default `v0.1.1`) — so the caveat now says that, distinguishing
  the actions from the release-asset installer the quickstart and
  Release-binaries sections document.

Suite at the fix: `go vet` clean, `go test -count=1 ./...` all 33
packages ok, `go test -race -count=1 ./tools/release` ok,
golangci-lint 0 issues. Residuals unchanged: the quickstart's
interactive pipe is the trust-statemented pattern the requester
kept, the quickstart URL 404s until this branch lands on `main`, and
the released v0.2.0 binary still carries the old scc-admission
default and old CLI framing — all ship with the next release.

### The review round on the CI example's step composition (increment 2)

One P1 on the security round's fix, plus a P2 whitespace note:

- **The `&&` gate let a CI step continue after a failed fetch.** The
  security round's block ran the installer as
  `curl … && sh "$tmp" --version v0.2.0`. Errexit exempts the left
  side of `&&`, so a `bash -e -o pipefail` step with commands after
  the block kept running them and exited 0 — reproduced locally
  before the fix: the block plus a follow-on command, under both
  plain `sh` and `bash -e -o pipefail`, created the follow-on's
  marker and exited 0 while curl exited 22. The round's test ran the
  block as the entire script, where the `&&` list's status is the
  script's status, so it passed and missed the composition.
- **The fix.** Every line of the documented block now propagates its
  own failure — `tmp="$(mktemp)" || exit $?`, `curl … || exit $?`,
  and `sh "$tmp" --version v0.2.0 || exit $?` — with the EXIT trap
  kept. An explicit exit stops the step with the failing command's
  own status regardless of shell settings, which is why the test's
  primary runner is plain `sh`: no errexit to lean on, the block must
  stop itself.
- **The test.** `TestReadmeCIInstallExampleFailsClosed` now appends a
  follow-on marker command to the extracted block and runs the
  composed script under plain `sh` and, when bash is installed, under
  `bash -e -o pipefail -c` (the step shape the failure was
  demonstrated in). Both runners must exit 22 (curl's own status),
  leave the marker uncreated, serve the failed fetch as the only
  request, and install nothing. Mutations, each restored bit-exact:
  reverting the curl line to the `&&` form fails both subtests — the
  composed script exits 0 because the follow-on command ran, the
  review round's finding. Dropping only curl's `|| exit $?` fails
  the sh subtest the same way, the empty mktemp file running as a
  no-op installer; the bash runner passes that mutation because
  errexit fires on the ungated failing curl — that masking is why
  plain `sh`, with no errexit to lean on, is the primary runner. The
  mktemp and installer-line guards are the same mechanism as the
  fetch guard; the installer-line guard was verified separately by
  serving the real `install.sh` beside a tampered release tree: the
  documented block stops the composed step with the installer's own
  refusal status (1, checksum mismatch) and the follow-on never
  runs, while the same block without the installer line's
  `|| exit $?` runs the follow-on and exits 0.
- **The P2.** `git diff --check` flagged a new blank line at EOF in
  this file. Removed.

Suite at the fix: `go vet` clean, `go test -count=1 ./...` all 33
packages ok, `go test -race -count=1 ./tools/release` ok,
golangci-lint 0 issues. Residuals unchanged from the security round.

### The review round on the CI example's PATH export (increment 2)

One finding on the composed CI example — the round's last bounce. The
review session that produced it died mid-fix; the finding below is
stated from the fix that session had already written into the README,
which this round finished and pinned:

- **The example installed the pin and then let the step run a
  different kind-ocp.** The block fetched the script, ran it with
  `--version`, and stopped — but the installer cannot change its
  caller's PATH, and `~/.local/bin` is not on a runner's PATH by
  default. A `kind-ocp` already on the runner — preinstalled on the
  image, or left by an earlier setup step — comes earlier on PATH
  than the fresh install, so a bare `kind-ocp` later in the same step
  runs the stale binary with the pin sitting unused beside it. The
  step exits 0 either way: nothing fails, the wrong binary runs.
- **The fix.** The block's last line is now
  `export PATH="$HOME/.local/bin:$PATH"` — the pin, ahead of
  everything the runner already carried. The prose beside the block
  states the shadowing rule, the export's boundary (it does not
  outlive the step; every GitHub Actions step runs a fresh shell, so
  a later step must export again or invoke
  `$HOME/.local/bin/kind-ocp` by its full path), and the `--bin-dir`
  variant (prepend that directory instead).
- **The test.** `TestReadmeCIInstallExampleRunsThePin`, beside the
  fail-closed test and sharing its extraction rule, pins the composed
  behavior end to end. The block is extracted from the README and its
  documented URL and pin proven present before anything is rewritten;
  the URL is rewritten onto a fixture that serves the real
  install.sh beside the release tree; the pinned
  `kind-ocp-linux-amd64` artifact is made an executable script
  through the fixture's `setArtifact` — the pin's observable effect;
  a decoy `kind-ocp` is planted on PATH ahead of the install
  directory (which is not on PATH at all until the export puts it
  there); a follow-on bare `kind-ocp` is appended; and the composed
  script runs under plain `sh` with the installer suite's isolation
  (`HOME`, `CURL_HOME`, `XDG_CONFIG_HOME`, `KIND_OCP_INSTALL_BASE`)
  plus a shimmed `uname` fixing the mapped platform. The follow-on
  must run the pin, never the decoy. Mutation, restored bit-exact:
  deleting the export line from the README leaves the install
  succeeding and the PATH hint printing, and the follow-on runs the
  decoy — the test fails with the decoy's line in the captured
  stdout. `TestReadmeCIInstallExampleFailsClosed` is unchanged and
  green.

Suite at the fix: `go vet` clean, `go test -count=1 ./...` all 33
packages ok, `go test -race -count=1 ./tools/release` ok,
golangci-lint 0 issues. Residuals unchanged from the security round.

||||||| 2b8b4d1
