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
| Module path | `github.com/stackrox/kind-ocp` | final |
| License | Apache-2.0 | org standard |
| CI cadence | lint + unit + the integration core suite sharded across four runners, plus the two product proofs as their own parallel job, on every PR (per-test durations measured from hosted runs, 2026-12-16: core 63.7 m serial → four ~16 m shards, proofs ~15.5 m, lint-unit ~2 m; three wrapper jobs report the required contexts as the whole battery's verdict, expected ~19 m); `workflow_dispatch` and a nightly schedule on the default branch run every job, so the nightly still covers the full suite | shift-left: full test signal on every PR; every job's timeout-minutes sits strictly above its Go deadline (headroom pinned by an untagged contract test), so a hang reports the running test, never a deadline-killed red X; nightly determinism signal for the pinned external inputs |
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
internal/digestcheck/    the four-state digest resolution create's preflight and check-pins' existence gate share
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
confirmed, within the check. Layer names and pins use one safe
state-tree alphabet (`internal/safename`: lowercase ASCII letters and
digits with '-' inside, the shape of a layer name or a commit SHA),
enforced at `Registry.Register` and at the state store's `CacheDirFor`:
on a case-insensitive filesystem (macOS, a supported platform) two
identifiers differing only by case are one directory, so two layers or
pins would silently share cache files. kind-ocp refuses them instead
of renaming them — the identifier is also the registry and config key.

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
└── clusters/<name>/record.json    # name, context, profile, layers, node image, instance ID, control-plane container ID, creator version, created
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
`delete` goes one step further: it resolves the removable root once,
before deleting anything, holds the directory open, and compares that
handle with whatever sits at the pinned path before every tree read,
before every cluster deletion, and before the cleanup — a tree replaced
at the same path mid-delete, a root that went missing, and an ancestor
alias re-pointed are refusals, never a silent switch to whatever the
state root resolves to by then. The pre-deletion check re-verifies the
configured resolution too, so a tree swapped while the proof was
reading identities stops the run before any cluster is handed to the
provider — the refusal comes before the destructive handoff, not from
the cleanup after it. Delete itself writes nothing into the tree, so a
run whose state root never existed holds no tree and removes nothing. The `kubeconfig`
re-export hands back the path its post-export verification returned,
not the one resolved before it. `create` and `verify` bind their whole
per-cluster operation the same way, held handle aside (they publish
into the tree, so the pin is the resolved root plus a re-check): the
operation resolves the root once at its start, every record read,
record write, and kubeconfig publish below resolves through that pinned
root — never through the configured alias again — and every write first
re-checks that the configured state root still resolves to exactly the
pinned tree. A root that resolves elsewhere mid-operation — an ancestor
alias re-pointed after the record read, while the identity request is
in flight — refuses the write naming both trees, so bytes one tree's
record approved can never become another tree's cache, and a record
approved against one tree is never read from another.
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
boundary). Provider output reaches the cache through one gate, the
pinned-tree publish (`state.Tree.PublishKubeconfig`, §3.5): the source
must verify as a private,
caller-owned regular file, the destination is preflighted again, and
the bytes land by exclusive-create temp file and rename — `record.json`'s
shape, so a failed publish leaves the previous cache intact and a
reader never sees a partial file. `record.json` gets the same treatment
in both directions: a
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
(`--recover`) and re-create. The record also carries the cluster's
**control-plane container ID** (the Docker identity the runtime assigns
the control-plane node, which nothing the cluster serves can change):
create binds it together with the instance ID. On reuse the binding is
checked, never replaced: the identities the reuse check reads come
through the kubeconfig the live cluster exported (the provider's
reconcile staged it from the candidate outside the tree), so a matching
UID is data the candidate served — the recorded container is the only
independent binding to the Docker objects, and a live container that is
not the recorded one refuses the reuse instead of authorizing it. A
record that predates the binding is refused rather than silently
re-bound, for the same reason: only candidate-served data could vouch
for the container. A refused reuse writes nothing: the candidate's
kubeconfig is published into the cache only after both identities match
the record (§3.5), and the record itself is not rewritten before its
bindings are re-checked — so the cache keeps naming the endpoint the
empty-daemon probe below reads, and the records of a cluster that still
answers elsewhere cannot be erased behind a wrong-context refusal.
The
instance ID identifies the cluster's data; the container ID identifies
the Docker object — `delete` needs both (below), and so does the gate
`verify` publishes its staged kubeconfig through: the UID the checks
compare is data the candidate served through its own export, and a
same-named cluster restored from the same Kubernetes data can report
the recorded UID under a different control-plane container, so a bound
record whose live container is not the recorded one FAILs
`control-plane-container` and stops the cluster's remaining checks
before the cache is touched. A record predating the binding keeps the
UID-only check — verify can no more establish the container than
create can on reuse — but that check is a check, not authorization to
publish: its match is candidate-served data a same-named restore can
pass, so for such a record verify publishes the staged kubeconfig only
where no cache exists and never replaces one. An existing cache stays,
keeping the endpoint the empty-daemon probe below reads pointed where
the last approved publish left it. `delete` removes every
kind cluster whose name has the exact generated shape
`<prefix>-<positive integer>` — queried from the provisioner, not from
state, and independent of the current count, so leftovers from a larger
count go too while overlapping prefixes (`team` vs `team-dev-1`) and
foreign names are never touched — **and** deletes the whole per-prefix
state directory. Deletion is proof-required: a live cluster is removed
only when its state record exists and is bound to the live cluster
through both identities — the control-plane container the runtime
reports for the candidate on the selected daemon, and the live
kube-system UID, read through the
kubeconfig the provider exports for that candidate — the cluster the
provisioner would delete; the state-tree
kubeconfig is not the identity channel for candidates, because it can
still reach the recorded cluster on another daemon. The container
comparison is the binding to the Docker objects this run would delete:
kind's export derives its endpoint and CA from the candidate's own
control-plane container (kind v0.33.0 takes the endpoint from a
container label when one is present), so a matching UID alone is data
the candidate can serve — a foreign candidate can authenticate and
answer as the recorded instance — while the container ID was assigned
by the runtime at create and recorded then, so a candidate whose
control-plane container is not the recorded one refuses before its
export is even requested. A record whose create predates the container
binding refuses the plain run too — create does not establish the
binding on reuse, so the refusal names the confirm-context step and
`--recover`, which removes both halves. The proof's verified container
rides through the destructive call itself: the provider's deletion
selects the cluster's node containers as immutable runtime IDs, refuses
unless the verified container is among them, and removes exactly those
IDs without resolving names — kind's own delete enumerates and removes
nodes by their mutable container name, so a candidate replaced mid-run,
after its proof or between one deletion and the next, stops the run
instead of being deleted by name behind the proof. The handoff's three
calls — selection, removal, confirmation — are bound to one Docker
connection, resolved once up front and pinned onto every call:
`--context` with the active context's name, resolved exactly as the
CLI itself resolves it (a set DOCKER_HOST resolves to the `default`
context, whose endpoint and TLS settings the CLI then reads from the
inherited environment) — the form that keeps the context's own CA,
client credentials, and TLS verification settings, which an
endpoint-only `-H` pin drops.
Unpinned, each invocation resolves the active context on its own
and the context store can change between two calls, and the CLI
echoes the rm's argument after a successful remove response — an
rm a mid-run context change rerouted to another daemon could
remove a different object there and still echo the requested IDs,
so the echo and the
confirming read are only meaningful against the one connection the
selection proved. An empty selection
at that handoff is the same refusal, never a no-op: the proof
resolved its context on its own too, so a selection that
reports nothing after it means the context moved between the proof
and the handoff or the target did, and the tree stays until a run in
the intended context re-proves —
the genuinely-gone cleanup is the run that starts with no candidates,
which never reaches a handoff. The removal's verdict is not its exit
status either: a zero exit from the rm is the daemon accepting the
removal, not completing it, so the rm's own stdout must acknowledge
every removed ID — docker rm prints each argument only after the
daemon removes it, while a forced removal of containers the daemon
does not know exits zero and prints nothing — and one fresh
selection on the same pinned connection must confirm every removed ID
is gone before the deletion reports success: that read, not the
echo, is the verdict. An unacknowledged ID, a
selection that still reports one (a removal in progress, a wedged
force-removal), one that errors, or one whose lines are not full
container IDs is a plain refusal (not the replaced-target one: the
target was proven and the removal accepted, not confirmed), and the
tree stays for a re-run. The IDs are
full ones: the identity lookup and the selection run with `--no-trunc`, and
the verified boundary refuses any ID that is not a full container ID —
the docker CLI's truncated form is a prefix, and a prefix resolves to
whichever container matches, so it can never bind the removal (a record
written before this discipline carries a truncated binding and refuses
until the cluster is removed through `--recover`). The exported
kubeconfig is loaded as foreign data through a restricted reader, never
as trusted client-go configuration: kind preserves the user fields of
the admin.conf inside the candidate's control-plane node, so the export
could carry an exec credential plugin, a host file reference, or a
candidate-controlled proxy or TLS override; the reader parses the file
as raw data, accepts only the fields kind's export writes — the https
server endpoint, the embedded certificate-authority-data, and the
embedded client-certificate-data and client-key-data — and refuses
every other field before any credential resolution or transport
exists, so a candidate cannot execute, read, or route on this machine
before the ownership comparison refuses the delete. The export boundary
itself fails fixed: kind's exporter parses the node's admin.conf with a
YAML parser whose diagnostics quote the input — credential material
this reader would refuse once loaded, but a forwarded error would
surface it before any reader runs — so the provider returns a fixed
diagnostic (cluster name, operator's next step) and the upstream
detail is dropped at the boundary entirely, log included: the CLI
renders the provider's log on the same stderr as its refusals, so a
logged detail would surface there verbatim. The proof and the
deletion it gates assume the selected Docker daemon stays selected:
kind's own subprocesses resolve the active context independently, so
switching the shared Docker context mid-delete invalidates what the
proof verified (the refusal's wrong-context remedy is the recovery).
Every matching cluster is proven before
anything is deleted — the run is all-or-nothing, so a same-named
foreign cluster leaves both the cluster and the local records intact,
and so does a wrong Docker context: a candidate it lists fails the
instance proof, and an empty candidate list falls to the
recorded-cluster probe below. One mixed shape stays out of scope: a
daemon that lists a proven candidate while another record's cluster
lives under a different daemon still cleans the whole tree — the probe
runs only beside an empty candidate list. One unproven candidate
aborts the run (wrapping `kindocp.ErrUnproven`) naming its remedy: the
wrong-context one (`DOCKER_HOST` / docker context) when the live
cluster is a different instance than the record, and `--recover`, the
opt-in flag that removes every matching cluster without the proof —
the recovery path for interrupted creates, since a half-created
cluster carries no record and a run that died before the API answered
leaves an unbound one — when removal is intended; the CLI prints the
exact `--recover` command on the refusal. Each candidate's cached
kubeconfig is preflighted as tree content before anything is deleted —
a missing cache is fine, an existing one must be a private,
caller-owned regular file, in the plain run and in `--recover` alike —
and the provider's removal is never handed the package-owned cache: the
verified path never touches any kubeconfig at all (it removes
containers by ID, and allocates none of the scratch machinery), and the
name-only `--recover` path is handed a
scratch kubeconfig path outside the state tree whose file never exists
— kind's own delete attempts its kubeconfig work first (locking,
reading, stripping the cluster's entries), removes the nodes even when
that work fails, and returns the saved error only afterwards, so a
cache kind can read but not rewrite — an unknown mapping with a null
key, a read-only mode, a stale lock — would delete the nodes and then
fail the run, and no read-side preflight could foretell the rewrite.
The cache's content therefore never gates the deletion; kind reads an
empty config at the scratch path and writes nothing back, and the whole
tree is removed on success anyway. When the selected
daemon lists no matching candidate, a cached kubeconfig that still
answers — recorded or not — refuses the run instead of letting the
cleanup erase the tree: an answer means the endpoint the kubeconfig
names is live, so the selected daemon or context may be the wrong one;
it does not prove which daemon owns the cluster, or that its identity
matches the record, and erasing an answering cache removes the only
local export of a live cluster. The refusal names the wrong-context
remedy (`DOCKER_HOST` / docker context); a dead kubeconfig beside an
empty candidate list is the genuinely-gone case, and it keeps cleaning
up. The probe enumerates caches, not records: a cache with no record
beside it is the interrupted first create's shape (the fresh path
publishes its export before the record write, §3.5 step 3, so a run
that dies or fails between the two leaves an answering cache nothing
names), and the `kubeconfig` command's export and a lost record's
leftover are the same shape. That protection presumes every cache in
the tree names the endpoint of the cluster it was exported from, so
every writer of the cache upholds
it: create's fresh path — the shape where the selected daemon lists no
cluster with the name, whose record write and cache publish would
otherwise displace an existing record's without any identity
comparison — probes the existing cache first (§3.5), recorded or not:
a cache can sit at a generated name with no record beside it (the
`kubeconfig` command exports one for a cluster it does not manage, and
a lost record leaves its cache behind), and create would displace that
one too. An answer refuses the create before anything is provisioned,
so only a cache whose endpoint is dead, or no cache at all, is ever
displaced. The guard's daemon list and the provider's own existence
check inside Create are two reads of the same daemon, and when the
cluster set changes between them the provider reports a fresh create
the guard never probed; the fresh path then requires the same verdict
after provisioning and before its first state write (§3.5 step 1) —
an answer refuses there with nothing written, naming the unrecorded
cluster the provider provisioned (the `delete --recover` path is not
the remedy: it erases the records the refusal preserved), so the
no-verdict shape never reaches a record write or a cache publish. A
dead cache displaced with a verdict in hand is replaced before the
readiness wait and before the pending record replaces the previous one
(§3.5 step 3), so a failed publish leaves the record and the cache
exactly as they were — the previous dead cache, or none, the
genuinely-gone shape a later plain delete keeps cleaning up — and a
failed record write leaves this run's own live export beside the
previous record, or beside nothing on a first create; the empty-daemon
probe reads caches, recorded or not, so that shape refuses the cleanup
on any daemon instead of arming it — and the
pending record is never paired with a leftover endpoint; create and
verify stage the candidate's kubeconfig outside the tree and publish
it only after the record's identity checks approve it —
and for a record predating the container binding the UID-only approval
never replaces an existing cache (the publish runs only where no cache
exists, the legacy rule above) — and the `kubeconfig` command's
re-export refuses a live cluster whose control-plane container is not
the recorded one — a foreign candidate, a same-named restore included,
never displaces the endpoint the probe reads. The probe is header-based: an answer is the
receipt of HTTP response headers, and nothing else is examined. One
bounded GET runs as one RoundTrip through a transport built from the
cached kubeconfig's current context and its static connection data
alone (`kube.probeConfig`): the raw parse names one endpoint and its
embedded TLS material — the certificate authority and the client
certificate/key pair — and nothing else reaches the transport. No
ambient fallback exists: an empty or partial kubeconfig names no
endpoint and reads as dead whatever the environment offers, where the
general config loader could fall back to in-cluster configuration. No
external credential is resolved, executed, or sent: an exec credential
plugin or auth-provider in the file is inert bytes the probe never
runs (an external helper would otherwise execute on this machine
before the transport returned a verdict, outside the request's
deadline), and the embedded client-certificate pair is offered to the
TLS handshake as static connection material, the way the embedded CA
is — no file the kubeconfig names is read: a certificate-authority
path is ignored; only embedded data is used. The operator's ambient
proxy settings still govern the dial — environment the kubeconfig's
writer cannot set — and every verdict a proxy can produce lands in the
standing contract: its refusal to connect reads dead, and any
response it returns is an answer. No http.Client sits above the
transport, so no redirect
decision exists at all — a 3xx is the recorded endpoint's own answer
and its Location is never even parsed (one RoundTrip is not a promise
of one transmission: the standard transport may retry an idempotent
request after certain connection errors, which is fine for this
read-only probe). The body is closed without
reading it, so the status code and the body's
decodability are irrelevant — a 401 or 403 (an endpoint that refuses
the credential is still live), a 200 whose body no client could
decode, and a body that dies mid-transmission once the headers
arrived are all answers, while an endpoint that never returns headers
reads as dead: connection refused, no route, a failed TLS handshake,
silence past the probe's own bound — and a downed original daemon too.
No UID is read at all (the state kubeconfig proves only that the
cluster is not gone, never who owns it), and a kubeconfig that cannot
produce a request — absent, unsafe, unparsable, or naming no endpoint
of its own — names no endpoint to deny, so it reads as dead as well. The refusal is a plain
error, not
`ErrUnproven`: `--recover` would erase the records without removing
any cluster from the selected daemon, so the only real remedy is the
wrong-context fix the refusal names (the CLI accordingly prints no
`--recover` command for it). A plain run whose caller canceled
or timed out keeps the records: a probe abandoned because the
caller's context ended reads as interrupted, not dead, and
the run checks its context before the cleanup and refuses to remove
the state tree once it is done — a check before the cleanup, not a
guard against a cancel landing inside it (a
connection failure or the probe's own bound with the caller still
present still reads as dead, so the genuinely-gone cleanup keeps
working).
Records whose clusters are already gone (removed outside kind-ocp)
are cleaned up with the tree — a run with nothing live and nothing
provable removes the tree alone, and the probe's cache enumeration is
by kubeconfig-file presence, never by decoding records, so a damaged
record cannot strand a genuinely-gone tree behind a JSON error
(candidate ownership still parses records strictly). That closes the
PoC's stale-state
bug: a `create` after `delete` starts from zero. Delete is
idempotent; absent clusters and absent state are not errors.

### 3.5 Provisioning flow

`create` resolves config, validates it eagerly (every cluster's profile is
resolved and every per-cluster override checked **before** the first cluster
is provisioned, so a mistake in the last cluster's profile cannot leave
earlier clusters behind), then for each cluster `<prefix>-<i>`:

1. Provision. The fresh path is guarded before it: while the selected
   daemon lists no cluster with the name — the exact shape the provider
   reports as a fresh create — the cache at that name is probed first
   (the §3.4 header-receipt liveness check), whether a record sits
   beside it or not (the `kubeconfig` command can export one for a
   cluster it does not manage, and a lost record leaves its cache
   behind); an answer refuses the create before anything is
   provisioned, because the cluster the kubeconfig reaches still
   answers on another daemon or context and a fresh create here would
   strand it behind a replacement record and cache — or, with no
   record, behind a replacement cache alone — while a dead or absent
   cache is the genuinely-gone shape and proceeds. The guard's list
   and the provider's own existence check inside Create are two reads
   of the same daemon, and the cluster set can change between them: a
   create the provider then reports as fresh although the list carried
   the name — the cluster the list saw is gone — runs on with no
   verdict, so the fresh path requires one after provisioning and
   before its first state write (the same liveness check): an answer
   refuses with the record and cache intact and names the unrecorded
   cluster the provider provisioned (remove it with kind once the
   contexts are reconciled; `delete --recover` is not the remedy — it
   erases the records the refusal preserved), while a dead or absent
   cache carries the guard's `staleCache` verdict into step 3's
   pre-readiness publish. Then: if the kind
   cluster already exists, reuse it (reconcile) — but only when its
   state record matches the requested node image and profile
   and is bound to the live cluster instance; a mismatch (including
   "cluster exists with no record", i.e. unmanaged, an unbound record from
   an interrupted create, a record predating the container binding, or a
   same-named replacement of the recorded
   instance) is rejected with instructions to delete and re-create, because
   kind-ocp never removes or upgrades applied layers. New clusters are
   created with `CreateWithRetain(true)` so kind keeps a half-created
   cluster instead of silently deleting it on a provisioning error.
2. Export the kubeconfig to a staging path outside the state tree (kind
   external endpoint) — fresh creates and reconcile re-exports alike —
   then verify it: the kind provider's post-write check (§3.4) is fatal —
   kind merges into an existing destination and would create a missing
   parent directory 0755. The store's preflight (§3.4) has already
   refused an unsafe existing *cache* before kind was invoked. The
   candidate's kubeconfig never enters the tree on this step: publishing
   it into the cache happens only after the identities bind — in step
   5, or at step 3 for the export of a cluster this run itself just
   created, unconditionally, because every path there holds the same
   dead-cache verdict (step 1's guard, or the verdict step 1 requires
   when the daemon's cluster set changed mid-run — the genuinely-gone
   re-create, with a record or without one) — so a foreign same-named
   candidate cannot
   displace a kubeconfig that still reaches a live cluster: the
   recorded one, which the empty-daemon cleanup reads, or an
   unmanaged cluster's export.
3. On the fresh path, publish this run's own export into the cache
   first, then write the record with status `pending` (managed,
   this image, this profile) — unbound until step 5, an honest marker if
   the run dies partway — through the operation's pinned tree (§3.4).
   The publish runs on every fresh path and carries its verdict in
   hand — step 1's guard, or the verdict the fresh path required when
   the daemon's cluster set changed between step 1's list and the
   provider's own existence check (the genuinely-gone re-create,
   recorded or not) — so a cache that still answers refused the create
   at one of those probes, and only a dead or absent cache is ever
   displaced: a readiness failure
   in step 4 must not leave the pending record paired with an absent
   cache or with a dead leftover one (the previous cluster's, or a
   record-less export's), or the empty-daemon cleanup (§3.4) reads the
   pair as "genuinely gone" and erases it while the cluster this run
   created still answers. The publish-before-record order is the other
   half of that invariant: a failed publish leaves the record and the
   cache exactly as they were — the genuinely-gone shape a later plain
   delete keeps cleaning up — and a failed record write leaves this
   run's own live export beside the previous record, or beside nothing
   on a first create; the empty-daemon probe (§3.4) reads caches,
   recorded or not, so that shape refuses the cleanup on any daemon
   instead of arming it. Every other leftover cache keeps its bytes
   until step 5's identity-checked publish. On the reuse path nothing
   is written or published here: the existing record already describes the cluster,
   no mutation has run, and a refusal in the steps below must leave it
   exactly as it was.
4. Wait for node readiness: one bounded, context-aware check over the
   staged kubeconfig (`internal/kube.WaitForNodesReady`), on both the
   created and the reused path, before any layer touches the cluster. kind's
   internal wait is deliberately not used: it logs a timeout and returns
   success. The timeout bounds the whole wait through a deadline context
   passed to the node List call — a stalled apiserver response is cancelled
   at the deadline, and an all-Ready answer that arrives after the deadline
   is rejected, not accepted (the poll helper itself would accept a
   post-deadline "done"). Zero nodes is a failure, not a pass.
5. Bind the record to the cluster instance (kube-system UID) and the
   control-plane container ID, and write it still `pending` — the first
   write on the reuse path — before any layer runs, so a mid-layer
   interruption leaves a bound record whose retry converges. On reuse
   both bindings are checked against the live cluster, never replaced
   (§3.4): a cluster whose container is not the recorded one — replaced
   since the reuse check, foreign, or a record that predates the
   binding — is rejected here too. On the reuse path the staged
   kubeconfig is then published into the cache (an exclusive-create
   temp-and-rename copy through the operation's pinned tree, §3.4), so
   the cache only ever carries a kubeconfig the record's identity
   checks approved; the fresh path published the same staged bytes at
   step 3, and the checks in between only read the staged file, so it
   does not publish again.
6. Apply each layer from the resolved profile, in registration order, with
   a contextualized logger; each layer decodes its own settings.
7. Rewrite the record with status `complete`, keeping the binding.

Failure at any step: exit non-zero with a chain naming cluster, step,
and cause; clusters stay in place; and an executable cleanup command
— `kind-ocp delete --config '' --prefix <p> --state-root <root>` for the
effective prefix and state root, POSIX-shell-quoted by `internal/shell.Quote`
so spaces and quotes survive a copy-paste — is always printed, whether
or not the run recorded clusters. The `--config ''` pin keeps the pasted
command independent of the target shell's `KIND_OCP_CONFIG` (the
kubeconfig success hint carries the same pin). There is no
`--teardown-on-failure` flag: it deleted pre-existing clusters too, and
an always-printed exact command is simpler and safer.

All clusters are provisioned in one concurrent wave (per-cluster state
isolation, the PoC's parallel-deploy lesson): kind's `ensureNetwork` is
concurrency-safe by design (an already-exists creation error is
tolerated), and the Docker daemon deduplicates concurrent pulls of the
same digest, so a sequential first cluster would shield nothing — and
a failure in any cluster, cluster 1 included, stops nothing. Before
the fan-out, create checks cancellation, then runs the digest
preflight (`internal/digestcheck`, the same four-state resolution the
staleness job's existence gate reads) — for the plans that will
provision a fresh cluster only, classified by one provider List: a
fresh cluster's nodes must pull every planned pin anonymously at
rollout, so a dead pin there is a certain failure the probe converts
into a fast refusal, while an existing cluster's layers re-apply over
images its nodes may already hold (the service-ca operator runs
IfNotPresent), and a registry refusal alone is not proof a reconcile
cannot converge — reuse plans are not probed at all. A provider that
cannot list its clusters refuses the create with the listing error —
freshness is never guessed, because probing an unknown cluster as
fresh would refuse a healthy reconcile over pins it may never pull —
and the kind provider's List is one context-aware `docker ps`
performing kind's own selection under a short deadline (kind's own
ListClusters ignores its context, so a stalled daemon would otherwise
hang the preflight). A cluster that vanishes between the list and the
provider's own existence check provisions fresh under an unprobed pin
set, the same daemon-set drift the cache guard's two reads already
carry. Every digest-pinned registry image the fresh plans' layers
deploy or build from — read through the optional
`layers.PinnedImageLayer` capability, after settings resolution, so
an override is what gets probed, with each reference's pull
policy: the kind nodes pull deployed pins anonymously, the host
runtime pulls a build's FROM base with its own credential store — is
resolved once per invocation, one capability call per selected layer
name (no built-in pin set varies by composition, so the union
composition stands in for every plan's), and a shared OLM override's
release fetch therefore runs once however many clusters and profiles
select it. References are validated against the pullers' grammar
before any request URL exists (`digestcheck`), so a malformed name can
never steer a request's path or query; and a reference on a host
outside the reviewed registries (quay.io, ghcr.io, docker.io) is
never read: no request leaves the machine and the pin stays advisory
whatever its pull policy — the config file that names a mirror
override is not a review of its host, a configured name must not
direct CLI egress, and a verdict from the CLI's network path is not
the nodes'. The calls run concurrently with the probes and are
cancellable through the caller's context: a stalled release fetch
never holds back another layer's refusal, and where one canonical
reference is both host-pulled and deployed, the deployed use governs
regardless of arrival order. Both a missing digest and an anonymous
denial refuse for deployed pins — the kind nodes pull anonymously, so
no credential pulls dead bytes — and stay advisory for host-pulled
ones (the host build may authenticate where the probe's anonymous
read cannot, and BuildKit can use the exact digest the host already
holds when the remote lookup fails); an unclassifiable registry
(outage, 5xx) is a
logged warning, never a refusal — the probe never fails a create
whose pins resolve. The first conclusive refusal returns immediately,
cancelling the rest, before anything is provisioned. The kind node
image stays outside the probe (kind itself
fails fast on it). create then ensures the state root once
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
and so does a record that was never bound to an instance), the
control-plane container binding for a bound record (the UID the
identity check compared is data the candidate served, so a live
container that is not the recorded one FAILs `control-plane-container`
before the staged kubeconfig can become the cache; a record predating
the binding keeps the UID-only check and never replaces an existing
cache, §3.4), and every
enabled layer's `Verify`. Management state is reported
explicitly: an existing cluster without a state record FAILs
`managed-state` (instead of passing vacuously with zero layer checks), and
a record whose create run never finished FAILs `create-status`. Clusters
are selected by `list`, but every record-derived check (management status,
create status, instance identity, context, layer list) reads one current
record snapshot after selection: a record removed mid-verify FAILs
`managed-state` and stops, and a replaced record is verified as it now is.
An `instance-id` or `control-plane-container` FAIL stops that cluster's
remaining checks: they are
meaningless against a cluster the record does not describe. Output is
one line per check: PASS / FAIL (with detail) / SKIP (with reason), plus
one advisory WARN per cluster whose record names a creator kind-ocp
version different from the verifying build's (both recorded): the
`version-skew` row — emitted only once the record's identity checks
pass, so a record that fails them never diagnoses the live cluster —
ahead of that cluster's per-layer rows, names both
versions and that the image-building layers' image-ref checks compare
refs derived from each binary's embedded source, so the refs may differ
across versions — advisory only, never a FAIL, never a changed exit
code (the drift checks stay fail-closed on their own). A creator
version that is empty (records predating the field) or `(unknown)` (a
build that recorded none) keeps today's behavior: no row, and the
route-shim and monitoring drift errors carry the skew hint — both
versions when recorded — on their own. Any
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
secured-cluster-services 500.0.2, appVersion 5.0.2) are fetched once
per run from charts.stackrox.io by pinned version, with the recorded
SHA-256 reported as a drift warning when upstream re-publishes the
version (upstream re-publishes tarballs under the same version, and
the charts deploy tag-floating images, so a digest would never bound
the deployed bytes), before a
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

The PoC-to-kind-ocp porting map is history: the porting commits and
the PR carry it. The ported gotchas (OLM CRDs via SSA, CRD-Established
waits, status writes through the status subresource, the master node
label, serving-cert secret before CO starts, CatalogSource in
namespace `olm`, SCC create-or-SSA with delete+recreate on re-runs,
CSV channel-head fallback, per-wait deadlines, exit-code fidelity in
Make recipes) land with the code that needs them and are asserted by
verify checks.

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
  ~26-27 minutes against the `integration` target's 180m Go budget.
  CI runs the suite sharded (Section 7, review must-4): the core
  share measured 63.7 min hosted serial and now runs as four ~16 min
  shards (a 30m Go budget each, partition enforced by the untagged
  contract test), the proofs against 150m, with every job's
  timeout-minutes strictly above its Go deadline.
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

On the development machine (Docker Desktop 28.1.1), with the full
profile, a `--count 2` full-profile run: create 279 s cold and 273 s
warm — cold and warm have converged, because the dominant cost sits
inside the ephemeral node containers (every fresh node pulls the OLM,
prometheus operator, reloader, and Prometheus images into its own
containerd; the daemon-level node image, 1.28 GB, is most of what
cold adds); three full clusters 239 s (clusters 2..N run
concurrently, their pulls and waits overlapping); a minimal cluster
pair 52 s; a no-op re-run (reconcile) 20 s; verify 27 s; delete ~1 s
(all from the same 2-cluster runs). The cold integration suite runs
~26–27 min (§5). Per-cluster idle budget: ~1.8–2.0 GiB RAM and
8–20 % of one CPU per node container — the monitoring stack (one
Prometheus, the operator, the catalog server, per cluster) roughly
doubled the pre-monitoring ~1 GiB — plus ~1.8 GB in-node containerd
and a ~4 MB writable layer per node; the node image is shared once
per daemon and the three locally built layer images (scc-admission,
route-shim, monitoring exporter) total ~43 MB. A small disk caps the
practical cluster count well below the 64 limit. The hard count cap
is 64 (enforced by create); there is no concurrency limiter (a
deliberate scope cut).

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
- CI cost of the CO proof → the proof split: the core reports first and cheap per-PR, the proofs carry their own job and budget (§2, §18); the nightly covers the full suite.
- macOS quirks (inotify, sysctl) → warnings, never failures.

## 7. Roadmap

One gated increment set per item; the round's scope writes a new item
from the objective, unchecked, with its acceptance criteria and
sub-increment checklist. Completed items collapse to a pointer — the
standing design lives in docs/design/, the change history in
docs/agent-worklog/ (rules: docs/README.md).

- [x] **Consumer GitHub Actions.** Design: docs/design/consumer-github-actions.md; history: docs/agent-worklog/consumer-github-actions.md.
- [x] **Optional checksum-verified release binaries for consumer actions.** Design: docs/design/consumer-github-actions.md; history: docs/agent-worklog/optional-release-binaries.md.
- [x] **Released-payload pins — provenance, existence gate, newer-payload detector.** Design: docs/design/released-payload-pins.md; history: docs/agent-worklog/released-payload-pins.md.
- [x] **OKD/SCOS stream as tracked provenance (check-pins).** Design: docs/design/released-payload-pins.md; history: docs/agent-worklog/released-payload-pins.md.
- [x] **The coupled service-ca + machine-config re-pin (§17 branch (d)).** Design: docs/design/released-payload-pins.md; history: docs/agent-worklog/released-payload-pins.md.
- [x] **OKD-stream docs record.** Standing record: docs/maintenance.md; history: docs/agent-worklog/released-payload-pins.md.
- [x] **Pins-staleness CI job (check only).** Design: docs/design/pins-staleness-job.md; history: docs/agent-worklog/pins-staleness-job.md.
- [x] **Operator starter: Strimzi (Kafka).** Design: docs/design/strimzi-operator-starter.md; history: docs/agent-worklog/strimzi-operator-starter.md.
- [x] **Release binaries.** Design: docs/design/release-binaries.md; history: docs/agent-worklog/release-binaries.md.
- [x] **OpenShift deployment-mode enablement.** Design: docs/design/ocp-deployment-mode.md; history: docs/agent-worklog/ocp-deployment-mode.md.
- [x] **README rework: general value, CO-neutral defaults.** Design: docs/design/readme-rework.md; history: docs/agent-worklog/readme-rework.md.
- [x] **Service-serving-cert layer (reuse the real service-ca-operator).** Design: docs/design/service-serving-cert.md; history: docs/agent-worklog/service-serving-cert.md.
- [x] **Machine Config Operator layer (reuse the real MCO).** Design: docs/design/machine-config-operator.md; history: docs/agent-worklog/machine-config-operator.md.
- [x] **`list` JSON output.** History: docs/agent-worklog/core-features.md.
- [x] **Fully parallel create.** History: docs/agent-worklog/core-features.md.
- [x] **scc-admission watched-namespaces and CO-proof serving-cert fixes.** History: docs/agent-worklog/core-features.md.
- [x] **openshift/api pin bump to the 5.x-era stable payload.** History: docs/agent-worklog/core-features.md.
- [x] **Test hygiene: create-failure orphans, the monitoring poll, and daemon checks before heavy gates.** History: docs/agent-worklog/test-hygiene.md.
- [x] **Pin drifts: the CO dev-feed repin and the StackRox chart pins.** History: docs/agent-worklog/pin-drifts.md.
- [x] **StackRox proof: the compliance-profile never reports.** History: docs/agent-worklog/stackrox-compliance-proof.md.
- [x] **Narrow the daemon preflight to this suite's own run.** Design: docs/design/daemon-preflight.md; history: docs/agent-worklog/daemon-preflight-narrowing.md.
- [x] **Delete proves ownership (review must-1).** Standing design: §3.4; history: docs/agent-worklog/review-findings-hardening.md.
- [x] **Refuse OpenShift behavior the shim cannot provide (review must-2).** History: docs/agent-worklog/review-findings-hardening.md.
- [x] **Validate the requested feature set before provisioning (review must-3).** History: docs/agent-worklog/review-findings-hardening.md.
- [x] **Reproducible explicitly-selected inputs (review should-7).** Standing behavior: reference.md's Configuration; history: docs/agent-worklog/review-findings-hardening.md.
- [x] **Atomic record.json writes (review should-8).** History: docs/agent-worklog/review-findings-hardening.md.
- [x] **CI result identifies what broke (review must-4).** Design: docs/design/ci-failure-diagnostics.md; history: docs/agent-worklog/ci-failure-diagnostics.md.
- [x] **stackrox test portability + developer-machine limits (review should-10).** Done — standing statement: reference.md's Scope and limitations; history: docs/agent-worklog/review-findings-hardening.md.
- [x] **README: one copyable, low-cost recipe first (review should-6).** Done — the recipe lives in examples/readme.md, linked from the README; history: docs/agent-worklog/review-findings-hardening.md.

- [x] **Land the review-findings hardening round on main (review must-1/2/3 + should-7/8).** History: docs/agent-worklog/review-findings-hardening.md.
- [x] **Parallelize the Docker-gated CI battery (ci-parallel round).** Shard `integration core (Docker)` across hosted runners: green battery 64 m → <25 m wall clock. Shards partition, never drop or gate tests (shift-left). The three required contexts (ruleset 29592739) keep their exact names, reporting from wrapper jobs over the shard matrix. Nightly cadence and pinned-input determinism semantics unchanged. Security posture unchanged (§18). Lands as a PR from `ci-parallel`; this round never merges to main itself. Design: docs/design/ci-sharding.md; history: docs/agent-worklog/ci-sharding.md.
  - [x] Per-test measurement (run 49757584125, reconciled with the job wall clock) + shard design record (§19).
  - [x] Makefile shard targets + staged workflow (`tools/ci/workflow-staging.yaml`) + ci contract guard extension, with mutation cases per design §19.
  - [x] Placement `git mv` (commit 4888408, draft PR #15) + `readCIWorkflow` flip: the placed file serves alone; a staging copy, leftover or reappearance, is a refusal naming both paths.
  - [x] Hosted green proof on PR #15: a pull_request run of workflow ci green, wall clock <25 m, run URL and per-job timings in docs/agent-worklog/ci-sharding.md. Run 49805625516 at e100ed7: 9/9 jobs green, 19 m 57 s.
  - [x] Red-path probes on hosted runs: one failing shard reddens all three required contexts (merging blocked, the failing shard's own check red); an ordinary-cancel run and a force-cancelled run each leave merging blocked; probe commits reverted, the tip's latest run green. Failing-shard run 49814322100 at 4079a62: contexts FAILURE with isRequired=true. Ordinary-cancel run 49818244516 at 30a90dd: wrappers still ran, FAILURE with isRequired=true. Force-cancel run 49825872729 at 2ef67b8 (`gh run cancel --force`): wrappers never scheduled, zero required-name check runs at the SHA, ruleset 29592739 unsatisfied — merging blocked for any non-bypass actor.
  - [x] Only if the hosted green proof runs ≥25 m: re-shard from a fresh hosted `-v` log by editing `SHARD_*_TESTS` alone (partition invariants and the 21 m content floor hold); fresh green run <25 m recorded. Not triggered — the proof ran 19 m 57 s (run 49805625516).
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
- [ ] **Consumer-action wishlist item 1: release-tag pin coverage + create-time digest preflight.** Consumers pin released tags through `kind_ocp_version`, but `make check-pins` resolves only the checked-out tree: v0.4.2's dead machine-config digest stayed invisible while the v0.4.3-defaults self-test ran green, and a dead digest otherwise surfaces as a 15-20m rollout timeout. History: docs/agent-worklog/pin-liveness.md.
  - [x] Increment 1 — shared digest resolution + create preflight (gap b): `internal/digestcheck` owns the one four-state resolution (resolvable / missing / not-anonymously-pullable / unknown) over quay.io, ghcr.io, docker.io, moved out of tools/check-pins so the gate and the probe cannot disagree; one `layers` capability (`PinnedImageLayer`, cancellable through the caller's context) exposes each selected layer's resolved digest-pinned refs, each tagged with its pull policy — deployed pins the kind nodes pull anonymously (anonymous verdict authoritative), host-pulled build inputs the host runtime pulls with its own credential store (an anonymous denial advisory there) — and create probes the deduplicated union of the plans that will provision a fresh cluster (classified by one provider List — a listing failure refuses the create, freshness is never guessed, and the kind provider's List is one bounded context-aware `docker ps`, because kind's own ListClusters ignores its context, and its cluster names are the label values verbatim, because kind's own existence check compares them untrimmed; a reused cluster's reconcile is not probed — a registry refusal alone is not proof it cannot converge) once per invocation before the first cluster is provisioned, one capability call per selected layer name (no built-in pin set varies by composition, so the union composition stands in for every plan's) so a shared OLM override fetch runs once per create, concurrently with the probes; where one canonical ref is both host-pulled and deployed, the deployed use governs regardless of arrival order. Missing and unpullable both refuse for deployed pins — the kind nodes pull anonymously, so no credential pulls dead bytes — and stay advisory for host-pulled ones (the host build may authenticate, and BuildKit can use the exact digest the host already holds when the remote lookup fails) and for fresh clusters provisioning a custom kind node image (a custom image can preload the digest, the layers' pods pull IfNotPresent, and the probe cannot see a node image's contents; the stock node image keeps the fast hard refusal); unknown logs and proceeds. The probes run concurrently, each bounded by its own per-request timeouts — no shared budget a stalled registry can exhaust — and the first conclusive refusal returns immediately, cancelling the rest. References normalize to the pullers' spelling (bare names and docker.io aliases read docker.io/library/…; an uppercase first segment is a host, and a pin spelled with registry-1.docker.io keeps its host and path — only docker.io and its legacy index alias gain library/) before request and deduplication; a token-handshake failure classifies unknown; cancellation before the state writes leaves the stored expectation untouched. Kind node image stays outside (kind fails fast on it); monitoring's BundleImage stays outside (create never pulls it); OLM probes its default release's operator image (a compiled mirror of the verified release) and not its configmap-registry image (no built-in target pulls it), and a version override's images are read from the override's own digest-verified olm.yaml at preflight (fetch failure advisory; digest mismatch refuses). AC: fakes cover the four states and the handshake; a fake-provisioner test proves the refusal happens with zero provisioning; a live create with a dead-digest override refuses in seconds; healthy-path probe cost measured, single-digit seconds. Done 2026-12-17: 11 pins / 9 unique refs on a full-profile create (the three builders share one digest), refusal observed at 1.2s live, healthy probe 1.86s live; review rework landed and re-verified live the same day (refusal 2.0s, aliases resolving, full cycle green); second review rework (override fetch, host-pull policy, concurrent probes) landed and verified live the same day; third review rework (fresh-only gating by provider List, one pull-policy capability with context, once-per-composition collection concurrent with the probes, order-independent deployed-wins merge) landed and verified live the same day; fourth review rework (a bounded context-aware provider List that errors instead of guessing freshness, host-only missing advisory, docker.io reading for dotted bare names, once-per-selected-layer collection) landed and verified live the same day; fifth review rework (cluster-label names kept verbatim in the bounded listing, the pullers' host split — the uppercase-host rule and registry-1.docker.io kept distinct from docker.io — and custom-node-image advisories for refusable answers) landed and verified live the same day; sixth review rework (mirror-host probing removed — unreviewed hosts are never read and the config key is gone; the riding tag validated before it is stripped, so `repo:@sha256:…` refuses before any request) landed the same day; security rework (a refusal carrying a rate-limit signal — a 429, or a 403 carrying Retry-After or the GitHub-style X-RateLimit pair — classifies Unknown in both fetchers, so a throttled registry never refuses a create or reports a live pin dead) landed the same day; follow-up review rework (one shared *StatusError shape for both fetchers via digestcheck.NewStatusError — check-pins' local fetchStatusError deleted — and ReadWithHandshake returns a throttled refusal before any token is requested, so a token denial can never replace the advisory verdict, pinned by direct-403 one-manifest-request cases) landed the same day; history: docs/agent-worklog/pin-liveness.md.
  - [x] Increment 2 — release-tag pin coverage in check-pins (gap a): auto-discover every v* tag from the GitHub API at run time (the daily job's checkout is shallow and tagless; both module eras covered uniformly), extract each tag's digest-pinned refs from its own non-test Go source (tarball + string-literal scan — complete host/repo@sha256:<64hex> literals, the pin tables' Floating/Digest pairs in either spelling rendered the way the tag's own DigestRef deploys them, and the OLM release's reviewed olm.yaml digest mapped to its verified operator image, which the tag's source never names as a literal; comments and bare provenance digests stay out, the main-tree gate's boundary), resolve them through the shared `internal/digestcheck` resolution deduped across tags, and report one entry per tag naming tag, source file, digest; missing or unpullable in any tag fails the run fail-loud — the detail names the creates that deploy the dead pin, not the tag as a whole (a minimal-profile create selects no layers) — and an uncheckable tag reports unknown with the reason. AC: fake-transport tests for discovery, extraction, fail-loud; the live `make check-pins` exits non-zero naming v0.4.2's origin-machine-config-operator digest while main's entries stay current; the whole run stays inside the 15-minute budget. Done 2026-12-17: all 11 tags covered, live run 41.5s; `make check-pins` exits non-zero naming v0.4.2's `origin-machine-config-operator@sha256:7e136f52…` plus 4 further dead digests across v0.3.0–v0.4.1 (5 unique — the day-one fact base for the owner); the checked-out tree's existence entry stays current (22/22); a throttled GitHub API, an unreadable tarball, an out-of-table registry, and a malformed historical ref all read unknown, advisory; the nightly pins-stale job fails by design while the scanned tag carries a dead digest — the standing red is the gap-(a) signal; the every-tag scope this increment shipped (red until an owner tag-retirement decision) was superseded 2026-12-17 by the latest-only scope (increment 4 below), and PR-required checks are unaffected; second review rework (the OLM operator image attributed to every tag through its reviewed olm.yaml digest, the oldest tags' lowercase floating/digest pairs read, pairs form only inside one composite literal with complete literals always scanned, and the fail-loud wording states the registry result and the risk to workloads that must pull) landed the same day — live run 39s, the same 6 dead locations / 5 unique digests, no new dead digests from the wider coverage, v0.1.0–v0.1.2 at 9 pins each and every tag carrying the OLM operator image; history: docs/agent-worklog/pin-liveness.md.
  - [x] Increment 3 — standing docs: maintenance.md's check-pins section records the per-tag coverage; the consumer design record's failure-mode paragraph gains the preflight (the remedy for a released tag's dead pin is a new kind-ocp release, never an action change) and its stale v0.4.2 open item closes. AC: docs-only, no behavior change. Done 2026-12-17: maintenance.md records the coverage, the fail-loud rule, the standing-red consequence, and the unknown rule; the consumer record's failure-mode paragraph names the preflight and the nightly signal, and its v0.4.2 item closes; reference.md's preflight paragraph carries the review P2s (selected layers on fresh plans, the manifest read's scope, unselected-layer overrides); history: docs/agent-worklog/pin-liveness.md.
  - [x] Increment 4 — latest-only scope (owner decision 2026-12-17): the release-tag coverage scans the LATEST published release only — highest canonical MAJOR.MINOR.PATCH among the published releases' tags, selected with golang.org/x/mod/semver: numeric per component, never lexicographic (v0.10.0 outranks v0.9.0), zero-padded names like v00.4.4 skipped as non-canonical, no int-range loss (a tie is impossible: canonical semver spells each version one way, names are unique, pages dedup) — because for an older tag the only reaction to a dead digest is retiring the release, which breaks pipelines that may still work (consumers keep old tags alive through the digest-only image overrides, reference.md "Configuration"), while every old-tag remedy (upgrade, override) is consumer-driven; the latest release is the escape hatch every remedy points at, so its pins are the ones the nightly verifies loudly. The five known-dead v0.3.0–v0.4.2 digests (6 tag locations) move from job-failing signal to recorded knowledge in maintenance.md. Discovery reads GitHub's published releases, never the Git tags: drafts and prereleases are excluded, because a tag is pushed before its release is published and an unpublished tag must not displace the release a consumer can pin (security rework 2026-12-18; pagination, dedup, extraction, fail-loud, and advisory-unknown mechanics as before); the create-time preflight, the override contract, main-tree drift semantics, the other inventory entries, and pins-stale.yaml untouched. Lands as a draft PR; this round never merges to main itself. Done 2026-12-18: live `make check-pins` exits 0 in 33.5 s with exactly one released-tag entry (v0.4.4, all 25 pins resolving) and the old dead digests absent; unit suite green, lint 0 issues, vet/gofmt clean, TestCIContractHolds green (no new or renamed integration test, so no SHARD_N_TESTS change; no new Makefile target, so no ci_contract pin); history: docs/agent-worklog/pin-liveness.md.
- [ ] **stackrox test portability (review should-10).** internal/verify/stackrox gets a TestMain wired to `testscratch.Main` (umask and TMPDIR chain), like the other testscratch packages; update testscratch's doc list. Production permission checks unchanged. Acceptance: `go test ./internal/verify/stackrox/` passes under umask 0002 with a non-sticky TMPDIR, observed.
- [ ] **README: one copyable, low-cost recipe first (review should-6).** Lead with one cluster, the smallest profile that yields a useful product assertion (must pass must-3's plan-time validation), the assertion, verify, and delete; link the multi-cluster recipe second. CAUTION: the README install block is pinned fail-closed by tools/release/install_test.go — re-run `go test ./tools/release/` after any README edit; never weaken the fail-closed behavior.
- [x] **Land the review-findings hardening round on main (review must-1/2/3 + should-7/8).** Done — history: docs/agent-worklog/review-findings-hardening.md.
- [x] **Delete ownership: close the wrong-context gap (review P1 found at the landing's review gate).** Done — standing design: §3.4; history: docs/agent-worklog/review-findings-hardening.md.
- [x] **Creator/verifier version skew: `kind-ocp version`, creator stamping, skew-named verify diagnosis.** A cluster created through one kind-ocp build (the kindocp library at HEAD, the CLI, a release binary) and verified through another fails the image-building layers' drift checks — route-shim and monitoring derive their expected image refs from each binary's embedded source — and nothing in the output names version skew as the cause, while no command can show which build created a cluster. Lands as a draft PR; this round never merges to main itself (draft PR #25, 2026-12-17). History: docs/agent-worklog/verify-version-skew.md.
  - [x] D1 — empirical repro before any fix code: build HEAD; create one full-profile cluster (prefix `vskew`, scratch state root); verify with the checksum-verified v0.4.3 linux-amd64 release binary (v0.4.4's route-shim/monitoring source is identical to HEAD's — it cannot show the failure). Expect route-shim and monitoring to FAIL with the "want exactly the locally built" wording, nothing to name skew, every other applicable check to PASS, and a HEAD-binary verify of the same cluster to PASS (control). Archive the output, delete the cluster, confirm a clean daemon and state tree. Divergence from the prediction stops the round for re-diagnosis. Held as predicted, with cross-cluster-nodeport SKIPping by design in both runs — one cluster (2026-12-17; evidence in docs/agent-worklog/verify-version-skew.md).
  - [x] D2 — `kind-ocp version`: one line, exit 0, no config, state, or Docker. One version source shared by the CLI and the kindocp library: the kind-ocp module's version in Go's build info (Main's for a binary built from this module, the kind-ocp dependency's for a downstream embedding — never the host application's; a local replacement of the module records no version), which the go command records for `go build` and in-module `go install` — the tag at a release tag (the release workflow already builds in a clean checkout of the tag; no `-ldflags` stamping exists or is added), a commit-naming pseudo-version on any other checkout (`+dirty` appended on a dirty tree) — and a fixed non-blank placeholder, `(unknown)`, for builds that record no version: plain `go run` and `go test` binaries (the toolchain loads run/test packages without VCS metadata; `go run -buildvcs=true`, the flag the documented example commands carry, records it), or `-buildvcs=false`. Never blank. A release binary and a checkout build of the same tagged source print the same value; a different commit prints a different value; identical source built the same way prints the same value. Done 2026-12-17 (module selection added at D3's review gate — a downstream probe caught Version() reporting the host's version); evidence in docs/agent-worklog/verify-version-skew.md.
  - [x] D3+D4+D5 — record and diagnosis (2026-12-17): `state.Record` gains `creatorVersion` (string, `omitempty`), stamped with the converging run's version on create's fresh and reuse paths; verify emits one `version-skew` WARN row per cluster, ahead of that cluster's per-layer rows, when both creator and verifier versions are recorded and differ — advisory only: the row never fails verify or changes its exit code (the drift checks stay fail-closed on their own), naming both versions and that the image-building layers' image-ref checks compare refs derived from each binary's embedded source, so the refs may differ across versions; a creator version that is empty (records predating the field) or `(unknown)` keeps today's behavior exactly — the comparison runs only where metadata permits, and those creators' drift errors carry the skew hint alone; the routeshim and monitoring drift errors name creator/verifier skew as a possible cause, both versions when recorded (scc-admission untouched); PLAN §3.4's record field list and §3.6's output contract gained the field and the row; examples/stackrox/README.md bridges the recipe's kindocp library link to the installed binary, and its commands (and the strimzi recipe's) carry `go run -buildvcs=true` so a recipe build records its creator version. Acceptance held: a recorded mismatch with otherwise passing checks exits 0 with the advisory row leading; creator and verifier built from the same source emit no row; no compatibility matrix or override flag. No new or renamed integration tests, so no SHARD_N_TESTS change. Evidence: docs/agent-worklog/verify-version-skew.md.
- [x] **Bound the single-node machine-config stall (MCD rollout-race).** The operator's daemon rollout wait can lose its sub-2s availability-window race on any shape and then block its ten-minute poll; the layer's recovery (`resyncStuckDaemonPods`, grace 2m) is gated on worker-bearing, so the single-node shape — the default — never gets it. Owner decision 2026-12-17 (supersedes the recorded single-node exclusion): remove the gate so the recovery runs on every shape, bounding the stall at ~2m. The grace stays 2m; the operand-image pre-pull stays worker-only; the pinned operator and the daemon crash stay untouched. Lands as a draft PR; this round never merges to main itself (draft PR #29, 2026-12-17). History: docs/agent-worklog/mcd-rollout-race.md.
  - [x] Gate removal: drop `workerBearing` from `waitForControllerConfig`/`waitForControllerConfigResync` and the `workers > 0` argument at Apply's call site; update the comments that state the worker-bearing scope (Apply's node-set comment, `waitForControllerConfig`'s doc comment, the resync test's header comment). Done 2026-12-17.
  - [x] Hermetic proof: a single-node stuck world (DaemonSet desired 1, one owned crash-looping pod on the recorded node, controller Deployment absent) deletes its pod and converges — replacing the "a single-node chain never re-synchronizes" subtest; the existing subtests keep their meaning. No test/integration changes, so no SHARD_N_TESTS obligation. Done 2026-12-17 — `TestWaitForControllerConfigResync`/a stuck single-node chain recovers too, plus the nine existing subtests, green.
  - [x] Docs: docs/design/machine-config-operator.md (the "Three mechanisms the worker shape needs" framing and the "unreachable on the single-node shape" clause) records the decision and its owner date; tight dated entry in docs/agent-worklog/mcd-rollout-race.md. Done 2026-12-17.
- [x] **Copyable multi-cluster workflow + maintenance ownership (wishlist #4).** docs/github-actions.md adds a standalone workflow example (create, strict consume probe, best-effort diagnostics reading the clusters map, delete reusing the early `prefix`/`state_root` outputs) and states the tested-together pair — the self-test's checkout action code plus the checksum-verified `v0.4.4` release binary through `use_release_binary: 'true'`, never a released action ref; the example pins reviewed commit `e1c49a8` because no release tag carries the input yet — and the ownership boundary (maintainers cut releases; ordinary consumer issues go to the repository's GitHub issues with no named triage owner — CODEOWNERS is the only standing assignment; security reports follow SECURITY.md's private route; see docs/maintenance.md). No runtime, workflow, or `.github/` change. Lands as a draft PR; this round never merges to main itself (draft PR #27, 2026-12-17). History: docs/agent-worklog/consumer-github-actions.md.
- [x] **Local-gate failure C: expect the v0.4.4 delete contract on a half-created prefix.** The kill-create-mid-run scenario predates the delete ownership-proof contract (PRs #16/#17): it required the plain delete to clean a half-created prefix, which v0.4.4 refuses on pristine main (containers match the generated shape but carry no state record, so no ownership proof — the refusal names the prefix, deletes nothing, offers `--recover`). Owner decision 2026-12-17: the delete contract is not changing; the scenario now asserts the refusal through the delete action's own step (exit non-zero, log markers, containers and state untouched), then cleans via the documented `kind-ocp delete --recover` path and asserts the full clean; `run_delete_action` gained the optional EXPECT_REFUSAL mode, e2e/spaced semantics unchanged. Scenario-only per the round guard. Lands as a draft PR; this round never merges to main itself (draft PR #33, 2026-12-17). History: docs/agent-worklog/kill-create-gate-scenario.md.

- [x] **Hosted self-test: forced verification failure, diagnostics, teardown (wishlist item 3, failure-cleanup leg).** The hosted self-test proves the failure path the local gate cannot (its e2e sabotage model runs on macOS only): after the green-path asserts the job drops `node-role.kubernetes.io/master` from one node, `kind-ocp verify` genuinely fails (a GitHub-recorded failed step outcome under `continue-on-error:`, while the job stays green — a permanently-red nightly is unacceptable), the FAIL row and the no-credential posture of the failure output are asserted, a sabotage that fails to fail verify reddens the job (fail-closed), and the `if: always()` delete still cleans containers and state after the failed step. No artifact steps, no new `uses:` steps, triggers unchanged; the create/delete actions and lib.sh stay byte-identical. Done 2026-12-17 (F1–F3; local and hosted evidence: docs/agent-worklog/consumer-github-actions.md). Security rework the same day: the diagnostics step publishes only fixed strings over the validated prefix and the known check and label — the capture never crosses to a step log on any branch (the three-literal credential scan stays a fail-closed canary, never a redaction); the fail-closed step's exit status is proven behaviorally. Design: docs/design/consumer-github-actions.md; history: docs/agent-worklog/consumer-github-actions.md.
  - [x] F1 — staged workflow at `tools/ci/action-self-test-staging.yaml` (the byte-identical future placement; `tools/ci/workflow-staging.yaml` is ci.yaml's reserved slot and refused by readCIWorkflow); fail-closed guard `test/integration/selftest_contract_test.go` (staged-wins resolution; pinned trigger set with the nightly cron and workflow-level contents: read with job-level if/continue-on-error/permissions bans; ordered step projection with verbatim outcome conditions; the verify and diagnostics steps' scripts executed against stubs — the tool's exit status survives, the step log stays empty, both streams land in the capture the diagnostics step checks before publishing; bash -n over every run: body; mutations over the real workflow); local-gate staged resolution; new tests joined SHARD_1_TESTS in the same commit.
  - [x] F2 — placement: owner-session `git mv` of the staged copy into `.github/workflows/action-self-test.yaml` (byte-identical), guard flipped to the placed file alone (a staging leftover or reappearance is a refusal naming both paths, as readCIWorkflow enforces for ci.yaml).
  - [x] F3 — pre-dispatch local sabotage proof on this VM (prefix `hs-`, node-labels profile): drop the master label from one node, `kind-ocp verify` exits 1 with the node-labels FAIL row, delete leaves no containers, no list rows, no state dir — recorded in the worklog; then hosted evidence: one `workflow_dispatch` run from the PR branch, green, recording the run URL, the FAIL row, the failed step's outcome, and clean teardown asserts in the worklog; only if the hosted run shows budget pressure, retune `timeout-minutes` (a change moves the guard's pin in the same commit). Done 2026-12-17: local `hs-f3-1` proof (control verify green; sabotage → verify exit 1 with the node-labels FAIL row matching the workflow's grep; delete → no containers, no list rows, no state dir) and hosted run 50107636126 green in 8m41s — FAIL row, failed-step outcome (failure-level annotation), skipped fail-closed step, clean teardown asserts recorded in the worklog; 8m41s ≪ the 30m budget, so no retune. Re-proofed after the main integrations by run 50122829907 (8m03s, same records; the integrated `.github` tree is blob-identical to the F3 head's). Evidence: docs/agent-worklog/consumer-github-actions.md.
  - Named followup: ~~Hosted LB-traffic proof (runner→LB Service, cross-cluster pod→LB Service)~~ — closed 2026-12-18 (round run_00mxsqf79l, draft PR #37): the placed self-test gained five steps between the create-output assert and the sabotage leg — start under the `clusters_file` guard, a selectorless LoadBalancer Service in the first cluster whose EndpointSlice points at its own apiserver (zero pulls, ready-endpoint assert), the runner reaching the assigned address (bounded wait, IPv4 shape check, capped curl, `/healthz` must answer `ok`), a pod in the second cluster reaching the same address through the envoy (the machine-config layer's pinned operand image, `imagePullPolicy: Never`, logs must read `ok`), and stop under `if: always()` strictly before the failure leg and delete. Hosted run 50267079322 green in 7m26s with both traffic-leg asserts, the failure-leg records, stop's sanitized log, and clean teardown recorded (docs/agent-worklog/consumer-github-actions.md, 2026-12-18 entry); the contract guard moved in the same commit (order-exact step table, seven new mutations, `TestSelfTestLoadBalancerLegs` over state-driven stubs, the client image cross-checked against `machineconfig.OperatorImage`).
- [x] **Opt-in LoadBalancer support: a cloud-provider-kind companion action pair (consumer-action wishlist item 2).** Done — design: docs/design/consumer-github-actions.md; history: docs/agent-worklog/consumer-github-actions.md. A start/stop composite pair, placed into `.github/actions/` by the authorized session, that installs the pinned `cloud-provider-kind` release binary (v0.12.0) on the ephemeral runner with its per-asset SHA256 verified against repo-carried pin data — §3.2's never-trust-a-tag rule; a checksum mismatch, a missing pin entry, or an unsupported platform is a hard error, never a fallback. Start removes `node.kubernetes.io/exclude-from-external-load-balancers` from every node of the clusters the create action's `clusters_file` path output points to (an output the placement in this PR adds to the operative create action) (kubeadm labels control-plane nodes with it and the provider honors it — an excluded node is no load balancer backend; kind itself removes the label on single-node clusters (kind#3507) — kind-ocp's default shape — so the removal is what makes worker-bearing shapes work and a no-op on the default one), then runs the provider detached with its log captured under `RUNNER_TEMP`. Composites cannot define `post:`, so stop is its own action: self-sufficient and idempotent under `if: always()`, emitting the captured log through the workflow-command sanitizer and leaving no provider process and no `kindccm-*` container. Opt-in only: `create`, `delete`, and `lib.sh` keep their exact default paths; the default create path never references the provider. The local gate covers the pair (recorded wiring, input refusals, a checksum-failure probe, the lifecycle, stop-without-start); the hosted LB-traffic proof belongs to the hosted self-test round (wishlist item 3), not this one.
  - [x] Stage the pair under `action/` first — location-independent content and a `STAGING.md` placement map — with the create action replacement (the `clusters_file` output) and the self-test workflow migration (its create-output assertion reads the JSON from the `clusters_file` path, so raw clusters JSON crosses no runner-visible `with:`/`env:` value) staged beside it; extend `tools/local-gate.sh` with the pair's step arrays, recorded wiring, the yaml scenario's invariants, and the runner-banner guard.
  - [x] Pin + checksum: v0.12.0 per-asset SHA256s (linux and darwin, amd64 and arm64) recorded as reviewed action data with provenance comments; every refusal path exercised in the gate.
  - [x] Lifecycle: start validates the `clusters_file` input (a path to the single-line clusters JSON) against a private snapshot — the raw credential scan, the JSON validation, and the node-unexclusion's kubectl drive all read the snapshot, never the caller's path again, so a file changing after validation cannot supply entries that never passed it — un-excludes the nodes, launches detached with a deterministic log path, and refuses a second concurrent provider; stop works without start having run, emits the sanitized log, and leaves no provider process or `kindccm-*` container.
  - [x] Gate green end to end on Docker Desktop (`all`) during the round, and the placement session re-ran `yaml`, `smoke`, and `lb` ALL PASS on the placed tree (live create through the action's own scripts, the `clusters_file` output, the provider lifecycle, stop-without-start); the post-placement full `all` follows the kill-create-mid-run scenario fix (PR #33) landing on main, which un-reds that pre-existing scenario.
  - [x] Records: docs/github-actions.md opt-in usage (stop ordered before delete, the output guards, the one-provider-per-job and first-release-tag caveats), the design and worklog entries, and the maintenance.md version/checksum bump procedure.

- [ ] **Advisory pin bumps: the 2026-12-18 v0.5.0 release-cut drifts (2 of 3 this round).** The daily check-pins report named three drifted entries; each is bumped per its own documented procedure (the report text is the authority). Strimzi is externally blocked and stays an open increment below. No check-pins policy change, no master-build override change, no other pin moves. Lands as a draft PR; this round never merges to main itself. History: docs/agent-worklog/pin-drifts.md.
  - [x] Increment 1 — StackRox charts 500.0.1 → 500.0.2 (one appVersion 5.0.2): record the index's versions and digests in `examples/stackrox/chartpins/pins.go`, move every version-named consumer (the example README's pins table — its digests were stale — the §3.9 record, the proof pin-file comment), then run the example once. Done 2026-12-18: the 500.0.1-vs-500.0.2 diff was reviewed over every values key the example and the proof generate — version labels, default image tags (fact 0.4.8 → 0.4.9 behind `collector.famEnabled` and collector 5.0.1 → 5.0.2 — the example renders neither: `collectionMethod: NO_COLLECTION`, `collector.famEnabled` unset), and one template change reported rather than silently bumped: the scanner-v4 DB env rename `POSTGRES_PASSWORD_FILE` → `POSTGRES_PASS_FILE` (ROX-39749), unreachable for the example (`scannerV4.disable: true` in both charts). The discovery escalation check held: 5.0.2 does not carry ROX-7596 (`sensor/common/events/node_role_change.go` absent at the 5.0.2 tag, present on master), so the master-build family override stays — removal remains the owner call. AC: one `go run -buildvcs=true ./examples/stackrox` exit 0 (charts fetched and hash-matching at 500.0.2, Sensor cluster HEALTHY in Central), `make integration-proofs` TestStackRoxSensorRoleDiscovery PASS, `make test` green, `make check-pins` exit 0 with the charts entry current and no new drift.
  - [x] Increment 2 — CO content-dev `:master` re-pin: edit only the drifted feed's `ImagePins` digest in `internal/verify/compliance/pins.go` (operator, openscap, must-gather re-verified unchanged at edit time; BundleImage and the catalog-server pin untouched), then `make pin-compliance-catalog`, committing the regenerated manifests with the pin edit. Done 2026-12-18: five content-dev digest occurrences moved in the CSV, no install-shape change (CSV `compliance-operator.v1.11.0-dev`). AC: `make integration-proofs` TestComplianceOperatorFitness PASS (ProfileBundles ocp4/rhcos4 VALID, one ocp4-cis scan to real results), `make test` green, `make check-pins` exit 0 with the CO workload entry current.
  - [ ] Increment 3 — Strimzi 1.3.2 → 1.4.0: EXTERNALLY BLOCKED 2026-12-18; the round's closing re-check of the tag listing (all 154 active tags) still found only v1.4.0-0 and its timestamped re-publish — no plain v1.4.0. GitHub stable is 1.4.0 (GA 2026-12-14), but the OperatorHub strimzi-1.x channel head is bundle tag v1.4.0-0 (CSV version 1.4.0-0; no plain v1.4.0 bundle exists), and the documented procedure cannot pin it: check-pins's `parseReleaseVersion` refuses a non-plain-X.Y.Z OperatorVersion, semver 1.4.0-0 < 1.4.0 keeps the drift, and the regeneration tool independently refuses a bundle whose CSV version disagrees with OperatorVersion. The drift stays advisory (check-pins exits 0). Unblock path: re-check the bundle tag listing (quay.io/operatorhubio/strimzi-kafka-operator) for a plain v1.4.0 bundle, then move BundleImage, OperatorVersion, KafkaVersion, and KafkaImage together per the Strimzi bundle entry's procedure (the 1.4.0-0 CSV's STRIMZI_KAFKA_IMAGES carries Kafka 4.4.0, new vs the pinned 4.3.2), `make pin-strimzi-catalog`, delete and re-create the clusters, a fresh example run, re-verify the CVE-2026-114349 `max.decompressed.message.bytes` bound against the new Kafka, and the README CSV table update. Accepting pre-GA channel heads was recommended as a policy change but not made — outside the documented procedure; the owner question stays open.


- [x] **Single-source the repository's own version into a VERSION file (owner-ordered).** The kind-ocp release is hardcoded in the create/delete actions' `kind_ocp_version` defaults and spelled again in the docs examples, and it lags every release (v0.5.0 shipped defaulting v0.4.4). One repository-root `VERSION` file becomes the single source: the actions resolve their default from it at run time (composite-action input defaults are static YAML and cannot read files), the explicit `kind_ocp_version` input stays a working override, check-pins reads the file instead of the action defaults, and a release bump becomes one edit. `internal/version` stays build-info-derived — the tag is the build identity; the file feeds actions and docs only. External dependency pins stay per-family in their enforcing files, audited by check-pins where they live; nothing centralizes. install.sh (resolves the newest published release) and the README (its `--version` example is a consumer's explicit pin; the README-recipe round owns that file, fail-closed pinned by tools/release/install_test.go) are untouched. Runs in parallel with the item-3 round: expect and RESOLVE the `action-self-test.yaml` conflict on integration — coordinate in the room, one of the two rounds rebases. Lands as a draft PR; this round never merges to main itself. History: docs/agent-worklog/version-single-source.md.
  - [x] Increment 1 — VERSION + runtime default (actions): the file carries `v0.5.1`, one line; both actions' `kind_ocp_version` input drops its static default and resolves unset-or-empty at run time from the VERSION file bundled with the action (`ACTION_VERSION_FILE` env mapping, no `${{ }}` in `run:`), an explicit non-empty input overriding verbatim (unset and empty are indistinguishable on a runner — both resolve the file); the resolved value passes the same version-token and release-tag guards with fixed refusals — a missing, unreadable, blank, or multiline VERSION file is a hard refusal in the validate step before any tool runs; the shared helper lives in lib.sh; `tools/local-gate.sh` mirrors the resolution (declared-default fallback, the recorded env key sets, a default-resolution install probe against a fixture VERSION, one negative refusal scenario) and its `yaml` and `smoke` batteries pass. `.github/` is authorized-session-only, so the three action files ride the `tools/ci/action-staging/` vehicle with a STAGING.md placement map; the authorized session runs the placement on the draft PR before merge (increment 5), and the gate and check-pins readers hold the operative tree, so the branch's gates pass only once the placement has run.
  - [x] Increment 2 — check-pins reads VERSION: the kind-ocp-release entry's pin comes from the VERSION file, and the no-default structural error becomes the equivalent VERSION check (missing, unreadable, blank, multiline, or not a release-tag token = structural failure naming the file and the run-from-root remedy); the entry stays excluded with the no-self-update reason; the create/delete default-alignment test dissolves into the VERSION read; the go_version default checks and the release-tag coverage are untouched; testdata carries a deliberately different fixture VERSION; `go test ./tools/check-pins/` green, live `make check-pins` exits 0 with the entry present.
  - [x] Increment 3 — docs + records: docs/github-actions.md examples drop the redundant `kind_ocp_version` input — the `uses:` ref plus the bundled VERSION decides, one version spelling per example — and the tested-together-pair and caveat prose follow (the input override still decides when set; the v0.4.x `use_release_binary` ref caveat stays); docs/maintenance.md's consumer-actions bump becomes the single VERSION edit and states the release-round discipline that keeps main HEAD's VERSION naming a published release — a default-resolved nightly self-test on main would otherwise break between the bump and the publish, so the release publishes before the bump lands on main, and the tagged tree's VERSION names the tag, so `uses: …@vX.Y.Z` resolves its own binary; internal/version's package doc records why the file does not feed it; the design record and worklog follow docs/README.md.
  - [x] Increment 4 — validate before normalization (review round one's P1): `ko_resolve_version` holds the version-token and release-tag guards itself, so the validate and install steps check what they consume; the explicit input is checked BEFORE the caller's command substitution can strip a trailing LF (an override ending in a newline is refused exactly as the old validate step refused it); the file is accepted as one release-tag token with at most one terminal LF and checked byte-wise where shell reading would lie — NUL via a tr/cmp compare (command substitution drops NUL bytes), the line count read from the file itself (the substitution strips every trailing LF); check-pins' `readVersionFile` trims exactly one terminal LF, so both readers hold the same contract; regressions in the smoke probes (NUL file, extra blank line, CRLF file, trailing-LF override) and `TestReadVersionFile` (extra blank line flipped to refused, NUL cases added).
  - [x] Increment 5 — one action tree on the PR (review round one's P1 + P2): the gate and check-pins readers hold the operative `.github/actions` tree alone — the staged-wins resolution and the staged-file preflight are gone, and any entry at `tools/ci/action-staging` is a refusal naming both paths — so the merged tree carries one action set, never readers pointing at a staging directory; STAGING.md becomes the pre-merge map for the authorized session on the draft PR: merge the item-3 round (clean at the shared base), copy the staged files over the operative tree, remove the staging directory, rerun the gates, and dispatch the combined self-test while VERSION still names the published v0.5.1. docs/github-actions.md describes the pre-v0.6.0 static-default behavior (v0.5.1's tree defaults to v0.5.1; an unset input there was never a refusal) and marks the v0.6.0 example as resolvable only once that tag is published; maintenance.md states the publish-before-land invariant once.

## 8. Consumer GitHub Actions — design record

Design record moved to docs/design/consumer-github-actions.md (2026-12-15 split; content unchanged — the §8 number is kept so
existing references resolve).

## 9. Pins-staleness CI job — design record

Design record moved to docs/design/pins-staleness-job.md (2026-12-15 split; content unchanged — the §9 number is kept so
existing references resolve).

- [x] **Per-layer image overrides through layer settings (review P0-2's escape hatch).** Standing behavior: reference.md's Configuration; the digest-only policy is §3.2's; history: docs/agent-worklog/image-overrides.md.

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
