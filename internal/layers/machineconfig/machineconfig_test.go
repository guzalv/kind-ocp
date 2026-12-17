package machineconfig

// The layer's authored-content unit suite: the pull-secret's
// create-only discipline (the security round's P2 — an existing
// populated secret is never overwritten, never silently adopted, and
// never quoted in a refusal) and the probe pool's shape.

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"

	"github.com/stackrox/kind-ocp/internal/kube"
	"github.com/stackrox/kind-ocp/layers"
)

// settingsFor decodes one layers-settings mapping for an Env.
func settingsFor(t *testing.T, settingsYAML string) map[string]yaml.Node {
	t.Helper()
	var m map[string]yaml.Node
	if err := yaml.Unmarshal([]byte(settingsYAML), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// overrideImages are shape-valid override digests for the tests: real
// 64-hex digests on an example repository, different from the compiled
// pins.
var (
	operatorOverride = "quay.io/example/mco@sha256:" + strings.Repeat("0a", 32)
	sidecarOverride  = "quay.io/example/krbac@sha256:" + strings.Repeat("1b", 32)
)

// TestDecodeSettings pins the override surface's value rule: digest
// refs accepted, everything else refused naming the layer and key,
// and an absent section keeping the compiled pins.
func TestDecodeSettings(t *testing.T) {
	t.Run("defaults with no settings section", func(t *testing.T) {
		s, err := decodeSettings(layers.Env{})
		if err != nil {
			t.Fatal(err)
		}
		if s.Images.Operator != OperatorImage {
			t.Errorf("images.operator = %q, want the compiled pin", s.Images.Operator)
		}
		if s.Images.KubeRbacProxy != KubeRbacProxyImage {
			t.Errorf("images.kubeRbacProxy = %q, want the compiled pin", s.Images.KubeRbacProxy)
		}
	})

	t.Run("digest overrides are accepted and reach their keys", func(t *testing.T) {
		env := layers.Env{Settings: settingsFor(t,
			"machine-config:\n  images:\n    operator: "+operatorOverride+"\n    kubeRbacProxy: "+sidecarOverride+"\n")}
		s, err := decodeSettings(env)
		if err != nil {
			t.Fatal(err)
		}
		if s.Images.Operator != operatorOverride {
			t.Errorf("images.operator = %q, want the override", s.Images.Operator)
		}
		if s.Images.KubeRbacProxy != sidecarOverride {
			t.Errorf("images.kubeRbacProxy = %q, want the override", s.Images.KubeRbacProxy)
		}
	})

	t.Run("an empty section keeps the compiled pins", func(t *testing.T) {
		env := layers.Env{Settings: settingsFor(t, "machine-config:\n  images: {}\n")}
		s, err := decodeSettings(env)
		if err != nil {
			t.Fatal(err)
		}
		if s.Images.Operator != OperatorImage || s.Images.KubeRbacProxy != KubeRbacProxyImage {
			t.Errorf("effective images = %q/%q, want the compiled pins", s.Images.Operator, s.Images.KubeRbacProxy)
		}
	})

	// Every non-digest value is refused naming the layer and key:
	// deliberate policy (PLAN §3.2) — a drifted tag fails silently
	// while a dead digest fails loudly. A repo:tag@sha256:… ref is
	// accepted like a bare repo@sha256:… — the digest is the pull
	// spec; the tag is decoration the pattern tolerates.
	for _, tc := range []struct {
		name  string
		key   string
		value string
	}{
		{"a floating tag", "operator", "quay.io/example/mco:5.2"},
		{"a bare repository", "kubeRbacProxy", "quay.io/example/krbac"},
		{"a short digest", "operator", "quay.io/example/mco@sha256:0123456789abcdef"},
		{"an uppercase digest", "operator", "quay.io/example/mco@sha256:" + strings.Repeat("0A", 32)},
		{"a malformed digest", "kubeRbacProxy", "quay.io/example/krbac@sha256:" + strings.Repeat("zz", 32)},
		{"an empty value", "operator", ""},
	} {
		t.Run(tc.name+" is refused", func(t *testing.T) {
			yaml := "machine-config:\n  images:\n    " + tc.key + ": \"" + tc.value + "\"\n"
			_, err := decodeSettings(layers.Env{Settings: settingsFor(t, yaml)})
			if err == nil {
				t.Fatalf("decodeSettings(%s) = nil, want the refusal", tc.value)
			}
			if !strings.Contains(err.Error(), Name) || !strings.Contains(err.Error(), "images."+tc.key) {
				t.Errorf("decodeSettings(%s) = %v, want the error naming the layer %q and the key images.%s", tc.value, err, Name, tc.key)
			}
		})
	}

	t.Run("a digest with a tag is accepted like a bare digest", func(t *testing.T) {
		env := layers.Env{Settings: settingsFor(t,
			"machine-config:\n  images:\n    operator: quay.io/example/mco:v1@sha256:"+strings.Repeat("0a", 32)+"\n")}
		s, err := decodeSettings(env)
		if err != nil {
			t.Fatal(err)
		}
		if s.Images.Operator == OperatorImage {
			t.Errorf("images.operator = the compiled pin, want the repo:tag@sha256 override")
		}
	})

	t.Run("an unknown key is refused", func(t *testing.T) {
		_, err := decodeSettings(layers.Env{Settings: settingsFor(t,
			"machine-config:\n  images:\n    operator: "+operatorOverride+"\n  bogus: true\n")})
		if err == nil || !strings.Contains(err.Error(), Name) {
			t.Errorf("decodeSettings(unknown key) = %v, want a refusal naming the layer", err)
		}
	})
}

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

// nodeFor builds one Node carrying exactly the given role labels.
func nodeFor(name string, labels map[string]string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
}

// prePullEnv builds a layers.Env whose pull service records every
// pull (and can be left without one).
func prePullEnv(pulls *[]string) layers.Env {
	env := layers.Env{Log: slog.New(slog.DiscardHandler)}
	if pulls != nil {
		env.PullImage = func(_ context.Context, ref string) error {
			*pulls = append(*pulls, ref)
			return nil
		}
	}
	return env
}

// The node set read once at the layer's start keys the layer's
// worker-bearing behavior on the create's own node shape: every node
// without kind's control-plane role is a worker, whatever other
// labels it carries, and every node's name is kept — the expected
// daemon cohort the re-synchronization's coverage requirement holds
// to.
func TestListBootstrapNodes(t *testing.T) {
	ctx := context.Background()

	t.Run("single node: no workers, its own name kept", func(t *testing.T) {
		client := &kube.Client{Clientset: fake.NewSimpleClientset(
			nodeFor("cp1", map[string]string{"node-role.kubernetes.io/control-plane": ""}),
		)}
		workers, names, err := listBootstrapNodes(ctx, client)
		if err != nil || workers != 0 || !slices.Equal(names, []string{"cp1"}) {
			t.Errorf("listBootstrapNodes(single node) = (%d, %v, %v), want (0, [cp1], nil)", workers, names, err)
		}
	})

	t.Run("workers counted and every name kept", func(t *testing.T) {
		client := &kube.Client{Clientset: fake.NewSimpleClientset(
			nodeFor("cp1", map[string]string{"node-role.kubernetes.io/control-plane": ""}),
			nodeFor("w1", map[string]string{"node-role.kubernetes.io/worker": ""}),
			nodeFor("w2", nil),
		)}
		workers, names, err := listBootstrapNodes(ctx, client)
		if err != nil || workers != 2 || !slices.Equal(names, []string{"cp1", "w1", "w2"}) {
			t.Errorf("listBootstrapNodes(mixed) = (%d, %v, %v), want (2, [cp1 w1 w2], nil)", workers, names, err)
		}
	})

	t.Run("a failed listing is named", func(t *testing.T) {
		cs := fake.NewSimpleClientset()
		cs.PrependReactor("list", "nodes", func(_ clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("apiserver down")
		})
		if _, _, err := listBootstrapNodes(ctx, &kube.Client{Clientset: cs}); err == nil ||
			!strings.Contains(err.Error(), "at the layer's start") {
			t.Fatalf("listBootstrapNodes(list failure) = %v, want the named refusal", err)
		}
	})
}

// The operand image pre-pull is conditional on the cluster's shape:
// a single-node cluster pulls nothing (the increment-2 behavior,
// unchanged), a worker-bearing cluster pulls exactly the two pinned
// images onto every node, and one without the pull capability is
// refused rather than left to lose the daemon rollout race.
func TestPrePullOperandImages(t *testing.T) {
	ctx := context.Background()

	t.Run("single-node cluster pulls nothing", func(t *testing.T) {
		var pulls []string
		env := prePullEnv(&pulls)
		env.PullImage = func(_ context.Context, ref string) error {
			t.Errorf("PullImage(%q) called on a single-node cluster; the pre-pull must be a no-op there", ref)
			return nil
		}
		if err := prePullOperandImages(ctx, env, 0, defaultSettings()); err != nil {
			t.Fatalf("prePullOperandImages(single node) = %v, want nil", err)
		}
		if len(pulls) != 0 {
			t.Errorf("pulls = %v, want none", pulls)
		}
	})

	t.Run("worker-bearing cluster without the capability is refused", func(t *testing.T) {
		err := prePullOperandImages(ctx, prePullEnv(nil), 1, defaultSettings())
		if err == nil || !strings.Contains(err.Error(), "1 worker node") ||
			!strings.Contains(err.Error(), "no node image pull capability") {
			t.Fatalf("prePullOperandImages(no capability) = %v, want a refusal naming the worker count and the missing capability", err)
		}
	})

	t.Run("worker-bearing cluster pulls both pinned images", func(t *testing.T) {
		var pulls []string
		if err := prePullOperandImages(ctx, prePullEnv(&pulls), 2, defaultSettings()); err != nil {
			t.Fatalf("prePullOperandImages(workers) = %v, want nil", err)
		}
		want := []string{OperatorImage, KubeRbacProxyImage}
		if !slices.Equal(pulls, want) {
			t.Errorf("pulls = %v, want exactly the operator and sidecar pins %v", pulls, want)
		}
	})

	t.Run("an override pulls the effective pair", func(t *testing.T) {
		var pulls []string
		s := defaultSettings()
		s.Images.Operator, s.Images.KubeRbacProxy = operatorOverride, sidecarOverride
		if err := prePullOperandImages(ctx, prePullEnv(&pulls), 2, s); err != nil {
			t.Fatalf("prePullOperandImages(override) = %v, want nil", err)
		}
		want := []string{operatorOverride, sidecarOverride}
		if !slices.Equal(pulls, want) {
			t.Errorf("pulls = %v, want the effective pair %v", pulls, want)
		}
	})

	t.Run("a pull failure is named", func(t *testing.T) {
		env := layers.Env{Log: slog.New(slog.DiscardHandler)}
		env.PullImage = func(_ context.Context, ref string) error {
			return errors.New("registry unreachable")
		}
		err := prePullOperandImages(ctx, env, 1, defaultSettings())
		if err == nil || !strings.Contains(err.Error(), OperatorImage) || !strings.Contains(err.Error(), "registry unreachable") {
			t.Fatalf("prePullOperandImages(failing pull) = %v, want the reference and the cause", err)
		}
	})
}

// daemonResyncWorld builds the stuck world the re-synchronization
// exists for: the daemon DaemonSet (with its UID) reporting the given
// unavailable pods against its desired count of two, its two pods —
// controlled by the DaemonSet by UID, bound one per node, and
// crash-looping exactly as the substrate records — and, in the same
// namespace, every same-label intruder the ownership check must
// refuse: a foreign pod owned by another DaemonSet, an orphan with no
// owner, a stale-owner pod referencing a replaced DaemonSet, and one
// unrelated pod. The dynamic side serves no ControllerConfig.
var podsGVR = corev1.SchemeGroupVersion.WithResource("pods")

const (
	daemonDSUID  = "daemon-ds-uid"
	foreignDSUID = "foreign-ds-uid"
	staleDSUID   = "replaced-ds-uid"
)

// daemonControllerRef builds the controlling owner reference a daemon
// DaemonSet's pod carries, for the given DaemonSet identity.
func daemonControllerRef(name, uid string) *metav1.OwnerReference {
	controller := true
	return &metav1.OwnerReference{
		APIVersion: "apps/v1", Kind: "DaemonSet",
		Name: name, UID: types.UID(uid), Controller: &controller,
	}
}

// daemonPod builds one pod carrying the daemon DaemonSet's selector
// label, the given identity, controlling owner, and bound node, the
// recorded daemon crash loop, and the Running phase a pod the kubelet
// is still restarting carries.
func daemonPod(name, uid, node string, owner *metav1.OwnerReference) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: OperatorNamespace,
			UID:       types.UID(uid),
			Labels:    map[string]string{daemonPodSelectorLabel: DaemonDaemonSet},
		},
		Spec: corev1.PodSpec{NodeName: node},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  daemonContainerName,
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
			}},
		},
	}
	if owner != nil {
		pod.OwnerReferences = []metav1.OwnerReference{*owner}
	}
	return pod
}

