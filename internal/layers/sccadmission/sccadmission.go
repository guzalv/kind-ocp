// Package sccadmission implements the scc-admission layer: a mutating
// admission webhook that assigns a runAsUser to pods that set
// runAsNonRoot without a UID — the OpenShift SCC behavior workloads
// that rely on admission to supply the UID depend on (on plain kind
// the kubelet rejects such a pod unless its image already declares a
// numeric non-root user).
//
// failurePolicy is Ignore by design: a webhook outage admits pods
// unmutated, and the kubelet then names the cause at the pod, instead
// of blocking every pod creation in the watched namespaces. Apply and
// Verify end in a live probe — a throwaway pod per watched namespace
// that must come back mutated and reach Running — run only after the
// stored registration is proven to be exactly the layer's shape,
// because server-side apply preserves fields another field manager
// owns and a passing probe says nothing about what a drifted
// registration mutates elsewhere. The probe's create is exactly one
// wire POST (no client-go retries, no redirect following); a create
// whose outcome is unknown is resolved by its retained name and
// per-attempt token, never retried under a fresh name. All cluster
// access goes through one kubeconfig load, so a same-name cluster
// replacement mid-run cannot re-point the probe at an unverified
// cluster.
//
// Settings (`layers.scc-admission`, all optional): watchedNamespaces
// (default [scc-probe] — a plainly generic probe namespace; the
// service-ca layer's operand namespace is appended automatically when
// the applied composition includes the service-ca layer, so an
// override replaces only the user part of the list and can no longer
// drop the operand out from under the layer that needs it; the
// effective list is deduplicated in order, first occurrences kept),
// runAsUser
// (default 1001), and builderImage — which
// must be one valid image reference carrying a sha256 digest, because
// the value is interpolated into the Dockerfile of a cluster-admin
// build.
package sccadmission

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"

	"github.com/stackrox/kind-ocp/internal/kube"
	"github.com/stackrox/kind-ocp/internal/layers/serviceca"
	"github.com/stackrox/kind-ocp/internal/shell"
	"github.com/stackrox/kind-ocp/layers"
)

// Name is the layer's stable identifier.
const Name = "scc-admission"

// settings is the layer's resolved configuration; unset keys keep the
// defaults.
type settings struct {
	WatchedNamespaces []string `yaml:"watchedNamespaces"`
	RunAsUser         int64    `yaml:"runAsUser"`
	BuilderImage      string   `yaml:"builderImage"`
}

func defaultSettings() settings {
	return settings{
		// Copied, not shared: a caller mutating its resolved settings
		// must not reach into the package default.
		WatchedNamespaces: append([]string(nil), defaultWatchedNamespaces...),
		RunAsUser:         defaultRunAsUser,
		BuilderImage:      DefaultBuilderImage,
	}
}

// dedupInOrder drops repeats from names, keeping each name's first
// occurrence.
func dedupInOrder(names []string) []string {
	seen := make(map[string]struct{}, len(names))
	kept := make([]string, 0, len(names))
	for _, name := range names {
		if _, repeat := seen[name]; repeat {
			continue
		}
		seen[name] = struct{}{}
		kept = append(kept, name)
	}
	return kept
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
	// The effective list is deduplicated in order, each name's first
	// occurrence kept: a repeated name would render two selector
	// entries and run both probe loops twice for one namespace.
	s.WatchedNamespaces = dedupInOrder(s.WatchedNamespaces)
	// The service-ca layer's operand namespace is the one platform
	// namespace whose pods need a UID injected at admission to run at
	// all (its Deployment sets runAsNonRoot with no UID and its image
	// runs as root). It rides along iff the applied composition
	// includes the layer, appended after the user's list so an
	// override replaces only the user part — the shape that keeps the
	// full profile converging without consumer configuration while a
	// consumer adding its own namespace can no longer drop the
	// operand out from under the layer that needs it.
	if slices.Contains(env.LayerNames, serviceca.Name) && !slices.Contains(s.WatchedNamespaces, serviceca.OperandNamespace) {
		s.WatchedNamespaces = append(s.WatchedNamespaces, serviceca.OperandNamespace)
	}
	if s.RunAsUser <= 0 {
		return settings{}, fmt.Errorf("runAsUser must be a positive (non-root) UID, got %d", s.RunAsUser)
	}
	if err := validateBuilderImage(s.BuilderImage); err != nil {
		return settings{}, err
	}
	return s, nil
}

// Wait budgets: fixed constants, not settings (AC-3.1).
const (
	// rolloutTimeout bounds the Deployment rollout wait; the first
	// rollout includes the image pull.
	rolloutTimeout = 10 * time.Minute

	// probeTimeout bounds one probe pod's wait for Running and, in
	// Verify, each read.
	probeTimeout = 2 * time.Minute
)

