package routeshim

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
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
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/stackrox/kind-ocp/internal/kube"
	"github.com/stackrox/kind-ocp/layers"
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
	// holdDeletes, when non-nil, parks every DELETE request on this
	// channel until it closes — the hook that lets the cancellation
	// regression cancel a sweep mid-delete, deterministically.
	holdDeletes chan struct{}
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
		// The apiserver stamps every create; the probe's leftover
		// sweep reads this age to tell a stale run's objects from a
		// concurrent run's fresh ones.
		obj.SetCreationTimestamp(metav1.Now())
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
		if a.holdDeletes != nil {
			<-a.holdDeletes
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		stored, ok := a.store[key]
		if !ok {
			a.notFound(w, key)
			return
		}
		// The apiserver's UID precondition: a delete naming a UID the
		// stored object does not carry is rejected, never applied —
		// the mechanism that keeps a replaced object safe.
		var opts metav1.DeleteOptions
		if err := json.NewDecoder(r.Body).Decode(&opts); err != nil && err != io.EOF {
			http.Error(w, fmt.Sprintf("decoding delete options: %v", err), http.StatusBadRequest)
			return
		}
		if opts.Preconditions != nil && opts.Preconditions.UID != nil && *opts.Preconditions.UID != stored.GetUID() {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = fmt.Fprintf(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","code":409,"message":"the UID precondition does not match the stored object"}`)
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
// selector when one is given. A bare key in a selector string means
// existence, the way the real apiserver reads it.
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
	exact := map[string]string{}
	exists := map[string]bool{}
	if raw := r.URL.Query().Get("labelSelector"); raw != "" {
		for _, pair := range strings.Split(raw, ",") {
			if kv := strings.SplitN(pair, "=", 2); len(kv) == 2 {
				exact[kv[0]] = kv[1]
			} else {
				exists[kv[0]] = true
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
		if len(exact)+len(exists) > 0 {
			labels := obj.GetLabels()
			matched := true
			for k, v := range exact {
				if labels[k] != v {
					matched = false
					break
				}
			}
			if matched {
				for k := range exists {
					if _, ok := labels[k]; !ok {
						matched = false
						break
					}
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

// deleteRequests returns every DELETE recorded so far.
func (a *fakeAPIServer) deleteRequests() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var dels []string
	for _, c := range a.calls {
		if strings.HasPrefix(c, "DELETE ") {
			dels = append(dels, c)
		}
	}
	return dels
}

// callCount returns the number of requests recorded so far.
func (a *fakeAPIServer) callCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.calls)
}

// callsSince returns the requests recorded after a marker count.
func (a *fakeAPIServer) callsSince(marker int) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.calls[marker:]...)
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
	return (Layer{}).converge(context.Background(), testEnv(kubeconfig), client, s, imageRef(), budget)
}

func verifyLayer(t *testing.T, api *fakeAPIServer, budget time.Duration) error {
	t.Helper()
	kubeconfig := writeKubeconfig(t, api.server.URL)
	env := testEnv(kubeconfig)
	return (Layer{}).verify(context.Background(), env, budget)
}

func defaultTestSettings() settings {
	return settings{WatchedNamespaces: []string{defaultWatchedNamespace}}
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
	if container["image"] != imageRef() {
		t.Errorf("deployment image = %v, want the locally built %q", container["image"], imageRef())
	}
	if container["imagePullPolicy"] != "Never" {
		t.Errorf("imagePullPolicy = %v, want Never", container["imagePullPolicy"])
	}
	if api.stored("/apis/rbac.authorization.k8s.io/v1/namespaces/"+defaultWatchedNamespace+"/roles/"+controllerName) == nil {
		t.Error("the watched namespace's Role was not applied")
	}
	if api.stored("/apis/rbac.authorization.k8s.io/v1/namespaces/"+domainReadNamespace+"/roles/"+domainRoleName) == nil {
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
	// The recovery command must not select one pair's name: the drift
	// lines name either pair, and a command for the wrong one deletes
	// the wrong objects.
	if strings.Contains(err.Error(), "delete role,rolebinding "+controllerName) {
		t.Errorf("error = %v, the recovery command hardcodes the watched pair's name instead of the drifted object the lines name", err)
	}
}

// A watched namespace that is the domain-read namespace itself is a
// valid setting, end to end: the routes Role and the domain Role
// coexist there under distinct names, the drift check passes over
// both, and the probe runs in that namespace like any other.
func TestConvergeWithTheDomainNamespaceWatched(t *testing.T) {
	api := newFakeAPIServer(t)
	s := settings{WatchedNamespaces: []string{domainReadNamespace}}
	if err := convergeLayer(t, api, s, 10*time.Second); err != nil {
		t.Fatalf("converge with the domain-read namespace watched: %v", err)
	}
	for _, name := range []string{controllerName, domainRoleName} {
		if api.stored("/apis/rbac.authorization.k8s.io/v1/namespaces/"+domainReadNamespace+"/roles/"+name) == nil {
			t.Errorf("the %s Role was not applied in %s", name, domainReadNamespace)
		}
	}
	// The probe ran in the watched namespace and cleaned up after
	// itself there.
	if n := api.countKind("Route"); n != 0 {
		t.Errorf("%d Routes remain after the probe in %s", n, domainReadNamespace)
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

// The probe's image is bound to the local build inputs, not to the
// prefix the reference happens to carry: a Deployment drifted to
// another image under the same localhost/kind-ocp/route-shim:sha256-
// prefix is a failure, and the probe launches no pod for it — pull
// policy Never means whatever the node already carries under a drifted
// reference would run.
func TestVerifyRefusesToProbeADriftedControllerImage(t *testing.T) {
	api := newFakeAPIServer(t)
	api.store["/api/v1/namespaces/kube-system"] = mustUnstructured(&corev1.Namespace{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: "cluster-instance-uid"},
	})
	s := defaultTestSettings()
	if err := convergeLayer(t, api, s, 10*time.Second); err != nil {
		t.Fatalf("converge: %v", err)
	}

	// A substitute sharing the local reference's prefix — exactly the
	// shape the old prefix-only check accepted.
	drifted := "localhost/kind-ocp/route-shim:sha256-0000000000000000"
	if drifted == imageRef() {
		t.Fatal("setup: the substitute collides with the real reference")
	}
	deploy := api.stored("/apis/apps/v1/namespaces/" + controllerNamespace + "/deployments/" + controllerName)
	if deploy == nil {
		t.Fatal("setup: the controller Deployment was not applied")
	}
	containers, _, _ := unstructured.NestedSlice(deploy.Object, "spec", "template", "spec", "containers")
	if len(containers) != 1 {
		t.Fatalf("setup: the Deployment carries %d containers", len(containers))
	}
	containers[0].(map[string]any)["image"] = drifted
	_ = unstructured.SetNestedSlice(deploy.Object, containers, "spec", "template", "spec", "containers")

	marker := api.callCount()
	err := verifyLayer(t, api, 10*time.Second)
	if err == nil {
		t.Fatal("verify passed although the controller image drifted from the local build inputs")
	}
	for _, want := range []string{"the controller image is", drifted, imageRef()} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want it to name %q", err, want)
		}
	}
	// The probe never ran: no create of any kind left the verify path,
	// and no pod exists to have been launched on the drifted image.
	for _, call := range api.callsSince(marker) {
		if strings.HasPrefix(call, "POST") {
			t.Errorf("verify created an object although the probe should not have run: %q", call)
		}
	}
	if n := api.countKind("Pod"); n != 0 {
		t.Errorf("%d pods exist after the refused verify; the probe must not launch on a drifted image", n)
	}
}

// A preceding sidecar carrying the expected image does not satisfy the
// image check: verify reads the container named controller, so a
// drifted controller behind a matching sidecar — exactly the container
// the old first-container check read — is a failure that launches no
// probe pod.
func TestVerifyRefusesToProbeADriftedControllerBehindAMatchingSidecar(t *testing.T) {
	api := newFakeAPIServer(t)
	api.store["/api/v1/namespaces/kube-system"] = mustUnstructured(&corev1.Namespace{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: "cluster-instance-uid"},
	})
	s := defaultTestSettings()
	if err := convergeLayer(t, api, s, 10*time.Second); err != nil {
		t.Fatalf("converge: %v", err)
	}

	drifted := "localhost/kind-ocp/route-shim:sha256-0000000000000000"
	if drifted == imageRef() {
		t.Fatal("setup: the substitute collides with the real reference")
	}
	deploy := api.stored("/apis/apps/v1/namespaces/" + controllerNamespace + "/deployments/" + controllerName)
	if deploy == nil {
		t.Fatal("setup: the controller Deployment was not applied")
	}
	_ = unstructured.SetNestedSlice(deploy.Object, []any{
		map[string]any{"name": "sidecar", "image": imageRef(), "imagePullPolicy": "Never"},
		map[string]any{"name": controllerContainerName, "image": drifted, "imagePullPolicy": "Never"},
	}, "spec", "template", "spec", "containers")

	marker := api.callCount()
	err := verifyLayer(t, api, 10*time.Second)
	if err == nil {
		t.Fatal("verify passed although the controller container's image drifted behind a matching sidecar")
	}
	for _, want := range []string{"the controller image is", drifted, imageRef()} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want it to name %q", err, want)
		}
	}
	for _, call := range api.callsSince(marker) {
		if strings.HasPrefix(call, "POST") {
			t.Errorf("verify created an object although the probe should not have run: %q", call)
		}
	}
	if n := api.countKind("Pod"); n != 0 {
		t.Errorf("%d pods exist after the refused verify; the probe must not launch beside a drifted controller", n)
	}
}

// A Deployment whose pod spec carries no container under the layer's
// name is a failure naming the missing container: verify never falls
// back to whichever container happens to be first.
func TestVerifyFailsWhenTheControllerContainerIsMissing(t *testing.T) {
	api := newFakeAPIServer(t)
	api.store["/api/v1/namespaces/kube-system"] = mustUnstructured(&corev1.Namespace{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: "cluster-instance-uid"},
	})
	s := defaultTestSettings()
	if err := convergeLayer(t, api, s, 10*time.Second); err != nil {
		t.Fatalf("converge: %v", err)
	}

	deploy := api.stored("/apis/apps/v1/namespaces/" + controllerNamespace + "/deployments/" + controllerName)
	if deploy == nil {
		t.Fatal("setup: the controller Deployment was not applied")
	}
	containers, _, _ := unstructured.NestedSlice(deploy.Object, "spec", "template", "spec", "containers")
	if len(containers) != 1 {
		t.Fatalf("setup: the Deployment carries %d containers", len(containers))
	}
	containers[0].(map[string]any)["name"] = "not-the-controller"
	_ = unstructured.SetNestedSlice(deploy.Object, containers, "spec", "template", "spec", "containers")

	marker := api.callCount()
	err := verifyLayer(t, api, 10*time.Second)
	if err == nil {
		t.Fatal("verify passed although the Deployment carries no container named controller")
	}
	if !strings.Contains(err.Error(), "declares no container named") || !strings.Contains(err.Error(), controllerContainerName) {
		t.Errorf("error = %v, want the missing container named", err)
	}
	for _, call := range api.callsSince(marker) {
		if strings.HasPrefix(call, "POST") {
			t.Errorf("verify created an object although the probe should not have run: %q", call)
		}
	}
	if n := api.countKind("Pod"); n != 0 {
		t.Errorf("%d pods exist after the refused verify; the probe must not launch without a controller to probe for", n)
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

// plantProbeRun stores another run's objects — the serving pod, the
// fetch client pod, the Service, and the Route, all carrying the probe
// label under the given token — the shape one probe run leaves in its
// namespace while it executes. The token must be one probeToken could
// mint (validProbeToken), or the sweep's name gate alone spares the
// planted run and the test pins nothing about age.
func plantProbeRun(t *testing.T, api *fakeAPIServer, token string, created time.Time) {
	t.Helper()
	name := probeName(token)
	clientName := probeClientName(token)
	labels := map[string]string{probeLabelKey: token}
	meta := func(objName string, uid types.UID) metav1.ObjectMeta {
		return metav1.ObjectMeta{
			Name: objName, Namespace: defaultWatchedNamespace, UID: uid,
			Labels: labels, CreationTimestamp: metav1.NewTime(created),
		}
	}
	pod := func(objName string, uid types.UID) *corev1.Pod {
		return &corev1.Pod{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
			ObjectMeta: meta(objName, uid),
		}
	}
	api.store["/api/v1/namespaces/"+defaultWatchedNamespace+"/pods/"+name] = mustUnstructured(pod(name, types.UID("planted-pod-"+token)))
	api.store["/api/v1/namespaces/"+defaultWatchedNamespace+"/pods/"+clientName] = mustUnstructured(pod(clientName, types.UID("planted-client-"+token)))
	api.store["/api/v1/namespaces/"+defaultWatchedNamespace+"/services/"+name] = mustUnstructured(&corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: meta(name, types.UID("planted-service-"+token)),
	})
	api.store["/apis/route.openshift.io/v1/namespaces/"+defaultWatchedNamespace+"/routes/"+name] = mustUnstructured(&unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "route.openshift.io/v1",
		"kind":       "Route",
		"metadata": map[string]any{
			"name": name, "namespace": defaultWatchedNamespace,
			"uid": "planted-route-" + token, "labels": map[string]any{probeLabelKey: token},
			"creationTimestamp": created.UTC().Format(time.RFC3339),
		},
	}})
}

