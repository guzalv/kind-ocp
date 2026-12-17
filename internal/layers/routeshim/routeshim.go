// Package routeshim implements the route-shim layer: an in-cluster Go
// controller that gives route.openshift.io/v1 Routes a real exposure
// path on a plain kind cluster — one NodePort Service per Route, owned
// by the Route through an ownerReference so the apiserver's garbage
// collector removes it with the Route, and status.ingress populated
// the way the real router shapes it (host, routerName "default",
// wildcardPolicy, the Admitted condition) through the status
// subresource. The image is built at create time from embedded source
// (digest-pinned builder, content-hashed tag, imagePullPolicy Never),
// the scc-admission precedent.
//
// It is a shim, not openshift/router, and the layer records that
// honestly: no host-network router pods, no multiplexing by host —
// every Route gets its own NodePort, and a client reaches the backend
// at nodeIP:nodePort with any Host header, not through the DNS name in
// status.ingress. NodePort reachability is not OpenShift router
// admission and enforces no host or TLS rules: the controller refuses
// what it cannot carry (edge termination, selectorless backends, a
// hostless Route with no domain source) instead of silently
// forwarding a broken contract. The domain for hostless Routes comes
// from the IngressController default the platform-objects layer
// applies — this layer's one dependency on it, read live at reconcile
// time, so a custom profile running route-shim without
// platform-objects gets a defined refusal (Admitted=False naming the
// missing source), never an invented domain. The controller never
// reads or logs Route TLS key material (it decodes only
// tls.termination), never touches Secrets, and never modifies a
// Service it does not own.
//
// Apply and Verify end in a live self-test probe: a throwaway Route
// over a serving pod, a client pod fetching the response through the
// NodePort, and everything cleaned up — including waiting for the
// garbage collector to remove the owned Service with the deleted
// Route, the ownership design's live proof. Verify also reads the
// stored RBAC back and fails on drift from the rendered shape:
// server-side apply preserves another field manager's fields, and a
// broadened Role is a security-relevant drift a passing probe says
// nothing about.
//
// Settings (`layers.route-shim`, all optional): watchedNamespaces
// (default [default], the consumer-neutral Kubernetes namespace,
// created if absent — the scope of both the controller's poll and
// its RBAC). The controller image's builder is
// not a setting: it is the layer's own digest pin (DefaultBuilderImage
// in render.go), bumped with go.mod's Go version, and the image tag
// derives from the rendered build context, so a bump rolls the image.
package routeshim

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"

	"github.com/stackrox/kind-ocp/internal/kube"
	"github.com/stackrox/kind-ocp/internal/layers/openshiftapicrds"
	"github.com/stackrox/kind-ocp/internal/shell"
	"github.com/stackrox/kind-ocp/internal/version"
	"github.com/stackrox/kind-ocp/layers"
)

// Name is the layer's stable identifier.
const Name = "route-shim"

// Wait budgets: fixed constants, not settings.
const (
	// rolloutTimeout bounds the Deployment rollout wait; the first
	// rollout includes the readiness gate (one full poll pass).
	rolloutTimeout = 10 * time.Minute

	// probeTimeout bounds one probe's waits: the controller noticing
	// the Route (a poll interval or two), the pods running, and the
	// client fetch.
	probeTimeout = 2 * time.Minute

	// probeCleanupTimeout bounds each probe object's cleanup under a
	// fresh deadline: the probe may be cancelled or exhausted, and its
	// objects must still be removed — bounded, never unbounded.
	probeCleanupTimeout = 30 * time.Second

	// gcTimeout bounds the wait for the garbage collector to remove
	// the owned Service after the probe Route's deletion.
	gcTimeout = 2 * time.Minute
)

// routeGVR is the Routes resource path, fixed by the CRD the
// openshift-api-crds layer installs; this layer registers after it.
var routeGVR = schema.GroupVersionResource{
	Group:    "route.openshift.io",
	Version:  "v1",
	Resource: "routes",
}

// Layer installs the Route shim controller. It is stateless; construct
// once.
type Layer struct{}

// Name returns "route-shim".
func (Layer) Name() string { return Name }

// ValidateSettings checks the layer's section at plan time through the
// same decode Apply runs.
func (Layer) ValidateSettings(env layers.Env) error {
	_, err := decodeSettings(env)
	return err
}

