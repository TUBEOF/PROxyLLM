# Ollama Cloud Web Tools (`ollama-cloud-web`)

The `ollama-cloud-web` provider type: Ollama's hosted web-tool API for the
proxy's emulated `web_search` and `web_fetch`. It is a web-tool backend, not
a chat provider. It is a separate account type from
[Ollama Cloud](ollama-cloud.md)'s chat endpoint on purpose: the same key may
be entered once in each role, and the two roles are independently orderable
and revocable [S3, S6].

## Base address

| Part | Value | Source |
|---|---|---|
| Default root | `https://ollama.com` | S2, S3 |
| Web search | `POST /api/web_search` | S1, S2 |
| Web fetch | `POST /api/web_fetch` | S1, S2 |

`base_url` is optional; an empty value selects the default, and a proxy or
self-hosted root overrides it [S3, S6]. The client appends `/api/web_search`
and `/api/web_fetch` to the root [S2].

## Sign-in

| Fact | Value | Source |
|---|---|---|
| Authentication | `Authorization: Bearer <OLLAMA_API_KEY>` | S1, S2 |
| Account model | one API key per account; several keys are several accounts in the web-tool fallback lists | S3, S5 |
| Storage | the key is sealed into the encrypted provider-token store as kind `access_token`; it never enters the config | S3, S6 |
| Key required? | no; a keyless account constructs and fails at call time with the upstream error | S2, S3 |
| Quota-card cookie | optional `__Secure-session` cookie from a signed-in browser; stored separately and used only for the Quota page | S4 |
| OAuth | none | S2 |

An Ollama account with an API key is sufficient for the web-tool API
[S1, S2]. The session cookie is the fallback for the Quota card when an
account has no API key; it is not used for the web-tool calls [S4].

## Status table

This backend does not enter the chat failure classification. A failed call
moves to the next account in the family list; an empty success is remembered
and the walk continues; a non-empty success answers; if every account failed,
the last error is surfaced and the client receives the protocol-conform
`unavailable` tool result [S5]. Every failed call counts toward the circuit:
three consecutive hard failures set an account aside for 30 seconds,
doubling to a 5-minute ceiling; a success resets it [S5]. The same circuit is
what "set aside" means here.

| Status | Meaning | Proxy reaction |
|---|---|---|
| 200, `results` with entries | A successful web search | The account answers [S1, S5]. |
| 200, `title`/`content`/`links` with non-empty content | A successful web fetch | The account answers [S1, S5]. |
| 200, empty fetch content | The service answered but retrieved nothing | Treated as empty; the walk continues. If every account is empty, the client gets `url_not_accessible` [S5]. |
| 400 | Bad request: missing parameters or invalid JSON [S2] | A failure; next account; final `unavailable` [S5]. |
| 401 | Missing or invalid cloud credentials [S2] | A failure; next account; final `unavailable`; counts toward the circuit [S5]. |
| 403 | Cloud disabled, account suspended, or insufficient permission [S2] | A failure; next account; final `unavailable`; counts toward the circuit [S5]. |
| 404 | The endpoint or a referenced resource was not found [S2] | A failure; next account; final `unavailable` [S5]. |
| 413 | The request or input exceeds an endpoint's size limit [S2] | A failure; next account; final `unavailable` [S5]. |
| 429 | Too many requests: request rate or usage limit exceeded [S2] | A failure; next account; final `unavailable`; counts toward the circuit. The client does not distinguish a rate limit from an exhausted usage window and does not read `Retry-After` [S2, S5]. |
| 500, 502, 503 | Internal error, bad gateway, or service unavailable [S2] | A failure; next account; final `unavailable`; counts toward the circuit [S5]. |
| no response / client timeout | The connection failed or the 20 s client timeout expired | A failure; next account; final `unavailable` [S2, S5]. |
| no web-tool account configured | No emulator exists for the request | `unavailable` without an upstream call [S5]. |

The Ollama Cloud chat provider's 429 wording split does **not** apply here:
the web-tool client has no quota reader and the emulator pool does not use
the chat classifier, so a 429 is simply a failed account attempt [S5, S6].

## Limits and headers

| Fact | Value | Source |
|---|---|---|
| `max_results` | default 5, maximum 10 | S1 |
| Rate-limit headers | **not stated** for `/api/web_search` or `/api/web_fetch` | S1 |
| Rate-limit windows and numeric limits | **not stated** on the web-search page | S1 |
| `Retry-After` | documented generically for 429 responses, with the usage and balance endpoints named as senders; **not stated** for the web-tool endpoints | S2 |
| Proxy client timeout | 20 s per call; the emulation invocation has a 30 s budget | S5 |
| Proxy body cap | 4 MiB per response | S5 |

The proxy does not read `Retry-After` on this backend and does not retry the
same account; the next account in the configured fallback list supplies the
next attempt [S5].

## Error response shape

The Ollama error shape is a plain string property:

```json
{"error": "the request could not be completed"}
```

[S2]

The client reads `error`; a body that is not JSON or carries no error string
becomes `non-JSON error body (HTTP <status>, <bytes> bytes)` rather than
echoing the body [S2]. A 200 answer with an empty fetch payload is not an
error at the HTTP layer; the emulator decides it means "nothing retrieved"
and either walks on or returns `url_not_accessible` [S5].

## Streaming events

There is no event stream. Both endpoints return one JSON body: search
returns `results[]` with `title`, `url` and `content`; fetch returns
`title`, `content` and `links[]` [S1]. The client reads the whole body with
a 4 MiB cap [S2]. The emulated `web_search`/`web_fetch` call and its result
are synthesized by the proxy into the client's model stream; that stream is
the proxy's, not the web-tool API's [S5].

## Sources

| ID | Source | Revision | Read |
|---|---|---|---|
| S1 | [Ollama — Web search](https://docs.ollama.com/capabilities/web-search) | live page, no version selector | 2026-12-15 |
| S2 | [Ollama — Errors](https://docs.ollama.com/api/errors); `internal/tools/ollamaweb/ollamaweb.go` | live page and tree `995f834` | 2026-12-15 |
| S3 | `internal/server/providers.go`; `internal/server/webui/providertypes.go`; `internal/server/webui/providervalid.go`; [`docs/api/admin.md`](../api/admin.md#providers) | tree `995f834` | 2026-12-15 |
| S4 | [`docs/operating.md`](../operating.md#the-session-cookie) | tree `995f834` | 2026-12-15 |
| S5 | `internal/tools/ollamaweb/emulator.go`; `internal/routing/emulation.go`; `internal/routing/fallback.go` | tree `995f834` | 2026-12-15 |
| S6 | [`docs/operating.md`](../operating.md#providers-and-accounts); `internal/server/webui/providertypes.go` | tree `995f834` | 2026-12-15 |
