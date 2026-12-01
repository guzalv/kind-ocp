package workload

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/guzalv/kind-ocp/examples/strimzi/olm"
	"github.com/guzalv/kind-ocp/internal/kube"
)

// The custom resources the workloads live in, as resource paths: the
// kinds have no typed Go types in this module, so the waits read them
// through the dynamic client. A Kafka cluster's readiness is observed
// across the Kafka CR, its node pool, the pool's StrimziPodSet, and
// the running broker pods themselves: a pool-only change never touches
// the Kafka CR (observed live: a pool heap change left the Kafka CR at
// generation 1, Ready=True, while the broker rolled), the pool's own
// status carries no conditions at all, and the StrimziPodSet is the
// operator's own controller for a pool's broker pods — its status
// counts the pods at the pod set's current revision and the pods that
// are ready. The broker pods are the direct evidence for the settings
// the wait compares — the JVM heap and resource requests the run's
// rendered pool pins; the status-write ordering that makes the direct
// read necessary, with its bytecode and live-trace evidence, is
// recorded in PLAN §10. The MirrorMaker 2 CR needs none of that: it
// owns no pools, so its wait reads the CR alone.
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
// (observed at its generation), the pool's StrimziPodSet (every
// broker the pool's replica count demands, at the pod set's current
// revision, and ready), and the running broker pods the pool's status
// selector names (exactly as many as the pool demands, each Ready,
// each running the JVM heap and resource requests the rendered pool
// passed in pins). The rendered pool is the source of truth for those
// pins — the settings this run applied — so a live-pool field the run
// does not render (an independently managed resource limit) never
// holds the wait, while a broker already running the rendered
// settings satisfies it with no roll demanded.
func waitForKafkaCluster(ctx context.Context, client *kube.Client, kafka string, rendered *unstructured.Unstructured, timeout time.Duration) error {
	settings, err := renderedBrokerSettings(rendered)
	if err != nil {
		return err
	}
	return kube.WaitForCondition(ctx, timeout,
		fmt.Sprintf("the Kafka cluster %s/%s becoming Ready (Kafka CR, node pool, broker pod set, broker pods)", olm.OperatorNamespace, kafka),
		fmt.Sprintf("the Kafka cluster %s/%s did not become Ready — read the Kafka CR's conditions, the node pool's observedGeneration, the StrimziPodSet's pod counts, the broker pods' rendered JVM heap and requests, and the operator pod's logs; the cluster is left in place for debugging (kind-ocp delete cleans up)", olm.OperatorNamespace, kafka),
		func(ctx context.Context) (bool, string) {
			read := func(gvr schema.GroupVersionResource, name string) (*unstructured.Unstructured, error) {
				return client.Dynamic.Resource(gvr).Namespace(olm.OperatorNamespace).Get(ctx, name, metav1.GetOptions{})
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
			pods, err := brokerPods(ctx, client.Clientset, pool)
			if err != nil {
				return false, err.Error()
			}
			return kafkaClusterReady(kafkaObj, pool, podSet, pods, settings)
		})
}

// kafkaClusterReady reports whether one Kafka cluster reports itself
// Ready at every generation its objects carry, and why not when it
// does not. The objects are checked in the order they are passed: the
// Kafka CR's Ready at its generation, the pool's observed at its
// generation, the pod set's brokers current and ready, then the
// running brokers themselves — so the first object whose state is
// stale names the hold.
func kafkaClusterReady(kafka, pool, podSet *unstructured.Unstructured, pods []corev1.Pod, settings brokerSettings) (bool, string) {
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
	if ready, why := podSetRolledOut(podSet, replicas); !ready {
		return false, why
	}
	return brokerPodsMatchRendered(settings, pods, replicas)
}

// BrokerPods lists the broker pods this example's node pool runs on
// one cluster, resolved through the pool's own status label selector
// in the operator namespace — the same read waitForKafkaCluster
// verifies brokers with. Exported for the proof layer, which runs its
// Kafka tools in a broker pod.
func BrokerPods(ctx context.Context, client *kube.Client) ([]corev1.Pod, error) {
	pool, err := client.Dynamic.Resource(nodePoolGVR).Namespace(olm.OperatorNamespace).Get(ctx, nodePoolName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("reading the KafkaNodePool %s/%s: %w (has this example's workload layer run on this cluster?)", olm.OperatorNamespace, nodePoolName, err)
	}
	return brokerPods(ctx, client.Clientset, pool)
}

// brokerPods lists the running broker pods the pool's own status
// names: the label selector the operator reports alongside the
// observedGeneration, stable across a settings change (the labels
// name the pool, not its revision). A pool whose status carries no
// selector is one the operator has not yet reported on — the same
// hold the observedGeneration reader applies — so the wait holds
// there rather than listing the whole namespace.
func brokerPods(ctx context.Context, cs kubernetes.Interface, pool *unstructured.Unstructured) ([]corev1.Pod, error) {
	selector, found, err := unstructured.NestedString(pool.Object, "status", "labelSelector")
	if err != nil {
		return nil, fmt.Errorf("reading the node pool %s/%s status labelSelector: %w", olm.OperatorNamespace, pool.GetName(), err)
	}
	if !found || selector == "" {
		return nil, errors.New("waiting for the node pool's status to report its broker label selector")
	}
	pods, err := cs.CoreV1().Pods(olm.OperatorNamespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, fmt.Errorf("listing the node pool's broker pods: %w", err)
	}
	return pods.Items, nil
}

// brokerPodsMatchRendered reports whether the running broker pods are
// the ones the pool demands and run the settings this run rendered:
// exactly as many as the pool's replica count demands, each Ready,
// and each running the JVM heap and resource requests the rendered
// pool pins (observed live: the rendered {"-Xms": "512m",
// "-Xmx": "512m"} and 250m/1Gi requests ran as
// KAFKA_HEAP_OPTS=-Xms512m -Xmx512m and the same quantities on the
// kafka container). The heap and the requests are the settings the
// wait compares; for pool settings it does not compare (storage,
// roles), the pod set's counts are the gate once the operator has
// re-rendered the pod set — before that re-render the counts still
// describe the previous revision, so they speak for no field (the
// ordering evidence lives in PLAN §10). The reverse holds too: a
// ready broker already running the rendered settings satisfies the
// read with no roll demanded.
func brokerPodsMatchRendered(settings brokerSettings, pods []corev1.Pod, replicas int64) (bool, string) {
	if int64(len(pods)) != replicas {
		return false, fmt.Sprintf("waiting for the node pool's %d broker pods (found %d)", replicas, len(pods))
	}
	for i := range pods {
		pod := &pods[i]
		if !podReady(pod) {
			return false, fmt.Sprintf("waiting for the broker pod %s Ready", pod.Name)
		}
		container := kafkaContainer(pod)
		if container == nil {
			return false, fmt.Sprintf("the broker pod %s carries no kafka container", pod.Name)
		}
		for flag, want := range settings.heap {
			if got, ok := containerHeapFlags(container)[flag]; !ok || got != want {
				running := renderHeapFlags(containerHeapFlags(container))
				if running == "" {
					running = "no KAFKA_HEAP_OPTS"
				}
				return false, fmt.Sprintf("waiting for the broker pod %s to run the rendered JVM heap %s (runs %s)", pod.Name, renderHeapFlags(settings.heap), running)
			}
		}
		if ready, why := requestsMatch(pod.Name, settings.requests, container.Resources.Requests); !ready {
			return false, why
		}
	}
	return true, ""
}

// brokerSettings is the broker sizing the run's rendered node pool
// pins: the JVM heap flags and the resource requests, as quantities.
// The rendered object is the source of truth for what the wait
// verifies on the running brokers — never the live pool, whose spec
// fields this run does not own (an independently managed resource
// limit, valid per the CRD's integer-or-string quantities) must not
// hold the wait.
type brokerSettings struct {
	heap     map[string]string
	requests corev1.ResourceList
}

// renderedBrokerSettings reads the broker sizing out of the node pool
// object the run rendered and applied: the JVM heap flags (-Xms and
// -Xmx, the two this example's pools pin) and the resource requests,
// parsed as quantities so a value's spelling cannot fake a match. The
// rendered object is this package's own content — string quantities —
// so a value that does not read or parse is a renderer bug that fails
// the deploy loudly before any wait. A class the rendered pool does
// not carry pins nothing, and nothing is verified for it: the recipe
// renders no resource limits, so no live limit is ever compared. A
// non-string heap value is skipped where a non-string request fails
// loudly, and the asymmetry is the CRDs': jvmOptions -Xms/-Xmx are
// plain type: string fields, so the API server rejects a non-string
// heap at apply time — before any wait — while requests are
// x-kubernetes-int-or-string, which is why their parse must fail
// loudly, and does.
func renderedBrokerSettings(rendered *unstructured.Unstructured) (brokerSettings, error) {
	settings := brokerSettings{heap: map[string]string{}}
	for _, flag := range []string{"-Xms", "-Xmx"} {
		if value, found, _ := unstructured.NestedString(rendered.Object, "spec", "jvmOptions", flag); found && value != "" {
			settings.heap[flag] = value
		}
	}
	requests, found, err := unstructured.NestedStringMap(rendered.Object, "spec", "resources", "requests")
	if err != nil {
		return brokerSettings{}, fmt.Errorf("reading the rendered node pool %s/%s resource requests: %w", rendered.GetNamespace(), rendered.GetName(), err)
	}
	if !found {
		return settings, nil
	}
	settings.requests = corev1.ResourceList{}
	for name, value := range requests {
		quantity, err := resource.ParseQuantity(value)
		if err != nil {
			return brokerSettings{}, fmt.Errorf("parsing the rendered node pool %s/%s request %s %q: %w", rendered.GetNamespace(), rendered.GetName(), name, value, err)
		}
		settings.requests[corev1.ResourceName(name)] = quantity
	}
	return settings, nil
}

// containerHeapFlags parses the JVM heap flags out of the kafka
// container's KAFKA_HEAP_OPTS — the env the operator renders the
// pool's jvmOptions heap into.
func containerHeapFlags(container *corev1.Container) map[string]string {
	for _, env := range container.Env {
		if env.Name != "KAFKA_HEAP_OPTS" {
			continue
		}
		flags := map[string]string{}
		for _, token := range strings.Fields(env.Value) {
			for _, flag := range []string{"-Xms", "-Xmx"} {
				if strings.HasPrefix(token, flag) {
					flags[flag] = strings.TrimPrefix(token, flag)
				}
			}
		}
		return flags
	}
	return nil
}

// renderHeapFlags renders a flag map the way KAFKA_HEAP_OPTS carries
// it, so a hold's why names both sides in the same shape.
func renderHeapFlags(flags map[string]string) string {
	tokens := make([]string, 0, len(flags))
	for _, flag := range []string{"-Xms", "-Xmx"} {
		if value, ok := flags[flag]; ok {
			tokens = append(tokens, flag+value)
		}
	}
	return strings.Join(tokens, " ")
}

// requestsMatch reports whether the kafka container carries every
// resource request the rendered pool pins, compared as quantities so
// a value's spelling cannot fake a match — the rendered evidence the
// broker runs this run's sizing. The container's limits are never
// read: the recipe renders none, so no independently managed limit
// can hold the wait.
func requestsMatch(podName string, pinned, have corev1.ResourceList) (bool, string) {
	for name, want := range pinned {
		got, ok := have[name]
		if !ok || !got.Equal(want) {
			running := "none"
			if ok {
				running = got.String()
			}
			return false, fmt.Sprintf("waiting for the broker pod %s to run the rendered %s request %s (runs %s)", podName, name, want.String(), running)
		}
	}
	return true, ""
}

// podReady reports the pod's own Ready condition — the same signal
// the pod set's readyPods counts aggregate, read on the object that
// carries it.
func podReady(pod *corev1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

// kafkaContainer finds the pod's kafka container — the container the
// operator renders the pool's broker settings onto. A broker pod
// without one is not a shape this operator produces; naming the pod
// fails the wait loudly instead of accepting it.
func kafkaContainer(pod *corev1.Pod) *corev1.Container {
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == "kafka" {
			return &pod.Spec.Containers[i]
		}
	}
	return nil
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
