package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// insecureTransport trusts the https test servers' self-signed
// certificates, so the client's https-only rule is exercised over real
// TLS instead of being bypassed.
var insecureTransport = &http.Transport{
	TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
}

// fakeTransport serves canned responses two ways: exact-URL files
// (content fetches — CRD manifests, upstream files) and prefix queues
// (protocol flows, where each request consumes the head of the
// matching queue and an exhausted queue fails). It never dials, so
// tests stay network-free; the client's URL and redirect validation
// still runs in full, because that happens before the transport is
// consulted. It records every request's URL, Referer header, and
// Authorization header, so tests can pin where requests went, that
// none carried a Referer, and which requests carried a bearer token.
type fakeTransport struct {
	mu       sync.Mutex
	queues   map[string][]fakeResponse
	files    map[string]fakeResponse
	requests []string
	referers []string
	auths    []string
}

// fakeResponse is one canned transport result: a response, or a
// transport error.
type fakeResponse struct {
	status int
	header http.Header
	body   string
	err    error
	// readErr, when set, is delivered by the response body after all
	// of body's bytes: the shape of a connection reset mid-body.
	readErr error
	// readErrTogether, when set, delivers readErr in the same Read
	// that returns body's final bytes: the io.Reader contract allows
	// bytes and a non-EOF error in one call, the shape of a reset
	// arriving with the last chunk.
	readErrTogether bool
}

func (f *fakeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req.URL.String())
	f.referers = append(f.referers, req.Header.Get("Referer"))
	f.auths = append(f.auths, req.Header.Get("Authorization"))
	// A cancelled request never reaches a real server; the fake honors
	// the same contract so the client's cancellation path is exercised
	// as it would be over a real connection.
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	if resp, ok := f.files[req.URL.String()]; ok {
		return resp.respond(req), nil
	}
	for prefix, queue := range f.queues {
		if !strings.HasPrefix(req.URL.String(), prefix) {
			continue
		}
		if len(queue) == 0 {
			return nil, fmt.Errorf("fakeTransport: queue for %s is exhausted", prefix)
		}
		resp := queue[0]
		f.queues[prefix] = queue[1:]
		if resp.err != nil {
			return nil, resp.err
		}
		return resp.respond(req), nil
	}
	return nil, fmt.Errorf("fakeTransport: no canned response for %s", req.URL)
}

// respond renders one canned result as an http.Response.
func (r fakeResponse) respond(req *http.Request) *http.Response {
	header := r.header
	if header == nil {
		header = http.Header{}
	}
	var body io.Reader = strings.NewReader(r.body)
	if r.readErr != nil {
		body = &failingReader{b: []byte(r.body), err: r.readErr, errWithBytes: r.readErrTogether}
	}
	return &http.Response{
		StatusCode: r.status,
		Status:     fmt.Sprintf("%d %s", r.status, http.StatusText(r.status)),
		Header:     header,
		Body:       io.NopCloser(body),
		Request:    req,
	}
}

// failingReader delivers b and then err: some bytes arrive, then the
// read fails — a mid-body transport failure after the headers. With
// errWithBytes set, the Read that returns the last of b returns err
// together with it — the io.Reader contract allows bytes and a
// non-EOF error in the same call.
type failingReader struct {
	b            []byte
	err          error
	errWithBytes bool
}

func (r *failingReader) Read(p []byte) (int, error) {
	if len(r.b) == 0 {
		return 0, r.err
	}
	n := copy(p, r.b)
	r.b = r.b[n:]
	if len(r.b) == 0 && r.errWithBytes {
		return n, r.err
	}
	return n, nil
}

func (f *fakeTransport) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

// requested reports whether one exact URL was consulted.
func (f *fakeTransport) requested(url string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, got := range f.requests {
		if got == url {
			return true
		}
	}
	return false
}

// requestedMatching reports whether any consulted request's URL
// contains substr — the assertion for "this destination was never even
// addressed", which does not depend on predicting the exact URL.
func (f *fakeTransport) requestedMatching(substr string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, got := range f.requests {
		if strings.Contains(got, substr) {
			return true
		}
	}
	return false
}

// sentReferers returns the Referer header of every request made, in
// order. The client must never send one — not on the original request
// and not on any redirect hop.
func (f *fakeTransport) sentReferers() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.referers...)
}

// sentAuthorizations returns the Authorization header of every request
// made, in order — the record the registry token-handshake tests pin
// the bearer token's use against.
func (f *fakeTransport) sentAuthorizations() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.auths...)
}

// recordedSleeper replaces the production sleeper: it records every
// wait it was asked for and returns immediately, so backoff behavior
// is asserted without real sleeps.
type recordedSleeper struct {
	mu    sync.Mutex
	waits []time.Duration
}

func (s *recordedSleeper) sleep(ctx context.Context, d time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.waits = append(s.waits, d)
	return ctx.Err()
}

func (s *recordedSleeper) recorded() []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Duration(nil), s.waits...)
}

// pinnedClock is a fixed clock; tests move it explicitly.
type pinnedClock struct{ t time.Time }

func (p *pinnedClock) now() time.Time { return p.t }

// testClient builds a client over the fake transport with the recorded
// sleeper and a pinned clock, returning all three.
func testClient(queues map[string][]fakeResponse, allowedHosts ...string) (*boundedClient, *fakeTransport, *recordedSleeper, *pinnedClock) {
	tr := &fakeTransport{queues: queues, files: map[string]fakeResponse{}}
	sleeper := &recordedSleeper{}
	clock := &pinnedClock{t: time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)}
	c := &boundedClient{
		transport:    tr,
		allowedHosts: allowedHosts,
		timeout:      5 * time.Second,
		retries:      3,
		maxBody:      1024,
		sleep:        sleeper.sleep,
		now:          clock.now,
	}
	return c, tr, sleeper, clock
}

