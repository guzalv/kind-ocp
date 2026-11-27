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
//     no redirect can downgrade the transport. Redirects are followed
//     by this client itself (fetchChain), never by net/http.
//   - one per-request timeout covering the whole attempt — the
//     original request, every redirect hop, and the body read
//     included; a stalled server fails the attempt, not the job.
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
//   - diagnostics never name a redirect target. The live Quay blob
//     redirect carries signed query values in its Location, and a
//     Location can carry userinfo too, so failures name the original
//     reviewed URL plus a fixed reason, and net/http's own failure
//     text — which embeds the request URL, i.e. the hop target — is
//     stripped to its cause (hopError). No Referer is sent on any
//     hop: net/http derives one automatically when it follows
//     redirects itself, and no consulted source needs it.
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
		return nil, fmt.Errorf("fetching %s: %w", rawURL, err)
	}
	for attempt := 0; ; attempt++ {
		// One attempt spans the original request, every reviewed
		// redirect hop, and the final body read. The derived context's
		// deadline bounds the whole chain — the request context governs
		// connection, headers, and body alike — the way
		// http.Client.Timeout bounded net/http's own redirect
		// following. It is cancelled before the next attempt, so an
		// expired attempt does not poison the retry that follows it.
		actx, cancel := context.WithTimeout(ctx, c.timeout)
		resp, err := c.fetchChain(actx, u, accept)
		if err != nil {
			cancel()
			// A cancelled or expired context is the caller giving up:
			// never retried (every retry would fail the same way).
			if ctx.Err() != nil {
				return nil, fmt.Errorf("fetching %s: %w", rawURL, ctx.Err())
			}
			if attempt >= c.retries {
				return nil, fmt.Errorf("fetching %s: %w", rawURL, err)
			}
			if werr := c.wait(ctx, rawURL, resp, attempt); werr != nil {
				return nil, werr
			}
			continue
		}
		if resp.StatusCode == http.StatusOK {
			body, rerr := readCapped(resp.Body, c.maxBody)
			_ = resp.Body.Close()
			cancel()
			if rerr != nil {
				// A body past the cap is deterministic: another
				// attempt would serve the same bytes. A cancelled or
				// expired context is the caller giving up. Anything
				// else — a connection reset mid-body, an attempt
				// timeout — is transient and gets the same bounded
				// retry budget.
				if errors.Is(rerr, errBodyTooLarge) || ctx.Err() != nil || attempt >= c.retries {
					return nil, fmt.Errorf("fetching %s: %w", rawURL, rerr)
				}
				if werr := c.wait(ctx, rawURL, resp, attempt); werr != nil {
					return nil, werr
				}
				continue
			}
			return body, nil
		}
		excerpt := bodyExcerpt(resp.Body)
		_ = resp.Body.Close()
		cancel()
		if !retriableResponse(resp, c.now) || attempt >= c.retries {
			return nil, &fetchStatusError{url: rawURL, status: resp.StatusCode, excerpt: excerpt}
		}
		if werr := c.wait(ctx, rawURL, resp, attempt); werr != nil {
			return nil, werr
		}
	}
}

