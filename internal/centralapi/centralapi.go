// Package centralapi is the concrete connection to a chart-deployed
// StackRox Central: a localhost port-forward to the Central pod, TLS
// verified against the CA the chart's install hook wrote into the
// central-tls secret, and basic-authenticated JSON requests over it.
// The stackrox example and the consumer proof share this one
// credential-bearing implementation; what either asks Central stays
// with its consumer. Both load their kubeconfig their own way and
// hand the loaded pieces in, so the loading policy stays with the
// caller.
package centralapi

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

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
)

// The chart-mandated names the connection reads, not choices of this
// package. The namespace is pinned by the chart's own trust anchors —
// the serving certificate's DNS name is <service>.<namespace>.svc —
// so the charts release into it and this connection verifies against
// it.
const (
	// Namespace is the namespace the stackrox charts release into.
	Namespace = "stackrox"

	// PodLabel selects the Central pod the forward targets.
	PodLabel = "app=central"

	// PodPort is the Central pod's API port.
	PodPort = 8443

	// TLSSecretName is the secret the chart's pre-install hook
	// writes: Central's serving certificate, its key, and the CA
	// that signed them (ca.pem), read through the authenticated
	// Kubernetes API to verify the port-forwarded Central.
	TLSSecretName = "central-tls"

	// TLSCAKey is the CA entry inside the central-tls secret.
	TLSCAKey = "ca.pem"

	// TLSServerName is the DNS name the chart's generated serving
	// certificate carries. The client dials the forwarded loopback
	// address but verifies the certificate against this name, so a
	// certificate without Central's identity does not pass.
	TLSServerName = "central.stackrox.svc"
)

// PortForward is a localhost tunnel to the Central pod, used for
// authenticated API calls. The Sensors reach Central over the shared
// kind network's NodePort; that address is not host-reachable on
// every platform, so callers talk to the pod the way `kubectl
// port-forward` does.
type PortForward struct {
	// fw is client-go's forwarder; AwaitReady reads the local port
	// it bound once it is ready.
	fw *portforward.PortForwarder
	// caller is the context the forward was started under, so
	// startup can report whose cancellation it saw.
	caller context.Context
	// lifetime is the forward's whole lifetime, one cause-carrying
	// context: every authenticated API call runs under it, and the
	// tunnel's goroutine cancels it the moment ForwardPorts returns,
	// so the tunnel's death, its close, and the caller's
	// cancellation all fail the calls.
	lifetime context.Context
	cancel   context.CancelCauseFunc
	// ready is closed by client-go once the local listener answers.
	ready <-chan struct{}
	// done is closed when the goroutine has exited, after any
	// failure of its own was published as the lifetime's cause.
	done chan struct{}
}

// Close tears the tunnel down and fails every call running under its
// context. Safe to call more than once. It cancels without a cause —
// a deliberate close is not a failure.
func (p *PortForward) Close() {
	p.cancel(nil)
}

