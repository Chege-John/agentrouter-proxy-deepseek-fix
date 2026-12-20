package proxy

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/trefeon/agentrouter-spoof-proxy/internal/config"
	"github.com/trefeon/agentrouter-spoof-proxy/internal/logstore"
)

type retryTransport func(*http.Request) (*http.Response, error)

func (f retryTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func scriptedRetries(f retryTransport) *Handler {
	cfg := &config.Config{TargetProto: "http", TargetHost: "localhost", TargetPort: 80, ResponseTimeoutMs: 30000, SlowResponseMs: 30000, BodyUploadTimeoutMs: 60000}
	setBoundedRetryConfig(cfg, 2)
	h, _, _, _, _ := testHandler(cfg)
	h.Client.Transport = f
	h.Logs = logstore.NewStore(100)
	return h
}

func retryResponse(status int, data string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(data))}
}

const retryRequest = `{"model":"m1","stream":true}`
const lifecycle = "data: {\"type\":\"response.created\"}\n\n"

func TestRetryPolicyRedirects(t *testing.T) {
	for _, status := range []int{307, 308} {
		for _, policy := range []string{"legacy", "bounded"} {
			calls := 0
			h := scriptedRetries(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls > 1 {
					return retryResponse(200, "{}"), nil
				}
				res := retryResponse(status, "redirect")
				res.Header.Set("Location", "/next")
				return res, nil
			})
			h.Cfg.RetryPolicy = policy
			h.Cfg.MaxRetries = 0
			w := proxyRequest(t, h, "POST", "/v1/responses", retryRequest, nil)
			if policy == "bounded" {
				if calls != 1 || w.Code != status || w.Body.String() != "redirect" || w.Header().Get("Location") != "/next" {
					t.Fatalf("redirect %d calls=%d response=%v", status, calls, w)
				}
			} else if calls != 2 || w.Code != 200 {
				t.Fatalf("legacy redirect calls=%d status=%d", calls, w.Code)
			}
		}
	}
}

func TestRetryPolicyFallbackMinimum(t *testing.T) {
	for _, stage := range []int{1, 2} {
		calls := 0
		h := scriptedRetries(func(r *http.Request) (*http.Response, error) {
			calls++
			res := retryResponse(400, "reasoning must be passed back")
			if calls == stage {
				res.Header.Set("Retry-After", "11")
			}
			return res, nil
		})
		w := proxyRequest(t, h, "POST", "/v1/chat/completions", retryRequest, nil)
		entry := h.Logs.List()[0]
		if calls != stage || w.Code != 400 || w.Body.String() != "reasoning must be passed back" || w.Header().Get("Retry-After") != "11" || entry.RetryDenied != "server_delay" || entry.Attempts != stage {
			t.Fatalf("stage %d calls=%d response=%v entry=%+v", stage, calls, w, entry)
		}
	}
}

type onceBroken struct{ failed bool }

func (b *onceBroken) Read(p []byte) (int, error) {
	if b.failed {
		return 0, io.EOF
	}
	b.failed = true
	return copy(p, "partial"), io.ErrUnexpectedEOF
}

func TestRetryPolicyReadFailure(t *testing.T) {
	for _, code := range []int{400, 402, 503} {
		calls := 0
		h := scriptedRetries(func(*http.Request) (*http.Response, error) {
			calls++
			res := retryResponse(code, "")
			res.Body = io.NopCloser(&onceBroken{})
			return res, nil
		})
		w := proxyRequest(t, h, "POST", "/v1/responses", retryRequest, nil)
		if w.Code != 502 || calls != 1 || h.Logs.List()[0].Error != "upstream_response_error" {
			t.Fatalf("code=%d calls=%d response=%v", code, calls, w)
		}
	}
}

func TestRetryPolicyUsageBlocksReplay(t *testing.T) {
	for _, data := range []string{
		`{"type":"response.created","response":{"usage":{"input_tokens":4}}}`,
		`{"type":"response.in_progress","usage":{"input_tokens":0}}`,
		`{"type":"response.in_progress","response":{"output":[{"type":"function_call"}]}}`,
	} {
		calls := 0
		h := scriptedRetries(func(*http.Request) (*http.Response, error) {
			calls++
			res := retryResponse(200, "data: "+data+"\n\n")
			res.Header.Set("Content-Type", "text/event-stream")
			return res, nil
		})
		w := proxyRequest(t, h, "POST", "/v1/responses", retryRequest, nil)
		if calls != 1 || !strings.Contains(w.Body.String(), data) || strings.Count(w.Body.String(), "event: error") != 1 {
			t.Fatalf("calls=%d body=%q", calls, w.Body.String())
		}
	}
}

