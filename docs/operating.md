# Operating PROxyLLM

The console is the operator surface: providers and accounts, model
inventory, routing, keys, quotas and the request log. It is served by the
same binary as the API, on the same port, at `/`.

## At a glance

| Page | What it is for |
|---|---|
| **Overview** | Recent traffic: requests, failures and token totals for the last two weeks, plus today's numbers |
| **Providers** | Provider-type cards and the accounts inside them; OAuth sign-in lives here |
| **Models** | The model inventory: identity, provider, capabilities, priority — plus the model sync |
| **Routing** | Routing rules, the global strategy, and the alias map |
| **API keys** | Create (shown once), regenerate, delete |
| **Connect a CLI** | Generated configuration for Claude Code, Codex, OpenCode and any OpenAI-compatible client (ADR-026) |
| **Logs** | The request log: rows, the trace timeline, sub-operations, captured bodies, live tail |
| **Quota** | Per-account usage and limits, with the account's cooldown state |

## Keyboard and safety

Every row that opens a detail — a request log row, a routing rule, a model or
provider card — is reachable with Tab and opens with Enter or Space. Row
actions appear on keyboard focus as well as hover. Dialogs and drawers trap
focus, close on Escape and restore focus to the control that opened them.
Destructive actions ask first and the question names the consequences, not
just the object: a provider delete states that its model rows and credentials
go with it, which routing rules name it, and that model fallback links to its
models stop resolving; removing or renaming an additional name states which
prefix stops routing; a model, routing-rule or API-key delete states what
stops resolving. The warning counts the entries the page has loaded and names
the rest as categories. The collapsed sidebar keeps an accessible name on
every link.

## First run

The first visit offers **bootstrap**: create the admin account. That window
is open only while no admin exists — afterwards the endpoint answers `409`,
so an exposed instance cannot be taken over by a second registration.

Bootstrap lands the first admin on **`/setup`**, the guided wizard: connect a
provider and prove it with a real model test, add a web-search/web-fetch
account and probe its credential, choose optional fallbacks, set alias
presets, and create a client key shown once. Every step can be skipped; the
wizard writes its progress to the `onboarding_state` KV entry and resumes with
the completed markers intact.

Finishing and "Skip for now" are final. Skipping asks for confirmation and
names what stays untouched; either action writes a terminal state, after which
`/setup` redirects to the **Overview** and `PUT /api/admin/onboarding` refuses
to return the state to progress (it answers `409`). The wizard is entered
once: the Overview carries no setup prompt, and later deletes do not bring it
back. A sign-in on an installation where the entry is absent opens the wizard;
once any state exists — including a terminal one — sign-in lands on the
console. The Providers page keeps a "Setup wizard" link, which resumes an
interrupted wizard and otherwise leads to the Overview. There is no global
redirect gate. The detail is in
[ADR-020](adr/ADR-020-first-run-onboarding.md).

Sessions last 30 minutes idle and 12 hours absolute. Logging out invalidates
the session immediately; changing the password invalidates every *other*
session of that admin.

## Providers and accounts

Providers are grouped by **type** — Anthropic (API key), Anthropic OAuth
(Teams/Enterprise; ADR-022), Ollama Cloud, native Ollama, ChatGPT/Codex
(OAuth), and the web-tool backends Firecrawl and Ollama Cloud Web Tools. An
**account** is one credential of a type: several API keys or several Codex
sign-ins are several accounts, and routing rules can name either a single
account or the whole type.

An account whose stored type is not in the catalogue is not constructed, so
it serves no traffic. It is listed under **Removed provider types** below the
cards, and deleting it there removes its model rows with it.

**Add custom provider** creates an OpenAI-compatible provider of its own: the
form takes a name, the endpoint (the API root including the version prefix;
chat requests go to `<endpoint>/chat/completions`), an optional key, a tag
derived from the name and editable before saving, and the four capability
switches (streaming, tools, images, thinking). The endpoint belongs to that
provider — a second custom provider can point somewhere else. Its tag names
the models it imports (`<tag>/<model>`), so two providers can serve the same
model name without colliding; it is fixed once the provider exists. The key
is optional: an auth-free local endpoint is a legal provider. The form takes
no image; once the provider exists, its page uploads the card image — PNG,
JPEG or WebP up to 200 KB, stored in the server's data directory and served
back to the console. Without an image — and without the stored text logo — the
card shows the default provider mark.

