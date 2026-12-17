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
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"k8s.io/client-go/kubernetes"

	"github.com/stackrox/kind-ocp/config"
	"github.com/stackrox/kind-ocp/internal/builtin"
	"github.com/stackrox/kind-ocp/internal/digestcheck"
	"github.com/stackrox/kind-ocp/internal/kube"
	kindprov "github.com/stackrox/kind-ocp/internal/provider/kind"
	"github.com/stackrox/kind-ocp/internal/state"
	"github.com/stackrox/kind-ocp/internal/version"
	"github.com/stackrox/kind-ocp/layers"
	"github.com/stackrox/kind-ocp/provider"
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
	// It loads caller-owned kubeconfigs only — the delete proof's
	// exported kubeconfig goes through proofClientset instead.
	clientset func(kubeconfigPath string) (kubernetes.Interface, error)

	// proofClientset builds the delete proof's clientset from the
	// kubeconfig the provider exported for the candidate — foreign data
	// from a cluster this run has not identified as its own yet. A
	// field so tests can substitute a fake; production callers get
	// kube.NewRestrictedClientset, which refuses every field kind's
	// export does not write before any credential resolution or
	// transport exists, so a candidate cannot execute an exec plugin,
	// read a host file, or route through its own proxy before the
	// ownership comparison refuses the delete.
	proofClientset func(kubeconfigPath string) (kubernetes.Interface, error)

	// verifierVersion is this build's kind-ocp version as verify
	// reports it, read once at construction. A field so tests can
	// force a creator/verifier skew; production callers get
	// internal/version.Version().
	verifierVersion string

	// resolveDigest classifies one digest-pinned image reference for
	// create's preflight (probePinnedImages). A field so tests
	// substitute fakes; production gets internal/digestcheck's
	// resolution over its bounded fetcher — the same resolution
	// tools/check-pins' existence gate reads, so the gate and the
	// probe cannot disagree.
	resolveDigest func(ctx context.Context, ref string) (digestcheck.Resolution, string, error)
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
		cfg:             cfg,
		reg:             opts.Registry,
		prov:            opts.Provisioner,
		log:             opts.Log,
		store:           state.Open(filepath.Join(cfg.StateRoot, cfg.Prefix)),
		clientset:       kube.NewClientset,
		proofClientset:  kube.NewRestrictedClientset,
		verifierVersion: version.Version(),
		resolveDigest: func(ctx context.Context, ref string) (digestcheck.Resolution, string, error) {
			return digestcheck.Resolve(ctx, digestcheck.NewFetcher(http.DefaultTransport), ref)
		},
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

// Create creates every configured cluster and applies its layers, all N in
// one concurrent wave: nothing cluster-scoped is shared ahead of it (kind's
// network-ensure is concurrency-safe; the Docker daemon deduplicates
// concurrent pulls of the same digest). The wave runs to completion and
// aggregates: an error in one cluster — cluster 1 included — neither cancels
// the others mid-layer nor hides their outcomes, and clusters are left in
// place for debugging (AC-1.7).
//
// Every profile — defined ones included, selected or not — is validated
// against the registry before the first cluster is provisioned, so a
// mistake fails before any cluster exists. Reuse requires a state record
// that matches the request and is bound to the live instance; anything
// else is rejected with delete-and-recreate instructions, because kind-ocp
// never removes or upgrades applied layers.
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
	// The build prerequisite (buildx) is probed once, here, only when a
	// selected layer builds images; pure-reuse runs are probed too, since
	// layers rebuild their images on every apply.
	if err := c.checkBuildPrereq(ctx, plans); err != nil {
		return nil, err
	}
	// The digest preflight: every digest-pinned registry image the
	// planned layers deploy or build from is resolved once, here —
	// for the plans that will provision a fresh cluster, whose nodes
	// must pull every planned pin anonymously at rollout — so a pin
	// whose bytes the registry garbage-collected refuses the create
	// in seconds instead of failing a rollout many minutes in.
	// Plans that reuse an existing cluster are not probed: their
	// layers re-apply over images the nodes may already hold, and a
	// registry refusal alone is not proof that a reconcile cannot
	// converge (probePinnedImages carries the policy).
	if err := c.probePinnedImages(ctx, plans); err != nil {
		return nil, err
	}
	// Cancellation is re-checked after the network preflight and
	// before the state writes below: a cancelled run must not record
	// an expectation for clusters it will never provision, which
	// verify's whole-prefix assertion would then hold it to.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// The store root is ensured — and the boundary verified — once before
	// the fan-out: per-cluster walks only find an already-marked root, and
	// a refused root never reaches the host tune below.
	if _, err := c.store.EnsureRoot(); err != nil {
		return nil, err
	}
	// The intended cluster count is persisted before anything is
	// provisioned: verify's whole-prefix assertion reads this expectation,
	// and an interrupted create leaves the shortfall visible to it.
	if err := c.store.SetExpectedClusters(len(plans)); err != nil {
		return nil, err
	}
	// The host tune (kind's node containers need the inotify instances):
	// once per run, best-effort, and only from a provisioner that
	// implements the capability, so a test double or remote runtime never
	// changes host settings.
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

// checkBuildPrereq probes the runtime's image-building prerequisite only
// when a selected layer builds images, so profile minimal never depends
// on the docker runtime's buildx plugin. The plans are unioned across
// clusters: one building cluster aborts the whole run, like every other
// planClusters-validated mistake, rather than failing mid-wave.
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
		// The runtime's error carries its own remedy; this side names
		// the layers that pulled the requirement in and the profile
		// escape.
		return fmt.Errorf("the selected layer(s) %s build images: %w — otherwise use a profile that builds nothing (for example minimal)",
			strings.Join(building, ", "), err)
	}
	return nil
}

// probeTarget is one reference the preflight resolves: the layer that
// pins it, the reference, whether the host's runtime (not the
// cluster's nodes) pulls it — a build's FROM base, whose credential
// store may authenticate a pull the probe's anonymous read cannot —
// and, once its probe answered, that answer.
type probeTarget struct {
	layer      string
	ref        string
	hostPulled bool

	// decided marks a probe answer recorded in the fields below;
	// exactly one answer per target, written by the verdict loop.
	decided    bool
	resolution digestcheck.Resolution
	reason     string
	err        error
}

// probeVerdict is one probe goroutine's answer for its target.
type probeVerdict struct {
	target     *probeTarget
	resolution digestcheck.Resolution
	reason     string
	err        error
}

// pinnedResult is one selected layer's collection outcome: its
// pinned images, or the error that stopped the lookup.
type pinnedResult struct {
	layer  string
	images []layers.PinnedImage
	err    error
}

// selectedLayers returns the fresh plans' selected layer names, each
// name once, in first-selection order: the preflight collects once
// per selected layer, not once per (composition, layer) pair — no
// built-in pin set varies by composition (scc-admission reads the
// composition for watched namespaces only; OLM reads global
// settings), so the union composition stands in for every plan's.
func selectedLayers(plans []clusterPlan) []string {
	seen := make(map[string]bool)
	var names []string
	for _, plan := range plans {
		for _, name := range plan.layerNames {
			if seen[name] {
				continue
			}
			seen[name] = true
			names = append(names, name)
		}
	}
	return names
}

