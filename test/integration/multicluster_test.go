//go:build integration

package integration

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/guzalv/kind-ocp/config"
	"github.com/guzalv/kind-ocp/internal/builtin"
	"github.com/guzalv/kind-ocp/internal/kube"
	kindprov "github.com/guzalv/kind-ocp/internal/provider/kind"
	"github.com/guzalv/kind-ocp/kindocp"
	"github.com/guzalv/kind-ocp/layers"
)

// testLogger is the integration suite's logger: kind's progress and
// the layers' logs on stderr, like the CLI's default.
func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

// defaultProfileClient resolves the configuration with no overrides —
// the same defaults the bare `kind-ocp create` uses (profile full) —
// repointed at an isolated prefix, state root, and count.
func defaultProfileClient(t *testing.T, prefix string, count int) (*diagnosticsClient, *config.Config) {
	t.Helper()
	cfg, err := config.Resolve(config.Flags{}, config.Env{})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Prefix = prefix
	cfg.Count = count
	cfg.StateRoot = filepath.Join(t.TempDir(), "state")
	prov, err := kindprov.New(testLogger())
	if err != nil {
		t.Fatalf("Docker required for integration tests: %v", err)
	}
	client, err := kindocp.New(kindocp.Options{Config: cfg, Provisioner: prov, Log: testLogger()})
	if err != nil {
		t.Fatal(err)
	}
	return &diagnosticsClient{Client: client, t: t, prefix: prefix}, cfg
}

// profileLayers resolves the layers the resolved configuration's
// profile must apply — for the default full profile, the builtin
// registry's names in registration order — so the record assertions
// below name a missing or extra layer instead of a count that rots
// with every layer added.
func profileLayers(t *testing.T, cfg *config.Config) []string {
	t.Helper()
	names, err := layers.LayerNamesForProfile(builtin.NewRegistry(), cfg.Profile, cfg.Profiles)
	if err != nil {
		t.Fatalf("resolving profile %s: %v", cfg.Profile, err)
	}
	return names
}

// podLevelNodePortImage is the one tool the pod-level reachability
// assertion needs that no kind-preloaded image carries: a connect
// binary. busybox is digest-pinned (AC-4.1's verification-path-only
// pin pattern, like the CO catalog), pulled by the kubelet once.
const podLevelNodePortImage = "docker.io/library/busybox:1.37.0@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec"

