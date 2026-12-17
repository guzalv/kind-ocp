package kindocp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/stackrox/kind-ocp/config"
	"github.com/stackrox/kind-ocp/internal/builtin"
	"github.com/stackrox/kind-ocp/internal/layers/olm"
	"github.com/stackrox/kind-ocp/internal/state"
	"github.com/stackrox/kind-ocp/internal/version"
	"github.com/stackrox/kind-ocp/layers"
	"github.com/stackrox/kind-ocp/provider"
)

// fakeProvisioner is an in-memory provider.Provisioner. Its maps and
// slices are mutex-guarded: create's concurrent wave calls into one
// instance from several goroutines.
type fakeProvisioner struct {
	mu         sync.Mutex
	clusters   map[string]bool // existing clusters
	created    []string
	createOpts []provider.CreateOptions // one per created cluster, arrival order (the wave's is unordered)
	deleted    []string
	// deleteHandoffs records what each Delete was handed, in arrival
	// order — the path plus the handoff directory's state observed at
	// handoff time, before any cleanup removes it.
	deleteHandoffs []deleteHandoff
	exported       []string
	createErr      map[string]error
	kubeconfig     map[string][]byte // content written per path
	// exportContent is what ExportKubeconfig writes for a path the
	// create path did not seed — the delete proof's temp path. The
	// delete-proof tests plant hostile kubeconfig shapes here.
	exportContent string
	loaded        []loadedImage // LoadImage calls, in order
	built         []builtImage  // BuildImage calls, in order
	pulls         []pulledImage // PullImage calls, in order
	// controlPlaneIDs is what ControlPlaneContainerID reports per
	// cluster; seeded in newFakeProvisioner. The mid-run swap tests
	// overwrite an entry (or serve through controlPlaneIDServe) to
	// change what the provider reports between the proof and a handoff.
	controlPlaneIDs map[string]string
	// controlPlaneIDServe, when set, replaces the map lookup: it
	// receives the cluster and the 1-based count of lookups so far.
	controlPlaneIDServe func(cluster string, call int) (string, error)
	controlPlaneCalls   int
	// createContent, when set, is the kubeconfig content Create writes
	// instead of fakeKindKubeconfig — the seam for a create whose
	// cluster exports an endpoint the delete probe can actually reach.
	createContent string
	// createFreshNames, when a name is set, makes Create take the
	// fresh path although the cluster still exists in the map — the
	// seam for the daemon's cluster set changing between create's
	// preflight list and the provider's own existence check inside
	// Create (the guard's list sees the name; the provider finds it
	// gone and provisions).
	createFreshNames map[string]bool
	// createHook, when set, runs at the top of Create — the seam for
	// canceling the run after the guard's list but before the
	// fresh-path verdict probe.
	createHook func(opts provider.CreateOptions)
}

// fakeControlPlaneID is the container identity newFakeProvisioner
// assigns a cluster; seedManagedRecord plants the same value in the
// record, so the two sides agree unless a test plants a mismatch.
func fakeControlPlaneID(name string) string { return "container-" + name }

// loadedImage records one LoadImage call.
type loadedImage struct {
	cluster string
	ref     string
}

// builtImage records one BuildImage call.
type builtImage struct {
	ref string
	dir string
}

func newFakeProvisioner(existing ...string) *fakeProvisioner {
	fp := &fakeProvisioner{
		clusters:        map[string]bool{},
		createErr:       map[string]error{},
		kubeconfig:      map[string][]byte{},
		controlPlaneIDs: map[string]string{},
	}
	for _, n := range existing {
		fp.clusters[n] = true
		fp.controlPlaneIDs[n] = fakeControlPlaneID(n)
	}
	return fp
}

func (f *fakeProvisioner) Create(_ context.Context, opts provider.CreateOptions) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createHook != nil {
		f.createHook(opts)
	}
	if err := f.createErr[opts.Name]; err != nil {
		return false, err
	}
	content := f.createContent
	if content == "" {
		content = fakeKindKubeconfig
	}
	if f.clusters[opts.Name] && !f.createFreshNames[opts.Name] {
		// Reconcile path: re-export.
		f.exported = append(f.exported, opts.Name)
		f.kubeconfig[opts.KubeconfigPath] = []byte(content)
		if err := f.exportTo(opts.KubeconfigPath, content); err != nil {
			return false, err
		}
		return false, nil
	}
	f.clusters[opts.Name] = true
	f.controlPlaneIDs[opts.Name] = fakeControlPlaneID(opts.Name)
	f.created = append(f.created, opts.Name)
	f.createOpts = append(f.createOpts, opts)
	f.kubeconfig[opts.KubeconfigPath] = []byte(content)
	// kind writes the kubeconfig during create; the fake mirrors that.
	if err := f.exportTo(opts.KubeconfigPath, content); err != nil {
		return true, err
	}
	return true, nil
}

// exportTo writes kubeconfig content to path the way kind does,
// creating the parent directory first.
func (f *fakeProvisioner) exportTo(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0o600)
}

// deleteHandoff records one provider Delete handoff: the kubeconfig
// path handed over, the verified container ID it carried (empty on the
// name-only recovery path), and the handoff directory's existence,
// resolved path, and mode observed at handoff time.
type deleteHandoff struct {
	kubeconfigPath      string
	expectedContainerID string
	dirExists           bool
	dirResolved         string
	dirMode             os.FileMode
	fileExists          bool
}

// controlPlaneIDLocked answers the cluster's live control-plane
// identity the way the daemon would at one instant: the serve hook
// when a test plants one, the seeded map otherwise. Callers hold f.mu.
func (f *fakeProvisioner) controlPlaneIDLocked(cluster string) (string, error) {
	f.controlPlaneCalls++
	if f.controlPlaneIDServe != nil {
		return f.controlPlaneIDServe(cluster, f.controlPlaneCalls)
	}
	if !f.clusters[cluster] {
		return "", fmt.Errorf("cluster %s does not exist", cluster)
	}
	id, ok := f.controlPlaneIDs[cluster]
	if !ok || id == "" {
		return "", fmt.Errorf("no control-plane container found for cluster %q", cluster)
	}
	return id, nil
}

func (f *fakeProvisioner) Delete(_ context.Context, name string, kubeconfigPath string, expectedContainerID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	h := deleteHandoff{kubeconfigPath: kubeconfigPath, expectedContainerID: expectedContainerID}
	if info, err := os.Stat(filepath.Dir(kubeconfigPath)); err == nil {
		h.dirExists, h.dirMode = true, info.Mode().Perm()
		if resolved, rerr := filepath.EvalSymlinks(filepath.Dir(kubeconfigPath)); rerr == nil {
			h.dirResolved = resolved
		} else {
			h.dirResolved = filepath.Dir(kubeconfigPath)
		}
	}
	if _, err := os.Lstat(kubeconfigPath); err == nil {
		h.fileExists = true
	}
	// The provider's verified removal: one selection that both
	// validates the verified container and supplies what is removed,
	// so a cluster whose reported container is not the verified one
	// refuses here instead of being removed by name — and a cluster
	// the selection cannot find at all is that same refusal: the proof
	// verified it against a daemon this invocation may no longer
	// select, so an empty selection is never evidence the verified
	// cluster is gone.
	if expectedContainerID != "" {
		id, err := f.controlPlaneIDLocked(name)
		if err != nil {
			return fmt.Errorf("selecting the node containers of %s: %w", name, provider.ErrTargetReplaced)
		}
		if id != expectedContainerID {
			return fmt.Errorf("the control-plane container of %s is %q, not the verified %q: %w",
				name, id, expectedContainerID, provider.ErrTargetReplaced)
		}
	}
	delete(f.clusters, name)
	f.deleted = append(f.deleted, name)
	f.deleteHandoffs = append(f.deleteHandoffs, h)
	return nil
}

func (f *fakeProvisioner) List(_ context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for n := range f.clusters {
		out = append(out, n)
	}
	slices.Sort(out)
	return out, nil
}

func (f *fakeProvisioner) ExportKubeconfig(_ context.Context, name string, path string) error {
	f.mu.Lock()
	exists := f.clusters[name]
	content := f.kubeconfig[path]
	if len(content) == 0 {
		content = []byte(f.exportContent)
	}
	f.mu.Unlock()
	if !exists {
		return fmt.Errorf("cluster %s does not exist", name)
	}
	f.mu.Lock()
	f.exported = append(f.exported, name)
	f.mu.Unlock()
	return f.exportTo(path, string(content))
}

// ControlPlaneContainerID implements provider.Provisioner: the planted
// identity for the cluster, or what controlPlaneIDServe answers.
func (f *fakeProvisioner) ControlPlaneContainerID(_ context.Context, cluster string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.controlPlaneIDLocked(cluster)
}

func (f *fakeProvisioner) LoadImage(_ context.Context, cluster string, imageRef string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.clusters[cluster] {
		return fmt.Errorf("cluster %s does not exist", cluster)
	}
	f.loaded = append(f.loaded, loadedImage{cluster: cluster, ref: imageRef})
	return nil
}

// pulledImage records one PullImage call.
type pulledImage struct {
	cluster string
	ref     string
}

func (f *fakeProvisioner) PullImage(_ context.Context, cluster string, ref string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pulls = append(f.pulls, pulledImage{cluster: cluster, ref: ref})
	return nil
}

// BuildImage implements provider.ImageBuilder: the build is
// cluster-independent, so the call is recorded without one.
func (f *fakeProvisioner) BuildImage(_ context.Context, ref, contextDir string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.built = append(f.built, builtImage{ref: ref, dir: contextDir})
	return nil
}

// loaderOnlyProvisioner delegates the lifecycle to inner and
// implements only the image-loading capability — the shape of a
// runtime that can import images but not build them locally.
type loaderOnlyProvisioner struct {
	inner *fakeProvisioner
}

func (l *loaderOnlyProvisioner) Create(ctx context.Context, opts provider.CreateOptions) (bool, error) {
	return l.inner.Create(ctx, opts)
}

func (l *loaderOnlyProvisioner) Delete(ctx context.Context, name string, kubeconfigPath string, expectedContainerID string) error {
	return l.inner.Delete(ctx, name, kubeconfigPath, expectedContainerID)
}

func (l *loaderOnlyProvisioner) List(ctx context.Context) ([]string, error) {
	return l.inner.List(ctx)
}

func (l *loaderOnlyProvisioner) ExportKubeconfig(ctx context.Context, name string, path string) error {
	return l.inner.ExportKubeconfig(ctx, name, path)
}

func (l *loaderOnlyProvisioner) ControlPlaneContainerID(ctx context.Context, cluster string) (string, error) {
	return l.inner.ControlPlaneContainerID(ctx, cluster)
}

func (l *loaderOnlyProvisioner) LoadImage(ctx context.Context, cluster string, imageRef string) error {
	return l.inner.LoadImage(ctx, cluster, imageRef)
}

// lifecycleOnlyProvisioner delegates exactly the required Provisioner
// lifecycle and deliberately implements nothing else — a provider with
// no optional capabilities.
type lifecycleOnlyProvisioner struct {
	inner *fakeProvisioner
}

func (l *lifecycleOnlyProvisioner) Create(ctx context.Context, opts provider.CreateOptions) (bool, error) {
	return l.inner.Create(ctx, opts)
}

func (l *lifecycleOnlyProvisioner) Delete(ctx context.Context, name string, kubeconfigPath string, expectedContainerID string) error {
	return l.inner.Delete(ctx, name, kubeconfigPath, expectedContainerID)
}

func (l *lifecycleOnlyProvisioner) List(ctx context.Context) ([]string, error) {
	return l.inner.List(ctx)
}

func (l *lifecycleOnlyProvisioner) ExportKubeconfig(ctx context.Context, name string, path string) error {
	return l.inner.ExportKubeconfig(ctx, name, path)
}

func (l *lifecycleOnlyProvisioner) ControlPlaneContainerID(ctx context.Context, cluster string) (string, error) {
	return l.inner.ControlPlaneContainerID(ctx, cluster)
}

// buildxProbeProvisioner adds the BuildPrereqChecker capability to the
// fake provisioner, with a controllable probe result and counts of the
// probes create ran and the host-limit tunes it reached.
type buildxProbeProvisioner struct {
	*fakeProvisioner
	probed   int
	raised   int
	probeErr error
}

func (b *buildxProbeProvisioner) CheckBuildPrereq(ctx context.Context) error {
	b.probed++
	return b.probeErr
}

func (b *buildxProbeProvisioner) RaiseHostLimits(ctx context.Context) {
	b.raised++
}

// imageNeedingRef is the reference the image-needing test layer loads.
const imageNeedingRef = "localhost/kind-ocp/needs-image:test"

// imageNeedingLayer models a layer like scc-admission that builds a
// local image: it refuses to run without the image-building and
// image-loading services and exercises both when it has them.
type imageNeedingLayer struct {
	name string
}

func (l *imageNeedingLayer) Name() string { return l.name }

// BuildsImages marks the layer as image-building, like scc-admission:
// create's build-prerequisite gate must fire for it.
func (l *imageNeedingLayer) BuildsImages() {}

func (l *imageNeedingLayer) Apply(ctx context.Context, env layers.Env) error {
	if env.BuildImage == nil {
		return errors.New("no image-building service: cannot build " + imageNeedingRef)
	}
	if env.LoadImage == nil {
		return errors.New("no image-loading service: cannot load " + imageNeedingRef)
	}
	if err := env.BuildImage(ctx, imageNeedingRef, "/fake/context"); err != nil {
		return err
	}
	if err := env.LoadImage(ctx, imageNeedingRef); err != nil {
		return err
	}
	return nil
}

func (l *imageNeedingLayer) Verify(_ context.Context, env layers.Env) error {
	if env.BuildImage != nil {
		return errors.New("Verify's environment must not carry an image builder")
	}
	if env.LoadImage != nil {
		return errors.New("Verify's environment must not carry an image loader")
	}
	return nil
}

// recordingLayer records apply/verify calls and can fail on demand.
// Its slices are mutex-guarded: create's concurrent wave calls into
// one instance from several goroutines.
type recordingLayer struct {
	name string

	mu         sync.Mutex
	applied    []string
	verified   []layers.Env
	verifyErr  error
	applyErrAt string                      // cluster name that fails on Apply
	onApply    func(cluster, layer string) // optional, called on every Apply
}

func (l *recordingLayer) Name() string { return l.name }

func (l *recordingLayer) Apply(_ context.Context, env layers.Env) error {
	l.mu.Lock()
	l.applied = append(l.applied, env.ClusterName)
	fail := l.applyErrAt == env.ClusterName
	onApply := l.onApply
	l.mu.Unlock()
	if onApply != nil {
		onApply(env.ClusterName, l.name)
	}
	if fail {
		return errors.New("apply exploded")
	}
	return nil
}

func (l *recordingLayer) Verify(_ context.Context, env layers.Env) error {
	l.mu.Lock()
	l.verified = append(l.verified, env)
	err := l.verifyErr
	l.mu.Unlock()
	return err
}

// appliedNames returns the recorded Apply callers, in call order.
func (l *recordingLayer) appliedNames() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.applied)
}

// verifiedEnvs returns the recorded Verify environments, in call order.
func (l *recordingLayer) verifiedEnvs() []layers.Env {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.verified)
}

// exportHookProvisioner wraps a provisioner and runs hook during
// ExportKubeconfig — the seam for interference between two of verify's
// reads (cluster selection by list, then the record read).
type exportHookProvisioner struct {
	provider.Provisioner
	hook     func(name string)
	exported []string
}

func (e *exportHookProvisioner) ExportKubeconfig(ctx context.Context, name string, path string) error {
	if e.hook != nil {
		e.hook(name)
	}
	e.exported = append(e.exported, path)
	return e.Provisioner.ExportKubeconfig(ctx, name, path)
}

// deleteHookProvisioner wraps a provisioner and runs hook during
// Delete — the seam for filesystem changes between delete's up-front
// state verification and its cleanup.
type deleteHookProvisioner struct {
	provider.Provisioner
	hook func(name string)
}

func (d *deleteHookProvisioner) Delete(ctx context.Context, name string, kubeconfigPath string, expectedContainerID string) error {
	if d.hook != nil {
		d.hook(name)
	}
	return d.Provisioner.Delete(ctx, name, kubeconfigPath, expectedContainerID)
}

func testConfig(t *testing.T, count int, profile string) *config.Config {
	t.Helper()
	return &config.Config{
		Prefix:        "p",
		Count:         count,
		Profile:       profile,
		KindNodeImage: config.DefaultKindNodeImage,
		StateRoot:     filepath.Join(t.TempDir(), "state"),
		Timeouts:      config.TimeoutsConfig{NodeReady: time.Minute},
		Clusters:      map[string]config.ClusterOverride{},
		Profiles:      map[string]config.Profile{},
		Layers:        map[string]yaml.Node{},
	}
}

func newTestClient(t *testing.T, cfg *config.Config, reg *layers.Registry, prov provider.Provisioner) *Client {
	t.Helper()
	c, err := New(Options{Config: cfg, Registry: reg, Provisioner: prov, Log: slog.Default()})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// testInstanceID is the kube-system UID served by the test clientsets; it
// stands in for the identity kind assigns at bootstrap.
const testInstanceID = "uid-test-instance"

// readyClientset returns a fake clientset whose nodes are all Ready and
// whose kube-system namespace carries testInstanceID.
func readyClientset() kubernetes.Interface {
	return clientsetFor(testInstanceID, corev1.ConditionTrue)
}

// workerReadyClientset serves the two-node shape a workers=1 create
// converges on: the Ready control-plane node plus a Ready worker.
func workerReadyClientset() kubernetes.Interface {
	cs := clientsetFor(testInstanceID, corev1.ConditionTrue)
	if err := cs.Tracker().Add(node("p-1-worker", corev1.ConditionTrue)); err != nil {
		panic(err)
	}
	return cs
}

// node builds one Node with the given readiness.
func node(name string, ready corev1.ConditionStatus) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{
			Type: corev1.NodeReady, Status: ready,
		}}},
	}
}

// notReadyClientset returns a fake clientset with one not-Ready node.
func notReadyClientset() kubernetes.Interface {
	return clientsetFor(testInstanceID, corev1.ConditionFalse)
}

// clientsetFor builds a fake clientset serving one control-plane node with
// the given readiness and a kube-system namespace with the given instance
// ID. It returns the concrete fake type so tests can assert actions.
func clientsetFor(instanceID string, ready corev1.ConditionStatus) *fake.Clientset {
	return fake.NewSimpleClientset(
		&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "p-1-control-plane"},
			Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{
				Type: corev1.NodeReady, Status: ready,
			}}},
		},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: "kube-system", UID: types.UID(instanceID),
		}},
	)
}

// fakeKindKubeconfig is the cache content the fake provisioner writes
// and the seeded records plant: a kubeconfig shape client-go loads,
// standing in for what kind writes at create time.
const fakeKindKubeconfig = `apiVersion: v1
kind: Config
clusters:
- name: kind-p-1
  cluster:
    server: https://127.0.0.1:6443
contexts:
- name: kind-p-1
  context:
    cluster: kind-p-1
    user: kind-p-1
current-context: kind-p-1
users:
- name: kind-p-1
  user: {}
`

// aliasBomb builds a 30-level, 10-way alias chain — enough to trip the
// kubeconfig reader's excessive-aliasing guard.
func aliasBomb() string {
	var b strings.Builder
	b.WriteString("a0: &a0 [\"xxxxxxxxxx\", \"xxxxxxxxxx\"]\n")
	for i := 1; i < 30; i++ {
		fmt.Fprintf(&b, "a%d: &a%d [*a%d, *a%d, *a%d, *a%d, *a%d, *a%d, *a%d, *a%d, *a%d, *a%d]\n",
			i, i, i-1, i-1, i-1, i-1, i-1, i-1, i-1, i-1, i-1, i-1)
	}
	b.WriteString("clusters: []\n")
	return b.String()
}