// probePinnedImages is the create-time digest preflight: every
// digest-pinned registry image the planned layers deploy or build
// from is resolved once per invocation, before the first cluster is
// provisioned, so a pin whose bytes the registry garbage-collected
// refuses the create in seconds — naming the layer and the digest —
// instead of failing a rollout 15-20 minutes in. The kind node image
// stays outside: kind itself fails fast on it.
//
// The probe holds a verdict only on plans that will provision a fresh
// cluster, classified by one provider List: a fresh cluster's nodes
// must pull every planned pin anonymously at rollout — unless they
// provision a custom kind node image, whose preloaded images the
// verdict treats as advisory (verdictFor) — so a dead pin there is a
// certain failure the probe converts into a fast refusal; an existing
// cluster's layers re-apply over images its nodes may already hold
// (the service-ca operator runs IfNotPresent), and a registry refusal
// alone is not proof that a reconcile cannot converge — those plans
// are not probed at all. A provider that cannot list its clusters
// returns the listing error: freshness is never guessed, and
// treating an unknown cluster as fresh would refuse a healthy
// reconcile over pins it may never pull. The list and the provider's
// own existence check inside Create are two reads of the same daemon;
// a cluster that vanishes between them provisions fresh under an
// unprobed pin set — the same drift §3.4 documents for the cache
// guard.
//
// Collection runs concurrently with the probes it feeds — one
// goroutine per selected layer name, each cancellable through the
// caller's context — so a stalled OLM override's release fetch never
// holds back another layer's pins, and its fetch runs once however
// many clusters and profiles select it. The union is deduplicated on
// the canonical reference (digestcheck.CanonicalRef): two spellings
// of one image — docker.io/library/golang and bare golang — are one
// probe, and where one canonical ref is both host-pulled and
// deployed, the deployed use governs regardless of arrival order —
// the same registry fact then refuses instead of warning, and the
// deployed layer names the refusal. The probe never reads a
// reference on a host outside the reviewed registries (quay.io,
// ghcr.io, docker.io — digestcheck.ReviewedRefHost): such a
// reference — a layer setting's mirror override — stays advisory
// whatever its pull policy (the config file that names it is not a
// review of its host, a configured name must not direct CLI egress,
// and a verdict from the CLI's network path is not the nodes').
//
// Unknown (outage, 5xx, network) is not a refusal: the probe never
// fails a create whose pins resolve. The first conclusive refusal —
// a missing digest or an anonymous denial on a deployed pin — returns
// immediately and cancels every probe and lookup still running.
func (c *Client) probePinnedImages(ctx context.Context, plans []clusterPlan) error {
	if len(plans) == 0 {
		return nil
	}
	existing, err := c.prov.List(ctx)
	if err != nil {
		// Freshness cannot be determined: guessing would either probe
		// a healthy reconcile as fresh (refusing it over pins it may
		// never pull) or skip the probe for a genuinely fresh create.
		return fmt.Errorf("could not list the provisioner's clusters to classify the digest preflight's plans: %w", err)
	}
	reuse := make(map[string]bool, len(existing))
	for _, name := range existing {
		reuse[name] = true
	}
	fresh := make([]clusterPlan, 0, len(plans))
	for _, plan := range plans {
		if !reuse[plan.name] {
			fresh = append(fresh, plan)
		}
	}
	if len(fresh) == 0 {
		c.log.Info("digest preflight skipped: every planned cluster already exists (a reconcile's pulls follow its pods' own image pull policies)", "clusters", len(plans))
		return nil
	}
	selected := selectedLayers(fresh)
	if len(selected) == 0 {
		return nil
	}

	probeCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// One env for every collector: LayerNames is the union of the
	// fresh plans' compositions (see selectedLayers), and no collector
	// may mutate it.
	env := layers.Env{Settings: c.cfg.Layers, LayerNames: selected, Log: c.log}
	results := make(chan pinnedResult, len(selected))
	verdicts := make(chan probeVerdict)
	states := make(map[string]*probeTarget)
	pending, inFlight := 0, 0

	for _, name := range selected {
		l, ok := c.reg.Get(name)
		if !ok {
			// planClusters already validated this; guard anyway.
			return fmt.Errorf("layer %s is not registered", name)
		}
		prober, ok := l.(layers.PinnedImageLayer)
		if !ok {
			continue
		}
		pending++
		go func(prober layers.PinnedImageLayer, name string) {
			images, err := prober.PinnedImages(probeCtx, env)
			if err != nil {
				err = fmt.Errorf("layer %s: resolving its pinned images: %w", name, err)
			}
			// Buffered, so a collector that finishes after an early
			// return still reports and exits.
			results <- pinnedResult{layer: name, images: images, err: err}
		}(prober, name)
	}
	if pending == 0 {
		return nil
	}
	for pending > 0 || inFlight > 0 {
		select {
		case res := <-results:
			pending--
			if res.err != nil {
				return res.err
			}
			for _, img := range res.images {
				canonical, err := digestcheck.CanonicalRef(img.Ref)
				if err != nil {
					// A malformed reference the settings validation did
					// not already refuse: a layer bug, not an upstream
					// state.
					return fmt.Errorf("layer %s: %w", res.layer, err)
				}
				if t, ok := states[canonical]; ok {
					// Several uses, one canonical ref: the strictest use
					// governs regardless of arrival order. A deployed
					// use upgrades a host-pulled target and keeps the
					// deployed layer's name for the refusal; a
					// host-pulled use never downgrades a deployed one.
					if t.hostPulled && !img.HostPulled {
						t.hostPulled = false
						t.layer = res.layer
						t.ref = img.Ref
						if t.decided && (t.resolution == digestcheck.Missing || t.resolution == digestcheck.Unpullable) {
							// The advisory verdict the host-pulled use
							// earned is not the verdict a deployed use
							// gets: the recorded answer now refuses — or
							// stays advisory over a custom node image,
							// and a nil here must not end the preflight:
							// collectors still out may still refuse.
							if err := c.verdictFor(t); err != nil {
								return err
							}
						}
					}
					continue
				}
				t := &probeTarget{layer: res.layer, ref: img.Ref, hostPulled: img.HostPulled}
				states[canonical] = t
				reviewed, err := digestcheck.ReviewedRefHost(img.Ref)
				if err != nil {
					// CanonicalRef already refused malformed
					// references; this guard holds the seam's
					// contract.
					return fmt.Errorf("layer %s: %w", res.layer, err)
				}
				if !reviewed {
					// The config file that names a mirror override is
					// not a review of its host: a configured reference
					// must not direct HTTPS requests from this machine,
					// and a verdict read over the CLI's network path is
					// not authoritative for the nodes' own pulls — so
					// the preflight issues no request and holds no
					// verdict: the target stays advisory whatever its
					// pull policy.
					c.log.Warn("a pinned image lives on a registry host outside the reviewed set (quay.io, ghcr.io, docker.io); the preflight did not read it — continuing",
						"layer", res.layer, "ref", img.Ref)
					t.decided = true
					t.resolution = digestcheck.Unknown
					continue
				}
				inFlight++
				go func(t *probeTarget, ref string) {
					resolution, reason, err := c.resolveDigest(probeCtx, ref)
					// The send yields to cancellation: after an early
					// return nobody reads this channel, and the deferred
					// cancel must release this goroutine. The ref is
					// captured by value — the merge may rewrite the
					// target's spelling while the probe runs.
					select {
					case verdicts <- probeVerdict{target: t, resolution: resolution, reason: reason, err: err}:
					case <-probeCtx.Done():
					}
				}(t, img.Ref)
			}
		case v := <-verdicts:
			inFlight--
			v.target.decided = true
			v.target.resolution, v.target.reason, v.target.err = v.resolution, v.reason, v.err
			if err := c.verdictFor(v.target); err != nil {
				return err
			}
		case <-probeCtx.Done():
			// The caller gave up; the deferred cancel releases every
			// goroutine still holding a send.
			return probeCtx.Err()
		}
	}
	return nil
}

// verdictFor applies the target's pull policy to its recorded probe
// answer. Deployed pins are conclusive on both refusable answers: the
// kind nodes pull anonymously, so no credential pulls bytes the
// registry reports missing, and no node completes a pull the registry
// refuses anonymously — unless the fresh clusters provision a custom
// kind node image (customNodeImage): a custom image can carry
// preloaded images, and the layers' pods pull IfNotPresent, so a node
// may start its Deployment from its own image cache after the
// registry removed the digest. A host-pulled build input is the
// host's own business: the build's pull may authenticate where the
// probe's anonymous read cannot, and BuildKit can use the exact
// digest the host already holds when the remote lookup fails, so both
// answers stay advisory there — the refusal returns only if a
// deployed use of the same reference arrives on stock nodes (the
// merge re-runs this verdict). Unknown never refuses. nil means the
// run proceeds.
func (c *Client) verdictFor(t *probeTarget) error {
	if t.err != nil {
		// CanonicalRef already refused a malformed reference at
		// collection; this guard holds the seam's contract.
		return fmt.Errorf("layer %s: %w", t.layer, t.err)
	}
	switch t.resolution {
	case digestcheck.Missing:
		if t.hostPulled {
			c.log.Warn("a pinned build input no longer resolves at its registry; the host build may still hold or authenticate the exact digest — continuing",
				"layer", t.layer, "ref", t.ref)
			return nil
		}
		if c.customNodeImage() {
			c.log.Warn("a pinned image no longer resolves at its registry; the fresh clusters' custom kind node image may already carry the exact digest — continuing",
				"layer", t.layer, "ref", t.ref)
			return nil
		}
		return c.refuseDeadPin(*t, "which no longer resolves — the registry answers that the manifest is unknown (404)")
	case digestcheck.Unpullable:
		if t.hostPulled {
			c.log.Warn("a pinned build input is not anonymously pullable; the host build may still authenticate — continuing",
				"layer", t.layer, "ref", t.ref)
			return nil
		}
		if c.customNodeImage() {
			c.log.Warn("a pinned image is not anonymously pullable; the fresh clusters' custom kind node image may already carry the exact digest — continuing",
				"layer", t.layer, "ref", t.ref)
			return nil
		}
		return c.refuseDeadPin(*t, "which is not anonymously pullable — the registry refuses the read even with the anonymous token, and kind nodes pull anonymously")
	case digestcheck.Unknown:
		c.log.Warn("could not classify a pinned image digest; continuing (an outage is not a refusal)", "layer", t.layer, "ref", t.ref, "reason", t.reason)
	}
	return nil
}

