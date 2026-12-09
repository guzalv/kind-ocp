package stackrox

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/guzalv/kind-ocp/internal/kube"
)

// The custom-pool lifecycle: the consumer contract's own words, driven
// live on the Sensor cluster's dual-labeled worker node. The pool is
// probe-owned (a unique token-derived name, a worker-inheriting
// machineConfigSelector per the MCO's custom-pool admission policy),
// the node's role labels are patched to exactly the probe's own keys,
// and every expected role set is computed from the live pools — never
// asserted from a hand-written expectation alone: the substrate gate
// reads the pools' real machineCounts first, and only a pool the real
// MCO counted (machineCount ≥ 1) contributes roles. Nothing is
// weakened to force a pass: if the MCO does not count the node, the
// step fails as a STOP with the pool state in the message.

// The API shapes the lifecycle drives. The MachineConfigPool is the
// machine-config layer's served contract; the ScanSetting is the
// Compliance Operator's, and its roles field is top-level (the CRD
// inlines its settings — `roles`, not `spec.roles`).
var (
	machineConfigPoolGVR = schema.GroupVersionResource{
		Group: "machineconfiguration.openshift.io", Version: "v1", Resource: "machineconfigpools",
	}
	scanSettingGVR = schema.GroupVersionResource{
		Group: "compliance.openshift.io", Version: "v1alpha1", Resource: "scansettings",
	}
)

// The role-label prefix every node role derives from, the label a
// MachineConfigPool's selector uses to select a role's configs, and
// the names the lifecycle reads — the two key forms Sensor's
// discovery reads (its RolesFromMachineConfigPool, consumed as-is).
const (
	nodeRoleLabelPrefix    = "node-role.kubernetes.io/"
	machineConfigRoleLabel = "machineconfiguration.openshift.io/role"
	complianceNamespace    = "openshift-compliance"
	probePoolLabelKey      = "consumer-proof.kind-ocp.io/stackrox"
	probePoolPrefix        = "stackrox-3b-"
	masterPoolName         = "master"
	workerPoolName         = "worker"

	// The three labels and the annotation the Sensor writes on every
	// object it manages: the marker that a ScanSetting is
	// sensor-written, not proof-written.
	sensorLabelName      = "app.kubernetes.io/name"
	sensorLabelManagedBy = "app.kubernetes.io/managed-by"
	sensorLabelCreatedBy = "app.kubernetes.io/created-by"
	sensorLabelValue     = "sensor"
	stackroxLabelValue   = "stackrox"
)

// Wait budgets. Fixed constants, not options: the proof is a gate, and
// its bounds are part of its contract. The pool settle budget matches
// the layer's own five-minute STOP gate; the ScanSetting convergence
// budget covers the Sensor's five-second reconcile debounce and its
// retry backoff with ample headroom.
const (
	poolSettleTimeout          = 5 * time.Minute
	scanSettingConvergeTimeout = 5 * time.Minute
	probeCleanupTimeout        = 3 * time.Minute
)

// expectedNodeRoles computes the contract's expected role set from the
// live pools: the union, over every pool whose status.machineCount is
// at least one, of the node-role label keys its nodeSelector selects
// plus the role values its machineConfigSelector selects. A pool the
// MCO has not counted contributes nothing — the discovery's own rule.
// The result is sorted and deduplicated by construction.
func expectedNodeRoles(pools []unstructured.Unstructured) []string {
	roles := map[string]struct{}{}
	for i := range pools {
		pool := &pools[i]
		count, found, err := unstructured.NestedInt64(pool.Object, "status", "machineCount")
		if err != nil || !found || count < 1 {
			continue
		}
		addSelectorRoles(roles, pool, []string{"spec", "nodeSelector"}, true)
		addSelectorRoles(roles, pool, []string{"spec", "machineConfigSelector"}, false)
	}
	out := make([]string, 0, len(roles))
	for role := range roles {
		out = append(out, role)
	}
	sort.Strings(out)
	return out
}