// Prerequisites names the layer Apply assumes: the Route CRD the
// controller watches is openshift-api-crds'.
func (Layer) Prerequisites() []string {
	return []string{openshiftapicrds.Name}
}

// BuildsImages marks the layer as image-building: create probes the
// buildx plugin only for layers that build.
func (Layer) BuildsImages() {}

// PinnedImages returns the controller build's pinned builder for
// create's digest preflight — pulled by the host's `docker build`,
// whose credential store may authenticate where the probe's anonymous
// read cannot. The builder is the layer's own digest pin, not a
// setting, so the probe always reads the compiled constant.
func (Layer) PinnedImages(context.Context, layers.Env) ([]layers.PinnedImage, error) {
	return []layers.PinnedImage{{Ref: DefaultBuilderImage, HostPulled: true}}, nil
}

// Apply builds the controller image from the embedded source
// (digest-pinned builder), loads it into the cluster, then converges
// the cluster side: namespaces, the ServiceAccount, the scoped RBAC,
// and the Deployment, the rollout wait, and the live self-test probe.
// Re-running converges: identical applies are no-ops.
func (l Layer) Apply(ctx context.Context, env layers.Env) error {
	s, err := decodeSettings(env)
	if err != nil {
		return err
	}
	if env.BuildImage == nil {
		return errors.New("no image-building service: this embedding cannot build images (kindocp binds one for create; Verify environments never do)")
	}
	if env.LoadImage == nil {
		return errors.New("no image-loading service: this embedding cannot load images into the cluster (kindocp binds one for create; Verify environments never do)")
	}
	// One kubeconfig load builds the one client everything, probe's
	// creates included, runs through: a kubeconfig rewritten mid-run
	// cannot split the probe's writes from its reads and cleanup.
	client, err := kube.NewClient(env.KubeconfigPath)
	if err != nil {
		return fmt.Errorf("building Kubernetes clients: %w", err)
	}
	ref := imageRef()
	// The build goes through the env's image-building service: which
	// container runtime turns the context into an image is the
	// provider's business, never the layer's.
	dir, err := materializeContext()
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	started := time.Now()
	env.Log.Info("building the route-shim controller image", "ref", ref, "builder", DefaultBuilderImage)
	if err := env.BuildImage(ctx, ref, dir); err != nil {
		return fmt.Errorf("building the route-shim controller image: %w", err)
	}
	env.Log.Info("built the route-shim controller image", "ref", ref, "elapsed", time.Since(started).Round(time.Millisecond))
	if err := env.LoadImage(ctx, ref); err != nil {
		return fmt.Errorf("loading the route-shim controller image into cluster %s: %w", env.ClusterName, err)
	}
	return l.converge(ctx, env, client, s, ref, probeTimeout)
}

// converge is the cluster side of Apply, separate so the unit tests
// can drive it against a fake apiserver without Docker (the image
// build and load are the only parts of Apply that touch the host).
// probeBudget is a parameter so the regression tests can drive it
// short.
func (l Layer) converge(ctx context.Context, env layers.Env, client *kube.Client, s settings, ref string, probeBudget time.Duration) error {
	objs := clusterObjects(s, ref)
	if err := client.Apply(ctx, kube.LayerFieldManager(Name), objs); err != nil {
		return fmt.Errorf("applying the route-shim objects: %w", err)
	}
	if err := kube.WaitForDeploymentRolledOut(ctx, client.Clientset, controllerNamespace, controllerName, rolloutTimeout); err != nil {
		return err
	}
	// The stored RBAC must match the rendered shape before anything
	// probes it: server-side apply preserves the fields another field
	// manager owns, so a foreign rule survives the apply while the
	// probe still passes.
	if drift := rbacDriftProblems(ctx, client.Clientset, s); len(drift) > 0 {
		return fmt.Errorf(
			"the route-shim controller's stored RBAC on cluster %s is not the shape the layer applies: %s — "+
				"server-side apply preserves the fields another field manager owns, and the layer never removes fields it does not own; "+
				"to recover, remove the foreign fields or delete the drifted Roles and RoleBindings (named %s or %s, in the namespaces the drift lines name) through this cluster's kubeconfig — kubectl --kubeconfig %s delete role,rolebinding <the drifted object's name> -n <its namespace> — "+
				"never through the ambient KUBECONFIG, which can point at another cluster under the same prefix and would delete the wrong objects — "+
				"then re-run create, which re-creates them in the layer's shape",
			env.ClusterName, strings.Join(drift, "; "), controllerName, domainRoleName, shell.Quote(env.KubeconfigPath))
	}
	for _, ns := range s.WatchedNamespaces {
		if err := runSelfTestProbe(ctx, client, ref, ns, probeBudget); err != nil {
			return err
		}
	}
	return nil
}

