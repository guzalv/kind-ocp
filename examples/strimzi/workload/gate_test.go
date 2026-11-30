package workload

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

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/guzalv/kind-ocp/examples/strimzi/olm"
)

// The gate tests drive the real deploy functions against a fake
// apiserver — the olm package's harness shape, scoped to the workload
// layer's surface: the two strimzi groups in discovery, the object
// GET/PATCH endpoints with fixed per-case responses, and the two
// collection reads the deploy makes (nodes for the node address, the
// pool's broker pods for the wait). They pin the adoption gate's
// contract (the security round's regressions): a converged cluster
// whose live objects carry only what this run renders deploys as a
// no-op with the gate's reads ahead of the applies, the node pool's
// benign foreign fields are never read, and a live object carrying an
// image override or an operand stanza this run does not render is
// refused before anything is applied — including the MirrorMaker 2
// refusal landing before the target Kafka's apply. No Docker, no
// network.

// fakeAPIServer is an in-memory apiserver carrying the API surface the
// workload deploy touches. It records every object and collection
// request in order, stores every apply, and serves the fixed GET
// responses the test sets per case.
type fakeAPIServer struct {
	server *httptest.Server

	mu        sync.Mutex
	store     map[string]map[string]any // object path → applied object
	responses map[string]map[string]any // object path → fixed GET response
	calls     []string                  // "METHOD path" of every object or collection request, in order

	// postApply fixes a GET body a path serves only once the deploy
	// has PATCHed it: the shape of an object this run re-created and
	// the cluster then reported Ready, which a fixed response cannot
	// model (a fixed response would answer the gate's pre-apply read
	// too). Before the apply the path answers as it otherwise would;
	// the store's own membership is the applied marker, because every
	// PATCH stores its object.
	postApply map[string]map[string]any

	// nodes is the fixed node collection the address resolution
	// reads; pods is the fixed pod collection the broker-pod evidence
	// reads.
	nodes corev1.NodeList
	pods  corev1.PodList
}

func newFakeAPIServer(t *testing.T) *fakeAPIServer {
	t.Helper()
	api := &fakeAPIServer{
		store:     map[string]map[string]any{},
		responses: map[string]map[string]any{},
		postApply: map[string]map[string]any{},
		nodes: corev1.NodeList{
			TypeMeta: metav1.TypeMeta{Kind: "NodeList", APIVersion: "v1"},
			Items: []corev1.Node{{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "kind-ocp-1-control-plane",
					Labels: map[string]string{"node-role.kubernetes.io/control-plane": ""},
				},
				Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
					{Type: corev1.NodeInternalIP, Address: "172.18.0.2"},
				}},
			}},
		},
	}
	mux := http.NewServeMux()

	mux.HandleFunc("/api", func(w http.ResponseWriter, _ *http.Request) {
		api.write(w, `{"kind":"APIVersions","versions":["v1"],
		"serverAddressByClientCIDRs":[{"clientCIDR":"0.0.0.0/0","serverAddress":"127.0.0.1"}]}`)
	})
	mux.HandleFunc("/apis", func(w http.ResponseWriter, _ *http.Request) {
		api.write(w, `{"kind":"APIGroupList","apiVersion":"v1","groups":[
		{"name":"kafka.strimzi.io","versions":[{"groupVersion":"kafka.strimzi.io/v1","version":"v1"}],"preferredVersion":{"groupVersion":"kafka.strimzi.io/v1","version":"v1"}},
		{"name":"core.strimzi.io","versions":[{"groupVersion":"core.strimzi.io/v1","version":"v1"}],"preferredVersion":{"groupVersion":"core.strimzi.io/v1","version":"v1"}}]}`)
	})
	mux.HandleFunc("/api/v1", func(w http.ResponseWriter, _ *http.Request) {
		api.write(w, `{"kind":"APIResourceList","groupVersion":"v1","resources":[
		{"name":"nodes","singularName":"node","namespaced":false,"kind":"Node","verbs":["get","list"]},
		{"name":"pods","singularName":"pod","namespaced":true,"kind":"Pod","verbs":["get","list","patch"]}]}`)
	})
	groupResources := map[string]string{
		"/apis/kafka.strimzi.io/v1": `{"kind":"APIResourceList","groupVersion":"kafka.strimzi.io/v1","resources":[
		{"name":"kafkas","singularName":"kafka","namespaced":true,"kind":"Kafka","verbs":["get","patch"]},
		{"name":"kafkanodepools","singularName":"kafkanodepool","namespaced":true,"kind":"KafkaNodePool","verbs":["get","patch"]},
		{"name":"kafkamirrormaker2s","singularName":"kafkamirrormaker2","namespaced":true,"kind":"KafkaMirrorMaker2","verbs":["get","patch"]}]}`,
		"/apis/core.strimzi.io/v1": `{"kind":"APIResourceList","groupVersion":"core.strimzi.io/v1","resources":[
		{"name":"strimzipodsets","singularName":"strimzipodset","namespaced":true,"kind":"StrimziPodSet","verbs":["get","patch"]}]}`,
	}
	mux.HandleFunc("/apis/", func(w http.ResponseWriter, r *http.Request) {
		if body, ok := groupResources[r.URL.Path]; ok {
			api.write(w, body)
			return
		}
		api.handleObject(w, r)
	})
	mux.HandleFunc("/api/v1/", func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimSuffix(r.URL.Path, "/") {
		case nodesCollectionPath():
			api.recorded(w, r, func() string { return rawJSON(api.fixedNodes()) })
		case podsCollectionPath():
			api.recorded(w, r, func() string { return rawJSON(api.fixedPods()) })
		default:
			api.handleObject(w, r)
		}
	})

	api.server = httptest.NewServer(mux)
	t.Cleanup(api.server.Close)
	return api
}

