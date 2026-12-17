package kindocp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
	"k8s.io/client-go/kubernetes"

	"github.com/stackrox/kind-ocp/config"
	"github.com/stackrox/kind-ocp/internal/builtin"
	"github.com/stackrox/kind-ocp/internal/digestcheck"
	"github.com/stackrox/kind-ocp/internal/layers/machineconfig"
	"github.com/stackrox/kind-ocp/internal/layers/monitoring/monitoringpins"
	"github.com/stackrox/kind-ocp/internal/layers/olm"
	"github.com/stackrox/kind-ocp/internal/layers/serviceca"
	"github.com/stackrox/kind-ocp/internal/state"
	"github.com/stackrox/kind-ocp/layers"
)

// The create-time digest preflight: what it probes, when it refuses,
// and what it must never do (provision anything before the verdict,
// fail a create whose pins it could not classify, block a reused
// cluster's reconcile over a registry verdict alone).

// probeLayer is a fake layer carrying digest-pinned registry images
// for the preflight; images, when set, is what PinnedImages returns
// unless pinnedFunc replaces the whole call.
type probeLayer struct {
	recordingLayer
	images     []layers.PinnedImage
	imagesErr  error
	pinnedFunc func(ctx context.Context, env layers.Env) ([]layers.PinnedImage, error)
}

func (l *probeLayer) PinnedImages(ctx context.Context, env layers.Env) ([]layers.PinnedImage, error) {
	if l.pinnedFunc != nil {
		return l.pinnedFunc(ctx, env)
	}
	return l.images, l.imagesErr
}

// digestResolverFake records every resolved reference and answers the
// resolutions it was seeded with (Resolvable for anything unseeded).
type digestResolverFake struct {
	mu          sync.Mutex
	refs        []string
	resolutions map[string]digestcheck.Resolution
}

func (f *digestResolverFake) resolve(_ context.Context, ref string) (digestcheck.Resolution, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// The production resolver refuses a malformed reference before
	// any request; the fake holds the same contract.
	if _, _, _, err := digestcheck.PinnedDigestURL(ref); err != nil {
		return digestcheck.Unknown, "", err
	}
	f.refs = append(f.refs, ref)
	if res, ok := f.resolutions[ref]; ok {
		return res, "seeded", nil
	}
	return digestcheck.Resolvable, "", nil
}

func (f *digestResolverFake) resolved() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.refs)
}

// deadDigest is a well-formed digest that never existed: the fixture
// ref the refusal tests resolve as Missing.
var deadDigest = strings.Repeat("d", 64)

// createdNames returns the clusters the fake provisioner created, so
// the refusal tests prove nothing was provisioned.
func (f *fakeProvisioner) createdNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.created)
}

// A missing digest refuses the create before anything is provisioned,
// naming the layer and the digest and the remedy.
func TestCreateRefusesAMissingDigestBeforeProvisioning(t *testing.T) {
	cfg := testConfig(t, 1, "full")
	prov := newFakeProvisioner()
	reg := layers.NewRegistry()
	dead := "quay.io/example/dead-operator@sha256:" + deadDigest
	if err := reg.Register(&probeLayer{recordingLayer: recordingLayer{name: "one"}, images: []layers.PinnedImage{{Ref: dead}}}); err != nil {
		t.Fatal(err)
	}
	client := newTestClient(t, cfg, reg, prov)
	resolver := &digestResolverFake{resolutions: map[string]digestcheck.Resolution{dead: digestcheck.Missing}}
	client.resolveDigest = resolver.resolve

	_, err := client.Create(context.Background())
	if err == nil {
		t.Fatal("the create with a dead pin succeeded")
	}
	for _, want := range []string{"layer one", dead, "before anything was provisioned", "manifest is unknown"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q: %s", want, err)
		}
	}
	if created := prov.createdNames(); len(created) != 0 {
		t.Errorf("the refused create provisioned %v", created)
	}
	if got := resolver.resolved(); !slices.Equal(got, []string{dead}) {
		t.Errorf("the probe resolved %v, want exactly the dead pin", got)
	}
}

// A not-anonymously-pullable digest refuses the create the same way:
// kind nodes pull anonymously, so a pin the registry will not serve
// anonymously fails every create at rollout.
func TestCreateRefusesAnUnpullableDigest(t *testing.T) {
	cfg := testConfig(t, 1, "full")
	prov := newFakeProvisioner()
	reg := layers.NewRegistry()
	gated := "ghcr.io/example/gated@sha256:" + deadDigest
	if err := reg.Register(&probeLayer{recordingLayer: recordingLayer{name: "one"}, images: []layers.PinnedImage{{Ref: gated}}}); err != nil {
		t.Fatal(err)
	}
	client := newTestClient(t, cfg, reg, prov)
	client.resolveDigest = (&digestResolverFake{resolutions: map[string]digestcheck.Resolution{gated: digestcheck.Unpullable}}).resolve

	_, err := client.Create(context.Background())
	if err == nil {
		t.Fatal("the create with an unpullable pin succeeded")
	}
	for _, want := range []string{"layer one", gated, "not anonymously pullable"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q: %s", want, err)
		}
	}
	if created := prov.createdNames(); len(created) != 0 {
		t.Errorf("the refused create provisioned %v", created)
	}
}

