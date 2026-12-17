package digestcheck

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// The bounded fetcher's own discipline: what it sends, what it
// refuses, and how it fails — asserted against the requests it
// actually made. One bounded attempt per request: nothing here waits
// on a retry, and a transient failure is final the first time.

// newTestFetcher builds a fetcher over tr.
func newTestFetcher(tr http.RoundTripper) *preflightFetcher {
	return &preflightFetcher{transport: tr}
}

// A 200 body comes back whole, with the Accept and Authorization
// headers the caller named and no Referer.
func TestFetcherSendsTheHeadersAndNoReferer(t *testing.T) {
	var gotAccept, gotAuth, gotReferer string
	var gotPath string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		gotAccept = req.Header.Get("Accept")
		gotAuth = req.Header.Get("Authorization")
		gotReferer = req.Header.Get("Referer")
		gotPath = req.URL.Path
		_, _ = fmt.Fprint(w, manifestWithLayers())
	}))
	defer srv.Close()
	f := newTestFetcher(srv.Client().Transport)
	body, err := f.Get(context.Background(), srv.URL+"/v2/repo/manifests/sha256:"+fixtureDigestA, ManifestAccept, "Bearer t")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !strings.Contains(string(body), "schemaVersion") {
		t.Fatalf("the body did not come back whole: %q", body)
	}
	if gotAccept != ManifestAccept {
		t.Errorf("Accept = %q", gotAccept)
	}
	if gotAuth != "Bearer t" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if gotReferer != "" {
		t.Errorf("a Referer was sent: %q", gotReferer)
	}
	if gotPath != "/v2/repo/manifests/sha256:"+fixtureDigestA {
		t.Errorf("path = %q", gotPath)
	}
}

// A non-200 answer is a *StatusError carrying the status, so Resolve
// can classify a deterministic 404 or 401 by identity — and every
// status is final on the first response: the preflight holds no
// retry machinery to defer the verdict with. A response's rate-limit
// signal (a 429, or a 403 carrying one) survives into the error's
// Throttled identity, while a plain denial carries none.
func TestFetcherReturnsStatusErrors(t *testing.T) {
	cases := []struct {
		status    int
		setHeader func(w http.ResponseWriter)
		throttled bool
	}{
		{status: 404},
		{status: 401},
		{status: 429, throttled: true},
		{status: 500},
		{status: 403},
		{status: 403, setHeader: func(w http.ResponseWriter) { w.Header().Set("Retry-After", "30") }, throttled: true},
		{status: 403, setHeader: func(w http.ResponseWriter) { w.Header().Set("X-RateLimit-Remaining", "0") }, throttled: true},
	}
	for _, tc := range cases {
		name := fmt.Sprintf("status %d", tc.status)
		if tc.setHeader != nil {
			name += " with a rate-limit signal"
		}
		t.Run(name, func(t *testing.T) {
			var calls int32
			var mu sync.Mutex
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				mu.Lock()
				calls++
				mu.Unlock()
				if tc.setHeader != nil {
					tc.setHeader(w)
				}
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			f := newTestFetcher(srv.Client().Transport)
			_, err := f.Get(context.Background(), srv.URL+"/v2/repo/manifests/sha256:"+fixtureDigestA, "", "")
			var statusErr *StatusError
			if !errors.As(err, &statusErr) {
				t.Fatalf("err = %v, want a *StatusError", err)
			}
			if statusErr.Status != tc.status {
				t.Errorf("status = %d, want %d", statusErr.Status, tc.status)
			}
			if statusErr.Throttled() != tc.throttled {
				t.Errorf("Throttled = %v, want %v", statusErr.Throttled(), tc.throttled)
			}
			mu.Lock()
			defer mu.Unlock()
			if calls != 1 {
				t.Errorf("the fetcher made %d attempts, want 1", calls)
			}
		})
	}
}

