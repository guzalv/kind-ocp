package main

import (
	"github.com/stackrox/kind-ocp/internal/digestcheck"

	"context"
	"strings"
	"testing"
)

// The existence gate's hermetic suite: the four resolution states over
// a small fixture table spanning the three registries, the handshake
// sequence, the run-level fail-loud exit semantics, and the
// repo-side-pin refusals — each classification asserted against the
// requests it actually made.

// fixtureDigestA/B/C are fabricated digests: the existence gate reads
// status and shape, never content hashes, so the digests only need to
// be well-formed.
var (
	fixtureDigestA = strings.Repeat("a", 64)
	fixtureDigestB = strings.Repeat("b", 64)
	fixtureDigestC = strings.Repeat("c", 64)
)

// fixtureTargets spans the three registries the gate reads: quay.io
// (which serves some repositories' manifests without a token), ghcr.io
// and docker.io (which always challenge anonymous reads first).
func fixtureTargets() []pinnedImage {
	return []pinnedImage{
		{what: "fixture/serviceca (OperatorImage)", ref: "quay.io/openshift/origin-service-ca-operator@sha256:" + fixtureDigestA},
		{what: "fixture/compliance (DefaultCatalogServerImage)", ref: "ghcr.io/complianceascode/compliance-operator-catalog@sha256:" + fixtureDigestB},
		{what: "fixture/monitoring (BuilderImage)", ref: "docker.io/library/golang:1.27.4-alpine@sha256:" + fixtureDigestC},
	}
}

// fixtureManifestBody is the valid registry manifest every resolvable
// canned read serves — a 200 body that is not a manifest is unknown,
// not existence, and the shape check must run on every 200.
const fixtureManifestBody = "canned existence fixture body"

// fixtureManifestURLs resolves the fixture table's manifest URLs,
// repositories, and handshakes, failing the test on a malformed
// fixture.
type fixtureProbe struct {
	url    string
	repo   string
	auth   digestcheck.Auth
	target pinnedImage
}

func fixtureManifestURLs(t *testing.T) []fixtureProbe {
	t.Helper()
	targets := fixtureTargets()
	out := make([]fixtureProbe, 0, len(targets))
	for _, target := range targets {
		url, repo, auth, err := digestcheck.PinnedDigestURL(target.ref)
		if err != nil {
			t.Fatalf("the fixture pin %q does not parse: %v", target.ref, err)
		}
		if auth == nil {
			t.Fatalf("the fixture pin %q carries no handshake", target.ref)
		}
		out = append(out, fixtureProbe{url: url, repo: repo, auth: *auth, target: target})
	}
	return out
}

// All three registries challenge anonymous reads and serve the retry:
// current, with the handshake's exact request sequence — per target a
// refused read, a token request, an authorized retry, and nothing
// else; only the retries carry the bearer token.
func TestCheckImageDigestsHandshakeSequence(t *testing.T) {
	queues := map[string][]fakeResponse{}
	files := map[string]fakeResponse{}
	for _, p := range fixtureManifestURLs(t) {
		queues[p.url] = []fakeResponse{
			{status: 401, body: `{"errors":[{"code":"UNAUTHORIZED"}]}`},
			{status: 200, body: manifestWithLayers(fixtureManifestBody + " " + p.repo)},
		}
		files[digestcheck.AnonymousTokenURL(p.auth, p.repo)] = fakeResponse{status: 200, body: quayTokenJSON("fixture-anonymous-token")}
	}
	tr := &fakeTransport{queues: queues, files: files}
	c, _ := existenceTestClient(tr)
	res, err := checkImageDigestsAgainst(context.Background(), c, fixtureTargets())
	if err != nil {
		t.Fatalf("checkImageDigestsAgainst: %v", err)
	}
	if res.state != stateCurrent {
		t.Fatalf("state = %v, want current; reason %q, details %+v", res.state, res.reason, res.details)
	}
	if got := tr.requestCount(); got != 3*len(fixtureTargets()) {
		t.Errorf("the check made %d requests, want %d (per target: a refused read, a token request, an authorized retry)", got, 3*len(fixtureTargets()))
	}
	authorized := 0
	for _, auth := range tr.sentAuthorizations() {
		switch auth {
		case "":
		case "Bearer fixture-anonymous-token":
			authorized++
		default:
			t.Errorf("a request carried an unexpected Authorization header: %q", auth)
		}
	}
	if authorized != len(fixtureTargets()) {
		t.Errorf("%d requests carried the bearer token, want %d (one authorized retry per target)", authorized, len(fixtureTargets()))
	}
	for _, referer := range tr.sentReferers() {
		if referer != "" {
			t.Errorf("a request carried a Referer: %q", referer)
		}
	}
	// Every registry's token request went to its own endpoint with the
	// repository's pull scope.
	for _, p := range fixtureManifestURLs(t) {
		if !tr.requested(digestcheck.AnonymousTokenURL(p.auth, p.repo)) {
			t.Errorf("the %s read never requested its registry's anonymous token", p.target.what)
		}
	}
}

