# ADR-005: Routing — deterministic rule model

- **Status**: Accepted
- **Date**: 2026-09-10

## Context

Routing decides, per request, which provider/model chain serves it:
capability-based fallback, health-aware failover, Claude Code alias
resolution, per-model compatibility policies.

## Decision

**Deterministic, ordered rule model** (state in DB, WebUI-editable):

1. **Key scope** — client key's allowed model patterns.
2. **Model match** — exact, wildcard, alias map (Claude Code aliases →
   configured primary models).
3. **Capability filter** — from request content: web_search, web_fetch,
   code_execution, streaming, thinking. Vision is deliberately NOT gated
   here: a vision request goes out, and a real upstream
   rejection fails over. The context window is likewise not gated on the
   rule chain — an over-long input is its own failure class that fails over
   (ADR-013).
4. **Chain resolution** — ordered provider/model fallback chain; providers
   failing the capability filter are skipped with a logged reason.
5. **Health gate** — circuit breaker (consecutive failures), exponential
   backoff, probe recovery; cooled-down providers skipped/deprioritized.

**Failover semantics**: retry and failover are per dispatch and happen only
before that dispatch's first streamed block. A rate limit, a server error
(408/5xx/529) and a transport failure or failed dial retry the same provider
within the retry budget (`MaxRetriesPerProvider`, with `BackoffCeiling`
capping the wait). An upstream `Retry-After` within the ceiling drives the
wait; a longer announced wait sets the account aside for that window and the
walk moves on. When announced waits were the only reason the chain ran out,
the request waits out the shortest announced window once — at most 30
seconds — and queries that account again, which stays set aside for the
window it named. An invalid certificate and a hostname that does not resolve
fail over without a retry; a capability gap, a context-window rejection and
an exhausted quota move on at once. Once a dispatch has sent
its first block, that round is never re-dispatched and the request does not
switch providers within it — an upstream failure terminates the stream with a
protocol-conform error event, and the blocks already sent stay with the client.
Every round of an emulation loop is its own dispatch, so a later round may
again retry the same provider or fail over before its first event; the
emulated stream opens as soon as the request is accepted, so a failure of the
first model call is a terminal error event, not an HTTP status. Every
transition (skip, retry, failover, emulated-tool substitution, compat-policy
application) is recorded in `route_trace` JSON in request_logs + WebUI request
detail. **Fallbacks are never silent.**

## Consequences

- Deterministic = testable: table-driven tests cover capability fallback,
  health cooldown, mid-stream no-swap, compat-policy application.
- Fuzzy score/weight routing was rejected as the primary mechanism
  (non-deterministic, hard to test); ML-ish routing out of scope.
- The route_trace contract is a public observability surface — the WebUI
  log viewer renders it, so its schema is versioned.