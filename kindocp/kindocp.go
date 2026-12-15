// Package kindocp is the façade over the provisioning loop: it creates N
// clusters, applies the configured layers, and verifies the result. New
// supplies the shipped defaults; Options overrides them for tests or
// alternate runtimes.
package kindocp

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"k8s.io/client-go/kubernetes"

	"github.com/guzalv/kind-ocp/config"
	"github.com/guzalv/kind-ocp/internal/builtin"
	"github.com/guzalv/kind-ocp/internal/kube"
	kindprov "github.com/guzalv/kind-ocp/internal/provider/kind"
	"github.com/guzalv/kind-ocp/internal/state"
	"github.com/guzalv/kind-ocp/layers"
	"github.com/guzalv/kind-ocp/provider"
)

// Options configures a Client. Config is required; Registry and Provisioner
// default to the shipped implementations.
type Options struct {
	Config      *config.Config
	Registry    *layers.Registry
	Provisioner provider.Provisioner
	Log         *slog.Logger
}

// Client drives cluster lifecycle for one resolved configuration.
type Client struct {
	// cfg is a snapshot taken at construction, so later mutations of the
	// caller's copy cannot re-scope a live Client.
	cfg   *config.Config
	reg   *layers.Registry
	prov  provider.Provisioner
	log   *slog.Logger
	store *state.Store

	// clientset is a field so tests can substitute a fake; production
	// callers get kube.NewClientset, whose transport refuses redirects,
	// so requests can never be re-sent to an endpoint a redirect chose.
	clientset func(kubeconfigPath string) (kubernetes.Interface, error)
}

// New builds a Client and opens the per-prefix state store. The prefix is
// validated even for library-constructed Configs, so an unvalidated prefix
// can never reach a filesystem join under the state root. The Config is
// snapshotted; the caller may mutate its copy afterwards freely.
func New(opts Options) (*Client, error) {
	if opts.Config == nil {
		return nil, errors.New("kindocp: Config is required")
	}
	cfg := opts.Config.Clone()
	if err := config.ValidatePrefix(cfg.Prefix); err != nil {
		return nil, fmt.Errorf("kindocp: %w", err)
	}
	if cfg.StateRoot == "" {
		return nil, errors.New("kindocp: Config.StateRoot is required")
	}
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	if opts.Registry == nil {
		opts.Registry = builtin.NewRegistry()
	}
	if opts.Provisioner == nil {
		prov, err := kindprov.New(opts.Log)
		if err != nil {
			return nil, err
		}
		opts.Provisioner = prov
	}
	return &Client{
		cfg:       cfg,
		reg:       opts.Registry,
		prov:      opts.Provisioner,
		log:       opts.Log,
		store:     state.Open(filepath.Join(cfg.StateRoot, cfg.Prefix)),
		clientset: kube.NewClientset,
	}, nil
}

// StateRoot returns the per-prefix state directory path.
func (c *Client) StateRoot() string { return c.store.Root() }

// Record is the create result for one cluster: what kind-ocp provisioned
// and applied.
type Record struct {
	Name          string    `json:"name"`
	Context       string    `json:"context"`
	Profile       string    `json:"profile"`
	Layers        []string  `json:"layers"`
	KindNodeImage string    `json:"kindNodeImage"`
	Status        string    `json:"status"`
	CreatedAt     time.Time `json:"createdAt"`
	// Workers is the worker node count the cluster was created with
	// (0 for the single-node shape every earlier kind-ocp created).
	Workers    int    `json:"workers,omitempty"`
	InstanceID string `json:"instanceId,omitempty"`
}

// Record statuses.
const (
	// RecordStatusPending marks a cluster whose create run did not finish;
	// the layers may be partially applied.
	RecordStatusPending = "pending"
	// RecordStatusComplete marks a cluster whose create run applied every
	// layer.
	RecordStatusComplete = "complete"
)

func fromStateRecord(r state.Record) Record {
	return Record{
		Name:          r.Name,
		Context:       r.Context,
		Profile:       r.Profile,
		Layers:        r.Layers,
		KindNodeImage: r.KindNodeImage,
		Status:        r.Status,
		CreatedAt:     r.CreatedAt,
		Workers:       r.Workers,
		InstanceID:    r.InstanceID,
	}
}

// Create creates every configured cluster and applies its layers: all N
// clusters in one concurrent wave. On failure the error names each failing
// cluster and step in plan order; clusters are left in place for debugging
// (AC-1.7). The wave runs to completion and aggregates: an error in one
// cluster — cluster 1 included — neither cancels the others mid-layer nor
// hides their outcomes behind the first failure.
//
// Every cluster starts in the same wave because nothing cluster-scoped is
// shared ahead of it: kind's network-ensure is concurrency-safe by design
// (an already-exists creation error is tolerated), and the Docker daemon
// deduplicates concurrent pulls of the same digest, so a sequential first
// cluster would shield nothing at roughly twice the run's wall time.
//
// Every profile is resolved — and every defined profile validated against
// the registry, selected or not — before the first cluster is provisioned,
// so a mistake fails before any cluster exists. An existing cluster is
// reused only when its state record matches the request and the live
// cluster is the instance the record is bound to; anything else is rejected
// with instructions to delete and re-create, because kind-ocp never removes
// or upgrades applied layers.
func (c *Client) Create(ctx context.Context) ([]Record, error) {
	plans, err := c.planClusters()
	if err != nil {
		return nil, err
	}
	// Cancellation is checked before any side effect runs, the state
	// boundary included.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// The image-building prerequisite (the docker runtime's buildx
	// plugin) is probed once, here, and only when a selected layer
	// builds images: a profile that builds nothing never depends on
	// it. Pure-reuse runs are probed too — layers rebuild their
	// images on every apply, reused cluster included.
	if err := c.checkBuildPrereq(ctx, plans); err != nil {
		return nil, err
	}
	// The store root is ensured — and the state boundary verified — once,
	// before the fan-out: concurrent per-cluster walks then only find an
	// already-marked root, and a refused state root never reaches the host
	// tune below.
	if _, err := c.store.EnsureRoot(); err != nil {
		return nil, err
	}
	// Persist the intended cluster count before anything is provisioned:
	// Verify's whole-prefix assertion reads this expectation (the CLI
	// reads no create-only values outside create), and an interrupted
	// create leaves the shortfall visible to the next verify.
	if err := c.store.SetExpectedClusters(len(plans)); err != nil {
		return nil, err
	}
	// The host tune the runtime asks for (kind's node containers need the
	// inotify instances): once per run, best-effort, and only from a
	// provisioner that implements the capability, so a test double or a
	// remote runtime never changes host settings.
	if raiser, ok := c.prov.(provider.HostLimitRaiser); ok {
		raiser.RaiseHostLimits(ctx)
	}

	// records and errs are indexed by plan position: no goroutine shares a
	// slice header, and the result order is the plan order.
	records := make([]Record, len(plans))
	errs := make([]error, len(plans))

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var wg sync.WaitGroup
	for i, plan := range plans {
		wg.Add(1)
		go func(i int, plan clusterPlan) {
			defer wg.Done()
			rec, err := c.createCluster(ctx, plan)
			if err != nil {
				// Reported, not returned early: the wave runs to
				// completion so no in-flight layer application is
				// cancelled out from under its record.
				errs[i] = fmt.Errorf("cluster %s: %w", plan.name, err)
				return
			}
			records[i] = fromStateRecord(rec)
		}(i, plan)
	}
	wg.Wait()

	if err := errors.Join(errs...); err != nil {
		// The successful clusters are still reported alongside the error.
		return nonNilRecords(records), err
	}
	return records, nil
}

