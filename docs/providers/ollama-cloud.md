# Ollama Cloud

The `ollama-cloud` provider type: Ollama's hosted API at `ollama.com`,
spoken through its OpenAI-compatible chat endpoint. It is a chat provider
(an LLM chain entry), not the web-tool backend; that account type is
[Ollama Cloud Web Tools](ollama-cloud-web.md) [S7, S8].

## Base address

| Part | Value | Source |
|---|---|---|
| Default root | `https://ollama.com` | S1, S8 |
| Chat | `POST /v1/chat/completions` | S2, S8 |
| Model list | `GET /v1/models` | S2, S8 |
| Model facts during sync | `POST /api/show` with `{"model":"<id>"}` | S8 |

`base_url` is optional and overrides the root; an empty value selects the
default. The `/v1` version prefix rides the endpoint paths, so an override
still appends `/v1/chat/completions`, `/v1/models` and `/api/show` [S8].
The OpenAI-compatible client configuration documented by Ollama uses
`https://ollama.com/v1` as the SDK base URL — the same endpoint with the
version prefix in the base [S2].

## Sign-in

| Fact | Value | Source |
|---|---|---|
| Authentication | `Authorization: Bearer <OLLAMA_API_KEY>` | S1, S2 |
| Account model | one API key per account; several keys are several accounts | S7, S8 |
| Storage | the key is sealed into the encrypted provider-token store as kind `access_token`; it never enters the provider config | S6 |
| OAuth | none | S8 |
| Quota-card cookie | optional `__Secure-session` cookie from a signed-in browser; stored as its own sealed token row and used only for the Quota page, not for chat requests | S7 |

The API key is created on the Ollama account's keys page [S2]. A keyless
account is a legal save; it constructs and fails at call time with the
upstream's auth error [S8].

## Status table

The table follows the shared classification [S5]. Ollama's documented
general status codes are 400, 401, 402, 403, 404, 413, 429, 500, 502 and 503
[S3]; the pinned OpenAPI documents most of these on the endpoints it defines,
including 429 with `Retry-After` on the usage and balance endpoints [S1].

| Status | Meaning | Proxy reaction |
|---|---|---|
| 400 | Bad request: missing parameters or invalid JSON [S3]; the pinned OpenAPI gives the endpoint-specific 400 meanings (unsupported model or runner, an input over a limit) for the endpoints it defines [S1] | `client_error` → terminal. A 400 whose message matches a classifier capability-gap or context-window marker becomes `capability_gap` or `context_window_exceeded` → fail over [S5]. |
| 401 | Missing or invalid cloud credentials [S3] | `client_error` → terminal; counts toward the breaker [S5]. |
| 402 | Payment required: paid usage required, credits depleted, or payment failed [S3] | `client_error` → terminal. The plain Ollama error body carries no `insufficient_quota` code, so no quota set-aside applies [S5]. |
| 403 | Cloud disabled, account suspended, or insufficient permission [S3] | `client_error` → terminal; counts toward the breaker [S5]. |
| 404 | Model does not exist [S3] | `client_error` → terminal [S5]. |
| 413 | Request or input exceeds an endpoint's size limit [S3] | `client_error` → terminal [S5]. |
| 429 | See the two readings below | `rate_limit` or `insufficient_quota` |
| 500 | Internal server error [S3]; the pinned OpenAPI describes model loading, rendering or scoring failure on the endpoints it defines [S1] | `server_error` → retry the same provider with backoff, fail over when the retry budget is spent [S5]. |
| 502 | Bad gateway: a cloud model could not be reached [S3] | `server_error` → retry the same provider, then fail over on budget exhaustion [S5]. |
| 503 | Server overloaded or a service temporarily unavailable [S3] | `server_error` → retry the same provider, then fail over on budget exhaustion [S5]. |
| no response | The request never reached the provider, or the connection failed after it went out [S5] | `network` or `transport`: a failed dial retries the same provider, an unresolvable name or rejected certificate fails over at once; a sent request that got no response retries the same provider, then fails over [S5]. |
| any status after the first streamed block | Mid-stream failure [S5] | Terminal: never retried, never swapped [S5]. |

### The two readings of 429

Ollama Cloud answers both a full request queue and an exhausted usage
window with 429; the official status list says 429 covers "request rate or
usage limit exceeded" [S3]. The proxy reads the body wording to separate
them; that reading belongs to this provider type alone [S5].

| 429 body wording | Meaning | Proxy reaction |
|---|---|---|
| `too many concurrent requests` | The account's request queue is full. The proxy's own documentation states that the reported wait is 10–20 seconds [S5]. | `rate_limit`: retry the same provider with backoff, honoring `Retry-After`; fail over when the retry budget is spent. An announced wait beyond the backoff ceiling sets the account aside for that window and fails over at once [S5]. |
| `session usage limit`, `weekly usage limit`, `upgrade for higher limits` | An account usage window is exhausted. The wording names the session or weekly window, or no window (`upgrade for higher limits`) [S4, S5]. | `insufficient_quota`: no same-provider retry; fail over at once. The account is set aside until the latest known deadline — the named window's reset or an announced wait — and re-probed hourly when no deadline is known [S5]. |
| any other 429 body | A rate rejection that names neither condition [S5] | `rate_limit`, as above [S5]. |