// customNodeImage reports whether the fresh clusters provision a kind
// node image other than the pinned stock one. A custom image can
// carry preloaded images and the layers' pods pull IfNotPresent, so a
// fresh node may start a Deployment from its own image cache after
// the registry removed the digest — the probe cannot see a node
// image's contents, so its refusable answers stay advisory there.
// kindNodeImage is one setting for every cluster, so the policy is
// the whole preflight's.
func (c *Client) customNodeImage() bool {
	return c.cfg.KindNodeImage != config.DefaultKindNodeImage
}

// refuseDeadPin renders the preflight's one conclusive refusal: the
// layer, the reference, why it failed, and the remedy — the override
// remedy first, because an upgrade never clears a configured
// override. One refusal, not an aggregate: a confirmed failure
// returns without waiting for the remaining probes.
func (c *Client) refuseDeadPin(t probeTarget, why string) error {
	return fmt.Errorf("layer %s pins %s, %s. Every create using this pin fails at rollout, and this preflight caught it before anything was provisioned. If the reference is a configured override, replace it with a live digest or drop the setting so the compiled pin applies — an upgrade never clears an override. A compiled pin is re-pinned on main (docs/maintenance.md); a released kind-ocp's pins are frozen, so consumers upgrade to a newer release",
		t.layer, t.ref, why)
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
		// the embedding API's contract is that a layer consumes its own
		// section through Env.DecodeSettings; every in-tree settings-less
		// layer implements the capability, so only out-of-tree layers stay
		// apply-time.
	}
	return nil
}

