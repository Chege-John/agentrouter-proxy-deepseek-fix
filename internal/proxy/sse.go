package proxy

// SSE streaming pump, ported from src/proxy/stream.mjs (pipeSse). It wires an
// upstream response body into the client http.ResponseWriter while providing
// keepalive pings, an idle/stall watchdog, backpressure, and a synthesized
// terminal SSE sequence on abnormal end.
//
// Concurrency model (keeps every http.ResponseWriter write in ONE goroutine):
//
//   - A single OUTPUT goroutine owns `w`: it consumes frames from a buffered
//     channel (cap 8; a full channel is natural backpressure) and writes +
//     flushes each one. On a terminal `done` frame it injects the protocol
//     error frame and abnormal-finish tail (unless the stream already saw a
//     message_stop / [DONE] marker or the client disconnected) and forwards
//     the Result via resultCh.
//
//   - A READER goroutine drains upBody through a bufio.Reader, applies
//     think-stripping and the OpenAI keepalive-frame filter, classifies SSE
//     frames, and forwards data frames. On clean EOF / read error / stream
//     cancel it emits the `done` frame carrying the computed Result.
//
//   - A KEEPALIVE goroutine (SSE only) emits `:\n\n` liveness frames every
//     interval while the stream is alive.
//
//   - A WATCHDOG goroutine (SSE only) implements the SLOW STREAM log and the
//     idle timeout. It never writes to `w`: on idle it cancels the stream
//     context the reader selects on and closes upBody to unblock any in-flight
//     read.
//
// The synchronous PumpSSE call blocks until the OUTPUT goroutine completes and
// returns the Result; the future handler reads it.
//
// Per-chunk order inside the reader (per the port spec): think-strip, then the
// OpenAI frame filter, then classifier.Analyze, then forward. This differs
// from stream.mjs (which analyzes the raw chunk before stripping) only in the
// EmptyOutput edge cases: content that ends up stripped/dropped before the
// classifier sees it does not count as a data event.
//
// Known deviation: stream.mjs appends a ` (cause: <code>)` suffix when the
// upstream error carries a cause code; Go errors expose no such chain, so the
// UPSTREAM STREAM ERROR log carries the error text only.

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"time"
)

// Defaults (stream.mjs KEEPALIVE_INTERVAL).
const (
	defaultKeepaliveInterval = 10 * time.Second
	watchdogTick             = 250 * time.Millisecond
	readBufferSize           = 32 * 1024
)

// Options configures the stream pump. Zero values fall back to defaults
// (KeepaliveInterval → 10s); nil Log/LogDebug are treated as no-ops.
// SlowResponse is reserved for the handler phase (slow-response degrade) and
// is not used by the pump itself.
type Options struct {
	IsSSE             bool
	Responses         bool
	Format            StreamFormat
	ChunkTimeout      time.Duration
	IdleTimeout       time.Duration
	SlowResponse      time.Duration
	StripThinkingTags bool
	KeepaliveInterval time.Duration // 0 → 10s
	RetryOnZeroOutput bool
	RetryDeniedReason string    // disables replay while preserving a diagnosable terminal result
	OnRetryDenied     func()    // called before the terminal stream event is committed
	RequestStart      time.Time // Start of the client request, including upstream wait and retries.
	now               func() time.Time
	Log               func(msg string)
	LogDebug          func(format string, args ...any)
}

const (
	maxSSEFrameBytes   = 4 << 20
	maxSSEPreludeBytes = 512 << 10
)

// Result is the outcome of a streamed response, mirroring the object pipeSse
// reports via onResult. StatusCode is the effective status (200 on clean end,
// 502/504 on abnormal ends). Error carries the reason for non-200 results.
// EmptyOutput reports whether an SSE stream produced no real data event.
// TokensIn/Out and the cache fields are the token totals seen in the stream.
type Result struct {
	FirstOutputMs       *int64
	Interrupted         bool
	terminalWriteFailed bool
	StatusCode          int
	DurationMs          int64
	Chunks              int
	Error               string
	EmptyOutput         bool
	CanRetry            bool
	RetryDeniedReason   string
	SawReasoning        bool
	TokensIn            int
	TokensOut           int
	CacheRead           int
	CacheWrite          int
	Reasoning           int
}

// frame is a unit of output handed to the single-writer OUTPUT goroutine.
// reason != "" on a done frame marks an abnormal end (and names the protocol
// error frame); client_disconnected is special-cased to skip error/EOM writes.
type frame struct {
	data           []byte
	usefulOutput   bool
	isKeepalive    bool
	done           bool
	reason         string
	sawMessageStop bool
	result         Result
}

