package centralapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// contains is the tests' substring check.
func contains(s, substr string) bool { return strings.Contains(s, substr) }

// secretWithCA builds the chart's central-tls secret shape.
func secretWithCA(t *testing.T, caPEM []byte) *corev1.Secret {
	t.Helper()
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: TLSSecretName, Namespace: Namespace},
		Data:       map[string][]byte{TLSCAKey: caPEM},
	}
}

// centralPod builds one Central pod in the phase given.
func centralPod(name string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: Namespace, Labels: map[string]string{"app": "central"}},
		Status:     corev1.PodStatus{Phase: phase},
	}
}

func TestNewRefusesABaseThatIsNotHTTPS(t *testing.T) {
	if _, err := New("http://127.0.0.1:8443", "pw", nil); err == nil || !contains(err.Error(), "https") {
		t.Fatalf("New on a plain-http base = %v, want a refusal — credentials do not travel in the clear", err)
	}
}

func TestNewRefusesUnusableTrust(t *testing.T) {
	cases := map[string][]byte{
		"no CA":       nil,
		"garbage":     []byte("not a certificate"),
		"empty block": []byte("-----BEGIN CERTIFICATE-----\n-----END CERTIFICATE-----\n"),
	}
	for name, caPEM := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := New("https://127.0.0.1:8443", "pw", caPEM); err == nil {
				t.Fatalf("New accepted trust material %q", name)
			}
		})
	}
}

