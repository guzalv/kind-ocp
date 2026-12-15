# 12. README rework — design record (§12)

Condensed from the PLAN.md §12 design record (2026-12-15); § numbering preserved for cross-references. History: docs/agent-worklog/readme-rework.md.

## Design

### Standing README principles

- The README stays minimal: the quickstart flow and documentation
  links, nothing between the benefit statement and the
  install/create flow. It carries no pins table — recipe pins live in
  `examples/{stackrox,strimzi}/README.md` and the bump procedures in
  docs/maintenance.md.
- A released binary's defaults can lag the checkout's (a checkout can
  be ahead of the newest tag), so the checkout — not the release —
  decides what a `go install`/CI pin runs.
- The CLI root command's framing must match the README's: the
  project's general value, not a consumer-specific one visible in
  every `--help`.

### The scc-admission default namespace

The neutral default is **`scc-probe`**
(`internal/layers/sccadmission/render.go`). Requirements the decision
holds:

- The default must keep a namespace the live probe mutates, so
  full-profile `verify` proves admission end to end out of the box —
  an empty default that skips the probe is not acceptable.
- The default must name no consumer: the old `openshift-compliance`
  baked the Compliance Operator's namespace into the general product's
  default. `scc-probe` names what the namespace is under the default
  configuration — the target of the layer's own admission probe — and
  nothing else. It is a valid DNS-1123 label, created if absent.
- Consumers with a real namespace to watch set `watchedNamespaces`
  explicitly, which the README's config example shows.
- The CO proof's linkage to the layer is explicit, not defaulted:
  `internal/verify/compliance` exports `OperatorNamespace`
  (`openshift-compliance`), and the proof's consumer creates its
  clusters with `layers.scc-admission.watchedNamespaces` pointing at
  that constant, so the test's config cannot drift from the namespace
  the proof installs into. `openshift-compliance` survives exactly
  there — the proof's install namespace — and nowhere in the product's
  defaults, tests, or README.
- Consumers relying on the old default must set
  `watchedNamespaces: [openshift-compliance]` explicitly; a `verify`
  run whose configuration still expects the old default FAILs naming
  the drifted scope, by design.

### The quickstart's install line

- The install line is the kustomize/starship pattern: a POSIX-sh
  `install.sh` served from the repository root, piped to the shell.
- The script resolves the newest **published** release by following
  GitHub's `releases/latest/download` redirect (no gh CLI, no API
  token) and downloads the binary and `SHA256SUMS` from that same
  base — the newest published release is the URL the quickstart uses.
  `--version <tag>` pins, so CI can hold an exact release. `--version`
  pins the release the script installs — the binary and its
  `SHA256SUMS` — while the script itself is always whatever `main`
  serves at the moment.
- Automatic platform selection inside the script: `uname -s`/`uname -m`
  map Darwin/Linux and x86_64/arm64/aarch64 onto the four published
  artifacts; an unknown platform is refused, never guessed.
- `KIND_OCP_INSTALL_BASE` is the script's single documented test hook
  (serving a fixture release tree from localhost).
- The trust statement beside the line states the actual boundary:
  piping executes repository-controlled code that chooses what to
  download and which manifest to verify against, so the checksum is
  transport integrity — not a bound on the repository.

## Constraints

- The installer must never break the first `kind-ocp` command or
  destroy a working binary:
  - Missing install directories are created under `umask 022` (the
    released binary refuses a group-writable ancestor of its state
    root); existing directories are never chmodded.
  - The binary gets `chmod 0755` — an exact mode, applied to the
    verified artifact in the private staging directory *before* the
    move (`mv` preserves the source mode; an mv-then-chmod order
    leaves the published path group-writable for an interval).
  - The staging directory lives inside the chosen bin directory
    (`mktemp -d "$bin_dir/…"`) so the final `mv` is a same-filesystem
    rename — atomic, all-or-nothing; a cross-filesystem copy that
    fails partway has already replaced the destination. Consequence:
    the bin directory is created before the download, so a failed
    install may leave an empty bin directory behind (harmless).
  - A directory at the target path is refused immediately before the
    final `mv` — whether present before the run or appearing
    mid-download — so `mv` can never move the artifact inside it and
    report success.
- The `latest` release is resolved once per run, not per asset (a
  release published between two fetches produces a binary from one
  release and a manifest from another). The redirect probe carries
  `--no-location`: a caller's `.curlrc` with `location` would make
  the probe follow the redirect itself and come back with an empty
  `%{redirect_url}` (command-line options win over the config file);
  the asset downloads keep following redirects.
- No `sudo` anywhere in the script (byte-level ban, pinned by test —
  a stray match refuses).
- The installer's PATH hint cannot change its caller's shell, so the
  quickstart reaches the installed binary explicitly (the README's
  quickstart binds it to a variable). In a CI step, the documented
  block exports `PATH` with the install directory first: a `kind-ocp`
  already on the runner shadows a fresh install otherwise.
- The README's CI fail-closed install block is TEST-PINNED
  (`TestReadmeCIInstallExampleFailsClosed` and
  `TestReadmeCIInstallExampleRunsThePin` in
  `tools/release/install_test.go` extract the block from the README,
  so the tested text cannot drift from the documented one). Do not
  weaken it. Standing semantics, not restated code:
  - Never pipe the fetch in CI: a pipeline without `pipefail` reports
    only the last process's status, so a failed download can exit 0
    with nothing installed, and a binary already on the runner then
    runs instead of the pin. Every line of the block propagates its
    own failure with an explicit exit — errexit exempts the left side
    of `&&`, so the block must stop itself even under plain `sh`.
  - Only curl's own exit status proves the fetch failed (an ungated
    variant exits 0 because the empty `mktemp` file runs as a no-op
    script).
  - The PATH export at the end is the pin's guarantee that a
    follow-on bare `kind-ocp` runs the installed pin, not a decoy
    earlier on PATH. The export does not outlive the step — every
    GitHub Actions step runs a fresh shell, so a later step must
    export again or invoke the binary by full path; with `--bin-dir`,
    prepend that directory instead.
- A truly fresh `HOME` cannot run `create`: `BuildImage` invokes
  `docker build --provenance=false`, and Docker resolves the buildx
  CLI plugin through `$HOME/.docker/cli-plugins` (the README's
  prerequisite list carries the plugin). This bounds what a
  fresh-HOME retest proves; it is not a defect.

## Procedures

- The install.sh contract suite lives in
  `tools/release/install_test.go` and executes the real script
  against a localhost fixture release tree (a real `latest` redirect,
  PATH-shimmed `uname`, the real `curl`, `CURL_HOME`/`XDG_CONFIG_HOME`
  pinned so no ambient curl config leaks in). Every clause above has
  a test that was proven to bite by mutation; add one for any new
  clause.
- The GitHub Actions consumers build the pinned tag from source
  (`go install …/cmd/kind-ocp@<kind_ocp_version>`), unlike the
  release-asset installer the quickstart documents — see
  docs/design/consumer-github-actions.md.
