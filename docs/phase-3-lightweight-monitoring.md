# Phase 3 — Local performance and reliability

This is an implementation plan. Its goal is to show how long a proxied request takes to produce useful output, how often requests succeed, and when retries help. View the results in the existing **Logs** tab at http://127.0.0.1:8318/ or from PowerShell. DeepSeek and Astra appear when routed locally. Direct Neon traffic is visible only to AgentRouter.

Use AgentRouter for billing. Keep existing token fields and cost cards compatible. Skip new token counting, pricing, databases, persistent logs, paid probes and background services. Keep routing, authentication, request transformations, stream bytes, timeout and retry policy, breaker thresholds and model health decisions intact.

## Starting point and safeguards

The planning baseline was the working tree based on `1cd1b12` with the Phase 1 and 2 changes, Go 1.27.1 on Windows amd64. The uncached suite, vet and build passed. The local race run previously required a missing C compiler. The commit alone does not contain this baseline.

1. Before editing, record the current revision and status. Preserve a recoverable checkpoint of the reviewed tree, including the untracked SSE framing and filtering sources, tests and benchmarks. Verify that a clean checkout of the checkpoint builds. Keep unrelated changes, local secrets and binaries out of it.
2. Capture baseline response fixtures and benchmarks on the same machine used for the final comparison. Use local mocks with fixed inputs. Record the original bytes, HTTP status, upstream calls, request bodies, model stats, health decisions, breaker state and active stream count. Compare time-dependent values with a controlled clock.
3. Make each stage independently reviewable. Add its failing regression cases first. Stop and resolve any unexplained change to existing behavior before building on it.

## What the numbers mean

Use one recent window across the proxy. Copy the latest **500 log entries** using `Store.List()`, then release the lock before grouping or sorting. Show the actual window size, oldest timestamp and sample counts. Entries expire as the ring wraps and restart clears it. The log table's 200-row limit, All/Errors toggle and pause controls must never redefine the metrics. Label recent results separately from process-lifetime `/health.modelHealth`.

| Measure | Rule |
|---|---|
| Requests | Count one final entry per model generation request that reached the upstream. Exclude probes, admin routes, token-count routes and local rejections. Show client cancellations, write failures and unverified results separately. |
| Success rate | Successful results divided by successes plus confirmed failures. Use the final effective outcome, including HTTP 200 streams that later fail. Exclude client-side and unverified outcomes from the denominator. Display the fraction with the percentage. |
| Time to first output | From original request start through the first successful downstream flush containing visible assistant text, refusal, audio or meaningful tool output. Include retry delays. Exclude keepalives, initial metadata, role-only frames, hidden reasoning, empty tool placeholders, usage and synthetic errors. Record once for streaming requests only. |
| Duration | From original request start through completion. Keep existing per-request duration semantics. Report mean, median and p95 for successful requests. Report mean and p95 first output for successful streams with an observed output. Show each sample count. |
| Retries | Count actual extra upstream attempts, distinct requests retried, and retried requests that succeeded. Show the cause of each extra attempt with a fixed set of reason codes. A cancelled backoff adds no attempt. |
| Interrupted streams | Count upstream interruptions after meaningful output as a subset of failures. Separate empty streams, declared incomplete responses, explicit provider errors and client disconnects. |

Use nearest-rank percentiles, sorted index `ceil(p × n) - 1`. Show a dash for missing values and an actual 0 ms for measured zero. Mark p95 as a small sample below 20 observations. Round only for display. Keep streaming and non-streaming sample counts visible when comparing models.

## Implementation order

### 1. Record outcomes and retry causes

- In `internal/proxy/handler.go`, trace every exit from the retry loop, including transport failures, non-200 forwarding, JSON, SSE, client cancellation during backoff and aborted copies. Some cancellations currently only reach the terminal logger. Reuse existing final entries and fill gaps once. Preserve the recorder and health calls already made on those paths.
- Keep retry state local to a request. Stage a fixed reason when recovery is selected and count it upon starting the next upstream attempt. Cover transport, upstream 5xx, early stream recovery, model fallback and existing gateway refresh. Use a fixed-size value for counts so copying log entries stays safe. Include an unknown bucket. Avoid raw upstream errors, URLs, bodies, credentials and prompt content in new fields.
- Extend `internal/logstore.Entry` additively with a generation marker, stream flag, final outcome, optional first output milliseconds and retry counts. Preserve existing JSON names and field types. Use a presence flag or optional integer for latency. Keep the existing log store capacity. Record duration on failed paths where available.

### 2. Measure first output at the writer

- In `internal/proxy/sseparse.go` identify useful content from the decoded, filtered event. Keep timing evidence independent of retry eligibility, usage evidence and terminal detection. Reuse the existing decode. Do not add another JSON parse or change the thinking filter in this phase.
- In `internal/proxy/sse.go` mark the outgoing batch carrying the first qualifying event. The single writer timestamps it only after both write and flush succeed. Pass the measurement back in the pump result, including on late failures. Use the original request start across retries. Keep shared state out of the reader and watchdog. No additional timers or goroutines.
- Add first output, final outcome and retry cause to the existing terminal completion log when available. Keep normal verbosity to one final summary per logical request, with no per-token logging. A local flush measures delivery by the proxy. OpenCode rendering and network transit beyond that point are outside this measurement.