// TestGetRefusesNonHttpsAndUnreviewedDestinations pins the destination
// rule: the request URL must be absolute https on an allowed host, and
// nothing is consulted when it is not — no request leaves the client
// for a refused URL.
func TestGetRefusesNonHttpsAndUnreviewedDestinations(t *testing.T) {
	c, tr, _, _ := testClient(map[string][]fakeResponse{}, "api.example.test")
	for name, url := range map[string]string{
		"plain http":      "http://api.example.test/graph",
		"no scheme":       "api.example.test/graph",
		"unreviewed host": "https://evil.test/graph",
		// An exact allowlist entry does not open its subdomains; only
		// wildcard entries do.
		"subdomain of exactly-allowed host": "https://sub.api.example.test/graph",
	} {
		if _, err := c.get(context.Background(), url); err == nil {
			t.Errorf("%s: get(%q) succeeded, want a refusal", name, url)
		}
	}
	if tr.requestCount() != 0 {
		t.Errorf("a refused URL still reached the transport: %v", tr.requests)
	}
}

// TestGetAcceptsWildcardHosts pins the wildcard rule the registry
// checker needs: quay.io's blob endpoint redirects to CDN subdomains
// under *.quay.io.
func TestGetAcceptsWildcardHosts(t *testing.T) {
	hosts := []string{"quay.io", "*.quay.io"}
	for _, host := range []string{"quay.io", "cdn01.quay.io", "cdn-us-5.quay.io"} {
		u := "https://" + host + "/v2/"
		if _, err := parseAllowedURL(u, hosts); err != nil {
			t.Errorf("parseAllowedURL(%q) = %v, want allowed", u, err)
		}
	}
	// The wildcard does not open lookalike registrable domains.
	if _, err := parseAllowedURL("https://notquay.io/v2/", hosts); err == nil {
		t.Error("parseAllowedURL(notquay.io) allowed under *.quay.io, want a refusal")
	}
}

// TestGetRefusesUnreviewedRedirects pins the redirect half of the
// destination rule: a redirect to a non-https URL or an unreviewed host
// is refused before the redirected request is ever issued.
func TestGetRefusesUnreviewedRedirects(t *testing.T) {
	c, _, _, _ := testClient(map[string][]fakeResponse{
		"https://api.example.test/redirect-http": {
			{status: 302, header: http.Header{"Location": {"http://api.example.test/target"}}},
		},
		"https://api.example.test/redirect-away": {
			{status: 302, header: http.Header{"Location": {"https://evil.test/target"}}},
		},
		"https://api.example.test/redirect-home": {
			{status: 302, header: http.Header{"Location": {"https://api.example.test/target"}}},
		},
		"https://api.example.test/target": {
			{status: 200, body: "ok"},
		},
	}, "api.example.test")

	if _, err := c.get(context.Background(), "https://api.example.test/redirect-http"); err == nil {
		t.Error("an http redirect was followed, want a refusal")
	}
	if _, err := c.get(context.Background(), "https://api.example.test/redirect-away"); err == nil {
		t.Error("a redirect to an unreviewed host was followed, want a refusal")
	}
	// The same-host redirect stays allowed, and the target is fetched.
	body, err := c.get(context.Background(), "https://api.example.test/redirect-home")
	if err != nil {
		t.Fatalf("the reviewed redirect was refused: %v", err)
	}
	if string(body) != "ok" {
		t.Errorf("redirected body = %q, want %q", body, "ok")
	}
}

// TestGetRefusedRedirectsNeverNameTheHost pins the hostname half of
// the diagnostics rule, the shape a review-round probe found: a
// redirect's Location is upstream-provided text, its host included,
// so a refused redirect's failure carries the fixed unreviewed-host
// reason and the original reviewed URL — never the refused target's
// hostname — and the refusal happens inside the redirect policy,
// before the hop request is ever sent.
func TestGetRefusedRedirectsNeverNameTheHost(t *testing.T) {
	const hostMarker = "UPSTREAM-ONLY-HOSTNAME-MARKER"
	c, tr, _, _ := testClient(map[string][]fakeResponse{}, "api.example.test")
	tr.files["https://api.example.test/redirect"] = fakeResponse{
		status: 302,
		header: http.Header{"Location": {fmt.Sprintf("https://%s.test/target", hostMarker)}},
	}
	_, err := c.get(context.Background(), "https://api.example.test/redirect")
	if err == nil {
		t.Fatal("a redirect to an unreviewed host was followed, want a refusal")
	}
	if strings.Contains(err.Error(), hostMarker) {
		t.Errorf("the refusal named the unreviewed target's hostname: %v", err)
	}
	if !strings.Contains(err.Error(), "the redirect's destination host is not one of the reviewed sources") {
		t.Errorf("the refusal does not carry the fixed unreviewed-host reason: %v", err)
	}
	if !strings.Contains(err.Error(), "https://api.example.test/redirect") {
		t.Errorf("the refusal does not name the original reviewed URL: %v", err)
	}
	// Refusal before send: the destination rule runs inside the
	// redirect policy, before the hop request is issued, so the
	// marker host is never addressed — not on the first attempt and
	// not on any retry.
	if tr.requestedMatching(hostMarker) {
		t.Errorf("the unreviewed target was addressed: %v", tr.requests)
	}
	if !tr.requested("https://api.example.test/redirect") {
		t.Error("the original reviewed URL was never consulted, so nothing proved the refusal path")
	}
}

// TestGetTimesOutAgainstAStalledServer pins the per-request timeout
// against a real server that accepts the connection and never answers.
func TestGetTimesOutAgainstAStalledServer(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release // stall until the test releases the handler
	}))
	// LIFO: release the stalled handler first, then let Server.Close
	// (which waits for outstanding requests) proceed.
	defer srv.Close()
	defer close(release)
	c := &boundedClient{
		transport:    insecureTransport,
		allowedHosts: []string{strings.TrimPrefix(srv.URL, "https://")},
		timeout:      50 * time.Millisecond,
		retries:      0, // one attempt: the timeout itself is under test
		maxBody:      1024,
		sleep:        sleepContext,
		now:          time.Now,
	}
	start := time.Now()
	_, err := c.get(context.Background(), srv.URL+"/graph")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("a stalled server produced a result, want a timeout error")
	}
	if !strings.Contains(err.Error(), "the request timed out") {
		t.Errorf("the error does not name a timeout: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Errorf("the stalled fetch took %s, want a fast timeout failure", elapsed)
	}
}

