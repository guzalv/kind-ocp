package serviceca

// The layer's Verify: the read-only postconditions (both Deployments
// Available with their rollout complete and at least one available
// replica each, on the pinned image, the ClusterOperator's explicit
// verdict, the published CA bundle a valid in-window CA) and the live
// annotation-contract proof — a fixture namespace this check creates,
// proves the two annotation halves in, and removes, with a leftover
// sweep for the runs that were interrupted before they could. The
// probe is Verify's one transient mutation; everything it leaves is
// deleted within the check, and a cleanup failure is an error, never
// a PASS.

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/stackrox/kind-ocp/internal/kube"
	"github.com/stackrox/kind-ocp/layers"
)

// Wait budgets for Verify. Fixed constants, not settings (AC-3.1).
const (
	// readTimeout bounds Verify's read-only checks.
	readTimeout = 2 * time.Minute

	// probeTimeout bounds the contract probe: the fixture namespace
	// create, the secret-mint and bundle-inject waits, and the
	// leftover sweep before them.
	probeTimeout = 5 * time.Minute

	// cleanupTimeout bounds the fixture namespace's removal wait —
	// the proof that the check left no state behind.
	cleanupTimeout = 2 * time.Minute
)

// The fixture's names, all inside the token-named namespace the check
// creates and removes. The Service and ConfigMap names are fixed; the
// namespace name carries the run's token, so no two runs share state
// and a crashed run cannot wedge the next one.
const (
	probeLabelKey  = "service-ca.kind-ocp.io/verify"
	probeService   = "verify"
	probeSecret    = "verify-serving-cert"
	probeConfigMap = "verify-cabundle"
	probeBundleKey = "service-ca.crt"
	probePrefix    = "service-ca-verify-"
)

// Verify checks the layer's postconditions and mutates nothing that
// outlives the check: both Deployments Available with their rollout
// complete and at least one available replica each, on exactly the
// effective image — the override where one is configured, the
// compiled pin otherwise — the ClusterOperator reporting Available=True
// and Degraded=False
// (explicitly — an absent or Unknown Degraded is not health), the
// published CA bundle a parseable CA inside its validity window, and
// the annotation contract proven live — an annotated Service's minted
// secret cryptographically chaining to the published CA, an annotated
// ConfigMap's injected bundle anchoring it — in a fixture namespace
// the check removes before returning. With a cluster instance
// binding, the probe refuses to run against any other instance.
func (l Layer) Verify(ctx context.Context, env layers.Env) error {
	return l.verify(ctx, env, readTimeout)
}

// verify is Verify with an explicit read budget, so the bounded-read
// regression test can drive it short.
func (l Layer) verify(ctx context.Context, env layers.Env, readBudget time.Duration) error {
	// The effective image comes from the same settings Apply decoded
	// (both Envs carry the resolved config), so Verify asserts what
	// the create ran — an overridden cluster verified without its
	// override fails naming the drift.
	s, err := decodeSettings(env)
	if err != nil {
		return err
	}
	client, err := kube.NewClient(env.KubeconfigPath)
	if err != nil {
		return fmt.Errorf("building Kubernetes clients: %w", err)
	}
	readCtx, cancel := context.WithTimeout(ctx, readBudget)
	defer cancel()

	var problems []string
	add := func(problem string) {
		if problem != "" {
			problems = append(problems, problem)
		}
	}
	add(checkDeployment(readCtx, client, OperatorNamespace, OperatorDeployment, "service-ca-operator", s.Images.Operator))
	add(checkDeployment(readCtx, client, OperandNamespace, OperandDeployment, "service-ca-controller", s.Images.Operator))
	add(checkClusterOperator(readCtx, client))
	caPEM, caProblem := checkPublishedCA(readCtx, client)
	add(caProblem)

	// The mutating part of this check is bound to the cluster instance
	// the embedding validated, exactly as in scc-admission and
	// route-shim: a kubeconfig replaced after that check would turn
	// the probe into a mutation of an unverified cluster.
	if env.ClusterInstanceID != "" {
		live, err := kube.ClusterInstanceID(readCtx, client.Clientset)
		if err != nil {
			return fmt.Errorf("binding the check to the cluster instance: %w", err)
		}
		if live != env.ClusterInstanceID {
			return fmt.Errorf("the kubeconfig points at cluster instance %s, but this check was bound to %s: the cluster was replaced while it was being verified — delete and re-create, then verify again", live, env.ClusterInstanceID)
		}
	}

	if len(problems) > 0 {
		problems = append(problems, "the annotation-contract probe did not run: the read-only checks above must pass first, and a probe that passes says nothing about a setup whose health was not verified")
	} else if err := runContractProbe(ctx, client, caPEM, probeTimeout); err != nil {
		problems = append(problems, err.Error())
	}
	if len(problems) > 0 {
		return fmt.Errorf("%d service-ca check(s) failed: %s (was the %s layer applied?)", len(problems), strings.Join(problems, "; "), Name)
	}
	return nil
}

