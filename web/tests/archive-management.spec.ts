import { stubOperationStatus } from './kit-ui';
import { expect, test, type Locator } from '@playwright/test';
import { batch as deletionBatch } from '../src/lib/deletions/fixtures.test-support';

test.beforeEach(async ({ page }) => {
  await page.route('**/api/v1/saved-views', route => route.fulfill({ json: { saved_views: [] } }));
  await stubOperationStatus(page);
});

const row = {
  key: 'source:1:message:m1', kind: 'message', message_type: 'email', conversation_type: 'email',
  title: 'Reviewed message', preview: 'Exact selection', occurred_at: '2026-07-19T10:00:00Z',
  source_id: 1, source_identifier: 'archive@example.com', source_type: 'gmail',
  participant_labels: ['Archive Owner'], participant_ids: [1], attachment_count: 1,
  attachment_size: 20, has_attachments: true, deleted_from_source: false,
  message_count: 1, match: {}
};

async function expectFittedCommand(command: Locator) {
  await expect(command).toBeVisible();
  const gap = await command.evaluate(element => {
    const range = document.createRange();
    range.selectNodeContents(element.querySelector('code')!);
    return (element.getBoundingClientRect().right - range.getBoundingClientRect().right) / parseFloat(getComputedStyle(element).fontSize);
  });
  expect(gap).toBeLessThan(3);
}

for (const workspace of ['Sources', 'Staged deletions']) {
  test(`${workspace} keeps long lists scrollable within the workspace`, async ({ page }) => {
    await page.setViewportSize({ width: 1280, height: 520 });
    await page.route('**/api/session', route => route.fulfill({ json: { auth_mode: 'loopback', https: false, plain_http_warning: false } }));
    await page.route('**/api/v1/carddav/connections', route => route.fulfill({ json: { connections: [] } }));
    await page.route('**/api/v1/sources/status', route => route.fulfill({ json: { sources: Array.from({ length: 30 }, (_, index) => ({
      id: index + 1, source_type: 'gmail', identifier: `archive-${index + 1}@example.com`, display_name: `Archive ${index + 1}`,
      last_sync_at: null, updated_at: row.occurred_at, active_sync: null, latest_sync: null, last_successful_sync: null,
      can_sync: false, scheduled: false, sync_unavailable_reason: 'sync_not_configured', next_sync_at: null
    })) } }));
    const batches = Array.from({ length: 30 }, (_, index) => ({
      id: `batch-${index + 1}`, status: 'pending', message_count: index + 1,
      created_at: new Date(Date.UTC(2026, 6, 19, 10, index)).toISOString(), created_by: 'api'
    }));
    await page.route('**/api/v1/deletions', route => route.fulfill({ json: { manifests: batches } }));
    await page.goto(`/?workspace=${workspace === 'Sources' ? 'sources' : 'deletions'}`);
    const table = page.getByRole('table', { name: workspace });
    await expect(table.getByRole('row')).toHaveCount(31);
    const lastRow = table.getByRole('row').last();
    const scroller = table.locator('..');
    await expect.poll(() => scroller.evaluate(element => element.scrollHeight - element.clientHeight)).toBeGreaterThan(0);
    await scroller.hover();
    await page.mouse.wheel(0, 5000);
    await expect(lastRow).toBeInViewport();
    if (workspace === 'Staged deletions') {
      const command = page.getByRole('button', { name: 'Copy command: msgvault delete-staged', exact: true });
      await expect(command).toBeInViewport();
      await expectFittedCommand(command);
    }
  });
}