func daemonResyncWorld(t *testing.T, unavailable int32) (*kube.Client, *fake.Clientset) {
	t.Helper()
	return daemonWorldClient(t,
		&appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{
			Name: DaemonDaemonSet, Namespace: OperatorNamespace, UID: daemonDSUID},
			Status: appsv1.DaemonSetStatus{NumberUnavailable: unavailable, DesiredNumberScheduled: 2}},
		daemonPod("daemon-a", "pod-a-uid", "control-plane-node", daemonControllerRef(DaemonDaemonSet, daemonDSUID)),
		daemonPod("daemon-b", "pod-b-uid", "worker-node", daemonControllerRef(DaemonDaemonSet, daemonDSUID)),
		daemonPod("foreign-pod", "foreign-uid", "foreign-node", daemonControllerRef("other-daemon", foreignDSUID)),
		daemonPod("orphan-pod", "orphan-uid", "orphan-node", nil),
		daemonPod("stale-owner-pod", "stale-uid", "stale-node", daemonControllerRef(DaemonDaemonSet, staleDSUID)),
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "operator-pod", Namespace: OperatorNamespace,
			Labels: map[string]string{"name": OperatorDeployment}}},
	)
}

// daemonWorldClient wires the fake clientset and dynamic client a
// hermetic world needs: the ControllerConfig's kind is registered in
// the dynamic fake's scheme, so a seeded ControllerConfig reads back.
func daemonWorldClient(t *testing.T, objects ...runtime.Object) (*kube.Client, *fake.Clientset) {
	t.Helper()
	cs := fake.NewSimpleClientset(objects...)
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(controllerConfigGVR().GroupVersion().WithKind("ControllerConfig"), &unstructured.Unstructured{})
	dyn := dynamicfake.NewSimpleDynamicClient(scheme)
	return &kube.Client{Clientset: cs, Dynamic: dyn}, cs
}

