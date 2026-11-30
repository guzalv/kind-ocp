package workload

import (
	"context"
	"net/netip"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/fake"
)

// readyResource builds one custom resource in wire form with the
// given generation, observedGeneration, and Ready condition.
func readyResource(t *testing.T, generation, observed int64, condition map[string]any) *unstructured.Unstructured {
	t.Helper()
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kafka.strimzi.io/v1",
		"kind":       "Kafka",
		"metadata":   map[string]any{"name": "fixture", "namespace": "strimzi", "generation": generation},
		"status": map[string]any{
			"observedGeneration": observed,
			"conditions":         []any{condition},
		},
	}}
	return wireForm(t, obj)
}

// TestResourceReadyReadsTheOperatorSignal pins the readiness reader:
// Ready=True satisfies the wait only at the generation the operator
// last reconciled (a stale True from a previous generation — a re-run
// that just changed the spec — never does), and a not-ready
// observation carries the condition's reason and message.
func TestResourceReadyReadsTheOperatorSignal(t *testing.T) {
	ready := func(status string, fields ...any) map[string]any {
		condition := map[string]any{"type": "Ready", "status": status}
		for i := 0; i+1 < len(fields); i += 2 {
			condition[fields[i].(string)] = fields[i+1]
		}
		return condition
	}
	for _, tc := range []struct {
		name  string
		obj   *unstructured.Unstructured
		ready bool
		why   string
	}{
		{
			name:  "Ready=True at the observed generation",
			obj:   readyResource(t, 1, 1, ready("True")),
			ready: true,
		},
		{
			name: "Ready=True from the previous generation — a re-run that just changed the spec",
			obj:  readyResource(t, 2, 1, ready("True")),
			why:  "waiting for generation 2 to be observed",
		},
		{
			name: "Ready=False with a reason and message",
			obj:  readyResource(t, 1, 1, ready("False", "reason", "ReconciliationInProgress", "message", "Pod fixture-kafka-0 is not ready")),
			why:  "ReconciliationInProgress",
		},
		{
			name: "no status at all — the operator has not reconciled yet",
			obj: wireForm(t, &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "kafka.strimzi.io/v1",
				"kind":       "Kafka",
				"metadata":   map[string]any{"name": "fixture", "namespace": "strimzi", "generation": int64(1)},
			}}),
			why: "waiting for generation 1 to be observed",
		},
		{
			name: "reconciled, but no Ready condition among the statuses",
			obj: wireForm(t, &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "kafka.strimzi.io/v1",
				"kind":       "Kafka",
				"metadata":   map[string]any{"name": "fixture", "namespace": "strimzi", "generation": int64(1)},
				"status": map[string]any{
					"observedGeneration": int64(1),
					"conditions":         []any{map[string]any{"type": "Warning", "status": "True"}},
				},
			}}),
			why: "no Ready condition yet",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, why := resourceReady(tc.obj)
			if got != tc.ready {
				t.Errorf("resourceReady = %v, want %v (why: %s)", got, tc.ready, why)
			}
			if tc.why != "" && !strings.Contains(why, tc.why) {
				t.Errorf("resourceReady's why = %q, want it to carry %q", why, tc.why)
			}
		})
	}
}

// node builds one node fixture.
func node(name string, labels map[string]string, addresses ...corev1.NodeAddress) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Status:     corev1.NodeStatus{Addresses: addresses},
	}
}

// poolPins is the settings a pool fixture pins — the spec fields the
// broker-pod evidence reads back on the running pods. Requests are
// this run's own render (strings); limits carry raw values, because
// the CRD accepts integer or string quantities and the API server
// keeps an integer as a JSON number — the shape an independently
// managed limit arrives in on the live pool.
type poolPins struct {
	jvmOptions map[string]string
	requests   map[string]string
	limits     map[string]any
}

// recipePins is the settings nodePool() renders: the kind-scale heap
// and requests the running brokers carry.
var recipePins = poolPins{
	jvmOptions: map[string]string{"-Xms": "512m", "-Xmx": "512m"},
	requests:   map[string]string{"cpu": "250m", "memory": "1Gi"},
}

