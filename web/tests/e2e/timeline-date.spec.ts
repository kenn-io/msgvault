import { test, expect, loginToMeetingArchive } from './fixtures/meeting-daemon';
import { selectWorkspace } from '../kit-ui';

test('explains the date format when an Around date is not accepted', async ({ page, daemon }) => {
  await loginToMeetingArchive(page, daemon);
  await selectWorkspace(page, 'Timeline');
  const view = page.getByRole('main', { name: 'Timeline' });
  await view.getByRole('tab', { name: 'Around' }).click();
  await view.getByRole('textbox', { name: 'Around' }).fill('Dec 15');
  await view.getByRole('textbox', { name: 'Around' }).press('Enter');
  await expect(view.getByText('Enter a date in YYYY-MM-DD format, for example 2026-12-15, or an entry reference like msg:123.')).toBeVisible();
  await view.getByRole('textbox', { name: 'Around' }).fill('2026-02-04');
  await view.getByRole('textbox', { name: 'Around' }).press('Enter');
  await expect(view.getByRole('heading', { name: /Around Feb 4/ })).toBeVisible();
  await view.getByRole('textbox', { name: 'Around' }).fill(`msg:${daemon.generic.message_id}`);
  await view.getByRole('textbox', { name: 'Around' }).press('Enter');
  await expect(view.locator('[aria-current="true"]')).toContainText('Generic unknown duration');
});

test.describe('on a phone', () => {
  test.use({ viewport: { width: 390, height: 780 }, hasTouch: true, isMobile: true });

  test('keeps the example date on one line', async ({ page, daemon }) => {
    await loginToMeetingArchive(page, daemon);
    await selectWorkspace(page, 'Timeline');
    const view = page.getByRole('main', { name: 'Timeline' });
    await view.getByRole('tab', { name: 'Around' }).click();
    await view.getByRole('textbox', { name: 'Around' }).fill('Dec 15');
    await view.getByRole('textbox', { name: 'Around' }).press('Enter');
    for (const date of ['YYYY-MM-DD', '2026-12-15']) {
      const rects = await view.getByText(date, { exact: true }).evaluate((el) => el.getClientRects().length);
      expect(rects, `${date} wraps`).toBe(1);
    }
  });
});
