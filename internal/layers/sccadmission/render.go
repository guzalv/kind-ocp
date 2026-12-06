package sccadmission

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"time"

	admissionregv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"

	"github.com/guzalv/kind-ocp/assets"
	"github.com/guzalv/kind-ocp/internal/kube"
)

// The names of everything the layer installs; the TLS secret's DNS
// names (serviceDNSNames) derive from them.
const (
	webhookNamespace  = "scc-admission"
	webhookDeployment = "scc-admission-webhook"
	webhookService    = "scc-admission-webhook"
	webhookSecret     = "scc-admission-tls"
	webhookConfig     = "scc-admission"
	webhookName       = "scc-admission.kind-ocp.io"

	// namespaceNameLabel is the label every apiserver stamps on every
	// namespace (GA since 1.21). Selecting on it makes the configured
	// list the exact scope, with no label to go stale.
	namespaceNameLabel = "kubernetes.io/metadata.name"

	// tlsFingerprintAnnotation carries a SHA-256 of the TLS material on
	// the pod template, so a changed secret rolls the pods — including
	// a secret an earlier run rewrote but never rolled onto.
	tlsFingerprintAnnotation = "scc-admission.kind-ocp.io/tls-sha256"

	containerPort    = int32(8443)
	webhookBinary    = "/scc-admission-webhook"
	secretCAKey      = "ca.crt"
	envRunAsUserName = "SCC_RUN_AS_USER" // the env the webhook reads its UID from
)

// webhookMutatePath and webhookPort are the admission route the
// registration and the Service must agree on; one pair of constants
// feeds both renders and the drift check.
const (
	webhookMutatePath = "/mutate"
	webhookPort       = int32(443)
)

// The layer's default settings. The default watched namespaces carry
// no consumer's namespace: scc-probe exists so the default
// configuration still proves admission end to end out of the box, and
// openshift-service-ca is the service-ca layer's operand — the one
// platform namespace whose pods need a UID injected at admission to
// run at all (its Deployment sets runAsNonRoot with no UID and its
// image runs as root), which is why the full profile converges
// without consumer configuration. A consumer overriding
// watchedNamespaces replaces the whole list and must keep
// openshift-service-ca in it wherever the service-ca layer is also
// applied.
const (
	defaultWatchedNamespace = "scc-probe"
	serviceCAOperandNS      = "openshift-service-ca"
	defaultRunAsUser        = int64(1001)
)

// defaultWatchedNamespaces is the default watchedNamespaces list.
var defaultWatchedNamespaces = []string{defaultWatchedNamespace, serviceCAOperandNS}

// DefaultBuilderImage is the pinned builder stage of the webhook
// image's docker build — the image's only pinned external input. The
// digest is the multi-arch index of the golang toolchain this module
// builds with, so the webhook compiles with the toolchain that tests
// it. Bump it together with go.mod's Go version; the image tag derives
// from the rendered Dockerfile, so a bump rolls the image.
const DefaultBuilderImage = "docker.io/library/golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280"

// serviceDNSNames are the names the serving certificate must cover:
// the apiserver dials a resolver-dependent form of the Service's name.
func serviceDNSNames() []string {
	fqdn := webhookService + "." + webhookNamespace
	return []string{
		webhookService,
		fqdn,
		fqdn + ".svc",
		fqdn + ".svc.cluster.local",
	}
}

// namespaceObjects renders the namespaces the layer owns: the webhook's
// own plus every watched namespace, created if absent. A namespace that
// leaves the configured list is left in place, merely unwatched — the
// layer never deletes a namespace, which may hold a consumer's
// workloads.
func namespaceObjects(s settings) []*unstructured.Unstructured {
	objs := []*unstructured.Unstructured{namespaceObject(webhookNamespace)}
	for _, ns := range s.WatchedNamespaces {
		if ns == webhookNamespace {
			continue
		}
		objs = append(objs, namespaceObject(ns))
	}
	return objs
}

func namespaceObject(name string) *unstructured.Unstructured {
	return mustUnstructured(&corev1.Namespace{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{Name: name},
	})
}

