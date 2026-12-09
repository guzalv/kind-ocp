package stackrox

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/guzalv/kind-ocp/internal/kube"
)

// The oracle: the expected role set is the union over pools the MCO
// counted (machineCount ≥ 1) of nodeSelector role keys and
// machineConfigSelector role values — the discovery's own rule, read
// from the merged PR's RolesFromMachineConfigPool and pinned here so
// the proof and the consumer cannot drift apart silently.
func TestExpectedNodeRoles(t *testing.T) {
	pool := func(mutate func(map[string]any)) map[string]any {
		object := map[string]any{
			"apiVersion": "machineconfiguration.openshift.io/v1",
			"kind":       "MachineConfigPool",
			"metadata":   map[string]any{"name": "pool"},
			"spec": map[string]any{
				"machineConfigSelector": map[string]any{
					"matchLabels": map[string]any{machineConfigRoleLabel: "worker"},
				},
				"nodeSelector": map[string]any{
					"matchLabels": map[string]any{nodeRoleLabelPrefix + "worker": ""},
				},
			},
		}
		mutate(object)
		return object
	}
	withStatus := func(object map[string]any, count int64) map[string]any {
		object["status"] = map[string]any{"machineCount": count}
		return object
	}
	unstructuredPool := func(object map[string]any) unstructured.Unstructured {
		return unstructured.Unstructured{Object: object}
	}

	cases := []struct {
		name  string
		pools []map[string]any
		want  string
	}{
		{
			name: "the standing shape: master and worker pools, each counting one machine",
			pools: []map[string]any{
				withStatus(pool(func(map[string]any) {}), 1),
				pool(func(object map[string]any) {
					object["metadata"].(map[string]any)["name"] = masterPoolName
					object["spec"].(map[string]any)["machineConfigSelector"].(map[string]any)["matchLabels"].(map[string]any)[machineConfigRoleLabel] = "master"
					object["spec"].(map[string]any)["nodeSelector"].(map[string]any)["matchLabels"].(map[string]any)[nodeRoleLabelPrefix+"worker"] = nodeRoleLabelPrefix + "master"
				}),
			},
			// The second pool carries no status: it contributes nothing.
			want: "worker",
		},
		{
			name: "an uncounted custom pool contributes nothing",
			pools: []map[string]any{
				withStatus(pool(func(object map[string]any) {
					object["spec"].(map[string]any)["nodeSelector"].(map[string]any)["matchLabels"].(map[string]any)[nodeRoleLabelPrefix+"infra"] = ""
				}), 0),
			},
			want: "",
		},
		{
			name: "a counted custom pool re-contributes worker through its MC selector",
			pools: []map[string]any{
				withStatus(pool(func(object map[string]any) {
					object["spec"].(map[string]any)["nodeSelector"].(map[string]any)["matchLabels"].(map[string]any)[nodeRoleLabelPrefix+"infra"] = ""
				}), 1),
			},
			want: "infra,worker",
		},
		{
			name: "a pool whose nodeSelector references no role label still contributes its MC role",
			pools: []map[string]any{
				withStatus(pool(func(object map[string]any) {
					object["spec"].(map[string]any)["nodeSelector"] = map[string]any{
						"matchLabels": map[string]any{"other": "label"},
					}
				}), 1),
			},
			want: "worker",
		},
		{
			name: "nodeSelector In and Exists expressions contribute their keys, negative operators nothing",
			pools: []map[string]any{
				withStatus(pool(func(object map[string]any) {
					object["spec"].(map[string]any)["nodeSelector"] = map[string]any{
						"matchExpressions": []any{
							map[string]any{"key": nodeRoleLabelPrefix + "infra", "operator": "In", "values": []any{""}},
							map[string]any{"key": nodeRoleLabelPrefix + "storage", "operator": "Exists"},
							map[string]any{"key": nodeRoleLabelPrefix + "edge", "operator": "NotIn", "values": []any{""}},
						},
					}
				}), 3),
			},
			want: "infra,storage,worker",
		},
		{
			name: "machineConfigSelector In expressions contribute their values",
			pools: []map[string]any{
				withStatus(pool(func(object map[string]any) {
					object["spec"].(map[string]any)["machineConfigSelector"] = map[string]any{
						"matchExpressions": []any{
							map[string]any{"key": machineConfigRoleLabel, "operator": "In", "values": []any{"worker", "infra"}},
						},
					}
				}), 1),
			},
			want: "infra,worker",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pools := make([]unstructured.Unstructured, 0, len(tc.pools))
			for _, object := range tc.pools {
				pools = append(pools, unstructuredPool(object))
			}
			got := strings.Join(expectedNodeRoles(pools), ",")
			if got != tc.want {
				t.Errorf("expectedNodeRoles = %q, want %q", got, tc.want)
			}
		})
	}
}

