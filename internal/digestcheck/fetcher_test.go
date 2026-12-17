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
	"time"
)

// The bounded fetcher's own discipline: what it sends, what it
// refuses, and how it fails — asserted against the requests it
// actually made.

// noSleep returns immediately, recording nothing: the retry tests
// below count waits through a recording sleeper instead.
func noSleep(context.Context, time.Duration) error { return nil }

// recordingSleeper records every wait and returns immediately.
type recordingSleeper struct {
	mu    sync.Mutex
	wait  []time.Duration
	sleep func(context.Context, time.Duration) error
}

func (r *recordingSleeper) do(ctx context.Context, d time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.wait = append(r.wait, d)
	if r.sleep != nil {
		return r.sleep(ctx, d)
	}
	return nil
}

func (r *recordingSleeper) waits() []time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]time.Duration(nil), r.wait...)
}

// newTestFetcher builds a fetcher over tr whose sleeps are recorded
// and skipped.
func newTestFetcher(tr http.RoundTripper) (*preflightFetcher, *recordingSleeper) {
	sleeper := &recordingSleeper{}
	return &preflightFetcher{transport: tr, sleep: sleeper.do}, sleeper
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
	f, _ := newTestFetcher(srv.Client().Transport)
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

// A non-200 final answer is a *StatusError carrying the status, so
// Resolve can classify a deterministic 404 or 401 by identity; a 404
// and a 401 are never retried, while a 5xx gets the bounded retries
// and then fails with the status intact.
func TestFetcherReturnsStatusErrors(t *testing.T) {
	cases := []struct {
		name     string
		statuses []int
		want     int
		wantWait int
	}{
		{"a 404 is final", []int{404}, 404, 0},
		{"a 401 is final", []int{401}, 401, 0},
		{"a 5xx is retried then final", []int{500, 500, 500}, 500, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			served := 0
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if served < len(tc.statuses) {
					w.WriteHeader(tc.statuses[served])
					served++
					return
				}
				w.WriteHeader(tc.statuses[len(tc.statuses)-1])
			}))
			defer srv.Close()
			f, sleeper := newTestFetcher(srv.Client().Transport)
			_, err := f.Get(context.Background(), srv.URL+"/v2/repo/manifests/sha256:"+fixtureDigestA, "", "")
			var status *StatusError
			if !errors.As(err, &status) {
				t.Fatalf("err = %v, want a *StatusError", err)
			}
			if status.Status != tc.want {
				t.Errorf("status = %d, want %d", status.Status, tc.want)
			}
			if waits := sleeper.waits(); len(waits) != tc.wantWait {
				t.Errorf("the fetcher waited %d times, want %d", len(waits), tc.wantWait)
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
	f, _ := newTestFetcher(srv.Client().Transport)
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
	f, _ := newTestFetcher(nil)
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

// A body past the cap is deterministic and never retried.
func TestFetcherCapsBodies(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = w.Write(make([]byte, fetchMaxBody+1))
	}))
	defer srv.Close()
	f, sleeper := newTestFetcher(srv.Client().Transport)
	_, err := f.Get(context.Background(), srv.URL+"/v2/repo/manifests/sha256:"+fixtureDigestA, "", "")
	if err == nil || !strings.Contains(err.Error(), "past the size cap") {
		t.Fatalf("err = %v, want the size cap refusal", err)
	}
	if waits := sleeper.waits(); len(waits) != 0 {
		t.Errorf("the oversized body was retried %d times; it is deterministic", len(waits))
	}
}

// A transport failure is retried the bounded number of times and then
// fails with a fixed reason that quotes no upstream text; a cancelled
// context fails immediately with the caller's error.
func TestFetcherRetriesTransportFailures(t *testing.T) {
	calls := 0
	tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		return nil, errors.New("connection refused by the fake")
	})
	f, sleeper := newTestFetcher(tr)
	_, err := f.Get(context.Background(), "https://quay.io/v2/repo/manifests/sha256:"+fixtureDigestA, "", "")
	if err == nil {
		t.Fatal("the failing read resolved")
	}
	if calls != fetchRetries+1 {
		t.Errorf("the fetcher made %d attempts, want %d", calls, fetchRetries+1)
	}
	if len(sleeper.waits()) != fetchRetries {
		t.Errorf("the fetcher waited %d times, want %d", len(sleeper.waits()), fetchRetries)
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
	f2, sleeper2 := newTestFetcher(tr2)
	_, err = f2.Get(ctx, "https://quay.io/v2/repo/manifests/sha256:"+fixtureDigestA, "", "")
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the caller's cancellation", err)
	}
	if calls > 1 {
		t.Errorf("a cancelled fetch issued %d requests", calls)
	}
	if len(sleeper2.waits()) != 0 {
		t.Errorf("a cancelled fetch waited %d times", len(sleeper2.waits()))
	}
}

// roundTripFunc adapts a function to http.RoundTripper.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
