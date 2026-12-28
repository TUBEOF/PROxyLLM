# Claude Code program profile

Claude Code is a supported client of PROxyLLM [CC9]. This page records what the
pinned release sends to a gateway and what it expects back; the proxy-side
setup is in [Claude Code with non-Claude models](../cli-claude-code.md).

## 1. Verified version

The profile is pinned to **2.1.316** by
`.github/test-matrix/adapters/claude-code.json` [CC9]. The pinned native
package reports itself as `2.1.316 (Claude Code)` [CC1]. A separate streaming
keepalive capture on 2026-12-27 used the locally installed
`2.1.358 (Claude Code)` binary [CC12]; it supports the streaming observations
in section 5 and does not change the adapter pin.

## 2. Language and path

Claude Code speaks the Anthropic Messages format when `ANTHROPIC_BASE_URL`
points at a gateway [CC2].

| Request | Path | Notes |
|---|---|---|
| Inference | `POST /v1/messages?beta=true` | The main model request [CC2] [CC1] |
| Token counting | `POST /v1/messages/count_tokens` | Optional; without it context usage falls back to a character-based estimate [CC2] [CC1] |
| Connection warm-up | `HEAD /api/hello` | Best effort at startup; skipped when an HTTP proxy or client certificate is configured; may be rejected [CC2] [CC1] |
| Model discovery | `GET /v1/models?limit=1000` | Only with `CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1`; 3-second timeout; any redirect fails discovery [CC2] [CC1] |

Request headers on API calls [CC2]:

- `Authorization`, `x-api-key` — the configured credential, in one or both
  headers (section 3) [CC2].
- `anthropic-version` — `2023-06-01` [CC2] [CC1].
- `anthropic-beta` — comma-separated capabilities; the set changes between
  releases and is forwarded verbatim [CC2].
- `x-claude-code-session-id`, and on subagent requests
  `x-claude-code-agent-id` / `x-claude-code-parent-agent-id`, for routing and
  attribution [CC2].
- `ANTHROPIC_CUSTOM_HEADERS` adds operator-supplied headers [CC4].

## 3. Sign-in

| Credential source | Header produced | Notes |
|---|---|---|
| `ANTHROPIC_AUTH_TOKEN` | `Authorization: Bearer <value>` | Preferred when the gateway calls its credential a bearer token [CC3] [CC4] |
| `ANTHROPIC_API_KEY` | `X-Api-Key: <value>` | Preferred when the gateway calls its credential an API key [CC3] [CC4] |
| `apiKeyHelper` | The key printed by the helper | A command that prints the credential; re-run after a `401`/`403` [CC3] [CC6] |
| `env` block in a settings file | Same as the variable it sets | A settings-file value wins over a shell export of the same variable [CC3] |

While a gateway credential or `apiKeyHelper` is active, Claude Code sends it
in place of a claude.ai subscription login [CC3]. The test matrix sets
`ANTHROPIC_BASE_URL` and `ANTHROPIC_AUTH_TOKEN` and clears
`ANTHROPIC_API_KEY` [CC9].

## 4. Search and page-fetch tools

Claude Code exposes `WebFetch` and `WebSearch` as tools the model can call;
both appear in the permission rules [CC5].

- **WebFetch** runs in the CLI. It fetches the URL itself and, for most
  pages, a separate model call reads the page and answers a question about
  it. A redirect that changes the host by more than adding or dropping
  `www.` returns the new URL and no page content. It refuses `localhost` and
  hostnames without a dot, and reuses a cached page for 15 minutes [CC5].
- **WebSearch** runs a helper model request that carries the server-tool
  definition `{"type":"web_search_20250305","name":"web_search",
  "max_uses":8, ...}` [CC1]. The helper call is a separate model request
  issued by the CLI, so with `ANTHROPIC_BASE_URL` set it uses the configured
  gateway endpoint [CC4]. The search backend is Anthropic's and is not
  configurable; one call may issue up to eight backend searches, and an
  overloaded search is retried with backoff [CC5].

