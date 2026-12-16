package serviceca

// The Verify check's unit suite: the health criterion (an explicit
// Degraded=False, the absent and Unknown cases included), the
// leftover sweep's decision table, and the whole check — read-only
// gates, instance binding, live contract probe, and cleanup — driven
// against a fake apiserver through the public Verify, kubeconfig load
// and client construction included, the monitoring layer's pattern.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/stackrox/kind-ocp/internal/kube"
	"github.com/stackrox/kind-ocp/layers"
)

// b64 PEM-encodes the way Secret data carries it.
func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// TestClusterOperatorHealth pins the health criterion the review
// round asked for: Available=True is not enough — Degraded must be
// explicitly False. An absent or Unknown Degraded is not health, and
// neither is silence about availability.
func TestClusterOperatorHealth(t *testing.T) {
	cond := func(name, status string) map[string]any {
		return map[string]any{"type": name, "status": status, "reason": "Because", "message": "why"}
	}
	cases := []struct {
		name        string
		conditions  []any
		wantHealthy bool
		wantWhy     string
	}{
		{
			name:        "available true and degraded false is health",
			conditions:  []any{cond("Available", "True"), cond("Degraded", "False"), cond("Upgradeable", "True")},
			wantHealthy: true,
		},
		{
			name:       "degraded absent is not health",
			conditions: []any{cond("Available", "True"), cond("Upgradeable", "True")},
			wantWhy:    "Degraded condition is absent",
		},
		{
			name:       "degraded unknown is not health",
			conditions: []any{cond("Available", "True"), cond("Degraded", "Unknown")},
			wantWhy:    "Degraded is not False",
		},
		{
			name:       "degraded true is not health",
			conditions: []any{cond("Available", "True"), cond("Degraded", "True")},
			wantWhy:    "Degraded is not False",
		},
		{
			name:       "available absent is not health",
			conditions: []any{cond("Degraded", "False")},
			wantWhy:    "Available is not True",
		},
		{
			name:       "available false is not health",
			conditions: []any{cond("Available", "False"), cond("Degraded", "False")},
			wantWhy:    "Available is not True",
		},
		{
			name:       "no conditions is not health",
			conditions: nil,
			wantWhy:    "Available is not True",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			why := clusterOperatorHealth(tc.conditions)
			if tc.wantHealthy && why != "" {
				t.Fatalf("clusterOperatorHealth = %q, want health", why)
			}
			if !tc.wantHealthy && (why == "" || !strings.Contains(why, tc.wantWhy)) {
				t.Fatalf("clusterOperatorHealth = %q, want it to name %q", why, tc.wantWhy)
			}
		})
	}
}

// TestLeftoverNamespaceSweepDecision pins the sweep's reach: a
// namespace is the sweep's to take only when it is provably stale,
// carries a well-formed token, and sits at the reserved name that
// token derives — the label alone, a fresh namespace, or a foreign
// name under the label is never touched.
func TestLeftoverNamespaceSweepDecision(t *testing.T) {
	staleBefore := time.Now()
	old := metav1.NewTime(time.Now().Add(-time.Hour))
	fresh := metav1.Now()
	meta := func(name, token string, created metav1.Time) *metav1.ObjectMeta {
		return &metav1.ObjectMeta{
			Name:              name,
			CreationTimestamp: created,
			Labels:            map[string]string{probeLabelKey: token},
		}
	}
	cases := []struct {
		name string
		meta *metav1.ObjectMeta
		take bool
	}{
		{"stale at the reserved name", meta(probeNamespaceName("deadbeef"), "deadbeef", old), true},
		{"fresh at the reserved name", meta(probeNamespaceName("deadbeef"), "deadbeef", fresh), false},
		{"stale under the label but a foreign name", meta("someone-elses", "deadbeef", old), false},
		{"stale at the reserved name but a malformed token", meta(probePrefix+"not-hex!", "not-hex!", old), false},
		{"stale at the reserved name but a wrong-length token", meta(probePrefix+"deadbeef00", "deadbeef00", old), false},
		{"stale at the reserved name with no label token", meta(probeNamespaceName("deadbeef"), "", old), false},
		{"stale with zero creation timestamp", &metav1.ObjectMeta{Name: probeNamespaceName("deadbeef"), Labels: map[string]string{probeLabelKey: "deadbeef"}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := leftoverNamespace(tc.meta, staleBefore); got != tc.take {
				t.Errorf("leftoverNamespace = %v, want %v", got, tc.take)
			}
		})
	}
}

