package monitoring

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"

	"github.com/stackrox/kind-ocp/internal/kube"
	"github.com/stackrox/kind-ocp/internal/layers/monitoring/catalog"
	"github.com/stackrox/kind-ocp/internal/layers/monitoring/monitoringpins"
)

// rbacDriftProblems reports every way the stored scrape RBAC drifts
// from the shape the layer renders, as failure detail lines. The
// Role and RoleBinding in the workload namespace are the Prometheus
// pods' reach — the security boundary — so an extra verb or rule is
// drift even though the proof still passes, and a re-bound Role
// hands that reach to another identity. Rule order carries no meaning
// in the API and is compared order-insensitively; rule content,
// subjects, and roleRef are compared exactly.
func rbacDriftProblems(ctx context.Context, cs kubernetes.Interface) []string {
	var problems []string
	wantRole := proofRole()
	wantBinding := proofRoleBinding()

	role, err := cs.RbacV1().Roles(exporterNamespace).Get(ctx, proofRoleName, metav1.GetOptions{})
	if err != nil {
		return append(problems, fmt.Sprintf("reading the %s/%s Role: %v (was the %s layer applied?)", exporterNamespace, proofRoleName, err, Name))
	}
	if !sameRules(role.Rules, wantRole.Rules) {
		problems = append(problems, fmt.Sprintf("the %s/%s Role grants %s, want exactly %s: the Role is the Prometheus pods' reach into the workload namespace, and a broader one reads beyond the layer's scope", exporterNamespace, proofRoleName, ruleSummary(role.Rules), ruleSummary(wantRole.Rules)))
	}
	binding, err := cs.RbacV1().RoleBindings(exporterNamespace).Get(ctx, proofRoleName, metav1.GetOptions{})
	if err != nil {
		return append(problems, fmt.Sprintf("reading the %s/%s RoleBinding: %v (was the %s layer applied?)", exporterNamespace, proofRoleName, err, Name))
	}
	wantSubjects := wantBinding.Subjects
	if len(binding.Subjects) != len(wantSubjects) ||
		binding.Subjects[0].Kind != wantSubjects[0].Kind ||
		binding.Subjects[0].Name != wantSubjects[0].Name ||
		binding.Subjects[0].Namespace != wantSubjects[0].Namespace {
		problems = append(problems, fmt.Sprintf("the %s/%s RoleBinding binds subjects %+v, want exactly the layer's Prometheus ServiceAccount %s/%s: a re-bound Role hands the scrape reach to another identity", exporterNamespace, proofRoleName, binding.Subjects, proofNamespace, prometheusServiceAccountName))
	}
	wantRef := wantBinding.RoleRef
	if binding.RoleRef.Kind != wantRef.Kind || binding.RoleRef.Name != wantRef.Name {
		problems = append(problems, fmt.Sprintf("the %s/%s RoleBinding references %s %q, want the layer's Role %q", exporterNamespace, proofRoleName, binding.RoleRef.Kind, binding.RoleRef.Name, wantRef.Name))
	}
	return problems
}

// exporterContainerImage returns the exporter Deployment's exporter
// container image — the one the layer renders under
// exporterContainer — or "" when the Deployment carries none.
// Matching by name, not position: a sidecar in front of the exporter
// is not the exporter.
func exporterContainerImage(deployment *appsv1.Deployment) string {
	for i := range deployment.Spec.Template.Spec.Containers {
		if deployment.Spec.Template.Spec.Containers[i].Name == exporterContainer {
			return deployment.Spec.Template.Spec.Containers[i].Image
		}
	}
	return ""
}

