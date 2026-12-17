package stackrox

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stackrox/kind-ocp/internal/centralapi"
)

// The profiles wait's empty-answer reading, pinned hermetically. Until
// the compliance integration reports, Central answers the profiles
// call with HTTP 200 and a zero-byte body, and the wait must read
// that as "no profiles reported yet" and keep polling inside its
// bound, never fail it as a JSON parse error. The tests serve the
// sequence through the real centralapi client over verified TLS and
// drive the production wait, waitProfilesReported, with a short
// bound; Prove runs the same function with integrationActiveTimeout.

// profilesCentral serves the profiles call through the real client:
// answer decides the body each call gets, by its 1-based call number —
// nil is Central's empty 200 answer. The returned counter reports how
// many empty answers were served.
func profilesCentral(t *testing.T, answer func(call int64) []byte) (*centralapi.API, *atomic.Int64) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "CENTRAL_SERVICE: Central"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{centralapi.TLSServerName},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	// Self-signed on purpose: the same DER serves the test server and
	// anchors centralapi.New, whose verifier checks Central's DNS name
	// and accepts an explicitly trusted serving certificate.
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	var calls, emptyAnswers atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v2/compliance/profiles/cluster", func(w http.ResponseWriter, r *http.Request) {
		body := answer(calls.Add(1))
		if len(body) == 0 {
			emptyAnswers.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	})
	server := httptest.NewUnstartedServer(mux)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{{
		Certificate: [][]byte{der},
		PrivateKey:  key,
	}}}
	server.StartTLS()
	t.Cleanup(server.Close)

	api, err := centralapi.New(server.URL, "test-password",
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	if err != nil {
		t.Fatal(err)
	}
	return api, &emptyAnswers
}

// The empty-then-populated sequence: Central answers empty at least
// once, then the integration reports and the wait completes on the
// populated answer.
func TestProfilesWaitPollsThroughEmptyAnswersToTheReportedProfile(t *testing.T) {
	populated := []byte(`{"profiles":[{"name":"ocp4-cis"},{"name":"` + scanProfile + `"}]}`)
	api, emptyAnswers := profilesCentral(t, func(call int64) []byte {
		if call <= 2 {
			return nil // Central before the integration reported.
		}
		return populated
	})

	// The bound is headroom, not the production 10m: the sequence
	// meets on the third poll (~2s at the shared 1s cadence).
	if err := waitProfilesReported(context.Background(), api, "cluster-id", "sensor-cluster", 30*time.Second); err != nil {
		t.Fatalf("the profiles wait = %v, want it to complete on the populated answer", err)
	}
	if got := emptyAnswers.Load(); got < 1 {
		t.Errorf("the wait completed with %d empty answers served, want >=1 — the sequence pins empty-then-populated", got)
	}
}

// A body that never populates fails at the bound, and the failure
// names the proof and the not-yet state — never json's bare parse
// error, which reads as Central never answering.
func TestProfilesWaitTimeoutNamesTheNotYetState(t *testing.T) {
	api, emptyAnswers := profilesCentral(t, func(int64) []byte { return nil })

	const bound = 2 * time.Second
	err := waitProfilesReported(context.Background(), api, "cluster-id", "sensor-cluster", bound)
	if err == nil {
		t.Fatal("the profiles wait completed although every answer was empty")
	}
	if got := emptyAnswers.Load(); got < 1 {
		t.Errorf("the timeout error fired with %d empty answers served, want >=1", got)
	}
	for _, want := range []string{
		"the compliance integration never reported the " + scanProfile + " profile to Central — the scan configuration cannot be created against it",
		"within " + bound.String(),
		"central answered the profiles call with an empty body — the compliance integration has not reported the cluster's profiles yet",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the timeout error\n%s\ndoes not carry\n%s", err, want)
		}
	}
}

// The two empty states stay distinct: a parsed answer with zero
// profiles keeps the "central knows 0 profiles" reading, so only the
// empty body reads as not-yet-reported.
func TestProfilesWaitReadsAReportedEmptyListAsZeroProfiles(t *testing.T) {
	api, emptyAnswers := profilesCentral(t, func(int64) []byte { return []byte(`{"profiles":[]}`) })

	err := waitProfilesReported(context.Background(), api, "cluster-id", "sensor-cluster", 2*time.Second)
	if err == nil {
		t.Fatal("the profiles wait completed although Central reported zero profiles")
	}
	if !strings.Contains(err.Error(), "central knows 0 profiles for the cluster, not "+scanProfile) {
		t.Errorf("the timeout error\n%s\ndoes not read as the reported-zero-profiles state", err)
	}
	if strings.Contains(err.Error(), "empty body") {
		t.Errorf("the timeout error\n%s\nreads a parsed empty list as an empty body", err)
	}
	if got := emptyAnswers.Load(); got != 0 {
		t.Errorf("%d empty answers were served, want 0 — a parsed empty list is not the empty-body state", got)
	}
}