// seedManagedRecord plants what a finished create leaves behind for one
// cluster — a complete record bound to the given instance and a private
// kubeconfig — without running the provisioner. The content is a
// kubeconfig shape client-go loads, so subtests that keep the real
// clientset probe a well-formed endpoint.
func seedManagedRecord(t *testing.T, client *Client, name, instanceID string) {
	t.Helper()
	if err := client.store.WriteRecord(state.Record{
		Name:                    name,
		Context:                 "kind-" + name,
		Profile:                 "minimal",
		KindNodeImage:           config.DefaultKindNodeImage,
		Status:                  state.StatusComplete,
		InstanceID:              instanceID,
		ControlPlaneContainerID: fakeControlPlaneID(name),
	}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(client.StateRoot(), "clusters", name)
	if err := os.WriteFile(filepath.Join(dir, "kubeconfig"), []byte(fakeKindKubeconfig), 0o600); err != nil {
		t.Fatal(err)
	}
}

// assertScratchHandoff pins the delete handoff's shape: the provisioner
// is handed a kubeconfig path outside the state tree, in a directory
// kind-ocp prepared private (so kind's 0755 parent creation never
// fires), whose file does not exist — kind's delete reads an empty
// config there and writes nothing back.
func assertScratchHandoff(t *testing.T, h deleteHandoff, stateRoot, cachePath string) {
	t.Helper()
	// Both sides resolved: the configured state root and the resolved
	// handoff dir differ by the /var symlink on macOS, and the
	// comparison must not be defeated by that alias.
	resolvedRoot := stateRoot
	if r, err := filepath.EvalSymlinks(stateRoot); err == nil {
		resolvedRoot = r
	} else if r, err := filepath.EvalSymlinks(filepath.Dir(stateRoot)); err == nil {
		resolvedRoot = filepath.Join(r, filepath.Base(stateRoot))
	}
	rel, err := filepath.Rel(resolvedRoot, h.dirResolved)
	if err == nil && !strings.HasPrefix(rel, "..") {
		t.Errorf("the handed path %s is inside the state tree %s; the package-owned cache must never be handed to the provider", h.kubeconfigPath, stateRoot)
	}
	if h.kubeconfigPath == cachePath {
		t.Errorf("the handed path %s is the cached kubeconfig itself", h.kubeconfigPath)
	}
	if !h.dirExists {
		t.Errorf("the handoff directory for %s did not exist at handoff time; kind-ocp must prepare it", h.kubeconfigPath)
	}
	if h.dirMode&0o077 != 0 {
		t.Errorf("the handoff directory for %s carried mode %04o at handoff time; kind's 0755 parent creation must never fire", h.kubeconfigPath, h.dirMode)
	}
	if h.fileExists {
		t.Errorf("the handed kubeconfig %s existed as a file; the scratch handoff must stay an empty, never-written config", h.kubeconfigPath)
	}
}

// kubeconfigForServer builds a kubeconfig pointing at server, the way
// the CLI tests' fake apiserver does, for probes that run the real
// client transport against a local endpoint.
func kubeconfigForServer(server string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: probe
  cluster:
    server: %s
contexts:
- name: probe
  context:
    cluster: probe
    user: probe
current-context: probe
users:
- name: probe
  user: {}
`, server)
}

// liveEndpoint answers every request with the given status and body —
// a live local HTTP endpoint. The delete probe judges it by receipt of
// the response alone, so the body's shape matters only to tests that
// also read through the typed client.
func liveEndpoint(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// forbiddenAPIServer answers every request with the given HTTP status
// and a Kubernetes Status body — a live endpoint this credential
// cannot read from.
func forbiddenAPIServer(t *testing.T, code int) *httptest.Server {
	t.Helper()
	body := fmt.Sprintf(`{"kind":"Status","apiVersion":"v1","metadata":{},"status":"Failure","reason":%q,"code":%d}`,
		map[int]string{http.StatusUnauthorized: "Unauthorized", http.StatusForbidden: "Forbidden"}[code], code)
	return liveEndpoint(t, code, body)
}

// closedPort returns a 127.0.0.1 address with nothing listening on it.
func closedPort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return "http://" + addr
}

func TestNewValidatesConfig(t *testing.T) {
	cfg := testConfig(t, 1, "minimal")
	cfg.Prefix = "../escape"
	if _, err := New(Options{Config: cfg, Provisioner: newFakeProvisioner()}); err == nil {
		t.Fatal("expected New to reject an invalid prefix before opening state")
	}
	cfg = testConfig(t, 1, "minimal")
	cfg.StateRoot = ""
	if _, err := New(Options{Config: cfg, Provisioner: newFakeProvisioner()}); err == nil {
		t.Fatal("expected New to reject an empty state root")
	}
}

func TestNewDefaultsRegistry(t *testing.T) {
	cfg := testConfig(t, 1, "minimal")
	// No Registry passed: the builtin registry is the default. The
	// provisioner is overridden so the test needs no Docker.
	c, err := New(Options{Config: cfg, Provisioner: newFakeProvisioner(), Log: slog.Default()})
	if err != nil {
		t.Fatal(err)
	}
	// The builtin registry's layer set is deliberate; assert its
	// current shape so a new registration extends it deliberately.
	want := []string{"config-openshift", "node-labels", "olm", "openshift-api-crds", "platform-objects", "scc-admission", "service-ca", "machine-config", "route-shim", "monitoring"}
	if names := c.reg.Names(); !slices.Equal(names, want) {
		t.Fatalf("default registry = %v, want the builtin registry %v", names, want)
	}
}

func TestCreateAppliesLayersInOrderAndWritesRecords(t *testing.T) {
	cfg := testConfig(t, 2, "full")
	prov := newFakeProvisioner()
	reg := layers.NewRegistry()
	// The wave's goroutines append under one mutex, so the order
	// across clusters is whatever the wave did; only the order within
	// one cluster is meaningful.
	var orderMu sync.Mutex
	order := map[string][]string{} // cluster → applied layer names, in order
	note := func(cluster, layer string) {
		orderMu.Lock()
		defer orderMu.Unlock()
		order[cluster] = append(order[cluster], layer)
	}
	l1 := &recordingLayer{name: "one", onApply: note}
	l2 := &recordingLayer{name: "two", onApply: note}
	for _, l := range []layers.Layer{l1, l2} {
		if err := reg.Register(l); err != nil {
			t.Fatal(err)
		}
	}
	client := newTestClient(t, cfg, reg, prov)
	client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }

	records, err := client.Create(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 {
		t.Fatalf("got %d records, want 2", len(records))
	}
	// Layer apply order within each cluster: one before two. Across
	// clusters the order is unordered — both clusters run in one
	// concurrent wave.
	for _, cluster := range []string{"p-1", "p-2"} {
		if got := order[cluster]; !slices.Equal(got, []string{"one", "two"}) {
			t.Errorf("%s applied %v, want [one two] in order", cluster, got)
		}
	}
	if records[0].Name != "p-1" || records[0].Context != "kind-p-1" {
		t.Errorf("record[0] = %+v", records[0])
	}
	if !slices.Equal(records[0].Layers, []string{"one", "two"}) {
		t.Errorf("record layers = %v, want [one two]", records[0].Layers)
	}
	if records[0].Status != state.StatusComplete {
		t.Errorf("record status = %q, want %q", records[0].Status, state.StatusComplete)
	}
	if records[0].InstanceID != testInstanceID {
		t.Errorf("record instanceID = %q, want the live cluster identity %q", records[0].InstanceID, testInstanceID)
	}
	// The result Create returns is the public contract; probe the fields
	// the other assertions do not cover.
	if records[0].KindNodeImage != config.DefaultKindNodeImage || records[0].CreatedAt.IsZero() {
		t.Errorf("record = %+v, want the configured node image and a creation time", records[0])
	}
	rec, found, err := client.store.Record("p-2")
	if err != nil || !found || rec.Profile != "full" || rec.Status != state.StatusComplete {
		t.Errorf("state record for p-2 = (%v, %v, %v)", rec, found, err)
	}
	// The record stamps the creating build's version.
	if rec.CreatorVersion != version.Version() {
		t.Errorf("record creatorVersion = %q, want the creating build's version %q", rec.CreatorVersion, version.Version())
	}
}

// The per-cluster worker count is a create-only shape: it reaches the
// provisioner's CreateOptions and is recorded on the cluster's record
// (both directions — the override and the default), so a later create
// can refuse a shape change on reuse.
func TestCreatePassesWorkersToProvisionerAndRecord(t *testing.T) {
	cfg := testConfig(t, 2, "minimal")
	cfg.Clusters["p-2"] = config.ClusterOverride{Workers: 1}
	prov := newFakeProvisioner()
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)
	// The readiness gate requires the requested node count, so the
	// worker-bearing cluster's clientset must serve its worker too.
	client.clientset = func(kubeconfigPath string) (kubernetes.Interface, error) {
		if strings.Contains(kubeconfigPath, "p-2") {
			return workerReadyClientset(), nil
		}
		return readyClientset(), nil
	}

	records, err := client.Create(context.Background())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if len(prov.createOpts) != 2 {
		t.Fatalf("created %d clusters, want 2", len(prov.createOpts))
	}
	// The wave's Create calls arrive in arbitrary order; the fake
	// records them by arrival, so look each cluster up by name.
	optsByName := make(map[string]provider.CreateOptions, len(prov.createOpts))
	for _, o := range prov.createOpts {
		optsByName[o.Name] = o
	}
	if optsByName["p-1"].Workers != 0 {
		t.Errorf("cluster 1 CreateOptions.Workers = %d, want 0 (no override)", optsByName["p-1"].Workers)
	}
	if optsByName["p-2"].Workers != 1 {
		t.Errorf("cluster 2 CreateOptions.Workers = %d, want 1 (the override)", optsByName["p-2"].Workers)
	}
	if records[0].Workers != 0 {
		t.Errorf("cluster 1 record Workers = %d, want 0", records[0].Workers)
	}
	if records[1].Workers != 1 {
		t.Errorf("cluster 2 record Workers = %d, want 1", records[1].Workers)
	}
	rec, found, err := client.store.Record("p-2")
	if err != nil || !found || rec.Workers != 1 {
		t.Errorf("state record for p-2 = (%v, %v, %v), want Workers 1", rec, found, err)
	}
}

// A worker-bearing create holds its readiness gate open until the
// requested worker appears: a Ready control plane alone is not the
// cluster the create asked for, and a worker that never appears is a
// loud failure before any layer runs.
func TestCreateWaitsForTheRequestedWorkers(t *testing.T) {
	t.Run("a missing worker fails the create naming the shortfall", func(t *testing.T) {
		cfg := testConfig(t, 1, "full")
		cfg.Clusters["p-1"] = config.ClusterOverride{Workers: 1}
		cfg.Timeouts.NodeReady = 100 * time.Millisecond
		prov := newFakeProvisioner()
		reg := layers.NewRegistry()
		applied := &recordingLayer{name: "never"}
		if err := reg.Register(applied); err != nil {
			t.Fatal(err)
		}
		client := newTestClient(t, cfg, reg, prov)
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }

		_, err := client.Create(context.Background())
		if err == nil || !strings.Contains(err.Error(), "waiting for nodes Ready") ||
			!strings.Contains(err.Error(), "1 node(s) Ready, want at least 2") {
			t.Fatalf("create = %v, want the readiness refusal naming the missing worker", err)
		}
		if !strings.Contains(err.Error(), "cluster p-1") {
			t.Errorf("error %q must name the cluster", err)
		}
		if len(applied.applied) != 0 {
			t.Errorf("layers ran (%v) before the requested workers were Ready; want none", applied.applied)
		}
	})

	t.Run("a late worker opens the create", func(t *testing.T) {
		cfg := testConfig(t, 1, "minimal")
		cfg.Clusters["p-1"] = config.ClusterOverride{Workers: 1}
		cfg.Timeouts.NodeReady = 30 * time.Second
		prov := newFakeProvisioner()
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		cs := clientsetFor(testInstanceID, corev1.ConditionTrue)
		go func() {
			time.Sleep(1100 * time.Millisecond)
			if err := cs.Tracker().Add(node("p-1-worker", corev1.ConditionTrue)); err != nil {
				t.Error(err)
			}
		}()
		client.clientset = func(string) (kubernetes.Interface, error) { return cs, nil }

		records, err := client.Create(context.Background())
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if records[0].Workers != 1 || records[0].Status != state.StatusComplete {
			t.Errorf("record = %+v, want the worker-bearing cluster completed", records[0])
		}
	})
}

// findResult returns one cluster's check result, or nil when absent.
func findResult(results []CheckResult, cluster, check string) *CheckResult {
	for i := range results {
		if results[i].Cluster == cluster && results[i].Check == check {
			return &results[i]
		}
	}
	return nil
}

// The image-building and image-loading services are present exactly when
// the provisioner implements the matching optional capability, never in
// Verify's environments: a layer that needs both halves must fail
// rather than half-run.
func TestCreateBindsImageServicesByProvisionerCapability(t *testing.T) {
	ctx := context.Background()

	newClient := func(t *testing.T, prov provider.Provisioner, l layers.Layer) *Client {
		t.Helper()
		reg := layers.NewRegistry()
		if err := reg.Register(l); err != nil {
			t.Fatal(err)
		}
		client := newTestClient(t, testConfig(t, 2, "full"), reg, prov)
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		return client
	}

	t.Run("a lifecycle-only provisioner leaves both services unset", func(t *testing.T) {
		prov := &lifecycleOnlyProvisioner{inner: newFakeProvisioner()}
		client := newClient(t, prov, &imageNeedingLayer{name: "needs-image"})
		_, err := client.Create(ctx)
		if err == nil || !strings.Contains(err.Error(), "no image-building service") {
			t.Fatalf("create = %v, want the image-needing layer's refusal", err)
		}
	})

	t.Run("a loader without a builder leaves the build service unset", func(t *testing.T) {
		prov := &loaderOnlyProvisioner{inner: newFakeProvisioner()}
		client := newClient(t, prov, &imageNeedingLayer{name: "needs-image"})
		_, err := client.Create(ctx)
		if err == nil || !strings.Contains(err.Error(), "no image-building service") {
			t.Fatalf("create = %v, want the build-service refusal when the runtime cannot build images", err)
		}
	})

	t.Run("a provider with the capabilities gets the per-cluster bindings", func(t *testing.T) {
		prov := newFakeProvisioner()
		needsImage := &imageNeedingLayer{name: "needs-image"}
		client := newClient(t, prov, needsImage)
		if _, err := client.Create(ctx); err != nil {
			t.Fatal(err)
		}
		wantLoads := []loadedImage{
			{cluster: "p-1", ref: imageNeedingRef},
			{cluster: "p-2", ref: imageNeedingRef},
		}
		// Both clusters load concurrently; compare as a set.
		loads := slices.Clone(prov.loaded)
		slices.SortFunc(loads, func(a, b loadedImage) int { return strings.Compare(a.cluster, b.cluster) })
		if !reflect.DeepEqual(loads, wantLoads) {
			t.Errorf("provisioner loads = %v, want the layer's image loaded into each cluster %v", loads, wantLoads)
		}
		wantBuilds := []builtImage{
			{ref: imageNeedingRef, dir: "/fake/context"},
			{ref: imageNeedingRef, dir: "/fake/context"},
		}
		if !reflect.DeepEqual(prov.built, wantBuilds) {
			t.Errorf("provisioner builds = %v, want the layer's image built once per cluster env %v", prov.built, wantBuilds)
		}
		// Verify's environments carry neither service; assert the
		// layer's check passed, since a refusal there is a FAIL result,
		// not a returned error.
		results, err := client.Verify(ctx, nil)
		if err != nil {
			t.Fatalf("verify: %v", err)
		}
		for _, cluster := range []string{"p-1", "p-2"} {
			r := findResult(results, cluster, "layer:"+needsImage.Name())
			if r == nil {
				t.Fatalf("no layer:%s result for %s in %v", needsImage.Name(), cluster, results)
			}
			if r.Status != StatusPass {
				t.Errorf("%s layer:%s = %s (%s), want PASS: Verify's environment must not carry an image service", cluster, needsImage.Name(), r.Status, r.Detail)
			}
		}
	})
}

func TestCreatePerClusterProfileOverride(t *testing.T) {
	cfg := testConfig(t, 2, "full")
	cfg.Clusters["p-1"] = config.ClusterOverride{Profile: "minimal"}
	prov := newFakeProvisioner()
	reg := layers.NewRegistry()
	l1 := &recordingLayer{name: "one"}
	if err := reg.Register(l1); err != nil {
		t.Fatal(err)
	}
	client := newTestClient(t, cfg, reg, prov)
	client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }

	if _, err := client.Create(context.Background()); err != nil {
		t.Fatal(err)
	}
	// minimal = no layers: p-1 untouched, p-2 applied.
	if !slices.Equal(l1.appliedNames(), []string{"p-2"}) {
		t.Errorf("applied = %v, want [p-2] only (p-1 is minimal)", l1.appliedNames())
	}
	rec, _, _ := client.store.Record("p-1")
	if rec.Profile != "minimal" || len(rec.Layers) != 0 {
		t.Errorf("p-1 record = %+v, want minimal profile, no layers", rec)
	}
}

func TestCreateFailureNamesClusterAndLayer(t *testing.T) {
	cfg := testConfig(t, 2, "full")
	prov := newFakeProvisioner()
	reg := layers.NewRegistry()
	l1 := &recordingLayer{name: "one", applyErrAt: "p-2"}
	if err := reg.Register(l1); err != nil {
		t.Fatal(err)
	}
	client := newTestClient(t, cfg, reg, prov)
	client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }

	_, err := client.Create(context.Background())
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, substr := range []string{"cluster p-2", "layer one"} {
		if !strings.Contains(err.Error(), substr) {
			t.Errorf("error %q does not mention %q", err, substr)
		}
	}
	if rec, found, _ := client.store.Record("p-1"); !found || rec.Status != state.StatusComplete {
		t.Errorf("p-1 record = (%v, %v), want complete", rec, found)
	}
	if rec, found, _ := client.store.Record("p-2"); !found || rec.Status != state.StatusPending {
		t.Errorf("p-2 record = (%v, %v), want pending (create did not finish)", rec, found)
	}
}

func TestCreateProvisionFailureIncludesStep(t *testing.T) {
	cfg := testConfig(t, 1, "minimal")
	prov := newFakeProvisioner()
	prov.createErr["p-1"] = errors.New("docker exploded")
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)

	_, err := client.Create(context.Background())
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, substr := range []string{"cluster p-1", "provisioning kind cluster", "docker exploded"} {
		if !strings.Contains(err.Error(), substr) {
			t.Errorf("error %q does not mention %q", err, substr)
		}
	}
}

// A bad profile on a later cluster must fail before the first cluster is
// provisioned, not after clusters already exist.
func TestCreateEagerValidation(t *testing.T) {
	t.Run("unknown per-cluster profile", func(t *testing.T) {
		cfg := testConfig(t, 3, "full")
		cfg.Clusters["p-3"] = config.ClusterOverride{Profile: "nope"}
		prov := newFakeProvisioner()
		reg := layers.NewRegistry()
		if err := reg.Register(&recordingLayer{name: "one"}); err != nil {
			t.Fatal(err)
		}
		client := newTestClient(t, cfg, reg, prov)

		_, err := client.Create(context.Background())
		if err == nil {
			t.Fatal("expected an error")
		}
		if !strings.Contains(err.Error(), "p-3") || !strings.Contains(err.Error(), "nope") {
			t.Errorf("error %q must name the cluster and profile", err)
		}
		if len(prov.created) != 0 || len(prov.clusters) != 0 {
			t.Errorf("provisioned = %v, want nothing (validation precedes provisioning)", prov.created)
		}
	})

	t.Run("override of an ungenerated cluster name", func(t *testing.T) {
		cfg := testConfig(t, 2, "minimal")
		cfg.Clusters["p-9"] = config.ClusterOverride{Profile: "minimal"}
		prov := newFakeProvisioner()
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)

		if _, err := client.Create(context.Background()); err == nil {
			t.Fatal("expected ValidateCreate to reject the override")
		}
		if len(prov.created) != 0 {
			t.Errorf("provisioned = %v, want nothing", prov.created)
		}
	})

	// A profile's layer list naming an unknown layer fails create up
	// front, selected or not: a typo in an unselected profile otherwise
	// creates fine and surfaces only on the run that selects it.
	t.Run("unknown layer in a selected profile", func(t *testing.T) {
		cfg := testConfig(t, 1, "typoed")
		cfg.Profiles["typoed"] = config.Profile{Layers: []string{"one", "nope"}}
		prov := newFakeProvisioner()
		reg := layers.NewRegistry()
		if err := reg.Register(&recordingLayer{name: "one"}); err != nil {
			t.Fatal(err)
		}
		client := newTestClient(t, cfg, reg, prov)

		_, err := client.Create(context.Background())
		if err == nil {
			t.Fatal("expected an error")
		}
		if !strings.Contains(err.Error(), "typoed") || !strings.Contains(err.Error(), "nope") {
			t.Errorf("error %q must name the profile and the unknown layer", err)
		}
		if len(prov.created) != 0 {
			t.Errorf("provisioned = %v, want nothing (validation precedes provisioning)", prov.created)
		}
	})

	t.Run("unknown layer in an unselected profile", func(t *testing.T) {
		cfg := testConfig(t, 1, "minimal")
		cfg.Profiles["unselected"] = config.Profile{Layers: []string{"one", "nope"}}
		cfg.Profiles["also-fine"] = config.Profile{Layers: []string{"one"}}
		prov := newFakeProvisioner()
		reg := layers.NewRegistry()
		if err := reg.Register(&recordingLayer{name: "one"}); err != nil {
			t.Fatal(err)
		}
		client := newTestClient(t, cfg, reg, prov)

		_, err := client.Create(context.Background())
		if err == nil {
			t.Fatal("expected the unselected profile's typo to fail create")
		}
		if !strings.Contains(err.Error(), "unselected") || !strings.Contains(err.Error(), "nope") {
			t.Errorf("error %q must name the profile and the unknown layer", err)
		}
		if len(prov.created) != 0 {
			t.Errorf("provisioned = %v, want nothing (validation precedes provisioning)", prov.created)
		}
	})

	// A layers section naming no registered layer is a typo or stale
	// key, never a silently ignored one.
	t.Run("unknown layers section", func(t *testing.T) {
		cfg := testConfig(t, 1, "minimal")
		cfg.Layers["scc-admisson"] = layerSection(t, "watchedNamespaces: [scc-probe]")
		prov := newFakeProvisioner()
		reg := layers.NewRegistry()
		if err := reg.Register(&recordingLayer{name: "one"}); err != nil {
			t.Fatal(err)
		}
		client := newTestClient(t, cfg, reg, prov)

		_, err := client.Create(context.Background())
		if err == nil {
			t.Fatal("expected the unknown section to fail create")
		}
		if !strings.Contains(err.Error(), "scc-admisson") || !strings.Contains(err.Error(), "one") {
			t.Errorf("error %q must name the unknown section and the registered layers", err)
		}
		assertNothingStarted(t, prov, cfg)
	})

	// A selected layer's settings are decoded strictly, with defaults
	// pre-filled, before anything is provisioned — the same decode
	// Apply runs, so a typo'd key no longer fails after the cluster
	// exists.
	t.Run("unknown setting key of a selected layer", func(t *testing.T) {
		cfg := testConfig(t, 1, "full")
		cfg.Layers["olm"] = layerSection(t, "channel: stable")
		prov := newFakeProvisioner()
		client := newTestClient(t, cfg, builtin.NewRegistry(), prov)

		_, err := client.Create(context.Background())
		if err == nil {
			t.Fatal("expected the unknown key to fail create")
		}
		if !strings.Contains(err.Error(), "olm") || !strings.Contains(err.Error(), "channel") {
			t.Errorf("error %q must name the layer and the unknown key", err)
		}
		assertNothingStarted(t, prov, cfg)
	})

	t.Run("invalid setting value of a selected layer", func(t *testing.T) {
		cfg := testConfig(t, 1, "full")
		cfg.Layers["machine-config"] = layerSection(t, "images:\n  operator: quay.io/repo:v1")
		prov := newFakeProvisioner()
		client := newTestClient(t, cfg, builtin.NewRegistry(), prov)

		_, err := client.Create(context.Background())
		if err == nil {
			t.Fatal("expected the floating tag to fail create")
		}
		if !strings.Contains(err.Error(), "machine-config") || !strings.Contains(err.Error(), "digest") {
			t.Errorf("error %q must name the layer and the digest rule", err)
		}
		assertNothingStarted(t, prov, cfg)
	})

	// A layer that takes no settings refuses any section key at plan
	// time — a typo'd or stale knob is an error, never silently
	// ignored; a null section stays the accepted no-op shape.
	t.Run("settings-less layer with a section", func(t *testing.T) {
		cfg := testConfig(t, 1, "nl")
		cfg.Profiles["nl"] = config.Profile{Layers: []string{"node-labels"}}
		cfg.Layers["node-labels"] = layerSection(t, "anything: 1")
		prov := newFakeProvisioner()
		client := newTestClient(t, cfg, builtin.NewRegistry(), prov)

		_, err := client.Create(context.Background())
		if err == nil {
			t.Fatal("expected the section to fail create")
		}
		if !strings.Contains(err.Error(), "node-labels") || !strings.Contains(err.Error(), "anything") {
			t.Errorf("error %q must name the layer and the unknown key", err)
		}
		assertNothingStarted(t, prov, cfg)
	})

	t.Run("null section of a settings-less layer is accepted", func(t *testing.T) {
		cfg := testConfig(t, 1, "nl")
		cfg.Profiles["nl"] = config.Profile{Layers: []string{"node-labels"}}
		cfg.Layers["node-labels"] = layerSection(t, "null")
		client := newTestClient(t, cfg, builtin.NewRegistry(), newFakeProvisioner())

		if _, err := client.planClusters(); err != nil {
			t.Fatalf("expected the null section to plan fine: %v", err)
		}
	})

	// A composition missing a prerequisite is refused naming the
	// missing layer; kind-ocp never adds it silently.
	t.Run("missing prerequisite names the missing layer", func(t *testing.T) {
		cfg := testConfig(t, 1, "mo")
		cfg.Profiles["mo"] = config.Profile{Layers: []string{"monitoring"}}
		prov := newFakeProvisioner()
		client := newTestClient(t, cfg, builtin.NewRegistry(), prov)

		_, err := client.Create(context.Background())
		if err == nil {
			t.Fatal("expected the composition to fail create")
		}
		if !strings.Contains(err.Error(), "monitoring") || !strings.Contains(err.Error(), "olm") {
			t.Errorf("error %q must name the layer and the missing prerequisite", err)
		}
		assertNothingStarted(t, prov, cfg)
	})

	// The review asked to verify olm→node-labels: OLM schedules
	// without the master label (the olm-only integration profile
	// proves it live), so the composition stays valid and the
	// dependency is builtin.go's ordering note only.
	t.Run("olm plans without node-labels", func(t *testing.T) {
		cfg := testConfig(t, 1, "olmonly")
		cfg.Profiles["olmonly"] = config.Profile{Layers: []string{"olm"}}
		client := newTestClient(t, cfg, builtin.NewRegistry(), newFakeProvisioner())

		if _, err := client.planClusters(); err != nil {
			t.Fatalf("expected [olm] to plan: %v", err)
		}
	})

	// An explicitly selected OLM version is reproducible or refused:
	// the override must carry reviewed digests for both release
	// manifests, and digest settings beside the default version are a
	// mistake. Both fail create at plan time, before anything is
	// provisioned.
	t.Run("olm version override without digests", func(t *testing.T) {
		cfg := testConfig(t, 1, "full")
		cfg.Layers["olm"] = layerSection(t, "version: v0.47.0")
		prov := newFakeProvisioner()
		client := newTestClient(t, cfg, builtin.NewRegistry(), prov)

		_, err := client.Create(context.Background())
		if err == nil {
			t.Fatal("expected the missing digests to fail create")
		}
		if !strings.Contains(err.Error(), "crdManifestsDigest") || !strings.Contains(err.Error(), "olmManifestsDigest") {
			t.Errorf("error %q must name both digest settings", err)
		}
		assertNothingStarted(t, prov, cfg)
	})

	t.Run("olm digest settings beside the default version", func(t *testing.T) {
		cfg := testConfig(t, 1, "full")
		cfg.Layers["olm"] = layerSection(t, "version: "+olm.DefaultVersion+"\ncrdManifestsDigest: "+strings.Repeat("a", 64)+"\nolmManifestsDigest: "+strings.Repeat("b", 64))
		prov := newFakeProvisioner()
		client := newTestClient(t, cfg, builtin.NewRegistry(), prov)

		_, err := client.Create(context.Background())
		if err == nil {
			t.Fatal("expected the digest settings to fail create")
		}
		if !strings.Contains(err.Error(), "only valid with a non-default version") {
			t.Errorf("error %q must name the only-valid-with-override rule", err)
		}
		assertNothingStarted(t, prov, cfg)
	})

	// The valid override plans: a reviewed override is supported, not
	// merely refused — this guards against false rejections.
	t.Run("olm override with both digests plans", func(t *testing.T) {
		cfg := testConfig(t, 1, "full")
		cfg.Layers["olm"] = layerSection(t, "version: v0.47.0\ncrdManifestsDigest: "+strings.Repeat("a", 64)+"\nolmManifestsDigest: "+strings.Repeat("b", 64))
		client := newTestClient(t, cfg, builtin.NewRegistry(), newFakeProvisioner())

		if _, err := client.planClusters(); err != nil {
			t.Fatalf("expected the override to plan: %v", err)
		}
	})
}

// TestPlanFullProfileValidates guards the plan-time validation against
// false rejections: the full profile — every builtin layer with its
// prerequisites present — plans with realistic settings sections. A
// typo'd prerequisite name would fail here.
func TestPlanFullProfileValidates(t *testing.T) {
	cfg := testConfig(t, 2, "full")
	cfg.Layers["route-shim"] = layerSection(t, "watchedNamespaces: [stackrox]")
	cfg.Layers["scc-admission"] = layerSection(t, "watchedNamespaces: [scc-probe, openshift-service-ca]\nrunAsUser: 1001")
	client := newTestClient(t, cfg, builtin.NewRegistry(), newFakeProvisioner())

	plans, err := client.planClusters()
	if err != nil {
		t.Fatalf("full profile must plan: %v", err)
	}
	registered := builtin.NewRegistry().Names()
	if len(plans) != 2 {
		t.Fatalf("planned %d clusters, want 2", len(plans))
	}
	for _, plan := range plans {
		if !slices.Equal(plan.layerNames, registered) {
			t.Errorf("cluster %s planned layers %v, want %v", plan.name, plan.layerNames, registered)
		}
	}
}

// layerSection decodes one YAML section body into the node shape the
// config file's decoder stores under Config.Layers.
func layerSection(t *testing.T, body string) yaml.Node {
	t.Helper()
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("decoding layer section %q: %v", body, err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 {
		t.Fatalf("layer section %q must decode to one document", body)
	}
	return *doc.Content[0]
}

// assertNothingStarted asserts create refused before anything ran: no
// provisioner call, no state tree.
func assertNothingStarted(t *testing.T, prov *fakeProvisioner, cfg *config.Config) {
	t.Helper()
	if len(prov.created) != 0 {
		t.Errorf("provisioned = %v, want nothing (validation precedes provisioning)", prov.created)
	}
	if _, err := os.Stat(filepath.Join(cfg.StateRoot, cfg.Prefix)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("state tree created or unreadable: %v", err)
	}
}

func TestCreateReusesMatchingRecord(t *testing.T) {
	cfg := testConfig(t, 1, "minimal")
	prov := newFakeProvisioner("p-1") // already exists
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)
	client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
	createdAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	if err := client.store.WriteRecord(state.Record{
		Name:                    "p-1",
		Context:                 "kind-p-1",
		Profile:                 "minimal",
		KindNodeImage:           config.DefaultKindNodeImage,
		Status:                  state.StatusComplete,
		CreatedAt:               createdAt,
		InstanceID:              testInstanceID, // bound to the live cluster
		ControlPlaneContainerID: fakeControlPlaneID("p-1"),
	}); err != nil {
		t.Fatal(err)
	}

	records, err := client.Create(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(prov.created) != 0 {
		t.Errorf("created = %v, want none (cluster exists)", prov.created)
	}
	if !slices.Equal(prov.exported, []string{"p-1"}) {
		t.Errorf("exported = %v, want kubeconfig re-export for p-1", prov.exported)
	}
	if records[0].Name != "p-1" || records[0].Status != state.StatusComplete {
		t.Errorf("record = %+v, want complete p-1", records[0])
	}
	if !records[0].CreatedAt.Equal(createdAt) {
		t.Errorf("createdAt = %v, want the original %v preserved on reuse", records[0].CreatedAt, createdAt)
	}
	if records[0].InstanceID != testInstanceID {
		t.Errorf("instanceID = %q, want the preserved binding %q", records[0].InstanceID, testInstanceID)
	}
	rec, found, err := client.store.Record("p-1")
	if err != nil || !found {
		t.Fatalf("record = (%v, %v, %v)", rec, found, err)
	}
	if rec.ControlPlaneContainerID != fakeControlPlaneID("p-1") {
		t.Errorf("controlPlaneContainerID = %q, want the preserved binding %q",
			rec.ControlPlaneContainerID, fakeControlPlaneID("p-1"))
	}
	// The reuse path rewrites the creator version with the converging
	// run's: a reuse re-applies the layers, so the cluster's
	// composition is that run's (the plan's D3 wording).
	if rec.CreatorVersion != version.Version() {
		t.Errorf("creatorVersion = %q, want the converging run's version %q", rec.CreatorVersion, version.Version())
	}
}

// Create binds the record to both of the cluster's identities: the
// instance UID and the control-plane container the runtime reports —
// delete's proof compares the second because the candidate's exported
// kubeconfig names an endpoint and a CA that came from the candidate.
func TestCreateBindsTheControlPlaneContainer(t *testing.T) {
	t.Run("a fresh create records both identities", func(t *testing.T) {
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner()
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }

		if _, err := client.Create(context.Background()); err != nil {
			t.Fatalf("create: %v", err)
		}
		rec, found, err := client.store.Record("p-1")
		if err != nil || !found {
			t.Fatalf("record = (%v, %v, %v)", rec, found, err)
		}
		if rec.InstanceID != testInstanceID {
			t.Errorf("instanceID = %q, want %q", rec.InstanceID, testInstanceID)
		}
		if rec.ControlPlaneContainerID != fakeControlPlaneID("p-1") {
			t.Errorf("controlPlaneContainerID = %q, want the provider's identity %q",
				rec.ControlPlaneContainerID, fakeControlPlaneID("p-1"))
		}
	})

	t.Run("a reconcile refuses to re-bind a record that predates the binding", func(t *testing.T) {
		// The migration path the binding first shipped with — re-run
		// create to gain it — is closed: the reuse check reads the
		// instance ID through the kubeconfig the live cluster exported,
		// so a matching ID is data the candidate served, not proof of
		// the container behind the name. The refusal names the
		// confirm-context step and the recovery; the record keeps its
		// instance binding and stays without a container binding.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1") // already exists
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		if err := client.store.WriteRecord(state.Record{
			Name:          "p-1",
			Context:       "kind-p-1",
			Profile:       "minimal",
			KindNodeImage: config.DefaultKindNodeImage,
			Status:        state.StatusComplete,
			InstanceID:    testInstanceID, // bound; the container binding is missing
		}); err != nil {
			t.Fatal(err)
		}

		_, err := client.Create(context.Background())
		if err == nil || !strings.Contains(err.Error(), "predates the binding") {
			t.Fatalf("reconcile over a pre-binding record = %v, want the refusal", err)
		}
		for _, want := range []string{"DOCKER_HOST", "docker context", "--recover"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q must name %q", err, want)
			}
		}
		if len(prov.deleted) != 0 {
			t.Errorf("delete = %v, want nothing (the refusal never removes the cluster)", prov.deleted)
		}
		rec, found, rerr := client.store.Record("p-1")
		if rerr != nil || !found {
			t.Fatalf("record = (%v, %v, %v)", rec, found, rerr)
		}
		if rec.InstanceID != testInstanceID || rec.ControlPlaneContainerID != "" {
			t.Errorf("record = %+v; the refusal must keep the instance binding and leave the container binding unestablished", rec)
		}
	})

	t.Run("reuse over a foreign container keeps the recorded binding and still refuses plain delete", func(t *testing.T) {
		// The wrong-object shape on the create side: the live cluster
		// serves the recorded instance UID — the reuse check reads the
		// ID through the kubeconfig the provider's reconcile just
		// exported from that same cluster — but its control-plane
		// container is not the one the record is bound to. The reuse
		// must refuse before any layer runs, keep the recorded binding
		// untouched, and leave plain delete refusing: a re-bound record
		// would have authorized deleting the foreign candidate.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		prov.controlPlaneIDs["p-1"] = "container-foreign"
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		if err := client.store.WriteRecord(state.Record{
			Name:                    "p-1",
			Context:                 "kind-p-1",
			Profile:                 "minimal",
			KindNodeImage:           config.DefaultKindNodeImage,
			Status:                  state.StatusComplete,
			InstanceID:              testInstanceID,
			ControlPlaneContainerID: "container-recorded",
		}); err != nil {
			t.Fatal(err)
		}

		_, err := client.Create(context.Background())
		if err == nil || !strings.Contains(err.Error(), "the control-plane container of p-1 is not the one its record is bound to") {
			t.Fatalf("reuse over a foreign container = %v, want the binding refusal", err)
		}
		for _, want := range []string{"DOCKER_HOST", "docker context", "--recover"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q must name %q", err, want)
			}
		}
		if len(prov.deleted) != 0 {
			t.Errorf("delete = %v, want nothing (the refusal never removes the cluster)", prov.deleted)
		}
		rec, found, rerr := client.store.Record("p-1")
		if rerr != nil || !found {
			t.Fatalf("record = (%v, %v, %v)", rec, found, rerr)
		}
		if rec.InstanceID != testInstanceID || rec.ControlPlaneContainerID != "container-recorded" {
			t.Errorf("record = %+v; the refusal must leave the original binding unchanged", rec)
		}

		// The preserved binding is what plain delete compares: the
		// foreign candidate still refuses where a re-bound record
		// would have proven it.
		client.proofClientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		_, derr := client.Delete(context.Background())
		if derr == nil || !errors.Is(derr, ErrUnproven) {
			t.Fatalf("plain Delete after the refused reuse = %v, want the unproven refusal", derr)
		}
		if !strings.Contains(derr.Error(), "control-plane container does not match") {
			t.Errorf("error %q must name the container mismatch", derr)
		}
		if !prov.clusters["p-1"] {
			t.Error("the foreign candidate must survive the refused delete")
		}
	})
}

// TestUnprovenCandidatesNeverTouchTheRecordedCache pins the wrong-context
// chain the review's P1 closed. The candidate the selected daemon lists
// under a recorded cluster's name is foreign: until this pass, create's
// reconcile and verify exported that candidate's kubeconfig straight into
// the recorded cluster's cache before any identity check ran, so once the
// candidate disappeared, the empty-daemon cleanup read its dead endpoint
// as "genuinely gone" and erased the records of the cluster that still
// answers elsewhere. The candidate's kubeconfig is now staged outside the
// tree and published only after the record's identity checks approve it,
// so a refusal leaves the original cache and record untouched — and the
// subsequent plain delete over the now-empty daemon still refuses,
// because the untouched cache still names a live endpoint. The guard's
// record-less arm joins the family: a cache can sit at a generated name
// with no record beside it (the kubeconfig command exports one for a
// cluster it does not manage), and its refusal must leave that cache
// untouched too.
func TestUnprovenCandidatesNeverTouchTheRecordedCache(t *testing.T) {
	// seedRecordedCluster builds the wrong-context starting state: a
	// complete record bound to identities this daemon's candidate does
	// not carry, and a cached kubeconfig naming a live endpoint — the
	// original cluster's, reachable under another daemon or context.
	// The daemon's own clusters are the variadic argument: the
	// same-named foreign candidate for the reuse-side shapes, none at
	// all for the empty-daemon ones.
	seedRecordedCluster := func(t *testing.T, daemon ...string) (*Client, *fakeProvisioner, []byte) {
		t.Helper()
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner(daemon...)
		prov.controlPlaneIDs["p-1"] = "container-foreign"
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		api := liveEndpoint(t, http.StatusOK, "<html>not a kubernetes response</html>")
		if err := client.store.WriteRecord(state.Record{
			Name:                    "p-1",
			Context:                 "kind-p-1",
			Profile:                 "minimal",
			KindNodeImage:           config.DefaultKindNodeImage,
			Status:                  state.StatusComplete,
			InstanceID:              testInstanceID,
			ControlPlaneContainerID: "container-recorded",
		}); err != nil {
			t.Fatal(err)
		}
		original := []byte(kubeconfigForServer(api.URL))
		if err := os.WriteFile(filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig"), original, 0o600); err != nil {
			t.Fatal(err)
		}
		return client, prov, original
	}
	// assertCacheUntouched fails the test unless the cache still holds
	// the original bytes.
	assertCacheUntouched := func(t *testing.T, client *Client, original []byte) {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig"))
		if err != nil {
			t.Fatalf("reading the cached kubeconfig: %v", err)
		}
		if !bytes.Equal(b, original) {
			t.Errorf("cached kubeconfig = %q, want the original %q unchanged by the refusal", b, original)
		}
	}
	// assertRecordUntouched fails the test unless the record is still
	// the complete record the seed wrote.
	assertRecordUntouched := func(t *testing.T, client *Client) {
		t.Helper()
		rec, found, err := client.store.Record("p-1")
		if err != nil || !found {
			t.Fatalf("record = (%v, %v, %v)", rec, found, err)
		}
		if rec.Name != "p-1" || rec.Profile != "minimal" || rec.Status != state.StatusComplete ||
			rec.InstanceID != testInstanceID || rec.ControlPlaneContainerID != "container-recorded" {
			t.Errorf("record = %+v; the refusal must leave the original record unchanged", rec)
		}
	}
	// assertEmptyDaemonDeleteStillRefuses removes the foreign candidate
	// from the daemon — the candidate's disappearance is what turned the
	// overwritten cache into the records' death sentence — and asserts
	// the plain delete refuses against the still-answering original.
	assertEmptyDaemonDeleteStillRefuses := func(t *testing.T, client *Client, prov *fakeProvisioner) {
		t.Helper()
		prov.mu.Lock()
		delete(prov.clusters, "p-1")
		prov.mu.Unlock()

		deleted, err := client.Delete(context.Background())
		if err == nil {
			t.Fatal("plain Delete over an empty daemon with an answering record succeeded; want the wrong-context refusal")
		}
		if errors.Is(err, ErrUnproven) {
			t.Errorf("error %v wraps ErrUnproven; the empty-daemon refusal is a plain error", err)
		}
		if !strings.Contains(err.Error(), "the kubeconfig cached for p-1 still answers") || !strings.Contains(err.Error(), "p-1") {
			t.Errorf("error %q must name the answering record", err)
		}
		if len(deleted) != 0 {
			t.Errorf("deleted = %v, want nothing", deleted)
		}
		if _, serr := os.Stat(client.StateRoot()); serr != nil {
			t.Errorf("the state tree must survive the refusal: %v", serr)
		}
	}

	t.Run("a refused create keeps cache and record; the empty-daemon delete still refuses", func(t *testing.T) {
		// The candidate serves the recorded instance UID — data it can
		// serve, since the reuse check reads it through the kubeconfig
		// the provider just staged from that candidate — but its
		// control-plane container is not the recorded one, and the
		// refusal fires at the bind step, after the pending record
		// would previously have been written.
		client, prov, original := seedRecordedCluster(t, "p-1")

		_, err := client.Create(context.Background())
		if err == nil || !strings.Contains(err.Error(), "the control-plane container of p-1 is not the one its record is bound to") {
			t.Fatalf("create over the foreign candidate = %v, want the binding refusal", err)
		}
		assertCacheUntouched(t, client, original)
		assertRecordUntouched(t, client)
		assertEmptyDaemonDeleteStillRefuses(t, client, prov)
	})

	t.Run("a refused fresh create over an empty daemon keeps cache and record; the empty-daemon delete still refuses", func(t *testing.T) {
		// The wrong-daemon shape on the fresh path: the selected
		// daemon lists no cluster with the name — the provider would
		// report a fresh create — while the record's cache names a
		// live endpoint on another daemon. The fresh path would
		// replace the record at its pending write and the cache at
		// its identity-checked publish, and once the new cluster
		// disappeared the empty-daemon delete would read the
		// replacement cache as genuinely gone and erase the tree
		// while the original endpoint still answered. The guard
		// refuses before anything is provisioned.
		client, prov, original := seedRecordedCluster(t)

		_, err := client.Create(context.Background())
		if err == nil ||
			!strings.Contains(err.Error(), "refusing to create p-1") ||
			!strings.Contains(err.Error(), "still answers through its state kubeconfig") {
			t.Fatalf("create over an empty daemon with an answering record = %v, want the wrong-context refusal", err)
		}
		if errors.Is(err, ErrUnproven) {
			t.Errorf("error %v wraps ErrUnproven; the fresh-create refusal is a plain error", err)
		}
		prov.mu.Lock()
		created := slices.Clone(prov.created)
		prov.mu.Unlock()
		if len(created) != 0 {
			t.Errorf("the refusal must provision nothing; created = %v", created)
		}
		assertCacheUntouched(t, client, original)
		assertRecordUntouched(t, client)
		assertEmptyDaemonDeleteStillRefuses(t, client, prov)
	})

	t.Run("a refused fresh create over an answering record-less cache keeps the cache and writes no record", func(t *testing.T) {
		// The guard's record-less arm: the kubeconfig command can
		// export a cache for a cluster kind-ocp does not manage, and
		// that cluster can live on another daemon while this one lists
		// nothing. A fresh create here would displace the exported
		// kubeconfig at its identity-checked publish — losing the
		// operator's credential for the cluster that still answers —
		// so the guard refuses before anything is provisioned, and
		// with no record beside the cache the refusal is all that
		// stands between the two.
		api := liveEndpoint(t, http.StatusOK, "<html>unmanaged cluster</html>")
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner()
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		cachePath, err := client.store.KubeconfigPath("p-1")
		if err != nil {
			t.Fatal(err)
		}
		original := []byte(kubeconfigForServer(api.URL))
		if err := os.WriteFile(cachePath, original, 0o600); err != nil {
			t.Fatal(err)
		}

		_, err = client.Create(context.Background())
		if err == nil ||
			!strings.Contains(err.Error(), "refusing to create p-1") ||
			!strings.Contains(err.Error(), "a cached kubeconfig in state still answers") {
			t.Fatalf("create over an answering record-less cache = %v, want the wrong-context refusal", err)
		}
		if errors.Is(err, ErrUnproven) {
			t.Errorf("error %v wraps ErrUnproven; the fresh-create refusal is a plain error", err)
		}
		prov.mu.Lock()
		created := slices.Clone(prov.created)
		prov.mu.Unlock()
		if len(created) != 0 {
			t.Errorf("the refusal must provision nothing; created = %v", created)
		}
		b, rerr := os.ReadFile(cachePath)
		if rerr != nil {
			t.Fatalf("reading the cached kubeconfig: %v", rerr)
		}
		if !bytes.Equal(b, original) {
			t.Errorf("cached kubeconfig = %q, want the original %q unchanged by the refusal", b, original)
		}
		if rec, found, recErr := client.store.Record("p-1"); recErr != nil || found {
			t.Errorf("record = (%+v, found %v, %v); the refusal must leave no record behind", rec, found, recErr)
		}
	})

	t.Run("a genuinely-gone record over an empty daemon re-creates", func(t *testing.T) {
		// The guard must not block the legitimately-gone re-create:
		// the recorded endpoint answers nowhere — not on this daemon,
		// not on another — so the fresh path converges, binds the new
		// cluster, and replaces the dead cache with the new cluster's
		// export. This is the re-create after an out-of-band removal
		// that left the records behind.
		client, _, _ := seedRecordedCluster(t)
		dead := kubeconfigForServer(closedPort(t))
		cachePath := filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig")
		if err := os.WriteFile(cachePath, []byte(dead), 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := client.Create(context.Background()); err != nil {
			t.Fatalf("create over a genuinely-gone record = %v, want the fresh create to converge", err)
		}
		rec, found, err := client.store.Record("p-1")
		if err != nil || !found {
			t.Fatalf("record = (%v, %v, %v)", rec, found, err)
		}
		if rec.Status != state.StatusComplete || rec.InstanceID != testInstanceID || rec.ControlPlaneContainerID != fakeControlPlaneID("p-1") {
			t.Errorf("record = %+v; the fresh create must bind the new cluster", rec)
		}
		b, err := os.ReadFile(cachePath)
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != fakeKindKubeconfig {
			t.Errorf("cached kubeconfig = %q, want the new cluster's export replacing the dead cache", b)
		}
	})

	t.Run("a failed verify keeps cache and record; the empty-daemon delete still refuses", func(t *testing.T) {
		// Verify's identity check reads the staged kubeconfig and finds
		// a different instance than the record: the instance-id check
		// FAILs and stops the run before anything publishes.
		client, prov, original := seedRecordedCluster(t, "p-1")
		client.clientset = func(string) (kubernetes.Interface, error) {
			return clientsetFor("uid-foreign-instance", corev1.ConditionTrue), nil
		}

		results, err := client.Verify(context.Background(), nil)
		if err != nil {
			t.Fatalf("verify: %v", err)
		}
		var instanceFails int
		for _, r := range results {
			if r.Check == "instance-id" && r.Status == StatusFail {
				instanceFails++
			}
		}
		if instanceFails != 1 {
			t.Errorf("instance-id FAIL count = %d, want 1 (results: %v)", instanceFails, results)
		}
		assertCacheUntouched(t, client, original)
		assertRecordUntouched(t, client)
		assertEmptyDaemonDeleteStillRefuses(t, client, prov)
	})

	t.Run("a verify with a matching UID but a foreign container keeps cache and record; the empty-daemon delete still refuses", func(t *testing.T) {
		// The wrong-object shape on the verify side: the candidate
		// serves the recorded instance UID — a same-named cluster
		// restored from the same Kubernetes data can — but its
		// control-plane container is not the one the record is bound
		// to. The UID alone bound nothing to the Docker objects, so
		// the container check FAILs and stops the run before the
		// staged kubeconfig can replace the cache.
		client, prov, original := seedRecordedCluster(t, "p-1")
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		// Differing creator/verifier versions, yet the record is bound
		// to a container this cluster does not run: no skew row.
		rec, _, rerr := client.store.Record("p-1")
		if rerr != nil {
			t.Fatal(rerr)
		}
		rec.CreatorVersion = "v0.0.0-creator"
		if werr := client.store.WriteRecord(rec); werr != nil {
			t.Fatal(werr)
		}
		client.verifierVersion = "v0.0.0-verifier"

		results, err := client.Verify(context.Background(), nil)
		if err != nil {
			t.Fatalf("verify: %v", err)
		}
		var containerFails int
		for _, r := range results {
			if r.Check == "control-plane-container" && r.Status == StatusFail {
				containerFails++
				for _, want := range []string{"not the one its record is bound to", "DOCKER_HOST", "docker context", "left untouched"} {
					if !strings.Contains(r.Detail, want) {
						t.Errorf("detail %q must name %q", r.Detail, want)
					}
				}
			}
			if r.Check == "version-skew" {
				t.Errorf("version-skew row (%s): the record describes a different cluster, skew must not be reported", r.Detail)
			}
			if r.Check == "instance-id" && r.Status == StatusFail {
				t.Errorf("instance-id FAIL (%s): the UID the candidate served matched the record", r.Detail)
			}
		}
		if containerFails != 1 {
			t.Errorf("control-plane-container FAIL count = %d, want 1 (results: %v)", containerFails, results)
		}
		assertCacheUntouched(t, client, original)
		assertRecordUntouched(t, client)
		assertEmptyDaemonDeleteStillRefuses(t, client, prov)
	})

	t.Run("a legacy record with a matching UID keeps the cache; the empty-daemon delete still refuses", func(t *testing.T) {
		// The record predates the container binding, so the UID check
		// is the only identity check — and a same-named cluster
		// restored from the same Kubernetes data can pass it, serving
		// the recorded UID under a different container. The UID match
		// is a check, not authorization to publish: the original cache
		// must survive verify, because it names the live endpoint the
		// empty-daemon delete probe reads — replacing it with the
		// restore's endpoint would let that later delete read the
		// original cluster as genuinely gone once the restore
		// disappears.
		client, prov, original := seedRecordedCluster(t, "p-1")
		rec, found, err := client.store.Record("p-1")
		if err != nil || !found {
			t.Fatalf("record = (%v, %v, %v)", rec, found, err)
		}
		rec.ControlPlaneContainerID = "" // the record predates the binding
		if err := client.store.WriteRecord(rec); err != nil {
			t.Fatal(err)
		}

		results, err := client.Verify(context.Background(), nil)
		if err != nil {
			t.Fatalf("verify: %v", err)
		}
		var instanceFails, containerResults int
		for _, r := range results {
			if r.Check == "instance-id" && r.Status == StatusFail {
				instanceFails++
			}
			if r.Check == "control-plane-container" {
				containerResults++
			}
		}
		if instanceFails != 0 {
			t.Errorf("instance-id FAIL count = %d, want 0 (the candidate served the recorded UID)", instanceFails)
		}
		if containerResults != 0 {
			t.Errorf("control-plane-container result count = %d, want 0 (a legacy record carries no container check)", containerResults)
		}
		assertCacheUntouched(t, client, original)
		rec, _, err = client.store.Record("p-1")
		if err != nil || rec.ControlPlaneContainerID != "" || rec.InstanceID != testInstanceID || rec.Status != state.StatusComplete {
			t.Errorf("record = (%+v, %v); the verify must leave the legacy record unchanged", rec, err)
		}
		assertEmptyDaemonDeleteStillRefuses(t, client, prov)
	})

	t.Run("a legacy record with no cache publishes the staged kubeconfig", func(t *testing.T) {
		// The other branch of the legacy carve-out: publishing where
		// no cache exists displaces nothing, and it keeps verify's
		// layers and the cross-cluster check reading a kubeconfig at
		// all.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		prov.exportContent = fakeKindKubeconfig
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		if err := client.store.WriteRecord(state.Record{
			Name:          "p-1",
			Context:       "kind-p-1",
			Profile:       "minimal",
			KindNodeImage: config.DefaultKindNodeImage,
			Status:        state.StatusComplete,
			InstanceID:    testInstanceID,
		}); err != nil {
			t.Fatal(err)
		}
		cache := filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig")
		if _, serr := os.Stat(cache); !os.IsNotExist(serr) {
			t.Fatalf("precondition: no cached kubeconfig, got %v", serr)
		}

		if _, err := client.Verify(context.Background(), nil); err != nil {
			t.Fatalf("verify: %v", err)
		}
		b, err := os.ReadFile(cache)
		if err != nil {
			t.Fatalf("the legacy verify with no cache must publish the staged kubeconfig: %v", err)
		}
		if string(b) != fakeKindKubeconfig {
			t.Errorf("cached kubeconfig = %q, want the staged export %q", b, fakeKindKubeconfig)
		}
	})

	t.Run("a refused kubeconfig re-export keeps the cache absent", func(t *testing.T) {
		// The kubeconfig command's re-export branch is the third writer
		// of the cache: a bound record whose live container does not
		// match refuses instead of caching the foreign candidate's
		// kubeconfig over the recorded cluster's protection.
		client, prov, _ := seedRecordedCluster(t, "p-1")
		cache := filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig")
		if err := os.Remove(cache); err != nil {
			t.Fatal(err)
		}

		_, err := client.Kubeconfig(context.Background(), "p-1")
		if err == nil || !strings.Contains(err.Error(), "refusing to re-export") {
			t.Fatalf("Kubeconfig over the foreign candidate = %v, want the refusal", err)
		}
		for _, want := range []string{"DOCKER_HOST", "docker context", "left untouched"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q must name %q", err, want)
			}
		}
		if _, serr := os.Stat(cache); !os.IsNotExist(serr) {
			t.Errorf("the refusal must leave no cached kubeconfig behind: %v", serr)
		}
		if !prov.clusters["p-1"] {
			t.Error("the foreign candidate must survive the refusal")
		}
	})

	t.Run("a matching reuse publishes the staged kubeconfig into the cache", func(t *testing.T) {
		// The positive control: staging must not break the reconcile's
		// purpose — a reuse that proves out refreshes (or creates) the
		// cache from the staged bytes.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		if err := client.store.WriteRecord(state.Record{
			Name:                    "p-1",
			Context:                 "kind-p-1",
			Profile:                 "minimal",
			KindNodeImage:           config.DefaultKindNodeImage,
			Status:                  state.StatusComplete,
			InstanceID:              testInstanceID,
			ControlPlaneContainerID: fakeControlPlaneID("p-1"),
		}); err != nil {
			t.Fatal(err)
		}
		cache := filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig")
		if _, serr := os.Stat(cache); !os.IsNotExist(serr) {
			t.Fatalf("precondition: no cached kubeconfig, got %v", serr)
		}

		if _, err := client.Create(context.Background()); err != nil {
			t.Fatalf("create over the matching cluster: %v", err)
		}
		b, err := os.ReadFile(cache)
		if err != nil {
			t.Fatalf("the successful reuse must publish the staged kubeconfig: %v", err)
		}
		if string(b) != fakeKindKubeconfig {
			t.Errorf("cached kubeconfig = %q, want the staged export %q", b, fakeKindKubeconfig)
		}
		if info, serr := os.Stat(cache); serr != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("cache mode = %v (%v), want 0600", info.Mode().Perm(), serr)
		}
	})

	t.Run("a matching verify publishes the staged kubeconfig into the cache", func(t *testing.T) {
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		prov.exportContent = fakeKindKubeconfig
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		if err := client.store.WriteRecord(state.Record{
			Name:                    "p-1",
			Context:                 "kind-p-1",
			Profile:                 "minimal",
			KindNodeImage:           config.DefaultKindNodeImage,
			Status:                  state.StatusComplete,
			InstanceID:              testInstanceID,
			ControlPlaneContainerID: fakeControlPlaneID("p-1"),
		}); err != nil {
			t.Fatal(err)
		}
		cache := filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig")
		if _, serr := os.Stat(cache); !os.IsNotExist(serr) {
			t.Fatalf("precondition: no cached kubeconfig, got %v", serr)
		}

		results, err := client.Verify(context.Background(), nil)
		if err != nil {
			t.Fatalf("verify: %v", err)
		}
		for _, r := range results {
			if r.Status == StatusFail {
				t.Errorf("check %s = %s (%s), want no FAIL for the matching cluster", r.Check, r.Status, r.Detail)
			}
		}
		b, err := os.ReadFile(cache)
		if err != nil {
			t.Fatalf("a verified cluster's staged kubeconfig must be published: %v", err)
		}
		if string(b) != fakeKindKubeconfig {
			t.Errorf("cached kubeconfig = %q, want the staged export %q", b, fakeKindKubeconfig)
		}
	})
}

func TestCreateRejectsIncompatibleReuse(t *testing.T) {
	seed := func(t *testing.T, client *Client, rec state.Record) {
		t.Helper()
		if err := client.store.WriteRecord(rec); err != nil {
			t.Fatal(err)
		}
	}
	baseRecord := state.Record{
		Name:          "p-1",
		Context:       "kind-p-1",
		Profile:       "full",
		Layers:        []string{"one"},
		KindNodeImage: config.DefaultKindNodeImage,
		Status:        state.StatusComplete,
	}

	t.Run("no record", func(t *testing.T) {
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		_, err := client.Create(context.Background())
		if err == nil || !strings.Contains(err.Error(), "not managed by kind-ocp") {
			t.Fatalf("error = %v, want an unmanaged-reuse rejection", err)
		}
		if len(prov.deleted) != 0 {
			t.Errorf("delete = %v, want nothing (cluster kept for debugging)", prov.deleted)
		}
	})

	t.Run("node image mismatch", func(t *testing.T) {
		cfg := testConfig(t, 1, "full")
		prov := newFakeProvisioner("p-1")
		reg := layers.NewRegistry()
		if err := reg.Register(&recordingLayer{name: "one"}); err != nil {
			t.Fatal(err)
		}
		client := newTestClient(t, cfg, reg, prov)
		rec := baseRecord
		rec.KindNodeImage = "kindest/node:other"
		seed(t, client, rec)
		_, err := client.Create(context.Background())
		if err == nil || !strings.Contains(err.Error(), "delete and re-create") {
			t.Fatalf("error = %v, want an image-mismatch rejection", err)
		}
	})

	t.Run("profile mismatch", func(t *testing.T) {
		cfg := testConfig(t, 1, "minimal") // record says full
		prov := newFakeProvisioner("p-1")
		reg := layers.NewRegistry()
		if err := reg.Register(&recordingLayer{name: "one"}); err != nil {
			t.Fatal(err)
		}
		client := newTestClient(t, cfg, reg, prov)
		seed(t, client, baseRecord)
		_, err := client.Create(context.Background())
		if err == nil || !strings.Contains(err.Error(), "delete and re-create") {
			t.Fatalf("error = %v, want a profile-mismatch rejection", err)
		}
		if len(prov.deleted) != 0 {
			t.Errorf("delete = %v, want nothing (mismatch never removes layers)", prov.deleted)
		}
	})

	// Worker nodes cannot be added to or removed from an existing
	// cluster: the shape is create-only, like the node image.
	t.Run("workers mismatch", func(t *testing.T) {
		cfg := testConfig(t, 1, "minimal")
		cfg.Clusters["p-1"] = config.ClusterOverride{Workers: 1}
		prov := newFakeProvisioner("p-1")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		rec := baseRecord
		rec.Profile = "minimal"
		rec.Workers = 0
		rec.InstanceID = testInstanceID
		seed(t, client, rec)
		_, err := client.Create(context.Background())
		if err == nil || !strings.Contains(err.Error(), "0 worker node(s), requested 1") ||
			!strings.Contains(err.Error(), "delete and re-create") {
			t.Fatalf("error = %v, want a workers-mismatch rejection naming both counts", err)
		}
		if len(prov.deleted) != 0 {
			t.Errorf("delete = %v, want nothing (mismatch never removes clusters)", prov.deleted)
		}
	})
}

// A readiness timeout leaves the cluster in place for debugging and the
// record pending and unbound. An unbound record is never adopted: the
// retry is rejected pointing at delete-and-recreate, and delete recovers.
func TestCreateReadinessTimeoutKeepsCluster(t *testing.T) {
	cfg := testConfig(t, 1, "minimal")
	cfg.Timeouts.NodeReady = 100 * time.Millisecond
	prov := newFakeProvisioner()
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)
	client.clientset = func(string) (kubernetes.Interface, error) { return notReadyClientset(), nil }

	_, err := client.Create(context.Background())
	if err == nil || !strings.Contains(err.Error(), "waiting for nodes Ready") {
		t.Fatalf("error = %v, want a readiness timeout error", err)
	}
	if !strings.Contains(err.Error(), "cluster p-1") {
		t.Errorf("error %q must name the cluster", err)
	}
	if !prov.clusters["p-1"] {
		t.Error("cluster must be kept for debugging after a readiness timeout")
	}
	rec, found, _ := client.store.Record("p-1")
	if !found || rec.Status != state.StatusPending {
		t.Errorf("record = (%v, %v), want pending — no success record on timeout", rec, found)
	}
	if rec.InstanceID != "" {
		t.Errorf("record instanceID = %q, want empty (identity is bound only once the API answers)", rec.InstanceID)
	}

	// Retry with a healthy API: rejected, because the record cannot
	// prove the live cluster is the one it describes.
	client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
	_, err = client.Create(context.Background())
	if err == nil || !strings.Contains(err.Error(), "not bound to a cluster instance") {
		t.Fatalf("error = %v, want an unbound-record rejection", err)
	}
	if !strings.Contains(err.Error(), "delete and re-create") {
		t.Errorf("error %q must point at the recovery path", err)
	}
	if !prov.clusters["p-1"] || len(prov.deleted) != 0 {
		t.Error("the cluster must be kept, nothing deleted by the rejection")
	}
	// The rejection must not rewrite the record.
	if rec, found, _ := client.store.Record("p-1"); !found || rec.Status != state.StatusPending || rec.InstanceID != "" {
		t.Errorf("record = (%v, %v); the rejection must not rewrite it", rec, found)
	}

	// A plain delete refuses the unbound record's live cluster; the
	// recovery option is what removes it, and the next create starts
	// from zero state.
	_, err = client.Delete(context.Background())
	if err == nil || !errors.Is(err, ErrUnproven) {
		t.Fatalf("delete after the unbindable create = %v, want the unproven refusal", err)
	}
	if !strings.Contains(err.Error(), "not bound to a cluster instance") {
		t.Errorf("error %q must name the unbound record", err)
	}
	if !strings.Contains(err.Error(), "--recover") {
		t.Errorf("error %q must name the recovery path", err)
	}
	if !prov.clusters["p-1"] {
		t.Error("the cluster must survive the refused delete")
	}
	if rec, found, _ := client.store.Record("p-1"); !found || rec.Status != state.StatusPending || rec.InstanceID != "" {
		t.Errorf("record = (%v, %v); the refused delete must leave it intact", rec, found)
	}
	if _, err := client.Delete(context.Background(), DeleteOptions{Recover: true}); err != nil {
		t.Fatalf("recover delete after the refusal: %v", err)
	}
	records, err := client.Create(context.Background())
	if err != nil {
		t.Fatalf("create after delete: %v", err)
	}
	if len(prov.created) != 2 || records[0].Status != state.StatusComplete || records[0].InstanceID != testInstanceID {
		t.Errorf("create after delete = %+v (created %v), want a fresh complete bound record", records, prov.created)
	}
}

// A fresh create whose readiness fails keeps a probeable cache: the
// export of the cluster this run just created is published before the
// readiness wait — when no prior cache exists, or when the fresh-path
// guard probed the existing cache dead, and only on the fresh path —
// so the wrong-context delete (an empty daemon) still refuses through
// the answering endpoint instead of erasing the pending record as
// "genuinely gone", while a dead endpoint keeps the genuinely-gone
// cleanup working.
func TestCreateReadinessFailureKeepsAProbeableCache(t *testing.T) {
	// freshReadinessFailure runs a fresh create whose API answers but
	// whose nodes never go Ready, with the provider exporting
	// endpoint as the cluster's kubeconfig. It returns the client,
	// the provisioner, and the cache path.
	freshReadinessFailure := func(t *testing.T, endpoint string) (*Client, *fakeProvisioner, string) {
		t.Helper()
		cfg := testConfig(t, 1, "minimal")
		cfg.Timeouts.NodeReady = 100 * time.Millisecond
		prov := newFakeProvisioner()
		prov.createContent = kubeconfigForServer(endpoint)
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		client.clientset = func(string) (kubernetes.Interface, error) { return notReadyClientset(), nil }

		_, err := client.Create(context.Background())
		if err == nil || !strings.Contains(err.Error(), "waiting for nodes Ready") {
			t.Fatalf("create with a never-Ready node = %v, want the readiness failure", err)
		}
		cache := filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig")
		rec, found, rerr := client.store.Record("p-1")
		if rerr != nil || !found {
			t.Fatalf("record = (%v, %v, %v), want the pending record", rec, found, rerr)
		}
		if rec.Status != state.StatusPending || rec.InstanceID != "" || rec.ControlPlaneContainerID != "" {
			t.Errorf("record = %+v, want pending and unbound", rec)
		}
		return client, prov, cache
	}

	t.Run("an answering endpoint makes the wrong-context delete refuse", func(t *testing.T) {
		api := liveEndpoint(t, http.StatusOK, "<html>not a kubernetes response</html>")
		client, prov, cache := freshReadinessFailure(t, api.URL)

		// The early publish carried this run's own export into the
		// cache: the pending record is probeable even though the run
		// died before the identity binding.
		b, err := os.ReadFile(cache)
		if err != nil {
			t.Fatalf("reading the published cache: %v", err)
		}
		if want := kubeconfigForServer(api.URL); string(b) != want {
			t.Errorf("cached kubeconfig = %q, want this run's export %q", b, want)
		}
		info, serr := os.Stat(cache)
		if serr != nil {
			t.Fatalf("stat the cache: %v", serr)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("cache mode = %04o, want 0600", info.Mode().Perm())
		}

		// The wrong-context delete — a daemon that lists no candidate —
		// refuses instead of erasing the records: the cache still names
		// the live endpoint of the cluster this run created.
		prov.mu.Lock()
		delete(prov.clusters, "p-1")
		prov.mu.Unlock()
		wrongContext := newTestClient(t, client.cfg, layers.NewRegistry(), newFakeProvisioner())
		deleted, derr := wrongContext.Delete(context.Background())
		if derr == nil {
			t.Fatal("the wrong-context delete succeeded; want the answering-record refusal")
		}
		if errors.Is(derr, ErrUnproven) || !strings.Contains(derr.Error(), "the kubeconfig cached for p-1 still answers") {
			t.Errorf("delete = %v, want the empty-daemon refusal", derr)
		}
		if len(deleted) != 0 {
			t.Errorf("deleted = %v, want nothing", deleted)
		}
		if _, serr := os.Stat(client.StateRoot()); serr != nil {
			t.Errorf("the state tree must survive the refusal: %v", serr)
		}
	})

	t.Run("a dead endpoint keeps the genuinely-gone cleanup", func(t *testing.T) {
		client, _, _ := freshReadinessFailure(t, closedPort(t))

		wrongContext := newTestClient(t, client.cfg, layers.NewRegistry(), newFakeProvisioner())
		deleted, derr := wrongContext.Delete(context.Background())
		if derr != nil || len(deleted) != 0 {
			t.Fatalf("the wrong-context delete over a dead endpoint = (%v, %v), want the quiet cleanup", deleted, derr)
		}
		if _, serr := os.Stat(client.StateRoot()); !os.IsNotExist(serr) {
			t.Error("the tree of a genuinely-gone cluster must be removed")
		}
	})

	t.Run("a record-less leftover cache is displaced before readiness; the record survives the plain delete", func(t *testing.T) {
		// The fresh create over a leftover cache with no record: the
		// kubeconfig command exports one for a cluster kind-ocp does
		// not manage, and a cluster gone out of band leaves its cache
		// behind. The guard probes it, reads it dead, and the create
		// proceeds — the pre-readiness publish must replace those dead
		// bytes with this run's own export. Leaving them in place
		// would pair the new pending record with the leftover
		// cluster's dead kubeconfig: the plain delete from an empty
		// daemon would then read the pair as genuinely gone and erase
		// the tree while the cluster this run created answers.
		api := liveEndpoint(t, http.StatusOK, "<html>new cluster</html>")
		cfg := testConfig(t, 1, "minimal")
		cfg.Timeouts.NodeReady = 100 * time.Millisecond
		prov := newFakeProvisioner() // fresh: the provider creates p-1 anew
		prov.createContent = kubeconfigForServer(api.URL)
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		client.clientset = func(string) (kubernetes.Interface, error) { return notReadyClientset(), nil }
		// No record: only the leftover cache sits in the tree.
		cachePath, err := client.store.KubeconfigPath("p-1")
		if err != nil {
			t.Fatal(err)
		}
		staleBytes := []byte(kubeconfigForServer(closedPort(t)))
		if err := os.WriteFile(cachePath, staleBytes, 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := client.Create(context.Background()); err == nil || !strings.Contains(err.Error(), "waiting for nodes Ready") {
			t.Fatalf("create over the record-less stale cache = %v, want the readiness failure", err)
		}
		// The early publish replaced the dead leftover with this run's
		// own export: the pending record this run wrote is paired with
		// the endpoint of the cluster this run created.
		b, rerr := os.ReadFile(cachePath)
		if rerr != nil {
			t.Fatalf("reading the cache: %v", rerr)
		}
		if want := kubeconfigForServer(api.URL); string(b) != want {
			t.Errorf("cached kubeconfig = %q, want this run's export %q replacing the dead leftover", b, want)
		}
		info, serr := os.Stat(cachePath)
		if serr != nil {
			t.Fatalf("stat the cache: %v", serr)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("cache mode = %04o, want 0600", info.Mode().Perm())
		}
		rec, found, recErr := client.store.Record("p-1")
		if recErr != nil || !found {
			t.Fatalf("record = (%v, %v, %v), want the pending record this run wrote", rec, found, recErr)
		}
		if rec.Status != state.StatusPending || rec.InstanceID != "" || rec.ControlPlaneContainerID != "" {
			t.Errorf("record = %+v, want the pending unbound record", rec)
		}

		// The plain delete from a separate empty provider — the wrong
		// context — refuses instead of erasing the tree: the cache now
		// names the live endpoint of the cluster this run created.
		wrongContext := newTestClient(t, client.cfg, layers.NewRegistry(), newFakeProvisioner())
		deleted, derr := wrongContext.Delete(context.Background())
		if derr == nil {
			t.Fatal("the wrong-context delete succeeded; want the answering-record refusal")
		}
		if errors.Is(derr, ErrUnproven) || !strings.Contains(derr.Error(), "the kubeconfig cached for p-1 still answers") {
			t.Errorf("delete = %v, want the empty-daemon refusal", derr)
		}
		if len(deleted) != 0 {
			t.Errorf("deleted = %v, want nothing", deleted)
		}
		rec, found, recErr = client.store.Record("p-1")
		if recErr != nil || !found {
			t.Fatalf("record = (%v, %v, %v), want the pending record intact after the refusal", rec, found, recErr)
		}
		if rec.Status != state.StatusPending || rec.InstanceID != "" || rec.ControlPlaneContainerID != "" {
			t.Errorf("record = %+v, want the pending unbound record intact", rec)
		}
		prov.mu.Lock()
		clusterAlive := prov.clusters["p-1"]
		prov.mu.Unlock()
		if !clusterAlive {
			t.Error("the cluster this run created must survive the refused delete")
		}
		if _, serr := os.Stat(client.StateRoot()); serr != nil {
			t.Errorf("the state tree must survive the refusal: %v", serr)
		}
	})

	t.Run("a guard-cleared stale cache is displaced before readiness; the record survives the plain delete", func(t *testing.T) {
		// The genuinely-gone re-create whose readiness fails: step 1's
		// guard probed the previous cluster's cache and read it dead,
		// so the create proceeds — and the pre-readiness publish must
		// replace that dead cache with this run's own export. Leaving
		// it in place would pair the new pending record with the
		// previous cluster's dead kubeconfig: the plain delete from an
		// empty daemon would then read the pair as genuinely gone and
		// erase the tree while the cluster this run created answers.
		api := liveEndpoint(t, http.StatusOK, "<html>new cluster</html>")
		cfg := testConfig(t, 1, "minimal")
		cfg.Timeouts.NodeReady = 100 * time.Millisecond
		prov := newFakeProvisioner() // fresh: the provider creates p-1 anew
		prov.createContent = kubeconfigForServer(api.URL)
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		client.clientset = func(string) (kubernetes.Interface, error) { return notReadyClientset(), nil }
		if err := client.store.WriteRecord(state.Record{
			Name:                    "p-1",
			Context:                 "kind-p-1",
			Profile:                 "minimal",
			KindNodeImage:           config.DefaultKindNodeImage,
			Status:                  state.StatusComplete,
			InstanceID:              "uid-previous",
			ControlPlaneContainerID: "container-previous",
		}); err != nil {
			t.Fatal(err)
		}
		cachePath := filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig")
		staleBytes := []byte(kubeconfigForServer(closedPort(t)))
		if err := os.WriteFile(cachePath, staleBytes, 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := client.Create(context.Background()); err == nil || !strings.Contains(err.Error(), "waiting for nodes Ready") {
			t.Fatalf("create over the stale cache = %v, want the readiness failure", err)
		}
		// The early publish replaced the dead cache with this run's own
		// export: the pending record is paired with the endpoint of the
		// cluster this run created, not the previous cluster's.
		b, rerr := os.ReadFile(cachePath)
		if rerr != nil {
			t.Fatalf("reading the cache: %v", rerr)
		}
		if want := kubeconfigForServer(api.URL); string(b) != want {
			t.Errorf("cached kubeconfig = %q, want this run's export %q replacing the dead cache", b, want)
		}
		info, serr := os.Stat(cachePath)
		if serr != nil {
			t.Fatalf("stat the cache: %v", serr)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("cache mode = %04o, want 0600", info.Mode().Perm())
		}

		// The plain delete from a separate empty provider — the wrong
		// context — refuses instead of erasing the tree: the cache now
		// names the live endpoint of the cluster this run created.
		wrongContext := newTestClient(t, client.cfg, layers.NewRegistry(), newFakeProvisioner())
		deleted, derr := wrongContext.Delete(context.Background())
		if derr == nil {
			t.Fatal("the wrong-context delete succeeded; want the answering-record refusal")
		}
		if errors.Is(derr, ErrUnproven) || !strings.Contains(derr.Error(), "the kubeconfig cached for p-1 still answers") {
			t.Errorf("delete = %v, want the empty-daemon refusal", derr)
		}
		if len(deleted) != 0 {
			t.Errorf("deleted = %v, want nothing", deleted)
		}
		rec, found, recErr := client.store.Record("p-1")
		if recErr != nil || !found {
			t.Fatalf("record = (%v, %v, %v), want the pending record intact after the refusal", rec, found, recErr)
		}
		if rec.Status != state.StatusPending || rec.InstanceID != "" || rec.ControlPlaneContainerID != "" {
			t.Errorf("record = %+v, want the pending unbound record intact", rec)
		}
		prov.mu.Lock()
		clusterAlive := prov.clusters["p-1"]
		prov.mu.Unlock()
		if !clusterAlive {
			t.Error("the cluster this run created must survive the refused delete")
		}
		if _, serr := os.Stat(client.StateRoot()); serr != nil {
			t.Errorf("the state tree must survive the refusal: %v", serr)
		}
	})
}

// TestCreateFreshAfterInventoryChangeRequiresACacheVerdict pins the
// two-read window between the guard's daemon list and the provider's
// own existence check inside Create: the guard probes nothing when its
// list carries the name (the reuse path's identity checks own the
// cache), so a create the provider then reports as fresh — the cluster
// the list saw disappeared between the reads — must still obtain the
// cache verdict before its first state write. An answer refuses with
// the record and cache intact; a dead or absent cache is the same
// dead-cache verdict the guard returns, so the pending record is
// paired with this run's own export and the wrong-context delete keeps
// refusing.
func TestCreateFreshAfterInventoryChangeRequiresACacheVerdict(t *testing.T) {
	// seedConflict builds the mid-run-change starting state: the
	// daemon lists p-1 (so the guard keeps the reuse path and probes
	// nothing), the provider then provisions it fresh
	// (createFreshNames), a complete record from an earlier run sits
	// in state, and the cache at the name holds cacheKubeconfig.
	seedConflict := func(t *testing.T, cacheKubeconfig string) (*Client, *fakeProvisioner, []byte) {
		t.Helper()
		cfg := testConfig(t, 1, "minimal")
		cfg.Timeouts.NodeReady = 100 * time.Millisecond
		prov := newFakeProvisioner("p-1") // the guard's list sees the name
		prov.createFreshNames = map[string]bool{"p-1": true}
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		if err := client.store.WriteRecord(state.Record{
			Name:                    "p-1",
			Context:                 "kind-p-1",
			Profile:                 "minimal",
			KindNodeImage:           config.DefaultKindNodeImage,
			Status:                  state.StatusComplete,
			InstanceID:              "uid-previous",
			ControlPlaneContainerID: "container-previous",
		}); err != nil {
			t.Fatal(err)
		}
		cachePath := filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig")
		original := []byte(cacheKubeconfig)
		if err := os.WriteFile(cachePath, original, 0o600); err != nil {
			t.Fatal(err)
		}
		return client, prov, original
	}

	t.Run("an answering cache refuses the create before any state write", func(t *testing.T) {
		// The cluster the guard's list saw is gone by the provider's
		// read, but the recorded cluster still answers through its
		// cached kubeconfig — the wrong-context shape arriving through
		// the two-read window instead of the guard. The verdict must
		// refuse before the pending write, leaving the record and its
		// cache exactly as they were, and the refusal must say the
		// provider already provisioned a cluster this refusal leaves
		// unrecorded.
		api := liveEndpoint(t, http.StatusOK, "<html>original cluster</html>")
		client, prov, original := seedConflict(t, kubeconfigForServer(api.URL))
		prov.createContent = kubeconfigForServer(closedPort(t)) // this run's own export
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }

		_, err := client.Create(context.Background())
		if err == nil ||
			!strings.Contains(err.Error(), "refusing to create p-1") ||
			!strings.Contains(err.Error(), "the recorded cluster still answers through its state kubeconfig") ||
			!strings.Contains(err.Error(), "the cluster this run provisioned is not recorded") {
			t.Fatalf("create after the inventory change over an answering cache = %v, want the verdict refusal", err)
		}
		if errors.Is(err, ErrUnproven) {
			t.Errorf("error %v wraps ErrUnproven; the fresh-create refusal is a plain error", err)
		}
		// The refusal is post-provisioning by necessity — the
		// disposition is only knowable after Create — so the provider
		// did provision; nothing else may have changed.
		prov.mu.Lock()
		created := slices.Clone(prov.created)
		prov.mu.Unlock()
		if len(created) != 1 || created[0] != "p-1" {
			t.Errorf("created = %v, want the one provisioned cluster the refusal names", created)
		}
		b, rerr := os.ReadFile(filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig"))
		if rerr != nil {
			t.Fatalf("reading the cached kubeconfig: %v", rerr)
		}
		if !bytes.Equal(b, original) {
			t.Errorf("cached kubeconfig = %q, want the original %q unchanged by the refusal", b, original)
		}
		rec, found, recErr := client.store.Record("p-1")
		if recErr != nil || !found {
			t.Fatalf("record = (%v, %v, %v)", rec, found, recErr)
		}
		if rec.Status != state.StatusComplete || rec.InstanceID != "uid-previous" || rec.ControlPlaneContainerID != "container-previous" {
			t.Errorf("record = %+v; the refusal must leave the original record unchanged", rec)
		}
		if _, serr := os.Stat(client.StateRoot()); serr != nil {
			t.Errorf("the state tree must survive the refusal: %v", serr)
		}
	})

	t.Run("an answering cache with no record keeps its bytes and leaves no record", func(t *testing.T) {
		// The record-less arm of the same window: the cache is an
		// operator export for an unmanaged cluster that still answers,
		// and no record sits beside it. The verdict refuses before any
		// write, so the export is not displaced and no record appears.
		api := liveEndpoint(t, http.StatusOK, "<html>unmanaged cluster</html>")
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		prov.createFreshNames = map[string]bool{"p-1": true}
		prov.createContent = kubeconfigForServer(closedPort(t))
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		cachePath, err := client.store.KubeconfigPath("p-1")
		if err != nil {
			t.Fatal(err)
		}
		original := []byte(kubeconfigForServer(api.URL))
		if err := os.WriteFile(cachePath, original, 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := client.Create(context.Background()); err == nil ||
			!strings.Contains(err.Error(), "refusing to create p-1") ||
			!strings.Contains(err.Error(), "a cached kubeconfig in state still answers") {
			t.Fatalf("create after the inventory change over an answering record-less cache = %v, want the verdict refusal", err)
		}
		b, rerr := os.ReadFile(cachePath)
		if rerr != nil {
			t.Fatalf("reading the cached kubeconfig: %v", rerr)
		}
		if !bytes.Equal(b, original) {
			t.Errorf("cached kubeconfig = %q, want the original %q unchanged by the refusal", b, original)
		}
		if rec, found, recErr := client.store.Record("p-1"); recErr != nil || found {
			t.Errorf("record = (%+v, found %v, %v); the refusal must leave no record behind", rec, found, recErr)
		}
	})

	t.Run("a dead cache carries the verdict: the pending record is paired with this run's export", func(t *testing.T) {
		// The genuinely-gone shape arriving through the window: the
		// cluster the guard's list saw is gone, its cache is dead, and
		// the provider provisioned a fresh cluster. The required
		// verdict reads the leftover dead, so the pre-readiness
		// publish displaces it with this run's own export — without
		// the verdict, a readiness failure would leave the pending
		// record paired with the dead leftover, and the plain delete
		// from an empty daemon would read the pair as genuinely gone
		// and erase the tree while the cluster this run created
		// answers.
		api := liveEndpoint(t, http.StatusOK, "<html>new cluster</html>")
		client, prov, _ := seedConflict(t, kubeconfigForServer(closedPort(t)))
		prov.createContent = kubeconfigForServer(api.URL)
		client.clientset = func(string) (kubernetes.Interface, error) { return notReadyClientset(), nil }

		if _, err := client.Create(context.Background()); err == nil || !strings.Contains(err.Error(), "waiting for nodes Ready") {
			t.Fatalf("create after the inventory change over a dead cache = %v, want the readiness failure", err)
		}
		cachePath := filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig")
		b, rerr := os.ReadFile(cachePath)
		if rerr != nil {
			t.Fatalf("reading the cache: %v", rerr)
		}
		if want := kubeconfigForServer(api.URL); string(b) != want {
			t.Errorf("cached kubeconfig = %q, want this run's export %q replacing the dead leftover", b, want)
		}
		info, serr := os.Stat(cachePath)
		if serr != nil {
			t.Fatalf("stat the cache: %v", serr)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("cache mode = %04o, want 0600", info.Mode().Perm())
		}
		rec, found, recErr := client.store.Record("p-1")
		if recErr != nil || !found {
			t.Fatalf("record = (%v, %v, %v), want the pending record this run wrote", rec, found, recErr)
		}
		if rec.Status != state.StatusPending || rec.InstanceID != "" || rec.ControlPlaneContainerID != "" {
			t.Errorf("record = %+v, want the pending unbound record", rec)
		}

		// The plain delete from a separate empty provider — the wrong
		// context — refuses instead of erasing the tree: the cache now
		// names the live endpoint of the cluster this run created.
		wrongContext := newTestClient(t, client.cfg, layers.NewRegistry(), newFakeProvisioner())
		deleted, derr := wrongContext.Delete(context.Background())
		if derr == nil {
			t.Fatal("the wrong-context delete succeeded; want the answering-record refusal")
		}
		if errors.Is(derr, ErrUnproven) || !strings.Contains(derr.Error(), "the kubeconfig cached for p-1 still answers") {
			t.Errorf("delete = %v, want the empty-daemon refusal", derr)
		}
		if len(deleted) != 0 {
			t.Errorf("deleted = %v, want nothing", deleted)
		}
		rec, found, recErr = client.store.Record("p-1")
		if recErr != nil || !found {
			t.Fatalf("record = (%v, %v, %v), want the pending record intact after the refusal", rec, found, recErr)
		}
		if rec.Status != state.StatusPending || rec.InstanceID != "" || rec.ControlPlaneContainerID != "" {
			t.Errorf("record = %+v, want the pending unbound record intact", rec)
		}
		prov.mu.Lock()
		clusterAlive := prov.clusters["p-1"]
		prov.mu.Unlock()
		if !clusterAlive {
			t.Error("the cluster this run created must survive the refused delete")
		}
		if _, serr := os.Stat(client.StateRoot()); serr != nil {
			t.Errorf("the state tree must survive the refusal: %v", serr)
		}
	})

	t.Run("a dead cache carries the verdict through a successful create", func(t *testing.T) {
		// The same window with readiness passing: the verdict carried
		// before the pending write is what makes the final
		// identity-checked publish replace only this run's own export
		// — the dead leftover was displaced at the pre-readiness
		// publish, and no answering cache is ever replaced (the
		// answering shape refuses above).
		api := liveEndpoint(t, http.StatusOK, "<html>new cluster</html>")
		client, prov, _ := seedConflict(t, kubeconfigForServer(closedPort(t)))
		prov.createContent = kubeconfigForServer(api.URL)
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }

		if _, err := client.Create(context.Background()); err != nil {
			t.Fatalf("create after the inventory change over a dead cache = %v, want the fresh create to converge", err)
		}
		rec, found, err := client.store.Record("p-1")
		if err != nil || !found {
			t.Fatalf("record = (%v, %v, %v)", rec, found, err)
		}
		if rec.Status != state.StatusComplete || rec.InstanceID != testInstanceID || rec.ControlPlaneContainerID != fakeControlPlaneID("p-1") {
			t.Errorf("record = %+v, want the bound complete record of the cluster this run created", rec)
		}
		b, rerr := os.ReadFile(filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig"))
		if rerr != nil {
			t.Fatalf("reading the cache: %v", rerr)
		}
		if want := kubeconfigForServer(api.URL); string(b) != want {
			t.Errorf("cached kubeconfig = %q, want this run's export %q", b, want)
		}
	})

	t.Run("a probe abandoned because the caller left is a refusal", func(t *testing.T) {
		// The interrupted shape fails closed: no verdict is read into
		// "genuinely gone", so nothing is written and the refusal
		// names the interruption. The cancel lands inside the run —
		// Create's own up-front check would stop a pre-canceled
		// context before the guard.
		api := liveEndpoint(t, http.StatusOK, "<html>original cluster</html>")
		client, prov, original := seedConflict(t, kubeconfigForServer(api.URL))
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }

		ctx, cancel := context.WithCancel(context.Background())
		prov.createHook = func(provider.CreateOptions) { cancel() }
		_, err := client.Create(ctx)
		if err == nil || !strings.Contains(err.Error(), "was interrupted") {
			t.Fatalf("create with the caller gone before the verdict = %v, want the interruption refusal", err)
		}
		b, rerr := os.ReadFile(filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig"))
		if rerr != nil {
			t.Fatalf("reading the cached kubeconfig: %v", rerr)
		}
		if !bytes.Equal(b, original) {
			t.Errorf("cached kubeconfig = %q, want the original %q unchanged by the refusal", b, original)
		}
		rec, found, recErr := client.store.Record("p-1")
		if recErr != nil || !found {
			t.Fatalf("record = (%v, %v, %v)", rec, found, recErr)
		}
		if rec.Status != state.StatusComplete || rec.InstanceID != "uid-previous" {
			t.Errorf("record = %+v; the refusal must leave the original record unchanged", rec)
		}
	})
}

// TestCreatePublishFailureKeepsThePreviousRecord pins the fresh path's
// write order: the approved cache publish runs before the pending
// record replaces the previous one, so a publication failure leaves
// the record and the cache exactly as they were. Replacing the record
// first would leave the new pending record beside the old, dead cache
// — the pair an empty-daemon delete reads as "genuinely gone" while
// the cluster this run provisioned still answers.
func TestCreatePublishFailureKeepsThePreviousRecord(t *testing.T) {
	// The genuinely-gone re-create: a complete record from an earlier
	// run, its cache dead, the daemon empty. The guard probes the
	// cache dead, the provider provisions fresh, and the publish that
	// would install this run's export fails: the staged file carries a
	// shared mode, so the publish gate refuses it before any write —
	// its own invariant leaves the previous cache untouched.
	api := liveEndpoint(t, http.StatusOK, "<html>new cluster</html>")
	cfg := testConfig(t, 1, "minimal")
	prov := newFakeProvisioner() // the daemon lists nothing
	prov.createContent = kubeconfigForServer(api.URL)
	prov.createHook = func(opts provider.CreateOptions) {
		// os.WriteFile keeps an existing file's mode, so the export the
		// fake writes below stays group-readable: a staged file the
		// publish gate must refuse.
		if err := os.WriteFile(opts.KubeconfigPath, []byte(""), 0o644); err != nil {
			t.Errorf("planting the shared-mode staged file: %v", err)
		}
	}
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)
	if err := client.store.WriteRecord(state.Record{
		Name:                    "p-1",
		Context:                 "kind-p-1",
		Profile:                 "minimal",
		KindNodeImage:           config.DefaultKindNodeImage,
		Status:                  state.StatusComplete,
		InstanceID:              "uid-previous",
		ControlPlaneContainerID: "container-previous",
	}); err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig")
	original := []byte(kubeconfigForServer(closedPort(t)))
	if err := os.WriteFile(cachePath, original, 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := client.Create(context.Background())
	if err == nil || !strings.Contains(err.Error(), "publishing the kubeconfig for p-1") {
		t.Fatalf("create with the publish refused = %v, want the publish failure", err)
	}
	rec, found, recErr := client.store.Record("p-1")
	if recErr != nil || !found {
		t.Fatalf("record = (%v, %v, %v)", rec, found, recErr)
	}
	if rec.Status != state.StatusComplete || rec.InstanceID != "uid-previous" || rec.ControlPlaneContainerID != "container-previous" {
		t.Errorf("record = %+v; the refused publish must leave the previous record unreplaced", rec)
	}
	b, rerr := os.ReadFile(cachePath)
	if rerr != nil {
		t.Fatalf("reading the cached kubeconfig: %v", rerr)
	}
	if !bytes.Equal(b, original) {
		t.Errorf("cached kubeconfig = %q, want the original dead bytes %q unchanged by the refused publish", b, original)
	}
	if _, serr := os.Stat(client.StateRoot()); serr != nil {
		t.Errorf("the state tree must survive the refused publish: %v", serr)
	}
}

// A create that dies mid-layer leaves a pending record bound to the live
// instance; retrying against the same instance converges to complete. This
// is the legitimate retry path the unbound-record rejection must not break.
func TestCreateRetryAfterLayerFailureConvergesSameInstance(t *testing.T) {
	cfg := testConfig(t, 1, "full")
	prov := newFakeProvisioner()
	reg := layers.NewRegistry()
	flaky := &recordingLayer{name: "one", applyErrAt: "p-1"}
	if err := reg.Register(flaky); err != nil {
		t.Fatal(err)
	}
	client := newTestClient(t, cfg, reg, prov)
	client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }

	if _, err := client.Create(context.Background()); err == nil {
		t.Fatal("expected the first create to fail at the layer")
	}
	// The pending record is already bound: the identity was recorded
	// before any layer ran.
	rec, found, _ := client.store.Record("p-1")
	if !found || rec.Status != state.StatusPending || rec.InstanceID != testInstanceID {
		t.Fatalf("record = (%v, %v), want pending and bound to %s", rec, found, testInstanceID)
	}
	if !prov.clusters["p-1"] || len(prov.deleted) != 0 {
		t.Error("the cluster must be kept, nothing deleted by the failure")
	}

	// Same instance, failure cleared: the retry converges.
	flaky.applyErrAt = ""
	records, err := client.Create(context.Background())
	if err != nil {
		t.Fatalf("retry against the same instance: %v", err)
	}
	if len(prov.created) != 1 {
		t.Errorf("created = %v, want the cluster reused, not re-created", prov.created)
	}
	if records[0].Status != state.StatusComplete || records[0].InstanceID != testInstanceID {
		t.Errorf("retry record = %+v, want complete with the preserved binding %q", records[0], testInstanceID)
	}
	if rec, _, _ := client.store.Record("p-1"); rec.Status != state.StatusComplete || rec.InstanceID != testInstanceID {
		t.Errorf("state record after retry = %+v, want complete with the preserved binding", rec)
	}
}

// The interrupted-create attack: a record whose run died before the
// identity was bound must not let a later create adopt whatever cluster
// carries the name — not the original, and not a replacement.
func TestCreateRejectsReplacementAfterInterruptedCreate(t *testing.T) {
	t.Run("unbound pending record is not adopted", func(t *testing.T) {
		cfg := testConfig(t, 1, "minimal")
		cfg.Timeouts.NodeReady = 100 * time.Millisecond
		prov := newFakeProvisioner()
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		// Interrupted create: dies at readiness, before the identity is
		// recorded.
		client.clientset = func(string) (kubernetes.Interface, error) { return notReadyClientset(), nil }
		if _, err := client.Create(context.Background()); err == nil {
			t.Fatal("expected the interrupted create to fail")
		}
		rec, _, _ := client.store.Record("p-1")
		if rec.InstanceID != "" {
			t.Fatalf("precondition: record = %+v, want unbound", rec)
		}

		// The name now fronts a different cluster. The retry must reject
		// regardless: even the original instance cannot be proven from an
		// unbound record.
		client.clientset = func(string) (kubernetes.Interface, error) {
			return clientsetFor("uid-replacement", corev1.ConditionTrue), nil
		}
		_, err := client.Create(context.Background())
		if err == nil || !strings.Contains(err.Error(), "not bound to a cluster instance") {
			t.Fatalf("error = %v, want an unbound-record rejection", err)
		}
		if !prov.clusters["p-1"] || len(prov.deleted) != 0 {
			t.Error("the cluster must be kept, nothing deleted by the rejection")
		}
		if rec, found, _ := client.store.Record("p-1"); !found || rec.InstanceID != "" || rec.Status != state.StatusPending {
			t.Errorf("record = (%v, %v); the rejection must not rewrite it", rec, found)
		}
	})

	t.Run("bound pending record rejects a replacement", func(t *testing.T) {
		cfg := testConfig(t, 1, "full")
		prov := newFakeProvisioner()
		reg := layers.NewRegistry()
		flaky := &recordingLayer{name: "one", applyErrAt: "p-1"}
		if err := reg.Register(flaky); err != nil {
			t.Fatal(err)
		}
		client := newTestClient(t, cfg, reg, prov)
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		if _, err := client.Create(context.Background()); err == nil {
			t.Fatal("expected the first create to fail at the layer")
		}
		rec, _, _ := client.store.Record("p-1")
		if rec.InstanceID != testInstanceID || rec.Status != state.StatusPending {
			t.Fatalf("precondition: record = %+v, want pending and bound", rec)
		}

		// The name now fronts a replacement instance; the retry must
		// reject it instead of converging the recorded profile onto it.
		client.clientset = func(string) (kubernetes.Interface, error) {
			return clientsetFor("uid-replacement", corev1.ConditionTrue), nil
		}
		_, err := client.Create(context.Background())
		if err == nil || !strings.Contains(err.Error(), "different instance") {
			t.Fatalf("error = %v, want a different-instance rejection", err)
		}
		if !strings.Contains(err.Error(), "delete and re-create") {
			t.Errorf("error %q must point at the recovery path", err)
		}
		if len(flaky.appliedNames()) != 1 {
			t.Errorf("applied = %v, want only the first run's apply (no apply against the replacement)", flaky.appliedNames())
		}
		if rec, found, _ := client.store.Record("p-1"); !found || rec.InstanceID != testInstanceID || rec.Status != state.StatusPending {
			t.Errorf("record = (%v, %v); the rejection must not rewrite it", rec, found)
		}
	})

	t.Run("replacement during the run is caught at bind time", func(t *testing.T) {
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		if err := client.store.WriteRecord(state.Record{
			Name: "p-1", Context: "kind-p-1", Profile: "minimal",
			KindNodeImage: config.DefaultKindNodeImage, Status: state.StatusComplete,
			InstanceID: "uid-recorded", ControlPlaneContainerID: fakeControlPlaneID("p-1"),
		}); err != nil {
			t.Fatal(err)
		}
		// Clientset calls in order: the reuse identity check reads the
		// recorded instance; the readiness wait and the bind then see the
		// replacement's identity.
		calls := 0
		client.clientset = func(string) (kubernetes.Interface, error) {
			calls++
			if calls == 1 {
				return clientsetFor("uid-recorded", corev1.ConditionTrue), nil
			}
			return clientsetFor("uid-replacement", corev1.ConditionTrue), nil
		}

		_, err := client.Create(context.Background())
		if err == nil || !strings.Contains(err.Error(), "replaced while this run was converging") {
			t.Fatalf("error = %v, want the mid-run replacement rejection", err)
		}
		if rec, found, _ := client.store.Record("p-1"); !found || rec.InstanceID != "uid-recorded" ||
			rec.ControlPlaneContainerID != fakeControlPlaneID("p-1") {
			t.Errorf("record = (%v, %v); the rejection must not rebind it to the replacement", rec, found)
		}
	})
}

func TestDeleteExactGeneratedShapeOnly(t *testing.T) {
	cfg := testConfig(t, 2, "minimal")
	// p-3 and p-10 are leftovers from a run with a larger count; p-01, p-1a,
	// and p-dev-1 are not generated names for this prefix. Every
	// generated-shape cluster carries a bound record, as any create run
	// leaves behind.
	prov := newFakeProvisioner("p-1", "p-2", "p-3", "p-10", "p-01", "p-1a", "p-dev-1", "px-1", "other-1")
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)
	client.proofClientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
	for _, name := range []string{"p-1", "p-2", "p-3", "p-10"} {
		seedManagedRecord(t, client, name, testInstanceID)
	}

	deleted, err := client.Delete(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(deleted)
	if want := []string{"p-1", "p-10", "p-2", "p-3"}; !slices.Equal(deleted, want) {
		t.Errorf("deleted = %v, want %v (exact generated shape, any count)", deleted, want)
	}
	for _, kept := range []string{"p-01", "p-1a", "p-dev-1", "px-1", "other-1"} {
		if !prov.clusters[kept] {
			t.Errorf("cluster %s must not be touched (not a generated name for prefix p)", kept)
		}
	}
	if _, err := os.Stat(client.StateRoot()); !os.IsNotExist(err) {
		t.Error("state dir must be removed")
	}

	deleted, err = client.Delete(context.Background())
	if err != nil || len(deleted) != 0 {
		t.Errorf("second Delete() = (%v, %v), want (empty, nil)", deleted, err)
	}
}

// Delete is proof-required: a live cluster is removed only when its
// record exists, is bound, and matches the live instance read through
// the provider's own view of the candidate — the wrong Docker context
// or a same-named foreign cluster leaves both the cluster and the
// local records intact, one unproven candidate aborts the whole run,
// and DeleteOptions.Recover is the recovery path.
func TestDeleteProvesOwnership(t *testing.T) {
	t.Run("proven clusters are deleted, records and all", func(t *testing.T) {
		cfg := testConfig(t, 2, "minimal")
		prov := newFakeProvisioner("p-1", "p-2")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		client.proofClientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		seedManagedRecord(t, client, "p-1", testInstanceID)
		seedManagedRecord(t, client, "p-2", testInstanceID)

		deleted, err := client.Delete(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(deleted, []string{"p-1", "p-2"}) {
			t.Errorf("deleted = %v, want both proven clusters", deleted)
		}
		if _, err := os.Stat(client.StateRoot()); !os.IsNotExist(err) {
			t.Error("state dir must be removed")
		}
		if deleted, err := client.Delete(context.Background()); err != nil || len(deleted) != 0 {
			t.Errorf("second Delete() = (%v, %v), want (none, nil)", deleted, err)
		}
	})

	t.Run("no record leaves the cluster and the records intact", func(t *testing.T) {
		// The wrong-Docker-context shape: a live generated-shape
		// cluster this state tree says nothing about.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)

		_, err := client.Delete(context.Background())
		if err == nil || !errors.Is(err, ErrUnproven) {
			t.Fatalf("Delete with no record = %v, want the unproven refusal", err)
		}
		if !strings.Contains(err.Error(), "no kind-ocp state record") {
			t.Errorf("error %q must name the missing record", err)
		}
		if !strings.Contains(err.Error(), "--recover") {
			t.Errorf("error %q must name the recovery path", err)
		}
		if !prov.clusters["p-1"] || len(prov.deleted) != 0 {
			t.Error("the cluster must survive the refusal, nothing deleted")
		}
		if _, serr := os.Stat(client.StateRoot()); !os.IsNotExist(serr) {
			t.Error("the refusal must leave no state behind (the proof pass creates nothing)")
		}
	})

	t.Run("the no-record refusal leaves no state created", func(t *testing.T) {
		// The proof pass is read-only end to end: with no state tree
		// at all, its refusal must not create one — not even an
		// empty root for the cluster it refused.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		if _, serr := os.Stat(client.StateRoot()); !os.IsNotExist(serr) {
			t.Fatalf("precondition: state root %s already exists", client.StateRoot())
		}

		if _, err := client.Delete(context.Background()); err == nil || !errors.Is(err, ErrUnproven) {
			t.Fatalf("Delete with no state = %v, want the unproven refusal", err)
		}
		if _, serr := os.Stat(client.StateRoot()); !os.IsNotExist(serr) {
			t.Error("the refusal must create no state tree")
		}
		if !prov.clusters["p-1"] || len(prov.deleted) != 0 {
			t.Error("the cluster must survive the refusal, nothing deleted")
		}
	})

	t.Run("foreign same-named cluster survives with the records intact", func(t *testing.T) {
		// The wrong-context shape: the selected daemon lists a
		// same-named foreign cluster while the state kubeconfig
		// would still reach the recorded one on the daemon that owns
		// it. The proof must read the candidate through the
		// provider's own view — the exported kubeconfig is the
		// foreign cluster — so the mismatch refuses instead of
		// deleting the foreign cluster behind a matching state
		// kubeconfig.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		seedManagedRecord(t, client, "p-1", "uid-original")
		var exportedPath string
		client.proofClientset = func(path string) (kubernetes.Interface, error) {
			if strings.Contains(path, "kind-ocp-delete-proof") {
				exportedPath = path
				return clientsetFor("uid-foreign", corev1.ConditionTrue), nil
			}
			// Everything else — the state kubeconfig included —
			// answers as the recorded instance: a proof through it
			// would match, and the delete would remove the foreign
			// cluster.
			return clientsetFor("uid-original", corev1.ConditionTrue), nil
		}

		_, err := client.Delete(context.Background())
		if err == nil || !errors.Is(err, ErrUnproven) {
			t.Fatalf("Delete against a foreign same-named cluster = %v, want the unproven refusal", err)
		}
		if !strings.Contains(err.Error(), "different instance") {
			t.Errorf("error %q must name the instance mismatch", err)
		}
		if !strings.Contains(err.Error(), "DOCKER_HOST") || !strings.Contains(err.Error(), "docker context") {
			t.Errorf("error %q must carry the wrong-context remedy", err)
		}
		if !strings.Contains(err.Error(), "--recover") {
			t.Errorf("error %q must name the recovery path", err)
		}
		if !prov.clusters["p-1"] || len(prov.deleted) != 0 {
			t.Error("the foreign cluster must survive the refusal")
		}
		rec, found, err := client.store.Record("p-1")
		if err != nil || !found || rec.InstanceID != "uid-original" {
			t.Errorf("record = (%v, %v, %v); the refusal must leave it intact", rec, found, err)
		}
		if _, serr := os.Stat(client.StateRoot()); serr != nil {
			t.Errorf("state tree must survive the refusal: %v", serr)
		}
		// The proof read through an export outside the state tree,
		// and its credential did not outlive the refusal.
		if exportedPath == "" {
			t.Fatal("the proof never read the candidate through the provider's exported kubeconfig")
		}
		if strings.HasPrefix(exportedPath, client.StateRoot()) {
			t.Errorf("exported path %s must live outside the state tree", exportedPath)
		}
		if _, serr := os.Stat(exportedPath); !os.IsNotExist(serr) {
			t.Errorf("the proof's exported kubeconfig %s must be removed after the refusal", exportedPath)
		}
		if _, serr := os.Stat(filepath.Dir(exportedPath)); !os.IsNotExist(serr) {
			t.Errorf("the proof's temp dir %s must be removed after the refusal", filepath.Dir(exportedPath))
		}
	})

	t.Run("unreadable identity refuses", func(t *testing.T) {
		// A candidate whose identity cannot be read through the
		// provider's own view of it — the export or the identity read
		// fails — proves nothing.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		seedManagedRecord(t, client, "p-1", testInstanceID)
		client.proofClientset = func(string) (kubernetes.Interface, error) {
			return nil, errors.New("the kubeconfig does not parse")
		}

		_, err := client.Delete(context.Background())
		if err == nil || !errors.Is(err, ErrUnproven) {
			t.Fatalf("Delete with an unreadable identity = %v, want the unproven refusal", err)
		}
		if !strings.Contains(err.Error(), "reading the identity of p-1") {
			t.Errorf("error %q must name the identity read failure", err)
		}
		if !strings.Contains(err.Error(), "--recover") {
			t.Errorf("error %q must name the recovery path", err)
		}
		if !prov.clusters["p-1"] || len(prov.deleted) != 0 {
			t.Error("the cluster must survive the refusal")
		}
	})

	t.Run("a matching UID over a foreign control-plane container refuses", func(t *testing.T) {
		// The review's wrong-object shape: kind derives the export's
		// endpoint and CA from the candidate's own container, so a
		// foreign candidate can serve the recorded UID over a
		// perfectly valid export — the UID alone is data the candidate
		// chose. The proof must bind the candidate to the Docker
		// object the run would delete: its control-plane container
		// must be the one create recorded, and that comparison
		// refuses before the export is even requested.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		prov.controlPlaneIDs["p-1"] = "container-foreign"
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		seedManagedRecord(t, client, "p-1", testInstanceID)
		client.proofClientset = func(string) (kubernetes.Interface, error) {
			return readyClientset(), nil // the recorded UID, faithfully served
		}

		_, err := client.Delete(context.Background())
		if err == nil || !errors.Is(err, ErrUnproven) {
			t.Fatalf("Delete over a foreign control-plane container = %v, want the unproven refusal", err)
		}
		if !strings.Contains(err.Error(), "control-plane container does not match") {
			t.Errorf("error %q must name the container mismatch", err)
		}
		if !strings.Contains(err.Error(), "DOCKER_HOST") || !strings.Contains(err.Error(), "docker context") {
			t.Errorf("error %q must carry the wrong-context remedy", err)
		}
		if !strings.Contains(err.Error(), "--recover") {
			t.Errorf("error %q must name the recovery path", err)
		}
		if !prov.clusters["p-1"] || len(prov.deleted) != 0 {
			t.Error("the candidate must survive the refusal, nothing deleted")
		}
		if len(prov.exported) != 0 {
			t.Errorf("exports = %v, want none (the container comparison precedes the export)", prov.exported)
		}
		rec, found, rerr := client.store.Record("p-1")
		if rerr != nil || !found || rec.InstanceID != testInstanceID {
			t.Errorf("record = (%v, %v, %v); the refusal must leave it intact", rec, found, rerr)
		}
		if _, serr := os.Stat(client.StateRoot()); serr != nil {
			t.Errorf("state tree must survive the refusal: %v", serr)
		}
	})

	t.Run("a record without the container binding refuses; recover keeps its contract", func(t *testing.T) {
		// Records written before the binding existed carry the
		// instance but not the container, so the proof cannot bind the
		// candidate to the object it would delete. The refusal names
		// the confirm-context step and the recovery, and --recover
		// still removes both halves.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		client.proofClientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		if err := client.store.WriteRecord(state.Record{
			Name: "p-1", Status: state.StatusComplete, InstanceID: testInstanceID,
		}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig"), []byte(fakeKindKubeconfig), 0o600); err != nil {
			t.Fatal(err)
		}

		_, err := client.Delete(context.Background())
		if err == nil || !errors.Is(err, ErrUnproven) {
			t.Fatalf("plain Delete over an unbound-container record = %v, want the unproven refusal", err)
		}
		for _, want := range []string{"predates the binding", "DOCKER_HOST", "--recover"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q must name %q", err, want)
			}
		}
		if len(prov.exported) != 0 {
			t.Errorf("exports = %v, want none (the refusal precedes the export)", prov.exported)
		}
		if !prov.clusters["p-1"] {
			t.Error("the candidate must survive the refusal")
		}

		deleted, err := client.Delete(context.Background(), DeleteOptions{Recover: true})
		if err != nil || !slices.Equal(deleted, []string{"p-1"}) {
			t.Fatalf("recover Delete = (%v, %v), want ([p-1], nil)", deleted, err)
		}
		if _, serr := os.Stat(client.StateRoot()); !os.IsNotExist(serr) {
			t.Error("state dir must be removed by the recovery")
		}
	})

	t.Run("an unresolvable control-plane container refuses", func(t *testing.T) {
		// The proof's identity read is the runtime's, not the
		// candidate's: when the runtime cannot resolve the
		// candidate's control-plane container at all, nothing can be
		// proven — the refusal precedes the export and deletes
		// nothing.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		prov.controlPlaneIDServe = func(string, int) (string, error) {
			return "", errors.New("docker ps exploded")
		}
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		seedManagedRecord(t, client, "p-1", testInstanceID)
		client.proofClientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }

		_, err := client.Delete(context.Background())
		if err == nil || !errors.Is(err, ErrUnproven) {
			t.Fatalf("Delete with an unresolvable container = %v, want the unproven refusal", err)
		}
		if !strings.Contains(err.Error(), "resolving the control-plane container of p-1 failed") {
			t.Errorf("error %q must name the resolve failure", err)
		}
		if !strings.Contains(err.Error(), "--recover") {
			t.Errorf("error %q must name the recovery path", err)
		}
		if !prov.clusters["p-1"] || len(prov.deleted) != 0 {
			t.Error("the candidate must survive the refusal, nothing deleted")
		}
		if len(prov.exported) != 0 {
			t.Errorf("exports = %v, want none (the refusal precedes the export)", prov.exported)
		}
		if _, serr := os.Stat(client.StateRoot()); serr != nil {
			t.Errorf("state tree must survive the refusal: %v", serr)
		}
	})

	t.Run("a candidate replaced mid-run stops at its handoff", func(t *testing.T) {
		// The verified target rides through the destructive call: both
		// candidates prove, p-1 is deleted, and then p-2's reported
		// control-plane container changes before its deletion — the
		// provider's node selection validates the verified container in
		// the same step that supplies what it removes, so the mismatch
		// stops the run inside p-2's handoff instead of deleting by
		// name behind the proof. Delete reports its partial progress;
		// the records stay for the re-run. Lookup order is
		// deterministic: proof p-1, proof p-2, then the per-handoff
		// selections p-1, p-2 — the fourth lookup is p-2's handoff
		// selection.
		cfg := testConfig(t, 2, "minimal")
		prov := newFakeProvisioner("p-1", "p-2")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		client.proofClientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		seedManagedRecord(t, client, "p-1", testInstanceID)
		seedManagedRecord(t, client, "p-2", testInstanceID)
		prov.controlPlaneIDServe = func(cluster string, call int) (string, error) {
			if cluster == "p-2" && call == 4 {
				return "container-swapped", nil
			}
			return fakeControlPlaneID(cluster), nil
		}

		deleted, err := client.Delete(context.Background())
		if err == nil || !strings.Contains(err.Error(), "not among the containers the removal selected") {
			t.Fatalf("Delete with a mid-run swap = (%v, %v), want the handoff refusal", deleted, err)
		}
		if !strings.Contains(err.Error(), "re-run delete") {
			t.Errorf("error %q must name the re-run remedy", err)
		}
		if !slices.Equal(deleted, []string{"p-1"}) {
			t.Errorf("deleted = %v, want [p-1] (the swap stopped the run at p-2's handoff)", deleted)
		}
		// The verified target rode through the successful handoff: the
		// provider was handed the container the proof verified, not
		// just a name.
		if len(prov.deleteHandoffs) != 1 || prov.deleteHandoffs[0].expectedContainerID != fakeControlPlaneID("p-1") {
			t.Errorf("delete handoffs = %+v, want one carrying the verified container of p-1",
				prov.deleteHandoffs)
		}
		if !prov.clusters["p-2"] {
			t.Error("the replaced candidate must survive the refusal")
		}
		if _, serr := os.Stat(client.StateRoot()); serr != nil {
			t.Errorf("state tree must survive the refusal: %v", serr)
		}
		if rec, found, _ := client.store.Record("p-1"); !found {
			t.Errorf("record for p-1 = (%v, %v); the refusal must leave the tree in place", rec, found)
		}
	})

	t.Run("an empty handoff after the proof keeps the tree", func(t *testing.T) {
		// The proof and the handoff each resolve the active context on
		// their own, so the daemon the handoff binds to can differ
		// from the one the proof verified against. The context
		// switches to an empty daemon once the candidate's identity
		// reads are done — the proofClientset seam is the last of
		// them — so the handoff's selection reports nothing: the
		// refusal must keep
		// the tree instead of letting the run report a verified
		// cluster as removed, and the operator re-runs in the
		// intended context.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		client.proofClientset = func(string) (kubernetes.Interface, error) {
			prov.mu.Lock()
			delete(prov.clusters, "p-1")
			prov.mu.Unlock()
			return readyClientset(), nil
		}
		seedManagedRecord(t, client, "p-1", testInstanceID)

		deleted, err := client.Delete(context.Background())
		if err == nil || !strings.Contains(err.Error(), "not among the containers the removal selected") {
			t.Fatalf("Delete with an empty handoff selection = (%v, %v), want the handoff refusal", deleted, err)
		}
		for _, want := range []string{
			"the active Docker context changed between the proof and the removal",
			"select the DOCKER_HOST or docker context it was created in and re-run",
			"re-run delete to re-prove what remains",
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q must name %q", err, want)
			}
		}
		if len(deleted) != 0 || len(prov.deleted) != 0 {
			t.Errorf("deleted = (%v, %v); the refusal must remove nothing", deleted, prov.deleted)
		}
		if _, serr := os.Stat(client.StateRoot()); serr != nil {
			t.Errorf("state tree must survive the refusal: %v", serr)
		}
		if rec, found, _ := client.store.Record("p-1"); !found || rec.InstanceID != testInstanceID {
			t.Errorf("record = (%v, %v); the refusal must leave the tree in place", rec, found)
		}
	})

	t.Run("proof is identity, not node readiness", func(t *testing.T) {
		// A NotReady node over the recorded kube-system UID is still
		// this cluster: the proof compares instance identity, never
		// node health, so a half-down cluster remains deletable.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		client.proofClientset = func(string) (kubernetes.Interface, error) {
			return clientsetFor(testInstanceID, corev1.ConditionFalse), nil
		}
		seedManagedRecord(t, client, "p-1", testInstanceID)

		deleted, err := client.Delete(context.Background())
		if err != nil || !slices.Equal(deleted, []string{"p-1"}) {
			t.Fatalf("Delete over a NotReady node with the matching UID = (%v, %v), want ([p-1], nil)", deleted, err)
		}
	})

	t.Run("one unproven candidate aborts the whole run", func(t *testing.T) {
		cfg := testConfig(t, 2, "minimal")
		prov := newFakeProvisioner("p-1", "p-2")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		client.proofClientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		seedManagedRecord(t, client, "p-1", testInstanceID)
		// p-2 has no record.

		_, err := client.Delete(context.Background())
		if err == nil || !errors.Is(err, ErrUnproven) {
			t.Fatalf("Delete with one unproven candidate = %v, want the refusal", err)
		}
		if !prov.clusters["p-1"] || !prov.clusters["p-2"] || len(prov.deleted) != 0 {
			t.Error("nothing may be deleted when one candidate is unproven")
		}
		if rec, found, _ := client.store.Record("p-1"); !found || rec.InstanceID != testInstanceID {
			t.Errorf("record = (%v, %v); the refusal must leave state intact", rec, found)
		}
		if _, serr := os.Stat(client.StateRoot()); serr != nil {
			t.Errorf("state tree must survive the refusal: %v", serr)
		}
	})

	t.Run("an unsafe cached kubeconfig refuses before anything is deleted", func(t *testing.T) {
		// Both candidates would prove out through the provider's
		// export, but p-2's cached kubeconfig is world-readable: the
		// tree-content preflight would refuse it mid-run, after p-1
		// is already gone. The preflight runs for every candidate
		// before any deletion — plain runs and recover runs alike —
		// so the run refuses whole instead.
		cfg := testConfig(t, 2, "minimal")
		prov := newFakeProvisioner("p-1", "p-2")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		client.proofClientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		seedManagedRecord(t, client, "p-1", testInstanceID)
		seedManagedRecord(t, client, "p-2", testInstanceID)
		if err := os.Chmod(filepath.Join(client.StateRoot(), "clusters", "p-2", "kubeconfig"), 0o644); err != nil {
			t.Fatal(err)
		}

		_, err := client.Delete(context.Background())
		if err == nil || !strings.Contains(err.Error(), "0600") {
			t.Fatalf("Delete over an unsafe cached kubeconfig = %v, want the pre-run refusal carrying the 0600 remedy", err)
		}
		if errors.Is(err, ErrUnproven) {
			t.Errorf("error %v wraps ErrUnproven; the unsafe cache is a tree-content refusal, not an ownership one — --recover hits the same wall", err)
		}
		if len(prov.deleted) != 0 {
			t.Errorf("deleted = %v, want no provider deletions", prov.deleted)
		}
		if !prov.clusters["p-1"] || !prov.clusters["p-2"] {
			t.Error("both clusters must survive the refusal")
		}
		if _, serr := os.Stat(client.StateRoot()); serr != nil {
			t.Errorf("state tree must survive the refusal: %v", serr)
		}
	})

	t.Run("a malformed cached kubeconfig does not block the delete", func(t *testing.T) {
		// kind's own delete — the --recover path — attempts its
		// kubeconfig work first (lock, read, strip the deleted
		// cluster's entries, write back) and removes the nodes even
		// when that work fails, returning the saved error only
		// afterwards. A cache kind can read but not rewrite (a
		// null-keyed unknown mapping, say) or cannot read at all would
		// therefore delete p-1 and then fail the run, stranding p-2
		// with a half-reported deletion — and no read-side preflight
		// could foretell the rewrite. The deletion therefore never
		// hands the provider the cache: the verified path removes
		// containers by ID with no kubeconfig at all, and --recover
		// gets a scratch path outside the tree — so no cache content
		// can gate the run, and the whole tree is removed on success
		// anyway.
		for shape, bad := range map[string]string{
			"undecodable yaml":               "not: [a kubeconfig",
			"cyclic anchor":                  "a: &x\n  b: *x\n" + fakeKindKubeconfig,
			"cycle in a cluster unknown key": "clusters:\n- name: n\n  cluster:\n    server: x\n    extra: &x\n      b: *x\n",
			"alias bomb":                     aliasBomb(),
			"null-keyed unknown mapping":     "extra:\n  ? ~\n  : v\n" + fakeKindKubeconfig,
		} {
			t.Run(shape, func(t *testing.T) {
				cfg := testConfig(t, 2, "minimal")
				prov := newFakeProvisioner("p-1", "p-2")
				client := newTestClient(t, cfg, layers.NewRegistry(), prov)
				client.proofClientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
				seedManagedRecord(t, client, "p-1", testInstanceID)
				seedManagedRecord(t, client, "p-2", testInstanceID)
				badPath := filepath.Join(client.StateRoot(), "clusters", "p-2", "kubeconfig")
				if err := os.WriteFile(badPath, []byte(bad), 0o600); err != nil {
					t.Fatal(err)
				}

				deleted, err := client.Delete(context.Background())
				if err != nil || !slices.Equal(deleted, []string{"p-1", "p-2"}) {
					t.Fatalf("Delete over a malformed cached kubeconfig (%s) = (%v, %v), want both clusters deleted", shape, deleted, err)
				}
				if len(prov.deleteHandoffs) != 2 {
					t.Fatalf("provider was handed %d delete calls, want 2", len(prov.deleteHandoffs))
				}
				for _, handed := range prov.deleteHandoffs {
					// The plain run allocates no handoff at all: the
					// verified removal reads no kubeconfig.
					if handed.kubeconfigPath != "" {
						t.Errorf("the plain run handed the provider the kubeconfig path %q; the verified removal allocates none", handed.kubeconfigPath)
					}
					if handed.expectedContainerID == "" {
						t.Errorf("the plain run must carry the verified target through the deletion")
					}
				}
				if _, serr := os.Stat(client.StateRoot()); !os.IsNotExist(serr) {
					t.Error("state dir must be removed by the delete")
				}
			})
		}
	})

	t.Run("recover over a malformed cached kubeconfig still hands kind a scratch path", func(t *testing.T) {
		// The recovery path keeps the scratch handoff: kind's own
		// delete does its kubeconfig work against it, never against
		// the package-owned cache, so a malformed cache cannot gate
		// the recovery either.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		seedManagedRecord(t, client, "p-1", testInstanceID)
		badPath := filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig")
		if err := os.WriteFile(badPath, []byte("extra:\n  ? ~\n  : v\n"+fakeKindKubeconfig), 0o600); err != nil {
			t.Fatal(err)
		}

		deleted, err := client.Delete(context.Background(), DeleteOptions{Recover: true})
		if err != nil || !slices.Equal(deleted, []string{"p-1"}) {
			t.Fatalf("recover Delete over a malformed cached kubeconfig = (%v, %v), want ([p-1], nil)", deleted, err)
		}
		if len(prov.deleteHandoffs) != 1 {
			t.Fatalf("provider was handed %d delete calls, want 1", len(prov.deleteHandoffs))
		}
		assertScratchHandoff(t, prov.deleteHandoffs[0], client.StateRoot(), badPath)
		if prov.deleteHandoffs[0].expectedContainerID != "" {
			t.Errorf("the recovery run must carry no verified target (the proof was waived)")
		}
	})

	t.Run("a truncated but decodable cached kubeconfig does not block the delete", func(t *testing.T) {
		// A cut that leaves valid YAML is just content now: nothing in
		// the run decodes the cache, so any byte shape proceeds.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		client.proofClientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		seedManagedRecord(t, client, "p-1", testInstanceID)
		if err := os.WriteFile(filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig"), []byte("apiVersion: v1\nkind: Conf"), 0o600); err != nil {
			t.Fatal(err)
		}

		deleted, err := client.Delete(context.Background())
		if err != nil || !slices.Equal(deleted, []string{"p-1"}) {
			t.Fatalf("Delete over a valid-but-partial cache = (%v, %v), want the deletion", deleted, err)
		}
		if len(prov.deleted) != 1 || prov.deleted[0] != "p-1" {
			t.Errorf("deleted = %v, want [p-1]", prov.deleted)
		}
	})

	t.Run("a bound pending record deletes via plain delete", func(t *testing.T) {
		// Pending status alone is not the --recover shape: a record
		// bound to the live instance proves ownership, so the plain
		// run deletes it — only the unbound record needs --recover.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		client.proofClientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		if err := client.store.WriteRecord(state.Record{
			Name: "p-1", Status: state.StatusPending, InstanceID: testInstanceID,
			ControlPlaneContainerID: fakeControlPlaneID("p-1"),
		}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig"), []byte(fakeKindKubeconfig), 0o600); err != nil {
			t.Fatal(err)
		}

		deleted, err := client.Delete(context.Background())
		if err != nil || !slices.Equal(deleted, []string{"p-1"}) {
			t.Fatalf("plain Delete of a bound pending record = (%v, %v), want ([p-1], nil)", deleted, err)
		}
		if _, serr := os.Stat(client.StateRoot()); !os.IsNotExist(serr) {
			t.Error("state dir must be removed by the plain delete")
		}
	})

	t.Run("recover removes what the refusal protected", func(t *testing.T) {
		// The interrupted-create shape: an unbound pending record and
		// its live cluster. Plain delete refuses; recover removes both
		// halves and stays idempotent.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		if err := client.store.WriteRecord(state.Record{
			Name: "p-1", Status: state.StatusPending, // unbound
		}); err != nil {
			t.Fatal(err)
		}

		_, err := client.Delete(context.Background())
		if err == nil || !errors.Is(err, ErrUnproven) || !strings.Contains(err.Error(), "not bound") {
			t.Fatalf("plain Delete against the unbound record = %v, want the unbound refusal", err)
		}
		deleted, err := client.Delete(context.Background(), DeleteOptions{Recover: true})
		if err != nil || !slices.Equal(deleted, []string{"p-1"}) {
			t.Fatalf("recover Delete = (%v, %v), want ([p-1], nil)", deleted, err)
		}
		if _, serr := os.Stat(client.StateRoot()); !os.IsNotExist(serr) {
			t.Error("state dir must be removed by the recovery")
		}
		if deleted, err := client.Delete(context.Background(), DeleteOptions{Recover: true}); err != nil || len(deleted) != 0 {
			t.Errorf("second recover Delete = (%v, %v), want (none, nil)", deleted, err)
		}
	})

	t.Run("recover keeps the exact-shape filter with foreign names present", func(t *testing.T) {
		// Recover skips the ownership proof, never the name filter:
		// only <prefix>-<positive integer> clusters are removed, and
		// overlapping foreign names survive the recovery run too.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1", "p-01", "p-1a", "p-dev-1", "px-1", "other-1")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)

		deleted, err := client.Delete(context.Background(), DeleteOptions{Recover: true})
		if err != nil || !slices.Equal(deleted, []string{"p-1"}) {
			t.Fatalf("recover Delete = (%v, %v), want ([p-1], nil)", deleted, err)
		}
		for _, kept := range []string{"p-01", "p-1a", "p-dev-1", "px-1", "other-1"} {
			if !prov.clusters[kept] {
				t.Errorf("cluster %s must not be touched in recover mode (not a generated name for prefix p)", kept)
			}
		}
	})

	t.Run("recover still refuses a group-writable kubeconfig", func(t *testing.T) {
		// Recover skips the ownership proof, never the kubeconfig
		// preflight: a shared kubeconfig is refused with its 0600
		// remedy, and nothing is deleted.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		seedManagedRecord(t, client, "p-1", testInstanceID)
		if err := os.Chmod(filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig"), 0o640); err != nil {
			t.Fatal(err)
		}

		_, err := client.Delete(context.Background(), DeleteOptions{Recover: true})
		if err == nil {
			t.Fatal("recover Delete over a group-writable kubeconfig succeeded; the cache preflight must refuse")
		}
		if !strings.Contains(err.Error(), "0600") {
			t.Errorf("error %q must carry the 0600 remedy", err)
		}
		if !prov.clusters["p-1"] || len(prov.deleted) != 0 {
			t.Error("the cluster must survive the refusal, nothing deleted")
		}
	})

	t.Run("bound leftovers from a larger count still delete", func(t *testing.T) {
		// p-2 is beyond this config's count but carries a bound
		// record, as a create with a larger count left behind.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1", "p-2")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		client.proofClientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		seedManagedRecord(t, client, "p-1", testInstanceID)
		seedManagedRecord(t, client, "p-2", testInstanceID)

		deleted, err := client.Delete(context.Background())
		if err != nil || !slices.Equal(deleted, []string{"p-1", "p-2"}) {
			t.Fatalf("Delete with a bound leftover = (%v, %v), want both clusters", deleted, err)
		}
	})

	t.Run("records whose clusters are gone are cleaned up", func(t *testing.T) {
		// Nothing live: the tree (absent-cluster records included) is
		// removed without needing any proof. The cache is overwritten
		// with bytes that do not parse, so the record cannot answer —
		// the genuinely-gone shape the empty-daemon probe must keep
		// passing.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner()
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		seedManagedRecord(t, client, "p-1", testInstanceID)
		if err := os.WriteFile(filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig"), []byte("not a kubeconfig"), 0o600); err != nil {
			t.Fatal(err)
		}

		deleted, err := client.Delete(context.Background())
		if err != nil || len(deleted) != 0 {
			t.Fatalf("Delete with only records = (%v, %v), want (none, nil)", deleted, err)
		}
		if _, serr := os.Stat(client.StateRoot()); !os.IsNotExist(serr) {
			t.Error("the record tree must be removed with nothing live")
		}
	})

	t.Run("a record whose kubeconfig is absent still cleans up", func(t *testing.T) {
		// The other dead shape: a bound record whose cluster directory
		// carries no kubeconfig at all — the probe counts it dead and
		// the genuinely-gone cleanup keeps working.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner()
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		if err := client.store.WriteRecord(state.Record{
			Name: "p-1", Status: state.StatusComplete, InstanceID: testInstanceID,
		}); err != nil {
			t.Fatal(err)
		}

		deleted, err := client.Delete(context.Background())
		if err != nil || len(deleted) != 0 {
			t.Fatalf("Delete with a kubeconfig-less record = (%v, %v), want (none, nil)", deleted, err)
		}
		if _, serr := os.Stat(client.StateRoot()); !os.IsNotExist(serr) {
			t.Error("the record tree must be removed with nothing live")
		}
	})

	t.Run("wrong context: an empty daemon with a live recorded cluster keeps the records", func(t *testing.T) {
		// The other wrong-context hole: the selected daemon lists no
		// generated-shape cluster, but a recorded cluster still
		// answers through its state kubeconfig — it is live under
		// another daemon or context, and erasing the records would
		// strand it. The answer here is a 200 whose body no
		// Kubernetes client could decode: liveness is the receipt of
		// the response, never its content. The refusal names the
		// answering record and the wrong-context remedy; nothing is
		// deleted.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner()
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		api := liveEndpoint(t, http.StatusOK, "<html>not a kubernetes response</html>")
		seedManagedRecord(t, client, "p-1", testInstanceID)
		cache := filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig")
		if err := os.WriteFile(cache, []byte(kubeconfigForServer(api.URL)), 0o600); err != nil {
			t.Fatal(err)
		}

		deleted, err := client.Delete(context.Background())
		if err == nil {
			t.Fatal("Delete with nothing live and an answering record succeeded; want the refusal")
		}
		if errors.Is(err, ErrUnproven) {
			t.Errorf("error %v wraps ErrUnproven; the empty-daemon refusal is a plain error — --recover would erase the records without removing any cluster", err)
		}
		if !strings.Contains(err.Error(), "p-1") {
			t.Errorf("error %q must name the answering record", err)
		}
		if !strings.Contains(err.Error(), "DOCKER_HOST") || !strings.Contains(err.Error(), "docker context") {
			t.Errorf("error %q must carry the wrong-context remedy", err)
		}
		if len(deleted) != 0 {
			t.Errorf("deleted = %v, want nothing deleted", deleted)
		}
		if _, serr := os.Stat(client.StateRoot()); serr != nil {
			t.Errorf("the state tree must survive the refusal: %v", serr)
		}
		if rec, found, rerr := client.store.Record("p-1"); rerr != nil || !found || rec.InstanceID != testInstanceID {
			t.Errorf("record = (%v, %v, %v); the refusal must leave it intact", rec, found, rerr)
		}
	})

	t.Run("wrong context: an empty daemon with a live record-less cache keeps the tree", func(t *testing.T) {
		// The interrupted first create: the fresh path publishes its
		// own export before the record write, so a run that dies or
		// fails between the two leaves an answering cache with no
		// record naming it. A probe that enumerated records saw
		// nothing here and the cleanup erased the only local export
		// while the cluster still answered; the probe enumerates
		// caches, recorded or not, so the answer refuses the cleanup
		// and keeps cache and tree for the context fix.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner()
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		api := liveEndpoint(t, http.StatusOK, "<html>not a kubernetes response</html>")
		// The cache lands through the same publish the interrupted
		// create used, so the fixture is the shape that run left.
		staged := filepath.Join(t.TempDir(), "staged-kubeconfig")
		original := []byte(kubeconfigForServer(api.URL))
		if err := os.WriteFile(staged, original, 0o600); err != nil {
			t.Fatal(err)
		}
		tree, err := client.store.OpenTree()
		if err != nil {
			t.Fatal(err)
		}
		if err := tree.PublishKubeconfig("p-1", staged); err != nil {
			t.Fatal(err)
		}
		cache := filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig")

		deleted, err := client.Delete(context.Background())
		if err == nil {
			t.Fatal("Delete with nothing live and an answering record-less cache succeeded; want the refusal")
		}
		if errors.Is(err, ErrUnproven) {
			t.Errorf("error %v wraps ErrUnproven; the empty-daemon refusal is a plain error — --recover would erase the only local export without removing any cluster", err)
		}
		if !strings.Contains(err.Error(), "p-1") {
			t.Errorf("error %q must name the answering cache's cluster", err)
		}
		if !strings.Contains(err.Error(), "DOCKER_HOST") || !strings.Contains(err.Error(), "docker context") {
			t.Errorf("error %q must carry the wrong-context remedy", err)
		}
		if len(deleted) != 0 {
			t.Errorf("deleted = %v, want nothing deleted", deleted)
		}
		if b, rerr := os.ReadFile(cache); rerr != nil || !bytes.Equal(b, original) {
			t.Errorf("cached kubeconfig = (%q, %v); the refusal must leave the only local export intact", b, rerr)
		}
		if _, serr := os.Stat(client.StateRoot()); serr != nil {
			t.Errorf("the state tree must survive the refusal: %v", serr)
		}
	})

	t.Run("a record-less dead cache still cleans up", func(t *testing.T) {
		// The genuinely-gone side of the cache-based enumeration: a
		// cache with no record whose endpoint is dead is exactly the
		// leftover the cleanup exists to remove — the kubeconfig
		// command's export of a deleted cluster, or an interrupted
		// create's own leftover once its cluster was removed outside
		// kind-ocp. The probe now sees it; dead reads dead, and the
		// tree still goes.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner()
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		staged := filepath.Join(t.TempDir(), "staged-kubeconfig")
		if err := os.WriteFile(staged, []byte(kubeconfigForServer(closedPort(t))), 0o600); err != nil {
			t.Fatal(err)
		}
		tree, err := client.store.OpenTree()
		if err != nil {
			t.Fatal(err)
		}
		if err := tree.PublishKubeconfig("p-1", staged); err != nil {
			t.Fatal(err)
		}

		deleted, err := client.Delete(context.Background())
		if err != nil || len(deleted) != 0 {
			t.Fatalf("Delete with a dead record-less cache = (%v, %v), want (none, nil)", deleted, err)
		}
		if _, serr := os.Stat(client.StateRoot()); !os.IsNotExist(serr) {
			t.Error("the tree must be removed with nothing live")
		}
	})

	t.Run("recover still erases a live record-less cache's tree", func(t *testing.T) {
		// --recover skips the ownership proof, the empty-daemon probe
		// included: an answering record-less cache must not block the
		// recovery cleanup — the operator asked for the erase.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner()
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		api := liveEndpoint(t, http.StatusOK, "<html>not a kubernetes response</html>")
		staged := filepath.Join(t.TempDir(), "staged-kubeconfig")
		if err := os.WriteFile(staged, []byte(kubeconfigForServer(api.URL)), 0o600); err != nil {
			t.Fatal(err)
		}
		tree, err := client.store.OpenTree()
		if err != nil {
			t.Fatal(err)
		}
		if err := tree.PublishKubeconfig("p-1", staged); err != nil {
			t.Fatal(err)
		}

		deleted, err := client.Delete(context.Background(), DeleteOptions{Recover: true})
		if err != nil || len(deleted) != 0 {
			t.Fatalf("recover Delete over an answering record-less cache = (%v, %v), want (none, nil)", deleted, err)
		}
		if _, serr := os.Stat(client.StateRoot()); !os.IsNotExist(serr) {
			t.Error("recover must still erase the tree")
		}
	})

	t.Run("the empty-daemon refusal is answer-based, not match-based", func(t *testing.T) {
		// The endpoint answering is a foreign cluster — a different
		// instance UID than the record — and the refusal fires
		// without ever comparing: the probe reads no identity through
		// the state kubeconfig, so no answer's content can read as
		// "not ours, erase the records". --recover would merely erase
		// the records here, so the refusal is a plain error, never
		// the --recover shape.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner()
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		api := liveEndpoint(t, http.StatusOK,
			`{"kind":"Namespace","apiVersion":"v1","metadata":{"name":"kube-system","uid":"uid-foreign"}}`)
		seedManagedRecord(t, client, "p-1", testInstanceID)
		cache := filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig")
		if err := os.WriteFile(cache, []byte(kubeconfigForServer(api.URL)), 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := client.Delete(context.Background()); err == nil || errors.Is(err, ErrUnproven) {
			t.Fatalf("Delete with a foreign answer through the state kubeconfig = %v, want the plain refusal", err)
		}
		if _, serr := os.Stat(client.StateRoot()); serr != nil {
			t.Errorf("the state tree must survive the refusal: %v", serr)
		}
	})

	t.Run("the empty-daemon refusal names the first answering cache in sorted order", func(t *testing.T) {
		// Two caches answer; the refusal names the first in sorted
		// order and short-circuits, so it is deterministic.
		cfg := testConfig(t, 2, "minimal")
		prov := newFakeProvisioner()
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		api := forbiddenAPIServer(t, http.StatusForbidden)
		seedManagedRecord(t, client, "p-2", testInstanceID)
		seedManagedRecord(t, client, "p-10", testInstanceID)
		for _, name := range []string{"p-2", "p-10"} {
			cache := filepath.Join(client.StateRoot(), "clusters", name, "kubeconfig")
			if err := os.WriteFile(cache, []byte(kubeconfigForServer(api.URL)), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		_, err := client.Delete(context.Background())
		if err == nil || errors.Is(err, ErrUnproven) {
			t.Fatalf("Delete with two answering caches = %v, want the plain refusal", err)
		}
		if !strings.Contains(err.Error(), "kubeconfig cached for p-10") {
			t.Errorf("error %q must name p-10, the first offender in sorted order", err)
		}
	})

	t.Run("an endpoint answering with an unauthorized or forbidden status keeps the records", func(t *testing.T) {
		// A live endpoint that answers 401/403 is an answer, not "no
		// answer". Reading the refused status as dead erased the
		// records of a cluster that was still answering — this is the
		// gap pinned here, through the real transport the probe reads.
		for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
			t.Run(fmt.Sprintf("status %d", code), func(t *testing.T) {
				cfg := testConfig(t, 1, "minimal")
				prov := newFakeProvisioner()
				client := newTestClient(t, cfg, layers.NewRegistry(), prov)
				api := forbiddenAPIServer(t, code)
				seedManagedRecord(t, client, "p-1", testInstanceID)
				cache := filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig")
				if err := os.WriteFile(cache, []byte(kubeconfigForServer(api.URL)), 0o600); err != nil {
					t.Fatal(err)
				}

				deleted, err := client.Delete(context.Background())
				if err == nil {
					t.Fatal("Delete with a 401/403-answering record succeeded; want the refusal")
				}
				if errors.Is(err, ErrUnproven) {
					t.Errorf("error %v wraps ErrUnproven; the empty-daemon refusal is a plain error", err)
				}
				if !strings.Contains(err.Error(), "p-1") || !strings.Contains(err.Error(), "DOCKER_HOST") {
					t.Errorf("error %q must name the record and the wrong-context remedy", err)
				}
				if len(deleted) != 0 {
					t.Errorf("deleted = %v, want nothing deleted", deleted)
				}
				if _, serr := os.Stat(client.StateRoot()); serr != nil {
					t.Errorf("the state tree must survive the refusal: %v", serr)
				}
			})
		}
	})

	t.Run("an answer truncated mid-body still keeps the records", func(t *testing.T) {
		// The review-gate probe's shape, end to end: the server sends
		// 403 headers, the start of a Status body, then kills the
		// connection. The typed client cannot turn that into a read;
		// the probe never needed to — receipt of the headers is the
		// verdict, so the records stay.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner()
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", "1024")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"kind":"Status"`)
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler) // slam the connection mid-body
		}))
		t.Cleanup(api.Close)
		seedManagedRecord(t, client, "p-1", testInstanceID)
		cache := filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig")
		if err := os.WriteFile(cache, []byte(kubeconfigForServer(api.URL)), 0o600); err != nil {
			t.Fatal(err)
		}

		deleted, err := client.Delete(context.Background())
		if err == nil || len(deleted) != 0 {
			t.Fatalf("Delete with a truncated 403 answer = (%v, %v), want the refusal", deleted, err)
		}
		if _, serr := os.Stat(client.StateRoot()); serr != nil {
			t.Errorf("the state tree must survive the refusal: %v", serr)
		}
	})

	t.Run("an answer whose redirect Location cannot be parsed still keeps the records", func(t *testing.T) {
		// The review gate's shape: http.Client parses a redirect's
		// Location before any CheckRedirect hook runs, and an
		// unparseable Location made the probe read the live endpoint
		// dead — erasing records a live cluster still needed. The
		// endpoint's 307 is itself the answer; nothing in the probe
		// ever looks at its Location.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner()
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "://[unparseable")
			w.WriteHeader(http.StatusTemporaryRedirect)
		}))
		t.Cleanup(api.Close)
		seedManagedRecord(t, client, "p-1", testInstanceID)
		cache := filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig")
		if err := os.WriteFile(cache, []byte(kubeconfigForServer(api.URL)), 0o600); err != nil {
			t.Fatal(err)
		}

		deleted, err := client.Delete(context.Background())
		if err == nil || len(deleted) != 0 {
			t.Fatalf("Delete with a 307 whose Location cannot be parsed = (%v, %v), want the refusal", deleted, err)
		}
		if errors.Is(err, ErrUnproven) {
			t.Errorf("error %v wraps ErrUnproven; the empty-daemon refusal is a plain error", err)
		}
		if !strings.Contains(err.Error(), "p-1") || !strings.Contains(err.Error(), "DOCKER_HOST") {
			t.Errorf("error %q must name the record and the wrong-context remedy", err)
		}
		if _, serr := os.Stat(client.StateRoot()); serr != nil {
			t.Errorf("the state tree must survive the refusal: %v", serr)
		}
	})

	t.Run("an endpoint that does not answer still cleans up through the real transport", func(t *testing.T) {
		// The other side of the distinction, same transport: a closed
		// port is a connection failure, not an API answer, so the
		// genuinely-gone cleanup keeps working.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner()
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		seedManagedRecord(t, client, "p-1", testInstanceID)
		cache := filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig")
		if err := os.WriteFile(cache, []byte(kubeconfigForServer(closedPort(t))), 0o600); err != nil {
			t.Fatal(err)
		}

		deleted, err := client.Delete(context.Background())
		if err != nil || len(deleted) != 0 {
			t.Fatalf("Delete with an unanswering endpoint = (%v, %v), want (none, nil)", deleted, err)
		}
		if _, serr := os.Stat(client.StateRoot()); !os.IsNotExist(serr) {
			t.Error("the record tree must be removed with nothing answering")
		}
	})

	t.Run("a damaged record with a dead cache cleans up", func(t *testing.T) {
		// The enumeration behind the probe is by record-file
		// presence, not content: a truncated record still names a
		// cluster whose kubeconfig must be probed, and a dead probe
		// keeps the genuinely-gone cleanup working. Parsing the
		// record here would strand a genuinely-gone tree behind a
		// JSON error.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner()
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		seedManagedRecord(t, client, "p-1", testInstanceID)
		recordPath := filepath.Join(client.StateRoot(), "clusters", "p-1", "record.json")
		if err := os.WriteFile(recordPath, []byte(`{"name": "p-1", `), 0o600); err != nil {
			t.Fatal(err)
		}
		cache := filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig")
		if err := os.WriteFile(cache, []byte(kubeconfigForServer(closedPort(t))), 0o600); err != nil {
			t.Fatal(err)
		}

		deleted, err := client.Delete(context.Background())
		if err != nil || len(deleted) != 0 {
			t.Fatalf("Delete with a damaged record and a dead cache = (%v, %v), want (none, nil)", deleted, err)
		}
		if _, serr := os.Stat(client.StateRoot()); !os.IsNotExist(serr) {
			t.Error("the damaged-record tree must be removed with nothing answering")
		}
	})

	t.Run("a damaged record with an answering cache still refuses", func(t *testing.T) {
		// The same damaged record, but the endpoint answers: the
		// refusal must fire — the records may back a live cluster
		// whatever their own bytes say.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner()
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		seedManagedRecord(t, client, "p-1", testInstanceID)
		recordPath := filepath.Join(client.StateRoot(), "clusters", "p-1", "record.json")
		if err := os.WriteFile(recordPath, []byte(`{"name": "p-1", `), 0o600); err != nil {
			t.Fatal(err)
		}
		api := forbiddenAPIServer(t, http.StatusForbidden)
		cache := filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig")
		if err := os.WriteFile(cache, []byte(kubeconfigForServer(api.URL)), 0o600); err != nil {
			t.Fatal(err)
		}

		deleted, err := client.Delete(context.Background())
		if err == nil || len(deleted) != 0 {
			t.Fatalf("Delete with a damaged record and an answering endpoint = (%v, %v), want the refusal", deleted, err)
		}
		if _, serr := os.Stat(client.StateRoot()); serr != nil {
			t.Errorf("the state tree must survive the refusal: %v", serr)
		}
	})

	t.Run("a canceled run does not erase records it failed to probe", func(t *testing.T) {
		// The caller's context ends while the probe is in flight: the
		// probe reaches no verdict, and reading "no answer" into
		// "genuinely gone" would erase the records of a cluster that
		// may be live, so the run fails closed with the context error
		// and the tree stays. The server cancels the caller the
		// moment the probe's request arrives, then holds the response
		// open — no headers ever reach the client, the way a real
		// transport behaves when the caller gives up mid-read.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner()
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		seedManagedRecord(t, client, "p-1", testInstanceID)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		api := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			cancel() // the caller gives up with the probe in flight
			<-r.Context().Done()
		}))
		t.Cleanup(api.Close)
		cache := filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig")
		if err := os.WriteFile(cache, []byte(kubeconfigForServer(api.URL)), 0o600); err != nil {
			t.Fatal(err)
		}

		_, err := client.Delete(ctx)
		if err == nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("Delete canceled mid-probe = %v, want the context error", err)
		}
		if _, serr := os.Stat(client.StateRoot()); serr != nil {
			t.Errorf("the state tree must survive the canceled run: %v", serr)
		}
		if rec, found, rerr := client.store.Record("p-1"); rerr != nil || !found || rec.InstanceID != testInstanceID {
			t.Errorf("record = (%v, %v, %v); the canceled run must leave it intact", rec, found, rerr)
		}
		if len(prov.deleted) != 0 {
			t.Errorf("deleted = %v, want nothing deleted", prov.deleted)
		}
	})

	t.Run("a canceled plain run does not remove the state tree", func(t *testing.T) {
		// Cancellation lands after the proof and the deletions,
		// before the cleanup: the run must not erase records it can
		// no longer vouch for. The fake's Delete ignores the canceled
		// context, which isolates the pre-cleanup abort the way a
		// cancel landing in the gap before the cleanup would.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		seedManagedRecord(t, client, "p-1", testInstanceID)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		client.proofClientset = func(string) (kubernetes.Interface, error) {
			cancel() // the caller gives up mid-run
			return readyClientset(), nil
		}

		deleted, err := client.Delete(ctx)
		if err == nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("Delete canceled before its cleanup = %v, want the context error", err)
		}
		if !slices.Equal(deleted, []string{"p-1"}) {
			t.Errorf("deleted = %v, want the proven deletion to have run", deleted)
		}
		if _, serr := os.Stat(client.StateRoot()); serr != nil {
			t.Errorf("the state tree must survive the canceled run: %v", serr)
		}
	})

	t.Run("recover with empty candidates still erases the tree", func(t *testing.T) {
		// The empty-daemon probe is part of the ownership proof
		// --recover skips: an answering record must not block the
		// recovery cleanup.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner()
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		seedManagedRecord(t, client, "p-1", testInstanceID)

		deleted, err := client.Delete(context.Background(), DeleteOptions{Recover: true})
		if err != nil || len(deleted) != 0 {
			t.Fatalf("recover Delete with an answering record = (%v, %v), want (none, nil)", deleted, err)
		}
		if _, serr := os.Stat(client.StateRoot()); !os.IsNotExist(serr) {
			t.Error("recover must still erase the tree")
		}
	})
}

