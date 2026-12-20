package proxy

import (
	"net/http"
	"testing"
	"time"
)

func TestRetryPolicyLimitsAndJitter(t *testing.T) {
	start := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	constantRandom := func(value int64) func(int64) int64 {
		return func(n int64) int64 {
			if value >= n {
				return n - 1
			}
			return value
		}
	}
	base := BoundedRetryInput{
		Now: start, StartedAt: start, CallsStarted: 1, MaxRetries: 2,
		Budget: 3 * time.Minute, BaseDelay: time.Second, MaxDelay: 10 * time.Second,
		Eligible: true, RandomInt63n: constantRandom(0),
	}

	t.Run("first retry samples lower endpoint", func(t *testing.T) {
		got := DecideBoundedRetry(base)
		if !got.Retry || got.Delay != 500*time.Millisecond || got.DeniedReason != "" {
			t.Fatalf("decision = %+v", got)
		}
	})
	t.Run("upper endpoint", func(t *testing.T) {
		in := base
		in.RandomInt63n = constantRandom(500)
		got := DecideBoundedRetry(in)
		if !got.Retry || got.Delay != time.Second {
			t.Fatalf("decision = %+v, want 1s upper endpoint", got)
		}
	})
	t.Run("second retry doubles its ceiling", func(t *testing.T) {
		in := base
		in.CallsStarted = 2
		in.RandomInt63n = constantRandom(1000)
		got := DecideBoundedRetry(in)
		if !got.Retry || got.Delay != 2*time.Second {
			t.Fatalf("decision = %+v, want 2s", got)
		}
	})
	t.Run("zero retries", func(t *testing.T) {
		in := base
		in.MaxRetries = 0
		got := DecideBoundedRetry(in)
		if got.Retry || got.DeniedReason != RetryDeniedAttemptLimit {
			t.Fatalf("decision = %+v", got)
		}
	})
	t.Run("shared retry cap exhausted", func(t *testing.T) {
		in := base
		in.CallsStarted = 3
		got := DecideBoundedRetry(in)
		if got.Retry || got.DeniedReason != RetryDeniedAttemptLimit {
			t.Fatalf("decision = %+v", got)
		}
	})
	t.Run("huge call count is bounded", func(t *testing.T) {
		in := base
		in.CallsStarted = int(^uint(0) >> 1)
		got := DecideBoundedRetry(in)
		if got.Retry || got.DeniedReason != RetryDeniedAttemptLimit {
			t.Fatalf("decision = %+v", got)
		}
	})
}

func TestRetryPolicyDelayMath(t *testing.T) {
	cases := []struct {
		name  string
		base  time.Duration
		cap   time.Duration
		index int
		want  time.Duration
	}{
		{"initial", time.Second, 10 * time.Second, 0, time.Second},
		{"doubles", time.Second, 10 * time.Second, 1, 2 * time.Second},
		{"caps", time.Second, 2500 * time.Millisecond, 8, 2500 * time.Millisecond},
		{"base above cap", 5 * time.Second, time.Second, 0, time.Second},
		{"zero base", 0, time.Second, 4, 0},
		{"zero cap", time.Second, 0, 4, 0},
		{"huge index", time.Millisecond, time.Duration(1<<63 - 1), int(^uint(0) >> 1), time.Duration(1<<63 - 1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := boundedRetryCeiling(tc.base, tc.cap, tc.index); got != tc.want {
				t.Fatalf("boundedRetryCeiling(%v, %v, %d) = %v, want %v", tc.base, tc.cap, tc.index, got, tc.want)
			}
		})
	}
	if got := sampleRetryDelay(2500*time.Millisecond, func(int64) int64 { return 0 }); got != 1250*time.Millisecond {
		t.Fatalf("odd ceiling lower bound = %v, want 1250ms", got)
	}
	if got := sampleRetryDelay(2500*time.Millisecond, func(n int64) int64 { return n - 1 }); got != 2500*time.Millisecond {
		t.Fatalf("odd ceiling upper bound = %v, want 2500ms", got)
	}
}

