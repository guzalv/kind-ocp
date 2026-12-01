package olm

import (
	"context"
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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/guzalv/kind-ocp/examples/strimzi/catalog"
)

// fakeAPIServer is an in-memory apiserver carrying the API surface the
// install touches. It records every object request in order, stores
// every apply, and serves the fixed GET responses the test sets per
// case: each wait observes exactly the state its case declares, so a
// wait that passes proves the install read the state it needed, and a
// wait that fails proves it refused to accept anything else.
type fakeAPIServer struct {
	server *httptest.Server

	mu        sync.Mutex
	store     map[string]map[string]any // object path → applied object
	responses map[string]map[string]any // object path → fixed GET response
	calls     []string                  // "METHOD path" of every object request, in order

	// postApply fixes a GET body a path serves only once the install
	// has PATCHed it: the shape of an object the run re-created and
	// the cluster then reported Ready, which a fixed response cannot
	// model (a fixed response would answer the gate's pre-apply read
	// too). Before the apply the path answers as it otherwise would;
	// the store's own membership is the applied marker, because every
	// PATCH stores its object.
	postApply map[string]map[string]any

	// serveOLM lists operators.coreos.com in discovery; clearing it
	// models a cluster without the olm layer.
	serveOLM bool
}

func newFakeAPIServer(t *testing.T) *fakeAPIServer {
	t.Helper()
	api := &fakeAPIServer{
		store:     map[string]map[string]any{},
		responses: map[string]map[string]any{},
		postApply: map[string]map[string]any{},
		serveOLM:  true,
	}
	mux := http.NewServeMux()

	mux.HandleFunc("/api", func(w http.ResponseWriter, _ *http.Request) {
		api.write(w, `{"kind":"APIVersions","versions":["v1"],
		"serverAddressByClientCIDRs":[{"clientCIDR":"0.0.0.0/0","serverAddress":"127.0.0.1"}]}`)
	})
	mux.HandleFunc("/apis", func(w http.ResponseWriter, _ *http.Request) {
		groups := `{"name":"apps","versions":[{"groupVersion":"apps/v1","version":"v1"}],"preferredVersion":{"groupVersion":"apps/v1","version":"v1"}}`
		if api.serveOLM {
			groups += `,{"name":"operators.coreos.com","versions":[{"groupVersion":"operators.coreos.com/v1alpha1","version":"v1alpha1"},{"groupVersion":"operators.coreos.com/v1","version":"v1"}],"preferredVersion":{"groupVersion":"operators.coreos.com/v1alpha1","version":"v1alpha1"}}`
		}
		api.write(w, `{"kind":"APIGroupList","apiVersion":"v1","groups":[`+groups+`]}`)
	})
	mux.HandleFunc("/api/v1", func(w http.ResponseWriter, _ *http.Request) {
		api.write(w, `{"kind":"APIResourceList","groupVersion":"v1","resources":[
		{"name":"namespaces","singularName":"namespace","namespaced":false,"kind":"Namespace","verbs":["get","patch"]},
		{"name":"configmaps","singularName":"configmap","namespaced":true,"kind":"ConfigMap","verbs":["get","patch"]},
		{"name":"pods","singularName":"pod","namespaced":true,"kind":"Pod","verbs":["get","patch"]},
		{"name":"services","singularName":"service","namespaced":true,"kind":"Service","verbs":["get","patch"]}]}`)
	})
	groupResources := map[string]string{
		"/apis/apps/v1": `{"kind":"APIResourceList","groupVersion":"apps/v1","resources":[
		{"name":"deployments","singularName":"deployment","namespaced":true,"kind":"Deployment","verbs":["get"]}]}`,
		"/apis/operators.coreos.com/v1alpha1": `{"kind":"APIResourceList","groupVersion":"operators.coreos.com/v1alpha1","resources":[
		{"name":"catalogsources","singularName":"catalogsource","namespaced":true,"kind":"CatalogSource","verbs":["get","patch"]},
		{"name":"clusterserviceversions","singularName":"clusterserviceversion","namespaced":true,"kind":"ClusterServiceVersion","verbs":["get"]},
		{"name":"subscriptions","singularName":"subscription","namespaced":true,"kind":"Subscription","verbs":["get","patch"]}]}`,
		"/apis/operators.coreos.com/v1": `{"kind":"APIResourceList","groupVersion":"operators.coreos.com/v1","resources":[
		{"name":"operatorgroups","singularName":"operatorgroup","namespaced":true,"kind":"OperatorGroup","verbs":["get","patch"]}]}`,
	}
	mux.HandleFunc("/apis/", func(w http.ResponseWriter, r *http.Request) {
		if body, ok := groupResources[r.URL.Path]; ok {
			api.write(w, body)
			return
		}
		api.handleObject(w, r)
	})
	mux.HandleFunc("/api/v1/", func(w http.ResponseWriter, r *http.Request) {
		api.handleObject(w, r)
	})

	api.server = httptest.NewServer(mux)
	t.Cleanup(api.server.Close)
	return api
}

// Object paths — the keys the store, the fixed responses, and the
// recorded calls share.
func namespacePath(name string) string { return "/api/v1/namespaces/" + name }

// corePath is the path of one of the catalog server's core objects:
// every core object the install touches in the catalog namespace is
// the catalog server itself, under one of its resource kinds.
func corePath(resource string) string {
	return "/api/v1/namespaces/" + catalogNamespace + "/" + resource + "/" + catalogServerName
}

func groupPath(groupVersion, namespace, resource, name string) string {
	return "/apis/" + groupVersion + "/namespaces/" + namespace + "/" + resource + "/" + name
}

func podPath() string { return corePath("pods") }

func configMapPath() string {
	return corePath("configmaps")
}

func catalogSourcePath() string {
	return groupPath("operators.coreos.com/v1alpha1", catalogNamespace, "catalogsources", catalogSourceName)
}

func subscriptionPath() string {
	return groupPath("operators.coreos.com/v1alpha1", OperatorNamespace, "subscriptions", subscriptionName)
}

func csvPath(name string) string {
	return groupPath("operators.coreos.com/v1alpha1", OperatorNamespace, "clusterserviceversions", name)
}

func deploymentPath(name string) string {
	return groupPath("apps/v1", OperatorNamespace, "deployments", name)
}