func (c *Client) createCluster(ctx context.Context, plan clusterPlan) (state.Record, error) {
	log := c.log.With("cluster", plan.name)

	// The operation's tree binding: the record the reuse check reads,
	// every record write, and the cache publish below resolve through
	// this one verified root — never through the configured state root
	// again — and every write re-checks that the configured root still
	// resolves to it, so an ancestor alias re-pointed mid-create can
	// neither move a write into another tree nor approve one tree's
	// record against another tree's cache.
	tree, err := c.store.OpenTree()
	if err != nil {
		return state.Record{}, err
	}
	kubeconfigPath, err := tree.KubeconfigPath(plan.name)
	if err != nil {
		return state.Record{}, err
	}

	// The fresh path's guard, before anything is provisioned: the
	// cache at this name — the recorded cluster's or a record-less
	// leftover's — is probed first so a cluster that still answers
	// elsewhere refuses the create, and the guard's dead verdict
	// (staleCache) authorizes the pre-readiness publish below to
	// displace that cache. See refuseWhenCachedClusterLive.
	staleCache, err := c.refuseWhenCachedClusterLive(ctx, plan, tree, kubeconfigPath)
	if err != nil {
		return state.Record{}, err
	}

	// The provider writes the cluster's kubeconfig to a staging path
	// outside the state tree, never straight into the cache: a
	// same-named foreign cluster on the selected daemon would then
	// rewrite the recorded cluster's cache before any identity check
	// runs, and once that foreign cluster disappears, the empty-daemon
	// cleanup would read its dead endpoint as "genuinely gone" and
	// erase the records of the cluster that still answers elsewhere.
	// The staged bytes are published into the cache only after this
	// run has bound them to the cluster the record names; a refusal
	// anywhere below leaves the cache untouched.
	staged, discardStaged, err := stageKubeconfig(plan.name)
	if err != nil {
		return state.Record{}, err
	}
	// Always run, refusal or success: the staged file is a
	// cluster-admin credential.
	defer discardStaged()

	workers := c.cfg.WorkersFor(plan.name)
	created, err := c.prov.Create(ctx, provider.CreateOptions{
		Name:           plan.name,
		NodeImage:      c.cfg.KindNodeImage,
		KubeconfigPath: staged,
		Workers:        workers,
	})
	if err != nil {
		return state.Record{}, fmt.Errorf("provisioning kind cluster: %w", err)
	}

	createdAt := time.Now().UTC()
	// previousID is the instance ID the existing record is bound to;
	// non-empty on every reuse (the reuse check rejects unbound records),
	// so a retry rewrites its pending record without losing the binding.
	// previousContainerID rides along for the same reason: the pending
	// record keeps the bindings the previous run proved until this run
	// re-checks them below.
	var previousID, previousContainerID string
	if created {
		log.Info("created kind cluster")
	} else {
		log.Info("reusing existing kind cluster")
		previous, err := c.checkReuseCompatible(ctx, plan, tree, staged)
		if err != nil {
			return state.Record{}, err
		}
		if !previous.CreatedAt.IsZero() {
			createdAt = previous.CreatedAt
		}
		previousID = previous.InstanceID
		previousContainerID = previous.ControlPlaneContainerID
	}

	rec := state.Record{
		Name:                    plan.name,
		Context:                 "kind-" + plan.name,
		Profile:                 plan.profile,
		Layers:                  plan.layerNames,
		KindNodeImage:           c.cfg.KindNodeImage,
		Status:                  state.StatusPending,
		CreatedAt:               createdAt,
		Workers:                 workers,
		InstanceID:              previousID,
		ControlPlaneContainerID: previousContainerID,
		CreatorVersion:          version.Version(),
	}
	// On the fresh path this run's own export is installed before the
	// pending record replaces the previous one, and both land before
	// anything slow runs: a create that dies mid-layer leaves an honest
	// marker a retry reconciles from. The record is unbound until the
	// API answers below, and an unbound record is never re-adopted. On
	// the reuse path nothing is written here: the existing record
	// already describes the cluster, no mutation has run yet, and a
	// refusal in the checks below must leave it exactly as it was.
	if created {
		if !staleCache {
			// The daemon listed this name when the guard read it, so
			// the guard kept the reuse path's checks and probed
			// nothing — but the provider provisioned a fresh cluster
			// anyway: between those two reads the cluster the list saw
			// disappeared. The fresh path is about to write its state
			// with no verdict at all, so the verdict is required here,
			// after provisioning and before any state write. See
			// requireCacheDead.
			if err := c.requireCacheDead(ctx, plan, tree, kubeconfigPath, true); err != nil {
				return state.Record{}, err
			}
		}
		// The publish runs on every fresh path, and it runs first.
		// Every path here holds the same dead-cache verdict — the
		// guard's, or the required one above — and an answering cache
		// would have refused the create at one of those probes, so the
		// staged bytes (this run's own export of the cluster it just
		// created) displace only a dead or absent cache, never one that
		// still answers. The order is the other half of that invariant:
		// a failed publish leaves the record and the cache exactly as
		// they were — the genuinely-gone shape a later plain delete
		// keeps cleaning up — and a failed record write leaves this
		// run's own live export beside the previous record, or beside
		// nothing on a first create; delete's empty-daemon probe reads
		// the cache itself, recorded or not, so that shape refuses the
		// cleanup on any daemon instead of arming it. Publishing
		// before the record write is also what keeps a readiness
		// failure below from pairing the pending record with the
		// leftover endpoint the publish just displaced.
		if err := tree.PublishKubeconfig(plan.name, staged); err != nil {
			return state.Record{}, err
		}
		if err := tree.WriteRecord(rec); err != nil {
			return state.Record{}, fmt.Errorf("writing state record: %w", err)
		}
	}

	// One bounded readiness check before any layer runs. kind's internal
	// wait reports a timeout as success, so it is deliberately not used.
	// The gate requires the node count this create asked for (control
	// plane plus workers): a worker registers after the control plane,
	// and a one-node answer must not open a worker-bearing cluster's
	// layers — the one-pass node-labels layer would miss the worker and
	// its pool would never count it.
	if err := c.waitNodesReady(ctx, staged, workers); err != nil {
		return state.Record{}, fmt.Errorf("waiting for nodes Ready: %w", err)
	}

	// The API just proved responsive; bind the record to this instance
	// before any layer runs, so a same-named replacement can never be
	// mistaken for the recorded one.
	instanceID, err := c.clusterInstanceID(ctx, staged)
	if err != nil {
		return state.Record{}, fmt.Errorf("identifying cluster instance: %w", err)
	}
	if previousID != "" && instanceID != previousID {
		return state.Record{}, errors.New(
			"the cluster with this name was replaced while this run was converging it " +
				"(same name, different instance) — delete and re-create; " + recoverNote)
	}
	// The control-plane container's identity is bound with the instance:
	// delete's proof compares it, because the candidate's exported
	// kubeconfig names an endpoint and a CA that came from the
	// candidate, so a matching API answer alone does not bind the
	// cluster a delete would remove to the one create recorded. On
	// reuse the binding is checked, never replaced: every identity the
	// reuse check read came through the kubeconfig the live cluster
	// exported (the provider's reconcile staged it from the candidate),
	// so a matching UID is data the candidate served — the recorded
	// container is the only independent binding to the Docker objects,
	// and a live container that is not the recorded one refuses the
	// reuse instead of authorizing it. A record with no container
	// binding predates it; it is never silently established here, for
	// the same reason: only candidate-served data could vouch for the
	// container, and the refusal names the recovery instead.
	containerID, err := c.prov.ControlPlaneContainerID(ctx, plan.name)
	if err != nil {
		return state.Record{}, fmt.Errorf("identifying the control-plane container: %w", err)
	}
	if previousID != "" && previousContainerID == "" {
		return state.Record{}, fmt.Errorf(
			"the state record for %s is not bound to the cluster's control-plane container (it predates the binding); "+
				"kind-ocp does not establish the binding on reuse — the matching instance ID is data the live cluster served, "+
				"not proof of the container behind the name; "+
				"select the DOCKER_HOST or docker context it was created in and re-run if this is the wrong one, "+
				"otherwise delete and re-create; "+recoverNote,
			plan.name)
	}
	if previousID != "" && containerID != previousContainerID {
		return state.Record{}, fmt.Errorf(
			"the control-plane container of %s is not the one its record is bound to "+
				"(the cluster was probably deleted and re-created outside kind-ocp, or this is another Docker context's cluster); "+
				"select the DOCKER_HOST or docker context it was created in and re-run if this is the wrong one, "+
				"otherwise delete and re-create; "+recoverNote,
			plan.name)
	}
	rec.InstanceID = instanceID
	rec.ControlPlaneContainerID = containerID
	// The first write on the reuse path, and the binding write on the
	// fresh path: pending and bound, the honest state for the layers
	// this run is about to (re-)apply — a run that dies mid-layer
	// leaves a bound pending record whose retry converges.
	if err := tree.WriteRecord(rec); err != nil {
		return state.Record{}, fmt.Errorf("writing state record: %w", err)
	}
	// The staged kubeconfig reaches the tree only on the reuse path,
	// and only now: every identity check above passed against the
	// record, so the bytes being published describe the cluster the
	// record is bound to, and any refusal earlier in this function
	// leaves the previous cache — the one delete's empty-daemon probe
	// reads — exactly as it was. The fresh path already published the
	// same staged bytes at its state write, and the checks in between
	// only read the staged file, so publishing again would install the
	// same content twice.
	if !created {
		if err := tree.PublishKubeconfig(plan.name, staged); err != nil {
			return state.Record{}, err
		}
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
		// the optional capabilities: a layer that needs one then refuses
		// to run rather than half-run.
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
	if err := tree.WriteRecord(rec); err != nil {
		return state.Record{}, fmt.Errorf("writing state record: %w", err)
	}
	return rec, nil
}

// refuseWhenCachedClusterLive guards create's fresh path before
// anything is provisioned: a fresh create is what the provider reports
// when the selected daemon lists no cluster with this name, and that
// path replaces the existing record and — once its identity checks
// bind the new cluster — the cache, without comparing either against
// what was there before. What is there is not always a record: the
// kubeconfig command can export a cache for a cluster kind-ocp does
// not manage, and a lost record leaves its cache behind, so a cache
// can sit at this name with nothing recorded beside it — and a fresh
// create would displace that cache too. Both shapes get the same
// guard: when the daemon lists no such name, the cache at this name
// is probed with the same header-receipt liveness check delete uses.
// On a wrong daemon the create would lose the record of a cluster
// that still answers elsewhere, or the operator's exported
// kubeconfig for one, so an answer refuses the create — nothing
// provisioned, whatever exists exactly as it was — because an answer
// proves the endpoint live without proving which daemon owns it, and
// the refusal names the wrong-context remedy. The returned staleCache
// is true exactly when that probe ran and read the cache dead (an
// absent or unusable cache reads dead too, keeping the genuinely-gone
// create working): it is what authorizes the caller's pre-readiness
// publish to displace the dead cache with this run's own export, so a
// readiness failure never leaves the new pending record paired with a
// dead leftover kubeconfig — the previous cluster's or a record-less
// export's — a pair the empty-daemon delete would read as genuinely
// gone. A daemon that lists the name takes the reuse path's identity
// checks and returns no verdict (staleCache false), so a live
// candidate's cache is never displaced before the
// identity-checked publish. The two daemon reads — this list and the
// provider's own existence check inside Create — can still disagree
// where the daemon's cluster set changes between them: a create the
// provider then reports as fresh runs on with no verdict at all, and
// the caller requires one before its first state write
// (requireCacheDead), so every outcome of that window is a
// shape the paths below handle with a verdict in hand. A probe
// abandoned because the caller left is a refusal, never a verdict of
// death.
func (c *Client) refuseWhenCachedClusterLive(ctx context.Context, plan clusterPlan, tree *state.Tree, kubeconfigPath string) (staleCache bool, err error) {
	clusters, err := c.prov.List(ctx)
	if err != nil {
		return false, err
	}
	if slices.Contains(clusters, plan.name) {
		return false, nil
	}
	if err := c.requireCacheDead(ctx, plan, tree, kubeconfigPath, false); err != nil {
		return false, err
	}
	return true, nil
}

// requireCacheDead is the one probe behind both fresh-path refusals:
// it reads the record for the refusal's wording, probes the cache at
// this name with the same header-receipt liveness check delete uses,
// and refuses while that cache still answers — an answer proves the
// endpoint live without proving which daemon owns it, so a fresh
// create here would displace the records of a cluster that still
// answers elsewhere. It serves two call sites that differ only in
// when they run. Before anything is provisioned
// (refuseWhenCachedClusterLive, provisionedFresh false), the refusal
// says nothing was created and whatever exists is intact. After the
// provider provisioned a fresh cluster the guard never probed
// (provisionedFresh true — the two-read window: the guard's list
// carried the name, so it probed nothing, and between the reads the
// cluster that list saw disappeared), the refusal says nothing was
// written, names the unrecorded cluster the provider provisioned, and
// gives its remedy: kind's own CLI under the same context (the
// delete --recover path cannot be the remedy here — it would erase
// the very records the refusal just preserved). A dead or absent
// cache returns nil — the verdict that approves displacing it with
// this run's own export. A probe abandoned because the caller left is
// a refusal, never a verdict of death.
func (c *Client) requireCacheDead(ctx context.Context, plan clusterPlan, tree *state.Tree, kubeconfigPath string, provisionedFresh bool) error {
	_, found, err := tree.Record(plan.name)
	if err != nil {
		return fmt.Errorf("refusing to create %s: reading the state record for %s: %w", plan.name, plan.name, err)
	}
	answered, probeErr := kube.EndpointAnswered(ctx, kubeconfigPath)
	if probeErr != nil {
		return fmt.Errorf("refusing to create %s: checking whether the cluster its cached kubeconfig names still answers was interrupted: %w",
			plan.name, probeErr)
	}
	if !answered {
		return nil
	}
	if provisionedFresh {
		if found {
			return fmt.Errorf(
				"refusing to create %s: the selected daemon listed a cluster with this name when the create started, but the provider found none and provisioned a fresh one, and the recorded cluster still answers through its state kubeconfig — "+
					"the endpoint that kubeconfig names is live, so the selected Docker daemon or context may be the wrong one "+
					"(an answer does not prove which daemon owns the cluster); "+
					"select the DOCKER_HOST or docker context it was created in and re-run; "+
					"nothing was written and the record and its cache are intact, but the cluster this run provisioned is not recorded — "+
					"with the same DOCKER_HOST or docker context selected, remove it with kind (kind delete cluster --name %s)",
				plan.name, plan.name)
		}
		return fmt.Errorf(
			"refusing to create %s: the selected daemon listed a cluster with this name when the create started, but the provider found none and provisioned a fresh one, and a cached kubeconfig in state still answers — "+
				"it reaches a cluster kind-ocp does not record (an unmanaged export, or a lost record's leftover), and the endpoint it names is live, "+
				"so the selected Docker daemon or context may be the wrong one (an answer does not prove which daemon owns the cluster); "+
				"select the DOCKER_HOST or docker context it was created in and re-run; "+
				"nothing was written and the cached kubeconfig is intact, but the cluster this run provisioned is not recorded — "+
				"with the same DOCKER_HOST or docker context selected, remove it with kind (kind delete cluster --name %s)",
			plan.name, plan.name)
	}
	if found {
		return fmt.Errorf(
			"refusing to create %s: the selected daemon lists no cluster with this name, but the recorded cluster still answers through its state kubeconfig — "+
				"the endpoint that kubeconfig names is live, so the selected Docker daemon or context may be the wrong one "+
				"(an answer does not prove which daemon owns the cluster); "+
				"select the DOCKER_HOST or docker context it was created in and re-run; "+
				"nothing was created and the record and its cache are intact",
			plan.name)
	}
	return fmt.Errorf(
		"refusing to create %s: the selected daemon lists no cluster with this name and no state record exists, but a cached kubeconfig in state still answers — "+
			"it reaches a cluster kind-ocp does not record (an unmanaged export, or a lost record's leftover), and the endpoint it names is live, "+
			"so the selected Docker daemon or context may be the wrong one (an answer does not prove which daemon owns the cluster); "+
			"select the DOCKER_HOST or docker context it was created in and re-run; "+
			"nothing was created and the cached kubeconfig is intact",
		plan.name)
}

// checkReuseCompatible rejects reusing an existing cluster that does not
// match what this run requests: kind-ocp never removes or upgrades applied
// layers, so a mismatched reuse would leave layers verify no longer checks.
// The record must also be bound to the live cluster — a cluster re-created
// under the same name is a different instance, and an unbound record cannot
// prove anything about the cluster that now carries the name. Both are
// rejected; the cluster is kept, never deleted here.
// stageKubeconfig prepares a private staging path for one cluster's
// kubeconfig outside the state tree: the provider writes the cluster's
// export there before any identity check runs, so a refusal can discard
// the bytes without touching the tree. The path sits in the cluster's
// own subdirectory of a fresh temp directory — kind would create a
// missing parent 0755, which the provider's post-write check refuses,
// so it is made private here instead, keeping the staged path
// attributable to one cluster. The caller must run the returned cleanup
// exactly once, on every path: the staged file is a cluster-admin
// credential.
func stageKubeconfig(cluster string) (staged string, cleanup func(), err error) {
	dir, err := os.MkdirTemp("", "kind-ocp-staging-*")
	if err != nil {
		return "", nil, err
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	clusterDir := filepath.Join(dir, cluster)
	if err := os.Mkdir(clusterDir, 0o700); err != nil {
		cleanup()
		return "", nil, err
	}
	return filepath.Join(clusterDir, "kubeconfig"), cleanup, nil
}

func (c *Client) checkReuseCompatible(ctx context.Context, plan clusterPlan, tree *state.Tree, staged string) (state.Record, error) {
	rec, found, err := tree.Record(plan.name)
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
	live, err := c.clusterInstanceID(ctx, staged)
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
// is Ready: a worker registers after the control plane, and a one-node
// answer must not open a worker-bearing cluster's layers (the one-pass
// node-labels layer would miss the worker and its pool would never
// count it).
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
	// before the API answered leaves a record with no instance binding.
	// Only the proof is skipped: the state boundary, the pinned-tree
	// checks, and the exact generated shape all still hold.
	Recover bool
}

// ErrUnproven marks a delete refusal where kind-ocp cannot prove it
// owns a cluster matching the prefix's generated shape: a candidate
// without a record, an unbound record, or an identity mismatch.
// DeleteOptions with Recover set removes exactly the candidates these
// refusals protected. The empty-daemon refusal — recorded clusters
// that still answer while the selected daemon lists no candidate — is
// a plain error instead: --recover would erase the records without
// removing any cluster there, so its remedy is the wrong-context fix
// the refusal itself names.
var ErrUnproven = errors.New("cannot prove kind-ocp owns every cluster matching this prefix")

// recoverNote names the recovery path in every create refusal whose
// remedy a plain delete cannot deliver: delete requires proof of
// ownership, and the cluster these refusals leave behind cannot be
// proven.
const recoverNote = "kind-ocp delete --recover removes it without the ownership proof"

// deleteRecovery closes a delete refusal: the run is all-or-nothing,
// so the note can promise the failure state.
const deleteRecovery = "nothing was deleted; re-run delete with --recover to remove it without the ownership proof"

// Delete removes every cluster named <prefix>-<positive integer> —
// including clusters left over from a run with a larger count — and clears
// the whole per-prefix state directory; other prefixes' names are never
// touched. Both halves are idempotent (AC-1.5).
//
// Deletion is proof-required: a live cluster is removed only when its state
// record exists and is bound to the live cluster through both identities —
// the control-plane container the runtime reports for the candidate on the
// selected daemon, and the kube-system UID read through the kubeconfig the
// provider exports for that candidate. The container comparison binds the
// proof to the Docker objects this run would delete: kind derives the
// export's endpoint and CA from the candidate's own container, so a
// matching UID alone is data the candidate can serve, while the container
// ID was assigned by the runtime at create and recorded then — a candidate
// whose control-plane container is not the recorded one refuses before its
// export is even requested. The state-tree kubeconfig is not the identity
// channel for candidates, because it can still reach a cluster on another
// daemon. That export is foreign data — kind preserves
// the user fields of the admin.conf inside the candidate's control-plane
// node — so the proof loads it through a restricted reader that accepts only
// the fields kind's export writes and refuses everything else (an exec
// credential plugin, a host file reference, a proxy or TLS override) before
// any credential resolution or request: a candidate cannot execute or read
// on this machine before the ownership comparison refuses the delete. The
// verified container rides through the destructive call itself: the
// provider's deletion selects the cluster's node containers as immutable
// runtime IDs, refuses unless the verified container is among them, and
// removes exactly those IDs without resolving names — a candidate
// replaced mid-run, after its proof or between one deletion and the next,
// stops the run instead of being deleted by name behind the proof.
// Every matching cluster is proven before
// anything is deleted, so the run is all-or-nothing: a same-named foreign
// cluster leaves both the cluster and the local records intact, and so does
// a wrong Docker context — a candidate it lists fails the container or
// instance proof,
// and an empty candidate list falls to the recorded-cluster probe, which
// runs only then (a daemon that lists a proven candidate while another
// record's cluster lives elsewhere still cleans the whole tree). Each
// candidate's cached kubeconfig is preflighted as tree content too — a
// missing cache is fine, an existing one must be a private, caller-owned
// regular file — and the provider's removal is never handed the
// package-owned cache: the verified path never touches any kubeconfig at
// all (it removes containers by ID), and the name-only recovery path is
// handed a scratch path outside the state tree whose file never exists —
// kind's own delete attempts its kubeconfig work first, removes the nodes
// even when that work fails, and returns the saved error only afterwards,
// so a cache kind can read but not rewrite (an unknown mapping with a
// null key, a read-only mode, a stale lock) would delete the nodes and
// then fail the run — and reading the cache could not foretell the
// rewrite. The cache's content therefore never gates the deletion, and
// the whole tree is removed on success anyway. One unproven candidate aborts the run
// wrapping ErrUnproven and naming its remedy: the wrong-context one
// (DOCKER_HOST / docker context) for a container or instance mismatch,
// --recover for intentional removal. When the selected daemon lists no matching candidate
// but a cached kubeconfig still answers — recorded or not — the run
// refuses the same way instead of erasing the tree — an answer means the
// endpoint it names is live, so the selected Docker daemon or
// context may be the wrong one; it does not prove which daemon owns the
// cluster, or that its identity matches the record.
// A plain run whose context was canceled or expired keeps the
// records: a probe read that fails because of that reads as interrupted,
// not dead, and the run checks its context before the cleanup and
// refuses to remove the state tree once it is done — a check before
// the cleanup, not a guard against a cancel landing inside it.
// Records whose clusters are already gone (removed outside
// kind-ocp) are cleaned up with the tree. DeleteOptions with Recover set
// removes every matching cluster without the proof — the recovery path for
// interrupted creates — returning what it removed.
//
// The state boundary is checked before any lifecycle side effect: a state
// directory that exists but is not verifiably kind-ocp state is never
// removed, so delete refuses to run rather than strand unrecognized state
// behind the clusters. The deletion stays pinned to the verified tree — the
// directory is held open and compared before every tree read, before every
// cluster deletion, and before cleanup — so a tree that replaces it at the
// same path mid-deletion (or an ancestor alias re-pointed) is a refusal,
// never a tree to write into or remove; the pre-deletion check re-verifies
// the configured resolution too, so a tree swapped while the proof was
// reading identities stops the run before the destructive handoff instead
// of surfacing from the cleanup after the clusters are gone. Delete writes
// nothing into the state tree; a run whose state root never existed holds
// no tree and removes nothing.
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
	// The cached-kubeconfig preflight, both for the proof-required run
	// and for --recover: an existing cache must be a private,
	// caller-owned regular file. The refusal is a plain error —
	// --recover meets the same wall, because the refusal protects the
	// tree's integrity, not the ownership proof. The cache's content is
	// deliberately not read: nothing in this run decodes it, so only
	// its fitness as tree content is checked.
	for _, name := range candidates {
		if _, err := removal.CheckKubeconfig(name); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue // no cache: nothing to preflight
			}
			return nil, fmt.Errorf("refusing to delete: the kubeconfig cached for %s is not a private, caller-owned file: %w; nothing was deleted",
				name, err)
		}
	}
	// The proof's verified targets: each proven candidate's
	// control-plane container ID, handed into that candidate's
	// deletion, where the node selection that supplies the removed
	// containers' immutable IDs validates it. Recover leaves it empty —
	// it waives the proof, so its removal stays name-only.
	var verifiedTargets map[string]string
	if !recover {
		verifiedTargets, err = c.proveOwnership(ctx, removal, candidates)
		if err != nil {
			return nil, err
		}
	}
	var deleted []string
	// The handoff target exists only on the recovery path: kind's own
	// name-only delete attempts its kubeconfig work (lock, read, strip,
	// write back) against the path it is handed, so --recover gets a
	// scratch path in a fresh private directory outside the state tree
	// whose file never exists — kind reads an empty config there, writes
	// nothing back, and never falls back to $KUBECONFIG or
	// ~/.kube/config. The verified path removes containers by ID and
	// never reads a kubeconfig, so it is handed no path at all.
	handoff := ""
	if recover && len(candidates) > 0 {
		dir, err := os.MkdirTemp("", "kind-ocp-delete-handoff-*")
		if err != nil {
			return nil, err
		}
		defer func() { _ = os.RemoveAll(dir) }()
		handoff = filepath.Join(dir, "kubeconfig")
	}
	for _, name := range candidates {
		// The proof above read the tree this removal verified; a state
		// root replaced or re-pointed since (mid-proof, or between one
		// handoff and the next) must stop the run before the handoff —
		// the cleanup's own refusal would come after the clusters are
		// already gone. Plain runs and --recover both pass here.
		if err := removal.CheckPinned(); err != nil {
			return deleted, fmt.Errorf("refusing to delete: %w", err)
		}
		// The verified target rides through the destructive call itself:
		// the provider's node selection validates it in the same step
		// that supplies the immutable container IDs it removes, so a
		// candidate replaced since its proof — mid-proof, or between one
		// deletion and the next — refuses inside the handoff instead of
		// being deleted by name behind the proof, and a selection that
		// reports nothing at all is that same refusal: the proof and
		// the handoff each resolve the active context on their own, so
		// an empty answer after the proof is a moved context or a
		// moved target, never evidence the verified cluster is gone —
		// the tree stays for a re-run. Recover passes no target: it
		// waived
		// the proof, so its removal stays name-only.
		expected := ""
		if !recover {
			expected = verifiedTargets[name]
		}
		if err := c.prov.Delete(ctx, name, handoff, expected); err != nil {
			if errors.Is(err, provider.ErrTargetReplaced) {
				return deleted, fmt.Errorf("refusing to delete: the verified control-plane container of %s is not among the containers the removal selected "+
					"(the cluster was replaced or removed after the proof verified it, or the active Docker context changed between the proof and the removal); "+
					"if the selected Docker context is wrong, select the DOCKER_HOST or docker context it was created in and re-run; "+
					"otherwise re-run delete to re-prove what remains, or --recover to remove it without the proof", name)
			}
			return deleted, err
		}
		deleted = append(deleted, name)
		c.log.Info("deleted kind cluster", "cluster", name)
	}
	// A plain run whose caller left keeps the records at this check:
	// whatever the proof could not finish checking may still back a
	// live cluster, so the refusal keeps the tree and a re-run
	// completes the cleanup. Recover keeps its contract — the proof
	// was waived up front, so nothing is left unvouched-for by
	// stopping here.
	if !recover {
		if err := ctx.Err(); err != nil {
			return deleted, fmt.Errorf("refusing to delete: the run was canceled before its cleanup: %w", err)
		}
	}
	if err := removal.Remove(); err != nil {
		return deleted, err
	}
	return deleted, nil
}

