# kind-ocp — architecture and design record

This file is the architecture and design record: what the code does
and the decisions that shaped it.

## 1. Objective

`kind-ocp` is a Go CLI and importable library that creates N (default 1)
OCP-like kind clusters: plain kind clusters plus a configurable set of
OpenShift layers. After `create` finishes, the clusters carry the
OpenShift API surface, admission behavior, and OLM that workloads
targeting OpenShift need; what deploys on them is the consumer's
business — the repo's examples and proofs (Strimzi, the Compliance
Operator, StackRox) run on exactly these clusters. The repo creates
clusters; it deploys nothing.

## 2. Design decisions

| Decision | Choice | Rationale |
|---|---|---|
| Language | Go 1.27, single `kind-ocp` binary plus importable packages | user decision |
| CLI framework | spf13/cobra | standard, subcommands + flags |
| Config format | YAML (`gopkg.in/yaml.v3`), loaded only via `--config` or `KIND_OCP_CONFIG` | explicit and deterministic; no CWD magic |
| Config precedence | flag > env > file > built-in default | unit-tested |
| kind provisioning | **kind as a library** (`sigs.k8s.io/kind` v0.33.0, pinned in go.mod) behind `provider.Provisioner` | no kind binary on the host; version pinned by go.mod; programmatic kubeconfig export into the state dir (no `~/.kube/config` pollution); programmatic node access for cross-cluster checks. Risk (less stable library API) is contained by the thin wrapper and the version pin. |
| k8s access | `k8s.io/client-go` typed clientset (nodes, deployments) + dynamic client with server-side apply for arbitrary manifests | layers apply CRDs and schema-less CRs; SSA is also a ported gotcha (OLM CRDs exceed the client-side annotation limit) |
| SCC-UID webhook | **Go implementation**; image built at `create` time via digest-pinned multi-stage `docker build` (golang builder → `FROM scratch`), loaded into each cluster the same way `kind load` does | patch logic is plain Go and unit-testable; no python runtime in the cluster; no third-party webhook image at all, which closes the PoC's floating `python:3.12-slim` gap more strongly than digest-pinning a foreign image. The builder image is the pinned external input. Trade-off recorded in the layer docs. |
| openshift/api CRD sourcing | **Pinned runtime fetch over HTTPS**: the module's version/commit is embedded at build time from go.mod (a generated pin file — no committed CRD copies), and `create` fetches the 33 CRDs from that exact commit into a per-state-root cache with Go's net/http | The design requires only Docker at runtime (no Go toolchain, no module cache on the host), and go.mod stays the single source of truth with no committed copies. Reading the module cache at runtime would tie the binary to a Go checkout; the pinned fetch keeps `go install` usable. Cluster creation already requires network (node-image pulls), so this adds no new environmental dependency. |
| Regeneration tool | ported to Go (`tools/regenerate`), fetches SHA-pinned upstream files over HTTPS, splices between `BEGIN/END UPSTREAM` markers | repo stays single-language; no python/PyYAML dependency |
| Module path | `github.com/guzalv/kind-ocp` | final |
| License | Apache-2.0 | org standard |
| CI cadence | lint + unit on every PR; integration job (create + verify + CO proof, ~10–20 min, one runner) behind an `integration` label, `workflow_dispatch`, and a nightly schedule on the default branch | fast PR feedback; nightly determinism signal for the pinned external inputs |
| Binary distribution | `go install` initially; goreleaser deferred | |

## 3. Architecture

### 3.1 Package layout

```
cmd/kind-ocp/            main() → internal/cli
internal/cli/            cobra commands: create, delete, list, kubeconfig, verify
kindocp/                 public façade: the provisioning loop (Create, Delete, List, Verify)
config/                  public config types, built-in defaults (pins), load + resolution
layers/                  public layer framework: Layer interface, Env, Registry, profiles
provider/                public Provisioner interface (future runtimes plug in here)
internal/provider/kind/  kind-as-library implementation
internal/state/          per-prefix state root, permissions, cluster records (internal: create results surface through kindocp.Record)
internal/kube/           k8s helpers: REST config, SSA apply, CRD/deployment waits, node readiness, cluster instance ID
internal/shell/          POSIX shell quoting for printed command lines
internal/layers/<name>/  the builtin layer implementations
internal/builtin/        builtin.go — registers builtin layers (the ONLY file touched when adding a layer)
internal/verify/         CO fitness proof (imported only by tests/examples, never by create)
assets/                  embedded manifests + webhook source
test/integration/        build-tagged integration tests (Docker-gated)
tools/regenerate/        upstream-content regeneration tool
tools/pin-openshift-api/ regenerates the openshift/api pin file from go.mod
examples/                StackRox Central+Sensor recipe (example only)
```

`internal/cli` and `kindocp` share the façade: the CLI is a thin skin over the
library, so external Go consumers get the same behavior programmatically.

### 3.2 Layer model

```go
type Layer interface {
    Name() string
    Apply(ctx context.Context, env Env) error  // converge the cluster
    Verify(ctx context.Context, env Env) error // postconditions only; no state left behind
}
```