// StartPortForward locates the running Central pod and starts a local
// port-forward to the pod's API port, returning once the tunnel is
// STARTING; AwaitReady reports the outcome. client-go binds the
// listener on 127.0.0.1 with local port 0 (its "localhost" default
// also binds ::1, which this client does not dial). The lifetime is
// cause-carrying: the tunnel's failure is published as the context's
// cause in the same synchronized step that closes it, so a racing
// caller cancellation reads the full cause or none; the goroutine
// closes done after that publication. The context closes the intent,
// not the wire — ForwardPorts releases its listeners before the
// cancellation lands, and what keeps credentials off whatever rebinds
// the port in that window is the client's TLS verification (see New).
func StartPortForward(ctx context.Context, cs kubernetes.Interface, restConfig *rest.Config) (*PortForward, error) {
	podName, err := PodName(ctx, cs)
	if err != nil {
		return nil, err
	}

	serverURL, err := url.Parse(restConfig.Host)
	if err != nil {
		return nil, fmt.Errorf("parsing the API server URL %q: %w", restConfig.Host, err)
	}
	forwardURL, err := url.Parse(fmt.Sprintf("%s/api/v1/namespaces/%s/pods/%s/portforward",
		serverURL.String(), Namespace, podName))
	if err != nil {
		return nil, err
	}

	roundTripper, upgrader, err := spdy.RoundTripperFor(restConfig)
	if err != nil {
		return nil, fmt.Errorf("building the port-forward transport: %w", err)
	}
	dialer := spdy.NewDialer(upgrader, &http.Client{Transport: roundTripper}, http.MethodPost, forwardURL)

	ready := make(chan struct{})
	// The forwarder's progress messages go to stderr, so a tunnel
	// that never comes up says so where the caller can see it.
	pfCtx, cancel := context.WithCancelCause(ctx)
	fw, err := portforward.NewOnAddressesWithContext(pfCtx, dialer, []string{"127.0.0.1"},
		[]string{fmt.Sprintf("0:%d", PodPort)}, ready, os.Stderr, os.Stderr)
	if err != nil {
		cancel(nil)
		return nil, fmt.Errorf("building the port-forward: %w", err)
	}

	pf := &PortForward{
		fw:       fw,
		caller:   ctx,
		lifetime: pfCtx,
		cancel:   cancel,
		ready:    ready,
		done:     make(chan struct{}),
	}
	go func() {
		// close(done) runs last, after the cause publication; the
		// deferred cancel keeps the lifetime bounded even if
		// ForwardPorts panics (the first cause wins).
		defer close(pf.done)
		defer cancel(nil)
		if err := fw.ForwardPorts(); err != nil {
			cancel(err)
		}
	}()
	return pf, nil
}

// AwaitReady reports the forward's startup outcome: the base URL and
// lifetime context once the tunnel answers, or why it never got
// there. A cause other than plain Canceled is the tunnel's own
// failure; plain Canceled means the caller cancelled or the forward
// stopped silently.
func (p *PortForward) AwaitReady() (string, context.Context, error) {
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
		if err := p.caller.Err(); err != nil {
			return "", nil, err
		}
		return "", nil, errors.New("the Central port-forward stopped before becoming ready")
	case <-time.After(30 * time.Second):
		p.cancel(nil)
		return "", nil, errors.New("the Central port-forward did not become ready within 30s")
	}
}

// PodName finds the running Central pod the forward targets: the
// forward targets a pod, not the service.
func PodName(ctx context.Context, cs kubernetes.Interface) (string, error) {
	pods, err := cs.CoreV1().Pods(Namespace).List(ctx, metav1.ListOptions{LabelSelector: PodLabel})
	if err != nil {
		return "", fmt.Errorf("listing Central pods: %w", err)
	}
	for i := range pods.Items {
		if pods.Items[i].Status.Phase == corev1.PodRunning {
			return pods.Items[i].Name, nil
		}
	}
	return "", errors.New("no running Central pod found")
}

// API is the authenticated Central REST client: basic auth with the
// admin password, over TLS verified against the CA the chart's
// install hook wrote into the central-tls secret (read through the
// authenticated Kubernetes API, not the tunnel). The client dials the
// forwarded loopback address but verifies the certificate as
// central.stackrox.svc, the name the chart's certificate carries, so
// the admin password only reaches a peer the chart's CA issued —
// which also makes the tunnel's teardown window harmless: a process
// that rebinds the port cannot present Central's certificate, so the
// handshake fails before any credential is sent. Redirects are
// refused because Go's default client preserves the Authorization
// header across them — a redirect answer would be a second,
// unverified destination for the password.
type API struct {
	base     string
	password string
	client   *http.Client
}

// New builds the client for one Central base URL. caPEM is the CA
// that roots Central's serving certificate; a base that is not https
// is refused — credentials do not travel in the clear.
func New(base, password string, caPEM []byte) (*API, error) {
	if u, err := url.Parse(base); err != nil || u.Scheme != "https" {
		return nil, fmt.Errorf("the Central API base %q is not an https URL", base)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("the Central CA from the central-tls secret is not a parseable certificate")
	}
	return &API{
		base:     base,
		password: password,
		client: &http.Client{
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{
					RootCAs:    roots,
					ServerName: TLSServerName,
					MinVersion: tls.VersionTLS12,
				},
			},
			// Credentials reach the verified peer, never a
			// location it named: a redirect fails the call
			// instead of being followed.
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return fmt.Errorf("central answered with a redirect to %s; refusing to follow it", req.URL)
			},
			Timeout: 30 * time.Second,
		},
	}, nil
}