test('source commands fit their text and match their labels', async ({ page }) => {
  await page.route('**/api/session', route => route.fulfill({ json: { auth_mode: 'loopback', https: false, plain_http_warning: false } }));
  await page.route('**/api/v1/carddav/connections', route => route.fulfill({ json: { connections: [] } }));
  await page.route('**/api/v1/settings', route => route.fulfill({ json: { settings: [] } }));
  await page.route('**/api/v1/sources/status', route => route.fulfill({ json: { sources: [
    { id: 1, source_type: 'imap', identifier: 'archive@example.com', display_name: 'Archive', can_sync: false, scheduled: false, sync_unavailable_reason: 'scheduler_unavailable' },
    { id: 2, source_type: 'beeper', identifier: 'a', display_name: 'Signal', can_sync: false, scheduled: false, sync_unavailable_reason: 'reanchor_required' }
  ] } }));
  await page.route('**/api/v1/mail-sign-in', route => route.request().method() === 'GET'
    ? route.fulfill({ json: { google_client: true, microsoft_client: false, microsoft_redirect_uri: 'http://localhost:8089/callback/microsoft' } })
    : new Promise(() => {}));
  await page.goto('/?workspace=sources');

  await page.getByRole('button', { name: 'Details for Archive', exact: true }).click();
  const mail = page.getByRole('dialog', { name: 'Archive', exact: true });
  await expect(mail.getByText('Run msgvault sync-full --source-id 1 to sync.')).toHaveCSS('font-size', '14px');
  await mail.getByRole('button', { name: 'Close' }).click();

  await page.getByRole('button', { name: 'Details for Signal', exact: true }).click();
  const sync = page.getByRole('region', { name: 'Sync', exact: true });
  const syncCommand = sync.getByRole('button', { name: 'Copy command: msgvault sync-beeper reanchor --account a', exact: true });
  await expectFittedCommand(syncCommand);
  const statusSize = await sync.getByText('Re-anchor required').evaluate(element => getComputedStyle(element).fontSize);
  await expect(syncCommand.locator('code')).toHaveCSS('font-size', statusSize);
  await page.getByRole('dialog', { name: 'Signal', exact: true }).getByRole('button', { name: 'Close' }).click();

  await page.getByRole('button', { name: 'Add source…' }).click();
  await page.getByRole('button', { name: 'Gmail Includes Google Workspace' }).click();
  await page.getByLabel('Email address').fill('reader@example.com');
  await page.getByRole('button', { name: 'Sign in with Google' }).click();
  const signIn = page.getByRole('button', { name: 'Copy command: ssh -L "8089:localhost:8089" user@server', exact: true });
  await expectFittedCommand(signIn);
  const leadInSize = await page.getByText('Using msgvault from another computer?', { exact: false }).evaluate(element => getComputedStyle(element).fontSize);
  await expect(signIn.locator('code')).toHaveCSS('font-size', leadInSize);
});

function syncRun(status: string, processed: number) {
  return {
    id: 9, source_id: 1, started_at: '2026-07-19T10:00:00Z', completed_at: null,
    status, messages_processed: processed, messages_added: processed, messages_updated: 0,
    errors_count: 0, error_message: null, cursor_before: null, cursor_after: null
  };
}

for (const failure of ['mail sync', 'contacts sync', 'contacts status']) {
  test(`Sources keeps ${failure} errors and recovery controls visible in the narrow panel`, async ({ page }) => {
    await page.setViewportSize({ width: 420, height: 860 });

    const status = { configured: true, available: true, credential_configured: true, enabled: false, scheduled: false, schedule: '',
      account: { base_url: 'https://contacts.example.com/', username: 'contacts@example.com' }, active: null, latest: null, latest_successful: null };
    await page.route('**/api/session', route => route.fulfill({ json: { auth_mode: 'loopback', https: false, plain_http_warning: false } }));
    await page.route('**/api/v1/settings', route => route.fulfill({ json: { settings: [] } }));
    await page.route('**/api/v1/sources/status', route => {
      return route.fulfill({ json: { sources: [{ id: 1, source_type: 'gmail', identifier: 'archive@example.com', display_name: 'Archive',
        last_sync_at: null, updated_at: row.occurred_at, active_sync: null, latest_sync: null, last_successful_sync: null,
        can_sync: true, scheduled: true, next_sync_at: null }] } });
    });
    await page.route('**/api/v1/carddav/connections', route => route.fulfill({ json: { connections: [{ connection: 'default', orphaned: false, status }] } }));
    await page.route('**/api/v1/carddav/status**', route => route.fulfill(failure === 'contacts status' ? { status: 500, json: {} } : { json: status }));
    await page.route('**/api/v1/carddav/books**', route => route.fulfill({ json: { books: [] } }));
    await page.route('**/api/v1/carddav/runs**', route => route.fulfill({ json: { runs: [] } }));
    await page.route('**/api/v1/carddav/sync', route => {
      return route.fulfill(failure === 'contacts sync' ? { status: 400, json: {} } : { json: { status: 'succeeded' } });
    });
    await page.route('**/api/v1/sync/archive%40example.com**', route => {
      return route.fulfill({ status: 500, json: { message: 'Source sync rejected' } });
    });
    await page.goto('/?workspace=sources');
    const label = failure === 'mail sync' ? 'Archive' : 'contacts@example.com';
    await page.getByRole('button', { name: `Details for ${label}`, exact: true }).click();
    const panel = page.getByRole('dialog', { name: label, exact: true });
    await panel.getByRole('button', { name: 'Sync now', exact: true }).click();
    const message = failure === 'mail sync' ? 'Source sync rejected' : failure === 'contacts sync' ? 'Unable to start CardDAV sync.' : 'Unable to load CardDAV status.';
    const alert = panel.getByRole('alert').filter({ hasText: message });
    await expect(alert).toBeInViewport();
    if (failure === 'contacts status') {
      await expect(panel.getByRole('alert', { name: 'Sync state', exact: true })).toBeInViewport();
      await expect(panel.getByRole('button', { name: 'Retry sync state', exact: true })).toBeInViewport();
    } else {
      await expect(panel.getByRole('button', { name: 'Sync now', exact: true })).toBeInViewport();
    }
  });
}

