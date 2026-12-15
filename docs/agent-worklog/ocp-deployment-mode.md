# OpenShift deployment-mode enablement

Retroactive backfill (2026-12-15): reconstructed from git history, design records, and the ledger; not written at implementation time.

## 2026-12-04 — monitoring boundary probe tolerates CI-slow NetworkPolicy convergence (`267aa04`, `ba52218`)

**Status:** Landed  **Commits:** `267aa04` (tag `v0.2.1`), `ba52218`

### What
Two post-round fixes to the monitoring layer's ingress-boundary probe,
landed direct on main. The probe now re-probes an open-boundary verdict
within a dedicated 5-minute budget, and the convergence loop derives its
own deadline so every probe's wait expires strictly inside it.

### Why
The nightly integration suite failed twice on CI runners since the
ocpmode merge: a policy the API accepted is not enforced on the node
until the policy controller converges, slower on a loaded CI runner than
the single-shot probe allowed (local Docker Desktop never showed it).
Then CI's unit leg once raced the loop's caller context deadline against
the probe wait's own refusal (run 47335496210).

### How
The exporter's dial mode exits 3 for an open boundary (control dial
connected, verdict dial connected too) versus exit 1's broken instrument;
no log parsing — the exit code stays the verdict. Every other refusal
fails immediately. The loop shrinks each re-probe's budget to what still
fits its own bound.

### Decisions & trade-offs
- Kept the exit-code verdict protocol; rejected log-scraping for the
  probe result.

### Testing / verification
- Released as v0.2.1 (actions default bumped in `cebe4af`); the observed
  nightly failures were the driver.

### Follow-ups
- Boundary rationale: [design record §13](../design/ocp-deployment-mode.md).

## 2026-12-03 — route-shim default watched namespace neutralized (`93cdaee`)

**Status:** Landed  **Commits:** `93cdaee`

### What
`defaultWatchedNamespace` changed from `stackrox` to the Kubernetes
`default` namespace. The StackRox example sets
`layers.route-shim.watchedNamespaces: [stackrox]` in `resolveConfig`,
unit-pinned; the two route-shim integration tests scope their fixtures
the same way.

### Why
The StackRox example's chart namespace was baked into the general
product's default — the same shape the scc-admission round removed for
openshift-compliance.

### How
README pins row, the Strimzi README's route-scope section, PLAN §13's
scope statement, and the loop-test fixture comment updated. No released
binary carries the old default (route-shim postdates v0.2.0).

### Follow-ups
- None recorded.

## 2026-12-02 — the ocpmode round: SCC set, Route CRD, route-shim, monitoring (`fbb6a0c`, run `00mx4ol6e2_9c3bb5de875a`)

**Status:** Landed  **Commits:** `fbb6a0c` (merge) + `c4121ba` `50ab2f6`
`3fe9e21` `4fce846` `a87faa6` + 21 review/security round commits
(routeshim ×9: `881e331`…`11a2adc`; monitoring ×12: `96aecfe`…`439d20c`).
Roadmap item `f667ceb` (2026-11-30). Branch `ocpmode-round`, worktree
`kind-ocp-ocpmode`.

### What
Five gated increments of the roadmap item, merged as one round:
- Incr 1 (`c4121ba`): `sccs.yaml` grows from two to the 13 SCCs the
  pinned kube-apiserver-operator commit ships; one membership list
  (`UpstreamSCCNames`) drives regenerate, check-pins, and fixture tests.
- Incr 2 (`50ab2f6`): `routes.route.openshift.io` joins the
  openshift-api-crds layer's CRDSources from the pinned openshift/api
  module's `route/v1` manifest; pin file regenerated (19 digests).
- Incr 3 (`3fe9e21`): the `route-shim` builtin layer — a Go controller
  image built at create from embedded stdlib-only source; per Route it
  programs the owned NodePort Service `<route>-route-shim` and populates
  `status.ingress` through the status subresource, refusing instead of
  silently forwarding (edge termination, selectorless backends,
  unresolved ports, no domain source).
- Incr 4 (`4fce846`): the `monitoring` builtin layer — prometheus
  operator v0.70.0 through the layer's own committed OLM catalog, the
  ten `monitoring.coreos.com/v1` CRDs riding the CSV, one kind-scale
  Prometheus `prometheus-k8s`, and a live exporter/ServiceMonitor/
  PrometheusRule proof (target up, gauge delivered, rule group loaded,
  recording rule evaluates). Full profile grows to eight layers.
- Incr 5 (`a87faa6`): check-pins inventory entries for every new pinned
  input (22 entries), README fidelity lines for the shim's NodePort
  truth, maintenance bump procedures, budget re-measured with all eight
  layers, and a bounded retry on the OLM release-manifest fetch
  (GitHub CDN 618 `jwt:expired` had killed two creates).

### Why
A consumer that *deploys* in OpenShift mode could not run: the StackRox
charts auto-detect OpenShift from the served `config.openshift.io/v1`
and apply ServiceMonitor/PrometheusRule into `openshift-monitoring`,
rejected because the CRDs were absent. Motivation: CI parity with real
OCP verification. Rationale: [design record §13](../design/ocp-deployment-mode.md).

### How
Established patterns reused: the scc-admission build-at-create image for
the shim, the CRDSources fetch pattern for the Route CRD, the Strimzi
OLM delivery gates for the monitoring catalog. Review/security rounds:
routeshim (backend-name validation, conclusive-refusal revocation ahead
of the domain read, failed-read drift revocation, 409 stale-admission
re-derivation); monitoring (Verify hardening/liveness/routing/selector,
operator watch scoping through a checked CSV transform, an
ingress-boundary NetworkPolicy closing the unauthenticated Prometheus
web listener, verdict protocol).

### Decisions & trade-offs
- 13 SCCs, not the brief's "14": grounded in the pinned commit's bindata;
  the extra count named a manifest the commit does not carry.
- `crb-*` bindings stay out: without SCC admission they are inert.
- The shim is a NodePort per Route, not a router: every Route is
  effectively passthrough; recorded honestly in the README and §13.
- Monitoring is not cluster-monitoring: no selector policy, no
  Alertmanager, plain-HTTP proof endpoint.

### Testing / verification
- Per-round gates in each commit message: hermetic suite 38 packages ok,
  live `TestCreateWithRouteShimLayer`, `TestCreateWithMonitoringLayer`,
  and full-profile runs; mutation overlays each proven to bite alone.
- Full integration suite over the whole tree: 16 top-level tests PASS in
  1591 s. Merge gate: `make build test lint` green; README performance
  re-measured on the merged build (count-1 125 s, count-6 446 s,
  eight-layer idle ~1.8–2 GiB per cluster).

### Follow-ups
- The route-shim default watched namespace (`93cdaee`) and the boundary
  probe convergence (`267aa04`, `ba52218`) — the entries above.
- The example's `env.openshift: false` pin stayed by recorded decision;
  §14's increment 3 flipped it — see [service-serving-cert](service-serving-cert.md).