func TestListMergesStateAndProvider(t *testing.T) {
	cfg := testConfig(t, 2, "minimal")
	prov := newFakeProvisioner("p-1", "other-1")
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)
	if err := client.store.WriteRecord(state.Record{
		Name: "p-2", Context: "kind-p-2", Profile: "full", Layers: []string{"olm"}, Status: state.StatusComplete,
	}); err != nil {
		t.Fatal(err)
	}

	infos, err := client.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 2 {
		t.Fatalf("got %d infos, want 2", len(infos))
	}
	// p-1: running, unmanaged (no record).
	if infos[0].Name != "p-1" || infos[0].State != "running" || infos[0].Managed || infos[0].Status != "" {
		t.Errorf("infos[0] = %+v", infos[0])
	}
	// p-2: recorded but cluster gone.
	if infos[1].Name != "p-2" || infos[1].State != "missing" || !infos[1].Managed ||
		infos[1].Profile != "full" || infos[1].Status != state.StatusComplete {
		t.Errorf("infos[1] = %+v", infos[1])
	}
}

func TestKubeconfigRejectsNonGeneratedNames(t *testing.T) {
	cfg := testConfig(t, 1, "minimal")
	prov := newFakeProvisioner("p-1")
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)

	for _, bad := range []string{"../../etc/passwd", "p", "p-0", "p-1a", "other-1"} {
		if _, err := client.Kubeconfig(context.Background(), bad); err == nil {
			t.Errorf("Kubeconfig(%q) = nil error, want rejection before any state path is built", bad)
		}
	}
	// Unknown but well-formed name: still an error, naming the prefix.
	if _, err := client.Kubeconfig(context.Background(), "p-2"); err == nil ||
		!strings.Contains(err.Error(), "unknown cluster") {
		t.Errorf("Kubeconfig(p-2) error = %v, want unknown-cluster", err)
	}
	// A live cluster exports fine even without a record. The returned
	// path is symlink-resolved, so compare against the resolved state
	// root (t.TempDir paths sit under macOS's /var symlink).
	path, err := client.Kubeconfig(context.Background(), "p-1")
	if err != nil {
		t.Fatalf("Kubeconfig(p-1) = %v, want success", err)
	}
	resolvedRoot, err := filepath.EvalSymlinks(client.StateRoot())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(path, resolvedRoot+string(filepath.Separator)) {
		t.Errorf("path %s is not under the resolved state root %s", path, resolvedRoot)
	}
}