### 3. Build a read-only performance summary

- Add a pure summary function under `internal/logstore`. Group eligible entries by model, sort deterministically and calculate metrics on demand. Reuse the existing ring. Avoid a second metrics store or a growing map of historical models.
- Register `GET /api/performance` in `internal/server/server.go` and implement it in `internal/server/dashapi.go` with the same `dashAuth` check as `/api/logs`. Return window metadata and a `models` array with counts, latency samples, rates and retry causes. Return an empty array on a fresh start. Use JSON null for undefined rates and latencies. Expose aggregates only.
- Keep `/health`, `/api/status` and log query defaults compatible. Existing public health endpoints should receive no new detailed request information.

### 4. Display the results

- Extend `internal/dashboard/static/index.html` in Logs. Show model, requests, success fraction, average first output, mean duration, p50, p95, retries, recovered requests and interruptions. Provide sample counts and reason detail on demand. Add first output and retry reason to individual rows. Escape all model names and values.
- Reuse the existing refresh and pause cycle. Fetch summaries only while Logs is visible and active. Avoid overlapping requests, handle stale responses and let the existing log table work if summary loading fails. Check desktop and narrow screens.
- Document that restart clears the window and direct providers are excluded. After implementation, users without proxy authentication can inspect the same summary from a second PowerShell window.

```powershell
(Invoke-RestMethod 'http://127.0.0.1:8318/api/performance').models | Format-Table -AutoSize
```

When proxy authentication is enabled, use the existing dashboard token flow or pass the configured proxy token via the X-Proxy-Token header.

## Verification and release gates

| Area | Checks and expected results |
|---|---|
| Deterministic calculations | Durations 10, 20, 30, 40 and 100 ms yield mean 40, p50 30 and p95 100. With three successes, one failure, one cancellation and one unverified result, show six requests and 75% success from four eligible results. Test zero samples, ties, real zero, missing timings, 20 samples, multiple models and ring wrap at entry 501. |
| Timing | With a controlled clock, send a ping at 10 ms, creation at 20, retry at 100, output read at 240 and flushed at 270. Expect 270 ms, two attempts, one retry and one success. A failed first flush yields missing timing. A later disconnect retains timing and counts separately. |
| Protocols | Chat, Responses and Anthropic. Exercise split UTF-8, multiline and mixed line endings, coalesced events, independent choices, tool-only calls, literal tags in arguments, filtered reasoning, trailing tag prefixes, incomplete snapshots, explicit failures and terminal usage. Compare exact downstream bytes and terminal order with baseline. |
| Recovery and errors | Cover retries that succeed or exhaust, chained fallback, cancellation during sleep, 429, 5xx, timeouts, open circuit, oversized frames, malformed and oversized JSON, interrupted copies, client write errors and stalled readers. Check one final record, attempts and cause totals, no replay after output, and identical breaker, health and cleanup behavior. |
| API and UI | Test token absent, wrong, correct and auth disabled. Check empty data, model name escaping, old log entries, null vs zero, error-only filtering, refresh/pause, unavailable summary, restart and 500-entry turnover. Verify summary responses contain no prompts, paths, keys or raw errors. Exercise an actual browser and PowerShell with local fixtures. |
| Concurrency | Repeat 1, 4, 16 and 32 simultaneous requests with slow readers, short JSON, large tool calls and cancellations. Poll health, dashboard, logs and performance while the ring wraps. Verify responsiveness, consistent snapshots, active streams returning to zero and goroutine recovery. Compare heap and allocation trends with the baseline. |

Run from the repository root at baseline and after implementation. Add focused metric tests to the repeated run as they are created.

```powershell
go test -count=1 ./...
go test -count=10 ./internal/proxy ./internal/logstore ./internal/server -run 'Test(PumpSSE|HandlerResponses|HandlerStreaming|ResponsesFilter|ThinkFilter|Performance|FirstOutput)'
go test -count=3 ./e2e -run 'TestDashboard|TestThreeParallelSSEStreams|TestSequentialRequestsNoLeak'
go test -race -count=1 ./...
go vet ./...
go build ./...
go test ./internal/proxy -run '^$' -bench 'Benchmark(FrameClassifier|PumpSSE)' -benchmem -count=5
git diff --check
```

Run the race suite on a supported cgo runner with a C compiler. Record any blocked check as unverified. Run the existing SSE framing, classifier and thinking fuzz targets separately and add a complete-event timing fixture. Compare median benchmark results on the same Go version and machine with filtering both enabled and disabled. Include normal text as well as rewritten events. Investigate sustained regressions above 10% in time or allocations before release. This is a proposed review threshold, not a runtime setting.

Hand back test results, before/after benchmarks, a sample summary, dashboard screenshots and unresolved limitations. Keep the prior executable available for rollback. Revert Phase 3 changes in reverse order if needed. The design requires no data migration. Review the results with the owner before any deployment or Phase 4 work.