// assertPodLevelNodePortReachable proves the literal property on the
// live clusters: a pod running on the source cluster reaches a
// NodePort service on the target cluster by node IP. It builds the
// same service shape the product's check builds — a selectorless
// NodePort Service whose hand-written EndpointSlice points at the
// target's own apiserver endpoint, so kube-proxy's real NodePort path
// carries the traffic — and runs a digest-pinned busybox client pod
// on the source. The Central-to-Sensor pattern is exactly this shape
// with real workloads instead of the probe pod.
func assertPodLevelNodePortReachable(ctx context.Context, t *testing.T, source, target string, sourceKC, targetKC string) {
	t.Helper()
	const ns = "kind-ocp-it-nodeport"

	targetCS, err := kube.NewClientset(targetKC)
	if err != nil {
		t.Fatal(err)
	}
	sourceCS, err := kube.NewClientset(sourceKC)
	if err != nil {
		t.Fatal(err)
	}

	esList, err := targetCS.DiscoveryV1().EndpointSlices("default").List(ctx, metav1.ListOptions{
		LabelSelector: discoveryv1.LabelServiceName + "=kubernetes",
	})
	if err != nil || len(esList.Items) == 0 || len(esList.Items[0].Endpoints) == 0 {
		t.Fatalf("reading the target's apiserver endpoint: (%v, %d items)", err, len(esList.Items))
	}
	apiIP := esList.Items[0].Endpoints[0].Addresses[0]
	apiPort := int32(6443)
	if len(esList.Items[0].Ports) > 0 && esList.Items[0].Ports[0].Port != nil {
		apiPort = *esList.Items[0].Ports[0].Port
	}

	_ = targetCS.CoreV1().Namespaces().Delete(ctx, ns, metav1.DeleteOptions{})
	_ = sourceCS.CoreV1().Namespaces().Delete(ctx, ns, metav1.DeleteOptions{})
	if _, err := targetCS.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		delCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = targetCS.CoreV1().Namespaces().Delete(delCtx, ns, metav1.DeleteOptions{})
		_ = sourceCS.CoreV1().Namespaces().Delete(delCtx, ns, metav1.DeleteOptions{})
	})

	svc, err := targetCS.CoreV1().Services(ns).Create(ctx, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "nodeport-check"},
		Spec: corev1.ServiceSpec{
			Type:  corev1.ServiceTypeNodePort,
			Ports: []corev1.ServicePort{{Name: "check", Protocol: corev1.ProtocolTCP, Port: 443}},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(svc.Spec.Ports) == 0 || svc.Spec.Ports[0].NodePort == 0 {
		t.Fatalf("service = %+v, want an allocated node port", svc.Spec)
	}
	nodePort := svc.Spec.Ports[0].NodePort
	portName, protocol := "check", corev1.ProtocolTCP
	if _, err := targetCS.DiscoveryV1().EndpointSlices(ns).Create(ctx, &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "nodeport-check",
			Namespace: ns,
			Labels:    map[string]string{discoveryv1.LabelServiceName: "nodeport-check"},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{apiIP}}},
		Ports:       []discoveryv1.EndpointPort{{Name: &portName, Protocol: &protocol, Port: &apiPort}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	if _, err := sourceCS.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	podName := "nodeport-check-" + target
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: ns},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name:  "connect",
				Image: podLevelNodePortImage,
				Command: []string{"sh", "-c", fmt.Sprintf(
					`for i in $(seq 1 30); do if nc -w 3 %s %d </dev/null; then echo connected; exit 0; fi; sleep 1; done; echo could-not-connect; exit 1`,
					apiIP, nodePort)},
			}},
		},
	}
	if _, err := sourceCS.CoreV1().Pods(ns).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		live, err := sourceCS.CoreV1().Pods(ns).Get(ctx, podName, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if live.Status.Phase == corev1.PodSucceeded {
			t.Logf("pod on %s reached NodePort %s:%d on %s", source, apiIP, nodePort, target)
			return
		}
		if live.Status.Phase == corev1.PodFailed {
			t.Fatalf("pod on %s could not reach NodePort %s:%d on %s (AC-1.4: cross-cluster NodePort reachability)", source, apiIP, nodePort, target)
		}
		if time.Now().After(deadline) {
			t.Fatalf("pod on %s did not finish within 2m (phase %s)", source, live.Status.Phase)
		}
		time.Sleep(time.Second)
	}
}

