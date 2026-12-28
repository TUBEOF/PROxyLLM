# Admin API

The console's backend: `/api/admin/`, JSON, session-authenticated. It is
the same API the operator's browser talks to, so anything the console can
do can be scripted with a session cookie and a CSRF token.

## Authentication

The whole subtree is mounted **only when a master key is configured**.
Without one, every `/api/admin/*` request answers the uniform
`401 {"error":"unauthorized"}` — never a 404, because the difference
would reveal whether the console exists at all.

| Route | Gate |
|---|---|
| `POST /bootstrap` | none — first admin only |
| `POST /login` | none |
| everything else | session cookie + CSRF on mutations |

**Sessions.** The cookie is `id` (`__Host-id` when the request arrived over
TLS): `HttpOnly`, `SameSite=Strict`, non-persistent, and only its SHA-256
hash is stored. A session lives 30 minutes idle and 12 hours absolute; the
clock runs server-side, and every authenticated request — including an SSE
connect — refreshes the idle window. A login always mints a fresh session
ID.

**CSRF.** Mutations (`POST`, `PUT`, `PATCH`, `DELETE`) require
`X-CSRF-Token: <random>.<base64url HMAC>`, and the random half also rides a
non-`HttpOnly` `csrf` cookie the console reads. On a mutation the checks
run in this order: a *present* `Content-Type` must be `application/json`
(415 otherwise — an absent header is legal); a *present* `Origin` must match
the host exactly (403); then the token itself (403). Every authenticated
response carries a freshly issued `X-CSRF-Token` header, so a page refresh
recovers the token without a new login. GET routes need no CSRF header.

**Errors.** `{"error":"<message>"}`. A store miss is `404 not found`, a
validation refusal `400 invalid input`, anything else `500 internal error`.
Request bodies are capped at 1 MiB and decoded **strictly**: an unknown
field is a `400`, so a typo'd key can never be silently dropped. A session
failure of any kind answers the same `401 unauthorized`.

