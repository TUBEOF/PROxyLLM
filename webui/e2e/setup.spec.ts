import { expect, test } from '@playwright/test';

// The first-run wizard (ADR-020). The server status is recomputed from the
// live lists; the spec stubs it and every write so each step can be driven
// deterministically. The real server's CSRF re-issue is mirrored on the
// stubbed GETs (a full-page navigation loses the in-memory token).

async function login(page: import('@playwright/test').Page) {
  await page.goto('/login');
  await page.getByLabel('Username').fill('admin');
  await page.getByLabel('Password').fill('proxyllm-e2e');
  await page.getByRole('button', { name: /sign in/i }).click();
  await expect(page.getByRole('link', { name: 'Quota' })).toBeVisible();
}

const catalog = {
  types: [
    {
      type: 'ollama-cloud', label: 'Ollama Cloud', description: 'Hosted Ollama models.',
      kind: 'llm', auth: 'api_key', settings_fields: [], account_fields: [],
      usage_cookie: true, default_capabilities: { streaming: true, tools: true },
    },
    {
      type: 'ollama-cloud-web', label: 'Ollama Cloud (Web Tools)', description: 'Hosted search and fetch.',
      kind: 'web_tool', auth: 'api_key', settings_fields: [], account_fields: [],
      usage_cookie: true, default_capabilities: null,
    },
    {
      type: 'codex-oauth', label: 'ChatGPT / Codex', description: 'Device sign-in.',
      kind: 'llm', auth: 'oauth',
      settings_fields: [{ key: 'issuer', label: 'Issuer', kind: 'url', required: true, hint: 'OAuth issuer' }],
      account_fields: [], usage_cookie: false, default_capabilities: { streaming: true, tools: true },
    },
  ],
};

const model = {
  id: 'ollama-cloud/test-model', provider_id: 'acc-1', name: 'test-model',
  capabilities: { vision: true }, compat: {}, priority: 0, origin: 'synced',
};

type Captured = { method: string; path: string; body: unknown };

async function stubWizard(page: import('@playwright/test').Page) {
  const captured: Captured[] = [];
  let needsSetup = true;
  let completed: string[] = [];
  let dismissed = false;

  await page.route('**/api/admin/**', async (route) => {
    const req = route.request();
    const url = new URL(req.url());
    const path = url.pathname;
    const method = req.method();
    const body = req.postData() !== null ? JSON.parse(req.postData() as string) : null;
    const ok = (payload: unknown) =>
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        headers: { 'X-CSRF-Token': 'setup-e2e-csrf' },
        body: JSON.stringify(payload),
      });

    if (path === '/api/admin/onboarding' && method === 'GET') {
      return ok({
        needs_setup: needsSetup,
        has_state: true,
        state: { version: 1, completed, dismissed, completed_at: dismissed ? 1 : 0 },
        counts: {
          providers: completed.includes('provider') ? 1 : 0,
          llm_providers: completed.includes('provider') ? 1 : 0,
          web_tools: completed.includes('web_tools') ? 1 : 0,
          models: completed.includes('provider') ? 1 : 0,
          routing_rules: 0,
          client_keys: completed.includes('key') ? 1 : 0,
        },
      });
    }
    if (path === '/api/admin/onboarding' && method === 'PUT') {
      captured.push({ method, path, body });
      const payload = body as { completed: string[]; dismissed: boolean; completed_at: number };
      completed = payload.completed;
      dismissed = payload.dismissed;
      if (dismissed || (payload.completed_at ?? 0) > 0) needsSetup = false;
      return ok({ state: { version: 1, completed, dismissed, completed_at: payload.completed_at } });
    }
    if (path === '/api/admin/provider-types' && method === 'GET') return ok(catalog);
    if (path === '/api/admin/provider-types/ollama-cloud' && method === 'GET') {
      return ok({ settings: {}, accounts: [] });
    }
    if (path === '/api/admin/provider-types/codex-oauth' && method === 'GET') {
      return ok({ settings: {}, accounts: [] });
    }
    if (path === '/api/admin/custom-providers' && method === 'POST') {
      captured.push({ method, path, body });
      return ok({
        provider: {
          id: 'acc-1', type: 'custom-openai', name: 'Setup Custom',
          config: { base_url: 'https://api.openai.com/v1', tag: 'setup-custom' }, enabled: true,
        },
      });
    }
    if (path.startsWith('/api/admin/provider-types/') && path.endsWith('/settings') && method === 'PUT') {
      captured.push({ method, path, body });
      return ok({ ok: true });
    }
    if (path === '/api/admin/provider-types/ollama-cloud/accounts' && method === 'POST') {
      captured.push({ method, path, body });
      return ok({ account: { id: 'acc-1', type: 'ollama-cloud', name: 'Primary', has_credential: true, enabled: true } });
    }
    if (path === '/api/admin/provider-types/ollama-cloud-web/accounts' && method === 'POST') {
      captured.push({ method, path, body });
      return ok({ account: { id: 'web-1', type: 'ollama-cloud-web', name: 'Web', has_credential: true, enabled: true } });
    }
    if (path === '/api/admin/provider-types/codex-oauth/accounts' && method === 'POST') {
      captured.push({ method, path, body });
      return ok({ account: { id: 'codex-1', type: 'codex-oauth', name: 'Codex', has_credential: false, enabled: true } });
    }
    if (path === '/api/admin/model-sync/run' && method === 'POST') {
      return ok({ last_run: { ran_at: 1, providers: [{ provider_id: 'acc-1', added: 1 }] } });
    }
    if (path === '/api/admin/models' && method === 'GET') return ok({ models: [model] });
    if (path.startsWith('/api/admin/models/test/') && method === 'POST') {
      return ok({ ok: true, latency_ms: 12, reply: 'OK' });
    }
    if (path === '/api/admin/accounts/usage/refresh/web-1' && method === 'POST') return ok({ ok: true });
    if (path === '/api/admin/capability-fallbacks' && method === 'GET') {
      return ok({ vision: [], web_search: [], web_fetch: [] });
    }
    if (path === '/api/admin/capability-fallbacks' && method === 'PUT') {
      captured.push({ method, path, body });
      return ok({ ok: true });
    }
    if (path === '/api/admin/settings' && method === 'GET') return ok({ entries: [] });
    if (path === '/api/admin/settings' && method === 'PUT') {
      captured.push({ method, path, body });
      return ok({ ok: true });
    }
    if (path === '/api/admin/keys' && method === 'POST') {
      captured.push({ method, path, body });
      return ok({ id: 'k1', key: 'pk_setup_test_secret' });
    }
    return route.continue();
  });

  return captured;
}

