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

// The bounded HTTP client every upstream source check speaks through.
// It is the only network code in this tool, so every bound the source
// policy demands lives here once:
//
//   - every request URL — the original and every redirect target —
//     must be absolute https, carry no userinfo, and sit on a host the
//     caller reviewed and listed. No source can send the tool
//     somewhere unreviewed, and no redirect can downgrade the
//     transport. Redirects are followed by the standard http.Client;
//     checkRedirect is the one place every hop is decided.
//   - one per-request timeout covering the whole attempt — every
//     redirect hop and the body read included (http.Client.Timeout
//     semantics); a stalled server fails the attempt, not the job.
//   - bounded retries with backoff honoring Retry-After and the
//     GitHub-style X-RateLimit pair, falling back to exponential
//     backoff; every computed wait is clamped, so a hostile header
//     cannot park the job. A failure is retried when it may clear on
//     its own: transport errors, 429 or 5xx, a 403 signaling a rate
//     limit (GitHub serves rate limits as 403 as well as 429), or a
//     transient failure reading a 200's body. A body past the size
//     cap is deterministic and never retried. A throttle that
//     outlasts the retries keeps its identity in the returned status
//     error, so the shared resolution classifies the read unknown,
//     never a denial.
//   - size-capped bodies: read stops at the bound, never at the
//     server's leisure.
//   - no Referer is ever sent: net/http derives one from the previous
//     hop — upstream-derived text once a redirect is followed — so
//     checkRedirect deletes it.
//   - diagnostics carry fixed reasons, never upstream response text.
//     Redirect Locations and error pages can echo signed query values
//     back, so non-200 bodies are discarded unread and every failure
//     is classified to a fixed reason at this boundary
//     (requestFailureReason, readFailureReason). Failures name the
//     original reviewed URL plus the reason class; a redirect refusal
//     names the rule that was broken, never the refused target.
//
// Outages surface as errors naming the reviewed URL and the reason;
// checkers turn them into unknown results, never drift and never a
// failed run.
const (
	// requestTimeout bounds one attempt, redirects and body read
	// included.
	requestTimeout = 30 * time.Second

	// maxRetries bounds the retry count per request. A weekly advisory
	// report gains nothing from hammering a down source harder.
	maxRetries = 3

	// backoffBase is the first exponential backoff wait; each further
	// retry doubles it, clamped to maxRetryWait.
	backoffBase = 2 * time.Second

	// maxRetryWait clamps any single retry wait.
	maxRetryWait = 60 * time.Second

	// maxBodyBytes caps one response body. The largest consulted
	// payload today is ~2 MB; 16 MiB is headroom while staying far
	// from anything a confused endpoint could stream.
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
	// nil means http.DefaultTransport; tests replay canned responses.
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
	// now is the clock for HTTP-date and epoch arithmetic.
	now func() time.Time
}

// newBoundedClient builds a client with the production bounds. Each
// checker passes exactly the hosts its sources need, so one checker's
// allowlist never widens another's.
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

// Get makes boundedClient satisfy internal/digestcheck's Fetcher: the
// same bounded read the source checks run, with the Accept and
// Authorization headers the registry handshake passes back.
func (c *boundedClient) Get(ctx context.Context, rawURL, accept, authorization string) ([]byte, error) {
	return c.getAuthorized(ctx, rawURL, accept, authorization)
}

// getWith is get with one optional Accept header — the registry API
// asks clients to name the manifest types they understand, so the
// registry cannot pick a schema the caller does not parse.
func (c *boundedClient) getWith(ctx context.Context, rawURL, accept string) ([]byte, error) {
	return c.getAuthorized(ctx, rawURL, accept, "")
}

