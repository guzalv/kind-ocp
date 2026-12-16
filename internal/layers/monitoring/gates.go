package monitoring

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/stackrox/kind-ocp/internal/kube"
	"github.com/stackrox/kind-ocp/internal/layers/monitoring/catalog"
)

// The custom resources the gates read, as resource paths: the kinds
// have no typed Go types in this module, so the gates read them
// through the dynamic client.
var (
	subscriptionGVR = schema.GroupVersionResource{
		Group: "operators.coreos.com", Version: "v1alpha1", Resource: "subscriptions",
	}
	catalogSourceGVR = schema.GroupVersionResource{
		Group: "operators.coreos.com", Version: "v1alpha1", Resource: "catalogsources",
	}
	csvGVR = schema.GroupVersionResource{
		Group: "operators.coreos.com", Version: "v1alpha1", Resource: "clusterserviceversions",
	}
)

// catalogIdentityEnv is the env name that carries the catalog content
// identity in the catalog server pod's spec. The pod spec is
// immutable, so the value is bound at creation and cannot be edited
// onto a pod that was staged from different bytes.
const catalogIdentityEnv = "KIND_OCP_CATALOG_SHA256"

// refuseRetainedCatalogSourceImage is the install's first pre-apply
// gate, read before the delivery gates: a live CatalogSource carrying
// a spec.image the CatalogSource this layer renders does not. The
// layer serves committed bytes through its own pod and points the
// CatalogSource's spec.address at it, rendering no image — and a
// server-side apply owns exactly the fields its render carries, so an
// image another manager left on the live object survives every
// re-apply. The pinned OLM v0.46.0 selects its image reconciler for a
// grpc CatalogSource whenever spec.image is nonempty (read from its
// registry-reconciler factory), and that reconciler runs its own
// registry pod from the image — an image this repo never pinned or
// verified — while listing and deleting catalog pods by the
// olm.catalogSource label, the very label the layer's serving pod
// carries to pass OLM's ingress policy: the retained field does not
// sit beside the layer's delivery, it makes OLM delete the delivery's
// server and run unpinned content. OLM's connection code still honors
// the explicit address, so this is not a claim that resolution
// follows the foreign registry — the harm is the unpinned pod
// execution and the label-selected removal. Only a nonempty value is
// refused: the empty string selects the address reconciler and
// changes nothing. The gate runs before the delivery gates because
// the wreckage OLM leaves behind — the layer's server deleted — would
// otherwise be reported by them as the finding, naming the symptom
// instead of the field that caused it. The refusal reports the object
// and the field, never the image value, which is another manager's
// content. The remedy is the config gate's: whoever manages the field
// removes it in place and re-runs create, or the cluster is deleted
// and re-created.
func refuseRetainedCatalogSourceImage(ctx context.Context, dyn dynamic.Interface) error {
	source, err := dyn.Resource(catalogSourceGVR).Namespace(catalogNamespace).Get(ctx, catalogSourceName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			// No CatalogSource: the fresh install, or a cluster whose
			// install was cleaned — nothing retained to refuse.
			return nil
		}
		return fmt.Errorf("reading the %s CatalogSource: %w", catalogSourceName, err)
	}
	if finding := retainedCatalogSourceImageFinding(source); finding != "" {
		return errors.New(finding)
	}
	return nil
}

// retainedCatalogSourceImageFinding reports the way a present
// CatalogSource carries a spec.image the CatalogSource this layer
// renders does not; "" when it carries none. Shared by the pre-apply
// gate and Verify, so the two readings cannot drift apart. The
// finding never reports the image value, which is another manager's
// content.
func retainedCatalogSourceImageFinding(source *unstructured.Unstructured) string {
	image, found, err := unstructured.NestedString(source.Object, "spec", "image")
	if err != nil {
		return fmt.Sprintf("reading the %s CatalogSource's spec.image: %v", catalogSourceName, err)
	}
	if found && image != "" {
		return fmt.Sprintf("the live CatalogSource %s/%s carries spec.image — the CatalogSource this layer renders carries no image and addresses the layer's own serving Service, and a server-side apply owns exactly the fields its render carries, so the field survives every re-apply; the pinned OLM selects its image reconciler for a nonempty spec.image and runs its own registry pod from that image — an image this repo never pinned or verified — while deleting catalog pods by the olm.catalogSource label the layer's serving pod carries, so OLM would remove the layer's catalog server and run unpinned content beside it; have whoever manages the field remove it in place and re-run create, or delete and re-create the cluster (kind-ocp delete)",
			catalogNamespace, catalogSourceName)
	}
	return ""
}

