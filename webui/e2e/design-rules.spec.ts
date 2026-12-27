// Design-rule conformance suite:
// assertions, not screenshots. The automatable subset of the DESIGN.md
// contract: tokens-only colours, no emoji, dark-only color-scheme, a 13px
// type floor, the space/radius scales, the accent-versus-status split, and
// the long-list table pattern that keeps a phone from scrolling sideways.

import { test, expect } from '@playwright/test';
import { readFileSync } from 'node:fs';
import { login, readyForCapture } from './helpers';

const KIT_CSS = readFileSync('src/styles/kit.css', 'utf8');
const APP_CSS = readFileSync('src/styles/app.css', 'utf8');
const TOKENS_CSS = readFileSync('src/styles/colors_and_type.css', 'utf8');

function stripComments(css: string): string {
  return css.replace(/\/\*[\s\S]*?\*\//g, '');
}

function tokenValue(css: string, name: string): string {
  const match = css.match(new RegExp(`${name}\\s*:\\s*([^;]+);`));
  return match?.[1]?.trim() ?? '';
}

function pxValue(value: string): number {
  const rem = value.match(/^([\d.]+)rem$/);
  if (rem) return Number(rem[1]) * 16;
  const px = value.match(/^([\d.]+)px$/);
  return px ? Number(px[1]) : Number.NaN;
}

const SPACE_PROPERTIES = new Set([
  'padding', 'padding-top', 'padding-right', 'padding-bottom', 'padding-left',
  'padding-inline', 'padding-inline-start', 'padding-inline-end', 'padding-block',
  'margin', 'margin-top', 'margin-right', 'margin-bottom', 'margin-left',
  'margin-inline', 'margin-inline-start', 'margin-inline-end', 'margin-block',
  'gap', 'row-gap', 'column-gap', 'inset', 'top', 'right', 'bottom', 'left',
]);

// The design contract in its robust form: every rendered color must be
// built from the token palette's HUE families — neutral blue (250),
// the green action accent (143–145), the green healthy status (152),
// the status tones (25 down / 75 warn / 230 info), or achromatic
// white/black — at any lightness/chroma/alpha.
// Enumerating exact serialized values instead would fight Chromium's
// color-space normalization and the kit's opacity blends (border-collapse
// hairlines, status-ping mid-frames, color-mix hover fills), which are
// all token-derived but serialize as arbitrary sRGB/oklch intermediates.
// The per-family hue windows live inside the tokens-only test below.

test.beforeEach(async ({ page }) => {
  // No time freeze needed: rules are content-independent.
  // - reducedMotion: the app's own spinner stops (app.css).
  // - injected `*{animation:none}`: the kit's status-ping opacity keyframes
  //   (kit.css has no reduced-motion override) freeze at their base values
  //   instead of bleeding sRGB interpolation frames into computed styles —
  //   the same normalization toHaveScreenshot's animations:'disabled' does.
  await page.emulateMedia({ reducedMotion: 'reduce' });
  await page.addInitScript(() => {
    const style = document.createElement('style');
    style.textContent = '*,*::before,*::after{animation:none !important;transition:none !important}';
    document.addEventListener('DOMContentLoaded', () => document.head.append(style));
    // head exists already at init time for SPA document loads.
    document.head?.append(style);
  });
  await login(page);
});

test('dark-only color-scheme', async ({ page }) => {
  await page.goto('/');
  const scheme = await page.evaluate(() => {
    const html = document.documentElement;
    return html.style.colorScheme || getComputedStyle(html).colorScheme;
  });
  expect(scheme).toBe('dark');
});

test('tokens-only colors on all routes', async ({ page }) => {
  for (const route of ['/', '/quota', '/providers', '/models', '/routing', '/logs', '/keys', '/setup']) {
    await page.goto(route);
    await readyForCapture(page);
    // `route` is closure-scoped on the Node side and not visible inside the
    // browser callback — pass it in as an argument.
    const violations = await page.evaluate(
      ({ routeLabel }: { routeLabel: string }) => {
        // Token hue families in their native color spaces: oklch hues for
        // oklch() serializations, HSL windows for sRGB composites (oklch
        // hue 250 renders as HSL ~210-217 — the two scales differ, so
        // each serialization is checked in its own space).
        const oklchWindows: [number, number][] = [
          [245, 255], // neutral
          [140, 148], // action accent green
          [149, 155], // healthy status green
          [20, 30], // down red
          [70, 80], // warn amber
          [225, 235], // status info
        ];
        const srgbWindows: [number, number][] = [
          [185, 225], // neutral blue (oklch 250 → HSL ~210) + status-info (oklch 230 → HSL ~199)
          [115, 155], // action accent and healthy status green
          [10, 45], // down red (oklch 25 → HSL ~15–25)
          [30, 50], // warn amber (oklch 75 → HSL ~38–45)
        ];
        const inWindows = (h: number, ws: [number, number][]): boolean =>
          ws.some(([lo, hi]) => lo <= h && h <= hi);
        const offenders: string[] = [];
        const all = document.querySelectorAll<HTMLElement>('body *');
        for (const el of all) {
          if (!(el instanceof HTMLElement)) continue;
          const cs = getComputedStyle(el);
          for (const prop of ['color', 'backgroundColor', 'borderTopColor']) {
            const v = cs[prop as 'color'];
            if (!v) continue;
            let ok: boolean;
            if (v === 'rgba(0, 0, 0, 0)') ok = true;
            else if (v.startsWith('rgb(') || v.startsWith('rgba(')) {
              const parts = v
                .replace(/rgba?\(|\)/g, '')
                .split(',')
                .map((s) => Number(s.trim()));
              const [r = 0, g = 0, b = 0] = parts;
              const max = Math.max(r, g, b);
              const min = Math.min(r, g, b);
              if (max - min === 0) ok = true; // pure gray
              else {
                let h: number;
                if (max === r) h = ((g - b) / (max - min)) % 6;
                else if (max === g) h = (b - r) / (max - min) + 2;
                else h = (r - g) / (max - min) + 4;
                h = Math.round((h * 60 + 360) % 360);
                ok = inWindows(h, srgbWindows);
              }
            } else if (v.startsWith('oklch(')) {
              const m = v.match(/^oklch\(([\d.]+)\s+([\d.]+)\s+([\d.]+)/);
              // oklch() serializations are checked in their native hue space.
              ok =
                !!m &&
                (Number(m[2]) === 0 || inWindows(Math.round(Number(m[3])), oklchWindows));
            } else {
              // WebKit serializes color-mix(in oklab, ...) composites as
              // oklab(L a b) — the a/b axes are the same as oklch's, so the
              // hue (atan2(b, a)) checks against the oklch windows directly.
              const m = v.match(/^oklab\(([\d.]+)\s+(-?[\d.]+)\s+(-?[\d.]+)/);
              ok = !!m && (() => {
                const a = Number(m[2]);
                const b = Number(m[3]);
                const chroma = Math.sqrt(a * a + b * b);
                if (chroma === 0) return true; // achromatic
                if (chroma < 0.01) return true; // border-collapse hairline composites
                const hue = Math.round(((Math.atan2(b, a) * 180) / Math.PI + 360) % 360);
                return inWindows(hue, oklchWindows);
              })();
            }
            if (!ok) {
              offenders.push(`${routeLabel} ${el.tagName}.${el.className} ${prop}=${v}`);
            }
          }
        }
        return offenders;
      },
      { routeLabel: route },
    );

    expect(violations, `off-token colors on ${route}`).toEqual([]);
  }
});

test('the type scale ends at 13px', async ({ page }) => {
  const scale = ['--fs-xs', '--fs-sm', '--fs-base', '--fs-md', '--fs-lg', '--fs-xl', '--fs-2xl'];
  for (const token of scale) {
    const value = tokenValue(TOKENS_CSS, token);
    expect(value, `${token} is missing from the token layer`).not.toBe('');
    expect(pxValue(value), `${token}=${value} is below the 13px floor`).toBeGreaterThanOrEqual(13);
  }
  expect(pxValue(tokenValue(TOKENS_CSS, '--fs-xs')), '--fs-xs must be the 13px floor').toBe(13);

  // Every font-size in the two loaded stylesheets is one of those steps.
  for (const [file, css] of [['kit.css', KIT_CSS], ['app.css', APP_CSS]] as const) {
    const outside = [...stripComments(css).matchAll(/font-size\s*:\s*([^;}]+)/g)]
      .map((m) => (m[1] ?? '').trim())
      .filter((value) => !/^var\(--fs-[a-z0-9]+\)$/.test(value) && value !== 'inherit');
    expect(outside, `${file} declares font sizes outside the scale`).toEqual([]);
  }

  // And nothing rendered is smaller, including chips, log rows and labels.
  for (const route of ['/', '/quota', '/providers', '/providers/codex-oauth', '/models', '/routing', '/logs', '/keys', '/connect', '/setup']) {
    await page.goto(route);
    await readyForCapture(page);
    const tooSmall = await page.evaluate(() => {
      const hits: string[] = [];
      for (const el of document.querySelectorAll<HTMLElement>('body *')) {
        if (!(el instanceof HTMLElement)) continue;
        const hasText = Array.from(el.childNodes).some(
          (node) => node.nodeType === Node.TEXT_NODE && (node.textContent ?? '').trim() !== '',
        );
        if (!hasText) continue;
        if (!el.checkVisibility({ checkOpacity: true, checkVisibilityCSS: true })) continue;
        const rect = el.getBoundingClientRect();
        if (rect.width === 0 || rect.height === 0) continue;
        const size = parseFloat(getComputedStyle(el).fontSize);
        if (size < 13) {
          hits.push(`${el.tagName}.${el.className} ${size}px: ${(el.textContent ?? '').trim().slice(0, 30)}`);
        }
      }
      return hits;
    });
    expect(tooSmall, `text below 13px on ${route}`).toEqual([]);
  }
});

test('the kit uses the space and radius scales', async () => {
  const violations: string[] = [];
  for (const [file, css] of [['kit.css', KIT_CSS], ['app.css', APP_CSS]] as const) {
    const clean = stripComments(css);
    for (const match of clean.matchAll(/([a-zA-Z-]+)\s*:\s*([^;{}]+)[;}]/g)) {
      const property = match[1];
      const value = match[2]?.trim();
      if (property === undefined || value === undefined) continue;
      if (SPACE_PROPERTIES.has(property)) {
        // Tokens are the only lengths; 0 and the 1px hairline are exempt.
        const rest = value
          .replace(/var\(--space-\d+\)/g, '')
          .replace(/(?<![\w.])-?1px/g, '')
          .replace(/\b0\b/g, '')
          .replace(/%|\b(?:auto|inherit|none|calc|min|max|clamp|vh|vw|dvh|svh|lvh|em|rem)\b|[-+*/(),]/g, '');
        if (/px/.test(rest)) violations.push(`${file} ${property}: ${value}`);
      }
      if (property === 'border-radius') {
        const rest = value
          .replace(/var\(--radius-[a-z0-9]+\)/g, '')
          .replace(/\b0\b|\b50%\b|\binherit\b/g, '');
        if (/px|rem/.test(rest)) violations.push(`${file} border-radius: ${value}`);
      }
    }
  }
  expect(violations, 'raw spacing or radius lengths outside the scales').toEqual([]);

  for (let step = 1; step <= 9; step += 1) {
    expect(tokenValue(TOKENS_CSS, `--space-${step}`), `--space-${step} is missing`).not.toBe('');
  }
  expect(pxValue(tokenValue(TOKENS_CSS, '--space-1'))).toBe(2);
  expect(pxValue(tokenValue(TOKENS_CSS, '--space-9'))).toBe(40);
});

test('accent and status are separate roles', async ({ page }) => {
  // Token layer: a status token never aliases the action accent and back.
  for (const token of ['--status-up', '--status-warn', '--status-down', '--status-paused', '--status-info']) {
    expect(tokenValue(TOKENS_CSS, token), `${token} aliases the action accent`).not.toMatch(/--accent|--primary-/);
  }
  for (const token of ['--accent', '--primary-500', '--accent-dim', '--action-danger']) {
    expect(tokenValue(TOKENS_CSS, token), `${token} aliases a status tone`).not.toMatch(/--status-/);
  }

  // Component layer: status classes bind status tokens, action classes bind
  // the action accent. Status wins when a selector carries both kinds of
  // class (the notification dot inside an icon button, the error input).
  const statusSelector = /(?:^|[\s.])(badge|status-dot|mini|delta|chip|child-(?!op-)|chain-pill|num-to|num-cr|selbar|heat-cell|toast\.(?:up|warn|down)|feed-item\.sev-|usage-meter|setup-step-num|form-note|free-pick|is-error|is-valid|error|health)/;
  const actionSelector = /(?:^|[\s.])(btn|link-chip|tab|breadcrumb|input|select|filter-input|search|check|toggle|radio|rpill|user-menu|sidebar-link|iconbtn|collapse-toggle|pagination)|:focus-visible/;
  const violations: string[] = [];
  for (const match of stripComments(KIT_CSS).matchAll(/([^{}]+)\{([^{}]*)\}/g)) {
    const selectors = match[1];
    const body = match[2];
    if (selectors === undefined || body === undefined) continue;
    for (const selector of selectors.split(',').map((s) => s.trim())) {
      if (statusSelector.test(selector)) {
        if (/var\(--accent\b|var\(--primary-/.test(body)) {
          violations.push(`status rule uses the action accent: ${selector} {${body}}`);
        }
      } else if (actionSelector.test(selector)) {
        if (/var\(--status-/.test(body)) {
          violations.push(`action rule uses a status tone: ${selector} {${body}}`);
        }
      }
    }
  }
  expect(violations, 'accent/status cross-use in kit.css').toEqual([]);

  // Rendered roles: the action accent and the healthy status colour are
  // different values, and each class carries its own.
  await page.goto('/');
  await readyForCapture(page);
  const colors = await page.evaluate(() => {
    const host = document.createElement('div');
    host.setAttribute('aria-hidden', 'true');
    host.style.cssText = 'position:absolute;left:-9999px;top:0';
    host.innerHTML = `
      <button class="btn btn-ghost" id="probe-action">Action</button>
      <button class="link-chip" id="probe-link">Link</button>
      <span class="badge up" id="probe-status">Healthy</span>
      <span class="chip chip-healed" id="probe-healed">Healed</span>
      <span class="badge warn" id="probe-warn">Degraded</span>
      <button class="btn btn-danger" id="probe-danger">Delete</button>`;
    document.body.append(host);
    const read = (id: string) => getComputedStyle(document.getElementById(id) as HTMLElement).color;
    const result = {
      action: read('probe-action'),
      link: read('probe-link'),
      status: read('probe-status'),
      healed: read('probe-healed'),
      warn: read('probe-warn'),
      danger: read('probe-danger'),
    };
    host.remove();
    return result;
  });
  expect(colors.action, 'ghost button and link-chip share the action accent').toBe(colors.link);
  expect(colors.status, 'status badge and healed chip share the healthy tone').toBe(colors.healed);
  expect(colors.action, 'the action accent is not the healthy status tone').not.toBe(colors.status);
  expect(colors.warn, 'warning is a status tone, not the action accent').not.toBe(colors.action);
  expect(colors.danger, 'danger is an action role, not the action accent').not.toBe(colors.action);
});

test('the long-list table pattern is defined and scroll-safe', async ({ page }) => {
  const kit = stripComments(KIT_CSS);
  for (const cls of ['.table-wrap', '.table-tools', '.table-search', '.table-filters', '.table-count', '.table-scroll']) {
    expect(kit, `kit.css does not define ${cls}`).toContain(cls);
  }
  expect(kit, '.table-scroll must own horizontal scrolling').toMatch(/\.table-scroll\{[^}]*overflow:auto/);
  expect(kit, '.table-wrap must be allowed to shrink').toMatch(/\.table-wrap\{[^}]*min-width:0/);
  expect(kit, 'canvas grid items must be allowed to shrink').toMatch(/\.canvas>\*\{[^}]*min-width:0/);
  expect(kit, '.widget-body must be allowed to shrink').toMatch(/\.widget-body\{[^}]*min-width:0/);

  // A wide table in a narrow column scrolls inside .table-scroll and leaves
  // the page width unchanged — the phone rule.
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto('/');
  await readyForCapture(page);
  const probe = await page.evaluate(() => {
    // The real chain a page composes: canvas > w-full > widget > body > table.
    const host = document.createElement('div');
    host.style.cssText = 'width:320px';
    host.innerHTML = `
      <div class="canvas"><div class="w-full"><div class="widget"><div class="widget-body" style="padding:0">
        <div class="table-wrap">
          <div class="table-tools">
            <label class="table-search"><span class="search-ic"></span><input type="search" placeholder="Search logs" aria-label="Search logs"></label>
            <div class="table-filters"><select class="filter-input" aria-label="Status"><option>All</option></select></div>
            <span class="table-count">2 rows</span>
          </div>
          <div class="table-scroll" id="probe-scroll" tabindex="0">
            <table class="table">
              <thead><tr><th>One</th><th>Two</th><th>Three</th><th>Four</th><th>Five</th><th>Six</th><th>Seven</th><th>Eight</th></tr></thead>
              <tbody><tr><td>1</td><td>2</td><td>3</td><td>4</td><td>5</td><td>6</td><td>7</td><td>8</td></tr></tbody>
            </table>
          </div>
        </div>
      </div></div></div></div>`;
    document.body.append(host);
    const scroll = document.getElementById('probe-scroll') as HTMLElement;
    const tools = host.querySelector('.table-tools') as HTMLElement;
    const search = host.querySelector('.table-search input') as HTMLElement;
    const filter = host.querySelector('.table-filters select') as HTMLElement;
    const result = {
      pageWidth: document.documentElement.scrollWidth,
      viewport: window.visualViewport?.width ?? window.innerWidth,
      scrollWidth: scroll.scrollWidth,
      scrollClient: scroll.clientWidth,
      overflowX: getComputedStyle(scroll).overflowX,
      toolsWidth: tools.scrollWidth,
      toolsClient: tools.clientWidth,
      searchVisible: search.checkVisibility({ checkVisibilityCSS: true }),
      filterVisible: filter.checkVisibility({ checkVisibilityCSS: true }),
    };
    host.remove();
    return result;
  });
  expect(probe.searchVisible, 'the search field renders').toBe(true);
  expect(probe.filterVisible, 'the filter control renders').toBe(true);
  expect(probe.overflowX, '.table-scroll owns the horizontal axis').toBe('auto');
  expect(probe.scrollWidth, 'the wide table overflows its own container').toBeGreaterThan(probe.scrollClient);
  expect(probe.toolsWidth, 'the search/filter row wraps inside its width').toBeLessThanOrEqual(probe.toolsClient);
  expect(probe.pageWidth, 'the page never scrolls horizontally').toBeLessThanOrEqual(390);
  expect(probe.viewport).toBe(390);
});

test('no emoji in rendered output', async ({ page }) => {
  for (const route of ['/', '/providers', '/models', '/routing', '/logs', '/keys', '/settings', '/setup']) {
    await page.goto(route);
    await readyForCapture(page);
    const emoji = await page.evaluate(() => {
      // Emoji coverage: the main plane blocks + variation selector + flag
      // sequences. Inline SVG icons are the sanctioned alternative.
      // ️ must live in its own regex — combined with ranges in one
      // character class it is a no-misleading-character-class violation.
      const astral = /[\u{1F300}-\u{1FAFF}\u{1F1E6}-\u{1F1FF}]/u;
      const bmp = /[☀-➿]/;
      const variationSelector = /️/;
      const hits: string[] = [];
      for (const el of document.querySelectorAll('body *')) {
        const text = (el.textContent || '').trim();
        if (astral.test(text) || bmp.test(text) || variationSelector.test(text)) {
          hits.push(`${el.tagName}:${text.slice(0, 40)}`);
        }
      }
      return [...new Set(hits)];
    });
    expect(emoji, `emoji on ${route}`).toEqual([]);
  }
});
