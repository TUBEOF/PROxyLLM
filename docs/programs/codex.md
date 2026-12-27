# Codex program profile

Codex is a supported client of PROxyLLM [CX1]. This page records what the
pinned release sends to a gateway and what it expects back; the proxy-side
setup is in [Codex against PROxyLLM](../cli-codex.md).

## 1. Verified version

The profile is pinned to **0.166.0** by
`.github/test-matrix/adapters/codex.json`, which installs
`@openai/codex@0.166.0` [CX1]. The sources read for this profile are the
`rust-v0.166.0` source tag of `openai/codex` [CX2]–[CX8].

## 2. Language and path

Codex speaks the OpenAI Responses wire. The provider setting `wire_api`
accepts only `"responses"`; any other value is rejected with an error
[CX2].

| Request | Path | Notes |
|---|---|---|
| Inference (HTTP) | `POST {base_url}/responses` | Default transport; with the adapter's `.../v1` base URL this is `/v1/responses`. The request sets `store: false` and `stream: true` [CX2] [CX8] |
| Inference (WebSocket) | `{base_url}/responses` with `ws`/`wss` | Only when the provider sets `supports_websockets = true`; default is `false` [CX2] [CX5] |
| Model catalog | `GET {base_url}/models?client_version=<version>` | When `[features] api_key_model_discovery = true` and no `model_catalog_url` is set [CX4] |
| Model catalog (explicit) | `GET <model_catalog_url>?...&client_version=<version>` | The URL must be absolute; provider query parameters and `client_version` are appended [CX4] |

The catalog document is Codex's own shape: a top-level `models` array, not
the OpenAI `/v1/models` `{"data": ...}` list [CX4]. The catalog request has a
5-second timeout, and a configured `model_catalog_url` uses a client that
rejects redirects so the credential cannot leave the configured host [CX4].
The test matrix sets `base_url`, `wire_api = "responses"`, and the model in
`config.toml` [CX1].

A WebSocket request is a text frame carrying
`{"type": "response.create", "model": ..., "stream": true, "input": ...}`
[CX5].

## 3. Sign-in

Codex reads API-key credentials from `$CODEX_HOME/auth.json`
(`~/.codex/auth.json` by default). The file has `auth_mode` and an
`OPENAI_API_KEY` field; `"apikey"` selects API-key authentication [CX3]. The
credential is applied as `Authorization: Bearer <key>` [CX3].

- `requires_openai_auth = true` makes the provider use the stored OpenAI
  credential and shows the login screen on first use. The default is `false`
  [CX2].
- With `requires_openai_auth = false`, the key comes from the environment
  variable named by `env_key`; a missing or empty variable is an error that
  can carry `env_key_instructions` [CX2].
- A provider can also set `experimental_bearer_token`, `http_headers`,
  `env_http_headers`, and `query_params` [CX2].

The test matrix uses `env_key = "PROXYLLM_CLIENT_KEY"` and leaves
`requires_openai_auth` at its default, so the key is read from the
environment [CX1].

## 4. Search and page-fetch tools

- `--search` enables live web search: the native Responses `web_search`
  tool is available to the model with no per-call approval [CX7].
- A provider can set `supports_standalone_web_search = true` (default
  `false`) when it serves the standalone web-search endpoint [CX2].
- Search calls and results arrive as `web_search_call` items in the
  Responses stream and are mapped for display [CX7].

The matrix adapter records no page-fetch tool for Codex: its `web_fetch`
scenario is skipped with the note that Codex offers `web_search` only [CX1].
No page-fetch tool is recorded for this pin.

## 5. Streaming events

HTTP responses are server-sent events with an `event:` name and a `data:`
JSON body. Codex handles these event types [CX5]:

- `response.created` — carries the response id [CX5].
- `response.output_item.added` and `response.output_item.done` — carry an
  output item [CX5].
- `response.output_text.delta` — carries a text delta [CX5].
- `response.reasoning_summary_text.delta` / `.done`,
  `response.reasoning_text.delta` — carry reasoning text [CX5].
- `response.function_call_arguments.delta` and
  `response.custom_tool_call_input.delta` — carry streamed tool arguments
  [CX5].
- `response.completed` and `response.incomplete` — terminal; a completed
  response carries usage, and an incomplete response is an error unless its
  reason is `interrupted` [CX5].
- `response.failed` — terminal error carrying the provider's error body
  [CX5].

Named lifecycle events that Codex does not act on are logged and ignored:
`response.in_progress`, `response.content_part.added` /
`response.content_part.done`, `response.output_text.done`, and the metadata
and websocket-timing events [CX5].

A stream that closes before `response.completed` fails with `stream closed
before response.completed` [CX5]. WebSocket frames carry the same event JSON
over text frames, so the same parser and the same terminal rules apply
[CX5].

## 6. Error statuses and meanings

Codex has two retry layers [CX6]:

- **HTTP request layer.** `request_max_retries` defaults to 4 (cap 100);
  base delay 200 ms, exponential backoff with jitter in the 0.9–1.1 range.
  The policy retries `5xx` and transport errors (timeout, connection,
  network). `429` is not retried at this layer (`retry_429: false`) [CX6].