Its card opens a page with the same settings (the tag read-only), the
**Additional names** described below, its **keys** (each additional key is one
account of the provider, stored encrypted) and the **models** those keys
serve. The model list is read from `<endpoint>/models`; models the endpoint
does not report are added by hand on the Models page. When that read fails,
the sync skips the provider with the reason in the sync's last-run block, and
the models added by hand stay in place. The shared `custom-openai` type is not
in the type catalogue; accounts that carry it stay in the configuration and
keep routing.

Shared settings that belong to the type (an issuer, a base URL, aliases, and —
for ChatGPT/Codex — the codex CLI version that model discovery announces) live
on the type card; an account's own configuration overrides them key by key.
The model identity a type contributes is its fixed tag
(`ollama-cloud/glm-5.3`); it never changes, so the models a type imports keep
their IDs.

Both the type page and a custom provider's page carry **Additional names**:
up to eight alternative model-ID prefixes, editable at any time. A client
that calls `ax/glm-5.3` gets the same rules, capabilities and accounts as
`ollama-cloud/glm-5.3`, and the response keeps the name the client sent. The
names are independent of model aliases and do not appear in the model list.
A name may not collide with any provider's prefix or with another provider's
additional name — the save is refused instead of picking a winner. Renaming
or removing a name asks before the save writes it: clients still calling the
old prefix get a model-not-found error until they use the main tag.

Codex accounts sign in with the device flow: start it, open the verification
URL, enter the code. The account shows "sign-in required" until the token
exists — and an unsigned account is excluded from routing, because sending
a request into a guaranteed auth failure helps nobody.