// TestCreateDefaultCountFullProfileAndVerify is the canonical run:
// the default count with the default profile (full, every registered
// layer) on a real Docker daemon — what the bare `kind-ocp create`
// builds. Every record is complete with the full profile's layers and
// fronts exactly
// its own live instance, every check passes on the cluster, and the
// cross-cluster NodePort check — the one check that needs a peer —
// takes its designed SKIP: the default count leaves the prefix
// without one. The multi-cluster body of the same path (the
// concurrent fan-out, cross-cluster PASS, the pod-level property) is
// TestCreateCountThreeConcurrent's.
func TestCreateDefaultCountFullProfileAndVerify(t *testing.T) {
	requireDocker(t)
	requireCleanDaemon(t)
	ctx := context.Background()
	prefix := randomPrefix(t)
	client, cfg := defaultProfileClient(t, prefix, config.DefaultCount)
	wantLayers := profileLayers(t, cfg)

	if _, err := client.Delete(ctx); err != nil {
		t.Fatalf("pre-clean delete: %v", err)
	}
	t.Cleanup(func() { _, _ = client.Delete(ctx, kindocp.DeleteOptions{Recover: true}) })

	records, err := client.Create(ctx)
	if err != nil {
		t.Fatalf("create (default count %d, profile %s): %v", cfg.Count, cfg.Profile, err)
	}
	if len(records) != cfg.Count {
		t.Fatalf("records = %d, want the resolved default count %d", len(records), cfg.Count)
	}
	seen := map[string]bool{}
	for i, rec := range records {
		want := fmt.Sprintf("%s-%d", prefix, i+1)
		if rec.Name != want || rec.Status != kindocp.RecordStatusComplete {
			t.Errorf("records[%d] = %+v, want complete %s", i, rec, want)
		}
		if !slices.Equal(rec.Layers, wantLayers) {
			t.Errorf("records[%d] layers = %v, want the full profile's %v", i, rec.Layers, wantLayers)
		}
		if rec.InstanceID == "" || seen[rec.InstanceID] {
			t.Errorf("records[%d] instance %q is empty or repeated; every cluster is its own instance", i, rec.InstanceID)
		}
		seen[rec.InstanceID] = true
	}

	for _, rec := range records {
		kc, err := client.Kubeconfig(ctx, rec.Name)
		if err != nil {
			t.Fatalf("kubeconfig for %s: %v", rec.Name, err)
		}
		cs, err := kube.NewClientset(kc)
		if err != nil {
			t.Fatalf("clientset for %s: %v", rec.Name, err)
		}
		id, err := kube.ClusterInstanceID(ctx, cs)
		if err != nil {
			t.Fatalf("instance ID for %s: %v", rec.Name, err)
		}
		if id != rec.InstanceID {
			t.Errorf("%s: kubeconfig fronts instance %q, its record says %q", rec.Name, id, rec.InstanceID)
		}
	}

	results, err := client.Verify(ctx, nil)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	// The cross-cluster check needs two clusters in the prefix; at
	// the default count its one line per cluster is the designed
	// SKIP, not a failure.
	crossStatus := kindocp.StatusSkipped
	if len(records) >= 2 {
		crossStatus = kindocp.StatusPass
	}
	cross := 0
	for _, r := range results {
		if r.Status != kindocp.StatusPass &&
			!(r.Check == "cross-cluster-nodeport" && r.Status == crossStatus) {
			t.Errorf("check %s/%s = %s (%s), want PASS", r.Cluster, r.Check, r.Status, r.Detail)
		}
		if r.Check == "cross-cluster-nodeport" {
			cross++
		}
	}
	if cross != cfg.Count {
		t.Errorf("cross-cluster lines = %d, want one per cluster (%d)", cross, cfg.Count)
	}

	deleted, err := client.Delete(ctx)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	names := make([]string, len(records))
	for i, rec := range records {
		names[i] = rec.Name
	}
	if !slices.Equal(deleted, names) {
		t.Errorf("deleted = %v, want every created cluster %v", deleted, names)
	}
	if _, err := os.Stat(client.StateRoot()); !os.IsNotExist(err) {
		t.Error("state dir must be gone after delete")
	}
	assertNoLeftoverContainers(t, prefix)
}