// getAuthorized is getWith with one optional Authorization header —
// the registry token handshake's second half. The one consulted source
// that needs it serves manifests only against an anonymous,
// scope-limited bearer token, the same handshake docker and crane
// perform; no consulted source is ever sent a credential, because the
// tool holds none. The header value is never quoted in any diagnostic,
// and the destination rule bounds every hop to the same allowlist the
// token's own request ran under, so the token cannot be forwarded
// anywhere unreviewed.
func (c *boundedClient) getAuthorized(ctx context.Context, rawURL, accept, authorization string) ([]byte, error) {
	u, err := parseAllowedURL(rawURL, c.allowedHosts)
	if err != nil {
		return nil, fmt.Errorf("fetching %s: %w", rawURL, err)
	}
	// The standard client follows redirects itself; every per-hop rule
	// is enforced in checkRedirect, which net/http consults after
	// copying the original request's headers onto the hop request and
	// before the hop is sent. Client.Timeout spans the whole attempt.
	client := &http.Client{
		Transport:     c.transport,
		Timeout:       c.timeout,
		CheckRedirect: c.checkRedirect,
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			// parseAllowedURL already parsed and validated this URL,
			// so this cannot happen; deterministic, never retried.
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
		// names the reviewed URL and the status alone. A rate-limit
		// signal survives the retries as the error's throttle
		// identity, so the shared resolution classifies the read
		// unknown — never a denial.
		_ = resp.Body.Close()
		throttled := digestcheck.ThrottleSignal(resp.StatusCode, resp.Header, c.now())
		if !retriableResponse(resp, c.now) || attempt >= c.retries {
			return nil, &fetchStatusError{url: rawURL, status: resp.StatusCode, throttled: throttled}
		}
		if werr := c.wait(ctx, rawURL, resp, attempt); werr != nil {
			return nil, werr
		}
	}
}

// errRedirectsExhausted is the redirect-chain bound, mirroring the
// fixed text of net/http's own default policy.
var errRedirectsExhausted = fmt.Errorf("stopped after %d redirects", maxRedirects)

// The destination rule's refusals, one fixed sentinel per broken
// rule. A refusal can be raised on a redirect's Location —
// upstream-provided bytes, its host and userinfo included — so none of
// them formats any part of the refused URL into its message. Each
// sentinel passes straight through net/http's *url.Error wrapper,
// which lets the reporting boundary classify a refusal by identity.
var (
	errNotHTTPS       = errors.New("the destination is not an absolute https URL")
	errUserinfo       = errors.New("the destination carries userinfo")
	errUnreviewedHost = errors.New("the destination host is not one of the reviewed sources")
)

// checkRedirect is the http.Client's redirect policy — the one
// callback net/http consults for every hop, after copying the original
// request's headers onto the hop request and deriving a Referer from
// the previous hop, and before the hop is sent. That ordering makes
// this the right place for the two per-hop rules: the derived Referer
// is upstream-controlled text once a redirect has been followed, so it
// is deleted; and the hop must pass the same destination rule as the
// original URL. The chain is bounded at maxRedirects requests.
func (c *boundedClient) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return errRedirectsExhausted
	}
	req.Header.Del("Referer")
	return allowedDestination(req.URL, c.allowedHosts)
}

// requestFailureReason renders one failed request as a fixed safe
// reason; the raw error is never quoted. net/http wraps every Do
// failure in a *url.Error whose URL is the last request's — for a
// refused redirect, the raw Location whole — and the wrapped cause
// can itself carry upstream text. So this boundary classifies instead
// of quoting: a misclassification can only ever select another fixed
// reason, never leak bytes.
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
		// net/http's Location-parse failure embeds the raw header in
		// its own message; recognize the class by the fixed stdlib
		// prefix, never the bytes.
		if strings.HasPrefix(ue.Err.Error(), "failed to parse Location header") {
			return "the redirect's Location does not name a parseable URL"
		}
	}
	return "the request failed"
}

// readFailureReason renders one failed body read as a fixed safe
// reason. The size cap's refusal is this package's own fixed text;
// every other read failure is classified, never quoted.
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