// The fresh clusters' kind node image governs whether a refusable
// verdict is conclusive: the stock image's nodes must pull every
// deployed pin anonymously at rollout, so a dead pin there is a
// certain failure and refuses fast (previous tests); a custom image
// can carry preloaded images and the layers' pods pull IfNotPresent,
// so the same dead pin may start from the node's own image cache —
// the probe cannot see a node image's contents, so the same answers
// stay advisory there. Both policies run over the same missing
// deployed pin.
func TestCreateGovernsRefusableAnswersByTheFreshNodeImage(t *testing.T) {
	for name, resolution := range map[string]digestcheck.Resolution{
		"an anonymous denial": digestcheck.Unpullable,
		"a missing digest":    digestcheck.Missing,
	} {
		for _, policy := range []struct {
			nodeImage string
			refuses   bool
		}{
			{config.DefaultKindNodeImage, true},
			{"kindest/node:custom-preload", false},
		} {
			t.Run(name+" over "+map[bool]string{true: "the stock node image", false: "a custom node image"}[policy.refuses], func(t *testing.T) {
				cfg := testConfig(t, 1, "full")
				cfg.KindNodeImage = policy.nodeImage
				prov := newFakeProvisioner()
				reg := layers.NewRegistry()
				dead := "quay.io/example/dead-operator@sha256:" + deadDigest
				if err := reg.Register(&probeLayer{recordingLayer: recordingLayer{name: "one"}, images: []layers.PinnedImage{{Ref: dead}}}); err != nil {
					t.Fatal(err)
				}
				client := newTestClient(t, cfg, reg, prov)
				resolver := &digestResolverFake{resolutions: map[string]digestcheck.Resolution{dead: resolution}}
				client.resolveDigest = resolver.resolve
				client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }

				_, err := client.Create(context.Background())
				if policy.refuses {
					if err == nil {
						t.Fatal("the create with a dead deployed pin over the stock node image succeeded")
					}
					for _, want := range []string{"layer one", dead, refusalWhy(resolution)} {
						if !strings.Contains(err.Error(), want) {
							t.Errorf("the refusal does not name %q: %s", want, err)
						}
					}
					if created := prov.createdNames(); len(created) != 0 {
						t.Errorf("the refused create provisioned %v", created)
					}
					return
				}
				if err != nil {
					t.Fatalf("a dead deployed pin over a custom node image failed the create: %v", err)
				}
				if got := resolver.resolved(); !slices.Equal(got, []string{dead}) {
					t.Errorf("the probe resolved %v, want the dead pin probed and answered, not skipped", got)
				}
				if created := prov.createdNames(); !slices.Equal(created, []string{"p-1"}) {
					t.Errorf("created = %v, want [p-1]", created)
				}
			})
		}
	}
}

// The build and in-node pull policies differ on both refusable
// answers. The host's docker build pulls build inputs with its own
// credential store, and BuildKit can use the exact digest the host
// already holds when the remote lookup fails — so a registry that
// gates anonymous reads, or garbage-collected the digest, does not
// refuse the create over a host-only build input: the build may still
// succeed. Kind nodes pull deployed pins anonymously (previous
// tests), so the same answers refuse there.
func TestCreateTreatsRefusableAnswersAsAdvisoryOnlyForHostPulledInputs(t *testing.T) {
	for name, resolution := range map[string]digestcheck.Resolution{
		"an anonymous denial": digestcheck.Unpullable,
		"a missing digest":    digestcheck.Missing,
	} {
		t.Run(name+" is advisory for a host build input", func(t *testing.T) {
			cfg := testConfig(t, 1, "full")
			prov := newFakeProvisioner()
			reg := layers.NewRegistry()
			gated := "ghcr.io/example/private-builder@sha256:" + deadDigest
			if err := reg.Register(&probeLayer{recordingLayer: recordingLayer{name: "one"}, images: []layers.PinnedImage{{Ref: gated, HostPulled: true}}}); err != nil {
				t.Fatal(err)
			}
			client := newTestClient(t, cfg, reg, prov)
			client.resolveDigest = (&digestResolverFake{resolutions: map[string]digestcheck.Resolution{gated: resolution}}).resolve
			client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }

			records, err := client.Create(context.Background())
			if err != nil {
				t.Fatalf("a host build input with %s failed the create: %v", name, err)
			}
			if len(records) != 1 || records[0].Name != "p-1" {
				t.Fatalf("records = %+v, want the one created cluster", records)
			}
			if created := prov.createdNames(); !slices.Equal(created, []string{"p-1"}) {
				t.Errorf("created = %v, want [p-1]", created)
			}
		})
	}
}

// The probes are independent: a stalled first ref holds only its own
// probe, the later dead pin's refusal returns without waiting behind
// it, and every planned ref is attempted — a stalled registry cannot
// consume the others' opportunity to answer.
func TestCreateReturnsTheFirstConclusiveRefusalWithoutWaitingBehindAStalledProbe(t *testing.T) {
	cfg := testConfig(t, 1, "full")
	prov := newFakeProvisioner()
	reg := layers.NewRegistry()
	stalled := "quay.io/example/stalled-registry@sha256:" + strings.Repeat("e", 64)
	dead := "quay.io/example/dead-operator@sha256:" + deadDigest
	if err := reg.Register(&probeLayer{recordingLayer: recordingLayer{name: "one"}, images: []layers.PinnedImage{{Ref: stalled}, {Ref: dead}}}); err != nil {
		t.Fatal(err)
	}
	client := newTestClient(t, cfg, reg, prov)
	started := make(chan struct{})
	release := make(chan struct{})
	// A fatal assertion below must not strand the gated resolver's
	// goroutine: the cleanup unblocks it whatever path the test ends
	// on, and the once keeps the explicit release at the bottom from
	// double-closing.
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	client.resolveDigest = func(_ context.Context, ref string) (digestcheck.Resolution, string, error) {
		if ref == stalled {
			// The stalled probe announces itself, then holds: the
			// refusal must not wait for it, and nothing may keep it
			// from being attempted.
			close(started)
			<-release
			return digestcheck.Resolvable, "", nil
		}
		return digestcheck.Missing, "seeded", nil
	}

	errCh := make(chan error, 1)
	go func() {
		_, err := client.Create(context.Background())
		errCh <- err
	}()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("the create with a dead pin behind a stalled one succeeded")
		}
		for _, want := range []string{dead, "manifest is unknown"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the refusal does not name %q: %s", want, err)
			}
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the refusal waited behind the stalled probe: the probes are not independent")
	}
	if created := prov.createdNames(); len(created) != 0 {
		t.Errorf("the refused create provisioned %v", created)
	}
	// Every planned ref is attempted whatever any other registry
	// does: the stalled probe runs to its hold independently of the
	// dead one's verdict.
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the stalled ref was never attempted: a stalled registry consumed the other probes' opportunity")
	}
	unblock()
}

