# ADR-023: Dynamic model discovery for the target CLIs

- **Status**: Accepted
- **Date**: 2026-11-26

## Context

The three target CLIs each hard-code a model list. Without a discovery path,
a proxy model (for example `ollamacloud/glm-5.3` or an alias) exists but is
invisible in the pickers, and the operator has to edit a model name by hand
before the first request. Each supported CLI has its own discovery mechanism:

- **Claude Code** (2.1.269 and later): with
  `CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1`, it calls
  `GET {ANTHROPIC_BASE_URL}/v1/models?limit=1000` at start (three-second
  timeout, sends both `Authorization` and `x-api-key`, refuses redirects) and
  expects `{"data":[{"id","display_name","description"}]}`. The client keeps
  only ids that contain `claude` or `anthropic` (case-insensitive). That
  filter is a client fact; the proxy cannot and should not defeat it. The
  discovery request from Claude Code 2.1.358 carries
  `User-Agent: claude-code/2.1.358` together with `anthropic-version`.
- **Codex**: a provider block may carry `model_catalog_url`, and with
  `[features] api_key_model_discovery = true` Codex calls that URL (appending
  `client_version=<its own version>`) and expects the Codex-native catalog: a
  top-level `models` key, not `data`. A gateway that answers with the OpenAI
  list shape leaves the picker on the built-in models. `model_catalog_json`
  (a local file) is the alternative.
- **OpenCode**: it fetches `/v1/models` only for its built-in providers. For a
  custom provider the native mechanism is a static `models` block in
  `opencode.json` (key = OpenCode id, `modelID` = upstream id). A community
  discovery plugin exists but is not required.

A model row whose native ID carries neither `claude` nor `anthropic` is
filtered out by Claude Code's client-side rule even when the proxy lists it.
The catalog therefore needs Claude-compatible IDs for routable models without
requiring the operator to hand-write an alias for every row.

## Criteria

- P0: a model configured in the proxy is selectable in each CLI without
  hand-editing a model id.
- P0: no protocol shape changes for existing clients (additive fields only).
- P0: native model IDs and non-Claude client catalogs stay unchanged by
  default.
- P1: one discovery endpoint per distinct wire shape; no endpoint invented for
  a CLI that does not read it.
- P1: honest documentation where the client filters or does not discover.

## Options considered

| Option | Strengths | Weaknesses |
|---|---|---|
| Do nothing; document model ids | Zero code | The picker stays useless; the largest usability gap remains |
| Rewrite model ids to satisfy Claude Code's filter | The filter passes | Hides the real routing target; breaks OpenAI clients; magic |
| Additive `/v1/models` fields + generated Claude aliases + Codex catalog + installer-generated OpenCode blocks (this ADR) | Each CLI gets its native mechanism; no native ID is rewritten | Three mechanisms to document and test |

## Decision

1. **Anthropic `GET /v1/models`** is the Claude Code discovery source. It
   carries `id`, `type`, `display_name` and `description`; the Anthropic
   discovery shape is selected by the `anthropic-version` header or by the
   Claude Code view's `User-Agent`.
   - **Claude Code view.** A request is in the Claude Code view only when its
     `User-Agent` starts with `claude-code/` (the captured discovery client
     signal). No other header selects this view; a request without that
     `User-Agent` — including an Anthropic client that sends
     `anthropic-version` without it — keeps the native catalog unless the
     global switch below is on. In this view the response lists the native
     model rows plus the operator's configured Claude-compatible exact aliases
     and the generated aliases below.
   - **Other clients** keep the native catalog unchanged: one entry per model
     row, ordered by ID ascending.
   - Every entry is ordered by ID ascending, which fixes `first_id` /
     `last_id`. An alias entry carries the target row's `display_name` with
     the alias in parentheses and a description naming the target model,
     provider and alias.
