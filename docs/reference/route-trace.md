# Route trace

Every request writes one log row carrying a `route_trace`: the ordered
record of every routing transition that request made. It is the answer to
"why did this request land there, and what did the proxy do to it?" — and
it is a versioned, public schema, because the console renders it and
operators build tooling on it.

## Shape

```json
{
  "version": 12,
  "events": [
    {"type":"alias","from":"sonnet","to":"claudecode/sonnet"},
    {"type":"implicit_route","model":"claudecode/sonnet","provider_id":"acc-ollama"},
    {"type":"model_resolved","from":"claudecode/sonnet","to":"glm-5.3"},
    {"type":"compat_policy","reason":"thinking_handling=strip-output"},
    {"type":"attempt","provider_id":"acc-ollama"},
    {"type":"emulated_tool_attempt","provider_id":"acc-web","to":"web_fetch","reason":"answered"},
    {"type":"emulated_tool","provider_id":"acc-web","reason":"fetched https://example.com via acc-web"}
  ]
}
```

`version` is additive: a newer runtime may write events an older consumer
does not know, and an older row keeps rendering unchanged — including rows
from before the field existed, which are read as version 1.

## Events

| Type | Meaning | Notable fields |
|---|---|---|
| `alias` | A client-facing alias resolved to its target. At most one per request (a target is never re-resolved) | `from`, `to` |
| `tag_alias` | A model ID's prefix was one of a provider's additional names and resolved to the provider's main prefix; the request routes like the main prefix and the response keeps the typed name. One hop only | `from`, `to` |
| `implicit_route` | No rule matched; the model row's provider was used | `model`, `provider_id` |
| `model_resolved` | The routing identity resolved to the upstream wire name | `from`, `to` |
| `context_override` | A Claude Code `[1m]` marker was stripped | `from`, `to` |
| `expand` | A chain entry naming a provider *type* expanded to its accounts | `provider_id`, `reason` |
| `rotation` | A round-robin strategy rotated the candidate list | `reason` |
| `compat_policy` | A compatibility policy was applied (thinking handling, emulation, cache markers, a clamp) | `reason` |
| `skipped` | A candidate was not attempted, with the reason (health cooldown, missing capability, missing credential) | `provider_id`, `reason` |
| `attempt` | One dispatch to one provider started | `provider_id` |
| `retry` | A wait before the next dispatch after a rate limit: a same-provider retry, or the announced wait honoured once after the chain exhausted | `provider_id`, `reason` |
| `failed` | One attempt failed, classified | `provider_id`, `class`, `error_code`, `http_status`, `failure_position`, `latency_ms` |
| `failover` | The walk moved to the next chain entry | `from`, `to`, `reason` |
| `model_fallback` | The chain was exhausted and the request moved to one of the source model's linked fallback models | `from` (the routed source model ID), `to` (target model ID) |
| `capability_fallback` | The capability fallback was consulted (an image described, or a fallback rejected) | `capability`, `provider_id`, `reason` |
| `image_caption` | An image was replaced by a description | `provider_id`, `latency_ms`, `usage`, `cache_hit` |
| `emulated_tool` | A server-tool call was answered by a web-tool account (`to` names the tool), or a status notice about the emulation loop itself (`to` is `emulation_loop`: a mixed response, the round cap, or the loop's time budget — rendered as "Emulation", not a web-tool call). The `provider_id` names the answering account; the legacy ENV-configured emulator has no account row and is named by its fixed identity `env-firecrawl`. A failed call names the accounts the walk reached in its `reason` ("(tried accounts: …)") | `provider_id`, `to`, `reason` |
| `emulated_tool_attempt` | One account's outcome inside an emulated call (v7) | `provider_id`, `to`, `reason` |
| `analyze_image` | The vision `analyze_image` tool answered (ADR-018): the image + the model's own prompt went to a vision model. A refused call (mixed with client tool calls) carries the refusal in `reason` instead of a model | `provider_id`, `model`, `latency_ms`, `usage`, `reason` |
| `rejected` | The request ended without an answer, with the reason | `reason` |

`failure_position` distinguishes a failure **before** the first streamed
byte (`pre_stream`, retryable) from one **after** it (`mid_stream`,
terminal). `class` is the failure classification — `rate_limit`,
`server_error`, `capability_gap`, `context_window_exceeded`, `transport`,
`content_filter`, `insufficient_quota`, `client_error`, `stream_error` —
documented in the
[error model](../api/errors.md#failure-classification). `stream_error` is
recorded by the serving layer: the dispatch itself succeeded and the
failure happened after the stream had delivered content, so the executor's
own attempt never saw it.

## Version history

| Version | Added |
|---|---|
| 1 | The original `{"events":[...]}` shape, retroactively numbered |
| 2 | `expand` and `rotation` (accounts per provider type, strategies) |
| 3 | `capability_fallback` (the capability fallback walk) |
| 4 | `model_resolved` (routing identity → wire name) |
| 5 | `implicit_route` (a row routing its own provider) |
| 6 | `context_override` (the `[1m]` marker strip) |
| 7 | `emulated_tool_attempt` (per-account outcomes in a web-tool walk) |
| 8 | Per-operation facts on the events that describe an operation: token usage, latency, the emulating account, and the caption cache-hit marker |
| 9 | `analyze_image` (the vision tool's calls, spend and answering model — ADR-018) |
| 10 | `at_ms` on every event: the offset in milliseconds from the trace's start — what a sub-operation row derives its own timestamp from |
| 11 | `tag_alias` (a model ID's prefix resolved from a provider's additional name to its main tag) |
| 12 | `model_fallback` (the chain was exhausted and a linked fallback model was tried) |

## Sub-operations come from the trace

Some steps a request takes are worth their own log row: a failover, a
capability fallback walk, an emulated web-tool call, and a status notice
about the emulation loop (kind `emulation_status`). Every `emulated_tool`
row names an account as its provider, or — on a failed call — carries a
detail that begins with `error`; an all-empty walk names the last account
it reached. They are **derived
from the trace by one mapping** (the same mapping the console uses), so the
log page and the trace cannot disagree. A derived row inherits the
request's own facts — its protocol and client key — and carries what the
step itself spent.

Two deliberate non-rows: a **same-provider retry** stays a timeline event
(it re-attempts the same operation rather than naming a separable one, and
a retry storm would flood the log), and a caption served from the cache is a
substitution without an upstream call, so it is traced but not logged.

## What a trace never contains

Request or response bodies, headers, credentials or prompts. It records
transitions, classifications and identifiers. Payload capture is a separate
feature, on by default and switchable off with `request_logging_enabled`,
with its own redaction ([admin API](../api/admin.md#logs)).

## Rendering

The console shows a trace as a chain summary plus a routing timeline, with
the raw JSON behind a disclosure — which is what keeps an unrecognized or
older shape readable instead of invisible.