// Do sends the admin credentials only to the verified peer and
// reports non-200 answers with their status and body: the calls both
// consumers compose branch on those errors.
func TestDoSurfacesNonOKAnswers(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"message":"profiles conflict with external ScanSettingBinding"}`)
	}))
	defer server.Close()
	api := &API{base: server.URL, password: "pw", client: server.Client()}
	var out map[string]any
	err := api.Do(context.Background(), http.MethodPost, "/v2/compliance/scan/configurations", struct{}{}, &out)
	if err == nil {
		t.Fatal("the non-200 answer was not an error")
	}
	if !contains(err.Error(), "external ScanSettingBinding") || !contains(err.Error(), "409") {
		t.Errorf("the error = %v, want the status and the body excerpt", err)
	}
	if !IsConflict(err) {
		t.Error("IsConflict must recognize the 409 the proof's example surfaces here")
	}
	if IsUnauthorized(err) {
		t.Error("IsUnauthorized must not recognize a 409")
	}
}

// Central's compliance profile list measures ~1.5 MiB: the read cap
// must cover it, and a body past the cap must fail as a size error,
// not a parse error cut from valid JSON ("unexpected end of JSON
// input" reads as Central never answering).
func TestDoCoversCentralSizedAnswers(t *testing.T) {
	// profileSetAnswer builds a valid profiles answer of at least
	// size bytes.
	profileSetAnswer := func(size int) []byte {
		var b strings.Builder
		b.WriteString(`{"profiles":[`)
		for i := 0; ; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `{"name":"ocp4-cis-%d","description":%q}`, i, strings.Repeat("control ", 200))
			if b.Len() >= size {
				break
			}
		}
		b.WriteString(`],"totalCount":1}`)
		return []byte(b.String())
	}
	serve := func(t *testing.T, body []byte) *API {
		t.Helper()
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(body)
		}))
		t.Cleanup(server.Close)
		return &API{base: server.URL, password: "pw", client: server.Client()}
	}

	t.Run("a profile-set-sized answer parses", func(t *testing.T) {
		api := serve(t, profileSetAnswer(1400<<10))
		var out struct {
			Profiles []struct {
				Name string `json:"name"`
			} `json:"profiles"`
		}
		if err := api.Do(context.Background(), http.MethodGet, "/v2/compliance/profiles/cluster", nil, &out); err != nil {
			t.Fatalf("Do on the %d-byte answer = %v, want it parsed — the old 1 MiB cap cut this size mid-JSON", 1400<<10, err)
		}
		if len(out.Profiles) == 0 {
			t.Error("the parsed answer carries no profiles")
		}
	})

	t.Run("an answer past the cap fails as a size error, not truncated JSON", func(t *testing.T) {
		api := serve(t, profileSetAnswer(maxResponseBytes+4096))
		var out struct {
			Profiles []struct {
				Name string `json:"name"`
			} `json:"profiles"`
		}
		err := api.Do(context.Background(), http.MethodGet, "/v2/compliance/profiles/cluster", nil, &out)
		if err == nil || !contains(err.Error(), "exceeds") {
			t.Fatalf("Do past the cap = %v, want the loud size error — without it json.Unmarshal reports the bare \"unexpected end of JSON input\" that hid this failure for three nightlies", err)
		}
	})
}

// A 200 answer with no body to parse fails as an error wrapping the
// ErrEmptyAnswer sentinel, never as a silent zero value: the stackrox
// proof's profiles wait matches the sentinel to read the not-yet
// state, while every other caller keeps failing.
func TestDoNamesAnEmpty200Answer(t *testing.T) {
	serve := func(body []byte) *API {
		t.Helper()
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(body)
		}))
		t.Cleanup(server.Close)
		return &API{base: server.URL, password: "pw", client: server.Client()}
	}
	var out struct {
		Profiles []struct {
			Name string `json:"name"`
		} `json:"profiles"`
	}

	for name, body := range map[string][]byte{
		"zero-byte":  {},
		"whitespace": []byte(" \n\t"),
	} {
		t.Run(name, func(t *testing.T) {
			err := serve(body).Do(context.Background(), http.MethodGet, "/v2/compliance/profiles/cluster", nil, &out)
			if !errors.Is(err, ErrEmptyAnswer) {
				t.Fatalf("Do on the empty 200 answer = %v, want an error wrapping ErrEmptyAnswer", err)
			}
			if !contains(err.Error(), "200") || !contains(err.Error(), "no body") {
				t.Errorf("the error %q does not name the empty 200 answer", err)
			}
			if IsUnauthorized(err) || IsConflict(err) {
				t.Errorf("the empty-answer error %v misreads as an unauthorized or conflict answer", err)
			}
		})
	}

	t.Run("a non-empty answer keeps the parse behavior", func(t *testing.T) {
		err := serve([]byte("not json")).Do(context.Background(), http.MethodGet, "/v2/compliance/profiles/cluster", nil, &out)
		if err == nil || errors.Is(err, ErrEmptyAnswer) {
			t.Fatalf("Do on an unparseable non-empty answer = %v, want the unparseable answer to stay a parse error, not the empty-answer reading", err)
		}
	})
}

// mintCA mints one CA certificate; a peer whose certificate it did
// not sign is a peer the client must not trust.
func mintCA(t *testing.T) (caPEM []byte, ca *x509.Certificate, caKey *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), parsed, key
}

// mintLeafUnder mints a serving certificate carrying the chart's SAN
// under the given CA.
func mintLeafUnder(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey) tls.Certificate {
	t.Helper()
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "CENTRAL_SERVICE: Central"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{TLSServerName},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, ca, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}
}

// startServerUnderCA serves h over TLS with a certificate the given
// CA issued — a peer a client trusting that CA fully verifies.
func startServerUnderCA(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, h http.Handler) string {
	t.Helper()
	server := httptest.NewUnstartedServer(h)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{mintLeafUnder(t, ca, caKey)}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server.URL
}

// The client authenticates Central before any credential is sent, so
// a local peer the chart's CA did not issue never sees the admin
// password — the property that makes the port-forward's teardown
// window harmless. The attacking server serves a certificate from its
// own throwaway CA; the client trusts a freshly minted one.
func TestDoSendsNoAuthenticatedRequestToAnUnexpectedTLSPeer(t *testing.T) {
	var requests atomic.Int64
	var user, password string
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		user, password, _ = r.BasicAuth()
		w.WriteHeader(http.StatusOK)
	}))
	server.StartTLS()
	t.Cleanup(server.Close)

	trustedCA, _, _ := mintCA(t)
	api, err := New(server.URL, "test-password", trustedCA)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	err = api.Do(context.Background(), http.MethodGet, "/v1/clusters", nil, &out)
	if err == nil {
		t.Fatal("the call succeeded against a TLS peer the client does not trust")
	}
	if !contains(err.Error(), "certificate") {
		t.Fatalf("the error %q is not a certificate verification failure — the call must fail in the TLS handshake, before any credential is sent", err)
	}
	if got := requests.Load(); got != 0 {
		t.Errorf("the untrusted peer served %d requests, want 0 — no authenticated request may reach it", got)
	}
	if user != "" || password != "" {
		t.Errorf("the untrusted peer received basic auth %q:%q, want none", user, password)
	}
}

// Go's default redirect handling preserves the Authorization header
// across redirects — a redirect answer would be a second, unverified
// destination for the admin password. Both servers are signed by the
// same trusted CA, so zero requests on the target prove the client
// refused the redirect rather than failed the handshake.
func TestDoRefusesToFollowARedirect(t *testing.T) {
	var redirectedTo atomic.Int64
	caPEM, ca, caKey := mintCA(t)
	target := startServerUnderCA(t, ca, caKey, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectedTo.Add(1)
		w.WriteHeader(http.StatusOK)
	}))

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/clusters", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", target+"/v1/clusters")
		w.WriteHeader(http.StatusFound)
	})
	base := startServerUnderCA(t, ca, caKey, mux)

	api, err := New(base, "test-password", caPEM)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	err = api.Do(context.Background(), http.MethodGet, "/v1/clusters", nil, &out)
	if err == nil {
		t.Fatal("Do followed a redirect answer")
	}
	if !contains(err.Error(), "redirect") {
		t.Fatalf("the error %q does not name the refused redirect", err)
	}
	if got := redirectedTo.Load(); got != 0 {
		t.Errorf("the redirect target served %d requests, want 0 — credentials never travel to a location the verified peer named", got)
	}
}

func TestCAPEMReadsTheChartSecret(t *testing.T) {
	caPEM := []byte("-----BEGIN CERTIFICATE-----\ntest-ca\n-----END CERTIFICATE-----\n")
	cs := fake.NewSimpleClientset(secretWithCA(t, caPEM))
	got, err := CAPEM(context.Background(), cs)
	if err != nil {
		t.Fatalf("CAPEM = %v", err)
	}
	if string(got) != string(caPEM) {
		t.Errorf("CAPEM returned %q, want the secret's CA entry verbatim", got)
	}
}

func TestCAPEMNamesWhatItCannotRead(t *testing.T) {
	t.Run("missing secret", func(t *testing.T) {
		_, err := CAPEM(context.Background(), fake.NewSimpleClientset())
		if err == nil || !contains(err.Error(), TLSSecretName) {
			t.Fatalf("CAPEM without the secret = %v, want the secret named", err)
		}
	})
	t.Run("secret without the CA entry", func(t *testing.T) {
		cs := fake.NewSimpleClientset(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: TLSSecretName, Namespace: Namespace},
			Data:       map[string][]byte{"cert.pem": []byte("leaf")},
		})
		_, err := CAPEM(context.Background(), cs)
		if err == nil || !contains(err.Error(), TLSCAKey) {
			t.Fatalf("CAPEM without the CA entry = %v, want the key named", err)
		}
	})
}

func TestPodNameSkipsNonRunningPods(t *testing.T) {
	cs := fake.NewSimpleClientset(
		centralPod("central-pending", corev1.PodPending),
		centralPod("central-7f9c", corev1.PodRunning),
	)
	name, err := PodName(context.Background(), cs)
	if err != nil {
		t.Fatalf("PodName = %v", err)
	}
	if name != "central-7f9c" {
		t.Errorf("PodName = %q, want the running pod", name)
	}
}

// awaitForward runs the forward's readiness await in the background,
// so a test can act on the forward while the startup is awaited.
func awaitForward(pf *PortForward) <-chan error {
	ch := make(chan error, 1)
	go func() {
		_, _, err := pf.AwaitReady()
		ch <- err
	}()
	return ch
}

// waitArrived waits, bounded, for the forward's dial to reach the
// fake API server.
func waitArrived(t *testing.T, arrived <-chan struct{}) {
	t.Helper()
	select {
	case <-arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("the port-forward request never reached the API server")
	}
}

// waitForwardExit waits, bounded, for the tunnel's goroutine to exit
// — after any failure of its own was published as the lifetime's
// cause.
func waitForwardExit(t *testing.T, pf *PortForward) {
	t.Helper()
	select {
	case <-pf.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the port-forward's goroutine did not exit after the dial failed")
	}
}

// portForwardAPIServer serves the two requests the forward makes: the
// Central pod list that finds the pod, and the portforward endpoint
// the SPDY dialer POSTs to. The portforward request is held until the
// returned release function runs, then answered with a plain 404 —
// never an upgrade — so ForwardPorts fails while starting; holding it
// is what makes the forward observably "starting". release is
// idempotent and registered for cleanup (cleanups run
// last-registered-first, before the server's Close).
func portForwardAPIServer(t *testing.T) (kubeconfigPath string, arrived <-chan struct{}, release func()) {
	t.Helper()
	var arrivedOnce sync.Once
	arrivedCh := make(chan struct{})
	releaseCh := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc(fmt.Sprintf("GET /api/v1/namespaces/%s/pods", Namespace), func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		list := corev1.PodList{
			TypeMeta: metav1.TypeMeta{Kind: "PodList", APIVersion: "v1"},
			Items:    []corev1.Pod{*centralPod("central-7f9c", corev1.PodRunning)},
		}
		_ = json.NewEncoder(w).Encode(&list)
	})
	mux.HandleFunc(fmt.Sprintf("POST /api/v1/namespaces/%s/pods/central-7f9c/portforward", Namespace), func(w http.ResponseWriter, r *http.Request) {
		arrivedOnce.Do(func() { close(arrivedCh) })
		<-releaseCh
		w.WriteHeader(http.StatusNotFound)
	})
	server := httptest.NewUnstartedServer(mux)
	server.StartTLS()
	t.Cleanup(server.Close)

	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	content := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: test
  cluster:
    server: %s
    insecure-skip-tls-verify: true
contexts:
- name: test
  context:
    cluster: test
    user: test
current-context: test
users:
- name: test
  user: {}
`, server.URL)
	if err := os.WriteFile(kubeconfig, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	release = sync.OnceFunc(func() { close(releaseCh) })
	t.Cleanup(release)
	return kubeconfig, arrivedCh, release
}

