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
| CI cadence | lint + unit + integration (create + verify + CO proof, ~10–20 min, one runner) on every PR, plus `workflow_dispatch` and a nightly schedule on the default branch | shift-left: full test signal on every PR; nightly determinism signal for the pinned external inputs |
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
  `configmapRegistryImage`; a non-default OLM version must carry its
  own reviewed digests (`crdManifestsDigest`/`olmManifestsDigest`
  settings) or the settings are refused — no fetch is trusted
  unverified.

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
alone proves nothing, so reuse is rejected and recovery is delete
(`--recover`) and re-create. `delete` removes every
kind cluster whose name has the exact generated shape
`<prefix>-<positive integer>` — queried from the provisioner, not from
state, and independent of the current count, so leftovers from a larger
count go too while overlapping prefixes (`team` vs `team-dev-1`) and
foreign names are never touched — **and** deletes the whole per-prefix
state directory. Deletion is proof-required: a live cluster is removed
only when its state record exists and is bound to the live instance
(`record.InstanceID` equals the live kube-system UID, read through the
state-tree kubeconfig). Every matching cluster is proven before
anything is deleted — the run is all-or-nothing, so the wrong Docker
context or a same-named foreign cluster leaves both the cluster and
the local records intact, and one unproven candidate aborts the run
(wrapping `kindocp.ErrUnproven`) naming `--recover`, the opt-in flag
that removes every matching cluster without the proof — the recovery
path for interrupted creates, since a half-created cluster carries no
record and a run that died before the API answered leaves an unbound
one; the CLI prints the exact `--recover` command on the refusal.
Records whose clusters are already gone (removed outside kind-ocp)
are cleaned up with the tree — a run with nothing live and nothing
provable removes the tree alone. That closes the PoC's stale-state
bug: a `create` after `delete` starts from zero. Delete is
idempotent; absent clusters and absent state are not errors.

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
per run from charts.stackrox.io by pinned version, with the recorded
SHA-256 reported as a drift warning when upstream re-publishes the
version (digest enforcement dropped 2026-12-15: upstream re-publishes
tarballs under the same version, and the charts deploy tag-floating
images, so the digest never bounded the deployed bytes), before a
bounded, traversal-refusing extraction. Sensors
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
  bump procedure documented (README). The machine-config and service-ca
  operator images (and the MCO's kube-rbac-proxy sidecar) are overridable
  by config, digest-only; every other pin moves only through its
  documented bump procedure.
- kind library API instability → pinned version, thin `provider` boundary.
- Local-build webhook on create adds a docker build step →
  measured once and documented; if it proves fragile, the documented fallback
  is a digest-pinned third-party image with the patch logic tested by
  integration only (weaker webhook coverage than the fake-apiserver unit tests — avoid).
- CI cost of the CO proof → single job, label-gated on PRs, nightly (§2).
- macOS quirks (inotify, sysctl) → warnings, never failures.

## 7. Roadmap

One gated increment set per item; the round's scope writes a new item
from the objective, unchecked, with its acceptance criteria and
sub-increment checklist. Completed items collapse to a pointer — the
standing design lives in docs/design/, the change history in
docs/agent-worklog/ (rules: docs/README.md).

- [x] **Consumer GitHub Actions.** Done — design: docs/design/consumer-github-actions.md; history: docs/agent-worklog/consumer-github-actions.md.
- [x] **Released-payload pins — provenance, existence gate, newer-payload detector.** Done — design: docs/design/released-payload-pins.md; history: docs/agent-worklog/released-payload-pins.md.
- [x] **OKD/SCOS stream as tracked provenance (check-pins).** Done — design: docs/design/released-payload-pins.md; history: docs/agent-worklog/released-payload-pins.md.
- [x] **The coupled service-ca + machine-config re-pin (§17 branch (d)).** Done — design: docs/design/released-payload-pins.md; history: docs/agent-worklog/released-payload-pins.md.
- [x] **OKD-stream docs record.** Done — history: docs/agent-worklog/released-payload-pins.md (standing record: docs/maintenance.md).
- [x] **Pins-staleness CI job (check only).** Done — design: docs/design/pins-staleness-job.md; history: docs/agent-worklog/pins-staleness-job.md.
- [x] **Operator starter: Strimzi (Kafka).** Done — design: docs/design/strimzi-operator-starter.md; history: docs/agent-worklog/strimzi-operator-starter.md.
- [x] **Release binaries.** Done — design: docs/design/release-binaries.md; history: docs/agent-worklog/release-binaries.md.
- [x] **OpenShift deployment-mode enablement.** Done — design: docs/design/ocp-deployment-mode.md; history: docs/agent-worklog/ocp-deployment-mode.md.
- [x] **README rework: general value, CO-neutral defaults.** Done — design: docs/design/readme-rework.md; history: docs/agent-worklog/readme-rework.md.
- [x] **Service-serving-cert layer (reuse the real service-ca-operator).** Done — design: docs/design/service-serving-cert.md; history: docs/agent-worklog/service-serving-cert.md.
- [x] **Machine Config Operator layer (reuse the real MCO).** Done — design: docs/design/machine-config-operator.md; history: docs/agent-worklog/machine-config-operator.md.
- [x] **`list` JSON output.** Done — history: docs/agent-worklog/core-features.md.
- [x] **Fully parallel create.** Done — history: docs/agent-worklog/core-features.md.
- [x] **scc-admission watched-namespaces and CO-proof serving-cert fixes.** Done — history: docs/agent-worklog/core-features.md.
- [x] **openshift/api pin bump to the 5.x-era stable payload.** Done — history: docs/agent-worklog/core-features.md.
- [x] **Test hygiene: create-failure orphans, the monitoring poll, and daemon checks before heavy gates.** Done — history: docs/agent-worklog/test-hygiene.md.
- [x] **Pin drifts: the CO dev-feed repin and the StackRox chart pins.** Done — history: docs/agent-worklog/pin-drifts.md.
- [x] **StackRox proof: the compliance-profile never reports.** Done — history: docs/agent-worklog/stackrox-compliance-proof.md (the 2026-12-12 diagnosis was refuted 2026-12-14: root cause host-disk-full, not an upstream bug).
- [x] **Narrow the daemon preflight to this suite's own run.** Done — design: docs/design/daemon-preflight.md; history: docs/agent-worklog/daemon-preflight-narrowing.md.
- [x] **Delete proves ownership (review must-1, 2026-12-15 production-readiness round).** Done — standing design: §3.4; history: docs/agent-worklog/review-findings-hardening.md.
- [x] **Refuse OpenShift behavior the shim cannot provide (review must-2).** Done — history: docs/agent-worklog/review-findings-hardening.md.
- [x] **Validate the requested feature set before provisioning (review must-3).** Done — history: docs/agent-worklog/review-findings-hardening.md.
- [x] **Reproducible explicitly-selected inputs (review should-7).** Done — standing behavior: reference.md's Configuration; history: docs/agent-worklog/review-findings-hardening.md.
- [x] **Atomic record.json writes (review should-8).** Done — history: docs/agent-worklog/review-findings-hardening.md.
- [ ] **stackrox test portability (review should-10).** internal/verify/stackrox gets a TestMain wired to `testscratch.Main` (umask and TMPDIR chain), like the other testscratch packages; update testscratch's doc list. Production permission checks unchanged. Acceptance: `go test ./internal/verify/stackrox/` passes under umask 0002 with a non-sticky TMPDIR, observed.
- [ ] **README: one copyable, low-cost recipe first (review should-6).** Lead with one cluster, the smallest profile that yields a useful product assertion (must pass must-3's plan-time validation), the assertion, verify, and delete; link the multi-cluster recipe second. CAUTION: the README install block is pinned fail-closed by tools/release/install_test.go — re-run `go test ./tools/release/` after any README edit; never weaken the fail-closed behavior.
- [ ] **Land the review-findings hardening round on main (review must-1/2/3 + should-7/8).** The five gated commits on `origin/review-findings-fixes` (tip 566b2a9, based on d1809c1; gates passed there, history in the branch's `docs/agent-worklog/review-findings-hardening.md`) are main's to take: 2fca48f `delete` proves ownership, a9268e3 route-shim refuses `alternateBackends`, b985bf4 plan-time feature-set validation, 27cc801 reproducible explicitly-selected inputs, 566b2a9 atomic record.json writes. Land them as a MERGE of the branch into main — never a rebase: the gated commits stay byte-identical, and the branch tip stays a merge ancestor the parallel portab and recipe rounds (cut from 566b2a9) can merge onto cleanly. Expected conflicts, exactly three files: `docs/PLAN.md` (keep main's checked image-overrides item with its landed increments; add the branch's five checked review items and its two unchecked ones, should-10 and should-6, verbatim; keep this item), `internal/layers/machineconfig/machineconfig.go` and `internal/layers/serviceca/serviceca.go` (main's image-override increment changed nearby code; union both sides — the branch adds `ValidateSettings` and `Prerequisites`). Re-gate the merge result: `go test -count=1 ./...`, `make lint`, `go vet -tags integration ./test/integration/...`, plus one live minimal integration proof (`TestCreateDeleteLifecycleMinimal`) on the local daemon. Acceptance: main contains all five fixes and the branch's worklog; the review's acceptance cases hold through the branch's own tests (a wrong context or same-named foreign cluster leaves cluster and records intact; a weighted Route with `alternateBackends` is refused with a reason; a bad config makes zero provisioner calls; `install.sh --version ''` refused; a record is never partial JSON); gates green; main pushed. Non-goals: no behavior beyond the union of both sides; no full-suite re-gate — the nightly shift-left run covers the merge combination, the minimal proof covers the merge delta.

## 8. Consumer GitHub Actions — design record

Design record moved to docs/design/consumer-github-actions.md (2026-12-15 split; content unchanged — the §8 number is kept so
existing references resolve).

## 9. Pins-staleness CI job — design record

Design record moved to docs/design/pins-staleness-job.md (2026-12-15 split; content unchanged — the §9 number is kept so
existing references resolve).

- [x] **Per-layer image overrides through layer settings (review
  P0-2's escape hatch).** Consumers with restricted networks or their
  own registries cannot redirect the images the machine-config and
  service-ca layers run: until this item both layers took no settings
  — a `layers.machine-config:` or `layers.service-ca:` section was
  silently ignored, and the compiled pins were immovable. Add a
  digest-only `images:` map under both layers' settings
  (`machine-config`: `operator` and `kubeRbacProxy`; `service-ca`:
  `operator`), wired end to end: the applied manifests, the pre-pull,
  the synthetic ClusterVersion status, and every Verify image
  assertion derive the effective image — the override where
  configured, the compiled pin otherwise. Digest-only is deliberate
  policy (§3.2): a drifted tag fails silently while a dead digest
  fails loudly; a floating tag or a bare repository is a validation
  error naming the layer and key. Unknown keys under either section
  become validation errors (the monitoring empty-struct pattern,
  strict `DecodeSettings`); no shipped users exist, so no compat
  work. The default path is byte-identical: the committed assets,
  SourceDigests, and check-pins fixtures stay untouched, and the
  existing tests pass unchanged. The override is the consumer's
  trust decision: nothing scans an overridden executable (the
  maintenance.md scan discipline covers the compiled defaults), and
  the machine-config `kubeRbacProxy` override bypasses the recorded
  brancz security decision (§17) — documented in reference.md, never
  a silent knob. Non-goals: registry mirrors stay parked
  (~/ai/future-work/kind-ocp-airgap-mirrors.md); extending the
  override surface to the monitoring/olm/scc-admission builder images
  is a PO decision for a later round (those layers already expose
  their own overrides); no signature verification (P0-2's third
  "Do").

  Increment checklist (one gated increment per pass; this roadmap item
  is checked off only when every increment below has landed).

  - [x] 1. **Override mechanism + wiring.** Settings structs with
    digest-only validation (the scc-admission `builderImage`
    discipline, `digestRefPattern`, through the strict
    `DecodeSettings`), apply-time substitution into the decoded
    assets (anchored-count refusal, the render's own discipline;
    olm's apply-time arg rewrite is the in-repo precedent), the
    pre-pull, the ClusterVersion status write, and Verify deriving
    the effective image from `Env.Settings` — the subtle part: both
    layers' Verify today compares against the compiled constants.
    Hermetic tests per the round's AC-1..AC-4: decode refusals
    (tag/bare/short/uppercase/empty/unknown-key, each naming the
    layer and key), substitution surfaces and refusal on
    occurrence-count drift, and the two-sided verify proof (an
    overridden cluster passes Verify under the overriding
    configuration and fails under the default one, naming the
    drift). Docs per AC-5: reference.md's Configuration gains both
    layers' entries (digest-only rule, effective-image semantics,
    the consumer-trust note), the layer notes gain the sidecar
    override consequence, and §6's "overridable by config" claim
    becomes true.
  - [x] 2. **Integration proof of a real override.** Layer settings
    are global to a create run (ClusterOverride carries only `profile`
    and `workers`), so each proof is its own create with its own
    config, not a per-cluster override. Green path: a full-profile
    create under a `kubeRbacProxy` override (a functionally identical
    sidecar build, digest-pinned, anonymously pullable) rolls out
    green, both layers' Verify passes against the override
    configuration, and Verify under the default config fails naming
    the drift — the same-configuration consequence, live.
    Machine-config's `operator` key has no green fixture by
    construction: the layer's pinned-provenance bar refuses every
    other commit's rendered pool forever, so a 5.2-stream operator
    digest red-rollouts its own create — that red rollout IS the
    failure-path wiring proof: the override reaches the live
    Deployment, the failing error names it, and the test records the
    observed failure mode and the fixture's lifetime. Service-ca's
    `operator` key: the tried 5.2-stream digest rolled out green
    (observed live, 2026-12-15 — version coherence does not bind it
    on this substrate), so its proof is the green path's shape — the
    override drives a full create, the operator and operand
    Deployments carry it, and default-config Verify fails the drift
    alone naming both images; its failure-path error naming stays
    hermetic (the override note rides every Apply wait, unit-tested —
    the machine-config red proves the note mechanism live). The
    default-path integration suite stays green and `make check-pins`
    stays untouched.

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