// checkDeployment reads one of the layer's Deployments and returns ""
// when it is Available, its current generation's rollout complete, at
// least one of its replicas available, and its named container running
// exactly the effective image, or the failure named. Rollout
// completion is part of the image check's evidence: mid-rollout the
// Available condition is carried by the old template's replicas, so a
// Deployment whose spec carries the pin can report Available while the
// previous image still serves — only a completed rollout makes the
// image-reference check a statement about what runs. The positive
// available-replica count is a gate of its own because a Deployment
// scaled to zero reports both a completed rollout and Available (zero
// available satisfies zero desired — the deployment controller writes
// MinimumReplicasAvailable at 0 ≥ 0) — valid Kubernetes, but not a
// running service-ca, so it is refused, not probed. The image check is
// the drift gate: the probe and every consumer trust what runs, and a
// Deployment running a different reference than this configuration
// pins is refused, not probed.
func checkDeployment(ctx context.Context, client *kube.Client, namespace, name, containerName, wantImage string) string {
	ref := namespace + "/" + name
	d, err := client.Clientset.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fmt.Sprintf("reading the %s Deployment: %v", ref, err)
	}
	if available, why := kube.DeploymentAvailable(d); !available {
		return fmt.Sprintf("the %s Deployment is not Available: %s", ref, why)
	}
	if rolledOut, why := kube.DeploymentRolledOut(d); !rolledOut {
		return fmt.Sprintf("the %s Deployment's rollout is not complete: %s", ref, why)
	}
	if d.Status.AvailableReplicas <= 0 {
		return fmt.Sprintf("the %s Deployment has no available replicas", ref)
	}
	for i := range d.Spec.Template.Spec.Containers {
		c := &d.Spec.Template.Spec.Containers[i]
		if c.Name != containerName {
			continue
		}
		if c.Image != wantImage {
			return fmt.Sprintf("the %s Deployment's %s container image is %q, want exactly %q — the effective image this configuration pins (the compiled default, or its images.operator override); a drifted reference is refused, not probed", ref, containerName, c.Image, wantImage)
		}
		return ""
	}
	return fmt.Sprintf("the %s Deployment declares no container named %q", ref, containerName)
}

// checkClusterOperator reads the ClusterOperator's conditions and
// returns "" when the operator's own verdict is Available=True with
// Degraded=False explicitly, or the failure named.
func checkClusterOperator(ctx context.Context, client *kube.Client) string {
	conditions, err := readClusterOperatorConditions(ctx, client)
	if err != nil {
		return fmt.Sprintf("reading the ClusterOperator %s: %v", ClusterOperatorName, err)
	}
	if why := clusterOperatorHealth(conditions); why != "" {
		return fmt.Sprintf("the ClusterOperator %s: %s", ClusterOperatorName, why)
	}
	return ""
}

