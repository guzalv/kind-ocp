// Package workload deploys the Strimzi example's Kafka workloads: the
// source Kafka on cluster 1 and, on every target cluster, a target
// Kafka plus one MirrorMaker 2 replicating from the source over the
// clusters' shared kind network — the recipe's workload layer over the
// operator layer the olm package installs.
//
// Topology (PLAN §10): the source carries an internal PLAINTEXT
// listener and one nodeport-type PLAINTEXT listener whose broker
// advertises the cluster-1 control-plane node's address on the shared
// kind network, so every target's MirrorMaker 2 dials the same
// address the broker advertises; every target Kafka listens only
// internally. Listener auth is PLAINTEXT throughout, for synthetic
// data on a trusted, disposable Docker host and network: the transport
// is the shared kind Docker network, the example creates no
// credentials at all, and a kind prefix is not a network isolation
// boundary — every cluster on one Docker daemon shares the kind
// network, even though Docker publishes only the API-server ports to
// the host (the example's README states the boundary). The Route API
// is absent by design on this substrate, so no route, ingress, or
// loadbalancer listener is rendered anywhere — internal and nodeport
// only.
//
// The Kafka CRs deploy no entity operator: the example shapes no
// KafkaUser or KafkaTopic the operators would own, and one more pod
// stays off the kind-scale budget. The pinned CSV pins
// STRIMZI_DEFAULT_TOPIC_OPERATOR_IMAGE at a literal digest today, but
// that env is not a contract this example controls — a future bundle
// could drop it, and the topic operator would then run Strimzi's
// floating quay.io/strimzi/operator:latest fallback — so the renderer
// refuses an entity-operator stanza outright, and a future enabling
// must first re-verify that env's literal digest pin in the CSV (§10).
// Every workload runs
// kind-scale: single-broker KRaft clusters (KafkaNodePool, combined
// controller and broker role, ephemeral storage, shrunken requests
// and JVM heaps) and single-replica MirrorMaker 2 with
// single-replication internal topics.
//
// A reused cluster passes an adoption gate before any workload apply:
// a server-side apply owns exactly the fields its render carries, so
// a live Kafka, MirrorMaker 2, or node pool carrying an image
// override, an operand stanza, or a pod template this run does not
// render — fields another manager owns — would keep them through the
// apply, and every wait would report Ready beside an image or pod the
// committed catalog never vouched for; the operator reconciles every
// node pool carrying the Kafka's cluster label into the Kafka, so a
// foreign pool with the label is refused the same way, whether or not
// the Kafka CR exists yet. Every refusal offers the two safe remedies
// — whoever manages the stanza removes it in place, or the demo
// starts from a clean cluster — and never a bare object deletion:
// this example's pools run KRaft's combined controller and broker
// roles, and hard-deleting a controller-role pool beside its living
// Kafka has left the demo's quorum without majority (§10). The node
// pool's benign foreign fields (an independently managed resource
// limit) are preserved — the pool's refused set is its pod template
// alone.
//
// Re-running converges: the applies are server-side applies of the
// same content under the same field manager, and the bounded Ready
// waits are already satisfied — the Kafka wait observes the Kafka CR,
// the node pool, the pool's StrimziPodSet, and the running broker
// pods, so a re-run that changed only the pool holds until the broker
// demonstrably runs the settings the run rendered. Failures name the
// phase and the cause, and leave the cluster exactly as it
// is (kind-ocp delete cleans up).
package workload

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"

	"github.com/guzalv/kind-ocp/examples/strimzi/olm"
	"github.com/guzalv/kind-ocp/internal/kube"
)

// strimziAPIVersion is the API the workloads live in. The preflight
// asks for it, so a cluster without the operator's CRDs fails in
// seconds instead of at a wait's timeout.
const strimziAPIVersion = "kafka.strimzi.io/v1"

// Wait budgets. Fixed constants, not options: bounded waits, with
// headroom for the cold image pulls of the Kafka and MirrorMaker 2
// images on slow links — the waits are per workload, each with its
// own fresh deadline.
const (
	// preflightTimeout bounds the pre-apply cluster reads — the
	// discovery check and the node-address resolution.
	preflightTimeout = 2 * time.Minute

	// waitTimeout bounds each workload's Ready wait.
	waitTimeout = 15 * time.Minute
)