// probeRunObjects reports which of a planted run's objects remain.
func probeRunObjects(t *testing.T, api *fakeAPIServer, token string) (pod, client, service, route bool) {
	t.Helper()
	name := probeName(token)
	clientName := probeClientName(token)
	pod = api.stored("/api/v1/namespaces/"+defaultWatchedNamespace+"/pods/"+name) != nil
	client = api.stored("/api/v1/namespaces/"+defaultWatchedNamespace+"/pods/"+clientName) != nil
	service = api.stored("/api/v1/namespaces/"+defaultWatchedNamespace+"/services/"+name) != nil
	route = api.stored("/apis/route.openshift.io/v1/namespaces/"+defaultWatchedNamespace+"/routes/"+name) != nil
	return
}

// The sweep must not touch a concurrent run's fresh objects: two
// probes overlap on one cluster whenever Verify starts while Apply's
// probe still runs (observed live: B's sweep deleted A's Route
// mid-run and A timed out on a NotFound). Objects younger than one
// run's whole possible lifetime are not stale, whatever label they
// carry.
func TestConvergeLeavesAConcurrentProbesObjectsAlone(t *testing.T) {
	api := newFakeAPIServer(t)
	// Another run's objects, half a minute old — past the refused
	// first connections, well inside a live run's lifetime.
	plantProbeRun(t, api, "c0ffee42", time.Now().Add(-30*time.Second))

	if err := convergeLayer(t, api, defaultTestSettings(), 10*time.Second); err != nil {
		t.Fatalf("converge: %v", err)
	}
	pod, client, service, route := probeRunObjects(t, api, "c0ffee42")
	if !pod || !client || !service || !route {
		t.Errorf("the concurrent run's objects were swept: pod=%v client=%v service=%v route=%v, want all left alone", pod, client, service, route)
	}
}

