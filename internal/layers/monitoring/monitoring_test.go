package monitoring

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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"

	"github.com/stackrox/kind-ocp/internal/kube"
	"github.com/stackrox/kind-ocp/internal/layers/monitoring/catalog"
	"github.com/stackrox/kind-ocp/internal/layers/monitoring/monitoringpins"
	"github.com/stackrox/kind-ocp/layers"
)

// fakeAPIServer is an in-memory apiserver carrying the API surface the
// layer touches. It records every object request in order, stores
// every apply, and serves the fixed GET responses the test sets per
// case: each wait observes exactly the state its case declares, so a
// wait that passes proves the install read the state it needed, and a
// wait that fails proves it refused to accept anything else. The
// Prometheus HTTP API answers through the apiserver's service-proxy
// path with fixed bodies, the same path the live proof reads.
type fakeAPIServer struct {
	server *httptest.Server

	mu             sync.Mutex
	store          map[string]map[string]any // object path → applied object
	responses      map[string]any            // object path or proxy path → fixed GET body
	queryResponses map[string]string         // promql → the query API's fixed answer
	calls          []string                  // "METHOD path" of every object request, in order
	serveOLM       bool                      // lists operators.coreos.com in discovery when set
	patchCount     int
	createCount    int

	// podAnswers is the fake's kubelet for the boundary probe: what
	// a created probe pod does — the exit code its dial container
	// terminates with (the exporter's verdict) and the termination
	// message the kubelet's FallbackToLogsOnError leaves, the probe's
	// log tail. Registered by the fixture or a case under the pod's
	// generateName prefix; a created pod with no registered answer
	// never finishes, which is itself a case (the probe's wait is
	// load-bearing).
	podAnswers map[string]podAnswer

	// generatedPodCreates holds every generated-name pod create the
	// fake received, the bodies exactly as posted: the probe's
	// cleanup deletes the pod from the store, so the create is kept
	// here for the pod-shape assertions.
	generatedPodCreates []map[string]any

	// failPatches answers one object path's PATCH requests with a
	// failure status, staging an apply failure at a chosen point.
	failPatches map[string]int
}

// podAnswer is one created probe pod's simulated execution.
type podAnswer struct {
	exitCode int
	message  string
	// noResult lands the pod finished with no termination result for
	// the dial container — the broken-status shape the probe's read
	// must refuse.
	noResult bool
}

// answerProbePod registers what a created boundary probe pod does
// once it runs: its dial container terminates with the exit code (the
// exporter's verdict, zero only over a held boundary) and leaves the
// message its log would.
func (a *fakeAPIServer) answerProbePod(exitCode int, message string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.podAnswers[boundaryProbeGenerateName] = podAnswer{exitCode: exitCode, message: message}
}

// finishProbePodWithoutResult registers a created probe pod that
// lands in a terminal phase whose status carries no termination
// result for the dial container.
func (a *fakeAPIServer) finishProbePodWithoutResult() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.podAnswers[boundaryProbeGenerateName] = podAnswer{noResult: true}
}

// clearProbePodAnswer unregisters the probe pod's answer: a created
// pod with no registered answer never finishes, which is itself a
// case (the probe's wait is load-bearing).
func (a *fakeAPIServer) clearProbePodAnswer() {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.podAnswers, boundaryProbeGenerateName)
}

// failPatch makes every PATCH to one object path fail with the given
// status, staging an apply failure at a chosen point in the install.
func (a *fakeAPIServer) failPatch(path string, status int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.failPatches[path] = status
}

