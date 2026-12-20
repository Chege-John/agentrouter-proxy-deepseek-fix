package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/trefeon/agentrouter-spoof-proxy/internal/auth"
	"github.com/trefeon/agentrouter-spoof-proxy/internal/config"
	"github.com/trefeon/agentrouter-spoof-proxy/internal/logstore"
	"github.com/trefeon/agentrouter-spoof-proxy/internal/models"
	"github.com/trefeon/agentrouter-spoof-proxy/internal/resilience"
)

// testUpstream starts an httptest server as the mock upstream and returns a
// config pointing at it.
func testUpstream(t *testing.T, h http.Handler) *config.Config {
	t.Helper()
	up := httptest.NewServer(h)
	t.Cleanup(up.Close)
	addr := up.Listener.Addr().(*net.TCPAddr)
	cfg := &config.Config{
		ListenAddr:  "127.0.0.1",
		TargetProto: "http",
		TargetHost:  "127.0.0.1",
		TargetPort:  addr.Port,

		RequestTimeoutMs:    300000,
		ResponseTimeoutMs:   30000,
		SSEIdleTimeoutMs:    600000,
		SSEChunkTimeoutMs:   30000,
		BodyUploadTimeoutMs: 60000,
		SlowResponseMs:      30000,
		WarmupIntervalMs:    180000,
		DiscoveryIntervalMs: 600000,
		MaxRetries:          2,
		RetryDelayMs:        1,
		RetryOn5xx:          true,
		StripThinkingTags:   true,
		ModelsCSV:           "m1,m2",
		LogLevel:            "info",
	}
	return cfg
}

// testHandler builds a Handler wired to the given upstream config with fresh
// deps. Returns the handler plus the shared deps for assertions.
func testHandler(cfg *config.Config) (*Handler, *auth.Store, *resilience.Breaker, *models.Health, *models.Recorder) {
	wafStore := auth.NewStore()
	wafStore.SetTarget(cfg.TargetProto, cfg.TargetHost, cfg.TargetPort)
	breaker := resilience.NewBreaker()
	health := models.NewHealth()
	recorder := models.NewRecorder(cfg.SlowResponseMs)
	discovery := models.NewDiscovery(cfg.StaticModelIDs())
	client := &http.Client{Transport: cfg.Transport()}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := NewHandler(cfg, wafStore, breaker, discovery, health, recorder, client, logger, nil)
	return h, wafStore, breaker, health, recorder
}

// proxyRequest runs ServeProxy against a recorder with the given method, path,
// body and headers.
func proxyRequest(t *testing.T, h *Handler, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeProxy(rec, req)
	return rec
}

func (a *Handler) assertActive(t *testing.T, want int64) {
	t.Helper()
	if got := a.Active.Load(); got != want {
		t.Errorf("Active = %d, want %d", got, want)
	}
}

// ── Tests ────────────────────────────────────────────────────────────────────

// 200 non-SSE passthrough + recorder stats.
func TestHandlerNonSSE200(t *testing.T) {
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	h, _, _, _, recorder := testHandler(cfg)
	rec := proxyRequest(t, h, http.MethodPost, "/v1/messages", `{"model":"m1","messages":[]}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if rec.Body.String() != `{"ok":true}` {
		t.Errorf("body = %q", rec.Body.String())
	}
	h.assertActive(t, 0)
	stats := recorder.Snapshot()
	if len(stats) != 1 || stats[0].Model != "m1" {
		t.Fatalf("stats = %+v", stats)
	}
	if stats[0].Requests != 1 || stats[0].Successes != 1 || stats[0].Failures != 0 {
		t.Errorf("stats = %+v, want requests=1 successes=1", stats[0])
	}
}

func TestHandlerTruncatedNonStreamingResponse(t *testing.T) {
	var calls atomic.Int32
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "1000")
		_, _ = io.WriteString(w, `{"partial":`)
		w.(http.Flusher).Flush()
	}))
	h, _, _, _, recorder := testHandler(cfg)
	downstream := httptest.NewServer(http.HandlerFunc(h.ServeProxy))
	defer downstream.Close()

	resp, err := downstream.Client().Post(downstream.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"m1"}`))
	if err == nil {
		_, err = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
	}
	if err == nil {
		t.Fatal("client received a clean response for a truncated upstream body")
	}
	downstream.Close()
	stats := recorder.Snapshot()
	if len(stats) != 1 || stats[0].Successes != 0 || stats[0].Failures != 1 || calls.Load() != 1 {
		t.Fatalf("stats = %+v, upstream calls = %d", stats, calls.Load())
	}
	h.assertActive(t, 0)
}

func TestHandlerLargeErrorPassthrough(t *testing.T) {
	body := strings.Repeat("x", maxUpstreamErrorBytes+1) + "end"
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, body)
	}))
	h, _, _, _, _ := testHandler(cfg)
	rec := proxyRequest(t, h, http.MethodPost, "/v1/chat/completions", `{"model":"m1"}`, nil)
	if rec.Code != http.StatusBadRequest || rec.Body.String() != body {
		t.Fatalf("status = %d, body length = %d, want 400 and %d bytes", rec.Code, rec.Body.Len(), len(body))
	}
}

func TestHandlerOversizedErrorDoesNotRetry(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusMethodNotAllowed, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var calls atomic.Int32
			body := strings.Repeat("x", maxUpstreamErrorBytes+1) + "end"
			cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(status)
				_, _ = io.WriteString(w, body)
			}))
			h, _, breaker, health, _ := testHandler(cfg)
			rec := proxyRequest(t, h, http.MethodPost, "/v1/responses", `{"model":"m1"}`, nil)
			if rec.Code != status || rec.Body.String() != body || calls.Load() != 1 ||
				breaker.ConsecutiveFails() != 0 || !health.IsHealthy("m1") {
				t.Fatalf("status=%d bytes=%d calls=%d breaker=%d healthy=%t", rec.Code, rec.Body.Len(),
					calls.Load(), breaker.ConsecutiveFails(), health.IsHealthy("m1"))
			}
		})
	}
}

