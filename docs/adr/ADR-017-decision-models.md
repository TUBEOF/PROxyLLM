# ADR-017: Chat is the only IR operation class

- **Status**: Accepted
- **Date**: 2026-10-16

## Context

Some upstreams expose a non-chat inference API: a state plus typed questions
(`choice`/`score`/`predicate`), answered in one forward pass, non-streaming,
with no tools or messages. PROxyLLM's clients — Claude Code, Codex, OpenCode
and any OpenAI-compatible client — speak chat-shaped protocols, and the
canonical IR hub (ADR-004) carries chat requests, responses and stream events.

## Criteria

1. One canonical hub (ADR-004): N client surfaces × M upstream dialects
   must stay N + M codec pairs, never N × M converters.
2. Routing integration for free: chains, strategies, health, capability
   gating, wire-name resolution, the request log — reuse, not a parallel
   stack.
3. Honest translation: a shape a target cannot represent fails loudly or
   omits, never fabricates.
4. Minimal blast radius on the chat path.

## Options considered

| Option | Strengths | Weaknesses |
|---|---|---|
| Squeeze decision APIs into the chat IR | One operation class | Typed answers have no chat representation; the proxy would parse generated prose back into types, an invention |
| A second IR operation pair for decisions | Clean type model | A parallel codec, routing, executor and log path for an operation no supported client sends |
| Per-surface pass-through without translation | No IR work | Two surfaces × two upstreams collapses into four converters, the exact N × M shape ADR-004 prevents |
| Chat-only IR (this ADR) | One hub, one routing path, no invented shapes | Decision APIs are reached only through an OpenAI-compatible chat endpoint when they offer one |

## Decision

**The IR carries one operation class: chat.** `translate/ir` defines
`Request`/`Response`/`StreamEvent`; there is no decision request type, no
decision codec, no `/v1/systemone` or `/v1/decisions` surface, and no
decision provider type. Routing, the executor, the log row and the console
handle chat only. A future non-chat operation would be a new IR operation
pair plus codec pairs against the hub — never a pairwise converter.

## Consequences

- The translation matrix, golden fixtures and conformance cells cover chat
  only; no decision shape has to be kept honest on a release.
- Routing keeps one failure/fallback path and one streaming rule set.
- An upstream decision API is out of scope; a chat-shaped endpoint that
  exposes the same capability is reachable through `custom-openai` like any
  other OpenAI-compatible endpoint.
