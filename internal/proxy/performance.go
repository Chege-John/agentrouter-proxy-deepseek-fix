package proxy

import (
	"context"
	"strings"
	"time"

	"github.com/trefeon/agentrouter-spoof-proxy/internal/logstore"
)

type metricsContextKey struct{}

type requestMetrics struct {
	start                         time.Time
	generation, streaming, logged bool
	attempts                      int
	retries                       logstore.RetryCounts
	retryDenied                   string
	now                           func() time.Time
}

func (metrics *requestMetrics) durationMs() int64 {
	if metrics.now != nil {
		return metrics.now().Sub(metrics.start).Milliseconds()
	}
	return time.Since(metrics.start).Milliseconds()
}

func (metrics *requestMetrics) currentTime() time.Time {
	if metrics.now != nil {
		return metrics.now()
	}
	return time.Now()
}

// isGenerationRequest identifies the public model generation endpoints after
// URL query parameters and the legacy /messages alias are normalized.
func isGenerationRequest(method, path string) bool {
	if method != "POST" {
		return false
	}
	path = strings.SplitN(path, "?", 2)[0]
	switch path {
	case "/v1/chat/completions", "/v1/completions", "/v1/messages", "/messages", "/v1/responses":
		return true
	default:
		return false
	}
}

func (h *Handler) logRequestEntry(ctx context.Context, entry logstore.Entry) {
	if metrics, ok := ctx.Value(metricsContextKey{}).(*requestMetrics); ok {
		if metrics.logged {
			return
		}
		metrics.logged = true
		entry.Generation = metrics.generation && metrics.attempts > 0
		entry.Streaming = metrics.streaming
		entry.Attempts = metrics.attempts
		entry.Retries = metrics.retries
		entry.RetryDenied = metrics.retryDenied
		if entry.Time.IsZero() {
			entry.Time = time.Now()
		}
		// Performance duration ends when the response has been fully copied or
		// flushed to the client. Existing recorder/health durations are kept on
		// their original upstream-completion clock.
		entry.DurationMs = metrics.durationMs()
		switch entry.Error {
		case "client_disconnected":
			entry.Outcome = "client_cancelled"
		case "client_write_failed":
			entry.Outcome = "client_write_failure"
		case responseUnverified:
			entry.Outcome = "unverified"
		default:
			if entry.Error != "" || entry.Status >= 400 {
				entry.Outcome = "failure"
			} else {
				entry.Outcome = "success"
			}
		}
		if entry.Generation {
			h.Log.Info("request complete", "model", entry.Model, "outcome", entry.Outcome, "duration_ms", entry.DurationMs,
				"first_output_ms", entry.FirstOutputMs, "attempts", entry.Attempts, "retry_reasons", entry.Retries.Reasons(),
				"retry_denied", entry.RetryDenied, "error_delivery_failed", entry.ErrorDeliveryFailed)
		}
	}
	h.logEntry(entry)
}