// Base returns the API's base URL — the one the port-forward
// reported — for callers' diagnostics.
func (a *API) Base() string { return a.base }

// Ping probes Central's unauthenticated ping endpoint: a rolled-out
// deployment is not yet a serving Central, and this is the gate
// between them. The one call the surface offers that carries no
// credentials.
func (a *API) Ping(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.base+"/v1/ping", nil)
	if err != nil {
		return err
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("/v1/ping: %s", resp.Status)
	}
	return nil
}

// maxResponseBytes caps one answer's read. Central's compliance
// profile list measures ~1.5 MiB in practice, so the cap bounds it
// with room to grow, and a body still past it fails loudly in Do
// instead of parsing as truncated JSON — a cut body reports only
// "unexpected end of JSON input", which reads as Central never
// answering.
const maxResponseBytes = 16 << 20

// Do performs one authenticated JSON request. body may be nil. A
// non-200 answer is returned as an *APIError so callers can branch on
// the status, and a 200 answer with no body to parse as an
// *EmptyAnswerError — never as a silent zero value.
func (a *API) Do(ctx context.Context, method, path string, body any, out any) error {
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
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return &APIError{
			method: method,
			path:   path,
			status: resp.StatusCode,
			body:   truncateForError(string(b)),
		}
	}
	if len(b) > maxResponseBytes {
		return fmt.Errorf("%s %s: the answer exceeds %d bytes", method, path, maxResponseBytes)
	}
	if out == nil {
		return nil
	}
	// Central answers some calls with 200 and an empty body while the
	// data is not there yet (the compliance integration's profiles
	// before it reports). json.Unmarshal reports that as the bare
	// "unexpected end of JSON input", which reads as Central never
	// answering; the typed error names what the answer was, and the
	// one poll that may treat it as a not-yet state branches on it.
	if len(bytes.TrimSpace(b)) == 0 {
		return &EmptyAnswerError{method: method, path: path}
	}
	return json.Unmarshal(b, out)
}

// APIError is one failed Central API call, carrying its HTTP status.
type APIError struct {
	method string
	path   string
	status int
	body   string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s %s: %d %s: %s", e.method, e.path, e.status, http.StatusText(e.status), e.body)
}

// IsUnauthorized reports whether err is Central refusing the
// credentials the call carried.
func IsUnauthorized(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.status == http.StatusUnauthorized
}

// IsConflict reports whether err is Central refusing a name it
// already holds.
func IsConflict(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.status == http.StatusConflict
}

// EmptyAnswerError is a 200 answer whose body is empty (or whitespace
// only): the request reached Central and Central accepted it, but no
// payload came back to parse. The stackrox proof's profiles poll reads
// this as the compliance integration not having reported yet; every
// other caller fails on it.
type EmptyAnswerError struct {
	method string
	path   string
}

func (e *EmptyAnswerError) Error() string {
	return fmt.Sprintf("%s %s: the 200 answer carries no body", e.method, e.path)
}

// IsEmptyAnswer reports whether err is Central answering 200 with no
// body to parse.
func IsEmptyAnswer(err error) bool {
	var empty *EmptyAnswerError
	return errors.As(err, &empty)
}

func truncateForError(s string) string {
	const cap = 400
	if len(s) <= cap {
		return s
	}
	return s[:cap] + "…"
}

// CAPEM reads the CA that roots Central's serving certificate through
// the authenticated Kubernetes API, so the trust in Central's identity
// is anchored where the cluster's own authentication already is, not
// in the tunnel.
func CAPEM(ctx context.Context, cs kubernetes.Interface) ([]byte, error) {
	secret, err := cs.CoreV1().Secrets(Namespace).Get(ctx, TLSSecretName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("reading secret %s/%s (the chart's install hook writes it; was Central deployed with the central-services chart?): %w",
			Namespace, TLSSecretName, err)
	}
	caPEM := secret.Data[TLSCAKey]
	if len(caPEM) == 0 {
		return nil, fmt.Errorf("secret %s/%s carries no %q entry", Namespace, TLSSecretName, TLSCAKey)
	}
	return caPEM, nil
}
