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
// advisory job, with its own retry policy; the preflight runs inside
// every create, so its bounds are the create's: fast failures,
// nothing a registry serves can park the create, no credential, no
// upstream text in diagnostics. The discipline mirrors the staleness
// client: every destination is absolute https without userinfo (the
// destinations are the reviewed registries' fixed endpoints; the
// probe adds nothing the create's own image pulls do not already
// reach), redirects are
// refused outright — manifest reads never redirect, so a redirecting
// answer reads unknown, never existence — the Referer net/http derives
// is deleted, and bodies are size-capped. One bounded attempt per
// request, no retries: a transient failure classifies Unknown, which
// never refuses a create, so waiting behind a retry only defers the
// verdict — each probe's own request bounds are the ceiling a
// stalled registry can hold it for, and kindocp runs the probes
// concurrently so no shared budget exists for one registry to exhaust.
//
// shortcut: a transient registry blip reads Unknown and the create
// proceeds; when the failure tax of a rollout-time pull failure must
// be avoided even for blips, add a bounded retry — not before.

const (
	// fetchTimeout bounds one request, body read included.
	fetchTimeout = 15 * time.Second

	// fetchMaxBody caps one response body. Manifests are a few KiB;
	// 4 MiB is headroom while staying far from anything a confused
	// endpoint could stream.
	fetchMaxBody = 4 << 20
)

// NewFetcher returns the production Fetcher over transport (nil means
// http.DefaultTransport): the bounds a create's preflight runs under.
func NewFetcher(transport http.RoundTripper) Fetcher {
	return &preflightFetcher{transport: transport}
}

// preflightFetcher is the bounded fetcher; the zero value is not
// usable — build one with NewFetcher, or a struct literal in tests
// (transport is the injection point).
type preflightFetcher struct {
	transport http.RoundTripper
}

// StatusError is one request's final non-200 status after its
// retries. It is a type — not just text — so Resolve can tell a
// deterministic answer from the registry (a 404: the thing is not
// there) from an outage, which the resolution classifies differently.
// Throttled marks a response that carried a rate-limit signal
// (ThrottleSignal): a throttled refusal classifies Unknown, never
// Unpullable, so a rate-limited registry cannot refuse a healthy
// create. The body is deliberately absent: an error page can echo the
// request URI it was served.
type StatusError struct {
	URL    string
	Status int
	// throttled marks a response that carried a rate-limit signal
	// (ThrottleSignal); Throttled() is how Resolve reads it.
	throttled bool
}

// Throttled reports whether the refusing response carried a
// rate-limit signal — the optional seam Resolve reads, so a fetcher's
// throttle distinction survives into the classification.
func (e *StatusError) Throttled() bool { return e.throttled }

func (e *StatusError) Error() string {
	return fmt.Sprintf("fetching %s: unexpected status %d", e.URL, e.Status)
}

// StatusCode implements StatusCoder.
func (e *StatusError) StatusCode() int { return e.Status }

// NewStatusError builds the status failure both fetchers return —
// this package's own fetcher below and check-pins' bounded client —
// so the shared resolution reads one error shape whatever the
// caller's retry policy is. throttled is the response's rate-limit
// signal (ThrottleSignal), read once before the body is discarded.
func NewStatusError(rawURL string, status int, throttled bool) *StatusError {
	return &StatusError{URL: rawURL, Status: status, throttled: throttled}
}

// errRedirectRefused is the redirect policy: manifest reads never
// redirect, so every hop is refused and the read classifies unknown.
// A fixed sentinel, not the refused target's bytes.
var errRedirectRefused = errors.New("the registry redirected the read; the probe follows no redirects")

// Get fetches url with the bounds above: one bounded attempt. A
// non-200 answer is returned as *StatusError; every other failure is
// returned as a fixed safe reason, the caller's context error excepted.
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
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		// The URL was parsed and validated above; deterministic.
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
		// A cancelled or expired context is the caller giving up.
		if ctx.Err() != nil {
			return nil, fmt.Errorf("fetching %s: %w", rawURL, ctx.Err())
		}
		return nil, fmt.Errorf("fetching %s: %s", rawURL, requestFailureReason(err))
	}
	if resp.StatusCode == http.StatusOK {
		body, rerr := readCapped(resp.Body, fetchMaxBody)
		_ = resp.Body.Close()
		if rerr != nil {
			return nil, fmt.Errorf("fetching %s: %s", rawURL, readFailureReason(rerr))
		}
		return body, nil
	}
	// A non-200 answer from the registry: the body is discarded
	// unread (an error page can echo the request URI it was
	// served), the failure names the URL and the status alone, and
	// a rate-limit signal survives with the status — a throttle
	// must not read as a denial at classification time.
	throttled := ThrottleSignal(resp.StatusCode, resp.Header, time.Now())
	_ = resp.Body.Close()
	return nil, NewStatusError(rawURL, resp.StatusCode, throttled)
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

// errBodyTooLarge marks a body past the size cap: deterministic.
var errBodyTooLarge = errors.New("body past the size cap")

// readCapped reads r whole, but never more than max bytes: the read
// stops one byte past the bound instead of allocating for whatever
// the server claims.
func readCapped(r io.Reader, max int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	// The bound is checked before the read error: a valid io.Reader
	// may return bytes and a non-EOF error in the same Read, so a
	// body past the bound is deterministic whatever the read error
	// says, while a read failure below the bound stays one failure.
	if int64(len(b)) > max {
		return nil, fmt.Errorf("body exceeds %d bytes: %w", max, errBodyTooLarge)
	}
	if err != nil {
		return nil, fmt.Errorf("reading body: %w", err)
	}
	return b, nil
}
