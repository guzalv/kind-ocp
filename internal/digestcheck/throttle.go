package digestcheck

import (
	"math"
	"net/http"
	"strconv"
	"time"
)

// One response's rate-limit signals, read by both fetchers so the
// preflight and the staleness checker cannot disagree on what a
// throttle is: a 429 always, and a 403 carrying a Retry-After or the
// GitHub-style X-RateLimit pair (GitHub serves its rate limits as 403
// as well as 429). A throttle is never a verdict on a digest — the
// resolution classifies it Unknown — while a plain 403 stays the
// anonymous-pull denial it always was.

// RetryAfter parses one Retry-After header value: delay-seconds or
// HTTP-date (RFC 9110). ok is false for an absent or unparseable
// value. Huge delay-seconds saturate before the unit multiplication,
// so no value can overflow time.Duration and wrap negative. The
// seconds stay int64 throughout: converting the saturation bound to
// int would refuse to compile on a 32-bit platform.
func RetryAfter(h http.Header, now time.Time) (time.Duration, bool) {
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

// ThrottleSignal reports whether one non-200 response is a rate
// limit: status 429, or a 403 carrying a rate-limit signal — a
// parseable Retry-After, or the GitHub-style X-RateLimit-Remaining
// "0". Everything else is what its status says: a plain 403 stays the
// anonymous-pull denial, a 5xx an outage.
func ThrottleSignal(status int, h http.Header, now time.Time) bool {
	if status == http.StatusTooManyRequests {
		return true
	}
	if status != http.StatusForbidden {
		return false
	}
	if h.Get("X-RateLimit-Remaining") == "0" {
		return true
	}
	_, hasRetryAfter := RetryAfter(h, now)
	return hasRetryAfter
}