2. **Generated Claude-compatible aliases.** Every model row without a
   Claude-compatible exact alias configured by the operator gets a generated
   alias whose ID contains `claude` and resolves through the ordinary alias
   path:
   - The base ID is `claude-` followed by the model ID lowercased with every
     run of non-alphanumeric characters collapsed to one hyphen and trimmed
     (`ollamacloud/glm-5.3` → `claude-ollamacloud-glm-5-3`).
   - Models are processed in ascending model-ID order, so the result is
     independent of row order and stable across restarts.
   - A generated ID never equals a real model row ID, an exact alias key or an
     earlier generated ID: a collision appends `-` plus the first 8 hex
     characters of SHA-256(model ID), extended through 12/16/32/64 characters
     if that still collides, and finally a counter.
   - A model with an exact explicit alias whose key contains `claude` or
     `anthropic` keeps that alias instead of a generated one. Non-Claude exact
     aliases and wildcard patterns do not suppress generation.
   - Resolution precedence is explicit exact alias → generated exact alias →
     wildcard alias. An explicit exact alias always wins; a generated exact
     alias beats a wildcard pattern so an operator's `claude-*` pattern cannot
     redirect a model's generated name away from its model.
   - An alias whose target is not an existing model row, and a generated alias
     for a row that cannot route (the resolver's rule-over-row, chain
     expansion and credential gates leave no credentialed candidate), is not
     advertised.
   - Key-scope patterns are checked against the name the client typed, as
     before, so a key scoped to `claude-*` matches generated aliases.
   - Additional provider names (`tag_aliases`) stay routing spellings and are
     never enumerated.
3. **Operator visibility switch.** The `claude_aliases_all_clients` settings
   key (`1` on, `0`/absent off; default off) makes `/v1/models` and Codex
   `GET /v1/model_catalog` include the configured Claude-compatible aliases
   and generated aliases as additional entries for every client, alongside
   the native names (duplicates). When off, only the Claude Code view sees
   them. The console exposes the switch on its Routing page.
4. **`GET /v1/model_catalog`** is the Codex-native catalog: pk-key auth on the
   OpenAI family, answering the Codex-native shape with a top-level `models`
   array. The installer writes `model_catalog_url` into `~/.codex/config.toml`
   and turns on `api_key_model_discovery`. The exact field set is taken from
   the codex-rs models manager at implementation time and recorded in
   `docs/research/codex-model-catalog.md`, with the sources and revisions
   recorded there — a fixture built from a guess is a defect, not a snapshot.
   Alias entries use the same fields as native entries, with capabilities and
   context window taken from the target row.
5. **OpenCode** gets no new endpoint. The installer reads the proxy's
   `/v1/models` and generates the static `models` blocks.

## Consequences

- A new handler, OpenAPI entry, golden fixture (catalog shape) and an M1 cell
  that validates the response against the catalog schema; a separate test
  keeps the OpenAI `/v1/models` shape untouched.
- Generated aliases resolve through `Router`'s alias table; model writes,
  provider deletes and model sync refresh the model-ID set without restart.
- The catalog lists only stored facts and in-memory maps: it never contacts an
  upstream, so it answers well inside Claude Code's three-second discovery
  timeout.
- Codex needs `api_key_model_discovery` as well as `model_catalog_url`; the
  installer and the docs carry both, and an M2 cell exercises the picker path.
- The installer stays the only place that generates static OpenCode model
  blocks. The proxy does not duplicate its own `/v1/models` under a second
  path for a client that would not read it.

## Sources

- Claude Code gateway discovery (`CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY`,
  `/v1/models?limit=1000`, the `claude`/`anthropic` substring filter,
  `id`/`display_name`/`description`) —
  `https://code.claude.com/docs/en/llm-gateway-protocol`, checked 2026-12-28;
  captured discovery request from Claude Code 2.1.358 carrying
  `User-Agent: claude-code/2.1.358` and `anthropic-version: 2023-06-01`.
- Codex catalog (`model_catalog_url`, `[features] api_key_model_discovery`,
  the top-level `models` key, `client_version`) —
  `docs.litellm.ai/docs/proxy/client_setup/codex_cli` and openai/codex
  configuration references, accessed 2026-11-26; the field names are
  transcribed from `codex-rs` in
  [`docs/research/codex-model-catalog.md`](../research/codex-model-catalog.md).
- OpenCode custom providers and static `models` blocks — opencode.ai/docs,
  accessed 2026-11-26.
