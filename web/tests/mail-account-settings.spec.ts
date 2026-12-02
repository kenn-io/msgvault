import { expect, test, type Page } from '@playwright/test';
import { stubOperationStatus } from './kit-ui';

const description = 'Senders can see when their images load and learn this computer\'s address. Applies to mail synced after a restart.';

async function stubShell(page: Page) {
  await stubOperationStatus(page);
  await page.route('**/api/session', route => route.fulfill({ json: { auth_mode: 'loopback', https: false, plain_http_warning: false } }));
  await page.route('**/api/v1/saved-views', route => route.fulfill({ json: { saved_views: [] } }));
  await page.route('**/api/v1/carddav/connections', route => route.fulfill({ json: { connections: [] } }));
  await page.route('**/api/v1/sources/status', route => route.fulfill({ json: { sources: [{
    id: 1, source_type: 'imap', identifier: 'imaps://reader@example.com', display_name: 'Reader',
    last_sync_at: null, updated_at: '2026-07-19T10:00:00Z', active_sync: null, latest_sync: null, last_successful_sync: null,
    can_sync: true, scheduled: true, schedule: '15 3 * * 2', next_sync_at: null
  }] } }));
  await page.route('**/api/v1/sources/1/sync-settings', route => route.fulfill({ headers: { ETag: '"one"' }, json: {
    enabled: true, schedule: '15 3 * * 2', skip_folders: ['Junk'], pending_restart: false
  } }));
  await page.route('**/api/v1/settings', route => route.fulfill({ headers: { ETag: '"one"' }, json: {
    groups: [{ id: 'sources', label: 'Sources', sections: [{ id: 'shared', label: 'All sources' }, { id: 'email', label: 'Email' }] }],
    settings: [
      { key: 'sync.rate_limit_qps', group: 'sources', section: 'shared', label: 'Requests per second', kind: 'integer', value: { integer: 5 }, restart_required: true },
      { key: 'sync.archive_remote_images', group: 'sources', section: 'email', label: 'Download remote images in email', description, kind: 'boolean', value: { boolean: false }, restart_required: true }
    ],
    pending_restart: false
  } }));
}

test('mail account schedule editor lines up with its pickers', async ({ page }) => {
  await page.setViewportSize({ width: 880, height: 900 });
  await stubShell(page);
  await page.goto('/?workspace=sources');
  await page.getByRole('button', { name: 'Details for Reader' }).click();
  const section = page.getByRole('region', { name: 'Schedule and import rules' });
  const editor = section.locator('.cron__editor');
  await expect(editor).toBeVisible();
  const [preset, cron, zone] = await Promise.all([
    section.locator('.kit-select-dropdown__trigger').boundingBox(),
    editor.boundingBox(),
    section.locator('.kit-typeahead__trigger').boundingBox()
  ]);
  for (const box of [preset!, zone!]) {
    expect(box.height).toBe(cron!.height);
    expect(box.y).toBe(cron!.y);
  }
});

test('remote-image note stays within the settings column', async ({ page }) => {
  await page.setViewportSize({ width: 2560, height: 1200 });
  await stubShell(page);
  await page.goto('/?explore=' + encodeURIComponent(JSON.stringify({ workspace: 'settings', settingsCategory: 'sources' })));
  const note = page.getByText(description);
  await expect(note).toBeVisible();
  const width = await note.evaluate(element => element.getBoundingClientRect().width / parseFloat(getComputedStyle(document.documentElement).fontSize));
  expect(width).toBeLessThanOrEqual(30);
});
