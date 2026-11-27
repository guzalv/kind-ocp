package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The bounded HTTP client every upstream source check speaks through.
// It is the only network code in this tool, so every bound the source
// policy demands lives here once:
//
//   - every request URL — the one asked for and every redirect target —
//     must be absolute https on a host the caller reviewed and listed
//     (per-checker allowlists; see the checkers), carrying no
//     userinfo. No source can send the tool somewhere unreviewed, and
//     no redirect can downgrade the transport.
//   - one per-request timeout covering the whole attempt, redirects
//     and body read included; a stalled server fails the attempt, not
//     the job.
//   - bounded retries: a fixed attempt cap, with backoff that honors
//     the two rate-limit conventions the consulted sources use —
//     Retry-After (seconds or HTTP-date) and the GitHub-style
//     X-RateLimit-Remaining / X-RateLimit-Reset pair — falling back to
//     exponential backoff when neither is present. Any single computed
//     wait is clamped, so a hostile or misbehaving header cannot park
//     the job. A failure is retried when it may clear on its own: a
//     transport error (one surfacing while following redirects
//     included), a 429 or 5xx status, a 403 whose headers signal a
//     rate limit (GitHub serves its rate limits as 403 as well as
//     429), or a transient failure reading a 200's body. A body past
//     the size cap is deterministic — the same bytes would come back —
//     and is never retried.
//   - size-capped bodies: a response larger than the cap is an error,
//     read stops at the bound, never at the server's leisure.
//
// Outages surface as errors naming the URL, the status, and a short
// single-line body excerpt; checkers turn them into unknown results,
// never drift and never a failed run.
const (
	// requestTimeout bounds one attempt, redirects and body read
	// included. The consulted payloads are at most a few megabytes;
	// half a minute is generous for any of them.
	requestTimeout = 30 * time.Second

	// maxRetries bounds the retry count per request: three retries,
	// four attempts total. A weekly advisory report gains nothing from
	// hammering a down source harder.
	maxRetries = 3

	// backoffBase is the first exponential backoff wait; each further
	// retry doubles it, and every computed wait is clamped to
	// maxRetryWait.
	backoffBase = 2 * time.Second

	// maxRetryWait clamps any single retry wait, whatever the headers
	// or the attempt count say.
	maxRetryWait = 60 * time.Second

	// maxBodyBytes caps one response body. The largest consulted
	// payload today is the release-manifests layer of an OCP payload
	// image (~2 MB, 189 components); 16 MiB is an order of magnitude of
	// headroom while staying far from anything a confused endpoint
	// could stream.
	maxBodyBytes = 16 << 20

	// maxRedirects bounds one redirect chain (Go's own default is ten).
	maxRedirects = 10
)

// boundedClient is the bounded HTTP client. The zero value is not
// usable; build one with newBoundedClient (production constants) or a
// struct literal with test values — the fields are the injection
// points the client's tests use (transport, clock, and sleeper).
type boundedClient struct {
	// transport is the http.RoundTripper every request goes through.
	// nil means http.DefaultTransport; tests replay canned responses
	// through a fake one, keeping them network-free.
	transport http.RoundTripper
	// allowedHosts lists the reviewed hosts: exact matches, or
	// "*.example.com" entries matching any subdomain. Both the request
	// URL and every redirect target must land on one.
	allowedHosts []string
	// timeout bounds one attempt. Must be positive.
	timeout time.Duration
	// retries is the retry count per request. Zero means one attempt.
	retries int
	// maxBody caps one response body.
	maxBody int64
	// sleep waits between retries. Production sleeps for real; tests
	// record the waits and return immediately.
	sleep func(ctx context.Context, d time.Duration) error
	// now is the clock for HTTP-date and epoch arithmetic. Production
	// uses time.Now; tests pin it.
	now func() time.Time
}

// newBoundedClient builds a client with the production bounds over the
// given transport (nil means http.DefaultTransport) and the reviewed
// host allowlist. Each checker passes exactly the hosts its sources
// need, so one checker's allowlist never widens another's.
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

// get fetches url and returns its body, applying every bound above.
func (c *boundedClient) get(ctx context.Context, rawURL string) ([]byte, error) {
	return c.getWith(ctx, rawURL, "")
}