// addSelectorRoles adds the roles one pool selector contributes: a
// nodeSelector contributes its node-role label keys (matchLabels keys
// and In/Exists expression keys — negative operators select nodes
// without the role and contribute nothing); a machineConfigSelector
// contributes the values of its machineconfiguration.openshift.io/role
// label (matchLabels value and In expression values).
func addSelectorRoles(roles map[string]struct{}, pool *unstructured.Unstructured, fields []string, nodeSelector bool) {
	selector, found, err := unstructured.NestedMap(pool.Object, fields...)
	if err != nil || !found {
		return
	}
	matchLabels, _, _ := unstructured.NestedStringMap(selector, "matchLabels")
	if nodeSelector {
		for key := range matchLabels {
			if role, ok := strings.CutPrefix(key, nodeRoleLabelPrefix); ok && role != "" {
				roles[role] = struct{}{}
			}
		}
	} else if role := matchLabels[machineConfigRoleLabel]; role != "" {
		roles[role] = struct{}{}
	}
	expressions, _, _ := unstructured.NestedSlice(selector, "matchExpressions")
	for _, expression := range expressions {
		req, ok := expression.(map[string]any)
		if !ok {
			continue
		}
		key, _ := req["key"].(string)
		operator, _ := req["operator"].(string)
		if nodeSelector {
			if operator != "In" && operator != "Exists" {
				continue
			}
			if role, ok := strings.CutPrefix(key, nodeRoleLabelPrefix); ok && role != "" {
				roles[role] = struct{}{}
			}
			continue
		}
		if key != machineConfigRoleLabel || operator != "In" {
			continue
		}
		values, _ := req["values"].([]any)
		for _, value := range values {
			if role, ok := value.(string); ok && role != "" {
				roles[role] = struct{}{}
			}
		}
	}
}

// rolesEqual compares two role lists as sets: the Sensor writes the
// roles in its own (map-iteration) order, and the contract is the
// set, not the sequence.
func rolesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	sorted := func(values []string) string {
		out := append([]string(nil), values...)
		sort.Strings(out)
		return strings.Join(out, ",")
	}
	return sorted(a) == sorted(b)
}

// scanSettingRoles reads one ScanSetting's roles and proves the
// object is Sensor's: the three labels the sensor writes on every
// object it manages. A ScanSetting the proof could have written
// itself proves nothing, and the proof never writes one.
func scanSettingRoles(scanSetting *unstructured.Unstructured) []string {
	labels := scanSetting.GetLabels()
	if labels[sensorLabelName] != stackroxLabelValue ||
		labels[sensorLabelManagedBy] != sensorLabelValue ||
		labels[sensorLabelCreatedBy] != sensorLabelValue {
		return nil
	}
	roles, _, _ := unstructured.NestedStringSlice(scanSetting.Object, "roles")
	return roles
}

// poolLifecycle drives one probe-owned custom pool through the
// contract's three steps on one worker node.
type poolLifecycle struct {
	client      *kube.Client
	workerNode  string
	scanSetting string
	pool        string
	poolUID     types.UID
	roleKeyA    string
	roleKeyB    string
	roleA       string
	roleB       string
}

func newPoolLifecycle(client *kube.Client, workerNode, scanSetting string) *poolLifecycle {
	token := probeToken()
	return &poolLifecycle{
		client:      client,
		workerNode:  workerNode,
		scanSetting: scanSetting,
		pool:        probePoolPrefix + token,
		roleKeyA:    nodeRoleLabelPrefix + probePoolPrefix + token,
		roleKeyB:    nodeRoleLabelPrefix + probePoolPrefix + token + "r",
		roleA:       probePoolPrefix + token,
		roleB:       probePoolPrefix + token + "r",
	}
}

// probeToken mints eight lowercase hex characters, the same shape the
// machine-config layer's verify probe uses: unique per run, so no run
// reuses another's keys.
func probeToken() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%08x", time.Now().UnixNano()&0xffffffff)
	}
	return fmt.Sprintf("%x", b)
}

