# Proxy reliability and performance handoff

Baseline commit `1cd1b12`. At review time `go test ./...` and `go vet ./...` passed on Windows with Go 1.27.1. The module targets Go 1.26.5. The findings below come from code inspection. Reproduce each suspected bug before fixing it.

## Assignment

Implement phases 1 and 2 in order, in small reviewable commits. Start with stream correctness. Deliver a review summary after phase 2. Phases 3 and 4 are a proposed backlog for a separate decision after that review.

The owner uses OpenCode Plan with Gemini Neon directly through AgentRouter and Build with DeepSeek through the local proxy. Astra is also available locally. Keep these provider settings and the single Go binary. Use synthetic fixtures and the local mock server. No live credentials or paid requests are needed. Preserve existing authentication, request transformations, cache prefixes, session affinity, DeepSeek fallback and retry defaults.

## Working method

1. Record the starting revision, working tree, Go version and baseline test results. Check for newer changes if HEAD differs from the baseline.
2. For each fix, make a focused regression test fail first. Record the failure, implement the smallest fix, then run affected packages. Commit the passing tests with the fix. Keep performance changes separate so their impact can be measured.
3. Reuse `fakeBody`, `fakeResponseWriter`, `stallWriter` and `runPump` in `internal/proxy/sse_test.go`. Extend `TestHandlerResponsesFirstByteAndStreamRecovery` in `internal/proxy/handler_test.go`. Use `testutil/mockupstream` and `e2e/proxy_e2e_test.go` for actual HTTP behavior. Prefer channels and explicit deadlines over timing sleeps.
4. For each integration case check exact upstream attempt count, client-visible bytes and status, log entry, model stats, health and breaker effects. Record a single final outcome per client request. Distinguish the HTTP status already sent from the eventual stream outcome. Keep usage when supplied, and avoid counting an attempt twice.

## Phase 1 — Reliability

### 1A. Classify Responses streams correctly

Start in `internal/proxy/sseparse.go`, `sse.go`, `handler.go` and `eom.go`. Today a clean EOF uses `SawDataEvent()` while socket errors use `SawOutput()`. A creation event counts as data. An explicit failure can look like ordinary output. A clean TCP close can therefore become a false success.

- Pass the Responses protocol explicitly from the route into the pump. Chat and Responses share `StreamOpenAI`. Keep protocol identification independent of retry eligibility so the second attempt is classified too.
- Track terminal outcome, evidence of model work and downstream commitment separately. Recognize events from the SSE event field or JSON type. Process a terminal event once when both are present. Retain known completion markers and existing Chat and Anthropic contracts.
- Preserve valid upstream events verbatim and in order. Keep the existing single writer. Once headers or output have been committed, never replay the request or attempt to replace the HTTP status. For a missing terminal event after output, report truncation through a protocol-compatible error on a writable connection. Avoid duplicate terminal frames or a synthetic success.
- Allow the existing one-time early recovery only for eligible Responses streams before commitment. Treat tool execution, tool argument deltas, reasoning and ambiguous output as evidence against replay. Never retry explicit terminal failures, incomplete results or client cancellation. Empty output alone cannot establish that an upstream attempt was free.

| Synthetic upstream sequence | Expected result |
|---|---|
| Creation and in-progress events, then EOF or eligible socket drop, then successful retry | Two upstream calls, client sees only the second attempt, one final success |
| Same initialization-only stream twice | Stop after two calls, report empty stream failure, no successful completion |
| Ping or null frames only | Preserve existing filtering, exercise empty recovery and exhaustion |
| Explicit `response.failed`, `response.incomplete`, `response.cancelled` or `error`, with and without prior text | Forward terminal event once, record distinct outcome, one call, no extra tail |
| Text, reasoning or function arguments followed by EOF without completion | Interrupted result, one call, no duplicated bytes or successful finish |
| Tool call only followed by `response.completed` | Success with no text required, one call |
| Valid completion followed by socket reset | Preserve completion and usage, no appended error or replay |
| Client cancellation or stalled writer | Prompt cleanup, no replay or upstream health penalty for client failure |