// A redirect is refused outright: the hop never goes out, the failure
// is a fixed reason naming no target, and the read classifies
// unknown — never resolvable on a redirecting endpoint's say-so.
func TestFetcherRefusesRedirects(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/v2/repo/manifests/sha256:"+fixtureDigestA {
			http.Redirect(w, req, srvURL(req, "/elsewhere"), http.StatusFound)
			return
		}
		_, _ = fmt.Fprint(w, manifestWithLayers())
	}))
	defer srv.Close()
	f := newTestFetcher(srv.Client().Transport)
	_, err := f.Get(context.Background(), srv.URL+"/v2/repo/manifests/sha256:"+fixtureDigestA, "", "")
	if err == nil {
		t.Fatal("the redirecting read resolved")
	}
	if !strings.Contains(err.Error(), errRedirectRefused.Error()) {
		t.Errorf("err = %v, want the fixed redirect refusal", err)
	}
}

// srvURL renders an absolute URL against the serving TLS server.
func srvURL(req *http.Request, path string) string {
	return "https://" + req.Host + path
}

// The destination rule: a non-https URL, an empty host, and userinfo
// are refused before any transport is consulted.
func TestFetcherRefusesBadDestinations(t *testing.T) {
	f := newTestFetcher(nil)
	for _, url := range []string{
		"http://quay.io/v2/repo/manifests/sha256:" + fixtureDigestA,
		"https:///v2/repo/manifests/sha256:" + fixtureDigestA,
		"https://user:pass@quay.io/v2/repo/manifests/sha256:" + fixtureDigestA,
	} {
		_, err := f.Get(context.Background(), url, "", "")
		if err == nil {
			t.Errorf("the destination %q was not refused", url)
			continue
		}
		if !strings.Contains(err.Error(), "not an absolute https URL without userinfo") {
			t.Errorf("err = %v, want the fixed destination refusal", err)
		}
	}
}

// A body past the cap is deterministic: refused whole, one attempt.
func TestFetcherCapsBodies(t *testing.T) {
	var calls int32
	var mu sync.Mutex
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		_, _ = w.Write(make([]byte, fetchMaxBody+1))
	}))
	defer srv.Close()
	f := newTestFetcher(srv.Client().Transport)
	_, err := f.Get(context.Background(), srv.URL+"/v2/repo/manifests/sha256:"+fixtureDigestA, "", "")
	if err == nil || !strings.Contains(err.Error(), "past the size cap") {
		t.Fatalf("err = %v, want the size cap refusal", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Errorf("the fetcher made %d attempts, want 1", calls)
	}
}

// A transport failure fails once with a fixed reason that quotes no
// upstream text; a cancelled context fails immediately with the
// caller's own error.
func TestFetcherFailsATransportFailureOnce(t *testing.T) {
	calls := 0
	tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		return nil, errors.New("connection refused by the fake")
	})
	f := newTestFetcher(tr)
	_, err := f.Get(context.Background(), "https://quay.io/v2/repo/manifests/sha256:"+fixtureDigestA, "", "")
	if err == nil {
		t.Fatal("the failing read resolved")
	}
	if calls != 1 {
		t.Errorf("the fetcher made %d attempts, want 1", calls)
	}
	if strings.Contains(err.Error(), "connection refused by the fake") {
		t.Errorf("the failure quotes upstream text: %v", err)
	}
	if !strings.Contains(err.Error(), "the request failed") {
		t.Errorf("err = %v, want the fixed failure reason", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls = 0
	tr2 := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		return nil, errors.New("unreachable")
	})
	f2 := newTestFetcher(tr2)
	_, err = f2.Get(ctx, "https://quay.io/v2/repo/manifests/sha256:"+fixtureDigestA, "", "")
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the caller's cancellation", err)
	}
	if calls > 1 {
		t.Errorf("a cancelled fetch issued %d requests", calls)
	}
}

// roundTripFunc adapts a function to http.RoundTripper.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