// prometheusScopeProblems reports every way the live Prometheus
// instance's input surface drifts from the shape the layer renders, as
// failure detail lines. The instance is the monitoring stack's input
// surface: whoever can write a ServiceMonitor or PrometheusRule inside
// its scope controls what it scrapes and which rules it evaluates, and
// the scrape credentials and HTTP destinations a ServiceMonitor names
// are the Prometheus pod's own reach, not something its RBAC bounds —
// RBAC governs Kubernetes discovery, never what a scrape configuration
// uses or where it connects. The rendered shape is therefore part of
// the layer's security contract, and drift is a finding even though
// the proof still passes: a namespace selector drifted from the
// render changes which namespaces' objects become the instance's
// inputs (an empty one selects every namespace, past the boundary the
// operator's watch was scoped to), and a missing or false
// arbitraryFSAccessThroughSMs.deny reopens the file-backed scrape
// credentials the denial makes the operator refuse (a bearerTokenFile,
// a TLS config naming files — the channel to the files the Prometheus
// pod can read, its mounted ServiceAccount token among them). The
// node-role pin is checked beside them: it is the read path, not a
// placement preference, so a drifted pin is drift even while the
// instance still answers.
func prometheusScopeProblems(prom *unstructured.Unstructured) []string {
	var problems []string
	deny, found, err := unstructured.NestedBool(prom.Object, "spec", "arbitraryFSAccessThroughSMs", "deny")
	switch {
	case err != nil:
		problems = append(problems, fmt.Sprintf("reading the %s Prometheus's spec.arbitraryFSAccessThroughSMs.deny: %v", prometheusName, err))
	case !found || !deny:
		problems = append(problems, fmt.Sprintf("the %s Prometheus's arbitraryFSAccessThroughSMs.deny is %s, want true — the protection that makes the operator refuse a selected ServiceMonitor carrying file-backed scrape credentials (a bearerTokenFile, a TLS config naming files); without it, whoever can write a ServiceMonitor inside the instance's scope can point the instance's scrapes at files the Prometheus pod can read, its mounted ServiceAccount token among them", prometheusName, boolWord(found, deny)))
	}
	// The control-plane pin: not a placement preference but the read
	// path. The ingress boundary survives only the node's own root
	// processes (per node), and the apiserver's service proxy — the
	// verifier's read path — connects as the control-plane node's
	// root, so an instance the scheduler moves to a worker node
	// keeps its listener closed to exactly the reads the proof makes.
	// The key's presence is checked explicitly: a map read collapses
	// a missing key into the empty value, so a singleton selector
	// with the wrong key and an empty value would otherwise pass.
	nodeSelector, found, err := unstructured.NestedStringMap(prom.Object, "spec", "nodeSelector")
	if err != nil {
		problems = append(problems, fmt.Sprintf("reading the %s Prometheus's spec.nodeSelector: %v", prometheusName, err))
	} else if value, ok := nodeSelector[controlPlaneNodeRoleLabel]; !found || !ok || value != "" || len(nodeSelector) != 1 {
		problems = append(problems, fmt.Sprintf("the %s Prometheus's nodeSelector is %+v, want exactly the control-plane pin {%s: \"\"} — the ingress boundary admits only the node's own root processes, so the instance must share the apiserver's node for the verifier's proxied reads to reach it; off that node the boundary drops them", prometheusName, nodeSelector, controlPlaneNodeRoleLabel))
	}
	for _, field := range []string{"serviceMonitorNamespaceSelector", "ruleNamespaceSelector"} {
		want := namespaceNameSelector(proofNamespace)
		got, found, err := unstructured.NestedFieldNoCopy(prom.Object, "spec", field)
		switch {
		case err != nil:
			problems = append(problems, fmt.Sprintf("reading the %s Prometheus's spec.%s: %v", prometheusName, field, err))
		case !found || !reflect.DeepEqual(got, want):
			problems = append(problems, fmt.Sprintf("the %s Prometheus's %s is %+v, want the render's scoping to %s — the namespace selectors are the instance's input surface: a drifted one changes which namespaces' ServiceMonitors and PrometheusRules become this instance's inputs (an empty selector selects every namespace)", prometheusName, field, got, proofNamespace))
		}
	}
	return problems
}

// boolWord renders a possibly-absent boolean for a failure line.
func boolWord(found bool, value bool) string {
	if !found {
		return "absent"
	}
	return fmt.Sprintf("%t", value)
}