Test fragmented and coalesced events, CRLF, UTF-8 boundaries, event-only and data-only type information, final partial frames and duplicate terminal markers. Include Chat `[DONE]`, Anthropic `message_stop`, and existing thinking-tag cases as compatibility controls. Keep incomplete results such as output limits distinct from infrastructure failures in health decisions.

### 1B. Account for non-streaming failures and elapsed time

In `internal/proxy/handler.go`, `copyBody` discards the `io.Copy` error and measures duration from copy start. Use `reqStart` for end-to-end latency. Preserve bounded usage capture and streaming delivery of binary bodies. Track upstream read errors separately from downstream write errors and cancellation. Close the upstream body on every exit. For an already committed response, surface transport interruption where possible and record the failure internally. Never append JSON to a partial body.

Tests in `handler_test.go` and E2E should cover a delayed header with fast body, an upstream shorter than declared Content-Length, an injected reader error, a writer failing after N bytes, a cancelled client and a valid binary body larger than the usage capture. Assert complete bytes for valid bodies, no false successes, no post-write retries and no model penalties for downstream errors. Use a controlled request start time for the duration assertion.

### 1C. Bound buffering

Audit error-body reads in `doRequest`, `forwardNon200` and related handlers, plus `preOutputBuf`, `openaiPending` and classifier carry-over. Suggested initial limits are 1 MiB for error inspection, 512 KiB for pre-output metadata and 4 MiB per unfinished SSE event. These are proposed starting values. Check large tool-call fixtures before adopting them.

- Limit inspection with a bounded read plus one overflow byte. For oversized errors, stream the retained prefix and remainder exactly once with the original status. Avoid a second full read. Preserve ordinary error classification for small bodies. Propagate read failures and close bodies.
- At the pre-output limit, flush buffered metadata in order and permanently disable replay for that attempt. Enforce the frame cap per event, including split delimiters. Fail oversized frames explicitly and release resources. Check bounds before growing buffers. Avoid repeatedly copying the full partial frame on each chunk.
- Exercise limit minus one, exact limit and limit plus one for each buffer. Include many events in one large chunk, one oversized fragmented event, many small metadata events, a late socket drop after metadata flush and a large valid tool call. Assert bounded retained data, no omitted or duplicated bytes, correct Content-Length handling and no goroutine wedging.

**Phase 1 exit** — All regression cases pass, existing E2E behavior is accounted for, client disconnects release resources and failed responses cannot silently increment success counters. Document any intentional change to previously tested behavior.

## Phase 2 — Measured performance

### 2A. Establish a benchmark before refactoring

Add `BenchmarkFrameClassifier` and `BenchmarkPumpSSE` in the proxy test package. Use deterministic synthetic streams representing Responses, Chat and Anthropic. Include a 5,000-event text stream, tool arguments, reasoning, final usage with cache fields, fragmented frames and a large event split into small chunks. Build fixtures outside the timed region. Report allocations and bytes processed. Use a discard writer supporting Flush for pump benchmarks.

Run the same benchmark commit before and after optimization on the same machine and Go version. Save results outside the repo. This PowerShell command captures the baseline. Change the output filename to `proxy-after.txt` for the second run.

```powershell
go test ./internal/proxy -run '^$' -bench 'Benchmark(FrameClassifier|PumpSSE)' -benchmem -count=5 | Tee-Object -FilePath (Join-Path $env:TEMP 'proxy-before.txt')
```

Compare median ns/op, B/op and allocs/op per fixture. Use benchstat if available. Profile CPU and heap on the largest fixture if results are inconclusive.

### 2B. Parse each SSE payload once

Consolidate duplicated JSON work in `sseparse.go` and `usage.go`. Share decoded fields across classification, usage, reasoning detection and debug logging. Keep raw forwarding independent of parsing. Preserve the public helpers used by existing callers and the token aggregation semantics. Skip debug-only formatting when logging is disabled.