// fetchChain issues one attempt's request chain — the original URL,
// then every redirect hop the responses name — and returns the final
// response with its body unread. It speaks to the transport directly,
// never through an http.Client, and follows redirects itself so that
// four properties hold by construction instead of by post-hoc
// scrubbing:
//
//   - every hop passes the destination rule (allowedDestination)
//     before the request is issued;
//   - no diagnostic names the redirect target. net/http's client
//     wraps every failure in a *url.Error whose text embeds the
//     request URL — the hop target, which a Location can carry signed
//     query values or userinfo for — and it parses a 3xx's Location
//     header before consulting any CheckRedirect policy, embedding
//     the raw header in a parse failure (both were observed leaking
//     signed values in tests). Speaking to the transport avoids both:
//     the chain resolves the Location itself with a fixed refusal
//     message, and net/http's own failure wrapper never exists.
//     Transport-level failures (hopError) carry no URL;
//   - no Referer is ever sent. net/http's client derives one from the
//     previous request on each hop it follows; no consulted source
//     needs it, and these hop requests carry none;
//   - the client speaks GET only, so a redirect can never change the
//     method, drop a body, or smuggle a verb.
//
// The chain is bounded at maxRedirects requests, and every request in
// it carries actx, whose deadline spans the whole attempt — including
// the final response's body, which the request context governs.
func (c *boundedClient) fetchChain(actx context.Context, u *url.URL, accept string) (*http.Response, error) {
	transport := c.transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	current := u
	for requests := 1; ; requests++ {
		if requests > maxRedirects {
			return nil, fmt.Errorf("stopped after %d redirects", maxRedirects)
		}
		req, err := http.NewRequestWithContext(actx, http.MethodGet, current.String(), nil)
		if err != nil {
			return nil, fmt.Errorf("building the request: %w", err)
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		resp, err := transport.RoundTrip(req)
		if err != nil {
			return nil, hopError(err)
		}
		if !redirectStatus(resp.StatusCode) || resp.Header.Get("Location") == "" {
			// The final answer: a 200, an error status, or a 3xx that
			// names nowhere to go (net/http returns those as final
			// responses too).
			return resp, nil
		}
		next, rerr := resolveRedirect(current, resp.Header.Get("Location"), c.allowedHosts)
		_ = resp.Body.Close()
		if rerr != nil {
			return nil, rerr
		}
		current = next
	}
}

// redirectStatus reports whether one status is a redirect net/http
// would have followed: the five codes its own redirectBehavior
// recognizes. The client speaks GET only, so 303's method rewrite is a
// no-op and every hop is the same GET.
func redirectStatus(code int) bool {
	switch code {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	}
	return false
}

// resolveRedirect resolves one hop's Location against the URL it came
// from and applies the destination rule to the target. The refusal
// messages name the rule that was broken and never the Location or
// the target URL: a Location can carry credentials in its userinfo or
// signed query values, and diagnostics must stay tied to the original
// reviewed endpoint, which the caller names.
func resolveRedirect(current *url.URL, location string, allowedHosts []string) (*url.URL, error) {
	target, err := current.Parse(location)
	if err != nil {
		return nil, errors.New("the redirect carries a Location that does not resolve to a URL against the endpoint it came from")
	}
	if err := allowedDestination(target, allowedHosts); err != nil {
		return nil, fmt.Errorf("refusing the redirect: %w", err)
	}
	return target, nil
}

// hopError strips one *url.Error to its cause, if any wrapper got
// that far. The chain speaks to the transport directly, so net/http's
// client-side *url.Error — whose text embeds the request URL, i.e. a
// redirect target that can carry signed query values or userinfo —
// never wraps a failure; this is defense in depth for any
// transport-level error that arrives url.Error-shaped anyway. The
// cause (a transport failure, a timeout, a cancelled context) carries
// no URL; the caller's message names the original reviewed endpoint.
func hopError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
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

// parseAllowedURL parses one URL and enforces the destination rule on
// it: absolute https on an allowed host, carrying no userinfo. The
// rule itself never names the URL in an error (see
// allowedDestination); this caller wraps any refusal with the reviewed
// URL it was given, and only reviewed URLs reach the url.Parse branch
// below — redirect targets go through resolveRedirect instead.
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

// allowedDestination enforces the destination rule on one parsed URL:
// absolute https, no userinfo, host on the reviewed allowlist. It runs
// on the original URL and on every redirect target, so its errors
// carry the rule that was broken and never the URL itself — a
// redirect's Location can carry signed query values or userinfo, and
// diagnostics stay tied to the original reviewed endpoint, which the
// callers name. The not-allowed message names the target's host only
// (host and port, no path, no query, no userinfo): an allowlist
// mistake is what that message exists to debug, and a bare host can
// carry no credentials. Refusing userinfo keeps a redirect from
// smuggling Basic credentials to a reviewed host.
func allowedDestination(u *url.URL, allowedHosts []string) error {
	if u.Scheme != "https" || u.Host == "" {
		return errors.New("the destination is not an absolute https URL")
	}
	if u.User != nil {
		return errors.New("the destination carries userinfo")
	}
	if !hostAllowed(u.Host, allowedHosts) {
		return fmt.Errorf("the destination host %q is not one of the reviewed sources (%s)", u.Host, strings.Join(allowedHosts, ", "))
	}
	return nil
}

// hostAllowed reports whether host is on the reviewed allowlist:
// exact matches, or "*.example.com" entries matching any subdomain
// (the bare registrable domain is an exact entry of its own).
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
