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

	"github.com/stackrox/kind-ocp/internal/fscheck"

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

// probeTimeout bounds the whole liveness probe — dial, TLS handshake,
// and the wait for response headers. An endpoint that accepts the
// connection but never returns headers within it is an unanswered
// endpoint, so a delete probing one is never held open by it. A var so
// the pinned test can shorten it.
var probeTimeout = 10 * time.Second

// probeConfig loads a kubeconfig as raw data and builds a
// connection-only client config from its current context: the server
// endpoint and the static TLS material — the embedded
// certificate-authority-data and the embedded client-certificate-data
// and client-key-data. Nothing else takes part. The file is never
// handed to client-go's config resolution, so no ambient fallback
// exists: an empty or partial kubeconfig names no endpoint and reads
// as dead whatever the environment offers (the deferred loader a
// general load would use can fall back to in-cluster configuration
// when the file carries nothing), no external credential is resolved,
// executed, or sent (the user entry's exec credential plugin and
// auth-provider fields are inert bytes the probe never runs, and
// receipt of response headers is the verdict, so an authenticated
// read is never needed — an external helper could otherwise run
// before the transport returned a verdict, outside the request's
// deadline; the embedded client-certificate pair is connection
// material offered to the TLS handshake exactly as the embedded CA
// is, never an application-layer credential), and no file the
// kubeconfig names is read (a certificate-authority path is ignored;
// only embedded data reaches the transport, so a kubeconfig writer
// cannot make this machine read or execute anything). Any refusal
// here means the kubeconfig names no endpoint to deny.
func probeConfig(kubeconfigPath string) (*rest.Config, error) {
	if err := fscheck.CheckPrivateFile(kubeconfigPath); err != nil {
		return nil, fmt.Errorf("using kubeconfig %s: %w", kubeconfigPath, err)
	}
	raw, err := clientcmd.LoadFromFile(kubeconfigPath)
	if err != nil {
		return nil, fmt.Errorf("loading kubeconfig %s: the file does not parse as a kubeconfig; its content is untrusted and is not quoted", kubeconfigPath)
	}
	if raw.CurrentContext == "" {
		return nil, fmt.Errorf("kubeconfig %s names no current context", kubeconfigPath)
	}
	ctx, ok := raw.Contexts[raw.CurrentContext]
	if !ok {
		return nil, fmt.Errorf("kubeconfig %s: its current context does not exist", kubeconfigPath)
	}
	cluster, ok := raw.Clusters[ctx.Cluster]
	if !ok {
		return nil, fmt.Errorf("kubeconfig %s: its current context names no cluster", kubeconfigPath)
	}
	if cluster.Server == "" {
		return nil, fmt.Errorf("kubeconfig %s: its cluster carries no server endpoint", kubeconfigPath)
	}
	cfg := &rest.Config{
		Host: cluster.Server,
		TLSClientConfig: rest.TLSClientConfig{
			Insecure:   cluster.InsecureSkipTLSVerify,
			ServerName: cluster.TLSServerName,
			CAData:     cluster.CertificateAuthorityData,
		},
	}
	// The user entry contributes its embedded pair only. A missing
	// entry or a partial pair sends no client certificate: an
	// endpoint that then refuses the handshake never answers, which
	// reads as dead — the verdict the general loader produced for an
	// unusable credential.
	if auth, ok := raw.AuthInfos[ctx.AuthInfo]; ok {
		cfg.CertData = auth.ClientCertificateData
		cfg.KeyData = auth.ClientKeyData
	}
	return cfg, nil
}

// EndpointAnswered reports whether the endpoint the kubeconfig names
// answered one bounded GET: receipt of HTTP response headers is the
// entire verdict — never the status code, never the body. Every shape
// a live endpoint can answer in is therefore an answer: a 401 or 403
// (an endpoint that refuses the credential is still live), a body no
// client could decode, a body that dies mid-transmission once the
// headers arrived, a 3xx — the probe sends one RoundTrip and nothing
// in it can follow a redirect, so a redirect's Location is never even
// parsed (one RoundTrip is not a promise of one transmission: the
// standard transport may retry an idempotent request after certain
// connection errors, which is fine for this read-only probe). The
// probe's transport comes from the kubeconfig's current context and
// its static connection data alone (see probeConfig): no ambient
// configuration participates in the endpoint, the TLS material, or
// the credentials, and no file reference participates, so nothing
// the kubeconfig's writer planted can make this machine execute,
// read, or route anywhere before the verdict — the operator's own
// ambient proxy settings still govern the dial (environment the
// kubeconfig's writer cannot set), and every verdict a proxy can
// produce lands in the contract below: its refusal to connect reads
// dead, and any response it returns is an answer.
// An endpoint that never returns headers is not an answer:
// connection refused, no route, a failed TLS handshake, or silence
// past the probe's bound — and a kubeconfig that cannot produce a
// request (absent, unsafe, unparsable, or naming no endpoint of its
// own) names no endpoint to deny, so it reads as unanswered too. The
// response body is closed without being read. The returned error is
// non-nil only when the caller's context ended before a verdict was
// reached; an interruption is never a death, and callers must fail
// closed on it.
func EndpointAnswered(ctx context.Context, kubeconfigPath string) (bool, error) {
	cfg, err := probeConfig(kubeconfigPath)
	if err != nil {
		return false, nil
	}
	transport, err := rest.TransportFor(cfg)
	if err != nil {
		return false, nil
	}
	// The same server-URL normalization client-go's own clients apply,
	// never the raw Host string: a scheme-less or empty host resolves
	// here exactly as a typed client would resolve it.
	base, _, err := rest.DefaultServerUrlFor(cfg)
	if err != nil {
		return false, nil
	}
	// The bound rides the request's context: the transport aborts the
	// dial, the TLS handshake, or the wait for headers when it fires.
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, base.String(), nil)
	if err != nil {
		return false, nil
	}
	// One RoundTrip, no http.Client on top: a Client follows
	// redirects, and it parses the redirect's Location before any
	// CheckRedirect hook runs — an unparseable Location made it
	// discard the response it held and return an error, reading a
	// live endpoint as dead. The transport hands the 3xx back as any
	// other answer.
	resp, err := transport.RoundTrip(req)
	if err != nil {
		if ctx.Err() != nil {
			// The caller left before any verdict: not evidence of
			// death.
			return false, ctx.Err()
		}
		return false, nil
	}
	// Closed, not drained: the verdict stopped at the headers, so the
	// connection is not worth keeping and the body is never read.
	_ = resp.Body.Close()
	return true, nil
}

// WaitForNodesReady polls NodesReady until every present node is Ready
// and at least expected nodes are. expected is the node count the
// caller asked the provisioner to create, so an unregistered worker
// keeps the wait open instead of letting a one-node answer pass a
// workers-bearing create. It replaces kind's own wait on both the
// create and the reuse path: kind's logs a timeout and returns
// success; this fails loudly. Deadline handling is pollCondition's.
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
