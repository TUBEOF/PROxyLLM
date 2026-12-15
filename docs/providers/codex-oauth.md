# ChatGPT / Codex (`codex-oauth`)

The `codex-oauth` provider type: the ChatGPT backend's Codex endpoint,
signed in with OAuth. The backend is not a public API; its request shape,
event names and rate-limit headers are transcribed from the open-source
`codex-rs` client at the pinned tag [S1–S9]. Any backend behaviour that the
pinned source does not state is marked **not verified**.

## Base address

| Part | Value | Source |
|---|---|---|
| Backend root | fixed `https://chatgpt.com/backend-api`; not operator configuration | S11 |
| Chat | `POST https://chatgpt.com/backend-api/codex/responses` | S10, S11 |
| Model list | `GET https://chatgpt.com/backend-api/codex/models?client_version=<semver>` | S7, S10 |
| OAuth issuer | operator-supplied `issuer`, required; e.g. `https://auth.openai.com` | S11, S12 |
| Backend root constant in `codex-rs` | `https://chatgpt.com/backend-api/codex` (the `/models` path is appended) | S6, S7 |

The model catalog is gated on `client_version`: the type setting overrides
the built-in pin (`0.163.0`), and a stale or unknown value is answered with
an empty catalog, which the sync records as a skip instead of deleting model
rows [S9, S10, S11]. **Not verified** against the pinned sources: an absent
`client_version` is recorded as a 400 by the provider's live observation
[S10]. The Responses request always carries `stream: true` and `store: false`;
the backend has no non-streaming mode, so a client's non-streaming request
is dispatched streamed and assembled [S5, S10].

## Sign-in

The console starts the RFC 8628 device flow. One flow per account, a second
start replaces the first, and a flow expires after 15 minutes [S10, S2].

| Fact | Value | Source |
|---|---|---|
| Device-code request | `POST {issuer}/api/accounts/deviceauth/usercode` with `{"client_id": "…"}` | S2, S10 |
| Device-code answer | `device_auth_id`, `user_code`, `interval` (a string of seconds) | S2 |
| Poll | `POST {issuer}/api/accounts/deviceauth/token` with `{"device_auth_id","user_code"}`; 403/404 means pending, success returns `authorization_code`, `code_challenge`, `code_verifier` | S2 |
| Verification page | `{issuer}/codex/device` | S2, S10 |
| Code exchange | `POST {issuer}/oauth/token`, redirect `{issuer}/deviceauth/callback`, form-encoded grant; the refresh grant is JSON | S1, S2, S10 |
| Client ID | `app_EMoamEEZ73f0CkXaXp7hrann` (the codex CLI client) | S1 |
| Scopes | `openid profile email offline_access api.connectors.read api.connectors.invoke` | S1, S10 |
| Token storage | access, id and refresh tokens are sealed in the encrypted provider-token store (`access_token`, `id_token`, `refresh_token`) | S10, S12 |
| Refresh | single-flight; a successful rotation is reused for 8 minutes; the access token is refreshed 5 minutes before its stamped 15-minute expiry | S10, S1 |
| Failure | a rejected or missing refresh token surfaces a re-login-required error; the operator signs in again | S10 |

The device flow is the catalogue's `oauth_flow: "device"`; an account with no
token shows "sign-in required" and is excluded from routing [S11, S12]. A
404 on the device-code request is reported as device login disabled, not
retried [S10, S2].

The backend is not documented as a public API. Its request and event shapes
come from `codex-rs` at `rust-v0.166.0`, not from a vendor API reference
[S1–S9]. **Not verified:** backend behaviour beyond what those sources
state, including any undocumented status code or error wording.

## Status table

The backend publishes no public status table; the statuses below are the
OpenAI error-code conventions that `codex-rs` handles [S8] plus the shared
classifier's reading [S13].

