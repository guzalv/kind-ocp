package stackrox

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"

	"github.com/guzalv/kind-ocp/internal/kube"
)

// The proof's minimal Central REST client. The example that deploys
// Central carries a fuller one, but it is package main by design, so
// the proof re-implements the subset it needs against the same
// documented surface: a localhost port-forward to the Central pod,
// TLS verified against the CA the chart's install hook wrote into the
// central-tls secret (read through the authenticated Kubernetes
// API), and basic auth as the admin the example provisioned. No
// credentials travel in the clear or to an unverified peer: only https
// is dialed, and redirects are refused because Go's default client
// preserves the Authorization header across them.

// The chart-mandated names the client reads (the example's own
// constants, mirrored: package main cannot be imported).
const (
	centralNamespace     = "stackrox"
	centralPodLabel      = "app=central"
	centralPodPort       = 8443
	centralTLSSecretName = "central-tls"
	centralTLSCAKey      = "ca.pem"
	centralTLSServerName = "central.stackrox.svc"
)

// clientsetFor loads one kubeconfig once and builds the clientset and
// REST config the proof's Central-side reads share, so every request
// resolves exactly the cluster that load resolved.
func clientsetFor(kubeconfigPath string) (kubernetes.Interface, *rest.Config, error) {
	cfg, err := kube.RESTConfig(kubeconfigPath)
	if err != nil {
		return nil, nil, err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, nil, err
	}
	return cs, cfg, nil
}

// centralPortForward is a localhost tunnel to the Central pod. Every
// API call runs under the forward's lifetime context, which the
// tunnel's goroutine cancels the moment ForwardPorts returns — so the
// tunnel's death, its close, and the caller's cancellation all fail
// the calls.
type centralPortForward struct {
	fw       *portforward.PortForwarder
	lifetime context.Context
	cancel   context.CancelCauseFunc
	ready    <-chan struct{}
}

func startCentralPortForward(ctx context.Context, kubeconfigPath string) (*centralPortForward, error) {
	cs, restConfig, err := clientsetFor(kubeconfigPath)
	if err != nil {
		return nil, err
	}
	podName, err := runningCentralPod(ctx, cs)
	if err != nil {
		return nil, err
	}

	serverURL, err := url.Parse(restConfig.Host)
	if err != nil {
		return nil, fmt.Errorf("parsing the API server URL %q: %w", restConfig.Host, err)
	}
	forwardURL, err := url.Parse(fmt.Sprintf("%s/api/v1/namespaces/%s/pods/%s/portforward",
		serverURL.String(), centralNamespace, podName))
	if err != nil {
		return nil, err
	}
	roundTripper, upgrader, err := spdy.RoundTripperFor(restConfig)
	if err != nil {
		return nil, fmt.Errorf("building the port-forward transport: %w", err)
	}
	dialer := spdy.NewDialer(upgrader, &http.Client{Transport: roundTripper}, http.MethodPost, forwardURL)

	ready := make(chan struct{})
	pfCtx, cancel := context.WithCancelCause(ctx)
	fw, err := portforward.NewOnAddressesWithContext(pfCtx, dialer, []string{"127.0.0.1"},
		[]string{fmt.Sprintf("0:%d", centralPodPort)}, ready, os.Stderr, os.Stderr)
	if err != nil {
		cancel(nil)
		return nil, fmt.Errorf("building the port-forward: %w", err)
	}
	pf := &centralPortForward{fw: fw, lifetime: pfCtx, cancel: cancel, ready: ready}
	go func() {
		defer cancel(nil)
		if err := fw.ForwardPorts(); err != nil {
			cancel(err)
		}
	}()
	return pf, nil
}

// runningCentralPod finds the running Central pod the forward targets.
func runningCentralPod(ctx context.Context, cs kubernetes.Interface) (string, error) {
	pods, err := cs.CoreV1().Pods(centralNamespace).List(ctx, metav1.ListOptions{LabelSelector: centralPodLabel})
	if err != nil {
		return "", fmt.Errorf("listing Central pods: %w", err)
	}
	for i := range pods.Items {
		if pods.Items[i].Status.Phase == "Running" {
			return pods.Items[i].Name, nil
		}
	}
	return "", errors.New("no running Central pod found")
}

