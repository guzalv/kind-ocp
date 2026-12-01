package proof

import (
	"context"
	"fmt"
	"io"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	clientscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	transportspdy "k8s.io/client-go/transport/spdy"

	"github.com/guzalv/kind-ocp/examples/strimzi/olm"
	"github.com/guzalv/kind-ocp/examples/strimzi/workload"
	"github.com/guzalv/kind-ocp/internal/kube"
)

// kafkaContainerName is the container the operator renders the broker
// into — the container whose image carries the Kafka CLI tools.
const kafkaContainerName = "kafka"

// cluster is one cluster's proof face: the broker pod the proof's
// Kafka tools run in, and the bounded exec that runs them there.
type cluster struct {
	pod  string
	exec execer
}

// execer runs one command in a broker pod's kafka container. argv
// passes directly to the container — no shell — so a run's synthetic
// bytes are an argument's bytes and nothing else, and the callers
// bound every call with its own deadline.
type execer func(ctx context.Context, pod string, argv []string, stdin io.Reader, stdout, stderr io.Writer) error

// openCluster opens one cluster's proof face through the hardened
// client: the kubeconfig passes the same private-file verification as
// every other kubeconfig load, one client set serves the whole proof,
// and the broker pod is the one the workload layer's own node pool
// reports — the proof's tools run nowhere else.
func openCluster(ctx context.Context, kubeconfigPath string) (*cluster, error) {
	cfg, err := kube.RESTConfig(kubeconfigPath)
	if err != nil {
		return nil, fmt.Errorf("loading the kubeconfig: %w", err)
	}
	client, err := kube.NewNoRedirectClientFromConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("building Kubernetes clients: %w", err)
	}
	pods, err := workload.BrokerPods(ctx, client)
	if err != nil {
		return nil, err
	}
	if len(pods) == 0 {
		return nil, fmt.Errorf("the node pool in %s reports no broker pods — has this example's workload layer run on this cluster?", olm.OperatorNamespace)
	}
	return &cluster{pod: pods[0].Name, exec: podExecer(cfg, client.Clientset, olm.OperatorNamespace)}, nil
}

// podExecer builds the execer over the Kubernetes exec subresource.
// One SPDY upgrade serves one call (the command rides in the request
// URL), through a transport that refuses redirects — the same posture
// the hardened clients carry.
func podExecer(cfg *rest.Config, clientset kubernetes.Interface, namespace string) execer {
	return func(ctx context.Context, pod string, argv []string, stdin io.Reader, stdout, stderr io.Writer) error {
		req := clientset.CoreV1().RESTClient().Post().
			Resource("pods").
			Namespace(namespace).
			Name(pod).
			SubResource("exec")
		req.VersionedParams(&corev1.PodExecOptions{
			Command:   argv,
			Container: kafkaContainerName,
			Stdin:     stdin != nil,
			Stdout:    stdout != nil,
			Stderr:    stderr != nil,
		}, clientscheme.ParameterCodec)
		transport, upgrader, err := transportspdy.RoundTripperFor(cfg)
		if err != nil {
			return fmt.Errorf("building the pod exec transport: %w", err)
		}
		executor, err := remotecommand.NewSPDYExecutorRejectRedirects(transport, upgrader, "POST", req.URL())
		if err != nil {
			return fmt.Errorf("building the pod exec: %w", err)
		}
		return executor.StreamWithContext(ctx, remotecommand.StreamOptions{Stdin: stdin, Stdout: stdout, Stderr: stderr})
	}
}
