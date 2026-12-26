# ADR-008: Non-Claude routing via the Anthropic surface — first-class feature

- **Status**: Accepted
- **Date**: 2026-09-10

## Context

Claude Code speaks the Anthropic Messages protocol. PROxyLLM's purpose is to
route those requests to any supported upstream model, not only Anthropic's.
Anthropic's Claude Code LLM-gateway documentation describes gateways that
serve Claude models; PROxyLLM deliberately translates the Anthropic surface to
every supported provider type instead of restricting the target set.

## Decision

**First-class support**, governed by a per-model compatibility policy
(DB `models.compat` JSON, WebUI-editable):

| Setting | Values | Effect |
|---|---|---|
| `thinking_handling` | `strip` (default for non-Claude) / `map-to-reasoning-effort` / `block` | Strip removes thinking blocks + `thinking` param upstream — never fabricated signatures; map converts budget → `reasoning_effort` where the target supports it; block refuses with a protocol-conform error |
| `server_tool_emulation` | `native` / `emulate-firecrawl` / `off` | Firecrawl and the web-tool accounts substitute missing web tools (recorded in route_trace) |
| `max_tokens_clamp` | int / off | Clamp for lower-output targets (Claude Code assumes 32000 for unknown IDs) |
| `context_window` | int | Capability filtering + count_tokens heuristic |
| `cache_control` | `forward` / `drop` | Forward only on Anthropic→Anthropic; drop logs the degradation |

Global switch `anthropic_surface_non_claude = allow | warn | block`
(default `allow`). Every compat-policy application appears in route_trace —
never silent.

**Thinking governs the response as well as the request.** A target can reason
without the request enabling thinking; the reference returns thinking blocks
only for thinking-enabled requests, and Claude Code reads the first content
block as text, so an unsolicited block would read as an empty answer. The
compat layer records on the request whether the CLIENT enabled thinking
(before the policy rewrites or drops the parameter), and the response path
drops thinking blocks — complete and streamed alike, renumbering streamed
block indexes so no hole reaches the client — when it did not. The drop is a
`compat_policy` `thinking_handling=strip-output` event, never silent. PROxyLLM
forwards no `think`/`reasoning_effort` for a request that did not enable
thinking; a target that reasons anyway still spends the tokens, and suppressing
the output is what the client contract needs.

**Aliases use one explicit language.** An alias key is an exact model name or
a `*` wildcard — the same pattern semantics the routing rules carry (`*`
matches any run of characters; a pattern without `*` is exact-only). An exact
entry wins; among matching patterns the one with the most literal characters
does (ties: lexicographic), so `claude-sonnet-*` beats `claude-*`
deterministically. Every resolution is an `alias` trace event; the log row and
the detail drawer render the hop (requested name → configured target) from
that event.

**A miss answers like the reference.** An unmapped model produces HTTP `404`
with error type `not_found_error` and a message naming the model as
`model: <id>` (credential shapes masked out of the name, which is client input
and rides the log too). Claude Code classifies model-not-found by that shape
and can act on it (`--fallback-model`); the no-route tests on both surfaces
pin the reference shape. The router carries the model on a `*NoRouteError`;
`errors.Is(err, ErrNoRoute)` is unchanged. Never a silent default model — the
rejection still happens, it just says which model.

## Consequences

- PROxyLLM routes non-Claude models through the Anthropic surface, going
  beyond Anthropic's gateway documentation.
- Thinking-signature semantics are the one real gap: signatures cannot be
  fabricated for non-Claude targets, hence the explicit strip/map/block
  policy instead of silent corruption.
- A dedicated "Models & Compatibility" WebUI area holds every model's
  fallback chain, capabilities, and compat rules in one editor.
- The no-route rejection is protocol-conform, so a client-side fallback model
  fires on an unmapped name instead of treating the 404 as opaque.
