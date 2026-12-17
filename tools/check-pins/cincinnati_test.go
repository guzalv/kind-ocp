package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stackrox/kind-ocp/internal/layers/openshiftapicrds"
	"github.com/stackrox/kind-ocp/internal/payload"
)

// TestStableChannelDiscipline pins the channel rule: only a
// stable-<minor> channel is ever consultable — candidate, fast, EUS,
// branch-shaped, and malformed names are refused before any request
// exists to issue.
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
		url, err := stableChannelGraphURL(cincinnatiGraphURL, channel)
		if err == nil {
			t.Errorf("stableChannelGraphURL(%q) = %q, want a refusal", channel, url)
			continue
		}
		if !strings.Contains(err.Error(), "stable channels only") {
			t.Errorf("the refusal for %q does not name the policy: %v", channel, err)
		}
	}
	url, err := stableChannelGraphURL(cincinnatiGraphURL, trackedStableChannel)
	if err != nil {
		t.Fatalf("the tracked channel %q is refused: %v", trackedStableChannel, err)
	}
	if url != cincinnatiGraphURL+"?channel="+trackedStableChannel {
		t.Errorf("the graph URL is %q, want the endpoint with the channel parameter", url)
	}
	okdURL, err := stableChannelGraphURL(okdGraphURL, payload.TrackedChannel)
	if err != nil {
		t.Fatalf("the tracked channel %q is refused on the OKD endpoint: %v", payload.TrackedChannel, err)
	}
	if okdURL != okdGraphURL+"?channel="+payload.TrackedChannel {
		t.Errorf("the OKD graph URL is %q, want the OKD endpoint with the channel parameter", okdURL)
	}
}

// The fast path: the newest payload ships exactly the pinned
// module's commit, so the entry is current and the CRD comparison is
// never consulted.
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
	// The current result names the channel it consulted, so a
	// stale trackedStableChannel is visible in every weekly run.
	for _, want := range []string{trackedStableChannel, testFixturePayloadVersion} {
		if !strings.Contains(res.reason, want) {
			t.Errorf("the current reason does not name %q: %s", want, res.reason)
		}
	}
}

// TestCheckOpenShiftAPICurrentWhenOnlyTheCommitMoved pins the noise
// rule: a payload commit different from the pin, whose 33 consumed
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