// getWith is get with one optional Accept header — the registry API
// asks clients to name the manifest types they understand, and the
// checker names them so the registry cannot pick a schema the caller
// does not parse.
func (c *boundedClient) getWith(ctx context.Context, rawURL, accept string) ([]byte, error) {
	u, err := parseAllowedURL(rawURL, c.allowedHosts)
	if err != nil {
		return nil, err
	}
	client := &http.Client{
		Transport:     c.transport,
		Timeout:       c.timeout,
		CheckRedirect: c.redirectPolicy,
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, fmt.Errorf("building request for %s: %w", rawURL, err)
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		resp, err := client.Do(req)
		if err != nil {
			// A cancelled or expired context is the caller giving up:
			// never retried (every retry would fail the same way).
			if ctx.Err() != nil {
				return nil, fmt.Errorf("fetching %s: %w", rawURL, ctx.Err())
			}
			if attempt >= c.retries {
				return nil, fmt.Errorf("fetching %s: %w", rawURL, err)
			}
			if err := c.wait(ctx, rawURL, resp, attempt); err != nil {
				return nil, err
			}
			continue
		}
		if resp.StatusCode == http.StatusOK {
			body, err := readCapped(resp.Body, c.maxBody)
			_ = resp.Body.Close()
			if err != nil {
				// A body past the cap is deterministic: another
				// attempt would serve the same bytes. A cancelled or
				// expired context is the caller giving up. Anything
				// else — a connection reset mid-body — is transient
				// and gets the same bounded retry budget.
				if errors.Is(err, errBodyTooLarge) || ctx.Err() != nil || attempt >= c.retries {
					return nil, fmt.Errorf("fetching %s: %w", rawURL, err)
				}
				if err := c.wait(ctx, rawURL, resp, attempt); err != nil {
					return nil, err
				}
				continue
			}
			return body, nil
		}
		excerpt := bodyExcerpt(resp.Body)
		_ = resp.Body.Close()
		if !retriableResponse(resp, c.now) || attempt >= c.retries {
			return nil, &fetchStatusError{url: rawURL, status: resp.StatusCode, excerpt: excerpt}
		}
		if err := c.wait(ctx, rawURL, resp, attempt); err != nil {
			return nil, err
		}
	}
}

// fetchStatusError is one request's final status failure after its
// retries. It is a type — not just text — so a checker can tell a
// deterministic answer from the reviewed source (a 404: the thing is
// not there) from an outage (transport failure, 5xx, rate-limit
// exhaustion), which the report classifies differently.
type fetchStatusError struct {
	url     string
	status  int
	excerpt string
}

func (e *fetchStatusError) Error() string {
	return fmt.Sprintf("fetching %s: unexpected status %d%s", e.url, e.status, e.excerpt)
}

// wait sleeps for one retry's backoff and reports why it stopped
// early. The wait comes from retryWait below; a cancelled context ends
// the retry loop with the caller's own error, not the last fetch's.
func (c *boundedClient) wait(ctx context.Context, rawURL string, resp *http.Response, attempt int) error {
	d := retryWait(resp, attempt, c.now)
	if err := c.sleep(ctx, d); err != nil {
		return fmt.Errorf("fetching %s: abandoned during retry backoff: %w", rawURL, err)
	}
	return nil
}

// redirectPolicy is the client's redirect rule: every hop must stay on
// an allowed https host, and the chain is bounded. net/http calls the
// policy before issuing the redirected request, so a refused hop never
// reaches the transport.
func (c *boundedClient) redirectPolicy(req *http.Request, via []*http.Request) error {
	if _, err := parseAllowedURL(req.URL.String(), c.allowedHosts); err != nil {
		return err
	}
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	return nil
}

// parseAllowedURL parses one URL and enforces the destination rule:
// absolute https on an allowed host, carrying no userinfo. Redirect
// targets go through the same check, so the rule covers the whole
// chain; refusing userinfo keeps a redirect from smuggling Basic
// credentials to a reviewed host.
func parseAllowedURL(rawURL string, allowedHosts []string) (*url.URL, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("URL %q: %w", rawURL, err)
	}
	if u.Scheme != "https" || u.Host == "" {
		return nil, fmt.Errorf("URL %q: must be an absolute https URL", rawURL)
	}
	if u.User != nil {
		return nil, fmt.Errorf("URL %q: must not carry userinfo", rawURL)
	}
	for _, allowed := range allowedHosts {
		if u.Host == allowed {
			return u, nil
		}
		// "*.example.com" allows any single subdomain level and deeper
		// (cdn01.quay.io under *.quay.io); the bare registrable domain
		// is an exact entry of its own.
		if strings.HasPrefix(allowed, "*.") && strings.HasSuffix(u.Host, allowed[1:]) && len(u.Host) > len(allowed) {
			return u, nil
		}
	}
	return nil, fmt.Errorf("URL %q: host is not one of the reviewed sources (%s)", rawURL, strings.Join(allowedHosts, ", "))
}

