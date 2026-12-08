package kindocp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes"

	"github.com/guzalv/kind-ocp/internal/state"
	"github.com/guzalv/kind-ocp/layers"
)

// concurrentLayer is a recording layer safe for the concurrent wave:
// every cluster applies its layers at the same time, so everything it
// touches is mutex-guarded.
type concurrentLayer struct {
	name string

	mu      sync.Mutex
	applied []string
	failAt  map[string]error // cluster name → Apply failure
}

func (l *concurrentLayer) Name() string { return l.name }

func (l *concurrentLayer) Apply(_ context.Context, env layers.Env) error {
	l.mu.Lock()
	l.applied = append(l.applied, env.ClusterName)
	err := l.failAt[env.ClusterName]
	l.mu.Unlock()
	if err != nil {
		return err
	}
	return nil
}

func (l *concurrentLayer) Verify(_ context.Context, _ layers.Env) error { return nil }

func (l *concurrentLayer) appliedClusters() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.applied)
}

// rendezvousLayer proves the wave concurrent: every Apply blocks until
// count Applies are inside Apply at once. A sequential (or partially
// concurrent) wave deadlocks each Apply against its timeout and fails
// the create.
type rendezvousLayer struct {
	name  string
	count int
	// timeout bounds the wait for the last cluster to arrive; the
	// default is generous for CI, and the sequential-wave test shortens
	// it.
	timeout time.Duration

	mu      sync.Mutex
	inside  int // Applies currently between entry and exit
	release chan struct{}
	once    sync.Once
}

func newRendezvousLayer(count int) *rendezvousLayer {
	return &rendezvousLayer{
		name:     "rendezvous",
		count:    count,
		timeout:  10 * time.Second,
		release:  make(chan struct{}),
	}
}

func (l *rendezvousLayer) Name() string { return l.name }

func (l *rendezvousLayer) Apply(_ context.Context, env layers.Env) error {
	l.mu.Lock()
	l.inside++
	all := l.inside >= l.count
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		l.inside--
		l.mu.Unlock()
	}()
	if all {
		l.once.Do(func() { close(l.release) })
	}
	select {
	case <-l.release:
		return nil
	case <-time.After(l.timeout):
		return fmt.Errorf("cluster %s: not all %d applies in flight within %s — the wave did not run fully concurrently", env.ClusterName, l.count, l.timeout)
	}
}

func (l *rendezvousLayer) Verify(_ context.Context, _ layers.Env) error { return nil }

// newConcurrentClient builds a client whose count clusters all apply
// one layer under profile full.
func newConcurrentClient(t *testing.T, count int, layer layers.Layer) *Client {
	t.Helper()
	cfg := testConfig(t, count, "full")
	reg := layers.NewRegistry()
	if err := reg.Register(layer); err != nil {
		t.Fatal(err)
	}
	client := newTestClient(t, cfg, reg, newFakeProvisioner())
	client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
	return client
}

// TestCreateConcurrentClustersCompleteStateIsolated is the N=3
// acceptance: all three clusters run in one concurrent wave, and no
// per-cluster state corrupts — every record completes and the
// kubeconfigs land under their own cluster directories.
func TestCreateConcurrentClustersCompleteStateIsolated(t *testing.T) {
	layer := &concurrentLayer{name: "one"}
	client := newConcurrentClient(t, 3, layer)

	records, err := client.Create(context.Background())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if len(records) != 3 {
		t.Fatalf("records = %+v, want three", records)
	}
	for i, want := range []string{"p-1", "p-2", "p-3"} {
		if records[i].Name != want || records[i].Status != state.StatusComplete {
			t.Errorf("records[%d] = %+v, want complete %s", i, records[i], want)
		}
		if records[i].InstanceID != testInstanceID {
			t.Errorf("records[%d].InstanceID = %q, want the live identity", i, records[i].InstanceID)
		}
	}
	applied := layer.appliedClusters()
	slices.Sort(applied)
	if !slices.Equal(applied, []string{"p-1", "p-2", "p-3"}) {
		t.Errorf("layer applied to %v, want all three clusters", applied)
	}

	// Per-cluster state isolation: each cluster's kubeconfig is its own
	// file under its own directory. (CheckKubeconfig returns the
	// walk-resolved path — on macOS /var is a symlink the walk
	// resolves away.)
	for _, name := range []string{"p-1", "p-2", "p-3"} {
		kc, err := client.store.CheckKubeconfig(name)
		if err != nil {
			t.Errorf("kubeconfig for %s: %v (per-cluster paths must not corrupt under concurrency)", name, err)
			continue
		}
		if _, err := os.Stat(kc); err != nil {
			t.Errorf("kubeconfig for %s at %s: %v", name, kc, err)
		}
		rec, found, err := client.store.Record(name)
		if err != nil || !found || rec.Status != state.StatusComplete || rec.InstanceID != testInstanceID {
			t.Errorf("state record for %s = (%v, %v, %v), want complete and bound", name, rec, found, err)
		}
	}
}

