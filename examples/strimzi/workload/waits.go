package workload

import (
	"context"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/guzalv/kind-ocp/examples/strimzi/olm"
	"github.com/guzalv/kind-ocp/internal/kube"
)

// The custom resources the workloads live in, as resource paths: the
// kinds have no typed Go types in this module, so the waits read them
// through the dynamic client. A Kafka cluster's readiness is observed
// across three of them — the Kafka CR, its node pool, and the pool's
// StrimziPodSet — because a pool-only change never touches the Kafka
// CR (observed live: a pool heap change left the Kafka CR at
// generation 1, Ready=True, while the broker rolled) and the pool's
// own status carries no conditions at all. The StrimziPodSet is the
// operator's own controller for a pool's broker pods; its status
// counts the pods at the pod set's current revision — the evidence a
// broker has rolled to the pool's current settings — and the pods
// that are ready. The MirrorMaker 2 CR needs none of that: it owns
// no pools, so its wait reads the CR alone.
var (
	kafkaGVR = schema.GroupVersionResource{
		Group: "kafka.strimzi.io", Version: "v1", Resource: "kafkas",
	}
	nodePoolGVR = schema.GroupVersionResource{
		Group: "kafka.strimzi.io", Version: "v1", Resource: "kafkanodepools",
	}
	podSetGVR = schema.GroupVersionResource{
		Group: "core.strimzi.io", Version: "v1", Resource: "strimzipodsets",
	}
	mirrorGVR = schema.GroupVersionResource{
		Group: "kafka.strimzi.io", Version: "v1", Resource: "kafkamirrormaker2s",
	}
)

// waitForKafkaCluster waits for one deployed Kafka cluster to report
// itself Ready across every object that carries its state: the Kafka
// CR (Ready at its generation), the node pool this example renders
// (observed at its generation), and the pool's StrimziPodSet (every
// broker the pool's replica count demands, at the pod set's current
// revision, and ready). The pool and the pod set are read after the
// Kafka CR on every poll, in that order: a pool's observedGeneration
// is the generation the operator last reconciled — its resource
// writes, the pool's pod set among them, precede that status — so a
// poll that observes the pool's generation has already observed the
// pod set that generation renders. A pool-only change — the only
// change that leaves the Kafka CR's status untouched — is held by the
// pool's observedGeneration until the operator sees it, then by the
// pod set's counts until the broker has rolled and is Ready again.
func waitForKafkaCluster(ctx context.Context, dyn dynamic.Interface, kafka string, timeout time.Duration) error {
	return kube.WaitForCondition(ctx, timeout,
		fmt.Sprintf("the Kafka cluster %s/%s becoming Ready (Kafka CR, node pool, broker pods)", olm.OperatorNamespace, kafka),
		fmt.Sprintf("the Kafka cluster %s/%s did not become Ready — read the Kafka CR's conditions, the node pool's observedGeneration, the StrimziPodSet's pod counts, and the operator pod's logs; the cluster is left in place for debugging (kind-ocp delete cleans up)", olm.OperatorNamespace, kafka),
		func(ctx context.Context) (bool, string) {
			read := func(gvr schema.GroupVersionResource, name string) (*unstructured.Unstructured, error) {
				return dyn.Resource(gvr).Namespace(olm.OperatorNamespace).Get(ctx, name, metav1.GetOptions{})
			}
			kafkaObj, err := read(kafkaGVR, kafka)
			if err != nil {
				return false, fmt.Sprintf("reading the Kafka %s/%s: %v", olm.OperatorNamespace, kafka, err)
			}
			pool, err := read(nodePoolGVR, nodePoolName)
			if err != nil {
				return false, fmt.Sprintf("reading the KafkaNodePool %s/%s: %v", olm.OperatorNamespace, nodePoolName, err)
			}
			podSet, err := read(podSetGVR, podSetName(kafka))
			if err != nil {
				return false, fmt.Sprintf("reading the StrimziPodSet %s/%s: %v", olm.OperatorNamespace, podSetName(kafka), err)
			}
			return kafkaClusterReady(kafkaObj, pool, podSet)
		})
}

// kafkaClusterReady reports whether one Kafka cluster reports itself
// Ready at every generation its objects carry, and why not when it
// does not. The three objects are read in the order they are passed:
// the Kafka CR's Ready at its generation, the pool's observed at its
// generation, then the pod set's brokers current and ready — so the
// first object whose state is stale names the hold.
func kafkaClusterReady(kafka, pool, podSet *unstructured.Unstructured) (bool, string) {
	if ready, why := resourceReady(kafka); !ready {
		return false, why
	}
	if ready, why := poolObservedAtGeneration(pool); !ready {
		return false, why
	}
	replicas, _, _ := unstructured.NestedInt64(pool.Object, "spec", "replicas")
	if replicas <= 0 {
		return false, fmt.Sprintf("the node pool %s/%s carries no spec.replicas — the broker count to wait for is unknown", olm.OperatorNamespace, pool.GetName())
	}
	return podSetRolledOut(podSet, replicas)
}

