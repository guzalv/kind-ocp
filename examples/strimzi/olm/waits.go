package olm

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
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
// pinned OLM v0.46.0's deployment renderer, which merges it into the
// CSV's own env, into containers only: an env of that name replaces
// the CSV's value in place, and one the CSV does not declare is
// appended after the CSV's own entries). Every other runtime input on
// the live operator Deployment must be the committed CSV's
// declaration: OLM renders the deployment from the CSV, and the other
// writers that can change the pod spec's volumes or a container's
// env, envFrom, or volumeMounts — a Subscription config, whose fields
// OLM injects independently of one another (read from the pinned
// OLM's initializer), or a direct patch — are exactly what this proof
// refuses.
const operatorConditionEnv = "OPERATOR_CONDITION_NAME"

// injectedInputRemedy is the rollout proof's remedy, appended to every
// runtime-input difference the wait fails on. Two shapes reach here.
// An injection that arrived through a Subscription config since
// removed is re-rendered away by OLM's next CSV reconcile, and the
// wait holds through that window on its own. A field injected
// directly onto the Deployment is not: OLM compares the spec-hash
// label it wrote with the spec it would render, never with the live
// object, so a patch it did not make persists (observed live through
// two full wait bounds) — whoever manages the field must remove it in
// place and the run re-run, or the demo starts from a clean cluster.
const injectedInputRemedy = "; an injection that arrived through a Subscription config since removed is re-rendered away by OLM's next CSV reconcile, and this wait holds through that window; a field injected directly onto the Deployment is not — OLM never re-renders a Deployment it did not render — so have whoever manages the field remove it in place and re-run this example, or start from a clean disposable demo cluster (kind-ocp delete removes the whole demo and its ephemeral broker data)"

// waitForOperatorDeployment waits until one CSV-declared Deployment is
// both rolled out and running exactly the runtime inputs the committed
// CSV declares: the pod spec's volumes and every container's env,
// envFrom, and volumeMounts — the fields through which content reaches
// the operator process, and the fields a Subscription config or a
// direct patch can change without touching any image or image map the
// CSV names (the pinned OLM v0.46.0 injects a config's env, envFrom,
// volumes, and volumeMounts independently of one another; a volume
// replaces the operator's mounted inputs whole). Rollout completion
// alone proves the name and the replica count, not the effective
// inputs: an injection whose spec.config was removed stays on the
// Deployment until OLM's next CSV reconcile re-renders it away, and a
// field injected directly onto the Deployment stays for good. Folding
// the comparison into the wait covers the re-render window the way
// the Kafka wait covers the operator's status-write window: the wait
// holds until OLM's re-render rolls the injection away, and fails at
// its own bound naming the field and the entry's name, never the
// contents — a value on a live object is another manager's.
func waitForOperatorDeployment(ctx context.Context, cs kubernetes.Interface, deployment catalog.DeploymentSpec, csvName string, timeout time.Duration) error {
	return kube.WaitForCondition(ctx, timeout,
		fmt.Sprintf("the %s Deployment rolling out with the committed CSV's runtime inputs", deployment.Name),
		fmt.Sprintf("the %s Deployment did not roll out with the committed CSV's runtime inputs", deployment.Name),
		func(ctx context.Context) (bool, string) {
			d, err := cs.AppsV1().Deployments(OperatorNamespace).Get(ctx, deployment.Name, metav1.GetOptions{})
			if err != nil {
				return false, fmt.Sprintf("reading the %s Deployment: %v", deployment.Name, err)
			}
			if rolled, why := kube.DeploymentRolledOut(d); !rolled {
				return false, why
			}
			why, ok := runtimeInputsObservation(&d.Spec.Template.Spec, &deployment.Spec.Template.Spec, csvName)
			return ok, why
		})
}

// runtimeInputsObservation compares one live operator Deployment's
// runtime inputs — the pod spec's volumes and every container's env,
// envFrom, and volumeMounts — against what the committed CSV declares,
// returning the first difference as the wait's observation: the
// declaration with OLM's one fixed env addition merged in and the
// apiserver's defaulting applied, which is exactly what the pinned OLM
// renders from that declaration and the live apiserver serves.
func runtimeInputsObservation(live, declared *corev1.PodSpec, csvName string) (string, bool) {
	expected := servedRuntimeInputs(declared, csvName)
	if why := podInputsDifference(&expected, live); why != "" {
		return why + injectedInputRemedy, false
	}
	return "", true
}

