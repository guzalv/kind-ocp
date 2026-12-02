package monitoring

import (
	"context"
	"fmt"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/guzalv/kind-ocp/internal/kube"
	"github.com/guzalv/kind-ocp/internal/layers/monitoring/catalog"
	"github.com/guzalv/kind-ocp/internal/layers/monitoring/monitoringpins"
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

// catalogDeliveryProblems is Verify's catalog check: the delivery a
// PASS certifies is a live server bound to the bytes this binary
// assembles. The pre-apply gate reads absence permissively — it is
// about to stage what is missing, so it accepts a missing pod beside
// a matching ConfigMap — but Verify stages nothing, so the
// requirements are absolute: the pod itself (a surviving ConfigMap
// certifies nothing about what serves the catalog bytes), its content
// identity and its container (the render's named one, running the
// pinned opm image — the apply path gets both from the pod spec's
// immutability, a foreign pod failing the apply, while a read-only
// check must read them), and the ConfigMap present, immutable, and
// carrying exactly the assembled bytes. The identity, ConfigMap, and
// gone-ConfigMap findings are the shared leaves the pre-apply gate
// refuses; read failures are problems naming the read, the way
// Verify's other blocks report them.
func catalogDeliveryProblems(ctx context.Context, client *kube.Client, assembled *catalog.Assembled) []string {
	var problems []string
	pod, podErr := client.Clientset.CoreV1().Pods(catalogNamespace).Get(ctx, catalogServerName, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(podErr):
		return []string{fmt.Sprintf("the catalog server pod %s/%s is gone — Verify requires the live server this layer stages: a surviving ConfigMap certifies nothing about what serves the catalog bytes", catalogNamespace, catalogServerName)}
	case podErr != nil:
		return []string{fmt.Sprintf("reading the catalog server pod %s/%s: %v", catalogNamespace, catalogServerName, podErr)}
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
	return problems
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