func newFakeAPIServer(t *testing.T) *fakeAPIServer {
	t.Helper()
	api := &fakeAPIServer{
		store:          map[string]map[string]any{},
		responses:      map[string]any{},
		queryResponses: map[string]string{},
		podAnswers:     map[string]podAnswer{},
		failPatches:    map[string]int{},
		serveOLM:       true,
	}
	mux := http.NewServeMux()

	mux.HandleFunc("/api", func(w http.ResponseWriter, _ *http.Request) {
		api.write(w, `{"kind":"APIVersions","versions":["v1"],
		"serverAddressByClientCIDRs":[{"clientCIDR":"0.0.0.0/0","serverAddress":"127.0.0.1"}]}`)
	})
	mux.HandleFunc("/apis", func(w http.ResponseWriter, _ *http.Request) {
		groups := `{"name":"apps","versions":[{"groupVersion":"apps/v1","version":"v1"}],"preferredVersion":{"groupVersion":"apps/v1","version":"v1"}},
		{"name":"rbac.authorization.k8s.io","versions":[{"groupVersion":"rbac.authorization.k8s.io/v1","version":"v1"}],"preferredVersion":{"groupVersion":"rbac.authorization.k8s.io/v1","version":"v1"}},
		{"name":"networking.k8s.io","versions":[{"groupVersion":"networking.k8s.io/v1","version":"v1"}],"preferredVersion":{"groupVersion":"networking.k8s.io/v1","version":"v1"}},
		{"name":"monitoring.coreos.com","versions":[{"groupVersion":"monitoring.coreos.com/v1","version":"v1"}],"preferredVersion":{"groupVersion":"monitoring.coreos.com/v1","version":"v1"}}`
		if api.serveOLM {
			groups += `,{"name":"operators.coreos.com","versions":[{"groupVersion":"operators.coreos.com/v1alpha1","version":"v1alpha1"},{"groupVersion":"operators.coreos.com/v1","version":"v1"}],"preferredVersion":{"groupVersion":"operators.coreos.com/v1alpha1","version":"v1alpha1"}}`
		}
		api.write(w, `{"kind":"APIGroupList","apiVersion":"v1","groups":[`+groups+`]}`)
	})
	mux.HandleFunc("/api/v1", func(w http.ResponseWriter, _ *http.Request) {
		api.write(w, `{"kind":"APIResourceList","groupVersion":"v1","resources":[
		{"name":"namespaces","singularName":"namespace","namespaced":false,"kind":"Namespace","verbs":["get","patch"]},
		{"name":"configmaps","singularName":"configmap","namespaced":true,"kind":"ConfigMap","verbs":["get","patch"]},
		{"name":"pods","singularName":"pod","namespaced":true,"kind":"Pod","verbs":["get","list","patch","create","delete"]},
		{"name":"services","singularName":"service","namespaced":true,"kind":"Service","verbs":["get","patch"]},
		{"name":"serviceaccounts","singularName":"serviceaccount","namespaced":true,"kind":"ServiceAccount","verbs":["get","patch"]}]}`)
	})
	groupResources := map[string]string{
		"/apis/apps/v1": `{"kind":"APIResourceList","groupVersion":"apps/v1","resources":[
		{"name":"deployments","singularName":"deployment","namespaced":true,"kind":"Deployment","verbs":["get","patch"]}]}`,
		"/apis/rbac.authorization.k8s.io/v1": `{"kind":"APIResourceList","groupVersion":"rbac.authorization.k8s.io/v1","resources":[
		{"name":"roles","singularName":"role","namespaced":true,"kind":"Role","verbs":["get","patch"]},
		{"name":"rolebindings","singularName":"rolebinding","namespaced":true,"kind":"RoleBinding","verbs":["get","patch"]}]}`,
		"/apis/networking.k8s.io/v1": `{"kind":"APIResourceList","groupVersion":"networking.k8s.io/v1","resources":[
		{"name":"networkpolicies","singularName":"networkpolicy","namespaced":true,"kind":"NetworkPolicy","verbs":["get","patch"]}]}`,
		"/apis/monitoring.coreos.com/v1": `{"kind":"APIResourceList","groupVersion":"monitoring.coreos.com/v1","resources":[
		{"name":"prometheuses","singularName":"prometheus","namespaced":true,"kind":"Prometheus","verbs":["get","patch"]},
		{"name":"servicemonitors","singularName":"servicemonitor","namespaced":true,"kind":"ServiceMonitor","verbs":["get","patch"]},
		{"name":"prometheusrules","singularName":"prometheusrule","namespaced":true,"kind":"PrometheusRule","verbs":["get","patch"]}]}`,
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
		// The service proxy path the proof reads: fixed bodies only.
		if strings.Contains(r.URL.Path, "/services/") && strings.Contains(r.URL.Path, "/proxy/") {
			api.handleProxy(w, r)
			return
		}
		api.handleObject(w, r)
	})

	api.server = httptest.NewServer(mux)
	t.Cleanup(api.server.Close)
	return api
}