// The public-repository fast path: quay.io serves some repositories'
// manifests without a token, and a direct 200 resolves without any
// handshake.
func TestCheckImageDigestsDirectReadResolves(t *testing.T) {
	files := map[string]fakeResponse{}
	for _, p := range fixtureManifestURLs(t) {
		files[p.url] = fakeResponse{status: 200, body: manifestWithLayers(fixtureManifestBody)}
	}
	tr := &fakeTransport{files: files}
	c, _ := existenceTestClient(tr)
	res, err := checkImageDigestsAgainst(context.Background(), c, fixtureTargets())
	if err != nil {
		t.Fatalf("checkImageDigestsAgainst: %v", err)
	}
	if res.state != stateCurrent {
		t.Fatalf("state = %v, want current; reason %q", res.state, res.reason)
	}
	if got := tr.requestCount(); got != len(fixtureTargets()) {
		t.Errorf("the check made %d requests, want %d (one direct read per target)", got, len(fixtureTargets()))
	}
	if !strings.Contains(res.reason, "all 3 pinned image digests resolve") {
		t.Errorf("the current reason does not carry the resolved count: %s", res.reason)
	}
}

// The missing state: a 404 from the registry — the origin CI tag
// garbage-collection mode — fails the check, naming the pin, its
// layer, and the failure mode. When a not-anonymously-pullable pin
// rides along, both appear and missing wins the state (both fail the
// run; the summary names each).
func TestCheckImageDigestsMissingFailsNamingThePin(t *testing.T) {
	urls := fixtureManifestURLs(t)
	queues := map[string][]fakeResponse{
		urls[0].url: {
			{status: 404, body: `{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`},
		},
		urls[1].url: {
			{status: 401},
			{status: 401},
		},
		urls[2].url: {
			{status: 200, body: manifestWithLayers(fixtureManifestBody)},
		},
	}
	files := map[string]fakeResponse{
		digestcheck.AnonymousTokenURL(urls[1].auth, urls[1].repo): {status: 200, body: quayTokenJSON("t")},
	}
	tr := &fakeTransport{queues: queues, files: files}
	c, _ := existenceTestClient(tr)
	res, err := checkImageDigestsAgainst(context.Background(), c, fixtureTargets())
	if err != nil {
		t.Fatalf("checkImageDigestsAgainst: %v", err)
	}
	if res.state != stateMissing {
		t.Fatalf("state = %v, want missing; reason %q, details %+v", res.state, res.reason, res.details)
	}
	if len(res.details) != 2 {
		t.Fatalf("the result carries %d details, want 2 (the missing pin and the unpullable one; the resolved one is a count, not a detail)", len(res.details))
	}
	missing, unpullable := res.details[0], res.details[1]
	if missing.kind != driftMissingDigest || unpullable.kind != driftUnpullableDigest {
		t.Fatalf("the detail kinds are %q and %q, want missing then not-anonymously-pullable", missing.kind, unpullable.kind)
	}
	for _, want := range []string{urls[0].target.what, urls[0].target.ref, "no longer resolves", "every create using it fails at rollout"} {
		if !strings.Contains(missing.text, want) {
			t.Errorf("the missing detail does not name %q: %s", want, missing.text)
		}
	}
	for _, want := range []string{urls[1].target.what, urls[1].target.ref, "not anonymously pullable", "kind nodes pull anonymously"} {
		if !strings.Contains(unpullable.text, want) {
			t.Errorf("the unpullable detail does not name %q: %s", want, unpullable.text)
		}
	}
	if !strings.Contains(res.reason, "1 of 3") || !strings.Contains(res.reason, "1 missing, 1 not anonymously pullable") {
		t.Errorf("the reason does not carry the counts: %s", res.reason)
	}
}