// Unknown is not a refusal: an outage never fails a create whose pins
// resolve — the create proceeds and the layer rollout reports the
// truth if a pin really is dead.
func TestCreateProceedsWhenTheProbeCannotClassify(t *testing.T) {
	cfg := testConfig(t, 1, "full")
	prov := newFakeProvisioner()
	reg := layers.NewRegistry()
	opaque := "quay.io/example/unreachable@sha256:" + deadDigest
	if err := reg.Register(&probeLayer{recordingLayer: recordingLayer{name: "one"}, images: []layers.PinnedImage{{Ref: opaque}}}); err != nil {
		t.Fatal(err)
	}
	client := newTestClient(t, cfg, reg, prov)
	client.resolveDigest = (&digestResolverFake{resolutions: map[string]digestcheck.Resolution{opaque: digestcheck.Unknown}}).resolve
	client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }

	records, err := client.Create(context.Background())
	if err != nil {
		t.Fatalf("an unclassifiable pin failed the create: %v", err)
	}
	if len(records) != 1 || records[0].Name != "p-1" {
		t.Fatalf("records = %+v, want the one created cluster", records)
	}
	if created := prov.createdNames(); !slices.Equal(created, []string{"p-1"}) {
		t.Errorf("created = %v, want [p-1]", created)
	}
}

// The probe reads the resolved configuration: a layer's override
// replaces the compiled pin in the probe set, and the refusal names
// the override the run would deploy. The override lives on a
// reviewed registry, so the preflight reads it — mirror-hosted
// overrides are never read (next test).
func TestCreateProbesTheResolvedSettings(t *testing.T) {
	cfg := testConfig(t, 1, "full")
	override := "quay.io/corp/service-ca-operator@sha256:" + deadDigest
	var node yaml.Node
	if err := yaml.Unmarshal([]byte(fmt.Sprintf("images:\n  operator: %s\n", override)), &node); err != nil {
		t.Fatal(err)
	}
	cfg.Layers["one"] = node
	prov := newFakeProvisioner()
	reg := layers.NewRegistry()
	if err := reg.Register(&settingsEchoLayer{name: "one"}); err != nil {
		t.Fatal(err)
	}
	client := newTestClient(t, cfg, reg, prov)
	resolver := &digestResolverFake{resolutions: map[string]digestcheck.Resolution{override: digestcheck.Missing}}
	client.resolveDigest = resolver.resolve

	_, err := client.Create(context.Background())
	if err == nil {
		t.Fatal("the create with a dead override succeeded")
	}
	if !strings.Contains(err.Error(), override) {
		t.Errorf("the refusal does not name the configured override: %s", err)
	}
	if got := resolver.resolved(); !slices.Equal(got, []string{override}) {
		t.Errorf("the probe resolved %v, want the override alone", got)
	}
}

// A mirror-hosted override is never read: no request leaves the
// machine (the resolver fake is the proof — it records every ref the
// preflight would resolve), the pin stays advisory whatever its pull
// policy, and the create proceeds. A configured reference must not
// direct CLI egress to an unreviewed host, and a verdict from the
// CLI's network path is not the nodes'.
func TestCreateSkipsAMirrorOverride(t *testing.T) {
	cfg := testConfig(t, 1, "full")
	override := "mirror.example.com/corp/service-ca-operator@sha256:" + deadDigest
	var node yaml.Node
	if err := yaml.Unmarshal([]byte(fmt.Sprintf("images:\n  operator: %s\n", override)), &node); err != nil {
		t.Fatal(err)
	}
	cfg.Layers["one"] = node
	prov := newFakeProvisioner()
	reg := layers.NewRegistry()
	if err := reg.Register(&settingsEchoLayer{name: "one"}); err != nil {
		t.Fatal(err)
	}
	logs := &captureHandler{entries: make(chan string, 64)}
	client, err := New(Options{Config: cfg, Registry: reg, Provisioner: prov, Log: slog.New(logs)})
	if err != nil {
		t.Fatal(err)
	}
	resolver := &digestResolverFake{resolutions: map[string]digestcheck.Resolution{override: digestcheck.Missing}}
	client.resolveDigest = resolver.resolve
	client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }

	records, err := client.Create(context.Background())
	if err != nil {
		t.Fatalf("the create with a dead mirror-hosted override failed: %v", err)
	}
	if len(records) != 1 || records[0].Name != "p-1" {
		t.Fatalf("records = %+v, want the one created cluster", records)
	}
	if got := resolver.resolved(); len(got) != 0 {
		t.Errorf("the preflight resolved %v, want no request for a mirror host", got)
	}
	waitForEntry(t, logs.entries, "outside the reviewed set")
}

// settingsEchoLayer decodes an images.operator setting the way the
// real operator layers do, so the probe test proves the Env carries
// the resolved settings.
type settingsEchoLayer struct {
	recordingLayer
}

func (l *settingsEchoLayer) PinnedImages(_ context.Context, env layers.Env) ([]layers.PinnedImage, error) {
	var s struct {
		Images struct {
			Operator string `yaml:"operator"`
		} `yaml:"images"`
	}
	s.Images.Operator = "quay.io/example/compiled-pin@sha256:" + strings.Repeat("a", 64)
	if err := env.DecodeSettings(l.name, &s); err != nil {
		return nil, err
	}
	return []layers.PinnedImage{{Ref: s.Images.Operator}}, nil
}

