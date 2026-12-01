package routeshim

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/guzalv/kind-ocp/internal/kube"
	"github.com/guzalv/kind-ocp/layers"
)

// fakeAPIServer is an in-memory apiserver carrying the API surface the
// layer touches: it stores applies, answers deployment reads as rolled
// out, simulates the kubelet (running the probe's pods), the
// route-shim controller (admitting the probe's Route and programming
// its NodePort Service), and the apiserver's garbage collector
// (removing the owned Service with its Route). Every request is
// recorded.
type fakeAPIServer struct {
	server *httptest.Server

	mu     sync.Mutex
	store  map[string]*unstructured.Unstructured // object path → object
	calls  []string                              // "METHOD path" of every object request, in order
	nextID int

	// serveRoutes simulates the controller: a Route create programs
	// the owned NodePort Service and admits the Route's status.
	serveRoutes bool
	// wrongFetchBody makes the simulated fetch pod return a body that
	// is not the served response.
	wrongFetchBody bool
	// failFetchPods makes the simulated fetch pod Fail with a
	// terminated container — a real fetch exit, for the fast-fail
	// regression.
	failFetchPods bool
	// simulateGC removes Services owned by a Route when the Route is
	// deleted.
	simulateGC bool
	// foreignRBACRule, when set, is re-attached to every stored Role
	// in a watched namespace after an apply — the one server-side-apply
	// behavior the drift regression needs (a foreign field manager's
	// rule survives the layer's apply).
	foreignRBACRule []any
}

func newFakeAPIServer(t *testing.T) *fakeAPIServer {
	t.Helper()
	api := &fakeAPIServer{
		store:       map[string]*unstructured.Unstructured{},
		serveRoutes: true,
		simulateGC:  true,
	}
	mux := http.NewServeMux()

	mux.HandleFunc("/api", func(w http.ResponseWriter, _ *http.Request) {
		api.write(w, `{"kind":"APIVersions","versions":["v1"],
		"serverAddressByClientCIDRs":[{"clientCIDR":"0.0.0.0/0","serverAddress":"127.0.0.1"}]}`)
	})
	mux.HandleFunc("/apis", func(w http.ResponseWriter, _ *http.Request) {
		api.write(w, `{"kind":"APIGroupList","apiVersion":"v1","groups":[
		{"name":"apps","versions":[{"groupVersion":"apps/v1","version":"v1"}],"preferredVersion":{"groupVersion":"apps/v1","version":"v1"}},
		{"name":"rbac.authorization.k8s.io","versions":[{"groupVersion":"rbac.authorization.k8s.io/v1","version":"v1"}],"preferredVersion":{"groupVersion":"rbac.authorization.k8s.io/v1","version":"v1"}},
		{"name":"route.openshift.io","versions":[{"groupVersion":"route.openshift.io/v1","version":"v1"}],"preferredVersion":{"groupVersion":"route.openshift.io/v1","version":"v1"}}]}`)
	})
	mux.HandleFunc("/api/v1", func(w http.ResponseWriter, _ *http.Request) {
		api.write(w, `{"kind":"APIResourceList","groupVersion":"v1","resources":[
		{"name":"namespaces","singularName":"namespace","namespaced":false,"kind":"Namespace","verbs":["get","patch"]},
		{"name":"serviceaccounts","singularName":"serviceaccount","namespaced":true,"kind":"ServiceAccount","verbs":["get","patch"]},
		{"name":"services","singularName":"service","namespaced":true,"kind":"Service","verbs":["get","list","create","update","delete","patch"]},
		{"name":"pods","singularName":"pod","namespaced":true,"kind":"Pod","verbs":["get","list","create","delete","patch"]},
		{"name":"nodes","singularName":"node","namespaced":false,"kind":"Node","verbs":["get","list"]}]}`)
	})
	groupResources := map[string]string{
		"/apis/apps/v1": `{"kind":"APIResourceList","groupVersion":"apps/v1","resources":[
		{"name":"deployments","singularName":"deployment","namespaced":true,"kind":"Deployment","verbs":["get","patch"]}]}`,
		"/apis/rbac.authorization.k8s.io/v1": `{"kind":"APIResourceList","groupVersion":"rbac.authorization.k8s.io/v1","resources":[
		{"name":"roles","singularName":"role","namespaced":true,"kind":"Role","verbs":["get","patch"]},
		{"name":"rolebindings","singularName":"rolebinding","namespaced":true,"kind":"RoleBinding","verbs":["get","patch"]}]}`,
		"/apis/route.openshift.io/v1": `{"kind":"APIResourceList","groupVersion":"route.openshift.io/v1","resources":[
		{"name":"routes","singularName":"route","namespaced":true,"kind":"Route","verbs":["get","list","create","delete","patch"]}]}`,
	}
	mux.HandleFunc("/apis/", func(w http.ResponseWriter, r *http.Request) {
		if body, ok := groupResources[r.URL.Path]; ok {
			api.write(w, body)
			return
		}
		api.handleObject(w, r)
	})
	mux.HandleFunc("/api/v1/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/log") {
			api.handlePodLog(w, r)
			return
		}
		api.handleObject(w, r)
	})

	api.server = httptest.NewServer(mux)
	t.Cleanup(api.server.Close)
	return api
}

