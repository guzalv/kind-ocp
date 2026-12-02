package monitoring

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"sort"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"

	"github.com/guzalv/kind-ocp/assets"
	"github.com/guzalv/kind-ocp/internal/layers/monitoring/catalog"
	"github.com/guzalv/kind-ocp/internal/layers/monitoring/monitoringpins"
)

// The names of everything the layer installs. Fixed, not options: they
// are the layer's identity inside one cluster.
const (
	// proofNamespace is where the layer's Prometheus instance and the
	// charts' OpenShift mode both land their ServiceMonitors and
	// PrometheusRules — the consumer's templates name it literally, so
	// the layer's proof objects and the consumer's objects meet in the
	// namespace the consumer's templates already target.
	proofNamespace = "openshift-monitoring"

	// exporterNamespace is the grounded consumer's workload namespace:
	// the StackRox example releases its charts there, and the proof
	// exporter is the stand-in workload its ServiceMonitor selects —
	// the chart's own shape, a ServiceMonitor in openshift-monitoring
	// reaching into the workload namespace through namespaceSelector.
	exporterNamespace = "stackrox"

	// catalogNamespace is OLM's global catalog namespace; the olm
	// layer creates it, and the apply here is a converge.
	catalogNamespace = "olm"

	catalogServerName = "prometheus-catalog"

	// catalogContainerName is the catalog server pod's one container,
	// the name the delivery checks read the pinned image under — by
	// name, not position.
	catalogContainerName = "catalog"

	// catalogSourceName names the CatalogSource and the pod label that
	// admits it through OLM's ingress policy; it is the catalog's
	// published package name, so the two cannot drift.
	catalogSourceName = catalog.Package

	operatorGroupName = "prometheus-operator"
	subscriptionName  = "prometheus-operator-sub"

	// prometheusName names the layer's one Prometheus instance and its
	// ServiceAccount. Real OpenShift's cluster-monitoring names its
	// platform instance prometheus-k8s, and the StackRox charts bind
	// their scrape Role in the workload namespace to exactly that
	// ServiceAccount name from openshift-monitoring — so the layer
	// takes the name the consumer's RoleBinding already targets.
	prometheusName = "prometheus-k8s"
	// prometheusServiceAccountName is the ServiceAccount the layer's
	// Prometheus pods run under — the name the StackRox charts bind
	// their workload-namespace scrape Role to (prometheus-k8s from
	// openshift-monitoring), so the consumer's own RoleBinding grants
	// this instance its scrape access verbatim.
	prometheusServiceAccountName = "prometheus-k8s"
	prometheusOperatedService    = "prometheus-operated"
	prometheusOperatedPortName   = "web"
	// prometheusOperatedPort is the governing Service's web port —
	// the number the operator's makeStatefulSetService pins at v0.70.0
	// and the boundary probe dials.
	prometheusOperatedPort = int32(9090)

	// prometheusPodSelectorKey/Val are the governing Service's pod
	// selector, read from the pinned operator's makeStatefulSetService
	// (v0.70.0): the pods the Service makes reachable are exactly the
	// pods the layer's ingress boundary must bound, so the boundary
	// selects by the same labels rather than its own.
	prometheusPodSelectorKey = "app.kubernetes.io/name"
	prometheusPodSelectorVal = "prometheus"

	// ingressBoundaryName names the NetworkPolicy that closes the
	// Prometheus web listener to workloads. The listener serves the
	// query and remote-read APIs with no authentication of their own —
	// the operator's governing Service exposes it to every pod in the
	// cluster — and the pinned operand (v2.48.0, the pinned operator's
	// compatibility-matrix default) is an affected release of
	// CVE-2026-42154 with no fixed release inside the matrix, so the
	// boundary is the compensating control the advisory itself names:
	// a firewall in front of the endpoint.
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

// The catalog server's delivery constants: one ConfigMap key, one
// served file, one port — OLM's own convention for catalog servers.
const (
	catalogDataKey  = "catalog.json"
	catalogPort     = 50051
	catalogMountDir = "/serving"
)

// operatorsAPI is the API group/version the OLM objects live in; the
// preflight asks for it, so a cluster without the olm layer fails in
// seconds instead of at the CSV wait's timeout.
const operatorsAPI = "operators.coreos.com/v1alpha1"

// namespacesToCreate is every namespace the layer's objects live in.
// The olm namespace is a converge on clusters the olm layer built;
// the other two are the layer's own creates.
func namespacesToCreate() []string {
	return []string{catalogNamespace, exporterNamespace, proofNamespace}
}

// namespaceObjects renders the namespaces the install's objects live
// in.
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

// catalogObjects renders the layer's catalog server: the ConfigMap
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
// re-run assembled before anything is applied (see PLAN §11). The pod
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
				Name:            catalogContainerName,
				Image:           monitoringpins.CatalogServerImage,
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
// and the OperatorGroup and Subscription in the proof namespace. The
// OperatorGroup scopes the install to its own namespace — the
// cluster-monitoring-like shape — but that is not a reconciliation
// boundary: OLM binds the CSV's clusterPermissions with a
// ClusterRoleBinding regardless of the group's scope, so the boundary
// is the CSV's own --namespaces argument (validated with the
// committed content), which scopes every informer the operator builds
// to the proof namespace. The charts' namespaceSelector shape needs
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

// subscription renders the OLM Subscription. Its package and channel
// are the catalog's own constants (the catalog package exports them),
// so the Subscription cannot drift from the catalog the install
// serves. No config.env: the committed CSV is installed exactly as
// committed, which is the layer's determinism contract.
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

// proofObjects renders everything the layer owns beyond the install:
// the proof exporter workload and its Service, the ServiceMonitor and
// PrometheusRule shaped like the charts' OpenShift mode, the scrape
// Role the chart's own shape grants the platform Prometheus in the
// workload namespace, the Prometheus instance's ServiceAccount, and
// the one kind-scale Prometheus instance itself.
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

// proofRole renders the scrape access the Prometheus pods need in the
// workload namespace to discover the exporter's endpoints — the same
// rule the StackRox charts grant the platform Prometheus
// (central-prometheus-k8s): get/list/watch on services, endpoints,
// and pods. The operator at this pin generates kubernetes_sd_configs
// with the endpoints role, so the discovery itself is the Prometheus
// pod's API access, not the operator's.
func proofRole() *rbacv1.Role {
	return &rbacv1.Role{
		TypeMeta:   metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "Role"},
		ObjectMeta: metav1.ObjectMeta{Name: proofRoleName, Namespace: exporterNamespace},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"services", "endpoints", "pods"}, Verbs: []string{"get", "list", "watch"}},
		},
	}
}