// The union is deduplicated on the canonical reference: one digest
// shared by two layers, two clusters, and two spellings (the bare
// golang alias and its fully-qualified form) is resolved once, and a
// minimal composition resolves nothing at all.
func TestCreateProbesTheDeduplicatedUnion(t *testing.T) {
	shared := "docker.io/library/golang:1.27.4-alpine@sha256:" + strings.Repeat("9", 64)
	sharedBare := "golang:1.27.4-alpine@sha256:" + strings.Repeat("9", 64)
	other := "quay.io/example/other@sha256:" + deadDigest
	cfg := testConfig(t, 2, "full")
	prov := newFakeProvisioner()
	reg := layers.NewRegistry()
	if err := reg.Register(&probeLayer{recordingLayer: recordingLayer{name: "one"}, images: []layers.PinnedImage{{Ref: shared}}}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(&probeLayer{recordingLayer: recordingLayer{name: "two"}, images: []layers.PinnedImage{{Ref: sharedBare}, {Ref: other}}}); err != nil {
		t.Fatal(err)
	}
	client := newTestClient(t, cfg, reg, prov)
	resolver := &digestResolverFake{}
	client.resolveDigest = resolver.resolve
	client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }

	if _, err := client.Create(context.Background()); err != nil {
		t.Fatalf("Create: %v", err)
	}
	// The bare alias and its fully-qualified form are one probe; which
	// spelling reaches the resolver depends on which layer's call
	// answered first, so the assertion compares canonical forms.
	got := resolver.resolved()
	canonical := make([]string, 0, len(got))
	for _, ref := range got {
		c, err := digestcheck.CanonicalRef(ref)
		if err != nil {
			t.Fatalf("the probe resolved the malformed %q: %v", ref, err)
		}
		canonical = append(canonical, c)
	}
	want := make([]string, 0, 2)
	for _, ref := range []string{shared, other} {
		c, err := digestcheck.CanonicalRef(ref)
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, c)
	}
	slices.Sort(canonical)
	slices.Sort(want)
	if !slices.Equal(canonical, want) {
		t.Errorf("the probe resolved %v over two clusters, want the canonically deduplicated %v (the bare alias is one probe with the fully-qualified form)", canonical, want)
	}

	// A minimal composition selects no layers, so nothing is probed.
	cfgMinimal := testConfig(t, 1, "minimal")
	clientMinimal := newTestClient(t, cfgMinimal, reg, newFakeProvisioner())
	resolverMinimal := &digestResolverFake{}
	clientMinimal.resolveDigest = resolverMinimal.resolve
	clientMinimal.clientset = client.clientset
	if _, err := clientMinimal.Create(context.Background()); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if got := resolverMinimal.resolved(); len(got) != 0 {
		t.Errorf("the minimal composition probed %v", got)
	}
}

// The built-in layers' full-profile probe set through the production
// pipeline: the union of every PinnedImages the eight built-ins
// return, pinned as the preflight's collection boundary — the eight
// deployed pins plus the three builders' shared digest (host-pulled:
// the builders feed a host docker build, whose anonymous denial is
// advisory), never the kind node image (kind fails fast on it), never
// the monitoring bundle (create never pulls it), and never the OLM
// configmap-registry image (no built-in target creates a
// ConfigMap-based CatalogSource). The pull policies are asserted
// behaviorally: a builder-only anonymous denial stays advisory, a
// deployed pin's denial refuses naming it.
func TestCreateFullProfileProbesTheBuiltinsPins(t *testing.T) {
	cfg := testConfig(t, 1, "full")
	want := []string{
		olm.DefaultOperatorImage,
		serviceca.OperatorImage,
		machineconfig.OperatorImage,
		machineconfig.KubeRbacProxyImage,
		monitoringpins.CatalogServerImage,
		monitoringpins.PrometheusImage,
		monitoringpins.OperatorImagePin.DigestRef(),
		monitoringpins.ReloaderImagePin.DigestRef(),
		monitoringpins.BuilderImage,
	}
	slices.Sort(want)

	client := newTestClient(t, cfg, builtin.NewRegistry(), newFakeProvisioner())
	resolver := &digestResolverFake{}
	client.resolveDigest = resolver.resolve
	plans, err := client.planClusters()
	if err != nil {
		t.Fatal(err)
	}
	if err := client.probePinnedImages(context.Background(), plans); err != nil {
		t.Fatalf("the full-profile preflight refused a healthy create: %v", err)
	}
	got := resolver.resolved()
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("the full-profile probe set = %v\nwant %v", got, want)
	}
	if len(got) != 9 {
		t.Errorf("the full-profile probe set carries %d unique refs; update this pin list and the design record when the boundary changes", len(got))
	}

	// The builder's anonymous denial is advisory: the host build may
	// authenticate, so the probe alone refuses nothing.
	builderDenied := newTestClient(t, cfg, builtin.NewRegistry(), newFakeProvisioner())
	builderDenied.resolveDigest = (&digestResolverFake{resolutions: map[string]digestcheck.Resolution{
		monitoringpins.BuilderImage: digestcheck.Unpullable,
	}}).resolve
	plans, err = builderDenied.planClusters()
	if err != nil {
		t.Fatal(err)
	}
	if err := builderDenied.probePinnedImages(context.Background(), plans); err != nil {
		t.Fatalf("a builder-only anonymous denial refused the create: %v", err)
	}

	// A deployed pin's denial is conclusive and names the pin.
	deployedDenied := newTestClient(t, cfg, builtin.NewRegistry(), newFakeProvisioner())
	deployedDenied.resolveDigest = (&digestResolverFake{resolutions: map[string]digestcheck.Resolution{
		monitoringpins.PrometheusImage: digestcheck.Unpullable,
	}}).resolve
	plans, err = deployedDenied.planClusters()
	if err != nil {
		t.Fatal(err)
	}
	err = deployedDenied.probePinnedImages(context.Background(), plans)
	if err == nil {
		t.Fatal("a deployed pin's anonymous denial did not refuse the create")
	}
	if !strings.Contains(err.Error(), monitoringpins.PrometheusImage) {
		t.Errorf("the refusal does not name the denied deployed pin: %s", err)
	}
	if strings.Contains(err.Error(), monitoringpins.BuilderImage) {
		t.Errorf("the refusal names the builder, whose denial is advisory: %s", err)
	}
}

