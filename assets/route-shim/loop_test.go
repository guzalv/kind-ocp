package main

// The loop's tests: the real reconcile path driven against a fake
// apiserver over HTTP — the same wire shape the in-cluster client
// speaks. What is proven here is the I/O half of the reconcile: the
// owned Service's lifecycle (create, converge, remove), the status
// writes through the subresource, the collision refusals, and the
// idempotence that keeps a settled cluster free of writes.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAPI stores the objects the shim touches and records every
// request, so the tests can assert not just state but the writes that
// did (or did not) happen.
type fakeAPI struct {
	mu       sync.Mutex
	objects  map[string]map[string]any // object path → object
	calls    []string                  // "METHOD path" of every request, in order
	nextPort int64
	// serviceDeletePrecondition, when set, is checked on every Service
	// delete: a body whose preconditions.uid disagrees with the stored
	// uid is refused, the way the real apiserver refuses.
	checkDeletePreconditions bool
	// onDeleteSwap, when set, runs before a Service delete is
	// processed: the seam the name-reuse race uses to replace the
	// stored object between the controller's read and its delete.
	onDeleteSwap func(path string)
	// failDomainReads makes every IngressController read answer 403 —
	// the shape a deleted domain-read Role produces live, with the
	// watched-namespace permissions still working.
	failDomainReads bool
	// conflictStatusPuts, when positive, makes that many Route status
	// PUTs answer 409 — the shape a Route edited under the
	// controller's read produces — without applying the write.
	conflictStatusPuts int
}

func newFakeAPI(t *testing.T) (*fakeAPI, *apiClient) {
	t.Helper()
	api := &fakeAPI{objects: map[string]map[string]any{}, nextPort: 31000}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		api.serve(w, r)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return api, newClient(server.URL, "test-token", nil, 5*time.Second)
}

func (a *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	path := strings.SplitN(r.URL.RequestURI(), "?", 2)[0]
	a.calls = append(a.calls, r.Method+" "+path)
	var body map[string]any
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/apis/route.openshift.io/v1/namespaces/") && strings.HasSuffix(path, "/routes"):
		a.listRoutes(w, path)
	case r.Method == http.MethodPut && strings.Contains(path, "/routes/") && strings.HasSuffix(path, "/status"):
		a.putRouteStatus(w, path, body)
	case r.Method == http.MethodGet && path == ingressControllerPath:
		if a.failDomainReads {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"kind":"Status","message":"forbidden: the domain-read Role is gone"}`))
			return
		}
		obj, ok := a.objects[path]
		if !ok {
			a.notFound(w, path)
			return
		}
		a.write(w, obj)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/api/v1/namespaces/") && strings.HasSuffix(path, "/services"):
		a.notFound(w, path) // the shim never lists Services
	case strings.HasPrefix(path, "/api/v1/namespaces/") && strings.Contains(path, "/services/"):
		a.serveService(w, r, path, body)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/services"):
		a.createService(w, path, body)
	case strings.HasPrefix(path, "/apis/operator.openshift.io/"):
		a.notFound(w, path)
	default:
		a.notFound(w, path)
	}
}

func (a *fakeAPI) listRoutes(w http.ResponseWriter, path string) {
	ns := path[strings.Index(path, "namespaces/")+len("namespaces/"):]
	ns = ns[:strings.Index(ns, "/")]
	var items []any
	for _, obj := range a.objects {
		if meta, _ := obj["metadata"].(map[string]any); meta != nil {
			if n, _ := meta["namespace"].(string); n == ns && obj["kind"] == "Route" {
				items = append(items, obj)
			}
		}
	}
	if items == nil {
		items = []any{}
	}
	a.write(w, map[string]any{"kind": "RouteList", "apiVersion": "route.openshift.io/v1", "items": items})
}

func (a *fakeAPI) putRouteStatus(w http.ResponseWriter, path string, body map[string]any) {
	base := strings.TrimSuffix(path, "/status")
	stored, ok := a.objects[base]
	if !ok {
		a.notFound(w, base)
		return
	}
	if a.conflictStatusPuts > 0 {
		a.conflictStatusPuts--
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"kind":"Status","message":"the object has been modified; please apply your changes to the latest version and try again"}`))
		return
	}
	stored["status"] = body["status"]
	stored["metadata"].(map[string]any)["resourceVersion"] = fmt.Sprintf("%d", len(a.calls))
	a.write(w, stored)
}