// checkPublishedCA reads the CA bundle the operator publishes and
// returns its bytes with "" when every certificate in it is a CA
// inside its validity window, or "" bytes with the failure named.
func checkPublishedCA(ctx context.Context, client *kube.Client) ([]byte, string) {
	cm, err := client.Clientset.CoreV1().ConfigMaps(OperandNamespace).Get(ctx, SigningCABundleConfigMap, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Sprintf("reading the published CA bundle (%s/%s): %v", OperandNamespace, SigningCABundleConfigMap, err)
	}
	caPEM := []byte(cm.Data[SigningCABundleKey])
	if len(caPEM) == 0 {
		return nil, fmt.Sprintf("the published CA bundle %s/%s carries no %q data", OperandNamespace, SigningCABundleConfigMap, SigningCABundleKey)
	}
	certs, err := parseCerts(caPEM, "the published CA bundle")
	if err != nil {
		return nil, err.Error()
	}
	now := time.Now()
	for _, cert := range certs {
		if !cert.IsCA || !cert.BasicConstraintsValid {
			return nil, fmt.Sprintf("the published CA bundle carries a certificate that is not a CA (subject %s) — the signer the operand mints sets IsCA; a bundle without it is not the bundle this layer proves", cert.Subject.String())
		}
		if now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
			return nil, fmt.Sprintf("the published CA bundle carries a CA outside its validity window (subject %s, valid %s to %s)", cert.Subject.String(), cert.NotBefore, cert.NotAfter)
		}
	}
	return caPEM, ""
}

// newProbeToken mints one run's token: the label value that marks the
// fixture namespace this run owns, and the suffix its name derives. A
// var so the tests can pin a known token and plant namespaces at the
// probe's names.
var newProbeToken = probeToken

// probeToken returns eight lowercase hex characters — four random
// bytes hex-encoded, with a clock-derived fallback (crypto/rand does
// not fail on the platforms kind-ocp runs on).
func probeToken() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%08x", time.Now().UnixNano()&0xffffffff)
	}
	return fmt.Sprintf("%x", b)
}

// probeNamespaceName returns the fixture namespace's name for one
// run's token.
func probeNamespaceName(token string) string { return probePrefix + token }