// proveOwnership refuses the delete run when any candidate cannot be
// proven kind-ocp's own: its state record must exist, be bound to a
// cluster instance, and match both of the live cluster's identities —
// the control-plane container the runtime reports for the candidate on
// the selected daemon, and the instance UID read through the kubeconfig
// the provider exports for it. The container comparison is the binding
// to the Docker objects this run would delete: kind's export derives
// its endpoint and CA from the candidate's own container (kind v0.33.0
// even takes the endpoint from a container label when one is present),
// so the UID a matching endpoint serves is data the candidate chose —
// a foreign candidate can authenticate and serve the recorded UID, and
// without the container comparison the delete would remove the foreign
// cluster and erase the records behind that answer. The container ID is
// assigned by the runtime at create and immutable, so a candidate whose
// control-plane container is not the recorded one refuses, whatever its
// kubeconfig says; the container check runs before the export is even
// requested. The export remains foreign data (kind preserves the user
// fields of the admin.conf inside the candidate's control-plane node),
// so it is loaded through the restricted reader, never as trusted
// client-go configuration: an exec credential plugin, a host file
// reference, or a candidate-controlled proxy or TLS override in it
// refuses the run before anything resolves or runs on this machine.
// The state-tree kubeconfig is not the identity channel for candidates:
// it can still reach the recorded cluster on another daemon, so a match
// through it proves nothing about what this run would remove. With no
// candidate at all, a cached kubeconfig that still answers — recorded
// or not — means the tree may hold the only local export of a live
// cluster under another daemon or context, and the run refuses rather
// than erase it, while a dead kubeconfig beside an empty candidate
// list is the genuinely-gone case whose cleanup must keep working. The proof runs
// before anything is deleted, so the run is all-or-nothing: one
// unproven candidate leaves every cluster and the whole state tree in
// place. The candidate refusals wrap ErrUnproven and name the
// wrong-context remedy for an identity mismatch and --recover for
// intentional removal; the preflight and cancellation refusals are
// plain errors — --recover delivers neither, and a canceled run's
// remedy is a re-run. The returned map carries each proven candidate's
// verified container ID to the deletion loop, which passes it into the
// provider's removal: the node selection there validates it and
// removes the selected immutable IDs, never names.
func (c *Client) proveOwnership(ctx context.Context, removal *state.Removal, candidates []string) (map[string]string, error) {
	verified := make(map[string]string, len(candidates))
	for _, name := range candidates {
		rec, found, err := removal.Record(name)
		if err != nil {
			return nil, fmt.Errorf("refusing to delete: %w: reading the state record for %s failed: %w",
				ErrUnproven, name, err)
		}
		if !found {
			return nil, fmt.Errorf("refusing to delete: %w: cluster %s matches the generated shape for prefix %q but has no kind-ocp state record (another Docker context, a foreign cluster, or an interrupted create); %s",
				ErrUnproven, name, c.cfg.Prefix, deleteRecovery)
		}
		if rec.InstanceID == "" {
			return nil, fmt.Errorf("refusing to delete: %w: the state record for %s is not bound to a cluster instance (its create run was interrupted before the cluster identity was recorded); %s",
				ErrUnproven, name, deleteRecovery)
		}
		if rec.ControlPlaneContainerID == "" {
			return nil, fmt.Errorf("refusing to delete: %w: the state record for %s is not bound to the cluster's control-plane container (it predates the binding; create does not establish it on reuse, so select the DOCKER_HOST or docker context it was created in if the selected one is wrong); %s",
				ErrUnproven, name, deleteRecovery)
		}
		liveContainer, err := c.prov.ControlPlaneContainerID(ctx, name)
		if err != nil {
			return nil, fmt.Errorf("refusing to delete: %w: resolving the control-plane container of %s failed: %w; %s",
				ErrUnproven, name, err, deleteRecovery)
		}
		if liveContainer != rec.ControlPlaneContainerID {
			return nil, fmt.Errorf("refusing to delete: %w: the live cluster %s is not the instance create recorded (its control-plane container does not match the record; it was probably deleted and re-created outside kind-ocp, or this is another Docker context's cluster); if the selected Docker context is wrong, select the DOCKER_HOST or docker context it was created in and re-run; if removing this cluster is intended, %s",
				ErrUnproven, name, deleteRecovery)
		}
		verified[name] = liveContainer
		live, err := c.candidateInstanceID(ctx, name)
		if err != nil {
			return nil, fmt.Errorf("refusing to delete: %w: reading the identity of %s through the kubeconfig the provider exported for it failed: %w; %s",
				ErrUnproven, name, err, deleteRecovery)
		}
		if live != rec.InstanceID {
			return nil, fmt.Errorf("refusing to delete: %w: the live cluster %s is a different instance than the one in state (it was probably deleted and re-created outside kind-ocp, or this is another Docker context's cluster); if the selected Docker context is wrong, select the DOCKER_HOST or docker context it was created in and re-run; if removing this cluster is intended, %s",
				ErrUnproven, name, deleteRecovery)
		}
	}
	if len(candidates) > 0 {
		return verified, nil
	}
	return nil, c.refuseWhenCachedClustersLive(ctx, removal)
}

