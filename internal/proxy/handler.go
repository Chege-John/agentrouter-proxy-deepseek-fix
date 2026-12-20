package proxy

// Request handler: buffers the client body, then proxies to upstream with
// retry, WAF cookie refresh, model-health marking, and SSE streaming.
//
// Port of src/proxy/handler.mjs (handleProxyRequest). The Node state machine's
// invariant flags map to Go primitives:
//
//   - proxyDone / finishProxy → the retry loop returns once; Active is
//     decremented via defer.
//   - errorHandled per attempt → disappears: the sequential retry loop returns
//     one error per attempt, so no multiple-listener double-fire is possible.
//   - upstreamResponded disarms the adaptive response timeout →
//     context.WithCancel + time.AfterFunc; the timer is stopped once the
//     response headers arrive so long SSE streams are never cut.
//   - req "close" → r.Context().Done() cancels the upstream request (the http
//     server cancels the request context on client disconnect).
//
// Known deviations:
//   - Node logs a ` (cause: <code>)` suffix for upstream errors; Go errors have
//     no such chain (the UPSTREAM STREAM ERROR log carries the text only).
//   - The socket-level setKeepAlive/setNoDelay/setTimeout hints Node applies on
//     the client socket for SSE are unnecessary in Go's http server and are
//     omitted.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/trefeon/agentrouter-spoof-proxy/internal/auth"
	"github.com/trefeon/agentrouter-spoof-proxy/internal/config"
	"github.com/trefeon/agentrouter-spoof-proxy/internal/logstore"
	"github.com/trefeon/agentrouter-spoof-proxy/internal/models"
	"github.com/trefeon/agentrouter-spoof-proxy/internal/resilience"
)

// Handler holds the injected dependencies for the request handler. All fields
// are safe for concurrent use by multiple requests.
type Handler struct {
	Cfg       *config.Config
	WAF       *auth.Store
	Breaker   *resilience.Breaker
	Discovery *models.Discovery
	Health    *models.Health
	Recorder  *models.Recorder
	Client    *http.Client
	Active    *atomic.Int64
	Log       *slog.Logger
	Logs      *logstore.Store

	// dumps retains the last HTTP 200 body when DUMP_400 is on, so a later
	// "must be passed back" 400 can be saved next to that previous success.
	dumps passbackDump
}

// NewHandler wires the injected dependencies into a Handler.
func NewHandler(cfg *config.Config, wafStore *auth.Store, breaker *resilience.Breaker, discovery *models.Discovery, health *models.Health, recorder *models.Recorder, client *http.Client, log *slog.Logger, logs *logstore.Store) *Handler {
	return &Handler{
		Cfg:       cfg,
		WAF:       wafStore,
		Breaker:   breaker,
		Discovery: discovery,
		Health:    health,
		Recorder:  recorder,
		Client:    client,
		Active:    &atomic.Int64{},
		Log:       log,
		Logs:      logs,
	}
}

// logEntry records a dashboard log entry; a nil store is a no-op.
func (h *Handler) logEntry(e logstore.Entry) {
	if h.Logs != nil {
		h.Logs.Add(e)
	}
}

// sessionAffinityHeaders are benign client routing headers forwarded upstream
// so load-balanced backends can preserve KV prefix cache affinity within a session.
var sessionAffinityHeaders = []string{
	"X-Session-Id",
	"Session-Id",
	"Conversation-Id",
	"X-Conversation-Id",
}

// ServeProxy handles one client request: body buffering with 413/408
// rejection, model/stream summarization, header spoofing, the retry loop with
// WAF/5xx/transport retries, and SSE streaming via PumpSSE.
func (h *Handler) ServeProxy(w http.ResponseWriter, r *http.Request) {
	reqStart := time.Now()
	rawPath := r.URL.RequestURI()
	method := r.Method
	path := RewritePath(rawPath)
	streamFormat := StreamFormatForPath(path)

	// Early Content-Length check: reject before buffering any bytes.
	if r.ContentLength > MaxBodySize {
		h.Log.Info(fmt.Sprintf("%s %s -> REJECTED 413 (payload_too_large)", method, rawPath))
		h.logEntry(logstore.Entry{Time: time.Now(), Level: logstore.LevelError, Path: rawPath, Format: string(streamFormat), Status: http.StatusRequestEntityTooLarge, ReqBytes: int(r.ContentLength), Error: "payload_too_large"})
		h.rejectBody(w, r, http.StatusRequestEntityTooLarge, "payload_too_large", "Request body exceeds 20MB limit", true)
		return
	}

	body, rejected := h.readBody(r, w)
	if rejected != 0 {
		if rejected == http.StatusRequestTimeout {
			// The upload deadline fired. Go's server cancels the request
			// context when a body read hits the read deadline (the same
			// internal path as a client disconnect), so this must NOT be
			// gated on r.Context().Err(), a still-connected client has to
			// receive the 408. It also skips the bounded drain: the missing
			// body never arrives, so draining would block the handler.
			h.Log.Info(fmt.Sprintf("%s %s -> REJECTED %d (%s)",
				method, rawPath, rejected, rejectionCode(rejected)))
			h.logEntry(logstore.Entry{Time: time.Now(), Level: logstore.LevelError, Path: rawPath, Format: string(streamFormat), Status: rejected, Error: rejectionCode(rejected)})
			h.rejectBody(w, r, rejected, rejectionCode(rejected), rejectionMessage(rejected), false)
			return
		}
		if r.Context().Err() != nil {
			return // client gone while uploading; nothing to respond to
		}
		h.Log.Info(fmt.Sprintf("%s %s -> REJECTED %d (%s)",
			method, rawPath, rejected, rejectionCode(rejected)))
		// The request body was never fully consumed, so Go's http server
		// will not flush the response on a keep-alive connection (it waits
		// for the remaining body to decide connection reuse). Declaring
		// Connection: close forces an immediate flush, mirroring the Node
		// rejectOversizedWithStatus drain-then-destroy behavior.
		h.logEntry(logstore.Entry{Time: time.Now(), Level: logstore.LevelError, Path: rawPath, Format: string(streamFormat), Status: rejected, Error: rejectionCode(rejected)})
		h.rejectBody(w, r, rejected, rejectionCode(rejected), rejectionMessage(rejected), true)
		return
	}
	if r.Context().Err() != nil {
		return // client disconnected during upload
	}

	summary := SummarizeRequest(body, path, method)
	h.Log.Debug(fmt.Sprintf("%s %s -> REQUEST %s", method, rawPath, summaryDebug(summary)))

	model := ""
	if summary.Model != "" {
		model = summary.Model
		h.Recorder.Start(model)
	}

	// The proxy's spoof owns the Anthropic-* headers; clients supply only
	// Authorization / x-api-key (nothing else passes through).
	// Profile-aware: default is opencode (SPOOF_PROFILE). For /v1/messages
	// (Anthropic) the full spoof set is sent, otherwise only the generic UA.
	isAnthropic := strings.HasPrefix(path, "/v1/messages")
	spoof := auth.HeadersForProfile(h.Cfg.NormalizedSpoofProfile(), isAnthropic)
	upstreamHeaders := make(http.Header)
	for k, v := range spoof {
		upstreamHeaders.Set(k, v)
	}
	upstreamHeaders.Set("Content-Type", "application/json")
	if a := r.Header.Get("Authorization"); a != "" {
		upstreamHeaders.Set("Authorization", a)
	}
	if k := r.Header.Get("x-api-key"); k != "" {
		upstreamHeaders.Set("x-api-key", k)
	}
	if c := h.WAF.Get(); c != "" {
		upstreamHeaders.Set("Cookie", c)
	}
	for _, hdr := range sessionAffinityHeaders {
		if v := r.Header.Get(hdr); v != "" {
			upstreamHeaders.Set(hdr, v)
		}
	}

	body = InjectPrompt(body, path, h.Cfg.InjectSystemPrompt)
	body = SanitizeChatBody(body, path, h.Cfg.MaxChatToolOutputBytes)
	body = SanitizeResponsesBody(body, path, h.Cfg.NormalizedThinkingMode())
	body = EnsureStreamUsage(body, path)

	shape := ShapeAndFixReasoning(body, path)
	h.Log.Info(fmt.Sprintf("REQ SHAPE %s", shape))

	if h.Cfg.NormalizedThinkingMode() == "off" && strings.HasPrefix(path, "/v1/chat/completions") && strings.Contains(strings.ToLower(model), "deepseek") {
		body = AddThinkingDisabled(body)
	}

	if !h.isBreakerDisabled() && h.Breaker.IsOpen() {
		h.Log.Info(fmt.Sprintf("%s %s -> REJECTED (circuit open)", method, rawPath))
		h.logEntry(logstore.Entry{Time: time.Now(), Level: logstore.LevelError, Path: rawPath, Model: model, Format: string(streamFormat), Status: http.StatusServiceUnavailable, ReqBytes: len(body), Error: "circuit_open"})
		h.respondJSON(w, http.StatusServiceUnavailable, errorBody("circuit_open", "Upstream circuit breaker open, retry later"))
		return
	}

	h.Active.Add(1)
	defer h.Active.Add(-1)

	h.doRequest(w, r, body, path, streamFormat, summary, upstreamHeaders, model, reqStart)
}

