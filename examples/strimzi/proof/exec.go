package proof

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	clientscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	transportspdy "k8s.io/client-go/transport/spdy"
	streamspdy "k8s.io/streaming/pkg/httpstream/spdy"

	"github.com/stackrox/kind-ocp/examples/strimzi/olm"
	"github.com/stackrox/kind-ocp/examples/strimzi/workload"
	"github.com/stackrox/kind-ocp/internal/kube"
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
// reports — the proof's tools run nowhere else. The discovery is
// bounded: a stalled API server is refused at the bound, not held.
func openCluster(ctx context.Context, kubeconfigPath string, discoverBound time.Duration) (*cluster, error) {
	cfg, err := kube.RESTConfig(kubeconfigPath)
	if err != nil {
		return nil, fmt.Errorf("loading the kubeconfig: %w", err)
	}
	client, err := kube.NewNoRedirectClientFromConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("building Kubernetes clients: %w", err)
	}
	discoverCtx, cancel := context.WithTimeout(ctx, discoverBound)
	defer cancel()
	pods, err := workload.BrokerPods(discoverCtx, client)
	if err != nil {
		return nil, err
	}
	if len(pods) == 0 {
		return nil, fmt.Errorf("the node pool in %s reports no broker pods — has this example's workload layer run on this cluster?", olm.OperatorNamespace)
	}
	exec, err := podExecer(cfg, client.Clientset, olm.OperatorNamespace)
	if err != nil {
		return nil, err
	}
	return &cluster{pod: pods[0].Name, exec: exec}, nil
}

// podExecer builds the execer over the Kubernetes exec subresource:
// the command rides the request URL as a direct argv, and redirects
// are refused through the executor's own check — the same posture the
// hardened clients carry.
func podExecer(cfg *rest.Config, clientset kubernetes.Interface, namespace string) (execer, error) {
	transport, upgrader, err := cancellableSPDYTransport(cfg)
	if err != nil {
		return nil, fmt.Errorf("building the pod exec transport: %w", err)
	}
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
		executor, err := remotecommand.NewSPDYExecutorRejectRedirects(transport, upgrader, http.MethodPost, req.URL())
		if err != nil {
			return fmt.Errorf("building the pod exec: %w", err)
		}
		return executor.StreamWithContext(ctx, remotecommand.StreamOptions{Stdin: stdin, Stdout: stdout, Stderr: stderr})
	}, nil
}

// spdyPingPeriod is the SPDY keepalive the client-go-built transport
// carries; kept identical so only the dial differs.
const spdyPingPeriod = 5 * time.Second

// cancellableSPDYTransport builds the SPDY upgrade pair that
// client-go's own transport/spdy.RoundTripperFor does — the auth
// wrapper around the round tripper — except the dial: every
// connection it returns is bound to the request's context. The
// round tripper reads the upgrade response off the raw connection
// with no deadline (k8s.io/streaming's SpdyRoundTripper), and
// remotecommand's StreamWithContext cannot cancel that read, so an
// API server that accepts and then stalls would outlive every bound
// the proof sets. A context-bound connection ends the read at the
// bound instead. The upgrader face is adapted through client-go's
// NewUpgraderForStreaming: the streaming round tripper's connection
// type is not client-go's, and the adapter is the supported bridge
// between them.
//
// The kubeconfigs this proof loads point at the local kind API
// server, which no configured proxy serves (loopback is never
// proxied), so dropping the proxied dial changes nothing for them.
// TLS verification is unchanged: the handshake runs with the
// kubeconfig's own CA and client certificate, and a config with no
// TLS material gets an empty config — verified against system roots —
// never an unverified one.
func cancellableSPDYTransport(cfg *rest.Config) (http.RoundTripper, transportspdy.Upgrader, error) {
	tlsConfig, err := rest.TLSConfigFor(cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("building the TLS config: %w", err)
	}
	if tlsConfig == nil {
		tlsConfig = &tls.Config{}
	}
	upgrade, err := streamspdy.NewRoundTripperWithConfig(streamspdy.RoundTripperConfig{
		PingPeriod: spdyPingPeriod,
		UpgradeTransport: &http.Transport{
			TLSClientConfig: tlsConfig,
			DialContext:     watchedDial,
		},
	})
	if err != nil {
		return nil, nil, err
	}
	wrapper, err := rest.HTTPWrappersForConfig(cfg, upgrade)
	if err != nil {
		return nil, nil, err
	}
	return wrapper, transportspdy.NewUpgraderForStreaming(upgrade), nil
}

// watchedDial dials one connection and returns it watched: the SPDY
// upgrade's response read cannot be interrupted through the context
// alone, so the connection closes itself when the context ends and
// the read fails at the bound instead of outliving it.
func watchedDial(ctx context.Context, network, addr string) (net.Conn, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	return watchConn(ctx, conn), nil
}

// watchedConn is a net.Conn that closes itself when the context it
// was dialed under ends. Close is idempotent, and a normal close
// stops the watch so the connection is not leaked open by a watcher
// that outlives it.
type watchedConn struct {
	net.Conn
	closeOnce sync.Once
	watching  chan struct{}
}

func watchConn(ctx context.Context, conn net.Conn) net.Conn {
	w := &watchedConn{Conn: conn, watching: make(chan struct{})}
	go func() {
		select {
		case <-ctx.Done():
			_ = w.Conn.Close()
		case <-w.watching:
		}
	}()
	return w
}

func (w *watchedConn) Close() error {
	w.closeOnce.Do(func() { close(w.watching) })
	return w.Conn.Close()
}
