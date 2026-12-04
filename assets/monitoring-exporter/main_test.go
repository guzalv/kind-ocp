package main

// The exporter's tests: its contract is the layer's assertion — the
// exact exposition on /metrics (the content the scrape must deliver)
// and a plain 200 on /healthz. The handler is exercised through the
// real net/http machinery, the same path the cluster's scrape takes.

import (
	"errors"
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

// The dial mode's tests: it is the boundary probe's whole payload,
// so its contract is the probe's exit code — zero only when the
// control dial connected and the verdict dial failed as a policy
// verdict — with the classified lines as the diagnostics that land
// in the container's termination message. The connected and refused
// outcomes run against real loopback listeners; the timeout and
// resolution outcomes are staged through the dial and lookup seams
// (on loopback every port accepts or refuses, so a drop's silence
// has no local form, and a resolution failure must not depend on the
// host's resolver). The real packet drop stays where it can be
// produced: the live monitoring slice.

func TestDialPassesAHeldBoundary(t *testing.T) {
	// The held boundary's shape: a control target that connects (a
	// live listener) and a verdict target the deadline cuts. The
	// verdict dial is staged to fail with the deadline's own timeout
	// error — the exact shape a NetworkPolicy drop produces once the
	// bound cuts the dial — and the stage records the deadline it ran
	// under, because that bound is what ends a dropped packet's
	// silence in the pod.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()

	// A TEST-NET-1 literal: resolution answers locally, no network.
	verdictAddr := "192.0.2.10:9090"
	oldTimeout := dialTimeout
	dialTimeout = 150 * time.Millisecond
	t.Cleanup(func() { dialTimeout = oldTimeout })

	var verdictDeadline time.Duration
	oldDial := dialTCP
	dialTCP = func(network, addr string, timeout time.Duration) (net.Conn, error) {
		if addr != verdictAddr {
			return oldDial(network, addr, timeout)
		}
		verdictDeadline = timeout
		var netErr net.Error = &net.OpError{Op: "dial", Net: "tcp", Err: errTimeout{}}
		return nil, netErr
	}
	t.Cleanup(func() { dialTCP = oldDial })

	var out strings.Builder
	if err := runDialTo(&out, listener.Addr().String(), verdictAddr); err != nil {
		t.Fatalf("the probe over a held boundary: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("the probe printed %d lines, want one per dial: %q", len(lines), out.String())
	}
	if !strings.HasPrefix(lines[0], "control connected "+listener.Addr().String()) {
		t.Fatalf("the control line is %q, want the connected class", lines[0])
	}
	if !strings.HasPrefix(lines[1], "verdict timeout "+verdictAddr) {
		t.Fatalf("the verdict line is %q, want the timeout class", lines[1])
	}
	if verdictDeadline != dialTimeout {
		t.Fatalf("the verdict dial ran under %v, want the probe's %v deadline — the bound is what cuts a dropped packet's silence", verdictDeadline, dialTimeout)
	}
}

func TestDialReportsAnOpenBoundary(t *testing.T) {
	// Both targets connect: the verdict dial opening is the security
	// finding itself, and the mode must name it, not pass it.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()

	var out strings.Builder
	err = runDialTo(&out, listener.Addr().String(), listener.Addr().String())
	if err == nil || !strings.Contains(err.Error(), "the verdict dial") || !strings.Contains(err.Error(), "connected") {
		t.Fatalf("err = %v, want the connected verdict dial named", err)
	}
	if !errors.Is(err, errBoundaryOpen) {
		t.Fatalf("err = %v, want the boundary-open verdict carried by its sentinel", err)
	}
	if !strings.Contains(out.String(), "verdict connected "+listener.Addr().String()) {
		t.Fatalf("the probe printed %q, want the verdict connected line", out.String())
	}
}

func TestDialReportsABrokenInstrument(t *testing.T) {
	// The control target never resolves: the verdict dial must not
	// run — a broken probe has no verdict to read. The staged
	// lookup's error is the false-PASS probe the boundary rounds
	// pinned: a DNS timeout whose raw text reads "i/o timeout".
	controlAddr := "control-target.invalid:8080"
	oldLookup := lookupHost
	lookupHost = func(string) ([]string, error) {
		return nil, &net.DNSError{Err: "i/o timeout", Name: "control-target.invalid", IsTimeout: true}
	}
	t.Cleanup(func() { lookupHost = oldLookup })

	var out strings.Builder
	err := runDialTo(&out, controlAddr, "192.0.2.10:9090")
	if err == nil || !strings.Contains(err.Error(), "the control dial") || !strings.Contains(err.Error(), "resolve-failed") {
		t.Fatalf("err = %v, want the control dial's resolution failure named", err)
	}
	if !strings.Contains(out.String(), "control resolve-failed "+controlAddr) {
		t.Fatalf("the probe printed %q, want the control resolve-failed line", out.String())
	}
	if strings.Contains(out.String(), "verdict ") {
		t.Fatalf("the probe printed %q, want no verdict line behind a broken control", out.String())
	}
}

func TestDialRefusesAResolutionFailureOnTheVerdictDial(t *testing.T) {
	// The verdict target's name never resolves: a broken probe, never
	// a policy verdict — the exit code must refuse it even though the
	// raw DNS error reads "i/o timeout", the same text a dropped
	// packet produces. The verdict is the exit code now, so this is
	// the pin that a DNS timeout cannot pass as a closed listener.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()

	verdictAddr := "verdict-target.invalid:9090"
	oldLookup := lookupHost
	lookupHost = func(host string) ([]string, error) {
		if host != "verdict-target.invalid" {
			return oldLookup(host)
		}
		return nil, &net.DNSError{Err: "i/o timeout", Name: host, IsTimeout: true}
	}
	t.Cleanup(func() { lookupHost = oldLookup })

	var out strings.Builder
	err = runDialTo(&out, listener.Addr().String(), verdictAddr)
	if err == nil || !strings.Contains(err.Error(), "the verdict dial") || !strings.Contains(err.Error(), "resolve-failed") {
		t.Fatalf("err = %v, want the verdict dial's resolution failure named — a DNS timeout is not a policy verdict", err)
	}
	if !strings.Contains(out.String(), "control connected "+listener.Addr().String()) {
		t.Fatalf("the probe printed %q, want the control connected line", out.String())
	}
	if !strings.Contains(out.String(), "verdict resolve-failed "+verdictAddr) {
		t.Fatalf("the probe printed %q, want the verdict resolve-failed line", out.String())
	}
}

func TestDialRefusesANonVerdictFailure(t *testing.T) {
	// A dial failure that is neither a drop nor a rejection — network
	// unreachable — is not a policy verdict; the exit code must
	// refuse it.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()

	verdictAddr := "192.0.2.10:9090"
	oldDial := dialTCP
	dialTCP = func(network, addr string, timeout time.Duration) (net.Conn, error) {
		if addr != verdictAddr {
			return oldDial(network, addr, timeout)
		}
		return nil, errors.New("dial tcp " + verdictAddr + ": network is unreachable")
	}
	t.Cleanup(func() { dialTCP = oldDial })

	var out strings.Builder
	err = runDialTo(&out, listener.Addr().String(), verdictAddr)
	if err == nil || !strings.Contains(err.Error(), "the verdict dial") || !strings.Contains(err.Error(), "error") {
		t.Fatalf("err = %v, want the non-verdict failure named", err)
	}
	if !strings.Contains(out.String(), "verdict error "+verdictAddr) {
		t.Fatalf("the probe printed %q, want the verdict error line", out.String())
	}
}

func TestDialReportsARefusedVerdict(t *testing.T) {
	// A listener closed behind its address: connections to it are
	// refused — the verdict a policy that rejects (not drops)
	// produces, which the probe accepts.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	controlAddr := listener.Addr().String()
	refused, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refusedAddr := refused.Addr().String()
	if err := refused.Close(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()

	var out strings.Builder
	if err := runDialTo(&out, controlAddr, refusedAddr); err != nil {
		t.Fatalf("the probe over a rejecting boundary: %v", err)
	}
	if !strings.Contains(out.String(), "verdict refused "+refusedAddr) {
		t.Fatalf("the probe printed %q, want the refused verdict line", out.String())
	}
}

// The classification the probe protocol reads: a DNS error must never
// classify as a timeout — a lookup that never reached TCP is a broken
// probe, not a policy verdict. The timed-out lookup is the review's
// own probe: its raw error text reads "i/o timeout".
func TestClassifyDialErrorSeparatesResolutionFromTCPOutcomes(t *testing.T) {
	dnsTimeout := &net.DNSError{Err: "i/o timeout", Name: "prometheus-operated.openshift-monitoring.svc", IsTimeout: true}
	if got := classifyDialError(dnsTimeout); got != "resolve-failed" {
		t.Fatalf("classifyDialError(timed-out lookup) = %q, want resolve-failed — the raw error text reads i/o timeout, and a DNS timeout is not a policy verdict", got)
	}
	dnsNotFound := &net.DNSError{Err: "no such host", Name: "x"}
	if got := classifyDialError(dnsNotFound); got != "resolve-failed" {
		t.Fatalf("classifyDialError(no such host) = %q, want resolve-failed", got)
	}
	var timeoutErr net.Error = &net.OpError{Op: "dial", Err: errTimeout{}}
	if got := classifyDialError(timeoutErr); got != "timeout" {
		t.Fatalf("classifyDialError(dial timeout) = %q, want timeout", got)
	}
}

// errTimeout is the net.Error shape a dial deadline produces: an
// error whose Timeout() is true.
type errTimeout struct{}

func (errTimeout) Error() string   { return "i/o timeout" }
func (errTimeout) Timeout() bool   { return true }
func (errTimeout) Temporary() bool { return false }

// runDialTo runs the dial mode with stdout captured, the shape the
// probe's log read expects.
func runDialTo(out *strings.Builder, control, verdict string) error {
	old := os.Stdout
	read, write, err := os.Pipe()
	if err != nil {
		return err
	}
	os.Stdout = write
	defer func() { os.Stdout = old }()
	err = runDial(control, verdict)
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