// deployment renders the webhook Deployment. imagePullPolicy Never
// fails loudly (ErrImageNeverPull) if the load did not happen, instead
// of pulling whatever a registry serves under the name. The pod
// template carries tlsFingerprint, the roll trigger for a changed
// secret. The webhook runs unprivileged and without a ServiceAccount
// token: it never calls the Kubernetes API, so the default token would
// be a live cluster credential nothing uses.
func deployment(s settings, imageRef, tlsFingerprint string) *unstructured.Unstructured {
	labels := map[string]string{"app": webhookDeployment}
	runAsNonRoot := true
	runAsUser := int64(65534) // nobody: the webhook needs no privileges
	allowEscalation := false
	readOnlyRoot := true
	return mustUnstructured(&appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Name: webhookDeployment, Namespace: webhookNamespace, Labels: labels},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      labels,
					Annotations: map[string]string{tlsFingerprintAnnotation: tlsFingerprint},
				},
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: ptrTo(false),
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: &runAsNonRoot,
						RunAsUser:    &runAsUser,
					},
					Containers: []corev1.Container{{
						Name:            "webhook",
						Image:           imageRef,
						ImagePullPolicy: corev1.PullNever,
						Ports:           []corev1.ContainerPort{{Name: "webhook", ContainerPort: containerPort}},
						Env:             []corev1.EnvVar{{Name: envRunAsUserName, Value: strconv.FormatInt(s.RunAsUser, 10)}},
						ReadinessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{
								HTTPGet: &corev1.HTTPGetAction{
									Path:   "/healthz",
									Port:   intstr.FromInt32(containerPort),
									Scheme: corev1.URISchemeHTTPS,
								},
							},
						},
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: &allowEscalation,
							ReadOnlyRootFilesystem:   &readOnlyRoot,
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
						},
						VolumeMounts: []corev1.VolumeMount{{Name: "tls", MountPath: "/tls", ReadOnly: true}},
					}},
					Volumes: []corev1.Volume{{
						Name: "tls",
						VolumeSource: corev1.VolumeSource{
							Secret: &corev1.SecretVolumeSource{SecretName: webhookSecret},
						},
					}},
				},
			},
		},
	})
}

func service() *unstructured.Unstructured {
	return mustUnstructured(&corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{Name: webhookService, Namespace: webhookNamespace},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": webhookDeployment},
			Ports:    []corev1.ServicePort{{Port: webhookPort, TargetPort: intstr.FromInt32(containerPort)}},
		},
	})
}

// mutatingWebhookConfiguration renders the admission registration: pod
// CREATE in the watched namespaces, routed to the webhook's Service,
// trusting the CA that signed the serving certificate. See the package
// doc for the failurePolicy trade-off.
func mutatingWebhookConfiguration(s settings, caCertPEM []byte) *unstructured.Unstructured {
	return mustUnstructured(&admissionregv1.MutatingWebhookConfiguration{
		TypeMeta:   metav1.TypeMeta{APIVersion: "admissionregistration.k8s.io/v1", Kind: "MutatingWebhookConfiguration"},
		ObjectMeta: metav1.ObjectMeta{Name: webhookConfig},
		Webhooks: []admissionregv1.MutatingWebhook{{
			Name:                    webhookName,
			AdmissionReviewVersions: []string{"v1"},
			SideEffects:             ptrTo(admissionregv1.SideEffectClassNone),
			FailurePolicy:           ptrTo(admissionregv1.Ignore),
			NamespaceSelector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{{
					Key:      namespaceNameLabel,
					Operator: metav1.LabelSelectorOpIn,
					Values:   append([]string(nil), s.WatchedNamespaces...),
				}},
			},
			Rules: []admissionregv1.RuleWithOperations{{
				Operations: []admissionregv1.OperationType{admissionregv1.Create},
				Rule: admissionregv1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"pods"},
					Scope:       ptrTo(admissionregv1.NamespacedScope),
				},
			}},
			ClientConfig: admissionregv1.WebhookClientConfig{
				Service: &admissionregv1.ServiceReference{
					Name:      webhookService,
					Namespace: webhookNamespace,
					Path:      ptrTo(webhookMutatePath),
					Port:      ptrTo(webhookPort),
				},
				CABundle: caCertPEM,
			},
		}},
	})
}