// daemonWorldNodes is the node set the daemonResyncWorld's daemon pods
// sit on: the pre-bootstrap node list whose coverage the
// re-synchronization requires.
var daemonWorldNodes = []string{"control-plane-node", "worker-node"}

// stageDaemonSetStatus replaces the world DaemonSet's status, for
// staging a status that disagrees with the node-set truth.
func stageDaemonSetStatus(t *testing.T, cs *fake.Clientset, unavailable, desired int32) {
	t.Helper()
	ds := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{
		Name: DaemonDaemonSet, Namespace: OperatorNamespace, UID: daemonDSUID},
		Status: appsv1.DaemonSetStatus{NumberUnavailable: unavailable, DesiredNumberScheduled: desired}}
	if err := cs.Tracker().Update(appsv1.SchemeGroupVersion.WithResource("daemonsets"), ds, OperatorNamespace); err != nil {
		t.Fatalf("restaging the DaemonSet status: %v", err)
	}
}

// stageControllerDeployment adds the machine-config-controller
// Deployment to the world, not rolled out yet, for staging the
// operator past its daemon rollout wait: the Deployment's own rollout
// wait — which the ControllerConfig's creation sits behind — is the
// interval the re-synchronization's stage gate exists for.
func stageControllerDeployment(t *testing.T, cs *fake.Clientset) {
	t.Helper()
	if err := cs.Tracker().Add(&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name: ControllerDeployment, Namespace: OperatorNamespace, UID: "controller-deployment-uid"},
		Status: appsv1.DeploymentStatus{Replicas: 1, UnavailableReplicas: 1}}); err != nil {
		t.Fatalf("staging the controller Deployment: %v", err)
	}
}

// daemonPodWithState replaces one world pod's daemon-container state,
// for staging a rollout that is still progressing.
func daemonPodWithState(t *testing.T, cs *fake.Clientset, name, reason string) {
	t.Helper()
	pod := daemonPod(name, name+"-uid", name+"-node", daemonControllerRef(DaemonDaemonSet, daemonDSUID))
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:  daemonContainerName,
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}},
	}}
	if err := cs.Tracker().Update(podsGVR, pod, OperatorNamespace); err != nil {
		t.Fatalf("restaging the pod %s: %v", name, err)
	}
}

// restageDaemonPod replaces one world pod wholesale, for staging
// cohort shapes (a terminating, unbound, duplicate, or differently
// crashed pod).
func restageDaemonPod(t *testing.T, cs *fake.Clientset, pod *corev1.Pod) {
	t.Helper()
	if err := cs.Tracker().Update(podsGVR, pod, OperatorNamespace); err != nil {
		t.Fatalf("restaging the pod %s: %v", pod.Name, err)
	}
}

// refusePodDeletes fails the test on any pod delete, for the inert
// directions: a re-synchronization that fires must be visible as an
// attempted action, never silently.
func refusePodDeletes(t *testing.T, cs *fake.Clientset) {
	t.Helper()
	cs.PrependReactor("delete", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		t.Errorf("a pod was deleted: %s", action)
		return true, nil, nil
	})
}

