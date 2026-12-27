# Ollama (native)

The `ollama-native` provider type: a native Ollama server at `/api/chat`
with NDJSON streaming and `/api/tags` model discovery. It is the native
sibling of the OpenAI-compatible [Ollama Cloud](ollama-cloud.md) provider
[S1, S4].

## Base address

| Part | Value | Source |
|---|---|---|
| Default root | `http://localhost:11434` | S4 |
| Chat | `POST /api/chat` | S1, S4 |
| Model list | `GET /api/tags` | S1, S4 |

`base_url` is optional; an empty value selects the local default [S4, S5].
The paths ride the root; the server's own `/api` prefix is part of the path
[S4].

## Sign-in

| Fact | Value | Source |
|---|---|---|
| Authentication | `Authorization: Bearer <api_key>` when a key is configured; no header when it is empty | S4 |
| Key required? | no; a local server usually runs keyless | S4 |
| Storage | a configured key is sealed into the encrypted provider-token store as kind `access_token` | S4, S6 |
| OAuth | none | S4 |

A local server can run keyless; cloud models requested through a local
server require a sign-in or key, and a 401 may carry a `signin_url` [S2].
The proxy sends the Bearer header only when the account has a key [S4].

## Status table

The pinned OpenAPI documents the 200 response of `/api/chat` and the NDJSON
stream body [S1]; the general errors page lists the status families the
server can return [S2]. The reactions are the shared classifier [S3].

| Status | Meaning | Proxy reaction |
|---|---|---|
| 400 | Bad request: missing parameters or invalid JSON [S2]; the pinned OpenAPI's endpoint-specific 400 descriptions add unsupported models or runners and inputs over a limit for the endpoints it defines [S1] | `client_error` → terminal. A 400 whose message matches a classifier capability-gap or context-window marker becomes `capability_gap` or `context_window_exceeded` → fail over [S3]. |
| 401 | Missing or invalid cloud credentials; through a local server the response may include a `signin_url` [S2] | `client_error` → terminal; counts toward the breaker [S3]. |
| 402 | A cloud model needs paid usage, credits are depleted, or payment failed [S2] | `client_error` → terminal [S3]. |
| 403 | Cloud disabled, account suspended, or insufficient permission [S2] | `client_error` → terminal; counts toward the breaker [S3]. |
| 404 | Model not found [S2] | `client_error` → terminal [S3]. |
| 413 | The request or input exceeds an endpoint's size limit [S2] | `client_error` → terminal [S3]. |
| 429 | Too many requests: request rate or usage limit exceeded [S2] | `rate_limit` → retry the same provider with backoff, honoring `Retry-After` when present; fail over on budget exhaustion [S3]. The Ollama Cloud 429 wording split does not apply to this type: the native provider has no quota reader [S4, S3]. |
| 500 | Internal server error [S2]; the pinned OpenAPI describes model loading, rendering or scoring failure on the endpoints it defines [S1] | `server_error` → retry the same provider with backoff, fail over on budget exhaustion [S3]. |
| 502 | A cloud model could not be reached [S2] | `server_error` → retry the same provider, then fail over [S3]. |
| 503 | The server is overloaded or its request queue is full [S2] | `server_error` → retry the same provider, then fail over on budget exhaustion [S3]. |
| other 4xx | Any remaining client rejection | `client_error` → terminal [S3]. |
| no response | The request never reached the server, or the connection failed after it went out | `network` or `transport`: a failed dial retries the same provider, an unresolvable name or rejected certificate fails over at once; a sent request with no response retries the same provider, then fails over [S3]. |
| any status after the first streamed block | Mid-stream failure | Terminal: never retried, never swapped [S3]. |

## Limits and headers

| Fact | Value | Source |
|---|---|---|
| Local queue limit | the server returns 503 when its request queue is full; the queue size is the server's `OLLAMA_MAX_QUEUE` setting | S2 |
| Rate-limit headers | **not stated** for `/api/chat` | S1, S2 |
| `Retry-After` | **not stated** for `/api/chat`; the errors page describes it for the cloud usage and balance endpoints, not the native chat path | S2 |
| Numeric limits and windows | **not stated**; they are the local server's or the cloud plan's | S2 |

The proxy reads `Retry-After` when a response carries one and otherwise uses
its own backoff: 250 ms doubling to a default 3 s ceiling, with a default
budget of two retries per provider [S4, S3].

## Error response shape

The pinned OpenAPI's `ErrorResponse` is a plain string property:

```json
{"error": "the model failed to generate a response"}
```

[S1]

The errors page confirms that errors carry the message in `error` and may
add a `signin_url` on a local server's 401 [S2]. The proxy's native decoder
reads `error`; a body that does not match keeps its raw text as the message
[S4].

## Streaming events

`/api/chat` streams NDJSON: each line is a standalone JSON object, not an
SSE `data:` frame. The final line carries `done: true`, `done_reason`, and
the usage counts; partial lines carry `message.content`, optional
`message.thinking` and optional `message.tool_calls` fragments [S1, S7]. The
pinned OpenAPI declares the stream body as `application/x-ndjson` with the
`ChatStreamEvent` schema [S1].

The proxy maps content, thinking and tool-call fragments and ends on the
terminal `done` line. A stream that stops without `done: true` becomes a
terminal error event; once a block has been streamed, the request is never
retried or swapped [S4, S3].

## Sources

| ID | Source | Revision | Read |
|---|---|---|---|
| S1 | [ollama/ollama `docs/openapi.yaml`](https://github.com/ollama/ollama/blob/b207a5a319ba8bd21d5ca607cfb460b46ad6f946/docs/openapi.yaml) | commit `b207a5a319ba8bd21d5ca607cfb460b46ad6f946` | 2026-12-15 |
| S2 | [Ollama — Errors](https://docs.ollama.com/api/errors) | live page, no version selector | 2026-12-15 |
| S3 | `internal/routing/errorclass.go`; [`docs/api/errors.md`](../api/errors.md#failure-classification); [`docs/routing-and-fallbacks.md`](../routing-and-fallbacks.md#failover-semantics) | tree `995f834` | 2026-12-15 |
| S4 | `internal/provider/ollamanative/ollamanative.go`; `internal/provider/internal/httpx/httpx.go` | tree `995f834` | 2026-12-15 |
| S5 | `internal/server/webui/providertypes.go`; `internal/server/webui/providervalid.go` | tree `995f834` | 2026-12-15 |
| S6 | [`docs/api/admin.md`](../api/admin.md#providers); [`docs/security.md`](../security.md#api-keys-and-the-master-key) | tree `995f834` | 2026-12-15 |
| S7 | `testdata/golden/ollama/chat-stream.ndjson.meta.json`; `chat-response.meta.json` | fixtures read from `docs.ollama.com` on 2026-09-10 | 2026-12-15 |