// TestValidProbeToken pins the token shape the name derivation and
// the sweep agree on.
func TestValidProbeToken(t *testing.T) {
	for _, token := range []string{"deadbeef", "00000000", "ffffffff"} {
		if !validProbeToken(token) {
			t.Errorf("validProbeToken(%q) = false, want true", token)
		}
	}
	for _, token := range []string{"", "deadbee", "deadbeeff", "deadbef!", "DEADBEEF", "deadbeef\n"} {
		if validProbeToken(token) {
			t.Errorf("validProbeToken(%q) = true, want false", token)
		}
	}
	if got := probeNamespaceName("deadbeef"); got != "service-ca-verify-deadbeef" {
		t.Errorf("probeNamespaceName = %q, want service-ca-verify-deadbeef", got)
	}
}

// fakeAPIServer serves exactly the endpoints the layer's Verify
// touches, with the operand's behavior modeled where the check waits
// on it: the annotated Service's secret appears minted against the
// fake's CA once the Service exists, and the annotated ConfigMap
// carries the injected bundle once it exists. Namespaces delete under
// the UID precondition the check sends.
type fakeAPIServer struct {
	mu     sync.Mutex
	server *httptest.Server
	store  map[string]map[string]any
	signer *testSigner
	// mintSANs derives the SANs the modeled operand puts on the
	// fixture Service's leaf; a var so the wrong-SAN regression can
	// override it.
	mintSANs func(namespace string) []string
	// onServiceCreate, when set, runs while the fixture Service's
	// create is being served — the point after the fixture
	// namespace's create has fully succeeded and before anything
	// else, where the cancellation regression cancels the caller.
	onServiceCreate func()
	// failNamespaceDeletes makes every namespace delete fail, for the
	// cleanup-failure regression.
	failNamespaceDeletes bool
	namespaceDeletes     int
	deletedNames         []string
	// namespaceCreates counts the namespace creations served — the
	// proof a regression's probe never ran, which a namespaces-left
	// count cannot prove once a probe that ran also cleaned up.
	namespaceCreates int
}

func newFakeAPIServer(t *testing.T) *fakeAPIServer {
	t.Helper()
	api := &fakeAPIServer{
		store:    map[string]map[string]any{},
		signer:   newTestSigner(t),
		mintSANs: func(namespace string) []string { return expectedSANs(probeService, namespace) },
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		api.serve(w, r)
	})
	api.server = httptest.NewServer(mux)
	t.Cleanup(api.server.Close)
	return api
}

// seed stores one object under its serving path.
func (a *fakeAPIServer) seed(path string, obj map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.store[path] = obj
}

