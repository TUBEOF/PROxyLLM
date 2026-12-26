# Protocol conformance matrix

The matrix proves every protocol pair — client surface → PROxyLLM → upstream
wire — with a deterministic, keyless, CPU-only setup. It is deliberately
separate from the unit suite: it drives the production codecs, transports and
HTTP surfaces against a real wire simulator.

## The two matrices

**M1 — protocol conformance (no CLI).** Official SDKs and raw HTTP drive a fully
assembled proxy whose providers point at
[MockServer](https://www.mock-server.com), an established open-source server
that encodes each provider's own wire format (OpenAI Chat and Responses,
Anthropic Messages, Ollama NDJSON), including streaming framing, tool
calls, multi-turn sessions, and fault injection (429/529 with `Retry-After`,
mid-stream truncation, malformed SSE, quota).

**M2 — CLI matrix.** Every supported CLI is started the way a user starts it
(no special flags) in a pseudo-terminal, with only its own config file pointing
at the proxy, and run through the scenario set (single answer, 10+ turns, tool
loop, web search on turn 2+, cancel/resume, reconnect, large output, provider
faults, reasoning round-trip, vision fallback).

## Why no provider keys

MockServer is not a hand-written fake: it encodes the documented provider wire
byte-for-byte, and the official schemas plus the official SDK parsers validate
the result. A provider we hold no key for is still exercised end-to-end. Real
cloud checks are a separate, optional layer and would need one key per family;
they are not part of this matrix.

## Schema validation (per cell)

On top of the per-cell expectations, every pair cell schema-validates the exact
client-facing response bytes the proxy emitted — non-streaming documents against
the surface's document schema, streaming against the official per-frame schema
(chunks, Responses events, Ollama NDJSON lines). The schemas live
in `internal/e2e/testdata/schemas/`, each with a `.meta.json` carrying the
official source URL, version/commit and access date — the same provenance rule
as the golden fixtures. Validation runs through
`github.com/santhosh-tekuri/jsonschema/v6` (JSON Schema 2020-12) and fails the
cell with named violations.

Cells whose surface cannot fully pass the *current* official schema carry a
`schema_note` in the manifest (`internal/e2e/testdata/matrix.json`): the gap is
named field-by-field with its official source, the note is printed on every run,
and the fix loop owns closing it (deleting the note re-enables full validation).
A cell is never silently exempt: the note is the contract.

## Running locally

```bash
# MockServer 9.2.0 (JAR or container), then:
java -jar mockserver.jar -serverPort 1080
MOCKSERVER_URL=http://127.0.0.1:1080 go test ./internal/e2e -run TestMatrix_ -v

# Or let the harness start a JAR you point at:
MOCKSERVER_JAR=/path/to/mockserver.jar go test ./internal/e2e -run TestMatrix_ -v
```

Without either variable the matrix tests skip with a clear reason; the
`matrix` workflow always runs them (MockServer is a service container).

## Status

Green today:

**The pair matrix (120 cells).** Every client surface × upstream wire ×
{text, tools} × {non-streaming, streaming}, driven by the two runners
`TestMatrix_TextPairs` and `TestMatrix_ToolPairs` — the manifest
(`internal/e2e/testdata/matrix.json`) is the single source of truth, the
runners only execute it.

