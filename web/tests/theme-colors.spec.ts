import { expect, test } from '@playwright/test';
import { mockArchiveLayout } from './archive-layout';

for (const hosted of [false, true]) {
  test(`dark colors in ${hosted ? 'hosted Quiet' : 'standalone'} mode`, async ({ page }) => {
    await page.emulateMedia({ colorScheme: 'dark' });
    if (hosted) {
      await page.addInitScript(() => {
        Object.assign(globalThis, { __KIT_UI_HOST_THEME__: 'quiet' });
      });
    }
    await mockArchiveLayout(page);
    await page.goto('/?workspace=everything');
    await expect(page.getByText('Synthetic archive subject')).toBeVisible();
    if (hosted) await expect(page.locator('html')).toHaveAttribute('data-kit-theme', 'quiet');
    await expect(page.locator('body')).toHaveCSS('background-color', 'rgb(12, 13, 16)');
    await expect(page.locator('aside.sidebar')).toHaveCSS('background-color', 'rgb(12, 13, 16)');
    const surface = await page.locator('html').evaluate((element) => getComputedStyle(element).getPropertyValue('--bg-surface').trim());
    expect(surface).toBe('#14151a');
    await expect(page.getByRole('button', { name: 'Filter' })).toHaveCSS('background-color', 'rgb(20, 21, 26)');
    await expect(page.locator('.kit-select-dropdown__trigger').first()).toHaveCSS('border-top-color', 'rgb(42, 44, 53)');
    await expect(page.locator('.kit-segmented').first()).toHaveCSS('background-color', 'rgb(20, 21, 26)');
  });
}