// Object paths — the keys the store, the fixed responses, and the
// recorded calls share.
func corePath(namespace, resource, name string) string {
	return "/api/v1/namespaces/" + namespace + "/" + resource + "/" + name
}

func groupPath(groupVersion, namespace, resource, name string) string {
	return "/apis/" + groupVersion + "/namespaces/" + namespace + "/" + resource + "/" + name
}

func podPath() string       { return corePath(catalogNamespace, "pods", catalogServerName) }
func configMapPath() string { return corePath(catalogNamespace, "configmaps", catalogServerName) }
func catalogSourcePath() string {
	return groupPath("operators.coreos.com/v1alpha1", catalogNamespace, "catalogsources", catalogSourceName)
}
func subscriptionPath() string {
	return groupPath("operators.coreos.com/v1alpha1", proofNamespace, "subscriptions", subscriptionName)
}
func csvPath(name string) string {
	return groupPath("operators.coreos.com/v1alpha1", proofNamespace, "clusterserviceversions", name)
}
func operatorDeploymentPath() string {
	return groupPath("apps/v1", proofNamespace, "deployments", "prometheus-operator")
}
func prometheusPath() string {
	return groupPath("monitoring.coreos.com/v1", proofNamespace, "prometheuses", prometheusName)
}
func exporterDeploymentPath() string {
	return groupPath("apps/v1", exporterNamespace, "deployments", exporterName)
}

// networkPolicyPath is the ingress boundary's object path.
func networkPolicyPath() string {
	return groupPath("networking.k8s.io/v1", proofNamespace, "networkpolicies", ingressBoundaryName)
}

// boundaryProbePath is one boundary probe pod's object path.
func boundaryProbePath(name string) string {
	return corePath(exporterNamespace, "pods", name)
}

// createdProbePod returns the probe pod a run created, the body
// exactly as the run posted it (the cleanup's delete removes the pod
// from the store, so the create is kept aside).
func (a *fakeAPIServer) createdProbePod(t *testing.T) map[string]any {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.generatedPodCreates) == 0 {
		t.Fatal("no created boundary probe pod")
	}
	return a.generatedPodCreates[len(a.generatedPodCreates)-1]
}

// proxyPath is the apiserver's service-proxy path for one Prometheus
// API path — the URL client-go's ProxyGet builds.
func proxyPath(apiPath string) string {
	return "/api/v1/namespaces/" + proofNamespace + "/services/http:" + prometheusOperatedService + ":" + prometheusOperatedPortName + "/proxy" + apiPath
}

