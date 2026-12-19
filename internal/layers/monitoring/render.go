package monitoring

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/stackrox/kind-ocp/assets"
	"github.com/stackrox/kind-ocp/internal/layers/monitoring/catalog"
	"github.com/stackrox/kind-ocp/internal/layers/monitoring/monitoringpins"
)

// The names of everything the layer installs: fixed identity inside one
// cluster, not options.
const (
	// proofNamespace is where the charts' OpenShift mode lands its
	// ServiceMonitors and PrometheusRules; the consumer's templates name
	// it literally.
	proofNamespace = "openshift-monitoring"

	// exporterNamespace is the grounded consumer's workload namespace:
	// the StackRox charts release there, and the proof exporter is the
	// stand-in workload its ServiceMonitor selects.
	exporterNamespace = "stackrox"

	// catalogNamespace is OLM's global catalog namespace; the olm layer
	// creates it, so the apply here is a converge.
	catalogNamespace = "olm"

	catalogServerName = "prometheus-catalog"

	// catalogContainerName: the delivery checks read the pinned image by
	// name, not position.
	catalogContainerName = "catalog"

	// catalogSourceName names the CatalogSource and the pod label that
	// admits it through OLM's ingress policy — the catalog's published
	// package name, so the two cannot drift.
	catalogSourceName = catalog.Package

	operatorGroupName = "prometheus-operator"
	subscriptionName  = "prometheus-operator-sub"

	// prometheusName and prometheusServiceAccountName take the name the
	// StackRox charts bind their workload-namespace scrape Role to:
	// prometheus-k8s from openshift-monitoring.
	prometheusName               = "prometheus-k8s"
	prometheusServiceAccountName = "prometheus-k8s"
	prometheusOperatedService    = "prometheus-operated"
	prometheusOperatedPortName   = "web"
	// prometheusOperatedPort is the governing Service's web port, pinned
	// by the operator's makeStatefulSetService at v0.70.0 and dialed by
	// the boundary probe.
	prometheusOperatedPort = int32(9090)

	// prometheusPodSelectorKey/Val are the governing Service's pod
	// selector, read from the pinned operator (v0.70.0): the boundary
	// must bound exactly the pods the Service makes reachable.
	prometheusPodSelectorKey = "app.kubernetes.io/name"
	prometheusPodSelectorVal = "prometheus"

	// controlPlaneNodeRoleLabel is kind's own bootstrap label, present on
	// every kind cluster whatever layers the profile carries (unlike the
	// OpenShift role labels the node-labels layer converges), so the
	// instance's pin adds no layer prerequisite. The pin is about the
	// read path: see prometheusInstance.
	controlPlaneNodeRoleLabel = "node-role.kubernetes.io/control-plane"

	// ingressBoundaryName closes the Prometheus web listener to
	// workloads: the listener serves its APIs unauthenticated, and the
	// pinned operand (v2.48.0) is an affected release of CVE-2026-42154
	// with no fixed release inside the operator's compatibility matrix —
	// the boundary is the compensating control.
	ingressBoundaryName = "prometheus-web-ingress"

	exporterName         = "monitoring-proof-exporter"
	exporterContainer    = "exporter"
	exporterPortName     = "metrics"
	exporterPort         = int32(8080)
	serviceMonitorName   = "monitoring-proof"
	prometheusRuleName   = "monitoring-proof"
	proofRoleName        = "monitoring-proof-k8s"
	ruleGroupName        = "kind-ocp.monitoring-proof"
	recordedMetricName   = "kind_ocp:monitoring_proof:up"
	exporterGaugeName    = "kind_ocp_monitoring_proof_up"
	exporterSelectorKey  = "app.kubernetes.io/name"
	exporterSelectorVal  = exporterName
	componentLabelKey    = "app.kubernetes.io/component"
	componentLabelValue  = "monitoring-proof"
	proofPartOfLabelKey  = "app.kubernetes.io/part-of"
	proofPartOfLabelVal  = "kind-ocp"
	scrapeInterval       = "30s"
	recordedMetricUpExpr = `max(up{namespace="stackrox",service="monitoring-proof-exporter"})`
)

// The catalog server's delivery constants (OLM's own convention).
const (
	catalogDataKey  = "catalog.json"
	catalogPort     = 50051
	catalogMountDir = "/serving"
)

// operatorsAPI: the preflight asks for it, so a cluster without the olm
// layer fails in seconds instead of at the CSV wait's timeout.
const operatorsAPI = "operators.coreos.com/v1alpha1"