// TestCreateRunsAllClustersConcurrently pins the concurrency itself:
// the Applies for all three clusters must overlap in time — the
// rendezvous layer fails the create when they do not.
func TestCreateRunsAllClustersConcurrently(t *testing.T) {
	client := newConcurrentClient(t, 3, newRendezvousLayer(3))

	if _, err := client.Create(context.Background()); err != nil {
		t.Fatalf("create: %v (the clusters never applied concurrently)", err)
	}
}

// TestRendezvousLayerFailsASequentialWave pins the instrument's
// negative property: driven one Apply at a time, the layer times out
// instead of letting a not-fully-concurrent wave pass.
func TestRendezvousLayerFailsASequentialWave(t *testing.T) {
	layer := newRendezvousLayer(3)
	layer.timeout = 250 * time.Millisecond
	for _, cluster := range []string{"p-1", "p-2", "p-3"} {
		err := layer.Apply(context.Background(), layers.Env{ClusterName: cluster})
		if err == nil || !strings.Contains(err.Error(), "did not run fully concurrently") {
			t.Errorf("sequential apply for %s = %v, want the not-fully-concurrent timeout", cluster, err)
		}
	}
}

// TestCreateConcurrentFailuresAreAggregated: failures in the concurrent
// wave neither cancel the other clusters mid-layer nor hide behind the
// first failure — the error names every failing cluster, and the
// successful cluster's record completes.
func TestCreateConcurrentFailuresAreAggregated(t *testing.T) {
	layer := &concurrentLayer{
		name: "one",
		failAt: map[string]error{
			"p-2": errors.New("first failure"),
			"p-3": errors.New("second failure"),
		},
	}
	client := newConcurrentClient(t, 3, layer)

	records, err := client.Create(context.Background())
	if err == nil {
		t.Fatal("create succeeded over two failing clusters, want an aggregate error")
	}
	for _, substr := range []string{"cluster p-2", "first failure", "cluster p-3", "second failure"} {
		if !strings.Contains(err.Error(), substr) {
			t.Errorf("error %q does not mention %q (both wave failures must be reported)", err, substr)
		}
	}
	// The successful cluster is still reported alongside the error.
	if len(records) != 1 || records[0].Name != "p-1" {
		t.Errorf("records = %+v, want only the successful p-1", records)
	}
	if rec, found, _ := client.store.Record("p-1"); !found || rec.Status != state.StatusComplete {
		t.Errorf("p-1 record = (%v, %v), want complete", rec, found)
	}
	for _, name := range []string{"p-2", "p-3"} {
		if rec, found, _ := client.store.Record(name); !found || rec.Status != state.StatusPending {
			t.Errorf("%s record = (%v, %v), want pending (kept for debugging, retry converges)", name, rec, found)
		}
	}
}