The exact wording markers are the proxy's documented reading, not a list in
Ollama's API reference [S5]. **Not verified:** the pinned OpenAPI and the
OpenAI-compatibility page do not enumerate the chat endpoint's 429 wordings
[S1, S2]; the two meanings are documented [S3], the wording split is not.
The session and weekly windows themselves are documented for plans that
carry session and weekly limits on the balance endpoint
(`remaining_percent`, `resets_at`) [S4].

## Limits and headers

| Fact | Value | Source |
|---|---|---|
| `Retry-After` | integer seconds, minimum 1, on 429 responses of `/api/usage` and `/api/balance`; the errors page says to wait the specified seconds when a 429 carries it | S1, S3 |
| Chat rate-limit headers | **not stated** in the pinned OpenAPI or the OpenAI-compatibility page | S1, S2 |
| Chat rate-limit windows and numeric limits | **not stated**; the docs describe 429 as request rate or usage limit exceeded without values | S3 |
| Balance and usage probes | 10 requests per minute per user, shared across API keys and devices, with `Retry-After` on 429 | S4, S9 |
| Session/weekly windows | plans with session and weekly limits return `session` and `weekly` objects with `remaining_percent` (0–100) and `resets_at` (UTC) | S4 |

The proxy reads `Retry-After` from a chat response and honors it for a
same-provider retry up to the backoff ceiling; a longer announced wait sets
the account aside for the window it named [S5, S8]. It does not read any
other rate-limit header from the chat endpoint [S8]. The backoff starts at
250 ms, doubles to a default 3 s ceiling, and the default budget is two
retries per provider [S5].

## Error response shape

The pinned OpenAPI's `ErrorResponse` is a plain string property:

```json
{"error": "the model failed to generate a response"}
```

[S1]

The errors page states that errors use that `error` property, and adds that
OpenAI-compatible and Anthropic-compatible endpoints "generally" return
structured error objects with fields such as `error.message` and
`error.type` [S3]. The exact non-2xx body of the cloud
`/v1/chat/completions` endpoint is not defined in the pinned OpenAPI or on
the OpenAI-compatibility page. **Not verified:** which of the two shapes
the cloud chat endpoint returns.

The provider's chat error decoder expects the plain Ollama shape. When the
body is a different JSON object or is not JSON, the raw body text is kept as
the error message, not discarded [S8]. That is how the 429 wording remains
readable when the body is the structured form.

## Streaming events

The OpenAI-compatibility page lists streaming as a supported feature of
`/v1/chat/completions` [S2]. The event framing is the OpenAI chat-completions
wire: data-only SSE (`data: {...}` frames, no `event:` lines), a final
`data: [DONE]` sentinel, and a chunk object whose `choices[0].delta` carries
the text, tool-call fragments and finish reason [S10]. **Not verified:**
Ollama's page does not enumerate the chunk fields or the `[DONE]` sentinel;
the framing is the OpenAI chat contract the codec implements [S2, S10].
Ollama also lists reasoning/thinking control as a supported feature [S2];
its `reasoning_content` delta is the thinking text the codec reads [S11].

The proxy relays text deltas, thinking deltas and tool-call fragments,
finishes on the terminal chunk, and treats a stream that ends without
`[DONE]` as a terminal error event — never a retry after the first block
[S11, S5].

## Sources

| ID | Source | Revision | Read |
|---|---|---|---|
| S1 | [ollama/ollama `docs/openapi.yaml`](https://github.com/ollama/ollama/blob/b207a5a319ba8bd21d5ca607cfb460b46ad6f946/docs/openapi.yaml) | commit `b207a5a319ba8bd21d5ca607cfb460b46ad6f946` | 2026-12-15 |
| S2 | [Ollama — OpenAI compatibility](https://docs.ollama.com/api/openai-compatibility) | live page, no version selector | 2026-12-15 |
| S3 | [Ollama — Errors](https://docs.ollama.com/api/errors) | live page, no version selector | 2026-12-15 |
| S4 | [Ollama — Balance](https://docs.ollama.com/api/balance) | live page, no version selector | 2026-12-15 |
| S5 | `internal/routing/errorclass.go`; [`docs/api/errors.md`](../api/errors.md#ollama-cloud-429-a-full-queue-or-an-exhausted-window); [`docs/routing-and-fallbacks.md`](../routing-and-fallbacks.md#failover-semantics) | tree `995f834` | 2026-12-15 |
| S6 | [`docs/api/admin.md`](../api/admin.md#providers); `internal/storage/tokens.go` | tree `995f834` | 2026-12-15 |
| S7 | [`docs/operating.md`](../operating.md#the-session-cookie); `internal/server/providers.go` | tree `995f834` | 2026-12-15 |
| S8 | `internal/provider/ollamacloud/ollamacloud.go`; `internal/provider/internal/httpx/httpx.go` | tree `995f834` | 2026-12-15 |
| S9 | [Ollama — Cloud usage](https://docs.ollama.com/api/cloud-usage) | live page, no version selector | 2026-12-15 |
| S10 | [openai/openai-openapi `openapi.yaml`](https://github.com/openai/openai-openapi/blob/73e5f9e04696bb074c9a1bc9e8b0e28b920f7270/openapi.yaml) | OpenAPI title version 2.3.0, commit `73e5f9e` | 2026-12-15 |
| S11 | `internal/translate/openai/stream.go`; `internal/translate/openai/openai.go` | tree `995f834` | 2026-12-15 |