// validProbeToken reports whether token is a shape probeToken can
// mint: exactly eight lowercase hex characters. A label value no run
// could have minted keeps its namespace out of the sweep even at the
// reserved name.
func validProbeToken(token string) bool {
	if len(token) != 8 {
		return false
	}
	for i := 0; i < len(token); i++ {
		if c := token[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// runContractProbe proves the annotation contract live from a fixture
// namespace this run creates: the annotated Service's named secret
// with a certificate chaining to the published CA, and the annotated
// ConfigMap's injected CA bundle anchoring it. The namespace is
// removed before the probe returns — a failure at any step still
// cleans up, and a cleanup failure fails the probe alongside the
// probe's own failure.
func runContractProbe(ctx context.Context, client *kube.Client, caPEM []byte, budget time.Duration) error {
	probeCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	// Leftovers from an interrupted run carry the probe label; they
	// go before anything is created, so a crashed check cannot wedge
	// the next one — but only the ones no live run can still own.
	if err := cleanLeftoverNamespaces(probeCtx, client, budget); err != nil {
		return fmt.Errorf("the annotation-contract probe: %w", err)
	}

	token := newProbeToken()
	namespace := probeNamespaceName(token)
	created, err := client.Clientset.CoreV1().Namespaces().Create(probeCtx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: namespace, Labels: map[string]string{probeLabelKey: token}},
	}, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("the annotation-contract probe: creating the %s fixture namespace: %w", namespace, err)
	}
	// The create-returned UID is the cleanup's whole authority: the
	// delete goes out under it as a precondition, so a name reused by
	// anyone else between the create and the delete is never removed
	// here.
	cleanup := func() error {
		return deleteNamespaceAndWait(ctx, client, namespace, created.UID)
	}

	if err := proveContractIn(probeCtx, client, namespace, caPEM); err != nil {
		if cleanupErr := cleanup(); cleanupErr != nil {
			return fmt.Errorf("the annotation-contract probe: %v; the %s fixture namespace also failed to clean up: %v", err, namespace, cleanupErr)
		}
		return fmt.Errorf("the annotation-contract probe: %w", err)
	}
	if err := cleanup(); err != nil {
		return fmt.Errorf("the annotation-contract probe: %w", err)
	}
	return nil
}

// proveContractIn drives the two annotation halves in one fixture
// namespace: the annotated Service and ConfigMap, the minted secret
// verified against the published CA, and the injected bundle verified
// as that CA and as the anchor of the minted certificate.
func proveContractIn(ctx context.Context, client *kube.Client, namespace string, caPEM []byte) error {
	if _, err := client.Clientset.CoreV1().Services(namespace).Create(ctx, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:        probeService,
			Namespace:   namespace,
			Annotations: map[string]string{servingCertSecretAnnotation: probeSecret},
		},
		Spec: corev1.ServiceSpec{
			Ports:    []corev1.ServicePort{{Name: "https", Port: 443, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(8443)}},
			Selector: map[string]string{"app": probeService},
		},
	}, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("applying the fixture Service: %w", err)
	}
	if _, err := client.Clientset.CoreV1().ConfigMaps(namespace).Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:        probeConfigMap,
			Namespace:   namespace,
			Annotations: map[string]string{cabundleInjectionAnnotation: "true"},
		},
		Data: map[string]string{"placeholder": ""},
	}, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("applying the fixture ConfigMap: %w", err)
	}

	crt, key, err := waitForServingSecret(ctx, client, namespace)
	if err != nil {
		return err
	}
	if err := verifyServingSecret(crt, key, caPEM, probeService, namespace); err != nil {
		return fmt.Errorf("the serving-cert secret the service-ca produced failed verification: %w", err)
	}
	injected, err := waitForInjectedBundle(ctx, client, namespace)
	if err != nil {
		return err
	}
	if err := verifyInjectedBundle(injected, caPEM, crt, probeService, namespace); err != nil {
		return fmt.Errorf("the CA bundle the service-ca injected failed verification: %w", err)
	}
	return nil
}

// waitForServingSecret waits until the annotated Service's named
// secret exists with both TLS keys, and returns their bytes.
func waitForServingSecret(ctx context.Context, client *kube.Client, namespace string) (crt, key []byte, err error) {
	err = kube.WaitForCondition(ctx, probeTimeout,
		fmt.Sprintf("the %s secret to be minted", probeSecret),
		fmt.Sprintf("the %s secret was not minted", probeSecret),
		func(ctx context.Context) (bool, string) {
			secret, err := client.Clientset.CoreV1().Secrets(namespace).Get(ctx, probeSecret, metav1.GetOptions{})
			if err != nil {
				return false, err.Error()
			}
			crt = secret.Data[corev1.TLSCertKey]
			key = secret.Data[corev1.TLSPrivateKeyKey]
			if len(crt) == 0 || len(key) == 0 {
				return false, "the secret exists but carries no tls.crt/tls.key pair yet"
			}
			return true, ""
		})
	return crt, key, err
}

// waitForInjectedBundle waits until the annotated ConfigMap carries
// the service-ca.crt key, and returns its bytes.
func waitForInjectedBundle(ctx context.Context, client *kube.Client, namespace string) ([]byte, error) {
	var injected []byte
	err := kube.WaitForCondition(ctx, probeTimeout,
		fmt.Sprintf("the %s ConfigMap to get its CA bundle injected", probeConfigMap),
		fmt.Sprintf("the %s ConfigMap got no CA bundle injected", probeConfigMap),
		func(ctx context.Context) (bool, string) {
			cm, err := client.Clientset.CoreV1().ConfigMaps(namespace).Get(ctx, probeConfigMap, metav1.GetOptions{})
			if err != nil {
				return false, err.Error()
			}
			injected = []byte(cm.Data[probeBundleKey])
			if len(injected) == 0 {
				return false, "no " + probeBundleKey + " key yet: the injector has not reconciled the ConfigMap"
			}
			return true, ""
		})
	return injected, err
}