func ptrTo[T any](v T) *T { return &v }

// registrationDriftProblems reports every way the stored registration
// drifts from the shape the layer renders, as check-failure detail
// lines. It compares the fields that decide the registration's reach —
// entry count and name, selectors, matchConditions, rules, and the
// routed service — but not the fields a healthy apiserver defaults on
// storage; the caBundle is compared separately against the live
// secret. An empty return is what earns the probe.
func registrationDriftProblems(mwc *admissionregv1.MutatingWebhookConfiguration, s settings) []string {
	var problems []string
	if len(mwc.Webhooks) != 1 {
		return append(problems, fmt.Sprintf("the %s MutatingWebhookConfiguration carries %d webhook entries, want exactly the one the layer applies (%s): the apiserver evaluates every entry, so an extra one mutates pod creates the layer never asked for", webhookConfig, len(mwc.Webhooks), webhookName))
	}
	wh := mwc.Webhooks[0]
	if wh.Name != webhookName {
		problems = append(problems, fmt.Sprintf("the %s MutatingWebhookConfiguration's webhook entry is named %q, want %q", webhookConfig, wh.Name, webhookName))
	}

	// The namespaceSelector is the admission scope: an empty one
	// matches every namespace.
	selector := wh.NamespaceSelector
	switch {
	case selector == nil || (len(selector.MatchLabels) == 0 && len(selector.MatchExpressions) == 0):
		problems = append(problems, fmt.Sprintf("the %s webhook's namespaceSelector is empty, which matches every namespace: pod creates anywhere would receive the injected UID", webhookName))
	case len(selector.MatchLabels) != 0 || len(selector.MatchExpressions) != 1:
		problems = append(problems, fmt.Sprintf("the %s webhook's namespaceSelector %+v is not the single built-in-name match the layer renders, want exactly the configured watched namespaces %v", webhookName, *selector, s.WatchedNamespaces))
	default:
		expr := selector.MatchExpressions[0]
		got := append([]string(nil), expr.Values...)
		want := append([]string(nil), s.WatchedNamespaces...)
		slices.Sort(got)
		slices.Sort(want)
		if expr.Key != namespaceNameLabel || expr.Operator != metav1.LabelSelectorOpIn || !slices.Equal(got, want) {
			problems = append(problems, fmt.Sprintf("the %s webhook's namespaceSelector selects %v, want exactly the configured watched namespaces %v: a broader selector mutates pod creates outside the configured scope, a narrower one leaves a watched namespace unmutated", webhookName, expr.Values, s.WatchedNamespaces))
		}
	}

	// The objectSelector is evaluated against the created object before
	// the webhook is called. The API defaults a missing one to the
	// empty selector, so nil and empty are both the layer's shape — but
	// a nonempty one can match the probe's own label while ordinary
	// pods pass unmutated, and every probe would still pass.
	if sel := wh.ObjectSelector; sel != nil && (len(sel.MatchLabels) != 0 || len(sel.MatchExpressions) != 0) {
		problems = append(problems, fmt.Sprintf("the %s webhook's objectSelector %+v is not empty, which the layer never renders: it can select the probe's own pods while ordinary pod creates in the watched namespaces pass unmutated, and a probe that passes would prove nothing about them", webhookName, *sel))
	}

	// matchConditions are CEL expressions evaluated before the call; the
	// layer renders none, and one can admit the probe's creates while
	// refusing ordinary ones — the same false-pass shape a nonempty
	// objectSelector produces.
	if n := len(wh.MatchConditions); n != 0 {
		problems = append(problems, fmt.Sprintf("the %s webhook carries %d matchConditions, want none: a condition is evaluated before the webhook is called and can admit the probe's creates while ordinary pod creates in the watched namespaces pass unmutated", webhookName, n))
	}

	// The rules are the admission trigger: pod CREATE in the core
	// group, namespaced, and nothing else.
	rulesOK := len(wh.Rules) == 1
	if rulesOK {
		r := wh.Rules[0]
		rulesOK = len(r.Operations) == 1 && r.Operations[0] == admissionregv1.Create &&
			slices.Equal(r.APIGroups, []string{""}) &&
			slices.Equal(r.APIVersions, []string{"v1"}) &&
			slices.Equal(r.Resources, []string{"pods"}) &&
			r.Scope != nil && *r.Scope == admissionregv1.NamespacedScope
	}
	if !rulesOK {
		problems = append(problems, fmt.Sprintf("the %s webhook's rules are %+v, want exactly pod CREATE in the core group (namespaced pods): a drifted rule mutates operations or resources the layer never asked for", webhookName, wh.Rules))
	}

	// The entry must route to the layer's own service: a re-routed
	// registration sends the admission calls somewhere else.
	if svc := wh.ClientConfig.Service; svc == nil || svc.Name != webhookService || svc.Namespace != webhookNamespace ||
		svc.Path == nil || *svc.Path != webhookMutatePath || svc.Port == nil || *svc.Port != webhookPort {
		problems = append(problems, fmt.Sprintf("the %s webhook does not route to the layer's service %s/%s at %s, want it to: a re-routed registration sends the admission calls somewhere else", webhookName, webhookNamespace, webhookService, webhookMutatePath))
	}
	return problems
}