func nonNilRecords(records []Record) []Record {
	out := make([]Record, 0, len(records))
	for _, rec := range records {
		if rec.Name != "" {
			out = append(out, rec)
		}
	}
	return out
}

// clusterPlan is one cluster's fully-resolved create intent.
type clusterPlan struct {
	name       string
	profile    string
	layerNames []string
}

// checkBuildPrereq probes the image-building prerequisite the runtime
// carries (provider.BuildPrereqChecker) when — and only when — the
// resolved layer set includes a layer that builds images, so profile
// minimal never depends on the docker runtime's buildx plugin. The
// plans are unioned across clusters: one building cluster in a
// multi-cluster config aborts the whole run, like every other
// planClusters-validated mistake, rather than failing mid-wave with
// the other clusters half-created.
func (c *Client) checkBuildPrereq(ctx context.Context, plans []clusterPlan) error {
	checker, ok := c.prov.(provider.BuildPrereqChecker)
	if !ok {
		// A runtime without the capability owns its own
		// prerequisites.
		return nil
	}
	var building []string
	for _, plan := range plans {
		for _, name := range plan.layerNames {
			if slices.Contains(building, name) {
				continue
			}
			l, ok := c.reg.Get(name)
			if !ok {
				// planClusters already validated this; guard anyway.
				return fmt.Errorf("layer %s is not registered", name)
			}
			if _, ok := l.(layers.ImageBuildingLayer); ok {
				building = append(building, name)
			}
		}
	}
	if len(building) == 0 {
		return nil
	}
	if err := checker.CheckBuildPrereq(ctx); err != nil {
		// The runtime's error carries its own remedy (the kind
		// provisioner names the buildx plugin and its install URL);
		// this side names the layers that pulled the requirement in
		// and the profile escape.
		return fmt.Errorf("the selected layer(s) %s build images: %w — otherwise use a profile that builds nothing (for example minimal)",
			strings.Join(building, ", "), err)
	}
	return nil
}

// planClusters validates the create-only configuration and resolves every
// cluster's profile up front, so a mistake in the last cluster's profile
// leaves nothing behind.
func (c *Client) planClusters() ([]clusterPlan, error) {
	if err := c.cfg.ValidateCreate(); err != nil {
		return nil, err
	}
	// Every layers section must name a registered layer: a typo'd or
	// stale section name would otherwise be a silently ignored key.
	// Sorted for a deterministic error when several sections are unknown.
	sections := make([]string, 0, len(c.cfg.Layers))
	for name := range c.cfg.Layers {
		sections = append(sections, name)
	}
	sort.Strings(sections)
	for _, name := range sections {
		if _, ok := c.reg.Get(name); !ok {
			return nil, fmt.Errorf("layers section %q matches no registered layer (registered: %s)",
				name, strings.Join(c.reg.Names(), ", "))
		}
	}
	// Every profile the config defines must resolve, selected or not: a
	// typo in an unselected profile's layer list would otherwise surface
	// only on the run that selects it — or never. Sorted for a
	// deterministic error when several profiles are wrong.
	defined := make([]string, 0, len(c.cfg.Profiles))
	for name := range c.cfg.Profiles {
		defined = append(defined, name)
	}
	sort.Strings(defined)
	for _, name := range defined {
		if _, err := layers.LayerNamesForProfile(c.reg, name, c.cfg.Profiles); err != nil {
			return nil, err
		}
	}
	names := c.cfg.ClusterNames()
	plans := make([]clusterPlan, 0, len(names))
	for _, name := range names {
		profile := c.cfg.ProfileFor(name)
		layerNames, err := layers.LayerNamesForProfile(c.reg, profile, c.cfg.Profiles)
		if err != nil {
			return nil, fmt.Errorf("cluster %s: resolving profile %q: %w", name, profile, err)
		}
		if err := c.validatePlanLayers(clusterPlan{name: name, profile: profile, layerNames: layerNames}); err != nil {
			return nil, err
		}
		plans = append(plans, clusterPlan{name: name, profile: profile, layerNames: layerNames})
	}
	return plans, nil
}

