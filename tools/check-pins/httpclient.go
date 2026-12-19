package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/stackrox/kind-ocp/internal/digestcheck"
)

// The bounded HTTP client every upstream source check speaks through —
// the only network code in this tool, so every bound lives here once:
//
//   - every request URL and every redirect hop must be absolute https,
//     carry no userinfo, and sit on a caller-reviewed host; no redirect
//     can downgrade the transport.
//   - one per-request timeout covering the whole attempt (http.Client
//     Timeout semantics).
//   - bounded retries honoring Retry-After and the GitHub-style
//     X-RateLimit pair, clamped so a hostile header cannot park the
//     job; only failures that may clear on their own retry (transport
//     errors, 429/5xx, a 403 rate-limit signal, transient body-read
//     failures). A throttle that outlasts the retries keeps its
//     identity in the returned status error, so the read classifies
//     unknown, never a denial.
//   - size-capped bodies.
//   - no Referer: net/http derives one from the previous hop once a
//     redirect is followed, so checkRedirect deletes it.
//   - diagnostics carry fixed reasons, never upstream response text:
//     non-200 bodies are discarded unread and every failure is
//     classified at this boundary.
//
// Outages surface as errors naming the reviewed URL and the reason;
// checkers turn them into unknown results, never drift and never a
// failed run.
const (
	requestTimeout = 30 * time.Second

	// A weekly advisory report gains nothing from hammering a down source.
	maxRetries = 3

	backoffBase  = 2 * time.Second
	maxRetryWait = 60 * time.Second

	// The largest consulted payload today is ~2 MB; 16 MiB is headroom
	// while staying far from anything a confused endpoint could stream.
	maxBodyBytes = 16 << 20
	maxRedirects = 10
)

// The zero value is not usable; build one with newBoundedClient or a
// struct literal with test values (transport, clock, and sleeper are the
// injection points the tests use).
type boundedClient struct {
	// nil means http.DefaultTransport; tests replay canned responses.
	transport http.RoundTripper
	// Exact matches, or "*.example.com" entries matching any subdomain.
	allowedHosts []string
	timeout      time.Duration
	retries      int
	maxBody      int64
	// Production sleeps for real; tests record the waits and return
	// immediately.
	sleep func(ctx context.Context, d time.Duration) error
	now   func() time.Time
}

// Each checker passes exactly the hosts its sources need, so one
// checker's allowlist never widens another's.
func newBoundedClient(transport http.RoundTripper, allowedHosts ...string) *boundedClient {
	return &boundedClient{
		transport:    transport,
		allowedHosts: allowedHosts,
		timeout:      requestTimeout,
		retries:      maxRetries,
		maxBody:      maxBodyBytes,
		sleep:        sleepContext,
		now:          time.Now,
	}
}

func (c *boundedClient) get(ctx context.Context, rawURL string) ([]byte, error) {
	return c.getWith(ctx, rawURL, "")
}

// Satisfies internal/digestcheck's Fetcher with the same bounded read.
func (c *boundedClient) Get(ctx context.Context, rawURL, accept, authorization string) ([]byte, error) {
	return c.getAuthorized(ctx, rawURL, accept, authorization)
}

// get with an optional Accept header, so the registry cannot pick a
// schema the caller does not parse.
func (c *boundedClient) getWith(ctx context.Context, rawURL, accept string) ([]byte, error) {
	return c.getAuthorized(ctx, rawURL, accept, "")
}

