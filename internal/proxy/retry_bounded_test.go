package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/trefeon/agentrouter-spoof-proxy/internal/config"
	"github.com/trefeon/agentrouter-spoof-proxy/internal/logstore"
)

func setBoundedRetryConfig(cfg *config.Config, maxRetries int) {
	cfg.RetryPolicy = "bounded"
	cfg.MaxRetries = maxRetries
	cfg.RetryDelayMs = 0 // exercise decisions without slow backoff in handler tests
	cfg.RetryBudgetMs = 180000
	cfg.RetryMaxDelayMs = 10000
	cfg.RetryOn5xx = true
}

func TestRetryPolicyBoundedMixedFailuresShareOneLimit(t *testing.T) {
	var calls atomic.Int32
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := calls.Add(1)
		if call == 1 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = fmt.Fprintf(w, `{"attempt":%d}`, call)
	}))
	setBoundedRetryConfig(cfg, 2)
	h, _, breaker, _, _ := testHandler(cfg)
	h.Logs = logstore.NewStore(4)

	rec := proxyRequest(t, h, http.MethodPost, "/v1/chat/completions", `{"model":"m1","messages":[]}`, nil)
	if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != `{"attempt":3}` || calls.Load() != 3 {
		t.Fatalf("status=%d body=%q calls=%d; want final 503 body from call 3", rec.Code, rec.Body.String(), calls.Load())
	}
	entries := h.Logs.List()
	if len(entries) != 1 || entries[0].Attempts != 3 || entries[0].RetryDenied != string(RetryDeniedAttemptLimit) ||
		entries[0].Retries[logstore.RetryTransport] != 1 || entries[0].Retries[logstore.RetryUpstream] != 1 {
		t.Fatalf("request telemetry = %+v", entries)
	}
	if breaker.ConsecutiveFails() != 1 {
		t.Fatalf("final upstream 503 should count once, breaker failures=%d", breaker.ConsecutiveFails())
	}
}

func TestRetryPolicyBoundedPreservesRejectedRetryResponses(t *testing.T) {
	t.Run("Retry-After above cap", func(t *testing.T) {
		var calls atomic.Int32
		cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Retry-After", "11")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":"busy"}`)
		}))
		setBoundedRetryConfig(cfg, 2)
		h, _, _, _, _ := testHandler(cfg)
		h.Logs = logstore.NewStore(2)
		rec := proxyRequest(t, h, http.MethodPost, "/v1/chat/completions", `{"model":"m1"}`, nil)
		entries := h.Logs.List()
		if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != `{"error":"busy"}` ||
			rec.Header().Get("Retry-After") != "11" || calls.Load() != 1 || len(entries) != 1 ||
			entries[0].RetryDenied != string(RetryDeniedServerDelay) || entries[0].Attempts != 1 {
			t.Fatalf("status=%d body=%q header=%q calls=%d entries=%+v", rec.Code, rec.Body.String(), rec.Header().Get("Retry-After"), calls.Load(), entries)
		}
	})

	t.Run("429 is immediate even when 5xx retries are enabled", func(t *testing.T) {
		var calls atomic.Int32
		cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Retry-After", "30")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":"rate limited"}`)
		}))
		setBoundedRetryConfig(cfg, 2)
		h, _, _, _, _ := testHandler(cfg)
		h.Logs = logstore.NewStore(2)
		rec := proxyRequest(t, h, http.MethodPost, "/v1/chat/completions", `{"model":"m1"}`, nil)
		entries := h.Logs.List()
		if rec.Code != http.StatusTooManyRequests || rec.Body.String() != `{"error":"rate limited"}` ||
			rec.Header().Get("Retry-After") != "30" || calls.Load() != 1 || len(entries) != 1 || entries[0].RetryDenied != "" {
			t.Fatalf("status=%d body=%q header=%q calls=%d entries=%+v", rec.Code, rec.Body.String(), rec.Header().Get("Retry-After"), calls.Load(), entries)
		}
	})

	t.Run("5xx remains ineligible when disabled", func(t *testing.T) {
		var calls atomic.Int32
		cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "busy")
		}))
		setBoundedRetryConfig(cfg, 2)
		cfg.RetryOn5xx = false
		h, _, _, _, _ := testHandler(cfg)
		h.Logs = logstore.NewStore(2)
		rec := proxyRequest(t, h, http.MethodPost, "/v1/chat/completions", `{"model":"m1"}`, nil)
		entries := h.Logs.List()
		if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != "busy" || calls.Load() != 1 || len(entries) != 1 ||
			entries[0].Attempts != 1 || entries[0].RetryDenied != "" {
			t.Fatalf("status=%d body=%q calls=%d entries=%+v", rec.Code, rec.Body.String(), calls.Load(), entries)
		}
	})
}