// validatePlanLayers refuses a composition create cannot apply, before
// anything is provisioned: a selected layer missing a prerequisite,
// and an invalid or unknown setting of a selected layer. Unselected
// layers' settings stay apply-time concerns (the round's non-goal).
func (c *Client) validatePlanLayers(plan clusterPlan) error {
	selected := make(map[string]bool, len(plan.layerNames))
	for _, name := range plan.layerNames {
		selected[name] = true
	}
	// The same inputs Apply decodes from: the raw sections and the
	// resolved composition (scc-admission's decode reads LayerNames).
	env := layers.Env{Settings: c.cfg.Layers, LayerNames: plan.layerNames}
	for _, name := range plan.layerNames {
		l, ok := c.reg.Get(name)
		if !ok {
			// LayerNamesForProfile already validated this; guard anyway.
			return fmt.Errorf("layer %s is not registered", name)
		}
		if req, ok := l.(layers.PrerequisiteLayer); ok {
			for _, pre := range req.Prerequisites() {
				if !selected[pre] {
					return fmt.Errorf("cluster %s: profile %q selects layer %q, which requires layer %q — add %q to the profile; kind-ocp never adds a layer you did not select",
						plan.name, plan.profile, name, pre, pre)
				}
			}
		}
		if v, ok := l.(layers.SettingsValidatingLayer); ok {
			if err := v.ValidateSettings(env); err != nil {
				return fmt.Errorf("cluster %s: %w", plan.name, err)
			}
		}
		// A layer without the capability keeps its section apply-time:
		// the embedding API's contract is that a layer consumes its
		// own section through Env.DecodeSettings. Every in-tree
		// settings-less layer implements the capability to refuse any
		// section, so only out-of-tree layers stay apply-time.
	}
	return nil
}

func (c *Client) createCluster(ctx context.Context, plan clusterPlan) (state.Record, error) {
	log := c.log.With("cluster", plan.name)

	kubeconfigPath, err := c.store.KubeconfigPath(plan.name)
	if err != nil {
		return state.Record{}, err
	}

	workers := c.cfg.WorkersFor(plan.name)
	created, err := c.prov.Create(ctx, provider.CreateOptions{
		Name:           plan.name,
		NodeImage:      c.cfg.KindNodeImage,
		KubeconfigPath: kubeconfigPath,
		Workers:        workers,
	})
	if err != nil {
		return state.Record{}, fmt.Errorf("provisioning kind cluster: %w", err)
	}

	createdAt := time.Now().UTC()
	// previousID is the instance ID the existing record is bound to;
	// non-empty on every reuse (the reuse check rejects unbound records),
	// so a retry rewrites its pending record without losing the binding.
	var previousID string
	if created {
		log.Info("created kind cluster")
	} else {
		log.Info("reusing existing kind cluster")
		previous, err := c.checkReuseCompatible(ctx, plan, kubeconfigPath)
		if err != nil {
			return state.Record{}, err
		}
		if !previous.CreatedAt.IsZero() {
			createdAt = previous.CreatedAt
		}
		previousID = previous.InstanceID
	}

	rec := state.Record{
		Name:          plan.name,
		Context:       "kind-" + plan.name,
		Profile:       plan.profile,
		Layers:        plan.layerNames,
		KindNodeImage: c.cfg.KindNodeImage,
		Status:        state.StatusPending,
		CreatedAt:     createdAt,
		Workers:       workers,
		InstanceID:    previousID,
	}
	// The pending record marks the cluster as managed before anything slow
	// runs: a create that dies mid-layer leaves an honest marker a retry
	// reconciles from. On the fresh path it is unbound until the API
	// answers below, and an unbound record is never re-adopted.
	if err := c.store.WriteRecord(rec); err != nil {
		return state.Record{}, fmt.Errorf("writing state record: %w", err)
	}

	// One bounded readiness check before any layer runs. kind's internal
	// wait reports a timeout as success, so it is deliberately not used.
	// The gate requires the node count this create asked for (control
	// plane plus workers): a worker registers after the control plane,
	// and a one-node answer must not open a worker-bearing cluster's
	// layers — the one-pass node-labels layer would miss the worker and
	// its pool would never count it.
	if err := c.waitNodesReady(ctx, kubeconfigPath, workers); err != nil {
		return state.Record{}, fmt.Errorf("waiting for nodes Ready: %w", err)
	}

	// The API just proved responsive; bind the record to this instance
	// before any layer runs, so a same-named replacement can never be
	// mistaken for the recorded one.
	instanceID, err := c.clusterInstanceID(ctx, kubeconfigPath)
	if err != nil {
		return state.Record{}, fmt.Errorf("identifying cluster instance: %w", err)
	}
	if previousID != "" && instanceID != previousID {
		return state.Record{}, errors.New(
			"the cluster with this name was replaced while this run was converging it " +
				"(same name, different instance) — delete and re-create; " + recoverNote)
	}
	rec.InstanceID = instanceID
	if err := c.store.WriteRecord(rec); err != nil {
		return state.Record{}, fmt.Errorf("writing state record: %w", err)
	}

	env := layers.Env{
		ClusterName:    plan.name,
		ContextName:    rec.Context,
		KubeconfigPath: kubeconfigPath,
		Log:            log,
		Settings:       c.cfg.Layers,
		LayerNames:     plan.layerNames,
	}
	for _, layerName := range plan.layerNames {
		l, ok := c.reg.Get(layerName)
		if !ok {
			// planClusters already validated this; guard anyway.
			return state.Record{}, fmt.Errorf("layer %s is not registered", layerName)
		}
		// The cache service is bound per layer: a layer's callback can
		// only address its own cache directory.
		env.CacheDir = c.store.CacheDirFor(layerName)
		// The image services are bound only when the provisioner carries
		// the optional capabilities: a runtime that cannot build or
		// import images leaves the service unset, and a layer that needs
		// it refuses to run rather than half-run.
		env.BuildImage = nil
		env.LoadImage = nil
		env.PullImage = nil
		if builder, ok := c.prov.(provider.ImageBuilder); ok {
			env.BuildImage = builder.BuildImage
		}
		if loader, ok := c.prov.(provider.ImageLoader); ok {
			clusterName := plan.name
			env.LoadImage = func(ctx context.Context, imageRef string) error {
				return loader.LoadImage(ctx, clusterName, imageRef)
			}
		}
		if puller, ok := c.prov.(provider.ImagePuller); ok {
			clusterName := plan.name
			env.PullImage = func(ctx context.Context, imageRef string) error {
				return puller.PullImage(ctx, clusterName, imageRef)
			}
		}
		if err := l.Apply(ctx, env); err != nil {
			return state.Record{}, fmt.Errorf("layer %s: %w", layerName, err)
		}
		log.Info("applied layer", "layer", layerName)
	}

	rec.Status = state.StatusComplete
	if err := c.store.WriteRecord(rec); err != nil {
		return state.Record{}, fmt.Errorf("writing state record: %w", err)
	}
	return rec, nil
}

