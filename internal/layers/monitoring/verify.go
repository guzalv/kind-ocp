package monitoring

import (
	"context"
	"fmt"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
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
