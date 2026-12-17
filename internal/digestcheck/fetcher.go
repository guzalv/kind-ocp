package digestcheck

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// The bounded HTTP fetcher create's preflight reads registries
// through. check-pins carries its own, richer client for a 15-minute
// advisory job; the preflight runs inside every create, so its bounds
// are the create's: fast failures, nothing a registry serves can park
// the create, no credential, no upstream text in diagnostics. The
// discipline mirrors the staleness client: every destination is
// absolute https without userinfo (a mirror override names its own
// host; the probe adds nothing the create's own image pulls do not
// already reach), redirects are refused outright — manifest reads
// never redirect, so a redirecting answer reads unknown, never
// existence — the Referer net/http derives is deleted, bodies are
// size-capped, and a failure is retried a bounded number of times
// when it may clear on its own (transport errors, 429, 5xx; a 401 or
// 404 is deterministic and never retried).

const (
	// fetchTimeout bounds one attempt, body read included.
	fetchTimeout = 15 * time.Second

	// fetchRetries bounds the retry count per request: a transient
	// outage may clear, but the preflight must not stretch a create.
	fetchRetries = 2

	// fetchBackoff is the fixed wait between retries. Registry
	// rate-limits and blips clear in seconds; honoring per-response
	// headers is the staleness client's job, not a create's.
	fetchBackoff = 1 * time.Second

	// fetchMaxBody caps one response body. Manifests are a few KiB;
	// 4 MiB is headroom while staying far from anything a confused
	// endpoint could stream.
	fetchMaxBody = 4 << 20
)

// NewFetcher returns the production Fetcher over transport (nil means
// http.DefaultTransport): the bounds a create's preflight runs under.
func NewFetcher(transport http.RoundTripper) Fetcher {
	return &preflightFetcher{transport: transport, sleep: sleepContext}
}

// preflightFetcher is the bounded fetcher; the zero value is not
// usable — build one with NewFetcher, or a struct literal in tests
// (sleep and transport are the injection points).
type preflightFetcher struct {
	transport http.RoundTripper
	// sleep waits between retries; production sleeps for real, tests
	// return immediately.
	sleep func(context.Context, time.Duration) error
}

// StatusError is one request's final non-200 status after its
// retries. It is a type — not just text — so Resolve can tell a
// deterministic answer from the registry (a 404: the thing is not
// there) from an outage, which the resolution classifies differently.
// The body is deliberately absent: an error page can echo the request
// URI it was served.
type StatusError struct {
	URL    string
	Status int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("fetching %s: unexpected status %d", e.URL, e.Status)
}

// StatusCode implements StatusCoder.
func (e *StatusError) StatusCode() int { return e.Status }

// errRedirectRefused is the redirect policy: manifest reads never
// redirect, so every hop is refused and the read classifies unknown.
// A fixed sentinel, not the refused target's bytes.
var errRedirectRefused = errors.New("the registry redirected the read; the probe follows no redirects")