// Layer installs the SCC-UID mutating webhook. It is stateless;
// construct once.
type Layer struct{}

// Name returns "scc-admission".
func (Layer) Name() string { return Name }

// BuildsImages marks the layer as image-building: create probes the
// buildx plugin only for layers that build.
func (Layer) BuildsImages() {}

// ValidateSettings checks the layer's section at plan time through the
// same decode Apply runs.
func (Layer) ValidateSettings(env layers.Env) error {
	_, err := decodeSettings(env)
	return err
}

// PinnedImages returns the webhook build's pinned builder for
// create's digest preflight — the image's only pinned external input,
// pulled by the host's `docker build`, whose credential store may
// authenticate where the probe's anonymous read cannot, so a registry
// that gates anonymous reads does not refuse the create. The webhook
// itself is built locally from scratch and never pulled, so the layer
// deploys no registry image.
func (Layer) PinnedImages(_ context.Context, env layers.Env) ([]layers.PinnedImage, error) {
	s, err := decodeSettings(env)
	if err != nil {
		return nil, err
	}
	return []layers.PinnedImage{{Ref: s.BuilderImage, HostPulled: true}}, nil
}

// Apply builds the webhook image from the embedded source
// (digest-pinned builder), loads it into the cluster, then converges
// the cluster side: namespaces, TLS secret, Deployment, Service, and
// MutatingWebhookConfiguration, a drift gate on the stored
// registration, the rollout wait, and a live probe pod per watched
// namespace. Re-running converges: a still-valid TLS secret is kept
// and identical applies are no-ops.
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
	// One kubeconfig load builds the one client set everything,
	// probe's exactly-once create included, runs through: a kubeconfig
	// rewritten mid-run cannot split the probe's POST from its reads
	// and cleanup.
	cfg, err := kube.RESTConfig(env.KubeconfigPath)
	if err != nil {
		return fmt.Errorf("loading the kubeconfig: %w", err)
	}
	client, err := kube.NewNoRedirectClientFromConfig(cfg)
	if err != nil {
		return fmt.Errorf("building Kubernetes clients: %w", err)
	}
	ref := imageRef(s)
	// The build goes through the env's image-building service: which
	// container runtime turns the context into an image is the
	// provider's business, never the layer's.
	dir, err := materializeContext(s)
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	started := time.Now()
	env.Log.Info("building the scc-admission webhook image", "ref", ref, "builder", s.BuilderImage)
	if err := env.BuildImage(ctx, ref, dir); err != nil {
		return fmt.Errorf("building the scc-admission webhook image: %w", err)
	}
	env.Log.Info("built the scc-admission webhook image", "ref", ref, "elapsed", time.Since(started).Round(time.Millisecond))
	if err := env.LoadImage(ctx, ref); err != nil {
		return fmt.Errorf("loading the webhook image into cluster %s: %w", env.ClusterName, err)
	}
	return l.converge(ctx, env, client, s, ref, probeTimeout)
}

// converge is the cluster side of Apply, separate so the unit tests
// can drive it against a fake apiserver without Docker (the image
// build and load are the only parts of Apply that touch the host).
// probeBudget is a parameter so the regression tests can drive it
// short.
func (l Layer) converge(ctx context.Context, env layers.Env, client *kube.Client, s settings, ref string, probeBudget time.Duration) error {
	manager := kube.LayerFieldManager(Name)
	if err := client.Apply(ctx, manager, namespaceObjects(s)); err != nil {
		return fmt.Errorf("applying the scc-admission namespaces: %w", err)
	}
	data, err := ensureSecret(ctx, env.Log, client.Clientset)
	if err != nil {
		return err
	}
	objs := []*unstructured.Unstructured{
		deployment(s, ref, tlsFingerprint(data)),
		service(),
		mutatingWebhookConfiguration(s, data[secretCAKey]),
	}
	if err := client.Apply(ctx, manager, objs); err != nil {
		return fmt.Errorf("applying the scc-admission objects: %w", err)
	}
	// The stored registration must match the rendered shape before
	// anything probes it: server-side apply preserves fields another
	// field manager owns, so a foreign matchCondition or
	// objectSelector survives the apply while the probe still passes.
	if err := ensureRegistrationConverged(ctx, client.Clientset, env, s, probeBudget); err != nil {
		return err
	}
	// The fingerprint rolls the pods through the Deployment controller
	// when the secret changes — including a secret a previous run
	// wrote but never rolled onto.
	if err := kube.WaitForDeploymentRolledOut(ctx, client.Clientset, webhookNamespace, webhookDeployment, rolloutTimeout); err != nil {
		return err
	}
	probe := client.Clientset
	for _, ns := range s.WatchedNamespaces {
		if err := runProbe(ctx, probe, s.RunAsUser, ref, ns, probeBudget); err != nil {
			return err
		}
	}
	return nil
}

