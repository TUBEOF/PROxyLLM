# Translation matrix

Canonical field mapping between the protocol shapes PROxyLLM speaks, one table
per operation class. Every protocol contributes a codec pair against a shared
canonical IR, and crossing two protocols means two codecs plus the IR, so each
field is described once, from the IR outward
([ADR-004](../adr/ADR-004-ir-hub-and-spoke.md)).

**How to read a loss.** Nothing degrades silently. Every field marked below as
dropped, clamped or replaced is either recorded as an event in the request's
`route_trace` ([route trace](route-trace.md)) or named here — including the
crossings where a field has no equivalent in the target's shape. The
claims derive from the official documentation of each surface, the same sources
the golden fixtures cite, each carrying its source URL and access date
([golden fixtures](../../testdata/golden/README.md)).

Degradation that is decided per model — how a target that cannot express a field
is adapted — is the compatibility policy, documented once in
[model compatibility](model-compat.md). Endpoint behaviour belongs to the
[client API pages](../api/README.md).

**The rule for a new wire capability.** It lands with all four, in the same
change: a fixture under `testdata/golden/` citing the source and date, a row
in this matrix, a codec test derived from the fixture and the specification,
and — if any crossing is lossy — a named degradation below. A capability that
cannot carry all four is not added.

## Crossing matrix

Status of each operation class on the wires the shipped provider types
speak — every client surface funnels through the IR, so the target wire is
the axis. The shipped upstreams cover four wires: **`custom-openai` and
`ollama-cloud` talk OpenAI Chat Completions**, **`codex-oauth` talks the
Responses wire**, **`anthropic` talks the Messages wire**, and
**`ollama-native` talks `/api/chat`**. Client surfaces are Anthropic
Messages, OpenAI Chat, OpenAI Responses (HTTP and WebSocket) and Ollama
native.

Protocol directions:

| Client \ Provider | Chat | Responses | Anthropic | Ollama native |
|---|---|---|---|---|
| Anthropic Messages | translated | translated | native | translated |
| OpenAI Chat | native | translated | translated | translated |
| OpenAI Responses | translated | native | translated | translated |
| Ollama native | translated | translated | translated | native |

Statuses: **native** (same-protocol, carried as-is), **translated** (codec
pair + IR), **degraded** (translated with a recorded loss), **emulated**
(routing supplies it against a target that lacks it), **not supported**
(refused or absent, documented here).

| Operation | → OpenAI Chat (custom-openai, ollama-cloud) | → Responses (codex) | → Anthropic (`anthropic`) |
|---|---|---|---|
| Text content | translated | translated | translated |
| Client tools: definitions, calls, results | translated | translated | translated |
| Streaming | translated | translated (`stream: true` forced) | translated |
| Extended thinking | translated — no wire field out; `reasoning` / `reasoning_content` decoded in; a mapped effort is fitted inside `max_tokens` (visible reserve 1024) | translated (`reasoning`, `encrypted_content`); the effort is fitted inside `max_output_tokens` | translated (`thinking` blocks with signatures); enabled budgets are clamped to leave the visible reserve and omitted when no legal budget fits |
| Images in user content | translated (`image_url` ↔ `images[]`) | translated (`input_image`) | translated (`image` block) |
| Images in tool results | translated for OpenAI/Anthropic clients; **degraded when the target is the Ollama-native wire** (catalog №1) | translated | translated |
| Images with an Anthropic file source | degraded — the `file_id` decodes away (catalog №2) | degraded (catalog №2) | degraded (catalog №2) |
| Server tools (`web_search` / `web_fetch`) | emulated (web-tool accounts, ADR-015); a replayed history's server-tool blocks reach the model as an assistant function call plus a `role:"tool"` message | emulated | translated (`server_tool_use` blocks) |
| Stop reasons | translated | translated (`incomplete_details.reason` discriminates the pinned 2.3.0 enum: `max_output_tokens` → max-tokens, `content_filter` → content-filter, `steered`/`max_messages` → pause-turn; an absent, unknown or unpinned reason reads as max-tokens) | translated (`content_filter` encodes as the documented `refusal` stop reason; undocumented non-empty values ride verbatim) |
| Usage | translated (per-flavour counters, catalog №11) | translated | translated (cache counters, `server_tool_use` counters) |
| Cache markers | not supported (catalog №9) | not supported | forwarded verbatim |