// anyMap widens a string map to the any-valued form the unstructured
// fixtures carry.
func anyMap(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// poolFixture builds one KafkaNodePool in wire form with the given
// generation, observedGeneration, replica count, and pinned settings —
// the fields the cluster reader reads (the pool's status carries no
// conditions at all on the real operator, only the progress signals:
// observedGeneration and the label selector that names the broker
// pods).
func poolFixture(t *testing.T, generation, observed, replicas int64, pins poolPins) *unstructured.Unstructured {
	t.Helper()
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kafka.strimzi.io/v1",
		"kind":       "KafkaNodePool",
		"metadata":   map[string]any{"name": nodePoolName, "namespace": "strimzi", "generation": generation},
		"spec":       poolSpec(replicas, pins),
		"status": map[string]any{
			"observedGeneration": observed,
			"conditions":         []any{},
			"labelSelector":      "strimzi.io/pool=" + nodePoolName,
		},
	}}
	return wireForm(t, obj)
}

// brokerPodFixture builds one broker pod fixture in the shape the
// running brokers carry: a kafka container whose KAFKA_HEAP_OPTS env
// and resource requests carry the rendered pool settings, and the
// pod's own Ready condition.
func brokerPodFixture(heap string, requests map[string]string, ready bool) corev1.Pod {
	container := corev1.Container{Name: "kafka"}
	if heap != "" {
		container.Env = []corev1.EnvVar{{Name: "KAFKA_HEAP_OPTS", Value: heap}}
	}
	if len(requests) > 0 {
		list := corev1.ResourceList{}
		for resourceName, value := range requests {
			list[corev1.ResourceName(resourceName)] = resource.MustParse(value)
		}
		container.Resources = corev1.ResourceRequirements{Requests: list}
	}
	podReady := corev1.ConditionFalse
	if ready {
		podReady = corev1.ConditionTrue
	}
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "target-kafka-0", Namespace: "strimzi"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{container}},
		Status:     corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: podReady}}},
	}
}

// poolSpec builds one pool fixture's spec: the replica count and the
// pinned settings.
func poolSpec(replicas int64, pins poolPins) map[string]any {
	spec := map[string]any{"replicas": replicas}
	if len(pins.jvmOptions) > 0 {
		spec["jvmOptions"] = anyMap(pins.jvmOptions)
	}
	resources := map[string]any{}
	if len(pins.requests) > 0 {
		resources["requests"] = anyMap(pins.requests)
	}
	if len(pins.limits) > 0 {
		resources["limits"] = pins.limits
	}
	if len(resources) > 0 {
		spec["resources"] = resources
	}
	return spec
}

// renderedPoolFixture builds the node pool one run rendered, in wire
// form, pinning the given settings — the object whose pins the
// broker-pod evidence verifies on the running pods.
func renderedPoolFixture(t *testing.T, pins poolPins) *unstructured.Unstructured {
	t.Helper()
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": strimziAPIVersion,
		"kind":       "KafkaNodePool",
		"metadata":   map[string]any{"name": nodePoolName, "namespace": "strimzi"},
		"spec":       poolSpec(1, pins),
	}}
	return wireForm(t, obj)
}

// podSetFixture builds one StrimziPodSet in wire form with the given
// generation and status counts — the operator's own controller for a
// pool's broker pods, observed live to report observedGeneration,
// pods, currentPods (pods at the current revision), and readyPods.
func podSetFixture(t *testing.T, generation, observed, pods, current, ready int64) *unstructured.Unstructured {
	t.Helper()
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "core.strimzi.io/v1",
		"kind":       "StrimziPodSet",
		"metadata":   map[string]any{"name": "fixture-kafka", "namespace": "strimzi", "generation": generation},
		"spec":       map[string]any{"pods": []any{}},
		"status": map[string]any{
			"observedGeneration": observed,
			"pods":               pods,
			"currentPods":        current,
			"readyPods":          ready,
		},
	}}
	return wireForm(t, obj)
}