// tlsFingerprint derives the deployment annotation from the secret's
// TLS material: a SHA-256 over the three fields in a fixed key order,
// computed from the secret's effective data, so a run interrupted
// after rewriting the secret still converges on retry.
func tlsFingerprint(data map[string][]byte) string {
	h := sha256.New()
	for _, key := range []string{secretCAKey, "tls.crt", "tls.key"} {
		_, _ = h.Write([]byte(key))
		_, _ = h.Write(data[key])
	}
	return hex.EncodeToString(h.Sum(nil))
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
// the image the webhook runs; a malformed one would inject into the
// Dockerfile the build runs.
func validateBuilderImage(ref string) error {
	if builderImage.MatchString(ref) {
		return nil
	}
	return fmt.Errorf("builderImage must be exactly one digest-pinned image reference (name[:tag]@sha256:<64 lowercase hex digits>), got %q — an unpinned or malformed builder would float or inject into the image this layer's admission webhook runs", ref)
}

// mustUnstructured converts one typed object to the unstructured form
// the apply path takes. It cannot fail for the objects this package
// renders; a conversion error is a programming bug, and panicking
// names it at the source.
func mustUnstructured(obj runtime.Object) *unstructured.Unstructured {
	converted, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		panic(fmt.Sprintf("scc-admission: rendering %T: %v", obj, err))
	}
	return &unstructured.Unstructured{Object: converted}
}

// webhookGoMod is the module file of the standalone build context: a
// dependency-free module, which is what lets the builder stage compile
// it with GOPROXY=off — no network beyond the pinned builder.
const webhookGoMod = `module scc-admission-webhook

go 1.27
`

// dockerfile renders the image build: the digest-pinned golang builder
// compiles the embedded source into a static binary, and the scratch
// stage ships exactly that binary. The hermeticity flags are ENV, not
// build args, so no caller can weaken them (no cgo, no module
// downloads, no toolchain download).
func dockerfile(builderImage string) string {
	return fmt.Sprintf(`# Generated by kind-ocp's scc-admission layer; the builder is the pinned
# external input (DefaultBuilderImage), the source is this repo's embedded
# assets/scc-admission.
FROM %s AS build
ENV CGO_ENABLED=0 GOPROXY=off GOTOOLCHAIN=local
WORKDIR /src
COPY go.mod main.go patch.go ./
RUN go build -trimpath -o /out/scc-admission-webhook .
FROM scratch
COPY --from=build /out/scc-admission-webhook /scc-admission-webhook
ENTRYPOINT ["/scc-admission-webhook"]
`, builderImage)
}