// run drives the lifecycle: add, role-key change, remove. Every step
// first waits for the substrate to reach the step's pool state (the
// MCO's own machineCounts, read live), then computes the expected
// role set from the live pools, requires it to be the step's named
// set, and waits for the Sensor's ScanSetting to converge to exactly
// it. On any failure the cleanup still runs: the pool is deleted
// under its UID and the node's probe labels are removed.
func (l *poolLifecycle) run(ctx context.Context, log *slog.Logger) error {
	steps := []struct {
		name      string
		mutate    func(ctx context.Context) error
		poolState func(ctx context.Context) error
		wantRoles []string
	}{
		{
			name:      "add",
			mutate:    l.add,
			poolState: l.waitForPoolCountingTheNode,
			wantRoles: []string{"master", l.roleA, "worker"},
		},
		{
			name:      "role-key change",
			mutate:    l.changeRoleKey,
			poolState: l.waitForPoolCountingTheNode,
			wantRoles: []string{"master", l.roleB, "worker"},
		},
		{
			name:      "remove",
			mutate:    l.remove,
			poolState: l.waitForPoolGone,
			wantRoles: []string{"master", "worker"},
		},
	}
	for _, step := range steps {
		err := l.step(ctx, log, step.name, step.mutate, step.poolState, step.wantRoles)
		if err == nil {
			continue
		}
		if cleanupErr := l.cleanup(ctx); cleanupErr != nil {
			return errors.Join(fmt.Errorf("the custom-pool lifecycle's %s step: %w", step.name, err),
				fmt.Errorf("the lifecycle also failed to clean up: %w", cleanupErr))
		}
		return fmt.Errorf("the custom-pool lifecycle's %s step: %w", step.name, err)
	}
	return nil
}

// step runs one lifecycle step: the mutation, the substrate gate, the
// oracle check, and the ScanSetting convergence wait.
func (l *poolLifecycle) step(ctx context.Context, log *slog.Logger, name string,
	mutate func(ctx context.Context) error, poolState func(ctx context.Context) error, wantRoles []string) error {
	if err := mutate(ctx); err != nil {
		return err
	}
	if err := poolState(ctx); err != nil {
		return err
	}
	expected, err := l.liveExpectedRoles(ctx)
	if err != nil {
		return err
	}
	if !rolesEqual(expected, wantRoles) {
		return fmt.Errorf("the live pools' expected role set is %v, want %v — the MCO did not count the pools the way this step requires; this is a STOP, never something to force", expected, wantRoles)
	}
	log.Info("waiting for the Sensor's ScanSetting to converge", "step", name, "expected_roles", strings.Join(expected, ","))
	if err := kube.WaitForCondition(ctx, scanSettingConvergeTimeout,
		fmt.Sprintf("the Sensor's %s ScanSetting to report exactly %v", l.scanSetting, expected),
		fmt.Sprintf("the Sensor's %s ScanSetting never converged to the roles its cluster's pools select — the node-role discovery did not track the custom-pool lifecycle", l.scanSetting),
		func(ctx context.Context) (bool, string) {
			roles, err := l.readScanSetting(ctx)
			if err != nil {
				return false, err.Error()
			}
			if rolesEqual(roles, expected) {
				return true, ""
			}
			return false, fmt.Sprintf("the ScanSetting reports %v, want %v", roles, expected)
		}); err != nil {
		return err
	}
	log.Info("the ScanSetting converged", "step", name, "roles", strings.Join(wantRoles, ","))
	return nil
}

// liveExpectedRoles lists the live pools and computes the expected
// role set from them.
func (l *poolLifecycle) liveExpectedRoles(ctx context.Context) ([]string, error) {
	pools, err := l.client.Dynamic.Resource(machineConfigPoolGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing the MachineConfigPools: %w", err)
	}
	return expectedNodeRoles(pools.Items), nil
}

// readScanSetting reads the Sensor-written ScanSetting and returns its
// roles, or a named problem while the Sensor has not applied the scan
// configuration yet.
func (l *poolLifecycle) readScanSetting(ctx context.Context) ([]string, error) {
	scanSetting, err := l.client.Dynamic.Resource(scanSettingGVR).Namespace(complianceNamespace).Get(ctx, l.scanSetting, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, errors.New("the ScanSetting does not exist yet")
		}
		return nil, err
	}
	if roles := scanSettingRoles(scanSetting); roles != nil {
		return roles, nil
	}
	return nil, fmt.Errorf("the %s ScanSetting does not carry the Sensor's labels (%v) — an object the Sensor did not write cannot prove the discovery", l.scanSetting, scanSetting.GetLabels())
}

