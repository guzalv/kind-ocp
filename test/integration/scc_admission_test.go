//go:build integration

package integration

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/guzalv/kind-ocp/config"
	"github.com/guzalv/kind-ocp/internal/kube"
	"github.com/guzalv/kind-ocp/internal/layers/sccadmission"
	"github.com/guzalv/kind-ocp/kindocp"
)

// The GVRs and names this test reads directly, independently of the
// layer's own checks.
const (
	sccWebhookNamespace = "scc-admission"
	sccWatchedNamespace = "scc-probe"
	sccNameLabel        = "kubernetes.io/metadata.name"
)

// sccDefaultWatchedNamespaces pins the layer's default watched list
// under this test's service-ca-free composition: the neutral probe
// namespace alone. The service-ca layer's operand namespace is
// appended only when the composition includes that layer, so this
// SCC-only profile must not gain it. The layer keeps its default
// unexported, so a change there must be mirrored here.
var sccDefaultWatchedNamespaces = []string{sccWatchedNamespace}

// TestCreateWithSCCAdmissionLayer exercises the scc-admission layer
// end to end on a real Docker daemon: create with the scc-admission
// profile (the layer has no hard dependencies, so it runs alone),
// verify passes, and the layer's postconditions hold independently of
// its own Verify — the MutatingWebhookConfiguration scoped by
// namespaceSelector with a caBundle matching the secret's CA, the
// deployment's pod template carrying the secret's TLS fingerprint,
// and the probe live: a pod in a watched namespace comes back mutated
// and reaches Running, while the same pod in an unwatched namespace
// is admitted untouched. A re-run of create reconciles with the TLS
// secret kept, and switching watchedNamespaces re-scopes the webhook:
// only the new namespace is mutated, the retired configuration's
// verify FAILs naming the unmutated probe, and the next create with
// it converges the scope back. A matchCondition planted by a separate
// field manager survives the layer's server-side apply, and the next
// create fails on the stored registration's shape, naming the drift
// and the recovery, which converges.
func TestCreateWithSCCAdmissionLayer(t *testing.T) {
	requireDocker(t)
	requireCleanDaemon(t)
	ctx := context.Background()
	prefix := randomPrefix(t)
	cluster := prefix + "-1"
	stateRoot := filepath.Join(t.TempDir(), "state")

	sccAdmissionLayers := []string{sccadmission.Name}
	tweak := func(cfg *config.Config) {
		cfg.Profiles = map[string]config.Profile{"scc-admission-only": {Layers: sccAdmissionLayers}}
		cfg.Profile = "scc-admission-only"
	}
	client, _ := testClientAt(t, prefix, stateRoot, tweak, nil)
	if _, err := client.Delete(ctx); err != nil {
		t.Fatalf("pre-clean delete: %v", err)
	}
	t.Cleanup(func() { _, _ = client.Delete(ctx, kindocp.DeleteOptions{Recover: true}) })

	// 1. Create with the layer applied: this run pays the docker
	// build of the webhook image and the image load into the node.
	records, err := client.Create(ctx)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if len(records) != 1 || records[0].Name != cluster {
		t.Fatalf("records = %+v, want one record for %s", records, cluster)
	}
	if records[0].Status != kindocp.RecordStatusComplete {
		t.Fatalf("record status = %s, want complete", records[0].Status)
	}
	if !slices.Equal(records[0].Layers, sccAdmissionLayers) {
		t.Fatalf("record layers = %v, want %v", records[0].Layers, sccAdmissionLayers)
	}

	results, err := client.Verify(ctx, nil)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	requireAllPassAndLayerChecks(t, results, sccAdmissionLayers, "after create")

	kcPath, err := client.Kubeconfig(ctx, cluster)
	if err != nil {
		t.Fatalf("kubeconfig: %v", err)
	}
	kubeClient, err := kube.NewClient(kcPath)
	if err != nil {
		t.Fatalf("building kube client: %v", err)
	}
	cs := kubeClient.Clientset

	mwc, err := cs.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(ctx, sccadmission.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the MutatingWebhookConfiguration: %v", err)
	}
	if len(mwc.Webhooks) != 1 {
		t.Fatalf("the configuration carries %d webhooks, want one", len(mwc.Webhooks))
	}
	webhook := mwc.Webhooks[0]
	if webhook.FailurePolicy == nil || *webhook.FailurePolicy != "Ignore" {
		t.Errorf("failurePolicy = %v, want Ignore (the documented trade-off)", webhook.FailurePolicy)
	}
	// The scope is the built-in name label matched against the
	// configured list — not a label the layer leaves behind on
	// namespaces that leave the list.
	selector := webhook.NamespaceSelector
	if selector == nil || len(selector.MatchLabels) != 0 || len(selector.MatchExpressions) != 1 {
		t.Fatalf("namespaceSelector = %+v, want one match expression and no match labels", selector)
	}
	expr := selector.MatchExpressions[0]
	if expr.Key != sccNameLabel || expr.Operator != "In" || !slices.Equal(expr.Values, sccDefaultWatchedNamespaces) {
		t.Errorf("match expression = %s %s %v, want the built-in name label matched with In against the default %v", expr.Key, expr.Operator, expr.Values, sccDefaultWatchedNamespaces)
	}
	secret, err := cs.CoreV1().Secrets(sccWebhookNamespace).Get(ctx, "scc-admission-tls", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the TLS secret: %v", err)
	}
	if string(webhook.ClientConfig.CABundle) != string(secret.Data["ca.crt"]) {
		t.Error("the caBundle does not match the secret's CA: the apiserver would not trust the webhook's certificate")
	}
	if _, err := cs.CoreV1().Namespaces().Get(ctx, sccWatchedNamespace, metav1.GetOptions{}); err != nil {
		t.Fatalf("reading the watched namespace: %v", err)
	}
	// The composition carries no service-ca layer, so the operand's
	// namespace must not have been gained: neither watched nor
	// created.
	if _, err := cs.CoreV1().Namespaces().Get(ctx, "openshift-service-ca", metav1.GetOptions{}); err == nil {
		t.Error("the openshift-service-ca namespace exists though the composition carries no service-ca layer: the automatic append leaked into a service-ca-free profile")
	} else if !apierrors.IsNotFound(err) {
		t.Fatalf("reading the openshift-service-ca namespace: %v", err)
	}
	deployment, err := cs.AppsV1().Deployments(sccWebhookNamespace).Get(ctx, "scc-admission-webhook", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the webhook deployment: %v", err)
	}
	if available, why := kube.DeploymentAvailable(deployment); !available {
		t.Errorf("the webhook deployment is not Available: %s", why)
	}
	webhookImage := deployment.Spec.Template.Spec.Containers[0].Image
	if !strings.Contains(webhookImage, "localhost/kind-ocp/scc-admission:sha256-") {
		t.Errorf("webhook image = %q, want the locally built, content-hashed reference", webhookImage)
	}
	if deployment.Spec.Template.Spec.Containers[0].ImagePullPolicy != corev1.PullNever {
		t.Errorf("imagePullPolicy = %q, want Never (the image exists only on the node)", deployment.Spec.Template.Spec.Containers[0].ImagePullPolicy)
	}
	// The pod template carries the fingerprint of the secret's TLS
	// material — computed here independently of the layer — so the
	// pods the Deployment rolls serve exactly what the configuration
	// trusts.
	h := sha256.New()
	for _, key := range []string{"ca.crt", "tls.crt", "tls.key"} {
		_, _ = h.Write([]byte(key))
		_, _ = h.Write(secret.Data[key])
	}
	if got := deployment.Spec.Template.Annotations["scc-admission.kind-ocp.io/tls-sha256"]; got != hex.EncodeToString(h.Sum(nil)) {
		t.Errorf("pod template TLS fingerprint = %q, want the secret's %q", got, hex.EncodeToString(h.Sum(nil)))
	}

	// The plan's verify check, driven independently of the layer: the
	// probe pod in the watched namespace is admitted mutated and runs.
	runAsNonRoot := true
	probe := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "it-scc-probe-watched", Labels: map[string]string{"app": "it-scc-probe"}},
		Spec: corev1.PodSpec{
			SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: &runAsNonRoot},
			RestartPolicy:   corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name:            "probe",
				Image:           webhookImage,
				ImagePullPolicy: corev1.PullNever,
				Args:            []string{"probe"},
			}},
		},
	}
	created, err := cs.CoreV1().Pods(sccWatchedNamespace).Create(ctx, probe, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("creating the probe pod in the watched namespace: %v", err)
	}
	defer func() {
		_ = cs.CoreV1().Pods(sccWatchedNamespace).Delete(context.Background(), probe.Name, metav1.DeleteOptions{})
	}()
	if uid := created.Spec.SecurityContext.RunAsUser; uid == nil || *uid != 1001 {
		t.Fatalf("the probe pod was admitted with runAsUser %v, want the webhook to have injected 1001", uid)
	}
	if err := kube.WaitForPodRunning(ctx, cs, sccWatchedNamespace, probe.Name, 2*time.Minute); err != nil {
		t.Fatalf("the probe pod in the watched namespace did not run: %v", err)
	}
	live, err := cs.CoreV1().Pods(sccWatchedNamespace).Get(ctx, probe.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sc := live.Spec.SecurityContext
	if sc == nil || sc.RunAsUser == nil || *sc.RunAsUser != 1001 ||
		sc.RunAsGroup == nil || *sc.RunAsGroup != 1001 || sc.FSGroup == nil || *sc.FSGroup != 1001 {
		t.Errorf("the running probe carries securityContext %+v, want runAsUser, runAsGroup, and fsGroup all 1001", sc)
	}

	// The same pod shape outside the watched namespaces is admitted
	// untouched: the webhook is scoped by the namespaceSelector, not
	// cluster-wide.
	unwatched := probe.DeepCopy()
	unwatched.Name = "it-scc-probe-unwatched"
	unwatchedCreated, err := cs.CoreV1().Pods("default").Create(ctx, unwatched, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("creating the probe pod in the default namespace: %v", err)
	}
	defer func() {
		_ = cs.CoreV1().Pods("default").Delete(context.Background(), unwatched.Name, metav1.DeleteOptions{})
	}()
	if uid := unwatchedCreated.Spec.SecurityContext.RunAsUser; uid != nil {
		t.Errorf("the pod in the default namespace was mutated to runAsUser %d; the webhook must be scoped to watched namespaces", *uid)
	}

	// 4. Re-running create reconciles: the TLS secret is kept (the
	// PoC's stale-certificate bug), and verify still passes.
	caBefore := string(secret.Data["ca.crt"])
	if _, err := client.Create(ctx); err != nil {
		t.Fatalf("reconcile create: %v", err)
	}
	kept, err := cs.CoreV1().Secrets(sccWebhookNamespace).Get(ctx, "scc-admission-tls", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("re-reading the TLS secret: %v", err)
	}
	if string(kept.Data["ca.crt"]) != caBefore {
		t.Error("the re-run replaced a still-valid TLS secret; it must be kept so the running webhook keeps serving what the configuration trusts")
	}
	results, err = client.Verify(ctx, nil)
	if err != nil {
		t.Fatalf("verify after reconcile: %v", err)
	}
	requireAllPassAndLayerChecks(t, results, sccAdmissionLayers, "after reconcile")

	// 5. The namespace-switch regression: changing watchedNamespaces
	// re-scopes the webhook to the new list. Only the new namespace is
	// mutated afterwards — the scope is the configuration, not a label
	// to go stale — and a verify run against the old configuration
	// FAILs naming the drifted scope, converging back on the next
	// create with it.
	const switchedNamespace = "it-scc-switched"
	var sccSettings struct {
		SCC yaml.Node `yaml:"scc-admission"`
	}
	if err := yaml.Unmarshal([]byte("scc-admission:\n  watchedNamespaces: ["+switchedNamespace+"]\n"), &sccSettings); err != nil {
		t.Fatal(err)
	}
	switchedClient, _ := testClientAt(t, prefix, stateRoot, func(cfg *config.Config) {
		cfg.Profiles = map[string]config.Profile{"scc-admission-only": {Layers: sccAdmissionLayers}}
		cfg.Profile = "scc-admission-only"
		cfg.Layers = map[string]yaml.Node{sccadmission.Name: sccSettings.SCC}
	}, nil)
	if _, err := switchedClient.Create(ctx); err != nil {
		t.Fatalf("create after the namespace switch: %v", err)
	}
	results, err = switchedClient.Verify(ctx, nil)
	if err != nil {
		t.Fatalf("verify after the namespace switch: %v", err)
	}
	requireAllPassAndLayerChecks(t, results, sccAdmissionLayers, "after the namespace switch")

	switchedMWC, err := cs.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(ctx, sccadmission.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	switchedExpr := switchedMWC.Webhooks[0].NamespaceSelector.MatchExpressions[0]
	if !slices.Equal(switchedExpr.Values, []string{switchedNamespace}) {
		t.Fatalf("namespaceSelector values after the switch = %v, want [%s]", switchedExpr.Values, switchedNamespace)
	}

	// Only the new namespace is mutated: a probe pod there is admitted
	// with the UID injected, while the same pod in the previously
	// watched namespace comes back unmutated (it cannot run on the
	// kubelet, so its create response is the check).
	switchedProbe := probe.DeepCopy()
	switchedProbe.Name = "it-scc-probe-switched"
	switchedCreated, err := cs.CoreV1().Pods(switchedNamespace).Create(ctx, switchedProbe, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("creating the probe pod in the switched namespace: %v", err)
	}
	defer func() {
		_ = cs.CoreV1().Pods(switchedNamespace).Delete(context.Background(), switchedProbe.Name, metav1.DeleteOptions{})
	}()
	if uid := switchedCreated.Spec.SecurityContext.RunAsUser; uid == nil || *uid != 1001 {
		t.Errorf("the probe pod in the switched namespace was admitted with runAsUser %v, want the injected 1001", uid)
	}
	oldProbe := probe.DeepCopy()
	oldProbe.Name = "it-scc-probe-retired"
	oldCreated, err := cs.CoreV1().Pods(sccWatchedNamespace).Create(ctx, oldProbe, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("creating the probe pod in the previously watched namespace: %v", err)
	}
	if uid := oldCreated.Spec.SecurityContext.RunAsUser; uid != nil {
		t.Errorf("the probe pod in the previously watched namespace was mutated to runAsUser %d; the scope must follow the configuration", *uid)
	}
	if err := cs.CoreV1().Pods(sccWatchedNamespace).Delete(ctx, oldProbe.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("deleting the unmutated probe pod: %v", err)
	}
	if _, err := cs.CoreV1().Namespaces().Get(ctx, sccWatchedNamespace, metav1.GetOptions{}); err != nil {
		t.Fatalf("the previously watched namespace was removed: %v (the layer must not delete namespaces)", err)
	}

	// A verify run against the retired configuration FAILs: the probe
	// is skipped and the drifted selector named instead, because
	// running it against a registration that does not match the
	// verified configuration would prove nothing.
	corruptResults, err := client.Verify(ctx, nil)
	if err != nil {
		t.Fatalf("verify with the retired configuration: %v", err)
	}
	var layerCheck *kindocp.CheckResult
	for i := range corruptResults {
		if corruptResults[i].Check == "layer:"+sccadmission.Name {
			layerCheck = &corruptResults[i]
		}
	}
	if layerCheck == nil || layerCheck.Status != kindocp.StatusFail {
		t.Fatalf("verify with the retired configuration = %+v, want a FAIL for layer:%s", corruptResults, sccadmission.Name)
	}
	// The layer renders the configured list with %v, so the pinned
	// default renders as "[scc-probe openshift-service-ca]".
	wantDefaultList := fmt.Sprintf("want exactly the configured watched namespaces %v", sccDefaultWatchedNamespaces)
	for _, want := range []string{
		"namespaceSelector selects [" + switchedNamespace + "]",
		wantDefaultList,
		"the admission probe did not run",
	} {
		if !strings.Contains(layerCheck.Detail, want) {
			t.Errorf("layer:%s FAIL detail = %q, want it to name the drifted scope (%q)", sccadmission.Name, layerCheck.Detail, want)
		}
	}

	if _, err := client.Create(ctx); err != nil {
		t.Fatalf("converge create after the switch back: %v", err)
	}
	results, err = client.Verify(ctx, nil)
	if err != nil {
		t.Fatalf("verify after the switch back: %v", err)
	}
	requireAllPassAndLayerChecks(t, results, sccAdmissionLayers, "after the switch back")

	// 6. The foreign-manager regression: a matchCondition another
	// field manager owns survives the layer's server-side apply, so a
	// create over it must fail on the stored registration's shape
	// instead of trusting the probe. The condition is harmless on
	// purpose (an expression of true narrows no admission): the probe
	// would still pass, which is exactly why the create cannot be
	// allowed to trust it. The failure names the drift and the
	// recovery, removes nothing itself, and the recovery converges.
	current, err := cs.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(ctx, sccadmission.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the MutatingWebhookConfiguration: %v", err)
	}
	foreign := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "admissionregistration.k8s.io/v1",
		"kind":       "MutatingWebhookConfiguration",
		"metadata":   map[string]any{"name": sccadmission.Name},
		"webhooks": []any{map[string]any{
			"name": current.Webhooks[0].Name,
			"matchConditions": []any{map[string]any{
				"name":       "foreign-manager-condition",
				"expression": "true",
			}},
		}},
	}}
	mwcGVR := schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "mutatingwebhookconfigurations"}
	if _, err := kubeClient.Dynamic.Resource(mwcGVR).Apply(ctx, foreign.GetName(), foreign, metav1.ApplyOptions{FieldManager: "kind-ocp-integration-foreign-manager"}); err != nil {
		t.Fatalf("planting the separately managed matchCondition: %v", err)
	}

	_, err = client.Create(ctx)
	if err == nil {
		t.Fatal("create succeeded over a registration another field manager had drifted, want the drift to fail it")
	}
	for _, want := range []string{
		"is not the registration the layer applies",
		"on cluster " + cluster,
		"matchConditions",
		"never removes fields it does not own",
		// The recovery is scoped: the delete runs through this
		// cluster's kubeconfig, never the ambient one (the exact-path
		// proof is the unit regression's).
		"kubectl --kubeconfig",
		"delete mutatingwebhookconfiguration " + sccadmission.Name,
		"re-run create",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("create = %v, want %q in the error", err, want)
		}
	}
	// A residue check, not the zero-probe proof: a probe that ran and
	// completed deletes its own pod, so an empty list is consistent
	// with a probe having run — the direct proof that no probe POST
	// was issued is the unit regression's call trace. What this
	// establishes is that the failure left nothing behind.
	probePods, err := cs.CoreV1().Pods(sccWatchedNamespace).List(ctx, metav1.ListOptions{LabelSelector: "app=kind-ocp-scc-admission-probe"})
	if err != nil {
		t.Fatalf("listing probe pods: %v", err)
	}
	if len(probePods.Items) != 0 {
		t.Errorf("probe pods left after the failed create = %d, want 0 (no residue; the zero-probe-POST proof is the unit call trace)", len(probePods.Items))
	}
	drifted, err := cs.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(ctx, sccadmission.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("re-reading the MutatingWebhookConfiguration: %v", err)
	}
	if n := len(drifted.Webhooks[0].MatchConditions); n != 1 {
		t.Errorf("matchConditions after the failed create = %d, want 1 (the layer must not remove fields another manager owns)", n)
	}

	if err := cs.AdmissionregistrationV1().MutatingWebhookConfigurations().Delete(ctx, sccadmission.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("deleting the drifted registration: %v", err)
	}
	if _, err := client.Create(ctx); err != nil {
		t.Fatalf("create after the recovery: %v", err)
	}
	results, err = client.Verify(ctx, nil)
	if err != nil {
		t.Fatalf("verify after the recovery: %v", err)
	}
	requireAllPassAndLayerChecks(t, results, sccAdmissionLayers, "after the foreign-manager recovery")
	recovered, err := cs.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(ctx, sccadmission.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the recovered MutatingWebhookConfiguration: %v", err)
	}
	if n := len(recovered.Webhooks[0].MatchConditions); n != 0 {
		t.Errorf("matchConditions after the recovery = %d, want 0 (the re-created registration carries only the layer's shape)", n)
	}
}

