// Package nodelabels implements the node-labels layer: it converges
// every node to the OpenShift node-role labels the rest of the
// profile reads. Two contracts, one per node kind:
//
//   - every control-plane node carries node-role.kubernetes.io/master,
//     the role label operator Deployments created through OLM —
//     OpenShift's own operators and the Compliance Operator among
//     them — schedule against. OpenShift's control-plane nodes carry
//     both role labels; kind's carries only the control-plane one
//     (kubeadm dropped the master label), so an OLM operator whose
//     CSV selects the master role has nowhere to schedule.
//
//   - every node carrying neither the control-plane nor the master
//     role carries node-role.kubernetes.io/worker. kind's worker
//     nodes join with no role label at all, and the worker pool the
//     machine-config layer serves selects that label — without it a
//     worker node is counted by no MachineConfigPool. The extension
//     is inert on the default single-node shape, where every node
//     carries the control-plane role.
//
// The desired state is each label with the empty-string value — the
// exact pair nodeSelectors match; a node carrying a non-empty value
// schedules those Deployments as little as an unlabeled one, so Apply
// and Verify enforce the value, not just the key's presence. Each
// label is applied as a server-side apply of a partial Node carrying
// only the name and the label, so it claims exactly the one
// metadata.labels key and touches nothing else. The layer has no
// settings: the keys and the value are fixed by the OpenShift
// compatibility contract.
package nodelabels

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"

	"github.com/stackrox/kind-ocp/internal/kube"
	"github.com/stackrox/kind-ocp/layers"
)

// Name is the layer's stable identifier.
const Name = "node-labels"

// The node-role labels: the selector that identifies kind's
// control-plane nodes, and the OpenShift role labels the layer
// converges nodes to.
const (
	controlPlaneLabel = "node-role.kubernetes.io/control-plane"
	masterLabel       = "node-role.kubernetes.io/master"
	workerLabel       = "node-role.kubernetes.io/worker"
)

// readTimeout bounds Verify's node read: a fixed constant, not a
// setting (AC-3.1).
const readTimeout = 2 * time.Minute

// Layer converges nodes to their OpenShift role labels. It is
// stateless; construct once.
type Layer struct{}

// Name returns "node-labels".
func (Layer) Name() string { return Name }

// ValidateSettings refuses any section: the layer has no settings, so
// any key under layers.node-labels is a typo or a stale knob, not a
// silently ignored one.
func (Layer) ValidateSettings(env layers.Env) error {
	var s struct{}
	return env.DecodeSettings(Name, &s)
}

// Apply converges the cluster to the layer's desired state: every
// control-plane node carries the master role label, and every node
// with neither the control-plane nor the master role carries the
// worker role label — each with the empty-string value. Nodes that
// already carry their label are left alone.
func (l Layer) Apply(ctx context.Context, env layers.Env) error {
	client, err := kube.NewClient(env.KubeconfigPath)
	if err != nil {
		return fmt.Errorf("building Kubernetes clients: %w", err)
	}
	nodes, err := allNodes(ctx, client)
	if err != nil {
		return err
	}
	targets, err := labelTargets(nodes)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		env.Log.Info("nodes already carry their role labels", "nodes", len(nodes))
		return nil
	}
	env.Log.Info("labeling nodes with their role labels", "nodes", describeTargets(targets))
	for _, target := range targets {
		if _, err := client.Clientset.CoreV1().Nodes().Apply(ctx, roleLabelApply(target.node, target.label),
			metav1.ApplyOptions{FieldManager: kube.LayerFieldManager(Name), Force: true}); err != nil {
			return fmt.Errorf("labeling node %s with %s: %w", target.node, target.label, err)
		}
	}
	return nil
}

// Verify checks the layer's postconditions and mutates nothing: every
// control-plane node carries the master role label, every node with
// neither the control-plane nor the master role carries the worker
// role label, each with the empty-string value.
func (l Layer) Verify(ctx context.Context, env layers.Env) error {
	return l.verify(ctx, env, readTimeout)
}