// handleObject serves one object request: applies are stored (and
// echoed) — unless a case staged the path's PATCH to fail — creates
// are stored under their own name with a UID the cleanup's
// preconditions read (a generateName create gets a name the fake
// completes, the apiserver's own server-side completion), deletes
// remove the stored object and any fixed GET response for the path
// (the apiserver 404s a deleted object, and a fixed response would
// keep serving it), reads are served from the fixed per-case
// responses first and the applied objects second, and anything else
// is a 404.
func (a *fakeAPIServer) handleObject(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSuffix(r.URL.Path, "/")

	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, r.Method+" "+strings.SplitN(r.URL.RequestURI(), "?", 2)[0])

	switch r.Method {
	case http.MethodPatch:
		if status, ok := a.failPatches[key]; ok {
			http.Error(w, "the staged PATCH failure for "+key, status)
			return
		}
		var obj map[string]any
		if err := json.NewDecoder(r.Body).Decode(&obj); err != nil {
			http.Error(w, fmt.Sprintf("decoding request body: %v", err), http.StatusBadRequest)
			return
		}
		a.store[key] = obj
		a.patchCount++
		a.write(w, rawJSON(obj))
	case http.MethodPost:
		var obj map[string]any
		if err := json.NewDecoder(r.Body).Decode(&obj); err != nil {
			http.Error(w, fmt.Sprintf("decoding request body: %v", err), http.StatusBadRequest)
			return
		}
		a.createCount++
		meta, _ := obj["metadata"].(map[string]any)
		if meta == nil {
			http.Error(w, "create without metadata", http.StatusBadRequest)
			return
		}
		name, _ := meta["name"].(string)
		generateName, _ := meta["generateName"].(string)
		if name == "" && generateName != "" {
			name = fmt.Sprintf("%s%d", generateName, a.createCount)
			meta["name"] = name
		}
		if name == "" {
			http.Error(w, "create without a metadata.name", http.StatusBadRequest)
			return
		}
		uid := fmt.Sprintf("fake-uid-%d", a.createCount)
		meta["uid"] = uid
		meta["resourceVersion"] = "1"
		objPath := key + "/" + name
		a.store[objPath] = obj
		// The fake's kubelet: a created pod whose generateName has a
		// registered answer executes it — the dial container
		// terminating with the registered exit code, which lands the
		// pod Succeeded or Failed the way the kubelet derives the
		// phase from the exit, and leaving the message its log would.
		if strings.HasSuffix(key, "/pods") && generateName != "" {
			a.generatedPodCreates = append(a.generatedPodCreates, obj)
			if answer, ok := a.podAnswers[generateName]; ok {
				phase, reason := "Failed", "Error"
				if answer.exitCode == 0 {
					phase, reason = "Succeeded", "Completed"
				}
				status := map[string]any{"phase": phase}
				if !answer.noResult {
					status["containerStatuses"] = []any{map[string]any{
						"name": boundaryProbeContainer,
						"state": map[string]any{"terminated": map[string]any{
							"exitCode": answer.exitCode,
							"reason":   reason,
							"message":  answer.message,
						}},
					}}
				}
				a.responses[objPath] = map[string]any{
					"apiVersion": "v1", "kind": "Pod",
					"metadata": map[string]any{
						"name": name, "namespace": meta["namespace"], "uid": uid,
					},
					"status": status,
				}
			}
		}
		a.write(w, rawJSON(obj))
	case http.MethodDelete:
		delete(a.store, key)
		// The apiserver answers 404 for a deleted object; a case's
		// fixed GET response must not outlive the delete — nor the
		// executed pod's answer.
		delete(a.responses, key)
		a.write(w, `{"kind":"Status","apiVersion":"v1","status":"Success"}`)
	case http.MethodGet:
		if fixed, ok := a.responses[key]; ok {
			a.writeAny(w, fixed)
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

// handleProxy serves the service-proxy reads the proof makes, from
// the fixed per-case responses. The query API answers per promql
// expression — the proof asks distinct questions and each must see
// exactly its own answer.
func (a *fakeAPIServer) handleProxy(w http.ResponseWriter, r *http.Request) {
	apiPath := r.URL.Path[strings.Index(r.URL.Path, "/proxy")+len("/proxy"):]
	a.mu.Lock()
	defer a.mu.Unlock()
	if apiPath == "/api/v1/query" {
		if body, ok := a.queryResponses[r.URL.Query().Get("query")]; ok {
			a.write(w, body)
			return
		}
		http.Error(w, "no fixed answer for the query", http.StatusServiceUnavailable)
		return
	}
	if fixed, ok := a.responses[proxyPath(apiPath)]; ok {
		a.writeAny(w, fixed)
		return
	}
	http.Error(w, "no fixed proxy response", http.StatusServiceUnavailable)
}

// respondQuery fixes the query API's answer for one promql
// expression.
func (a *fakeAPIServer) respondQuery(query, body string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.queryResponses[query] = body
}

// respond fixes the GET response for one object or proxy path.
func (a *fakeAPIServer) respond(path string, body any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.responses[path] = body
}

// unrespond drops one fixed GET response, staging that object's
// absence over the converged world.
func (a *fakeAPIServer) unrespond(path string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.responses, path)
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

func (a *fakeAPIServer) writeAny(w http.ResponseWriter, body any) {
	switch v := body.(type) {
	case string:
		a.write(w, v)
	default:
		a.write(w, rawJSON(v.(map[string]any)))
	}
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

func (a *fakeAPIServer) appliedCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.patchCount
}

// client builds the layer's client against the fake apiserver, the
// same redirect-refusing construction Apply uses. The JSON content
// type is set the way RESTConfig sets it for real kubeconfigs: the
// clientset's default protobuf negotiation would put request bodies
// on a wire format the fake does not speak.
func (a *fakeAPIServer) client(t *testing.T) *kube.Client {
	t.Helper()
	cfg := &rest.Config{Host: a.server.URL, ContentType: "application/json"}
	client, err := kube.NewNoRedirectClientFromConfig(cfg)
	if err != nil {
		t.Fatalf("building the fake client: %v", err)
	}
	return client
}

// kubeconfig writes a kubeconfig the public Verify can load, pointing
// at the fake apiserver: mode 0600 in the test's own private
// temporary directory, the shape RESTConfig's private-file check
// accepts, so the Verify unit cases run the whole path — the
// kubeconfig load and client construction included.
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
		t.Fatalf("writing the fake kubeconfig: %v", err)
	}
	return path
}

