# ADR-021: Provider and surface focus

- **Status**: Accepted
- **Date**: 2026-11-26

## Context

PROxyLLM ships one binary with a bounded set of provider types and client
surfaces. Each additional type or surface costs a codec pair, golden fixtures,
matrix cells, JSON-schema validation, an API page, a console card and fixture
refreshes whenever a vendor drifts. The product's scope is the three supported
CLIs — Claude Code, Codex, OpenCode — plus any OpenAI-compatible client, over
one canonical IR.

Every type in the supported set has a concrete consumer:

| Provider type | Consumer |
|---|---|
| `ollama-cloud` | Chat for Ollama Cloud accounts |
| `ollama-cloud-web` | Ollama's hosted web search/fetch as a web-tool backend |
| `codex-oauth` | Codex OAuth accounts |
| `anthropic` | Anthropic API keys |
| `anthropic-oauth` | Anthropic Teams/Enterprise OAuth (ADR-022) |
| `firecrawl` | The web-tool emulator backend |
| `custom-openai` | Any OpenAI-compatible endpoint — what makes "any OpenAI-compatible client" true |
| `ollama-native` | Native Ollama servers; same wire family as Ollama Cloud at almost no extra cost |

## Criteria

- P0: every target client runs end-to-end against every supported surface.
- P0: no capability loss for the three target CLIs.
- P1: a small code, fixture and matrix surface.
- P1: one codec pair per protocol in the IR hub — the architecture does not
  change, the set of protocols does.

## Options considered

| Option | Strengths | Weaknesses |
|---|---|---|
| Keep every provider type and surface ever added | No migration; existing users unaffected | Keeps paying maintenance for unused paths; vendor drift keeps forcing fixture work |
| Hide unused paths in the UI, keep the code | Smaller visible surface; reversible | Codecs, fixtures and matrix cells still rot; tests still pin shapes nobody uses |
| Keep only the types with a consumer (this ADR) | Smaller surface; honest tests and docs; simpler IR | Old rows and configs of an unsupported type stop working; a migration page is required |

## Decision

The supported provider set is exactly:

`ollama-cloud`, `ollama-cloud-web`, `codex-oauth`, `anthropic` (API key),
`anthropic-oauth` (ADR-022), `firecrawl`, `custom-openai`, `ollama-native`.

The supported client surfaces are:

- OpenAI Chat Completions and model discovery (`/v1/chat/completions`,
  `/v1/models`);
- OpenAI Responses (`/v1/responses`) — Codex's home surface;
- Anthropic Messages (`/v1/messages`, `/v1/messages/count_tokens`);
- native Ollama (`/api/chat`, `/api/tags`).

The IR carries one operation class (chat, ADR-017). Routing has one rule
chain, strategy, health and capability-fallback path; the web-tool emulation
loop is unchanged.

A provider row whose type is not in the catalog cannot be constructed: the
provider registry logs a skip with a pointer to the WebUI, and the migration
page names the replacement for each unsupported type (`custom-openai` or an
API key against a supported surface). The storage layer keeps the free-form
provider type string, so no migration is needed and a future type stays a data
change, not a schema change.

## Consequences

- Code, tests, fixtures, schemas, matrix cells and API pages cover the
  supported set only; an unsupported path carries no maintenance.
- A breaking removal of a supported type or surface is a major release with
  `docs/release-migration.md` (ADR-029).
- `custom-openai` keeps the proxy usable with any OpenAI-compatible endpoint
  without adding a provider type per vendor.
- Native Ollama shares its wire basis with Ollama Cloud; it is kept because it
  is the same product family at almost no maintenance cost.
