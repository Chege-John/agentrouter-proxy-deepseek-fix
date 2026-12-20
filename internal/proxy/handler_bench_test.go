package proxy

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/trefeon/agentrouter-spoof-proxy/internal/config"
)

func BenchmarkHandlerRetryPolicy(b *testing.B) {
	for _, retry := range []bool{false, true} {
		name := "first_attempt_success"
		if retry {
			name = "mocked_retry_zero_wait"
		}
		b.Run(name, func(b *testing.B) {
			var upstreamCalls atomic.Int64
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				call := upstreamCalls.Add(1)
				if retry && call%2 == 1 {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = io.WriteString(w, `{"error":{"message":"temporary"}}`)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"ok":true}`)
			}))
			defer upstream.Close()
			addr := upstream.Listener.Addr().(*net.TCPAddr)
			cfg := &config.Config{
				ListenAddr: "127.0.0.1", TargetProto: "http", TargetHost: "127.0.0.1", TargetPort: addr.Port,
				RequestTimeoutMs: 300000, ResponseTimeoutMs: 30000,
				SSEIdleTimeoutMs: 600000, SSEChunkTimeoutMs: 30000,
				BodyUploadTimeoutMs: 60000, SlowResponseMs: 30000,
				WarmupIntervalMs: 180000, DiscoveryIntervalMs: 600000,
				MaxRetries: 1, RetryDelayMs: 0, RetryPolicy: "bounded",
				RetryBudgetMs: 180000, RetryMaxDelayMs: 10000,
				RetryOn5xx: true, StripThinkingTags: true, ModelsCSV: "m1", LogLevel: "info",
			}
			h, _, _, _, _ := testHandler(cfg)
			defer h.Client.CloseIdleConnections()
			body := []byte(`{"model":"m1","messages":[]}`)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
				request.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				h.ServeProxy(response, request)
				if response.Code != http.StatusOK {
					b.Fatalf("response status = %d; body = %s", response.Code, response.Body.String())
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(upstreamCalls.Load())/float64(b.N), "upstream_calls/op")
			if retry {
				if got := upstreamCalls.Load(); got != int64(2*b.N) {
					b.Fatalf("upstream calls = %d, want %d", got, 2*b.N)
				}
			} else if got := upstreamCalls.Load(); got != int64(b.N) {
				b.Fatalf("upstream calls = %d, want %d", got, b.N)
			}
		})
	}
}
