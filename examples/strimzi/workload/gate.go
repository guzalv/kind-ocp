package workload

import (
	"context"
	"errors"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/guzalv/kind-ocp/internal/kube"
)

// topicOperatorImageEnv is the env a future entity-operator enabling
// must re-verify before this renderer's refusal may lift: Strimzi's
// EntityTopicOperator falls back to the floating
// quay.io/strimzi/operator:latest when the operator deployment carries
// no pin there. The committed CSV pins the env at a literal digest
// today — the pin is the CSV's content, not a contract this example
// controls, so a future bundle could drop it (PLAN §10).
const topicOperatorImageEnv = "STRIMZI_DEFAULT_TOPIC_OPERATOR_IMAGE"

// The three policies the refused paths serve. Both armor faces — the
// render-side armor and the live-read adoption gate — print the same
// reason for a path: the faces differ in framing and remedy, never in
// policy.
const (
	// imageOverrideReason: a field that pins a container image, taking
	// precedence over the version→digest maps the committed CSV pins.
	imageOverrideReason = "an image override this example never renders: it takes precedence over the image the committed CSV pins for the rendered version, so the workloads would run an image the committed catalog never vouched for"

	// operandStanzaReason: an optional operand this example deploys
	// without.
	operandStanzaReason = "an optional operand this example deploys without: its pods would deploy beside workloads this example neither sizes nor vouches for"

	// podTemplateReason: a pod template this example renders nowhere.
	// The operator copies a pod template's volumes into the pods it
	// generates, and a volume can mount an OCI image.
	podTemplateReason = "a pod template this example never renders: the operator copies a pod template's volumes into the pods it generates, and a volume can mount an OCI image the committed catalog never vouched for"
)

// refusedPath is one spec path, in its display form, that must appear
// on neither the rendered objects nor the live objects a run applies
// onto, with the policy reason both refusal faces print. note is the
// render-side refusal's extra policy; empty renders none.
type refusedPath struct {
	path   string
	reason string
	note   string
}

// refusedSpecKinds maps every custom-resource kind this example
// applies that carries image, operand, or pod-template fields, to the
// resource its live object is read through and the spec paths the
// gate refuses. The set is read from the committed CRDs, not from
// memory: the Kafka CRD accepts spec.kafka.image and
// spec.kafka.brokerRackInitImage — overrides that take precedence
// over the version→digest maps the committed CSV pins — beside the
// optional-operand stanzas spec.entityOperator, spec.cruiseControl,
// and spec.kafkaExporter; the KafkaMirrorMaker2 CRD accepts spec.image
// and spec.clientRackInitImage; and every kind's pod template
// (spec.kafka.template.pod on the Kafka, spec.template.pod on the
// MirrorMaker 2 and the node pool) accepts volumes that mount an OCI
// image, which the operator copies into the pods it generates — so
// the pod-template stanza is refused whole: this example renders no
// pod template at all, and no retained template content is something
// a run vouches for. The KafkaNodePool CRD carries no image-override
// field of its own, so the pool's refused set is its pod template
// alone: its benign foreign fields — an independently managed
// resource limit, valid per the CRD's integer-or-string quantities —
// are preserved and never read. The container templates carry only
// env, securityContext, and volumeMounts (also read from the
// committed CRDs), so no image can arrive through a container
// template.
var refusedSpecKinds = map[string]struct {
	gvr   schema.GroupVersionResource
	paths []refusedPath
}{
	"Kafka": {
		gvr: kafkaGVR,
		paths: []refusedPath{
			{path: "spec.kafka.image", reason: imageOverrideReason},
			{path: "spec.kafka.brokerRackInitImage", reason: imageOverrideReason},
			{path: "spec.kafka.template.pod", reason: podTemplateReason},
			{path: "spec.entityOperator", reason: operandStanzaReason, note: entityOperatorEnabling},
			{path: "spec.cruiseControl", reason: operandStanzaReason},
			{path: "spec.kafkaExporter", reason: operandStanzaReason},
		},
	},
	"KafkaMirrorMaker2": {
		gvr: mirrorGVR,
		paths: []refusedPath{
			{path: "spec.image", reason: imageOverrideReason},
			{path: "spec.clientRackInitImage", reason: imageOverrideReason},
			{path: "spec.template.pod", reason: podTemplateReason},
		},
	},
	"KafkaNodePool": {
		gvr: nodePoolGVR,
		paths: []refusedPath{
			{path: "spec.template.pod", reason: podTemplateReason},
		},
	},
}

