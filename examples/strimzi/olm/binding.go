package olm

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"

	"github.com/guzalv/kind-ocp/examples/strimzi/catalog"
	"github.com/guzalv/kind-ocp/internal/kube"
)

// catalogIdentityEnv is the env name that carries the catalog content
// identity in the catalog server pod's spec. The pod spec is
// immutable, so the value is bound at creation and cannot be edited
// onto a pod that was staged from different bytes.
const catalogIdentityEnv = "KIND_OCP_CATALOG_SHA256"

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
// catalog (PLAN §10).
func verifyCatalogBinding(ctx context.Context, client *kube.Client, assembled *catalog.Assembled) error {
	pod, podErr := client.Clientset.CoreV1().Pods(catalogNamespace).Get(ctx, catalogServerName, metav1.GetOptions{})
	if podErr != nil && !apierrors.IsNotFound(podErr) {
		return fmt.Errorf("reading the catalog server pod %s/%s: %w", catalogNamespace, catalogServerName, podErr)
	}
	if podErr == nil {
		if identity := catalogIdentity(pod); identity != assembled.StreamSHA256 {
			if identity == "" {
				return bindingRefusal(fmt.Sprintf("the catalog server pod %s/%s carries no %s identity — it was staged by a shape of this example that did not bind one", catalogNamespace, catalogServerName, catalogIdentityEnv))
			}
			return bindingRefusal(fmt.Sprintf("the catalog server pod %s/%s carries the catalog identity %q, but this run assembled %s", catalogNamespace, catalogServerName, identity, assembled.StreamSHA256))
		}
	}
	configMap, cmErr := client.Clientset.CoreV1().ConfigMaps(catalogNamespace).Get(ctx, catalogServerName, metav1.GetOptions{})
	if cmErr != nil && !apierrors.IsNotFound(cmErr) {
		return fmt.Errorf("reading the catalog ConfigMap %s/%s: %w", catalogNamespace, catalogServerName, cmErr)
	}
	switch {
	case cmErr != nil:
		if podErr == nil {
			return bindingRefusal(fmt.Sprintf("the catalog server pod %s/%s exists, but its catalog ConfigMap is gone — what the pod serves can no longer be traced to any bytes", catalogNamespace, catalogServerName))
		}
		return requireNoSurvivingInstall(ctx, client.Dynamic, assembled)
	case configMap.Immutable == nil || !*configMap.Immutable:
		return bindingRefusal(fmt.Sprintf("the catalog ConfigMap %s/%s is mutable — its content could have changed under the running server, so the bytes the pod serves cannot be verified", catalogNamespace, catalogServerName))
	case configMap.Data[catalogDataKey] != assembled.Stream:
		return bindingRefusal(fmt.Sprintf("the catalog ConfigMap %s/%s carries different catalog bytes than this run assembled", catalogNamespace, catalogServerName))
	}
	return nil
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
// the fresh-install shape is allowed: the Subscription this example
// renders and the CSV the committed catalog publishes are exactly the
// objects a surviving install leaves behind, so either one existing
// is the delete-and-recreate refusal. Both absent is the fresh
// install, and passes.
func requireNoSurvivingInstall(ctx context.Context, dyn dynamic.Interface, assembled *catalog.Assembled) error {
	_, subErr := dyn.Resource(subscriptionGVR).Namespace(OperatorNamespace).Get(ctx, subscriptionName, metav1.GetOptions{})
	if subErr != nil && !apierrors.IsNotFound(subErr) {
		return fmt.Errorf("reading the %s Subscription: %w", subscriptionName, subErr)
	}
	if subErr == nil {
		return bindingRefusal(fmt.Sprintf("the catalog server pod %s/%s and its ConfigMap are gone, but the Strimzi install survives: the %s Subscription exists in %s — with its catalog gone, that install can no longer be traced to the bytes it resolved from", catalogNamespace, catalogServerName, subscriptionName, OperatorNamespace))
	}
	_, csvErr := dyn.Resource(csvGVR).Namespace(OperatorNamespace).Get(ctx, assembled.CSV.Name, metav1.GetOptions{})
	if csvErr != nil && !apierrors.IsNotFound(csvErr) {
		return fmt.Errorf("reading the %s CSV: %w", assembled.CSV.Name, csvErr)
	}
	if csvErr == nil {
		return bindingRefusal(fmt.Sprintf("the catalog server pod %s/%s and its ConfigMap are gone, but the Strimzi install survives: the %s CSV exists in %s — with its catalog gone, that install can no longer be traced to the bytes it resolved from", catalogNamespace, catalogServerName, assembled.CSV.Name, OperatorNamespace))
	}
	return nil
}

// bindingRefusal renders the gate's one remedy: delete and re-create.
// No in-place upgrade exists on purpose — an install this run cannot
// verifiably bind keeps serving whatever bytes its catalog server
// snapshotted until the cluster itself is rebuilt.
func bindingRefusal(finding string) error {
	return fmt.Errorf("%s — the install must be verifiably bound to the bytes this run assembled; what it cannot bind is delete-and-recreate, not an in-place upgrade (kind-ocp delete the prefix, re-create the clusters, and re-run the example)", finding)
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
