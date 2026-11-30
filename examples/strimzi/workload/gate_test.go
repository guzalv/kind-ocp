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
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/guzalv/kind-ocp/examples/strimzi/olm"
)

// The gate tests sit at two levels over one fake apiserver.
//
// The path-policy table calls the adoption gate directly: the fake
// serves the fixed GET responses and the node-pool collection each
// case stages (filtered by the label selector the way the real
// apiserver filters server-side), the gate only reads, and every case
// asserts the refusal names the object, the path, the policy reason,
// and the remedy — and that nothing was applied. The gate reads no
// status, so no case stamps any.
//
// The HTTP fixture also drives the real deploy functions for the two
// properties a table cannot see: the request-order test (every gate
// read precedes the first apply — the fake refuses every apply with a
// 500, so a passing deploy stops at its first PATCH and no wait is
// driven), and the representative refusal cases through the deploy,
// including the regression of a foreign node pool staged with no live
// Kafka at all. The fake does not model server-side apply — the
// preservation of the pool's foreign fields through a real apply is
// proven on the real cluster (PLAN §10). No Docker, no network.

// fakeAPIServer is an in-memory apiserver carrying the API surface
// the workload gate touches. It records every object and collection
// request in order, serves the fixed GET responses the test sets per
// case, and refuses every apply.
type fakeAPIServer struct {
	server *httptest.Server

	mu    sync.Mutex
	calls []string                  // "METHOD path" of every object or collection request, in order
	reads map[string]map[string]any // object path → fixed GET body
	pools []map[string]any          // the node-pool collection's items
	nodes corev1.NodeList           // the fixed node collection the address resolution reads
}

func newFakeAPIServer(t *testing.T) *fakeAPIServer {
	t.Helper()
	api := &fakeAPIServer{
		reads: map[string]map[string]any{},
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
		{"name":"kafka.strimzi.io","versions":[{"groupVersion":"kafka.strimzi.io/v1","version":"v1"}],"preferredVersion":{"groupVersion":"kafka.strimzi.io/v1","version":"v1"}}]}`)
	})
	mux.HandleFunc("/api/v1", func(w http.ResponseWriter, _ *http.Request) {
		api.write(w, `{"kind":"APIResourceList","groupVersion":"v1","resources":[
		{"name":"nodes","singularName":"node","namespaced":false,"kind":"Node","verbs":["get","list"]}]}`)
	})
	mux.HandleFunc("/apis/kafka.strimzi.io/v1", func(w http.ResponseWriter, _ *http.Request) {
		api.write(w, `{"kind":"APIResourceList","groupVersion":"kafka.strimzi.io/v1","resources":[
		{"name":"kafkas","singularName":"kafka","namespaced":true,"kind":"Kafka","verbs":["get","patch"]},
		{"name":"kafkanodepools","singularName":"kafkanodepool","namespaced":true,"kind":"KafkaNodePool","verbs":["get","list","patch"]},
		{"name":"kafkamirrormaker2s","singularName":"kafkamirrormaker2","namespaced":true,"kind":"KafkaMirrorMaker2","verbs":["get","patch"]}]}`)
	})
	mux.HandleFunc("/api/v1/nodes", func(w http.ResponseWriter, r *http.Request) {
		api.recorded(w, r, func() string { return rawJSON(api.fixedNodes()) })
	})
	mux.HandleFunc(nodePoolsCollectionPath(), func(w http.ResponseWriter, r *http.Request) {
		api.recorded(w, r, func() string { return rawJSON(api.poolsList(r.URL.Query().Get("labelSelector"))) })
	})
	mux.HandleFunc("/apis/", api.handleObject)
	mux.HandleFunc("/api/v1/", api.handleObject)

	api.server = httptest.NewServer(mux)
	t.Cleanup(api.server.Close)
	return api
}

// Object paths — the keys the fixed reads and the recorded calls
// share.
func groupPath(groupVersion, resource, name string) string {
	return "/apis/" + groupVersion + "/namespaces/" + olm.OperatorNamespace + "/" + resource + "/" + name
}

func kafkaPath(name string) string { return groupPath("kafka.strimzi.io/v1", "kafkas", name) }
func nodePoolPath() string         { return groupPath("kafka.strimzi.io/v1", "kafkanodepools", nodePoolName) }
func mirrorPath() string           { return groupPath("kafka.strimzi.io/v1", "kafkamirrormaker2s", MirrorName) }
func nodePoolsCollectionPath() string {
	return "/apis/kafka.strimzi.io/v1/namespaces/" + olm.OperatorNamespace + "/kafkanodepools"
}

// handleObject serves one object request: reads come from the fixed
// per-case responses, everything else is a 404, and every apply is
// recorded and refused — the fake does not model server-side apply,
// and a deploy that passes the gate must stop at its first apply.
func (a *fakeAPIServer) handleObject(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSuffix(r.URL.Path, "/")

	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, r.Method+" "+strings.SplitN(r.URL.RequestURI(), "?", 2)[0])

	switch r.Method {
	case http.MethodGet:
		if fixed, ok := a.reads[key]; ok {
			a.write(w, rawJSON(fixed))
			return
		}
		a.notFound(w, key)
	case http.MethodPatch:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"InternalError","code":500,"message":"the fake apiserver does not model applies"}`)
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