func TestHandlerFixedLengthInterruptedSSE(t *testing.T) {
	partial := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n"
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, partial)
	}))
	h, _, breaker, _, _ := testHandler(cfg)
	breaker.RecordFailure()
	server := httptest.NewServer(http.HandlerFunc(h.ServeProxy))
	defer server.Close()
	resp, err := server.Client().Post(server.URL+"/v1/responses", "application/json",
		strings.NewReader(`{"model":"m1","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil || !strings.HasPrefix(string(data), partial) || !strings.Contains(string(data), "event: error") {
		t.Fatalf("body = %q, error = %v", data, err)
	}
	if breaker.ConsecutiveFails() != 1 {
		t.Fatalf("incomplete response reset the breaker, failures = %d", breaker.ConsecutiveFails())
	}
}

func TestHandlerStreamingResponseAccounting(t *testing.T) {
	for _, tc := range []struct {
		name, path, contentType, body, lastError string
		success, empty                           bool
	}{
		{"JSON fallback", "/v1/responses", "application/json; charset=utf-8", `{"id":"resp_ok","status":"completed","output":[]}`, "", true, false},
		{"multiline completion", "/v1/responses", "text/event-stream", "data: {\"type\":\ndata: \"response.completed\", \"error\":\ndata: null\ndata: }\n\n", "", true, false},
		{"Anthropic error", "/v1/messages", "text/event-stream", "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\"}}\n\n", "error", false, false},
		{"Chat error before DONE", "/v1/chat/completions", "text/event-stream", "data: {\"error\":{\"message\":\"overloaded\"}}\n\ndata: [DONE]\n\n", "error", false, false},
		{"keepalive only", "/v1/chat/completions", "text/event-stream", ": keepalive\n\n", "empty_stream", false, true},
		{"failed JSON", "/v1/responses", "application/json", `{"object":"response","status":"failed","error":{"message":"failed"}}`, "response.failed", false, false},
		{"incomplete JSON", "/v1/responses", "application/json", `{"object":"response","status":"incomplete","output":[]}`, "response.incomplete", false, false},
		{"cancelled JSON", "/v1/responses", "application/json", `{"object":"response","status":"cancelled"}`, "response.cancelled", false, false},
		{"Chat truncated", "/v1/chat/completions", "text/event-stream", "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\ndata: {\"choices\":[", "truncated_stream", false, false},
		{"Anthropic truncated", "/v1/messages", "text/event-stream", "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"text\":\"partial\"}}\n\n", "truncated_stream", false, false},
		{"Chat finish reason only", "/v1/chat/completions", "text/event-stream", "data: {\"choices\":[{\"index\":0,\"finish_reason\":\"stop\"}]}\n\n", "empty_stream", false, true},
		{"Chat tool call", "/v1/chat/completions", "text/event-stream", "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"id\":\"call_1\"}]},\"finish_reason\":\"tool_calls\"}]}\n\n", "", true, false},
		{"Chat DONE only", "/v1/chat/completions", "text/event-stream", "data: [DONE]\n\n", "empty_stream", false, true},
		{"Responses metadata then DONE", "/v1/responses", "text/event-stream", "data: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"message\",\"content\":[]}}\n\ndata: [DONE]\n\n", "empty_stream", false, true},
		{"Responses reasoning only", "/v1/responses", "text/event-stream", "data: {\"type\":\"response.reasoning_summary_text.delta\",\"delta\":\"thinking\"}\n\ndata: [DONE]\n\n", "", true, false},
		{"malformed JSON", "/v1/responses", "application/json", `{"status":"failed",`, "invalid_json_response", false, false},
		{"oversized JSON", "/v1/responses", "application/json", `{"status":"failed","output":"` + strings.Repeat("x", maxUsageCapture) + `"}`, responseUnverified, false, false},
		{"Responses initialization then DONE", "/v1/responses", "text/event-stream", "data: {\"type\":\"response.created\"}\n\ndata: [DONE]\n\n", "empty_stream", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", tc.contentType)
				_, _ = io.WriteString(w, tc.body)
			}))
			h, _, breaker, _, recorder := testHandler(cfg)
			h.Logs = logstore.NewStore(2)
			breaker.RecordFailure()
			rec := proxyRequest(t, h, http.MethodPost, tc.path, `{"model":"m1","stream":true}`, nil)
			expectedBody := tc.body
			if tc.lastError == "truncated_stream" {
				expectedBody += SSEErrorFrame(StreamFormatForPath(tc.path), tc.lastError)
			}
			if tc.name == "Chat truncated" {
				// Assert that the final partial JSON is never sent or joined to the error.
				expectedBody = strings.SplitN(tc.body, "\n\n", 2)[0] + "\n\n" +
					SSEErrorFrame(StreamFormatForPath(tc.path), tc.lastError)
			}
			if rec.Code != http.StatusOK || rec.Body.String() != expectedBody || calls.Load() != 1 {
				t.Fatalf("status=%d body=%q calls=%d", rec.Code, rec.Body.String(), calls.Load())
			}
			stats := recorder.Snapshot()
			if len(stats) != 1 {
				t.Fatalf("stats = %+v", stats)
			}
			wantSuccess, wantFailure := 0, 1
			if tc.success {
				wantSuccess, wantFailure = 1, 0
			}
			s := stats[0]
			wantRecordedFailure, wantRecordedError := wantFailure, tc.lastError
			if tc.lastError == responseUnverified {
				wantRecordedFailure, wantRecordedError = 0, ""
			}
			if s.Successes != wantSuccess || s.Failures != wantRecordedFailure || s.LastError != wantRecordedError ||
				(s.EmptyOutputs == 1) != tc.empty || breaker.ConsecutiveFails() != int64(wantFailure) {
				t.Fatalf("stats=%+v breaker failures=%d", s, breaker.ConsecutiveFails())
			}
			entries := h.Logs.List()
			wantLevel, wantStatus := logstore.LevelError, http.StatusBadGateway
			if tc.success {
				wantLevel, wantStatus = logstore.LevelInfo, http.StatusOK
			} else if tc.lastError == responseUnverified {
				wantStatus = http.StatusOK
			}
			if len(entries) != 1 || entries[0].Level != wantLevel || entries[0].Status != wantStatus ||
				entries[0].Error != tc.lastError {
				t.Fatalf("dashboard entries = %+v", entries)
			}
		})
	}
}

func TestHandlerConcurrentMixedResponses(t *testing.T) {
	const concurrency = 16
	const completed = "data: {\"type\":\"response.completed\"}\n\n"
	const jsonBody = `{"ok":true}`
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("format") == "sse" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, completed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, jsonBody)
	}))
	h, _, _, _, recorder := testHandler(cfg)
	server := httptest.NewServer(http.HandlerFunc(h.ServeProxy))
	defer server.Close()
	var clients sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < concurrency; i++ {
		path, expected := "/v1/responses", jsonBody
		if i%2 == 0 {
			path, expected = "/v1/responses?format=sse", completed
		}
		clients.Add(1)
		go func() {
			defer clients.Done()
			<-start
			resp, err := server.Client().Post(server.URL+path, "application/json", strings.NewReader(`{"model":"m1"}`))
			if err != nil {
				t.Error(err)
				return
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != http.StatusOK || string(body) != expected {
				t.Errorf("%s: status = %d, body = %q, error = %v", path, resp.StatusCode, body, err)
			}
		}()
	}
	close(start)
	clients.Wait()
	server.Close()
	stats := recorder.Snapshot()
	if len(stats) != 1 || stats[0].Successes != concurrency || stats[0].Failures != 0 {
		t.Fatalf("stats = %+v", stats)
	}
	h.assertActive(t, 0)
}

// SSE 200: upstream streams events then hangs up; the pump injects an abnormal
// finish (error frame + EOM) and records upstream_closed.
func TestHandlerSSEUpstreamClosed(t *testing.T) {
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: hi\n\n")
		fl.Flush()
		// Abruptly close the connection mid-stream (truncated body).
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	h, _, breaker, _, recorder := testHandler(cfg)
	rec := proxyRequest(t, h, http.MethodPost, "/v1/chat/completions", `{"model":"m1","stream":true,"messages":[]}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (headers already sent)", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "data: hi\n\n") {
		t.Errorf("missing streamed event: %q", body)
	}
	if !strings.Contains(body, `"type":"proxy_error"`) {
		t.Errorf("missing error frame: %q", body)
	}
	if !strings.HasSuffix(body, "\ndata: [DONE]\n\n") {
		t.Errorf("missing OpenAI EOM tail: %q", body)
	}
	stats := recorder.Snapshot()
	if len(stats) != 1 || stats[0].LastError != "upstream_closed" {
		t.Fatalf("stats = %+v, want error upstream_closed", stats)
	}
	if stats[0].Failures != 1 || stats[0].UpstreamErrors != 1 {
		t.Errorf("stats = %+v", stats[0])
	}
	if breaker.ConsecutiveFails() != 0 {
		t.Errorf("breaker consecutive fails = %d, want 0 (200 response)", breaker.ConsecutiveFails())
	}
}

// WAF 403 block on first attempt → warmup + cookie refresh + retry succeeds.
func TestHandlerWafRetry(t *testing.T) {
	var mu atomic.Int64
	var secondCookie string
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := mu.Add(1)
		if n == 1 && r.URL.Path == "/v1/messages" {
			// WAF block page with a rotated cookie.
			w.Header().Set("Set-Cookie", "acw_tc=first; Path=/")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `<html>alicdn block_message waf.js</html>`)
			return
		}
		if n == 2 && r.URL.Path == "/" {
			// Warmup GET / returns a fresh cookie.
			w.Header().Set("Set-Cookie", "acw_tc=second; Path=/")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "ok")
			return
		}
		if n >= 3 && r.URL.Path == "/v1/messages" {
			secondCookie = r.Header.Get("Cookie")
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true}`)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	h, wafStore, _, _, _ := testHandler(cfg)
	rec := proxyRequest(t, h, http.MethodPost, "/v1/messages", `{"model":"m1","messages":[]}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 after WAF retry", rec.Code)
	}
	if rec.Body.String() != `{"ok":true}` {
		t.Errorf("body = %q", rec.Body.String())
	}
	if mu.Load() < 3 {
		t.Errorf("upstream calls = %d, want >= 3 (block + warmup + retry)", mu.Load())
	}
	if secondCookie == "" || !strings.Contains(secondCookie, "acw_tc=second") {
		t.Errorf("retry did not carry refreshed WAF cookie, got %q", secondCookie)
	}
	if !strings.Contains(wafStore.Get(), "acw_tc=second") {
		t.Errorf("WAF store did not capture refreshed cookie: %q", wafStore.Get())
	}
}