// TestCachedKubeconfig pins the JSON output's kubeconfig lookup: the
// state copy's walk-verified path — the identical string Kubeconfig
// prints — with no re-export, no error when no copy exists, and a
// fail-closed error when the copy does not verify.
func TestCachedKubeconfig(t *testing.T) {
	t.Run("rejects names that are not generated for the prefix", func(t *testing.T) {
		cfg := testConfig(t, 1, "minimal")
		client := newTestClient(t, cfg, layers.NewRegistry(), newFakeProvisioner("p-1"))
		for _, bad := range []string{"../../etc/passwd", "p", "p-0", "p-1a", "other-1"} {
			if _, _, err := client.CachedKubeconfig(bad); err == nil {
				t.Errorf("CachedKubeconfig(%q) = nil error, want rejection before any state path is built", bad)
			}
		}
	})

	t.Run("no state at all is absent, not an error, and never exports", func(t *testing.T) {
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		path, found, err := client.CachedKubeconfig("p-1")
		if err != nil {
			t.Fatalf("CachedKubeconfig(p-1) = %v, want no error when nothing exists", err)
		}
		if found || path != "" {
			t.Errorf("CachedKubeconfig(p-1) = (%q, %v), want (\"\", false)", path, found)
		}
		if len(prov.exported) != 0 {
			t.Errorf("the lookup exported %v; it must never re-export", prov.exported)
		}
	})

	t.Run("a present copy returns the path Kubeconfig prints", func(t *testing.T) {
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		path, err := client.store.KubeconfigPath("p-1")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("kubeconfig"), 0o600); err != nil {
			t.Fatal(err)
		}
		cached, found, err := client.CachedKubeconfig("p-1")
		if err != nil || !found {
			t.Fatalf("CachedKubeconfig(p-1) = (%q, %v, %v), want the cached path", cached, found, err)
		}
		printed, err := client.Kubeconfig(context.Background(), "p-1")
		if err != nil {
			t.Fatalf("Kubeconfig(p-1): %v", err)
		}
		if cached != printed {
			t.Errorf("cached path %q != the kubeconfig command's path %q", cached, printed)
		}
		if len(prov.exported) != 0 {
			t.Errorf("the lookup exported %v; it must never re-export", prov.exported)
		}
	})

	t.Run("a copy that does not verify fails closed", func(t *testing.T) {
		cfg := testConfig(t, 1, "minimal")
		client := newTestClient(t, cfg, layers.NewRegistry(), newFakeProvisioner("p-1"))
		path, err := client.store.KubeconfigPath("p-1")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("kubeconfig"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, found, err := client.CachedKubeconfig("p-1")
		if err == nil {
			t.Fatal("CachedKubeconfig must fail on a kubeconfig that does not verify")
		}
		if found {
			t.Error("found must be false on failure")
		}
		if !strings.Contains(err.Error(), "group and other access must be off") {
			t.Errorf("error %q must carry the state boundary's remedy", err)
		}
	})
}