// closeTracked wraps upBody so the reader can distinguish "the body was closed
// prematurely" (upstream_closed) from a clean EOF and from genuine read
// errors, mirroring stream.mjs's separate 'end' / 'error' / 'close' events.
type closeTracked struct {
	io.ReadCloser
	closed atomic.Bool
}

func (c *closeTracked) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	return c.ReadCloser.Close()
}

type readRes struct {
	n   int
	err error
}

// PumpSSE streams upBody into w according to Options, blocking until the
// stream ends. It is synchronous and returns the final Result.
func PumpSSE(ctx context.Context, w http.ResponseWriter, upBody io.ReadCloser, o Options) Result {
	classifier := NewFrameClassifier(nil, o.LogDebug)
	now := o.now
	if now == nil {
		now = time.Now
	}
	if o.KeepaliveInterval <= 0 {
		o.KeepaliveInterval = defaultKeepaliveInterval
	}
	if o.Log == nil {
		o.Log = func(string) {}
	}
	if o.LogDebug == nil {
		o.LogDebug = func(string, ...any) {}
	}
	reqStart := o.RequestStart
	if reqStart.IsZero() {
		reqStart = now()
	}

	frameCh := make(chan frame, 8)
	resultCh := make(chan Result, 1)
	stop := make(chan struct{})
	streamDone := make(chan struct{})
	// outDone closes when the OUTPUT goroutine terminates (write failure or
	// stop). Consumers select on it so a dead OUTPUT can never block a send
	// to frameCh forever (the wedge: OUTPUT stuck on w.Write to a stalled
	// client, frameCh full, reader pinned on frameCh <- ).
	outDone := make(chan struct{})

	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	defer close(stop)

	body := &closeTracked{ReadCloser: upBody}
	defer body.Close()
	var (
		lastChunkAt   atomic.Int64
		sawData       atomic.Bool
		sawOutput     atomic.Bool
		idleTriggered atomic.Bool
	)
	lastChunkAt.Store(now().UnixNano())

	durMS := func() int64 { return now().Sub(reqStart).Milliseconds() }

	// finish sends the terminal done frame. Called exactly once per stream.
	// If OUTPUT already died (client write failure), it has delivered its own
	// Result; skip the send instead of blocking on a channel nobody reads.
	finish := func(res Result, reason string, sawMessageStop bool) {
		if reason != "client_disconnected" {
			switch {
			case classifier.terminalError != "":
				res.StatusCode, res.Error, reason = 502, classifier.terminalError, ""
				res.EmptyOutput, res.CanRetry = false, false
			case res.Error == "upstream_ended_mid_frame":
				sawMessageStop = false
			case o.Responses && sawMessageStop && (classifier.responseCompleted || classifier.generatedOutput) && !res.EmptyOutput:
				res.StatusCode, res.Error, reason = 200, "", ""
				res.EmptyOutput, res.CanRetry = false, false
			}
			if res.EmptyOutput {
				res.StatusCode, res.Error = 502, "empty_stream"
			}
		}
		if !res.CanRetry {
			o.Log(fmt.Sprintf("%d (stream ended, %dms, %d chunks%s)", res.StatusCode, res.DurationMs, res.Chunks,
				formatTokenMetrics(res.TokensIn, res.TokensOut, res.CacheRead, res.Reasoning)))
		}
		select {
		case frameCh <- frame{done: true, reason: reason, sawMessageStop: sawMessageStop, result: res}:
		case <-outDone:
		}
	}

	canReplay := o.RetryOnZeroOutput
	// When capacity is already exhausted, keep pre-output lifecycle events
	// buffered until the stream proves whether it has useful output. This lets
	// the handler emit an HTTP 502 if replay would have been eligible.
	holdPreOutput := o.RetryOnZeroOutput || o.RetryDeniedReason != ""
	// addTokens fills the token fields of a Result from the classifier; every
	// terminal path runs after the classifier saw the final frames.
	addTokens := func(res *Result) {
		u := classifier.Usage()
		res.TokensIn = u.Input
		res.TokensOut = u.Output
		res.CacheRead = u.CacheRead
		res.CacheWrite = u.CacheWrite
		res.Reasoning = u.Reasoning
		res.SawReasoning = classifier.SawReasoning()
	}

	go func() {
		defer close(outDone)
		rc := http.NewResponseController(w)
		// Per-frame write deadline: a client that stops reading fills its TCP
		// send buffer and w.Write blocks until the kernel gives up (minutes).
		// Enforce the chunk timeout so the pump fails the write, tears the
		// stream down and records the failure instead of wedging. The
		// deadline is re-armed on every frame so live streams are unaffected.
		writeDeadline := o.ChunkTimeout
		if writeDeadline <= 0 {
			writeDeadline = o.IdleTimeout
		}
		if writeDeadline <= 0 {
			writeDeadline = 30 * time.Second // sane cap for zero-config callers
		}
		var firstOutput *int64
		writeFrame := func(p []byte) error {
			_ = rc.SetWriteDeadline(time.Now().Add(writeDeadline))
			if _, err := w.Write(p); err != nil {
				return err
			}
			return rc.Flush()
		}
		for {
			select {
			case f := <-frameCh:
				if f.done {
					if f.result.RetryDeniedReason != "" && o.OnRetryDenied != nil {
						o.OnRetryDenied()
					}
					switch f.reason {
					case "upstream_stream_error", "upstream_closed", "upstream_ended_mid_frame", "truncated_stream", "sse_idle_timeout", "sse_frame_too_large":
						f.result.Interrupted = firstOutput != nil
					}
					if f.reason != "" && o.IsSSE && !f.sawMessageStop && f.reason != "client_disconnected" && !f.result.CanRetry {
						var err error
						if o.Responses {
							err = writeFrame([]byte("\n\nevent: error\ndata: " + jsonString(map[string]string{
								"type": "error", "code": "proxy_error", "message": f.reason,
							}) + "\n\n"))
						} else {
							err = writeFrame([]byte(SSEErrorFrame(o.Format, f.reason)))
							if err == nil && f.reason != "truncated_stream" {
								err = writeFrame([]byte(AbnormalFinish(o.Format)))
							}
						}
						if err != nil {
							f.result.terminalWriteFailed = true
							o.Log(fmt.Sprintf("SSE terminal write failed: %v", err))
						}
					}
					f.result.FirstOutputMs = firstOutput
					resultCh <- f.result
					return
				}
				var p []byte
				if f.isKeepalive {
					p = []byte(":\n\n")
				} else {
					p = f.data
				}
				if err := writeFrame(p); err != nil {
					// Client stalled or disconnected mid-stream, stop the whole
					// pump. Closing the body and cancelling the stream context
					// unblocks the reader (and any in-flight upstream read).
					// The reader's finish select sees outDone and skips the
					// done frame, this Result is the terminal one.
					o.Log(fmt.Sprintf("SSE WRITE FAILED (client stalled or disconnected): %v", err))
					_ = body.Close()
					cancelStream()
					// The reader may still be classifying, so token totals are not read
					// here; the reader's own finish paths populate them race-free.
					resultCh <- Result{StatusCode: http.StatusBadGateway, DurationMs: durMS(), Error: "client_write_failed", FirstOutputMs: firstOutput}
					return
				}
				if f.usefulOutput && firstOutput == nil {
					elapsed := durMS()
					firstOutput = &elapsed
				}
			case <-stop:
				return
			}
		}
	}()

	thinkStripper := NewThinkStripper()
	var filters textFilters
	var frames sseFrames
	var preOutputBuf []byte
	chunkCount := 0

	// handleCleanEnd: upstream returned io.EOF (stream.mjs 'end' handler).
	handleCleanEnd := func() {
		pendingText := bytes.TrimSpace(frames.pending)
		if o.IsSSE && o.Format == StreamOpenAI && o.StripThinkingTags &&
			len(frames.pending) > 0 && !bytes.HasPrefix(pendingText, []byte("data:")) &&
			!bytes.HasPrefix(pendingText, []byte("event:")) {
			legacyText := thinkStripper.Process(frames.pending)
			frames.pending = nil
			if tail, unterminated := thinkStripper.Flush(); unterminated {
				frames.pending = nil
				res := Result{StatusCode: 502, DurationMs: durMS(), Chunks: chunkCount, Error: "upstream_ended_mid_frame"}
				addTokens(&res)
				finish(res, res.Error, classifier.SawMessageStop())
				return
			} else if len(tail) > 0 {
				legacyText = append(legacyText, tail...)
			}
			frames.pending = legacyText
		}
		if thinkStripper.Unterminated() || filters.Unterminated() {
			// Withheld bytes were never forwarded: silent 200 would be
			// truncation. Surface as a 502 with an error frame (l.368-375).
			o.Log(fmt.Sprintf("UPSTREAM ENDED MID-SPAN (unterminated thinking tag, %d chunks)", chunkCount))
			res := Result{StatusCode: 502, DurationMs: durMS(), Chunks: chunkCount, Error: "upstream_ended_mid_frame"}
			addTokens(&res)
			finish(res, "upstream_ended_mid_frame", classifier.SawMessageStop())
			return
		}
		// Preserve legacy unframed output.
		// An unfinished SSE event cannot be delivered to the client.
		empty := o.IsSSE && !classifier.SawDataEvent()
		if o.Responses {
			empty = !classifier.generatedOutput && !classifier.responseCompleted && len(frames.pending) == 0 &&
				(classifier.SawMessageStop() || !classifier.SawOutput())
		} else if o.IsSSE && o.Format == StreamOpenAI && (classifier.SawMessageStop() || classifier.chatCompleted()) {
			empty = !classifier.generatedOutput
		} else if o.IsSSE && o.Format == StreamAnthropic && classifier.anthropicActivity && classifier.SawMessageStop() {
			empty = !classifier.generatedOutput
		}
		if empty && !classifier.SawMessageStop() && (canReplay || (holdPreOutput && o.RetryDeniedReason != "")) {
			preOutputBuf = nil
			canRetry := canReplay
			if canRetry {
				o.Log(fmt.Sprintf("EMPTY SSE STREAM (%d chunks), eligible for retry", chunkCount))
			} else {
				o.Log(fmt.Sprintf("EMPTY SSE STREAM (%d chunks), retry suppressed: %s", chunkCount, o.RetryDeniedReason))
			}
			res := Result{StatusCode: 502, DurationMs: durMS(), Chunks: chunkCount, EmptyOutput: true, CanRetry: canRetry, Error: "empty_stream"}
			if !canRetry {
				res.RetryDeniedReason = o.RetryDeniedReason
			}
			addTokens(&res)
			reason := ""
			if !canRetry {
				reason = res.Error
			}
			finish(res, reason, classifier.SawMessageStop())
			return
		}
		var pend []byte
		if len(preOutputBuf) > 0 {
			pend = append(pend, preOutputBuf...)
			preOutputBuf = nil
		}
		pendingData := bytes.TrimSpace(frames.pending)
		partialFrame := len(pendingData) > 0 &&
			(o.Responses || classifier.SawDataEvent() || bytes.HasPrefix(pendingData, []byte("data:")) ||
				bytes.HasPrefix(pendingData, []byte("event:")))
		if len(frames.pending) > 0 && !o.Responses && !partialFrame {
			pend = append(pend, frames.pending...)
			frames.pending = nil
		}
		if len(pend) > 0 {
			select {
			case frameCh <- frame{data: append([]byte(nil), pend...)}:
			case <-outDone:
				return
			}
		}
		if empty {
			o.Log(fmt.Sprintf("EMPTY SSE STREAM (%d chunks)", chunkCount))
		}
		res := Result{StatusCode: 200, DurationMs: durMS(), Chunks: chunkCount, EmptyOutput: empty}
		reason := ""
		if o.Responses && !classifier.SawMessageStop() {
			reason = "upstream_closed"
			if empty {
				reason = "empty_stream"
			}
			res.StatusCode, res.Error = 502, reason
		} else if o.IsSSE && !classifier.SawMessageStop() &&
			(partialFrame || (o.Format == StreamAnthropic && classifier.anthropicActivity) ||
				(o.Format == StreamOpenAI && len(classifier.chatChoices) > 0 && !classifier.chatCompleted())) {
			reason = "truncated_stream"
			res.StatusCode, res.Error = 502, reason
			res.EmptyOutput = false
		}
		addTokens(&res)
		finish(res, reason, classifier.SawMessageStop())
	}

	// handleStreamError: non-EOF read error (stream.mjs 'error' handler).
	handleStreamError := func(err error) {

		if len(frames.pending) != 0 && !o.Responses && !classifier.SawMessageStop() {
			res := Result{StatusCode: 502, DurationMs: durMS(), Chunks: chunkCount, Error: "truncated_stream"}
			addTokens(&res)
			finish(res, res.Error, false)
			return
		}
		partial := len(frames.pending) != 0
		frames.pending = nil
		o.Log(fmt.Sprintf("UPSTREAM STREAM ERROR: %s", err))
		retryEligible := !partial && !thinkStripper.Unterminated() && !filters.Unterminated() && !classifier.SawOutput() && !classifier.SawMessageStop() &&
			(IsSocketDropError(err.Error()) || IsSocketDropError(transportMessage(err)))
		canRetry := canReplay && retryEligible
		res := Result{StatusCode: 502, DurationMs: durMS(), Chunks: chunkCount, Error: err.Error(), CanRetry: canRetry}
		if !canRetry && holdPreOutput && retryEligible && o.RetryDeniedReason != "" {
			res.RetryDeniedReason = o.RetryDeniedReason
		}
		addTokens(&res)
		finish(res, "upstream_stream_error", classifier.SawMessageStop())
	}

	// handleUpstreamClosed: body closed / truncated before a clean end
	// (stream.mjs 'close' handler, connection terminated prematurely).
	handleUpstreamClosed := func() {

		if len(frames.pending) != 0 && !o.Responses && !classifier.SawMessageStop() {
			res := Result{StatusCode: 502, DurationMs: durMS(), Chunks: chunkCount, Error: "truncated_stream"}
			addTokens(&res)
			finish(res, res.Error, false)
			return
		}
		partial := len(frames.pending) != 0
		frames.pending = nil
		o.Log(fmt.Sprintf("UPSTREAM CLOSED (connection terminated prematurely, %dms, %d chunks)", durMS(), chunkCount))
		retryEligible := !partial && !thinkStripper.Unterminated() && !filters.Unterminated() && !classifier.SawOutput() && !classifier.SawMessageStop()
		canRetry := canReplay && retryEligible
		res := Result{StatusCode: 502, DurationMs: durMS(), Chunks: chunkCount, Error: "upstream_closed", CanRetry: canRetry}
		if !canRetry && holdPreOutput && retryEligible && o.RetryDeniedReason != "" {
			res.RetryDeniedReason = o.RetryDeniedReason
		}
		addTokens(&res)
		finish(res, "upstream_closed", classifier.SawMessageStop())
	}

	// handleCtxCancel: stream context cancelled (client gone or idle timeout).
	handleCtxCancel := func() {
		_ = body.Close()
		if idleTriggered.Load() {
			o.Log(fmt.Sprintf("SSE IDLE TIMEOUT (%gs no events)", o.IdleTimeout.Seconds()))
			res := Result{StatusCode: 504, DurationMs: durMS(), Chunks: chunkCount, Error: "sse_idle_timeout"}
			addTokens(&res)
			finish(res, "sse_idle_timeout", classifier.SawMessageStop())
			return
		}
		o.Log(fmt.Sprintf("CLIENT CANCELED (elapsed=%dms)", durMS()))
		res := Result{StatusCode: 502, DurationMs: durMS(), Chunks: chunkCount, Error: "client_disconnected"}
		addTokens(&res)
		finish(res, "client_disconnected", classifier.SawMessageStop())
	}

	go func() {
		defer close(streamDone)
		br := bufio.NewReader(body)
		buff := make([]byte, readBufferSize)
		readCh := make(chan readRes, 1)
		spawn := func() {
			go func() {
				n, err := br.Read(buff)
				readCh <- readRes{n: n, err: err}
			}()
		}
		spawn()

		for {
			select {
			case rr := <-readCh:
				// Go's io.Reader can return n > 0 with io.EOF in one call
				// (the transport may coalesce the final chunk with the clean
				// end). Process the data before handling the terminal error,
				// mirroring Node's separate 'data' then 'end' events.
				if rr.n > 0 || (o.IsSSE && rr.err != nil) {
					if rr.n > 0 {
						chunkCount++
					}
					chunk := buff[:rr.n]
					out := chunk
					if o.IsSSE {
						var tooLarge bool
						out, tooLarge = frames.consume(out, rr.err != nil, o.Format == StreamOpenAI)
						if o.Format == StreamOpenAI && o.StripThinkingTags {
							out = stripChatTextFrames(out, &filters)
							if rr.err == io.EOF {
								tail := filters.flush([]byte("\n\n"))
								if len(tail) > 0 {
									out = append(out, tail...)
								}
							}
						}
						classifier.Analyze(out)
						if classifier.replayUnsafe {
							canReplay = false
							holdPreOutput = false
						}
						if filters.rejectedTerminal != nil {
							classifier.AnalyzeUsage(filters.rejectedTerminal)
						}
						if classifier.frameTooLarge || tooLarge {
							_ = body.Close()
							res := Result{StatusCode: 502, DurationMs: durMS(), Chunks: chunkCount, Error: "sse_frame_too_large"}
							addTokens(&res)
							finish(res, res.Error, classifier.SawMessageStop())
							return
						}
						sawData.Store(classifier.SawDataEvent())
					}
					lastChunkAt.Store(now().UnixNano())
					o.LogDebug("CHUNK #%d %db, elapsed %dms", chunkCount, rr.n, durMS())
					if len(out) > 0 {
						if holdPreOutput && !classifier.replayUnsafe && !classifier.SawOutput() && !classifier.SawMessageStop() &&
							len(preOutputBuf)+len(out) <= maxSSEPreludeBytes {
							// Hold pre-output lifecycle frames (e.g. response.created)
							// until real output arrives so deferredHeadWriter stays
							// un-flushed if we need to retry on a fresh connection.
							preOutputBuf = append(preOutputBuf, out...)
						} else {
							canReplay = false
							holdPreOutput = false
							if len(preOutputBuf) > 0 {
								combined := make([]byte, 0, len(preOutputBuf)+len(out))
								combined = append(combined, preOutputBuf...)
								combined = append(combined, out...)
								out = combined
								preOutputBuf = nil
							}
							// Never block on a full frameCh forever: if the pump is
							// being torn down (client gone, idle timeout, OUTPUT
							// write failure) the send must yield so the watchdog's
							// cancelStream can actually terminate the stream.
							select {
							case frameCh <- frame{data: append([]byte(nil), out...), usefulOutput: classifier.usefulOutput}:
								sawOutput.Store(true)
							case <-streamCtx.Done():
								handleCtxCancel()
								return
							}
						}
					}
				}
				if filters.rejectedTerminal != nil {
					// Terminate on this read even if the transport stays open
					// or sends a separate [DONE] later.
					res := Result{StatusCode: 502, DurationMs: durMS(), Chunks: chunkCount, Error: "upstream_ended_mid_frame"}
					addTokens(&res)
					finish(res, res.Error, false)
					return
				}
				if rr.err != nil {
					switch {
					case rr.err == io.EOF && !body.closed.Load():
						handleCleanEnd()
					case idleTriggered.Load():
						handleCtxCancel()
					case streamCtx.Err() != nil:
						handleCtxCancel()
					case body.closed.Load() || errors.Is(rr.err, io.ErrUnexpectedEOF) || errors.Is(rr.err, io.ErrClosedPipe):
						handleUpstreamClosed()
					default:
						handleStreamError(rr.err)
					}
					return
				}
				spawn()
			case <-streamCtx.Done():
				handleCtxCancel()
				return
			}
		}
	}()

	if o.IsSSE {
		go func() {
			t := time.NewTicker(o.KeepaliveInterval)
			defer t.Stop()
			for {
				select {
				case <-stop:
					return
				case <-streamDone:
					return
				case <-streamCtx.Done():
					return
				case <-t.C:
					if (o.RetryOnZeroOutput || o.RetryDeniedReason != "") && !sawOutput.Load() {
						continue
					}
					select {
					case frameCh <- frame{isKeepalive: true}:
					case <-stop:
						return
					case <-streamDone:
						return
					case <-streamCtx.Done():
						return
					default:
						o.LogDebug("keepalive backpressure, skipping tick")
					}
				}
			}
		}()
	}

	if o.IsSSE {
		var stallLogged bool
		go func() {
			t := time.NewTicker(watchdogTick)
			defer t.Stop()
			for {
				select {
				case <-stop:
					return
				case <-streamDone:
					return
				case <-streamCtx.Done():
					return
				case <-t.C:
					elapsed := time.Since(time.Unix(0, lastChunkAt.Load()))
					if o.IdleTimeout > 0 && elapsed > o.IdleTimeout {
						idleTriggered.Store(true)
						_ = body.Close() // unblock any in-flight read
						cancelStream()   // reader emits the idle done frame
						return
					}
					if o.ChunkTimeout > 0 && elapsed > o.ChunkTimeout && !stallLogged {
						stallLogged = true
						kind := "data gap"
						if !sawData.Load() {
							kind = "no data yet"
						}
						o.Log(fmt.Sprintf("SLOW STREAM (%s > %gs), keeping stream alive", kind, o.ChunkTimeout.Seconds()))
					}
				}
			}
		}()
	}

	return <-resultCh
}
