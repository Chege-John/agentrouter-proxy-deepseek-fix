package logstore

import (
	"testing"
	"time"
)

func TestPerformanceRecentWindow(t *testing.T) {
	store := NewStore(500)
	store.Add(Entry{Generation: true, Attempts: 1, Model: "expired"})
	for range 493 {
		store.Add(Entry{})
	}
	start := time.Unix(100, 0)
	for i, duration := range []int64{10, 20, 30, 40, 100} {
		e := Entry{Time: start, Model: "model", Generation: true, Streaming: true,
			Attempts: 1, Outcome: "success", DurationMs: duration}
		if i == 0 {
			zero := int64(0)
			e.FirstOutputMs = &zero
			e.Attempts = 2
			e.Retries[RetryStream] = 1
		}
		store.Add(e)
	}
	store.Add(Entry{Generation: true, Attempts: 1, Model: "model", Outcome: "failure", Interrupted: true})
	store.Add(Entry{Generation: true, Attempts: 1, Model: "model", Outcome: "client"})
	result := SummarizePerformance(store.List())
	if result.Entries != 500 || len(result.Models) != 1 {
		t.Fatalf("unexpected window %+v", result)
	}
	m := result.Models[0]
	if m.Model != "model" || m.Requests != 7 || m.Failures != 1 || m.ClientFailures != 1 ||
		*m.SuccessRate != 5.0/6 || *m.Duration.Mean != 40 || *m.Duration.P50 != 30 || *m.Duration.P95 != 100 ||
		m.FirstOutput.Samples != 1 || *m.FirstOutput.P95 != 0 || m.Interrupted != 1 ||
		m.ExtraAttempts != 1 || m.Retried != 1 || m.Recovered != 1 || m.RetryReasons["early_stream"] != 1 {
		t.Fatalf("unexpected metrics %+v", m)
	}
}

func TestPerformanceSeparatesClientOutcomes(t *testing.T) {
	result := SummarizePerformance([]Entry{
		{Generation: true, Attempts: 1, Model: "m", Outcome: "client_cancelled"},
		{Generation: true, Attempts: 1, Model: "m", Outcome: "client_write_failure"},
		{Generation: true, Attempts: 1, Model: "m", Outcome: "client"},
	})
	if len(result.Models) != 1 {
		t.Fatalf("got %d model summaries, want 1", len(result.Models))
	}
	m := result.Models[0]
	if m.ClientFailures != 3 || m.ClientCancelled != 2 || m.ClientWriteFailures != 1 || m.SuccessRate != nil {
		t.Fatalf("unexpected client outcome summary %+v", m)
	}
}