// entityOperatorEnabling is the entity-operator refusal's policy note.
// The example deploys no entity operator — it shapes no KafkaUser or
// KafkaTopic the operators would own, and one more pod stays off the
// kind-scale budget — and the pinned CSV pins the topic-operator image
// env at a literal digest. The env is not a contract this example
// controls: a future bundle could drop it, and the topic operator
// would then run Strimzi's floating quay.io/strimzi/operator:latest
// fallback, so a future enabling must first re-verify the env's
// literal digest pin in the CSV (PLAN §10).
const entityOperatorEnabling = "the pinned CSV carries " + topicOperatorImageEnv +
	" as a literal digest today, but that env is not a contract — a future bundle could drop it, and the topic operator would then run Strimzi's floating quay.io/strimzi/operator:latest fallback; verify the env's literal digest pin in the CSV before enabling the stanza (PLAN §10)"

// refuseRenderedSpecFields is the table's render-side armor: the
// rendered objects are this package's own content, so a refused path
// present on them is a renderer change that must first clear the
// policy the table records. The renders carry none of these fields
// (the rendering tests pin the shapes); this refusal, and its
// entity-operator note, are the armor that keeps a future change
// honest.
func refuseRenderedSpecFields(objs []*unstructured.Unstructured) error {
	for _, obj := range objs {
		target, gated := refusedSpecKinds[obj.GetKind()]
		if !gated {
			continue
		}
		if p, found, err := findRefusedPath(obj, target.paths); err != nil {
			return err
		} else if found {
			refusal := fmt.Sprintf("the rendered %s %s carries %s — %s", obj.GetKind(), obj.GetName(), p.path, p.reason)
			if p.note != "" {
				refusal += "; " + p.note
			}
			return errors.New(refusal)
		}
	}
	return nil
}

// refuseRetainedSpecFields is the workload layer's adoption gate: a
// reused cluster can carry a live object whose spec holds fields
// another manager owns, and a server-side apply owns exactly the
// fields its render carries — a field this run does not render
// survives the apply untouched, so every wait would then report Ready
// beside an image, operand, or pod-template volume the committed
// catalog never vouched for. The gate reads the live object before
// the apply and refuses every path in the table it finds, with the
// delete-and-recreate remedy; a refusal changes nothing on the
// cluster. Reading the live object is exactly reading the effective
// object here: the render carries none of the refused paths and no
// revision of this example ever rendered them, so no live occurrence
// is a field this run's apply would remove — a merged dry-run read
// could not forgive one. The node pool is read for its pod template
// alone: its benign foreign fields are preserved, never read. Beside
// the rendered objects' own reads, the gate lists the node pools the
// operator would reconcile into the run's Kafka — the reconciler
// selects by the cluster label, not by the pool this example renders,
// so a foreign pool carrying the label is refused — and that list
// runs whether or not the live Kafka exists: a KafkaNodePool labeled
// for this run's Kafka is selected the moment the Kafka CR appears,
// so a Kafka the run is about to create must refuse one too.
func refuseRetainedSpecFields(ctx context.Context, client *kube.Client, objs []*unstructured.Unstructured) error {
	gateCtx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()
	for _, obj := range objs {
		target, gated := refusedSpecKinds[obj.GetKind()]
		if !gated {
			continue
		}
		live, err := client.Dynamic.Resource(target.gvr).Namespace(obj.GetNamespace()).Get(gateCtx, obj.GetName(), metav1.GetOptions{})
		if err != nil {
			if !apierrors.IsNotFound(err) {
				return fmt.Errorf("reading the live %s %s/%s: %w", obj.GetKind(), obj.GetNamespace(), obj.GetName(), err)
			}
			// A fresh object: the apply creates it from the render
			// alone — the pool check below still runs.
			live = nil
		}
		if live != nil {
			if p, found, err := findRefusedPath(live, target.paths); err != nil {
				return err
			} else if found {
				return errors.New(retainedRefusal(live, p))
			}
		}
		if obj.GetKind() == "Kafka" {
			if err := refuseForeignNodePools(gateCtx, client, obj, objs); err != nil {
				return err
			}
		}
	}
	return nil
}

// findRefusedPath returns the first path in paths present on obj.
// Both armor faces share it: the rendered objects and the live reads
// differ in framing only, never in policy.
func findRefusedPath(obj *unstructured.Unstructured, paths []refusedPath) (refusedPath, bool, error) {
	for _, p := range paths {
		_, found, err := unstructured.NestedFieldNoCopy(obj.Object, strings.Split(p.path, ".")...)
		if err != nil {
			return refusedPath{}, false, fmt.Errorf("reading the %s %s/%s's %s: %w", obj.GetKind(), obj.GetNamespace(), obj.GetName(), p.path, err)
		}
		if found {
			return p, true, nil
		}
	}
	return refusedPath{}, false, nil
}

