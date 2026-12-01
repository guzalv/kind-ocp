package routeshim

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/guzalv/kind-ocp/assets"
	"github.com/guzalv/kind-ocp/layers"
)

// The names of everything the layer installs. The domain-read Role
// lives in openshift-ingress-operator because that is where the
// platform-objects layer applies the IngressController the domain is
// read from; the namespace is created if absent so the binding has a
// home even in a custom profile that runs this layer without
// platform-objects (the hostless-Route refusal that follows is the
// defined behavior, not a broken one).
const (
	controllerNamespace = "route-shim"
	controllerName      = "route-shim-controller"
	domainReadNamespace = "openshift-ingress-operator"

	// envWatchedNamespaces is the Deployment wiring the controller
	// reads its scope from; the assets package pins the same name.
	envWatchedNamespaces = "ROUTE_SHIM_WATCHED_NAMESPACES"

	// healthPort is the controller's readiness endpoint.
	healthPort = int32(8081)
	// servePort is the self-test workload's port (serve mode).
	servePort = int32(8080)
)

// defaultWatchedNamespace is the grounded consumer's namespace: the
// StackRox example releases its charts there, and the deploying
// consumer's OpenShift mode lands its Routes with them. A consumer
// releasing elsewhere overrides watchedNamespaces.
const defaultWatchedNamespace = "stackrox"

// DefaultBuilderImage is the pinned builder stage of the controller
// image's docker build — the image's only pinned external input. The
// digest is the multi-arch index of the golang toolchain this module
// builds with, so the controller compiles with the toolchain that
// tests it. It is this layer's own pin, independent of scc-admission's
// (same value today, bumpable alone). Bump it together with go.mod's
// Go version; the image tag derives from the rendered Dockerfile, so a
// bump rolls the image.
const DefaultBuilderImage = "docker.io/library/golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280"

// probeResponseBody is what the controller's serve mode answers with;
// the probe asserts this exact body came back through the NodePort.
// render_test pins it against the embedded source so the two cannot
// drift silently.
const probeResponseBody = "route-shim self-test ok\n"

// settings is the layer's resolved configuration; unset keys keep the
// defaults.
type settings struct {
	WatchedNamespaces []string `yaml:"watchedNamespaces"`
	BuilderImage      string   `yaml:"builderImage"`
}

func defaultSettings() settings {
	return settings{
		WatchedNamespaces: []string{defaultWatchedNamespace},
		BuilderImage:      DefaultBuilderImage,
	}
}

func decodeSettings(env layers.Env) (settings, error) {
	s := defaultSettings()
	if err := env.DecodeSettings(Name, &s); err != nil {
		return settings{}, err
	}
	if len(s.WatchedNamespaces) == 0 {
		return settings{}, errors.New("watchedNamespaces must list at least one namespace")
	}
	for _, ns := range s.WatchedNamespaces {
		if errs := validation.IsDNS1123Label(ns); len(errs) > 0 {
			return settings{}, fmt.Errorf("watchedNamespaces: %q is not a valid namespace name: %s", ns, strings.Join(errs, "; "))
		}
	}
	if err := validateBuilderImage(s.BuilderImage); err != nil {
		return settings{}, err
	}
	return s, nil
}

// namespacesToCreate is every namespace the layer's objects live in:
// its own, every watched one, and the domain-read one. Duplicates (a
// watched namespace named like the controller's own) collapse; the
// order is stable so the apply is deterministic.
func namespacesToCreate(s settings) []string {
	names := []string{controllerNamespace, domainReadNamespace}
	names = append(names, s.WatchedNamespaces...)
	slices.Sort(names)
	return slices.Compact(names)
}

// routesRole renders the controller's Role in one watched namespace:
// exactly the verbs the reconcile issues, nothing wider. The
// controller lists Routes (its poll), updates their status
// subresource, and manages only the NodePort Services it owns.
func routesRole(namespace string) *rbacv1.Role {
	return &rbacv1.Role{
		TypeMeta:   metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "Role"},
		ObjectMeta: metav1.ObjectMeta{Name: controllerName, Namespace: namespace},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{"route.openshift.io"}, Resources: []string{"routes"}, Verbs: []string{"get", "list"}},
			{APIGroups: []string{"route.openshift.io"}, Resources: []string{"routes/status"}, Verbs: []string{"update"}},
			{APIGroups: []string{""}, Resources: []string{"services"}, Verbs: []string{"get", "create", "update", "delete"}},
		},
	}
}

