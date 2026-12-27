# Current console — measured values

Baseline figures for the console as it renders today, captured before the
design-system work in this change. They ground the qualitative claims in the
change description. Measured **2026-12-27** at revision `167771c`
(`feat/release`, the base of this change); token comparison against
[`colors_and_type.css`](colors_and_type.css) as of this branch's tip.

## What was measured

Nine console routes, each visited at both viewports: **Overview** (`/`),
**Models**, **Logs**, **Providers**, **Routing**, **Quota**, **Keys**,
**Connect**, **Setup**. Desktop 1280x720; phone 390x844 (repeat pass on the
same session). The app was driven as an operator would see it: the real SPA,
the real admin API and session auth, on the seeded fixture server
(`webui/e2e/fixturesrv` with its representative data and the fixed admin
login), via Chromium (Playwright 1.66).

## Method

All values are **computed** styles read from the live page
(`getComputedStyle`), not declarations from the CSS source.

- **Text sizes** — computed `font-size` of every leaf element (no element
  children) whose own text content is non-empty. Reported per page as the
  minimum, maximum and the number of distinct sizes, and as the union list
  across pages.
- **Spacing** — computed `padding` (four sides), `margin` (four sides),
  `row-gap` and `column-gap` of every element, excluding `0px`. Counted as
  distinct values. This includes values on elements where layout ignores the
  property (for example vertical margins on inline elements) and the `normal`
  gap keyword; see the caveat under Aggregate.
- **Colours** — computed `color`, `background-color` and `border-color` of
  every element, deduplicated. Fully transparent backgrounds are excluded;
  a border colour is counted only where a visible top border exists. Each
  computed value is matched **as a string** against the token values of
  [colors_and_type.css](colors_and_type.css): the file's `:root` block was
  injected into the same page and every colour-capable token was resolved
  through the same engine, so both sides are normalized identically (the
  tokens are authored in oklch; matching `var(--x)` → computed value vs the
  page's computed value). A value counts as *not a token value* when its
  string differs from every resolved token.
- **Table width** — `scrollWidth` of the widest `<table>` on the page.
  Pages whose lists are div-based show 0 (no `<table>` in the DOM; the
  fixture fills no row for the Providers "removed types" table).
- **Phone overflow** — `document.documentElement.scrollWidth` at 390x844
  against the 390 px viewport.

## Key figures (across all nine pages)

| Figure | Value |
|---|---|
| Smallest text size | **10 px** (Logs) |
| Largest text size | **34 px** (Models, Quota) |
| Distinct font sizes | 10 — `10, 11, 12, 13, 14, 16, 18.72, 24, 26, 34 px` |
| Distinct spacing values | **19 px literals between 1 and 36 px**, plus one outlier at 904 px (the topbar action group's margin) and the `normal` gap keyword — 21 computed distinct values |
| Distinct colour values | 39, of which **22 are not token values** |
| Widest table | **1755 px** (Logs), rendered unchanged at the 390 px viewport; the Logs page's scroll width is 1781 px — **the page scrolls horizontally on the phone** |

The 18.72 px font size appears only on Quota (twice); the 10 px floor is
Logs-only. Five pages keep text at 11 px; the proposed 13 px floor would
raise the 10, 11 and 12 px step out.

Of the 39 distinct colour values, 17 match token values exactly. The 22
non-token values are mostly **alpha variants of token hues** — semi-
transparent overlays such as `oklch(0.11 0.011 250 / 0.7)` or
`oklch(0.78 0.2 144 / 0.14)` that the token layer only defines in the few
alpha steps it names — plus `rgb(255, 255, 255)`, a transparent border
colour, `rgba(127, 127, 127, 0.12)` and one four-sided border colour list.
In other words: the base hues largely agree with the token layer already;
what is missing is the scale step, not the pigment.

## Per page

| Page | Fonts min–max (distinct) | Spacing values | Colours (not token) | Table width | Page scroll @390 |
|---|---|---|---|---|---|
| Overview | 11–26 px (5) | 15 | 14 (5) | — | 390 |
| Models | 11–34 px (7) | 18 | 23 (10) | — | 390 |
| Logs | 10–26 px (7) | 17 | 26 (12) | 1755 px | **1781** |
| Providers | 11–26 px (6) | 15 | 18 (6) | — | 390 |
| Routing | 11–26 px (6) | 18 | 25 (12) | 990 px | **741** |
| Quota | 11–34 px (8) | 16 | 19 (7) | — | **489** |
| Keys | 11–26 px (6) | 15 | 20 (8) | 990 px | **594** |
| Connect | 11–26 px (6) | 17 | 16 (6) | — | 390 |
| Setup | 11–26 px (7) | 15 | 13 (4) | — | 390 |
| **Union** | 10–34 px (10) | 21 | 39 (22) | 1755 px max | — |

Colours are deduplicated across the desktop and the phone pass of a page
before counting; the per-page "colours" column is that union. Routing
(Routing), Quota and Keys overflow the 390 px viewport as well; Logs is the
worst (a 1755 px table on a 390 px viewport). No page overflows the
1280 px desktop viewport.

## Caveats

- One run, one state each: hovering, focus rings, error and loading states
  are not exercised, so their colours are absent from the figures.
- Only `color`, `background-color` and `border-color` are counted; gradient
  `background-image` stops and box-shadow colours are not captured.
- Alpha values count as their own colour value: a token hue used at an
  alpha step the token layer does not name registers as "not a token
  value". This is the comparison the review asked for (computed value vs
  token list), but it reads as stricter than the raw-hue mismatch.
- The spacing counts are computed values, so they include the layout-ignoring
  cases described above; the practical literal range is 1–36 px, with the
  single 904 px outlier.
- The fixture seed on the base revision carries compat blobs the current
  compat boundary rejects; the seed was run with those blobs omitted — the
  same removal this change's tip already applies. No production or test
  source was modified for the measurement.
- The seeded data is representative, not exhaustive; an operator's real
  instance can hold longer model or log tables than the fixture renders.