// handleObject serves one object request: applies are stored (and
// echoed), reads are served from the fixed per-case responses first
// and the applied objects second, and anything else is a 404.
func (a *fakeAPIServer) handleObject(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSuffix(r.URL.Path, "/")

	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, r.Method+" "+strings.SplitN(r.URL.RequestURI(), "?", 2)[0])

	switch r.Method {
	case http.MethodPatch:
		var obj map[string]any
		if err := json.NewDecoder(r.Body).Decode(&obj); err != nil {
			http.Error(w, fmt.Sprintf("decoding request body: %v", err), http.StatusBadRequest)
			return
		}
		a.store[key] = obj
		a.write(w, rawJSON(obj))
	case http.MethodGet:
		if fixed, ok := a.responses[key]; ok {
			a.write(w, rawJSON(fixed))
			return
		}
		if post, ok := a.postApply[key]; ok {
			if _, applied := a.store[key]; applied {
				a.write(w, rawJSON(post))
				return
			}
		}
		if stored, ok := a.store[key]; ok {
			a.write(w, rawJSON(stored))
			return
		}
		a.notFound(w, key)
	default:
		http.Error(w, "method not handled: "+r.Method, http.StatusMethodNotAllowed)
	}
}

// respond fixes the GET response for one object path.
func (a *fakeAPIServer) respond(path string, obj map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.responses[path] = obj
}

// respondAfterApply fixes the GET body one path serves once the
// install has PATCHed it, and leaves the path answering as it
// otherwise would until then. Independent of respond and respondAbsent
// on purpose: a scenario deletes the pre-existing object and then
// models what its re-creation became.
func (a *fakeAPIServer) respondAfterApply(path string, obj map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.postApply[path] = obj
}

