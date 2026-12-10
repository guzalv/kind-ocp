# Comparisons: why kind-ocp instead of X?

This document answers the "why not just use ..." question. Every
alternative below is the better tool for some real need — each row's
last column names it. The gap kind-ocp fills is narrow: tests whose
code reads OpenShift APIs (an operator's CSV matching node labels, a
compliance product listing MachineConfigPools, anything resolving a
Route or reading a `config.openshift.io` singleton), run as several
ephemeral clusters on one plain Linux host, cheap enough for every PR
of a public repository.

The fidelity boundary first. kind-ocp provides fidelity of the
OpenShift API *data surface*: the real OpenShift CRDs, digest-verified
from a pinned `openshift/api` commit; the `config.openshift.io`
singletons; the standard SCC set; upstream OLM; the service-ca
serving-cert contract; the `machineconfiguration.openshift.io/v1` API
plus real MachineConfigPool objects; Route admission through a
NodePort shim. It does not provide fidelity of platform *behavior*.
kind nodes are generic containers, not RHCOS, so `rhcos4-*` node
scans cannot work and MachineConfig remediation never happens —
the real machine-config operator is installed CVO-less and its
daemon never manages a kind node. The SCC admission chain is not
compiled into kube-apiserver: the `scc-admission` layer is a small
mutating webhook that assigns UIDs the way OpenShift's SCC admission
would, in the namespaces it watches, and never denies a pod. See
[Scope and limitations](reference.md#scope-and-limitations).

| Option | What it is | OpenShift API surface | Host and credential requirements | Several clusters on one host? | Cost character | Choose it instead when... |
|---|---|---|---|---|---|---|
| kind-ocp | kind clusters plus configurable OpenShift layers (`full`, `minimal`, custom subsets) | The API data surface above — readable and real, but emulated, not enforced | Docker and buildx on plain Linux or macOS (Docker Desktop); no subscription, pull secret, hypervisor, or cloud account | Up to 64 clusters on one Docker daemon | Measured in stackrox CI: a multi-cluster compliance e2e job (Central + two secured kind-ocp clusters, real Compliance Operator installed via OLM on each, per-cluster ocp4-cis scan results) runs green on a free standard GitHub-hosted runner in ~18 minutes wall clock ([public run, December 2026](https://github.com/stackrox/stackrox/actions/runs/47795869438)), ~$0 marginal infrastructure | Your tests read OpenShift APIs and deploy real workloads, platform behavior is not the thing under test, and the runs must be ephemeral, repeatable, and cheap |
| Self-managed OpenShift (installer) | A full OpenShift cluster: 3 control-plane nodes plus workers, on your cloud or metal | Everything, and real: SCC admission in kube-apiserver, a working MCO, RHCOS nodes, the router | Cloud account or bare metal, pull secret, installer | No — one cluster is a fleet of machines | Measured on stackrox's Prow: a fresh IPI cluster per e2e run (3× e2-standard-8 control-plane + 2× e2-standard-8 workers on GCP, $0.268/hr/node on-demand list price, ~118 minutes billable) is ≈ $2.6 of compute per run; a full job runs ~2h20m, with 44–53 minutes of that spent provisioning the cluster | Platform behavior is under test, or you need support, SLAs, and upgrades |
| ROSA with hosted control planes | Managed OpenShift on AWS: the control plane is hosted in a Red Hat-owned AWS account and managed by Red Hat; workers run in your account's VPC | Complete — a real, SRE-managed OpenShift | AWS account with ROSA enabled, account-wide and operator STS IAM roles, an OIDC configuration, the ROSA CLI and a Red Hat login | Yes — multiple clusters per AWS account; a cluster needs a minimum of 2 EC2 instances | Billed from cluster creation: $0.25 per cluster-hour plus $0.171 per hour per 4 worker vCPU, plus AWS infrastructure fees; provisioning takes ~10 minutes | You want managed OpenShift with SLAs in AWS — for durable environments, not per-PR fixtures |
| CRC / OpenShift Local | Real single-node OpenShift in a VM on a workstation | Full, with documented preset caveats: ephemeral, not for production, no supported upgrade path, ClusterMonitoring disabled by default | 4 physical CPU cores, 10.5 GB of free memory, 35 GB of storage *per instance*; a supported hypervisor; a Red Hat pull secret. Nested virtualization is not supported, which rules out hosted CI runners, which are themselves VMs | No — designed as one desktop instance; headless and multi-developer setups are pointed at the full installer | Free besides the host; the cluster takes a minimum of four minutes to start serving requests | You want a genuine full OpenShift to work with interactively on your own machine |
| MicroShift (Red Hat build) | A small-footprint OpenShift for edge, a systemd service on RHEL | `Route` and `SecurityContextConstraints` only, per the official enabled-APIs list — no `config.openshift.io`, no OLM, no service-ca, no Machine Config Operator; those two are backed by the real admission chain | A registered RHEL host with Extended Update Support and an active subscription; maintainers have declined Ubuntu and containerized deployment | One instance per host (minimum 2 CPU cores); the host is a deployment target, not a per-run fixture | RHEL subscription per host; persistent | You are building for MicroShift at the edge on RHEL |
| MINC | MicroShift as a plain container, built from OKD content (community project, pre-1.0 releases) | The same Route + SCC with the real admission chain, and less than MicroShift: Flannel instead of OVN, no storage provisioner | Any rootful Podman or Docker host; no subscription, no pull secret | One cluster per container; no published multi-instance measurements | Free; the container is persistent, not a per-PR fixture by default | You want MicroShift's two real APIs in a container and the young-project limits fit your dev loop |
| Single-node OpenShift (SNO) | A standard installer-based full OpenShift on one production server | Complete (without high availability) | A production-grade server — documented minimum 4 vCPUs, 16 GB RAM, 120 GB storage in OCP 4.22 (4.20–4.21 required 8 vCPUs) — plus DNS records, usually bare metal or a certified hypervisor | No — one cluster consumes the server | A full ISO/Ignition install per cluster; a long-lived server, not a CI fixture | You need full OpenShift on one real machine at an edge site, kept for its lifetime |
| kind (upstream) | The tool kind-ocp builds on: local Kubernetes clusters using Docker container nodes | None — kind provides Kubernetes, not OpenShift; supplying the CRDs and singletons is left to you | Docker only | Yes | Free | Your tests need no OpenShift APIs at all — kind-ocp's `minimal` profile is exactly this |

Also considered, one line each: **OKD** is the full community
distribution with no separate lightweight artifact — its lightweight
entry points are CRC's `okd` preset and MINC. **k3s/k3d** are very
fast multi-cluster CI clusters but ship no OpenShift APIs, so they
need exactly the shim set kind needs. **vcluster** consumes OpenShift
properties rather than providing them — its own OpenShift deployment
requires SCC accommodations. **`oc cluster up`** was removed from
`oc` for OpenShift 4
([openshift/origin#21399](https://github.com/openshift/origin/pull/21399)).

Sources, so every claim above can be checked: MicroShift — [enabled
APIs](https://github.com/openshift/microshift/blob/main/docs/contributor/enabled_apis.md),
[README](https://github.com/openshift/microshift/),
[#984](https://github.com/openshift/microshift/issues/984); MINC —
[minc-org/minc](https://github.com/minc-org/minc), [Red Hat Developer:
running MicroShift as a container using
MINC](https://developers.redhat.com/articles/2025/06/30/how-run-microshift-container-using-minc);
CRC — [minimum system
requirements](https://crc.dev/docs/installing/), [starting the
instance](https://crc.dev/docs/using/), [about
CRC](https://crc.dev/docs/introducing/); SNO — [OCP: preparing to
install on a single
node](https://docs.redhat.com/en/documentation/openshift_container_platform/4.22/html/installing_on_a_single_node/preparing-to-install-sno);
ROSA-HCP — [architecture
models](https://docs.redhat.com/en/documentation/red_hat_openshift_service_on_aws/4/html/introduction_to_rosa/rosa-architecture-models),
[about ROSA with
HCP](https://docs.redhat.com/en/documentation/red_hat_openshift_service_on_aws/4/html/introduction_to_rosa/about-hcp),
[pricing](https://aws.amazon.com/rosa/pricing/),
[Marketplace
billing](https://docs.aws.amazon.com/rosa/latest/userguide/integration-marketplace.html);
kind — [kind.sigs.k8s.io](https://kind.sigs.k8s.io/). The stackrox
Prow and GitHub-Actions measurements are stackrox CI's own (November
2026 for Prow, December 2026 for the kind-ocp job): the Prow cluster
shape comes from the [public job
configuration](https://github.com/openshift/release/blob/main/ci-operator/jobs/stackrox/stackrox/stackrox-stackrox-master-presubmits.yaml)
and [stackrox's public CI
setup](https://raw.githubusercontent.com/stackrox/stackrox/master/.openshift-ci/begin.sh)
(the worker count and node type; the control-plane defaults live in a
Red Hat-internal repo that cannot be linked), the GCP rate from [GCP
pricing](https://cloud.google.com/products/compute/pricing/general-purpose),
and the ~$0 runner claim from [GitHub
billing](https://docs.github.com/en/billing/concepts/product-billing/github-actions)
(standard runners are free for public repositories). The per-run Prow
figure is derived from list price and corroborated against nine real
run durations; it is not a cloud bill. The kind-ocp CI timing is
from this public stackrox Actions
[run](https://github.com/stackrox/stackrox/actions/runs/47795869438)
(December 2026).
