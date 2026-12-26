# ADR-012: Per-account usage snapshot (Quota page)

- **Status**: Accepted
- **Date**: 2026-10-06
- **Amends**: ADR-010 (capability fallbacks); complements ADR-009 (accounts/strategies)

## Context

The Quota page needs per-account usage/limit state. The providers expose
different sources: Ollama serves a documented `GET /api/balance` for an API
key and a settings page whose `data-usage-track` blocks carry session and
weekly percentages, reset timestamps and plan facts behind the browser
session cookie (`__Secure-session`); Firecrawl reports credit usage; Codex
reports limits in response headers and a `codex.rate_limits` SSE event.
Chat-usage accounting already exists (`usage_daily`, day granularity) but
knows nothing about windows per account.

## Decisions

1. **One blob per account, one window vocabulary.** Each account's latest
   usage state lives in the config-KV under `account_usage:<providerID>`
   (JSON `AccountUsageBlob`, `schema_version` 2): `fetched_at`, `error` and
   a provider-neutral `windows[]` list (`key`, `label`, `kind`,
   `remaining_pct`, `used_pct`, `remaining`, `limit`, `unit`, `unlimited`,
   `reset_at`, `window_seconds`, `source`, `note`). The session/weekly/credit
   mirrors remain readable and are dual-written, and the capitalized
   `FetchedAt`/`Error` keys still decode, so a rollback binary renders the
   same card. No new migration — the config table is the typed-free top
   layer; the typed shape is the Go struct.
2. **The scrape credential is a separate token-store kind** (`usage_cookie`,
   AES-256-GCM envelope like every token). It is NOT the API key: rotating
   one never touches the other. The SPA receives only a `has_usage_cookie`
   presence boolean; the cookie itself never leaves the store and the
   redactor masks `__Secure-session=…` / `"usage_cookie": "…"` shapes. The
   Ollama balance call sends the account's API key only to the fixed
   ollama.com origin.
3. **Fixed Ollama targets, no SSRF surface.** The Ollama prober fetches
   `https://ollama.com/settings` and `https://ollama.com/api/balance` only —
   origins and paths are package constants; no operator- or request-supplied
   URL reaches that fetch path. Outbound rides the httpguard client
   (redirect-guarded), 15 s timeout, 4 MiB body bound. The Firecrawl credit
   call uses the account's configured `base_url` (empty selects the hosted
   default), the same credential and guarded client as the emulator.
4. **Provider facts map into the same window shape.** Ollama prefers the
   balance API with the account's API key and keeps the settings-page cookie
   scrape as the fallback. Firecrawl credits and Codex header/stream facts
   are mapped into windows; Codex reads window lengths, extra limit families,
   credit headers and the `codex.rate_limits` SSE event.
5. **Refresh is on demand** (the Quota page's "Refresh now"), throttled per
   account and globally; a fresh cached reading answers `skipped: true` with
   a retry hint instead of calling upstream. There is no background
   refresher — the fixturesrv stays deterministic (no live upstream calls,
   no wall-clock state; e2e seeds bloom into the KV directly).
6. **The Quota card carries the account's own limits and nothing the proxy
   measured itself.** `usage_daily` and `QueryUsageDailyByProvider` stay:
   local counting lives on the Overview page, where it belongs. The card
   renders the remaining share as a shrinking bar (green → orange → red),
   groups by provider type, shows the last-refresh age and a reset countdown
   whose tooltip names the exact instant in the reader's browser timezone.
   An account that was never scraped renders the empty state that says how
   to set the usage cookie.
7. **Cooldowns are observable.** `HealthTracker.State` exposes the breaker
   and quota deadlines, and the usage DTO carries `health_until` plus a
   `cooldown` object. The state is process-local by design — a restart
   clears the badge, while the provider's own reset instant stays on the
   window.

## Consequences

- The executor's quota-exhaustion cooldown (HealthTracker) and the scraped
  reset windows converge on the same page: the health badge names the
  active cooldown reason, the usage bars show the scraped percentages.
- The admin API injects `HealthSnapshot` + `Prober`; tests stub them (the
  adminEnv pattern).
- The "live" badge is derived from the blob itself
  (`AccountUsageBlob.HasWindows()`), so an error-only blob renders the
  "Last scrape failed" empty state instead of two empty bars.
