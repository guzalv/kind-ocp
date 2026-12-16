package olm

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/stackrox/kind-ocp/examples/strimzi/catalog"
	"github.com/stackrox/kind-ocp/examples/strimzi/strimizipins"
	"github.com/stackrox/kind-ocp/internal/kube"
)

// FieldManager is the example's server-side-apply ownership identity —
// the operator and the workload layers share it — distinct from every
// layer's (kube.LayerFieldManager), so the example's applies own
// exactly the fields they render.
const FieldManager = kube.FieldManager + "/strimzi-example"

// The catalog server's delivery constants: one ConfigMap key, one
// served file, one port — OLM's own convention for catalog servers.
const (
	catalogDataKey  = "catalog.json"
	catalogPort     = 50051
	catalogMountDir = "/serving"
)

// namespaceObjects renders the two namespaces the install's objects
// live in. The olm namespace is a converge on clusters the layers
// built; the operator namespace is the install's own create.
func namespaceObjects() []*unstructured.Unstructured {
	return []*unstructured.Unstructured{
		namespaceObject(OperatorNamespace),
		namespaceObject(catalogNamespace),
	}
}

func namespaceObject(name string) *unstructured.Unstructured {
	return mustUnstructured(&corev1.Namespace{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{Name: name},
	})
}

// catalogObjects renders the example's catalog server: the ConfigMap
// carrying the assembled catalog, the Service exposing it, and the Pod
// serving it. Readiness is the gRPC health probe, which is the signal
// the install waits on before it applies anything that resolves
// against the catalog. The ConfigMap is immutable and the pod's spec
// carries the stream's SHA-256, so a reused server can be verifiably
// bound to the bytes this run assembled (the binding gate reads both
// before anything is applied).
func catalogObjects(assembled *catalog.Assembled) []*unstructured.Unstructured {
	return []*unstructured.Unstructured{
		catalogConfigMap(assembled.Stream),
		catalogService(),
		catalogServerPod(assembled.StreamSHA256),
	}
}

// catalogConfigMap carries the assembled file-based catalog under one
// key, immutable: a subPath mount is a snapshot the kubelet never
// refreshes, so a ConfigMap whose data could change under a running
// server could never be proven to hold the bytes that server serves.
// Immutability closes that hole from the API side — a changed catalog
// can only arrive as a new object, never as an in-place relabel of
// the one a running server snapshotted.
func catalogConfigMap(stream string) *unstructured.Unstructured {
	immutable := true
	return mustUnstructured(&corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: catalogServerName, Namespace: catalogNamespace, Labels: catalogLabels()},
		Immutable:  &immutable,
		Data:       map[string]string{catalogDataKey: stream},
	})
}

// catalogService exposes the serving pod inside the cluster.
func catalogService() *unstructured.Unstructured {
	return mustUnstructured(&corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{Name: catalogServerName, Namespace: catalogNamespace, Labels: catalogLabels()},
		Spec: corev1.ServiceSpec{
			Selector: catalogLabels(),
			Ports: []corev1.ServicePort{{
				Name:       "grpc",
				Port:       catalogPort,
				TargetPort: intstr.FromInt32(catalogPort),
			}},
		},
	})
}

