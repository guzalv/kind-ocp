package kindocp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
	"k8s.io/client-go/kubernetes"

	"github.com/stackrox/kind-ocp/internal/builtin"
	"github.com/stackrox/kind-ocp/internal/digestcheck"
	"github.com/stackrox/kind-ocp/internal/layers/machineconfig"
	"github.com/stackrox/kind-ocp/internal/layers/monitoring/monitoringpins"
	"github.com/stackrox/kind-ocp/internal/layers/olm"
	"github.com/stackrox/kind-ocp/internal/layers/serviceca"
	"github.com/stackrox/kind-ocp/layers"
)

// The create-time digest preflight: what it probes, when it refuses,
// and what it must never do (provision anything before the verdict,
// fail a create whose pins it could not classify).

// probeLayer is a fake layer carrying digest-pinned registry images
// for the preflight; images, when set, is what RegistryImages
// returns, hostImages what HostPulledImages returns.
type probeLayer struct {
	recordingLayer
	images     []string
	hostImages []string
	imagesErr  error
}

func (l *probeLayer) RegistryImages(layers.Env) ([]string, error) {
	return l.images, l.imagesErr
}

func (l *probeLayer) HostPulledImages(layers.Env) ([]string, error) {
	return l.hostImages, l.imagesErr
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
	if err := reg.Register(&probeLayer{recordingLayer: recordingLayer{name: "one"}, images: []string{dead}}); err != nil {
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
	if err := reg.Register(&probeLayer{recordingLayer: recordingLayer{name: "one"}, images: []string{gated}}); err != nil {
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

// The build and in-node pull policies differ on an anonymous denial.
// The host's docker build pulls build inputs with its own credential
// store, so a registry that gates anonymous reads does not refuse the
// create — the build may still authenticate; kind nodes pull deployed
// pins anonymously (previous test), so the same denial fails every
// rollout and refuses. A confirmed missing digest refuses either way:
// the pull cannot succeed with credentials or without them.
func TestCreateTreatsAnAnonymousDenialAsAdvisoryOnlyForHostPulledInputs(t *testing.T) {
	cfg := testConfig(t, 1, "full")
	prov := newFakeProvisioner()
	reg := layers.NewRegistry()
	gated := "ghcr.io/example/private-builder@sha256:" + deadDigest
	if err := reg.Register(&probeLayer{recordingLayer: recordingLayer{name: "one"}, hostImages: []string{gated}}); err != nil {
		t.Fatal(err)
	}
	client := newTestClient(t, cfg, reg, prov)
	client.resolveDigest = (&digestResolverFake{resolutions: map[string]digestcheck.Resolution{gated: digestcheck.Unpullable}}).resolve
	client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }

	records, err := client.Create(context.Background())
	if err != nil {
		t.Fatalf("an anonymously gated host build input failed the create: %v", err)
	}
	if len(records) != 1 || records[0].Name != "p-1" {
		t.Fatalf("records = %+v, want the one created cluster", records)
	}
	if created := prov.createdNames(); !slices.Equal(created, []string{"p-1"}) {
		t.Errorf("created = %v, want [p-1]", created)
	}

	// The same digest, missing: actionable either way.
	missing := &probeLayer{recordingLayer: recordingLayer{name: "one"}, hostImages: []string{gated}}
	reg2 := layers.NewRegistry()
	if err := reg2.Register(missing); err != nil {
		t.Fatal(err)
	}
	prov2 := newFakeProvisioner()
	client2 := newTestClient(t, cfg, reg2, prov2)
	client2.resolveDigest = (&digestResolverFake{resolutions: map[string]digestcheck.Resolution{gated: digestcheck.Missing}}).resolve
	_, err = client2.Create(context.Background())
	if err == nil {
		t.Fatal("the create with a missing host build input succeeded")
	}
	for _, want := range []string{"layer one", gated, "manifest is unknown"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q: %s", want, err)
		}
	}
	if created := prov2.createdNames(); len(created) != 0 {
		t.Errorf("the refused create provisioned %v", created)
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
	if err := reg.Register(&probeLayer{recordingLayer: recordingLayer{name: "one"}, images: []string{stalled, dead}}); err != nil {
		t.Fatal(err)
	}
	client := newTestClient(t, cfg, reg, prov)
	started := make(chan struct{})
	release := make(chan struct{})
	client.resolveDigest = func(_ context.Context, ref string) (digestcheck.Resolution, string, error) {
		if ref == stalled {
			// The stalled probe announces itself, then holds: the
			// refusal must not wait for it, and nothing may cancel
			// its attempt.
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
	close(release)
}

// Unknown is not a refusal: an outage never fails a create whose pins
// resolve — the create proceeds and the layer rollout reports the
// truth if a pin really is dead.
func TestCreateProceedsWhenTheProbeCannotClassify(t *testing.T) {
	cfg := testConfig(t, 1, "full")
	prov := newFakeProvisioner()
	reg := layers.NewRegistry()
	opaque := "quay.io/example/unreachable@sha256:" + deadDigest
	if err := reg.Register(&probeLayer{recordingLayer: recordingLayer{name: "one"}, images: []string{opaque}}); err != nil {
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
// the override the run would deploy.
func TestCreateProbesTheResolvedSettings(t *testing.T) {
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

// settingsEchoLayer decodes an images.operator setting the way the
// real operator layers do, so the probe test proves the Env carries
// the resolved settings.
type settingsEchoLayer struct {
	recordingLayer
}

func (l *settingsEchoLayer) RegistryImages(env layers.Env) ([]string, error) {
	var s struct {
		Images struct {
			Operator string `yaml:"operator"`
		} `yaml:"images"`
	}
	s.Images.Operator = "quay.io/example/compiled-pin@sha256:" + strings.Repeat("a", 64)
	if err := env.DecodeSettings(l.name, &s); err != nil {
		return nil, err
	}
	return []string{s.Images.Operator}, nil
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
	if err := reg.Register(&probeLayer{recordingLayer: recordingLayer{name: "one"}, images: []string{shared}}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(&probeLayer{recordingLayer: recordingLayer{name: "two"}, images: []string{sharedBare, other}}); err != nil {
		t.Fatal(err)
	}
	client := newTestClient(t, cfg, reg, prov)
	resolver := &digestResolverFake{}
	client.resolveDigest = resolver.resolve
	client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }

	if _, err := client.Create(context.Background()); err != nil {
		t.Fatalf("Create: %v", err)
	}
	got := resolver.resolved()
	slices.Sort(got)
	want := []string{other, shared}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("the probe resolved %v over two clusters, want the canonically deduplicated %v (the bare alias is one probe with the fully-qualified form)", got, want)
	}

	// A minimal composition selects no layers, so nothing is probed.
	cfgMinimal := testConfig(t, 1, "minimal")
	clientMinimal := newTestClient(t, cfgMinimal, reg, newFakeProvisioner())
	resolverMinimal := &digestResolverFake{}
	clientMinimal.resolveDigest = resolverMinimal.resolve
	clientMinimal.clientset = client.clientset
	if _, err := clientMinimal.Create(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := resolverMinimal.resolved(); len(got) != 0 {
		t.Errorf("the minimal composition probed %v", got)
	}
}

// The built-in layers' full-profile probe set: the union of every
// RegistryImages and HostPulledImages the eight built-ins return,
// pinned as the preflight's collection boundary — the deployed pins
// and the three builders (host-pulled: the builders feed a host
// docker build, whose anonymous denial is advisory), plus the OLM
// operator image the release's Deployments run, never the kind node
// image (kind fails fast on it), never the monitoring bundle (create
// never pulls it), and never the OLM configmap-registry image (no
// built-in target creates a ConfigMap-based CatalogSource).
func TestCreateFullProfileProbesTheBuiltinsPins(t *testing.T) {
	cfg := testConfig(t, 1, "full")
	client := newTestClient(t, cfg, builtin.NewRegistry(), newFakeProvisioner())
	plans, err := client.planClusters()
	if err != nil {
		t.Fatal(err)
	}
	targets, err := client.collectProbeTargets(plans)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(targets))
	var hostPulled []string
	for _, tgt := range targets {
		got = append(got, tgt.ref)
		if tgt.hostPulled {
			hostPulled = append(hostPulled, tgt.ref)
		}
	}
	slices.Sort(got)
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
	if !slices.Equal(got, want) {
		t.Fatalf("the full-profile probe set = %v\nwant %v", got, want)
	}
	if len(got) != 9 {
		t.Errorf("the full-profile probe set carries %d unique refs; update this pin list and the design record when the boundary changes", len(got))
	}
	// The three builders share one digest today, so exactly one
	// host-pulled target exists: the docker build's golang base. Every
	// deployed pin must carry the stricter anonymous verdict.
	if !slices.Equal(hostPulled, []string{monitoringpins.BuilderImage}) {
		t.Errorf("the host-pulled targets = %v, want the builder pin alone", hostPulled)
	}
}

// Cancellation during the network preflight is honored before the
// state writes: the create returns the caller's error and leaves the
// persisted cluster expectation — the one a later verify reads —
// untouched, despite provisioning nothing.
func TestCreateHonorsCancellationDuringTheProbe(t *testing.T) {
	cfg := testConfig(t, 1, "full")
	prov := newFakeProvisioner()
	reg := layers.NewRegistry()
	pinned := "quay.io/example/live-operator@sha256:" + deadDigest
	if err := reg.Register(&probeLayer{recordingLayer: recordingLayer{name: "one"}, images: []string{pinned}}); err != nil {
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

// A layer whose RegistryImages fails, or returns a malformed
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
			layer: &probeLayer{recordingLayer: recordingLayer{name: "one"}, images: []string{"quay.io/example/floating:tag"}},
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
