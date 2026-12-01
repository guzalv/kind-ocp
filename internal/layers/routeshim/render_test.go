package routeshim

import (
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/guzalv/kind-ocp/assets"
	"github.com/guzalv/kind-ocp/layers"
)

func envWithSettings(t *testing.T, settingsYAML string) layers.Env {
	t.Helper()
	var m map[string]yaml.Node
	if err := yaml.Unmarshal([]byte(settingsYAML), &m); err != nil {
		t.Fatal(err)
	}
	return layers.Env{Settings: m}
}

func TestDecodeSettings(t *testing.T) {
	t.Run("defaults with no settings section", func(t *testing.T) {
		s, err := decodeSettings(layers.Env{})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(s.WatchedNamespaces, []string{defaultWatchedNamespace}) {
			t.Errorf("watchedNamespaces = %v, want the default [%s]", s.WatchedNamespaces, defaultWatchedNamespace)
		}
		if s.BuilderImage != DefaultBuilderImage {
			t.Errorf("builderImage = %q, want the default pin", s.BuilderImage)
		}
	})

	t.Run("every setting is overridable and the rest keep their defaults", func(t *testing.T) {
		s, err := decodeSettings(envWithSettings(t,
			"route-shim:\n  watchedNamespaces: [stackrox, openshift-compliance]\n"))
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(s.WatchedNamespaces, []string{"stackrox", "openshift-compliance"}) {
			t.Errorf("watchedNamespaces = %v, want the override", s.WatchedNamespaces)
		}
		if s.BuilderImage != DefaultBuilderImage {
			t.Errorf("builderImage = %q, want the default pin kept", s.BuilderImage)
		}
	})

	t.Run("unknown key is an error", func(t *testing.T) {
		_, err := decodeSettings(envWithSettings(t, "route-shim:\n  bogus: true\n"))
		if err == nil || !strings.Contains(err.Error(), "bogus") {
			t.Fatalf("decodeSettings(unknown key) = %v, want an error naming the key", err)
		}
	})

	t.Run("empty watched list is an error", func(t *testing.T) {
		_, err := decodeSettings(envWithSettings(t, "route-shim:\n  watchedNamespaces: []\n"))
		if err == nil || !strings.Contains(err.Error(), "watchedNamespaces") {
			t.Fatalf("decodeSettings(empty watch list) = %v, want a rejection", err)
		}
	})

	t.Run("an invalid namespace name is an error", func(t *testing.T) {
		_, err := decodeSettings(envWithSettings(t, "route-shim:\n  watchedNamespaces: [Not_A_Name]\n"))
		if err == nil || !strings.Contains(err.Error(), "Not_A_Name") {
			t.Fatalf("decodeSettings(invalid namespace) = %v, want a rejection naming it", err)
		}
	})

	t.Run("an unpinned builder image is an error", func(t *testing.T) {
		_, err := decodeSettings(envWithSettings(t, "route-shim:\n  builderImage: golang:1.27\n"))
		if err == nil || !strings.Contains(err.Error(), "digest-pinned") {
			t.Fatalf("decodeSettings(unpinned builder) = %v, want the pin enforced", err)
		}
	})

	t.Run("a malformed builder image is an error", func(t *testing.T) {
		_, err := decodeSettings(envWithSettings(t,
			"route-shim:\n  builderImage: \"docker.io/library/golang:1.27.4-alpine@sha256:70bd\\nRUN malicious\"\n"))
		if err == nil || !strings.Contains(err.Error(), "digest-pinned") {
			t.Fatalf("decodeSettings(multiline builder) = %v, want the injection refused", err)
		}
	})
}

func TestNamespacesToCreate(t *testing.T) {
	s := settings{WatchedNamespaces: []string{"stackrox", "route-shim", "openshift-ingress-operator"}}
	got := namespacesToCreate(s)
	// Duplicates collapse (a watched namespace named like the layer's
	// own), and the order is stable.
	want := []string{"openshift-ingress-operator", "route-shim", "stackrox"}
	if !slices.Equal(got, want) {
		t.Errorf("namespacesToCreate = %v, want %v", got, want)
	}
}