// TestGetRetriesWithinItsBoundAndThenFails pins the retry bound: a
// dead source is attempted exactly once per retry (four attempts for
// three retries), each preceded by a backoff wait.
func TestGetRetriesWithinItsBoundAndThenFails(t *testing.T) {
	c, tr, sleeper, _ := testClient(map[string][]fakeResponse{
		"https://api.example.test/graph": {
			{status: 503, body: "down"},
			{status: 503, body: "down"},
			{status: 503, body: "down"},
			{status: 503, body: "down"},
			{status: 503, body: "down"}, // must never be served
		},
	}, "api.example.test")
	_, err := c.get(context.Background(), "https://api.example.test/graph")
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("a permanently failing source returned %v, want the status error", err)
	}
	if got := tr.requestCount(); got != 4 {
		t.Errorf("a dead source was attempted %d times, want 4 (one per retry)", got)
	}
	waits := sleeper.recorded()
	if len(waits) != 3 {
		t.Errorf("recorded %d backoff waits, want 3", len(waits))
	}
}

// TestGetRecoversAfterTransientFailures pins the recovery path: a
// source that fails twice then answers is fetched whole, with the
// exponential fallback waits between attempts.
func TestGetRecoversAfterTransientFailures(t *testing.T) {
	c, tr, sleeper, _ := testClient(map[string][]fakeResponse{
		"https://api.example.test/graph": {
			{status: 500, body: "boom"},
			{err: fmt.Errorf("connection reset by peer")},
			{status: 200, body: `{"nodes":[]}`},
		},
	}, "api.example.test")
	body, err := c.get(context.Background(), "https://api.example.test/graph")
	if err != nil {
		t.Fatalf("a transiently failing source did not recover: %v", err)
	}
	if string(body) != `{"nodes":[]}` {
		t.Errorf("body = %q, want the served JSON", body)
	}
	if got := tr.requestCount(); got != 3 {
		t.Errorf("the source was attempted %d times, want 3", got)
	}
	waits := sleeper.recorded()
	if len(waits) != 2 {
		t.Fatalf("recorded %d backoff waits, want 2", len(waits))
	}
	// No rate-limit signal: exponential backoff, base then double.
	if waits[0] != backoffBase || waits[1] != 2*backoffBase {
		t.Errorf("exponential backoff waits = %v, want [%s %s]", waits, backoffBase, 2*backoffBase)
	}
}

// TestGetDoesNotRetryClientErrors pins the other half of the retry
// rule: a 4xx other than 429 is terminal — retrying a 404 cannot
// produce a different file.
func TestGetDoesNotRetryClientErrors(t *testing.T) {
	c, tr, _, _ := testClient(map[string][]fakeResponse{
		"https://api.example.test/graph": {
			{status: 404, body: "no such channel"},
			{status: 200, body: "must not be served"},
		},
	}, "api.example.test")
	_, err := c.get(context.Background(), "https://api.example.test/graph")
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("a 404 returned %v, want the status error", err)
	}
	if got := tr.requestCount(); got != 1 {
		t.Errorf("a 404 was retried: %d attempts, want 1", got)
	}
}

// TestGetRetries403OnlyOnARateLimitSignal pins the 403 half of the
// retry rule: GitHub serves its rate limits as 403 as well as 429, so
// a 403 carrying the X-RateLimit pair or a parseable Retry-After is
// retried with the header-derived wait — and an ordinary 403 stays
// terminal.
func TestGetRetries403OnlyOnARateLimitSignal(t *testing.T) {
	t.Run("403 with the X-RateLimit pair recovers", func(t *testing.T) {
		c, _, sleeper, _ := testClient(map[string][]fakeResponse{
			"https://api.example.test/graph": {
				{status: 403, header: header("X-RateLimit-Remaining", "0", "X-RateLimit-Reset", "1795780830"), body: "rate limited"}, // reset 2026-11-27 12:00:30 UTC, 30s past the pinned clock
				{status: 200, body: "ok"},
			},
		}, "api.example.test")
		if _, err := c.get(context.Background(), "https://api.example.test/graph"); err != nil {
			t.Fatalf("get: %v", err)
		}
		if waits := sleeper.recorded(); len(waits) != 1 || waits[0] != 30*time.Second {
			t.Errorf("a rate-limited 403 produced waits %v, want [30s]", waits)
		}
	})
	t.Run("403 with Retry-After recovers", func(t *testing.T) {
		c, _, sleeper, _ := testClient(map[string][]fakeResponse{
			"https://api.example.test/graph": {
				{status: 403, header: header("Retry-After", "7"), body: "slow down"},
				{status: 200, body: "ok"},
			},
		}, "api.example.test")
		if _, err := c.get(context.Background(), "https://api.example.test/graph"); err != nil {
			t.Fatalf("get: %v", err)
		}
		if waits := sleeper.recorded(); len(waits) != 1 || waits[0] != 7*time.Second {
			t.Errorf("a Retry-After 403 produced waits %v, want [7s]", waits)
		}
	})
	t.Run("an ordinary 403 is terminal", func(t *testing.T) {
		c, tr, sleeper, _ := testClient(map[string][]fakeResponse{
			"https://api.example.test/graph": {
				{status: 403, body: "forbidden"},
				{status: 200, body: "must not be served"},
			},
		}, "api.example.test")
		_, err := c.get(context.Background(), "https://api.example.test/graph")
		if err == nil || !strings.Contains(err.Error(), "403") {
			t.Fatalf("an ordinary 403 returned %v, want the status error", err)
		}
		if got := tr.requestCount(); got != 1 {
			t.Errorf("an ordinary 403 was retried: %d attempts, want 1", got)
		}
		if waits := sleeper.recorded(); len(waits) != 0 {
			t.Errorf("an ordinary 403 waited %v, want none", waits)
		}
	})
}