// 5xx with RetryOn5xx=true retries until 200.
func TestHandler5xxRetry(t *testing.T) {
	var mu atomic.Int64
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mu.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	h, _, breaker, health, recorder := testHandler(cfg)
	rec := proxyRequest(t, h, http.MethodPost, "/v1/messages", `{"model":"m1","messages":[]}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if mu.Load() != 2 {
		t.Errorf("upstream calls = %d, want 2", mu.Load())
	}
	if breaker.ConsecutiveFails() != 0 {
		t.Errorf("breaker fails = %d, want 0 (success reset)", breaker.ConsecutiveFails())
	}
	if !health.IsHealthy("m1") {
		t.Error("model must stay healthy after retry succeeded")
	}
	stats := recorder.Snapshot()
	if len(stats) != 1 || stats[0].Successes != 1 {
		t.Errorf("stats = %+v", stats)
	}
}

// 5xx with RetryOn5xx=false passes through once (no retry).
func TestHandler5xxNoRetry(t *testing.T) {
	var mu atomic.Int64
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":"up"}`)
	}))
	cfg.RetryOn5xx = false
	h, _, breaker, health, recorder := testHandler(cfg)
	rec := proxyRequest(t, h, http.MethodPost, "/v1/messages", `{"model":"m1","messages":[]}`, nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if mu.Load() != 1 {
		t.Errorf("upstream calls = %d, want 1", mu.Load())
	}
	if breaker.ConsecutiveFails() != 1 {
		t.Errorf("breaker fails = %d, want 1", breaker.ConsecutiveFails())
	}
	if health.IsHealthy("m1") {
		t.Error("model must be marked failed after final 5xx")
	}
	stats := recorder.Snapshot()
	if len(stats) != 1 || stats[0].Failures != 1 || stats[0].UpstreamErrors != 1 {
		t.Errorf("stats = %+v", stats)
	}
}

// Transport error (upstream closes immediately) retries then 502.
func TestHandlerTransportErrorRetries(t *testing.T) {
	var mu atomic.Int64
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Add(1)
		// Hijack and close without writing a response → transport EOF.
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	cfg.RetryDelayMs = 1
	h, _, breaker, health, recorder := testHandler(cfg)
	rec := proxyRequest(t, h, http.MethodPost, "/v1/messages", `{"model":"m1","messages":[]}`, nil)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	if mu.Load() < 2 {
		t.Errorf("upstream calls = %d, want retries (>= 2)", mu.Load())
	}
	// Only the final failure counts toward the circuit (retries don't).
	if breaker.ConsecutiveFails() != 1 {
		t.Errorf("breaker fails = %d, want 1 (final attempt only)", breaker.ConsecutiveFails())
	}
	if health.IsHealthy("m1") {
		t.Error("model must be marked failed after transport error")
	}
	stats := recorder.Snapshot()
	if len(stats) != 1 || stats[0].Failures != 1 {
		t.Errorf("stats = %+v", stats)
	}
	var payload map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &payload)
	errObj, _ := payload["error"].(map[string]any)
	if errObj["code"] != "proxy_error" {
		t.Errorf("error code = %v, want proxy_error", errObj["code"])
	}
}

// Transport timeout (upstream that never responds) → 504 timeout.
func TestHandlerTransportTimeout(t *testing.T) {
	// A listener that accepts but never responds.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			// Never read or write: the client request hangs until timeout.
			go func(c net.Conn) { time.Sleep(5 * time.Second); _ = c.Close() }(conn)
		}
	}()

	cfg := &config.Config{
		ListenAddr: "127.0.0.1", TargetProto: "http",
		TargetHost: "127.0.0.1", TargetPort: ln.Addr().(*net.TCPAddr).Port,
		RequestTimeoutMs: 300000, ResponseTimeoutMs: 100, // 100ms adaptive
		SSEIdleTimeoutMs: 600000, SSEChunkTimeoutMs: 30000,
		BodyUploadTimeoutMs: 60000, SlowResponseMs: 30000,
		WarmupIntervalMs: 180000, DiscoveryIntervalMs: 600000,
		MaxRetries: 0, RetryDelayMs: 1, RetryOn5xx: true,
		StripThinkingTags: true, ModelsCSV: "m1", LogLevel: "info",
	}
	h, _, _, _, recorder := testHandler(cfg)
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader([]byte(`{"model":"m1"}`)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	start := time.Now()
	h.ServeProxy(rec, req)
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504 (took %s)", rec.Code, time.Since(start))
	}
	var payload map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &payload)
	errObj, _ := payload["error"].(map[string]any)
	if errObj["code"] != "timeout" {
		t.Errorf("error code = %v, want timeout", errObj["code"])
	}
	stats := recorder.Snapshot()
	if len(stats) != 1 || stats[0].LastError != "timeout" {
		t.Errorf("stats = %+v", stats)
	}
}

// Content-Length > 20MB → 413 immediately, upstream never called.
func TestHandlerOversizedBody(t *testing.T) {
	var mu atomic.Int64
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	h, _, _, _, _ := testHandler(cfg)
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.ContentLength = MaxBodySize + 1
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeProxy(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", rec.Code)
	}
	if mu.Load() != 0 {
		t.Errorf("upstream called %d times, want 0", mu.Load())
	}
	var payload map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &payload)
	errObj, _ := payload["error"].(map[string]any)
	if errObj["code"] != "payload_too_large" {
		t.Errorf("error code = %v", errObj["code"])
	}
	h.assertActive(t, 0)
}

// 429 → model exhausted (locked), breaker untouched.
func TestHandler429RateLimit(t *testing.T) {
	var mu atomic.Int64
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":"rate limited"}`)
	}))
	h, _, breaker, health, recorder := testHandler(cfg)
	rec := proxyRequest(t, h, http.MethodPost, "/v1/messages", `{"model":"m1","messages":[]}`, nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	if health.IsHealthy("m1") {
		t.Error("model must be locked out after 429")
	}
	if breaker.ConsecutiveFails() != 0 {
		t.Errorf("breaker fails = %d, want 0 (429 never opens circuit)", breaker.ConsecutiveFails())
	}
	stats := recorder.Snapshot()
	if len(stats) != 1 || stats[0].RateLimits != 1 || stats[0].Failures != 1 {
		t.Errorf("stats = %+v", stats)
	}
}

