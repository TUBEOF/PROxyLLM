# Console page mockups

Five static pages preview the console's revised design system on the routes an
operator reads most: **Overview**, **Models**, **Logs**, **Providers** and
**Setup**. They are a review artifact and a target for implementation — not app
code. Nothing under `webui/src` changes; the pages compose the shipped token
layer and component kit.

## Viewing the pages

Open any page directly in a browser, or serve the repository root and use it:

```bash
python3 -m http.server 8000
# then http://localhost:8000/design/mockups/overview.html
```

`mockup.css` imports [`../colors_and_type.css`](../colors_and_type.css) (the
token source) and [`../../webui/src/styles/kit.css`](../../webui/src/styles/kit.css)
(the component layer). Its last `@font-face` block binds the same self-hosted
woff2 files under `webui/public/fonts/` by relative path, so a mockup renders
without the app's `/fonts/` route. `mockup.js` only drives the sidebar toggle:
the desktop collapse and the phone off-canvas drawer.

The rules themselves are in [`../DESIGN.md`](../DESIGN.md); the pages follow
them rather than restating them.

## Pages

| Page | What it shows |
|---|---|
| [`overview.html`](overview.html) | KPI row with neutral charts, request volume by model, live badge and refresh action |
| [`models.html`](models.html) | Long-list table: search, provider-type and capability filters, capability chips, priority, per-row test |
| [`logs.html`](logs.html) | Dense request log: status badges, parent→sub-operation tree rows, search and status/protocol/provider filters |
| [`providers.html`](providers.html) | Provider-type cards with account counts, a "no accounts" state, custom endpoints, setup entry |
| [`setup.html`](setup.html) | First-run wizard: step rail, completed steps, provider form |

All content comes from the seeded fixture in
[`webui/e2e/fixturesrv/main.go`](../../webui/e2e/fixturesrv/main.go): the usage
rows, model rows, provider accounts, request logs with route traces, and the
onboarding state. Numbers are derived from those rows — the 1,139 requests and
322,350 input tokens on Overview are the sums of the seeded 14-day usage rows,
for example. No metric is invented; a value the fixture does not carry is
rendered as an em dash.

## Screens

[`screens/`](screens) holds the renders, made with Playwright/Chromium:

| File | Viewport |
|---|---|
| `<page>-desktop.png` | 1280 × 720 |
| `<page>-mobile.png` | 390 × 844, iPhone 13 device emulation (3× DPR) |
| `overview-mobile-menu.png` | 390 × 844 with the off-canvas menu open |

WebKit is not available locally, so the screens are Chromium-only; no WebKit
render is claimed.

## Measured on the renders

| Check | Result |
|---|---|
| Smallest rendered type | 13 px on every page at both widths |
| Type steps used | 13, 14, 16, 18, 26, 32 px — all from the scale |
| Page horizontal scroll at 390 px | none: `document.scrollWidth` is 390 on all five pages |
| Table scrolling | `.table-scroll` owns the sideways scroll: Models 656 > 340 px and Logs 1914 > 340 px at 390 px; Logs 1914 > 990 px at 1280 px; Models fits at 1280 px (990 = 990) |
| Accent vs status | accent-coloured text only on action controls (ghost buttons and links); status-coloured text only on badges, chips and completed-step marks; zero overlap |
| Focus | keyboard focus paints the accent focus ring |
| Fonts | Inter, Plus Jakarta Sans and JetBrains Mono load from the repository woff2 files |

## What the operator approves

Approval covers two things and is the gate for implementation:

1. **The system as shown** — the 13 px floor and type scale, the one spacing
   scale, the accent reserved for action and focus, status tones reserved for
   state, the table pattern with search and filters inside a scroll-safe
   container, and the sidebar grouped by operator task (Monitor,
   Configuration, Access).
2. **The five page directions** — the content, density and controls sketched
   for Overview, Models, Logs, Providers and Setup.

Until that approval, the pages are a proposal. Implementation is a separate
change and does not start from these files.