// Options configures one workload deployment.
type Options struct {
	// KubeconfigPath is the cluster-admin kubeconfig of the cluster to
	// deploy on. Required.
	KubeconfigPath string

	// SourceBootstrap is the source cluster's cross-cluster bootstrap
	// endpoint (host:port) one target cluster's MirrorMaker 2
	// replicates from — the value DeploySource returned for the run's
	// source cluster. Required by DeployTarget; DeploySource does not
	// read it.
	SourceBootstrap string

	// Log receives the deployment's progress lines. Nil means
	// slog.Default.
	Log *slog.Logger
}

// DeploySource deploys the source Kafka on cluster 1 — one KRaft
// single-broker Kafka cluster carrying the cross-cluster nodeport
// listener — and waits until the cluster reports itself Ready across
// its Kafka CR, node pool, broker pod set, and running broker pods. It returns the
// cross-cluster bootstrap endpoint the run's target clusters'
// MirrorMaker 2 replicates from: the cluster-1 control-plane node's
// address on the shared kind network plus the pinned bootstrap
// NodePort — the same address the broker advertises, so the two
// cannot drift.
func DeploySource(ctx context.Context, opts Options) (string, error) {
	if opts.KubeconfigPath == "" {
		return "", errors.New("strimzi workload: KubeconfigPath is required")
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}

	client, err := openClient(opts.KubeconfigPath)
	if err != nil {
		return "", err
	}
	if err := preflight(ctx, client); err != nil {
		return "", err
	}

	// The one run-time input: the cluster-1 control-plane node's
	// address on the shared kind network, the same address the
	// stackrox example's Sensors and verify's cross-cluster check use.
	addressCtx, cancel := context.WithTimeout(ctx, preflightTimeout)
	addr, err := controlPlaneNodeAddress(addressCtx, client.Clientset)
	cancel()
	if err != nil {
		return "", fmt.Errorf("resolving the control-plane node's address on the kind network: %w", err)
	}

	objects := sourceObjects(addr)
	if err := refuseRenderedSpecFields(objects); err != nil {
		return "", err
	}
	if err := refuseRetainedSpecFields(ctx, client, objects); err != nil {
		return "", err
	}
	log.Info("deploying the source Kafka", "kafka", SourceName, "namespace", olm.OperatorNamespace, "advertisedHost", listenerHost(addr))
	if err := client.Apply(ctx, olm.FieldManager, objects); err != nil {
		return "", fmt.Errorf("applying the source Kafka: %w", err)
	}
	pool, err := renderedPool(objects)
	if err != nil {
		return "", err
	}
	if err := waitForKafkaCluster(ctx, client, SourceName, pool, waitTimeout); err != nil {
		return "", err
	}

	endpoint := bootstrapEndpoint(addr)
	log.Info("the source Kafka is Ready", "crossClusterBootstrap", endpoint)
	return endpoint, nil
}

// DeployTarget deploys one target cluster's workload: the target
// Kafka (internal listener only), then the MirrorMaker 2 replicating
// from the source's cross-cluster bootstrap endpoint — the Kafka
// first, because the MirrorMaker 2's Connect framework stores its
// internal topics on it. Every object passes the render check and
// the adoption gate before the first apply, so a refusal over any
// one of them applies nothing at all. The Kafka wait observes the CR, the pool,
// the broker pod set, and the running broker pods; the MirrorMaker 2
// wait observes its CR. Both waits are bounded; a failure names the
// phase and leaves the cluster in place.
func DeployTarget(ctx context.Context, opts Options) error {
	if opts.KubeconfigPath == "" {
		return errors.New("strimzi workload: KubeconfigPath is required")
	}
	if opts.SourceBootstrap == "" {
		return errors.New("strimzi workload: SourceBootstrap is required — the value DeploySource returned for the run's source cluster")
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}

	client, err := openClient(opts.KubeconfigPath)
	if err != nil {
		return err
	}
	if err := preflight(ctx, client); err != nil {
		return err
	}

	target := targetObjects()
	mirror := mirrorMaker2(opts.SourceBootstrap)
	gated := append(target, mirror)
	if err := refuseRenderedSpecFields(gated); err != nil {
		return err
	}
	if err := refuseRetainedSpecFields(ctx, client, gated); err != nil {
		return err
	}
	log.Info("deploying the target Kafka", "kafka", TargetName, "namespace", olm.OperatorNamespace)
	if err := client.Apply(ctx, olm.FieldManager, target); err != nil {
		return fmt.Errorf("applying the target Kafka: %w", err)
	}
	pool, err := renderedPool(target)
	if err != nil {
		return err
	}
	if err := waitForKafkaCluster(ctx, client, TargetName, pool, waitTimeout); err != nil {
		return err
	}

	log.Info("deploying MirrorMaker 2", "mirrormaker2", MirrorName, "namespace", olm.OperatorNamespace, "from", opts.SourceBootstrap)
	if err := client.Apply(ctx, olm.FieldManager, []*unstructured.Unstructured{mirror}); err != nil {
		return fmt.Errorf("applying MirrorMaker 2: %w", err)
	}
	if err := waitForReady(ctx, client.Dynamic, mirrorGVR, "KafkaMirrorMaker2", MirrorName, waitTimeout); err != nil {
		return err
	}
	log.Info("MirrorMaker 2 is Ready", "mirrormaker2", MirrorName)
	return nil
}