## Edge-case catalog

Numbered, each with the behaviour a request actually gets. Entries the codecs
already handle cite the handling; gaps carry **known gap** until fixed — the
fix lands with its fixture, matrix row, test and this entry's update.

1. **Images in tool results → Ollama-native target** — supported: the
   `role: "tool"` encode carries text content and base64 image parts
   (`internal/translate/ollama/ollama.go`, the RoleTool branch). Blind chains
   still use the caption substitution before encode (ADR-018).
2. **Anthropic image blocks with `source.type: "file"`** — known gap: the IR
   image part has no file-id role and `wireImageSource` has no `file_id`
   field, so the id decodes away. Cross-protocol the image drops; Anthropic→
   Anthropic re-encodes an invalid source upstream.
3. **`data:` URI images from an OpenAI client** — decoded into a base64 part
   with its media type (`internal/translate/openai/datauri.go`); re-encoding
   rebuilds the URI, so the bytes survive transit.
4. **One-shot tool-call arguments** — a spec-legal single `tool_calls` delta
   carrying the complete `arguments` string (seen from `ollama.com/v1`,
   fixture `chat-stream-tool-oneshot.sse`): queued for the opening block and
   re-emitted in the anchor chunk toward OpenAI clients.
5. **Empty content on a tool-call-only turn** — `content: ""`, never `null`
   (Ollama's compatibility endpoint 400s on null); toward Responses the item is
   omitted, toward Anthropic `content: []`.
6. **`system` role inside `messages`** — carried as its own system-role
   message, never `content: null` (same 400 as №5).
7. **Unrequested thinking in a response** — dropped on every wire, streamed
   blocks renumbered so the client sees no gap; recorded in the trace.
8. **Interleaved thinking/content fragments** — the Ollama-native wire decodes
   them as separate content blocks at each kind change (BlockStop +
   BlockStart), not buffered; strict clients may render alternating
   text/thinking blocks. On the OpenAI-compatible path (`delta.reasoning` /
   `delta.reasoning_content`) a reasoning trace that leads the answer streams
   incrementally as its own thinking block, one `thinking_delta` per upstream
   fragment (fixture `openai/chat-stream-reasoning-incremental.sse`); the
   Anthropic streaming reference defines `thinking_delta` as incremental and
   content blocks as sequential (https://platform.claude.com/docs/en/build-with-claude/streaming,
   accessed 2026-12-27). Fragments arriving while a text or tool block is open
   buffer and flush as a separate thinking block once all open content/tool
   blocks close (fixture `openai/chat-stream-reasoning.sse`), so the text is
   never sliced into fragments; with parallel tool calls the buffered trace
   waits for every open tool block to stop before opening its thinking block.
   This is a deliberate limit: interleaved/post-content reasoning is delivered
   at content-block boundaries, not incrementally, and text blocks are never
   sliced. The interleaved buffer is capped at 8 MiB (a fragment is trimmed to
   the remaining budget). Reasoning arriving after the terminal usage chunk's
   `message_delta` is ignored so no block event follows `message_delta`.
9. **`cache_control`** — survives an Anthropic→Anthropic route only; every
   other crossing drops it by construction and records the loss.
- **Empty text blocks and fragmented thinking (any upstream)** — the
  Anthropic client surface announces a text block only once real
  (non-whitespace) text arrived for it and merges thinking blocks separated
  by nothing but such vanished separators into one block; block indexes
  renumber to stay sequential. A mid-stream failure after the first byte
  is recorded on the request row as class `stream_error` at the
  `mid_stream` position, and the row's `features.blocks` counts what the
  upstream produced (`thinking:N,text:M`).
10. **Guarded image URLs in captioning** — a remote image URL the caption
    path refuses to fetch leaves the image unplumbed: the unavailability
    placeholder stands in and the refusal is traced.
11. **Usage flavours** — `reasoning`-style and cached counters
    (`prompt_eval_cached_count`, Anthropic cache and web-request counters)
    normalize into the canonical usage; a flavour an upstream does not report
    stays absent, never zero-invented. Two surfaces are the documented
    exception — their official schemas (openai-openapi 73e5f9e; the
    anthropic-sdk-go v1.84 Usage required set — matrix fixtures, accessed
    2026-11-03) require the members even when the upstream reported nothing:
    the chat `chat.completion` document and its streaming usage chunk always
    carry the three token totals (explicit zeros), and the Anthropic Message
    carries the `cache_creation` TTL breakdown, `output_tokens_details` and
    `server_tool_use` objects (explicit zeros) plus serving metadata. The
    latter's strings are the reference's neutral values (tier `standard`,
    speed `standard`, region `global`) — never an invented count; the
    Responses usage detail objects (`cached_tokens` / `cache_write_tokens` /
    `reasoning_tokens`) ride explicit zeros the same way. Upstream-reported
    values are mapped through the IR and echoed verbatim.
12. **Text citations** — the Anthropic `citations` key carries two shapes: an
    array on a text block (a client replaying an earlier answer) and the
    config object `{"enabled":true}` on a document or server-tool definition.
    Both decode; the replayed array is accepted and the text forwards without
    it, while the config object still sets `ServerTool.CitationsEnabled`.
    `TextPart.Annotations` is a different thing: it carries only the citations
    the proxy itself resolved while serving the request — every address of a
    web search result or fetched page (the web tools the proxy answered) that
    appears in an answer's text, at its character span (start inclusive, end
    exclusive). The OpenAI Responses wire renders them; the other protocols
    drop the field without touching their wire. Pinning the object shape used
    to fail the whole request with a 500.