// The daemon-pod re-synchronization deletes exactly the daemon
// DaemonSet's own crash-looping pods when the operator's rollout wait
// is stuck and the DaemonSet's pod cohort is complete and settled —
// one active, bound pod it controls by UID on each node the layer's
// pre-bootstrap node list recorded — never a same-label pod the
// DaemonSet does not own, never a pod replaced under a listed name,
// never a cohort a recorded node is missing from, a pod sits on the
// wrong node in, a pod is terminating, unbound, terminal, or
// duplicated on, or a container has not reached CrashLoopBackOff on,
// never once the operator has applied the controller Deployment (the
// daemon stage has passed; the Deployment's rollout is the wait's to
// wait out) — including a Deployment applied while the recovery's
// own cohort reads are in flight — and an unreadable Deployment is
// reported rather than guessed past — and touches nothing when it is
// not.
func TestResyncStuckDaemonPods(t *testing.T) {
	ctx := context.Background()

	t.Run("stuck rollout deletes exactly the DaemonSet's own pods, each UID-preconditioned", func(t *testing.T) {
		client, cs := daemonResyncWorld(t, 2)
		preconditioned := map[string]string{}
		cs.PrependReactor("delete", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
			delete := action.(clienttesting.DeleteAction)
			uid := ""
			if opts := delete.GetDeleteOptions(); opts.Preconditions != nil && opts.Preconditions.UID != nil {
				uid = string(*opts.Preconditions.UID)
			}
			preconditioned[delete.GetName()] = uid
			return false, nil, nil
		})
		if problem := resyncStuckDaemonPods(ctx, client, slog.New(slog.DiscardHandler), daemonWorldNodes); problem != "" {
			t.Fatalf("resyncStuckDaemonPods(stuck) = %q, want no problem", problem)
		}
		for _, name := range []string{"daemon-a", "daemon-b"} {
			if _, err := cs.Tracker().Get(podsGVR, OperatorNamespace, name); !apierrors.IsNotFound(err) {
				t.Errorf("pod %s survived the re-synchronization (get err = %v, want NotFound)", name, err)
			}
		}
		for _, pod := range []string{"foreign-pod", "orphan-pod", "stale-owner-pod", "operator-pod"} {
			if _, err := cs.Tracker().Get(podsGVR, OperatorNamespace, pod); err != nil {
				t.Errorf("the %s was touched by the re-synchronization: %v", pod, err)
			}
		}
		want := map[string]string{"daemon-a": "pod-a-uid", "daemon-b": "pod-b-uid"}
		if !reflect.DeepEqual(preconditioned, want) {
			t.Errorf("delete preconditions = %v, want each listed pod's own UID %v", preconditioned, want)
		}
	})

	t.Run("healthy rollout is left alone", func(t *testing.T) {
		client, cs := daemonResyncWorld(t, 0)
		if problem := resyncStuckDaemonPods(ctx, client, slog.New(slog.DiscardHandler), daemonWorldNodes); problem != "" {
			t.Fatalf("resyncStuckDaemonPods(healthy) = %q, want no problem", problem)
		}
		for _, name := range []string{"daemon-a", "daemon-b"} {
			if _, err := cs.Tracker().Get(podsGVR, OperatorNamespace, name); err != nil {
				t.Errorf("the healthy rollout was touched (pod %s: %v), want both daemon pods left alone", name, err)
			}
		}
	})

	t.Run("the controller Deployment present leaves the cohort alone", func(t *testing.T) {
		// The operator applies the controller Deployment only after
		// its daemon rollout wait passes, and creates the
		// ControllerConfig only after that Deployment's own rollout
		// wait — an interval the daemon pods spend back in
		// CrashLoopBackOff, indistinguishable from a stuck rollout
		// by the cohort alone. The Deployment's presence proves the
		// daemon stage has passed; restarting its pods then cannot
		// make the ControllerConfig appear.
		client, cs := daemonResyncWorld(t, 2)
		stageControllerDeployment(t, cs)
		refusePodDeletes(t, cs)
		if problem := resyncStuckDaemonPods(ctx, client, slog.New(slog.DiscardHandler), daemonWorldNodes); problem != "" {
			t.Fatalf("resyncStuckDaemonPods(controller present) = %q, want the inert no-op", problem)
		}
		for _, name := range []string{"daemon-a", "daemon-b"} {
			if _, err := cs.Tracker().Get(podsGVR, OperatorNamespace, name); err != nil {
				t.Errorf("the %s was restarted after the daemon stage had passed: %v", name, err)
			}
		}
	})

	t.Run("an unreadable controller Deployment is reported, not guessed past", func(t *testing.T) {
		// The stage gate must not authorize deletes on a stage it
		// could not read: the read failure is carried to the wait as
		// the attempt's problem and retried at grace cadence.
		client, cs := daemonResyncWorld(t, 2)
		cs.PrependReactor("get", "deployments", func(action clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("apiserver down")
		})
		refusePodDeletes(t, cs)
		problem := resyncStuckDaemonPods(ctx, client, slog.New(slog.DiscardHandler), daemonWorldNodes)
		if problem == "" || !strings.Contains(problem, ControllerDeployment) || !strings.Contains(problem, "apiserver down") {
			t.Fatalf("resyncStuckDaemonPods(unreadable controller Deployment) = %q, want the read error named", problem)
		}
	})

	t.Run("a controller Deployment applied during the cohort reads deletes nothing", func(t *testing.T) {
		// The review round's reproduced gap: the stage gate used to
		// be read before the DaemonSet and pod reads, so a Deployment
		// the operator applied during those reads — here landing
		// inside the pod LIST — was missed, and the cohort was
		// restarted after the daemon stage had already passed. The
		// gate is the last read before the first delete, so the
		// landed Deployment ends the attempt with zero deletes.
		client, cs := daemonResyncWorld(t, 2)
		cs.PrependReactor("list", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
			stageControllerDeployment(t, cs)
			return false, nil, nil
		})
		refusePodDeletes(t, cs)
		if problem := resyncStuckDaemonPods(ctx, client, slog.New(slog.DiscardHandler), daemonWorldNodes); problem != "" {
			t.Fatalf("resyncStuckDaemonPods(stage cleared mid-read) = %q, want the inert no-op", problem)
		}
		for _, name := range []string{"daemon-a", "daemon-b"} {
			if _, err := cs.Tracker().Get(podsGVR, OperatorNamespace, name); err != nil {
				t.Errorf("the %s was restarted after the daemon stage had passed under the recovery's own reads: %v", name, err)
			}
		}
	})

	t.Run("a rollout still in progress is not restarted", func(t *testing.T) {
		client, cs := daemonResyncWorld(t, 2)
		// One pod's daemon container is still being created and the
		// other's is running its available window: neither carries the
		// crash-loop evidence, so a synchronized restart now would only
		// stagger the pods further.
		daemonPodWithState(t, cs, "daemon-a", "ContainerCreating")
		running := daemonPod("daemon-b", "pod-b-uid", "worker-node", daemonControllerRef(DaemonDaemonSet, daemonDSUID))
		running.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name:  daemonContainerName,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}}
		if err := cs.Tracker().Update(podsGVR, running, OperatorNamespace); err != nil {
			t.Fatalf("restaging the running pod: %v", err)
		}
		cs.PrependReactor("delete", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
			t.Errorf("a pod was deleted while the rollout was still progressing: %s", action)
			return true, nil, nil
		})
		if problem := resyncStuckDaemonPods(ctx, client, slog.New(slog.DiscardHandler), daemonWorldNodes); problem != "" {
			t.Fatalf("resyncStuckDaemonPods(in progress) = %q, want the inert no-op", problem)
		}
	})

	t.Run("a recorded node without its pod is not restarted", func(t *testing.T) {
		// A node the layer's pre-bootstrap list recorded has no pod
		// on it. Deleting the one placed pod is a partial restart,
		// not a re-synchronization; the grace re-arms instead.
		client, cs := daemonResyncWorld(t, 2)
		if err := cs.Tracker().Delete(podsGVR, OperatorNamespace, "daemon-b"); err != nil {
			t.Fatalf("removing the unplaced node's pod: %v", err)
		}
		refusePodDeletes(t, cs)
		if problem := resyncStuckDaemonPods(ctx, client, slog.New(slog.DiscardHandler), daemonWorldNodes); problem != "" {
			t.Fatalf("resyncStuckDaemonPods(missing worker pod) = %q, want the inert no-op", problem)
		}
		if _, err := cs.Tracker().Get(podsGVR, OperatorNamespace, "daemon-a"); err != nil {
			t.Errorf("the placed pod was deleted from an incomplete cohort: %v", err)
		}
	})

	t.Run("a DaemonSet-status undercount does not authorize a partial restart", func(t *testing.T) {
		// The staged shape the node-list coverage exists for: the
		// DaemonSet's status says one desired node — complete, by its
		// own count — while the layer's list recorded two nodes and
		// only one has its pod. A separately reconciled status is not
		// proof the pods cover the nodes the create built, so the one
		// placed pod must not be restarted alone.
		client, cs := daemonResyncWorld(t, 1)
		stageDaemonSetStatus(t, cs, 1, 1)
		if err := cs.Tracker().Delete(podsGVR, OperatorNamespace, "daemon-b"); err != nil {
			t.Fatalf("removing the uncovered node's pod: %v", err)
		}
		refusePodDeletes(t, cs)
		if problem := resyncStuckDaemonPods(ctx, client, slog.New(slog.DiscardHandler), daemonWorldNodes); problem != "" {
			t.Fatalf("resyncStuckDaemonPods(status undercount) = %q, want the inert no-op", problem)
		}
		if _, err := cs.Tracker().Get(podsGVR, OperatorNamespace, "daemon-a"); err != nil {
			t.Errorf("the placed pod was deleted on a DaemonSet-status undercount: %v", err)
		}
	})

	t.Run("an equal-count cohort on the wrong nodes is not restarted", func(t *testing.T) {
		// Two crash-looping owned pods on distinct nodes, matching the
		// DaemonSet's desired count — but one sits on a node the
		// pre-bootstrap list never recorded, leaving a recorded node
		// uncovered. Equal count is not coverage.
		client, cs := daemonResyncWorld(t, 2)
		wrongNode := daemonPod("daemon-b", "pod-b-uid", "node-not-in-the-list", daemonControllerRef(DaemonDaemonSet, daemonDSUID))
		restageDaemonPod(t, cs, wrongNode)
		refusePodDeletes(t, cs)
		if problem := resyncStuckDaemonPods(ctx, client, slog.New(slog.DiscardHandler), daemonWorldNodes); problem != "" {
			t.Fatalf("resyncStuckDaemonPods(wrong nodes) = %q, want the inert no-op", problem)
		}
		for _, name := range []string{"daemon-a", "daemon-b"} {
			if _, err := cs.Tracker().Get(podsGVR, OperatorNamespace, name); err != nil {
				t.Errorf("the %s was deleted from a cohort on the wrong nodes: %v", name, err)
			}
		}
	})

	t.Run("a pod on a node outside the recorded set restarts with the cohort", func(t *testing.T) {
		// Every recorded node is covered, and the DaemonSet also owns
		// a settled pod on a node that joined past the list: the
		// restart covers the DaemonSet's whole owned cohort, because
		// skipping the extra pod would stagger the restart this
		// exists to synchronize.
		client, cs := daemonResyncWorld(t, 3)
		if err := cs.Tracker().Add(daemonPod("daemon-c", "pod-c-uid", "node-not-in-the-list",
			daemonControllerRef(DaemonDaemonSet, daemonDSUID))); err != nil {
			t.Fatalf("staging the extra-node pod: %v", err)
		}
		if problem := resyncStuckDaemonPods(ctx, client, slog.New(slog.DiscardHandler), daemonWorldNodes); problem != "" {
			t.Fatalf("resyncStuckDaemonPods(extra node) = %q, want no problem", problem)
		}
		for _, name := range []string{"daemon-a", "daemon-b", "daemon-c"} {
			if _, err := cs.Tracker().Get(podsGVR, OperatorNamespace, name); !apierrors.IsNotFound(err) {
				t.Errorf("pod %s survived the re-synchronization (get err = %v, want NotFound)", name, err)
			}
		}
	})

	t.Run("a terminating pod is not restarted", func(t *testing.T) {
		// A pod carrying a deletion timestamp is a replacement in
		// flight; restarting the cohort now would stagger the pods.
		client, cs := daemonResyncWorld(t, 2)
		terminating := daemonPod("daemon-b", "pod-b-uid", "worker-node", daemonControllerRef(DaemonDaemonSet, daemonDSUID))
		now := metav1.Now()
		terminating.DeletionTimestamp = &now
		restageDaemonPod(t, cs, terminating)
		refusePodDeletes(t, cs)
		if problem := resyncStuckDaemonPods(ctx, client, slog.New(slog.DiscardHandler), daemonWorldNodes); problem != "" {
			t.Fatalf("resyncStuckDaemonPods(terminating pod) = %q, want the inert no-op", problem)
		}
	})

	t.Run("a terminal pod is not restarted with the cohort", func(t *testing.T) {
		// The pod garbage collector's pre-delete shape: a bound,
		// UID-owned pod whose phase was patched to Failed while its
		// status still carries the CrashLoopBackOff verdict and no
		// deletion timestamp, beside a live crash-looping pod. The
		// terminal pod is not an active cohort member — the kubelet
		// no longer restarts its containers — so the cohort is not
		// settled and the live pod must not be restarted beside it.
		for _, phase := range []corev1.PodPhase{corev1.PodFailed, corev1.PodSucceeded} {
			client, cs := daemonResyncWorld(t, 2)
			terminal := daemonPod("daemon-b", "pod-b-uid", "worker-node", daemonControllerRef(DaemonDaemonSet, daemonDSUID))
			terminal.Status.Phase = phase
			restageDaemonPod(t, cs, terminal)
			refusePodDeletes(t, cs)
			if problem := resyncStuckDaemonPods(ctx, client, slog.New(slog.DiscardHandler), daemonWorldNodes); problem != "" {
				t.Fatalf("resyncStuckDaemonPods(terminal %s) = %q, want the inert no-op", phase, problem)
			}
			for _, name := range []string{"daemon-a", "daemon-b"} {
				if _, err := cs.Tracker().Get(podsGVR, OperatorNamespace, name); err != nil {
					t.Errorf("the %s was deleted beside a terminal pod (phase %s): %v", name, phase, err)
				}
			}
		}
	})

	t.Run("duplicate pods on one node are not restarted", func(t *testing.T) {
		// Two owned pods bound to the same node — the DaemonSet
		// controller is mid-replacement — beside the complete
		// distinct-node count. The cohort is not settled.
		client, cs := daemonResyncWorld(t, 2)
		if err := cs.Tracker().Add(daemonPod("daemon-c", "pod-c-uid", "control-plane-node",
			daemonControllerRef(DaemonDaemonSet, daemonDSUID))); err != nil {
			t.Fatalf("staging the duplicate pod: %v", err)
		}
		refusePodDeletes(t, cs)
		if problem := resyncStuckDaemonPods(ctx, client, slog.New(slog.DiscardHandler), daemonWorldNodes); problem != "" {
			t.Fatalf("resyncStuckDaemonPods(duplicate pods) = %q, want the inert no-op", problem)
		}
		for _, name := range []string{"daemon-a", "daemon-b", "daemon-c"} {
			if _, err := cs.Tracker().Get(podsGVR, OperatorNamespace, name); err != nil {
				t.Errorf("the %s was deleted from an unsettled cohort: %v", name, err)
			}
		}
	})

	t.Run("an unbound pod is not restarted", func(t *testing.T) {
		// A pod the scheduler has not bound to a node yet is a pod
		// still being placed; the cohort it belongs to is incomplete.
		client, cs := daemonResyncWorld(t, 2)
		unbound := daemonPod("daemon-b", "pod-b-uid", "", daemonControllerRef(DaemonDaemonSet, daemonDSUID))
		restageDaemonPod(t, cs, unbound)
		refusePodDeletes(t, cs)
		if problem := resyncStuckDaemonPods(ctx, client, slog.New(slog.DiscardHandler), daemonWorldNodes); problem != "" {
			t.Fatalf("resyncStuckDaemonPods(unbound pod) = %q, want the inert no-op", problem)
		}
	})

	t.Run("a first failure before CrashLoopBackOff is not evidence", func(t *testing.T) {
		// The daemon container terminated with a non-zero exit and the
		// kubelet has not marked the crash loop yet: a first failure is
		// the pod's available window ending, which the operator's own
		// wait may still catch. Restarting on it is not the recovery.
		// The same holds however many restarts preceded the current
		// termination: only the kubelet's CrashLoopBackOff mark is
		// evidence, never an inference from an exit code.
		client, cs := daemonResyncWorld(t, 2)
		for _, restarts := range []int32{0, 5} {
			crashed := daemonPod("daemon-a", "pod-a-uid", "control-plane-node",
				daemonControllerRef(DaemonDaemonSet, daemonDSUID))
			crashed.Status.ContainerStatuses = []corev1.ContainerStatus{{
				Name:         daemonContainerName,
				RestartCount: restarts,
				State:        corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}},
			}}
			restageDaemonPod(t, cs, crashed)
			refusePodDeletes(t, cs)
			if problem := resyncStuckDaemonPods(ctx, client, slog.New(slog.DiscardHandler), daemonWorldNodes); problem != "" {
				t.Fatalf("resyncStuckDaemonPods(terminated, restarts=%d) = %q, want the inert no-op", restarts, problem)
			}
		}
	})

	t.Run("absent DaemonSet is not an error and not a re-synchronization", func(t *testing.T) {
		cs := fake.NewSimpleClientset()
		scheme := runtime.NewScheme()
		scheme.AddKnownTypeWithName(controllerConfigGVR().GroupVersion().WithKind("ControllerConfig"), &unstructured.Unstructured{})
		client := &kube.Client{Clientset: cs, Dynamic: dynamicfake.NewSimpleDynamicClient(scheme)}
		if problem := resyncStuckDaemonPods(ctx, client, slog.New(slog.DiscardHandler), daemonWorldNodes); problem != "" {
			t.Fatalf("resyncStuckDaemonPods(no DaemonSet) = %q, want no problem", problem)
		}
	})

	t.Run("a pod vanishing before its delete is tolerated", func(t *testing.T) {
		client, cs := daemonResyncWorld(t, 1)
		cs.PrependReactor("delete", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
			if action.(clienttesting.DeleteAction).GetName() == "daemon-a" {
				return true, nil, apierrors.NewNotFound(corev1.Resource("pods"), "daemon-a")
			}
			return false, nil, nil
		})
		if problem := resyncStuckDaemonPods(ctx, client, slog.New(slog.DiscardHandler), daemonWorldNodes); problem != "" {
			t.Fatalf("resyncStuckDaemonPods(vanishing pod) = %q, want the NotFound tolerated", problem)
		}
		if _, err := cs.Tracker().Get(podsGVR, OperatorNamespace, "daemon-b"); !apierrors.IsNotFound(err) {
			t.Errorf("the surviving pod was not deleted (get err = %v, want NotFound)", err)
		}
	})

	t.Run("a pod replaced under a listed name is not removed", func(t *testing.T) {
		// Between the list and the delete, the DaemonSet replaced the
		// pod under the same name: the UID precondition makes the
		// delete a Conflict, and the replacement must survive it.
		client, cs := daemonResyncWorld(t, 1)
		cs.PrependReactor("delete", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
			if action.(clienttesting.DeleteAction).GetName() == "daemon-a" {
				return true, nil, apierrors.NewConflict(corev1.Resource("pods"), "daemon-a", errors.New("the UID in the precondition (pod-a-uid) does not match the record (replacement-uid)"))
			}
			return false, nil, nil
		})
		if problem := resyncStuckDaemonPods(ctx, client, slog.New(slog.DiscardHandler), daemonWorldNodes); problem != "" {
			t.Fatalf("resyncStuckDaemonPods(name reuse) = %q, want the Conflict tolerated", problem)
		}
		if _, err := cs.Tracker().Get(podsGVR, OperatorNamespace, "daemon-a"); err != nil {
			t.Errorf("the replacement holding the listed pod's name was removed: %v", err)
		}
		if _, err := cs.Tracker().Get(podsGVR, OperatorNamespace, "daemon-b"); !apierrors.IsNotFound(err) {
			t.Errorf("the unreplaced pod was not deleted (get err = %v, want NotFound)", err)
		}
	})
}

