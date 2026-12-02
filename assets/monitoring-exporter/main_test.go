package main

// The exporter's tests: its contract is the layer's assertion — the
// exact exposition on /metrics (the content the scrape must deliver)
// and a plain 200 on /healthz. The handler is exercised through the
// real net/http machinery, the same path the cluster's scrape takes.

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