// serve is the fake's whole routing: the layer's reads, the probe's
// writes, and the operand's modeled mints.
func (a *fakeAPIServer) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	writeJSON := func(code int, obj any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(obj)
	}
	notFound := func() {
		writeJSON(http.StatusNotFound, map[string]any{"kind": "Status", "status": "Failure", "code": 404, "reason": "NotFound", "message": "not found"})
	}
	path := r.URL.Path

	if r.Method == http.MethodGet {
		// The modeled operand comes first, before the plain store
		// reads: the minted secret has no stored form, and the
		// annotated ConfigMap's stored form carries no injected key.
		if ns, ok := strings.CutPrefix(path, "/api/v1/namespaces/"); ok {
			// The minted secret: served once the fixture Service
			// exists, signed by the fake's CA for the Service's
			// namespace.
			if suffix, ok := strings.CutSuffix(ns, "/secrets/"+probeSecret); ok {
				if a.fixtureServiceExistsLocked(suffix) {
					crt, key := a.signer.mintLeaf(a.mintSANs(suffix))
					writeJSON(http.StatusOK, map[string]any{
						"kind": "Secret", "apiVersion": "v1",
						"metadata": map[string]any{"name": probeSecret, "namespace": suffix},
						"type":     "kubernetes.io/tls",
						"data": map[string]any{
							"tls.crt": b64(crt),
							"tls.key": b64(key),
						},
					})
					return
				}
			}
			// The annotated ConfigMap: served with the injected
			// bundle once it exists.
			if _, ok := strings.CutSuffix(ns, "/configmaps/"+probeConfigMap); ok {
				if obj, ok := a.store[path]; ok {
					injected := map[string]any{}
					for k, v := range obj["data"].(map[string]any) {
						injected[k] = v
					}
					injected[probeBundleKey] = string(a.signer.caPEM)
					writeJSON(http.StatusOK, map[string]any{
						"kind": "ConfigMap", "apiVersion": "v1",
						"metadata": obj["metadata"],
						"data":     injected,
					})
					return
				}
			}
		}
		// The Deployments, the ClusterOperator, the published CA
		// bundle, and the stored namespaces: plain reads.
		if obj, ok := a.store[path]; ok {
			writeJSON(http.StatusOK, obj)
			return
		}
		// The namespace list the leftover sweep reads: label-filtered
		// over the stored namespaces. The sweep selects on the label
		// key alone (existence), so a selector without "=" matches
		// any non-empty value under the key.
		if path == "/api/v1/namespaces" {
			selector := r.URL.Query().Get("labelSelector")
			key, value, hasValue := strings.Cut(selector, "=")
			items := []map[string]any{}
			for _, obj := range a.store {
				if obj["kind"] != "Namespace" {
					continue
				}
				meta := obj["metadata"].(map[string]any)
				labels, _ := meta["labels"].(map[string]any)
				labelled, ok := labels[key]
				if !ok || labelled == nil || labelled == "" {
					continue
				}
				if hasValue && labelled != value {
					continue
				}
				items = append(items, obj)
			}
			writeJSON(http.StatusOK, map[string]any{"kind": "NamespaceList", "apiVersion": "v1", "items": items})
			return
		}
		notFound()
		return
	}

	switch r.Method {
	case http.MethodPost:
		var obj map[string]any
		if err := json.NewDecoder(r.Body).Decode(&obj); err != nil {
			writeJSON(http.StatusBadRequest, map[string]any{"kind": "Status", "status": "Failure", "code": 400})
			return
		}
		if path == "/api/v1/namespaces" {
			a.namespaceCreates++
			meta := obj["metadata"].(map[string]any)
			meta["uid"] = "ns-uid-" + fmt.Sprint(len(a.store))
			meta["creationTimestamp"] = time.Now().UTC().Format(time.RFC3339)
			obj["kind"] = "Namespace"
			a.store[path+"/"+meta["name"].(string)] = obj
			writeJSON(http.StatusCreated, obj)
			return
		}
		if ns, ok := strings.CutPrefix(path, "/api/v1/namespaces/"); ok {
			if strings.HasSuffix(ns, "/services") || strings.HasSuffix(ns, "/configmaps") {
				if strings.HasSuffix(ns, "/services") && a.onServiceCreate != nil {
					a.onServiceCreate()
				}
				meta := obj["metadata"].(map[string]any)
				meta["uid"] = "obj-uid"
				meta["creationTimestamp"] = time.Now().UTC().Format(time.RFC3339)
				a.store[path+"/"+meta["name"].(string)] = obj
				writeJSON(http.StatusCreated, obj)
				return
			}
		}
		writeJSON(http.StatusForbidden, map[string]any{"kind": "Status", "status": "Failure", "code": 403})
	case http.MethodDelete:
		if ns, ok := strings.CutPrefix(path, "/api/v1/namespaces/"); ok && !strings.Contains(ns, "/") {
			obj, exists := a.store[path]
			if !exists {
				notFound()
				return
			}
			a.namespaceDeletes++
			if a.failNamespaceDeletes {
				writeJSON(http.StatusInternalServerError, map[string]any{"kind": "Status", "status": "Failure", "code": 500, "message": "delete refused"})
				return
			}
			var opts metav1.DeleteOptions
			_ = json.NewDecoder(r.Body).Decode(&opts)
			meta := obj["metadata"].(map[string]any)
			if opts.Preconditions != nil && opts.Preconditions.UID != nil && string(*opts.Preconditions.UID) != meta["uid"].(string) {
				writeJSON(http.StatusConflict, map[string]any{"kind": "Status", "status": "Failure", "code": 409, "reason": "Conflict", "message": "uid mismatch"})
				return
			}
			delete(a.store, path)
			a.deletedNames = append(a.deletedNames, ns)
			writeJSON(http.StatusOK, obj)
			return
		}
		writeJSON(http.StatusForbidden, map[string]any{"kind": "Status", "status": "Failure", "code": 403})
	default:
		writeJSON(http.StatusMethodNotAllowed, map[string]any{"kind": "Status", "status": "Failure", "code": 405})
	}
}