// The ControllerConfig wait with the re-synchronization: the stuck
// chain recovers through the daemon pods' deletion, on either cluster
// shape — here the ControllerConfig appears exactly when the daemon
// pods are deleted, modeling the operator's wait catching the
// coinciding window — the healthy chain (the ControllerConfig already
// present) never deletes anything, a chain whose controller
// Deployment has been applied waits out that Deployment's rollout
// instead of re-synchronizing, a chain that never converges fails
// with the wait's recorded refusal, and the wait's deadline is real:
// a stalled read is abandoned at it, its late answer is refused, and
// no re-synchronization starts past it.
func TestWaitForControllerConfigResync(t *testing.T) {
	ctx := context.Background()

	seedControllerConfig := func(t *testing.T, dyn *dynamicfake.FakeDynamicClient) {
		t.Helper()
		obj := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": controllerConfigGVR().GroupVersion().String(),
			"kind":       "ControllerConfig",
			"metadata":   map[string]any{"name": ControllerConfigName, "namespace": ""},
		}}
		if err := dyn.Tracker().Add(obj); err != nil {
			t.Fatalf("seeding the ControllerConfig: %v", err)
		}
	}

	t.Run("the stuck worker-bearing chain recovers through the re-synchronization", func(t *testing.T) {
		client, cs := daemonResyncWorld(t, 2)
		dyn := client.Dynamic.(*dynamicfake.FakeDynamicClient)
		var deletes int
		seeded := false
		cs.PrependReactor("delete", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
			deletes++
			// The operator's wait catches the window the synchronized
			// restart creates: the ControllerConfig appears.
			if !seeded {
				seedControllerConfig(t, dyn)
				seeded = true
			}
			return false, nil, nil
		})
		if err := waitForControllerConfigResync(ctx, client, slog.New(slog.DiscardHandler), daemonWorldNodes, 10*time.Millisecond, 5*time.Second); err != nil {
			t.Fatalf("waitForControllerConfigResync(stuck) = %v, want the re-synchronized chain to converge", err)
		}
		if deletes != 2 {
			t.Errorf("daemon pod deletes = %d, want exactly the two daemon pods", deletes)
		}
	})

	t.Run("the healthy chain never re-synchronizes", func(t *testing.T) {
		client, cs := daemonResyncWorld(t, 2)
		seedControllerConfig(t, client.Dynamic.(*dynamicfake.FakeDynamicClient))
		cs.PrependReactor("delete", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
			t.Errorf("a pod was deleted while the ControllerConfig was already present: %s", action)
			return true, nil, nil
		})
		if err := waitForControllerConfigResync(ctx, client, slog.New(slog.DiscardHandler), daemonWorldNodes, 10*time.Millisecond, 5*time.Second); err != nil {
			t.Fatalf("waitForControllerConfigResync(present) = %v, want nil", err)
		}
	})

	t.Run("a controller rollout in flight is waited out, not re-synchronized", func(t *testing.T) {
		// The full-wait shape the stage gate exists for: the
		// operator passed its daemon rollout wait, applied the
		// controller Deployment — not rolled out yet — and is
		// waiting on that Deployment's rollout before creating the
		// ControllerConfig, while the daemon pods sit in
		// CrashLoopBackOff past the grace. The wait must keep its
		// refusal on the ControllerConfig and touch no daemon pod.
		// The 1500 ms budget puts one grace-armed attempt at the
		// poll's 1 s tick, so the recovery provably ran and
		// consulted the stage gate (a 300 ms budget would only prove
		// the wait failed before its second tick).
		client, cs := daemonResyncWorld(t, 2)
		stageControllerDeployment(t, cs)
		refusePodDeletes(t, cs)
		err := waitForControllerConfigResync(ctx, client, slog.New(slog.DiscardHandler), daemonWorldNodes, 10*time.Millisecond, 1500*time.Millisecond)
		if err == nil || !strings.Contains(err.Error(), "never appeared") {
			t.Fatalf("waitForControllerConfigResync(controller rollout in flight) = %v, want the timeout refusal", err)
		}
		gateConsultations := 0
		for _, action := range cs.Actions() {
			if action.GetVerb() == "get" && action.GetResource().Resource == "deployments" {
				gateConsultations++
			}
		}
		if gateConsultations == 0 {
			t.Error("the stage gate was never consulted; the wait failed before any grace-armed attempt ran")
		}
		for _, name := range []string{"daemon-a", "daemon-b"} {
			if _, err := cs.Tracker().Get(podsGVR, OperatorNamespace, name); err != nil {
				t.Errorf("the %s was restarted during the controller Deployment's rollout: %v", name, err)
			}
		}
	})

	t.Run("a stuck single-node chain recovers too", func(t *testing.T) {
		// The single-node shape — the default — loses the same race
		// with its one daemon pod: the ControllerConfig never appears,
		// and the recovery deletes that pod so the operator's wait
		// catches the fresh window. Desired 1, one owned
		// crash-looping pod on the recorded node, controller
		// Deployment absent.
		client, cs := daemonWorldClient(t,
			&appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{
				Name: DaemonDaemonSet, Namespace: OperatorNamespace, UID: daemonDSUID},
				Status: appsv1.DaemonSetStatus{NumberUnavailable: 1, DesiredNumberScheduled: 1}},
			daemonPod("daemon-a", "pod-a-uid", "control-plane-node", daemonControllerRef(DaemonDaemonSet, daemonDSUID)),
		)
		dyn := client.Dynamic.(*dynamicfake.FakeDynamicClient)
		var deletes int
		seeded := false
		cs.PrependReactor("delete", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
			deletes++
			// The operator's wait catches the window the synchronized
			// restart creates: the ControllerConfig appears.
			if !seeded {
				seedControllerConfig(t, dyn)
				seeded = true
			}
			return false, nil, nil
		})
		if err := waitForControllerConfigResync(ctx, client, slog.New(slog.DiscardHandler), []string{"control-plane-node"}, 10*time.Millisecond, 5*time.Second); err != nil {
			t.Fatalf("waitForControllerConfigResync(single node) = %v, want the re-synchronized chain to converge", err)
		}
		if deletes != 1 {
			t.Errorf("daemon pod deletes = %d, want exactly the single daemon pod", deletes)
		}
	})

	t.Run("a chain that never converges fails with the recorded refusal", func(t *testing.T) {
		client, _ := daemonResyncWorld(t, 2)
		err := waitForControllerConfigResync(ctx, client, slog.New(slog.DiscardHandler), daemonWorldNodes, 10*time.Millisecond, 300*time.Millisecond)
		if err == nil || !strings.Contains(err.Error(), "never appeared") ||
			!strings.Contains(err.Error(), "read the operator pod's log") {
			t.Fatalf("waitForControllerConfigResync(never) = %v, want the recorded refusal naming the operator's log", err)
		}
	})

	t.Run("a stalled read is abandoned at the deadline and its late answer refused", func(t *testing.T) {
		// The ControllerConfig GET holds its response until the
		// request's context ends — the deadline fires while the read
		// is in flight — and then answers with the object existing:
		// cancellation must reach the blocked call (the request
		// context carries the wait's deadline), and the success that
		// arrives after the deadline must not become the wait's
		// success.
		rt := stalledThenFoundTransport(t)
		dyn, err := dynamic.NewForConfig(&rest.Config{Host: "http://stalled.test", Transport: rt})
		if err != nil {
			t.Fatal(err)
		}
		client, cs := daemonResyncWorld(t, 2)
		client.Dynamic = dyn
		cs.PrependReactor("delete", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
			t.Errorf("a pod was deleted while the ControllerConfig read was stalled: %s", action)
			return true, nil, nil
		})
		start := time.Now()
		err = waitForControllerConfigResync(ctx, client, slog.New(slog.DiscardHandler), daemonWorldNodes, 10*time.Millisecond, 100*time.Millisecond)
		if err == nil {
			t.Fatal("a ControllerConfig answer that arrives after the deadline must not produce success")
		}
		if !strings.Contains(err.Error(), "not accepted") {
			t.Errorf("error %q does not name the refused late answer", err)
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Errorf("100 ms timeout took %s; the stalled read was not abandoned at the deadline", elapsed)
		}
	})

	t.Run("no re-synchronization starts after the deadline", func(t *testing.T) {
		client, cs := daemonResyncWorld(t, 2)
		var deleteTimes []time.Time
		cs.PrependReactor("delete", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
			deleteTimes = append(deleteTimes, time.Now())
			return false, nil, nil
		})
		const timeout = 1500 * time.Millisecond
		start := time.Now()
		err := waitForControllerConfigResync(ctx, client, slog.New(slog.DiscardHandler), daemonWorldNodes, 10*time.Millisecond, timeout)
		if err == nil || !strings.Contains(err.Error(), "never appeared") {
			t.Fatalf("waitForControllerConfigResync(deadline) = %v, want the timeout refusal", err)
		}
		returned := time.Now()
		if len(deleteTimes) == 0 {
			t.Fatal("the re-synchronization never fired inside the window; the test staged a stuck chain")
		}
		// Every delete must have started before the deadline (small
		// slack for the clock reads on either side of the check), and
		// none after the wait returned: the poll refuses to observe
		// past its deadline, so the mutation inside the observation
		// cannot start there either.
		deadline := start.Add(timeout)
		for _, at := range deleteTimes {
			if at.After(deadline.Add(100 * time.Millisecond)) {
				t.Errorf("a daemon pod delete started at %v, past the deadline %v", at, deadline)
			}
			if at.After(returned) {
				t.Errorf("a daemon pod delete started at %v, after the wait returned at %v", at, returned)
			}
		}
		time.Sleep(1500 * time.Millisecond)
		if after := countDeleteActions(t, cs); after != len(deleteTimes) {
			t.Errorf("daemon pod deletes after the wait returned: %d during, %d after a full poll interval past the return", len(deleteTimes), after)
		}
	})

	t.Run("a ControllerConfig read that decodes after the deadline does not enter recovery", func(t *testing.T) {
		// The ControllerConfig GET holds its response until the
		// request's context ends — the deadline firing while the read
		// is in flight — and then answers NotFound: the observation is
		// decoded after cancellation, and it must not authorize the
		// re-synchronization. The proof the gate (not mere inertia)
		// stopped it: the resync's own reads never happen either.
		rt := stalledThenNotFoundTransport()
		dyn, err := dynamic.NewForConfig(&rest.Config{Host: "http://stalled.test", Transport: rt})
		if err != nil {
			t.Fatal(err)
		}
		client, cs := daemonResyncWorld(t, 2)
		client.Dynamic = dyn
		start := time.Now()
		err = waitForControllerConfigResync(ctx, client, slog.New(slog.DiscardHandler), daemonWorldNodes, 0, 100*time.Millisecond)
		if err == nil || !strings.Contains(err.Error(), "never appeared") {
			t.Fatalf("waitForControllerConfigResync(late NotFound) = %v, want the timeout refusal", err)
		}
		if countDeleteActions(t, cs) != 0 {
			t.Errorf("daemon pod deletes after a post-deadline observation: %d, want 0", countDeleteActions(t, cs))
		}
		for _, action := range cs.Actions() {
			if action.GetVerb() == "list" && action.GetResource().Resource == "pods" {
				t.Errorf("recovery was entered on a post-deadline observation: %s", action)
			}
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Errorf("100 ms timeout took %s; the stalled read was not abandoned at the deadline", elapsed)
		}
	})

	t.Run("a pod LIST that decodes after the deadline deletes nothing", func(t *testing.T) {
		// The LIST starts inside the budget, holds past the deadline,
		// and then returns the complete crash-looping cohort — the
		// decoded-late observation. Recovery runs (the LIST happened),
		// but no delete may be issued on it.
		client, cs := daemonResyncWorld(t, 2)
		var lists int
		cs.PrependReactor("list", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
			lists++
			time.Sleep(400 * time.Millisecond)
			return false, nil, nil
		})
		refusePodDeletes(t, cs)
		err := waitForControllerConfigResync(ctx, client, slog.New(slog.DiscardHandler), daemonWorldNodes, 0, 100*time.Millisecond)
		if err == nil || !strings.Contains(err.Error(), "never appeared") {
			t.Fatalf("waitForControllerConfigResync(late LIST) = %v, want the timeout refusal", err)
		}
		if lists == 0 {
			t.Fatal("the daemon pods were never listed; the test did not stage a late LIST")
		}
		if countDeleteActions(t, cs) != 0 {
			t.Errorf("daemon pod deletes on a cohort decoded after the deadline: %d, want 0", countDeleteActions(t, cs))
		}
	})

	t.Run("the deadline expiring between deletes stops the attempt", func(t *testing.T) {
		// The first delete starts inside the budget and completes
		// after the deadline has fired; the second pod must not be
		// deleted on the expired budget.
		client, cs := daemonResyncWorld(t, 2)
		var deletes int
		cs.PrependReactor("delete", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
			deletes++
			if deletes == 1 {
				time.Sleep(400 * time.Millisecond)
			}
			return false, nil, nil
		})
		err := waitForControllerConfigResync(ctx, client, slog.New(slog.DiscardHandler), daemonWorldNodes, 0, 100*time.Millisecond)
		if err == nil || !strings.Contains(err.Error(), "never appeared") {
			t.Fatalf("waitForControllerConfigResync(expiry between deletes) = %v, want the timeout refusal", err)
		}
		if deletes != 1 || countDeleteActions(t, cs) != 1 {
			t.Fatalf("daemon pod deletes = %d (actions %d), want exactly the one that started inside the budget", deletes, countDeleteActions(t, cs))
		}
		var gone, kept string
		for _, name := range []string{"daemon-a", "daemon-b"} {
			_, getErr := cs.Tracker().Get(podsGVR, OperatorNamespace, name)
			switch {
			case apierrors.IsNotFound(getErr):
				gone = name
			case getErr == nil:
				kept = name
			default:
				t.Fatalf("re-reading the pod %s: %v", name, getErr)
			}
		}
		if gone == "" || kept == "" {
			t.Errorf("after the interrupted attempt, gone = %q, kept = %q; want exactly one pod deleted and its peer left", gone, kept)
		}
	})
}