// buildContext returns the docker build context. The same bytes feed
// imageRef's hash, so the image reference changes exactly when what
// goes into the image changes.
func buildContext(s settings) map[string][]byte {
	return map[string][]byte{
		"Dockerfile": []byte(dockerfile(s.BuilderImage)),
		"go.mod":     []byte(webhookGoMod),
		"main.go":    []byte(assets.SCCAdmissionWebhookMain),
		"patch.go":   []byte(assets.SCCAdmissionWebhookPatch),
	}
}

// imageRef derives the local image reference from the build inputs:
// no registry hostname (the image exists only locally and is never
// pulled), and a tag that is the hash of the build context, so the
// same source under the same builder pin is the same image and any
// change rolls the Deployment through a new tag.
func imageRef(s settings) string {
	h := sha256.New()
	for _, name := range []string{"Dockerfile", "go.mod", "main.go", "patch.go"} {
		_, _ = h.Write([]byte(name))
		_, _ = h.Write(buildContext(s)[name])
	}
	return fmt.Sprintf("localhost/kind-ocp/%s:sha256-%s", Name, hex.EncodeToString(h.Sum(nil))[:16])
}

// materializeContext writes the docker build context into one private
// temporary directory. The container-runtime invocation that turns it
// into an image belongs to the provider (env.BuildImage), not here.
func materializeContext(s settings) (string, error) {
	dir, err := os.MkdirTemp("", "kind-ocp-scc-admission-")
	if err != nil {
		return "", fmt.Errorf("building the scc-admission webhook image: %w", err)
	}
	for name, content := range buildContext(s) {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			_ = os.RemoveAll(dir)
			return "", fmt.Errorf("building the scc-admission webhook image: writing %s: %w", name, err)
		}
	}
	return dir, nil
}

// probeCleanupTimeout bounds each probe pod's cleanup under a fresh
// deadline (context.WithoutCancel): the probe may be cancelled or
// exhausted, and its pod must still be removed — bounded, never
// unbounded.
const probeCleanupTimeout = 30 * time.Second

// runProbe proves the admission path live from one watched namespace:
// it creates pods that run non-root with no UID until one comes back
// carrying an injected UID — the create response is the object after
// admission, the only observable of the apiserver having loaded the
// registration — then waits for Running (the kubelet's acceptance; an
// unmutated pod fails with CreateContainerError) and checks the UID.
// The pod is deleted on every path after it exists, the deletion
// confirmed by read; a cleanup failure fails the probe alongside the
// probe's own failure.
func runProbe(ctx context.Context, cs kubernetes.Interface, wantUID int64, imageRef, namespace string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	created, _, err := awaitMutation(ctx, cs, imageRef, namespace)
	if err != nil {
		return fmt.Errorf("probing namespace %q: %w", namespace, err)
	}
	probeErr := func() error {
		if err := kube.WaitForPodRunning(ctx, cs, namespace, created.Name, timeout); err != nil {
			return err
		}
		live, err := cs.CoreV1().Pods(namespace).Get(ctx, created.Name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("re-reading the probe pod: %w", err)
		}
		if uid := live.Spec.SecurityContext.RunAsUser; uid == nil || *uid != wantUID {
			return fmt.Errorf("the probe pod runs with runAsUser %d, want the configured %d", deref(uid), wantUID)
		}
		return nil
	}()
	cleanupErr := deleteProbePod(ctx, cs, namespace, created.Name, created.UID, probeCleanupTimeout)
	if probeErr != nil || cleanupErr != nil {
		return fmt.Errorf("probing namespace %q: %w", namespace, errors.Join(probeErr, cleanupErr))
	}
	return nil
}

