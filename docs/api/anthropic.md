# Anthropic-compatible API

Auth: `x-api-key: pk_…` and/or `Authorization: Bearer pk_…` (`Bearer` wins
when it carries a well-formed key). Paths: `POST /v1/messages`,
`POST /v1/messages/count_tokens`, `GET /v1/models`.

The Messages shape is what Claude Code speaks, so this surface is the one
that makes a non-Claude model usable from the CLI. The
[Claude Code guide](../cli-claude-code.md) covers the client side of that.

## `POST /v1/messages`

Streaming (SSE) and non-streaming. The event set is the reference's:
`message_start`, `content_block_start`, `content_block_delta`,
`content_block_stop`, `message_delta`, `message_stop`, and `ping`.

Streaming relay rules:

- **Events are relayed as they arrive.** Pings included — the client's
  liveness logic depends on them. Thinking streams incrementally too: each
  upstream reasoning fragment reaches the client as its own `thinking_delta`
  inside the block opened by `content_block_start`, per the reference
  (checked 2026-12-27:
  [streaming](https://platform.claude.com/docs/en/build-with-claude/streaming)).
  Reasoning that arrives while a text or tool block is open buffers and is
  emitted as its own thinking block once all open content/tool blocks close,
  before `message_delta`, because content blocks are sequential on this wire;
  with parallel tool calls it waits for every tool block stop. That
  interleaved trace is delivered at content-block boundaries rather than
  incrementally — a deliberate limit, and a text block is never sliced.
  Reasoning arriving after the terminal usage chunk's `message_delta` is
  ignored, so no block event follows `message_delta`.
- **Silence is covered by keepalives.** Response headers commit immediately
  before the first wire frame or on the first idle keepalive tick, even while
  the upstream withholds its own headers; while no upstream bytes arrive the
  proxy emits an Anthropic `ping` event every 10 seconds
  (`ExecutorConfig.KeepaliveInterval`, see
  [stream liveness](../routing-and-fallbacks.md#stream-liveness-and-early-headers)).
- **Errors keep their boundary.** A failure before that commit keeps its HTTP
  error status (including 429/529 and `Retry-After`); once the stream
  committed, a failure — including a slow 429/529 answering after the first
  keepalive tick — ends it with `event: error` and HTTP 200.
- **An upstream that sends a stream for a non-streaming request is not
  tolerated**: the surface decodes what the request asked for.
- **Unknown event or delta types do not fail the stream.** They are
  re-emitted as an SSE comment line, so a new provider-side event type
  cannot break a conversation.
- **No mid-stream provider swap.** Once bytes are on the wire, the client
  owns the stream; an upstream failure ends it with an error event.
- A stream that delivers nothing at all for five minutes is cut off by the
  transport's idle watchdog.

`?beta=true` is accepted on the path and the query string rides through:
`anthropic-version` and `anthropic-beta` headers are forwarded to the
upstream verbatim, never filtered against an allowlist.

```bash
curl http://localhost:8080/v1/messages \
  -H "x-api-key: $KEY" -H 'content-type: application/json' \
  -d '{"model":"claudecode/sonnet","max_tokens":128,
       "messages":[{"role":"user","content":"hi"}]}'
```

### Per-model behaviour on this surface

The target model's compatibility policy decides how the request is adapted
before dispatch. Every adaptation is recorded in the `route_trace`, never
silent:

- **Thinking** — `thinking_handling` governs the `thinking` parameter and
  thinking blocks in history: strip, map to a reasoning effort the target
  understands, or reject the request outright. A target that did not ask
  for thinking never receives a thinking block; unsolicited reasoning an
  upstream emits is dropped (a client that reads the first content block as
  the answer would otherwise see an empty reply).
- **`cache_control` markers** — forwarded verbatim on an
  Anthropic→Anthropic route; dropped on every other route, with a debug log
  naming the field.
- **`max_tokens`** — clamped to the target's `max_tokens_clamp` when the
  operator configured one, and only then: the proxy never guesses a model's
  output limit. Enabled thinking budgets and mapped reasoning efforts are
  fitted inside `max_tokens` with a visible-output reserve, so a thinking
  budget never leaves the answer one token; a fitted same-protocol
  `output_config.effort` is rewritten to the effective value (or removed
  when cleared), and the IR's `minimal` tier maps to the lowest documented
  Anthropic effort `low` (see
  [model compatibility](../reference/model-compat.md)).
- **Context window** — the model row's window feeds the capability filter
  and the token estimate; requests that would overflow fail over to a
  target that can take them.

The per-model settings themselves are documented once in
[model compatibility](../reference/model-compat.md).

### The `[1m]` context marker

Claude Code appends a marker to a model name to ask for a 1M-token context
(`claude-sonnet-4-6[1m]`). It is a **client-side hint, never part of the
model identity**: routing strips it (`[1m]` / `[1M]`, case-insensitive) and
dispatches the base model, recording a `context_override` event in the
trace. Write routing rules and aliases against the **base** name — a
pattern that includes the marker never matches.

## `POST /v1/messages/count_tokens`

Answers an Anthropic token-count response:

```json
{"input_tokens": 1234, "estimation": "heuristic"}
```

The count is a **local estimate** (characters ÷ 4 over the decoded text),
marked `estimation: "heuristic"` — it never claims to be an exact
tokenizer count, because the proxy does not run one. The request performs
no upstream dispatch, but it is still logged.

This endpoint is deliberately **not** governed by the
`anthropic_surface_non_claude` switch: it neither routes nor reaches a
model, and a tool that only measures a payload should not be blocked by a
surface policy.

## `GET /v1/models`

With an `anthropic-version` header (or a Claude Code view `User-Agent`, which
also selects the Anthropic shape) this path answers the Anthropic discovery
shape:

```json
{"data":[{"id":"claudecode/sonnet","type":"model","display_name":"sonnet",
          "description":"Model claudecode/sonnet on provider ollama-cloud"}],
 "first_id":"claudecode/sonnet","last_id":"claudecode/sonnet","has_more":false}
```

`display_name` is the model row's name (the id when empty) and
`description` names the serving provider; both are additive fields of the
Claude Code gateway discovery shape (ADR-023). Entries are ordered by model
ID ascending, which is what fixes `first_id` / `last_id`. Without the header
and outside the Claude Code view, the same path answers the
[OpenAI list shape](openai.md#get-v1models).

For the **Claude Code view** — a request whose `User-Agent` starts with
`claude-code/` (the captured discovery signal from Claude Code 2.1.358) — the
list also answers:

- the operator's configured exact aliases whose key contains `claude` or
  `anthropic` and whose target row is routable;
- a generated Claude alias for every routable model row without a
  Claude-compatible exact alias: `claude-<model-id slug>` (lowercase,
  non-alphanumeric runs collapsed to one hyphen), with a deterministic short
  SHA-256 suffix only on collision (exact rule in
  [ADR-023](../adr/ADR-023-dynamic-model-discovery.md)). Each alias entry's
  `display_name` is the target row's name with the alias in parentheses and
  its `description` names the target model, provider and alias.

Other clients, including Anthropic clients that send `anthropic-version`
without the `claude-code/` `User-Agent`, keep the native catalog unchanged.
Setting
`claude_aliases_all_clients=1` ([configuration](../configuration.md#database-overrides-layer-4))
adds those alias entries to every client's `/v1/models` and to
[Codex `GET /v1/model_catalog`](openai.md#get-v1model_catalog), alongside
the native names; it is off by default. The handler answers from stored rows
and in-memory alias maps and never calls an upstream, well inside Claude
Code's three-second discovery timeout.

## Claude Code configuration

```bash
export ANTHROPIC_BASE_URL="http://localhost:8080"
export ANTHROPIC_AUTH_TOKEN="pk_…"      # the client key
export ANTHROPIC_MODEL="claudecode/sonnet"   # any model row or alias
```

Claude Code's auxiliary requests (the WebFetch summarizer, the auto-mode
classifier) use pinned model IDs that change with every Claude Code
release, which is why the alias map supports wildcards — see
[Claude Code with non-Claude models](../cli-claude-code.md). They are
ordinary model requests: the proxy applies the same policy and relays
`stop_reason` unchanged, including `max_tokens` when an upstream genuinely
hits the output limit.
