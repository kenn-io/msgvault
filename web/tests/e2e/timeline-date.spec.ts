import { test, expect, loginToMeetingArchive } from './fixtures/meeting-daemon';
import { selectWorkspace } from '../kit-ui';
import type { Page } from '@playwright/test';

// Opens the Around calendar, steps back to the month holding `date`, and picks it.
async function pickFromCalendar(page: Page, date: string): Promise<void> {
  await page.getByRole('button', { name: /^Around date/ }).click();
  const dialog = page.getByRole('dialog');
  const cell = dialog.locator(`[role="gridcell"][data-date="${date}"]`);
  const [year, month] = date.split('-').map(Number) as [number, number];
  const today = new Date();
  const steps = (today.getFullYear() - year) * 12 + (today.getMonth() + 1 - month);
  const button = dialog.getByRole('button', { name: steps > 0 ? 'Previous month' : 'Next month' });
  for (let i = 0; i < Math.abs(steps); i++) await button.click();
  await cell.click();
}

test('picks the Around date from a calendar', async ({ page, daemon }) => {
  await loginToMeetingArchive(page, daemon);
  await expect.poll(async () => (await page.request.get(`${daemon.origin}/api/v1/timeline?around=2026-02-04`)).status(), {
    message: 'Timeline activity is ready',
    timeout: 30_000
  }).toBe(200);
  await selectWorkspace(page, 'Timeline');
  const view = page.getByRole('main', { name: 'Timeline' });
  await view.getByRole('tab', { name: 'Around' }).click();
  const picker = view.getByRole('button', { name: /^Around date/ });
  await expect(picker).toContainText('Choose a date');
  await pickFromCalendar(page, '2026-02-04');
  await expect(view.getByRole('heading', { name: /Around Feb 4/ })).toBeVisible();
  await expect(picker).toContainText('Feb 4, 2026');
  // A row's Around action centers on that entry and the picker shows its day.
  await view.getByRole('button', { name: 'Around', exact: true }).first().click();
  await expect(view.locator('[aria-current="true"]')).toBeVisible();
  await expect(picker).not.toContainText('Choose a date');
  await expect(picker).toContainText('2026');
});