// The unpullable state alone: the registry refuses the read even with
// the anonymous token, so the entry classifies not-anonymously-pullable.
func TestCheckImageDigestsUnpullableAfterTheHandshake(t *testing.T) {
	urls := fixtureManifestURLs(t)
	files := map[string]fakeResponse{}
	queues := map[string][]fakeResponse{}
	for i, p := range urls {
		if i == 0 {
			// The challenged target: direct 401, token granted, retry
			// still 401 — the token carries no pull action.
			queues[p.url] = []fakeResponse{{status: 401}, {status: 401}}
			files[digestcheck.AnonymousTokenURL(p.auth, p.repo)] = fakeResponse{status: 200, body: quayTokenJSON("grants-nothing")}
			continue
		}
		files[p.url] = fakeResponse{status: 200, body: manifestWithLayers(fixtureManifestBody)}
	}
	tr := &fakeTransport{queues: queues, files: files}
	c, _ := existenceTestClient(tr)
	res, err := checkImageDigestsAgainst(context.Background(), c, fixtureTargets())
	if err != nil {
		t.Fatalf("checkImageDigestsAgainst: %v", err)
	}
	if res.state != stateUnpullable {
		t.Fatalf("state = %v, want not-anonymously-pullable; reason %q, details %+v", res.state, res.reason, res.details)
	}
	if len(res.details) != 1 || res.details[0].kind != driftUnpullableDigest {
		t.Fatalf("the result carries details %+v, want one not-anonymously-pullable detail", res.details)
	}
}

// A throttled 403 that outlasts the client's retries is advisory, not
// a denial: the target classifies unknown — a rate-limited registry
// must not report a live pin as not-anonymously-pullable and fail the
// run. The handshake shape is the security finding's: a successful
// token request followed by a throttled 403.
func TestCheckImageDigestsThrottled403IsAdvisory(t *testing.T) {
	urls := fixtureManifestURLs(t)
	files := map[string]fakeResponse{}
	queues := map[string][]fakeResponse{}
	for i, p := range urls {
		if i == 0 {
			// Direct 401, token granted, then the authorized read is
			// throttled on every attempt: the post-token 403 carries
			// Retry-After, so the client retries and exhausts.
			queues[p.url] = []fakeResponse{{status: 401}}
			for range 4 {
				queues[p.url] = append(queues[p.url], fakeResponse{status: 403, header: header("Retry-After", "1"), body: "slow down"})
			}
			files[digestcheck.AnonymousTokenURL(p.auth, p.repo)] = fakeResponse{status: 200, body: quayTokenJSON("throttled-anyway")}
			continue
		}
		files[p.url] = fakeResponse{status: 200, body: manifestWithLayers(fixtureManifestBody)}
	}
	tr := &fakeTransport{queues: queues, files: files}
	c, sleeper := existenceTestClient(tr)
	res, err := checkImageDigestsAgainst(context.Background(), c, fixtureTargets())
	if err != nil {
		t.Fatalf("checkImageDigestsAgainst: %v", err)
	}
	if res.state != stateUnknown {
		t.Fatalf("state = %v, want unknown; reason %q, details %+v", res.state, res.reason, res.details)
	}
	if len(res.details) != 1 || res.details[0].kind != driftUnreachableDigest {
		t.Fatalf("the result carries details %+v, want one unreachable detail", res.details)
	}
	if !strings.Contains(res.details[0].text, "rate-limited") {
		t.Errorf("the unknown detail does not name the throttle: %s", res.details[0].text)
	}
	if waits := sleeper.recorded(); len(waits) != 3 {
		t.Errorf("the throttled read recorded %d waits, want 3 (one per retry)", len(waits))
	}
}