**Scenario and fault cells.** Streaming round trips per surface, the
cross-protocol scenarios, the tool-call round trip, the thinking round trip
(enabled thinking reaches a thinking-capable upstream; the reasoning trace
surfaces beside the final answer), upstream 429/Retry-After, the 529
overload status (a server error, so the same-provider retries come first and
the failover only follows once the retry budget is spent), mid-stream
truncation (must surface as a terminal error), MockServer's stateful quota window (the first request is served, the next one
over the limit is 429), the proxy's `insufficient_quota` cooldown (the first
call surfaces 402, the next is refused with 503 + Retry-After and never
reaches the upstream again), the emulated
web-tool flows (fully offline — MockServer also plays the Firecrawl v2
backend): the Anthropic search cell, the chat-surface client-web-tool claim,
the web_fetch cell (prior-context guard + document result), the web_search
history replay (the server-tool blocks a client sends back reach a chat
upstream with the result's address, title and cached excerpt), the plain-CLI
tool injection, count_tokens (local estimate, no upstream call), the
negative control (a 200 with a wrong wire shape must fail the client), the
`previous_response_id` chain on POST /v1/responses (the next upstream request
carries the restored first turn; an id the proxy does not hold is the
documented 404), the client-abort cell (a streaming client that cancels
mid-answer leaves a 499 log row, fires no re-dispatch, and the proxy answers
the next request normally — the MockServer simulation paces the stream with
`streamingPhysics` so the abort lands mid-answer deterministically), the
blind-chain vision fallback (a vision request rides a blind chain: the 400
modality rejection surfaces, the caption bootstrap describes the image, the
description replaces it and the same chain re-dispatches; the learned
`vision:false` lands in the blind model row), and the codex OAuth upstream (the account's seeded access token is
expired, so the first request forces the issuer rotation — MockServer also
plays the issuer's `/oauth/token` — and the freshly minted bearer plus the
id_token's account claim ride the ChatGPT backend request; the second request
reuses the minted token without another rotation).

**Gates.** `TestMatrix_ManifestIsComplete` enforces the full cross product, a
reason on every pending cell and the `schema_note` rule (a green pair cell is
either strict-validated or documents its gap precisely);
`.github/test-matrix/check_manifest.py` enforces that the manifest and the
Go tests agree in both directions, and the workflow runs the whole matrix
with `-count=2` for determinism.

**Meta-gates.** Three negative controls prove the suite can go red:
`TestMatrix_Meta_PairCellAssertionsHaveTeeth` (every pair assertion rejects a
wrong value), `TestMatrix_Meta_WireSchemaHasTeeth` (invalid JSON and an invalid
document fail the schema gate; the golden response passes), and
`TestMatrix_Meta_ManifestValidatorHasTeeth` (one broken manifest per rule).
`.github/test-matrix/test_gates.py` is the gate's own negative self-test,
including the duplicate-claim rule.

Pending cells (the manifest names the reason for each; the fix loop owns them):
- M2: `.github/test-matrix/cli_matrix.json` names every skipped cell and its
  reason — thinking, cancel/resume, `previous_response_id`, vision and
  `decisions` on the clients that lack that surface. Every other cell is
  green, including `tool_loop_headless` on all three clients (see below).

## M2 — the plain-start CLI matrix (cli-plain)

The `cli-plain` job in `.github/workflows/matrix.yml` drives
`.github/test-matrix/cli_plain.py`: the three supported CLIs (Claude Code,
Codex, OpenCode), each started exactly the way a user starts it — the bare binary in a tmux pseudo-terminal, only its own
config pointing at the proxy — against MockServer.

**The manifest is the source of truth.** `.github/test-matrix/cli_matrix.json`
enumerates every client × scenario pair, status `green` or `skipped`; a skipped
cell carries its reason. `check_cli_manifest.py` fails on a missing pair, a
green scenario without a `SCENARIOS` function, a scenario function that is
green nowhere, a green cell outside a shard, or a shard the workflow does not
wire. `test_gates.py` is the gate's negative self-test. Today `answer`, `recall`,
`fault_429`, `fault_529`, `fault_quota`, `model_fallback`, the
`fault_truncated`/`fault_malformed_sse` pair, `web_turn2`, `web_followup`,
`multi_turn` and `large_output` are green across the `basic`, `faults`,
`faults_stream`, `web` and `long` shards; the remaining scenarios are skipped
with their reason, so the omission is visible on every run instead of silent.

The workflow also runs weekly (and on a `workflow_dispatch` with
`cli_versions = latest`) with the unpinned `latest` releases of the three CLIs,
and writes the installed versions to the run summary. The pinned versions are
the adapters' `tested` field; `matrix.yml` resolves them from
`.github/test-matrix/adapters/` before installing. The weekly run is the early
warning that a new CLI release changed the wire.

`.github/workflows/cli-versions.yml` checks those pins daily against npm's
`latest` release for `@anthropic-ai/claude-code`, `@openai/codex` and
`opencode-ai`. A strictly higher release (equal, lower and prerelease versions
do not trigger) opens one issue per program — reused and updated on the next
release — and one pull request that bumps the adapter's `tested` and `install`
fields. The pull request's matrix run installs the bumped pin, so it exercises
the new version; the workflow never merges. The OpenCode pin tracks the v1
`opencode-ai` package; v2 ships as `@opencode/cli` and needs a migration, not a
version bump.

The same workflow also watches the pinned toolchain: it reads the Go version
from `go.mod` and `docker/Dockerfile`, Node.js from the Dockerfile and the
workflows, Alpine from the Dockerfiles and golangci-lint from the `Makefile`
and `ci.yml`, and compares each pin with the newest release of its own major
line in its official feed, so a pin held on an older line is not reported
behind a newer line's release. It opens one
`tool-versions` issue per tool when a strictly higher release appears (renewed
on the next release). It opens no pull request for those: a tool bump touches
several places at once.

The nine extra adapters (aider, cline, crush, goose, gptme,
open-interpreter, kimi, openhands, qwen) were removed in v2.0.0: they were
the main source of CI flakes, and those tools remain usable through the
OpenAI-compatible surface without an adapter of their own. The `tools` shard
went with them; the headless tool loop below carries that coverage for the
three supported CLIs.

A **headless layer** runs the same three CLIs non-interactively with their
documented flags (`claude -p --output-format stream-json`,
`codex exec --json`, `opencode run --format json`). `answer_headless`,
`recall_headless` and `tool_loop_headless` are green on all three;
`thinking_headless` and `cancel_headless` are skipped with their reason (no
verified headless toggle or interrupt signal for the pinned builds), never
silently.

`tool_loop_headless` (M2-Rework point 3): turn 1 is a mocked upstream
`tool_calls` response whose arguments run `cat notes.txt` in the cell's work
directory — `Bash` for Claude Code (headless `--allowedTools Bash`),
`exec_command` for Codex (its base `--sandbox danger-full-access` already
permits it), `bash` for OpenCode (`run --auto`). The CLI executes its own
tool, and the assertion is the **upstream request log**: a later request must
carry the seeded file marker and the original `call_tool_1` id in a
`role:"tool"` message with its `tool_call_id`, plus a clean proxy request row
and the final marker in the CLI's own output. Exit code alone is never the
proof.

**What is skipped and why.** The manifest carries the exact reason on every
skipped cell; the recurring ones are: extended thinking (Claude Code's plain
TUI sends no `thinking` field even with a budget env — M1's Anthropic thinking
cell covers the proxy path), cancel/resume (no verified plain-start TUI
affordance — M1's client-abort cell covers the proxy), `previous_response_id`
(these clients send full history; `recall` plus the M1 Responses chain cover
the contract), and vision (no verified plain-start image attach; the M1
blind-chain cell covers the caption fallback). The plain-start TUI tool loop
has no cell of its own — `tool_loop_headless` is the verified realization.

Each fault cell gets its own provider account (the breaker and quota cooldowns
are keyed by account, so sharing one would poison the next cell), and the CLI's
in-flight retries drain before the next cell resets MockServer. The one-shot
fault mocks are also scoped to the cell's own model, so a request that
outlives its cell cannot consume the next cell's fault. A request whose tools
the proxy serves opens its stream before the model call, so the upstream
rejection lands as the stream's terminal error event inside a 200 row; the
cells accept that shape as well as the bare 402/529 status, and a successful
row (no error text) can never satisfy them. The quota cell
proves the CLI surfaces the 402 and then probes the same model directly: the
cooled account answers the probe with the surface's overload status (503 on
OpenAI, 529 on Anthropic) without reaching the upstream again. `fault_429`
accepts either recovery through a retry or an honest 429: a retry that
misses the pinned matcher lands on a unique catch-all answer, and rendering
that answer fails the cell; without recovery, the pane must show error
evidence it did not carry before the turn. `model_fallback` links the cell's
model to a second provider account through the model-fallback write: the
routed account answers every same-provider attempt with a 429, the linked
model answers the prompt, and the cell reads the `model_fallback` event out of
the answered row's `route_trace`. The two mid-stream fault cells
wait for the CLI's retry loop to drain, then require the same new pane
evidence — an error line, or a warnings counter that grew — because the
proxy's error row alone does not prove the client saw it.

**Shards and evidence.** The workflow runs one job per manifest shard, each
with its own runner, home, port and `cli-plain-<shard>` artifact, and
`fail-fast: false`; a failing cell cannot hide another. Every cell writes
`result.json` next to its `pane.log` and `client-logs/` — status, duration,
pane tail, upstream request count, declared tool names, and the request-log
rows since the cell's baseline. A deliberate fault row from one cell can
therefore never poison a later cell's clean-row check.

The request log lives in PostgreSQL. The driver creates a schema per run,
passes its DSN to the proxy through `DATABASE_URL`, and reads the rows back
with the `psql` client (`-t --csv`), so the harness stays dependency-free.
A local run needs `psql` (`postgresql-client`) and a reachable `DATABASE_URL`
— it falls back to the local development instance
(`postgres://proxyllm:proxyllm@127.0.0.1:5432/proxyllm?sslmode=disable`);
the `cli-plain` job provides a PostgreSQL 18 service and installs the client.

**Why continue is not in the matrix.** cn 1.5.47's plain-start TUI never
mounts its composer on `ubuntu-24.04` runners: Ink paints exactly two stdout
frames, then the render loop emits nothing for the whole 45 s window while
the input effects keep running — no blocked syscall, no network wait — while
locally it mounts in every variant (node versions, locales, terminal sizes).
Scope: the plain-start TUI only; the headless M1 conformance cells are green
in CI throughout. Evidence chain: frame probe #114, strace #113, boot trace
#112/#111, deep dives #108–#115. The plain-start matrix carries no local-only
exception. Re-entry needs three changes, not one: an M2 adapter under
`.github/test-matrix/adapters/` (the manifest gate fails without it), a
`STREAMING`/`FALLBACK_STREAMING` entry in `cli_plain.py` for its green
scenarios, and a pinned install step in `matrix.yml` — only then does adding
`continue` to `cli_matrix.json` mean anything. Trigger: @continuedev/cli
(pinned at 1.5.47) mounts its composer on the runner image — the pane
artifacts prove any fix.

Out of scope (no client or product path uses them): embeddings, audio, images,
moderations, files, batches, Realtime/Live WebSocket, legacy completions,
Ollama `generate`/`embed`/`ps`/model management, Firecrawl map/crawl/extract/
batch/status, Anthropic admin/usage APIs, Ollama usage/balance endpoints.

## Rules

- No hand-written provider fake in this matrix; MockServer is the simulator.
- Every cell asserts the client-visible result **and** the upstream request
  shape, so a green cell proves both translation directions.
- A missing cell is a failure, never a silent skip (the completeness gate).
- Determinism: fixed ids/timestamps from the simulator; two runs assert the
  same.
- `TestPerfBudgets` is a pre-existing local failure on some machines and is
  unrelated to the matrix.

## Test-hardening cells (G1–G7)

| Gap | Where | What it pins |
|---|---|---|
| G1 | `internal/translate/testutil` + `testdata/golden/README.md` | `GOLDEN_UPDATE=1` regenerates only derived `.expected.json` files locally; with `CI` set the helper refuses, and a source fixture is never written. |
| G4 | `TestMatrix_HeaderPreservation` | The client's `Authorization`/`x-api-key` never reach the upstream; allow-listed `x-stainless-*` does; hop-by-hop `Connection`/`TE`/`Upgrade` and the headers named by `Connection` do not. |
| G5 | `TestMatrix_FirstFrameLatency`, `TestMatrix_DisconnectNoGoroutineLeak`, `TestMatrix_DisconnectNoGoroutineLeakHTTP2` | The first streamed frame arrives within 250 ms (upstream first token 100 ms), so the proxy relays rather than buffers; a client disconnect returns the goroutine count to its baseline within 5 s — over h1 and over an h2 (TLS/ALPN) client connection, and the h2 cell fails unless the connection actually negotiated `HTTP/2.0`. |
| G2 | `internal/server/httpapi/specsync_test.go`, `TestMatrix_SpecSync_*` | Chat completions, Responses and native Ollama responses are validated against mechanical extracts of the pinned official documents (`openai/openai-openapi@abe304d`, `ollama@b207a5a`; commits in each `.meta.json`). The Responses cell records one documented contradiction: the prose allows `access_programs: null`, the machine schema types it as an object. |
| G6 | `docker/dev-compose.yaml` | Proxy from source + MockServer, with an opt-in Claude Code container; no Go toolchain needed, ephemeral data by design. |
| G3 | `internal/testutil/mockserver/container.go`, `make test-e2e-container` | A contributor with Docker runs the matrix against a testcontainers MockServer (`MOCKSERVER_CONTAINER=1`), with no JRE and no `MOCKSERVER_URL`; without Docker the existing documented skip is unchanged. |
| G7 | `internal/testutil/fakeidp` | An in-process issuer: authorize redirect → code, PKCE-verified exchange, single-use refresh rotation, revoked-token re-login. The M1 `upstream__anthropic-oauth` cell still uses MockServer as the issuer for the full provider path. |

These extras carry the same manifest rule as every other cell: a green cell
names a test that exists, and a skip carries a reason.
