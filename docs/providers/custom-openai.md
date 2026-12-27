# OpenAI-compatible providers (`custom-openai`)

The `custom-openai` provider type: any endpoint that speaks the OpenAI
chat-completions wire. The type is the validation and routing vocabulary;
the console creates one provider per endpoint through the custom-provider
form, and the shared type itself is not a card in the catalogue [S5]. This
page describes the wire a custom provider uses, not one vendor's service:
limits, headers and error details that depend on the endpoint are marked
**not verified** and remain the endpoint operator's contract.

## Base address

| Part | Value | Source |
|---|---|---|
| Root | operator-supplied `base_url`, required; it includes the version prefix, e.g. `https://api.example.com/v1` | S4, S5, S6 |
| Chat | `POST {base_url}/chat/completions` | S4 |
| Model list | `GET {base_url}/models` | S4 |
| Default root | none; the save refuses an empty `base_url` | S4 |

The endpoint belongs to the custom provider row, not to shared type
settings [S5, S6]. A chain entry naming the type expands to every account
of it; a request for `<tag>/<model>` resolves to the provider whose tag
matches [S5].

## Sign-in

| Fact | Value | Source |
|---|---|---|
| Authentication | `Authorization: Bearer <api_key>` when a key is configured; no header when it is empty | S4 |
| Key required? | no; an auth-free local endpoint is a legal provider | S4, S5 |
| Storage | the key is sealed into the encrypted provider-token store as kind `access_token`; it never enters the config | S6 |
| Accounts | every key of a provider is a separate provider row sharing its tag; the endpoint lives in each row's config | S5, S6 |
| OAuth | none | S4 |

The proxy's client key authenticates the client; the upstream key
authenticates the account [S6]. A keyless account still routes, and the
upstream answers the auth failure [S4].

## Status table

The statuses below are the OpenAI chat-completions contract at the pinned
OpenAPI revision [S1], plus the shared classifier's reading of statuses the
spec does not list [S3]. A compatible endpoint may add or omit statuses;
those are **not verified** for any given endpoint.

| Status | Meaning | Proxy reaction |
|---|---|---|
| 400 | Invalid chat request or incompatible request parameters [S1] | `client_error` → terminal. A 400 whose message matches a classifier capability-gap or context-window marker becomes `capability_gap` or `context_window_exceeded` → fail over [S3]. |
| 401 | Missing, revoked or unauthorized API key [S1] | `client_error` → terminal; counts toward the breaker [S3]. |
| 403 | The credential lacks access to the resource [S1] | `client_error` → terminal; counts toward the breaker [S3]. |
| 404 | The requested model or referenced resource was not found [S1] | `client_error` → terminal [S3]. |
| 408 | Request timeout [S3] | `server_error` → retry the same provider with backoff, fail over on budget exhaustion [S3]. Not listed by the pinned chat operation [S1]. |
| 429 | Rate limit exceeded [S1] | `rate_limit` → retry the same provider with backoff, honoring `Retry-After`; fail over on budget exhaustion [S3]. |
| 500 | Internal error while processing the completion [S1] | `server_error` → retry the same provider, then fail over on budget exhaustion [S3]. |
| 503 | The service is temporarily unavailable or the model is overloaded [S1] | `server_error` → retry the same provider, then fail over on budget exhaustion [S3]. |
| other 4xx | A request the endpoint rejects | `client_error` → terminal [S3]. |
| 529 | Overloaded (the Anthropic overload status; the shared classifier places it with 5xx) [S3] | `server_error` → retry the same provider, then fail over [S3]. |
| no response | The request never reached the endpoint, or the connection failed after it went out | `network` or `transport`: a failed dial retries the same provider, an unresolvable name or rejected certificate fails over at once; a sent request with no response retries the same provider, then fails over [S3]. |
| any status after the first streamed block | Mid-stream failure | Terminal: never retried, never swapped [S3]. |

The body code is consulted before the status when the error body carries
one [S3]:

| Body `error.code` | Class and reaction |
|---|---|
| `rate_limit_exceeded` | `rate_limit` → retry same with backoff, then fail over [S3] |
| `server_error` | `server_error` → retry same with backoff, then fail over [S3] |
| `content_filter`, `content_policy_violation` | `content_filter` → terminal, never failed over [S3] |
| `insufficient_quota` | `insufficient_quota` → fail over at once, no same-provider retry; the account is set aside until the latest known deadline [S3] |
| `context_length_exceeded` | `context_window_exceeded` → fail over (the model is too small, the request is valid) [S3] |
| `unsupported_content`, `image_not_supported`, or a 400 message naming an unsupported image/multimodal input | `capability_gap` → fail over [S3] |
| any other code | fall through to the status table [S3] |