13. **Tool calls without an id** — native Ollama's `tool_calls` carry no id.
    The official client-facing objects all require one, so the emission mints
    `call_<n>` (OpenAI chat document, Responses `call_id`) or `toolu_<n>`
    (Anthropic `tool_use`) per response, deterministically; the client replays
    the minted id as `tool_call_id` / `tool_use_id` and the loop stays closed.
    The canonical Anthropic `content_block_start` stream block already carried
    an explicit `"id"` member, so streaming needs no mint.
14. **Message/response ids on a stream with no upstream id** — native
    Ollama's stream carries no message id. Each client-facing writer mints
    one with its own prefix (`chatcmpl-`, `resp_`, `msg_`) from 12 random
    bytes, keeps it on every following event and terminal snapshot, and
    relays a set id (an upstream's, or the executor's emulated-stream id)
    verbatim; the Responses HTTP surface stores the turn under the id it put
    on the wire, so `previous_response_id` resolves. The native Ollama
    response object defines no id member, so nothing is minted there.
15. **Replayed server-tool history → Ollama-native target** — the assistant
    turn's `server_tool_use` block encodes as a `tool_calls` entry (function
    name plus object arguments) and the paired result as a role-`tool`
    message with `tool_name` and the model-facing result payload in `content`
    (`internal/translate/ollama/ollama.go`, `EncodeRequest`; ollama/ollama
    docs/api.md at `b207a5a`, read 2026-12-15). Neither message carries the
    call id: the native wire defines none.
16. **Reasoning budget vs `max_tokens`** — thinking/reasoning tokens count
    toward the output limit on every supported target (Anthropic
    `max_tokens`, OpenAI `max_output_tokens`/`max_completion_tokens`). A
    mapped reasoning effort whose documented budget tier (`minimal` 1024,
    `low` 2048, `medium` 4096, `high` 8192, `xhigh`/`max` 16384) cannot fit
    beside the 1024-token visible-output reserve is lowered to the highest
    tier that fits; when no tier leaves the full reserve but `minimal` still
    leaves a visible token, `minimal` is chosen; only when no positive
    budget leaves visible output (`max_tokens` ≤ 1024) is the effort cleared
    to the target default, which may still reason by default. The change is
    traced as `compat_policy` `reasoning_effort`. An Anthropic enabled
    thinking budget is clamped to `max_tokens - 1024` and omitted when it
    cannot hold Anthropic's 1024-token minimum plus the reserve; on the
    Anthropic wire `minimal` maps to the lowest documented
    `output_config.effort` value `low`, and a fitted same-protocol
    `output_config.effort` is rewritten (or removed when cleared) rather
    than replayed from passthrough. A configured `max_tokens_clamp` on the
    model row applies before the fit. See
    [model compatibility](model-compat.md).

## Request-side mapping