// TestCreateCountThreeConcurrent is the N=3 acceptance: all three
// clusters are created in one concurrent wave with the full profile —
// concurrent layer application included (the PoC's parallel-deploy
// lesson) — and no per-cluster state corrupts: three complete records,
// three distinct live instances, all checks green, the pod-level
// cross-cluster property (a pod on cluster 1 reaching a NodePort
// service on cluster 2 by node IP) proven directly with a client pod,
// and cleanup whole.
func TestCreateCountThreeConcurrent(t *testing.T) {
	requireDocker(t)
	requireCleanDaemon(t)
	ctx := context.Background()
	prefix := randomPrefix(t)
	client, cfg := defaultProfileClient(t, prefix, 3)
	wantLayers := profileLayers(t, cfg)

	if _, err := client.Delete(ctx); err != nil {
		t.Fatalf("pre-clean delete: %v", err)
	}
	t.Cleanup(func() { _, _ = client.Delete(ctx, kindocp.DeleteOptions{Recover: true}) })

	started := time.Now()
	records, err := client.Create(ctx)
	if err != nil {
		t.Fatalf("create (count 3, profile full): %v", err)
	}
	if len(records) != 3 {
		t.Fatalf("records = %d, want 3", len(records))
	}
	seen := map[string]bool{}
	for i, rec := range records {
		want := fmt.Sprintf("%s-%d", prefix, i+1)
		if rec.Name != want || rec.Status != kindocp.RecordStatusComplete {
			t.Errorf("records[%d] = %+v, want complete %s", i, rec, want)
		}
		if !slices.Equal(rec.Layers, wantLayers) {
			t.Errorf("records[%d] layers = %v, want the full profile's %v", i, rec.Layers, wantLayers)
		}
		if rec.InstanceID == "" || seen[rec.InstanceID] {
			t.Errorf("records[%d] instance %q is empty or repeated; three clusters must be three distinct instances", i, rec.InstanceID)
		}
		seen[rec.InstanceID] = true
	}
	t.Logf("three full-profile clusters in %s (all three concurrent)", time.Since(started).Round(time.Second))

	// Each record's kubeconfig still fronts exactly its own live
	// instance: the concurrent wave must leave every cluster's state
	// pointing at the cluster it provisioned, not a sibling's.
	for _, rec := range records {
		kc, err := client.Kubeconfig(ctx, rec.Name)
		if err != nil {
			t.Fatalf("kubeconfig for %s: %v", rec.Name, err)
		}
		cs, err := kube.NewClientset(kc)
		if err != nil {
			t.Fatalf("clientset for %s: %v", rec.Name, err)
		}
		live, err := kube.ClusterInstanceID(ctx, cs)
		if err != nil {
			t.Fatalf("instance ID for %s: %v", rec.Name, err)
		}
		if live != rec.InstanceID {
			t.Errorf("%s: kubeconfig fronts instance %q, its record says %q", rec.Name, live, rec.InstanceID)
		}
	}

	results, err := client.Verify(ctx, nil)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	cross := 0
	for _, r := range results {
		if r.Status != kindocp.StatusPass {
			t.Errorf("check %s/%s = %s (%s), want PASS", r.Cluster, r.Check, r.Status, r.Detail)
		}
		if r.Check == "cross-cluster-nodeport" {
			cross++
		}
	}
	if cross != 3 {
		t.Errorf("cross-cluster lines = %d, want one per cluster (3)", cross)
	}

	// The pod-level property on the same prefix: a client pod on
	// cluster 1 reaching a NodePort service on cluster 2 by node IP —
	// the Central-to-Sensor shape with a probe pod.
	kc1, err := client.Kubeconfig(ctx, prefix+"-1")
	if err != nil {
		t.Fatal(err)
	}
	kc2, err := client.Kubeconfig(ctx, prefix+"-2")
	if err != nil {
		t.Fatal(err)
	}
	assertPodLevelNodePortReachable(ctx, t, prefix+"-1", prefix+"-2", kc1, kc2)

	deleted, err := client.Delete(ctx)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if !slices.Equal(deleted, []string{prefix + "-1", prefix + "-2", prefix + "-3"}) {
		t.Errorf("deleted = %v, want all three clusters", deleted)
	}
	assertNoLeftoverContainers(t, prefix)
}

// assertNoLeftoverContainers fails when Docker still carries containers
// named after the prefix — the residue discipline every integration
// run is held to.
func assertNoLeftoverContainers(t *testing.T, prefix string) {
	t.Helper()
	out, err := exec.Command("docker", "ps", "-a", "--format", "{{.Names}}", "--filter", "name="+prefix).Output()
	if err != nil {
		t.Fatalf("listing containers for %s: %v", prefix, err)
	}
	if names := strings.Fields(string(out)); len(names) != 0 {
		t.Errorf("containers left behind for prefix %s: %v", prefix, names)
	}
}