// TestCreateWithDuplicatedWatchedNamespaces pins the effective list's
// dedup on a real cluster: a watchedNamespaces override with
// non-adjacent repeats must converge to one selector entry per name
// (first-occurrence order), pass verify with the same duplicated
// configuration, and actually mutate a pod in a repeated namespace.
func TestCreateWithDuplicatedWatchedNamespaces(t *testing.T) {
	requireDocker(t)
	requireCleanDaemon(t)
	ctx := context.Background()
	prefix := randomPrefix(t)
	cluster := prefix + "-1"
	stateRoot := filepath.Join(t.TempDir(), "state")

	sccAdmissionLayers := []string{sccadmission.Name}
	var sccSettings struct {
		SCC yaml.Node `yaml:"scc-admission"`
	}
	// dup-a repeats around scc-probe, and scc-probe itself repeats:
	// non-adjacent repeats of a user namespace and of the default
	// probe namespace in one list.
	if err := yaml.Unmarshal([]byte("scc-admission:\n  watchedNamespaces: [dup-a, scc-probe, dup-a, dup-b, scc-probe]\n"), &sccSettings); err != nil {
		t.Fatal(err)
	}
	client, _ := testClientAt(t, prefix, stateRoot, func(cfg *config.Config) {
		cfg.Profiles = map[string]config.Profile{"scc-admission-only": {Layers: sccAdmissionLayers}}
		cfg.Profile = "scc-admission-only"
		cfg.Layers = map[string]yaml.Node{sccadmission.Name: sccSettings.SCC}
	}, nil)
	if _, err := client.Delete(ctx); err != nil {
		t.Fatalf("pre-clean delete: %v", err)
	}
	t.Cleanup(func() { _, _ = client.Delete(ctx, kindocp.DeleteOptions{Recover: true}) })

	if _, err := client.Create(ctx); err != nil {
		t.Fatalf("create with a duplicated watchedNamespaces override: %v", err)
	}
	results, err := client.Verify(ctx, nil)
	if err != nil {
		t.Fatalf("verify with the duplicated configuration: %v", err)
	}
	requireAllPassAndLayerChecks(t, results, sccAdmissionLayers, "with the duplicated configuration")

	kcPath, err := client.Kubeconfig(ctx, cluster)
	if err != nil {
		t.Fatalf("kubeconfig: %v", err)
	}
	kubeClient, err := kube.NewClient(kcPath)
	if err != nil {
		t.Fatalf("building kube client: %v", err)
	}
	cs := kubeClient.Clientset

	mwc, err := cs.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(ctx, sccadmission.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the MutatingWebhookConfiguration: %v", err)
	}
	expr := mwc.Webhooks[0].NamespaceSelector.MatchExpressions[0]
	want := []string{"dup-a", sccWatchedNamespace, "dup-b"}
	if !slices.Equal(expr.Values, want) {
		t.Errorf("selector Values = %v, want the repeats collapsed in order to %v", expr.Values, want)
	}
	for _, ns := range want {
		if _, err := cs.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{}); err != nil {
			t.Errorf("reading the watched namespace %s: %v", ns, err)
		}
	}

	// The repeated namespace is genuinely selected: a pod created
	// there comes back with the UID injected at admission.
	deployment, err := cs.AppsV1().Deployments(sccWebhookNamespace).Get(ctx, "scc-admission-webhook", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the webhook deployment: %v", err)
	}
	runAsNonRoot := true
	probe := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "it-scc-probe-dup", Labels: map[string]string{"app": "it-scc-probe"}},
		Spec: corev1.PodSpec{
			SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: &runAsNonRoot},
			RestartPolicy:   corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name:            "probe",
				Image:           deployment.Spec.Template.Spec.Containers[0].Image,
				ImagePullPolicy: corev1.PullNever,
				Args:            []string{"probe"},
			}},
		},
	}
	created, err := cs.CoreV1().Pods("dup-a").Create(ctx, probe, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("creating the probe pod in the repeated namespace: %v", err)
	}
	defer func() {
		_ = cs.CoreV1().Pods("dup-a").Delete(context.Background(), probe.Name, metav1.DeleteOptions{})
	}()
	if uid := created.Spec.SecurityContext.RunAsUser; uid == nil || *uid != 1001 {
		t.Errorf("the probe pod in the repeated namespace was admitted with runAsUser %v, want the injected 1001", uid)
	}
}
