import { expect, Page, test } from '@playwright/test';
import { login } from './helpers';

// A custom provider's card mark is the uploaded raster image when one exists,
// and the console's default provider mark when not. The image is uploaded on
// the provider's page and served back through the authenticated logo route,
// so the card renders the stored bytes rather than a client-side preview.

// One-pixel PNG: enough to prove the route serves a decodable image.
const LOGO_PNG = Buffer.from(
  'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=',
  'base64',
);

async function createProvider(page: Page, name: string): Promise<void> {
  await page.getByRole('button', { name: 'Add custom provider' }).click();
  const dialog = page.getByRole('dialog');
  await dialog.getByLabel('Name').fill(name);
  await dialog.getByLabel('Endpoint').fill('https://api.openai.com/v1');
  await dialog.getByRole('button', { name: 'Add provider' }).click();
  await expect(dialog).toHaveCount(0);
  await expect(page.locator('.provider-type-card').filter({ hasText: name })).toBeVisible();
}

async function deleteProvider(page: Page, name: string): Promise<void> {
  await page.locator('.provider-type-card').filter({ hasText: name }).click();
  await page.getByRole('button', { name: 'Delete' }).first().click();
  await page.getByRole('dialog').getByRole('button', { name: 'Delete' }).click();
  await expect(page).toHaveURL('/providers');
  await expect(page.locator('.provider-type-card').filter({ hasText: name })).toHaveCount(0);
}

test('TestProviderLogo_ShowsImageOrDefault', async ({ page }) => {
  await login(page);
  await page.goto('/providers');
  await createProvider(page, 'E2E Logo Default');
  await createProvider(page, 'E2E Logo With Image');

  // Without an image the default mark renders, and no image is requested.
  const defaultCard = page.locator('.provider-type-card').filter({ hasText: 'E2E Logo Default' });
  await expect(defaultCard.locator('.provider-logo svg')).toBeVisible();
  await expect(defaultCard.locator('.provider-logo img')).toHaveCount(0);

  // Upload on the provider's own page: the preview is the served image.
  await page.locator('.provider-type-card').filter({ hasText: 'E2E Logo With Image' }).click();
  await expect(page).toHaveURL(/\/providers\/custom\//);
  const uploaded = page.waitForResponse(
    (r) => r.url().includes('/logo') && r.request().method() === 'POST',
  );
  await page.getByLabel('Logo', { exact: true }).setInputFiles({
    name: 'mark.png',
    mimeType: 'image/png',
    buffer: LOGO_PNG,
  });
  expect((await uploaded).status()).toBe(200);
  const preview = page.locator('.provider-logo img');
  await expect(preview).toBeVisible();
  await expect(preview).toHaveJSProperty('naturalWidth', 1);

  // The card renders the stored image; the provider without one keeps the
  // default mark.
  await page.goto('/providers');
  const imageCard = page.locator('.provider-type-card').filter({ hasText: 'E2E Logo With Image' });
  const image = imageCard.locator('.provider-logo img');
  await expect(image).toBeVisible();
  await expect(image).toHaveAttribute('src', /\/api\/admin\/custom-providers\/.+\/logo/);
  await expect(image).toHaveJSProperty('naturalWidth', 1);
  await expect(defaultCard.locator('.provider-logo svg')).toBeVisible();
  await expect(defaultCard.locator('.provider-logo img')).toHaveCount(0);

  // Leave the shared fixture as it was found.
  await deleteProvider(page, 'E2E Logo With Image');
  await deleteProvider(page, 'E2E Logo Default');
});
