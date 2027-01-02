import { stubOperationStatus } from './kit-ui';
import { expect, test } from '@playwright/test';

test.use({ viewport: { width: 390, height: 844 }, hasTouch: true });

const subject = 'Synthetic invoice 4411 for the office renovation is overdue';
const sender = 'Alexandria Montgomery';

function row(id: number, overrides: Record<string, unknown> = {}) {
  return {
    key: `message:${id}`,
    kind: 'email',
    anchor_message_id: id,
    conversation_id: 7,
    message_type: 'email',
    conversation_type: 'email',
    title: subject,
    preview: 'Synthetic excerpt',
    occurred_at: '2026-07-18T12:00:00Z',
    source_id: 1,
    source_identifier: 'archive@example.com',
    source_type: 'gmail',
    participant_labels: ['Example Person'],
    participant_ids: [1],
    attachment_count: 0,
    attachment_size: 0,
    has_attachments: false,
    deleted_from_source: true,
    message_count: 1,
    match: {},
    ...overrides
  };
}

function message(id: number) {
  return {
    id,
    conversation_id: 7,
    subject,
    from: `${sender} <alexandria@example.com>`,
    to: ['bob@example.com'],
    sent_at: '2026-07-18T12:00:00Z',
    snippet: 'Synthetic snippet',
    body: 'Synthetic body',
    message_type: 'email',
    deleted_at: '2026-07-19T12:00:00Z',
    attachments: []
  };
}

test.beforeEach(async ({ page }) => {
  await stubOperationStatus(page);
  await page.route('**/api/session', route => route.fulfill({ json: { auth_mode: 'loopback', https: false, plain_http_warning: false } }));
  await page.route('**/api/v1/saved-views', route => route.fulfill({ json: { saved_views: [] } }));
  await page.route('**/api/v1/sources/status', route => route.fulfill({ json: { sources: [] } }));
  await page.route('**/api/v1/explore', route => route.fulfill({
    json: { rows: [row(1), row(2, { is_draft: true }), row(3, { deleted_from_source: false })], total_count: 3, cache_revision: 'deleted', search_provenance: {} }
  }));
  await page.route('**/api/v1/messages/*', route => route.fulfill({ json: message(Number(new URL(route.request().url()).pathname.split('/').pop())) }));
  await page.route('**/api/v1/conversations/7?*', route => route.fulfill({
    json: { id: 7, messages: [message(1), message(2)], anchor_id: 2, has_before: false, has_after: false, total: 2 }
  }));
  await page.goto(`/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
});

test('the deleted mark takes no room from the subject on a phone', async ({ page }) => {
  const rows = page.locator('.data-row');
  await expect(rows).toHaveCount(3);
  const [deleted, , live] = await rows.all();
  // A long subject's box can run past its cell, which clips it.
  const subjectWidth = async (item: typeof deleted) => Math.min(
    (await item.locator('.cell--title strong').boundingBox())!.width,
    (await item.locator('.cell--title').boundingBox())!.width
  );
  expect(await subjectWidth(deleted)).toBe(await subjectWidth(live));
  for (const item of (await rows.all()).slice(0, 2)) {
    const chip = (await item.locator('.kit-chip', { hasText: 'Deleted from source' }).boundingBox())!;
    const excerpt = item.locator('.cell--excerpt');
    const cell = (await excerpt.boundingBox())!;
    const title = (await item.locator('.cell--title').boundingBox())!;
    const bounds = (await item.boundingBox())!;
    expect(chip.y).toBeGreaterThanOrEqual(title.y + title.height);
    expect(chip.y + chip.height).toBeLessThanOrEqual(Math.min(cell.y + cell.height, bounds.y + bounds.height));
    expect(chip.x + chip.width).toBeLessThanOrEqual(390);
    await expect(excerpt).toContainText('Synthetic excerpt');
    expect((await excerpt.getByText('Synthetic excerpt').boundingBox())!.width).toBeGreaterThan(100);
  }
});

test('a collapsed deleted message shows its mark and keeps its date on a phone screen', async ({ page }) => {
  await page.clock.setFixedTime(new Date('2027-01-01T12:00:00Z'));
  await page.locator('.data-row').first().getByText(subject).click();
  const collapsed = page.locator('.message-card--collapsed');
  await expect(collapsed).toBeVisible();
  const chip = (await collapsed.locator('.kit-chip', { hasText: 'Deleted from source' }).boundingBox())!;
  const date = (await collapsed.locator('time').boundingBox())!;
  const bounds = (await collapsed.boundingBox())!;
  expect(chip.x + chip.width).toBeLessThanOrEqual(390);
  expect(chip.y + chip.height).toBeLessThanOrEqual(bounds.y + bounds.height);
  expect(date.x + date.width).toBeLessThanOrEqual(390);
  expect(await collapsed.locator('.collapsed-sender').evaluate(el => el.scrollWidth - el.clientWidth)).toBe(0);
  const who = (await collapsed.locator('.collapsed-sender').boundingBox())!;
  const to = (await collapsed.locator('.collapsed-recipients').boundingBox())!;
  expect(Math.abs(date.y + date.height / 2 - (who.y + who.height / 2))).toBeLessThanOrEqual(2);
  expect(to.y).toBeGreaterThanOrEqual(who.y + who.height);
  await expect(collapsed).toHaveAccessibleName(/Deleted from source/);
});

test('a long sender on a draft keeps the dated time inside a wider card', async ({ page }) => {
  await page.setViewportSize({ width: 500, height: 844 });
  await page.clock.setFixedTime(new Date('2027-01-01T12:00:00Z'));
  await page.route('**/api/v1/conversations/7?*', route => route.fulfill({
    json: { id: 7, messages: [{ ...message(1), from: 'Alexandria Montgomery-Williams of the Northern Office', is_draft: true }, message(2)], anchor_id: 2, has_before: false, has_after: false, total: 2 }
  }));
  await page.locator('.data-row').first().getByText(subject).click();
  const collapsed = page.locator('.message-card--collapsed');
  const date = (await collapsed.locator('time').boundingBox())!;
  const bounds = (await collapsed.boundingBox())!;
  expect(date.x + date.width).toBeLessThanOrEqual(bounds.x + bounds.width);
});

test('a collapsed message shortens the recipient before the sender in a wider card', async ({ page }) => {
  await page.setViewportSize({ width: 500, height: 844 });
  await page.clock.setFixedTime(new Date('2027-01-01T12:00:00Z'));
  await page.locator('.data-row').first().getByText(subject).click();
  const collapsed = page.locator('.message-card--collapsed');
  await expect(collapsed).toBeVisible();
  // scrollWidth rounds away a fraction of a pixel, which is enough to draw an ellipsis.
  expect(await collapsed.locator('.collapsed-sender').evaluate(el => {
    const text = document.createRange();
    text.selectNodeContents(el);
    return text.getBoundingClientRect().width - el.getBoundingClientRect().width;
  })).toBeLessThanOrEqual(0);
  expect(await collapsed.locator('.collapsed-recipients').evaluate(el => el.scrollWidth - el.clientWidth)).toBeGreaterThan(0);
});