// The unknown state stays advisory: a 5xx the bounded retries cannot
// clear, and a 200 body that is not a manifest, classify the target
// unknown — the entry reports unknown, and neither fails the run.
func TestCheckImageDigestsUnknownIsAdvisory(t *testing.T) {
	urls := fixtureManifestURLs(t)
	files := map[string]fakeResponse{
		// A 200 error page: not a manifest, so not existence.
		urls[0].url: {status: 200, body: "<html>maintenance</html>"},
	}
	queues := map[string][]fakeResponse{
		urls[1].url: {{status: 503, body: "down"}, {status: 503, body: "down"}, {status: 503, body: "down"}, {status: 503, body: "down"}},
		urls[2].url: {{status: 200, body: manifestWithLayers(fixtureManifestBody)}},
	}
	tr := &fakeTransport{queues: queues, files: files}
	c, sleeper := existenceTestClient(tr)
	res, err := checkImageDigestsAgainst(context.Background(), c, fixtureTargets())
	if err != nil {
		t.Fatalf("an unreachable registry failed the run: %v", err)
	}
	if res.state != stateUnknown {
		t.Fatalf("state = %v, want unknown; reason %q, details %+v", res.state, res.reason, res.details)
	}
	if len(res.details) != 2 {
		t.Fatalf("the result carries %d details, want 2 (the error page and the 5xx)", len(res.details))
	}
	for _, d := range res.details {
		if d.kind != driftUnreachableDigest {
			t.Errorf("the detail kind is %q, want unreachable", d.kind)
		}
	}
	// The 5xx exhausted its bounded retries before classifying.
	if waits := sleeper.recorded(); len(waits) != 3 {
		t.Errorf("the 5xx target recorded %d backoff waits, want the 3 bounded retries", len(waits))
	}
}

// A broken token endpoint is an outage, not a pullability verdict: the
// handshake could not run, so the target is unknown — never
// not-anonymously-pullable.
func TestCheckImageDigestsBrokenAuthEndpointIsUnknown(t *testing.T) {
	urls := fixtureManifestURLs(t)
	queues := map[string][]fakeResponse{
		urls[0].url: {{status: 401}},
	}
	files := map[string]fakeResponse{
		digestcheck.AnonymousTokenURL(urls[0].auth, urls[0].repo): {status: 503, body: "down"},
	}
	tr := &fakeTransport{queues: queues, files: files}
	c, sleeper := existenceTestClient(tr)
	res, err := checkImageDigestsAgainst(context.Background(), c, fixtureTargets()[:1])
	if err != nil {
		t.Fatalf("checkImageDigestsAgainst: %v", err)
	}
	if res.state != stateUnknown || len(res.details) != 1 || res.details[0].kind != driftUnreachableDigest {
		t.Fatalf("state %v, details %+v, want unknown with one unreachable detail", res.state, res.details)
	}
	if waits := sleeper.recorded(); len(waits) != 3 {
		t.Errorf("the broken token endpoint recorded %d backoff waits, want the 3 bounded retries", len(waits))
	}
}