func TestRetryPolicyKeepaliveBeforeDenial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &fakeBody{}
		b.push(lifecycle)
		go func() { time.Sleep(25 * time.Second); b.end() }()
		w := httptest.NewRecorder()
		dw := &deferredHeadWriter{w: w, status: 200}
		result := PumpSSE(t.Context(), dw, b, Options{IsSSE: true, Responses: true, Format: StreamOpenAI, RetryDeniedReason: "attempt_limit", OnRetryDenied: func() { dw.status = 502 }})
		if result.CanRetry || w.Code != 502 || strings.Contains(w.Body.String(), ":\n\n") || strings.Count(w.Body.String(), "event: error") != 1 {
			t.Fatalf("status=%d body=%q", w.Code, w.Body.String())
		}
	})
}

type delayedLog struct{ attempt int }

func (l *delayedLog) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "preparing upstream request") {
		l.attempt++
		if l.attempt == 2 {
			time.Sleep(time.Second)
		}
	}
	return len(p), nil
}

func TestRetryPolicyDispatchCutoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		h := scriptedRetries(func(*http.Request) (*http.Response, error) {
			calls++
			return retryResponse(503, "busy"), nil
		})
		h.Cfg.RetryBudgetMs = 1000
		h.Log = slog.New(slog.NewTextHandler(&delayedLog{}, &slog.HandlerOptions{Level: slog.LevelDebug}))
		w := proxyRequest(t, h, "POST", "/v1/responses", retryRequest, nil)
		e := h.Logs.List()[0]
		if calls != 1 || w.Code != 503 || w.Body.String() != "busy" || e.Attempts != 1 || e.RetryDenied != "elapsed_limit" || len(e.Retries.Reasons()) != 0 {
			t.Fatalf("calls=%d response=%v entry=%+v", calls, w, e)
		}
	})
}

func TestRetryPolicyMixedStreamLimit(t *testing.T) {
	calls := 0
	h := scriptedRetries(func(*http.Request) (*http.Response, error) {
		calls++
		switch calls {
		case 1:
			return nil, io.EOF
		case 2:
			return retryResponse(503, "busy"), nil
		}
		res := retryResponse(200, lifecycle)
		res.Header.Set("Content-Type", "text/event-stream")
		return res, nil
	})
	w := proxyRequest(t, h, "POST", "/v1/responses", retryRequest, nil)
	e := h.Logs.List()[0]
	if calls != 3 || w.Code != 502 || strings.Count(w.Body.String(), "event: error") != 1 || e.Attempts != 3 || e.Retries[logstore.RetryTransport] != 1 || e.Retries[logstore.RetryUpstream] != 1 || e.RetryDenied != "attempt_limit" {
		t.Fatalf("calls=%d response=%v entry=%+v", calls, w, e)
	}
}

func TestRetryPolicyConcurrentCancellation(t *testing.T) {
	for _, n := range []int{1, 4, 16, 32} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			var mu sync.Mutex
			counts := make(map[string]int)
			cancel := make(map[string]context.CancelFunc)
			h := scriptedRetries(func(r *http.Request) (*http.Response, error) {
				id := r.URL.Query().Get("id")
				mu.Lock()
				defer mu.Unlock()
				counts[id]++
				if counts[id] == 1 {
					if stop := cancel[id]; stop != nil {
						stop()
					}
					return retryResponse(503, "busy"), nil
				}
				return retryResponse(200, "{}"), nil
			})
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i := range n {
				id := fmt.Sprint(i)
				ctx, stop := context.WithCancel(t.Context())
				if i%2 == 1 {
					cancel[id] = stop
				}
				wg.Go(func() {
					defer stop()
					<-start
					r := httptest.NewRequestWithContext(ctx, "POST", "/v1/chat/completions?id="+id, strings.NewReader(retryRequest))
					h.ServeProxy(httptest.NewRecorder(), r)
				})
			}
			close(start)
			wg.Wait()
			entries := h.Logs.List()
			if len(entries) != n || h.Active.Load() != 0 || len(counts) != n {
				t.Fatalf("entries=%d active=%d counts=%v", len(entries), h.Active.Load(), counts)
			}
			for id, count := range counts {
				want := 2
				if cancel[id] != nil {
					want = 1
				}
				if count != want {
					t.Fatalf("id=%s calls=%d want=%d", id, count, want)
				}
			}
			for _, e := range entries {
				if e.Attempts != 1+e.Retries[logstore.RetryUpstream] || (e.Attempts == 1 && e.Outcome != "client_cancelled") || (e.Attempts == 2 && e.Outcome != "success") {
					t.Fatalf("entry=%+v", e)
				}
			}
		})
	}
}
