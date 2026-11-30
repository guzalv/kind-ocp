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

// The gate tests drive the real deploy functions against a fake
// apiserver — the olm package's harness shape, scoped to what the
// adoption gate touches: the strimzi group in discovery, the object
// GET endpoints with fixed per-case responses, the node-pool
// collection the gate lists (filtered by the label selector the way
// the real apiserver filters server-side), and the nodes collection
// the source's address resolution reads. Every PATCH answers 500, so
// a deploy that passes the gate stops at its first apply: the order
// test observes every gate read ahead of that apply without driving
// any wait, and every refusal case asserts nothing was applied at
// all. The fake does not model server-side apply — the preservation
// of the pool's foreign fields through a real apply is proven on the
// real cluster (PLAN §10). No Docker, no network.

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

	// nodes is the fixed node collection the address resolution
	// reads.
	nodes corev1.NodeList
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

// runDeploySource drives the source deployment against the fake
// apiserver under a context bounded to seconds: every request the
// fake serves is local, so a broken fixture must fail the test at
// the bound instead of holding it for a wait's 15-minute timeout.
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

// liveKafka builds one live Kafka CR's fixed GET body — the rendered
// shape with a Ready status — carrying whatever the case sets under
// spec: the shape a foreign manager's retention leaves.
func liveKafka(t *testing.T, name string, set func(spec map[string]any)) map[string]any {
	t.Helper()
	var kafka *unstructured.Unstructured
	if name == SourceName {
		kafka, _ = sourceFixture(t)
	} else {
		kafka, _ = targetFixture(t)
	}
	set(kafka.Object["spec"].(map[string]any))
	return liveReady(t, kafka).Object
}

// liveMirror builds one live MirrorMaker 2 CR's fixed GET body
// carrying whatever the case sets under spec.
func liveMirror(t *testing.T, set func(spec map[string]any)) map[string]any {
	t.Helper()
	mirror := mirrorMaker2("172.18.0.2:32100")
	set(mirror.Object["spec"].(map[string]any))
	return liveReady(t, wireForm(t, mirror)).Object
}

// livePool builds the live KafkaNodePool's fixed GET body for one
// Kafka cluster — the rendered pool's wire form carrying whatever the
// case sets under spec.
func livePool(t *testing.T, kafka string, set func(spec map[string]any)) map[string]any {
	t.Helper()
	var pool *unstructured.Unstructured
	if kafka == SourceName {
		_, pool = sourceFixture(t)
	} else {
		_, pool = targetFixture(t)
	}
	set(pool.Object["spec"].(map[string]any))
	return pool.Object
}

// liveReady stamps one rendered object into its live converged shape:
// generation 1, observed, Ready.
func liveReady(t *testing.T, obj *unstructured.Unstructured) *unstructured.Unstructured {
	t.Helper()
	obj.Object["metadata"].(map[string]any)["generation"] = int64(1)
	obj.Object["status"] = map[string]any{
		"observedGeneration": int64(1),
		"conditions":         []any{map[string]any{"type": "Ready", "status": "True"}},
	}
	return obj
}

// foreignPool builds one live KafkaNodePool's body for a pool another
// manager owns: the rendered pool's shape under another name, labeled
// for the given Kafka cluster.
func foreignPool(t *testing.T, name, cluster string) map[string]any {
	t.Helper()
	_, pool := targetFixture(t)
	pool.Object["metadata"].(map[string]any)["name"] = name
	pool.Object["metadata"].(map[string]any)["labels"].(map[string]any)[clusterLabel] = cluster
	return wireForm(t, pool).Object
}