// respond fixes one object path's GET body.
func (a *fakeAPIServer) respond(path string, obj map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reads[path] = obj
}

// servePools fixes the node-pool collection's items.
func (a *fakeAPIServer) servePools(pools ...map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pools = pools
}

// poolsList answers the collection read with the staged pools that
// carry the label the selector names — the filtering the real
// apiserver performs server-side, so a pool labeled for another Kafka
// never reaches the gate.
func (a *fakeAPIServer) poolsList(selector string) map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	key, value, _ := strings.Cut(selector, "=")
	items := []map[string]any{}
	for _, pool := range a.pools {
		metadata, _ := pool["metadata"].(map[string]any)
		labels, _ := metadata["labels"].(map[string]any)
		if labels[key] == value {
			items = append(items, pool)
		}
	}
	return map[string]any{"apiVersion": "kafka.strimzi.io/v1", "kind": "KafkaNodePoolList", "items": items}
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

// targetRender is the render list the policy table drives the gate
// with — the target deploy's own list, carrying all three gated
// kinds. Every deploy of this example passes the gate exactly this
// list's shape, so the table exercises the names the gate reads by.
func targetRender() []*unstructured.Unstructured {
	return append(targetObjects(), mirrorMaker2("172.18.0.2:32100"))
}

// runGate drives the adoption gate directly against the fake
// apiserver under a context bounded to seconds: the gate only reads,
// so no wait can hold the test and a broken fixture fails at the
// bound.
func runGate(t *testing.T, api *fakeAPIServer, objs []*unstructured.Unstructured) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client, err := openClient(writeKubeconfig(t, api.server.URL))
	if err != nil {
		t.Fatal(err)
	}
	return refuseRetainedSpecFields(ctx, client, objs)
}

// runDeploySource drives the source deployment against the fake
// apiserver under a context bounded to seconds: every request the
// fake serves is local, so a broken fixture must fail the test at the
// bound instead of holding it for a wait's 15-minute timeout.
func runDeploySource(t *testing.T, api *fakeAPIServer) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := DeploySource(ctx, Options{KubeconfigPath: writeKubeconfig(t, api.server.URL)})
	return err
}