// A crashed run's leftovers are stale once no live run can still own
// them, and the next probe removes them: an interrupted run can
// neither wedge the next one nor leak an exposure.
func TestConvergeSweepsStaleProbeLeftovers(t *testing.T) {
	api := newFakeAPIServer(t)
	// A token from the generator itself, not a hand-picked shape: the
	// convergence proof must hold for what runs really mint, so a
	// future change to the generator's width or charset fails here
	// instead of silently sparing every real leftover.
	token := probeToken()
	plantProbeRun(t, api, token, time.Now().Add(-(probeTimeout + gcTimeout + time.Hour)))

	if err := convergeLayer(t, api, defaultTestSettings(), 10*time.Second); err != nil {
		t.Fatalf("converge: %v", err)
	}
	pod, client, service, route := probeRunObjects(t, api, token)
	if pod || client || service || route {
		t.Errorf("the crashed run's leftovers survived the sweep: pod=%v client=%v service=%v route=%v, want all removed", pod, client, service, route)
	}
}

// The label is not ownership: any workload may carry it, and the
// sweep's reach is the reserved names a well-formed label token
// derives for each kind. Aged, labeled objects anywhere else — an
// arbitrary name, a probe-shaped name under a value no run can mint, a
// probe-shaped name under a different run's token, or another kind's
// reserved name — survive alongside the genuine leftovers the sweep
// removes.
func TestTheSweepSparesLabeledNonProbeObjects(t *testing.T) {
	api := newFakeAPIServer(t)
	aged := time.Now().Add(-(probeTimeout + gcTimeout + time.Hour))
	// The genuine leftovers: a crashed run's full shape.
	const genuine = "deadbeef"
	plantProbeRun(t, api, genuine, aged)

	// The impostors, aged the same and all carrying the probe label.
	meta := func(name, token string) metav1.ObjectMeta {
		return metav1.ObjectMeta{
			Name: name, Namespace: defaultWatchedNamespace, UID: types.UID("impostor-" + name),
			Labels:            map[string]string{probeLabelKey: token},
			CreationTimestamp: metav1.NewTime(aged),
		}
	}
	ns := defaultWatchedNamespace
	impostors := []struct {
		path string
		obj  runtime.Object
		why  string
	}{
		// An arbitrary name under a perfectly valid token.
		{"/api/v1/namespaces/" + ns + "/pods/unrelated-webhook",
			&corev1.Pod{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"}, ObjectMeta: meta("unrelated-webhook", genuine)},
			"an arbitrary name carrying the label"},
		// A probe-shaped name whose label value is not a token any
		// run can mint: eight characters, but not hex.
		{"/api/v1/namespaces/" + ns + "/pods/" + probeName("userpods"),
			&corev1.Pod{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"}, ObjectMeta: meta(probeName("userpods"), "userpods")},
			"a probe-shaped name under a non-token label value"},
		// A probe-shaped name under a different valid token: the
		// name is not the one the label's own token derives.
		{"/api/v1/namespaces/" + ns + "/pods/" + probeName("12345678"),
			&corev1.Pod{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"}, ObjectMeta: meta(probeName("12345678"), genuine)},
			"a probe-shaped name under another run's token"},
		// The client pod's reserved name on the wrong kind: no
		// Service ever takes it.
		{"/api/v1/namespaces/" + ns + "/services/" + probeClientName(genuine),
			&corev1.Service{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Service"}, ObjectMeta: meta(probeClientName(genuine), genuine)},
			"the client pod's reserved name on a Service"},
		// Arbitrary names on the remaining kinds.
		{"/api/v1/namespaces/" + ns + "/services/unrelated-service",
			&corev1.Service{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Service"}, ObjectMeta: meta("unrelated-service", genuine)},
			"an arbitrary Service name carrying the label"},
		{"/apis/route.openshift.io/v1/namespaces/" + ns + "/routes/unrelated-route",
			&unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "route.openshift.io/v1",
				"kind":       "Route",
				"metadata": map[string]any{
					"name": "unrelated-route", "namespace": ns, "uid": "impostor-route",
					"labels":            map[string]any{probeLabelKey: genuine},
					"creationTimestamp": aged.UTC().Format(time.RFC3339),
				},
			}},
			"an arbitrary Route name carrying the label"},
	}
	for _, imp := range impostors {
		api.store[imp.path] = mustUnstructured(imp.obj)
	}

	kubeconfig := writeKubeconfig(t, api.server.URL)
	client, err := kube.NewClient(kubeconfig)
	if err != nil {
		t.Fatalf("building client: %v", err)
	}
	if err := cleanProbeLeftovers(context.Background(), client, ns, 10*time.Second); err != nil {
		t.Fatalf("the sweep over labeled non-probe objects: %v", err)
	}

	// The genuine leftovers are gone, all four of them.
	if pod, clientPod, service, route := probeRunObjects(t, api, genuine); pod || clientPod || service || route {
		t.Errorf("the crashed run's leftovers survived the sweep: pod=%v client=%v service=%v route=%v, want all removed", pod, clientPod, service, route)
	}
	// Every impostor survives, and the sweep issued no delete against
	// any of them — exactly the four genuine objects.
	for _, imp := range impostors {
		if api.stored(imp.path) == nil {
			t.Errorf("the sweep took a labeled non-probe object: %s (%s)", imp.path, imp.why)
		}
	}
	if dels := api.deleteRequests(); len(dels) != 4 {
		t.Errorf("the sweep issued %d deletes (%v), want exactly the four genuine leftovers' names", len(dels), dels)
	}
}

// validProbeToken's shape rule is the sweep's coupling to the token
// generator: if probeToken's width or charset ever changes, the rule
// silently spares every real leftover a crashed run leaves. Minting a
// batch and requiring the rule to accept each one derives the
// invariant instead of trusting the comment above validProbeToken.
func TestValidProbeTokenAcceptsEveryMintedToken(t *testing.T) {
	for i := 0; i < 1000; i++ {
		token := probeToken()
		if !validProbeToken(token) {
			t.Fatalf("validProbeToken rejected the minted token %q (iteration %d): the sweep's shape rule and the generator have drifted apart — a real leftover would never be swept", token, i)
		}
	}
}

// The cleanup's only authority is the UID each create returned. Under
// no create-returned UID — the collision case: the names are held by
// objects carrying this run's own token — nothing is deleted and no
// delete is even attempted; under the create-returned UIDs the objects
// go; and a create-returned UID that no longer matches the stored
// object (the name was reused after the create) is rejected by the
// apiserver's precondition, never applied.
func TestCleanupDeletesOnlyUnderItsCreatesUIDs(t *testing.T) {
	api := newFakeAPIServer(t)
	kubeconfig := writeKubeconfig(t, api.server.URL)
	client, err := kube.NewClient(kubeconfig)
	if err != nil {
		t.Fatalf("building client: %v", err)
	}
	name := "route-shim-self-test-ownproof"
	clientName := "route-shim-self-test-client-ownproof"
	token := "ownproof"
	paths := []string{
		"/api/v1/namespaces/" + defaultWatchedNamespace + "/pods/" + name,
		"/api/v1/namespaces/" + defaultWatchedNamespace + "/pods/" + clientName,
		"/api/v1/namespaces/" + defaultWatchedNamespace + "/services/" + name,
		"/apis/route.openshift.io/v1/namespaces/" + defaultWatchedNamespace + "/routes/" + name,
	}

	// plant fills every one of the probe's names with objects carrying
	// the given labels.
	plant := func(labels map[string]string) {
		meta := func(objName string, uid types.UID) metav1.ObjectMeta {
			return metav1.ObjectMeta{Name: objName, Namespace: defaultWatchedNamespace, UID: uid, Labels: labels}
		}
		api.store[paths[0]] = mustUnstructured(&corev1.Pod{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"}, ObjectMeta: meta(name, "pod-uid"),
		})
		api.store[paths[1]] = mustUnstructured(&corev1.Pod{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"}, ObjectMeta: meta(clientName, "client-uid"),
		})
		api.store[paths[2]] = mustUnstructured(&corev1.Service{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Service"}, ObjectMeta: meta(name, "service-uid"),
		})
		routeLabels := make(map[string]any, len(labels))
		for k, v := range labels {
			routeLabels[k] = v
		}
		api.store[paths[3]] = mustUnstructured(&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "route.openshift.io/v1",
			"kind":       "Route",
			"metadata": map[string]any{
				"name": name, "namespace": defaultWatchedNamespace, "uid": "route-uid", "labels": routeLabels,
			},
		}})
	}

	// The names carry this run's own token, but no create of this run
	// returned a UID: nothing is deleted, nothing even attempted.
	plant(map[string]string{probeLabelKey: token})
	if err := cleanupProbe(context.Background(), client, defaultWatchedNamespace, name, clientName, probeUIDs{}); err != nil {
		t.Fatalf("cleanup holding no create-returned UIDs: %v", err)
	}
	for _, path := range paths {
		if api.stored(path) == nil {
			t.Errorf("the object at %s was deleted by a cleanup holding no create-returned UID for it", path)
		}
	}
	if dels := api.deleteRequests(); len(dels) != 0 {
		t.Errorf("a cleanup holding no create-returned UIDs issued deletes: %v", dels)
	}

	// Under the create-returned UIDs, the same objects go.
	plant(map[string]string{probeLabelKey: token})
	if err := cleanupProbe(context.Background(), client, defaultWatchedNamespace, name, clientName, probeUIDs{
		serving: "pod-uid", client: "client-uid", service: "service-uid", route: "route-uid",
	}); err != nil {
		t.Fatalf("cleanup under the create-returned UIDs: %v", err)
	}
	for _, path := range paths {
		if api.stored(path) != nil {
			t.Errorf("the object at %s carried this run's create-returned UID and should have been removed", path)
		}
	}

	// A create-returned UID the stored object no longer carries: the
	// apiserver rejects the delete, and the object — whatever replaced
	// this run's — survives it.
	plant(map[string]string{probeLabelKey: token})
	err = cleanupProbe(context.Background(), client, defaultWatchedNamespace, name, clientName, probeUIDs{serving: "the-create-returned-uid"})
	if err == nil || !strings.Contains(err.Error(), "cleaning up the probe object") || !strings.Contains(err.Error(), "precondition") {
		t.Fatalf("cleanup against a replaced object = %v, want the preconditioned delete to fail naming it", err)
	}
	if api.stored(paths[0]) == nil {
		t.Error("the object that replaced this run's was deleted despite the UID precondition")
	}
}

// The failed-create path end to end: a foreign object holds the name
// the probe's serving pod takes, the create fails the way an
// AlreadyExists fails, and the failed run's cleanup leaves the foreign
// object alone.
func TestProbeLeavesAForeignObjectUnderItsNamesAlone(t *testing.T) {
	api := newFakeAPIServer(t)
	old := newProbeToken
	newProbeToken = func() string { return "f1f0ed01" }
	t.Cleanup(func() { newProbeToken = old })

	foreignName := probeName("f1f0ed01")
	api.store["/api/v1/namespaces/"+defaultWatchedNamespace+"/pods/"+foreignName] = mustUnstructured(&corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: foreignName, Namespace: defaultWatchedNamespace, UID: "foreign-pod-uid", Labels: map[string]string{"app": "foreign"}},
	})
	kubeconfig := writeKubeconfig(t, api.server.URL)
	client, err := kube.NewClient(kubeconfig)
	if err != nil {
		t.Fatalf("building client: %v", err)
	}

	err = runSelfTestProbe(context.Background(), client, "localhost/kind-ocp/route-shim:sha256-test", defaultWatchedNamespace, 10*time.Second)
	if err == nil || !strings.Contains(err.Error(), "creating the probe's serving pod") {
		t.Fatalf("probe error = %v, want the conflicting serving-pod create named", err)
	}
	if api.stored("/api/v1/namespaces/"+defaultWatchedNamespace+"/pods/"+foreignName) == nil {
		t.Error("the foreign object under the probe's name was deleted by a failed probe run")
	}
	if dels := api.deleteRequests(); len(dels) != 0 {
		t.Errorf("the failed probe issued deletes: %v", dels)
	}
}