// clientsFor loads one kubeconfig the way a consumer of this package
// does: the explicit path, no ambient context merging.
func clientsFor(kubeconfigPath string) (kubernetes.Interface, *rest.Config, error) {
	loadingRules := &clientcmd.ClientConfigLoadingRules{ExplicitPath: kubeconfigPath}
	restConfig, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		return nil, nil, err
	}
	cs, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, nil, err
	}
	return cs, restConfig, nil
}

// A tunnel that dies on its own while starting reports its failure as
// the startup result, read back from the lifetime context's cause.
func TestAwaitReadyReportsATunnelThatDiesWhileStarting(t *testing.T) {
	kubeconfig, arrived, release := portForwardAPIServer(t)
	cs, restConfig, err := clientsFor(kubeconfig)
	if err != nil {
		t.Fatalf("loading the test kubeconfig: %v", err)
	}
	pf, err := StartPortForward(context.Background(), cs, restConfig)
	if err != nil {
		t.Fatalf("StartPortForward = %v", err)
	}
	defer pf.Close()
	startup := awaitForward(pf)

	waitArrived(t, arrived)
	release()

	select {
	case err := <-startup:
		if err == nil {
			t.Fatal("AwaitReady succeeded although the API server refused the upgrade")
		}
		for _, want := range []string{"before becoming ready", "upgrading connection"} {
			if !contains(err.Error(), want) {
				t.Errorf("the error %q does not name %q — the tunnel's own failure must be the startup result", err.Error(), want)
			}
		}
	case <-time.After(10 * time.Second):
		t.Fatal("AwaitReady did not return after the dial failed")
	}
}

