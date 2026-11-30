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

	"github.com/guzalv/kind-ocp/examples/strimzi/catalog"
)

// fakeAPIServer is an in-memory apiserver carrying the API surface the
// install touches, plus the actors the install depends on. Every actor
// advances inside the request handlers, so the install's polls drive
// the world forward exactly as they would against the real OLM
// controllers.
type fakeAPIServer struct {
	server *httptest.Server

	mu    sync.Mutex
	store map[string]*fakeObject // object path → object
	calls []string               // "METHOD path" of every object request, in order

	// serveOLM lists operators.coreos.com in discovery; clearing it
	// models a cluster without the olm layer.
	serveOLM bool
	// catalogPodReady marks the catalog server pod Ready once applied;
	// clearing it models a catalog the cluster cannot serve.
	catalogPodReady bool
	// resolveSubscription advances OLM's resolution once the
	// Subscription is applied: status.currentCSV is set to the name of
	// the CSV the committed catalog actually publishes (read from the
	// catalog package, so a bundle bump moves the fake with it) and
	// that CSV is installed with no phase yet.
	resolveSubscription bool
	// csvSucceeds advances the CSV to phase Succeeded once it exists.
	csvSucceeds bool
	// deploymentRollsOut creates the CSV's Deployment with a complete
	// rollout once the CSV succeeds; clearing it models an operator
	// whose Deployment never converges.
	deploymentRollsOut bool
}

// fakeObject is one stored object plus the status mutations the actors
// have already applied to it, so each advances exactly once.
type fakeObject struct {
	obj     map[string]any
	phase   bool // the CSV's phase was set
	current bool // the Subscription's currentCSV was set
	ready   bool // the pod's Ready condition was set
}