// StreamFormatForPath selects the SSE terminal format for a proxied path:
// StreamOpenAI for the OpenAI-style completion routes, StreamAnthropic for
// everything else. /v1/responses/compact shares the /v1/responses prefix.
func StreamFormatForPath(path string) StreamFormat {
	if strings.HasPrefix(path, "/v1/chat/completions") ||
		strings.HasPrefix(path, "/v1/completions") ||
		strings.HasPrefix(path, "/v1/responses") {
		return StreamOpenAI
	}
	return StreamAnthropic
}

func rejectionCode(status int) string {
	if status == http.StatusRequestTimeout {
		return "request_timeout"
	}
	return "payload_too_large"
}

func rejectionMessage(status int) string {
	if status == http.StatusRequestTimeout {
		return "Request body upload timed out"
	}
	return "Request body exceeds 20MB limit"
}

// readBody buffers the request body up to MaxBodySize, enforcing the body
// upload deadline. The deadline is applied via the response controller's read
// deadline rather than a watchdog goroutine: Go's net/http holds the request
// body's internal mutex across every r.Body.Read, so a concurrent reader
// blocked on a stalled upload would deadlock both r.Body.Close() and the
// server's own response-header flush (they take the same mutex) and the 408
// would never reach the client. A synchronous read with a deadline avoids the
// goroutine entirely. It returns (data, 0) on success, (nil, status) when the
// request was rejected with 413 or 408. On client disconnect it returns
// (nil, 0) and the caller must not respond.
//
// The read deadline is deliberately NOT cleared on the rejection paths:
// rejectBody drains and closes the body afterwards, and Go's request-body
// Close internally drains up to 256KB, on a stalled upload that drain would
// block the handler forever unless the (now-expired) read deadline makes the
// socket reads fail fast. rejectBody clears the deadline once the body is
// handled.
func (h *Handler) readBody(r *http.Request, w http.ResponseWriter) ([]byte, int) {
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(h.Cfg.BodyUploadTimeout()))

	data, err := io.ReadAll(io.LimitReader(r.Body, MaxBodySize+1))
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return nil, http.StatusRequestTimeout
		}
		_ = rc.SetReadDeadline(time.Time{}) // disconnect: no drain will follow
		return nil, 0                       // client body error (disconnect); nothing to respond
	}
	if len(data) > MaxBodySize {
		return nil, http.StatusRequestEntityTooLarge
	}
	_ = rc.SetReadDeadline(time.Time{}) // body fully read; clear the deadline
	return data, 0
}

// rejectBody writes a rejection response and then, when drain is true, drains
// a bounded amount of the still-arriving upload so the client can finish
// reading the response over a live connection (never buffer, never forward the
// oversized body). The response declares Connection: close so Go's http server
// flushes it immediately even though the request body was never fully consumed
// (without it, a keep-alive server holds the response waiting for the rest of
// the body).
func (h *Handler) rejectBody(w http.ResponseWriter, r *http.Request, status int, code, message string, drain bool) {
	w.Header().Set("Connection", "close")
	h.respondJSON(w, status, errorBody(code, message))
	if drain {
		_, _ = io.CopyN(io.Discard, r.Body, 1<<20)
	}
	_ = r.Body.Close()
	// The read deadline set by readBody stays active through the drain and
	// Close above (a stalled upload would otherwise block the 256KB drain
	// inside request-body Close forever). Clear it now that the body is
	// handled.
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
}

// respondJSON sends JSON with the CORS allow header, mirroring utils.mjs respondJson.
func (h *Handler) respondJSON(w http.ResponseWriter, status int, data any) error {
	b, _ := json.Marshal(data)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(status)
	_, err := w.Write(b)
	return err
}

// Keep the original upstream failure even if sending its explanation fails.
// Timestamp the entry only once the JSON write or SSE flush has returned.
func (h *Handler) sendUpstreamError(w http.ResponseWriter, r *http.Request, wroteHead bool, entry logstore.Entry, code, message string) {
	var err error
	if wroteHead {
		if entry.Error == "upstream_response_error" {
			code = entry.Error
		}
		err = writeSSEErrorTail(w, StreamFormat(entry.Format), code)
	} else {
		err = h.respondJSON(w, entry.Status, errorBody(code, message))
	}
	h.logErrorDelivery(r, entry, err)
}

// An upstream failure and a failed downstream write belong to one request.
func (h *Handler) logErrorDelivery(r *http.Request, entry logstore.Entry, err error) {
	entry.ErrorDeliveryFailed = err != nil
	entry.Time = time.Now()
	entry.Level = logstore.LevelError
	entry.Path = r.URL.RequestURI()
	h.logRequestEntry(r.Context(), entry)
}

func errorBody(code, message string) map[string]any {
	return map[string]any{"error": map[string]any{"code": code, "message": message, "type": "proxy_error"}}
}