// ensureRegistrationConverged reads the MutatingWebhookConfiguration
// back after the apply and fails when the stored registration drifts
// from the rendered shape (registrationDriftProblems). The layer never
// removes another manager's fields, and the error scopes recovery to
// this cluster: an unscoped kubectl delete follows the ambient
// KUBECONFIG, which with several clusters under one prefix can remove
// a healthy cluster's registration.
func ensureRegistrationConverged(ctx context.Context, cs kubernetes.Interface, env layers.Env, s settings, readBudget time.Duration) error {
	readCtx, cancel := context.WithTimeout(ctx, readBudget)
	defer cancel()
	mwc, err := cs.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(readCtx, webhookConfig, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("reading back the %s MutatingWebhookConfiguration the apply just wrote: %w", webhookConfig, err)
	}
	drift := registrationDriftProblems(mwc, s)
	if len(drift) == 0 {
		return nil
	}
	return fmt.Errorf(
		"the stored %s MutatingWebhookConfiguration on cluster %s is not the registration the layer applies: %s — "+
			"server-side apply preserves the fields another field manager owns, and the layer never removes fields it does not own; "+
			"to recover, remove the foreign fields or delete the registration through this cluster's kubeconfig — kubectl --kubeconfig %s delete mutatingwebhookconfiguration %s — "+
			"never through the ambient KUBECONFIG, which can point at another cluster under the same prefix and would delete the wrong registration — "+
			"then re-run create, which re-creates it in the layer's shape",
		webhookConfig, env.ClusterName, strings.Join(drift, "; "), shell.Quote(env.KubeconfigPath), webhookConfig)
}

// ensureSecret converges the webhook's TLS secret, returning its
// effective data — kept or freshly written. A secret that parses,
// matches its key, chains to its CA, and is outside the renewal margin
// is kept as-is; anything else is regenerated, and the deployment
// template's new fingerprint rolls the pods.
func ensureSecret(ctx context.Context, log *slog.Logger, cs kubernetes.Interface) (data map[string][]byte, err error) {
	secrets := cs.CoreV1().Secrets(webhookNamespace)
	existing, getErr := secrets.Get(ctx, webhookSecret, metav1.GetOptions{})
	if getErr != nil && !apierrors.IsNotFound(getErr) {
		return nil, fmt.Errorf("reading the %s/%s secret: %w", webhookNamespace, webhookSecret, getErr)
	}
	if getErr == nil {
		if validationErr := validateSecretData(existing.Data, time.Now()); validationErr != nil {
			log.Info("regenerating the webhook TLS secret", "reason", validationErr.Error())
		} else {
			return existing.Data, nil
		}
	}

	material, err := generateTLS(time.Now())
	if err != nil {
		return nil, fmt.Errorf("generating the webhook's TLS material: %w", err)
	}
	secret := &corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Name: webhookSecret, Namespace: webhookNamespace},
		Type:       corev1.SecretTypeTLS,
		Data: map[string][]byte{
			secretCAKey:             material.caCertPEM,
			corev1.TLSCertKey:       material.tlsCertPEM,
			corev1.TLSPrivateKeyKey: material.tlsKeyPEM,
		},
	}
	if getErr == nil {
		secret.ResourceVersion = existing.ResourceVersion
		if _, err := secrets.Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
			return nil, fmt.Errorf("updating the %s/%s secret: %w", webhookNamespace, webhookSecret, err)
		}
	} else {
		if _, err := secrets.Create(ctx, secret, metav1.CreateOptions{}); err != nil {
			return nil, fmt.Errorf("creating the %s/%s secret: %w", webhookNamespace, webhookSecret, err)
		}
	}
	return secret.Data, nil
}

