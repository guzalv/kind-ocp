//go:build integration

package integration

import (
	"context"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/guzalv/kind-ocp/config"
	"github.com/guzalv/kind-ocp/internal/builtin"
	"github.com/guzalv/kind-ocp/internal/layers/sccadmission"
	"github.com/guzalv/kind-ocp/internal/verify/serviceca"
	"github.com/guzalv/kind-ocp/kindocp"
)

// TestServiceCACVOLessProof is the service-ca fitness proof, the
// service-serving-cert roadmap item's increment 1: one full-profile
// cluster is created, and on it the proof installs the pinned origin
// service-ca-operator without the CVO — everything the operator needs
// beyond its own manifests pre-created — and drives the annotation
// contract to live evidence: an annotated Service yields its named
// secret with a certificate chaining to the published CA, and an
// annotated ConfigMap gets the CA bundle injected. The proof mutates
// the cluster it runs on; the cluster is this test's own, deleted in
// cleanup, which is the disposal path.
//
// The operand Deployment the operator self-applies sets runAsNonRoot
// without a UID — on a real cluster the platform's SCC admission
// injects one — so this test's clusters point the scc-admission
// layer's watchedNamespaces at the operand's namespace, through the
// proof's exported constant, never by relying on the layer's default.
//
// The cluster is verified before the proof runs: the proof installs
// the operator on top of the full profile's own checks, and those
// checks must pass without it.
func TestServiceCACVOLessProof(t *testing.T) {
	requireDocker(t)
	ctx := context.Background()
	prefix := randomPrefix(t)

	var scc struct {
		SCC yaml.Node `yaml:"scc-admission"`
	}
	if err := yaml.Unmarshal([]byte("scc-admission:\n  watchedNamespaces: ["+serviceca.OperandNamespace+"]\n"), &scc); err != nil {
		t.Fatal(err)
	}
	reg := builtin.NewRegistry()
	client, cfg := testClientAt(t, prefix, filepath.Join(t.TempDir(), "state"), func(cfg *config.Config) {
		cfg.Count = 1
		cfg.Profile = config.DefaultProfile
		cfg.Layers = map[string]yaml.Node{sccadmission.Name: scc.SCC}
	}, reg)

	if _, err := client.Delete(ctx); err != nil {
		t.Fatalf("pre-clean delete: %v", err)
	}
	t.Cleanup(func() { _, _ = client.Delete(ctx) })

	records, err := client.Create(ctx)
	if err != nil {
		t.Fatalf("create (profile %s): %v", cfg.Profile, err)
	}
	if len(records) != 1 {
		t.Fatalf("records = %d, want 1", len(records))
	}

	// The proof installs state on the cluster it runs on, so the
	// baseline it builds on is asserted BEFORE it: verify passes
	// every check on the full-profile cluster as created, and every
	// registered layer's check ran — presence, not just the absence
	// of failures, so a verify that silently skipped a layer check
	// fails the test. The proof adds the operator on top of this
	// baseline; it must never be what makes the baseline pass.
	results, err := client.Verify(ctx, []string{records[0].Name})
	if err != nil {
		t.Fatalf("verify (profile %s): %v", cfg.Profile, err)
	}
	ran := map[string]bool{}
	for _, r := range results {
		if r.Status != kindocp.StatusPass && !singleClusterSkipOK(r) {
			t.Errorf("check %s/%s = %s (%s), want PASS before the proof", r.Cluster, r.Check, r.Status, r.Detail)
		}
		ran[r.Check] = true
	}
	for _, layer := range reg.Names() {
		if !ran["layer:"+layer] {
			t.Errorf("verify before the proof ran no layer:%s check (results: %d)", layer, len(results))
		}
	}

	kubeconfig, err := client.Kubeconfig(ctx, records[0].Name)
	if err != nil {
		t.Fatalf("kubeconfig for %s: %v", records[0].Name, err)
	}
	log := testLogger().With("cluster", records[0].Name, "check", "service-ca-cvo-less")
	if err := serviceca.Prove(ctx, serviceca.Options{
		KubeconfigPath: kubeconfig,
		Log:            log,
	}); err != nil {
		t.Fatalf("cluster %s: %v", records[0].Name, err)
	}
	t.Logf("cluster %s: the service-ca-operator proved fit CVO-less (the annotation contract is live)", records[0].Name)
}
