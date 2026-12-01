package olm

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/guzalv/kind-ocp/examples/strimzi/catalog"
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

// waitForResolvedCSV waits for the Subscription to resolve exactly the
// CSV the committed catalog publishes, and returns that CSV's name.
// The catalog's single channel entry names that CSV and no other, so
// a currentCSV naming anything else is not this catalog resolving —
// it is a leftover Subscription from another bundle on a reused
// cluster, or an assembly defect — and the wait fails naming both
// names rather than installing something adjacent.
func waitForResolvedCSV(ctx context.Context, dyn dynamic.Interface, expected string, timeout time.Duration) (string, error) {
	var csv string
	err := kube.WaitForCondition(ctx, timeout,
		fmt.Sprintf("the %s Subscription resolving the CSV the committed catalog publishes (%s)", subscriptionName, expected),
		fmt.Sprintf("the %s Subscription did not resolve the CSV the committed catalog publishes (%s)", subscriptionName, expected),
		func(ctx context.Context) (bool, string) {
			var observation string
			csv, observation = resolveCSV(ctx, dyn, expected)
			return csv != "", observation
		})
	if err != nil {
		return "", err
	}
	return csv, nil
}

// resolveCSV is one resolution observation: the Subscription's
// currentCSV once it names the CSV the committed catalog publishes and
// that CSV exists in the operator namespace — OLM sets currentCSV
// when it resolves the Subscription and creates the CSV right after,
// so both orders of arrival are waited through — else nothing. A
// currentCSV naming any other CSV is an observation naming both
// names, never a resolution: the install refuses to adopt a CSV the
// committed content does not name.
func resolveCSV(ctx context.Context, dyn dynamic.Interface, expected string) (csv string, observation string) {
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
	if current != expected {
		return "", fmt.Sprintf("the %s Subscription resolved currentCSV %q, but the committed catalog publishes %q — a leftover install from another bundle (kind-ocp delete and a fresh run installs the committed pin), or an assembly defect", subscriptionName, current, expected)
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

// operatorConditionEnv is the one env the pinned OLM adds to every
// container of a Deployment it renders from a CSV — the
// OperatorCondition the CSV can patch at run time (read from the
// pinned OLM v0.46.0's deployment renderer, which injects it after
// the CSV's own env, into containers only). Every other env on the
// live operator Deployment must be the committed CSV's declaration:
// OLM renders the deployment from the CSV, and the one other writer
// that can change a container's env — a Subscription config, merged
// over the CSV's values by name — is exactly what this proof refuses.
const operatorConditionEnv = "OPERATOR_CONDITION_NAME"

// waitForOperatorDeployment waits until one CSV-declared Deployment is
// both rolled out and running exactly the env the committed CSV
// declares for its containers: the declared entries plus OLM's fixed
// OPERATOR_CONDITION_NAME addition on the regular containers (the
// pinned OLM injects env into containers only, never init containers).
// Rollout completion alone proves the name and the replica count, not
// the effective env: a Subscription config injected earlier whose
// spec.config was then removed stays on the Deployment until OLM's
// next CSV reconcile re-renders it away, and a Deployment still
// carrying the injection would satisfy a rollout-only wait while
// running images the committed catalog never vouched for. Folding the
// env comparison into the wait covers that window the way the Kafka
// wait covers the operator's status-write window: the wait holds
// until OLM's re-render rolls the injection away, and fails at its
// own bound naming the env that never left. The observation names the
// container and the env name only, never the value — a value on a
// live object is another manager's content.
func waitForOperatorDeployment(ctx context.Context, cs kubernetes.Interface, deployment catalog.DeploymentSpec, csvName string, timeout time.Duration) error {
	return kube.WaitForCondition(ctx, timeout,
		fmt.Sprintf("the %s Deployment rolling out with the committed CSV's env", deployment.Name),
		fmt.Sprintf("the %s Deployment did not roll out with the committed CSV's env", deployment.Name),
		func(ctx context.Context) (bool, string) {
			d, err := cs.AppsV1().Deployments(OperatorNamespace).Get(ctx, deployment.Name, metav1.GetOptions{})
			if err != nil {
				return false, fmt.Sprintf("reading the %s Deployment: %v", deployment.Name, err)
			}
			if rolled, why := kube.DeploymentRolledOut(d); !rolled {
				return false, why
			}
			why, ok := operatorEnvObservation(d, deployment, csvName)
			return ok, why
		})
}

// operatorEnvObservation compares one live operator Deployment's
// pod-template container env against the committed CSV's declaration,
// returning the first difference as the wait's observation.
func operatorEnvObservation(d *appsv1.Deployment, deployment catalog.DeploymentSpec, csvName string) (string, bool) {
	pod := d.Spec.Template.Spec
	if why, ok := compareContainerEnv(pod.Containers, deployment.Containers, operatorConditionEnv, csvName); !ok {
		return why, false
	}
	// Init containers get no OLM env and no Subscription-config
	// injection in the pinned OLM (both inject into containers only),
	// so their expected env is the declaration alone.
	if why, ok := compareContainerEnv(pod.InitContainers, deployment.InitContainers, "", ""); !ok {
		return why, false
	}
	return "", true
}

// compareContainerEnv compares one container group of the live
// Deployment against the CSV's declaration. operatorCondition, when
// nonempty, is the env name OLM adds to every declared container with
// the CSV's name as its value — the one fixed addition the live group
// may carry beyond its declaration.
func compareContainerEnv(live []corev1.Container, declared []catalog.ContainerEnv, operatorCondition, csvName string) (string, bool) {
	expected := make(map[string][]catalog.EnvVar, len(declared))
	for _, c := range declared {
		env := c.Env
		if operatorCondition != "" {
			// A fresh slice, never an append over the shared
			// assembly's backing array.
			env = append(slices.Clone(c.Env), catalog.EnvVar{Name: operatorCondition, Value: csvName})
		}
		expected[c.Name] = env
	}
	liveEnv := make(map[string][]corev1.EnvVar, len(live))
	for i := range live {
		liveEnv[live[i].Name] = live[i].Env
	}
	for name, want := range expected {
		got, ok := liveEnv[name]
		if !ok {
			return fmt.Sprintf("the Deployment does not run the container %s the committed CSV declares", name), false
		}
		if why, ok := envDifference(want, got); !ok {
			return fmt.Sprintf("the container %s %s", name, why), false
		}
	}
	for name := range liveEnv {
		if _, ok := expected[name]; !ok {
			return fmt.Sprintf("the Deployment runs the container %s, which the committed CSV does not declare", name), false
		}
	}
	return "", true
}

// envDifference names the first difference between the env the
// committed CSV declares for one container and the env the live
// Deployment's container carries — a missing entry, an entry the CSV
// does not declare (an injected override), or an entry whose value
// differs — never the value itself.
func envDifference(declared []catalog.EnvVar, live []corev1.EnvVar) (string, bool) {
	expectedKeys := make(map[string]string, len(declared))
	for _, env := range declared {
		expectedKeys[env.Name] = envEntryKey(env.Name, env.Value, env.ValueFrom)
	}
	liveKeys := make(map[string]string, len(live))
	for _, env := range live {
		liveKeys[env.Name] = liveEnvEntryKey(env)
	}
	for name, want := range expectedKeys {
		got, ok := liveKeys[name]
		if !ok {
			return fmt.Sprintf("does not carry the env %s the committed CSV declares", name), false
		}
		if got != want {
			return fmt.Sprintf("carries a different value for the env %s than the committed CSV declares", name), false
		}
	}
	for name := range liveKeys {
		if _, ok := expectedKeys[name]; !ok {
			return fmt.Sprintf("carries the env %s, which the committed CSV does not declare — an injected override", name), false
		}
	}
	return "", true
}

// envEntryKey renders one declared env entry as the deterministic
// comparison key: the entry in the API's own empty-value shape (an
// empty literal value occupies no key), with the valueFrom normalized.
// encoding/json marshals map keys in sorted order, so entries equal
// under the API server's defaulting render equal keys and an injected
// override never does.
func envEntryKey(name, value string, valueFrom map[string]any) string {
	entry := map[string]any{"name": name}
	if value != "" {
		entry["value"] = value
	}
	if valueFrom != nil {
		entry["valueFrom"] = normalizeValueFrom(valueFrom)
	}
	encoded, err := json.Marshal(entry)
	if err != nil {
		return fmt.Sprintf("%s: unencodable value: %v", name, err)
	}
	return string(encoded)
}

// liveEnvEntryKey renders one live Deployment env entry as the same
// key, through the typed entry's own JSON shape.
func liveEnvEntryKey(env corev1.EnvVar) string {
	var valueFrom map[string]any
	if env.ValueFrom != nil {
		encoded, err := json.Marshal(env.ValueFrom)
		if err != nil {
			return fmt.Sprintf("%s: unencodable valueFrom: %v", env.Name, err)
		}
		if err := json.Unmarshal(encoded, &valueFrom); err != nil {
			return fmt.Sprintf("%s: undecodable valueFrom: %v", env.Name, err)
		}
	}
	return envEntryKey(env.Name, env.Value, valueFrom)
}

// normalizeValueFrom returns the valueFrom tree with the API server's
// defaulting removed: a fieldRef's apiVersion is defaulted to v1 where
// a CSV declaration omits it, so that key is dropped wherever it
// appears in the tree. Everything else must match exactly.
func normalizeValueFrom(valueFrom map[string]any) map[string]any {
	out := make(map[string]any, len(valueFrom))
	for key, value := range valueFrom {
		if nested, ok := value.(map[string]any); ok {
			out[key] = normalizeValueFrom(nested)
			continue
		}
		if key == "apiVersion" {
			continue
		}
		out[key] = value
	}
	return out
}