// TestKafkaClusterReadyReadsPoolAndBrokerPods pins the Kafka cluster
// reader: Ready is satisfied only when the Kafka CR is Ready at its
// generation, the node pool is observed at its generation, every
// broker the pool demands is at the pod set's current revision and
// ready, and the running broker pods run the settings the run
// rendered. The regressions the table must hold: a pool-only change
// never touches the Kafka CR (observed live: the CR stayed generation
// 1, Ready=True, through a pool heap change), so the old Kafka-only
// reader accepted it while the broker still ran the old settings; and
// the operator writes the pool's status before it re-renders the pod
// set (read in the pinned operator's bytecode), so the statuses can
// all report green while the old broker is still serving — only the
// broker's own rendered settings close that window. The rendered pool
// is the settings' source of truth: a live-pool field the run does
// not render never holds the wait (an independently managed integer
// resource limit is valid per the CRD and unread), while a live pool
// drifted away from the render still does. An unchanged re-run is a
// no-op: every object already current, the reader satisfied on the
// first poll; a pool change that renders what the broker already runs
// satisfies the reader with no roll demanded.
func TestKafkaClusterReadyReadsPoolAndBrokerPods(t *testing.T) {
	ready := func() map[string]any { return map[string]any{"type": "Ready", "status": "True"} }
	// runningRecipe is the broker the recipe's pool pins, rendered.
	runningRecipe := func() []corev1.Pod {
		return []corev1.Pod{brokerPodFixture("-Xms512m -Xmx512m", recipePins.requests, true)}
	}
	for _, tc := range []struct {
		name     string
		kafka    func(t *testing.T) *unstructured.Unstructured
		rendered func(t *testing.T) *unstructured.Unstructured
		pool     func(t *testing.T) *unstructured.Unstructured
		podSet   func(t *testing.T) *unstructured.Unstructured
		pods     []corev1.Pod
		ready    bool
		why      string
	}{
		{
			name:     "everything current — an unchanged re-run after a Kafka spec change converged",
			kafka:    func(t *testing.T) *unstructured.Unstructured { return readyResource(t, 2, 2, ready()) },
			rendered: func(t *testing.T) *unstructured.Unstructured { return renderedPoolFixture(t, recipePins) },
			pool:     func(t *testing.T) *unstructured.Unstructured { return poolFixture(t, 1, 1, 1, recipePins) },
			podSet:   func(t *testing.T) *unstructured.Unstructured { return podSetFixture(t, 1, 1, 1, 1, 1) },
			pods:     runningRecipe(),
			ready:    true,
		},
		{
			name:  "pool observed at its new generation, pod set still at the previous one with every count current, the old broker still serving — the window between the pool's status write and the pod set's re-render",
			kafka: func(t *testing.T) *unstructured.Unstructured { return readyResource(t, 1, 1, ready()) },
			rendered: func(t *testing.T) *unstructured.Unstructured {
				return renderedPoolFixture(t, poolPins{jvmOptions: map[string]string{"-Xms": "516m", "-Xmx": "516m"}, requests: recipePins.requests})
			},
			pool: func(t *testing.T) *unstructured.Unstructured {
				return poolFixture(t, 2, 2, 1, poolPins{jvmOptions: map[string]string{"-Xms": "516m", "-Xmx": "516m"}, requests: recipePins.requests})
			},
			podSet: func(t *testing.T) *unstructured.Unstructured { return podSetFixture(t, 1, 1, 1, 1, 1) },
			pods:   runningRecipe(),
			why:    "JVM heap -Xms516m -Xmx516m (runs -Xms512m -Xmx512m)",
		},
		{
			name:  "pool change the operator has not observed — the Kafka CR's stale Ready must not satisfy the wait",
			kafka: func(t *testing.T) *unstructured.Unstructured { return readyResource(t, 1, 1, ready()) },
			rendered: func(t *testing.T) *unstructured.Unstructured {
				return renderedPoolFixture(t, poolPins{jvmOptions: map[string]string{"-Xms": "516m", "-Xmx": "516m"}, requests: recipePins.requests})
			},
			pool: func(t *testing.T) *unstructured.Unstructured {
				return poolFixture(t, 2, 1, 1, poolPins{jvmOptions: map[string]string{"-Xms": "516m", "-Xmx": "516m"}, requests: recipePins.requests})
			},
			podSet: func(t *testing.T) *unstructured.Unstructured {
				return podSetFixture(t, 1, 1, 1, 1, 1)
			},
			pods: runningRecipe(),
			why:  "waiting for the node pool's generation 2 to be observed",
		},
		{
			name:  "pool observed, broker still on the old settings — currentPods behind",
			kafka: func(t *testing.T) *unstructured.Unstructured { return readyResource(t, 1, 1, ready()) },
			rendered: func(t *testing.T) *unstructured.Unstructured {
				return renderedPoolFixture(t, poolPins{jvmOptions: map[string]string{"-Xms": "516m", "-Xmx": "516m"}, requests: recipePins.requests})
			},
			pool: func(t *testing.T) *unstructured.Unstructured {
				return poolFixture(t, 2, 2, 1, poolPins{jvmOptions: map[string]string{"-Xms": "516m", "-Xmx": "516m"}, requests: recipePins.requests})
			},
			podSet: func(t *testing.T) *unstructured.Unstructured {
				return podSetFixture(t, 2, 2, 1, 0, 1)
			},
			pods: runningRecipe(),
			why:  "waiting for every broker pod at the pod set's current revision (0 of 1)",
		},
		{
			name:  "broker rolled but not Ready yet",
			kafka: func(t *testing.T) *unstructured.Unstructured { return readyResource(t, 1, 1, ready()) },
			rendered: func(t *testing.T) *unstructured.Unstructured {
				return renderedPoolFixture(t, poolPins{jvmOptions: map[string]string{"-Xms": "516m", "-Xmx": "516m"}, requests: recipePins.requests})
			},
			pool: func(t *testing.T) *unstructured.Unstructured {
				return poolFixture(t, 2, 2, 1, poolPins{jvmOptions: map[string]string{"-Xms": "516m", "-Xmx": "516m"}, requests: recipePins.requests})
			},
			podSet: func(t *testing.T) *unstructured.Unstructured {
				return podSetFixture(t, 2, 2, 1, 1, 0)
			},
			pods: []corev1.Pod{brokerPodFixture("-Xms516m -Xmx516m", recipePins.requests, false)},
			why:  "waiting for every broker pod Ready (0 of 1)",
		},
		{
			name:  "pod set generation the operator has not reconciled",
			kafka: func(t *testing.T) *unstructured.Unstructured { return readyResource(t, 1, 1, ready()) },
			rendered: func(t *testing.T) *unstructured.Unstructured {
				return renderedPoolFixture(t, poolPins{jvmOptions: map[string]string{"-Xms": "516m", "-Xmx": "516m"}, requests: recipePins.requests})
			},
			pool: func(t *testing.T) *unstructured.Unstructured {
				return poolFixture(t, 2, 2, 1, poolPins{jvmOptions: map[string]string{"-Xms": "516m", "-Xmx": "516m"}, requests: recipePins.requests})
			},
			podSet: func(t *testing.T) *unstructured.Unstructured {
				return podSetFixture(t, 2, 1, 1, 1, 1)
			},
			pods: runningRecipe(),
			why:  "waiting for the broker pod set's generation 2 to be observed",
		},
		{
			name:  "broker pod gone — the pod set manages fewer pods than the pool demands",
			kafka: func(t *testing.T) *unstructured.Unstructured { return readyResource(t, 1, 1, ready()) },
			rendered: func(t *testing.T) *unstructured.Unstructured {
				return renderedPoolFixture(t, recipePins)
			},
			pool: func(t *testing.T) *unstructured.Unstructured { return poolFixture(t, 1, 1, 1, recipePins) },
			podSet: func(t *testing.T) *unstructured.Unstructured {
				return podSetFixture(t, 1, 1, 0, 0, 0)
			},
			pods: nil,
			why:  "waiting for the broker pod set to manage 1 pods (manages 0)",
		},
		{
			name:  "Kafka spec change — the CR's own stale Ready",
			kafka: func(t *testing.T) *unstructured.Unstructured { return readyResource(t, 2, 1, ready()) },
			rendered: func(t *testing.T) *unstructured.Unstructured {
				return renderedPoolFixture(t, recipePins)
			},
			pool: func(t *testing.T) *unstructured.Unstructured { return poolFixture(t, 1, 1, 1, recipePins) },
			podSet: func(t *testing.T) *unstructured.Unstructured {
				return podSetFixture(t, 1, 1, 1, 1, 1)
			},
			pods: runningRecipe(),
			why:  "waiting for generation 2 to be observed",
		},
		{
			name:  "pool carries no replicas — the broker count to wait for is unknown",
			kafka: func(t *testing.T) *unstructured.Unstructured { return readyResource(t, 1, 1, ready()) },
			rendered: func(t *testing.T) *unstructured.Unstructured {
				return renderedPoolFixture(t, recipePins)
			},
			pool: func(t *testing.T) *unstructured.Unstructured { return poolFixture(t, 1, 1, 0, recipePins) },
			podSet: func(t *testing.T) *unstructured.Unstructured {
				return podSetFixture(t, 1, 1, 0, 0, 0)
			},
			pods: nil,
			why:  "carries no spec.replicas",
		},
		{
			name:  "pool changed to what the ready broker already runs — no roll demanded",
			kafka: func(t *testing.T) *unstructured.Unstructured { return readyResource(t, 1, 1, ready()) },
			rendered: func(t *testing.T) *unstructured.Unstructured {
				return renderedPoolFixture(t, recipePins)
			},
			pool: func(t *testing.T) *unstructured.Unstructured { return poolFixture(t, 2, 2, 1, recipePins) },
			podSet: func(t *testing.T) *unstructured.Unstructured {
				return podSetFixture(t, 1, 1, 1, 1, 1)
			},
			pods:  runningRecipe(),
			ready: true,
		},
		{
			name:  "pod set counts claim ready, the broker pod's own condition does not",
			kafka: func(t *testing.T) *unstructured.Unstructured { return readyResource(t, 1, 1, ready()) },
			rendered: func(t *testing.T) *unstructured.Unstructured {
				return renderedPoolFixture(t, recipePins)
			},
			pool: func(t *testing.T) *unstructured.Unstructured { return poolFixture(t, 1, 1, 1, recipePins) },
			podSet: func(t *testing.T) *unstructured.Unstructured {
				return podSetFixture(t, 1, 1, 1, 1, 1)
			},
			pods: []corev1.Pod{brokerPodFixture("-Xms512m -Xmx512m", recipePins.requests, false)},
			why:  "waiting for the broker pod target-kafka-0 Ready",
		},
		{
			name:  "broker runs the rendered heap, a drifted resource request",
			kafka: func(t *testing.T) *unstructured.Unstructured { return readyResource(t, 1, 1, ready()) },
			rendered: func(t *testing.T) *unstructured.Unstructured {
				return renderedPoolFixture(t, recipePins)
			},
			pool: func(t *testing.T) *unstructured.Unstructured { return poolFixture(t, 1, 1, 1, recipePins) },
			podSet: func(t *testing.T) *unstructured.Unstructured {
				return podSetFixture(t, 1, 1, 1, 1, 1)
			},
			pods: []corev1.Pod{brokerPodFixture("-Xms512m -Xmx512m", map[string]string{"cpu": "500m", "memory": "1Gi"}, true)},
			why:  "waiting for the broker pod target-kafka-0 to run the rendered cpu request 250m (runs 500m)",
		},
		{
			name:  "rendered pool pins a heap, the broker pod carries no KAFKA_HEAP_OPTS",
			kafka: func(t *testing.T) *unstructured.Unstructured { return readyResource(t, 1, 1, ready()) },
			rendered: func(t *testing.T) *unstructured.Unstructured {
				return renderedPoolFixture(t, recipePins)
			},
			pool: func(t *testing.T) *unstructured.Unstructured { return poolFixture(t, 1, 1, 1, recipePins) },
			podSet: func(t *testing.T) *unstructured.Unstructured {
				return podSetFixture(t, 1, 1, 1, 1, 1)
			},
			pods: []corev1.Pod{brokerPodFixture("", recipePins.requests, true)},
			why:  "no KAFKA_HEAP_OPTS",
		},
		{
			name:  "rendered pool pins neither heap nor resources — nothing to verify on the pod but count and readiness",
			kafka: func(t *testing.T) *unstructured.Unstructured { return readyResource(t, 1, 1, ready()) },
			rendered: func(t *testing.T) *unstructured.Unstructured {
				return renderedPoolFixture(t, poolPins{})
			},
			pool: func(t *testing.T) *unstructured.Unstructured { return poolFixture(t, 1, 1, 1, poolPins{}) },
			podSet: func(t *testing.T) *unstructured.Unstructured {
				return podSetFixture(t, 1, 1, 1, 1, 1)
			},
			pods:  []corev1.Pod{brokerPodFixture("", nil, true)},
			ready: true,
		},
		{
			name:  "the pool demands two brokers, the selector finds one",
			kafka: func(t *testing.T) *unstructured.Unstructured { return readyResource(t, 1, 1, ready()) },
			rendered: func(t *testing.T) *unstructured.Unstructured {
				return renderedPoolFixture(t, recipePins)
			},
			pool: func(t *testing.T) *unstructured.Unstructured { return poolFixture(t, 1, 1, 2, recipePins) },
			podSet: func(t *testing.T) *unstructured.Unstructured {
				return podSetFixture(t, 1, 1, 2, 2, 2)
			},
			pods: runningRecipe(),
			why:  "waiting for the node pool's 2 broker pods (found 1)",
		},
		{
			name:  "the live pool carries an independently managed integer resource limit — valid per the CRD, not this run's render, never read",
			kafka: func(t *testing.T) *unstructured.Unstructured { return readyResource(t, 1, 1, ready()) },
			rendered: func(t *testing.T) *unstructured.Unstructured {
				return renderedPoolFixture(t, recipePins)
			},
			pool: func(t *testing.T) *unstructured.Unstructured {
				return poolFixture(t, 1, 1, 1, poolPins{jvmOptions: recipePins.jvmOptions, requests: recipePins.requests, limits: map[string]any{"cpu": int64(1)}})
			},
			podSet: func(t *testing.T) *unstructured.Unstructured {
				return podSetFixture(t, 1, 1, 1, 1, 1)
			},
			pods:  runningRecipe(),
			ready: true,
		},
		{
			name:  "live pool drifted from the render after the apply — the wait still holds for this run's settings",
			kafka: func(t *testing.T) *unstructured.Unstructured { return readyResource(t, 2, 2, ready()) },
			rendered: func(t *testing.T) *unstructured.Unstructured {
				return renderedPoolFixture(t, recipePins)
			},
			pool: func(t *testing.T) *unstructured.Unstructured {
				return poolFixture(t, 3, 3, 1, poolPins{jvmOptions: map[string]string{"-Xms": "516m", "-Xmx": "516m"}, requests: recipePins.requests})
			},
			podSet: func(t *testing.T) *unstructured.Unstructured {
				return podSetFixture(t, 3, 3, 1, 1, 1)
			},
			pods: []corev1.Pod{brokerPodFixture("-Xms516m -Xmx516m", recipePins.requests, true)},
			why:  "rendered JVM heap -Xms512m -Xmx512m (runs -Xms516m -Xmx516m)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings, err := renderedBrokerSettings(tc.rendered(t))
			if err != nil {
				t.Fatalf("renderedBrokerSettings: %v", err)
			}
			got, why := kafkaClusterReady(tc.kafka(t), tc.pool(t), tc.podSet(t), tc.pods, settings)
			if got != tc.ready {
				t.Errorf("kafkaClusterReady = %v, want %v (why: %s)", got, tc.ready, why)
			}
			if tc.why != "" && !strings.Contains(why, tc.why) {
				t.Errorf("kafkaClusterReady's why = %q, want it to carry %q", why, tc.why)
			}
		})
	}
}