// ingressBoundaryProblems reports every way the stored ingress
// boundary drifts from the shape the layer renders, as failure detail
// lines. The boundary is the compensating control for the pinned
// operand's CVE-2026-42154 exposure: the Prometheus web listener
// serves its APIs unauthenticated, and without the policy every pod
// in the cluster reaches it through the governing Service. A PASS
// must therefore certify the policy as rendered — selecting the
// governing Service's own pods (the whole selector, labels and
// expressions: either half can broaden the selected pod set and
// leave the listener open behind it), policing Ingress (an
// egress-only policy is not a boundary), and allowing no ingress
// rule at all: the rendered boundary is a default-deny, any rule is
// an allowance, and a rule with no from matches every source. What
// the check cannot see is recorded in PLAN §11: another policy
// selecting the same pods can re-open what this one closed, and the
// trust boundary for that is the namespace — whoever can write a
// NetworkPolicy in openshift-monitoring is inside it.
func ingressBoundaryProblems(ctx context.Context, cs kubernetes.Interface) []string {
	var problems []string
	policy, err := cs.NetworkingV1().NetworkPolicies(proofNamespace).Get(ctx, ingressBoundaryName, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return []string{fmt.Sprintf("the ingress boundary NetworkPolicy %s/%s is gone — without it every pod in the cluster reaches the Prometheus web listener through the governing Service, and the pinned operand's remote-read endpoint is an affected release of CVE-2026-42154 (the boundary is the compensating control; re-run create to restore it)", proofNamespace, ingressBoundaryName)}
	case err != nil:
		return []string{fmt.Sprintf("reading the ingress boundary NetworkPolicy %s/%s: %v (was the %s layer applied?)", proofNamespace, ingressBoundaryName, err, Name)}
	}
	wantSelector := map[string]string{prometheusPodSelectorKey: prometheusPodSelectorVal}
	if !reflect.DeepEqual(policy.Spec.PodSelector.MatchLabels, wantSelector) || len(policy.Spec.PodSelector.MatchExpressions) > 0 {
		problems = append(problems, fmt.Sprintf("the ingress boundary NetworkPolicy %s/%s selects %v with expressions %v, want exactly %v and no expressions — the governing Service's own pod selector (read from the pinned operator), so a drifted selector bounds some other pod set and leaves the web listener open behind it", proofNamespace, ingressBoundaryName, policy.Spec.PodSelector.MatchLabels, policy.Spec.PodSelector.MatchExpressions, wantSelector))
	}
	if !slices.Contains(policy.Spec.PolicyTypes, networkingv1.PolicyTypeIngress) {
		problems = append(problems, fmt.Sprintf("the ingress boundary NetworkPolicy %s/%s polices %v, want Ingress among its policy types — a policy that does not police ingress bounds nothing about who may connect", proofNamespace, ingressBoundaryName, policy.Spec.PolicyTypes))
	}
	if len(policy.Spec.Ingress) > 0 {
		problems = append(problems, fmt.Sprintf("the ingress boundary NetworkPolicy %s/%s carries %d ingress rule(s) (%+v), want none — the boundary is a default-deny: any rule is an allowance, and a rule with no from matches every source", proofNamespace, ingressBoundaryName, len(policy.Spec.Ingress), policy.Spec.Ingress))
	}
	return problems
}