// deleteNamespaceAndWait removes the fixture namespace under the UID
// its create returned and waits until that instance no longer serves
// under the name — a DELETE call's return is a request, not a result,
// and the proof the check left no state behind is a read. Both steps
// run under a fresh deadline of their own, detached from the caller's
// cancellation: the cleanup's whole point is that a caller whose
// budget expired or who canceled after the create succeeded must not
// strand the fixture namespace — the age-gated sweep would recover it
// only at some later run. Bounded, not unbounded: its own
// cleanupTimeout deadline still applies, and the delete keeps the UID
// precondition.
func deleteNamespaceAndWait(ctx context.Context, client *kube.Client, namespace string, uid types.UID) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if err := deleteNamespace(cleanupCtx, client, namespace, uid); err != nil {
		return fmt.Errorf("cleaning up the %s fixture namespace: %w", namespace, err)
	}
	if _, err := kube.WaitForUIDGone(cleanupCtx, func(ctx context.Context) (metav1.Object, error) {
		return client.Clientset.CoreV1().Namespaces().Get(ctx, namespace, metav1.GetOptions{})
	}, uid, cleanupTimeout); err != nil {
		return fmt.Errorf("cleaning up the %s fixture namespace: %w", namespace, err)
	}
	return nil
}

// deleteNamespace issues one UID-preconditioned namespace delete.
// NotFound is success (the namespace is gone); a Conflict means the
// name no longer serves the UID this run created — never removed
// here, and the caller names it.
func deleteNamespace(ctx context.Context, client *kube.Client, namespace string, uid types.UID) error {
	err := client.Clientset.CoreV1().Namespaces().Delete(ctx, namespace, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &uid},
	})
	if err == nil || apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// cleanLeftoverNamespaces removes the fixture namespaces of runs that
// were interrupted before their cleanup: the sweep takes a namespace
// only when all of these hold —
//
//   - it carries the probe label, whose value is a well-formed token
//     (eight lowercase hex characters, the only shapes probeToken
//     mints);
//   - its name is the reserved name its own label value derives,
//     probeNamespaceName(token) — the label alone is not ownership,
//     any workload may carry it;
//   - it is older than one run's whole possible lifetime, so it
//     belongs to a run that crashed or was interrupted, never to a
//     concurrent one, whose namespace is fresh;
//   - its delete carries the UID the listing read, so a name reused
//     between the list and the delete is never removed here.
//
// The sweep is bounded by the caller's budget and stopped by its
// cancellation.
func cleanLeftoverNamespaces(ctx context.Context, client *kube.Client, budget time.Duration) error {
	staleBefore := time.Now().Add(-(max(budget, probeTimeout) + cleanupTimeout))
	list, err := client.Clientset.CoreV1().Namespaces().List(ctx, metav1.ListOptions{LabelSelector: probeLabelKey})
	if err != nil {
		return fmt.Errorf("listing the check's leftover namespaces: %w", err)
	}
	for i := range list.Items {
		ns := &list.Items[i]
		if !leftoverNamespace(&ns.ObjectMeta, staleBefore) {
			continue
		}
		if err := deleteNamespace(ctx, client, ns.Name, ns.UID); err != nil {
			if apierrors.IsConflict(err) {
				// The name no longer serves the UID the listing read;
				// not this sweep's to take.
				continue
			}
			return fmt.Errorf("removing the leftover %s fixture namespace: %w", ns.Name, err)
		}
	}
	return nil
}

// leftoverNamespace reports whether one listed namespace is the
// sweep's to take: aged past any live run's whole possible lifetime,
// and sitting at the reserved name its own label token derives.
func leftoverNamespace(meta metav1.Object, staleBefore time.Time) bool {
	created := meta.GetCreationTimestamp()
	if created.IsZero() || !created.Time.Before(staleBefore) {
		return false
	}
	token := meta.GetLabels()[probeLabelKey]
	if !validProbeToken(token) {
		return false
	}
	return meta.GetName() == probeNamespaceName(token)
}
