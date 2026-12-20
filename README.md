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

### Run with Go

Use Go 1.26.5 or later.

```bash
git clone https://github.com/Chege-John/agentrouter-proxy-deepseek-fix.git
cd agentrouter-proxy-deepseek-fix
go run ./cmd/proxy
```

### Run on Windows

Clone the repository once. If you already have a checkout, open PowerShell in
that folder and go straight to the build command.

```powershell
git clone https://github.com/Chege-John/agentrouter-proxy-deepseek-fix.git
cd agentrouter-proxy-deepseek-fix
```

Build after cloning or updating the source. Stop any running copy before rebuilding.

```powershell
go build -o agentrouter-proxy.exe ./cmd/proxy
```

To start the proxy, run this from the same folder.

```powershell
.\agentrouter-proxy.exe
```

The proxy starts with `THINKING_MODE=auto` and `STRIP_THINKING_TAGS=true`
by default. Set either variable before launching if you want to override it.

### Run with Docker

From the repository folder, run the Compose build.

```bash
docker compose up -d --build
```

Copy `.env.example` to `.env` if you need to change settings. Compose listens
on all container interfaces so other containers can reach it. If you expose the
proxy beyond a trusted local network, set `PROXY_AUTH_TOKEN`.

## Check that it is running

Open [the dashboard](http://127.0.0.1:8318/) or check the
[health endpoint](http://127.0.0.1:8318/health) for `"ok": true`.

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

Performance summaries cover requests sent through this proxy. Direct Gemini
Neon requests appear only in the provider's own reporting. Use the AgentRouter
console for billing.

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

Bounded retries are opt-in. The budget limits when another attempt can start.
See the [retry policy reference](docs/phase-4a-retry-policy.md) for details.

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

Windows PowerShell 5.1 removes environment variables assigned an empty string,
so the built-in instruction still applies in a direct run. PowerShell 7.5 or
later preserves `$env:INJECT_SYSTEM_PROMPT = ""`.
[Microsoft's environment variable guide](https://learn.microsoft.com/en-us/powershell/module/microsoft.powershell.core/about/about_environment_variables?view=powershell-7.5)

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

- [API route reference](docs/api-routes.md)
- [9Router setup guide (Indonesian)](docs/panduan-9router.md)
- [Original project](https://github.com/trefeon/agentrouter-spoof-proxy)

## License

MIT
