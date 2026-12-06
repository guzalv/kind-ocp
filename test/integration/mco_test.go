//go:build integration

package integration

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/guzalv/kind-ocp/config"
	"github.com/guzalv/kind-ocp/internal/verify/mco"
)

// TestMCOCVOLessProof is the machine-config-operator fitness proof,
// the MCO roadmap item's increment 1: one full-profile cluster is
// created, and on it the proof installs the pinned origin
// machine-config-operator without the CVO — everything the operator
// needs beyond its own manifests pre-created — and drives the pool
// contract to live evidence: the machineconfiguration CRDs served,
// the master and worker MachineConfigPools managed by the real
// machine-config-controller (rendered MachineConfigs referenced from
// the pools), a custom pool appearing and disappearing with its
// lifecycle, and the operator recreating a deleted built-in pool. The
// daemon's degradation on kind's Ubuntu-container nodes is recorded
// as the substrate limit it is; the Sensor contract this layer serves
// reads only the pool objects. The proof mutates the cluster it runs
// on; the cluster is this test's own, deleted in cleanup, which is
// the disposal path.
//
// The proof is slow by construction: the operator's first sync spends
// ten minutes waiting for the machine-config-daemon rollout that
// never completes on this substrate, the controller Deployment
// arrives on the operator's second sync, and the pool-recreation
// proof can wait out another required-pools poll. The budgets the
// proof carries account for the operator's own blocking, so the
// suite timeout below carries the same headroom.
func TestMCOCVOLessProof(t *testing.T) {
	requireDocker(t)
	ctx := context.Background()
	prefix := randomPrefix(t)

	client, cfg := testClientAt(t, prefix, filepath.Join(t.TempDir(), "state"), func(cfg *config.Config) {
		cfg.Count = 1
		cfg.Profile = config.DefaultProfile
	}, nil)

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

	kubeconfig, err := client.Kubeconfig(ctx, records[0].Name)
	if err != nil {
		t.Fatalf("kubeconfig for %s: %v", records[0].Name, err)
	}
	log := testLogger().With("cluster", records[0].Name, "check", "machine-config-cvo-less")
	if err := mco.Prove(ctx, mco.Options{
		KubeconfigPath: kubeconfig,
		Log:            log,
	}); err != nil {
		t.Fatalf("cluster %s: %v", records[0].Name, err)
	}
	t.Logf("cluster %s: the machine-config-operator proved fit CVO-less (the MachineConfigPool contract is live)", records[0].Name)
}