// The release lookup a PinnedImages call performs — an OLM override's
// manifest fetch — is resolved once per create even when the plans
// carry different compositions (collection is once per selected layer
// name, not once per composition), runs concurrently with the other
// layers' probes, and is cancelled the moment the preflight refuses:
// the refusal does not wait behind a stalled release host, and the
// stalled lookup does not outlive the create that gave up on it.
func TestCreateResolvesTheReleaseLookupOnceAndRefusesWithoutWaitingForIt(t *testing.T) {
	cfg := testConfig(t, 2, "full")
	// Two different compositions, both selecting the slow layer: p-1
	// keeps the full composition, p-2 takes a narrower one. A
	// per-composition collector would fetch the release twice.
	cfg.Profiles["slowonly"] = config.Profile{Layers: []string{"slow"}}
	cfg.Clusters["p-2"] = config.ClusterOverride{Profile: "slowonly"}
	prov := newFakeProvisioner()
	reg := layers.NewRegistry()
	dead := "quay.io/example/dead-operator@sha256:" + deadDigest

	lookedUp := make(chan struct{}, 4)
	cancelled := make(chan struct{})
	var cancelOnce sync.Once
	var lookups atomic.Int32
	slow := &probeLayer{recordingLayer: recordingLayer{name: "slow"}}
	slow.pinnedFunc = func(ctx context.Context, _ layers.Env) ([]layers.PinnedImage, error) {
		lookups.Add(1)
		lookedUp <- struct{}{}
		// The stalled release fetch: it returns only when the
		// preflight's cancellation reaches it.
		<-ctx.Done()
		cancelOnce.Do(func() { close(cancelled) })
		return nil, ctx.Err()
	}
	if err := reg.Register(slow); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(&probeLayer{recordingLayer: recordingLayer{name: "dead"}, images: []layers.PinnedImage{{Ref: dead}}}); err != nil {
		t.Fatal(err)
	}
	client := newTestClient(t, cfg, reg, prov)
	client.resolveDigest = func(_ context.Context, ref string) (digestcheck.Resolution, string, error) {
		if ref == dead {
			return digestcheck.Missing, "seeded", nil
		}
		return digestcheck.Resolvable, "", nil
	}

	errCh := make(chan error, 1)
	go func() {
		_, err := client.Create(context.Background())
		errCh <- err
	}()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("the create with a dead pin behind a stalled release lookup succeeded")
		}
		for _, want := range []string{"layer dead", dead, "manifest is unknown"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the refusal does not name %q: %s", want, err)
			}
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the refusal waited behind the stalled release lookup: the lookup is on the serial path to other verdicts")
	}
	if created := prov.createdNames(); len(created) != 0 {
		t.Errorf("the refused create provisioned %v", created)
	}
	select {
	case <-lookedUp:
	case <-time.After(10 * time.Second):
		t.Fatal("the release lookup never ran: a regression starved the collector")
	}
	if got := lookups.Load(); got != 1 {
		t.Errorf("the release lookup ran %d times over two different compositions, want once per create", got)
	}
	select {
	case <-cancelled:
	case <-time.After(10 * time.Second):
		t.Fatal("the stalled release lookup was never cancelled: it outlives the create that gave up on it")
	}
}

// captureHandler records every log entry's message, so a test can
// wait for a specific advisory warning to have been processed.
type captureHandler struct {
	entries chan string
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	select {
	case h.entries <- r.Message:
	default:
	}
	return nil
}

func (h *captureHandler) WithAttrs(attrs []slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(name string) slog.Handler       { return h }

// waitForEntry scans the captured log entries until one contains
// want, proving the logging side ran.
func waitForEntry(t *testing.T, entries chan string, want string) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case msg := <-entries:
			if strings.Contains(msg, want) {
				return
			}
		case <-deadline:
			t.Fatalf("the log entry containing %q never arrived", want)
		}
	}
}

