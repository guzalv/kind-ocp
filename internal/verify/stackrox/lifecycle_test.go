package stackrox

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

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
	if ok, why := l.poolCountState(ctx, 1); ok {
		t.Errorf("poolCountState without the probe pool = ok, want its absence named: %s", why)
	} else if !strings.Contains(why, l.pool) {
		t.Errorf("poolCountState's reason = %q, want the missing probe pool named", why)
	}
	if err := stagePool(ctx, l, l.roleKeyA); err != nil {
		t.Fatal(err)
	}
	if ok, why := l.poolCountState(ctx, 1); ok {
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

// stagePoolState rewrites the probe pool the way the apiserver and the
// MCO would after a change the caller names: the spec's selector at
// the given role key, the generation the apiserver assigns, and the
// status the MCO wrote — the fake applies none of these, so the test
// stages the pairing the gate must judge.
func stagePoolState(ctx context.Context, l *poolLifecycle, roleKey string, status map[string]any, generation int64) error {
	pool, err := l.client.Dynamic.Resource(machineConfigPoolGVR).Get(ctx, l.pool, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if err := unstructured.SetNestedMap(pool.Object, map[string]any{
		"matchLabels": map[string]any{roleKey: ""},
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

// The role-key change's first move relabels the node and enqueues the
// pool's recount without touching its selector: one node patch (the
// old key nulled, the new key set), then a metadata-only pool update.
func TestRelabelAndRecountLeavesTheSelectorAlone(t *testing.T) {
	l, _, cs := fakeLifecycleWorld(t)
	ctx := context.Background()
	var patched []map[string]any
	recordNodePatches(t, cs, &patched)
	if err := l.add(ctx); err != nil {
		t.Fatalf("add: %v", err)
	}
	patched = nil
	if err := l.relabelAndRecount(ctx); err != nil {
		t.Fatalf("relabelAndRecount: %v", err)
	}
	if len(patched) != 1 {
		t.Fatalf("relabelAndRecount issued %d node patches, want 1", len(patched))
	}
	labels := patched[0]["metadata"].(map[string]any)["labels"].(map[string]any)
	if len(labels) != 2 || labels[l.roleKeyA] != nil || labels[l.roleKeyB] != "" {
		t.Errorf("the relabel patch = %v, want the old key nulled and the new key set", labels)
	}
	pool, err := l.client.Dynamic.Resource(machineConfigPoolGVR).Get(ctx, l.pool, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	selector, _, _ := unstructured.NestedStringMap(pool.Object, "spec", "nodeSelector", "matchLabels")
	if len(selector) != 1 || selector[l.roleKeyA] != "" {
		t.Errorf("the pool's node selector = %v, want the first role key untouched by the recount", selector)
	}
	if got := pool.GetAnnotations()[recountAnnotationKey]; got != l.roleKeyB {
		t.Errorf("the recount annotation = %q, want the second role key %q", got, l.roleKeyB)
	}
}

// The relabel comes before the recount annotation: the annotation is
// what enqueues the count (the pool watch enqueues every pool update
// unconditionally), so the node must already carry the new key and
// lack the old one when that count runs — the same discipline the add
// step's create reactor pins, asserted here at the annotation update.
func TestRelabelPrecedesTheRecountEnqueue(t *testing.T) {
	l, fake, cs := fakeLifecycleWorld(t)
	ctx := context.Background()
	if err := l.add(ctx); err != nil {
		t.Fatalf("add: %v", err)
	}
	fake.PrependReactor("update", "machineconfigpools", func(action k8stesting.Action) (bool, runtime.Object, error) {
		pool := action.(k8stesting.UpdateAction).GetObject().(*unstructured.Unstructured)
		if pool.GetName() != l.pool {
			return false, nil, nil
		}
		if _, recounted := pool.GetAnnotations()[recountAnnotationKey]; !recounted {
			return false, nil, nil
		}
		node, err := cs.CoreV1().Nodes().Get(ctx, l.workerNode, metav1.GetOptions{})
		if err != nil {
			return true, nil, err
		}
		if _, old := node.Labels[l.roleKeyA]; old {
			return true, nil, fmt.Errorf("the recount was enqueued while the node still carried the old role key %q", l.roleKeyA)
		}
		if _, fresh := node.Labels[l.roleKeyB]; !fresh {
			return true, nil, fmt.Errorf("the recount was enqueued before the node carried the new role key %q", l.roleKeyB)
		}
		return false, nil, nil
	})
	if err := l.relabelAndRecount(ctx); err != nil {
		t.Fatalf("relabelAndRecount: %v", err)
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

// The counting gates consult the count alone: no generation pairing
// can prove which selector produced a machineCount — the pinned
// controller selects the nodes from the pool its sync read at its
// start but stamps the generation from a fresh read at write time —
// so the reviewer's dangerous pairing (the old selector's count of
// one, the new generation stamped over it) passes the counting gate
// in isolation, exactly as the refreshed pairing the previous round's
// generation gate demanded would. The role-key change's soundness is
// the observed zero in front of that gate
// (TestRoleKeyChangePinsOnTheOldSelectorsZero), never a field check
// on the object.
func TestPoolCountStateGatesOnTheCountAlone(t *testing.T) {
	l, _, _ := fakeLifecycleWorld(t)
	ctx := context.Background()
	if err := l.add(ctx); err != nil {
		t.Fatalf("add: %v", err)
	}
	// The reviewer's pairing: the new selector at generation 2, the
	// count the old selector produced, the observed generation
	// covering the spec.
	if err := stagePoolState(ctx, l, l.roleKeyB, map[string]any{
		"machineCount":       int64(1),
		"observedGeneration": int64(2),
	}, 2); err != nil {
		t.Fatal(err)
	}
	if ok, why := l.poolCountState(ctx, 1); !ok {
		t.Errorf("the counting gate refused the pairing: %s — the premise of the sequencing regression is that it takes it", why)
	}
	if ok, why := l.poolCountState(ctx, 0); ok {
		t.Errorf("the zero gate accepted a count of one: %s", why)
	}
	// The old selector's real zero — whatever generation carries it —
	// is what the first phase waits for.
	if err := stagePoolState(ctx, l, l.roleKeyA, map[string]any{
		"machineCount":       int64(0),
		"observedGeneration": int64(1),
	}, 1); err != nil {
		t.Fatal(err)
	}
	if ok, why := l.poolCountState(ctx, 0); !ok {
		t.Errorf("the zero gate refused the old selector's zero: %s", why)
	}
}

// The regression for the second review round's false acceptance: a
// controller that never recounts to zero — whose status writes keep
// the count the old selector produced, and stamp that count with the
// new generation once the selector has moved (the read-order race the
// reviewer demonstrated on the pinned source) — must not carry the
// role-key change to the Sensor's judgment. The ScanSetting is staged
// to agree with the racy object, so a flow that judged the Sensor on
// the stale count would converge and pass; the fixed flow stops at
// the old selector's zero, which no sync that selected the node under
// the old key can produce, and never moves the selector.
func TestRoleKeyChangePinsOnTheOldSelectorsZero(t *testing.T) {
	l, fake, _ := fakeLifecycleWorld(t)
	ctx := context.Background()
	if err := l.add(ctx); err != nil {
		t.Fatalf("add: %v", err)
	}
	// The racy controller: every pool update keeps the count of one,
	// and once the selector has moved, the new generation is stamped
	// over it.
	fake.PrependReactor("update", "machineconfigpools", func(action k8stesting.Action) (bool, runtime.Object, error) {
		pool := action.(k8stesting.UpdateAction).GetObject().(*unstructured.Unstructured)
		if pool.GetName() != l.pool {
			return false, nil, nil
		}
		status := map[string]any{"machineCount": int64(1), "observedGeneration": int64(1)}
		selector, _, _ := unstructured.NestedStringMap(pool.Object, "spec", "nodeSelector", "matchLabels")
		if _, moved := selector[l.roleKeyB]; moved {
			if err := unstructured.SetNestedField(pool.Object, int64(2), "metadata", "generation"); err != nil {
				return true, nil, err
			}
			status["observedGeneration"] = int64(2)
		}
		pool.Object["status"] = status
		return false, nil, nil
	})
	// The Sensor's own view of the racy object: the roles it would
	// report if it read the pool the race produced.
	scanSetting := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": scanSettingGVR.GroupVersion().String(),
		"kind":       "ScanSetting",
		"metadata": map[string]any{
			"name":      l.scanSetting,
			"namespace": complianceNamespace,
			"labels": map[string]any{
				sensorLabelName:      stackroxLabelValue,
				sensorLabelManagedBy: sensorLabelValue,
				sensorLabelCreatedBy: sensorLabelValue,
			},
		},
		"roles": toAny([]string{l.roleB, "master", "worker"}),
	}}
	if _, err := l.client.Dynamic.Resource(scanSettingGVR).Namespace(complianceNamespace).Create(ctx, scanSetting, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	// A budget far short of the gate's own: the zero never arrives in
	// this world, so the wait must fail on the context, not the
	// minutes-long settle budget.
	shortCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	err := l.step(shortCtx, discardLogger(), "role-key change", l.rename, l.waitForPoolCountingTheNode, []string{"master", l.roleB, "worker"})
	if err == nil {
		t.Fatal("the role-key change passed on the old selector's count — the zero gate did not hold")
	}
	if !strings.Contains(err.Error(), "recount to zero") {
		t.Errorf("the step failed elsewhere than the zero gate: %v", err)
	}
	pool, getErr := l.client.Dynamic.Resource(machineConfigPoolGVR).Get(ctx, l.pool, metav1.GetOptions{})
	if getErr != nil {
		t.Fatal(getErr)
	}
	selector, _, _ := unstructured.NestedStringMap(pool.Object, "spec", "nodeSelector", "matchLabels")
	if _, still := selector[l.roleKeyA]; !still {
		t.Errorf("the selector moved to %v before the old selector's zero was observed", selector)
	}
}

// The role-key change on a controller that recounts honestly: the
// annotation bump the rename's first move writes publishes the old
// selector's zero (the node was relabeled first), the selector move
// the rename ends with publishes the new selector's one at the
// generation the move assigned, and the step then judges the Sensor
// on the live pools and converges.
func TestRoleKeyChangeRecountsThroughZeroToTheNewSelector(t *testing.T) {
	l, fake, _ := fakeLifecycleWorld(t)
	ctx := context.Background()
	if err := l.add(ctx); err != nil {
		t.Fatalf("add: %v", err)
	}
	// The add step's settled state: the first selector counts one.
	if err := stagePoolState(ctx, l, l.roleKeyA, map[string]any{
		"machineCount":       int64(1),
		"observedGeneration": int64(1),
	}, 1); err != nil {
		t.Fatal(err)
	}
	// The honest controller, staged as the status writes the phases'
	// own updates trigger: an update still carrying the first
	// selector recounts under it (the relabeled node no longer
	// matches: zero), one carrying the second selector recounts under
	// that (the node matches: one, at the generation the selector
	// move bumped the pool to).
	fake.PrependReactor("update", "machineconfigpools", func(action k8stesting.Action) (bool, runtime.Object, error) {
		pool := action.(k8stesting.UpdateAction).GetObject().(*unstructured.Unstructured)
		if pool.GetName() != l.pool {
			return false, nil, nil
		}
		selector, _, _ := unstructured.NestedStringMap(pool.Object, "spec", "nodeSelector", "matchLabels")
		_, first := selector[l.roleKeyA]
		_, second := selector[l.roleKeyB]
		switch {
		case first:
			pool.Object["status"] = map[string]any{"machineCount": int64(0), "observedGeneration": int64(1)}
		case second:
			if err := unstructured.SetNestedField(pool.Object, int64(2), "metadata", "generation"); err != nil {
				return true, nil, err
			}
			pool.Object["status"] = map[string]any{"machineCount": int64(1), "observedGeneration": int64(2)}
		default:
			return true, nil, fmt.Errorf("unexpected node selector %v", selector)
		}
		return false, nil, nil
	})
	scanSetting := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": scanSettingGVR.GroupVersion().String(),
		"kind":       "ScanSetting",
		"metadata": map[string]any{
			"name":      l.scanSetting,
			"namespace": complianceNamespace,
			"labels": map[string]any{
				sensorLabelName:      stackroxLabelValue,
				sensorLabelManagedBy: sensorLabelValue,
				sensorLabelCreatedBy: sensorLabelValue,
			},
		},
		"roles": toAny([]string{"master", l.roleB, "worker"}),
	}}
	if _, err := l.client.Dynamic.Resource(scanSettingGVR).Namespace(complianceNamespace).Create(ctx, scanSetting, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := l.step(ctx, discardLogger(), "role-key change", l.rename, l.waitForPoolCountingTheNode, []string{"master", l.roleB, "worker"}); err != nil {
		t.Fatalf("the role-key change through the observed zero: %v", err)
	}
}

// discardLogger keeps the step's progress logs out of the test's
// output.
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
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
