# Phase 4A — Bounded retries

Implementation record and rollout plan for the local Go proxy.

**Implementation status:** implemented and verified with local mocks. `RETRY_POLICY=legacy` remains the default; bounded mode is opt-in. The test cases in this document define the intended behavior and should be kept in sync with the implementation.

**Baseline:** revision `1cd1b12`, Go `1.27.1 windows/amd64`; `go test -count=1 ./...` passed before Phase 4A changes.

**Verification:** the final full suite, 20 repeated focused retry runs, three repeated E2E runs, `go vet ./...`, `go build ./...`, and `git diff --check` pass. Race testing was attempted but this Windows environment has `CGO_ENABLED=0` and no C compiler. Five-sample handler benchmarks after the bounded error-body allocation improvement measured first-attempt success at 0.42–0.49 ms/op (about 59 KB/op, 249–250 allocations) and a mocked zero-wait retry at 0.76–0.80 ms/op (about 69 KB/op, 366 allocations); upstream calls were exactly one and two per operation respectively. Five-sample SSE/classifier benchmarks also completed successfully.

## Goal

Give each incoming request a single limit on additional upstream calls and how long the proxy can keep starting them. A request that encounters several different failures should have a predictable maximum number of attempts. Never replay output already delivered or work that the existing stream checks consider unsafe to repeat.

Scope covers requests through the local proxy, including DeepSeek and Astra. Neon continues to use its direct provider. Leave billing, persistence, model selection, access controls, provider configuration and background jobs outside this phase.

## Configuration

| Setting | Proposed value | Meaning |
|---|---|---|
| `RETRY_POLICY` | `legacy` by default, `bounded` for the trial | Keep existing installations compatible. Switching back and restarting rolls back the policy. |
| `MAX_RETRIES` | Existing default `2` | In bounded mode all recovery paths share two extra calls. Zero permits only the original call. Stricter existing limits still apply. |
| `RETRY_BUDGET_MS` | `180000` | Maximum elapsed time from the original request start to starting another attempt. A proposed 180 seconds leaves room for one retry after the usual 150 second header timeout. |
| `RETRY_DELAY_MS` | Existing default `1000` | Base for exponential backoff. Zero allows immediate retries subject to server instructions and the other limits. |
| `RETRY_MAX_DELAY_MS` | `10000` | Maximum wait accepted for one retry. If the server requires more time, return the upstream response immediately. |
| `RETRY_ON_5XX` | Existing default `false` | Keep server error retries opt-in. Replaying a POST can duplicate work or charges even if no output arrived. |

The budget limits **when another attempt can start**. The initial attempt always gets its existing timeout. A retry started at 151 seconds may finish after 180 seconds. Keep adaptive header timeouts, upload limits and SSE idle and write deadlines independent. A healthy stream may continue for many minutes. Do not attach the retry budget as a deadline to the stream context.

Example in bounded mode with 5xx retries enabled: a transport failure consumes the initial call, a retry returns 503, and the next retry encounters an empty Responses stream. Three calls have started. Return the existing terminal stream error and record two retries. A fourth call is forbidden.

## Decision rules

1. Classify the result using the existing handler and SSE rules. A budget may deny a retry. It never makes an ineligible result eligible.
2. Stop on cancellation, committed headers, any downstream bytes or flush, tool activity, reasoning, usage, ambiguous output, explicit terminal errors or incomplete results. Preserve the existing exception for buffered Responses lifecycle metadata with no output evidence. Keep the existing one-time early recovery and tighter Responses socket/timeout limit.
3. Return 429 immediately with its body and `Retry-After`. Preserve existing model cooldown handling. Keep deterministic account and content rejections, oversized or incompletely inspected error bodies, and ordinary 4xx responses ineligible. Charge existing eligible fallback and gateway replays against the same limit. Do not extend their eligibility or modify authentication.
4. In bounded mode, decline when the number of extra calls already started reaches `MAX_RETRIES`. Compare counts without computing an overflowing `MAX_RETRIES + 1`.
5. For extra call index k starting at zero, compute `ceiling = min(RETRY_MAX_DELAY_MS, RETRY_DELAY_MS × 2^k)` with saturating arithmetic. Sample uniformly from half the ceiling through the ceiling, rounding the lower bound up to whole milliseconds. With defaults, the first two waits are 500–1000 ms and 1000–2000 ms.
6. For eligible HTTP retries, parse a single `Retry-After` as unsigned whole seconds or HTTP date using `http.ParseTime`. Measure dates against the injected current time. Use the larger of the server minimum and sampled delay. Past dates and zero add no minimum. Missing or malformed values use local backoff. Decline ambiguous repeated headers, numeric overflow and valid waits above the cap. Never shorten a valid server minimum to fit a budget.
7. Check the remaining budget and client deadline before waiting. Decline if the delay reaches or exceeds either remaining interval. Use a cancellable wait, including a cancellation check for zero delay. Recheck cancellation, commitment and elapsed time immediately before dispatch in case the scheduler wakes late. A cancelled or denied retry adds zero attempts and zero retry causes.
8. On denial, finish the last result exactly once. Preserve HTTP status, filtered headers including `Retry-After`, and body. Keep current transport 502/504 mapping. An exhausted early stream recovery must emit a valid terminal failure and cannot return a silent empty 200. Keep existing final health, breaker and client cancellation semantics.

## Implementation sequence

### 1. Capture a recoverable baseline