// TestGetRetriesTransientBodyReadFailures pins the read half of the
// retry rule: a 200 whose body dies mid-read is a transient failure
// and gets the same bounded budget, while a body past the size cap is
// deterministic and never retried.
func TestGetRetriesTransientBodyReadFailures(t *testing.T) {
	t.Run("recovers after a mid-body failure", func(t *testing.T) {
		c, tr, sleeper, _ := testClient(map[string][]fakeResponse{
			"https://api.example.test/blob": {
				{status: 200, body: `{"partial":`, readErr: fmt.Errorf("connection reset by peer")},
				{status: 200, body: `{"whole":"body"}`},
			},
		}, "api.example.test")
		body, err := c.get(context.Background(), "https://api.example.test/blob")
		if err != nil {
			t.Fatalf("a mid-body failure did not recover: %v", err)
		}
		if string(body) != `{"whole":"body"}` {
			t.Errorf("body = %q, want the re-fetched whole body", body)
		}
		if got := tr.requestCount(); got != 2 {
			t.Errorf("the source was attempted %d times, want 2", got)
		}
		if waits := sleeper.recorded(); len(waits) != 1 {
			t.Errorf("the mid-body failure recorded %d waits, want 1", len(waits))
		}
	})
	t.Run("recovers when the failure arrives with the bytes", func(t *testing.T) {
		// The io.Reader contract allows one Read to return bytes and
		// a non-EOF error together; a failure below the cap keeps its
		// retry budget whatever shape it arrives in.
		c, tr, sleeper, _ := testClient(map[string][]fakeResponse{
			"https://api.example.test/blob": {
				{status: 200, body: `{"partial":`, readErr: io.ErrUnexpectedEOF, readErrTogether: true},
				{status: 200, body: `{"whole":"body"}`},
			},
		}, "api.example.test")
		body, err := c.get(context.Background(), "https://api.example.test/blob")
		if err != nil {
			t.Fatalf("a read failure arriving with the bytes did not recover: %v", err)
		}
		if string(body) != `{"whole":"body"}` {
			t.Errorf("body = %q, want the re-fetched whole body", body)
		}
		if got := tr.requestCount(); got != 2 {
			t.Errorf("the source was attempted %d times, want 2", got)
		}
		if waits := sleeper.recorded(); len(waits) != 1 {
			t.Errorf("the mid-body failure recorded %d waits, want 1", len(waits))
		}
	})
	t.Run("a persistent read failure exhausts the budget", func(t *testing.T) {
		c, tr, sleeper, _ := testClient(map[string][]fakeResponse{
			"https://api.example.test/blob": {
				{status: 200, body: "x", readErr: fmt.Errorf("connection reset by peer")},
				{status: 200, body: "x", readErr: fmt.Errorf("connection reset by peer")},
				{status: 200, body: "x", readErr: fmt.Errorf("connection reset by peer")},
				{status: 200, body: "x", readErr: fmt.Errorf("connection reset by peer")},
			},
		}, "api.example.test")
		_, err := c.get(context.Background(), "https://api.example.test/blob")
		if err == nil || !strings.Contains(err.Error(), "reading the response body failed") {
			t.Fatalf("a persistent read failure returned %v, want the fixed read-failure reason", err)
		}
		if got := tr.requestCount(); got != 4 {
			t.Errorf("the source was attempted %d times, want the 4 bounded attempts", got)
		}
		if waits := sleeper.recorded(); len(waits) != 3 {
			t.Errorf("the persistent read failure recorded %d waits, want 3", len(waits))
		}
	})
}

// TestGetBoundsRedirectLoops pins the redirect bound against a
// self-redirecting source: the chain stops at maxRedirects, the error
// is retried like any transport error, and the retry budget caps the
// whole affair.
func TestGetBoundsRedirectLoops(t *testing.T) {
	c, tr, sleeper, _ := testClient(map[string][]fakeResponse{}, "api.example.test")
	tr.files["https://api.example.test/loop"] = fakeResponse{
		status: 302,
		header: http.Header{"Location": {"https://api.example.test/loop"}},
	}
	_, err := c.get(context.Background(), "https://api.example.test/loop")
	if err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") {
		t.Fatalf("a self-redirect loop returned %v, want the redirect-bound error", err)
	}
	// Four attempts, each spending one request per hop up to the ten
	// the redirect bound allows: the eleventh is refused before it
	// reaches the transport.
	if got := tr.requestCount(); got != (maxRetries+1)*maxRedirects {
		t.Errorf("the loop made %d requests, want %d attempts of %d requests each", got, maxRetries+1, maxRedirects)
	}
	if waits := sleeper.recorded(); len(waits) != maxRetries {
		t.Errorf("the loop recorded %d backoff waits, want %d", len(waits), maxRetries)
	}
}

// TestGetRefusesUserinfo pins the no-userinfo half of the destination
// rule, on the request URL and on redirect targets alike: Go derives
// Basic credentials from userinfo and sends them to the host, so a
// URL carrying userinfo is refused before any such request leaves the
// client.
func TestGetRefusesUserinfo(t *testing.T) {
	t.Run("on the request URL", func(t *testing.T) {
		c, tr, _, _ := testClient(map[string][]fakeResponse{}, "api.example.test")
		if _, err := c.get(context.Background(), "https://user:pass@api.example.test/graph"); err == nil {
			t.Error("a userinfo-carrying URL was allowed, want a refusal")
		}
		if got := tr.requestCount(); got != 0 {
			t.Errorf("a refused URL still reached the transport: %d requests", got)
		}
	})
	t.Run("on a redirect target", func(t *testing.T) {
		c, tr, _, _ := testClient(map[string][]fakeResponse{
			"https://api.example.test/redirect": {
				{status: 302, header: http.Header{"Location": {"https://user:pass@api.example.test/target"}}},
			},
		}, "api.example.test")
		if _, err := c.get(context.Background(), "https://api.example.test/redirect"); err == nil {
			t.Error("a userinfo-carrying redirect was followed, want a refusal")
		}
		if tr.requested("https://user:pass@api.example.test/target") || tr.requested("https://api.example.test/target") {
			t.Error("the userinfo-carrying redirect target was fetched, want a refusal before the request")
		}
	})
}

