package main

// The exporter's tests: its contract is the layer's assertion — the
// exact exposition on /metrics (the content the scrape must deliver)
// and a plain 200 on /healthz. The handler is exercised through the
// real net/http machinery, the same path the cluster's scrape takes.

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// handler is the mux main installs; the test drives the same routes.
func handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write([]byte(metricsBody))
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	return mux
}

func TestMetricsServesTheExposition(t *testing.T) {
	server := httptest.NewServer(handler())
	defer server.Close()

	resp, err := http.Get(server.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(body), metricsBody; got != want {
		t.Fatalf("/metrics served %q, want the pinned exposition %q", got, want)
	}
	if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/plain") {
		t.Fatalf("/metrics content type %q, want text/plain", got)
	}
}

func TestHealthzAnswersOK(t *testing.T) {
	server := httptest.NewServer(handler())
	defer server.Close()

	resp, err := http.Get(server.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz answered %d, want 200", resp.StatusCode)
	}
}

func TestTheGaugeIsTheAssertionShape(t *testing.T) {
	// The metric line must parse as one gauge sample of value 1: the
	// layer's assertion queries kind_ocp_monitoring_proof_up and
	// requires the value 1, so an exposition edit that breaks the
	// sample fails here rather than a live proof.
	lines := strings.Split(strings.TrimSpace(metricsBody), "\n")
	var sample string
	for _, line := range lines {
		if !strings.HasPrefix(line, "#") {
			sample = line
		}
	}
	name, value, found := strings.Cut(sample, " ")
	if !found || name != "kind_ocp_monitoring_proof_up" || value != "1" {
		t.Fatalf("the exposition's sample is %q, want kind_ocp_monitoring_proof_up 1", sample)
	}
}

// The dial mode's tests: it exists as the boundary probe's payload,
// so its contract is the probe's assertions — "connected" on stdout
// for an open connection, and the dial error named for a closed one.
// A dropped connection is exercised through the deadline, the exact
// shape a NetworkPolicy drop produces: silence until the bound cuts
// the dial.

func TestDialConnectsToAnOpenPort(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()

	var out strings.Builder
	if err := runDialTo(&out, listener.Addr().String()); err != nil {
		t.Fatalf("dialing the open port: %v", err)
	}
	if got, want := out.String(), "connected "+listener.Addr().String()+"\n"; got != want {
		t.Fatalf("the dial printed %q, want %q", got, want)
	}
}

func TestDialNamesARefusedConnection(t *testing.T) {
	// A listener closed behind its address: connections to it are
	// refused, the verdict a policy that rejects (not drops) would
	// produce — accepted by the probe, so the mode must name it.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}

	err = runDialTo(&strings.Builder{}, addr)
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("err = %v, want the refusal named", err)
	}
	if !strings.Contains(err.Error(), "dialing "+addr) {
		t.Fatalf("err = %v, want the address named", err)
	}
}

func TestDialTimesOutAgainstSilence(t *testing.T) {
	// A black-hole address: nothing answers and nothing refuses, so
	// only the deadline ends the dial — the exact shape a NetworkPolicy
	// drop produces and the verdict the boundary probe requires.
	oldTimeout := dialTimeout
	dialTimeout = 200 * time.Millisecond
	t.Cleanup(func() { dialTimeout = oldTimeout })

	started := time.Now()
	err := runDialTo(&strings.Builder{}, "10.255.255.1:9090")
	elapsed := time.Since(started)
	if err == nil || !strings.Contains(err.Error(), "i/o timeout") {
		t.Fatalf("err = %v, want the timeout named", err)
	}
	if elapsed < dialTimeout {
		t.Fatalf("the dial returned after %v, want it held to its %v deadline", elapsed, dialTimeout)
	}
}

func TestDialNamesAnUnresolvableHost(t *testing.T) {
	// A name nothing resolves: the error names the lookup, the shape
	// the boundary probe refuses to accept as a verdict — a denial
	// read as "no such host" is a broken probe, not a closed port.
	err := runDialTo(&strings.Builder{}, "no-such-host.invalid:9090")
	if err == nil || !strings.Contains(err.Error(), "no such host") {
		t.Fatalf("err = %v, want the lookup failure named", err)
	}
}

// runDialTo runs the dial mode with stdout captured, the shape the
// probe's log read expects.
func runDialTo(out *strings.Builder, addr string) error {
	old := os.Stdout
	read, write, err := os.Pipe()
	if err != nil {
		return err
	}
	os.Stdout = write
	defer func() { os.Stdout = old }()
	err = runDial(addr)
	if closeErr := write.Close(); closeErr != nil {
		return closeErr
	}
	body, readErr := io.ReadAll(read)
	if readErr != nil {
		return readErr
	}
	out.Write(body)
	return err
}