// summaryDebug formats the request summary for debug logging.
func summaryDebug(s RequestSummary) string {
	b, _ := json.Marshal(map[string]any{
		"method": s.Method, "path": s.Path, "bodyBytes": s.BodyBytes, "parseOk": s.ParseOK,
		"model": nullIfEmpty(s.Model), "stream": s.Stream,
		"maxTokens": nullIfNil(s.MaxTokens), "messageCount": nullIfNil(s.MessageCount),
	})
	return string(b)
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullIfNil[T any](v *T) any {
	if v == nil {
		return nil
	}
	return *v
}

// sleepCtx sleeps for d or returns early if the context is cancelled.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

type retryScheduleResult uint8

const (
	retryScheduleNone retryScheduleResult = iota
	retryScheduleCanceled
	retryScheduleDenied
	retryScheduleReady
)

// scheduleRetry is the only place that waits before a second upstream call.
// Legacy mode keeps the old delay and eligibility decisions. Bounded mode
// applies request-wide limits and records a fixed denial reason when a
// candidate cannot be dispatched.
func (h *Handler) scheduleRetry(ctx context.Context, metrics *requestMetrics, delayAttempt int, retryAfter http.Header, committed bool, prepare func()) retryScheduleResult {
	if h.Cfg.NormalizedRetryPolicy() != "bounded" {
		if prepare != nil {
			prepare()
		}
		if !sleepCtx(ctx, RetryDelay(delayAttempt, h.Cfg.RetryDelayMs)) {
			return retryScheduleCanceled
		}
		return retryScheduleReady
	}
	if ctx.Err() != nil {
		return retryScheduleCanceled
	}

	deadline, _ := ctx.Deadline()
	now := metrics.currentTime()
	decision := DecideBoundedRetry(BoundedRetryInput{
		Now: now, StartedAt: metrics.start,
		CallsStarted: metrics.attempts, MaxRetries: h.Cfg.MaxRetries,
		Budget: h.Cfg.RetryBudget(), BaseDelay: h.Cfg.RetryDelay(), MaxDelay: h.Cfg.RetryMaxDelay(),
		RetryAfter: retryAfter.Values("Retry-After"), ClientDeadline: deadline,
		Eligible: true, Committed: committed,
	})
	if !decision.Retry {
		metrics.retryDenied = string(decision.DeniedReason)
		return retryScheduleDenied
	}
	if ctx.Err() != nil {
		return retryScheduleCanceled
	}
	if prepare != nil {
		prepare()
	}
	if committed {
		metrics.retryDenied = string(RetryDeniedCommitted)
		return retryScheduleDenied
	}
	// Preparation (for example WAF warmup) may consume much of the budget.
	now = metrics.currentTime()
	if denied := checkRetryWait(now, metrics.start, h.Cfg.RetryBudget(), deadline, decision.Delay); denied != "" {
		metrics.retryDenied = string(denied)
		return retryScheduleDenied
	}
	if decision.Delay > 0 {
		if !sleepCtx(ctx, decision.Delay) {
			return retryScheduleCanceled
		}
	} else if ctx.Err() != nil {
		return retryScheduleCanceled
	}
	if ctx.Err() != nil {
		return retryScheduleCanceled
	}
	now = metrics.currentTime()
	if denied := CheckBoundedRetryDispatch(now, metrics.start, h.Cfg.RetryBudget(), deadline); denied != "" {
		metrics.retryDenied = string(denied)
		return retryScheduleDenied
	}
	return retryScheduleReady
}

func checkRetryWait(now, startedAt time.Time, budget time.Duration, deadline time.Time, delay time.Duration) RetryDenial {
	remaining := remainingRetryBudget(now, startedAt, budget)
	if remaining <= 0 || delay >= remaining {
		return RetryDeniedElapsedLimit
	}
	if !deadline.IsZero() && delay >= deadline.Sub(now) {
		return RetryDeniedClientDeadline
	}
	return ""
}

// minResponsesTimeout ensures /v1/responses requests wait at least 150s for
// initial headers so deep reasoning passes on large contexts are not killed
// at 30s (unless a very small explicit timeout < 10s was set for tests).
const minResponsesTimeout = 150 * time.Second

func (h *Handler) responseTimeout(path string, bodyLen int) time.Duration {
	t := ResponseTimeout(bodyLen, h.Cfg.ResponseTimeoutMs)
	if isResponsesPath(path) && h.Cfg.ResponseTimeoutMs >= 10000 && t < minResponsesTimeout {
		return minResponsesTimeout
	}
	return t
}

const reasoningSlowThresholdMs int64 = 240000 // 240s / 4m for /v1/responses or reasoning > 0

func (h *Handler) slowThresholdMs(path string, reasoningTokens int) int64 {
	return h.slowThresholdFor(path, reasoningTokens, false)
}

func (h *Handler) slowThresholdFor(path string, reasoningTokens int, sawReasoning bool) int64 {
	base := h.Cfg.SlowResponse().Milliseconds()
	if (isResponsesPath(path) || reasoningTokens > 0 || sawReasoning) && h.Cfg.SlowResponseMs >= 10000 && base < reasoningSlowThresholdMs {
		return reasoningSlowThresholdMs
	}
	return base
}

func (h *Handler) logClientCanceled(method, rawPath string, start time.Time) {
	h.Log.Info(fmt.Sprintf("%s %s <- CLIENT CANCELED (elapsed=%dms)", method, rawPath, time.Since(start).Milliseconds()))
}

func (h *Handler) closeIdleConnections() {
	if h.Client != nil && h.Client.Transport != nil {
		if closer, ok := h.Client.Transport.(interface{ CloseIdleConnections() }); ok {
			closer.CloseIdleConnections()
		}
	}
}

func writeSSEErrorTail(w http.ResponseWriter, format StreamFormat, reason string) error {
	if _, err := io.WriteString(w, SSEErrorFrame(format, reason)); err != nil {
		return err
	}
	if _, err := io.WriteString(w, AbnormalFinish(format)); err != nil {
		return err
	}
	return http.NewResponseController(w).Flush()
}

// deferredHeadWriter delays writing HTTP status/headers to w until the first
// body write so a zero-output /v1/responses stream drop can retry seamlessly.
type deferredHeadWriter struct {
	w        http.ResponseWriter
	status   int
	headers  http.Header
	headSent bool
}

func (d *deferredHeadWriter) Header() http.Header {
	if !d.headSent {
		return d.headers
	}
	return d.w.Header()
}

func (d *deferredHeadWriter) WriteHeader(code int) {
	if d.headSent {
		return
	}
	d.status = code
	d.flushHead()
}

func (d *deferredHeadWriter) flushHead() {
	if d.headSent {
		return
	}
	d.headSent = true
	for k, vv := range d.headers {
		for _, v := range vv {
			d.w.Header().Add(k, v)
		}
	}
	d.w.WriteHeader(d.status)
}

func (d *deferredHeadWriter) Write(p []byte) (int, error) {
	d.flushHead()
	return d.w.Write(p)
}

func (d *deferredHeadWriter) Flush() {
	_ = d.FlushError()
}

func (d *deferredHeadWriter) FlushError() error {
	if d.headSent {
		return http.NewResponseController(d.w).Flush()
	}
	return nil
}

func (d *deferredHeadWriter) Unwrap() http.ResponseWriter {
	return d.w
}

// doRequest runs the retry loop (handler.mjs l.167-440). Each iteration either
// produces a terminal client response and returns, or continues with the next
// attempt.
func (h *Handler) doRequest(w http.ResponseWriter, r *http.Request, body []byte, path string, streamFormat StreamFormat, summary RequestSummary, headers http.Header, model string, reqStart time.Time) {
	rawPath := r.URL.RequestURI()
	method := r.Method
	upstreamURL := h.Cfg.TargetProto + "://" + net.JoinHostPort(h.Cfg.TargetHost, strconv.Itoa(h.Cfg.TargetPort)) + path

	reqCtx, cancelReq := context.WithCancel(r.Context())
	defer cancelReq()

	metrics := &requestMetrics{start: reqStart, generation: isGenerationRequest(method, path), streaming: summary.Stream}
	r = r.WithContext(context.WithValue(r.Context(), metricsContextKey{}, metrics))
	defer func() {
		if metrics.attempts > 0 && !metrics.logged && r.Context().Err() != nil {
			h.logRequestEntry(r.Context(), logstore.Entry{Path: rawPath, Model: model, Format: string(streamFormat), Error: "client_disconnected"})
		}
	}()
	fallbackAttempt := 0
	streamRetried := false
	wroteHead := false
	var resp *http.Response
	var timedOut bool
	var err error
	// Dispatch while the previous result is still available to its caller.
	// A late denial must leave that result and its accounting untouched.
	dispatch := func(reason logstore.RetryReason, candidate []byte) retryScheduleResult {
		h.Log.Debug("preparing upstream request", "attempt", metrics.attempts+1)
		beforeSend := func() retryScheduleResult {
			if reqCtx.Err() != nil {
				return retryScheduleCanceled
			}
			if metrics.attempts > 0 {
				if wroteHead {
					metrics.retryDenied = string(RetryDeniedCommitted)
					return retryScheduleDenied
				}
				if h.Cfg.NormalizedRetryPolicy() == "bounded" {
					deadline, _ := reqCtx.Deadline()
					if denied := CheckBoundedRetryDispatch(metrics.currentTime(), reqStart, h.Cfg.RetryBudget(), deadline); denied != "" {
						metrics.retryDenied = string(denied)
						return retryScheduleDenied
					}
				}
				metrics.retries[reason]++
			}
			metrics.attempts++
			return retryScheduleReady
		}
		next, timeout, failure, result := h.roundTrip(reqCtx, method, upstreamURL, headers.Clone(), candidate, h.responseTimeout(path, len(candidate)), beforeSend)
		if result == retryScheduleReady {
			resp, timedOut, err, body = next, timeout, failure, candidate
		}
		return result
	}
	if dispatch(logstore.RetryUnknown, body) != retryScheduleReady {
		return
	}
	for attempt := 0; ; attempt++ {
		if err != nil {
			transportEligible, transportLimitExceeded := h.transportRetryEligibility(path, attempt, err, timedOut)
			if transportLimitExceeded && h.Cfg.NormalizedRetryPolicy() == "bounded" {
				metrics.retryDenied = string(RetryDeniedAttemptLimit)
			}
			if transportEligible {
				transportMsg := transportMessage(err)
				if timedOut {
					transportMsg = "timeout"
				}
				isSocketDrop := IsSocketDropError(transportMsg) || IsSocketDropError(err.Error())
				var prepare func()
				if isSocketDrop {
					prepare = h.closeIdleConnections
				}
				scheduled := h.scheduleRetry(reqCtx, metrics, attempt, nil, wroteHead, prepare)
				if scheduled == retryScheduleReady {
					scheduled = dispatch(logstore.RetryTransport, body)
				}
				switch scheduled {
				case retryScheduleReady:
					continue
				case retryScheduleCanceled:
					h.logClientCanceled(method, rawPath, reqStart)
					return
				}
			}
			h.handleTransportError(w, r, path, model, attempt, err, timedOut, streamFormat, reqStart, wroteHead, len(body))
			return // terminal transport error response written
		}

		// Response received: capture any rotated WAF cookies immediately
		// (handler.mjs captureWafCookies on every response).
		h.WAF.Capture(resp)
		status := resp.StatusCode
		respStart := time.Now()

		// WAF 403/405 on the first attempt → re-warmup and retry once.
		if (status == http.StatusForbidden || status == http.StatusMethodNotAllowed) && attempt == 0 {
			retryResult := h.handleWafResponse(w, r, resp, model, headers, reqCtx, status, respStart, streamFormat, reqStart, wroteHead, len(body), attempt+1, metrics, attempt, func() retryScheduleResult { return dispatch(logstore.RetryGateway, body) })
			if retryResult == retryScheduleReady {
				continue
			}
			if retryResult == retryScheduleCanceled {
				h.logClientCanceled(method, rawPath, reqStart)
			}
			return // forwarded the response or the client disconnected
		}

		// Deterministic non-outage rejections are client/account-side, not an
		// upstream outage: content-filter responses (5xx sensitive_words, 400
		// content-blocked) and account-side responses (402 quota, 503
		// no-channel). Never retry, never mark model health, breaker
		// neither-fails-nor-succeeds (mirror the 4xx accounting below) so the
		// caller (9Router) handles fallback. The body is buffered and restored
		// so forwardNon200 passes the status + body through intact and stats
		// still record. ResponseHasEmptyOutput only fires on 200, so an exempt
		// hit leaves zero health marks by construction.
		noPenalty := false
		inspectionIncomplete := false
		var respRaw []byte
		if (status >= 500 && status <= 599) || status == http.StatusPaymentRequired || status == http.StatusBadRequest {
			raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamErrorBytes+1))
			if readErr != nil {
				// A one-shot read failure may be followed by EOF. Surface it
				// immediately through the same path as forwardNon200.
				_ = resp.Body.Close()
				h.forwardReadError(w, r, model, streamFormat, reqStart, wroteHead, len(body), attempt+1, readErr)
				return
			}
			if len(raw) <= maxUpstreamErrorBytes {
				respRaw = raw
				if IsContentFilterRejection(status, raw) || IsAccountSideRejection(status, raw) {
					noPenalty = true
				}
			} else {
				inspectionIncomplete = true
			}
			resp.Body = struct {
				io.Reader
				io.Closer
			}{io.MultiReader(bytes.NewReader(raw), resp.Body), resp.Body}
		}

		passback := status == http.StatusBadRequest && !noPenalty && bytes.Contains(respRaw, []byte("must be passed back")) && strings.HasPrefix(path, "/v1/chat/completions")
		if passback {
			noPenalty = true
			h.dumpPassedBack400(body, respRaw, attempt+1, path)
		}

		fallback := passback &&
			(fallbackAttempt == 0 || (fallbackAttempt == 1 && h.Cfg.NormalizedThinkingMode() != "on"))
		retry5xx := !noPenalty && !inspectionIncomplete && IsRetryable(status, "", h.Cfg.RetryOn5xx) &&
			(h.Cfg.NormalizedRetryPolicy() == "bounded" || attempt < h.Cfg.MaxRetries)
		if fallback || retry5xx {
			// Complete inspection already consumed the body. Keep the bounded
			// bytes available for passthrough even if dispatch is declined.
			_ = resp.Body.Close()
			resp.Body = io.NopCloser(bytes.NewReader(respRaw))
			scheduled := h.scheduleRetry(reqCtx, metrics, attempt, resp.Header, wroteHead, nil)
			if scheduled == retryScheduleReady {
				candidate, reason := body, logstore.RetryUpstream
				if fallback {
					reason = logstore.RetryFallback
					if fallbackAttempt == 1 {
						h.Log.Debug("REASONING FALLBACK: retrying with thinking disabled")
						candidate = AddThinkingDisabled(body)
					} else {
						h.Log.Debug("REASONING FALLBACK: retry as-is")
					}
				}
				scheduled = dispatch(reason, candidate)
				if scheduled == retryScheduleReady {
					if fallback {
						fallbackAttempt++
					}
					continue
				}
			}
			if scheduled == retryScheduleCanceled {
				h.logClientCanceled(method, rawPath, reqStart)
				return
			}
		}

		// Immediately remove rate-limited models so 9Router falls back.
		if status == http.StatusTooManyRequests {
			h.Health.MarkExhausted(model)
		}
		if status >= 500 && !noPenalty && !inspectionIncomplete {
			h.Health.MarkFailed(model, status)
		}

		// Circuit accounting for a *final* upstream response: 5xx → failure,
		// 429 and 4xx do not affect the circuit. A 200 resets it after body completion.
		// Content-filter and account-side rejections → neither (deterministic,
		// handled by the caller).
		if status >= 500 && !noPenalty && !inspectionIncomplete && !h.isBreakerDisabled() {
			h.Breaker.RecordFailure()
		} else if status < 400 && status != http.StatusOK && !h.isBreakerDisabled() {
			h.Breaker.RecordSuccess()
		}

		filtered := FilterHeaders(resp.Header)
		// SSE detection: trust the upstream Content-Type first; fall back to
		// the request intent ("stream": true).
		mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		isJSON := mediaType == "application/json" || strings.HasSuffix(mediaType, "+json")
		isSSE := mediaType == "text/event-stream" || (!isJSON && status == http.StatusOK && summary.Stream)
		metrics.streaming = isSSE
		if isSSE {
			if status == http.StatusOK {
				filtered.Del("Content-Length")
			}
			filtered.Set("X-Accel-Buffering", "no")
			filtered.Set("Cache-Control", "no-cache")
			filtered.Set("Connection", "keep-alive")
			filtered.Set("Pragma", "no-cache")
			filtered.Set("Expires", "0")
		}

		if status != http.StatusOK {
			h.forwardNon200(w, r, resp, model, status, filtered, respStart, streamFormat, reqStart, wroteHead, len(body), attempt+1)
			return
		}

		h.rememberOKBody(body)

		// 200 response: stream via PumpSSE for SSE, plain copy otherwise.
		h.Log.Debug(fmt.Sprintf("%s %s <- upstream headers after %dms, status 200, SSE=%v",
			method, rawPath, respStart.Sub(reqStart).Milliseconds(), isSSE))
		if isSSE {
			if isResponsesPath(path) && !streamRetried && !wroteHead {
				dw := &deferredHeadWriter{w: w, status: http.StatusOK, headers: filtered}
				retryDeniedBeforePump := ""
				retryOnZeroOutput := true
				if h.Cfg.NormalizedRetryPolicy() == "bounded" && metrics.attempts-1 >= h.Cfg.MaxRetries {
					retryOnZeroOutput = false
					retryDeniedBeforePump = string(RetryDeniedAttemptLimit)
				}
				shouldRetry, streamResult := h.streamSSE(dw, r, resp, path, model, streamFormat, reqCtx, retryOnZeroOutput, retryDeniedBeforePump, reqStart, len(body), attempt+1)
				wroteHead = dw.headSent
				if shouldRetry {
					scheduled := h.scheduleRetry(reqCtx, metrics, attempt, nil, wroteHead, h.closeIdleConnections)
					if scheduled == retryScheduleReady {
						scheduled = dispatch(logstore.RetryStream, body)
					}
					if scheduled == retryScheduleReady {
						streamRetried = true
						continue
					}
					if scheduled == retryScheduleCanceled {
						h.logClientCanceled(method, rawPath, reqStart)
						return
					}
					streamResult.CanRetry = false
					if streamResult.Error == "" {
						streamResult.Error = "empty_stream"
					}
					streamResult.StatusCode = http.StatusBadGateway
					err := writeRetryDeniedStream(dw, path, streamFormat, streamResult.Error)
					streamResult.terminalWriteFailed = err != nil
					h.recordBodyOutcome(r.Context(), rawPath, path, model, streamFormat, len(body), attempt+1, streamResult)
					if err != nil {
						panic(http.ErrAbortHandler)
					}
					return
				}
				return
			}
			if !wroteHead {
				h.writeHead(w, http.StatusOK, filtered)
				wroteHead = true
			}
			h.streamSSE(w, r, resp, path, model, streamFormat, reqCtx, false, "", reqStart, len(body), attempt+1)
		} else {
			if !wroteHead {
				h.writeHead(w, http.StatusOK, filtered)
				wroteHead = true
			}
			h.copyBody(w, r, resp, path, model, streamFormat, reqStart, len(body), attempt+1, isJSON)
		}
		return
	}
}

type cancelOnCloseBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelOnCloseBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// roundTrip performs one upstream request with an adaptive header-wait
// deadline. The timer is stopped once the response headers arrive so the
// deadline never applies to the streaming body. Returns timedOut=true when the
// adaptive deadline (or a transport DeadlineExceeded) fired, the caller must
// treat it as a timeout, never stream the body.
func (h *Handler) roundTrip(ctx context.Context, method, url string, headers http.Header, body []byte, adaptiveTimeout time.Duration, beforeSend func() retryScheduleResult) (*http.Response, bool, error, retryScheduleResult) {
	var timedOut atomic.Bool
	var received atomic.Bool
	attemptCtx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(adaptiveTimeout, func() {
		if received.Load() {
			return // headers already arrived; the deadline no longer applies
		}
		timedOut.Store(true)
		cancel()
	})

	req, err := http.NewRequestWithContext(attemptCtx, method, url, bytes.NewReader(body))
	if err != nil {
		timer.Stop()
		cancel()
		return nil, false, err, retryScheduleReady
	}
	req.ContentLength = int64(len(body))
	req.Header = headers

	client := h.Client
	if h.Cfg.NormalizedRetryPolicy() == "bounded" {
		local := *client
		local.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		client = &local
	}
	if result := beforeSend(); result != retryScheduleReady {
		timer.Stop()
		cancel()
		return nil, false, nil, result
	}
	resp, err := client.Do(req)
	received.Store(true)
	timer.Stop() // headers arrived (or attempt failed): deadline no longer applies
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			timedOut.Store(true)
		}
		cancel()
		return resp, timedOut.Load(), err, retryScheduleReady
	}
	if timedOut.Load() {
		// The deadline fired in the instant between headers arriving and the
		// received flag being set; the response body is already dead. Surface
		// it as a timeout instead of streaming a broken body.
		_ = resp.Body.Close()
		cancel()
		return nil, true, context.DeadlineExceeded, retryScheduleReady
	}
	resp.Body = &cancelOnCloseBody{ReadCloser: resp.Body, cancel: cancel}
	return resp, false, nil, retryScheduleReady
}