func newFakeAPIServer(t *testing.T) *fakeAPIServer {
	t.Helper()
	api := &fakeAPIServer{
		store:               map[string]*fakeObject{},
		serveOLM:            true,
		catalogPodReady:     true,
		resolveSubscription: true,
		csvSucceeds:         true,
		deploymentRollsOut:  true,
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

// committedCSVName and committedDeployments are the CSV name and
// Deployment names the committed catalog publishes, resolved once so
// every actor and assertion reads the same values a bundle bump would
// move.
var (
	committedCSVName     = mustValidatedCSV().Name
	committedDeployments = mustValidatedCSV().Deployments
)

func mustValidatedCSV() *catalog.Validated {
	validated, err := catalog.ValidatedCSV()
	if err != nil {
		panic(fmt.Sprintf("reading the committed catalog's CSV: %v", err))
	}
	return validated
}

// handleObject serves one object request against the store, advancing
// the simulated world first: the actors move inside the reads the
// install's waits issue, so a poll that observes a precondition also
// causes its consequence — the shape a real reconcile loop has.
func (a *fakeAPIServer) handleObject(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSuffix(r.URL.Path, "/")

	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, r.Method+" "+strings.SplitN(r.URL.RequestURI(), "?", 2)[0])

	podKey := "/api/v1/namespaces/" + catalogNamespace + "/pods/" + catalogServerName
	if a.catalogPodReady {
		if stored, ok := a.store[podKey]; ok && !stored.ready {
			stored.ready = true
			stored.obj["status"] = map[string]any{
				"phase":      "Running",
				"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
			}
		}
	}
	subKey := "/apis/operators.coreos.com/v1alpha1/namespaces/" + OperatorNamespace + "/subscriptions/" + subscriptionName
	if a.resolveSubscription {
		if stored, ok := a.store[subKey]; ok && !stored.current {
			stored.current = true
			status, _ := stored.obj["status"].(map[string]any)
			if status == nil {
				status = map[string]any{}
				stored.obj["status"] = status
			}
			status["currentCSV"] = committedCSVName
			a.store[csvKey()] = &fakeObject{obj: map[string]any{
				"apiVersion": "operators.coreos.com/v1alpha1",
				"kind":       "ClusterServiceVersion",
				"metadata":   map[string]any{"name": committedCSVName, "namespace": OperatorNamespace},
			}}
		}
	}
	if a.csvSucceeds {
		if stored, ok := a.store[csvKey()]; ok && !stored.phase {
			stored.phase = true
			stored.obj["status"] = map[string]any{"phase": "Succeeded"}
			if a.deploymentRollsOut {
				for _, deployment := range committedDeployments {
					a.store[deploymentKey(deployment)] = &fakeObject{obj: map[string]any{
						"apiVersion": "apps/v1",
						"kind":       "Deployment",
						"metadata":   map[string]any{"name": deployment, "namespace": OperatorNamespace},
						"status":     map[string]any{"updatedReplicas": 1, "availableReplicas": 1, "replicas": 1},
					}}
				}
			}
		}
	}

	switch r.Method {
	case http.MethodPatch:
		var obj map[string]any
		if err := json.NewDecoder(r.Body).Decode(&obj); err != nil {
			http.Error(w, fmt.Sprintf("decoding request body: %v", err), http.StatusBadRequest)
			return
		}
		if _, exists := a.store[key]; !exists {
			a.store[key] = &fakeObject{obj: obj}
		} else {
			a.store[key].obj = obj
		}
		a.write(w, rawJSON(obj))
	case http.MethodGet:
		if stored, ok := a.store[key]; ok {
			a.write(w, rawJSON(stored.obj))
			return
		}
		a.notFound(w, key)
	default:
		http.Error(w, "method not handled: "+r.Method, http.StatusMethodNotAllowed)
	}
}

func csvKey() string {
	return "/apis/operators.coreos.com/v1alpha1/namespaces/" + OperatorNamespace + "/clusterserviceversions/" + committedCSVName
}

func deploymentKey(name string) string {
	return "/apis/apps/v1/namespaces/" + OperatorNamespace + "/deployments/" + name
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
		return stored.obj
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
// the test's patience; every successful stage advances on its first
// poll.
func testBudgets() budgets {
	return budgets{
		preflight:     5 * time.Second,
		catalogServer: 5 * time.Second,
		csvResolve:    5 * time.Second,
		csvSucceeded:  5 * time.Second,
		rollout:       5 * time.Second,
	}
}

// runInstall drives the install against the fake apiserver with the
// given budgets.
func runInstall(t *testing.T, api *fakeAPIServer, b budgets) error {
	t.Helper()
	return install(context.Background(), Options{KubeconfigPath: writeKubeconfig(t, api.server.URL)}, b)
}

// callAt returns the index of the first recorded call whose path ends
// in the given suffix, or -1.
func callAt(calls []string, suffix string) int {
	for i, call := range calls {
		if strings.HasSuffix(call, " "+suffix) {
			return i
		}
	}
	return -1
}

// TestInstallStagesTheCatalogBeforeTheInstallItResolvesAgainst is the
// install's happy path, asserting the objects the install applied (the
// gotchas: CatalogSource in olm addressing the serving Service, the
// Subscription carrying the catalog's own package and channel) and the
// ordering the gotchas need: the namespaces before anything that lives
// in them, the catalog server before the CatalogSource that addresses
// it, and the whole install before the CSV and Deployment waits.
func TestInstallStagesTheCatalogBeforeTheInstallItResolvesAgainst(t *testing.T) {
	api := newFakeAPIServer(t)
	if err := runInstall(t, api, testBudgets()); err != nil {
		t.Fatalf("install: %v", err)
	}

	calls := api.recordedCalls()
	namespaceAt := callAt(calls, "/api/v1/namespaces/"+OperatorNamespace)
	configMapAt := callAt(calls, "/api/v1/namespaces/"+catalogNamespace+"/configmaps/"+catalogServerName)
	podAt := callAt(calls, "/api/v1/namespaces/"+catalogNamespace+"/pods/"+catalogServerName)
	catalogAt := callAt(calls, "/apis/operators.coreos.com/v1alpha1/namespaces/"+catalogNamespace+"/catalogsources/"+catalogSourceName)
	subscriptionAt := callAt(calls, "/apis/operators.coreos.com/v1alpha1/namespaces/"+OperatorNamespace+"/subscriptions/"+subscriptionName)
	for name, at := range map[string]int{
		"the operator namespace apply": namespaceAt,
		"the catalog ConfigMap apply":  configMapAt,
		"the catalog server pod apply": podAt,
		"the CatalogSource apply":      catalogAt,
		"the Subscription apply":       subscriptionAt,
	} {
		if at < 0 {
			t.Fatalf("no %s was recorded (calls = %v)", name, calls)
		}
	}
	if namespaceAt >= configMapAt || configMapAt >= catalogAt || podAt >= catalogAt || catalogAt >= subscriptionAt {
		t.Errorf("ordering violated: namespace %d, configmap %d, pod %d, catalog source %d, subscription %d — the catalog must be staged and Ready before the install that resolves against it",
			namespaceAt, configMapAt, podAt, catalogAt, subscriptionAt)
	}

	// The CatalogSource: in olm, addressing the serving Service,
	// serving committed content rather than a pulled image.
	catalogSource := api.stored("/apis/operators.coreos.com/v1alpha1/namespaces/" + catalogNamespace + "/catalogsources/" + catalogSourceName)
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
	sub := api.stored("/apis/operators.coreos.com/v1alpha1/namespaces/" + OperatorNamespace + "/subscriptions/" + subscriptionName)
	if sub == nil {
		t.Fatalf("no Subscription stored in %s", OperatorNamespace)
	}
	if name, _ := nested(sub, "spec", "name"); name != catalog.Package {
		t.Errorf("Subscription package = %v, want the catalog's own %q", name, catalog.Package)
	}
	if channel, _ := nested(sub, "spec", "channel"); channel != catalog.DefaultChannel {
		t.Errorf("Subscription channel = %v, want the catalog's own %q", channel, catalog.DefaultChannel)
	}

	// The resolution waited on exactly the CSV the catalog publishes
	// and the rollout on exactly the Deployments the CSV declares —
	// both derived from the committed content, not hardcoded names.
	if api.stored(csvKey()) == nil {
		t.Fatalf("the %s CSV the Subscription resolved was never read", committedCSVName)
	}
	for _, deployment := range committedDeployments {
		if api.stored(deploymentKey(deployment)) == nil {
			t.Errorf("the %s Deployment the CSV declares was never waited on", deployment)
		}
	}
}

// TestInstallRefusesAClusterWithoutOLM proves the preflight: a cluster
// without the olm layer fails in seconds with the reason, and nothing
// at all is applied to it.
func TestInstallRefusesAClusterWithoutOLM(t *testing.T) {
	api := newFakeAPIServer(t)
	api.serveOLM = false
	err := runInstall(t, api, testBudgets())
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
	api.catalogPodReady = false
	err := runInstall(t, api, testBudgets())
	if err == nil {
		t.Fatal("install with a never-Ready catalog server: unexpected success")
	}
	if !strings.Contains(err.Error(), "catalog server pod") || !strings.Contains(err.Error(), "did not become Ready") {
		t.Errorf("the refusal does not name the catalog server wait: %v", err)
	}
	for _, suffix := range []string{
		"/catalogsources/" + catalogSourceName,
		"/subscriptions/" + subscriptionName,
		"/operatorgroups/" + operatorGroupName,
	} {
		if callAt(api.recordedCalls(), suffix) >= 0 {
			t.Errorf("the install applied %s past a catalog that never served — the install must resolve against a serving catalog", suffix)
		}
	}
}

// TestInstallFailsWhenTheSubscriptionNeverResolves proves the
// resolution wait: a Subscription OLM never resolves fails the install
// naming the Subscription.
func TestInstallFailsWhenTheSubscriptionNeverResolves(t *testing.T) {
	api := newFakeAPIServer(t)
	api.resolveSubscription = false
	err := runInstall(t, api, testBudgets())
	if err == nil {
		t.Fatal("install with a never-resolving Subscription: unexpected success")
	}
	if !strings.Contains(err.Error(), subscriptionName) || !strings.Contains(err.Error(), "did not resolve") {
		t.Errorf("the refusal does not name the Subscription resolution: %v", err)
	}
}

// TestInstallFailsWhenTheCSVNeverSucceeds proves the phase wait: a CSV
// that never reaches Succeeded fails the install naming the CSV.
func TestInstallFailsWhenTheCSVNeverSucceeds(t *testing.T) {
	api := newFakeAPIServer(t)
	api.csvSucceeds = false
	err := runInstall(t, api, testBudgets())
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
	api.deploymentRollsOut = false
	err := runInstall(t, api, testBudgets())
	if err == nil {
		t.Fatal("install with a never-rolling-out Deployment: unexpected success")
	}
	if !strings.Contains(err.Error(), committedDeployments[0]) || !strings.Contains(err.Error(), "did not roll out") {
		t.Errorf("the refusal does not name the Deployment rollout: %v", err)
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