// fetchStatusError is one request's final status failure after its
// retries. It is a type — not just text — so a checker can tell a
// deterministic answer from the reviewed source (a 404: the thing is
// not there) from an outage, which the report classifies differently.
// throttled marks a response that carried a rate-limit signal: the
// shared resolution reads it (Throttled) and classifies the read
// unknown, never a denial — a rate-limited registry must not report a
// live pin as not-anonymously-pullable. The body is deliberately
// absent (see the package bounds above).
type fetchStatusError struct {
	url       string
	status    int
	throttled bool
}

func (e *fetchStatusError) Error() string {
	return fmt.Sprintf("fetching %s: unexpected status %d", e.url, e.status)
}

// StatusCode implements internal/digestcheck's StatusCoder, so the
// shared resolution can tell a deterministic registry answer (404,
// 401) from an outage and classify it — the same classification
// create's preflight runs.
func (e *fetchStatusError) StatusCode() int { return e.status }

// Throttled implements the optional identity the shared resolution
// reads beside StatusCode: a throttle outlasting the retries keeps its
// advisory classification.
func (e *fetchStatusError) Throttled() bool { return e.throttled }

// wait sleeps for one retry's backoff; a cancelled context ends the
// retry loop with the caller's own error, not the last fetch's.
func (c *boundedClient) wait(ctx context.Context, rawURL string, resp *http.Response, attempt int) error {
	d := retryWait(resp, attempt, c.now)
	if err := c.sleep(ctx, d); err != nil {
		return fmt.Errorf("fetching %s: abandoned during retry backoff: %w", rawURL, err)
	}
	return nil
}

// parseAllowedURL parses one URL and enforces the destination rule on
// it. Only reviewed URLs reach the url.Parse branch; redirect targets
// pass the same rule inside checkRedirect instead.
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
// absolute https, no userinfo, host on the reviewed allowlist. Every
// refusal is one of the package's fixed sentinels, none of which
// names the refused URL or its host — a redirect's Location is
// upstream-provided bytes, and the diagnostic stays tied to the
// original reviewed endpoint. Refusing userinfo keeps a redirect from
// smuggling Basic credentials to a reviewed host.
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
// serves its rate limits as 403 as well as 429. The signal read is
// digestcheck's ThrottleSignal, the same one the classification reads,
// so the retry rule and the verdict cannot disagree on what a
// throttle is. Every other 4xx will not clear, and retrying it only
// burns the budget.
func retriableResponse(resp *http.Response, now func() time.Time) bool {
	return resp.StatusCode >= 500 || digestcheck.ThrottleSignal(resp.StatusCode, resp.Header, now())
}

// retryWait computes one retry's wait from the response's rate-limit
// signals, falling back to exponential backoff:
//
//   - Retry-After: delay-seconds or HTTP-date (RFC 9110);
//   - else X-RateLimit-Remaining "0" with X-RateLimit-Reset as epoch
//     seconds (the GitHub convention);
//   - else backoffBase << attempt.
//
// Every result is clamped to [0, maxRetryWait]; a hostile value (a
// past date, a huge reset) can only shrink or saturate the wait.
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

// rateLimitReset parses the GitHub-style X-RateLimit pair: a remaining
// count of zero with a reset epoch in the future. A reset in the past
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

// sleepContext sleeps for d, aborting on context cancellation; it is
// the production sleeper, which tests replace with a recorder.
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

// errBodyTooLarge marks a body past the size cap: deterministic, so
// the retry loop never retries it.
var errBodyTooLarge = errors.New("body past the size cap")

// readCapped reads r whole, but never more than max bytes: the read
// stops one byte past the bound instead of allocating for whatever
// the server claims.
func readCapped(r io.Reader, max int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	// The bound is checked before the read error: a valid io.Reader
	// may return bytes and a non-EOF error in the same Read, so the
	// chunk that crosses the bound can arrive together with the
	// failure — a body past the bound is deterministic whatever the
	// read error says, while a read failure below the bound stays
	// transient.
	if int64(len(b)) > max {
		return nil, fmt.Errorf("body exceeds %d bytes: %w", max, errBodyTooLarge)
	}
	if err != nil {
		return nil, fmt.Errorf("reading body: %w", err)
	}
	return b, nil
}