// assembledOnce is the committed catalog's single assembly, resolved
// once so every case and assertion reads the same values a bundle
// bump would move.
var assembledOnce = mustAssemble()

var (
	committedCSVName     = assembledOnce.CSV.Name
	committedDigest      = assembledOnce.StreamSHA256
	committedDeployments = assembledOnce.CSV.Deployments
)

func mustAssemble() *catalog.Assembled {
	assembled, err := catalog.Assemble()
	if err != nil {
		panic(fmt.Sprintf("assembling the committed catalog: %v", err))
	}
	return assembled
}

// fakePod builds the catalog server pod's fixed GET body, Ready,
// carrying the given catalog identity in its spec (empty: none, the
// shape an older revision of this layer staged) and the render's one
// container under its name with the pinned image. The labels are the
// render's pod labels — what the catalog Service's selector matches.
func fakePod(identity string) map[string]any {
	status := map[string]any{"phase": "Running", "conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}
	container := map[string]any{"name": catalogContainerName, "image": monitoringpins.CatalogServerImage}
	if identity != "" {
		container["env"] = []any{map[string]any{"name": catalogIdentityEnv, "value": identity}}
	}
	labels := map[string]any{}
	for key, value := range catalogPodLabels() {
		labels[key] = value
	}
	return map[string]any{
		"kind":       "Pod",
		"apiVersion": "v1",
		"metadata":   map[string]any{"name": catalogServerName, "namespace": catalogNamespace, "labels": labels},
		"spec":       map[string]any{"containers": []any{container}},
		"status":     status,
	}
}

// fakeCatalogSource builds the CatalogSource's fixed GET body: the
// address-only shape the render applies, no image — the layer serves
// its own catalog.
func fakeCatalogSource() map[string]any {
	return map[string]any{
		"kind":       "CatalogSource",
		"apiVersion": "operators.coreos.com/v1alpha1",
		"metadata":   map[string]any{"name": catalogSourceName, "namespace": catalogNamespace},
		"spec":       map[string]any{"sourceType": "grpc", "address": catalogAddress()},
	}
}

// fakeCatalogService builds the catalog Service's fixed GET body:
// the render's routing fields as the apiserver serves them — the
// defaulted ClusterIP type and TCP protocol, the catalog port, and
// the numeric targetPort the render pins to the same number — plus
// the selector that routes the address's connections to the serving
// pod.
func fakeCatalogService() map[string]any {
	return map[string]any{
		"kind":       "Service",
		"apiVersion": "v1",
		"metadata":   map[string]any{"name": catalogServerName, "namespace": catalogNamespace},
		"spec": map[string]any{
			"type":     "ClusterIP",
			"selector": map[string]any{"app": catalogServerName},
			"ports":    []any{map[string]any{"name": "grpc", "protocol": "TCP", "port": catalogPort, "targetPort": catalogPort}},
		},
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
		"metadata":   map[string]any{"name": subscriptionName, "namespace": proofNamespace},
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
		"metadata":   map[string]any{"name": name, "namespace": proofNamespace},
	}
	if phase != "" {
		csv["status"] = map[string]any{"phase": phase}
	}
	return csv
}

// fakeDeployment builds the Deployment a converged cluster serves for
// the CSV-declared deployment: the declared pod template through
// servedRuntimeInputs — the same construction the rollout proof's
// expected side uses, so the served world and the proof's expectation
// cannot drift apart — plus a rolled-out status. Sharing the
// construction is also the fixture's blind spot: a regression inside
// servedRuntimeInputs moves the world and the expectation together
// and no install case sees it, so the model is what the live
// rehearsal observed (PLAN §11 records it), and the live converged
// runs fail closed the moment the model diverges from what the
// clusters actually serve. The hermetic cases below mutate this typed
// object to stage every injection the proof must refuse.
func fakeDeployment(spec catalog.DeploymentSpec, rolledOut bool) *appsv1.Deployment {
	d := &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{Kind: "Deployment", APIVersion: "apps/v1"},
		ObjectMeta: metav1.ObjectMeta{Name: spec.Name, Namespace: proofNamespace},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{Spec: servedRuntimeInputs(&spec.Spec.Template.Spec, committedCSVName)},
		},
	}
	if rolledOut {
		d.Status = appsv1.DeploymentStatus{
			Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1,
			Conditions: []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue}},
		}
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

