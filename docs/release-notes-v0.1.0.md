# PROxyLLM v0.1.0 — release notes

PROxyLLM is a single-binary, multi-protocol LLM proxy. One process serves
OpenAI-compatible, Anthropic-compatible and native Ollama clients, translates
every request through a canonical intermediate representation (IR), and
dispatches it to any configured upstream, with the operator console on the
same port. The documentation index is [docs/README.md](README.md).

## Client surfaces

| Family | Endpoints |
|---|---|
| OpenAI-compatible | `POST /v1/chat/completions`, `POST /v1/responses` over HTTP or WebSocket, `GET /v1/models`, `GET /v1/model_catalog` |
| Anthropic-compatible | `POST /v1/messages`, `POST /v1/messages/count_tokens` |
| Native Ollama | `POST /api/chat`, `GET /api/tags` |

Every surface reaches every supported upstream protocol through the IR; the
per-field mapping is the [translation matrix](reference/translation-matrix.md).

## Routing and fallbacks

- Ordered rule chains: exact and wildcard model matches, priority, and a
  per-rule strategy (round-robin or fill-first). A chain entry names an
  account, a provider/model pair, or a provider type that expands to every
  credentialed account of that type.
- One retry and failover path for every dispatch: same-provider retries with
  backoff inside a budget, then the next chain entry; terminal classes and
  mid-stream failures never move.
- Implicit routes from model rows, model aliases, provider additional names,
  capability filtering, health cooldowns and the vision fallback list.
- Model fallback: a model can name an ordered list of other models on other
  providers, consulted once its chain is exhausted. The console derives
  suggestions from equal wire names and pairs any two models by hand.
- Every skip, retry, failover and substitution lands in the request's
  `route_trace`, which the console renders
  ([routing and fallbacks](routing-and-fallbacks.md)).

## Web tools

- The web-search rule (`server_tool_emulation`, default `emulate-firecrawl`)
  turns `web_search`/`web_fetch` definitions — and a request that carries
  none — into emulated calls answered by the configured web-tool accounts,
  with an ordered walk, per-call and per-request budgets and per-account
  circuit breakers.
- The programs' own tools: `client_web_tools` claims Claude Code's plain
  `WebFetch`/`WebSearch` tools
  ([Claude Code](cli-claude-code.md#web-tools-webfetch-and-websearch)), so
  the proxy serves them through the same emulation pool instead of leaving
  the fetch to the CLI.
- A streaming request with emulated tools opens its stream immediately and
  delivers each round as the model produces it.
- History and cache: every answered web-tool result is stored in full in
  Redis and restored into replayed conversation history before the next
  dispatch (24-hour expiry, one entry up to 256 KiB). Without Redis the
  history rides exactly as the client sent it, and the request still
  succeeds.
- Ollama Cloud quota detection: a 429 whose body names a session or weekly
  usage limit is exhausted quota — no same-provider retry, the account is
  set aside until the window resets and re-probed hourly without a deadline
  — while the concurrency-queue 429 stays a rate limit
  ([Ollama Cloud](providers/ollama-cloud.md)).

## Providers

- Fixed provider types: Anthropic (API key and OAuth), ChatGPT / Codex
  (OAuth), Ollama Cloud, native Ollama, Firecrawl and Ollama Cloud Web
  Tools.
- Custom OpenAI-compatible providers from a form: name, endpoint, optional
  key, a fixed model-ID prefix (tag) and four capability switches. The
  provider's page adds up to eight additional model-ID prefixes and a card
  image (PNG, JPEG or WebP, up to 200 KiB).
- The model sync imports each chat provider's upstream list at startup and
  on its interval, with a sync-now pass, capability learning and a per-model
  test round trip.

## Codex surface

The Responses implementation matches what the pinned Codex release reads
([Codex program profile](programs/codex.md)):

- **Event sequences:** the semantic lifecycles — output items, content
  parts, text deltas, reasoning-summary parts, function-call arguments and
  web-search calls — followed by a terminal `response.completed`; a failed
  turn ends with `response.failed` on the WebSocket transport and the flat
  `error` event on SSE. WebSocket frames carry the same event JSON as the
  SSE stream.
- **Source citations:** the web sources the proxy answered for a request are
  resolved against the output text and emitted as `url_citation`
  annotations with character offsets on the `output_text` part.
- **Model list:** `GET /v1/model_catalog` answers Codex's own top-level
  `models` array with every field its decoder requires, so the `/model`
  picker lists the proxy's models.

## Console and operations

- First run: a bootstrap form creates the only admin while none exists, and
  the setup wizard walks one provider (with a real model test), the
  web-search/web-fetch account, optional fallbacks, alias presets and a
  client key. Every step can be skipped
  ([operating PROxyLLM](operating.md#first-run)).
- Logs: one row per request, rejected requests included, with status,
  provider, token counts and the rendered `route_trace`; sub-operations are
  derived from the trace.
- Quota page: per-account usage and limits with the account's cooldown
  deadline; Codex rate-limit headers and the Ollama Cloud session cookie
  feed it.
- Model inventory with synced and manual rows, API keys shown once and
  regenerable, and a Connect page with generated CLI configuration.

## Deployment

- PostgreSQL is the only datastore; the schema is created and migrated at
  startup. The data directory holds the envelope master key and uploaded
  logos, nothing else.
- The Docker stack runs the published proxy image with PostgreSQL 18 and
  Redis 8, persistent bind mounts, healthchecks, a read-only root filesystem
  and a memory limit. A disposable test profile backs the container test
  runs.
- Published multi-arch images (amd64 and arm64) and per-OS binary archives;
  `:latest` follows the newest release, a version tag is the reproducible
  choice ([deployment](deployment.md)).
- `scripts/backup.sh` dumps PostgreSQL; the database and the master key are
  backed up together.

## Installer and maintenance

- The installer configures Claude Code, Codex and OpenCode against the
  proxy: arrow-key menus, remembered choices, `--dry-run`, `--uninstall`
  and a one-token verification request ([CLI setup](cli-setup.md)).
- Version monitoring: a daily workflow compares the pinned CLIs and the
  build toolchain against their release feeds — a newer CLI release opens an
  issue and a pin-bump pull request, a toolchain release opens an issue.

## Where to go next

- [Getting started](getting-started.md) — from an empty host to a first
  request.
- [Deployment](deployment.md) — container, TLS, sizing and backups.
- [Operating PROxyLLM](operating.md) — the console, page by page.
- [API reference](api/README.md) — endpoints, authentication and errors.
