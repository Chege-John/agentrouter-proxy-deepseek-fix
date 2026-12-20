# API route reference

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