func TestRetryPolicyRetryAfter(t *testing.T) {
	start := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	baseInput := func() BoundedRetryInput {
		return BoundedRetryInput{
			Now: start, StartedAt: start, CallsStarted: 1, MaxRetries: 1,
			Budget: time.Minute, BaseDelay: time.Second, MaxDelay: 10 * time.Second,
			Eligible: true, RandomInt63n: func(int64) int64 { return 0 },
		}
	}
	cases := []struct {
		name       string
		values     []string
		wantDelay  time.Duration
		wantDenial RetryDenial
	}{
		{"seconds is minimum", []string{"5"}, 5 * time.Second, ""},
		{"HTTP date is minimum", []string{start.Add(7 * time.Second).Format(http.TimeFormat)}, 7 * time.Second, ""},
		{"past date adds no minimum", []string{start.Add(-time.Second).Format(http.TimeFormat)}, 500 * time.Millisecond, ""},
		{"malformed single value uses local backoff", []string{"tomorrow"}, 500 * time.Millisecond, ""},
		{"malformed date uses local backoff", []string{"Fri, 31 Feb 2026 10:00:00 GMT"}, 500 * time.Millisecond, ""},
		{"duplicate fields decline", []string{"1", "2"}, 0, RetryDeniedServerDelay},
		{"folded ambiguous values decline", []string{"1, 2"}, 0, RetryDeniedServerDelay},
		{"folded duplicate dates decline", []string{start.Add(time.Second).Format(http.TimeFormat) + ", " + start.Add(2*time.Second).Format(http.TimeFormat)}, 0, RetryDeniedServerDelay},
		{"numeric overflow declines", []string{"18446744073709551616"}, 0, RetryDeniedServerDelay},
		{"duration overflow declines", []string{"9223372037"}, 0, RetryDeniedServerDelay},
		{"valid delay above cap declines", []string{"11"}, 0, RetryDeniedServerDelay},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := baseInput()
			in.RetryAfter = tc.values
			got := DecideBoundedRetry(in)
			if tc.wantDenial != "" {
				if got.Retry || got.DeniedReason != tc.wantDenial {
					t.Fatalf("decision = %+v, want denial %q", got, tc.wantDenial)
				}
				return
			}
			if !got.Retry || got.Delay != tc.wantDelay {
				t.Fatalf("decision = %+v, want delay %v", got, tc.wantDelay)
			}
		})
	}
}

func TestRetryPolicyBudgetDeadlineAndEligibility(t *testing.T) {
	start := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	base := BoundedRetryInput{
		Now: start, StartedAt: start, CallsStarted: 1, MaxRetries: 2,
		Budget: 2 * time.Second, BaseDelay: time.Second, MaxDelay: 10 * time.Second,
		Eligible: true, RandomInt63n: func(int64) int64 { return 0 },
	}
	cases := []struct {
		name       string
		mutate     func(*BoundedRetryInput)
		wantRetry  bool
		wantDenial RetryDenial
	}{
		{"delay strictly before budget", func(in *BoundedRetryInput) { in.Budget = 1500 * time.Millisecond }, true, ""},
		{"delay equals remaining budget", func(in *BoundedRetryInput) { in.Budget = 500 * time.Millisecond }, false, RetryDeniedElapsedLimit},
		{"elapsed budget exhausted", func(in *BoundedRetryInput) { in.Now = start.Add(2 * time.Second) }, false, RetryDeniedElapsedLimit},
		{"deadline after delay", func(in *BoundedRetryInput) { in.ClientDeadline = start.Add(time.Second) }, true, ""},
		{"deadline exactly after delay", func(in *BoundedRetryInput) { in.ClientDeadline = start.Add(500 * time.Millisecond) }, false, RetryDeniedClientDeadline},
		{"ineligible result", func(in *BoundedRetryInput) { in.Eligible = false }, false, ""},
		{"canceled result", func(in *BoundedRetryInput) { in.Canceled = true }, false, ""},
		{"committed response", func(in *BoundedRetryInput) { in.Committed = true }, false, RetryDeniedCommitted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := base
			tc.mutate(&in)
			got := DecideBoundedRetry(in)
			if got.Retry != tc.wantRetry || got.DeniedReason != tc.wantDenial {
				t.Fatalf("decision = %+v, want retry=%v denial=%q", got, tc.wantRetry, tc.wantDenial)
			}
		})
	}
	if got := CheckBoundedRetryDispatch(start.Add(2*time.Second), start, 2*time.Second, time.Time{}); got != RetryDeniedElapsedLimit {
		t.Fatalf("exact dispatch budget result = %q", got)
	}
	if got := CheckBoundedRetryDispatch(start.Add(time.Second), start, 2*time.Second, start.Add(time.Second)); got != RetryDeniedClientDeadline {
		t.Fatalf("exact dispatch deadline result = %q", got)
	}
}