`Env` carries the target cluster (name, context, kubeconfig path), a contextualized
`slog.Logger`, and `DecodeSettings(layer, dst)` which decodes the
resolved per-layer config into the layer's own settings struct (pre-filled
with its defaults, so only explicitly set keys override). It also
carries the cache-directory service for layers that fetch pinned upstream
content: `CacheDir` is a callback the framework binds to the layer being
applied, taking the layer's single content pin as its only argument, so a
layer can reach only its own cache directory under the pin it declares
(kindocp binds it per layer from the state store's walk-verified tree).
Only Apply environments carry it — calling it creates a directory, and
Verify leaves no state behind: the one transient mutation a check may
need (the scc-admission layer's probe pod) is removed, and its removal
confirmed, within the check. Layer names and pins are held to one safe
state-tree alphabet (`internal/safename`: lowercase ASCII letters and
digits with '-' inside, the shape of a layer name or a commit SHA),
enforced both at `Registry.Register` and at the state store's
`CacheDirFor` mapping: on a case-insensitive filesystem (macOS, a
supported platform) two identifiers differing only by case are one
directory, so two layers or two pins would silently share cache files —
kind-ocp refuses such identifiers explicitly instead of renaming them,
because the identifier is also the registry and config key.

- The `Registry` maps names to implementations and keeps registration order.
- Profiles: `full` = every registered layer in registration order; `minimal` =
  none; custom profiles from the config file select a subset. Unknown layer
  names in a profile are a validation error.
- Adding or removing a layer = new package under `internal/layers/` + one
  registration line in `internal/builtin/builtin.go`. The provisioning loop in
  `kindocp` never changes.
- Registration order = apply order for the eight builtins:
  `config-openshift` → `node-labels` → `olm` → `openshift-api-crds` →
  `platform-objects` → `scc-admission` → `route-shim` → `monitoring`.
  The order is dependency-safe and documented at the registration site:
  OLM-created deployments need the master label (node-labels before
  olm) — and the value must be the empty string, which the CSV
  nodeSelectors match exactly (a non-empty value schedules them
  nowhere); the real CRDs from openshift/api supersede the placeholder
  CRDs (config-openshift before openshift-api-crds) — the placeholders
  are create-only, never server-side applied over an existing CRD, so
  a failed real-CRD fetch cannot overwrite them; SCCs only validate
  against the real SCC CRD (openshift-api-crds before
  platform-objects); route-shim needs the Route CRD
  (openshift-api-crds before route-shim); monitoring installs through
  OLM (olm before monitoring).

  Layers that consume upstream releases never trust a tag: OLM release
  assets are mutable under a tag, so the release's manifests and the
  catalog-operator image are digest-verified or pinned via
  `configmapRegistryImage`; a user version override is trusted as pinned.

  Pinned upstream content is applied verbatim, never edited: the
  openshift/api CRDs are digest-verified bytes, so upstream shapes carry
  over unchanged — the pinned SCC CRD declares no shortNames, which is
  why `kubectl get scc` does not resolve (the full resource name,
  `securitycontextconstraints`, does).

### 3.3 Config resolution

```yaml
prefix: kind-ocp            # clusters are <prefix>-<i>; contexts kind-<name>
count: 2
profile: full               # default profile for every cluster
kindNodeImage: kindest/node:v1.36.4@sha256:099e…  # digest-pinned default
stateRoot: ""               # default: ${XDG_STATE_HOME:-~/.local/state}/kind-ocp
timeouts:
  nodeReady: 5m
clusters:                   # per-cluster overrides, keyed by full cluster name
  kind-ocp-1:
    profile: minimal        # the co-located Central pattern
profiles:                   # custom profiles
  olm-only:
    layers: [olm, node-labels]
layers:                     # per-layer settings; each layer documents its own
  olm:
    version: v0.46.0
    configmapRegistryImage: quay.io/operator-framework/configmap-operator-registry:v1.73.0@sha256:c59709…
```

Resolution: built-in defaults → overlay config file → overlay env
(`KIND_OCP_PREFIX`, `KIND_OCP_COUNT`, `KIND_OCP_PROFILE`, `KIND_OCP_CONFIG`)
→ overlay flags. Only the winning value of a key is parsed (a malformed
`KIND_OCP_COUNT` never fails a run that passes a valid `--count`). An
explicitly empty `--config` (`--config ''`) disables config-file lookup
entirely, `KIND_OCP_CONFIG` included — it is how the commands kind-ocp
prints for pasting stay independent of the environment they are pasted
into. A config file may contain exactly one YAML document; `count: 0` in
the file is rejected by create, not silently defaulted. The state root has
one per-invocation override (`--state-root`; default base `$XDG_STATE_HOME`)
and no env knob. `--count` and `--profile` are create inputs; the other
commands do not read their values — the CLI does not even read them outside
create — so a create command line can be reused verbatim (a malformed flag
value such as `--count=abc` is still a parse error on every command).
Resolve validates only the shared scope (the prefix) plus the structural
file format, so a create-only mistake (a bad `KIND_OCP_COUNT`, `--count 0`,
a cluster-3 override with count 2) never blocks delete, list, verify, or
kubeconfig. Create-only semantics are checked by `Config.ValidateCreate` in
the create path, and every defined profile's layer names are validated
there too — selected or not, so a typo in an unselected profile fails
fast. Per-cluster overrides resolve after global resolution,
keyed by the final generated names. `kindocp.New` snapshots the resolved
Config (`Config.Clone`, a deep copy: nested profile slices and layer YAML
trees included) so a caller mutating its Config after construction cannot
re-scope or otherwise re-configure a live client. Validation: count
within create's safety cap (`config.IsCreatableCount`, the same
classifier verify's count assertion uses for persisted expectations),
prefix is a valid kind name (`config.ValidatePrefix`, also enforced by the
façade for library-constructed configs), profiles reference known layers,
state root creatable. All of this is unit-tested without Docker.

Defaults live in exactly two kinds of places: global defaults
(`config/defaults.go`: prefix, count, profile, node image digest, state root,
timeouts) and each layer's settings struct (OLM version, webhook namespaces /
UID / builder digest, …). The README documents every default and pin.

### 3.4 State

```
${XDG_STATE_HOME:-$HOME/.local/state}/kind-ocp/<prefix>/
├── kind-ocp-state.json            # 0600 — state marker (proves ownership)
├── expected-clusters              # 0600 — the count the last create set out to build
├── cache/<layer>/<pin>/…          # 0600 — layers' fetched-content caches, keyed by content pin
├── clusters/<name>/kubeconfig     # 0600 — cluster-admin credential
└── clusters/<name>/record.json    # name, context, profile, layers, node image, instance ID, created
```

The state root is created `0700` (kubeconfigs are cluster-admin
credentials), lazily on first write, and it is a verified boundary, not
just a
convention (`internal/fscheck`, `internal/state`): every component of the
path is checked before kind-ocp reads, writes, or returns anything under
it. Ancestors of the per-prefix directory may be shared system
directories — root- or caller-owned, writable by no one but their owner
unless the sticky bit protects entry substitution (the `/tmp` shape), with
symlinked components resolved hop by hop (macOS `$TMPDIR` lives under the
`/var` symlink). A symlink is only followed when the entry itself is
caller- or root-owned (in a sticky directory whoever owns an entry can
replace it), and every component of its target is checked — a target that
traverses another symlink is resolved the same way, hop by hop, so an
alias never depends on an unverified entry (a one-shot `EvalSymlinks`
would erase the intermediate links and hide exactly those). The
per-prefix directory and everything below it must be caller-owned,
private (0700/0600), and free of symlinks.
Verification and use are the same path: the walk returns the fully-resolved
directory it verified, and every read, write, provider handoff, and
recursive cleanup acts on that resolved path — never on the symlinked
alias it started from, which would leave the verified chain behind.
`delete` goes one step further for cleanup: it resolves the removable
root once, before deleting anything, and removes exactly that tree — an
ancestor alias re-pointed mid-delete is a refusal, not a silent switch
to whatever the state root resolves to by then. The `kubeconfig`
re-export hands back the path its post-export verification returned,
not the one resolved before it.
A restored or shared tree that cannot be verified fails closed with the
fix in the error; kubeconfigs are likewise refused by the client builder
(`kube.RESTConfig`) and by `kindocp.Kubeconfig` unless they are private,
caller-owned regular files. Credential writes are gated twice: the store
hands out a kubeconfig path only after a preflight (`fscheck.
CheckWriteTarget` via `store.KubeconfigPath`) that allows an absent file
and refuses an unsafe existing one — kind merges into an existing
destination, so the refusal has to happen before kind is invoked — and
the kind provider verifies what kind actually wrote, without repairing
it (no corrective chmod: kind creates new files at 0600, and a chmod
through an unverified path would itself be a write outside the
boundary). `record.json` gets the same treatment in both directions: a
read or a write through a symlinked or shared record file is refused.

Refusals carry their remedies. The ancestor policy's write-bit
refusals name the chmod fix for the offending path — shell-quoted, and
`chmod go-w` when both write bits are set (`chmod g-w` alone would
leave a 0777 directory 0757, still refused) — and are classifiable as
`fscheck.ErrUnsafeAncestor`; the state-root walk decorates that class
with the `--state-root` / `XDG_STATE_HOME` alternative, so one error
carries both remedies. This matters on umask-002 systems (the Debian
`usergroups` default), where other tooling leaves `~/.local` 0775 and
the default state root under it is refused as group-writable; the walk
creates a missing `~/.local` as 0700, so a fresh machine never hits
the refusal.

Mode bits alone do not describe access on macOS: an extended ACL entry
can grant access the mode does not show (a 0600 kubeconfig with an
`everyone allow read,write` entry is world-readable in fact). Both
policies therefore check ACLs there (`fscheck`'s `acl_darwin.go`):
managed entries refuse any ACL entry at all (kind-ocp never creates
them), and ancestors refuse entries that grant write access beyond the
mode bits while tolerating denying entries and read-only grants — macOS
home directories carry a harmless `everyone deny delete` entry, and read
grants match what the mode bits already permit on shared system
directories. The check reads the extended ACL through libc
(`acl_get_file`), which requires a cgo build — the default on macOS; a
`CGO_ENABLED=0` darwin build fails closed rather than silently skipping
the check. Linux needs no ACL parsing of its own: POSIX ACL access is
reflected in the mode's group bits (the ACL mask), so an effective
named grant widens them — `setfacl -m u:other:rw` turns a 0600
kubeconfig into 0660 — and the mode policy already refuses it, while a
grant the mask leaves ineffective grants nothing (a directory created
0700 under a default ACL inherits masked entries and stays safe).
Parsing the entries themselves would add nothing the mode does not
already say, and would reject those safe inherited trees.

When kind-ocp first creates the per-prefix directory it writes a state
marker (`kind-ocp-state.json`); an existing unmarked directory is adopted
only when empty, and recursive cleanup (`delete`) only ever removes a
marked, verified tree — a pre-existing unrelated directory under a custom
`--state-root` is never deleted, and `delete` checks that before deleting
any cluster, so a refusal leaves everything in place. The marker is
written once, at root creation, and never rewritten: only its `tool`
field is interpreted, every other field is ignored whatever shape it
carries, and nothing kind-ocp writes later can invalidate it. The expected
cluster count lives in a separate private file beside it
(`expected-clusters`): the count create set out to build is persisted
there by atomic replacement, before the first cluster is provisioned,
so a failed count write leaves the previous expectation and the marker
untouched — ownership and count validate independently. The assertion
semantics, including legacy and corrupt-state handling, are §3.6's.

Each record carries the cluster's
**instance ID** (the kube-system namespace UID): create binds it once the
cluster's API answers, before any layer runs, so every complete record —
and every pending record whose run died mid-layer — carries one. A cluster
deleted and re-created under the same name is a different instance, and
reuse or verify compares the live ID against the record's so a same-named
replacement is never trusted. An unbound record (its create run was
interrupted before the API answered) is never adopted either: the name
alone proves nothing, so reuse is rejected and recovery is delete and
re-create. `delete` removes every
kind cluster whose name has the exact generated shape
`<prefix>-<positive integer>` — queried from the provisioner, not from
state, and independent of the current count, so leftovers from a larger
count go too while overlapping prefixes (`team` vs `team-dev-1`) and
foreign names are never touched — **and** deletes the whole per-prefix
state directory. That closes the PoC's stale-state bug: a
`create` after `delete` starts from zero. Delete is idempotent; absent
clusters and absent state are not errors.

### 3.5 Provisioning flow

`create` resolves config, validates it eagerly (every cluster's profile is
resolved and every per-cluster override checked **before** the first cluster
is provisioned, so a mistake in the last cluster's profile cannot leave
earlier clusters behind), then for each cluster `<prefix>-<i>`:

1. Provision: if the kind cluster already exists, reuse it (reconcile) — but
   only when its state record matches the requested node image and profile
   and is bound to the live cluster instance; a mismatch (including
   "cluster exists with no record", i.e. unmanaged, an unbound record from
   an interrupted create, or a same-named replacement of the recorded
   instance) is rejected with instructions to delete and re-create, because
   kind-ocp never removes or upgrades applied layers. New clusters are
   created with `CreateWithRetain(true)` so kind keeps a half-created
   cluster instead of silently deleting it on a provisioning error.
2. Export the kubeconfig into the state dir (kind external endpoint),
   then verify it: the kind provider's post-write check (§3.4) is fatal —
   kind merges into an existing destination and would create a missing
   parent directory 0755. The store's preflight (§3.4) has already
   refused an unsafe existing destination before kind was invoked, so
   the verification refuses what kind produced instead of repairing it.
3. Write the record with status `pending` (managed, this image, this
   profile) — an honest marker if the run dies partway. On the reuse path
   it carries the existing record's binding; on the fresh path it is
   unbound until step 5.
4. Wait for node readiness: one bounded, context-aware check over the
   exported kubeconfig (`internal/kube.WaitForNodesReady`), on both the
   created and the reused path, before any layer touches the cluster. kind's
   internal wait is deliberately not used: it logs a timeout and returns
   success. The timeout bounds the whole wait through a deadline context
   passed to the node List call — a stalled apiserver response is cancelled
   at the deadline, and an all-Ready answer that arrives after the deadline
   is rejected, not accepted (the poll helper itself would accept a
   post-deadline "done"). Zero nodes is a failure, not a pass.
5. Bind the record to the cluster instance (kube-system UID) and rewrite it
   still pending — before any layer runs, so a mid-layer interruption
   leaves a bound record whose retry converges. A cluster replaced between
   the reuse check and this binding is rejected here too.
6. Apply each layer from the resolved profile, in registration order, with
   a contextualized logger; each layer decodes its own settings.
7. Rewrite the record with status `complete`, keeping the binding.

Failure at any step: exit non-zero with a chain that names cluster, step, and
cause; clusters are left in place; and an executable cleanup command
— `kind-ocp delete --config '' --prefix <p> --state-root <root>` for the
effective prefix and state root, POSIX-shell-quoted by `internal/shell.Quote`
so a state root containing spaces or quotes survives a copy-paste — is
always printed after a failed attempt, whether or not the run recorded any
clusters. The `--config ''` pin makes the pasted command independent of the
config-file lookup: a losing or stale `KIND_OCP_CONFIG` in the shell the
command is pasted into cannot break recovery (the kubeconfig success hint
carries the same pin). Explicit `delete` is the cleanup path; there is no
`--teardown-on-failure` flag (it deleted pre-existing clusters too, and an
always-printed exact command is simpler and safer).

All clusters are provisioned in one concurrent wave (per-cluster state
isolation, the PoC's parallel-deploy lesson): kind's `ensureNetwork` is
concurrency-safe by design (an already-exists creation error is
tolerated), and the Docker daemon deduplicates concurrent pulls of the
same digest, so a sequential first cluster would shield nothing — and
a failure in any cluster, cluster 1 included, stops nothing. Before
the fan-out, create checks cancellation, then ensures the state root once
(the discipline `state.walk` prescribes for concurrent creation — and
the boundary check the host tune runs behind, so a run whose state
root is refused never changed host settings on its way to failing),
records the run's cluster count in the private expectation file beside
the state marker (§3.6), and only then asks the provisioner — only
when it implements the optional host-limit capability
(`provider.HostLimitRaiser`), which the kind runtime does — to raise
`fs.inotify.max_user_instances` best-effort (Linux only, warn on
refusal, note on other platforms; a provisioner without the capability
is never asked, so nothing but a real container runtime on this host
changes host settings, and a cancelled run asks for nothing at all).
The raise itself re-checks cancellation before any write: the direct
procfs write cannot carry the context, so the check is explicit, and a
run that gave up never writes. The wave runs to completion: every
cluster's failure is reported in one aggregate error, and no in-flight
layer application is cancelled out from under its record.

All clusters share kind's default `kind` Docker network (kind behavior), which
is what makes cross-cluster NodePort reachability work — asserted by verify's
cross-cluster check (§3.6).

### 3.6 Verify model

`verify` runs, per cluster: global checks (all nodes Ready — zero nodes is a
FAIL; also cross-cluster NodePort reachability), the
record's instance identity (a same-named replacement FAILs `instance-id`,
and so does a record that was never bound to an instance), and every
enabled layer's `Verify`. Management state is reported
explicitly: an existing cluster without a state record FAILs
`managed-state` (instead of passing vacuously with zero layer checks), and
a record whose create run never finished FAILs `create-status`. Clusters
are selected by `list`, but every record-derived check (management status,
create status, instance identity, context, layer list) reads one current
record snapshot after selection: a record removed mid-verify FAILs
`managed-state` and stops, and a replaced record is verified as it now is.
An `instance-id` FAIL stops that cluster's remaining checks: they are
meaningless against a cluster the record does not describe. Output is
one line per check: PASS / FAIL (with detail) / SKIP (with reason). Any
FAIL exits non-zero. `verify <name>…` restricts to named clusters.

The whole-prefix form (no names — the audit form) opens with a
prefix-scoped `cluster-count` line: every cluster the last create set
out to build, per the expectation create persisted beside the state
marker, must be in the inventory (the union of the provisioner's
clusters and the state records). Without it, a cluster whose container
and state record both vanished is invisible to `list` and to every
per-cluster check, and the survivors alone would report all-PASS. The assertion reads only the persisted expectation — never a
verify-time count resolution, so a prefix created with `--count 3`
verified by a plain `verify` that would resolve count 2 reports the
create's truth. It also runs before verify's empty-inventory refusal:
with every cluster vanished there is nothing for `list` to select, and
the refusal alone would hide the audit FAIL behind a structural error —
instead the count line FAILs naming everything missing and the results
are returned (the CLI exits non-zero on the FAIL); the structural
error stands only when nothing exists and the assertion could not FAIL
(a prefix create never wrote an expectation for, or one that cannot be
asserted). A state root without an expectation (older binary), a
corrupt count — an integer no create could have written, or a value
that is not an integer at all (a string, a fraction, an overflow;
`state.ErrCorruptCount`) — or an unreadable tree all degrade to a
SKIP with reason and remedy — never a false FAIL, never blocking the
clusters that exist. The expectation file's shape is deliberately
independent of the ownership marker: a corrupt count is reported by
the count line alone, and a marker that does not parse keeps refusing
the tree (the kubeconfig check FAILs), because ownership and the count
are validated separately. Corrupt expectations are classified against
create's own count bound (`config.IsCreatableCount`) before any name
is generated: a corrupt count can be arbitrarily large, and the
generated-name set is allocated to match the count, so a huge value
can neither be reported as dozens of phantom missing clusters nor
reach the sized allocation. Only a valid expectation with named
clusters missing from both the provisioner and state FAILs, naming the
clusters and the recovery: re-run the original create command with the
same prefix, configuration, and count — the FAIL names the expected
count — because re-running create with a smaller count is a supported
downscope that rewrites the expectation and can clear the failure
without restoring anything, but only when the smaller count excludes
every missing cluster: no count create can write excludes
`<prefix>-1`, so a missing first cluster fails under every downscope.
Extra prefix-scoped clusters beyond the
expectation are not a FAIL — leftovers from a larger count are a
supported state, and each gets its own lines. The named form runs no
count assertion: a targeted verify during recovery must not fail on a
sibling.

The cross-cluster NodePort check (the Central→Sensor pattern's
requirement) runs after the per-cluster checks, over exactly the
clusters whose identity checks passed — a peer that failed
verification is reported by its own lines, never by a reachability
failure it did not cause (and a cluster named twice on the command
line is rejected up front: as two peers that are one cluster it would
satisfy the pair count with nothing to connect to). Per ordered pair
(source A, target B): on B, through the Kubernetes API, a namespace
holds a selectorless NodePort Service whose hand-written EndpointSlice
points at the endpoint B's own `kubernetes` service routes to (the
apiserver — a listener that exists on every cluster regardless of
profile, so the check pulls no image and depends on no layer); on A,
a TCP connect from A's control-plane node through the provisioner's
narrow probe capability (`provider.TCPProber`, typed IP and port —
no arbitrary node commands cross the provider boundary) — no image
preloaded on a kind node carries a connect tool (the node images are
distroless), so a pod-based client would force a registry pull into a
check that must also run on minimal-profile clusters. The endpoint a
probe receives is typed (netip.Addr and port) and never parsed as
shell language: the kind adapter's node-side script is a static
constant and the endpoint crosses to it as quoted positional
parameters, with scoped addresses and out-of-range ports refused
before the runtime is invoked at all. A prefix with a
single verified cluster SKIPs the check with that reason, and so does
a provisioner without the probe capability.

The probe's namespace ownership is proven, never assumed. The name is
unique to one preparation (a fresh random tail every run, so concurrent
verifies and killed-run leftovers never collide), and the namespace is
stamped with a per-attempt ownership marker — a create that errors is
not proof nothing was created (the server can persist the namespace
and lose the response), so an ambiguous create is settled by one
bounded marker read: a marked namespace is this attempt's and
registered for cleanup, an unmarked one is left entirely alone.
Before any write, the Service's endpoint is corroborated against the
provisioner's own view (`provider.ControlPlaneAPIEndpointResolver` —
the address and kind's internal API port the runtime reports for the
node), so a stale or tampered EndpointSlice cannot produce a PASS
that tested nothing. The mutation stays bound to the cluster instance
verify validated, and every child write re-reads and confirms the
namespace first. Deletions are UID-preconditioned (a replacement under
the same name is not the check's to remove) and confirmed by reading
under the cleanup's budget — a delete's return is a request, not a
result (finalizers hold objects past it). Cleanup covers partial
preparations exactly like completed ones, runs under its own bounded
context — a cancelled or expired check still removes what it created
— and folds its failures into the owning cluster's single line. Like
every layer check it leaves no state behind on every path the process
survives, and a namespace left by a killed run is never adopted or
removed — deleting the cluster removes such residue with everything
else. The pod-level half of that check — a workload pod on A reaching
B's NodePort — is asserted by the integration test with a real client
pod, and end to end by the StackRox example (§3.9).

### 3.7 Errors and logging

`log/slog` text handler on stderr at info level (library consumers pass
their own `slog.Logger` through `kindocp.Options` and control verbosity
there; the CLI carries no verbosity flag until a concrete need exists).
kind's own progress is adapted onto the same logger with a verbosity
boundary: user-facing messages (kind level 0 and below) pass through, while
kind's debug/trace output — which includes the raw kubeadm config with the
bootstrap token and the kubeadm init/join output — is discarded, so default
logs never contain credential material. Loggers are derived per
cluster and per layer (`cluster=kind-ocp-2 layer=olm`). Errors wrap with
cluster, layer, and operation context (`fmt.Errorf` chains, no error-code
enum). No bare sleeps: waits are condition-based with timeouts (internal/kube
poll helpers), and every wait bounds its API calls through the
deadline context.

### 3.8 Admission-webhook hardening

The scc-admission webhook is the most heavily hardened component in
the repo: it is an admission controller, and its Verify mutates the
cluster. Apply reads the stored MutatingWebhookConfiguration back
after server-side apply and fails the create on drift (SSA preserves
fields another field manager owns) — namespace allowlist, Pod CREATE
rules, no extra entries, no nonempty objectSelector, no
matchConditions — naming a scoped, POSIX-quoted recovery command.
Every client the probe uses refuses redirects and never embeds
redirect targets in its failures (a Location can carry credentials);
the probe's create is exactly-once (MaxRetries 0); the mutation is
bound to the cluster instance verify validated
(`Env.ClusterInstanceID`); the webhook Deployment's template and the
probe pod both set `automountServiceAccountToken: false`. These
properties are pinned by unit regressions against fake apiservers, plus
a real-API integration regression for the SSA-merge semantics.

### 3.9 Example recipe: `examples/stackrox`

Central on cluster 1, Sensors on 2..N over NodePort on the shared kind
network, released public images, collector disabled. A `package main`
(structurally unimportable — the create path can never reach it) using
kind-ocp's public surface plus standard client-go the way an outside
consumer would, with one deliberate exception: its credential workspace
is verified through kind-ocp's internal filesystem boundary
(`internal/fscheck`), the same policy the state tree walks, reused
rather than forked. Beyond kind-ocp's own requirements it needs only
the helm CLI at run time; its tests need no Docker, no helm, and no
network.

The two StackRox chart tarballs (central-services and
secured-cluster-services 500.0.1, appVersion 5.0.1) are fetched once
per run from charts.stackrox.io, verified against recorded SHA-256
digests before a bounded, traversal-refusing extraction. Sensors
register with a cluster registration secret (CRS — init bundles are
deprecated in Central 5.0) generated through Central's REST API over a
client-go port-forward. The CRS name is deterministic, so a re-run
converges: a 409 from the generate call lists the same-named CRS and
revokes it by id — only when exactly one entry holds the name — then
regenerates. Revocation removes only the bootstrap credential: Sensors
that already registered keep their issued identities, and the helm
upgrade that follows re-applies the fresh manifest everywhere. The
readiness gate is Central reporting every Sensor cluster registered
and HEALTHY — the end-to-end proof. Secrets (admin password,
CRS) live in 0600 files under a 0700 work directory, passed to helm
via `-f`, never through argv, never logged.

The workspace is a per-prefix sibling of the state root, derived from
the *resolved* state base and opened through the same `WalkDirNames`
walk the store uses — disjoint from the state tree by construction,
with no path comparison left to fool: on a case-insensitive volume
(macOS, a supported platform) two spellings that differ by case are
one directory while remaining two strings, exactly the shape a lexical
overlap check passes while pointing credentials into the tree
`kind-ocp delete` removes. Override containment is by directory
identity (`os.Stat` + `os.SameFile` over the override's ancestors) for
the same reason. The Central client authenticates Central before any
credential is sent: the TLS peer must present a certificate chaining
to the CA the chart's install hook wrote into the `central-tls`
secret, verified as `central.stackrox.svc`; redirect answers and
non-https base URLs are refused outright. The port-forward binds
127.0.0.1 only, local port chosen by client-go (port 0 — no
listen-close-use window), under a single cause-carrying cancel context
that is the forward's stop signal, every API call's lifetime, and the
thing the goroutine cancels the moment `ForwardPorts` returns — the
tunnel's own failure is published as the context's cause.

Values overrides (`--central-values`, `--sensor-values`) overlay the
generated values, one `-f` each, in order. A user-supplied path is
resolved to its absolute checked form before helm sees it (the
workspace's ancestor policy, private leaf): helm v4.3.1 reads a bare
`-` as stdin and parses each `-f` operand as a CSV record — a comma
splits it into several files, a quote breaks the parse, a newline or
CR ends the record early — so operands containing a comma, double
quote, newline, or carriage return are refused, and only the absolute
path is handed on. Overrides must be single-link files (hard-linked
overrides are refused — in-place writers elsewhere in the tree would
clobber them) and are checked private/caller-owned like all credential
files. helm's own stdout/stderr are discarded (its diagnostics quote
values content, which carries the admin password); a failed run
reports the exit status and the full shell-quoted command line.

## 4. Porting map from PR #23841

| PoC (tests/e2e/kind-compliance/) | kind-ocp |
|---|---|
| `ensure_kind_cluster` | `internal/provider/kind` Create + wait |
| `raise_inotify` | best-effort Linux sysctl with warning |
| `install_olm` | `internal/layers/olm` |
| placeholder CRDs + 3 singletons + Infrastructure status patch (`install_co` config-shim part) | `internal/layers/configopenshift` + `assets/` |
| node labeling (`install_co_olm` label line) | `internal/layers/nodelabels` |
| `OPENSHIFT_CRD_MAP` + `stage_openshift_crds` | `internal/layers/openshiftapicrds` (path map + staging from the pinned `openshift/api` module) |
| `apply_platform_shim` (objects.yaml, sccs.yaml) | `internal/layers/platformobjects` + `assets/` |
| `regenerate.sh` (+ python splice) | `tools/regenerate` (Go) |
| `install_scc_webhook` + `scc-shim-webhook.py` | `internal/layers/sccadmission` (Go webhook, TLS generated in Go, namespaces/UID configurable, concurrent server) |
| `install_co` OLM part (CatalogSource/OperatorGroup/Subscription, CSV fallback), `wait_profilebundles_valid` | `internal/verify/compliance` (CO fitness proof — never reachable from `create`) |
| multi-cluster parallel `up`/`down`/`verify` orchestration | `kindocp` façade |
| NOT ported: `render_charts`, `deploy_central`, `central_internal_endpoint`, `start_central_pf`, `generate_init_bundle`, `deploy_secured`, `central_api`, `cluster_id_for`, `cluster_ready` | `examples/stackrox` (example only) |

Gotchas to preserve land with the code that needs them and are
asserted by verify checks: OLM CRDs via SSA; wait for CRD Established before
using kinds; CatalogSource in namespace `olm`; SCCs via create (or SSA), with
delete+recreate on re-runs; status writes through the status subresource;
master label on control-plane nodes; serving-cert secret before CO starts;
CSV channel-head fallback; per-cluster temp/state paths; per-wait deadlines;
exit-code fidelity in Make recipes.

## 5. Testing strategy

- Unit (no Docker): config resolution and precedence, per-cluster overrides,
  profile/layer selection, name generation, state paths and permissions, CRD
  path map, webhook patch logic, manifest rendering, wait conditions against
  fakes.
- Hermetic scratch (`internal/testscratch`, wired into the affected
  packages' TestMain through `testscratch.Main`): unit tests do not
  depend on the ambient umask or TMPDIR chain. The helper adds the
  group- and other-write bits to the test binary's umask (preserving
  stricter ambient masks, never loosening them), because the testing
  package creates `t.TempDir` subdirectories 0777 — umask-subject, so
  under umask 002 they come out 0775 wherever the base lives — and it
  re-points `GOTMPDIR`/`TMPDIR` to a fresh 0700 directory directly
  under the system `/tmp` (sticky — the ancestor policy deliberately
  tolerates it) when the ambient chain fails that policy. Neither
  touches what the boundary refuses: tests that chmod a directory into
  an unsafe shape keep failing as designed, because chmod applies
  exactly the requested mode.
- Integration (build tag `integration`): lifecycle, cross-cluster
  reachability, the CO proof, N=3 concurrency. Docker-gated with a
  shared guard that is environment-aware: locally an unavailable daemon skips
  the test with a clear message; under CI (any environment setting `CI`,
  which every GitHub Actions runner does) the same condition fails it — a
  green CI run that skipped every test would be a false pass for exactly the
  job whose purpose is to run them.
- CO fitness proof (`internal/verify/compliance`): a
  deployment proof, never a verify check — an import-boundary test
  fails the build on any import of it outside itself and the tagged
  integration test, and it is one-shot on a fresh cluster (a
  serving-cert marker refuses a second run). The catalog it installs
  from is committed in the repo; `make pin-compliance-catalog`
  re-derives it from the pinned bundle and image digests through a
  pinned, externally-run crane. Measured cold, the full uncached
  suite (including the proof's per-cluster image pulls) runs in
  ~26–27 minutes against the Makefile's 60m go test budget
  (re-measured 2026-12-02 with the route-shim and monitoring
  tests in the suite; the six-layer-era number was ~17–18 minutes).
- Manual evidence: real `create`/`verify`/`delete` runs with command
  output recorded.

### 5.1 Local macOS development note

On macOS with Docker Desktop, `/var/run/docker.sock` is a symlink to the
Desktop daemon's socket, and that symlink's target has been observed to
change (it once pointed at a rootless podman machine, which kind refuses
with "rootless provider requires … Delegate=yes"). The documented local run
commands therefore pin the endpoint explicitly instead of trusting the
symlink:

```
export DOCKER_HOST=unix://$HOME/.docker/run/docker.sock
```

The full-profile suite also builds the scc-admission webhook image
(`docker build` through the provider's ImageBuilder capability), and that
needs the buildx CLI plugin discoverable **together with** DOCKER_HOST:
`~/.docker/cli-plugins/docker-buildx` must exist, and when DOCKER_CONFIG is
set in the shell it must point at a directory carrying that same
`cli-plugins/docker-buildx` entry — one without the other fails the build
with either "docker buildx not found" or a daemon-mismatch error. CI
(linux/amd64 GitHub runners) uses a plain rootful Docker daemon and needs
neither workaround. These are environment constraints, not kind-ocp
defects — the errors surface unchanged from kind through the contextual
wrapping.

### 5.2 Measured performance and resource budget

On the development machine (Docker Desktop 28.1.1), re-measured
2026-12-02 with all eight layers (the create numbers are historical —
measured on the sequential-first wave; the fully parallel wave's
before/after measurements are recorded with the §7 "Fully parallel
create" roadmap item): create 279 s cold and 273 s warm
for a `--count 2` full-profile run — 2 was the count default until
2026-12-04, when it became 1, and the re-run, verify, and delete
numbers in this list are from the same 2-cluster runs — cold and warm
have converged, because the dominant cost now sits inside the ephemeral
node containers (every fresh node pulls the OLM, prometheus
operator, reloader, and Prometheus images into its own containerd;
the daemon-level node image, 1.28 GB, is most of what cold adds);
three full clusters 239 s (clusters 2..N run concurrently, their
pulls and waits overlapping); a minimal cluster pair 52 s; a no-op
re-run (reconcile) 20 s; verify 27 s; delete ~1 s. The cold
integration suite runs ~26.5 min (§5.1). Per-cluster idle budget:
~1.8–2.0 GiB RAM and 8–20 % of one CPU per node container — the
monitoring stack (one Prometheus, the operator, the catalog server,
per cluster) roughly doubled the six-layer-era ~1 GiB — plus ~1.8 GB
in-node containerd and a ~4 MB writable layer per node; the node
image is shared once per daemon and the three locally built layer
images (scc-admission, route-shim, monitoring exporter) total
~43 MB. A small disk caps the practical cluster count well below the
64 limit. The hard count cap is 64 (enforced by create); there is no
concurrency limiter (a deliberate scope cut). The six-layer-era numbers this replaces: create 105 s cold /
85 s warm, reconcile 8 s, verify 17 s, minimal pair 58 s, three full
clusters 89 s, suite ~17 min.

## 6. Risks and mitigations

- Upstream pin drift breaks create or the CO proof → pins are defaults,
  overridable by config; bump procedure documented (README).
- kind library API instability → pinned version, thin `provider` boundary.
- Local-build webhook on create adds a docker build step →
  measured once and documented; if it proves fragile, the documented fallback
  is a digest-pinned third-party image with the patch logic tested by
  integration only (weaker webhook coverage than the fake-apiserver unit tests — avoid).
- CI cost of the CO proof → single job, label-gated on PRs, nightly (§2).
- macOS quirks (inotify, sysctl) → warnings, never failures.

## 7. Roadmap

- [x] **Consumer GitHub Actions.** Let GitHub-Actions jobs in other
  repos (StackRox, Compliance Operator) stand up kind-ocp clusters
  through reusable actions. Shape: a `create`/`delete` composite pair.
  `create` takes the cluster count, profile, prefix, state root, and
  config file; sets up buildx (the full profile's webhook build needs
  it); installs the pinned `kind-ocp` release (go install at a tag);
  runs `create` + `verify`; and emits a JSON output keyed by cluster
  name carrying kubeconfig paths and contexts — never credential
  content. The prefix defaults to a value unique per invocation —
  the run ID plus a random component (`ko-<run id>-<random>`) — so
  two default creates in one job never share a scope: a name
  prefix is not isolation on a shared Docker daemon, so the
  actions assume ephemeral hosted runners. `delete`
  runs `kind-ocp delete` and is designed for `if: always()`. No
  caching initially — restoring a cache directory leaves the state
  prefix populated without its marker, which the state store refuses.
  Deliverables stage under `action/` (create, delete, and a self-test
  workflow that consumes the pair end to end on ubuntu-latest, dispatch
  and nightly): the `.github/` tree is protected for workflow
  sessions, so moving the staged files into `.github/actions/` and
  `.github/workflows/` is an authorized-session step after the gates
  pass, followed by dispatching the self-test on the remote. A README
  section documents consumer usage. N>2 clusters needs larger
  runners.

  Delivered. Design record: §8 (one deviation from the sketch above:
  no buildx setup step, with evidence). The staged move into
  `.github/` was executed per `action/MOVE.md`, removed once it
  landed.

- [x] **Released-payload pins — provenance, existence gate, newer-payload
  detector.** Branch-independent groundwork for the re-pin (review
  P0-2; owner decision 2026-12-11: pin released versions only — no CI
  builds). internal/payload records the tracked payload identity —
  the Cincinnati channel (stable-5.0), the version (5.0.4), and the
  digest-pinned ocp-release image whose imageReferences map the
  service-ca-operator, machine-config-operator, and kube-rbac-proxy
  components to public commits — while `payload.Version` stays 5.2.0
  (the emulated release moves only with the re-pin). check-pins gains
  a payload-provenance entry that resolves the tracked channel
  through the existing Cincinnati machinery, asserts exactly one
  imageReferences tag per component, and classifies current (naming
  the payload and all three components) or drifted-advisory (a newer
  payload exists — the bump signal). check-pins also gains the
  digest-existence gate (review P1-1): every registry image digest
  pinned under internal/ resolves by digest against its registry
  (quay.io, ghcr.io, docker.io) in the same run, with missing
  (404) and not-anonymously-pullable (401/403 after the anonymous
  token) distinguished from unreachable (unknown, advisory) — and the
  two former FAIL the run naming the pin, its layer, and the failure
  mode, where drift stays advisory. Design record: §17.

- [x] **OKD/SCOS stream as tracked provenance (check-pins).** The
  §17 branch (d) groundwork, landed while the deployed pins are still
  origin-CI: the advisory drift state is true and named, so the
  machinery's live proof stays separate from the re-pin's review.
  check-pins' tracked-payload walk moves to the OKD stream: the graph
  resolves at `https://updates.okd.io/api/updates/graph` (a different
  path from OCP's, beside api.openshift.com in the allowlist, which
  the openshift/api CRD check keeps), the tracked payload validates
  as `quay.io/okd/scos-release@sha256:<digest>` and reads through
  `quay.io/v2/okd/scos-release`, and the report names the endpoint
  and channel it consulted. The OKD version grammar X.Y.Z-okd-scos.N:
  nodes outside the grammar (`.ec.` and everything else) are skipped,
  selection filters to the tracked minor (the live stable-5.0 graph
  mixes a 4.22.0-okd-scos.10 node in, probed 2026-12-15), the suffix
  orders numerically (.9 < .10), and one version string carrying two
  payloads is unknown, never a guess. internal/payload's tracked
  identity moves to the OKD stream (TrackedVersion
  5.0.0-okd-scos.10, TrackedPayload scos-release@sha256:5832475a…;
  Version stays 5.2.0 — it moves only with the coupled re-pin), and
  the newer-payload detector watches the OKD stream. A new
  deployed-image binding entry (the sol review's condition 1) carries
  the whole chain in one walk — graph → the tracked version's node →
  payload digest → image-references → component digests, all
  anonymous — comparing the payload's service-ca-operator and
  machine-config-operator components against the layers' deployed
  OperatorImage pins: drifted (advisory) with both digests named per
  layer while the origin-CI pins stand (the re-pin-pending state),
  current only when both layers deploy the payload's components;
  kube-rbac-proxy stays in the read as the sidecar re-decision's
  evidence, deliberately unbound. The moved TrackedPayload rides the
  digest-existence gate (missing or not-anonymously-pullable fails
  the run). Parser and binding unit tests run against the recorded
  live graph (testdata/okd-stable-5.0-graph.json), not a hand-invented
  one. Gates: `make check-pins` exits 0 — provenance current, binding
  drifted advisively naming both layers, zero missing, zero
  unpullable.

- [x] **The coupled service-ca + machine-config re-pin (§17 branch
  (d)).** ONE increment, both layers: payload.Version is shared, the
  5.2 MCO refuses a mismatched images.json version, and the SCOS
  service-ca operator blocks on a version-matched FeatureGate entry,
  so a staggered move leaves one layer's live gate red between
  increments. payload.Version → "5.0.0-okd-scos.10" (string equality
  with the deployed SCOS operators; ParseGeneric verified in the
  MCO's vendored apimachinery), moving --payload-version, images.json,
  the os-image ConfigMap's releaseVersion, the FeatureGate status
  entry (re-derived as exactly the union of gates the two deployed
  operators query at the Default feature set), and the service-ca
  ClusterVersion status together. Service-ca first (OperatorCommit →
  ed872ba1…, 13 manifests re-fetched, OperatorImage →
  scos-content@sha256:e830d67b…), then the MCO's eight manifests
  (OperatorCommit → aa5d2b3b…, OperatorImage →
  scos-content@sha256:8726f93d…). kube-rbac-proxy decided on
  evidence: the SCOS kbrp vendors the reachable x/net set
  (GO-2026-6603/6610/6611/6612/6617), so the default keeps the brancz
  v0.23.1 pin and records why in the provenance; moving to SCOS needs
  a per-advisory triage plus a documented owner exception. The
  sol review's three conditions are the gates: executable scans
  (govulncheck -mode binary, per-advisory reachability) of the exact
  deployed binaries per docs/maintenance.md, a FRESH kind cluster
  with anonymous pulls only where both layers roll out green
  (sidecar Ready, live pods verified at the intended digests, MCO
  pool convergence, service-ca cert injection), and check-pins
  coherence (the binding entry current; the origin-CI same-tag and
  branch-head comparisons retire with the CI pins — no entry may
  describe a stream a deployed pin no longer comes from; fixtures
  re-recorded per maintenance.md; the scos-content deployed digests
  ride the existence gate). Never a mirror, never a pull secret,
  never a silent substitution.

  Delivered; execution record in §17.

- [x] **OKD-stream docs record.** maintenance.md: the self-build
  fallback recorded as the emergency path if the SCOS stream ever GCs
  a pinned digest or stalls (trial-proven mechanics, /tmp/opencode/
  build-our-own-study.md; named owner decision required before use),
  and both layers' bump procedures rewritten for the OKD stream (a
  bump starts from the newer-payload detector's report, re-derives
  component commits and digests from the new payload's
  image-references, re-fetches, re-renders, re-scans, re-records; the
  origin-CI interim-pin procedure retires). PLAN §17 execution
  record: what landed, the kbrp decision and its reason, the scan
  record, the amd64-only limit stated (status quo), the trust basis
  named. reference.md: the two layers' entries gain the OKD source,
  version 5.0.0-okd-scos.10, and the digest chain. README untouched.

  Delivered; execution record in §17.

- [x] **Pins-staleness CI job (check only).** A scheduled (weekly) job
  that compares every pinned external input against its upstream
  source and reports drift — deliberately check-only: no self-update,
  no auto-PR; humans merge bumps (the platform-objects and catalog
  diffs are reviewed like vendored content). New tool
  `tools/check-pins` plus a workflow file (now at
  `.github/workflows/pins-stale.yaml`, moved there by an authorized
  session after the gates passed — `.github/` is protected for the
  workflow sessions).
  Source policy, per pin: openshift/api via the Cincinnati graph
  (stable-4.X channel) for the newest stable payload, resolving the
  payload's openshift/api component commit for exact provenance —
  never `release-4.X` branch heads, which are not stable releases —
  reporting drift in the 33 consumed CRDs, not unrelated commits;
  kind node image from the compatible kubernetes-sigs/kind release
  notes (never Docker Hub's newest tag), tracking the kind library
  alongside; OLM releases with the configmap registry image tracked
  with its release, not independently; StackRox charts from
  charts.stackrox.io/index.yaml; platform-objects by comparing
  managed content (not just commit SHAs) against both pinned upstream
  operator commits; the CO-proof pins either inventoried in full
  (the four Quay `:master` image pins, the opm server image, the
  pinned crane — the GHCR bundle `:latest` is a development feed,
  not stable Red Hat CO) or excluded per source with the exclusion
  recorded in the tool's output. Job behavior: bounded requests with
  retries honoring rate-limit headers; every source reports current,
  drifted, or unknown — an outage is not drift; same-tag digest
  changes are separated from newer releases; the report is a weekly
  summary (issue writes only once the signal proves useful, one
  fixed serialized issue, edited only on material change, never
  closed on partial results); bump instructions name the exact pin
  edits — the Make targets regenerate from existing pins, they do
  not discover new ones.

  Delivered. Design record: §9 (the opm server image resolved to
  EXCLUDE — the sketch's "or excluded per source" branch, with live
  ghcr.io evidence). The staged move into
  `.github/workflows/pins-stale.yaml` is recorded in
  `tools/check-pins/MOVE.md`, to be removed once it lands.

  Increment checklist (one gated increment per pass; this roadmap item
  is checked off only when every increment below has landed):

  - [x] 1. **Skeleton: inventory, single-source pins, report.**
    Behavior-preserving moves make every main-package pin importable —
    regenerate's kas/kcm commit pins (with the upstream addressing they
    name) to `internal/layers/platformobjects`; pin-compliance-catalog's
    crane, bundle, and image pins (with the imagePin type and its
    digest-ref method) to `internal/verify/compliance`, whose
    import-boundary test gains `tools/check-pins` as a third read-only
    consumer; the example's chart pins (also package main — the same
    necessity the other two moves answer) to `examples/stackrox/chartpins`;
    olm's reviewed release digests exported. `tools/check-pins` reads
    every pin from its enforcing code (go.mod for the kind library,
    the consumer actions' YAML for their input defaults and
    SHA-pinned actions), renders the full inventory — eight checkable
    entries, four recorded exclusions — with enforcing locations and
    bump instructions,
    classifies current/drifted/unknown (an outage is unknown, never
    drift; same-tag digest changes stay a distinct drift kind from
    newer releases in the result shape), and exits 0 on any complete
    report, non-zero only on structural failure. Checkable entries
    report unknown with the increment that lands their checker.
    `make check-pins` runs it. Unit tests pin the entry set, the report
    rendering, and the go.mod read — no network. The moved tools'
    outputs stay byte-identical (existing fixture tests); docs naming
    the moved constants are updated.
  - [x] 2. **Content-comparison sources.** The bounded HTTP client
    (per-request timeout, bounded retries with backoff honoring
    Retry-After and X-RateLimit-*, size-capped bodies) tested against
    fakes. openshift/api via the Cincinnati stable-4.X graph: resolve
    the newest stable payload's openshift/api component commit (never
    `release-4.X` branch heads, never candidate/fast channels); on a
    commit difference, compare the 33 consumed CRD manifests' content
    and report which changed — bare commit movement is noise.
    platform-objects by managed-content comparison against both pinned
    operator commits: committed asset bytes vs the pinned commits'
    upstream bytes (integrity), and the pinned commits' bytes vs
    upstream HEAD (staleness); drift only when managed content
    actually differs.
  - [x] 3. **Release-metadata sources.** The kind node image from the
    compatible kubernetes-sigs/kind release's notes (never Docker
    Hub's newest tag), the kind library tracked alongside; two drift
    kinds: the pinned tag resolving to a different digest, and a newer
    kind release. OLM: the pinned release's two manifest assets vs the
    reviewed digests (same-release digest change — release assets are
    mutable) and the newest OLM release; the configmap registry image
    tracked with its release (version signal from the release's go.mod
    at the tag, never quay.io tag listings; the pinned tag's current
    digest per the same-tag rule).
  - [x] 4. **Registry-index and CO-proof sources.** StackRox charts
    from charts.stackrox.io/index.yaml: pinned versions still present
    with the recorded SHA-256 (same-version digest change) vs the
    newest chart version, both charts on one appVersion. The CO-proof
    pins: the four Quay `:master` pins (same-tag digest change), crane
    (newest go-containerregistry release), and the opm server image —
    the last either checked or excluded with its recorded reason if no
    stable upstream tag exists, the choice and evidence recorded in
    the design record. No "checker pending" entries remain.
  - [x] 5. **Staged workflow, docs, design record.**
    `tools/check-pins/workflow.yaml` (weekly cron at a quiet arbitrary
    minute plus workflow_dispatch, `permissions: contents: read`,
    explicit timeout-minutes, ubuntu-latest, no secrets, ci.yaml's
    exact SHA-pinned actions, location-independent content so the
    authorized move is a pure `git mv`) and `MOVE.md` recording the
    authorized-session steps. docs/maintenance.md documents the job:
    schedule, report location, exit semantics, exclusion policy. The
    design record lands here (per-source choices, the future
    issue-write policy verbatim: one fixed serialized issue, edited
    only on material change, never closed on partial results), and the
    roadmap item is checked off.

- [x] **Operator starter: Strimzi (Kafka).** A second tested example
  for a workload unrelated to StackRox/CO, proving the substrate serves
  the general OCP-reliant audience: `examples/strimzi`, an
  `examples/stackrox`-shaped recipe using only kind-ocp's public
  surface plus standard tooling. The demo topology is the multi-cluster
  shape itself: Kafka on cluster 1, a MirrorMaker 2 (KafkaConnect)
  deployment on cluster 2 replicating topics cluster-to-cluster over
  the shared kind network's NodePorts — the same cross-cluster proof
  the StackRox example makes, for a different audience. The operator
  installs through OLM from a pinned community catalog (bundle and
  image digests verified like every other external input — the catalog
  construction follows the CO proof's pattern; OLM removes the
  community catalog, so the example supplies its own). Constraints:
  internal listeners only — the Route API is absent by design, so
  external `type: route` listeners are out of scope and documented as
  such; the pinned bundle's images must be multi-arch so the example
  runs on Apple Silicon; resource requests shrunk to kind scale;
  converging re-runs (delete and re-create, or re-apply) per the
  example conventions; secrets handled per the established credential
  policy. The readiness gate is a topic produced on cluster 1,
  replicated by MirrorMaker 2, and consumable from cluster 2 — the
  end-to-end proof. A README states what the run proves and where real
  OpenShift remains necessary (Routes, integrated registry).

  Increment checklist (one gated increment per pass; this roadmap item
  is checked off only when every increment below has landed). Design
  record: §10.

  - [x] 1. **Pins package, committed catalog, regeneration tool.**
    `examples/strimzi/strimizipins` holds the example's pin table
    (the digest-pinned OperatorHub community-operators bundle image,
    the CSV's version, the Kafka version and image the example runs,
    the digest-pinned opm catalog-server image, the pinned crane the
    regeneration reads the registries through) in an importable
    package, the chartpins precedent. The committed catalog manifests
    (`examples/strimzi/catalog/manifests`) are the pinned bundle
    image's `/manifests` content, regenerated by
    `tools/pin-strimzi-catalog` (`make pin-strimzi-catalog`): the
    tool hash-verifies the bundle manifest against its pin, refuses
    any CSV image reference that is not an immutable digest, and
    verifies every image the CSV carries plus the catalog server
    image is a manifest list carrying linux/amd64 and linux/arm64
    before it writes; an unchanged-pin re-run is byte-identical. The
    example's catalog assembly embeds the committed manifests,
    validates the same digest rule at run time (the refusal happens
    before anything is applied), renders the deterministic
    file-based-catalog stream, and pins its size against the 1 MiB
    ConfigMap cap with headroom — a bump that approaches the cap
    fails the bump, not a run. Hermetic unit tests cover the pin
    table, the assembly, the digest refusal, and the size budget; no
    cluster is touched.
  - [x] 2. **OLM install and operator readiness.** The recipe's
    cluster driving (kindocp façade, `--prefix`/`--count`
    ≥ 2/`--state-root` through `config.Resolve` with an empty Env,
    profile always full), the catalog server pod in the `olm`
    namespace (the CO proof's gotchas: the ConfigMap subPath-mounted
    as a single file in an otherwise-empty served directory, the
    `olm.catalogSource` pod label against OLM's default-deny ingress
    policy, the grpc health-probe readiness), the CatalogSource,
    OperatorGroup, and Subscription, and the bounded CSV
    resolve-and-succeed wait plus the operator Deployment's rollout
    wait. Failures exit non-zero naming cluster, phase, and cause,
    and leave the clusters in place. Hermetic rendering tests.
  - [x] 3. **Kafka and MirrorMaker 2.** The source Kafka on cluster 1
    (KafkaNodePool, KRaft, single broker, kind-scale resources and
    JVM options) with a `nodeport`-type PLAINTEXT listener whose
    brokers advertise the cluster-1 node's address on the shared kind
    network; a target Kafka (internal listener only) plus one
    MirrorMaker 2 on every cluster 2..N replicating from cluster 1;
    bounded Ready waits for every workload. No `type: route`,
    `type: ingress`, or `type: loadbalancer` listeners and no Route
    objects anywhere. No entity operator: the Kafka CRs deploy no
    topic/user operator. The pinned CSV carries
    `STRIMZI_DEFAULT_TOPIC_OPERATOR_IMAGE` as a literal digest, but
    that env is not a contract — a future bundle could drop it and
    the topic operator would then run Strimzi's floating
    `quay.io/strimzi/operator:latest` fallback (§10) — so any future
    enabling requires first re-verifying that env's literal digest
    pin. A reused cluster passes an adoption gate before any workload
    apply: live Kafka/MM2/node-pool objects carrying image overrides,
    operand stanzas, or pod templates the recipe never renders are
    refused — the remedy is whoever manages the stanza removing it in
    place or a clean demo cluster, never deleting the object (the
    node pool runs the KRaft controller role beside its living Kafka,
    and a bare pool deletion has stranded the demo's quorum; §10) —
    and so is a foreign node pool labeled for the run's Kafka, which
    the operator would reconcile into it (§10). Hermetic rendering
    tests.
  - [x] 4. **Readiness gate.** A run-unique topic on cluster 1, a
    bounded set of run-unique messages produced on cluster 1, and a
    consumer on every target cluster reading exactly this run's
    messages from that cluster's own Kafka within a bounded wait —
    the end-to-end cross-cluster proof. Converging re-runs re-prove
    the gate with their own new messages. The run prints what it
    proved and the exact cleanup command.
  - [x] 5. **Pins inventory and docs.** check-pins inventory entries
    (or recorded exclusions with real reasons) for every new pinned
    input: the Strimzi release via the GitHub release listing, the
    opm server image via the quay same-tag rule, the crane pin, the
    CSV digest pins; the entry-set tests updated. The example README
    (proves/does-not, prerequisites, run and cleanup, pins, secrets,
    why `type: route` is out of scope, where real OpenShift remains
    necessary, known limitations), the root README's pins table and
    example references, docs/maintenance.md bump procedures, and the
    roadmap checkbox once every increment above has landed.

- [x] **Release binaries.** Cross-built, checksummed release
  artifacts so consumers need no Go toolchain:
  `kind-ocp-<os>-<arch>` for linux/amd64, linux/arm64, darwin/amd64,
  and darwin/arm64, plus a `SHA256SUMS` file, attached to the GitHub
  release of each tag. A release workflow stages under a
  non-protected path (`.github/` is protected for workflow sessions —
  the consumer-actions and check-pins authorized-move pattern) and
  builds on tag push. Per-artifact smoke tests prove every artifact
  runs on its platform (linux artifacts in containers, darwin
  artifacts natively), and a draft release is validated on the remote
  before it is published. Design constraint the round must resolve
  before anything builds: darwin artifacts must keep cgo enabled —
  the state tree's extended-ACL checks fail closed in a
  `CGO_ENABLED=0` darwin build — so plain cross-compilation from
  linux does not suffice for darwin (mac runners, or a cgo-capable
  cross toolchain). This item unblocks the curl install line in the
  README rework below.

  Increment checklist (one gated increment per pass; this roadmap item
  is checked off only when every increment below has landed). Design
  record: §11.

  - [x] 1. **Release build and the local smoke gate.** `make release`
    builds `dist/kind-ocp-{linux,darwin}-{amd64,arm64}` plus
    `dist/SHA256SUMS` — the five files a tag's GitHub release
    attaches. The build entry points are phony and always build, so
    no invocation is ever answered from a stale binary (a file target
    keyed on the artifact output would leave one in place when the
    source changes or the tree already holds artifacts; Go's build
    cache makes an unconditional rebuild cheap). A runner that can
    only build its own platform builds its pair through
    `release-linux`/`release-darwin` (the darwin builds need the
    macOS SDK), and `make release` runs both, then the checksums
    through a sub-make so `make -j release` stays ordered. Linux
    builds with `CGO_ENABLED=0` (the linux ACL path is pure Go; the
    artifacts come out static ELF — no dynamic loader, so they run on
    musl), darwin with `CGO_ENABLED=1` (the state tree's
    extended-ACL checks fail closed without cgo; either darwin arch
    builds on one darwin host through the universal SDK). `make
    release-checksums` is assembly-only: it hashes exactly the four
    artifact names (never a glob of whatever else dist/ holds), fails
    on a missing artifact without invoking any build, refuses a
    directory at the manifest path, and assembles the manifest under
    a mktemp-unique temp name that is renamed into place only after
    the hashing succeeds and removed on failure — so a failure never
    trades a valid SHA256SUMS for a partial one and never touches an
    unrelated file. The release workflow's assembly job regenerates
    the manifest over downloaded artifacts through it. `DIST=<dir>`
    relocates the output, quoted throughout so a path with spaces
    works. `tools/release/local-gate.sh` builds through the make
    targets with `DIST` pointed at its own scratch directory — never
    the checkout's dist/, which the gate has no business clearing —
    asserts each artifact's `file(1)` format and its embedded build
    settings (`go version -m`: CGO_ENABLED=0 on the linux pair, 1 on
    the darwin pair — a static ELF proves no dynamic loader, not the
    build setting), checks `SHA256SUMS` is exactly four
    `<64 hex>  <name>` lines and verifies it, and asserts the
    checksum target's own failure contract (assembly-only
    regeneration, unique temp name, directory and missing-artifact
    refusals) against colliding scratch trees. Then it smokes every
    artifact on its platform: `--help` must exit 0 with the usage
    banner, the linux binaries in `alpine:3.20` containers of their
    own architecture with no Docker socket mounted (the run must
    refuse with "kind-ocp requires Docker"), the darwin binaries
    natively (arm64 directly, amd64 under `arch -x86_64`) through a
    read-only `kubeconfig` lookup against a gate-unique prefix and a
    fresh state root, which must end in "no state record and no live
    cluster" — the state walk passing the macOS extended-ACL checks
    is the cgo proof. A negative control closes the loop: a
    deliberately `CGO_ENABLED=0` darwin build must fail the same
    smoke with the cgo refusal, so the positive smokes' silence is
    evidence, not vacuity. No containers or state are left behind;
    the daemon's other clusters (the default prefix) are never
    referenced. No `version` command: the roadmap requires platform
    identity and execution, which `file(1)`, `go version -m`, and
    `--help` already prove without a new public command.
  - [x] 2. **Staged release workflow and its contract tests.** The
    tag-push workflow is staged at `tools/release/workflow.yaml`
    (`.github/` is protected for workflow sessions; the pins-stale
    precedent), complete and operative as-is: nothing in it names
    its own location, so the authorized move is a pure `git mv` (the
    runbook is `tools/release/MOVE.md`). It triggers on `push` of
    `v*` tags only, and runs three jobs: `build-linux`, a matrix over
    the two linux architectures with each leg on its own
    architecture's runner (native arm64 hardware, not QEMU
    emulation); `build-darwin`, on one macOS runner (cgo needs the
    macOS toolchain; the universal SDK builds both darwin arches on
    one host; the amd64 smoke runs under Rosetta with a preflight
    naming the missing prerequisite, and the darwin smoke is
    `--help` only — hosted macOS runners ship no Docker daemon, so
    the state-walk cgo proof stays with the local gate); and
    `release`, the only job granted `contents: write` over the
    workflow-level `contents: read`. Both build jobs build through
    the same make targets the local gate runs and assert the
    artifacts' embedded CGO_ENABLED through `go version -m`. The
    release job downloads the four artifacts flat, regenerates
    `SHA256SUMS` through `make release-checksums` (assembly-only: a
    missing artifact fails the job; no build ever runs there),
    verifies the manifest with the consumer command, and creates the
    tag's DRAFT release with the five files in one
    `gh release create --draft --verify-tag` call through the
    preinstalled gh CLI, authenticated with the ephemeral job token.
    It never publishes and never updates: before creating, the
    release job lists every release of the repository through
    `gh api --paginate` — the REST list serves drafts to the push
    access its write-scoped token holds; the by-tag endpoint
    `gh release view` resolves through serves published releases
    only — and refuses an exact tag match, because a rerun that
    replaced assets would bypass the validation between draft and
    publish; a failed listing is refused with its error shown rather
    than read as an empty list; the job is serialized per tag
    (concurrency group on the tag, `cancel-in-progress: false`) so a
    re-run cannot race its listing past the first run's create; and
    `--verify-tag` refuses a tag missing on the remote. The tag must
    also still name the commit the run built: the per-tag concurrency
    serializes release jobs, not tag updates, and each job's checkout
    verified the tag peeled to the event commit only when it fetched
    — a tag force-pushed to another commit after the release job's
    checkout would otherwise attach the old build's files to the new
    commit's tag, and `--verify-tag` checks only that the name
    exists. So before the create, the attach step resolves the tag as
    the remote holds it then, through one authenticated `git
    ls-remote` for the tag's exact ref pair — the peeled `^{}`
    ref is the commit an annotated tag marks, and a lightweight
    tag's own ref is its commit — refusing a failed or missing
    lookup, a lookup that matched no exact ref, and any resolved
    sha other than the event SHA (a tag naming a tree or a blob
    cannot pass it: such a sha is not a commit's); the create's
    notes record the built commit, and the release procedure has
    the operator confirm the tag still names it before publishing
    (closing the instant between the attach step's resolution and
    its create). Release tags must never be moved — fix forward
    with a new tag.
    Two
    no-network Go tests hold the workflow to this contract:
    `workflow_contract_test.go` parses the real file at either known
    path (staged or operative; both existing fails the test — the
    move must not leave a copy) and checks the trigger, the build
    matrix and make targets, the release job's dependencies,
    per-tag serialization and permission scope, and the SHA-pinned
    actions (`actions/checkout` and `actions/setup-go` identical to
    ci.yaml's pins, compared from the parsed references), with a
    focused mutation table over the real file proving each check
    bites; `attach_step_test.go` executes the attach step's actual
    script against a stub gh and a stub git, proving an exact-tag
    match — published, draft, or both, including a tag containing
    a double quote — is refused with no write attempted, a listing
    failure is refused with its error shown, near-miss names and
    an empty list are a missing release, and the tag resolution
    holds: a lightweight and an annotated tag both resolve to the
    built commit and become exactly one draft create carrying
    `--draft`, `--verify-tag`, the five files, and the built
    commit in its notes, while a moved tag — lightweight or
    annotated through its peel — a failed or missing lookup, a
    lookup that matched no exact ref, a tag resolved by anything
    but its own name (a tag containing "#", which a REST path
    would turn into its prefix tag's lookup), and a failed create
    are all refused with the failing tool's error visible.
  - [x] 3. **Docs and design record.** A README "Release binaries"
    section: the five files a tag's release carries, the static-ELF
    linux / cgo darwin distinction, and the checksum-verify commands
    on both platforms (the same commands the draft's release notes
    carry, plus `--ignore-missing` for a directory holding only some
    of the five files). The release procedure in docs/maintenance.md
    ("Release binaries"): tag → workflow → validate the draft →
    publish, with the failed-run discipline — a leftover draft is
    deleted before a re-run, and a published release is never
    deleted to re-run a build (fix forward with a new tag). The
    design record in §11, including the darwin-cgo decision and its
    evidence. With all three increments landed, the roadmap item is
    checked off.

- [x] **OpenShift deployment-mode enablement.** Queued behind the
  release-binaries item above. Today the substrate's OpenShift-ness
  serves monitored workloads only: a consumer that *deploys* in
  OpenShift mode cannot run — the StackRox charts with
  `env.openshift` unset auto-detect OpenShift from the served
  `config.openshift.io/v1`, then fail on the objects that follow
  (observed live: ServiceMonitor/PrometheusRule into
  `openshift-monitoring`, `no matches for kind
  monitoring.coreos.com/v1`). The motivation is CI: promoting this
  substrate to carry part of StackRox's real-OCP verification means
  running the same `env.openshift=true` values real OpenShift CI
  runs, so the code path under test is the production one. Three
  pieces, each an established pattern:

  1. **Standard SCC set**: `nonroot-v2` at minimum (the charts bind
     to it), the rest of the standard set alongside — regenerated
     from the same pinned upstream commits the platform-objects
     layer already reads.
  2. **Route API**: the `route.openshift.io/v1` CRD through the
     openshift-api-crds fetch pattern, plus a Route shim controller
     — the scc-admission precedent: watch Routes, program NodePort
     services behind them, populate `status.ingress` (host,
     conditions) the way the real router does. CRD-only is not the
     goal: without reachability, the exposure path under test is a
     stub.
  3. **Monitoring**: the `monitoring.coreos.com/v1` CRDs
     (ServiceMonitor, PrometheusRule — what makes the charts'
     OpenShift mode apply at all), then the prometheus operator and
     one Prometheus instance through a pinned OLM catalog (the
     Strimzi/CO pattern) so scraping is real enough to assert
     against.

  Fidelity is recorded honestly: the shim is not openshift/router
  (no host-network semantics) and the monitoring stack is not
  cluster-monitoring; the README's "where real OpenShift remains
  necessary" gets the new line. check-pins inventory entries for
  every new pinned input. The stackrox example keeps its
  `env.openshift: false` pin until this lands and is proven;
  dropping it is a follow-up decision, as is the CI promotion
  itself (consumer-owned).

  Delivered — all five increments below landed through their gates;
  the design record is §13 (the SCC set and platform-objects round,
  the Route CRD round, the route-shim section with its review and
  security rounds, the monitoring section with its Verify-hardening
  round, and the increment-5 record at the end). The `env.openshift:
  false` pin stayed by the recorded follow-up decision at the time;
  that follow-up has since landed — §14's increment-3 record flipped
  it.

  Increment checklist (one gated increment per pass; this roadmap item
  is checked off only when every increment below has landed). Design
  record: §13.

  - [x] 1. **Standard SCC set.** Grow `sccs.yaml` from the two SCCs to
    the full standard set — every `scc-*` manifest the pinned
    kube-apiserver-operator commit's bootkube bindata ships (13,
    `nonroot-v2` included; the `crb-*` files beside them stay out:
    without SCC admission they are inert). The set membership lives
    in `internal/layers/platformobjects` (`UpstreamSCCNames`), read
    by tools/regenerate (fetches every manifest, records the fixtures)
    and tools/check-pins (the content comparison covers every
    manifest); the assembly (`AssembleSCCsAsset`) validates and
    assembles the whole ordered set, so the writer, the weekly check,
    and the layer's fixture tests share one reading. Create semantics
    unchanged. The regenerated asset and fixtures are committed.
  - [x] 2. **Route CRD.** `routes.route.openshift.io` joins the
    openshift-api-crds layer's `CRDSources` (the manifest exists in
    the pinned openshift/api module at
    `route/v1/zz_generated.crd-manifests/routes.crd.yaml`); the pin
    file is regenerated (digest + size bound), every "18 CRDs"
    reference in code, comments, and docs is updated, and the
    layer's tests grow with the table.
  - [x] 3. **Route shim layer.** A new builtin layer, `route-shim`,
    on the scc-admission precedent: a Go controller image built at
    create from embedded source (digest-pinned builder,
    content-hashed tag, `imagePullPolicy: Never`), running in-cluster
    and watching Routes; for each Route it programs a NodePort
    Service behind it (selector copied from the Route's target
    Service, the Route's `port.targetPort` resolved against that
    Service's ports, the Service owned by the Route through an
    ownerReference so the apiserver's GC removes it with the Route)
    and populates `status.ingress` — host, `routerName`,
    `wildcardPolicy`, the Admitted condition — through the status
    subresource, host taken from `spec.host` when set and otherwise
    `<name>-<namespace>.<domain>` with the domain read from the
    `IngressController default` the platform-objects layer applies.
    That domain read is this layer's dependency alone — the CRD layer
    stays CRD-only — so a custom profile running route-shim without
    platform-objects gets a defined refusal, not an invented domain:
    a Route with no `spec.host` and no `IngressController default`
    to read is not admitted (the Admitted condition False), the
    reason naming the missing domain source (the same refusal shape
    as the no-selector one), and that path is unit-tested.
    Apply and Verify end in a live self-test probe (a throwaway
    Route over a serving pod; a client pod fetches the workload's
    response through the NodePort; everything cleaned up), and the
    integration suite proves the exposure path independently. The
    layer registers after openshift-api-crds; hermetic unit tests
    drive the reconcile, status, and Service logic.
  - [x] 4. **Monitoring layer.** A new builtin layer, `monitoring`,
    that makes the charts' OpenShift mode apply and scrape for real:
    the prometheus operator through a pinned OLM catalog (the
    Strimzi/CO pattern — digest-pinned operatorhub.io bundle, the
    bundle's `/manifests` committed, the monitoring.coreos.com/v1
    CRDs riding the CSV the way OLM installs them on a real cluster,
    a self-assembled file-based catalog served by the pinned opm
    image, CatalogSource + OperatorGroup + Subscription with the
    bounded waits and the delivery gates), one kind-scale Prometheus
    instance in `openshift-monitoring` (where the charts land their
    ServiceMonitors), a proof exporter and a ServiceMonitor shaped
    like the charts' OpenShift mode, and a PrometheusRule shaped like
    theirs — both asserted live through the Prometheus HTTP API
    (queried through the apiserver's service proxy): the target
    scraped and `up`, the rule group loaded. The layer registers
    after olm; unit tests are hermetic; the integration suite runs
    the scrape proof on a real cluster. New pins (bundle, CSV image
    digests, catalog server, proof exporter's builder) land in a pins
    package the check-pins inventory reads.
  - [x] 5. **Pins inventory, docs, budget.** check-pins inventory
    entries or recorded exclusions for every new pinned input (the
    monitoring bundle and its images, the route-shim and monitoring
    builder images), the entry-set tests updated; the "where real
    OpenShift remains necessary" lines (root and Strimzi — their
    Route-API-absent claims were reworded to the CRD-applied/no-router
    truth when increment 2 landed; this increment reworks them for
    the shim's NodePort reachability, and adds the
    reencrypt-admitted-as-passthrough gap §13 records — no
    router-side termination, the client sees the backend's own
    certificate); docs/maintenance.md
    bump procedures; §5.2's create-cost budget re-measured with the
    new layers; the roadmap checkbox once every increment above has
    landed. Also carried here from the increment-3 verify round: the
    OLM layer's release-manifest fetch is one non-retried GET, and a
    GitHub CDN `618 jwt:expired` transient has failed whole create
    runs twice within a week (~28 s in, cluster deleted, rerun
    needed) — give that fetch a bounded retry on the route-shim
    fetch mode's pattern, as a line here or its own small
    increment.

    Delivered as designed, with the OLM retry folded in here (one
    gated unit, the increment text already carried it): six new
    inventory entries — the monitoring crane (the listing walk,
    `checkCraneAgainst`), the monitoring catalog server image and
    the Prometheus operand image (the quay.io same-tag rule; the
    operand's reference composed from the digest pin and the
    recorded tag), the monitoring bundle and CSV image digests (the
    Strimzi excluded shape: digest-only, re-derived by `make
    pin-monitoring-catalog`, bound to the committed manifests at
    assembly time in both directions), and the route-shim and
    monitoring builder images as per-pin exclusions (each layer's
    own constant, deliberately independent — same value today,
    bumpable alone — so one shared entry would blur which enforcing
    file and bump procedure each pin has); the report carries 22
    entries, 13 wired checks. The README fidelity lines reworked
    root and Strimzi to the NodePort reachability truth (the root
    Known-limitations entry names the shim's reachability and its
    three gaps — no router-side TLS termination with reencrypt
    admitted as passthrough, the published host a name no DNS
    resolves, no router admission or network policy between Route
    creation and exposure; the Strimzi sections name the watched
    scope and the same contract). docs/maintenance.md gained the
    monitoring-catalog procedure and the three-builder entry.
    §5.2 re-measured with all eight layers (§13 records the
    numbers). The OLM fetch retry: `fetchManifestWithRetry` on the
    route-shim fetch mode's pattern — a window bounds the whole
    sequence, attempts spaced, deadline-aware — widened by one
    recorded difference: the fetch mode retries dial failures only
    because there an HTTP answer is a verdict, while the observed
    create failures were *delivered* statuses (the GitHub CDN
    `618 jwt:expired`), so the retry set is dial failures plus 408,
    429, the 5xx class, and 618 — safe because the GET is idempotent
    and every 200 answer is digest-verified before use. `kube.FetchManifest`
    now returns a typed `StatusError` so the code is
    classifiable without parsing the message.

- [x] **README rework: general value, CO-neutral defaults.** Queued behind
  the OpenShift deployment-mode item above (which sits behind
  release binaries — the install one-liner needs published
  artifacts). The README today is framed by StackRox/CO
  (the intro's second sentence is their dependency list; the proofs
  lead). The rework:

  1. Open with a short, plain statement of why kind-ocp exists and
     the benefit it provides — N OCP-like clusters (OpenShift API
     surface, admission behavior, OLM, SCCs) on one Docker daemon in
     minutes, for any engineer or CI job whose work targets
     OpenShift: cheap, fast, disposable.
  2. StackRox and the Compliance Operator become examples — listed
     alongside Strimzi as recipes that prove the substrate — not the
     project's framing. Deep sections that document the proofs stay;
     the leading framing does not.
  3. Straight from that statement to running clusters, nothing in
     between: the install line, then `kind-ocp create`, then a
     real `kubectl --kubeconfig "$(kind-ocp kubeconfig
     kind-ocp-1)" get nodes` and one command that shows the OCP look
     and feel (e.g. `kubectl get clusterversion`) — actual output,
     not description. No inline commentary about prerequisites;
     they live in their dedicated usage section. The install line
     uses an `install.sh` served from the repository — the
     kustomize/starship pattern, not a platform-substituting
     one-liner (user request, 2026-12-01, replacing the earlier
     uname-substitution spec):

         curl -fsSL https://raw.githubusercontent.com/guzalv/kind-ocp/main/install.sh | bash

     `install.sh` (repo root, POSIX sh, no bashisms — it must run
     under `| sh` on both macOS and Linux): detects the platform
     with uname (Darwin/Linux, x86_64/arm64/aarch64, mapped to the
     four published artifacts), resolves the newest published
     release (follow the `releases/latest/download` redirect — no
     gh CLI, no API token), downloads the binary plus SHA256SUMS
     from the same base URL, verifies the artifact's checksum
     before installing, `chmod +x`, installs to a bin directory
     (default: `~/.local/bin`, created if missing; `--bin-dir` and
     `--version` flags override, so CI can pin), and prints a PATH
     hint when the target is not on PATH. It refuses unknown
     platforms instead of guessing, and never uses sudo. The
     script's contract is tested like the repo's other tooling
     (serve a fixture release tree locally, run the script against
     it: platform mapping, checksum refusal on a corrupted
     artifact, pinning, bin-dir override). Serving from `main`
     means the script is mutable — acceptable: the repository is
     the trust root for the binaries it fetches anyway; state that
     plainly in the README next to the line.
  4. The "Defaults and pins" table drops the proof- and
     example-specific rows (the CO catalog, the StackRox charts). A
     dropped row moves to the respective example's README only where
     it adds value there; otherwise it is simply gone.
  5. The performance table's last data rows name no operation ("2
     clusters, profile `minimal`", "3 clusters, profile `full`") and
     conflate cluster count with profile. Replace the count×profile
     spread with two measured anchors — a single-cluster `create`
     and a heavier case (6 clusters, profile `full`) — and let users
     interpolate; the cold/warm/re-run/delete/verify rows keep their
     operations.
  6. One scoped code change, not docs: de-CO the scc-admission
     default. `watchedNamespaces` defaults to
     `["openshift-compliance"]` — a namespace named after the
     Compliance Operator, baked into the general product's default,
     and the CO proof relies on that default instead of setting it
     (its code says a cluster that changed the default fails the
     proof). The layer ships a neutral default instead: a
     plainly-generic namespace the live probe still mutates, so
     full-profile `verify` keeps proving admission end to end
     out of the box — an empty default that skips the probe is not
     acceptable. The CO proof then sets its namespace explicitly in
     its own configuration. Everything that moves with it: the
     layer's default settings, the proof's config, the integration
     tests, the README pins-table row (scc-admission scope), and the
     consumer actions' documented defaults. The round records the
     neutral default's name and rationale in its design record.

  Increment checklist (one gated increment per pass; this roadmap item
  is checked off only when every increment below has landed). Design
  record: §12.

  - [x] 1. **De-CO the scc-admission default.** The layer's
    `defaultWatchedNamespace` becomes `scc-probe`: a plainly-generic
    namespace the live probe still mutates, so full-profile `verify`
    keeps proving admission end to end out of the box (an empty
    default that skips the probe is not acceptable), and no consumer's
    namespace in the product's default. The proof's side of the
    linkage becomes explicit: `internal/verify/compliance` exports its
    `OperatorNamespace`, and the proof's consumer (the tagged
    integration test) creates its clusters with
    `layers.scc-admission.watchedNamespaces` pointing there — exported
    so the linkage cannot drift — while the proof's own comment stops
    claiming the layer watches its namespace "by default". The unit
    tests follow the new default; the scc-admission integration test
    asserts the new default's scope; the README pins row and config
    example show it. PLAN §1's now-false "StackRox Central/Sensor and
    the Compliance Operator deploy and work on every cluster" sentence
    is fixed, and §12 records the name, rationale, and the upgrade
    note for clusters created under the old default.
  - [x] 2. **The README rework proper** (points 1–5 above): the
    general-value intro, StackRox/CO reframed as examples alongside
    Strimzi, the quickstart (statement → install one-liner at the
    v0.2.0 release URL → `create` → real `kubectl get nodes` and
    `kubectl get clusterversion` output), the pins table dropping the
    proof/example-specific rows, and the performance table's two
    measured anchors (single-cluster and 6-cluster full-profile
    creates, measured fresh on the development machine) replacing the
    count×profile rows.

  Delivered. Design record: §12 (one addition to the scoped code
  change of point 6: the CLI root command's own description carried
  the old StackRox/CO framing and was reframed with the intro —
  flagged for review). The round ran ahead of the OpenShift
  deployment-mode item it nominally queues behind (parallel
  checkouts, user-directed); its actual dependency, release
  binaries, had landed.

- [x] **Service-serving-cert layer (reuse the real service-ca-operator).** Unblocked
  by the deployment-mode work above. The StackRox example's
  `env.openshift: false` pin (examples/stackrox/helm.go) stays until
  the platform mints service-serving certificates: with
  `monitoring.openshift.enabled`, the chart's central and
  scanner-v4 pods mount `*-ocp-tls`/`monitoring-tls` secrets that
  only the platform's service-ca creates from
  `service.beta.openshift.io/serving-cert-secret-name` Service
  annotations, and its ServiceMonitors assume the
  `serving-certs-ca-bundle` ConfigMap CA-bundle injection (proven
  live, 2026-12-03: everything else openshift-mode touches — SCC
  admission, route-shim exposure, ServiceMonitor/PrometheusRule
  creation — worked on a kind-ocp cluster; the missing signer was
  the sole mode-specific blocker). Design stance, settled with the
  user 2026-12-03: reuse the real operand, not a reimplementation.
  The origin service-ca-operator image is public on quay.io,
  digest-pinnable (single-arch — linux/amd64; §14 covers what that
  means on an arm64 host), and its serving-cert signer plus
  ConfigMap CA-bundle injector are exactly the two mechanisms the
  charts consume. It is a CVO-managed core component with no OLM
  bundle, so the reuse path is the platform-objects layer's pattern
  (render the operator's own manifests from a pinned upstream
  commit, digest-pinned image), not the monitoring layer's OLM
  path. A minimal signer of our own is the documented fallback
  only if the real operator refuses to run CVO-less.

  Delivered — all three increments below landed through their gates;
  the design record is §14, whose increment-3 record covers the pin
  flip (the example now runs both charts in OpenShift mode) and the
  end-to-end rerun.

  Increment checklist (one gated increment per pass; this roadmap item
  is checked off only when every increment below has landed). Design
  record: §14.

  - [x] 1. **The real operator runs CVO-less.** Render the
    service-ca-operator's Deployment/RBAC from the pinned upstream
    commit, deploy with the digest-pinned
    `quay.io/openshift/origin-service-ca-operator` image, pre-create
    whatever status objects it requires (the `config.openshift.io`
    ClusterOperator CRD is already among the 19), and prove the
    annotation contract live: an annotated Service yields its named
    secret with a cert chaining to the CA, and an annotated
    ConfigMap gets the `service-ca.crt` bundle injected. Record
    everything the operator required beyond its own manifests. If
    it cannot run without the CVO after genuine effort, stop and
    record the fallback decision (a minimal signer with the same
    annotation contract) as a separate pass.
  - [x] 2. **The layer.** Behind the probe's verdict: the
    rendered-manifests layer wiring the pinned operator, or the
    recorded fallback. Verify proves the annotation contract and
    the CA bundle. Scope note: the StackRox charts' ServiceMonitor
    TLS scrape path (`caFile`, `metrics-client-certs`) also assumes
    real cluster-monitoring client certs — this increment proves
    what works and records what remains unproven, rather than
    silently claiming parity. Carried into this increment, recorded
    here so planning from this checklist alone cannot drop them:
    move the servicecas CRD into the openshift-api-crds layer's
    CRDSources per the Route-CRD precedent, updating every
    "19 CRDs" reference (the in-probe apply was increment 1's
    no-layer scope, §14); the check-pins inventory and
    README/maintenance entries for the new pins, deferred from
    increment 1 per the scope brief; decide whether the scc-admission
    layer watching openshift-service-ca becomes the layer's default
    or stays the consumer's setting (the operand needs SCC UID
    injection — §14's open fidelity question); and revisit the
    recorded fidelity limits the layer can lift — the synthetic
    FeatureGate/ClusterVersion status, the excluded 0000_90
    monitoring manifests, and CA rotation (untested). Landed as
    §14's increment-2 record: the service-ca layer (the probe's
    machinery moved into it, the proof package superseded), the
    scc-admission default extended to the operand namespace, the
    CRD-table move, the check-pins wiring, and the fidelity limits
    re-recorded with their reasons.
  - [x] 3. **Flip the example's pin.** With the layer proven,
    change `env.openshift: false` to true in
    examples/stackrox/helm.go, keeping or dropping
    `monitoring.openshift.enabled` per what the layer actually
    proved, and re-run the StackRox install end to end on a
    kind-ocp cluster (the 2026-12-03 experiment's method: temp
    script copy, `--set env.openshift=true` and `--latest` — the
    script's pinned image tag is stale on Quay, user direction
    2026-12-04; central rollout complete is the bar). The example's shrunken resource requests
    stand — chart defaults (~20.5 Gi of requests) not fitting a
    7.65 GiB daemon is a chart property, not a substrate gap.
    Landed as §14's increment-3 record: the flip (both charts,
    `monitoring.openshift.enabled` kept true — the layer proves
    exactly the annotation contract the mode's pods consume), the
    end-to-end rerun with central rolled out and the sensor
    cluster HEALTHY, and the ServiceMonitor TLS scrape recorded
    as unsupported (the platform client certs are absent and the
    substrate's Prometheus refuses the file-referencing monitors
    at selection — the operator's own skip line, not a weakened
    check).

- [x] **Machine Config Operator layer (reuse the real MCO).** What
  the consumer needs is the machineconfiguration.openshift.io/v1
  API plus real MachineConfigPool objects: StackRox Sensor's
  compliance node-role discovery (ROX-34167 — gated on the Sensor
  by `ROX_COMPLIANCE_CUSTOM_NODE_ROLES`, default off; the merged
  discovery skips pools with status.machineCount==0, and the MCO
  counts a node only toward its primary pool) lists
  MachineConfigPools and maps pool-selector role keys to scan
  roles, and custom-pool add/role-key-change/remove drives role
  changes (proven on real OCP 2026-10-13 and on this substrate
  2026-12-09; Sensor consumes only the pool objects, not node
  annotations or daemon state). The real
  operator image is public and digest-pinnable:
  `quay.io/openshift/origin-machine-config-operator` (5.2/5.2.0
  tags — the same release-5.2 era as the service-ca pin). Design
  stance, settled with the user 2026-12-06: reuse the real thing
  through the service-ca round's platform-objects
  rendered-manifests pattern. Hazards for scoping, none of them
  disqualifying: (1) the machine-config-daemon manages RHCOS
  nodes (ignition, hostPath `/boot`, systemd) and cannot apply
  configs to kind's Ubuntu-container nodes — the round decides
  exclude vs deploy-and-degrade, with the Sensor contract above
  as the bar; (2) machineconfiguration.openshift.io CRD sourcing —
  increment 1 corrected the scoping assumption (that they ship in
  the MCO's own manifests and must render from the MCO repo
  commit): all thirteen live in the repo's pinned openshift/api
  module, the MCO's own install/ manifests ship none, and the
  probe applies them itself until increment 2 moves them into the
  openshift-api-crds CRDSources table; (3)
  machine-config-controller normally reconciles off a
  ControllerConfig created by cluster bootstrap — what it does
  without one must be probed live; (4) the scc-admission layer
  must admit the MCO's privileged components; (5) the worker pool
  selects `node-role.kubernetes.io/worker=""`, which kind workers
  lack — the node-labels layer may need a worker extension.

  Increment checklist (one gated increment per pass; this roadmap
  item is checked off only when every increment below has landed).

  - [x] 1. **The real operator runs CVO-less.** Render the MCO's
    manifests from the pinned upstream commit, deploy with the
    digest-pinned image, resolve the daemon question with live
    evidence (deploy the full operand set and record what
    degrades, or exclude the daemon and record why), probe the
    ControllerConfig dependency, and prove: the CRDs are served,
    master/worker MachineConfigPools exist and are managed, and a
    custom MCP targeting a labeled node appears and disappears as
    the pool is added and removed. Record everything the operator
    required beyond its own manifests. If it cannot run without
    the CVO after genuine effort, stop and record the fallback
    decision as a separate pass. — Landed as §15's increment-1
    record: the probe in internal/verify/mco (rendered install/
    manifests, thirteen openshift/api CRDs, ten beyond-manifests
    preconditions each with live evidence), the daemon verdict
    deploy-and-degrade (the re-exec permission failure recorded,
    never a refusal), the ControllerConfig rendered by the operator
    itself, and the pool contract proven live (783.6 s,
    TestMCOCVOLessProof). The node-labels worker extension is not
    needed — the worker pool is managed at zero matching nodes.
  - [x] 2. **The layer.** The rendered-manifests layer wiring the
    pinned operator, behind the same probe pattern as the
    service-ca layer. Verify proves the CRDs, the managed pools,
    and the custom-pool lifecycle. Carried into this increment so
    planning from this checklist alone cannot drop them: the
    check-pins inventory and README/maintenance entries for the
    new pins, including the security round's brancz kube-rbac-proxy
    pin (a second registry, whose executable must be re-scanned on
    every repin per the §14 procedure); every "20 CRDs" reference
    updated if CRD counts change; the asset validator's image
    coverage extended to the fields it advertises (every Deployment
    container and init container, and the os-image ConfigMap's
    image fields, in the decode pass the layer already uses for
    apply); the layer's reusable Verify creates its own probe-owned
    custom pool — a unique name with UID-preconditioned cleanup,
    never a fixed-name pool a user may already own — and, if it
    claims pinned-controller provenance, compares the rendered
    configs' generated-by-controller-version annotation against
    OperatorCommit rather than checking it is merely nonempty; the
    cluster-admin binding and the daemon's privileged, writable
    node-root mount documented as deliberate upstream grants, with
    the managed namespaces held admin-only and the arm64 re-exec
    failure recorded as a fidelity limit, not containment; the
    node-labels worker extension if increment 1 needed it (it did
    not — the worker pool is managed at zero matching nodes); and
    the fidelity limits recorded with their reasons (daemon state,
    node annotations, rendered MachineConfig content). — Landed as
    §15's increment-2 record: the thirteen CRD prerequisites in
    CRDSources (20 → 33, every entry byte-identical to the proof's
    committed copies), the machine-config layer
    (internal/layers/machineconfig, registered after service-ca)
    with the proof's machinery moved into it and the proof package
    deleted, the pull-secret create-only (the security round's P2),
    Verify's probe-owned custom pool with UID-preconditioned
    cleanup and both sidecar images compared against the pin, the
    extended asset validator, the check-pins entry with both
    registries wired, and the README/maintenance rows.

  - [x] 3a. **Opt-in worker nodes.** The re-scoped round
    (2026-12-07) corrected three stale assumptions against the
    shipped Sensor code: the node-role discovery feature ships on
    stackrox master only (PR #24020, merged 2026-11-25 — no GA
    chart carries it); its gate is ROX_COMPLIANCE_CUSTOM_NODE_ROLES,
    DEFAULT OFF (the roadmap's "default-on" came from a draft flag
    that did not ship); and the merged discovery SKIPS pools with
    status.machineCount==0, so "Sensor includes empty pools" is
    dead. On this substrate the MCO counts a node only toward its
    primary pool (master defers over worker and custom), so a
    single-control-plane-node cluster yields {master} only — the
    worker and custom roles need a real non-master node. User
    decisions: (a) an opt-in worker node, per-cluster, default 0;
    (b) the increment-3 proof runs a digest-pinned 5.1 master-build
    Sensor plus the flag via a proof-owned --sensor-values
    override; (c) a note to remove the custom pin once a released
    chart carries the feature. The increment: a per-cluster worker
    count (default 0) on kindocp's public config surface, where
    the default creates a cluster byte-identical to today's shape
    (regression-tested); the provider creates real kind
    worker-role nodes on the same pinned node image; nodes without
    a control-plane/master role get node-role.kubernetes.io/worker
    (a node-labels layer extension, conditional on worker nodes
    existing — hazard 5; kind gives worker nodes no role label);
    and a probe-first gate: on a fresh full-profile cluster with
    workers=1 the worker MCP reports status.machineCount=1
    (managed, rendered config, pinned provenance). If the MCO never
    counts it: STOP and record — never force it. Hermetic tests for
    the new refusal paths; the existing layer Verify still passes
    on a worker-bearing cluster (the extra daemon pod in the
    ownership proof). — Landed as §15's increment-3a record: the
    `workers` knob (default 0, the default shape byte-identical,
    reuse refusal on a mismatch), kind worker nodes on the pinned
    image with the control-plane-taint patch, the node-labels
    worker extension, the ImagePuller pre-pull, the daemon-pod
    re-synchronization, the monitoring control-plane pin, and the
    readiness node-count gate — six review rounds (the sixth moved
    the re-synchronization's controller-Deployment stage gate to
    immediately before its deletes, closing a reproduced
    mid-observation stage-transition gap), the live gates
    re-proven on the merged tree, and the security round clean
    (2026-12-08).
  - [x] 3b. **The consumer proof.** Two clusters through the
    example: Central on 1 (default shape), Sensor on 2 with
    workers=1; the Sensor cluster's scc-admission watches
    openshift-compliance. The example runs in OpenShift mode with a
    proof-owned values override covering BOTH charts' images pinned
    to one public master-build family (a 5.1 sensor on the 5.0.0
    Central is unsupported; the chart's own compatibility template
    checks it) AND ROX_COMPLIANCE_CUSTOM_NODE_ROLES=true via
    customize.sensor.envVars. Central rollout complete; the Sensor
    cluster HEALTHY; the sensor pod runs the pinned digest with the
    flag in its env. The Compliance Operator is installed via
    internal/verify/compliance (never the example): operator
    Running, ProfileBundles valid, compliance integration active. A
    scan config is created via Central's live API (no explicit
    roles, unique profile, valid scanSchedule — a config without a
    valid schedule silently crash-loops the sensor's Central
    connection): the sensor-written stackrox-labeled ScanSetting
    (openshift-compliance, Sensor cluster) reports exactly
    {master, worker} within a bounded wait. Then the custom-pool
    lifecycle on the dual-labeled worker node, in a probe-owned
    pool (unique name, worker-inheriting MC selector per the MCO
    admission policy, UID-preconditioned cleanup): add → the roles
    gain the custom role; role-key change (+ node relabel) → the
    old role gone, the new one present; remove → reverted. The
    expected role set is the union over pools with machineCount ≥ 1
    of nodeSelector role keys ∪ MC-selector role values (a
    worker-inheriting custom pool re-contributes "worker" while
    the worker pool is empty). Nothing may be weakened to force a
    pass: no synthetic Node objects, no hand-written pool status,
    no personal-branch builds, no disabled checks. Fidelity limits
    recorded in §15: the daemon crash-loop keeps pools
    Updating/updated=0 (machineCount unaffected); the pin's nature,
    expiry, and the removal note (c); the feature absent from the
    pinned chart. Records: the §7 item-3 text corrected on landing
    (default-off flag, empty pools skipped, primary-pool counting);
    the §15 increment-3 record with live evidence; check-pins and
    README/maintenance rows; the tagged checkpoint. Non-goals: no
    example default changes (chart pin 500.0.0, compliance-off, no
    CO in the example); no chart bump to unreleased versions; no
    StackRox code changes (consume master as-is); no worker nodes
    by default for other consumers; no scan-results assertions
    (role discovery is the bar); no name-only-rename assertion
    (roles derive from selector keys, not pool names). — Landed as
    §15's increment-3 record: the example's two opt-in flags
    (--sensor-workers, --compliance; defaults unchanged, the default
    run's clusters byte-identical), the proof package
    internal/verify/stackrox (the pinned master-build family, the
    values overrides, the Central API client, the custom-pool
    lifecycle with the live-pool oracle), the 500.0.0 chart repin
    (the upstream same-tag re-publish of 2026-12-08, recorded from
    the index per the documented procedure), the check-pins and
    README/maintenance rows, and the live gate
    TestStackRoxSensorRoleDiscovery PASS in 753.52 s (2026-12-09,
    Docker idle before and after, the cleanup deleting both
    clusters).

- [x] **`list` JSON output.** The `list` command renders a table
  only, so consumers that need the cluster inventory as data
  assemble it themselves. The first real consumer did exactly
  that (stackrox/stackrox#23841, `.github/actions/
  create-kind-ocp-clusters`): it loops the deterministic
  `<prefix>-<i>` names with one `kubeconfig` invocation per
  cluster and derives each context as `kind-<name>` — a guess at
  kind's context-naming convention that kind-ocp itself knows
  authoritatively (`list` already prints the real context). Add
  an `-o json` flag to `list` that emits the same records the
  table renders — name, context, state, record status
  (managed/unmanaged), profile, layers — plus each cluster's
  kubeconfig path. The default output stays the table. The field
  set is a consumer contract from the first release that carries
  it: pin it with tests, both the marshal (unit) and an
  integration assertion that the JSON parses and agrees with the
  table's cluster set. One semantics decision for po to settle
  against the consumer's actual use: the kubeconfig field carries
  the state copy's path, which can be absent (the `kubeconfig`
  command re-exports from the live cluster in that case) — the
  field must not promise an existing file, and the settled
  behavior gets documented on the flag's help text. Non-goals:
  no `verify` output flag (no consumer has asked), no changes
  under `.github/` (the actions' own JSON assembly simplifies in
  an authorized session once the flag ships — separate change).

  Delivered. `-o json` emits one object per cluster — the table's fields
  plus `kubeconfig`, the state copy's walk-verified path, identical to
  what the `kubeconfig` command prints when the copy exists and null
  when it does not; `list` never re-exports and never contacts the
  provisioner for it, and a copy that exists but does not verify fails
  the whole command closed, and so does a copy whose verified path is
  not valid UTF-8: the JSON encoder would replace such bytes and name
  a path the state checks never verified, so the refusal keeps every
  emitted path a verified one (the table and the `kubeconfig`
  command are unaffected; such a path arises when a trusted alias
  resolves into a name that is not valid UTF-8 — legal in Linux
  paths, pinned by a regression that skips on filesystems that
  refuse such names). The field set is pinned by a unit golden
  across the cluster classes (complete, pending, unmanaged, missing,
  absent kubeconfig, unmanaged-with-exported-kubeconfig) and by
  integration assertions that the JSON parses,
  agrees with the table's cluster set, emits exactly the seven
  fields, and carries the `kubeconfig` command's path; the default
  table is byte-identical (the action's
  first-column parse is the consumer it must not disturb). The settled
  kubeconfig semantics are documented on the flag's help text, pinned by
  test.

- [x] **Fully parallel create.** `create --count N` provisions
  cluster 1 alone first, then clusters 2..N concurrently, so every
  run costs about twice one cluster's time regardless of N — a
  serial price paid on the normal path to protect against an
  uncommon failure path. The two reasons the sequencing existed
  are both refuted by measurement: kind's `ensureNetwork` is
  concurrency-safe by design (an already-exists creation error is
  tolerated; upstream kind's own integration test runs ten
  concurrent `ensureNetwork` calls), and the Docker daemon
  deduplicates concurrent pulls of the same digest (measured
  2026-12-07: three concurrent pulls of the pinned node image all
  succeeded in 16 s wall against 11.4 s for one, one image in the
  store afterward, digest intact). Change: all N clusters run in
  one concurrent wave; the once-per-run prelude stays where it is
  (profile validation, state-root ensure, expected-count persist,
  host-limit raise — all before the fan-out). This deliberately
  retires the early-stop-on-cluster-1-failure contract recorded in
  the create design: every cluster starts, failures aggregate in
  plan order at the end, global preflight failures still stop the
  run before any cluster exists, and the keep-for-debugging
  contract and the CLI cleanup hint are unchanged. Tests: the
  early-stop test is replaced by a cluster-1 failure plus a
  second-cluster failure plus a successful sibling (the wave runs
  to completion and aggregates); `recordingLayer`'s unsynchronized
  append — a real race the wider wave would expose — is fixed, and
  layer order is asserted within each cluster only (cross-cluster
  order is now unordered); the rendezvous test requires all three
  clusters concurrently; `go test -race`; the integration gate
  runs on a cold daemon (no kind network, no node image) so the
  network-creation and pull-dedup paths the sequencing used to
  shield are exercised; cold and warm three-cluster timings are
  measured before and after, and the recorded §5 timings stay
  labeled historical until remeasured. One accepted pre-existing
  race, not fixed here: kind releases its chosen API port before
  `docker run` binds it, which already affects clusters 2..N today
  and slightly raises collision odds in a wider wave — do not
  switch to daemon-assigned ports (kind documents those can change
  on container restart). Small companion: the openshift-api-crds
  cold fetch gains a single-flight so a cold full-profile wave
  fetches each pinned source once (concurrent identical writes are
  already safe; only the redundant downloads go). Docs in the same
  change: the Create doc comment, the Provisioner interface
  comment, and reference.md's create semantics. Non-goals: no
  concurrency limiter (steady-state demand is unchanged — the wave
  already runs N−1), no pre-pull or network pre-creation steps
  (kind's own provisioning path handles both).

  Delivered. All N clusters start in one wave (three `Creating
  cluster` lines within 116 ms on the cold gate), failures
  aggregate in plan order, and the early-stop contract is retired
  as specified. The CRD cold fetch shares one flight — failures
  included, with waiters context-aware and a later call retrying
  fresh — pinned by a mutation-checked regression (three
  overlapping cold loads draw exactly one request). Measurements,
  three full-profile clusters: the recorded before is 239 s
  (eight-layer era, sequential-first); the wave's after is 3m22s
  cold and 3m9s warm (nine-layer era, daemon idle before each
  run, `docker network rm kind` + node-image removal for the cold
  one) — the warm gain is ~50 s against a heavier profile, and
  the §5 table's create rows stay labeled historical for their
  era. Gates: `go test -race` 40/40 packages, vet plain and
  integration-tagged, the cold-daemon and warm integration runs
  above, review and security approved.

  Delivered. All N clusters join one concurrent wave; the once-per-run
  prelude (cancellation check, profile resolution and validation,
  state-root ensure, expected-count persist, host-limit raise) still
  runs before the fan-out, and global preflight failures still stop
  the run before any cluster exists. The early-stop contract is
  retired exactly as specified: a failure in any cluster — cluster 1
  included — stops nothing, the wave runs to completion, and one
  aggregate error names every failing cluster in plan order with the
  successful clusters still reported (keep-for-debugging and the CLI
  cleanup hint unchanged). The early-stop test is replaced by a
  two-failures-plus-sibling test (cluster 1 fails at provisioning, a
  second cluster at its layer); the rendezvous now counts Applies
  inside Apply at once, requires all three, is pinned to fail a
  sequential wave, and the create test was renamed to match;
  recordingLayer's unsynchronized appends are mutex-guarded, as is
  the swapped-kubeconfig closure's call counts (its optional Apply
  hook carries the per-cluster order assertions over a test-local
  log); layer order is asserted within each cluster only;
  `go test -race ./...` is green across all 40 packages. The
  openshift-api-crds cold fetch runs under a single flight per cache
  directory (process-wide; the directory name embeds the pin) that
  shares the one attempt — a failed one included — with the
  overlapping callers, pinned by counting-transport tests: three
  concurrent cold loads issue exactly one request per source with
  exactly one caller fetching, and a cold wave whose fetch fails
  shares that one failed request while a later call retries it. Integration gate run cold —
  reset recorded: `docker network rm kind`; `docker image rm
  kindest/node@sha256:099e049362a1526b2db71494e1947aae99bd16290d7c895f2b7ea312e3cbfaed`,
  both verified absent before the run — and TestCreateCountThreeConcurrent
  passes (concurrent network-ensure, pull dedup, three concurrent
  webhook image builds); the count-1 acceptance passes unchanged.
  Timings, the create phase that test times, full profile, count 3,
  Docker Desktop 28.1.1 on darwin/arm64, 2026-12-08, before measured
  on pre-change code at this commit's parent: cold 6m15s → 3m9s, warm
  5m56s → 3m15s (a first warm run measured 3m33s) — the serial price
  this item existed to remove is gone; §5.2's recorded create timings
  are labeled historical until that block is re-measured as a set.
  Docs: the Create doc comment, the Provisioner interface comment,
  reference.md's create semantics, §3.5's wave description, §5.2's
  limiter sentence, and the CLI create help.

- [x] **scc-admission watched-namespaces and CO-proof serving-cert
  fixes.** Two queued corrections, one round because both touch the
  compliance stack's service-ca interplay. (1) scc-admission's
  `watchedNamespaces` override replaces the whole list, so a
  consumer adding its own namespace drops `openshift-service-ca`
  and the service-ca operand — which relies on the UID injection —
  never rolls out (observed on the StackRox-side consumer). Fix by
  resolving ONE effective list: the user's `watchedNamespaces`
  (default `[scc-probe]`, still fully replaceable) plus
  `openshift-service-ca` if and only if the applied composition
  includes the service-ca layer, the fact carried from
  profile/composition resolution through `layers.Env` — not a new
  user setting. Dedup, order-preserving; the one effective list
  feeds the namespace objects, the selector render, the
  registration drift check, and both probe loops. The SCC-only
  namespace-switch regression (test/integration/
  scc_admission_test.go, the exact-selector assertion) must keep
  passing: a profile without service-ca must not gain the extra
  namespace. Existing configs already carrying both names behave
  identically. (2) The compliance proof's `createServingCert`
  (internal/verify/compliance/objects.go) mints its own serving
  cert under the full profile, where the platform service-ca layer
  would mint the real one — the workaround masks the annotation
  path the proof exists to exercise. Make it conditional: skip the
  local mint when the composition includes service-ca, wait for
  the platform-minted secret, and validate that it chains to the
  cluster's service CA. Also fix the stale comment at
  internal/verify/compliance/compliance.go:56 that describes the
  pre-service-ca arrangement. Non-goals: no new user settings, no
  changes to the scc-admission default list.

  Delivered. (1) `layers.Env` carries the applied composition
  (`LayerNames`, populated from the create plan and the state record
  on the verify path); `decodeSettings` resolves the one effective
  list — the user's list validated as before and deduplicated in
  order (each name's first occurrence kept; a repeat would render
  two selector entries and run both probe loops twice for one
  namespace), then `serviceca.OperandNamespace` appended iff the
  composition contains `serviceca.Name` and the name is not already
  present (the empty-override refusal and DNS1123 validation run
  before the append, so the append never rescues an invalid
  override). The
  settings-level default is `[scc-probe]`; the full profile's
  effective list stays `[scc-probe, openshift-service-ca]`
  byte-identical, so full-profile behavior is unchanged (the
  service-ca operand still rolls out on the default configuration,
  proven by TestServiceCALayer). The service-ca layer's operand
  rollout error text no longer tells the operator to keep the
  namespace in `watchedNamespaces` — the append makes that advice
  impossible to need; it now names the actual remaining causes (the
  scc-admission layer missing or broken). (2) The proof decides the
  serving-cert path by reading the live signing bundle
  (`signing-cabundle` in `openshift-service-ca`): present → the
  platform path (no local mint, a bounded wait — its own
  `servingCert` budget, 15 min for the operator's cold first start
  plus the one restart addMetrics incurs — then a chain validation
  of the minted keypair against that bundle through one validator:
  `tls.X509KeyPair` parses the leaf and pairs it with `tls.key`, the
  serviceca package's own `ParseCerts` (exported for the purpose)
  parses the bundle, and `x509.Verify` with server-auth EKU at the
  current time must return a path to a CA in the bundle distinct
  from the leaf; no fallback to a local mint on timeout or wrong
  chain); absent → corroborated against the service-ca operand
  Deployment before the local mint is chosen: the operand and its
  bundle are separate objects, so a bundle absent while the
  Deployment exists is a broken or half-removed service-ca and
  fails the proof (a local mint there would complete the proof
  without the annotation path it exists to exercise), while absent
  with neither object → the local mint unchanged,
  secret-before-Subscription preserved; a failed read or a bundle
  without its data fails the
  proof rather than guessing. Detection is live, not an Options
  flag: both consumers change behavior with no new setting, and the
  bundle is needed for the validation anyway. Design record: the
  platform-path wait sits between the CSV resolution and the CSV's
  Succeeded — after the resolution so a Subscription that never
  resolves keeps the resolution wait's own diagnostic instead of a
  serving-cert timeout, and before Succeeded because the CSV cannot
  reach Succeeded while the operator restart-loops without the
  secret, so a signer that never answers fails in the secret wait's
  own message, naming the whole causal chain (operator never
  started vs signer never answered); the fake-apiserver test pins
  the placement by call-trace order and fails on either misplacement
  (verified by mutating both directions). One adjacent stale
  claim corrected in the same package doc: the proof's consumers are
  the tagged integration test and the StackRox proof ("one consumer"
  predated the StackRox consumer). Compat note: a pre-existing
  service-ca-free cluster created with default settings under an
  older binary carries the registration scoped to
  `[scc-probe, openshift-service-ca]`; verify under this binary
  resolves `[scc-probe]` and FAILs the scc-admission drift check
  naming the scope — the documented namespace-switch recovery
  (re-run create) converges it. Gates: `go test -race ./...` green
  (52 packages), vet plain and integration-tagged, golangci-lint
  clean; unit regressions pin the five decode shapes (default
  ±service-ca, override + append, override already carrying the name
  under/without service-ca, empty-override refusal under service-ca)
  plus the dedup shapes (non-adjacent repeats in the override with
  and without service-ca, an explicitly repeated operand name
  collapsing to one entry) and the platform path (no secret write in
  the call trace — the no-write assertion checks the secrets
  collection URL for POST and the named secret for PATCH, the shapes
  the wire actually records; the wait resolving on the signer's mint
  and sitting between the CSV resolution and the CSV Succeeded wait,
  pinned by call-trace order; the one-shot guard refusing a
  second run on the platform-minted secret; wrong-CA and
  signer-never-mints failures; the validator's refusal set; the
  half-applied bundle — ConfigMap without its data — and the missing
  bundle under a present operand Deployment both refused with no
  local mint);
  integration, Docker 28.1.1 on darwin/arm64, 2026-12-09:
  TestCreateWithSCCAdmissionLayer PASS (53.98 s — the SCC-only
  exact-selector regression with the pinned default updated to
  `[scc-probe]`, plus a new assertion that the service-ca-free
  composition gains no `openshift-service-ca` namespace),
  TestComplianceOperatorFitness PASS (253.52 s — the full-profile
  cluster's override now names only `openshift-compliance`, dropping
  the operand namespace: the consumer-bug regression, the operand
  rolling out anyway and the proof completing on the platform path,
  the secret chained to the live service CA, scan 54 PASS/13 FAIL),
  TestServiceCALayer PASS (210.85 s), TestStackRoxSensorRoleDiscovery
  PASS (478.26 s — the StackRox example's override keeps both names
  and stays valid via dedup; its compliance leg ran the platform
  path), TestCreateDefaultCountFullProfileAndVerify PASS (238.40 s).
  Review fixes (same item, review round 1): the effective list now
  deduplicates the user's input (the first delivery only avoided a
  second appended operand name), the bundle-absent path decision is
  corroborated against the operand Deployment, the validator is one
  function on the standard `tls.X509KeyPair`/`x509.Verify` APIs with
  the serviceca parser (the second PEM parser is gone), the wait
  moved between the CSV resolution and Succeeded, the no-write and
  placement assertions match the wire, and the QA probe for the
  half-applied bundle was adopted into the suite; the two affected
  integration tests re-run green after the fixes, 2026-12-09:
  TestCreateWithSCCAdmissionLayer PASS (51.06 s),
  TestComplianceOperatorFitness PASS (271.99 s — the platform path
  with the wait between resolution and Succeeded, the operator up
  and the secret minted 17 s after the install apply, scan 54
  PASS/13 FAIL).

  Review fixes (same item, review round 2): the bundle-absent
  corroboration now requires BOTH service-ca Deployments to be absent
  before the local mint — the layer applies the operator Deployment
  itself and the operator creates the operand, so an operator-only
  cluster is a partial install, not a fully removed service-ca (the
  operand-only refusal is unchanged; the operator-only refusal is
  new, and mutation-testing the operand-only shape against it fails
  the new regression exactly as the review described); a Deployment
  read that errors (not NotFound) still fails the proof with the
  "cannot decide" refusal, now a delivered regression. The CO proof's
  serving-cert validation no longer duplicates the layer's path
  policy: `ParseCerts` is private again and the serviceca package
  exports `VerifyKeypairChain` — `tls.X509KeyPair` pairs the key with
  the leaf, and the shared `verifyServingPath` (now taking the DNS
  name as an argument; empty is chain-only) runs the self-anchor
  refusal, the published-only pool, server-auth, and the
  distinct-root requirement. The layer's contract keeps its DNS and
  SAN checks; the proof's requirement stays chain-only (a leaf with
  other SANs validates through the entry point — pinned beside the
  layer's wrong-SAN refusal), and the wrong-CA proof regression is
  retained against the shared helper. The validator's direct unit
  tests moved to the serviceca package beside the entry point,
  gaining the expiry case the old comment claimed (the chain-only
  window is x509.Verify's CurrentTime); the proof-side tests cover it
  end-to-end (platform path green, wrong-CA refused). The verify
  node's three QA probes are adopted deliberately: the render-level
  dedup check (TestDedupRendersEachWatchedNamespaceOnce), the failed
  Deployment-read refusal (TestProveFailsWhenTheServiceCADeployment-
  ReadFails), and the real-cluster duplicated-override regression
  (TestCreateWithDuplicatedWatchedNamespaces); the servingCertWrites
  positive control is folded into the local-mint happy path (exactly
  one create POST), so no no-write assertion can pass vacuously.
  Gates after round 2 (this tree): `go test -race -count=1 ./...`
  green (43 ok packages), vet plain and integration-tagged,
  golangci-lint 0 issues; integration, Docker 28.1.1 on darwin/arm64,
  2026-12-09: TestCreateWithDuplicatedWatchedNamespaces PASS (39.54 s
  — the adopted regression), TestServiceCALayer PASS (286.82 s — the
  live annotation-contract probe through the shared path helper),
  TestComplianceOperatorFitness PASS (246.96 s — the platform path,
  its decision line observed in the log, "the platform's service ca
  will mint the operator's serving-cert secret"; scan 54 PASS/13
  FAIL, so the platform-minted keypair passed the shared validator).
  TestCreateWithSCCAdmissionLayer was not re-run this round: the
  scc-admission production code is unchanged (tests only), and it
  passed on 4f4df8a (66 s, verify node); same for
  TestStackRoxSensorRoleDiscovery and
  TestCreateDefaultCountFullProfileAndVerify, whose behavior no part
  of this round touches.

- [x] **openshift/api pin bump to the 5.x-era stable payload.** The
  CRD pin tracks the stable-4.22 era while both real-operator
  layers (service-ca, machine-config) pin release-5.2 — a fidelity
  gap, fidelity-only in effect (no consumer is blocked). Bump the
  go.mod `github.com/openshift/api` requirement to the payload the
  current stable 5.x channel serves and follow the recorded
  procedure exactly: `make generate` re-derives the pin file; when
  the bump moves to a commit that renamed manifest paths, update
  `CRDSources` in internal/layers/openshiftapicrds in the same
  edit; move `trackedStableChannel` in tools/check-pins/cincinnati.go
  to the 5.x stable minor; review the CRD manifest diffs like
  vendored content (the 20 consumed manifests, one —
  infrastructures.config.openshift.io — already differs from the
  4.22.24 payload); then `make test` and the integration suite.
  Non-goals: no layer or profile changes ride along; any schema
  change that alters a layer's behavior gets its own analysis in
  the record, not a silent acceptance.

  Delivered. The pin now tracks the payload the current stable 5.x
  channel serves, resolved live 2026-12-09: stable-5.0 is the only
  5.x stable channel serving payloads (stable-5.1 through -5.3
  carry none), its newest is 5.0.4
  (ocp-release@sha256:561d781f…), and the payload's
  image-references name openshift/api commit
  7a9ff1ebb38fe6f6ff2d244b81b4c428a7949dc0 — go.mod requires
  v0.0.0-20261109214721-7a9ff1ebb38f (up from the 4.22.24-era
  f94a02c852f1), `make generate` re-derived pin_gen.go (33
  digests, largest manifest 207340 bytes, up from 203680), and
  go.sum's only movement rides along: the two stale openshift/api
  versions (54a3998d — the service-ca-era pin — and f94a02c) plus
  a protobuf pre-release pair drop, the new pin's hashes add; the
  module's own k8s.io requirements (v0.36.2) sit below the repo's
  v0.37.2, so nothing else cascaded. The commit renamed 9 of the
  33 manifest paths — six manifests moved onto their -Default
  variant file (ingresses and networks in config, kubeletconfigs
  in machineconfiguration, ingresscontrollers, kubeapiservers, and
  openshiftapiservers in operator) and three off it
  (containerruntimeconfigs and machineconfigpools in
  machineconfiguration, machineconfigurations in operator) —
  CRDSources moved in the same edit, still 33 entries, and its
  variant-exception comment still holds at the new commit
  (internalreleaseimages and machineconfignodes ship only
  Hypershift and SelfManagedHA variants, verified in the module).
  trackedStableChannel is stable-5.0; cincinnati.go's
  present-tense comments no longer say stable-4.X (the inventory
  entry's "observed for 4.22.22's" stays — a dated observation,
  not a present-tense claim). The item's "20 consumed manifests"
  was stale: 33 since the MCO round.

  The diff review, vendored-content discipline: 17 of the 33
  consumed manifests changed bytes; the other 16 are
  byte-identical. Description-only: apiservers (the TLS-profile
  docs reworked for supported-groups lists and Mozilla guidelines
  5.7 → 5.8), scc (two typo fixes), and the same TLS-docs rework
  inside kubeletconfigs and ingresscontrollers. Additive schema no
  repo-written object touches: kubeapiservers (a status nodeUID per
  deployment entry), machineconfignodes (status
  irreconcilableChanges diff entries), machineconfigpools (spec
  and status osImageStream references — the operator renders the
  real pools, and the repo's two probe pools (the machine-config
  layer's lifecycle probe, the StackRox verify probe) set selectors
  only, leaving osImageStream unset; behavior-relevant, analysis
  below), machineconfigurations (spec
  irreconcilableValidationOverrides — the knob object is the
  operator's; behavior-relevant, analysis below),
  containerruntimeconfigs (three additional*Stores spec fields
  with CEL path rules — no layer writes the kind;
  behavior-relevant, analysis below), ingresses (maxItems 250 on
  componentRoutes — no layer writes the kind), and
  ingresscontrollers' status effectiveHAProxyVersion. Constraint
  changes that bind nothing this repo applies: authentications —
  everything under spec.oidcProviders (the kind carries no
  oidcConfig): the username and groups claim-mapping entries gain
  optional expression fields (uid's predates the bump, exclusivity
  rule included) and their claim-required CEL rules become
  claim/expression exclusivity (with a prefixPolicy rule and
  minLength 1 on the username mapping's new expression — claim's
  own minLength 1 predates the bump), claimValidationRules gains
  a CEL type with its own exclusivity rule, and userValidationRules,
  discoveryURL, and a discoveryURL-differs-from-issuerURL rule are
  added — no layer writes an Authentication object, and the OAuth
  singleton is a different kind, so it establishes nothing here;
  images gains CEL format and length validation on registrySources'
  allowed, blocked, and insecure registry entries (the Image singleton
  writes blockedRegistries and insecureRegistries as empty lists
  and leaves allowedRegistries unset — objects.yaml);
  infrastructures and controllerconfigs (the same platform schema
  inlined in both) replace the vsphere "vcenters at most 1
  post-install" rule with add/remove-exclusivity and
  required-once-set CEL rules, add a rule that every failureDomain
  has a matching vcenters entry, and gain additive status.aws
  cloudLoadBalancerConfig and ipFamily — the Infrastructure
  singleton's platformSpec.type, platformStatus.type, and cpuPartitioning "None" values verified
  still legal in the new schema, and the ControllerConfig is
  rendered by the operator, never the layer; ingresscontrollers
  re-expresses tuningOptions.maxConnections bounds as one CEL rule
  with the same semantics (0, -1, or 2000–2000000) and widens the
  haproxyVersion enum with "3.2" (the singleton sets replicas,
  domain, and tlsSecurityProfile only). Annotation-only:
  networks.config and openshiftapiservers (the Default-variant
  file's feature-set stamp, the rename's other half). Relocated
  content: routes' two spec.tls CEL rules swapped order — the same
  rules, and CEL evaluation is order-independent.

  Three of the additive fields do alter behavior — not of anything
  this repo renders, but of the shipped MCO — so per the item's
  own rule they get this analysis instead of silent acceptance:
  they are newly accepted, effective cluster-scoped
  configuration. At the old pin the API server could not persist
  any of them: no old CRD schema the layer consumed carries its
  field — each set lived only in the old module's featuregated
  overlays (AdditionalStorageConfig, IrreconcilableMachineConfig,
  OSStreams), which CRDSources never referenced — and structural
  pruning drops unknown spec fields on write (the old
  machineconfigurations CRD's preserve-unknown-fields covers only
  its pre-existing observedConfig and unsupportedConfigOverrides;
  the old machineconfigpools CRD carries none at all). The new
  CRDs admit all three. The first two ride gates that were enabled
  before the bump and stay enabled — AdditionalStorageConfig and
  IrreconcilableMachineConfig in the payload's FeatureGate entry,
  a set this diff does not touch. What the pinned release-5.2 MCO
  then does with them, verified in its source: a written
  ContainerRuntimeConfig's
  additionalImageStores/additionalLayerStores render into CRI-O
  storage options and its additionalArtifactStores into an
  /etc/crio/crio.conf.d drop-in (container-runtime-config
  helpers.go, behind additionalStorageConfigEnabled) — node host
  storage and CRI-O configuration. A written MachineConfiguration
  knob's storage validation overrides
  (irreconcilableValidationOverrides.storage) stop the render
  controller rejecting MachineConfig storage-section changes
  existing nodes cannot apply (Disks, FileSystems, Raid:
  common/reconcile.go skips the per-section rejection) — only
  newly provisioned nodes receive the changed sections, and
  existing nodes report the observed difference in
  MachineConfigNode status. The render path consults the knob on
  each render behind IrreconcilableMachineConfig; the operator
  itself creates the empty cluster knob object (managementState
  Managed, overrides unset), and the machineconfiguration-guards
  admission policy constrains only the object's name.

  The third, a MachineConfigPool's spec.osImageStream, meets an MCO
  whose handling of it splits by gate, and the split is the
  analysis. OSStreams is disabled in the FeatureGate entry
  (unchanged by this diff), and behind that state the stream
  machinery is inert: the render controller's stream lookup
  returns nothing (render_controller.go:668–671), the operator
  takes the OS image URLs from the machine-config-osimageurl
  ConfigMap instead (operator sync.go, syncRenderConfig), and the
  pool osImageStream reference admission policies deploy only
  when the gate is on (operator sync.go:1516–1527) — with it off,
  nothing resolves or validates the referenced stream name. Two
  reads of the field carry no gate check at all: each worker-pool
  update compares spec.osImageStream.name and requeues the custom
  pools that inherit it (render_controller.go:238–243 —
  bookkeeping, inert while the field is unset everywhere), and
  the render itself rejects a pool that carries
  spec.osImageStream.name while a source MachineConfig supplies a
  nondefault osImageURL — "cannot override MachineConfig
  osImageURL and set MachineConfigPool spec.osImageStream.name
  simultaneously" (render_controller.go:844–861) — the failure
  marks the pool RenderDegraded ("Failed to render configuration
  for pool", render_controller.go:582–589) until one of the two
  is unset. Default installs are unchanged here as well: the
  MCO's own master and worker pools set selectors only, its pool
  sync enforces metadata and leaves spec to the writer, the
  repo's two probe pools set selectors only, and nothing on this
  substrate takes the conflict's precondition — the os-image
  ConfigMap's image fields are emptied (render.go), so the base
  image is empty, and the operator's generated MachineConfigs are
  skipped by the merge loop that reads a user-supplied
  osImageURL (common/helpers.go, MergeMachineConfigs); tripping
  it takes a principal writing both a custom MachineConfig with
  spec.osImageURL and the pool field. The pool-write boundary is
  the pre-existing one — the diff changes no RBAC (the
  machine-config layer's rendered operator role reads pools
  get/list/watch; the MCO's controller-side grants ship with the
  operator, untouched by this diff) — so a principal who already
  holds pool write can now persist spec.osImageStream where the
  old schema pruned it, and with the gate off the persisted name
  is neither resolved nor admitted, leaving the render conflict
  as the effective new behavior. Leave spec.osImageStream unset
  on this profile (nothing sets it), and before repinning an
  existing cluster, review pool manifests for the field
  alongside the delegations below.

  Default installs are unchanged across all three: nothing this
  repo renders sets any of the fields, no ContainerRuntimeConfig
  exists unless a principal writes one, and the diff grants no
  new RBAC — the machine-config layer's rendered RBAC is the
  MCO's own (get/list/watch on containerruntimeconfigs). The
  exposure boundary is existing write access to the three
  cluster-scoped kinds: cluster-admin or a custom delegation can
  now steer host storage, CRI-O configuration,
  storage-reconciliation relaxation, and the pool render
  conflict where the old schema silently discarded the fields.
  Before repinning an existing cluster (the rollout note below),
  review any custom write delegations on the three kinds — data
  the old schema pruned does not reappear on reconcile (pruning
  happened at write time; the stored objects never carried it),
  but newly submitted or reapplied configuration now persists
  where the old schema discarded it.

  One comment corrected, no code: the MCO layer's
  osimagestreams-exclusion rationale said the pinned openshift/api
  predates the kind's v1 promotion — the new pin serves
  machineconfiguration/v1 osimagestreams, so the comment now
  records the standing reason (the operator's OSStreams-gated
  informers, kept disabled in the FeatureGate entry; a CRD a
  gated-off informer never reads is install cost, not a
  prerequisite).

  Gates (2026-12-09): build exit 0; `go vet` clean plain and
  integration-tagged; golangci-lint 0 issues; gofmt clean;
  `git diff --check` clean; `go test -count=1 ./...` — 43 packages,
  zero failures, TestModulePin and TestCRDSourcesAgainstModule
  included; `make check-pins` exit 0 with the openshift/api entry
  current, naming stable-5.0 (the checker re-resolved the live
  chain: the channel's newest 5.0.4 ships commit 7a9ff1eb, the
  pin); `make integration` on a real daemon (Docker Desktop
  28.1.1, aarch64, kind node v1.36.4) — the acceptance verifier's
  independent re-run is the gate's proof: 20 of 20 tests PASS,
  exit 0, 2937 s, the daemon idle before and after — the CO proof
  (TestComplianceOperatorFitness), both machine-config tests,
  service-ca, platform-objects, the openshift-api-crds tests, the
  full-profile count tests, and TestStackRoxSensorRoleDiscovery:
  both full-profile clusters built on the 5.0-era CRDs, the
  release-5.2 service-ca and machine-config operators reconciled
  against them, Central deployed, the Sensor HEALTHY, and the
  compliance node-role discovery lifecycle converged. Dev's own
  earlier run had 19 of 20 with the same StackRox test's helm wait
  for Central expired at the 15 m budget while the machine
  concurrently ran another checkout's identical test (a parallel
  round's verification; two Central deployments on one daemon),
  then PASSED in 473 s re-run alone — contention, superseded by
  the verifier's clean full run. The security-review record fix
  (the behavior analysis above) is docs-only — PLAN.md is not a
  compiled input, so the integration evidence carries over — and
  the fast gates re-ran clean on that tree: build, vet, lint,
  gofmt, `git diff --check`, the unit suite (43 packages), and
  `make check-pins`. The three-field extension that completes
  the analysis (the machineconfigpools spec.osImageStream
  paragraph, citations verified against the pinned release-5.2
  MCO source and the old and new consumed CRDs) is docs-only the
  same way, and the fast gates re-ran clean on the final tree.

  Residual gap, narrower but present: the CRDs are 5.0-era while
  both real-operator layers pin release-5.2 — the bump moves the
  schemas toward the operators' release, not away from it (the 5.2
  operators already ran against 4.22-era CRDs). Rollout: the CRD
  pin is not part of the reuse contract (records carry node image
  and profile), so a create re-run reconciles existing clusters
  onto the new schemas through the layer's server-side apply —
  expected convergence, the same machinery the second-create and
  layer-retry integration tests exercise; no pre-existing-cluster
  transition was run for this record, every integration cluster is
  fresh.

- [x] **Test hygiene: create-failure orphans, the monitoring poll,
  and daemon checks before heavy gates.** Three evidence-backed
  fixes, one round, all test-side. (1) The integration tests
  register their cluster cleanup after `client.Create` succeeds, so
  a failed Create leaks the clusters: live impact 2026-12-09, when
  four orphans from a pin-death run held ~6-7 GiB of the 7.65 GiB
  daemon and the next suite's peak-memory tests failed on
  starvation. Fix the registration so cleanup runs regardless of
  Create's outcome, with the lifecycle tests' deliberate
  state-root and prefix switching respected. The proof is a test
  whose Create fails (a failing layer) asserting afterward that no
  container, state directory, or listed cluster remains. (2) The
  monitoring proof's `assertRuleGroupLoaded` does a single read
  with `t.Fatalf` inside a bounded poll (monitoring_test.go:797
  region): one transient proxy-read error kills the test instead
  of retrying inside the bound. Move the failure to the deadline
  (bounded retry; the error is carried into the poll, not out of
  it). (3) The 2026-12-10 suite ran with 64.34 GB of reclaimable
  Docker artifacts and a 1-second image build stretched to 10m04s
  — every late failure that day traces to that thrashing. Give the
  heavyweight integration tests a cheap preflight that fails fast
  with a named remedy when leftover kind-ocp-prefixed containers
  exist or the Docker disk is effectively full (the exact shape —
  helper, make target, or suite-wide once — is po's to settle
  against the code). Non-goals: no product-code changes, no CI
  workflow edits.

  Delivered. (1) The five after-Create registrations moved before the
  Create they guard — serviceca ×1, machineconfig ×2, lifecycle's two
  clientB sites — preserving per-client identity and the deliberate
  rootA/rootB ordering. (2) `assertRuleGroupLoaded` polls under
  `wait.PollUntilContextTimeout`: the bound is a deadline context the
  ProxyGet read itself runs under (a stalled read is cancelled at the
  bound) that also interrupts the 5 s cadence sleep, and the
  PastDeadline guards reject an answer that raced the deadline while
  keeping the last read's diagnostics — the last read error, or the
  loaded groups when a read parsed. Signature, the caller bounds
  (2 m for the rhacs.telemeter read, 30 s for the monitoring-proof
  one), the 5 s cadence, and the first-success return are
  unchanged. Four unit tests against a fake service-proxy API server
  pin transient-failure-then-success (success after one full 5 s
  tick), a never-answering proxy ended at its bound, both deadline
  diagnostics, and the stalled-read handler's backup release — a
  regression that stops bounding the read fails the assertion
  instead of holding the suite open. (3) `requireCleanDaemon`
  (test/integration/preflight_test.go): once per test binary
  (sync.Once; a cached failure refails later callers), called after
  requireDocker by all 22 cluster-creating call sites. The orphan
  check is decisive alone — the store query runs only on a clean
  container list. Every preflight docker CLI call runs under the
  shared 30 s bound, in two shapes: the orphan `docker ps` and the
  store `docker system df` capture stdout, so a pipe the killed
  CLI left in a descendant would hold Output at EOF past the
  bound — the 500 ms pipe grace (exec's WaitDelay) closes it —
  while requireDocker's `docker info` runs with Run's uncaptured
  pipes — no descendant can hold the call — under the bound
  alone. A wedged query fails closed either way; the gate never
  prunes or deletes. Orphans:
  any stopped-or-running container under `kind-ocp-` or `kindocp-it-`
  (randomPrefix shares the family constant), reported by name with
  owner-verified cleanup guidance — never a paste-ready command and
  never a prefix inference: a family match does not prove the
  creating run's prefix (`kind-ocp-dev-1-control-plane` matches the
  default family while a kind-ocp-dev-prefixed run leaves exactly
  that name), and unpinned, the delete resolves its prefix from
  `KIND_OCP_PREFIX`, a config file, then the default — so a
  wrong-shell run selects another live prefix and clears that
  prefix's clusters and state instead — while the default state
  root, keyed by prefix and not by Docker context, means a
  wrongly aimed delete clears this prefix's records for a different
  daemon. The guidance requires the creating run's Docker context,
  an explicit, verified `--prefix` and `--state-root` (its
  `<prefix>/clusters/` names the run's clusters), confirmation that
  the whole prefix-wide scope is disposable, and offers a dedicated
  daemon when ownership or scope is unverifiable. Headroom: the
  `docker system df` reclaimable sum against 16 GiB — kept; the
  2026-12-10 clean store measured ~13 GB against it. The remedy
  must not destroy what the suite does not own, so it never leads
  with the daemon-wide prune: `docker system df -v` names each
  reclaimable artifact for the recorded 64.34 GB thrashing day's
  shape, and the operator removes per artifact (`docker container
  rm`, `docker image rm`, `docker volume rm <name>` for
  named-volume bulk) only what they own and confirm disposable —
  a bare `docker volume prune` releases only anonymous volumes,
  and no unconditional named-volume prune is recommended on a
  shared daemon. Build cache has no per-artifact removal:
  `docker builder prune` drops cache across the whole builder,
  other workloads' included, so it belongs only on a dedicated
  disposable builder. When ownership cannot be confirmed the
  guidance is a
  dedicated daemon; `docker system prune -a` removes all stopped
  containers on the daemon, other workloads' included, so it
  belongs only on a dedicated disposable daemon. Unit tests with a PATH-shim
  `docker` pin the short-circuit (df never consulted once an orphan
  is listed), the kill at the bound through the fd-inheriting wedge
  (a 60 s child holds the killed CLI's stdout pipe; the grace, not
  the child, ends the read, and the probe kills its own orphan),
  the wedged store query failing closed the same way, the failed
  verdict issuing exactly the orphan listing — `ps -a --format
  {{.Names}}` and nothing else — the orphan remedy's safe shape (a
  PATH-shim regression on the ambiguous default-family name
  `kind-ocp-dev-1-control-plane`: the unscoped paste-ready delete
  and any `--config ''` rejected, inferred prefixes rejected — the
  family match must be labeled as no proof of the run's prefix and
  the unpinned `KIND_OCP_PREFIX`/config/default resolution named —
  the creating run's Docker context plus an explicit, verified
  `--prefix` and `--state-root` required, the prefix-wide blast
  radius — every generated cluster in the prefix and its state —
  and the confirmation that the whole scope is disposable named, a
  dedicated daemon offered when ownership cannot be verified),
  foreign-prefixed
  containers passed through to the store check, and the headroom
  remedy's shared-daemon wording — df -v leading and pinned ahead of
  both prune mentions, removal scoped
  to what the operator owns and confirms disposable, the prunes
  confined with their blast radii named: the daemon-wide prune to
  a dedicated disposable daemon, the builder prune out of the
  ownership-scoped removal list and to a dedicated disposable
  builder, each confinement pinned on the prune's own line;
  `TestParseDockerSize` pins the parser. The
  timing wedges run on seconds-scale bounds: endpoint-security exec
  vetting (CrowdStrike Falcon on this fleet) delays a spawned
  shim's first command by ~0.5-1 s about a tenth of the time, and
  the 500 ms-bounded wedges raced those stalls — the shim died
  before its wedge engaged — which repeated reruns on this machine
  caught after the review round's probe exposed the deeper problem:
  a descendant holding the pipe keeps Output waiting past the kill.
  The proof,
  `TestFailedCreateCleanupLeavesNothing` (lifecycle_test.go): the
  child subtest registers its cleanup before a Create that dies at
  flakyLayer's first apply — full profile, cluster up, record bound —
  asserts non-vacuity (one running managed pending cluster listed,
  the per-prefix state dir present, a container under the prefix),
  and its registered cleanup performs the delete; the parent asserts
  the three empty views once the child has returned — no container
  under the prefix (the residue query shared with multicluster), the
  client's per-prefix state dir gone (under the parent's TempDir, so
  the child's own cleanup cannot erase the evidence; the raw state
  root is scaffolding Delete rightly leaves), an empty List — with no
  manual delete anywhere, so the views pass only if that cleanup
  reclaimed. Gates on this tree: build, gofmt, vet
  (integration-tagged), `make lint` 0 issues — the integration-tagged
  golangci run shows only the two pre-existing QF1001 findings,
  reproducing on the pre-round tree. The proof test (26.6 s) and the
  monitoring test through the new poll (302.4 s) re-ran green
  standalone on the real daemon after this round's changes.
  The 2026-12-10 `make integration` run (log preserved): 19 PASS +
  4 FAIL of 23 top-level tests, 0 skips, zero orphans afterward —
  every failed prefix's delete lines are in the log. All four FAILs
  — TestServiceCALayer, whose cleanup registration this item moved
  too, among them — trace to quay GC'ing the pinned machine-config
  digest f4a234d9 mid-run (post-run probes: the digest gone, the
  5.2 tag drifted again since); they are red through that blocker,
  not through hygiene. The suite result is not this item's green
  proof: the standalone post-round runs named above are that proof,
  and TestServiceCALayer can re-run green only after the repin
  round — its profile pulls the gone digest. The product-code repin
  falls under this round's non-goals and is recorded as the blocker
  for a green end-to-end run. Residuals: custom prefixes outside
  the two families are not orphan-checked — a foreign-prefixed
  container passes through to the store check, pinned by test; a
  concurrent second suite trips the orphan
  guard by design (the message warns); assertScrapeProof unchanged;
  the pre-existing check-pins workflow-contract mismatch stands; the
  red tests need the repin round, not test hygiene.

- [x] **Pin drifts: the CO dev-feed repin and the StackRox chart
  pins.** Two drifted entries, one round, each following its own
  recorded procedure with the diff reviewed like vendored content.
  (1) The compliance proof's feed image (`:master`-tagged
  compliance-operator-dev, internal/verify/compliance/pins.go
  ImagePins) has moved upstream: re-probe, re-pin, and follow the
  CO increment's own maintenance procedure (including the
  executable re-scan it prescribes), then the compliance
  integration proof. (2) Both StackRox charts (central-services
  and secured-cluster-services, examples/stackrox/chartpins/
  pins.go) drifted: record the new versions and digests from
  charts.stackrox.io/index.yaml, update the chart pins and the
  values they feed, and run the example once as the live proof,
  including the consumer assertions the example carries. Non-goals:
  no feature or profile changes; a chart whose new version changes
  the example's contract gets its own analysis in the record, not
  a silent bump.

  Record (2026-12-10) — the pin work is complete and statically
  gated; the round's two live proofs could NOT run when it was:
  upstream garbage-collected the machine-config emergency-repin
  digest hours after it was pinned, and every full-profile create
  dies at that layer (the live evidence is in the closing
  paragraph). The machine-config pins opened as this round's
  recorded non-goal; the authorization extended mid-round to absorb
  their re-pin (the third same-tag GC in a week made the item's own
  gates unreachable), so the closing paragraph records the extension
  landed here and every proof run. Everything below was observed,
  not assumed.

  The CO repin. The live report named the drift: the entry moved
  on exactly two of its four `:master` feeds, the operator feed
  now hashing to `4a0c057e…` and the content feed to `95705837…`
  (the openscap and must-gather feeds still at their pins).
  ImagePins carries the two new digests; the regeneration run
  re-proved every pinned feed a manifest list carrying
  linux/amd64 and linux/arm64, and re-verified the catalog-server
  pin (`b5ad7b09…`, unchanged) and the bundle (`7dcfa003…`,
  unchanged — the floating `:latest` was not re-resolved, per
  maintenance.md's GC hazard note). The regenerated CSV moved
  exactly eight digests and nothing else — three alm-examples
  `contentImage` values, the `RELATED_IMAGE_OPERATOR` and
  `RELATED_IMAGE_PROFILE` env values, the Deployment `image:`,
  and the two `relatedImages` entries — the 59e11f5 shape; the
  same 32 manifest files, the CSV version still
  `compliance-operator.v1.11.0-dev`, no install-shape change.
  Two more regeneration runs over the committed pins wrote
  byte-identical files. The catalog README's two moved rows were
  rewritten, and its stale "both default clusters" phrase — the
  regeneration tool's own closing line carried it too —
  corrected to the default single cluster (`DefaultCount` is 1).

  The executable re-scan, recorded per the standing supply-chain
  procedure (§14/§15 shape) for the operator binary for the first
  time — the 59e11f5 repin predates the procedure. The new
  operator image's linux/amd64 child is `8d10241c…`; its
  `/usr/local/bin/compliance-operator` is 106,888,040 bytes, ELF
  x86-64 with debug_info (not stripped), built with go1.26.10 (Red
  Hat 1.26.10-1.el9_8 — GO-2026-6090 fixed), mod
  `github.com/ComplianceAsCode/compliance-operator` (devel), x/net
  v0.62.0 (CVE-2026-33814 fixed), k8s.io/apiserver v0.35.7, otel
  v1.45.0. The image config's vcs-ref label names `42057c5f…`, a
  real upstream master merge (merged 2026-12-07T15:49:14Z, the
  image built 15:51:03Z) — the label is the binding; a dev feed
  carries no commit-mapped tag. Binary-mode govulncheck reports
  four findings, each triaged against the pinned commit's own 120
  non-vendor, non-test Go files. GO-2026-6859 (the net/http
  MaxBytesReader header race; the toolchain fix is go1.26.11)
  needs a served handler that limits a body with
  MaxBytesReader/MaxBytesHandler and reads it concurrently with a
  response-header write — the operator's own code and the whole
  vendored tree use neither; it serves metrics on 0.0.0.0:8383 and
  healthz through controller-runtime, no body-limited handler
  anywhere, so the race's precondition is absent.
  GO-2026-6974 (the otel trace-SDK U+FFFD attribute-limit bypass,
  the five autoTracer/autoSpan symbols) and GO-2026-6975 (the W3C
  baggage amplification) reach the binary only through vendored
  kubernetes paths — no own-code otel reference, no
  TracerProvider, no propagator wired (read across all 120 files)
  — the same class the service-ca and MCO records triaged, with
  GO-2026-6975 sitting at module level, not symbol level.
  GO-2022-0451 (coreos/ignition v0.35.0, no fix released — the
  disputed VMware guestinfo advisory) matches an indirect module
  (go.mod marks it `// indirect`; no own-code import of any
  `github.com/coreos` package), and its subject — the bootstrap
  datasource of an ignition-provisioned VMware VM — does not exist
  on this substrate's kind nodes. The content image (amd64 child
  `a653b3b4…`) holds no application executable: a UBI userspace
  carrying the SCAP data streams at `/` — so the scan's subject
  stays the operator binary; the scanner-side executable lives in
  the unchanged openscap image. The binary-mode caveat stands: a
  binary scan matches symbol presence, not the call paths a source
  scan walks, so the reasoning is recorded with the scan and
  re-done at every repin.

  The charts. The index records 500.0.1 as both charts' newest
  plain version on one shared appVersion 5.0.1: central
  `f8f833ae…`, secured `b6fe4a97…` (both entries created
  2026-12-08); the tarballs were fetched and hash-verified against
  those digests before the pins were written. The escalation check
  the proof's pin file prescribes: 5.0.1 does not carry the
  master-only role-discovery feature — GitHub's compare of the
  discovery merge `b583ffe34f` (#24020) against the 5.0.1 tag
  reports the histories diverged, 663 commits of master absent
  from the release — so the master-build override stays and only
  the example's released-chart pin moved. The contract review, the
  two 500.0.0 tarballs (at the 2026-12-09 re-recorded digests)
  against the two 500.0.1 tarballs, over every values key the
  example generates: both charts' file sets identical, every
  template byte-identical, central's values.yaml changed only in
  two commented example tags. The deltas are Chart.yaml (version,
  appVersion), four central default image tags (5.0.0 → 5.0.1:
  central, central-db, scanner-v4, scanner-v4-db), and the secured
  chart's image defaults (main, scanner-v4, scanner-v4-db, and
  collector tags 5.0.0 → 5.0.1, plus the fact image 0.4.2 → 0.4.8
  — of these the example deploys only main: its secured values
  disable scannerV4, `collectionMethod: NO_COLLECTION` leaves the
  collector DaemonSet on its compliance container, which runs the
  main image, so no collector-tagged image renders, and the fact
  container renders only under `collector.famEnabled`, off in the
  example's values). No
  renamed or retired key, no new required field; the release-name
  refusal in `_init.tpl` is byte-identical; writeCentralValues,
  writeSensorValues, and their tests are untouched. A
  `helm template` of both new charts under the mandated release
  names with example-shaped values rendered clean, and the
  old-vs-new rendered manifests differ only in version labels,
  appVersion annotations, image tags, and the per-render random
  material (generated certificates, the bcrypt admin hash) that
  differs between any two renders of one chart version; the CRS
  validation refused malformed fixtures with identical messages on
  both versions. The version-naming consumers moved with the pins:
  the example README's pins table and appVersion prose (also
  correcting its stale "recorded in `charts.go`" pointer — the
  pins live in chartpins/pins.go), §3.9 (500.0.1, appVersion
  5.0.1), and the stackrox proof's pin-file comment (the released
  chart stays 500.0.1 until a released appVersion carries the
  discovery feature). The master-build family pins did not move.

  One carried fix outside the two pins, needed for the round's
  gates: the hermetic suite failed on a clean HEAD at
  TestPinsStaleWorkflowContract. The 54066dc CI session moved the
  pins-stale cron to daily (the recorded decision in the workflow
  file and docs/maintenance.md) but left the contract test
  mirroring the weekly shape. The test is the local mirror of the
  protected file, so the mirror was realigned to the operative
  schedule: day-of-week must be `*` on the daily cadence, the
  literal weekday now refused as the weekly relic, the mutation
  table's weekday case inverted to bite that way. No `.github`
  edit, no inventory change.

  Static gates on this tree (2026-12-10): the full hermetic suite
  fresh (`-count=1`, 43 packages, zero failures); `go vet` clean
  plain and integration-tagged; golangci-lint 0 issues; gofmt
  clean; `git diff --check` clean; `make check-pins` exit 0 with
  both this round's entries current — the CO entry (all four
  `:master` feeds' manifests hash to their pins) and the charts
  entry (both pinned digests match the index's records, 500.0.1
  each chart's newest, one appVersion 5.0.1). The report's other
  signals sit outside this round: the machine-config pair drifted
  again (below — the extension re-pinned it, and the final report
  run shows its entry current); the service-ca entry reports the
  same GC-class drift — its 5.2 tag was re-published, with the
  recorded list digest collected at the registry (404) while the
  deployed platform digest still resolves (200), so every proof
  this round's create still applied and verified the layer — a
  non-goal here, its re-pin to come through its own procedure
  (it couples to the shared internal/payload entry); and one
  earlier report run saw the kind release fetch answer a
  transient GitHub 403 — unknown, not drift, by design.

  The machine-config extension. Both live proofs create
  full-profile clusters, and the machine-config layer is part of
  the full profile — its pinned operator image no longer existed
  upstream when the static gates closed. The registry answered
  `MANIFEST_UNKNOWN` for the 2026-12-10 emergency-repin digests
  (`f4a234d9…` platform, `173ea844…` list): the 5.2 tag was
  re-published again and the old digests garbage-collected, hours
  after the emergency repin landed. The first-hand evidence,
  observed live on the shared daemon: the parallel round's
  integration cluster carried its machine-config-operator pod in
  `ImagePullBackOff`, 0/1 for six minutes. That third same-tag GC
  in a week is why the non-goal was superseded: the round's own
  gates could not run without the re-pin. The re-pin landed here
  per the §15 procedure (the replacement inputs probed fresh and
  equal to the record's probe — the 5.2 tag's list now
  `a5b7faf9…`, its linux/amd64 child `7e136f52…` with 5.2.0
  serving the same list, the release-5.2 head `ba21f8f6…` named
  by the child's vcs-ref, the sidecar `bb7c6fbf…` alive and
  un-rescanned): the two upstream deaths that opened the round did
  not recur between the probe and the proofs. The commit-and-scan
  detail is §15's second emergency-repin record; the five
  upstream commits it absorbs are daemon/operator event-dedup and
  skopeo-version work with no manifest, bindata, gate, or payload
  movement, and all eight render sources proved byte-identical
  against the pin table.

  The live proofs (2026-12-10, the shared daemon, staggered
  behind `docker ps` checks with the parallel hygiene round's
  containers untouched): TestMachineConfigLayer PASS 233.46 s —
  the layer applied `7e136f52…` at commit `ba21f8f6…`, and the
  live pools' rendered configs name exactly that controller;
  TestMachineConfigLayerWithWorkerNode PASS 227.43 s — the worker
  joined, labeled, and both pools managed by the same controller;
  TestStackRoxSensorRoleDiscovery PASS 460.99 s — the Sensor on
  the pinned master-build image with the discovery gate on,
  registered in Central, its ScanSetting tracking the custom-pool
  add/role-key-change/remove lifecycle over the real pools;
  TestComplianceOperatorFitness PASS 261.66 s — the operator
  running at v1.11.0-dev on the repinned feeds, both
  ProfileBundles VALID, one ocp4-cis scan to real results
  (pass 55, fail 12 — one run-varying snapshot), on a create whose
  machine-config layer was the new pin; one `go run
  ./examples/stackrox`, default shape, exit 0 — charts fetched and
  hash-verified at 500.0.1, Central deployed, the registration
  secret minted, the Sensor deployed, and `cluster healthy in
  Central … status=HEALTHY` — the readiness gate, about 5m27s
  after the run's first log entry (a log-window figure, not a
  measured process wall time) — with the run's own cleanup
  honored after. The
  box ticks on this record. One residual, outside the round: the
  released v0.4.1 and the consumer actions' `kind_ocp_version`
  default still name the dead digest — every cold-daemon v0.4.1
  full-profile create fails at this layer until a v0.4.2 release
  carries the repin (docs/maintenance.md "Release binaries"; a
  user/maintenance decision).

- [x] **StackRox proof: the compliance-profile never reports — the
  diagnosis round (STOP) — REFUTED 2026-12-14, see the correction
  below.** Since the
  2026-12-10 evening, every TestStackRoxSensorRoleDiscovery run dies
  in the same 10-minute wait: Central's
  `/v2/compliance/profiles/cluster?cluster_id=<sensor>` serves the
  valid empty body `{"profiles":[], "totalCount":0}` until the bound,
  so the scan configuration cannot be created. This round triaged the
  owner's ordered hypothesis list — the CO deployment, the Central
  deployment, the Sensor deployment, the Central–Sensor channel, the
  Sensor–CO interaction — on live reproductions, with a
  consumed-input delta table first. Verdict: every input the proof
  deploys is byte-identical between the last green run and every
  failing run except the service-ca operator image (the sole delta at
  the first failing CI run) and, from 2026-12-11 on, the
  machine-config operator image; nothing kind-ocp wires sits on the
  failing path, which the boundary probes below exonerate from both
  sides; the profile report dies inside the pinned upstream Sensor
  build itself, on the watch-delivery path of the profile informer
  that the upstream CRD-watcher rebuild registers late when the
  Compliance Operator is installed after the Sensor — the exact
  ordering this proof drives. No upstream fix exists to re-pin onto,
  so this is the STOP branch of the round's decision tree: the box
  stays unchecked, no code changed, and the evidence below is the
  handoff to the owner. Non-goals held: no client-side retry or remap
  (disproven and dropped), no wait-bound change, no re-pin of any
  input the delta table clears, no proof-shape change (a
  CO-before-Sensor reorder would reverse §7-3b's recorded decision
  and stop exercising the fresh-install ordering the proof exists to
  pin — an owner decision, not a round default).

  Correction (2026-12-14, owner-mandated investigations —
  `~/ai/current-work/profile-informer-event-loss-report.md`). The
  record above is REFUTED: there is no upstream Sensor bug. The
  claimed mechanism (an informer added to an already-started dynamic
  factory dispatches nothing) is impossible in the vendored
  client-go v0.37.3 (`dynamicinformer/informer.go`: `Start()` tracks
  `startedInformers`, so a second `Start()` runs the new informer;
  verified in the real module source). Two independent clean
  reproductions — one on kind-ocp in the ORIGINAL install order, one
  on a real cluster with the Sensor pod restarted before CO
  reinstall — deliver the Profile CRs to Central the same second they
  appear. The one reproduced symptom (Central serving zero profiles
  for 15+ minutes) traced to the host disk at 100% wedging Central's
  postgres; a rerun with 16G free was fully green. The 2026-12-12
  record's evidence covered only the apiserver leg; the
  sensor→Central→DB legs were unverified, and the original 12-11
  failure's exact cause is unprovable without its artifacts — leading
  explanation, disk pressure. Consequences: the install-order
  reversal round started on this diagnosis was cancelled and its
  changes discarded (the §7-3b ordering stands as recorded); no
  StackRox change or re-pin is warranted; the evidence below is kept
  as the record of a wrong but honestly-reached verdict. Hardening
  follow-up: the integration preflight warns on HOST disk headroom
  (the daemon-reclaimable check did not cover it), and Central-side
  silent profile loss under DB distress remains a candidate
  upstream observability ticket — owner's call, not kind-ocp scope.
  (The host-disk warning is queued, not landed: it rides the
  preflight-narrowing round that follows this correction.)

  Record (2026-12-12). The delta table (git + registry, first-hand,
  no cluster needed). StackRox family: `main` and `central-db` still
  at the pins recorded 2026-12-09 (`899a9327…`, `f732627c…`), and
  quay serves the FamilyTag `5.1.x-834-g15d36bd596` at exactly the
  pinned manifest-list digest `899a9327…` today (registry
  Docker-Content-Digest, corrected over `docker manifest inspect`'s
  per-platform child answer) — the "master-build tag moved" suspect
  is dead: the tag serves the pinned bytes verbatim. Charts: both
  500.0.1 tarballs re-fetched this round and hash-identical to the
  recorded `f8f833ae…`/`b6fe4a97…`. CO: the bundle and all four
  `:master` feeds at their 3dc0c91 digests (`4a0c057e`, `3392d800`,
  `95705837`, `32ee7fd9`), deployed and verified inside every run
  below; the pins-stale report's CO dev-feed drift is tag-side only
  (the deployment is digest-pinned). Node image: config/defaults.go
  pins the digest ref `kindest/node:v1.36.4@sha256:099e0493…` and
  Docker Hub's registry serves that same index digest for the tag
  today. platformobjects, openshiftapicrds, payload, OLM, the kind
  library: no commits between the passing tree and the failing
  trees. The git-visible input deltas, all there are:
  service-ca `5.2` platform `af43e397…` (commit `b7704309…`,
  go1.26.10) landed 9f5050e 2026-12-10 15:23+01 — the only
  consumed-input difference between the 12-10 morning PASS tree
  (5bacc63, service-ca still the 12-08-pinned image) and the first
  FAIL tree (2048a0a, CI run 48629949824); and machine-config
  `5.2` platform `a54a0f0c…` (commit `ae173b5c…`) landed e5f43bd
  2026-12-11 16:32Z, present in every later FAIL. Both tags serve
  their pins today (first-hand), so both pins are current — the
  deltas are real image-version changes, not drift. Run table:
  12-09 local PASS 753.52 s; 12-10 morning local PASS 460.99 s
  (pin-drifts record: profile leg and full lifecycle included, so
  profiles did reach Central that day); 12-10 21:27Z CI 48629949824
  FAIL (48567173222 earlier that day is build+smoke only, not
  evidence); 12-11 local FAIL 1520.20 s and the capture session;
  12-11 20:47Z CI 48872517268 FAIL; 48367049737 stays canceled-
  not-evidence; and this round's four local reproductions
  (2026-12-11T23:14Z→2026-12-12T00:55Z): FAIL 1218.41 s, 1239.15 s,
  1647.18 s, 1206.02 s — every one passing checkSensorPod, the CO
  install, ProfileBundles VALID, and one ocp4-cis scan to real
  results first. The 12-11 action-self-test failure at e5f43bd was
  not examined (released-binary path, out of scope).

  The live triage, first-hand from the instrumented reproductions
  (timestamps from the last run; evidence under
  /tmp/opencode/sxdiag/evidence*/). (1) The CO deployment is green:
  CSV `compliance-operator.v1.11.0-dev` Succeeded, both bundles
  VALID, and all 48 Profile CRs — ocp4-cis-node included, live at
  00:42:25Z — appear in `openshift-compliance` (counts 0→19→48
  across the profile-pods' run). (2) The Central deployment is
  green and ingestion-capable: `ROX_COMPLIANCE_ENHANCEMENTS: true`
  in its boot flags, its hello therefore advertises
  ComplianceV2Integrations (also proven indirectly below), its
  profile pipeline upserts on any non-remove action, and its logs
  carry zero `ComplianceOperatorProfileV2` messages in every run —
  the only mentions are the per-minute reconciliation maps deleting
  zero. (3) The Sensor deployment is green and exactly pinned
  (checkSensorPod's own assertions), and its listener machinery
  reacts to the late CO install exactly as upstream designed: all
  nine CO CRDs "status changed to available" at 00:41:49.5Z,
  "Connection restart requested: Compliance Operator resources
  have been updated…", informers rebuilt 00:42:00.8–02.6Z, "All 31
  informers have synced successfully" at 00:42:03.7Z — on empty
  lists, the Profile CRs still 19+ seconds in the future. (4) The
  channel is alive: deduper state exchanged at both hellos, and
  Central receives the sibling `ComplianceOperatorScanV2` +
  `ComplianceOperatorResultV2` events at 00:43:13Z+ (rejected by
  the report manager with "this scan is not handled by any known
  scan configuration" — expected with no scan config yet, and the
  proof those messages provide: the sensor's first-wave CO informers
  and centralcaps gate work). (5) The Sensor–CO interaction is
  where it dies, silently and selectively: of the CO informers
  rebuilt at 00:42:00Z, the six first-wave ones (results, rules,
  scan-setting-bindings, scans, suites, remediations) deliver
  their later-created objects to Central — but the profile
  informer, the only second-wave CO informer
  (resource_event_handler.go creates it after the dynamic
  informer factory has already started once, then starts the
  factory again), dispatched nothing for the 48 Profile objects
  created 19–54 s after it synced. Three independent watches
  started before the creations — kubectl as admin, kubectl as
  `system:serviceaccount:stackrox:sensor` on `profiles`, and the
  same SA watch on `compliancescans` as control — received
  every one of the 48 additions, ocp4-cis-node at 00:42:25Z
  included, while the sensor's own profile informer produced zero
  events and not one error line on either side. An external
  watch from the sensor's own identity gets everything the
  informer's RBAC and apiserver allow; the informer itself emits
  nothing.

  Root cause, one sentence: the pinned upstream Sensor build
  (`899a9327…`, commit 15d36bd596) silently drops the profile
  informer's watch events in the late-CO-install ordering this
  proof drives — the CRD-watcher connection restart registers the
  profile informer on an already-started dynamic informer factory,
  it syncs on the empty list, and the ADDs the apiserver provably
  delivers on the wire are never dispatched as
  `ComplianceOperatorProfileV2`, so Central never learns
  ocp4-cis-node and the proof's wait expires on a valid empty
  body. Distinguishing observation: the four-way contrast above —
  external SA watch receives 48/48 at 00:42:25Z; the sibling scan
  informer dispatches at 00:43:13Z; the profile informer, synced
  19 s before the creations, produces zero ProfileV2 at Central
  through the full 10-minute bound — on a cluster where the CO,
  Central, the channel, and the Sensor's own readiness gates are
  all provably green. The mechanism boundary is what the evidence
  pins: the loss sits inside the pinned sensor bytes, downstream
  of a working apiserver watch and upstream of a working gRPC
  channel; the exact internal step (late-registered dynamic
  informer vs. event-pipeline drop) is not isolable from outside
  the binary and is upstream's to debug. The path's own history
  sharpens the suspicion: resource_event_handler.go took its
  current two-wave CO-informer shape in the role-discovery merge
  itself (b583ffe34f, #24020 — the ancestry the family pin exists
  to descend from), and upstream has touched nothing on the
  profile chain since (the commits after the family commit
  through 2026-12-12 are dependency bumps only).

  The branch, per the round's decision tree: (c), upstream —
  STOP. A re-pin (branch a) is excluded on evidence, not
  preference: no upstream fix exists to re-pin onto (the profile
  chain is untouched since #24020; a newer master build carries
  the same defective path plus unrelated dependency churn), and
  the "re-pin back to the 12-10-verified digests" premise is void
  anyway — the deployment has carried exactly those digests since
  before the 12-10 PASS, and the tag still serves them. Substrate
  wiring (branch b) is excluded at the boundary: the proof's
  checks assert the sensor's pinned bytes and gate, the external
  probes exonerate RBAC and the apiserver watch under the sensor's
  own identity, and Central ingests whatever the channel carries —
  nothing kind-ocp wires sits between the watch and the dispatch.
  The only environmental correlate, the service-ca and
  machine-config image changes, is recorded as correlation
  without mechanism: those images run as pods that cannot stand
  on the exonerated path, and no causal step connects them to a
  watch that provably delivers. One honest open question, recorded
  for the owner: the 12-09 and 12-10 runs passed with the same
  pinned bytes and the same install order — the 460.99 s record
  shows the full lifecycle including the scan-configuration
  creation, so profiles reached Central those days — and the
  run-specific factor that delivered then and stopped delivering
  from 12-10 21:27Z is not recoverable from retained evidence
  (those clusters and gate logs are gone). Four deterministic
  failures against boundary evidence beat two unexplained greens;
  the defect is upstream's, the trigger for its flip is not
  identified, and both sides of that sentence are this record's
  handoff. The instrumented runs used uncommitted, reverted-after
  diag knobs only (ROX_LOGLEVEL=DEBUG envVars in the proof's
  values overrides — which this build's log pipeline did not
  lower, so the logs captured are Info-level); no pin, proof
  code, or shape changed. Next steps are the owner's: an upstream
  issue with this record's evidence, or a deliberate reversal of
  §7-3b's install-order decision — either one exceeds this
  round's mandate. Box stays unchecked; Evidence:
  /tmp/opencode/sxdiag/ (evidence…/sensor.log, central.log,
  co-state.log, watch-{admin,sa,sa,sa-scan}-*.log with all 48
  deliveries, counts.log, crd-profile.log; probes.sh scripts
  alongside).

- [x] **Narrow the daemon preflight to this suite's own run.** The
  integration preflight fails closed on any container under kind-ocp's
  name families — the CLI default prefix and the whole kindocp-it
  family — and on a reclaimable store over 16 GiB, so on the fat
  shared daemon this repo's rounds actually run on it blocks the
  owner's own kind-ocp work while another round's clusters are live,
  and its store ceiling trips on other users' data the suite cannot
  attribute or safely remedy (owner decision 2026-12-14: kind-ocp
  must stay usable on shared machines). Change, preflight only: every
  test binary draws a fresh random run token (overridable via
  KIND_OCP_IT_RUN_TOKEN for proofs and deliberate reruns), test
  prefixes become kindocp-it-<runToken>-<test>, and the orphan check
  fails closed ONLY on that run's own family; foreign kind-ocp
  containers — default-prefix CLI clusters, other suites' kindocp-it
  runs — get a logged warning naming what was seen and this run's
  family, never a failure. The daemon-store check goes advisory
  log-only: over the 16 GiB ceiling, or on a query failure, timeout,
  or unparseable output, a warning keeps the ownership-safe remedy
  and the verdict passes. A host-disk free-space warning is added
  (16 GiB floor, advisory, on the filesystems holding / and the
  state-root tmpdir): the 2026-12-14 refuted profile-loss diagnosis
  traced the real failure to a 100% host disk wedging Central's
  postgres while the daemon-reclaimable check stayed green (§9's
  correction). Same-family orphans keep the refusal with the existing
  remedy text, updated to the token semantics. Scope: the preflight
  only — no changes to the CLI's delete/cleanup semantics or to
  round cleanup discipline. Design record: §16.

  Delivered. The preflight now draws the line the shared machine
  needs: a fresh 8-byte run token per test binary
  (KIND_OCP_IT_RUN_TOKEN overrides), prefixes
  kindocp-it-<runToken>-<testHex>, and exactly one fail-closed
  condition — a same-token leftover or a container listing that
  cannot answer. Foreign kind-ocp containers, a full or unreadable
  store, and low host disk warn and never fail; the once-per-binary
  structure, the 30 s query bound, the pipe grace, the short-circuit
  (a refusal's docker call log stays exactly `ps -a --format
  {{.Names}}`), and the failed-verdict never-mutates invariant are
  unchanged. Tests: the unit tests pinning the old family-wide
  semantics were reworked, not deleted — OrphanRemedyRejectsUnscopedDelete
  pins both halves (the kind-ocp-dev inversion, warning + pass; the
  same-token refusal, every remedy assertion moved onto it),
  WedgedStoreQuery and HeadroomNamesVolumeRemedy invert to warning +
  pass, IgnoresForeignPrefixes pins the outer boundary (a non-kind-ocp
  container draws no warning at all), and new tests pin the foreign suite-token warning and the host-disk advisory shape
  (per-filesystem warnings, one filesystem one warning, silence
  above the floor, unknown-source warning, and the full verdict
  passing with the warning). Live proofs on the local shared daemon:
  with a foreign kind-ocp-* container present,
  TestCreateDeleteLifecycleMinimal passed end to end (88.5 s) with
  the foreign-container and host-disk warnings in the log (kind
  accepts the 38-char cluster name); with the token overridden to a
  token holding a leftover, the same invocation refused at the
  preflight in 0.19 s with the remedy and created no cluster. Gates
  (umask 022): gofmt clean, `go vet` clean plain and
  integration-tagged, golangci-lint 0 issues, hermetic suite fresh
  `-count=1` green, `git diff --check` clean; the full integration
  suite is the round gate's run, not repeated here.

## 8. Consumer GitHub Actions — design record

Design record moved to docs/design/consumer-github-actions.md (2026-12-15 split; content unchanged — the §8 number is kept so
existing references resolve).

## 9. Pins-staleness CI job — design record

Design record moved to docs/design/pins-staleness-job.md (2026-12-15 split; content unchanged — the §9 number is kept so
existing references resolve).

## 10. Strimzi operator starter — design record

Design record moved to docs/design/strimzi-operator-starter.md (2026-12-15 split; content unchanged — the §10 number is kept so
existing references resolve).

## 11. Release binaries — design record

Design record moved to docs/design/release-binaries.md (2026-12-15 split; content unchanged — the §11 number is kept so
existing references resolve).

## 12. README rework — design record

Design record moved to docs/design/readme-rework.md (2026-12-15 split; content unchanged — the §12 number is kept so
existing references resolve).

## 13. OpenShift deployment-mode enablement — design record

Design record moved to docs/design/ocp-deployment-mode.md (2026-12-15 split; content unchanged — the §13 number is kept so
existing references resolve).

## 14. Service-serving-cert layer — design record

Design record moved to docs/design/service-serving-cert.md (2026-12-15 split; content unchanged — the §14 number is kept so
existing references resolve).

## 15. Machine Config Operator layer — design record

Design record moved to docs/design/machine-config-operator.md (2026-12-15 split; content unchanged — the §15 number is kept so
existing references resolve).

## 16. Daemon-preflight narrowing — design record

Design record moved to docs/design/daemon-preflight.md (2026-12-15 split; content unchanged — the §16 number is kept so
existing references resolve).

## 17. Released-payload pins — design record

Design record moved to docs/design/released-payload-pins.md (2026-12-15 split; content unchanged — the §17 number is kept so
existing references resolve).