// openClient loads one kubeconfig and builds the one client set the
// whole deployment uses: every request resolves exactly the cluster
// that load resolved, and the shared transport refuses redirects.
func openClient(kubeconfigPath string) (*kube.Client, error) {
	cfg, err := kube.RESTConfig(kubeconfigPath)
	if err != nil {
		return nil, fmt.Errorf("loading the kubeconfig: %w", err)
	}
	client, err := kube.NewNoRedirectClientFromConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("building Kubernetes clients: %w", err)
	}
	return client, nil
}

// renderedPool picks the KafkaNodePool out of the objects a run just
// applied — the pool whose rendered pins the Kafka wait verifies on
// the running brokers. A rendered workload without one is a renderer
// bug; the deploy fails loudly instead of waiting on settings it
// cannot name.
func renderedPool(objs []*unstructured.Unstructured) (*unstructured.Unstructured, error) {
	for _, obj := range objs {
		if obj.GetKind() == "KafkaNodePool" {
			return obj, nil
		}
	}
	return nil, fmt.Errorf("the rendered workload carries no KafkaNodePool for the Kafka wait to verify against")
}

// preflight refuses a cluster the workloads cannot land on, in
// seconds with the reason: the Strimzi CRDs come with the operator
// layer this example runs first.
func preflight(ctx context.Context, client *kube.Client) error {
	preflightCtx, cancel := context.WithTimeout(ctx, preflightTimeout)
	served, err := kube.GroupVersionServed(preflightCtx, client.Discovery, strimziAPIVersion)
	cancel()
	if err != nil {
		return fmt.Errorf("checking for the Strimzi CRDs: %w", err)
	}
	if !served {
		return fmt.Errorf("API %s is not served: the Strimzi operator installs the Kafka CRDs — run the example's operator layer on this cluster first", strimziAPIVersion)
	}
	return nil
}

// controlPlaneNodeAddress returns the cluster's control-plane node
// internal address on the kind network. kind-ocp clusters are
// single-node, so exactly one is expected; more than one is not an
// error (any node's address serves the NodePort). IPv4 is preferred
// so a composed endpoint needs no bracket formatting.
func controlPlaneNodeAddress(ctx context.Context, cs kubernetes.Interface) (netip.Addr, error) {
	nodes, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: "node-role.kubernetes.io/control-plane"})
	if err != nil {
		return netip.Addr{}, fmt.Errorf("listing control-plane nodes: %w", err)
	}
	var v6 netip.Addr
	for _, node := range nodes.Items {
		for _, addr := range node.Status.Addresses {
			if addr.Type != corev1.NodeInternalIP || addr.Address == "" {
				continue
			}
			parsed, err := netip.ParseAddr(addr.Address)
			if err != nil {
				continue
			}
			if parsed.Is4() {
				return parsed, nil
			}
			v6 = parsed
		}
	}
	if v6.IsValid() {
		return v6, nil
	}
	return netip.Addr{}, errors.New("no control-plane node reports an internal address")
}

// listenerHost renders a node address as a Kafka listener host: bare
// for IPv4, bracketed for IPv6 — the host:port form the broker's
// advertised.listeners and a bootstrap endpoint share.
func listenerHost(addr netip.Addr) string {
	if addr.Is4() || addr.Is4In6() {
		return addr.String()
	}
	return "[" + addr.String() + "]"
}

// bootstrapEndpoint composes the source's cross-cluster bootstrap
// endpoint: the node address and the pinned bootstrap NodePort the
// targets' MirrorMaker 2 dials.
func bootstrapEndpoint(addr netip.Addr) string {
	return fmt.Sprintf("%s:%d", listenerHost(addr), bootstrapNodePort)
}