func TestRetryPolicyBoundedZeroRetriesCoversExistingRecoveryPaths(t *testing.T) {
	tests := []struct {
		name, path, responseBody string
		status                   int
	}{
		{"WAF refresh", "/v1/chat/completions", `<html>waf.js challenge</html>`, http.StatusForbidden},
		{"reasoning fallback", "/v1/chat/completions", `{"error":{"message":"reasoning must be passed back"}}`, http.StatusBadRequest},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.responseBody)
			}))
			setBoundedRetryConfig(cfg, 0)
			h, _, _, _, _ := testHandler(cfg)
			h.Logs = logstore.NewStore(2)
			rec := proxyRequest(t, h, http.MethodPost, tc.path, `{"model":"m1","messages":[]}`, nil)
			entries := h.Logs.List()
			if rec.Code != tc.status || rec.Body.String() != tc.responseBody || calls.Load() != 1 || len(entries) != 1 ||
				entries[0].Attempts != 1 || entries[0].RetryDenied != string(RetryDeniedAttemptLimit) {
				t.Fatalf("status=%d body=%q calls=%d entries=%+v", rec.Code, rec.Body.String(), calls.Load(), entries)
			}
		})
	}
}

func TestRetryPolicyBoundedContentRejectionStillDoesNotRetry(t *testing.T) {
	const body = `{"error":{"code":"content-blocked","message":"content-blocked; reasoning must be passed back"}}`
	var calls atomic.Int32
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, body)
	}))
	setBoundedRetryConfig(cfg, 2)
	h, _, breaker, health, _ := testHandler(cfg)
	h.Logs = logstore.NewStore(2)
	rec := proxyRequest(t, h, http.MethodPost, "/v1/chat/completions", `{"model":"m1","messages":[]}`, nil)
	entries := h.Logs.List()
	if rec.Code != http.StatusBadRequest || rec.Body.String() != body || calls.Load() != 1 || len(entries) != 1 ||
		entries[0].RetryDenied != "" || entries[0].Attempts != 1 || breaker.ConsecutiveFails() != 0 || !health.IsHealthy("m1") {
		t.Fatalf("status=%d body=%q calls=%d breaker=%d healthy=%t entries=%+v", rec.Code, rec.Body.String(), calls.Load(), breaker.ConsecutiveFails(), health.IsHealthy("m1"), entries)
	}
}

func TestRetryPolicyBoundedWAFRecoveryUsesSharedCapacity(t *testing.T) {
	var posts atomic.Int32
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Add("Set-Cookie", "acw_tc=warm")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if posts.Add(1) == 1 {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `<html>waf.js challenge</html>`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	setBoundedRetryConfig(cfg, 1)
	h, _, _, _, _ := testHandler(cfg)
	h.Logs = logstore.NewStore(2)
	rec := proxyRequest(t, h, http.MethodPost, "/v1/chat/completions", `{"model":"m1","messages":[]}`, nil)
	entries := h.Logs.List()
	if rec.Code != http.StatusOK || rec.Body.String() != `{"ok":true}` || posts.Load() != 2 || len(entries) != 1 ||
		entries[0].Attempts != 2 || entries[0].Retries[logstore.RetryGateway] != 1 || entries[0].RetryDenied != "" {
		t.Fatalf("status=%d body=%q postCalls=%d entries=%+v", rec.Code, rec.Body.String(), posts.Load(), entries)
	}
}

func TestRetryPolicyBoundedGatewayRecoveryConsumesSharedCapacity(t *testing.T) {
	var posts atomic.Int32
	const errorBody = `{"error":"temporary upstream issue"}`
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Add("Set-Cookie", "acw_tc=warm")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if posts.Add(1) == 1 {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `<html>waf.js challenge</html>`)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, errorBody)
	}))
	setBoundedRetryConfig(cfg, 1)
	h, _, _, _, _ := testHandler(cfg)
	h.Logs = logstore.NewStore(2)
	rec := proxyRequest(t, h, http.MethodPost, "/v1/chat/completions", `{"model":"m1","messages":[]}`, nil)
	entries := h.Logs.List()
	if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != errorBody || posts.Load() != 2 || len(entries) != 1 ||
		entries[0].Attempts != 2 || entries[0].RetryDenied != string(RetryDeniedAttemptLimit) ||
		entries[0].Retries[logstore.RetryGateway] != 1 {
		t.Fatalf("status=%d body=%q postCalls=%d entries=%+v", rec.Code, rec.Body.String(), posts.Load(), entries)
	}
}