// Circuit open → 503 before any upstream work.
func TestHandlerCircuitOpen(t *testing.T) {
	var mu atomic.Int64
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	h, _, breaker, _, _ := testHandler(cfg)
	for i := 0; i < 5; i++ {
		breaker.RecordFailure()
	}
	rec := proxyRequest(t, h, http.MethodPost, "/v1/messages", `{"model":"m1"}`, nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if mu.Load() != 0 {
		t.Errorf("upstream called %d times, want 0", mu.Load())
	}
	var payload map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &payload)
	errObj, _ := payload["error"].(map[string]any)
	if errObj["code"] != "circuit_open" {
		t.Errorf("error code = %v", errObj["code"])
	}
	h.assertActive(t, 0)
}

// Client Authorization + x-api-key forwarded; other client headers are not.
func TestHandlerHeaderForwarding(t *testing.T) {
	var gotAuth, gotAPIKey, gotContentType, gotAnthropicVersion string
	var gotCustom string
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAPIKey = r.Header.Get("x-api-key")
		gotContentType = r.Header.Get("Content-Type")
		gotAnthropicVersion = r.Header.Get("Anthropic-Version")
		gotCustom = r.Header.Get("X-Custom-Secret")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	}))
	h, _, _, _, _ := testHandler(cfg)
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader([]byte(`{"model":"m1"}`)))
	req.Header.Set("Authorization", "Bearer client-token")
	req.Header.Set("x-api-key", "client-key")
	req.Header.Set("X-Custom-Secret", "do-not-forward")
	req.Header.Set("Content-Type", "text/plain")
	rec := httptest.NewRecorder()
	h.ServeProxy(rec, req)

	if gotAuth != "Bearer client-token" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if gotAPIKey != "client-key" {
		t.Errorf("x-api-key = %q", gotAPIKey)
	}
	if gotContentType != "application/json" {
		t.Errorf("Content-Type = %q, want application/json (client content-type must not pass through)", gotContentType)
	}
	if gotAnthropicVersion == "" {
		t.Error("Anthropic-Version spoof header missing on /v1/messages")
	}
	if gotCustom != "" {
		t.Errorf("X-Custom-Secret leaked upstream: %q", gotCustom)
	}
}

// Non-200 passthrough forwards status + body.
func TestHandlerNon200Passthrough(t *testing.T) {
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"bad input"}`)
	}))
	h, _, breaker, _, recorder := testHandler(cfg)
	rec := proxyRequest(t, h, http.MethodPost, "/v1/messages", `{"model":"m1","messages":[]}`, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if rec.Body.String() != `{"error":"bad input"}` {
		t.Errorf("body = %q", rec.Body.String())
	}
	if breaker.ConsecutiveFails() != 0 {
		t.Errorf("breaker fails = %d, want 0 (4xx neither fails nor resets)", breaker.ConsecutiveFails())
	}
	stats := recorder.Snapshot()
	if len(stats) != 1 || stats[0].Failures != 1 || stats[0].LastError != "http_400" {
		t.Errorf("stats = %+v", stats)
	}
}

type delayedResponseRecorder struct {
	*httptest.ResponseRecorder
	delay time.Duration
}

func (w *delayedResponseRecorder) Write(p []byte) (int, error) {
	time.Sleep(w.delay)
	return w.ResponseRecorder.Write(p)
}

func TestNon200DurationIncludesDownstreamBodyWrite(t *testing.T) {
	const delay = 35 * time.Millisecond
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":"rate limited"}`)
	}))
	h, _, _, _, _ := testHandler(cfg)
	h.Logs = logstore.NewStore(4)
	w := &delayedResponseRecorder{ResponseRecorder: httptest.NewRecorder(), delay: delay}
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m1"}`))
	h.ServeProxy(w, r)
	entries := h.Logs.List()
	if len(entries) != 1 || entries[0].Status != http.StatusTooManyRequests || entries[0].DurationMs < delay.Milliseconds() {
		t.Fatalf("duration did not include downstream error body write, entries=%+v", entries)
	}
}

type errorDeliveryWriter struct {
	*httptest.ResponseRecorder
	fail     bool
	finished time.Time
}

func (w *errorDeliveryWriter) Write(p []byte) (int, error) {
	time.Sleep(10 * time.Millisecond)
	defer func() { w.finished = time.Now() }()
	if w.fail {
		return 0, io.ErrClosedPipe
	}
	return w.ResponseRecorder.Write(p)
}

func TestForwardedErrorDelivery(t *testing.T) {
	for _, status := range []int{400, 403, 405, 429, 503, 413} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			body := "rejected"
			if status == 413 {
				body = strings.Repeat("x", maxUpstreamErrorBytes+100)
			}
			cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, body)
			}))
			cfg.MaxRetries = 0
			for _, fail := range []bool{false, true} {
				h, _, _, _, _ := testHandler(cfg)
				h.Logs = logstore.NewStore(4)
				w := &errorDeliveryWriter{ResponseRecorder: httptest.NewRecorder(), fail: fail}
				func() {
					if fail && status == 413 {
						defer func() {
							if recover() != http.ErrAbortHandler {
								t.Fatal("expected oversized write abort")
							}
						}()
					}
					h.ServeProxy(w, httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"m1"}`)))
				}()
				entries := h.Logs.List()
				if w.Code != status || (!fail && w.Body.String() != body) || len(entries) != 1 {
					t.Fatalf("wire=%d bytes=%d entries=%+v", w.Code, w.Body.Len(), entries)
				}
				e := entries[0]
				if e.Outcome != "failure" || e.Error != "http_"+strconv.Itoa(status) || e.Status != status || e.ErrorDeliveryFailed != fail || e.Time.Before(w.finished) {
					t.Fatalf("fail=%v entry=%+v", fail, e)
				}
				m := logstore.SummarizePerformance(entries).Models[0]
				if m.Requests != 1 || m.Failures != 1 || m.ClientFailures != 0 || (m.ErrorDeliveryFailures == 1) != fail || m.SuccessRate == nil || *m.SuccessRate != 0 {
					t.Fatalf("fail=%v summary=%+v", fail, m)
				}
			}
		})
	}
}

func TestGeneratedErrorDelivery(t *testing.T) {
	for _, status := range []int{0, 400, 403, 405} {
		for _, fail := range []bool{false, true} {
			cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if status == 0 {
					panic(http.ErrAbortHandler)
				}
				w.Header().Set("Content-Length", "500")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, "partial")
			}))
			cfg.MaxRetries = 0
			h, _, _, _, _ := testHandler(cfg)
			h.Logs = logstore.NewStore(4)
			w := &errorDeliveryWriter{ResponseRecorder: httptest.NewRecorder(), fail: fail}
			h.ServeProxy(w, httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"m1"}`)))
			entries := h.Logs.List()
			if len(entries) != 1 || w.Code != 502 || w.finished.IsZero() {
				t.Fatalf("status=%d fail=%v wire=%d entries=%+v", status, fail, w.Code, entries)
			}
			e := entries[0]
			if e.Time.Before(w.finished) || e.DurationMs < 10 || e.ErrorDeliveryFailed != fail ||
				e.Outcome != "failure" || e.Error == "" || (status != 0 && e.Error != "upstream_response_error") {
				t.Fatalf("status=%d fail=%v entry=%+v", status, fail, e)
			}
			m := logstore.SummarizePerformance(entries).Models[0]
			if m.Requests != 1 || m.Failures != 1 || m.ClientFailures != 0 || (m.ErrorDeliveryFailures == 1) != fail {
				t.Fatalf("status=%d fail=%v summary=%+v", status, fail, m)
			}
		}
	}
}