// runDeployTarget drives one target deployment against the fake
// apiserver under the same bounded context.
func runDeployTarget(t *testing.T, api *fakeAPIServer) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return DeployTarget(ctx, Options{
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

// liveObject builds one live object body the gate reads — kind,
// name, namespace, and whatever the case sets under spec. The gate
// reads no status, so none is stamped.
func liveObject(kind, name string, set func(spec map[string]any)) map[string]any {
	spec := map[string]any{}
	if set != nil {
		set(spec)
	}
	return map[string]any{
		"apiVersion": strimziAPIVersion,
		"kind":       kind,
		"metadata":   map[string]any{"name": name, "namespace": olm.OperatorNamespace},
		"spec":       spec,
	}
}

// stagePath sets one refused path's leaf (in its display form,
// "spec.kafka.image") to leaf's contents — an empty stanza is refused
// like a filled one, so the leaf's content never matters to the
// refusal; the pod-template cases stage a real image-backed volume
// because that is the content the stanza guards.
func stagePath(obj map[string]any, path string, leaf map[string]any) {
	node := obj
	for _, field := range strings.Split(path, ".") {
		next, ok := node[field].(map[string]any)
		if !ok {
			next = map[string]any{}
			node[field] = next
		}
		node = next
	}
	for field, value := range leaf {
		node[field] = value
	}
}

// imageVolumeLeaf is one real image-backed volume — the content a
// retained pod template can carry and the operator copies into the
// pods it generates.
var imageVolumeLeaf = map[string]any{
	"volumes": []any{map[string]any{
		"name":  "certs",
		"image": map[string]any{"reference": "quay.io/example/certs:latest"},
	}},
}

// refused builds one live object body carrying one refused path —
// the fixed GET response a refusal case serves.
func refused(kind, name, path string, leaf map[string]any) map[string]any {
	obj := liveObject(kind, name, nil)
	stagePath(obj, path, leaf)
	return obj
}

// livePool builds one live KafkaNodePool body labeled for its Kafka —
// the collection's items must carry the label the selector names.
func livePool(name, cluster string, set func(spec map[string]any)) map[string]any {
	obj := liveObject("KafkaNodePool", name, set)
	obj["metadata"].(map[string]any)["labels"] = map[string]any{clusterLabel: cluster}
	return obj
}

// foreignPool builds one live KafkaNodePool body another manager
// owns: a pool under another name, labeled for the given Kafka
// cluster, running the same combined controller and broker roles this
// example's own pools run.
func foreignPool(name, cluster string) map[string]any {
	return livePool(name, cluster, func(spec map[string]any) {
		spec["replicas"] = 1
		spec["roles"] = []any{"controller", "broker"}
	})
}

// convergedWorld fixes the reads a converged cluster serves — live
// objects whose specs carry only benign foreign fields: the Kafka at
// its rendered shape, and the rendered pool carrying an independently
// managed integer CPU limit beside the recipe's requests (a field the
// gate must read and not refuse). The collection carries the rendered
// pool plus whatever extra pools the case stages.
func (a *fakeAPIServer) convergedWorld(kafka string, extraPools ...map[string]any) {
	a.respond(kafkaPath(kafka), liveObject("Kafka", kafka, nil))
	pool := livePool(nodePoolName, kafka, func(spec map[string]any) {
		spec["resources"] = map[string]any{
			"requests": map[string]any{"cpu": "250m", "memory": "1Gi"},
			"limits":   map[string]any{"cpu": int64(1)},
		}
	})
	a.respond(nodePoolPath(), pool)
	pools := append([]map[string]any{pool}, extraPools...)
	a.servePools(pools...)
}

// TestDeployGatesEveryReadBeforeTheFirstApply pins the gate's call
// order: on a converged cluster every gate read — the live Kafka, the
// live node pool, the pool collection the extra-pool check lists, and
// the live MirrorMaker 2 on a target — precedes the first apply. The
// fake apiserver refuses every apply, so the deploy stops exactly
// there and no wait is driven. The staged pool carries the benign
// foreign integer CPU limit, and the collection carries a pool whose
// cluster label names another Kafka: both must pass the gate — the
// collection's server-side filtering keeps the foreign-labeled pool
// from ever reaching it, which is exactly the boundary the refusal
// suite's extra-pool case draws from the other side.
func TestDeployGatesEveryReadBeforeTheFirstApply(t *testing.T) {
	for _, tc := range []struct {
		name   string
		kafka  string
		deploy func(t *testing.T, api *fakeAPIServer) error
		stopIn string
		reads  []string
	}{
		{
			name:   "source",
			kafka:  SourceName,
			deploy: runDeploySource,
			stopIn: "applying the source Kafka",
			reads: []string{
				"GET " + kafkaPath(SourceName),
				"GET " + nodePoolPath(),
				"GET " + nodePoolsCollectionPath(),
			},
		},
		{
			name:   "target",
			kafka:  TargetName,
			deploy: runDeployTarget,
			stopIn: "applying the target Kafka",
			reads: []string{
				"GET " + kafkaPath(TargetName),
				"GET " + nodePoolPath(),
				"GET " + nodePoolsCollectionPath(),
				"GET " + mirrorPath(),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPIServer(t)
			api.convergedWorld(tc.kafka, foreignPool("someone-elses", "someone-elses-kafka"))

			err := tc.deploy(t, api)
			if err == nil || !strings.Contains(err.Error(), tc.stopIn) {
				t.Fatalf("the deploy must stop at its first apply against the fake apiserver: %v", err)
			}
			calls := api.recordedCalls()
			firstPatch := firstPatchIndex(calls)
			if firstPatch < 0 {
				t.Fatal("the deploy applied nothing — it must reach the first apply")
			}
			for _, read := range tc.reads {
				if at := callIndex(calls, read); at < 0 || at > firstPatch {
					t.Errorf("the gate's %s (call %d) must precede the first apply (call %d): %v", read, at, firstPatch, calls)
				}
			}
		})
	}
}

// TestRefuseRetainedFieldsOnLiveObjects is the adoption gate's
// path-policy table: every spec path the gate refuses, refused on a
// live object the run is about to apply onto — the security and
// review rounds' findings that a server-side apply owns exactly the
// fields its render carries, so a field another manager left on a
// live object survives the apply and every wait reports Ready beside
// it — plus the foreign node pools the operator would reconcile into
// the run's Kafka by cluster label, including one staged with no live
// Kafka at all: the operator's selector does not wait for the Kafka
// CR, so neither may the gate. Every case names the object, the path,
// the policy reason, and the remedy, and applies nothing.
func TestRefuseRetainedFieldsOnLiveObjects(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stage   func(t *testing.T, api *fakeAPIServer)
		refusal []string
		ban     string // a phrase the refusal must not carry
	}{
		{
			name: "the live Kafka carries a broker image override",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.respond(kafkaPath(TargetName), refused("Kafka", TargetName, "spec.kafka.image", nil))
			},
			refusal: []string{
				"the live Kafka " + olm.OperatorNamespace + "/" + TargetName + " carries spec.kafka.image",
				"takes precedence over the image the committed CSV pins",
				"delete the object",
				"ephemeral broker data",
			},
		},
		{
			name: "the live Kafka carries a rack init image override",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.respond(kafkaPath(TargetName), refused("Kafka", TargetName, "spec.kafka.brokerRackInitImage", nil))
			},
			refusal: []string{"carries spec.kafka.brokerRackInitImage", "takes precedence"},
		},
		{
			name: "the live Kafka carries a retained entity-operator stanza — an empty stanza is refused like a filled one",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.respond(kafkaPath(TargetName), refused("Kafka", TargetName, "spec.entityOperator", nil))
			},
			refusal: []string{
				"the live Kafka " + olm.OperatorNamespace + "/" + TargetName + " carries spec.entityOperator",
				"an optional operand this example deploys without",
				"delete the object",
			},
		},
		{
			name: "the live Kafka carries a Cruise Control operand stanza",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.respond(kafkaPath(TargetName), refused("Kafka", TargetName, "spec.cruiseControl", nil))
			},
			refusal: []string{"carries spec.cruiseControl", "an optional operand this example deploys without"},
		},
		{
			name: "the live Kafka carries a Kafka Exporter operand stanza",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.respond(kafkaPath(TargetName), refused("Kafka", TargetName, "spec.kafkaExporter", nil))
			},
			refusal: []string{"carries spec.kafkaExporter"},
		},
		{
			name: "the live Kafka carries a retained pod template — its volumes can mount OCI images",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.respond(kafkaPath(TargetName), refused("Kafka", TargetName, "spec.kafka.template.pod", imageVolumeLeaf))
			},
			refusal: []string{
				"the live Kafka " + olm.OperatorNamespace + "/" + TargetName + " carries spec.kafka.template.pod",
				"the operator copies a pod template's volumes into the pods it generates",
				"an OCI image",
				"ephemeral broker data",
			},
		},
		{
			name: "the live MirrorMaker 2 carries a Connect image override",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.respond(mirrorPath(), refused("KafkaMirrorMaker2", MirrorName, "spec.image", nil))
			},
			refusal: []string{
				"the live KafkaMirrorMaker2 " + olm.OperatorNamespace + "/" + MirrorName + " carries spec.image",
				"takes precedence",
				"delete the object",
			},
			ban: "ephemeral broker data", // the MirrorMaker 2 owns no broker data
		},
		{
			name: "the live MirrorMaker 2 carries a client rack init image override",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.respond(mirrorPath(), refused("KafkaMirrorMaker2", MirrorName, "spec.clientRackInitImage", nil))
			},
			refusal: []string{"carries spec.clientRackInitImage"},
		},
		{
			name: "the live MirrorMaker 2 carries a retained pod template",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.respond(mirrorPath(), refused("KafkaMirrorMaker2", MirrorName, "spec.template.pod", imageVolumeLeaf))
			},
			refusal: []string{
				"the live KafkaMirrorMaker2 " + olm.OperatorNamespace + "/" + MirrorName + " carries spec.template.pod",
				"the operator copies a pod template's volumes into the pods it generates",
			},
		},
		{
			name: "the live node pool carries a retained pod template — the pool is gated like every other kind",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.respond(nodePoolPath(), refused("KafkaNodePool", nodePoolName, "spec.template.pod", imageVolumeLeaf))
			},
			refusal: []string{
				"the live KafkaNodePool " + olm.OperatorNamespace + "/" + nodePoolName + " carries spec.template.pod",
				"an OCI image",
				"delete the object",
				"ephemeral broker data",
			},
		},
		{
			name: "the namespace carries a foreign node pool labeled for the run's Kafka",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.convergedWorld(TargetName, foreignPool("extra", TargetName))
			},
			refusal: []string{
				"the live KafkaNodePool " + olm.OperatorNamespace + "/extra is labeled " + clusterLabel + "=" + TargetName,
				"a pool this run does not render",
				"the operator reconciles every pool carrying that label",
				"not this example's to delete",
				"KRaft quorum without majority",
				"kind-ocp delete",
			},
			ban: "delete the object", // plain deletion is not a safe remedy for a foreign pool
		},
		{
			name: "a foreign node pool labeled for the run's Kafka with no live Kafka at all — the selector does not wait for the CR",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.servePools(foreignPool("extra", TargetName))
			},
			refusal: []string{
				"the live KafkaNodePool " + olm.OperatorNamespace + "/extra is labeled " + clusterLabel + "=" + TargetName,
				"a pool this run does not render",
				"the operator reconciles every pool carrying that label",
				"not this example's to delete",
				"KRaft quorum without majority",
				"kind-ocp delete",
			},
			ban: "delete the object",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPIServer(t)
			tc.stage(t, api)

			err := runGate(t, api, targetRender())
			if err == nil {
				t.Fatal("a live object carrying a retained field was adopted — the gate must refuse it")
			}
			for _, want := range tc.refusal {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal does not name %q: %v", want, err)
				}
			}
			if tc.ban != "" && strings.Contains(err.Error(), tc.ban) {
				t.Errorf("the refusal carries %q, which its policy excludes: %v", tc.ban, err)
			}
			if applied := api.appliedPaths(); len(applied) != 0 {
				t.Errorf("the gate applied %v — a gate read must apply nothing at all", applied)
			}
		})
	}
}