// catalogDeliveryProblems is Verify's catalog check: the delivery a
// PASS certifies is a live server, reachable at the address the
// install resolves against, and bound to the bytes this binary
// assembles. The pre-apply gate reads absence permissively — it is
// about to stage what is missing, so it accepts a missing pod beside
// a matching ConfigMap — but Verify stages nothing, so the
// requirements are absolute: the pod itself (a surviving ConfigMap
// certifies nothing about what serves the catalog bytes), not
// terminating and Ready (a pod under deletion has no replacement
// path — a bare pod is never rescheduled — and the readiness probe
// is the gRPC health check, so only a Ready pod is serving), its
// content identity and its container (the render's named one,
// running the pinned opm image — the apply path gets both from the
// pod spec's immutability, a foreign pod failing the apply, while a
// read-only check must read them), the ConfigMap present, immutable,
// and carrying exactly the assembled bytes, the Service the
// CatalogSource's address resolves to (present, routing the catalog
// port to the numeric targetPort the render pins under the
// ClusterIP type, and selecting the server pod — the expected
// wiring behind the address, not an end-to-end probe of it), and
// the CatalogSource itself
// present and addressing the layer's server. The identity, ConfigMap,
// gone-ConfigMap, and retained-image findings are the shared leaves
// the pre-apply gate refuses; read failures are problems naming the
// read, the way Verify's other blocks report them.
func catalogDeliveryProblems(ctx context.Context, client *kube.Client, assembled *catalog.Assembled) []string {
	var problems []string
	pod, podErr := client.Clientset.CoreV1().Pods(catalogNamespace).Get(ctx, catalogServerName, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(podErr):
		return []string{fmt.Sprintf("the catalog server pod %s/%s is gone — Verify requires the live server this layer stages: a surviving ConfigMap certifies nothing about what serves the catalog bytes", catalogNamespace, catalogServerName)}
	case podErr != nil:
		return []string{fmt.Sprintf("reading the catalog server pod %s/%s: %v", catalogNamespace, catalogServerName, podErr)}
	}
	if pod.DeletionTimestamp != nil {
		problems = append(problems, fmt.Sprintf("the catalog server pod %s/%s is terminating (deletionTimestamp set) — a bare pod has no replacement path, so the deletion or drain removing it ends this delivery, and a pod still counted Ready meanwhile certifies nothing", catalogNamespace, catalogServerName))
	}
	if !podReady(pod) {
		problems = append(problems, fmt.Sprintf("the catalog server pod %s/%s is not Ready (%s) — the readiness probe is the gRPC health check, so a pod that is not Ready is not serving the catalog", catalogNamespace, catalogServerName, podObservation(pod)))
	}
	if finding := podIdentityFinding(pod, assembled); finding != "" {
		problems = append(problems, finding)
	}
	if image, ok := catalogContainerImage(pod); !ok {
		problems = append(problems, fmt.Sprintf("the catalog server pod %s/%s carries no container named %s — the render stages exactly one, the pinned catalog server", catalogNamespace, catalogServerName, catalogContainerName))
	} else if image != monitoringpins.CatalogServerImage {
		problems = append(problems, fmt.Sprintf("the catalog server pod %s/%s runs %q in its %s container, want the pinned %q", catalogNamespace, catalogServerName, image, catalogContainerName, monitoringpins.CatalogServerImage))
	}
	configMap, cmErr := client.Clientset.CoreV1().ConfigMaps(catalogNamespace).Get(ctx, catalogServerName, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(cmErr):
		problems = append(problems, configMapGoneFinding())
	case cmErr != nil:
		problems = append(problems, fmt.Sprintf("reading the catalog ConfigMap %s/%s: %v", catalogNamespace, catalogServerName, cmErr))
	default:
		problems = append(problems, configMapFindings(configMap, assembled)...)
	}
	service, svcErr := client.Clientset.CoreV1().Services(catalogNamespace).Get(ctx, catalogServerName, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(svcErr):
		problems = append(problems, fmt.Sprintf("the catalog Service %s/%s is gone — the CatalogSource's address resolves to it, so without it the install's resolution has nothing to connect to", catalogNamespace, catalogServerName))
	case svcErr != nil:
		problems = append(problems, fmt.Sprintf("reading the catalog Service %s/%s: %v", catalogNamespace, catalogServerName, svcErr))
	default:
		if !serviceRoutesPort(service, catalogPort) {
			problems = append(problems, fmt.Sprintf("the catalog Service %s/%s is type %q with ports %+v, want the render's ClusterIP Service routing TCP port %d to the numeric targetPort %d — the wiring that routes the address's connections to the port the server listens on", catalogNamespace, catalogServerName, service.Spec.Type, service.Spec.Ports, catalogPort, catalogPort))
		}
		if !serviceSelectsPod(service, pod) {
			problems = append(problems, fmt.Sprintf("the catalog Service %s/%s selects %v, which does not match the catalog server pod's labels", catalogNamespace, catalogServerName, service.Spec.Selector))
		}
	}
	source, srcErr := client.Dynamic.Resource(catalogSourceGVR).Namespace(catalogNamespace).Get(ctx, catalogSourceName, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(srcErr):
		problems = append(problems, fmt.Sprintf("the CatalogSource %s/%s is gone — Verify requires the install's resolution input: OLM resolves the Subscription against the address it carries, and an already-running operator certifies nothing about the catalog behind it", catalogNamespace, catalogSourceName))
	case srcErr != nil:
		problems = append(problems, fmt.Sprintf("reading the %s CatalogSource: %v", catalogSourceName, srcErr))
	default:
		if finding := retainedCatalogSourceImageFinding(source); finding != "" {
			problems = append(problems, finding)
		}
		address, _, addrErr := unstructured.NestedString(source.Object, "spec", "address")
		if addrErr != nil {
			problems = append(problems, fmt.Sprintf("reading the %s CatalogSource's spec.address: %v", catalogSourceName, addrErr))
		} else if address != catalogAddress() {
			problems = append(problems, fmt.Sprintf("the CatalogSource %s/%s addresses %q, want the layer's %q — the address is where OLM connects to resolve the Subscription, and one pointing elsewhere resolves a catalog this layer never staged", catalogNamespace, catalogSourceName, address, catalogAddress()))
		}
	}
	return problems
}