// namespacesToCreate is every namespace the layer's objects live in; the
// olm namespace is a converge on clusters the olm layer built.
func namespacesToCreate() []string {
	return []string{catalogNamespace, exporterNamespace, proofNamespace}
}

// namespaceObjects renders the namespaces the install's objects live in.
func namespaceObjects() []*unstructured.Unstructured {
	out := make([]*unstructured.Unstructured, 0, 3)
	for _, ns := range namespacesToCreate() {
		out = append(out, mustUnstructured(&corev1.Namespace{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
			ObjectMeta: metav1.ObjectMeta{Name: ns},
		}))
	}
	return out
}

// catalogObjects renders the layer's catalog server: ConfigMap, Service,
// Pod. Readiness is the gRPC health probe — the signal the install waits
// on before applying anything that resolves against the catalog. The
// ConfigMap is immutable and the pod spec carries the stream's SHA-256,
// so a reused server can be verifiably bound to the bytes this run
// assembled (the binding gate reads both).
func catalogObjects(assembled *catalog.Assembled) []*unstructured.Unstructured {
	return []*unstructured.Unstructured{
		catalogConfigMap(assembled.Stream),
		catalogService(),
		catalogServerPod(assembled.StreamSHA256),
	}
}

// catalogConfigMap is immutable on purpose: a subPath mount is a
// snapshot the kubelet never refreshes, so a catalog whose data could
// change under a running server could never be proven to hold the bytes
// that server serves. A changed catalog must arrive as a new object.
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
// catalog; the command overrides the image's entrypoint so the pinned
// binary serves this repo's content. The catalog is one subPath-mounted
// file: opm's walker reads a whole-ConfigMap volume's kubelet-managed
// layout (the ..data symlink) as duplicate content. A subPath mount is
// a snapshot the kubelet does not refresh, so a pin bump is
// delete-and-recreate, and the pod's immutable spec carries the stream's
// SHA-256 as content identity, which the binding gate compares against
// the bytes a re-run assembled (PLAN §11). No ServiceAccount token: the
// catalog is inert content.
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
				Name:            catalogContainerName,
				Image:           monitoringpins.CatalogServerImage,
				ImagePullPolicy: corev1.PullIfNotPresent,
				// The identity env binds the pod to the exact catalog
				// bytes it was staged to serve; living in the immutable
				// spec, it cannot be edited onto a pod created from
				// different bytes.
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
// default-deny, and OLM's policy allows ingress on the catalog port only
// to pods labeled olm.catalogSource.
func catalogPodLabels() map[string]string {
	labels := catalogLabels()
	labels["olm.catalogSource"] = catalogSourceName
	return labels
}

// catalogAddress is the address the CatalogSource points at, in the form
// OLM's own registry services use.
func catalogAddress() string {
	return fmt.Sprintf("%s.%s.svc:%d", catalogServerName, catalogNamespace, catalogPort)
}

// installObjects renders the OLM install: CatalogSource in olm, and
// OperatorGroup and Subscription in the proof namespace. The
// OperatorGroup's scope is not a reconciliation boundary — OLM binds the
// CSV's clusterPermissions cluster-wide regardless of it — so the
// boundary is the CSV's --namespaces argument (validated with the
// committed content), which scopes every informer the operator builds to
// the proof namespace. The charts' namespaceSelector shape needs
// nothing beyond it: that selector names the target namespaces the
// Prometheus pods discover through their own API access, not
// namespaces the operator watches.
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
			"displayName": "Prometheus Operator (kind-ocp monitoring layer)",
		},
	}}
}

func operatorGroup() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "operators.coreos.com/v1",
		"kind":       "OperatorGroup",
		"metadata":   map[string]any{"name": operatorGroupName, "namespace": proofNamespace},
		"spec":       map[string]any{"targetNamespaces": []string{proofNamespace}},
	}}
}

// subscription takes its package and channel from the catalog's own
// constants, so it cannot drift from the catalog the install serves. No
// config.env: the committed CSV is installed exactly as committed — the
// layer's determinism contract.
func subscription() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "operators.coreos.com/v1alpha1",
		"kind":       "Subscription",
		"metadata":   map[string]any{"name": subscriptionName, "namespace": proofNamespace},
		"spec": map[string]any{
			"channel":             catalog.DefaultChannel,
			"name":                catalog.Package,
			"source":              catalogSourceName,
			"sourceNamespace":     catalogNamespace,
			"installPlanApproval": "Automatic",
		},
	}}
}