// fakePrometheus builds the Prometheus CR's fixed GET body, with the
// pinned image, the rendered input scope (the namespace selectors
// naming the proof namespace alone and the fs-access denial), and the
// Available condition when set. The scope fields use the render's own
// selector construction — the same shared model Verify compares
// against — so the shape is pinned independently by the render test's
// hand-written expectation, the same compensation the Deployment
// fixture's shared runtime-inputs model carries.
func fakePrometheus(available bool) map[string]any {
	prom := map[string]any{
		"kind":       "Prometheus",
		"apiVersion": "monitoring.coreos.com/v1",
		"metadata":   map[string]any{"name": prometheusName, "namespace": proofNamespace},
		"spec": map[string]any{
			"image":                           monitoringpins.PrometheusImage,
			"nodeSelector":                    map[string]any{controlPlaneNodeRoleLabel: ""},
			"serviceMonitorNamespaceSelector": namespaceNameSelector(proofNamespace),
			"ruleNamespaceSelector":           namespaceNameSelector(proofNamespace),
			"arbitraryFSAccessThroughSMs":     map[string]any{"deny": true},
		},
	}
	if available {
		prom["status"] = map[string]any{"conditions": []any{
			map[string]any{"type": "Available", "status": "True"},
			map[string]any{"type": "Reconciled", "status": "True"},
		}}
	}
	return prom
}