- Record revision, status, Go version and current test results. Include untracked Phase 3 sources and tests in a local checkpoint, excluding credentials and binaries. Verify an isolated build. Keep a rollback executable.
- Use local fixtures for identical DeepSeek fallback, Responses recovery, transport and HTTP failures. Record request bodies, upstream calls, downstream status and bytes, metrics, breaker and health outcomes. Include `MAX_RETRIES=0` because some independent recovery paths currently still run.

### 2. Build the policy and configuration

- Add table tests first. Put policy and delay calculations beside `internal/proxy/retry.go`. Accept the current time, original start, calls started, eligibility, response headers, client deadline and a deterministic random source. Return a decision, delay and fixed reason. Keep the policy free of network calls, logging, sleeps and global mutable state.
- In `internal/config/config.go`, validate the mode, positive budget and delay cap, and safe millisecond conversions. Retain nonnegative base delay and retry count. Treat zero-value mode in manually constructed configs as legacy. Cover environment defaults and invalid values in config tests.
- Document the settings in `.env.example`, `docker-compose.yml` and `README.md`. Explain the changed meaning of zero retries, the start cutoff, the 429 policy and duplicate billing risk.

### 3. Integrate once at the request loop

- Audit every retry-related `continue` and `sleepCtx` in `internal/proxy/handler.go`. Route retry proposals through one decision and wait function. Keep eligibility checks, fallback order and per-path ceilings local. Use the Phase 3 attempt counter as the source of truth. Count a retry and its reason only when dispatch starts.
- Preserve the previous result until dispatch is allowed. Retain only the existing bounded response data needed for passthrough, close upstream bodies promptly, and never hold a live response open through backoff. Delay request body changes until the retry is approved. Recheck after any preparatory work.
- In `internal/proxy/sse.go` and the handler, retain the pump result when early recovery is proposed. If retry capacity is already gone, disable replay before pumping. If it expires later, finalize the retained error once through the existing error writer. Preserve evidence that prevents replay and avoid duplicate error frames.
- Reuse Phase 3 log entries and `/api/performance`. Add a bounded terminal field for denied retries such as `attempt_limit`, `elapsed_limit`, `client_deadline` or `server_delay`. Keep per-attempt scheduling detail at debug level. Exclude raw headers, prompts and credentials. Keep the dashboard summary schema compatible.

### 4. Verify with local mocks

| Test group | Required cases and assertions |
|---|---|
| Policy math | Fake clock and deterministic random endpoints. Test zero, one and two retries, huge counts, capped doubling, zero delay, exact deadline, late wakeup, cancellation before and during wait. No real sleeps in policy tests. |
| HTTP | 429 with either 5xx setting always makes one call. Test eligible 503 with seconds, date, past date, malformed, repeated, enormous and over-budget hints. Verify status, body and header passthrough on denial. Cover 5xx disabled, quota, no channel, content rejection and oversized bodies. |
| Mixed failures | Transport → 503 → early stream drop, fallback → transport → success, and existing gateway recovery followed by another eligible failure. Test budgets 0, 1 and 2. Verify exact bodies, cause counts and no fourth dispatch at defaults. |
| Streaming | Metadata-only recovery, time expiring while reading the first stream, expiry during backoff, first successful flush, usage-only, tool arguments, hidden reasoning, ambiguous frames, incomplete terminal events, downstream write failures and a healthy stream outliving the cutoff. Assert exact wire bytes and terminal order. |
| Accounting | One final log entry, summed reasons equal attempts minus one, no phantom recovery on cancellation, correct final breaker and health effects. Verify denied 503 and generated 502 delivery failures retain the upstream error. Check active streams return to zero. |
| Compatibility and load | Run legacy fixtures unchanged. Exercise 1, 4, 16 and 32 concurrent requests with mixed cancellations. Poll health, logs and performance. Check independent budgets, cleanup, and compare no-retry latency and allocations with baseline. |

Use `internal/proxy/retry_test.go`, `handler_test.go`, `sse_test.go`, `internal/config` tests and `e2e/proxy_e2e_test.go`. Extend `testutil/mockupstream` only where existing fixtures cannot express the sequence. Prefix new focused tests with `TestRetryPolicy` so the repeated run includes them.

```powershell
go test -count=1 ./...
go test -count=20 ./internal/proxy ./internal/config -run 'Test(RetryPolicy|HandlerResponses|HandlerTransport|Handler5xx|HandlerClientCanceled|ForwardedErrorDelivery|GeneratedErrorDelivery|Validate|Load)'
go test -count=3 ./e2e -run 'Test(RetryPolicy|Dashboard|ResponseTimeout|5xxRetried|ThreeParallelSSEStreams|SequentialRequestsNoLeak)'
go test -race -count=1 ./...
go vet ./...
go build ./...
go test ./internal/proxy -run '^$' -bench 'Benchmark(FrameClassifier|PumpSSE)' -benchmem -count=5
git diff --check
```

Run the race detector on a cgo-capable runner with a C compiler. Record unavailable checks explicitly. Add a handler benchmark for a first-attempt success and a mocked retry with virtual waits. Investigate a sustained regression above 10% on the same machine.

### 5. Rollout and rollback

Compare both modes against the same mock sequences. Hand back exact call counts, simulated wait times, denied retries, final outcomes and test results. Require zero post-commit replays, zero attempts beyond the configured limits and no unexplained legacy behavior changes. Trial bounded mode locally after review. Leave 5xx retries disabled. Roll back by selecting legacy mode and restarting, or restore the checkpoint executable. No data migration is required.