// handleObject serves one object request against the store.
func (a *fakeAPIServer) handleObject(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	a.calls = append(a.calls, r.Method+" "+strings.SplitN(r.URL.RequestURI(), "?", 2)[0])
	a.mu.Unlock()

	body := func() *unstructured.Unstructured {
		var obj unstructured.Unstructured
		if err := json.NewDecoder(r.Body).Decode(&obj); err != nil {
			http.Error(w, fmt.Sprintf("decoding request body: %v", err), http.StatusBadRequest)
			return nil
		}
		return &obj
	}
	key := strings.TrimSuffix(r.URL.Path, "/")

	switch r.Method {
	case http.MethodPatch:
		obj := body()
		if obj == nil {
			return
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		if len(a.foreignRBACRule) > 0 && strings.HasSuffix(key, "/roles/"+controllerName) {
			rules, _, _ := unstructured.NestedSlice(obj.Object, "rules")
			_ = unstructured.SetNestedSlice(obj.Object, append(rules, a.foreignRBACRule...), "rules")
		}
		a.store[key] = obj
		a.write(w, rawJSON(obj))
	case http.MethodPost:
		obj := body()
		if obj == nil {
			return
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		if _, exists := a.store[key+"/"+obj.GetName()]; exists {
			a.conflict(w, obj.GetName())
			return
		}
		a.nextID++
		obj.SetUID(types.UID(fmt.Sprintf("fake-uid-%d", a.nextID)))
		obj.SetGeneration(1)
		a.store[key+"/"+obj.GetName()] = obj
		if obj.GetKind() == "Route" {
			a.simulateController(obj)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		a.write(w, rawJSON(obj))
	case http.MethodPut:
		obj := body()
		if obj == nil {
			return
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		a.store[key] = obj
		a.write(w, rawJSON(obj))
	case http.MethodGet:
		a.mu.Lock()
		defer a.mu.Unlock()
		if strings.HasSuffix(key, "/nodes") {
			a.write(w, rawJSON(mustUnstructured(&corev1.NodeList{
				TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "NodeList"},
				Items: []corev1.Node{{
					TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Node"},
					ObjectMeta: metav1.ObjectMeta{Name: "fake-node", UID: "node-uid"},
					Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
						{Type: corev1.NodeInternalIP, Address: "192.0.2.10"},
					}},
				}},
			})))
			return
		}
		if strings.HasSuffix(key, "/pods") || strings.HasSuffix(key, "/services") || strings.HasSuffix(key, "/routes") {
			a.listObjects(w, r, key)
			return
		}
		stored, ok := a.store[key]
		if !ok {
			a.notFound(w, key)
			return
		}
		synthesized := stored.DeepCopy()
		switch {
		case strings.Contains(key, "/deployments/"):
			// The rollout wait's and Verify's condition: a fully
			// rolled-out, available deployment.
			_ = unstructured.SetNestedField(synthesized.Object, synthesized.GetGeneration(), "status", "observedGeneration")
			for _, field := range []string{"updatedReplicas", "availableReplicas", "replicas"} {
				_ = unstructured.SetNestedField(synthesized.Object, int64(1), "status", field)
			}
			_ = unstructured.SetNestedSlice(synthesized.Object, []any{
				map[string]any{"type": "Available", "status": "True"},
			}, "status", "conditions")
		case strings.Contains(key, "/pods/"):
			// The kubelet's answer: the serving pod Runs, the fetch
			// pod Succeeds — the phase the probe waits on — or, when
			// the regression asks for it, Fails with a terminated
			// container the way a real nonzero fetch exit does.
			phase := "Running"
			if containerArgs, _, _ := unstructured.NestedSlice(synthesized.Object, "spec", "containers"); len(containerArgs) > 0 {
				if c, ok := containerArgs[0].(map[string]any); ok {
					if args, ok := c["args"].([]any); ok && len(args) > 0 {
						if s, ok := args[0].(string); ok && s == "fetch" {
							phase = "Succeeded"
							if a.failFetchPods {
								phase = "Failed"
								_ = unstructured.SetNestedSlice(synthesized.Object, []any{map[string]any{
									"name":  "fetch",
									"state": map[string]any{"terminated": map[string]any{"exitCode": int64(1), "reason": "Error"}},
								}}, "status", "containerStatuses")
							}
						}
					}
				}
			}
			_ = unstructured.SetNestedField(synthesized.Object, phase, "status", "phase")
		}
		a.write(w, rawJSON(synthesized))
	case http.MethodDelete:
		a.mu.Lock()
		defer a.mu.Unlock()
		stored, ok := a.store[key]
		if !ok {
			a.notFound(w, key)
			return
		}
		delete(a.store, key)
		if stored.GetKind() == "Route" && a.simulateGC {
			// The garbage collector's answer: the Route's owned
			// dependents go with it.
			ownerUID := stored.GetUID()
			for path, obj := range a.store {
				if obj.GetKind() != "Service" || !strings.Contains(path, "/services/") {
					continue
				}
				for _, ref := range obj.GetOwnerReferences() {
					if ref.UID == ownerUID {
						delete(a.store, path)
					}
				}
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"kind":"Status","status":"Success"}`))
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// listObjects answers one collection GET with the store's objects of
// that kind in the collection's namespace, filtered by the label
// selector when one is given.
func (a *fakeAPIServer) listObjects(w http.ResponseWriter, r *http.Request, collectionKey string) {
	namespace := ""
	if parts := strings.Split(collectionKey, "/"); len(parts) > 3 && parts[1] == "api" {
		namespace = parts[4]
	}
	kind := ""
	switch {
	case strings.HasSuffix(collectionKey, "/pods"):
		kind = "Pod"
	case strings.HasSuffix(collectionKey, "/services"):
		kind = "Service"
	case strings.HasSuffix(collectionKey, "/routes"):
		kind = "Route"
	}
	selector := map[string]string{}
	if raw := r.URL.Query().Get("labelSelector"); raw != "" {
		for _, pair := range strings.Split(raw, ",") {
			kv := strings.SplitN(pair, "=", 2)
			if len(kv) == 2 {
				selector[kv[0]] = kv[1]
			} else {
				selector[kv[0]] = ""
			}
		}
	}
	items := []any{}
	for path, obj := range a.store {
		if obj.GetKind() != kind || !strings.HasPrefix(path, collectionKey+"/") {
			continue
		}
		if namespace != "" && obj.GetNamespace() != namespace {
			continue
		}
		if len(selector) > 0 {
			labels := obj.GetLabels()
			matched := true
			for k, v := range selector {
				if labels[k] != v {
					matched = false
					break
				}
			}
			if !matched {
				continue
			}
		}
		items = append(items, obj.Object)
	}
	a.write(w, map[string]any{"apiVersion": "v1", "kind": kind + "List", "items": items})
}

// handlePodLog answers the fetch pod's log with the body the served
// workload would have returned through the NodePort — or the wrong
// one, when the regression asks for it.
func (a *fakeAPIServer) handlePodLog(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	a.calls = append(a.calls, r.Method+" "+strings.SplitN(r.URL.RequestURI(), "?", 2)[0])
	a.mu.Unlock()
	body := probeResponseBody
	if a.wrongFetchBody {
		body = "something else entirely\n"
	}
	_, _ = w.Write([]byte(body))
}

// simulateController is the route-shim controller's answer to a Route
// create: the owned NodePort Service appears, and the Route's status
// is admitted with the host the real controller would publish. The
// caller holds a.mu.
func (a *fakeAPIServer) simulateController(route *unstructured.Unstructured) {
	if !a.serveRoutes {
		return
	}
	spec, _, _ := unstructured.NestedMap(route.Object, "spec")
	host, _, _ := unstructured.NestedString(spec, "host")
	if host == "" {
		host = route.GetName() + "-" + route.GetNamespace() + ".apps.kind-platform.example.com"
	}
	a.nextID++
	owned := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata": map[string]any{
			"name":            route.GetName() + "-route-shim",
			"namespace":       route.GetNamespace(),
			"uid":             fmt.Sprintf("fake-owned-svc-%d", a.nextID),
			"ownerReferences": []any{map[string]any{"apiVersion": "route.openshift.io/v1", "kind": "Route", "name": route.GetName(), "uid": string(route.GetUID()), "controller": true}},
		},
		"spec": map[string]any{
			"type":     "NodePort",
			"selector": map[string]any{"app": "served"},
			"ports":    []any{map[string]any{"port": int64(80), "targetPort": int64(8080), "nodePort": int64(31234), "protocol": "TCP"}},
		},
	}}
	a.store[fmt.Sprintf("/api/v1/namespaces/%s/services/%s", route.GetNamespace(), owned.GetName())] = owned
	_ = unstructured.SetNestedSlice(route.Object, []any{map[string]any{
		"host":           host,
		"routerName":     "default",
		"wildcardPolicy": "None",
		"conditions": []any{map[string]any{
			"type": "Admitted", "status": "True",
		}},
	}}, "status", "ingress")
}

func (a *fakeAPIServer) conflict(w http.ResponseWriter, name string) {
	w.WriteHeader(http.StatusConflict)
	_, _ = fmt.Fprintf(w, `{"kind":"Status","message":"%s already exists"}`, name)
}

func (a *fakeAPIServer) notFound(w http.ResponseWriter, path string) {
	w.WriteHeader(http.StatusNotFound)
	_, _ = fmt.Fprintf(w, `{"kind":"Status","message":"%s not found"}`, path)
}

func (a *fakeAPIServer) write(w http.ResponseWriter, obj any) {
	w.Header().Set("Content-Type", "application/json")
	switch body := obj.(type) {
	case string:
		_, _ = w.Write([]byte(body))
	case []byte:
		_, _ = w.Write(body)
	default:
		_ = json.NewEncoder(w).Encode(obj)
	}
}

func rawJSON(obj *unstructured.Unstructured) []byte {
	body, err := json.Marshal(obj)
	if err != nil {
		return []byte(`{}`)
	}
	return body
}

// stored reads one object back as unstructured, or nil.
func (a *fakeAPIServer) stored(path string) *unstructured.Unstructured {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.store[path]
}

// countKind counts stored objects of one kind.
func (a *fakeAPIServer) countKind(kind string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, obj := range a.store {
		if obj.GetKind() == kind {
			n++
		}
	}
	return n
}

// writeKubeconfig writes a kubeconfig pointing at serverURL, the same
// shape the state store exports.
func writeKubeconfig(t *testing.T, serverURL string) string {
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
`, serverURL)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func testEnv(kubeconfig string) layers.Env {
	return layers.Env{
		ClusterName:    "kind-ocp-1",
		KubeconfigPath: kubeconfig,
		Log:            slog.New(slog.DiscardHandler),
	}
}

// convergeLayer runs the layer's converge against the fake apiserver,
// with a probe budget short enough for a failing test but long enough
// for the probe's polls to elapse.
func convergeLayer(t *testing.T, api *fakeAPIServer, s settings, budget time.Duration) error {
	t.Helper()
	kubeconfig := writeKubeconfig(t, api.server.URL)
	client, err := kube.NewClient(kubeconfig)
	if err != nil {
		t.Fatalf("building client: %v", err)
	}
	return (Layer{}).converge(context.Background(), testEnv(kubeconfig), client, s, imageRef(s), budget)
}

func verifyLayer(t *testing.T, api *fakeAPIServer, budget time.Duration) error {
	t.Helper()
	kubeconfig := writeKubeconfig(t, api.server.URL)
	env := testEnv(kubeconfig)
	return (Layer{}).verify(context.Background(), env, budget)
}

func defaultTestSettings() settings {
	return settings{WatchedNamespaces: []string{defaultWatchedNamespace}, BuilderImage: DefaultBuilderImage}
}

func TestConvergeAppliesAndProbes(t *testing.T) {
	api := newFakeAPIServer(t)
	// The cluster identity the verify path binds to.
	api.store["/api/v1/namespaces/kube-system"] = mustUnstructured(&corev1.Namespace{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: "cluster-instance-uid"},
	})

	if err := convergeLayer(t, api, defaultTestSettings(), 10*time.Second); err != nil {
		t.Fatalf("converge: %v", err)
	}

	// The layer's own objects are applied: the namespaces, the RBAC,
	// and the Deployment carrying the locally built image.
	for _, ns := range []string{controllerNamespace, domainReadNamespace, defaultWatchedNamespace} {
		if api.stored("/api/v1/namespaces/"+ns) == nil {
			t.Errorf("the %s namespace was not applied", ns)
		}
	}
	deploy := api.stored("/apis/apps/v1/namespaces/" + controllerNamespace + "/deployments/" + controllerName)
	if deploy == nil {
		t.Fatal("the controller Deployment was not applied")
	}
	containers, _, _ := unstructured.NestedSlice(deploy.Object, "spec", "template", "spec", "containers")
	if len(containers) != 1 {
		t.Fatalf("the Deployment carries %d containers", len(containers))
	}
	container := containers[0].(map[string]any)
	if container["image"] != imageRef(defaultTestSettings()) {
		t.Errorf("deployment image = %v, want the locally built %q", container["image"], imageRef(defaultTestSettings()))
	}
	if container["imagePullPolicy"] != "Never" {
		t.Errorf("imagePullPolicy = %v, want Never", container["imagePullPolicy"])
	}
	if api.stored("/apis/rbac.authorization.k8s.io/v1/namespaces/"+defaultWatchedNamespace+"/roles/"+controllerName) == nil {
		t.Error("the watched namespace's Role was not applied")
	}
	if api.stored("/apis/rbac.authorization.k8s.io/v1/namespaces/"+domainReadNamespace+"/roles/"+controllerName) == nil {
		t.Error("the domain-read Role was not applied")
	}

	// The probe ran and cleaned up: no pod, Service, or Route carrying
	// the probe label remains, and the owned Service went with the
	// Route.
	if n := api.countKind("Pod"); n != 0 {
		t.Errorf("%d pods remain after the probe's cleanup", n)
	}
	if n := api.countKind("Route"); n != 0 {
		t.Errorf("%d Routes remain after the probe's cleanup", n)
	}
	// The probe's own Service and the owned NodePort Service are both
	// gone: nothing the probe touched remains.
	if n := api.countKind("Service"); n != 0 {
		t.Errorf("%d Services remain after the probe's cleanup", n)
	}
}

// The probe is the live proof: when nothing serves Routes, converge
// fails naming the probe, not something else.
func TestConvergeFailsWhenNothingServesRoutes(t *testing.T) {
	api := newFakeAPIServer(t)
	api.serveRoutes = false
	err := convergeLayer(t, api, defaultTestSettings(), 3*time.Second)
	if err == nil {
		t.Fatal("converge passed although nothing served the probe Route")
	}
	if !strings.Contains(err.Error(), "probing namespace") || !strings.Contains(err.Error(), "probe Route") {
		t.Errorf("error = %v, want the unserved probe named", err)
	}
	// The failed probe still cleaned up after itself.
	if n := api.countKind("Pod"); n != 0 {
		t.Errorf("%d pods remain after the failed probe's cleanup", n)
	}
	if n := api.countKind("Route"); n != 0 {
		t.Errorf("%d Routes remain after the failed probe's cleanup", n)
	}
}

// A wrong body through the NodePort fails the probe: reachability
// alone is not the proof — the workload's answer must come back.
func TestConvergeFailsOnAWrongBody(t *testing.T) {
	api := newFakeAPIServer(t)
	api.wrongFetchBody = true
	err := convergeLayer(t, api, defaultTestSettings(), 10*time.Second)
	if err == nil {
		t.Fatal("converge passed although the fetched body was not the served response")
	}
	if !strings.Contains(err.Error(), "the exposure path carried something other") {
		t.Errorf("error = %v, want the wrong-body failure named", err)
	}
}

// A Failed fetch pod is terminal — the probe's pods never restart —
// so the probe fails in seconds naming the fetch's exit, not at the
// end of a budget spent polling a verdict that can no longer change.
func TestConvergeFailsFastOnAFailedFetch(t *testing.T) {
	api := newFakeAPIServer(t)
	api.failFetchPods = true
	started := time.Now()
	err := convergeLayer(t, api, defaultTestSettings(), 20*time.Second)
	if err == nil {
		t.Fatal("converge passed although the fetch pod failed")
	}
	if !strings.Contains(err.Error(), "the fetch exited nonzero (fetch: exit 1)") {
		t.Errorf("error = %v, want the fetch's nonzero exit named", err)
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Errorf("the failed fetch surfaced after %s, want seconds — a Failed pod is terminal and the wait stops on it", elapsed)
	}
	// The failed probe still cleaned up after itself.
	if n := api.countKind("Pod"); n != 0 {
		t.Errorf("%d pods remain after the failed probe's cleanup", n)
	}
	if n := api.countKind("Route"); n != 0 {
		t.Errorf("%d Routes remain after the failed probe's cleanup", n)
	}
}

// A foreign field manager's rule on the stored Role survives the
// layer's apply; converge must fail on the drift, naming the recovery.
func TestConvergeFailsOnRBACDrift(t *testing.T) {
	api := newFakeAPIServer(t)
	api.serveRoutes = false // the drift check runs before the probe
	api.foreignRBACRule = []any{map[string]any{
		"apiGroups": []any{""}, "resources": []any{"secrets"}, "verbs": []any{"get"},
	}}
	err := convergeLayer(t, api, defaultTestSettings(), 3*time.Second)
	if err == nil {
		t.Fatal("converge passed although the stored Role carried a foreign rule")
	}
	for _, want := range []string{"not the shape the layer applies", "secrets", "kubectl"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want it to name %q", err, want)
		}
	}
}

func TestVerify(t *testing.T) {
	api := newFakeAPIServer(t)
	api.store["/api/v1/namespaces/kube-system"] = mustUnstructured(&corev1.Namespace{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: "cluster-instance-uid"},
	})
	s := defaultTestSettings()
	if err := convergeLayer(t, api, s, 10*time.Second); err != nil {
		t.Fatalf("converge: %v", err)
	}
	if err := verifyLayer(t, api, 10*time.Second); err != nil {
		t.Fatalf("verify after converge: %v", err)
	}
	// Verify left nothing behind either.
	if n := api.countKind("Pod"); n != 0 {
		t.Errorf("%d pods remain after verify's probe", n)
	}
}