// catalogServerPod runs the pinned opm image against the committed
// catalog: the command overrides the image's own entrypoint, so the
// pinned binary serves this repo's content. The security context is
// the olm namespace's restricted PodSecurity (OLM's release labels it
// onto the namespace). The catalog reaches the server as one
// subPath-mounted file inside an otherwise-empty directory: a whole
// ConfigMap volume's kubelet-managed layout (the ..data symlink and
// its timestamped directory) reads as duplicate catalog content to
// opm's walker. A subPath mount is a snapshot: kubelet does not
// refresh it on ConfigMap content change, so a pin bump is
// delete-and-recreate, not a re-apply — and because that is true, the
// pod's immutable spec carries the stream's SHA-256 as its content
// identity, which the binding gate compares against the bytes a
// re-run assembled before anything is applied (see PLAN §10). The pod
// needs no ServiceAccount token: the catalog is inert content.
func catalogServerPod(streamSHA256 string) *unstructured.Unstructured {
	probe := &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			Exec: &corev1.ExecAction{Command: []string{"/usr/bin/grpc_health_probe", "-addr=:50051", "-rpc-timeout=5s"}},
		},
		InitialDelaySeconds: 5,
		TimeoutSeconds:      5,
		PeriodSeconds:       10,
		FailureThreshold:    30,
	}
	noToken := false
	runAsNonRoot := true
	noEscalation := false
	return mustUnstructured(&corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: catalogServerName, Namespace: catalogNamespace, Labels: catalogPodLabels()},
		Spec: corev1.PodSpec{
			AutomountServiceAccountToken: &noToken,
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot:   &runAsNonRoot,
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Containers: []corev1.Container{{
				Name:            "catalog",
				Image:           strimizipins.CatalogServerImage,
				ImagePullPolicy: corev1.PullIfNotPresent,
				// The identity env binds the pod to the exact catalog
				// bytes it was staged to serve. It lives in the spec,
				// which is immutable, so it cannot be edited onto a
				// pod that was created from different bytes.
				Env:            []corev1.EnvVar{{Name: catalogIdentityEnv, Value: streamSHA256}},
				Command:        []string{"/usr/bin/opm"},
				Args:           []string{"serve", catalogMountDir},
				Ports:          []corev1.ContainerPort{{Name: "grpc", ContainerPort: catalogPort}},
				ReadinessProbe: probe,
				LivenessProbe:  probe,
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: &noEscalation,
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
					RunAsNonRoot:             &runAsNonRoot,
				},
				VolumeMounts: []corev1.VolumeMount{
					{Name: "serving", MountPath: catalogMountDir},
					{Name: "catalog", MountPath: catalogMountDir + "/" + catalogDataKey, SubPath: catalogDataKey, ReadOnly: true},
				},
			}},
			Volumes: []corev1.Volume{
				{Name: "serving", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				{Name: "catalog", VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{Name: catalogServerName},
					},
				}},
			},
		},
	})
}

// catalogLabels is the selector tying the Service to the serving pod.
func catalogLabels() map[string]string {
	return map[string]string{"app": catalogServerName}
}

// catalogPodLabels adds the label OLM's release uses to admit catalog
// servers through its own ingress policy: the olm namespace is
// default-deny, and OLM's policy allows ingress on the catalog port
// only to pods labeled olm.catalogSource.
func catalogPodLabels() map[string]string {
	labels := catalogLabels()
	labels["olm.catalogSource"] = catalogSourceName
	return labels
}

// catalogAddress is the address the CatalogSource points at: the
// serving Service's cluster-DNS name, in the form OLM's own registry
// services use.
func catalogAddress() string {
	return fmt.Sprintf("%s.%s.svc:%d", catalogServerName, catalogNamespace, catalogPort)
}

// installObjects renders the OLM install: the CatalogSource in olm
// (the global catalog namespace OLM resolves Subscriptions against),
// and the OperatorGroup and Subscription in the operator namespace.
func installObjects() []*unstructured.Unstructured {
	return []*unstructured.Unstructured{
		catalogSource(),
		operatorGroup(),
		subscription(),
	}
}

func catalogSource() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "operators.coreos.com/v1alpha1",
		"kind":       "CatalogSource",
		"metadata":   map[string]any{"name": catalogSourceName, "namespace": catalogNamespace},
		"spec": map[string]any{
			"sourceType":  "grpc",
			"address":     catalogAddress(),
			"displayName": "Strimzi (kind-ocp example)",
		},
	}}
}

func operatorGroup() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "operators.coreos.com/v1",
		"kind":       "OperatorGroup",
		"metadata":   map[string]any{"name": operatorGroupName, "namespace": OperatorNamespace},
		"spec":       map[string]any{"targetNamespaces": []string{OperatorNamespace}},
	}}
}

// subscription renders the OLM Subscription. Its package and channel
// are the catalog's own constants (the catalog package exports them),
// so the Subscription cannot drift from the catalog the install
// serves. No config.env: the committed CSV is installed exactly as
// committed, which is the example's determinism contract.
func subscription() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "operators.coreos.com/v1alpha1",
		"kind":       "Subscription",
		"metadata":   map[string]any{"name": subscriptionName, "namespace": OperatorNamespace},
		"spec": map[string]any{
			"channel":             catalog.DefaultChannel,
			"name":                catalog.Package,
			"source":              catalogSourceName,
			"sourceNamespace":     catalogNamespace,
			"installPlanApproval": "Automatic",
		},
	}}
}

// mustUnstructured converts one typed object to the unstructured form
// the apply path takes.
func mustUnstructured(obj any) *unstructured.Unstructured {
	converted, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		panic(fmt.Sprintf("rendering %T: %v", obj, err))
	}
	return &unstructured.Unstructured{Object: converted}
}
