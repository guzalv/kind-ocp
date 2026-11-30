package olm

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/guzalv/kind-ocp/internal/kube"
)

// The custom resources the install reads, as resource paths: the kinds
// have no typed Go types in this module, so the install reads them
// through the dynamic client.
var (
	subscriptionGVR = schema.GroupVersionResource{
		Group: "operators.coreos.com", Version: "v1alpha1", Resource: "subscriptions",
	}
	csvGVR = schema.GroupVersionResource{
		Group: "operators.coreos.com", Version: "v1alpha1", Resource: "clusterserviceversions",
	}
)

// waitForCatalogServer waits for the example's catalog server pod to
// report Ready — the readiness probe is the gRPC health check, so
// Ready is the first moment the catalog is actually servable.
func waitForCatalogServer(ctx context.Context, cs kubernetes.Interface, timeout time.Duration) error {
	return kube.WaitForCondition(ctx, timeout,
		fmt.Sprintf("the catalog server pod %s/%s becoming Ready", catalogNamespace, catalogServerName),
		fmt.Sprintf("the catalog server pod %s/%s did not become Ready — the example's catalog cannot be served; read the pod's events and logs (an opm that refuses the catalog exits, and the readiness probe never passes)", catalogNamespace, catalogServerName),
		func(ctx context.Context) (bool, string) {
			pod, err := cs.CoreV1().Pods(catalogNamespace).Get(ctx, catalogServerName, metav1.GetOptions{})
			if err != nil {
				return false, fmt.Sprintf("reading the catalog server pod: %v", err)
			}
			for i := range pod.Status.Conditions {
				cond := pod.Status.Conditions[i]
				if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
					return true, ""
				}
			}
			return false, podObservation(pod)
		})
}

// podObservation describes a pod that is not Ready.
func podObservation(pod *corev1.Pod) string {
	var b strings.Builder
	fmt.Fprintf(&b, "phase %s", pod.Status.Phase)
	for i := range pod.Status.ContainerStatuses {
		status := pod.Status.ContainerStatuses[i]
		if waiting := status.State.Waiting; waiting != nil && waiting.Reason != "" {
			fmt.Fprintf(&b, ", container %s waiting: %s", status.Name, waiting.Reason)
			if waiting.Message != "" {
				fmt.Fprintf(&b, ": %s", waiting.Message)
			}
		}
		if status.RestartCount > 0 {
			fmt.Fprintf(&b, ", container %s restarted %d time(s)", status.Name, status.RestartCount)
		}
	}
	return b.String()
}

// waitForResolvedCSV waits for the Subscription to resolve the CSV the
// catalog's single channel entry names, and returns that CSV's name.
// The example's catalog is self-assembled — the one channel entry
// names exactly the CSV the assembly embeds — so there is no
// channel-head/CSV mismatch to fall back over (the CO proof's fallback
// exists for an upstream catalog that did mismatch): a currentCSV
// that names nothing is a defect in this repo's own assembly, and the
// wait fails naming it rather than installing something adjacent.
func waitForResolvedCSV(ctx context.Context, dyn dynamic.Interface, timeout time.Duration) (string, error) {
	var csv string
	err := kube.WaitForCondition(ctx, timeout,
		fmt.Sprintf("the %s Subscription resolving a CSV", subscriptionName),
		fmt.Sprintf("the %s Subscription did not resolve an installable CSV", subscriptionName),
		func(ctx context.Context) (bool, string) {
			var observation string
			csv, observation = resolveCSV(ctx, dyn)
			return csv != "", observation
		})
	if err != nil {
		return "", err
	}
	return csv, nil
}

// resolveCSV is one resolution observation: the Subscription's
// currentCSV once that CSV exists in the operator namespace — OLM sets
// currentCSV when it resolves the Subscription and creates the CSV
// right after, so both orders of arrival are waited through — else
// nothing.
func resolveCSV(ctx context.Context, dyn dynamic.Interface) (csv string, observation string) {
	sub, err := dyn.Resource(subscriptionGVR).Namespace(OperatorNamespace).Get(ctx, subscriptionName, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Sprintf("reading the %s Subscription: %v", subscriptionName, err)
	}
	current, _, err := unstructured.NestedString(sub.Object, "status", "currentCSV")
	if err != nil {
		return "", fmt.Sprintf("reading the %s Subscription's status.currentCSV: %v", subscriptionName, err)
	}
	if current == "" {
		return "", fmt.Sprintf("the %s Subscription has no status.currentCSV yet", subscriptionName)
	}
	if _, err := dyn.Resource(csvGVR).Namespace(OperatorNamespace).Get(ctx, current, metav1.GetOptions{}); err != nil {
		if apierrors.IsNotFound(err) {
			return "", fmt.Sprintf("the Subscription resolved currentCSV %q but that CSV does not exist yet", current)
		}
		return "", fmt.Sprintf("reading the %s CSV: %v", current, err)
	}
	return current, ""
}

// waitForCSVSucceeded waits for the named ClusterServiceVersion to
// reach phase Succeeded. Fresh deadline by construction: this wait
// starts only after the resolution wait returned, so it can never
// inherit a spent budget.
func waitForCSVSucceeded(ctx context.Context, dyn dynamic.Interface, csv string, timeout time.Duration) error {
	return kube.WaitForCondition(ctx, timeout,
		fmt.Sprintf("the %s CSV reaching phase Succeeded", csv),
		fmt.Sprintf("the %s CSV did not reach phase Succeeded", csv),
		func(ctx context.Context) (bool, string) {
			obj, err := dyn.Resource(csvGVR).Namespace(OperatorNamespace).Get(ctx, csv, metav1.GetOptions{})
			if err != nil {
				return false, fmt.Sprintf("reading the %s CSV: %v", csv, err)
			}
			phase, _, err := unstructured.NestedString(obj.Object, "status", "phase")
			if err != nil {
				return false, fmt.Sprintf("reading the %s CSV's status.phase: %v", csv, err)
			}
			if phase == "Succeeded" {
				return true, ""
			}
			why := phase
			if why == "" {
				why = "none yet"
			}
			return false, fmt.Sprintf("phase %s", why)
		})
}