// TestGetHonorsRetryAfter pins the Retry-After half of the rate-limit
// policy: delay-seconds and HTTP-date both replace the exponential
// fallback, and the wait is clamped to the maximum.
func TestGetHonorsRetryAfter(t *testing.T) {
	t.Run("delay-seconds", func(t *testing.T) {
		c, _, sleeper, _ := testClient(map[string][]fakeResponse{
			"https://api.example.test/graph": {
				{status: 429, header: http.Header{"Retry-After": {"7"}}, body: "slow down"},
				{status: 200, body: "ok"},
			},
		}, "api.example.test")
		if _, err := c.get(context.Background(), "https://api.example.test/graph"); err != nil {
			t.Fatalf("get: %v", err)
		}
		if waits := sleeper.recorded(); len(waits) != 1 || waits[0] != 7*time.Second {
			t.Errorf("Retry-After: 7 produced waits %v, want [7s]", waits)
		}
	})
	t.Run("http-date", func(t *testing.T) {
		c, _, sleeper, clock := testClient(map[string][]fakeResponse{
			"https://api.example.test/graph": {
				{status: 503, header: http.Header{"Retry-After": {"Fri, 27 Nov 2026 12:00:45 GMT"}}, body: "down"},
				{status: 200, body: "ok"},
			},
		}, "api.example.test")
		if _, err := c.get(context.Background(), "https://api.example.test/graph"); err != nil {
			t.Fatalf("get: %v", err)
		}
		// The pinned clock reads 12:00:00; the date names 12:00:45.
		if waits := sleeper.recorded(); len(waits) != 1 || waits[0] != 45*time.Second {
			t.Errorf("a 45-second Retry-After date produced waits %v, want [45s] (clock %s)", waits, clock.now())
		}
	})
}

// TestGetHonorsRateLimitHeaders pins the GitHub-style X-RateLimit pair:
// a remaining count of zero with a future reset epoch replaces the
// exponential fallback; other remaining counts do not.
func TestGetHonorsRateLimitHeaders(t *testing.T) {
	t.Run("exhausted with a future reset", func(t *testing.T) {
		c, _, sleeper, _ := testClient(map[string][]fakeResponse{
			"https://api.example.test/graph": {
				{status: 429, header: header(
					"X-RateLimit-Remaining", "0",
					"X-RateLimit-Reset", "1795780830"), body: "rate limited"}, // reset 2026-11-27 12:00:30 UTC, 30s past the pinned clock
				{status: 200, body: "ok"},
			},
		}, "api.example.test")
		if _, err := c.get(context.Background(), "https://api.example.test/graph"); err != nil {
			t.Fatalf("get: %v", err)
		}
		if waits := sleeper.recorded(); len(waits) != 1 || waits[0] != 30*time.Second {
			t.Errorf("a reset 30s out produced waits %v, want [30s]", waits)
		}
	})
	t.Run("remaining quota is not a rate-limit signal", func(t *testing.T) {
		c, _, sleeper, _ := testClient(map[string][]fakeResponse{
			"https://api.example.test/graph": {
				{status: 429, header: header(
					"X-RateLimit-Remaining", "12",
					"X-RateLimit-Reset", "1795780830"), body: "odd"},
				{status: 200, body: "ok"},
			},
		}, "api.example.test")
		if _, err := c.get(context.Background(), "https://api.example.test/graph"); err != nil {
			t.Fatalf("get: %v", err)
		}
		if waits := sleeper.recorded(); len(waits) != 1 || waits[0] != backoffBase {
			t.Errorf("remaining quota produced waits %v, want the exponential fallback [%s]", waits, backoffBase)
		}
	})
}

// header builds an http.Header with canonicalized keys (Set), the way
// a real response's headers arrive; a map literal would carry the raw
// key spelling and Header.Get would miss it.
func header(pairs ...string) http.Header {
	h := http.Header{}
	for i := 0; i+1 < len(pairs); i += 2 {
		h.Set(pairs[i], pairs[i+1])
	}
	return h
}

// TestRetryWaitClamping pins the clamp directly: hostile or ancient
// header values can only shrink or saturate a wait, never grow it past
// the bound, and negative results clamp to zero (retry immediately).
func TestRetryWaitClamping(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		header http.Header
		want   time.Duration
	}{
		{"retry-after seconds", header("Retry-After", "7"), 7 * time.Second},
		{"retry-after past date", header("Retry-After", "Thu, 26 Nov 2026 12:00:00 GMT"), 0},
		{"retry-after unparseable falls through to backoff", header("Retry-After", "soon"), 2 * time.Second},
		{"retry-after int64-max seconds saturates, not wraps", header("Retry-After", strconv.FormatInt(math.MaxInt64, 10)), 60 * time.Second},
		{"reset past", header("X-RateLimit-Remaining", "0", "X-RateLimit-Reset", "1795777200"), 0}, // an hour before the pinned clock
		{"reset far future is clamped", header("X-RateLimit-Remaining", "0", "X-RateLimit-Reset", "4102444800"), 60 * time.Second},
		{"retry-after huge is clamped", header("Retry-After", "99999"), 60 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{Header: tc.header}
			if got := retryWait(resp, 0, func() time.Time { return now }); got != tc.want {
				t.Errorf("retryWait = %s, want %s", got, tc.want)
			}
		})
	}
	// Exponential growth saturates at the clamp rather than overflowing.
	resp := &http.Response{Header: http.Header{}}
	if got := retryWait(resp, 30, func() time.Time { return now }); got != maxRetryWait {
		t.Errorf("retryWait at attempt 30 = %s, want the %s clamp", got, maxRetryWait)
	}
	// A transport error (no response) falls back to exponential backoff.
	if got := retryWait(nil, 1, func() time.Time { return now }); got != 2*backoffBase {
		t.Errorf("retryWait(nil, 1) = %s, want %s", got, 2*backoffBase)
	}
}