// Verify checks the layer's postconditions: the Deployment Available,
// the secret usable, the registration exactly the layer's shape, and
// — the live proof — a probe pod mutated with the configured UID and
// Running in each watched namespace. The probe pod is Verify's one
// transient mutation; with a cluster instance binding, the check
// refuses to run it against any other instance.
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
	// Same one-load rule as Apply: a kubeconfig rewritten between two
	// loads cannot split the check's reads from its probe's POST.
	cfg, err := kube.RESTConfig(env.KubeconfigPath)
	if err != nil {
		return fmt.Errorf("loading the kubeconfig: %w", err)
	}
	client, err := kube.NewNoRedirectClientFromConfig(cfg)
	if err != nil {
		return fmt.Errorf("building Kubernetes clients: %w", err)
	}
	readCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	// The mutating part of this check is bound to the cluster instance
	// the embedding validated: a kubeconfig replaced after that check
	// would turn every probe pod into a mutation of an unverified
	// cluster. The identity is read through the same one loaded config,
	// so the binding and the probe cannot disagree about which cluster
	// they describe.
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
	image := ""
	templateFingerprint := ""
	deployment, err := client.Clientset.AppsV1().Deployments(webhookNamespace).Get(readCtx, webhookDeployment, metav1.GetOptions{})
	if err != nil {
		problems = append(problems, fmt.Sprintf("reading the %s/%s Deployment: %v (was the %s layer applied?)", webhookNamespace, webhookDeployment, err, Name))
	} else if available, why := kube.DeploymentAvailable(deployment); !available {
		problems = append(problems, fmt.Sprintf("the %s/%s Deployment is not Available: %s", webhookNamespace, webhookDeployment, why))
	} else if containers := deployment.Spec.Template.Spec.Containers; len(containers) == 0 {
		problems = append(problems, fmt.Sprintf("the %s/%s Deployment declares no containers", webhookNamespace, webhookDeployment))
	} else {
		image = containers[0].Image
		templateFingerprint = deployment.Spec.Template.Annotations[tlsFingerprintAnnotation]
	}

	var secretCA []byte
	var secretData map[string][]byte
	secret, err := client.Clientset.CoreV1().Secrets(webhookNamespace).Get(readCtx, webhookSecret, metav1.GetOptions{})
	switch {
	case err != nil:
		problems = append(problems, fmt.Sprintf("reading the %s/%s secret: %v (was the %s layer applied?)", webhookNamespace, webhookSecret, err, Name))
	default:
		if err := validateSecretData(secret.Data, time.Now()); err != nil {
			problems = append(problems, fmt.Sprintf("the %s/%s secret is not usable: %v", webhookNamespace, webhookSecret, err))
		} else {
			secretCA = secret.Data[secretCAKey]
			secretData = secret.Data
		}
	}

	// The registration must be exactly the layer's shape before
	// anything probes it: a drifted selector or matchCondition can
	// mutate or skip pods the probe in a watched namespace says
	// nothing about.
	registrationVerified := false
	mwc, err := client.Clientset.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(readCtx, webhookConfig, metav1.GetOptions{})
	switch {
	case err != nil:
		problems = append(problems, fmt.Sprintf("reading the %s MutatingWebhookConfiguration: %v (was the %s layer applied?)", webhookConfig, err, Name))
	case len(mwc.Webhooks) == 0:
		problems = append(problems, fmt.Sprintf("the %s MutatingWebhookConfiguration carries no webhooks", webhookConfig))
	default:
		if secretCA != nil && string(mwc.Webhooks[0].ClientConfig.CABundle) != string(secretCA) {
			problems = append(problems, fmt.Sprintf("the %s MutatingWebhookConfiguration's caBundle does not match the %s secret's CA: the apiserver would not trust the certificate the webhook serves", webhookConfig, webhookSecret))
		}
		if drift := registrationDriftProblems(mwc, s); len(drift) > 0 {
			problems = append(problems, drift...)
		} else {
			registrationVerified = true
		}
	}

	// A mismatch means the pods were rolled from a template whose
	// secret material the configuration no longer trusts — the
	// interrupted-rollout state.
	if secretData != nil && image != "" && templateFingerprint != tlsFingerprint(secretData) {
		problems = append(problems, fmt.Sprintf("the %s/%s pod template carries TLS fingerprint %q, want the %s secret's %q: the webhook may be serving material the configuration no longer trusts (re-run create to roll it)", webhookNamespace, webhookDeployment, templateFingerprint, webhookSecret, tlsFingerprint(secretData)))
	}

	switch {
	case image == "":
		if len(problems) > 0 {
			// Probing without its image would only add a less
			// specific failure.
			problems = append(problems, "the admission probe did not run: no webhook image to probe with")
		}
	case !registrationVerified:
		problems = append(problems, "the admission probe did not run: the MutatingWebhookConfiguration was not verified to match the layer's configuration, and a probe that passes in the watched namespaces proves nothing about what else a drifted registration mutates")
	default:
		for _, ns := range s.WatchedNamespaces {
			if err := runProbe(ctx, client.Clientset, s.RunAsUser, image, ns, budget); err != nil {
				problems = append(problems, err.Error())
			}
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("%d scc-admission check(s) failed: %s (was the %s layer applied?)", len(problems), strings.Join(problems, "; "), Name)
	}
	return nil
}
