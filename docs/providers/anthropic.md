# Anthropic

The `anthropic` provider type: the native Anthropic Messages API
(`/v1/messages`) authenticated with an API key. The OAuth variant of the
same wire is [Anthropic OAuth](anthropic-oauth.md) [S4, S5].

## Base address

| Part | Value | Source |
|---|---|---|
| Root | operator-supplied `base_url`, required; e.g. `https://api.anthropic.com` | S4, S5 |
| Chat | `POST {base_url}/v1/messages` | S4 |
| Model list | `GET {base_url}/v1/models?limit=1000` | S4 |
| API version header | `anthropic-version: 2023-06-01` | S4, S6 |

The `/v1/messages` path is fixed; only the root is configuration [S4]. The
same API version header is announced on every request unless the forwarded
client headers already carry one [S4].

## Sign-in

| Fact | Value | Source |
|---|---|---|
| Authentication | `x-api-key: <api_key>` — never `Authorization` | S4 |
| Account model | one API key per account; several keys are several accounts | S5, S7 |
| Storage | the key is sealed into the encrypted provider-token store as kind `access_token`; it never enters the config | S7 |
| OAuth | none; use the `anthropic-oauth` type for a Teams/Enterprise sign-in | S4, S8 |

The proxy's client key authenticates the client; the upstream `x-api-key`
authenticates the account [S7]. The provider does not set a Bearer header
[S4].

## Status table

The statuses and their `error.type` names are the official error reference
[S1]; the reactions are the shared classifier [S3].

| Status | Meaning | Proxy reaction |
|---|---|---|
| 400 | `invalid_request_error`: the request format or content is wrong; also used for other 4XX cases not listed here [S1] | `client_error` → terminal. A 400 whose message matches a classifier capability-gap or context-window marker becomes `capability_gap` or `context_window_exceeded` → fail over [S3]. |
| 401 | `authentication_error`: malformed, revoked or expired credential [S1] | `client_error` → terminal; counts toward the breaker [S3]. |
| 402 | `billing_error`: a billing or payment problem [S1] | `client_error` → terminal [S3]. |
| 403 | `permission_error`: the key lacks permission for the resource [S1] | `client_error` → terminal; counts toward the breaker [S3]. |
| 404 | `not_found_error`: the requested resource was not found [S1] | `client_error` → terminal [S3]. |
| 409 | `conflict_error`: the request conflicts with the resource's current state [S1] | `client_error` → terminal [S3]. |
| 413 | `request_too_large`: the request exceeds the endpoint's byte limit [S1] | `client_error` → terminal [S3]. |
| 429 | `rate_limit_error`: a rate limit, a tier spend cap, or a Claude Code workspace spend limit [S1] | `rate_limit` → retry the same provider with backoff, honoring `Retry-After` when present; fail over on budget exhaustion [S3]. A spend-cap 429 carries no `retry-after` and keeps failing until access resumes [S1]; the proxy cannot tell it from a rate limit and retries within the same budget before failing over [S3]. |
| 500 | `api_error`: an unexpected internal error; a `timeout_error` can also arrive with 500 [S1] | `server_error` → retry the same provider with backoff, fail over on budget exhaustion [S3]. |
| 503 | A 5xx; `overloaded_error` with 503 counts as a 5xx, not as a 529 [S1] | `server_error` → retry the same provider, then fail over [S3]. |
| 504 | `timeout_error`: the request timed out while processing [S1] | `server_error` (the shared classifier places every 5xx here) → retry the same provider, then fail over [S3]. |
| 529 | `overloaded_error`: the API is temporarily overloaded [S1] | `server_error` → retry the same provider, then fail over on budget exhaustion [S3]. |
| other 4xx | Any remaining client rejection | `client_error` → terminal [S3]. |
| no response | The request never reached the provider, or the connection failed after it went out | `network` or `transport`: a failed dial retries the same provider, an unresolvable name or rejected certificate fails over at once; a sent request with no response retries the same provider, then fails over [S3]. |
| any status after the first streamed block | Mid-stream failure | Terminal: never retried, never swapped [S3]. |

Anthropic's error object carries `error.type` but no `error.code`; the
proxy's body-code tier therefore stays empty and the status decides, except
for the message-based capability-gap and context-window signals [S4, S3].

## Limits and headers