// The RBAC is the controller's reach; the test pins it to exactly the
// verbs the reconcile issues, the resource the domain read needs, and
// nothing else. A rule here is a review finding, not a formality.
func TestRBACIsMinimal(t *testing.T) {
	role := routesRole("stackrox")
	if len(role.Rules) != 3 {
		t.Fatalf("the routes Role carries %d rules, want 3: %+v", len(role.Rules), role.Rules)
	}
	want := []rbacv1.PolicyRule{
		{APIGroups: []string{"route.openshift.io"}, Resources: []string{"routes"}, Verbs: []string{"get", "list"}},
		{APIGroups: []string{"route.openshift.io"}, Resources: []string{"routes/status"}, Verbs: []string{"update"}},
		{APIGroups: []string{""}, Resources: []string{"services"}, Verbs: []string{"get", "create", "update", "delete"}},
	}
	if !sameRules(role.Rules, want) {
		t.Errorf("routes Role rules = %+v, want %+v", role.Rules, want)
	}
	for _, rule := range role.Rules {
		if slices.Contains(rule.Verbs, "watch") {
			t.Errorf("the controller polls by list; a watch verb is unearned reach: %+v", rule)
		}
		if slices.Contains(rule.Resources, "secrets") || slices.Contains(rule.Resources, "pods") {
			t.Errorf("the controller touches neither Secrets nor pods: %+v", rule)
		}
	}

	domain := domainRole()
	if len(domain.Rules) != 1 ||
		!slices.Equal(domain.Rules[0].ResourceNames, []string{"default"}) ||
		!slices.Equal(domain.Rules[0].Verbs, []string{"get"}) ||
		!slices.Equal(domain.Rules[0].Resources, []string{"ingresscontrollers"}) {
		t.Errorf("the domain Role = %+v, want exactly get on ingresscontrollers/default", domain.Rules)
	}

	binding := controllerRoleBinding("stackrox")
	if len(binding.Subjects) != 1 || binding.Subjects[0].Namespace != controllerNamespace {
		t.Errorf("binding subjects = %+v, want exactly the controller's ServiceAccount", binding.Subjects)
	}
	if binding.RoleRef.Kind != "Role" || binding.RoleRef.Name != controllerName {
		t.Errorf("binding roleRef = %+v, want the layer's own Role", binding.RoleRef)
	}
}

func TestClusterObjects(t *testing.T) {
	s := settings{WatchedNamespaces: []string{"stackrox"}, BuilderImage: DefaultBuilderImage}
	objs := clusterObjects(s, imageRef(s))
	var namespaces, roles, bindings, deployments, serviceAccounts int
	for _, obj := range objs {
		switch obj.GetKind() {
		case "Namespace":
			namespaces++
		case "Role":
			roles++
		case "RoleBinding":
			bindings++
		case "Deployment":
			deployments++
		case "ServiceAccount":
			serviceAccounts++
		default:
			t.Errorf("unexpected object kind %q in the layer's apply", obj.GetKind())
		}
	}
	// route-shim, openshift-ingress-operator, stackrox + the SA + two
	// Roles + two RoleBindings + the Deployment.
	if namespaces != 3 || roles != 2 || bindings != 2 || deployments != 1 || serviceAccounts != 1 {
		t.Errorf("counts = namespaces %d, roles %d, bindings %d, deployments %d, serviceAccounts %d", namespaces, roles, bindings, deployments, serviceAccounts)
	}
	// The names applied are the safe, expected ones.
	for _, obj := range objs {
		if obj.GetNamespace() == "" && obj.GetKind() != "Namespace" {
			t.Errorf("object %s/%s is cluster-scoped but should not be", obj.GetKind(), obj.GetName())
		}
	}
}

func TestDeploymentRender(t *testing.T) {
	s := settings{WatchedNamespaces: []string{"stackrox", "other-ns"}, BuilderImage: DefaultBuilderImage}
	obj := deployment(s, "localhost/kind-ocp/route-shim:sha256-test")
	d := &appsv1.Deployment{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, d); err != nil {
		t.Fatal(err)
	}
	if d.Spec.Template.Spec.ServiceAccountName != controllerName {
		t.Errorf("serviceAccountName = %q, want the controller's own", d.Spec.Template.Spec.ServiceAccountName)
	}
	if d.Spec.Template.Spec.AutomountServiceAccountToken == nil || !*d.Spec.Template.Spec.AutomountServiceAccountToken {
		t.Error("the controller must mount its ServiceAccount token: talking to the apiserver is its job")
	}
	sc := d.Spec.Template.Spec.SecurityContext
	if sc == nil || sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot || sc.RunAsUser == nil || *sc.RunAsUser == 0 {
		t.Errorf("pod securityContext = %+v, want unprivileged non-root", sc)
	}
	container := d.Spec.Template.Spec.Containers[0]
	if container.ImagePullPolicy != corev1.PullNever {
		t.Errorf("imagePullPolicy = %q, want Never", container.ImagePullPolicy)
	}
	if len(container.Env) != 1 || container.Env[0].Name != envWatchedNamespaces || container.Env[0].Value != "stackrox,other-ns" {
		t.Errorf("env = %+v, want the watched-namespace wiring", container.Env)
	}
	if container.ReadinessProbe == nil || container.ReadinessProbe.HTTPGet == nil ||
		container.ReadinessProbe.HTTPGet.Path != "/healthz" || container.ReadinessProbe.HTTPGet.Port.IntValue() != int(healthPort) {
		t.Errorf("readinessProbe = %+v, want the controller's health endpoint", container.ReadinessProbe)
	}
	if container.SecurityContext == nil || container.SecurityContext.ReadOnlyRootFilesystem == nil || !*container.SecurityContext.ReadOnlyRootFilesystem {
		t.Error("the controller writes nothing; the root filesystem should be read-only")
	}
	if caps := container.SecurityContext.Capabilities; caps == nil || len(caps.Drop) != 1 || caps.Drop[0] != "ALL" {
		t.Errorf("capabilities = %+v, want all dropped", container.SecurityContext.Capabilities)
	}
}

