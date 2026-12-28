# Model compatibility

A model row carries more than an identity: it carries the policy that
decides how a request for it is adapted before dispatch. This page is the
single home for those settings; other pages link here instead of restating
them.

Everything on this page is edited in the console's **Models** page and
applied per request. Every application is recorded in the request's
`route_trace` — an adaptation is never silent.

Under [ADR-018](../adr/ADR-018-vision-passthrough-and-analyze-image.md) a
learned or pinned `vision: false` does more than reorder candidates: on a
chain whose entries are all known blind, images are substituted pre-dispatch
and the `analyze_image` tool is injected, so the model can interrogate the
image with its own prompts.

## Capabilities and pins

A row carries a capability blob with seven flags: `streaming`, `tools`,
`vision`, `thinking`, `web_search`, `web_fetch`, `code_execution`.

- **Detected.** For a synced row the model sync fills the blob from the
  upstream's own metadata (see [routing and
  fallbacks](../routing-and-fallbacks.md#model-sync)). A later sync repairs an
  existing `false` in a sync-authored row to a newly detected `true`; it never
  invents a missing flag and never touches a pin.
- **Pinned.** Saving a row in the console writes every flag *and* a
  `pinned` map naming the flags the operator set. A pin stops the automatic
  learning for exactly that flag; unpinning it lets learning resume.
- **Learned.** When an upstream rejects a request because it cannot take an
  input modality, the proxy records that as a capability fact on the row —
  a `vision: false` learned from a real rejection is what keeps the next
  turn from re-sending the image. Learning never touches a pinned flag and
  never flips a row's origin.

The distinction between *unknown* and *false* matters: a row that says
nothing about `vision` is treated as unclassified (and is permitted), while
an explicit `false` is a statement that the model cannot see images.

## The settings

| Setting | Values | Effect |
|---|---|---|
| `thinking_handling` | `strip` (default off-Anthropic), `map-to-reasoning-effort`, `block` | How the `thinking` parameter and thinking blocks in history are handled, and (see below) what happens to thinking an upstream volunteers |
| `server_tool_emulation` | `emulate-firecrawl` for every target | Whether the request's web tools — dated server-tool definitions (`web_search_*`, `web_fetch_*`) and the client's own tools the `client_web_tools` mapping claims (Claude Code's `WebFetch`/`WebSearch`) — are converted into emulated tools served by a web-tool account or ride to the upstream. Every request derives emulation in this proxy: no provider type speaks the dated server-tool wire, so nothing rides native or is removed by a stored pin |
| `context_window` | integer tokens, `0` = unknown | Feeds the capability filter and the token estimate. Detected from upstream metadata, overridable by the operator |
| `max_tokens_clamp` | integer tokens, `0` = off | Caps a request's `max_tokens` to the target's output limit before dispatch, recorded as a `max_tokens_clamp` trace event. Operator-supplied — the proxy never guesses a target's limit |

Two of these have a second, subtler half:

**Thinking is governed in both directions.** Whether the client asked for
thinking is captured *before* any rewrite, so a stripped parameter does not
erase the intent. If the client did not enable thinking, thinking blocks
from the response are dropped — complete and streamed alike, with streamed
block indexes renumbered so the client never sees a gap. The reason is
concrete: a client that reads the first content block as the answer would
otherwise see an empty reply. The trace records this as a `compat_policy`
event with `thinking_handling=strip-output`.

**Emulation is about the target, not the request.** A dated server tool
cannot ride to a provider that has never heard of it, so the definition is
converted into a client-shaped tool with the family's own input schema
(`query` for search, `url` for fetch), the model's call is intercepted by the
executor, answered through the configured web-tool accounts, and the result is
synthesized back into the client's protocol. The model rows themselves always
record `web_search`/`web_fetch`/`code_execution` as `false`: those families are
served by accounts and fallback lists, not by individual models.

The plain-CLI case is covered without a setting: codex started without
`--search` declares nothing, asks a weather question, and would otherwise get
"I cannot fetch forecasts". The proxy adds a missing family when the model's
`server_tool_emulation` is `emulate-firecrawl`, an enabled web-tool account
serves that family, and the request does not already declare it — neither as
a server tool, nor as a claimed client tool, nor as a client tool named
`websearch`/`web_search`/`WebSearch` or `webfetch`/`web_fetch`/`WebFetch`
(case-insensitive). The request gains the emulated definitions pre-dispatch,
exactly as if the client had declared them, and the emulation half (budgets,
the documented `unavailable` error result with no web-tool account
configured) applies unchanged.

A client's own web tool is claimed the same way when the mapping names it
(`client_web_tools`, any surface): Claude Code sends `WebFetch`/`WebSearch` as
plain client tools and would otherwise fetch in the CLI itself, so the proxy
would see no web-tool request at all. On the Anthropic surface the client
receives the family's result blocks; on a chat/Responses surface the loop
consumes the call and the client only sees the final answer. Claiming one rewrites the definition into
the family def; the client stops doing the work, the proxy serves it, and the
call appears in the log like any other emulated call. A forced `tool_choice`
follows the rename (and degrades to `auto` when `off` removes the definition),
so the upstream never receives a dangling name. A turn that mixes an emulated
call with the client's own calls is still answered by the proxy, and the round
cap/budget synthesize an `unavailable` result: an emulated family name is never
returned as a client `tool_use`.

**Reasoning budgets leave visible output.** Thinking and reasoning tokens
count toward the request's output limit on every supported target
(Anthropic `max_tokens` includes thinking; OpenAI `max_output_tokens` and
`max_completion_tokens` include reasoning tokens). When a request carries a
`max_tokens` limit and a reasoning effort whose documented budget tier
(`minimal` 1024, `low` 2048, `medium` 4096, `high` 8192, `xhigh`/`max`
16384) would leave less than the 1024-token visible-output reserve, the
policy lowers the effort to the highest tier that fits; when no tier leaves
the full reserve but `minimal` still leaves at least one visible token,
`minimal` is chosen. Only when no positive budget leaves any visible token
(`max_tokens` ≤ 1024) is the effort cleared to the target default, and the
adjustment is recorded as `reasoning_effort` in the trace. Clearing leaves
the target's own default reasoning in effect — a reasoning model may still
reason by default, because the effort vocabulary has no portable disabled
value and the proxy does not send an unverified `none` to arbitrary
endpoints. The Anthropic encoder applies the same rule to an enabled
thinking budget — clamped to `max_tokens - 1024` and omitted when it cannot
hold Anthropic's 1024-token minimum plus the reserve — so the proxy never
leaves the answer one token or sends a sub-1024 thinking budget. On the
Anthropic wire the `minimal` tier has no `output_config.effort` value and maps
to `low`, the lowest documented level; a fitted same-protocol
`output_config.effort` is rewritten (or removed when cleared) instead of
riding the raw passthrough. `max_tokens: 0` (provider default) leaves the
effort untouched. The `max_tokens_clamp` fact, when set, applies first and
the effort fits into the clamped limit.

Emulation is therefore the default for **every** target, not a property a
web-tool account has to be present for. Two things go wrong when a definition
rides native instead: the router's capability filter skips every account that
does not declare native support (no chat account type does), which turns the
request into a no-route 404 before any fallback can run; and a model that calls
the definition produces a tool call the client cannot answer. What varies with
the account set is only the ANSWER: with web-tool accounts configured the walk
serves real results (search then fetch over the ordered fallback list), and with
none configured every call gets the documented `unavailable` error result, so
the request still routes and the model can tell the client it could not look the
request up.

## Defaults per origin

| Row origin | Capabilities | Compat |
|---|---|---|
| `synced` | Detected facts from the upstream, plus explicit `false` for what it did not report | Detected context window; everything else derived |
| `manual` | Whatever the operator saved | Whatever the operator saved |

A request whose model has no row of its own — every alias target the alias map
names, and any hand-typed name the sync has not imported — takes the derived
defaults above. The operator's policy belongs on the row the request lands on,
which is why the lookup follows the alias hop (next section) before it reads.

A save in the console turns a synced row into a `manual` one. That keeps
the sync's hands off it only while its ID is not one the upstream reports:
a manual row whose ID *is* an upstream model ID is re-adopted as `synced`
on the next run (operator edits survive; the row becomes tracked again).
An ID the upstream never offers — a hand-written alias-style ID — stays
manual permanently.

## Compat blobs

A row can carry a stored compat blob, holding facts about the row:

- `context_window` — the window the model sync detected, picked up by the
  capability filter and the token estimate.
- `max_tokens_clamp` — a non-negative integer output limit an operator
  supplies through the admin API (`PUT /api/admin/models/{id}` with a
  `compat` object); `0` or absent is off. It caps `max_tokens` before
  dispatch and is traced.

A save in the console writes no compat blob (an absent field preserves the
stored blob, so an operator save cannot wipe these facts), and the write
boundary refuses a blob that tries to pin a policy knob (`thinking_handling`,
`server_tool_emulation`, `cache_control`): the policy derives from the row's
capabilities, not from a stored override with no writer. A malformed
`max_tokens_clamp` (negative, non-integer or `null`) is refused at the same
boundary.

## Where the policy is applied

- **Request path**: the surface handler resolves the policy of the model the
  request will actually route as (`compatFor`): the Claude Code context marker is
  stripped and the alias map is followed one hop first, so a client-typed ID such
  as `claude-haiku-5-5` picks up its alias target's row instead of silently
  dropping to the defaults. That resolution is the same one the router performs,
  shared through `Router.AliasTarget` — the policy and the routed model can never
  name different models.
- **Routing**: `context_window` participates in the capability filter; the
  output clamp and the reasoning-budget fit (`ApplyCompat`:
  `max_tokens_clamp`, then the effort fitting into the clamped limit).
- **Request path**: the emulation loop over the web-tool families (the
  derived `emulate-firecrawl` policy).
- **Response path**: the unsolicited-thinking filter and the streamed
  variant of it.

The field-level effects on each protocol are in the
[translation matrix](translation-matrix.md).