// The reviewer's collision, not a foreign label: two runs mint the
// same token, so the second run's names and labels are the first
// run's exactly. The second run's serving-pod create fails the way an
// AlreadyExists fails, and its cleanup must leave every object alone —
// including the names it never attempted to create — because the
// token cannot tell the two runs apart. The first run's objects carry
// fresh timestamps, so the age-gated sweep leaves them too.
func TestProbeLeavesAnotherRunAtTheSameTokenAlone(t *testing.T) {
	api := newFakeAPIServer(t)
	old := newProbeToken
	newProbeToken = func() string { return "1a2b3c4d" }
	t.Cleanup(func() { newProbeToken = old })

	plantProbeRun(t, api, "1a2b3c4d", time.Now())
	kubeconfig := writeKubeconfig(t, api.server.URL)
	client, err := kube.NewClient(kubeconfig)
	if err != nil {
		t.Fatalf("building client: %v", err)
	}

	err = runSelfTestProbe(context.Background(), client, "localhost/kind-ocp/route-shim:sha256-test", defaultWatchedNamespace, 10*time.Second)
	if err == nil || !strings.Contains(err.Error(), "creating the probe's serving pod") {
		t.Fatalf("probe error = %v, want the conflicting serving-pod create named", err)
	}
	pod, clientPod, service, route := probeRunObjects(t, api, "1a2b3c4d")
	if !pod || !clientPod || !service || !route {
		t.Errorf("the same-token run's objects were deleted by a probe that never created them: pod=%v client=%v service=%v route=%v, want all left alone", pod, clientPod, service, route)
	}
	if dels := api.deleteRequests(); len(dels) != 0 {
		t.Errorf("the failed probe issued deletes: %v", dels)
	}
}