// checkReuseCompatible rejects reusing an existing cluster that does not
// match what this run requests: kind-ocp never removes or upgrades applied
// layers, so a mismatched reuse would leave layers verify no longer checks.
// The record must also be bound to the live cluster — a cluster re-created
// under the same name is a different instance, and an unbound record cannot
// prove anything about the cluster that now carries the name. Both are
// rejected; the cluster is kept, never deleted here.
func (c *Client) checkReuseCompatible(ctx context.Context, plan clusterPlan, kubeconfigPath string) (state.Record, error) {
	rec, found, err := c.store.Record(plan.name)
	if err != nil {
		return state.Record{}, err
	}
	if !found {
		return state.Record{}, errors.New(
			"cluster exists but is not managed by kind-ocp (no state record); " +
				"if it is a leftover, delete it first — " + recoverNote)
	}
	if rec.KindNodeImage != c.cfg.KindNodeImage {
		return state.Record{}, fmt.Errorf(
			"existing cluster was created with node image %q, requested %q; "+
				"kind-ocp does not upgrade nodes in place — delete and re-create",
			rec.KindNodeImage, c.cfg.KindNodeImage)
	}
	if rec.Workers != c.cfg.WorkersFor(plan.name) {
		return state.Record{}, fmt.Errorf(
			"existing cluster was created with %d worker node(s), requested %d; "+
				"kind-ocp does not add or remove nodes on reuse — delete and re-create",
			rec.Workers, c.cfg.WorkersFor(plan.name))
	}
	if rec.Profile != plan.profile || !slices.Equal(rec.Layers, plan.layerNames) {
		return state.Record{}, fmt.Errorf(
			"existing cluster has profile %q applied, requested %q; "+
				"kind-ocp does not add or remove layers on reuse — delete and re-create",
			rec.Profile, plan.profile)
	}
	if rec.InstanceID == "" {
		return state.Record{}, errors.New(
			"the state record for this cluster is not bound to a cluster instance " +
				"(its create run was interrupted before the cluster identity was recorded); " +
				"kind-ocp cannot prove the live cluster is the one it recorded — " +
				"delete and re-create; " + recoverNote)
	}
	live, err := c.clusterInstanceID(ctx, kubeconfigPath)
	if err != nil {
		return state.Record{}, fmt.Errorf("checking cluster identity: %w", err)
	}
	if live != rec.InstanceID {
		return state.Record{}, fmt.Errorf(
			"existing cluster has the same name but is a different instance than the one in state " +
				"(it was probably deleted and re-created outside kind-ocp) — delete and re-create; " + recoverNote)
	}
	return rec, nil
}

// waitNodesReady holds the create open until every node the provisioner
// was asked for — the control plane plus the cluster's worker count —
// is Ready, so worker-bearing clusters never run their layers before
// the worker has joined.
func (c *Client) waitNodesReady(ctx context.Context, kubeconfigPath string, workers int) error {
	cs, err := c.clientset(kubeconfigPath)
	if err != nil {
		return err
	}
	return kube.WaitForNodesReady(ctx, cs, workers+1, c.cfg.Timeouts.NodeReady)
}

// clusterInstanceID reads the live cluster's instance identifier, bounded
// by the node-ready timeout so a stalled response cannot hang the caller.
func (c *Client) clusterInstanceID(ctx context.Context, kubeconfigPath string) (string, error) {
	cs, err := c.clientset(kubeconfigPath)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeouts.NodeReady)
	defer cancel()
	return kube.ClusterInstanceID(ctx, cs)
}

// DeleteOptions overrides Delete's defaults; the zero value is the
// normal, proof-required run.
type DeleteOptions struct {
	// Recover removes every generated-shape cluster without the
	// ownership proof — the recovery path for interrupted creates: a
	// half-created cluster carries no record, and a create that died
	// before the API answered leaves a record with no instance
	// binding. Only the ownership proof is skipped: the state
	// boundary, the pinned-tree checks, and the exact generated shape
	// all still hold.
	Recover bool
}

// ErrUnproven marks a delete refusal where kind-ocp cannot prove it
// owns a cluster matching the prefix's generated shape. DeleteOptions
// with Recover set removes exactly what these refusals protect.
var ErrUnproven = errors.New("cannot prove kind-ocp owns every cluster matching this prefix")

// recoverNote names the recovery path in every create refusal whose
// remedy a plain delete cannot deliver: delete requires proof of
// ownership, and the cluster these refusals leave behind cannot be
// proven.
const recoverNote = "kind-ocp delete --recover removes it without the ownership proof"

// deleteRecovery closes a delete refusal: the run is all-or-nothing,
// so the note can promise the failure state.
const deleteRecovery = "nothing was deleted; re-run delete with --recover to remove it without the ownership proof"