| Concept | OpenAI Chat Completions | OpenAI Responses | Anthropic Messages |
|---|---|---|---|
| System prompt | `system` / `developer` role | `instructions`, or a system-role input item | `system`; block form is preserved verbatim, a string re-encodes as one text block, non-text blocks are dropped |
| Text content | `content` parts (a lone text part re-encodes as a plain string) | `input`, a string or typed items | `content` blocks (a string re-encodes as one block) |
| Image | `image_url` part, URL or `data:` URI | `input_image` item | `image` block, URL or base64 source |

A `file` source on an Anthropic image block (a Files-API `file_id`) rides the
IR as an identity: an Anthropic→Anthropic round trip hands the id back, and a
crossing protocol **drops the image** — the id names a file only the origin
account can fetch, so no other wire can carry it (fixture
`anthropic/message-request-file-image.json`). The caption path refuses such an
image like a guarded URL: no fetchable bytes means no description — the
unavailability placeholder stands in and the refusal is traced, never a
fabricated caption shared by every file id.
| Tool definitions | `tools[].function` | function item, flat — no nested `function` wrapper | `tools[]` |
| Vision substitution (ADR-018) | On a chain whose every entry is known-blind, the executor replaces every image with placeholder TEXT (a `[Bild N (ref …)]` note) in the request and appends an `analyze_image` function definition to `tools`. The codec layers never see the tool: injection and answer interception happen against the canonical IR, so all three target columns behave identically. The final response carries no `analyze_image` block on any surface |  |  |
| Tool call | `tool_calls[]`, deltas assembled by index | function-call item | `tool_use` block |
| Tool call, one-shot arguments | The anchoring `tool_calls` delta may carry the complete `function.arguments` string — a spec-legal single-delta shape, emitted by `ollama.com/v1` (fixture `chat-stream-tool-oneshot.sse`). The decoder queues it for the newly opened block, and an encode toward an OpenAI client re-emits it in the anchor chunk instead of dropping it. | arguments are complete per entry | arguments are complete per entry |
| Tool definition without a schema | `parameters: {}` is always encoded: an absent schema, omitted by `omitempty`, can be rejected by a strict provider | `parameters` omitted | `input_schema` omitted |
| Empty content (tool-call-only assistant turn) | `content: ""`, never `null` — Ollama's OpenAI-compatibility endpoint rejects null content with `400 invalid message content type: <nil>`, and an empty string decodes to zero parts | the message item is omitted | `content: []`, never null |
| `system` message inside `messages` | carried as a system-role message holding its text, never left as `content: null` (the same 400; agents append hook output and injected reminders mid-conversation) | system-role input item | kept verbatim |
| Context-window marker `[1m]` / `[1M]` | stripped at routing, case-insensitively: the marker is never part of the model identity, so the base model routes, dispatches and matches — the strip is recorded as a `context_override` event ([route trace](route-trace.md)) | base model | base model |
| Tool result | role `tool` message | `function_call_output` item | `tool_result` block |
| Extended thinking | `reasoning_effort` is read from the raw body into the request's thinking intent, which the compatibility policy then governs; the codec itself has no wire field for it and never forwards an effort hint | `reasoning` (effort) and `encrypted_content` | `thinking` parameter — enabled with a budget, or adaptive — plus thinking blocks carrying an opaque signature. An enabled budget is clamped to `max_tokens - 1024` and omitted when `max_tokens` cannot hold the 1024-token minimum plus that visible reserve (thinking tokens count toward `max_tokens`: platform.claude.com/docs/en/build-with-claude/extended-thinking, accessed 2026-12-28) |
| Cache markers | — | — | `cache_control`, forwarded verbatim |
| Recorded gateway controls (Claude Code 2.1.337 fixtures) | `output_config.effort` rides the request's effort intent and reaches an OpenAI target as `reasoning_effort` — the gateway's own knob, never swept away by a thinking policy (traced as a `compat_policy` event); `context_management` edits are accepted: the recorded `clear_thinking_20251015` with `keep: all` is the no-op the trace names as such, any other keep traces as not-served and the request runs unchanged; a tool's `defer_loading` flag survives an Anthropic→Anthropic round trip and is dropped (with `UnknownBlockPart`, see below) on a crossing; content blocks the IR does not model (`tool_reference` in a ToolSearch result, recorded verbatim) ride a same-protocol round trip byte-exact and drop with the result's text on a crossing | the same crossing behavior | the same passthrough semantics |
| `thinking.display` | recorded (`omitted` / `summarized`); `omitted` blanks the answer's thinking text to the client — the thinking block stays with empty text and its signature (verified against the shipped CLI: an empty-text thinking block with a signature is accepted, answered, never retried); `summarized` and the default keep the trace text | text as the target produced it | the display-mapped output |
| Server tools | — | web search: the Responses `web_search_call` item (`id`, `status`, `action{type:"search",query}`; stream: item added → `web_search_call.in_progress` → `.searching` → item done → `.completed`; results ride annotations, never the item) | `server_tool_use` blocks, and dated `web_search_*` / `web_fetch_*` definitions whose stable identity is the family name |
| Request retention | — | `store: false` is always encoded: the proxy never asks an upstream to retain a request, and the ChatGPT/Codex backend rejects a body that leaves the field unset (codex-rs `ResponsesApiRequest.store`, fixture `openai-codex/responses-request.json`) | — |
| Request streaming | — | `stream: true` is required by the ChatGPT/Codex backend: a body that omits it is answered `400 {"detail":"Stream must be set to true"}` (observed live 2026-10-17; codex-rs always sets it, fixture `openai-codex/responses-request.json`). The codex provider encodes it unconditionally, and its non-streaming callers — routing's non-stream dispatch, image captioning, the Models-page test — are served by an internally streamed round trip assembled into one response | — |

