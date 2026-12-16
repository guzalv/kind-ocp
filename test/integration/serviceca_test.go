//go:build integration

package integration

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stackrox/kind-ocp/config"
	"github.com/stackrox/kind-ocp/internal/builtin"
	"github.com/stackrox/kind-ocp/internal/layers/serviceca"
	"github.com/stackrox/kind-ocp/kindocp"
)

// TestServiceCALayer is the service-serving-cert roadmap item's
// increment 2: the service-ca layer on a default full-profile cluster,
// wiring the real origin service-ca-operator CVO-less (everything
// beyond its own manifests applied by the layer, no
// cluster-version-operator). Its Verify check proves the annotation
// contract live: an annotated Service's minted secret chaining to the
// published CA, and an annotated ConfigMap's injected bundle anchoring
// it, both cryptographically, from a fixture namespace removed before
// returning.
//
// No layer settings are set — the cluster is created exactly as a
// consumer's `create --profile full` would be: scc-admission's default
// watched namespaces cover the operand namespace (whose pods need a
// UID injected at admission), so the profile converges without
// consumer configuration. The prefix is random per run; a collision
// fails the create loudly instead of being deleted around.
func TestServiceCALayer(t *testing.T) {
	requireDocker(t)
	requireCleanDaemon(t)
	ctx := context.Background()
	prefix := randomPrefix(t)

	reg := builtin.NewRegistry()
	client, cfg := testClientAt(t, prefix, filepath.Join(t.TempDir(), "state"), func(cfg *config.Config) {
		cfg.Count = 1
		cfg.Profile = config.DefaultProfile
	}, reg)

	// Cleanup before the create, not after it succeeds: a create that
	// fails mid-run must not leave the next suite an orphan.
	t.Cleanup(func() { _, _ = client.Delete(ctx, kindocp.DeleteOptions{Recover: true}) })

	records, err := client.Create(ctx)
	if err != nil {
		t.Fatalf("create (profile %s): %v", cfg.Profile, err)
	}
	if len(records) != 1 {
		t.Fatalf("records = %d, want 1", len(records))
	}

	// Every check passes and every registered layer's check ran —
	// presence, not just absence of failures. layer:service-ca is the
	// increment's own proof, run by the same code `verify` runs.
	results, err := client.Verify(ctx, []string{records[0].Name})
	if err != nil {
		t.Fatalf("verify (profile %s): %v", cfg.Profile, err)
	}
	requireAllPassAndLayerChecks(t, results, reg.Names(), "after the service-ca layer")

	// The increment's record, read directly: the operator's own verdict
	// on its CVO-less run — Available=True and Degraded=False, both
	// explicit.
	kubeconfig, err := client.Kubeconfig(ctx, records[0].Name)
	if err != nil {
		t.Fatalf("kubeconfig for %s: %v", records[0].Name, err)
	}
	conditions, err := serviceca.ReadClusterOperatorConditions(ctx, kubeconfig)
	if err != nil {
		t.Fatalf("reading the ClusterOperator %s: %v", serviceca.ClusterOperatorName, err)
	}
	if why := serviceca.ClusterOperatorHealth(conditions); why != "" {
		t.Errorf("cluster %s: the ClusterOperator %s: %s", records[0].Name, serviceca.ClusterOperatorName, why)
	}
	t.Logf("cluster %s: the service-ca-operator runs CVO-less and the annotation contract is live (conditions: %v)",
		records[0].Name, conditions)
}