Compare output bytes, classified outcomes, input/output/cache/reasoning counts and logs against fixtures. Include invalid JSON, missing usage, repeated cumulative usage, usage only in the last frame, split UTF-8 and debug on/off. Retain the optimization only with a measurable improvement and no unexplained regressions. Report local processing results separately from upstream latency.

### 2C. Measure concurrency before changing defaults

Exercise 1, 4, 16 and 32 simultaneous local requests with a mix of long streams, small responses, slow readers and cancellations. Record throughput, peak heap, active requests and goroutines after release. Verify that health and dashboard routes remain responsive. Use a synchronized mock upstream and repeat under the race detector when supported.

If measurements show resource pressure, implement optional admission control before buffering request bodies. Default to disabled for compatibility. Start testing with 16 active and 32 queued. Bound queue time, reject overflow with 503 and Retry-After, release slots on every exit, and allow queued clients to cancel. Test saturation, cancellation, shutdown, retries occupying one slot and slot recovery. Document any added settings in `.env.example`, Compose, config validation and README. Record the evidence if admission control is deferred.

## Verification and handback

Run from the repository root. Use a supported C toolchain for the race run. Record environment blockers and exact failing commands if a check cannot run.

```powershell
go test -count=1 ./internal/proxy ./internal/models ./internal/server ./e2e
go test ./internal/proxy -run 'Test(PumpSSE|HandlerResponses|FrameClassifier)' -count=10
go test -count=1 ./...
go test -race ./...
go vet ./...
go build ./...
gofmt -l .
git diff --check
git status --short
```

Format only touched Go files. Compare formatting results against baseline. Keep generated binaries, profiles, raw logs and secrets out of commits.

Return the following to the owner for independent review.

- Starting and final commit IDs, changed files, and a brief explanation of each behavior change.
- Regression evidence showing failures before and passing results after, including upstream attempt counts and client-visible results.
- Test, vet, build, formatting and race results, including skipped checks and reasons.
- Before/after benchmark table, concurrency results, any chosen limits and rationale.
- Remaining risks, configuration changes and rollback instructions by commit.

## Backlog after review

The [lightweight Phase 3 implementation plan](phase-3-lightweight-monitoring.md) supersedes the original Phase 3 proposals. AgentRouter remains the billing source. The table below retains the original proposals for reference.

| Work | Implementation direction | Required evidence |
|---|---|---|
| Phase 3 — latency and reliability | Add time to first meaningful output, total duration, retry reason and per-model p50/p95 to the log store, stats, dashboard API and embedded UI. Exclude pings and initialization frames. Keep samples bounded. | Controlled timestamps, no-output cases, retry timing from original start, percentile tests, concurrent snapshots, dashboard smoke test |
| Phase 3 — usage and cost | Track reported usage per attempt and aggregate per logical request. Mark missing usage unknown. Use configurable model rates and cache pricing. Label estimates. | Known pricing fixtures, cached input without double counting, missing fields, retries, zero denominators and restart behavior |
| [Phase 4A — retry policy](phase-4a-retry-policy.md) | Define one request-level attempt and elapsed-time budget across recovery mechanisms. Respect Retry-After, jitter and cancellation. Preserve opt-in 5xx retries. | Fake clock and deterministic randomness, mixed failure sequences, capped delays and no retries after commitment |
| Phase 4 — persistence and budgets | Agree on retention, daily reset timezone and price sources. Begin with reporting and optional alerts. Review hard limits separately. | Restart, concurrent updates, rollover, missing prices, write failure and corrupt state recovery |
| Phase 4 — optional native Gemini | Only if centralized Neon metrics are wanted, add standard Gemini generation and streaming support with endpoint-specific authentication, usage parsing and tool handling. Maintain the working direct route as a control. | Local mock verifies exact path, query, body, credential isolation, streaming termination, tool round trips and usage. Live validation requires a separate owner decision. |