// upVector builds the Prometheus query API's answer for one query:
// either the single up=1 sample the proof wants, the single up=0
// sample a failed scrape reports, or no samples at all.
func upVector(samples ...[2]string) string {
	result := make([]any, 0, len(samples))
	for _, sample := range samples {
		result = append(result, map[string]any{
			"metric": map[string]any{
				"__name__":  sample[0],
				"namespace": exporterNamespace,
				"service":   exporterName,
			},
			"value": []any{float64(1796000000), sample[1]},
		})
	}
	return rawJSON(map[string]any{
		"status": "success",
		"data":   map[string]any{"resultType": "vector", "result": result},
	})
}

// rulesBody builds the Prometheus rules API's answer.
func rulesBody(groups ...string) string {
	var docs []any
	for _, group := range groups {
		docs = append(docs, map[string]any{
			"name":  group,
			"rules": []any{map[string]any{"name": recordedMetricName}},
		})
	}
	return rawJSON(map[string]any{
		"status": "success",
		"data":   map[string]any{"groups": docs},
	})
}

// convergedWorld fixes the GET responses a fully converged cluster
// serves: the catalog ConfigMap immutable and carrying the committed
// stream, the catalog pod Ready and carrying the committed stream's
// identity, the catalog Service selecting it on the catalog port, the
// CatalogSource the render applies (address only), the Subscription
// resolved to the committed CSV, that CSV Succeeded, the operator
// Deployment rolled out with the committed runtime inputs, the stored
// scrape Role and RoleBinding exactly the layer's shape, the
// Prometheus instance Available, the ingress boundary as the layer
// renders it, the boundary probe pod answering as a held boundary
// does, and the proof's proxy answers. A failure case overrides
// exactly the response its scenario breaks.
func (a *fakeAPIServer) convergedWorld(t *testing.T) {
	a.respond(configMapPath(), fakeCatalogConfigMap(assembledOnce.Stream, true))
	a.respond(podPath(), fakePod(committedDigest))
	a.respond(corePath(catalogNamespace, "services", catalogServerName), fakeCatalogService())
	a.respond(catalogSourcePath(), fakeCatalogSource())
	a.respond(subscriptionPath(), fakeSubscription(committedCSVName))
	a.respond(csvPath(committedCSVName), fakeCSV(committedCSVName, "Succeeded"))
	a.respond(operatorDeploymentPath(), deploymentBody(t, fakeDeployment(committedDeployments[0], true)))
	roleBody, roleErr := runtime.DefaultUnstructuredConverter.ToUnstructured(proofRole())
	bindingBody, bindingErr := runtime.DefaultUnstructuredConverter.ToUnstructured(proofRoleBinding())
	if roleErr != nil || bindingErr != nil {
		t.Fatalf("converting the scrape RBAC: %v, %v", roleErr, bindingErr)
	}
	a.respond(groupPath("rbac.authorization.k8s.io/v1", exporterNamespace, "roles", proofRoleName), roleBody)
	a.respond(groupPath("rbac.authorization.k8s.io/v1", exporterNamespace, "rolebindings", proofRoleName), bindingBody)
	a.respond(prometheusPath(), fakePrometheus(true))
	a.respond(networkPolicyPath(), fakeNetworkPolicy())
	a.answerProbePod(0,
		"control connected "+boundaryControlAddr()+"\nverdict timeout "+boundaryDenyAddr()+": dial tcp 10.244.0.7:9090: i/o timeout\n")
	a.respond(exporterDeploymentPath(), deploymentBody(t, &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{Kind: "Deployment", APIVersion: "apps/v1"},
		ObjectMeta: metav1.ObjectMeta{Name: exporterName, Namespace: exporterNamespace},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: exporterContainer, Image: imageRef(), ImagePullPolicy: corev1.PullNever}},
		}}},
		Status: appsv1.DeploymentStatus{
			Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1,
			Conditions: []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue}},
		},
	}))
	a.proofAnswer([2]string{"up", "1"}, [2]string{exporterGaugeName, "1"}, [2]string{recordedMetricName, "1"})
}

