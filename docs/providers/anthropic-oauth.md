# Anthropic OAuth (Teams/Enterprise)

The `anthropic-oauth` provider type: the Anthropic Messages wire
authenticated with a server-side OAuth bearer instead of an API key. The
proxy holds the tokens, refreshes them, and sends them as
`Authorization: Bearer` with `anthropic-beta: oauth-2025-04-20`; clients
never see them. The API-key variant of the same wire is
[Anthropic](anthropic.md) [S4, S5].

## Base address

| Part | Value | Source |
|---|---|---|
| Root | fixed `https://api.anthropic.com`; no `base_url` or `issuer` setting | S4, S5 |
| Chat | `POST https://api.anthropic.com/v1/messages` | S4 |
| Model list | `GET https://api.anthropic.com/v1/models?limit=1000` | S4 |
| API version header | `anthropic-version: 2023-06-01` | S4 |

The write path refuses a `base_url` or `issuer` on this type; the endpoints
are fixed [S5].

## Sign-in

The console starts a browser OAuth flow with PKCE `S256`. The server keeps a
32-byte `state` and a 43–128 character verifier for 15 minutes, allows one
active flow per provider, and returns the authorize URL, the redirect URI,
the flow ID and the expiry — never token material [S6, S4].

| Fact | Value | Source |
|---|---|---|
| Authorization endpoint | `https://claude.ai/oauth/authorize` | S3, S4 |
| Token endpoint | `https://platform.claude.com/v1/oauth/token`; `https://console.anthropic.com/v1/oauth/token` is interoperable | S3, S4 |
| Client ID | `9d1c250a-e61b-44d9-88ed-5944d1962f5e` (the Claude Code client) | S3, S4 |
| Scopes | `user:profile user:inference` | S3, S4 |
| PKCE | `S256`; verifier 43–128 characters | S3, S4 |
| Redirect | `http://localhost:53692/callback` for the loopback path; the paste path accepts the full callback URL, `code#state`, or a bare code | S3, S4 |
| Token body | JSON, not form-encoded | S3, S4 |
| Access token | `sk-ant-oat01-…`, `expires_in: 28800` (8 hours) | S3 |
| Refresh token | `sk-ant-ort01-…`; no documented expiry; the response may rotate it (rotation semantics **not verified**) | S3 |
| Storage | access token, refresh token and account id are sealed in the encrypted provider-token store (`access_token`, `refresh_token`, `account_id`) | S4, S8 |

The refresh is server-side and single-flight; it runs five minutes before
expiry, and a rotated refresh token is persisted with the new access token
in one transaction [S4, S6]. `invalid_grant` marks the account as requiring
a new sign-in; the tokens are not deleted, so the failure stays diagnosable
[S4, S6]. A transient refresh failure is a dispatch failure, not a re-login
requirement [S4].

Only Claude Teams or Enterprise workspaces are supported. Anthropic rejects
consumer (Free/Pro/Max) OAuth credentials outside Claude.ai and the Claude
Code CLI, and its terms prohibit consumer-plan OAuth in third-party tools
[S3]. The console shows a versioned risk notice before the first sign-in and
requires an explicit acknowledgement [S5, S6]. The proxy implements no
user-agent or client-identity cloaking [S6].

**Not verified against Anthropic's official documentation:** whether a
third-party proxy may use the Claude Code client ID; the minimal accepted
scope set; whether arbitrary localhost ports are accepted; the refresh
rotation semantics; and whether the beta header is required on every
endpoint. The research note records these as open questions OQ-1…OQ-5 [S3].

Anthropic's official OAuth documentation describes a different flow for
registered OAuth apps: authorization on `https://auth.claude.com/oauth/authorize`
and a token endpoint on `https://auth.claude.com/v1/oauth/token`, with a
client ID from the operator's OAuth app and workload-identity client
assertions [S9, S10]. The Claude Code endpoints and client ID this provider
uses are not described there [S9, S10].

## Status table

