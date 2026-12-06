package machineconfig

// The layer's authored-content unit suite: the pull-secret's
// create-only discipline (the security round's P2 — an existing
// populated secret is never overwritten, never silently adopted, and
// never quoted in a refusal) and the probe pool's shape.

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/guzalv/kind-ocp/internal/kube"
)

// pullSecretClient builds a fake clientset seeded with one optional
// pull-secret.
func pullSecretClient(t *testing.T, existing *corev1.Secret) (*kube.Client, *fake.Clientset) {
	t.Helper()
	cs := fake.NewSimpleClientset()
	if existing != nil {
		if err := cs.Tracker().Add(existing); err != nil {
			t.Fatalf("seeding the pull-secret: %v", err)
		}
	}
	return &kube.Client{Clientset: cs}, cs
}

// TestEnsurePullSecretCreatesTheFixtureWhenAbsent: the absent
// pull-secret becomes exactly the empty dockerconfigjson fixture.
func TestEnsurePullSecretCreatesTheFixtureWhenAbsent(t *testing.T) {
	client, cs := pullSecretClient(t, nil)
	if err := ensurePullSecret(context.Background(), client); err != nil {
		t.Fatalf("ensurePullSecret on an absent secret: %v", err)
	}
	created, err := cs.CoreV1().Secrets(userConfigNamespace).Get(context.Background(), pullSecretName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the created secret: %v", err)
	}
	if created.Type != corev1.SecretTypeDockerConfigJson {
		t.Errorf("the created secret's type is %s, want %s", created.Type, corev1.SecretTypeDockerConfigJson)
	}
	if string(created.Data[corev1.DockerConfigJsonKey]) != string(pullSecretFixture) {
		t.Errorf("the created secret's data is %q, want the fixture %q", created.Data[corev1.DockerConfigJsonKey], pullSecretFixture)
	}
}

// TestEnsurePullSecretAcceptsTheFixtureOnRetry: a re-run's own write
// is accepted unchanged — convergence, not a re-create.
func TestEnsurePullSecretAcceptsTheFixtureOnRetry(t *testing.T) {
	existing := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: userConfigNamespace, Name: pullSecretName, UID: "fixture-uid"},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: pullSecretFixture},
	}
	client, cs := pullSecretClient(t, existing)
	if err := ensurePullSecret(context.Background(), client); err != nil {
		t.Fatalf("ensurePullSecret on the fixture: %v", err)
	}
	after, err := cs.CoreV1().Secrets(userConfigNamespace).Get(context.Background(), pullSecretName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("re-reading the secret: %v", err)
	}
	if after.UID != "fixture-uid" {
		t.Errorf("the fixture was replaced on retry (UID %q, want fixture-uid) — a re-run must converge, not re-create", after.UID)
	}
	if string(after.Data[corev1.DockerConfigJsonKey]) != string(pullSecretFixture) {
		t.Errorf("the fixture's data changed on retry")
	}
}

// TestEnsurePullSecretRefusesANonemptySecret: a populated pull-secret
// is neither overwritten nor silently adopted, the refusal does not
// quote its data, and the secret itself is left exactly as it was —
// the security round's P2, unit-proven.
func TestEnsurePullSecretRefusesANonemptySecret(t *testing.T) {
	credentials := `{"auths":{"quay.io":{"auth":"c2VjcmV0"}}}`
	existing := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: userConfigNamespace, Name: pullSecretName, UID: "real-uid"},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(credentials)},
	}
	client, cs := pullSecretClient(t, existing)
	err := ensurePullSecret(context.Background(), client)
	if err == nil {
		t.Fatal("ensurePullSecret on a populated secret succeeded, want refused")
	}
	for _, want := range []string{"never overwrites", "pull-secret"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q: %s", want, err)
		}
	}
	if strings.Contains(err.Error(), credentials) || strings.Contains(err.Error(), "c2VjcmV0") {
		t.Errorf("the refusal quotes the secret's data: %s", err)
	}
	after, getErr := cs.CoreV1().Secrets(userConfigNamespace).Get(context.Background(), pullSecretName, metav1.GetOptions{})
	if getErr != nil {
		t.Fatalf("re-reading the secret: %v", getErr)
	}
	if string(after.Data[corev1.DockerConfigJsonKey]) != credentials || after.UID != "real-uid" {
		t.Errorf("the populated pull-secret did not survive the refusal unchanged — the layer must leave what it refuses to adopt alone")
	}
}

