package proxy

import (
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// RetryDenial is a fixed, non-sensitive reason that an otherwise eligible
// retry was not dispatched.
type RetryDenial string

const (
	RetryDeniedAttemptLimit   RetryDenial = "attempt_limit"
	RetryDeniedElapsedLimit   RetryDenial = "elapsed_limit"
	RetryDeniedClientDeadline RetryDenial = "client_deadline"
	RetryDeniedServerDelay    RetryDenial = "server_delay"
	RetryDeniedCommitted      RetryDenial = "committed"
)

// BoundedRetryInput contains the complete, request-local state needed to
// decide whether one additional call may start. RandomInt63n is injectable so
// delay boundaries can be tested without global state or real sleeps.
type BoundedRetryInput struct {
	Now, StartedAt                time.Time
	CallsStarted, MaxRetries      int
	Budget, BaseDelay, MaxDelay   time.Duration
	RetryAfter                    []string
	ClientDeadline                time.Time
	Eligible, Committed, Canceled bool
	RandomInt63n                  func(int64) int64
}

// BoundedRetryDecision is either a retry and its wait, or a fixed denial
// reason. An ineligible or canceled candidate has no denial reason.
type BoundedRetryDecision struct {
	Retry        bool
	Delay        time.Duration
	DeniedReason RetryDenial
}

// DecideBoundedRetry applies request-wide retry limits without sleeping,
// logging, mutating state, or performing I/O.
func DecideBoundedRetry(in BoundedRetryInput) BoundedRetryDecision {
	if !in.Eligible || in.Canceled {
		return BoundedRetryDecision{}
	}
	if in.Committed {
		return BoundedRetryDecision{DeniedReason: RetryDeniedCommitted}
	}
	if in.MaxRetries < 0 || in.CallsStarted < 1 || in.CallsStarted-1 >= in.MaxRetries {
		return BoundedRetryDecision{DeniedReason: RetryDeniedAttemptLimit}
	}
	if in.Budget <= 0 || in.MaxDelay <= 0 {
		return BoundedRetryDecision{DeniedReason: RetryDeniedElapsedLimit}
	}

	index := in.CallsStarted - 1
	ceiling := boundedRetryCeiling(in.BaseDelay, in.MaxDelay, index)
	delay := sampleRetryDelay(ceiling, in.RandomInt63n)
	serverDelay, hasServerDelay, invalidServerDelay := parseRetryAfter(in.RetryAfter, in.Now, in.MaxDelay)
	if invalidServerDelay {
		return BoundedRetryDecision{DeniedReason: RetryDeniedServerDelay}
	}
	if hasServerDelay && serverDelay > delay {
		delay = serverDelay
	}
	if delay >= remainingRetryBudget(in.Now, in.StartedAt, in.Budget) {
		return BoundedRetryDecision{DeniedReason: RetryDeniedElapsedLimit}
	}
	if !in.ClientDeadline.IsZero() && delay >= in.ClientDeadline.Sub(in.Now) {
		return BoundedRetryDecision{DeniedReason: RetryDeniedClientDeadline}
	}
	return BoundedRetryDecision{Retry: true, Delay: delay}
}

// CheckBoundedRetryDispatch closes the race between a retry wait/preparation
// and the next loop iteration. The budget limits dispatch only; it is not
// attached to the request or stream context.
func CheckBoundedRetryDispatch(now, startedAt time.Time, budget time.Duration, clientDeadline time.Time) RetryDenial {
	if budget <= 0 || now.Sub(startedAt) >= budget {
		return RetryDeniedElapsedLimit
	}
	if !clientDeadline.IsZero() && !now.Before(clientDeadline) {
		return RetryDeniedClientDeadline
	}
	return ""
}

func remainingRetryBudget(now, startedAt time.Time, budget time.Duration) time.Duration {
	elapsed := now.Sub(startedAt)
	if elapsed < 0 {
		elapsed = 0
	}
	return budget - elapsed
}

// boundedRetryCeiling doubles a duration up to max without overflowing and
// stops after at most the width of a duration, even for huge indexes.
func boundedRetryCeiling(base, maxDelay time.Duration, index int) time.Duration {
	if base <= 0 || maxDelay <= 0 {
		return 0
	}
	ceiling := base
	if ceiling > maxDelay {
		ceiling = maxDelay
	}
	for i := 0; i < index && ceiling < maxDelay; i++ {
		if ceiling > maxDelay/2 {
			ceiling = maxDelay
		} else {
			ceiling *= 2
		}
	}
	return ceiling
}

func sampleRetryDelay(ceiling time.Duration, randomInt63n func(int64) int64) time.Duration {
	if ceiling <= 0 {
		return 0
	}
	upper := ceiling.Milliseconds()
	lower := (upper + 1) / 2 // ceil(ceiling/2), in whole milliseconds
	span := upper - lower + 1
	if randomInt63n == nil {
		randomInt63n = rand.Int63n
	}
	offset := randomInt63n(span)
	offset %= span
	if offset < 0 {
		offset += span
	}
	return time.Duration(lower+offset) * time.Millisecond
}

// parseRetryAfter parses one RFC 7231 Retry-After value. A malformed single
// value is ignored; duplicates, overflow, and a valid server delay above the
// configured cap are unsafe to shorten and therefore decline the retry.
func parseRetryAfter(values []string, now time.Time, maxDelay time.Duration) (time.Duration, bool, bool) {
	if len(values) == 0 {
		return 0, false, false
	}
	if len(values) != 1 {
		return 0, false, true
	}
	value := strings.TrimSpace(values[0])
	if value == "" {
		return 0, false, false
	}

	var delay time.Duration
	allDigits := true
	for _, ch := range value {
		if ch < '0' || ch > '9' {
			allDigits = false
			break
		}
	}
	if allDigits {
		seconds, err := strconv.ParseUint(value, 10, 64)
		if err != nil || seconds > uint64((int64(^uint64(0)>>1))/int64(time.Second)) {
			return 0, false, true
		}
		delay = time.Duration(seconds) * time.Second
	} else if date, err := http.ParseTime(value); err == nil {
		if date.After(now) {
			delay = date.Sub(now)
		}
	} else {
		// A comma can be part of a valid HTTP date, so only treat the value as
		// an ambiguous folded duplicate when both sides of some comma are
		// independently valid Retry-After values.
		if hasAmbiguousRetryAfterList(value) {
			return 0, false, true
		}
		return 0, false, false
	}
	if delay > maxDelay {
		return 0, false, true
	}
	return delay, true, false
}

func hasAmbiguousRetryAfterList(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] != ',' {
			continue
		}
		left, right := strings.TrimSpace(value[:i]), strings.TrimSpace(value[i+1:])
		if retryAfterSyntax(left) && retryAfterSyntax(right) {
			return true
		}
	}
	return false
}