// TestRenderedBrokerSettingsReadTheRenderedPool pins the settings
// source: the heap flags and resource requests are parsed out of the
// pool the run rendered — the recipe's own string content — and a
// value that is not a string is a renderer bug that fails the deploy
// loudly before any wait.
func TestRenderedBrokerSettingsReadTheRenderedPool(t *testing.T) {
	t.Run("the recipe's rendered pool", func(t *testing.T) {
		settings, err := renderedBrokerSettings(renderedPoolFixture(t, recipePins))
		if err != nil {
			t.Fatalf("renderedBrokerSettings: %v", err)
		}
		wantHeap := map[string]string{"-Xms": "512m", "-Xmx": "512m"}
		if len(settings.heap) != len(wantHeap) {
			t.Fatalf("heap flags = %v, want %v", settings.heap, wantHeap)
		}
		for flag, want := range wantHeap {
			if got := settings.heap[flag]; got != want {
				t.Errorf("heap flag %s = %q, want %q", flag, got, want)
			}
		}
		wantCPU := resource.MustParse("250m")
		wantMemory := resource.MustParse("1Gi")
		if got := settings.requests[corev1.ResourceCPU]; !got.Equal(wantCPU) {
			t.Errorf("cpu request = %s, want %s", got.String(), wantCPU.String())
		}
		if got := settings.requests[corev1.ResourceMemory]; !got.Equal(wantMemory) {
			t.Errorf("memory request = %s, want %s", got.String(), wantMemory.String())
		}
		if len(settings.requests) != 2 {
			t.Errorf("requests = %v, want exactly cpu and memory", settings.requests)
		}
	})
	t.Run("a rendered pool pinning nothing verifies nothing", func(t *testing.T) {
		settings, err := renderedBrokerSettings(renderedPoolFixture(t, poolPins{}))
		if err != nil {
			t.Fatalf("renderedBrokerSettings: %v", err)
		}
		if len(settings.heap) != 0 || len(settings.requests) != 0 {
			t.Errorf("settings = %+v, want nothing pinned", settings)
		}
	})
	t.Run("a rendered request that is not a string fails loudly — the renderer's own bug", func(t *testing.T) {
		obj := wireForm(t, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": strimziAPIVersion,
			"kind":       "KafkaNodePool",
			"metadata":   map[string]any{"name": nodePoolName, "namespace": "strimzi"},
			"spec": map[string]any{
				"resources": map[string]any{"requests": map[string]any{"cpu": int64(1)}},
			},
		}})
		if _, err := renderedBrokerSettings(obj); err == nil {
			t.Fatal("renderedBrokerSettings accepted a non-string request value — the rendered pool is this package's own content and must fail loudly")
		}
	})
}