| Status | Meaning | Proxy reaction |
|---|---|---|
| 400 | Invalid request. Observed 400s for malformed Responses bodies use a flat `detail` string; examples are `{"detail":"Stream must be set to true"}` and `{"detail":"Store must be set to false"}` [S10, S14] | `client_error` → terminal. A 400 whose message matches a classifier capability-gap or context-window marker becomes `capability_gap` or `context_window_exceeded` → fail over [S13]. |
| 401 | The OAuth bearer is missing or not accepted [S15] | `client_error` → terminal; counts toward the breaker [S13]. A refresh rejected with `invalid_grant` is a re-login-required error before dispatch, not an HTTP 401 [S10]. |
| 403 | The credential is not permitted [S15] | `client_error` → terminal; counts toward the breaker [S13]. |
| 404 | Model or resource not found [S15] | `client_error` → terminal [S13]. |
| 429 | Rate limit exceeded; `codex-rs` also recognises `slow_down` [S8] | `rate_limit` → retry the same provider with backoff, honoring `Retry-After` when present; fail over on budget exhaustion [S13]. |
| 500, 502, 503, 504 | Server-side failure or overload; `codex-rs` recognises `server_is_overloaded` [S8] | `server_error` → retry the same provider with backoff, fail over on budget exhaustion [S13]. |
| other 4xx | Any remaining client rejection | `client_error` → terminal [S13]. |
| no response | The request never reached the backend, or the connection failed after it went out | `network` or `transport`: a failed dial retries the same provider, an unresolvable name or rejected certificate fails over at once; a sent request with no response retries the same provider, then fails over [S13]. |
| any status after the first streamed block | Mid-stream failure | Terminal: never retried, never swapped [S13]. |

`codex-rs` parses a wider body-code vocabulary than the proxy's two-tier
classifier: `rate_limit_exceeded`, `slow_down`, `server_is_overloaded`,
`insufficient_quota`, `credit_balance_exhausted`,
`organization_spend_limit_exceeded`, `project_spend_limit_exceeded`,
`context_length_exceeded`, `usage_not_included`, `model_not_found`,
`flex_unavailable`, `invalid_prompt`, `cyber_policy`, `bio_policy` and
`misalignment_policy_violation` [S8]. The proxy reads only
`rate_limit_exceeded`, `server_error`, `content_filter` /
`content_policy_violation`, `insufficient_quota` and
`context_length_exceeded`; every other code falls through to the status
table [S13]. A body code that arrives only inside a `response.failed` event
is mid-stream and therefore terminal regardless of its class [S13, S8].

## Limits and headers

The backend reports rate limits on live `/codex/responses` traffic; there is
no usage endpoint [S4, S10].

| Header family | Meaning | Source |
|---|---|---|
| `x-codex-primary-used-percent`, `-window-minutes`, `-reset-at` | the primary window: used percent, length in minutes, reset in Unix seconds | S4 |
| `x-codex-secondary-used-percent`, `-window-minutes`, `-reset-at` | the secondary window | S4 |
| `x-<limit-id>-primary-*`, `x-<limit-id>-secondary-*`, `x-<limit-id>-limit-name` | additional limit families, keyed by the backend's limit id | S4 |
| `x-codex-credits-has-credits`, `-unlimited`, `-balance` | credit balance facts | S4 |
| `codex.rate_limits` SSE event | the same window and credit facts on the stream | S4, S8 |

The provider parses these headers and the stream event into the account's
usage snapshot for the Quota page; routing does not use them [S10, S12].
The window lengths and reset instants are whatever the backend reports; the
pinned source states no fixed values [S4]. **Not verified:** any fixed
numeric limit or window length.

`Retry-After` is parsed from a non-2xx HTTP response by the shared transport
[S10]. A `response.failed` event may carry retry advice in its `error.headers`
or a "try again in …" message, which `codex-rs` reads [S8]; the proxy's
mid-stream path is terminal and does not act on it [S13].

## Error response shape

A non-2xx response may use the OpenAI envelope:

```json
{"error": {"message": "…", "type": "…", "param": null, "code": "…"}}
```

[S15]

The observed 400 from this backend is a flat `detail` object instead:

```json
{"detail": "Stream must be set to true"}
```

[S10, S14]

The proxy's error decoder reads `error.message`, `error.type` and a string
`error.code`; a `detail` body does not match that envelope, so its raw text
is kept as the message [S10]. The message is relayed, never rewritten.

A mid-stream failure arrives as a `response.failed` event whose
`response.error` carries `code` and `message`, or as a flat `error` event
with `code`, `message` and `param` [S9, S8]. The proxy decodes both into a
terminal error event [S10, S14].

## Streaming events

The stream is SSE with named events [S9, S14]. The event family the proxy
decodes is:

