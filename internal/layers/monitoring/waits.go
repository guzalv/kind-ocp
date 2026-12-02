package monitoring

import (
	"context"
	"encoding/json"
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

	"github.com/guzalv/kind-ocp/internal/kube"
	"github.com/guzalv/kind-ocp/internal/layers/monitoring/catalog"
)

// The custom resources the waits read, as resource paths.
var prometheusGVR = schema.GroupVersionResource{
	Group: "monitoring.coreos.com", Version: "v1", Resource: "prometheuses",
}

// waitForCatalogServer waits for the layer's catalog server pod to
// report Ready — the readiness probe is the gRPC health check, so
// Ready is the first moment the catalog is actually servable.
func waitForCatalogServer(ctx context.Context, cs kubernetes.Interface, timeout time.Duration) error {
	return kube.WaitForCondition(ctx, timeout,
		fmt.Sprintf("the catalog server pod %s/%s becoming Ready", catalogNamespace, catalogServerName),
		fmt.Sprintf("the catalog server pod %s/%s did not become Ready — the layer's catalog cannot be served; read the pod's events and logs (an opm that refuses the catalog exits, and the readiness probe never passes)", catalogNamespace, catalogServerName),
		func(ctx context.Context) (bool, string) {
			pod, err := cs.CoreV1().Pods(catalogNamespace).Get(ctx, catalogServerName, metav1.GetOptions{})
			if err != nil {
				return false, fmt.Sprintf("reading the catalog server pod: %v", err)
			}
			if podReady(pod) {
				return true, ""
			}
			return false, podObservation(pod)
		})
}