// candidateInstanceID reads the candidate's instance identifier through
// the provider's own view of it: the kubeconfig the provider exports
// for the candidate on the selected daemon, written to a private temp
// directory outside the state tree and removed after the read. What
// the provider exports is the cluster the provider would delete; the
// state-tree kubeconfig can still reach a cluster on another daemon
// and proves nothing about that. The export is foreign data — kind
// preserves the user fields of the admin.conf inside the candidate's
// control-plane node — so it is loaded through the restricted reader,
// which refuses every field kind's export does not write (an exec
// credential plugin, a host file reference, a proxy or TLS override)
// before any credential resolution or request, and builds the client
// from the https endpoint and the embedded CA and client cert/key
// alone.
func (c *Client) candidateInstanceID(ctx context.Context, name string) (string, error) {
	dir, err := os.MkdirTemp("", "kind-ocp-delete-proof-*")
	if err != nil {
		return "", err
	}
	// Always removed, refusal or success: the exported file is a
	// cluster-admin credential.
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, "kubeconfig")
	if err := c.prov.ExportKubeconfig(ctx, name, path); err != nil {
		return "", err
	}
	cs, err := c.proofClientset(path)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeouts.NodeReady)
	defer cancel()
	return kube.ClusterInstanceID(ctx, cs)
}