// proofRoleObject is proofRole's unstructured face for the apply
// path; the typed builder is what the drift check compares against,
// so the two cannot drift apart silently.
func proofRoleObject() *unstructured.Unstructured {
	return mustUnstructured(proofRole())
}

// proofRoleBinding renders the binding of the scrape Role to the
// layer's Prometheus ServiceAccount, the way the charts' RoleBinding
// binds theirs.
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

// proofRoleBindingObject is proofRoleBinding's unstructured face for
// the apply path.
func proofRoleBindingObject() *unstructured.Unstructured {
	return mustUnstructured(proofRoleBinding())
}

// exporterDeployment renders the proof exporter: the layer's own
// image, built at create from embedded source, so the scrape
// assertion depends on nothing the layer does not own. No
// ServiceAccount token (the exporter serves static content), and the
// container runs unprivileged, read-only, with every capability
// dropped.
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

// exporterService is the workload Service the ServiceMonitor selects.
// It carries the component label the monitor's selector matches, the
// label the operator's generated discovery reads off the Service.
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

// serviceMonitor is the layer's proof ServiceMonitor, shaped like the
// charts' OpenShift mode (grounded in the pinned chart tarballs): it
// lives in openshift-monitoring, selects the workload's component
// label, reaches into the workload namespace through
// namespaceSelector, and scrapes the metrics port every 30s. One
// recorded divergence: the charts' endpoint carries service-ca TLS
// (tlsConfig with certificate files mounted inside the platform
// Prometheus pod — machinery that exists only in cluster-monitoring),
// so the proof endpoint scrapes plain HTTP. That gap is the layer's
// recorded fidelity limit, not a half-imitation.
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

// prometheusRule is the layer's proof PrometheusRule, shaped like the
// charts' OpenShift mode: it lives in openshift-monitoring and
// carries a recording-rule group over the proof target. The layer's
// assertion proves the group is loaded and the recorded series
// evaluates, so the rule path is real, not just accepted by the CRD.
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

