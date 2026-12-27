# Errors

Every surface answers failures in its own reference's envelope. The status
codes and the classification behind them are shared.

## Envelopes

**OpenAI-compatible** (`/v1/chat/completions`, `/v1/responses`):

```json
{"error":{"message":"…","type":"invalid_request_error","code":"invalid_request_error"}}
```

`code` mirrors `type` for proxy-generated errors; an upstream error body's
own `code` is relayed when there is one.

**Anthropic-compatible** (`/v1/messages`,
`/v1/messages/count_tokens`):

```json
{"type":"error","error":{"type":"not_found_error","message":"model: my-model"}}
```

Messages are redacted before they are written and before they are logged: a
credential that an upstream echoed into its error text comes back masked.

## Model not found (404)

A request 404s when no enabled routing rule matches the model **and** no
model row exists for it. The body is the reference's model-not-found
envelope:

```json
{"type":"error","error":{"type":"not_found_error","message":"model: <the name the client sent>"}}
```

The spelling is deliberate and load-bearing. Claude Code classifies a 404
as model-not-found — the precondition for its own model fallback and
re-selection — only when the error type is `not_found_error` **and** the
message names the model as `model: <id>`. A prose message would read as an
opaque 404 and the client could not recover.

A model that exists but currently cannot serve is a **different** answer —
see the overload case below.

## All providers unavailable (retryable)

When the model routed but every provider in its chain is cooling down — a
circuit breaker or an upstream quota/rate-limit window — the answer is
retryable and surface-specific:

| Surface | Status | Type |
|---|---|---|
| Anthropic | `529` | `overloaded_error` |
| OpenAI-compatible | `503` | `server_error` |

Unlike the 404, a client is expected to retry these. The body names the actual
state — `circuit breaker` or an upstream `quota/rate-limit` window — and, when
a deadline is known, the response carries `Retry-After` with the seconds until
the earliest provider recovers. The `route_trace` records the per-provider
`skipped (health cooldown)` events and a terminal `rejected` event naming the
cooldown and its reason.

## Status codes

| Status | Meaning | Retryable |
|---|---|---|
| `400` | Invalid request: body decode failure, an empty request (no system prompt and no messages — every upstream chat wire requires at least one message), a surface policy rejection (`anthropic_surface_non_claude=block`, `thinking_handling=block`) | no |
| `401` | Missing or invalid API key | no |
| `403` | Key present but not permitted (key scope) | no |
| `404` | No route for the model (see above) | no |
| `429` | Upstream rate limit or an exhausted usage window, relayed with the upstream's `Retry-After` when it announced one | yes, after the delay |
| `499` | The client closed the request — a log marker, never sent to a client | — |
| `502` | Transport failure to every attempted provider, or a chain whose failures differed | yes |
| `503` | OpenAI surfaces: all providers in cooldown | yes |
| `504` | A dispatch attempt ran out of time (response-header wall), or the request's own budget expired (emulation loop budget, client-side deadline) | yes |
| `529` | Anthropic surface: all providers in cooldown | yes |

## Announced waits

A request that ends because an upstream announced a wait carries that wait on
the surfaces whose reference documents one: `Retry-After`, in whole seconds
rounded up and at least one, on the Anthropic and OpenAI surfaces. It is the
wait the upstream reported — not the routing backoff ceiling — and it rides the
response also when the 429 arrived through an exhausted chain. The Ollama
error reference documents a `Retry-After` header on a 429 response — wait its
seconds before the next request — so a 429 from the Ollama endpoints carries
that header when the upstream announced one, and the error body stays the
documented `{"error":"…"}` string on `/api/chat`.

## Failure classification

Every upstream failure is classified once — the body error code first, the
HTTP status second — and the class decides what happens next. The class is
recorded per attempt in the `route_trace`.

