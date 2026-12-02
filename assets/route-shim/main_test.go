package main

// The fetch mode's tests: it exists as the probe's client, so its
// contract is the probe's — the served body on stdout and exit 0 on a
// 2xx answer, tolerance for a connection the cluster has not finished
// programming (a fresh NodePort refuses the first connections for
// seconds), and no tolerance for anything else: an HTTP answer is a
// verdict, and the retry is bounded.

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// captureStdout runs fn with os.Stdout replaced by a pipe and returns
// what fn printed.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = old }()
	fn()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// refusedPort reserves one loopback port and closes it, so dials to it
// are refused the way an unprogrammed NodePort refuses.
func refusedPort(t *testing.T) string {
	t.Helper()
	reserved, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := reserved.Addr().String()
	if err := reserved.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

// The regression the acceptance round pinned: the first connections
// through a fresh NodePort are refused while the cluster programs it,
// and the fetch retries through that window instead of failing the
// probe — then delivers the served body.
func TestFetchModeRetriesThroughARefusedConnection(t *testing.T) {
	addr := refusedPort(t)

	// The programming window: the port serves only after the fetch's
	// first attempts have been refused.
	servingErr := make(chan error, 1)
	go func() {
		time.Sleep(500 * time.Millisecond)
		l, err := net.Listen("tcp", addr)
		if err != nil {
			servingErr <- err
			return
		}
		servingErr <- nil
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(probeBody))
		})}
		_ = srv.Serve(l)
	}()

	var fetchErr error
	body := captureStdout(t, func() { fetchErr = runFetchMode("http://" + addr + "/") })
	if fetchErr != nil {
		select {
		case err := <-servingErr:
			if err != nil {
				t.Fatalf("starting the delayed server: %v (the fetch error was %v)", err, fetchErr)
			}
		default:
		}
		t.Fatalf("fetching through a connection that starts refused: %v", fetchErr)
	}
	if body != probeBody {
		t.Errorf("the fetched body was %q, want the served %q", body, probeBody)
	}
}

// An HTTP answer is a verdict, not a programming window: a non-2xx
// status fails the fetch exactly once, without a retry.
func TestFetchModeFailsAnHTTPAnswerWithoutRetrying(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	var fetchErr error
	captureStdout(t, func() { fetchErr = runFetchMode(srv.URL + "/") })
	if fetchErr == nil || !strings.Contains(fetchErr.Error(), "503") {
		t.Fatalf("err = %v, want the HTTP status named", fetchErr)
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("the fetch issued %d requests, want exactly one: an HTTP answer is never retried", n)
	}
}

// A connection that never establishes fails at the bounded window,
// naming the fetch — the retry cannot outlive its budget.
func TestFetchModeGivesUpAtItsBoundedWindow(t *testing.T) {
	addr := refusedPort(t)

	oldWindow := fetchRetryWindow
	fetchRetryWindow = 300 * time.Millisecond
	t.Cleanup(func() { fetchRetryWindow = oldWindow })

	started := timeNow()
	var fetchErr error
	captureStdout(t, func() { fetchErr = runFetchMode("http://" + addr + "/") })
	if fetchErr == nil || !strings.Contains(fetchErr.Error(), "fetching") {
		t.Fatalf("err = %v, want the refused fetch named", fetchErr)
	}
	if elapsed := timeNow().Sub(started); elapsed > 10*time.Second {
		t.Errorf("the fetch gave up after %s, want the bounded window", elapsed)
	}
}

// The window bounds every attempt, not just the retries: a final
// attempt whose dial succeeds just before the deadline — a port that
// starts accepting but never answers — is cut at the deadline instead
// of spending a whole request timeout beyond it.
func TestFetchModeDoesNotOutliveItsWindow(t *testing.T) {
	addr := refusedPort(t)

	oldWindow := fetchRetryWindow
	fetchRetryWindow = 300 * time.Millisecond
	t.Cleanup(func() { fetchRetryWindow = oldWindow })

	// At 100ms the port starts accepting connections and never
	// answers them: the dials before that are refused (retried), the
	// one after it connects and hangs.
	go func() {
		time.Sleep(100 * time.Millisecond)
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return
		}
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			_ = c // held open, never answered
		}
	}()

	started := timeNow()
	var fetchErr error
	captureStdout(t, func() { fetchErr = runFetchMode("http://" + addr + "/") })
	if fetchErr == nil {
		t.Fatal("the fetch through a port that never answers reported success")
	}
	if elapsed := timeNow().Sub(started); elapsed > 2*time.Second {
		t.Errorf("the fetch spent %s, want the bounded window: a hanging final answer must not outlive it", elapsed)
	}
}