// namespaceNameSelector is the label selector that names exactly one
// namespace — the shape real OpenShift's own instances use to scope
// their inputs (cluster-monitoring matches its tenant label; the
// layer, which labels no namespaces, matches the name label instead).
func namespaceNameSelector(namespace string) map[string]any {
	return map[string]any{
		"matchLabels": map[string]any{namespaceNameLabelKey: namespace},
	}
}

// prometheusInstance is the layer's one Prometheus: kind-scale
// resources, one replica, the digest-pinned image (the operator's own
// default version at this bundle pin), and an input surface scoped to
// the proof namespace — the namespace the charts' OpenShift mode lands
// its ServiceMonitors and PrometheusRules in, so the consumer's own
// objects stay inside the scope while everything else stays outside
// it. The label selectors stay empty (every object in the scoped
// namespace); the namespace selectors name openshift-monitoring alone,
// so a ServiceMonitor or PrometheusRule written to any other namespace
// is not an input to this instance — whoever can write one inside the
// scope is the trusted writer, and the operator's watch (the CSV's
// --namespaces argument, validated with the committed content) never
// reaches beyond the same namespace either. The spec also denies
// arbitrary filesystem access through ServiceMonitors: the operator
// refuses a selected ServiceMonitor whose endpoints carry file-backed
// scrape credentials (a bearerTokenFile, a TLS config naming files),
// the channel through which a delegated ServiceMonitor writer could
// otherwise point the instance's scrapes at files the Prometheus pod
// can read — its mounted ServiceAccount token among them. What the
// denial does not cover is recorded in PLAN §11: RBAC governs what
// the Prometheus pods can discover through the Kubernetes API, not
// what credentials a scrape configuration may name or what HTTP
// destinations it may reach.
// cluster-monitoring's openshift.io/cluster-monitoring selector policy
// is deliberately not reimplemented; the fidelity limits are recorded
// in PLAN §11.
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

// nodeIngressSources reads the live nodes and returns the sorted,
// de-duplicated /32 (or /128) CIDRs the boundary allows ingress from:
// for every node, its InternalIP and the gateway of its pod CIDR. The
// kubelet's probes and the apiserver's service proxy are the two
// node-local processes that must keep reaching the Prometheus web
// listener — the probes decide the pod's readiness, and the proxy is
// the verifier's own read path — and on this substrate both appear as
// one of these two addresses: the node's primary address when the
// route leaves the node, and the pod-CIDR gateway the node's veth
// carries when it does not. Anything else — every pod, in any
// namespace — is denied. A node missing either address is a refusal,
// not a skip: a skipped node would leave its pods' probes outside the
// allow list, and a boundary with a silent hole in it is worse than a
// loud failure at install time.
func nodeIngressSources(ctx context.Context, cs kubernetes.Interface) ([]string, error) {
	nodes, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing the nodes: %w", err)
	}
	if len(nodes.Items) == 0 {
		return nil, errors.New("the cluster reports no nodes")
	}
	seen := map[string]bool{}
	var sources []string
	for i := range nodes.Items {
		node := &nodes.Items[i]
		internal := ""
		for _, addr := range node.Status.Addresses {
			if addr.Type == corev1.NodeInternalIP {
				internal = addr.Address
				break
			}
		}
		if internal == "" {
			return nil, fmt.Errorf("the node %s carries no InternalIP address", node.Name)
		}
		cidr, err := hostPrefix(internal)
		if err != nil {
			return nil, fmt.Errorf("reading the node %s's InternalIP: %w", node.Name, err)
		}
		if !seen[cidr] {
			seen[cidr] = true
			sources = append(sources, cidr)
		}
		if node.Spec.PodCIDR == "" {
			return nil, fmt.Errorf("the node %s carries no pod CIDR", node.Name)
		}
		gateway, err := podCIDRGateway(node.Spec.PodCIDR)
		if err != nil {
			return nil, fmt.Errorf("reading the node %s's pod CIDR: %w", node.Name, err)
		}
		if !seen[gateway] {
			seen[gateway] = true
			sources = append(sources, gateway)
		}
	}
	sort.Strings(sources)
	return sources, nil
}