## Limits and headers

| Fact | Value | Source |
|---|---|---|
| `Retry-After` on 429 | optional integer seconds, minimum 1; the service returns it only when it has computed a retry delay | S1 |
| `Retry-After` on 503 | optional integer seconds, minimum 1; same condition | S1 |
| Other rate-limit headers | **not stated** in the pinned OpenAPI | S1 |
| Numeric limits and windows | **not verified** for a general OpenAI-compatible endpoint; they belong to the endpoint | — |

The proxy reads only `Retry-After` from a non-2xx response; it does not read
a rate-limit header family [S4]. The backoff starts at 250 ms, doubles to a
default 3 s ceiling, and the default budget is two retries per provider;
an announced wait at or below the ceiling replaces the backoff, a longer
one sets the account aside for the announced window and fails over [S3].

## Error response shape

The pinned OpenAPI's `ErrorResponse` wraps one `Error` object whose `type`,
`message`, `param` and `code` are required; `param` and `code` are nullable
strings [S1]:

```json
{
  "error": {
    "message": "Rate limit reached for requests. Please try again later.",
    "type": "rate_limit_exceeded",
    "param": null,
    "code": "rate_limit_exceeded"
  }
}
```

The golden error fixture records the same shape and the error-code guide's
convention that a 429 should honor `Retry-After` [S2]. The proxy's error
decoder reads `error.message`, `error.type` and a string `error.code`; a
non-JSON body, or a body without that envelope, keeps its raw text as the
message [S4]. The OpenAI spec also allows a text/plain JSON-encoded body on
401/403 [S1]; such a body is treated as raw text by the same fallback [S4].

## Streaming events

`POST /chat/completions` with `"stream": true` answers `text/event-stream`.
The framing is data-only SSE: each event is a `data: {...}` line carrying a
`chat.completion.chunk` object, with no `event:` line; the normal terminal
frame is the literal `data: [DONE]` followed by a blank line [S1]. A failure
after streaming has started may instead put a JSON object with an `error`
field in a data frame; an interrupted stream may end without the marker
[S1].

The proxy maps the first chunk's `delta.role`, text fragments in
`delta.content`, thinking fragments in `delta.reasoning_content` (the
Ollama-style extension the codec also accepts), tool-call fragments
assembled by index, the `finish_reason` chunk, an optional usage-only final
chunk, and the `[DONE]` sentinel [S4, S7, S2]. A stream that ends without the
terminal marker becomes a terminal error event; no retry happens after the
first streamed block [S7, S3].

## Sources

| ID | Source | Revision | Read |
|---|---|---|---|
| S1 | [openai/openai-openapi `openapi.yaml`](https://github.com/openai/openai-openapi/blob/73e5f9e04696bb074c9a1bc9e8b0e28b920f7270/openapi.yaml) | OpenAPI title version 2.3.0, commit `73e5f9e` | 2026-12-15 |
| S2 | `testdata/golden/openai/error.meta.json`, `chat-stream.meta.json`, `chat-response-reasoning.meta.json` | fixtures read from `developers.openai.com` and the Ollama reasoning report; fixture dates 2026-09-10 | 2026-12-15 |
| S3 | `internal/routing/errorclass.go`; [`docs/api/errors.md`](../api/errors.md#failure-classification); [`docs/routing-and-fallbacks.md`](../routing-and-fallbacks.md#failover-semantics) | tree `995f834` | 2026-12-15 |
| S4 | `internal/provider/custom/custom.go`; `internal/provider/internal/httpx/httpx.go` | tree `995f834` | 2026-12-15 |
| S5 | [`docs/operating.md`](../operating.md#providers-and-accounts) | tree `995f834` | 2026-12-15 |
| S6 | [`docs/api/admin.md`](../api/admin.md#providers); [`docs/security.md`](../security.md#api-keys-and-the-master-key) | tree `995f834` | 2026-12-15 |
| S7 | `internal/translate/openai/stream.go`; `internal/translate/openai/openai.go` | tree `995f834` | 2026-12-15 |