// fixtureServiceExistsLocked reports whether the probe's fixture
// Service is stored in the namespace — the operand's mint trigger.
func (a *fakeAPIServer) fixtureServiceExistsLocked(namespace string) bool {
	obj, ok := a.store["/api/v1/namespaces/"+namespace+"/services/"+probeService]
	if !ok {
		return false
	}
	meta := obj["metadata"].(map[string]any)
	return meta["name"] == probeService
}

// healthy seeds every object the read-only checks read: both
// Deployments Available on the pinned image, the ClusterOperator's
// full verdict, and the published CA bundle.
// healthy seeds the healthy cluster at the compiled pin — the cluster
// a default create leaves behind.
func (a *fakeAPIServer) healthy(t *testing.T) {
	t.Helper()
	a.healthyAtImage(t, OperatorImage)
}

// healthyAtImage seeds the healthy cluster with both Deployments
// running the given image — the cluster a create with an override
// leaves behind.
func (a *fakeAPIServer) healthyAtImage(t *testing.T, image string) {
	t.Helper()
	deployment := func(namespace, name, container string) map[string]any {
		return map[string]any{
			"apiVersion": "apps/v1", "kind": "Deployment",
			"metadata": map[string]any{"name": name, "namespace": namespace, "generation": 1},
			"spec": map[string]any{
				"replicas": 1,
				"template": map[string]any{"spec": map[string]any{
					"containers": []any{map[string]any{"name": container, "image": image}},
				}},
			},
			"status": map[string]any{
				"observedGeneration": 1, "replicas": 1, "updatedReplicas": 1, "availableReplicas": 1,
				"conditions": []any{map[string]any{"type": "Available", "status": "True"}},
			},
		}
	}
	a.seed("/apis/apps/v1/namespaces/"+OperatorNamespace+"/deployments/"+OperatorDeployment, deployment(OperatorNamespace, OperatorDeployment, "service-ca-operator"))
	a.seed("/apis/apps/v1/namespaces/"+OperandNamespace+"/deployments/"+OperandDeployment, deployment(OperandNamespace, OperandDeployment, "service-ca-controller"))
	a.seed("/apis/config.openshift.io/v1/clusteroperators/"+ClusterOperatorName, map[string]any{
		"apiVersion": "config.openshift.io/v1", "kind": "ClusterOperator",
		"metadata": map[string]any{"name": ClusterOperatorName},
		"status": map[string]any{"conditions": []any{
			map[string]any{"type": "Available", "status": "True", "reason": "AsExpected"},
			map[string]any{"type": "Degraded", "status": "False", "reason": "AsExpected"},
			map[string]any{"type": "Upgradeable", "status": "True", "reason": "AsExpected"},
		}},
	})
	a.seed("/api/v1/namespaces/"+OperandNamespace+"/configmaps/"+SigningCABundleConfigMap, map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": SigningCABundleConfigMap, "namespace": OperandNamespace},
		"data":     map[string]any{SigningCABundleKey: string(a.signer.caPEM)},
	})
	// The cluster instance the instance binding reads.
	a.seed("/api/v1/namespaces/kube-system", map[string]any{
		"apiVersion": "v1", "kind": "Namespace",
		"metadata": map[string]any{"name": "kube-system", "uid": "the-live-instance"},
	})
}

// seedLeftover stores one leftover fixture namespace with the given
// name, token label, and age.
func (a *fakeAPIServer) seedLeftover(name, token string, age time.Duration) {
	a.seed("/api/v1/namespaces/"+name, map[string]any{
		"apiVersion": "v1", "kind": "Namespace",
		"metadata": map[string]any{
			"name":              name,
			"uid":               "leftover-uid",
			"creationTimestamp": time.Now().Add(-age).UTC().Format(time.RFC3339),
			"labels":            map[string]any{probeLabelKey: token},
		},
	})
}