func TestRetryPolicyBoundedReasoningFallbackRecoveryAndDenial(t *testing.T) {
	t.Run("first fallback can succeed", func(t *testing.T) {
		var calls atomic.Int32
		var bodies [2]string
		cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			call := calls.Add(1) - 1
			if call < int32(len(bodies)) {
				got, _ := io.ReadAll(r.Body)
				bodies[call] = string(got)
			}
			if call == 0 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"reasoning must be passed back"}}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true}`)
		}))
		setBoundedRetryConfig(cfg, 1)
		h, _, _, _, _ := testHandler(cfg)
		h.Logs = logstore.NewStore(2)
		rec := proxyRequest(t, h, http.MethodPost, "/v1/chat/completions", `{"model":"m1","messages":[]}`, nil)
		entries := h.Logs.List()
		if rec.Code != http.StatusOK || calls.Load() != 2 || bodies[0] != bodies[1] || len(entries) != 1 ||
			entries[0].Attempts != 2 || entries[0].Retries[logstore.RetryFallback] != 1 {
			t.Fatalf("status=%d calls=%d bodies equal=%t entries=%+v", rec.Code, calls.Load(), bodies[0] == bodies[1], entries)
		}
	})

	t.Run("second fallback is denied with original response preserved", func(t *testing.T) {
		var calls atomic.Int32
		var bodies [3]string
		const rejection = `{"error":{"message":"reasoning must be passed back"}}`
		cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			call := calls.Add(1) - 1
			if call < int32(len(bodies)) {
				got, _ := io.ReadAll(r.Body)
				bodies[call] = string(got)
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, rejection)
		}))
		setBoundedRetryConfig(cfg, 1)
		h, _, _, _, _ := testHandler(cfg)
		h.Logs = logstore.NewStore(2)
		rec := proxyRequest(t, h, http.MethodPost, "/v1/chat/completions", `{"model":"m1","messages":[]}`, nil)
		entries := h.Logs.List()
		if rec.Code != http.StatusBadRequest || rec.Body.String() != rejection || calls.Load() != 2 ||
			bodies[0] != bodies[1] || strings.Contains(bodies[1], `"thinking":"disabled"`) ||
			len(entries) != 1 || entries[0].Attempts != 2 || entries[0].RetryDenied != string(RetryDeniedAttemptLimit) {
			t.Fatalf("status=%d body=%q calls=%d bodiesEqual=%t entries=%+v", rec.Code, rec.Body.String(), calls.Load(), bodies[0] == bodies[1], entries)
		}
	})
}

func TestRetryPolicyBoundedEarlyStreamRecovery(t *testing.T) {
	var calls atomic.Int32
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		if call == 1 {
			_, _ = io.WriteString(w, "data: {\"type\":\"response.created\"}\n\n")
			fl.Flush()
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\"}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	setBoundedRetryConfig(cfg, 1)
	h, _, _, _, _ := testHandler(cfg)
	h.Logs = logstore.NewStore(2)
	rec := proxyRequest(t, h, http.MethodPost, "/v1/responses", `{"model":"m1","stream":true,"input":"hello"}`, nil)
	entries := h.Logs.List()
	if rec.Code != http.StatusOK || calls.Load() != 2 || !strings.Contains(rec.Body.String(), `"delta":"hello"`) ||
		strings.Contains(rec.Body.String(), `"code":"proxy_error"`) || len(entries) != 1 || entries[0].Attempts != 2 ||
		entries[0].Retries[logstore.RetryStream] != 1 {
		t.Fatalf("status=%d body=%q calls=%d entries=%+v", rec.Code, rec.Body.String(), calls.Load(), entries)
	}
}

func TestRetryPolicyBoundedEarlyStreamDenialIsTerminal(t *testing.T) {
	tests := []struct {
		name           string
		budgetMs       int
		beforeResponse time.Duration
		wantDenied     string
	}{
		{"attempt cap", 180000, 0, string(RetryDeniedAttemptLimit)},
		{"elapsed budget", 5, 20 * time.Millisecond, string(RetryDeniedElapsedLimit)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if tc.beforeResponse > 0 {
					time.Sleep(tc.beforeResponse)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, `data: {"type":"response.created"}