**In the pool** is the account's switch. Switched off, the account is not
built at all: it serves no traffic, no chain entry of its type reaches it,
it earns no cooldown, the model sync skips it and a web-tool account leaves
the emulation pool. Its key, its session cookie and its model rows stay in
place, so switching it back on restores it whole. **Edit** changes the
account's name, replaces its API key (a value is written; an empty field
keeps the stored one) and manages the session cookie described under
[Quota](#the-session-cookie).

## Models

Every model row has an **identity** (what clients and rules name), the
**provider account** that serves it, a **capability set**, and a
**priority**. The page lists **chat** providers only: the web-tool backends
(Firecrawl, Ollama Cloud Web Tools) emulate `web_search` / `web_fetch` and
own no models, so they are neither a group here nor a choice when you add a
model. Two provenances exist, shown as a badge:

- **synced** — imported and maintained by the model sync. Upstream
  additions appear, upstream removals disappear, and detected facts
  (capabilities and context window) are filled in.
- **manual** — written by hand. The sync never touches or deletes it.

Saving a row in the console makes it manual. The sync then leaves it alone
**as long as its ID is not one the upstream offers** — a manual row whose ID
is exactly an upstream model ID (say `ollamacloud/glm-5.3`) is re-adopted as
synced on the next run: its operator edits survive, but it becomes tracked,
and an upstream removal would delete it. To keep a row permanently out of
the sync, give it an ID the upstream never reports (for example a routing
alias such as `glm`).

The **model sync** card owns the whole cadence: a switch, the interval
(hourly to weekly), and **Sync now** for a pass right away. Above it, the
last run at a glance — when it ran, how many accounts it reached (synced vs
skipped) and what changed — with an em dash while no run has happened. Its
last-run block names, per account, how many models were added, updated and
removed — or why the account was skipped (a dead upstream, a bad credential,
an endpoint without a `/models` list, an empty codex catalog).

Detected facts never overwrite an operator decision: a value you saved, and
anything you pinned, survives every run. What a capability flag *does* is
documented in [model compatibility](reference/model-compat.md).

**Test** runs one minimal round trip per model against the account that
serves it, and its outcome stays on the card: a check when the model
answered, a cross when it did not. The cross opens the diagnosis — the wire
request that went out, the upstream status and error object, and the account
the round trip used. The surface policy for non-Claude targets is *not*
edited here: it is the `anthropic_surface_non_claude` settings key
([configuration](configuration.md#database-overrides-layer-4)).

## Routing

A rule matches a model name (exact or wildcard) and carries an ordered
**chain** of accounts or provider types, a priority, an enabled flag and a
strategy. Two rules for the same name resolve by priority; rules always win
over the implicit route a model row provides.

**Aliases** rewrite the client's model name before any rule matches — the
map a Claude Code setup needs, since its auxiliary requests fire under
versioned IDs pinned by its own releases. A key is either an exact name or a
`*` pattern; an exact entry wins, and among patterns the most literal one
does. Every routable model without a Claude-compatible exact alias also gets
a generated `claude-<model>` alias that appears in Claude Code's model
discovery and routes through the same alias path; explicit exact aliases win
over generated ones, and generated ones win over wildcard patterns (the exact
naming and collision rule is in
[ADR-023](adr/ADR-023-dynamic-model-discovery.md)).

The **show Claude aliases to all clients** switch below the alias editor
(setting `claude_aliases_all_clients`, default off) lists the configured
Claude-compatible aliases and generated aliases as extra entries in
`/v1/models` and the Codex catalog for every client, alongside the native
names. When off, only Claude Code's discovery view sees them.

The **strategy** decides how several accounts in one chain share load:
round-robin rotates per request, fill-first stays on the first entry until
the health gate opens or a rate limit exhausts the retry budget.

The **Model fallback** card derives **Matches** from the model rows: only
models on an enabled provider account that holds a credential are considered,
and a suggestion is a model carrying exactly the same wire name on another
such account. A web-tool account never appears. Each pair has one switch per
direction, and a switch changes only that direction's stored list. The
**Links** form pairs any two models on different providers by hand, whatever
their names, one or both directions per add. The table below lists every
stored link; a target that is currently unavailable — for example, its account
is disabled — stays linked and renders as **not available**, and removing a
link asks first, naming the source that loses the target in its fallback
order.

Semantics — capability filtering, failover, what opens the breaker — are in
[routing and fallbacks](routing-and-fallbacks.md).

## API keys

An API key (`pk_…`) is created with a name and displayed **once**: only a
one-way keyed hash is stored, so it cannot be shown again. **Regenerate**
mints a new secret for the same key (same id and name) and the old secret
stops working immediately; **Delete** asks first, removes the row from the
database and the secret stops working at once. Only current keys are listed. The log
shows which key opened a request, by name; a deleted key's historical rows
keep its id and fall back to that id in the name column.

## Logs

One row per request, newest first, with status, model, provider, protocol,
account, key, tokens, throughput and duration. Rejected requests are rows
too — a 404 is as visible as a 200.

Opening a row shows the request's facts, the **routing timeline** (every
attempt, failover and substitution, with the raw JSON behind a
disclosure), and its **sub-operations**: a failover, a capability fallback,
an emulated web-tool call — each as its own row, marked with an `↳` in the
list. A sub-operation opens its own view with what that step sent and
received.

**Captured bodies** are on by default: the conversation and the answer are
stored beside the row, redacted and capped, and retained for a configurable
number of days. Turning capture off keeps every metadata row and only stops
the bodies. Images are recorded by type and size, never by bytes.

Metadata rows and their sub-operations are retained for
`request_log_retention_days` (default 30); captured bodies for
`request_payload_retention_days` (default 7). The hourly sweep also removes
expired admin sessions.

The **live tail** streams new rows as they finish. It is a plain SSE
connection, so it reconnects by itself; an open Logs tab also keeps the
admin session warm.

Each new row also records TTFT (from stream setup just before upstream
dispatch to the first content event), the generation duration after it (TTFT
plus generation equals stream latency), the stop reason, the served wire
model (resolved wire name, or the requested model once an upstream was
attempted, null when no upstream was reached), the cache-creation/reasoning/
web-tool token counters (null when the upstream omitted them, never a
fabricated zero), the client tool-call count, the usage cache scope
(`exclusive`, `inclusive_read` or `inclusive_read_write`) and an error class
with terminal-outcome precedence: abandonment is `client_abort`, a
mid-stream failure is `stream_error`, then the terminal attempt's class,
then the HTTP status. These columns are additive and nullable: a row written
before they existed reads as not recorded (null), never as a zero.

## Statistics and estimated cost

The statistics API (`GET /api/admin/stats`) aggregates the request rows over
a required time range, with optional provider, requested/served model, client
key, protocol, status class/code and tool filters, hourly or daily UTC
buckets, and breakdowns by model, provider account, key, protocol and error
class. Missing data stays visible: a percentile or token total with no
recorded sample is `null` with a `missing` count beside it, and empty time
buckets are omitted rather than zero-filled. Throughput is reported as
output tokens per second over recorded generation time.

Cost is an **estimate** in USD computed from each row's recorded usage and
the current editable price table (`GET`/`PUT`/`DELETE /api/admin/pricing`,
seeded from the providers' official pricing pages and carrying full source
URLs, access date and verified/unverified markers in the row). Input tokens
are normalized per wire (Anthropic excludes cached tokens; OpenAI and Ollama
include cached reads, and OpenAI Responses also includes cache writes) via
the stored `usage_input_cache_scope`, with a provider-type fallback for
legacy rows. Price changes apply retroactively to every aggregate (the
estimate is computed at query time; no historical price is stored). Unknown
models have no price and no invented cost; a row whose model has no price,
whose non-zero token bucket has no published rate or unknown cache scope, or
which has no usage object is counted separately instead of being silently
priced at zero.

## Quota

One card per account, grouped by provider type (chat before web tools, live
groups before empty ones), carrying the account's **own** limits and nothing
the proxy measured itself (local usage lives on the Overview page). Each
window is a horizontal **remaining** bar: green while there is room, orange in
the last half, red under 20%; the remaining reading and the reset countdown
sit beside it, and an unknown value is `—`, never zero. The page keeps one
30 s clock for every countdown, so a failing poll cannot freeze them.

Ollama Cloud and Ollama Cloud Web Tools read the documented
`GET /api/balance` endpoint with the account's API key first (session/weekly
remaining percentages and reset instants, or a monthly USD balance and
period); an account configured only with a browser session cookie falls back
to the settings-page scrape. Firecrawl reads its team credits
(`remaining / plan`) from the documented credit-usage endpoint, reset at the
billing-period end. **ChatGPT / Codex accounts** have no usage endpoint: their
card fills from the rate-limit headers and the `codex.rate_limits` stream event
of the account's own live traffic (window lengths, extra limit families and
credits included) — a fresh account starts empty until its first request
answers. Custom OpenAI-compatible accounts have no usage surface; their card
says so and shows the health and pool state.