// toAny widens a string slice the way the apiserver's JSON decoding
// would, so the unstructured readers the proof uses see the shapes a
// live object carries.
func toAny(values []string) []any {
	out := make([]any, 0, len(values))
	for _, v := range values {
		out = append(out, v)
	}
	return out
}

// The ScanSetting reader: only a sensor-labeled object is Sensor's.
// The roles compare as sets — the Sensor writes them in its own
// order, observed live as [worker master] against the proof's sorted
// expectation.
func TestScanSettingRolesRequiresTheSensorLabels(t *testing.T) {
	sensorLabels := map[string]any{
		sensorLabelName:      stackroxLabelValue,
		sensorLabelManagedBy: sensorLabelValue,
		sensorLabelCreatedBy: sensorLabelValue,
	}
	scanSetting := func(labels map[string]any, roles ...string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "compliance.openshift.io/v1alpha1",
			"kind":       "ScanSetting",
			"metadata":   map[string]any{"name": "ss", "namespace": complianceNamespace, "labels": labels},
			"roles":      toAny(roles),
		}}
	}
	if got := scanSettingRoles(scanSetting(sensorLabels, "master", "worker")); strings.Join(got, ",") != "master,worker" {
		t.Errorf("scanSettingRoles = %v, want [master worker]", got)
	}
	if got := scanSettingRoles(scanSetting(map[string]any{"other": "labels"}, "master")); got != nil {
		t.Errorf("scanSettingRoles on a foreign-labeled object = %v, want nil", got)
	}
	if !rolesEqual([]string{"worker", "master"}, []string{"master", "worker"}) {
		t.Error("rolesEqual is order-sensitive: the Sensor's map-iteration order must compare as the same set")
	}
	if rolesEqual([]string{"master"}, []string{"master", "worker"}) {
		t.Error("rolesEqual passed different-sized sets")
	}
}

// The probe pool's shape: a worker-inheriting MC selector (the MCO's
// custom-pool admission policy) and a probe-owned node role key.
func TestProbePoolShape(t *testing.T) {
	l := newPoolLifecycle(nil, "worker-node", "scan")
	pool := l.probePool(l.roleKeyA)
	if pool.GetName() != l.pool || !strings.HasPrefix(l.pool, probePoolPrefix) {
		t.Errorf("pool name = %q, want the %s-prefixed probe name", pool.GetName(), probePoolPrefix)
	}
	if got := pool.GetLabels()[probePoolLabelKey]; got != l.pool {
		t.Errorf("probe label = %q, want the pool's own name", got)
	}
	selector, found, err := unstructured.NestedMap(pool.Object, "spec", "machineConfigSelector", "matchLabels")
	if err != nil || !found || selector[machineConfigRoleLabel] != "worker" {
		t.Errorf("the MC selector = %v (found %v, err %v), want the worker-inheriting policy", selector, found, err)
	}
	nodeSelector, _, _ := unstructured.NestedStringMap(pool.Object, "spec", "nodeSelector", "matchLabels")
	if len(nodeSelector) != 1 {
		t.Errorf("the node selector = %v, want exactly the probe's own role key", nodeSelector)
	}
	if _, ok := nodeSelector[l.roleKeyA]; !ok {
		t.Errorf("the node selector = %v, want the probe's role key %q", nodeSelector, l.roleKeyA)
	}
	if l.roleKeyB == l.roleKeyA || !strings.HasPrefix(l.roleKeyB, l.roleKeyA) {
		t.Errorf("the second role key %q must differ from and extend the first %q", l.roleKeyB, l.roleKeyA)
	}
}