// Delete removes every cluster whose name has the exact generated shape
// <prefix>-<positive integer> — including clusters left over from a run with
// a larger count — and clears the whole per-prefix state directory. Names of
// other prefixes are never touched, including overlapping ones. Both halves
// are idempotent (AC-1.5).
//
// Deletion is proof-required: a live cluster is removed only when its state
// record exists and is bound to the live cluster instance
// (record.InstanceID equals the live kube-system UID, read through the
// state-tree kubeconfig). Every matching cluster is proven before anything
// is deleted, so the run is all-or-nothing: the wrong Docker context or a
// same-named foreign cluster leaves both the cluster and the local records
// intact, and one unproven candidate aborts the run wrapping ErrUnproven
// and naming --recover. Records whose clusters are already gone (removed
// outside kind-ocp) are cleaned up with the tree. DeleteOptions with
// Recover set removes every matching cluster without the proof — the
// recovery path for interrupted creates — returning what it removed.
//
// The state boundary is checked before any lifecycle side effect: a state
// directory that exists but is not verifiably kind-ocp state is never
// removed, so delete refuses to run rather than strand unrecognized state
// behind the clusters. The deletion stays pinned to the verified tree — the
// directory is held open and compared before every handoff and before
// cleanup — so a tree that replaces it at the same path mid-deletion (or an
// ancestor alias re-pointed) is a refusal, never a tree to write into or
// remove. When no state exists, the first handoff prepares the tree
// exclusively, so state that appears in between is a refusal rather than an
// adoption.
func (c *Client) Delete(ctx context.Context, opts ...DeleteOptions) ([]string, error) {
	recover := false
	for _, o := range opts {
		recover = recover || o.Recover
	}
	removal, err := c.store.RemovableRoot()
	if err != nil {
		return nil, fmt.Errorf("refusing to delete: %w", err)
	}
	defer func() { _ = removal.Close() }()
	clusters, err := c.prov.List(ctx)
	if err != nil {
		return nil, err
	}
	var candidates []string
	for _, name := range clusters {
		if !config.IsGeneratedClusterName(c.cfg.Prefix, name) {
			continue
		}
		candidates = append(candidates, name)
	}
	// Sorted: the run is all-or-nothing, so its refusal names the
	// first unproven candidate deterministically.
	sort.Strings(candidates)
	if !recover {
		if err := c.proveOwnership(ctx, removal, candidates); err != nil {
			return nil, err
		}
	}
	var deleted []string
	for _, name := range candidates {
		// The kubeconfig path is resolved and preflighted under the tree
		// this deletion is pinned to, before it reaches the provisioner:
		// kind's locking creates a missing parent directory 0755 — which
		// the boundary checks would (rightly) refuse. Remove clears
		// whatever this had to create.
		kubeconfigPath, err := removal.KubeconfigPath(name)
		if err != nil {
			return deleted, err
		}
		if err := c.prov.Delete(ctx, name, kubeconfigPath); err != nil {
			return deleted, err
		}
		deleted = append(deleted, name)
		c.log.Info("deleted kind cluster", "cluster", name)
	}
	if err := removal.Remove(); err != nil {
		return deleted, err
	}
	return deleted, nil
}

// proveOwnership refuses the delete run when any candidate cannot be
// proven kind-ocp's own: its state record must exist, be bound to a
// cluster instance, and match the live cluster's identity read through
// the state-tree kubeconfig. It runs before anything is deleted, so
// the run is all-or-nothing: one unproven candidate leaves every
// cluster and the whole state tree in place. Every refusal wraps
// ErrUnproven and names the recovery path.
func (c *Client) proveOwnership(ctx context.Context, removal *state.Removal, candidates []string) error {
	for _, name := range candidates {
		rec, found, err := removal.Record(name)
		if err != nil {
			return fmt.Errorf("refusing to delete: %w: reading the state record for %s failed: %w",
				ErrUnproven, name, err)
		}
		if !found {
			return fmt.Errorf("refusing to delete: %w: cluster %s matches the generated shape for prefix %q but has no kind-ocp state record (another Docker context, a foreign cluster, or an interrupted create); %s",
				ErrUnproven, name, c.cfg.Prefix, deleteRecovery)
		}
		if rec.InstanceID == "" {
			return fmt.Errorf("refusing to delete: %w: the state record for %s is not bound to a cluster instance (its create run was interrupted before the cluster identity was recorded); %s",
				ErrUnproven, name, deleteRecovery)
		}
		kubeconfigPath, err := removal.CheckKubeconfig(name)
		if err != nil {
			return fmt.Errorf("refusing to delete: %w: reading the identity of %s through its state kubeconfig failed: %w; %s",
				ErrUnproven, name, err, deleteRecovery)
		}
		live, err := c.clusterInstanceID(ctx, kubeconfigPath)
		if err != nil {
			return fmt.Errorf("refusing to delete: %w: reading the identity of %s failed: %w; %s",
				ErrUnproven, name, err, deleteRecovery)
		}
		if live != rec.InstanceID {
			return fmt.Errorf("refusing to delete: %w: the live cluster %s is a different instance than the one in state (it was probably deleted and re-created outside kind-ocp, or this is another Docker context's cluster); %s",
				ErrUnproven, name, deleteRecovery)
		}
	}
	return nil
}

// ClusterInfo describes one prefix-scoped cluster for list output.
type ClusterInfo struct {
	Name    string   `json:"name"`
	Context string   `json:"context"`
	State   string   `json:"state"` // "running" or "missing"
	Managed bool     `json:"managed"`
	Status  string   `json:"status"` // record status: "complete" or "pending"
	Profile string   `json:"profile"`
	Layers  []string `json:"layers"`
}