// TestCreateClusterOneFailureAggregatesWithTheWave: a failure in any
// cluster — cluster 1 included — stops nothing. The wave runs to
// completion, the error names every failing cluster in plan order, and
// the successful sibling's record completes and is reported.
func TestCreateClusterOneFailureAggregatesWithTheWave(t *testing.T) {
	cfg := testConfig(t, 3, "full")
	prov := newFakeProvisioner()
	prov.mu.Lock()
	prov.createErr["p-1"] = errors.New("docker exploded")
	prov.mu.Unlock()
	layer := &concurrentLayer{
		name: "one",
		failAt: map[string]error{
			"p-3": errors.New("second failure"),
		},
	}
	reg := layers.NewRegistry()
	if err := reg.Register(layer); err != nil {
		t.Fatal(err)
	}
	client := newTestClient(t, cfg, reg, prov)
	client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }

	records, err := client.Create(context.Background())
	if err == nil {
		t.Fatal("create succeeded over two failing clusters, want an aggregate error")
	}
	// Plan order: cluster p-1's failure is named before cluster p-3's.
	msg := err.Error()
	i1 := strings.Index(msg, "cluster p-1")
	i3 := strings.Index(msg, "cluster p-3")
	if i1 < 0 || i3 < 0 || i1 > i3 {
		t.Errorf("error %q does not name both failures in plan order (p-1 at %d, p-3 at %d)", msg, i1, i3)
	}
	for _, substr := range []string{"docker exploded", "second failure"} {
		if !strings.Contains(msg, substr) {
			t.Errorf("error %q does not mention %q", msg, substr)
		}
	}
	// The wave ran to completion: the cluster-1 failure stopped nothing,
	// and the sibling clusters were provisioned and reached the layer.
	prov.mu.Lock()
	created := slices.Clone(prov.created)
	prov.mu.Unlock()
	slices.Sort(created)
	if !slices.Equal(created, []string{"p-2", "p-3"}) {
		t.Errorf("provisioned = %v, want p-2 and p-3 despite the cluster-1 failure", created)
	}
	if applied := layer.appliedClusters(); !slices.Contains(applied, "p-2") || !slices.Contains(applied, "p-3") {
		t.Errorf("layer applied to %v, want both p-2 and p-3 (the wave completes)", applied)
	}
	// The successful sibling is still reported alongside the error.
	if len(records) != 1 || records[0].Name != "p-2" || records[0].Status != state.StatusComplete {
		t.Errorf("records = %+v, want only the successful, complete p-2", records)
	}
	if rec, found, _ := client.store.Record("p-2"); !found || rec.Status != state.StatusComplete {
		t.Errorf("p-2 record = (%v, %v), want complete", rec, found)
	}
	if rec, found, _ := client.store.Record("p-3"); !found || rec.Status != state.StatusPending {
		t.Errorf("p-3 record = (%v, %v), want pending (kept for debugging, retry converges)", rec, found)
	}
	if _, found, _ := client.store.Record("p-1"); found {
		t.Error("p-1 record exists, want none (it failed at provisioning, before any record was written)")
	}
}

// TestCreateRaisesHostLimitsOncePerRun: create asks a provisioner
// implementing the host-limit capability to raise the host's limits
// exactly once per run; one without the capability is never asked, so
// nothing but a real runtime changes host settings.
func TestCreateRaisesHostLimitsOncePerRun(t *testing.T) {
	prov := &hostRaisingProvisioner{fakeProvisioner: newFakeProvisioner()}
	cfg := testConfig(t, 3, "full")
	reg := layers.NewRegistry()
	if err := reg.Register(&concurrentLayer{name: "one"}); err != nil {
		t.Fatal(err)
	}
	client := newTestClient(t, cfg, reg, prov)
	client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }

	if _, err := client.Create(context.Background()); err != nil {
		t.Fatalf("create: %v", err)
	}
	if prov.raised != 1 {
		t.Errorf("RaiseHostLimits called %d times, want exactly once per run (not once per cluster)", prov.raised)
	}
}

// hostRaisingProvisioner records the host-limit capability's calls.
type hostRaisingProvisioner struct {
	*fakeProvisioner
	raised int
}

func (p *hostRaisingProvisioner) RaiseHostLimits(context.Context) { p.raised++ }

// TestCreateSkipsHostLimitsOnCancelledContext: the host tune changes
// real host state, so a run whose context is already cancelled must not
// tune anything on its way out.
func TestCreateSkipsHostLimitsOnCancelledContext(t *testing.T) {
	prov := &hostRaisingProvisioner{fakeProvisioner: newFakeProvisioner()}
	client := newTestClient(t, testConfig(t, 2, "minimal"), layers.NewRegistry(), prov)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.Create(ctx); err == nil {
		t.Fatal("create with a cancelled context = nil, want the context error")
	}
	if prov.raised != 0 {
		t.Errorf("RaiseHostLimits called %d times under a cancelled context, want zero", prov.raised)
	}
}

// TestCreateSkipsHostLimitsOnUnsafeStateRoot: the state boundary is
// verified before the tune runs, so a create whose state root is refused
// fails without having touched host settings.
func TestCreateSkipsHostLimitsOnUnsafeStateRoot(t *testing.T) {
	prov := &hostRaisingProvisioner{fakeProvisioner: newFakeProvisioner()}
	cfg := testConfig(t, 2, "minimal")
	prefixDir := filepath.Join(cfg.StateRoot, cfg.Prefix)
	if err := os.MkdirAll(prefixDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prefixDir, "stray"), []byte("not kind-ocp state"), 0o600); err != nil {
		t.Fatal(err)
	}
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)
	if _, err := client.Create(context.Background()); err == nil {
		t.Fatal("create over an unmanaged state root = nil, want the boundary refusal")
	}
	if prov.raised != 0 {
		t.Errorf("RaiseHostLimits called %d times on a refused state root, want zero", prov.raised)
	}
}
