# ADR-013: Context-window overflow as its own failure class

- **Status**: Accepted
- **Date**: 2026-10-09

## Context

A 400 saying the input exceeds a model's context window is a valid request
against too small a model, not a client error. Without its own class, the
generic 400 path (`client_error` → `ActionTerminal`) would terminate the
request and stop the fallback walk on the first too-small entry even when a
larger model is configured further down the chain.

Two constraints shape the answer:

- The proxy must not truncate, summarise, or rewrite the conversation on its
  own to make a model fit.
- The primary rule chain cannot gate on the declared window: the router's
  `provider.Capabilities` carries no per-model window. Image rescues do not
  resend the conversation (ADR-014, ADR-018), so a fallback model's window is
  not a precondition there.

## Criteria

- **P0 — never silently degrade**: every skip, gate, and classification is
  recorded in `route_trace`.
- **P0 — no data loss**: the proxy must not truncate, summarise, or rewrite
  the conversation.
- **P1 — fail honestly**: when no configured model can serve the request, the
  client sees the reason, not a side effect.
- **P2 — reuse what exists**: the token estimator already exists for
  `count_tokens`.

## Options considered

| Option | Strengths | Weaknesses |
|---|---|---|
| Status-keyed fallback only | No code change | A context-window 400 passes straight through or terminates the walk |
| Trim the conversation for the fallback | Makes any fallback model usable | Lossy and silent by nature — violates P0/P1 |
| Pre-dispatch filter of the primary chain by declared window | Prevents the failed attempt | Needs per-model windows plumbed into the router; providers that report none stay ungated |
| Classify context overflow as its own class (chosen) | Uses the error the upstream already sends; no data loss; every decision traced; the walk reaches a model that can serve it | Only as good as the upstream's error shape |

## Decision

**Context-window overflow is its own error class that fails over.**

1. **`ClassContextWindow` (`"context_window_exceeded"`)**: a 400 whose body
   code (`context_length_exceeded`, `context_window_exceeded`) or message
   names an input longer than the model's window → `ActionFailOver`.
   Consulted *after* the modality tier, so a rejection naming both stays a
   `capability_gap` — the modality is what the operator configured a fallback
   for. Mid-stream stays terminal: once bytes are relayed, the request is not
   retried.
2. **No window gate on capability fallbacks.** A fallback entry's declared
   window is not a reason to skip it; zero/undeclared is never a reason
   either. A discarded working fallback is worse than one wasted attempt the
   class fails over.
3. **No trimming.** The conversation is never rewritten for a fallback.

The estimator (`ir.Request.EstimateTokens`) lives in the IR package so the
`count_tokens` surface and any token accounting cannot drift apart.

## Consequences

- An over-long attempt against a small primary fails over instead of
  terminating; a later chain entry with a larger window serves the request.
- Providers that report no window (`custom-openai` endpoints) stay ungated;
  they rely on the class and pay one upstream round trip per failed attempt.
- The capability fallbacks keep working at any conversation size because they
  describe images rather than re-sending the history (ADR-014, ADR-018).
- The model row's `compat.context_window` remains a detected fact (model
  sync); it does not decide routing or rescues.