// transportRetryEligibility applies the existing transport keyword and
// /v1/responses-specific retry ceilings before the shared bounded policy.
func (h *Handler) transportRetryEligibility(path string, attempt int, err error, timedOut bool) (eligible, limitExceeded bool) {
	msg := transportMessage(err)
	if timedOut {
		msg = "timeout"
	}
	isSocketDrop := IsSocketDropError(msg) || (err != nil && IsSocketDropError(err.Error()))
	if !(IsRetryable(0, msg, h.Cfg.RetryOn5xx) || isSocketDrop) {
		return false, false
	}
	maxRetries := h.Cfg.MaxRetries
	if isResponsesPath(path) && (timedOut || isSocketDrop) && maxRetries > 1 {
		maxRetries = 1
		if h.Cfg.NormalizedRetryPolicy() == "bounded" && attempt >= maxRetries {
			return false, true
		}
	}
	if h.Cfg.NormalizedRetryPolicy() == "bounded" {
		return true, false // The shared request cap is checked by scheduleRetry.
	}
	return attempt < maxRetries, false
}

// handleTransportError accounts and writes the terminal response after a
// transport retry is ineligible, denied, or canceled.
func (h *Handler) handleTransportError(w http.ResponseWriter, r *http.Request, path, model string, attempt int, err error, timedOut bool, streamFormat StreamFormat, reqStart time.Time, wroteHead bool, reqBytes int) {
	rawPath := r.URL.RequestURI()
	method := r.Method
	msg := transportMessage(err)
	if timedOut {
		msg = "timeout"
	}

	// Client disconnected while waiting for a response: log cancellation cleanly,
	// no breaker/health accounting, nothing to respond to.
	if r.Context().Err() != nil {
		h.logClientCanceled(method, rawPath, reqStart)
		return
	}

	if !h.isBreakerDisabled() {
		h.Breaker.RecordFailure()
	}
	h.Health.MarkFailed(model, 503)
	h.Log.Info(fmt.Sprintf("%s %s -> ERROR: %s (final)", method, rawPath, msg))

	var status int
	var code, message string
	if timedOut {
		status, code, message = http.StatusGatewayTimeout, "timeout", "Upstream request timed out"
	} else {
		status, code, message = http.StatusBadGateway, "proxy_error", msg
	}
	// Node's handleError records the result without a durationMs (defaults 0).
	h.Recorder.Result(model, models.ResultArgs{StatusCode: status, Error: msg})
	h.sendUpstreamError(w, r, wroteHead, logstore.Entry{
		Model: model, Format: string(streamFormat), Status: status, ReqBytes: reqBytes, Attempts: attempt + 1, Error: msg,
	}, code, message)
}