// getWith plus the registry token handshake's second half: the one
// consulted source that needs it serves manifests only against an
// anonymous, scope-limited bearer token. No consulted source is ever
// sent a credential — the tool holds none. The header value is never
// quoted in a diagnostic, and every hop stays on the same allowlist
// the token's own request ran under.
func (c *boundedClient) getAuthorized(ctx context.Context, rawURL, accept, authorization string) ([]byte, error) {
	u, err := parseAllowedURL(rawURL, c.allowedHosts)
	if err != nil {
		return nil, fmt.Errorf("fetching %s: %w", rawURL, err)
	}
	// The standard client follows redirects itself; checkRedirect is
	// consulted after the original headers are copied onto each hop
	// request and before the hop is sent. Client.Timeout spans the
	// whole attempt.
	client := &http.Client{
		Transport:     c.transport,
		Timeout:       c.timeout,
		CheckRedirect: c.checkRedirect,
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		// Cannot happen: parseAllowedURL already validated this URL;
		// deterministic, never retried.
		if err != nil {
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
			// The caller giving up: every retry would fail the same way.
			if ctx.Err() != nil {
				return nil, fmt.Errorf("fetching %s: %w", rawURL, ctx.Err())
			}
			if attempt >= c.retries {
				return nil, fmt.Errorf("fetching %s: %s", rawURL, requestFailureReason(err))
			}
			if werr := c.wait(ctx, rawURL, resp, attempt); werr != nil {
				return nil, werr
			}
			continue
		}
		if resp.StatusCode == http.StatusOK {
			body, rerr := readCapped(resp.Body, c.maxBody)
			_ = resp.Body.Close()
			if rerr != nil {
				// A body past the cap is deterministic; a cancelled
				// context is the caller giving up. Anything else is
				// transient and gets the same bounded retry budget.
				if errors.Is(rerr, errBodyTooLarge) || ctx.Err() != nil || attempt >= c.retries {
					return nil, fmt.Errorf("fetching %s: %s", rawURL, readFailureReason(rerr))
				}
				if werr := c.wait(ctx, rawURL, resp, attempt); werr != nil {
					return nil, werr
				}
				continue
			}
			return body, nil
		}
		// A non-200 answer from the reviewed source: the body is
		// discarded unread (an error page can echo the request URI it
		// was served, signed query values included), and the failure
		// names the reviewed URL and the status alone. The rate-limit
		// signal is read once per response — the same read decides the
		// retry and rides the error's throttle identity, so the
		// shared resolution classifies the read unknown, never a
		// denial.
		_ = resp.Body.Close()
		throttled := digestcheck.ThrottleSignal(resp.StatusCode, resp.Header, c.now())
		if !retriableResponse(resp.StatusCode, throttled) || attempt >= c.retries {
			return nil, digestcheck.NewStatusError(rawURL, resp.StatusCode, throttled)
		}
		if werr := c.wait(ctx, rawURL, resp, attempt); werr != nil {
			return nil, werr
		}
	}
}

// errRedirectsExhausted mirrors the fixed text of net/http's own default
// redirect policy.
var errRedirectsExhausted = fmt.Errorf("stopped after %d redirects", maxRedirects)

// One fixed sentinel per broken destination rule. A refusal can be
// raised on a redirect's Location — upstream-provided bytes — so none
// of them formats any part of the refused URL into its message; the
// sentinels pass through net/http's *url.Error wrapper so refusals are
// classified by identity.
var (
	errNotHTTPS       = errors.New("the destination is not an absolute https URL")
	errUserinfo       = errors.New("the destination carries userinfo")
	errUnreviewedHost = errors.New("the destination host is not one of the reviewed sources")
)

// Consulted for every hop, after the original headers (and a derived
// Referer) are copied onto the hop request and before it is sent: the
// derived Referer is upstream-controlled text once a redirect has been
// followed, so it is deleted, and the hop must pass the same
// destination rule as the original URL.
func (c *boundedClient) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return errRedirectsExhausted
	}
	req.Header.Del("Referer")
	return allowedDestination(req.URL, c.allowedHosts)
}

// Renders a failed request as a fixed safe reason; the raw error is
// never quoted — net/http's *url.Error carries the last request's URL
// (for a refused redirect, the raw Location) and the wrapped cause can
// itself carry upstream text, so a misclassification can only select
// another fixed reason, never leak bytes.
func requestFailureReason(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "the request timed out"
	case errors.Is(err, context.Canceled):
		return "the request was cancelled"
	case errors.Is(err, errRedirectsExhausted):
		return errRedirectsExhausted.Error()
	case errors.Is(err, errNotHTTPS):
		return "the redirect's destination is not an absolute https URL"
	case errors.Is(err, errUserinfo):
		return "the redirect's destination carries userinfo"
	case errors.Is(err, errUnreviewedHost):
		return "the redirect's destination host is not one of the reviewed sources"
	}
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		// net/http sets Timeout() on every timeout shape it wraps,
		// including TLS handshake timeouts that are not
		// context.DeadlineExceeded.
		if ue.Timeout() {
			return "the request timed out"
		}
		// The stdlib's Location-parse failure embeds the raw header in
		// its message; recognize the class by the fixed prefix, never
		// the bytes.
		if strings.HasPrefix(ue.Err.Error(), "failed to parse Location header") {
			return "the redirect's Location does not name a parseable URL"
		}
	}
	return "the request failed"
}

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