// verifyCatalogBinding is the install's supply-chain gate: a reused
// catalog delivery must be verifiably bound to the bytes this run
// assembled, before anything is applied. Readiness alone proves
// nothing about the bytes being served — a subPath mount is a
// snapshot the kubelet never refreshes, and a same-version bundle
// respin keeps the CSV and Deployment names every later wait checks —
// so the verifiable binding is exactly the pair the install itself
// renders: an immutable ConfigMap, whose data the API server will not
// change under a running server, and the stream's SHA-256 in the
// pod's immutable spec. A pod carrying no identity or a foreign one,
// a mutable ConfigMap, different bytes, or a pod whose ConfigMap is
// gone is refused with the one remedy that is always safe. When both
// catalog objects are gone, that shape alone is not a fresh install:
// the gate reads the install's own OLM objects and refuses a
// surviving one, because an install whose catalog vanished can no
// longer be traced to the bytes it resolved from. The gate runs
// before the first apply, so a refusal changes nothing on the cluster
// and an apply can never relabel an old snapshot as the current
// catalog (PLAN §11).
func verifyCatalogBinding(ctx context.Context, client *kube.Client, assembled *catalog.Assembled) error {
	pod, podErr := client.Clientset.CoreV1().Pods(catalogNamespace).Get(ctx, catalogServerName, metav1.GetOptions{})
	if podErr != nil && !apierrors.IsNotFound(podErr) {
		return fmt.Errorf("reading the catalog server pod %s/%s: %w", catalogNamespace, catalogServerName, podErr)
	}
	if podErr == nil {
		if finding := podIdentityFinding(pod, assembled); finding != "" {
			return bindingRefusal(finding)
		}
	}
	configMap, cmErr := client.Clientset.CoreV1().ConfigMaps(catalogNamespace).Get(ctx, catalogServerName, metav1.GetOptions{})
	if cmErr != nil && !apierrors.IsNotFound(cmErr) {
		return fmt.Errorf("reading the catalog ConfigMap %s/%s: %w", catalogNamespace, catalogServerName, cmErr)
	}
	if cmErr != nil {
		if podErr == nil {
			return bindingRefusal(configMapGoneFinding())
		}
		return requireNoSurvivingInstall(ctx, client.Dynamic, assembled)
	}
	if findings := configMapFindings(configMap, assembled); len(findings) > 0 {
		return bindingRefusal(findings[0])
	}
	return nil
}

// podIdentityFinding reports the way a present catalog server pod
// fails to bind to the bytes this run assembled, through the content
// identity in its immutable spec; "" when it binds. Shared by the
// pre-apply gate and Verify, so the two readings cannot drift apart.
func podIdentityFinding(pod *corev1.Pod, assembled *catalog.Assembled) string {
	identity := catalogIdentity(pod)
	if identity == assembled.StreamSHA256 {
		return ""
	}
	if identity == "" {
		return fmt.Sprintf("the catalog server pod %s/%s carries no %s identity — it was staged by a shape of this layer that did not bind one", catalogNamespace, catalogServerName, catalogIdentityEnv)
	}
	return fmt.Sprintf("the catalog server pod %s/%s carries the catalog identity %q, but this run assembled %s", catalogNamespace, catalogServerName, identity, assembled.StreamSHA256)
}

// configMapGoneFinding names the one absence a present catalog server
// pod can be left in: its ConfigMap deleted, so what the pod serves
// can no longer be traced to any bytes. Shared by the pre-apply gate
// and Verify.
func configMapGoneFinding() string {
	return fmt.Sprintf("the catalog server pod %s/%s exists, but its catalog ConfigMap is gone — what the pod serves can no longer be traced to any bytes", catalogNamespace, catalogServerName)
}

// configMapFindings reports every way a present catalog ConfigMap
// fails to bind to the bytes this run assembled: mutability first
// (its content could have changed under the running server), then
// content drift. Shared by the pre-apply gate and Verify; the gate
// refuses at the first, Verify reports all.
func configMapFindings(configMap *corev1.ConfigMap, assembled *catalog.Assembled) []string {
	var findings []string
	if configMap.Immutable == nil || !*configMap.Immutable {
		findings = append(findings, fmt.Sprintf("the catalog ConfigMap %s/%s is mutable — its content could have changed under the running server, so the bytes the pod serves cannot be verified", catalogNamespace, catalogServerName))
	}
	if configMap.Data[catalogDataKey] != assembled.Stream {
		findings = append(findings, fmt.Sprintf("the catalog ConfigMap %s/%s carries different catalog bytes than this run assembled", catalogNamespace, catalogServerName))
	}
	return findings
}