// TestRenderedPoolPicksThePoolToVerify pins the plumbing: the Kafka
// wait verifies the pins of the KafkaNodePool the run applied, and a
// rendered workload without one fails the deploy loudly instead of
// waiting on settings it cannot name.
func TestRenderedPoolPicksThePoolToVerify(t *testing.T) {
	pool, err := renderedPool(targetObjects())
	if err != nil {
		t.Fatalf("renderedPool: %v", err)
	}
	if pool.GetKind() != "KafkaNodePool" || pool.GetName() != nodePoolName {
		t.Errorf("renderedPool picked the %s %s, want the KafkaNodePool %s", pool.GetKind(), pool.GetName(), nodePoolName)
	}
	if _, err := renderedPool([]*unstructured.Unstructured{targetKafka()}); err == nil {
		t.Error("renderedPool accepted a rendered workload carrying no KafkaNodePool")
	}
}

// TestPodSetNamePinsTheConvention pins the object path the cluster
// wait reads: the operator names a pool's pod set `<cluster>-<pool>`,
// the same naming family as the bootstrap service.
func TestPodSetNamePinsTheConvention(t *testing.T) {
	for kafka, want := range map[string]string{SourceName: "source-kafka", TargetName: "target-kafka"} {
		if got := podSetName(kafka); got != want {
			t.Errorf("podSetName(%q) = %q, want %q", kafka, got, want)
		}
	}
}

