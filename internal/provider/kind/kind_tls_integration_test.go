//go:build integration

package kind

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
	"fmt"
	"io"
	"log"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestVerifiedDeleteThroughANamedTLSContext is the Docker-CLI
// integration regression for the pin's TLS half: an endpoint-only
// connection (-H) drops the selected context's CA, client
// credentials, and TLS verification settings, so against a TLS
// daemon the CLI speaks plaintext and fails before selecting any
// IDs. The fixture runs the real docker CLI (no daemon) against a
// loopback listener that only completes handshakes the fixture CA
// signed and that requires the context's client certificate,
// through a context carrying that material in an isolated
// DOCKER_CONFIG — the user's context store is never read or
// written. Three verdicts, in order:
//
//   - the endpoint-only connection fails before selection: the CLI
//     dialed plaintext and the TLS listener refused the handshake;
//   - the pinned handoff succeeds end to end — the connection
//     resolution, the TLS selection, the rm's acknowledgment, and
//     the confirming read. Mid-handoff, inside the first
//     selection's response, the store's current context flips to a
//     decoy pointing at a dead endpoint, so from the rm onward only
//     the --context pin can reach the listener; the flip is what
//     makes the success prove the pin rather than ambient
//     resolution;
//   - a DOCKER_HOST shape without environment TLS material fails
//     before selection too, its error naming the TLS endpoint: the
//     CLI resolved "default" (its own resolution under DOCKER_HOST)
//     and dialed the endpoint plaintext. If that resolution ever
//     degraded to the store's current context, the error would name
//     the decoy's dead address instead and this verdict fails.
func TestVerifiedDeleteThroughANamedTLSContext(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skipf("the docker CLI is not available: %v", err)
	}

	cluster := "c1"
	cpID := fullContainerID("0123456789abcdef")
	workerID := fullContainerID("fedcba9876543210")

	cfgDir := t.TempDir()
	caPath, certPath, keyPath := writeTLSFixture(t, cfgDir)

	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		t.Fatal(err)
	}
	caPool := x509.NewCertPool()
	if !caPool.AppendCertsFromPEM(caPEM) {
		t.Fatal("the fixture CA does not parse")
	}
	leafPair, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	// The listener only completes handshakes the fixture CA signed,
	// and only with the context's client certificate: any request a
	// handler records arrived over verified mutual TLS.
	api := &tlsDockerAPI{
		nodeIDs: []string{cpID, workerID},
		removed: map[string]bool{},
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{
		Handler: api,
		TLSConfig: &tls.Config{
			Certificates: []tls.Certificate{leafPair},
			ClientCAs:    caPool,
			ClientAuth:   tls.RequireAndVerifyClientCert,
			MinVersion:   tls.VersionTLS12,
		},
		// The plaintext verdicts below are supposed to fail at the
		// handshake; the default handshake-error logging is noise.
		ErrorLog: log.New(io.Discard, "", 0),
	}
	go func() { _ = server.ServeTLS(listener, "", "") }()
	t.Cleanup(func() { _ = server.Close() })
	addr := listener.Addr().String()
	endpoint := "tcp://" + addr

	// Everything from here runs the real CLI against the isolated
	// store only: empty-string env vars behave as unset (verified
	// live on 28.1.1), so the ambient environment cannot leak a
	// daemon or a context into the fixture. DOCKER_TLS joins the
	// cleared set because the fixture's CA and client certificate
	// sit in the config dir the CLI's default cert path resolves
	// to: inherited set, it would let even the plaintext verdicts
	// negotiate TLS.
	t.Setenv("DOCKER_CONFIG", cfgDir)
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_TLS", "")
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")

	const tlsCtx = "kindocp-test-tls-ctx"
	const decoyCtx = "kindocp-test-decoy-ctx"
	dockerOut := func(t *testing.T, args ...string) string {
		t.Helper()
		out, err := exec.Command("docker", args...).Output()
		if err != nil {
			t.Fatalf("docker %v: %v", args, err)
		}
		return string(out)
	}
	dockerOut(t, "context", "create", tlsCtx,
		"--docker", fmt.Sprintf("host=%s,ca=%s,cert=%s,key=%s", endpoint, caPath, certPath, keyPath))
	dockerOut(t, "context", "create", decoyCtx, "--docker", "host=tcp://127.0.0.1:1")
	dockerOut(t, "context", "use", tlsCtx)

	// Verdict 1: the endpoint-only connection speaks plaintext and
	// dies at the TLS handshake, before any ID could be selected.
	if err := exec.Command("docker", "-H", endpoint, "ps", "-a", "--no-trunc",
		"--filter", "label="+kindClusterLabel+"="+cluster, "--format", "{{.ID}}").Run(); err == nil {
		t.Fatalf("docker -H %s against the TLS listener succeeded; an endpoint-only pin cannot select from a TLS daemon", endpoint)
	}

	// Verdict 2: the pinned handoff. The flip inside the first
	// selection's response moves the store's current context to the
	// decoy before the rm starts, so every later call that reaches
	// the listener traveled through the pin.
	api.mu.Lock()
	api.flip = func() error {
		return exec.Command("docker", "context", "use", decoyCtx).Run()
	}
	api.mu.Unlock()

	p := &Provisioner{log: slog.Default()}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := p.Delete(ctx, cluster, "", cpID); err != nil {
		t.Fatalf("verified Delete through the TLS context = %v, want the pinned selection, acknowledgment, and confirmation to succeed", err)
	}

	api.mu.Lock()
	flipErr := api.flipErr
	api.mu.Unlock()
	if flipErr != nil {
		t.Fatalf("the mid-handoff context flip failed: %v", flipErr)
	}
	if name := strings.TrimSpace(dockerOut(t, "context", "inspect", "--format", "{{.Name}}")); name != decoyCtx {
		t.Fatalf("the isolated store's current context after the handoff = %q, want %q — the flip never landed, so the success above did not prove the pin", name, decoyCtx)
	}

	// The listener saw the pinned handoff's exact sequence — the
	// selection, then the per-ID removals, then the confirming
	// read — every request over mutual TLS, every list carrying the
	// kind cluster label filter, every removal carrying kind's
	// force-and-volumes flags. The CLI does not promise the order
	// of the two removals, only that both happen between the two
	// lists.
	api.mu.Lock()
	events := append([]tlsAPIEvent(nil), api.events...)
	api.mu.Unlock()
	var handoff []tlsAPIEvent
	for _, ev := range events {
		if ev.label != "ping" {
			handoff = append(handoff, ev)
		}
	}
	if len(handoff) != 4 || handoff[0].label != "list" || handoff[3].label != "list" {
		t.Fatalf("listener events = %v, want the selection, the two removals, then the confirming selection", handoff)
	}
	removedSeen := map[string]bool{}
	for _, ev := range handoff[1:3] {
		if !strings.HasPrefix(ev.label, "rm:") {
			t.Fatalf("listener events = %v, want the two removals between the lists", handoff)
		}
		removedSeen[strings.TrimPrefix(ev.label, "rm:")] = true
	}
	if !removedSeen[cpID] || !removedSeen[workerID] {
		t.Fatalf("removed IDs = %v, want exactly the two selected node containers %s and %s", removedSeen, cpID, workerID)
	}
	for _, ev := range handoff {
		switch {
		case ev.label == "list":
			if !hasClusterLabelFilter(ev.rawQuery, cluster) {
				t.Errorf("list event %v carried no kind cluster label filter for %s", ev, cluster)
			}
		case strings.HasPrefix(ev.label, "rm:"):
			vals, err := url.ParseQuery(ev.rawQuery)
			if err != nil || !vals.Has("force") || !vals.Has("v") {
				t.Errorf("removal event %v must carry kind's force and volume flags (raw query %q, parse error %v)", ev, ev.rawQuery, err)
			}
		}
	}

	// Verdict 3: the DOCKER_HOST shape has no TLS material of its
	// own, so the CLI resolves "default" and dials the endpoint
	// plaintext — the handoff refuses before selection. The error
	// must carry the TLS listener's plaintext-mismatch response,
	// never the decoy's dead-address refusal: that would mean the
	// connection resolution followed the store's current context
	// instead of the CLI's own DOCKER_HOST rule.
	t.Setenv("DOCKER_HOST", endpoint)
	err = p.Delete(ctx, cluster, "", cpID)
	if err == nil {
		t.Fatal("verified Delete with DOCKER_HOST naming the TLS endpoint = nil, want the plaintext refusal before selection")
	}
	if !strings.Contains(err.Error(), "listing the node containers") {
		t.Errorf("error %q must name the failed selection, not a later phase", err)
	}
	if !strings.Contains(err.Error(), "HTTPS server") {
		t.Errorf("error %q must carry the TLS listener's plaintext-mismatch response; any other failure shape means the connection resolution left the CLI's own DOCKER_HOST rule", err)
	}
}