func TestOversizedErrorReadFailure(t *testing.T) {
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "2000000")
		w.WriteHeader(413)
		_, _ = io.WriteString(w, strings.Repeat("x", maxUpstreamErrorBytes+100))
	}))
	h, _, _, _, _ := testHandler(cfg)
	h.Logs = logstore.NewStore(4)
	defer func() {
		if v := recover(); v != http.ErrAbortHandler {
			t.Fatalf("expected truncated response abort, got %v", v)
		}
		entries := h.Logs.List()
		if len(entries) != 1 || entries[0].Error != "upstream_response_error" || entries[0].Outcome != "failure" {
			t.Fatalf("entries=%+v", entries)
		}
	}()
	proxyRequest(t, h, "POST", "/v1/responses", `{"model":"m1"}`, nil)
}

func TestGenerationNoContentIsUnverified(t *testing.T) {
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	h, _, _, _, _ := testHandler(cfg)
	h.Logs = logstore.NewStore(4)
	proxyRequest(t, h, http.MethodPost, "/v1/chat/completions", `{"model":"m1"}`, nil)
	entries := h.Logs.List()
	if len(entries) != 1 || entries[0].Outcome != "unverified" {
		t.Fatalf("204 generation response should be unverified, entries=%+v", entries)
	}
	summary := logstore.SummarizePerformance(entries)
	if len(summary.Models) != 1 || summary.Models[0].SuccessRate != nil || summary.Models[0].Unverified != 1 {
		t.Fatalf("204 generation response affected success rate: %+v", summary)
	}
}

// A non-WAF 403/405 must NOT count as a circuit-breaker failure: 4xx is a
// client-side rejection (e.g. expired API key), not an upstream outage.
// Regression: handleWafResponse used to RecordFailure on any non-WAF
// 403/405, so five such responses opened the circuit and 503'd all traffic.
func TestHandlerNonWaf4xxDoesNotTripBreaker(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusMethodNotAllowed} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"error":"not authorized"}`) // no WAF markers
			}))
			h, _, breaker, _, _ := testHandler(cfg)
			for i := 0; i < 6; i++ {
				rec := proxyRequest(t, h, http.MethodPost, "/v1/messages", `{"model":"m1","messages":[]}`, nil)
				if rec.Code != status {
					t.Fatalf("request %d: status = %d, want %d", i, rec.Code, status)
				}
				if breaker.IsOpen() {
					t.Fatalf("request %d: circuit opened on a non-WAF %d", i, status)
				}
			}
			if fails := breaker.ConsecutiveFails(); fails != 0 {
				t.Errorf("breaker fails = %d, want 0 (non-WAF 4xx neither fails nor resets)", fails)
			}
		})
	}
}

// A deterministic content-filter 500 (sensitive_words body) must NOT penalize
// the model: no retry, no health lock, breaker neither-fails-nor-succeeds.
// The status + body pass through intact. Regression: doRequest treated every
// 5xx as an upstream outage, so a filter hit retried, locked the model out of
// /v1/models, and tripped the breaker.
func TestHandlerSensitiveWordsNoHealthPenalty(t *testing.T) {
	const sensitiveBody = `{"error":{"message":"sensitive words detected (request id: test-123)","type":"new_api_error","param":"","code":"sensitive_words_detected"}}`
	var mu atomic.Int64
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, sensitiveBody)
	}))
	// testUpstream sets RetryOn5xx=true: exactly 1 upstream POST proves the
	// filter rejection is never retried.
	h, _, breaker, health, _ := testHandler(cfg)
	rec := proxyRequest(t, h, http.MethodPost, "/v1/messages", `{"model":"m1","messages":[]}`, nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if rec.Body.String() != sensitiveBody {
		t.Errorf("body = %q, want intact passthrough", rec.Body.String())
	}
	if got := mu.Load(); got != 1 {
		t.Errorf("upstream POSTs = %d, want 1 (no retry on deterministic filter rejection)", got)
	}
	if !health.IsHealthy("m1") {
		t.Error("model must stay healthy after a content-filter rejection")
	}
	healthy := health.HealthyModels([]models.Model{{ID: "m1"}, {ID: "m2"}})
	found := false
	for _, m := range healthy {
		if m.ID == "m1" {
			found = true
		}
	}
	if !found {
		t.Error("m1 must remain in HealthyModels after a content-filter rejection")
	}
	if fails := breaker.ConsecutiveFails(); fails != 0 {
		t.Errorf("breaker fails = %d, want 0 (filter rejection neither fails nor resets)", fails)
	}
	h.assertActive(t, 0)
}

// Deterministic non-outage rejections (402 quota, 503 no-channel, 400
// content-blocked) are passed to the caller for fallback: never retried,
// never a health mark, never a breaker failure.
func TestHandlerDeterministicNoHealthPenalty(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"402 budget quota", http.StatusPaymentRequired, `{"error":{"message":"Budget pool quota has been exhausted.","type":"new_api_error"}}`},
		{"503 no channel", http.StatusServiceUnavailable, `{"error":{"message":"当前分组 default 下对于模型 glm-5.3 无可用渠道","type":"new_api_error"}}`},
		{"400 content-blocked", http.StatusBadRequest, `{"error":{"code":"content-blocked","message":"content-blocked","param":"","type":"agent_router_api_error"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu atomic.Int64
			cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			// testUpstream sets RetryOn5xx=true: exactly 1 upstream POST
			// proves a deterministic rejection is never retried.
			h, _, breaker, health, _ := testHandler(cfg)
			rec := proxyRequest(t, h, http.MethodPost, "/v1/messages", `{"model":"m1","messages":[]}`, nil)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d", rec.Code, tc.status)
			}
			if rec.Body.String() != tc.body {
				t.Errorf("body = %q, want intact passthrough", rec.Body.String())
			}
			if got := mu.Load(); got != 1 {
				t.Errorf("upstream POSTs = %d, want 1 (no retry on deterministic rejection)", got)
			}
			if !health.IsHealthy("m1") {
				t.Error("model must stay healthy after an account-side rejection")
			}
			if fails := breaker.ConsecutiveFails(); fails != 0 {
				t.Errorf("breaker fails = %d, want 0 (account-side rejection neither fails nor resets)", fails)
			}
			h.assertActive(t, 0)
		})
	}
}

// Client context cancellation aborts the request without a failure response.
func TestHandlerClientDisconnect(t *testing.T) {
	// A body that blocks reading until released (simulates a slow/hanging
	// upstream that never sends a response).
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(func() {
		close(release)
		up.Close()
	})
	addr := up.Listener.Addr().(*net.TCPAddr)
	cfg := &config.Config{
		ListenAddr: "127.0.0.1", TargetProto: "http",
		TargetHost: "127.0.0.1", TargetPort: addr.Port,
		RequestTimeoutMs: 300000, ResponseTimeoutMs: 30000,
		SSEIdleTimeoutMs: 600000, SSEChunkTimeoutMs: 30000,
		BodyUploadTimeoutMs: 60000, SlowResponseMs: 30000,
		WarmupIntervalMs: 180000, DiscoveryIntervalMs: 600000,
		MaxRetries: 0, RetryDelayMs: 1, RetryOn5xx: true,
		StripThinkingTags: true, ModelsCSV: "m1", LogLevel: "info",
	}
	h, _, breaker, _, _ := testHandler(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader([]byte(`{"model":"m1"}`)))
	req = req.WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		h.ServeProxy(rec, req)
		close(done)
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ServeProxy did not return after client disconnect")
	}
	// No failure counted: a client abort is not an upstream outage.
	if breaker.ConsecutiveFails() != 0 {
		t.Errorf("breaker fails = %d, want 0", breaker.ConsecutiveFails())
	}
	if rec.Code != http.StatusOK && rec.Code != 0 {
		t.Errorf("unexpected response status %d written for disconnected client", rec.Code)
	}
}