// domainRole renders the domain-read Role: one verb on one object.
// resourceNames scopes it to the IngressController default alone.
func domainRole() *rbacv1.Role {
	return &rbacv1.Role{
		TypeMeta:   metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "Role"},
		ObjectMeta: metav1.ObjectMeta{Name: controllerName, Namespace: domainReadNamespace},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{"operator.openshift.io"}, Resources: []string{"ingresscontrollers"}, ResourceNames: []string{"default"}, Verbs: []string{"get"}},
		},
	}
}

// controllerRoleBinding renders the binding of one namespace's Role to
// the controller's ServiceAccount.
func controllerRoleBinding(namespace string) *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		TypeMeta:   metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "RoleBinding"},
		ObjectMeta: metav1.ObjectMeta{Name: controllerName, Namespace: namespace},
		Subjects: []rbacv1.Subject{{
			Kind:      rbacv1.ServiceAccountKind,
			Name:      controllerName,
			Namespace: controllerNamespace,
		}},
		RoleRef: rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "Role",
			Name:     controllerName,
		},
	}
}

// roleForRoutes, roleForDomain, and roleBinding are the unstructured
// faces the apply path takes; the typed builders above are what the
// drift check compares against, so the two cannot drift apart
// silently.
func roleForRoutes(namespace string) *unstructured.Unstructured {
	return mustUnstructured(routesRole(namespace))
}

func roleForDomain() *unstructured.Unstructured {
	return mustUnstructured(domainRole())
}

func roleBinding(namespace string) *unstructured.Unstructured {
	return mustUnstructured(controllerRoleBinding(namespace))
}

// deployment renders the controller Deployment. imagePullPolicy Never
// fails loudly (ErrImageNeverPull) if the load did not happen, instead
// of pulling whatever a registry serves under the name. Unlike the
// scc-admission webhook, the pod mounts its ServiceAccount token: the
// controller's whole job is talking to the apiserver. It still runs
// unprivileged, read-only, with every capability dropped.
func deployment(s settings, imageRef string) *unstructured.Unstructured {
	labels := map[string]string{"app": controllerName}
	runAsNonRoot := true
	runAsUser := int64(65534) // nobody: the controller needs no privileges
	allowEscalation := false
	readOnlyRoot := true
	automount := true
	return mustUnstructured(&appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Name: controllerName, Namespace: controllerNamespace, Labels: labels},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					ServiceAccountName: controllerName,
					// Explicitly mounted: the token is the controller's
					// only credential, and the default would do too —
					// but the scc-admission precedent of turning it off
					// makes the difference worth naming here.
					AutomountServiceAccountToken: &automount,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: &runAsNonRoot,
						RunAsUser:    &runAsUser,
					},
					Containers: []corev1.Container{{
						Name:            "controller",
						Image:           imageRef,
						ImagePullPolicy: corev1.PullNever,
						Env: []corev1.EnvVar{{
							Name:  envWatchedNamespaces,
							Value: strings.Join(s.WatchedNamespaces, ","),
						}},
						ReadinessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{
								HTTPGet: &corev1.HTTPGetAction{
									Path: "/healthz",
									Port: intstr.FromInt32(healthPort),
								},
							},
						},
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

// clusterObjects renders everything the layer applies before the
// rollout: namespaces, the ServiceAccount, the per-namespace RBAC, and
// the Deployment.
func clusterObjects(s settings, imageRef string) []*unstructured.Unstructured {
	var objs []*unstructured.Unstructured
	for _, ns := range namespacesToCreate(s) {
		objs = append(objs, namespaceObject(ns))
	}
	objs = append(objs, serviceAccount())
	objs = append(objs, roleForDomain(), roleBinding(domainReadNamespace))
	for _, ns := range s.WatchedNamespaces {
		objs = append(objs, roleForRoutes(ns), roleBinding(ns))
	}
	objs = append(objs, deployment(s, imageRef))
	return objs
}

func namespaceObject(name string) *unstructured.Unstructured {
	return mustUnstructured(&corev1.Namespace{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{Name: name},
	})
}

func serviceAccount() *unstructured.Unstructured {
	return mustUnstructured(&corev1.ServiceAccount{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceAccount"},
		ObjectMeta: metav1.ObjectMeta{Name: controllerName, Namespace: controllerNamespace},
	})
}

// controllerGoMod is the module file of the standalone build context:
// a dependency-free module, which is what lets the builder stage
// compile it with GOPROXY=off — no network beyond the pinned builder.
const controllerGoMod = `module route-shim-controller

go 1.27
`

// dockerfile renders the image build: the digest-pinned golang builder
// compiles the embedded source into a static binary, and the scratch
// stage ships exactly that binary. The hermeticity flags are ENV, not
// build args, so no caller can weaken them (no cgo, no module
// downloads, no toolchain download).
func dockerfile(builderImage string) string {
	return fmt.Sprintf(`# Generated by kind-ocp's route-shim layer; the builder is the pinned
# external input (DefaultBuilderImage), the source is this repo's embedded
# assets/route-shim.
FROM %s AS build
ENV CGO_ENABLED=0 GOPROXY=off GOTOOLCHAIN=local
WORKDIR /src
COPY go.mod main.go kubehttp.go reconcile.go loop.go ./
RUN go build -trimpath -o /out/route-shim-controller .
FROM scratch
COPY --from=build /out/route-shim-controller /route-shim-controller
ENTRYPOINT ["/route-shim-controller"]
`, builderImage)
}

// buildContext returns the docker build context. The same bytes feed
// imageRef's hash, so the image reference changes exactly when what
// goes into the image changes.
func buildContext(s settings) map[string][]byte {
	return map[string][]byte{
		"Dockerfile":   []byte(dockerfile(s.BuilderImage)),
		"go.mod":       []byte(controllerGoMod),
		"main.go":      []byte(assets.RouteShimControllerMain),
		"kubehttp.go":  []byte(assets.RouteShimControllerKubehttp),
		"reconcile.go": []byte(assets.RouteShimControllerReconcile),
		"loop.go":      []byte(assets.RouteShimControllerLoop),
	}
}

// buildContextFiles is the context's file list in the fixed order the
// hash walks.
var buildContextFiles = []string{"Dockerfile", "go.mod", "main.go", "kubehttp.go", "reconcile.go", "loop.go"}

// imageRef derives the local image reference from the build inputs:
// no registry hostname (the image exists only locally and is never
// pulled), and a tag that is the hash of the build context, so the
// same source under the same builder pin is the same image and any
// change rolls the Deployment through a new tag.
func imageRef(s settings) string {
	h := sha256.New()
	for _, name := range buildContextFiles {
		_, _ = h.Write([]byte(name))
		_, _ = h.Write(buildContext(s)[name])
	}
	return fmt.Sprintf("localhost/kind-ocp/%s:sha256-%s", Name, hex.EncodeToString(h.Sum(nil))[:16])
}

// materializeContext writes the docker build context into one private
// temporary directory. The container-runtime invocation that turns it
// into an image belongs to the provider (env.BuildImage), not here.
func materializeContext(s settings) (string, error) {
	dir, err := os.MkdirTemp("", "kind-ocp-route-shim-")
	if err != nil {
		return "", fmt.Errorf("building the route-shim controller image: %w", err)
	}
	for name, content := range buildContext(s) {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			_ = os.RemoveAll(dir)
			return "", fmt.Errorf("building the route-shim controller image: writing %s: %w", name, err)
		}
	}
	return dir, nil
}

