package main

import (
	"context"
	"strings"
	"testing"

	"github.com/stackrox/kind-ocp/internal/layers/monitoring/monitoringpins"
)

// checkPrometheusResult runs checkPrometheusAgainst over one
// transport, pinned reference, and tag, failing the test on a
// structural error.
func checkPrometheusResult(t *testing.T, tr *fakeTransport, image, tag string) result {
	t.Helper()
	res, err := checkPrometheusAgainst(context.Background(), strimziOPMTestClient(tr), image, tag)
	if err != nil {
		t.Fatalf("checkPrometheusAgainst: %v", err)
	}
	return res
}

// TestCheckMonitoringPrometheusComposesThePinnedReference pins the
// composition: the checker reads the digest-pinned image and the
// recorded tag as one name:tag@digest reference, so a manifest served
// at the composed tag's URL that hashes to the pinned digest
// classifies current — the tag must land between the name and the
// digest, and the digest compared must be the pin's own.
func TestCheckMonitoringPrometheusComposesThePinnedReference(t *testing.T) {
	body := manifestWithLayers("monitoring prometheus current fixture body")
	image := "quay.io/prometheus/prometheus@sha256:" + sha256Hex(body)
	pin := "quay.io/prometheus/prometheus:" + monitoringpins.PrometheusImageTag + "@sha256:" + sha256Hex(body)
	tr := &fakeTransport{files: map[string]fakeResponse{
		strimziOPMManifestURL(t, pin): {status: 200, body: body},
	}}
	res := checkPrometheusResult(t, tr, image, monitoringpins.PrometheusImageTag)
	if res.state != stateCurrent {
		t.Fatalf("state = %v, want current; reason %q, details %+v", res.state, res.reason, res.details)
	}
	if !strings.Contains(res.reason, "still hashes to the pinned digest") {
		t.Errorf("the current reason does not name what was verified: %s", res.reason)
	}
}

// TestCheckMonitoringPrometheusRefusesATaglessImage pins the
// composition's structural refusal: a pinned Prometheus image with no
// @sha256 digest fails the run before any request is issued, the
// broken-repo-pin rule every checker takes.
func TestCheckMonitoringPrometheusRefusesATaglessImage(t *testing.T) {
	tr := &fakeTransport{files: map[string]fakeResponse{}}
	_, err := checkPrometheusAgainst(context.Background(), strimziOPMTestClient(tr), "quay.io/prometheus/prometheus:v2.48.0", monitoringpins.PrometheusImageTag)
	if err == nil {
		t.Fatal("checkPrometheusAgainst accepted a pinned image with no @sha256 digest, want the fail-closed refusal")
	}
	if !strings.Contains(err.Error(), "carries no @sha256 digest") {
		t.Errorf("the refusal does not name the broken pin: %v", err)
	}
	if got := tr.requestCount(); got != 0 {
		t.Errorf("the refusal made %d requests, want 0 (a broken repo-side pin fails before any request)", got)
	}
}