// TestBreakerHeaderCannotDisableBreaker locks in that no request header can
// switch the circuit breaker off: an open breaker must still reject with 503.
func TestBreakerHeaderCannotDisableBreaker(t *testing.T) {
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	h, _, breaker, _, _ := testHandler(cfg)
	for i := 0; i < 5; i++ {
		breaker.RecordFailure()
	}
	if !breaker.IsOpen() {
		t.Fatal("breaker should be open after 5 failures")
	}
	rec := proxyRequest(t, h, http.MethodPost, "/v1/chat/completions", `{"model":"m1"}`, map[string]string{
		"X-Proxy-Disable-Breaker": "true",
	})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 circuit_open with header set, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "circuit_open") {
		t.Errorf("expected circuit_open body, got %s", rec.Body.String())
	}
}

// TestDisableBreakerEnvBypassesOpenCircuit verifies DISABLE_BREAKER is the only
// way to skip the open-circuit rejection.
func TestDisableBreakerEnvBypassesOpenCircuit(t *testing.T) {
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	cfg.DisableBreaker = true
	h, _, breaker, _, _ := testHandler(cfg)
	for i := 0; i < 5; i++ {
		breaker.RecordFailure()
	}
	if !breaker.IsOpen() {
		t.Fatal("breaker should be open after 5 failures")
	}
	rec := proxyRequest(t, h, http.MethodPost, "/v1/chat/completions", `{"model":"m1"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with DISABLE_BREAKER set, got %d", rec.Code)
	}
}

func TestHandlerResponsesSanitization(t *testing.T) {
	var upstreamBody []byte
	var upstreamContentLength int64
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamContentLength = r.ContentLength
		upstreamBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	h, _, _, _, _ := testHandler(cfg)
	reqBody := `{"model":"m1","store":true,"include":["reasoning.encrypted_content"],"previous_response_id":"resp_1","input":[{"type":"reasoning","id":"rs_1","encrypted_content":"secret"},{"type":"function_call","id":"fc_1","call_id":"call_1","name":"fn"},{"type":"function_call_output","call_id":"call_1","output":"done"}]}`
	rec := proxyRequest(t, h, http.MethodPost, "/v1/responses", reqBody, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if upstreamContentLength != int64(len(upstreamBody)) {
		t.Errorf("ContentLength = %d, len(body) = %d", upstreamContentLength, len(upstreamBody))
	}
	var parsed map[string]any
	if err := json.Unmarshal(upstreamBody, &parsed); err != nil {
		t.Fatalf("unmarshal upstream body: %v", err)
	}
	if parsed["store"] != false {
		t.Errorf("store = %v, want false", parsed["store"])
	}
	if _, has := parsed["include"]; has {
		t.Error("include should be removed")
	}
	if _, has := parsed["previous_response_id"]; has {
		t.Error("previous_response_id should be removed")
	}
	input, _ := parsed["input"].([]any)
	if len(input) != 2 {
		t.Fatalf("len(input) = %d, want 2", len(input))
	}
	fc := input[0].(map[string]any)
	if _, has := fc["id"]; has {
		t.Error("fc id should be removed")
	}
	if fc["call_id"] != "call_1" {
		t.Errorf("fc call_id = %v, want call_1", fc["call_id"])
	}
}

func TestHandlerResponsesTimeoutFloorAndMaxRetries(t *testing.T) {
	t.Run("timeout floor enforces >= 150s on /v1/responses when config >= 10s", func(t *testing.T) {
		cfg := &config.Config{ResponseTimeoutMs: 30000}
		h, _, _, _, _ := testHandler(cfg)
		if got := h.responseTimeout("/v1/responses", 1024); got != 150*time.Second {
			t.Errorf("responseTimeout(/v1/responses, 1KB) with 30s cfg = %v, want 150s", got)
		}
		if got := h.responseTimeout("/v1/messages", 1024); got != 30*time.Second {
			t.Errorf("responseTimeout(/v1/messages, 1KB) with 30s cfg = %v, want 30s", got)
		}
		cfgFast := &config.Config{ResponseTimeoutMs: 100}
		hFast, _, _, _, _ := testHandler(cfgFast)
		if got := hFast.responseTimeout("/v1/responses", 1024); got != 100*time.Millisecond {
			t.Errorf("responseTimeout(/v1/responses, 1KB) with 100ms test cfg = %v, want 100ms", got)
		}
	})

	t.Run("/v1/responses caps timeout retries at 1 (2 attempts total) even when MaxRetries=2", func(t *testing.T) {
		var attempts atomic.Int64
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				attempts.Add(1)
				go func(c net.Conn) { time.Sleep(2 * time.Second); _ = c.Close() }(conn)
			}
		}()

		cfg := &config.Config{
			ListenAddr: "127.0.0.1", TargetProto: "http",
			TargetHost: "127.0.0.1", TargetPort: ln.Addr().(*net.TCPAddr).Port,
			RequestTimeoutMs: 300000, ResponseTimeoutMs: 50,
			SSEIdleTimeoutMs: 600000, SSEChunkTimeoutMs: 30000,
			BodyUploadTimeoutMs: 60000, SlowResponseMs: 30000,
			WarmupIntervalMs: 180000, DiscoveryIntervalMs: 600000,
			MaxRetries: 2, RetryDelayMs: 1, RetryOn5xx: true,
			StripThinkingTags: true, ModelsCSV: "m1", LogLevel: "info",
		}
		h, _, _, _, _ := testHandler(cfg)
		rec := proxyRequest(t, h, http.MethodPost, "/v1/responses", `{"model":"m1"}`, nil)
		if rec.Code != http.StatusGatewayTimeout {
			t.Fatalf("status = %d, want 504", rec.Code)
		}
		if got := attempts.Load(); got != 2 {
			t.Errorf("attempts = %d, want 2 (1 initial + 1 retry) for /v1/responses timeout", got)
		}
	})
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestHandlerClientCanceledLogsAndNoPenalties(t *testing.T) {
	t.Run("header wait cancellation logs CLIENT CANCELED with no penalties", func(t *testing.T) {
		release := make(chan struct{})
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-release
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(func() {
			close(release)
			up.Close()
		})
		addr := up.Listener.Addr().(*net.TCPAddr)
		cfg := &config.Config{
			ListenAddr: "127.0.0.1", TargetProto: "http",
			TargetHost: "127.0.0.1", TargetPort: addr.Port,
			RequestTimeoutMs: 300000, ResponseTimeoutMs: 30000,
			SSEIdleTimeoutMs: 600000, SSEChunkTimeoutMs: 30000,
			BodyUploadTimeoutMs: 60000, SlowResponseMs: 30000,
			WarmupIntervalMs: 180000, DiscoveryIntervalMs: 600000,
			MaxRetries: 1, RetryDelayMs: 1, RetryOn5xx: true,
			ModelsCSV: "m1", LogLevel: "info",
		}
		h, _, breaker, health, recorder := testHandler(cfg)
		var logs syncBuffer
		h.Log = slog.New(slog.NewTextHandler(&logs, nil))

		ctx, cancel := context.WithCancel(context.Background())
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader([]byte(`{"model":"m1","input":"hi"}`)))
		req = req.WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			h.ServeProxy(rec, req)
			close(done)
		}()
		time.Sleep(25 * time.Millisecond)
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("ServeProxy did not return after client cancel")
		}

		out := logs.String()
		if !strings.Contains(out, "POST /v1/responses <- CLIENT CANCELED (elapsed=") {
			t.Errorf("expected CLIENT CANCELED log line, got:\n%s", out)
		}
		if breaker.ConsecutiveFails() != 0 {
			t.Errorf("breaker fails = %d, want 0", breaker.ConsecutiveFails())
		}
		if !health.IsHealthy("m1") {
			t.Error("model m1 must stay healthy on client cancel")
		}
		if stats := recorder.Snapshot(); len(stats) != 1 || stats[0].Failures != 0 || stats[0].UpstreamErrors != 0 {
			t.Errorf("stats = %+v, want 0 failures/upstream errors", stats)
		}
	})

	t.Run("mid-stream SSE cancellation logs CLIENT CANCELED with wall-clock elapsed and no penalties", func(t *testing.T) {
		streamRelease := make(chan struct{})
		cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Delay response headers to verify elapsed includes header wait.
			time.Sleep(60 * time.Millisecond)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"type\":\"response.created\"}\n\n")
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			<-streamRelease
		}))
		t.Cleanup(func() { close(streamRelease) })

		h, _, breaker, health, recorder := testHandler(cfg)
		var logs syncBuffer
		h.Log = slog.New(slog.NewTextHandler(&logs, nil))

		ctx, cancel := context.WithCancel(context.Background())
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader([]byte(`{"model":"m1","stream":true,"input":[{"type":"message","role":"user","content":"hi"}]}`)))
		req = req.WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			h.ServeProxy(rec, req)
			close(done)
		}()
		time.Sleep(90 * time.Millisecond)
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("ServeProxy did not return after mid-stream client cancel")
		}

		out := logs.String()
		if !strings.Contains(out, "REQ SHAPE items=1 kb=0 key=oc_") {
			t.Errorf("expected REQ SHAPE items=1 kb=0 key=oc_... log line, got:\n%s", out)
		}
		if !strings.Contains(out, "POST /v1/responses <- CLIENT CANCELED (elapsed=") {
			t.Errorf("expected CLIENT CANCELED log line, got:\n%s", out)
		}
		// Verify elapsed includes the 60ms header wait (>= 60ms).
		if idx := strings.Index(out, "CLIENT CANCELED (elapsed="); idx >= 0 {
			rest := out[idx+len("CLIENT CANCELED (elapsed="):]
			if end := strings.Index(rest, "ms)"); end > 0 {
				var elapsedMs int
				for _, ch := range rest[:end] {
					if ch >= '0' && ch <= '9' {
						elapsedMs = elapsedMs*10 + int(ch-'0')
					}
				}
				if elapsedMs < 60 {
					t.Errorf("CLIENT CANCELED elapsed=%dms, expected >= 60ms (wall-clock from ServeProxy)", elapsedMs)
				}
			}
		}
		if breaker.ConsecutiveFails() != 0 {
			t.Errorf("breaker fails = %d, want 0", breaker.ConsecutiveFails())
		}
		if !health.IsHealthy("m1") {
			t.Error("model m1 must stay healthy on mid-stream client cancel")
		}
		if stats := recorder.Snapshot(); len(stats) != 1 || stats[0].Failures != 0 || stats[0].UpstreamErrors != 0 {
			t.Errorf("stats = %+v, want 0 failures/upstream errors", stats)
		}
	})
}

func TestHandlerCompletionLogsTokenMetrics(t *testing.T) {
	t.Run("SSE completion logs in, out, cached, and reasoning", func(t *testing.T) {
		cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":105200,\"output_tokens\":412,\"input_tokens_details\":{\"cached_tokens\":102372},\"output_tokens_details\":{\"reasoning_tokens\":516}}}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		h, _, _, _, _ := testHandler(cfg)
		var logs syncBuffer
		h.Log = slog.New(slog.NewTextHandler(&logs, nil))

		rec := proxyRequest(t, h, http.MethodPost, "/v1/responses", `{"model":"m1","stream":true,"input":"hi"}`, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		out := logs.String()
		wantSub := "in=105200 out=412 cached=102372 reasoning=516"
		if !strings.Contains(out, wantSub) {
			t.Errorf("SSE completion log missing %q, got:\n%s", wantSub, out)
		}
	})

	t.Run("non-SSE completion logs in, out, cached, and reasoning", func(t *testing.T) {
		cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"id":"resp_1","usage":{"input_tokens":500,"output_tokens":75,"input_tokens_details":{"cached_tokens":400},"output_tokens_details":{"reasoning_tokens":30}}}`)
		}))
		h, _, _, _, _ := testHandler(cfg)
		var logs syncBuffer
		h.Log = slog.New(slog.NewTextHandler(&logs, nil))

		rec := proxyRequest(t, h, http.MethodPost, "/v1/responses", `{"model":"m1","stream":false,"input":"hi"}`, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		out := logs.String()
		wantSub := "in=500 out=75 cached=400 reasoning=30"
		if !strings.Contains(out, wantSub) {
			t.Errorf("non-SSE completion log missing %q, got:\n%s", wantSub, out)
		}
	})

	t.Run("logstore records Reasoning, ReqBytes, Attempts, CacheRead, and CacheWrite", func(t *testing.T) {
		cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":200,\"prompt_cache_hit_tokens\":800,\"completion_tokens_details\":{\"reasoning_tokens\":50}}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		h, _, _, _, _ := testHandler(cfg)
		h.Logs = logstore.NewStore(10)

		rec := proxyRequest(t, h, http.MethodPost, "/v1/chat/completions", `{"model":"deepseek-v4-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		entries := h.Logs.List()
		if len(entries) != 1 {
			t.Fatalf("logstore len = %d, want 1", len(entries))
		}
		e := entries[0]
		if e.TokensIn != 1000 || e.TokensOut != 200 || e.CacheRead != 800 || e.Reasoning != 50 || e.Attempts != 1 || e.ReqBytes <= 0 {
			t.Errorf("logstore entry = %+v, want TokensIn=1000 TokensOut=200 CacheRead=800 Reasoning=50 Attempts=1 ReqBytes>0", e)
		}
	})
}

func TestHandlerSlowThresholdReasoningAndResponses(t *testing.T) {
	cfg := &config.Config{SlowResponseMs: 30000}
	h, _, _, _, _ := testHandler(cfg)

	if got := h.slowThresholdMs("/v1/responses", 0); got != 240000 {
		t.Errorf("slowThresholdMs(/v1/responses, 0) = %d, want 240000", got)
	}
	if got := h.slowThresholdMs("/v1/chat/completions", 1200); got != 240000 {
		t.Errorf("slowThresholdMs(/v1/chat/completions, 1200) = %d, want 240000", got)
	}
	if got := h.slowThresholdMs("/v1/chat/completions", 0); got != 30000 {
		t.Errorf("slowThresholdMs(/v1/chat/completions, 0) = %d, want 30000", got)
	}

	// Verify /v1/responses stream under 240s does not degrade model even with 30s default config
	if 180000 >= h.slowThresholdMs("/v1/responses", 2000) {
		t.Error("180s reasoning stream should not exceed /v1/responses slow threshold")
	}

	// Fast test config (<10s) stays unmodified
	cfgFast := &config.Config{SlowResponseMs: 100}
	hFast, _, _, _, _ := testHandler(cfgFast)
	if got := hFast.slowThresholdMs("/v1/responses", 500); got != 100 {
		t.Errorf("slowThresholdMs with 100ms test config = %d, want 100", got)
	}
	if got := h.slowThresholdFor("/v1/chat/completions", 0, true); got != 240000 {
		t.Errorf("slowThresholdFor(/v1/chat/completions, 0, true) = %d, want 240000", got)
	}
}

func TestHandlerSessionAffinityHeadersForwarded(t *testing.T) {
	var gotSession, gotConv, gotCustom string
	cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSession = r.Header.Get("X-Session-Id")
		gotConv = r.Header.Get("Conversation-Id")
		gotCustom = r.Header.Get("X-Custom-Secret")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	}))
	h, _, _, _, _ := testHandler(cfg)
	rec := proxyRequest(t, h, http.MethodPost, "/v1/chat/completions", `{"model":"m1","messages":[]}`, map[string]string{
		"X-Session-Id":    "sess-123",
		"Conversation-Id": "conv-456",
		"X-Custom-Secret": "nope",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if gotSession != "sess-123" {
		t.Errorf("X-Session-Id = %q, want sess-123", gotSession)
	}
	if gotConv != "conv-456" {
		t.Errorf("Conversation-Id = %q, want conv-456", gotConv)
	}
	if gotCustom != "" {
		t.Errorf("X-Custom-Secret leaked upstream: %q", gotCustom)
	}
}

func TestHandlerResponsesFirstByteAndStreamRecovery(t *testing.T) {
	t.Run("usage on lifecycle event prevents replay", func(t *testing.T) {
		for _, usage := range []string{
			`{"output_tokens":7}`,
			`{"output_tokens_details":{"reasoning_tokens":3}}`,
		} {
			t.Run(usage, func(t *testing.T) {
				var calls atomic.Int32
				event := "data: {\"type\":\"response.in_progress\",\"response\":{\"usage\":" + usage + "}}\n\n"
				cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					w.Header().Set("Content-Type", "text/event-stream")
					w.Header().Set("Content-Length", "1000")
					_, _ = io.WriteString(w, event)
					w.(http.Flusher).Flush()
				}))
				h, _, _, _, recorder := testHandler(cfg)
				rec := proxyRequest(t, h, http.MethodPost, "/v1/responses", `{"model":"m1","stream":true}`, nil)
				stats := recorder.Snapshot()
				if calls.Load() != 1 || !strings.HasPrefix(rec.Body.String(), event) ||
					!strings.Contains(rec.Body.String(), "event: error") ||
					len(stats) != 1 || stats[0].Failures != 1 || stats[0].Successes != 0 {
					t.Fatalf("calls=%d body=%q stats=%+v", calls.Load(), rec.Body.String(), stats)
				}
			})
		}
	})
	t.Run("clean EOF before output retries once and records only final failure", func(t *testing.T) {
		var calls atomic.Int32
		cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"type\":\"response.created\"}\n\n")
		}))
		h, _, _, _, recorder := testHandler(cfg)
		rec := proxyRequest(t, h, http.MethodPost, "/v1/responses", `{"model":"m1","stream":true,"input":"hi"}`, nil)
		stats := recorder.Snapshot()
		if calls.Load() != 2 || len(stats) != 1 || stats[0].Failures != 1 || stats[0].Successes != 0 {
			t.Fatalf("upstream calls = %d, stats = %+v", calls.Load(), stats)
		}
		if body := rec.Body.String(); !strings.Contains(body, "empty_stream") ||
			strings.Count(body, `"response.created"`) != 1 || strings.Contains(body, "[DONE]") {
			t.Fatalf("unexpected response %q", body)
		}
		h.assertActive(t, 0)
	})

	t.Run("explicit failure is forwarded once without replay", func(t *testing.T) {
		var calls atomic.Int32
		event := "event: response.failed\ndata: {\"type\":\"response.failed\"}\n\n"
		cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, event)
		}))
		h, _, _, _, recorder := testHandler(cfg)
		rec := proxyRequest(t, h, http.MethodPost, "/v1/responses", `{"model":"m1","stream":true,"input":"hi"}`, nil)
		stats := recorder.Snapshot()
		if calls.Load() != 1 || rec.Body.String() != event || len(stats) != 1 ||
			stats[0].Failures != 1 || stats[0].Successes != 0 || stats[0].LastError != "response.failed" {
			t.Fatalf("upstream calls = %d, body = %q, stats = %+v", calls.Load(), rec.Body.String(), stats)
		}
	})

	t.Run("pre-header socket drop retries once on fresh connection without breaker penalty", func(t *testing.T) {
		var calls atomic.Int64
		var remoteAddrs [2]string
		cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			idx := calls.Add(1) - 1
			if idx < 2 {
				remoteAddrs[idx] = r.RemoteAddr
			}
			if idx == 0 {
				conn, _, err := w.(http.Hijacker).Hijack()
				if err == nil {
					_ = conn.Close()
				}
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"resp_ok"}`)
		}))
		h, _, breaker, health, _ := testHandler(cfg)
		rec := proxyRequest(t, h, http.MethodPost, "/v1/responses", `{"model":"m1","input":"hi"}`, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), `"resp_ok"`) {
			t.Errorf("body = %q, want resp_ok", rec.Body.String())
		}
		if calls.Load() != 2 {
			t.Errorf("upstream calls = %d, want 2", calls.Load())
		}
		if remoteAddrs[0] == remoteAddrs[1] {
			t.Errorf("expected fresh TCP connection on retry, got same RemoteAddr %q", remoteAddrs[0])
		}
		if breaker.ConsecutiveFails() != 0 {
			t.Errorf("breaker fails = %d, want 0", breaker.ConsecutiveFails())
		}
		if !health.IsHealthy("m1") {
			t.Error("model m1 must remain healthy")
		}
	})

	t.Run("mid-stream zero-output drop retries once on fresh connection without error frame", func(t *testing.T) {
		var calls atomic.Int64
		var remoteAddrs [2]string
		cfg := testUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			idx := calls.Add(1) - 1
			if idx < 2 {
				remoteAddrs[idx] = r.RemoteAddr
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl := w.(http.Flusher)
			if idx == 0 {
				// Only pre-output lifecycle event sent, then connection drops abruptly.
				_, _ = io.WriteString(w, "data: {\"type\":\"response.created\"}\n\n")
				fl.Flush()
				conn, _, err := w.(http.Hijacker).Hijack()
				if err == nil {
					_ = conn.Close()
				}
				return
			}
			_, _ = io.WriteString(w, "data: {\"type\":\"response.created\"}\n\n")
			_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n")
			_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":10,\"output_tokens\":2}}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			fl.Flush()
		}))
		h, _, breaker, health, _ := testHandler(cfg)
		h.Logs = logstore.NewStore(4)
		rec := proxyRequest(t, h, http.MethodPost, "/v1/responses", `{"model":"m1","stream":true,"input":"hi"}`, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		body := rec.Body.String()
		if strings.Contains(body, `"type":"proxy_error"`) {
			t.Errorf("zero-output retry should suppress proxy_error frame, got:\n%s", body)
		}
		if strings.Count(body, `"response.created"`) != 1 {
			t.Errorf("expected exactly 1 response.created event (attempt 0 buffered & discarded), got %d in:\n%s", strings.Count(body, `"response.created"`), body)
		}
		if !strings.Contains(body, `"delta":"hello"`) {
			t.Errorf("missing retried delta in body:\n%s", body)
		}
		entries := h.Logs.List()
		if len(entries) != 1 || entries[0].Attempts != 2 || entries[0].Outcome != "success" ||
			entries[0].Retries[logstore.RetryStream] != 1 || entries[0].FirstOutputMs == nil {
			t.Fatalf("unexpected retry telemetry %+v", entries)
		}
		if calls.Load() != 2 {
			t.Errorf("upstream calls = %d, want 2", calls.Load())
		}
		if remoteAddrs[0] == remoteAddrs[1] {
			t.Errorf("expected fresh TCP connection on retry, got same RemoteAddr %q", remoteAddrs[0])
		}
		if breaker.ConsecutiveFails() != 0 {
			t.Errorf("breaker fails = %d, want 0", breaker.ConsecutiveFails())
		}
		if !health.IsHealthy("m1") {
			t.Error("model m1 must remain healthy")
		}
	})
}