The HTTP status table is the Messages API table on the
[Anthropic page](anthropic.md#status-table); the reactions are the shared
classifier [S7]. This account type adds only the credential and refresh
behaviour:

| Condition | Meaning | Proxy reaction |
|---|---|---|
| 401 `authentication_error` | The OAuth bearer is not accepted [S1] | `client_error` → terminal; counts toward the breaker [S7]. The proxy does not force a refresh on a 401; the pre-dispatch refresh handles expiry, and a refresh rejected with `invalid_grant` surfaces a re-login-required error from the auth client [S4]. |
| 429, 5xx, transport, mid-stream | Same wire and same classes as the API-key provider [S7] | Same reactions as [Anthropic](anthropic.md#status-table): retry same with backoff, fail over, or terminal mid-stream [S7]. |
| Refresh failure before dispatch | The stored refresh token is missing, expired or rejected [S4] | The dispatch fails before an HTTP request. A missing or `invalid_grant` token requires a new sign-in; a transient failure is a dispatch failure [S4, S6]. |

## Limits and headers

The OAuth path uses the same Messages API rate-limit headers as the API-key
provider: `retry-after`, the `anthropic-ratelimit-requests-*`,
`-tokens-*`, `-input-tokens-*` and `-output-tokens-*` families [S2]. The
numeric limits and windows are the organization's usage-tier tables [S2].
The proxy reads only `Retry-After`; it does not read the
`anthropic-ratelimit-*` headers [S4].

**Not verified:** whether a Teams/Enterprise OAuth workspace has a separate
quota surface or different limits from the published API tiers. Anthropic's
public rate-limit page does not describe OAuth-specific limits [S2].

The access-token lifetime is 8 hours; the proxy refreshes five minutes
before expiry [S4]. The login flow itself lives 15 minutes, and starting a
new flow replaces the pending one [S6].

## Error response shape

The error envelope is the Messages API envelope:

```json
{
  "type": "error",
  "error": {"type": "not_found_error", "message": "…"},
  "request_id": "req_…"
}
```

[S1]

The OAuth token exchange has its own error body: the token endpoint's
`invalid_grant` is what the auth client reads to mark a re-login as required
[S4]. The proxy's inference error decoder reads `error.message` and
`error.type`; a body that does not match the envelope keeps its raw text as
the message [S4].

## Streaming events

The OAuth path is the same Messages API stream: `message_start`, per block
`content_block_start` → `content_block_delta`* → `content_block_stop`, then
`message_delta`*, `message_stop`, with `ping` anywhere and an `error` event
for a mid-stream failure [S11]. No OAuth-specific event exists. The proxy
relays the events, turns `ping` into a keepalive, and turns an upstream
`error` into a terminal error event [S4, S7].

## Sources

| ID | Source | Revision | Read |
|---|---|---|---|
| S1 | [Claude API errors](https://platform.claude.com/docs/en/api/errors) | live page; API version `2023-06-01` | 2026-12-15 |
| S2 | [Rate limits](https://platform.claude.com/docs/en/api/rate-limits) | live page; API version `2023-06-01` | 2026-12-15 |
| S3 | [`docs/research/anthropic-oauth.md`](../research/anthropic-oauth.md) | tree `995f834`; source dates in the note | 2026-12-15 |
| S4 | `internal/provider/anthropicoauth/auth.go`; `provider.go`; `internal/provider/internal/httpx/httpx.go` | tree `995f834` | 2026-12-15 |
| S5 | `internal/server/webui/providervalid.go`; `internal/server/webui/providertypes.go` | tree `995f834` | 2026-12-15 |
| S6 | [`docs/adr/ADR-022-anthropic-oauth.md`](../adr/ADR-022-anthropic-oauth.md); [`docs/api/admin.md`](../api/admin.md#providers) | tree `995f834` | 2026-12-15 |
| S7 | `internal/routing/errorclass.go`; [`docs/api/errors.md`](../api/errors.md#failure-classification) | tree `995f834` | 2026-12-15 |
| S8 | [`docs/api/admin.md`](../api/admin.md#providers); [`docs/security.md`](../security.md#api-keys-and-the-master-key) | tree `995f834` | 2026-12-15 |
| S9 | [Claude Platform OAuth](https://platform.claude.com/docs/en/manage-claude/oauth-apps/overview) | live page | 2026-12-15 |
| S10 | [OAuth endpoints and parameters](https://platform.claude.com/docs/en/manage-claude/oauth-apps/endpoints-and-parameters) | live page | 2026-12-15 |
| S11 | [Streaming messages](https://platform.claude.com/docs/en/build-with-claude/streaming) | live page; API version `2023-06-01` | 2026-12-15 |