// podInputsDifference returns the first runtime-input difference
// between the live pod spec and the expected one, naming the field and
// the entry's name only.
func podInputsDifference(expected, live *corev1.PodSpec) string {
	if why := entriesDifference("volume", expected.Volumes, live.Volumes, volumeName); why != "" {
		return "the pod spec " + why
	}
	if why := containersDifference(expected.Containers, live.Containers, "container"); why != "" {
		return why
	}
	return containersDifference(expected.InitContainers, live.InitContainers, "init container")
}

// containersDifference compares one container group of the live
// Deployment against the expected one. The comparison is ordered: the
// pinned OLM preserves the CSV's container order when it renders, so
// the first divergence names the injected, missing, or replaced
// container.
func containersDifference(expected, live []corev1.Container, noun string) string {
	if len(live) != len(expected) {
		return fmt.Sprintf("the Deployment runs %d %s(s) where the committed CSV declares %d", len(live), noun, len(expected))
	}
	for i := range expected {
		if live[i].Name != expected[i].Name {
			return fmt.Sprintf("the Deployment runs the %s %s where the committed CSV declares %s", noun, live[i].Name, expected[i].Name)
		}
		if why := entriesDifference("env entry", expected[i].Env, live[i].Env, envEntryName); why != "" {
			return fmt.Sprintf("the %s %s %s", noun, expected[i].Name, why)
		}
		if why := entriesDifference("envFrom source", expected[i].EnvFrom, live[i].EnvFrom, envFromName); why != "" {
			return fmt.Sprintf("the %s %s %s", noun, expected[i].Name, why)
		}
		if why := entriesDifference("volume mount", expected[i].VolumeMounts, live[i].VolumeMounts, volumeMountName); why != "" {
			return fmt.Sprintf("the %s %s %s", noun, expected[i].Name, why)
		}
	}
	return ""
}

// entriesDifference names the first position at which the live entries
// diverge from the expected ones, reporting entry names only, never
// the entries' contents: a declared entry the live list does not
// carry, an entry carried under a different name, an entry whose
// definition differs from the declaration (an injected override that
// replaced it), or an entry beyond the declaration (an injected
// override that added it). The comparison is ordered — the pinned OLM
// preserves the CSV's entry order when it renders, replacing values in
// place and appending its additions — so the first divergence names
// the injected or missing entry.
func entriesDifference[T any](noun string, expected, live []T, nameOf func(T) string) string {
	for i := range expected {
		if i == len(live) {
			return fmt.Sprintf("does not carry the %s %s the committed CSV declares", noun, nameOf(expected[i]))
		}
		if !apiequality.Semantic.DeepEqual(expected[i], live[i]) {
			if nameOf(expected[i]) == nameOf(live[i]) {
				return fmt.Sprintf("carries a different %s %s than the committed CSV declares", noun, nameOf(expected[i]))
			}
			return fmt.Sprintf("carries the %s %s where the committed CSV declares %s", noun, nameOf(live[i]), nameOf(expected[i]))
		}
	}
	if len(live) > len(expected) {
		return fmt.Sprintf("carries the %s %s, which the committed CSV does not declare — an injected override", noun, nameOf(live[len(expected)]))
	}
	return ""
}

// envEntryName, envFromName, volumeName, and volumeMountName name one
// entry of their field by its identifier — an env's name, an envFrom
// source's referenced object, a volume's name, a mount's volume name —
// which is all the observation ever reports of a live entry.
func envEntryName(env corev1.EnvVar) string           { return env.Name }
func volumeName(volume corev1.Volume) string          { return volume.Name }
func volumeMountName(mount corev1.VolumeMount) string { return mount.Name }

// envFromName names one envFrom source by the object it references:
// an envFrom entry has no name of its own, and the reference is its
// identity — the referenced object's name is metadata, not content.
func envFromName(source corev1.EnvFromSource) string {
	switch {
	case source.ConfigMapRef != nil:
		return "configMap " + source.ConfigMapRef.Name
	case source.SecretRef != nil:
		return "Secret " + source.SecretRef.Name
	default:
		return "with no source named"
	}
}