// waitForPoolCountingTheNode is the add and role-key-change steps'
// substrate gate: the custom pool counts exactly the one worker node
// — its primary pool, since the MCO counts a node only toward its
// primary pool and exactly one custom pool takes precedence over
// worker — computed for the generation its spec now carries (see
// poolCountState for why the generation is load-bearing), and the
// master pool keeps counting the control-plane node. The worker
// pool's count is deliberately NOT gated: on this substrate the
// daemon never writes the node annotations isNodeManaged requires,
// so the MCO's node controller ignores node label updates and the
// worker pool's count only ever moves through node-registration and
// pool-object events — it stays at its last count while the custom
// pool holds the node. The expected-role oracle reads whatever the
// live counts are, so the union is correct either way (the custom
// pool's worker-inheriting MC selector re-contributes "worker"
// beside the stale count); the recorded fidelity limit lives in
// PLAN §15.
func (l *poolLifecycle) waitForPoolCountingTheNode(ctx context.Context) error {
	return kube.WaitForCondition(ctx, poolSettleTimeout,
		fmt.Sprintf("the %s pool to count the worker node", l.pool),
		fmt.Sprintf("the %s pool never counted the worker node — the MCO did not make it the node's primary pool; this is a STOP, never something to force", l.pool),
		func(ctx context.Context) (bool, string) {
			return l.poolCountState(ctx)
		})
}

// waitForPoolGone is the remove step's substrate gate: the pool is
// gone and the worker pool counts its machine again.
func (l *poolLifecycle) waitForPoolGone(ctx context.Context) error {
	return kube.WaitForCondition(ctx, poolSettleTimeout,
		fmt.Sprintf("the %s pool to disappear and the worker pool to count its machine again", l.pool),
		fmt.Sprintf("the %s pool never fully went away — the worker pool never counted its machine back", l.pool),
		func(ctx context.Context) (bool, string) {
			_, err := l.client.Dynamic.Resource(machineConfigPoolGVR).Get(ctx, l.pool, metav1.GetOptions{})
			if err != nil && !apierrors.IsNotFound(err) {
				return false, err.Error()
			}
			if !apierrors.IsNotFound(err) {
				return false, "the pool is still present"
			}
			pool, err := l.client.Dynamic.Resource(machineConfigPoolGVR).Get(ctx, workerPoolName, metav1.GetOptions{})
			if err != nil {
				return false, err.Error()
			}
			count, found, err := unstructured.NestedInt64(pool.Object, "status", "machineCount")
			if err != nil {
				return false, err.Error()
			}
			if !found {
				return false, "the worker pool reports no status.machineCount"
			}
			if count != 1 {
				return false, fmt.Sprintf("the worker pool's status.machineCount = %d, want 1 (the node returned to its primary pool)", count)
			}
			return true, ""
		})
}