// TestRefuseRetainedFieldsAcceptsConvergedAndBenignForeignFields pins
// the gate's other edge: a converged cluster passes it, the rendered
// pool's benign foreign field (an independently managed integer CPU
// limit) is read and not refused, and a pool labeled for another
// Kafka never reaches the gate — the collection's server-side
// filtering keeps it out.
func TestRefuseRetainedFieldsAcceptsConvergedAndBenignForeignFields(t *testing.T) {
	api := newFakeAPIServer(t)
	api.convergedWorld(TargetName, foreignPool("someone-elses", "someone-elses-kafka"))

	if err := runGate(t, api, targetRender()); err != nil {
		t.Fatalf("the converged cluster with benign foreign fields was refused: %v", err)
	}
	if applied := api.appliedPaths(); len(applied) != 0 {
		t.Errorf("the gate applied %v — a gate read must apply nothing at all", applied)
	}
}

// TestDeployRefusesBeforeAnythingIsApplied drives the representative
// refusals through the real deploy functions — the property the
// policy table cannot see: a refusal lands before the first apply of
// the run, on the source and the target alike, so a refused cluster
// is left exactly as it was. The last case is the regression the
// review round caught: a foreign node pool staged with no live Kafka
// at all, which the old gate missed because it skipped the pool list
// when the Kafka GET returned 404.
func TestDeployRefusesBeforeAnythingIsApplied(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stage   func(t *testing.T, api *fakeAPIServer)
		deploy  func(t *testing.T, api *fakeAPIServer) error
		refusal []string
	}{
		{
			name: "a retained pod template with a real image-backed volume on the live source Kafka",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.convergedWorld(SourceName)
				api.respond(kafkaPath(SourceName), refused("Kafka", SourceName, "spec.kafka.template.pod", imageVolumeLeaf))
			},
			deploy: runDeploySource,
			refusal: []string{
				"the live Kafka " + olm.OperatorNamespace + "/" + SourceName + " carries spec.kafka.template.pod",
				"the operator copies a pod template's volumes into the pods it generates",
				"ephemeral broker data",
			},
		},
		{
			name: "a MirrorMaker 2 image override — the refusal lands before the target Kafka's apply",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.convergedWorld(TargetName)
				api.respond(mirrorPath(), refused("KafkaMirrorMaker2", MirrorName, "spec.image", nil))
			},
			deploy: runDeployTarget,
			refusal: []string{
				"the live KafkaMirrorMaker2 " + olm.OperatorNamespace + "/" + MirrorName + " carries spec.image",
				"takes precedence",
			},
		},
		{
			name: "a foreign node pool beside a live Kafka",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.convergedWorld(TargetName, foreignPool("extra", TargetName))
			},
			deploy:  runDeployTarget,
			refusal: []string{"is labeled " + clusterLabel + "=" + TargetName, "not this example's to delete"},
		},
		{
			name: "a foreign node pool with no live Kafka at all — the gate must list the pools anyway",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.servePools(foreignPool("extra", TargetName))
			},
			deploy:  runDeployTarget,
			refusal: []string{"is labeled " + clusterLabel + "=" + TargetName, "not this example's to delete"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPIServer(t)
			tc.stage(t, api)

			err := tc.deploy(t, api)
			if err == nil {
				t.Fatal("a cluster carrying a refused object was deployed onto — the gate must refuse it")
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