// servedRuntimeInputs returns the runtime inputs the live operator
// Deployment carries when it is exactly what the committed CSV
// declares: the declared pod template spec with OLM's one fixed env
// addition merged into every container the way the pinned OLM merges
// it (an env of that name replaces the CSV's value in place, and one
// the CSV does not declare is appended after the CSV's own entries —
// the pinned OLM injects env into containers only, never init
// containers), and with the apiserver's defaulting applied to the
// compared fields. A field the apiserver defaults beyond the set
// below makes a converged deployment differ, which fails the wait
// closed — named, never silently forgiven.
func servedRuntimeInputs(declared *corev1.PodSpec, csvName string) corev1.PodSpec {
	served := *declared.DeepCopy()
	for i := range served.Containers {
		mergeOperatorConditionEnv(&served.Containers[i], csvName)
	}
	defaultServedInputs(&served)
	return served
}

// mergeOperatorConditionEnv merges OLM's one fixed env addition into
// one container exactly the way the pinned OLM's merge does: an env of
// that name takes the CSV's name as its value in place, and an env the
// CSV does not declare is appended after the CSV's own entries.
func mergeOperatorConditionEnv(container *corev1.Container, csvName string) {
	for i := range container.Env {
		if container.Env[i].Name == operatorConditionEnv {
			container.Env[i].Value = csvName
			return
		}
	}
	container.Env = append(container.Env, corev1.EnvVar{Name: operatorConditionEnv, Value: csvName})
}

// defaultServedInputs applies to the expected side the defaulting the
// live apiserver applies to the compared fields when it stores the
// Deployment OLM rendered — the set read from the kube v1.36
// defaults the clusters run and observed on the live operator
// Deployments: a fieldRef's apiVersion defaults to v1 where the
// declaration omits it (inside env entries and downward-API volume
// items), a secret, configMap, projected, or downwardAPI volume's
// defaultMode defaults to 420, a projected serviceAccountToken's
// expirationSeconds defaults to one hour, and a volume that names no
// source at all defaults to an emptyDir. Nothing else in the compared
// fields is defaulted: envFrom sources, volume mounts, and emptyDir
// sizeLimits are served as declared.
func defaultServedInputs(pod *corev1.PodSpec) {
	for i := range pod.Containers {
		defaultContainerInputs(&pod.Containers[i])
	}
	for i := range pod.InitContainers {
		defaultContainerInputs(&pod.InitContainers[i])
	}
	for i := range pod.Volumes {
		defaultVolumeInputs(&pod.Volumes[i])
	}
}

// defaultContainerInputs defaults one container's env entries.
func defaultContainerInputs(container *corev1.Container) {
	for i := range container.Env {
		if from := container.Env[i].ValueFrom; from != nil {
			defaultFieldRefAPIVersion(from.FieldRef)
		}
	}
}

// defaultVolumeInputs defaults one volume, the source kinds the
// apiserver defaults.
func defaultVolumeInputs(volume *corev1.Volume) {
	switch {
	case volume.Secret != nil:
		defaultPtr(&volume.Secret.DefaultMode, int32(420))
	case volume.ConfigMap != nil:
		defaultPtr(&volume.ConfigMap.DefaultMode, int32(420))
	case volume.DownwardAPI != nil:
		defaultPtr(&volume.DownwardAPI.DefaultMode, int32(420))
		for i := range volume.DownwardAPI.Items {
			defaultFieldRefAPIVersion(volume.DownwardAPI.Items[i].FieldRef)
		}
	case volume.Projected != nil:
		defaultPtr(&volume.Projected.DefaultMode, int32(420))
		for i := range volume.Projected.Sources {
			source := &volume.Projected.Sources[i]
			if token := source.ServiceAccountToken; token != nil {
				defaultPtr(&token.ExpirationSeconds, int64(3600))
			}
			if source.DownwardAPI != nil {
				for j := range source.DownwardAPI.Items {
					defaultFieldRefAPIVersion(source.DownwardAPI.Items[j].FieldRef)
				}
			}
		}
	default:
		// A volume that names no source at all defaults to an
		// emptyDir.
		if volume.VolumeSource == (corev1.VolumeSource{}) {
			volume.EmptyDir = &corev1.EmptyDirVolumeSource{}
		}
	}
}

// defaultFieldRefAPIVersion defaults one field reference's apiVersion
// to v1, the one defaulting inside an env entry or a downward-API
// volume item.
func defaultFieldRefAPIVersion(ref *corev1.ObjectFieldSelector) {
	if ref != nil && ref.APIVersion == "" {
		ref.APIVersion = "v1"
	}
}

// defaultPtr sets one omitted pointer field of the expected side to
// the value the apiserver defaults it to.
func defaultPtr[T any](field **T, value T) {
	if *field == nil {
		set := value
		*field = &set
	}
}