test('archive management workspaces preserve reviewed authority and daemon job boundaries', async ({ page }) => {
  const preflights: unknown[] = [];
  let staged = false;
  const sourceRequests: Array<{ method: string; accept: string | null }> = [];
  let syncStarted = false;

  await page.route('**/api/session', (route) => route.fulfill({
    json: { auth_mode: 'loopback', https: false, plain_http_warning: false }
  }));
  await page.route('**/api/v1/explore/preflight', (route) => {
    preflights.push(route.request().postDataJSON());
    return route.fulfill({ json: {
      count: 1, deletable_count: 1, estimated_bytes: 20, cache_revision: 'cache-management', search_provenance: {},
      unavailable_actions: [{ action: 'open_in_source', reason: 'trusted_source_link_unavailable' }],
      action_targets: [{ action: 'export', message_id: 1, filename: 'message-1.eml' }],
      operation_token: 'operation-1', expires_at: '2026-07-19T10:05:00Z'
    } });
  });
  await page.route('**/api/v1/explore', (route) => route.fulfill({ json: {
    rows: [row], total_count: 1, cache_revision: 'cache-management', search_provenance: {}
  } }));
  const batch = deletionBatch('batch-1', 'pending', 1);
  await page.route('**/api/v1/deletions', route => {
    if (route.request().method() === 'POST') {
      staged = true;
      return route.fulfill({ status: 201, json: { id: 'batch-1', message_count: 1 } });
    }
    return route.fulfill({ json: { manifests: staged ? [batch] : [] } });
  });
  await page.route('**/api/v1/deletions/batch-1', route => {
    return route.fulfill({ json: { ...batch, account: 'archive@example.com' } });
  });
  await page.route('**/api/v1/sources/status', (route) => {
    sourceRequests.push({ method: route.request().method(), accept: route.request().headers().accept ?? null });
    const active = syncStarted ? syncRun('running', 5) : null;
    return route.fulfill({ json: { sources: [{
      id: 1, source_type: 'gmail', identifier: 'archive@example.com', display_name: 'Archive',
      last_sync_at: null, updated_at: '2026-07-19T10:00:00Z', active_sync: active,
      latest_sync: active, last_successful_sync: null, can_sync: !active,
      ...(active ? { sync_unavailable_reason: 'sync_already_running' } : {})
    }] } });
  });
  await page.route('**/api/v1/sync/archive%40example.com**', (route) => {
    sourceRequests.push({ method: route.request().method(), accept: route.request().headers().accept ?? null });
    syncStarted = true;
    return route.fulfill({ status: 202, json: { status: 'accepted', message: 'started' } });
  });
  await page.route('**/api/v1/saved-views', (route) => route.fulfill({ json: { saved_views: [{
    id: 7, name: 'Invoices', description: 'Canonical saved view', schema_version: 1, revision: 2,
    created_at: '2026-07-19T10:00:00Z', updated_at: '2026-07-19T10:00:00Z',
    canonical_state: { query: 'invoice', search_mode: 'full_text', filters: [], grouping: [],
      presentation: 'table', sort: [{ field: 'occurred_at', direction: 'desc' }],
      columns: ['kind', 'title'], inspector_pinned: false }
  }] } }));

  await page.goto(`/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
  const grid = page.getByRole('grid', { name: 'Messages results' });
  await expect(grid.getByText('Reviewed message')).toBeVisible();
  await grid.focus();
  await page.keyboard.press('Space');
  await expect(page.getByRole('status', { name: 'Selection status' })).toHaveText('1 selected');
  await expect(page.getByRole('button', { name: 'Export selection' })).toBeVisible();
  await grid.focus();
  await expect.poll(() => preflights[0]).toMatchObject({ selection: {
    mode: 'explicit', row_keys: ['source:1:message:m1'], cache_revision: 'cache-management'
  } });

  await page.keyboard.press('d');
  await expect(page.getByRole('main', { name: 'Messages' })).toBeVisible();
  await expect(page.getByRole('dialog', { name: 'Review deletion' })).toBeVisible();
  await expect(page.getByRole('button', { name: 'Stage 1 message' })).toBeVisible();
  await page.keyboard.press('Escape');

  await page.getByRole('button', { name: 'Select all 1 matching' }).click();
  await page.keyboard.press('Shift+d');
  await expect(page.getByRole('dialog', { name: 'Review deletion' })).toBeVisible();
  await expect(page.getByRole('status', { name: 'Selection status' })).toHaveText('All 1 matching items selected');
  await page.keyboard.press('Escape');

  await page.getByRole('button', { name: 'Review deletion…' }).click();
  await expect(page.getByRole('dialog', { name: 'Review deletion' })).toBeVisible();
  await page.getByRole('button', { name: 'Stage 1 message', exact: true }).click();
  await page.getByRole('button', { name: 'Done', exact: true }).click();
  await expect(page.getByRole('dialog', { name: 'Review deletion' })).toHaveCount(0);
  await page.getByRole('button', { name: 'Staged deletions', exact: true }).click();
  await expect(page.getByRole('table', { name: 'Staged deletions' })).toBeVisible();

  await page.getByRole('button', { name: 'Sources' }).click();
  await page.getByRole('button', { name: 'Sync now Archive' }).click();
  await expect(page.getByText('5 processed')).toBeVisible();
  await expect.poll(() => sourceRequests.some((request) => request.method === 'POST')).toBe(true);
  expect(sourceRequests.every((request) => request.accept !== 'text/event-stream')).toBe(true);

  await page.getByRole('button', { name: 'Invoices' }).click();
  await expect(page.getByRole('searchbox', { name: 'Search messages' })).toHaveValue('invoice');
  await expect(page.getByRole('grid', { name: 'Messages results' })).toBeFocused();
  await expect.poll(() => JSON.parse(new URL(page.url()).searchParams.get('explore') ?? '{}').query).toBe('invoice');
});

test('meeting context follows the browser tab order', async ({ page }) => {
  await page.route('**/api/session', route => route.fulfill({ json: { auth_mode: 'loopback', https: false, plain_http_warning: false } }));
  await page.route('**/api/v1/explore', route => route.fulfill({ json: {
    rows: [{ ...row, message_type: 'meeting_transcript' }], total_count: 1, cache_revision: 'meeting', search_provenance: {}
  } }));
  await page.route('**/api/v1/explore/preflight', route => route.fulfill({ json: {
    count: 1, deletable_count: 0, estimated_bytes: 20, cache_revision: 'meeting', search_provenance: {},
    unavailable_actions: [
      { action: 'stage_deletion', reason: 'selection_contains_items_that_cannot_be_deleted_from_source' },
      { action: 'export', reason: 'selection_has_no_exportable_raw_message' }
    ], action_targets: []
  } }));
  await page.goto(`/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
  const grid = page.getByRole('grid', { name: 'Messages results' });
  await expect(grid.getByText('Reviewed message')).toBeVisible();
  await grid.focus();
  await page.keyboard.press('Space');
  const trigger = page.getByRole('button', { name: 'Meeting context…' });
  await trigger.click();
  const dialog = page.getByRole('dialog', { name: 'Meeting context', exact: true });
  await page.keyboard.press('Tab');
  await expect(dialog.getByRole('radio', { name: 'JSON' })).toBeFocused();
  await page.keyboard.press('Tab');
  await expect(dialog.getByRole('checkbox', { name: 'Include transcript' })).toBeFocused();
  await page.keyboard.press('Tab');
  await expect(dialog.getByRole('button', { name: 'Export meeting context' })).toBeFocused();
});

test('Staged deletions shows a full batch ID on a phone', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.route('**/api/session', route => route.fulfill({ json: { auth_mode: 'loopback', https: false, plain_http_warning: false } }));
  const id = 'f3c9a1d2-7b44-4e0e-9a51-2c6d8e1f0b37-20260719T100000Z';
  const batch = deletionBatch(id, 'pending', 1);
  await page.route('**/api/v1/deletions', route => route.fulfill({ json: { manifests: [batch] } }));
  await page.route(`**/api/v1/deletions/${id}`, route => route.fulfill({ json: { ...batch, account: 'archive@example.com' } }));
  await page.goto('/?workspace=deletions');
  await page.getByRole('table', { name: 'Staged deletions' }).getByRole('row').nth(1).click();
  const value = page.locator('.id .kit-copy-value__value');
  await expect(value).toHaveText(id);
  const fit = await value.evaluate(element => ({ overflow: element.scrollWidth - element.clientWidth, right: element.getBoundingClientRect().right }));
  expect(fit.overflow, 'the whole ID shows').toBeLessThanOrEqual(0);
  expect(fit.right).toBeLessThanOrEqual(390);
});