func retryAfterSyntax(value string) bool {
	if value == "" {
		return false
	}
	allDigits := true
	for _, ch := range value {
		if ch < '0' || ch > '9' {
			allDigits = false
			break
		}
	}
	if allDigits {
		return true
	}
	_, err := http.ParseTime(value)
	return err == nil
}

var socketDropKeywords = []string{
	"socket hang up",
	"ECONNRESET",
	"ETIMEDOUT",
	"ENETUNREACH",
	"wsarecv",
	"use of closed network connection",
	"connection reset",
}

// transportErrorKeywords are the message substrings that make an upstream
// failure retryable when no 5xx status is present (utils.mjs isRetryable).
// Matching is case-sensitive, as in the Node version.
var transportErrorKeywords = append([]string{"timeout"}, socketDropKeywords...)

// IsSocketDropError reports whether msg reflects a dropped TCP/socket error
// (e.g. wsarecv, closed connection, reset, or hangup) eligible for fresh-connection recovery.
func IsSocketDropError(msg string) bool {
	for _, kw := range socketDropKeywords {
		if strings.Contains(msg, kw) {
			return true
		}
	}
	return false
}

// IsRetryable reports whether an upstream attempt should be retried
// (utils.mjs isRetryable): 5xx statuses retry only when retryOn5xx is set;
// any other status falls through to a case-sensitive scan of the error
// message for transport-error keywords.
func IsRetryable(statusCode int, errorMessage string, retryOn5xx bool) bool {
	if statusCode >= 500 && statusCode <= 599 {
		return retryOn5xx
	}
	for _, kw := range transportErrorKeywords {
		if strings.Contains(errorMessage, kw) {
			return true
		}
	}
	return false
}