// fakeLifecycleWorld builds the fake clients one lifecycle test runs
// against, with the standing pool state staged.
func fakeLifecycleWorld(t *testing.T) (*poolLifecycle, *k8stesting.Fake, *kfake.Clientset) {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, gvr := range []schema.GroupVersionResource{machineConfigPoolGVR, scanSettingGVR} {
		scheme.AddKnownTypeWithName(gvr.GroupVersion().WithKind("List"), &unstructured.UnstructuredList{})
	}
	dyn := dynamicfake.NewSimpleDynamicClient(scheme,
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": machineConfigPoolGVR.GroupVersion().String(),
			"kind":       "MachineConfigPool",
			"metadata":   map[string]any{"name": masterPoolName},
			"spec": map[string]any{
				"machineConfigSelector": map[string]any{"matchLabels": map[string]any{machineConfigRoleLabel: "master"}},
				"nodeSelector":          map[string]any{"matchLabels": map[string]any{nodeRoleLabelPrefix + "master": ""}},
			},
			"status": map[string]any{"machineCount": int64(1)},
		}},
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": machineConfigPoolGVR.GroupVersion().String(),
			"kind":       "MachineConfigPool",
			"metadata":   map[string]any{"name": workerPoolName},
			"spec": map[string]any{
				"machineConfigSelector": map[string]any{"matchLabels": map[string]any{machineConfigRoleLabel: "worker"}},
				"nodeSelector":          map[string]any{"matchLabels": map[string]any{nodeRoleLabelPrefix + "worker": ""}},
			},
			"status": map[string]any{"machineCount": int64(1)},
		}},
	)
	cs := kfake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "worker-node",
		Labels: map[string]string{"node-role.kubernetes.io/worker": ""},
	}})
	// The apiserver assigns every created object a UID; the fake does
	// not. Assign one on create so the lifecycle's UID-preconditioned
	// deletes carry (and check) a real identity.
	dyn.PrependReactor("create", "machineconfigpools", func(action k8stesting.Action) (bool, runtime.Object, error) {
		object := action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured)
		if object.GetUID() == "" {
			object.SetUID(types.UID("probe-pool-uid"))
		}
		return false, nil, nil
	})
	client := &kube.Client{Clientset: cs, Dynamic: dyn}
	l := newPoolLifecycle(client, "worker-node", "scan")
	return l, &dyn.Fake, cs
}

// The pool-count gate names every pool whose count disagrees with what
// the step requires.
func TestPoolCountStateNamesMismatches(t *testing.T) {
	l, _, _ := fakeLifecycleWorld(t)
	ctx := context.Background()
	// Without the probe pool, what the gate must name is its absence,
	// with the worker pool's count carried for the record.
	if ok, why := l.poolCountState(ctx); ok {
		t.Errorf("poolCountState without the probe pool = ok, want its absence named: %s", why)
	} else if !strings.Contains(why, l.pool) {
		t.Errorf("poolCountState's reason = %q, want the missing probe pool named", why)
	}
	if err := stagePool(ctx, l, l.roleKeyA); err != nil {
		t.Fatal(err)
	}
	if ok, why := l.poolCountState(ctx); ok {
		t.Errorf("poolCountState with the uncounted probe pool = ok, want its count named: %s", why)
	} else if !strings.Contains(why, "no status.machineCount") {
		t.Errorf("poolCountState's reason = %q, want the probe pool's missing count named", why)
	}
}

