import { expect, test } from '@playwright/test';
import { expectKitTheme } from './kit-ui';

test('interactive login keeps this browser’s appearance and loads daemon defaults once', async ({ page }) => {
  let settingsRequests = 0;
  await page.addInitScript(() => {
    localStorage.setItem('msgvault.appearance.theme', 'light');
    localStorage.setItem('msgvault.appearance.density', 'comfortable');
  });
  await page.route('**/api/session', (route) => route.fulfill({
    json: { auth_mode: 'required', https: true, plain_http_warning: false }
  }));
  await page.route('**/api/session/login', (route) => route.fulfill({
    json: { auth_mode: 'session', csrf_token: 'csrf-token', https: true, plain_http_warning: false }
  }));
  await page.route('**/api/v1/settings', (route) => {
    settingsRequests += 1;
    return route.fulfill({ json: {
      settings: [], pending_restart: false
    } });
  });
  await page.route('**/api/v1/explore', (route) => route.fulfill({ json: {
    rows: [], total_count: 0, cache_revision: 'login', search_provenance: {}
  } }));

  await page.goto('/');
  await page.getByLabel('API key').fill('test-key');
  await page.getByRole('button', { name: 'Log in' }).click();

  await expectKitTheme(page, 'light');
  await expect(page.locator('html')).toHaveAttribute('data-density', 'comfortable');
  await expect.poll(() => settingsRequests).toBe(1);
});