// proofObjects renders everything the layer owns beyond the install.
func proofObjects(exporterImage string) []*unstructured.Unstructured {
	return []*unstructured.Unstructured{
		prometheusServiceAccountObject(),
		proofRoleObject(),
		proofRoleBindingObject(),
		exporterDeployment(exporterImage),
		exporterService(),
		serviceMonitor(),
		prometheusRule(),
		prometheusInstance(),
	}
}

// prometheusServiceAccountObject renders the identity the layer's
// Prometheus pods run under.
func prometheusServiceAccountObject() *unstructured.Unstructured {
	return mustUnstructured(&corev1.ServiceAccount{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceAccount"},
		ObjectMeta: metav1.ObjectMeta{Name: prometheusServiceAccountName, Namespace: proofNamespace},
	})
}

// proofRole is the scrape access the Prometheus pods need in the
// workload namespace — the same rule the StackRox charts grant the
// platform Prometheus: get/list/watch on services, endpoints, and pods.
// The operator generates kubernetes_sd_configs with the endpoints role,
// so the discovery is the Prometheus pod's own API access.
func proofRole() *rbacv1.Role {
	return &rbacv1.Role{
		TypeMeta:   metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "Role"},
		ObjectMeta: metav1.ObjectMeta{Name: proofRoleName, Namespace: exporterNamespace},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"services", "endpoints", "pods"}, Verbs: []string{"get", "list", "watch"}},
		},
	}
}

// proofRoleObject is proofRole's unstructured face for the apply path;
// the typed builder is what the drift check compares against, so the two
// cannot drift apart silently.
func proofRoleObject() *unstructured.Unstructured {
	return mustUnstructured(proofRole())
}

// proofRoleBinding binds the scrape Role to the layer's Prometheus
// ServiceAccount, the way the charts' RoleBinding binds theirs.
func proofRoleBinding() *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		TypeMeta:   metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "RoleBinding"},
		ObjectMeta: metav1.ObjectMeta{Name: proofRoleName, Namespace: exporterNamespace},
		Subjects: []rbacv1.Subject{{
			Kind:      rbacv1.ServiceAccountKind,
			Name:      prometheusServiceAccountName,
			Namespace: proofNamespace,
		}},
		RoleRef: rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "Role",
			Name:     proofRoleName,
		},
	}
}

// proofRoleBindingObject is proofRoleBinding's unstructured face for the
// apply path.
func proofRoleBindingObject() *unstructured.Unstructured {
	return mustUnstructured(proofRoleBinding())
}

// exporterDeployment renders the proof exporter from the layer's own
// image, built at create from embedded source, so the scrape assertion
// depends on nothing the layer does not own. No ServiceAccount token
// (static content), unprivileged, read-only, all capabilities dropped.
func exporterDeployment(imageRef string) *unstructured.Unstructured {
	labels := map[string]string{
		exporterSelectorKey: exporterName,
		componentLabelKey:   componentLabelValue,
	}
	runAsNonRoot := true
	runAsUser := int64(65534) // nobody: the exporter needs no privileges
	allowEscalation := false
	readOnlyRoot := true
	noToken := false
	return mustUnstructured(&appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Name: exporterName, Namespace: exporterNamespace, Labels: labels},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{exporterSelectorKey: exporterName}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: &noToken,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: &runAsNonRoot,
						RunAsUser:    &runAsUser,
					},
					Containers: []corev1.Container{{
						Name:            exporterContainer,
						Image:           imageRef,
						ImagePullPolicy: corev1.PullNever,
						Ports:           []corev1.ContainerPort{{Name: exporterPortName, ContainerPort: exporterPort}},
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: &allowEscalation,
							ReadOnlyRootFilesystem:   &readOnlyRoot,
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
						},
					}},
				},
			},
		},
	})
}

// exporterService is the workload Service the ServiceMonitor selects,
// carrying the component label the monitor's selector matches.
func exporterService() *unstructured.Unstructured {
	return mustUnstructured(&corev1.Service{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      exporterName,
			Namespace: exporterNamespace,
			Labels:    map[string]string{exporterSelectorKey: exporterName, componentLabelKey: componentLabelValue},
		},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{exporterSelectorKey: exporterName},
			Ports: []corev1.ServicePort{{
				Name:       exporterPortName,
				Port:       exporterPort,
				TargetPort: intstr.FromInt32(exporterPort),
			}},
		},
	})
}