// Object paths — the keys the store, the fixed responses, and the
// recorded calls share.
func groupPath(groupVersion, resource, name string) string {
	return "/apis/" + groupVersion + "/namespaces/" + olm.OperatorNamespace + "/" + resource + "/" + name
}

func kafkaPath(name string) string  { return groupPath("kafka.strimzi.io/v1", "kafkas", name) }
func nodePoolPath() string          { return groupPath("kafka.strimzi.io/v1", "kafkanodepools", nodePoolName) }
func mirrorPath() string            { return groupPath("kafka.strimzi.io/v1", "kafkamirrormaker2s", MirrorName) }
func podSetPath(name string) string { return groupPath("core.strimzi.io/v1", "strimzipodsets", name) }
func podsCollectionPath() string    { return "/api/v1/namespaces/" + olm.OperatorNamespace + "/pods" }
func nodesCollectionPath() string   { return "/api/v1/nodes" }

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

// recorded serves one collection request through body, recording the
// call first.
func (a *fakeAPIServer) recorded(w http.ResponseWriter, r *http.Request, body func() string) {
	a.mu.Lock()
	a.calls = append(a.calls, r.Method+" "+strings.SplitN(r.URL.RequestURI(), "?", 2)[0])
	a.mu.Unlock()
	a.write(w, body())
}

func (a *fakeAPIServer) respond(path string, obj map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.responses[path] = obj
}

// respondAfterApply fixes the GET body one path serves once the
// deploy has PATCHed it, and leaves the path answering as it
// otherwise would until then: the shape of an object this run
// re-created and the cluster then reported Ready.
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

func rawJSON(obj any) string {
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

func (a *fakeAPIServer) appliedPaths() []string {
	var paths []string
	for _, call := range a.recordedCalls() {
		if method, path, found := strings.Cut(call, " "); found && method == http.MethodPatch {
			paths = append(paths, path)
		}
	}
	return paths
}

func (a *fakeAPIServer) fixedNodes() corev1.NodeList {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.nodes
}

func (a *fakeAPIServer) fixedPods() corev1.PodList {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pods
}

// servePods fixes the pod collection the broker-pod evidence reads.
func (a *fakeAPIServer) servePods(pods ...corev1.Pod) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pods = corev1.PodList{TypeMeta: metav1.TypeMeta{Kind: "PodList", APIVersion: "v1"}, Items: pods}
}

// readyCR builds one custom resource's fixed GET body: Ready at its
// generation.
func readyCR(t *testing.T, kind, name string) *unstructured.Unstructured {
	t.Helper()
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": strimziAPIVersion,
		"kind":       kind,
		"metadata":   map[string]any{"name": name, "namespace": olm.OperatorNamespace, "generation": int64(1)},
		"status": map[string]any{
			"observedGeneration": int64(1),
			"conditions":         []any{map[string]any{"type": "Ready", "status": "True"}},
		},
	}}
	return wireForm(t, obj)
}