test('the wizard walks a fresh instance through provider, web tools, fallbacks, aliases and key', async ({ page }) => {
  await login(page);
  const captured = await stubWizard(page);
  await page.goto('/setup');

  await expect(page.getByRole('heading', { name: 'Welcome' })).toBeVisible();
  await page.getByRole('button', { name: 'Start' }).click();
  // The shell's "API keys" nav link is a substring match for getByLabel('API
  // key') now that every nav link carries its name; scope to the wizard card.
  const wizard = page.locator('.setup-card');

  // Provider + real model test.
  await wizard.getByLabel('Account name').fill('Primary');
  await wizard.getByLabel('API key').fill('ollama-key');
  await page.getByRole('button', { name: 'Connect and test' }).click();
  await expect(page.getByText(/Model test passed/)).toBeVisible();
  await page.getByRole('button', { name: 'Continue', exact: true }).click();

  // Web-tool account + credential probe.
  await wizard.getByLabel('Account name').fill('Web');
  await wizard.getByLabel('API key').fill('ollama-key');
  await page.getByRole('button', { name: 'Add and check' }).click();
  await expect(page.getByText(/Credential accepted/)).toBeVisible();
  await page.getByRole('button', { name: 'Continue', exact: true }).click();

  // Optional fallbacks.
  await page.getByLabel('Vision fallback model').selectOption(model.id);
  await page.getByRole('button', { name: 'Save fallbacks' }).click();
  await expect(page.getByText(/Fallbacks saved/)).toBeVisible();
  await page.getByRole('button', { name: /Continue to aliases/i }).click();

  // Aliases.
  await page.getByRole('button', { name: 'Save aliases' }).click();
  await expect(page.getByText(/Aliases saved/)).toBeVisible();
  await page.getByRole('button', { name: /Continue to api key/i }).click();

  // Key, shown once.
  await page.getByRole('button', { name: 'Create key' }).click();
  await expect(page.locator('.setup-key input')).toHaveValue('pk_setup_test_secret');
  await page.getByRole('button', { name: /Continue to connect a cli/i }).click();

  // Connect a CLI: the snippet uses the key just created.
  await expect(page.getByRole('heading', { name: 'Connect a CLI' })).toBeVisible();
  await expect(page.locator('.connect-snippet pre').first()).toContainText('pk_setup_test_secret');
  await page.getByRole('button', { name: 'Continue', exact: true }).click();
  await page.getByRole('button', { name: 'Finish setup' }).click();
  await expect(page).toHaveURL('/');
  await expect(page.getByRole('heading', { name: 'Finish setup' })).toHaveCount(0);

  const fallbackPut = captured.find((c) => c.path === '/api/admin/capability-fallbacks');
  expect(JSON.stringify(fallbackPut?.body)).toContain('web-1');
  expect(JSON.stringify(fallbackPut?.body)).toContain(model.id);
  const aliasPut = captured.find((c) => c.path === '/api/admin/settings');
  expect(JSON.stringify(aliasPut?.body)).toContain('claude-*');
  const progress = captured.filter((c) => c.path === '/api/admin/onboarding');
  expect(JSON.stringify(progress.at(-1)?.body)).toContain('"done"');
});