// deleteProbePod removes one probe pod under its own short deadline,
// independent of the probe's cancellation. Removal is proven, not
// requested: the API accepting the delete is not the pod being gone.
// uid, when known, is a delete precondition, so a name taken over by
// anything else is never deleted by this cleanup.
func deleteProbePod(parent context.Context, cs kubernetes.Interface, namespace, name string, uid types.UID, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), timeout)
	defer cancel()
	opts := metav1.DeleteOptions{GracePeriodSeconds: ptrTo(int64(0))} // nothing the probe runs has anything to drain
	if uid != "" {
		opts.Preconditions = &metav1.Preconditions{UID: &uid}
	}
	if err := cs.CoreV1().Pods(namespace).Delete(ctx, name, opts); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("cleaning up the probe pod %s/%s: %w", namespace, name, err)
	}
	return waitForPodGone(ctx, cs, namespace, name)
}

// waitForPodGone polls until one read no longer finds the named pod —
// the only proof of deletion. A read that fails without saying
// NotFound is retried. A pod still present after its deletion was
// accepted (a finalizer can hold one indefinitely) fails the wait; it
// never strips a finalizer to succeed.
func waitForPodGone(ctx context.Context, cs kubernetes.Interface, namespace, name string) error {
	var last string
	for {
		_, err := cs.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
		switch {
		case err == nil:
			last = "the pod is still present after its deletion was accepted"
		case apierrors.IsNotFound(err):
			return nil
		default:
			last = fmt.Sprintf("reading the pod to confirm its deletion: %v", err)
		}
		timer := time.NewTimer(probeRetryInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("cleaning up the probe pod %s/%s: %w (last observation: %s)", namespace, name, ctx.Err(), last)
		case <-timer.C:
		}
	}
}

// probeRetryInterval spaces the admission attempts: the apiserver
// loads MutatingWebhookConfigurations through a watch, which lands on
// a delay of several seconds on a fresh kind apiserver.
const probeRetryInterval = time.Second

// createProbePod sends one probe pod create as exactly one wire POST.
// client-go retries 5xx/429-with-Retry-After automatically, and Go's
// http.Client follows a 307/308 by re-sending the original POST;
// either replay can commit after the deletion-confirming read,
// leaving a pod behind a passing probe. The create therefore borrows
// the layer's no-redirect clientset with retries disabled; reads and
// deletes keep the typed methods.
func createProbePod(ctx context.Context, cs kubernetes.Interface, namespace string, pod *corev1.Pod) (*corev1.Pod, error) {
	var created corev1.Pod
	err := cs.CoreV1().RESTClient().Post().
		Namespace(namespace).
		Resource("pods").
		Body(pod).
		MaxRetries(0).
		Do(ctx).
		Into(&created)
	if err != nil {
		return nil, err
	}
	return &created, nil
}