// List returns the union of prefix-scoped clusters known to the provisioner
// and recorded in state, sorted by name.
func (c *Client) List(ctx context.Context) ([]ClusterInfo, error) {
	clusters, err := c.prov.List(ctx)
	if err != nil {
		return nil, err
	}

	recs, err := c.store.Records()
	if err != nil {
		return nil, err
	}
	byName := make(map[string]*ClusterInfo, len(recs))
	for _, rec := range recs {
		byName[rec.Name] = &ClusterInfo{
			Name:    rec.Name,
			Context: rec.Context,
			State:   "missing",
			Managed: true,
			Status:  rec.Status,
			Profile: rec.Profile,
			Layers:  rec.Layers,
		}
	}
	for _, name := range clusters {
		if !config.IsGeneratedClusterName(c.cfg.Prefix, name) {
			continue
		}
		info, ok := byName[name]
		if !ok {
			info = &ClusterInfo{Name: name, Context: "kind-" + name}
			byName[name] = info
		}
		info.State = "running"
	}

	out := make([]ClusterInfo, 0, len(byName))
	for _, info := range byName {
		out = append(out, *info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// CheckStatus is the outcome of one verify check.
type CheckStatus string

// Check outcomes.
const (
	StatusPass    CheckStatus = "PASS"
	StatusFail    CheckStatus = "FAIL"
	StatusSkipped CheckStatus = "SKIP"
)

// CheckResult is one line of verify output.
type CheckResult struct {
	Cluster string      `json:"cluster"`
	Check   string      `json:"check"`
	Status  CheckStatus `json:"status"`
	Detail  string      `json:"detail"`
}

// Verify runs the global checks and every recorded layer's Verify for the
// named clusters (all prefix-scoped clusters when names is empty). A
// failing check is reported as FAIL with detail; only structural problems
// (unknown cluster name, no clusters at all) return an error.
//
// The whole-prefix form (no names) is the audit form: it opens with the
// cluster-count assertion — every cluster the last create set out to build,
// per the expectation create persisted, must be in the inventory — so a
// cluster whose container and state record both vanished FAILs instead of
// dropping out of the checks. The assertion runs before the empty-inventory
// refusal, so with every cluster vanished the FAIL is not hidden behind a
// structural error. The named form keeps targeted semantics and runs no
// count assertion.
//
// Verify reports management state explicitly: an unmanaged cluster FAILs
// "managed-state", an unfinished create FAILs "create-status", and a record
// not bound to the live cluster instance FAILs "instance-id". Every
// record-derived check reads one current record snapshot after selection,
// so a record removed or replaced mid-verify fails against current state
// instead of passing checks written for stale data.
func (c *Client) Verify(ctx context.Context, names []string) ([]CheckResult, error) {
	infos, err := c.List(ctx)
	if err != nil {
		return nil, err
	}
	var results []CheckResult
	if len(names) == 0 {
		// The count assertion first — it is the only check that can see a
		// cluster that vanished entirely (list selects from the inventory,
		// and nothing else names it). With every cluster gone it FAILs and
		// the results are returned without the structural error; any other
		// empty-inventory outcome keeps the structural error.
		count := c.checkExpectedClusters(infos)
		results = append(results, count)
		if len(infos) == 0 && count.Status != StatusFail {
			return nil, fmt.Errorf("no clusters with prefix %q (run create first)", c.cfg.Prefix)
		}
	} else if len(infos) == 0 {
		return nil, fmt.Errorf("no clusters with prefix %q (run create first)", c.cfg.Prefix)
	}
	if len(names) > 0 {
		byName := make(map[string]ClusterInfo, len(infos))
		for _, info := range infos {
			byName[info.Name] = info
		}
		var filtered []ClusterInfo
		selected := make(map[string]bool, len(names))
		for _, want := range names {
			info, ok := byName[want]
			if !ok {
				return nil, fmt.Errorf("unknown cluster %q (known: %s)", want, joinNames(infos))
			}
			if selected[want] {
				// A repeated name would reach the cross-cluster check as
				// two peers that are one cluster: the pair count would be
				// satisfied with nothing to connect to.
				return nil, fmt.Errorf("cluster %q is named more than once; name each cluster once", want)
			}
			selected[want] = true
			filtered = append(filtered, info)
		}
		infos = filtered
	}

	var clusters []verifiedCluster
	for _, info := range infos {
		rs, vc := c.verifyCluster(ctx, info)
		results = append(results, rs...)
		clusters = append(clusters, vc)
	}
	// The cross-cluster check runs after the per-cluster checks, over
	// the clusters whose identity checks passed (§3.6).
	results = append(results, c.checkCrossClusterNodePort(ctx, clusters)...)
	return results, nil
}

func (c *Client) verifyCluster(ctx context.Context, info ClusterInfo) ([]CheckResult, verifiedCluster) {
	log := c.log.With("cluster", info.Name)
	var results []CheckResult
	vc := verifiedCluster{name: info.Name}

	if info.State != "running" {
		results = append(results, CheckResult{
			Cluster: info.Name,
			Check:   "cluster-running",
			Status:  StatusFail,
			Detail:  "cluster does not exist in the provisioner (state record exists); delete and re-create",
		})
		return results, vc
	}

	// Make sure the kubeconfig exists in state even for clusters kind-ocp
	// did not create this run.
	kubeconfigPath, err := c.store.KubeconfigPath(info.Name)
	if err != nil {
		results = append(results, CheckResult{
			Cluster: info.Name,
			Check:   "kubeconfig",
			Status:  StatusFail,
			Detail:  err.Error(),
		})
		return results, vc
	}
	vc.kubeconfigPath = kubeconfigPath
	if err := c.prov.ExportKubeconfig(ctx, info.Name, kubeconfigPath); err != nil {
		results = append(results, CheckResult{
			Cluster: info.Name,
			Check:   "kubeconfig",
			Status:  StatusFail,
			Detail:  err.Error(),
		})
		return results, vc
	}

	// The readiness LIST runs before the record is read, and the
	// record's worker expectation is applied to its collected result
	// after the read: a record that vanishes or changes during the
	// LIST must FAIL managed-state against current state, never pass
	// checks written for a stale snapshot. One LIST, one record read.
	// The readiness check still runs on every running cluster: a
	// record that cannot be read leaves its own one-node minimum and
	// fails managed-state just below.
	readyResult, readyCount := c.checkNodesReady(ctx, info, kubeconfigPath)
	rec, found, err := c.store.Record(info.Name)
	if err == nil && found && readyResult.Status == StatusPass && readyCount < rec.Workers+1 {
		readyResult.Status = StatusFail
		readyResult.Detail = fmt.Sprintf("%d node(s) Ready, want at least %d — the state record says this cluster was created with %d worker node(s) and a recorded node no longer answers; delete and re-create", readyCount, rec.Workers+1, rec.Workers)
	}
	results = append(results, readyResult)
	if err != nil {
		// A read that fails now must not silently skip the
		// record-derived checks.
		results = append(results, CheckResult{
			Cluster: info.Name,
			Check:   "managed-state",
			Status:  StatusFail,
			Detail:  fmt.Sprintf("reading the state record: %v", err),
		})
		return results, vc
	}
	if !found {
		results = append(results, CheckResult{
			Cluster: info.Name,
			Check:   "managed-state",
			Status:  StatusFail,
			Detail:  "cluster exists but has no kind-ocp state record (unmanaged); delete it or re-create it with kind-ocp",
		})
		return results, vc
	}

	recordResults, stop := c.checkRecordIdentity(ctx, info.Name, rec, kubeconfigPath)
	results = append(results, recordResults...)
	if stop {
		return results, vc
	}
	// The record is bound to the live cluster: this cluster may take
	// part in the cross-cluster check, and the check's mutations stay
	// bound to exactly this instance.
	vc.instanceID = rec.InstanceID

	// No CacheDir or LoadImage here, by design: Verify leaves no state
	// behind, and a layer whose Verify needs either must fail rather than
	// create state or load images during a verify run.
	env := layers.Env{
		ClusterName: info.Name,
		ContextName: rec.Context,
		// Bound to the instance checkRecordIdentity just confirmed: a
		// kubeconfig replaced between that check and the layer's load
		// cannot turn the probe into a mutation of an unverified
		// replacement.
		ClusterInstanceID: rec.InstanceID,
		KubeconfigPath:    kubeconfigPath,
		Log:               log,
		Settings:          c.cfg.Layers,
		// The recorded composition, so a layer whose check depends on
		// what else was applied resolves the same list the create path
		// did.
		LayerNames: rec.Layers,
	}
	for _, layerName := range rec.Layers {
		l, ok := c.reg.Get(layerName)
		if !ok {
			results = append(results, CheckResult{
				Cluster: info.Name,
				Check:   "layer:" + layerName,
				Status:  StatusFail,
				Detail:  "layer is not registered in this kind-ocp build",
			})
			continue
		}
		result := CheckResult{Cluster: info.Name, Check: "layer:" + layerName, Status: StatusPass}
		if err := l.Verify(ctx, env); err != nil {
			result.Status = StatusFail
			result.Detail = err.Error()
		}
		results = append(results, result)
	}
	return results, vc
}

// checkRecordIdentity verifies that the record describes the live cluster,
// from the snapshot the caller read after the readiness LIST — the one read
// that drives every record-derived check. It FAILs
// create-status when the record is pending, and FAILs instance-id — with
// stop=true, skipping the remaining layer checks — when the record is not
// bound to a cluster instance, when the live identity cannot be read, or
// when the live cluster is a different instance than the recorded one.
func (c *Client) checkRecordIdentity(ctx context.Context, name string, rec state.Record, kubeconfigPath string) (results []CheckResult, stop bool) {
	if rec.Status == state.StatusPending {
		results = append(results, CheckResult{
			Cluster: name,
			Check:   "create-status",
			Status:  StatusFail,
			Detail:  "create did not complete for this cluster (layers may be partially applied); re-run create or delete it",
		})
	}
	if rec.InstanceID == "" {
		results = append(results, CheckResult{
			Cluster: name,
			Check:   "instance-id",
			Status:  StatusFail,
			Detail: "state record was never bound to the cluster's identity " +
				"(create was interrupted before the cluster identity was recorded); " +
				"the live cluster cannot be verified against it — delete and re-create",
		})
		return results, true
	}
	live, err := c.clusterInstanceID(ctx, kubeconfigPath)
	if err != nil {
		results = append(results, CheckResult{
			Cluster: name,
			Check:   "instance-id",
			Status:  StatusFail,
			Detail:  fmt.Sprintf("reading the live cluster identity: %v", err),
		})
		return results, true
	}
	if live != rec.InstanceID {
		results = append(results, CheckResult{
			Cluster: name,
			Check:   "instance-id",
			Status:  StatusFail,
			Detail: "state record describes a different cluster instance with this name " +
				"(the cluster was probably deleted and re-created outside kind-ocp); delete and re-create",
		})
		return results, true
	}
	return results, false
}

// expectedClustersCheck is the count assertion's name in verify output.
// Its line is prefix-scoped: no cluster can be named the bare prefix
// (generated names are <prefix>-<integer>), so the line never collides
// with a cluster's own.
const expectedClustersCheck = "cluster-count"

// checkExpectedClusters asserts that every cluster the last create set out
// to build is in the inventory. The expectation is what create persisted,
// never the count this client happened to resolve: the CLI reads
// create-only values only for create, so a plain verify under a different
// resolved count cannot drift the assertion.
//
// The check degrades to a SKIP — never a false FAIL — whenever the
// expectation cannot be asserted: no expectation (state written by an older
// binary), an unreadable one, or a value no create could have written. The
// classifier is create's own count bound (config.IsCreatableCount), and it
// runs before any name is generated: a corrupt count can be arbitrarily
// large, so classifying first keeps the FAIL detail and verify's memory
// bounded. Only a valid expectation with named clusters missing from both
// the provisioner and state FAILs. Extra prefix-scoped clusters beyond the
// expectation are not a FAIL: leftovers from a larger count are supported
// state, and each still gets its own lines below.
func (c *Client) checkExpectedClusters(infos []ClusterInfo) CheckResult {
	line := func(status CheckStatus, detail string) CheckResult {
		return CheckResult{Cluster: c.cfg.Prefix, Check: expectedClustersCheck, Status: status, Detail: detail}
	}
	expected, found, err := c.store.ExpectedClusters()
	switch {
	case errors.Is(err, state.ErrCorruptCount):
		return line(StatusSkipped, fmt.Sprintf(
			"the persisted cluster expectation is not a count create could have written — "+
				"corrupt state; delete and re-create. The clusters that exist are still checked below (%v)", err))
	case err != nil:
		return line(StatusSkipped, fmt.Sprintf(
			"reading the persisted cluster expectation: %v — the clusters that exist are still checked below", err))
	case !found:
		return line(StatusSkipped,
			"this state carries no persisted cluster expectation (written by an older kind-ocp) — "+
				"re-run create to record one; the clusters that exist are still checked below")
	case !config.IsCreatableCount(expected):
		return line(StatusSkipped, fmt.Sprintf(
			"the persisted cluster expectation is not a count create could have written (%d) — "+
				"corrupt state; delete and re-create. The clusters that exist are still checked below",
			expected))
	}
	live := make(map[string]bool, len(infos))
	for _, info := range infos {
		live[info.Name] = true
	}
	planned := config.Config{Prefix: c.cfg.Prefix, Count: expected}
	var missing []string
	for _, name := range planned.ClusterNames() {
		if !live[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return line(StatusPass, fmt.Sprintf(
			"all %d cluster(s) the last create expected are in the inventory", expected))
	}
	return line(StatusFail, fmt.Sprintf(
		"the last create expected %d cluster(s); missing from both the provisioner and kind-ocp state: %s — "+
			"re-run the original create command with the same prefix, configuration, and --count %d "+
			"(clusters still present are reused when they match, missing ones are built fresh). "+
			"A create run with a smaller count would lower the expectation to that count and clear this failure without rebuilding them, "+
			"but only when the smaller count excludes every missing cluster — no count create can write excludes %s-1",
		expected, strings.Join(missing, ", "), expected, c.cfg.Prefix))
}

// checkNodesReady asserts the cluster's nodes are Ready, returning
// the check's result and the Ready node count it observed. The caller
// reads the state record after this LIST and applies the record's
// worker expectation to the collected result: a recorded worker that
// vanished (a node deleted outside kind-ocp) must FAIL, never pass on
// the nodes that happen to remain. A record that cannot assert a
// worker count — missing, unreadable, or written before the field
// existed — leaves this check's own one-node minimum, never a false
// FAIL.
func (c *Client) checkNodesReady(ctx context.Context, info ClusterInfo, kubeconfigPath string) (CheckResult, int) {
	result := CheckResult{Cluster: info.Name, Check: "nodes-ready"}

	cs, err := c.clientset(kubeconfigPath)
	if err != nil {
		result.Status = StatusFail
		result.Detail = err.Error()
		return result, 0
	}
	// Bounded: a stalled response must fail the check, not hang verify.
	checkCtx, cancel := context.WithTimeout(ctx, c.cfg.Timeouts.NodeReady)
	defer cancel()
	ready, notReady, err := kube.NodesReady(checkCtx, cs)
	switch {
	case err != nil:
		result.Status = StatusFail
		result.Detail = err.Error()
	case len(notReady) > 0:
		result.Status = StatusFail
		result.Detail = fmt.Sprintf("nodes not Ready: %s", strings.Join(notReady, ", "))
	case ready == 0:
		// Zero nodes is a failure, not a vacuous pass.
		result.Status = StatusFail
		result.Detail = "no nodes found"
	default:
		result.Status = StatusPass
		result.Detail = fmt.Sprintf("%d node(s) Ready", ready)
	}
	return result, ready
}

// Kubeconfig returns the path to a cluster's kubeconfig, exporting it from
// the live cluster when the state copy is missing. name must be a generated
// cluster name for this prefix; anything else is rejected before it can
// reach a state path.
//
// The cached copy is returned only after it verifies as a private,
// caller-owned regular file (store.CheckKubeconfig); the returned path is
// the symlink-resolved path that was verified. The re-exported copy is
// verified the same way, and the verification must return exactly the path
// the export wrote: a state root that moved during the export means the
// verified file is some other tree's pre-existing cache, so the answer is a
// refusal naming both trees, never a path into a tree the call did not
// export into.
func (c *Client) Kubeconfig(ctx context.Context, name string) (string, error) {
	if !config.IsGeneratedClusterName(c.cfg.Prefix, name) {
		return "", fmt.Errorf("unknown cluster %q (clusters for prefix %q are named %s-<i>)", name, c.cfg.Prefix, c.cfg.Prefix)
	}
	path, err := c.store.CheckKubeconfig(name)
	switch {
	case err == nil:
		return path, nil
	case errors.Is(err, fs.ErrNotExist):
		// No cached copy — re-export below.
	default:
		return "", err
	}
	live, err := c.prov.List(ctx)
	if err != nil {
		return "", err
	}
	found := slices.Contains(live, name)
	if !found {
		_, recFound, _ := c.store.Record(name)
		if !recFound {
			return "", fmt.Errorf("unknown cluster %q (no state record and no live cluster; prefix %q)", name, c.cfg.Prefix)
		}
	}
	path, err = c.store.KubeconfigPath(name)
	if err != nil {
		return "", err
	}
	if err := c.prov.ExportKubeconfig(ctx, name, path); err != nil {
		return "", err
	}
	// The export only counts when the state it wrote is the state this
	// call verified: with the state root moved mid-export, the post-check
	// verifies a different tree's pre-existing cache, and returning it
	// would hand out a kubeconfig this call never exported.
	verified, err := c.store.CheckKubeconfig(name)
	if err != nil {
		return "", fmt.Errorf("verifying the exported kubeconfig: %w", err)
	}
	if verified != path {
		return "", fmt.Errorf(
			"the state root moved during the export: kind-ocp exported the kubeconfig to %s, but the state now verifies as %s — kind-ocp will not return a kubeconfig from a tree it did not export into; point the state root back and re-run",
			path, verified)
	}
	return verified, nil
}

// CachedKubeconfig returns the walk-verified path of the cluster's cached
// kubeconfig in state — the same path Kubeconfig returns when the copy
// exists — without re-exporting it from the live cluster. found is false
// when no state copy exists. An unmanaged cluster can hold one. For
// example: one Kubeconfig exported (that export creates no record), or
// one left behind when a managed cluster's record was lost. The caller
// that needs the file re-exported must use Kubeconfig. name must be a
// generated cluster name for this prefix; anything else is rejected
// before it can reach a state path. A copy that exists but fails the
// state boundary's verification is an error, never a path. The path is
// the on-disk bytes as the walk resolved them: it can carry bytes that
// are not valid UTF-8 (legal in paths — a trusted alias can resolve
// into such a name), which JSON cannot carry without replacing them,
// so a caller that renders the path in JSON refuses such a path
// instead of emitting one that was never verified (list does).
func (c *Client) CachedKubeconfig(name string) (path string, found bool, err error) {
	if !config.IsGeneratedClusterName(c.cfg.Prefix, name) {
		return "", false, fmt.Errorf("unknown cluster %q (clusters for prefix %q are named %s-<i>)", name, c.cfg.Prefix, c.cfg.Prefix)
	}
	path, err = c.store.CheckKubeconfig(name)
	switch {
	case err == nil:
		return path, true, nil
	case errors.Is(err, fs.ErrNotExist):
		return "", false, nil
	default:
		return "", false, err
	}
}

func joinNames(infos []ClusterInfo) string {
	names := make([]string, 0, len(infos))
	for _, i := range infos {
		names = append(names, i.Name)
	}
	return strings.Join(names, ", ")
}