// A cancelled context ends the retry loop with the caller's own error,
// not the last fetch's.
func (c *boundedClient) wait(ctx context.Context, rawURL string, resp *http.Response, attempt int) error {
	d := retryWait(resp, attempt, c.now)
	if err := c.sleep(ctx, d); err != nil {
		return fmt.Errorf("fetching %s: abandoned during retry backoff: %w", rawURL, err)
	}
	return nil
}

// Parses one URL and enforces the destination rule on it. Only
// reviewed URLs may reach this parse: the refusal paths log the
// URL verbatim, so an upstream-derived URL would leak there even
// when the destination rule rejects it. Redirect targets pass the
// same rule inside checkRedirect instead.
func parseAllowedURL(rawURL string, allowedHosts []string) (*url.URL, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("the URL does not parse: %w", err)
	}
	if err := allowedDestination(u, allowedHosts); err != nil {
		return nil, err
	}
	return u, nil
}

// Absolute https, no userinfo, host on the allowlist. Every refusal is
// a fixed sentinel that names the rule, never the refused URL — a
// redirect's Location is upstream-provided bytes. Refusing userinfo
// keeps a redirect from smuggling Basic credentials to a reviewed host.
func allowedDestination(u *url.URL, allowedHosts []string) error {
	if u.Scheme != "https" || u.Host == "" {
		return errNotHTTPS
	}
	if u.User != nil {
		return errUserinfo
	}
	if !hostAllowed(u.Host, allowedHosts) {
		return errUnreviewedHost
	}
	return nil
}

// Exact matches, or "*.example.com" entries matching any subdomain
// (the bare domain needs its own exact entry).
func hostAllowed(host string, allowedHosts []string) bool {
	for _, allowed := range allowedHosts {
		if host == allowed {
			return true
		}
		if strings.HasPrefix(allowed, "*.") && strings.HasSuffix(host, allowed[1:]) && len(host) > len(allowed) {
			return true
		}
	}
	return false
}

// Rate limiting and server-side failures may clear, and a 403 carrying
// a rate-limit signal is a rate limit too — GitHub serves rate limits
// as 403 as well as 429. throttled is the same signal the
// classification reads, so the retry rule and the verdict cannot
// disagree on what a throttle is. Every other 4xx will not clear.
func retriableResponse(status int, throttled bool) bool {
	return status >= 500 || throttled
}

// Retry-After (delay-seconds or HTTP-date), else the GitHub-style
// X-RateLimit pair, else exponential backoff. Every result is clamped
// to [0, maxRetryWait]: a hostile value can only shrink or saturate
// the wait.
func retryWait(resp *http.Response, attempt int, now func() time.Time) time.Duration {
	if resp != nil {
		if d, ok := digestcheck.RetryAfter(resp.Header, now()); ok {
			return clampWait(d, maxRetryWait)
		}
		if d, ok := rateLimitReset(resp.Header, now()); ok {
			return clampWait(d, maxRetryWait)
		}
	}
	d := backoffBase
	for i := 0; i < attempt && d < maxRetryWait; i++ {
		d *= 2
	}
	return clampWait(d, maxRetryWait)
}

// A remaining count of zero with a reset epoch. A reset in the past
// clamps to zero, which still retries — immediately, not never.
func rateLimitReset(h http.Header, now time.Time) (time.Duration, bool) {
	if h.Get("X-RateLimit-Remaining") != "0" {
		return 0, false
	}
	epoch, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64)
	if err != nil {
		return 0, false
	}
	return time.Unix(epoch, 0).Sub(now), true
}

// clampWait bounds one computed wait to [0, maxWait].
func clampWait(d, maxWait time.Duration) time.Duration {
	if d < 0 {
		return 0
	}
	if d > maxWait {
		return maxWait
	}
	return d
}

// The production sleeper; tests replace it with a recorder.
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

// Deterministic, so the retry loop never retries it.
var errBodyTooLarge = errors.New("body past the size cap")

// Reads r whole, but stops one byte past max instead of allocating for
// whatever the server claims.
func readCapped(r io.Reader, max int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	// A valid io.Reader may return bytes and a non-EOF error in the same
	// Read, so the bound is checked before the read error: past the
	// bound is deterministic whatever the error says, below it stays
	// transient.
	if int64(len(b)) > max {
		return nil, fmt.Errorf("body exceeds %d bytes: %w", max, errBodyTooLarge)
	}
	if err != nil {
		return nil, fmt.Errorf("reading body: %w", err)
	}
	return b, nil
}