// retriableResponse reports whether one failed response deserves
// another attempt: rate limiting and server-side failures may clear,
// and a 403 carrying a rate-limit signal is a rate limit too — GitHub
// serves its rate limits as 403 as well as 429, with either the
// X-RateLimit pair or a Retry-After. Every other 4xx will not clear,
// and retrying it only burns the budget.
func retriableResponse(resp *http.Response, now func() time.Time) bool {
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return true
	}
	if resp.StatusCode != http.StatusForbidden {
		return false
	}
	if resp.Header.Get("X-RateLimit-Remaining") == "0" {
		return true
	}
	_, hasRetryAfter := retryAfter(resp.Header, now())
	return hasRetryAfter
}

// retryWait computes one retry's wait from the response's rate-limit
// signals, falling back to exponential backoff:
//
//   - Retry-After: delay-seconds or HTTP-date (RFC 9110), whichever the
//     response carries;
//   - else X-RateLimit-Remaining "0" with X-RateLimit-Reset as epoch
//     seconds (the GitHub convention);
//   - else backoffBase << attempt.
//
// Every result is clamped to [0, maxRetryWait]; an unparseable or
// absent header falls through to the next signal, and a hostile value
// (a past date, a huge reset) can only shrink or saturate the wait,
// never grow it past the clamp.
func retryWait(resp *http.Response, attempt int, now func() time.Time) time.Duration {
	if resp != nil {
		if d, ok := retryAfter(resp.Header, now()); ok {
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

// retryAfter parses one Retry-After header value: delay-seconds or
// HTTP-date. ok is false for an absent or unparseable value. Huge
// delay-seconds saturate before the unit multiplication, so no value
// can overflow time.Duration and wrap negative. The seconds stay
// int64 throughout: converting the saturation bound to int would
// refuse to compile on a 32-bit platform, where int is 32 bits.
func retryAfter(h http.Header, now time.Time) (time.Duration, bool) {
	value := h.Get("Retry-After")
	if value == "" {
		return 0, false
	}
	if secs, err := strconv.ParseInt(value, 10, 64); err == nil {
		if secs < 0 {
			secs = 0
		}
		if maxSecs := math.MaxInt64 / int64(time.Second); secs > maxSecs {
			secs = maxSecs
		}
		return time.Duration(secs) * time.Second, true
	}
	if date, err := http.ParseTime(value); err == nil {
		return date.Sub(now), true
	}
	return 0, false
}

// rateLimitReset parses the GitHub-style X-RateLimit pair: a remaining
// count of zero with a reset epoch in the future. ok is false for
// absent, unparseable, or exhausted-shaped values (a reset in the past
// clamps to zero, which still retries — immediately, not never).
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

// sleepContext sleeps for d, aborting on context cancellation. It is
// the production sleeper; tests replace it with a recorder.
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

// errBodyTooLarge marks a body past the size cap. It is deterministic
// — another attempt would serve the same bytes — so the retry loop
// never retries it.
var errBodyTooLarge = errors.New("body past the size cap")

// readCapped reads r whole, but never more than max bytes: a body past
// the bound is an error naming the bound (and marked errBodyTooLarge,
// never retried), and the read stops one byte past it instead of
// allocating for whatever the server claims.
func readCapped(r io.Reader, max int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	// The bound is checked before the read error: a valid io.Reader
	// may return bytes and a non-EOF error in the same Read, so the
	// chunk that crosses the bound can arrive together with the
	// failure. A body past the bound is deterministic whatever the
	// read error says — the same bytes would come back — while a read
	// failure below the bound stays transient and keeps its budget.
	if int64(len(b)) > max {
		return nil, fmt.Errorf("body exceeds %d bytes: %w", max, errBodyTooLarge)
	}
	if err != nil {
		return nil, fmt.Errorf("reading body: %w", err)
	}
	return b, nil
}

// bodyExcerpt renders a short, single-line excerpt of a non-200
// response body, so failures name the mistake without dumping an HTML
// page into the report. Whatever control characters the body carried
// are the renderer's business (sanitizeForReport); this only collapses
// whitespace.
func bodyExcerpt(r io.Reader) string {
	b, err := io.ReadAll(io.LimitReader(r, 256))
	if err != nil || len(b) == 0 {
		return ""
	}
	s := strings.Join(strings.Fields(string(b)), " ")
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return " (body: " + s + ")"
}
