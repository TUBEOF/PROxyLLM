import { expect, test } from '@playwright/test';
import { login } from './helpers';

// A provider's additional names are alternative model-ID prefixes: a client
// that calls "<name>/<model>" routes exactly like "<tag>/<model>". The
// provider page adds, renames and removes them, and what the API stores is
// what the page shows after a reload.

test('TestProviderTagNames_AddChangeAndRemove', async ({ page }) => {
  await login(page);
  await page.goto('/providers/ollama-cloud');
  await expect(page.getByRole('group', { name: 'Additional names' })).toBeVisible();
  // The name rows are seeded from the detail response; wait for it to land so
  // the seed cannot overwrite the row this test is about to add.
  await expect(page.getByText('Ollama key 1')).toBeVisible();

  const waitForSave = () =>
    page.waitForResponse((r) => r.url().includes('/tag-names') && r.request().method() === 'PUT');
  // A save that removes a name confirms first: the old prefix stops routing
  // as soon as the write lands.
  const confirmRemoval = async () => {
    const dialog = page.getByRole('dialog');
    await expect(dialog).toContainText('Change additional names');
    const response = waitForSave();
    await dialog.getByRole('button', { name: 'Save names' }).click();
    expect((await response).status()).toBe(200);
  };

  // Add a name; an addition needs no confirmation.
  await page.getByRole('button', { name: 'Add name' }).click();
  await page.getByRole('textbox', { name: 'Additional name 1', exact: true }).fill('cloud-alt');
  const added = waitForSave();
  await page.getByRole('button', { name: 'Save names' }).click();
  expect((await added).status()).toBe(200);
  await page.reload();
  await expect(page.getByRole('textbox', { name: 'Additional name 1', exact: true })).toHaveValue('cloud-alt');

  // Change it: the old prefix stops routing, so the save asks first.
  await page.getByRole('textbox', { name: 'Additional name 1', exact: true }).fill('cloud-alt-2');
  await page.getByRole('button', { name: 'Save names' }).click();
  await confirmRemoval();
  await page.reload();
  await expect(page.getByRole('textbox', { name: 'Additional name 1', exact: true })).toHaveValue('cloud-alt-2');
  const changed = await page.request.get('/api/admin/provider-types/ollama-cloud');
  const changedBody = await changed.json();
  expect(changedBody.settings?.tag_names).toEqual(['cloud-alt-2']);

  // Remove it; the save asks first and the stored list is empty again.
  await page.getByRole('button', { name: 'Remove additional name 1' }).click();
  await page.getByRole('button', { name: 'Save names' }).click();
  await confirmRemoval();
  await page.reload();
  await expect(page.getByRole('textbox', { name: 'Additional name 1', exact: true })).toHaveCount(0);
  const removed = await page.request.get('/api/admin/provider-types/ollama-cloud');
  const removedBody = await removed.json();
  expect(removedBody.settings?.tag_names ?? []).toEqual([]);
});
