# kind-ocp review — production readiness for Red Hat product CI (2026-12-15)

Reviewed committed `origin/main` at `cda8003`. Scope: quality, usability, and
sellability for product CI teams (StackRox and others) on standard GitHub
runners, ahead of the planned move to `stackrox/`. Past release failures and
the already-planned GitHub Action versioning fix are excluded.

**What this repo does:** kind-ocp gives a product test one or more Kubernetes
clusters with selected OpenShift APIs and controllers on a single Docker host.

**Verdict:** Move it to `stackrox/` and invite pilot users. Address the five
"must" items before recommending it as a required CI check.

Evidence worth showing colleagues:

- The Compliance Operator produced real PASS and FAIL scan results in a hosted
  integration run
  (https://github.com/guzalv/kind-ocp/actions/runs/49388413302).
- A StackRox pilot ran multi-cluster product tests on a standard Ubuntu runner
  (https://github.com/stackrox/stackrox/actions/runs/47795869438/job/146554429104).
- The strongest pitch: run product behavior that consumes OpenShift APIs on
  every PR; keep real OCP for tests of the platform itself.

## Must address before teams depend on it

1. **Make `delete` prove ownership.** `create` refuses to adopt an unrelated
   cluster, but `delete` removes any cluster whose name matches
   `<prefix>-<number>`. Confirmed with the fake provider: it deleted `p-1`
   with no ownership record at all. A developer who switches Docker contexts
   can also erase the original context's state while its clusters remain
   live. Make normal deletion require a matching daemon and cluster identity;
   keep an explicit recovery path for interrupted creates. Acceptance: the
   wrong context or a same-named foreign cluster leaves both the cluster and
   the local records intact.
   `kindocp/kindocp.go:557-589`

2. **Refuse OpenShift behavior the shim cannot provide.** A 50/50 weighted
   Route passed to the current Route decision code returns `admitted=true`
   and selects only the primary backend (reproduced against the decision
   core). A product that waits for admission and checks one HTTP response
   can pass while its canary route is wrong. Reject `alternateBackends` with
   an explicit reason and add a negative test; no need to implement weighted
   routing. Put the same distinction near the quick start: UID injection is
   not SCC enforcement, a NodePort is not an OpenShift router, a rendered
   MachineConfig is not a remediated node.
   `assets/route-shim/reconcile.go:91-110`, `docs/reference.md#scope-and-limitations`

3. **Validate the requested feature set before provisioning.** A `full` plan
   accepts `layers.scc-admisson` (misspelled settings key) without error
   (reproduced). Custom profiles accept combinations such as `monitoring`
   without `olm`, and some bad settings fail only after Docker has created
   the cluster. Use the existing planning step to reject unknown settings
   sections, invalid selected-layer settings, and missing prerequisites;
   name the missing layer rather than silently adding it. Acceptance: a bad
   config makes zero provisioner calls.
   `kindocp/kindocp.go:292-323`, `docs/reference.md#configuration`

4. **Make the CI result identify what broke.** Docker integration is
   label-gated on PRs. When it runs, GitHub allows 90 minutes for a Go suite
   with a 180-minute timeout, so GitHub can kill the job before Go reports
   the failing test. Require a small hosted
   `create → exercise one OpenShift contract → verify → delete` check on
   relevant PRs; run the expensive product proofs separately with a test
   deadline shorter than the job deadline. Before cleanup, capture the
   failed layer, pod events, image-pull status, and disk headroom. Never
   upload the state root: it holds cluster-admin kubeconfigs.
   `.github/workflows/ci.yaml:62-92`, `Makefile:26-40`

5. **Define what qualifies a product test to leave OCP presubmit.** The layer
   reference documents what `verify` checks; that is different from proving
   a downstream assertion means the same thing on OCP. For the first migrated
   suite, run the same product assertions on kind-ocp and the product's
   supported OCP version; record which assertions agree and which must stay
   on OCP. Keep a periodic OCP run for the portable subset. Example: Sensor
   reacting to a MachineConfigPool change is a good candidate; a node
   applying that change and rebooting belongs on OCP.
   `docs/reference.md#the-layers`, `test/integration/stackrox_test.go`

## Should address before broad adoption

6. **Lead with one copyable, low-cost recipe and honest measurements.**
   Today the README starts with all ten layers. Show one cluster, the
   smallest profile for a useful product assertion, the assertion itself,
   and cleanup; link the multi-cluster recipe second. Pilot measurements:
   7m25s for clusters plus LoadBalancer support, 7m32s for product setup,
   1m32s for product tests, 18s for deletion; the pilot workflow also
   requested 40 GB free disk. Publish repeated cold-run times, failure rate,
   runner class, and peak disk for the recommended recipe; distinguish
   public-runner pricing from private-repo minutes.
   https://github.com/stackrox/stackrox/actions/runs/47795869438/job/146554429104,
   `docs/comparisons.md`

7. **Keep explicitly selected inputs reproducible.** Two paths weaken the
   promise. `install.sh --version "$VERSION"` installs the newest release
   when `VERSION` is empty. An OLM version override skips digest verification
   for manifests subsequently applied with cluster-admin credentials. Reject
   an explicitly empty installer version; for non-default OLM versions,
   require reviewed hashes for both manifests or keep that override outside
   the supported CI path.
   `install.sh:40-69`, `internal/layers/olm/olm.go:360-378`

8. **Make interrupted runs recoverable.** The state store writes the
   expected-cluster-count file via temp file + rename, but rewrites
   `record.json` in place; cancellation or disk exhaustion can leave a
   truncated record that breaks `list`, `verify`, and retry. Reuse the
   existing atomic-write pattern for records: a reader sees the previous
   complete record or the new one, never partial JSON.
   `internal/state/state.go:232-257`, `internal/state/state.go:389-405`

9. **Give the org a verifiable handoff.** Decide the canonical Go module path
   before the first org release; module, installer, tests, examples, and
   consumer instructions refer to the personal namespace (the recorded move
   surface is larger than the 12 references noted in the org-move plan).
   Test the published instructions from an unrelated repository on a clean
   runner. Name a primary and backup maintainer, a private security-reporting
   route, and who responds when a supported CI path fails; verify branch and
   release-tag protections after transfer. Acceptance: the second maintainer
   can cut a release and a second product team can consume it without the
   author's help. `go.mod:1`, `install.sh:54`, `docs/maintenance.md`

10. **State the developer-machine limits and fix the test portability gap.**
    The CLI ships arm64 binaries, but the `service-ca` and `machine-config`
    default images are linux/amd64: say which profiles work natively and
    which need emulation. Separately, an uncached `go test ./...` run: 44
    packages passed with `umask 0022`; under `0002`, three
    `internal/verify/stackrox` tests fail on their own group-writable
    temporary directories (reproduced). That package can reuse the repo's
    existing `testscratch` helper; keep the production permission checks
    intact. `internal/layers/machineconfig/pins.go:36-43`,
    `internal/verify/stackrox/values_test.go:60-126`,
    `internal/testscratch/testscratch.go`

## In-progress per-layer image overrides (uncommitted work)

Before documenting the overrides for consumers, test a mirrored image on a
hosted runner with `create` and `verify`:

- **Machine-config:** the pool check requires the controller commit compiled
  into kind-ocp. A mirror of the pinned build can satisfy it; a different
  build can render a valid pool and still time out. Document the same-build
  requirement and report expected and observed commit on failure.
  `internal/layers/machineconfig/machineconfig.go:1524`
- **kube-rbac-proxy:** the config accepts `repo:tag@sha256:…`, but verify
  compares that entire string with the runtime image ID. A runtime reporting
  `repo@sha256:…` fails verification despite running the requested bytes.
  Compare the digest for runtime identity and keep the separate pod-spec
  check. `internal/layers/machineconfig/verify.go:387-411`

These are findings about uncommitted work, verified in code but not
reproduced on a live cluster.

## Verified strengths

- Layer verify checks are resistant to vacuous passes (control dials,
  generation-guarded rollout waits, UID-preconditioned cleanup).
- The OKD/SCOS payload pin chain is live-checked daily by `make check-pins`,
  including a digest-existence gate for every pinned registry image.
- Release policy (tags never move, draft validation, fix forward) is
  documented and structurally enforced.
- Fidelity boundaries are documented per layer in `docs/reference.md`.

## Not checked

No live clusters were created and no OCP parity was measured; runtime
evidence comes from the linked hosted jobs. The deletion, configuration,
and weighted-Route cases were checked in isolated tests against committed
code. Full lint and the `provider`/`state`/`cli` packages were not audited
in depth, nor `examples/strimzi`.
