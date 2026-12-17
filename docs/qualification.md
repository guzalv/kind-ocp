# Product-test qualification for kind-ocp

This is the contract a downstream product test is judged against
before its presubmit may run on kind-ocp instead of a supported OCP
cluster. Audience: the team that owns the product test. First
suite: StackRox — Sensor role discovery plus compliance-profile
delivery. The agreement table, the parity run, the presubmit
wiring, and the periodic OCP lane live with the product's suite;
this document is what they are judged against.

## Terms

- **Product test**: a downstream assertion against an OpenShift API
  surface (Sensor role discovery, compliance-profile delivery, a
  product reacting to a MachineConfigPool change).
- **Substrate**: a kind-ocp cluster (real OpenShift layers on kind)
  or the product's supported OCP version.
- **Portable subset**: the assertions that agree on both substrates.

## Qualification rubric

A product test may leave OCP presubmit when every criterion holds.
If the map has a hole — an API a layer serves that the map does not
name — fix the map, not this rubric.

1. **API-surface fidelity.** Every API the suite queries is served
   on kind-ocp by the real artifact: the real CRDs and the real
   digest-pinned operators. [The
   layers](reference.md#the-layers) is the map. Each API is served
   by a named layer, or by an operator the product itself installs
   through the `olm` layer with its own digest-pinned feeds —
   `compliance.openshift.io/v1alpha1` is that shape. An API with no
   serving story fails here; its assertions stay on OCP with the
   reason recorded.
2. **Substrate boundary.** The suite depends on nothing [Scope and
   limitations](reference.md#scope-and-limitations) records as
   absent: no MachineConfig node remediation or reboot (a rendered
   MachineConfig is never a remediated node), no SCC enforcement
   (the scc-admission layer injects a UID only), no router data
   plane (no TLS termination, `alternateBackends` refused, no
   external Route reachability), no OAuth, console, marketplace,
   image builds, or integrated image registry, no
   cluster-monitoring client certificates (no authenticated TLS
   scrape), and no `rhcos4-*` node scans. That section is binding;
   this list is its summary.
3. **Determinism and budget.** Rollout waits are bounded inside the
   deadline hierarchy: the Go deadline fires before the job timeout
   and names the running test
   ([design](design/ci-failure-diagnostics.md#deadline-hierarchy-the-invariant)).
   Failure diagnostics name the failing layer — the error chain
   carries cluster, layer, and operation ([PLAN
   §3.7](PLAN.md#37-errors-and-logging)). The suite fits the public
   runner class (4 vCPU / 16 GB ubuntu-latest) and the daemon
   preflight's disk-headroom floor
   ([design](design/daemon-preflight.md#fails-closed-vs-warns)) —
   the compliance suites proved sensitive to both
   (worklog: [stackrox-compliance-proof](agent-worklog/stackrox-compliance-proof.md)).
4. **Hygiene.** Prefix-scoped clusters — create and delete touch
   exactly the `<prefix>-<i>` set; delete proves ownership before
   removing anything; record writes are atomic ([PLAN
   §3.4](PLAN.md#34-state)) — and the state root, which holds
   cluster-admin kubeconfigs, is never uploaded or cached from CI
   ([github-actions](github-actions.md);
   [design](design/ci-failure-diagnostics.md#the-state-root-is-never-uploaded)).
5. **Reproducible inputs.** Digest-pinned images and charts
   (inventory: [maintenance](maintenance.md#defaults-and-pins)),
   the version-is-the-pin drift warning for chart feeds (85b3747 —
   upstream re-publishes a tarball under the same version, so the
   digest mismatch logs drift; [the StackRox example's
   pins](../examples/stackrox#pins-and-determinism) carry the
   pattern), and explicitly selected config inputs
   validated at plan time
   ([Configuration](reference.md#configuration) — kind-ocp never
   adds a layer the config did not select).

## Admitting the first suite

The steps below need no kind-ocp knowledge beyond this repo's docs.
The suite: Sensor role discovery plus compliance-profile delivery.
Both already have integration proofs in this repo
(`internal/verify/stackrox`, `internal/verify/compliance`).

1. **Map the API surface.** List every API group and resource the
   suite queries, and find each in
   [The layers](reference.md#the-layers). This suite queries
   `machineconfiguration.openshift.io/v1` MachineConfigPool (the
   `openshift-api-crds` layer serves the CRD; the `machine-config`
   layer's pinned operator reconciles the pools) and
   `compliance.openshift.io/v1alpha1` ScanSetting (the Compliance
   Operator, installed through OLM from the product's own pinned
   feed). An API the map does not serve fails criterion 1; record
   it and stop.
2. **Check the substrate boundary.** Walk each assertion against
   [Scope and limitations](reference.md#scope-and-limitations). An
   assertion that needs an absent capability stays on OCP; that is
   criterion 2 working, not a kind-ocp defect.
3. **Run the parity comparison.** Run the identical pinned product
   bytes on kind-ocp and on the product's supported OCP version,
   with the same assertions. On kind-ocp use the create/delete
   action pair at a release tag
   ([github-actions](github-actions.md)); profile `full` carries the
   layers this suite needs, and the create action's `config` input
   carries any per-layer override. Add `openshift-compliance` to the
   scc-admission layer's `watchedNamespaces`: the Compliance
   Operator's scanner pods set `runAsNonRoot` without a UID and need
   the injection
   ([Configuration](reference.md#configuration); the [StackRox
   example's `--compliance` flag](../examples/stackrox#run) is the
   same shape).
4. **Record the agreement table.** One row per assertion: agrees on
   both substrates, or the disagreement's reason — a substrate
   boundary (criterion 2) or a real gap (a kind-ocp issue). The
   table is the qualification record; it lives with the product's
   suite, not in this repo.
5. **Move the portable subset.** Agreeing assertions move to
   kind-ocp presubmit. Disagreeing assertions stay on OCP with
   their recorded reason.

## Periodic OCP lane

The portable subset keeps a periodic OCP run — daily, or on every
operator-image repin. Digest repins are exactly when upstream
behavior can change under identical test bytes. A portable
assertion failing only on the OCP lane is a qualification
incident: rerun the parity comparison and update the agreement
table before touching the product.

## Worked examples

- **Portable**: Sensor reacting to a MachineConfigPool change — the
  MachineConfigPool and MachineConfig APIs are the real ones, and
  the reaction is an API-watch behavior.
- **OCP-only**: a node applying that MachineConfig and rebooting —
  kind nodes never remediate; no kind-ocp layer can assert it.

## Acceptance

must-5 closes when, after the `stackrox/kind-ocp` transfer: the
agreement table exists for the first suite, the portable subset runs
in presubmit on kind-ocp, and the periodic OCP lane runs for that
subset. This document is the rubric the table is judged against.