// TestGetCapsBodies pins the size cap: a body over the bound is an
// error naming it, and a body at the bound passes whole.
func TestGetCapsBodies(t *testing.T) {
	t.Run("over the cap", func(t *testing.T) {
		c, tr, sleeper, _ := testClient(map[string][]fakeResponse{
			"https://api.example.test/blob": {
				{status: 200, body: strings.Repeat("a", 1025)},
			},
		}, "api.example.test")
		_, err := c.get(context.Background(), "https://api.example.test/blob")
		if err == nil || !strings.Contains(err.Error(), "body exceeds") {
			t.Fatalf("an oversized body returned %v, want the size-cap error", err)
		}
		// The cap is deterministic: another attempt would serve the
		// same bytes, so the budget is never spent on it.
		if got := tr.requestCount(); got != 1 {
			t.Errorf("an oversized body was retried: %d attempts, want 1", got)
		}
		if waits := sleeper.recorded(); len(waits) != 0 {
			t.Errorf("an oversized body waited %v, want none", waits)
		}
	})
	t.Run("over the cap, with the failure arriving with the final bytes", func(t *testing.T) {
		// The chunk that crosses the cap can arrive in the same Read
		// that fails — io.ReadAll returns both the bytes and the
		// error. The cap is checked first: the body is past the bound
		// whatever the read error says, so the failure is the size
		// cap's after one attempt, never a retried read failure (the
		// review round's probe made four requests and waited 2s, 4s,
		// and 8s here).
		c, tr, sleeper, _ := testClient(map[string][]fakeResponse{
			"https://api.example.test/blob": {
				{status: 200, body: strings.Repeat("a", 1025), readErr: io.ErrUnexpectedEOF, readErrTogether: true},
				{status: 200, body: "must not be served"},
			},
		}, "api.example.test")
		_, err := c.get(context.Background(), "https://api.example.test/blob")
		if err == nil || !strings.Contains(err.Error(), "body exceeds") {
			t.Fatalf("an oversized body with a failing final read returned %v, want the size-cap error", err)
		}
		if got := tr.requestCount(); got != 1 {
			t.Errorf("an oversized body with a failing final read was retried: %d attempts, want 1", got)
		}
		if waits := sleeper.recorded(); len(waits) != 0 {
			t.Errorf("an oversized body with a failing final read waited %v, want none", waits)
		}
	})
	t.Run("exactly at the cap", func(t *testing.T) {
		c, _, _, _ := testClient(map[string][]fakeResponse{
			"https://api.example.test/blob": {
				{status: 200, body: strings.Repeat("a", 1024)},
			},
		}, "api.example.test")
		body, err := c.get(context.Background(), "https://api.example.test/blob")
		if err != nil {
			t.Fatalf("a body at the cap failed: %v", err)
		}
		if len(body) != 1024 {
			t.Errorf("body length = %d, want 1024", len(body))
		}
	})
}

// TestGetAbortsOnCancelledContext pins that a cancelled context ends
// the retry loop immediately with the caller's error, not after
// exhausting the budget.
func TestGetAbortsOnCancelledContext(t *testing.T) {
	c, tr, _, _ := testClient(map[string][]fakeResponse{
		"https://api.example.test/graph": {
			{status: 503, body: "down"},
			{status: 503, body: "down"},
		},
	}, "api.example.test")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := c.get(ctx, "https://api.example.test/graph")
	if err == nil {
		t.Fatal("a cancelled context produced a result, want the context error")
	}
	if got := tr.requestCount(); got > 1 {
		t.Errorf("a cancelled context still made %d attempts, want at most 1", got)
	}
}

// TestGetFollowsRelativeRedirects pins Location resolution: a relative
// Location resolves against the URL that served it (the current hop,
// not the original), and the followed request carries no Referer.
func TestGetFollowsRelativeRedirects(t *testing.T) {
	c, tr, _, _ := testClient(map[string][]fakeResponse{}, "api.example.test")
	tr.files["https://api.example.test/dir/page"] = fakeResponse{
		status: 302,
		header: http.Header{"Location": {"/other"}},
	}
	tr.files["https://api.example.test/other"] = fakeResponse{status: 200, body: "ok"}
	body, err := c.get(context.Background(), "https://api.example.test/dir/page")
	if err != nil {
		t.Fatalf("the relative redirect was refused: %v", err)
	}
	if string(body) != "ok" {
		t.Errorf("body = %q, want %q", body, "ok")
	}
	if !tr.requested("https://api.example.test/other") {
		t.Errorf("the redirect was not resolved against the serving hop: %v", tr.requests)
	}
	for _, ref := range tr.sentReferers() {
		if ref != "" {
			t.Errorf("a request carried a Referer: %q", ref)
		}
	}
}

// TestGetTreatsALocationlessRedirectAsFinal pins the 3xx edge: a
// redirect status that names nowhere to go is a final response, the
// same call net/http makes, and it is not retriable.
func TestGetTreatsALocationlessRedirectAsFinal(t *testing.T) {
	c, tr, _, _ := testClient(map[string][]fakeResponse{}, "api.example.test")
	tr.files["https://api.example.test/r"] = fakeResponse{status: 302}
	_, err := c.get(context.Background(), "https://api.example.test/r")
	if err == nil || !strings.Contains(err.Error(), "unexpected status 302") {
		t.Fatalf("a locationless 302 returned %v, want the status error", err)
	}
	if got := tr.requestCount(); got != 1 {
		t.Errorf("the locationless 302 was retried: %d attempts, want 1", got)
	}
}

