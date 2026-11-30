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

// refusedSpecField is one spec path, relative to spec, that must
// appear on neither the rendered objects nor the live objects a run
// applies onto.
type refusedSpecField struct {
	// path is the field's location under spec.
	path []string

	// operand marks an optional-operand stanza — a pod the example
	// does not deploy — rather than an image override.
	operand bool

	// enabling is the render-side refusal's extra policy note naming
	// what a future enabling must satisfy first; empty renders none.
	enabling string
}

// refusedSpecKinds maps every custom-resource kind this example
// applies that carries image or operand fields, to the resource path
// its live object is read through and the spec paths the gate refuses.
// The set is read from the committed CRDs, not from memory: the Kafka
// CRD accepts spec.kafka.image and spec.kafka.brokerRackInitImage —
// overrides that take precedence over the version→digest maps the
// committed CSV pins — beside the optional-operand stanzas
// spec.entityOperator, spec.cruiseControl, and spec.kafkaExporter; the
// KafkaMirrorMaker2 CRD accepts spec.image and spec.clientRackInitImage.
// The KafkaNodePool CRD carries no image field at all, so the pool is
// absent from the table: its benign foreign fields — an independently
// managed resource limit, valid per the CRD's integer-or-string
// quantities — are preserved and never read. The container templates
// carry only env, securityContext, and volumeMounts (also read from
// the committed CRDs), so no image can arrive through a template.
var refusedSpecKinds = map[string]struct {
	gvr    schema.GroupVersionResource
	fields []refusedSpecField
}{
	"Kafka": {
		gvr: kafkaGVR,
		fields: []refusedSpecField{
			{path: []string{"kafka", "image"}},
			{path: []string{"kafka", "brokerRackInitImage"}},
			{path: []string{"entityOperator"}, operand: true, enabling: entityOperatorEnabling},
			{path: []string{"cruiseControl"}, operand: true},
			{path: []string{"kafkaExporter"}, operand: true},
		},
	},
	"KafkaMirrorMaker2": {
		gvr: mirrorGVR,
		fields: []refusedSpecField{
			{path: []string{"image"}},
			{path: []string{"clientRackInitImage"}},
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
		for _, field := range refusedSpecKinds[obj.GetKind()].fields {
			if _, found, err := unstructured.NestedFieldNoCopy(obj.Object, specPath(field.path)...); err != nil {
				return fmt.Errorf("reading the rendered %s %s's %s: %w", obj.GetKind(), obj.GetName(), fieldPath(field.path), err)
			} else if found {
				return errors.New(renderedFieldRefusal(obj, field))
			}
		}
	}
	return nil
}

// renderedFieldRefusal names a refused field on a rendered object.
func renderedFieldRefusal(obj *unstructured.Unstructured, field refusedSpecField) string {
	refusal := fmt.Sprintf("the rendered %s %s carries %s", obj.GetKind(), obj.GetName(), fieldPath(field.path))
	if field.operand {
		refusal += " — an optional operand this example deploys without"
	} else {
		refusal += " — an image override this example never renders: the workloads run the images the committed CSV pins for the rendered versions, and nothing else"
	}
	if field.enabling != "" {
		refusal += "; " + field.enabling
	}
	return refusal
}

// refuseRetainedSpecFields is the workload layer's adoption gate: a
// reused cluster can carry a live object whose spec holds fields
// another manager owns, and a server-side apply owns exactly the
// fields its render carries — a field this run does not render
// survives the apply untouched, so every wait would then report Ready
// beside an image or operand the committed catalog never vouched for.
// The gate reads the live object before the apply and refuses every
// field in the table it finds, with the delete-and-recreate remedy; a
// refusal changes nothing on the cluster. Reading the live object is
// exactly reading the effective object here: the render carries none
// of the refused paths and no revision of this example ever rendered
// them, so no live occurrence is a field this run's apply would
// remove — a merged dry-run read could not forgive one. The
// KafkaNodePool is read by no gate: its CRD carries no image field, so
// its benign foreign fields are preserved untouched.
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
			if apierrors.IsNotFound(err) {
				// A fresh object: the apply creates it from the
				// render alone.
				continue
			}
			return fmt.Errorf("reading the live %s %s/%s: %w", obj.GetKind(), obj.GetNamespace(), obj.GetName(), err)
		}
		for _, field := range target.fields {
			if _, found, err := unstructured.NestedFieldNoCopy(live.Object, specPath(field.path)...); err != nil {
				return fmt.Errorf("reading the live %s %s/%s's %s: %w", obj.GetKind(), obj.GetNamespace(), obj.GetName(), fieldPath(field.path), err)
			} else if found {
				return errors.New(retainedFieldRefusal(obj, field))
			}
		}
	}
	return nil
}

// retainedFieldRefusal names a refused field retained on a live object
// a run is about to apply onto, with the remedy.
func retainedFieldRefusal(obj *unstructured.Unstructured, field refusedSpecField) string {
	refusal := fmt.Sprintf("the live %s %s/%s carries %s", obj.GetKind(), obj.GetNamespace(), obj.GetName(), fieldPath(field.path))
	if field.operand {
		refusal += " — a stanza this run does not render, so the apply would keep it and its operand would deploy beside workloads this example neither sizes nor vouches for"
	} else {
		refusal += " — an image override that takes precedence over the image the committed CSV pins for the rendered version: this run renders none, so the apply would keep it and every wait would report Ready beside an image the committed catalog never vouched for"
	}
	return refusal + " — delete the object (the operator removes its pods with it) and re-run this example"
}

// specPath prefixes one refused field's path with spec.
func specPath(path []string) []string {
	return append([]string{"spec"}, path...)
}

// fieldPath renders one refused field's location, the form a refusal
// names it in.
func fieldPath(path []string) string {
	return "spec." + strings.Join(path, ".")
}