// awaitMutation polls until a freshly created probe pod comes back
// with a UID injected. Every attempt sends its create as exactly one
// wire POST under a name retained beforehand, stamped with a fresh
// ownership token; a create whose outcome is unknown is resolved by
// that name and token before any next attempt — a pod carrying this
// attempt's token is adopted, every other answer settles nothing (a
// create still in flight can commit after the read), so the probe
// fails naming the pod instead of retrying under a fresh name.
// AlreadyExists is the one self-settling failure: a refused create
// never commits. Nothing is deleted without ownership confirmed by
// the token, and every deletion is preconditioned on the observed
// UID. The budget counts as ended by the clock as well as the
// context: the cancellation can lag the deadline while client-go's
// rate limiter already refuses a past-deadline request as an ordinary
// error, and that artifact must not displace the observation already
// recorded.
func awaitMutation(ctx context.Context, cs kubernetes.Interface, imageRef, namespace string) (pod *corev1.Pod, attempts int, err error) {
	deadline, hasDeadline := ctx.Deadline()
	started := time.Now()
	var lastProblem string
	// budgetGone reports whether the probe's budget is over. The clock
	// decides too: the context's cancellation can lag its deadline,
	// while client-go's rate limiter already refuses a past-deadline
	// request as an ordinary error.
	budgetGone := func() bool {
		return ctx.Err() != nil || (hasDeadline && !time.Now().Before(deadline))
	}
	for {
		attempts++
		name := probePodName()
		token := probeAttemptToken()
		created, createErr := createProbePod(ctx, cs, namespace, probePod(name, token, imageRef))
		if createErr != nil {
			// An aborted create keeps the previous observation; the
			// budget being gone is what the give-up returns report.
			if !budgetGone() || lastProblem == "" {
				lastProblem = fmt.Sprintf("creating the probe pod: %v", createErr)
			}
			if !apierrors.IsAlreadyExists(createErr) {
				// A failed create is not proof nothing was created:
				// the request can have persisted or still commit
				// after the failure. Resolve by name and token before
				// any next attempt.
				created, err = resolveCreate(ctx, cs, namespace, name, token)
				if err != nil {
					if !budgetGone() {
						return nil, attempts, fmt.Errorf("creating the probe pod: %v; the attempt could not be resolved: %w", createErr, err)
					}
					// The budget is over and the attempt's outcome is
					// unknown: report both the probe's finding and the
					// pod it may have left, by name.
					if lastProblem == "" {
						lastProblem = "no observation was recorded"
					}
					cause := ctx.Err()
					if cause == nil {
						// The clock passed a deadline the context has
						// not reported yet.
						cause = context.DeadlineExceeded
					}
					return nil, attempts, fmt.Errorf("giving up on the admission probe after %d attempts: %w; the last attempt could not be resolved: %w (last observation: %s)", attempts, cause, err, lastProblem)
				}
			}
			// AlreadyExists settles itself: the API refused the create onto
			// a held name, a refused create never commits, and the next
			// attempt goes under a fresh name — decided on the POST's own
			// response, never a later read, which cannot prove what a
			// pending create will do.
		}
		if created != nil {
			if created.Spec.SecurityContext != nil && created.Spec.SecurityContext.RunAsUser != nil {
				return created, attempts, nil
			}
			lastProblem = "the probe pod was admitted without a runAsUser — the mutating webhook did not intercept its creation (the MutatingWebhookConfiguration is missing, its namespaceSelector does not match, or the webhook call failed and failurePolicy Ignore admitted the pod unmutated)"
			if err := deleteProbePod(ctx, cs, namespace, created.Name, created.UID, probeCleanupTimeout); err != nil {
				return nil, attempts, err
			}
		}
		if err := ctx.Err(); err != nil {
			if lastProblem == "" {
				lastProblem = "no observation was recorded"
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, attempts, fmt.Errorf("the admission path never mutated the probe pod (%d attempts within %s): %s", attempts, time.Since(started).Round(time.Millisecond), lastProblem)
			}
			return nil, attempts, fmt.Errorf("giving up on the admission probe after %d attempts: %w (last observation: %s)", attempts, err, lastProblem)
		}
		pause := probeRetryInterval
		if hasDeadline {
			if remaining := time.Until(deadline); remaining < pause {
				pause = remaining
			}
		}
		timer := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, attempts, fmt.Errorf("giving up on the admission probe: %w (last observation: %s)", ctx.Err(), lastProblem)
		case <-timer.C:
		}
	}
}

// probeResolveTimeout bounds the resolution of one ambiguous create,
// independent of the probe's own budget — the attempt must still be
// resolved, but never unbounded.
const probeResolveTimeout = 5 * time.Second