func TestVerifyUnknownClusterName(t *testing.T) {
	cfg := testConfig(t, 1, "minimal")
	prov := newFakeProvisioner("p-1")
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)

	if _, err := client.Verify(context.Background(), []string{"nope"}); err == nil {
		t.Fatal("expected unknown-cluster error")
	}
}

// A repeated name would reach the cross-cluster check as two peers that
// are one cluster — a vacuous PASS — so Verify rejects the repetition
// up front.
func TestVerifyRejectsRepeatedNames(t *testing.T) {
	cfg := testConfig(t, 2, "minimal")
	prov := newFakeProvisioner("p-1", "p-2")
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)
	client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }

	_, err := client.Verify(context.Background(), []string{"p-1", "p-1"})
	if err == nil || !strings.Contains(err.Error(), "more than once") {
		t.Fatalf("Verify(p-1, p-1) = %v, want the repeated-name rejection", err)
	}
	if !strings.Contains(err.Error(), "p-1") {
		t.Errorf("error %q must name the repeated cluster", err)
	}
}

func TestVerifyNoClustersIsError(t *testing.T) {
	cfg := testConfig(t, 1, "minimal")
	prov := newFakeProvisioner()
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)

	if _, err := client.Verify(context.Background(), nil); err == nil {
		t.Fatal("expected an error when no clusters exist")
	}
}

