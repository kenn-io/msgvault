import { test, expect, loginToMeetingArchive } from './fixtures/meeting-daemon';
import { selectWorkspace } from '../kit-ui';

test('picks the Around date from a calendar or typed text', async ({ page, daemon }) => {
  await loginToMeetingArchive(page, daemon);
  await expect.poll(async () => (await page.request.get(`${daemon.origin}/api/v1/timeline?around=2026-02-04`)).status(), {
    message: 'Timeline activity is ready',
    timeout: 30_000
  }).toBe(200);
  await selectWorkspace(page, 'Timeline');
  const view = page.getByRole('main', { name: 'Timeline' });
  await view.getByRole('tab', { name: 'Around' }).click();
  const picker = view.getByRole('button', { name: /^Around date/ });
  await picker.click();
  const typed = page.getByRole('textbox', { name: 'Type a date' });
  await typed.fill('Dec 15');
  const request = page.waitForRequest((req) => /^\d{4}-12-15$/.test(new URL(req.url()).searchParams.get('around') ?? ''));
  await typed.press('Enter');
  await request;
  await expect(view.getByRole('heading', { name: /Around Dec 15/ })).toBeVisible();
  await picker.click();
  await page.getByRole('textbox', { name: 'Type a date' }).fill('2026-02-04');
  await page.getByRole('textbox', { name: 'Type a date' }).press('Enter');
  await expect(view.getByRole('heading', { name: /Around Feb 4/ })).toBeVisible();
  await expect(picker).toContainText('Feb 4, 2026');
  await picker.click();
  await page.getByRole('textbox', { name: 'Type a date' }).fill('not a date');
  await page.getByRole('textbox', { name: 'Type a date' }).press('Enter');
  await expect(page.getByText('No date matches that')).toBeVisible();
  await page.keyboard.press('Escape');
  await view.getByRole('button', { name: 'Around', exact: true }).first().click();
  await expect(view.locator('[aria-current="true"]')).toBeVisible();
  await expect(picker).not.toContainText('Choose a date');
});
