//go:build integration

package integration

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/guzalv/kind-ocp/config"
	"github.com/guzalv/kind-ocp/internal/verify/stackrox"
)

// TestStackRoxSensorRoleDiscovery is the MCO roadmap item's increment
// 3b: the consumer proof. Two clusters through the example — Central
// on 1 in the default shape, Sensor on 2 with one worker node and its
// scc-admission watching the Compliance Operator's namespace — with
// the proof's values overrides pointing both charts' images at one
// pinned public master-build family (the node-role discovery ships on
// stackrox master only; no released chart carries it) and the
// discovery gate on. The proof then proves the contract on the
// substrate the example built: the Sensor pod runs the pinned digest
// with the gate in its environment, the Compliance Operator is
// installed through the compliance proof, a scan configuration
// created through Central's live API makes the Sensor write a
// stackrox-labeled ScanSetting reporting exactly the roles the
// cluster's real MachineConfigPools select, and a probe-owned custom
// pool driven through add, role-key change, and remove on the
// dual-labeled worker node moves those roles with it.
//
// Nothing is weakened to force a pass: no synthetic Node objects, no
// hand-written pool status, no personal-branch builds — the expected
// role set is computed from the live pools the real MCO counted, and
// a pool the MCO did not count fails the step as a STOP.
//
// The run is the slowest in the suite by far: two full-profile
// clusters, the Central and Sensor deployments with cold image pulls,
// the Compliance Operator's own proof (catalog, operator, scanner,
// and content image pulls, then one ocp4-cis scan to results), and
// the lifecycle's bounded waits. The Makefile's integration target
// carries the matching headroom; alone:
//
//	go test -tags integration -count=1 -run TestStackRoxSensorRoleDiscovery -v -timeout 120m ./test/integration/
func TestStackRoxSensorRoleDiscovery(t *testing.T) {
	requireDocker(t)
	ctx := context.Background()
	prefix := randomPrefix(t)
	stateRoot := filepath.Join(t.TempDir(), "state")
	centralCluster := prefix + "-1"
	sensorCluster := prefix + "-2"

	// The proof's values overrides: private files outside the trees
	// the example rewrites (the example refuses a values file inside
	// either), rendered from the proof's pinned master-build family.
	overrideDir := t.TempDir()
	centralValues, err := stackrox.WriteCentralValuesOverride(overrideDir)
	if err != nil {
		t.Fatalf("rendering the Central values override: %v", err)
	}
	sensorValues, err := stackrox.WriteSensorValuesOverride(overrideDir)
	if err != nil {
		t.Fatalf("rendering the Sensor values override: %v", err)
	}

	// The example, built and run exactly as a consumer would: the
	// recipe's own flags, through its public surface only.
	bin := filepath.Join(t.TempDir(), "stackrox-example")
	if out, err := exec.Command("go", "build", "-o", bin, "../../examples/stackrox").CombinedOutput(); err != nil {
		t.Fatalf("building the stackrox example: %v\n%s", err, out)
	}
	args := []string{
		"--prefix", prefix,
		"--count", "2",
		"--state-root", stateRoot,
		"--sensor-workers", "1",
		"--compliance",
		"--central-values", centralValues,
		"--sensor-values", sensorValues,
	}
	run := exec.CommandContext(ctx, bin, args...)
	out, err := run.CombinedOutput()
	t.Logf("the stackrox example's run:\n%s", out)
	if err != nil {
		t.Fatalf("running the stackrox example: %v — the clusters are kept for debugging; kind-ocp delete with --prefix %s --state-root %s cleans up", err, prefix, stateRoot)
	}

	// The façade client for the same prefix: the kubeconfigs the proof
	// reads, and the cleanup that deletes the clusters afterward. The
	// clusters are the example's (it created them); this client only
	// reads and deletes, never re-creates.
	client, _ := testClientAt(t, prefix, stateRoot, func(cfg *config.Config) {
		cfg.Count = 2
		cfg.Profile = config.DefaultProfile
	}, nil)
	t.Cleanup(func() {
		if _, err := client.Delete(ctx); err != nil {
			t.Logf("cleanup delete: %v", err)
		}
	})

	centralKubeconfig, err := client.Kubeconfig(ctx, centralCluster)
	if err != nil {
		t.Fatalf("kubeconfig for %s: %v", centralCluster, err)
	}
	sensorKubeconfig, err := client.Kubeconfig(ctx, sensorCluster)
	if err != nil {
		t.Fatalf("kubeconfig for %s: %v", sensorCluster, err)
	}

	if err := stackrox.Prove(ctx, stackrox.Options{
		CentralKubeconfig: centralKubeconfig,
		SensorKubeconfig:  sensorKubeconfig,
		SensorClusterName: sensorCluster,
		StateRoot:         stateRoot,
		Prefix:            prefix,
		Log:               testLogger().With("check", "stackrox-consumer-proof"),
	}); err != nil {
		t.Fatalf("the stackrox consumer proof: %v", err)
	}
	t.Logf("the Sensor's compliance node-role discovery saw the real pools: the ScanSetting tracked the custom-pool lifecycle (add, role-key change, remove) on %s", sensorCluster)
}
