# AgentRouter Proxy

A local Go proxy for AgentRouter. It forwards OpenAI-compatible and Anthropic
API requests, streams responses, and includes a fallback for DeepSeek reasoning
errors.

This fork is based on
[trefeon/agentrouter-spoof-proxy](https://github.com/trefeon/agentrouter-spoof-proxy).
It adds the DeepSeek “thinking must be passed back” recovery path.

The proxy sends CLI-style headers to work with AgentRouter’s WAF. Check the
provider’s current terms before using it; upstream changes may affect
compatibility.

## Start the proxy

Requirements: Go 1.26.5 or later. Docker is optional.

### Run with Go

```bash
git clone https://github.com/Chege-John/agentrouter-proxy-deepseek-fix.git
cd agentrouter-proxy-deepseek-fix
go run ./cmd/proxy
```

On Windows PowerShell, you can build and run an executable:

```powershell
git clone https://github.com/Chege-John/agentrouter-proxy-deepseek-fix.git
cd agentrouter-proxy-deepseek-fix
go build -o agentrouter-proxy.exe ./cmd/proxy
.\agentrouter-proxy.exe
```

The default address is `http://127.0.0.1:8318`. Local runs read settings from
environment variables. Docker Compose reads an optional `.env` file.

### Run with Docker

```bash
docker compose up -d --build
```

Copy `.env.example` to `.env` if you need to change settings. Compose listens
on all container interfaces so other containers can reach it. If you expose the
proxy beyond a trusted local network, set `PROXY_AUTH_TOKEN`.

## Check that it is running

Open `http://127.0.0.1:8318/health`, or run:

```powershell
Invoke-RestMethod http://127.0.0.1:8318/health
```

The response shows the upstream connection, available models, and WAF status.
If `wafCookie` is `false` right after startup, wait a few seconds for warmup.

## Connect a client

### 9Router

1. Open Providers and add an OpenAI-compatible provider.
2. Set the API type to Chat Completions.
3. Set the base URL to `http://localhost:8318/v1`.
4. Import models from `/models`.
5. Enter your AgentRouter API key in 9Router.

For a client running in Docker, use an address the container can reach. On
Windows and macOS, this is usually `http://host.docker.internal:8318/v1`. On
Linux, use the host address or a shared Docker network. See the
[9Router guide](docs/panduan-9router.md) for setup examples.

### OpenCode

Add a provider like this to `opencode.json`. Replace the API key and model ID with your values.

```json
{
  "$schema": "https://opencode.ai/config.json",
  "provider": {
    "agentrouter": {
      "npm": "@ai-sdk/openai-compatible",
      "name": "AgentRouter (local proxy)",
      "options": {
        "baseURL": "http://127.0.0.1:8318/v1",
        "apiKey": "YOUR_AGENTROUTER_KEY"
      },
      "models": {
        "deepseek-v4-flash": {
          "name": "DeepSeek V4 Flash",
          "reasoning": true,
          "tool_call": true,
          "interleaved": { "field": "reasoning_content" }
        }
      }
    }
  },
  "model": "agentrouter/deepseek-v4-flash"
}
```

The proxy forwards the API key to AgentRouter. It does not store the key.

## Dashboard

Open `http://127.0.0.1:8318/` to view proxy status and manage models.

- Overview shows upstream health, active streams, model counts, and the circuit breaker.
- Models lists available and temporarily locked models, with controls to unlock them.
- Logs shows request and retry details. Performance summaries use the latest
  500 local log entries and reset when the proxy restarts.
- The client generator provides example configurations for common clients.
- Check-in controls are available when `CHECKIN_WORKDIR` is configured.

Performance summaries cover requests sent through this proxy. They are not
billing data; use the AgentRouter console for billing.

## API routes

| Method | Route | Purpose |
|---|---|---|
| GET | `/health` | Proxy health and status |
| GET | `/v1/models`, `/models` | Available models |
| POST | `/v1/chat/completions` | OpenAI Chat Completions |
| POST | `/v1/messages`, `/messages` | Anthropic Messages |
| POST | `/v1/responses`, `/v1/responses/compact` | OpenAI Responses |
| POST | `/v1/completions`, `/v1/embeddings`, `/v1/moderations`, `/v1/rerank`, `/v1/edits` | Additional OpenAI-compatible routes |
| POST | `/v1/images/generations`, `/v1/images/edits` | Image routes |
| POST | `/v1/audio/transcriptions`, `/v1/audio/translations`, `/v1/audio/speech` | Audio routes |
| POST | `/v1/alpha/search` | Search |
| POST | `/v1/messages/count_tokens` | Local token estimate |

Unknown paths return `404`; unsupported methods return `405`. Native Gemini
`generateContent` routes (`/v1beta/...`) are not supported by this proxy.
Configure Gemini through a separate provider.

## Configuration

Use environment variables to change settings. `.env.example` lists every
supported option. Docker Compose reads `.env`; when running the binary
directly, set variables in your shell.

| Setting | Default | Description |
|---|---|---|
| `LISTEN_ADDRESS` | `127.0.0.1` | Bind address for a direct run. Compose uses `0.0.0.0` inside the container. |
| `LISTEN_PORT` | `8318` | Local proxy port |
| `PROXY_AUTH_TOKEN` | unset | Optional token for proxied requests and dashboard APIs. Health and model-list routes remain open. |
| `SPOOF_PROFILE` | `opencode` | CLI header profile sent upstream |
| `AR_API_KEY` | unset | Enables dynamic model discovery |
| `RETRY_POLICY` | `legacy` | Use `bounded` to share one retry limit across recovery paths |
| `MAX_RETRIES` | `2` | Extra attempts; in bounded mode this is the shared limit |
| `RETRY_BUDGET_MS` | `180000` | In bounded mode, how long another retry may start |
| `RETRY_MAX_DELAY_MS` | `10000` | Maximum bounded retry wait, including `Retry-After` |
| `RETRY_ON_5XX` | `false` | Retry upstream 5xx responses when enabled |
| `THINKING_MODE` | `auto` | DeepSeek reasoning-error recovery mode |
| `STRIP_THINKING_TAGS` | `true` | Remove `<think>` tags from OpenAI-format streams |
| `MAX_CHAT_TOOL_OUTPUT_BYTES` | `48000` | Maximum forwarded tool-output size for Chat Completions |

### Retry behavior

`RETRY_POLICY=legacy` preserves the existing retry behavior. In `bounded`
mode, `MAX_RETRIES` is a request-wide limit across transport, WAF, reasoning,
5xx, and eligible early-stream recovery. The retry budget only limits when
another attempt can start; it does not stop a response or stream that is
already running.

The proxy passes HTTP 429 responses through immediately. It honors a valid
`Retry-After` within `RETRY_MAX_DELAY_MS` and returns the upstream response if
the requested delay is too long or ambiguous. Bounded mode does not follow 307
or 308 redirects, which avoids silently replaying a POST. Retrying a POST can
repeat upstream work or billing, so 5xx retries are off by default.

### DeepSeek reasoning errors

When AgentRouter returns a “thinking must be passed back” error,
`THINKING_MODE=auto` retries the original request and then retries with thinking
disabled. This only happens before response content has been sent to the client.

- `auto`: retry the original request, then disable thinking if needed.
- `on`: retry the original request only.
- `off`: send DeepSeek Chat Completions requests with thinking disabled.

`DUMP_400=true` can save request and response bodies for debugging. These files
may contain prompts and code; keep them private and do not commit them.

### Prompt handling

When running the binary directly, an unset `INJECT_SYSTEM_PROMPT` uses the
built-in engineering instruction. Set it to custom text to replace the
instruction, or set it to an empty value to disable injection. Docker Compose
disables injection by default unless you set this variable in `.env`.

## Troubleshooting

| Problem | What to check |
|---|---|
| The proxy does not start | Check whether port `8318` is already in use and review startup errors. |
| `wafCookie` is false | Wait a few seconds for startup warmup, then check the proxy logs. |
| A model returns repeated errors | Check `/v1/models` and AgentRouter model status. The proxy temporarily hides failing models and probes them for recovery. |
| A request returns 401 | Check the AgentRouter key in your client. If `PROXY_AUTH_TOKEN` is set, pass that token to the proxy too. |
| A stream ends while the model is thinking | Check `SSE_IDLE_TIMEOUT_MS`. The default is 10 minutes. |
| A Docker client cannot connect | Use a host-reachable address such as `host.docker.internal` on Windows/macOS, or connect both containers to a shared network. |
| A prompt behaves unexpectedly | Check `INJECT_SYSTEM_PROMPT`. Compose disables the built-in instruction unless you set a value. |

## Development

```bash
go test ./...
go vet ./...
go build ./...
```

For race checks, run `go test -race ./...` with CGO and a C compiler enabled.

## More information

- [9Router setup guide (Indonesian)](docs/panduan-9router.md)
- [Original project](https://github.com/trefeon/agentrouter-spoof-proxy)

## License

MIT