// stalledThenFoundTransport serves one answer for every request: it
// holds the response until the request's context ends, then returns
// the ControllerConfig existing — the late success the wait must
// refuse.
func stalledThenFoundTransport(t *testing.T) http.RoundTripper {
	t.Helper()
	body := `{"apiVersion":"machineconfiguration.openshift.io/v1","kind":"ControllerConfig",` +
		`"metadata":{"name":"` + ControllerConfigName + `"}}`
	return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// stalledThenNotFoundTransport serves one answer for every request:
// it holds the response until the request's context ends — the
// deadline firing while the read is in flight — and then answers
// NotFound: the observation decoded after cancellation must not
// authorize recovery.
func stalledThenNotFoundTransport() http.RoundTripper {
	body := `{"kind":"Status","apiVersion":"v1","status":"Failure",` +
		`"reason":"NotFound","code":404,"message":"controllerconfigs not found"}`
	return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
}

// countDeleteActions counts the pod deletes the fake clientset
// served, straight from its action log.
func countDeleteActions(t *testing.T, cs *fake.Clientset) int {
	t.Helper()
	deletes := 0
	for _, action := range cs.Actions() {
		if action.GetVerb() == "delete" && action.GetResource().Resource == "pods" {
			deletes++
		}
	}
	return deletes
}