// TestCheckImageDigestsRefusesBrokenPins pins the structural side:
// a malformed pin, a pin on an unlisted registry, and an empty target
// table fail the run before any request exists to issue.
func TestCheckImageDigestsRefusesBrokenPins(t *testing.T) {
	cases := []struct {
		name    string
		targets []pinnedImage
		want    string
	}{
		{
			name:    "no digest",
			targets: []pinnedImage{{what: "fixture/x", ref: "quay.io/repo/image:tag"}},
			want:    "carries no @sha256 digest",
		},
		{
			name:    "short digest",
			targets: []pinnedImage{{what: "fixture/x", ref: "quay.io/repo/image@sha256:abc"}},
			want:    "not sha256:<64 hex characters>",
		},
		{
			name:    "an unlisted registry",
			targets: []pinnedImage{{what: "fixture/x", ref: "registry.example/repo/image@sha256:" + fixtureDigestA}},
			want:    "a source-policy change, not a bump",
		},
		{
			name:    "a path segment",
			targets: []pinnedImage{{what: "fixture/x", ref: "quay.io/repo/../image@sha256:" + fixtureDigestA}},
			want:    "the path segment",
		},
		{
			name:    "an empty table",
			targets: nil,
			want:    "carries no pins",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := &fakeTransport{}
			c, _ := existenceTestClient(tr)
			_, err := checkImageDigestsAgainst(context.Background(), c, tc.targets)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("the broken pin returned %v, want a refusal naming %q", err, tc.want)
			}
			if got := tr.requestCount(); got != 0 {
				t.Errorf("the refusal issued %d requests, want none — a broken pin fails the run before the network", got)
			}
		})
	}
}

// TestExistenceTargetsParse holds the production table to the URL
// builder: every real pinned digest reference parses onto one of the
// three registries, so a malformed production pin fails here, not in
// the nightly job. Duplicates are legal — the three builder images
// share one digest, and a failure must name every pin holding it.
func TestExistenceTargetsParse(t *testing.T) {
	targets := existenceTargets()
	if len(targets) < 15 {
		t.Fatalf("the production table carries %d targets, want at least the 15 singly-named constants (the ImagePins tables append more)", len(targets))
	}
	for _, target := range existenceTargets() {
		if _, _, _, err := digestcheck.PinnedDigestURL(target.ref); err != nil {
			t.Errorf("the production pin %q does not parse: %v", target.ref, err)
		}
	}
}

// The run-level fail-loud contract (review P1-1): a complete report
// with one missing pinned digest still renders — the report is the
// evidence — but run fails naming the pin, its layer, and the failure
// mode. With every digest resolvable, run exits nil (the
// TestRunProducesACompleteReport side of the contract).
func TestRunFailsWhenAPinnedDigestIsMissing(t *testing.T) {
	tr := cannedSourcesTransport(t)
	// Flip one existence target to a refused 404 — the service-ca
	// operator image, the pin the 2026-12 garbage-collections killed.
	var flipped string
	for _, target := range existenceTargets() {
		if target.what == "internal/layers/serviceca (OperatorImage)" {
			url, _, _, err := digestcheck.PinnedDigestURL(target.ref)
			if err != nil {
				t.Fatalf("the real pin %q does not parse: %v", target.ref, err)
			}
			flipped = url
			break
		}
	}
	if flipped == "" {
		t.Fatal("the service-ca operator image is not in the existence table")
	}
	tr.files[flipped] = fakeResponse{status: 404, body: `{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`}

	var b strings.Builder
	err := run(context.Background(), &b, nil, realRepoFiles(), tr)
	if err == nil {
		t.Fatal("run exited nil with a missing pinned digest, want the fail-loud refusal")
	}
	for _, want := range []string{
		"pinned image digest(s) no longer resolve",
		"internal/layers/serviceca (OperatorImage)",
		"every create using them fails at rollout",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q:\n%s", want, err)
		}
	}
	// The report still rendered, and the entry's status line carries
	// the state and the counts.
	got := b.String()
	if !strings.Contains(got, "status:    missing — 21 of 22") {
		t.Errorf("the report does not carry the missing entry's status line; got:\n%s", firstLines(got))
	}
	if !strings.Contains(got, "1 missing") {
		t.Errorf("the summary does not count the missing digest; got:\n%s", firstLines(got))
	}
}

// firstLines returns the first lines of s (the report header and
// summary), for failure messages.
func firstLines(s string) string {
	lines := strings.Split(s, "\n")
	if len(lines) > 8 {
		lines = lines[:8]
	}
	return strings.Join(lines, "\n")
}