// awaitReady reports the forward's startup outcome: the base URL and
// lifetime context once the tunnel answers, or why it never got
// there.
func (p *centralPortForward) awaitReady() (string, context.Context, error) {
	select {
	case <-p.ready:
		ports, err := p.fw.GetPorts()
		if err != nil {
			p.cancel(nil)
			return "", nil, fmt.Errorf("reading the forwarded local port: %w", err)
		}
		if len(ports) != 1 {
			p.cancel(nil)
			return "", nil, fmt.Errorf("the port-forward reported %d local ports, want 1", len(ports))
		}
		return fmt.Sprintf("https://127.0.0.1:%d", ports[0].Local), p.lifetime, nil
	case <-p.lifetime.Done():
		if cause := context.Cause(p.lifetime); !errors.Is(cause, context.Canceled) {
			return "", nil, fmt.Errorf("the Central port-forward exited before becoming ready: %w", cause)
		}
		return "", nil, errors.New("the Central port-forward stopped before becoming ready")
	case <-time.After(30 * time.Second):
		p.cancel(nil)
		return "", nil, errors.New("the Central port-forward did not become ready within 30s")
	}
}

// close tears the tunnel down and fails every call running under its
// context. Safe to call more than once.
func (p *centralPortForward) close() { p.cancel(nil) }

// centralAPI is the authenticated Central REST client.
type centralAPI struct {
	base     string
	password string
	client   *http.Client
}

// newCentralAPI builds the client for one base URL. caPEM is the CA
// that roots Central's serving certificate; the client dials the
// forwarded loopback address but verifies the certificate as
// central.stackrox.svc, the name the chart's certificate carries, so
// the admin password only reaches a peer the chart's CA issued.
func newCentralAPI(base, password string, caPEM []byte) (*centralAPI, error) {
	if u, err := url.Parse(base); err != nil || u.Scheme != "https" {
		return nil, fmt.Errorf("the Central API base %q is not an https URL", base)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("the Central CA from the central-tls secret is not a parseable certificate")
	}
	return &centralAPI{
		base:     base,
		password: password,
		client: &http.Client{
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{
					RootCAs:    roots,
					ServerName: centralTLSServerName,
					MinVersion: tls.VersionTLS12,
				},
			},
			// Credentials reach the verified peer, never a location it
			// named: a redirect fails the call instead of being followed.
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return fmt.Errorf("central answered with a redirect to %s; refusing to follow it", req.URL)
			},
			Timeout: 30 * time.Second,
		},
	}, nil
}

// do performs one authenticated JSON request. body may be nil. A
// non-200 answer is returned as an *apiError so callers can branch on
// the status.
func (a *centralAPI) do(ctx context.Context, method, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, reader)
	if err != nil {
		return err
	}
	req.SetBasicAuth("admin", a.password)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return &apiError{method: method, path: path, status: resp.StatusCode, body: string(b)}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

type apiError struct {
	method string
	path   string
	status int
	body   string
}

func (e *apiError) Error() string {
	excerpt := e.body
	if len(excerpt) > 400 {
		excerpt = excerpt[:400] + "…"
	}
	return fmt.Sprintf("%s %s: %d: %s", e.method, e.path, e.status, excerpt)
}

// centralCAPEM reads the CA that roots Central's serving certificate
// through the authenticated Kubernetes API, so the trust in Central's
// identity is anchored where the cluster's own authentication already
// is, not in the tunnel.
func centralCAPEM(ctx context.Context, kubeconfigPath string) ([]byte, error) {
	cs, _, err := clientsetFor(kubeconfigPath)
	if err != nil {
		return nil, err
	}
	secret, err := cs.CoreV1().Secrets(centralNamespace).Get(ctx, centralTLSSecretName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("reading secret %s/%s (the chart's install hook writes it): %w", centralNamespace, centralTLSSecretName, err)
	}
	caPEM := secret.Data[centralTLSCAKey]
	if len(caPEM) == 0 {
		return nil, fmt.Errorf("secret %s/%s carries no %q entry", centralNamespace, centralTLSSecretName, centralTLSCAKey)
	}
	return caPEM, nil
}