// convergedWorld fixes the reads a converged cluster serves: the
// Kafka CR Ready at its generation, the rendered pool carrying the
// benign foreign integer CPU limit beside the recipe's requests (a
// field another manager owns — the gate must read the pool and not
// refuse it), and the pool collection the gate lists — the rendered
// pool plus whatever extra pools the case stages.
func (a *fakeAPIServer) convergedWorld(t *testing.T, kafka string, extraPools ...map[string]any) {
	t.Helper()
	a.respond(kafkaPath(kafka), liveKafka(t, kafka, func(map[string]any) {}))
	pool := livePool(t, kafka, func(spec map[string]any) {
		spec["resources"].(map[string]any)["limits"] = map[string]any{"cpu": int64(1)}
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
			api.convergedWorld(t, tc.kafka, foreignPool(t, "someone-elses", "someone-elses-kafka"))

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

// TestDeployRefusesRetainedFieldsOnLiveObjects pins the adoption
// gate's refusals — the security and review rounds' findings:
// server-side apply owns exactly the fields its render carries, so an
// image override, an operand stanza, or a pod template another
// manager left on a live object survives the apply, and every wait
// would report Ready beside an image or pod the committed catalog
// never vouched for; and the operator reconciles every pool carrying
// the Kafka's cluster label into the Kafka, so a foreign pool with
// the label would add brokers beside the workloads this run applies.
// Every case refuses before anything is applied — including the
// MirrorMaker 2 cases, whose refusals land before the target Kafka's
// apply — and names the field, the precedence or behavior it drives,
// and the delete-and-recreate remedy.
func TestDeployRefusesRetainedFieldsOnLiveObjects(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stage   func(t *testing.T, api *fakeAPIServer)
		deploy  func(t *testing.T, api *fakeAPIServer) error
		refusal []string
	}{
		{
			name: "the live source Kafka carries a broker image override",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.convergedWorld(t, SourceName)
				api.respond(kafkaPath(SourceName), liveKafka(t, SourceName, func(spec map[string]any) {
					spec["kafka"].(map[string]any)["image"] = "quay.io/example/kafka:latest"
				}))
			},
			deploy: runDeploySource,
			refusal: []string{
				"the live Kafka " + olm.OperatorNamespace + "/" + SourceName + " carries spec.kafka.image",
				"takes precedence over the image the committed CSV pins",
				"delete the object",
				"ephemeral broker data",
			},
		},
		{
			name: "the live source Kafka carries a rack init image override",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.convergedWorld(t, SourceName)
				api.respond(kafkaPath(SourceName), liveKafka(t, SourceName, func(spec map[string]any) {
					spec["kafka"].(map[string]any)["brokerRackInitImage"] = "quay.io/example/init:latest"
				}))
			},
			deploy:  runDeploySource,
			refusal: []string{"carries spec.kafka.brokerRackInitImage", "takes precedence"},
		},
		{
			name: "the live source Kafka carries a retained entity-operator stanza — an empty stanza is refused like a filled one",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.convergedWorld(t, SourceName)
				api.respond(kafkaPath(SourceName), liveKafka(t, SourceName, func(spec map[string]any) {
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
			name: "the live source Kafka carries a Cruise Control operand stanza",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.convergedWorld(t, SourceName)
				api.respond(kafkaPath(SourceName), liveKafka(t, SourceName, func(spec map[string]any) {
					spec["cruiseControl"] = map[string]any{}
				}))
			},
			deploy:  runDeploySource,
			refusal: []string{"carries spec.cruiseControl", "a stanza this run does not render"},
		},
		{
			name: "the live source Kafka carries a Kafka Exporter operand stanza",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.convergedWorld(t, SourceName)
				api.respond(kafkaPath(SourceName), liveKafka(t, SourceName, func(spec map[string]any) {
					spec["kafkaExporter"] = map[string]any{}
				}))
			},
			deploy:  runDeploySource,
			refusal: []string{"carries spec.kafkaExporter"},
		},
		{
			name: "the live source Kafka carries a retained pod template — its volumes can mount OCI images",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.convergedWorld(t, SourceName)
				api.respond(kafkaPath(SourceName), liveKafka(t, SourceName, func(spec map[string]any) {
					spec["kafka"].(map[string]any)["template"] = map[string]any{"pod": map[string]any{
						"volumes": []any{map[string]any{
							"name":  "certs",
							"image": map[string]any{"reference": "quay.io/example/certs:latest"},
						}},
					}}
				}))
			},
			deploy: runDeploySource,
			refusal: []string{
				"the live Kafka " + olm.OperatorNamespace + "/" + SourceName + " carries spec.kafka.template.pod",
				"the operator copies a pod template's volumes into the pods it generates",
				"an OCI image",
				"delete the object",
				"ephemeral broker data",
			},
		},
		{
			name: "the live target Kafka carries a broker image override",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.convergedWorld(t, TargetName)
				api.respond(kafkaPath(TargetName), liveKafka(t, TargetName, func(spec map[string]any) {
					spec["kafka"].(map[string]any)["image"] = "quay.io/example/kafka:latest"
				}))
			},
			deploy:  runDeployTarget,
			refusal: []string{"carries spec.kafka.image"},
		},
		{
			name: "the live MirrorMaker 2 carries a Connect image override — the refusal lands before the target Kafka's apply",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.convergedWorld(t, TargetName)
				api.respond(mirrorPath(), liveMirror(t, func(spec map[string]any) {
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
				api.convergedWorld(t, TargetName)
				api.respond(mirrorPath(), liveMirror(t, func(spec map[string]any) {
					spec["clientRackInitImage"] = "quay.io/example/init:latest"
				}))
			},
			deploy:  runDeployTarget,
			refusal: []string{"carries spec.clientRackInitImage"},
		},
		{
			name: "the live MirrorMaker 2 carries a retained pod template",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.convergedWorld(t, TargetName)
				api.respond(mirrorPath(), liveMirror(t, func(spec map[string]any) {
					spec["template"] = map[string]any{"pod": map[string]any{
						"volumes": []any{map[string]any{
							"name":  "certs",
							"image": map[string]any{"reference": "quay.io/example/certs:latest"},
						}},
					}}
				}))
			},
			deploy: runDeployTarget,
			refusal: []string{
				"the live KafkaMirrorMaker2 " + olm.OperatorNamespace + "/" + MirrorName + " carries spec.template.pod",
				"the operator copies a pod template's volumes into the pods it generates",
				"delete the object",
			},
		},
		{
			name: "the live node pool carries a retained pod template — the pool is gated like every other kind",
			stage: func(t *testing.T, api *fakeAPIServer) {
				api.convergedWorld(t, SourceName)
				api.respond(nodePoolPath(), livePool(t, SourceName, func(spec map[string]any) {
					spec["template"] = map[string]any{"pod": map[string]any{
						"volumes": []any{map[string]any{
							"name":  "certs",
							"image": map[string]any{"reference": "quay.io/example/certs:latest"},
						}},
					}}
				}))
			},
			deploy: runDeploySource,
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
				api.convergedWorld(t, TargetName, foreignPool(t, "extra", TargetName))
			},
			deploy: runDeployTarget,
			refusal: []string{
				"the live KafkaNodePool " + olm.OperatorNamespace + "/extra is labeled " + clusterLabel + "=" + TargetName,
				"a pool this run does not render",
				"the operator reconciles every pool carrying that label",
				"delete the object",
				"ephemeral broker data",
			},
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
