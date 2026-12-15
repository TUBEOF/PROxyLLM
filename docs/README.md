# PROxyLLM documentation

Set up a new installation first, then take the way in that matches your task.

## Set up a new installation

The recommended path is the compose stack. Copy the environment template
beside the compose file, edit the credentials, and start it:

```bash
cp docker/.env.example docker/.env
docker compose -f docker/compose.yaml up -d
```

The stack runs the published proxy image with PostgreSQL 18 and Redis 8,
publishes port 8080 and keeps its state in bind mounts beside the compose
file. The first visit at `http://localhost:8080` creates the admin account;
the setup wizard then walks a provider (with a real model test), the
web-search/web-fetch account, optional fallbacks, alias presets and a client
key, and every step can be skipped.

The full walkthrough is [Getting started](getting-started.md); container
hardening, TLS, sizing, upgrades and backups are in
[Deployment](deployment.md).

## Try it

| Question | Page |
|---|---|
| How do I get it running and send a first request? | [Getting started](getting-started.md) |
| How do I deploy this properly — container, TLS, sizing, backups? | [Deployment](deployment.md) |

## Run it

| Question | Page |
|---|---|
| Which settings exist, and which layer wins? | [Configuration](configuration.md) |
| What does each page of the console do? | [Operating PROxyLLM](operating.md) |
| How do I route, fail over, and why did *this* request land there? | [Routing and fallbacks](routing-and-fallbacks.md) |
| What is the security posture and the threat model? | [Security](security.md) |
| How do I report a vulnerability? | [SECURITY.md](../SECURITY.md) |

## Call it

| Question | Page |
|---|---|
| Which endpoints exist, how do I authenticate, what are the shared conventions? | [API reference](api/README.md) |
| What does the OpenAI-compatible surface accept? | [OpenAI-compatible](api/openai.md) |
| What does the Anthropic-compatible surface accept? | [Anthropic-compatible](api/anthropic.md) |
| What does an error look like on each surface? | [Errors](api/errors.md) |
| How do I drive the operator API? | [Admin API](api/admin.md) |
| How do I run Claude Code against a non-Claude model? | [Claude Code](cli-claude-code.md) |
| How do I configure Codex? | [Codex](cli-codex.md) |
| How do I configure OpenCode? | [OpenCode](cli-opencode.md) |
| What does Claude Code send and expect on its wire? | [Claude Code program profile](programs/claude-code.md) |
| What does Codex send and expect on its wire? | [Codex program profile](programs/codex.md) |
| What does OpenCode send and expect on its wire? | [OpenCode program profile](programs/opencode.md) |
| How do I configure Claude Code, Codex or OpenCode automatically? | [CLI setup and installer](cli-setup.md) |
| How do I connect an Anthropic Teams account via OAuth? | [Anthropic OAuth](providers/anthropic-oauth.md) |

`docs/api/openapi.json` is an OpenAPI 3.1 description of the client surfaces.

## Provider profiles

One page per provider type the catalogue offers: base address and endpoints,
sign-in, the status table with the proxy's reaction, limits and headers,
error shape, streaming events, and the exact sources with their revisions.

| Provider type | Profile |
|---|---|
| Ollama Cloud (`ollama-cloud`) | [Ollama Cloud](providers/ollama-cloud.md) |
| Ollama native (`ollama-native`) | [Ollama (native)](providers/ollama-native.md) |
| OpenAI-compatible (`custom-openai`) | [OpenAI-compatible providers](providers/custom-openai.md) |
| Anthropic (`anthropic`) | [Anthropic](providers/anthropic.md) |
| Anthropic OAuth (`anthropic-oauth`) | [Anthropic OAuth](providers/anthropic-oauth.md) |
| ChatGPT / Codex (`codex-oauth`) | [ChatGPT / Codex](providers/codex-oauth.md) |
| Firecrawl (`firecrawl`) | [Firecrawl](providers/firecrawl.md) |
| Ollama Cloud Web Tools (`ollama-cloud-web`) | [Ollama Cloud Web Tools](providers/ollama-cloud-web.md) |

## Build it

| Question | Page |
|---|---|
| How is the system put together, and why is it built this way? | [Architecture decision records](adr/README.md) |
| How do I build, test, run and release it? | [Development](development.md) |
| How do I run the conformance and plain-start CLI matrices? | [Protocol conformance matrix](test-matrix.md) |
| How do I contribute? | [CONTRIBUTING.md](../CONTRIBUTING.md) |
| How does field X of protocol A map to protocol B? | [Translation matrix](reference/translation-matrix.md) |
| What does a per-model compatibility setting do? | [Model compatibility](reference/model-compat.md) |
| What is in a `route_trace`, and which versions exist? | [Route trace](reference/route-trace.md) |
| How are wire facts captured and tested? | [Golden fixtures](../testdata/golden/README.md) |
| What does this release provide? | [v0.1.0 release notes](release-notes-v0.1.0.md) |
| How do I run a release? | [Release checklist](release-checklist.md) |
| Where are the vendor wire facts and their sources? | [Research notes](research/README.md) |

## How these docs are organised

**A fact is defined on exactly one page.** Other pages link to it instead of
restating it, because a fact stated twice drifts once. The homes are: the
endpoints in `api/`, the compatibility settings in `reference/model-compat.md`,
the trace schema in `reference/route-trace.md`, the configuration keys in
`configuration.md`, the console behaviour in `operating.md`, the routing
semantics in `routing-and-fallbacks.md`, the client programs' wire
expectations in `programs/`, and the *why* in `adr/`.

The layers are:

- **Task pages** (`getting-started`, `deployment`, `operating`,
  `claude-code`) — what to do, in order.
- **Reference pages** (`api/`, `reference/`, `configuration`) — what exists,
  precisely.
- **`adr/`** — one file per architectural decision, with a stable `ADR-NNN`
  identifier the source code cites in its comments.
- **`design/`** — the console's design system: rules (`DESIGN.md`), the
  token source (`colors_and_type.css`), and the machine-readable profile.
- **`testdata/golden/`** — the wire fixtures, each with the URL it was read
  from and the date.

## Writing a page

Start from the template that matches the page's layer:

| Writing… | Template |
|---|---|
| A task page (what to do, in order) | [`_templates/task-page.md`](_templates/task-page.md) |
| A reference page (what exists, precisely) | [`_templates/reference-page.md`](_templates/reference-page.md) |
| An endpoint block in `api/` | [`_templates/api-endpoint.md`](_templates/api-endpoint.md) |
| A client program profile | [`_templates/program-profile.md`](_templates/program-profile.md) |
| A provider profile | [`_templates/provider-profile.md`](_templates/provider-profile.md) |
| An ADR | [`adr/TEMPLATE.md`](adr/TEMPLATE.md) |
| A wire fixture | [`../testdata/golden/_templates/fixture.meta.json`](../testdata/golden/_templates/fixture.meta.json) |

Templates carry the shape, not facts: fill them, then cut every section that
stayed empty. A new page lands in the index above in the same change, and
the page it takes a fact from loses that fact — stated twice, drifted once.