// One canonical reference used both as a host build input and as a
// deployed image resolves once, and the deployed use governs its
// verdict for both refusable answers regardless of which use the
// preflight sees first: the advisory a host-pulled use earned — an
// anonymous denial or a missing digest — becomes the refusal the
// deployed use earns the moment that use arrives, and a deployed use
// seen first never softens to the advisory a later host-pulled use
// would carry.
func TestCreateGovernsASharedReferenceByItsDeployedUse(t *testing.T) {
	for name, resolution := range map[string]digestcheck.Resolution{
		"an anonymous denial": digestcheck.Unpullable,
		"a missing digest":    digestcheck.Missing,
	} {
		t.Run(name, func(t *testing.T) {
			shared := "quay.io/example/shared@sha256:" + strings.Repeat("7", 64)

			// run drives one create over two layers that both pin
			// shared: one host-pulls it (a build's FROM base), one
			// deploys it. hostFirst releases the host-pulled use
			// immediately and holds the deployed use until the
			// advisory warning was logged — so the deployed use is
			// provably the second one the preflight sees; otherwise
			// the deployed use arrives first and the host-pulled one
			// never arrives at all before the refusal. Returns the
			// create's error and the references the resolver was
			// asked about.
			run := func(t *testing.T, hostFirst bool) ([]string, error) {
				t.Helper()
				cfg := testConfig(t, 1, "full")
				prov := newFakeProvisioner()
				reg := layers.NewRegistry()
				logs := &captureHandler{entries: make(chan string, 64)}
				client, err := New(Options{Config: cfg, Registry: reg, Provisioner: prov, Log: slog.New(logs)})
				if err != nil {
					t.Fatal(err)
				}
				resolver := &digestResolverFake{resolutions: map[string]digestcheck.Resolution{shared: resolution}}
				client.resolveDigest = resolver.resolve

				hostGate, deployedGate := alwaysClosed(), alwaysClosed()
				held := make(chan struct{})
				if hostFirst {
					deployedGate = held
				} else {
					hostGate = held
				}
				hostUse := &probeLayer{recordingLayer: recordingLayer{name: "hostbuild"}}
				hostUse.pinnedFunc = func(ctx context.Context, _ layers.Env) ([]layers.PinnedImage, error) {
					select {
					case <-hostGate:
						return []layers.PinnedImage{{Ref: shared, HostPulled: true}}, nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				deployedUse := &probeLayer{recordingLayer: recordingLayer{name: "deploys"}}
				deployedUse.pinnedFunc = func(ctx context.Context, _ layers.Env) ([]layers.PinnedImage, error) {
					select {
					case <-deployedGate:
						return []layers.PinnedImage{{Ref: shared}}, nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				if err := reg.Register(hostUse); err != nil {
					t.Fatal(err)
				}
				if err := reg.Register(deployedUse); err != nil {
					t.Fatal(err)
				}

				errCh := make(chan error, 1)
				go func() {
					_, err := client.Create(context.Background())
					errCh <- err
				}()
				if hostFirst {
					// The host-pulled use arrives, its advisory is
					// warned — and only then does the deployed use
					// arrive, after the warning was already logged.
					waitForEntry(t, logs.entries, advisoryPrefix(resolution))
					close(held)
				}
				select {
				case err := <-errCh:
					return resolver.resolved(), err
				case <-time.After(10 * time.Second):
					t.Fatal("the create never returned from the shared-reference probe")
					return nil, nil
				}
			}

			refusalWhy := refusalWhy(resolution)
			t.Run("the host-pulled use is warned first", func(t *testing.T) {
				resolved, err := run(t, true)
				if err == nil {
					t.Fatal("the create whose shared reference is deployed succeeded despite the deployed refusal")
				}
				for _, want := range append([]string{"layer deploys", shared}, refusalWhy) {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("the refusal does not name %q: %s", want, err)
					}
				}
				if !slices.Equal(resolved, []string{shared}) {
					t.Errorf("the probe resolved %v, want the shared reference exactly once", resolved)
				}
			})
			t.Run("the deployed use is seen first", func(t *testing.T) {
				resolved, err := run(t, false)
				if err == nil {
					t.Fatal("the create whose shared reference is deployed succeeded despite the deployed refusal")
				}
				if !strings.Contains(err.Error(), "layer deploys") {
					t.Errorf("the refusal does not name the deployed layer: %s", err)
				}
				if !slices.Equal(resolved, []string{shared}) {
					t.Errorf("the probe resolved %v, want the shared reference exactly once", resolved)
				}
			})
		})
	}
}

// The merge that upgrades a host-pulled target to its deployed use
// re-runs the verdict — and over a custom node image that verdict
// stays advisory. An advisory merge must not end the preflight: the
// loop keeps waiting for the collectors still out, so their errors
// still refuse the create instead of provisioning behind a preflight
// that quietly stopped listening.
func TestCreateWaitsForRemainingCollectorsAfterAnAdvisoryMerge(t *testing.T) {
	for name, resolution := range map[string]digestcheck.Resolution{
		"an anonymous denial": digestcheck.Unpullable,
		"a missing digest":    digestcheck.Missing,
	} {
		t.Run(name, func(t *testing.T) {
			shared := "quay.io/example/shared@sha256:" + strings.Repeat("7", 64)

			cfg := testConfig(t, 1, "full")
			cfg.KindNodeImage = "kindest/node:custom-preload"
			prov := newFakeProvisioner()
			reg := layers.NewRegistry()
			logs := &captureHandler{entries: make(chan string, 64)}
			client, err := New(Options{Config: cfg, Registry: reg, Provisioner: prov, Log: slog.New(logs)})
			if err != nil {
				t.Fatal(err)
			}
			resolver := &digestResolverFake{resolutions: map[string]digestcheck.Resolution{shared: resolution}}
			client.resolveDigest = resolver.resolve
			// The held collectors only ever release after the
			// advisories they follow were logged, so the preflight
			// provably sees the host verdict, then the deployed use,
			// while the independent collector is still out.
			deployedGate, independentGate := make(chan struct{}), make(chan struct{})
			hostUse := &probeLayer{recordingLayer: recordingLayer{name: "hostbuild"}}
			hostUse.pinnedFunc = func(ctx context.Context, _ layers.Env) ([]layers.PinnedImage, error) {
				return []layers.PinnedImage{{Ref: shared, HostPulled: true}}, nil
			}
			deployedUse := &probeLayer{recordingLayer: recordingLayer{name: "deploys"}}
			deployedUse.pinnedFunc = func(ctx context.Context, _ layers.Env) ([]layers.PinnedImage, error) {
				select {
				case <-deployedGate:
					return []layers.PinnedImage{{Ref: shared}}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			independent := &probeLayer{recordingLayer: recordingLayer{name: "independent"}}
			independent.pinnedFunc = func(ctx context.Context, _ layers.Env) ([]layers.PinnedImage, error) {
				select {
				case <-independentGate:
					return nil, errors.New("the last collector failed")
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			for _, l := range []layers.Layer{hostUse, deployedUse, independent} {
				if err := reg.Register(l); err != nil {
					t.Fatal(err)
				}
			}

			// The create runs under a cancellable context so a
			// failing assertion releases the gated collectors
			// (they honor ctx.Done) instead of leaking them.
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			errCh := make(chan error, 1)
			go func() {
				_, err := client.Create(ctx)
				errCh <- err
			}()
			// The host-pulled use arrives first and earns its advisory.
			waitForEntry(t, logs.entries, advisoryPrefix(resolution))
			// Then the deployed use arrives; over a custom node image
			// its re-run verdict stays advisory.
			close(deployedGate)
			waitForEntry(t, logs.entries, "custom kind node image may already carry the exact digest")
			// Only now may the last collector report, and its error
			// still refuses the create.
			close(independentGate)
			select {
			case err := <-errCh:
				if err == nil {
					t.Fatal("the create succeeded although a collector the advisory merge skipped still failed")
				}
				for _, want := range []string{"layer independent", "the last collector failed"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("the create failed on the wrong error, missing %q: %s", want, err)
					}
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the create never returned: the preflight is still waiting, or ended early and the create is stuck past it")
			}
			if created := prov.createdNames(); len(created) != 0 {
				t.Errorf("the create provisioned %v before the last collector reported", created)
			}
		})
	}
}

// advisoryPrefix is the log line the host-pulled advisory for one
// resolution produces, so the shared-reference test can wait for the
// warning before releasing the deployed use.
func advisoryPrefix(resolution digestcheck.Resolution) string {
	if resolution == digestcheck.Missing {
		return "no longer resolves at its registry"
	}
	return "not anonymously pullable"
}

// refusalWhy is the refusal fragment a deployed use of one resolution
// earns.
func refusalWhy(resolution digestcheck.Resolution) string {
	if resolution == digestcheck.Missing {
		return "manifest is unknown"
	}
	return "not anonymously pullable"
}

// alwaysClosed returns a channel that reads without blocking, for a
// fake call that must not gate.
func alwaysClosed() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}

// seedReuseRecord plants the record a finished create leaves behind,
// bound to the live fake instance, so a re-run over the same request
// takes the reuse path.
func seedReuseRecord(t *testing.T, client *Client, name string, layers []string) {
	t.Helper()
	createdAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	if err := client.store.WriteRecord(state.Record{
		Name:                    name,
		Context:                 "kind-" + name,
		Profile:                 "full",
		KindNodeImage:           config.DefaultKindNodeImage,
		Status:                  state.StatusComplete,
		CreatedAt:               createdAt,
		InstanceID:              testInstanceID,
		ControlPlaneContainerID: fakeControlPlaneID(name),
		Layers:                  layers,
	}); err != nil {
		t.Fatal(err)
	}
}

// The preflight holds a verdict only on plans that provision a fresh
// cluster: a fresh cluster's nodes must pull every planned pin
// anonymously, so a dead pin refuses the create before anything is
// provisioned, while a matching existing cluster's layers re-apply
// over images its nodes may already hold — a registry refusal alone
// is not proof a reconcile cannot converge, so the reuse run probes
// nothing and the ownership checks (the reuse compatibility the
// record and live instance must pass) still run unchanged.
func TestCreateProbesOnlyPlansThatProvisionAFreshCluster(t *testing.T) {
	dead := "quay.io/example/dead-operator@sha256:" + deadDigest
	newReg := func(t *testing.T) *layers.Registry {
		reg := layers.NewRegistry()
		if err := reg.Register(&probeLayer{recordingLayer: recordingLayer{name: "one"}, images: []layers.PinnedImage{{Ref: dead}}}); err != nil {
			t.Fatal(err)
		}
		return reg
	}

	t.Run("a matching existing cluster reconciles without the probe", func(t *testing.T) {
		cfg := testConfig(t, 1, "full")
		prov := newFakeProvisioner("p-1")
		client := newTestClient(t, cfg, newReg(t), prov)
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		seedReuseRecord(t, client, "p-1", []string{"one"})
		resolver := &digestResolverFake{resolutions: map[string]digestcheck.Resolution{dead: digestcheck.Missing}}
		client.resolveDigest = resolver.resolve

		records, err := client.Create(context.Background())
		if err != nil {
			t.Fatalf("a matching existing cluster's reconcile was refused over a registry verdict alone: %v", err)
		}
		if got := resolver.resolved(); len(got) != 0 {
			t.Errorf("the reuse run probed %v, want no probe at all", got)
		}
		if len(prov.created) != 0 {
			t.Errorf("the reuse run provisioned %v", prov.created)
		}
		if len(records) != 1 || records[0].Name != "p-1" || records[0].Status != state.StatusComplete {
			t.Errorf("records = %+v, want the reconciled cluster", records)
		}
	})

	t.Run("the same verdict refuses a fresh request", func(t *testing.T) {
		cfg := testConfig(t, 1, "full")
		prov := newFakeProvisioner()
		client := newTestClient(t, cfg, newReg(t), prov)
		client.resolveDigest = (&digestResolverFake{resolutions: map[string]digestcheck.Resolution{dead: digestcheck.Missing}}).resolve

		_, err := client.Create(context.Background())
		if err == nil {
			t.Fatal("the fresh create with a dead pin succeeded")
		}
		for _, want := range []string{"layer one", dead, "manifest is unknown"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the refusal does not name %q: %s", want, err)
			}
		}
		if created := prov.createdNames(); len(created) != 0 {
			t.Errorf("the refused create provisioned %v", created)
		}
	})

	t.Run("a fresh sibling keeps the refusal for the whole run", func(t *testing.T) {
		cfg := testConfig(t, 2, "full")
		prov := newFakeProvisioner("p-1") // p-1 exists; p-2 is fresh
		client := newTestClient(t, cfg, newReg(t), prov)
		resolver := &digestResolverFake{resolutions: map[string]digestcheck.Resolution{dead: digestcheck.Missing}}
		client.resolveDigest = resolver.resolve

		_, err := client.Create(context.Background())
		if err == nil {
			t.Fatal("the run with a fresh cluster and a dead pin succeeded")
		}
		if !strings.Contains(err.Error(), dead) {
			t.Errorf("the refusal does not name the dead pin: %s", err)
		}
		if got := resolver.resolved(); !slices.Equal(got, []string{dead}) {
			t.Errorf("the probe resolved %v, want the fresh plan's pin alone", got)
		}
		if created := prov.createdNames(); len(created) != 0 {
			t.Errorf("the refused create provisioned %v", created)
		}
	})
}

// A provider that cannot list its clusters refuses the create with
// the listing error instead of guessing freshness: probing an unknown
// cluster as fresh would refuse a healthy reconcile over pins it may
// never pull, and skipping the probe would wave a dead pin through.
// The error is the listing failure itself — not a probe verdict.
func TestCreateRefusesWhenThePreflightCannotClassifyPlans(t *testing.T) {
	dead := "quay.io/example/dead-operator@sha256:" + deadDigest
	reg := layers.NewRegistry()
	if err := reg.Register(&probeLayer{recordingLayer: recordingLayer{name: "one"}, images: []layers.PinnedImage{{Ref: dead}}}); err != nil {
		t.Fatal(err)
	}

	// The cluster exists — the healthy-reconcile shape the guess would
	// refuse — and a dead pin sits in the probe set, so a fail-closed
	// "probe everything as fresh" would surface the dead-pin refusal
	// instead of the listing error.
	cfg := testConfig(t, 1, "full")
	prov := newFakeProvisioner("p-1")
	client := newTestClient(t, cfg, reg, &listErrProvisioner{fakeProvisioner: prov, err: errors.New("docker daemon stalled")})
	resolver := &digestResolverFake{resolutions: map[string]digestcheck.Resolution{dead: digestcheck.Missing}}
	client.resolveDigest = resolver.resolve

	_, err := client.Create(context.Background())
	if err == nil {
		t.Fatal("the create whose freshness could not be classified succeeded")
	}
	for _, want := range []string{"could not list the provisioner's clusters", "docker daemon stalled"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q: %s", want, err)
		}
	}
	if strings.Contains(err.Error(), dead) {
		t.Errorf("the refusal surfaced a probe verdict instead of the listing failure (it names the dead pin): %s", err)
	}
	if got := resolver.resolved(); len(got) != 0 {
		t.Errorf("the unclassifiable run probed %v, want nothing", got)
	}
	if created := prov.createdNames(); len(created) != 0 {
		t.Errorf("the refused create provisioned %v", created)
	}
}

// listErrProvisioner is a fakeProvisioner whose List fails: the
// preflight's freshness classification has no answer to read.
type listErrProvisioner struct {
	*fakeProvisioner
	err error
}

func (p *listErrProvisioner) List(context.Context) ([]string, error) { return nil, p.err }

// Cancellation during the network preflight is honored before the
// state writes: the create returns the caller's error and leaves the
// persisted cluster expectation — the one a later verify reads —
// untouched, despite provisioning nothing.
func TestCreateHonorsCancellationDuringTheProbe(t *testing.T) {
	cfg := testConfig(t, 1, "full")
	prov := newFakeProvisioner()
	reg := layers.NewRegistry()
	pinned := "quay.io/example/live-operator@sha256:" + deadDigest
	if err := reg.Register(&probeLayer{recordingLayer: recordingLayer{name: "one"}, images: []layers.PinnedImage{{Ref: pinned}}}); err != nil {
		t.Fatal(err)
	}
	client := newTestClient(t, cfg, reg, prov)
	if err := client.store.SetExpectedClusters(3); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	client.resolveDigest = func(context.Context, string) (digestcheck.Resolution, string, error) {
		cancel()
		return digestcheck.Unknown, "cancelled mid-probe", nil
	}

	_, err := client.Create(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Create = %v, want the caller's cancellation", err)
	}
	if count, found, rerr := client.store.ExpectedClusters(); rerr != nil || !found || count != 3 {
		t.Errorf("the cancelled run rewrote the expectation: (%d, %v, %v), want (3, true, nil)", count, found, rerr)
	}
	if created := prov.createdNames(); len(created) != 0 {
		t.Errorf("the cancelled create provisioned %v", created)
	}
}

// A layer whose PinnedImages fails, or returns a malformed
// reference, fails the create before anything is provisioned — the
// same refusal discipline plan-time validation holds.
func TestCreateRefusesABrokenProbeSet(t *testing.T) {
	cases := []struct {
		name  string
		layer layers.Layer
		want  string
	}{
		{
			name:  "a decode failure",
			layer: &probeLayer{recordingLayer: recordingLayer{name: "one"}, imagesErr: errors.New("boom")},
			want:  "resolving its pinned images",
		},
		{
			name:  "a reference without a digest",
			layer: &probeLayer{recordingLayer: recordingLayer{name: "one"}, images: []layers.PinnedImage{{Ref: "quay.io/example/floating:tag"}}},
			want:  "carries no @sha256 digest",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(t, 1, "full")
			prov := newFakeProvisioner()
			reg := layers.NewRegistry()
			if err := reg.Register(tc.layer); err != nil {
				t.Fatal(err)
			}
			client := newTestClient(t, cfg, reg, prov)
			client.resolveDigest = (&digestResolverFake{}).resolve

			_, err := client.Create(context.Background())
			if err == nil {
				t.Fatal("the create with a broken probe set succeeded")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the refusal does not carry %q: %s", tc.want, err)
			}
			if created := prov.createdNames(); len(created) != 0 {
				t.Errorf("the refused create provisioned %v", created)
			}
		})
	}
}
