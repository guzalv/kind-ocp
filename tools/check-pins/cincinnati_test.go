package main

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/guzalv/kind-ocp/internal/layers/openshiftapicrds"
)

// TestStableChannelDiscipline pins the channel rule — the reviewed
// source policy's core: only a stable-<minor> channel is ever
// consultable. Candidate and fast channels (unreleased content), EUS
// channels, branch-shaped names, and malformed channels are refused
// before any request exists to issue, and the tracked channel
// constant itself passes the rule.
func TestStableChannelDiscipline(t *testing.T) {
	for _, channel := range []string{
		"candidate-4.23",
		"fast-4.22",
		"eus-4.20",
		"stable",
		"stable-4",
		"stable-4.22.1",
		"stable-x.y",
		"release-4.22",
		"",
	} {
		url, err := stableChannelGraphURL(channel)
		if err == nil {
			t.Errorf("stableChannelGraphURL(%q) = %q, want a refusal", channel, url)
			continue
		}
		if !strings.Contains(err.Error(), "stable channels only") {
			t.Errorf("the refusal for %q does not name the policy: %v", channel, err)
		}
	}
	url, err := stableChannelGraphURL(trackedStableChannel)
	if err != nil {
		t.Fatalf("the tracked channel %q is refused: %v", trackedStableChannel, err)
	}
	if url != cincinnatiGraphURL+"?channel="+trackedStableChannel {
		t.Errorf("the graph URL is %q, want the endpoint with the channel parameter", url)
	}
}

// TestCheckOpenShiftAPICurrentWhenThePayloadShipsThePinnedCommit pins
// the fast path: the tracked channel's newest payload ships exactly
// the pinned module's openshift/api commit, so the entry is current —
// and the CRD comparison is never consulted, because there is nothing
// to compare.
func TestCheckOpenShiftAPICurrentWhenThePayloadShipsThePinnedCommit(t *testing.T) {
	tr := &fakeTransport{queues: cincinnatiQueues(openshiftapicrds.ModuleCommit)}
	c, _ := apiTestClient(tr)
	res, err := checkOpenShiftAPI(context.Background(), c)
	if err != nil {
		t.Fatalf("checkOpenShiftAPI: %v", err)
	}
	if res.state != stateCurrent {
		t.Fatalf("state = %v, want current; reason %q", res.state, res.reason)
	}
	// Exactly the three protocol requests ran: graph, payload
	// manifest, image-references layer. No raw-content fetch.
	if got := tr.requestCount(); got != 3 {
		t.Errorf("the check made %d requests, want 3 (graph, manifest, layer)", got)
	}
	if !tr.requested(cincinnatiGraphURL + "?channel=" + trackedStableChannel) {
		t.Error("the tracked stable channel's graph was never consulted")
	}
	if tr.requested("https://raw.githubusercontent.com/openshift/api/" + testMovedCommitHex) {
		t.Error("a CRD comparison ran although the payload ships the pinned commit")
	}
}

// TestCheckOpenShiftAPICurrentWhenOnlyTheCommitMoved pins the noise
// rule: a payload commit different from the pin, whose 18 consumed
// manifests are byte-identical to the pinned module's, is current —
// bare commit movement is not drift.
func TestCheckOpenShiftAPICurrentWhenOnlyTheCommitMoved(t *testing.T) {
	tr := &fakeTransport{
		queues: cincinnatiQueues(testMovedCommitHex),
		files:  moduleCRDFiles(t, testMovedCommitHex, nil),
	}
	c, _ := apiTestClient(tr)
	res, err := checkOpenShiftAPI(context.Background(), c)
	if err != nil {
		t.Fatalf("checkOpenShiftAPI: %v", err)
	}
	if res.state != stateCurrent {
		t.Fatalf("state = %v, want current for moved commit with identical manifests; reason %q", res.state, res.reason)
	}
}

// TestCheckOpenShiftAPIDriftedNamesTheChangedManifests pins the drift
// report: with a payload commit whose consumed manifests differ, the
// entry drifts and the detail names exactly the manifests that
// changed — the mutation probe for this checker: flipping two of the
// eighteen manifests' bytes flips the classification from current to
// drifted naming those two.
func TestCheckOpenShiftAPIDriftedNamesTheChangedManifests(t *testing.T) {
	changed := map[string]bool{
		"consoles.config.openshift.io": true,
		"images.config.openshift.io":   true,
	}
	mutate := func(src openshiftapicrds.CRDSource, body []byte) []byte {
		if changed[src.Name] {
			return append(body, '\n') // any byte change moves the digest
		}
		return body
	}
	tr := &fakeTransport{
		queues: cincinnatiQueues(testMovedCommitHex),
		files:  moduleCRDFiles(t, testMovedCommitHex, mutate),
	}
	c, _ := apiTestClient(tr)
	res, err := checkOpenShiftAPI(context.Background(), c)
	if err != nil {
		t.Fatalf("checkOpenShiftAPI: %v", err)
	}
	if res.state != stateDrifted {
		t.Fatalf("state = %v, want drifted; reason %q", res.state, res.reason)
	}
	if len(res.details) != 1 || res.details[0].kind != driftContent {
		t.Fatalf("details = %+v, want one content-change detail", res.details)
	}
	text := res.details[0].text
	for _, want := range []string{"4.22.22", "2 of the 18", "consoles.config.openshift.io", "images.config.openshift.io"} {
		if !strings.Contains(text, want) {
			t.Errorf("the drift detail does not name %q: %s", want, text)
		}
	}
	for _, absent := range []string{"apiservers.config.openshift.io", "oauths.config.openshift.io"} {
		if strings.Contains(text, absent) {
			t.Errorf("the drift detail names the unchanged manifest %q: %s", absent, text)
		}
	}
}