// TestRedirectFailuresNeverNameTheTarget pins the diagnostics rule the
// fixed-reason classification exists for: the live Quay blob redirect
// carries signed query values in its Location, and a Location can
// carry userinfo too, so no failure message may contain the redirect
// target — only the original reviewed URL and the reason class. The
// secret marker planted in every target must stay absent from the
// error, whatever fails: the destination rule, the Location's own
// parse (net/http parses a Location before consulting the redirect
// policy and embeds it raw in the failure), the transport on the hop,
// or the redirect bound (the exhausted-chain *url.Error names the
// loop's URL, its query included). net/http wraps every Do failure in
// a *url.Error naming the last request — the hop target, its query
// included, or the raw Location for a policy refusal — so the
// classification at the reporting boundary is what keeps all of it
// out.
func TestRedirectFailuresNeverNameTheTarget(t *testing.T) {
	const secret = "SUPER-SECRET-SIGNED-VALUE"
	cases := []struct {
		name     string
		location string
	}{
		{"non-https target", "http://api.example.test/target?sig=" + secret},
		{"unreviewed host", "https://evil.test/target?sig=" + secret},
		{"userinfo target", "https://user:pass@api.example.test/target?sig=" + secret},
		{"unparseable location", "https://api.example.test/target?sig=" + secret + "\x00://not-a-url"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, tr, _, _ := testClient(map[string][]fakeResponse{}, "api.example.test")
			tr.files["https://api.example.test/redirect"] = fakeResponse{
				status: 302,
				header: http.Header{"Location": {tc.location}},
			}
			_, err := c.get(context.Background(), "https://api.example.test/redirect")
			if err == nil {
				t.Fatalf("the redirect was followed, want a refusal")
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("the failure leaked the redirect target's signed value: %v", err)
			}
			if !strings.Contains(err.Error(), "https://api.example.test/redirect") {
				t.Errorf("the failure does not name the original reviewed URL: %v", err)
			}
			for _, ref := range tr.sentReferers() {
				if ref != "" {
					t.Errorf("a request carried a Referer: %q", ref)
				}
			}
		})
	}
	t.Run("transport failure on the hop", func(t *testing.T) {
		// Four transport failures — one per attempt — so the final
		// error is the hop's cause, not the fake's exhausted-queue
		// message. net/http wraps each in a *url.Error naming the hop
		// target with its query; the surfaced error must carry only
		// the fixed reason class.
		tr := &fakeTransport{
			queues: map[string][]fakeResponse{
				"https://api.example.test/hop": {
					{err: fmt.Errorf("connection reset by peer")},
					{err: fmt.Errorf("connection reset by peer")},
					{err: fmt.Errorf("connection reset by peer")},
					{err: fmt.Errorf("connection reset by peer")},
				},
			},
			files: map[string]fakeResponse{
				"https://api.example.test/redirect": {
					status: 302,
					header: http.Header{"Location": {"https://api.example.test/hop?sig=" + secret}},
				},
			},
		}
		c := platformRedirectTestClient(t, tr)
		_, err := c.get(context.Background(), "https://api.example.test/redirect")
		if err == nil {
			t.Fatal("the hop failure was swallowed, want an error")
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("the failure leaked the hop target's signed value: %v", err)
		}
		if strings.Contains(err.Error(), "/hop") {
			t.Errorf("the failure names the hop target (the *url.Error wrapper survived): %v", err)
		}
		if !strings.Contains(err.Error(), "the request failed") {
			t.Errorf("the failure does not carry the fixed request-failure reason: %v", err)
		}
		if !strings.Contains(err.Error(), "https://api.example.test/redirect") {
			t.Errorf("the failure does not name the original reviewed URL: %v", err)
		}
	})
	t.Run("a real dial failure on an allowed hop", func(t *testing.T) {
		// The same rule over a real transport: a redirect to a
		// reviewed host on a dead port (the verifier's probe shape —
		// what net/http actually returns is a *url.Error naming the
		// dialed address) surfaces as the fixed reason and the
		// original URL, never the hop.
		hop := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://127.0.0.1:1/target?sig="+secret, http.StatusFound)
		}))
		defer hop.Close()
		c := &boundedClient{
			transport:    insecureTransport,
			allowedHosts: []string{strings.TrimPrefix(hop.URL, "https://"), "127.0.0.1:1"},
			timeout:      5 * time.Second,
			retries:      0,
			maxBody:      1024,
			sleep:        sleepContext,
			now:          time.Now,
		}
		_, err := c.get(context.Background(), hop.URL+"/start")
		if err == nil {
			t.Fatal("a hop to a dead port produced a result, want a failure")
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "/target") {
			t.Errorf("the failure names the hop target: %v", err)
		}
		if !strings.Contains(err.Error(), "the request failed") {
			t.Errorf("the failure does not carry the fixed request-failure reason: %v", err)
		}
		if !strings.Contains(err.Error(), hop.URL+"/start") {
			t.Errorf("the failure does not name the original reviewed URL: %v", err)
		}
	})
	t.Run("an unparseable Location over a real server", func(t *testing.T) {
		// net/http embeds the raw Location verbatim in its own
		// parse-failure message ("failed to parse Location header
		// %q", client.go), so the classification — not the message —
		// keeps those bytes out. The invalid percent escape must sit
		// in the PATH: url.Parse keeps a query's escapes raw (a bad
		// escape there parses fine and the redirect is followed),
		// while a path escape is unescaped and rejected.
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "https://api.example.test/leaked%zz"+secret)
			w.WriteHeader(http.StatusFound)
		}))
		defer srv.Close()
		c := &boundedClient{
			transport:    insecureTransport,
			allowedHosts: []string{strings.TrimPrefix(srv.URL, "https://"), "api.example.test"},
			timeout:      5 * time.Second,
			retries:      0,
			maxBody:      1024,
			sleep:        sleepContext,
			now:          time.Now,
		}
		_, err := c.get(context.Background(), srv.URL+"/start")
		if err == nil {
			t.Fatal("an unparseable Location was followed, want a failure")
		}
		if !strings.Contains(err.Error(), "the redirect's Location does not name a parseable URL") {
			t.Errorf("the failure does not carry the fixed Location-parse reason: %v", err)
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "leaked%zz") {
			t.Errorf("the failure leaked the raw Location's bytes: %v", err)
		}
		if !strings.Contains(err.Error(), srv.URL+"/start") {
			t.Errorf("the failure does not name the original reviewed URL: %v", err)
		}
	})
	t.Run("the redirect bound on a self-redirecting server with a signed query", func(t *testing.T) {
		// The bound's own failure: the exhausted-chain *url.Error
		// names the loop's URL, its query included, so the surfaced
		// reason must be the fixed bound text and the original URL.
		// The signed query enters at the first hop and rides every
		// later one — the original request itself stays clean.
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			loc := r.URL.RequestURI()
			if r.URL.RawQuery == "" {
				loc += "?sig=" + secret
			}
			w.Header().Set("Location", loc)
			w.WriteHeader(http.StatusFound)
		}))
		defer srv.Close()
		c := &boundedClient{
			transport:    insecureTransport,
			allowedHosts: []string{strings.TrimPrefix(srv.URL, "https://")},
			timeout:      5 * time.Second,
			retries:      0, // one attempt: the chain bound itself is under test
			maxBody:      1024,
			sleep:        sleepContext,
			now:          time.Now,
		}
		_, err := c.get(context.Background(), srv.URL+"/start")
		if err == nil {
			t.Fatal("a self-redirect loop produced a result, want the bound error")
		}
		if !strings.Contains(err.Error(), "stopped after 10 redirects") {
			t.Errorf("the failure does not carry the fixed redirect-bound reason: %v", err)
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("the failure leaked the loop URL's signed query: %v", err)
		}
		if !strings.Contains(err.Error(), srv.URL+"/start") {
			t.Errorf("the failure does not name the original reviewed URL: %v", err)
		}
	})
}