// stagePool creates the probe pool in the fake world, uncounted (the
// fake applies no MCO status).
func stagePool(ctx context.Context, l *poolLifecycle, roleKey string) error {
	_, err := l.client.Dynamic.Resource(machineConfigPoolGVR).Create(ctx, l.probePool(roleKey), metav1.CreateOptions{})
	return err
}

// A failed step still cleans up: the pool is deleted and the node's
// probe labels are nulled, with the delete carrying the UID the create
// returned.
func TestLifecycleCleanupDeletesThePoolAndRestoresTheLabels(t *testing.T) {
	l, _, cs := fakeLifecycleWorld(t)
	ctx := context.Background()
	var patched []map[string]any
	recordNodePatches(t, cs, &patched)
	if err := l.add(ctx); err != nil {
		t.Fatalf("add: %v", err)
	}
	patched = nil
	if err := l.cleanup(ctx); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	_, err := l.client.Dynamic.Resource(machineConfigPoolGVR).Get(ctx, l.pool, metav1.GetOptions{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("the probe pool survived the cleanup: %v", err)
	}
	if len(patched) != 1 {
		t.Fatalf("cleanup issued %d node patches, want 1", len(patched))
	}
	labels, ok := patched[0]["metadata"].(map[string]any)["labels"].(map[string]any)
	if !ok || len(labels) != 2 || labels[l.roleKeyA] != nil || labels[l.roleKeyB] != nil {
		t.Errorf("the cleanup's node patch = %v, want exactly the two probe keys nulled", patched[0])
	}
}

// add labels the node before creating the pool — the order the
// substrate's event-driven counting makes load-bearing. The create
// reactor refuses the pool if the node does not already carry the
// role key, pinning the discipline.
func TestAddLabelsTheNodeBeforeCreatingThePool(t *testing.T) {
	l, fake, cs := fakeLifecycleWorld(t)
	ctx := context.Background()
	fake.PrependReactor("create", "machineconfigpools", func(action k8stesting.Action) (bool, runtime.Object, error) {
		node, err := cs.CoreV1().Nodes().Get(ctx, l.workerNode, metav1.GetOptions{})
		if err != nil {
			return true, nil, err
		}
		if _, ok := node.Labels[l.roleKeyA]; !ok {
			return true, nil, fmt.Errorf("the pool was created before the worker node carried the probe's role key %q", l.roleKeyA)
		}
		return false, nil, nil
	})
	if err := l.add(ctx); err != nil {
		t.Fatalf("add: %v", err)
	}
}

// A delete whose UID precondition names a replaced object is the
// apiserver's refusal, surfaced as the cleanup's problem — never a
// silent pass.
func TestDeletePoolCarriesTheCreatedUID(t *testing.T) {
	l, fake, _ := fakeLifecycleWorld(t)
	ctx := context.Background()
	if err := l.add(ctx); err != nil {
		t.Fatalf("add: %v", err)
	}
	// A replaced pool under the same name: the delete must not remove it.
	replacement := l.probePool(l.roleKeyB)
	replacement.SetName(l.pool)
	if _, err := l.client.Dynamic.Resource(machineConfigPoolGVR).Update(ctx, replacement, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	var gotPreconditions []string
	fake.PrependReactor("delete", "machineconfigpools", func(action k8stesting.Action) (bool, runtime.Object, error) {
		deleteAction := action.(k8stesting.DeleteAction)
		if preconditions := deleteAction.GetDeleteOptions().Preconditions; preconditions != nil && preconditions.UID != nil {
			gotPreconditions = append(gotPreconditions, string(*preconditions.UID))
		}
		return false, nil, nil
	})
	if err := l.deletePool(ctx); err != nil {
		t.Fatalf("deletePool: %v", err)
	}
	if len(gotPreconditions) == 0 || gotPreconditions[0] != string(l.poolUID) {
		t.Errorf("the delete's UID preconditions = %v, want the create-returned %q", gotPreconditions, l.poolUID)
	}
}

// The role-key change relabels the node and then moves the pool's
// node selector: the old key nulled and the new key set in one patch
// (before any selector reads it), the selector moved to the new key
// after.
func TestChangeRoleKeyMovesTheSelectorAndTheLabels(t *testing.T) {
	l, _, cs := fakeLifecycleWorld(t)
	ctx := context.Background()
	var patched []map[string]any
	recordNodePatches(t, cs, &patched)
	if err := l.add(ctx); err != nil {
		t.Fatalf("add: %v", err)
	}
	patched = nil
	if err := l.changeRoleKey(ctx); err != nil {
		t.Fatalf("changeRoleKey: %v", err)
	}
	pool, err := l.client.Dynamic.Resource(machineConfigPoolGVR).Get(ctx, l.pool, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	selector, _, _ := unstructured.NestedStringMap(pool.Object, "spec", "nodeSelector", "matchLabels")
	if len(selector) != 1 || selector[l.roleKeyB] != "" {
		t.Errorf("the changed pool's node selector = %v, want only the second role key", selector)
	}
	if len(patched) != 1 {
		t.Fatalf("changeRoleKey issued %d node patches, want 1", len(patched))
	}
	labels := patched[0]["metadata"].(map[string]any)["labels"].(map[string]any)
	if len(labels) != 2 || labels[l.roleKeyA] != nil || labels[l.roleKeyB] != "" {
		t.Errorf("the relabel patch = %v, want the old key nulled and the new key set", labels)
	}
}

// A conflict on the pool update (the MCO's status writes) is retried,
// not fatal.
func TestUpdatePoolSelectorRetriesOnConflict(t *testing.T) {
	l, fake, _ := fakeLifecycleWorld(t)
	ctx := context.Background()
	if err := l.add(ctx); err != nil {
		t.Fatalf("add: %v", err)
	}
	conflicts := 0
	fake.PrependReactor("update", "machineconfigpools", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if conflicts == 0 {
			conflicts++
			return true, nil, apierrors.NewConflict(schema.GroupResource{Group: machineConfigPoolGVR.Group, Resource: "machineconfigpools"}, l.pool, nil)
		}
		return false, nil, nil
	})
	if err := l.updatePoolSelector(ctx, l.roleKeyB); err != nil {
		t.Fatalf("updatePoolSelector through a conflict: %v", err)
	}
	if conflicts != 1 {
		t.Errorf("conflicts served = %d, want the first update refused and the retried one accepted", conflicts)
	}
}

// stageRenamedPool rewrites the probe pool the way the apiserver and
// the MCO would after the role-key change: the spec's selector moved
// to the second key, the apiserver bumped metadata.generation, and
// the status carries exactly what the caller names — the fake applies
// neither, so the test stages the pairing the gate must judge.
func stageRenamedPool(ctx context.Context, l *poolLifecycle, status map[string]any, generation int64) error {
	pool, err := l.client.Dynamic.Resource(machineConfigPoolGVR).Get(ctx, l.pool, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if err := unstructured.SetNestedMap(pool.Object, map[string]any{
		"matchLabels": map[string]any{l.roleKeyB: ""},
	}, "spec", "nodeSelector"); err != nil {
		return err
	}
	if err := unstructured.SetNestedField(pool.Object, generation, "metadata", "generation"); err != nil {
		return err
	}
	pool.Object["status"] = status
	_, err = l.client.Dynamic.Resource(machineConfigPoolGVR).Update(ctx, pool, metav1.UpdateOptions{})
	return err
}

// The custom pool's count is accepted only with the generation it was
// computed for. After the selector moves, the pool can expose the new
// spec with the previous generation's count — the apiserver bumps the
// generation at the update, the MCO writes observedGeneration and the
// count together, later — and that pairing would let the role-key
// change pass on the add step's count. The gate must reject the
// stale pairing and accept the refreshed one.
func TestPoolCountStateRequiresTheCountedGeneration(t *testing.T) {
	l, _, _ := fakeLifecycleWorld(t)
	ctx := context.Background()
	if err := l.add(ctx); err != nil {
		t.Fatalf("add: %v", err)
	}
	// The stale pairing: the new selector at generation 2, the count
	// the MCO computed for generation 1.
	if err := stageRenamedPool(ctx, l, map[string]any{
		"machineCount":       int64(1),
		"observedGeneration": int64(1),
	}, 2); err != nil {
		t.Fatal(err)
	}
	if ok, why := l.poolCountState(ctx); ok {
		t.Fatal("poolCountState accepted a count computed for the previous generation")
	} else if !strings.Contains(why, "generation") {
		t.Errorf("poolCountState's reason = %q, want the stale generation named", why)
	}
	// The refreshed pairing: the MCO recomputed the status for
	// generation 2 — the count is now the new selector's own.
	if err := stageRenamedPool(ctx, l, map[string]any{
		"machineCount":       int64(1),
		"observedGeneration": int64(2),
	}, 2); err != nil {
		t.Fatal(err)
	}
	if ok, why := l.poolCountState(ctx); !ok {
		t.Errorf("poolCountState rejected the refreshed count: %s", why)
	}
}

// The role-key change's pool update is issued only when the node
// carries the new role key and not the old one: the update event is
// what re-counts the pool on this substrate, so the node must already
// carry the new key when that count runs — the same discipline the
// add step's create reactor pins, asserted here at the update.
func TestChangeRoleKeyLabelsTheNodeBeforeTheSelectorUpdate(t *testing.T) {
	l, fake, cs := fakeLifecycleWorld(t)
	ctx := context.Background()
	if err := l.add(ctx); err != nil {
		t.Fatalf("add: %v", err)
	}
	fake.PrependReactor("update", "machineconfigpools", func(action k8stesting.Action) (bool, runtime.Object, error) {
		node, err := cs.CoreV1().Nodes().Get(ctx, l.workerNode, metav1.GetOptions{})
		if err != nil {
			return true, nil, err
		}
		if _, old := node.Labels[l.roleKeyA]; old {
			return true, nil, fmt.Errorf("the pool's selector was updated while the node still carried the old role key %q", l.roleKeyA)
		}
		if _, fresh := node.Labels[l.roleKeyB]; !fresh {
			return true, nil, fmt.Errorf("the pool's selector was updated before the node carried the new role key %q", l.roleKeyB)
		}
		return false, nil, nil
	})
	if err := l.changeRoleKey(ctx); err != nil {
		t.Fatalf("changeRoleKey: %v", err)
	}
}

// A ScanSetting that exists but is not sensor-written is a named
// refusal, never a roles reading.
func TestReadScanSettingRefusesForeignLabels(t *testing.T) {
	l, _, _ := fakeLifecycleWorld(t)
	ctx := context.Background()
	foreign := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": scanSettingGVR.GroupVersion().String(),
		"kind":       "ScanSetting",
		"metadata":   map[string]any{"name": l.scanSetting, "namespace": complianceNamespace, "labels": map[string]any{"other": "labels"}},
		"roles":      []any{"master"},
	}}
	if _, err := l.client.Dynamic.Resource(scanSettingGVR).Namespace(complianceNamespace).Create(ctx, foreign, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.readScanSetting(ctx); err == nil || !strings.Contains(err.Error(), "Sensor's labels") {
		t.Errorf("readScanSetting on a foreign-labeled object = %v, want the sensor-labels refusal", err)
	}
}

// recordNodePatches records the node patches issued through cs,
// decoded from their JSON bodies, and lets the fake's own tracker
// apply them.
func recordNodePatches(t *testing.T, cs *kfake.Clientset, patched *[]map[string]any) {
	t.Helper()
	cs.PrependReactor("patch", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		patchAction := action.(k8stesting.PatchActionImpl)
		decoded := map[string]any{}
		if err := json.Unmarshal(patchAction.GetPatch(), &decoded); err != nil {
			t.Fatalf("decoding the recorded node patch %s: %v", patchAction.GetPatch(), err)
		}
		*patched = append(*patched, decoded)
		return false, nil, nil
	})
}
