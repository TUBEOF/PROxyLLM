# ADR-020: First-run onboarding wizard

- **Status**: Accepted

## Context

A fresh PROxyLLM installation has an admin but no providers, models or client
keys. The console's empty states describe the problem but offer no guided
path: the operator has to discover Providers, Models, Routing, the web-tool
accounts and API keys in the right order, and cannot tell whether a provider
actually works until a client fails.

## Options considered

| Option | Strengths | Weaknesses |
|---|---|---|
| No wizard; improve the empty states | No new surface | The operator still has to discover the order; a broken provider is discovered by a failing client |
| A modal wizard | Reaches the operator immediately | Fights focus and scrolling; the forms are too large for a modal |
| A dedicated lazy-loaded `/setup` page (this ADR) | Full forms, a display-once key, an optional end-to-end check; initial bundle unaffected | One more route to maintain |

## Decision

- **A dedicated `/setup` page, not a modal.** The wizard carries provider
  forms, an OAuth sign-in, a display-once key and an optional end-to-end check;
  a modal would fight focus and scrolling. The route is lazy-loaded so the
  initial bundle stays under budget.
- **The wizard starts after the first login.** The login page opens `/setup`
  when `GET /api/admin/onboarding` reports `has_state: false`: the first admin
  lands there right after bootstrap, and a sign-in on an installation without
  persisted progress opens it once. Any persisted state — including a terminal
  one — keeps the normal landing page. There is no global redirect gate: an
  operator can always navigate away and use the console directly.
- **Progress lives in the config KV** under `onboarding_state`:
  `{version, completed[], dismissed, completed_at, updated_at}`. No migration.
  A dedicated `GET/PUT /api/admin/onboarding` validates the closed step
  vocabulary (`provider`, `model`, `web_tools`, `fallbacks`, `routing`, `key`,
  `connect`, `done`) and returns the live counts. The status also reports
  `has_state`, so the login page can tell "never set up" from a wizard that was
  skipped, completed or interrupted.
- **Skipping and completing are final.** Both write a terminal state
  (`dismissed` or `completed_at`). `PUT /api/admin/onboarding` refuses a write
  that would return a terminal state to progress with `409` and changes
  nothing, and `/setup` redirects to the Overview once the state is terminal.
  Later deletions do not re-open the wizard.
- **The counts describe a fresh instance.** `needs_setup` is recomputed from
  the provider, model and client-key lists for an installation without a
  terminal state, but the console does not advertise it: the Overview carries
  no setup prompt.
- **Steps and connection tests:**
  1. Welcome.
  2. Provider: type settings, an API-key or OAuth account, model sync, then a
     real model test.
  3. Web tools: Firecrawl or Ollama Cloud Web Tools; the credential check is
     the usage probe (key + usage read), not a synthetic search.
  4. Fallbacks (optional): vision model and the web-tool account in the live
     capability-fallback lists.
  5. Aliases: `claude-*` / `gpt-*` / family presets merged into
     `model_aliases`, targeting the tested model.
  6. Client key: display once, copy, never persisted in the wizard state.
  7. Connect a CLI (ADR-026).
  8. Done: finish (sets `completed_at`) or skip (sets `dismissed`); skipping
     asks for confirmation first, because either marker closes the wizard for
     good.
- **Every step is skippable**, and progress is written after each step, so an
  interrupted setup resumes with the completed markers intact.

## Consequences

- The wizard reuses the existing admin endpoints; no new provider, model or
  routing code is needed. The only persistence is the small KV state.
- The Providers page keeps a "Setup wizard" link so an interrupted wizard stays
  reachable; on a terminal installation the link leads to the Overview.
- The `needs_setup` counts deliberately require an LLM provider, a model and a
  client key; routing rules are optional because implicit routes exist. They
  answer "is this fresh instance configured?", not "should the wizard
  reappear?" — the terminal state decides that.
- A future onboarding step (for example a first request) adds a state id and a
  UI step, not a schema migration.