// The image reference must change when the build inputs change and
// stay put when they do not — the content-hashed tag is what makes a
// source change roll the Deployment.
func TestImageRef(t *testing.T) {
	base := settings{WatchedNamespaces: []string{"stackrox"}, BuilderImage: DefaultBuilderImage}
	ref := imageRef(base)
	if !strings.HasPrefix(ref, "localhost/kind-ocp/route-shim:sha256-") {
		t.Fatalf("imageRef = %q, want the local content-hashed shape", ref)
	}
	if imageRef(base) != ref {
		t.Error("the same inputs must derive the same reference")
	}
	bumped := settings{WatchedNamespaces: []string{"stackrox"}, BuilderImage: "docker.io/library/golang:1.27.5-alpine@sha256:0000000000000000000000000000000000000000000000000000000000000000"}
	if imageRef(bumped) == ref {
		t.Error("a builder bump must change the reference")
	}
	// A watched-namespace change does NOT change the reference: the
	// scope is the Deployment's env, not image content — the pod
	// template change rolls the Deployment on its own.
}

// The build context must carry every source file the Dockerfile COPYs
// and nothing else, and the same is true of the hashed file list.
func TestBuildContext(t *testing.T) {
	s := settings{WatchedNamespaces: []string{"stackrox"}, BuilderImage: DefaultBuilderImage}
	ctx := buildContext(s)
	if len(ctx) != len(buildContextFiles) {
		t.Fatalf("build context carries %d files, the hash walks %d", len(ctx), len(buildContextFiles))
	}
	for _, name := range buildContextFiles {
		if _, ok := ctx[name]; !ok {
			t.Errorf("the hashed file list names %q, which the context does not carry", name)
		}
	}
	dockerfile := string(ctx["Dockerfile"])
	if !strings.Contains(dockerfile, "COPY "+strings.Join(buildContextFiles[1:], " ")+" ./") {
		t.Errorf("the Dockerfile does not COPY exactly the source files: %s", dockerfile)
	}
	if !strings.Contains(dockerfile, "FROM "+DefaultBuilderImage) {
		t.Errorf("the Dockerfile does not build FROM the pinned builder: %s", dockerfile)
	}
	if !strings.Contains(dockerfile, "GOPROXY=off") || !strings.Contains(dockerfile, "CGO_ENABLED=0") {
		t.Errorf("the Dockerfile lacks the hermeticity flags: %s", dockerfile)
	}
}

// The probe's expected body and the controller's env wiring are
// defined on both sides of the embed; these pins keep the two sides
// from drifting apart silently.
func TestEmbeddedSourcePins(t *testing.T) {
	if !strings.Contains(assets.RouteShimControllerMain, "probeBody = \""+strings.TrimRight(probeResponseBody, "\n")+"\\n\"") {
		t.Errorf("the controller's serve mode does not answer with %q; the probe would fail", probeResponseBody)
	}
	if !strings.Contains(assets.RouteShimControllerMain, "envWatchedNamespaces = \""+envWatchedNamespaces+"\"") {
		t.Errorf("the controller does not read the env %q the Deployment sets", envWatchedNamespaces)
	}
	// The controller must never decode Route TLS key material: the
	// route struct it parses carries only the termination mode.
	if strings.Contains(assets.RouteShimControllerReconcile, "Certificate string") {
		t.Error("the controller's route type decodes TLS certificate fields; it must not (what it never decodes it can never log)")
	}
}
