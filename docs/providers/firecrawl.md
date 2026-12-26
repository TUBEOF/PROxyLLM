# Firecrawl (web tools)

The `firecrawl` provider type: a web-tool backend for the proxy's emulated
`web_search` and `web_fetch`, not a chat provider. It never enters an LLM
chain; its accounts are the ordered fallback lists behind the emulation
layer [S6, S7].

## Base address

| Part | Value | Source |
|---|---|---|
| Default root | `https://api.firecrawl.dev` | S6 |
| Search | `POST /v2/search` | S1, S6 |
| Scrape (web fetch) | `POST /v2/scrape` | S2, S6 |
| Credit usage (Quota page) | `GET /v2/team/credit-usage` | S3, S6 |

`base_url` is optional; an empty value selects the default, and a
self-hosted instance or proxy sets its root [S6, S8]. The client appends the
`/v2` paths to the configured root [S6].

## Sign-in

| Fact | Value | Source |
|---|---|---|
| Authentication | `Authorization: Bearer fc-…` | S1, S6 |
| Account model | one API key per account; several keys are several accounts in the web-tool fallback lists | S7, S8 |
| Storage | the key is sealed into the encrypted provider-token store as kind `access_token`; it never enters the config | S6, S8 |
| Key required? | no; a keyless account constructs and fails at call time with the upstream error | S6 |
| OAuth | none | S6 |

The credit-usage read uses the same key; its credit counts are pointers, so
an absent field stays unknown rather than becoming zero [S3, S6].

## Status table

This backend does not enter the chat failure classification. A failed call
moves to the next account in the family list; an empty success is remembered
and the walk continues; a non-empty success answers; if every account failed,
the last error is surfaced and the client receives the protocol-conform
`unavailable` tool result [S7]. Three consecutive hard failures set an
account aside for 30 seconds, doubling to a 5-minute ceiling; a success
resets it [S8]. The same circuit is what "set aside" means in this table.

| Status | Meaning | Proxy reaction |
|---|---|---|
| 200, `success: true`, usable content | A search result set, or a scraped page with markdown | The account answers [S6, S7]. |
| 200, `success: true`, empty markdown or a page `statusCode` outside 2xx | The page could not be served; Firecrawl answers 200 and puts the target's own status under `metadata` | Treated as empty, not as an answer; the walk continues. If every account is empty, a fetch becomes `url_not_accessible`, and a search returns its empty result set [S2, S7]. |
| 200, `success: false` | The service's own failure flag on a 2xx body | A failure; next account; final `unavailable` after all fail [S6, S7]. |
| 400 | Invalid request or schema validation | A failure; next account; final `unavailable` [S5, S6]. |
| 401 | Missing, malformed or revoked token | A failure; next account; final `unavailable`; counts toward the circuit [S5, S7]. |
| 402 | Insufficient credits or billing not configured | A failure; next account; final `unavailable`; counts toward the circuit [S5, S7]. |
| 403 | The key lacks permission, or a policy check aborted the page | A failure; next account; final `unavailable`; counts toward the circuit [S5, S7]. |
| 404 | A resource or cached record was not found | A failure; next account; final `unavailable` [S5, S7]. |
| 408, 409, 413, 422 | Timeout, conflict, payload too large, unprocessable schema | A failure; next account; final `unavailable` [S5, S7]. |
| 429 | Per-plan request-rate or concurrency limit [S4, S5] | A failure; next account; final `unavailable`; counts toward the circuit. The provider documents `Retry-After`; the proxy does not wait for it or retry the same account [S6, S7]. |
| 500, 502, 503, 504 | Server, gateway, or service failure [S5] | A failure; next account; final `unavailable`; counts toward the circuit [S7]. |
| no response / client timeout | The connection failed or the 20 s client timeout expired | A failure; next account; final `unavailable` [S6, S7]. |
| no web-tool account configured | No emulator exists for the request | `unavailable` without an upstream call [S7]. |

## Limits and headers

| Fact | Value | Source |
|---|---|---|
| Rate limits | per team, per plan; measured in requests per minute | S4 |
| Concurrency limits | per plan; jobs beyond the browser ceiling wait in a queue | S4 |
| Published plan table | e.g. Free: `/scrape` 10, `/map` 10, `/crawl` 2, `/search` 10, `/agent` 2 requests per minute; paid plans scale up | S4 |
| 429 `Retry-After` | seconds until the minute's count resets, or until 00:00 UTC for a daily limit | S4, S5 |
| Credit-usage rate limit | **not stated** on the checked page | S3 |
| Proxy client timeout | 20 s per call; the emulation invocation has a 30 s budget | S6, S7 |
| Proxy body cap | 4 MiB per response | S6 |

The proxy does not read `Retry-After` on this backend and does not retry the
same account: a 429 is one failed attempt, and the walk moves to the next
account [S6, S7]. The provider's advice to back off and retry is therefore
not followed inside one account; the ordered fallback list is what supplies
the next attempt [S4, S7].

## Error response shape

Every non-2xx answer is JSON with `success: false` and a string `error`;
`code`, `details` and `jobId` are optional [S5]:

```json
{
  "success": false,
  "error": "Unauthorized: Invalid token",
  "details": "Optional structured details (only present on some errors)"
}
```

A 429 example is a body with only the error string:
`{"error": "Request rate limit exceeded. Please wait and try again later."}`
[S5]. The client reads `error`; a non-JSON body becomes the message
`non-JSON error body (HTTP <status>, <bytes> bytes)` rather than echoing the
body [S6]. A `success: false` 2xx is an error on the same path [S6].

A scrape that answers 200 for a page it could not serve is not an HTTP
error: the target's status and error note ride under `data.metadata`, and
the emulator treats empty markdown as an empty answer [S2, S7].

## Streaming events

There is no event stream. `/v2/search`, `/v2/scrape` and
`/v2/team/credit-usage` each return one JSON body, read with a 4 MiB cap
[S6]. A search with `scrapeOptions` still returns one body [S1]. The
emulated `web_search`/`web_fetch` call and its result are synthesized by the
proxy into the client's model stream; that stream is the proxy's, not
Firecrawl's [S7].

## Sources

| ID | Source | Revision | Read |
|---|---|---|---|
| S1 | [Firecrawl — Search](https://docs.firecrawl.dev/api-reference/endpoint/search) | live page, no version selector | 2026-12-15 |
| S2 | [Firecrawl — Scrape](https://docs.firecrawl.dev/api-reference/endpoint/scrape) | live page, no version selector | 2026-12-15 |
| S3 | [Firecrawl — Credit Usage](https://docs.firecrawl.dev/api-reference/endpoint/credit-usage) | live page, no version selector | 2026-12-15 |
| S4 | [Firecrawl — Rate Limits](https://docs.firecrawl.dev/rate-limits) | live page, no version selector | 2026-12-15 |
| S5 | [Firecrawl — Errors](https://docs.firecrawl.dev/api-reference/errors) | live page, no version selector | 2026-12-15 |
| S6 | `internal/tools/firecrawl/firecrawl.go` | tree `995f834` | 2026-12-15 |
| S7 | `internal/tools/firecrawl/emulator.go`; `internal/routing/emulation.go`; `internal/routing/fallback.go` | tree `995f834` | 2026-12-15 |
| S8 | `internal/server/providers.go`; `internal/server/webui/providertypes.go`; `internal/server/webui/providervalid.go` | tree `995f834` | 2026-12-15 |