- **Stream layer.** `stream_max_retries` defaults to 5 (cap 100). The delay
  is the server's retry advice when present, otherwise a local exponential
  backoff. `server_is_overloaded` has no local backoff, so it retries only
  when the response carries retry advice [CX6].

| Response | What Codex does |
|---|---|
| `429 rate_limit_exceeded` | Retryable; waits for the server's delay or the local backoff [CX6] |
| `429 insufficient_quota`, `usage_limit_reached` | Terminal; no retry delay [CX6] |
| `503 server_is_overloaded` | Retryable only when the response carries a retry delay [CX6] |
| `400` policy codes (`cyber_policy`, `bio_policy`, `invalid_prompt`) | Terminal; mapped to the specific policy error [CX6] |
| `400` invalid image | Terminal image error [CX6] |
| `401` | The provider's default recoverable auth error; provider auth recovery runs when configured [CX2] [CX8] |
| `404` / `403` / `400` with `model_not_found` | Mapped to a model-not-found error; no retry delay [CX6] |
| `500` | Mapped to an internal-server error; the HTTP layer retries `5xx` [CX6] |

A specific automatic client-side model switch on `model_not_found` is
**unverified**: the pinned sources map the error but this profile found no
fallback rule that changes the model on it [CX6]. `stream_idle_timeout_ms`
defaults to 300000 and `websocket_connect_timeout_ms` to 15000 [CX2].

## 7. Behavior behind a gateway

- **Base URL and provider.** `base_url`, `wire_api`, `env_key`, and the auth
  choice are provider settings; `http_headers`, `env_http_headers`, and
  `query_params` add gateway-specific request data [CX2].
- **Redirects.** Inference requests use the default client redirect policy.
  A model-catalog request with an explicit `model_catalog_url` uses a client
  that rejects redirects [CX2] [CX4].
- **Catalog.** Without an explicit URL, the catalog request is
  `{base_url}/models?client_version=<version>`; with one, the URL is used as
  given plus provider query parameters and `client_version`. The 5-second
  catalog timeout applies to both [CX4].
- **Timeouts and retries.** The idle timeout and the two retry budgets are
  in section 6; all are provider settings [CX2].
- **Transport fallback.** When the stream retry budget is exhausted on a
  WebSocket session, Codex switches to the HTTPS transport, warns, and
  resets the retry count [CX6].
- **Continuation.** An HTTP request sends the full input with
  `store: false`. On a reused WebSocket connection, Codex can send
  `previous_response_id` plus only the incremental items; when the session
  cannot continue incrementally it sends the full input instead [CX8].
- **WebSocket capability.** WebSocket use requires
  `supports_websockets = true` on the provider; otherwise the session stays
  on HTTP [CX2] [CX8].

## 8. Sources

| Tag | Address | Version | Checked |
|---|---|---|---|
| CX1 | `.github/test-matrix/adapters/codex.json` | tested 0.166.0 | 2026-12-15 |
| CX2 | `https://github.com/openai/codex/blob/rust-v0.166.0/codex-rs/model-provider-info/src/lib.rs` | rust-v0.166.0 | 2026-12-15 |
| CX3 | `https://github.com/openai/codex/blob/rust-v0.166.0/codex-rs/login/src/auth/storage.rs`, `.../codex-rs/codex-api/src/auth.rs`, `.../codex-rs/model-provider/src/bearer_auth_provider.rs` | rust-v0.166.0 | 2026-12-15 |
| CX4 | `https://github.com/openai/codex/blob/rust-v0.166.0/codex-rs/model-provider/src/models_endpoint.rs` and `.../codex-rs/codex-api/src/endpoint/models.rs` | rust-v0.166.0 | 2026-12-15 |
| CX5 | `https://github.com/openai/codex/blob/rust-v0.166.0/codex-rs/codex-api/src/sse/responses.rs`, `.../codex-rs/codex-api/src/endpoint/responses_websocket.rs`, `.../codex-rs/codex-api/src/common.rs` | rust-v0.166.0 | 2026-12-15 |
| CX6 | `https://github.com/openai/codex/blob/rust-v0.166.0/codex-rs/codex-client/src/retry.rs`, `.../codex-rs/core/src/responses_retry.rs`, `.../codex-rs/codex-api/src/api_bridge.rs`, `.../codex-rs/protocol/src/error.rs` | rust-v0.166.0 | 2026-12-15 |
| CX7 | `https://github.com/openai/codex/blob/rust-v0.166.0/codex-rs/tui/src/cli.rs`, `.../codex-rs/core/src/tools/spec_plan.rs`, `.../codex-rs/protocol/src/models.rs` | rust-v0.166.0 | 2026-12-15 |
| CX8 | `https://github.com/openai/codex/blob/rust-v0.166.0/codex-rs/core/src/client.rs`, `.../codex-rs/codex-client/src/provider.rs`, `.../codex-rs/codex-api/src/lib.rs` | rust-v0.166.0 | 2026-12-15 |