// kubeconfig writes a kubeconfig pointing at the fake, the shape
// RESTConfig's private-file check accepts.
func (a *fakeAPIServer) kubeconfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "kubeconfig")
	content := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: fake
  cluster:
    server: %s
contexts:
- name: fake
  context:
    cluster: fake
    user: fake
current-context: fake
users:
- name: fake
  user: {}
`, a.server.URL)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// envFor builds the Verify env against the fake.
func (a *fakeAPIServer) envFor(t *testing.T) layers.Env {
	t.Helper()
	return layers.Env{KubeconfigPath: a.kubeconfig(t)}
}

// fixtureNamespacesLeft reports how many labeled fixture namespaces
// remain stored — the "left no state behind" assertion.
func (a *fakeAPIServer) fixtureNamespacesLeft() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	left := 0
	for _, obj := range a.store {
		if obj["kind"] != "Namespace" {
			continue
		}
		meta := obj["metadata"].(map[string]any)
		if strings.HasPrefix(meta["name"].(string), probePrefix) {
			left++
		}
	}
	return left
}

func TestVerifyPassesOnAHealthyClusterAndLeavesNoState(t *testing.T) {
	api := newFakeAPIServer(t)
	api.healthy(t)
	if err := (Layer{}).Verify(context.Background(), api.envFor(t)); err != nil {
		t.Fatalf("Verify on a healthy cluster = %v, want nil", err)
	}
	if left := api.fixtureNamespacesLeft(); left != 0 {
		t.Errorf("fixture namespaces left behind = %d, want 0 — Verify must leave no state", left)
	}
	if api.namespaceDeletes == 0 {
		t.Error("no fixture namespace delete was issued — the probe's cleanup did not run")
	}
}

// TestVerifyFollowsTheImageOverride proves the two-sided claim: Verify
// derives the effective image from the Env's settings, so a cluster
// created with an override passes Verify under the overriding
// configuration and fails under the default one, naming the drift —
// create and verify must run with the same configuration.
func TestVerifyFollowsTheImageOverride(t *testing.T) {
	api := newFakeAPIServer(t)
	api.healthyAtImage(t, operatorOverride)

	overrideEnv := api.envFor(t)
	overrideEnv.Settings = settingsFor(t,
		"service-ca:\n  images:\n    operator: "+operatorOverride+"\n")
	if err := (Layer{}).Verify(context.Background(), overrideEnv); err != nil {
		t.Fatalf("Verify on an overridden cluster with the overriding configuration = %v, want nil", err)
	}
	if left := api.fixtureNamespacesLeft(); left != 0 || api.namespaceDeletes == 0 {
		t.Errorf("the contract probe did not run cleanly (fixtures left %d, deletes %d)", left, api.namespaceDeletes)
	}

	deletes := api.namespaceDeletes
	err := (Layer{}).Verify(context.Background(), api.envFor(t))
	if err == nil {
		t.Fatal("Verify on an overridden cluster with the default configuration = nil, want the drift named")
	}
	for _, want := range []string{OperatorImage, operatorOverride} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Verify = %v, want the drift naming both the compiled default %q and what runs %q", err, OperatorImage, operatorOverride)
		}
	}
	if api.namespaceDeletes != deletes {
		t.Error("the default-configuration run probed an unverified setup, want the probe skipped")
	}
}

// The review round's P2, as a Verify-level regression: a ClusterOperator
// whose Degraded condition is absent or Unknown FAILs the check, and
// the probe never runs against a cluster whose health was not
// verified.
func TestVerifyFailsWhenDegradedIsAbsentOrUnknown(t *testing.T) {
	for _, tc := range []struct {
		name       string
		conditions []any
	}{
		{"absent", []any{
			map[string]any{"type": "Available", "status": "True"},
			map[string]any{"type": "Upgradeable", "status": "True"},
		}},
		{"unknown", []any{
			map[string]any{"type": "Available", "status": "True"},
			map[string]any{"type": "Degraded", "status": "Unknown"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPIServer(t)
			api.healthy(t)
			api.seed("/apis/config.openshift.io/v1/clusteroperators/"+ClusterOperatorName, map[string]any{
				"apiVersion": "config.openshift.io/v1", "kind": "ClusterOperator",
				"metadata": map[string]any{"name": ClusterOperatorName},
				"status":   map[string]any{"conditions": tc.conditions},
			})
			err := (Layer{}).Verify(context.Background(), api.envFor(t))
			if err == nil {
				t.Fatalf("Verify with Degraded %s = nil, want the failure", tc.name)
			}
			if !strings.Contains(err.Error(), "Degraded") {
				t.Errorf("Verify = %v, want the Degraded condition named", err)
			}
			if !strings.Contains(err.Error(), "probe did not run") {
				t.Errorf("Verify = %v, want the skipped probe named", err)
			}
			if left := api.fixtureNamespacesLeft(); left != 0 {
				t.Errorf("fixture namespaces = %d, want 0 (no probe on an unhealthy cluster)", left)
			}
		})
	}
}

// A drifted image is refused, not probed: the probe launches nothing
// on a reference this build did not pin.
func TestVerifyFailsWhenTheOperatorImageDrifted(t *testing.T) {
	api := newFakeAPIServer(t)
	api.healthy(t)
	api.seed("/apis/apps/v1/namespaces/"+OperatorNamespace+"/deployments/"+OperatorDeployment, map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": OperatorDeployment, "namespace": OperatorNamespace, "generation": 1},
		"spec": map[string]any{
			"replicas": 1,
			"template": map[string]any{"spec": map[string]any{
				"containers": []any{map[string]any{"name": "service-ca-operator", "image": "quay.io/openshift/origin-service-ca-operator:v9.9.9"}},
			}},
		},
		"status": map[string]any{
			"observedGeneration": 1, "replicas": 1, "updatedReplicas": 1, "availableReplicas": 1,
			"conditions": []any{map[string]any{"type": "Available", "status": "True"}},
		},
	})
	err := (Layer{}).Verify(context.Background(), api.envFor(t))
	if err == nil {
		t.Fatal("Verify with a drifted image = nil, want the refusal")
	}
	if !strings.Contains(err.Error(), OperatorImage) || !strings.Contains(err.Error(), "v9.9.9") {
		t.Errorf("Verify = %v, want the drifted reference and the effective image named", err)
	}
}

// Mid-rollout a Deployment reports Available from its old template's
// replica while its spec already carries the pin, so the
// pinned-reference check alone says nothing about what serves: the
// check FAILs on the incomplete rollout and the probe never runs.
// Here 2 replicas with 1 updated and 1 available — the available
// replica is the old image.
func TestVerifyFailsWhileAnOldReplicaIsStillAvailable(t *testing.T) {
	api := newFakeAPIServer(t)
	api.healthy(t)
	api.seed("/apis/apps/v1/namespaces/"+OperatorNamespace+"/deployments/"+OperatorDeployment, map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": OperatorDeployment, "namespace": OperatorNamespace, "generation": 1},
		"spec": map[string]any{
			"replicas": 2,
			"template": map[string]any{"spec": map[string]any{
				"containers": []any{map[string]any{"name": "service-ca-operator", "image": OperatorImage}},
			}},
		},
		"status": map[string]any{
			"observedGeneration": 1, "replicas": 2, "updatedReplicas": 1, "availableReplicas": 1,
			"conditions": []any{map[string]any{"type": "Available", "status": "True"}},
		},
	})
	err := (Layer{}).Verify(context.Background(), api.envFor(t))
	if err == nil {
		t.Fatal("Verify with an old replica still available = nil, want the refusal")
	}
	if !strings.Contains(err.Error(), "rollout is not complete") || !strings.Contains(err.Error(), "updated replicas") {
		t.Errorf("Verify = %v, want the incomplete rollout named with its reason", err)
	}
	if !strings.Contains(err.Error(), "probe did not run") {
		t.Errorf("Verify = %v, want the skipped probe named", err)
	}
	if creates := api.namespaceCreates; creates != 0 {
		t.Errorf("fixture namespace creates = %d, want 0 — the probe never ran against a mid-rollout Deployment", creates)
	}
}

// A Deployment scaled to zero reports both a completed rollout and
// Available — zero available satisfies zero desired, which is why a
// real cluster writes MinimumReplicasAvailable — so neither the
// Available condition nor the rollout gate catches it: the
// available-replica count does, and the probe never runs.
func TestVerifyFailsWhenTheOperatorIsScaledToZero(t *testing.T) {
	api := newFakeAPIServer(t)
	api.healthy(t)
	api.seed("/apis/apps/v1/namespaces/"+OperatorNamespace+"/deployments/"+OperatorDeployment, map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": OperatorDeployment, "namespace": OperatorNamespace, "generation": 1},
		"spec": map[string]any{
			"replicas": 0,
			"template": map[string]any{"spec": map[string]any{
				"containers": []any{map[string]any{"name": "service-ca-operator", "image": OperatorImage}},
			}},
		},
		"status": map[string]any{
			"observedGeneration": 1, "replicas": 0, "updatedReplicas": 0, "availableReplicas": 0,
			"conditions": []any{map[string]any{"type": "Available", "status": "True", "reason": "MinimumReplicasAvailable"}},
		},
	})
	err := (Layer{}).Verify(context.Background(), api.envFor(t))
	if err == nil {
		t.Fatal("Verify with the operator scaled to zero = nil, want the refusal")
	}
	if !strings.Contains(err.Error(), "no available replicas") {
		t.Errorf("Verify = %v, want the zero-replica refusal named", err)
	}
	if !strings.Contains(err.Error(), "probe did not run") {
		t.Errorf("Verify = %v, want the skipped probe named", err)
	}
	if creates := api.namespaceCreates; creates != 0 {
		t.Errorf("fixture namespace creates = %d, want 0 — the probe never ran against a scaled-to-zero operator", creates)
	}
}

// The mutating probe is bound to the cluster instance the embedding
// validated: a kubeconfig pointing at a replaced cluster is refused
// before anything is created.
func TestVerifyRefusesToProbeAReplacedCluster(t *testing.T) {
	api := newFakeAPIServer(t)
	api.healthy(t)
	env := api.envFor(t)
	env.ClusterInstanceID = "the-instance-the-record-named"
	err := (Layer{}).Verify(context.Background(), env)
	if err == nil {
		t.Fatal("Verify against a replaced cluster = nil, want the refusal")
	}
	if !strings.Contains(err.Error(), "replaced") {
		t.Errorf("Verify = %v, want the replacement named", err)
	}
	if left := api.fixtureNamespacesLeft(); left != 0 {
		t.Errorf("fixture namespaces = %d, want 0 (no probe against an unverified cluster)", left)
	}
}

// The security round's cleanup finding, as a Verify-level regression:
// a caller that cancels after the fixture namespace's create has
// succeeded must not strand the namespace. The cancellation lands
// while the fixture Service's create is being served — the namespace
// create has fully returned by then — so the contract proof fails on
// the canceled context, and the cleanup must still delete the
// namespace under its own detached, bounded context. Under the old
// inherited-cancellation cleanup this test fails twice over: the
// error names the cleanup failure, and the namespace stays.
func TestVerifyCleansUpWhenTheCallerCancelsAfterTheCreate(t *testing.T) {
	api := newFakeAPIServer(t)
	api.healthy(t)
	ctx, cancel := context.WithCancel(context.Background())
	api.mu.Lock()
	api.onServiceCreate = cancel
	api.mu.Unlock()
	err := (Layer{}).Verify(ctx, api.envFor(t))
	cancel()
	if err == nil {
		t.Fatal("Verify with a mid-probe cancellation = nil, want the contract failure")
	}
	if !strings.Contains(err.Error(), "context canceled") {
		t.Errorf("Verify = %v, want the contract failure naming the canceled context", err)
	}
	if strings.Contains(err.Error(), "failed to clean up") {
		t.Errorf("Verify = %v, want the cleanup to run detached from the canceled caller, not to fail with it", err)
	}
	if left := api.fixtureNamespacesLeft(); left != 0 {
		t.Errorf("fixture namespaces left = %d, want 0 — the cleanup must survive the caller's cancellation", left)
	}
	deleted := false
	api.mu.Lock()
	for _, name := range api.deletedNames {
		if strings.HasPrefix(name, probePrefix) {
			deleted = true
		}
	}
	api.mu.Unlock()
	if !deleted {
		t.Error("the fixture namespace was not deleted — the cleanup did not run")
	}
}

// A probe whose cleanup fails is a FAIL that names the leftover: a
// PASS that leaves a namespace behind proves nothing it can be
// trusted on.
func TestVerifyFailsWhenTheFixtureCannotBeCleanedUp(t *testing.T) {
	api := newFakeAPIServer(t)
	api.healthy(t)
	api.mu.Lock()
	api.failNamespaceDeletes = true
	api.mu.Unlock()
	err := (Layer{}).Verify(context.Background(), api.envFor(t))
	if err == nil {
		t.Fatal("Verify with a failing cleanup = nil, want the failure")
	}
	if !strings.Contains(err.Error(), "cleaning up") || !strings.Contains(err.Error(), probePrefix) {
		t.Errorf("Verify = %v, want the cleanup failure and the leftover namespace named", err)
	}
}

// The sweep removes a crashed run's stale leftover before the probe
// runs, and leaves everything that is not provably its own: a fresh
// namespace under the label and a foreign name are not touched.
func TestRunContractProbeRemovesStaleLeftoversOnly(t *testing.T) {
	api := newFakeAPIServer(t)
	api.seedLeftover(probeNamespaceName("deadbeef"), "deadbeef", 24*time.Hour)
	api.seedLeftover(probeNamespaceName("feedface"), "feedface", time.Minute)
	api.seedLeftover("someone-elses", "deadbeef", 24*time.Hour)

	caPEM := api.signer.caPEM
	client := api.clientFor(t)
	if err := runContractProbe(context.Background(), client, caPEM, probeTimeout); err != nil {
		t.Fatalf("runContractProbe = %v, want nil", err)
	}
	api.mu.Lock()
	deleted := append([]string(nil), api.deletedNames...)
	foreignStillThere := func() bool {
		_, ok := api.store["/api/v1/namespaces/someone-elses"]
		return ok
	}()
	api.mu.Unlock()
	// Two deletes are the sweep's whole work: the stale leftover
	// before anything is created, and this run's own fixture
	// namespace at the end.
	if len(deleted) != 2 || deleted[0] != probeNamespaceName("deadbeef") || !strings.HasPrefix(deleted[1], probePrefix) {
		t.Errorf("deleted namespaces = %v, want the stale leftover %s first and this run's own fixture second",
			deleted, probeNamespaceName("deadbeef"))
	}
	// The fresh leftover and the foreign name are not the sweep's to
	// take, and they survive.
	if !foreignStillThere {
		t.Error("the foreign-named namespace was removed — the label alone is not ownership")
	}
	if left := api.fixtureNamespacesLeft(); left != 1 {
		t.Errorf("fixture-prefixed namespaces left = %d, want 1 (the fresh leftover)", left)
	}
}

// A failed contract check still cleans up: the minted secret here
// carries the wrong SANs, the verification refuses it, and the
// fixture namespace is removed anyway.
func TestRunContractProbeCleansUpAfterAContractFailure(t *testing.T) {
	api := newFakeAPIServer(t)
	// The modeled operand mints leaves whose SANs name another
	// service, so the contract's SAN check refuses the pair.
	api.mu.Lock()
	api.mintSANs = func(string) []string {
		return []string{"elsewhere.other-ns.svc", "elsewhere.other-ns.svc.cluster.local"}
	}
	api.mu.Unlock()

	client := api.clientFor(t)
	err := runContractProbe(context.Background(), client, api.signer.caPEM, probeTimeout)
	if err == nil {
		t.Fatal("runContractProbe with wrong-SAN mints = nil, want the refusal")
	}
	if !strings.Contains(err.Error(), "SANs") {
		t.Errorf("runContractProbe = %v, want the SAN refusal named", err)
	}
	if left := api.fixtureNamespacesLeft(); left != 0 {
		t.Errorf("fixture namespaces left = %d, want 0 — a failed probe still cleans up", left)
	}
}

// clientFor builds the layer's client against the fake apiserver,
// the same construction Verify uses.
func (a *fakeAPIServer) clientFor(t *testing.T) *kube.Client {
	t.Helper()
	client, err := kube.NewClient(a.kubeconfig(t))
	if err != nil {
		t.Fatalf("building the fake client: %v", err)
	}
	return client
}