// transportMessage maps a Go transport error to the Node-style message the
// isRetryable keyword scan understands. Node surfaces connection teardown as
// "socket hang up" / "ECONNRESET" etc.; Go surfaces io.EOF / net.OpError
// wrapping syscall codes, so we translate the common shapes.
func transportMessage(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "socket hang up"
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		// Node's e.message for these syscall-level failures is the literal
		// code ("ECONNRESET" / "ETIMEDOUT" / "ENETUNREACH"), a retryable
		// keyword. Go's OpError.Error() renders "connection reset by peer"
		// etc., which the keyword scan would miss, so map back to the code.
		switch {
		case errors.Is(opErr.Err, syscall.ECONNRESET):
			return "ECONNRESET"
		case errors.Is(opErr.Err, syscall.ETIMEDOUT):
			return "ETIMEDOUT"
		case errors.Is(opErr.Err, syscall.ENETUNREACH):
			return "ENETUNREACH"
		}
	}
	return err.Error()
}

// handleWafResponse handles a 403/405 on attempt 0: it reads the full body,
// marks the model degraded on empty output, and either schedules one retry
// after warmup or forwards the response as-is.
func (h *Handler) handleWafResponse(w http.ResponseWriter, r *http.Request, resp *http.Response, model string, headers http.Header, ctx context.Context, status int, respStart time.Time, streamFormat StreamFormat, reqStart time.Time, wroteHead bool, reqBytes, attempts int, metrics *requestMetrics, delayAttempt int, dispatch func() retryScheduleResult) retryScheduleResult {
	rawPath := r.URL.RequestURI()
	method := r.Method
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamErrorBytes+1))
	if readErr == nil && len(raw) > maxUpstreamErrorBytes {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(raw), resp.Body), resp.Body}
		h.forwardNon200(w, r, resp, model, status, FilterHeaders(resp.Header), respStart, streamFormat, reqStart, wroteHead, reqBytes, attempts)
		return retryScheduleNone
	}
	_ = resp.Body.Close()
	if readErr != nil {
		if r.Context().Err() != nil {
			h.logClientCanceled(method, rawPath, reqStart)
			return retryScheduleCanceled
		}
		// Upstream died mid-body; treat like a transport failure of this attempt.
		if !h.isBreakerDisabled() {
			h.Breaker.RecordFailure()
		}
		h.Log.Info(fmt.Sprintf("%s %s -> ERROR: %s (final)", method, rawPath, readErr))
		h.Recorder.Result(model, models.ResultArgs{StatusCode: http.StatusBadGateway, Error: "upstream_response_error"})
		h.sendUpstreamError(w, r, wroteHead, logstore.Entry{
			Model: model, Format: string(streamFormat), Status: http.StatusBadGateway,
			ReqBytes: reqBytes, Attempts: attempts, Error: "upstream_response_error",
		}, "proxy_error", readErr.Error())
		return retryScheduleNone
	}

	emptyOutput := ResponseHasEmptyOutput(status, raw)
	if emptyOutput {
		h.Health.MarkDegraded(model, "empty_output")
	}
	isWAF := IsWafBlock(status, raw)
	if isWAF {
		h.Log.Debug("gateway recovery eligible", "status", status)
		scheduled := h.scheduleRetry(ctx, metrics, delayAttempt, resp.Header, wroteHead, func() {
			h.WAF.Warmup(ctx)
			if c := h.WAF.Get(); c != "" {
				headers.Set("Cookie", c)
			}
		})
		if scheduled == retryScheduleReady {
			scheduled = dispatch()
			if scheduled == retryScheduleReady {
				return retryScheduleReady
			}
		}
		if scheduled == retryScheduleCanceled {
			return retryScheduleCanceled
		}
		h.Log.Info("WAF retry declined", "reason", metrics.retryDenied)
	}
	// Forward ordinary rejections and declined retries alike.
	h.Log.Info(fmt.Sprintf("%s %s <- %d (%db)", method, rawPath, status, len(raw)))
	h.Log.Info(fmt.Sprintf("RESPONSE BODY: %s", RedactSensitive(Truncate(string(raw), 1000))))
	dur := time.Since(respStart).Milliseconds()
	h.Recorder.Result(model, models.ResultArgs{
		StatusCode: status, DurationMs: dur,
		Error: "http_" + strconv.Itoa(status), EmptyOutput: emptyOutput,
	})
	// 4xx is "neither" for the circuit breaker (see the accounting comment
	// in doRequest): a non-WAF 403/405 is a client-side rejection, not an
	// upstream outage. Recording it as a failure would let an expired API
	// key (403s) trip the circuit and 503 all traffic for 60s+.
	var writeErr error
	if wroteHead {
		writeErr = writeSSEErrorTail(w, streamFormat, "http_"+strconv.Itoa(status))
	} else {
		writeErr = h.writeFull(w, status, FilterHeaders(resp.Header), raw)
	}
	h.logErrorDelivery(r, logstore.Entry{
		Model: model, Format: string(streamFormat), Status: status, ReqBytes: reqBytes,
		Attempts: attempts, Error: "http_" + strconv.Itoa(status),
	}, writeErr)
	return retryScheduleNone
}

