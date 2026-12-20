package logstore

import (
	"slices"
	"time"
)

type RetryReason int

const (
	RetryUnknown RetryReason = iota
	RetryTransport
	RetryUpstream
	RetryStream
	RetryFallback
	RetryGateway
	retryReasonCount
)

type RetryCounts [retryReasonCount]int

func (counts RetryCounts) Reasons() map[string]int {
	var result map[string]int
	for i, name := range [...]string{"unknown", "transport", "upstream_5xx", "early_stream", "fallback", "gateway"} {
		if counts[i] == 0 {
			continue
		}
		if result == nil {
			result = make(map[string]int)
		}
		result[name] = counts[i]
	}
	return result
}

type Latency struct {
	Samples int      `json:"samples"`
	Mean    *float64 `json:"meanMs"`
	P50     *int64   `json:"p50Ms"`
	P95     *int64   `json:"p95Ms"`
}

type ModelPerformance struct {
	Model                 string         `json:"model"`
	Requests              int            `json:"requests"`
	Successes             int            `json:"successes"`
	Failures              int            `json:"failures"`
	ClientFailures        int            `json:"clientFailures"`
	ClientCancelled       int            `json:"clientCancelled"`
	ClientWriteFailures   int            `json:"clientWriteFailures"`
	ErrorDeliveryFailures int            `json:"errorDeliveryFailures"`
	Unverified            int            `json:"unverified"`
	SuccessRate           *float64       `json:"successRate"`
	Streams               int            `json:"streams"`
	ExtraAttempts         int            `json:"extraAttempts"`
	Retried               int            `json:"retried"`
	Recovered             int            `json:"recovered"`
	Interrupted           int            `json:"interrupted"`
	RetryReasons          map[string]int `json:"retryReasons"`
	Duration              Latency        `json:"duration"`
	FirstOutput           Latency        `json:"firstOutput"`
}

type Performance struct {
	Entries int                `json:"entries"`
	Oldest  *time.Time         `json:"oldest"`
	Models  []ModelPerformance `json:"models"`
}

func summarizeLatency(values []int64) Latency {
	n := len(values)
	if n == 0 {
		return Latency{}
	}
	slices.Sort(values)
	var total float64
	for _, v := range values {
		total += float64(v)
	}
	mean := total / float64(n)
	return Latency{Samples: n, Mean: &mean, P50: &values[(50*n+99)/100-1], P95: &values[(95*n+99)/100-1]}
}

func SummarizePerformance(entries []Entry) Performance {
	result := Performance{Entries: len(entries), Models: make([]ModelPerformance, 0)}
	type samples struct {
		stats           ModelPerformance
		duration, first []int64
		retries         RetryCounts
	}
	models := make(map[string]*samples)
	for _, entry := range entries {
		if result.Oldest == nil || entry.Time.Before(*result.Oldest) {
			oldest := entry.Time
			result.Oldest = &oldest
		}
		if !entry.Generation || entry.Attempts < 1 {
			continue
		}
		name := entry.Model
		if name == "" {
			name = "unknown"
		}
		group := models[name]
		if group == nil {
			group = &samples{stats: ModelPerformance{Model: name}}
			models[name] = group
		}
		stats := &group.stats
		stats.Requests++
		if entry.Streaming {
			stats.Streams++
		}
		if entry.Attempts > 1 {
			stats.Retried++
			stats.ExtraAttempts += entry.Attempts - 1
			counted := 0
			for reason, count := range entry.Retries {
				group.retries[reason] += count
				counted += count
			}
			group.retries[RetryUnknown] += max(0, entry.Attempts-1-counted)
		}
		switch entry.Outcome {
		case "success":
			stats.Successes++
			if entry.Attempts > 1 {
				stats.Recovered++
			}
			group.duration = append(group.duration, entry.DurationMs)
			if entry.Streaming && entry.FirstOutputMs != nil {
				group.first = append(group.first, *entry.FirstOutputMs)
			}
		case "failure":
			stats.Failures++
			if entry.ErrorDeliveryFailed {
				stats.ErrorDeliveryFailures++
			}
			if entry.Interrupted {
				stats.Interrupted++
			}
		case "client", "client_cancelled":
			stats.ClientFailures++
			stats.ClientCancelled++
		case "client_write_failure":
			stats.ClientFailures++
			stats.ClientWriteFailures++
		default:
			stats.Unverified++
		}
	}
	for _, group := range models {
		stats := group.stats
		if n := stats.Successes + stats.Failures; n > 0 {
			rate := float64(stats.Successes) / float64(n)
			stats.SuccessRate = &rate
		}
		stats.Duration = summarizeLatency(group.duration)
		stats.FirstOutput = summarizeLatency(group.first)
		stats.RetryReasons = group.retries.Reasons()
		result.Models = append(result.Models, stats)
	}
	slices.SortFunc(result.Models, func(a, b ModelPerformance) int {
		if a.Model < b.Model {
			return -1
		}
		if a.Model > b.Model {
			return 1
		}
		return 0
	})
	return result
}
