package kindocp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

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
// returns.
type probeLayer struct {
	recordingLayer
	images    []string
	imagesErr error
}

func (l *probeLayer) RegistryImages(layers.Env) ([]string, error) {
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
// RegistryImages the eight built-ins return, pinned as the preflight's
// boundary — the deployed pins and the three builders, plus the OLM
// operator image the release's Deployments run, never the kind node
// image (kind fails fast on it), never the monitoring bundle (create
// never pulls it), and never the OLM configmap-registry image (no
// built-in target creates a ConfigMap-based CatalogSource).
func TestCreateFullProfileProbesTheBuiltinsPins(t *testing.T) {
	cfg := testConfig(t, 1, "full")
	client := newTestClient(t, cfg, builtin.NewRegistry(), newFakeProvisioner())
	// One seeded dead pin refuses the run right after the probe, so
	// the test observes the probe set without provisioning anything.
	// The three builder pins (scc-admission, route-shim, monitoring)
	// carry the same digest today and the probe deduplicates on the
	// canonical reference, so the union holds 9 unique refs from 11
	// pins — the count grows on its own the day the builders diverge.
	resolver := &digestResolverFake{resolutions: map[string]digestcheck.Resolution{
		monitoringpins.BuilderImage: digestcheck.Missing,
	}}
	client.resolveDigest = resolver.resolve

	_, err := client.Create(context.Background())
	if err == nil {
		t.Fatal("the seeded dead pin did not refuse the create")
	}
	got := resolver.resolved()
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