// RetryDelay returns the exponential backoff for attempt: base << attempt
// (utils.mjs getRetryDelay: base * 2^attempt).
func RetryDelay(attempt int, baseMs int) time.Duration {
	return time.Duration(baseMs<<attempt) * time.Millisecond
}

// ResponseTimeout returns the adaptive upstream response timeout
// (utils.mjs getResponseTimeout): larger request bodies need more upstream
// processing time. The ladder thresholds are byte-exact equivalents of the
// Node float comparisons (mb > 5 / 2 / 1 / 0.5), floored at defaultMs so a
// higher configured default is never lowered for mid-sized bodies.
func ResponseTimeout(bodyBytes int, defaultMs int) time.Duration {
	base := time.Duration(defaultMs) * time.Millisecond
	var tier time.Duration
	switch {
	case bodyBytes > 5<<20:
		tier = 300000 * time.Millisecond // 5min for >5MB
	case bodyBytes > 2<<20:
		tier = 180000 * time.Millisecond // 3min for 2-5MB
	case bodyBytes > 1<<20:
		tier = 120000 * time.Millisecond // 2min for 1-2MB
	case bodyBytes > 512<<10:
		tier = 90000 * time.Millisecond // 90s for 500KB-1MB
	default:
		return base
	}
	if base > tier {
		return base
	}
	return tier
}

// wafBlockMarkers are Alibaba-Cloud-style WAF block-page markers
// (utils.mjs WAF_BLOCK_MARKERS). `waf.js` is the static challenge script
// referenced by block pages; it catches pages that strip the
// alicdn/block_message markers.
var wafBlockMarkers = []string{"alicdn", "block_message", "renderData", "waf.js"}

// IsWafBlock reports whether a 403/405 upstream body is a WAF block page
// (utils.mjs isWafBlock). Only evaluated on 403/405; markers are matched as
// case-sensitive substrings of the UTF-8 body.
func IsWafBlock(statusCode int, body []byte) bool {
	if statusCode != 405 && statusCode != 403 {
		return false
	}
	html := string(body)
	for _, m := range wafBlockMarkers {
		if strings.Contains(html, m) {
			return true
		}
	}
	return false
}

// IsContentFilterRejection reports whether an upstream response is a
// deterministic content-filter rejection rather than an outage: a 5xx status
// whose body carries the `sensitive_words` marker, or a 400 status whose body
// carries the `content-blocked` marker. Such rejections are client-side (the
// prompt hit the filter), never evidence of an upstream outage, so callers
// must skip retry, health marks, and breaker failure accounting. Matching is
// case-sensitive.
func IsContentFilterRejection(statusCode int, body []byte) bool {
	if statusCode == http.StatusBadRequest {
		return strings.Contains(string(body), "content-blocked")
	}
	if statusCode < 500 || statusCode > 599 {
		return false
	}
	return strings.Contains(string(body), "sensitive_words")
}

// IsAccountSideRejection reports whether an upstream response is a
// deterministic account-side rejection rather than an outage: any 402
// (payment/quota, e.g. "Budget pool quota has been exhausted") or a 503
// carrying a no-channel marker ("no available channel" / "无可用渠道").
// Retrying cannot help and the model itself may be healthy for other keys,
// so callers must skip retry, health marks, and breaker failure accounting
// and let the caller (9Router) handle fallback. Matching is case-sensitive.
func IsAccountSideRejection(statusCode int, body []byte) bool {
	if statusCode == http.StatusPaymentRequired {
		return true
	}
	if statusCode != http.StatusServiceUnavailable {
		return false
	}
	s := string(body)
	return strings.Contains(s, "no available channel") || strings.Contains(s, "无可用渠道")
}