// The sweep runs under the probe's own deadline and stops with its
// cancellation: a delete in flight when the probe is cancelled is
// aborted, the sweep returns naming the cancellation, and the objects
// it had not reached survive — the next run's age-gated sweep still
// removes them there.
func TestTheStaleSweepStopsWhenCancelled(t *testing.T) {
	api := newFakeAPIServer(t)
	api.holdDeletes = make(chan struct{})
	// Released unconditionally, whenever the test ends: a handler
	// parked on this channel never outlives the server's cleanup, not
	// even when an earlier wait in this test fails first.
	defer close(api.holdDeletes)
	plantProbeRun(t, api, "0badf00d", time.Now().Add(-(probeTimeout + gcTimeout + time.Hour)))
	kubeconfig := writeKubeconfig(t, api.server.URL)
	client, err := kube.NewClient(kubeconfig)
	if err != nil {
		t.Fatalf("building client: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- cleanProbeLeftovers(ctx, client, defaultWatchedNamespace, 10*time.Second) }()

	// The sweep's first delete parks in the fake apiserver; cancel the
	// probe while that delete is in flight.
	sawDelete := func() bool { return len(api.deleteRequests()) > 0 }
	deadline := time.Now().Add(5 * time.Second)
	for !sawDelete() {
		if time.Now().After(deadline) {
			t.Fatal("the sweep never issued its first delete")
		}
		time.Sleep(2 * time.Millisecond)
	}
	cancel()

	// The parked delete stays unanswered until the sweep has returned
	// or the test gives up: the only way the sweep can return is the
	// client aborting the request on the probe's cancellation, never
	// the server answering it — an already-submitted Kubernetes delete
	// is not rolled back by the client giving up. The deferred close
	// above releases the parked handler afterwards, so it completes
	// (its delete lands then); the assertions below read only objects
	// the parked delete never touches.
	var sweepErr error
	select {
	case sweepErr = <-errCh:
	case <-time.After(5 * time.Second):
		t.Fatal("the sweep did not return after its cancellation")
	}
	// The in-flight delete must be the thing that stopped: a sweep
	// that finished its delete and died on the next list also
	// names a cancellation, but only after a delete outlived the
	// probe's deadline.
	if sweepErr == nil || !strings.Contains(sweepErr.Error(), "context canceled") || !strings.Contains(sweepErr.Error(), "cleaning up the probe object") {
		t.Fatalf("sweep error = %v, want the in-flight delete aborted and named", sweepErr)
	}
	_, _, service, route := probeRunObjects(t, api, "0badf00d")
	if !service || !route {
		t.Errorf("the cancelled sweep kept going: service=%v route=%v, want the sweep stopped before them", service, route)
	}
}