// proofAnswer fixes the proxy answers the scrape proof reads: one
// answer per query (the target's up, the exporter's gauge, and the
// recorded series — each exactly its own samples), and the rules API
// answering with the proof group. A missing entry answers nothing,
// which the proof holds for; a value other than 1 is the failed
// scrape or evaluation the proof refuses.
func (a *fakeAPIServer) proofAnswer(samples ...[2]string) {
	// A fresh answer set: a case that stages a broken chain must not
	// leave the converged world's answers behind.
	a.mu.Lock()
	a.queryResponses = map[string]string{}
	a.mu.Unlock()
	perName := map[string][2]string{}
	for _, sample := range samples {
		perName[sample[0]] = sample
	}
	if sample, ok := perName["up"]; ok {
		a.respondQuery(fmt.Sprintf(`up{namespace=%q,service=%q}`, exporterNamespace, exporterName), upVector(sample))
	}
	for _, query := range []string{exporterGaugeName, recordedMetricName} {
		if sample, ok := perName[query]; ok {
			a.respondQuery(query, upVector(sample))
		}
	}
	a.respond(proxyPath("/api/v1/rules"), rulesBody(ruleGroupName))
}

// fakeNetworkPolicy is the ingress boundary as the layer renders it:
// the governing Service's pod selector, the Ingress policy type, and
// no ingress rules — a default-deny.
func fakeNetworkPolicy() map[string]any {
	return map[string]any{
		"apiVersion": "networking.k8s.io/v1",
		"kind":       "NetworkPolicy",
		"metadata":   map[string]any{"name": ingressBoundaryName, "namespace": proofNamespace},
		"spec": map[string]any{
			"podSelector": map[string]any{
				"matchLabels": map[string]any{prometheusPodSelectorKey: prometheusPodSelectorVal},
			},
			"policyTypes": []any{"Ingress"},
		},
	}
}

// fakeUnrelatedPod is a staged pod body in the workload namespace: a
// pod this layer did not create, sitting in one terminal phase — the
// shape an unrelated workload or an interrupted run's leftover holds.
func fakeUnrelatedPod(name, phase string) map[string]any {
	return map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": name, "namespace": exporterNamespace, "uid": "unrelated-uid"},
		"status":   map[string]any{"phase": phase},
	}
}

// layerEnv builds the Env the install runs under against the fake.
// The kubeconfig path is a placeholder the install never reads (its
// client is handed in); verifyAgainstFake overrides it with the
// fake's own private kubeconfig for the public Verify.
func layerEnv(t *testing.T) layers.Env {
	t.Helper()
	return layers.Env{
		ClusterName:       "kind-ocp-1",
		ContextName:       "kind-kind-ocp-1",
		KubeconfigPath:    "unused-against-the-fake",
		Log:               slog.Default(),
		ClusterInstanceID: "fake-instance",
	}
}

// installAgainstFake drives the cluster side of Apply against the
// fake apiserver with short budgets, the way the unit tests exercise
// the install without Docker: a failing case's wait ends at the
// test's own bound instead of the production one.
func installAgainstFake(t *testing.T, api *fakeAPIServer) error {
	t.Helper()
	client := api.client(t)
	l := Layer{}
	env := layerEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return l.install(ctx, env, client, assembledOnce, imageRef(), budgets{wait: 3 * time.Second})
}

// verifyAgainstFake drives the public Verify against the fake
// apiserver through a real kubeconfig load — the fake writes a
// private kubeconfig pointing at itself, so every Verify refusal
// below runs the whole path Verify itself drives, and a refusal
// returns at the problems gate before the live proof's wait.
func verifyAgainstFake(t *testing.T, api *fakeAPIServer) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	env := layerEnv(t)
	env.KubeconfigPath = api.kubeconfig(t)
	return Layer{}.Verify(ctx, env)
}
