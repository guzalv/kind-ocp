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

## 8. Consumer GitHub Actions — design record

The §7 roadmap item as built. Everything stages under `action/`
because `.github/` is protected for the automated sessions that
develop this repo; the authorized-session move (paths, the stale
STAGED FILE block in ci.yaml, the v0.1.2 tag, the remote self-test
dispatch) was executed per `action/MOVE.md`, removed once it
landed.

Components:

- `.github/actions/create/action.yml` — composite action: validate the
  inputs → resolve the scope → set up Go → `go install` the pinned
  release → `kind-ocp create` → emit the clusters output →
  `kind-ocp verify`.
- `.github/actions/delete/action.yml` — self-sufficient (its own setup and
  install steps), idempotent `kind-ocp delete --config '' --prefix
  <p> --state-root <r>`.
- `.github/actions/lib.sh` — the shared helper library every run step that
  validates an input or runs a tool sources through its ACTION_LIB
  env mapping (the runner-resolved action path plus `../lib.sh` —
  an environment value like every input, never an expression
  inside a run script): the log neutralizer, the two tool wrappers,
  and the two input validators. One implementation instead of a
  copy per step per action; the gate runs it under `bash -n` and
  exercises it directly.
- `.github/workflows/action-self-test.yaml` — the remote proof: dispatch + nightly,
  ubuntu-latest, create (count 2, full profile — the webhook image
  build included) → assert the output contract → delete under
  `if: always()` fed by create's outputs → assert the cleanup. Its
  `uses:` paths are the final operative ones (`./.github/actions/…`),
  so the move needs no content edits.
- `tools/local-gate.sh` — the local gate: runs the actions' own
  `run:` scripts, called by name, with test values supplied
  explicitly. It is not a runner emulator — it never resolves a
  ${{ }} expression — after a review round found the earlier
  partial-emulation design accepting a step that carried `if:
  false` and `continue-on-error: true`. Instead it records, for
  every run step of both actions, the exact wiring it expects
  (id, `shell: bash`, and the whole env mapping, verbatim) and
  asserts each action.yml carries exactly that before anything
  runs, so a removed mapping or a changed scope reference fails
  with empty defaults and nothing supplied; run steps carrying
  `if:`, `continue-on-error:`, or `working-directory:` are refused
  outright (the gate would silently ignore them). It then runs
  each named step's script with test values for exactly those env
  keys; step-to-step data flow is the scope step's own
  GITHUB_OUTPUT file read explicitly (what the asserted
  `${{ steps.scope.outputs.* }}` wiring delivers on a real
  runner), and inputs a scenario does not pin fall back to the
  action.yml's declared defaults. Its step arrays
  (CREATE_RUN_STEPS / DELETE_RUN_STEPS) are the single source of
  the call sequence — the `yaml` scenario asserts each array
  equals the action.yml's declared run steps, and the drivers
  iterate the arrays — so a step the action declares cannot
  silently never run: missing from the array fails `yaml`;
  present in the array but without a driver branch dies at the
  first run. Its `yaml` scenario also resolves every remote `uses:`
  pin against api.github.com — a correctly-shaped SHA can still
  name no commit, and a review round caught exactly such a typo in
  the delete action's setup-go pin — over the two actions and the
  self-test explicitly (a directory scan would lose the self-test
  after the move), and requires one SHA per repo across them, so
  the two setup-go pins cannot drift apart. Its `yaml` scenario
  also parses the shared lib under `bash -n` and holds it to the
  same no-`${{ }}` invariant (it is sourced into run scripts).
  Scenarios: `yaml`
  (parse; pins resolve; injection, wiring, and step-sequence
  invariants), `smoke` (exact per-step wiring and the action
  outputs mapping; supplied and default inputs behave; the default
  prefix is unique per invocation under one run id and every
  allocation is drawn and reserved by one mktemp -d call whose
  hex-encoded template suffix is the published 16-hex component; a
  failing allocator — mktemp PATH-shimmed, so the failure is
  deterministic — fails with a fixed message and publishes
  nothing; a CR/LF state_root, a multiline prefix, a multiline
  config path, a multiline or marker-carrying kind-ocp/go version,
  and a multiline delete-side prefix or state_root are refused
  without the raw value reaching the log; tool diagnostics stay
  inert on both log boundaries — harmless-marker probes against
  the real lib and through the real create step, carrying the
  Unicode whitespace the runner's TrimStart strips and sed's POSIX
  classes miss (a review round found exactly that blindness) plus
  the culture-ignorable legacy shapes, compare byte-exact (cmp)
  against a hand-authored expected log, a fixture that shares no
  machinery with the sanitizer, so a gap inside the character
  classes either side uses cannot hide, with tool exit statuses
  preserved; delete enforces its required prefix), `e2e` (default-input
  create of 2 full-profile clusters, the full output contract,
  verify-failure propagation via a sabotaged check, a
  credential-leak grep over step logs and outputs, the planted
  ambient GOBIN staying unused), `failure` (a create killed
  mid-run — its own process group only — still exposed
  prefix/state_root and emitted no clusters; a delete run from a
  fresh step context cleans the half-created prefix), and `spaced`
  (a state root containing a space keeps the JSON valid and the
  kubeconfigs usable). It plants ambient `KIND_OCP_*` values
  around every step to prove the scripts neutralize them, gives
  every run a fresh mktemp scratch root and a unique run id
  (derived prefixes never collide across runs or invocations),
  and keeps the
  scratch root for inspection on failure. Not used by CI; the move
  handoff moves it to `tools/`.

Contract decisions:

- Input names use underscores (`state_root`), never dashes: the
  step `env:` mappings below publish them as `INPUT_<NAME>`
  environment variables, and `INPUT_STATE-ROOT` would be
  unreferenceable in bash.
- No `${{ }}` inside any `run:` script. Composite run steps get no
  automatic INPUT_* variables (GitHub documents this), so every
  input crosses through a step `env:` mapping
  (`INPUT_<NAME>: ${{ inputs.<name> }}`) and every value resolved
  by an earlier step through `env:` as well — input bytes are
  environment values, never script language, and the scripts quote
  every expansion. ACTION_LIB follows the same rule: the
  runner-resolved path of the bundled lib.sh crosses as an env
  value and is sourced, never an expression inside a script.
  `local-gate.sh yaml` enforces the no-`${{ }}`
  invariant (over the run scripts and the lib they source); the
  gate's `smoke` scenario fails if a mapping is
  removed or points at the wrong input.
- The prefix default is `ko-<run id>-<16 hex>` and it is RESERVED,
  not just drawn: one `mktemp -d "$reservations/scope.XXXXXXXX"`
  call inside `<RUNNER_TEMP>/kind-ocp-scope-reservations`
  (job-local) both draws the random name and reserves it
  atomically — the O_EXCL-dir creation and the internal retry are
  mktemp's own contract, so the action owns no draw loop, retry
  count, or draw validation (a review round rejected exactly that
  owned machinery). The eight template characters (mixed-case
  alnum) are hex-encoded — 16 lowercase hex chars, fixed width, no
  case collapse — to keep the published shape and the fixed-width
  property review round 6 added against concatenation ambiguity;
  the encoding is injective, so distinct reservations publish
  distinct prefixes. Random draws alone are not a uniqueness
  guarantee, and the run id alone is not invocation-unique: two
  default creates in one job would share a scope — the second
  reusing the first's clusters, either delete targeting both sets.
  A failed mktemp fails the step with a fixed message and
  publishes nothing. An explicit prefix is preserved verbatim and
  is not reserved — the caller manages that scope; a name prefix
  is not isolation, and on an ephemeral runner run identity plus a
  reserved per-invocation draw is all the uniqueness a default
  needs. The scope step validates it by mirroring
  `config.ValidatePrefix` with shell globs — not a line-oriented
  regex, which could let a value containing a newline match one
  clean line and inject arbitrary lines into GITHUB_OUTPUT.
  kind-ocp re-validates; the mirror is the early, clear refusal.
- `prefix` and `state_root` are written to GITHUB_OUTPUT before
  anything that can fail, so an `if: always()` delete can clean a
  half-created prefix even when create dies during setup. Outputs
  are single-line `key=value` directives: a `state_root` carrying
  CR or LF is refused outright (spaces stay supported), and the
  `clusters` JSON is asserted single-line before it is written, so
  no value can inject extra output lines. The state-root default
  is `<RUNNER_TEMP>/kind-ocp`: runner-private, wiped between jobs,
  and a location nothing should cache.
- Inputs whose value a tool echoes verbatim in its own diagnostics
  are defended twice, because review round 6 established that
  single-line refusals alone are not sufficient: the runner parses
  workflow commands in two formats (actions/runner v2.338.2,
  `ActionCommand.TryParse`/`TryParseV2`) — the modern `::name::`
  at the start of a line, after leading whitespace (the parser
  TrimStarts), and the legacy `##[name]` ANYWHERE on a line — so a
  single-line input is not a safe input and %q quoting is not a
  defense (an escaped-newline value arrives as one physical line,
  exactly the shape the legacy parser accepts mid-line). The
  defenses are the two decisions that follow: one validation point
  per action, and inert tool diagnostics.
- Each action validates its inputs once, in its first run step,
  before any tool or third-party action runs — the config check
  the Create/Emit/Verify steps each used to repeat lives only
  there now. The config path (kind-ocp renders
  `config file <path>: …` unquoted) and the delete-side prefix and
  state root (kind-ocp prints `state cleared under <root>`
  unquoted; os errors carry paths verbatim) are refused unless
  single-line. `go_version` and `kind_ocp_version` are refused
  unless they are one token of `[A-Za-z0-9._~^+<>/=-]`:
  `go_version` reaches actions/setup-go through `with:` and
  setup-go logs the spec verbatim in its own step (`Setup go
  version spec …`, setup-go v7.1.0 src/main.ts) — output the
  action cannot sanitize — so a charset that cannot form either
  introducer is the defense; `kind_ocp_version` gets the same rule
  (go renders the module@version operand unquoted). CR/LF is
  subsumed by the charset. Refusals use fixed messages and never
  echo the value. The prefix and state_root checks the scope step
  always had stay there: they gate what that step publishes.
- Every tool byte bound for the runner log passes lib.sh's
  `ko_neutralize_log`, making both introducers inert whatever the
  diagnostics quote — including config-file CONTENT that
  kind-ocp's parse errors can embed, which no input rule reaches.
  Neither runner parser compares bytes (verified against
  actions/runner v2.338.2 source): the modern parser TrimStart()s
  with the parameterless .NET method, which strips the full
  char.IsWhiteSpace set (U+0085, U+00A0, U+1680, U+2000-U+200A,
  U+2028, U+2029, U+202F, U+205F, U+3000 beyond ASCII — sed's
  locale-dependent [[:space:]] misses U+0085 on macOS in every
  locale, the exact gap a review round found in the first
  line-leading-`::` defense), and both parsers search with the
  culture-sensitive overloads (`IndexOf`/`StartsWith` without a
  StringComparison), which skip ignorable characters such as the
  soft hyphen U+00AD — so `#<U+00AD>#[` can match `##[`. The two
  defenses are therefore classification-independent: every `#`
  becomes `\#` (after which every `#` is preceded by a
  significant backslash that no collation equates with `#`, so
  `##[` cannot align in comparison space whatever the culture
  ignores between the hashes — the same backslash-insertion idea
  as the runner's own OutputManager, applied to every `#` rather
  than the byte sequence), and every CR/LF-delimited line is
  prefixed `kind-ocp| ` (a bare CR becomes a line break first,
  .NET line semantics, so the prefix lands on exactly the
  runner's lines; the line then starts with a letter, the
  TrimStart is a no-op, and the trimmed line can never start with
  `::`). Stated residual: no collation equates another character
  with `#` or `\`, or treats the prefix's characters as
  ignorable. Tool exit statuses are preserved through the
  wrappers: `ko_run_tool` returns `PIPESTATUS[0]` for log-bound
  runs; `ko_capture_tool` keeps stdout raw and replays captured
  stderr sanitized for runs whose stdout is data (kind-ocp
  list/kubeconfig in the clusters step). Both are errexit-safe —
  a bare call under `set -e` fails the step with the tool's own
  status, a checked call (`||`, `if !`) sees the status and
  decides.
- The install steps pin `GOBIN` to `<RUNNER_TEMP>/kind-ocp-bin`
  and publish that same directory through GITHUB_PATH: an ambient
  `GOBIN` (the calling workflow's, or the runner's) must not
  decide where the binary lands or which one runs. The local gate
  plants an ambient GOBIN around every step and asserts it stays
  empty.
- `clusters` is composed by the action (`jq -c`) from
  `kind-ocp list` (the keys) and `kind-ocp kubeconfig <name>` (the
  paths), with `context` = `kind-<name>` — kind's naming invariant,
  asserted against live clusters by the self-test. Adding `--json`
  to the CLI is a non-goal; the action consumes list's first column
  only, which is its name field by construction.
- `clusters` is emitted after create succeeds and before verify
  runs: a failed verify still leaves it populated for debugging
  steps, and the step's failure is the contract either way.
- Ambient `KIND_OCP_*` is unset in every script that invokes
  kind-ocp: the action's contract is its inputs, not the runner's
  environment. `--config ''` is passed whenever no config input is
  given. `prefix` and `state_root` are always explicit flags (they
  win over any config file); `count` and `profile` are added only
  when the inputs are non-empty, so the config file or the built-in
  defaults govern them.
- No buildx setup step — a deliberate deviation from the roadmap
  sketch. GitHub-hosted ubuntu runners ship the buildx CLI plugin
  preinstalled, and plain `docker build` (which the webhook build,
  `Provisioner.BuildImage`, runs with `--provenance=false` and no
  `--load`) uses the default builder that writes into the daemon
  store. This repo's own integration CI builds the webhook image
  on ubuntu-latest with no buildx setup — the same environment the
  self-test runs in — so a setup step would add a third-party
  action for nothing. (A caller that switches the default builder
  to a docker-container-driver builder changes where `docker
  build` puts images; that is the caller's configuration, not
  something this action needs to manage.)
- Every `run:` script sets `euo pipefail` and quotes every
  expansion; tool exit codes propagate through the log wrappers,
  which return the tool's own status (the sabotage re-run in the
  local gate proves verify's non-zero exit fails the step, and a
  smoke probe proves a tool exiting 3 fails the create step with
  exit 3).
- Third-party actions are SHA-pinned with version comments —
  `actions/setup-go` v7.1.0 inside both composite actions and
  `actions/checkout` v7.0.1 in the self-test, the same commits
  ci.yaml pins; the local gate resolves every pin against
  api.github.com and requires one SHA per repo, so a typo'd or
  drifted pin fails gating locally. `setup-go` runs with
  `cache: false`: the caller need not be a Go project, and keying
  a cache on the caller's go.sum is pointless on an ephemeral
  runner.
- The self-test grants `contents: read`, checks out with
  `persist-credentials: false`, runs dispatch + nightly only (no
  `pull_request`, never `pull_request_target`), and sets an explicit
  timeout. Its assertions avoid two `set -e` traps: the
  credential-absence and leftover-container checks use explicit
  failing branches (`! grep` never fails a step under `set -e`),
  and the container check captures Docker's listing first so a
  Docker failure stays fatal, matching on the literal prefix plus
  `-` instead of a `[0-9]+` pattern basic grep cannot express. Its
  post-delete assertions run only when the delete step itself
  succeeded, so a failed delete is reported as itself, not as a
  confusing assertion failure.
- Local gating cannot prove Linux-runner behavior; the handoff's
  final step dispatches the self-test remotely and requires green.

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

## 9. Pins-staleness CI job — design record

The §7 roadmap item as built. The tool is `tools/check-pins`
(`make check-pins`): one advisory weekly report that classifies every
pinned external input current, drifted, or excluded-with-reason —
unknown on upstream trouble, never drift — and exits 0 on any
complete report, non-zero only on structural failure. The workflow
stages at `tools/check-pins/workflow.yaml` because `.github/` is
protected for the automated sessions that develop this repository;
the authorized-session move (a pure `git mv` to
`.github/workflows/pins-stale.yaml`, then one dispatched
verification run) is recorded in `tools/check-pins/MOVE.md`, removed
once it lands. Until the move the workflow runs nothing — zero
production risk while staged.

The workflow's contract, held by a no-network test
(workflow_test.go) against the repository's real ci.yaml, read at
test time the way actionpins_test.go reads the real consumer
actions: one job on ubuntu-latest; weekly schedule (`23 4 * * 3`,
Wednesdays 04:23 UTC — a literal minute that never shares ci.yaml's
nightly 04:17 slot) plus workflow_dispatch with no inputs and no
push or pull_request trigger; `permissions: contents: read` at the
workflow level and no job-level grant; checkout and setup-go at
ci.yaml's exact SHA pins, byte-equal including the version comments,
with persist-credentials false and go-version-file go.mod — no other
action, and deliberately no golangci-lint-action (this job is not a
lint gate); one run step, `make check-pins`; a 20-minute timeout,
above the tool's own 15-minute run budget so a worst-case run
completes with unknown results instead of being killed mid-report;
no secret referenced anywhere; and nothing that names the file's own
location, so the authorized move is a pure `git mv` with no content
edit — the test resolves the workflow at either known path and fails
when both or neither exists, so the move session edits no test. A
mutation table in the same test breaks every asserted invariant of
a small fixed fixture — the real document's shape, checked against
fixture ci.yaml facts — and requires the check to refuse each break
naming the invariant it broke: a changed SHA or version comment, a
dropped, sub-floor, or non-integer timeout (the field decodes as a
raw scalar whose type is asserted, because yaml.v3 coerces `20.5`
into an int field as 20, no error), a wildcarded, colliding, or
zero-padded minute (disjointness compares parsed minute numbers, so
`017` cannot sneak past `17`), an added trigger, input, permission
grant, action, secret, or staged path. The breaks anchor to the
fixture's constant text, never to the live files' current spellings,
so valid maintenance edits of the real workflow — a timeout
increase, a coordinated action-pin bump alongside ci.yaml — leave
the table green; the contract test above stays the one comparison
against the real files.

Per-source choices, as built (one report entry each):

- **openshift/api** — the Cincinnati update graph's stable-<minor>
  channel (trackedStableChannel, currently stable-5.0) names the
  newest stable payload; the payload's image-references resolve its
  openshift/api component commit for exact provenance — never
  `release-X.Y` branch heads, which are not stable releases, and
  never candidate or fast channels. On a commit difference the 33
  consumed CRD manifests' content is compared, and only a manifest
  whose bytes differ is drift — bare commit movement is noise.
- **kind node image and library** — the compatible
  kubernetes-sigs/kind release's own notes, never Docker Hub's
  newest tag; the kind library (go.mod) is tracked in the same entry
  because the two pins bump together. Two drift kinds: the pinned
  node-image tag resolving to a different digest, and a newer kind
  release.
- **OLM release and its configmap registry image** — the pinned
  release's two manifest assets re-fetched and hashed against the
  reviewed digest table (release assets are mutable; a body that
  does not decode as the release's manifests is an unknown, never a
  digest change), plus the newest OLM release from the GitHub
  listing. The configmap registry image is tracked with its release:
  the version signal is the release's go.mod at the tag — never
  quay.io tag listings, which answer "what is the newest tag", not
  the question being asked — and the digest signal is the same-tag
  rule on the pinned tag's manifest. A version mismatch between the
  release's go.mod and the pinned image's tag is its own drift kind,
  distinct from a newer release.
- **StackRox charts (example)** — charts.stackrox.io/index.yaml, the
  same document the bump procedure names: the index's digest for the
  pinned version against the recorded SHA-256 (same-version digest
  change) and the newest chart version; the tarballs are never
  fetched. Both charts must stay on one appVersion.
- **CO-proof Quay image pins** — same-tag digest change only,
  through the quay.io registry API (the anonymous token handshake
  where redhat-user-workloads requires it; the tool holds no
  credentials): the four pins ride `:master` development feeds,
  which have no "newer release" concept — movement is the digest
  change. One unreadable pin makes the whole entry unknown: an
  incomplete comparison never classifies.
- **CO-proof crane** — the newest stable go-containerregistry
  release from the GitHub releases listing, the same bounded paged
  walk as kind, with the listing base derived from the pinned
  module's own repository so a pin moved elsewhere refuses
  structurally instead of silently comparing against the wrong
  upstream. The pin is a module version with no same-tag concept:
  the signal is newer release only.

Decisions beyond the sources:

- The opm server image is EXCLUDED, not checked. Live probe
  2026-11-28: the ghcr.io complianceascode/compliance-operator-catalog
  repository's tags/list answers `latest` plus per-commit
  `sha-<40-hex>` tags only. No stable upstream tag exists, so no
  same-tag comparison is possible (a CI development feed, the bundle
  image's family), and a comparison against `latest` or a `sha-*`
  tag would move on every upstream push — noise, not signal. The
  recorded reason is enforced in inventory.go ("CO proof catalog
  server image"), and the digest is re-derived when the CO-proof
  pins bump (make pin-compliance-catalog).
- The release-metadata transport is the GitHub releases API (JSON),
  not the Atom feed, for every release-listing source (kind, OLM,
  crane): the API exposes the release body as data, and the bounded
  client already implements GitHub's rate-limit conventions (403/429
  with Retry-After or the X-RateLimit pair). Unauthenticated use —
  dozens of requests weekly — stays well under the rate limits.
- The future issue-write policy, verbatim from the roadmap: "issue
  writes only once the signal proves useful, one fixed serialized
  issue, edited only on material change, never closed on partial
  results". Not built: the job is check-only, and the report's log
  output is already inert against both runner workflow-command
  parsers (the renderer escapes every control character and doubles
  every `#`).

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

## 10. Strimzi operator starter — design record

Grounded decisions for the increments above. Live-probe dates inline;
every claim was read from the named source, not assumed.

### The bundle source and its pins

- The OperatorHub community feed is the bundle source, exactly as the
  roadmap's "pinned community catalog" asks: the operatorhub.io
  catalog (the `operatorhubio-catalog` CatalogSource the olm layer
  drops; sqlite-backed at `quay.io/operatorhubio/catalog`) references
  every strimzi-kafka-operator bundle by digest under
  `quay.io/operatorhubio/strimzi-kafka-operator`. Pinned:
  v1.3.2, `@sha256:85796fd7…` (the `strimzi-1.x` default channel's
  head, live-probed 2026-11-30; community-operators committed the
  1.3.2 entry 2026-11-20 — a real catalog entry ahead of Strimzi's
  own GitHub release listing, whose newest is 1.3.1). The pin is the
  bundle's digest as the catalog itself records it, so what the
  example commits is what OperatorHub ships.
- The bundle image is a single-platform (linux/amd64) Docker v2
  manifest, not a manifest list — measured 2026-11-30. This deviates
  from the CO proof's bundle extraction, which requires byte-identical
  `/manifests` across linux/amd64 and linux/arm64, and the deviation
  is deliberate: the bundle image is a content source the
  regeneration tool reads (never executed on any cluster), its
  `/manifests` are platform-independent YAML, and the tool
  hash-verifies its manifest against the pin before pulling the exact
  pinned digest. What must run everywhere is verified the CO-proof
  way: every image the CSV carries plus the catalog server image is a
  manifest list carrying linux/amd64 and linux/arm64 (all ten
  measured multi-arch, 2026-11-30), so the Apple-Silicon live gate is
  itself an arm64 proof.
- The OperatorHub strimzi bundle already pins every image by digest:
  `relatedImages` and the operator Deployment's `STRIMZI_KAFKA_IMAGES`
  / `STRIMZI_KAFKA_CONNECT_IMAGES` /
  `STRIMZI_KAFKA_MIRROR_MAKER_2_IMAGES` / `STRIMZI_DEFAULT_*` env
  values all carry `@sha256:` references (the CO-proof pattern's
  rewrite table has nothing to rewrite). The example's assembly keeps
  the other half of the CO proof's determinism contract: the refusal
  that fails the run before anything is applied when any CSV image
  reference is not an immutable digest, extended to the
  STRIMZI_*_IMAGES env shapes.
- One shared CSV validator (examples/strimzi/catalog,
  `ValidateManifests`) serves the assembly and the regeneration tool,
  so the committed content, the tool's output, and the pin table
  cannot drift apart (review round, 2026-11-30). It validates every
  token of a recognized image env — a `version=reference` pair's
  reference, or the whole value of a single-image env — instead of
  guessing from punctuation: a reference whose digest was stripped
  carries no `:` and used to slip past the extraction silently. The
  recognized names are OLM's `RELATED_IMAGE_*`, the Strimzi
  `STRIMZI_*IMAGE[S]` envs, and `STRIMZI_DEFAULT_MAVEN_BUILDER` (the
  one image-carrying Strimzi env whose name ends in neither, read
  from the pinned CSV; `relatedImages` also carries it). The
  deployment's init containers are read as well as its containers,
  and the validator refuses a CSV whose STRIMZI_KAFKA_IMAGES map does
  not carry the pin table's Kafka version and image pair. A
  recognized image env must also hold its references as a nonempty
  literal (second review round, 2026-11-30): an env that resolves its
  value through `valueFrom`, or carries an empty or whitespace-only
  value the tokenizer reads no tokens from, changes what the cluster
  runs with no pin vouching for it, so both are refusals naming the
  env. Non-image envs keep their `valueFrom` — the committed CSV's
  STRIMZI_NAMESPACE and friends read run-time fields through
  fieldRefs. The map envs are parsed with the delimiters the Strimzi
  operator itself uses (security round, 2026-11-30): `Util.parseMap`
  tokenizes the `STRIMZI_*_IMAGES` envs on commas and whitespace
  alike and splits each record at its first `=`, so the validator
  splits on exactly that set and validates every record
  independently, while the digest rule refuses the delimiters
  themselves (comma, equals — both illegal in a repository name)
  inside a reference: a comma-joined value whose first record floated
  while its last carried the digest used to pass validation as one
  combined literal while Strimzi's own map held the floating operand.
  Single-image env values are validated as whole references, never
  cut at `=` — the operands read those values whole, so
  `version=reference` syntax there would run a string the digest rule
  never saw.
- The manifest-list verification a pin must pass is structural, not
  label-deep (review round, 2026-11-30): the fetched manifest must
  carry an OCI index or Docker manifest list media type, and every
  child entry a well-formed image descriptor (a sha256 digest and a
  concrete-manifest or nested-index media type), before the platform
  coverage counts. A JSON document with two platform labels and no
  image descriptors used to meet the check. The structure rule was
  completed in the second review round (2026-11-30): the list must
  declare schemaVersion 2 and every entry a positive size — the
  required fields of both index shapes — and a required platform
  counts only when a concrete image manifest carries it: a
  platform-labeled nested index names no image itself and no longer
  passes as coverage (nested indexes remain legal as extra entries).
  Grounded: quay.io serves the strimzi images as OCI indexes and the
  CO images as Docker manifest lists, both with top-level media types
  and concrete children (measured 2026-11-30), so the structural
  requirement costs nothing real — both live regeneration targets
  produced byte-identical output under the completed check.
- The pinned-crane read path — the private workspace, the isolated
  credential environment, the hash-bound registry reads, the
  structural manifest-list verification, the pull-then-export bundle
  extraction, and the committed-manifest writer — lives in
  internal/crane, shared by pin-compliance-catalog and
  pin-strimzi-catalog (review round, 2026-11-30; the strimzi tool had
  copied the compliance tool's implementation whole). The two tools
  keep their own bundle policies: the CO proof's multi-platform
  compare-and-rewrite against the Strimzi tool's single-platform
  verbatim commit.
- The bundle's CSV carries no nodeSelector and no tolerations (the
  scope watch item, resolved: nothing assumes worker nodes, and the
  single control-plane node with the empty master label schedules
  it).

### The catalog server

- The catalog server image is `quay.io/operator-framework/opm:v1.73.0`
  (digest-pinned), the operator-registry release the pinned OLM
  release's own configmap-registry image rides (`v1.73.0` in
  `DefaultConfigmapRegistryImage`). The configmap-operator-registry
  image itself publishes no arm64 build (the olm layer's recorded
  finding), while the plain opm image is multi-arch (amd64, arm64,
  ppc64le, s390x — measured 2026-11-30) and carries `/usr/bin/opm`,
  `/usr/bin/grpc_health_probe`, and busybox `cat`/`sh` under
  `/busybox` with a non-root USER 1001: one image serves the catalog's
  single served file, its ConfigMap delivery, and the gRPC health
  probe.
- The assembled file-based catalog measures 605,061 bytes against the
  pinned bundle (2026-11-30: the bundle's 14 manifests, 889 KB of
  YAML, compact to ~530 KB of canonical JSON before the base64 of the
  `olm.bundle.object` properties) — inside one ConfigMap with ~443 KB
  of headroom, so the delivery keeps the CO proof's exact shape: one
  ConfigMap, one key, subPath-mounted as the single file inside an
  otherwise-empty served directory. The size is pinned by test with a
  64 KiB headroom margin, so a bundle bump that approaches the 1 MiB
  ConfigMap cap fails the bump — the moment to split the delivery —
  instead of failing a run on a cluster.
- The delivery is verifiably bound to the bytes it serves (security
  round, 2026-11-30). The ConfigMap is `immutable: true`, so its data
  can never change under a running server — a changed catalog can
  only arrive as a new object, never as an in-place relabel of the
  one a running server snapshotted — and the catalog server pod's
  immutable spec carries the assembled stream's SHA-256
  (`KIND_OCP_CATALOG_SHA256`), bound at creation and uneditable
  after. The install's binding gate reads both, through the
  preflight's budget, before anything is applied: a reused pod whose
  identity is absent or foreign, a mutable ConfigMap, different
  bytes, or a pod whose ConfigMap is gone is refused with the one
  remedy that is always safe — delete and re-create — and a refusal
  applies nothing at all. The gate closes the gap the CSV-name tie
  could not: a same-version bundle respin keeps the CSV and
  Deployment names every wait checks, and a subPath mount is a
  snapshot the kubelet never refreshes, so without the gate a re-run
  could re-apply new bytes under a Ready old server and report the
  old install as converged (the finding's exact shape — reproduced
  hermetically: with the gate compiled out, a Ready pod staged from
  respin bytes over an immutable respin ConfigMap, beside a resolved
  Subscription, a Succeeded same-named CSV, and a rolled-out
  same-named Deployment, installs "successfully").

- The delivery's both-absent shape — catalog pod and ConfigMap both
  gone — is settled by the install's own OLM objects, not by the
  catalog pair (review round, 2026-11-30). That shape is a fresh
  cluster, and also a cluster whose catalog was deleted out from
  under a live install: the Subscription stays resolved, the CSV
  Succeeded, the Deployment rolled out, and every later wait would
  be satisfied by the old objects on names alone — a run that staged
  a fresh catalog beside them would report the old install as
  converged. The gate therefore reads the Subscription this example
  renders and the CSV the committed catalog publishes — exactly the
  objects a surviving install leaves behind — before allowing the
  fresh-install shape, and either one existing is the
  delete-and-recreate refusal: an install whose catalog is gone can
  no longer be traced to the bytes it resolved from, and no upgrade
  mechanism is built to re-bind it. Both absent is the fresh install
  and passes; the namespaces, CatalogSource, Service, and
  OperatorGroup a half-cleaned cluster still carries are converged by
  the applies and prove nothing either way, and a foreign-named CSV
  beside a fresh install is not adoption — the run's CSV is created
  by OLM from this run's catalog, and the resolution wait already
  refuses a Subscription resolved to any other name. Hermetic proof:
  the both-absent refusals (Subscription surviving; only the CSV
  surviving, a half-cleaned cluster) apply nothing, and the
  fresh-cluster world drives through staging and the install applies
  to the resolution wait with every gate read recorded before the
  first apply; with the surviving-install read compiled out, the
  Subscription-surviving world — whose re-created server the fake
  reports Ready post-apply — installs successfully, the exact false
  success the read refuses. Live proof 2026-11-30, on the converged
  two-cluster prefix: cluster 2's catalog pod and ConfigMap deleted
  under the surviving install, the run refused on cluster 2 naming
  the Subscription with every resourceVersion unchanged (nothing
  applied) and exit 1; deleting the Subscription and CSV (OLM
  garbage-collects the Deployment with it) put the cluster into the
  fresh shape, and the next run passed the gate, reinstalled, and
  converged (exit 0), leaving the delivery bound again on both
  clusters with a no-op re-run in 7.9 s.

### The OLM install (increment 2)

- The operator namespace is `strimzi`, OwnNamespace mode: the
  OperatorGroup, Subscription, and CSV live where the example's Kafka
  workloads will land, and the CSV's STRIMZI_NAMESPACE (which reads
  `olm.targetNamespaces` through a fieldRef) then watches exactly the
  namespace the example shapes. The install's field manager is its
  own (`kind-ocp/strimzi-example`), distinct from every layer's, so
  its applies own exactly the fields they render.
- The catalog server pod is the CO proof's shape with its binaries
  addressed by absolute path: the pinned opm image carries
  `/usr/bin/opm` and `/usr/bin/grpc_health_probe` (read from the
  image, live-probed 2026-11-30), so the pod's command and probe name
  them exactly rather than trusting a PATH. `opm serve` needs no
  `--cache-dir` in v1.73.0 (the flag's own help: "if set, sync and
  persist server cache directory" — unset, the file-based catalog is
  served from memory), so the pod needs no writable cache volume.
- The Subscription resolution wait is tied to the committed catalog's
  own CSV name, with no fallback. The CO proof's fallback exists for
  an upstream catalog whose channel head named a CSV the catalog
  never created; this catalog is self-assembled — its single channel
  entry names exactly the CSV the assembly embeds — so the wait
  requires `status.currentCSV` to name exactly that CSV and requires
  the named CSV to exist (OLM sets `currentCSV` when it resolves,
  then creates the CSV, so both orders of arrival are waited
  through). A `currentCSV` naming any other CSV — a leftover install
  from another bundle on a reused cluster, or an assembly defect —
  fails the wait naming both names rather than installing something
  adjacent (review round, 2026-11-30: the earlier wait accepted any
  existing `currentCSV`, so a reused cluster with a different
  Succeeded CSV and a leftover ready Deployment could satisfy the
  install from objects the committed content never named).
- The rollout wait polls Deployment names derived from the validated
  CSV's install strategy, never a hardcoded name: OLM creates the
  CSV's deployments under their CSV-declared names, which carry the
  operator version with dashes (`strimzi-cluster-operator-v1.3.2`
  today, where the CSV itself is
  `strimzi-cluster-operator.v1.3.2`), so a hardcoded name would break
  on every bundle bump. An install whose CSV declares no deployments,
  or one with an empty name, is refused before the cluster is
  touched. One assembly (`catalog.Assemble`) serves the whole
  install — the stream the server delivers, the CSV identity the
  resolution wait requires, and the Deployment names the rollout wait
  polls — so the delivery and the waits cannot drift apart.
- A pin bump is delete-and-recreate, not an in-place upgrade, and the
  delivery enforces it from three sides: the ConfigMap is immutable
  (an apply with changed bytes is refused by the API server, never a
  silent relabel), the binding gate refuses a reused server it cannot
  bind to the new bytes, and the resolution wait refuses a
  Subscription that resolved a different CSV name. The security round
  completed the earlier construction argument (2026-11-30): the
  CSV-name tie alone refuses only a bump that changes the CSV's name
  — a same-version respin keeps every name the waits check, which is
  exactly the gap the binding gate closes. A bumped pin therefore
  wants `kind-ocp delete` and a fresh run; the regeneration
  instructions in the pins package and the tool say so, and no
  in-place upgrade support exists or is planned.
- The recipe's cluster driving goes through the public kindocp façade
  — `config.Resolve` with an empty Env (no ambient config can change
  what it deploys; the full profile is the package default it
  resolves), `kindocp.New`/`Create`/`Kubeconfig`, with reuse as the
  façade's own reconcile — while the install itself reuses
  internal/kube's hardened client, apply, and wait machinery, the
  stackrox example's precedent (it imports internal/fscheck for the
  credential workspace): reimplementing redirect-refusing clients,
  server-side apply, and deadline-correct polls inside the example
  would duplicate hardened code the module already tests. The
  per-cluster installs are sequential (the stackrox Sensor-loop
  shape), so a failure's attribution — cluster, phase, cause — stays
  trivial and the clusters stay in place.
- The example's `--count` carries kind-ocp's own default
  (`config.DefaultCount`) rather than a zero sentinel, so it always
  overlays and an explicit `--count 0` is a real zero the ≥2 guard
  refuses — the same strictness the product CLI gets from reading
  flag presence (review round, 2026-11-30: a zero sentinel silently
  turned an explicit `--count 0` into the default 2 and deployed two
  full clusters). The example's shell-quoting for printed commands
  reuses `internal/shell.Quote` rather than a local reimplementation.
- Live proof 2026-11-30, on a verified full-profile two-cluster
  prefix (arm64 — the Apple-Silicon gate): first run staged the
  catalog server (pod Ready in ~15s per cluster), resolved the
  Subscription, drove the CSV to Succeeded and the Deployment to 1/1
  on both clusters, with the operator pod running the pinned
  `quay.io/strimzi/operator@sha256:…` digest; the CatalogSource's
  connectionState reported READY (OLM's catalog-operator connected
  through the `olm.catalogSource`-labeled pod). A second run
  converged in 9.8s wall clock: every apply a no-op, every wait
  already satisfied.
- Security-round live proof 2026-11-30 (same machine and prefix,
  binary rebuilt from the remedy): run against the clusters the
  pre-remedy code had installed, the gate refused before any apply —
  the pod carried no identity — with the delete-and-recreate
  diagnostic; after delete, create, and a fresh install the delivery
  measured bound on both clusters (immutable ConfigMap; the sha256
  of the served catalog.json equal to the pod's identity env,
  c1c4617f…); a re-run converged in 9.4s with identical
  resourceVersions and pod UID (no-op applies, no pod recreation); a
  sabotaged cluster-2 ConfigMap recreated with different bytes under
  the still-Ready old pod — Subscription resolved, CSV Succeeded,
  Deployment 1/1, every pre-remedy wait satisfiable — was refused
  naming the different bytes with nothing applied, while the API
  server separately refused patching the immutable ConfigMap
  ("field is immutable when `immutable` is set"); a pod left without
  its ConfigMap was refused by that branch's own diagnostic; and
  deleting the sabotaged pod and ConfigMap let the next run converge
  the delivery again (both recreated, identity restored, every wait
  satisfied, exit 0).

- Security round 2026-12-01 (the Subscription-config round, on
  870b1a3): the review found the one field that bypasses every pin
  the install's waits check. The recipe's Subscription renders no
  spec.config, so its server-side apply never owns one — and a field
  another manager left on the live Subscription survives every
  re-apply. The pinned OLM v0.46.0 injects a Subscription config into
  the operator Deployment it renders (pkg/controller/operators/olm/
  overrides: env merged into every container, new values replacing
  the CSV's by name; a Subscription change requeues the installed
  CSV, whose deployment-spec-hash check re-renders the Deployment),
  and the Strimzi image maps are env values — so a retained
  spec.config could make the operator run images the committed
  catalog never vouched for while the CSV-name, phase, and rollout
  waits all reported the committed names. Two gates close it. Before
  any apply, the install reads the live Subscription and refuses a
  retained spec.config — presence only, an empty stanza like a filled
  one — reporting the object and the field and never the config's
  contents (another manager's, possibly credential-bearing: a proxy
  env); the remedy is the workload gate's (remove it in place and
  re-run, or a clean demo cluster), and the refusal records that OLM
  re-renders the operator Deployment once the field is gone. The
  rollout wait then proves the effective env: it requires the
  Deployment to be rolled out AND to carry exactly the env the
  committed CSV declares for its containers — the declared entries
  plus OLM's fixed OPERATOR_CONDITION_NAME addition (the pinned OLM
  injects env into containers only, never init containers, so init
  containers are compared against the declaration alone) — because a
  config injected earlier whose spec.config was then removed stays on
  the Deployment until OLM's next CSV reconcile re-renders it away,
  and a rollout-only wait would report that cluster converged.
  Folding the comparison into the wait covers the revert window the
  way the Kafka wait covers the operator's status-write window: the
  wait holds until OLM's re-render rolls the injection away, and
  fails at its own bound naming the env that never left — the
  container and the env name, never the value. The comparison
  normalizes the one apiserver defaulting inside an env entry (a
  fieldRef's apiVersion, defaulted to v1 where the CSV's declaration
  omits it) so entries equal under defaulting compare equal;
  everything else must match exactly, including every declared
  value. The declared env reaches the proof through the same single
  assembly everything else reads: the shared validator's Validated
  now carries each deployment's declared containers and env (the raw
  valueFrom included), and checkDeployments refuses a CSV whose
  deployments would give the proof nothing to compare (no
  deployments, a nameless deployment, a deployment with no
  containers, a nameless container).
  Hermetic proof: the retained-config regression stages a benign
  override (a foreign env name and value) on a Subscription whose
  catalog pair binds — the refusal names the object and spec.config,
  never the override's contents, and applies nothing; an empty config
  stanza is refused the same way. The removal-window regression
  stages the injected env on the Deployment itself with no
  Subscription config — an extra env, and the finding's own shape, a
  replaced STRIMZI_KAFKA_IMAGES value — and the install fails at the
  rollout bound naming the env, never the value. Both regressions
  were proven to bite by mutation: with the config gate compiled out,
  the retained-config world installs successfully; with the env
  comparison compiled out, the injected-env world installs
  successfully.
  Live proof 2026-12-01, on the converged default prefix (arm64): the
  gated binary's runs converged (exit 0, 33 s) with the rollout env
  proof passing against both live operator Deployments and a fresh
  cross-cluster proof. A benign spec.config (env
  QA_BENIGN_PROBE=qa-sentinel-value) merge-patched onto cluster 2's
  live Subscription under a foreign field manager was refused before
  any apply — exit 1 on cluster 2 after cluster 1's install passed,
  naming the Subscription, spec.config, the replace-by-name
  mechanism, and the in-place remedy, with the override's contents
  absent from the log and every resourceVersion and the example's
  managedFields times unchanged — while the OLM controller itself
  injected the probe env onto the operator Deployment, the mechanism
  observed live. The remedy's own path — the field removed in place
  by a JSON patch — had OLM re-render the injection away within ~1 s
  (its hash check), and the next run converged (exit 0, 33 s) holding
  its rollout wait through the operator's revert roll. The removal
  window itself was staged with OLM suspended on cluster 2 after the
  run's own reconcile had passed (the reconcile re-applies the olm
  layer, so a suspension staged before a run does not survive it —
  the first two attempts converged exactly that way, OLM restored and
  the injection re-rendered within seconds): an env injected directly
  onto the operator Deployment with no Subscription config passed
  every gate and every name-keyed wait and was refused by the env
  proof alone — exit 1 at the wait's full 10 m bound, naming the
  container and the env, never the value. Restoring OLM (and one
  CSV-annotation nudge to trigger its sync) reverted the injection,
  and the final run converged behind the revert (exit 0, 33 s) with
  another fresh cross-cluster proof.

- Review round 2026-12-01 (on 3ada81b): the review found the proof's
  scope one field short. The pinned OLM v0.46.0's deployment
  initializer injects a Subscription config's envFrom sources,
  volumes, and volume mounts into the operator Deployment
  independently of its env (read from the initializer and its inject
  package: each field merges on its own — envFrom appended per
  container, volumes replaced by name at pod level, mounts replaced by
  name per container), so with spec.config gone a rolled-out
  Deployment carrying a stale envFrom source or a replaced volume
  passed the env proof: a volume replaces the operator's mounted
  inputs without touching any image map or Deployment image. The proof
  now covers the runtime inputs whole — the pod spec's volumes and
  every container's env, envFrom, and volumeMounts — and the
  comparison went typed end to end: the CSV's deployment spec parses
  through the Kubernetes YAML utilities into `appsv1.DeploymentSpec`
  (sigs.k8s.io/yaml, promoted from an indirect dependency; the
  validator, the proof, and the test fixtures share the one typed
  declaration), the live entries compare directly and in order
  (`apiequality.Semantic` per entry — the pinned OLM preserves the
  CSV's entry order and appends its OPERATOR_CONDITION_NAME after the
  CSV's own env, its merge modeled exactly, into containers only),
  and the expected side carries the apiserver's defaulting for the
  compared fields, the set read from the k8s v1.36 defaults the
  clusters run and observed on the live operator Deployments: a
  fieldRef's apiVersion defaults to v1 (four declared env entries omit
  it), a secret/configMap/projected/downwardAPI volume's defaultMode
  defaults to 420 (the committed CSV's co-config-volume omits it), a
  projected serviceAccountToken's expirationSeconds defaults to 3600
  (the committed CSV's kube-api-access omits it), and a volume naming
  no source defaults to an emptyDir. A field the apiserver defaults
  beyond that set makes a converged Deployment differ, which fails the
  wait closed — named, never silently forgiven. The observation names
  the field, the container, and the entry's name, never the contents,
  and now carries the in-place remedy the spec.config refusal has
  (review P2): an injection from a removed Subscription config is
  re-rendered away by OLM's next CSV reconcile and the wait holds that
  window, while a field injected directly onto the Deployment can
  survive that reconcile — OLM's ordinary loop compares the spec-hash
  label it wrote with the spec it would render, never with the live
  object — though OLM's reinstall path (taken when it observes the
  Deployment without minimum availability) re-renders the Deployment
  and the injection with it; when the field persists, its own manager
  must remove it in place.
  Hermetic proof: four new regressions stage the removal window with
  no spec.config anywhere, matching env and rollout status — an
  envFrom source the CSV does not declare, a volume the CSV does not
  declare, a replaced volume under a declared name, and a volume mount
  the CSV does not declare — each refused naming the field and the
  entry, never the injected contents, each proven to bite by mutation
  (its comparison compiled out alone reproduces a false success); the
  env regressions and the pre-apply gate with its zero-write test are
  unchanged and were mutation-proven again beside them.
  Live proof 2026-12-01, on the converged default prefix (arm64): the
  rebuilt example converged first (exit 0, 30 s) — the typed comparison
  and the defaulting model against the real apiserver, with a fresh
  cross-cluster proof. A secret-referenced volume and an optional
  configMap envFrom, both benign and both injected directly onto
  cluster 2's operator Deployment under a foreign field manager with
  no Subscription config, were each refused at the wait's full 10 m
  bound — exit 1 naming the volume, then (after the volume's removal)
  the envFrom source and its container, never the secret's name or the
  envFrom's prefix, with the Deployment's resourceVersion frozen
  through each bound (the run never writes the object OLM owns) and
  the remedy sentence in each refusal. Each remedy — the field's
  manager removing it in place — converged the next run (exit 0, 25 s
  and 28 s) with fresh cross-cluster proofs, and the final state
  carries no staging residue (the three declared volumes, no envFrom,
  21 env entries, no spec.config, OLM healthy). Two staging mechanics
  observed and worth recording: a pod-template patch whose rollout the
  CSV controller observes mid-flight puts the CSV through Installing
  and OLM's installer re-renders the Deployment — with the CSV's
  deployment strategy Recreate at one replica, every pod-template
  patch dips the Deployment's availability while OLM runs, so a patch
  beside a running OLM is near-deterministically wiped this way (this
  wiped the first volume staging and the first envFrom staging — the
  re-render is the churn's remedy arriving early; the reliable staging
  path is suspend OLM, patch, settle, restore), while a settled
  injection beside a Succeeded CSV survives both steady-state OLM and
  a fresh OLM start
  (the run's own converge is a no-op apply that does not restart OLM);
  and a mid-run staging loses the race on a converged cluster — the
  waits pass in milliseconds, so the injection must be in place before
  the run reads the Deployment (one attempt converged that way, the
  staging landing after the proof had passed; re-staged pre-run, the
  refusal held).

- Review round 2026-12-01 (on ab36f5d): the review held the proof's
  scope, the typed comparison, and the zero-write gate, and asked the
  expected side built once, simpler, and proven independently. The
  expected PodSpec is now built once before the wait polls (it is a
  pure function of the committed declaration; the per-poll rebuild
  and the runtimeInputsObservation wrapper are gone), and the
  construction models exactly the deltas the live Deployments carry
  over the committed CSV — the review compared the committed CSV with
  both live Deployment templates after typed decoding and found four:
  OLM's OPERATOR_CONDITION_NAME env appended after every regular
  container's own entries (the merge's replace-by-name branch is
  unmodeled: the committed CSV declares no such env, and OLM's replace
  swaps the whole EnvVar — value and valueFrom together — so a future
  bundle declaring one fails the wait closed until modeled), an
  omitted env fieldRef's apiVersion defaulted to v1, a configMap
  volume's defaultMode defaulted to 420, and a projected
  serviceAccountToken's expirationSeconds defaulted to 3600. The
  branches no current declaration reaches — a secret, downwardAPI, or
  projected volume's own defaultMode, a downward-API item's fieldRef,
  a source-less volume's emptyDir — are gone together with the
  separate merge/defaulting helpers; every other defaultable field is
  explicit in the committed CSV or absent from it, and a future
  bundle needing a dropped branch fails the wait closed on a
  converged cluster, named. The hermetic fixture's blind spot closed
  with them: fakeDeployment builds the served world through the same
  servedRuntimeInputs the proof's expected side uses, so a regression
  inside the construction moved the world and the expectation
  together and no install case saw it; the new
  TestServedRuntimeInputsCarriesExactlyTheLiveDeltas pins the
  construction with a second, independently written expectation (the
  declaration plus the four deltas as direct typed edits, DeepEqual).
  The mount regression now redirects the path of a declared mount
  instead of appending a mount that names a volume the pod spec does
  not declare — the appended shape is a Deployment the real apiserver
  refuses, so the staged world stays a valid rolled-out Deployment
  and only the mount comparison can refuse it. The remedy's precision
  was fixed with it (review P2, on the acceptance round's live
  observation): a direct Deployment edit can survive OLM's ordinary
  reconcile — the loop compares its own spec-hash label with the spec
  it would render, never the live object — but OLM's reinstall path,
  taken when it observes the Deployment without minimum availability,
  re-renders the Deployment and the edit with it (observed live: a
  direct patch beside a running OLM wiped within ~30 s by a reconcile
  storm); the remedy keeps its advice — when the field persists, its
  manager removes it in place and the run re-runs.
  Hermetic proof: build/vet clean, lint 0 issues, all 32
  test-bearing packages -count=1. The new pin proven to bite by
  mutation: with the configMap defaultMode defaulting dropped from
  servedRuntimeInputs, every TestInstall case still passes — the
  fixture blindness the review named, reproduced — while the pin
  fails naming the diverging field. The redirected mount regression
  proven to bite alone: with the volumeMount comparison compiled out,
  exactly that case reports an unexpected success.
  Live proof 2026-12-01, on the converged default prefix (arm64): the
  rebuilt example converged (exit 0) with the simplified expected side
  passing the rollout wait against both live operator Deployments and
  a fresh cross-cluster proof — the construction still equals what
  the live apiserver serves.

- Security round 2026-12-01 (the catalog-image round, on e035dff):
  two P2 findings, both verified against the pinned OLM v0.46.0's
  source and then live before the fix landed. (1) The CatalogSource
  render carries no spec.image (it serves committed bytes through the
  example's own pod and points spec.address at it), and a server-side
  apply owns exactly the fields its render carries — so an image
  another manager left on the live CatalogSource survives every
  re-apply, and the live CRD has no mutual-exclusion rule to reject
  the pair. The pinned OLM's registry-reconciler factory selects the
  image reconciler for a grpc CatalogSource whenever spec.image is
  nonempty, and that reconciler runs its own registry pod from the
  image — an image this repo never pinned or verified — while
  listing and deleting catalog pods by the olm.catalogSource label
  (pkg/controller/registry/reconciler/{reconciler,grpc}.go), the very
  label the example's serving pod carries against OLM's default-deny
  ingress policy: the retained field does not sit beside the
  example's delivery, it makes OLM delete the delivery's server and
  run unpinned content. OLM's connection code still honors the
  explicit address, so the finding is the unpinned pod execution and
  the label-selected removal, not a claim that resolution follows
  the foreign registry. The gate: before any apply — and first among
  the pre-apply gates, because the wreckage OLM leaves behind (the
  example's server deleted) is what the delivery gates would
  otherwise report as their own finding, naming the symptom instead
  of the cause — the install reads the live CatalogSource and
  refuses a nonempty retained spec.image, reporting the object and
  the field and never the image value (another manager's content).
  Only a nonempty value is refused: the empty string selects the
  address reconciler and changes nothing. (2) The rollout wait's
  typed comparison skipped Container.Image: a settled image-only
  drift — the operator swapped for other code, or the same digest
  under another notation — left every compared field and every
  name-keyed wait unchanged. The comparison now requires every
  regular and init container's image to equal the committed CSV's
  declaration exactly (the apiserver never defaults an image, and
  the pinned CSV declares digest-pinned images), naming the
  container and the field, never the value. The proof round's P3
  landed with them: the readiness gate's consumer capture is bounded
  at 1 MiB (every tool call was already bounded in time; the capture
  now bounds it in memory, so a tool that prints without end cannot
  grow the proof either), a cut capture is refused as an incomplete
  read rather than mistaken for a complete one, and foreign messages
  are counted, never quoted — their contents are arbitrary foreign
  data.
  Hermetic proof: build/vet clean, lint 0 issues, all
  test-bearing packages -count=1, race clean on olm+catalog. Three
  mutations, each proven to bite alone: with the image gate compiled
  out, the retained-image world installs successfully; with the image
  comparison compiled out, the foreign-image fixture reports an
  unexpected success; with the cut check compiled out, the cut read
  is misreported as a foreign-message gap instead of naming the cut.
  The new regressions: the retained-image case (a benign foreign
  image asserted absent from the refusal, zero writes, plus the
  empty-value pass side), the foreign-image rollout case (a
  rolled-out fixture differing only in image), and the capture-bound
  pair (the bounded buffer's contract, and the refused cut read).
  The review round's P2 on the served-inputs pin landed too: the
  expectation is built before the construction runs, and OLM's env
  is named by the literal, so a rename of the shared constant or a
  mutating construction fails the pin.
  Live proof 2026-12-01, on the converged default prefix (arm64):
  the rebuilt example converged first (exit 0) with the image
  comparison passing against both live operator Deployments (the CSV
  declares the same digest string both run) and a fresh cross-cluster
  proof. A benign spec.image merge-patched onto cluster 2's live
  CatalogSource under a foreign field manager reproduced the finding
  whole, observed live: the pinned OLM created its own registry pod
  from the unpinned image and deleted the example's serving pod by
  the olm.catalogSource label, within seconds and with no action by
  the run. The run refused on cluster 2 (exit 1) naming the
  CatalogSource, spec.image, the registry-pod mechanism, and the
  in-place remedy, with the image value absent from the log and no
  staging line for the cluster — nothing applied. The remedy path —
  the field removed in place by a JSON patch, OLM's leftover
  registry pod, ServiceAccount, and two NetworkPolicies deleted —
  converged the next run (exit 0), re-creating the example's serving
  pod through the binding gate's ConfigMap path and restoring the
  pre-staging shape. The image-only drift was staged through the
  recorded path (suspend the CSV controller, patch, settle, restore):
  the operator Deployment's image patched to the same digest under
  the quay.io:443 notation — same bytes, different string, so the
  drifted pod runs and the Deployment stays rolled out — survived a
  fresh OLM start and steady state (resourceVersion frozen, CSV
  Succeeded), and the run refused at the rollout wait's full 10 m
  bound (exit 1) naming the Deployment, the container, and the
  image field with the in-place remedy, the foreign notation absent
  from the log; the pre-fix comparison would have passed that run.
  The in-place remedy — the image patched back to the declared
  string — converged the next run (exit 0) with another fresh
  cross-cluster proof. Two staging mechanics worth recording: the
  quay.io/strimzi/operator repository publishes no plain version tag
  (a :1.3.2 patch never becomes available and OLM's reinstall path
  wipes it), and a JSON merge patch on spec.template.spec.containers
  replaces the list atomically, wiping command and env — the
  image-only drift needs a strategic merge, which patches the one
  container by name.

### Topology decisions (increments 3–4 will carry them)

- Listener auth is PLAINTEXT, the scope's dev's-choice branch: the
  transport is the shared kind Docker network the clusters already
  trust, and the example creates no host-side or cluster-side
  credentials at all (the credential policy satisfied by creating
  none — no work directory exists in this example).
- Cross-cluster transport is a `nodeport`-type listener on cluster 1
  (the roadmap's "over the shared kind network's NodePorts"), with
  `advertisedHost` set at run time to the cluster-1 control-plane
  node's InternalIP on the kind network — the same address the
  stackrox example's Sensors and verify's cross-cluster check use —
  so broker advertisement does not depend on the operator's own
  node-address selection. The target Kafka on clusters 2..N listens
  only internally; MirrorMaker 2 dials cluster 1's bootstrap
  NodePort and its own cluster's bootstrap service.
- The topic is run-unique per run (created by the producer proof pod
  with `--if-not-exists`), so the consumer's comparison is exact —
  exactly this run's messages, nothing from a prior run — and
  re-runs re-prove the gate with their own new messages without
  accumulating state the comparison would have to filter. The entity
  operator (topic/user operators) is not deployed: the example
  shapes no KafkaUser and the topic's lifecycle is the proof's own,
  which keeps one more pod off the kind-scale budget. The absence is
  also pin policy: Strimzi's EntityTopicOperator falls back to the
  floating `quay.io/strimzi/operator:latest` when
  `STRIMZI_DEFAULT_TOPIC_OPERATOR_IMAGE` is absent from the operator
  deployment and a Kafka CR enables the topic operator (read from
  Strimzi's source, `EntityTopicOperator.fromCrd`; security round,
  2026-11-30). The pinned CSV carries that env at a literal digest
  (`quay.io/strimzi/operator@sha256:55460ee2…`, read from the
  committed CSV 2026-11-30), so the floating fallback is a risk a
  future bundle that drops the env would run, not the current
  state — the env is the CSV's content, not a contract this example
  controls. Any future change that enables the entity operator must
  first re-verify that env's literal digest pin in the validated CSV
  — the workload layer carries that refusal.

### The workload layer (increment 3)

- The layer is `examples/strimzi/workload`, the olm package's shape:
  fixed-name objects, one field manager shared with the operator
  layer (`olm.FieldManager` — the example's SSA identity, so its
  applies own exactly the fields its two layers render), bounded
  waits over `internal/kube`'s hardened client and poll machinery,
  and hermetic rendering tests that pin the object contract. Names:
  the source Kafka `source`, the target `target`, the node pool
  `kafka`, MirrorMaker 2 `mirror`, all in the operator namespace.
- The nodeport listener's NodePorts are pinned constants
  (32100 bootstrap, 32101 broker 0), not allocations: the rendering
  stays a pure function of the node address, the targets' MirrorMaker
  2 dial the same port every run, and a re-run applies the same
  bytes. A collision with a dynamically allocated NodePort (verify's
  cross-cluster check, the stackrox example) fails the Service apply
  loudly instead of drifting. `advertisedHost` is the cluster-1
  control-plane node's InternalIP resolved at run time through the
  Kubernetes API (the stackrox example's `controlPlaneNodeAddress`
  shape, re-implemented because that example is a package main),
  IPv4 preferred, IPv6 bracketed; `DeploySource` returns the composed
  bootstrap endpoint so the brokers' advertisement and the targets'
  dial cannot drift apart.
- The Kafka CRs carry `spec.kafka.version` and nothing else the node
  pool owns: the 1.x API moved pod shaping (replicas, storage,
  resources, JVM options) onto `KafkaNodePool` — `spec.kafka` has no
  replicas or storage fields at all — so the kind-scale requests
  (250m CPU, 1Gi memory) and heap (512m) live on the pool, KRaft
  combined mode (`roles: [controller, broker]`, one replica,
  ephemeral storage). The Kafka CR's config pins every replication
  factor to 1: a single-broker cluster cannot satisfy Kafka's
  defaults. The same config bounds
  `max.decompressed.message.bytes` at 10 MiB (security round,
  2026-12-01): Kafka 4.3.2 validates a record's declared decompressed
  size against the limit before allocating (CVE-2026-114349), but the
  limit defaults to an effectively unlimited 2147483639 (~2 GiB), so
  Apache's guidance is to set it — upgrading alone does not protect a
  broker. The operator applies the key dynamically (observed live
  2026-12-01: the effective broker config carries 10485760 as a
  DYNAMIC_DEFAULT_BROKER_CONFIG override, and no broker rolls), so
  the bound is live on both brokers the moment the run's apply
  lands — defense in depth beside the documented PLAINTEXT trust
  boundary, not a replacement for it. Observed live: the broker pod
  ran the pinned `strimizipins.KafkaImage` digest through the
  operator's STRIMZI_KAFKA_IMAGES map with the pool's requests and
  `-Xms512m -Xmx512m`.
- The KafkaNodePool status carries no conditions at all (observed
  live: `conditions: []`, with replicas, nodeIds, clusterId,
  observedGeneration, labelSelector), and a pool-only change never
  touches the Kafka CR: a live heap change on cluster 2's pool left
  the target Kafka CR at generation 1, `Ready=True`, throughout the
  roll — the Kafka CR's Ready alone cannot gate a pool change. The
  1.x operator runs a pool's brokers through a StrimziPodSet
  (`core.strimzi.io/v1`, named `<cluster>-<pool>`, owned by the
  pool), whose status carries `observedGeneration`, `pods`,
  `currentPods` ("pods … that have the current revision", per the
  CRD), and `readyPods` — but no ordering of those status reads
  closes the window a pool-only change opens: the operator's
  KafkaReconciler writes the pool's status (updateNodePoolStatuses,
  observedGeneration among it, through updateStatusAsync) and awaits
  that write before it reconciles the listeners, re-renders the pod
  set, rolls, and waits for podsReady — read in the bytecode of the
  pinned operator image (the reconcile chain composes
  updateNodePoolStatuses at lambda 12, listeners 13, podSet 18,
  rollingUpdate 19, podsReady 20). In the window between the pool's
  status write and the pod set's re-render, every status is green and
  stale at once: the Kafka CR `Ready=True` at its generation, the
  pool observed at its new generation, and the pod set still at its
  previous generation with `pods`=`currentPods`=`readyPods`=1 — while
  the old broker keeps serving the previous settings. The Kafka wait
  therefore reads a fourth thing per poll, the running brokers
  themselves: it lists the pool's pods by the label selector the
  pool's status reports and requires exactly `spec.replicas` of them,
  each Ready, each running the JVM heap and resource requests the
  pool object the run rendered pins — the kafka container's
  `KAFKA_HEAP_OPTS` (observed live: the rendered `{"-Xms": "512m",
  "-Xmx": "512m"}` ran as `-Xms512m -Xmx512m`) and its resource
  quantities, compared as quantities so a value's spelling cannot
  fake a match. The rendered pool is the comparison's source of
  truth, never the live pool: the pins are what this run applied, so
  a live-pool field the run does not render cannot hold the wait (an
  independently managed resource limit is valid per the CRD's
  integer-or-string quantities and unread), while a live pool drifted
  from the render after the apply still does — the wait serves this
  run's deployment. The direct read covers exactly the settings it
  compares, heap and requests; for other pool settings (storage,
  roles) the pod set's counts are the gate once the operator has
  re-rendered the pod set — before that re-render the counts still
  describe the previous revision and speak for no field. The reverse
  holds too: a ready broker already running the rendered settings
  satisfies the read with no roll demanded, so a pool change that
  renders what the broker already runs never waits for a roll.
  The live trace of the heap change pins the other holds:
  `currentPods=0` while the old broker kept serving (`readyPods=1`),
  the pod recreated with the new heap and `readyPods=0` for ~18 s,
  then all counts current — the Kafka CR stayed `Ready=True` the
  whole time. The MirrorMaker 2 wait stays on its CR alone: it owns
  no pools. Single broker + ephemeral storage produce Warning
  conditions beside Ready (Strimzi's own notice that a restart loses
  messages) — expected for a disposable demo, and the readiness
  signal is Ready, not Warnings.
- MirrorMaker 2's Connect version is the pins package's Kafka
  version, resolved through the CSV's pinned
  STRIMZI_KAFKA_MIRROR_MAKER_2_IMAGES map (observed live: the MM2 pod
  ran the same pinned digest as the brokers) — the operator errors on
  an unmapped version rather than floating, so a version-pin drift
  fails loudly at the Ready wait — probed live: an MM2 CR with
  version 9.9.9 went NotReady with InvalidResourceException ("Kafka
  version 9.9.9 is not supported. Supported versions are: 4.2.0,
  4.2.1, 4.2.2, 4.3.0, 4.3.1, 4.3.2.") and no pod created. Its internal topics live on its own
  single-broker target at replication factor 1 (the Connect worker's
  three storage topics through `spec.target.config`, the mirrored
  topics and the offset-syncs topic through the source connector's
  config), with the offset-syncs topic pinned to
  `offset-syncs.topic.location: target`: Kafka's default writes it on
  the source cluster named for the target alias
  (`mm2-offset-syncs.target.internal`, observed live on cluster 1),
  which every target's connector would share at N>2 even though
  their target offsets are independent — on its own target each
  connector keeps its own. The source connector's topic refresh is
  10 s because the readiness gate's run-unique topic is created
  after the workload is Ready — the operator's default (600 s) would
  make the gate wait ten minutes for a topic the connector can
  discover in seconds.
- The refused-spec-field table is one source of truth for the
  adoption gate and the render invariant (security round,
  2026-11-30; extended by its review rounds below). Its set was read
  from the committed CRDs, not memory: the
  Kafka CRD accepts `spec.kafka.image` and
  `spec.kafka.brokerRackInitImage` — overrides that take precedence
  over the version→digest maps the committed CSV pins — beside the
  optional-operand stanzas `spec.entityOperator`,
  `spec.cruiseControl`, and `spec.kafkaExporter`; the
  KafkaMirrorMaker2 CRD accepts `spec.image` and
  `spec.clientRackInitImage`; and every kind's pod template
  (`spec.kafka.template.pod` on the Kafka, `spec.template.pod` on the
  MirrorMaker 2 and the node pool) accepts volumes that mount an OCI
  image (`volumes[].image.reference`), which the operator copies into
  the pods it generates — so the pod-template stanza is refused
  whole: this example renders no pod template at all, and no retained
  template content is something a run vouches for. The KafkaNodePool
  CRD carries no image-override field of its own, so the pool's
  refused set is its pod template alone; the container templates carry
  only env, securityContext, and volumeMounts, so no image can arrive
  through a container template. The render invariant is pinned
  directly by the rendering tests — the renders are this package's
  own static content and the forbidden fields cannot come from CLI
  input, so no production self-check runs at deploy time; the
  entity-operator entry carries
  the policy note that the pinned CSV pins
  `STRIMZI_DEFAULT_TOPIC_OPERATOR_IMAGE` at a literal digest today
  (`quay.io/strimzi/operator@sha256:55460ee2…`) while that env is
  not a contract this example controls, so a future enabling must
  first re-verify the env's literal digest pin in the CSV. The
  adoption gate — the table's one production face — reads the live
  Kafka/MM2 objects a run is about to
  apply onto and refuses any of the same paths found there, before
  the first apply — the refusal's remedy is whoever manages the
  stanza removing it in place or the demo starting from a clean
  cluster, never a bare deletion of the object (the later rounds
  below carry the full story): a server-side
  apply owns exactly the fields its render carries, so a field
  another manager left on the live object survives the apply
  untouched — the finding's exact shape, a retained image override or
  operand stanza reporting Ready beside an image or pod the committed
  catalog never vouched for. Reading the live object is exactly
  reading the effective object here: the render carries none of the
  refused paths and no revision of this example ever rendered them,
  so no live occurrence is a field this run's apply would remove — a
  merged dry-run read could not forgive one, and reading live keeps
  the hardened client's apply path single. The node pool is read by
  the gate for its pod template alone, so its benign foreign fields
  — an independently managed resource limit, valid per the CRD's
  integer-or-string quantities, observed live as the JSON number `1`
  beside the recipe's string requests — are preserved and never read.
  Beside the rendered objects' own reads, the gate lists the node
  pools the operator would reconcile into the run's Kafka: the pinned
  Kafka reconciler selects pools by the `strimzi.io/cluster` label
  — every pool in the namespace carrying it, not only the one this
  example renders — so a foreign pool with the label is refused with
  the same remedy, while pools labeled for another Kafka never match
  the selector and are not the run's to judge. The guard reads no CSV
  at all: it is a policy on the
  example's own rendered and adopted content, and the catalog
  validator already vets every image-carrying env of the CSV as
  literal digest references, so no second CSV-reading API exists in
  the workload layer.
- Hermetic rendering tests pin the contract without a cluster: the
  source's cross-cluster listener (PLAINTEXT nodeport, the advertised
  node address, the pinned NodePorts, single-broker config), the
  target's internal-only listener, the kind-scale pools, MM2's
  single-replication shape, version pin, and per-target offset-syncs
  location, the exposure invariants
  (every listener internal or nodeport; no object kind but Kafka,
  KafkaNodePool, KafkaMirrorMaker2), and the refused-spec-field
  table's render invariant — no rendered object carries a refused
  path, checked through the same table the adoption gate enforces on
  live reads.
  The tests decode rendered objects through apimachinery's
  JSON — the dynamic client's own decode, where integral numbers
  arrive as int64 — so number assertions read the shape the waits
  observe. The readiness readers are table-tested directly: the CR
  reader for the generation guard and NotReady reasons, and the
  cluster reader for the pool-aware regression — a pool change the
  operator has not observed, the status-write window (the pool
  observed at its new generation, the pod set still at the previous
  one with every count current, the old broker still serving), a
  broker still on the old settings, a rolled-but-not-ready broker, a
  missing broker, a drifted resource request, a pod set claiming
  ready while the broker's own condition does not, a pool pinning
  neither heap nor resources, and the unchanged re-run that must stay
  a no-op — plus the pool changed to what the ready broker already
  runs, which must satisfy the reader with no roll demanded; the
  live pool carrying an independently managed integer resource limit
  (valid per the CRD, kept a JSON number by the API server), which
  must be accepted because the wait compares only what the run
  rendered; and the live pool drifted from the render after the
  apply, which must still hold for this run's settings. The settings
  source itself is tested at the parse: the heap flags and requests
  read out of the rendered pool object, a non-string request — the
  renderer's own bug — fails the deploy loudly before any wait, and
  a non-string heap is skipped where the request fails loudly
  because the CRDs differ: jvmOptions -Xms/-Xmx are plain type:
  string fields the API server rejects at apply time, while requests
  are x-kubernetes-int-or-string, which is why their parse must fail
  loudly.
- Live proof 2026-11-30 (arm64, the Apple-Silicon gate, on the
  converged default prefix): the first run deployed the source Kafka
  Ready in ~33 s, the target Kafka in ~34 s, and MirrorMaker 2 in
  ~62 s (2m20 s wall clock including the no-op operator layer on
  both clusters); the Kafka CR's status.listeners reported the cross
  listener at `172.18.0.2:32100`, the node's address on the shared
  kind network, and the NodePort Services carried the pinned ports
  (`source-kafka-cross-bootstrap` 9094:32100, `source-kafka-cross-0`
  9094:32101). A manual probe proved the data path before the gate
  increment lands: one message produced on cluster 1 through the
  internal listener was consumed from cluster 2's own Kafka under
  the mirrored name `source.<topic>`, with MM2's status.connectors
  reporting the `source->target.MirrorSourceConnector` RUNNING. A
  second run converged in 8.6 s: every apply a no-op, every wait
  already satisfied, no pod recreated (0 restarts, original pod ages
  unchanged), exit 0. The NodePorts stay on the shared kind network
  (only kind's own apiserver port is published to the host), no
  entity-operator pod exists, and the Route API is absent from both
  clusters outright.
- Review round 2026-11-30, live on the same converged prefix: a
  pool-only heap divergence (516m against the rendered 512m) on
  cluster 2, plus the broker-config change below, rolled both
  brokers; the three-object Kafka wait held each roll (the source
  Ready 36 s past its apply, the target 24 s) and the target broker
  came up running the rendered `-Xms512m -Xmx512m` — the exact
  scenario the old Kafka-only reader accepted on stale Ready=True.
  The roll exposed why topic auto-creation had to go: with it on, the
  wiped target's MM2 internal topics were auto-recreated with the
  broker default (`cleanup.policy=delete`, 1 partition) before
  Connect's TopicAdmin could create them, and every later worker boot
  refused (ConfigException on the offsets topic's cleanup policy,
  surfaced behind a misleading Jetty "Shared scheduler not started"
  stack — a permanent CrashLoopBackOff; deleting the miscreated
  topics and restarting the pod recovered it, observed live). With
  `auto.create.topics.enable: false` rendered, the same roll
  liveness-killed the worker (its /health blocks on the dead broker)
  and it self-healed: the fresh boot found the topics missing,
  Connect created them compact (observed: 25/5/1 partitions,
  `cleanup.policy=compact`), and MM2 reported Ready 95 s after its
  apply. The per-target offset-syncs topic landed on cluster 2 as
  `mm2-offset-syncs.source.internal` (compact, replication factor 1)
  with cluster 1 carrying no offset-syncs topic at all. The data path
  re-proven after the rolls: a topic created explicitly on cluster 1
  (auto-creation is off now), five messages produced through the
  internal listener, all five consumed from cluster 2's own Kafka
  under `source.<topic>`, consumer exit 0. The convergence re-run
  after that: exit 0, the MM2 wait satisfied in 5 ms, every pod
  byte-identical (same UIDs, start times, restart counts). Increment
  4's gate must create its run-unique topic explicitly — with
  auto-creation off, a producer alone cannot bring a topic into
  being.
- Second review round 2026-11-30: the review read the pinned
  operator's bytecode and found the wait's ordering assumption
  backwards — updateNodePoolStatuses writes the pool's
  observedGeneration (through updateStatusAsync) and the reconcile
  chain awaits that write before listeners, the pod set's
  re-render, the roll, and podsReady (composed at lambdas 12, 13,
  18, 19, 20). Re-verified independently in the same JAR running on
  cluster 2, then caught live with per-object-type watch traces: a
  pool-only converge-back (the out-of-band 516m divergence repaired
  by a recipe run) shows the pool's status write landing at
  t+13333 ms (gen 7 obs 7, pinning 512m) with the pod set still at
  generation 6 carrying `pods`=`currentPods`=`readyPods`=1, the old
  broker still serving `-Xms516m -Xmx516m`, and the Kafka CR
  `Ready=True` — a 26 ms window in which every status read was green
  and the change had not landed; the pod set's re-render followed at
  t+13359. The old predicate accepted exactly that window. The fix
  adds the fourth read the record above now describes — the running
  broker pods themselves, listed by the pool's status label
  selector, required to be exactly `spec.replicas`, each Ready, and
  each running the pool's pinned JVM heap (`KAFKA_HEAP_OPTS`) and
  resource requests (compared as quantities, so a value's spelling
  cannot fake a match). The regression table carries the exact
  window shape (rejected on the heap mismatch), the drifted
  resource request, the pod set claiming ready while the broker's
  own condition does not, the pool pinning neither heap nor
  resources, and the pool changed to what the ready broker already
  runs (accepted, no roll demanded). Live on the converged prefix
  (arm64): the unchanged re-run exited 0 in 13.4 s with the broker
  byte-identical (no roll demanded); the converge-back run held the
  Kafka wait ~23 s past its apply — through the status-write
  window, the pod set's re-render (`currentPods` 1→0), the old
  broker's readiness drop, and the new broker's boot — and released
  only when the new pod ran `-Xms512m -Xmx512m` Ready (exit 0, 71 s
  wall); the follow-up re-run exited 0 in 8.4 s with every pod
  byte-identical. The data path re-proven after the roll: a
  run-unique topic created explicitly on cluster 1, five messages
  produced through the internal listener, all five consumed from
  cluster 2's own Kafka under `source.<topic>`, consumer exit 0.
  The same round simplified the entity-operator refusal to field
  presence: `spec.entityOperator: {}` is refused like any filled
  stanza, because the field's presence is the enabling.
- Third review round 2026-11-30: the review verified with
  server-side dry-run that the committed KafkaNodePool CRD accepts
  integer quantities (`x-kubernetes-int-or-string` on both requests
  and limits) and the API server keeps `spec.resources.limits.cpu: 1`
  a JSON number on the pool — while the same quantity renders onto
  the Pod as the string `"1"`. The wait's generic live-pool resource
  parser (NestedStringMap over every request and limit) therefore
  rejected a valid, independently managed limit before any comparison:
  the recipe's managedFields own only the requests it renders, its
  apply cannot remove a foreign limit, and every poll held on the
  parse error while every status was green and the ready broker
  matched. The fix moves the comparison's source of truth to the
  rendered pool: `waitForKafkaCluster` now receives the KafkaNodePool
  object the run just applied, parses its heap flags and resource
  requests once before the poll (the rendered object is this
  package's own string content — a value that does not read or parse
  is a renderer bug that fails the deploy loudly, before any wait),
  and compares those against the running brokers; the live pool is
  read only for its status (observedGeneration, labelSelector) and
  its replica count, so a field this run does not render can never
  hold the wait, while a live pool drifted from the render after the
  apply still does — the wait serves this run's deployment. The
  generic live limits parser is gone; no current requirement checks
  limits the recipe never sets. The regression table adds the
  integer-limit acceptance (the live pool carrying
  `limits.cpu: int64(1)`, otherwise converged, accepted) and the
  drifted-live-pool rejection (the live pool settled on 516m after
  the run applied 512m, rejected on the rendered heap) beside the
  retained window and no-roll cases, and a parse test pins the
  settings source. The comment layering was trimmed per the same
  round: the code describes the direct evidence as covering exactly
  the settings it compares (heap and requests), with the pod set's
  counts gating the uninspected fields only after the operator
  re-renders the pod set; the status-write ordering evidence stays
  here. The round also closed the two carried lows: the fake
  apiserver's `patched` map duplicated the store's own apply marker
  (store membership is the marker now), and the binding refusal
  quotes the pod env value it echoes.
  Live on the converged prefix (arm64), before/after on the same
  state: the integer limit patched out-of-band onto cluster 2's
  target pool (read back as the JSON number `1` beside the recipe's
  string requests) rolled the target broker — new pod, the operator
  rendering the pool's integer onto the Pod as `"1"` — and the fixed
  recipe run exited 0 in 8.9 s, its Kafka wait holding the last ~2 s
  of the roll and releasing on the rendered settings with the limit
  present. The pre-fix binary built from the previous commit, run
  against that same settled green state (pool 18/18, pod set
  pods=current=ready=1, broker Ready and matching), held every poll
  for 75 s until interrupted, its last observation the exact
  mechanism: `reading the node pool strimzi/kafka resource limits:
  .spec.resources.limits accessor error: contains non-string value in
  the map under key "cpu": 1 is of the type int64, expected string`.
  The stale-window protection re-proven on the source: a 516m
  out-of-band divergence repaired by a recipe run held the source
  Kafka wait exactly 60 s past its apply and released only when the
  new broker (new pod) ran the rendered `-Xms512m -Xmx512m` Ready;
  the MM2 worker took one liveness restart on the roll and
  self-healed. The data path re-proven with a run-unique topic
  created explicitly on cluster 1 (auto-creation off), five messages
  produced through the source's internal listener, all five consumed
  from cluster 2's own Kafka under `source.<topic>` exactly once.
  No-op re-runs before and after the probes exited 0 (14.0 s and
  6.3 s) with every pod byte-identical — the foreign limit stays on
  cluster 2's pool, accepted by every later run.
- Security round 2026-11-30: the review found the workload layer's
  pin and topology checks inspecting only the render while the
  applies preserve fields other managers own — the Kafka and MM2
  CRDs accept explicit image overrides that take precedence over the
  catalog's version→digest maps, so a reused cluster carrying a
  retained override would report Ready beside an unreviewed image,
  and the render-only entity-operator check missed a retained stanza
  entirely. The remedy is the refused-spec-field table above: one
  table, read from the committed CRDs (the KafkaNodePool CRD carries
  no image field at all, and the container templates carry only env,
  securityContext, and volumeMounts, so no image can arrive through a
  template), serving the render-side armor and the live-read
  adoption gate. Reading the live object rather than a merged dry-run
  apply was a deliberate choice: the render carries none of the
  refused paths and no revision of this example ever rendered them,
  so no live occurrence is a field this run's apply would remove —
  the live object's refused fields are exactly the effective
  object's — and the hardened client keeps a single apply path. The
  same round corrected the entity-operator texts (the finding's
  second half): the committed CSV pins
  STRIMZI_DEFAULT_TOPIC_OPERATOR_IMAGE at the literal digest
  quay.io/strimzi/operator@sha256:55460ee2…, and both live operator
  Deployments carry it (read live 2026-11-30) — the floating
  operator:latest fallback is now recorded as the risk a future
  bundle that drops the env would run, not the current state — and
  the example README gained the PLAINTEXT trust boundary: the
  listeners are for synthetic data on a trusted, disposable Docker
  host and network, and a kind prefix is not a network isolation
  boundary even though Docker publishes only the API-server ports.
  Hermetic proof: the fake-apiserver drives (the olm harness's shape,
  scoped to the workload surface) pin the happy path's call order —
  the gate reads the live Kafka and MirrorMaker 2 before the first
  apply, the pool is read by no gate — the benign foreign integer
  pool limit preserved through a converging run, and the refusals:
  a retained broker image override and a retained rack init image on
  the source, a retained Connect image override on the MirrorMaker 2
  whose refusal lands before the target Kafka's apply, retained
  operand stanzas, and the retained empty entityOperator stanza —
  every refusal applying nothing at all.
  Live proof on the same converged arm64 prefix: the gated binary's
  no-op re-run exited 0 in 9.9 s with every resourceVersion unchanged
  and the foreign integer limit still on cluster 2's pool; an image
  override (quay.io/example/kafka:9.9.9-unreviewed) staged on the
  live source Kafka under a foreign field manager was refused before
  any workload apply — exit 1 naming spec.kafka.image, the precedence
  it takes, and the delete-and-recreate remedy, with this example's
  field manager's managedFields time unchanged and the Kafka CR's
  resourceVersion untouched — and removing the field let the next run
  converge with the Kafka wait holding ~4 m27 s through the broker's
  roll off the broken image and releasing only when the broker ran
  the rendered settings Ready (exit 0, 4 m33 s wall). An empty
  entityOperator stanza staged on cluster 2's target Kafka under a
  foreign field manager was refused the same way, nothing applied —
  and the operator was observed to deploy no operand for an empty
  stanza, so that refusal is exactly the adoption boundary: the
  stanza is a foreign field on the effective object, and a future
  fill of it would deploy unreviewed operands. After its removal the
  final no-op re-run exited 0 in 6.4 s; the MM2 worker's restart
  count stayed 13 through every probe.
- Adoption-gate review round 2026-11-30 (the security round's follow-up):
  the review found two holes in the round's table. First, image-backed
  pod volumes: the committed CRDs accept
  `spec.kafka.template.pod.volumes[].image.reference` on the Kafka and
  `spec.template.pod.volumes[].image.reference` on the MirrorMaker 2
  and the node pool, and the pinned operator's JAR passes pod-template
  volumes through `TemplateUtils` into the generated pods — the
  security round's "no image can arrive through a template" claim was
  true of the container templates and false of the pod templates, and
  the render carries none, so a retained one survived every apply. The
  stanza is now refused whole on all three kinds rather than per
  volume: this example renders no pod template at all, so no retained
  template content is something a run vouches for, and a plain path
  (`kafka.template.pod`, `template.pod`) needs no per-volume walker.
  The `templatedVolumes` array carries no `image` key and the
  container templates still carry only env, securityContext, and
  volumeMounts (read from the committed CRDs), so those stay outside
  the table; the MirrorMaker 2's `template.buildPod` does carry
  image-accepting volumes, but this CRD version has no `spec.build`
  at all — no build pod can ever render from it — so it stays
  outside the table with the build feature it belongs to. Second,
  foreign node pools: the pinned Kafka reconciler
  selects pools by the `strimzi.io/cluster` label, not by name, so an
  extra pool carrying the label would add brokers — and its own
  pod-template images — beside the workloads this run applies; the
  gate now lists the pools with that label (the same selector the
  operator uses) and refuses every name this run does not render,
  while pools labeled for another Kafka never match the selector and
  are not the run's to judge. The same round collapsed the gate's
  structure: one shared path checker over plain path lists with three
  contextual categories (image override, operand stanza, pod
  template) serves both armor faces, replacing the per-field
  diagnostic framework and the separate render/retain inspection
  loops; the delete remedy now states that deleting the demo Kafka or
  a node pool discards its ephemeral broker data with the pods. The
  hermetic suite was rebuilt to match: field-policy tables (the
  refusals above, every case asserting nothing was applied), and one
  request-order test whose fake apiserver refuses every apply so a
  passing deploy stops at its first PATCH — no wait is driven, no
  apply is modeled, and every test context is bounded to 30 s so a
  broken fixture fails fast instead of holding a 15-minute wait. The
  fake's fixed-response store no longer claims to prove server-side
  apply preserves the pool's foreign fields — that proof is the
  live no-op run below, where the foreign integer limit is read back
  after the run's real applies.
  Live proof on the same converged arm64 prefix: the rebuilt gate's
  no-op re-run exited 0 in 11.0 s with the foreign integer CPU limit
  still on cluster 2's pool and the pool's resourceVersion unchanged
  — the SSA-preservation check. An empty `spec.kafka.template.pod`
  staged on the live source Kafka under a foreign field manager was
  refused before any workload apply (exit 1 in 6.9 s, naming
  `spec.kafka.template.pod`, the volume-copying behavior, and the
  ephemeral-data remedy; this example's field manager's managedFields
  time and the pool's resourceVersion unchanged, the broker pod not
  rolled); an empty `spec.template.pod` staged on the live
  MirrorMaker 2 was refused the same way (7.8 s) with the target
  Kafka untouched — resourceVersion, managedFields time, and pool
  all unchanged, the refusal landing before the target Kafka's apply;
  an empty `spec.template.pod` staged on cluster 2's live node pool
  was refused naming the KafkaNodePool (7.7 s). A foreign
  `KafkaNodePool` named `extra`, labeled `strimzi.io/cluster=target`
  with `replicas: 0`, was staged on cluster 2: the operator's own log
  shows it taken into the target — "KafkaNodePool extra in namespace
  strimzi was MODIFIED" under `Kafka(strimzi/target)`, with a
  `StrimziPodSet(strimzi/target-extra)` reconciled — and the run
  refused it before any workload apply (exit 1 in 7.7 s naming the
  pool, the label, and the reconciler behavior; this example's
  managedFields times unchanged on all three workload objects), no
  broker pod materializing at `replicas: 0`. A pool labeled for
  another Kafka (`strimzi.io/cluster=someone-elses-kafka`) did not
  block the run: it converged to exit 0 in 7.3 s with the pool
  present. After every removal the final no-op re-run exited 0 in
  7.7 s with both Kafkas and the MirrorMaker 2 Ready, the foreign
  limit intact, no template anywhere, and the MM2 worker's restart
  count unchanged at 13 through every probe. The data path re-proven
  after the round: a run-unique topic created explicitly on cluster 1
  (auto-creation off), five messages produced through the source's
  internal listener, all five consumed from cluster 2's own Kafka
  under `source.<topic>`.
- Adoption-gate follow-up round 2026-12-01 (the review round on
  8978d6a/2efd822): three findings, all on the extra-pool check and
  its diagnostics. P1, the 404 skip: the gate ran the pool list only
  after a successful Kafka GET, but a KafkaNodePool labeled for the
  run's Kafka exists independently of the Kafka CR, and the pinned
  reconciler selects by that label the moment the Kafka appears — so
  a foreign pool staged on a Kafka-less cluster was adopted silently
  by the first run that created the Kafka. The list now runs whether
  or not the live Kafka exists, and the hermetic suite carries the
  regression (Kafka 404, a matching foreign pool in the collection,
  refusal before any PATCH; the case fails against the old gate,
  re-verified by mutation before committing). Simplicity, the
  blocking finding: the category type, the per-path metadata, the two
  diagnostic maps, and the separate formatters collapsed into plain
  full paths ("spec.kafka.image") each carrying one policy reason
  (image override, operand stanza, pod template) that both armor
  faces print verbatim — the faces differ in framing and remedy only
  — with the one entity-operator note kept explicit on its path, and
  the extra-pool check comparing against the single rendered pool
  (`renderedPool`) the Kafka wait already requires instead of a name
  set built across all objects. gate_test.go was rebuilt to the same
  shape: a path-policy table calling `refuseRetainedSpecFields`
  directly against the fake apiserver (the gate reads no status, so
  no case stamps any), the request-order test kept for both deploys,
  and representative refusals still driven through the real deploy
  functions — including the Kafka-404 regression — with every case
  asserting nothing was applied; no SSA is modeled in the fixture.
  P2, the remedy: QA's round had watched a controller-role foreign
  pool hard-deleted beside its living Kafka wedge the demo's KRaft
  quorum (the dynamic voter set kept the departed voter, the single
  remaining voter could not reach majority, the operator's roller
  could not recover; recovery was deleting the whole Kafka and
  re-running), so the foreign-pool refusal no longer presents
  deletion as a remedy at all — it names the observed failure mode,
  the clean-cluster path (`kind-ocp delete`), or a removal whose
  controller voter leaves the quorum first, and records that Strimzi
  documents node-pool scale-down for broker-only nodes (deploying
  guide §11.3.4, 1.3.x). The workload objects' own refusals kept the
  delete-and-recreate remedy in this round — a decision the next
  round reversed: the demo's own pool is a controller like any
  foreign one, and QA's recovery had deleted the whole Kafka, never
  the pool alone.
  Live on the same converged arm64 prefix: the baseline no-op run
  with the rebuilt gate exited 0 in 10.7 s. The P1 regression staged
  for real on cluster 2 — the target workload objects deleted (the
  MM2, the Kafka, and its pool; the operator tore the broker and the
  worker down), then a foreign `KafkaNodePool qa-extra` labeled
  `strimzi.io/cluster=target` at `replicas: 0` applied to the
  Kafka-less namespace, the operator's own log carrying it as
  "ADDED, but the Kafka cluster target to which it belongs does not
  exist" — and the run refused it (exit 1) naming the pool, the
  label, the reconciler behavior, and the new controller-aware
  remedy, with `kafka/target` still absent afterwards: the run
  applied nothing at all. After the pool's removal (safe at
  `replicas: 0`, no voter) the recovery run recreated everything and
  exited 0 in 1 m32 s — the fresh MM2 worker booting against the
  fresh target and creating its internal topics compact, the waits
  holding through it. The data path re-proven after the recreation:
  a run-unique topic created explicitly on cluster 1, five messages
  produced through the source's internal listener, all five consumed
  from cluster 2's own Kafka under `source.<topic>`. SSA preservation
  re-proven on the recreated pool: an integer `limits.cpu: 1` staged
  under a foreign field manager survived the run's server-side apply
  of the rendered requests, with the run exiting 0 in 22.7 s (the
  patch had bumped the pool's generation, and the Kafka wait held
  through the operator's re-reconcile). Final state: both clusters
  green, both Kafkas and the MM2 Ready, no template on any workload
  object, the foreign limit in place.
- Adoption-gate review round 2026-12-01, second round (on 6b891f9):
  two findings. P1, the unsafe remedy: the retained-path refusal told
  a user with a foreign stanza on the demo's own KafkaNodePool to
  delete the pool and re-run — but the pool is the demo's only
  controller and broker, the foreign-pool warning applies to
  controller removal regardless of pool ownership, and QA's recovery
  had deleted the whole Kafka, never the pool alone. The per-kind
  delete remedy is gone: one remedy on every retained-path refusal —
  whoever manages the stanza removes it in place and re-runs, or the
  demo starts from a clean cluster (kind-ocp delete, whose ephemeral
  broker data goes with it) — and it names the pool's combined
  controller and broker roles as the reason a bare deletion is not
  offered. §7's increment-3 text and the round above were corrected
  with it. The hermetic suite now rejects any "delete the object"
  advice in every deploy refusal, and the rejection was proven to
  bite by mutation: reintroducing the old remedy text failed all
  three gated-kind cases. Simplicity, the blocking finding: the
  per-path metadata collapsed one step further — the paths are bare
  strings grouped by shared reason within each kind, the single
  entity-operator note is appended explicitly by the render refusal,
  and beside the plain paths only the kind→GVR lookup and the shared
  presence checker remain. gate_test.go's exhaustive HTTP table is
  gone: the path policies are proven once, in memory, by the
  rendering tests' policy table both armor faces share, and the HTTP
  fixture keeps only what a request can prove — the
  reads-before-PATCH order on both deploys, the gate-level
  converged/benign-foreign/unrelated-pool pass, and one
  representative no-PATCH refusal per gated kind through the real
  deploy functions (the source Kafka, the target MirrorMaker 2, and
  the demo's own node pool) plus the foreign pool beside a live Kafka
  and with the Kafka absent (the 404 regression); the fixture models
  no server-side apply and drives no wait.
  Live proof on the same converged arm64 prefix: the baseline no-op
  run with the rebuilt gate exited 0. The P1 scenario staged for real
  — an empty `spec.template.pod` under a foreign field manager
  (`qa-remedy-probe`) on cluster 2's live node pool, the demo's own
  controller pool — and the run refused it (exit 1) naming the pool,
  the path, the volume-copying reason, and the new remedy: the
  in-place removal, the clean-cluster path, and the explicit
  do-not-delete-the-pool warning carrying the quorum wedge.
  Nothing was applied: the pool's, the target Kafka's, and the MM2's
  resourceVersions unchanged, the staged stanza and the foreign
  integer limit untouched, the source cluster untouched. One honest
  observation for whoever stages this probe again: an empty pod
  template on the node pool rolls the broker once (the operator
  reconciles the stanza's presence into the pod set), unlike the
  Kafka CR's own template stanza, which the earlier round observed
  rolling nothing — the roll is irrelevant to the gate, which reads
  before any apply, but it wipes the target's ephemeral broker data
  and leaves the MM2 worker to its documented liveness self-heal.
  Following the remedy's own path — the stanza removed in place, the
  JSON-patch removal taking the probe's ownership with it — the
  recovery run converged and exited 0 with every wait green. The
  foreign integer `limits.cpu: 1` survived the run's server-side
  apply of the rendered requests (SSA preservation re-proven). The
  data path re-proven after the wipe: a run-unique topic created
  explicitly on cluster 1, five messages produced through the
  source's internal listener, all five consumed from cluster 2's own
  Kafka under `source.<topic>`. Final state: both clusters green,
  both Kafkas and the MM2 Ready, no template on any workload object,
  the foreign limit in place.
- Review round 2026-12-01, third round (on 0792734): two findings.
  P1, the CI lint gate (golangci-lint 2.15.0, five findings): the
  proof's exec transport imported apimachinery's deprecated SPDY
  compat wrapper (SA1019), and the proof tests carried three
  unchecked in-memory writes (errcheck) and a De-Morgan-flavored
  comparison (QF1001). The transport now builds its round tripper
  from `k8s.io/streaming` — the package the wrapper deprecates into
  — and adapts its upgrader face through client-go's
  `NewUpgraderForStreaming`, the supported bridge between the
  streaming connection type and remotecommand's; the watched dial,
  the redirect refusal, and the stalled-upgrade cancellation are
  unchanged, and the tests that pin them still pass (the stalled
  upgrade still cut at its ~250 ms bound, the redirect still
  refused). The tests use `slices.Equal` for every argv comparison
  and discard the in-memory write results explicitly.
  Simplicity, the blocking finding: the render-side armor — a
  production self-check of the recipe's own static renders — is
  gone. The renders are this package's own content and the forbidden
  fields cannot come from CLI input, so the deploy-time check could
  only ever fire on a renderer change; the rendering tests now pin
  that invariant directly, through the same table the adoption gate
  reads live objects with, so the render invariant and the live
  policy cannot drift apart. The table's one production face is the
  live adoption gate, and the entity-operator §10 note moved with
  the refusing face onto the live refusal — whoever manages a
  retained stanza is exactly whoever a future enabling must reach.
  The shared CSV validator, the crane helpers, and the bounded exec
  path are untouched. P2, docs: the Strimzi bump procedure
  (maintenance.md) now runs `make test` between the regeneration and
  the cluster re-create — the generator validates the CSV's images
  before writing, but only the catalog assembly test proves the
  regenerated stream fits its ConfigMap's 1MiB bound with headroom.
  Live proof on the same converged arm64 prefix, with the rebuilt
  transport: two runs exited 0 (27.4 s, 24.1 s), each with a fresh
  run-unique topic and five messages produced on cluster 1 and
  consumed — exactly this run's messages — from cluster 2's own
  Kafka; every pod start time unchanged between the runs (true
  convergence, no workload recreated). The reworked gate's refusal
  was then staged for real: an empty `spec.entityOperator`
  merge-patched onto cluster 2's live target Kafka, and the next run
  refused it (exit 1) after cluster 1's deploy passed — naming the
  live Kafka, the path, the operand reason, the in-place remedy with
  the do-not-delete-the-pool warning, and the §10 enabling note
  printed by the live face — while the resourceVersions of every
  gated object stood unchanged (the refusal applied nothing). The
  remedy's own path — the stanza removed in place by a JSON patch —
  restored the run: exit 0 (28.2 s) with a third fresh cross-cluster
  proof, the target broker never rolled (the stanza governs a
  separate deployment, and no entity-operator pod was created), the
  MM2 pod unchanged.
### The readiness gate (increment 4)

- The gate is `examples/strimzi/proof`, the recipe's proof layer over
  the workload layer: `Produce` mints one run's identity — a
  run-unique topic (`gate-<unix>-<crypto/rand hex>`) and a bounded
  set of five run-unique single-line synthetic messages derived from
  it — creates the topic explicitly on the source Kafka
  (`--if-not-exists`; auto-creation is off on every broker this
  example renders, so a producer alone cannot bring a topic into
  being) and produces the messages through the source's internal
  listener; `Consume` then waits, bounded, until a consumer reading
  one target cluster's own Kafka — that cluster's own bootstrap
  service, from the beginning, under the mirrored name
  `<source alias>.<topic>` — receives exactly this run's messages,
  but only from a call that completed: the consumer's own idle exit
  (`--timeout-ms`) is the tool's normal end-of-read path and ends a
  completed call with exit 0 and no error, so a call that failed or
  was cut off is not a read — its output proves nothing however much
  of it arrived, and the wait's failure names the call's cause. Every
  message present, nothing foreign. Duplicates collapse (a consumer
  rebalance can re-print a line; the proof is what was read, not how
  many times), a foreign message fails the proof naming it, and the
  timeout names the messages still missing. The comparison needs no
  filtering of prior runs' state because the topic is run-unique, and
  a converging re-run re-proves the gate with its own new messages —
  the committed design, unchanged.
- The proof drives the Kafka the workloads serve with the Kafka CLI
  tools the broker image carries (`/opt/kafka/bin/kafka-topics.sh`,
  `kafka-console-producer.sh`, `kafka-console-consumer.sh`, by
  absolute path — the broker pod's PATH is not the example's to
  assume), run in the broker pod itself through the Kubernetes exec
  subresource. The earlier "producer proof pod" sketch above was
  superseded deliberately: exec-in-the-broker leaves zero cluster
  objects behind (a proof pod would need per-run names, completion
  waits, log reads, and deletions to keep converging re-runs from
  accumulating pods), the pinned image is already running the broker,
  and the security round's guidance sanctions exactly this shape —
  synthetic data only, direct argument passing (argv, no shell, so a
  run's bytes are an argument's bytes and nothing else), every call
  bounded. The exec transport is SPDY over the exec subresource
  through client-go's own redirect-rejecting executor
  (`NewSPDYExecutorRejectRedirects`) built from the same hardened
  `rest.Config` the reads use, with one deliberate divergence from
  client-go's own `RoundTripperFor`: the SPDY round tripper reads the
  upgrade response off the raw connection with no deadline, and
  `StreamWithContext` does not select on the context until that
  negotiation returns, so an API server that accepts the exec request
  and then stalls would outlive every bound the proof sets (verified
  against a withheld-response server: the stock transport stays
  blocked past a 250 ms context for at least 5 s, indefinitely). The
  transport therefore dials through a `DialContext` of its own that
  returns connections bound to the request's context — the context
  closes the connection, which ends the read at the bound. The
  kubeconfigs this proof loads point at the local kind API server,
  which no configured proxy serves (loopback is never proxied), so
  trading the proxied dial for this one changes nothing for them, and
  TLS verification is unchanged (the kubeconfig's own CA and client
  certificate; a config with no TLS material gets an empty config —
  system roots — never an unverified one). The broker pod is the one
  the workload layer's node pool reports (its status label selector —
  the same read the Kafka wait verifies brokers with, exported as
  `workload.BrokerPods`), and a cluster without the workload layer is
  refused in seconds naming the layer, not at a wait's timeout — the
  discovery reads run under their own bound for the same reason the
  upgrade read does. The bootstrap addresses are the workload layer's
  own `SourceBootstrapService`/`TargetBootstrapService` and the
  mirrored prefix the render's `MirrorSourceAlias`, so the proof
  dials and reads exactly what the workloads serve — one source of
  truth.
- Every budget is fixed and every call is bounded: each produce-side
  tool call carries a 2-minute deadline (the tools run in an
  already-running broker pod, so that is JVM boot plus metadata with
  ample headroom); each consume attempt is a fresh consumer exec with
  the console consumer's own idle exit (`--timeout-ms 10000`, the
  tool's normal end-of-read path — exit 0, diagnostics on stderr)
  under a 1-minute outer bound that catches a hang; the whole
  per-target wait is 5 minutes over the shared `WaitForCondition`
  poll machinery, and its message names the MirrorMaker 2 the
  replication rides on. A fresh exec is a fresh consumer group
  reading the topic from the beginning, so the wait's retries are
  idempotent full reads — the attempt that completes the set is the
  one that passes, and a partial read holds the wait naming what it
  is missing. The consumer's random group ids and this run's topics
  are the gate's only residue, both bounded by the run and both
  removed by `kind-ocp delete` with the cluster.
- Hermetic proof: a fake execer replaces the SPDY boundary no fake
  apiserver can speak, and the scenario tests build the cluster face
  directly around it — one injectable exec function — pinning the
  argv of every tool call (explicit topic creation with
  `--partitions 1 --replication-factor 1`; the producer's
  `--bootstrap-server`/`--topic`; the consumer's mirrored topic,
  `--from-beginning`, and the idle exit), the producer's stdin
  (exactly this run's messages), the retry-until-complete shape, the
  duplicate tolerance, the foreign-message refusal, the
  missing-messages timeout, the completed-read refusal (matching
  output from a failed call never passes), the exec-failure
  evidence, and the per-call bound (a never-exiting consumer is cut
  at the call budget and the wait still ends at its own). The two
  boundaries the fake execer abstracts each get their own test
  against a real client path: the broker-pod discovery runs against
  a fake apiserver serving the two reads it makes (the node pool
  carrying its status selector, and the pod collection that selector
  lists, filtered the way the real apiserver filters), including a
  withheld-response server proving the discovery bound; and the exec
  transport runs against HTTP servers that pin the real request
  (POST on the exec subresource, the direct argv in the query, the
  kafka container, the SPDY upgrade headers) and its bounds — a
  server that withholds the upgrade response is refused at the
  call's own bound (the stock client-go transport stays blocked
  there), and one that answers the POST with a redirect is refused.
  The comparison itself is table-tested, including payload fidelity:
  the consumer's stdout lines are payloads with nothing normalized
  away — a blank line is a blank payload and a carriage return is
  payload bytes — so nothing foreign can be normalized into matching
  this run's messages or into vanishing. The capture buffers the
  proof reads are mutex-guarded, because a canceled exec can return
  while client-go's copy goroutines still write (they are joined
  before a successful return only). The SPDY transport is
  live-proven below.
- Live proof 2026-12-01 (arm64, on the converged default prefix —
  every prior layer a no-op): the first run created the run-unique
  topic `gate-1796087394-39565b791cd90d7d` on cluster 1, produced
  five messages through the source's internal listener, and consumed
  all five from cluster 2's own Kafka under
  `source.gate-1796087394-39565b791cd90d7d` — the wait holding ~20 s
  through the window the topic was not yet replicated (the consumer's
  first attempts read nothing and exited at their own idle bound; the
  retry after MirrorMaker 2's 10 s topic refresh completed the set),
  exit 0, 34 s wall clock for the whole converged run. The re-run
  minted its own topic `gate-1796087433-cc532be225feec08` and
  re-proved the gate with its own five messages (exit 0). Verified
  independently through kubectl afterwards: both runs' topics exist
  on the source, and run 1's mirrored topic on cluster 2 carries
  exactly run 1's five messages — no cross-run contamination. No
  proof objects were created anywhere: the gate's only residue is the
  topics and the consumer groups, both per-run by design. A third
  run from the committed tree (d053ad4) re-proved the gate the same
  way, exit 0 — after one transient network failure that is worth
  naming because it is not the gate's: GitHub's edge answered the
  substrate's own olm-layer manifest fetch with a 618 jwt:expired
  twice (curl and a plain Go http.Get to the same URL answered 200
  before and after), the run refused before any example code ran,
  and the retry converged. The review round that followed (98dd520)
  re-proved the gate live twice more through the reworked transport
  — the run-unique topics `gate-1796090348-5ccefda48d288d69` and
  `gate-1796090381-e7a29f6c74d56a98`, exit 0 both times, ~29 s wall
  — and an independent kubectl read of the second run's mirrored
  topic on cluster 2 showed exactly its own five messages.

### The pins inventory and docs (increment 5)

- Four inventory entries, three wired checkers and one recorded
  exclusion, every pin read from `strimizipins` — the single source —
  so the report cannot drift from the pins it reports on. The
  operator release walks the GitHub release listing for
  `strimzi/strimzi-kafka-operator` with the established
  listing-walk machinery and one new spelling: Strimzi tags its
  releases with a plain `X.Y.Z` while every prior walk reads `vX.Y.Z`,
  so the walk's tag parser is now a parameter with two wrappers
  (`newestStableRelease`, `newestStablePlainRelease`) instead of a
  fork. The catalog server image reuses the quay.io same-tag
  machinery wholesale (URL builder, descriptor validation, Accept
  set, anonymous token handshake), reading the pinned
  `opm:v1.73.0` tag's manifest and hashing it against the pin. The
  example's crane pin is the go-containerregistry listing walk
  verbatim (`checkCraneAgainst` with the example's own module and
  version — the two crane pins bump independently, so each carries
  its own entry over the same walk). The bundle and CSV image
  digests are the recorded exclusion: digest-only references with no
  tag to compare, whose comparison sources are the operatorhub.io
  catalog image and the pinned bundle itself — reads the weekly
  check does not make and the regeneration already performs, with
  its own refusal of a CSV version or image map that disagrees with
  the pins.
- Live report 2026-12-01 (exit 0, 16 entries: 6 current, 4 drifted,
  0 unknown, 6 excluded): the release entry reports current — no
  Strimzi release newer than the pin (1.3.2) exists, the listing's
  newest stable being 1.3.1 — and the catalog server image reports
  current, the pinned tag's manifest still hashing to the pinned
  digest. Both crane entries report the same drift
  (go-containerregistry v0.22.1 against the pinned v0.21.5), which
  is the pre-existing CO-proof drift now visible for the example's
  independent copy too — the report is advisory and exit 0 either
  way.
- The example README grew the sections the increment lists
  (proves/does-not with the completed-read rule and the
  one-target-live caveat, prerequisites, pins table, secrets policy
  — none, by design —, `type: route` scope, where real OpenShift
  remains necessary, known limitations) plus the two operational
  warnings the review rounds asked to carry: never delete a node
  pool by itself (it runs the KRaft controller role; a bare deletion
  strands the quorum), and editing a node pool's pod template rolls
  the broker and discards its ephemeral data — which is also why the
  adoption gate refuses pod templates the recipe never renders. The
  root README's pins table, "what is proven", and layout references
  carry the example; docs/maintenance.md carries the bump procedure
  (the bundle, CSV version, Kafka version/image, and catalog server
  image move together; the binding gate makes a bump
  delete-and-recreate by design).

## 11. Release binaries — design record

Delivered by the three increments of the §7 roadmap item. The
product surfaces: the make release targets and the local gate
(tools/release/local-gate.sh), the staged workflow
(tools/release/workflow.yaml, moved into .github/workflows/ by the
authorized session per tools/release/MOVE.md), the README "Release
binaries" section, and the release procedure in docs/maintenance.md.
This record holds the decisions and their evidence.

**What ships.** Five files per `v*` tag: `kind-ocp-linux-amd64`,
`kind-ocp-linux-arm64`, `kind-ocp-darwin-amd64`,
`kind-ocp-darwin-arm64`, and `SHA256SUMS` — four `<64 hex>  <name>`
lines, one per artifact. `make release-checksums` is assembly-only:
it hashes exactly those four names (never a glob of whatever else
dist/ holds), invokes no build, refuses a missing artifact and a
directory at the manifest path, and assembles under a mktemp-unique
temp name renamed into place only after the hashing succeeds — a
failure never trades a valid manifest for a partial one. The
workflow's release job regenerates the manifest over downloaded
artifacts through the same target, so a missing upload fails the job
before any release is created.

**The darwin-cgo decision.** Linux builds with CGO_ENABLED=0: the
linux ACL path is pure Go, and the artifacts come out static ELF —
no dynamic loader, so they run on musl (proven by the gate's
alpine:3.20 container smoke). Darwin builds keep CGO_ENABLED=1.
The reason is `internal/fscheck`: the macOS extended-ACL checks
exist only in a cgo build, and the build tags split three ways —
`acl_darwin.go` (cgo), `acl_darwin_nocgo.go` (`darwin && !cgo`),
`acl_other.go`. The nocgo file was read before being relied on, not
assumed: it is a fail-closed stub whose `checkManagedACL` and
`checkAncestorACL` both return "the macOS ACL privacy checks require
a cgo build" for every path — silently skipping the checks would
reopen exactly the hole they close, so a CGO_ENABLED=0 darwin
binary refuses the state walk outright. The gate proves the
discriminator in both directions: its negative control builds a
deliberately CGO_ENABLED=0 darwin/arm64 binary and requires the same
smoke to fail with exactly that cgo refusal, and its positive
darwin smokes (the darwin pair walking a fresh state root through
the macOS extended-ACL checks, ending "no state record and no live
cluster") must not print it. Consequence: darwin cannot be
cross-built from linux. The workflow's darwin job runs on macOS,
where the universal SDK builds both darwin arches on one host (the
amd64 artifact verified through Rosetta's `arch -x86_64`); the
local gate does the same on this machine.

**Staging and the authorized move.** `.github/` is protected for
workflow sessions, so the workflow is staged under tools/release/
(the pins-stale precedent). Nothing in the file names its own
location — the contract test refuses the string "tools/release" in
it — so the move is a pure `git mv` to
`.github/workflows/release-binaries.yaml`; the contract test
resolves the file at either path and fails if both exist (the move
must not leave a copy behind). The authorized session's steps, in
order: the git mv, `make test lint`, commit and push to the default
branch, then the tag push; MOVE.md is the runbook.

**Draft-only, one create, no mutation.** The release job refuses
any release already present for the tag — draft or published —
before creating, then creates the draft with all five files in one
`gh release create --draft --verify-tag` call. Two earlier designs
were rejected in review. The first updated the existing draft with
`gh release upload --clobber`: `--clobber` deletes old assets before
uploading, the existence check did not distinguish a draft from a
published release, and a rerun would have replaced published assets —
bypassing the human validation between draft and publish. The second
guarded the create with `gh release view`, discriminating a missing
release from a lookup failure by gh's stderr. That guard is unsound
twice over: the by-tag endpoint `gh release view` resolves through
serves published releases only (GitHub's REST docs for "Get a
release by tag name"), and in hosted gh a failed REST lookup plus a
negative draft lookup can still print exactly "release not found"
(cli/cli#15101) — the script would then create over an existing
release. Its claimed API backstop is also false: GitHub permits
duplicate drafts, including for a tag that already has a published
release (cli/cli#6493), so a second create does not fail
`already_exists`. The delivered lookup asks the one endpoint that
answers the question: `gh api --paginate` over
`repos/{owner}/{repo}/releases`, which lists drafts to the push
access the job's write-scoped token holds (GitHub's REST docs for
"List releases"), printing every `tag_name` — one raw name per line,
with complete pagination and exit 1 on HTTP error, each verified
read-only against gh 2.102.1 (213 of a public test repo's 213
releases listed; a missing resource fails with the error on stderr).
The script matches the tag exactly (`grep -Fx`, whole line, fixed
string) and refuses on the match — a near-miss name, a longer name
ending in the tag, or an empty list is a missing release — while a
failed listing refuses too, never read as an empty list. The
match's grep carries no `-q`, and that is load-bearing: `-q` exits
at the first match, a listing larger than the pipe buffer (from
roughly 5,000 releases on) then SIGPIPEs the printf feeding it,
and `set -o pipefail` reads that 141 as no-match — the refusal
would invert into a duplicate draft (found by adversarial probing
of the shipped script in review). Without `-q` grep drains the
pipe, so the pipeline's status is grep's own; the attach test
pins the regression with a listing past the buffer and the tag
first;
`--verify-tag` refuses a tag missing on the remote. The remaining
race — two runs for one tag, the second run's listing landing before
the first run's create — is closed by serialization, not detection:
the release job holds a concurrency group keyed on the tag with
`cancel-in-progress: false`, so the queued run waits and then
refuses on the first run's draft; a running upload is never
canceled. The failed-run discipline is documented, not automated: a
run that fails after the create leaves a draft; the next run refuses
it; the operator deletes that draft on the repository's Releases
page after opening it and confirming it is the one marked Draft —
never by tag name from the CLI, because a tag can carry both a
draft and a published release and a tag-scoped delete can hit
either; a published release is never deleted to re-run a build —
fix forward with a new tag.

**Tag fidelity: the tag must still name the built commit.** The
per-tag concurrency serializes release jobs, not tag updates, and
`gh release create --verify-tag` checks only that the tag name
exists on the remote — a tag force-pushed to another commit after
the release job's checkout would attach one commit's binaries to
another commit's tag. Three layers close it. First, the checkouts
themselves: the pinned actions/checkout fetches the tag ref and
fails the job unless it peels to the event commit ("The ref ...
does not point to the expected commit ... may have been updated
after the workflow was triggered" — read from the action's source
at the pinned SHA), so a move before any job's checkout never
builds a draft, and the event commit, `GITHUB_SHA`, is what every
job builds. Second, the attach step resolves the tag as the remote
holds it immediately before the create — one authenticated `git
ls-remote --exit-code origin "refs/tags/<tag>" "refs/tags/<tag>^{}"`
— taking the peeled ref's sha when the remote reports one, else the
direct ref's, and refusing a failed lookup (any non-zero exit, the
missing tag's exit 2 included), a lookup that matched no exact ref,
and any sha other than `GITHUB_SHA`. The resolution goes through git
ref patterns rather than gh's REST API because a REST path
interpolates the raw tag name, and "#", quotes, and percent signs
are all legal in a tag name — found in review and verified live,
read-only: `gh api .../git/ref/tags/v2.60.0#not-a-real-tag` against
cli/cli returns the PREFIX tag v2.60.0's ref (a matching prefix tag
could satisfy the commit guard while the release tag points
elsewhere), while `git ls-remote` with the same name matches
nothing and exits 2, and a "%" could inject an encoding the server
decodes differently. A ref pattern matches the name literally — ref
names cannot contain the pattern characters — and one round trip
replaces the earlier two (ref lookup plus tag-object peel), peeling
server-side and recursively: a nested annotated tag marking the
built commit now resolves to it where the earlier type-walk refused
the shape, and a tag naming a tree or a blob is refused by the
comparison itself, its sha not being a commit's. Patterns also
tail-match longer ref names (verified: the pattern refs/tags/v1.0.0
also matches a ref named refs/tags/refs/tags/v1.0.0), so the
selection is on the exact ref. The one request authenticates with
the job token through git's environment config — the same
Authorization extraheader checkout uses, scoped to github.com, in
no config file and no process arguments — because anonymous git
from a hosted runner is rate-limited. Third, the residual window
— the instant between the attach step's resolution and its create
— is closed by the operator: the draft's notes record the built
commit, and the release procedure (MOVE.md step 4,
docs/maintenance.md) has the operator confirm the remote tag still
names it before publishing, querying both of the tag's refs and
preferring the peeled line when one appears (the repository's own
tags are lightweight — confirmed against v0.1.2 — for which a
peeled-only query prints nothing). The ref shapes were verified
read-only (cli/cli's v2.60.0 is a lightweight tag naming its
commit directly; git/git's v2.45.0 is annotated, its direct ref
naming the tag object and its peeled ref the commit), and the
attach test proves both resolution paths and every refusal offline
against the stub. Release tags must never be moved; fix forward
with a new tag.

**Verification division of labor.** The local gate proves the build
contract and every artifact on this host: formats, embedded
CGO_ENABLED settings, checksum manifest shape and verify, the
checksum target's failure contract, all four platform smokes, the
darwin state-walk cgo proof, and its negative control. The two Go
tests in tools/release/ prove the staged file: the contract test
holds its structure (trigger, matrix, dependencies, per-tag
serialization, permission scope, pins,
no-publish/no-secret/location-independence) with a focused mutation
table over the real file — parsed assertions only, plus byte-level
bans that fail closed, since substring requirements on script text
can be satisfied by comments — and the attach-step test executes the
real attach script against a stub gh and a stub git, proving the
draft discipline as behavior: an exact-tag match refused with no
write attempted (the fixture holds the tag twice — a draft and a
published release may share one — among near-miss names, and a tag
containing a double quote is matched literally; a further fixture
lists the tag first in a listing larger than the pipe buffer,
pinning the match-grep's no-`-q` drain), a failed listing refused
with its error shown, near-miss names and an empty list becoming a
missing release, the tag resolution holding through both the
lightweight and the annotated path to exactly one draft create with
`--draft`, `--verify-tag`, the five files, and the built commit in
its notes — the resolution asked for by the tag's full name,
"#"-carrying names included, never a prefix — and a moved tag, a
failed or missing lookup, a lookup that matched no exact ref (even
one whose only line carries the built commit's sha), and a failed
create all refused with the failing tool's error visible. What no
local test can prove is
the workflow's execution on hosted runners; that validation is the
authorized session's step on the remote draft (MOVE.md steps 3–4),
including the darwin state-walk cgo proof on a daemon-bearing macOS
machine — hosted macOS runners ship no Docker daemon, which is why
the workflow's own darwin smoke is `--help` only.

## 12. README rework — design record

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

## 13. OpenShift deployment-mode enablement — design record

The §7 roadmap item as built. The problem it solves: a consumer that
*deploys* in OpenShift mode cannot run here. The StackRox charts with
`env.openshift` unset auto-detect OpenShift from the served
`config.openshift.io/v1`, then apply the objects that follow —
observed live: ServiceMonitor and PrometheusRule into
`openshift-monitoring`, rejected because no `monitoring.coreos.com/v1`
CRDs exist. The motivation is CI parity: promoting this substrate to
carry part of StackRox's real-OCP verification means running the same
`env.openshift=true` values real OpenShift CI runs, so the code path
under test is the production one. The substrate's OpenShift-ness
until now serves monitored workloads (the CO proof); this item makes
it serve deploying ones.

Standing decisions, made up front:

- **SCC set membership** — every `scc-*` manifest the pinned
  kube-apiserver-operator commit's bootkube bindata ships (13:
  anyuid, hostaccess, hostmount-anyuid, hostmount-anyuid-v2,
  hostnetwork, hostnetwork-v2, nested-container, nonroot, nonroot-v2,
  privileged, restricted, restricted-v2, restricted-v3 — there is no
  plain "hostmount" SCC; the scoping brief's "14" counted a manifest
  the commit does not carry, caught at the first regeneration).
  Grounding: that directory is what OpenShift itself installs at the
  pinned commit, so the set is "the standard set" by construction, not
  a curated list that can lag a release. The `crb-*` manifests beside
  them (system:authenticated bound to restricted-v2/restricted-v3)
  stay out: without SCC admission the bindings are inert, and no
  grounded consumer need has appeared. The charts bind to nonroot-v2
  through Roles, which needs only the SCC object to exist.
- **Route CRD sourcing** — `routes.route.openshift.io` rides the
  openshift-api-crds layer's existing fetch pattern (CRDSources entry
  + generated digests + cache), because the pinned openshift/api
  module already carries the real manifest
  (`route/v1/zz_generated.crd-manifests/routes.crd.yaml`) and the
  layer's Established-plus-real-schema Verify already exists. No new
  sourcing machinery.
- **Route shim mechanics** — the shim is a per-Route NodePort
  Service, not a router Deployment. Each Route's backing Service is
  named `<route-name>-route-shim`, carries the target Service's pod
  selector and the Route's resolved backend port, is type NodePort,
  and is owned by the Route through an ownerReference (the
  apiserver's GC removes it when the Route goes). `status.ingress` is
  populated the way the real router shapes it — host, routerName
  "default" (the IngressController the domain is read from),
  wildcardPolicy, the Admitted condition — through the status
  subresource. The domain comes from the `IngressController default`
  object the platform-objects layer already applies
  (`apps.kind-platform.example.com`): that object is the router's own
  configuration, so the shim and the platform agree on one domain
  source instead of the layer adding a second one.
- **Route shim fidelity, recorded honestly** — the shim is not
  openshift/router. It runs no host-network router pods and
  multiplexes nothing by host: every Route gets its own NodePort, so
  a client reaches the backend at `nodeIP:nodePort` with any Host
  header, not through the DNS name in `status.ingress` (the kind
  node's IP is what resolves; the ingress host is the name a real
  cluster would publish). Every Route is effectively passthrough:
  edge and reencrypt termination, `insecureEdgeTerminationPolicy`,
  and TLS certificate management do not happen — the grounded
  consumer's default Route (StackRox central) is passthrough. A
  target Service with no pod selector (manually managed Endpoints)
  is refused with Admitted=False naming the reason: the shim routes
  by selector, not by endpoints. The charts' `central-reencrypt`
  Route (termination reencrypt) is still admitted — the NodePort
  carries the backend's own TLS untouched, which is exactly
  passthrough semantics applied to a reencrypt Route; recorded as
  the gap it is. The exposure authorization follows from the
  reachability model: whoever can create a Route in a watched
  namespace can expose any same-namespace Service the Route can
  name, through a NodePort reachable from outside the cluster —
  Route creation is itself the exposure grant, where real OpenShift
  stands the router's admission and cluster network policy between.
  The layer's own RBAC grants Route creation to no one (the
  controller reads and updates; the self-test probe's throwaway
  Route is applied through the admin credentials, not a grant), so
  who may expose what is the consumer's grant to make.
- **Monitoring sourcing** — the prometheus operator comes through
  OLM from a pinned operatorhub.io community-operators bundle, the
  Strimzi pattern whole: bundle digest pinned, `/manifests`
  committed, every CSV image reference verified an immutable digest
  and multi-arch (linux/amd64 and linux/arm64 — the arm64 gate), a
  self-assembled file-based catalog served by the pinned opm image,
  CatalogSource + OperatorGroup + Subscription, the bounded waits and
  the delivery gates. The monitoring.coreos.com/v1 CRDs ride the
  CSV's bundle — the OLM-native path, what a real cluster does —
  rather than a second pinned fetch: one sourcing story for the
  whole monitoring surface, and the CRDs are exactly the ones the
  pinned operator ships.
- **Monitoring namespace** — `openshift-monitoring`, because that is
  where the charts' OpenShift mode lands its ServiceMonitors and
  PrometheusRules (their templates name it literally), so the layer's
  proof objects and the consumer's objects meet in the namespace the
  consumer's templates already target.
- **Monitoring proof shape** — the proof ServiceMonitor and
  PrometheusRule are shaped like the charts' OpenShift mode (grounded
  in the pinned chart tarballs): ServiceMonitor in
  `openshift-monitoring` with a `namespaceSelector` naming the
  workload namespace, a `selector` on the workload's component label,
  a `/metrics` endpoint with a 30s interval; PrometheusRule in
  `openshift-monitoring` carrying a recording-rule group. The proof
  target is a tiny exporter the layer itself builds (the scc-admission
  precedent: embedded stdlib-only source, digest-pinned builder,
  content-hashed tag) — not a third-party image, so the scrape
  assertion depends on nothing the layer does not own. The
  assertions run through the Prometheus HTTP API
  (`/api/v1/query` for the target's `up`, `/api/v1/rules` for the
  rule group), queried host-side through the apiserver's service
  proxy — no extra client pod, no port-forward.
- **Monitoring fidelity, recorded honestly** — the monitoring stack
  is not cluster-monitoring. One Prometheus instance serves the
  cluster, taking its ServiceMonitor and PrometheusRule inputs from
  `openshift-monitoring` alone (namespace selectors on the
  well-known `kubernetes.io/metadata.name` label —
  cluster-monitoring's `openshift.io/cluster-monitoring` tenant
  label is not reimplemented), and the operator's watch is scoped to
  the same namespace through the committed CSV's `--namespaces`
  argument, so the instance's input surface is exactly the trusted
  namespace: whoever can create a ServiceMonitor or PrometheusRule
  in `openshift-monitoring` controls what this instance scrapes and
  which rules it evaluates, and a multi-tenant consumer must treat
  monitoring.coreos.com creation there as it treats any other write
  grant in that namespace. What that scoping does not bound is
  recorded plainly: RBAC governs what the Prometheus pods can
  discover through the Kubernetes API, never what credentials a
  scrape configuration may use or what HTTP destinations it may
  reach — a writer inside the scope can point the instance's
  scrapes at anything the Prometheus pod can connect to. The
  instance denies file-backed scrape credentials
  (`arbitraryFSAccessThroughSMs.deny`: the operator refuses a
  selected ServiceMonitor whose endpoints carry a `bearerTokenFile`
  or a TLS config naming files — the channel to the files the
  Prometheus pod reads, its mounted ServiceAccount token among
  them), while secret-backed credentials and every other endpoint
  field stay the writer's to choose. The operator keeps its
  cluster-wide RBAC (the CSV's clusterPermissions, which OLM binds
  with a ClusterRoleBinding regardless of the OperatorGroup's
  scope) and its kubelet controller still writes its kube-system
  Service: the watch scope bounds what the operator reconciles, not
  what its identity may do, so `openshift-monitoring` itself must
  be a trusted namespace on any consumer cluster. The denial is
  the layer's one divergence from the platform instance's own
  posture: real OpenShift's `prometheus-k8s` leaves it unset,
  because the service-ca file machinery its pod mounts is exactly
  what the charts' ServiceMonitors name — so the charts'
  file-referencing monitor is accepted by the served CRDs here but
  refused at selection, which is the service-ca fidelity gap
  recorded below, not a half-imitation. The proof endpoint scrapes
  plain HTTP (the charts' ServiceMonitor endpoints carry service-ca
  TLS with certificate files mounted inside the platform Prometheus
  pod — machinery that exists only in cluster-monitoring, so the TLS
  shape is the recorded gap, not a half-imitation), and there is no
  Alertmanager, no telemetry stack, no user-workload monitoring
  split. What is proven: the CRDs the charts apply exist and accept
  their objects, a ServiceMonitor of the charts' shape is selected
  and scraped, and a PrometheusRule of the charts' shape is loaded.
- **Layer wiring** — registration order grows to
  config-openshift, node-labels, olm, openshift-api-crds,
  platform-objects, scc-admission, route-shim, monitoring:
  route-shim needs only the Route CRD (openshift-api-crds precedes
  it), monitoring needs olm. Both sit after scc-admission, which
  stays "last by convention" no longer — the convention becomes
  "dependency-safe order, documented at the registration site". The
  full profile grows by two layers; the minimal profile is unchanged.
  Existing full-profile clusters refuse reuse after the upgrade
  (kind-ocp never adds layers to a live cluster) — delete and
  re-create, by design.

Per-increment sections land below as the increments land.

### The standard SCC set (increment 1)

- The set is `UpstreamSCCNames` in `internal/layers/platformobjects`
  (pins.go): 13 SCCs, alphabetical. The scoping brief's "14 scc-*
  manifests at that commit" was off by one — there is no plain
  "hostmount" SCC in the bootkube bindata (the live directory listing
  names 13 `scc-*` files plus two `crb-*` ones), and the first
  regeneration fetch refused the phantom 14th with a 404. The
  membership rule stands unchanged: everything the directory ships
  under `scc-*`, no curation.
- `AssembleSCCsAsset` now takes the whole set (a name-keyed map):
  every `UpstreamSCCNames` entry must be present and pass
  `ValidateSCCManifest`, entries outside the set are refused (a
  caller and the pin table drifting apart is an error, not a silent
  drop), the manifests are assembled in set order, and the assembled
  stream is validated to decode to exactly the set — the
  lost-terminal-newline class of breakage still dies at assembly
  time. The header lists every source path.
- tools/regenerate fetches the 13 manifests (fixtures
  `scc-<name>.yaml`, 11 new), assembles through the shared function,
  and writes; tools/check-pins serves the same list —
  `managedSCCNames` is now the pins package's own list, so the
  checker, the writer, and the layer's fixture tests read one
  constant. The committed `sccs.yaml` carries the 13 documents.
- The layer's Apply and Verify needed no structural change — the
  create-semantics loop and the per-object field check were already
  generic over the asset's contents; the wording that said "two SCCs"
  is updated everywhere it appeared (package doc, README layer table
  included, so no false claim survives the increment).
- Verified live (2026-12-01, Docker Desktop 28.1.1): `make regenerate`
  produced the asset and fixtures from the pinned commit; the
  hermetic suite passes (`go test ./...`, golangci-lint 0 issues);
  the Docker-gated integration test `TestCreateWithPlatformObjectsLayer`
  passed (108 s) — create installs all 13 ("installed the
  SecurityContextConstraints sccs=13 recreated=13" on the reconcile
  run, 12 after the tamper regression deletes one), verify passes,
  and the tamper-recovery path converges; `make check-pins` exits 0
  with the platform-objects entry reporting current over the
  13-manifest comparison in both directions. The create-cost delta
  of the larger set is unmeasurable in the layer's apply step
  (~100 ms for 13 creates and status writes); §5.2's re-measure
  stays with increment 5, where the layers that actually cost
  (two image builds, an OLM install) land.

### The Route CRD (increment 2)

- `routes.route.openshift.io` is the 19th row of the
  openshift-api-crds layer's `CRDSources` — the route group last,
  after config, operator, and security, matching the table's
  group-ordered comment. The pinned openshift/api module carries the
  real manifest at
  `route/v1/zz_generated.crd-manifests/routes.crd.yaml`, so the
  existing machinery covers it with no new sourcing code: the
  regenerated pin file records its digest, the per-commit cache
  stages it, the Established wait polls it, Verify's real-schema
  check reads it, and the weekly Cincinnati comparison fetches it
  with the rest. The size bound is unchanged (196809 bytes — the
  Route manifest is 39673, well under the largest).
- The layer stays CRD-only. It reads nothing from platform-objects
  and creates no objects; the IngressController-domain dependency
  the route-shim layer (increment 3) has lives in that layer alone,
  so a custom profile running openshift-api-crds without
  platform-objects keeps working. The increment-3 checklist now
  defines the no-domain case (a Route with no `spec.host` and no
  `IngressController default` to read: Admitted=False naming the
  missing domain source — the shim never invents a domain).
- The Route CRD supersedes no placeholder — config-openshift serves
  no Route API — so it installs fresh over nothing. The
  downgrade-realness regression keeps covering the config group's
  CRDs; the Route entry's realness rides the same per-version schema
  check (TestCRDSourcesAgainstModule runs realCRDSchema over the
  module's Route manifest).
- Every "18 CRDs" reference in code, comments, and docs is now 19:
  the layer's doc comments, the cache's, the pin tool's, check-pins'
  inventory entry name ("openshift/api CRDs (19 consumed
  manifests)") and its test fixtures, the integration test's
  independent name list, README (network endpoints, layer table,
  pins table), and this plan. README's "no Route API is applied"
  limitation claim became false the moment this landed, so it is
  rewritten to the true claim (the API is applied, no router serves
  it — reachability is increment 3's); the Strimzi example's
  equivalent claim got the same rewording — increment 3 reworks both
  again for the shim's NodePort reachability, per increment 5.
- The integration test grew one live use beyond the table: a
  passthrough Route of the shape a deploying consumer's OpenShift
  mode creates round-trips through the served schema (spec.host
  preserved, `status.ingress` empty — nothing serves Routes yet),
  then is deleted. The route-shim layer's self-test probe (a Route
  reached through its NodePort) is the increment-3 proof.
- Folded in from the increment-1 gates: `AssembleSCCsAsset`'s two
  drift refusals (a missing set member, a manifest outside the set)
  now have direct subtests naming the culprit; the SCC membership
  assertion in the layer's asset tests is anchored independently of
  `UpstreamSCCNames` (the recorded `scc-*.yaml` fixture inventory on
  disk — a name dropped from the list and regenerated leaves a
  stale fixture behind, which now fails the test); the stale
  two-SCC embed comment on `assets.PlatformObjectsSCCs` names the
  13-manifest set it actually embeds.
- Verified live (2026-12-01, Docker Desktop 28.1.1): `go generate`
  rewrote the pin file (19 digests, largest manifest 196809 bytes)
  with the Route digest matching an independent hash of the module's
  manifest bytes; the hermetic suite passes (`go test ./...`,
  golangci-lint 0 issues); the Docker-gated integration test
  `TestCreateWithOpenshiftAPICRDsLayer` passed (44.5 s) — the cold
  run fetches and applies `crds=19` from the pinned commit, the
  reconcile run serves them `fromCache=true`, the smoke Route
  round-trips, and the downgrade regression still FAILs Verify and
  recovers; `go run ./tools/check-pins` exits 0 with the
  openshift/api entry reporting "19 CRD manifest digests, verified
  at fetch" over a live 19-manifest comparison (its drift verdict —
  5 changed manifests at the newest stable payload's commit — is
  the same signal the 18-manifest comparison already reported, with
  the Route manifest among the unchanged).

### The Route shim (increment 3)

- The layer is `internal/layers/routeshim`, registered after
  scc-admission (the Route CRD it needs precedes it; the registration
  comment at `internal/builtin` now documents dependency-safe order
  instead of "scc-admission last by convention"). The controller
  source is `assets/route-shim` — a standalone stdlib-only module
  (main, kubehttp, reconcile, loop), in place a normal tested package
  of this repo, copied into the docker build context the way
  scc-admission's webhook source is: digest-pinned builder (its own
  constant, same digest as scc-admission's today, bumpable alone),
  content-hashed tag (`localhost/kind-ocp/route-shim:sha256-…`),
  `imagePullPolicy: Never`, scratch final stage.
- The controller polls (2 s interval, a list per watched namespace —
  no watch stream, so no resourceVersion bookkeeping), and every
  reconcile re-reads the Route's own inputs, so backend and domain
  changes converge within one interval. Readiness (`/healthz` on
  8081) turns ready only after one full pass over every watched
  namespace succeeds. Its RBAC is exactly what the reconcile issues:
  get/list routes, update routes/status, get/create/update/delete
  services in each watched namespace, plus get on
  ingresscontrollers/default alone (`resourceNames`) in
  openshift-ingress-operator. No Secrets, no pods, no watch verbs.
  The domain-read Role and its binding carry their own name
  (`route-shim-controller-domain`), distinct from the
  watched-namespace pair's: a watched namespace may legitimately be
  the domain-read namespace itself, and the two Roles then coexist
  there instead of colliding on one object (one object cannot carry
  two rule sets, and the drift check would fail both readings of
  it).
- The verdict core (`assets/route-shim/reconcile.go`) is pure —
  Route, target Service, and domain in; verdict, Service shape, and
  status shape out — and the refusal set is: edge termination (the
  shim cannot terminate TLS, and an edge Route's backend port is
  plain HTTP, so the Route's HTTPS contract is unservable — refused
  rather than silently forwarded), a selectorless backend (the shim
  routes by the Service's pod selector, not by Endpoints), a missing
  backend, an unresolved targetPort (including no spec.port over a
  multi-port Service — one NodePort per Route, so ambiguity is
  refused, not guessed), a selected backend port that speaks a
  non-TCP protocol (UDP, SCTP — reason `UnsupportedProtocol`; the
  shim forwards TCP only, the transport the real router forwards,
  so it never admits a UDP backend behind a TCP NodePort — the
  transport is part of `serviceMatches` too, so protocol drift
  under an owned Service is repaired rather than kept admitted with
  the wrong transport), a non-Service target kind, a backend name
  that is not a Service name (the CRD requires only that
  `spec.to.name` be nonempty — no pattern — and the reconcile
  interpolates that value into its authenticated Service GET, so the
  loop reads the backend only under a name that can be a Service
  name, every real Service name passing that check, and decide
  refuses everything else before any request is built), an explicit
  zero `spec.to.weight` (the API's "send no traffic to this backend"
  — the weight decodes as a pointer so omitted, the CRD's stored
  default of 100, and explicit zero stay distinct; a disabled
  backend is refused, never exposed), a Route name too
  long for the derived Service name, a hostless Route with no domain
  source (Admitted=False, reason `NoDomainSource`, message naming the
  IngressController default in openshift-ingress-operator — the shim
  never invents a domain), a foreign Service under the derived name
  (never modified, reason `ServiceNameCollision`), and a Service
  still owned by a previous Route instance of the same name (the
  garbage collector's to remove, reason `StaleOwnedService`). A
  refusal removes the owned NodePort first — never admitted with an
  exposure standing. The Route-only refusals (`routeOnlyRefusal`,
  `decide`'s head — the name, kind, weight, termination, and
  derived-name checks) are resolved by the loop before any cluster
  input is read, so a read that fails for its own reasons cannot
  leave standing an exposure the Route itself already refuses. The
  no-domain refusal leaving no owned NodePort
  is unit-tested at both levels (the verdict and the loop against
  the fake apiserver).
- Admitted Routes get the owned Service `<route-name>-route-shim`
  (type NodePort, the target Service's selector copied, the
  spec.port.targetPort resolved against that Service's ports — a
  name matches a Service port name and carries its pod targetPort
  through, a number matches a pod port, an unset spec.port takes a
  single-port Service's one port), owned through an ownerReference
  naming the Route's UID with `controller: true`, so the apiserver's
  GC removes it with the Route and a recreated Route can never
  inherit the predecessor's Service. Updates carry the stored
  clusterIP and the allocated nodePort (an update that dropped them
  would churn the exposure or be rejected); deletes are
  UID-preconditioned. `status.ingress` is written through the status
  subresource — host (spec.host, else `<name>-<namespace>.<domain>`
  read live from the IngressController default), routerName
  "default", wildcardPolicy, the Admitted condition — and the write
  is skipped when the stored status already says it, so a settled
  cluster costs the poll nothing but reads.
- The controller never decodes Route TLS key material: its route
  type carries `spec.tls.termination` and nothing else under
  spec.tls (a render_test pins this against the embedded source), so
  certificate and key fields can never be logged. Route read access
  still includes those fields — CI credentials should be disposable,
  the same caution the CRD's schema implies.
- The self-test probe (Apply and Verify, per watched namespace) is
  the exposure path itself: a serving pod and Service, a throwaway
  Route with an explicit host (so the probe passes in any profile,
  including one without platform-objects — the hostless domain path
  is the integration suite's proof), a bounded wait for admission
  and the owned NodePort, a client pod fetching the response through
  nodeIP:nodePort, and a cleanup that deletes every probe object
  under a UID precondition and then waits for the GC to remove the
  owned Service with the deleted Route — the ownership design's
  live proof. Probe objects carry a `route-shim.kind-ocp.io/
  self-test` label whose value is the run's token; an interrupted
  run's leftovers are removed by the next run before anything is
  created — but only once no live run can still own them (an age
  gate: one run's objects live at most its budget plus the GC wait,
  so only older labeled objects are swept, and a concurrent run's
  fresh objects are never touched; a missing creation timestamp is
  never stale), and a cleanup deletes an object only under the UID
  its create returned, as the delete's precondition — a create
  that failed (an AlreadyExists names a name collision) or was
  never attempted leaves the name entirely alone, deletion and
  wait both, however it is labeled: the token derives the object
  names as well as the labels, so a read of the label cannot tell
  another run under the same token from this one. A crashed probe
  can therefore neither wedge the next one nor leak an exposure,
  and two overlapping probes (Verify against a running Apply,
  say) cannot delete each other's objects even on a token
  collision. Verify also reads
  the stored RBAC back and fails on drift from the rendered shape
  (the scc-admission registration precedent: server-side apply
  preserves a foreign manager's fields, and a broadened Role is a
  security-relevant drift a passing probe says nothing about), and
  binds its probe to the cluster instance exactly as scc-admission
  does.
- Scope: `watchedNamespaces` (default `[default]` — the consumer-
  neutral Kubernetes namespace, created if absent; a consumer
  releasing its Routes elsewhere overrides it, and the StackRox
  example sets `stackrox`, where its charts release). The RBAC, the
  poll, and the probe are all scoped to that list. A namespace that
  leaves the list keeps its Role and objects, merely unwatched —
  the layer never deletes a namespace (the scc-admission
  precedent).
- The strimzi example's workload wording carry-over from
  increment 2's review was left for increment 5's README/docs pass;
  the smoke-Route assertions carry-over (backend name, passthrough
  termination, NestedSlice type errors) is folded into
  `TestCreateWithOpenshiftAPICRDsLayer`.
- Verified live (2026-12-01, Docker Desktop 28.1.1): the hermetic
  suite passes (`go test ./...`, golangci-lint 0 issues), including
  the controller's decision table (every refusal), the loop against
  a fake apiserver (create, converge, idempotence, refusal-removes,
  collision, stale-owner, backend update, preconditioned delete),
  and the layer's converge/verify against a fake that simulates
  kubelet, controller, and GC. The Docker-gated integration test
  `TestCreateWithRouteShimLayer` passed (71.9 s) on the
  three-layer profile [openshift-api-crds, platform-objects,
  route-shim]: the controller image built at create (3.9 s) and
  loaded, verify passes, and independently of the layer's own probe
  the test proved the controller Deployment Available with the
  content-hashed image, the hostless Route admitted with the
  domain-derived host (`it-route-shim-stackrox.apps.
  kind-platform.example.com`), the owned Service's shape (NodePort,
  copied selector, resolved port 80→8080, the Route's
  ownerReference), the response `route-shim self-test ok` fetched
  through nodeIP:nodePort by a client pod, both live refusals (edge
  → `UnsupportedTermination`, selectorless backend →
  `UnsupportedBackend`) leaving no owned Service, and the GC
  removing the owned Service with the deleted Route.
- Acceptance round 2026-12-01 (the probe-reliability fix): the
  round's only blocking finding was the probe's own client. The
  fetch was one non-retried GET in a Never-restart pod through a
  freshly programmed NodePort, and a fresh NodePort can refuse the
  first connections for seconds — the kube-proxy/endpoints
  programming window. Observed live: the instrumented first fetch
  through a freshly admitted Route's NodePort was refused in 2 of 2
  runs (`connect: connection refused`), and the layer's Verify
  probe failed on 2 of 3 runs in the no-domain profile, each failure
  landing right after Apply's probe had released its nodePort (port
  reuse the likely window) — create and verify intermittently
  failing healthy clusters. `waitForPodSucceeded` compounded it:
  it kept polling a permanently Failed pod until the whole budget
  burned, so each flake also cost the full two minutes. The fix, at
  the controller side so the layer's probe and the integration
  suite's fetches are covered together: the fetch mode retries a
  connection that was never established (a dial-phase failure — a
  retry cannot repeat a delivered request) within a bounded 30 s
  window, 250 ms apart, while an HTTP answer is a verdict and is
  never retried; the content-hashed tag rolled the image
  automatically. `waitForPodSucceeded` now stops on the terminal
  Failed phase and names the fetch's exit in seconds. Hermetic
  regressions, each proven to bite by mutation: the refused-then-
  serving fetch (with the retry compiled out it fails exactly as
  observed), the non-retried HTTP answer (exactly one request), the
  bounded give-up, and the fast-failing probe against the fake
  apiserver (with the stop-on-Failed reverted, the failure burns the
  whole budget). The round's throwaway no-domain repro was promoted
  into the suite as `TestRouteShimWithoutPlatformObjects`: the
  custom profile [openshift-api-crds, route-shim] creates and
  verifies (Verify's probe running at the flake's own timing, right
  after Apply's probe released its nodePort), the hostless Route is
  refused live with the reason and the message naming the
  IngressController default and no owned Service left, the
  explicit-host Route is admitted and its response fetched through
  the fresh NodePort at the probe's own timing, and the GC collects
  the owned Service with the deleted Route. One reading note for
  anyone asserting on the refusal status: unstructured's
  NestedString cannot index a slice with string keys in this
  apimachinery — read the conditions through the marshaled status
  JSON, or the message reports missing what is present. Re-verified
  live (Docker Desktop 28.1.1): the hermetic suite and lint clean,
  `TestCreateWithRouteShimLayer` PASS (68.1 s, the rebuilt image),
  `TestRouteShimWithoutPlatformObjects` PASS twice (60.1 s, 60.2 s —
  the flake's timing passing repeatedly), and
  `TestCreateDefaultCountFullProfileAndVerify` PASS (148.3 s) with
  all seven layers on both clusters.
- Review round 2026-12-01 (three P1 findings and one simplicity
  finding, all fixed):

  1. *Probe overlap.* The leftover sweep deleted every
     probe-labeled object regardless of age or owning run, so two
     overlapping probes deleted each other's objects (the reviewer's
     live repro: Verify B started once Verify A's serving pod
     appeared; B passed, A timed out on a Route that no longer
     existed). Separately, the cleanup deleted by name whenever a
     create returned no UID — including on an AlreadyExists — so a
     foreign object under one of the probe's names could be deleted
     by a failed run. Fixes: the sweep is age-gated (one run's
     objects live at most its budget plus the GC wait, so only
     labeled objects older than that bound are swept — a concurrent
     run's fresh objects are never touched, and a missing creation
     timestamp is never stale, because the sweep deletes only what
     it can prove no run owns), and a cleanup without a
     create-returned UID deletes only after a read proves the object
     carries this run's token (the label's value), preconditioned on
     the UID that read observed; anything else under the probe's
     names is foreign and is left entirely alone, deletion and wait
     both, and the owned-Service wait runs only when this run owned
     and deleted its Route. Regressions, each proven to bite by
     mutation: the concurrent run's fresh objects survive (with the
     age gate removed they are swept — the reviewer's exact
     observation), the crashed run's stale leftovers are still swept
     (with the sweep disabled they survive), foreign objects under
     every probe name survive a cleanup that cannot prove ownership
     while token-carrying ones are removed (with the proof reverted
     to delete-by-name, all four foreign objects are deleted), and
     the failed-create path end to end (a foreign pod holds the
     probe's serving-pod name; the probe fails naming the
     conflicting create and the foreign pod survives). The fake
     apiserver now stamps creationTimestamp on create — the apiserver
     behavior the age gate reads — and reads a bare label-selector
     key as existence, the way the real apiserver does.
  2. *A non-TCP backend was admitted as TCP.* The decision read the
     selected Service port's protocol and discarded it; live, a
     UDP-only Service on 53→5353 got Admitted=True and a TCP NodePort
     to 5353. Fixes: the selected non-TCP port is refused (reason
     `UnsupportedProtocol`, message naming the transport, the port,
     and `spec.port.targetPort` as the way out; an unset protocol is
     the API's TCP default and is admitted), the refusal removes any
     previously owned NodePort through the existing refusal path, and
     `serviceMatches` includes the transport so protocol drift under
     an owned Service is rewritten instead of kept admitted with the
     wrong transport. Regressions at both levels, mutation-checked:
     the decide table (UDP, SCTP, the mixed-protocol Service with
     its TCP port selected and its UDP port selected, the
     unset-protocol default), the loop against the fake apiserver
     (the refusal removes the exposure, the backend returning to TCP
     converges, a corrupted stored protocol is repaired), and the
     integration suite's live refusal table grows the UDP case.
  3. *A valid setting collided the RBAC.* `watchedNamespaces:
     [openshift-ingress-operator]` rendered the domain Role and the
     Route Role with the same namespace and name; the stored object
     carries one rule set, so the drift check failed both readings
     and Apply could never succeed. Fix: the domain Role and its
     binding carry their own name,
     `route-shim-controller-domain`; the drift check reads both
     names, and a watched namespace that is the domain-read one
     simply holds both. Regressions, mutation-checked (reverting the
     name fails them): the render-level distinctness and
     no-duplicate-object tests, and converge end to end with the
     domain namespace watched.
  4. *Simplicity gate.* The `builderImage` setting is gone — a
     caller-supplied builder added a Dockerfile input, a reference
     parser, tests, and docs that no requirement needed. The pin
     stays the layer's own constant (`DefaultBuilderImage`,
     bumpable alone; the image tag still derives from the rendered
     build context, so a bump rolls the image), and the unknown key
     is rejected like any other. Status comparison and serialization
     now share one typed desired ingress (`desiredIngress`):
     transition times, idempotence, and the wire shape preserved
     without the marshal-then-unmarshal on every settled Route poll.
     scc-admission's `builderImage` setting — from its own gated
     increment — is untouched; the same argument would apply there,
     but that layer's configuration is not this increment's to
     change.
  5. *P2, the exact fetch budget.* The retry window now bounds the
     whole fetch mode: every attempt carries the remaining window as
     its request deadline, so a final attempt started just before
     the deadline — a port that starts accepting but never answers —
     is cut at the deadline instead of spending a whole request
     timeout beyond it. Regression: with the old loop the new test
     fails at 30.25 s; with the fix it finishes inside its 300 ms
     window. The dial-only retry and the terminal-Failed behavior
     are unchanged.

  Verified live (2026-12-01, Docker Desktop 28.1.1): the hermetic
  suite fresh (`-count=1`) passes, golangci-lint reports 0 issues,
  `go vet` is clean including the integration tag, and check-pins
  exits 0. `TestCreateWithRouteShimLayer` PASS (66.6 s, the rebuilt
  content-hashed image `sha256-7b5094361ab8214c`, the live UDP
  refusal in the table), `TestRouteShimWithoutPlatformObjects` PASS
  (61.4 s), and `TestCreateDefaultCountFullProfileAndVerify` PASS
  (151.9 s) with all seven layers on both clusters.
- Re-review round 2026-12-01 (one P1, one simplicity finding, one
  P2, all fixed):

  1. *The token proved the wrong thing.* The same 32-bit token
     supplied the probe's object names and its ownership proof, so
     two runs that minted the same token were indistinguishable to
     the cleanup: the second run's serving-pod create failed with
     AlreadyExists, and its cleanup then read the first run's
     label, matched its own token, and deleted the first run's
     objects — including names the second run had never attempted
     to create. The UID precondition protected against replacement,
     not mistaken ownership. Fix: the create-returned UID is the
     cleanup's whole authority. An object is deleted only under
     the UID its own create returned (the delete preconditioned on
     it, the removal confirmed by read); a create that failed or
     was never attempted leaves the name entirely alone, however
     it is labeled — the crashed-run leftovers those names may
     hold are the next run's age-gated sweep's business,
     unchanged. The token now only names and labels. The fake
     apiserver honors the apiserver's UID precondition on deletes,
     so the preserved mechanism is pinned at the fake level too.
     Regressions, each proven to bite by mutation (the pre-fix
     token proof restored in a scratch copy): the same-token
     collision end to end — a planted concurrent run under the
     probe's pinned token survives the failed probe, no delete
     issued — and the cleanup's three cases: no create-returned UID
     deletes nothing and attempts nothing, create-returned UIDs
     delete, and a create-returned UID the stored object no longer
     carries is rejected by the precondition (with the
     precondition removed from deletePod, the replaced object is
     silently deleted and the cleanup reports success — the exact
     hole the mechanism closes).
  2. *Simplicity gate: one delete path, one cancellation detach.*
     `resolveUID`/`deleteIfOurs` needed their own set of
     resource-specific GET closures although the delete helpers
     already carried the same GETs; the create-returned-UID rule
     removes the read-based ownership proof entirely, and with it
     both layers — the cleanup is now four guarded,
     UID-preconditioned deletes plus the owned-Service wait.
     `deleteNamed` no longer detaches from its parent's
     cancellation: the sweep's deletes run under the probe's own
     deadline and stop with its cancellation (previously a sweep
     delete outlived both the probe's deadline and the cleanup's
     enclosing one, contradicting the age gate's lifetime bound),
     while the cleanup path still detaches — once, at its entry.
     Regression, proven to bite by mutation (`WithoutCancel`
     restored in `deleteNamed`): a sweep cancelled mid-delete
     aborts the in-flight delete and names it — the mutated sweep
     finishes the delete and dies on the next list instead, which
     the test distinguishes by requiring the failure to be the
     delete's, not the list's.
  3. *P2: the drift recovery named the wrong object.* The message
     named both RBAC pairs but the sample delete command always
     selected the watched pair's name — for drift on the domain
     pair it was a command for the wrong object. The command now
     carries a placeholder for the drifted object's name, as the
     failing lines name it. Regression: the drift test asserts the
     message never embeds one pair's name in the command (it fails
     against the old text).

  Verified live (2026-12-01, Docker Desktop 28.1.1, the daemon
  idle — the prior verify round's note about concurrent sessions
  checked first): the hermetic suite fresh (`-count=1`) passes,
  golangci-lint reports 0 issues, `go vet` is clean including the
  integration tag, and check-pins exits 0.
  `TestCreateWithRouteShimLayer` PASS (68.2 s),
  `TestRouteShimWithoutPlatformObjects` PASS (60.8 s), and
  `TestCreateDefaultCountFullProfileAndVerify` PASS (141.3 s) with
  all seven layers on both clusters. The controller image's
  content hash is unchanged (`sha256-7b5094361ab8214c`): the round
  touches the host-side probe and an error message, not the
  controller source.
- Second re-review round 2026-12-01 (one P1, one P2, both fixed):

  1. *The sweep treated label presence as ownership.* The leftover
     sweep listed everything carrying the probe label and deleted
     what was old; for an unrelated workload object carrying the
     label the sweep read and used that very object's UID, so the
     precondition succeeded — it prevented deleting a replacement,
     not deleting the wrong object. Fix: the sweep takes an object
     only at the reserved, kind-specific probe names its own label
     token derives — `probeName(token)` for the Service, the Route,
     and the serving pod; `probeClientName(token)` for the fetch
     client pod, a pod's name alone, which no Service or Route ever
     takes — and only under a well-formed token: eight lowercase hex
     characters, the only shapes `probeToken` mints. The age gate and
     the UID preconditions are unchanged, and the reserved names are
     documented as the probe's reservation: a workload that takes one
     and labels itself with the matching token is impersonating the
     probe, and no check can tell it from a leftover. The planted
     runs in the sweep tests now mint valid tokens, so those tests
     pin the age gate for correctly named objects, not the token
     gate. Regression (`TestTheSweepSparesLabeledNonProbeObjects`),
     with every gate proven to bite by mutation in a scratch copy:
     aged labeled non-probe objects — an arbitrary name under a valid
     token, a probe-shaped name under a value no run can mint, a
     probe-shaped name under another run's token, the client pod's
     reserved name on a Service, arbitrary Service and Route names —
     all survive alongside the genuine leftovers removed, with the
     sweep issuing exactly the genuine run's four deletes (with both
     checks removed — label presence alone restored — all six
     impostors are swept, ten deletes; with token validity alone
     removed, the non-token impostor is swept; with the name check
     alone removed, the arbitrary-name and cross-kind impostors are
     swept).
  2. *P2: the cancellation regression depended on HTTP response
     scheduling.* The test released the fake apiserver's parked
     DELETE immediately after cancelling, so the sweep's return could
     ride on the released response rather than the client's
     cancellation — a sweep that completed its delete server-side
     and failed on the next read would pass the same assertion. Fix:
     the parked response is held until the sweep returns or the test
     times out, then released unconditionally (the parked handler
     completes its delete then, and the test's server cleanup does
     not wait on it): the only way the sweep can return is the client
     aborting the request on the probe's cancellation, which is the
     asserted behavior, without implying that an already-submitted
     Kubernetes delete is rolled back. Regression, proven to bite by
     mutation (`WithoutCancel` restored in `deleteNamed`): the
     detached sweep never returns while the response is held — the
     test fails at its timeout instead of passing through the
     released response. Two hundred race iterations pass.

  Verified live (2026-12-01, Docker Desktop 28.1.1, the daemon
  idle — 0 containers — checked before the runs): the hermetic suite
  fresh (`-count=1`) passes, golangci-lint reports 0 issues, `go
  vet` is clean including the integration tag, and check-pins exits
  0. `TestCreateWithRouteShimLayer` PASS (73.1 s),
  `TestRouteShimWithoutPlatformObjects` PASS (61.2 s), and
  `TestCreateDefaultCountFullProfileAndVerify` PASS (138.6 s) with
  all seven layers on both clusters. The controller image's content
  hash is unchanged (`sha256-7b5094361ab8214c`): the round touches
  the host-side sweep and its tests only — `assets/route-shim` is
  untouched in the diff.
- Security round 2026-12-02 (three P2 findings, all fixed, plus the
  round's non-blocking test hygiene folded in):

  1. *The backend name reached the request path unvalidated.* The
     pinned Route CRD requires only that `spec.to.name` be nonempty
     — no pattern — and the reconcile interpolated that value
     straight into the authenticated Service GET. RBAC bounds what
     the account may read, but nothing enforced the
     same-namespace, single-Service lookup contract: a
     traversal-shaped name escapes the services collection, and
     under mutation (the guard removed) the GET was observed landing
     on `/api/v1/namespaces/secrets/kube-system`. Fix: the loop
     reads the backend only under a name that can be a Service name
     (`validDNS1123Label`, the existing helper — every real Service
     name passes it, the apiserver requires a stricter DNS label,
     and everything it rejects could never name the one Service the
     lookup means), and decide refuses everything else (reason
     `UnsupportedBackend`, message naming `spec.to.name` and the
     rule it broke), so the normal refusal path also removes a
     previously owned NodePort. Regressions at both levels,
     mutation-checked: the decide table (path separators, a dotted
     name, an over-long name), the message test, and a loop test
     asserting no recorded request carries the malformed name (with
     the loop guard removed it fails on the traversal GET; with the
     decide check removed it fails on the refusal reason).
  2. *A disabled backend was still exposed.* The route type dropped
     `spec.to.weight`, and the CRD defines an explicit zero as "no
     traffic to this backend" (default 100 when unset) — so a Route
     that had turned its backend off kept a live NodePort to it. Fix:
     the weight decodes as a pointer, so omitted (the CRD's default,
     stored as 100 by the apiserver) and explicit zero stay distinct;
     explicit zero is refused (`UnsupportedBackend`, message naming
     `spec.to.weight` and the no-traffic contract), and the refusal
     path removes a previously published NodePort. Regressions,
     mutation-checked (the check removed: a zero-weight Route owns a
     NodePort, and the enabled-to-disabled transition leaves it
     standing): the decide table (zero refused; a stored default 100
     and the smallest enabled weight 1 admitted), the message test,
     and two loop tests — the initial refusal (no create of any kind
     reaches the wire) and the enabled-to-disabled transition
     (exposure removed, condition False naming the weight).
  3. *Verify could launch a drifted image.* Verify accepted any
     first-container image carrying the local prefix and passed that
     Deployment field to the probe, which launches pods with pull
     policy Never: PullNever prevents a pull, not the execution of
     another image already on the node. Fix: the Deployment's image
     must equal `imageRef()` exactly — the reference this binary's
     embedded controller source and builder pin derive, the same
     drift-as-failure reading the stored-RBAC check takes — and the
     probe is handed `imageRef()` itself, never the Deployment's
     field, so a future loosening of the gate cannot turn the probe
     into a launcher for whatever a drifted Deployment names.
     Regression, mutation-checked (the prefix check restored: verify
     passes on the drifted image): a converged cluster whose
     Deployment is rewritten to a prefix-matching substitute fails
     verify naming both references, and the verify path issues no
     create at all.
  4. *Non-blocking hygiene from the round.* The fake apiserver's
     parked-DELETE channel is closed by a defer registered at its
     allocation (an early first-wait failure could previously leave
     a late handler parked past the test server's cleanup); the
     stale-leftover convergence fixture mints its token from
     `probeToken` itself instead of a hand-picked shape, so a
     generator change fails that test rather than silently sparing
     real leftovers; and that same coupling — `validProbeToken`'s
     shape rule accepting what the generator mints — is now
     test-pinned (a thousand minted tokens, all accepted) instead of
     comment-held. Its failure mode is under-reach (a surviving
     leftover), never a wrong deletion.

  Verified live (2026-12-02, Docker Desktop 28.1.1, the daemon idle
  — 0 containers — checked before the runs): the hermetic suite
  fresh (`-count=1`) passes, golangci-lint reports 0 issues, `go
  vet` is clean including the integration tag, and check-pins exits
  0; both changed packages pass under `-race`.
  `TestCreateWithRouteShimLayer` PASS (76.0 s),
  `TestRouteShimWithoutPlatformObjects` PASS (61.7 s), and
  `TestCreateDefaultCountFullProfileAndVerify` PASS (151.0 s) with
  all seven layers on both clusters, no leftover clusters after.
  The controller image's content hash rolled with the controller
  source, as the content-hashed tag is designed to make it:
  `sha256-7a0c44d3be8f45cc` (was `sha256-7b5094361ab8214c`).
- Review round 3 2026-12-02 (two P1 findings, both fixed, plus the
  carry-over live-refusal gap closed):

   1. *An unrelated lookup error could leave a disabled Route
      exposed.* The reconcile read its cluster inputs — the backend
      Service, and for a hostless Route the IngressController domain
      source — before deciding, so a Route whose own fields already
      refused it (an explicit zero weight, a malformed backend name)
      had its revocation held hostage by reads that cannot change the
      verdict: with the domain-read Role deleted (a 403, the Service
      and Route permissions still working), the pass errored out and a
      previously admitted NodePort stood. Fix: the Route-only checks
      moved into `routeOnlyRefusal` — `decide`'s head, the same checks
      and messages, one source of truth — and the loop resolves that
      refusal before either lookup, through the same removal and
      status path every refusal takes. The lookup guard at the backend
      read stays: the decision layer and the request path each carry
      their own name check, so weakening either cannot open the
      lookup. Regressions, mutation-checked (the early resolution
      removed: both tests fail on the 403 domain read exactly as the
      finding describes; `decide`'s head removed: every face-refusal
      decide-table entry and both message tests fail; the domain check
      swapped ahead of the head: the ordering entry fails alone): two
      loop tests — a disabled hostless Route and a name-corrupted
      hostless Route, each revoked and marked Admitted=False while the
      domain read fails, with no request consulting the source the
      verdict no longer needs — the face/input boundary itself pinned
      by `TestRouteOnlyRefusal` (an input-dependent refusal must not
      become a face refusal, or the loop would refuse without reading
      inputs that could yet heal), and a decide-table entry pinning
      that a face refusal outranks the missing-domain refusal.
   2. *Verify checked the first container, not the controller.* The
      image and pull-policy checks read `containers[0]`, so a sidecar
      carrying the expected image and policy in front of a drifted
      controller satisfied them — Verify could report it had checked
      the controller when it had checked another container, and probe
      beside it. Fix: the checks read the container named
      `controller` (`controllerContainerName`, the constant the
      Deployment render itself uses, so the two cannot drift apart),
      a Deployment carrying none is a failure naming it, and one local
      `want := imageRef()` serves both the comparison and the probe.
      Regressions, mutation-checked (position-based selection
      restored: both fail): a drifted controller behind a matching
      sidecar fails verify naming both references with no probe
      creates, and a renamed container fails verify naming the missing
      container, again with no probe creates.
   3. *The live refusal table gap, closed.* Both prior reviews
      observed that the explicit-zero and malformed-name refusals
      were proven hermetically and against the pinned CRD manifest
      but not against a served apiserver. Two table entries close it:
      the zeroweight entry proves the served CRD stores an explicit
      weight 0 verbatim (its default 100 applies only when the field
      is absent) rather than normalizing the disabled backend back
      on, and the badname entry proves the served CRD accepts a
      traversal-shaped `spec.to.name` (the pinned schema requires
      only nonempty) which the shim then refuses — no request ever
      carrying the name.

   Verified live (2026-12-02, Docker Desktop 28.1.1, the daemon idle
   — 0 containers — checked before the runs): the hermetic suite
   fresh (`-count=1`) passes, golangci-lint reports 0 issues, `go
   vet` is clean including the integration tag, check-pins exits 0
   (the four advisory drifts are the pre-existing ones — the
   openshift/api stable payload, the two crane versions, the CO
   content tag — untouched by this round), and both changed packages
   pass under `-race`. `TestCreateWithRouteShimLayer` PASS (68.8 s —
   the two new live refusal entries are inline in it, each required
   to be observed Admitted=False with reason UnsupportedBackend
   within its two-minute wait), `TestRouteShimWithoutPlatformObjects`
   PASS (59.7 s), and `TestCreateDefaultCountFullProfileAndVerify`
   PASS (149.2 s) with all seven layers on both clusters, no leftover
   clusters after. The controller image's content hash rolled with
   the controller source, as the content-hashed tag is designed to
   make it: `sha256-3aee2c55df33745a` (was
   `sha256-7a0c44d3be8f45cc`) — present in the live runs' build and
   load logs, with scc-admission's `sha256-d9685d286ef035bb`
   unchanged.
- Security round 2026-12-02, second (the revocation-ordering round:
  one P1, plus the P2 both gates named folded in):

   1. *A conclusively refused backend's revocation was held hostage by
      the domain read.* The loop read the backend Service and then,
      for a hostless Route, the IngressController domain — and a
      domain read that failed for its own reasons (the domain-read
      RoleBinding deleted, a 403, with the Route and Service
      permissions still working) exited the reconcile before decide
      could refuse. The owned NodePort carries a *copy* of the
      backend's old selector and is owned by the Route, not the
      backend, so deleting the backend Service left its pods exposed
      and the Route marked Admitted until the read recovered; a
      selectorless backend or an unresolved port had the same ordering
      problem. Fix: the backend checks moved into `backendRefusal` —
      decide's middle, the same checks and messages as before, one
      source of truth — and the loop resolves that refusal right after
      the backend read and before the domain read, through the same
      ownership-checked removal and status path every refusal takes.
      No domain value can change a verdict the backend's own state
      settles (every refusal's status carries no host), so the
      revocation no longer depends on an unrelated read's health at
      all. decide's refusal order became the loop's resolution order —
      the Route's face, then the backend, then the domain source — so
      each refusal is settled by inputs the ones before it already
      read; the one visible consequence is that a doubly-broken
      hostless Route (backend gone AND domain source missing) now
      reports the backend's reason, the author-actionable one, where
      it reported NoDomainSource before. Read errors stay distinct
      from absence on both reads: a backend GET that fails leaves the
      verdict unknown (the exposure may still be legitimate — the
      error propagates), and a domain GET that fails is an error,
      never a missing source. Regressions, each proven to bite by
      mutation via go test -overlay (the working tree untouched): with
      the early resolution removed, both new loop tests fail exactly
      as the finding describes — the reconcile fails on the 403 domain
      read and the previously admitted NodePort stands; with decide's
      order reverted (the no-domain check ahead of the backend
      checks), the new decide entry "a missing backend outranks a
      missing domain source" fails alone, returning NoDomainSource —
      the ordering contract pinned; with the no-domain check leaked
      into backendRefusal, the boundary test's healthy-backend entry
      fails ("refused by the backend ... want no backend refusal: the
      verdict needs the domain read") beside TestLoopCreatesAndConverges
      and every hostless loop test — the hole the boundary exists to
      prevent. The new tests: TestBackendRefusal (the face/input
      boundary pinned at the new level), and two loop regressions —
      TestLoopBackendLossIsRevokedWhenTheDomainReadFails (an admitted
      hostless Route, its backend Service deleted while domain reads
      403: revoked, Admitted=False/BackendNotFound, no domain GET
      issued, and both failures healing converges the Route back to
      Admitted=True, proving the early resolution leaves no wedge) and
      TestLoopSelectorlessBackendIsRevokedWhenTheDomainReadFails (the
      invalidation variant: a backend rewritten selectorless under a
      failing domain read, refused UnsupportedBackend with the owned
      NodePort gone).
   2. *P2, from both gates: any Service GET error proved absence in
      the integration suite.* The refusal table's owned-Service
      assertion, both garbage-collection waits, and the no-domain
      test's owned-Service assertion accepted any read error as proof
      the Service was gone, so a transient API failure could satisfy
      them. Every Service-absence assertion now requires
      apierrors.IsNotFound and reports any other failure (the sibling
      sites with the same shape were fixed with the two named ones:
      four sites in route_shim_test.go).
   3. *The live revocation-ordering proof.* TestCreateWithRouteShimLayer
      grows the security round's own shape, sequenced so it tests the
      ordering rather than the outcome: a fresh hostless Route over
      the existing backend is admitted first (the premise); the
      domain-read RoleBinding (`route-shim-controller-domain` in
      openshift-ingress-operator) is deleted and the controller's own
      log line ("reading the domain source") is waited for, proving
      the 403 is live before anything else changes; only then is the
      backend Service deleted — and the Route must be observed
      Admitted=False/BackendNotFound with its owned Service NotFound,
      while the domain read answers 403 throughout. Under the
      pre-remedy code the refusal wait times out (the finding's exact
      shape), which is what makes the PASS the proof.

   Verified live (2026-12-02, Docker Desktop 28.1.1, the daemon idle —
   0 containers — checked before the runs): the hermetic suite fresh
   (`-count=1`) passes, golangci-lint reports 0 issues, `go vet` is
   clean including the integration tag, check-pins exits 0 (the four
   advisory drifts are the pre-existing ones — the openshift/api
   stable payload, the two crane versions, the CO content tag —
   untouched by this round), and the changed package passes under
   `-race` (five repeated runs of the loop, decide, and boundary
   tests). `TestCreateWithRouteShimLayer` PASS (87.4 s — the live
   revocation-ordering section inline, each of its waits fatal within
   two minutes), `TestRouteShimWithoutPlatformObjects` PASS (61.5 s),
   and `TestCreateDefaultCountFullProfileAndVerify` PASS (141.3 s)
   with all seven layers on both clusters, no leftover clusters or
   containers after. The controller image's content hash rolled with
   the controller source, as the content-hashed tag is designed to
   make it: `sha256-9ef34cca889309f0` (was
   `sha256-3aee2c55df33745a`) — present in the live run's build and
   load logs, with scc-admission's hash unchanged. Scope held: the
   round touches exactly the controller's decision core and loop, its
   two test files, and the integration suite — no README, no pins, no
   examples, no `.github/`.
- Security round 2026-12-02 (the gate's P1, one residual gap in the
  round above, plus the P2s, all fixed):

   1. *A failed domain read still left a NodePort serving a backend
      the Route no longer selects.* The round above moved every
      conclusive refusal ahead of the domain read, but the
      changed-backend case is not a refusal: a Route retargeted from
      one valid Service to another passes `backendRefusal`, and the
      read error then exited `reconcileRoute` before the owned
      NodePort was ever inspected — the mismatch was already decidable
      (the resolved backend was in hand), yet the old exposure stood
      with its copied selector and the Route stayed Admitted=True
      until the read recovered. The verify gate's repro (committed
      folded into the house tests, below) demonstrated all three
      symptoms on the fake-apiserver harness. Fix: the resolved
      backend `backendRefusal` returns now feeds
      `resolveFailedDomainRead` — under a failed read, the Service
      this Route's UID owns is compared against it
      (`ownedExposureDrifts`, the same `serviceMatches` the admit path
      converges through, ownership-gated so a foreign or stale object
      under the derived name is decide's to refuse, never drift this
      path may revoke). A mismatched exposure is revoked through the
      same ownership-checked, UID-preconditioned removal every refusal
      takes, and the status records the failed read as its own
      refusal, `DomainSourceReadFailed` — distinct from
      `NoDomainSource`, which names a source that was read and found
      empty. Nothing is admitted in its place: the replacement's host
      is the value the failed read owed. A matching exposure is
      legitimate and left standing — the failed read blocks the
      replacement's admission, it does not revoke what still serves
      the backend the Route selects; the read's own error propagates
      for the next pass to retry, exactly as before. Regressions, each
      proven to bite by mutation via `go test -overlay` (the working
      tree untouched): `TestLoopChangedBackendIsRevokedWhenTheDomainReadFails`
      — the gate's repro folded into the house style, asserting the
      revocation while the read fails (Admitted=False/
      DomainSourceReadFailed, owned Service gone) and the heal onto
      the NEW backend's selector and port with the domain-derived host
      once the read recovers; with the drift resolution removed (the
      pre-fix plain error return) it fails alone, reproducing the
      finding's exact symptom — the reconcile dies on the 403 read
      while the old NodePort stands. `TestLoopUnchangedBackendKeepsItsNodePortWhenTheDomainReadFails`
      pins the gate's other edge — an unchanged backend keeps its
      exposure, its standing admission, and costs only reads while the
      read fails and after it recovers; with the drift gate removed
      (revoke on every failed read) it fails alone at the first
      assertion, proving the revocation is drift-gated, not
      read-failure-gated.
   2. *P2, both gates: the live revocation regression's premise and
      reads.* The premise wait now proves the specific Route owns an
      allocated NodePort (a NodePort-typed Service with one allocated
      port) before the RoleBinding and backend deletions run — the
      later NotFound assertion can no longer pass vacuously. The
      domain-read log wait matches the lost-backend Route's name,
      "reading the domain source", and the 403 on one log line, so a
      domain-read error from any other Route can no longer stand in
      for the proof. Every status-reading wait in the suite (and the
      served-Route host read after it) now goes through one shared
      checked read, `routeStatusIngress` — a malformed
      status.ingress or conditions shape fails with a diagnostic
      instead of panicking on the unchecked `[]any` casts.

   Verified live (2026-12-02, Docker Desktop 28.1.1, the daemon idle —
   0 containers — checked before the runs): the hermetic suite fresh
   (`-count=1`) passes, 38 packages, golangci-lint reports 0 issues,
   `go vet` is clean plain and with the integration tag, the changed
   package passes under `-race`, and check-pins exits 0 with the same
   four pre-existing advisory drifts. `TestCreateWithRouteShimLayer`
   PASS (81.6 s — the hardened revocation-ordering proof inline: the
   premise wait held the allocated NodePort, the same-line 403 log
   match held, the refusal and NotFound assertions held),
   `TestRouteShimWithoutPlatformObjects` PASS (60.0 s), and
   `TestCreateDefaultCountFullProfileAndVerify` PASS (275.5 s) with
   all eight layers on both clusters, no leftover clusters or
   containers after. The controller image's content hash rolled with
   the controller source: `sha256-fddfbd6c9932a267` (was
   `sha256-9ef34cca889309f0`), built and loaded in the live runs.
   Scope held: the controller's loop and its two test files, the
   integration suite, and this record — no README, no pins, no
   examples, no `.github/`.
- Review round 2026-12-02 (the gate's P1 on the security round above,
   plus the P2, all fixed):

   1. *A single conflict on the refusal's status write left the stale
      admission standing for the rest of the domain outage.* The
      revocation pass removes the drifted NodePort and PUTs
      `Admitted=False/DomainSourceReadFailed`; a 409 there (a Route
      edited under the controller's read) is swallowed and deferred to
      the next pass — but the next pass finds no owned Service, and
      the pre-fix `resolveFailedDomainRead` propagated the read error
      without re-deriving anything, so the stored `Admitted=True`
      outlived the exposure it claimed: the reviewer reproduced it on
      a fake apiserver — deletion succeeded, the 409 was consumed, and
      three more reconciles left the stale admission unchanged. Fix:
      the refusal is now reconciled from current state, with no new
      state
      and no retry loop — once no owned exposure stands (this pass
      revoked it, or none existed), a stored `Admitted=True`
      (`statusReportsAdmission`) is a claim this shim no longer backs,
      and every later pass re-derives the same refusal and re-PUTs it
      with the fresh resourceVersion until the write lands; a matching
      owned NodePort and its standing admission are kept exactly as
      before, and a settled refusal costs only reads plus the read's
      own propagating error. The same path was simplified per the
      review: one derived-Service lookup now drives the whole
      decision, and the inspected object is passed to the shared
      deletion (`deleteOwnedService`), so the drift verdict and the
      preconditions describe the same object — the previous second
      GET re-checked ownership but not drift on the object it
      actually deleted. The UID precondition is preserved and joined
      by the inspected shape's resourceVersion, so a Service
      rewritten under the read (same uid, moved version, a concurrent
      repair onto the new backend) fails the apiserver's precondition
      instead of being removed on stale knowledge; `removeOwnedService`
      (the fresh-read wrapper every other refusal takes) inherits
      both preconditions. Regressions, each proven to bite by
      mutation via `go test -overlay` (the working tree untouched):
      the changed-backend test now injects one 409 after the removal
      and requires `Admitted=False/DomainSourceReadFailed` on a later
      pass before the read recovers (with the re-derivation removed,
      it fails alone at that exact assertion — the reconcile dies on
      the 403 while the stale admission stands, the finding's
      symptom); the prior round's two mutation proofs were re-run
      after the restructure and still bite alone (drift resolution
      removed → the changed-backend test fails at the revocation pass;
      drift gate removed → the unchanged-backend test fails at its
      first assertion); the new
      `TestLoopDriftDeleteIsPreconditionedOnTheInspectedShape` pins
      the inspected-shape deletion (with the resourceVersion
      precondition removed, the rewritten matching Service is
      wrongly deleted and the test fails alone; with the one-lookup
      simplification reverted to a second fresh read, it fails alone
      on the read count — one inspection must drive both the decision
      and the deletion).
   2. *P2, non-blocking, folded in: the live proof's ownership
      premise and one swallowed error.* The lost-backend premise wait
      now requires the owned NodePort's ownerReference to name the
      created Route's UID before the RoleBinding and backend
      deletions run, so the wait proves this Route's exposure, not
      just a NodePort-typed Service under the derived name.
      `routeStatusIngress` reports the `NestedSlice` error instead of
      calling a malformed `status.ingress` absent.

   Verified live (2026-12-02, Docker Desktop 28.1.1, the daemon idle —
   0 containers — checked before each run): the hermetic suite fresh
   (`-count=1`) passes, 38 packages, golangci-lint reports 0 issues,
   `go vet` is clean plain and with the integration tag, the changed
   package passes under `-race` (three repeated runs), and check-pins
   exits 0 with the same four pre-existing advisory drifts.
   `TestCreateWithRouteShimLayer` PASS (81.7 s — the
   revocation-ordering proof inline, its premise now holding the
   ownerReference), `TestRouteShimWithoutPlatformObjects` PASS
   (62.4 s), and `TestCreateDefaultCountFullProfileAndVerify` PASS
   (309.3 s) with all eight layers on both clusters and the
   monitoring proof passed on both, no leftover clusters or
   containers after. The controller image's content hash rolled with
   the controller source: `sha256-4c76e9b2db070519` (was
   `sha256-fddfbd6c9932a267`), built and loaded in the live runs
   (recorded as `sha256-271a93635e4c8d29` at the time — the correct
   value for that commit was verified independently by two gates
   after the round, and this line now carries it).
   Scope held: the controller's loop and decision core, its two test
   files, the integration suite, and this record — no README, no
   pins, no examples, no `.github/`.

### The monitoring layer (increment 4)

- The bundle is the operatorhub.io catalog's `prometheus` package,
  `beta` channel head `prometheusoperator.v0.70.0`
  (`quay.io/operatorhubio/prometheus@sha256:edcb67e4…`,
  live-probed 2026-12-02 from the catalog's own published FBC — the
  same grounding the Strimzi pin used). The choice is the channel
  head, not the newest prometheus-operator GitHub release: the
  operatorhub.io feed is what a real OLM consumer would resolve, and
  the bundle's CSV is what the catalog vouches for. 0.70.0 is a
  2024-04 release; the feed lags the project's own releases, and the
  lag is accepted — the pin is a set, not a race.
- The CSV ships two floating image references — the operator's own
  image and, inside the operator Deployment's args, the
  config-reloader injected into every Prometheus pod — so the
  Strimzi verbatim-commit pattern alone cannot hold: the committed
  manifests are the bundle's `/manifests` closed through a
  compare-and-rewrite table (the CO proof's pattern,
  `monitoringpins.ImagePins`), and the regeneration tool re-resolves
  every floating tag and refuses one that moved under its pin
  (same-tag drift is a respin, not a silent rewrite). The shared
  validator binds the committed content to the table in the other
  direction too: every image reference the CSV carries must be one
  the table records, so a table edit without regeneration — or a
  regeneration committed without the table — fails at assembly time,
  before anything reaches a cluster. The validator reads the
  image-carrying arg by its exact `--prometheus-config-reloader=`
  name (the one such arg of this CSV, read from the committed
  content); the thanos reference inside the CSV's alm-examples
  annotation is documentation JSON, not an operational reference, and
  is outside the rule.
- The assembled file-based catalog measures 801,637 bytes against the
  pinned bundle (2026-12-02: the bundle's 12 manifests, ~26k lines of
  CRD YAML) — inside one ConfigMap with ~181 KB of headroom over the
  64 KiB margin, so the delivery keeps the CO proof's exact shape
  (one immutable ConfigMap, one key, subPath-mounted as the single
  file in an otherwise-empty served directory, the opm server pod,
  the `olm.catalogSource` pod label, the gRPC health probe). The
  delivery gates ride with it verbatim: the identity env
  (`KIND_OCP_CATALOG_SHA256`) in the pod's immutable spec, the
  immutable-ConfigMap-plus-bytes binding read before anything is
  applied, the both-absent surviving-install check (the Subscription
  and the CSV a live install leaves behind), the retained
  CatalogSource `spec.image` refusal (first, because the unpinned
  registry pod OLM would run deletes the delivery the binding gate
  reads), and the retained Subscription `spec.config` refusal. The
  opm pin is the same operator-registry release the CO proof and the
  Strimzi example run (the layer's own constant, bumpable alone).
- The OperatorGroup is OwnNamespace-scoped to `openshift-monitoring`
  (the cluster-monitoring-like shape), verified live: OLM v0.46.0
  binds the CSV's clusterPermissions with a ClusterRoleBinding
  regardless of the group's scope, so the operator's cluster-wide
  watches — which the charts' namespaceSelector shape needs — work
  under it.
- The Prometheus instance is `prometheus-k8s` in
  `openshift-monitoring`: the name real OpenShift's cluster-monitoring
  gives its platform instance, and the ServiceAccount name the
  StackRox charts bind their workload-namespace scrape Role to
  (`central-prometheus-k8s` binds `prometheus-k8s` from
  `openshift-monitoring`) — so the consumer's own RoleBinding grants
  this instance its scrape access verbatim. The render sets
  `spec.image` to the digest-pinned `quay.io/prometheus/prometheus`
  at v2.48.0 — the operator's compatibility-matrix default at this
  bundle pin, read from the pinned operator's source — so the operand
  never floats; the config-reloader sidecar is pinned through the
  CSV's rewritten arg. The selectors are empty maps, not nil: a nil
  selector selects nothing (LabelSelectorAsSelector semantics), and
  the empty map selects everything — one instance serving every
  ServiceMonitor and PrometheusRule in every namespace.
- The operator at this pin generates `kubernetes_sd_configs` with the
  **endpoints** role for ServiceMonitors (its `endpointSliceSupported`
  flag is hard-false at v0.70.0), so the scrape discovery is the
  Prometheus pods' own API access — verified live that k8s 1.36
  still populates the deprecated Endpoints API for selector Services
  (mirrored), which is what makes the whole path work. The proof
  therefore includes the chart's own RBAC shape: a Role in the
  workload namespace granting get/list/watch on services, endpoints,
  and pods to the layer's `prometheus-k8s` ServiceAccount — exactly
  what `central-prometheus-k8s` grants on a real cluster.
- The instance's web listener is closed to workloads by a
  NetworkPolicy in `openshift-monitoring` — the ingress boundary the
  2026-12 security round demanded (CVE-2026-42154: the pinned
  operand's remote-read endpoint allocates from a snappy-declared
  length before validation, an unauthenticated denial of service
  rated High, and no fixed release exists inside the pinned
  operator's compatibility matrix — its last entry is the pinned
  2.48.0 itself, read from the operator's source at the tag, while
  the fixes are 3.5.3 and 3.11.3 only; the advisory's own workaround
  is a firewall in front of the endpoint, which is what this is).
  The policy is a selector-scoped default-deny: it selects the
  governing Service's own pod selector (`app.kubernetes.io/name:
  prometheus`, read from the pinned operator's
  `makeStatefulSetService`), so the pods the affected listener is
  reachable through are exactly the pods it bounds, polices Ingress,
  and carries no ingress rule at all — any rule is an allowance, and
  a rule with no `from` matches every source. The node-local paths
  that must survive the deny — the kubelet's probes, which decide
  the pod's readiness, and the apiserver's service proxy, the
  verifier's own read path — need no allowance on this substrate:
  kindnet's nftables table queues pod-destined traffic to a
  userspace verdict and its `meta skuid 0 accept` rule exempts the
  node's own root processes (read from the node, and re-proven live
  with the default-deny itself — a cross-namespace client is refused
  through the Service and by pod IP while the proxy answers and the
  pod stays Ready with zero restarts). An earlier round carried a
  node allow list (each node's InternalIP and pod-CIDR gateway as
  single-host CIDRs) as the portable form; the review round removed
  it — no requirement for it exists on this substrate, the only
  provider the repo serves, and the discovery machinery it needed
  was its own failure surface. The policy is applied in its own
  apply, before the proof objects' apply and so before the Prometheus
  CR is written: the operator cannot be handed the instance ahead of
  the boundary that bounds it, and a boundary apply that fails writes
  no proof object at all — though the object's presence is not its
  enforcement (the CNI programs the rule in its own time), which is
  what the live probe proves once the instance runs. The layer proves
  the closure live on every create and every verify: its own exporter
  image, in a dial mode (the route-shim `fetch` precedent — the image
  the cluster already carries, pull policy Never), run as one
  throwaway pod in the workload namespace outside the bounded one —
  the pod's name is generated, so it collides with nothing another
  run or workload holds, and the probe never deletes anything it did
  not create: the created pod's UID is the whole authority for its
  UID-preconditioned, read-confirmed removal. The one pod dials two
  targets: the exporter's own Service, which must connect (the
  instrument check — a broken probe certifies nothing), and the
  governing Service's web port, which the boundary must refuse. The
  dial mode resolves each target before dialing it, prints one
  classified line per dial (`control`/`verdict` plus
  `connected`/`timeout`/`refused`/`resolve-failed`/`error`), and
  exits zero only over a held boundary — the control dial connected
  and the verdict dial failed as a dropped or rejected connection —
  so the verdict is the dial container's exit code, read from its
  termination result off the same UID-checked pod the wait polled:
  one verdict protocol, and the pod's log API is never read. The
  printed lines remain the diagnostic, not the verdict: the probe
  container runs with `TerminationMessagePolicy:
  FallbackToLogsOnError`, so the kubelet puts the probe's log tail
  into the termination message a non-zero exit surfaces — the
  exporter's own words for which dial failed and how, where a DNS
  timeout reads "i/o timeout" in its raw error but classifies
  `resolve-failed` and exits non-zero, a broken probe and never a
  pass. What the boundary is not is recorded with the fidelity
  limits below.
- The proof objects are the charts' shapes, grounded in the pinned
  chart tarballs (read 2026-12-02): the ServiceMonitor in
  `openshift-monitoring` with `namespaceSelector.matchNames`
  [stackrox], a `selector` on the workload's component label, a
  `/metrics` endpoint at a 30s interval; the PrometheusRule in
  `openshift-monitoring` carrying a recording-rule group. One
  recorded divergence: the charts' endpoint carries service-ca TLS
  (tlsConfig with certificate files mounted inside the platform
  Prometheus pod — machinery that exists only in cluster-monitoring),
  so the proof endpoint scrapes plain HTTP. The proof target is the
  layer's own exporter — embedded stdlib-only source, digest-pinned
  builder, content-hashed tag, imagePullPolicy Never (the
  scc-admission precedent), one gauge served on /metrics — so the
  scrape assertion depends on nothing the layer does not own, and
  the gauge is the content check: a scrape that delivered no content
  cannot pass as one that did.
- The proof's assertions run through the Prometheus HTTP API behind
  the apiserver's service proxy — through the operator-created
  `prometheus-operated` governing Service (observed live: the
  apiserver's proxy routes it, `ProxyGet` on `http`,
  `prometheus-operated:web`), no extra client pod, no port-forward.
  Four conditions under one bounded wait: the target's `up` is 1,
  the exporter's gauge is 1, the rule group is loaded (`/api/v1/rules`),
  and the recorded series evaluates to 1 — the last two proving the
  rule path is real, not merely CRD-accepted. The client is the
  redirect-refusing construction (`NewNoRedirectClientFromConfig`),
  one client for the whole layer.
- The rollout wait is the runtime-inputs proof, monitoring-shaped:
  the expected side is the CSV's declared pod template plus OLM's one
  `OPERATOR_CONDITION_NAME` env append (containers only) — nothing
  else, because this CSV declares no command, no env, envFrom,
  volumes, mounts, or init containers and the apiserver adds nothing
  to the compared fields (verified against the live Deployment the
  rehearsal staged; a future bundle needing more defaulting fails the
  wait closed, named). The comparison covers what the Strimzi rounds
  established: every container's image, command (one field, the
  validator pins the declaration to the image's own entrypoint so
  any live entry is an injection), args (the reloader digest lives
  here), env, envFrom, and volume mounts, and the pod spec's
  volumes — ordered, reporting entry names only, never contents.
  The args compare by position and are never quoted in an
  observation.
- The layer has no settings: everything it applies is pinned content
  or fixed identity, no grounded consumer need has appeared for a
  knob, and any key under `layers.monitoring` is a validation error.
  The proof exporter runs in `stackrox` — the grounded consumer's
  namespace, the route-shim precedent — so the ServiceMonitor's
  namespaceSelector exercises exactly the chart's cross-namespace
  path.
- Fidelity, recorded honestly: the monitoring stack is not
  cluster-monitoring. No `openshift.io/cluster-monitoring` selector
  policy (empty selectors select everything), no Alertmanager, no
  telemetry stack, no user-workload monitoring split, the proof
  endpoint scrapes plain HTTP where the charts' carry service-ca TLS,
  and the platform's scrape-RBAC shape is one Role in one workload
  namespace rather than cluster-monitoring's own machinery. The
  ingress boundary has its own divergences from the platform
  posture: real OpenShift's platform Prometheus requires
  authentication for its web endpoint (the bearer token the
  `cluster-monitoring-view` role grants), while this substrate
  bounds the same endpoint at ingress — a default-deny whose only
  survivors are the node's own root processes, an exemption this
  substrate's CNI grants them and not a property the layer controls
  — because nothing in the layer can stand in front of the listener
  the way OCP's serving machinery does; and whoever can write a
  NetworkPolicy in `openshift-monitoring` can re-open what the
  boundary closed (the same namespace trust the tenant-selector
  truth records — the namespace is the trust boundary, and a
  multi-tenant consumer must treat NetworkPolicy creation there as
  inside it). What is
  proven: the ten monitoring.coreos.com CRDs the charts apply exist
  and accept their exact objects (the integration suite applies the
  chart's own ServiceMonitor — tlsConfig included — and PrometheusRule
  shapes and reads the chart's rule group back through the loaded
  rules), a ServiceMonitor of the charts' shape is selected and
  scraped, a PrometheusRule of the charts' shape is loaded and
  evaluated, and the web listener is refused from an unrelated
  workload while the verifier's own apiserver-proxy reads keep
  answering.
- Verified live (2026-12-02, Docker Desktop 28.1.1): the design was
  rehearsed end to end on a throwaway cluster before the layer
  existed — the hand-assembled catalog served by opm, the
  OwnNamespace OperatorGroup, the CSV Succeeded, the operator
  Deployment running the digest-rewritten image and reloader arg
  verbatim (the live-vs-declaration diff that pinned the
  runtime-inputs model), the Prometheus instance running with the
  digest-pinned operand, the chart-shaped ServiceMonitor scraped
  (`up` 1, the target discovered through the mirrored Endpoints
  API), the chart-shaped PrometheusRule group loaded and its
  recording rule evaluated, and the Prometheus HTTP API answering
  through the apiserver's service proxy over the headless
  `prometheus-operated` Service. The layer's own runs followed: the
  hermetic suite fresh (`-count=1`) passes with the layer's 7 new
  test-bearing packages, golangci-lint reports 0 issues, `go vet` is
  clean including the integration tag, and the changed packages pass
  under `-race`. Four mutations, each proven to bite alone via
  `go test -overlay`: with the runtime-inputs comparison compiled
  out, all six injected-input rollout cases report an unexpected
  success; with the binding gate's identity check compiled out, both
  identity cases install; with the gauge content check compiled out,
  the gauge-not-delivered chain passes; with the validator's
  pin-table binding compiled out, the unrecorded-image case passes.
  `make check-pins` exits 0 with the same 16 entries as before the
  increment (the monitoring pins' inventory entries are increment
  5's). `go run ./tools/pin-monitoring-catalog` re-derived the
  committed manifests live from the registries — every pin verified
  multi-arch, every floating tag still resolving to its recorded
  digest — and the write was byte-identical to what is committed
  (a no-op). Live: `TestCreateWithMonitoringLayer` PASS (165 s) on
  the three-layer slice [node-labels, olm, monitoring] — the
  exporter image built at create (4.6 s) and loaded, the operator
  installed through the layer's catalog, the proof passed, and
  independently of the layer's own proof the test observed the CSV
  Succeeded, the operator Deployment running the pinned digest, the
  ten CRDs Established, the scrape proof's four conditions through
  the proxy, the pinned chart's exact ServiceMonitor (service-ca
  tlsConfig included) and PrometheusRule shapes accepted by the
  served CRDs with the chart's `rhacs.telemeter` rule group loaded
  beside the layer's own, and the exporter Deployment running the
  content-hashed local image;
  `TestCreateDefaultCountFullProfileAndVerify` PASS (245 s) with all
  eight layers on both clusters (monitoring's install and proof
  green on each, verify PASS); `TestCreateWithRouteShimLayer` PASS
  (75 s) and `TestRouteShimWithoutPlatformObjects` PASS (61 s) —
  the route-shim slice is unaffected, and the two layers coexist on
  the shared `stackrox` namespace (disjoint object names, one
  namespace object each applies under its own field manager). No
  leftover clusters or containers after the runs.
- **The Verify hardening round** — Verify's catalog check was the
  pre-apply gate's permissive read: a missing server pod beside a
  matching ConfigMap passed it, because the gate is about to stage
  the pod and Verify merely re-ran the gate. A PASS therefore
  certified a delivery whose server was gone — a surviving ConfigMap
  proves nothing about what serves the catalog bytes, and the
  retained `spec.image`/`spec.config` fields, which survive every
  re-apply, were not Verify findings at all. The round closes both:
  `verifyCluster` is now the cluster side of Verify behind the
  client construction (the same split `install` takes, so every
  Verify refusal is a regression through the Verify path itself
  against the fake apiserver), and `catalogDeliveryProblems` states
  the absolute requirements a read-only check owes: the pod present,
  its content identity matching the assembled stream, its
  `catalog`-named container running the pinned opm image (by name,
  not position — the scc-admission and route-shim rounds' lesson;
  the apply path gets both from the pod spec's immutability, while a
  read-only check must read them), and the ConfigMap present,
  immutable, and byte-identical. The two retained-field refusals the
  pre-apply gates take are Verify findings too: a PASS must not
  report a cluster whose CatalogSource would make OLM run an
  unpinned registry pod or whose Subscription would inject operator
  inputs the committed catalog never vouched for. The shared leaves
  (`podIdentityFinding`, `configMapFindings`,
  `configMapGoneFinding`) are one code path for the gate and Verify,
  so the two readings cannot drift apart. Two fidelity paragraphs
  were recorded beside the fixes: the route-shim section's exposure
  authorization (Route creation is itself the exposure grant under
  the NodePort reachability model — real OpenShift stands the
  router's admission and cluster network policy between), and the
  monitoring section's tenant-selector truth (there is no tenant
  selector policy at all: whoever can create a ServiceMonitor or
  PrometheusRule in any namespace has that object selected by this
  one instance — the pods' scrape reach is still bounded by their
  own RBAC — so a multi-tenant consumer must treat
  monitoring.coreos.com creation cluster-wide as the instance's
  input surface).
  Verified live (2026-12-02, Docker Desktop 28.1.1, the daemon idle
  — 0 containers, two stale clusters from an earlier aborted run
  deleted first — checked before each run): the hermetic suite fresh
  (`-count=1`) passes, 38 packages, golangci-lint reports 0 issues,
  `go vet` is clean plain and with the integration tag, the changed
  package passes under `-race`, and check-pins exits 0 with the
  same four pre-existing advisory drifts. Six mutations, each
  proven to bite alone via `go test -overlay` (the working tree
  untouched), each failing at exactly its own subtest and nothing
  else: the pod-required check compiled out → the
  catalog-server-gone case passes Verify; the identity finding
  compiled out → the no-identity and foreign-identity cases pass;
  the container check compiled out → the no-container-named-catalog
  and foreign-image cases pass; the ConfigMap block compiled out →
  the mutable, different-bytes, and ConfigMap-gone cases pass; the
  retained-image refusal compiled out of Verify → the
  retained-CatalogSource-image case passes; the retained-config
  refusal compiled out → the retained-Subscription-config case
  passes. Live: `TestCreateWithMonitoringLayer` PASS (168.8 s —
  verify PASS through the new path) and
  `TestCreateDefaultCountFullProfileAndVerify` PASS (279.7 s) with
  all eight layers on both clusters and the monitoring proof passed
  on both, no leftover clusters or containers after. The route-shim
  controller's doc comment for `resolveFailedDomainRead` was
  reworded to the shape the last round's code took (comment-only,
  no behavior change); because the image tag hashes the build
  context by bytes, the content hash rolls anyway —
  `sha256-6106676bba772d96` (was `sha256-4c76e9b2db070519`, the
  corrected value for the previous round's commit, whose message
  had recorded `sha256-271a93635e4c8d29` — two gates verified the
  correct value independently after that round) — built and loaded
  in this round's live runs, and the previous round's record above
  now carries the corrected value. The full-profile run exercised
  the route-shim layer on both clusters under the new hash with
  verify PASS. Scope held: the monitoring layer's Verify path and
  its two test files, the render's container-name constant, the
  route-shim loop's doc comment, and this record — no README, no
  pins, no examples, no `.github/`, and the `.mutations/` overlays
  plus the locally built `assets/route-shim/route-shim` binary stay
  uncommitted scratch.
- **The Verify liveness round** (the review round on the hardening
  round) — the review reproduced five false PASS cases through
  Verify's cluster path with fake-apiserver overlays: a failed
  catalog pod, a terminating one, a missing CatalogSource, a missing
  Service, and a CatalogSource pointing at the wrong port. The
  hardening round's delivery check read the pod's spec — identity,
  container, image — but never its liveness or the wiring behind the
  address: a pod that is not Ready passed, a pod under deletion
  passed (the verify gate's own P3: Kubernetes leaves the object
  present with deletionTimestamp set for the seconds the kubelet
  takes to kill it, and a Verify racing that window read a matching
  spec), the catalog Service was never read, and the CatalogSource
  was read only through the pre-apply guard, which treats absence as
  normal because it is about to apply one — an already-running
  Prometheus scrape cannot prove OLM still has a catalog. The fix
  states the liveness and wiring requirements in
  `catalogDeliveryProblems`: the pod must be non-terminating (a bare
  pod has no replacement path, so the deletion or drain removing it
  ends the delivery) and Ready (`podReady`, the leaf extracted from
  the install's wait so the two read the same condition and cannot
  drift — Apply's ready condition reused, not re-derived); the
  Service the CatalogSource's address resolves to must be present,
  carry the catalog port, and select the server pod
  (`serviceCarriesPort`, `serviceSelectsPod` — the wiring that
  routes the address's connections; an empty selector or one
  matching nothing is a dead end, not a delivery); and the
  CatalogSource must be present and address the layer's server
  exactly (`catalogAddress`). The retained-image finding moved into
  the same read as a shared leaf (`retainedCatalogSourceImageFinding`,
  extracted from the pre-apply gate): one GET carries both the
  delivery and the retained-field findings, the gate's
  absence-permissive rule is unchanged, and Verify's read is
  absolute. The review's blocking simplicity finding is taken the
  same way: `verifyCluster` is inlined into `Verify` — the split
  mirrored `install`, but `install` exists to skip the image build
  and load in tests and Verify has no such side effects, and the
  review's own overlay proved the public `Verify` runs whole against
  the fake. The fake apiserver now writes a private kubeconfig (mode
  0600 in `t.TempDir`) pointing at itself, so every Verify unit case
  drives the public `Verify` through the whole path, the kubeconfig
  load and client construction included. Seven new refusal cases
  (a terminating pod, a not-Ready pod, the Service gone, without the
  port, not selecting the pod, the CatalogSource gone, and one
  addressing another port) join the ten the hardening round pinned,
  each staged over the converged world and refused through the
  public path; the converged world's fixture gained the catalog
  Service and the pod's labels, the two objects the new checks read.
  The olm layer's in-flight retry test was rewritten for realism,
  the review's P2: the second attempt no longer returns
  `context.DeadlineExceeded` immediately, which proved nothing — a
  caller that handed the attempt an unbounded context would see the
  same error. The transport's new hang answer blocks on
  `req.Context().Done()` with a 5 s fail-safe, and the test requires
  `errors.Is(err, context.DeadlineExceeded)`: the window's deadline
  is what cut the attempt, and an attempt handed the parent context
  instead rides the fail-safe and fails the test on both the error
  and the elapsed time. Mutations, each proven to bite alone via
  `go test -overlay` (the working tree untouched), each failing at
  exactly its own subtests: the monitoring overlays regenerated
  against the new file — ten now, the pod-required, identity,
  container, and ConfigMap overlays re-derived, the terminating-,
  Ready-, Service-, and CatalogSource-block overlays new, and the
  image-refusal overlay renamed `verify-image-refusal` because its
  target moved from Verify's body into the delivery check (the
  config-refusal overlay still targets `monitoring.go`, the
  Subscription call Verify kept) — and in the olm layer the four
  prior overlays re-run plus the new `m5-parent-context` (the
  attempt handed the parent context), which fails the rewritten test
  at ~5 s through the fail-safe; `m4-unbounded` still hangs the
  first bounded-window test to the package timeout, the window
  remaining the only terminator of a never-clearing transient.
  Verified live (2026-12-02, Docker Desktop 28.1.1, the daemon idle
  — 0 containers, checked before and after each run): the hermetic
  suite fresh (`-count=1`) passes, 38 packages, golangci-lint
  reports 0 issues, `go vet` is clean plain and with the integration
  tag, the changed packages (monitoring, olm) pass under `-race`,
  and `make check-pins` exits 0 with the unchanged report (22
  entries, 8 current, 5 drifted, 0 unknown, 9 excluded — no new
  pins this round). `TestCreateWithMonitoringLayer` PASS (155.9 s)
  with verify PASS through the new path on the real converged
  cluster — the pod Ready and non-terminating, the Service present
  with the catalog port and selecting the pod, the CatalogSource
  addressing the layer's server — and
  `TestCreateDefaultCountFullProfileAndVerify` PASS (325.4 s) with
  all eight layers on both clusters, no leftover clusters or
  containers after. Both runs installed OLM through
  `fetchManifestWithRetry` against real GitHub; the olm layer's
  production code is unchanged this round, the change there being
  the test's realism. Scope held: the monitoring layer's Verify path
  and its two test files, the olm test's transport and in-flight
  case, the `.mutations/` overlays (uncommitted scratch), and this
  record — no README, no pins, no examples, no `.github/`, and the
  locally built `assets/route-shim/route-shim` binary stays
  uncommitted scratch.
- **The Verify routing round** (the review round on the liveness
  round) — the review reproduced the remaining false PASS live on a
  converged cluster: with only the catalog Service's `targetPort`
  changed from 50051 to 51551, the EndpointSlice advertised 51551
  for the Ready catalog pod and `layer:monitoring` still reported
  PASS. The liveness round's wiring check read the front port
  (`spec.ports[].port`) and the selector, but never where the port
  forwards — the link that routes the connection to the port the
  pod listens on — so a Service whose spec matched at the front
  while forwarding elsewhere certified a delivery whose address
  reached a port nothing listens on. The verify gate's same-family
  findings folded in: a `targetPort` naming a string resolves
  against a container port of that name (a name the pod does not
  carry routes nowhere), and a Service retyped `ExternalName` keeps
  the port and selector in its spec while the name it answers
  diverts the address's DNS elsewhere. The fix replaces the
  port-only predicate with `serviceRoutesPort`: one predicate over
  the Service's routing fields — the ClusterIP type (so
  ExternalName cannot satisfy it), the expected port over TCP, and
  the numeric targetPort the render pins to the same number —
  comparing only routing fields, not the whole defaulted Service
  (clusterIP and sessionAffinity are apiserver noise here). The
  check's claim is scoped honestly in its doc comment: it is the
  expected wiring behind the address, not an end-to-end probe — it
  proves the Service routes to the port the server listens on, the
  same claim the selector check makes about the pod. The converged
  world's fixture gained the routing fields the apiserver serves
  (the defaulted ClusterIP type and TCP protocol, the numeric
  targetPort), and four refusal cases join the table, each staged
  over the converged world and refused through the public path:
  the catalog port forwarded elsewhere (the review's live repro,
  51551), a targetPort naming a port the pod does not carry, a
  Service retyped ExternalName, and a port retyped UDP — beside the
  no-port case, restaged to drift only its port number. The
  review's P2 is taken with the gate's process note: the
  integration test's verify step asserted only the returned error,
  but a layer's verdict lands in the CheckResults with a nil
  error, so the step now reads them through
  `requireAllPassAndLayerChecks` (every check PASS, every profile
  layer's check ran) — and the same result read drives a committed
  live negative case in `TestCreateWithMonitoringLayer`: the test
  retargets the catalog Service's `targetPort` on the converged
  cluster, requires `layer:monitoring` to FAIL through its
  CheckResult naming the numeric targetPort while every other
  check passes, restores the wiring, and requires the full verify
  to PASS again — the review's live case (baseline PASS,
  broken-wiring FAIL) re-run as a regression, not a throwaway.
  Mutations, each proven to bite alone via `go test -overlay` (the
  tree untouched), each failing at exactly its own subtests: the
  ten monitoring verify overlays regenerated against the new file
  plus the new `verify-routing` (the routing finding removed, the
  read and selector check kept), which fails at exactly the five
  routing subtests while `TestVerifyPassesTheConvergedWorld` still
  passes under it; `verify-service` now fails at seven subtests
  (the Service block owns the routing and selector findings
  beside the gone case); the unchanged `monitoring-config-refusal`
  overlay re-run and still biting. Verified live (2026-12-02,
  Docker Desktop 28.1.1, the daemon idle — 0 containers, checked
  before and after each run): the hermetic suite fresh
  (`-count=1`) passes, 38 packages, `go vet` clean plain and with
  the integration tag, golangci-lint reports 0 issues, the
  monitoring packages pass under `-race`, and `make check-pins`
  exits 0 with the unchanged report (22 entries, 8 current, 5
  drifted, 0 unknown, 9 excluded — no new pins this round).
  `TestCreateWithMonitoringLayer` PASS (165.9 s) — the baseline
  verify PASS through the CheckResults, the broken-wiring FAIL
  naming the numeric targetPort with every other check passing,
  and the restored PASS — and
  `TestCreateDefaultCountFullProfileAndVerify` PASS (321.4 s) with
  all eight layers on both clusters and the full verify asserting
  every CheckResult Pass, including `layer:monitoring` through the
  new predicate against the real served Service, no leftover
  clusters or containers after. Scope held: the monitoring layer's
  Verify predicate and its two test files, the integration test's
  verify step, the `.mutations/` overlays (uncommitted scratch),
  and this record — no README, no pins, no examples, no
  `.github/`, and the locally built `assets/route-shim/route-shim`
  binary stays uncommitted scratch.
- **The Verify selector round** (the review round on the routing
  round) — the review reproduced the remaining false PASS live on a
  converged cluster: adding only `review-absent: ""` to the catalog
  Service's selector emptied the EndpointSlices (one endpoint to
  zero) while `layer:monitoring` still reported PASS. The routing
  round's selector check read each selector key with a
  single-result map lookup, where a key absent from the pod's
  labels reads as the empty string — so a selector naming a label
  the pod does not carry, at the empty value, read as a subset
  match. Kubernetes requires the key to exist: an equality-based
  selector naming an absent key selects nothing, which is what the
  empty EndpointSlices said. The fix is the two-result lookup —
  `serviceSelectsPod` now requires both presence and equality,
  keeping the subset matching (a selector naming a subset of the
  pod's labels still selects the pod) and the empty-selector
  guard, with the presence rule stated in the doc comment. The
  review's P3 folded in: the routing finding's message now carries
  the facts alone — the actual type and ports, the expected TCP
  port and numeric targetPort — where it used to narrate
  ExternalName and named-targetPort behavior even for a wrong
  protocol or a missing front port; the wiring-versus-probing
  distinction stays in the predicate's doc comment, where the
  explanations belong. Regressions: a new refusal case joins
  `TestVerifyRefusesBrokenDeliveries`, staged exactly as the
  review's live repro (the matching `app` key kept, one absent key
  at the empty value added) and refused through the public Verify
  path, and the same drift is a committed live negative case in
  `TestCreateWithMonitoringLayer` beside the targetPort one — the
  test patches the catalog Service's selector on the converged
  cluster, requires `layer:monitoring` to FAIL through its
  CheckResult naming the pod-labels finding while every other
  check passes, removes the key, and requires the full verify to
  PASS again (the shared result read refactored into
  `requireOnlyMonitoringLayerFails`, both live cases driving it).
  Mutations, each proven to bite alone via `go test -overlay` (the
  tree untouched), each failing at exactly its own subtests: the
  ten monitoring verify overlays regenerated against the new file
  plus the new `verify-selector` (the two-result lookup reverted
  to the single-result read), which fails at exactly the new
  absent-label subtest while
  `TestVerifyPassesTheConvergedWorld` still passes under it;
  `verify-service` now fails at eight subtests (the Service block
  owns the gone case, the five routing cases, and both selector
  refusals); the unchanged `monitoring-config-refusal` overlay
  re-run and still biting, and the five olm overlays re-run under
  this commit (m1/m2/m3 at their own subtests, m5-parent-context
  at 5 s, m4-unbounded hanging to the package timeout). Verified
  (2026-12-02): the hermetic suite fresh (`-count=1`) passes, 38
  packages, `go vet` clean plain and with the integration tag,
  golangci-lint reports 0 issues, the monitoring packages pass
  under `-race`, and `make check-pins` exits 0 with the unchanged
  report (22 entries, 8 current, 5 drifted, 0 unknown, 9 excluded
  — no new pins this round). Live on Docker Desktop 28.1.1 (the
  daemon idle — 0 containers and 0 clusters, checked before and
  after): `TestCreateWithMonitoringLayer` PASS (164.5 s — the
  baseline PASS, the broken-targetPort FAIL, the restored PASS,
  the broken-selector FAIL, and the restored PASS, all through the
  CheckResults) and
  `TestCreateDefaultCountFullProfileAndVerify` PASS (279.3 s) with
  all eight layers on both clusters and the full verify asserting
  every CheckResult Pass through the tightened selector, no
  leftover clusters or containers after. Beyond the committed
  tests, the review's live case reproduced first-hand through the
  real CLI on a fresh single-cluster monitoring profile: baseline
  all-PASS exit 0, the absent-key selector added (the
  EndpointSlices observed empty, one endpoint to zero), verify
  FAIL naming the pod-labels finding over the selector
  `map[app:prometheus-catalog review-absent:]`, the key removed
  and verify all-PASS exit 0 — and, closing the loop in the other
  direction, the pre-fix binary (built from the `verify-selector`
  mutation) run over the same broken selector reported
  `layer:monitoring` PASS, the false PASS itself observed live.
  Scope held: the monitoring layer's selector predicate and
  finding message, its two test files, the integration test's live
  negative case, the `.mutations/` overlays (uncommitted scratch),
  and this record — no README, no pins, no examples, no
  `.github/`, and the locally built `assets/route-shim/route-shim`
  binary stays uncommitted scratch.
- **The monitoring security round** (the security round on the
  selector round, closing its two findings on the layer's trust
  boundary) — the findings, both grounded in the committed
  configuration and the pinned operator's v0.70.0 source: the
  instance selected ServiceMonitors cluster-wide while leaving
  file-backed scrape credentials enabled, so a delegated
  ServiceMonitor writer could point the instance's scrapes at files
  the Prometheus pod reads — its mounted ServiceAccount token among
  them; and the operator, given no namespace arguments, defaults to
  NamespaceAll (`Namespaces.Finalize` inserts the all-namespaces
  wildcard when no allow list is given) while OLM binds the CSV's
  clusterPermissions cluster-wide regardless of the OperatorGroup's
  OwnNamespace scope, so a writer of a workload-generating
  monitoring CR in any other namespace could make the operator
  create workloads there without holding any workload-creation
  right of its own. Both fixes are the boundary real OpenShift
  draws, read from its own source: CMO scopes its operator with
  instance-namespace arguments, and its user-workload instance sets
  `arbitraryFSAccessThroughSMs.deny: true` (the platform instance
  deliberately does not, because the service-ca file machinery its
  pod mounts is exactly what the charts' ServiceMonitors name —
  the recorded reason this layer's denial is a divergence, not an
  imitation). The operator's watch is scoped through a checked
  catalog transform: the committed CSV now carries
  `--namespaces=openshift-monitoring` on its operator container —
  inserted by `make pin-monitoring-catalog`'s watch-scope transform
  as one new argument line beside the container's last argument
  (the splice is byte-level, so the rest of the file survives
  byte-for-byte; the live re-run over the pinned bundle produced
  exactly the one-line diff, and a second run was byte-identical),
  refused loudly on every shape it must not guess at (a deployment
  with more than the one operator container, a pre-existing
  namespace argument, a container with no arguments to anchor on) —
  and the shared CSV validator requires the argument on every
  container (exactly one `--namespaces` naming
  `catalog.WatchNamespace`, no `--deny-namespaces`, which the
  pinned binary refuses to run beside an allow list), so a
  regenerated bundle committed without the transform, or a hand
  edit removing the argument, fails at assembly time. The
  scoping is the operator's whole informer set — the Prometheus
  and PrometheusAgent custom resources, the ServiceMonitors,
  PodMonitors, Probes, and PrometheusRules, the Secrets and
  ConfigMaps, the StatefulSets — read from the v0.70.0 controller
  constructors; the kubelet controller still writes its
  kube-system Service (it is instantiated independent of the
  namespace arguments, unchanged behavior). The instance's input
  surface is scoped to match: `serviceMonitorNamespaceSelector`
  and `ruleNamespaceSelector` carry the well-known
  `kubernetes.io/metadata.name` label naming openshift-monitoring
  (the shape CMO's own instances use, on the name label because
  this layer labels no namespaces with a tenant label), the label
  selectors stay empty, and `arbitraryFSAccessThroughSMs.deny` is
  set — the operator's `SelectServiceMonitors` rejects a selected
  ServiceMonitor whose endpoints carry a `bearerTokenFile` or a
  TLS config naming files (read from `resource_selector.go` at the
  pin), so the credential channel is closed at selection. Verify
  gained the matching findings: the denial missing or false, and
  either namespace selector drifted from the render — through the
  same Prometheus read the image check uses, compared exactly
  against the render's shape. The §13 fidelity record is reworked
  to state what the scoping does not bound: RBAC governs what the
  Prometheus pods can discover through the Kubernetes API, never
  what credentials a scrape configuration may use or what HTTP
  destinations it may reach; secret-backed credentials and every
  other endpoint field stay the writer's to choose; the operator
  keeps its cluster-wide RBAC and the watch scope bounds
  reconciliation, not the identity's rights, so openshift-monitoring
  itself must be a trusted namespace. Regressions: four catalog
  refusal cases (the scope argument missing, naming another
  namespace, the deny list, doubled), the tool's transform test
  (the one-line insertion byte-exact, every refused shape), the
  layer-side seam test (the committed CSV's scope argument names
  the proof namespace — the catalog validator pins the argument
  to `catalog.WatchNamespace`, the seam test pins that namespace
  to the layer's), six Verify refusal cases over the converged
  world (the denial missing and false, each namespace selector
  absent, empty, and naming another namespace), and the committed
  live cases in `TestCreateWithMonitoringLayer`: the denial turned
  off and the selector retargeted each FAIL `layer:monitoring`
  through the CheckResults and restore PASSes again — one live
  discovery recorded in the test: the field is
  `x-kubernetes-map-type: atomic`, so a merge patch carrying the
  empty object is a no-op at the apiserver, and the broadening
  drift is staged by naming another namespace (the empty-map
  shape stays covered hermetically, through the body the fake
  serves) — plus the security round's two live negatives: a benign
  one-replica Prometheus CR in a throwaway namespace is ignored by
  the scoped operator (no StatefulSet, no pod, and no status
  condition — the operator writes conditions on everything it
  reconciles, so an empty status is its never having been
  enqueued; the witness that the operator reconciled in-scope
  objects created after it is the chart's rule group loading
  through the instance's serving config), and a ServiceMonitor of
  the layer's own shape except a `bearerTokenFile` naming the
  Prometheus pod's ServiceAccount token is refused at selection —
  the exporter's up query still returns exactly one sample, where
  a selected monitor pointing at the same exporter would scrape
  it twice; the chart's file-referencing monitor is still accepted
  by the served CRDs and now refused at selection, recorded as
  part of the service-ca gap. Mutations, each proven to bite alone
  via `go test -overlay` (the tree untouched), each failing at
  exactly its own subtests with
  `TestVerifyPassesTheConvergedWorld` passing under every one: the
  twelve monitoring verify overlays regenerated against the new
  file plus the new `verify-scope` (the scope findings compiled
  out, failing the six unscoped-instance subtests), the
  `monitoring-config-refusal` overlay re-run and still biting, a
  catalog overlay with the watch-scope check compiled out (failing
  the four scope refusals), and a tool overlay with the
  insertion removed (failing the transform test). Verified
  (2026-12-02): the hermetic suite fresh (`-count=1`) passes, 38
  packages, `go vet` clean plain and with the integration tag,
  golangci-lint reports 0 issues, the changed packages (monitoring,
  monitoring/catalog, pin-monitoring-catalog) pass under `-race`,
  and `make check-pins` exits 0 with the unchanged report (22
  entries, 8 current, 5 drifted, 0 unknown, 9 excluded — no new
  pins: the watch scope is repo-authored content, checked by the
  shared validator, not a pinned input). Live on Docker Desktop
  28.1.1, the daemon idle with 0 containers and 0 clusters checked
  before and after each run: `TestCreateWithMonitoringLayer` PASS
  (164.3 s — the baseline PASS through the CheckResults, the
  targetPort and selector regressions, the denial and
  input-surface drifts with their restores, the out-of-scope
  operand ignored, the file-credential monitor refused at exactly
  one up sample, and the full verify PASS after the cleanup) and
  `TestCreateDefaultCountFullProfileAndVerify` PASS (300.0 s) with
  all eight layers on both clusters and the full verify asserting
  every CheckResult Pass through the scope checks. Beyond the
  committed tests, the drift shapes reproduced first-hand through
  the real CLI on a fresh single-cluster monitoring profile: the
  selector naming another namespace FAILs naming the input-surface
  finding, the selector nulled FAILs, the denial false FAILs
  naming the arbitraryFSAccessThroughSMs finding, and restoring
  the rendered shape is all-PASS exit 0. Scope held: the monitoring
  layer's render, Verify, package doc, and its three test files,
  the catalog package's validator and the committed CSV (one line,
  regenerated by the tool against the pinned bundle), the
  regeneration tool and its tests, the integration test's live
  cases, docs/maintenance.md's monitoring-catalog procedure, the
  §13 fidelity record, and this record — no README, no pin values,
  no examples, no `.github/`, and the `.mutations/` overlays plus
  the locally built `assets/route-shim/route-shim` binary stay
  uncommitted scratch.
- **The monitoring watch-scope review round** (the code review on the
  security round, one blocking finding on the validator's closure
  and one on the regeneration tool's shape, both taken with the
  review's two non-blocking findings and the verify round's carried
  P3s) — the P1: the shared CSV validator required the
  `--namespaces` argument but accepted anything else beside it, and
  the pinned operator's operand-specific namespace flags
  (`--prometheus-instance-namespaces`,
  `--alertmanager-instance-namespaces`,
  `--alertmanager-config-namespaces`,
  `--thanos-ruler-instance-namespaces`, v0.70.0
  cmd/operator/main.go) each take precedence over the allow list for
  their operand's custom resources — so a CSV carrying one would run
  the operator normally while it reconciled Prometheuses wherever
  the override pointed, and the live rollout check would accept it,
  because it compares the live Deployment against the accepted CSV.
  The checked catalog now fails closed on the whole argument shape:
  the operator container must carry exactly the pinned bundle's
  three arguments (the kubelet-endpoints Service target, the
  config-reloader image argument — its digest still bound to the pin
  table by the image check — and the watch scope), the
  operand-specific overrides are refused in their own words (the
  precedence hazard is silent at run time, so the refusal names it),
  and the deny list keeps its named refusal; anything beyond the
  three, missing, doubled, or reordered, is a refusal. The blocking
  simplicity finding on the tool, the same closure from the other
  side: one argument line in one known CSV does not need a second
  CSV model, a YAML discovery pass, and a multi-deployment splice
  algorithm — the splice is now the checked byte-level edit the
  review independently reproduced the committed bytes with: find the
  reloader argument line (the prefix the validator itself requires,
  `catalog.ReloaderArgPrefix`, exported so the anchor and the
  required shape cannot drift apart), require exactly one across
  the manifest set, insert the scope line beside it at its own
  indentation. The structural questions the old transform screened
  itself (a second container, a pre-existing namespace argument, an
  argumentless container) are the shared validator's — which run()
  calls on the splice's output before anything is written, and
  which the exact-shape check now refuses with the container's name
  in the finding. Regressions: two new catalog refusal cases (the
  operand-specific override; a second container beside the
  operator, the coverage the tool's own test used to carry), the
  four scope cases restated against the exact-shape messages, the
  tool's splice test rewritten to the anchor's own refusals (no
  reloader line; the line twice in one file — the duplicate-anchor
  case the verify round asked to stage), and a round-trip proof
  over the committed manifests themselves: the committed set minus
  the scope line, spliced, is the committed set byte-for-byte —
  regeneration reproduces exactly the committed content, the
  property a bundle bump relies on, now pinned hermetically against
  the committed bytes instead of only re-proven live at each bump.
  The review's P2, taken: the integration test's file-credential
  case asserted only a one-shot up-sample count, which a newly
  accepted target that has not emitted its first sample would also
  satisfy — the rejection is now the operator's own, read from its
  log (one line naming the skip, the monitor's namespace/name, and
  the fs-access finding, the exact shape the pinned
  resource_selector.go logs at warn level on every selection pass),
  through a bounded poll after the rule-group witness that proves a
  selection pass has run; the up-sample count stays as the end
  state the rejection leaves. The review's P3, taken: the
  unscoped-instance test cases that labeled a nil namespace
  selector "cluster-wide" are renamed to the truth (the nil
  selector selects only the instance's own namespace — the pinned
  selection code says so — and equals the render's set only
  because the instance lives in the namespace the render names, so
  it is refused as drift, not as a broadening; the empty selector
  is and stays the cluster-wide one), and the verify round's two
  carried wording P3s are folded in (the catalog-Service selector
  finding carries the facts alone, the non-match with the catalog
  pod's labels; requireOnlyMonitoringLayerFails's comment claims
  only what the assertion reads — a missing layer:monitoring
  result, not a silently skipped sibling check). Verified
  (2026-12-02): hermetic suite fresh (`-count=1`) 38 packages ok,
  `go vet` clean plain and with the integration tag, golangci-lint
  0 issues, `-race` clean on the changed packages (monitoring,
  monitoring/catalog, pin-monitoring-catalog), `make check-pins`
  exit 0 with the unchanged report (22 entries, 8 current, 5
  drifted, 0 unknown, 9 excluded — no new pins: the argument-shape
  check and the splice are repo-authored content over the same
  pinned inputs, and the committed CSV itself is untouched, not
  regenerated). Live on Docker Desktop 28.1.1, the daemon idle
  with 0 containers and 0 clusters checked before and after:
  `TestCreateWithMonitoringLayer` PASS (153.6 s — the baseline PASS
  through the CheckResults, the targetPort and selector regressions
  with their restores, the denial and input-surface drifts with their
  restores, the out-of-scope operand ignored, the file-credential
  monitor refused with the operator's own skip line witnessed
  before the one-sample end state, and the full verify PASS after
  the cleanup) and `TestCreateDefaultCountFullProfileAndVerify`
  PASS (318.3 s) with all eight layers on both clusters and the
  full verify asserting every CheckResult Pass through the scope
  checks. Mutations, each proven to bite alone via `go test
  -overlay` with the tree untouched: the catalog watch-scope
  overlay regenerated against the new check (failing at all six
  scope subtests, the two new cases included, with the converged
  world and the seam test passing under it), a new catalog overlay
  with only the operand-override loop removed (the override case
  fails at its message, the exact-shape refusal still firing —
  proving the case pins the named hazard, not just any refusal),
  and the tool overlay with the insertion removed, regenerated
  against the new splice (failing the splice test and the round
  trip); the standing verify-scope, verify-selector, and
  monitoring-config-refusal overlays re-run and still biting at
  their own subtests under the renamed cases and the trimmed
  message. Scope held: the catalog
  package's validator and its tests, the regeneration tool's splice
  and its tests, the monitoring layer's selector finding message,
  the unscoped-instance test names and comment, the integration
  test's file-credential case and result-read comment,
  docs/maintenance.md's procedure, and this record — no README, no
  pin values, no committed CSV bytes, no examples, no `.github/`,
  and the `.mutations/` overlays plus the locally built
  `assets/route-shim/route-shim` binary stay uncommitted scratch.

- **The monitoring process-shape review round** (the code review on
  the watch-scope round, one P1 on the validator's closure and one
  blocking simplicity finding on its redundant diagnostics, both
  taken with the review's two non-blocking P3s) — the P1: the
  exact-argument check read only the operator *container*'s Args,
  while the pinned OLM v0.46.0 renders the CSV's declared pod spec
  into the live Deployment verbatim (read from its
  `deploymentForSpec`: the declared spec is carried whole, the only
  mutations being labels, annotations, owner refs, the
  Subscription-config initializers, and the one env addition), so a
  CSV carrying a restartable init container — `restartPolicy:
  Always`, a native sidecar since Kubernetes 1.33 and on the v1.36
  nodes this repo serves, starting before the operator container
  and running beside it for the pod's life without stalling the
  rollout — or an explicit `command` would pass validation, be
  rendered by OLM, roll out, and be vouched for by the live
  comparison, which compares only what the accepted CSV declares:
  operator code and a watch riding a container the argument
  predicate never read. The validator (now
  `operatorProcessShapeIsPinned`) requires the pinned bundle's
  whole process shape: no init containers, the one operator
  container, the image's own entrypoint, and the three pinned
  arguments — the digest check unchanged — and the rollout check
  compares Command too, one field (the declaration is pinned to
  the entrypoint, so any live entry is an injection; semantic
  equality, so an absent field and an empty list read the same),
  never quoting the value. The blocking simplicity finding, the
  same closure from the diagnostic side: the explicit
  operand-override prefix table, its nested scan, and the deny-list
  branch are gone — the exact-argument predicate already refuses
  every one of those inputs, so one finding states the required
  shape and carries the one explanation that is not sugar (the
  operand-specific namespace flags take precedence over the allow
  list for their operand's custom resources, so no namespace
  argument may ride beside the scope), the override test case now
  asserts the refusal like every other argument-shape case instead
  of redundant dedicated wording, and enforcing the one container
  directly dropped the per-container scope loop. Regressions:
  three new catalog refusal cases (the reordered arguments — the
  verify round's carried P3, the order-sensitivity claim now staged
  instead of only probed through the public API; the restartable
  init container with the pinned image, the review's own overlay
  shape, so every image check passes and the refusal is the init
  container alone; the explicit command), the live-drift sibling
  in the rollout-proof table (an injected command on the converged
  operator Deployment, refused through the install path), and the
  argument-shape cases restated against the one finding they now
  share. The round-trip test's premise check counts the lines it
  strips instead of scanning every file twice (the review's second
  P3). Verified (2026-12-02): hermetic suite fresh (`-count=1`)
  38 packages ok, `go vet` clean plain and with the integration
  tag, golangci-lint 0 issues, `-race` clean on the changed
  packages (monitoring, monitoring/catalog, pin-monitoring-catalog),
  `make check-pins` exit 0 with the unchanged report (22 entries,
  8 current, 5 drifted, 0 unknown, 9 excluded — no new pins: the
  process-shape check is repo-authored logic over the same pinned
  inputs, and the committed CSV is untouched, not regenerated, so
  pre-existing clusters stay reusable). Live on Docker Desktop
  28.1.1, the daemon idle with 0 containers and 0 clusters checked
  before and after: `TestCreateWithMonitoringLayer` PASS (197.2 s —
  the rollout wait holding with the new Command comparison against
  the real OLM-rendered Deployment, the file-credential monitor
  refused with the operator's own skip line, the inline negative
  cases with their restores, and the full verify PASS) and
  `TestCreateDefaultCountFullProfileAndVerify` PASS (301.8 s) with
  all eight layers on both clusters and the full verify asserting
  every CheckResult Pass. Mutations, each proven to bite alone via
  `go test -overlay` with the tree untouched: the catalog
  whole-check overlay regenerated against the new function (failing
  at all nine shape subtests — the six argument cases, the init
  container, the command, and the second container — with the
  committed-catalog assembly passing under it), three new per-arm
  catalog overlays (the init check removed fails exactly the
  restartable-init case; the container-count check removed exactly
  the second-container case; the command check removed exactly the
  explicit-command case), a new waits overlay with the rollout
  Command comparison removed (failing exactly the injected-command
  case, the converged-world install passing under it), and the
  standing tool-insert-removed overlay re-run and still failing
  the splice test and the round trip; the standing verify-scope and
  monitoring-config-refusal overlays re-run and still biting at
  their own subtests; the operand-override-removed overlay is
  retired with the check it mutated. Scope held: the catalog
  package's validator and its tests, the monitoring layer's rollout
  check and its test files, the regeneration tool's round-trip
  test, docs/maintenance.md's procedure, the §13 rollout-wait
  record, and this record — no README, no pin values, no committed
  CSV bytes, no examples (stackrox `env.openshift=false` intact),
  no `.github/`, and the `.mutations/` overlays plus the locally
  built `assets/route-shim/route-shim` binary stay uncommitted
  scratch.

- **The monitoring role-binding review round** (the code review on
  the process-shape round, one P1 on the image checks' closure and
  one blocking simplicity finding on the paths the supported shape
  had already subsumed, both taken) — the P1: the reloader argument
  was only prefix-checked and the image check read membership in an
  unordered pin set, so the review passed the committed manifests
  back through `ValidateManifests` with only the reloader changed to
  the operator digest, then with both image roles swapped — both
  validated, because both digests are in the rewrite table and the
  prefix was present; assembly would accept a catalog that runs the
  reloader as the operator or injects the operator binary into every
  Prometheus pod as its config reloader, and the live rollout
  comparison takes its expectation from the accepted CSV, so it is
  not an independent role check. The fix is the slot's own pin, not
  table membership: the two rewrite-table rows are now the named
  definitions `OperatorImagePin` and `ReloaderImagePin` (`ImagePins`
  is built from them, so the regeneration table and the checks read
  one source), and the validator's new `pinnedDeploymentImages`
  reads the two known image slots directly — the operator
  container's image must be exactly the operator pin's digest, the
  reloader argument's value exactly the reloader pin's — so a
  floating reference, a foreign digest, or a role swap between the
  slots is a refusal at assembly time. The blocking simplicity
  finding, the same closure from the diagnostic side: the deployment
  shape is validated first, the nonempty deployment list included
  and the name checks folded in, and the generic membership scan is
  gone with the digest-shape pattern and the init-container
  traversal it served — the zero-container check is subsumed by the
  one-container shape, and the slot reads index the one container
  and the three arguments the shape pinned (the call order is the
  contract, stated in both doc comments and guarded by the
  no-containers case, which fails loudly if a refactor ever reads
  the slots first). Regressions: four new catalog refusal cases
  (the review's two probes — the reloader argument carrying the
  operator image, and both image roles swapped, whose want is the
  clause both slot findings carry so either arm alone refuses the
  swap and the case fails only when both slot checks are gone; the
  operator container running the reloader image; a CSV with no
  install deployments, the vacuous pass the nonempty check closes),
  the floating reloader case restaged to drift only its value
  (three arguments kept, so it reaches the slot check instead of
  the argument shape), the floating-image and foreign-image cases
  restated against the slot finding, the no-containers case moved
  beside the second-container case at the table's end (the count
  arm's two sides together, the call-order guard last), and the
  committed-images test strengthened from table membership to
  exactly the two named pins in their slots. The tool's validation
  print names the slot binding, and the integration test's
  independent read of the live operator Deployment's image names
  `OperatorImagePin` instead of `ImagePins[0]`. Verified
  (2026-12-02): hermetic suite fresh (`-count=1`) 38 packages ok,
  `go vet` clean plain and with the integration tag, golangci-lint
  0 issues, `-race` clean on the changed packages (monitoring,
  monitoring/catalog, pin-monitoring-catalog), `make check-pins`
  exit 0 with the unchanged report (22 entries, 8 current, 5
  drifted, 0 unknown, 9 excluded — no new pins: the named pins are
  the same two rows the table already carried, and the committed
  CSV is untouched, not regenerated, so pre-existing clusters stay
  reusable). Live on Docker Desktop 28.1.1, the daemon idle with 0
  containers and 0 clusters checked before and after:
  `TestCreateWithMonitoringLayer` PASS (167.3 s — the converged
  install validating through the new slot checks with the rollout
  wait holding against the real OLM-rendered Deployment, the inline
  negative cases with their restores, and the full verify PASS) and
  `TestCreateDefaultCountFullProfileAndVerify` PASS (307.4 s) with
  all eight layers on both clusters and the full verify asserting
  every CheckResult Pass. Mutations, each proven to bite alone via
  `go test -overlay` with the tree untouched: the shape whole-check
  overlay regenerated and renamed (`shape-check-removed`, was
  `watch-scope-removed`) failing all ten shape subtests cleanly and
  aborting at the eleventh — the no-containers case, whose container
  read the removed check guards, the abort itself proof the check
  is load-bearing for the reads that follow it; the init, count,
  and command per-arm overlays regenerated (the count arm failing
  the second-container case and aborting at the no-containers case
  the same way); two new per-arm slot overlays (the operator-slot
  check removed fails exactly the three cases whose only refusing
  arm is the operator slot; the reloader-slot check removed exactly
  its two) and the image-slots whole-function overlay (failing all
  six image cases and the committed-images test); the
  tool-insert-removed overlay regenerated against the tool's new
  print, still failing the splice test and the round trip; and the
  standing rollout-command-removed, monitoring-config-refusal, and
  verify-scope overlays re-run and still biting at their own
  subtests — with both mutation runners now carrying per-overlay
  targets and default patterns, closing the verify round's carried
  note: the top-level run.sh had been targeting monitoring.go for
  the waits overlay and defaulting verify-scope to a pattern that
  never reaches its subtests (a silent no-op that reads as a pass),
  and the monitoring-catalog overlays gained a runner of their own
  that runs the whole package, so a stopped-biting overlay shows a
  bare ok with zero FAIL lines. The verify-selector overlay's
  staleness stays open as before — verify.go is untouched this
  round. Scope held: the pins package's named definitions, the
  catalog package's validator and its tests, the regeneration
  tool's validation print, the integration test's image read,
  docs/maintenance.md's procedure, and this record — no README, no
  pin values, no committed CSV bytes, no examples (stackrox
  `env.openshift=false` intact), no `.github/`, no pushes, no tags,
  and the `.mutations/` overlays plus the locally built
  `assets/route-shim/route-shim` binary stay uncommitted scratch.

- **The monitoring single-pass review round** (the code review on
  the role-binding round, one blocking simplicity finding and one
  P2, both taken) — the blocking finding: the shape check and the
  slot reads traversed the same deployments in two helpers, the
  second indexing `Containers[0]` and `Args[1]` without checking
  their lengths because the first had run earlier — a contract held
  by call order and doc comments, not by the code's own shape. The
  fix is one pass: `pinnedOperatorDeployments` checks each
  deployment's process shape, then checks and collects its two
  image slots in the same loop iteration, so the slot reads' bounds
  are the checks above them, not a call order elsewhere (the
  no-containers refusal case still guards the local ordering — a
  refactor that hoists the reads above the count check fails there,
  loudly). Every refusal message, the nonempty-list refusal, the
  exact role checks and their tests, and the live Command
  comparison are unchanged; no manifest or pin-value change. The
  P2: docs/maintenance.md and the check-pins inventory's monitoring
  bundle entry directed maintainers to edit `ImagePins`, which is
  now derived from the named definitions — both name
  `OperatorImagePin` and `ReloaderImagePin` as the edit points,
  stating why: the validator binds each slot to its own pin, so
  editing only the table would not update the check. Verified
  (2026-12-02): hermetic suite fresh (`-count=1`) 38 packages ok,
  `go vet` clean plain and with the integration tag, golangci-lint
  0 issues, `-race` clean on the changed packages (monitoring,
  monitoring/catalog, pin-monitoring-catalog), `make check-pins`
  exit 0 with the unchanged report (22 entries, 8 current, 5
  drifted, 0 unknown, 9 excluded — no new pins, the committed CSV
  untouched). Live on Docker Desktop 28.1.1, the daemon idle with 0
  containers and 0 clusters checked before, between, and after:
  `TestCreateWithMonitoringLayer` PASS (151.6 s) and
  `TestCreateDefaultCountFullProfileAndVerify` PASS (285.4 s) with
  all eight layers on both clusters. Mutations, each proven to bite
  alone via `go test -overlay` with the tree untouched, each
  regenerated against the merged function as a minimal
  single-check removal: shape-check-removed (the whole shape pass
  gone) failing all ten shape subtests and aborting at the
  no-containers case with index out of range — the abort itself
  proof the count check is load-bearing for the container read
  below it; the init, count, and command per-arm overlays failing
  exactly their own case (count aborting at no-containers the same
  way); the operator-slot overlay failing exactly its three cases
  and the reloader-slot overlay exactly its two, the both-swapped
  case passing under each single arm by design and failing only
  under image-slots-removed, which fails all six image cases and
  the committed-images test; and the standing tool-insert-removed,
  rollout-command-removed, verify-scope, and
  monitoring-config-refusal overlays re-run and still biting at
  their own subtests. The verify-selector overlay's staleness stays
  open as before — verify.go is untouched this round. Scope held:
  the catalog package's validator and its test comment,
  docs/maintenance.md's procedure, the check-pins inventory's
  monitoring bundle entry, and this record — no README, no pin
  values, no committed CSV bytes, no examples (stackrox
  `env.openshift=false` intact), no `.github/`, no pushes, no tags,
  and the `.mutations/` overlays plus the locally built
  `assets/route-shim/route-shim` binary stay uncommitted scratch.

- **The monitoring ingress-boundary security round** (the security
  review on the single-pass round, one blocking P1, taken) — the
  finding: the layer's Prometheus instance serves its web API with
  no authentication behind the operator-created governing Service,
  which every pod in the cluster can dial, and the pinned operand
  v2.48.0 is an affected release of CVE-2026-42154 (the remote-read
  endpoint allocates from a snappy-declared length before
  validation; unauthenticated denial of service, upstream High,
  CVSS 7.5 AV:N/AC:L/PR:N/UI:N/S:U/C:N/I:N/A:H). The preferred
  remedy — a fixed, digest-pinned release compatible with the
  pinned operator — does not exist: the operator v0.70.0's
  compatibility matrix (read from its source at the tag) tops out
  at the pinned 2.48.0 itself, and the advisory's fixed releases
  are 3.5.3 and 3.11.3 only, both outside the matrix and both
  postdating the operator pin by a year; the 2.x line has no fix.
  The boundary the advisory's own workaround names is what shipped:
  a NetworkPolicy in `openshift-monitoring` selecting the governing
  Service's own pod selector (`app.kubernetes.io/name: prometheus`,
  read from the pinned operator's `makeStatefulSetService` — the
  pods the affected listener is reachable through are exactly the
  pods the policy bounds) and allowing ingress only from the live
  nodes' addresses, each node's InternalIP and its pod-CIDR gateway
  as single-host CIDRs read from the cluster at apply time (the
  kubelet's probes and the apiserver's service proxy are the two
  node-local processes that must keep reaching the listener; a node
  missing either address is a loud refusal, not a skipped entry).
  Enforcement was established first-hand before the design was
  committed: on a minimal kind cluster, a default-deny selecting one
  pod blocked a cross-namespace client both through its Service and
  by direct pod IP, while the apiserver's service proxy answered
  and the kubelet's liveness probes kept the pod Ready — and
  kindnet's mechanism was read from the node's nftables table: the
  `kindnet-network-policies` table queues pod-destined traffic to a
  userspace verdict while `meta skuid 0 accept` exempts the node's
  own root processes (the kubelet and the apiserver), so the node
  paths survive regardless of the allow list and the ipBlock
  entries are the portable form of the rule rather than the
  load-bearing one on this substrate. The boundary is applied with
  the proof objects, before the instance exists, so no Prometheus
  pod is ever scheduled outside it; the rule carries no port filter
  (the node's processes are trusted, and a port list would couple
  the boundary to the operand's probe ports for no security gain —
  a coupling the reviewer would have to justify against nothing).
  The closure is proven live on every create and every verify, not
  merely rendered: the layer's own exporter image gained a dial
  mode (the route-shim `fetch` precedent — the cluster's own local
  image, pull policy Never, stdlib-only), and the probe runs it as
  a throwaway pod in the workload namespace outside the bounded
  one — first a control dial to the exporter's own Service (the
  instrument check: a probe that cannot connect anywhere
  certifies nothing), then the verdict dial to the governing
  Service's web port, required to fail as a policy verdict
  (`i/o timeout` or `connection refused` — never a name that does
  not resolve, which is a broken probe, and never a connection,
  which is the security finding itself); both pods are removed with
  UID-preconditioned deletes and confirmed removal, the
  scc-admission transient-probe precedent, and a leftover from an
  interrupted run is cleared at the next probe's start (the probe's
  leftovers are inert finished pods, not exposures — the route-shim
  age-gated sweep's machinery is not warranted, and a name
  collision with a concurrent run fails loudly at the wait, never
  with a wrong verdict). Verify gained the shape findings for the
  same contract — the policy present, selecting the governing
  Service's pod set, policing Ingress, and allowing exactly the
  live nodes' addresses (a broadened or foreign CIDR is the hole; a
  source set disagreeing with the live nodes either has the hole or
  would starve a node's own probes) — beside the live probe that
  runs after the problems gate, and the exporter image read in
  Verify is the locally derived `imageRef()`, so a drifted
  deployment fails before the probe could run against an image the
  cluster does not carry. The fidelity record states what the
  boundary is not: real OpenShift authenticates the platform
  Prometheus's web endpoint (the bearer token
  `cluster-monitoring-view` grants) where this substrate bounds the
  same endpoint at ingress, because nothing in the layer can stand
  in front of the listener the way OCP's serving machinery does;
  whoever can write a NetworkPolicy in `openshift-monitoring` can
  re-open what the boundary closed (the namespace is the trust
  boundary, the same truth the tenant-selector paragraph records);
  and a pod that could spoof a node's source address would pass
  the allow list — pod-level privileges this substrate's own
  workloads do not carry, the standard residual risk of an ipBlock
  allow list. The check-pins inventory's monitoring operand entry
  now carries the advisory the crane entries' style records
  (reassess at every bump; a bundle bump whose matrix includes a
  fixed release should take it and record whether the boundary
  stays), and the root README's layer table states the boundary
  and its live proof beside the layer's other claims. One carried
  note closed: the verify-selector overlay's staleness — verify.go
  changed this round, so all twelve standing `verify-*` overlays
  and `monitoring-config-refusal` (a full copy of the changed
  monitoring.go) were regenerated against the current files as
  minimal single-check removals, each re-proven to bite at exactly
  its own subtests with the converged world passing under every
  one. Regressions: seven Verify refusal cases (the boundary gone,
  selecting another pod set, not policing ingress, a foreign CIDR,
  a missing node address, a pod source, and a node the allow list
  never covered), the probe's verdict cases through both the public
  Verify and the install path (the verdict dial connecting, a
  failure that is not a policy verdict, the control dial broken,
  and a probe pod that never finishes), the source computation's
  shapes and refusals (single-host CIDR forms, the sort, the
  de-duplication, the missing-InternalIP, missing-pod-CIDR, and
  empty-node-list refusals), the rendered policy's shape, the
  install-path assertion that the boundary is among the applied
  objects, and the integration suite's boundary section — the
  policy's shape read independently against the live node list, a
  benign dialer pod (the exporter image, dial mode) proving the
  control connects and the governing Service's web port refuses,
  and the drift negative: the policy deleted FAILs layer:monitoring
  through the CheckResults naming the gone finding, restored it
  PASSes again. The fake apiserver gained what the probe needs —
  POST and DELETE handling (a create stores under its own name
  with a UID the cleanup's preconditions read; a delete removes
  the stored object and any fixed GET response, the apiserver's
  own 404-after-delete semantics), a registered-answer kubelet for
  created probe pods (a created pod with an answer lands in its
  terminal phase with its dial log; one without never finishes),
  and the nodes list — and its client builder now sets the JSON
  content type the way RESTConfig does for real kubeconfigs, the
  first typed-clientset request body in the layer's tests having
  arrived as protobuf otherwise. The exporter image's content hash
  rolled with the dial mode (the hash is the build context's). No
  new pinned input: the policy and the probe are repo-authored
  content. Verified: hermetic suite fresh (`-count=1`) 38 packages
  ok, `go vet` clean plain and with the integration tag,
  golangci-lint 0 issues, race ok on the changed packages
  (monitoring, monitoring-exporter), `make check-pins` exit 0 with
  the unchanged 22-entry report (8 current, 5 drifted, 0 unknown,
  9 excluded). Mutations, each proven to bite alone via `go test
  -overlay` with the tree untouched, each failing at exactly its
  own subtests with the converged world passing under every one:
  the new verify-boundary (the shape findings compiled out, failing
  the seven boundary refusals), the new boundary-verdict-removed
  (the verdict dial's discrimination removed, failing the
  connecting and not-a-policy-verdict cases through Verify and the
  open-boundary case through the install path, the control-dial
  and leftover cases still passing under it), the new
  boundary-apply-removed (the policy dropped from the applied set,
  failing the install-path assertion), and the twelve regenerated
  `verify-*` overlays plus the regenerated
  `monitoring-config-refusal` and the standing
  `rollout-command-removed` re-run and still biting at their own
  subtests. Live on Docker Desktop 28.1.1, the daemon idle with 0
  containers and 0 clusters checked before and after:
  `TestCreateWithMonitoringLayer` PASS 300.6 s — the create
  building and loading the rolled exporter image, the layer's
  boundary probe holding on the real cluster (the control dial
  connecting, the governing Service's web port refusing the
  workload-namespace dialer), the inline negative cases with their
  restores including the new boundary-deleted FAIL and restore
  PASS, and the test's own dialer pair confirming the refusal
  independently of the layer's probe — and
  `TestCreateDefaultCountFullProfileAndVerify` PASS 356.3 s with
  all eight layers on both clusters and the full verify asserting
  every CheckResult Pass, the boundary probe included on each, no
  leftover clusters or containers after. Scope held: the monitoring
  layer's render, Verify, install, and package doc, the new
  boundary probe, the exporter's dial mode and its tests, the test
  fakes, the integration test's boundary section, the check-pins
  inventory's operand entry, the root README's layer-table row, the
  §13 design and fidelity records, and this record — no pin values,
  no committed CSV bytes, no examples (stackrox `env.openshift=false`
  intact), no `.github/`, no pushes, no tags, and the `.mutations/`
  overlays plus the locally built `assets/route-shim/route-shim`
  binary stay uncommitted scratch.

- **The monitoring boundary review round** (the code review on the
  ingress-boundary round c1aa0c2, changes requested — three P1s and
  a blocking simplicity finding, all taken) — the findings, each
  grounded in the committed code: the boundary policy was applied
  appended after the proof objects, whose last item is the Prometheus
  CR, while `kube.Client.Apply` writes in slice order, so an operator
  could begin reconciling before the policy existed and a failed
  policy write did not prevent the CR write — contradicting the
  stated install invariant; the probe's pre-clean force-deleted any
  pod holding either fixed probe name with neither an ownership check
  nor a UID precondition, so Verify could delete a workload it did
  not create; and the shape check ignored selector expressions and
  skipped ingress rules carrying no sources — a rule with no `from`
  matches every source, so the check could PASS a wide-open policy —
  while the probe accepted any log containing "i/o timeout",
  including a DNS lookup timeout's raw error text, certifying closure
  before any TCP attempt. The simplicity finding: the node and
  pod-CIDR discovery had no demonstrated requirement on this
  substrate — the reviewer's own live test on the pinned kind node
  image showed a plain default-deny blocking a benign client through
  the Service and the pod IP while the authenticated API proxy
  answered and the workload stayed Ready with zero restarts. What
  shipped: the boundary is now a selector-scoped default-deny — the
  governing Service's pod selector, the Ingress policy type, and no
  ingress rule at all (any rule is an allowance, and one with no
  `from` matches every source) — and the whole node-source machinery
  (`nodeIngressSources`, `hostPrefix`, `podCIDRGateway`, the nodes
  list in the fake apiserver, and their tests) is gone: the
  node-local paths survive the deny because kindnet exempts the
  node's root processes, the behavior the previous round read from
  the node's nftables table and this round's default-deny re-proves
  live on every run. The policy is applied in its own apply before
  the proof objects' apply, so the Prometheus CR cannot be written
  before the policy object exists and a failed boundary apply writes
  no proof object at all — with the object-order truth stated
  honestly (the object's presence is not its enforcement; the CNI
  programs the rule in its own time, and the live probe after the
  instance is available is what proves the listener closed). The
  probe is one pod, not two: a generated name (`monitoring-boundary-`
  completed by the apiserver, so no run can collide with a pod
  another run or workload holds), run in the workload namespace,
  carrying both dials so they share one pod's networking — the
  control dial to the exporter's own Service and the verdict dial to
  the governing Service's web port. The arbitrary pre-deletion is
  gone entirely: the probe never deletes anything it did not create,
  the wait is bound to the created pod by UID (a name whose holder
  was replaced mid-wait is a loud refusal, never a verdict read from
  a foreign pod), and the cleanup is the UID-preconditioned,
  read-confirmed delete of the one created pod. The dial mode's
  protocol now distinguishes target resolution from TCP outcomes:
  each dial resolves its target first and dials the resolved
  address, printing one classified line (`control`/`verdict` plus
  `connected`/`timeout`/`refused`/`resolve-failed`/`error`), and the
  Go side reads the classes from the parsed lines, never from raw
  error text — a DNS timeout reads "i/o timeout" in its raw error
  but classifies `resolve-failed`, a broken probe and never a policy
  verdict; the classifier's DNS check is positional defense (the
  probe dials a resolved IP) and the exporter's unit test pins the
  timed-out lookup's classification directly. Verify's shape check
  reads the complete intended shape: the whole selector (labels
  equal to the governing Service's and no expressions — either half
  can broaden the selected pod set), Ingress among the policy types,
  and zero ingress rules. Regressions: the boundary shape cases
  restated for the default-deny (gone, another pod set, selecting
  through expressions, not policing ingress, an allow rule, and a
  rule with no source — the review's own false-PASS probe), the
  probe's verdict cases through both Verify and the install path
  (connecting, resolve-failed with the raw i/o timeout text staged
  in the line, a non-verdict error class, a broken control dial, a
  crashed pod, and a never-finishing pod), the install-path
  assertions (the boundary apply's request order ahead of the
  Prometheus CR, and no CR or exporter Deployment written when the
  boundary apply fails — the fake apiserver gained a staged-PATCH
  failure for exactly that), and the data-loss regression the review
  asked for: an unrelated pod in the workload namespace — including
  one holding each of the old fixed probe names — survives the probe
  untouched, asserted both by the recorded calls and by re-reading
  the pods. The integration test's independent dialer became the
  review's benign client over both exposure paths: one dialer pod
  per path (the governing Service, and the Prometheus pod's own IP
  read from the cluster), each running the two-dial protocol and
  required to connect its control and be refused its verdict. The
  carried P3s taken: the new narrative comments rewritten tight, and
  the `pinnedOperatorDeployments` comment in catalog.go shortened to
  its non-obvious rationale. The fake apiserver's create path now
  completes generated names server-side (the apiserver's own
  completion) and keys the registered kubelet answers on the pod's
  generateName; the nodes resource is gone from its discovery with
  the read that used it. The exporter image's content hash rolled
  with the dial mode. No new pinned input — the policy and the probe
  remain repo-authored content. Verified: hermetic suite fresh
  (`-count=1`) 38 packages ok, `go vet` clean plain and with the
  integration tag, golangci-lint 0 issues (the integration-tagged
  run's one QF1001 in lifecycle_test.go predates this round, present
  at HEAD), race ok on the changed packages (monitoring,
  monitoring-exporter), `make check-pins` exit 0 with the unchanged
  22-entry report (8 current, 5 drifted, 0 unknown, 9 excluded).
  Mutations, each proven to bite alone via `go test -overlay` with
  the tree untouched, each failing at exactly its own subtests with
  the converged world passing under every one that leaves it
  passing: the regenerated `boundary-apply-removed` (the boundary's
  apply call gone, failing the converged install's applied-set and
  order assertions and the new stops-on-failure test), the
  regenerated `boundary-verdict-removed` (the verdict discrimination
  gone with the control check kept, failing the connecting,
  resolve-failed, and non-verdict cases through Verify and the
  open-boundary case through the install path, the control-dial case
  still passing under it), the regenerated `verify-boundary` (the
  shape findings gone, failing all six boundary shape cases), and
  the twelve regenerated verify-* overlays plus the regenerated
  `monitoring-config-refusal`, the regenerated monitoring-catalog
  overlays (catalog.go's comment changed), and the standing
  `rollout-command-removed` and `tool-insert-removed` re-run and
  still biting at their own subtests. Live on Docker Desktop 28.1.1,
  the daemon idle with 0 containers and 0 clusters checked before
  and after: `TestCreateWithMonitoringLayer` PASS 277.7 s with the
  final tree — the create building and loading the rolled exporter
  image, the boundary applied in its own apply ahead of the proof
  objects (the log order visible), the layer's one-pod probe holding
  on the real cluster, the test's own dialers refused over both the
  governing Service and the pod IP with their control dials
  connecting, the inline negative cases with their restores
  including the boundary-deleted FAIL and restore PASS — and
  `TestCreateDefaultCountFullProfileAndVerify` PASS 363.3 s with all
  eight layers on both clusters and the full verify asserting every
  CheckResult Pass, the boundary shape findings and live probe
  included on each, no leftover clusters or containers after. Scope
  held: the monitoring layer's render, install, Verify, package doc,
  and boundary probe, the exporter's dial mode and its tests, the
  test fakes, the integration test's boundary section, catalog.go's
  comment, the root README's layer-table row, the §13 design and
  fidelity records, and this record — no pin values, no committed
  CSV bytes, no examples (stackrox `env.openshift=false` intact), no
  `.github/`, no pushes, no tags; the `.mutations/` overlays plus
  the locally built `assets/route-shim/route-shim` binary stay
  uncommitted scratch.

- **The boundary verdict-protocol round** (a standing simplification
  — no review input exists for this round, and unlike every prior
  round of this layer none is cited, because none was given: the
  probe's verdict read carried two protocols where one suffices, and
  that is the whole origin) — the verdict was the pod-log API read:
  the layer waited for the probe pod to finish, then streamed the
  pod's log and parsed the classified protocol lines, re-deriving in
  Go the discrimination the dial mode had already performed — the
  exporter prints its classified lines and exits zero only over a
  held boundary, so the parse read back what the process had
  already decided, through a second API the refusal paths then had
  to wrap (a log read that fails is its own error class, and a
  crashed pod's missing protocol lines needed their own refusals).
  What shipped: the verdict is the dial container's termination
  result, read from the same UID-checked pod the wait polled — exit
  code zero (the exporter exits zero only after the control dial
  connected and the verdict dial failed as a dropped or rejected
  connection) is the pass, and every other exit is a refusal naming
  the container, its exit code, and its termination message; the
  probe container runs with `TerminationMessagePolicy:
  FallbackToLogsOnError`, so the kubelet puts the probe's own log
  tail — the classified protocol lines, the exporter's words for
  which dial failed and how — into the termination message the
  refusal surfaces: a message naming the verdict dial connected is
  the boundary open, the security finding itself; one naming a
  resolution failure is a broken probe. The layer re-classifies
  nothing and never reads the pod's log API: one verdict protocol,
  the exit code. The classified lines stay printed — the
  integration test's independent dialers parse them over both
  exposure paths, and the exporter's own tests pin them — so the
  lines remain the probe's diagnostics while the exit code carries
  the verdict. A pod that finished with no termination result for
  the dial container certifies nothing: a loud refusal, the
  broken-status shape the old log read could not even express. The
  exporter's `lookupHost` and `dialTCP` became injectable vars so
  its tests stage resolution and dial outcomes hermetically (on
  loopback every port accepts or refuses, so a dropped packet's
  silence has no local form, and a resolution failure must not
  depend on the host's resolver): the held boundary's verdict dial
  is staged as the deadline's own timeout error with the deadline it
  ran under recorded — the bound is what ends a dropped packet's
  silence in the pod — and the open-boundary, broken-instrument,
  verdict-resolution-failure, non-verdict-failure, and refused
  shapes are staged the same way, the staged lookup's DNS timeout
  being the raw-"i/o timeout" false-PASS probe the boundary rounds
  pinned, now staged where the classification lives — and the old
  real black-hole dial (a TEST-NET address waited out under a
  shortened deadline) is gone with it: the staged error is the same
  shape the deadline produces, and the real packet drop stays where
  it can be produced, the live monitoring slice. The layer's cases
  follow the exit code: the fake apiserver's kubelet derives the
  terminal phase from the registered exit code the way the real one
  does (zero is Succeeded, anything else Failed) and leaves the
  message its log would, the verdict cases through both the public
  Verify and the install path stage the answer as exit code plus
  message with the refusals naming the failing dial exactly as the
  exporter words it, the no-termination-result case and the new
  foreign-pod-holder wait case sit beside them, the layer's old
  non-verdict-error case moved to the exporter's tests where the
  classification lives (the layer sees only the exit code), and a
  new install-path assertion pins the `FallbackToLogsOnError` policy
  itself — without it a live refusal names only the exit code, and
  which dial failed stays in a log nobody reads. Regressions: the
  exporter's dial cases restated for the seams and the exit code
  (the held boundary with its recorded deadline, the open boundary,
  the broken instrument, the verdict dial's resolution failure with
  the raw i/o timeout text, the non-verdict failure, and the refused
  verdict, each with the printed lines asserted beside the exit),
  the layer's Verify cases restated for the exit code (the verdict
  dial connecting, the verdict dial's target never resolved, the
  control dial not connecting, the pod finished without its dial's
  result, the pod crashed before reporting), the install-path cases
  (the open boundary failing the install through the message the
  termination carries, the FallbackToLogsOnError shape, the
  unrelated workload pod never deleted, the never-finishing probe
  pod), the wait's foreign-pod-holder case, and the fake apiserver's
  kubelet answer shape (exit code, message, and the no-result flag,
  with the generated-name creates kept aside for the pod-shape
  assertions because the cleanup's delete removes the pod from the
  store). The exporter image's content hash rolled
  with `main.go` (HEAD `sha256-9d1294b6…`, this round
  `sha256-effae2af…`, the hash being the build context's). No new
  pinned input — the probe remains repo-authored content. Verified:
  hermetic suite fresh (`-count=1`) 38 packages ok, `go vet` clean,
  golangci-lint 0 issues on the changed packages, race ok on the
  changed packages (monitoring, monitoring-exporter), `make
  check-pins` exit 0 with the unchanged 22-entry report (8 current,
  5 drifted, 0 unknown, 9 excluded). Mutations, each proven to bite
  alone via `go test -overlay` with the tree untouched, each
  failing at exactly its own subtests: the regenerated
  `boundary-apply-removed` (the boundary's apply call gone, failing
  the converged install's applied-set and order assertions and the
  stops-on-failure test), the regenerated `boundary-verdict-removed`
  (the exit-code refusal removed, failing the connecting,
  never-resolved, control-dial, and crashed-pod cases through Verify
  and the open-boundary case through the install path, the
  no-termination-result case still passing under it because the
  wait refuses that shape), and the regenerated
  `monitoring-config-refusal` (a full copy of the changed
  monitoring.go, failing the retained-Subscription-config case).
  Live on Docker Desktop 28.1.1, the daemon idle with 0 containers
  and 0 clusters checked before, between, and after:
  `TestCreateWithMonitoringLayer` PASS 278.9 s — the create building
  and loading the rolled exporter image (the new hash in the log),
  the boundary applied in its own apply ahead of the proof objects
  (the log order visible), the layer's one-pod probe holding on the
  real cluster through the exit-code verdict, the test's own
  dialers refused over both the governing Service and the pod IP
  with their control dials connecting, and the inline negative cases
  with their restores including the boundary-deleted FAIL and
  restore PASS — and `TestCreateDefaultCountFullProfileAndVerify`
  PASS 341.8 s with all eight layers on both clusters and the full
  verify asserting every CheckResult Pass, the boundary shape
  findings and live probe included on each, no leftover clusters or
  containers after. Scope held: the exporter's dial mode and its
  tests, the monitoring layer's boundary probe, Verify's doc
  comment, the layer's test files, the §13 design paragraph this
  round restated, and this record — no pin values, no committed CSV
  bytes, no examples (stackrox `env.openshift=false` intact), no
  `.github/`, no pushes, no tags; the `.mutations/` overlays plus
  the locally built `assets/route-shim/route-shim` binary stay
  uncommitted scratch.

### The pins inventory, docs, and budget round (the ocpmode item's increment 5)

- Six new check-pins inventory entries, every pin value read from
  the enforcing code. Three wired: the monitoring crane (the
  go-containerregistry listing walk over the layer's own copy,
  `checkCraneAgainst`), the monitoring catalog server image (the
  quay.io same-tag rule, the same read the Strimzi opm entry runs —
  the two layers pin the same operator-registry release today and
  carry independent constants), and the monitoring Prometheus
  operand image (the same rule over the reference composed from the
  digest pin and the tag the pin records for the check; the signal
  is same-tag digest change only, because the operand version
  follows the operator's compatibility matrix at the pinned bundle —
  a newer Prometheus release is the bundle bump's signal, not this
  entry's). Three excluded: the monitoring bundle and CSV image
  digests (the Strimzi shape — the bundle digest is the
  operatorhub.io catalog's beta channel head, digest-only, a
  multi-gigabyte read the weekly check does not make, and the CSV
  image digests ride it as one unit, bound to the committed
  manifests at assembly time in both directions and re-derived by
  `make pin-monitoring-catalog`, which re-resolves every floating
  tag and refuses one that moved under its pin) and the route-shim
  and monitoring builder images. The builder exclusions are
  per-pin, the recorded decision on the round's one open shape
  question: each pin is its own layer's constant, deliberately
  independent (same value today, bumpable alone), and the
  inventory's rule maps every pinned input to its enforcing file —
  one shared entry would blur which bump procedure each of the
  three carries. The report now reads 22 entries, 13 wired checks;
  live (2026-12-02) it classifies 8 current, 5 drifted, 0 unknown,
  9 excluded, exit 0 — the fifth drift is the monitoring crane
  entry's copy of the crane newer-release advisory the CO proof's
  and Strimzi's crane entries already carry (the pin is a set, not
  a race; the GO-2026-6865 reassessment is named in the bump line).
- The README fidelity lines, root and Strimzi only. The root
  Known-limitations entry now states the reachability truth: the
  Route API is served and a Route carries real reachability (a shim
  controller programs a NodePort Service behind each admitted
  Route, selecting the Route's backend, reachable on the cluster
  node's address) but it is not openshift/router — no router-side
  TLS termination (`edge` refused, `reencrypt` admitted with
  passthrough semantics so the client sees the backend's own
  certificate), the published host a name no DNS resolves, and
  nothing standing between Route creation and exposure the way the
  router's admission and cluster network policy do. The Strimzi
  README's two sections carry the same truth plus the example's own
  scope: the shim's default watched namespace is the consumer-
  neutral `default`, not the example's `strimzi`, and the example
  does not broaden it; the cross-cluster listener stays `nodeport`
  because the replication proof needs dialable advertised
  addresses. The root's
  `env.openshift: false` line about the StackRox example stays —
  the pin is unchanged, the recorded follow-up decision.
- docs/maintenance.md gained the monitoring-catalog bump procedure
  (the bundle, CSV version, ImagePins, and operand move together;
  `CatalogServerImage` reties only when the OLM release moves;
  `CraneVersion` bumps alone expecting byte-identical output) and
  the three-builder entry (the scc-admission, route-shim, and
  monitoring Docker Hub builder pins move with go.mod's Go version;
  the route-shim and monitoring tags derive from the build context,
  so a bump rolls the built image).
- §5.2 re-measured with all eight layers (2026-12-02, Docker
  Desktop 28.1.1, the daemon idle before each run): create 279 s
  cold and 273 s warm for the default 2-cluster full-profile run —
  cold and warm converged, because the dominant cost now sits
  inside the ephemeral node containers (every fresh node pulls the
  OLM, prometheus operator, reloader, and Prometheus images into
  its own containerd); three full clusters 239 s; a minimal pair
  52 s; a no-op re-run 20 s; verify 27 s; delete ~1 s; the cold
  integration suite 26.5 min (all 16 top-level tests PASS,
  1591 s). Idle: ~1.8–2.0 GiB RAM and 8–20 % of one CPU per node
  container (the monitoring stack roughly doubled the six-layer-era
  ~1 GiB), ~1.8 GB in-node containerd per node, the three local
  layer images ~43 MB. §5.1's suite duration updated to match.
- The OLM release-manifest fetch's bounded retry, folded into this
  increment (the increment text already carried it; one gated
  unit): `fetchManifestWithRetry` follows the route-shim fetch
  mode's pattern — one window bounds the whole sequence, attempts
  spaced, deadline-aware (the window's deadline is the attempt's
  context, so a final attempt started just before the deadline
  cannot spend a request timeout beyond it) — widened by one
  recorded difference: the fetch mode retries dial failures only,
  because there an HTTP answer is a verdict, while the observed
  create failures were delivered statuses (the GitHub CDN
  `618 jwt:expired`, §10's Strimzi-gate observation and one more
  within the week, each failing a run ~28 s in with the half-built
  cluster deleted), so a dial-only rule would not cover them. The
  retry set: dial failures, 408, 429, the 5xx class, and 618 (the
  observed nonstandard status, outside both classes). Retrying a
  delivered GET is safe because the GET is idempotent and every
  200 answer is verified against the reviewed digest before
  anything is applied. `kube.FetchManifest` now returns a typed
  `StatusError` carrying the code, so the classification reads the
  structure, not the message; the error text is unchanged.
- One house convention surfaced by the round and is now the
  overlays' rule: mutation overlays never live in the tree as
  `.go` files — the compliance proof's import-boundary test walks
  every `.go` file in the repository, and an overlay that copies a
  file importing the proof fails the suite from scratch space. The
  overlays carry a `.mutation` suffix and the runner copies each
  to a real `.go` file in its throwaway overlay directory.
- Verified (2026-12-02): the hermetic suite fresh (`-count=1`)
  passes, 38 packages, golangci-lint reports 0 issues, `go vet` is
  clean plain and with the integration tag, the changed packages
  (olm, kube, check-pins) pass under `-race`, and `make check-pins`
  exits 0 with the live report above. Eight mutations, each proven
  to bite alone via `go test -overlay` (the working tree
  untouched): in check-pins, the Prometheus composition without the
  tag fails the compose test; the tagless-image guard removed fails
  the refusal test's message; the monitoring opm entry's wired
  check dropped fails the wired-list and run-level report tests;
  the bundle exclusion reason weakened fails the exclusion-shape
  test. In the olm layer, the retry compiled out fails the
  transient-recovery and bounded-window tests; 618 dropped from the
  retry set fails them plus the classification case; the dial rule
  dropped fails the dial classification case; the window unbound
  (the sequence's context never times out) hangs the bounded-window
  test to its timeout — the window is the only thing that
  terminates a never-clearing transient. Live on Docker Desktop
  28.1.1 (the daemon idle, 0 containers, checked before and after
  each run): the full integration suite once over the whole tree —
  all 16 top-level tests PASS, 1591 s, no leftover clusters or
  containers — and after the OLM retry landed, `TestCreateWithOLMLayer`
  PASS (39.6 s, the release fetch through the retry path against
  real GitHub) and `TestCreateDefaultCountFullProfileAndVerify`
  PASS (266.5 s) with all eight layers on both clusters, no
  leftovers after. The stackrox example's `env.openshift: false`
  pin verified intact (examples/stackrox/helm.go). Scope held: the
  check-pins tool and its tests, the olm fetch path and its tests,
  the kube StatusError, the two READMEs' fidelity lines,
  docs/maintenance.md, §5.1, §5.2, the §7 checkboxes, and this
  record — no workflow config, no `.github/`, no example code
  changes, no new layers.

## 14. Service-serving-cert layer — design record

The §7 roadmap item as built. The problem it solves: a consumer
that *deploys* in OpenShift mode needs platform service-serving
certificates — the StackRox charts' `env.openshift: true` mounts
`*-ocp-tls`/`monitoring-tls` secrets that only the platform's
service-ca creates from
`service.beta.openshift.io/serving-cert-secret-name` Service
annotations, and their ServiceMonitors assume the
`serving-certs-ca-bundle` ConfigMap CA-bundle injection (proven
live, 2026-12-03: the missing signer was the sole mode-specific
blocker). The stance, settled with the user 2026-12-03: reuse the
real operand, not a reimplementation. A minimal signer of our own
is the documented fallback only if the real operator refuses to run
CVO-less; §14's increment-1 record is where that verdict lands.

Standing decisions, made up front:

- **The pins and their limit** — the operator is
  `github.com/openshift/service-ca-operator` (renamed from
  cluster-service-ca-operator) at a full 40-hex commit on the
  release-5.2 branch, and the image is
  `quay.io/openshift/origin-service-ca-operator@sha256:…` (the 5.2
  tag's linux/amd64 platform-manifest digest, re-probed at pin time;
  see the architecture bullet for why the platform manifest and not
  the list). The two pins are NOT cryptographically bound to each
  other: origin CI tags are not commit-mapped. What binds them here
  is the image's own build metadata — its vcs-ref labels name
  `65de774e…`, the same commit the manifests are pinned at — a
  pairing the pre-5.2 "same-era tag" convention could not make (the
  4.22-era pins the record started with were paired by era alone;
  the 2026-12-04 security round moved both pins to the image's own
  commit, see its record below). The upstream operator
  manifests float TWO image references — the Deployment's
  `spec…image` and the `CONTROLLER_IMAGE` env the operand Deployment
  inherits (the operand is the same image, `service-ca-operator
  controller`) — and the render digest-pins both (§3.2
  never-trust-a-tag).
- **The image's architecture, corrected from the roadmap** — the
  roadmap called the image multi-arch; it is not. Every
  quay.io/openshift/origin-service-ca-operator tag probed
  (4.19–4.22, 4.22.0, 5.0–5.2, latest, 2026-12-03/04) is a Docker
  manifest list carrying linux/amd64 only. That fact cuts deeper
  than run speed: containerd refuses to PULL a manifest-list digest
  whose platforms do not include the node's — "no match for platform
  in manifest: not found", observed live on the arm64 kind node
  (2026-12-04), 15 minutes of ImagePullBackOff — so the render pins
  the linux/amd64 PLATFORM MANIFEST digest inside the pinned tag's
  list (the list digest stays recorded beside it for provenance). A
  single-manifest digest pulls on any node: native on amd64 (CI),
  under binfmt emulation on arm64 (Docker Desktop ships the qemu
  interpreters; the proof showed both pods Ready on Apple Silicon,
  below).
- **The render set** — the operator's own `manifests/` files the
  layer applies, verbatim from the pinned commit except the two
  digest-pinned image refs: the two namespaces (operator and
  operand), each namespace's NetworkPolicy pair, the cluster-admin
  ClusterRoleBinding, the operator ServiceAccount, the metrics
  Service, the operator-config ConfigMap, the operator Deployment,
  the ServiceCA `cluster` CR, and the ClusterOperator `service-ca`.
  Excluded, with reasons: `image-references` (the ImageStream is
  OpenShift's image-resolution machinery, replaced by our digest
  pinning), `05_deploy-ibm-cloud-managed.yaml` (a different
  platform's Deployment variant), `02_crd.yaml` (the servicecas CRD
  the 5.2 line added to the operator's own manifest set — the
  openshift-api-crds layer's CRDSources table owns that CRD, and one
  object has one owner; at the 2026-12-04 repin the two copies were
  verified byte-identical, so the split carries no schema drift
  today), and the three `0000_90_*`
  monitoring manifests (cluster-monitoring scraping plumbing —
  PrometheusRole/RoleBinding in openshift-monitoring and a
  ServiceMonitor — which serve metrics collection, not the signing
  contract this item is about).
- **The NetworkPolicies, included deliberately** — upstream ships a
  default-deny-all plus an allow policy per namespace, and kindnet
  enforces NetworkPolicy here (first-hand, §13's record). The allow
  policies' egress rules include an unrestricted rule (`- {}`, the
  "Kubernetes API server; no port restriction" entry), so the
  operand's and operator's needs — apiserver egress, DNS on kind's
  CoreDNS, no required ingress beyond metrics — survive enforcement.
  Excluding them would drift from what a real cluster runs for no
  gain; including them is what the probe proves live.
- **The servicecas CRD, in-probe for increment 1** — the operator's
  pre-required ServiceCA CR is `operator.openshift.io/v1` and needs
  the `servicecas.operator.openshift.io` CRD, which the pinned
  openshift/api module carries
  (`operator/v1/zz_generated.crd-manifests/0000_50_service-ca_02_servicecas.crd.yaml`)
  but the openshift-api-crds layer's 19-CRD table does not include.
  The probe applies the CRD itself — committed bytes, digest-pinned
  against the same openshift/api commit the repo already pins —
  because increment 1 changes no layer. Increment 2 (the layer)
  moves it into CRDSources per the Route-CRD precedent, updating
  every "19 CRDs" reference.
- **The CVO-less preconditions, read from the operator's source at
  the pinned commit** — beyond its own manifests the operator
  requires: the `servicecas` CRD (above); a ClusterVersion `version`
  whose status carries a desired version, and a FeatureGate
  `cluster` whose status carries a featureGates entry for that
  version — the library-go FeatureGateAccess the operator's startup
  blocks on exits empty-handed when either object is missing
  ("timed out waiting for FeatureGate detection" after one minute,
  a hard startup failure, not a degraded condition); and the
  `openshift-config-managed` namespace, the destination the
  operator's resource-sync controller publishes the CA bundle
  ConfigMap into (`openshift-config-managed/service-ca`, copied
  from `openshift-service-ca/signing-cabundle`). The probe
  pre-creates all of these; the config-openshift layer's spec-only
  ClusterVersion gets its status written through the status
  subresource under the probe's own field manager. The ClusterOperator
  `service-ca` is pre-created per the upstream manifest although the
  operator's status controller would create it itself; the
  `openshift-config` namespace the operator watches is created too
  (its informers tolerate absence, but the namespace exists on any
  real cluster).
- **What the operator does NOT need CVO-less** — the operand is the
  same image's `controller` subcommand and needs only standard kube
  APIs (Services, Secrets, ConfigMaps, APIServices, CRDs, webhook
  configurations) plus the two volumes the operator itself creates
  (the `signing-key` Secret and the `signing-cabundle` ConfigMap in
  openshift-service-ca). The operand's ClusterVersion/FeatureGate/
  PKI informers exist only behind the ConfigurablePKI feature gate,
  which stays off. Two upstream manifest shapes, though, do not
  survive a CVO-less apply and the render rewrites them: the
  ClusterOperator carries no `spec`, which the real clusteroperators
  CRD requires (the CVO's own apply path supplies one on a real
  cluster; the render splices the same empty spec the
  platform-objects layer's ClusterOperator carries), and the
  ClusterVersion status write must satisfy the real CRD's required
  fields (desired, availableUpdates, observedGeneration,
  versionHash) once a status is written at all — discovered live,
  the first proof run failed on both. The operand Deployment the
  operator self-applies sets `runAsNonRoot` without a UID and the
  image has no USER directive, so on a real cluster the platform's
  SCC admission (the `openshift.io/required-scc: restricted-v2`
  annotation's target) must inject one — without it the kubelet
  refuses the container ("runAsNonRoot and image will run as root",
  observed live). The proof's consumer points the scc-admission
  layer's watchedNamespaces at the operand namespace when it creates
  the cluster, the same arrangement the Compliance Operator proof
  uses for its scanner pods; the operator Deployment itself carries
  an explicit runAsUser and needs nothing. The Deployment's
  `priorityClassName: system-cluster-critical` is a kube-apiserver
  built-in kind serves; the node selectors match the node-labels
  layer's `node-role.kubernetes.io/master: ""` label, and the
  Infrastructure status the config-openshift layer writes
  (controlPlaneTopology HighlyAvailable) keeps the operand on the
  master role label rather than clearing its selector.
- **The annotation contract the proof asserts** — a Service
  annotated `service.beta.openshift.io/serving-cert-secret-name`
  yields the named Secret with `tls.crt`/`tls.key` whose SANs are
  exactly `<service>.<namespace>.svc` and
  `<service>.<namespace>.svc.cluster.local` (the operand's
  `certSubjectsForService`, dnsSuffix `cluster.local`), and whose
  certificate cryptographically chains to the CA published in the
  `openshift-service-ca/signing-cabundle` ConfigMap's `ca-bundle.crt`
  key — verified as a chain, not as mere existence. A ConfigMap
  annotated `service.beta.openshift.io/inject-cabundle: "true"`
  gets the `service-ca.crt` key injected with the same bundle.
- **CA rotation stays untested** — the probe proves the initial
  signing path only. Rotation (the 13-month automated rotation, the
  intermediate CA bridge) is a fidelity gap recorded here, not
  something the probe claims.

### The CVO-less probe (increment 1)

The verdict the increment exists to produce: **the real
service-ca-operator runs CVO-less and serves the annotation
contract.** No fallback signer is needed. The probe lives in
`internal/verify/serviceca` — a deployment proof in the compliance
proof's shape (own field manager, unreachable from the create path,
enforced by an import-boundary test; one consumer, the tagged
integration test `TestServiceCACVOLessProof`). Every apply is an
idempotent server-side apply under the proof's own field manager and
the CRD is created only when absent, so the operator half re-applies
cleanly; the contract half proves in a fixture namespace it creates
itself and refuses to run where that name is already taken (the
review round replaced increment 1's delete-first reset — see the
review-round record below). The committed content: the 13
upstream source manifests verbatim (per-file SHA-256 pinned in
`SourceDigests`), the deterministic render's output committed beside
them (a test proves rendering the sources reproduces it
byte-identically), and the servicecas CRD from the same openshift/api
commit the repo already pins (digest-pinned).

The pins, as landed:

- repo `github.com/openshift/service-ca-operator`, commit
  `1c5d0ed7b268f2b091446dc0b7312f281354dd60` (release-4.22, probed
  2026-12-04);
- image
  `quay.io/openshift/origin-service-ca-operator@sha256:55908dffa0fd4194486f5c2415830e67e1d120cb265d0ebc8f971135e161c487`
  (the 4.22 tag's linux/amd64 platform manifest; the tag's manifest
  list is
  `sha256:01de9dfd326156e3a311012ee12ceb4f62ffc8986bb6e36362e727528784e8d6`,
  re-probed 2026-12-04 and carrying linux/amd64 only);
- payload version `4.22.0` — the version string the proof's
  ClusterVersion status and FeatureGate status entry share.

The render set (upstream filename order, the CVO's own): the operand
namespace and its two NetworkPolicies, the operator namespace and its
two, the cluster-admin ClusterRoleBinding, the metrics Service, the
operator-config ConfigMap, the ServiceCA CR, the operator
ServiceAccount, the operator Deployment, the ClusterOperator.
Excluded: `image-references` (replaced by digest pinning),
`05_deploy-ibm-cloud-managed.yaml` (another platform's variant), and
the three `0000_90_*` cluster-monitoring manifests (metrics-scraping
plumbing, not the signing contract). The render's two rewrites, both
refused rather than silently adapted when their anchors move: the
Deployment's exactly-two floating image refs → the platform digest,
and the ClusterOperator's spec-less status block → `spec: {}` (the
real CRD requires a spec; first live run failed on it).

The beyond-manifests requirements, each discovered by reading the
pinned source first and then confirmed live (two of them as real
first-run failures, the rest as passing behavior):

1. the `servicecas.operator.openshift.io` CRD (applied in-probe from
   the pinned openshift/api bytes — the choice for this increment;
   the layer increment moves it into CRDSources per the Route-CRD
   precedent and updates every "19 CRDs" reference);
2. ClusterVersion `version` status and FeatureGate `cluster` with a
   status entry for the same version — the library-go
   FeatureGateAccess the operator's startup blocks on returns
   empty-handed when either is missing, and the operator exits after
   one minute with "timed out waiting for FeatureGate detection";
   the FeatureGate entry registers ShortCertRotation and
   ConfigurablePKI as disabled (their Default-featureSet state, and
   the accessor's Enabled panics on unregistered names). The
   ClusterVersion status write must carry the CRD's full required
   set (desired, availableUpdates, observedGeneration, versionHash)
   — the first live run failed on the required fields;
3. the `openshift-config-managed` namespace (the resource-sync
   destination the operator publishes the CA bundle copy into,
   `openshift-config-managed/service-ca`) and `openshift-config`
   (watched; the operator tolerates its absence, but any real
   cluster has it);
4. SCC-admission UID injection over the operand namespace: the
   operand Deployment self-applied by the operator sets
   runAsNonRoot with no UID and the image runs as root, so the
   kubelet refuses the container without an injected UID — the
   proof's consumer points the scc-admission layer's
   watchedNamespaces at `openshift-service-ca` at cluster-create
   time, the compliance proof's own arrangement for its scanner
   pods.

What the probe observed live (Docker Desktop 28.1.1, aarch64 host,
kind node v1.36.4 arm64, 2026-12-04, full-profile cluster, all eight
layers including the monitoring proof): the operator Deployment
Ready ~8 s after apply — a 168 MB linux/amd64 image pulled and
started under qemu emulation — the operand Deployment the
operator self-applied from bindata Ready ~1 s later, ClusterOperator
`service-ca` reporting `Available=True Degraded=False Upgradeable=True`
(Progressing True at first read, False within a minute — the status
controller's own settle), the CA published as
`CN=openshift-service-serving-signer@1796388498` valid to
2029-02-01 (the 26-month/790-day lifetime the pinned source
computes) in `openshift-service-ca/signing-cabundle`, and both
contract halves proven within one poll interval: the annotated
Service's secret minted with tls.crt = leaf plus issuing CA (the
issuer's chain-writing, read from source and mirrored in the
contract tests), SANs exactly `proof.service-ca-proof.svc` and
`proof.service-ca-proof.svc.cluster.local`, x509 verification against
the published CA, the private key pairing with the leaf; the
annotated ConfigMap's `service-ca.crt` injected as the same
certificate set as the published bundle and verifying the minted
leaf. The whole test — cluster create, eight layers, operator,
operand, contract — 141.9 s. The integrated run log is the evidence
(`go test -tags integration -run TestServiceCACVOLessProof`).

The guards, proven to bite via working-tree mutations (three, each
restored, tree verified clean after): weakening the render's
exactly-two-refs check fails the changed-upstream-refs refusal test;
forcing the contract's cert-set comparison true fails the
foreign-chain refusal test; loosening the digest-ref pattern fails
four tests (the pin-shape, the undigested-pin refusal, the
tagged-asset refusal, and the byte-identity render). The hermetic
suite passes fresh (`-count=1`), `go vet` is clean plain and with
the integration tag, golangci-lint reports 0 issues repo-wide, and
the new package passes under `-race`. (An increment-1 note here
claimed `go test -overlay` was silently ignored by this Go install;
that was wrong — go1.27.4 darwin/arm64 honors the flag, re-proved
both by the verification pass and by the review round's mutations
below. Why the first overlay attempt appeared inert is unknown; the
working-tree mutation evidence was and remains valid.)

Fidelity limits, recorded: CA rotation (the 13-month automated
rotation, the intermediate-CA bridge, the stale-bundle client path
the issuer's chain-writing exists for) is untested; the
ClusterVersion/FeatureGate status the probe writes is synthetic
(it mirrors the CVO's shape, not its content); the operator's
metrics ServiceMonitor path is not applied; and the proof's cluster
carries the scc-admission layer watching the operand namespace,
which a default-created cluster does not — the layer increment must
decide whether that watching becomes part of the layer's default or
stays the consumer's setting.

Scope held: the probe package, its committed manifests, the tagged
integration test, this record, and the §7 checkbox — no layer,
registry, profile, example, or tooling changes, no signer code.

### The review round (increment 1)

The verification pass approved with four non-blocking record-accuracy
findings (all folded into this round: the overlay-method correction
above, the stale serviceca.go comment claiming fake-apiserver unit
tests — the struct it documented is now gone, the deferred-task
checklist now written into §7's increment 2, and the test-count
hygiene). The review requested changes: one P1 on the contract
checks, one simplicity gate. Both landed within the same scope.

**The P1: the leaf as its own CA.** The review reproduced a real hole
in both contract checks: the serving leaf itself — its real key, no
appended chain — offered as the published and injected bundle passed
both. Go's x509 verification accepts a one-certificate path when the
certificate sits in the trust pool (a pool cert is an anchor; no
signature is checked), so the leaf's presence in the bundle was
effectively self-anchoring. The fix is one helper both checks share
(`verifyServingPath`): the bundle must not carry the serving
certificate at all, the x509 path verification must succeed, and the
verified chain must end at a CA in the bundle that is distinct from
the leaf — `IsCA` and `BasicConstraintsValid`, which library-go's CA
template sets on the signer the operand mints (read at the pinned
commit, `pkg/operator/rotate.go` → `crypto.MakeSelfSignedCAConfigForSubject`
→ the CA template), so the genuine bundle pays nothing for the
requirement. The failing fixture is a committed regression test for
both halves, and the wrong-CA test now drives a leaf-only tls.crt so
its refusal must come from x509 signature verification rather than
the earlier cert-set comparison. The key-pairing check is
`tls.X509KeyPair` — the standard library pairs tls.key with tls.crt's
first certificate in every key form the operand writes — replacing
the package's own key parsing, which no requirement needed.

**The simplicity gate.** The budgets struct and the prove wrapper it
fed had no caller the package constants could not serve directly:
gone, with the stale comment about fake-apiserver unit tests. The
contract half no longer deletes-then-polls an arbitrary existing
namespace: it creates the fixed fixture namespace and fails if the
name is taken. The proof's consumer owns a disposable cluster, so an
existing `service-ca-proof` namespace is state this run did not
create — deleting it was destructive without ownership, and proving
into it could satisfy the contract waits with a stale secret. The
applies stay idempotent server-side applies under the proof's field
manager and the CRD is still created only when absent, so the
operator half re-applies cleanly; a same-cluster re-run now fails
fast at the namespace create instead of silently resetting it (the
verification pass's double-Probe re-runnability observation was made
against the old delete-first shape and is superseded). The asset
decodes once for validation and apply. The image validator enforces
the pinned wiring instead of sampling it: exactly one container, no
init containers, and both image paths — the container image and
exactly one CONTROLLER_IMAGE env — equal to the package's pin
(equality subsumes the digest shape, which a test pins on the
constant itself). The committed integration test now asserts the
full-profile Verify baseline on the created cluster before the proof
runs, so the proof is never what makes the cluster's own checks
pass.

Guard mutations under `go test -overlay` (the method this Go install
honors, per the correction above): a weakened `verifyServingPath` —
plain Verify, no distinct-CA requirement, no leaf-in-bundle refusal —
fails both leaf-as-own-CA regression tests while the wrong-CA test
still passes, proving that test's refusal comes from x509 signature
verification; deleting the validator's container-count check fails
the two-containers refusal; dropping the CONTROLLER_IMAGE count fails
the doubled-entry refusal. The hermetic suite after the round: 24
tests in the package, fresh `-count=1`; the repo suite green; `go
vet` clean plain and with the integration tag; golangci-lint 0
issues repo-wide; `-race` clean on the package.

Live re-run after the round (same host and method as increment 1,
2026-12-04, full profile, scc-admission watching the operand
namespace): the pre-probe verify baseline passes with every
registered layer's check run — the test asserts presence, not just
the absence of failures; the operator Ready ~9 s after apply, the
operand ~1 s later, ClusterOperator `Available=True
Degraded=False` (`Progressing=False` already settled at the first
read this run), the CA published as
`CN=openshift-service-serving-signer@1796392325` valid to
2029-02-01, and both contract halves verified under the strengthened
checks — the genuine signer CA satisfies the distinct-CA requirement,
as the source read said it would. 171.2 s including the cluster
create and the verify baseline; the run's cluster deleted in
cleanup, no leftover containers.

### The layer (increment 2)

The layer the probe's verdict bought: **the service-ca layer** —
`internal/layers/serviceca`, layer name `service-ca`, registered after
scc-admission and before route-shim. The probe's machinery moved into
it rather than being forked: the 13 committed source manifests, the
deterministic render and its byte-identity pin, the pins
(`OperatorCommit`, `OperatorImage`, `OperatorImageListDigest`,
`PayloadVersion`, `SourceDigests`), the CVO-less preconditions, and
the contract checks all relocated from `internal/verify/serviceca`,
and the proof package itself is gone — its subject became a layer, and
keeping both would have been two installers of one operator. With it
went the import-boundary test: a layer is shipped code by design, and
the boundary it enforced (a deployment proof must not ship in the
binary) has no subject left. The tagged integration test was rewritten
as `TestServiceCALayer`: a default full-profile create — no layer
settings, the exact path a consumer's `create --profile full` takes —
then every check passes with every registered layer's check asserted
present (`requireAllPassAndLayerChecks`, the review round's P3), and
the operator's own conditions read directly for the record.

What Apply does, all under the layer's own field manager: preflight
(config.openshift.io served, a master-labeled node, the servicecas CRD
Established — the fast refusals naming the missing platform layer),
the CVO-less preconditions (the FeatureGate/ClusterVersion status pair
and the two namespaces, exactly the probe's), the validated rendered
asset, the ClusterOperator status through the subresource, the two
rollout waits, and the ClusterOperator health wait. What Verify does:
the read-only gates (both Deployments Available with their rollout
complete and at least one available replica each, on exactly the
pinned image — a drifted reference, an incomplete rollout, or a
Deployment scaled to zero is refused, not probed; the ClusterOperator
verdict; the published CA bundle parsed and required to be an in-window
CA), the cluster-instance binding, and the live contract proof in a
fixture namespace the check creates (token-named, labeled), proves
both annotation halves in, and removes — with an age-gated leftover
sweep for runs interrupted before their cleanup (the route-shim probe
pattern, at namespace granularity: label plus token-derived reserved
name plus age gate, deletes UID-preconditioned), and a cleanup failure
an error, never a PASS.

**The scc-admission decision, settled: the watching became the
layer's default.** `scc-admission`'s default `watchedNamespaces` is
now `[scc-probe, openshift-service-ca]` — the neutral probe namespace
plus the service-ca layer's operand namespace. The plan's question was
"becomes the layer's default or stays the consumer's setting", and
"stays the consumer's setting" is not viable: the full profile must
converge with no consumer configuration, and the operand pod cannot
run without a UID injected at admission. The one alternative that
would have kept the default neutral — the layer pinning `runAsUser`
onto the operand Deployment itself under its own field manager — is
dead on arrival against this operator: read at the pinned commit, its
`ApplyDeploymentWithForce` (library-go `resourceapply`, the operand
Deployment's only writer) replaces the whole spec with the bindata
shape on every write it makes (`toWrite.Spec = *required.Spec.DeepCopy()`,
`pkg/operator/sync_common.go`), and a generation mismatch triggers
exactly that write — so a layer-owned `runAsUser` would survive one
operator sync at most and then be reverted, leaving the operand down
and the layer's own rollout wait a lie. Admission-time mutation is the
only injection the operator cannot fight (it never re-writes pods),
which is the webhook. The coupling the default accepts is one name,
documented in both layers' docs: `openshift-service-ca` is a platform
operand namespace that exists on every real cluster and is
SCC-covered there — not a consumer's namespace, the shape the
route-shim and scc-admission neutral-default rounds removed. The
override trap is real and documented the same places: an override
replaces the whole list, so a consumer setting `watchedNamespaces`
must keep `openshift-service-ca` in it wherever this layer is applied
(the compliance proof's integration test now sets the union; the
layer's operand rollout failure names the cause and the fix). The
scc-admission probe runs in the operand namespace under its
default-deny-all NetworkPolicy without trouble — the probe pod needs
no networking to reach Running.

**The review and security rounds' carried items, landed.** The P2:
the ClusterOperator wait — now the layer's health check, in both Apply
and Verify — requires Available=True *and* Degraded=False explicitly;
an absent or Unknown Degraded is a failure naming "the operator's
status controller has not written its full verdict", unit-tested at
the table level (absent, Unknown, True, and the Available variants)
and as a Verify-level regression (both cases FAIL with the probe
skipped). The security round's contract tightenings: a CA certificate
offered as the serving leaf is refused by name (not trusted because it
verifies), and SANs beyond the DNS names — IP, email, URI — are
refused rather than trusted on the one dimension the check constrains;
both carry committed regression tests. The admin-only boundary is the
package doc's and README's standing statement: the operator's
cluster-admin ClusterRoleBinding is upstream's own, the operand mounts
the cluster's signing key with cluster-wide Secret read/write, and
neither the upstream all-egress NetworkPolicies nor the SCC shim's UID
injection is tenant isolation. Persistent Verify and the mutating
install are separate by construction now: Verify's only mutation is
the transient fixture namespace, removed within the check, while the
install is the create path's Apply. The integration test's pre-delete
is gone (the P3 security note): the random prefix makes a collision
fail the create loudly instead of being deleted around.

**The carried checklist, closed.** The servicecas CRD moved into
`CRDSources` per the Route-CRD precedent (a separate commit:
`operator/v1/zz_generated.crd-manifests/0000_50_service-ca_02_servicecas.crd.yaml`,
the generated pin file's new entry `d5c09f53…` verified byte-identical
to the probe's committed copy before the move, every "19 CRDs"
current-state reference updated — layer docs, cache comments, the pin
test's count, check-pins' inventory name and fixtures, the cincinnati
and integration tests, README, this plan's standing records; historical
records keep the counts they observed). The check-pins inventory gained
the "service-ca operator (layer)" entry with a wired checker: the
pinned commit's 13 manifests re-hashed against `SourceDigests` (the
bump-without-refetch mistake), the same files at the `release-4.22`
branch head (staleness — a bump inside the cycle would pick it up),
and both quay digests under the 4.22 tag re-read through the registry
API (same-tag re-publish), each refusal path pinned by fixture tests
and the live tag's manifest list recorded as testdata. README and
docs/maintenance.md carry the pins table row, the layer table's ninth
row, the scc-admission scope row, and the bump procedure.

**The fidelity limits, revisited.** The synthetic
FeatureGate/ClusterVersion status stays, now as the layer's documented
behavior rather than the probe's trick: without a CVO nothing else
writes them, and the layer's synthetic content is the honest statement
(the desired version and payload image are the layer's own pins). The
three `0000_90_*` cluster-monitoring manifests stay excluded, with the
reason sharpened: they are selected by the real cluster-monitoring
stack's labels, which this substrate does not run, so applying them
would create dangling objects; the StackRox charts' ServiceMonitor TLS
scrape path therefore splits exactly as the plan's scope note demanded
— the CA-bundle injection its `caFile` assumes is what this layer
proves live (the inject-cabundle contract half), while the scrape
itself, which assumes the platform's cluster-monitoring client certs
this substrate does not mint, is recorded as unproven for increment
3's example run to confirm against. CA rotation stays untested (the
initial signing path is what the check proves).

Live evidence (Docker Desktop 28.1.1, aarch64 host, kind node v1.36.4
arm64, 2026-12-04, default full profile, no layer settings):
`TestServiceCALayer` PASS in 209.0 s — all nine layers applied (the
service-ca layer between scc-admission and route-shim), the operator
Ready ~8 s after apply, the operand ~1 s later, the ClusterOperator
reporting `Available=True Degraded=False` (`Progressing=True` at the
first read, `False` when the test read it for the record), every layer
check PASS with `layer:service-ca` asserted present — the read-only
gates plus the live contract proof in the removed fixture namespace —
and the CRD cache staging 20 entries. The compliance proof's
integration test, whose watchedNamespaces override now carries the
union, re-ran PASS in 229.8 s on the same default full profile with
the service-ca layer in it (ocp4-cis: 28 PASS, 8 FAIL results). Both
runs' clusters deleted in cleanup. Hermetic suite green
(`make test`), golangci-lint 0 issues repo-wide, `go vet` clean plain
and with the integration tag, the new package clean under `-race`.

Scope held: the layer package and its moved machinery, the
scc-admission default and its tests, the compliance test's override,
the rewritten integration test, the check-pins entry and checker, the
CRD-table move, README/maintenance/this record, and the §7 checkbox —
no example, profile, or consumer-action changes (increment 3 flips the
example's pin).

**The verify round's test-expectation fixes.** The increment's own
work verified clean; the tagged suite was red exactly where the
increment's report had flagged un-run risk — the full-profile tests
still pinned the eight-layer count and the singular `scc-probe`
default. All four regressions were test code; the layer and every
product path needed nothing. The multicluster records no longer pin a
count: both assertions compare the record's layers with the builtin
registry's names resolved through the same profile path create uses,
so a missing or extra layer is named, not miscounted — the
deliberate-extension pin stays where it already was, builtin_test.go's
registration-order test. The scc-admission test pins the two-name
default (`scc-probe` plus `openshift-service-ca`) beside the other
names it reads independently of the layer, and the drifted-scope
failure expects the default list the layer actually names. Live
(Docker Desktop 28.1.1, aarch64 host, 2026-12-04):
TestCreateDefaultCountFullProfileAndVerify PASS 197.4 s — the
default-count (one) full-profile cluster, nine layers — and
TestCreateWithSCCAdmissionLayer PASS 60.6 s;
TestCreateCountThreeConcurrent was not re-run, its layers assertion
being the same helper as the confirmed one, per the verify round's
instruction. Hermetic suite green (`make test`), `go vet` clean plain
and with the integration tag, golangci-lint 0 issues.

### The security round (increment 2, the repin onto the TLS-fixed
### image)

The security review blocked increment 2 on one P1: the deployed
image digest (`sha256:55908dff…`, built 2026-06-29) contains Go
1.25.9, an affected release of GO-2026-6090 / CVE-2026-56862 — a
malicious TLS client keeps sending post-handshake KeyUpdate messages
to force indefinite key-derivation work (server CPU exhaustion;
fixed in go1.25.13 and go1.26.6) — and the operator's metrics
listener is exactly such a server, reached by the reviewer without
credentials: a pod in the default namespace negotiated TLS 1.3 with
both service-ca pod IPs on 8443 and the operator metrics Service on
443, the any-source TCP/8443 ingress rules in both upstream
NetworkPolicies being the open door.

**The remedy, per the security round's own preference order: a
digest-pinned real service-ca image verified to contain the fix.**
The search, live 2026-12-04: the 4.22.22 OCP payload's ART component
(`ocp-v4.0-art-dev@sha256:54047c5b…`, commit `4ece8310…`) is not
anonymously pullable — quay answers UNAUTHORIZED, re-verified this
round with crane and skopeo — so it cannot be the pin of a hermetic
build. The origin 4.22 tag was re-published 2026-12-04 with its
digest unchanged (the same June 29 build; the same-tag digest check
would have flagged a change, there was none), so the 4.22 line has
no fixed public image. The 5.2 tag does: re-published 2026-12-03
from commit `65de774e…` (the head of release-5.2, release-5.1, and
main at probe time), built `2026-12-03T21:11:43Z` on the "OpenShift
Base RHEL10" base (CentOS Stream 10, build-date 20261130, buildah
1.39.7, origin CI build `ci-op-twj87yyg/service-ca-operator-amd64`),
carrying `go1.26.10 (Red Hat 1.26.10-1.el9_8,
X:strictfipsruntime)` — past the go1.26.6 fix. The repin moved BOTH
pins to that commit: the manifests to `65de774e` (release-5.2) and
the image to the 5.2 tag's linux/amd64 platform manifest
(`sha256:9606cda7…`; the tag's list `sha256:1bcd58b3…` recorded for
provenance, the check-pins fixture re-recorded from the registry and
asserted to hash to it), `PayloadVersion` to `5.2.0`. The pairing
the record carried as its provenance limit — "the 4.22-era
convention", tag-era but not commit-mapped — tightened with it: the
image's own build labels name vcs-ref `65de774e…`, the same commit
the manifests are pinned at. Still not a cryptographic binding; the
staleness check now tracks the release-5.2 branch.

**The scan of the actual executable, recorded as the supply-chain
P2 demands on every repin** (the standing procedure is now in
docs/maintenance.md): the binary reports
`mod github.com/openshift/service-ca-operator
v0.0.0-20261126130223-65de774e51f5+dirty`, `go1.26.10`, x/net
`v0.63.0`, k8s.io/apiserver `v0.37.2`. Binary-mode govulncheck:
GO-2026-6090 clean; CVE-2026-33814 (the x/net http2 transport
infinite loop on a zero SETTINGS_MAX_FRAME_SIZE, fixed in x/net
v0.53.0) clean at v0.63.0 — the June image carried v0.47.0 without
it, the security round's supply-chain note, an HTTP/2 *client* issue
for which no untrusted peer on the stock configuration was
established. Four findings remain, each recorded with its
reachability reasoning rather than waived: GO-2026-6859
(CVE-2026-97054, an HTTP/1 server crash racing MaxBytesReader's
"Connection: close" against a handler header write) needs a handler
that limits request bodies with MaxBytesReader/MaxBytesHandler and
reads the body concurrently with writing the response header — the
operator's 8443 server serves metrics and healthz through
k8s.io/component-base and uses neither; GO-2026-6975
(CVE-2026-128086, memory allocation amplification in otel's W3C
baggage parsing — `baggage.Parse`/`propagation.Baggage.Extract`) is
reachable only through a baggage propagator extracting headers on
served requests, and no such propagator is wired — the operator's
own code (the 46 Go files outside vendor/ and test/ at the pinned
commit, each checked) references no
otel at all; GO-2026-6974 (CVE-2026-128085, the otel trace SDK's
AttributeValueLengthLimit bypass via U+FFFD runes — the
`autoTracer.Start` and autoSpan attribute paths) is reachable only
through code recording attributes on spans under an otel
TracerProvider, and the operator wires no TracerProvider and creates
no spans — otel reaches the binary only through vendored
k8s.io/component-base; GO-2026-6505 (otlptrace
exporter config logging may leak endpoint URLs) needs an exporter
the operator does not configure. The binary-mode caveat stands
beside them: a stripped-binary scan cannot prove symbol-level
reachability the way a source scan can, which is why the reasoning
is recorded with the scan and re-done at every repin.

**What the new commit changed, read at `65de774e` before anything
landed.** Thirty-four commits sit between the old and new pins. The
manifest deltas are two lines: `03_cm.yaml` gains
`config.openshift.io/inject-tls: "true"` (the platform apiserver's
centralized-TLS injection into the operator-config ConfigMap on a
real cluster; CVO-less nobody injects, the ServiceCA CR's
observedConfig stays empty, and the operand's controller-config
keeps its defaults — `sync_common.go` sets only fields actually
observed) and `05_deploy.yaml` gains
`--terminate-on-files=/var/run/configmaps/config/operator-config.yaml`
(a restart trigger when the ConfigMap changes, inert unless it
does). The operand's bindata Deployment is unchanged where the
layer depends on it: `required-scc: restricted-v2`, `runAsNonRoot`
without a UID, the master node selector — the scc-admission default
and its tests carry over untouched. Upstream's manifest set gained
`02_crd.yaml` (the servicecas CRD, byte-identical to the
openshift-api-crds layer's copy from openshift/api `54a3998d` —
verified before the move, so the single-owner split carries no
schema drift today); it stays excluded from the render set, the
exclusion reason now recorded with the render-set decision above.
One new CVO-less precondition: the config observer the 5.2 line
added queries `TLSGroupPreferences` through library-go's
`featureGate.Enabled`, which panics on a name the FeatureGate
status entry does not register — the layer's entry now registers it
disabled alongside ShortCertRotation and ConfigurablePKI (all three
at their Default-featureSet state, read from the pinned commit's
vendored openshift/api: enable sets are DevPreview/TechPreview only,
ShortCertRotation none), pinned by a unit test whose guard mutation
(the gate dropped from the entry) fails it naming the panic
mechanic. The APIServer object the observer reads is tolerated
absent (`observe_tlssecurityprofile.go` warns and proceeds with an
empty spec), and the `apiservers.config.openshift.io` CRD is already
in the openshift-api-crds table. The ClusterOperator gained an
`EvaluationConditionsDetected=Unknown` condition (NoData) alongside
the verdict conditions — the health criterion is unchanged and the
live run reports all of them for the record.

**The cleanup P2, fixed with its regression.**
`deleteNamespaceAndWait` gave the fixture cleanup a fresh timeout
but inherited the caller's cancellation — a caller canceling after
the namespace create succeeded stranded the namespace until some
later run's age-gated sweep. The cleanup now runs under
`context.WithoutCancel(ctx)` with its own cleanupTimeout deadline:
detached from the caller's cancellation, still bounded, still
UID-preconditioned. The regression test cancels the caller exactly
between the fixture namespace's create and the next request (a hook
on the fake's Service-create path) and requires the cleanup to
still delete; under the reverted code it fails three ways — the
error names the cleanup failure, the namespace stays, the delete
never happened.

**The CVE-2026-92828 documentation** (the supply-chain P2's other
half): the deliberate upstream cluster-admin grant is now recorded
as the condition that CVE (OCPBUGS-111304, Important, assigned)
tracks — in the layer's package doc and the README layer-table row —
with the standing instruction that both service-ca namespaces stay
reserved for managed components.

The check-pins P3s taken in the same pass: the service-ca checker
compares pinned and branch bytes in the same iteration without
retaining two maps (the early unknown on any failed fetch preserved
— an incomplete comparison still never classifies), and the
`serviceCAManifestURL` comment no longer claims a validation the
plain concatenation never performed. The verify and review rounds'
doc corrections landed here: the verify-round record above now says
one full-profile cluster (the count default; the CLI action's
count-input default of 2 is a different knob), the README sample
config carries the two-name watchedNamespaces default (an override
replaces the whole list — without `openshift-service-ca` in it the
full profile cannot converge), the README platform section states
the amd64 emulation prerequisite, the README performance table
labels its pre-service-ca rows as eight-layer-era measurements, and
this file's trailing blank line is gone (`git diff --check` clean).

Live evidence (Docker Desktop 28.1.1, aarch64 host, kind node
v1.36.4 arm64, 2026-12-04, daemon checked idle — 0 containers, 0
clusters — before and after, the leftover container from a prior
node's crashed run removed as housekeeping): `TestServiceCALayer`
PASS in 195.6 s — the default full-profile create, all nine layers,
the pinned digest `9606cda7…` in the applied asset, the
preconditions applied at payloadVersion 5.2.0, the operator
Deployment Ready ~8 s after apply, the operand ~2 s later, the
ClusterOperator reporting `Available=True Degraded=False
Upgradeable=True` (`Progressing=True` at the apply-time read,
settled `False` five seconds later, the new
`EvaluationConditionsDetected=Unknown (NoData)` beside them), and
every check PASS with `layer:service-ca` present — the read-only
gates plus the live annotation-contract proof. The operator pod
restarts exactly once, ~80 s after its first start — upstream
design, not a crash: the operator bootstraps with self-signed
certs, the operand mints its serving-cert secret ~2 s in, the
kubelet projects it ~1 min later, and library-go's serving-cert
watcher exits 0 onto the platform-signed cert (the verify round
read the trigger from the pod log: "Restart triggered because of
file /var/run/secrets/serving-cert/tls.crt was created"). One-time,
self-healed, and not the `--terminate-on-files` path above — a
future `restarts=1` read is this restart, not a crash loop. A
second live proof
through the CLI path: `create --count 1` (full profile) 175.9 s,
`verify` 26.5 s with all checks passed, `delete` ~1.5 s, no
leftover containers or clusters. Hermetic suite green (`make test`,
40 packages), `go vet` clean plain and with the integration tag,
golangci-lint 0 issues repo-wide, `-race` clean on the changed
packages (serviceca, check-pins), `make check-pins` exit 0 with the
service-ca entry current (the pinned commit's 13 manifests hash to
the pin table, release-5.2 serves byte-identical manifests, the 5.2
tag resolves to both pinned digests). Guard mutations under
`go test -overlay`, each proven to bite alone at exactly its own
test: the TLSGroupPreferences registration dropped fails
TestFeatureGateStatusRegistersEveryQueriedGate; the WithoutCancel
reverted fails TestVerifyCleansUpWhenTheCallerCancelsAfterTheCreate
three ways; the OperatorImage mutated fails
TestRenderReproducesCommittedAsset (the standing render guard,
re-proven after the repin). One method note for whoever runs
mutations next: the overlay JSON needs the `{"Replace": {…}}`
envelope and absolute path keys — a flat top-level map is silently
ignored, with relative or absolute keys, which is the shape of
every inert-overlay surprise this repo has recorded.

Scope held: the layer's pins, its two changed sources and re-rendered
asset, the FeatureGate registration and its test, the cleanup
detachment and its regression, the check-pins checker's comparison
shape and re-recorded fixture, the package/README/maintenance/this
record, and the doc corrections above — no boundary NetworkPolicy
rendered (the preferred remedy made it unnecessary), no example,
profile, or consumer-action changes (increment 3 stays: the
StackRox pin flip and its live run).

**The review round on the repin, landed.** Its P1: Verify's
deployment check took an Available condition plus the pinned spec
reference as proof that the pinned image serves — mid-rollout both
hold while the old image's replica is the available one, and the
reviewer's fake-API overlay proved Verify PASSed and probed exactly
that shape (generation observed, 2 replicas, 1 updated, 1
available). `checkDeployment` now requires the completed rollout
besides the pin, reusing `kube.DeploymentRolledOut` — the same
condition Apply's rollout waits enforce — with the Available check
kept beside it. That Available check was then believed to refuse a
scale-to-zero rollout; the review round after this one disproved the
belief on the live kind node (a zero-replica Deployment reports
Available=True, `MinimumReplicasAvailable`, because zero available
satisfies zero desired) and its record below carries the
available-replica gate that closed it. The regression
(`TestVerifyFailsWhileAnOldReplicaIsStillAvailable`) seeds exactly
the reviewer's shape and requires FAIL, the probe unrun, no fixture
namespace; under the reverted code through `go test -overlay` it is
the package's only failing test. The P2s/P3s in the same pass: the
scan record above separates GO-2026-6974 (the otel trace SDK's
AttributeValueLengthLimit bypass — reachable only through span
creation under a TracerProvider) from GO-2026-6975 (the W3C
baggage-parsing amplification — reachable only through a baggage
propagator), grounded by reading the pinned commit's own Go files
outside vendor/ and test/ (46, each
checked): none references otel or component-base/tracing, so otel
reaches the binary only through vendored k8s.io/component-base; the
one-time serving-cert restart is recorded in the live-evidence
paragraph above; the README's performance section says re-measure,
not interpolate, where it pointed at eight-layer-era counts;
pins.go's provenance comment says platform-manifest digest where it
said manifest-list; and the maintenance procedure records
`OperatorBranch` on release-line crossings, with the check-pins
fixture path now derived from `OperatorImageTag` (the hardcoded
`service-ca-5.2-…` filename is gone). Live re-run of the check the
P1 gates (Docker Desktop 28.1.1, aarch64, daemon idle 0/0 before
and after): `TestServiceCALayer` PASS in 199.3 s — nine layers, the
pinned digest and commit in the applied asset, operator running ~8 s
after apply, operand ~1 s later, ClusterOperator
`Available=True Degraded=False` with `Progressing` settled False,
and the `layer:service-ca` check PASS through the verify path that
now carries the rollout gate. Hermetic suite green (`make test`, 40
packages), vet clean plain and with the integration tag,
golangci-lint 0 issues, `-race` clean on serviceca and check-pins,
`make check-pins` exit 0 with the service-ca entry current.

**The scale-to-zero review round, landed.** Its P1: the rollout gate
above still PASSed a pinned operator Deployment scaled to zero. The
reviewer proved it on the repository's own pinned kind node
(Kubernetes v1.36.4): a real zero-replica Deployment reports both a
completed rollout and `Available=True` (`MinimumReplicasAvailable`),
because zero available satisfies zero desired, and fed to Verify that
status returned nil and ran the annotation probe — the Available
condition is a liar at zero, exactly the shape the round before
believed it refused. The shared rollout helper is unchanged — a
rollout to zero is valid Kubernetes and other consumers of
`kube.DeploymentRolledOut` may legitimately wait one out — but it is
not a healthy service-ca. `checkDeployment` now requires
`Status.AvailableReplicas > 0` for each Deployment after the
Available condition and the rollout gate, before the pinned-image
reference is trusted and the probe may run. The new Verify-level
regression (`TestVerifyFailsWhenTheOperatorIsScaledToZero`) seeds
the reviewer's shape — operator at zero, generation observed,
`Available=True` carrying the reason a real cluster writes, operand
otherwise healthy — and requires FAIL with the probe unrun, proven
by the fake apiserver's namespace-POST count (zero). Under the
reverted code through `go test -overlay` (the scratch copy outside
the module tree, per the verify round's method note) the new test is
the package's only failing test, failing on Verify's nil return —
the reviewer's finding reproduced. The P2 in the same pass: the
old-replica regression proves "the probe never ran" the same way
now — by the POST count, not by namespaces left, which a probe that
ran and cleaned up also satisfies — and its comment states the
standing invariant rather than the review history that motivated it.
The summaries that name the gate chain (the package comment,
Verify's doc, the README's layer-table row, and the
What-Verify-does paragraph above) now say "at least one available
replica each" beside the rollout. Live re-run of the check the P1
gates (Docker Desktop, daemon idle 0/0 before and after):
`TestServiceCALayer` PASS in 198.4 s — nine layers, the pinned
digest and commit in the applied asset, operator running ~8 s after
apply, operand ~1 s later, ClusterOperator `Available=True
Degraded=False` with `Progressing` settled False, and the
`layer:service-ca` check PASS through the verify path that now
carries the zero-replica gate — the healthy cluster's
one-available-replica Deployments pass it, so the gate adds no false
positive. Hermetic suite green (`make test`, 40 packages), vet clean
plain and with the integration tag, golangci-lint 0 issues, `-race`
clean on serviceca and check-pins, `make check-pins` exit 0 with the
service-ca entry current.

### Increment 3: the example's pin flipped, and the end-to-end run

**The flip.** Both values writers in examples/stackrox/helm.go now
pin `env.openshift: true`, and `monitoring.openshift.enabled` stayed
true — the decision the increment left to "what the layer actually
proved". The mode's pod-blocking half is exactly the layer's
contract: with the flag on, the charts annotate their Services
(`central`/`central-ocp`/`sensor`/`sensor-proxy`/
`admission-control`, each
`service.beta.openshift.io/serving-cert-secret-name`) and mount the
named secrets, which nothing but a service-ca mints — the 2026-12-03
experiment's sole mode-specific blocker. The scrape half the flag
also turns on is recorded as unsupported, below, not claimed. The
pinned chart (500.0.0) carries the same machinery the live run
exercised (verified against the extracted chart's templates:
`01-central-15-ocp-service.yaml`, the `monitoring-tls`/`ocp-tls`
volume mounts, the `99-*-openshift-monitoring.yaml` ServiceMonitors
with `metrics-client-certs` TLS configs), so the flip applies to what
the example actually deploys. helm_test.go pins both flags true for
both charts (the old assertion pinned the false); both READMEs'
OpenShift-mode sections state the new mode and its limits.

**The end-to-end rerun, by the 2026-12-03 experiment's method** (a
temp copy of the user's `~/scripts/install-stackrox.sh` +
`stackrox-common.sh`, `--set env.openshift=true` and
`--set monitoring.openshift.enabled=true` on both charts,
`--latest`): on a fresh default full-profile cluster (`svcert3-1`,
all nine layers, every check PASS including `layer:service-ca`),
the chart detected OpenShift mode ("OpenShift Cluster: 4"), and:

- **Central rollout complete — the increment's bar.** `deployment
  "central" successfully rolled out` (the script's own rollout
  gate), central 1/1 Running on the multi-arch `--latest` CI images
  (main 5.1.x-783-g911218bbea, central-db 5.1.x-784), central-db
  2/2, config-controller 1/1. The script then ran to completion
  (exit 0, "Deployment complete."): the CRS revoked and regenerated
  through Central's live API over the port-forward, the sensor
  release installed, and the sensor cluster `remote` reports
  HEALTHY in Central (`/v1/clusters`, sensorHealthStatus HEALTHY) —
  the same end state the example's own run proves, in OpenShift
  mode. Central readiness and the sensor's health are workload
  facts; the TLS-scrape verdict is the separate fact below.
- **The service-ca layer minted every annotated secret the mode's
  pods mount.** All five Secrets exist as `kubernetes.io/tls`,
  created at the install minute, each `openssl verify`-clean against
  the published `openshift-service-ca/signing-cabundle` CA, each
  with exactly the operand's SAN shape (`<service>.stackrox.svc`
  and `.svc.cluster.local`), valid to 2028-12-03 (the 26-month
  service-ca lifetime): `central-monitoring-tls`,
  `central-ocp-tls` (the SNI Service the mode adds),
  `sensor-monitoring-tls`, `sensor-proxy-tls`,
  `admission-control-monitoring-tls`. This is the increment's
  causal claim made concrete: without the layer these secrets do
  not exist and the mode's pods never leave ContainerCreating.
- **The ServiceMonitor TLS scrape verdict: unsupported on this
  substrate, reported as such — nothing weakened.** The charts'
  ServiceMonitors and PrometheusRules landed in openshift-monitoring
  (`central-monitor-stackrox`, `sensor-monitor-stackrox`,
  `admission-control-monitor-stackrox`; `central-telemeter-*`,
  `sensor-telemeter-*`). Two independent facts close the scrape:
  the platform client certificates the monitors' `certFile`/
  `keyFile` assume do not exist (`secrets "metrics-client-certs"
  not found` in openshift-monitoring — nothing on this substrate
  mints them), and the monitoring layer's Prometheus instance
  refuses file-referencing TLS configurations at selection, so the
  monitors are created but never scraped — the pinned prometheus
  operator's own log line, verbatim: `skipping servicemonitor … "it
  accesses file system via tls config which Prometheus
  specification prohibits"` for all three chart monitors. Central's
  client-certificate authentication on its metrics endpoint (the
  `SeedMetricsAuthProvider` path that trusts the
  extension-apiserver-authentication client CA) is therefore
  unproven here, exactly as the review and security rounds directed:
  Central rollout and the authenticated scrape are recorded as two
  separate facts, and the scrape is not forced to a pass. The
  serving half the service-ca layer owns — the minted certificates,
  and the CA-bundle injection the `caFile` assumes — is what that
  layer's check proves live on every full-profile cluster.

**The script-side deviations the rerun needed, each a chart or
script property, not a substrate gap** (the same framing the
increment gave the stale image tag and the ~20.5 Gi requests —
the rerun applied the example's shrunk requests so the install
fits the 7.65 Gi daemon):

1. central-db's tag: `fetch_latest_tag`'s `limit=5` window over
   quay.io/stackrox-io/central-db currently holds only 4.11.x/5.0.x
   release-branch and arch-specific tags, so `DBS_TAG` resolved
   empty and central-db's image was `quay.io/stackrox-io/central-db:`
   (InvalidImageName). The temp copy widens that one fetch to
   `limit=100`; the first run's failure (central waiting on a DB
   that could never pull) is the script's, not the substrate's.
2. Expired certificates: the user's `generated-values.yaml` carries
   seven service certificates generated 2025-06-26 with one-year
   lifetimes — all expired 2026-06-26 (central's DB connection
   failed TLS verification against the DB's expired cert; the CA,
   valid to 2030, is fine). The temp values copy drops the seven
   blocks so the fresh install regenerates them, and the central
   release's re-runs set `central.{,db.}serviceTLS.generate=true`
   (the chart expects install-generated certs re-supplied on
   upgrade — that file is what it is for).
3. Env duplication on the current chart: the script's
   `customize.collector.envVars.ROX_METRICS_PORT` and
   `customize.sensor.envVars`/`customize.envVars.ROX_VIRTUAL_MACHINES`
   sets duplicate env entries the chart now hard-codes (the
   compliance container's `ROX_METRICS_PORT`, the sensor
   container's `ROX_VIRTUAL_MACHINES`), and helm's server-side
   apply refuses the release. The temp copy drops the colliding
   sets and uses the chart's own `virtualMachines.enabled` knob.

**The P3s from the passed gates, taken in the same pass** (both
non-blocking): verify.go's scale-to-zero diagnostic is shortened to
name the Deployment and its zero available replicas (the
Kubernetes explanation stays in the comment above it, and the
regression test's substring assertion still bites), and the README
layer-table row now says operators must reserve both service-ca
namespaces for admins and managed components because the manifests
grant the operator cluster-admin and enforce no admin-only
boundary.

Verified: the hermetic suite green (`make test`, 40 packages), `go
vet` clean plain and with the integration tag, golangci-lint 0
issues repo-wide, `-race` clean on the changed packages (stackrox
example, serviceca), and the example's values tests assert both
pins true for both charts. Live (Docker Desktop 28.1.1, aarch64,
daemon idle 0/0 before the run): the create ~2.5 min, all nine
layers, `verify` all checks PASS before and after the StackRox
install (the substrate's own checks green with the OpenShift-mode
workload on top), the script's full run as recorded above, the
cluster deleted in cleanup. Scope held: the example's two values
writers and their tests, the two READMEs' mode sections, the two
P3 wordings, this record, and the §7 checkboxes — no layer,
profile, pin, or workflow changes.

**The 2026-12-08 emergency repin.** Upstream re-published the 5.2
tag and garbage-collected the 2026-12-04 digest: every cold-daemon
pull of `9606cda…` failed "no such manifest" — v0.3.0's full
profile was broken for any daemon without the pinned bytes (every
CI runner), first observed live by the machine-config round's
verify node, whose integration gates failed bounded at the
service-ca rollout before that round's own layer applied. The repin
followed docs/maintenance.md's procedure exactly. New pins, probed
2026-12-08: OperatorCommit `2d72dc1b…` (release-5.2 head; the new
image's vcs-ref labels it the same commit, build date 20261130),
OperatorImage the 5.2 tag's linux/amd64 platform manifest
`75533f05…`, OperatorImageListDigest the tag's list
`ba918862…` — noting for the record that the tag moved twice in
two days (yesterday's probe saw list `5…`/platform `f…`, today's
`ba9188…`/`75533f…`): the 5.2 tag is a floating origin CI
artifact, and a same-tag re-publish remains a standing hazard the
weekly check watches. The three commits between the old and new
pins (OCPBUGS-153180, OCPBUGS-61981, both serving-cert operand
bugfixes — failure-counter reset on secret-name change, stale
error-annotation clearing) touch only controller Go code, tests,
and ARCHITECTURE.md: all 13 committed source manifests are
byte-identical at the new commit (SourceDigests unchanged, no
manifest diff to review), the FeatureGate set the code queries is
unchanged (ShortCertRotation, ConfigurablePKI, TLSGroupPreferences
— the registered three), and PayloadVersion stays 5.2.0 (no
version file moved; origin CI tags carry no git-side version).
The executable re-scan, recorded per the standing supply-chain
procedure: the binary reports `mod
github.com/openshift/service-ca-operator
v0.0.0-20261207200636-2d72dc1b20a9+dirty`, go1.26.10 (Red Hat
1.26.10-1.el9_8, GO-2026-6090 still fixed), x/net v0.63.0
(CVE-2026-33814 still fixed), k8s.io/apiserver v0.37.2. Binary-mode
govulncheck: the same four findings as the recorded scan —
GO-2026-6859, GO-2026-6975, GO-2026-6974, GO-2026-6505 — with the
same reachability reasoning carried over, re-checked against this
diff: the operand changes add no otel wiring, no TracerProvider,
no MaxBytesReader handler, and no otlp exporter, so none of the
four gains a path. The rendered asset regenerated (the header and
both image refs), the render test's byte-identity holds, and the
check-pins testdata re-recorded from the registry (the platform
manifest's size is unchanged at 921 — only the digest moved).

**The 2026-12-10 repin — the fifth same-tag GC in one week, and
the check that caught it before the pull did.** Upstream
re-published the service-ca 5.2 tag and garbage-collected the
2026-12-08 digest: pinned platform `75533f05…` stopped resolving
the same afternoon. The daily (since 2026-12-10) pins-stale check
had flagged the drift roughly an hour before the digest died —
the replacement was probed and recorded while the old pin still
pulled, so this repin started from findings rather than from a
failed gate. First observed live by the hygiene-merge live gate:
both machine-config gates failed at their service-ca layer
(0/1 replicas at the 15-minute bound — the operator image never
pulled), and the dedicated service-ca test hit the package
deadline behind them. New pins, probed 2026-12-10: OperatorCommit
`b7704309…` (release-5.2 head; the new image's vcs-ref labels the
same commit), platform `af43e397…`, list `f51d584a…` (both the 5.2
and 5.2.0 tags serve it). The five upstream commits between the
pins are a vendored library-go PKI API rework plus its adaptations
(PKI registry names, bridge-cert SignatureAlgorithm clearing).
All thirteen render-set sources byte-identical (SourceDigests
unchanged); the feature-gate set the code queries is identical at
both commits (the registered three); PayloadVersion stays 5.2.0.
The executable re-scan, per the standing procedure: the binary
reports `mod github.com/openshift/service-ca-operator
v0.0.0-20261210072631-b7704309af8f+dirty`, go1.26.10 (Red Hat
1.26.10-1.el9_8), x/net v0.63.0, k8s.io/apiserver v0.37.2 —
byte-for-byte the same toolchain and module set as the recorded
scan. Binary-mode govulncheck: the same four findings —
GO-2026-6859, GO-2026-6975, GO-2026-6974, GO-2026-6505 — and the
own-code diff between the pins greps clean against every recorded
precondition (otel, MaxBytesReader/Handler, grpc, http/2), so the
reachability reasoning carries verbatim. The rendered asset
regenerated and the check-pins fixture re-recorded from the
registry's exact bytes (its sha256 equals the recorded list
digest).

## 15. Machine Config Operator layer — design record

The §7 roadmap item as built. The problem it solves: a consumer that
*discovers node roles* in OpenShift mode needs the
machineconfiguration.openshift.io/v1 API plus real MachineConfigPool
objects — StackRox Sensor's compliance node-role discovery (ROX-34167,
gated on the Sensor by ROX_COMPLIANCE_CUSTOM_NODE_ROLES, default off)
lists MachineConfigPools and maps pool-selector role keys
to scan roles, reading only the pool objects. The stance, settled with
the user 2026-12-06: reuse the real operator through the service-ca
round's rendered-manifests pattern, never a reimplementation or a
stub. This is the record of every increment of the item — the
CVO-less probe (1), the layer that absorbed it (2), the opt-in
worker node (3a), and the consumer proof (3b) — landed and gated.

### The CVO-less probe (increment 1)

The verdict the increment exists to produce: **the real
machine-config-operator runs CVO-less and serves the pool contract.**
The probe lives in `internal/verify/mco` — a deployment proof in the
pre-layer service-ca probe's shape (own field manager, unreachable
from the create path, enforced by an import-boundary test; one
consumer, the tagged integration test `TestMCOCVOLessProof`).

The pins, as landed (all re-probed 2026-12-06):

- repo `github.com/openshift/machine-config-operator`, commit
  `b995189b23e29ddfe6919c5bdd6972b01fd4f9e6` — the release-5.2 branch
  head, and the same commit the image's vcs-ref label names: the
  image↔manifests binding the service-ca security round established,
  not an era convention;
- image
  `quay.io/openshift/origin-machine-config-operator@sha256:fb094b35ff52822c28325ed90a4be33ae4b5f5fd55a85f3c98b3d600bffee42c`
  — the 5.2 tag's linux/amd64 platform manifest (the tag's manifest
  list is `sha256:b2b28fa4…`, amd64-only, and both the 5.2 and 5.2.0
  tags serve it). Every operand runs this one image — the 5.2 MCO
  stopped shipping separate controller/daemon/server images;
- `quay.io/brancz/kube-rbac-proxy@sha256:bb7c6fbfbb00cc2892e97fd102b8f01eb19eef09ce216385a7cf68ea7a9e7fac`
  — the metrics sidecar the operator renders into its controller and
  daemon operand pods (the server DaemonSet carries none), and into
  every rendered node MachineConfig's on-node kube-rbac-proxy-crio
  pod — which is why the rendered-config names below move with this
  pin. The security round's repin off the origin 5.2 image; the
  v0.23.1 tag's linux/amd64 platform manifest (list digest
  `sha256:c280684d…` recorded beside it; the list also carries other
  architectures, deliberately not what the pin selects);
- payload version `5.2.0` — one constant behind the Deployment's
  `--payload-version`, the images.json and os-image ConfigMaps'
  releaseVersion, and the FeatureGate status entry's version; the
  operator refuses to read either ConfigMap at a version mismatch
  with its own.

The render set: eight of the pinned commit's `install/` files (the
CVO payload manifests) verbatim in the CVO's filename order — the
cluster-reader ClusterRole, the seven namespaces (the operator's own
plus the six on-prem platform infra namespaces, inert on platform
None and kept because excluding documents inside a file is a worse
edit than keeping them), the RBAC (SA, cluster-admin binding, metrics
and host-networking roles), the five Services (the controller and
daemon Services carry serving-cert annotations the service-ca layer's
signer honors — the operand pods mount the secrets those mint), the
images.json ConfigMap, the operator Deployment, the os-image
ConfigMap, and the ClusterOperator. The render's four rewrites, each
anchored, counted, and refused when an anchor moves: the Deployment's
two floating image refs → the operator pin, and its two payload
version sites → `5.2.0`; the images.json's two running images pinned
and its nine on-prem-only images emptied; the os-image ConfigMap's
version matched and its OS image fields emptied; the ClusterOperator
status stub stripped. Excluded, with reasons: the vSphere
CredentialsRequest (the cloud-credentials machinery is absent CVO-less
and platform None needs no cloud credentials), `image-references`
(replaced by the digest pinning, the service-ca precedent), the four
`0000_90_*` monitoring manifests (metrics-scraping plumbing, not the
pool contract), and the `0000_90` deletion manifest (upgrade-migration
deletions; a fresh install has none of the old objects).

The CRD set the probe applies itself (increment 1 changes no layer;
increment 2 moves it into the openshift-api-crds CRDSources table per
the servicecas precedent): thirteen CRDs from the repo's pinned
openshift/api module — machineconfigpools, machineconfigs,
controllerconfigs, kubeletconfigs, containerruntimeconfigs,
machineosconfigs, machineosbuilds, pinnedimagesets, machineconfignodes,
internalreleaseimages, machineconfigurations, dnses, nodes — each
entry demanded by a live failure or a source read: the operator's
informer set, the controller operand's informer set (the node
controller blocks its whole queue without machineosbuilds — the
probe's first CRD set excluded it and every pool's machine count
stayed zero until it was added; a dedicated controller waits on
pinnedimagesets), and the operator's live MachineConfigNode list.
Deliberately absent: osimagestreams — the repo's pinned openshift/api
predates the osimagestreams v1 promotion, and every informer for it
is gated behind the OSStreams feature.

The beyond-manifests requirements, each discovered by reading the
pinned source first and then confirmed live on a full-profile kind-ocp
cluster (two of them as real first-run failures the operator itself
named):

1. the `openshift-machine-api` namespace — the operator's per-pool
   userdata Secrets land there, and its first run degraded naming
   exactly this ("namespaces \"openshift-machine-api\" not found",
   ClusterOperator reason MachineConfigPoolsFailed);
2. `openshift-config/pull-secret`, an empty dockerconfigjson Secret —
   the controller operand's template controller fails its whole
   ControllerConfig sync without it ("secrets \"pull-secret\" not
   found"), and this substrate pulls public images with no
   credentials, which is what an empty auths map states;
3. the Infrastructure status's `apiServerInternalURI` (the JSON
   spelling — the Go field is APIServerInternalURL), written live from
   the kubernetes Service's ClusterIP — every role's base
   MachineConfig template renders it through urlHost/urlPort, which
   error on an empty URL; written under the proof's manager beside
   the config-openshift layer's status, the service-ca probe's
   ClusterVersion arrangement;
4. Network/cluster carrying the cluster's real service CIDR
   (10.96.0.0/12, kind's default, never overridden by this provider)
   — the ControllerConfig assembly derives the cluster DNS IP from it
   and refuses an empty one;
5. DNS/cluster — the assembly embeds it and a nil object breaks it
   (its `setGVK` errors on nil);
6. Image/cluster — the operator reads it unconditionally for registry
   CA bundles (the kind is `Image`, the CRD's singular name — the
   probe's first run failed mapping "Images");
7. Scheduler/cluster with `mastersSchedulable: true` — the node
   controller aborts its per-node reconcile without the object
   ("cluster scheduler couldn't be found") leaving every pool's
   machine count at zero, and true is the single-node substrate's own
   truth (the node schedules every workload; false would cordon it);
8. FeatureGate/cluster with a status entry for 5.2.0 registering
   every gate the operator, controller, and daemon query at its
   Default-feature-set state (four enabled, ten disabled) — the entry
   is keyed by version, so it coexists with the service-ca layer's
   own entry for its payload version;
9. `kube-system/root-ca` and
   `openshift-config/initial-kube-apiserver-server-ca`, carrying the
   cluster's real kube CA bytes (read from kube-system/kube-root-ca.crt)
   — the operator takes exactly this path while no bootstrap-complete
   marker exists, and this substrate has none;
10. the `openshift-config` and `openshift-config-managed` namespaces
    (the latter receives the merged image-registry CA bundle the
    operator publishes; the former holds the initial serving CA).

What the operator does NOT need CVO-less — simpler than service-ca in
one respect: no ClusterVersion status write at all. The
FeatureGateAccess derives its desired version from the operator's own
`--payload-version` whenever that differs from the build marker
("0.0.1-snapshot"), so the MCO never consults the ClusterVersion; the
service-ca layer's synthetic status stands untouched. And no SCC
admission dependency: the operator Deployment sets its own runAsUser
(65534), and the controller, daemon, and server pods run as root by
upstream design (the required-scc annotations are advisory), so no
pod needs a UID injected at admission — the full profile converges
without pointing scc-admission anywhere new.

The daemon question, answered with live evidence: **deploy and
degrade.** The operator deploys the full operand set — the
machine-config-daemon and machine-config-server DaemonSets are its
own applies — and the proof records what they do rather than
excluding them. The daemon pod crash-loops at `failed to re-exec:
permission denied`: the daemon re-execs itself chrooted into the
node's root filesystem (it copies its binary to /run/bin inside the
node and execs it), and the exec is refused on kind's
Ubuntu-container nodes — the daemon never reaches the kube-apiserver
and never writes a single node annotation. (The refusal was observed
under qemu emulation on an arm64 host; the exact failure mode on
native amd64 is unrecorded.) The consequence is
upstream's own bootstrap gap, not a misconfiguration: an
annotation-less node counts as unavailable for updates
(`IsUnavailableForUpdate` — not Done, not failing), so the node
controller never targets it, and the master pool stays Updating with
machines=1, updated=0 forever. The server pod never leaves
ContainerCreating: its `machine-config-server-tls` secret is
install-time bootstrap content on real clusters, and the in-cluster
rotator that would mint it runs only where the machine API exists
("No cert rotators needed, shutting down"). Neither degradation is
refused by the proof — the Sensor contract this layer serves reads
only the pool objects, and both are recorded as fidelity limits
below.

The operator's own blocking, observed: its syncFuncs run in order and
each operand apply waits for that operand's rollout when it changes
something. The daemon rollout is a race — on a fresh cluster the
poll passes before the kubelet marks the crash-looping pod
unavailable, and on a later re-apply it fails after ten minutes (the
safety valve then keeps the ControllerConfig rendered); the server
rollout always fails (the pod never starts), degrading the sync as
MachineConfigServerFailed until the next sync's no-wait pass clears
it; and the RequiredPools poll blocks ten minutes per master node
because the master pool never completes — Progressing stays True. The
ClusterOperator was observed in three states — Available=True
Degraded=False Progressing=True (settled between syncs),
Degraded=True(MachineConfigServerFailed) Available=True (mid-wait),
and an empty conditions list (read before the status controller's
first write, observed on the fast post-review run) — and the proof
records the conditions it reads, never requiring health: the pool
contract is the bar.

What the probe observed live (Docker Desktop 28.1.1, aarch64 host,
kind node v1.36.4 arm64, full-profile cluster, all eight layers,
2026-12-06): the development run — cluster create, eight layers,
thirteen CRDs, preconditions, the 31-object asset, operator,
ControllerConfig, controller, both operand DaemonSets, both pools
rendered, the custom pool's full lifecycle, and the operator
recreating a deleted built-in pool — passed in 783.6 s (`go test
-tags integration -run TestMCOCVOLessProof`). Deleting the worker
pool was answered by the operator recreating it on its next sync
(~10 min, its RequiredPools cadence) and re-rendering it to the
same config — the strongest "managed" evidence available: the pool
is owned, not merely rendered against. A review round kept that
observation here as one-off evidence and removed the delete/recreate
step from the repeatable proof: on a fresh cluster the proof never
authors master or worker, so both pools referencing
controller-generated MachineConfigs with their source lists already
proves creation and management, the custom pool independently
exercises reconciliation, and the step cost roughly ten minutes of
operator cadence per run. The proof as it stands (recreation step
removed, fixed timeout constants) passed fresh on the same substrate
(2026-12-06): the whole test in 202.25 s with warm Docker image
caches — cluster create and the eight layers about 2 min 45 s, the
proof itself about 35 s. The managed-pool evidence: master
targeting `rendered-master-dafedc414eb1d447c684c6ca80f1eee8` from
four source MachineConfigs (00-master, 01-master-container-runtime,
01-master-kubelet, 98-master-generated-kubelet — the template
controller's own renders, every one carrying the
generated-by-controller-version annotation
`b995189b23e29ddfe6919c5bdd6972b01fd4f9e6`); worker targeting
`rendered-worker-f4beecf1f4c0ab9c32cab9b4cb06d8f1` with zero
matching nodes — the pool po's scope decision called for, zero
nodes being a complete state for a single-control-plane cluster.
The rendered-config names, source lists, and generated-by
annotation are deterministic across runs at one pin (byte-identical
on the verify round's independent fresh run; the security round's
sidecar repin below moved them, because the on-node crio metrics
proxy embeds that image); the status counts and
conditions beside them are timing-dependent snapshots — where the
node controller's sync sits when the proof reads them varies
between runs (machines=1 updating, machines=0 with
RenderDegraded=False, and machines=0 with no conditions were all
observed on master; Updated=True, RenderDegraded=False, and no
conditions on worker), which is why the proof requires the rendered
config and records the status. The custom
pool `mco-proof` (worker-inheriting, the upstream admission
policy's requirement for custom pools, selecting the proof's own
role label on the control-plane node) was rendered to
`rendered-mco-proof-f4beecf1f4c0ab9c32cab9b4cb06d8f1`, stayed at
machine count zero (the operator defers a node matching master and
a custom pool to master — its own documented single-node behavior),
and on deletion both the pool and its rendered MachineConfig were
gone (the rendered object carries the pool's owner reference, so the
apiserver removes it — the render controller's own collection policy
is a documented no-op upstream). The arbiter pool never appears
(controlPlaneTopology HighlyAvailable is not ArbiterMode), matching
upstream's own gate.

The guards, proven to bite via working-tree mutations (three, each
restaged and the tree verified clean after): weakening the digest-ref
pattern to accept tags fails the undigested-pin refusal and the
tagged-asset validation tests; dropping one gate from the FeatureGate
entry fails the gate-coverage test (library-go's accessor panics on
an unregistered name, so the registration is load-bearing); removing
the ClusterOperator status strip fails the render byte-identity test.
The hermetic suite (eleven tests: per-file source and CRD digests, the
byte-identity render, the pin shapes, the undigested-pin, anchor,
missing-and-extra-source, and tagged-ref refusals, the FeatureGate
coverage, the precondition object shapes, and the import boundary)
passes fresh (`-count=1`), `go vet` is clean plain and with the
integration tag, golangci-lint reports 0 issues repo-wide, and the
package passes under `-race`.

Fidelity limits, recorded with their reasons: the machine-config
daemon never manages a node (its re-exec into the kind node's
Ubuntu-container root is refused; node annotations and the MCD state
never exist, and the master pool stays Updating at updated=0); the
machine-config-server never serves (its TLS secret is bootstrap
content the in-cluster rotator only mints on machine-API clusters);
the rendered MachineConfigs are real operator output but nothing
applies them to nodes; the OS-image fields are empty (no public
origin coreos image exists to pin, and an empty osImageURL is the
operator's own "do not touch the OS" value — with the daemon down
nothing reads it anyway); the images.json's nine on-prem-only images
are empty (nothing on platform None renders or pulls them); the
FeatureGate entry is synthetic in content and deviates from a real
5.2 SelfManaged cluster on two of the fourteen registered gates —
OSStreams (Default-enabled upstream; disabled here because the
repo's pinned openshift/api, the CRD source, predates the
osimagestreams v1 promotion the gate's informers require, and the
OS-stream path serves no consumer of this layer) and
UnifiedClusterManagedDNSAndLB (enabled upstream through the
SelfManaged cluster profile; its only effect gates SNO CoreDNS
rendering, which platform-None and HighlyAvailable never take); the
ClusterVersion carries no history (the operator's boot-image skew
check reads 0.0.0 and reports Upgradeable=False — recorded noise);
and the controller operand's informers log 404 noise against the
kinds no layer serves (imagecontentsourcepolicies, the mirror-set
and image-policy kinds, criocredentialproviderconfigs) — noise only,
nothing blocks on them.

Scope held: the probe package, its committed sources, CRDs, and
rendered asset, the tagged integration test, this record, and the §7
checkbox — no layer, registry, profile, example, or tooling changes.
The checklist's carried items land in increment 2: the CRDs into
CRDSources (and every "20 CRDs" reference updated), the check-pins
inventory and README/maintenance entries, the node-labels worker
extension — which increment 1's evidence shows is NOT needed: the
worker pool is fully managed at zero matching nodes, so no worker
node label is required for the pool contract — and the asset
validator's image coverage extended to the fields it advertises:
every Deployment container and the os-image ConfigMap's image
fields, in the decode pass the layer already uses for apply.

### The security round (increment 1, the repin onto the HTTP/2-fixed
### sidecar)

The security review blocked increment 1 on one P1: the pinned origin
sidecar image ships Go 1.26.10 and x/net v0.58.0, affected by the
pre-auth HTTP/2 denial-of-service set — GO-2026-6611
(CVE-2026-78669, excessive CPU from repeated initial-window changes;
Red Hat's public record rates it Important, CVSS 7.5 — the Jira
severity was not verified: the security round's connector had no DNS
and its local client no valid token, so the public record is the
cited authority), GO-2026-6617 (HPACK encoder
race crash), GO-2026-6612 (double flow-control refund), and
GO-2026-6603 (Trailer-header memory exhaustion), all fixed in x/net
v0.60.0. The proxy's own shape makes them reachable without
credentials: it terminates HTTP/2 on its metrics port (the server
explicitly configures x/net/http2) and authenticates in the HTTP
handler, after protocol processing. The exposure on this substrate,
read from the operator's own applies: the rendered controller and
daemon Services expose TCP/9001, the operator's
`allow-machine-config-controller` NetworkPolicy permits any-source
ingress on that port (an ingress rule carrying only the port, no
source restriction — read at the pinned commit's
pkg/operator/network_policy.go), and the daemon pod is hostNetwork,
putting its 9001 on the node's own network namespace where namespace
policy does not reach. The finding was reproduced independently this
round before anything changed: crane-extracted the pinned origin
binary, read `go version -m` (go1.26.10 Red Hat, x/net v0.58.0,
module `github.com/brancz/kube-rbac-proxy
v0.3.2-0.20260928140003-75554a0355eb+dirty`, ldflags gitVersion
v0.23.0 — the origin image is a downstream carry of the same
project), and binary-mode govulncheck reports the four findings plus
GO-2026-6610.

**The remedy, per the security round's own preference order: a
digest-pinned executable verified to contain the fix.** The origin
5.2 line has none to pin: the 5.2 tag was rebuilt 2026-12-03 and the
rebuild still carries the vulnerable pair (the image's own labels
name openshift/kube-rbac-proxy master `75554a03`, a September-28
carry of v0.23.0, on the CentOS Stream 10 base). The pin moves to the
same project's next patch release, upstream v0.23.1:
`quay.io/brancz/kube-rbac-proxy@sha256:bb7c6fbfbb00cc2892e97fd102b8f01eb19eef09ce216385a7cf68ea7a9e7fac`
(commit `0766d1db`, released 2026-10-23, created 2026-10-25). Its
changelog names exactly the flagged set — "Update golang.org/x/net
to v0.61.0 (fixes GO-2026-6603, GO-2026-6610, GO-2026-6611,
GO-2026-6612, GO-2026-6617)" beside "Update Go to 1.27.3". The
digest is the v0.23.1 tag's linux/amd64 platform manifest, the
OperatorImage convention: the platform manifest, not the tag's
multi-arch list, so every host pulls the exact bytes the scan read
(the list `sha256:c280684d…` also carries arm, arm64, ppc64le, and
s390x manifests; it is recorded beside the pin for provenance, and
the arm64 native manifest is deliberately not what runs — on the
arm64 dev host the sidecar executes under emulation like every other
pinned image).

**The scan of the actual executable** (the standing repin procedure,
§14's shape): the binary reports module
`github.com/brancz/kube-rbac-proxy v0.23.1`, `go1.27.3`, x/net
`v0.61.0`, k8s.io `v0.37.1`. Binary-mode govulncheck no longer
reports the four server findings or GO-2026-6610. Six findings
remain, each triaged against the v0.23.1 source (27 non-test files
outside vendor/, of which the proxy's own code is the 14 under cmd/
and pkg/):

- GO-2026-6975 (CVE-2026-128086, memory amplification in otel's W3C
  baggage parsing): `go mod why` puts otel/baggage in the module
  graph only through `k8s.io/apiserver/pkg/server/options`; the
  proxy's own code references no otel, wires no baggage propagator,
  and no Extract runs on served request headers — the path needs a
  propagator the binary never constructs.
- GO-2026-6974 (CVE-2026-128085, the otel trace SDK's
  AttributeValueLengthLimit bypass): reachable only through span
  attribute recording under a TracerProvider; none is wired — otel
  reaches the binary only through two k8s.io paths, neither of which
  the proxy exercises: the baggage and trace SDK modules through
  `k8s.io/apiserver/pkg/server/options` (and the SDK further through
  `k8s.io/component-base/tracing`), and the trace API through
  `k8s.io/component-base/metrics`.
- GO-2026-6866 and GO-2026-6860 (x/net/html raw-text namespace
  transitions; quadratic text-node coalescing): `go mod why
  golang.org/x/net/html` answers that the main module does not need
  the package — it is outside the import graph entirely, the proxy
  parses no HTML, and the stripped-binary symbol match is the only
  signal.
- GO-2026-6859 (CVE-2026-97054, net/http MaxBytesReader header race,
  fixed in go1.27.4): needs a handler that limits request bodies
  with MaxBytesReader and concurrently reads the body while writing
  the response header; the proxy's handlers reference no MaxBytes —
  the same finding and the same triage the service-ca round
  recorded.
- GO-2026-5932 (x/crypto/openpgp unmaintained): `go mod why` again —
  not in the import graph; the advisory targets a package the binary
  does not use.

The stripped-binary caveat stands beside them: a scan of a stripped
executable cannot prove symbol-level reachability the way a source
scan can, which is why the reasoning above is recorded with the scan
and re-done at every repin.

**Operand compatibility, established before the live run and then by
it.** Statically: the two binaries' `--help` outputs carry identical
flag sets (run side by side under emulation), so v0.23.1 accepts
every flag the MCO's controller and daemon renderings pass —
`--secure-listen-address`, `--config-file`, `--tls-cipher-suites`,
`--tls-min-version`, `--tls-curve-preferences`, `--upstream`,
`--tls-cert-file`, `--tls-private-key-file`, and klog's
`--logtostderr`, which v0.23.1 registers as an accepted deprecated
flag; the authorization config schema the operator's kube-rbac-proxy
ConfigMaps write (`authorization.resourceAttributes`) is unchanged;
and the v0.23.0 → v0.23.1 changelog is dependency and toolchain
updates only. The origin carry's `--help` was taken from inside its
own image (the Red Hat strict-FIPS build is glibc-linked; the brancz
build is static and musl-runnable). Dynamically: the proof now
requires the sidecar's start — `recordDaemonState` gained
`requireDaemonSidecar`, a five-minute bounded wait for the daemon
pod's kube-rbac-proxy container to become ready. The controller
Deployment's own rollout gate already requires its sidecar (a
rollout needs every container of its pods ready); no rollout gate
can cover the daemon pod, whose daemon container crash-loops on this
substrate, so the proof waits for the sidecar itself. The daemon's
own degradation stays recorded, not refused — the sidecar is the one
exception because it is the security-sensitive surface the
images.json pin renders, it is independent of the daemon's re-exec
failure, and one that never starts means the pinned image or the
rendered flags are wrong. The sidecar carries no readiness probe at
the pinned commit, so Ready means running; the wait's guard is the
live proof, like every other live-only wait in the package.

Live evidence (Docker Desktop 28.1.1, aarch64 host, kind node v1.36.4
arm64, full-profile cluster, all eight layers, 2026-12-06, daemon
idle — 0 containers — before and after, zero leftover containers
after cleanup): `TestMCOCVOLessProof` PASS in 191.99 s, the proof
body ~38 s — consistent with the two prior post-review runs (190.54 s
and 202.25 s). The sidecar wait passed with the brancz image: the
daemon pod's recorded state is `kube-rbac-proxy=ready` beside
`machine-config-daemon=waiting(CrashLoopBackOff)`, the same
lastTermination as before ("Invoking re-exec /run/bin/machine-config-daemon"
→ "failed to re-exec: permission denied", the version string naming
the pinned commit `b995189b…`); the controller sidecar is behind its
rollout gate. The pool contract unchanged: 13 CRDs served, master →
`rendered-master-8297ea4e4ee113db9848e0f1dac4a4e9`, worker →
`rendered-worker-120365ffa83cc420557b28b444e81df9`, the custom pool
`mco-proof` → `rendered-mco-proof-120365ff…` appeared, was managed,
and disappeared with its rendered MachineConfig. The rendered-config
names differ from the three prior runs (`dafedc41…`/`f4beecf1…`)
for a recorded reason: every role's base MachineConfig embeds the
sidecar image in its on-node kube-rbac-proxy-crio pod
(templates/*/01-*-kubelet/_base/files/criometricsproxy.yaml), so the
repin moves the rendered digests — deterministic per pin, the same
mechanism a real cluster's payload bump exercises, and the reason
the §15 pins list says the rendered names move with this pin. The
status snapshots this run: master machines=0 conditions=[], worker
machines=0 conditions=[RenderDegraded=False], ClusterOperator
conditions empty (the third enumerated variant above). Hermetic
suite green (eleven tests, `-count=1`, `-race`), `go vet` clean
plain and with the integration tag, golangci-lint 0 issues
repo-wide, the full unit suite 41 packages ok.

Scope held: the sidecar pin with its provenance comment, the
re-rendered asset (two lines: the header's pin and images.json's
kubeRbacProxy), the sidecar wait and its timeout constant, the
empty-conditions variant above, this record, and the §7 carried
list — no layer, registry, profile, example, or tooling changes
(the check-pins inventory and the maintenance entries stay
increment 2's carried items). The review and security rounds' P2s
are carried into the §7 checklist so planning from it alone cannot
drop them: the layer's reusable Verify creates its own probe-owned
custom pool (unique name, UID-preconditioned cleanup, never a
fixed-name object a user may own) and compares the rendered configs'
generated-by-controller-version annotation against OperatorCommit
when it claims pinned-controller provenance; the cluster-admin
binding and the daemon's privileged, writable node-root mount are
documented as the deliberate upstream grants they are, with the
standing instruction that the managed namespaces stay admin-only and
that the observed arm64 re-exec failure is a fidelity limit, not
containment; and the asset validator's single-decode extension
covers init containers beside every Deployment container and the
os-image ConfigMap's image fields.

### The layer (increment 2)

The verdict the increment exists to produce: **the machine-config
layer is the create path's own work, and the pool contract is
verified on every full-profile cluster.** The layer lives in
`internal/layers/machineconfig` (name `machine-config`), registered
after service-ca — its operand pods mount the serving-cert secrets
the service-ca signer mints — and before route-shim. The probe's
machinery moved into the layer rather than being forked — the eight
committed sources, the render and its byte-identity pin, the pins,
the CVO-less preconditions, the waits — and the proof package
(`internal/verify/mco`) is deleted: its subject became a layer, and
two installers of one operator is duplication nothing needed. With
it went the import-boundary test (a layer is shipped code by design)
and the committed CRD copies. The tagged integration test is
rewritten as `TestMachineConfigLayer`: a default full-profile create
— no layer settings, the consumer's exact path — with every layer
check asserted present, the machineconfiguration API independently
discovered served, and both pools' provenance independently read
(rendered-config name, controller-version annotation, source count).

The CRD move, landed as the round's first commit: the thirteen
prerequisites entered the openshift-api-crds layer's `CRDSources`
(20 → 33), every entry byte-identical to the proof's committed
`CRDDigests` (verified before the move). The layer's preflight reads
all thirteen Established and names the openshift-api-crds layer when
one is missing; a hermetic test pins every name of the layer's
`requiredCRDs` against `CRDSources` so the two tables cannot drift
apart silently. internalreleaseimages and machineconfignodes ship no
plain-Default variant (SelfManagedHA and SelfManagedHA-Default are
the kind cluster's), recorded in the table's comment. The layer's
error messages call the thirteen the operator's CRD prerequisites,
never "the machineconfiguration CRDs" — three belong to other groups.

The pull-secret, the security round's P2: the layer never reuses a
forced server-side apply for `openshift-config/pull-secret`.
`ensurePullSecret` is create-only — the empty `{"auths":{}}` fixture
is created when the secret is absent; an existing secret is accepted
exactly when it is that fixture (a re-run's own write); anything
else — a populated secret, a wrong type, a missing key — is refused
without quoting its data, because upstream embeds the secret's
contents verbatim in every node's MachineConfig ignition
(`templates/common/_base/files/pull-secret.yaml`): overwriting would
destroy a real credential, and adopting would smuggle unknown bytes
into that ignition. Unit-proven at all four paths, including that a
populated secret survives the refusal byte-identical. The
machine-config-server's TLS secret is never seeded to force its
rollout — recorded in the package doc as a standing decision (a
host-network bootstrap server serves ignition that can include a
bootstrap credential; its review is a separate decision).

Apply: preflight refusals (the config APIs served, the master node
label, the service-ca CA bundle published, the thirteen CRD
prerequisites Established), the preconditions, the validated decoded
asset (one decode for both the validation and the apply), the
operator and controller rollout waits, the daemon and server state
recorded (`requireDaemonSidecar` kept as the startup check on the
pinned sidecar image — Ready means running at the pinned commit, no
readiness probe exists; provenance is Verify's image comparison, and
the five-minute budget proved generous and was kept as is), and the
two pools' managed waits — which now require the rendered
MachineConfigs' `generated-by-controller-version` annotation to
equal `OperatorCommit` exactly, never merely be nonempty: the layer
claims pinned-controller provenance, so a config rendered by any
other controller is drift. The comparison is unit-pinned and
regression-tested at the Verify level.

Verify: read-only gates — the machineconfiguration API served (the
consumer's vantage on the CRD prerequisites, whose Established state
and real schema remain the openshift-api-crds layer's own check);
both Deployments Available with completed rollouts and at least one
available replica on exactly the pinned image; both operand
DaemonSets present, with the daemon pod template's kube-rbac-proxy
sidecar on exactly `KubeRbacProxyImage` — the image comparison is
the repin's provenance check, and container Ready is not — and the
controller Deployment's sidecar likewise; both pools managed with
pinned-commit provenance; and the ClusterOperator's conditions
recorded, never required (Degraded is this substrate's expected
verdict, observed in three timing-dependent shapes across runs).
Then the cluster-instance binding, then the custom-pool lifecycle
probe: a worker-inheriting pool under a token-derived name
(`mco-verify-<8-hex>`) the check creates labeled for the sweep,
drives to a rendered config, and removes with its rendered
MachineConfig — UID-preconditioned deletes throughout, the cleanup
detached from the caller's cancellation, and a leftover sweep gated
on label + token-derived name + age + UID, the service-ca layer's
namespace-sweep pattern at pool granularity. No node is labeled:
the probe pool's nodeSelector targets a probe-owned role key no node
carries, because a pool at zero matching nodes is rendered all the
same — the worker pool's shape on every cluster this layer serves
(an empty selector, by contrast, is skipped by the node controller
with a SelectingAll event — read at the pinned commit) — so Verify
mutates nothing but its own pool. The whole check is driven against
a fake apiserver through the public Verify in the unit suite (the
service-ca/monitoring pattern), with regressions for every refusal
path: a drifted operator image, a drifted sidecar in either
workload, an unmanaged pool, foreign controller provenance, a
replaced cluster, a render that never manages the probe pool, a
failing cleanup, a mid-probe cancellation, and the sweep's decision
table.

The asset validator's image coverage extended to the fields it
advertises (the carried checklist item): every Deployment container
and init container image, plus the os-image ConfigMap's three image
fields (`baseOSContainerImage`, `baseOSExtensionsContainerImage`,
`osImageURL` — each must be an exact digest ref or the honest empty
value), in the decode pass the layer already uses for apply.
Regression-tested by mutating the decoded asset: a tagged
init-container image and a non-digest os-image field are refused;
an emptied os-image field stays accepted.

**The FeatureGate collision, found live and fixed before landing.**
The first integration run failed — not on the machine-config check
but on service-ca's: its operator Deployment reported
MinimumReplicasUnavailable minutes after its own healthy Apply. The
live read found the cause: both layers write a status entry for the
version key `5.2.0` into the same FeatureGate singleton, and a
server-side apply of the `status.featureGates` list is
all-or-nothing — the last writer takes the whole list. The MCO's
14-gate entry had replaced the service-ca layer's 3-gate entry, and
the service-ca operator's feature-gate detector read it ~90 s later,
found `ShortCertRotation` unregistered, and died (exit 1, "graceful
termination failed, controllers terminated prematurely"),
crash-looping until the check caught the window. The increment-1
record's "the entry is keyed by version, so it coexists" claim held
only for different version keys — both layers pin payload version
5.2.0, so they are the same entry. The fix is the CVO's own shape: the payload-wide
union (the MCO's fourteen gates plus `ShortCertRotation`;
`ConfigurablePKI` and `TLSGroupPreferences` already overlapped), built
once in `internal/payload` — one source for the version key and the
gate table, applied by both layers under their own field managers —
with each layer's test pinning the gates its own pinned operator
queries against the one entry. Convergence proven live three ways on
one cluster: after the fix, a create re-run converged both entries to
the union, both operators recovered, an identical second re-run
restarted nothing, and `verify` passed every check including
service-ca and machine-config together. The union moves the pools'
rendered MachineConfig names (the ControllerConfig embeds the gate
set, so every role config re-renders): master →
`rendered-master-63e608dd…`, worker →
`rendered-worker-ed813759…` — deterministic per gate set, the same
mechanism a payload bump exercises, and the reason the pins list
says the rendered names move with the FeatureGate entry too. The
one-time transition restarted the MCO operator and controller once
each (exit 0, recovered within a minute) — operator-internal
behavior on a config change, not observed on the identical re-run.

The check-pins inventory gained the machine-config entry with a
wired checker: the eight committed manifests hashed against the
pinned commit (integrity) and the release-5.2 branch (staleness),
plus both image pairs re-read from the pinned tags — the operator
from quay.io/openshift and the sidecar from quay.io/brancz, the
second registry whose executable is re-scanned on every repin per
the §14 procedure. The drift messages carry the distinct re-pin
paths: the origin tag is not commit-mapped (re-probe and re-pin
together with the commit); the sidecar's tag is an upstream release
(re-pin from the release line and re-scan the executable). Both
tags' live manifest lists are recorded as testdata fixtures (their
bytes hash to the pinned list digests, asserted by the loader);
every refusal path is fixture-tested. The live report classifies
the entry current (24 entries; the one drifted entry is the CO
proof's Quay :master development feed, a pre-existing exclusion of
drift, not this round's). README carries the layer row (ten
layers), the pins row, the What-is-proven and Not-proven entries,
and the network-endpoint and emulation notes; maintenance.md
carries the bump procedure with the §14 executable re-scan, the otel
import paths named, and the FeatureGate union rule.

The trust boundary, documented before the layer registered (the
security round's P2): the rendered RBAC is upstream's own grant —
the operator's ServiceAccount is bound to cluster-admin, and the
daemon DaemonSet is privileged by design (hostPID, hostNetwork, and
a writable hostPath mount of the node's root filesystem, running as
root), because its job is to rewrite the node's OS. The managed
namespaces (the operator's own, the six on-prem infra namespaces,
openshift-config, openshift-config-managed, openshift-machine-api)
are reserved for admins on disposable clusters; the arm64 re-exec
failure is recorded as a fidelity limit, never containment.

The node-labels worker extension is not needed (the increment-1
evidence stands: the worker pool is fully managed at zero matching
nodes), and the probe's zero-node custom pool reuses exactly that
shape.

Live evidence (Docker Desktop 28.1.1, aarch64 host, kind node
v1.36.4 arm64, fresh full-profile cluster, all ten layers,
2026-12-06): `TestMachineConfigLayer` PASS in 208.40 s — the create
and ten layers, every layer check present and passing, the layer's
own Apply body ~30 s (operator rollout under emulation, the
ControllerConfig rendered, the controller rolled out, both
DaemonSets present, the daemon sidecar ready), both pools managed
(master → `rendered-master-63e608dda8b34db7fd1ce728cf9a9e22`,
worker → `rendered-worker-ed8137597de5d889c77105cb2eb273a3`, both
generated by exactly `b995189b…` from four source MachineConfigs
each), the daemon state recorded (`kube-rbac-proxy=ready` beside
`machine-config-daemon=waiting(CrashLoopBackOff)`, the last
termination the recorded re-exec refusal naming the pinned commit,
the node carrying no MCD annotations, the server pod pending in
ContainerCreating), and the custom-pool lifecycle probe run by the
same code the `verify` command runs. Hermetic suite green
(`-count=1`), `go vet` clean plain and with the integration tag,
golangci-lint 0 issues repo-wide, and the full unit suite passes.

Fidelity limits carried into the layer's record with their reasons:
the daemon never manages a node (its re-exec into the kind node's
Ubuntu-container root is refused; node annotations and the MCD
state never exist, and the master pool stays Updating at updated=0);
the machine-config-server never serves (its TLS secret is bootstrap
content the in-cluster rotator mints only where the machine API
exists, and the layer never seeds it); the rendered MachineConfigs
are real operator output that nothing applies to nodes; the OS-image
fields and the images.json's on-prem-only images are empty (nothing
on platform None renders or pulls them); the FeatureGate entry is
synthetic in content (the OSStreams and
UnifiedClusterManagedDNSAndLB deviations stand, recorded above);
and the rendered-config names move with the FeatureGate union and
the sidecar pin, deterministically.

Scope held: the CRD-table commit and the layer commit, the
check-pins entry and fixtures, the README/maintenance rows, the
service-ca layer's FeatureGate entry (the union fix — the one
cross-layer edit, forced by the collision above), and this record.
Increment 3 (the consumer contract: Sensor role discovery against
the real pools) is untouched this pass.

**The review round (increment 2's gate).** The review's two P1s,
both fixed. (1) The pull-secret's create-only discipline covered the
read path but not the race: `AlreadyExists` from the fixture create
proved only that someone won the race, not what landed — the winner
is now read back and held to the exact-fixture check (a fixture
winner is converged on and never replaced; an incompatible winner is
refused without quoting its data; both proven by unit regressions
driving the race with a first-read-NotFound reactor), and the fixture
check itself now rejects extra data keys. (2) Verify's sidecar
provenance was template-only: the named sidecars are now compared
against the pin on the live pods of both workloads that render them
(the controller Deployment's and the daemon DaemonSet's, listed by
their `k8s-app` labels), without requiring the daemon pod to become
Ready. The first live run of that check refused on every pod, and the
refusal was the check's own bug, not drift: it compared the container
status's image field, which the containerd runtime reports as the
image's ID — its config digest, a different form of the same bytes
(the pods reported `sha256:57fc683c…`, verified against the registry
to be the config digest of the pinned platform manifest). The check
then compared each live pod's own spec — the per-pod copy of the
workload template, where a pod that predates a repin carries the
previous reference until the rollout replaces it, the exact staleness
the review named. (The premise that this copy is immutable was wrong
— Kubernetes allows in-place updates of `spec.containers[*].image` —
and the next review round replaced the spec-only proof with the
running-state proof; see the second review round below.) A pinned template with a
stale live pod, a live pod whose spec declares no sidecar, and a
workload with no pods are all regression-tested refusals. The simplicity findings: the FeatureGate
status entry is built once in `internal/payload` (one source for the
version key and the gate table — the cross-layer equality test it
replaced compared gate names only and could pass with different
version keys), with both layers' `PayloadVersion` pins aliasing
`payload.Version`; and the check-pins quay image-pin comparison
(manifest-list decode plus both digest comparisons) is shared
between the service-ca and machine-config checkers, with the
component-specific re-pin paths kept. P3s: the landing note's
duplicated clause removed; the layers share one entry, not two
coexisting ones (the wrong claim in the deleted `featureGateName`
comment). Hermetic suite green after each fix; the live proof of
record is increment 2's, refreshed by this round's re-run: the
integration suite passed on a fresh full-profile cluster with every
fix in place (TestMachineConfigLayer PASS), the rendered bytes
unchanged (the union entry both layers write is byte-identical to the
one the increment-2 convergence already converged the cluster to).

**The second review round (increment 2's gate).** One P1: the live-pod proof accepted a matching pod spec without
proving the named sidecar running on a pod the workload owns — a
pinned spec is desired state, not running bytes (Kubernetes allows
in-place updates of `spec.containers[*].image`), and the `k8s-app`
label the check listed pods by is a list filter, not ownership, so an
unrelated pod carrying it could satisfy the daemon half while no
DaemonSet-owned pod existed. Fixed on both axes. (1) Ownership: the
check now lists the namespace's pods unfiltered and keeps only the
workloads' own, by controlling owner reference — Pod → DaemonSet for
the daemon, Pod → ReplicaSet → Deployment for the controller (the
ReplicaSet hop resolves the chain the Deployment's pods actually
hang from; a ReplicaSet that is gone means the pod is not the
Deployment's, and a ReplicaSet controlled by another Deployment
fails the UID comparison). A workload that owns no pods is a named
refusal. (2) Running state: each owned pod's sidecar must report a
container status that is Running — the sidecar's own state, never the
pod's readiness (the daemon container crash-loops beside a running
sidecar) — and whose `imageID` is exactly the pinned reference. The
`imageID` field is the one the substrate's containerd reports the
resolved `quay.io/…@sha256:…` reference in, confirmed live on both
operand pods before the check was written against it; the status's
`image` field beside it carries the config digest
(`sha256:57fc683c…` for the sidecar, `sha256:218f7e76…` for the
operator image), the form the first round's bug came from — the two
fields are inverted against the usual CRI shape on this runtime, and
the check's doc records the observation. A pod that reports no
container status for the sidecar — mid-creation, mid-replacement, or
an image the kubelet has not applied — is a named refusal, so the
spec-pinned-but-unstarted and spec-pinned-but-foreign-bytes states
both fail; the custom-pool probe stays withheld behind every one of
them, regression-tested per direction (missing status, not running,
foreign image ID, foreign label-matching pods on both ownership
chains, beside the kept stale-spec regression).

Live proof, both directions, on a full-profile cluster: with the
node's kubelet SIGSTOPped and the daemon pod force-deleted, the
DaemonSet controller's replacement pod (pinned spec, no container
status, `phase=Pending`) was refused by name with the probe withheld;
with the sidecar's image patched in place to the pre-repin v0.23.0
tag and the kubelet resumed to apply it (the container running
`…@sha256:a6075902…`), then the spec restored to the pin under a
frozen kubelet, the check refused on the image ID alone, naming both
references — the exact spec-pinned, foreign-bytes state the review
named. Both wedges self-healed once the kubelet resumed (the DS
controller replaces daemon pods within seconds, and the kubelet
restarts a container whose image drifted from the pod spec), and the
full CLI verify passed after each cycle. Two fidelity notes from
those probes, recorded per the verification round's observations:
daemon pods never become Ready on this substrate but the DaemonSet
controller still replaces them on template drift, so the
pinned-template-with-stale-live-pod state self-heals fast on a
healthy cluster — the check guards the wedge (a frozen controller or
kubelet) and the verification-during-rollout window, which is when
nothing else surfaces it; and the DaemonSet controller reaps
foreign selector-matching pods sub-second, so a planted foreign pod
cannot exercise the ownership filter live — the unit regressions
carry that direction, and the frozen-rollout probes are the only
faithful live reproductions. (The probes' one piece of collateral is
recorded for the substrate's file: a pod admitted while the
scc-admission webhook was unreachable — the node tainted NotReady by
the frozen kubelet, the webhook's own pod evicted with it — kept
`runAsNonRoot` without the webhook's injected `runAsUser` and wedged
in `CreateContainerConfigError` on an image that declares no user;
recreating the pod once the webhook was back healed it. Admission is
create-time only; the layer's own checks were never involved.)

**The third review round (increment 2's gate).** One P1: the
ReplicaSet hop resolved the pod's owner reference by name only —
after a same-name recreation of the ReplicaSet, a leftover pod
referencing the deleted original satisfied the controller half's
runtime gate even though the current Deployment owned no pods (the
reviewer's reproduction: Verify returned nil and created a probe
pool). The hop now treats a UID mismatch like NotFound, the same
identity discipline the DaemonSet and Deployment hops already held:
the owner reference's UID, never its name, is the identity at every
hop. Regression-extended per the review's spec: a pinned, running pod
referencing the current ReplicaSet's name under an old UID is refused
by name with the probe withheld and zero pool creations — red on the
parent commit (`Verify = <nil>`), green on the fix — beside the kept
foreign-pod, missing-status, not-running, foreign-image-ID, and
stale-spec directions; the ownership assertion now names the workload
each case refuses. The P2 landed with it: the closure table over the
two workloads is one pass over the namespace's pods now, dispatched
by the controlling owner kind (DaemonSet-owned pods checked directly,
ReplicaSet-owned pods through the chain to the Deployment, anything
else skipped without a read) — the same pods take the same reads as
the closure form, with the missing-pod refusals and both runtime
checks unchanged. Hermetic suite green (`-count=1`, 41 packages), vet
clean plain and integration-tagged, golangci-lint 0 issues, gofmt
clean. Canonical live proof re-run with the fix: `TestMachineConfigLayer`
PASS in 226.26 s on a fresh full-profile cluster — the layer's whole
Verify, the restructured live-pod check included, ran live over the
operator namespace's real pod set (the operator's ReplicaSet-owned
pod and the server DaemonSet's pods excluded by ownership), both
pools managed at the unchanged rendered names
(`rendered-master-63e608dd…`, `rendered-worker-ed813759…`) by the
pinned commit `b995189b…`. The replaced-ReplicaSet direction is
unit-proven only, like the foreign-pod direction before it: on a live
cluster the apiserver's garbage collector collects a pod whose
controlling ReplicaSet is gone, so the stale-reference state the fix
refuses exists only in the GC's collection window. Increment 3
(Sensor role discovery) remains the open checklist item.

**Increment 3a: the opt-in worker node.** The per-cluster knob, the
provider's node shape, and the two substrate mechanisms the canonical
gate needed — all landed together, gated by the canonical run below.
The public surface: `clusters.<name>.workers`, default 0 (an omitted
entry and an explicit 0 are the same shape), capped at 16 by the
same typo guard `count` has, and a create reusing an existing cluster
refuses on a Workers mismatch (`kind-ocp does not add or remove nodes
on reuse — delete and re-create`) exactly as it refuses a node-image
mismatch. The default-0 shape is byte-identical to the cluster
kind-ocp has always created: the kind config carries worker nodes
only when the count is positive, so nothing else in the cluster
config changes (regression-held by the provider's shape test). The
provider creates real kind worker-role nodes on the same pinned node
image, and worker-bearing clusters carry one kubeadm patch that the
default shape must not: `InitConfiguration.nodeRegistration.taints:
[]`. kind removes kubeadm's `node-role.kubernetes.io/control-plane`
taint itself, but only after create and only on single-node clusters
— and its removal step fails when the taint is already absent, which
is why the patch never applies at workers 0. With worker nodes the
taint would stay on the control-plane node, and OpenShift's operators
tolerate the master-keyed taint, not kind's control-plane-keyed one
(the service-ca operator among them): the substrate's control-plane
node is the schedulable master the profile schedules against — the
same truth the machine-config layer's `mastersSchedulable=true`
Scheduler object records. The node-labels layer gained its worker
half (hazard 5): every node carrying neither the control-plane nor
the master role gets `node-role.kubernetes.io/worker=""` — kind's
worker nodes join with no role label at all, and the worker
MachineConfigPool selects that label. The extension is inert on the
default shape (every node carries the control-plane role), and a
node carrying the master role without the control-plane one is
someone's deliberate configuration, never relabeled by the layer.

Three mechanisms beyond the checklist, recorded with their live
evidence:

- **The worker-node readiness gate** (create holds open until the
  requested nodes exist). kind joins worker nodes after the control
  plane answers, and the old readiness gate — every present node
  Ready — was satisfied by the control plane alone, so a
  worker-bearing create could run its layers before the worker
  registered; the one-pass node-labels layer would then miss it and
  the worker pool would never count it. The gate now requires the
  node count the create asked for (control plane plus workers), so
  the worker's registration and readiness are part of the create,
  bounded by the same `nodeReady` timeout; the single-node shape is
  unchanged (one node asked, one node required).
- **The operand-image pre-pull** (`provider.ImagePuller`, one crictl
  pull per node through the node's own containerd, implemented by the
  kind provisioner and refused when a runtime lacks it). The
  operator's daemon rollout wait passes only while every daemon pod
  is simultaneously available, and on this substrate each daemon pod
  is available only for the window between its container start and
  its re-exec crash; a node whose image pull starts its pod seconds
  after its peers' never coincides with them. The pre-pull removes
  the stagger — observed live, both pods of a two-node cluster
  started within the same second with both images already present.
- **The daemon-pod re-synchronization** (the ControllerConfig wait's
  recovery). The pre-pull aligns the pods' first start, but the
  first window is itself a race the chain can lose: the canonical
  run of 2026-12-07 lost it — both pods' containers started within
  the same second (events: Scheduled, Pulled already-present,
  Created, Started, all at :47), the operator's ten-minute
  `waitForDaemonsetRollout` still never saw
  `status.numberUnavailable` at zero, and the operands past the
  daemon sync were never applied. The operator's wait (read from the
  pinned commit) polls the DaemonSet every second and passes only at
  `numberUnavailable == 0`; the daemon pods carry no readiness probe
  (the pinned manifest has none), so a pod is Ready exactly while
  its containers run, and once CrashLoopBackOff staggers the two
  nodes' windows they never coincide again. The recovery: on a
  worker-bearing bootstrap (the single-node shape cannot fire it —
  the layer counts the create's worker nodes once and passes the flag
  down), when the ControllerConfig is still absent
  `daemonResyncGrace` (two minutes — far past a healthy chain's
  half-minute, so it never fires on one) and the daemon DaemonSet
  reports unavailable pods and its pod cohort is complete and
  settled — one active, bound pod it controls by UID on each node the
  layer's pre-bootstrap node list recorded (the list is read once at
  the layer's start, after the create's readiness gate made the node
  set final; the DaemonSet's separately reconciled
  `status.desiredNumberScheduled` is not proof of coverage), each
  showing the kubelet's own crash-loop verdict (the daemon container
  waiting in CrashLoopBackOff; a first non-zero exit is the pod's
  window ending, which the operator's own wait may still catch, so it
  is never evidence) — the wait deletes every pod the DaemonSet owns,
  each delete UID-preconditioned on the listed pod (a pod replaced
  under the same name between the list and the delete is the
  DaemonSet's own replacement, not removed), which restarts them
  together — pre-pulled, so no pull stagger — and recreates the
  coinciding window. A rollout still placing pods — a desired node
  without its pod, a pod terminating, unbound, or duplicated on one
  node — is left alone: restarting an incomplete cohort is a partial
  restart, not a re-synchronization. Measured live on
  the stuck cluster: a synchronized restart held `numberReady=2`
  with `numberUnavailable=0` for about a second and a half, the
  operator's running poll caught it, and the chain completed —
  ControllerConfig created, controller rolled out, server DaemonSet
  applied. The deletion changes no operator object: the DaemonSet
  recreates the pods, the kubelet genuinely starts them, and the
  daemon genuinely crashes again; nothing about the pools or the
  rendered configs is authored by anything but the operator. The
  wait itself is one poll through the kube package's shared bounded
  wait, so its deadline is real: every API call runs under the
  poll's deadline context, a condition reported met after the
  deadline is rejected, and the re-synchronization — a mutation
  inside the observation — cannot start once the deadline has
  passed. The wait is hermetically tested end to end (the stuck
  worker-bearing chain recovering through the deletion, the healthy
  chain never deleting, the single-node chain never re-synchronizing,
  the never-converging chain failing with the recorded refusal, a
  stalled read abandoned at the deadline with its late answer
  refused, and no delete starting past the deadline) beside the
  re-synchronization's own refusals (exactly the DaemonSet's own
  pods deleted, each with the listed pod's UID as the delete
  precondition — a same-label foreign pod, an orphan, and a
  stale-owner pod referencing a replaced DaemonSet all survive; a
  rollout still in progress untouched; a healthy rollout untouched;
  an absent DaemonSet not an error; a pod vanishing before its
  delete and a pod replaced under its name both tolerated).

One live-found bug in the monitoring layer, fixed on the way to the
canonical gate: on a worker-bearing cluster the scheduler put
Prometheus on the worker node, and the layer's proof — the query read
through the apiserver's service proxy — timed out forever
(`dial tcp 10.244.1.13:9090: i/o timeout`) while every other worker
pod answered cross-node from the control-plane node (measured live,
pod by pod) and node-local reads answered 200. The cause is the
ingress boundary's own design: the default-deny's only survivors are
the node's own root processes, and kindnet's exemption is per node —
the apiserver's proxied connection arrives at the worker as a remote
node IP, which the boundary drops. The fix pins the proof Prometheus
instance to the control-plane node (`nodeSelector
node-role.kubernetes.io/control-plane=""` — kind's own bootstrap
label, present on every kind cluster whatever layers the profile
carries, so an OLM+monitoring profile without the node-labels layer
stays valid; the master label that layer converges remains what the
substrate's own operator Deployments select), so the read path
shares the apiserver's node on every node count; the boundary is
unchanged — a workload's connection is refused from any node, local
or remote, because its source is a pod, not the node's root. Verify
now holds the pin as drift (a missing, emptied or wrong-key selector
is a named refusal — the check requires the exact key and value,
because a map read collapses a missing key into the empty value —
regression-tested beside the existing scope refusals), and the
rendered shape test asserts it independently. On the single-node
shape the pin changes nothing — Prometheus was already on the
control-plane node.

The canonical gate (fresh full-profile cluster, `workers: 1`,
2026-12-07): `TestMachineConfigLayerWithWorkerNode` PASS in 267.20 s,
re-run PASS in 248.31 s — the node shape read directly (exactly one
control-plane node carrying the master label and one worker node
carrying the worker label with neither control-plane nor master; no
control-plane NoSchedule taint on either node, the patch's effect
read live), every registered layer's check present and passing
(machine-config's Verify including the worker node's daemon pod in
the live sidecar proof), one daemon pod per node, both pools at
`status.machineCount=1` within the bounded wait (master and worker —
the MCO counts a node only toward its primary pool, so the worker
pool counting its machine is the increment's own gate), and both
pools' provenance exact: `rendered-master-63e608dd…` and
`rendered-worker-ed813759…`, each generated by exactly
`b995189b23e29ddfe6919c5bdd6972b01fd4f9e6` from four source
MachineConfigs, read from `spec.configuration` (the authoritative
link; `status.configuration` stays an empty object on this substrate
— the render controller's first pool write raced the node controller
and recovered on spec, so assertions read spec, never status). Two
readings recorded, never asserted: the MCO's own node controller
adds the worker label to the control-plane node
(`makeMasterNodeSchedulable`, the `mastersSchedulable=true` object's
effect — the pool counting is unaffected either way, master defers
over worker), and the daemon pods crash-loop exactly as on the
single-node shape (the re-exec refusal, the recorded fidelity limit).
The regression beside it: `TestMachineConfigLayer` (single-node,
default shape) PASS in 236.09 s with the unchanged rendered names —
the monitoring pin a no-op there. Hermetic suite green (`-count=1`),
`go vet` clean plain and integration-tagged, golangci-lint 0 issues,
gofmt clean. The worker-bearing cluster's create cost: one extra
kind node join (~6 s) plus the pre-pull (~30 s) inside the layer's
existing budgets. The cleanup-delete failures observed on two failed
runs (a failed create's cluster surviving the test's discarded
`Delete` error) are hygiene notes, not gates — the passing runs'
cleanups deleted their clusters, and the failing runs' leftovers
were deleted by hand; the test cleanups now log the delete error
instead of discarding it.

The review round that gated the increment hardened all of the above,
and the canonical gates were re-run on the corrected tree: the
re-synchronization now deletes only pods the daemon DaemonSet
controls by UID (each delete UID-preconditioned on the listed pod, so
a same-name replacement survives it) and only when every owned pod
shows the recorded crash loop (a slow or pending rollout is left
alone), it activates only on a worker-bearing bootstrap, and the
ControllerConfig wait it rides on is one poll through the kube
package's shared bounded wait (a stalled read abandoned at the
deadline, a late success refused, no delete past the deadline — all
hermetically tested); the create's readiness gate requires the
requested node count (a Ready control plane alone no longer opens a
worker-bearing cluster's layers); the monitoring pin keys on kind's
own `node-role.kubernetes.io/control-plane` label instead of the
node-labels layer's master label, so an OLM+monitoring profile
without node-labels is valid — the monitoring slice's integration
test now runs exactly that profile and passed — and Verify requires
the exact key and value (a wrong-key singleton selector is a named
refusal, because a map read collapses a missing key into the empty
value); the integration test's direct role assertions check label
presence rather than collapsing absent into empty, its daemon
per-node tally counts only the DaemonSet's own pods by controlling
UID, and the pool-count STOP gate's read runs under the poll's
context so its five-minute bound is real. On the corrected tree:
`TestMachineConfigLayerWithWorkerNode` PASS in 260.96 s (natural
window won again — the recovery armed and unfired, the monitoring
proof passing on the control-plane pin), `TestMachineConfigLayer`
(single-node regression) PASS in 223.53 s with the unchanged rendered
names and both worker mechanisms inert, and
`TestCreateWithMonitoringLayer` PASS in 291.75 s on the
node-labels-less profile. Hermetic suite green (`-count=1`), `go
vet` clean plain and integration-tagged, golangci-lint 0 issues,
gofmt clean.

The second review round re-hardened the recovery itself, on two
findings reproduced with scratch overlays against the passing
canonical runs (its P1s), and the canonical gates were re-run on the
corrected tree. First, the recovery could restart an incomplete
rollout: it checked every owned pod the list returned but never
required a pod on every expected node, so a staged desired=2 with
one placed crash-looping pod drew a single-pod delete — a partial
restart, not a re-synchronization. The gate now requires a complete
and settled cohort before the first delete: one active (not
terminating), bound (node-assigned), UID-owned pod per node, alone on
it, covering exactly the DaemonSet's desired count
(`status.desiredNumberScheduled`, the DaemonSet controller's own
count of the nodes a daemon pod belongs on). And a single non-zero
exit is no longer crash-loop evidence: only the kubelet's
CrashLoopBackOff mark is, because a first failure is the pod's
available window ending, which the operator's own wait may still
catch. Second, the shared poll checked the deadline only on entry to
the callback, so a pod LIST that started in budget could return a
decoded result after cancellation and the deletes followed it past
the deadline; the deadline is now re-checked before entering recovery
(an observation decoded late never authorizes it — proven by the
recovery's own reads never happening) and immediately before every
delete (an expiry between deletes stops the attempt where it is).
The deadline predicate is one exported helper beside the shared poll
(`kube.PastDeadline`, timestamp beside ctx.Err), so the mutation
gates cannot drift from the wait that bounds them. Hermetic proof:
each new refusal direction was verified red against its pre-fix code
before landing — the four incomplete-cohort shapes (a desired node
without its pod, a terminating pod, duplicate pods on one node, an
unbound pod), the first-failure-before-CrashLoopBackOff shape, and
the three deadline shapes (a ControllerConfig read decoding after
the deadline, a late pod LIST, expiry between deletes). The P2s
landed with them: the recovery and pre-pull comments now carry the
standing invariants with the measured trial history kept here, and
the ControllerConfig comments state what the pinned commit actually
does — read at b995189b: the operator's safety controllerconfig sync
re-renders an existing ControllerConfig and errors when none exists
(it cannot bootstrap one), so on this substrate the ControllerConfig
appears only through the controller sync that runs after the daemon
rollout wait passes — exactly the race the pre-pull and the
re-synchronization exist to win. On the corrected tree:
`TestMachineConfigLayerWithWorkerNode` PASS in 239.22 s (natural
window won again — the recovery armed and unfired, the pre-pull fired
at workerNodes=1, both pools at machineCount=1 through the STOP-gate
wait) and `TestMachineConfigLayer` (single-node regression) PASS in
221.11 s, both with the unchanged rendered names
(`rendered-master-63e608dd…`, `rendered-worker-ed813759…`) and the
pinned controller provenance. Hermetic suite green (`-count=1`), `go
vet` clean plain and integration-tagged, golangci-lint 0 issues,
gofmt clean. Increment 3b (the consumer proof) remains the open
checklist item.

The third review round found two correctness failures — both
reproduced with scratch overlays against the passing canonical runs —
and re-hardened the two mechanisms above on the corrected tree. First,
the recovery's "expected nodes" truth was still the DaemonSet's own
status: `status.desiredNumberScheduled` is reconciled separately from
the node set the create built, so a staged desired=1 with one
crash-looping pod and a missing worker pod drew a single-pod delete —
a partial restart the count called complete. The cohort coverage now
holds to the layer's own pre-bootstrap node LIST: the one list that
already counted the workers (renamed `listBootstrapNodes`) also keeps
every node's name, and the recovery requires one active, bound,
UID-owned crash-looping pod on each recorded node before deleting
anything — no second node LIST, and the DaemonSet status is consulted
only for existence, unavailable pods, and the ownership UID. Three
new refusal directions, each verified red against the pre-fix gate
before the fix landed: the status undercount (desired=1, one placed
pod, two recorded nodes) is inert; an equal-count cohort on the wrong
nodes (two crash-looping pods, one on a node the list never recorded)
is inert — equal count is not coverage; and a pod the DaemonSet owns
on a node outside the recorded set restarts with the cohort when
every recorded node is covered, because skipping it would stagger the
very restart the recovery exists to synchronize (this direction is
red pre-fix too: the old count comparison held it inert). Second,
verify reported `nodes-ready PASS` after a recorded worker
disappeared, because the check asked only the nodes that answered the
LIST. The readiness check now requires at least the state record's
`Workers` plus one — the record snapshot read after selection drives
it (the same one read that drives every record-derived check; an
unreadable or missing record degrades to the one-node minimum and
fails `managed-state`, and a legacy record without the field degrades
the same way, never a false FAIL) — and the missing-worker shape
(`Workers=1`, only the Ready control plane) was verified red against
the pre-fix check before the fix landed, with both-nodes-Ready as the
positive control. The P2 landed with them: the shared poll now uses
the `kube.PastDeadline` predicate literally — on entry to every tick
and after every observation, where it previously checked the
timestamp only at entry and only `ctx.Err` after — so the poll and
the mutation gates share one definition with no drift, and the
predicate's own unit test pins its truth table including the
deadline-past-timer-not-fired state (a hand-rolled context, because
the stdlib fires the timer at once). On the corrected tree:
`TestMachineConfigLayerWithWorkerNode` PASS in 267.75 s (natural
window won again — the recovery armed and unfired, zero
re-synchronized lines, the pre-pull at workerNodes=1, both pools
managed with the unchanged rendered names and the pinned controller
provenance, the cleanup deleting both nodes) and
`TestMachineConfigLayer` (single-node regression) PASS in 215.68 s
(no pre-pull, no re-synchronization, rendered names byte-identical).
Hermetic suite green (`-count=1`), `go vet` clean plain and
integration-tagged, golangci-lint 0 issues, gofmt clean.

The fourth review round found two more correctness failures in the
same two mechanisms and confirmed the coverage-only rule for pods on
nodes outside the recorded set. First, the cohort gate checked
`deletionTimestamp` but not phase: a terminal pod — the exact shape
the pod garbage collector produces by patching the phase to Failed
while preserving the rest of the status before its own deletion —
still carried its CrashLoopBackOff verdict, passed every gate check,
and authorized deleting the live pod beside it. The gate now treats
Failed and Succeeded as inactive: a terminal pod's kubelet no longer
restarts its containers, so the crash-loop verdict its status retains
is stale evidence and the cohort is mid-transition, not settled. The
refusal direction was verified red against the pre-fix gate before
the fix landed (one Running crash-looping pod plus one bound UID-owned
Failed pod retaining CrashLoopBackOff with no deletion timestamp drew
both deletes); the refusal holds for extra owned pods on unrecorded
nodes too, since every owned pod meets the same active, bound,
unique, crash-looping checks, and the active-cohort positive control
now stages Running pods (the test helper's phase). Second, the third
round's fix had moved the record snapshot ahead of the readiness
LIST, opening a staleness window the review reproduced through public
Verify: a record removed during the LIST let the stale snapshot drive
everything — the readiness check ran with the vanished record's
worker expectation, the identity check ran, and the layer checks
passed, with no `managed-state` FAIL. The ordering is restored: the
readiness LIST runs first and returns its result and its Ready count,
the record is read once after it, and the record's `Workers`+1
minimum is applied to the collected result — only to a passing
result, so the read-error, not-Ready, and zero-nodes details keep
their precedence — with one LIST and one record read throughout. The
removal-during-the-LIST shape was verified red against the pre-fix
ordering (nodes-ready FAILed on the vanished record's `Workers=1`,
`layer:one` PASSed, no managed-state FAIL, the kube-system identity
query ran); after the fix the readiness result comes from the
one-node floor, managed-state FAILs, and verify stops there. The
simplicity finding landed with them: the single-use
`controllerConfigExists` adapter is inlined into the ControllerConfig
wait's poll closure — one GET and a switch on success, NotFound, and
other errors, preserving all three outcomes — and the pre-pull and
wait comments now carry the standing invariants only, with the
measured-trial history kept here. On the corrected tree:
`TestMachineConfigLayerWithWorkerNode` PASS in 260.86 s (pre-pull at
workerNodes=1, the recovery armed and unfired with zero
re-synchronized lines, both pools managed with the unchanged rendered
names and the pinned controller provenance, the cleanup deleting both
nodes) and `TestMachineConfigLayer` (single-node regression) PASS in
223.98 s (no pre-pull, no re-synchronization, rendered names
byte-identical, the cleanup deleting the cluster). The first
worker-gate attempt this round failed on an environmental blip —
Docker Desktop's embedded DNS returned NXDOMAIN for quay's CDN host
while the host resolver and public resolvers answered — and the
unchanged tree passed on retry once the embedded DNS recovered.
Hermetic suite green (`-count=1`), `go vet` clean plain and
integration-tagged, golangci-lint 0 issues, gofmt clean,
`git diff --check` clean. The commit and the roadmap tick remain
gated on review and security, per the PO's ordering.

The fifth review round found one more correctness failure in the same
mechanism: the re-synchronization treated an absent ControllerConfig
plus a settled crash-looping cohort as proof the daemon rollout was
stuck, but the operator's syncs apply the operands in order — the
controller Deployment appears only after the daemon rollout wait
passes, and the ControllerConfig only after that Deployment's own
rollout wait (up to ten minutes) — and the daemon pods sit in
CrashLoopBackOff through that later wait exactly as a stuck rollout's
do. The recovery could therefore restart every daemon pod on a chain
that had already cleared the daemon stage; the review reproduced it
with a full-wait overlay staging an existing, not-yet-rolled-out
Deployment beside the crash-looping cohort. The fix is a stage gate
at the top of `resyncStuckDaemonPods`: GET the machine-config-
controller Deployment under the wait's own poll deadline — present,
the pods are left alone and the wait keeps waiting for the
ControllerConfig; a read failure other than NotFound is carried as
the attempt's problem, so an unreadable stage cannot authorize
deletes; only NotFound lets the stuck-rollout checks proceed. All
three refusal directions were verified red against the pre-fix tree
before the fix landed: the Deployment-present shape drew both
UID-preconditioned deletes, the unreadable-Deployment shape drew
them and returned no problem (no Deployment read existed to fail),
and the full-wait regression — the Deployment present and not ready,
the ControllerConfig absent past the grace, one grace-armed attempt
at the poll's 1 s tick under a 1500 ms budget — drew both deletes
with the stage gate never consulted; after the fix all three hold
with zero deletes, the gate provably consulted, and the
absent-Deployment positive control still firing. The non-blocking
comment fix landed with it: the kind provider's negative-worker-count
note claimed make and range-over-int panic on a negative count — the
loop yields zero iterations and the `max` keeps make's capacity
non-negative — and the comment now records that. On the fixed tree:
`TestMachineConfigLayerWithWorkerNode` PASS in 259.94 s (pre-pull at
workerNodes=1, zero re-synchronized lines, the operator rendered its
ControllerConfig, the machine-config-controller running, daemon
desired=2 with the recorded re-exec crash on both nodes, both pools
managed — `rendered-master-63e608dd…`/`rendered-worker-ed813759…`,
byte-identical to every prior round — the cleanup deleting both
nodes) and `TestMachineConfigLayer` (single-node regression) PASS in
311.50 s (no pre-pull, zero re-synchronization, rendered names
byte-identical, the cleanup deleting the cluster). Hermetic suite
green (`-count=1`), `go vet` clean plain and integration-tagged,
golangci-lint 0 issues, gofmt clean, `git diff --check` clean. The
commit and the roadmap tick remain gated on review and security, per
the PO's ordering.

The interlude between the fifth round and the landing: the
service-ca layer's pinned operator digest was garbage-collected
upstream (the pin death recorded in §14's emergency repin,
`84ce706` on main), and with it every fresh full-profile create —
including this increment's gates — failed before the layers ran.
The 3a tree was preserved whole as one WIP commit (`fcecf81`) and
main merged in (`5c9b40a`: the repin, a docs round, and the
`list -o json` feature; the merge's own record documents its
conflict resolutions). The PO ordered the live gates re-run on
the merged tree rather than citing the fifth round's timings,
because that evidence ran against the dead pin's substrate.

The merged-tree gates (2026-12-08, `5c9b40a`): static gates
green — build, the full hermetic suite fresh (`-count=1`, 41
packages), `go vet` clean plain and integration-tagged,
golangci-lint 0 issues, gofmt clean, `git diff --check` clean.
The three live gates, each on a fresh cluster:
`TestMachineConfigLayerWithWorkerNode` PASS in 271.82 s (the
pre-pull at workerNodes=1, the recovery armed and unfired with
zero re-synchronized lines, the operator rendering its
ControllerConfig, the machine-config-controller running, both
pools at `status.machineCount=1` through the STOP gate with the
unchanged rendered names
`rendered-master-63e608dd…`/`rendered-worker-ed813759…` and the
pinned `b995189b…` provenance, the daemon desired=2 with the
recorded re-exec crash on both nodes, the cleanup deleting both
nodes), `TestMachineConfigLayer` PASS in 238.04 s (single-node,
no pre-pull, zero re-synchronization, rendered names
byte-identical, the cleanup deleting the cluster), and
`TestCreateWithMonitoringLayer` PASS in 320.61 s (the
node-labels-less OLM+monitoring profile, the control-plane pin's
own test, the cleanup deleting the cluster). No clusters left
behind: each run's cleanup deleted its own, and the only other
clusters on the daemon during the runs belonged to an unrelated
in-flight integration run from another session (which cleaned up
after itself) — a concurrency note, recorded because two of the
three gates shared the Docker daemon with it and passed anyway.

The security round — the first over the 3a diff, run after the
live gates per the PO's ordering — found nothing to fix. Verified
by reading the `8d3ac34..fcecf81` diff against the live tree and
by first-hand checks: the re-synchronization's deletes are
deadline-bounded on all three checkpoints (tick entry, recovery
entry, immediately before every delete — `kube.PastDeadline`, the
same predicate the shared poll consults), scoped twice to the
DaemonSet's own pods (controlling-owner UID in the candidate
filter, per-pod UID delete preconditions), stage-gated on the
controller Deployment's absence, unreachable on the single-node
shape, and hermetically proven in every refusal direction the
record claims; the ImagePuller surface is one `docker exec …
crictl pull <ref>` argv array per node container (no shell, no
user-controllable string — the refs are the two pinned digest
constants), refused loudly when the runtime lacks the capability
and never wired in Verify; the control-plane-taint patch is a
constant kubeadm patch applied only at workers > 0, the default
shape byte-identical; the node-labels worker extension is an
add-only server-side apply claiming exactly one label key, never
touching a node that carries the master role without the
control-plane one; the monitoring control-plane pin is placement
only (the ingress boundary unchanged) with Verify requiring the
exact single-key selector; the readiness check runs its LIST
before the record read and applies the `Workers`+1 minimum only
to a passing result. Supply chain: the 3a diff adds no image
reference, registry, or digest — the two pre-pulled refs are the
operator and sidecar pins that predate it, whose executable scans
are already recorded — and `make check-pins` on the merged tree
reports every 3a-relevant entry current (the three drifted
entries are the known informational ones: the openshift/api
module, the StackRox chart 500.0.1 release, the CO `:master`
feed). The merge interaction is disjoint: `list -o json` emits
its own pinned field set (the `workers` record field does not
leak into it), `CachedKubeconfig` is additive, and the create
JSON carries `workers` with `omitempty`, so the default shape's
output is unchanged. The integration tests removed no assertions;
the monitoring test strengthened (it now proves the pin on a
profile without node-labels). With that, §7's 3a is ticked and
the increment is committed; 3b (the consumer proof) remains the
open checklist item.

The review round over the landed 3a (2026-12-09, on `816b548`)
found one P1 and reproduced it before reporting: the
re-synchronization read the controller Deployment stage gate
before it read the DaemonSet and listed the pods, so a Deployment
the operator applied during those reads — the daemon stage
clearing under the recovery's own observation — was missed, and
the recovery deleted both daemon pods after the chain had already
passed the stage the gate exists to protect. The fix moves the
existing GET after the cohort validation, immediately before the
first delete: no new API call, the same fail-closed read handling
(an unreadable Deployment is carried as the attempt's problem,
never guessed past), the same UID-preconditioned deletes, the same
deadline check before every delete. The doc comment states what
the move does and does not buy: it orders the check against the
mutation — the narrowest window the API offers — and is not an
atomic guard across the two resources. The regression is its own
direction in TestResyncStuckDaemonPods (a pod-LIST reactor that
stages the controller Deployment mid-LIST; the expectation is zero
deletes and both pods surviving), and it was proven against the
pre-fix tree before landing: on the stashed pre-fix source it
fails with exactly the reviewer's shape — two UID-preconditioned
deletes (`pod-a-uid`, `pod-b-uid`) issued after the Deployment had
landed. The absent-Deployment positive control (the stuck rollout
deleting exactly the DaemonSet's own two pods) is unchanged and
passing. The review's P2 — yaml.v3 silently truncating fractional
floats in int config fields (`workers: 1.5` resolves to 1, a
behavior `count` already had; wrong types are refused loudly and
the 0..16 bound holds) — is deferred to a separate follow-up by
the review's own instruction, recorded in future-work as
`kind-ocp-strict-int-yaml`.

The gates on the fixed tree (2026-12-09): build exit 0; the full
hermetic suite fresh (`-count=1`, 41 packages, zero failures);
`go vet` clean plain and integration-tagged; golangci-lint 0
issues; gofmt clean; `git diff --check` clean. The worker live
gate on a fresh cluster, the Docker daemon otherwise idle before
and after: `TestMachineConfigLayerWithWorkerNode` PASS in 239.63 s
— the pre-pull at workerNodes=1 (both pinned digests), the
recovery armed and unfired with zero re-synchronized lines, the
operator rendering its ControllerConfig, the machine-config-
controller running, the daemon desired=2 with the recorded re-exec
crash on both nodes and the sidecar ready on both, no MCD
annotations on either node, both pools managed with the
byte-identical rendered names
(`rendered-master-63e608dd…`/`rendered-worker-ed813759…`,
controller `b995189b…`, 4 sources each), both pools through the
five-minute STOP gate at `status.machineCount=1`, the per-node
daemon tally at one owned pod per node, every registered layer's
Verify passing on the worker-bearing cluster, and the cleanup
deleting the cluster. The single-node gate was not re-run: the
recovery is unreachable on that shape (`workerBearing=false`), and
the reorder touches only the recovery's own body — the hermetic
suite covers the single-node directions unchanged.

**Increment 3b: the consumer proof.** The last open increment,
landed as the proof package `internal/verify/stackrox` and the
tagged integration test `TestStackRoxSensorRoleDiscovery`, plus the
smallest example surface the proof needs. The consumer bar —
StackRox Sensor's compliance node-role discovery (ROX-34167) seeing
the real pools, including custom-pool add/role-key-change/remove —
is proven live end to end: the test drives the example with
`--count 2 --sensor-workers 1 --compliance` and the proof's two
values overrides, then proves the contract on what the example
built.

The example's two opt-in flags, both off by default (the non-goals
held: the chart pin stays 500.0.0, the example stays compliance-off
and installs no operator, no worker nodes for anyone else):

- `--sensor-workers N` sets the worker count on every Sensor
  cluster through kind-ocp's own per-cluster `workers` knob — the
  one increment 3a landed — scoped to the recipe's topology split
  (Central stays single-node). Reuse refuses a shape mismatch, so
  the flag is part of the cluster identity, exactly as 3a recorded.
- `--compliance` scopes the scc-admission layer's watched namespaces
  to the union its consumers need: the layer's documented default
  list plus `openshift-compliance`, the Compliance Operator's
  namespace, whose scanner pods need the same UID injection the
  layer performs. The whole-list-replaces-the-default rule is why
  the defaults are spelled out at the flag, and the setting is
  prefix-wide (one layer configuration per prefix; the extra
  namespace is inert on the Central cluster, where nothing creates
  it).

The chart repin: both 500.0.0 tarballs were re-published upstream
on 2026-12-08 (the day 500.0.1 shipped), moving the same-tag bytes
under the committed pins — the security round's 3b prerequisite,
resolved as the documented procedure directs: the digests
re-recorded from the repository's `index.yaml`
(`c5b54741…`/`549496a0…`, 2026-12-09), the version kept at 500.0.0,
the same-tag re-publish noted beside the pins and in the README's
table. The live gate verified the repinned archives end to end
(the example's fetch verifies before extraction, and it fetched and
verified both).

The proof's image pins: one public master-build family,
digest-pinned in `internal/verify/stackrox/pins.go` — the discovery
feature ships on stackrox master only (merged as #24020, with the
empty-pool skip in #24396), so the proof points both charts at the
CI build of a master commit descending from both: tag
`5.1.x-834-g15d36bd596` (commit `15d36bd596…`, the origin/master
head at probe time, 2026-12-08) on both `quay.io/stackrox-io/main`
(manifest list `sha256:899a9327…`) and
`quay.io/stackrox-io/central-db` (`sha256:f732627c…`), each list
verified at pin time to carry linux/amd64 and linux/arm64 children
(recorded in the pin comments) so every host pulls its own platform
natively — the CO proof's pin discipline, not the MCO layer's
single-platform one, because this family is multi-arch by design.
The values overrides are rendered from the pins at run time (the
Central override pinning `central.image` and `central.db.image`,
the Sensor override pinning `image.main` and setting
`ROX_COMPLIANCE_CUSTOM_NODE_ROLES=true` through
`customize.sensor.envVars` — the merged feature's Sensor-side gate,
default off), written 0600 outside the trees the example rewrites.
The pins' nature (a development feed, one commit's bytes
deliberately), expiry (re-probe when the live gate next runs), and
removal note (retire the whole override once a released chart's
appVersion carries the feature) live in the pin file; check-pins
carries the family as its own entry (a same-tag digest check
against the registry, exactly what the 500.0.0 re-publish makes
worth checking) with the maintenance row beside it.

The proof itself, on the substrate the example built:

1. **The Sensor pod** — the chart's sensor Deployment's own pod (the
   owner chain resolved: Pod → ReplicaSet → Deployment), its spec
   carrying exactly the pinned reference, its container status
   Running with `imageID` exactly the pinned manifest-list
   reference (the form this substrate's containerd reports the
   resolved reference in, the MCO round's observation holding for a
   list digest too), and the discovery gate `true` in its
   environment.
2. **The Compliance Operator** — installed through
   `internal/verify/compliance` (never the example), the existing
   fitness proof whole: CSV `compliance-operator.v1.11.0-dev`
   Succeeded, the operator Deployment rolled out, the default
   ProfileBundles VALID, and one ocp4-cis scan to real results
   (54 PASS, 13 FAIL — a first-both-present snapshot of the
   in-flight aggregation, not a terminal tally; the counts vary run
   to run) — the compliance increment's own contract
   riding along, not an assertion of this one. The scan is also the
   live proof the scc-admission watching works: the scanner pods
   run non-root without a UID and only the layer's injection makes
   them run.
3. **Central's live API** — over a localhost port-forward to the
   Central pod, TLS verified against the CA the chart's install
   hook wrote (read through the authenticated Kubernetes API),
   basic auth as the admin the example provisioned (read from the
   example's documented work directory, verified private first).
   The Sensor cluster's registration read by name; the compliance
   integration waited active (Central knowing the `ocp4-cis-node`
   profile for the cluster — the scan config's creation validates
   it); the scan configuration created through the v2 API with no
   explicit roles, the unique node profile `ocp4-cis-node` (unique
   against the compliance proof's own ocp4-cis scan-setting
   binding, which Central's external-binding conflict check would
   refuse), and a valid daily schedule — a configuration without
   one wedges the Sensor's connection instead of failing loudly.
4. **The ScanSetting** — the sensor-written, stackrox-labeled
   object in `openshift-compliance` (the three
   `app.kubernetes.io/*` sensor labels checked, so only an object
   the Sensor wrote can satisfy the proof), its top-level `roles`
   (the CRD inlines its settings) compared as a set — the Sensor
   writes them in its own order, observed live as `[worker
   master]` against the proof's sorted expectation in the first
   gate attempt. The expected set is always computed from the live
   pools — the union over pools with `machineCount ≥ 1` of
   nodeSelector role keys ∪ MC-selector role values, the merged
   discovery's own rule — so the assertion binds the third-party
   consumer to the real operator's real state, never to a
   hand-written expectation.
5. **The custom-pool lifecycle** — a probe-owned pool (token-named,
   worker-inheriting MC selector, UID-preconditioned delete,
   cleanup on every path restoring the node's probe labels), driven
   through add, role-key change, and remove on the dual-labeled
   worker node. Each step first gates on the substrate (the MCO's
   own machineCounts, read live: the custom pool counting exactly
   the one worker node as its primary, the master pool unchanged),
   then requires the live-computed expected set to be the step's
   named set, then waits for the ScanSetting to converge to exactly
   it.

Two substrate truths the lifecycle's design had to respect, both
read from the pinned MCO commit's source and confirmed live:

- The MCO's node controller ignores node-label updates on this
  substrate: `updateNode` gates on `isNodeManaged`, which requires
  the daemon's `currentConfig` annotation — the annotation the
  crash-looping daemon never writes (3a's "no MCD annotations on
  either node"). Pool counts therefore move only through
  node-registration and pool-object events: the probe labels the
  worker node BEFORE creating the pool and BEFORE moving the pool's
  selector, so the pool's own creation/render/spec-update events
  are what count it. The order is pinned by a hermetic test (the
  create reactor refuses a pool whose node does not yet carry the
  role key).
- The worker pool's machineCount is therefore stale (it keeps its
  last count while the custom pool holds the node) — the direct
  consequence of the recorded daemon fidelity limit, and the reason
  the step gates require the custom and master counts but never the
  worker pool's. The oracle handles both worlds: the union is
  `{master, worker, custom}` whether "worker" comes from the stale
  worker pool or — as on real OCP, the checklist's own parenthetical
  — from the custom pool's worker-inheriting MC selector while the
  worker pool is empty.

The canonical gate (fresh clusters, Docker idle before and after,
2026-12-09): `TestStackRoxSensorRoleDiscovery` PASS in 753.52 s.
The example's phases: both full-profile clusters created (the
worker-bearing Sensor cluster with the pre-pull at workerNodes=1,
the 3a machinery unchanged), both repinned charts fetched and
verified, Central deployed from the master-build family (~2 min),
the Sensor deployed and HEALTHY. The proof's phases: the Sensor pod
pinned with the gate on; the Compliance Operator proven fit
(~92 s); the integration active and the scan configuration created
the moment after; the ScanSetting reporting the standing roles
`{master, worker}` one second after the create; and the lifecycle —
add converging to `{master, stackrox-3b-…, worker}` in 5 s, the
role-key change to `{master, stackrox-3b-…r, worker}` in 6 s, the
remove back to `{master, worker}` in 5 s — the Sensor's five-second
reconcile debounce visible in every step. The cleanup deleted both
clusters. Two earlier gate attempts failed on the proof's own
assertions, not the substrate: the first compared the roles as a
sorted string (the Sensor's map-iteration order), the second gated
on the worker pool re-counting to zero — real-OCP behavior the
substrate's daemon fidelity limit cannot produce; both fixes are
hermetically pinned, and the substrate truths they encode are
recorded above.

Fidelity limits recorded: the daemon crash-loop keeps pools
Updating/updated=0 (machineCount unaffected — the standing shape
this proof reads); the MCO ignores node-label updates (the
`isNodeManaged` annotation gate), so pool counts move only through
pool-object events and the worker pool's count is stale while a
custom pool holds the node; the discovery feature is absent from
the pinned chart (master-build images only, the pin's removal note
in the pin file); the master-build family is a development feed
whose bytes are one commit's, deliberately — upstream movement
mints a new tag, and the check-pins entry compares the pinned tag's
digest, not the family's head.

Static gates on the landed tree: build exit 0; the full hermetic
suite fresh (`-count=1`, zero failures); `go vet` clean plain and
integration-tagged; golangci-lint 0 issues; gofmt clean;
`git diff --check` clean; `make check-pins` complete — the family
entry current against the live registry, the charts entry carrying
only the known informational newer-release note (500.0.1 published
above the pinned 500.0.0). The integration target's timeout moved
60 m → 180 m for the suite that now includes this proof (two
full-profile clusters, the CO proof, and the lifecycle on top of
everything the suite already ran). The review round's non-blocking
comment fix rode along: the re-synchronization's doc comments now
keep one stage-gate explanation at the GET, saying the Deployment's
absence permits the recovery when the other checks pass — never
that it proves the operator is still inside its daemon wait (it can
clear that wait before creating the Deployment).

**The review round over the landed 3b** (2026-12-09, on `f7133eb`)
returned two P1s, a simplicity gate, and a P2; all four are fixed on
the tree this record describes.

The first P1 — the role-key change's gate could pass on the add
step's count. Immediately after the selector update the pool exposes
the new spec with a `machineCount` computed for the previous
generation (the apiserver bumps `metadata.generation` at the update;
the MCO recomputes the status later), and both the proof's oracle and
the Sensor read that same object — so both could agree on a role set
the MCO never counted under the renamed selector. The fix: the add
and change steps' substrate gate (`poolCountState`) requires the
probe pool's `status.observedGeneration` to cover its
`metadata.generation` before accepting its count. The mechanism was
verified against the pinned MCO's source before writing the gate: the
node controller's `updateStatus`
(`pkg/controller/node/status.go` at `b995189b`) writes
`ObservedGeneration: pool.Generation` and `MachineCount` in the same
status update, and its pool watch enqueues every pool spec update, so
the gate converges on this substrate. (Superseded by the next round,
the same day: the fresh-pool read that stamps the generation happens
after the node selection, so a count and a generation on one object
can come from different selector generations — the second review
round's record below replaces this gate with an observed count
transition.) The check stays out of the role
oracle (the oracle remains the discovery's own rule, unchanged) and
the worker pool's count stays deliberately ungated. Hermetically
pinned: `TestPoolCountStateRequiresTheCountedGeneration` stages the
post-rename pairing both ways — the stale count
(`observedGeneration` 1 behind spec generation 2) is rejected, the
refreshed count (2) accepted — and the test was proven against the
pre-fix gate before landing: with the generation check neutered it
fails with exactly "accepted a count computed for the previous
generation". The change step's label-before-update order — previously
documented and only live-gate-asserted — is now pinned by
`TestChangeRoleKeyLabelsTheNodeBeforeTheSelectorUpdate` (an update
reactor refuses the selector update while the node still carries the
old key or does not yet carry the new one), closing the gap the
verify round noted. `poolCountState` also lost its vestigial
`wantCustom` parameter (both gates want exactly the one worker node;
unparam flagged it once the generation check restructured the
function).

The second P1 — `--sensor-workers` allocated one override per
cluster before anything validated the count. `Resolve` checks scope
only, so `--count 250000 --sensor-workers 1` built its override map
(the reviewer measured ~30 MB of peak growth at `--count 250000`)
before kind-ocp's own `ValidateCreate` refused it at create. The fix:
the workers branch validates through `cfg.ValidateCreate()` before
allocating — every other check `ValidateCreate` makes is already
guaranteed at that point by `Resolve`'s defaults, so the refusal is
the count's and no other behavior moves — and the name generation is
`cfg.ClusterNames()[1:]`, the config's own generator, not a second
one. Pinned by
`TestResolveConfigRefusesAnOutOfRangeCountWithSensorWorkers` (0, 65,
and 250000 with workers on); the workers-off path keeps its pinned
behavior (an explicit zero still resolves, for the recipe's own ≥2
guard to refuse).

The simplicity gate — the proof's `central.go` replicated the
example's port-forward, CA loading, TLS policy, admin authentication,
and JSON request path: a second credential-bearing implementation.
The fix: `internal/centralapi`, the concrete Central connection both
consumers share — the chart-mandated names (the release namespace,
the pod label and port, the TLS secret and CA key, the serving
certificate's DNS name; the namespace is pinned by the certificate's
own SAN, which is why it is one constant and not one per consumer),
the `PortForward` (the example's fuller cause-carrying
implementation), the `API` (`New`, `Do`, and `Ping` — the one
unauthenticated call the surface offers), `APIError` with
`IsUnauthorized`/`IsConflict`, `CAPEM`, and `PodName`. Each consumer
loads its own kubeconfig (the example the consumer way through
`clientcmd`, the proof through kind-ocp's loader with its privacy
check) and hands the loaded pieces in, so the loading policy stays
with the caller. The example keeps its recipe calls as a `centralAPI`
wrapper over `*centralapi.API` (zero call-site churn; `main.go` now
builds the central clientset once and reuses it for the endpoint, the
CA, and the forward); the proof's three API calls (`clusterID`,
`clusterProfiles`, `createScanConfig`) are plain functions over the
shared API, and the proof's unused status plumbing is gone
(`clusterSummary` carries the identity fields only — the example
already waited for the cluster's health). The connection-level tests
moved with the code (TLS peer verification, refused redirect, non-200
surfacing, the port-forward startup semantics, `CAPEM`, `PodName`);
the example's test scaffolding stays for its recipe tests, which now
also drive `generateCRS` against an untrusted peer end to end. The
example's doc comment and README name both internal imports. Nothing
shipped imports the new package — the proof's import-boundary test is
unchanged and passing, and the boundary's rule (the proof is imported
only by the tagged test and check-pins) is untouched by the proof
importing a helper.

The P2 — the tagged test registered its cleanup only after the
example succeeded, so a Helm or readiness failure inside the example
left both full-profile clusters running while `t.TempDir` reaped the
workspace and the kubeconfigs. The fix: the façade client and its
cleanup delete are registered before the example runs (the suite's
own pattern — every other test registers cleanup before create), and
a helm preflight (`exec.LookPath`) fails the test before any cluster
exists. The first live-gate attempt exercised the new ordering on a
real failure: Docker Desktop's DNS resolver failed the operator image
pre-pull (`cdn01.quay.io … server misbehaving`), the example exited
1, and the registered cleanup deleted both clusters — nothing
stranded, the failure message naming the cleanup. The reviewer's
CI-budget note is recorded rather than applied: the Makefile's 180 m
suite budget exceeds the integration job's 90 m ceiling, and the
one-line `ci.yaml` raise (the job must outlive the suite's own
timeout, which is what produces the failure output) is blocked from
this session by the protected-path policy on `.github`; the test's
doc comment states the requirement, and a normal session must make
that edit before the full suite is validated in CI.

The gates on the fixed tree (2026-12-09): build exit 0; the full
hermetic suite fresh (`-count=1`, 43 packages — the new
`internal/centralapi` among them — zero failures); `go vet` clean
plain and integration-tagged; golangci-lint 0 issues; gofmt clean;
`git diff --check` clean; `make check-pins` exit 0 — the family entry
current against the live registry, the charts entry carrying only the
known 500.0.1 advisory. The live gate on fresh clusters, Docker idle
before and after: `TestStackRoxSensorRoleDiscovery` PASS in 707.45 s
— both full-profile clusters created (Sensor with workers=1), both
repinned charts fetched and verified at 500.0.0, Central deployed, the
Sensor cluster HEALTHY, the sensor pod at the pinned digest with the
gate on, the Compliance Operator proven fit (v1.11.0-dev), the
integration active, the scan configuration created, the ScanSetting
reporting the standing roles `{master, worker}`, and the lifecycle —
add converging to `{master, stackrox-3b-7bea54b3, worker}` in 5 s,
the role-key change to `{master, stackrox-3b-7bea54b3r, worker}` with
the substrate gate now holding the step until the MCO recomputed the
count for the renamed selector's generation (the ScanSetting was
already converged when the gate opened — the wait moved to before
the judgment, which is the fix's whole point), the remove back to
`{master, worker}` in 5 s. The cleanup deleted both clusters. The
verify round's routing note stands outside this increment's scope:
the Compliance Operator proof's own `:master` feed images re-published
under the same tags (check-pins reports the two drifted digests), a
maintenance action for the CO increment's procedure
(`make pin-compliance-catalog`) with review, not a 3b change — the
proof still deploys and verifies the pinned digest bytes, which this
run demonstrated live.

**The second review round over the 3b fix** (2026-12-09, on `4480bc0`)
returned one P1: the rename gate still admitted an old-selector
count. The reviewer reproduced it with a temporary test overlay —
"accepted old-selector machineCount=1 with the new generation
stamped on it" — and the mechanism checks out against the pinned
source itself (verified again this round against `b995189b`; the
local reference checkout's `pkg/controller/node` is byte-identical
there): `syncStatusOnly` selects the nodes it counts from the pool
object its sync read at its start (`status.go:27`), then reads a
fresh pool for the status write (`status.go:44`), and
`calculateStatus` stamps that fresh pool's generation over a count
computed from the first read (`status.go:95`, `:175-177`). A sync
that selected the node under the old role key — before the relabel —
and reaches its fresh read after the selector update publishes
exactly the pairing the generation gate accepted: the old selector's
count of one, `observedGeneration` covering the spec. No field
pairing on the pool object can prove which selector produced its
count.

The fix is the observable count transition the review prescribed,
not another generation check. The role-key change is now two phases
(`renamePhases`): the first relabels the node and bumps a probe-owned
recount annotation on the pool — a metadata-only update, so the pool
keeps its old selector and its generation — and its gate waits for
that old selector's `machineCount` to reach zero; the second moves
the selector and its gate waits for the count to come back to one.
Three pinned-controller facts make the sequence sound, each verified
in the pinned source this round: the pool watch enqueues every pool
update unconditionally (`node_controller.go:712-718`), so the
annotation is a deliberate enqueue that forces a recount under the
unchanged selector (annotation-only updates leave `metadata.generation`
alone); the node controller serializes syncs per pool key
(`worker`/`processNextWorkItem`, the code's own comment: "It
enforces that the syncHandler is never invoked concurrently with the
same key"), so once the old selector's zero commits, every sync that
selected nodes under the old role key has finished — none is still in
flight to publish its count after the zero; and node relabels do not
enqueue anything on this substrate (`updateNode`'s `isNodeManaged`
gate, the standing fidelity note), so the annotation is the only
recount trigger between the relabel and the selector move. (The
"only" is over-strong — corrected by the third round's record: the
same unconditional watch also enqueues the MCO's own status writes,
so the annotation is the deliberate trigger, not necessarily the
only one; the invariant the gate rests on is that any later sync
still using the old selector reads the relabeled node and cannot
restore the count of one.) Any count
of one published after an observed zero was therefore selected under
the selector the pool carried when its sync read it: the new one. The
Sensor is judged only after that real zero-to-one recount and is
never required to observe the intermediate zero; the worker pool's
count stays ungated; the proof writes no status. The generation
machinery is gone from `poolCountState` — the count is the whole
gate, the ordering is the proof — and the add step keeps the same
counting gate (its pool never carried another selector, so its first
count of one is that selector's own).

Hermetically pinned both ways. `TestPoolCountStateGatesOnTheCountAlone`
stages the reviewer's exact pairing and asserts the premise plainly:
the counting gate takes it in isolation — the observed zero in front
of it is the gate, never the object's fields. The regression,
`TestRoleKeyChangePinsOnTheOldSelectorsZero`, drives the real phase
sequence against a racy controller that never recounts to zero (its
status writes keep the old selector's count, and stamp the new
generation over it once the selector has moved) with the ScanSetting
staged to agree with the racy object, so a flow that judged the
Sensor on the stale count would converge and pass: the fixed flow
fails at the zero gate and the selector never moves. The test was
bite-proven against the pre-fix shape before landing — with the
zero gate replaced by the one-phase rename, it fails with exactly
"the role-key change passed on the old selector's count — the zero
gate did not hold". `TestRoleKeyChangeRecountsThroughZeroToTheNewSelector`
drives the positive path through the real phases against a controller
that recounts honestly (annotation update → zero, selector move →
one at the new generation) to the step's convergence.
`TestRelabelAndRecountLeavesTheSelectorAlone` and
`TestRelabelPrecedesTheRecountEnqueue` pin the first phase's shape
and its label-before-annotation order (the annotation is what
enqueues the count, so the node must already carry the new key when
that count runs). The generation-gate test
(`TestPoolCountStateRequiresTheCountedGeneration`) is gone with the
gate it pinned. The record corrections rode along: the previous
round's mechanism claim now carries the supersession note (above),
and the ocp4-cis PASS/FAIL figures are annotated as a
first-both-present snapshot of the in-flight aggregation, not a
terminal tally — the counts vary run to run (this round's live gate
observed 44 PASS/13 FAIL).

The gates on the fixed tree (2026-12-09): build exit 0; the full
hermetic suite fresh (`-count=1`, 43 packages, zero failures); `go
vet` clean plain and integration-tagged; golangci-lint 0 issues;
gofmt clean; `git diff --check` clean; `make check-pins` exit 0 —
the family entry current against the live registry, the charts entry
carrying only the known 500.0.1 advisory. The live gate on fresh
clusters, Docker idle before and after:
`TestStackRoxSensorRoleDiscovery` PASS in 646.42 s — both
full-profile clusters created (Sensor with workers=1), the MCO at
the pinned digest `fb094b35…`/`b995189b` on both, charts fetched and
verified at 500.0.0, the Sensor cluster HEALTHY in Central, the
sensor pod at the pinned image with the discovery gate on, the
Compliance Operator proven fit (v1.11.0-dev, ProfileBundles VALID,
one ocp4-cis scan to real results), the scan configuration created
through Central's live API, the ScanSetting reporting the standing
roles `{master, worker}`, and the lifecycle — add converging to
`{master, stackrox-3b-f3ca4471, worker}` in 5 s, the role-key change
to `{master, stackrox-3b-f3ca4471r, worker}` through the two gated
phases (the log timings show the substrate work the fix added: the
annotation recount held the zero gate the ~5 s of the MCO's own
update delay, the selector move's recount held the one gate another
~5 s, then the Sensor converged in its usual 5 s), the remove back
to `{master, worker}` in 5 s. The cleanup deleted both clusters.
The round's non-blocking notes stand as recorded: the CI
reconciliation (the `.github` protected-path edit), the CO feed-image
repin (the CO increment's maintenance procedure), and the
`mco-3b-consumer-proof` tag pointing at the increment commit rather
than a review fix (the 3a precedent, a PO decision).

**The third review round over the 3b fix** (2026-12-09, on `64748d1`)
returned the simplicity gate and no correctness finding — the
reviewer's own summary: "The observed zero-to-one recount closes the
stale-generation acceptance path on the pinned MCO. I found no new P1
correctness issue." The finding: the phase runner (`lifecyclePhase`
and `renamePhases`) replaced the mutation-plus-gate contract for all
three steps, though only the rename needs an intermediate gate. The
fix restores the original `step(mutate, poolState)` contract verbatim
(the `4480bc0` shape): the rename is now one mutation —
`relabelAndRecount`, the wait for the old selector's zero, then the
selector move — with `waitForPoolCountingTheNode` as the step's
single gate. Every requirement survives unchanged: the bounded waits,
the zero-before-selector invariant, the cleanup-on-error path, the
Sensor judged only after the new count, and the shared pool-update
retry (`updatePool`, serving the annotation bump and the selector
move with the same conflict behavior). `changeRoleKey` — a wrapper
that existed only to feed the phase list — is gone with the runner.
Both rename tests now drive the production path (`l.step(…,
l.rename, l.waitForPoolCountingTheNode, …)`), and the stale-count
regression was bite-proven again after the re-pointing: with the zero
wait removed from the rename, it fails with exactly "the role-key
change passed on the old selector's count — the zero gate did not
hold". The round's non-blocking record correction rode along in the
paragraph above, and the code's soundness comment now states the
invariant directly instead of the only-trigger claim: any later sync
still using the old selector reads the relabeled node and cannot
restore the count of one.

The gates on the fixed tree (2026-12-09): build exit 0; the full
hermetic suite fresh (`-count=1`, 43 packages, zero failures); `go
vet` clean plain and integration-tagged; golangci-lint 0 issues;
gofmt clean; `git diff --check` clean; `make check-pins` exit 0 —
three advisory drifts, all outside this increment's pins: the
openshift/api payload content (stable-4.22's newest is 4.22.25, two
consumed manifests moved), the stackrox charts (500.0.1 newer
releases), and the CO proof's two re-published `:master` digests. The
live gate on fresh clusters, Docker idle before and after:
`TestStackRoxSensorRoleDiscovery` PASS in 668.66 s — both
full-profile clusters created (Sensor with workers=1), the MCO at
the pinned digest `fb094b35…`/`b995189b` on both (the daemon's own
version string confirms the bytes), charts fetched and verified at
500.0.0, the Sensor cluster HEALTHY in Central, the sensor pod at the
pinned image with the discovery gate on, the Compliance Operator
proven fit (v1.11.0-dev, ProfileBundles VALID, one ocp4-cis scan to
real results — 28 PASS/6 FAIL, another run-varying snapshot), the
scan configuration created through Central's live API, the ScanSetting
reporting the standing roles `{master, worker}`, and the lifecycle —
add converging to `{master, stackrox-3b-0b4ca641, worker}` in 5 s,
the role-key change to `{master, stackrox-3b-0b4ca641r, worker}`
through the rename's own two gated recounts (the log timings carry
the same signature the two-phase shape produced: ~10 s between the
add step's convergence and the rename's convergence wait — the
annotation recount holding the zero gate and the selector move's
recount holding the one gate, each the ~5 s of the MCO's own update
delay — before the Sensor's usual 5 s convergence; the waits simply
live inside the mutation now), the remove back to `{master, worker}`
in 5 s. The cleanup deleted both clusters. The round's carried
non-blocking notes stand unchanged: the CI reconciliation (the
protected `.github` edit), the CO feed-image repin (the CO
increment's maintenance procedure), and the `mco-3b-consumer-proof`
tag pointing at the increment commit rather than the review fixes
(the 3a precedent, a PO decision).

**The 2026-12-10 emergency repin.** Upstream re-published the 5.2
tag of the origin machine-config-operator and garbage-collected the
2026-12-06 digest: every cold-daemon pull of `fb094b35…` failed
"not found" — first observed live by the post-merge integration
gate (five tests failing at the machine-config layer, four of them
bounded at the operator-outrollout refusal and the worker gate's
pre-pull failing fast on the registry 404; the service-ca layer
rolled out fine minutes before each, so no other change was
implicated). New pins, probed 2026-12-10: OperatorCommit
`6fec2b27…` (release-5.2 head; the new image's vcs-ref labels the
same commit), OperatorImage platform `f4a234d9…`, list
`173ea844…` (both the 5.2 and 5.2.0 tags serve it). The twelve
upstream commits between the pins are firstboot-failure-reporting
work plus a MAPI bootimage fix: server-only code and tests, and the
one manifest delta is the machine-config-server DaemonSet gaining
`--tls-min-version={{.TLSMinVersion}}` — the operator's own bindata,
tolerated by the layer (no exact operand-args assertion). All eight
render-set sources are byte-identical at the new commit
(SourceDigests unchanged, no change to committed sources, no
manifest diff); the
feature-gate set the code queries is identical at both commits (14
gates, the registered union already covers them); PayloadVersion
stays 5.2.0; the kube-rbac-proxy sidecar pin (brancz v0.23.1) is a
different registry and re-probed alive. The rendered asset
regenerated (header, images.json, container image, --operator-image)
and the check-pins fixture re-recorded from the registry's exact
bytes; the stackrox verification's comment reference moved to the
new commit.

**The operator-binary scan, recorded for the first time** — the
round's security record covers the sidecar exhaustively, but the
operator image's own executable was never scan-recorded; this repin
establishes the baseline. The binary reports `mod
github.com/openshift/machine-config-operator
v0.0.1-0.20261209235201-6fec2b2713ea+dirty`, go1.26.10 (Red Hat
1.26.10-1.el9_8), x/net v0.62.0, k8s.io/apiserver v0.37.1. Binary
GO-2026-6090 clean (the toolchain carries it). Eleven symbol
findings, plus the module-only advisory GO-2022-0451 / CVE-2022-1706
(named and triaged at the second repin's re-scan below, the module
surface identical), each symbol finding triaged at the pinned
commit's source rather than waived: the four
`github.com/docker/docker` findings (GO-2026-5746, -5668,
-5617, -4887, -4883's module) match daemon-side symbols
(`daemon.Daemon.*`, `authorization.Ctx`, plugin paths) while `go mod
why github.com/docker/docker` answers "main module does not need
package" — outside the import graph, stripped-binary symbol match
only, the class the sidecar record already triaged; GO-2026-6778
(docker/distribution) matches `client.manifests.Get`, a package no
MCO code imports — its own imports are `registry/api/errcode` and
`registry/api/v2` types in the imagepruner's error classification,
and no registry-client session is ever constructed; the otel pair
GO-2026-6975/-6974 reaches the binary only through vendored
kubernetes paths — no MCO file outside vendor/ references otel, no
propagator or TracerProvider is wired, the same triage the
service-ca operator carries; GO-2026-6859 (MaxBytesReader header
race) has a live precondition for the first time — the
machine-config-server's new firstboot failure-reporting handler
wraps its body in MaxBytesReader — but the handler is sequential:
it decodes the whole body before writing any response header, and
the race needs the header write concurrent with the read, so the
precondition is present and the race is not; the two grpc findings
GO-2026-6441 (xDS RBAC filter bypass — a proxy-server configuration
the binary never bootstraps) and GO-2026-6348 (HTTP/2 DATA-frame
fragmentation against a grpc SERVER — the binary serves no grpc
listener; its one live session is pkg/daemon/cri's outbound CRI
client to the node's own containerd socket, a node-local trusted
peer, and on this substrate the daemon operand crashes at re-exec
before any CRI session anyway). The stripped-binary caveat stands:
the reasoning is recorded with the scan and re-done at every repin.

**The second 2026-12-10 emergency repin.** Hours after the first,
upstream re-published the 5.2 tag again and garbage-collected that
repin's digests too — the third same-tag GC in a week. The registry
answered `MANIFEST_UNKNOWN` for the just-pinned platform
`f4a234d9…` (list `173ea844…`); observed live as the parallel
hygiene round's integration cluster carrying its
machine-config-operator pod in `ImagePullBackOff`, 0/1 for six
minutes. New pins, re-probed the same day: OperatorCommit
`ba21f8f6c851c0dddcefbc93a16f9730b70a6710` (release-5.2 head; the
new image's vcs-ref label names the same commit, the image
created 07:11:47Z 2026-12-10), OperatorImage platform
`sha256:7e136f52bc7d5b65242d12273b61cc5dd41cd16cc9a18ac152614807131edc17`,
list
`sha256:a5b7faf938074d9633087eb0288d4a181d38787d58f5a5ff0d176cbe28ed10ee`
(the list differs from the previous one only in the platform-digest
field; the child manifest's size 921 unchanged; both the 5.2 and 5.2.0
tags serve it). The kube-rbac-proxy sidecar pair re-probed alive
and untouched — its scan stands. The five upstream commits between
the pins are OCPBUGS-149748 (compare skopeo release versions for
Sigstore — daemon-side, a `strings.Cut` on `skopeo version` output
before the semver parse), its test-clarity follow-up,
OCPBUGS-115146 (deduplicate the OperatorDegraded warning at the
event source — operator/status in-process dedup), and the two
merges: no `install/` or bindata file appears in the range, all
eight render-set sources fetched from the new commit hash
byte-identical to the pin table (SourceDigests unchanged, no
change to committed sources, no manifest diff beyond the render's
own pin sites), the
feature-gate set the code queries is identical (the same 14 gates
verified by a full `Enabled(` sweep of both commits' pkg/ and
cmd/; the payload union already registers them), and
PayloadVersion stays 5.2.0 — internal/payload untouched. The
rendered asset regenerated (header commit and image lines, the
images.json operator entry, the container image, the
--operator-image arg; the sidecar line, the payload versions, and
every emptied field unchanged), and the check-pins fixture
re-recorded from the registry's exact bytes — the 402-byte body
now hashing to the new list digest the fixture loader asserts. The
stackrox verification's comment reference moved with the commit.

**The operator-binary re-scan** — the repin procedure's step,
re-run on the new image's `usr/bin/machine-config-operator`: go1.26.10
(Red Hat 1.26.10-1.el9_8, `X:strictfipsruntime`) — GO-2026-6090
still fixed by the toolchain; mod
`github.com/openshift/machine-config-operator
v0.0.1-0.20261210070248-ba21f8f6c851+dirty` — the binary names the
pinned commit; x/net v0.62.0, otel v1.44.0, k8s.io/apiserver
v0.37.1, grpc v1.82.2, docker v28.5.2 (`// indirect` in go.mod),
distribution v2.8.3+incompatible — the same module surface as the
previous pin's scan, as the source range predicts. Eleven symbol
findings, the identical set, plus one module-only advisory:
GO-2022-0451 / CVE-2022-1706 (GHSA-hj57-j5cw-2mwp, "Ignition
config accessible to unprivileged software on VMware") against
`github.com/coreos/ignition` v0.35.0, a module its line never
fixed. The advisory sits at Module Results only — none of its
symbols match in the binary. Plain `-mode binary` output, this
scan's shape, only counts it in its footer, unnamed, so the
repin records keep `-show verbose` (or structured) output. It
is not applicable on this substrate: the module reaches the
binary only through ignition-config parsing and validation —
pkg/controller/common/helpers.go:28–31 imports
config/shared/errors, config/v2_x types, and config/validate —
and the vendored v0.35.0 package set at the pinned commit is
config/* alone, with no provisioning provider of any kind,
VMware or otherwise (vendor/modules.txt at ba21f8f6). The
advisory's subject — the VMware guestinfo/OVF bootstrap
datasource of an ignition-provisioned VM — does not exist on
this substrate's kind nodes (the §7 CO scan's triage of the
same advisory reached the same conclusion), and the separately
linked `github.com/coreos/ignition/v2` v2.26.0 sits above the
advisory's v2.14.0 fix. Red Hat rates it Moderate (its CSAF
record's aggregate severity). The Jira severity is uncertain —
authenticated Jira access was unavailable. Each symbol finding
re-triaged against the new commit's source: the docker quartet
(GO-2026-5746, -5668, -5617, -4887) and
GO-2026-4883's module match daemon-side symbols while the module
stays indirect — import-graph-negative, stripped-binary symbol
match only; GO-2026-6778 (docker/distribution `client.manifests.Get`)
— the sole non-vendor import of the module is the imagepruner's
`registry/api/errcode` and `registry/api/v2` types, no registry
client session is constructed, and the new skopeo change parses a
version string rather than opening one; the otel pair
GO-2026-6975/-6974 — no pkg/ or cmd/ file outside vendor references
otel, no TracerProvider, no propagator, no otelgrpc (swept at the
new commit); GO-2026-6859 (MaxBytesReader header race) — the one
body-limited handler, pkg/server/api.go's firstboot
failure-reporting handler, decodes the whole body before any
response-header write (pkg/server is byte-identical between the
pins), so the concurrency the race needs is absent; the grpc pair
GO-2026-6441 (xDS RBAC — no proxy-server configuration is ever
bootstrapped) and GO-2026-6348 (no grpc listener exists; the one
CRI session is pkg/daemon/cri's outbound client to the node-local
containerd socket, unchanged). The stripped-binary caveat stands:
a binary scan matches symbol presence, not call paths — the
reasoning is re-done at every repin.

Gates (2026-12-10, the repinned tree): the hermetic suite fresh
(`-count=1`, 43 packages, zero failures — the render's
byte-identity, the sources' pin-table match, the fixture's
list-digest assertion, and the gate registration all included);
`go vet` clean plain and integration-tagged; golangci-lint 0
issues; gofmt clean; `git diff --check` clean; `make check-pins`
exit 0 with the machine-config entry current — the 8 pinned
manifests hash to the table, the release-5.2 branch serves
byte-identical bytes, and both pinned tags on quay.io resolve to
both pinned digests. The live gates, staggered on the shared
daemon (the parallel hygiene round's containers untouched, every
heavy sequence behind a `docker ps` check): the layer, the
worker-node layer, the Sensor role-discovery consumer proof, the
Compliance Operator fitness proof, and one example run — all five
PASS with their numbers in §7's closing record; the first
observed evidence that the previously failing cold-daemon
full-profile create converges again on the new pin.

**The 2026-12-11 repin — the fourth same-tag GC in one week, found by
a review before it failed a create.** The evening 2026-12-10
re-publish of the 5.2 tag garbage-collected the second same-day
repin's digests (platform `7e136f52…`, list `a5b7faf9…`): the pinned
platform manifest stopped resolving between the pins-stale check's
12-10 probe and the 2026-12-11 production-readiness review, whose
registry probes named the pin dead on `main` (the review's P0-1;
P0-2 records the origin-CI-tag dependency as the root cause). This
repin is the interim remedy: the released-payload re-pin that
retires the origin-CI-tag dependency for good is planned work, not
landed. New pins, probed 2026-12-11: commit `ae173b5c…` (the
release-5.2 branch head, verified against the branch API; the same
commit the new image's vcs-ref label names), platform manifest
`a54a0f0c…` (linux/amd64, the list's only manifest), list
`dd66a666…` — both the 5.2 and 5.2.0 tags serve it. The two commits
between the pins are OWNERS_ALIASES-only (an Edge owners offboarding
merge): no install/, bindata, or source change — all eight render
sources byte-identical against the pin table (SourceDigests
unchanged), payload version 5.2.0 and the 14-gate FeatureGate
registration unchanged, the rendered asset moved at its five pin
sites only. The sidecar `bb7c6fbf…` re-probed alive (its scan
stands).

**The 2026-12-11 operator-binary re-scan** — the same build, a moved
database. The binary reports mod
`github.com/openshift/machine-config-operator
v0.0.1-0.20261210195914-ae173b5c8b51+dirty`, go1.26.10 (Red Hat
1.26.10-1.el9_8, `X:strictfipsruntime`) — byte-for-byte the previous
pin's toolchain and module set (x/net v0.62.0, otel v1.44.0,
k8s.io/apiserver v0.37.1, grpc v1.82.2, docker v28.5.2 `// indirect`,
distribution v2.8.3+incompatible). Eighteen symbol findings, not the
previous eleven: the seven new advisories (GO-2026-7037, -7038,
-7039, -7049, -7051, -7052, -7067) entered the OSV feed after the
2026-12-10 scan — the module surface is unchanged, so the database
moved, not the binary. Triage at the pinned source:
GO-2026-7067 (docker Swarm overlay frame injection) joins the
import-graph-negative docker class — `github.com/docker/docker`
stays `// indirect` in the pinned go.mod, the matched symbols are
daemon and authorization machinery, and no daemon runs in the
operator (upstream fix: none published yet). GO-2026-7052
(ReverseProxy trailer CPU burn), -7051 (IDNA CPU burn), -7049 (HTTPS
proxy HTTP/2 pooling), and -7039 (multipart Content-Disposition
memory pin) are symbol-presence matches only: no pkg/ or cmd/ file
outside vendor references httputil, http2, Trailer, idna, or
mime/multipart (the one api_test.go match is a test, not the
binary), and none of the operator's HTTP shapes declares trailers,
parses multipart forms, dials through an HTTPS proxy, or
IDNA-processes hostnames — its endpoints are cluster-internal DNS
names. GO-2026-7037 (media type parsing allocations) and -7038
(encoding/json unused-error memory) are the same Red Hat go1.26.10
stdlib DoS class as the toolchain advisory GO-2026-6090 the record
already carries: the fixes land in go1.26.12 / go1.27.5, which
upstream picks up at its next publish — nothing a kind-ocp pin
change does. The eleven previous findings re-triaged identically,
the source range being OWNERS-only (the sweeps re-run: no otel
reference outside vendor, the docker quartet's daemon-side symbols,
no grpc listener, no registry client session, the firstboot handler
decoding the whole body before any header write). The module-only
advisory GO-2022-0451 carries verbatim: the vendored ignition v0.35.0
set at the pinned commit is config/* alone (vendor/modules.txt), no
provisioning provider of any kind exists. The stripped-binary caveat
stands: a binary scan matches symbol presence, not call paths.

Gates (2026-12-11, the repinned tree): the hermetic suite fresh
(`-count=1`, 43 packages, zero failures — the render's byte-identity,
the sources' pin-table match, and the fixture's list-digest assertion
included); `go vet` clean plain and integration-tagged;
golangci-lint 0 issues; gofmt clean; `git diff --check` clean;
`make check-pins` exit 0 with the machine-config entry current — the
8 pinned manifests hash to the table, the release-5.2 branch serves
byte-identical bytes, and both pinned tags resolve to both pinned
digests (the fixture's bytes hash to the recorded list digest; the
only drift in the report is the CO `:master` dev-feed, recorded, not
chased). The live machine-config gates on this VM's shared daemon,
after the owner approved removing the two legacy origin-run clusters
the daemon preflight refused (kind-ocp-1/2, 2 weeks old, deleted via
the prefix-scoped `kind-ocp delete`, state cleared): the layer PASS
327.33s, the worker-node layer PASS 287.07s, cleanup honored, no
orphans. (One environment note for this VM: the shipped umask is 002,
under which internal/verify/stackrox's values tests fail the state
root's group-writable-ancestor refusal — environmental, the review's
P2-15 records the class; the gates above ran under umask 022.)

**The 2026-12-14 repin — the fifth same-tag GC in one week, found by
a create this time.** The 12-11 repin's platform manifest
(`a54a0f0c…`) stopped resolving on quay.io: the 5.2 tag was
re-published for the `e9c9c326…` merge (release-5.2 head, merged
2026-12-11T23:22Z, image built 23:35Z) and the 12-11 digests
garbage-collected with it. First observed here as a hard create
failure on the live consumer-proof gate (both clusters: the
operator's rollout bound expired on cluster 1 with 0/1 replicas,
cluster 2's pre-pull answered `not found`), then confirmed at the
registry (`docker manifest inspect` names the pin dead; the tag
serves the new list). New pins, probed 2026-12-14: commit
`e9c9c326…` (the release-5.2 branch head, verified against the
branch API; the same commit the new image's vcs-ref label names),
platform manifest `fadba34d…` (linux/amd64, the list's only
manifest), list `629e3d0b…` — both the 5.2 and 5.2.0 tags serve it.
The three commits between the pins are one PR
(OCPBUGS-126565: kube-rbac-proxy `readOnlyRootFilesystem` plus
volume mounts, in the MCD operand DaemonSet and the three role
templates' crio-metrics-proxy files — runtime-rendered operand
content, no install/ change): all eight render sources
byte-identical against the pin table (SourceDigests unchanged),
payload version 5.2.0 and the 14-gate FeatureGate registration
unchanged, the rendered asset moved at its five pin sites only, and
the sidecar `bb7c6fbf…` untouched (its scan stands). The fixture
`openshift-origin-machine-config-operator-5.2-manifest-list.json`
re-recorded from the registry (its bytes hash to the new list
digest).

**The 2026-12-14 operator-binary re-scan** — the same module set, a
moved database. The binary reports mod
`github.com/openshift/machine-config-operator
v0.0.1-0.20261211232248-e9c9c326bb33+dirty`, go1.26.10 (Red Hat
1.26.10-1.el9_8, `X:strictfipsruntime`) — the recorded toolchain and
module set verbatim (x/net v0.62.0, otel v1.44.0, grpc v1.82.2,
docker v28.5.2 `// indirect`, distribution v2.8.3+incompatible).
Seventeen symbol findings, not the 12-11 scan's eighteen: the module
surface is unchanged, and the one delta is GO-2026-7038 no longer
reported — the database moved, not the binary. Every remaining
finding carries its recorded triage verbatim: the docker
import-graph-negative class (GO-2026-7067, -5746, -5668, -5617,
-4887, -4883, all daemon-side symbols, no daemon in the operator),
the x/net symbol-presence pair (GO-2026-7052, -7051), the Red Hat
go1.26.10 stdlib DoS class (GO-2026-7049, -7039, -7037, -6859 — the
fixes land in go1.26.11/12, which upstream picks up at its next
publish), the otel pair (GO-2026-6975, -6974), the distribution
digest advisory (GO-2026-6778), and the grpc pair (GO-2026-6441,
-6348). The stripped-binary caveat stands: a binary scan matches
symbol presence, not call paths.

Gates (2026-12-14, the repinned tree): the hermetic suite fresh
(`-count=1`, umask 022, zero failures — the render's byte-identity,
the sources' pin-table match, and the fixture's list-digest assertion
included); `go vet` clean plain and integration-tagged;
golangci-lint 0 issues; gofmt clean; `git diff --check` clean;
`make check-pins` exit 0 with the machine-config entry current (the
live report: the 8 pinned manifests hash to the table, the
release-5.2 branch serves byte-identical bytes, both pinned tags
resolve to both pinned digests). The live machine-config gates on
this VM's shared daemon: the layer PASS 282.72s, the worker-node
layer PASS 310.01s, cleanup honored, no orphans (the two clusters
the same gates always build — the repinned operator rolled out and
the pools counted on both). The StackRox consumer proof — the gate
that surfaced the dead pin — re-runs on the repinned tree with the
install-order round below; its number lands in that round's §7
record. One round-hygiene note beside the gates: the 12-11 diagnosis
round's uncommitted investigation tool
(`test/integration/profile_informer_repro_test.go`, a fixed-prefix,
no-cleanup repro the ledger's "reverted" missed because it was never
tracked) was deleted — it broke gofmt and would have joined the
integration suite as a live test.


**The 2026-12-14 operator-binary re-scan** — the same module set, a
moved database. The binary reports mod
`github.com/openshift/machine-config-operator
v0.0.1-0.20261211232248-e9c9c326bb33+dirty`, go1.26.10 (Red Hat
1.26.10-1.el9_8, `X:strictfipsruntime`) — the recorded toolchain and
module set verbatim (x/net v0.62.0, otel v1.44.0, grpc v1.82.2,
docker v28.5.2 `// indirect`, distribution v2.8.3+incompatible).
Seventeen symbol findings, not the 12-11 scan's eighteen: the module
surface is unchanged, and the one delta is GO-2026-7038 no longer
reported — the database moved, not the binary. Every remaining
finding carries its recorded triage verbatim: the docker import-graph
-negative class (GO-2026-7067, -5746, -5668, -5617, -4887, -4883,
all daemon-side symbols, no daemon in the operator), the x/net
symbol-presence pair (GO-2026-7052, -7051), the Red Hat go1.26.10
stdlib DoS class (GO-2026-7049, -7039, -7037, -6859 — the fixes land
in go1.26.11/12, which upstream picks up at its next publish), the
otel pair (GO-2026-6975, -6974), the distribution digest advisory
(GO-2026-6778), and the grpc pair (GO-2026-6441, -6348). The
stripped-binary caveat stands: a binary scan matches symbol presence,
not call paths.

Gates (2026-12-14, the repinned tree): the hermetic suite fresh
(`-count=1`, umask 022, zero failures — the render's byte-identity,
the sources' pin-table match, and the fixture's list-digest assertion
included); `go vet` clean plain and integration-tagged;
golangci-lint 0 issues; gofmt clean; `git diff --check` clean;
`make check-pins` exit 0 with the machine-config entry current (the
live report: the 8 pinned manifests hash to the table, the
release-5.2 branch serves byte-identical bytes, both pinned tags
resolve to both pinned digests). The live gates run with the
consumer-proof round below: the two machine-config layer gates and
the StackRox consumer proof together prove the repinned image on two
fresh full-profile clusters (their numbers in the round's closing
record). One round-hygiene note beside the gates: the 12-11
diagnosis round's uncommitted investigation tool
(`test/integration/profile_informer_repro_test.go`, a fixed-prefix,
no-cleanup repro the ledger's "reverted" missed because it was never
tracked) was deleted — it broke gofmt and would have joined the
integration suite as a live test.

## 16. Daemon-preflight narrowing — design record

The §7 roadmap item as built. The problem it solves: the preflight
the test-hygiene round added (§9, 2026-12-10) failed closed on ANY
container under kind-ocp's name families and on a reclaimable store
over 16 GiB. That is the right contract on a dedicated daemon and
the wrong one on the fat shared daemon this machine actually runs:
the gate cannot tell its own leftovers from another engineer's live
clusters — both match the family — so it blocks the owner's own
kind-ocp work whenever any round, or any other kind-ocp consumer,
holds containers on the same daemon; and its store ceiling trips on
a reclaimable store that is, on a shared daemon, mostly other
users' data the suite cannot attribute or safely remedy. The owner
decision (2026-12-14, recorded in the ledger): kind-ocp must stay
usable on shared machines. The refuted profile-loss diagnosis (§9's
correction, same day) supplied the missing check at the same time:
the daemon-side checks stayed green while a 100%-full HOST disk
wedged Central's postgres — the daemon-reclaimable gate cannot see
host-disk pressure — so the host-disk free-space warning (advisory,
16 GiB floor, the only calibrated green point) rides this round,
exactly as the correction queued it.

### The run token

A fresh random 8-byte token per test binary, embedded in every
prefix this binary draws (`kindocp-it-<runToken>-<testHex>`; the
per-test part keeps its 4 random bytes), matched — and only matched
— by the orphan check. Per-test prefixes are unknowable at
preflight time, so the run needs the binary-wide identity; fresh
random per binary is what makes the same-token refusal attributable:
the preflight runs before this binary creates anything, so a
same-family match implies a shared token — an earlier invocation of
the same command, or a concurrent run sharing the override.
Deterministic tokens (host, uid, checkout derived) are rejected by
design: they would re-block parallel local rounds, the exact
shared-machine failure this round retires. `KIND_OCP_IT_RUN_TOKEN`
overrides the token without source edits — the preflight-proof
shape, and the deliberate-rerun shape for a crashed invocation. The
preflight logs this run's family once per binary, so an operator
reading a shared daemon can attribute which containers are this
run's. kind accepts the longer cluster names (proved live, 38-char
cluster name, 52-char container name).

### What still fails, what only warns

Fail-closed, unchanged in shape: a leftover under this run's own
family (any state), and a `docker ps` that errors or wedges past the
bound — a gate that cannot list containers guesses about nothing.
Warn-only: foreign kind-ocp containers (the CLI default family and
other suites' kindocp-it tokens — named, with this run's family, so
the operator can attribute), a store over the 16 GiB ceiling or
unreadable (`docker system df` error, timeout, unparseable rows —
the warning keeps the ownership-safe remedy verbatim), and host-disk
free space under the 16 GiB floor (or an unreadable source) on the
filesystems holding `/` and the state-root tmpdir — one filesystem
checked under two paths warns once. The short-circuit is kept: a
refusal consults nothing else, and its docker call log stays exactly
`ps -a --format {{.Names}}`; the once-per-binary structure, the 30 s
query bound, and the pipe grace are unchanged. The refusal text
keeps the recorded-incident remedy (the creating run's Docker
context, explicit verified `--prefix`/`--state-root`, the
prefix-wide blast radius, the dedicated-daemon offer) and drops only
the family-wide-matching claims that are now false — the matched
name now carries the creating run's exact prefix.

### The incidents, retold

The 2026-12-09 incident (four orphans from a pin-death run holding
~6-7 of the 7.65 GiB daemon, starving the next suite's
peak-memory tests) and the 2026-12-10 one (64.34 GB reclaimable
stretching a 1-second build to 10m04s) are what the gate was built
on; under the new semantics they mean this. The 12-09 shape as it
actually happened — orphans from a DIFFERENT crashed run — now
warns, because on a shared daemon it is indistinguishable from a
live foreign run; the refusal covers it only when tokens collide
(the override's proof shape, or a deliberate rerun). Daemon memory
contention is therefore no longer preflight-blocked: a round that
starves beside foreign clusters fails at its own tests, not at a
gate that could not attribute the memory. The 12-10 store evidence
stays, demoted to advice with its remedy intact — the thrashing it
records is real, but on a shared daemon the store is not this
suite's to refuse over.

### The accepted trade-off

Cross-run orphans warn, never fail — the explicit consequence of
the shared-machine rationale: a name match proves nothing about
ownership, and refusing would re-create the blocking the owner
retired. The same-token refusal is the attributable invariant, and
its near-unreachability with fresh tokens (2^-64 collision) is by
design: it exists for the proof, for deliberate reruns, and as the
record that the 12-09 cost stays covered where ownership IS
provable. Non-goals held: no CLI delete/cleanup semantics change,
no round-cleanup discipline change (the t.Cleanup registrations are
untouched), the `df` check stays (advisory), no `.github/`/CI or
StackRox/CO changes, once-per-binary structure stays. §9's
test-hygiene record describes the preflight as family-wide; that
description is superseded by this record, not rewritten — history
stays. Gates and live proofs: the roadmap item's Delivered
paragraph above.

## 17. Released-payload pins — design record

The §7 roadmap item as scoped (run_00mxn9n0al, 2026-12-14). The
problem: the service-ca and machine-config layers pin origin CI tag
digests on the unreleased release-5.2 stream, and upstream
garbage-collects them — four same-tag GCs in one week, each one
killing creates between daily check-pins runs. The owner's 2026-12-11
ruling: pin released versions only — no CI builds, no CI-build
mirroring. The fix's shape: both layers' operator pins come from a
released payload — stable-5.0's 5.0.4, the same payload the
openshift/api CRDs already render from — so pinned digests are
immutable release digests that do not vanish.

### The verified facts (all probed live)

1. stable-5.0's newest payload is 5.0.4,
   `quay.io/openshift-release-dev/ocp-release@sha256:561d781f…`,
   anonymously pullable (200). The graph also carries 5.0.0, 5.0.1,
   5.0.3.
2. Its imageReferences map all three components to public commits,
   with images in `quay.io/openshift-release-dev/ocp-v5.0-art-dev`:
   service-ca-operator ed872ba1 → sha256:0d52a930…,
   machine-config-operator aa5d2b3b → sha256:c77801f7…,
   kube-rbac-proxy 14b6905a → sha256:c3a8b314…. Both operator
   commits are public on github.com/openshift, both render sets exist
   at those commits, and the payload's own release-manifests carry
   the components' rendered manifests (the re-render cross-check).
3. ocp-v5.0-art-dev DENIES anonymous pulls: the anonymous token
   carries `actions: []`, and the manifest read returns 401 before
   and after the handshake. kind nodes pull anonymously (the
   machine-config layer's pull-secret fixture is an empty
   dockerconfigjson), so the payload digests cannot be the deployed
   images as-is.
4. The OKD fallback is exhausted: every OKD channel probed (four
   channels, the origin release-controller graph, okd-content) is
   empty or 4.10/4.15-era.
5. The interim origin CI pins are alive today (MCO fadba34d,
   service-ca af43e397, kube-rbac-proxy bb7c6fbf, all 200): the round
   is preventive, not an outage. Until the re-pin lands, the
   maintenance.md origin-CI procedure is the emergency path if an
   interim pin dies.

### The one open decision — the STOP

The constraint set {pin released payload digests, kind nodes pull
anonymously, no CI-build mirroring} is satisfiable only if the
payload component images are served somewhere anonymous pulls can
read. The branches:

- **(a) Project-controlled public mirror serving the payload digests
  unchanged.** A digest-preserving copy (skopeo/crane copy) keeps the
  manifest digest, so the pinned digest remains the payload's
  immutable release digest. Owner actions: create the public repo,
  pull the three digests with an authenticated read of
  ocp-v5.0-art-dev (requires Red Hat registry access — if the owner
  cannot read that repo even authenticated, this branch dies too),
  push, set retention, name the repo. Adopting (a) revises the
  recorded reading of the 12-11 ruling ("rules out the
  mirror-registry option" — a ruling that targeted CI builds). That
  revision is the owner's to confirm; this round must not make it by
  inference.
- **(b) Keep origin CI images.** Contradicts "no CI builds";
  rejected by the objective's own words, listed for completeness.
- **(c) Land only the branch-independent work and park the re-pin.**
  Contradicts the re-affirmed goal, but keeps every deliverable that
  does not depend on the decision.

**STOP rule (the re-pin increment's FIRST action, before any other
work): confirm the branch.** Under (a) the confirmation must name the
mirror repository, and the round probes it anonymously for all three
payload digests. If the branch is unconfirmed, or the mirror does not
exist and serve all three digests to anonymous pulls, the round
reports blocked with the decision request. Never work around: no
CI-build images, no pull secrets, no silent substitution, no partial
work. If the owner confirms (b) or (c), the re-pin does not run and
the round ends after the docs record.

Decision (2026-12-15, owner — branch (d), a fourth option the
original analysis missed). Pin the OKD/SCOS stable stream:
`updates.okd.io` stable-5.0, newest 5.0.0-okd-scos.10
(`scos-release@sha256:5832475a…`), components anonymously pullable
from `quay.io/okd/scos-content` (service-ca `sha256:e830d67b…`, MCO
`sha256:8726f93d…`, kube-rbac-proxy `sha256:31494a07…`), built from
the same source commits as the OCP 5.0.4 payload. The 12-11 ruling's
substance holds — released stream, no CI builds, no mirroring — but
its recorded reading widens from "OCP payload digests" to "released
digests from a Cincinnati-served release stream". Rationale: the
origin-CI pins in place today are ALREADY CentOS Stream 10 bytes
(same glibc, same Go toolchain, byte-identical crypto/CA NEVRAs —
impact study), so SCOS trades unstable CI bytes for released bytes
of the same distro; the RHEL-bytes option was never actually in
play. Evidence: /tmp/opencode/{stable-digest-options,
scos-vs-rhel-impact,build-our-own-study}.md and the adversarial sol
review /tmp/opencode/sol-okd-review.md (PROCEED, conditions: bind
deployed digests to the verified payload, triage the govulncheck
regressions in the exact binaries, prove the retained brancz proxy
on a fresh anonymous cluster — all are the round's normal gates).
Self-build stays the documented fallback: trial builds from the
exact payload commits succeeded (two-line base substitutions,
~70 min total).

The structural correction to the original objective: its suggested
service-ca-then-MCO order cannot gate green separately, so the re-pin
is ONE coupled increment covering both layers — payload.Version is
shared, the 5.2 MCO refuses an images.json or os-image ConfigMap
whose version differs from its own, and the 5.0.4 service-ca operator
blocks until a FeatureGate status entry matches its version. A
staggered move leaves one layer's live gate red between increments.
The "smaller render set first" order survives as the work order
inside the increment (service-ca's render set first, then the MCO's
eight manifests).

### What increment 1 landed (2026-12-14)

- internal/payload records the tracked identity: TrackedChannel
  (stable-5.0), TrackedVersion (5.0.4), TrackedPayload (the
  digest-pinned ocp-release image). Version stays 5.2.0 — the
  tracked payload is the provenance source the re-pin derives from;
  Version is the emulated release the layers deploy, and it moves
  only with the re-pin.
- check-pins' payload-provenance entry: resolves the tracked channel
  through the existing Cincinnati machinery, reads
  release-manifests/image-references out of the payload layer, and
  asserts exactly one tag per tracked source location with a full
  40-hex commit and a digest-addressed image (zero or several
  matches is unknown, never a guess). Current names the channel,
  version, payload digest, and all three components; a newer payload
  drifts (advisory) naming the same for the new payload — the bump
  signal.
- The digest-existence gate (review P1-1): every registry image
  digest pinned under internal/ resolves by digest against its
  registry in the same run — 21 pins across quay.io, ghcr.io, and
  docker.io (registry-1.docker.io API, auth.docker.io handshake).
  The states are distinct: resolvable (200, proven a manifest),
  missing (404 — fails the run), not-anonymously-pullable (401/403
  even with the anonymous token — fails the run), unreachable
  (network/5xx — unknown, advisory). The failing pin, its layer, and
  the failure mode appear on stderr and in the report. Live proof:
  exit 0 in 32 s, all 21 resolve, provenance current with fact 2's
  values. §9's exit-semantics description ("exits 0 on any complete
  report, non-zero only on structural failure") is superseded by
  this record, not rewritten — history stays.
- Boundaries the gate deliberately draws: only digest references
  (deployed or provenance) — the tag-provenance manifest-list digests
  (OperatorImageListDigest and kin) stay on the advisory same-tag
  checks' path, because nothing pulls them and a re-published tag
  already reports their deaths as drift; and internal/ only — the
  kind node image pin (config/defaults.go) keeps its own
  release-notes comparison. Two channel constants coexist
  deliberately: cincinnati.go's trackedStableChannel (the
  openshift/api comparison) and internal/payload's TrackedChannel
  (the provenance source) are both stable-5.0 today, each reported
  with the channel it consulted; when the re-pin moves the layers,
  TrackedChannel moves with them.

### What the OKD round's increment 1 landed (2026-12-15)

The §7 checklist item "OKD/SCOS stream as tracked provenance". All
facts below probed live from this machine the day of landing.

- The tracked-payload provenance walk moved to the OKD stream. Its
  graph resolves at `https://updates.okd.io/api/updates/graph?channel=stable-5.0`
  (the OCP-style path 404s on that host — a second endpoint constant,
  not a host swap); `updates.okd.io` entered the host allowlist
  beside api.openshift.com, which the openshift/api CRD check keeps
  (that check and its OCP graph are unchanged — settled decision). The
  payload validates as `quay.io/okd/scos-release@sha256:<64 hex>` and
  reads through `quay.io/v2/okd/scos-release` (blob reads redirect to
  CDN hosts the existing `*.quay.io` entry covers). The report names
  the endpoint and channel it consulted.
- The OKD version grammar: `X.Y.Z-okd-scos.N` only. Nodes outside the
  grammar are skipped; selection filters to the tracked minor derived
  from TrackedVersion; the suffix orders numerically (.9 < .10 — both
  exist in the live graph); one version string carrying two different
  payloads is unknown. The live traps are real: today's stable-5.0
  graph carries 11 nodes including a 4.22.0-okd-scos.10 mixed into the
  channel, and the plain-X.Y.Z regex the OCP walk uses matches zero
  OKD nodes — the parser work was mandatory, not optional. The
  recorded live graph is committed as
  tools/check-pins/testdata/okd-stable-5.0-graph.json and the parser
  and binding tests run against it (mutations of the recording pin
  the ordering, minor-filter, and duplicate-refusal rules); the walk
  fixtures re-render the recording with the tracked node's payload
  re-addressed to digest-self-consistent fixture bytes, since no
  fixture body can hash to a real payload digest.
- internal/payload's tracked identity moved: TrackedVersion
  "5.0.0-okd-scos.10", TrackedPayload
  `quay.io/okd/scos-release@sha256:5832475ad52f…0aaf`, TrackedChannel
  stays "stable-5.0". Version stays 5.2.0 — it moves only with the
  coupled re-pin. The newer-payload detector now watches the OKD
  stream: a newer node (a future .11) drifts advisively naming the
  new payload and its components — the bump signal; nothing
  auto-promotes. The tracked payload's image-references, verified
  live: service-ca-operator ed872ba1 → scos-content@sha256:e830d67b…,
  machine-config-operator aa5d2b3b → sha256:8726f93d…, kube-rbac-proxy
  14b6905a → sha256:31494a07… — the same source commits as the OCP
  5.0.4 payload, and the scos-content digests are single-arch docker
  manifests that serve anonymous pulls (so a future re-pin deploys
  exactly the payload component digests — no platform-manifest split).
- The deployed-image binding entry (sol condition 1) carries the
  whole chain in one anonymous walk: the OKD graph names the tracked
  version's node, the node's payload digest resolves at the registry,
  that payload's image-references name the component digests, and
  those are compared against the layers' deployed OperatorImage pins
  by digest. While the origin-CI pins stand it drifts advisively with
  both digests named per layer — the re-pin-pending state — and it
  reads only the tracked version's own node (not the channel's
  newest), so a newer release cannot flip it: provenance drift stays
  the bump signal, binding drift stays re-pin-pending. kube-rbac-proxy
  stays in the image-references read as the sidecar re-decision's
  evidence and is deliberately unbound to the deployed brancz pin.
- The moved TrackedPayload rides the digest-existence gate unchanged:
  missing or not-anonymously-pullable fails the run.
- Live gate (2026-12-15): `make check-pins` exits 0 — 28 entries, the
  provenance entry current naming stable-5.0 on updates.okd.io,
  5.0.0-okd-scos.10, the tracked digest, and all three components;
  the binding entry drifted advisively naming both layers (deployed
  af43e397…/fadba34d… vs payload e830d67b…/8726f93d…); zero missing,
  zero unpullable. The two other drifted entries are pre-existing
  advisory drift (the CO-proof dev feed, a newer Strimzi release).
  Gates: full unit suite green, vet clean, lint 0 issues.

### What the OKD round's increment 2 landed (2026-12-15)

The coupled re-pin itself — the §7 item "The coupled service-ca +
machine-config re-pin (§17 branch (d))". All facts below probed live
from this machine the day of landing; the scan artifacts live under
/tmp/opencode/scan-increment2/.

**The re-pin.** Both layers' operator pins moved onto the tracked
payload's components, and internal/payload's Version moved with them:
service-ca OperatorCommit ed872ba1… with OperatorImage
`quay.io/okd/scos-content@sha256:e830d67b…`; machine-config
OperatorCommit aa5d2b3b… with OperatorImage
`quay.io/okd/scos-content@sha256:8726f93d…`; Version
"5.0.0-okd-scos.10" — the tracked payload's own version string, now
equal to TrackedVersion by construction. The version-matched surfaces
all ride the one constant and compare by string equality in the
operators' own code (verified at the pinned commits: the MCO's
`optr.vStore.Get("operator")` is `--payload-version` verbatim and its
images.json/os-image ConfigMap reads refuse a mismatched releaseVersion;
the service-ca operator's FeatureGate accessor derives its desired
version from the ClusterVersion status the layer writes, because the
upstream OPERATOR_IMAGE_VERSION env stays the "0.0.1-snapshot"
placeholder). The service-ca render set was byte-identical at the new
commit — all 13 sources and SourceDigests unchanged — so only the
header and the two pinned image refs changed in its asset. The MCO
render set changed in three of eight sources: the images.json dropped
`frrK8sImage` and `kubeVipImage` and renamed the haproxy placeholder
tag (`haproxy-router-haproxy32` → `haproxy-router`), the Deployment
lost the readOnlyRootFilesystem securityContext and its memory request
moved 180Mi → 50Mi, and the ClusterOperator status stub shrank — all
anchor shapes held, and the render's rewrites shrank to match (two
fewer on-prem empties, one placeholder tag renamed). The Deployment's
lost readOnlyRootFilesystem is an accepted posture change, recorded
as such: the operator container now runs with a writable root
filesystem — upstream-faithful bytes were the re-pin's contract, the
render does not restore what upstream dropped, and the operator is a
cluster-admin workload on a disposable cluster (the drop was
reviewed with the security gate, which found no compensating
exposure). ParseGeneric
verified against the MCO's vendored apimachinery at the pinned commit:
"5.0.0-okd-scos.10" parses (5.0.0) where the boot-image skew
comparisons need it.

**The FeatureGate table re-derived.** The union of gates the two
deployed operators query at their Default-feature-set state, read
from the pinned commits' own code and vendored openshift/api:
service-ca queries two (ShortCertRotation, ConfigurablePKI — the
5.2 line's TLSGroupPreferences observer does not exist at ed872ba1);
the MCO queries ten (every `Enabled(features.…)` in its pkg/ and
cmd/: AdditionalStorageConfig, BootImageSkewEnforcement,
ConfigurablePKI, CRIOCredentialProviderConfig,
ImageModeStatusReporting, IrreconcilableMachineConfig,
ManagedBootImagesCPMS, NoRegistryClusterInstall, OSStreams,
SigstoreImageVerification). Eleven gates, one overlap. Seven enabled
at Default per the vendored declarations (the old table's four plus
BootImageSkewEnforcement, NoRegistryClusterInstall,
SigstoreImageVerification), four disabled (ConfigurablePKI,
ImageModeStatusReporting, ShortCertRotation — and OSStreams, the one
recorded deviation: Default-enabled upstream, disabled here because
its only readers are the osimagestream informers that this very
registration gates off, and the openshift-api-crds layer installs no
osimagestreams CRD). The old table's BGP/CAPI/Gomaxprocs/TLS entries
left with the 5.2 commit's code that queried them; the tests pin the
new counts.

**kube-rbac-proxy: keep brancz v0.23.1 — the recorded decision.**
The SCOS payload's kube-rbac-proxy component (14b6905a…,
scos-content@sha256:31494a07…) vendors the same vulnerable x/net
v0.58.0 the origin image did — the source vintage, not the registry,
carries the pre-auth HTTP/2 finding set
(GO-2026-6603/6610/6611/6612/6617), reachable in the proxy's shape
(h2 terminated on the metrics port, auth in the handler). Moving the
sidecar onto the payload component would restore a triaged reachable
regression with no compensating gain (116 MB vs 17.9 MB). The brancz
v0.23.1 binary ships x/net v0.61.0 — the fixed set (re-verified in
this round's scan). The reason is recorded in the provenance
(machineconfig/pins.go) and the binding entry reads the payload's
kbrp component as the decision's evidence, deliberately unbound.

**The executable scans (sol condition 2), exact deployed digests.**
Toolchains first: all three SCOS binaries carry go1.26.10 (Red Hat
1.26.10-1.el9_8) — the same toolchain the origin images carried, so
the stdlib halves of the advisories are unchanged from before; kbrp
brancz carries go1.27.3. Binary-mode govulncheck: service-ca SCOS 20
findings (origin 9), MCO operator 26 / controller 30 / daemon 30 /
server 23 (origin 17/18), kbrp 12 (unchanged pin, x/net v0.61.0 —
the five-finding set absent). The delta is the older module vintage
of the 5.0 source, triaged per-binary against the deployed shape:

- The five-finding set (6603/6610/6611/6612/6617): the server-side
  members are unreachable — the service-ca operator never enables h2
  (library-go ControllerCommandConfig defaults HTTP2 off; its
  apiserver serves through Serve(tls.NewListener), which never
  auto-configures h2), the MCO's own servers set empty TLSNextProto
  maps (pkg/server/api.go:349, pkg/controller/common/metrics.go:159),
  and the MCS is not deployed in this render (inert Service, no
  pods). GO-2026-6610 (the client-side h2 Transport framing bug —
  response smuggling when relaying h2 to a non-strict HTTP/1
  downstream) is not reachable: no component relays; the operators'
  h2 clients talk only to the cluster's own API server.
- The stdlib advisories new since the origin scans (7052/7051/7049/
  7039/7037 fixed go1.26.12; 6859 fixed go1.26.11): 7052 needs an
  httputil.ReverseProxy (none serves), 7051/5026 need IDNA
  processing of untrusted host names (the metrics/healthz servers
  parse none), 7049 needs an HTTPS proxy env the pods do not carry,
  7039/7037 need multipart parsing of untrusted input (none), 6859
  needs a MaxBytesReader handler (none — the standing triage).
- The otel set (6975/6974/6505/5158): the standing triage holds — no
  propagator, no TracerProvider, no exporter configured; otel
  reaches the binaries only through vendored component-base.
- The grpc advisories: 6441's vulnerable symbols are grpc's xDS
  RBAC filter builders (rbac.builder.ParseFilterConfig/
  ParseFilterConfigOverride) — present-but-unused in the operator,
  the controller, AND the daemon scans alike (grpc v1.82.1; the
  server, sco, and kbrp scans carry none of it); nothing configures
  an xDS server or client in any of them, and the daemon's CRI
  client — a unix-socket client to the node's own trusted runtime —
  never invokes xDS filter code, so the finding is dead code in all
  three, not a daemon-only CRI-client path; 6348/6443 reach the
  MCO binaries AND the service-ca operator, through vendored k8s.io/apiserver
  paths (the etcd3 storage and cacher code its library-go apiserver
  vendors) — the no-served-endpoint conclusion holds for both,
  because the sco's apiserver serves through Serve(tls.NewListener)
  and the MCO's own servers set empty TLSNextProto maps; 6061 is
  sco-ONLY (xDS RBAC engine and h2 transport server, grpc v1.79.3)
  — the MCO binaries already carry its fixed version (v1.82.1),
  and the sco's copy falls under the same no-served-endpoint
  triage; the Moby set (7067/4883/4887/5617/5668/5746)
  targets daemon-side features of a Moby the MCO does not run (the
  module reaches the binary through imagebuilder's parser);
  GO-2026-6778 targets the distribution registry client's pull
  verification, while the MCO vendors only the reference parser, and
  on this substrate baseOSContainerImage is empty — nothing pulls a
  layered OS image; the x/crypto/ssh set (6303/6354/6355) has no
  own-code import and no SSH endpoint in any operand.
- GO-2026-5932 is NOT part of that ssh set: it is the openpgp
  unmaintained-package advisory, and its only importer in the MCO's
  vendor tree is containers/image's signature mechanism
  (signature/mechanism_openpgp.go) — the same inert
  container-signature path 6778's registry-client finding sits in
  (nothing on this substrate verifies a container signature).
- GO-2026-6860/6866 (x/net html) appear in all four MCO binaries;
  the only importer is k8s.io/apimachinery's
  util/proxy/transport.go, and no component serves a reverse proxy
  that would parse untrusted HTML. kbrp carries the same pair
  through vendored paths, per its own triage below.
- GO-2026-6629 (x/text/secure/precis panic, listed by binary-mode
  govulncheck in all four MCO binaries) is a scan artifact, not a
  deployed finding: the precis package is not vendored at
  aa5d2b3b (vendor/modules.txt carries x/text/secure/bidirule
  only), and zero precis symbols exist in the deployed binaries'
  function tables — govulncheck's module-level x/text match lists
  symbols the stripped binaries cannot contain.
- GO-2026-5970 (x/text norm infinite loop, the sco binary): norm is
  present, but its only runtime importers at ed872ba1 are
  x/net/idna and x/text/cases — the same no-untrusted-hostname
  reasoning as 7051/5026 (the operator dials cluster-internal names
  from in-cluster config).
- kbrp's 12 findings are the classes §15 already triaged for this
  pin (stdlib 7052/7051/7049/7039/7038/7037 on go1.27.3, otel
  6975/6974, html 6866/6860 through vendored paths, 6859, openpgp
  module-level 5932): no new reachable class, x/net v0.61.0 holds.

The binary-mode caveat stands: a stripped-binary scan cannot prove
symbol-level reachability the way a source scan can, which is why the
reasoning is recorded with the scan and re-done at every repin.

**The fresh-cluster proof (sol condition 3).** TestMachineConfigLayer
(full profile, fresh kind cluster, anonymous pulls — no pull secret)
PASS in 258.75s on this amd64 host: the service-ca operator and
operand Running at
scos-content@sha256:e830d67b… within 13s of apply, ClusterOperator
Available=True; the MCO Deployment applied at
scos-content@sha256:8726f93d…, the daemon pod reporting `Version:
26bfcc90 (aa5d2b3b4a7c359c49b701a271b2acca44a1edf7)` — the exact
pinned commit — with `kube-rbac-proxy=ready` (the brancz sidecar
Running beside it); both built-in pools managed with rendered configs
generated by exactly the pinned controller (rendered-master-88d1…,
rendered-worker-7314…, 4 sources each); every registered layer's
verify check PASS including layer:machine-config and layer:service-ca
(the sidecar image comparison and the cert-injection contract). The
daemon's `failed to re-exec: permission denied` termination on kind's
Ubuntu-container node is the recorded substrate limit, byte-identical
to the origin-pin run's (§15) — the MCS stays Pending for the same
recorded reason.

**check-pins coherence (sol condition 3, continued).** The origin-CI
halves retired with the CI pins: both layers' branch-head staleness
comparisons and the origin operator tag re-reads are gone (no entry
describes a stream a deployed pin no longer comes from), the retired
constants (OperatorBranch, OperatorImageTag,
OperatorImageListDigest) left the layers' pins.go, and the two origin
manifest-list fixtures left testdata — the brancz sidecar's tag check
is the one tag-based comparison left, because the sidecar is the one
pin that still comes from a tag. The staleness signal is now the
provenance entry's newer-payload detector; the digest authority is
the binding entry, hardened in this increment with both approvers'
P2s: the graph's node for the tracked version is cross-checked
against the RECORDED payload identity (a mismatch is unknown, never a
comparison — binding-current provably means bound to the recorded
payload), and the components are looked up by their literal
source-location strings, not table position. The scos-content
deployed digests ride the digest-existence gate unchanged (it reads
the layers' OperatorImage constants), and the fixtures re-recorded:
live `make check-pins` exits 0 — 28 entries, 17 current, 2 drifted
(both pre-existing: the CO-proof dev feed, a newer Strimzi release),
0 missing, 0 not-anonymously-pullable, 0 unknown; the provenance
entry current naming stable-5.0 on updates.okd.io and all three
components; the binding entry current — the deployed digests are the
recorded payload's components; all 21 pinned image digests resolve
anonymously.

**Limits and trust basis.** The scos-content digests are
linux/amd64 single-arch manifests: native on this machine and the
CI runners (the amd64-only limit is the status quo the impact study
recorded — under binfmt emulation on arm64 hosts, as before). The
trust basis is the OKD publishing pipeline itself — the
updates.okd.io graph, the quay.io/okd registries, and the payload's
own image-references — probed anonymously and bound by digest; no
signature chain exists to verify (the sol review's condition 3
recorded that gap for the owner). Digest integrity is bound, publisher
identity is trusted-but-recorded. The self-build fallback
(trial-proven, /tmp/opencode/build-our-own-study.md) stays the
documented emergency path if the SCOS stream ever GCs a pinned digest
or stalls; recording it in docs/maintenance.md is the next increment's
work, together with the bump-procedure rewrite for the OKD stream
(the origin-CI interim-pin procedure there is superseded by this
record until then).

### What the OKD round's increment 3 landed (2026-12-15)

The docs record — the round's last §7 item. Everything below was
probed or run the day of landing.

- **maintenance.md**: both operator layers' bump procedures
  rewritten for the OKD stream — a bump starts from the
  newer-payload detector's report, moves internal/payload's tracked
  identity and Version together, and re-derives every layer pin from
  the new payload's image-references; the executable-scan procedure
  and its §17 record destination are now part of both bullets; the
  kbrp sidecar's re-decision rule (evidence, never default) is
  written down where the pins' comments point. The origin-CI
  interim-pin procedure retired with the constants it described
  (OperatorBranch, OperatorImageTag, era-tag re-probes, the
  manifest-list fixture re-record — none exist anymore). The
  self-build fallback is recorded as the emergency path: the named
  owner decision it requires, the trial-proven mechanics (public
  vendored commits; CI-registry FROM lines substituted with
  docker.io/library/golang and quay.io/centos/centos:stream10; the
  MCO builder's one added apt line; GHCR hosting; the label-based
  provenance check that replaces the payload binding), and the
  honest one-time and recurring cost. The gate's "missing" failure
  mode now points at it.
- **reference.md**: both layers' entries name the OKD source and
  5.0.0-okd-scos.10 with the digest chain (graph → scos-release
  payload → image-references → the deployed scos-content digests)
  and the kbrp exception. The machine-config row was ADDED to the
  layer table — a pre-existing gap this increment closed: the
  registry's eighth layer (builtin order: …service-ca,
  machine-config, route-shim…) was missing from the table entirely,
  so reference.md documented nine of ten layers. The row states what
  the layer applies and what verify checks, the dependency text
  gains machine-config's prerequisites (openshift-api-crds,
  node-labels, service-ca), and the scope note now says the daemon
  never manages a kind node instead of reading as if no
  machine-config layer existed.
- **The gate-folded cleanups (both approvers' P3s)**: the dead
  commitBound machinery is gone (quaypins.go's field, its branch,
  and the origin-CI fix text — the brancz sidecar's fix text is
  unconditional and names the maintenance procedure); the
  Version == TrackedVersion invariant has its unit pin
  (internal/payload's first test file — a bump moving one constant
  without the other now fails `make test`, not only the live
  binding entry); binding.go's three lookups share named constants
  with the provenance table (cincinnati.go), so a table edit can no
  longer leave the binding reading zero-value components.
- **The scan record completed (the security gate's required
  items)**: 6629 and 5970 triage lines, the 5932 openpgp split from
  the ssh set, the grpc set's sco reach through vendored
  k8s.io/apiserver paths, the 6860/6866 MCO importer named — all
  folded into the increment-2 record above, re-verified against the
  scan outputs and the pinned commits' vendor trees before writing.
  The verify gate afterwards caught two placement errors the grpc
  rewrite had introduced — 6441 listed daemon-only (its xDS RBAC
  filter builders sit present-but-unused in the operator,
  controller, and daemon alike) and 6061 listed as reaching the MCO
  binaries (it is sco-only; the MCO binaries carry its fixed grpc)
  — and a follow-up commit corrected the increment-2 record to
  match the scans. The readOnlyRootFilesystem drop is recorded as
  an accepted posture change, not just a byte delta.
- **Live gates**: `make check-pins` exits 0 — 28 entries, 17
  current, 2 drifted (the pre-existing advisory pair: the CO-proof
  dev feed, a newer Strimzi release), 0 missing, 0
  not-anonymously-pullable, 0 unknown in this run (the
  api.github.com rate-limit unknowns of the prior runs did not
  recur), 9 excluded; the provenance and binding entries current;
  all 21 pinned image digests resolve anonymously. gofmt clean, vet
  clean, the full unit suite green, lint 0 issues.
- **Hygiene**: the stray `trusting_joliot` container and the
  selfbuild study image left the shared daemon (the parallel
  CI-investigation round's containers were not touched); the round's
  /tmp bulk was cleaned — the extracted scan roots, the
  reachability-probe source trees and tarballs, and the self-build
  trees (the three working Dockerfiles are preserved under
  /tmp/opencode/selfbuild-dockerfiles/, the govulncheck outputs stay
  under /tmp/opencode/scan-increment2/, both ephemeral by nature:
  the durable record is this section and maintenance.md).

### Pending authorized-session edit

The pins-stale workflow's header comment still describes the old
advisory-only exit semantics; the objective authorized the
comment-only update, but the workflow-session guard refuses edits
under the workflows directory (the staged-move discipline, §8's
precedent). The exact replacement — a normal session applies it
verbatim, and the workflow contract test stays green (it pins no
comment text):

    # Pins-staleness CI (PLAN.md §7, design record §9): a daily,
    # advisory-about-drift, check-only job that compares every pinned
    # external input against its upstream source and prints the drift
    # report into this job's log. Drift never fails the run. One thing
    # besides structural failure does: a pinned image digest that no
    # longer resolves at its registry — missing, or not anonymously
    # pullable — because every create using it fails at rollout
    # (docs/maintenance.md, "Pins-staleness job").

(The same edit retires the header's stale "weekly" — the schedule has
been daily since 2026-12-10.) maintenance.md and the Makefile's
check-pins comment already describe the new semantics.
