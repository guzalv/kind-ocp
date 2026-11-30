package olm

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/guzalv/kind-ocp/examples/strimzi/catalog"
)

// catalogIdentityEnv is the env name that carries the catalog content
// identity in the catalog server pod's spec. The pod spec is
// immutable, so the value is bound at creation and cannot be edited
// onto a pod that was staged from different bytes.
const catalogIdentityEnv = "KIND_OCP_CATALOG_SHA256"

// verifyCatalogBinding is the install's supply-chain gate: a reused
// catalog server must be verifiably bound to the bytes this run
// assembled, before anything is applied. Readiness alone proves
// nothing about the bytes being served — a subPath mount is a
// snapshot the kubelet never refreshes, and a same-version bundle
// respin keeps the CSV and Deployment names every later wait checks —
// so the verifiable binding is exactly the pair the install itself
// renders: an immutable ConfigMap, whose data the API server will not
// change under a running server, and the stream's SHA-256 in the
// pod's immutable spec. A pod carrying no identity or a foreign one,
// a mutable ConfigMap, different bytes, or a pod whose ConfigMap is
// gone is refused with the one remedy that is always safe. The gate
// runs before the first apply, so a refusal changes nothing on the
// cluster and an apply can never relabel an old snapshot as the
// current catalog (security round, 2026-11-30; PLAN §10).
func verifyCatalogBinding(ctx context.Context, cs kubernetes.Interface, assembled *catalog.Assembled) error {
	pod, podErr := cs.CoreV1().Pods(catalogNamespace).Get(ctx, catalogServerName, metav1.GetOptions{})
	if podErr != nil && !apierrors.IsNotFound(podErr) {
		return fmt.Errorf("reading the catalog server pod %s/%s: %w", catalogNamespace, catalogServerName, podErr)
	}
	if podErr == nil {
		if identity := catalogIdentity(pod); identity != assembled.StreamSHA256 {
			if identity == "" {
				return bindingRefusal(fmt.Sprintf("the catalog server pod %s/%s carries no %s identity — it was staged by a shape of this example that did not bind one", catalogNamespace, catalogServerName, catalogIdentityEnv))
			}
			return bindingRefusal(fmt.Sprintf("the catalog server pod %s/%s carries the catalog identity %s, but this run assembled %s", catalogNamespace, catalogServerName, identity, assembled.StreamSHA256))
		}
	}
	configMap, cmErr := cs.CoreV1().ConfigMaps(catalogNamespace).Get(ctx, catalogServerName, metav1.GetOptions{})
	if cmErr != nil && !apierrors.IsNotFound(cmErr) {
		return fmt.Errorf("reading the catalog ConfigMap %s/%s: %w", catalogNamespace, catalogServerName, cmErr)
	}
	switch {
	case cmErr != nil:
		if podErr == nil {
			return bindingRefusal(fmt.Sprintf("the catalog server pod %s/%s exists, but its catalog ConfigMap is gone — what the pod serves can no longer be traced to any bytes", catalogNamespace, catalogServerName))
		}
	case configMap.Immutable == nil || !*configMap.Immutable:
		return bindingRefusal(fmt.Sprintf("the catalog ConfigMap %s/%s is mutable — its content could have changed under the running server, so the bytes the pod serves cannot be verified", catalogNamespace, catalogServerName))
	case configMap.Data[catalogDataKey] != assembled.Stream:
		return bindingRefusal(fmt.Sprintf("the catalog ConfigMap %s/%s carries different catalog bytes than this run assembled", catalogNamespace, catalogServerName))
	}
	return nil
}

// bindingRefusal renders the gate's one remedy: delete and re-create.
// No in-place upgrade exists on purpose — the operator already on the
// cluster keeps serving whatever bytes its catalog server snapshotted
// until the cluster itself is rebuilt.
func bindingRefusal(finding string) error {
	return fmt.Errorf("%s — a reused catalog server must be verifiably bound to the bytes this run assembled; a changed or unverifiable catalog is delete-and-recreate, not an in-place upgrade (kind-ocp delete the prefix, re-create the clusters, and re-run the example)", finding)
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