// The caller's cancellation while the forward is starting must
// surface as the startup result with no synchronization on the
// tunnel's own outcome: the goroutine publishes its error through the
// context cause (WithCancelCause), never through shared state the
// readiness await could read while it is still being written. The
// interleaving: the caller cancels while the dial is parked, the
// await answers context.Canceled, and the publication lands
// afterwards — the unsynchronized read-and-write pair that, as a
// shared variable, the cause mechanism replaced. The test observes
// the publication through the goroutine's exit, not the startup
// result.
func TestAwaitReadyReportsParentCancellationWhileStarting(t *testing.T) {
	kubeconfig, arrived, release := portForwardAPIServer(t)
	parent, cancelParent := context.WithCancel(context.Background())
	defer cancelParent()
	cs, restConfig, err := clientsFor(kubeconfig)
	if err != nil {
		t.Fatalf("loading the test kubeconfig: %v", err)
	}
	pf, err := StartPortForward(parent, cs, restConfig)
	if err != nil {
		t.Fatalf("StartPortForward = %v", err)
	}
	defer pf.Close()
	startup := awaitForward(pf)

	// The dial is parked in the server: the caller's cancellation
	// closes the lifetime while it stays parked.
	waitArrived(t, arrived)
	cancelParent()

	// The dial fails on purpose with the await's answer already
	// decided: the goroutine's publication is a no-op (the first
	// cause won) and it exits.
	release()

	// The completion signal, observed before the startup result is
	// received: the publication landed while the answer sits
	// buffered.
	waitForwardExit(t, pf)

	select {
	case err := <-startup:
		if err == nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("AwaitReady under caller cancellation = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("AwaitReady did not return after the caller was cancelled")
	}
}