// Get fetches url with the bounds above. A non-200 final answer is
// returned as *StatusError; a failure that may clear on its own is
// retried fetchRetries times with fetchBackoff between attempts.
func (f *preflightFetcher) Get(ctx context.Context, rawURL, accept, authorization string) ([]byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("fetching %s: the URL does not parse", rawURL)
	}
	if u.Scheme != "https" || u.Host == "" || u.User != nil {
		return nil, fmt.Errorf("fetching %s: the destination is not an absolute https URL without userinfo", rawURL)
	}
	client := &http.Client{
		Transport: f.transport,
		Timeout:   fetchTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			// net/http copies the original request's headers onto the
			// hop and derives a Referer before this runs; the hop never
			// goes out, so only the refusal matters.
			return errRedirectRefused
		},
	}
	if f.transport == nil {
		client.Transport = http.DefaultTransport
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			// The URL was parsed and validated above; deterministic,
			// never retried.
			return nil, fmt.Errorf("fetching %s: building the request: %w", rawURL, err)
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		resp, err := client.Do(req)
		if err != nil {
			// A cancelled or expired context is the caller giving up:
			// every retry would fail the same way.
			if ctx.Err() != nil {
				return nil, fmt.Errorf("fetching %s: %w", rawURL, ctx.Err())
			}
			if attempt >= fetchRetries {
				return nil, fmt.Errorf("fetching %s: %s", rawURL, requestFailureReason(err))
			}
			if werr := f.wait(ctx); werr != nil {
				return nil, werr
			}
			continue
		}
		if resp.StatusCode == http.StatusOK {
			body, rerr := readCapped(resp.Body, fetchMaxBody)
			_ = resp.Body.Close()
			if rerr != nil {
				if errors.Is(rerr, errBodyTooLarge) || ctx.Err() != nil || attempt >= fetchRetries {
					return nil, fmt.Errorf("fetching %s: %s", rawURL, readFailureReason(rerr))
				}
				if werr := f.wait(ctx); werr != nil {
					return nil, werr
				}
				continue
			}
			return body, nil
		}
		// A non-200 answer from the registry: the body is discarded
		// unread (an error page can echo the request URI it was
		// served) and the failure names the URL and the status alone.
		_ = resp.Body.Close()
		if !retriableStatus(resp.StatusCode) || attempt >= fetchRetries {
			return nil, &StatusError{URL: rawURL, Status: resp.StatusCode}
		}
		if werr := f.wait(ctx); werr != nil {
			return nil, werr
		}
	}
}

// wait sleeps one retry's backoff; a cancelled context ends the retry
// loop with the caller's own error, not the last fetch's.
func (f *preflightFetcher) wait(ctx context.Context) error {
	if f.sleep == nil {
		return nil
	}
	if err := f.sleep(ctx, fetchBackoff); err != nil {
		return fmt.Errorf("fetching: abandoned during retry backoff: %w", err)
	}
	return nil
}

// retriableStatus reports whether one failed status deserves another
// attempt: rate limiting and server-side failures may clear. Every
// other 4xx will not, and retrying it only burns the create's time.
func retriableStatus(status int) bool {
	return status == http.StatusTooManyRequests || status >= 500
}

// requestFailureReason renders one failed request as a fixed safe
// reason; the raw error is never quoted. net/http wraps every Do
// failure in a *url.Error whose URL is the last request's — for a
// refused redirect, the raw Location whole — and the wrapped cause
// can itself carry upstream text, so this boundary classifies instead
// of quoting.
func requestFailureReason(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "the request timed out"
	case errors.Is(err, context.Canceled):
		return "the request was cancelled"
	case errors.Is(err, errRedirectRefused):
		return errRedirectRefused.Error()
	}
	var ue *url.Error
	if errors.As(err, &ue) && ue.Timeout() {
		return "the request timed out"
	}
	return "the request failed"
}

// readFailureReason renders one failed body read as a fixed safe
// reason.
func readFailureReason(err error) string {
	if errors.Is(err, errBodyTooLarge) {
		return err.Error()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "the attempt timed out while reading the body"
	}
	if errors.Is(err, context.Canceled) {
		return "the request was cancelled"
	}
	return "reading the response body failed"
}

// errBodyTooLarge marks a body past the size cap: deterministic, so
// the retry loop never retries it.
var errBodyTooLarge = errors.New("body past the size cap")

// readCapped reads r whole, but never more than max bytes: the read
// stops one byte past the bound instead of allocating for whatever
// the server claims.
func readCapped(r io.Reader, max int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	// The bound is checked before the read error: a valid io.Reader
	// may return bytes and a non-EOF error in the same Read, so a
	// body past the bound is deterministic whatever the read error
	// says, while a read failure below the bound stays retriable.
	if int64(len(b)) > max {
		return nil, fmt.Errorf("body exceeds %d bytes: %w", max, errBodyTooLarge)
	}
	if err != nil {
		return nil, fmt.Errorf("reading body: %w", err)
	}
	return b, nil
}

// sleepContext sleeps for d, aborting on context cancellation.
func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