func TestVerifyReportsMissingAndUnmanagedClusters(t *testing.T) {
	cfg := testConfig(t, 2, "minimal")
	prov := newFakeProvisioner("p-1") // p-2 recorded but gone
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)
	if err := client.store.WriteRecord(state.Record{Name: "p-2", Context: "kind-p-2"}); err != nil {
		t.Fatal(err)
	}

	results, err := client.Verify(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var missing, unmanaged int
	for _, r := range results {
		switch {
		case r.Cluster == "p-2" && r.Check == "cluster-running" && r.Status == StatusFail:
			missing++
		case r.Cluster == "p-1" && r.Check == "managed-state" && r.Status == StatusFail:
			unmanaged++
		}
	}
	if missing != 1 {
		t.Errorf("missing-cluster FAIL count = %d, want 1 (results: %v)", missing, results)
	}
	if unmanaged != 1 {
		t.Errorf("unmanaged-cluster FAIL count = %d, want 1 (results: %v)", unmanaged, results)
	}
}

// vanishCluster removes a cluster without a trace: the container and
// the state record both go — exactly the shape that let a lone survivor
// report all-PASS before the count assertion existed.
func vanishCluster(t *testing.T, client *Client, prov *fakeProvisioner, name string) {
	t.Helper()
	prov.mu.Lock()
	delete(prov.clusters, name)
	prov.mu.Unlock()
	kubeconfigPath, err := client.store.KubeconfigPath(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Dir(kubeconfigPath)); err != nil {
		t.Fatal(err)
	}
}

// A cluster whose container and state record both vanish produces no
// verify line at all; the count assertion must FAIL naming the vanished
// cluster while the survivor's checks still run.
func TestVerifyFailsWhenAVanishedClusterLeavesNoTrace(t *testing.T) {
	cfg := testConfig(t, 2, "minimal")
	prov := newFakeProvisioner()
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)
	client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
	if _, err := client.Create(context.Background()); err != nil {
		t.Fatal(err)
	}
	vanishCluster(t, client, prov, "p-2")

	results, err := client.Verify(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	count := findResult(results, cfg.Prefix, expectedClustersCheck)
	if count == nil {
		t.Fatalf("no cluster-count result in %v", results)
	}
	if count.Status != StatusFail {
		t.Fatalf("cluster-count = %s (%s), want FAIL", count.Status, count.Detail)
	}
	for _, want := range []string{"p-2", "re-run the original create command", "--count 2",
		"excludes every missing cluster", "no count create can write excludes p-1"} {
		if !strings.Contains(count.Detail, want) {
			t.Errorf("cluster-count detail %q does not name %q", count.Detail, want)
		}
	}
	if r := findResult(results, "p-1", "nodes-ready"); r == nil || r.Status != StatusPass {
		t.Errorf("p-1 nodes-ready = %+v, want PASS — the vanished sibling must not stop the survivor's checks", r)
	}
	// The vanished cluster is invisible to list; the count line is its only mention.
	for _, r := range results {
		if r.Cluster == "p-2" {
			t.Errorf("result %+v names p-2; a vanished cluster has no per-cluster checks", r)
		}
	}
}