// poolObservedAtGeneration reports whether the operator has observed
// the node pool's current generation. The pool's status carries no
// conditions at all (observed live: conditions is empty, with
// replicas, nodeIds, clusterId, observedGeneration, labelSelector),
// so the generation is the pool's own progress signal — the same
// discipline the Kafka CR's reader applies.
func poolObservedAtGeneration(pool *unstructured.Unstructured) (bool, string) {
	generation, _, _ := unstructured.NestedInt64(pool.Object, "metadata", "generation")
	observed, _, _ := unstructured.NestedInt64(pool.Object, "status", "observedGeneration")
	if generation > 0 && observed < generation {
		return false, fmt.Sprintf("waiting for the node pool's generation %d to be observed (observed %d)", generation, observed)
	}
	return true, ""
}

// podSetRolledOut reports whether the pool's StrimziPodSet has every
// broker the pool's replica count demands, at the pod set's current
// revision, and ready. currentPods counts the pods the operator last
// reconciled at the current revision, so a broker still running the
// previous pool's settings holds the wait (observed live: a pool-only
// heap change left currentPods at 0 while the old broker kept
// serving); readyPods holds it through the roll's restart; a pod set
// the operator has not reconciled at its generation holds it before
// either count can be believed.
func podSetRolledOut(podSet *unstructured.Unstructured, replicas int64) (bool, string) {
	generation, _, _ := unstructured.NestedInt64(podSet.Object, "metadata", "generation")
	observed, _, _ := unstructured.NestedInt64(podSet.Object, "status", "observedGeneration")
	if generation > 0 && observed < generation {
		return false, fmt.Sprintf("waiting for the broker pod set's generation %d to be observed (observed %d)", generation, observed)
	}
	pods, _, _ := unstructured.NestedInt64(podSet.Object, "status", "pods")
	current, _, _ := unstructured.NestedInt64(podSet.Object, "status", "currentPods")
	ready, _, _ := unstructured.NestedInt64(podSet.Object, "status", "readyPods")
	if pods != replicas {
		return false, fmt.Sprintf("waiting for the broker pod set to manage %d pods (manages %d)", replicas, pods)
	}
	if current != pods {
		return false, fmt.Sprintf("waiting for every broker pod at the pod set's current revision (%d of %d)", current, pods)
	}
	if ready != pods {
		return false, fmt.Sprintf("waiting for every broker pod Ready (%d of %d)", ready, pods)
	}
	return true, ""
}

// podSetName is the name the operator gives the Kafka cluster's node
// pool pod set — `<cluster>-<pool>`, the Strimzi naming family the
// bootstrap service name already belongs to. The wait reads it by
// name: a change to the convention fails the read loudly instead of
// waiting out the timeout.
func podSetName(kafka string) string {
	return kafka + "-" + nodePoolName
}

// waitForReady waits for one Strimzi custom resource in the operator
// namespace to report itself Ready at its current generation. The
// resources carry their statuses through the status subresource the
// operator writes, so the wait is an observation of the operator's own
// readiness signal — never a pod count or a port probe.
func waitForReady(ctx context.Context, dyn dynamic.Interface, gvr schema.GroupVersionResource, kind, name string, timeout time.Duration) error {
	return kube.WaitForCondition(ctx, timeout,
		fmt.Sprintf("the %s %s/%s becoming Ready", kind, olm.OperatorNamespace, name),
		fmt.Sprintf("the %s %s/%s did not become Ready — read the resource's conditions and the operator pod's logs; the cluster is left in place for debugging (kind-ocp delete cleans up)", kind, olm.OperatorNamespace, name),
		func(ctx context.Context) (bool, string) {
			obj, err := dyn.Resource(gvr).Namespace(olm.OperatorNamespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return false, fmt.Sprintf("reading the %s %s/%s: %v", kind, olm.OperatorNamespace, name, err)
			}
			return resourceReady(obj)
		})
}

// resourceReady reports whether one Strimzi custom resource reports
// itself Ready at its current generation, and why not when it does
// not. The generation guard matters for re-runs: Strimzi reconciles
// the generation metadata.generation names and reports the result
// under status.observedGeneration, so a Ready=True left by the
// previous generation — a re-run that just changed the spec — never
// satisfies the wait (the same discipline the rollout wait applies to
// Deployments).
func resourceReady(obj *unstructured.Unstructured) (ready bool, why string) {
	generation, _, _ := unstructured.NestedInt64(obj.Object, "metadata", "generation")
	observed, _, _ := unstructured.NestedInt64(obj.Object, "status", "observedGeneration")
	if generation > 0 && observed < generation {
		return false, fmt.Sprintf("waiting for generation %d to be observed (observed %d)", generation, observed)
	}
	conditions, _, err := unstructured.NestedSlice(obj.Object, "status", "conditions")
	if err != nil {
		return false, fmt.Sprintf("reading conditions: %v", err)
	}
	for _, c := range conditions {
		condition, ok := c.(map[string]any)
		if !ok || condition["type"] != "Ready" {
			continue
		}
		if condition["status"] == "True" {
			return true, ""
		}
		reason, _ := condition["reason"].(string)
		message, _ := condition["message"].(string)
		switch {
		case reason != "" && message != "":
			return false, fmt.Sprintf("Ready=%v (%s: %s)", condition["status"], reason, message)
		case reason != "":
			return false, fmt.Sprintf("Ready=%v (%s)", condition["status"], reason)
		default:
			return false, fmt.Sprintf("Ready=%v", condition["status"])
		}
	}
	return false, "no Ready condition yet"
}