A cooldown — the account is out of quota, or its breaker is open — is named on
the card with its deadline (`quota · resets in 2h 10m`, `cooling · 45s`). The
server keeps that state in memory: a restart clears the badge, while the
provider's own reset instant stays on the window. Each card carries the
account's **in the pool** switch and its last-refresh age (`Updated 3m ago`);
a refresh that the server throttles answers "Refreshed recently — cached
reading is current" instead of firing another upstream call. Without a
reported window the card shows the empty state (and the scrape error, when
there is one).

### The session cookie

The live windows come from the account's own ollama.com page, which serves
them to a signed-in browser. Give the account that browser's session and it
can read them too:

1. Sign in at `ollama.com` in your browser.
2. Open the developer tools (F12) → **Application** → **Cookies** →
   `https://ollama.com`.
3. Copy the value of the cookie named `__Secure-session` — the full value,
   no name, no quotes.
4. Paste it into the account: **Providers** → **Ollama Cloud** → the
   account's **Edit** → **Session cookie** → Save. The account's row shows
   whether one is stored, and the field also takes a replacement or the
   "remove the stored cookie" option.

The cookie is a credential: it is sealed into the encrypted token store (its
own row, so replacing the account's API key never touches it), never
returned to the browser, and masked in logs. It expires when the browser
session does — the card's error will say the scrape came back empty, and
the fix is to copy a fresh value.

The same field exists for **Ollama Cloud (Web Tools)** accounts, which sign
in to ollama.com the same way. It is only the fallback: an account with an API
key reads the balance API without a cookie. Both chat and probe-supported
web-tool accounts have a Quota card, grouped by provider type.

## Troubleshooting

| Symptom | Likely cause | Where to look |
|---|---|---|
| A model answers `404 model: …` | No rule matches and no model row exists for that name | Models (does the row exist?) and Routing (does a rule match the post-alias name?) |
| Claude Code reports an opaque error, or an empty answer | The model ID it asked for is not covered by an alias, or the target's thinking policy needs a pin | Logs (the row shows the requested model and the trace), Routing (alias patterns), Models (compat) |
| A request fails over and the client sees a truncated answer | The upstream rejected an input modality or the request exceeded its window | Logs: the trace names the class per attempt; Routing and fallbacks explains the walk |
| Web tools return nothing | No web-tool account, or every configured account failed | Providers (is a Firecrawl / Ollama Web Tools account configured and credentialed?), Logs (the `emulated_tool_attempt` events name each account and its outcome) |
| Every request fails at once for one account | Health cooldown after repeated hard failures | Quota (the card names the cooldown), Logs (the trace's `skipped` reason) |

## Day 2

- **Back up** the PostgreSQL database *and* the data directory with the
  master key together — one without the other is not a restore.
- **Rotate a provider credential** by editing the account; the old one is
  replaced in the encrypted store.
- **Upgrade** by pulling the new image and restarting: migrations run on
  open, and the master key must still be the same file. The request-tracking
  columns and `model_pricing` table are additive; existing rows keep reading
  their new metrics as not recorded.
- **Capacity**: the proxy is a stateless front for one PostgreSQL database;
  the sizing numbers and the log-at-scale measurements are in
  [deployment](deployment.md).