// The drift report: a payload commit whose consumed manifests differ
// drifts naming exactly the changed manifests — flipping two
// manifests' bytes flips the classification to drifted naming those
// two.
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
	for _, want := range []string{"4.22.22", "2 of the 33", "consoles.config.openshift.io", "images.config.openshift.io"} {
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

// The shape rule: a graph or payload the checker cannot reduce to the
// reviewed source's shape is unknown, never a guess. The
// registry-facing cases are digest-self-consistent, so each reaches
// the refusal it names instead of tripping the digest verification
// first.
func TestCheckOpenShiftAPIUnknownOnUnexpectedShapes(t *testing.T) {
	// fabricatedHex is a shaped digest for graphs that are refused
	// before any fetch exists to verify.
	fabricatedHex := strings.Repeat("a", 64)
	// A manifest index body the registry could serve under a correct
	// digest: the shape refusal, not the digest, must fire.
	indexBody := `{"manifests":[{"digest":"sha256:` + strings.Repeat("f", 64) + `"}]}`
	indexDigest := sha256Hex(indexBody)
	// A whole flow whose manifest and layer are consistent; its pieces
	// are recombined below to break exactly one hop at a time.
	whole := newCincinnatiFixture(imageReferencesLayer(openshiftapicrds.ModuleCommit))
	// A digest the graph can address that no served body hashes to.
	unhashedDigest := strings.Repeat("0", 64)
	// Two openshift/api components, the first missing its commit
	// annotation and the second valid: the count must refuse the pair,
	// not accept the second writer's commit.
	ambiguousLayer := layerWithTags(apiComponentTag(""), apiComponentTag(testMovedCommitHex), otherComponentTag())
	cases := []struct {
		name   string
		queues func() map[string][]fakeResponse
		reason string
	}{
		{
			name: "unparseable graph",
			queues: func() map[string][]fakeResponse {
				return map[string][]fakeResponse{
					cincinnatiGraphURL + "?channel=" + trackedStableChannel: {{status: 200, body: "<html>maintenance</html>"}},
				}
			},
			reason: "does not parse",
		},
		{
			name: "graph with no plain release nodes",
			queues: func() map[string][]fakeResponse {
				return map[string][]fakeResponse{
					cincinnatiGraphURL + "?channel=" + trackedStableChannel: {{status: 200, body: `{"nodes":[{"version":"4.22.0-rc.1","payload":"quay.io/openshift-release-dev/ocp-release@sha256:` + fabricatedHex + `"}]}`}},
				}
			},
			reason: "no plain X.Y.Z release node",
		},
		{
			name: "newest payload from another registry",
			queues: func() map[string][]fakeResponse {
				return map[string][]fakeResponse{
					cincinnatiGraphURL + "?channel=" + trackedStableChannel: {{status: 200, body: `{"nodes":[{"version":"4.22.22","payload":"evil.test/ocp-release@sha256:` + fabricatedHex + `"}]}`}},
				}
			},
			reason: "not the reviewed payload source",
		},
		{
			name: "payload digest resolving to a manifest index",
			queues: func() map[string][]fakeResponse {
				return map[string][]fakeResponse{
					cincinnatiGraphURL + "?channel=" + trackedStableChannel: {{status: 200, body: graphFor(indexDigest)}},
					manifestURL(indexDigest):                                {{status: 200, body: indexBody}},
				}
			},
			reason: "multi-arch manifest index",
		},
		{
			name: "manifest that does not hash to its requested digest",
			queues: func() map[string][]fakeResponse {
				return map[string][]fakeResponse{
					cincinnatiGraphURL + "?channel=" + trackedStableChannel: {{status: 200, body: graphFor(unhashedDigest)}},
					manifestURL(unhashedDigest):                             {{status: 200, body: whole.manifestBody}},
				}
			},
			reason: "not the sha256:0… it was addressed by",
		},
		{
			name: "layer blob that does not hash to its requested digest",
			queues: func() map[string][]fakeResponse {
				queues := whole.queues()
				queues[layerBlobURL(whole.layerDigest)] = []fakeResponse{{status: 200, body: whole.refsLayer + "x"}}
				return queues
			},
			reason: "hashes to",
		},
		{
			name: "image-references with no openshift/api component",
			queues: func() map[string][]fakeResponse {
				return newCincinnatiFixture(imageReferencesLayer("")).queues()
			},
			reason: "no component built from https://github.com/openshift/api",
		},
		{
			name: "image-references with two openshift/api components",
			queues: func() map[string][]fakeResponse {
				return newCincinnatiFixture(ambiguousLayer).queues()
			},
			reason: "2 components built from https://github.com/openshift/api",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := apiTestClient(&fakeTransport{queues: tc.queues()})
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

// The graph reduction directly: the newest plain X.Y.Z node wins
// across mixed minors, non-release shapes are skipped, and a foreign
// payload is refused. The digests are fabricated — the reduction runs
// before any fetch.
func TestNewestStablePayload(t *testing.T) {
	newest, older := strings.Repeat("a", 64), strings.Repeat("c", 64)
	t.Run("mixed minors and skipped shapes", func(t *testing.T) {
		graph := fmt.Sprintf(`{"nodes":[{"version":"4.21.9","payload":"quay.io/openshift-release-dev/ocp-release@sha256:%s"},{"version":"4.22.0-rc.1","payload":"quay.io/openshift-release-dev/ocp-release@sha256:%s"},{"version":"4.18.44","payload":"quay.io/openshift-release-dev/ocp-release@sha256:%s"},{"version":"4.22.10","payload":"quay.io/openshift-release-dev/ocp-release@sha256:%s"},{"version":"4.22.9","payload":"quay.io/openshift-release-dev/ocp-release@sha256:%s"}]}`,
			older, newest, older, newest, older)
		version, payload, err := newestStablePayload([]byte(graph))
		if err != nil {
			t.Fatalf("newestStablePayload: %v", err)
		}
		if version != "4.22.10" {
			t.Errorf("newest version = %q, want 4.22.10", version)
		}
		if !strings.HasSuffix(payload, newest) {
			t.Errorf("payload = %q, want the 4.22.10 node's", payload)
		}
	})
	t.Run("empty graph", func(t *testing.T) {
		if _, _, err := newestStablePayload([]byte(`{"nodes":[]}`)); err == nil {
			t.Error("an empty graph produced a payload, want an error")
		}
	})
	t.Run("non-release payload", func(t *testing.T) {
		graph := `{"nodes":[{"version":"4.22.10","payload":"registry.example/other@sha256:` + newest + `"}]}`
		if _, _, err := newestStablePayload([]byte(graph)); err == nil {
			t.Error("a foreign payload produced a result, want an error")
		}
	})
}

// TestCheckOpenShiftAPIReadsOnlyTheLastLayer pins the layer rule: the
// release-manifests content is read from the image's last layer —
// where the current upstream build appends it — and no other layer is
// fetched, whatever it carries or weighs.
func TestCheckOpenShiftAPIReadsOnlyTheLastLayer(t *testing.T) {
	t.Run("a manifests layer anywhere but last is not read", func(t *testing.T) {
		refsLayer := imageReferencesLayer(openshiftapicrds.ModuleCommit)
		otherLayer := gzippedTar(map[string]string{"release-manifests/releases.json": "{}"})
		manifestBody := manifestWithLayers(refsLayer, otherLayer)
		payloadDigest := sha256Hex(manifestBody)
		tr := &fakeTransport{
			queues: map[string][]fakeResponse{
				cincinnatiGraphURL + "?channel=" + trackedStableChannel: {{status: 200, body: graphFor(payloadDigest)}},
				manifestURL(payloadDigest):                              {{status: 200, body: manifestBody}},
				layerBlobURL(sha256Hex(otherLayer)):                     {{status: 200, body: otherLayer}},
			},
		}
		c, _ := apiTestClient(tr)
		res, err := checkOpenShiftAPI(context.Background(), c)
		if err != nil {
			t.Fatalf("checkOpenShiftAPI: %v", err)
		}
		if res.state != stateUnknown {
			t.Fatalf("state = %v, want unknown for a last layer without image-references; details %+v", res.state, res.details)
		}
		if !strings.Contains(res.reason, "does not carry "+imageReferencesPath) {
			t.Errorf("the unknown reason does not name the missing file: %q", res.reason)
		}
		if tr.requested(layerBlobURL(sha256Hex(refsLayer))) {
			t.Error("the first layer's blob was fetched, want only the last layer read")
		}
	})
	t.Run("an oversized last layer is refused without a fetch", func(t *testing.T) {
		layerDigest := strings.Repeat("1", 64)
		manifestBody := fmt.Sprintf(`{"schemaVersion":2,"layers":[{"mediaType":"application/vnd.docker.image.rootfs.diff.tar.gzip","digest":"sha256:%s","size":%d}]}`,
			layerDigest, int64(maxBodyBytes)+1)
		payloadDigest := sha256Hex(manifestBody)
		tr := &fakeTransport{
			queues: map[string][]fakeResponse{
				cincinnatiGraphURL + "?channel=" + trackedStableChannel: {{status: 200, body: graphFor(payloadDigest)}},
				manifestURL(payloadDigest):                              {{status: 200, body: manifestBody}},
				// The oversized last layer has no canned response: a
				// request for it would fail the check, proving it is
				// refused by size before any fetch.
			},
		}
		c, _ := apiTestClient(tr)
		res, err := checkOpenShiftAPI(context.Background(), c)
		if err != nil {
			t.Fatalf("checkOpenShiftAPI: %v", err)
		}
		if res.state != stateUnknown {
			t.Fatalf("state = %v, want unknown for an oversized last layer; details %+v", res.state, res.details)
		}
		if !strings.Contains(res.reason, "past the") || !strings.Contains(res.reason, "body cap") {
			t.Errorf("the unknown reason does not name the size refusal: %q", res.reason)
		}
		if tr.requested(layerBlobURL(layerDigest)) {
			t.Error("the oversized last layer was fetched, want a size-based refusal")
		}
	})
}

// The conservative side of the absence rule: an all-404 batch is
// indistinguishable from an unreadable commit, so it is unknown —
// never eighteen absences reported as drift.
func TestCheckOpenShiftAPIAllAbsentIsUnknown(t *testing.T) {
	files := moduleCRDFiles(t, testMovedCommitHex, nil)
	for url := range files {
		files[url] = fakeResponse{status: 404, body: "not found"}
	}
	tr := &fakeTransport{
		queues: cincinnatiQueues(testMovedCommitHex),
		files:  files,
	}
	c, _ := apiTestClient(tr)
	res, err := checkOpenShiftAPI(context.Background(), c)
	if err != nil {
		t.Fatalf("checkOpenShiftAPI: %v", err)
	}
	if res.state != stateUnknown {
		t.Fatalf("state = %v, want unknown for an all-404 batch; details %+v", res.state, res.details)
	}
	if !strings.Contains(res.reason, "every consumed CRD manifest is absent") {
		t.Errorf("the unknown reason does not name the all-absent batch: %q", res.reason)
	}
}

// TestCheckOpenShiftAPIMostlyAbsentIsDrift pins the absence rule's
// other boundary: one manifest served plus thirty-two 404s is drift
// naming every absence — a commit that renamed many paths is exactly
// this shape, and it must classify, not stall.
func TestCheckOpenShiftAPIMostlyAbsentIsDrift(t *testing.T) {
	files := moduleCRDFiles(t, testMovedCommitHex, nil)
	served := openshiftapicrds.CRDSources[0]
	servedURL, err := openshiftapicrds.ManifestURL(testMovedCommitHex, served.Path)
	if err != nil {
		t.Fatalf("building the served manifest's URL: %v", err)
	}
	for url := range files {
		if url != servedURL {
			files[url] = fakeResponse{status: 404, body: "not found"}
		}
	}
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
		t.Fatalf("state = %v, want drifted for one served manifest and thirty-two absences; reason %q", res.state, res.reason)
	}
	text := res.details[0].text
	if !strings.Contains(text, "32 of the 33") {
		t.Errorf("the drift detail does not name the absent manifests: %s", text)
	}
	if got := strings.Count(text, "(absent at the payload's commit)"); got != len(openshiftapicrds.CRDSources)-1 {
		t.Errorf("the drift detail names %d absences, want %d: %s", got, len(openshiftapicrds.CRDSources)-1, text)
	}
	// The one served manifest matches the pinned digest, so it is
	// neither changed nor absent.
	if strings.Contains(text, served.Name) {
		t.Errorf("the drift detail names the served manifest %s: %s", served.Name, text)
	}
}

// The incomplete-comparison rule at the CRD stage: a non-404 fetch
// failure makes the whole entry unknown — an incomplete comparison
// never classifies.
func TestCheckOpenShiftAPIUnknownOnACRDFetchFailure(t *testing.T) {
	files := moduleCRDFiles(t, testMovedCommitHex, nil)
	victim := openshiftapicrds.CRDSources[3]
	url, err := openshiftapicrds.ManifestURL(testMovedCommitHex, victim.Path)
	if err != nil {
		t.Fatalf("building the victim's URL: %v", err)
	}
	files[url] = fakeResponse{status: 503, body: "down"}
	tr := &fakeTransport{
		queues: cincinnatiQueues(testMovedCommitHex),
		files:  files,
	}
	c, sleeper := apiTestClient(tr)
	res, err := checkOpenShiftAPI(context.Background(), c)
	if err != nil {
		t.Fatalf("checkOpenShiftAPI: %v", err)
	}
	if res.state != stateUnknown {
		t.Fatalf("state = %v, want unknown for a CRD fetch failure; details %+v", res.state, res.details)
	}
	for _, want := range []string{victim.Name, "fetching the CRD comparison"} {
		if !strings.Contains(res.reason, want) {
			t.Errorf("the unknown reason does not name %q: %q", want, res.reason)
		}
	}
	if waits := sleeper.recorded(); len(waits) != 3 {
		t.Errorf("the failed CRD fetch recorded %d backoff waits, want the 3 bounded retries", len(waits))
	}
}

// The size cap's classification: a response past the body cap is an
// unknown result, never drift (exercised at a test-friendly bound;
// the classification is the cap size's).
func TestCheckOpenShiftAPIUnknownOnAnOversizedGraph(t *testing.T) {
	tr := &fakeTransport{
		queues: map[string][]fakeResponse{
			cincinnatiGraphURL + "?channel=" + trackedStableChannel: {
				{status: 200, body: strings.Repeat("a", 4096)},
			},
		},
	}
	c, _ := apiTestClient(tr)
	c.maxBody = 2048
	res, err := checkOpenShiftAPI(context.Background(), c)
	if err != nil {
		t.Fatalf("checkOpenShiftAPI: %v", err)
	}
	if res.state != stateUnknown {
		t.Fatalf("state = %v, want unknown for an oversized graph; details %+v", res.state, res.details)
	}
	if !strings.Contains(res.reason, "graph fetch failed") || !strings.Contains(res.reason, "body exceeds") {
		t.Errorf("the unknown reason does not name the capped fetch: %q", res.reason)
	}
}

// TestImageReferencesScanIsBounded pins the decoded-scan bound: the
// response cap cannot bound a gzip stream's expansion, so the archive
// scan itself stops at maxLayerDecodedBytes of decoded content.
func TestImageReferencesScanIsBounded(t *testing.T) {
	t.Run("content past the bound", func(t *testing.T) {
		huge := gzippedTar(map[string]string{"release-manifests/blob": strings.Repeat("\x00", maxLayerDecodedBytes+1)})
		_, _, err := imageReferencesFromLayer([]byte(huge))
		if err == nil || !strings.Contains(err.Error(), "decoded content exceeds") {
			t.Fatalf("an over-bound decoded scan returned %v, want the bound error", err)
		}
	})
	t.Run("a cut exactly at a block boundary is the bound, not a missing file", func(t *testing.T) {
		// One entry fills the budget exactly, so the archive's next
		// block starts exactly at the bound and io.LimitedReader hands
		// tar an io.EOF where a header would be — tar reports a clean
		// archive end. The remaining count, not that clean end, must
		// classify the scan.
		sized := gzippedTar(map[string]string{"release-manifests/blob": strings.Repeat("\x00", maxLayerDecodedBytes-512)})
		body, found, err := imageReferencesFromLayer([]byte(sized))
		if err == nil || !strings.Contains(err.Error(), "decoded content exceeds") {
			t.Fatalf("a boundary-cut scan returned (found %v, err %v), want the bound error", found, err)
		}
		if found || body != nil {
			t.Errorf("a boundary-cut scan reported the file found: body %q", body)
		}
	})
}

// The tracked-payload provenance walk, current path: the OKD
// channel's newest payload in the tracked minor is the tracked
// identity, and its image-references map all three tracked
// components to full commits and digest-addressed images — current,
// naming the channel, the endpoint, the version, the payload digest,
// and every component's commit and digest.
func TestCheckTrackedPayloadCurrent(t *testing.T) {
	fixture := newOKDFixture(t, trackedPayloadLayer())
	tracked := okdPayloadRefPrefix + "sha256:" + fixture.payloadDigest
	tr := &fakeTransport{queues: fixture.queues()}
	c := trackedPayloadTestClient(tr)
	res, err := checkTrackedPayloadAgainst(context.Background(), c, payload.TrackedChannel, payload.TrackedVersion, tracked)
	if err != nil {
		t.Fatalf("checkTrackedPayloadAgainst: %v", err)
	}
	if res.state != stateCurrent {
		t.Fatalf("state = %v, want current; reason %q, details %+v", res.state, res.reason, res.details)
	}
	// Exactly the three protocol requests ran: the OKD graph, the
	// scos-release payload manifest, and the image-references layer.
	if got := tr.requestCount(); got != 3 {
		t.Errorf("the check made %d requests, want 3 (graph, manifest, layer)", got)
	}
	if !tr.requested(okdGraphURL + "?channel=" + payload.TrackedChannel) {
		t.Error("the OKD stream's graph was never consulted")
	}
	for _, want := range []string{
		payload.TrackedChannel + " on updates.okd.io",
		payload.TrackedVersion,
		"scos-release@sha256:" + abbrev(fixture.payloadDigest),
		"service-ca-operator to commit " + abbrev(fixtureServiceCACommit) + " (image sha256:" + abbrev(fixtureServiceCADigest) + ")",
		"machine-config-operator to commit " + abbrev(fixtureMCOCommit) + " (image sha256:" + abbrev(fixtureMCODigest) + ")",
		"kube-rbac-proxy to commit " + abbrev(fixtureKRPCommit) + " (image sha256:" + abbrev(fixtureKRPDigest) + ")",
	} {
		if !strings.Contains(res.reason, want) {
			t.Errorf("the current reason does not name %q: %s", want, res.reason)
		}
	}
}

// The newer-payload detector: the OKD channel's newest payload
// differs from the tracked identity, so the entry drifts (advisory)
// naming the new version, digest, and the three components' commits
// and digests — the bump signal the payload-source procedure starts
// from.
func TestCheckTrackedPayloadDriftedNamesTheNewerPayload(t *testing.T) {
	fixture := newOKDFixture(t, trackedPayloadLayer())
	tracked := okdPayloadRefPrefix + "sha256:" + strings.Repeat("9", 64)
	tr := &fakeTransport{queues: fixture.queues()}
	c := trackedPayloadTestClient(tr)
	res, err := checkTrackedPayloadAgainst(context.Background(), c, payload.TrackedChannel, payload.TrackedVersion, tracked)
	if err != nil {
		t.Fatalf("checkTrackedPayloadAgainst: %v", err)
	}
	if res.state != stateDrifted || len(res.details) != 1 || res.details[0].kind != driftNewerRelease {
		t.Fatalf("state %v, details %+v, want drifted with one newer-release detail", res.state, res.details)
	}
	detail := res.details[0].text
	for _, want := range []string{
		"the newest payload in " + payload.TrackedChannel + " on updates.okd.io is " + payload.TrackedVersion,
		"scos-release@sha256:" + abbrev(fixture.payloadDigest),
		payloadDigestTail(tracked),
		"service-ca-operator to commit " + abbrev(fixtureServiceCACommit),
		"machine-config-operator to commit " + abbrev(fixtureMCOCommit),
		"kube-rbac-proxy to commit " + abbrev(fixtureKRPCommit),
		"never an automatic promotion",
	} {
		if !strings.Contains(detail, want) {
			t.Errorf("the drift detail does not name %q: %s", want, detail)
		}
	}
}

// TestCheckTrackedPayloadUnknownShapes pins the ambiguity discipline
// on every unclassifiable shape: an outage, a graph with no node in
// the tracked minor, a newest node with a foreign payload reference,
// one version string carrying two payloads, a payload whose
// image-references is missing a tracked component, a duplicated
// component, a short commit, and a component whose image is not
// digest-addressed are all unknown results naming the broken
// invariant — never a guess, never drift.
func TestCheckTrackedPayloadUnknownShapes(t *testing.T) {
	duplicatedSCA := layerWithTags(
		operatorComponentTag("service-ca-operator", trackedPayloadSourceLocations[0], strings.Repeat("7", 40), strings.Repeat("7", 64)),
		operatorComponentTag("service-ca-operator-again", trackedPayloadSourceLocations[0], strings.Repeat("8", 40), strings.Repeat("8", 64)),
		operatorComponentTag("machine-config-operator", trackedPayloadSourceLocations[1], fixtureMCOCommit, fixtureMCODigest),
		operatorComponentTag("kube-rbac-proxy", trackedPayloadSourceLocations[2], fixtureKRPCommit, fixtureKRPDigest),
	)
	shortCommit := layerWithTags(
		operatorComponentTag("service-ca-operator", trackedPayloadSourceLocations[0], "abc", fixtureServiceCADigest),
		operatorComponentTag("machine-config-operator", trackedPayloadSourceLocations[1], fixtureMCOCommit, fixtureMCODigest),
		operatorComponentTag("kube-rbac-proxy", trackedPayloadSourceLocations[2], fixtureKRPCommit, fixtureKRPDigest),
	)
	floatingFrom := layerWithTags(
		`{"name":"service-ca-operator","from":{"kind":"DockerImage","name":"quay.io/okd/scos-content:latest"},"annotations":{"io.openshift.build.source-location":`+quote(trackedPayloadSourceLocations[0])+`,"io.openshift.build.commit.id":`+quote(fixtureServiceCACommit)+`}}`,
		operatorComponentTag("machine-config-operator", trackedPayloadSourceLocations[1], fixtureMCOCommit, fixtureMCODigest),
		operatorComponentTag("kube-rbac-proxy", trackedPayloadSourceLocations[2], fixtureKRPCommit, fixtureKRPDigest),
	)
	missingComponent := layerWithTags(
		operatorComponentTag("machine-config-operator", trackedPayloadSourceLocations[1], fixtureMCOCommit, fixtureMCODigest),
		operatorComponentTag("kube-rbac-proxy", trackedPayloadSourceLocations[2], fixtureKRPCommit, fixtureKRPDigest),
	)
	fabricatedHex := strings.Repeat("a", 64)
	cases := []struct {
		name   string
		queues func() map[string][]fakeResponse
		reason string
	}{
		{
			name: "the graph fetch fails",
			queues: func() map[string][]fakeResponse {
				url, err := stableChannelGraphURL(okdGraphURL, payload.TrackedChannel)
				if err != nil {
					t.Fatal(err)
				}
				return map[string][]fakeResponse{url: {{status: 503, body: "down"}}}
			},
			reason: "graph fetch failed",
		},
		{
			name: "the graph does not parse",
			queues: func() map[string][]fakeResponse {
				url, err := stableChannelGraphURL(okdGraphURL, payload.TrackedChannel)
				if err != nil {
					t.Fatal(err)
				}
				return map[string][]fakeResponse{url: {{status: 200, body: "<html>maintenance</html>"}}}
			},
			reason: "does not parse",
		},
		{
			name: "the graph carries no node in the tracked minor",
			queues: func() map[string][]fakeResponse {
				url, err := stableChannelGraphURL(okdGraphURL, payload.TrackedChannel)
				if err != nil {
					t.Fatal(err)
				}
				return map[string][]fakeResponse{url: {{status: 200, body: `{"nodes":[{"version":"4.22.0-okd-scos.10","payload":"quay.io/okd/scos-release@sha256:` + fabricatedHex + `"},{"version":"4.21.0-okd-scos.2","payload":"quay.io/okd/scos-release@sha256:` + strings.Repeat("b", 64) + `"}]}`}}}
			},
			reason: "carries no 5.0.x-okd-scos release node",
		},
		{
			name: "the newest node carries a foreign payload reference",
			queues: func() map[string][]fakeResponse {
				url, err := stableChannelGraphURL(okdGraphURL, payload.TrackedChannel)
				if err != nil {
					t.Fatal(err)
				}
				return map[string][]fakeResponse{url: {{status: 200, body: `{"nodes":[{"version":"5.0.0-okd-scos.10","payload":"registry.example/other@sha256:` + fabricatedHex + `"}]}`}}}
			},
			reason: "not the reviewed payload source",
		},
		{
			name: "one version string carries two payloads",
			queues: func() map[string][]fakeResponse {
				url, err := stableChannelGraphURL(okdGraphURL, payload.TrackedChannel)
				if err != nil {
					t.Fatal(err)
				}
				return map[string][]fakeResponse{url: {{status: 200, body: `{"nodes":[{"version":"5.0.0-okd-scos.10","payload":"quay.io/okd/scos-release@sha256:` + fabricatedHex + `"},{"version":"5.0.0-okd-scos.10","payload":"quay.io/okd/scos-release@sha256:` + strings.Repeat("b", 64) + `"}]}`}}}
			},
			reason: "the release is ambiguous",
		},
		{
			name: "a tracked component is missing",
			queues: func() map[string][]fakeResponse {
				return newOKDFixture(t, missingComponent).queues()
			},
			reason: "carries no component built from " + trackedPayloadSourceLocations[0],
		},
		{
			name: "a tracked component is duplicated",
			queues: func() map[string][]fakeResponse {
				return newOKDFixture(t, duplicatedSCA).queues()
			},
			reason: "2 components built from " + trackedPayloadSourceLocations[0],
		},
		{
			name: "a tracked component carries a short commit",
			queues: func() map[string][]fakeResponse {
				return newOKDFixture(t, shortCommit).queues()
			},
			reason: "not a full 40-hex SHA",
		},
		{
			name: "a tracked component's image is not digest-addressed",
			queues: func() map[string][]fakeResponse {
				return newOKDFixture(t, floatingFrom).queues()
			},
			reason: "not a sha256-digest-addressed reference",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := &fakeTransport{queues: tc.queues()}
			c := trackedPayloadTestClient(tr)
			res, err := checkTrackedPayloadAgainst(context.Background(), c, payload.TrackedChannel, payload.TrackedVersion, okdPayloadRefPrefix+"sha256:"+strings.Repeat("9", 64))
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

// TestNewestOKDStablePayloadAgainstTheRecordedGraph drives the OKD
// graph reduction over the recorded live stable-5.0 graph — the real
// version set and edge list as updates.okd.io served it 2026-12-15,
// not a hand-invented graph. The recording carries the live traps
// the selector exists for: a 4.22.0-okd-scos.10 node mixed into the
// 5.0 channel, and both .9 and .10 suffixes. Mutations of the
// recording pin the ordering and refusal rules.
func TestNewestOKDStablePayloadAgainstTheRecordedGraph(t *testing.T) {
	// The recorded values, probed live 2026-12-15 and frozen with the
	// recording: the tracked minor's newest node.
	const (
		recordedNewestVersion = "5.0.0-okd-scos.10"
		recordedNewestPayload = "quay.io/okd/scos-release@sha256:5832475ad52f70942c95a0cca021b9d86847fd9a6c95f3aa75a47bee7ae50aaf"
	)
	tracked, ok := parseOKDStableVersion(payload.TrackedVersion)
	if !ok {
		t.Fatalf("the tracked version %q does not parse", payload.TrackedVersion)
	}
	read := func() []byte {
		t.Helper()
		body, err := os.ReadFile(filepath.Join("testdata", "okd-stable-5.0-graph.json"))
		if err != nil {
			t.Fatalf("reading the recorded graph: %v", err)
		}
		return body
	}
	// mutate re-renders the recording after one JSON-level mutation.
	mutate := func(fn func(graph map[string]any)) []byte {
		t.Helper()
		var graph map[string]any
		if err := json.Unmarshal(read(), &graph); err != nil {
			t.Fatalf("the recorded graph does not parse: %v", err)
		}
		fn(graph)
		out, err := json.Marshal(graph)
		if err != nil {
			t.Fatalf("re-rendering the recorded graph: %v", err)
		}
		return out
	}
	nodes := func(graph map[string]any) []any {
		t.Helper()
		list, ok := graph["nodes"].([]any)
		if !ok {
			t.Fatal("the recorded graph carries no node list")
		}
		return list
	}
	t.Run("the recording selects the tracked minor's newest, not the mixed-in 4.22 node", func(t *testing.T) {
		version, payloadRef, err := newestOKDStablePayload(read(), payload.TrackedChannel, tracked)
		if err != nil {
			t.Fatalf("newestOKDStablePayload: %v", err)
		}
		if version != recordedNewestVersion {
			t.Errorf("newest version = %q, want %q (the mixed-in 4.22.0-okd-scos.10 node must never win)", version, recordedNewestVersion)
		}
		if payloadRef != recordedNewestPayload {
			t.Errorf("newest payload = %q, want the recorded %q", payloadRef, recordedNewestPayload)
		}
	})
	t.Run("an early-candidate node is skipped", func(t *testing.T) {
		body := mutate(func(graph map[string]any) {
			nodes(graph) // shape check
			graph["nodes"] = append(graph["nodes"].([]any), map[string]any{
				"version": "5.0.0-okd-scos.ec.1",
				"payload": okdPayloadRefPrefix + "sha256:" + strings.Repeat("e", 64),
			})
		})
		version, _, err := newestOKDStablePayload(body, payload.TrackedChannel, tracked)
		if err != nil {
			t.Fatalf("newestOKDStablePayload: %v", err)
		}
		if version != recordedNewestVersion {
			t.Errorf("newest version = %q, want the .ec node skipped and %q kept", version, recordedNewestVersion)
		}
	})
	t.Run("a newer suffix wins by numeric order, not string order", func(t *testing.T) {
		body := mutate(func(graph map[string]any) {
			graph["nodes"] = append(graph["nodes"].([]any), map[string]any{
				"version": "5.0.0-okd-scos.11",
				"payload": okdPayloadRefPrefix + "sha256:" + strings.Repeat("f", 64),
			})
		})
		version, payloadRef, err := newestOKDStablePayload(body, payload.TrackedChannel, tracked)
		if err != nil {
			t.Fatalf("newestOKDStablePayload: %v", err)
		}
		if version != "5.0.0-okd-scos.11" || !strings.HasSuffix(payloadRef, strings.Repeat("f", 64)) {
			t.Errorf("newest = %q/%q, want the appended .11 node (numeric .10 < .11; string order would rank .9 newest)", version, payloadRef)
		}
	})
	t.Run("a graph without the tracked minor is refused", func(t *testing.T) {
		body := mutate(func(graph map[string]any) {
			var kept []any
			for _, n := range nodes(graph) {
				node := n.(map[string]any)
				if v, _ := node["version"].(string); strings.HasPrefix(v, "5.0.0-okd-scos.") {
					continue
				}
				kept = append(kept, node)
			}
			graph["nodes"] = kept
		})
		_, _, err := newestOKDStablePayload(body, payload.TrackedChannel, tracked)
		if err == nil || !strings.Contains(err.Error(), "carries no 5.0.x-okd-scos release node") {
			t.Fatalf("a 4.22-only graph returned %v, want the tracked-minor refusal", err)
		}
	})
	t.Run("one version string with two payloads is refused", func(t *testing.T) {
		body := mutate(func(graph map[string]any) {
			graph["nodes"] = append(graph["nodes"].([]any), map[string]any{
				"version": recordedNewestVersion,
				"payload": okdPayloadRefPrefix + "sha256:" + strings.Repeat("d", 64),
			})
		})
		_, _, err := newestOKDStablePayload(body, payload.TrackedChannel, tracked)
		if err == nil || !strings.Contains(err.Error(), "the release is ambiguous") {
			t.Fatalf("a duplicated version returned %v, want the ambiguity refusal", err)
		}
	})
	t.Run("a benign duplicate is tolerated", func(t *testing.T) {
		body := mutate(func(graph map[string]any) {
			graph["nodes"] = append(graph["nodes"].([]any), map[string]any{
				"version": recordedNewestVersion,
				"payload": recordedNewestPayload,
			})
		})
		version, payloadRef, err := newestOKDStablePayload(body, payload.TrackedChannel, tracked)
		if err != nil {
			t.Fatalf("newestOKDStablePayload: %v", err)
		}
		if version != recordedNewestVersion || payloadRef != recordedNewestPayload {
			t.Errorf("newest = %q/%q, want the recorded pair despite the repeat", version, payloadRef)
		}
	})
}

// TestCheckTrackedPayloadRefusesBrokenConstants pins the structural
// failures: a tracked channel constant that is not a stable-<minor>
// name, or a tracked version outside the OKD stable grammar, fails
// the run before any request exists to issue.
func TestCheckTrackedPayloadRefusesBrokenConstants(t *testing.T) {
	c := trackedPayloadTestClient(&fakeTransport{})
	if _, err := checkTrackedPayloadAgainst(context.Background(), c, "fast-5.0", payload.TrackedVersion, payload.TrackedPayload); err == nil || !strings.Contains(err.Error(), "stable channels only") {
		t.Fatalf("a non-stable tracked channel returned %v, want the channel-discipline refusal", err)
	}
	if _, err := checkTrackedPayloadAgainst(context.Background(), c, payload.TrackedChannel, "5.0.4", payload.TrackedPayload); err == nil || !strings.Contains(err.Error(), "not a stable OKD release version") {
		t.Fatalf("a plain OCP tracked version returned %v, want the OKD-grammar refusal", err)
	}
}

// TestTrackedPayloadConstantsParse holds the production tracked
// identity to its own URL builders and grammar: the channel is a
// stable-<minor> name resolvable on the OKD endpoint, the version
// parses in the OKD stable form, and the payload is the OKD release
// image by digest, so the production check can issue its requests.
func TestTrackedPayloadConstantsParse(t *testing.T) {
	if _, err := stableChannelGraphURL(okdGraphURL, payload.TrackedChannel); err != nil {
		t.Errorf("the tracked channel %q is refused on the OKD endpoint: %v", payload.TrackedChannel, err)
	}
	if _, ok := parseOKDStableVersion(payload.TrackedVersion); !ok {
		t.Errorf("the tracked version %q is not a stable OKD X.Y.Z-okd-scos.N version", payload.TrackedVersion)
	}
	digest, ok := strings.CutPrefix(payload.TrackedPayload, okdPayloadRefPrefix+"sha256:")
	if !ok || !digestHex.MatchString(digest) {
		t.Errorf("the tracked payload %q is not %ssha256:<digest>", payload.TrackedPayload, okdPayloadRefPrefix)
	}
}

// quote renders s as one JSON string — the test-side spelling of the
// tag renderers' marshalling.
func quote(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic("test bug: " + err.Error())
	}
	return string(b)
}