`)
			}))
			maxRetries := 1 // the elapsed-budget case has retry capacity
			if tc.wantDenied == string(RetryDeniedAttemptLimit) {
				maxRetries = 0
			}
			setBoundedRetryConfig(cfg, maxRetries)
			cfg.RetryBudgetMs = tc.budgetMs
			h, _, _, _, _ := testHandler(cfg)
			h.Logs = logstore.NewStore(2)
			rec := proxyRequest(t, h, http.MethodPost, "/v1/responses", `{"model":"m1","stream":true,"input":"hello"}`, nil)
			entries := h.Logs.List()
			if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "event: error") || calls.Load() != 1 || len(entries) != 1 ||
				entries[0].Attempts != 1 || entries[0].RetryDenied != tc.wantDenied {
				t.Fatalf("status=%d body=%q calls=%d entries=%+v", rec.Code, rec.Body.String(), calls.Load(), entries)
			}
		})
	}
}

func TestRetryPolicyBudgetDoesNotCutOffHealthyStream(t *testing.T) {
	var calls atomic.Int32
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.output_text.delta","delta":"hello"}

`)
		w.(http.Flusher).Flush()
		time.Sleep(20 * time.Millisecond)
		_, _ = io.WriteString(w, `data: {"type":"response.completed"}

`)
	}))
	setBoundedRetryConfig(cfg, 1)
	cfg.RetryBudgetMs = 5
	h, _, _, _, _ := testHandler(cfg)
	h.Logs = logstore.NewStore(2)
	rec := proxyRequest(t, h, http.MethodPost, "/v1/responses", `{"model":"m1","stream":true,"input":"hello"}`, nil)
	entries := h.Logs.List()
	if rec.Code != http.StatusOK || calls.Load() != 1 || len(entries) != 1 || entries[0].RetryDenied != "" ||
		!strings.Contains(rec.Body.String(), `"delta":"hello"`) || !strings.Contains(rec.Body.String(), "response.completed") {
		t.Fatalf("status=%d body=%q calls=%d entries=%+v", rec.Code, rec.Body.String(), calls.Load(), entries)
	}
}

func TestRetryPolicyBoundedPreparationCanExhaustBudgetBeforeWait(t *testing.T) {
	start := time.Now()
	now := start
	cfg := &config.Config{
		RetryPolicy: "bounded", MaxRetries: 1, RetryDelayMs: 0,
		RetryBudgetMs: 1000, RetryMaxDelayMs: 1000,
	}
	h := &Handler{Cfg: cfg}
	metrics := &requestMetrics{start: start, attempts: 1, now: func() time.Time { return now }}
	ctx := context.Background()
	result := h.scheduleRetry(ctx, metrics, 0, nil, false,
		func() { now = start.Add(time.Second) })
	if result != retryScheduleDenied || metrics.retryDenied != string(RetryDeniedElapsedLimit) {
		t.Fatalf("schedule result=%v denial=%q", result, metrics.retryDenied)
	}
}

func TestRetryPolicyBoundedLateWakeupRechecks(t *testing.T) {
	start := time.Now()
	var clockCalls atomic.Int32
	cfg := &config.Config{
		RetryPolicy: "bounded", MaxRetries: 1, RetryDelayMs: 1,
		RetryBudgetMs: 1000, RetryMaxDelayMs: 10,
	}
	h := &Handler{Cfg: cfg}
	metrics := &requestMetrics{start: start, attempts: 1, now: func() time.Time {
		if clockCalls.Add(1) >= 3 {
			return start.Add(time.Second)
		}
		return start
	}}
	result := h.scheduleRetry(context.Background(), metrics, 0, nil, false, func() {})
	if result != retryScheduleDenied || metrics.retryDenied != string(RetryDeniedElapsedLimit) || metrics.attempts != 1 {
		t.Fatalf("result=%v denied=%q attempts=%d clockCalls=%d", result, metrics.retryDenied, metrics.attempts, clockCalls.Load())
	}
}

func TestRetryPolicyBoundedCancellationAtZeroDelayDoesNotDispatch(t *testing.T) {
	start := time.Now()
	cfg := &config.Config{
		RetryPolicy: "bounded", MaxRetries: 1, RetryDelayMs: 0,
		RetryBudgetMs: 1000, RetryMaxDelayMs: 1000,
	}
	h := &Handler{Cfg: cfg}
	metrics := &requestMetrics{start: start, attempts: 1}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result := h.scheduleRetry(ctx, metrics, 0, nil, false, nil)
	if result != retryScheduleCanceled || metrics.retryDenied != "" || metrics.attempts != 1 {
		t.Fatalf("schedule result=%v denial=%q attempts=%d", result, metrics.retryDenied, metrics.attempts)
	}
}

func TestRetryPolicyBoundedCancellationDuringWaitDoesNotDispatch(t *testing.T) {
	start := time.Now()
	cfg := &config.Config{
		RetryPolicy: "bounded", MaxRetries: 1, RetryDelayMs: 100,
		RetryBudgetMs: 1000, RetryMaxDelayMs: 100,
	}
	h := &Handler{Cfg: cfg}
	metrics := &requestMetrics{start: start, attempts: 1}
	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(5*time.Millisecond, cancel)
	defer timer.Stop()
	defer cancel()
	result := h.scheduleRetry(ctx, metrics, 0, nil, false, nil)
	if result != retryScheduleCanceled || metrics.retryDenied != "" || metrics.attempts != 1 {
		t.Fatalf("result=%v denied=%q attempts=%d", result, metrics.retryDenied, metrics.attempts)
	}
}