// poolCountState reads the pools' machineCounts and reports whether
// the substrate is in the state the add and role-key-change gates
// want: the custom pool counting exactly the one worker node — its
// primary pool, since the MCO counts a node only toward its primary
// pool and exactly one custom pool takes precedence over worker —
// computed for the generation its spec now carries (the generation
// requirement is why this is load-bearing: the apiserver bumps
// metadata.generation the moment the selector update lands, while
// the count stays the previous generation's until the MCO recomputes
// the status — the shape where the pool exposes the new selector
// with a count the new selector never produced, which would let the
// role-key change pass on the add step's count. The pinned MCO's
// node controller writes status.observedGeneration in the same
// update that writes the count — updateStatus sets both from the
// pool it read — so requiring the observed generation to cover the
// spec's proves the count was computed under the selector the proof
// and the Sensor read), and the master pool still counting the
// control-plane node. The worker pool's count is read for the
// message only — on this substrate it does not move with the node's
// labels (see waitForPoolCountingTheNode), so it is never gated.
func (l *poolLifecycle) poolCountState(ctx context.Context) (bool, string) {
	workerCount := "unknown"
	if pool, err := l.client.Dynamic.Resource(machineConfigPoolGVR).Get(ctx, workerPoolName, metav1.GetOptions{}); err != nil {
		if !apierrors.IsNotFound(err) {
			return false, err.Error()
		}
	} else if count, found, err := unstructured.NestedInt64(pool.Object, "status", "machineCount"); err != nil {
		return false, err.Error()
	} else if found {
		workerCount = fmt.Sprintf("%d", count)
	}
	if pool, err := l.client.Dynamic.Resource(machineConfigPoolGVR).Get(ctx, masterPoolName, metav1.GetOptions{}); err != nil {
		return false, err.Error()
	} else if ok, why := poolCountIs(pool, masterPoolName, 1, workerCount); !ok {
		return false, why
	}
	pool, err := l.client.Dynamic.Resource(machineConfigPoolGVR).Get(ctx, l.pool, metav1.GetOptions{})
	if err != nil {
		return false, err.Error()
	}
	if ok, why := poolCountIs(pool, l.pool, 1, workerCount); !ok {
		return false, why
	}
	generation, found, err := unstructured.NestedInt64(pool.Object, "metadata", "generation")
	if err != nil {
		return false, err.Error()
	}
	if !found {
		return false, fmt.Sprintf("the %s pool reports no metadata.generation (the worker pool's count is %s)", l.pool, workerCount)
	}
	observed, found, err := unstructured.NestedInt64(pool.Object, "status", "observedGeneration")
	if err != nil {
		return false, err.Error()
	}
	if !found {
		return false, fmt.Sprintf("the %s pool reports no status.observedGeneration — the MCO has not computed a status for its spec generation %d (the worker pool's count is %s)", l.pool, generation, workerCount)
	}
	if observed < generation {
		return false, fmt.Sprintf("the %s pool's status was computed for generation %d, behind its spec's %d — the count may still be the previous selector's (the worker pool's is %s)", l.pool, observed, generation, workerCount)
	}
	return true, ""
}

// poolCountIs reports whether one pool's status.machineCount is the
// wanted count, naming what it reads otherwise.
func poolCountIs(pool *unstructured.Unstructured, name string, want int, workerCount string) (bool, string) {
	count, found, err := unstructured.NestedInt64(pool.Object, "status", "machineCount")
	if err != nil {
		return false, err.Error()
	}
	if !found {
		return false, fmt.Sprintf("the %s pool reports no status.machineCount (the worker pool's is %s)", name, workerCount)
	}
	if int(count) != want {
		return false, fmt.Sprintf("the %s pool's status.machineCount = %d, want %d (the worker pool's is %s)", name, count, want, workerCount)
	}
	return true, ""
}

// add labels the worker node with the probe's first role key and
// then creates the pool: the node carries both the worker role and
// the probe's custom role — the dual-labeled worker node the
// lifecycle drives — before any pool exists to select it. The order
// is load-bearing on this substrate: the MCO's node controller
// ignores node-label updates (isNodeManaged requires the daemon
// annotation the crash-looping daemon never writes), so a pool's
// count only ever reflects the nodes that carried its selector at
// the pool-object event that triggered the count — labeling first
// makes the pool's own creation-and-render events count the node.
func (l *poolLifecycle) add(ctx context.Context) error {
	if err := l.labelNode(ctx, map[string]any{l.roleKeyA: ""}); err != nil {
		return err
	}
	created, err := l.client.Dynamic.Resource(machineConfigPoolGVR).Create(ctx, l.probePool(l.roleKeyA), metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("creating the %s pool: %w", l.pool, err)
	}
	l.poolUID = created.GetUID()
	return nil
}

// changeRoleKey relabels the node to the second role key and then
// moves the pool's node selector to it: the old role stops being
// selected, the new one starts — the rename the discovery must
// track. The relabel comes first for the same reason add's does: the
// pool's spec update is the event that re-counts it, and the node
// must already carry the new key when that count runs.
func (l *poolLifecycle) changeRoleKey(ctx context.Context) error {
	if err := l.labelNode(ctx, map[string]any{l.roleKeyA: nil, l.roleKeyB: ""}); err != nil {
		return err
	}
	return l.updatePoolSelector(ctx, l.roleKeyB)
}

// remove deletes the pool and the node's probe label: the node
// returns to the worker pool as its primary.
func (l *poolLifecycle) remove(ctx context.Context) error {
	if err := l.deletePool(ctx); err != nil {
		return err
	}
	return l.labelNode(ctx, map[string]any{l.roleKeyB: nil})
}