// resolveCreate settles one ambiguous probe-pod create by reading the
// name the attempt retained. Exactly one outcome settles it: the name
// held by a pod carrying this attempt's token, returned for the caller
// to treat exactly as a create's response. Every other outcome is an
// error naming the pod, because none proves the create did not commit:
// a free name can be landed on by a create still in flight after the
// read, and a foreign holder can go away and let it land — or be this
// attempt's own pod with its token stripped by admission, so it is
// never deleted. The caller fails the probe rather than retrying
// under a fresh name.
func resolveCreate(parent context.Context, cs kubernetes.Interface, namespace, name, attemptToken string) (*corev1.Pod, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), probeResolveTimeout)
	defer cancel()
	var lastReadErr error
	for {
		pod, err := cs.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
		switch {
		case err == nil:
			if pod.Labels[probeAttemptLabelKey] != attemptToken {
				return nil, fmt.Errorf("the resolving read found a pod under %s/%s that does not carry this attempt's ownership token, which does not settle the attempt either: a foreign holder can go away and let a create still in flight commit after the read, and a pod that did commit can have had its token stripped by admission — the pod is not provably this attempt's, so nothing deletes it: inspect it, and remove it by hand only once you have confirmed it carries this attempt's token %q in label %s, since a matching name or the static probe label alone is not proof; re-running does not revisit it", namespace, name, attemptToken, probeAttemptLabelKey)
			}
			return pod, nil
		case apierrors.IsNotFound(err):
			return nil, fmt.Errorf("the resolving read found no pod under %s/%s, which does not prove the create failed: a create still in flight can commit after the read — if a pod appears under that name, remove it by hand only once you have confirmed it carries this attempt's token %q in label %s, since a matching name or the static probe label alone is not proof; re-running does not revisit it", namespace, name, attemptToken, probeAttemptLabelKey)
		default:
			lastReadErr = err
		}
		timer := time.NewTimer(probeRetryInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			if lastReadErr == nil {
				lastReadErr = errors.New("no read completed")
			}
			return nil, fmt.Errorf("reading the probe pod %s/%s within %s: %w (last read: %v) — a pod may exist under that name: remove it by hand only once you have confirmed it carries this attempt's token %q in label %s, since a matching name or the static probe label alone is not proof; re-running does not revisit it", namespace, name, probeResolveTimeout, ctx.Err(), lastReadErr, attemptToken, probeAttemptLabelKey)
		case <-timer.C:
		}
	}
}

func deref(uid *int64) int64 {
	if uid == nil {
		return 0
	}
	return *uid
}

// The probe pod's stamps. The static app label marks the pod as a
// kind-ocp probe; the per-attempt token is what ownership is decided
// on — fresh for every attempt and independent of the name, so a pod
// that merely shares the static label is never this attempt's to
// adopt or delete.
const (
	probeLabelKey        = "app"
	probeLabelValue      = "kind-ocp-scc-admission-probe"
	probeAttemptLabelKey = "scc-admission.kind-ocp.io/probe-attempt"
)

// probePod renders the throwaway probe pod: non-root with no UID of
// its own (the shape the webhook exists to admit), the webhook image
// in its idle mode, never restarted, never pulled, without a
// ServiceAccount token (the create, reads, and cleanup are the
// caller's).
func probePod(name, attemptToken, imageRef string) *corev1.Pod {
	runAsNonRoot := true
	return &corev1.Pod{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{
			probeLabelKey:        probeLabelValue,
			probeAttemptLabelKey: attemptToken,
		}},
		Spec: corev1.PodSpec{
			AutomountServiceAccountToken: ptrTo(false),
			SecurityContext:              &corev1.PodSecurityContext{RunAsNonRoot: &runAsNonRoot},
			RestartPolicy:                corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name:            "probe",
				Image:           imageRef,
				ImagePullPolicy: corev1.PullNever,
				Args:            []string{"probe"}, // the webhook binary idles when started with an argument
			}},
		},
	}
}

// probePodName returns a fresh probe pod name: random, because a probe
// from an earlier run may still be terminating under a deterministic
// name, and a create against a Terminating object is a conflict.
func probePodName() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand never fails on the platforms kind-ocp runs on;
		// fall back to the clock.
		return fmt.Sprintf("kind-ocp-scc-probe-%d", time.Now().UnixNano())
	}
	return "kind-ocp-scc-probe-" + hex.EncodeToString(b[:])
}

// probeAttemptToken returns the per-attempt ownership token: fresh
// random bytes, independent of the name, so ownership is decided only
// by a value this attempt stamped — never the shared static label.
func probeAttemptToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand never fails on the platforms kind-ocp runs on;
		// fall back to the clock.
		return fmt.Sprintf("fallback-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