// hostPrefix renders one address as the single-host CIDR an ipBlock
// rule reads.
func hostPrefix(addr string) (string, error) {
	ip, err := netip.ParseAddr(addr)
	if err != nil {
		return "", err
	}
	return netip.PrefixFrom(ip, ip.BitLen()).String(), nil
}

// podCIDRGateway returns the first host address of a pod CIDR as the
// single-host CIDR an ipBlock rule reads — the address the node's own
// end of a pod's veth carries, which is what node-local traffic to a
// pod on that node appears as.
func podCIDRGateway(cidr string) (string, error) {
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil {
		return "", err
	}
	gateway := prefix.Masked().Addr().Next()
	if gateway.IsValid() && prefix.Contains(gateway) {
		return netip.PrefixFrom(gateway, gateway.BitLen()).String(), nil
	}
	return "", fmt.Errorf("the pod CIDR %s has no host addresses", cidr)
}

// ingressBoundaryPolicy renders the NetworkPolicy that closes the
// Prometheus web listener to workloads: the pods it selects are the
// governing Service's own selection, so every pod the affected
// listener is reachable through is a pod the policy bounds, and the
// only ingress it allows is from the nodes' own addresses. The rule
// carries no port filter: the node's processes are the kubelet and
// the apiserver, both trusted, and a port list would have to track
// the operand's probe ports to keep the pod schedulable — a coupling
// with no security gain, since the sources alone already exclude
// every pod. What this is not is recorded in PLAN §11: it is not
// cluster-monitoring's authenticated API (real OpenShift requires a
// bearer token for the platform Prometheus's web endpoint; this
// substrate bounds the same endpoint at ingress instead), and it does
// not stop whoever can write a NetworkPolicy in the namespace from
// re-opening what it closed.
func ingressBoundaryPolicy(sources []string) *unstructured.Unstructured {
	from := make([]any, 0, len(sources))
	for _, cidr := range sources {
		from = append(from, map[string]any{"ipBlock": map[string]any{"cidr": cidr}})
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "networking.k8s.io/v1",
		"kind":       "NetworkPolicy",
		"metadata":   map[string]any{"name": ingressBoundaryName, "namespace": proofNamespace},
		"spec": map[string]any{
			"podSelector": map[string]any{
				"matchLabels": map[string]any{prometheusPodSelectorKey: prometheusPodSelectorVal},
			},
			"policyTypes": []any{"Ingress"},
			"ingress":     []any{map[string]any{"from": from}},
		},
	}}
}

// exporterGoMod is the module file of the standalone build context: a
// dependency-free module, which is what lets the builder stage
// compile it with GOPROXY=off — no network beyond the pinned builder.
const exporterGoMod = `module monitoring-proof-exporter

go 1.27
`

// dockerfile renders the image build: the digest-pinned golang builder
// compiles the embedded source into a static binary, and the scratch
// stage ships exactly that binary. The hermeticity flags are ENV, not
// build args, so no caller can weaken them (no cgo, no module
// downloads, no toolchain download).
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

// buildContext returns the docker build context. The same bytes feed
// imageRef's hash, so the image reference changes exactly when what
// goes into the image changes.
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

// imageRef derives the local image reference from the build inputs:
// no registry hostname (the image exists only locally and is never
// pulled), and a tag that is the hash of the build context, so the
// same source under the same builder pin is the same image and any
// change rolls the Deployment through a new tag.
func imageRef() string {
	h := sha256.New()
	for _, name := range buildContextFiles {
		_, _ = h.Write([]byte(name))
		_, _ = h.Write(buildContext()[name])
	}
	return fmt.Sprintf("localhost/kind-ocp/%s:sha256-%s", Name, hex.EncodeToString(h.Sum(nil))[:16])
}

// materializeContext writes the docker build context into one private
// temporary directory. The container-runtime invocation that turns it
// into an image belongs to the provider (env.BuildImage), not here.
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
// the apply path takes. It cannot fail for the objects this package
// renders; a conversion error is a programming bug, and panicking
// names it at the source.
func mustUnstructured(obj runtime.Object) *unstructured.Unstructured {
	converted, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		panic(fmt.Sprintf("monitoring: rendering %T: %v", obj, err))
	}
	return &unstructured.Unstructured{Object: converted}
}
