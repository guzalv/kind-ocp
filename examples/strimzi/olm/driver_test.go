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

	corev1 "k8s.io/api/core/v1"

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

	// serveOLM lists operators.coreos.com in discovery; clearing it
	// models a cluster without the olm layer.
	serveOLM bool
}

func newFakeAPIServer(t *testing.T) *fakeAPIServer {
	t.Helper()
	api := &fakeAPIServer{
		store:     map[string]map[string]any{},
		responses: map[string]map[string]any{},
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

func corePath(namespace, resource, name string) string {
	return "/api/v1/namespaces/" + namespace + "/" + resource + "/" + name
}

func groupPath(groupVersion, namespace, resource, name string) string {
	return "/apis/" + groupVersion + "/namespaces/" + namespace + "/" + resource + "/" + name
}

func podPath() string { return corePath(catalogNamespace, "pods", catalogServerName) }

func configMapPath() string {
	return corePath(catalogNamespace, "configmaps", catalogServerName)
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

// fakeDeployment builds a Deployment's fixed GET body, rolled out or
// stuck at zero updated replicas.
func fakeDeployment(name string, rolledOut bool) map[string]any {
	status := map[string]any{"replicas": 1, "updatedReplicas": 0, "availableReplicas": 0}
	if rolledOut {
		status = map[string]any{"replicas": 1, "updatedReplicas": 1, "availableReplicas": 1}
	}
	return map[string]any{
		"kind":       "Deployment",
		"apiVersion": "apps/v1",
		"metadata":   map[string]any{"name": name, "namespace": OperatorNamespace},
		"status":     status,
	}
}

// convergedWorld fixes the GET responses a fully converged cluster
// serves: the catalog ConfigMap immutable and carrying the committed
// stream, the catalog pod Ready and carrying the committed stream's
// identity, the Subscription resolved to the committed CSV, that CSV
// Succeeded, and the CSV's Deployments rolled out. A failure case
// overrides exactly the response its scenario breaks.
func (a *fakeAPIServer) convergedWorld() {
	a.respond(configMapPath(), fakeCatalogConfigMap(assembledOnce.Stream, true))
	a.respond(podPath(), fakePod(true, committedDigest))
	a.respond(subscriptionPath(), fakeSubscription(committedCSVName))
	a.respond(csvPath(committedCSVName), fakeCSV(committedCSVName, "Succeeded"))
	for _, deployment := range committedDeployments {
		a.respond(deploymentPath(deployment), fakeDeployment(deployment, true))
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
	api.convergedWorld()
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
		{"the binding gate's pod read", "GET " + podPath(), false},
		{"the binding gate's ConfigMap read", "GET " + configMapPath(), false},
		{"the operator namespace apply", "PATCH " + namespacePath(OperatorNamespace), false},
		{"the catalog ConfigMap apply", "PATCH " + corePath(catalogNamespace, "configmaps", catalogServerName), false},
		{"the catalog server pod apply", "PATCH " + podPath(), false},
		{"the catalog server Ready read", "GET " + podPath(), true},
		{"the CatalogSource apply", "PATCH " + catalogSourcePath(), false},
		{"the Subscription apply", "PATCH " + subscriptionPath(), false},
		{"the Subscription resolution read", "GET " + subscriptionPath(), false},
		{"the committed CSV existence read", "GET " + csvPath(committedCSVName), false},
		{"the committed CSV phase read", "GET " + csvPath(committedCSVName), true},
		{"the committed CSV's Deployment rollout read", "GET " + deploymentPath(committedDeployments[0]), false},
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
		if callIndex(calls, "GET "+deploymentPath(deployment)) < 0 {
			t.Errorf("the %s Deployment the CSV declares was never waited on", deployment)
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
	api.convergedWorld()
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
	api.convergedWorld()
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
	api.convergedWorld()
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
	api.convergedWorld()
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
	api.convergedWorld()
	for _, deployment := range committedDeployments {
		api.respond(deploymentPath(deployment), fakeDeployment(deployment, false))
	}
	err := runInstall(t, api)
	if err == nil {
		t.Fatal("install with a never-rolling-out Deployment: unexpected success")
	}
	if !strings.Contains(err.Error(), committedDeployments[0]) || !strings.Contains(err.Error(), "did not roll out") {
		t.Errorf("the refusal does not name the Deployment rollout: %v", err)
	}
}

// TestInstallRefusesACatalogServerItCannotBind is the binding gate's
// regression matrix (security round, 2026-11-30): a reused catalog
// server the run cannot verifiably bind to the bytes it assembled is
// refused with the delete-and-recreate remedy, before anything is
// applied. The first case is the finding's exact shape — a
// same-version bundle respin whose catalog bytes changed while the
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
			api.convergedWorld()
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

// TestInstallPassesTheBindingGateOnAMatchingWorld proves the gate's
// pass side is exactly the verifiable binding: a pod whose identity
// matches and an immutable ConfigMap carrying the same bytes let the
// install proceed (here it then dies at the catalog server's Ready
// wait — the pod response models a deleted pod, and the fake
// apiserver serves no status for the applied one — which proves the
// gate itself passed and the pod was re-applied).
func TestInstallPassesTheBindingGateOnAMatchingWorld(t *testing.T) {
	api := newFakeAPIServer(t)
	api.convergedWorld()
	api.respondAbsent(podPath())
	err := runInstall(t, api)
	if err == nil {
		t.Fatal("install with a deleted catalog server pod: unexpected success")
	}
	if !strings.Contains(err.Error(), "did not become Ready") {
		t.Fatalf("the install did not reach the catalog server wait (the gate refused instead): %v", err)
	}
	if callIndex(api.recordedCalls(), "PATCH "+podPath()) < 0 {
		t.Error("the catalog server pod was never re-applied — a matching binding must converge the delivery, not refuse it")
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