func TestVerifyFailsWithoutTheLayer(t *testing.T) {
	api := newFakeAPIServer(t)
	api.store["/api/v1/namespaces/kube-system"] = mustUnstructured(&corev1.Namespace{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: "cluster-instance-uid"},
	})
	err := verifyLayer(t, api, 3*time.Second)
	if err == nil {
		t.Fatal("verify passed on a cluster the layer was never applied to")
	}
	if !strings.Contains(err.Error(), "was the route-shim layer applied?") {
		t.Errorf("error = %v, want the missing layer named", err)
	}
}

// Verify refuses to probe a cluster that was replaced under the same
// name: the probe mutates, and a replaced kubeconfig would aim it at
// an unverified cluster.
func TestVerifyRefusesToProbeAReplacedCluster(t *testing.T) {
	api := newFakeAPIServer(t)
	api.store["/api/v1/namespaces/kube-system"] = mustUnstructured(&corev1.Namespace{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: "a-different-instance"},
	})
	s := defaultTestSettings()
	if err := convergeLayer(t, api, s, 10*time.Second); err != nil {
		t.Fatalf("converge: %v", err)
	}
	kubeconfig := writeKubeconfig(t, api.server.URL)
	env := testEnv(kubeconfig)
	env.ClusterInstanceID = "the-recorded-instance"
	err := (Layer{}).verify(context.Background(), env, 3*time.Second)
	if err == nil {
		t.Fatal("verify probed a replaced cluster")
	}
	if !strings.Contains(err.Error(), "replaced") {
		t.Errorf("error = %v, want the replacement named", err)
	}
}

func TestApplyRefusesWithoutImageServices(t *testing.T) {
	api := newFakeAPIServer(t)
	kubeconfig := writeKubeconfig(t, api.server.URL)
	err := (Layer{}).Apply(context.Background(), testEnv(kubeconfig))
	if err == nil || !strings.Contains(err.Error(), "no image-building service") {
		t.Fatalf("Apply without image services = %v, want the refusal", err)
	}
	env := testEnv(kubeconfig)
	env.BuildImage = func(context.Context, string, string) error { return nil }
	err = (Layer{}).Apply(context.Background(), env)
	if err == nil || !strings.Contains(err.Error(), "no image-loading service") {
		t.Fatalf("Apply without an image loader = %v, want the refusal", err)
	}
}
