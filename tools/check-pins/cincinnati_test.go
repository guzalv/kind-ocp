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
	// The current result names the channel it consulted, so a
	// stale trackedStableChannel is visible in every weekly run.
	for _, want := range []string{trackedStableChannel, testFixturePayloadVersion} {
		if !strings.Contains(res.reason, want) {
			t.Errorf("the current reason does not name %q: %s", want, res.reason)
		}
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
// source's shape is unknown, never a guess — never drift. The
// registry-facing cases are built from digest-self-consistent
// fixtures, so each reaches the refusal it names instead of tripping
// the digest verification first.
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

// TestNewestStablePayload pins the graph reduction directly: the
// newest plain X.Y.Z node wins across mixed minors, non-release
// version shapes are skipped, and a payload that is not the public
// OCP release image by digest is refused. The digests are fabricated
// here: the reduction runs before any fetch, so nothing verifies them.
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

// TestCheckOpenShiftAPIAllAbsentIsUnknown pins the conservative side
// of the absence rule: 404s count as content drift only once another
// manifest from the same commit was served. An all-404 batch is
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
// other boundary: one manifest served plus seventeen 404s is drift
// naming every absence. The conservative unknown is reserved for the
// batch no manifest survived, where an unreadable commit and a removed
// layout look the same — a commit that renamed many paths is exactly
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
		t.Fatalf("state = %v, want drifted for one served manifest and seventeen absences; reason %q", res.state, res.reason)
	}
	text := res.details[0].text
	if !strings.Contains(text, "17 of the 18") {
		t.Errorf("the drift detail does not name the seventeen changes: %s", text)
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

// TestCheckOpenShiftAPIUnknownOnACRDFetchFailure pins the
// incomplete-comparison rule at the CRD stage: a manifest fetch that
// fails non-404, after its bounded retries, makes the whole entry
// unknown naming the manifest — an incomplete comparison never
// classifies as current or drifted.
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

// TestCheckOpenShiftAPIUnknownOnAnOversizedGraph pins the size cap's
// classification: a source response past the body cap fails the fetch
// — an unknown result, never drift. The production cap is exercised at
// a test-friendly bound; the classification is the cap size's, not a
// specific number's.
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
		// One entry whose header and content fill the budget exactly:
		// the archive's next block — the trailer's first zero block —
		// starts exactly at the bound, so io.LimitedReader hands tar
		// an io.EOF where a header would be and tar reports a clean
		// archive end. The remaining count, not that clean end, must
		// classify the scan: the bound ended it, and the file was
		// never shown absent.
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