// TestCheckOpenShiftAPIAbsenceIsChange pins the strongest form of
// content drift: a consumed manifest the payload's commit no longer
// serves counts as changed, not as an outage.
func TestCheckOpenShiftAPIAbsenceIsChange(t *testing.T) {
	files := moduleCRDFiles(t, testMovedCommitHex, nil)
	victim := openshiftapicrds.CRDSources[0]
	url, err := openshiftapicrds.ManifestURL(testMovedCommitHex, victim.Path)
	if err != nil {
		t.Fatalf("building the victim's URL: %v", err)
	}
	files[url] = fakeResponse{status: 404, body: "not found"}
	tr := &fakeTransport{
		queues: cincinnatiQueues(testMovedCommitHex),
		files:  files,
	}
	c, _ := apiTestClient(tr)
	res, err := checkOpenShiftAPI(context.Background(), c)
	if err != nil {
		t.Fatalf("checkOpenShiftAPI: %v", err)
	}
	if res.state != stateDrifted {
		t.Fatalf("state = %v, want drifted for an absent manifest; reason %q", res.state, res.reason)
	}
	if !strings.Contains(res.details[0].text, victim.Name+" (absent at the payload's commit)") {
		t.Errorf("the drift detail does not name the absent manifest: %s", res.details[0].text)
	}
}

// TestCheckOpenShiftAPIUnknownOnOutage pins the outage rule: a source
// that fails after its bounded retries is an unknown result with the
// reason, never drift and never a failed run — and the retry budget
// was actually spent.
func TestCheckOpenShiftAPIUnknownOnOutage(t *testing.T) {
	tr := &fakeTransport{
		queues: map[string][]fakeResponse{
			cincinnatiGraphURL + "?channel=" + trackedStableChannel: {
				{status: 503, body: "down"},
				{status: 503, body: "down"},
				{status: 503, body: "down"},
				{status: 503, body: "down"},
			},
		},
	}
	c, sleeper := apiTestClient(tr)
	res, err := checkOpenShiftAPI(context.Background(), c)
	if err != nil {
		t.Fatalf("an outage failed the run: %v", err)
	}
	if res.state != stateUnknown {
		t.Fatalf("state = %v, want unknown for an outage", res.state)
	}
	if !strings.Contains(res.reason, "graph fetch failed") {
		t.Errorf("the unknown reason does not name the failed stage: %q", res.reason)
	}
	if got := tr.requestCount(); got != 4 {
		t.Errorf("the outage made %d requests, want the 4 bounded attempts", got)
	}
	if len(sleeper.recorded()) != 3 {
		t.Errorf("the outage recorded %d backoff waits, want 3", len(sleeper.recorded()))
	}
}

// TestCheckOpenShiftAPIUnknownOnUnexpectedShapes pins the shape rule:
// a graph or payload the checker cannot reduce to the reviewed
// source's shape is unknown, never a guess — never drift.
func TestCheckOpenShiftAPIUnknownOnUnexpectedShapes(t *testing.T) {
	cases := []struct {
		name   string
		queues map[string][]fakeResponse
		reason string
	}{
		{
			name: "unparseable graph",
			queues: map[string][]fakeResponse{
				cincinnatiGraphURL + "?channel=" + trackedStableChannel: {{status: 200, body: "<html>maintenance</html>"}},
			},
			reason: "does not parse",
		},
		{
			name: "graph with no plain release nodes",
			queues: map[string][]fakeResponse{
				cincinnatiGraphURL + "?channel=" + trackedStableChannel: {{status: 200, body: `{"nodes":[{"version":"4.22.0-rc.1","payload":"quay.io/openshift-release-dev/ocp-release@sha256:` + testNewestPayloadHex + `"}]}`}},
			},
			reason: "no plain X.Y.Z release node",
		},
		{
			name: "newest payload from another registry",
			queues: map[string][]fakeResponse{
				cincinnatiGraphURL + "?channel=" + trackedStableChannel: {{status: 200, body: `{"nodes":[{"version":"4.22.22","payload":"evil.test/ocp-release@sha256:` + testNewestPayloadHex + `"}]}`}},
			},
			reason: "not the reviewed payload source",
		},
		{
			name: "payload digest resolving to a manifest index",
			queues: map[string][]fakeResponse{
				cincinnatiGraphURL + "?channel=" + trackedStableChannel: {
					{status: 200, body: stableGraph()},
				},
				"https://quay.io/v2/openshift-release-dev/ocp-release/manifests/sha256:" + testNewestPayloadHex: {
					{status: 200, body: `{"manifests":[{"digest":"sha256:` + testLayerHex + `"}]}`},
				},
			},
			reason: "multi-arch manifest index",
		},
		{
			name: "image-references with no openshift/api component",
			queues: map[string][]fakeResponse{
				cincinnatiGraphURL + "?channel=" + trackedStableChannel: {
					{status: 200, body: stableGraph()},
				},
				"https://quay.io/v2/openshift-release-dev/ocp-release/manifests/sha256:" + testNewestPayloadHex: {
					{status: 200, body: payloadManifest(imageReferencesLayer(""))},
				},
				"https://quay.io/v2/openshift-release-dev/ocp-release/blobs/sha256:" + testLayerHex: {
					{status: 200, body: imageReferencesLayer("")},
				},
			},
			reason: "no component built from https://github.com/openshift/api",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := apiTestClient(&fakeTransport{queues: tc.queues})
			res, err := checkOpenShiftAPI(context.Background(), c)
			if err != nil {
				t.Fatalf("an unexpected shape failed the run: %v", err)
			}
			if res.state != stateUnknown {
				t.Fatalf("state = %v, want unknown; details %+v", res.state, res.details)
			}
			if !strings.Contains(res.reason, tc.reason) {
				t.Errorf("the unknown reason %q does not name %q", res.reason, tc.reason)
			}
		})
	}
}