An Anthropic user message may carry `tool_result` blocks beside text (Claude
Code appends reminder text in the same turn). Every crossing encode splits it:
per result a `function_call_output` item, a role-`tool` message, or a
`tool_result` block (whichever the target wire names for it), then the
remaining user content as its own message or user item. The split is
implemented in all three encoders (OpenAI chat, OpenAI Responses — one
`function_call_output` item per result per the API reference, accessed
2026-12-06 — and native Ollama), so an Anthropic client's tool output reaches
every supported upstream.

## Response-side mapping
| Concept | OpenAI Chat | OpenAI Responses | Anthropic |
|---|---|---|---|
| Text | `choices[0].message.content` | `output_text` parts of a message item; stream: item added → content part added → `output_text.delta`×N → `output_text.done` → `output_text.annotation.added`×N (one per citation the proxy resolved against the web sources it answered for the request; `url_citation` with `start_index`/`end_index` character offsets) → content part done → item done (streaming-events reference and openai-openapi 2.3.0 `ResponseOutputTextAnnotationAddedEvent`/`UrlCitationBody`, accessed 2026-12-15); the completed snapshot and the non-streaming `output_text` part carry the same `annotations` array | `text` block |
| Tool call | `tool_calls[]`, with `finish_reason: tool_calls` | function-call item; stream: item added → `function_call_arguments.delta`×N → `function_call_arguments.done` (the assembled arguments string) → item done (streaming-events reference, accessed 2026-12-15) | `tool_use` block, with `stop_reason: tool_use` |
| Thinking | `reasoning` / `reasoning_content` on the message, decoded into a thinking part; stream: leading `delta.reasoning` / `delta.reasoning_content` chunks map one `Delta(thinking)` each into one thinking block, closed before the text/tool block, while fragments arriving after content opened buffer and flush as their own thinking block once all open content/tool blocks close (interleaved traces are delivered at block boundaries, a documented limit; reasoning after the terminal `message_delta` is ignored) (Anthropic streaming reference: `thinking_delta` is incremental and blocks are sequential, accessed 2026-12-27; compat field per ollama/ollama#17911); the chat encoder has no thinking channel | reasoning item; stream: item added → `reasoning_summary_part.added` → `reasoning_summary_text.delta`×N → `reasoning_summary_text.done` → `reasoning_summary_part.done` → item done (streaming-events reference, accessed 2026-12-15) | thinking block with its opaque signature |
| Stop reason | `finish_reason` | `status` on the terminal snapshot (`response.incomplete` with `incomplete_details.reason`: `max_output_tokens` for the token cut-off, `content_filter` for the safety filter, `steered` for a safe-boundary pause — the pinned 2.3.0 enum also carries `max_messages`, a message-limit cut-off decoded as pause-turn; `max_messages` is not a token limit and never becomes max-tokens. Current docs add `reasoning_deadline_exceeded`, unverified against the pinned schema and read as max-tokens like any unknown reason; streaming reference accessed 2026-12-06, pinned schema 2026-11-03) | `stop_reason`; `content_filter` has no Anthropic value and encodes as `refusal` ("when streaming classifiers intervene to handle potential policy violations", anthropic-sdk-python StopReason, accessed 2026-12-28); documented values and unknown non-empty reasons ride verbatim |
| Usage | `prompt_tokens` / `completion_tokens` / `total_tokens` — always emitted (zeros explicit, like the streaming usage chunk; catalog №11) | usage on the terminal `response.completed` event, detail objects always present (`cached_tokens`+`cache_write_tokens`, `reasoning_tokens`) | `input_tokens` / `output_tokens`, plus the cache counters and the `server_tool_use` web-request counters, the `cache_creation` TTL breakdown, `output_tokens_details` and the serving metadata strings (catalog №11) |

Thinking an upstream volunteers for a request that never enabled it is dropped
from the answer on every wire, streamed blocks included and renumbered so the
client never sees a gap: a client that asked for no thinking reads the first
content block as the answer. The policy behind it is in
[model compatibility](model-compat.md); the drop is recorded in the trace.

**Response envelopes are the official schemas, not a subset.** The three
client-facing chat-family surfaces validate their emitted bytes against the
official wire schemas in the conformance matrix (`internal/e2e/testdata/
schemas/`, provenance in each `.meta.json`, accessed 2026-11-03), so the
emission carries every member those schemas require — including the ones the
IR does not track, rendered with the references' own neutral values:

| Surface (ir.Response → wire) | Always-present members | Neutral value when untracked |
|---|---|---|
| OpenAI Chat `chat.completion` | `created`, per-choice `logprobs`, usage totals | `created` minted at encode; `logprobs: null`; usage zeros |
| OpenAI Responses `response` (document and stream snapshots) | `access_programs`, `created_at`, `error`, `incomplete_details`, `instructions`, `tools`, `parallel_tool_calls`, `metadata`, `tool_choice`, `temperature`, `top_p`; item ids; output_text `annotations` (the proxy-resolved web citations) / `logprobs`; usage detail objects | null / minted at encode / `[]` / `"auto"` / `1.0` / `true` / `{}` / `[]` — exactly the streaming snapshots' values |
| Anthropic Message (document and `message_start`) | `container`, `stop_details`, `diagnostics`, `stop_sequence`, the usage sub-objects and serving strings | explicit nulls; `stop_sequence` rides the IR; serving `standard`/`standard`/`global` (reference defaults) with upstream-reported values echoed through the IR |

## Known degradations

- **Ollama Cloud** rides the OpenAI-compatible `/v1/chat/completions` surface
  (`https://ollama.com/v1`, docs accessed 2026-09-22), not the native
  `/api/chat` wire: the native wire interleaves thinking and content fragments,
  which fragmented the proxy's text output. Reasoning arrives as
  `delta.reasoning` (Ollama) or `delta.reasoning_content` (DeepSeek-style
  providers) on the stream, and as `message.reasoning_content`
  non-streaming — an asymmetry documented upstream. A leading reasoning
  trace streams incrementally, one thinking delta per upstream fragment;
  fragments that arrive while content or tool blocks are open buffer and emit
  one thinking block once all open blocks close (at content-block boundaries,
  not incrementally — a documented limit), so the text never fragments. Model
  IDs come from `GET /v1/models`
  (OpenAI list shape) and may differ from the native `/api/tags` names. Server
  tools cannot ride to this target and fall to web-tool emulation like any other
  OpenAI-compatible target.
- **Ollama native wire** (`/api/chat`) is a shipped upstream (`ollama-native`)
  and a client surface (`POST /api/chat`, `GET /api/tags`). Its limitation
  stands: interleaved thinking and content fragments decode as separate
  content blocks at each kind change.
- **Cache markers** (`cache_control`) survive an Anthropic→Anthropic route only.
  No other wire shape has the field, so the marker is dropped by construction;
  an explicit `drop` policy also removes it and records the loss in the trace.
- **Token counting** is a local heuristic — characters ÷ 4 over the decoded
  text, calibrated against the observed ratio, images taking a flat allowance.
  It is never presented as an exact count: the Anthropic `count_tokens` surface
  answers the same estimate ([anthropic API](../api/anthropic.md#post-v1messagescount_tokens)),
  and the routing context-window gate compares it against a target's declared
  window.