// tlsDockerAPI answers exactly the requests the verified handoff
// makes: the CLI's version-negotiation ping, the labeled container
// list, and per-container removals. It is deliberately not a daemon
// — anything else the CLI asks for surfaces as a recorded
// unexpected event and fails the test.
type tlsDockerAPI struct {
	nodeIDs []string

	mu      sync.Mutex
	removed map[string]bool
	events  []tlsAPIEvent
	flip    func() error
	flipped bool
	flipErr error
}

// tlsAPIEvent is one request the listener answered.
type tlsAPIEvent struct {
	label    string // "ping", "list", "rm:<id>", or "unexpected <method> <path>"
	rawQuery string
}

func (f *tlsDockerAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	record := func(label string) {
		f.events = append(f.events, tlsAPIEvent{label: label, rawQuery: r.URL.RawQuery})
	}
	switch {
	case strings.HasSuffix(r.URL.Path, "/_ping"):
		record("ping")
		w.Header().Set("Api-Version", "1.44")
		w.Header().Set("Ostype", "linux")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("OK"))
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
		record("list")
		if f.flip != nil && !f.flipped {
			f.flipped = true
			f.flipErr = f.flip()
		}
		live := make([]map[string]string, 0, len(f.nodeIDs))
		for _, id := range f.nodeIDs {
			if !f.removed[id] {
				live = append(live, map[string]string{"Id": id})
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(live)
	case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/containers/"):
		id := path.Base(r.URL.Path)
		record("rm:" + id)
		f.removed[id] = true
		w.WriteHeader(http.StatusNoContent)
	default:
		record(fmt.Sprintf("unexpected %s %s", r.Method, r.URL.Path))
		w.WriteHeader(http.StatusNotFound)
	}
}

// hasClusterLabelFilter reports whether a containers/json request
// carried the kind cluster label filter the provider's selection
// runs, the one line of daemon-side filtering the handoff relies on.
func hasClusterLabelFilter(rawQuery, cluster string) bool {
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		return false
	}
	var filters map[string]map[string]bool
	if err := json.Unmarshal([]byte(vals.Get("filters")), &filters); err != nil {
		return false
	}
	return filters["label"][kindClusterLabel+"="+cluster]
}

// writeTLSFixture generates a throwaway CA and a dual-use leaf
// (server and client auth, SAN 127.0.0.1) and writes the ca, cert,
// and key PEMs a Docker context carries. Nothing about the fixture
// is trusted outside the test process.
func writeTLSFixture(t *testing.T, dir string) (caPath, certPath, keyPath string) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "kind-ocp-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	writePEM := func(name string, blockType string, der []byte) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der}), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	caPath = writePEM("ca.pem", "CERTIFICATE", caDER)
	certPath = writePEM("cert.pem", "CERTIFICATE", leafDER)
	keyPath = writePEM("key.pem", "EC PRIVATE KEY", keyDER)
	return caPath, certPath, keyPath
}