// TestControlPlaneNodeAddressPrefersIPv4OnADualStackNode pins the
// address the cross-cluster listener advertises: the control-plane
// node's internal IPv4 address on the kind network, with IPv6 as the
// fallback — the same address the stackrox example's Sensors and
// verify's cross-cluster check use.
func TestControlPlaneNodeAddressPrefersIPv4OnADualStackNode(t *testing.T) {
	cs := fake.NewSimpleClientset(
		node("worker", map[string]string{"node-role.kubernetes.io/worker": ""}, corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "10.0.0.9"}),
		node("control-plane", map[string]string{"node-role.kubernetes.io/control-plane": ""},
			corev1.NodeAddress{Type: corev1.NodeHostName, Address: "control-plane"},
			corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "fc00:f853:ccd:e793::2"},
			corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "172.18.0.2"}),
	)
	addr, err := controlPlaneNodeAddress(context.Background(), cs)
	if err != nil {
		t.Fatalf("controlPlaneNodeAddress = %v", err)
	}
	if addr.String() != "172.18.0.2" {
		t.Errorf("controlPlaneNodeAddress = %q, want the IPv4 address", addr)
	}
}

// TestControlPlaneNodeAddressFallsBackToIPv6 pins the fallback and the
// host forms it composes: an IPv6-only node yields the bracketed
// listener host and endpoint a Kafka advertised listener needs, and
// the bootstrap endpoint carries the pinned NodePort.
func TestControlPlaneNodeAddressFallsBackToIPv6(t *testing.T) {
	cs := fake.NewSimpleClientset(
		node("control-plane", map[string]string{"node-role.kubernetes.io/control-plane": ""},
			corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "fc00:f853:ccd:e793::2"}),
	)
	addr, err := controlPlaneNodeAddress(context.Background(), cs)
	if err != nil {
		t.Fatalf("controlPlaneNodeAddress = %v", err)
	}
	if got := listenerHost(addr); got != "[fc00:f853:ccd:e793::2]" {
		t.Errorf("listenerHost = %q, want the IPv6 address bracketed (the advertised.listeners host:port form)", got)
	}
	if got := bootstrapEndpoint(addr); got != "[fc00:f853:ccd:e793::2]:32100" {
		t.Errorf("bootstrapEndpoint = %q, want the bracketed address with the pinned bootstrap NodePort", got)
	}
}

// TestControlPlaneNodeAddressFailsWithoutAnAddress pins the refusal:
// a node that reports no internal address cannot carry the
// cross-cluster listener's advertisement.
func TestControlPlaneNodeAddressFailsWithoutAnAddress(t *testing.T) {
	cs := fake.NewSimpleClientset(
		node("control-plane", map[string]string{"node-role.kubernetes.io/control-plane": ""}),
	)
	if _, err := controlPlaneNodeAddress(context.Background(), cs); err == nil {
		t.Fatal("controlPlaneNodeAddress succeeded with no address to report")
	}
}

// TestBootstrapEndpointComposesThePinnedPort pins the endpoint the
// targets' MirrorMaker 2 dial: the node address and the pinned
// bootstrap NodePort, bare for IPv4.
func TestBootstrapEndpointComposesThePinnedPort(t *testing.T) {
	if got := bootstrapEndpoint(netip.MustParseAddr("172.18.0.2")); got != "172.18.0.2:32100" {
		t.Errorf("bootstrapEndpoint = %q, want 172.18.0.2:32100", got)
	}
}
