# OpenAI-compatible API

Auth: `Authorization: Bearer pk_…`. Paths: `POST /v1/chat/completions`,
`POST /v1/responses`, `GET /v1/models`.

## `POST /v1/chat/completions`

The OpenAI Chat Completions shape, streaming (`"stream": true`, SSE with
`data:` chunks terminated by `data: [DONE]`) and non-streaming. While the
upstream is silent (including before its response headers arrive), the proxy
holds the stream open with an SSE comment line (`:`) every 10 seconds
(`ExecutorConfig.KeepaliveInterval`) rather than a fabricated event type;
the same liveness rule and lazy header commit apply to `/v1/responses` (see
[stream liveness](../routing-and-fallbacks.md#stream-liveness-and-early-headers)).

Accepted on the request: `model`, `messages`, `tools` / `tool_choice`,
`max_tokens` / `max_completion_tokens`, `temperature`, `top_p`, `stop`,
`stream`, and image parts (`image_url`, including `data:` URIs). Unknown
fields pass through to the upstream untouched.

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer $KEY" -H 'content-type: application/json' \
  -d '{"model":"ollamacloud/glm-5.3","messages":[{"role":"user","content":"hi"}]}'
```

Three wire details that matter when the client is an agent loop:

- **An assistant turn with only tool calls is encoded with `"content": ""`,
  never `null`.** Ollama's compatibility endpoint rejects null content with
  `400 invalid message content type: <nil>`; genuine OpenAI accepts both and
  both decode to the same empty content on the way back.
- **A system message inside `messages` is carried as a system message** —
  not dropped. Agents append instructions mid-conversation (hook output,
  injected reminders) and the upstream must see them.
- **Tool-call arguments that arrive as one complete delta are queued onto
  the block they belong to**, not dropped. Some upstreams emit
  `function.arguments` as a single finished string in the same delta that
  opens the call; the accumulated result is identical either way.

Reasoning is not a Chat Completions field, and upstreams disagree on how to
send it: `delta.reasoning` (Ollama), `delta.reasoning_content` (DeepSeek-style
on the stream), `message.reasoning_content` (the same providers,
non-streaming). The decoder accepts all three. A reasoning trace that leads
the answer streams incrementally: each fragment becomes its own thinking
delta inside one thinking block opened on the first reasoning chunk and closed
before the text/tool block (the Anthropic streaming reference defines
`thinking_delta` as incremental and blocks as sequential — checked
2026-12-27: https://platform.claude.com/docs/en/build-with-claude/streaming).
Fragments that arrive while a text or tool block is open cannot open a second
block without slicing that block on the sequential wire, so they buffer and
flush as their own thinking block once all open content/tool blocks close —
the text stays one coherent block, never sliced by stray reasoning bytes.
With parallel tool calls the buffered trace waits for every open tool block
to stop (at `finish_reason`) before opening its thinking block, so no block
starts ahead of an open block's stop. Reasoning after `finish_reason` opens a
fresh thinking block closed before `message_delta`, and reasoning arriving
after the terminal usage chunk's `message_delta` is ignored so no block event
follows it. The interleaved buffer is capped at 8 MiB; a fragment is trimmed
to the remaining budget, never oversized. These are deliberate limits:
reasoning that follows or interleaves with content is delivered at
content-block boundaries, not incrementally, and text blocks are never
sliced. The non-streaming `message.reasoning` /
`message.reasoning_content` decode is unchanged (one thinking part before the
answer).

## `POST /v1/responses`

The OpenAI Responses shape, with the semantic event stream:
`response.created` / `response.in_progress`, `response.output_item.*`,
`response.content_part.*`, `response.output_text.delta` / `.done`,
`response.reasoning_summary_part.*`, `response.reasoning_summary_text.*`,
`response.web_search_call.*`, and `response.completed` (usage on the
terminal event). A turn that fails
after it started ends the SSE stream with the flat `error` event; over the
WebSocket transport it ends with `response.failed`, which closes the turn —
the socket stays open for the next `response.create`, so an error frame alone
is not a turn end. Field-level translation between this shape and Chat
Completions — including what cannot be
represented — is in the
[translation matrix](../reference/translation-matrix.md).

```bash
curl http://localhost:8080/v1/responses \
  -H "Authorization: Bearer $KEY" -H 'content-type: application/json' \
  -d '{"model":"ollamacloud/glm-5.3","input":"hi","stream":true}'
```

## `GET /v1/models`

The OpenAI list shape — `{"object":"list","data":[{"id","object","owned_by"}]}`
— with one entry per model row, `owned_by` naming the provider. The list is
never `null`; an empty store answers an empty array.

```json
{"object":"list","data":[{"id":"ollamacloud/glm-5.3","object":"model","owned_by":"acc-ollama"}]}
```

**One path, two shapes:** when the request carries an `anthropic-version`
header or the Claude Code view `User-Agent` (`claude-code/<version>`), this
same path answers the Anthropic discovery shape instead — see
[the Anthropic page](anthropic.md#get-v1models). A client that sets that
header by habit (some SDK configurations do) gets the other shape but, without
the Claude Code `User-Agent`, still receives the native entries.

A model that is not in this list can still route: a model row is what makes
a name known, and rows are created by the model sync or by hand in the
console.

By default this list stays native: the Claude Code view (its
`claude-code/<version>` `User-Agent`) and the configured/generated
Claude-compatible aliases are only added to `/v1/models` for Claude Code.
With `claude_aliases_all_clients=1`
([configuration](../configuration.md#database-overrides-layer-4)) every
client receives those alias entries as additional `data[]` entries alongside
the native names, and `/v1/model_catalog` gains them too; off is the default.

## `GET /v1/model_catalog`

The **Codex-native catalog** (ADR-023), not the OpenAI list shape: a
top-level `models` array, each entry carrying `slug`, `display_name`,
`description`, `supported_in_api`, `visibility`, `priority`,
`context_window` / `max_context_window` (when the row declares one),
`shell_type`, `support_verbosity`, `truncation_policy`,
`experimental_supported_tools`, `model_messages`, `supported_reasoning_levels`
(always an array — Codex 0.153 rejects a document whose entries omit it),
`input_modalities` and `use_responses_lite`.

Codex's catalog decoder applies no default to `shell_type`,
`support_verbosity`, `truncation_policy` or `experimental_supported_tools`,
so an entry that omits one is rejected. The proxy states them on every
entry: `shell_type` is `unified_exec`, `support_verbosity` is `false`,
`truncation_policy` is `{"mode":"tokens","limit":10000}`, and
`experimental_supported_tools` is empty.

An entry must also carry `model_messages.instructions_template` (or the
deprecated top-level `base_instructions`); the catalog decoder rejects the
whole document when an entry has neither. The proxy has no model
instructions to state, so the template is empty and the upstream's own
defaults apply.

```json
{"models":[{"slug":"ollamacloud/glm-5.3","display_name":"glm-5.3",
            "supported_in_api":true,"visibility":"list","priority":0,
            "shell_type":"unified_exec","support_verbosity":false,
            "truncation_policy":{"mode":"tokens","limit":10000},
            "experimental_supported_tools":[],
            "model_messages":{"instructions_template":""},
            "supported_reasoning_levels":[],"input_modalities":["text"]}]}
```

Point Codex at it with `model_catalog_url` in the provider block **and**
`[features] api_key_model_discovery = true`; Codex appends its
`client_version` query parameter. The installer writes both. The field set is
recorded with its codex-rs source in
[the research note](../research/codex-model-catalog.md).

The catalog lists the native model rows by default. With
`claude_aliases_all_clients=1` it also carries the configured
Claude-compatible aliases and generated Claude aliases as additional entries
(duplicates of their target row's fields, with `slug` set to the alias and
`display_name`/`description` naming the alias), ordered by slug ascending.