// forwardNon200 buffers a non-200 upstream body and forwards it to the client
// with filtered headers (handler.mjs l.294-322).
const maxUpstreamErrorBytes = 1 << 20

func (h *Handler) forwardReadError(w http.ResponseWriter, r *http.Request, model string, streamFormat StreamFormat, reqStart time.Time, wroteHead bool, reqBytes, attempts int, readErr error) {
	rawPath, method := r.URL.RequestURI(), r.Method

	if r.Context().Err() != nil {
		h.logClientCanceled(method, rawPath, reqStart)
		return
	}
	// Upstream died mid-body: surface as a 502 with an error body.
	// Without this, Go's ResponseWriter emits a silent 200 empty body
	// because no header was ever written, and the caller (9Router)
	// interprets it as a successful but empty completion.
	h.Log.Info(fmt.Sprintf("%s %s -> ERROR: %s (final)", method, rawPath, readErr))
	h.Recorder.Result(model, models.ResultArgs{StatusCode: http.StatusBadGateway, Error: "upstream_response_error"})
	h.sendUpstreamError(w, r, wroteHead, logstore.Entry{
		Model: model, Format: string(streamFormat), Status: http.StatusBadGateway,
		ReqBytes: reqBytes, Attempts: attempts, Error: "upstream_response_error",
	}, "upstream_response_error", readErr.Error())
	return
}
func (h *Handler) forwardNon200(w http.ResponseWriter, r *http.Request, resp *http.Response, model string, status int, filtered http.Header, respStart time.Time, streamFormat StreamFormat, reqStart time.Time, wroteHead bool, reqBytes, attempts int) {
	rawPath := r.URL.RequestURI()
	method := r.Method
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamErrorBytes+1))
	if readErr != nil {
		h.forwardReadError(w, r, model, streamFormat, reqStart, wroteHead, reqBytes, attempts, readErr)
		return
	}
	oversized := len(raw) > maxUpstreamErrorBytes
	emptyOutput := !oversized && ResponseHasEmptyOutput(status, raw)
	if emptyOutput {
		h.Health.MarkDegraded(model, "empty_output")
	}
	h.Log.Info(fmt.Sprintf("%s %s <- %d (%db)", method, rawPath, status, len(raw)))
	h.Log.Info(fmt.Sprintf("RESPONSE BODY: %s", RedactSensitive(Truncate(string(raw), 1000))))
	dur := time.Since(respStart).Milliseconds()
	h.Recorder.Result(model, models.ResultArgs{
		StatusCode: status, DurationMs: dur,
		Error: "http_" + strconv.Itoa(status), EmptyOutput: emptyOutput,
	})
	entry := logstore.Entry{Model: model, Format: string(streamFormat), Status: status, ReqBytes: reqBytes, Attempts: attempts}
	if status >= 400 {
		entry.Error = "http_" + strconv.Itoa(status)
	} else if status == http.StatusNoContent {
		entry.Error = responseUnverified
	}
	var writeErr error
	if wroteHead {
		writeErr = writeSSEErrorTail(w, streamFormat, "http_"+strconv.Itoa(status))
	} else if oversized {
		h.writeHead(w, status, filtered)
		if dl := h.Cfg.ResponseTimeout(); dl > 0 {
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(dl))
		}
		source := &responseBodyReader{Reader: io.MultiReader(bytes.NewReader(raw), resp.Body)}
		_, writeErr = io.Copy(w, source)
		if source.err != nil {
			entry.Error = "upstream_response_error"
			h.logErrorDelivery(r, entry, nil)
			panic(http.ErrAbortHandler)
		}
	} else {
		writeErr = h.writeFull(w, status, filtered, raw)
	}
	if status >= 400 {
		h.logErrorDelivery(r, entry, writeErr)
	} else {
		entry.Time, entry.Level, entry.Path = time.Now(), logstore.LevelInfo, rawPath
		if writeErr != nil {
			entry.Level, entry.Error = logstore.LevelError, "client_write_failed"
		}
		h.logRequestEntry(r.Context(), entry)
	}
	if oversized && writeErr != nil {
		panic(http.ErrAbortHandler)
	}
}

// streamSSE runs the SSE pump and records the result (handler.mjs l.337-349).
// Returns true when an early zero-output drop on /v1/responses should retry on a fresh TCP connection.
func (h *Handler) streamSSE(w http.ResponseWriter, r *http.Request, resp *http.Response, path, model string, streamFormat StreamFormat, ctx context.Context, retryOnZeroOutput bool, retryDeniedReason string, reqStart time.Time, reqBytes, attempts int) (bool, Result) {
	rawPath := r.URL.RequestURI()
	method := r.Method
	prefix := fmt.Sprintf("%s %s <- ", method, rawPath)
	var logDebug func(string, ...any)
	if h.Log.Enabled(ctx, slog.LevelDebug) {
		logDebug = func(format string, args ...any) { h.Log.Debug(prefix + fmt.Sprintf(format, args...)) }
	}

	res := PumpSSE(ctx, w, resp.Body, Options{
		IsSSE:             true,
		Responses:         isResponsesPath(path),
		Format:            streamFormat,
		ChunkTimeout:      h.Cfg.SSEChunkTimeout(),
		IdleTimeout:       h.Cfg.SSEIdleTimeout(),
		SlowResponse:      h.Cfg.SlowResponse(),
		StripThinkingTags: h.Cfg.StripThinkingTags,
		RetryOnZeroOutput: retryOnZeroOutput,
		RetryDeniedReason: retryDeniedReason,
		OnRetryDenied: func() {
			if dw, ok := w.(*deferredHeadWriter); ok && !dw.headSent {
				dw.status = http.StatusBadGateway
			}
		},
		RequestStart: reqStart,
		Log:          func(msg string) { h.Log.Info(prefix + msg) },
		LogDebug:     logDebug,
	})

	if res.CanRetry {
		h.Log.Debug("stream eligible for early retry")
		return true, res
	}
	if res.RetryDeniedReason != "" {
		if metrics, ok := r.Context().Value(metricsContextKey{}).(*requestMetrics); ok {
			metrics.retryDenied = res.RetryDeniedReason
		}
	}
	h.recordBodyOutcome(r.Context(), rawPath, path, model, streamFormat, reqBytes, attempts, res)
	if res.terminalWriteFailed {
		panic(http.ErrAbortHandler)
	}
	return false, res
}

