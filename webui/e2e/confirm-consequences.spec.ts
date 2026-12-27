import { expect, test, type Page } from '@playwright/test';
import { login } from './helpers';

// Every destructive console action asks first and the question names its
// consequences: what is deleted with the object and what stops resolving.
// The counts come from the data the page has loaded; a category whose number
// would need another request is named without one.

// A provider type the catalogue no longer lists: the Providers page offers
// its accounts for deletion under "Removed provider types".
const REMOVED_CATALOG = {
  types: [
    {
      type: 'ollama-cloud',
      tag: 'ollama-cloud',
      label: 'Ollama Cloud',
      description: 'Fixture provider',
      kind: 'llm',
      auth: 'api_key',
      settings_fields: [],
      account_fields: [],
      usage_cookie: true,
      default_capabilities: {},
    },
  ],
};

const REMOVED_PROVIDERS = {
  providers: [
    { id: 'prv-legacy-1', type: 'legacy-embed', name: 'Legacy embed one', config: {}, enabled: true },
    { id: 'prv-legacy-2', type: 'legacy-embed', name: 'Legacy embed two', config: {}, enabled: true },
    { id: 'prv-ollama-1', type: 'ollama-cloud', name: 'Ollama key', config: {}, enabled: true },
  ],
};

// The additional-name tests use the anthropic type: no other spec writes its
// names, so the seeded list cannot race a parallel test.
const TAG_TYPE = 'anthropic';
const TAG_URL = `/api/admin/provider-types/${TAG_TYPE}/tag-names`;

async function seedTagNames(page: Page, names: string[]): Promise<void> {
  // Mutations need the CSRF token the server re-issues on authenticated
  // responses; page.request does not run the SPA's api client.
  const probe = await page.request.get('/api/admin/provider-types');
  const csrf = probe.headers()['x-csrf-token'];
  if (!csrf) throw new Error('missing CSRF token on the authenticated response');
  const response = await page.request.put(TAG_URL, {
    headers: { 'X-CSRF-Token': csrf },
    data: { tag_names: names },
  });
  expect(response.ok()).toBe(true);
}

async function openTagNamesPage(page: Page, names: string[]): Promise<void> {
  await seedTagNames(page, names);
  await page.goto(`/providers/${TAG_TYPE}`);
  await expect(page.getByRole('group', { name: 'Additional names' })).toBeVisible();
  await expect(page.getByRole('textbox', { name: 'Additional name 1', exact: true })).toHaveValue(names[0] ?? '');
}

test.afterEach(async ({ page }) => {
  // Leave the shared fixture's settings as they were found.
  await seedTagNames(page, []);
});

test('TestConfirmDialog_NamesConsequences_DeleteProvider', async ({ page }) => {
  await login(page);
  await page.route('**/api/admin/provider-types', (route) =>
    route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(REMOVED_CATALOG) }),
  );
  await page.route('**/api/admin/providers', (route) =>
    route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(REMOVED_PROVIDERS) }),
  );
  await page.goto('/providers');
  await expect(page.getByText('Removed provider types')).toBeVisible();

  await page.getByRole('button', { name: 'Delete removed-type account Legacy embed one' }).click();
  const dialog = page.getByRole('dialog');
  await expect(dialog).toContainText('Delete provider');
  await expect(dialog).toContainText('model rows');
  await expect(dialog).toContainText('1 other account');
  await expect(dialog).toContainText('fallback links');
  await expect(dialog).toContainText(/routing rules/i);
  await dialog.getByRole('button', { name: 'Cancel' }).click();
  await expect(dialog).toHaveCount(0);
});

test('TestConfirmDialog_NamesConsequences_ChangeTagName', async ({ page }) => {
  await login(page);
  await openTagNamesPage(page, ['confirm-alt']);

  await page.getByRole('textbox', { name: 'Additional name 1', exact: true }).fill('confirm-alt-2');
  await page.getByRole('button', { name: 'Save names' }).click();
  const dialog = page.getByRole('dialog');
  await expect(dialog).toContainText('Change additional names');
  await expect(dialog).toContainText('"confirm-alt"');
  await expect(dialog).toContainText('model-not-found');
  await expect(dialog).toContainText('anthropic/<model>');
  await dialog.getByRole('button', { name: 'Cancel' }).click();
  await expect(dialog).toHaveCount(0);
});

test('TestConfirmDialog_NamesConsequences_DeleteTagName', async ({ page }) => {
  await login(page);
  await openTagNamesPage(page, ['confirm-del']);

  await page.getByRole('button', { name: 'Remove additional name 1' }).click();
  await page.getByRole('button', { name: 'Save names' }).click();
  const dialog = page.getByRole('dialog');
  await expect(dialog).toContainText('Change additional names');
  await expect(dialog).toContainText('"confirm-del"');
  await expect(dialog).toContainText('stops routing');
  await expect(dialog).toContainText('anthropic/<model>');
  await dialog.getByRole('button', { name: 'Cancel' }).click();
  await expect(dialog).toHaveCount(0);
});

test('TestConfirmDialog_NamesConsequences_DeleteModel', async ({ page }) => {
  await login(page);
  await page.goto('/models');
  const group = page.locator('details.fieldset').filter({ hasText: 'Custom OpenAI-compatible' });
  if (!(await group.evaluate((el) => (el as HTMLDetailsElement).open))) {
    await group.locator('summary').click();
  }
  const card = group.locator('.widget').filter({ hasText: 'mdl-test' });
  await card.getByRole('button', { name: 'Delete' }).click();

  const dialog = page.getByRole('dialog');
  await expect(dialog).toContainText('Delete model');
  await expect(dialog).toContainText(/routing rules/i);
  await expect(dialog).toContainText('aliases');
  await expect(dialog).toContainText('fallback links');
  await dialog.getByRole('button', { name: 'Cancel' }).click();
  await expect(dialog).toHaveCount(0);
});

test('TestConfirmDialog_NamesConsequences_DeleteRoute', async ({ page }) => {
  await login(page);
  await page.goto('/routing');
  const row = page.locator('tbody tr').filter({ hasText: 'rule-claude' });
  await expect(row).toHaveCount(1);
  await row.getByRole('button', { name: 'Delete' }).click();

  const dialog = page.getByRole('dialog');
  await expect(dialog).toContainText('Delete routing rule');
  await expect(dialog).toContainText('chain of 2 entries');
  await expect(dialog).toContainText('implicit route');
  await dialog.getByRole('button', { name: 'Cancel' }).click();
  await expect(dialog).toHaveCount(0);
});

test('TestConfirmDialog_NamesConsequences_DeleteKey', async ({ page }) => {
  await login(page);
  await page.goto('/keys');
  const row = page.locator('tr').filter({ hasText: 'Claude Code' });
  await row.getByRole('button', { name: 'Delete' }).click();

  const dialog = page.getByRole('dialog');
  await expect(dialog).toContainText('Delete API key');
  await expect(dialog).toContainText('secret stops working immediately');
  await expect(dialog).toContainText('Historical request logs keep the key id');
  // The shared confirmation defaults focus to Cancel, never the destructive
  // button (and never the header's close control).
  await expect(dialog.getByRole('button', { name: 'Cancel' })).toBeFocused();
  await dialog.getByRole('button', { name: 'Cancel' }).click();
  await expect(dialog).toHaveCount(0);
});