// TestNewestStablePayload pins the graph reduction directly: the
// newest plain X.Y.Z node wins across mixed minors, non-release
// version shapes are skipped, and a payload that is not the public
// OCP release image by digest is refused.
func TestNewestStablePayload(t *testing.T) {
	t.Run("mixed minors and skipped shapes", func(t *testing.T) {
		graph := fmt.Sprintf(`{"nodes":[{"version":"4.21.9","payload":"quay.io/openshift-release-dev/ocp-release@sha256:%s"},{"version":"4.22.0-rc.1","payload":"quay.io/openshift-release-dev/ocp-release@sha256:%s"},{"version":"4.18.44","payload":"quay.io/openshift-release-dev/ocp-release@sha256:%s"},{"version":"4.22.10","payload":"quay.io/openshift-release-dev/ocp-release@sha256:%s"},{"version":"4.22.9","payload":"quay.io/openshift-release-dev/ocp-release@sha256:%s"}]}`,
			testOlderPayloadHex, testNewestPayloadHex, testOlderPayloadHex, testNewestPayloadHex, testOlderPayloadHex)
		version, payload, err := newestStablePayload([]byte(graph))
		if err != nil {
			t.Fatalf("newestStablePayload: %v", err)
		}
		if version != "4.22.10" {
			t.Errorf("newest version = %q, want 4.22.10", version)
		}
		if !strings.HasSuffix(payload, testNewestPayloadHex) {
			t.Errorf("payload = %q, want the 4.22.10 node's", payload)
		}
	})
	t.Run("empty graph", func(t *testing.T) {
		if _, _, err := newestStablePayload([]byte(`{"nodes":[]}`)); err == nil {
			t.Error("an empty graph produced a payload, want an error")
		}
	})
	t.Run("non-release payload", func(t *testing.T) {
		graph := `{"nodes":[{"version":"4.22.10","payload":"registry.example/other@sha256:` + testNewestPayloadHex + `"}]}`
		if _, _, err := newestStablePayload([]byte(graph)); err == nil {
			t.Error("a foreign payload produced a result, want an error")
		}
	})
}

// TestCheckOpenShiftAPISkipsOversizedLayers pins the layer walk: a
// base layer past the body cap is skipped without a request, and the
// manifests layer is found after it.
func TestCheckOpenShiftAPISkipsOversizedLayers(t *testing.T) {
	refsLayer := imageReferencesLayer(openshiftapicrds.ModuleCommit)
	tr := &fakeTransport{
		queues: map[string][]fakeResponse{
			cincinnatiGraphURL + "?channel=" + trackedStableChannel: {
				{status: 200, body: stableGraph()},
			},
			"https://quay.io/v2/openshift-release-dev/ocp-release/manifests/sha256:" + testNewestPayloadHex: {
				{status: 200, body: payloadManifest(refsLayer)},
			},
			// The oversized base layer has no canned response: a
			// request for it would fail the check, proving it is
			// skipped by size.
			"https://quay.io/v2/openshift-release-dev/ocp-release/blobs/sha256:" + testLayerHex: {
				{status: 200, body: refsLayer},
			},
		},
	}
	c, _ := apiTestClient(tr)
	res, err := checkOpenShiftAPI(context.Background(), c)
	if err != nil {
		t.Fatalf("checkOpenShiftAPI: %v", err)
	}
	if res.state != stateCurrent {
		t.Fatalf("state = %v, want current; reason %q", res.state, res.reason)
	}
	baseLayerURL := "https://quay.io/v2/openshift-release-dev/ocp-release/blobs/sha256:" + strings.Repeat("e", 64)
	if tr.requested(baseLayerURL) {
		t.Error("the oversized base layer was fetched, want a size-based skip")
	}
}