func writeRetryDeniedStream(w *deferredHeadWriter, path string, format StreamFormat, reason string) error {
	w.status = http.StatusBadGateway
	if isResponsesPath(path) {
		payload, err := json.Marshal(map[string]any{
			"type": "error", "code": "proxy_error", "message": reason,
		})
		if err != nil {
			return err
		}
		if _, err := w.Write(append(append([]byte("event: error\ndata: "), payload...), []byte("\n\n")...)); err != nil {
			return err
		}
		return w.FlushError()
	}
	return writeSSEErrorTail(w, format, reason)
}

// recordBodyOutcome applies the final result of a response whose upstream
// headers carried HTTP 200. The effective status can differ from the wire.
func (h *Handler) recordBodyOutcome(ctx context.Context, rawPath, path, model string, format StreamFormat, reqBytes, attempts int, res Result) {
	clientFailure := res.Error == "client_disconnected" || res.Error == "client_write_failed"
	failed := res.Error != "" || res.StatusCode >= 400 || res.EmptyOutput
	if !clientFailure && res.Error != responseUnverified {
		h.Recorder.Result(model, models.ResultArgs{
			StatusCode: res.StatusCode, DurationMs: res.DurationMs, Chunks: res.Chunks,
			Error: res.Error, EmptyOutput: res.EmptyOutput,
		})
	}
	if res.StatusCode == http.StatusOK && !failed && !h.isBreakerDisabled() {
		h.Breaker.RecordSuccess()
	}

	level := logstore.LevelInfo
	if failed && res.Error != "client_disconnected" {
		level = logstore.LevelError
	}
	h.logRequestEntry(ctx, logstore.Entry{
		Time: time.Now(), Level: level, Path: rawPath, Model: model,
		Format: string(format), Status: res.StatusCode, DurationMs: res.DurationMs,
		TokensIn: res.TokensIn, TokensOut: res.TokensOut,
		CacheRead: res.CacheRead, CacheWrite: res.CacheWrite,
		Reasoning: res.Reasoning, ReqBytes: reqBytes, Attempts: attempts,
		Error: res.Error, FirstOutputMs: res.FirstOutputMs, Interrupted: res.Interrupted,
		ErrorDeliveryFailed: res.terminalWriteFailed,
	})

	// Degrade the model on SSE-timeout / mid-span / empty output (mirror
	// onDegrade in stream.mjs). "empty_sse" arrives via EmptyOutput.
	switch res.Error {
	case "sse_idle_timeout", "upstream_ended_mid_frame", "truncated_stream":
		h.Health.MarkDegraded(model, res.Error)
	}
	if res.EmptyOutput {
		h.Health.MarkDegraded(model, "empty_sse")
	}

	// Slow-response degrade on a clean 200 (stream.mjs end-handler onDegrade).
	if !failed && res.StatusCode == http.StatusOK && res.DurationMs >= h.slowThresholdFor(path, res.Reasoning, res.SawReasoning) {
		h.Health.MarkDegraded(model, fmt.Sprintf("slow_%dms", res.DurationMs))
	}
}

// copyBody copies a non-SSE 200 body to the client and records the result.
func (h *Handler) copyBody(w http.ResponseWriter, r *http.Request, resp *http.Response, path, model string, streamFormat StreamFormat, reqStart time.Time, reqBytes, attempts int, isJSON bool) {
	rawPath := r.URL.RequestURI()
	// Write deadline: a stalled client that stops reading fills its TCP send
	// buffer and io.Copy blocks indefinitely. The deadline ensures the copy
	// fails and the goroutine is released rather than pinning forever.
	if dl := h.Cfg.ResponseTimeout(); dl > 0 {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(dl))
	}
	// Tee the body into a bounded capture so token usage can be parsed from
	// the response; the client still receives every byte.
	capture := &cappedBuffer{max: maxUsageCapture}
	source := &responseBodyReader{Reader: resp.Body}
	copied, copyErr := io.Copy(w, io.TeeReader(source, capture))
	_ = resp.Body.Close()
	if r.Context().Err() != nil {
		h.logClientCanceled(r.Method, rawPath, reqStart)
		return
	}
	dur := time.Since(reqStart).Milliseconds()
	usage, reason := summarizeResponseBody(capture.buf.Bytes(), isResponsesPath(path))
	status := http.StatusOK
	if copyErr != nil {
		reason = "client_write_failed"
		if source.err != nil {
			reason = "upstream_response_error"
		}
	}
	if isJSON && copyErr == nil && copied > maxUsageCapture {
		reason = responseUnverified
	} else if !isJSON && copyErr == nil && reason == "invalid_json_response" {
		reason = ""
	}
	if reason != "" && reason != responseUnverified {
		status = http.StatusBadGateway
	}
	h.recordBodyOutcome(r.Context(), rawPath, path, model, streamFormat, reqBytes, attempts, Result{
		StatusCode: status, DurationMs: dur, Error: reason,
		TokensIn: usage.Input, TokensOut: usage.Output,
		CacheRead: usage.CacheRead, CacheWrite: usage.CacheWrite,
		Reasoning: usage.Reasoning,
	})
	if copyErr != nil {
		h.Log.Info("response copy failed", "path", rawPath, "reason", reason, "error", copyErr)
		panic(http.ErrAbortHandler)
	}
	h.Log.Info(fmt.Sprintf("%s %s <- %d (body copied in %dms%s)", r.Method, rawPath, status, dur,
		formatTokenMetrics(usage.Input, usage.Output, usage.CacheRead, usage.Reasoning)))
}

type responseBodyReader struct {
	io.Reader
	err error
}

func (r *responseBodyReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}

// maxUsageCapture caps how much of a non-SSE response body is buffered for
// token parsing (1 MiB); usage blocks sit at the top of the JSON payload.
const maxUsageCapture = 1 << 20
const responseUnverified = "response_unverified"

// cappedBuffer captures writes into an internal buffer, silently dropping
// bytes beyond max so a TeeReader never errors.
type cappedBuffer struct {
	buf bytes.Buffer
	max int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	room := c.max - c.buf.Len()
	if room > 0 {
		if len(p) > room {
			_, _ = c.buf.Write(p[:room])
		} else {
			_, _ = c.buf.Write(p)
		}
	}
	return len(p), nil
}

func (h *Handler) writeHead(w http.ResponseWriter, status int, headers http.Header) {
	for k, vv := range headers {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(status)
}

func (h *Handler) writeFull(w http.ResponseWriter, status int, headers http.Header, body []byte) error {
	for k, vv := range headers {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(status)
	if len(body) > 0 {
		_, err := w.Write(body)
		return err
	}
	return nil
}

// isBreakerDisabled reports whether the circuit breaker is disabled. It is
// controlled solely by the DISABLE_BREAKER env config; no request header can
// turn the breaker off (a client must not be able to defeat it).
func (h *Handler) isBreakerDisabled() bool {
	return h.Cfg.DisableBreaker
}
