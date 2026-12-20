package proxy

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/trefeon/agentrouter-spoof-proxy/internal/logstore"
)

func TestIsGenerationRequest(t *testing.T) {
	tests := []struct {
		method, path string
		want         bool
	}{
		{"POST", "/v1/chat/completions", true},
		{"POST", "/v1/chat/completions?stream=true", true},
		{"POST", "/v1/completions?foo=bar", true},
		{"POST", "/v1/messages?beta=true", true},
		{"POST", "/messages?beta=true", true},
		{"POST", "/v1/responses", true},
		{"POST", "/v1/responses?stream=true", true},
		{"POST", "/v1/responses/compact", false},
		{"POST", "/v1/responses/compact?foo=bar", false},
		{"GET", "/v1/chat/completions", false},
		{"POST", "/v1/models", false},
	}
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			if got := isGenerationRequest(tt.method, tt.path); got != tt.want {
				t.Fatalf("isGenerationRequest() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLogRequestEntryMeasuresUntilTerminalRecord(t *testing.T) {
	cfg := testUpstream(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	h, _, _, _, _ := testHandler(cfg)
	h.Logs = logstore.NewStore(4)
	start := time.Unix(100, 0)
	var elapsed atomic.Int64
	metrics := &requestMetrics{
		start: start, generation: true, streaming: true, attempts: 1,
		now: func() time.Time { return start.Add(time.Duration(elapsed.Load()) * time.Millisecond) },
	}
	ctx := context.WithValue(context.Background(), metricsContextKey{}, metrics)
	firstOutput := int64(270)
	elapsed.Store(500)
	h.logRequestEntry(ctx, logstore.Entry{Model: "m1", Status: http.StatusOK, DurationMs: 1, FirstOutputMs: &firstOutput})
	entries := h.Logs.List()
	if len(entries) != 1 {
		t.Fatalf("got %d entries, want 1", len(entries))
	}
	entry := entries[0]
	if entry.DurationMs != 500 || entry.FirstOutputMs == nil || *entry.FirstOutputMs != 270 || *entry.FirstOutputMs > entry.DurationMs {
		t.Fatalf("inconsistent measured latencies: duration=%d first=%v", entry.DurationMs, entry.FirstOutputMs)
	}
}
