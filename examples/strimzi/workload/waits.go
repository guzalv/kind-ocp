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
// through the dynamic client. The node pools need no wait of their
// own: the Kafka CR's Ready condition covers its pools' reconciliation
// — the operator reports one cluster.
var (
	kafkaGVR = schema.GroupVersionResource{
		Group: "kafka.strimzi.io", Version: "v1", Resource: "kafkas",
	}
	mirrorGVR = schema.GroupVersionResource{
		Group: "kafka.strimzi.io", Version: "v1", Resource: "kafkamirrormaker2s",
	}
)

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