// namedPodSet builds the pod set the wait reads under the name the
// operator gives it for one Kafka cluster, with every count current
// and ready.
func namedPodSet(t *testing.T, name string) *unstructured.Unstructured {
	t.Helper()
	obj := podSetFixture(t, 1, 1, 1, 1, 1)
	obj.Object["metadata"].(map[string]any)["name"] = name
	return obj
}

// convergedKafkaWorld fixes the GET responses a converged Kafka
// workload serves: the Kafka CR Ready at its generation, the pool
// observed with its broker selector, the pod set current and ready,
// and the broker pods running the rendered settings. pins carries the
// live pool's spec (the recipe's settings, plus any foreign fields a
// reused pool retains — an independently managed integer limit).
func (a *fakeAPIServer) convergedKafkaWorld(t *testing.T, kafka string, pins poolPins) {
	t.Helper()
	a.respond(kafkaPath(kafka), readyCR(t, "Kafka", kafka).Object)
	a.respond(nodePoolPath(), poolFixture(t, 1, 1, 1, pins).Object)
	a.respond(podSetPath(podSetName(kafka)), namedPodSet(t, podSetName(kafka)).Object)
	a.servePods(brokerPodFixture(renderHeapFlags(pins.jvmOptions), pins.requests, true))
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

// runDeploySource drives the source deployment against the fake
// apiserver.
func runDeploySource(t *testing.T, api *fakeAPIServer) error {
	t.Helper()
	_, err := DeploySource(context.Background(), Options{KubeconfigPath: writeKubeconfig(t, api.server.URL)})
	return err
}

// runDeployTarget drives one target deployment against the fake
// apiserver.
func runDeployTarget(t *testing.T, api *fakeAPIServer) error {
	t.Helper()
	return DeployTarget(context.Background(), Options{
		KubeconfigPath:  writeKubeconfig(t, api.server.URL),
		SourceBootstrap: "172.18.0.2:32100",
	})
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

// firstPatchIndex returns the position of the first recorded apply,
// or -1 when nothing was applied.
func firstPatchIndex(calls []string) int {
	for i, call := range calls {
		if method, _, found := strings.Cut(call, " "); found && method == http.MethodPatch {
			return i
		}
	}
	return -1
}

// wantApplied asserts every path was applied, in order.
func wantApplied(t *testing.T, api *fakeAPIServer, paths ...string) {
	t.Helper()
	applied := api.appliedPaths()
	if len(applied) != len(paths) {
		t.Fatalf("applied %v, want exactly %v", applied, paths)
	}
	for i, path := range paths {
		if applied[i] != path {
			t.Fatalf("applied %v, want %v in order", applied, paths)
		}
	}
}

// TestDeploySourceGatesTheLiveKafkaBeforeApplying is the source's
// happy path on a converged cluster: the gate reads the live Kafka
// before anything is applied, the applies land, and the wait is
// satisfied by the green world — the deployment this run renders is
// the one the cluster already runs.
func TestDeploySourceGatesTheLiveKafkaBeforeApplying(t *testing.T) {
	api := newFakeAPIServer(t)
	api.convergedKafkaWorld(t, SourceName, recipePins)

	endpoint, err := DeploySource(context.Background(), Options{KubeconfigPath: writeKubeconfig(t, api.server.URL)})
	if err != nil {
		t.Fatalf("DeploySource on a converged cluster: %v", err)
	}
	if want := "172.18.0.2:32100"; endpoint != want {
		t.Errorf("endpoint = %q, want %q", endpoint, want)
	}

	calls := api.recordedCalls()
	gate := callIndex(calls, "GET "+kafkaPath(SourceName))
	firstPatch := firstPatchIndex(calls)
	if gate < 0 || firstPatch < 0 || gate > firstPatch {
		t.Errorf("the gate's read of the live Kafka (call %d) must precede the first apply (call %d): %v", gate, firstPatch, calls)
	}
	wantApplied(t, api, kafkaPath(SourceName), nodePoolPath())
}

// TestDeployTargetGatesKafkaAndMirrorMaker2BeforeApplying is the
// target's happy path: both gated objects are read — the Kafka from
// the converged world, the MirrorMaker 2 absent, the fresh shape this
// run re-creates — before the first apply, the node pool's benign
// foreign integer limit (a field another manager owns, valid per the
// CRD) is never read and never refused, and every wait is satisfied.
func TestDeployTargetGatesKafkaAndMirrorMaker2BeforeApplying(t *testing.T) {
	api := newFakeAPIServer(t)
	// The live pool retains a foreign integer CPU limit beside the
	// recipe's requests — the exact field the security round required
	// preserved.
	api.convergedKafkaWorld(t, TargetName, poolPins{
		jvmOptions: recipePins.jvmOptions,
		requests:   recipePins.requests,
		limits:     map[string]any{"cpu": int64(1)},
	})
	// The MirrorMaker 2 is gone (a half-cleaned cluster): the gate's
	// read answers 404, the apply re-creates it, and the wait observes
	// the Ready body only then.
	api.respondAfterApply(mirrorPath(), readyCR(t, "KafkaMirrorMaker2", MirrorName).Object)

	if err := runDeployTarget(t, api); err != nil {
		t.Fatalf("DeployTarget on a cluster carrying a benign foreign pool limit: %v", err)
	}

	calls := api.recordedCalls()
	firstPatch := firstPatchIndex(calls)
	for _, gate := range []string{"GET " + kafkaPath(TargetName), "GET " + mirrorPath()} {
		if at := callIndex(calls, gate); at < 0 || at > firstPatch {
			t.Errorf("the gate's %s (call %d) must precede the first apply (call %d): %v", gate, at, firstPatch, calls)
		}
	}
	// The pool is read by no gate: its first read is the wait's, after
	// the apply.
	if at := callIndex(calls, "GET "+nodePoolPath()); at < 0 || at < firstPatch {
		t.Errorf("the node pool was read before the first apply (call %d, first apply %d) — the gate must not read the pool: %v", at, firstPatch, calls)
	}
	wantApplied(t, api, kafkaPath(TargetName), nodePoolPath(), mirrorPath())
}

// TestDeployRefusesRetainedFieldsOnLiveObjects pins the adoption
// gate's refusals — the security round's finding: server-side apply
// owns exactly the fields its render carries, so an image override or
// an operand stanza another manager left on a live object survives
// the apply and every wait would report Ready beside an image or pod
// the committed catalog never vouched for. Every case refuses before
// anything is applied — including the MirrorMaker 2 case, whose
// refusal lands before the target Kafka's apply — and names the
// field, the precedence it takes, and the delete-and-recreate remedy.
func TestDeployRefusesRetainedFieldsOnLiveObjects(t *testing.T) {
	// liveKafkaWith returns one live Kafka CR's wire form — the
	// rendered shape with a Ready status — carrying whatever the case
	// sets under spec: the shape a foreign manager's retention leaves.
	liveKafkaWith := func(t *testing.T, name string, set func(spec map[string]any)) map[string]any {
		var kafka *unstructured.Unstructured
		if name == SourceName {
			kafka, _ = sourceFixture(t)
		} else {
			kafka, _ = targetFixture(t)
		}
		set(kafka.Object["spec"].(map[string]any))
		kafka.Object["metadata"].(map[string]any)["generation"] = int64(1)
		kafka.Object["status"] = map[string]any{
			"observedGeneration": int64(1),
			"conditions":         []any{map[string]any{"type": "Ready", "status": "True"}},
		}
		return wireForm(t, kafka).Object
	}
	// liveMirrorWith returns one live MirrorMaker 2 CR's wire form
	// carrying whatever the case sets under spec.
	liveMirrorWith := func(t *testing.T, set func(spec map[string]any)) map[string]any {
		mirror := wireForm(t, mirrorMaker2("172.18.0.2:32100"))
		set(mirror.Object["spec"].(map[string]any))
		mirror.Object["metadata"].(map[string]any)["generation"] = int64(1)
		mirror.Object["status"] = map[string]any{
			"observedGeneration": int64(1),
			"conditions":         []any{map[string]any{"type": "Ready", "status": "True"}},
		}
		return mirror.Object
	}

	for _, tc := range []struct {
		name    string
		stage   func(t *testing.T, api *fakeAPIServer)
		deploy  func(t *testing.T, api *fakeAPIServer) error
		object  string
		refusal []string
	}{
		{
			name: "the live source Kafka carries a broker image override",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.convergedKafkaWorld(t, SourceName, recipePins)
				api.respond(kafkaPath(SourceName), liveKafkaWith(t, SourceName, func(spec map[string]any) {
					spec["kafka"].(map[string]any)["image"] = "quay.io/example/kafka:latest"
				}))
			},
			deploy: runDeploySource,
			refusal: []string{
				"the live Kafka " + olm.OperatorNamespace + "/" + SourceName + " carries spec.kafka.image",
				"takes precedence over the image the committed CSV pins",
				"delete the object",
			},
		},
		{
			name: "the live source Kafka carries a rack init image override",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.convergedKafkaWorld(t, SourceName, recipePins)
				api.respond(kafkaPath(SourceName), liveKafkaWith(t, SourceName, func(spec map[string]any) {
					spec["kafka"].(map[string]any)["brokerRackInitImage"] = "quay.io/example/init:latest"
				}))
			},
			deploy: runDeploySource,
			refusal: []string{
				"carries spec.kafka.brokerRackInitImage",
				"takes precedence",
			},
		},
		{
			name: "the live source Kafka carries a retained entity-operator stanza — an empty stanza is refused like a filled one",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.convergedKafkaWorld(t, SourceName, recipePins)
				api.respond(kafkaPath(SourceName), liveKafkaWith(t, SourceName, func(spec map[string]any) {
					spec["entityOperator"] = map[string]any{}
				}))
			},
			deploy: runDeploySource,
			refusal: []string{
				"the live Kafka " + olm.OperatorNamespace + "/" + SourceName + " carries spec.entityOperator",
				"a stanza this run does not render",
				"delete the object",
			},
		},
		{
			name: "the live source Kafka carries a Kafka Exporter operand stanza",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.convergedKafkaWorld(t, SourceName, recipePins)
				api.respond(kafkaPath(SourceName), liveKafkaWith(t, SourceName, func(spec map[string]any) {
					spec["kafkaExporter"] = map[string]any{}
				}))
			},
			deploy:  runDeploySource,
			refusal: []string{"carries spec.kafkaExporter"},
		},
		{
			name: "the live target Kafka carries a broker image override",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.convergedKafkaWorld(t, TargetName, recipePins)
				api.respond(kafkaPath(TargetName), liveKafkaWith(t, TargetName, func(spec map[string]any) {
					spec["kafka"].(map[string]any)["image"] = "quay.io/example/kafka:latest"
				}))
				api.respond(mirrorPath(), readyCR(t, "KafkaMirrorMaker2", MirrorName).Object)
			},
			deploy:  runDeployTarget,
			refusal: []string{"carries spec.kafka.image"},
		},
		{
			name: "the live MirrorMaker 2 carries a Connect image override — the refusal lands before the target Kafka's apply",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.convergedKafkaWorld(t, TargetName, recipePins)
				api.respond(mirrorPath(), liveMirrorWith(t, func(spec map[string]any) {
					spec["image"] = "quay.io/example/connect:latest"
				}))
			},
			deploy: runDeployTarget,
			refusal: []string{
				"the live KafkaMirrorMaker2 " + olm.OperatorNamespace + "/" + MirrorName + " carries spec.image",
				"takes precedence",
				"delete the object",
			},
		},
		{
			name: "the live MirrorMaker 2 carries a client rack init image override",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.convergedKafkaWorld(t, TargetName, recipePins)
				api.respond(mirrorPath(), liveMirrorWith(t, func(spec map[string]any) {
					spec["clientRackInitImage"] = "quay.io/example/init:latest"
				}))
			},
			deploy:  runDeployTarget,
			refusal: []string{"carries spec.clientRackInitImage"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPIServer(t)
			tc.stage(t, api)

			err := tc.deploy(t, api)
			if err == nil {
				t.Fatal("a live object carrying a retained field was adopted — the gate must refuse it")
			}
			for _, want := range tc.refusal {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal does not name %q: %v", want, err)
				}
			}
			if applied := api.appliedPaths(); len(applied) != 0 {
				t.Errorf("the refusal applied %v — a refusal must apply nothing at all", applied)
			}
		})
	}
}