// rbacDriftProblems reports every way the stored RBAC drifts from the
// shape the layer renders, as failure detail lines. The verbs, the
// resource names, and the binding's subject are the controller's reach
// — the security boundary — so an extra verb or rule is drift even
// though the probe still passes. Rule order carries no meaning in the
// API and is compared order-insensitively; rule content, subjects, and
// roleRef are compared exactly.
func rbacDriftProblems(ctx context.Context, cs kubernetes.Interface, s settings) []string {
	var problems []string
	// check reads one namespace's Role and RoleBinding back under the
	// name the layer renders them at — the watched-namespace pair and
	// the domain-read pair carry different names, so both coexist even
	// when a watched namespace is the domain-read one.
	check := func(namespace, name string, wantRole *rbacv1.Role, wantBinding *rbacv1.RoleBinding) {
		role, err := cs.RbacV1().Roles(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			problems = append(problems, fmt.Sprintf("reading the %s/%s Role: %v (was the %s layer applied?)", namespace, name, err, Name))
			return
		}
		if !sameRules(role.Rules, wantRole.Rules) {
			problems = append(problems, fmt.Sprintf("the %s/%s Role grants %s, want exactly %s: the Role is the controller's reach, and a broader one reads or writes beyond the layer's scope", namespace, name, ruleSummary(role.Rules), ruleSummary(wantRole.Rules)))
		}
		binding, err := cs.RbacV1().RoleBindings(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			problems = append(problems, fmt.Sprintf("reading the %s/%s RoleBinding: %v (was the %s layer applied?)", namespace, name, err, Name))
			return
		}
		if len(binding.Subjects) != 1 ||
			binding.Subjects[0].Kind != wantBinding.Subjects[0].Kind ||
			binding.Subjects[0].Name != wantBinding.Subjects[0].Name ||
			binding.Subjects[0].Namespace != wantBinding.Subjects[0].Namespace {
			problems = append(problems, fmt.Sprintf("the %s/%s RoleBinding binds subjects %+v, want exactly the controller's ServiceAccount %s/%s: a re-bound Role hands the controller's RBAC to another identity", namespace, name, binding.Subjects, controllerNamespace, controllerName))
		}
		if binding.RoleRef.Kind != wantBinding.RoleRef.Kind || binding.RoleRef.Name != wantBinding.RoleRef.Name {
			problems = append(problems, fmt.Sprintf("the %s/%s RoleBinding references %s %q, want the layer's Role %q", namespace, name, binding.RoleRef.Kind, binding.RoleRef.Name, wantBinding.RoleRef.Name))
		}
	}
	for _, ns := range s.WatchedNamespaces {
		check(ns, controllerName, routesRole(ns), controllerRoleBinding(ns))
	}
	check(domainReadNamespace, domainRoleName, domainRole(), domainRoleBinding())
	return problems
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

// findContainer returns the Deployment's controller container — the
// one the layer renders under controllerContainerName — or nil when
// the Deployment carries none (an empty container list included).
// Matching by name, not position: a sidecar in front of the controller
// is not the controller.
func findContainer(containers []corev1.Container) *corev1.Container {
	for i := range containers {
		if containers[i].Name == controllerContainerName {
			return &containers[i]
		}
	}
	return nil
}

// Verify checks the layer's postconditions: the Deployment Available
// with exactly the locally built image (the reference this binary's
// embedded source and builder pin derive — the probe launches pods on
// it with pull policy Never, so a drifted reference is refused, not
// probed) and pull policy Never, both read from the container named
// controller — never from whichever container happens to be first —
// the stored RBAC exactly the layer's
// shape, and — the live proof — the self-test probe's Route served
// through its NodePort in each watched namespace. The probe is
// Verify's one transient mutation; with a cluster instance binding,
// the check refuses to run it against any other instance.
func (l Layer) Verify(ctx context.Context, env layers.Env) error {
	return l.verify(ctx, env, probeTimeout)
}

// verify is Verify with an explicit budget, so the bounded-read
// regression test can drive it short.
func (l Layer) verify(ctx context.Context, env layers.Env, budget time.Duration) error {
	s, err := decodeSettings(env)
	if err != nil {
		return err
	}
	// Same one-load rule as Apply.
	client, err := kube.NewClient(env.KubeconfigPath)
	if err != nil {
		return fmt.Errorf("building Kubernetes clients: %w", err)
	}
	readCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	// The mutating part of this check is bound to the cluster instance
	// the embedding validated, exactly as in scc-admission: a kubeconfig
	// replaced after that check would turn the probe into a mutation of
	// an unverified cluster.
	if env.ClusterInstanceID != "" {
		live, err := kube.ClusterInstanceID(readCtx, client.Clientset)
		if err != nil {
			return fmt.Errorf("binding the check to the cluster instance: %w", err)
		}
		if live != env.ClusterInstanceID {
			return fmt.Errorf("the kubeconfig points at cluster instance %s, but this check was bound to %s: the cluster was replaced while it was being verified — delete and re-create, then verify again", live, env.ClusterInstanceID)
		}
	}

	var problems []string
	// One local expected reference serves both the comparison and the
	// probe: the reference this binary's embedded source and builder
	// pin derive, never any image merely sharing the local prefix.
	want := imageRef()
	image := ""
	deployment, err := client.Clientset.AppsV1().Deployments(controllerNamespace).Get(readCtx, controllerName, metav1.GetOptions{})
	if err != nil {
		problems = append(problems, fmt.Sprintf("reading the %s/%s Deployment: %v (was the %s layer applied?)", controllerNamespace, controllerName, err, Name))
	} else if available, why := kube.DeploymentAvailable(deployment); !available {
		problems = append(problems, fmt.Sprintf("the %s/%s Deployment is not Available: %s", controllerNamespace, controllerName, why))
	} else if c := findContainer(deployment.Spec.Template.Spec.Containers); c == nil {
		problems = append(problems, fmt.Sprintf("the %s/%s Deployment declares no container named %q", controllerNamespace, controllerName, controllerContainerName))
	} else {
		image = c.Image
		// The probe launches pods on this reference with pull policy
		// Never, so whatever the node carries under it runs: a drifted
		// reference is refused, not probed.
		if image != want {
			problems = append(problems, fmt.Sprintf("the controller image is %q, want exactly the locally built %q — the reference this binary's embedded controller source and builder pin derive: the probe runs whatever image the node carries under the reference it is given, and a drifted reference is not one this build put there%s",
				image, want, version.DriftHint(env.CreatorVersion, version.Version())))
		}
		if c.ImagePullPolicy != corev1.PullNever {
			problems = append(problems, fmt.Sprintf("the controller imagePullPolicy is %q, want Never (the image exists only on the node)", c.ImagePullPolicy))
		}
	}
	if drift := rbacDriftProblems(readCtx, client.Clientset, s); len(drift) > 0 {
		problems = append(problems, drift...)
	}
	switch {
	case image == "":
		if len(problems) > 0 {
			problems = append(problems, "the self-test probe did not run: no controller image to probe with")
		}
	case len(problems) > 0:
		problems = append(problems, "the self-test probe did not run: the Deployment or the RBAC was not verified to match the layer's configuration, and a probe that passes says nothing about what a drifted setup serves")
	default:
		// The probe's image is the trusted local reference `want`, not
		// the Deployment's field: the check above already requires the
		// two to be equal, and binding the launch to the local
		// derivation keeps a future loosening of that check from
		// turning the probe into a launcher for whatever a drifted
		// Deployment names.
		for _, ns := range s.WatchedNamespaces {
			if err := runSelfTestProbe(ctx, client, want, ns, budget); err != nil {
				problems = append(problems, err.Error())
			}
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("%d route-shim check(s) failed: %s (was the %s layer applied?)", len(problems), strings.Join(problems, "; "), Name)
	}
	return nil
}