// The builderImage pin as a whole reference. The value is interpolated
// verbatim into the Dockerfile (FROM), so anything that is not exactly
// one well-formed reference carrying a sha256 digest — a multiline or
// whitespace-carrying string included — must be refused before docker
// ever sees it.
var (
	builderNameComponent = `[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*`
	builderDomain        = `(?:[a-zA-Z0-9]|[a-zA-Z0-9][a-zA-Z0-9-]*[a-zA-Z0-9])` +
		`(?:\.(?:[a-zA-Z0-9]|[a-zA-Z0-9][a-zA-Z0-9-]*[a-zA-Z0-9]))*(?::[0-9]+)?`
	builderName  = `(?:` + builderDomain + `/)?` + builderNameComponent + `(?:/` + builderNameComponent + `)*`
	builderTag   = `[\w][\w.-]{0,127}`
	builderImage = regexp.MustCompile(`^(?:` + builderName + `)(?::` + builderTag + `)?@sha256:[0-9a-f]{64}$`)
)

// validateBuilderImage enforces the pin: exactly one valid image
// reference carrying a sha256 digest. An unpinned builder would float
// the image the controller runs; a malformed one would inject into the
// Dockerfile the build runs.
func validateBuilderImage(ref string) error {
	if builderImage.MatchString(ref) {
		return nil
	}
	return fmt.Errorf("builderImage must be exactly one digest-pinned image reference (name[:tag]@sha256:<64 lowercase hex digits>), got %q — an unpinned or malformed builder would float or inject into the image this layer's controller runs", ref)
}

// mustUnstructured converts one typed object to the unstructured form
// the apply path takes. It cannot fail for the objects this package
// renders; a conversion error is a programming bug, and panicking
// names it at the source.
func mustUnstructured(obj runtime.Object) *unstructured.Unstructured {
	converted, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		panic(fmt.Sprintf("route-shim: rendering %T: %v", obj, err))
	}
	return &unstructured.Unstructured{Object: converted}
}