// requireNoSurvivingInstall settles the one shape the catalog pair
// cannot speak to: both catalog objects gone. That is what a fresh
// cluster looks like — and also what a cluster looks like whose
// catalog was deleted out from under a live install, whose
// Subscription stayed resolved, whose CSV stayed Succeeded, and whose
// Deployment stayed rolled out: every later wait would be satisfied
// by the old objects on names alone, and a run that staged a fresh
// catalog beside them would report the old install as converged. The
// install's own OLM objects are therefore read as the evidence before
// the fresh-install shape is allowed: the Subscription this layer
// renders and the CSV the committed catalog publishes are exactly the
// objects a surviving install leaves behind, so either one existing
// is the delete-and-recreate refusal. Both absent is the fresh
// install, and passes.
func requireNoSurvivingInstall(ctx context.Context, dyn dynamic.Interface, assembled *catalog.Assembled) error {
	_, subErr := dyn.Resource(subscriptionGVR).Namespace(proofNamespace).Get(ctx, subscriptionName, metav1.GetOptions{})
	if subErr != nil && !apierrors.IsNotFound(subErr) {
		return fmt.Errorf("reading the %s Subscription: %w", subscriptionName, subErr)
	}
	if subErr == nil {
		return bindingRefusal(fmt.Sprintf("the catalog server pod %s/%s and its ConfigMap are gone, but the monitoring install survives: the %s Subscription exists in %s — with its catalog gone, that install can no longer be traced to the bytes it resolved from", catalogNamespace, catalogServerName, subscriptionName, proofNamespace))
	}
	_, csvErr := dyn.Resource(csvGVR).Namespace(proofNamespace).Get(ctx, assembled.CSV.Name, metav1.GetOptions{})
	if csvErr != nil && !apierrors.IsNotFound(csvErr) {
		return fmt.Errorf("reading the %s CSV: %w", assembled.CSV.Name, csvErr)
	}
	if csvErr == nil {
		return bindingRefusal(fmt.Sprintf("the catalog server pod %s/%s and its ConfigMap are gone, but the monitoring install survives: the %s CSV exists in %s — with its catalog gone, that install can no longer be traced to the bytes it resolved from", catalogNamespace, catalogServerName, assembled.CSV.Name, proofNamespace))
	}
	return nil
}

// refuseRetainedSubscriptionConfig is the install's second pre-apply
// gate on a reused cluster: a live Subscription carrying a
// spec.config the Subscription this layer renders does not. OLM
// injects a Subscription config into the operator Deployment it
// renders — merging env into every container and replacing the CSV's
// values by name (read from the pinned OLM v0.46.0's deployment
// renderer and its merge), and injecting envFrom sources, volumes,
// and volume mounts beside them, each independently — and a retained
// config is the one field that could make the operator run inputs
// the committed catalog never vouched for while every wait still
// reported the CSV's own names: a server-side apply owns exactly the
// fields its render carries, so a field this run does not render
// survives every re-apply. The gate reads presence only, and the
// refusal reports the object and the field — never the config's
// contents, which are another manager's and may carry
// credential-bearing values (a proxy env). The remedy is the image
// gate's: whoever manages the field removes it in place and re-runs
// create, or the cluster is deleted and re-created. The re-run cannot
// mistake the still-injected Deployment for a converged rollout: OLM
// re-renders the operator Deployment once the field is gone (its
// deployment-spec-hash check no longer matches), and the rollout
// proof refuses a Deployment whose runtime inputs still carry the
// injection until that re-render lands.
func refuseRetainedSubscriptionConfig(ctx context.Context, dyn dynamic.Interface) error {
	sub, err := dyn.Resource(subscriptionGVR).Namespace(proofNamespace).Get(ctx, subscriptionName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			// No Subscription: the fresh install, or a cluster whose
			// install was cleaned — nothing retained to refuse.
			return nil
		}
		return fmt.Errorf("reading the %s Subscription: %w", subscriptionName, err)
	}
	config, found, err := unstructured.NestedFieldNoCopy(sub.Object, "spec", "config")
	if err != nil {
		return fmt.Errorf("reading the %s Subscription's spec.config: %w", subscriptionName, err)
	}
	// Presence is the refusal, an empty stanza like a filled one: the
	// field's presence is another manager's, whatever it carries.
	if found && config != nil {
		return fmt.Errorf("the live Subscription %s/%s carries spec.config — the Subscription this layer renders carries no config, and a server-side apply owns exactly the fields its render carries, so the field survives every re-apply; OLM injects a Subscription config into the operator Deployment it renders, replacing the CSV's env values by name and injecting envFrom sources, volumes, and volume mounts beside them, so the operator would run inputs the committed catalog never vouched for while every wait reported the CSV's own names; have whoever manages the field remove it in place and re-run create, or delete and re-create the cluster (kind-ocp delete) — OLM re-renders the operator Deployment once the field is gone, and the layer's rollout proof refuses a Deployment whose runtime inputs still carry the injection",
			proofNamespace, subscriptionName)
	}
	return nil
}

// bindingRefusal renders the delivery gate's one remedy: delete and
// re-create. No in-place upgrade exists on purpose — an install this
// run cannot verifiably bind keeps serving whatever bytes its catalog
// server snapshotted until the cluster itself is rebuilt.
func bindingRefusal(finding string) error {
	return fmt.Errorf("%s — the install must be verifiably bound to the bytes this run assembled; what it cannot bind is delete-and-recreate, not an in-place upgrade (kind-ocp delete the prefix, then re-create the clusters)", finding)
}

// catalogIdentity reads the content identity from a catalog server
// pod's spec; empty when the pod carries none.
func catalogIdentity(pod *corev1.Pod) string {
	for i := range pod.Spec.Containers {
		for _, env := range pod.Spec.Containers[i].Env {
			if env.Name == catalogIdentityEnv {
				return env.Value
			}
		}
	}
	return ""
}