| Event | Handling |
|---|---|
| `response.created` | start; the response snapshot carries the id and model |
| `response.in_progress` | redundant snapshot; skipped |
| `response.output_item.added` | opens a text, thinking or tool-call block |
| `response.content_part.added` | redundant; skipped |
| `response.output_text.delta` | text delta |
| `response.reasoning_summary_text.delta` | thinking delta |
| `response.function_call_arguments.delta` | tool-input delta |
| `response.output_text.done`, `response.content_part.done`, `response.function_call_arguments.done`, `response.reasoning_summary_text.done`, `response.reasoning_summary_part.added/done` | redundant snapshots; skipped |
| `response.output_item.done` | closes the block |
| `response.completed`, `response.incomplete` | terminal: stop reason and usage, then done |
| `response.failed` | terminal error from the snapshot's error object |
| `error` | terminal error from the flat `{code,message,param}` object |
| `codex.rate_limits` | rate-limit snapshot for the Quota page |
| any other event | passed through as a comment, never a failure |

[S14, S9, S4]

There is no non-streaming mode: the provider always sends `stream: true` and
assembles the events for a non-streaming caller [S10, S5]. Once a block has
been sent, a stream failure is terminal and the request is never retried or
swapped [S13].

## Sources

| ID | Source | Revision | Read |
|---|---|---|---|
| S1 | [codex `login/src/auth/manager.rs`](https://github.com/openai/codex/blob/rust-v0.166.0/codex-rs/login/src/auth/manager.rs) | tag `rust-v0.166.0` | 2026-12-15 |
| S2 | [codex `login/src/device_code_auth.rs`](https://github.com/openai/codex/blob/rust-v0.166.0/codex-rs/login/src/device_code_auth.rs) | tag `rust-v0.166.0` | 2026-12-15 |
| S3 | [codex `login/src/auth/default_client.rs`](https://github.com/openai/codex/blob/rust-v0.166.0/codex-rs/login/src/auth/default_client.rs) | tag `rust-v0.166.0` | 2026-12-15 |
| S4 | [codex `codex-api/src/rate_limits.rs`](https://github.com/openai/codex/blob/rust-v0.166.0/codex-rs/codex-api/src/rate_limits.rs) | tag `rust-v0.166.0` | 2026-12-15 |
| S5 | [codex `codex-api/src/common.rs`](https://github.com/openai/codex/blob/rust-v0.166.0/codex-rs/codex-api/src/common.rs) | tag `rust-v0.166.0` | 2026-12-15 |
| S6 | [codex `model-provider-info/src/lib.rs`](https://github.com/openai/codex/blob/rust-v0.166.0/codex-rs/model-provider-info/src/lib.rs) | tag `rust-v0.166.0` | 2026-12-15 |
| S7 | [codex `model-provider/src/models_endpoint.rs`](https://github.com/openai/codex/blob/rust-v0.166.0/codex-rs/model-provider/src/models_endpoint.rs) | tag `rust-v0.166.0` | 2026-12-15 |
| S8 | [codex `codex-api/src/sse/responses_error.rs`](https://github.com/openai/codex/blob/rust-v0.166.0/codex-rs/codex-api/src/sse/responses_error.rs); [`error.rs`](https://github.com/openai/codex/blob/rust-v0.166.0/codex-rs/codex-api/src/error.rs) | tag `rust-v0.166.0` | 2026-12-15 |
| S9 | [`docs/research/codex-model-catalog.md`](../research/codex-model-catalog.md) | tree `995f834`; re-read against `rust-v0.166.0` and `rust-v0.177.1` | 2026-12-15 |
| S10 | `internal/provider/codex/codex.go`; `complete.go`; `auth.go`; `deviceflow.go`; `ratelimit.go` | tree `995f834` | 2026-12-15 |
| S11 | `internal/server/providers.go`; `internal/server/webui/providertypes.go`; `internal/server/webui/providervalid.go` | tree `995f834` | 2026-12-15 |
| S12 | [`docs/operating.md`](../operating.md#providers-and-accounts); [`docs/api/admin.md`](../api/admin.md#providers) | tree `995f834` | 2026-12-15 |
| S13 | `internal/routing/errorclass.go`; [`docs/api/errors.md`](../api/errors.md#failure-classification) | tree `995f834` | 2026-12-15 |
| S14 | `internal/translate/openai/responses-stream.go`; `testdata/golden/openai-codex/responses-request.meta.json` | tree `995f834`; live observations recorded 2026-10-17 | 2026-12-15 |
| S15 | [openai/openai-openapi `openapi.yaml`](https://github.com/openai/openai-openapi/blob/73e5f9e04696bb074c9a1bc9e8b0e28b920f7270/openapi.yaml) | OpenAPI title version 2.3.0, commit `73e5f9e` | 2026-12-15 |