Both names are tools the model calls [CC5]. PROxyLLM claims them by default
through `client_web_tools` and serves the calls from its web-tool accounts;
with an empty mapping the CLI runs its own tools as described above. See
[Web tools](../cli-claude-code.md#web-tools-webfetch-and-websearch).

## 5. Streaming events

Inference responses are server-sent events. The stream carries
`message_start`, then for each content block a `content_block_start`, zero
or more `content_block_delta` events and a `content_block_stop`, then one or
more `message_delta` events and a final `message_stop`; `ping` events may
appear anywhere in the stream [CC8] [CC2]. The Anthropic streaming reference
says an event stream "might also include any number of `ping` events" and
gives no fixed cadence for the direct API (unverified whether a cadence
exists there); the Claude apps gateway documents writing an SSE `ping` once
a stream has been silent for about 15 seconds on upstreams other than
`provider: anthropic` [CC8] [CC11]. The pinned binary handles all of these
event types [CC1].

Claude Code reads the events as they arrive [CC2]:

- A gateway that buffers the whole response stalls the client [CC2].
- The full sequence through the final `message_delta` and `message_stop` is
  required. If the body ends cleanly after a content block has started but
  before that final `message_delta`, the response is treated as a dropped
  connection [CC2].
- Claude Code aborts a response when no bytes arrive for longer than its
  streaming idle timeout. During a long thinking pause, `ping` events can be
  the only bytes on the stream, so a gateway that strips or buffers them can
  trip the timeout [CC2]. On a custom base URL the byte-level watchdog
  defaults to 300 seconds and the body idle timeout (counting the wait for
  response headers) to 5 minutes; the event-level watchdog defaults to 300
  seconds, and arriving bytes including keep-alive pings reset it for a
  limited time without a parsed event [CC10]. A gateway that translates from
  an upstream without pings must emit its own [CC2].

PROxyLLM therefore commits the stream headers immediately before the first
wire frame or on the first idle keepalive tick and emits its own Anthropic
`ping` every 10 seconds (`ExecutorConfig.KeepaliveInterval`) while the
upstream is silent, including during a long first-token wait and before the
upstream sends its own headers (see
[stream liveness](../routing-and-fallbacks.md#stream-liveness-and-early-headers)).
The streaming keepalive behaviour was exercised against the locally
installed 2.1.358 CLI on 2026-12-27 [CC12].

## 6. Error statuses and meanings

Claude Code retries transient failures up to 10 times with exponential
backoff by default (`CLAUDE_CODE_MAX_RETRIES`, capped at 15);
`CLAUDE_CODE_RETRY_WATCHDOG=1` keeps retrying `429` and `529` capacity
errors past that budget [CC6] [CC4].

| Response | What Claude Code does |
|---|---|
| Network error, timeout | Retried before any output. A TLS certificate validation failure is not retried; transient TLS conditions such as a handshake timeout are [CC6] |
| `5xx` | Retried when it arrives before output; after thinking but before any text or tool call, a server error is retried up to two times. The status code and the API message are shown when retries end [CC6] |
| `529 overloaded_error` | Retried as a capacity error; after repeated failures the message names the model as overloaded and points at the status page or gateway host [CC6] |
| `429` | A temporary throttle is retried with backoff; a spend-limit `429` is not. `x-should-retry: false` stops the retries [CC6] [CC2] |
| `401` / `403` | With `apiKeyHelper`, the helper is re-run and the request retried with the fresh credential; otherwise the error is shown [CC6] |
| `400` (input plus `max_tokens` over the context) | Retried with a reduced `max_tokens`, then compaction replaces retrying when no reduction fits [CC6] |
| `413` / request size | Not a fallback trigger; normal error handling applies [CC7] |
| `404` | **unverified**: the error and model pages do not define behaviour for a model-not-found `404`. The fallback chain switches on an overloaded, unavailable or otherwise non-retryable server error, and the pages do not name `404` among those triggers [CC6] [CC7] |

A failure after Claude Code has completed a text block or a tool call, or
started one after finishing its thinking, is not re-run; the client keeps
the completed output and continues from the tool results [CC6]. When a
streaming response ends before any complete data arrives, Claude Code
re-sends the request without streaming;
`CLAUDE_CODE_DISABLE_NONSTREAMING_FALLBACK=1` turns that off, except when
the streaming endpoint itself returned `404` [CC6] [CC4].

## 7. Behavior behind a gateway

- **Base URL and credential.** `ANTHROPIC_BASE_URL` selects the gateway; the
  credential variables are in section 3 [CC3].
- **Forward unchanged.** `anthropic-version`, `anthropic-beta`, and, when the
  gateway authenticates to Anthropic with the developer's login,
  `Authorization`. Error bodies are forwarded unmodified so the
  capability-rejection recovery can match the upstream wording [CC2].
- **Response headers.** Return `content-type: text/event-stream` on streamed
  responses; return `retry-after` as integer seconds (outside the retry
  watchdog, a value above 60 stops the retries); pass `x-should-retry`
  through unchanged; forward `anthropic-ratelimit-unified-*` unchanged
  [CC2].
- **Hint headers.** On a custom base URL, `x-claude-code-*` routing hints are
  off by default; `CLAUDE_CODE_GATEWAY_HINT_HEADERS=1` enables them [CC2].
- **Timeouts.** `API_TIMEOUT_MS` is the per-attempt deadline for response
  headers and defaults to 600000; it does not limit a streaming response
  after the headers, and the first-byte deadline does not run when a gateway
  base URL is configured. The event-level and byte-level watchdogs default
  to 300 seconds, the body idle timeout to 5 minutes, and the waiting banner
  appears after 45 seconds without data on a gateway connection
  [CC4] [CC6] [CC10].
- **Retries and continuation.** The retry budget is in section 6. The
  documented recovery is to re-issue the request, not to resume the stream;
  Claude Code keeps completed output when a stream fails after text or a
  tool call [CC6].
- **Model discovery.** Discovery is opt-in, uses a 3-second timeout and
  treats any redirect as failure; a gateway that answers slower or
  redirects fails discovery silently [CC2].
- **Inference redirects.** **unverified**: the official pages describe
  redirect handling for model discovery only, not for inference requests.
- **Output limit and auto mode.** Auto mode is a permission mode; its
  classifier requests are ordinary model requests, and the official pages
  define no auto-mode-specific `max_tokens`/`stop_reason` contract [CC13].
  When a response ends with `stop_reason: max_tokens` (the requested or model
  maximum was reached), Claude Code re-issues the request with a synthetic
  "Output token limit hit" turn and, after the retries, ends with the
  generic `API Error: Claude's response exceeded the 32000 output token
  maximum…` message [CC6] [CC4]. The proxy relays `max_tokens` unchanged —
  it never hides a truncation — and fits reasoning/thinking budgets inside
  `max_tokens` so a reasoning target does not spend the whole budget on
  thinking (see [model compatibility](../reference/model-compat.md)).
- **Open lists.** The gateway compatibility guide tells gateways to forward
  `anthropic-*` headers and request body fields as open lists rather than
  allowlisting the set they observe today [CC2].

## 8. Sources

Claude Code publishes one documentation tree rather than per-release pages;
the pages below carry their own checked date, and behavioural claims were
checked against the 2.1.316 binary [CC1] except the streaming keepalive
capture, which used the 2.1.358 binary [CC12].

| Tag | Address | Version | Checked |
|---|---|---|---|
| CC1 | `https://www.npmjs.com/package/@anthropic-ai/claude-code/v/2.1.316` (npm package and its `claude-code-linux-x64` native package) | 2.1.316 | 2026-12-15 |
| CC2 | `https://code.claude.com/docs/en/llm-gateway-protocol` | unversioned documentation | 2026-12-27 |
| CC3 | `https://code.claude.com/docs/en/llm-gateway-connect` | unversioned documentation | 2026-12-15 |
| CC4 | `https://code.claude.com/docs/en/env-vars` | unversioned documentation | 2026-12-15 |
| CC5 | `https://code.claude.com/docs/en/tools` | unversioned documentation | 2026-12-15 |
| CC6 | `https://code.claude.com/docs/en/errors` | unversioned documentation | 2026-12-15 |
| CC7 | `https://code.claude.com/docs/en/model-config` | unversioned documentation | 2026-12-15 |
| CC8 | `https://platform.claude.com/docs/en/build-with-claude/streaming` | unversioned documentation | 2026-12-27 |
| CC9 | `.github/test-matrix/adapters/claude-code.json` | tested 2.1.316 | 2026-12-15 |
| CC10 | `https://code.claude.com/docs/en/network-config` (streaming idle watchdogs) | unversioned documentation | 2026-12-27 |
| CC11 | `https://code.claude.com/docs/en/claude-apps-gateway-deploy` (ping cadence on non-Anthropic upstreams) | unversioned documentation | 2026-12-27 |
| CC12 | local `claude --version` capture against the PROxyLLM test instance (`--include-partial-messages`, `long_ttft` / `long_ttft_keepalive` / `silent_ttft`) | 2.1.358 | 2026-12-27 |
| CC13 | `https://code.claude.com/docs/en/permission-modes` | unversioned documentation | 2026-12-28 |