func (a *fakeAPI) serveService(w http.ResponseWriter, r *http.Request, path string, body map[string]any) {
	switch r.Method {
	case http.MethodGet:
		obj, ok := a.objects[path]
		if !ok {
			a.notFound(w, path)
			return
		}
		a.write(w, obj)
	case http.MethodPut:
		a.objects[path] = body
		a.write(w, body)
	case http.MethodDelete:
		if a.onDeleteSwap != nil {
			a.onDeleteSwap(path)
		}
		obj, ok := a.objects[path]
		if !ok {
			a.notFound(w, path)
			return
		}
		if a.checkDeletePreconditions {
			pre, _ := body["preconditions"].(map[string]any)
			wantUID, _ := pre["uid"].(string)
			storedUID, _ := obj["metadata"].(map[string]any)["uid"].(string)
			if wantUID == "" || wantUID != storedUID {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"kind":"Status","message":"precondition failed: uid does not match"}`))
				return
			}
			// The resourceVersion precondition, when the delete carries
			// one, is the version the caller inspected: a rewrite under
			// the read fails here rather than letting stale knowledge
			// delete.
			wantRV, _ := pre["resourceVersion"].(string)
			if wantRV != "" {
				storedRV, _ := obj["metadata"].(map[string]any)["resourceVersion"].(string)
				if wantRV != storedRV {
					w.WriteHeader(http.StatusConflict)
					_, _ = w.Write([]byte(`{"kind":"Status","message":"precondition failed: resourceVersion does not match"}`))
					return
				}
			}
		}
		delete(a.objects, path)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"kind":"Status","status":"Success"}`))
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (a *fakeAPI) createService(w http.ResponseWriter, collectionPath string, body map[string]any) {
	name, _ := body["metadata"].(map[string]any)["name"].(string)
	path := collectionPath + "/" + name
	if _, exists := a.objects[path]; exists {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"kind":"Status","message":"already exists"}`))
		return
	}
	meta, _ := body["metadata"].(map[string]any)
	meta["uid"] = fmt.Sprintf("svc-uid-%d", a.nextPort)
	meta["resourceVersion"] = "1"
	meta["creationTimestamp"] = nil
	// The apiserver's allocation: a NodePort Service's port gains a
	// nodePort, and a cluster IP.
	spec, _ := body["spec"].(map[string]any)
	if spec["type"] == "NodePort" {
		if ports, ok := spec["ports"].([]any); ok && len(ports) > 0 {
			if p, ok := ports[0].(map[string]any); ok {
				if _, has := p["nodePort"]; !has {
					p["nodePort"] = a.nextPort
				}
			}
		}
		spec["clusterIP"] = fmt.Sprintf("10.96.0.%d", a.nextPort%250+1)
	}
	a.nextPort++
	a.objects[path] = body
	w.WriteHeader(http.StatusCreated)
	a.write(w, body)
}

func (a *fakeAPI) notFound(w http.ResponseWriter, path string) {
	w.WriteHeader(http.StatusNotFound)
	_, _ = fmt.Fprintf(w, `{"kind":"Status","message":"%s not found"}`, path)
}

func (a *fakeAPI) write(w http.ResponseWriter, obj any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(obj)
}

// seedRoute stores one Route the list will return.
func (a *fakeAPI) seedRoute(r route) {
	body, _ := json.Marshal(r)
	var obj map[string]any
	_ = json.Unmarshal(body, &obj)
	obj["kind"] = "Route"
	obj["apiVersion"] = routeAPIVersion
	a.objects[fmt.Sprintf("/apis/route.openshift.io/v1/namespaces/%s/routes/%s", r.Metadata.Namespace, r.Metadata.Name)] = obj
}

// testNamespace is the namespace every loop test reconciles in.
const testNamespace = "stackrox"

// routeStatus reads the central Route's stored status back as a route
// value — every loop test reconciles the same Route.
func (a *fakeAPI) routeStatus() route {
	a.mu.Lock()
	obj := a.objects[fmt.Sprintf("/apis/route.openshift.io/v1/namespaces/%s/routes/central", testNamespace)]
	a.mu.Unlock()
	body, _ := json.Marshal(obj)
	var r route
	_ = json.Unmarshal(body, &r)
	return r
}

// service returns the owned Service's raw object, or nil.
func (a *fakeAPI) service() map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.objects[fmt.Sprintf(servicePath, testNamespace, "central-route-shim")]
}

// seedService stores one Service (a Route's backend or a planted
// collision).
func (a *fakeAPI) seedService(obj map[string]any) {
	name, _ := obj["metadata"].(map[string]any)["name"].(string)
	a.objects[fmt.Sprintf(servicePath, testNamespace, name)] = obj
}

// removeService deletes one stored Service: the apiserver side of a
// backend the Route's author removed.
func (a *fakeAPI) removeService(name string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.objects, fmt.Sprintf(servicePath, testNamespace, name))
}

// seedIngressController stores the domain source; a nil obj removes
// it (the no-domain case).
func (a *fakeAPI) seedIngressController(domain string) {
	if domain == "" {
		delete(a.objects, ingressControllerPath)
		return
	}
	a.objects[ingressControllerPath] = map[string]any{
		"apiVersion": "operator.openshift.io/v1",
		"kind":       "IngressController",
		"metadata":   map[string]any{"name": "default", "namespace": "openshift-ingress-operator"},
		"spec":       map[string]any{"domain": domain},
	}
}

// callsSince returns the requests recorded after a marker count.
func (a *fakeAPI) callsSince(marker int) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.calls[marker:]...)
}

func (a *fakeAPI) callCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.calls)
}

// targetServiceJSON is the Route backend the tests plant.
func targetServiceJSON() map[string]any {
	return map[string]any{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata":   map[string]any{"name": "web", "namespace": "stackrox", "uid": "target-svc-uid"},
		"spec": map[string]any{
			"selector": map[string]any{"app": "web"},
			"ports":    []any{map[string]any{"name": "http", "port": 80, "targetPort": "webhttp"}},
		},
	}
}

// runPass drives one full pass the way runLoop does: list, then
// reconcile every Route. Driving the pieces directly (rather than the
// timed loop) keeps each test's assertions synchronous.
func runPass(ctx context.Context, s *shim) error {
	routes, err := s.listRoutes(ctx, testNamespace)
	if err != nil {
		return err
	}
	for _, r := range routes {
		if err := s.reconcileRoute(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

func newTestShim(client *apiClient) *shim {
	return &shim{client: client}
}

func TestLoopCreatesAndConverges(t *testing.T) {
	api, client := newFakeAPI(t)
	api.seedIngressController("apps.kind-platform.example.com")
	api.seedService(targetServiceJSON())
	r := testRoute("central", func(r *route) {
		r.Spec.Port.TargetPort = intOrString{IsString: true, Str: "http"}
	})
	api.seedRoute(r)
	s := newTestShim(client)
	ctx := context.Background()

	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	owned := api.service()
	if owned == nil {
		t.Fatal("the owned NodePort Service was not created")
	}
	spec := owned["spec"].(map[string]any)
	if spec["type"] != "NodePort" {
		t.Errorf("type = %v, want NodePort", spec["type"])
	}
	if sel := spec["selector"].(map[string]any); sel["app"] != "web" {
		t.Errorf("selector = %v, want the target Service's", sel)
	}
	ports := spec["ports"].([]any)
	port := ports[0].(map[string]any)
	if port["port"].(float64) != 80 || port["targetPort"] != "webhttp" {
		t.Errorf("port = %v, want the resolved backend", port)
	}
	if port["protocol"] != "TCP" {
		t.Errorf("protocol = %v, want TCP: the shim forwards one transport", port["protocol"])
	}
	if np, ok := asInt64(port["nodePort"]); !ok || np < 30000 {
		t.Errorf("nodePort = %v, want an allocated one", port["nodePort"])
	}
	refs := owned["metadata"].(map[string]any)["ownerReferences"].([]any)
	ref := refs[0].(map[string]any)
	if ref["uid"] != r.Metadata.UID {
		t.Errorf("ownerReference uid = %v, want the Route's", ref["uid"])
	}

	status := api.routeStatus()
	if len(status.Status.Ingress) != 1 {
		t.Fatalf("status.ingress = %+v, want one entry", status.Status.Ingress)
	}
	ing := status.Status.Ingress[0]
	if ing.Host != "central-stackrox.apps.kind-platform.example.com" {
		t.Errorf("host = %q, want the domain-derived host", ing.Host)
	}
	if ing.RouterName != "default" || ing.WildcardPolicy != "None" {
		t.Errorf("ingress = %+v, want the router name and wildcard policy", ing)
	}
	cond := ing.Conditions[0]
	if cond.Type != "Admitted" || cond.Status != "True" {
		t.Errorf("condition = %+v, want Admitted/True", cond)
	}

	// The status write went through the subresource path.
	found := false
	for _, call := range api.callsSince(0) {
		if call == "PUT /apis/route.openshift.io/v1/namespaces/stackrox/routes/central/status" {
			found = true
		}
	}
	if !found {
		t.Error("the status was not written through the status subresource")
	}

	// A settled cluster costs nothing but reads.
	marker := api.callCount()
	for i := 0; i < 3; i++ {
		if err := runPass(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	for _, call := range api.callsSince(marker) {
		if strings.HasPrefix(call, "POST") || strings.HasPrefix(call, "PUT") || strings.HasPrefix(call, "DELETE") {
			t.Errorf("a settled Route produced the write %q; only reads should happen", call)
		}
	}
}

// The no-domain refusal must leave no owned NodePort: the exposure is
// removed, the status says False naming the missing source. This is
// the increment's defined refusal for a route-shim without
// platform-objects.
func TestLoopNoDomainRefusalRemovesTheOwnedNodePort(t *testing.T) {
	api, client := newFakeAPI(t)
	api.seedIngressController("apps.kind-platform.example.com")
	api.seedService(targetServiceJSON())
	api.seedRoute(testRoute("central", nil))
	s := newTestShim(client)
	ctx := context.Background()

	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	if api.service() == nil {
		t.Fatal("setup: the owned Service was not created while the domain existed")
	}

	// The domain source goes away (a custom profile without
	// platform-objects): the next pass must refuse and remove.
	api.seedIngressController("")
	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	if api.service() != nil {
		t.Fatal("the no-domain refusal left the owned NodePort Service in place")
	}
	status := api.routeStatus()
	cond := status.Status.Ingress[0].Conditions[0]
	if cond.Status != "False" || cond.Reason != reasonNoDomainSource {
		t.Fatalf("condition = %+v, want Admitted/False naming the missing domain source", cond)
	}
	if !strings.Contains(cond.Message, "IngressController") {
		t.Errorf("message %q does not name the domain source", cond.Message)
	}
}

// A foreign Service under the derived name is never modified: the
// Route is refused with the collision reason and the stored object is
// byte-identical.
func TestLoopForeignServiceCollisionIsNeverTouched(t *testing.T) {
	api, client := newFakeAPI(t)
	api.seedIngressController("apps.example.com")
	api.seedService(targetServiceJSON())
	api.seedRoute(testRoute("central", func(r *route) { r.Spec.Host = "central.example.com" }))
	foreign := map[string]any{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata":   map[string]any{"name": "central-route-shim", "namespace": "stackrox", "uid": "foreign-uid"},
		"spec":       map[string]any{"type": "ClusterIP", "selector": map[string]any{"someone": "elses"}},
	}
	api.seedService(foreign)
	before, _ := json.Marshal(foreign)
	s := newTestShim(client)

	if err := runPass(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	after, _ := json.Marshal(api.service())
	if string(before) != string(after) {
		t.Fatalf("the foreign Service under the derived name was modified:\n before %s\n after  %s", before, after)
	}
	cond := api.routeStatus().Status.Ingress[0].Conditions[0]
	if cond.Status != "False" || cond.Reason != reasonCollision {
		t.Fatalf("condition = %+v, want the collision refusal", cond)
	}
}

// A Service owned by a previous Route instance of the same name is the
// garbage collector's to remove: the shim refuses and waits, never
// deletes what this Route does not own.
func TestLoopStaleOwnedServiceWaitsForGC(t *testing.T) {
	api, client := newFakeAPI(t)
	api.seedIngressController("apps.example.com")
	api.seedService(targetServiceJSON())
	api.seedRoute(testRoute("central", func(r *route) { r.Spec.Host = "central.example.com" }))
	stale := map[string]any{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata": map[string]any{
			"name": "central-route-shim", "namespace": "stackrox", "uid": "stale-svc-uid",
			"ownerReferences": []any{map[string]any{
				"apiVersion": routeAPIVersion, "kind": routeKind, "uid": "an-earlier-route-uid",
			}},
		},
		"spec": map[string]any{"type": "NodePort", "selector": map[string]any{"app": "web"},
			"ports": []any{map[string]any{"port": 80, "targetPort": "webhttp", "nodePort": 30111}}},
	}
	api.seedService(stale)
	s := newTestShim(client)

	if err := runPass(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if api.service() == nil {
		t.Fatal("the stale-owned Service was deleted; the garbage collector owns its removal")
	}
	cond := api.routeStatus().Status.Ingress[0].Conditions[0]
	if cond.Status != "False" || cond.Reason != reasonStaleOwned {
		t.Fatalf("condition = %+v, want the stale-owned refusal", cond)
	}
}

// An edge-terminated Route that used to be admitted loses its NodePort:
// the refusal path removes the owned exposure, not just the status.
func TestLoopEdgeRefusalRemovesTheOwnedNodePort(t *testing.T) {
	api, client := newFakeAPI(t)
	api.seedIngressController("apps.example.com")
	api.seedService(targetServiceJSON())
	api.seedRoute(testRoute("central", func(r *route) { r.Spec.Host = "central.example.com" }))
	s := newTestShim(client)
	ctx := context.Background()

	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	if api.service() == nil {
		t.Fatal("setup: the owned Service was not created")
	}

	// The Route is edited to edge termination: refused, exposure gone.
	edge := testRoute("central", func(r *route) {
		r.Spec.Host = "central.example.com"
		r.Spec.TLS = &struct {
			Termination string `json:"termination"`
		}{Termination: "edge"}
	})
	edge.Status = api.routeStatus().Status
	api.seedRoute(edge)
	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	if api.service() != nil {
		t.Fatal("the edge refusal left the owned NodePort Service in place")
	}
	cond := api.routeStatus().Status.Ingress[0].Conditions[0]
	if cond.Status != "False" || cond.Reason != reasonUnsupportedTLS {
		t.Fatalf("condition = %+v, want the edge refusal", cond)
	}
}

// A malformed backend name never reaches the wire: spec.to.name is
// the one Route field the CRD leaves unvalidated beyond nonempty, and
// the backend lookup interpolates it into the request path — the
// reconcile refuses the name before the GET, so no request carries it
// and no other path is ever addressed through it.
func TestLoopMalformedBackendNameNeverReachesTheWire(t *testing.T) {
	api, client := newFakeAPI(t)
	api.seedIngressController("apps.example.com")
	api.seedService(targetServiceJSON())
	api.seedRoute(testRoute("central", func(r *route) {
		r.Spec.Host = "central.example.com"
		r.Spec.To.Name = "../../secrets/kube-system"
	}))
	s := newTestShim(client)

	if err := runPass(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	for _, call := range api.callsSince(0) {
		if strings.Contains(call, "secrets") || strings.Contains(call, "../") {
			t.Errorf("the malformed backend name reached the wire: %q", call)
		}
	}
	cond := api.routeStatus().Status.Ingress[0].Conditions[0]
	if cond.Status != "False" || cond.Reason != reasonBackendShape {
		t.Fatalf("condition = %+v, want Admitted/False with the backend-shape refusal", cond)
	}
}

// A zero-weight Route never gets an exposure in the first place: the
// API's contract sends no traffic to that backend, and nothing is
// created for it.
func TestLoopZeroWeightRouteIsNeverAdmitted(t *testing.T) {
	api, client := newFakeAPI(t)
	api.seedIngressController("apps.example.com")
	api.seedService(targetServiceJSON())
	api.seedRoute(testRoute("central", func(r *route) {
		r.Spec.Host = "central.example.com"
		r.Spec.To.Weight = int64Ptr(0)
	}))
	s := newTestShim(client)

	if err := runPass(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if api.service() != nil {
		t.Fatal("a zero-weight Route owns a NodePort Service")
	}
	for _, call := range api.callsSince(0) {
		if strings.HasPrefix(call, "POST ") {
			t.Errorf("the zero-weight Route produced the create %q; nothing may be created for it", call)
		}
	}
	cond := api.routeStatus().Status.Ingress[0].Conditions[0]
	if cond.Status != "False" || cond.Reason != reasonBackendShape {
		t.Fatalf("condition = %+v, want Admitted/False with the backend-shape refusal", cond)
	}
}

// An enabled-to-disabled transition loses its exposure: the Route's
// weight drops to zero, and the refusal path removes the owned NodePort
// the next pass — never admitted with a disabled backend standing.
func TestLoopZeroWeightRefusalRemovesTheOwnedNodePort(t *testing.T) {
	api, client := newFakeAPI(t)
	api.seedIngressController("apps.example.com")
	api.seedService(targetServiceJSON())
	api.seedRoute(testRoute("central", func(r *route) {
		r.Spec.Host = "central.example.com"
	}))
	s := newTestShim(client)
	ctx := context.Background()

	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	if api.service() == nil {
		t.Fatal("setup: the owned Service was not created while the backend was enabled")
	}

	// The Route is edited to weight 0: disabled, exposure gone.
	disabled := testRoute("central", func(r *route) {
		r.Spec.Host = "central.example.com"
		r.Spec.To.Weight = int64Ptr(0)
	})
	disabled.Status = api.routeStatus().Status
	api.seedRoute(disabled)
	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	if api.service() != nil {
		t.Fatal("the zero-weight refusal left the owned NodePort Service in place")
	}
	cond := api.routeStatus().Status.Ingress[0].Conditions[0]
	if cond.Status != "False" || cond.Reason != reasonBackendShape {
		t.Fatalf("condition = %+v, want Admitted/False with the backend-shape refusal", cond)
	}
	if !strings.Contains(cond.Message, "spec.to.weight") {
		t.Errorf("message %q does not name the weight", cond.Message)
	}
}

// A 50/50 Route never gets an exposure in the first place: splitting
// traffic by weight is router behavior the NodePort shim cannot
// provide, and admitting the Route primary-only would silently drop
// the split its spec promises.
func TestLoopAlternateBackendsRouteIsNeverAdmitted(t *testing.T) {
	api, client := newFakeAPI(t)
	api.seedIngressController("apps.example.com")
	api.seedService(targetServiceJSON())
	api.seedRoute(testRoute("central", func(r *route) {
		r.Spec.Host = "central.example.com"
		r.Spec.To.Weight = int64Ptr(50)
		r.Spec.AlternateBackends = []routeBackendRef{{Kind: "Service", Name: "web2", Weight: int64Ptr(50)}}
	}))
	s := newTestShim(client)

	if err := runPass(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if api.service() != nil {
		t.Fatal("a Route with alternateBackends owns a NodePort Service")
	}
	for _, call := range api.callsSince(0) {
		if strings.HasPrefix(call, "POST ") {
			t.Errorf("the alternate-backends Route produced the create %q; nothing may be created for it", call)
		}
	}
	cond := api.routeStatus().Status.Ingress[0].Conditions[0]
	if cond.Status != "False" || cond.Reason != reasonAlternateBackends {
		t.Fatalf("condition = %+v, want Admitted/False with the alternate-backends refusal", cond)
	}
	if !strings.Contains(cond.Message, "spec.alternateBackends") {
		t.Errorf("message %q does not name the field", cond.Message)
	}
}

// An enabled-to-split transition loses its exposure: the Route gains
// alternateBackends, and the refusal path removes the owned NodePort
// the next pass — never admitted with a split the NodePort cannot
// serve standing.
func TestLoopAlternateBackendsRefusalRemovesTheOwnedNodePort(t *testing.T) {
	api, client := newFakeAPI(t)
	api.seedIngressController("apps.example.com")
	api.seedService(targetServiceJSON())
	api.seedRoute(testRoute("central", func(r *route) {
		r.Spec.Host = "central.example.com"
	}))
	s := newTestShim(client)
	ctx := context.Background()

	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	if api.service() == nil {
		t.Fatal("setup: the owned Service was not created while the Route was primary-only")
	}

	// The Route is edited to split its traffic: refused, exposure gone.
	split := testRoute("central", func(r *route) {
		r.Spec.Host = "central.example.com"
		r.Spec.To.Weight = int64Ptr(50)
		r.Spec.AlternateBackends = []routeBackendRef{{Kind: "Service", Name: "web2", Weight: int64Ptr(50)}}
	})
	split.Status = api.routeStatus().Status
	api.seedRoute(split)
	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	if api.service() != nil {
		t.Fatal("the alternate-backends refusal left the owned NodePort Service in place")
	}
	cond := api.routeStatus().Status.Ingress[0].Conditions[0]
	if cond.Status != "False" || cond.Reason != reasonAlternateBackends {
		t.Fatalf("condition = %+v, want Admitted/False with the alternate-backends refusal", cond)
	}
	if !strings.Contains(cond.Message, "spec.alternateBackends") {
		t.Errorf("message %q does not name the field", cond.Message)
	}
}

// A disabled hostless Route is revoked without consulting the domain
// read: the verdict names spec.to.weight alone, so a domain read that
// fails for its own reasons (the Role deleted, a 403 — the Service and
// Route permissions still working) cannot leave the exposure standing
// until the read heals.
func TestLoopDisabledHostlessRouteIsRevokedWhenTheDomainReadFails(t *testing.T) {
	api, client := newFakeAPI(t)
	api.seedIngressController("apps.example.com")
	api.seedService(targetServiceJSON())
	api.seedRoute(testRoute("central", nil)) // hostless: the pass reads the domain
	s := newTestShim(client)
	ctx := context.Background()

	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	if api.service() == nil {
		t.Fatal("setup: the owned Service was not created while the Route was admitted")
	}

	// The domain read starts failing and the Route disables its
	// backend: the refusal must not wait on the read it no longer
	// needs.
	api.failDomainReads = true
	disabled := testRoute("central", func(r *route) { r.Spec.To.Weight = int64Ptr(0) })
	disabled.Status = api.routeStatus().Status
	api.seedRoute(disabled)
	marker := api.callCount()
	if err := runPass(ctx, s); err != nil {
		t.Fatalf("the disabled Route's reconcile failed on the domain read instead of refusing on the Route's face: %v", err)
	}
	if api.service() != nil {
		t.Fatal("the disabled Route kept its NodePort Service while the domain read failed")
	}
	cond := api.routeStatus().Status.Ingress[0].Conditions[0]
	if cond.Status != "False" || cond.Reason != reasonBackendShape {
		t.Fatalf("condition = %+v, want Admitted/False with the zero-weight refusal", cond)
	}
	if !strings.Contains(cond.Message, "spec.to.weight") {
		t.Errorf("message %q does not name the weight", cond.Message)
	}
	for _, call := range api.callsSince(marker) {
		if call == "GET "+ingressControllerPath {
			t.Errorf("the disabled Route's refusal consulted the domain read it does not need: %q", call)
		}
	}
}

// A malformed backend name on a hostless Route is likewise refused
// without the domain read: the name is refused on the Route's face, and
// a failing read of a source that cannot change the verdict must not
// keep the Route's old exposure standing.
func TestLoopMalformedHostlessNameRefusedWhenTheDomainReadFails(t *testing.T) {
	api, client := newFakeAPI(t)
	api.seedIngressController("apps.example.com")
	api.seedService(targetServiceJSON())
	api.seedRoute(testRoute("central", nil)) // hostless: the pass reads the domain
	s := newTestShim(client)
	ctx := context.Background()

	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	if api.service() == nil {
		t.Fatal("setup: the owned Service was not created while the Route was admitted")
	}

	api.failDomainReads = true
	corrupted := testRoute("central", func(r *route) {
		r.Spec.To.Name = "../../secrets/kube-system"
	})
	corrupted.Status = api.routeStatus().Status
	api.seedRoute(corrupted)
	marker := api.callCount()
	if err := runPass(ctx, s); err != nil {
		t.Fatalf("the malformed-name reconcile failed on the domain read instead of refusing on the Route's face: %v", err)
	}
	if api.service() != nil {
		t.Fatal("the malformed-name refusal left the owned NodePort Service in place while the domain read failed")
	}
	cond := api.routeStatus().Status.Ingress[0].Conditions[0]
	if cond.Status != "False" || cond.Reason != reasonBackendShape {
		t.Fatalf("condition = %+v, want Admitted/False with the backend-shape refusal", cond)
	}
	for _, call := range api.callsSince(marker) {
		if strings.Contains(call, "secrets") || strings.Contains(call, "../") || call == "GET "+ingressControllerPath {
			t.Errorf("the refusal consulted a source it does not need: %q", call)
		}
	}
}

// An admitted hostless Route whose backend Service is deleted is
// revoked even while the domain read fails: the owned NodePort carries
// a copy of the old selector and is owned by the Route, not the
// backend, so nothing but the shim's refusal path would ever remove
// it — and the backend's refusal is conclusive without the domain, so
// revocation must not wait on an unrelated read to recover. Both
// failures healing converges the Route back: the early resolution
// leaves no wedge behind.
func TestLoopBackendLossIsRevokedWhenTheDomainReadFails(t *testing.T) {
	api, client := newFakeAPI(t)
	api.seedIngressController("apps.example.com")
	api.seedService(targetServiceJSON())
	api.seedRoute(testRoute("central", nil)) // hostless: the pass reads the domain
	s := newTestShim(client)
	ctx := context.Background()

	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	if api.service() == nil {
		t.Fatal("setup: the owned Service was not created while the Route was admitted")
	}

	// The domain read starts failing and the backend Service goes
	// away: the refusal must not wait on the read it does not need.
	api.failDomainReads = true
	api.removeService("web")
	marker := api.callCount()
	if err := runPass(ctx, s); err != nil {
		t.Fatalf("the backend-lost Route's reconcile failed on the domain read instead of refusing on the backend: %v", err)
	}
	if api.service() != nil {
		t.Fatal("the backend-lost Route kept its NodePort Service while the domain read failed")
	}
	cond := api.routeStatus().Status.Ingress[0].Conditions[0]
	if cond.Status != "False" || cond.Reason != reasonBackendMissing {
		t.Fatalf("condition = %+v, want Admitted/False with the missing-backend refusal", cond)
	}
	for _, call := range api.callsSince(marker) {
		if call == "GET "+ingressControllerPath {
			t.Errorf("the backend refusal consulted the domain read it does not need: %q", call)
		}
	}

	// Both failures heal: the domain read recovers, the backend
	// returns, and the Route is admitted again.
	api.failDomainReads = false
	api.seedService(targetServiceJSON())
	current := api.routeStatus()
	r := testRoute("central", nil)
	r.Status = current.Status
	api.seedRoute(r)
	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	if api.service() == nil {
		t.Fatal("the Route did not converge back after its backend returned and the domain read recovered")
	}
	cond = api.routeStatus().Status.Ingress[0].Conditions[0]
	if cond.Status != "True" {
		t.Fatalf("condition = %+v, want Admitted/True after the heal", cond)
	}
}

// The same ordering holds when the backend is invalidated rather than
// deleted: a selectorless backend is refused on its shape, with the
// domain read failing throughout and the previously owned NodePort
// gone.
func TestLoopSelectorlessBackendIsRevokedWhenTheDomainReadFails(t *testing.T) {
	api, client := newFakeAPI(t)
	api.seedIngressController("apps.example.com")
	api.seedService(targetServiceJSON())
	api.seedRoute(testRoute("central", nil)) // hostless: the pass reads the domain
	s := newTestShim(client)
	ctx := context.Background()

	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	if api.service() == nil {
		t.Fatal("setup: the owned Service was not created while the Route was admitted")
	}

	// The domain read starts failing and the backend loses its
	// selector (an Endpoints-managed Service): the shim routes by
	// selector, so the backend is unusable whatever the domain says.
	api.failDomainReads = true
	selectorless := targetServiceJSON()
	selectorless["spec"] = map[string]any{
		"ports": []any{map[string]any{"name": "http", "port": 80, "targetPort": "webhttp"}},
	}
	api.seedService(selectorless)
	marker := api.callCount()
	if err := runPass(ctx, s); err != nil {
		t.Fatalf("the selectorless-backend reconcile failed on the domain read instead of refusing on the backend: %v", err)
	}
	if api.service() != nil {
		t.Fatal("the selectorless-backend refusal left the owned NodePort Service in place while the domain read failed")
	}
	cond := api.routeStatus().Status.Ingress[0].Conditions[0]
	if cond.Status != "False" || cond.Reason != reasonBackendShape {
		t.Fatalf("condition = %+v, want Admitted/False with the backend-shape refusal", cond)
	}
	for _, call := range api.callsSince(marker) {
		if call == "GET "+ingressControllerPath {
			t.Errorf("the backend refusal consulted the domain read it does not need: %q", call)
		}
	}
}

// The same failed read over an UNCHANGED backend is not a revocation:
// the standing NodePort still serves exactly what the Route selects,
// so the reconcile reports the read's own failure for the next pass
// to retry and writes nothing — the admission stands. The revocation
// the changed-backend regression pins is drift-gated, not
// read-failure-gated.
func TestLoopUnchangedBackendKeepsItsNodePortWhenTheDomainReadFails(t *testing.T) {
	api, client := newFakeAPI(t)
	api.seedIngressController("apps.example.com")
	api.seedService(targetServiceJSON())
	api.seedRoute(testRoute("central", nil)) // hostless: the pass reads the domain
	s := newTestShim(client)
	ctx := context.Background()

	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	if api.service() == nil {
		t.Fatal("setup: the owned Service was not created while the Route was admitted")
	}

	api.failDomainReads = true
	marker := api.callCount()
	err := runPass(ctx, s)
	if err == nil || !strings.Contains(err.Error(), "reading the domain source") {
		t.Fatalf("err = %v, want the domain-read failure named for the next pass to retry", err)
	}
	if api.service() == nil {
		t.Fatal("the unchanged backend's NodePort was revoked by a read failure it survives")
	}
	cond := api.routeStatus().Status.Ingress[0].Conditions[0]
	if cond.Status != "True" {
		t.Fatalf("condition = %+v, want the standing admission kept: the exposure still serves the selected backend", cond)
	}
	for _, call := range api.callsSince(marker) {
		if strings.HasPrefix(call, "POST") || strings.HasPrefix(call, "PUT") || strings.HasPrefix(call, "DELETE") {
			t.Errorf("the failed read over a matching exposure produced the write %q; only reads should happen", call)
		}
	}

	// The read recovers: the settled Route still costs nothing but
	// reads.
	api.failDomainReads = false
	marker = api.callCount()
	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	for _, call := range api.callsSince(marker) {
		if strings.HasPrefix(call, "POST") || strings.HasPrefix(call, "PUT") || strings.HasPrefix(call, "DELETE") {
			t.Errorf("the recovered pass produced the write %q; a settled Route costs only reads", call)
		}
	}
}

// An admitted hostless Route whose backend CHANGES to another valid
// Service is revoked even while the domain read fails: nothing about
// the new backend is refusable, so the only verdict the read gates is
// the replacement's admission — and the old exposure must not survive
// to serve a backend the Route no longer selects. The resolved
// backend is in hand before the read, so the mismatch on the owned
// NodePort is drift this pass can see: it is revoked through the
// ownership-checked removal, the status records the failed read as
// its own refusal (distinct from NoDomainSource — the source was
// never read), and nothing is admitted until the read recovers, at
// which point the Route converges on the NEW backend's selector and
// port. The revocation pass's status write can lose a conflict — the
// shape a Route edited under the controller's read produces — and the
// stale admission that leaves behind (the NodePort gone, the status
// still claiming it) must not outlive it: a later pass re-derives the
// refusal from current state, no owned exposure plus a stored
// admission, instead of deferring to the removal that already
// happened.
func TestLoopChangedBackendIsRevokedWhenTheDomainReadFails(t *testing.T) {
	api, client := newFakeAPI(t)
	api.seedIngressController("apps.example.com")
	api.seedService(targetServiceJSON())
	api.seedRoute(testRoute("central", nil)) // hostless: the pass reads the domain
	s := newTestShim(client)
	ctx := context.Background()

	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	owned := api.service()
	if owned == nil {
		t.Fatal("setup: the owned Service was not created while the Route was admitted")
	}
	// The admitted exposure serves the original backend web.
	if sel := owned["spec"].(map[string]any)["selector"].(map[string]any); sel["app"] != "web" {
		t.Fatalf("setup: the owned Service's selector = %v, want the original backend's", sel)
	}

	// The domain read starts failing and the Route's backend changes
	// to a different, valid Service: the mismatch on the owned
	// NodePort is already decidable, so the reconcile must resolve it
	// instead of dying on the read. The status write that follows the
	// removal loses one conflict, so the finding's stale state is live
	// at the end of this pass: the exposure is gone while the status
	// still admits it.
	api.failDomainReads = true
	changedBackend := map[string]any{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata":   map[string]any{"name": "web2", "namespace": "stackrox", "uid": "target-svc-uid-2"},
		"spec": map[string]any{
			"selector": map[string]any{"app": "web2"},
			"ports":    []any{map[string]any{"name": "http", "port": 8080, "targetPort": "webhttp2"}},
		},
	}
	api.seedService(changedBackend)
	retargeted := testRoute("central", func(r *route) { r.Spec.To.Name = "web2" })
	retargeted.Status = api.routeStatus().Status
	api.seedRoute(retargeted)
	api.conflictStatusPuts = 1
	if err := runPass(ctx, s); err != nil {
		t.Fatalf("the backend-changed Route's reconcile failed on the domain read instead of resolving the mismatch it can already see: %v", err)
	}
	if api.service() != nil {
		t.Fatal("the backend-changed Route kept its NodePort Service while the domain read failed: it served a backend the Route no longer selected")
	}
	if cond := api.routeStatus().Status.Ingress[0].Conditions[0]; cond.Status != "True" {
		t.Fatalf("premise broken: condition = %+v, want the stale admission still standing after the conflicted status write", cond)
	}

	// A later pass, the domain read still failing and no conflict
	// injected: the refusal must be re-derived — no owned exposure, a
	// stored admission — so the stale claim does not survive the
	// outage it was revoked in.
	if err := runPass(ctx, s); err != nil {
		t.Fatalf("reconciling the stale-admitted Route over the failed domain read: %v", err)
	}
	if api.service() != nil {
		t.Fatal("a NodePort Service exists for the revoked Route after the later pass")
	}
	cond := api.routeStatus().Status.Ingress[0].Conditions[0]
	if cond.Status != "False" || cond.Reason != reasonDomainReadFailed {
		t.Fatalf("condition = %+v, want Admitted=False naming the failed domain read — a lost status write must not leave the admission standing", cond)
	}

	// The refusal settles: the next pass costs only reads and the
	// read's own failure, never another status write.
	marker := api.callCount()
	err := runPass(ctx, s)
	if err == nil || !strings.Contains(err.Error(), "reading the domain source") {
		t.Fatalf("err = %v, want the domain-read failure named for the next pass to retry", err)
	}
	for _, call := range api.callsSince(marker) {
		if strings.HasPrefix(call, "POST") || strings.HasPrefix(call, "PUT") || strings.HasPrefix(call, "DELETE") {
			t.Errorf("the settled refusal produced the write %q; only reads should happen", call)
		}
	}

	// The domain read recovers: the Route is admitted again, now on
	// the new backend's selector and port.
	api.failDomainReads = false
	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	converged := api.service()
	if converged == nil {
		t.Fatal("the Route did not converge back after the domain read recovered")
	}
	spec := converged["spec"].(map[string]any)
	if sel := spec["selector"].(map[string]any); sel["app"] != "web2" {
		t.Errorf("selector = %v, want the new backend's", sel)
	}
	port := spec["ports"].([]any)[0].(map[string]any)
	if port["port"].(float64) != 8080 || port["targetPort"] != "webhttp2" {
		t.Errorf("port = %v, want the new backend's resolved port", port)
	}
	ing := api.routeStatus().Status.Ingress[0]
	if ing.Conditions[0].Status != "True" {
		t.Fatalf("condition = %+v, want Admitted/True after the heal", ing.Conditions[0])
	}
	if ing.Host != "central-stackrox.apps.example.com" {
		t.Errorf("host = %q, want the domain-derived one after the heal", ing.Host)
	}
}

// A backend change (the target Service's selector and port) converges
// onto the owned Service, carrying the allocated nodePort.
func TestLoopBackendUpdateConverges(t *testing.T) {
	api, client := newFakeAPI(t)
	api.seedIngressController("apps.example.com")
	api.seedService(targetServiceJSON())
	api.seedRoute(testRoute("central", func(r *route) {
		r.Spec.Host = "central.example.com"
		r.Spec.Port.TargetPort = intOrString{IsString: true, Str: "http"}
	}))
	s := newTestShim(client)
	ctx := context.Background()

	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	allocated, _ := asInt64(api.service()["spec"].(map[string]any)["ports"].([]any)[0].(map[string]any)["nodePort"])

	// The backend rolls: a new selector and a new port set.
	rolled := targetServiceJSON()
	rolled["spec"] = map[string]any{
		"selector": map[string]any{"app": "web", "tier": "v2"},
		"ports":    []any{map[string]any{"name": "http", "port": 8080, "targetPort": 8080}},
	}
	api.seedService(rolled)

	// The Route re-lists with its current status (the stored shape).
	current := api.routeStatus()
	r := testRoute("central", func(r *route) {
		r.Spec.Host = "central.example.com"
		r.Spec.Port.TargetPort = intOrString{IsString: true, Str: "http"}
	})
	r.Status = current.Status
	api.seedRoute(r)

	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	owned := api.service()
	spec := owned["spec"].(map[string]any)
	if sel := spec["selector"].(map[string]any); sel["tier"] != "v2" || sel["app"] != "web" {
		t.Errorf("selector = %v, want the rolled backend's", sel)
	}
	port := spec["ports"].([]any)[0].(map[string]any)
	if port["port"].(float64) != 8080 || port["targetPort"].(float64) != 8080 {
		t.Errorf("port = %v, want the rolled backend's resolved port", port)
	}
	carried, _ := asInt64(port["nodePort"])
	if carried != allocated {
		t.Errorf("nodePort = %v, want the allocation carried unchanged (%d)", port["nodePort"], allocated)
	}
	if spec["clusterIP"] == nil {
		t.Error("the update dropped the apiserver-owned clusterIP")
	}
}

// A backend that drifts to a non-TCP port loses its exposure: the
// verdict refuses (the shim forwards TCP only), the owned NodePort
// goes, and the status says why. A target that returns to TCP is
// admitted again — and a stored owned Service whose protocol was
// corrupted is rewritten, because the transport is part of the match.
func TestLoopProtocolRefusalAndDrift(t *testing.T) {
	api, client := newFakeAPI(t)
	api.seedIngressController("apps.example.com")
	api.seedService(targetServiceJSON())
	api.seedRoute(testRoute("central", func(r *route) {
		r.Spec.Host = "central.example.com"
		r.Spec.Port.TargetPort = intOrString{IsString: true, Str: "http"}
	}))
	s := newTestShim(client)
	ctx := context.Background()

	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	if api.service() == nil {
		t.Fatal("setup: the owned Service was not created on the TCP backend")
	}
	if proto := api.service()["spec"].(map[string]any)["ports"].([]any)[0].(map[string]any)["protocol"]; proto != "TCP" {
		t.Fatalf("the owned Service's port protocol = %v, want TCP", proto)
	}

	// The backend drifts to UDP: refused, exposure removed.
	rolled := targetServiceJSON()
	rolled["spec"] = map[string]any{
		"selector": map[string]any{"app": "web"},
		"ports":    []any{map[string]any{"name": "http", "port": 80, "targetPort": "webhttp", "protocol": "UDP"}},
	}
	api.seedService(rolled)
	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	if api.service() != nil {
		t.Fatal("the non-TCP backend refusal left the owned NodePort Service in place")
	}
	cond := api.routeStatus().Status.Ingress[0].Conditions[0]
	if cond.Status != "False" || cond.Reason != reasonUnsupportedProto {
		t.Fatalf("condition = %+v, want Admitted/False naming the unsupported protocol", cond)
	}

	// The backend returns to TCP: admitted again, with a fresh
	// exposure whose protocol is TCP.
	api.seedService(targetServiceJSON())
	current := api.routeStatus()
	r := testRoute("central", func(r *route) {
		r.Spec.Host = "central.example.com"
		r.Spec.Port.TargetPort = intOrString{IsString: true, Str: "http"}
	})
	r.Status = current.Status
	api.seedRoute(r)
	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	owned := api.service()
	if owned == nil {
		t.Fatal("the Route did not converge back onto the TCP backend")
	}

	// A corrupted protocol under the shim's own Service is drift the
	// next pass repairs, not a settled wrong-transport exposure.
	corrupted := api.service()
	corrupted["spec"].(map[string]any)["ports"].([]any)[0].(map[string]any)["protocol"] = "UDP"
	api.seedService(corrupted)
	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	if proto := api.service()["spec"].(map[string]any)["ports"].([]any)[0].(map[string]any)["protocol"]; proto != "TCP" {
		t.Errorf("the stored owned Service's protocol = %v, want the drift repaired to TCP", proto)
	}
}

// The delete is preconditioned on the owned Service's UID: a name
// reused by another object between the read and the delete is refused
// by the apiserver, never removed by the shim.
func TestLoopOwnedServiceDeleteIsPreconditioned(t *testing.T) {
	api, client := newFakeAPI(t)
	api.checkDeletePreconditions = true
	api.seedIngressController("apps.example.com")
	api.seedService(targetServiceJSON())
	api.seedRoute(testRoute("central", func(r *route) { r.Spec.Host = "central.example.com" }))
	s := newTestShim(client)
	ctx := context.Background()

	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	// The name is reused under the controller's read: the delete that
	// follows must fail the UID precondition, and the failure must
	// surface from the pass instead of silently succeeding.
	api.onDeleteSwap = func(path string) {
		api.objects[path] = map[string]any{
			"apiVersion": "v1",
			"kind":       "Service",
			"metadata": map[string]any{
				"name": "central-route-shim", "namespace": "stackrox", "uid": "reused-uid",
				"ownerReferences": []any{map[string]any{
					"apiVersion": routeAPIVersion, "kind": routeKind, "uid": "route-uid-central",
				}},
			},
			"spec": map[string]any{"type": "NodePort", "selector": map[string]any{"app": "web"},
				"ports": []any{map[string]any{"port": 80, "targetPort": "webhttp", "nodePort": 30111}}},
		}
	}
	edge := testRoute("central", func(r *route) {
		r.Spec.Host = "central.example.com"
		r.Spec.TLS = &struct {
			Termination string `json:"termination"`
		}{Termination: "edge"}
	})
	api.seedRoute(edge)
	err := runPass(ctx, s)
	if err == nil {
		t.Fatal("the preconditioned delete of a reused name was not reported")
	}
	if !strings.Contains(err.Error(), "deleting the owned Service") {
		t.Errorf("error = %v, want the delete failure named", err)
	}
	if api.service() == nil {
		t.Error("the reused object under the shim's name was deleted despite the precondition")
	}
}

// The drift revocation deletes the Service on the shape the pass
// inspected, and the inspection is the pass's only read of it. A
// rewrite under the read — the uid keeps the object's identity, the
// resourceVersion moves, and the spec is repaired onto the backend
// the Route now selects — must fail the delete's precondition instead
// of removing an exposure that no longer drifts: the error propagates
// for the next pass, which re-reads the current shape, finds the
// matching NodePort the concurrent repair left, and keeps it.
func TestLoopDriftDeleteIsPreconditionedOnTheInspectedShape(t *testing.T) {
	api, client := newFakeAPI(t)
	api.checkDeletePreconditions = true
	api.seedIngressController("apps.example.com")
	api.seedService(targetServiceJSON())
	api.seedRoute(testRoute("central", nil)) // hostless: the pass reads the domain
	s := newTestShim(client)
	ctx := context.Background()

	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	owned := api.service()
	if owned == nil {
		t.Fatal("setup: the owned Service was not created while the Route was admitted")
	}

	// The retarget under a failing domain read: the owned NodePort
	// drifts, and between its inspection and the delete it is repaired
	// onto the new backend — same uid, moved resourceVersion.
	api.failDomainReads = true
	changedBackend := map[string]any{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata":   map[string]any{"name": "web2", "namespace": "stackrox", "uid": "target-svc-uid-2"},
		"spec": map[string]any{
			"selector": map[string]any{"app": "web2"},
			"ports":    []any{map[string]any{"name": "http", "port": 8080, "targetPort": "webhttp2"}},
		},
	}
	api.seedService(changedBackend)
	retargeted := testRoute("central", func(r *route) { r.Spec.To.Name = "web2" })
	retargeted.Status = api.routeStatus().Status
	api.seedRoute(retargeted)
	ownedUID, _ := owned["metadata"].(map[string]any)["uid"].(string)
	api.onDeleteSwap = func(path string) {
		api.objects[path] = map[string]any{
			"apiVersion": "v1",
			"kind":       "Service",
			"metadata": map[string]any{
				"name": "central-route-shim", "namespace": "stackrox", "uid": ownedUID,
				"resourceVersion": "999",
				"ownerReferences": []any{map[string]any{
					"apiVersion": routeAPIVersion, "kind": routeKind, "uid": "route-uid-central",
				}},
			},
			"spec": map[string]any{"type": "NodePort", "selector": map[string]any{"app": "web2"},
				"ports": []any{map[string]any{"port": 8080, "targetPort": "webhttp2", "protocol": "TCP", "nodePort": 30112}}},
		}
	}

	// The delete is refused on the inspected version and the failure
	// is named; one read of the owned Service drove both the drift
	// decision and the deletion it preconditioned.
	marker := api.callCount()
	err := runPass(ctx, s)
	if err == nil || !strings.Contains(err.Error(), "deleting the owned Service") {
		t.Fatalf("err = %v, want the preconditioned delete of the rewritten Service to fail and be named", err)
	}
	reads := 0
	for _, call := range api.callsSince(marker) {
		if call == "GET "+fmt.Sprintf(servicePath, testNamespace, shimServiceName("central")) {
			reads++
		}
	}
	if reads != 1 {
		t.Errorf("the drift decision and its deletion read the owned Service %d times; one inspection must drive both", reads)
	}
	survivor := api.service()
	if survivor == nil {
		t.Fatal("the rewritten owned Service was deleted on the stale inspection: it serves the backend the Route selects")
	}
	if sel := survivor["spec"].(map[string]any)["selector"].(map[string]any); sel["app"] != "web2" {
		t.Fatalf("the surviving Service's selector = %v, want the repaired shape", sel)
	}

	// The next pass re-reads the current shape: the exposure matches
	// the resolved backend, so it stands — the read's own failure
	// propagates and nothing is written.
	marker = api.callCount()
	err = runPass(ctx, s)
	if err == nil || !strings.Contains(err.Error(), "reading the domain source") {
		t.Fatalf("err = %v, want the domain-read failure named over the matching exposure", err)
	}
	for _, call := range api.callsSince(marker) {
		if strings.HasPrefix(call, "POST") || strings.HasPrefix(call, "PUT") || strings.HasPrefix(call, "DELETE") {
			t.Errorf("the matching exposure produced the write %q; only reads should happen", call)
		}
	}
	if api.service() == nil {
		t.Fatal("the matching owned Service did not survive the read failure")
	}
	cond := api.routeStatus().Status.Ingress[0].Conditions[0]
	if cond.Status != "True" {
		t.Fatalf("condition = %+v, want the standing admission kept: the repaired exposure serves the selected backend", cond)
	}
}

// A missing backend Service is a transient refusal (the Route was
// created before its Service); the next pass after the Service lands
// converges.
func TestLoopMissingBackendThenConverges(t *testing.T) {
	api, client := newFakeAPI(t)
	api.seedIngressController("apps.example.com")
	api.seedRoute(testRoute("central", func(r *route) { r.Spec.Host = "central.example.com" }))
	s := newTestShim(client)
	ctx := context.Background()

	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	cond := api.routeStatus().Status.Ingress[0].Conditions[0]
	if cond.Status != "False" || cond.Reason != reasonBackendMissing {
		t.Fatalf("condition = %+v, want the missing-backend refusal", cond)
	}
	if api.service() != nil {
		t.Error("a Route with no backend must not own a NodePort Service")
	}

	api.seedService(targetServiceJSON())
	current := api.routeStatus()
	r := testRoute("central", func(r *route) { r.Spec.Host = "central.example.com" })
	r.Status = current.Status
	api.seedRoute(r)
	if err := runPass(ctx, s); err != nil {
		t.Fatal(err)
	}
	if api.service() == nil {
		t.Error("the Route did not converge once its backend landed")
	}
	cond = api.routeStatus().Status.Ingress[0].Conditions[0]
	if cond.Status != "True" {
		t.Errorf("condition = %+v, want Admitted/True after the backend landed", cond)
	}
}