// serviceMonitor is shaped like the charts' OpenShift mode (grounded in
// the pinned chart tarballs): it lives in openshift-monitoring, reaches
// into the workload namespace through namespaceSelector, and scrapes
// every 30s. One recorded divergence: the charts' endpoint carries
// service-ca TLS that exists only in cluster-monitoring, so the proof
// endpoint scrapes plain HTTP — the layer's recorded fidelity limit.
func serviceMonitor() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "monitoring.coreos.com/v1",
		"kind":       "ServiceMonitor",
		"metadata": map[string]any{
			"name":      serviceMonitorName,
			"namespace": proofNamespace,
			"labels":    map[string]any{proofPartOfLabelKey: proofPartOfLabelVal},
		},
		"spec": map[string]any{
			"selector": map[string]any{
				"matchLabels": map[string]any{componentLabelKey: componentLabelValue},
			},
			"namespaceSelector": map[string]any{
				"matchNames": []string{exporterNamespace},
			},
			"endpoints": []any{map[string]any{
				"interval": scrapeInterval,
				"path":     "metrics",
				"port":     exporterPortName,
			}},
		},
	}}
}

// prometheusRule is shaped like the charts' OpenShift mode: a recording
// rule group in openshift-monitoring. The layer's assertion proves the
// group is loaded and the recorded series evaluates, so the rule path is
// real, not just accepted by the CRD.
func prometheusRule() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "monitoring.coreos.com/v1",
		"kind":       "PrometheusRule",
		"metadata": map[string]any{
			"name":      prometheusRuleName,
			"namespace": proofNamespace,
			"labels":    map[string]any{proofPartOfLabelKey: proofPartOfLabelVal},
		},
		"spec": map[string]any{
			"groups": []any{map[string]any{
				"name":     ruleGroupName,
				"interval": scrapeInterval,
				"rules": []any{map[string]any{
					"record": recordedMetricName,
					"expr":   recordedMetricUpExpr,
				}},
			}},
		},
	}}
}

// namespaceNameLabelKey is the immutable label every namespace carries
// since Kubernetes 1.21, whose value is the namespace's own name: the
// one label a LabelSelector can name a single namespace by.
const namespaceNameLabelKey = "kubernetes.io/metadata.name"

// namespaceNameSelector names exactly one namespace — the shape real
// OpenShift's own instances use to scope their inputs; this layer, which
// labels no namespaces, matches the name label instead.
func namespaceNameSelector(namespace string) map[string]any {
	return map[string]any{
		"matchLabels": map[string]any{namespaceNameLabelKey: namespace},
	}
}

// prometheusInstance is the layer's one Prometheus: kind-scale, one
// replica, digest-pinned (the operator's default version at this bundle
// pin), with an input surface scoped to the proof namespace — the
// namespace the charts' OpenShift mode lands its objects in, so the
// consumer's own objects stay inside the scope while everything else
// stays outside it. Whoever can write a ServiceMonitor or PrometheusRule
// inside the scope is the trusted writer; the operator's watch (the
// CSV's --namespaces argument) never reaches beyond it either. The
// arbitraryFSAccessThroughSMs denial makes the operator refuse a
// selected ServiceMonitor carrying file-backed scrape credentials
// (bearerTokenFile, TLS config naming files) — the channel through which
// a delegated writer could point the scrapes at files the Prometheus pod
// can read, its mounted ServiceAccount token among them. What the denial
// does not cover is recorded in PLAN §11.
//
// The control-plane pin is the read path, not capacity: kindnet exempts
// the node's own root processes (per node), and the verifier — like
// every reader through the apiserver's service proxy — connects as the
// control-plane node's root. On a worker the boundary would drop those
// reads and the proof could never pass. The pin keys on kind's own
// control-plane label so a profile without the node-labels layer stays
// valid; a workload's connection is refused from any node, because its
// source is a pod, not the node's root.
func prometheusInstance() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "monitoring.coreos.com/v1",
		"kind":       "Prometheus",
		"metadata": map[string]any{
			"name":      prometheusName,
			"namespace": proofNamespace,
		},
		"spec": map[string]any{
			"replicas":                        int64(1),
			"image":                           monitoringpins.PrometheusImage,
			"serviceAccountName":              prometheusServiceAccountName,
			"nodeSelector":                    map[string]any{controlPlaneNodeRoleLabel: ""},
			"serviceMonitorSelector":          map[string]any{},
			"serviceMonitorNamespaceSelector": namespaceNameSelector(proofNamespace),
			"ruleSelector":                    map[string]any{},
			"ruleNamespaceSelector":           namespaceNameSelector(proofNamespace),
			"arbitraryFSAccessThroughSMs":     map[string]any{"deny": true},
			"retentionSize":                   "1GB",
			"resources": map[string]any{
				"requests": map[string]any{"cpu": "100m", "memory": "256Mi"},
				"limits":   map[string]any{"memory": "512Mi"},
			},
		},
	}}
}