**Live apply.** No admin write needs a restart. Provider and type-settings
writes reload the provider set (and the router's aliases), rule writes
reload routing, strategy and fallback writes swap the live values, and the
model-sync configuration is re-read on every scheduler tick. Reload hooks
run only after a successful write, and a failed re-read keeps the last
known-good live state — a transient store error can never de-route a
running proxy.

## Sessions and account

| Route | Notes |
|---|---|
| `POST /bootstrap` | `{"username","password"}`; 4 KiB body cap. Creates the first admin and logs in. `409 bootstrap unavailable` when an admin already exists — the check and the insert run in one transaction, so the zero-admin window cannot be raced. |
| `POST /login` | `{"username","password"}`. Unknown username and wrong password answer the same `401` *and* cost the same time (an unknown user is verified against a never-matching hash), so the response cannot be used to enumerate admins. |
| `POST /logout` | Session + CSRF — a logout is a mutation. Deletes the session and clears both cookies. Answers `200` with an empty body. |
| `GET /me` | `{"username":"…"}` for the session's admin. A session whose admin row is gone answers `401`, never `404`. |
| `PUT /password` | `{"current_password","new_password"}`; the new password must be at least 8 characters. Every rejection path costs two hash verifications, so a `400` cannot distinguish "wrong current password" from "too short". On success it revokes **every other session of this admin**; the requesting session survives. |

## Providers

| Route | Notes |
|---|---|
| `GET /providers` | `{"providers":[{"id","type","name","config"}]}`, `[]` when empty. |
| `PUT /providers/{id}` | `{"type","name","config","api_key","usage_cookie"}`, upsert. A non-empty `api_key` is sealed into the encrypted token store as kind `access_token` — it never enters `config`. Secrets in `config` are refused by the store. A `custom-openai` row's tag is required and fixed: a config blob without one is `400`, a blob carrying a different tag than the stored one is `400`, and one without a tag keeps the stored tag. The save reserves the tag the custom-provider form does (fixed-type tags, other custom providers' tags, additional names) and equally checks a submitted `tag_names` list; a create whose tag another custom row already claims answers `409`. A blob without `tag_names` or `logo_image` keeps the stored list and image — a blob that carries `tag_names` is collision-checked too. `usage_cookie` follows **presence, not value**: absent keeps the stored cookie (an API-key rotation must not drop it), `""` clears it, a value sets or replaces it — and a cookie on a type that never reads one (anything but the ollama.com types) is `400`. Type and config are validated (see [validation](#provider-config-validation)). |
| `PUT /providers/{id}/enabled` | `{"enabled":true|false}` — the pool switch. A disabled account is not constructed into the live registry at all: no routing, no chain expansion of its type, no health tracking, no model sync, no web-tool emulation pool. Its rows stay, so re-enabling restores it whole. The provider set is reloaded after the write; an unknown id is `404`. |
| `DELETE /providers/{id}` | Cascades the account's tokens and model rows in one transaction, drops any in-flight OAuth flow for it, reloads providers. Deleting the last row of a custom provider also deletes its uploaded logo file. |
| `POST /providers/{id}/oauth/start` | Starts the flow for the provider's type and answers `{"flow","status",…}`, no token material. `codex-oauth` (`flow: "device"`): `{"user_code","verification_url","interval_seconds"}`; one flow per account, a second start replaces the first, a flow expires after 15 minutes. `anthropic-oauth` (`flow: "paste"`, ADR-022): `{"flow_id","authorize_url","redirect_uri","expires_at"}`; open the authorize URL, then complete with the pasted callback. `400` for a non-OAuth type; `502` when the flow cannot start. |
| `POST /providers/{id}/oauth/poll` | Device flow only: one issuer round trip per call. `{"status":"pending"}` or `{"status":"approved","account_id":"…"}` — on approval the tokens are already stored and the flow is gone (the auth code is single-use). `400` when no flow is active or for a paste flow, `502` on a terminal failure. |
| `POST /providers/{id}/oauth/complete` | Paste flow only: `{"flow_id","input"}` where input is the full callback URL, `code#state`, or a bare code. The server validates the state against the pending flow and exchanges the code; answers `{"status":"approved","account_id":"…"}`. `400` for an unknown/expired flow or a state mismatch (the flow is consumed either way), `502` when the issuer rejects the exchange. |
| `POST /provider-types/{type}/risk-ack` | Acknowledges the type's versioned risk notice (`risk_ack:<type>` in the config KV, value = the current version). `400` for a type without a notice; `404` for an unknown type. |
| `DELETE /provider-types/{type}/risk-ack` | Clears the acknowledgement, re-opening the warning. |

### Custom providers

An OpenAI-compatible endpoint is a provider of its own: its address, logo,
tag and capability pins live in the provider row's config, never in the
shared `custom-openai` type settings. The catalogue hides that type; these
routes create and edit one provider per endpoint. Rows sharing a tag are the
same provider — the first is its display row, the rest are its keys. The
model sync reads the provider's list from `GET <endpoint>/models`; a failed
read skips the provider with the reason in `POST /model-sync/run`'s
`last_run`, and models added by hand stay in place.

The card mark is an uploaded raster image (`logo_image`) or the operator's
short text mark (`logo`); with neither, the console renders its default
provider mark.

| Route | Notes |
|---|---|
| `POST /custom-providers` | `{"name","endpoint","api_key","logo","tag","capabilities"}`; the server mints the provider ID. `name` and `endpoint` are required; an empty `tag` is derived from the name (lowercase letters, digits and hyphens). `api_key` is optional and lands in the encrypted token store as kind `access_token`, never in the config. A tag already used by another custom provider or reserved by a fixed provider type is `400`, as is an endpoint the private-address guard refuses. Answers `{"provider":{…}}`. |
| `GET /custom-providers/{id}` | `{"provider":{…},"settings":{"endpoint","tag","tag_names","logo","logo_image","capabilities"},"accounts":[…]}`. `accounts` lists every key of the provider (the rows sharing its tag) with `has_credential` and `enabled`. A row whose own config has no endpoint displays the shared type settings endpoint here. A missing or non-custom row is `404`. |
| `PUT /custom-providers/{id}` | `{"name","endpoint","tag","logo","capabilities","api_key"}` — the same validation as create, applied to every key of the provider; the addressed row takes the new name. The tag is fixed at creation: a different one is `400`, an absent one keeps the stored tag. The additional names and the uploaded image are managed by their own routes and survive a settings save. A non-empty `api_key` rotates that row's credential. |
| `PUT /custom-providers/{id}/tag-names` | `{"tag_names":["…"]}` — the provider's additional model-ID prefixes, applied to every key of the provider. Each name is shaped like a tag (lowercase letters, digits, hyphens, at most 64 characters), at most eight are allowed, and a name already used by another provider (its main prefix or one of its additional names) is `400`. A name routes a request exactly like the provider's tag; see [additional names](#additional-names). |
| `POST /custom-providers/{id}/accounts` | `{"name","api_key"}` — adds one key: a new provider row carrying the provider's config and its own encrypted credential. An empty name uses the provider's name. Answers `{"account":{…}}`. |
| `POST /custom-providers/{id}/logo` | `{"data":"<base64>"}` — the card image. PNG, JPEG or WebP, at most 200 KiB, decided from the bytes and never from the file name; SVG, GIF and anything larger are `400`. JSON+base64 rather than multipart, because the CSRF layer admits `application/json` on mutations. The body is capped at 300 KiB (the base64 form of the largest image plus the JSON envelope). The server stores the image in its data directory as `logos/<provider-id>-<nonce>.<ext>` — the request never names a file — writes that file name into every key's config as `logo_image`, and replaces a previous image. Answers `{"logo_image":"…"}`. |
| `GET /custom-providers/{id}/logo` | The stored image with its own `Content-Type` and `Cache-Control: no-store`. Session-gated like every admin route, so the console's `<img>` rides the session cookie. `404` when the provider has no image. |
| `DELETE /custom-providers/{id}/logo` | Clears `logo_image` from every key's config and deletes the file. Answers `{"ok":true}`. |

### Additional names

A provider — a fixed type or a custom provider — may answer to up to eight
alternative model-ID prefixes. A request for `<name>/<model>` routes exactly
like `<tag>/<model>`: same model resolution, capabilities and accounts, while
the response echoes the name the client typed. The names are independent of
model aliases and never appear in `/v1/models` or on the Models page. A name
may not equal any provider's main prefix (its own included) or another
provider's additional name, and a provider's main prefix may not equal an
existing additional name — the save is refused with `400` instead of
resolving a collision to a winner. Changing or removing a name changes what
existing clients can call; the names live on the provider's page.

## Provider types

| Route | Notes |
|---|---|
| `GET /provider-types` | The catalogue: type, tag, label, description, kind (`llm` / `web_tool`), auth kind, the OAuth flow (`device` / `paste`) for OAuth types, `risk_notice` + `risk_notice_version` + the computed `risk_acknowledged`, form field descriptors, and the type's default capability pins. `tag` is the type's fixed model-identity prefix (its synced models import as `<tag>/<model>`). A `web_tool` type is a web-tool backend, not a chat provider. `custom-openai` is deliberately absent: custom providers are created per endpoint through [their own routes](#custom-providers). |
| `GET /provider-types/{type}` | `{"settings": <blob or null>, "accounts":[…]}`. Each account carries `has_credential` (a presence probe — the secret itself never leaves the store), `enabled` (the pool switch) and, for the ollama.com types, `has_usage_cookie`. An unknown type is `404`, never an empty form; a type hidden from the catalogue (custom-openai) is refused alike. |
| `PUT /provider-types/{type}/settings` | `{"settings": {…}}` — the type-wide shared settings every account of that type inherits (account fields win per key). Validated like an account config. Reloads providers *and* settings, because type settings may carry aliases. The additional names are managed by their own route and survive a settings save. |
| `PUT /provider-types/{type}/tag-names` | `{"tag_names":["…"]}` — the type's additional model-ID prefixes. Each name is shaped like a tag (lowercase letters, digits, hyphens, at most 64 characters), at most eight are allowed, and a name already used by another provider (its main prefix or one of its additional names) is `400`. The save reloads the live routing map, so the names resolve on the next request. See [additional names](#additional-names). |
| `POST /provider-types/{type}/accounts` | `{"name","api_key","config","usage_cookie"}`; the server mints the account ID. The name is required; an OAuth type refuses an API key and an API-key type requires one (an explicit empty `config` object is legal for a keyless local endpoint); a type hidden from the catalogue is `404`. `usage_cookie` is stored under its own token kind so rotating the API key never touches the scrape credential. Answers `{"account":{…}}`. |

## Models

| Route | Notes |
|---|---|
| `GET /models` | `{"models":[{"id","provider_id","name","capabilities","compat","priority","origin"}]}`. `origin` is the provenance badge: `manual` or `synced`. |
| `PUT /models/{id...}` | The wildcard captures the full multi-segment model ID. **Presence, not value, is the signal for `compat`**: an absent field keeps the stored blob, an explicit one replaces it. The compat blob accepts only the row facts `context_window` (non-negative integer) and `max_tokens_clamp` (non-negative integer, `null` refused); any other key is a `400` policy override with no writer. The write is operator authorship: the row becomes `manual`, which keeps the sync's hands off it unless its ID is an upstream model ID (then the next sync re-adopts it as `synced`). An unknown `provider_id` is a deterministic `400`, never a database error string. A `provider_id` naming a `web_tool` account is refused the same way — an emulator backend cannot serve a chat model. |
| `DELETE /models/{id...}` | `404` for an unknown ID. |
| `POST /models/test/{id...}` | One minimal round trip against the model's provider: 16-token budget, 15 s timeout. The client requests no stream; a streaming-only backend (ChatGPT/Codex) is served by an internally streamed round trip assembled into one response. `{"ok","latency_ms","reply","error","request","detail"}` — `ok:false` is still HTTP 200, because the request itself succeeded in reaching the provider. `request` is the wire body that went out, redacted and bounded, present on success too (empty when the provider renders no preview); `detail` carries the upstream's own account of a failure — `http_status` (0 when no response arrived), the decoded `type`/`code`, and the redacted `message`. Answers `404 model test is not wired` when the server runs without a master key. |
| `GET /model-fallbacks` | `{"fallbacks":[{"model","targets"}]}` — every saved list, `[]` when none, ordered targets inside each group. `?model=<id>` answers one source as `{"model","targets"}`; a source with no saved list reads as `[]`, never `null`. |
| `PUT /model-fallbacks` | `{"model","targets":[…]}` replaces the source's ordered list in one transaction; an empty list clears it. The relation is one-way (A→B does not create B→A). Refused as `400`: an unknown source or target model, a target on the source's own provider (one fixed type, or custom rows sharing a tag), the source itself, or more than 8 targets. Reloads the live router. |
| `GET /model-fallbacks/matches` | `{"matches":[{"model","targets"}]}` — the console's suggestions, computed from the model rows on every read and never stored: a model is listed with the models carrying exactly the same wire name on another provider, where its account is enabled, holds a credential and is no `web_tool` backend. Accounts of one provider (one fixed type, or custom rows sharing a tag) never suggest each other. Sources without a match are omitted; no match reads as `[]`. A saved link whose target does not match stays stored and is rendered as unavailable from the `GET /model-fallbacks` list. |

## Routing

| Route | Notes |
|---|---|
| `GET /routing` | `{"rules":[{"id","match_model","chain","priority","enabled","strategy"}]}`. An empty `strategy` inherits the global default. |
| `PUT /routing/{id}` | Chain entries must resolve to an account ID or a known provider *type*; a `web_tool` account in a chat chain is refused — it would be a guaranteed skip. On success the live router is reloaded. |
| `DELETE /routing/{id}` | |
| `GET /routing-strategy` / `PUT /routing-strategy` | The global default: `round_robin` (default) or `fill_first`. Anything else is `400`. Swaps live. |

## Capability fallbacks and model sync

| Route | Notes |
|---|---|
| `GET /capability-fallbacks` | `{"vision":[model ids],"web_search":[account ids],"web_fetch":[account ids]}` — three ordered lists, no envelope. Never `null`. |
| `PUT /capability-fallbacks` | Entries are validated: vision entries must be existing model rows, web entries existing `web_tool` accounts. The web lists set the account order of the emulation pool; the vision list names the models that describe images (see [routing and fallbacks](../routing-and-fallbacks.md)). Reloads live. |
| `GET /model-sync` | `{"enabled","interval_hours"}`, where `interval_hours` defaults to 24 and `enabled` to true. `enabled` and the interval take effect without a restart: the scheduler re-reads them per tick. |
| `PUT /model-sync` | Both fields are optional; each present field is written independently. A non-positive interval is `400` (a ticker cannot run on it). |
| `POST /model-sync/run` | Runs one synchronous pass — the console's "Sync now". Answers `{"last_run":{…}}` with per-account counts and the reason an account was skipped. |

## API keys

| Route | Notes |
|---|---|
| `POST /keys` | `{"name"}` → `{"id","key"}`. **The only response that ever contains an API key**: the secret is generated, stored as a one-way keyed hash and returned once. A whitespace-only name is `400`. |
| `GET /keys` | `{"keys":[{"id","name","key_prefix","created_at","last_used_at"}]}` — current keys only, newest first; non-secret columns only. A key list, not a recovery surface. |
| `POST /keys/{id}/regenerate` | Mints a fresh secret for the SAME row (same id and name) and returns `{"id","key"}` exactly once. The old secret stops verifying immediately. |
| `DELETE /keys/{id}` | Hard-deletes the row. The secret stops verifying immediately; only current keys are listed. Historical log rows keep the key id. |
| `POST /keys/{id}/revoke` | Compatibility alias for the hard delete — there is no soft-deleted state. |

## Observability

`GET /usage?from=YYYY-MM-DD&to=YYYY-MM-DD` — daily aggregates per client
key, provider and model: requests, failures, input/output/cache-read
tokens. Both bounds are required and inclusive. No display names: the only
consumer aggregates numbers, and resolving names would cost two config
reads per poll.

`GET /overview` — the dashboard's single poll: `generated_at`, the last 14
UTC days of `usage` rows, and today's totals.

### Statistics

`GET /stats` — the aggregate view over `request_logs`. Range bounds are
required unix seconds; both are inclusive and the range may cover at most
1000 buckets of the chosen size (a wider range answers `400` — narrow it or
use `day` buckets). Aggregation, percentiles, buckets and breakdowns run in
PostgreSQL over indexed scans (a session temp table materializes the
normalized range once); the proxy never loads the range into process memory.
The handler validates every parameter and answers `400 invalid …` on a
malformed one.

| Parameter | Default | Notes |
|---|---|---|
| `since`, `until` | required | unix seconds, inclusive; `since <= until` |
| `bucket` | `hour` | `hour` or `day`, aligned to UTC boundaries (`start` inclusive, `end` exclusive) |
| `provider_id`, `model` | `""` | exact match on the asked provider account and requested model |
| `served_model` | `""` | exact match on the resolved wire model (only rows where it was recorded match) |
| `client_key_id`, `protocol` | `""` | exact filter |
| `status` | `0` | exact HTTP status |
| `status_class` | `""` | `1xx`–`5xx` |
| `tool` | `""` | `client` (client tool calls > 0), `web_search`, `web_fetch`, `web` (either web tool), `any` (client or web) — rows where the counter was not recorded do not match |
| `limit` / `offset` | 100 / 0 | paginates each breakdown list; `limit` must be 1–500 (values above 500 are capped, 0 or negative is `400`); negative `offset` is `400` |

The response carries `since`, `until`, `bucket`, `limit`, `offset`, and:

- `totals` — an aggregate object (the same shape as each bucket and each
  breakdown entry): `requests`, `failures` (status ≥ 400 or a recorded
  error), `error_rate` (`failures / requests`, `null` when there are no
  requests), `tokens`, `cost`, `ttft_ms`, `latency_ms`, `generation_ms`,
  `throughput` and `tools`.
- `buckets` — one entry per non-empty UTC bucket in ascending `start` order,
  with `start`, `end` and the aggregate fields. Empty intervals are omitted
  (a gap means no requests), never zero-filled.
- `breakdowns` — `models`, `providers` (account id), `keys` (client key id),
  `protocols` and `error_classes`, each `{entries, total}`. Entries are
  ordered by `requests` descending then key ascending, and paged by
  `limit`/`offset`. An empty/unrecorded key serializes as `key: null`.
  `error_classes` covers failed requests only; an old failure whose class was
  not recorded has `key: null`. The error-class vocabulary is the routing
  failure classification: `rate_limit`, `server_error`, `content_filter`,
  `insufficient_quota`, `client_error`, `capability_gap`,
  `context_window_exceeded`, `transport`, `network`, `client_abort` and
  `stream_error`. The recorded class follows terminal-outcome precedence:
  abandonment is `client_abort`, a mid-stream failure is `stream_error`,
  then the terminal failed attempt's class, then the HTTP-status fallback.

Every metric that was not recorded is explicit: a total is `null` when no
row recorded it, a percentile is `null` when there are no samples, and the
sibling counters report `*_recorded` / `*_missing` (tokens, tools, TTFT,
generation), `priced_requests` / `unknown_price_requests` /
`incomplete_price_requests` / `missing_usage_requests` (cost).
`usage_recorded` counts rows whose usage JSON carries both `input_tokens`
and `output_tokens` (an upstream usage object was reported); `usage_missing`
counts the rest (including failed rows whose usage JSON is `{}`).

`tokens` sums input/output/cache-read from the recorded `usage` object. The
cache-creation, reasoning and web-tool counters read the tracking columns;
only rows written before the tracking columns existed
(`tracking_metrics_version = 0`) fall back to their recorded `usage` JSON
(`cache_creation_input_tokens`, `reasoning_tokens`, `web_search_requests`,
`web_fetch_requests`) when the column is NULL. New rows
(`tracking_metrics_version = 1`) are authoritative: an omitted counter is
`NULL`/`null` and counted in `*_missing`, never resurrected from legacy usage
JSON or fabricated as zero, while an explicit upstream zero (for example
Anthropic's required zero detail objects) is stored and counted as a
recorded `0`.

`ttft_ms` is measured from stream setup immediately before upstream
dispatch (after decoding and routing, not from surface receipt) to the first
content event of a streamed answer; an empty delta is not content, thinking
deltas and tool-input deltas are, and a tool/server-tool block start counts
without waiting for its input delta. Non-streaming rows record no TTFT.
`generation_ms` is the stream latency after that first content event minus
TTFT (`ttft + generation = latency` for a streamed row); `latency_ms` is the
whole request. Percentiles use nearest-rank (`ceil(p/100 × n)`). `throughput`
reports `output_tokens_per_second` = summed output tokens divided by summed
`generation_ms` over rows with a positive recorded generation time and a
recorded usage (`based_on_requests` / `excluded_requests` say how many rows
contributed); `basis` is `output_tokens_per_second_over_generation_time`.

`cost` is an estimate, never an invoice: `currency: "USD"`,
`is_estimate: true`, `basis: "current_price_table"`. Each row's recorded
usage is priced against the **current** `model_pricing` table at query time,
so a price edit applies retroactively to every matching row; no historical
price is stored or invented. Input tokens are normalized per wire before the
input rate is applied:

- `exclusive` (Anthropic: total_input = cache_read + cache_creation +
  input_tokens): billed input = `input`.
- `inclusive_read` (OpenAI Chat, Ollama: input includes cached reads):
  billed input = `max(input − cache_read, 0)`.
- `inclusive_read_write` (OpenAI Responses: input includes cached reads and
  cache writes): billed input = `max(input − cache_read − cache_creation, 0)`.

The wire semantics are documented at
https://platform.claude.com/docs/en/build-with-claude/prompt-caching
(Anthropic), https://developers.openai.com/api/docs/guides/prompt-caching
(OpenAI) and https://docs.ollama.com/api/usage (Ollama), accessed 2026-12-28.
Each new request row stores `usage_input_cache_scope`; pre-v12 rows derive it
from their provider type. An unknown scope with cache tokens present counts
in `incomplete_price_requests` rather than guessing. The full formula is
`(billed_input × input_rate + output × output_rate + cache_read ×
cache_read_rate + cache_creation × cache_creation_rate) / 1,000,000`, with
reasoning tokens included in output tokens (never billed twice; Anthropic
thinking pricing and the OpenAI reasoning guide, accessed 2026-12-28).
`cost` reports the normalization mix (`inclusive_read_input_requests`,
`inclusive_read_write_input_requests`, `exclusive_input_requests`,
`unknown_input_normalization_requests`). `estimated_usd` is `null` when no
row could be priced; rows with no price row for their model count in
`unknown_price_requests`, rows whose non-zero token bucket has a null rate
(or unknown scope) count in `incomplete_price_requests`, and rows with no
usage object count in `missing_usage_requests`.

### Pricing

`model_pricing` is the editable USD price table (rates per million tokens).
Rows are keyed by `(provider, model)`; `provider` is matched against a
custom provider's config `tag`, then the provider account's type, then the
wildcard `*`, and the served model is tried before the requested model.
Unknown models have no price row and therefore no invented cost.

| Route | Notes |
|---|---|
| `GET /pricing` | `{"pricing":[{"provider","model","input_usd_per_million","output_usd_per_million","cache_read_usd_per_million","cache_creation_usd_per_million","source","updated_at"}]}`, ordered by provider then model. A `null` cache rate means the provider publishes no rate for that bucket. |
| `PUT /pricing` | `{"provider","model","input_usd_per_million","output_usd_per_million","cache_read_usd_per_million","cache_creation_usd_per_million","source"}` — full replace/upsert. Input and output are required finite non-negative numbers; cache rates may be `null`/absent. An empty `source` is stored as `manual`. Unknown fields are `400`. |
| `DELETE /pricing?provider=…&model=…` | Removes one row; a missing row is `404`. |

Seeded rows carry their full source URL(s), access date and verification
status in `source`; values were read from the official pages on 2026-12-28:
Anthropic pricing https://platform.claude.com/docs/en/about-claude/pricing
(and the Claude Sonnet 5 model page
https://platform.claude.com/docs/en/models/sonnet-5/overview), OpenAI
pricing https://developers.openai.com/api/docs/pricing with the model pages
https://developers.openai.com/api/docs/models/gpt-5 and
https://developers.openai.com/api/docs/models/gpt-6.2-sol, and Ollama
pricing https://ollama.com/pricing. Rows carry `verified` or `unverified`
markers: Anthropic API-key rows and OpenAI `codex-oauth` rows are verified
list prices; `custom-openai` and `anthropic-oauth` rows are marked
unverified estimates for those endpoints/subscriptions and should be
overridden to match actual billing. Where a provider publishes no
cache-creation rate the cell is `null`; Anthropic cache-creation uses the
5-minute write rate and OpenAI uses the 30-minute write rate because the
recorded usage carries one cache-creation counter — override the row when
your traffic uses the other TTL. Ollama off-peak prices differ from the
seeded standard rates and are noted in `source`.

`GET /accounts/usage` — one card per account (chat and web-tool), with
`type_label`, `kind` (`llm`/`web_tool`), `type_order` (catalog group order) and
the account's own limit snapshot. `live` is present only when the last scrape
produced a window — an error-only blob answers with `error` instead, and
`null` percentages render as "—", never as zero. `live.windows[]` is the
provider-neutral list: `key`, `label`, `kind` (`percent`/`credits`/`usd`),
`remaining_pct`/`used_pct`, `remaining`/`limit`/`unit`, `unlimited`,
`reset_at`, `window_seconds`, `source` (`ollama_balance`, `ollama_settings`,
`firecrawl_credit_usage`, `codex_headers`, `codex_sse`, `legacy`) and an
optional `note`. The legacy `session_pct`/`weekly_pct`/`credits` mirrors remain
for one release. `health` names the active cooldown reason
(`quota_exhausted`, `breaker`, `degraded`), `health_until` and
`cooldown{reason,until,quota_until,breaker_until}` carry its deadline, and
`fetched_at` is the age reading. `refreshable` says the production prober can
scrape that type. The card carries nothing the proxy measured itself
(ADR-012 amendment; local usage belongs to `/overview`).

`POST /accounts/usage/refresh/{id...}` — probes that account's usage now
(60 s budget). Ollama Cloud accounts try the documented
`GET /api/balance` with their API key first, then the settings-page cookie
fallback; Firecrawl accounts use their API key and the documented
`GET /v2/team/credit-usage` endpoint. A manual refresh is throttled to 60 s
per account and about 6/minute globally; a fresh cached reading answers
`{"ok":true,"skipped":true,"retry_after":N}` instead of calling upstream.
A failed probe answers `502 …` and persists the failure so the card shows the
honest error state instead of a stale reading.

### Logs

`GET /logs` returns a page of request rows:

| Parameter | Default | Notes |
|---|---|---|
| `limit` / `offset` | 50 / 0 | malformed or negative values are `400`; limit is capped at 500 |
| `status` | 0 | 0 = no constraint; negative values are `400` |
| `since` / `until` | 0 | unix seconds, 0 = unbounded |
| `model`, `provider_id` | `""` | exact filter |
| `served_model` | `""` | exact filter on the resolved wire model |
| `client_key_id`, `protocol` | `""` | exact filter |
| `status_class` | `""` | `1xx`–`5xx` |
| `tool` | `""` | `client` / `web_search` / `web_fetch` / `web` / `any` (recorded counters only) |
| `after` | absent | cursor mode: rows with a larger row id, newest first |

Two modes matter. Offset mode orders `ts DESC, id DESC` and returns
`total` — the count of **requests only**; sub-operations are never counted
as requests, so pagination is unaffected by them. Cursor mode (`after=`)
omits `total` entirely and is what the console's live tail uses.

A row carries the request's facts (`timestamp`, `client_key_id`,
`provider_id`, `model`, `status`, `latency_ms`, `usage`, `route_trace`), the
Logs-page additions (`conversation_id`, `protocol`, `features`,
`error_redacted`), the complete tracking metrics (`ttft_ms`,
`generation_ms`, `stop_reason`, `served_model`, `cache_creation_tokens`,
`reasoning_tokens`, `web_search_requests`, `web_fetch_requests`,
`tool_calls`, `error_class`, `usage_input_cache_scope` — `null`/absent
means not recorded, distinct from a recorded zero; `served_model` is the
resolved wire model when routing resolved one, otherwise the requested model
once an upstream was attempted, and `null` when no upstream was reached or
the row predates the column) and display projections (`key_name`, `key_prefix`,
`provider_name`, `provider_kind`) resolved at read time from the provider
catalogue — a renamed account shows its new name on the next page fetch,
and a ref that resolves to nothing projects no name while the raw value
stays authoritative.

Sub-operations ride beside the page as `children`, a map keyed by the
parent row id as a decimal string:

```json
{"logs":[…],"total":3,
 "children":{"19":[{"id":1,"parent_id":19,"ts":1760000000,"kind":"emulated_tool",
                    "to_ref":"web_fetch","detail":"fetched https://example.com via acc-ollama-web",
                    "provider_name":"Ollama Web Tools (E2E)","provider_kind":"Ollama Cloud (Web Tools)"}]}}
```

The map is omitted entirely when no row on the page has a sub-operation, so
a page without them is byte-identical to the pre-`children` shape. It is
read in one batch for the whole page. `kind` is `failover`,
`capability_fallback` or `emulated_tool`. Children inherit the request's
own facts (`protocol`, client key) rather than storing them per step. When
the children read fails, the response says `children_unavailable: true`
instead of looking like a request that routed cleanly.

`GET /log-payload?owner=request|child&id=<row id>` returns the captured
body of one request, or of one sub-operation (`owner=child` — a sub-step's
own call and result). The response is always the same shape:

```json
{"found":true,"capture_enabled":true,"client_request":"{…}","client_response":"{…}",
 "bytes":4096,"truncated":false}
```

`found:false` means nothing was stored; `capture_enabled` tells the console
*why* — capture was off when the request ran, or the row predates the
feature. Each side is capped at 64 KB (a cut is stored as a marked
envelope, never a silent truncation) and both pass the same redactor every
log site uses: an image in a captured payload is recorded by media type and
size, never by bytes.

`GET /logs/stream` is the live feed as SSE — `event: hello`, then
`event: running` (an in-flight snapshot; each snapshot replaces the
previous list, it is state and not a delta), then one `event: log` per
finished request, with a `: ping` comment every 15 s. It is a GET precisely
so a native `EventSource` works without custom headers; no CSRF header is
needed. Rows carry the same display projections as the page endpoint, so a
live row renders exactly like the same row after the next page fetch. A
slow client is dropped at the first failed flush and `EventSource`
reconnects. An open Logs tab keeps the admin session warm — a documented
side effect of the idle-window refresh, not a bug.

## Settings

| Route | Notes |
|---|---|
| `GET /settings` | `{"entries":[{"key","value"}]}`, key-ascending. |
| `PUT /settings` | `{"key","value"}` — the generic key/value store. Any key is accepted; only an empty key is `400`. |
| `DELETE /settings/{key}` | Deleting a missing key is a successful no-op. |
| `GET /onboarding` | `{"needs_setup","has_state","state":{"version","completed","dismissed","completed_at","updated_at"},"counts":{"providers","llm_providers","web_tools","models","routing_rules","client_keys"}}`. `has_state` is false until the wizard writes its first progress. `needs_setup` describes a fresh instance — recomputed from the live counts (an LLM provider, a model and a client key) — and is false once the wizard is dismissed or completed. The Overview does not render a prompt from it. |
| `PUT /onboarding` | `{"version","completed":["provider","model","web_tools","fallbacks","routing","key","done"],"dismissed","completed_at"}`. Unknown step names are `400`; the response is `{"state":{…}}`. The state rides the `onboarding_state` KV entry, no migration. A dismissed (`dismissed: true`) or completed (`completed_at` set, or the `done` step) state is terminal: a write that would return it to progress — neither marker set — is refused with `409` and changes nothing. |

The keys the console and the runtime read are documented once in
[configuration](../configuration.md#database-overrides-layer-4) — that page
is their home, this one only describes the API that writes them. Model row
writes refresh the generated Claude-compatible aliases without a restart
(`PUT`/`DELETE /models/{id...}`, `POST /model-sync/run`, and the scheduled
sync); `claude_aliases_all_clients` is read per catalog request, so its
settings write applies to the next `/v1/models` or `/v1/model_catalog` call.

## Provider config validation

Every route that writes a provider config (account upsert, type settings,
account creation, custom-provider create/edit) runs the same validator. It
rejects unknown fields and trailing data, requires `base_url` for
`custom-openai` and `issuer` for `codex-oauth`, refuses the other type's URL
field, and validates the alias map (both sides non-empty).
`tag` and `logo` are `custom-openai` fields: the tag is the provider's model
identity (its models import as `<tag>/<model>`); it is required on every
`custom-openai` configuration and fixed once the provider
is created, and it must be unique among custom providers, never equal a
fixed type's tag, and never equal another provider's additional name; the
logo is a short plain text mark (max 32 characters, no control characters).
`logo_image` is the stored file name of the uploaded
card image: server-written, a bare file name inside the data directory's
`logos/` folder, never a client-chosen path. `tag_names` holds a provider's
additional model-ID prefixes (any type): at most eight, each non-empty,
tag-shaped and unique.

Capability pins are limited to the seven known names — `streaming`, `tools`,
`vision`, `web_search`, `web_fetch`, `code_execution`, `thinking` — and
unknown names are refused rather than stored.

URL fields are checked for shape (absolute `http`/`https` with a host) and
then resolved: a provider endpoint that resolves to a private address is
refused unless `PROXYLLM_ALLOW_PRIVATE_PROVIDER_URLS=1` opts out. The
guard runs on the write path only — a transient DNS failure at startup
must never drop a provider that passed the guard when it was saved.