| Class | Meaning | Reaction |
|---|---|---|
| `rate_limit` | 429, or the body code `rate_limit_exceeded` | Retry the same provider with backoff, honoring `Retry-After`; fail over when the retry budget is spent. An announced wait beyond the backoff ceiling sets the account aside for that window and fails over at once. |
| `server_error` | 408, 5xx, 529, the body code `server_error`, or a status the classifier cannot place | Retry the same provider with backoff; fail over when the retry budget is spent. An unplaceable status fails over at once. |
| `transport` | No HTTP response although the request was sent — the connection failed or a deadline expired | Retry the same provider; fail over when the retry budget is spent. |
| `network` | The request never reached the provider — the dial, the name lookup or the TLS handshake failed | A failed dial retries the same provider, then fails over; a name that does not resolve or a certificate the client rejects fails over at once. |
| `insufficient_quota` | The account is out of credit, or a usage window is exhausted — the body code `insufficient_quota`, or a provider's own wording (Ollama Cloud, below) | Fail over at once, with no same-provider retry. The account is set aside until the latest known deadline — an announced wait or the named usage window's reset — and re-probed hourly when none is known. |
| `capability_gap` | A 400 whose body code or message names an unsupported input modality (an image sent to a text-only model) | Fail over; when the whole chain failed this way, the vision fallbacks are consulted ([the vision rescue](../routing-and-fallbacks.md#the-vision-rescue)). |
| `context_window_exceeded` | A 400 whose body code or message says the input exceeds the model's window | Fail over; checked after the modality tier, so a rejection naming both stays a capability gap. |
| `client_error` | Any remaining 4xx (400/401/403/404/422, …) that carries no recognized body code | Terminal: the request or its credentials are invalid at any provider. A 401/403 also counts toward the breaker. |
| `content_filter` | The body code `content_filter` or `content_policy_violation` | Terminal, and never failed over: another provider would either reproduce the refusal or answer around a policy the operator opted into. |
| `client_abort` | The client disconnected, or a budget of ours ran out | Terminal; never evidence about the provider, so it never cools an account. |
| any class, mid-stream | The failure happened after the first streamed block | Terminal: that dispatch is never retried and the provider is never swapped. |

The retry budget (`MaxRetriesPerProvider`), its backoff ceiling
(`BackoffCeiling`), the announced-wait handling and the last-resort wait are
described under [failover semantics](../routing-and-fallbacks.md#failover-semantics).

## Ollama Cloud 429: a full queue or an exhausted window

Ollama Cloud answers both conditions with a 429, and the body wording is the
only signal that separates them. The reading belongs to that provider type
alone; the same body from another provider stays a rate limit.

| Body wording | Meaning | Reaction |
|---|---|---|
| `too many concurrent requests` | The account's request queue is full; the responses report a wait of 10–20 seconds. | `rate_limit`: retry the same provider within the retry budget, honoring the announced wait; a wait beyond the ceiling sets the account aside for it and fails over. |
| `session usage limit`, `weekly usage limit`, `upgrade for higher limits` | An account usage window is exhausted; the wording names the `session` or `weekly` window, or none. | `insufficient_quota`: no same-provider retry; fail over at once. The account is set aside until the named window's reset in the account usage snapshot (or the later of it and an announced wait); without a known reset it is re-probed hourly. |

## Streaming failures

A request-level retry happens **only before the first streamed byte**. Once
bytes are on the wire the client owns the stream: an upstream failure
terminates it with the surface's error event, and there is no mid-stream
provider swap. The terminal error and the full trace land in the request
log beside the row — where the failure is recorded as a `failed` event with
the class `stream_error` and the position `mid_stream`. The provider's
error message is relayed verbatim; if the proxy ever reformulates it, the
text carries the `capability_rejected:` prefix so no client can mistake a
paraphrase for the provider's words.

The exact header-commit rule: the stream status and headers are written and
flushed immediately before the first encoded wire frame, or on the first
idle keepalive tick when no upstream frame has arrived. On the Ollama NDJSON
surface the keepalive tick encodes to no bytes but still commits and flushes
the headers. A dispatch failure that arrives before that commit still answers
with its HTTP error status, including 429/529 and `Retry-After`. Once the
commit happened, HTTP 200 is already on the wire: a later failure — including
a slow 429/529 that answers after the first keepalive tick — ends the stream
with the surface's terminal error event, and no HTTP error status or
`Retry-After` header can follow.

A stream that delivers nothing at all for five minutes is cut off by the
transport's idle watchdog (`internal/provider/internal/httpx`); the client
sees a stream error, and the log row names the stalled attempt.

## Web-tool errors

Emulated web tools answer *inside* the response as tool results, not as
HTTP errors — the documented error codes of the family
(`too_many_requests`, `max_uses_exceeded`, `url_not_allowed`,
`url_not_in_prior_context`, `url_not_accessible`,
`unsupported_content_type`, `unavailable`). The request itself still
returns 200 with a model answer that read the error result. A web-tool
backend that is not configured at all produces the `unavailable` result,
so the model can tell the client it could not look it up.

## What is logged

Every request — success, rejection or failure — writes one log row: status,
latency, usage, the client key, the provider that served it, and the
`route_trace`. The row's `error_redacted` column carries the same message
the client saw, after redaction.