// platformRedirectTestClient builds a client over tr with the
// production bounds and the recorded sleeper, for redirect tests that
// need the files/queues split rather than testClient's queues-only
// construction.
func platformRedirectTestClient(t *testing.T, tr *fakeTransport) *boundedClient {
	t.Helper()
	c := newBoundedClient(tr, "api.example.test")
	c.sleep = (&recordedSleeper{}).sleep
	return c
}

// TestGetTimesOutAcrossTheRedirectChain pins that the per-attempt
// timeout spans the whole chain, not one hop: a first server that
// redirects to a second server which never answers fails at the
// attempt deadline, fast.
func TestGetTimesOutAcrossTheRedirectChain(t *testing.T) {
	release := make(chan struct{})
	stalled := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	hop := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, stalled.URL+"/blob", http.StatusFound)
	}))
	// LIFO: release the stalled handler first, then let the servers'
	// Close (which waits for outstanding requests) proceed.
	defer hop.Close()
	defer stalled.Close()
	defer close(release)
	c := &boundedClient{
		transport:    insecureTransport,
		allowedHosts: []string{strings.TrimPrefix(hop.URL, "https://"), strings.TrimPrefix(stalled.URL, "https://")},
		timeout:      100 * time.Millisecond,
		retries:      0, // one attempt: the chain deadline itself is under test
		maxBody:      1024,
		sleep:        sleepContext,
		now:          time.Now,
	}
	start := time.Now()
	_, err := c.get(context.Background(), hop.URL+"/start")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("a stalled redirect target produced a result, want a timeout error")
	}
	if !strings.Contains(err.Error(), "the request timed out") {
		t.Errorf("the error does not name a timeout: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Errorf("the stalled chain took %s, want a fast timeout failure", elapsed)
	}
}

// TestGetDiscardsNon200Bodies pins the diagnostics rule the review
// round found missing, over real TLS servers: a redirect whose
// Location carries a signed query value, answered by a 403 whose body
// echoes the request URI it was served — the shape a redirected error
// page takes — must surface as the reviewed URL and the status alone.
// The body is discarded unread, so nothing it echoes can reach the
// diagnostic; and the 403 server also proves, on the real transport,
// that the redirected request carried no Referer (net/http derives one
// from the previous hop before consulting the redirect policy; the
// policy deletes it).
func TestGetDiscardsNon200Bodies(t *testing.T) {
	const secret = "SUPER-SECRET-SIGNED-VALUE"
	referers := make(chan string, 1)
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case referers <- r.Referer():
		default:
		}
		w.WriteHeader(http.StatusForbidden)
		// The echo shape: the error page names the request URI it was
		// served, signed query value included.
		_, _ = fmt.Fprintln(w, "denied:", r.URL.RequestURI())
	}))
	hop := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/blob?sig="+secret, http.StatusFound)
	}))
	// LIFO: the servers' Close waits for outstanding requests.
	defer target.Close()
	defer hop.Close()
	c := &boundedClient{
		transport:    insecureTransport,
		allowedHosts: []string{strings.TrimPrefix(hop.URL, "https://"), strings.TrimPrefix(target.URL, "https://")},
		timeout:      5 * time.Second,
		retries:      0, // an ordinary 403 is terminal: one attempt is the whole exchange
		maxBody:      1024,
		sleep:        sleepContext,
		now:          time.Now,
	}
	_, err := c.get(context.Background(), hop.URL+"/start")
	if err == nil {
		t.Fatal("the redirected 403 produced a result, want the status error")
	}
	if !strings.Contains(err.Error(), "403") {
		t.Errorf("the error does not name the status: %v", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("the error leaked the echoed request URI's signed value: %v", err)
	}
	if !strings.Contains(err.Error(), hop.URL+"/start") {
		t.Errorf("the error does not name the original reviewed URL: %v", err)
	}
	select {
	case ref := <-referers:
		if ref != "" {
			t.Errorf("the redirected request carried a Referer: %q", ref)
		}
	default:
		t.Error("the 403 server was never reached, so nothing proved the Referer rule")
	}
	t.Run("a rate-limited 403, retried", func(t *testing.T) {
		// The committed shape above ends at one attempt (an ordinary
		// 403 is terminal); a 403 carrying a rate-limit signal is
		// retried, and every retried attempt's echoed body must be
		// discarded too — the leak shape is per response, not per
		// exchange.
		var hits atomic.Int64
		target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusForbidden)
			// The echo shape, on every attempt.
			_, _ = fmt.Fprintln(w, "denied:", r.URL.RequestURI())
		}))
		hop := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/blob?sig="+secret, http.StatusFound)
		}))
		// LIFO: the servers' Close waits for outstanding requests.
		defer target.Close()
		defer hop.Close()
		sleeper := &recordedSleeper{}
		c := &boundedClient{
			transport:    insecureTransport,
			allowedHosts: []string{strings.TrimPrefix(hop.URL, "https://"), strings.TrimPrefix(target.URL, "https://")},
			timeout:      5 * time.Second,
			retries:      1,
			maxBody:      1024,
			sleep:        sleeper.sleep,
			now:          time.Now,
		}
		_, err := c.get(context.Background(), hop.URL+"/start")
		if err == nil || !strings.Contains(err.Error(), "403") {
			t.Fatalf("the retried rate-limited 403 returned %v, want the status error", err)
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("the error leaked an echoed request URI's signed value: %v", err)
		}
		if !strings.Contains(err.Error(), hop.URL+"/start") {
			t.Errorf("the error does not name the original reviewed URL: %v", err)
		}
		// Two server hits — the attempt and its one retry — prove the
		// retried exchange really ran, so its discarded body is
		// covered, not assumed.
		if got := hits.Load(); got != 2 {
			t.Errorf("the 403 server answered %d requests, want 2 (the attempt and its one retry)", got)
		}
		if waits := sleeper.recorded(); len(waits) != 1 || waits[0] != 1*time.Second {
			t.Errorf("the retry waits = %v, want the single Retry-After wait [1s]", waits)
		}
	})
}