// TestEnsurePullSecretRefusesAWrongShape: a secret of the wrong type
// or without the dockerconfigjson key is refused for the named
// deviation, again without quoting data.
func TestEnsurePullSecretRefusesAWrongShape(t *testing.T) {
	wrongType := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: userConfigNamespace, Name: pullSecretName},
		Type:       corev1.SecretTypeOpaque,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: pullSecretFixture},
	}
	client, _ := pullSecretClient(t, wrongType)
	err := ensurePullSecret(context.Background(), client)
	if err == nil || !strings.Contains(err.Error(), "type") {
		t.Fatalf("ensurePullSecret on a mistyped secret = %v, want a refusal naming the type", err)
	}
	wrongKey := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: userConfigNamespace, Name: pullSecretName},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{"other": pullSecretFixture},
	}
	client, _ = pullSecretClient(t, wrongKey)
	err = ensurePullSecret(context.Background(), client)
	if err == nil || !strings.Contains(err.Error(), corev1.DockerConfigJsonKey) {
		t.Fatalf("ensurePullSecret on a keyless secret = %v, want a refusal naming the missing key", err)
	}
}

// TestEnsurePullSecretRefusesExtraDataKeys: the exact-fixture
// contract covers the key set — the fixture bytes under
// .dockerconfigjson plus any other key is not the fixture, and the
// refusal names the deviation without quoting any data.
func TestEnsurePullSecretRefusesExtraDataKeys(t *testing.T) {
	extra := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: userConfigNamespace, Name: pullSecretName},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: pullSecretFixture, "another": []byte("anything")},
	}
	client, _ := pullSecretClient(t, extra)
	err := ensurePullSecret(context.Background(), client)
	if err == nil || !strings.Contains(err.Error(), "2 data keys") {
		t.Fatalf("ensurePullSecret on a secret with an extra key = %v, want a refusal naming the key count", err)
	}
	if strings.Contains(err.Error(), "anything") {
		t.Errorf("the refusal quotes the extra key's data: %s", err)
	}
}

// hidePullSecretOnce makes the fake clientset answer NotFound for
// the pull-secret's first read, then serve the tracker's truth: the
// state a concurrent create races on — the secret absent at the read
// and present at the create.
func hidePullSecretOnce(cs *fake.Clientset) {
	var reads int
	cs.PrependReactor("get", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		get := action.(clienttesting.GetAction)
		if get.GetNamespace() != userConfigNamespace || get.GetName() != pullSecretName {
			return false, nil, nil
		}
		if reads++; reads == 1 {
			return true, nil, apierrors.NewNotFound(corev1.Resource("secrets"), pullSecretName)
		}
		return false, nil, nil
	})
}

// TestEnsurePullSecretAcceptsTheFixtureWinnerOfTheCreateRace: when a
// concurrent create lands the fixture between the read and the
// create, the race's winner is accepted — and never replaced.
func TestEnsurePullSecretAcceptsTheFixtureWinnerOfTheCreateRace(t *testing.T) {
	winner := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: userConfigNamespace, Name: pullSecretName, UID: "race-fixture-uid"},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: pullSecretFixture},
	}
	client, cs := pullSecretClient(t, winner)
	hidePullSecretOnce(cs)
	if err := ensurePullSecret(context.Background(), client); err != nil {
		t.Fatalf("ensurePullSecret against a fixture race winner: %v", err)
	}
	after, err := cs.CoreV1().Secrets(userConfigNamespace).Get(context.Background(), pullSecretName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("re-reading the winner: %v", err)
	}
	if after.UID != "race-fixture-uid" {
		t.Errorf("the race's winner was replaced (UID %q, want race-fixture-uid) — a concurrent fixture write must be converged on, not re-created", after.UID)
	}
	if string(after.Data[corev1.DockerConfigJsonKey]) != string(pullSecretFixture) {
		t.Errorf("the race's winner did not survive unchanged")
	}
}

