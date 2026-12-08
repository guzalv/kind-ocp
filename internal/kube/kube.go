// Package kube holds the Kubernetes client helpers shared by the
// provisioning, verification, and layer paths. It is the only package
// that builds client-go clients.
package kube

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/guzalv/kind-ocp/internal/fscheck"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// pollInterval is the node-readiness poll period; polling every second
// keeps the reported timeout tight.
const pollInterval = time.Second

// client-go's defaults (5 requests per second, burst 10) protect a shared
// master from a noisy tenant; against the one local kind apiserver they
// only add latency, so the limits are raised.
const (
	clientQPS   = 50
	clientBurst = 100
)

// RESTConfig builds a client config from a kubeconfig file path,
// refusing one that is not a private, caller-owned regular file: the
// kubeconfigs kind-ocp loads are cluster-admin credentials.
func RESTConfig(kubeconfigPath string) (*rest.Config, error) {
	if err := fscheck.CheckPrivateFile(kubeconfigPath); err != nil {
		return nil, fmt.Errorf("using kubeconfig %s: %w", kubeconfigPath, err)
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	if err != nil {
		return nil, fmt.Errorf("loading kubeconfig %s: %w", kubeconfigPath, err)
	}
	cfg.QPS = clientQPS
	cfg.Burst = clientBurst
	// JSON, not client-go's default protobuf negotiation: a fixed,
	// inspectable wire format keeps the layer tests' fake apiservers —
	// and any operator watching traffic — on one format.
	cfg.ContentType = "application/json"
	return cfg, nil
}

// NewClientset returns a typed clientset for a kubeconfig file path
// whose transport refuses redirects: Go's http.Client re-sends a
// replayable POST or DELETE body to a 307/308 target, so a
// UID-preconditioned delete or an exactly-once create could land on an
// endpoint the caller never chose. See refuseRedirects.
func NewClientset(kubeconfigPath string) (kubernetes.Interface, error) {
	cfg, err := RESTConfig(kubeconfigPath)
	if err != nil {
		return nil, err
	}
	httpClient, err := noRedirectHTTPClient(cfg)
	if err != nil {
		return nil, err
	}
	cs, err := kubernetes.NewForConfigAndClient(cfg, httpClient)
	if err != nil {
		return nil, fmt.Errorf("building clientset: %w", err)
	}
	return cs, nil
}

// noRedirectHTTPClient builds one http.Client for cfg whose transport
// refuses redirects. The UserAgent must be defaulted before the
// transport is built, mirroring kubernetes.NewForConfig's order: the
// UA round-tripper installs only for a non-empty UserAgent at
// transport-build time, and the generated constructors' defaulting
// never reaches an already-built transport (pinned by
// TestNewNoRedirectClientFromConfigWireMatchesTheTypedCreate).
func noRedirectHTTPClient(cfg *rest.Config) (*http.Client, error) {
	c := *cfg
	if c.UserAgent == "" {
		c.UserAgent = rest.DefaultKubernetesUserAgent()
	}
	base, err := rest.HTTPClientFor(&c)
	if err != nil {
		return nil, fmt.Errorf("building the HTTP client: %w", err)
	}
	noRedirect := *base
	noRedirect.Transport = refuseRedirects{next: base.Transport}
	return &noRedirect, nil
}

// refuseRedirects keeps a request exactly one on the wire: http.Client
// answers a redirect by re-sending the method and body (307/308) or
// converting to GET (301/302/303). Refusing in the transport means no
// *url.Error can embed the target URL, which can carry credentials in
// its userinfo or query. These are exactly the statuses Go's
// http.Client follows; every other 3xx passes through untouched.
type refuseRedirects struct{ next http.RoundTripper }

func (t refuseRedirects) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusMovedPermanently,
		http.StatusFound,
		http.StatusSeeOther,
		http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect:
		// Closed, not drained: the connection is dropped rather than
		// reused, correct for a client whose requests must never be
		// re-sent.
		status := resp.StatusCode
		_ = resp.Body.Close()
		return nil, fmt.Errorf("the server answered %s %s with a redirect (status %d), which is refused: a request that must be sent exactly once is not re-sent to a target it did not choose, and the target is not reported here because a redirect Location can carry credentials in its userinfo or query",
			req.Method, req.URL.Path, status)
	}
	return resp, nil
}

// NodesReady returns the count of Ready nodes and the names of nodes
// that are not. Zero nodes is reported as "not ready": a usable
// cluster has at least one node.
func NodesReady(ctx context.Context, cs kubernetes.Interface) (ready int, notReady []string, err error) {
	nodes, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0, nil, fmt.Errorf("listing nodes: %w", err)
	}
	for i := range nodes.Items {
		if nodeReady(&nodes.Items[i]) {
			ready++
		} else {
			notReady = append(notReady, nodes.Items[i].Name)
		}
	}
	return ready, notReady, nil
}

// ClusterInstanceID returns the kube-system namespace UID: stable for
// the life of the cluster, new on a same-named re-creation, so records
// bound to the old UID can detect a replacement.
func ClusterInstanceID(ctx context.Context, cs kubernetes.Interface) (string, error) {
	ns, err := cs.CoreV1().Namespaces().Get(ctx, "kube-system", metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("reading kube-system namespace: %w", err)
	}
	return string(ns.UID), nil
}

// WaitForNodesReady polls NodesReady until every present node is Ready
// and at least expected nodes are. expected is the node count the
// caller asked the provisioner to create (control plane plus workers),
// so a worker that has not registered yet keeps the wait open instead
// of letting a one-node answer pass a workers-bearing create. It
// replaces kind's own wait on both the create and the reuse path:
// kind's logs a timeout and returns success, while this fails loudly.
// The timeout bounds the whole wait (the poll runs under a deadline
// context), and an all-Ready answer that arrives after the deadline is
// rejected, never accepted as success. See pollCondition.
func WaitForNodesReady(ctx context.Context, cs kubernetes.Interface, expected int, timeout time.Duration) error {
	if expected < 1 {
		expected = 1
	}
	return pollCondition(ctx, timeout, "node readiness", "nodes not Ready",
		func(ctx context.Context) (bool, string) {
			ready, notReady, err := NodesReady(ctx, cs)
			switch {
			case err == nil && len(notReady) == 0 && ready >= expected:
				return true, fmt.Sprintf("all %d nodes Ready", ready)
			case err == nil && len(notReady) > 0:
				return false, fmt.Sprintf("nodes not Ready: %s", strings.Join(notReady, ", "))
			case err == nil && ready == 0:
				return false, "no nodes found"
			case err == nil:
				return false, fmt.Sprintf("%d node(s) Ready, want at least %d", ready, expected)
			case ctx.Err() != nil:
				// The previous observation is more useful than the
				// cancellation text.
				return false, ""
			default:
				return false, err.Error()
			}
		})
}

func nodeReady(node *corev1.Node) bool {
	for _, cond := range node.Status.Conditions {
		if cond.Type == corev1.NodeReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}