// The count assertion reads what create persisted, never a count a
// verify-time client would resolve: a prefix created with --count 3 and
// verified under count 2 must not FAIL.
func TestVerifyCountAssertionUsesThePersistedExpectationNotTheConfig(t *testing.T) {
	createCfg := testConfig(t, 3, "minimal")
	prov := newFakeProvisioner()
	client := newTestClient(t, createCfg, layers.NewRegistry(), prov)
	client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
	if _, err := client.Create(context.Background()); err != nil {
		t.Fatal(err)
	}

	// A plain verify resolves a different count (2).
	verifyCfg := testConfig(t, 2, "minimal")
	verifyCfg.StateRoot = createCfg.StateRoot
	verifyClient := newTestClient(t, verifyCfg, layers.NewRegistry(), prov)
	verifyClient.clientset = client.clientset
	results, err := verifyClient.Verify(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	count := findResult(results, verifyCfg.Prefix, expectedClustersCheck)
	if count == nil {
		t.Fatalf("no cluster-count result in %v", results)
	}
	if count.Status != StatusPass {
		t.Fatalf("cluster-count = %s (%s), want PASS — the expectation is the persisted one (3), not the resolved count (2)",
			count.Status, count.Detail)
	}
	if !strings.Contains(count.Detail, "3") {
		t.Errorf("cluster-count detail %q does not report the persisted expectation", count.Detail)
	}
}

// The readiness check requires the nodes the record says the cluster
// was created with, not just those answering the LIST: a recorded
// worker that vanished must FAIL nodes-ready, never pass on the
// survivor's answer; both nodes Ready must PASS.
func TestVerifyNodesReadyRequiresTheRecordedWorkers(t *testing.T) {
	verify := func(t *testing.T, cs kubernetes.Interface) CheckResult {
		t.Helper()
		cfg := testConfig(t, 1, "minimal")
		client := newTestClient(t, cfg, layers.NewRegistry(), newFakeProvisioner("p-1"))
		client.clientset = func(string) (kubernetes.Interface, error) { return cs, nil }
		if err := client.store.WriteRecord(state.Record{
			Name: "p-1", Context: "kind-p-1", Profile: "minimal",
			Status: state.StatusComplete, InstanceID: testInstanceID, Workers: 1,
		}); err != nil {
			t.Fatal(err)
		}
		results, err := client.Verify(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		r := findResult(results, "p-1", "nodes-ready")
		if r == nil {
			t.Fatalf("no nodes-ready result in %v", results)
		}
		return *r
	}

	t.Run("a vanished recorded worker fails the readiness check", func(t *testing.T) {
		r := verify(t, readyClientset())
		if r.Status != StatusFail {
			t.Fatalf("nodes-ready = %s (%s), want FAIL — only the control plane answers a two-node record", r.Status, r.Detail)
		}
		for _, substr := range []string{"1 node(s) Ready, want at least 2", "worker node(s)"} {
			if !strings.Contains(r.Detail, substr) {
				t.Errorf("detail %q does not mention %q", r.Detail, substr)
			}
		}
	})

	t.Run("both nodes Ready passes", func(t *testing.T) {
		r := verify(t, workerReadyClientset())
		if r.Status != StatusPass {
			t.Fatalf("nodes-ready = %s (%s), want PASS", r.Status, r.Detail)
		}
	})
}

// Old and corrupt state degrade to a SKIP, never a false FAIL and never
// a blocked verify: no expectation (older binary), a value no create
// could have written, or a marker that does not parse — which fails the
// boundary walk while every corrupt-expectation shape leaves the tree
// usable. The clusters that exist are still checked.
func TestVerifyCountAssertionDegradesOnOldOrCorruptState(t *testing.T) {
	// The first count no create could write, derived from the
	// classifier create validates with, so a cap bump moves this probe
	// with it.
	firstNonCreatable := 1
	for config.IsCreatableCount(firstNonCreatable) {
		firstNonCreatable++
	}
	cases := []struct {
		name     string
		expected string // the sidecar's content; "" writes no sidecar
		// readyCheck is the check that must have run for p-1: a marker
		// that does not parse fails the boundary walk behind the
		// kubeconfig check; every other shape leaves a verifiable tree.
		readyCheck string
		readyWant  CheckStatus
	}{
		{
			name:       "older binary, no expectation",
			expected:   "",
			readyCheck: "nodes-ready",
			readyWant:  StatusPass,
		},
		{
			name:       "count no create could write",
			expected:   "0\n",
			readyCheck: "nodes-ready",
			readyWant:  StatusPass,
		},
		{
			name:       "count above create's cap",
			expected:   fmt.Sprintf("%d\n", firstNonCreatable),
			readyCheck: "nodes-ready",
			readyWant:  StatusPass,
		},
		{
			// The corruption the cap classification exists for:
			// before it, this value reached name generation and its
			// sized allocation (observed past 3.5 GB of RSS).
			name:       "huge count never reaches name generation",
			expected:   "999999999\n",
			readyCheck: "nodes-ready",
			readyWant:  StatusPass,
		},
		{
			// A non-integer expectation must classify as corrupt
			// state (SKIP with the remedy) while the tree stays fully
			// usable.
			name:       "count is a string",
			expected:   "two\n",
			readyCheck: "nodes-ready",
			readyWant:  StatusPass,
		},
		{
			name:       "count is a fraction",
			expected:   "2.5\n",
			readyCheck: "nodes-ready",
			readyWant:  StatusPass,
		},
		{
			name:       "count overflows int",
			expected:   "99999999999999999999999999999\n",
			readyCheck: "nodes-ready",
			readyWant:  StatusPass,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(t, 1, "minimal")
			prov := newFakeProvisioner("p-1")
			client := newTestClient(t, cfg, layers.NewRegistry(), prov)
			client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
			if err := client.store.WriteRecord(state.Record{
				Name: "p-1", Context: "kind-p-1", Profile: "minimal",
				Status: state.StatusComplete, InstanceID: testInstanceID,
			}); err != nil {
				t.Fatal(err)
			}
			if tc.expected != "" {
				if err := os.WriteFile(filepath.Join(client.StateRoot(), "expected-clusters"), []byte(tc.expected), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			results, err := client.Verify(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			count := findResult(results, cfg.Prefix, expectedClustersCheck)
			if count == nil {
				t.Fatalf("no cluster-count result in %v", results)
			}
			if count.Status != StatusSkipped {
				t.Fatalf("cluster-count = %s (%s), want SKIP", count.Status, count.Detail)
			}
			r := findResult(results, "p-1", tc.readyCheck)
			if r == nil || r.Status != tc.readyWant {
				t.Errorf("p-1 %s = %+v, want %s — a degraded expectation must not stop the cluster's own checks",
					tc.readyCheck, r, tc.readyWant)
			}
		})
	}
	// A marker that does not parse is refused as ownership-invalid —
	// the tree fails its walks (kubeconfig FAILs), and the count
	// assertion SKIPs with the read error instead of a phantom FAIL.
	t.Run("marker does not parse", func(t *testing.T) {
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		if err := client.store.WriteRecord(state.Record{
			Name: "p-1", Context: "kind-p-1", Profile: "minimal",
			Status: state.StatusComplete, InstanceID: testInstanceID,
		}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(client.StateRoot(), "kind-ocp-state.json"), []byte("not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		results, err := client.Verify(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		count := findResult(results, cfg.Prefix, expectedClustersCheck)
		if count == nil || count.Status != StatusSkipped {
			t.Fatalf("cluster-count = %+v, want SKIP with the read error", count)
		}
		if !strings.Contains(count.Detail, "reading the persisted cluster expectation") {
			t.Errorf("cluster-count detail %q does not report the read failure — an unparseable marker must not be mistaken for old state", count.Detail)
		}
		if r := findResult(results, "p-1", "kubeconfig"); r == nil || r.Status != StatusFail {
			t.Errorf("p-1 kubeconfig = %+v, want FAIL — an unparseable marker must keep refusing the tree", r)
		}
	})
}

// The empty-inventory case: with a valid expectation of 2 and every
// cluster vanished, verify must return the count FAIL naming what is
// missing — not the bare "no clusters with prefix" structural error.
func TestVerifyFailsWhenEveryClusterVanished(t *testing.T) {
	cfg := testConfig(t, 2, "minimal")
	prov := newFakeProvisioner()
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)
	client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
	if _, err := client.Create(context.Background()); err != nil {
		t.Fatal(err)
	}
	vanishCluster(t, client, prov, "p-1")
	vanishCluster(t, client, prov, "p-2")

	results, err := client.Verify(context.Background(), nil)
	if err != nil {
		t.Fatalf("verify with every cluster vanished = %v, want the count FAIL as the result", err)
	}
	count := findResult(results, cfg.Prefix, expectedClustersCheck)
	if count == nil {
		t.Fatalf("no cluster-count result in %v", results)
	}
	if count.Status != StatusFail {
		t.Fatalf("cluster-count = %s (%s), want FAIL", count.Status, count.Detail)
	}
	for _, want := range []string{"p-1", "p-2", "re-run the original create command", "--count 2",
		"excludes every missing cluster", "no count create can write excludes p-1"} {
		if !strings.Contains(count.Detail, want) {
			t.Errorf("cluster-count detail %q does not name %q", count.Detail, want)
		}
	}
}

// Extra prefix-scoped clusters beyond the expectation are not a count
// FAIL: leftovers from a larger count are supported state (create never
// removes them), reported by their own per-cluster lines.
func TestVerifyCountAssertionPassesOnLeftoversBeyondTheExpectation(t *testing.T) {
	cfg := testConfig(t, 1, "minimal")
	prov := newFakeProvisioner()
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)
	client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
	if _, err := client.Create(context.Background()); err != nil {
		t.Fatal(err)
	}
	// A leftover from a larger count: still in the provisioner with a
	// complete, bound record.
	prov.mu.Lock()
	prov.clusters["p-2"] = true
	prov.mu.Unlock()
	if err := client.store.WriteRecord(state.Record{
		Name: "p-2", Context: "kind-p-2", Profile: "minimal",
		Status: state.StatusComplete, InstanceID: testInstanceID,
	}); err != nil {
		t.Fatal(err)
	}

	results, err := client.Verify(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	count := findResult(results, cfg.Prefix, expectedClustersCheck)
	if count == nil {
		t.Fatalf("no cluster-count result in %v", results)
	}
	if count.Status != StatusPass {
		t.Fatalf("cluster-count = %s (%s), want PASS — a leftover beyond the expectation is supported state, not a missing cluster",
			count.Status, count.Detail)
	}
	if strings.Contains(count.Detail, "p-2") {
		t.Errorf("cluster-count detail %q names the leftover; the count line reports the expectation only", count.Detail)
	}
	if r := findResult(results, "p-2", "nodes-ready"); r == nil || r.Status != StatusPass {
		t.Errorf("p-2 nodes-ready = %+v, want PASS — a leftover gets its own per-cluster lines (results: %v)", r, results)
	}
	for _, r := range results {
		if r.Cluster == "p-2" && r.Status == StatusFail {
			t.Errorf("p-2 result %+v is a FAIL; a leftover with a bound record verifies like any other cluster", r)
		}
	}
}

// The named form keeps its targeted semantics: verifying one cluster
// during recovery must not fail on a vanished sibling — the count
// assertion is a whole-prefix audit property only.
func TestVerifyNamedSelectionRunsNoCountAssertion(t *testing.T) {
	cfg := testConfig(t, 2, "minimal")
	prov := newFakeProvisioner()
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)
	client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
	if _, err := client.Create(context.Background()); err != nil {
		t.Fatal(err)
	}
	vanishCluster(t, client, prov, "p-2")

	results, err := client.Verify(context.Background(), []string{"p-1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range results {
		if r.Check == expectedClustersCheck {
			t.Errorf("cluster-count ran in the named form: %+v", r)
		}
	}
	if r := findResult(results, "p-1", "nodes-ready"); r == nil || r.Status != StatusPass {
		t.Errorf("p-1 nodes-ready = %+v, want PASS", r)
	}
}

// A pending record fails create-status but its layer checks still run
// (the run may be a legitimate same-instance retry away from complete) —
// as long as the record is bound to the live instance.
func TestVerifyPendingRecordFails(t *testing.T) {
	cfg := testConfig(t, 1, "minimal")
	prov := newFakeProvisioner("p-1")
	reg := layers.NewRegistry()
	l1 := &recordingLayer{name: "one"}
	if err := reg.Register(l1); err != nil {
		t.Fatal(err)
	}
	client := newTestClient(t, cfg, reg, prov)
	client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
	if err := client.store.WriteRecord(state.Record{
		Name: "p-1", Context: "kind-p-1", Profile: "full",
		Layers: []string{"one"}, Status: state.StatusPending, InstanceID: testInstanceID,
	}); err != nil {
		t.Fatal(err)
	}

	results, err := client.Verify(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var pending, layerPass, nodesPass int
	for _, r := range results {
		switch {
		case r.Check == "create-status" && r.Status == StatusFail:
			pending++
		case r.Check == "layer:one" && r.Status == StatusPass:
			layerPass++
		case r.Check == "nodes-ready" && r.Status == StatusPass:
			nodesPass++
		}
	}
	if pending != 1 {
		t.Errorf("create-status FAIL count = %d, want 1 (results: %v)", pending, results)
	}
	if layerPass != 1 || nodesPass != 1 {
		t.Errorf("layer:one PASS = %d, nodes-ready PASS = %d, want 1 each (results: %v)", layerPass, nodesPass, results)
	}
}

// A state record whose creator version differs from the verifying
// build's (both recorded) adds one advisory version-skew WARN row,
// ahead of the per-layer rows it explains — never a FAIL, so verify
// keeps its exit code; matching versions, or a creator that recorded
// no version, keep today's behavior (no row).
func TestVerifyNamesCreatorVerifierVersionSkew(t *testing.T) {
	write := func(creator string) *Client {
		t.Helper()
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		reg := layers.NewRegistry()
		l1 := &recordingLayer{name: "one"}
		if err := reg.Register(l1); err != nil {
			t.Fatal(err)
		}
		client := newTestClient(t, cfg, reg, prov)
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		if err := client.store.WriteRecord(state.Record{
			Name: "p-1", Context: "kind-p-1", Profile: "full",
			Layers: []string{"one"}, Status: state.StatusComplete, InstanceID: testInstanceID,
			CreatorVersion: creator,
		}); err != nil {
			t.Fatal(err)
		}
		return client
	}

	// Skew: one WARN row, ahead of the layer rows, advisory only.
	client := write("v0.0.0-creator")
	client.verifierVersion = "v0.0.0-verifier"
	results, err := client.Verify(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	skewRows, firstSkewRow, firstLayer := 0, 0, 0
	for i, r := range results {
		if r.Status == StatusFail {
			t.Errorf("the skew row must be advisory: unexpected FAIL %v", r)
		}
		if strings.HasPrefix(r.Check, "layer:") && firstLayer == 0 {
			firstLayer = i + 1
		}
		if r.Check != "version-skew" {
			continue
		}
		skewRows++
		if skewRows > 1 {
			t.Errorf("version-skew rows = %d, want exactly 1 (results: %v)", skewRows, results)
			continue
		}
		firstSkewRow = i + 1
		if r.Status != StatusWarn {
			t.Errorf("version-skew row status = %s, want WARN", r.Status)
		}
		for _, want := range []string{"v0.0.0-creator", "v0.0.0-verifier"} {
			if !strings.Contains(r.Detail, want) {
				t.Errorf("version-skew detail %q must name %s", r.Detail, want)
			}
		}
	}
	if skewRows == 0 {
		t.Fatalf("no version-skew WARN row in results: %v", results)
	}
	if firstLayer == 0 || firstSkewRow > firstLayer {
		t.Errorf("version-skew row at %d, first layer row at %d — the skew row must lead the per-layer rows", firstSkewRow, firstLayer)
	}

	// Matching versions and unrecorded creators keep today's behavior.
	for _, tc := range []struct{ creator, verifier string }{
		{"v0.0.0-same", "v0.0.0-same"},
		{"", "v0.0.0-verifier"},
		{"(unknown)", "v0.0.0-verifier"},
	} {
		client := write(tc.creator)
		client.verifierVersion = tc.verifier
		results, err := client.Verify(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range results {
			if r.Check == "version-skew" {
				t.Errorf("creator %q, verifier %q: version-skew row %v, want none", tc.creator, tc.verifier, r)
			}
		}
	}
}

// An unbound record cannot be verified against the live cluster:
// instance-id FAILs and stops the layer checks, with delete and
// re-create as the recovery.
func TestVerifyUnboundRecordFails(t *testing.T) {
	cfg := testConfig(t, 1, "minimal")
	prov := newFakeProvisioner("p-1")
	reg := layers.NewRegistry()
	l1 := &recordingLayer{name: "one"}
	if err := reg.Register(l1); err != nil {
		t.Fatal(err)
	}
	client := newTestClient(t, cfg, reg, prov)
	client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
	if err := client.store.WriteRecord(state.Record{
		Name: "p-1", Context: "kind-p-1", Profile: "full",
		Layers: []string{"one"}, Status: state.StatusPending, // no InstanceID
	}); err != nil {
		t.Fatal(err)
	}

	results, err := client.Verify(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var instanceFail, layerChecks int
	for _, r := range results {
		if r.Check == "instance-id" && r.Status == StatusFail {
			instanceFail++
			if !strings.Contains(r.Detail, "delete and re-create") {
				t.Errorf("detail %q must point at the recovery path", r.Detail)
			}
		}
		if strings.HasPrefix(r.Check, "layer:") {
			layerChecks++
		}
	}
	if instanceFail != 1 {
		t.Errorf("instance-id FAIL count = %d, want 1 (results: %v)", instanceFail, results)
	}
	if layerChecks != 0 {
		t.Errorf("layer checks ran against an unverified cluster: %v", results)
	}
}

// A state record removed after verify selected the cluster must FAIL
// managed-state and stop there — selection alone must never stand in
// for the record.
func TestVerifyRecordRemovedAfterSelectionFails(t *testing.T) {
	cfg := testConfig(t, 1, "minimal")
	prov := newFakeProvisioner("p-1")
	reg := layers.NewRegistry()
	l1 := &recordingLayer{name: "one"}
	if err := reg.Register(l1); err != nil {
		t.Fatal(err)
	}
	client := newTestClient(t, cfg, reg, prov)
	cs := clientsetFor(testInstanceID, corev1.ConditionTrue)
	client.clientset = func(string) (kubernetes.Interface, error) { return cs, nil }
	if err := client.store.WriteRecord(state.Record{
		Name: "p-1", Context: "kind-p-1", Profile: "full",
		Layers: []string{"one"}, Status: state.StatusComplete, InstanceID: testInstanceID,
	}); err != nil {
		t.Fatal(err)
	}
	// The record file's path is the state package's documented layout
	// (<cluster dir>/record.json next to the kubeconfig).
	kubeconfigPath, err := client.store.KubeconfigPath("p-1")
	if err != nil {
		t.Fatal(err)
	}
	recordPath := filepath.Join(filepath.Dir(kubeconfigPath), "record.json")
	var removeErr error
	client.prov = &exportHookProvisioner{
		Provisioner: prov,
		hook:        func(string) { removeErr = os.Remove(recordPath) },
	}

	results, err := client.Verify(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if removeErr != nil {
		t.Fatalf("removing the record during the kubeconfig export: %v", removeErr)
	}
	var managedFail, layerChecks int
	for _, r := range results {
		switch {
		case r.Check == "managed-state" && r.Status == StatusFail:
			managedFail++
		case strings.HasPrefix(r.Check, "layer:"):
			layerChecks++
		}
	}
	if managedFail != 1 {
		t.Errorf("managed-state FAIL count = %d, want 1 (results: %v)", managedFail, results)
	}
	if layerChecks != 0 {
		t.Errorf("layer checks = %d; a cluster with no current record must stop at managed-state (results: %v)",
			layerChecks, results)
	}
	// The identity query succeeds silently, so assert the fake client's
	// actions instead: verify must never read kube-system for a cluster
	// whose record is gone.
	var nodeLists, namespaceGets int
	for _, a := range cs.Actions() {
		switch {
		case a.GetVerb() == "list" && a.GetResource().Resource == "nodes":
			nodeLists++
		case a.GetVerb() == "get" && a.GetResource().Resource == "namespaces":
			namespaceGets++
		}
	}
	if namespaceGets != 0 {
		t.Errorf("identity queries after the record vanished = %d, want 0; verify must stop at managed-state (client actions: %v)",
			namespaceGets, cs.Actions())
	}
	if nodeLists != 1 {
		t.Errorf("node lists = %d, want exactly the one nodes-ready check (client actions: %v)",
			nodeLists, cs.Actions())
	}
}

// A state record removed while the readiness LIST is in flight must
// FAIL managed-state against current state: the record is read after
// that LIST, so verify can never run the identity binding or the
// layer checks on a snapshot the LIST outlived — and the readiness
// result itself must come from the one-node minimum, never the
// vanished record's worker expectation.
func TestVerifyRecordRemovedDuringTheReadinessListFails(t *testing.T) {
	cfg := testConfig(t, 1, "minimal")
	prov := newFakeProvisioner("p-1")
	reg := layers.NewRegistry()
	l1 := &recordingLayer{name: "one"}
	if err := reg.Register(l1); err != nil {
		t.Fatal(err)
	}
	client := newTestClient(t, cfg, reg, prov)
	cs := clientsetFor(testInstanceID, corev1.ConditionTrue)
	client.clientset = func(string) (kubernetes.Interface, error) { return cs, nil }
	if err := client.store.WriteRecord(state.Record{
		Name: "p-1", Context: "kind-p-1", Profile: "full",
		Layers: []string{"one"}, Status: state.StatusComplete, InstanceID: testInstanceID, Workers: 1,
	}); err != nil {
		t.Fatal(err)
	}
	// The record file's path is the state package's documented layout
	// (<cluster dir>/record.json next to the kubeconfig).
	kubeconfigPath, err := client.store.KubeconfigPath("p-1")
	if err != nil {
		t.Fatal(err)
	}
	recordPath := filepath.Join(filepath.Dir(kubeconfigPath), "record.json")
	var removeErr error
	cs.PrependReactor("list", "nodes", func(action clienttesting.Action) (bool, runtime.Object, error) {
		removeErr = os.Remove(recordPath)
		return false, nil, nil
	})

	results, err := client.Verify(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if removeErr != nil {
		t.Fatalf("removing the record during the readiness LIST: %v", removeErr)
	}
	var managedFail, layerChecks int
	for _, r := range results {
		switch {
		case r.Check == "managed-state" && r.Status == StatusFail:
			managedFail++
		case strings.HasPrefix(r.Check, "layer:"):
			layerChecks++
		}
	}
	if managedFail != 1 {
		t.Errorf("managed-state FAIL count = %d, want 1 (results: %v)", managedFail, results)
	}
	if layerChecks != 0 {
		t.Errorf("layer checks = %d; a cluster whose record vanished during the LIST must stop at managed-state (results: %v)",
			layerChecks, results)
	}
	// The readiness result: the record is gone, so no worker
	// expectation can be applied — the vanished record's Workers=1
	// must not fail the check a record-less cluster passes.
	if r := findResult(results, "p-1", "nodes-ready"); r == nil || r.Status != StatusPass {
		t.Errorf("p-1 nodes-ready = %+v, want PASS on the one-node minimum (results: %v)", r, results)
	}
	// The identity query succeeds silently, so assert the fake client's
	// actions instead: verify must never read kube-system for a cluster
	// whose record is gone, and the readiness LIST is the only one.
	var nodeLists, namespaceGets int
	for _, a := range cs.Actions() {
		switch {
		case a.GetVerb() == "list" && a.GetResource().Resource == "nodes":
			nodeLists++
		case a.GetVerb() == "get" && a.GetResource().Resource == "namespaces":
			namespaceGets++
		}
	}
	if namespaceGets != 0 {
		t.Errorf("identity queries after the record vanished = %d, want 0; verify must stop at managed-state (client actions: %v)",
			namespaceGets, cs.Actions())
	}
	if nodeLists != 1 {
		t.Errorf("node lists = %d, want exactly the one nodes-ready check (client actions: %v)",
			nodeLists, cs.Actions())
	}
}

// A record replaced after selection is verified as it is now: the
// replacement's identity is checked and its layer list and context run —
// not the ones captured from the record the replacement overwrote.
func TestVerifyRecordReplacedAfterSelectionUsesCurrentRecord(t *testing.T) {
	cfg := testConfig(t, 1, "minimal")
	prov := newFakeProvisioner("p-1")
	reg := layers.NewRegistry()
	l1 := &recordingLayer{name: "one"}
	l2 := &recordingLayer{name: "two"}
	for _, l := range []layers.Layer{l1, l2} {
		if err := reg.Register(l); err != nil {
			t.Fatal(err)
		}
	}
	client := newTestClient(t, cfg, reg, prov)
	client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
	if err := client.store.WriteRecord(state.Record{
		Name: "p-1", Context: "kind-p-1", Profile: "full",
		Layers: []string{"one"}, Status: state.StatusComplete, InstanceID: testInstanceID,
	}); err != nil {
		t.Fatal(err)
	}
	var replaceErr error
	client.prov = &exportHookProvisioner{
		Provisioner: prov,
		hook: func(string) {
			// Same instance, different context and layers: the
			// replacement must drive every record-derived check.
			replaceErr = client.store.WriteRecord(state.Record{
				Name: "p-1", Context: "kind-p-1-replacement", Profile: "full",
				Layers: []string{"two"}, Status: state.StatusComplete, InstanceID: testInstanceID,
			})
		},
	}

	results, err := client.Verify(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if replaceErr != nil {
		t.Fatalf("writing the replacement record during the kubeconfig export: %v", replaceErr)
	}
	var layerTwo, layerOne, instanceFail int
	for _, r := range results {
		switch {
		case r.Check == "layer:two" && r.Status == StatusPass:
			layerTwo++
		case r.Check == "layer:one":
			layerOne++
		case r.Check == "instance-id" && r.Status == StatusFail:
			instanceFail++
		}
	}
	if layerTwo != 1 {
		t.Errorf("layer:two PASS count = %d, want 1: the current record's layers must run (results: %v)", layerTwo, results)
	}
	if layerOne != 0 {
		t.Errorf("layer:one ran from the replaced record's layer list: %v", results)
	}
	if instanceFail != 0 {
		t.Errorf("the replacement is bound to the live instance; instance-id FAIL count = %d (results: %v)", instanceFail, results)
	}
	if verified := l2.verifiedEnvs(); len(verified) != 1 || verified[0].ContextName != "kind-p-1-replacement" {
		t.Errorf("layer two saw %d verify env(s); the current record's context must reach the layers", len(verified))
	}
}

// A cluster deleted and re-created under the same name is a different
// instance. A record bound to the old instance must not be reused or
// rewritten by the rejection, and verify must fail it explicitly.
func TestSameNameReplacementRejected(t *testing.T) {
	seedRecord := state.Record{
		Name:                    "p-1",
		Context:                 "kind-p-1",
		Profile:                 "minimal",
		KindNodeImage:           config.DefaultKindNodeImage,
		Status:                  state.StatusComplete,
		InstanceID:              "uid-previous-instance",
		ControlPlaneContainerID: fakeControlPlaneID("p-1"),
	}

	t.Run("create rejects the replacement", func(t *testing.T) {
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		// The live cluster reports a different instance than the record.
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		if err := client.store.WriteRecord(seedRecord); err != nil {
			t.Fatal(err)
		}

		_, err := client.Create(context.Background())
		if err == nil || !strings.Contains(err.Error(), "different instance") {
			t.Fatalf("error = %v, want a different-instance rejection", err)
		}
		if !strings.Contains(err.Error(), "delete and re-create") {
			t.Errorf("error %q must point at the recovery path", err)
		}
		if !prov.clusters["p-1"] || len(prov.deleted) != 0 {
			t.Error("the replacement cluster must be kept, nothing deleted")
		}
		// The rejection must precede any state write: the record still
		// describes the original instance.
		rec, found, _ := client.store.Record("p-1")
		if !found || rec.InstanceID != "uid-previous-instance" || rec.Status != state.StatusComplete {
			t.Errorf("record = (%v, %v); the rejection must not rewrite it", rec, found)
		}
	})

	t.Run("create still reuses the same instance", func(t *testing.T) {
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		rec := seedRecord
		rec.InstanceID = testInstanceID // record matches the live cluster
		if err := client.store.WriteRecord(rec); err != nil {
			t.Fatal(err)
		}

		records, err := client.Create(context.Background())
		if err != nil {
			t.Fatalf("reuse of the same instance must succeed: %v", err)
		}
		if len(prov.created) != 0 || records[0].Status != state.StatusComplete {
			t.Errorf("records = %+v, created %v, want reuse and completion", records, prov.created)
		}
	})

	t.Run("verify fails the replacement explicitly", func(t *testing.T) {
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		reg := layers.NewRegistry()
		if err := reg.Register(&recordingLayer{name: "one"}); err != nil {
			t.Fatal(err)
		}
		client := newTestClient(t, cfg, reg, prov)
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		rec := seedRecord
		rec.Profile = "full"
		rec.Layers = []string{"one"}
		// Differing versions, yet the record describes a different
		// cluster: the skew row must not misdiagnose this one.
		rec.CreatorVersion = "v0.0.0-creator"
		client.verifierVersion = "v0.0.0-verifier"
		if err := client.store.WriteRecord(rec); err != nil {
			t.Fatal(err)
		}

		results, err := client.Verify(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var instanceFail, layerChecks, skewRows int
		for _, r := range results {
			if r.Check == "instance-id" && r.Status == StatusFail {
				instanceFail++
			}
			if r.Check == "version-skew" {
				skewRows++
			}
			if strings.HasPrefix(r.Check, "layer:") {
				layerChecks++
			}
		}
		if instanceFail != 1 {
			t.Errorf("instance-id FAIL count = %d, want 1 (results: %v)", instanceFail, results)
		}
		if skewRows != 0 {
			t.Errorf("version-skew rows = %d, want 0: the record describes a different cluster (results: %v)", skewRows, results)
		}
		if layerChecks != 0 {
			t.Errorf("layer checks ran against the replacement cluster: %v", results)
		}
	})

	t.Run("verify passes the matching instance", func(t *testing.T) {
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		reg := layers.NewRegistry()
		layer := &recordingLayer{name: "one"}
		if err := reg.Register(layer); err != nil {
			t.Fatal(err)
		}
		client := newTestClient(t, cfg, reg, prov)
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		if err := client.store.WriteRecord(state.Record{
			Name: "p-1", Context: "kind-p-1", Profile: "full",
			Layers: []string{"one"}, Status: state.StatusComplete, InstanceID: testInstanceID,
		}); err != nil {
			t.Fatal(err)
		}

		results, err := client.Verify(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range results {
			if r.Check == crossClusterCheck {
				// Single-cluster prefix: the cross-cluster
				// check SKIPs with that reason, asserted below
				// the loop.
				continue
			}
			if r.Check == expectedClustersCheck {
				// Hand-seeded state carries no persisted
				// expectation (an older binary's shape): the
				// count assertion SKIPs with that reason,
				// asserted below the loop.
				continue
			}
			if r.Status != StatusPass {
				t.Errorf("check %s = %s (%s), want PASS for the matching instance", r.Check, r.Status, r.Detail)
			}
		}
		if r := findResult(results, "p-1", crossClusterCheck); r == nil || r.Status != StatusSkipped {
			t.Errorf("cross-cluster check = %+v, want SKIP (single cluster)", r)
		}
		// The count assertion's degradation is part of the contract
		// under test here: state without an expectation is the
		// older-binary shape, and verify must SKIP it, never FAIL.
		if r := findResult(results, cfg.Prefix, expectedClustersCheck); r == nil ||
			r.Status != StatusSkipped || !strings.Contains(r.Detail, "older kind-ocp") {
			t.Errorf("cluster-count = %+v, want SKIP with the old-state reason", r)
		}
		// The layer checks are bound to the instance the identity check
		// just confirmed, so a kubeconfig swapped in between cannot
		// retarget their mutation.
		if verified := layer.verifiedEnvs(); len(verified) != 1 || verified[0].ClusterInstanceID != testInstanceID {
			t.Errorf("layer verify environments = %+v, want one carrying the validated instance %s", verified, testInstanceID)
		}
	})
}

// A Client is scoped at construction: mutating the caller's Config
// afterwards must not re-scope it (a changed prefix would select other
// clusters while clearing the original prefix's state).
func TestClientSnapshotsConfig(t *testing.T) {
	cfg := testConfig(t, 2, "minimal")
	prov := newFakeProvisioner("p-1", "p-2", "other-1")
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)
	client.proofClientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
	originalRoot := client.StateRoot()
	for _, name := range []string{"p-1", "p-2"} {
		seedManagedRecord(t, client, name, testInstanceID)
	}

	cfg.Prefix = "other"
	cfg.StateRoot = filepath.Join(t.TempDir(), "elsewhere")

	deleted, err := client.Delete(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(deleted, []string{"p-1", "p-2"}) {
		t.Errorf("deleted = %v, want the original prefix's clusters [p-1 p-2]", deleted)
	}
	if !prov.clusters["other-1"] {
		t.Error("other-1 must not be touched (not a cluster of the snapshotted prefix)")
	}
	if _, err := os.Stat(originalRoot); !os.IsNotExist(err) {
		t.Error("the original prefix's state must be cleared, not the mutated copy's")
	}
}

// The public Record is the storage record's mirror: every field Create
// reports must survive the conversion, statuses included.
func TestRecordMirrorsStateRecord(t *testing.T) {
	if RecordStatusPending != state.StatusPending || RecordStatusComplete != state.StatusComplete {
		t.Fatalf("public statuses (%q, %q) must mirror the persisted ones (%q, %q)",
			RecordStatusPending, RecordStatusComplete, state.StatusPending, state.StatusComplete)
	}
	in := state.Record{
		Name:          "p-1",
		Context:       "kind-p-1",
		Profile:       "full",
		Layers:        []string{"one", "two"},
		KindNodeImage: config.DefaultKindNodeImage,
		Status:        state.StatusComplete,
		CreatedAt:     time.Now().UTC().Truncate(time.Second),
		InstanceID:    "uid-x",
	}
	want := Record{
		Name:          "p-1",
		Context:       "kind-p-1",
		Profile:       "full",
		Layers:        []string{"one", "two"},
		KindNodeImage: config.DefaultKindNodeImage,
		Status:        RecordStatusComplete,
		CreatedAt:     in.CreatedAt,
		InstanceID:    "uid-x",
	}
	if out := fromStateRecord(in); !reflect.DeepEqual(out, want) {
		t.Errorf("fromStateRecord mismatch:\nin  = %+v\nout = %+v", in, out)
	}
}

// kindLockProvisioner mimics the part of kind's cluster deletion that
// bit the boundary checks: kind's file locking creates a missing parent
// directory 0755 and a transient lock file next to the kubeconfig
// (sigs.k8s.io/kind lockFile). Delete must hand the provisioner a path
// whose directory already exists, prepared private — and never a path
// inside the state tree. The inner fake records the handoff-time state
// the test asserts against.
type kindLockProvisioner struct {
	provider.Provisioner
}

func (k *kindLockProvisioner) Delete(ctx context.Context, name string, kubeconfigPath string, expectedContainerID string) error {
	if kubeconfigPath != "" {
		if err := os.MkdirAll(filepath.Dir(kubeconfigPath), 0o755); err != nil {
			return err
		}
		// kind's transient lock artifact, created mode 0 next to the
		// kubeconfig and removed again.
		lock := kubeconfigPath + ".lock"
		if err := os.WriteFile(lock, nil, 0); err != nil {
			return err
		}
		if err := os.Remove(lock); err != nil {
			return err
		}
	}
	return k.Provisioner.Delete(ctx, name, kubeconfigPath, expectedContainerID)
}

// Deleting through a state root that does not exist must still succeed
// in recovery mode: the handoff target is a scratch path in a private
// directory prepared before any deletion — never a path under the state
// tree — so kind's 0755 parent creation never fires (a missing
// preparation would show up as kind's 0755 mode in the recording), no
// state is created, and nothing lingers. (Normal mode refuses this
// shape — a live cluster with no record is unproven.)
func TestDeleteHandsKindAPreparedScratchDir(t *testing.T) {
	cfg := testConfig(t, 1, "minimal")
	inner := newFakeProvisioner("p-1")
	prov := &kindLockProvisioner{Provisioner: inner}
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)
	if _, err := os.Stat(client.StateRoot()); !os.IsNotExist(err) {
		t.Fatalf("precondition: no state may exist, got %v", err)
	}

	deleted, err := client.Delete(context.Background(), DeleteOptions{Recover: true})
	if err != nil {
		t.Fatalf("recover Delete with absent state and a live cluster = %v, want success", err)
	}
	if !slices.Equal(deleted, []string{"p-1"}) {
		t.Errorf("deleted = %v, want [p-1]", deleted)
	}
	if len(inner.deleteHandoffs) != 1 {
		t.Fatalf("the provider was handed %d kubeconfig paths, want 1", len(inner.deleteHandoffs))
	}
	assertScratchHandoff(t, inner.deleteHandoffs[0], client.StateRoot(),
		filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig"))
	// Nothing was created under the state root at any point.
	if _, err := os.Stat(client.StateRoot()); !os.IsNotExist(err) {
		t.Errorf("state dir must not be created by a delete: %v", err)
	}
	if deleted, err := client.Delete(context.Background(), DeleteOptions{Recover: true}); err != nil || len(deleted) != 0 {
		t.Errorf("second Delete() = (%v, %v), want (none, nil)", deleted, err)
	}
}

// An unrelated pre-existing directory under a custom state root must
// survive delete: only a verified, marked kind-ocp state tree is ever
// removed, and the check happens before any cluster is deleted.
func TestDeletePreservesUnrecognizedStateDirectory(t *testing.T) {
	cfg := testConfig(t, 2, "minimal")
	prov := newFakeProvisioner("p-1")
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)

	// A pre-existing directory exactly where kind-ocp would put its
	// state, holding someone else's files.
	foreign := filepath.Join(client.StateRoot(), "precious.txt")
	if err := os.MkdirAll(client.StateRoot(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(foreign, []byte("not kind-ocp's"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := client.Delete(context.Background())
	if err == nil || !strings.Contains(err.Error(), "refusing to delete") {
		t.Fatalf("Delete() = %v, want a refusal for the unrecognized state directory", err)
	}
	if !strings.Contains(err.Error(), "kind-ocp state") {
		t.Errorf("error %q must say the directory is not recognized as kind-ocp state", err)
	}
	if b, rerr := os.ReadFile(foreign); rerr != nil || string(b) != "not kind-ocp's" {
		t.Errorf("foreign file = (%q, %v), want it preserved", b, rerr)
	}
	if !prov.clusters["p-1"] {
		t.Error("the cluster must not be deleted while the state directory is unrecognized")
	}

	// Once the foreign directory is gone, delete recovers fully and
	// stays idempotent (recovery mode: no records exist to prove the
	// live cluster with).
	if err := os.RemoveAll(client.StateRoot()); err != nil {
		t.Fatal(err)
	}
	deleted, err := client.Delete(context.Background(), DeleteOptions{Recover: true})
	if err != nil || !slices.Equal(deleted, []string{"p-1"}) {
		t.Fatalf("Delete after removing the foreign directory = (%v, %v), want ([p-1], nil)", deleted, err)
	}
	if deleted, err := client.Delete(context.Background(), DeleteOptions{Recover: true}); err != nil || len(deleted) != 0 {
		t.Errorf("second Delete() = (%v, %v), want (none, nil)", deleted, err)
	}
	if _, err := os.Stat(client.StateRoot()); !os.IsNotExist(err) {
		t.Error("state dir must be gone after the legitimate delete")
	}
}

// Create must refuse to provision anything when the state root already
// exists with permissive permissions — MkdirAll's 0700 only applies to
// directories it creates.
func TestCreateRefusesPermissiveStateRoot(t *testing.T) {
	cfg := testConfig(t, 1, "minimal")
	prov := newFakeProvisioner()
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)
	if err := os.MkdirAll(client.StateRoot(), 0o755); err != nil {
		t.Fatal(err)
	}

	_, err := client.Create(context.Background())
	if err == nil || !strings.Contains(err.Error(), "mode") {
		t.Fatalf("Create() = %v, want a mode rejection for the permissive state root", err)
	}
	if !strings.Contains(err.Error(), client.StateRoot()) {
		t.Errorf("error %q must name the state root", err)
	}
	if len(prov.created) != 0 {
		t.Errorf("provisioned = %v, want nothing (the boundary is checked before provisioning)", prov.created)
	}
}

// The cached kubeconfig is returned only after it verifies as a private,
// caller-owned regular file — a restored or tampered cache is refused,
// not handed to kubectl.
func TestKubeconfigRefusesUnsafeCachedKubeconfig(t *testing.T) {
	cfg := testConfig(t, 1, "minimal")
	prov := newFakeProvisioner("p-1")
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)

	// The helper writes the on-disk state directly: the store's own
	// KubeconfigPath would preflight (and refuse) exactly the unsafe
	// files these subtests are about to plant.
	stateRoot := client.StateRoot()
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateRoot, "kind-ocp-state.json"), []byte(`{"tool":"kind-ocp"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	kubeconfigPath := filepath.Join(stateRoot, "clusters", "p-1", "kubeconfig")
	seedKubeconfig := func(mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(kubeconfigPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(kubeconfigPath, []byte("cached"), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(kubeconfigPath, mode); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("exposed cached kubeconfig is refused", func(t *testing.T) {
		seedKubeconfig(0o644)
		_, err := client.Kubeconfig(context.Background(), "p-1")
		if err == nil || !strings.Contains(err.Error(), "mode") {
			t.Fatalf("Kubeconfig(0644 cache) = %v, want a mode rejection", err)
		}
	})

	t.Run("private cached kubeconfig is returned", func(t *testing.T) {
		seedKubeconfig(0o600)
		path, err := client.Kubeconfig(context.Background(), "p-1")
		if err != nil {
			t.Fatalf("Kubeconfig(0600 cache) = %v, want success", err)
		}
		want, err := client.store.KubeconfigPath("p-1")
		if err != nil {
			t.Fatal(err)
		}
		if path != want {
			t.Errorf("path = %q, want the state path", path)
		}
		if slices.Contains(prov.exported, "p-1") {
			t.Error("a verified cache must be returned without re-exporting")
		}
	})

	t.Run("symlinked cached kubeconfig is refused", func(t *testing.T) {
		if err := os.Remove(kubeconfigPath); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "elsewhere")
		if err := os.WriteFile(target, []byte("cfg"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, kubeconfigPath); err != nil {
			t.Fatal(err)
		}
		_, kcerr := client.Kubeconfig(context.Background(), "p-1")
		if kcerr == nil || !strings.Contains(kcerr.Error(), "symlink") {
			t.Fatalf("Kubeconfig(symlink cache) = %v, want a symlink rejection", kcerr)
		}
	})
}

// plantKubeconfig builds a legitimate marked state root and puts an
// arbitrary kubeconfig entry into it, bypassing the store's preflight —
// which would refuse exactly the unsafe entries these tests plant.
func plantKubeconfig(t *testing.T, client *Client, name string, plant func(path string)) {
	t.Helper()
	stateRoot := client.StateRoot()
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateRoot, "kind-ocp-state.json"), []byte(`{"tool":"kind-ocp"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(stateRoot, "clusters", name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "kubeconfig")
	plant(path)
}

// An unsafe cached kubeconfig must refuse the create before any provider
// call — kind merges into an existing destination, so provisioning would
// rewrite the unsafe file.
func TestCreateRefusesUnsafeKubeconfigBeforeProvisioning(t *testing.T) {
	cfg := testConfig(t, 1, "minimal")
	prov := newFakeProvisioner()
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)
	target := filepath.Join(t.TempDir(), "outside-state")
	if err := os.WriteFile(target, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	plantKubeconfig(t, client, "p-1", func(path string) {
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
	})

	_, err := client.Create(context.Background())
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("Create() with a symlinked kubeconfig = %v, want a symlink rejection", err)
	}
	if !strings.Contains(err.Error(), "cluster p-1") {
		t.Errorf("error %q must name the cluster", err)
	}
	if len(prov.created) != 0 || len(prov.exported) != 0 {
		t.Errorf("provisioner was called (created=%v exported=%v); the refusal must gate every provider call", prov.created, prov.exported)
	}
	if b, rerr := os.ReadFile(target); rerr != nil || string(b) != "precious" {
		t.Errorf("symlink target = (%q, %v), want it preserved", b, rerr)
	}
}

// An unsafe cached kubeconfig must refuse the delete before any
// provider call — delete never hands the cache to kind, but the
// preflight still checks tree content: an exposed credential sitting
// in the tree is refused rather than deleted around.
func TestDeleteRefusesUnsafeKubeconfigBeforeProviderCall(t *testing.T) {
	cfg := testConfig(t, 1, "minimal")
	prov := newFakeProvisioner("p-1")
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)
	// A bound record, so the proof passes and the delete loop reaches
	// the cache preflight — the refusal under test is the unsafe
	// file's, not a missing record's.
	if err := client.store.WriteRecord(state.Record{
		Name: "p-1", Status: state.StatusComplete, InstanceID: testInstanceID,
		ControlPlaneContainerID: fakeControlPlaneID("p-1"),
	}); err != nil {
		t.Fatal(err)
	}
	client.proofClientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
	plantKubeconfig(t, client, "p-1", func(path string) {
		if err := os.WriteFile(path, []byte(fakeKindKubeconfig), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
	})

	_, err := client.Delete(context.Background())
	if err == nil || !strings.Contains(err.Error(), "mode") {
		t.Fatalf("Delete() with an exposed kubeconfig = %v, want a mode rejection", err)
	}
	if !prov.clusters["p-1"] {
		t.Error("the cluster must not be deleted behind the refusal")
	}
	if len(prov.deleted) != 0 {
		t.Errorf("provisioner deleted %v; the refusal must gate every provider call", prov.deleted)
	}
	path := filepath.Join(client.StateRoot(), "clusters", "p-1", "kubeconfig")
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	deleted, err := client.Delete(context.Background())
	if err != nil || !slices.Equal(deleted, []string{"p-1"}) {
		t.Fatalf("Delete after fixing the kubeconfig = (%v, %v), want ([p-1], nil)", deleted, err)
	}
}

// Verify re-exports the kubeconfig for running clusters; an unsafe
// cached kubeconfig must fail the check without invoking the provider.
func TestVerifyReportsUnsafeKubeconfigWithoutExport(t *testing.T) {
	cfg := testConfig(t, 1, "minimal")
	prov := newFakeProvisioner("p-1")
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)
	target := filepath.Join(t.TempDir(), "outside-state")
	if err := os.WriteFile(target, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	plantKubeconfig(t, client, "p-1", func(path string) {
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
	})

	results, err := client.Verify(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var kubeconfigCheck *CheckResult
	for i := range results {
		if results[i].Check == "kubeconfig" {
			kubeconfigCheck = &results[i]
		}
	}
	if kubeconfigCheck == nil || kubeconfigCheck.Status != StatusFail || !strings.Contains(kubeconfigCheck.Detail, "symlink") {
		t.Fatalf("verify results = %+v, want a failing kubeconfig check naming the symlink", results)
	}
	if len(prov.exported) != 0 {
		t.Errorf("provisioner exported %v; the refusal must gate every provider call", prov.exported)
	}
	if b, rerr := os.ReadFile(target); rerr != nil || string(b) != "precious" {
		t.Errorf("symlink target = (%q, %v), want it preserved", b, rerr)
	}
}

// An ancestor alias re-pointed while the clusters are being deleted must
// not redirect cleanup onto a different tree — it is a refusal that
// leaves both trees alone, and pointing the alias back lets delete
// finish.
func TestDeleteRefusesRootSwitchMidDelete(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}

	// A legitimate state tree behind the alias.
	cfg := testConfig(t, 1, "minimal")
	cfg.StateRoot = filepath.Join(alias, "state")
	createClient := newTestClient(t, cfg, layers.NewRegistry(), newFakeProvisioner())
	createClient.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
	if _, err := createClient.Create(context.Background()); err != nil {
		t.Fatal(err)
	}

	// A second, equally legitimate tree the alias could be re-pointed
	// at: only the root-switch refusal tells them apart.
	decoyRoot := filepath.Join(dir, "decoy", "state", "p")
	if err := os.MkdirAll(decoyRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(decoyRoot, "kind-ocp-state.json"), []byte(`{"tool":"kind-ocp"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	hooked := &deleteHookProvisioner{
		Provisioner: newFakeProvisioner("p-1"),
		hook: func(string) {
			// Mid-delete: the alias now resolves elsewhere.
			if err := os.Remove(alias); err != nil {
				t.Error(err)
			}
			if err := os.Symlink(filepath.Join(dir, "decoy"), alias); err != nil {
				t.Error(err)
			}
		},
	}
	deleteClient := newTestClient(t, cfg, layers.NewRegistry(), hooked)
	deleteClient.proofClientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }

	_, err := deleteClient.Delete(context.Background())
	if err == nil || !strings.Contains(err.Error(), "will not act on a tree it did not verify") {
		t.Fatalf("Delete() with the state root re-pointed mid-delete = %v, want the root-switch refusal", err)
	}
	if _, serr := os.Stat(createClient.StateRoot()); serr != nil {
		t.Errorf("the verified state tree must survive the refusal: %v", serr)
	}
	if _, serr := os.Stat(decoyRoot); serr != nil {
		t.Errorf("the decoy tree must survive the refusal: %v", serr)
	}

	// Pointing the alias back lets delete finish — on the tree it
	// verified, never the decoy.
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	retry := newTestClient(t, cfg, layers.NewRegistry(), newFakeProvisioner("p-1"))
	retry.proofClientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
	deleted, err := retry.Delete(context.Background())
	if err != nil || !slices.Equal(deleted, []string{"p-1"}) {
		t.Fatalf("Delete after pointing the alias back = (%v, %v), want ([p-1], nil)", deleted, err)
	}
	if _, serr := os.Stat(retry.StateRoot()); !os.IsNotExist(serr) {
		t.Errorf("state tree must be gone after the clean delete: %v", serr)
	}
	if _, serr := os.Stat(decoyRoot); serr != nil {
		t.Errorf("the decoy tree must never be touched: %v", serr)
	}
}

// While delete is deleting the clusters, the verified state tree is
// renamed away and a fresh, marked tree is put in its place. Cleanup
// must refuse the replacement, and both trees must survive.
func TestDeleteRefusesReplacedStateRootMidDelete(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(t, 1, "minimal")
	cfg.StateRoot = filepath.Join(dir, "state")
	createClient := newTestClient(t, cfg, layers.NewRegistry(), newFakeProvisioner())
	createClient.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
	if _, err := createClient.Create(context.Background()); err != nil {
		t.Fatal(err)
	}
	pinnedRoot := createClient.StateRoot()
	moved := filepath.Join(dir, "moved")

	hooked := &deleteHookProvisioner{
		Provisioner: newFakeProvisioner("p-1"),
		hook: func(string) {
			// Mid-delete: the pinned tree moves away, and an equally
			// marked tree appears at the same path.
			if err := os.Rename(pinnedRoot, moved); err != nil {
				t.Error(err)
			}
			if err := state.Open(pinnedRoot).WriteRecord(state.Record{Name: "decoy", Status: state.StatusComplete}); err != nil {
				t.Error(err)
			}
		},
	}
	deleteClient := newTestClient(t, cfg, layers.NewRegistry(), hooked)
	deleteClient.proofClientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }

	_, err := deleteClient.Delete(context.Background())
	if err == nil || !strings.Contains(err.Error(), "it was replaced") {
		t.Fatalf("Delete() with the state tree replaced mid-delete = %v, want the replacement refusal", err)
	}
	if _, serr := os.Stat(filepath.Join(pinnedRoot, "clusters", "decoy", "record.json")); serr != nil {
		t.Errorf("the replacement tree must survive the refusal: %v", serr)
	}
	if _, serr := os.Stat(filepath.Join(moved, "clusters", "p-1", "record.json")); serr != nil {
		t.Errorf("the renamed original must survive the refusal: %v", serr)
	}
}

// A state root replaced while the proof reads a candidate's identity
// must stop the run before any destructive handoff: the clusters this
// run would remove were proven against a tree that no longer sits at
// the state root, so the provider must never be called — the refusal
// comes before the handoff, not from the cleanup after it.
func TestDeleteRefusesReplacedStateRootBeforeTheHandoff(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(t, 1, "minimal")
	cfg.StateRoot = filepath.Join(dir, "state")
	createClient := newTestClient(t, cfg, layers.NewRegistry(), newFakeProvisioner())
	createClient.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
	if _, err := createClient.Create(context.Background()); err != nil {
		t.Fatal(err)
	}
	pinnedRoot := createClient.StateRoot()
	moved := filepath.Join(dir, "moved")

	prov := newFakeProvisioner("p-1")
	hooked := &exportHookProvisioner{
		Provisioner: prov,
		hook: func(string) {
			// Mid-proof: the pinned tree moves away, and an equally
			// marked tree appears at the same path.
			if err := os.Rename(pinnedRoot, moved); err != nil {
				t.Error(err)
			}
			if err := state.Open(pinnedRoot).WriteRecord(state.Record{Name: "decoy", Status: state.StatusComplete}); err != nil {
				t.Error(err)
			}
		},
	}
	deleteClient := newTestClient(t, cfg, layers.NewRegistry(), hooked)
	deleteClient.proofClientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }

	deleted, err := deleteClient.Delete(context.Background())
	if err == nil || !strings.Contains(err.Error(), "it was replaced") {
		t.Fatalf("Delete() with the state tree replaced mid-proof = %v, want the replacement refusal", err)
	}
	if len(deleted) != 0 || len(prov.deleted) != 0 {
		t.Errorf("deleted = %v (provider calls: %v); the refusal must fire before any provider call", deleted, prov.deleted)
	}
	if !prov.clusters["p-1"] {
		t.Error("the cluster must survive the refusal")
	}
	if _, serr := os.Stat(filepath.Join(moved, "clusters", "p-1", "record.json")); serr != nil {
		t.Errorf("the renamed original must survive the refusal: %v", serr)
	}
	if _, serr := os.Stat(filepath.Join(pinnedRoot, "clusters", "decoy", "record.json")); serr != nil {
		t.Errorf("the replacement must survive the refusal: %v", serr)
	}
}

// The same check gates --recover: with no proof to interrupt, the
// swap lands between two handoffs — the first deletion's hook moves
// the verified tree — and the second cluster must never be handed
// over.
func TestDeleteRecoverRefusesReplacedStateRootBetweenHandoffs(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(t, 2, "minimal")
	cfg.StateRoot = filepath.Join(dir, "state")
	createClient := newTestClient(t, cfg, layers.NewRegistry(), newFakeProvisioner())
	createClient.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
	if _, err := createClient.Create(context.Background()); err != nil {
		t.Fatal(err)
	}
	pinnedRoot := createClient.StateRoot()
	moved := filepath.Join(dir, "moved")

	prov := newFakeProvisioner("p-1", "p-2")
	hooked := &deleteHookProvisioner{
		Provisioner: prov,
		hook: func(name string) {
			if name != "p-1" {
				return
			}
			// Between handoffs: the pinned tree moves away, and an
			// equally marked tree appears at the same path.
			if err := os.Rename(pinnedRoot, moved); err != nil {
				t.Error(err)
			}
			if err := state.Open(pinnedRoot).WriteRecord(state.Record{Name: "decoy", Status: state.StatusComplete}); err != nil {
				t.Error(err)
			}
		},
	}
	deleteClient := newTestClient(t, cfg, layers.NewRegistry(), hooked)

	deleted, err := deleteClient.Delete(context.Background(), DeleteOptions{Recover: true})
	if err == nil || !strings.Contains(err.Error(), "it was replaced") {
		t.Fatalf("recover Delete with the state tree replaced between handoffs = %v, want the replacement refusal", err)
	}
	if !slices.Equal(deleted, []string{"p-1"}) {
		t.Errorf("deleted = %v, want the refusal to stop the run after p-1 with p-2 never handed over", deleted)
	}
	if !prov.clusters["p-2"] {
		t.Error("p-2 must survive the refusal; its handoff never ran")
	}
	if _, serr := os.Stat(filepath.Join(moved, "clusters", "p-1", "record.json")); serr != nil {
		t.Errorf("the renamed original must survive the refusal: %v", serr)
	}
	if _, serr := os.Stat(filepath.Join(pinnedRoot, "clusters", "decoy", "record.json")); serr != nil {
		t.Errorf("the replacement must survive the refusal: %v", serr)
	}
}

// A finished delete retires its removal, so state that appears at the
// same path afterwards is judged by a fresh verification: a marked tree
// is removable as new state, and a foreign one is refused.
func TestDeleteJudgesStateAfterARetiredRemovalAnew(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(t, 1, "minimal")
	cfg.StateRoot = filepath.Join(dir, "state")
	createClient := newTestClient(t, cfg, layers.NewRegistry(), newFakeProvisioner())
	createClient.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
	if _, err := createClient.Create(context.Background()); err != nil {
		t.Fatal(err)
	}
	pinnedRoot := createClient.StateRoot()

	// The first delete finishes: the tree is gone and the removal is
	// retired when Delete returns.
	first := newTestClient(t, cfg, layers.NewRegistry(), newFakeProvisioner("p-1"))
	first.proofClientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
	if deleted, err := first.Delete(context.Background()); err != nil || !slices.Equal(deleted, []string{"p-1"}) {
		t.Fatalf("first Delete = (%v, %v), want ([p-1], nil)", deleted, err)
	}
	if _, serr := os.Stat(pinnedRoot); !os.IsNotExist(serr) {
		t.Fatalf("the state tree must be gone: %v", serr)
	}

	t.Run("marked interloper is removed as new state", func(t *testing.T) {
		if err := state.Open(pinnedRoot).WriteRecord(state.Record{Name: "interloper", Status: state.StatusComplete}); err != nil {
			t.Fatal(err)
		}
		second := newTestClient(t, cfg, layers.NewRegistry(), newFakeProvisioner())
		if _, err := second.Delete(context.Background()); err != nil {
			t.Fatalf("Delete against a marked interloper = %v, want it removed as new state", err)
		}
		if _, serr := os.Stat(pinnedRoot); !os.IsNotExist(serr) {
			t.Errorf("the marked interloper must be gone: %v", serr)
		}
	})

	t.Run("foreign interloper is refused on its own", func(t *testing.T) {
		if err := os.MkdirAll(filepath.Join(pinnedRoot, "clusters"), 0o700); err != nil {
			t.Fatal(err)
		}
		foreign := filepath.Join(pinnedRoot, "important.txt")
		if err := os.WriteFile(foreign, []byte("keep me"), 0o600); err != nil {
			t.Fatal(err)
		}
		second := newTestClient(t, cfg, layers.NewRegistry(), newFakeProvisioner())
		_, err := second.Delete(context.Background())
		if err == nil || !strings.Contains(err.Error(), "refusing to delete") {
			t.Fatalf("Delete against a foreign interloper = %v, want the unproven-tree refusal", err)
		}
		if b, rerr := os.ReadFile(foreign); rerr != nil || string(b) != "keep me" {
			t.Errorf("foreign file = (%q, %v), want it preserved", b, rerr)
		}
	})
}

// When the state root moves underneath the export (an ancestor alias
// re-pointed), the post-check verifies a different tree's pre-existing
// cache, and the answer is a refusal naming both trees, never the
// other tree's file.
func TestKubeconfigExportRefusesStateRootMovedMidExport(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(t, 1, "minimal")
	cfg.StateRoot = filepath.Join(alias, "state")

	// The decoy the alias is re-pointed at mid-export: a legitimate
	// state tree with its own valid cached kubeconfig.
	decoyCluster := filepath.Join(dir, "decoy", "state", "p", "clusters", "p-1")
	if err := os.MkdirAll(decoyCluster, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "decoy", "state", "p", "kind-ocp-state.json"), []byte(`{"tool":"kind-ocp"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(decoyCluster, "kubeconfig"), []byte("decoy"), 0o600); err != nil {
		t.Fatal(err)
	}

	hooked := &exportHookProvisioner{
		Provisioner: newFakeProvisioner("p-1"),
		hook: func(string) {
			if err := os.Remove(alias); err != nil {
				t.Error(err)
			}
			if err := os.Symlink(filepath.Join(dir, "decoy"), alias); err != nil {
				t.Error(err)
			}
		},
	}
	client := newTestClient(t, cfg, layers.NewRegistry(), hooked)

	path, err := client.Kubeconfig(context.Background(), "p-1")
	if err == nil || !strings.Contains(err.Error(), "moved during the export") {
		t.Fatalf("Kubeconfig with the state root re-pointed mid-export = %v, want the moved-root refusal", err)
	}
	if path != "" {
		t.Errorf("returned path = %s, want none (the refusal returns no kubeconfig)", path)
	}
	// The decoy's cache was never returned — or touched.
	decoyBytes, rerr := os.ReadFile(filepath.Join(decoyCluster, "kubeconfig"))
	if rerr != nil || string(decoyBytes) != "decoy" {
		t.Errorf("decoy kubeconfig = (%q, %v), want it untouched", decoyBytes, rerr)
	}
	// The export itself did happen (into the tree that was verified
	// when it started), and there was exactly one — no repair.
	resolvedReal, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	exported := filepath.Join(resolvedReal, "state", "p", "clusters", "p-1", "kubeconfig")
	if _, serr := os.Stat(exported); serr != nil {
		t.Errorf("the exported kubeconfig must exist at %s: %v", exported, serr)
	}
	if len(hooked.exported) != 1 {
		t.Errorf("exports = %v, want exactly one (no re-export after the refusal)", hooked.exported)
	}

	// Pointing the alias back and re-running returns the exported
	// kubeconfig — the refusal is recoverable, not a dead end.
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	again, err := client.Kubeconfig(context.Background(), "p-1")
	if err != nil {
		t.Fatalf("Kubeconfig after pointing the alias back = %v, want success", err)
	}
	if again != exported {
		t.Errorf("returned path = %s, want the verified export %s", again, exported)
	}
}

// When the state root moves underneath verify — an ancestor alias
// re-pointed after the record read, during the identity request — the
// publish is a refusal naming both trees: verify approved the staged
// bytes against the record of the tree it verified, and must not carry
// them into the tree the configured root now names, whose record never
// approved them (a decoy cache overwritten that way would later read as
// "genuinely gone" to the empty-daemon delete and erase the decoy's
// records).
func TestVerifyRefusesStateRootMovedMidVerify(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(t, 1, "minimal")
	cfg.StateRoot = filepath.Join(alias, "state")

	// The verified tree's cluster: a complete record matching the fake
	// cluster's identities, and a cache with distinctive bytes.
	verifiedStore := state.Open(filepath.Join(real, "state", "p"))
	verifiedRecord := state.Record{
		Name:                    "p-1",
		Context:                 "kind-p-1",
		Profile:                 "minimal",
		KindNodeImage:           config.DefaultKindNodeImage,
		Status:                  state.StatusComplete,
		InstanceID:              testInstanceID,
		ControlPlaneContainerID: fakeControlPlaneID("p-1"),
	}
	if err := verifiedStore.WriteRecord(verifiedRecord); err != nil {
		t.Fatal(err)
	}
	verifiedCache := "the verified tree's cache"
	if err := os.WriteFile(filepath.Join(real, "state", "p", "clusters", "p-1", "kubeconfig"), []byte(verifiedCache), 0o600); err != nil {
		t.Fatal(err)
	}

	// The decoy the alias is re-pointed at mid-verify: a legitimate
	// tree with its own record and cache.
	decoyRecord := state.Record{
		Name:                    "p-1",
		Context:                 "kind-p-1",
		Profile:                 "minimal",
		KindNodeImage:           config.DefaultKindNodeImage,
		Status:                  state.StatusComplete,
		InstanceID:              "uid-decoy",
		ControlPlaneContainerID: "container-decoy",
	}
	if err := state.Open(filepath.Join(dir, "decoy", "state", "p")).WriteRecord(decoyRecord); err != nil {
		t.Fatal(err)
	}
	decoyCachePath := filepath.Join(dir, "decoy", "state", "p", "clusters", "p-1", "kubeconfig")
	decoyCache := "the decoy cache"
	if err := os.WriteFile(decoyCachePath, []byte(decoyCache), 0o600); err != nil {
		t.Fatal(err)
	}

	prov := newFakeProvisioner("p-1")
	prov.exportContent = fakeKindKubeconfig
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)
	// The clientset is the seam for the mid-verify move: the first call
	// is the readiness LIST, the second the identity request — the alias
	// is re-pointed between them, after the record was read from the
	// verified tree.
	calls := 0
	client.clientset = func(string) (kubernetes.Interface, error) {
		calls++
		if calls == 2 {
			if err := os.Remove(alias); err != nil {
				t.Error(err)
			}
			if err := os.Symlink(filepath.Join(dir, "decoy"), alias); err != nil {
				t.Error(err)
			}
		}
		return readyClientset(), nil
	}

	results, err := client.Verify(context.Background(), nil)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	var kubeconfigFails int
	for _, r := range results {
		if r.Status == StatusFail && r.Check == "kubeconfig" && strings.Contains(r.Detail, "will not act on a tree it did not verify") {
			kubeconfigFails++
		}
		if r.Check == "instance-id" && r.Status == StatusFail {
			t.Errorf("instance-id FAIL (%s): the record was read through the pinned tree and matched", r.Detail)
		}
	}
	if kubeconfigFails != 1 {
		t.Errorf("moved-root kubeconfig FAIL count = %d, want 1 (results: %v)", kubeconfigFails, results)
	}

	// Neither tree's cache moved: the refusal stopped the publish before
	// any write, so the verified tree keeps its cache and the decoy
	// keeps the one its own record backed.
	for path, want := range map[string]string{
		filepath.Join(real, "state", "p", "clusters", "p-1", "kubeconfig"): verifiedCache,
		decoyCachePath: decoyCache,
	} {
		b, rerr := os.ReadFile(path)
		if rerr != nil || string(b) != want {
			t.Errorf("cache %s = (%q, %v), want %q untouched by the refusal", path, b, rerr, want)
		}
	}

	// Pointing the alias back recovers: the same verify then publishes
	// into the verified tree.
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
	results, err = client.Verify(context.Background(), nil)
	if err != nil {
		t.Fatalf("verify after pointing the alias back: %v", err)
	}
	for _, r := range results {
		if r.Status == StatusFail {
			t.Errorf("check %s = %s (%s), want no FAIL once the state root resolves to the verified tree again", r.Check, r.Status, r.Detail)
		}
	}
	b, rerr := os.ReadFile(filepath.Join(real, "state", "p", "clusters", "p-1", "kubeconfig"))
	if rerr != nil || string(b) != fakeKindKubeconfig {
		t.Errorf("the recovered verify must publish the staged export: (%q, %v)", b, rerr)
	}
}

// When the state root moves underneath create — an ancestor alias
// re-pointed after the readiness wait — the record writes and the cache
// publish are refusals naming both trees: the pending record this run
// wrote into the tree it verified must not be re-written into a tree
// the run never verified, and the staged kubeconfig must not become
// another tree's cache.
func TestCreateRefusesStateRootMovedMidCreate(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(t, 1, "minimal")
	cfg.StateRoot = filepath.Join(alias, "state")

	// The decoy the alias is re-pointed at mid-create: a legitimate
	// tree whose record and cache must stay byte-identical — the old
	// create would have written its bound record and published its
	// kubeconfig into whatever the configured root resolved to by then.
	decoyRecord := state.Record{
		Name:                    "p-1",
		Context:                 "kind-p-1",
		Profile:                 "minimal",
		KindNodeImage:           config.DefaultKindNodeImage,
		Status:                  state.StatusComplete,
		InstanceID:              "uid-decoy",
		ControlPlaneContainerID: "container-decoy",
	}
	if err := state.Open(filepath.Join(dir, "decoy", "state", "p")).WriteRecord(decoyRecord); err != nil {
		t.Fatal(err)
	}
	decoyRecordBytes, err := os.ReadFile(filepath.Join(dir, "decoy", "state", "p", "clusters", "p-1", "record.json"))
	if err != nil {
		t.Fatal(err)
	}
	decoyCachePath := filepath.Join(dir, "decoy", "state", "p", "clusters", "p-1", "kubeconfig")
	if err := os.WriteFile(decoyCachePath, []byte("the decoy cache"), 0o600); err != nil {
		t.Fatal(err)
	}

	prov := newFakeProvisioner() // fresh: the provider creates p-1
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)
	// The seam: the first clientset call is the readiness wait, the
	// second the instance read — the alias is re-pointed between them,
	// so the pending record landed in the verified tree and the binding
	// write and the publish meet the moved root.
	calls := 0
	client.clientset = func(string) (kubernetes.Interface, error) {
		calls++
		if calls == 2 {
			if err := os.Remove(alias); err != nil {
				t.Error(err)
			}
			if err := os.Symlink(filepath.Join(dir, "decoy"), alias); err != nil {
				t.Error(err)
			}
		}
		return readyClientset(), nil
	}

	_, err = client.Create(context.Background())
	if err == nil || !strings.Contains(err.Error(), "will not act on a tree it did not verify") {
		t.Fatalf("create with the state root re-pointed mid-run = %v, want the moved-root refusal", err)
	}

	// The decoy is untouched: neither record nor cache moved.
	if b, rerr := os.ReadFile(filepath.Join(dir, "decoy", "state", "p", "clusters", "p-1", "record.json")); rerr != nil || !bytes.Equal(b, decoyRecordBytes) {
		t.Errorf("decoy record = (%q, %v), want it byte-identical", b, rerr)
	}
	if b, rerr := os.ReadFile(decoyCachePath); rerr != nil || string(b) != "the decoy cache" {
		t.Errorf("decoy cache = (%q, %v), want it byte-identical", b, rerr)
	}
	// The verified tree holds the honest interrupted state: a pending,
	// unbound record — the binding write is what refused — and the
	// early-published export of the cluster this run just created
	// (step 3's publish ran before the root moved).
	rec, found, rerr := state.Open(filepath.Join(real, "state", "p")).Record("p-1")
	if rerr != nil || !found {
		t.Fatalf("record = (%v, %v, %v), want the pending record in the verified tree", rec, found, rerr)
	}
	if rec.Status != state.StatusPending || rec.InstanceID != "" || rec.ControlPlaneContainerID != "" {
		t.Errorf("record = %+v, want pending and unbound (the binding write refused)", rec)
	}
	if b, rerr := os.ReadFile(filepath.Join(real, "state", "p", "clusters", "p-1", "kubeconfig")); rerr != nil || string(b) != fakeKindKubeconfig {
		t.Errorf("verified-tree cache = (%q, %v), want this run's early-published export", b, rerr)
	}
}

// When the state root moves during create's layer phase — after the
// binding write and the identity-checked publish, before the
// complete-status record write — that final write is a refusal naming
// both trees: the complete record this run built must not displace
// another tree's record, whose bytes are that tree's own ownership
// proof for a later delete.
func TestCreateRefusesStateRootMovedMidLayers(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(t, 1, "alias-mover")
	cfg.StateRoot = filepath.Join(alias, "state")
	cfg.Profiles = map[string]config.Profile{
		"alias-mover": {Layers: []string{"alias-mover"}},
	}

	// The decoy the alias is re-pointed at mid-layer: a legitimate tree
	// whose record and cache must stay byte-identical — the
	// complete-status write is the last one create makes, and it must
	// meet the same moved-root refusal every other write meets.
	decoyRecord := state.Record{
		Name:                    "p-1",
		Context:                 "kind-p-1",
		Profile:                 "alias-mover",
		KindNodeImage:           config.DefaultKindNodeImage,
		Status:                  state.StatusComplete,
		InstanceID:              "uid-decoy",
		ControlPlaneContainerID: "container-decoy",
	}
	if err := state.Open(filepath.Join(dir, "decoy", "state", "p")).WriteRecord(decoyRecord); err != nil {
		t.Fatal(err)
	}
	decoyRecordPath := filepath.Join(dir, "decoy", "state", "p", "clusters", "p-1", "record.json")
	decoyRecordBytes, err := os.ReadFile(decoyRecordPath)
	if err != nil {
		t.Fatal(err)
	}
	decoyCachePath := filepath.Join(dir, "decoy", "state", "p", "clusters", "p-1", "kubeconfig")
	if err := os.WriteFile(decoyCachePath, []byte("the decoy cache"), 0o600); err != nil {
		t.Fatal(err)
	}

	reg := layers.NewRegistry()
	if err := reg.Register(&aliasMoverLayer{alias: alias, target: filepath.Join(dir, "decoy")}); err != nil {
		t.Fatal(err)
	}
	prov := newFakeProvisioner() // fresh: the provider creates p-1
	client := newTestClient(t, cfg, reg, prov)
	client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }

	_, err = client.Create(context.Background())
	if err == nil || !strings.Contains(err.Error(), "will not act on a tree it did not verify") {
		t.Fatalf("create with the state root re-pointed mid-layer = %v, want the moved-root refusal", err)
	}

	// The decoy is untouched: this run's complete record never landed
	// in its record.json, and its cache never moved either.
	if b, rerr := os.ReadFile(decoyRecordPath); rerr != nil || !bytes.Equal(b, decoyRecordBytes) {
		t.Errorf("decoy record = (%q, %v), want it byte-identical", b, rerr)
	}
	if b, rerr := os.ReadFile(decoyCachePath); rerr != nil || string(b) != "the decoy cache" {
		t.Errorf("decoy cache = (%q, %v), want it byte-identical", b, rerr)
	}
	// The verified tree holds the honest interrupted state: bound and
	// pending — the binding write and the identity-checked publish ran
	// before the root moved, the complete-status write is what refused.
	rec, found, rerr := state.Open(filepath.Join(real, "state", "p")).Record("p-1")
	if rerr != nil || !found {
		t.Fatalf("record = (%v, %v, %v), want the bound pending record in the verified tree", rec, found, rerr)
	}
	if rec.Status != state.StatusPending || rec.InstanceID != testInstanceID || rec.ControlPlaneContainerID != fakeControlPlaneID("p-1") {
		t.Errorf("record = %+v, want bound and pending (the complete-status write refused)", rec)
	}
	if b, rerr := os.ReadFile(filepath.Join(real, "state", "p", "clusters", "p-1", "kubeconfig")); rerr != nil || string(b) != fakeKindKubeconfig {
		t.Errorf("verified-tree cache = (%q, %v), want this run's published export", b, rerr)
	}
}

// aliasMoverLayer re-points the configured state root's ancestor alias
// while Apply runs — the seam for a state root that moves during
// create's layer phase, after the operation pinned its tree.
type aliasMoverLayer struct {
	alias  string
	target string
	done   bool
}

func (l *aliasMoverLayer) Name() string { return "alias-mover" }

func (l *aliasMoverLayer) Apply(_ context.Context, _ layers.Env) error {
	if l.done {
		return nil
	}
	l.done = true
	if err := os.Remove(l.alias); err != nil {
		return err
	}
	return os.Symlink(l.target, l.alias)
}

func (l *aliasMoverLayer) Verify(_ context.Context, _ layers.Env) error { return nil }

// pullNeedingRef is the image the pull-needing layer asks to have
// pulled onto the cluster's nodes.
const pullNeedingRef = "quay.example/pinned@sha256:pull-test"

// pullNeedingLayer refuses to run without the node image pull service
// and records the pulls it made, so the binding tests can assert both
// halves. The pulled flag is mutex-guarded: Apply runs concurrently on
// one layer instance under the create wave.
type pullNeedingLayer struct {
	name   string
	mu     sync.Mutex
	pulled bool
}

func (l *pullNeedingLayer) Name() string { return l.name }

func (l *pullNeedingLayer) Apply(ctx context.Context, env layers.Env) error {
	if env.PullImage == nil {
		return errors.New("no node image pull service: cannot pull " + pullNeedingRef)
	}
	if err := env.PullImage(ctx, pullNeedingRef); err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pulled = true
	return nil
}

func (l *pullNeedingLayer) WasPulled() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.pulled
}

func (l *pullNeedingLayer) Verify(_ context.Context, env layers.Env) error {
	if env.PullImage != nil {
		return errors.New("Verify's environment must not carry a node image pull service")
	}
	return nil
}

// The node image pull service is bound exactly when the provisioner
// implements the capability, scoped to the cluster being applied, and
// never in Verify's environments.
func TestCreateBindsNodeImagePullByCapability(t *testing.T) {
	ctx := context.Background()

	t.Run("a lifecycle-only provisioner leaves the service unset", func(t *testing.T) {
		prov := &lifecycleOnlyProvisioner{inner: newFakeProvisioner()}
		reg := layers.NewRegistry()
		l := &pullNeedingLayer{name: "needs-pull"}
		if err := reg.Register(l); err != nil {
			t.Fatal(err)
		}
		client := newTestClient(t, testConfig(t, 1, "full"), reg, prov)
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		_, err := client.Create(ctx)
		if err == nil || !strings.Contains(err.Error(), "no node image pull service") {
			t.Fatalf("create = %v, want the pull-needing layer's refusal", err)
		}
	})

	t.Run("a provider with the capability gets the per-cluster binding, never in Verify", func(t *testing.T) {
		prov := newFakeProvisioner()
		reg := layers.NewRegistry()
		l := &pullNeedingLayer{name: "needs-pull"}
		if err := reg.Register(l); err != nil {
			t.Fatal(err)
		}
		client := newTestClient(t, testConfig(t, 2, "full"), reg, prov)
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		if _, err := client.Create(ctx); err != nil {
			t.Fatal(err)
		}
		if !l.WasPulled() {
			t.Error("the layer saw no pull service; Apply gets one when the provisioner implements the capability")
		}
		wantPulls := []pulledImage{
			{cluster: "p-1", ref: pullNeedingRef},
			{cluster: "p-2", ref: pullNeedingRef},
		}
		// The pulls record arrival order, which the concurrent wave
		// does not define; the contract is per-cluster, so compare
		// cluster-sorted.
		gotPulls := append([]pulledImage(nil), prov.pulls...)
		slices.SortFunc(gotPulls, func(a, b pulledImage) int {
			return strings.Compare(a.cluster, b.cluster)
		})
		if !reflect.DeepEqual(gotPulls, wantPulls) {
			t.Errorf("provisioner pulls = %v, want the layer's image pulled onto each cluster's nodes %v", gotPulls, wantPulls)
		}
		results, err := client.Verify(ctx, nil)
		if err != nil {
			t.Fatalf("verify: %v", err)
		}
		for _, cluster := range []string{"p-1", "p-2"} {
			r := findResult(results, cluster, "layer:"+l.Name())
			if r == nil || r.Status != StatusPass {
				t.Errorf("%s layer:%s = %+v, want PASS: Verify's environment must not carry a pull service", cluster, l.Name(), r)
			}
		}
	})
}

// The build-prerequisite gate fires on the effective layer set: an
// image-building layer is refused before any cluster exists when the
// runtime's probe fails, a passing probe lets the create proceed, and
// a layer set that builds nothing never probes at all. Across a
// multi-cluster config the sets are unioned: one building cluster
// gates the whole run, like every other plan-validated mistake.
func TestCreateGatesOnTheBuildPrerequisite(t *testing.T) {
	ctx := context.Background()

	newClient := func(t *testing.T, cfg *config.Config, l layers.Layer) (*Client, *buildxProbeProvisioner) {
		t.Helper()
		reg := layers.NewRegistry()
		if err := reg.Register(l); err != nil {
			t.Fatal(err)
		}
		prov := &buildxProbeProvisioner{fakeProvisioner: newFakeProvisioner()}
		client := newTestClient(t, cfg, reg, prov)
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		return client, prov
	}

	t.Run("an image-building layer is refused before any side effect", func(t *testing.T) {
		cfg := testConfig(t, 2, "full")
		client, prov := newClient(t, cfg, &imageNeedingLayer{name: "needs-image"})
		// The runtime's refusal carries its own remedy, the shape the
		// kind provisioner's probe error has; the client must pass it
		// through while naming the layers that pulled it in.
		prov.probeErr = errors.New("the buildx CLI plugin is not discoverable: exit status 1 — install it (https://github.com/docker/buildx#installing)")
		_, err := client.Create(ctx)
		if err == nil || !strings.Contains(err.Error(), "needs-image") ||
			!strings.Contains(err.Error(), "buildx") ||
			!strings.Contains(err.Error(), "https://github.com/docker/buildx#installing") {
			t.Fatalf("create = %v, want the refusal naming the layer, the plugin, and the install hint", err)
		}
		if prov.probed != 1 {
			t.Errorf("probes = %d, want exactly one", prov.probed)
		}
		if len(prov.created) != 0 {
			t.Errorf("clusters created (%v) before the prerequisite probe; want none", prov.created)
		}
		// The gate precedes the state store and the host tune: a
		// refusal leaves no state root behind and never touches host
		// limits.
		if _, statErr := os.Stat(cfg.StateRoot); !os.IsNotExist(statErr) {
			t.Errorf("state root %s exists after the refusal (stat err %v); want nothing created", cfg.StateRoot, statErr)
		}
		if prov.raised != 0 {
			t.Errorf("host-limit tunes = %d after the refusal; want none", prov.raised)
		}
	})

	t.Run("a passing probe lets the create proceed, one probe per run", func(t *testing.T) {
		client, prov := newClient(t, testConfig(t, 2, "full"), &imageNeedingLayer{name: "needs-image"})
		if _, err := client.Create(ctx); err != nil {
			t.Fatalf("create: %v", err)
		}
		if prov.probed != 1 {
			t.Errorf("probes = %d, want one probe for the whole run, not one per cluster", prov.probed)
		}
	})

	t.Run("a layer set that builds nothing never probes", func(t *testing.T) {
		client, prov := newClient(t, testConfig(t, 1, "full"), &recordingLayer{name: "plain"})
		prov.probeErr = errors.New("plugin not discoverable")
		if _, err := client.Create(ctx); err != nil {
			t.Fatalf("create = %v, want success: nothing builds, so the probe must not gate", err)
		}
		if prov.probed != 0 {
			t.Errorf("probes = %d, want none for a non-building layer set", prov.probed)
		}
	})

	t.Run("a custom profile that selects no building layer never probes", func(t *testing.T) {
		// The registry holds a building layer too: selecting only the
		// plain one must not fire the probe — the gate reads the
		// selected set, not the whole registry.
		cfg := testConfig(t, 1, "plain-only")
		cfg.Profiles["plain-only"] = config.Profile{Layers: []string{"plain"}}
		reg := layers.NewRegistry()
		if err := reg.Register(&recordingLayer{name: "plain"}); err != nil {
			t.Fatal(err)
		}
		if err := reg.Register(&imageNeedingLayer{name: "zz-builds"}); err != nil {
			t.Fatal(err)
		}
		prov := &buildxProbeProvisioner{fakeProvisioner: newFakeProvisioner(), probeErr: errors.New("plugin not discoverable")}
		client := newTestClient(t, cfg, reg, prov)
		client.clientset = func(string) (kubernetes.Interface, error) { return readyClientset(), nil }
		if _, err := client.Create(ctx); err != nil {
			t.Fatalf("create = %v, want success: the selected profile builds nothing", err)
		}
		if prov.probed != 0 {
			t.Errorf("probes = %d, want none — the building layer is registered but not selected", prov.probed)
		}
	})

	t.Run("one building cluster gates a mixed-profile run", func(t *testing.T) {
		cfg := testConfig(t, 2, "full")
		cfg.Clusters["p-1"] = config.ClusterOverride{Profile: "minimal"}
		client, prov := newClient(t, cfg, &imageNeedingLayer{name: "needs-image"})
		prov.probeErr = errors.New("plugin not discoverable")
		_, err := client.Create(ctx)
		if err == nil || !strings.Contains(err.Error(), "needs-image") {
			t.Fatalf("create = %v, want p-2's building profile to gate the whole run", err)
		}
		if len(prov.created) != 0 {
			t.Errorf("clusters created (%v); want none — the gate precedes the wave", prov.created)
		}
	})
}
