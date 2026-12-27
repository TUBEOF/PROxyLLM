import { expect, test } from '@playwright/test';
import { login } from './helpers';

// A custom provider is created from the Providers page and is a card of its
// own: its endpoint lives on the provider, not in the shared custom-openai
// type settings. The page it opens carries the settings, the
// keys and the models those keys serve.

test('TestProviders_AddCustomProviderShowsCardAndPage', async ({ page }) => {
  await login(page);
  await page.goto('/providers');

  await page.getByRole('button', { name: 'Add custom provider' }).click();
  const dialog = page.getByRole('dialog');
  await expect(dialog).toBeVisible();

  // The shared form: name, endpoint, key, tag and the four pins. The card
  // image is uploaded on the provider's own page once it exists.
  for (const label of ['Name', 'Endpoint', 'API key', 'Tag']) {
    await expect(dialog.getByLabel(label)).toBeVisible();
  }
  for (const label of ['Streaming', 'Tools', 'Images', 'Thinking']) {
    await expect(dialog.getByText(label, { exact: true })).toBeVisible();
  }

  await dialog.getByLabel('Name').fill('E2E Custom');
  // The tag is derived from the name and stays editable before saving.
  await expect(dialog.getByLabel('Tag')).toHaveValue('e2e-custom');
  await dialog.getByLabel('Endpoint').fill('https://api.openai.com/v1');
  await dialog.getByLabel('API key').fill('sk-e2e-custom');
  await dialog.getByRole('button', { name: 'Add provider' }).click();
  await expect(dialog).toHaveCount(0);

  const card = page.locator('.provider-type-card').filter({ hasText: 'E2E Custom' });
  await expect(card).toBeVisible();
  await expect(card).toContainText('https://api.openai.com/v1');

  await card.click();
  await expect(page).toHaveURL(/\/providers\/custom\//);
  await expect(page.getByRole('heading', { name: 'E2E Custom' })).toBeVisible();
  await expect(page.getByLabel('Endpoint')).toHaveValue('https://api.openai.com/v1');
  await expect(page.getByRole('heading', { name: 'Keys' })).toBeVisible();
  await expect(page.getByRole('heading', { name: 'Models', exact: true })).toBeVisible();
  await expect(page.locator('tr', { hasText: 'E2E Custom' })).toBeVisible();

  // Leave the shared fixture as it was found: deleting the only key removes
  // the provider row (and with it the card).
  await page.getByRole('button', { name: 'Delete' }).first().click();
  await page.getByRole('dialog').getByRole('button', { name: 'Delete' }).click();
  await expect(page).toHaveURL('/providers');
  await expect(page.locator('.provider-type-card').filter({ hasText: 'E2E Custom' })).toHaveCount(0);
});