| Fact | Value | Source |
|---|---|---|
| `retry-after` | seconds to wait; not every 429 carries it — a spend-cap 429 never does | S2 |
| `anthropic-ratelimit-requests-limit`, `-remaining`, `-reset` | requests-per-minute limit, remaining count and RFC 3339 reset instant | S2 |
| `anthropic-ratelimit-tokens-limit`, `-remaining`, `-reset` | token limit, remaining (rounded to the nearest thousand) and reset instant | S2 |
| `anthropic-ratelimit-input-tokens-*`, `anthropic-ratelimit-output-tokens-*` | the same three fields for input and output tokens | S2 |
| `x-should-retry` | on a 500, `false` means the SDK should not retry | S1 |
| `request-id` | every response carries a unique request ID; the same value appears as `request_id` in error bodies | S1 |
| Numeric limits and windows | published per model and usage tier as RPM, ITPM and OTPM tables | S2 |

The proxy reads only `Retry-After` from a non-2xx response [S4]. It does not
read the `anthropic-ratelimit-*` headers, `x-should-retry` or `request-id`
[S4]. A 500 with `x-should-retry: false` is therefore still retried within
the same-provider budget and failed over when the budget is spent [S3, S4].
The backoff starts at 250 ms, doubles to a default 3 s ceiling, and the
default budget is two retries per provider; an announced wait at or below
the ceiling replaces the backoff, a longer one sets the account aside for
the announced window and fails over [S3].

## Error response shape

The official error body is a top-level `error` object with `type` and
`message`, plus a `request_id`:

```json
{
  "type": "error",
  "error": {
    "type": "not_found_error",
    "message": "The requested resource could not be found."
  },
  "request_id": "req_011CSHoEeqs5C35K2UUqR7Fy"
}
```

[S1]

Some errors add `error.details.error_code`; the set of codes can grow [S1].
The proxy's error decoder reads `error.message` and `error.type`; it does
not read `error.details.error_code` or `request_id`, and a body that does not
match the envelope keeps its raw text as the message [S4]. A 400 body whose
message names an unsupported image/multimodal input or an input over the
model's context window is read by the message heuristics [S3].

## Streaming events

The Messages API sends named SSE events, each with an `event:` line and a
matching `type` in its JSON data. The documented flow is [S6]:

1. `message_start` — a `Message` object with empty content [S6].
2. Per content block: `content_block_start`, any number of
   `content_block_delta`, then `content_block_stop` [S6].
3. One or more `message_delta` events with top-level changes [S6].
4. `message_stop` [S6].

`ping` events may appear anywhere [S6]. A `content_block_delta` carries one
of `text_delta`, `thinking_delta`, `signature_delta` or `input_json_delta`
[S6]. An error can arrive after the HTTP 200 as a named `error` event with
`error.type` and `error.message` [S6]; `overloaded_error` corresponds to the
non-streaming 529 [S6].

The proxy relays the events to the client's surface, turns `ping` into a
keepalive, and turns an upstream `error` event into a terminal error event
[S4, S3]. Once a block has been streamed, the request is never retried or
swapped [S3].

## Sources

| ID | Source | Revision | Read |
|---|---|---|---|
| S1 | [Claude API errors](https://platform.claude.com/docs/en/api/errors) | live page; API version `2023-06-01` | 2026-12-15 |
| S2 | [Rate limits](https://platform.claude.com/docs/en/api/rate-limits) | live page; API version `2023-06-01` | 2026-12-15 |
| S3 | `internal/routing/errorclass.go`; [`docs/api/errors.md`](../api/errors.md#failure-classification); [`docs/routing-and-fallbacks.md`](../routing-and-fallbacks.md#failover-semantics) | tree `995f834` | 2026-12-15 |
| S4 | `internal/provider/anthropic/anthropic.go`; `internal/provider/internal/httpx/httpx.go` | tree `995f834` | 2026-12-15 |
| S5 | `internal/server/webui/providertypes.go`; `internal/server/webui/providervalid.go` | tree `995f834` | 2026-12-15 |
| S6 | [Streaming messages](https://platform.claude.com/docs/en/build-with-claude/streaming) | live page; API version `2023-06-01` | 2026-12-15 |
| S7 | [`docs/api/admin.md`](../api/admin.md#providers); [`docs/security.md`](../security.md#api-keys-and-the-master-key) | tree `995f834` | 2026-12-15 |
| S8 | [`docs/providers/anthropic-oauth.md`](anthropic-oauth.md) | tree `995f834` | 2026-12-15 |