// verify is Verify with an explicit read budget, so the bounded-read
// regression test can drive it short.
func (l Layer) verify(ctx context.Context, env layers.Env, readBudget time.Duration) error {
	client, err := kube.NewClient(env.KubeconfigPath)
	if err != nil {
		return fmt.Errorf("building Kubernetes clients: %w", err)
	}
	// The read runs under a deadline context: the caller's context can
	// be unbounded (the CLI passes context.Background).
	readCtx, cancel := context.WithTimeout(ctx, readBudget)
	nodes, err := allNodes(readCtx, client)
	cancel()
	if err != nil {
		return err
	}
	return checkRoleLabels(nodes)
}

// allNodes lists the cluster's nodes unfiltered: the layer's two
// contracts are distinguished in-process, by each node's own role
// labels, never by a selector the cluster's shape would have to match.
func allNodes(ctx context.Context, client *kube.Client) ([]corev1.Node, error) {
	nodes, err := client.Clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing nodes: %w", err)
	}
	return nodes.Items, nil
}

// labelTarget is one node whose role label must be converged: the
// node's name, the role label it is missing or carrying with a wrong
// value, and that value (ok=false when the label is absent).
type labelTarget struct {
	node  string
	label string
	value string
	ok    bool
}

// problem names the target's deviation for Verify's refusal.
func (t labelTarget) problem() string {
	if !t.ok {
		return fmt.Sprintf("%s (%s label missing)", t.node, t.label)
	}
	return fmt.Sprintf("%s (%s label value %q)", t.node, t.label, t.value)
}

// describeTargets renders the targets for a log line.
func describeTargets(targets []labelTarget) string {
	parts := make([]string, 0, len(targets))
	for _, t := range targets {
		parts = append(parts, fmt.Sprintf("%s→%s", t.node, t.label))
	}
	return strings.Join(parts, ", ")
}

// labelTargets partitions the cluster's nodes into the role labels
// the layer owns: every control-plane node must carry the master
// role, and every node carrying neither the control-plane nor the
// master role — kind's worker nodes, which kubeadm joins with no role
// label at all — must carry the worker role. A node carrying the
// master role without the control-plane one is someone's deliberate
// configuration, never ours to relabel as a worker; a control-plane
// node is never given the worker role (OpenShift's control-plane
// nodes carry master only, and the MCO counts a node toward its
// master pool first anyway). A cluster without a control-plane node
// is refused: kind always creates one.
func labelTargets(nodes []corev1.Node) ([]labelTarget, error) {
	controlPlane := 0
	var targets []labelTarget
	for i := range nodes {
		labels := nodes[i].Labels
		if _, ok := labels[controlPlaneLabel]; ok {
			controlPlane++
			// The same presence-and-value check Verify enforces: a
			// missing label and a non-empty one are both deviations.
			if v, ok := labels[masterLabel]; !ok || v != "" {
				targets = append(targets, labelTarget{node: nodes[i].Name, label: masterLabel, value: v, ok: ok})
			}
			continue
		}
		if _, ok := labels[masterLabel]; ok {
			continue
		}
		if v, ok := labels[workerLabel]; !ok || v != "" {
			targets = append(targets, labelTarget{node: nodes[i].Name, label: workerLabel, value: v, ok: ok})
		}
	}
	if controlPlane == 0 {
		return nil, fmt.Errorf("no nodes carry the %s label; a kind cluster always has a control-plane node", controlPlaneLabel)
	}
	return targets, nil
}

// checkRoleLabels reports whether every node carries the role label
// it owes with the empty-string value, naming the ones that do not
// and how each one deviates.
func checkRoleLabels(nodes []corev1.Node) error {
	targets, err := labelTargets(nodes)
	if err != nil {
		return err
	}
	if len(targets) > 0 {
		problems := make([]string, 0, len(targets))
		for _, t := range targets {
			problems = append(problems, t.problem())
		}
		return fmt.Errorf("nodes not carrying their role labels with the empty-string value: %s — re-run create to converge them",
			strings.Join(problems, ", "))
	}
	return nil
}

// roleLabelApply builds the typed apply configuration that converges
// one node's role label: a partial Node carrying only the name and
// that one label, so the server-side apply claims exactly the
// metadata.labels key.
func roleLabelApply(name, label string) *applycorev1.NodeApplyConfiguration {
	return applycorev1.Node(name).WithLabels(map[string]string{label: ""})
}