// ingressBoundaryPolicy is a default-deny for ingress selecting the
// governing Service's own pods — every pod the affected listener is
// reachable through, no source allowed at all. The node-local paths that
// must survive (kubelet probes, the apiserver's service proxy) do so
// because kindnet exempts the node's own root processes from policy
// enforcement (read from the node's nftables, PLAN §11); the exemption
// is per node, which is why prometheusInstance pins the proof workload
// to the control plane. It is not cluster-monitoring's authenticated
// API, and it does not stop whoever can write a NetworkPolicy in the
// namespace from re-opening what it closed (PLAN §11).
func ingressBoundaryPolicy() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "networking.k8s.io/v1",
		"kind":       "NetworkPolicy",
		"metadata":   map[string]any{"name": ingressBoundaryName, "namespace": proofNamespace},
		"spec": map[string]any{
			"podSelector": map[string]any{
				"matchLabels": map[string]any{prometheusPodSelectorKey: prometheusPodSelectorVal},
			},
			"policyTypes": []any{"Ingress"},
		},
	}}
}

// exporterGoMod is a dependency-free module, which is what lets the
// builder stage compile it with GOPROXY=off.
const exporterGoMod = `module monitoring-proof-exporter

go 1.27
`

// dockerfile renders the image build: the digest-pinned golang builder
// compiles the embedded source into a static binary and the scratch
// stage ships exactly that binary. The hermeticity flags are ENV, not
// build args, so no caller can weaken them.
func dockerfile() string {
	return fmt.Sprintf(`# Generated by kind-ocp's monitoring layer; the builder is the pinned
# external input (monitoringpins.BuilderImage), the source is this repo's
# embedded assets/monitoring-exporter.
FROM %s AS build
ENV CGO_ENABLED=0 GOPROXY=off GOTOOLCHAIN=local
WORKDIR /src
COPY go.mod main.go ./
RUN go build -trimpath -o /out/monitoring-proof-exporter .
FROM scratch
COPY --from=build /out/monitoring-proof-exporter /monitoring-proof-exporter
ENTRYPOINT ["/monitoring-proof-exporter"]
`, monitoringpins.BuilderImage)
}

// buildContext returns the docker build context; the same bytes feed
// imageRef's hash, so the image reference changes exactly when what goes
// into the image changes.
func buildContext() map[string][]byte {
	return map[string][]byte{
		"Dockerfile": []byte(dockerfile()),
		"go.mod":     []byte(exporterGoMod),
		"main.go":    []byte(assets.MonitoringProofExporterMain),
	}
}

// buildContextFiles is the context's file list in the fixed order the
// hash walks.
var buildContextFiles = []string{"Dockerfile", "go.mod", "main.go"}

// imageRef derives the local image reference from the build inputs: no
// registry hostname (the image is never pulled), and a tag that is the
// hash of the build context, so the same source under the same builder
// pin is the same image and any change rolls the Deployment.
func imageRef() string {
	h := sha256.New()
	for _, name := range buildContextFiles {
		_, _ = h.Write([]byte(name))
		_, _ = h.Write(buildContext()[name])
	}
	return fmt.Sprintf("localhost/kind-ocp/%s:sha256-%s", Name, hex.EncodeToString(h.Sum(nil))[:16])
}

// materializeContext writes the docker build context into one private
// temporary directory; the container-runtime invocation belongs to the
// provider (env.BuildImage), not here.
func materializeContext() (string, error) {
	dir, err := os.MkdirTemp("", "kind-ocp-monitoring-")
	if err != nil {
		return "", fmt.Errorf("building the monitoring proof exporter image: %w", err)
	}
	for name, content := range buildContext() {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			_ = os.RemoveAll(dir)
			return "", fmt.Errorf("building the monitoring proof exporter image: writing %s: %w", name, err)
		}
	}
	return dir, nil
}

// mustUnstructured converts one typed object to the unstructured form
// the apply path takes; conversion cannot fail for the objects this
// package renders, and panicking names the programming bug at its
// source.
func mustUnstructured(obj runtime.Object) *unstructured.Unstructured {
	converted, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		panic(fmt.Sprintf("monitoring: rendering %T: %v", obj, err))
	}
	return &unstructured.Unstructured{Object: converted}
}