// probePool builds the probe pool: a worker-inheriting pool (the
// upstream admission policy requires every custom pool's
// machineConfigSelector to match the worker role) selecting the
// probe-owned role key it is given, labeled for identification.
func (l *poolLifecycle) probePool(roleKey string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": machineConfigPoolGVR.GroupVersion().String(),
		"kind":       "MachineConfigPool",
		"metadata": map[string]any{
			"name":   l.pool,
			"labels": map[string]any{probePoolLabelKey: l.pool},
		},
		"spec": map[string]any{
			"machineConfigSelector": map[string]any{
				"matchLabels": map[string]any{machineConfigRoleLabel: "worker"},
			},
			"nodeSelector": map[string]any{
				"matchLabels": map[string]any{roleKey: ""},
			},
		},
	}}
}

// updatePoolSelector moves the pool's nodeSelector to a new role key.
// The MCO writes pool status while the proof holds the object, so the
// update is a read-modify-write retried on conflict under the step's
// own budget.
func (l *poolLifecycle) updatePoolSelector(ctx context.Context, roleKey string) error {
	deadline := time.Now().Add(poolSettleTimeout)
	for {
		pool, err := l.client.Dynamic.Resource(machineConfigPoolGVR).Get(ctx, l.pool, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("reading the %s pool for the role-key change: %w", l.pool, err)
		}
		if err := unstructured.SetNestedMap(pool.Object, map[string]any{
			"matchLabels": map[string]any{roleKey: ""},
		}, "spec", "nodeSelector"); err != nil {
			return err
		}
		_, err = l.client.Dynamic.Resource(machineConfigPoolGVR).Update(ctx, pool, metav1.UpdateOptions{})
		if err == nil {
			return nil
		}
		if !apierrors.IsConflict(err) {
			return fmt.Errorf("updating the %s pool's node selector: %w", l.pool, err)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("updating the %s pool's node selector: the pool kept conflicting under the MCO's status writes for %s", l.pool, poolSettleTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// labelNode patches the worker node's labels: a merge patch over the
// probe's own keys only — an empty value adds the key, a null removes
// it — so no other label the node carries is touched.
func (l *poolLifecycle) labelNode(ctx context.Context, labels map[string]any) error {
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"labels": labels}})
	if err != nil {
		return err
	}
	if _, err := l.client.Clientset.CoreV1().Nodes().Patch(ctx, l.workerNode, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("patching the worker node %s's labels: %w", l.workerNode, err)
	}
	return nil
}

// deletePool removes the pool under the UID its create returned, so a
// name reused by anyone else between the create and the delete is
// never removed here. NotFound is success.
func (l *poolLifecycle) deletePool(ctx context.Context) error {
	err := l.client.Dynamic.Resource(machineConfigPoolGVR).Delete(ctx, l.pool, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &l.poolUID},
	})
	if err == nil || apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// cleanup removes everything the lifecycle created, on every path:
// the pool under its UID (the delete and the wait for that UID to
// stop serving under the name run under a fresh deadline detached
// from the caller's cancellation — a proof whose budget expired must
// not strand its pool) and the node's probe labels (the two keys the
// proof owns, nulled unconditionally).
func (l *poolLifecycle) cleanup(parent context.Context) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(parent), probeCleanupTimeout)
	defer cancel()
	var errs []error
	if l.poolUID != "" {
		if err := l.deletePool(cleanupCtx); err != nil {
			errs = append(errs, fmt.Errorf("deleting the %s pool: %w", l.pool, err))
		} else if _, err := kube.WaitForUIDGone(cleanupCtx, func(ctx context.Context) (metav1.Object, error) {
			return l.client.Dynamic.Resource(machineConfigPoolGVR).Get(ctx, l.pool, metav1.GetOptions{})
		}, l.poolUID, probeCleanupTimeout); err != nil {
			errs = append(errs, fmt.Errorf("cleaning up the %s pool: %w", l.pool, err))
		}
	}
	if err := l.labelNode(cleanupCtx, map[string]any{l.roleKeyA: nil, l.roleKeyB: nil}); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