// serviceRoutesPort reports whether the Service's routing fields
// carry the shape the layer renders: the ClusterIP type, the
// expected port over TCP, and the numeric targetPort the render
// pins to the same number — the pod listens there. The type and
// protocol sit in the same predicate because ExternalName keeps
// the port and selector in its spec while the name it answers
// diverts the address's DNS elsewhere, and a port that is not TCP
// carries no gRPC: routing fields that match certify nothing about
// where the connections go. A targetPort naming a string resolves
// against a container port of that name, and the render pins the
// numeric form — a name the pod does not carry routes nowhere.
// This is the expected wiring behind the address, not an
// end-to-end probe: it proves the Service routes to the port the
// server listens on, the same claim serviceSelectsPod makes about
// the pod.
func serviceRoutesPort(service *corev1.Service, port int32) bool {
	if service.Spec.Type != corev1.ServiceTypeClusterIP {
		return false
	}
	for i := range service.Spec.Ports {
		p := service.Spec.Ports[i]
		if p.Port == port && p.Protocol == corev1.ProtocolTCP &&
			p.TargetPort.Type == intstr.Int && p.TargetPort.IntVal == port {
			return true
		}
	}
	return false
}

// serviceSelectsPod reports whether the Service's selector matches
// the pod's labels — the wiring that routes the Service's connections
// to that pod. An empty selector selects nothing, and a selector key
// the pod's labels do not carry is not a match even at the empty
// value: an equality-based selector requires the key to exist, so
// that selector selects nothing either.
func serviceSelectsPod(service *corev1.Service, pod *corev1.Pod) bool {
	if len(service.Spec.Selector) == 0 {
		return false
	}
	for key, value := range service.Spec.Selector {
		podValue, ok := pod.Labels[key]
		if !ok || podValue != value {
			return false
		}
	}
	return true
}

// catalogContainerImage returns the image of the catalog server
// pod's catalog container — the one the render names — and whether
// such a container exists. Matching by name, not position: a sidecar
// in front of the server is not the server.
func catalogContainerImage(pod *corev1.Pod) (string, bool) {
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == catalogContainerName {
			return pod.Spec.Containers[i].Image, true
		}
	}
	return "", false
}

// sameRules compares two rule sets order-insensitively, field by
// field.
func sameRules(a, b []rbacv1.PolicyRule) bool {
	if len(a) != len(b) {
		return false
	}
	used := make([]bool, len(b))
outer:
	for _, rule := range a {
		for i, other := range b {
			if used[i] {
				continue
			}
			if slices.Equal(rule.APIGroups, other.APIGroups) &&
				slices.Equal(rule.Resources, other.Resources) &&
				slices.Equal(rule.Verbs, other.Verbs) &&
				slices.Equal(rule.ResourceNames, other.ResourceNames) {
				used[i] = true
				continue outer
			}
		}
		return false
	}
	return true
}

// ruleSummary renders one rule set for a failure line.
func ruleSummary(rules []rbacv1.PolicyRule) string {
	parts := make([]string, 0, len(rules))
	for _, r := range rules {
		names := ""
		if len(r.ResourceNames) > 0 {
			names = fmt.Sprintf(" resourceNames=%v", r.ResourceNames)
		}
		parts = append(parts, fmt.Sprintf("%s/%s:%v%s", strings.Join(r.APIGroups, ","), strings.Join(r.Resources, ","), r.Verbs, names))
	}
	return "[" + strings.Join(parts, "; ") + "]"
}