func (a *fakeAPIServer) notFound(w http.ResponseWriter, key string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotFound)
	_, _ = fmt.Fprintf(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404,"message":%q}`, key+" not found")
}

func (a *fakeAPIServer) write(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(body))
}

func rawJSON(obj map[string]any) string {
	b, err := json.Marshal(obj)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func (a *fakeAPIServer) recordedCalls() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.calls...)
}

func (a *fakeAPIServer) stored(key string) map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	if stored, ok := a.store[key]; ok {
		return stored
	}
	return nil
}

func (a *fakeAPIServer) appliedPaths() []string {
	var paths []string
	for _, call := range a.recordedCalls() {
		if method, path, found := strings.Cut(call, " "); found && method == http.MethodPatch {
			paths = append(paths, path)
		}
	}
	return paths
}

// assembledOnce is the committed catalog's single assembly, resolved
// once so every case and assertion reads the same values a bundle
// bump would move.
var assembledOnce = mustAssemble()

var (
	committedCSVName     = assembledOnce.CSV.Name
	committedDeployments = assembledOnce.CSV.Deployments
	committedDigest      = assembledOnce.StreamSHA256
)

func mustAssemble() *catalog.Assembled {
	assembled, err := catalog.Assemble()
	if err != nil {
		panic(fmt.Sprintf("assembling the committed catalog: %v", err))
	}
	return assembled
}

// fakePod builds the catalog server pod's fixed GET body, Ready or
// not, carrying the given catalog identity in its spec (empty: none,
// the shape an older revision of this example staged).
func fakePod(ready bool, identity string) map[string]any {
	status := map[string]any{"phase": "Running"}
	if ready {
		status["conditions"] = []any{map[string]any{"type": "Ready", "status": "True"}}
	}
	container := map[string]any{"name": "catalog"}
	if identity != "" {
		container["env"] = []any{map[string]any{"name": catalogIdentityEnv, "value": identity}}
	}
	return map[string]any{
		"kind":       "Pod",
		"apiVersion": "v1",
		"metadata":   map[string]any{"name": catalogServerName, "namespace": catalogNamespace},
		"spec":       map[string]any{"containers": []any{container}},
		"status":     status,
	}
}

// fakeCatalogConfigMap builds the catalog ConfigMap's fixed GET body,
// carrying the given stream under the served key, immutable or not.
func fakeCatalogConfigMap(stream string, immutable bool) map[string]any {
	configMap := map[string]any{
		"kind":       "ConfigMap",
		"apiVersion": "v1",
		"metadata":   map[string]any{"name": catalogServerName, "namespace": catalogNamespace},
		"data":       map[string]any{catalogDataKey: stream},
	}
	if immutable {
		configMap["immutable"] = true
	}
	return configMap
}

// fakeSubscription builds the Subscription's fixed GET body, resolved
// to the named CSV (empty: not resolved yet).
func fakeSubscription(currentCSV string) map[string]any {
	sub := map[string]any{
		"kind":       "Subscription",
		"apiVersion": "operators.coreos.com/v1alpha1",
		"metadata":   map[string]any{"name": subscriptionName, "namespace": OperatorNamespace},
	}
	if currentCSV != "" {
		sub["status"] = map[string]any{"currentCSV": currentCSV}
	}
	return sub
}

// fakeCSV builds a ClusterServiceVersion's fixed GET body, with or
// without a phase.
func fakeCSV(name, phase string) map[string]any {
	csv := map[string]any{
		"kind":       "ClusterServiceVersion",
		"apiVersion": "operators.coreos.com/v1alpha1",
		"metadata":   map[string]any{"name": name, "namespace": OperatorNamespace},
	}
	if phase != "" {
		csv["status"] = map[string]any{"phase": phase}
	}
	return csv
}

// fakeDeployment builds the Deployment a converged cluster serves for
// one CSV-declared deployment: the declared pod template through
// servedRuntimeInputs — the same construction the rollout proof's
// expected side uses, so the served world and the proof's expectation
// cannot drift apart — plus a rolled-out status. Sharing the
// construction is also the fixture's blind spot: a regression inside
// servedRuntimeInputs moves the world and the expectation together
// and no install case sees it, so the construction is pinned
// separately, by TestServedRuntimeInputsCarriesExactlyTheLiveDeltas,
// and by the live converged runs (PLAN §10), which fail closed the
// moment the model diverges from what the clusters actually serve.
// The hermetic cases below mutate this typed object to stage every
// injection the proof must refuse.
func fakeDeployment(spec catalog.DeploymentSpec, rolledOut bool) *appsv1.Deployment {
	d := &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{Kind: "Deployment", APIVersion: "apps/v1"},
		ObjectMeta: metav1.ObjectMeta{Name: spec.Name, Namespace: OperatorNamespace},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{Spec: servedRuntimeInputs(&spec.Spec.Template.Spec, committedCSVName)},
		},
	}
	if rolledOut {
		d.Status = appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	}
	return d
}

// deploymentBody renders one typed Deployment as the fixed GET body
// the fake apiserver serves.
func deploymentBody(t *testing.T, d *appsv1.Deployment) map[string]any {
	t.Helper()
	encoded, err := json.Marshal(d)
	if err != nil {
		t.Fatalf("marshaling the fake deployment: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(encoded, &body); err != nil {
		t.Fatalf("unmarshaling the fake deployment: %v", err)
	}
	return body
}

// convergedWorld fixes the GET responses a fully converged cluster
// serves: the catalog ConfigMap immutable and carrying the committed
// stream, the catalog pod Ready and carrying the committed stream's
// identity, the Subscription resolved to the committed CSV, that CSV
// Succeeded, and the CSV's Deployments rolled out with the runtime
// inputs the committed CSV declares. A failure case overrides exactly
// the response its scenario breaks.
func (a *fakeAPIServer) convergedWorld(t *testing.T) {
	a.respond(configMapPath(), fakeCatalogConfigMap(assembledOnce.Stream, true))
	a.respond(podPath(), fakePod(true, committedDigest))
	a.respond(subscriptionPath(), fakeSubscription(committedCSVName))
	a.respond(csvPath(committedCSVName), fakeCSV(committedCSVName, "Succeeded"))
	for _, deployment := range committedDeployments {
		a.respond(deploymentPath(deployment.Name), deploymentBody(t, fakeDeployment(deployment, true)))
	}
}

// respondAbsent removes any fixed GET response for one object path,
// so reads answer 404 until something applies it — the shape of an
// object a scenario deleted or never had.
func (a *fakeAPIServer) respondAbsent(path string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.responses, path)
	delete(a.store, path)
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

// testBudgets are short enough for a failing wait to give up within
// the test's patience; every successful stage passes on its first
// poll, so one wait budget serves every wait.
func testBudgets() budgets {
	return budgets{preflight: 2 * time.Second, wait: 2 * time.Second}
}

// runInstall drives the install against the fake apiserver.
func runInstall(t *testing.T, api *fakeAPIServer) error {
	t.Helper()
	return install(context.Background(), Options{KubeconfigPath: writeKubeconfig(t, api.server.URL)}, testBudgets())
}

// callIndex returns the position of the first recorded call that is
// exactly want ("METHOD path"), or -1.
func callIndex(calls []string, want string) int {
	for i, call := range calls {
		if call == want {
			return i
		}
	}
	return -1
}

// lastCallIndex returns the position of the last recorded call that
// is exactly want, or -1 — for reads a wait repeats until it observes
// its condition, where the first occurrence establishes existence and
// only the last is known to have observed the condition itself.
func lastCallIndex(calls []string, want string) int {
	at := -1
	for i, call := range calls {
		if call == want {
			at = i
		}
	}
	return at
}

// TestInstallStagesTheCatalogBeforeTheInstallItResolvesAgainst is the
// install's happy path: the objects the install applied (the
// gotchas: CatalogSource in olm addressing the serving Service, the
// Subscription carrying the catalog's own package and channel) and
// the order it applied and read them in — namespaces before anything
// that lives in them, the catalog server applied and read Ready
// before the CatalogSource that addresses it, the whole install
// applied before the CSV and Deployment reads that prove it.
func TestInstallStagesTheCatalogBeforeTheInstallItResolvesAgainst(t *testing.T) {
	api := newFakeAPIServer(t)
	api.convergedWorld(t)
	if err := runInstall(t, api); err != nil {
		t.Fatalf("install: %v", err)
	}

	calls := api.recordedCalls()
	// The install's own order, applies and reads interleaved: each
	// read proves the install waited on exactly that state before the
	// step that depends on it. A read a wait repeats is matched at its
	// last occurrence — the read that observed the condition — so the
	// phase read is proven to sit between the resolution's existence
	// read and the rollout read, never moved after it.
	sequence := []struct {
		name string
		call string
		last bool
	}{
		{"the CatalogSource-image gate's read", "GET " + catalogSourcePath(), false},
		{"the binding gate's pod read", "GET " + podPath(), false},
		{"the binding gate's ConfigMap read", "GET " + configMapPath(), false},
		{"the operator namespace apply", "PATCH " + namespacePath(OperatorNamespace), false},
		{"the catalog ConfigMap apply", "PATCH " + corePath("configmaps"), false},
		{"the catalog server pod apply", "PATCH " + podPath(), false},
		{"the catalog server Ready read", "GET " + podPath(), true},
		{"the CatalogSource apply", "PATCH " + catalogSourcePath(), false},
		{"the Subscription apply", "PATCH " + subscriptionPath(), false},
		// Matched at its last occurrence: the pre-apply Subscription
		// reads (the config gate's) precede the apply by design, so
		// only the resolution wait's own final poll — the read that
		// observed currentCSV — orders after it.
		{"the Subscription resolution read", "GET " + subscriptionPath(), true},
		{"the committed CSV existence read", "GET " + csvPath(committedCSVName), false},
		{"the committed CSV phase read", "GET " + csvPath(committedCSVName), true},
		{"the committed CSV's Deployment rollout read", "GET " + deploymentPath(committedDeployments[0].Name), false},
	}
	last := -1
	for _, step := range sequence {
		at := callIndex(calls, step.call)
		if step.last {
			at = lastCallIndex(calls, step.call)
		}
		if at < 0 {
			t.Fatalf("no %s was recorded (calls = %v)", step.name, calls)
		}
		if at <= last {
			t.Errorf("the %s (call %d) did not follow the step before it (call %d) — the catalog must be staged and read Ready before the install that resolves against it, the CSV's existence and phase read before the rollout that proves them, and the install applied before the reads that prove it (calls = %v)",
				step.name, at, last, calls)
		}
		last = at
	}
	for _, deployment := range committedDeployments {
		if callIndex(calls, "GET "+deploymentPath(deployment.Name)) < 0 {
			t.Errorf("the %s Deployment the CSV declares was never waited on", deployment.Name)
		}
	}

	// The applied delivery is the bound delivery: the ConfigMap
	// immutable and carrying exactly the assembled stream, the pod's
	// spec carrying the stream's identity — the pair the binding gate
	// of the next run will read back.
	appliedConfigMap := api.stored(configMapPath())
	if appliedConfigMap == nil {
		t.Fatalf("no catalog ConfigMap stored in %s", catalogNamespace)
	}
	if appliedConfigMap["immutable"] != true {
		t.Errorf("the applied catalog ConfigMap carries immutable = %v, want true", appliedConfigMap["immutable"])
	}
	appliedData, _ := appliedConfigMap["data"].(map[string]any)
	if appliedData[catalogDataKey] != assembledOnce.Stream {
		t.Errorf("the applied catalog ConfigMap does not carry the assembled stream byte-for-byte (%d vs %d bytes)", len(fmt.Sprint(appliedData[catalogDataKey])), len(assembledOnce.Stream))
	}
	appliedPod := api.stored(podPath())
	if appliedPod == nil {
		t.Fatalf("no catalog server pod stored in %s", catalogNamespace)
	}
	if identity := storedPodIdentity(appliedPod); identity != committedDigest {
		t.Errorf("the applied catalog server pod carries the identity %q, want the assembled stream's SHA-256 %q", identity, committedDigest)
	}

	// The CatalogSource: in olm, addressing the serving Service,
	// serving committed content rather than a pulled image.
	catalogSource := api.stored(catalogSourcePath())
	if catalogSource == nil {
		t.Fatalf("no CatalogSource stored in %s", catalogNamespace)
	}
	if image, found := nested(catalogSource, "spec", "image"); found {
		t.Errorf("CatalogSource carries spec.image = %v — the catalog is served from committed manifests, not pulled", image)
	}
	if address, _ := nested(catalogSource, "spec", "address"); address != catalogAddress() {
		t.Errorf("CatalogSource address = %v, want %q", address, catalogAddress())
	}

	// The Subscription: the catalog's own package and channel, so the
	// resolution cannot drift from the committed content.
	sub := api.stored(subscriptionPath())
	if sub == nil {
		t.Fatalf("no Subscription stored in %s", OperatorNamespace)
	}
	if name, _ := nested(sub, "spec", "name"); name != catalog.Package {
		t.Errorf("Subscription package = %v, want the catalog's own %q", name, catalog.Package)
	}
	if channel, _ := nested(sub, "spec", "channel"); channel != catalog.DefaultChannel {
		t.Errorf("Subscription channel = %v, want the catalog's own %q", channel, catalog.DefaultChannel)
	}
}

// TestInstallRefusesAClusterWithoutOLM proves the preflight: a cluster
// without the olm layer fails in seconds with the reason, and nothing
// at all is applied to it.
func TestInstallRefusesAClusterWithoutOLM(t *testing.T) {
	api := newFakeAPIServer(t)
	api.serveOLM = false
	err := runInstall(t, api)
	if err == nil {
		t.Fatal("install on a cluster without OLM: unexpected success")
	}
	if !strings.Contains(err.Error(), operatorsAPI) || !strings.Contains(err.Error(), "full profile") {
		t.Errorf("the refusal does not name the missing API and the remedy: %v", err)
	}
	if applied := api.appliedPaths(); len(applied) != 0 {
		t.Errorf("a refused preflight still applied objects: %v", applied)
	}
}

// TestInstallFailsWhenTheCatalogServerNeverBecomesReady proves the
// staging gate: a catalog the cluster cannot serve stops the install
// before anything that resolves against it is applied.
func TestInstallFailsWhenTheCatalogServerNeverBecomesReady(t *testing.T) {
	api := newFakeAPIServer(t)
	api.convergedWorld(t)
	api.respond(podPath(), fakePod(false, committedDigest))
	err := runInstall(t, api)
	if err == nil {
		t.Fatal("install with a never-Ready catalog server: unexpected success")
	}
	if !strings.Contains(err.Error(), "catalog server pod") || !strings.Contains(err.Error(), "did not become Ready") {
		t.Errorf("the refusal does not name the catalog server wait: %v", err)
	}
	for _, path := range []string{
		catalogSourcePath(),
		groupPath("operators.coreos.com/v1", OperatorNamespace, "operatorgroups", operatorGroupName),
		subscriptionPath(),
	} {
		if callIndex(api.recordedCalls(), "PATCH "+path) >= 0 {
			t.Errorf("the install applied %s past a catalog that never served — the install must resolve against a serving catalog", path)
		}
	}
}

// TestInstallFailsWhenTheSubscriptionNeverResolves proves the
// resolution wait: a Subscription OLM never resolves fails the install
// naming the Subscription.
func TestInstallFailsWhenTheSubscriptionNeverResolves(t *testing.T) {
	api := newFakeAPIServer(t)
	api.convergedWorld(t)
	api.respond(subscriptionPath(), fakeSubscription(""))
	err := runInstall(t, api)
	if err == nil {
		t.Fatal("install with a never-resolving Subscription: unexpected success")
	}
	if !strings.Contains(err.Error(), subscriptionName) || !strings.Contains(err.Error(), "did not resolve") {
		t.Errorf("the refusal does not name the Subscription resolution: %v", err)
	}
}

// TestInstallRefusesACSVTheCommittedCatalogDoesNotPublish is the
// reused-cluster regression: a Subscription that resolved a
// different, already-Succeeded CSV — with the committed pin's own
// Deployment sitting rolled out beside it — must fail the install
// naming both names, not succeed from objects the committed content
// never named.
func TestInstallRefusesACSVTheCommittedCatalogDoesNotPublish(t *testing.T) {
	const impostor = "strimzi-cluster-operator.v0.0.1-leftover"
	api := newFakeAPIServer(t)
	api.convergedWorld(t)
	api.respond(subscriptionPath(), fakeSubscription(impostor))
	api.respond(csvPath(impostor), fakeCSV(impostor, "Succeeded"))
	err := runInstall(t, api)
	if err == nil {
		t.Fatal("install against a Subscription resolved to another CSV: unexpected success")
	}
	for _, want := range []string{impostor, committedCSVName} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %s: %v", want, err)
		}
	}
	if !strings.Contains(err.Error(), "did not resolve the CSV the committed catalog publishes") {
		t.Errorf("the refusal does not name the resolution wait: %v", err)
	}
}

// TestInstallFailsWhenTheCSVNeverSucceeds proves the phase wait: a CSV
// that never reaches Succeeded fails the install naming the CSV.
func TestInstallFailsWhenTheCSVNeverSucceeds(t *testing.T) {
	api := newFakeAPIServer(t)
	api.convergedWorld(t)
	api.respond(csvPath(committedCSVName), fakeCSV(committedCSVName, ""))
	err := runInstall(t, api)
	if err == nil {
		t.Fatal("install with a never-Succeeding CSV: unexpected success")
	}
	if !strings.Contains(err.Error(), committedCSVName) || !strings.Contains(err.Error(), "did not reach phase Succeeded") {
		t.Errorf("the refusal does not name the CSV and its phase: %v", err)
	}
}

// TestInstallFailsWhenTheDeploymentNeverRollsOut proves the rollout
// wait: a CSV that succeeds while its Deployment never converges fails
// the install naming the Deployment.
func TestInstallFailsWhenTheDeploymentNeverRollsOut(t *testing.T) {
	api := newFakeAPIServer(t)
	api.convergedWorld(t)
	for _, deployment := range committedDeployments {
		api.respond(deploymentPath(deployment.Name), deploymentBody(t, fakeDeployment(deployment, false)))
	}
	err := runInstall(t, api)
	if err == nil {
		t.Fatal("install with a never-rolling-out Deployment: unexpected success")
	}
	if !strings.Contains(err.Error(), committedDeployments[0].Name) || !strings.Contains(err.Error(), "did not roll out") {
		t.Errorf("the refusal does not name the Deployment rollout: %v", err)
	}
}

// TestInstallRefusesACatalogServerItCannotBind is the binding gate's
// regression matrix: a reused catalog
// server the run cannot verifiably bind to the bytes it assembled is
// refused with the delete-and-recreate remedy, before anything is
// applied. The first case is the same-version respin shape — catalog
// bytes changed while the
// CSV name, the Deployment name, and every wait's observable state
// stayed those of the committed pin: a Ready server, a resolved
// Subscription, a Succeeded CSV, and a rolled-out Deployment all
// agree with the old install, and the gate is the only thing that
// refuses it. Every refusal must leave the cluster untouched.
func TestInstallRefusesACatalogServerItCannotBind(t *testing.T) {
	const foreignDigest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const foreignStream = "the catalog bytes of a same-version respin"
	cases := []struct {
		name string
		pod  map[string]any // nil: the pod is absent
		cm   map[string]any // nil: the ConfigMap is absent
		want string
	}{
		{
			name: "a pod staged from respin bytes over an immutable ConfigMap of respin bytes — the names every wait checks unchanged",
			pod:  fakePod(true, foreignDigest),
			cm:   fakeCatalogConfigMap(foreignStream, true),
			want: foreignDigest,
		},
		{
			name: "a pod with no identity beside a mutable ConfigMap — the delivery an older shape staged",
			pod:  fakePod(true, ""),
			cm:   fakeCatalogConfigMap(assembledOnce.Stream, false),
			want: "no " + catalogIdentityEnv + " identity",
		},
		{
			name: "a pod with no identity and no ConfigMap",
			pod:  fakePod(true, ""),
			cm:   nil,
			want: "no " + catalogIdentityEnv + " identity",
		},
		{
			name: "a bound pod whose ConfigMap carries different bytes",
			pod:  fakePod(true, committedDigest),
			cm:   fakeCatalogConfigMap(foreignStream, true),
			want: "different catalog bytes",
		},
		{
			name: "a bound pod whose ConfigMap is mutable",
			pod:  fakePod(true, committedDigest),
			cm:   fakeCatalogConfigMap(assembledOnce.Stream, false),
			want: "is mutable",
		},
		{
			name: "a bound pod whose ConfigMap is gone",
			pod:  fakePod(true, committedDigest),
			cm:   nil,
			want: "is gone",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPIServer(t)
			api.convergedWorld(t)
			if tc.pod != nil {
				api.respond(podPath(), tc.pod)
			} else {
				api.respondAbsent(podPath())
			}
			if tc.cm != nil {
				api.respond(configMapPath(), tc.cm)
			} else {
				api.respondAbsent(configMapPath())
			}
			err := runInstall(t, api)
			if err == nil {
				t.Fatal("install against a catalog server it cannot bind: unexpected success")
			}
			for _, want := range []string{tc.want, "delete-and-recreate"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal does not name %q: %v", want, err)
				}
			}
			if applied := api.appliedPaths(); len(applied) != 0 {
				t.Errorf("a refused binding still applied objects: %v — the gate must fail closed before the first apply", applied)
			}
		})
	}
}

// TestInstallConvergesADeletedCatalogServerPod is the missing-pod
// recovery: the catalog server pod alone was deleted while its
// matching immutable ConfigMap remains, so the binding is still
// verifiable from the ConfigMap's bytes. The gate passes, the run
// re-applies the pod — which the fake reports Ready once applied,
// what a real cluster does once the server passes its probe — and the
// install converges over the surviving OLM objects: the Subscription
// stays resolved, the CSV Succeeded, the Deployment rolled out. The
// regression it pins: a deleted pod beside a verifiable ConfigMap
// must converge the delivery, not refuse it.
func TestInstallConvergesADeletedCatalogServerPod(t *testing.T) {
	api := newFakeAPIServer(t)
	api.convergedWorld(t)
	api.respondAbsent(podPath())
	api.respondAfterApply(podPath(), fakePod(true, committedDigest))
	if err := runInstall(t, api); err != nil {
		t.Fatalf("install with a deleted catalog server pod: %v", err)
	}
	calls := api.recordedCalls()
	podRead, podApply := callIndex(calls, "GET "+podPath()), callIndex(calls, "PATCH "+podPath())
	if podApply < 0 {
		t.Fatal("the catalog server pod was never re-applied — a matching binding must converge the delivery, not refuse it")
	}
	if podRead < 0 || podRead > podApply {
		t.Errorf("the gate's pod read (call %d) did not precede the pod re-apply (call %d) — the gate must observe the pod absent before the run recreates it (calls = %v)", podRead, podApply, calls)
	}
}

// TestInstallRefusesASurvivingInstallWhoseCatalogIsGone is the
// both-absent regression: a cluster whose catalog server pod and
// ConfigMap were both deleted while the install they staged survives —
// Subscription resolved to the committed CSV, that CSV Succeeded, its
// Deployment rolled out — must be refused before any apply. Every
// later wait is already satisfied by the old objects on names alone,
// so without the surviving-install read this world is a false
// success: the run would stage a fresh catalog beside the old install
// and report it converged. The pod's post-apply response models the
// re-created server becoming Ready, so that false success is real and
// not an artifact of the fake's missing status — with the
// surviving-install read compiled out, this exact world installs
// successfully.
func TestInstallRefusesASurvivingInstallWhoseCatalogIsGone(t *testing.T) {
	cases := []struct {
		name string
		// dropSubscription: the Subscription is deleted too — the
		// half-cleaned cluster whose only survivor is the CSV.
		dropSubscription bool
		want             string
	}{
		{
			name: "the Subscription survives, resolved to the committed CSV — every later wait already satisfied",
			want: subscriptionName,
		},
		{
			name:             "only the committed CSV survives — the Subscription was cleaned too",
			dropSubscription: true,
			want:             committedCSVName,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPIServer(t)
			api.convergedWorld(t)
			api.respondAbsent(podPath())
			api.respondAbsent(configMapPath())
			api.respondAfterApply(podPath(), fakePod(true, committedDigest))
			if tc.dropSubscription {
				api.respondAbsent(subscriptionPath())
			}
			err := runInstall(t, api)
			if err == nil {
				t.Fatal("install with a surviving install whose catalog is gone: unexpected success")
			}
			for _, want := range []string{tc.want, "delete-and-recreate"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal does not name %q: %v", want, err)
				}
			}
			if applied := api.appliedPaths(); len(applied) != 0 {
				t.Errorf("a refused binding still applied objects: %v — the gate must fail closed before the first apply", applied)
			}
		})
	}
}

// TestInstallRefusesARetainedCatalogSourceImage is the security
// round's regression: a reused cluster whose catalog pair binds and
// whose Subscription carries no config, but whose live CatalogSource
// carries a retained spec.image, is refused before any apply. The
// example renders no image — it serves committed bytes through its own
// pod and points spec.address at it — so a server-side apply keeps
// whatever image another manager left, and the pinned OLM selects its
// image reconciler for any nonempty value: it runs its own registry
// pod from that image, unpinned by this repo, and deletes catalog pods
// by the olm.catalogSource label the example's serving pod carries.
// The refusal reports the object and the field, never the image value
// — another manager's content — so the regression stages a benign
// foreign image and asserts its value appears nowhere. An empty value
// passes: it selects the address reconciler and changes nothing.
func TestInstallRefusesARetainedCatalogSourceImage(t *testing.T) {
	const benignImage = "quay.io/qa/benign-retained-catalog@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	cases := []struct {
		name    string
		image   string
		refused bool
	}{
		{
			name:    "a foreign image the example never pinned",
			image:   benignImage,
			refused: true,
		},
		{
			name:  "an empty image value — inert, the address reconciler serves",
			image: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPIServer(t)
			api.convergedWorld(t)
			api.respond(catalogSourcePath(), map[string]any{
				"kind":       "CatalogSource",
				"apiVersion": "operators.coreos.com/v1alpha1",
				"metadata":   map[string]any{"name": catalogSourceName, "namespace": catalogNamespace},
				"spec":       map[string]any{"image": tc.image},
			})
			err := runInstall(t, api)
			if !tc.refused {
				if err != nil {
					t.Fatalf("install with an empty retained image value: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("install with a retained CatalogSource image: unexpected success")
			}
			for _, want := range []string{
				"spec.image",
				catalogNamespace + "/" + catalogSourceName,
				"registry pod",
				"remove it in place",
			} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal does not name %q: %v", want, err)
				}
			}
			if strings.Contains(err.Error(), benignImage) {
				t.Errorf("the refusal echoes the image value (%q) — the image is another manager's, never this run's to report: %v", benignImage, err)
			}
			if applied := api.appliedPaths(); len(applied) != 0 {
				t.Errorf("a refused image still applied objects: %v — the gate must fail closed before the first apply", applied)
			}
		})
	}
}

// TestInstallRefusesARetainedSubscriptionConfig is the security
// round's regression: a reused cluster whose catalog pair binds — every
// wait's observable state converged — but whose live Subscription
// carries a retained spec.config is refused before any apply. The
// config is the one field that bypasses every pin the waits check: OLM
// injects it into the operator Deployment, replacing the CSV's env
// values by name, and a server-side apply owns exactly the fields its
// render carries, so the field survives every re-apply. The refusal
// reports the object and the field, never the config's contents —
// which are another manager's and may carry credential-bearing values —
// so the regression stages a benign override and asserts its content
// appears nowhere in the refusal. An empty stanza is refused like a
// filled one: the field's presence is another manager's, whatever it
// carries.
func TestInstallRefusesARetainedSubscriptionConfig(t *testing.T) {
	const benignName = "QA_BENIGN_RETAINED_CONFIG_ENV"
	const benignValue = "qa-benign-retained-config-value"
	cases := []struct {
		name   string
		config map[string]any
	}{
		{
			name:   "a filled config carrying a benign env override",
			config: map[string]any{"env": []any{map[string]any{"name": benignName, "value": benignValue}}},
		},
		{
			name:   "an empty config stanza — the presence is the field",
			config: map[string]any{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPIServer(t)
			api.convergedWorld(t)
			sub := fakeSubscription(committedCSVName)
			sub["spec"] = map[string]any{"config": tc.config}
			api.respond(subscriptionPath(), sub)
			err := runInstall(t, api)
			if err == nil {
				t.Fatal("install with a retained Subscription config: unexpected success")
			}
			for _, want := range []string{
				"spec.config",
				OperatorNamespace + "/" + subscriptionName,
				"replacing the CSV's env values by name",
				"remove it in place",
			} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal does not name %q: %v", want, err)
				}
			}
			for _, forbidden := range []string{benignName, benignValue} {
				if strings.Contains(err.Error(), forbidden) {
					t.Errorf("the refusal echoes the override's contents (%q) — the config is another manager's, never this run's to report: %v", forbidden, err)
				}
			}
			if applied := api.appliedPaths(); len(applied) != 0 {
				t.Errorf("a refused config still applied objects: %v — the gate must fail closed before the first apply", applied)
			}
		})
	}
}

// TestInstallRefusesADeploymentCarryingAnInjectedEnv is the
// removal-window regression the retained-config gate alone cannot
// cover: a Subscription config applied earlier and then removed leaves
// the operator Deployment OLM rendered from it behind — the gate
// passes (the field is gone), every name-keyed wait is satisfied, and
// only the rollout's runtime-input proof refuses the Deployment still
// carrying the injection. A rollout-only wait would report this
// cluster converged while the operator ran an image the committed
// catalog never vouched for. The injected value is another manager's
// content: the refusal names the env, never its value, and carries the
// in-place remedy.
func TestInstallRefusesADeploymentCarryingAnInjectedEnv(t *testing.T) {
	const injectedName = "QA_INJECTED_OVERRIDE_ENV"
	const injectedValue = "qa-injected-override-value"
	const replacedMapValue = "4.3.2=quay.io/example/kafka:unpinned"
	cases := []struct {
		name        string
		injectedEnv string
		inject      func(container *corev1.Container)
	}{
		{
			name:        "an env the committed CSV does not declare",
			injectedEnv: injectedName,
			inject: func(container *corev1.Container) {
				container.Env = append(container.Env, corev1.EnvVar{Name: injectedName, Value: injectedValue})
			},
		},
		{
			name:        "a replaced image map — the pin bypass the CSV's own name never shows",
			injectedEnv: "STRIMZI_KAFKA_IMAGES",
			inject: func(container *corev1.Container) {
				for i := range container.Env {
					if container.Env[i].Name == "STRIMZI_KAFKA_IMAGES" {
						container.Env[i].Value = replacedMapValue
					}
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPIServer(t)
			api.convergedWorld(t)
			deployment := committedDeployments[0]
			d := fakeDeployment(deployment, true)
			container := &d.Spec.Template.Spec.Containers[0]
			tc.inject(container)
			api.respond(deploymentPath(deployment.Name), deploymentBody(t, d))
			err := runInstall(t, api)
			if err == nil {
				t.Fatal("install with an injected operator env: unexpected success")
			}
			for _, want := range []string{
				deployment.Name,
				"did not roll out with the committed CSV's runtime inputs",
				deployment.Spec.Template.Spec.Containers[0].Name,
				tc.injectedEnv,
				"remove it in place",
			} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal does not name %q: %v", want, err)
				}
			}
			for _, forbidden := range []string{injectedValue, replacedMapValue} {
				if strings.Contains(err.Error(), forbidden) {
					t.Errorf("the refusal echoes the injected value (%q) — a value on a live object is another manager's content: %v", forbidden, err)
				}
			}
		})
	}
}

// TestInstallRefusesADeploymentCarryingAForeignImage is the security
// round's image regression: a rolled-out operator Deployment whose
// container image differs from the committed CSV's declaration — and
// from nothing else — is refused by the rollout wait alone. An
// image-only drift leaves every name-keyed wait and every other
// compared field unchanged, so without the image comparison a cluster
// whose operator was swapped for other code would report converged.
// The refusal names the container and the field, never the image
// value, and carries the in-place remedy.
func TestInstallRefusesADeploymentCarryingAForeignImage(t *testing.T) {
	const foreignImage = "quay.io/qa/foreign-operator@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	api := newFakeAPIServer(t)
	api.convergedWorld(t)
	deployment := committedDeployments[0]
	d := fakeDeployment(deployment, true)
	d.Spec.Template.Spec.Containers[0].Image = foreignImage
	api.respond(deploymentPath(deployment.Name), deploymentBody(t, d))
	err := runInstall(t, api)
	if err == nil {
		t.Fatal("install with a foreign operator image: unexpected success")
	}
	for _, want := range []string{
		deployment.Name,
		"did not roll out with the committed CSV's runtime inputs",
		deployment.Spec.Template.Spec.Containers[0].Name,
		"different image",
		"remove it in place",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), foreignImage) {
		t.Errorf("the refusal echoes the foreign image (%q) — a value on a live object is another manager's content: %v", foreignImage, err)
	}
}

// TestInstallRefusesADeploymentCarryingInjectedRuntimeInputs is the
// removal-window regression for the fields beside env: the pinned OLM
// injects a Subscription config's envFrom sources, volumes, and volume
// mounts into the operator Deployment independently of its env (read
// from the pinned OLM v0.46.0's initializer), so an injection left on
// the Deployment after the config was removed — or put there directly
// — changes what the operator reads and mounts without touching any
// env, image map, or Deployment image the CSV names: a volume replaces
// the operator's mounted inputs whole. No spec.config exists anywhere
// in this world, the rollout is complete, and the env matches the
// declaration exactly, so only the runtime-input proof refuses it. The
// refusal names the field and the entry's name, never the injected
// contents, and carries the in-place remedy.
func TestInstallRefusesADeploymentCarryingInjectedRuntimeInputs(t *testing.T) {
	const envFromConfigMap = "qa-injected-envfrom-configmap"
	const envFromPrefix = "QA_INJECTED_PREFIX_"
	const injectedVolume = "qa-injected-volume"
	const injectedVolumeSecret = "qa-injected-volume-secret"
	const foreignConfigMap = "qa-foreign-configmap"
	const redirectedMountPath = "/qa/redirected/mount"
	// The mount regression redirects the path of a declared mount: a
	// mount naming a volume the pod spec does not declare is a
	// Deployment the real apiserver refuses, and the staged world must
	// stay a valid rolled-out Deployment so only the mount comparison
	// can refuse it.
	declaredMounts := committedDeployments[0].Spec.Template.Spec.Containers[0].VolumeMounts
	if len(declaredMounts) == 0 {
		t.Fatalf("the committed CSV's operator container declares no volume mount to redirect")
	}
	declaredMount := declaredMounts[0]
	cases := []struct {
		name      string
		field     string // the field the refusal names
		entry     string // the entry's name the refusal reports
		forbidden string // injected content the refusal must not echo
		inject    func(t *testing.T, d *appsv1.Deployment)
	}{
		{
			name:      "an envFrom source the committed CSV does not declare",
			field:     "envFrom source",
			entry:     "configMap " + envFromConfigMap,
			forbidden: envFromPrefix,
			inject: func(_ *testing.T, d *appsv1.Deployment) {
				container := &d.Spec.Template.Spec.Containers[0]
				container.EnvFrom = append(container.EnvFrom, corev1.EnvFromSource{
					Prefix:       envFromPrefix,
					ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: envFromConfigMap}},
				})
			},
		},
		{
			name:      "a volume the committed CSV does not declare — content mounted into the operator's pod",
			field:     "volume",
			entry:     injectedVolume,
			forbidden: injectedVolumeSecret,
			inject: func(_ *testing.T, d *appsv1.Deployment) {
				d.Spec.Template.Spec.Volumes = append(d.Spec.Template.Spec.Volumes, corev1.Volume{
					Name: injectedVolume,
					VolumeSource: corev1.VolumeSource{
						Secret: &corev1.SecretVolumeSource{SecretName: injectedVolumeSecret},
					},
				})
			},
		},
		{
			name:      "a replaced volume — the operator's mounted inputs swapped under the declared name",
			field:     "volume",
			entry:     "co-config-volume",
			forbidden: foreignConfigMap,
			inject: func(t *testing.T, d *appsv1.Deployment) {
				replaced := false
				for i := range d.Spec.Template.Spec.Volumes {
					if d.Spec.Template.Spec.Volumes[i].ConfigMap != nil {
						d.Spec.Template.Spec.Volumes[i].ConfigMap = &corev1.ConfigMapVolumeSource{
							LocalObjectReference: corev1.LocalObjectReference{Name: foreignConfigMap},
						}
						replaced = true
					}
				}
				if !replaced {
					t.Fatalf("the committed CSV's deployment declares no configMap-sourced volume to replace")
				}
			},
		},
		{
			name:      "a declared mount's path replaced — the operator's inputs mounted where the declaration does not say",
			field:     "volume mount",
			entry:     declaredMount.Name,
			forbidden: redirectedMountPath,
			inject: func(t *testing.T, d *appsv1.Deployment) {
				container := &d.Spec.Template.Spec.Containers[0]
				for i := range container.VolumeMounts {
					if container.VolumeMounts[i].Name == declaredMount.Name {
						container.VolumeMounts[i].MountPath = redirectedMountPath
						return
					}
				}
				t.Fatalf("the committed CSV's operator container declares no %s mount to redirect", declaredMount.Name)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPIServer(t)
			api.convergedWorld(t)
			deployment := committedDeployments[0]
			d := fakeDeployment(deployment, true)
			tc.inject(t, d)
			api.respond(deploymentPath(deployment.Name), deploymentBody(t, d))
			err := runInstall(t, api)
			if err == nil {
				t.Fatal("install with an injected runtime input: unexpected success")
			}
			for _, want := range []string{
				deployment.Name,
				"did not roll out with the committed CSV's runtime inputs",
				deployment.Spec.Template.Spec.Containers[0].Name,
				tc.field,
				tc.entry,
				"remove it in place",
			} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal does not name %q: %v", want, err)
				}
			}
			if strings.Contains(err.Error(), tc.forbidden) {
				t.Errorf("the refusal echoes the injected contents (%q) — a value on a live object is another manager's content: %v", tc.forbidden, err)
			}
		})
	}
}

// TestServedRuntimeInputsCarriesExactlyTheLiveDeltas pins the rollout
// proof's expected-side construction independently of the hermetic
// world: fakeDeployment builds that world through servedRuntimeInputs
// itself, so a regression inside the construction — a dropped or
// misvalued default, a misplaced OLM env addition — moves the world
// and the expectation together and no install case sees it. This
// assertion builds the expectation separately from the declaration —
// before the construction runs, so a construction that mutated the
// declaration cannot drag the expectation along — as direct typed
// edits, and demands the construction's output equal it: OLM's
// OPERATOR_CONDITION_NAME entry appended after every regular
// container's own env, an omitted env fieldRef's apiVersion defaulted
// to v1, a configMap volume's defaultMode defaulted to 420, and a
// projected serviceAccountToken's expirationSeconds defaulted to 3600
// — the deltas the live clusters' operator Deployments carry over the
// committed CSV's declaration (read from both live Deployments, PLAN
// §10). Nothing else may differ: the construction's remaining
// authority is the live converged run, which fails closed on any
// divergence this assertion misses.
func TestServedRuntimeInputsCarriesExactlyTheLiveDeltas(t *testing.T) {
	for _, deployment := range committedDeployments {
		declared := deployment.Spec.Template.Spec

		// The expectation, written independently of the construction
		// and before it runs — a construction that mutated the
		// declaration would otherwise move the expectation with it —
		// and naming OLM's env by the literal the live Deployment
		// carries, so a rename of the shared constant fails here
		// instead of moving both sides together: the declaration plus
		// the four live deltas, as direct typed edits.
		want := declared.DeepCopy()
		for i := range want.Containers {
			want.Containers[i].Env = append(want.Containers[i].Env,
				corev1.EnvVar{Name: "OPERATOR_CONDITION_NAME", Value: committedCSVName})
		}
		for _, containers := range [][]corev1.Container{want.Containers, want.InitContainers} {
			for i := range containers {
				for j := range containers[i].Env {
					if from := containers[i].Env[j].ValueFrom; from != nil && from.FieldRef != nil && from.FieldRef.APIVersion == "" {
						from.FieldRef.APIVersion = "v1"
					}
				}
			}
		}
		for i := range want.Volumes {
			if cm := want.Volumes[i].ConfigMap; cm != nil && cm.DefaultMode == nil {
				mode := int32(420)
				cm.DefaultMode = &mode
			}
			if projected := want.Volumes[i].Projected; projected != nil {
				for j := range projected.Sources {
					if token := projected.Sources[j].ServiceAccountToken; token != nil && token.ExpirationSeconds == nil {
						expiration := int64(3600)
						token.ExpirationSeconds = &expiration
					}
				}
			}
		}
		served := servedRuntimeInputs(&declared, committedCSVName)
		if !apiequality.Semantic.DeepEqual(served, *want) {
			t.Errorf("%s: the expected runtime inputs are not the declaration plus the live deltas — got %+v, want %+v (OLM's %s env appended after regular containers' own entries, omitted env fieldRef apiVersions defaulted to v1, configMap volume defaultMode 420, projected serviceAccountToken expirationSeconds 3600)",
				deployment.Name, served, *want, operatorConditionEnv)
		}
	}
}

// TestInstallProceedsOnAFreshCluster pins the both-absent pass side:
// with no catalog objects and no surviving OLM state, the gate's
// surviving-install reads find nothing and the install proceeds — the
// fresh path. The fake reports the applied catalog pod Ready once it
// is applied, so the install drives through staging and the install
// applies, up to the resolution wait — the boundary of what the fake
// models, since OLM's controllers, not the apiserver, write
// status.currentCSV, and a fresh Subscription never resolves on it.
func TestInstallProceedsOnAFreshCluster(t *testing.T) {
	api := newFakeAPIServer(t)
	api.respondAfterApply(podPath(), fakePod(true, committedDigest))
	err := runInstall(t, api)
	if err == nil {
		t.Fatal("install on a fresh cluster: unexpected success — the fake models the apiserver, not OLM's resolution")
	}
	if !strings.Contains(err.Error(), "did not resolve") {
		t.Fatalf("the install did not reach the resolution wait (the gate refused instead): %v", err)
	}

	calls := api.recordedCalls()
	firstApply := -1
	for i, call := range calls {
		if strings.HasPrefix(call, "PATCH ") && (firstApply < 0 || i < firstApply) {
			firstApply = i
		}
	}
	if firstApply < 0 {
		t.Fatal("the fresh install applied nothing")
	}
	// The gate's reads, including the surviving-install reads, all
	// before the first apply.
	for _, read := range []string{
		"GET " + catalogSourcePath(),
		"GET " + podPath(),
		"GET " + configMapPath(),
		"GET " + subscriptionPath(),
		"GET " + csvPath(committedCSVName),
	} {
		at := callIndex(calls, read)
		if at < 0 {
			t.Fatalf("the gate never read %s (calls = %v)", read, calls)
		}
		if at >= firstApply {
			t.Errorf("the gate's read %s (call %d) did not precede the first apply (call %d) — the surviving-install check must run before anything is applied", read, at, firstApply)
		}
	}
	// The fresh install applies everything it owns.
	for _, path := range []string{
		namespacePath(OperatorNamespace),
		namespacePath(catalogNamespace),
		corePath("configmaps"),
		corePath("services"),
		podPath(),
		catalogSourcePath(),
		groupPath("operators.coreos.com/v1", OperatorNamespace, "operatorgroups", operatorGroupName),
		subscriptionPath(),
	} {
		if callIndex(calls, "PATCH "+path) < 0 {
			t.Errorf("the fresh install never applied %s (calls = %v)", path, calls)
		}
	}
}

// nested reads one string field, for the assertions over stored
// objects.
func nested(obj map[string]any, fields ...string) (string, bool) {
	var current any = obj
	for _, field := range fields {
		m, ok := current.(map[string]any)
		if !ok {
			return "", false
		}
		current, ok = m[field]
		if !ok {
			return "", false
		}
	}
	s, ok := current.(string)
	return s, ok
}

// storedPodIdentity reads the catalog identity out of a stored (applied)
// pod's spec, through the same typed shape the install reads back.
func storedPodIdentity(stored map[string]any) string {
	wire, err := json.Marshal(stored)
	if err != nil {
		return ""
	}
	var pod corev1.Pod
	if err := json.Unmarshal(wire, &pod); err != nil {
		return ""
	}
	return catalogIdentity(&pod)
}
