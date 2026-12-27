import { expect, test } from '@playwright/test';
import { login } from './helpers';

// P0 interaction polish: focus contract, keyboard paths, destructive
// confirmation, named collapsed navigation, page frames and the empty-state
// live region. The fixture server is seeded; the error/empty cases stub the
// endpoint they need.

test.describe('interaction polish', () => {
  test.beforeEach(async ({ page }) => {
    await login(page);
  });

  test('a dialog traps focus, closes on Escape and restores the trigger', async ({ page }) => {
    await page.goto('/models');
    // The page groups models into collapsible sections with only the first
    // open; open every group so the cards are visible wherever the fixture's
    // models sit. Wait for the first group first: the models load after the
    // navigation, and an eager evaluate would find none.
    await page.locator('details.fieldset').first().waitFor();
    await page.locator('details.fieldset').evaluateAll((els) =>
      els.forEach((el) => { (el as HTMLDetailsElement).open = true; }),
    );
    const trigger = page.getByRole('button', { name: 'Edit' }).first();
    await trigger.click();
    const dialog = page.getByRole('dialog');
    await expect(dialog).toBeVisible();
    for (let i = 0; i < 12; i += 1) {
      await page.keyboard.press('Tab');
      const inside = await dialog.evaluate((el) => el.contains(document.activeElement));
      expect(inside, `tab ${i} left the dialog`).toBe(true);
    }
    await page.keyboard.press('Escape');
    await expect(dialog).toHaveCount(0);
    await expect(trigger).toBeFocused();
  });

  test('a destructive action asks first and Cancel keeps the object', async ({ page }) => {
    await page.goto('/models');
    await page.locator('details.fieldset').first().waitFor();
    await page.locator('details.fieldset').evaluateAll((els) =>
      els.forEach((el) => { (el as HTMLDetailsElement).open = true; }),
    );
    const cards = page.locator('.widget').filter({ has: page.getByRole('button', { name: 'Delete' }) });
    await expect(cards.first()).toBeVisible();
    const before = await cards.count();
    await cards.first().getByRole('button', { name: 'Delete' }).click();
    const dialog = page.getByRole('dialog');
    await expect(dialog).toBeVisible();
    await expect(dialog).toContainText('Delete model');
    await dialog.getByRole('button', { name: 'Cancel' }).click();
    await expect(dialog).toHaveCount(0);
    expect(await cards.count()).toBe(before);
  });

  test('a Logs parent row opens with Enter', async ({ page }) => {
    await page.goto('/logs');
    const row = page.locator('tbody tr.log-row').first();
    await row.focus();
    await page.keyboard.press('Enter');
    await expect(page.getByRole('dialog')).toBeVisible();
  });

  test('a Routing rule opens with Enter and reveals its actions on focus', async ({ page }) => {
    await page.goto('/routing');
    const row = page.locator('tbody tr').first();
    await row.focus();
    await expect(row.locator('.row-actions').first()).toHaveCSS('opacity', '1');
    await page.keyboard.press('Enter');
    await expect(page.getByRole('dialog')).toBeVisible();
  });

  test('TestRouting_ModelFallbackMatchesAreDirectional', async ({ page }) => {
    // A second model with the seeded gpt-5 wire name on another active,
    // credentialed provider: the pair the Matches list must offer.
    const csrf = async (): Promise<string> => {
      const probe = await page.request.get('/api/admin/models');
      const token = probe.headers()['x-csrf-token'];
      if (!token) throw new Error('missing CSRF token on the authenticated response');
      return token;
    };
    const targets = async (model: string): Promise<string[]> => {
      const response = await page.request.get(
        `/api/admin/model-fallbacks?model=${encodeURIComponent(model)}`,
      );
      expect(response.ok()).toBe(true);
      return ((await response.json()) as { targets: string[] }).targets;
    };
    const created = await page.request.put('/api/admin/models/mdl-gpt5-ollama', {
      headers: { 'X-CSRF-Token': await csrf() },
      data: { provider_id: 'prv-ollama-2', name: 'gpt-5' },
    });
    expect(created.ok()).toBe(true);
    try {
      await page.goto('/routing');
      const card = page.getByRole('group', { name: 'Model fallback' });
      await expect(card).toBeVisible();
      await expect(card.getByRole('heading', { name: 'Matches' })).toBeVisible();

      const forward = card.getByLabel('Fallback from mdl-gpt5 to mdl-gpt5-ollama');
      const reverse = card.getByLabel('Fallback from mdl-gpt5-ollama to mdl-gpt5');
      // The kit toggle hides its input; the operator clicks the label.
      const control = (label: string) => page.locator('label.toggle').filter({ has: page.getByLabel(label) });
      await expect(forward).not.toBeChecked();
      await expect(reverse).not.toBeChecked();

      // One switch sets one direction only.
      await control('Fallback from mdl-gpt5 to mdl-gpt5-ollama').click();
      await expect(forward).toBeChecked();
      await expect(reverse).not.toBeChecked();
      await expect.poll(() => targets('mdl-gpt5')).toEqual(['mdl-gpt5-ollama']);
      await expect.poll(() => targets('mdl-gpt5-ollama')).toEqual([]);

      // The reverse direction stays off until its own switch is set.
      await control('Fallback from mdl-gpt5-ollama to mdl-gpt5').click();
      await expect(reverse).toBeChecked();
      await expect.poll(() => targets('mdl-gpt5-ollama')).toEqual(['mdl-gpt5']);
      await expect.poll(() => targets('mdl-gpt5')).toEqual(['mdl-gpt5-ollama']);
    } finally {
      for (const model of ['mdl-gpt5', 'mdl-gpt5-ollama']) {
        await page.request.put('/api/admin/model-fallbacks', {
          headers: { 'X-CSRF-Token': await csrf() },
          data: { model, targets: [] },
        });
      }
      await page.request.delete('/api/admin/models/mdl-gpt5-ollama', {
        headers: { 'X-CSRF-Token': await csrf() },
      });
    }
  });

  test('TestRouting_ModelFallbackLinksDifferentNames', async ({ page }) => {
    // A pair with different wire names on two providers: the Matches list
    // never suggests it, so the Links form is the only way to create it.
    const csrf = async (): Promise<string> => {
      const probe = await page.request.get('/api/admin/models');
      const token = probe.headers()['x-csrf-token'];
      if (!token) throw new Error('missing CSRF token on the authenticated response');
      return token;
    };
    const targets = async (model: string): Promise<string[]> => {
      const response = await page.request.get(
        `/api/admin/model-fallbacks?model=${encodeURIComponent(model)}`,
      );
      expect(response.ok()).toBe(true);
      return ((await response.json()) as { targets: string[] }).targets;
    };
    const created = await page.request.put('/api/admin/models/mdl-manual-link', {
      headers: { 'X-CSRF-Token': await csrf() },
      data: { provider_id: 'prv-ollama-2', name: 'manual-link-model' },
    });
    expect(created.ok()).toBe(true);
    try {
      await page.goto('/routing');
      const card = page.getByRole('group', { name: 'Model fallback' });
      await expect(card.getByRole('heading', { name: 'Links' })).toBeVisible();
      await card.getByLabel('Source model').selectOption('mdl-gpt5');
      await card.getByLabel('Target model on another provider').selectOption('mdl-manual-link');

      // One direction per add: A → B leaves B's list empty.
      await expect(page.getByLabel('Link direction A to B')).toBeChecked();
      await expect(page.getByLabel('Link direction B to A')).not.toBeChecked();
      await card.getByRole('button', { name: 'Add link' }).click();
      await expect.poll(() => targets('mdl-gpt5')).toEqual(['mdl-manual-link']);
      await expect.poll(() => targets('mdl-manual-link')).toEqual([]);

      // The reverse direction is its own action and does not touch A's list.
      await page.locator('label.toggle').filter({ has: page.getByLabel('Link direction A to B') }).click();
      await page.locator('label.toggle').filter({ has: page.getByLabel('Link direction B to A') }).click();
      await card.getByRole('button', { name: 'Add link' }).click();
      await expect.poll(() => targets('mdl-manual-link')).toEqual(['mdl-gpt5']);
      await expect.poll(() => targets('mdl-gpt5')).toEqual(['mdl-manual-link']);

      // The stored-link list renders the pair; removing it asks first and
      // names the consequence.
      await card
        .getByRole('button', { name: 'Remove fallback link from mdl-gpt5 to mdl-manual-link' })
        .click();
      const dialog = page.getByRole('dialog');
      await expect(dialog).toContainText('Remove fallback link');
      await expect(dialog).toContainText('loses this target in its fallback order');
      await expect.poll(() => targets('mdl-gpt5')).toEqual(['mdl-manual-link']);
      await dialog.getByRole('button', { name: 'Remove link' }).click();
      await expect(dialog).toHaveCount(0);
      await expect.poll(() => targets('mdl-gpt5')).toEqual([]);
      await expect.poll(() => targets('mdl-manual-link')).toEqual(['mdl-gpt5']);
    } finally {
      for (const model of ['mdl-gpt5', 'mdl-manual-link']) {
        await page.request.put('/api/admin/model-fallbacks', {
          headers: { 'X-CSRF-Token': await csrf() },
          data: { model, targets: [] },
        });
      }
      await page.request.delete('/api/admin/models/mdl-manual-link', {
        headers: { 'X-CSRF-Token': await csrf() },
      });
    }
  });

  test('the collapsed rail keeps every nav link named', async ({ page }) => {
    if ((page.viewportSize()?.width ?? 0) <= 768) {
      // On a phone the sidebar is an off-canvas drawer opened by the same
      // toggle, not the desktop rail; every link must still be named.
      await page.getByRole('button', { name: 'Expand sidebar' }).click();
      await expect(page.locator('.sidebar')).toHaveClass(/mobile-open/);
      await expect(page.getByRole('link', { name: 'Overview' })).toHaveAccessibleName('Overview');
      await expect(page.getByRole('link', { name: 'Routing' })).toHaveAccessibleName('Routing');
      // The open drawer covers the toggle; navigation is what closes it.
      await page.getByRole('link', { name: 'Routing' }).click();
      await expect(page.locator('.sidebar')).not.toHaveClass(/mobile-open/);
      return;
    }
    await page.getByRole('button', { name: 'Collapse sidebar' }).click();
    await expect(page.locator('.sidebar')).toHaveClass(/collapsed/);
    await expect(page.getByRole('link', { name: 'Overview' })).toHaveAccessibleName('Overview');
    await expect(page.getByRole('link', { name: 'Routing' })).toHaveAccessibleName('Routing');
    await page.reload();
    await expect(page.locator('.sidebar')).toHaveClass(/collapsed/);
    await page.getByRole('button', { name: 'Expand sidebar' }).click();
    await expect(page.locator('.sidebar')).not.toHaveClass(/collapsed/);
  });

  test('the provider page keeps its frame when the catalog fails', async ({ page }) => {
    await page.route('**/api/admin/provider-types', (route) =>
      route.fulfill({ status: 500, contentType: 'application/json', body: '{"error":"boom"}' }),
    );
    await page.goto('/providers');
    await expect(page.getByRole('heading', { name: 'Providers', exact: true })).toBeVisible();
    await expect(page.locator('.empty[role="alert"]')).toContainText('boom');
  });

  test('an empty route announces itself with a next action', async ({ page }) => {
    await page.route('**/api/admin/models', (route) =>
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ models: [] }),
      }),
    );
    await page.goto('/models');
    const empty = page.locator('.empty[role="status"]');
    await expect(empty).toBeVisible();
    await expect(empty).toContainText('No models');
  });
});