// TestEnsurePullSecretRefusesAnIncompatibleWinnerOfTheCreateRace: a
// populated secret landing between the read and the create is
// neither adopted nor overwritten — AlreadyExists proves only that
// someone won the race — and the refusal names the reason without
// quoting the winner's data, which survives byte-identical.
func TestEnsurePullSecretRefusesAnIncompatibleWinnerOfTheCreateRace(t *testing.T) {
	credentials := `{"auths":{"quay.io":{"auth":"cmFjZS1zZWNyZXQ="}}}`
	winner := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: userConfigNamespace, Name: pullSecretName, UID: "race-real-uid"},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(credentials)},
	}
	client, cs := pullSecretClient(t, winner)
	hidePullSecretOnce(cs)
	err := ensurePullSecret(context.Background(), client)
	if err == nil {
		t.Fatal("ensurePullSecret against an incompatible race winner succeeded, want refused")
	}
	for _, want := range []string{"never overwrites", "pull-secret"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q: %s", want, err)
		}
	}
	if strings.Contains(err.Error(), credentials) || strings.Contains(err.Error(), "cmFjZS1zZWNyZXQ=") {
		t.Errorf("the refusal quotes the winner's data: %s", err)
	}
	after, getErr := cs.CoreV1().Secrets(userConfigNamespace).Get(context.Background(), pullSecretName, metav1.GetOptions{})
	if getErr != nil {
		t.Fatalf("re-reading the winner: %v", getErr)
	}
	if string(after.Data[corev1.DockerConfigJsonKey]) != credentials || after.UID != "race-real-uid" {
		t.Errorf("the incompatible race winner did not survive the refusal unchanged — the layer must leave what it refuses to adopt alone")
	}
}

// TestProbePoolShape pins the probe pool's shape: worker-inheriting
// (the upstream admission policy requires every custom pool's
// machineConfigSelector to match the worker role), a non-empty
// nodeSelector on a probe-owned role key no node carries (an empty
// selector selects all nodes, which the node controller skips with a
// SelectingAll event — read at the pinned commit), and the sweep's
// label at the run's token.
func TestProbePoolShape(t *testing.T) {
	token := "0123abcd"
	pool := probePool(token)
	if pool.GetName() != probePoolName(token) || pool.GetKind() != "MachineConfigPool" {
		t.Errorf("the probe pool is %s %s", pool.GetKind(), pool.GetName())
	}
	if pool.GetLabels()[probeLabelKey] != token {
		t.Errorf("the probe pool's %s label is %q, want the run's token %q", probeLabelKey, pool.GetLabels()[probeLabelKey], token)
	}
	role, found, err := unstructured.NestedString(pool.Object, "spec", "machineConfigSelector", "matchLabels", "machineconfiguration.openshift.io/role")
	if err != nil || !found || role != "worker" {
		t.Errorf("the probe pool's machineConfigSelector role is %q, want worker (the upstream admission policy requires worker inheritance)", role)
	}
	selector, found, err := unstructured.NestedMap(pool.Object, "spec", "nodeSelector", "matchLabels")
	if err != nil || !found || len(selector) != 1 {
		t.Fatalf("the probe pool's nodeSelector is %v, want exactly one label", selector)
	}
	value, ok := selector[probePoolRoleLabel(token)]
	if !ok || value != "" {
		t.Errorf("the probe pool's nodeSelector does not select its probe-owned role key %q at the empty value", probePoolRoleLabel(token))
	}
}