// refuseForeignNodePools refuses the live node pools the operator
// would reconcile into the run's Kafka but this run does not render.
// The pinned Kafka reconciler selects pools by the cluster label —
// every pool in the namespace carrying strimzi.io/cluster=<Kafka
// name>, not only the one this example renders — so a foreign pool
// with the label would add its brokers, and any pod-template images
// they carry, beside the workloads this run applies, and it is
// selected the same way whether the Kafka CR already exists or this
// run is about to create it. The comparison is against the single
// rendered pool the Kafka wait already requires: one Kafka, one pool,
// the shape every render of this example carries. Pools labeled for
// another Kafka, or living in another namespace, never match the
// selector and are not this run's to judge.
func refuseForeignNodePools(ctx context.Context, client *kube.Client, kafka *unstructured.Unstructured, objs []*unstructured.Unstructured) error {
	pool, err := renderedPool(objs)
	if err != nil {
		return err
	}
	pools, err := client.Dynamic.Resource(nodePoolGVR).Namespace(kafka.GetNamespace()).List(ctx, metav1.ListOptions{
		LabelSelector: clusterLabel + "=" + kafka.GetName(),
	})
	if err != nil {
		return fmt.Errorf("listing the node pools labeled for the Kafka %s/%s: %w", kafka.GetNamespace(), kafka.GetName(), err)
	}
	for i := range pools.Items {
		if pools.Items[i].GetName() != pool.GetName() {
			return errors.New(poolRefusal(&pools.Items[i], kafka))
		}
	}
	return nil
}

// retainedRefusal names one refused path retained on a live object a
// run is about to apply onto, with the remedy.
func retainedRefusal(obj *unstructured.Unstructured, p refusedPath) string {
	return fmt.Sprintf("the live %s %s/%s carries %s — %s; a field this run does not render survives its server-side apply, so every wait would report Ready beside it%s",
		obj.GetKind(), obj.GetNamespace(), obj.GetName(), p.path, p.reason, deleteRemedy(obj.GetKind()))
}

// poolRefusal names one live node pool the operator would reconcile
// into the run's Kafka but this run does not render.
func poolRefusal(pool, kafka *unstructured.Unstructured) string {
	return fmt.Sprintf("the live KafkaNodePool %s/%s is labeled %s=%s — a pool this run does not render: the operator reconciles every pool carrying that label into the Kafka %s/%s, so its brokers, and any pod-template images they carry, would deploy beside workloads this example neither sizes nor vouches for%s",
		pool.GetNamespace(), pool.GetName(), clusterLabel, kafka.GetName(), kafka.GetNamespace(), kafka.GetName(), foreignPoolRemedy)
}

// deleteRemedy is the retained refusal's remedy for the objects this
// example renders. The demo's storage is ephemeral by design, so
// deleting a Kafka or a node pool discards its broker data along with
// the pods — the remedy for those kinds says so.
func deleteRemedy(kind string) string {
	if kind == "Kafka" || kind == "KafkaNodePool" {
		return " — delete the object (the operator removes its pods with it, and the demo's ephemeral broker data goes with them) and re-run this example"
	}
	return " — delete the object (the operator removes its pods with it) and re-run this example"
}

// foreignPoolRemedy is the foreign-pool refusal's remedy, and it is
// deliberately not a delete: this example's pools run KRaft's
// combined controller and broker roles, Strimzi documents node-pool
// scale-down for broker-only nodes, and QA has watched a
// controller-role pool hard-deleted beside its living Kafka wedge
// the demo's quorum — the dynamic voter set kept the departed voter,
// the remaining voter alone could not reach majority, and the
// operator's broker roller could not recover (recovery was deleting
// the whole Kafka and re-running; PLAN §10). The safe paths are a
// clean demo cluster, or a removal whose controller voter leaves the
// quorum before the pool goes.
const foreignPoolRemedy = " — this pool is not this example's to delete: a controller-role pool hard-deleted beside its living Kafka has left this demo's KRaft quorum without majority (the voter set kept the departed voter; recovery was deleting the whole Kafka and re-running — Strimzi documents node-pool scale-down for broker-only nodes, PLAN §10); re-run this example on a clean cluster (kind-ocp delete removes the whole demo), or have whoever manages the pool remove it with its controller's voter retired from the quorum first"