// podReady reports whether the pod reports its PodReady condition
// True — the readiness probe's verdict, so only a Ready pod is
// serving. Shared by the install's wait and Verify, so the two
// readings cannot drift apart.
func podReady(pod *corev1.Pod) bool {
	for i := range pod.Status.Conditions {
		cond := pod.Status.Conditions[i]
		if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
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

// waitForResolvedCSV waits for the Subscription to resolve exactly
// the CSV the committed catalog publishes, and returns that CSV's
// name. The catalog's single channel entry names that CSV and no
// other, so a currentCSV naming anything else is not this catalog
// resolving — it is a leftover Subscription from another bundle on a
// reused cluster, or an assembly defect — and the wait fails naming
// both names rather than installing something adjacent.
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
// that CSV exists in the proof namespace — OLM sets currentCSV when it
// resolves the Subscription and creates the CSV right after, so both
// orders of arrival are waited through — else nothing. A currentCSV
// naming any other CSV is an observation naming both names, never a
// resolution: the install refuses to adopt a CSV the committed
// content does not name.
func resolveCSV(ctx context.Context, dyn dynamic.Interface, expected string) (csv string, observation string) {
	sub, err := dyn.Resource(subscriptionGVR).Namespace(proofNamespace).Get(ctx, subscriptionName, metav1.GetOptions{})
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
	if _, err := dyn.Resource(csvGVR).Namespace(proofNamespace).Get(ctx, current, metav1.GetOptions{}); err != nil {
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
			obj, err := dyn.Resource(csvGVR).Namespace(proofNamespace).Get(ctx, csv, metav1.GetOptions{})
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
// OperatorCondition the CSV can patch at run time, read from the
// pinned OLM v0.46.0's deployment renderer: injected into containers
// only, never init containers, appended after the CSV's own entries.
// The renderer merges by name, replacing an env of that name whole —
// value and valueFrom together; the committed CSV declares none, so
// the expected side below is the append alone, and a future bundle
// that declares one fails the wait closed until that merge is
// modeled. Every other runtime input on the live operator Deployment
// must be the committed CSV's declaration: OLM renders the deployment
// from the CSV, and the other writers that can change a container's
// image, args, env, envFrom, or volumeMounts, or the pod spec's
// volumes — a Subscription config, whose fields OLM injects
// independently of one another (read from the pinned OLM's
// initializer), or a direct patch — are exactly what this proof
// refuses.
const operatorConditionEnv = "OPERATOR_CONDITION_NAME"

// injectedInputRemedy is the rollout proof's remedy, appended to
// every runtime-input difference the wait fails on. An injection that
// arrived through a Subscription config since removed is re-rendered
// away by OLM's next CSV reconcile, and the wait holds through that
// window on its own. A field injected directly onto the Deployment
// can outlive that reconcile: OLM's ordinary loop compares the
// spec-hash label it wrote with the spec it would render, never with
// the live object, and only its reinstall path — taken when it
// observes the Deployment without minimum availability — re-renders
// the Deployment and the injection with it (observed live, inside a
// minute). When the field persists, whoever manages it must remove it
// in place and the run re-runs, or the cluster is deleted and
// re-created.
const injectedInputRemedy = "; an injection that arrived through a Subscription config since removed is re-rendered away by OLM's next CSV reconcile, and this wait holds through that window; a field injected directly onto the Deployment can survive that reconcile — OLM's ordinary loop never compares the live object with the spec it would render — though OLM's reinstall path (taken when it observes the Deployment without minimum availability) re-renders the Deployment and the injection with it; when the field persists, have whoever manages it remove it in place and re-run create, or delete and re-create the cluster (kind-ocp delete removes the whole cluster)"

// waitForOperatorDeployment waits until one CSV-declared Deployment is
// both rolled out and running exactly the runtime inputs the
// committed CSV declares: every container's image, command, args,
// env, envFrom, and volume mounts, and the pod spec's volumes. These
// are the fields through which code and content reach the operator
// process — the args included, because this CSV carries the
// config-reloader image inside them — and the fields a Subscription
// config or a direct patch can change while every name-keyed wait
// stays satisfied: the pinned OLM v0.46.0 injects a config's env,
// envFrom, volumes, and volumeMounts independently of one another,
// and an image, command, or arg patch swaps the code the operator
// runs or the reloader every Prometheus pod gets. Rollout completion
// alone proves the name and the replica count, not any of that. Folding the comparison into the
// wait covers OLM's re-render window: the wait holds until a
// re-render rolls the difference away, and fails at its own bound
// naming the field and the entry's name, never the contents — a value
// on a live object is another manager's.
func waitForOperatorDeployment(ctx context.Context, cs kubernetes.Interface, deployment catalog.DeploymentSpec, csvName string, timeout time.Duration) error {
	// The expected inputs are a pure function of the committed
	// declaration, so they are built once here: every poll compares
	// the live Deployment against the same expectation.
	expected := servedRuntimeInputs(&deployment.Spec.Template.Spec, csvName)
	return kube.WaitForCondition(ctx, timeout,
		fmt.Sprintf("the %s Deployment rolling out with the committed CSV's runtime inputs", deployment.Name),
		fmt.Sprintf("the %s Deployment did not roll out with the committed CSV's runtime inputs", deployment.Name),
		func(ctx context.Context) (bool, string) {
			d, err := cs.AppsV1().Deployments(proofNamespace).Get(ctx, deployment.Name, metav1.GetOptions{})
			if err != nil {
				return false, fmt.Sprintf("reading the %s Deployment: %v", deployment.Name, err)
			}
			if rolled, why := kube.DeploymentRolledOut(d); !rolled {
				return false, why
			}
			if why := podInputsDifference(&expected, &d.Spec.Template.Spec); why != "" {
				return false, why + injectedInputRemedy
			}
			return true, ""
		})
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
// container. Each container's image, command, and args compare
// exactly: the apiserver never defaults any of them, so the live
// strings must be the CSV's own declaration — a settled image-only,
// command-only, or arg-only drift is code or content the committed
// catalog never vouched for.
func containersDifference(expected, live []corev1.Container, noun string) string {
	if len(live) != len(expected) {
		return fmt.Sprintf("the Deployment runs %d %s(s) where the committed CSV declares %d", len(live), noun, len(expected))
	}
	for i := range expected {
		if live[i].Name != expected[i].Name {
			return fmt.Sprintf("the Deployment runs the %s %s where the committed CSV declares %s", noun, live[i].Name, expected[i].Name)
		}
		if live[i].Image != expected[i].Image {
			return fmt.Sprintf("the %s %s carries a different image than the committed CSV declares", noun, expected[i].Name)
		}
		// The command compares as one field: the validator pins the
		// declaration to the image's own entrypoint, so the expected
		// list is empty by construction and any live entry is an
		// injected override that changes the process invocation
		// without changing the arguments. Semantic equality, so an
		// absent field (nil) and an empty list read the same.
		if !apiequality.Semantic.DeepEqual(expected[i].Command, live[i].Command) {
			return fmt.Sprintf("the %s %s carries a different command than the committed CSV declares", noun, expected[i].Name)
		}
		if why := argsDifference(expected[i].Args, live[i].Args); why != "" {
			return fmt.Sprintf("the %s %s %s", noun, expected[i].Name, why)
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
// the injected or missing entry. An argument is reported by position
// alone: args have no names, and the observation must not quote a
// live value (another manager's, possibly credential-bearing).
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

// argsDifference compares one container's arguments by position,
// reporting the position alone: arguments have no names, and the
// observation must not quote a live value (another manager's, possibly
// credential-bearing). This CSV carries the config-reloader image
// inside its args, so an argument drift is content the committed
// catalog never vouched for.
func argsDifference(expected, live []string) string {
	if len(live) != len(expected) {
		return fmt.Sprintf("runs %d arguments where the committed CSV declares %d", len(live), len(expected))
	}
	for i := range expected {
		if expected[i] != live[i] {
			return fmt.Sprintf("carries a different argument at position %d than the committed CSV declares", i+1)
		}
	}
	return ""
}

// envEntryName, volumeName, and volumeMountName name one entry of
// their field — an env's name, a volume's name, a mount's volume
// name — which is all the observation ever reports of a live entry.
func envEntryName(env corev1.EnvVar) string  { return env.Name }
func volumeName(volume corev1.Volume) string { return volume.Name }
func volumeMountName(mount corev1.VolumeMount) string {
	return mount.Name
}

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
// entry appended to every container (containers only — the pinned OLM
// injects env into containers, never init containers). Nothing else
// is modeled: the committed CSV declares no command, no volumes, no
// volume mounts, no envFrom, no init containers, and no fieldRef
// envs, and
// the apiserver adds nothing to the Deployment template's compared
// fields (verified against the live operator Deployment the pin was
// staged from, PLAN §11). A field the apiserver defaults beyond that
// set makes a converged deployment differ, which fails the wait
// closed — named, never silently forgiven.
func servedRuntimeInputs(declared *corev1.PodSpec, csvName string) corev1.PodSpec {
	served := *declared.DeepCopy()
	for i := range served.Containers {
		served.Containers[i].Env = append(served.Containers[i].Env,
			corev1.EnvVar{Name: operatorConditionEnv, Value: csvName})
	}
	return served
}

// waitForPrometheusAvailable waits for the layer's Prometheus instance
// to report its Available condition — the operator-maintained signal
// that the StatefulSet it rendered is rolled out and serving.
func waitForPrometheusAvailable(ctx context.Context, dyn dynamic.Interface, timeout time.Duration) error {
	return kube.WaitForCondition(ctx, timeout,
		fmt.Sprintf("the %s Prometheus reporting Available", prometheusName),
		fmt.Sprintf("the %s Prometheus did not report Available — read the operator's logs and the prometheus-%s-0 pod in %s", prometheusName, prometheusName, proofNamespace),
		func(ctx context.Context) (bool, string) {
			obj, err := dyn.Resource(prometheusGVR).Namespace(proofNamespace).Get(ctx, prometheusName, metav1.GetOptions{})
			if err != nil {
				return false, fmt.Sprintf("reading the %s Prometheus: %v", prometheusName, err)
			}
			conditions, found, err := unstructured.NestedSlice(obj.Object, "status", "conditions")
			if err != nil {
				return false, fmt.Sprintf("reading the %s Prometheus's status conditions: %v", prometheusName, err)
			}
			if !found {
				return false, "the Prometheus has no status conditions yet"
			}
			for _, raw := range conditions {
				condition, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				if condition["type"] == "Available" && condition["status"] == "True" {
					return true, ""
				}
			}
			return false, "no Available=True condition"
		})
}

// queryResult is the Prometheus query API's vector answer shape: the
// samples the proof's assertions read.
type queryResult struct {
	Status string `json:"status"`
	Data   struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Metric map[string]string `json:"metric"`
			Value  []any             `json:"value"`
		} `json:"result"`
	} `json:"data"`
}

// rulesResult is the Prometheus rules API's answer shape.
type rulesResult struct {
	Status string `json:"status"`
	Data   struct {
		Groups []struct {
			Name  string `json:"name"`
			Rules []struct {
				Name string `json:"name"`
			} `json:"rules"`
		} `json:"groups"`
	} `json:"data"`
}

// waitForScrapeProof is the layer's live proof, run at the end of
// Apply and again in Verify: the exporter scraped and up, the
// exporter's own gauge delivered through the whole chain, the
// PrometheusRule's group loaded, and the recording rule evaluated —
// all read through the Prometheus HTTP API behind the apiserver's
// service proxy, so the proof exercises the same read path an
// operator watching the stack would. Each observation evaluates every
// condition and reports the first unsatisfied one, so the wait's
// failure names exactly where the chain stopped.
func waitForScrapeProof(ctx context.Context, cs kubernetes.Interface, timeout time.Duration) error {
	return kube.WaitForCondition(ctx, timeout,
		"the monitoring proof: the exporter scraped, its gauge delivered, and the rule group loaded and evaluated",
		"the monitoring proof did not complete: the exporter was not scraped, its gauge was not delivered, or the rule group was not loaded or evaluated",
		func(ctx context.Context) (bool, string) {
			if ok, why := scrapeUp(ctx, cs); !ok {
				return false, why
			}
			if ok, why := scrapeGauge(ctx, cs); !ok {
				return false, why
			}
			if ok, why := ruleGroupLoaded(ctx, cs); !ok {
				return false, why
			}
			return recordedSeries(ctx, cs)
		})
}

// scrapeUp requires the proof target's up sample to be present and 1.
func scrapeUp(ctx context.Context, cs kubernetes.Interface) (bool, string) {
	result, err := promQuery(ctx, cs, fmt.Sprintf(`up{namespace=%q,service=%q}`, exporterNamespace, exporterName))
	if err != nil {
		return false, err.Error()
	}
	if len(result) != 1 {
		return false, fmt.Sprintf("the scrape target up query returned %d samples, want exactly 1 (the proof exporter's Service)", len(result))
	}
	return sampleValue(result[0].Value, "the scrape target's up")
}

// scrapeGauge requires the exporter's own gauge to have arrived
// through the whole chain: a scrape that delivered no content cannot
// pass as one that did.
func scrapeGauge(ctx context.Context, cs kubernetes.Interface) (bool, string) {
	result, err := promQuery(ctx, cs, exporterGaugeName)
	if err != nil {
		return false, err.Error()
	}
	if len(result) != 1 {
		return false, fmt.Sprintf("the exporter's %s query returned %d samples, want exactly 1", exporterGaugeName, len(result))
	}
	return sampleValue(result[0].Value, "the exporter's "+exporterGaugeName)
}

// recordedSeries requires the recording rule's series to exist with
// value 1: the rule evaluated, not merely loaded.
func recordedSeries(ctx context.Context, cs kubernetes.Interface) (bool, string) {
	result, err := promQuery(ctx, cs, recordedMetricName)
	if err != nil {
		return false, err.Error()
	}
	if len(result) != 1 {
		return false, fmt.Sprintf("the recorded series %s query returned %d samples, want exactly 1 (the rule group needs one evaluation interval after the scrape starts)", recordedMetricName, len(result))
	}
	return sampleValue(result[0].Value, "the recorded series "+recordedMetricName)
}

// ruleGroupLoaded requires the proof rule group to be present in the
// loaded rule groups, carrying the recording rule.
func ruleGroupLoaded(ctx context.Context, cs kubernetes.Interface) (bool, string) {
	body, err := promProxy(ctx, cs, "/api/v1/rules", nil)
	if err != nil {
		return false, err.Error()
	}
	var rules rulesResult
	if err := json.Unmarshal(body, &rules); err != nil {
		return false, fmt.Sprintf("parsing the rules API's answer: %v", err)
	}
	if rules.Status != "success" {
		return false, fmt.Sprintf("the rules API answered status %q", rules.Status)
	}
	for _, group := range rules.Data.Groups {
		if group.Name != ruleGroupName {
			continue
		}
		for _, rule := range group.Rules {
			if rule.Name == recordedMetricName {
				return true, ""
			}
		}
		return false, fmt.Sprintf("the rule group %s is loaded but carries no %s rule", ruleGroupName, recordedMetricName)
	}
	return false, fmt.Sprintf("the rule group %s is not loaded yet", ruleGroupName)
}

// sampleValue requires one query sample's value to be exactly "1".
func sampleValue(value []any, what string) (bool, string) {
	if len(value) != 2 {
		return false, fmt.Sprintf("%s returned a malformed sample", what)
	}
	if v, ok := value[1].(string); ok && v == "1" {
		return true, ""
	}
	return false, fmt.Sprintf("%s is not 1 (a scrape or evaluation that answers but fails reports 0)", what)
}

// promQuery runs one instant query through the Prometheus HTTP API.
func promQuery(ctx context.Context, cs kubernetes.Interface, query string) ([]struct {
	Metric map[string]string `json:"metric"`
	Value  []any             `json:"value"`
}, error) {
	body, err := promProxy(ctx, cs, "/api/v1/query", map[string]string{"query": query})
	if err != nil {
		return nil, err
	}
	var parsed queryResult
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("parsing the query API's answer: %v", err)
	}
	if parsed.Status != "success" {
		return nil, fmt.Errorf("the query API answered status %q", parsed.Status)
	}
	return parsed.Data.Result, nil
}

// promProxy reads one Prometheus HTTP API path through the apiserver's
// service proxy — the operator-created governing Service the
// instance's pods sit behind. No extra client pod, no port-forward.
func promProxy(ctx context.Context, cs kubernetes.Interface, path string, params map[string]string) ([]byte, error) {
	body, err := cs.CoreV1().Services(proofNamespace).ProxyGet("http", prometheusOperatedService, prometheusOperatedPortName, path, params).DoRaw(ctx)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("the %s Service does not exist yet (was the prometheus operator installed?): %w", prometheusOperatedService, err)
		}
		return nil, fmt.Errorf("reading %s through the apiserver's service proxy: %w", path, err)
	}
	return body, nil
}