test('Skip for now dismisses the wizard without claiming completion', async ({ page }) => {
  await login(page);
  const captured = await stubWizard(page);
  await page.goto('/setup');
  await page.getByRole('button', { name: 'Skip for now' }).click();
  await expect(page).toHaveURL('/');
  const put = captured.filter((c) => c.path === '/api/admin/onboarding').at(-1);
  expect(JSON.stringify(put?.body)).toContain('"dismissed":true');
});

test('TestSetup_ProviderStepOffersCustomProviderForm', async ({ page }) => {
  await login(page);
  const captured = await stubWizard(page);
  await page.goto('/setup');
  await page.getByRole('button', { name: 'Start' }).click();

  // The custom-provider option sits beside the catalogue types; the step
  // then offers the same form the Providers page uses.
  await page.getByLabel('Provider type').selectOption('__custom__');
  // Scope to the wizard card: the shell's "API keys" nav link also matches
  // the API-key label.
  const wizard = page.locator('.setup-card');
  for (const label of ['Name', 'Endpoint', 'API key', 'Tag']) {
    await expect(wizard.getByLabel(label)).toBeVisible();
  }
  for (const label of ['Streaming', 'Tools', 'Images', 'Thinking']) {
    await expect(wizard.getByText(label, { exact: true })).toBeVisible();
  }

  await wizard.getByLabel('Name').fill('Setup Custom');
  await expect(wizard.getByLabel('Tag')).toHaveValue('setup-custom');
  await wizard.getByLabel('Endpoint').fill('https://api.openai.com/v1');
  await wizard.getByLabel('API key').fill('sk-setup-custom');
  await page.getByRole('button', { name: 'Connect custom provider' }).click();
  await expect(page.getByText(/Custom provider connected/)).toBeVisible();

  const post = captured.find((c) => c.path === '/api/admin/custom-providers');
  expect(JSON.stringify(post?.body)).toContain('https://api.openai.com/v1');
  expect(JSON.stringify(post?.body)).toContain('"tag":"setup-custom"');
});

test('the OAuth provider path creates a draft and offers device sign-in', async ({ page }) => {
  await login(page);
  await stubWizard(page);
  await page.goto('/setup');
  await page.getByRole('button', { name: 'Start' }).click();
  await page.getByLabel('Provider type').selectOption('codex-oauth');
  await page.getByLabel('Account name').fill('Codex');
  await page.getByRole('button', { name: 'Connect and test' }).click();
  await expect(page.getByRole('button', { name: 'Start device sign-in' })).toBeVisible();
});

test('the connect step is reachable from the step rail without a key', async ({ page }) => {
  await login(page);
  await stubWizard(page);
  await page.goto('/setup');
  const rail = page.getByRole('navigation', { name: 'Setup steps' });
  await rail.getByRole('button', { name: 'Connect a CLI' }).click();
  await expect(page.getByRole('heading', { name: 'Connect a CLI' })).toBeVisible();
  await expect(page.locator('.connect-snippet pre').first()).toContainText('pk_...');
});

// The server has no endpoint that reports whether an onboarding entry
// exists for a signed-out caller, so the fixture's control route clears the
// KV entry first and the seeded state is restored through the admin API.
// The shared fixture store is left as seeded for the specs that follow.
test('TestOnboarding_StartsAfterFirstSignIn', async ({ page, request }) => {
  await request.post('/__fixture__/onboarding/clear');
  try {
    await login(page);
    await expect(page).toHaveURL('/setup');
    await expect(page.getByRole('heading', { name: 'Set up PROxyLLM' })).toBeVisible();
  } finally {
    const status = await page.request.get('/api/admin/onboarding');
    await page.request.put('/api/admin/onboarding', {
      headers: { 'X-CSRF-Token': status.headers()['x-csrf-token'] ?? '' },
      data: {
        version: 1,
        completed: ['provider', 'web_tools', 'fallbacks', 'routing', 'key', 'done'],
        dismissed: false,
        completed_at: 1,
      },
    });
  }
});
