# ADR-025: M2 matrix and a headless layer

- **Status**: Accepted
- **Date**: 2026-11-26

## Context

The M2 plain-start matrix drives the supported CLIs against the proxy. Several
scenarios are unreliable in a TUI — thinking, cancellation and resume cannot
be triggered deterministically — so those cells would be skipped, and a skip
that is not a real gap is a blind spot. Each CLI also needs a pinned version
and a stable way to drive it, or the matrix pays for foreign runtime churn
instead of testing the proxy.

## Criteria

- P0: every supported CLI is exercised on the proxy path.
- P0: no silent skip — every exception is manifest-documented with a reason.
- P1: few pinned runtimes, few flakes, few CI minutes.
- P1: thinking and cancellation become testable where the CLI allows it.

## Options considered

| Option | Strengths | Weaknesses |
|---|---|---|
| Plain-start only | UX-realistic; one mode per CLI | Thinking, cancellation and resume stay skipped |
| Headless only | Deterministic scenarios | Loses the interactive path a user actually runs |
| Plain-start + a headless layer (this ADR) | Stable set; TUI-hard scenarios move to a scriptable mode | Two modes per CLI; headless flags are version-sensitive |

## Decision

M2 supports exactly **claude-code, codex and opencode**.

A headless layer sits on top of plain-start:

- `claude -p --output-format stream-json` for Claude Code,
- `codex exec` (JSON output) for Codex,
- `opencode run` for OpenCode.

Headless scenarios: `answer_headless`, `recall_headless`, `thinking_headless`,
`cancel_headless`, each manifest-gated. A cell whose pinned CLI has no verified
headless toggle or interrupt signal carries a named skip. Plain-start covers
the scenarios that need the interactive path — answer, recall, the fault cells,
the web-tool cells, multi-turn and large-output — because it is the
UX-realistic path.

Each adapter manifest pins the CLI version **and** the exact headless flags it
uses. A version bump without a cell re-run is not allowed. Shards are basic,
faults, faults_stream, web and long.

Evidence per cell stays byte-based: `pane.log`, the client JSONL, the proxy DB
rows and the upstream request log. A green check without bytes is not a pass.

## Consequences

- Answer and recall run green in both modes; thinking and cancellation remain
  skipped cells with named reasons (no verified headless toggle or interrupt
  signal for the pinned CLIs), and M1 covers the proxy path.
- The structural gaps that no CLI exposes — for example
  `previous_response_id`, vision and malformed SSE — remain as skipped cells,
  each with a named manifest reason.
- `check_cli_manifest.py`, `test_gates.py`, `matrix.yml`, the adapter JSON and
  the matrix documentation change together; the manifest self-tests prove the
  gate still has teeth.
- The matrix stays small: only the supported clients carry adapters, versions
  and install steps.
