package workload

import (
	"context"
	"net/netip"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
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

// poolFixture builds one KafkaNodePool in wire form with the given
// generation, observedGeneration, and replica count — the fields the
// cluster reader reads (the pool's status carries no conditions at
// all on the real operator).
func poolFixture(t *testing.T, generation, observed, replicas int64) *unstructured.Unstructured {
	t.Helper()
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kafka.strimzi.io/v1",
		"kind":       "KafkaNodePool",
		"metadata":   map[string]any{"name": nodePoolName, "namespace": "strimzi", "generation": generation},
		"spec":       map[string]any{"replicas": replicas},
		"status":     map[string]any{"observedGeneration": observed, "conditions": []any{}},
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
// generation, the node pool is observed at its generation, and every
// broker the pool demands is at the pod set's current revision and
// ready. The regression the table must hold: a pool-only change never
// touches the Kafka CR (observed live: the CR stayed generation 1,
// Ready=True, through a pool heap change), so the old Kafka-only
// reader accepted it while the broker still ran the old settings —
// the pool's observedGeneration and the pod set's counts hold the
// wait instead. An unchanged re-run is a no-op: every object already
// current, the reader satisfied on the first poll.
func TestKafkaClusterReadyReadsPoolAndBrokerPods(t *testing.T) {
	ready := func() map[string]any { return map[string]any{"type": "Ready", "status": "True"} }
	for _, tc := range []struct {
		name   string
		kafka  func(t *testing.T) *unstructured.Unstructured
		pool   func(t *testing.T) *unstructured.Unstructured
		podSet func(t *testing.T) *unstructured.Unstructured
		ready  bool
		why    string
	}{
		{
			name:   "everything current — an unchanged re-run after a Kafka spec change converged",
			kafka:  func(t *testing.T) *unstructured.Unstructured { return readyResource(t, 2, 2, ready()) },
			pool:   func(t *testing.T) *unstructured.Unstructured { return poolFixture(t, 1, 1, 1) },
			podSet: func(t *testing.T) *unstructured.Unstructured { return podSetFixture(t, 1, 1, 1, 1, 1) },
			ready:  true,
		},
		{
			name:  "pool change the operator has not observed — the Kafka CR's stale Ready must not satisfy the wait",
			kafka: func(t *testing.T) *unstructured.Unstructured { return readyResource(t, 1, 1, ready()) },
			pool:  func(t *testing.T) *unstructured.Unstructured { return poolFixture(t, 2, 1, 1) },
			podSet: func(t *testing.T) *unstructured.Unstructured {
				return podSetFixture(t, 1, 1, 1, 1, 1)
			},
			why: "waiting for the node pool's generation 2 to be observed",
		},
		{
			name:  "pool observed, broker still on the old settings — currentPods behind",
			kafka: func(t *testing.T) *unstructured.Unstructured { return readyResource(t, 1, 1, ready()) },
			pool:  func(t *testing.T) *unstructured.Unstructured { return poolFixture(t, 2, 2, 1) },
			podSet: func(t *testing.T) *unstructured.Unstructured {
				return podSetFixture(t, 2, 2, 1, 0, 1)
			},
			why: "waiting for every broker pod at the pod set's current revision (0 of 1)",
		},
		{
			name:  "broker rolled but not Ready yet",
			kafka: func(t *testing.T) *unstructured.Unstructured { return readyResource(t, 1, 1, ready()) },
			pool:  func(t *testing.T) *unstructured.Unstructured { return poolFixture(t, 2, 2, 1) },
			podSet: func(t *testing.T) *unstructured.Unstructured {
				return podSetFixture(t, 2, 2, 1, 1, 0)
			},
			why: "waiting for every broker pod Ready (0 of 1)",
		},
		{
			name:  "pod set generation the operator has not reconciled",
			kafka: func(t *testing.T) *unstructured.Unstructured { return readyResource(t, 1, 1, ready()) },
			pool:  func(t *testing.T) *unstructured.Unstructured { return poolFixture(t, 2, 2, 1) },
			podSet: func(t *testing.T) *unstructured.Unstructured {
				return podSetFixture(t, 2, 1, 1, 1, 1)
			},
			why: "waiting for the broker pod set's generation 2 to be observed",
		},
		{
			name:  "broker pod gone — the pod set manages fewer pods than the pool demands",
			kafka: func(t *testing.T) *unstructured.Unstructured { return readyResource(t, 1, 1, ready()) },
			pool:  func(t *testing.T) *unstructured.Unstructured { return poolFixture(t, 1, 1, 1) },
			podSet: func(t *testing.T) *unstructured.Unstructured {
				return podSetFixture(t, 1, 1, 0, 0, 0)
			},
			why: "waiting for the broker pod set to manage 1 pods (manages 0)",
		},
		{
			name:  "Kafka spec change — the CR's own stale Ready",
			kafka: func(t *testing.T) *unstructured.Unstructured { return readyResource(t, 2, 1, ready()) },
			pool:  func(t *testing.T) *unstructured.Unstructured { return poolFixture(t, 1, 1, 1) },
			podSet: func(t *testing.T) *unstructured.Unstructured {
				return podSetFixture(t, 1, 1, 1, 1, 1)
			},
			why: "waiting for generation 2 to be observed",
		},
		{
			name:  "pool carries no replicas — the broker count to wait for is unknown",
			kafka: func(t *testing.T) *unstructured.Unstructured { return readyResource(t, 1, 1, ready()) },
			pool:  func(t *testing.T) *unstructured.Unstructured { return poolFixture(t, 1, 1, 0) },
			podSet: func(t *testing.T) *unstructured.Unstructured {
				return podSetFixture(t, 1, 1, 0, 0, 0)
			},
			why: "carries no spec.replicas",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, why := kafkaClusterReady(tc.kafka(t), tc.pool(t), tc.podSet(t))
			if got != tc.ready {
				t.Errorf("kafkaClusterReady = %v, want %v (why: %s)", got, tc.ready, why)
			}
			if tc.why != "" && !strings.Contains(why, tc.why) {
				t.Errorf("kafkaClusterReady's why = %q, want it to carry %q", why, tc.why)
			}
		})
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
