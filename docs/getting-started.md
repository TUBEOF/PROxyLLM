# Getting started

PROxyLLM is one binary serving three client surfaces — OpenAI-compatible,
Anthropic-compatible and native Ollama — with translation and routing in
between, plus the operator console on the same port. Rows live in
PostgreSQL; a small data directory holds the envelope master key and
uploaded logos. The recommended compose stack runs PostgreSQL and Redis
alongside the proxy and keeps their state in host bind mounts.

## What you need

| Path | Requirements |
|---|---|
| Container (recommended) | Docker with Compose v2 — no checkout, no toolchain; the compose stack includes PostgreSQL and Redis |
| From source | Go 1.27 or newer, Node 26 or newer to build the console, and a reachable PostgreSQL 18 database |
| Prebuilt binary | A release archive for your OS/arch, plus PostgreSQL, see [deployment](deployment.md#binary-archives) |

Starting values by request volume, and the growth drivers, are in
[deployment](deployment.md#resource-sizing).

## Run it

### Container

The deployment compose file runs the published multi-arch proxy image plus
PostgreSQL 18 and Redis 8. Copy the environment template and edit it — the
database credentials live there, and the proxy image tag can be overridden
there too:

```bash
curl -O https://raw.githubusercontent.com/TUBEOF/PROxyLLM/main/docker/compose.yaml
curl -O https://raw.githubusercontent.com/TUBEOF/PROxyLLM/main/docker/.env.example
cp .env.example .env    # edit the credentials
docker compose up -d
```

Compose reads `.env` from the compose file's directory, so the two files
must stay together. It publishes port 8080 and bind-mounts `./data`,
`./pgdata` and `./redisdata` beside them — the master key, the database
cluster and Redis's snapshot. `./data` is the proxy's only persistent
writable path; `/tmp` is a size-capped tmpfs scratch mount. The proxy starts
after the database and Redis are healthy; every service pulls its image on
each start. From a source checkout, `make docker` builds the image locally
and runs the same file against it.

### From source

The binary needs a reachable PostgreSQL 18 database; `REDIS_URL` is optional
and enables the tool-result cache.

```bash
git clone https://github.com/TUBEOF/PROxyLLM.git
cd PROxyLLM
make webui-install webui-build   # builds the console into webui/dist
make build                       # embeds it into ./proxyllm
export DATABASE_URL='postgres://proxyllm:proxyllm@127.0.0.1:5432/proxyllm?sslmode=disable'
# optional: export REDIS_URL='redis://127.0.0.1:6379/0'
./proxyllm
```

`make run` builds and starts the binary in one step, with the same exported
`DATABASE_URL`. The console is compiled in: a `go build` without
`make webui-build` embeds a placeholder page that says so, and the API still
works — only the console is missing. Build and test mechanics are in
[development](development.md).

## First run

The server listens on `:8080` (`PROXYLLM_SERVER_ADDR` changes that). Its
health endpoint is unauthenticated:

```bash
curl http://localhost:8080/healthz
# {"status":"ok"}
```

Open `http://localhost:8080`. The first visit offers the console's
bootstrap form: create the admin account. That window is open only while no
admin exists. Bootstrap lands on `/setup`, which walks one provider (with a
real model test), the web-search/fetch account, optional fallbacks, alias
presets and the client key. Every step can be skipped; skipping or finishing
closes the wizard for good, and an interrupted wizard is reachable later from
the Providers page's "Setup wizard" link.
What each page of the console does is documented in
[operating PROxyLLM](operating.md); from here on this page only walks the
first request through.

On first start the process creates its data directory under the working
directory it was started from (in the container, inside the bind mount):

- `data/master.key` — the envelope master key, generated with mode 0600;
- `data/logos/` — uploaded provider logos, once the operator adds them.

The database schema is created and migrated at startup; there is no SQL
file to import. The database is configured with `DATABASE_URL`
(`postgres://user:pass@host:5432/proxyllm?sslmode=disable`); the compose
stack reads it from `docker/.env` and wires it to the PostgreSQL service it
starts. The master key and the database belong in the backup together — one
without the other
is not a restore — while the Redis cache is not backed up
([backup and restore](deployment.md#backup-and-restore)).

## Create an API key

In the console, open **API keys** and create one. The `pk_…` secret is shown
exactly once — it is stored as a one-way keyed hash and cannot be displayed
again — so copy it now. A key can be regenerated (a new secret for the same
key; the old one stops working immediately) or deleted at any time.

## Point a client at it

The installer writes the three CLIs' configuration for you (arrow-key menus,
remembered choices, reversibility):

```bash
curl -fsSL https://raw.githubusercontent.com/TUBEOF/PROxyLLM/main/scripts/install.sh | bash
```

It never installs a CLI — a fresh machine needs one first, then one pass does
the rest; the details and the manual setup per surface are in
[CLI setup](cli-setup.md).

Manual instead:

**Claude Code** speaks the Anthropic protocol; this is the whole setup:

```bash
export ANTHROPIC_BASE_URL="http://localhost:8080"
export ANTHROPIC_AUTH_TOKEN="pk_<prefix>_<secret>"
export ANTHROPIC_MODEL="claude-sonnet-5"   # any model row, or an alias
```

Model names it sends are rewritten by the alias map before routing, which
is what lets a non-Claude target answer the ID Claude Code asks for — the
mapping and its failure modes are in
[Claude Code](cli-claude-code.md).

**An OpenAI SDK client** needs the base URL and the same key:

```python
from openai import OpenAI

client = OpenAI(base_url="http://localhost:8080/v1", api_key="pk_<prefix>_<secret>")
```

**curl**, for a first look:

```bash
export KEY=pk_<prefix>_<secret>

curl -sS http://localhost:8080/v1/models -H "Authorization: Bearer $KEY"

curl -sS http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer $KEY" -H 'content-type: application/json' \
  -d '{"model":"<model-id>","messages":[{"role":"user","content":"Say OK"}]}'
```

The model id is the identity from the console's Models page, not the name
the upstream uses.

## Add a provider

Until a provider and a model exist, every request answers a model-not-found
error. In the console, open **Providers** and add one:

- **Custom OpenAI-compatible** — any endpoint, configured by URL and key;
- **Ollama Cloud** — an API key;
- **ChatGPT / Codex** — an OAuth device-flow sign-in;
- **Firecrawl** or **Ollama Cloud Web Tools** — a web-tool backend rather
  than a chat provider, which serves emulated `web_search`/`web_fetch` for
  models that have no native server tools.

The model sync mirrors each chat provider's upstream list where that
provider exposes model discovery, at startup and on its interval, so model
rows appear on their own; **Sync now** runs a pass on demand. Adding,
editing and testing accounts is covered in
[operating PROxyLLM](operating.md#providers-and-accounts).

## Verify

1. `GET /v1/models` returns a non-empty `data` array. An empty list means
   no model row exists yet — check that the provider accepted a connection
   and that the sync ran.
2. Send one chat request (the curl call above, or a Claude Code prompt).
3. Open the console's **Logs** page: the request is a row, with its status,
   the model and provider that served it, token counts, and the routing
   timeline behind a disclosure. Rejected requests are rows too.

## Production notes

- **Keep the master key.** It seals provider credentials at rest, signs
  console sessions and derives the client-key MAC, so it must survive every
  upgrade and it is immutable in this release. Back up the PostgreSQL
  database and the data directory holding the key together — one without
  the other is not a restore; the Redis cache is not part of the backup. See
  [the master key](configuration.md#master-key) and
  [backup and restore](deployment.md#backup-and-restore).
- **Web-tool emulation needs an account.** `web_search`/`web_fetch`
  emulation is inactive until a web-tool account exists in the console or
  `PROXYLLM_FIRECRAWL_API_KEY` is set; without either, emulated tool
  requests receive the documented "unavailable" error results, and startup
  logs a warning when that environment variable is unset. The behavior is
  described in
  [web-tool emulation](routing-and-fallbacks.md#tool-emulation).
- **Authentication stays on.** `PROXYLLM_AUTH_DISABLED=1` is the documented
  opt-out and it emits a loud startup warning, but it means every client
  can use the proxy without a key: never set it on a network you do not
  control. For anything beyond a trusted LAN, terminate TLS in front and
  read [security](security.md) and [deployment](deployment.md).

## Where next

- [Configuration](configuration.md) — layers, environment variables, database overrides
- [Operating PROxyLLM](operating.md) — the console, page by page
- [API reference](api/README.md) — endpoints, authentication, errors, OpenAPI description
- [Claude Code](cli-claude-code.md) — non-Claude models behind an Anthropic client
- [Routing and fallbacks](routing-and-fallbacks.md) — rules, chains, failover
- [Deployment](deployment.md) — images, TLS, sizing, upgrades
- [Security](security.md) — threat model and controls