// refuseWhenCachedClustersLive guards the empty-candidate case: the
// selected daemon lists no cluster matching the prefix's generated
// shape, so the tree is about to be erased as "genuinely gone" — unless
// one of its cached kubeconfigs still answers, recorded or not, which
// means the endpoint that kubeconfig names is live, so the selected
// daemon or context may be the wrong one — an answer does not
// establish which daemon owns the cluster, or that its identity
// matches the record — and the run refuses rather than erase the tree.
// The probe enumerates caches, not records: a cache with no record
// beside it is the interrupted first create's shape (create publishes
// its export before the record write, so a run that dies or fails
// between the two leaves an answering cache nothing names), and the
// `kubeconfig` command's export and a lost record's leftover are the
// same shape — erasing an answering cache removes the only local
// export of a live cluster. The probe is header-based: liveness is
// the receipt of an HTTP response, whatever its status or body,
// because an answer this credential cannot turn into a read (a 401,
// a 403, a body that dies mid-transmission, a 200 nothing could
// decode) still proves the endpoint live — and no UID is read through
// the state kubeconfig at all, so nothing about the answer's content
// can flip the verdict. A cache that is absent, unverifiable, or that
// does not answer counts as dead, so the genuinely-gone cleanup keeps
// working even when the original daemon is down; an endpoint that
// never returns headers — connection refused, no route, a failed TLS
// handshake, silence past the probe's own bound — reads as dead too.
// Caches are probed in sorted order and the first refusal
// short-circuits, so it names one deterministic offender. The refusal
// is a plain error, not ErrUnproven: --recover would erase the tree —
// an answering cache included — without removing any cluster from the
// selected daemon, so the remedy the refusal names — the
// wrong-context fix — is the only real one. A run whose caller
// canceled or timed out is a refusal, not a verdict: a probe
// abandoned because the caller's context ended is not evidence the
// cache is dead, so the check stops and fails closed with the
// context error.
func (c *Client) refuseWhenCachedClustersLive(ctx context.Context, removal *state.Removal) error {
	names, err := removal.KubeconfigNames()
	if err != nil {
		return fmt.Errorf("refusing to delete: reading the cached kubeconfigs through the state tree failed: %w", err)
	}
	for _, name := range names {
		kubeconfigPath, err := removal.CheckKubeconfig(name)
		if err != nil {
			continue // absent or unverifiable: dead
		}
		answered, probeErr := kube.EndpointAnswered(ctx, kubeconfigPath)
		if probeErr != nil {
			// The probe reached no verdict because the caller left:
			// reading "no answer" into "genuinely gone" would erase a
			// kubeconfig a live cluster still needs.
			return fmt.Errorf("refusing to delete: checking whether the kubeconfig cached for %s still answers was interrupted: %w",
				name, probeErr)
		}
		if answered {
			return fmt.Errorf(
				"refusing to delete: no cluster matching the generated shape for prefix %q exists on the selected daemon, but the kubeconfig cached for %s still answers — the endpoint it names is live (any answer counts: a forbidden or unauthorized one, or one whose body cannot be read, proves the endpoint live), so the selected Docker daemon or context may be the wrong one (an answer does not prove which daemon owns the cluster); select the DOCKER_HOST or docker context it was created in and re-run; nothing was deleted and the state tree is intact",
				c.cfg.Prefix, name)
		}
		// No answer: dead. Keep probing the remaining caches.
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
	// StatusWarn marks an advisory row: it names context, never a
	// failure, and cannot change verify's exit code.
	StatusWarn CheckStatus = "WARN"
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
// failing check is a FAIL with detail; only structural problems (unknown
// cluster name, no clusters at all) return an error.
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
// not bound to the live cluster instance FAILs "instance-id". A bound
// record whose live control-plane container is not the recorded one FAILs
// "control-plane-container": the UID the instance check compared is data
// the candidate served through its own export, so the container binding
// is what ties the verified cluster to the Docker objects — the same
// binding create's reuse and delete's proof require — and both identity
// FAILs stop the cluster's remaining checks (meaningless against a
// cluster the record does not describe) before the staged kubeconfig is
// published into the cache. Every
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
		// The count assertion first: with every cluster gone it FAILs
		// and the results are returned without the structural error.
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

	// The cache path is resolved (and preflighted) first — an unsafe
	// existing cache refuses before any provider call — and the whole
	// per-cluster operation is bound to that one verified tree: the
	// record read and the publish below resolve through it and never
	// through the configured state root again, and the publish refuses
	// outright when the configured root no longer resolves to it, so an
	// ancestor alias re-pointed mid-verify can neither swap the record
	// under the identity checks nor carry their approved bytes into
	// another tree. The candidate's kubeconfig is exported to a staging
	// path outside the state tree and read from there: publishing it
	// into the cache before the record's identity checks pass would let
	// a same-named foreign cluster overwrite the kubeconfig that
	// protects the recorded cluster from the empty-daemon cleanup. It is
	// published only after the checks bind it to the cluster the record
	// names.
	tree, err := c.store.OpenTree()
	if err != nil {
		results = append(results, CheckResult{
			Cluster: info.Name,
			Check:   "kubeconfig",
			Status:  StatusFail,
			Detail:  err.Error(),
		})
		return results, vc
	}
	kubeconfigPath, err := tree.KubeconfigPath(info.Name)
	if err != nil {
		results = append(results, CheckResult{
			Cluster: info.Name,
			Check:   "kubeconfig",
			Status:  StatusFail,
			Detail:  err.Error(),
		})
		return results, vc
	}
	staged, discardStaged, err := stageKubeconfig(info.Name)
	if err != nil {
		results = append(results, CheckResult{
			Cluster: info.Name,
			Check:   "kubeconfig",
			Status:  StatusFail,
			Detail:  err.Error(),
		})
		return results, vc
	}
	// Always run, refusal or success: the staged file is a
	// cluster-admin credential.
	defer discardStaged()
	if err := c.prov.ExportKubeconfig(ctx, info.Name, staged); err != nil {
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
	readyResult, readyCount := c.checkNodesReady(ctx, info, staged)
	rec, found, err := tree.Record(info.Name)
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

	recordResults, stop := c.checkRecordIdentity(ctx, info.Name, rec, staged)
	results = append(results, recordResults...)
	if stop {
		return results, vc
	}
	// The publish's other gate: the recorded control-plane container.
	// The instance UID the checks above compared is data the candidate
	// served through its own export, and a same-named cluster restored
	// from the same Kubernetes data can report the recorded UID under a
	// different control-plane container — so a bound record must also
	// carry the live container before the staged kubeconfig may replace
	// the cache, the same binding create's reuse and delete's proof
	// require. A record without the binding predates it and keeps the
	// UID-only check — verify can no more establish the container than
	// create can on reuse (§3.4).
	if rec.ControlPlaneContainerID != "" {
		container, cerr := c.prov.ControlPlaneContainerID(ctx, info.Name)
		if cerr != nil {
			results = append(results, CheckResult{
				Cluster: info.Name,
				Check:   "control-plane-container",
				Status:  StatusFail,
				Detail:  fmt.Sprintf("resolving the control-plane container: %v", cerr),
			})
			return results, vc
		}
		if container != rec.ControlPlaneContainerID {
			results = append(results, CheckResult{
				Cluster: info.Name,
				Check:   "control-plane-container",
				Status:  StatusFail,
				Detail: "the live cluster's control-plane container is not the one its record is bound to " +
					"(it was probably deleted and re-created outside kind-ocp, or this is another Docker context's cluster); " +
					"select the DOCKER_HOST or docker context it was created in and re-run, " +
					"otherwise delete and re-create; the cached kubeconfig was left untouched",
			})
			return results, vc
		}
	}
	// Creator/verifier version skew, named ahead of the per-layer
	// rows it explains: the image-building layers derive their
	// expected image refs from each binary's embedded source, so the
	// refs a different build produced may legitimately differ from
	// this one's. Advisory only — the row never fails verify (the
	// drift checks stay fail-closed on their own), and a creator
	// version that was not recorded keeps today's behavior exactly.
	// Only past the identity checks above: a record that fails them
	// describes a different cluster, and its creator version says
	// nothing about this one.
	if creator, verifier := rec.CreatorVersion, c.verifierVersion; version.Skew(creator, verifier) {
		results = append(results, CheckResult{
			Cluster: info.Name,
			Check:   "version-skew",
			Status:  StatusWarn,
			Detail: fmt.Sprintf("cluster created by kind-ocp %s, verify runs %s — the image-building layers' image-ref checks compare refs derived from each binary's embedded source, so the refs may differ across versions",
				creator, verifier),
		})
	}

	// The legacy check is a check, not authorization to publish: its
	// match is candidate-served data a same-named restore can pass, so
	// a record without the container binding publishes the staged
	// kubeconfig only where no cache exists. An existing cache stays:
	// it names the endpoint the empty-daemon delete probe reads, and
	// replacing it with a restore's endpoint would let that later
	// delete read the original cluster's live endpoint as dead and
	// erase the records behind it.
	publish := true
	if rec.ControlPlaneContainerID == "" {
		_, statErr := os.Stat(kubeconfigPath)
		publish = os.IsNotExist(statErr)
	}
	// The staged kubeconfig described the cluster the record is bound
	// to: publish it so the cache exists for later runs, and bind this
	// verified cluster to the cache path the cross-cluster check and
	// the layers read. A cluster whose record did not verify keeps
	// whatever cache was there before — including none. A legacy record
	// that kept an existing cache publishes nothing: the layers and the
	// cross-cluster check read the cache that stayed, which still names
	// the endpoint the record described when that cache was published —
	// the endpoint the empty-daemon delete probe protects.
	if publish {
		if err := tree.PublishKubeconfig(info.Name, staged); err != nil {
			results = append(results, CheckResult{
				Cluster: info.Name,
				Check:   "kubeconfig",
				Status:  StatusFail,
				Detail:  err.Error(),
			})
			return results, vc
		}
	}
	vc.kubeconfigPath = kubeconfigPath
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
		// The recorded creator version, so the image-building layers
		// can name creator/verifier skew in their drift findings.
		CreatorVersion: rec.CreatorVersion,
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

// checkRecordIdentity verifies that the record describes the live cluster.
// It FAILs create-status when the record is pending, and FAILs instance-id
// — with stop=true, skipping the remaining layer checks — when the record
// is not bound to a cluster instance, when the live identity cannot be
// read, or when the live cluster is a different instance than the recorded
// one.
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
// to build is in the inventory, against the expectation create persisted —
// never the count this client happened to resolve, so a plain verify under
// a different resolved count cannot drift the assertion.
//
// The check degrades to a SKIP — never a false FAIL — whenever the
// expectation cannot be asserted: no expectation (state written by an older
// binary), an unreadable one, or a value no create could have written. The
// count is classified before any name is generated: a corrupt count can be
// arbitrarily large, so classifying first keeps the FAIL detail and verify's
// memory bounded. Extra prefix-scoped clusters beyond the expectation are
// not a FAIL: leftovers from a larger count are supported state.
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
// applies the record's worker expectation to the collected result: a
// recorded worker that vanished must FAIL, never pass on the nodes that
// remain. A record that cannot assert a worker count leaves this check's
// own one-node minimum, never a false FAIL.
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
// export into. The re-export also refuses when the record is bound to a
// control-plane container the live cluster does not carry: that live
// cluster is a foreign same-named one, and caching its kubeconfig would
// overwrite the cache that protects the recorded cluster from the
// empty-daemon cleanup.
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
	// The re-export would overwrite the cache — the cache delete's
	// empty-daemon probe reads — so a bound record whose live container
	// does not match refuses instead: the live cluster is a foreign
	// same-named one, and its kubeconfig must not become the recorded
	// cluster's cache. A record without the binding cannot prove either
	// way and keeps the export.
	if found {
		if rec, recFound, _ := c.store.Record(name); recFound && rec.ControlPlaneContainerID != "" {
			container, cerr := c.prov.ControlPlaneContainerID(ctx, name)
			if cerr != nil {
				return "", cerr
			}
			if container != rec.ControlPlaneContainerID {
				return "", fmt.Errorf(
					"refusing to re-export the kubeconfig for %s: the live cluster's control-plane container is not the one its record is bound to "+
						"(this is another Docker context's cluster, or the cluster was deleted and re-created outside kind-ocp); "+
						"select the DOCKER_HOST or docker context it was created in and re-run; the cached kubeconfig was left untouched",
					name)
			}
		}
	}
	path, err = c.store.KubeconfigPath(name)
	if err != nil {
		return "", err
	}
	if err := c.prov.ExportKubeconfig(ctx, name, path); err != nil {
		return "", err
	}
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
// exists — without re-exporting it. found is false when no state copy
// exists; an unmanaged cluster can hold one (an export creates no record,
// or a managed cluster's record was lost). A caller that needs the file
// re-exported must use Kubeconfig. name must be a generated cluster name
// for this prefix. A copy that fails the state boundary's verification is
// an error, never a path. The path is the on-disk bytes as the walk
// resolved them: it can carry bytes that are not valid UTF-8 (legal in
// paths), which JSON cannot carry without replacing them, so a caller
// that renders the path in JSON refuses such a path instead of emitting
// one that was never verified (list does).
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
