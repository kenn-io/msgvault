import { stubOperationStatus } from './kit-ui';
import { expect, test } from '@playwright/test';
import { messagesScroller } from './messages-grid';

// bun run bench:messages exercises the same paths with full responses.
const benchmark = process.env.MSGVAULT_BENCH_MESSAGES === '1';

test.beforeEach(async ({ page }) => {
  await page.route('**/api/v1/saved-views', route => route.fulfill({ json: { saved_views: [] } }));
  await stubOperationStatus(page);
  await page.route('**/api/v1/sources/status', route => route.fulfill({ json: { sources: [] } }));
});

function syntheticRow(index: number) {
  return {
    key: `message:${index}`,
    kind: 'message',
    message_type: 'email',
    conversation_type: 'email',
    title: `Synthetic subject ${index}`,
    preview: `Synthetic excerpt ${index}`,
    occurred_at: '2026-07-18T12:00:00Z',
    source_id: 1,
    source_identifier: 'archive@example.com',
    source_type: 'synthetic',
    participant_labels: ['Example Person'],
    participant_ids: [1],
    attachment_count: 0,
    attachment_size: 0,
    has_attachments: false,
    deleted_from_source: false,
    message_count: 1,
    match: {}
  };
}

test('paging through End keeps a bounded keyed DOM and stable grid focus', { tag: '@messages-scale' }, async ({ page }) => {
  // The first two pages must scroll. After that End only needs cursor progress.
  const pageSize = benchmark ? 500 : 256;
  const endPageSize = benchmark ? 5000 : 2;
  const pauseRow = 2 * pageSize + 2 * endPageSize;
  const total = benchmark ? 50_000 : pauseRow + endPageSize;
  const requests: Array<{ cursor?: string; limit?: number }> = [];
  let releaseEnd!: () => void;
  const firstEndPage = new Promise<void>(resolve => { releaseEnd = resolve; });

  await page.route('**/api/session', (route) =>
    route.fulfill({ json: { auth_mode: 'loopback', https: false, plain_http_warning: false } })
  );
  await page.route('**/api/v1/explore', async (route) => {
    const body = route.request().postDataJSON() as { cursor?: string; limit?: number };
    requests.push(body);
    const offset = body.cursor ? Number(body.cursor.slice('page:'.length)) : 0;
    const bulk = (body.limit ?? 0) > 500;
    if (bulk) await firstEndPage;
    const count = Math.min(benchmark ? body.limit! : bulk ? endPageSize : pageSize, total - offset);
    const rows = Array.from({ length: count }, (_, pageIndex) => {
      const index = offset + pageIndex + 1;
      return {
        key: `message:${index}`,
        kind: index % 2 === 0 ? 'message' : 'future_item',
        message_type: index % 2 === 0 ? 'email' : 'future_type',
        conversation_type: 'email',
        title: `Synthetic subject ${index}`,
        preview: `Synthetic excerpt ${index}`,
        occurred_at: '2026-07-18T12:00:00Z',
        source_id: 1,
        source_identifier: 'archive@example.com',
        source_type: 'synthetic',
        participant_labels: ['Example Person'],
        participant_ids: [1],
        attachment_count: 0,
        attachment_size: 0,
        has_attachments: false,
        deleted_from_source: false,
        message_count: 1,
        match: {}
      };
    });
    await route.fulfill({
      json: {
        rows,
        total_count: total,
        cache_revision: 'cache-e2e',
        search_provenance: {},
        ...(offset + count < total ? { next_cursor: `page:${offset + count}` } : {})
      }
    });
  });

  await page.goto(`/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
  const mutedContrast = await page.evaluate(() => {
    const style = getComputedStyle(document.documentElement);
    const luminance = (color: string) => {
      const srgb = color.match(/^color\(srgb\s+([\d.]+)\s+([\d.]+)\s+([\d.]+)/);
      if (srgb) {
        const channels = srgb.slice(1, 4).map(Number);
        const linear = channels.map((value) => value <= 0.04045 ? value / 12.92 : ((value + 0.055) / 1.055) ** 2.4);
        return 0.2126 * linear[0]! + 0.7152 * linear[1]! + 0.0722 * linear[2]!;
      }
      // The production CSS minifier emits shorthand hex (#fff for #ffffff).
      const hex = color.replace('#', '');
      const expanded = hex.length === 3 ? [...hex].map((digit) => digit + digit).join('') : hex;
      const channels = expanded.match(/[0-9a-f]{2}/gi)!.map((part) => Number.parseInt(part, 16) / 255);
      const linear = channels.map((value) => value <= 0.04045 ? value / 12.92 : ((value + 0.055) / 1.055) ** 2.4);
      return 0.2126 * linear[0]! + 0.7152 * linear[1]! + 0.0722 * linear[2]!;
    };
    const ratio = (left: string, right: string) => {
      const values = [luminance(left), luminance(right)].sort((a, b) => b - a);
      return (values[0]! + 0.05) / (values[1]! + 0.05);
    };
    const muted = style.getPropertyValue('--text-muted').trim();
    return ['--bg-primary', '--bg-surface', '--bg-surface-hover', '--bg-inset'].map((token) => ({
      token,
      ratio: ratio(muted, style.getPropertyValue(token).trim())
    }));
  });
  for (const { token, ratio } of mutedContrast) expect(ratio, token).toBeGreaterThanOrEqual(4.5);
  const grid = page.getByRole('grid', { name: 'Messages results' });
  await expect(grid).toBeVisible();
  await expect.poll(async () => grid.getByRole('row').count()).toBeGreaterThan(1);
  expect(await grid.getByRole('row').count()).toBeLessThan(Math.min(pageSize, 80));
  expect(requests).toHaveLength(1);
  expect(requests[0]?.limit).toBeLessThanOrEqual(500);

  await messagesScroller(grid).evaluate((element, size) => {
    element.scrollTop = (size - 10) * 36;
    element.dispatchEvent(new Event('scroll'));
  }, pageSize);
  await expect.poll(() => requests.length).toBe(2);
  await expect(grid.getByText(`Synthetic subject ${pageSize + 1}`, { exact: true })).toBeVisible();
  await grid.focus();
  await page.keyboard.press('PageDown');
  await page.keyboard.press('PageDown');
  await expect.poll(async () => {
    const active = await grid.getAttribute('aria-activedescendant');
    return Number(active?.match(/message-3a-(\d+)/)?.[1] ?? 0);
  }).toBeGreaterThan(pageSize);

  await page.keyboard.press('End');
  await expect(grid).toHaveAttribute('aria-busy', 'true');
  await expect(page.getByText(/^Loading more…/)).toBeVisible();
  await expect(grid).toBeFocused();
  releaseEnd();
  // End drains at most two bulk pages per press, then
  // pauses on the last loaded row and announces how to continue so a huge
  // view cannot spiral into unbounded sequential round-trips.
  await expect(grid).toHaveAttribute('aria-activedescendant', new RegExp(`message-3a-${pauseRow}$`), { timeout: 15_000 });
  expect(requests).toHaveLength(4);
  await expect(page.getByRole('status', { name: 'Sort status' }))
    .toContainText('press End again to continue');
  const activeRowNumber = async () => {
    const active = await grid.getAttribute('aria-activedescendant');
    return Number(active?.match(/message-3a-(\d+)$/)?.[1] ?? 0);
  };
  for (let previous = await activeRowNumber(); previous < total; previous = await activeRowNumber()) {
    await expect(grid).toBeFocused();
    await page.keyboard.press('End');
    await expect.poll(activeRowNumber, { timeout: 15_000 }).toBeGreaterThan(previous);
  }
  await expect(grid).toHaveAttribute('aria-activedescendant', new RegExp(`message-3a-${total}$`));
  await expect(grid.getByText(`Synthetic subject ${total}`, { exact: true })).toBeVisible();
  expect(requests).toHaveLength(benchmark ? 12 : 5);
  expect(requests.every(({ limit }) => (limit ?? 0) <= 5000)).toBe(true);
  expect(await grid.getByRole('row').count()).toBeLessThan(80);
  const activeId = await grid.getAttribute('aria-activedescendant');
  expect(await page.locator(`#${activeId}`).count()).toBe(1);
});

test('committed searches survive transient typing across real back and forward traversal', async ({ page }) => {
  await page.route('**/api/session', (route) =>
    route.fulfill({ json: { auth_mode: 'loopback', https: false, plain_http_warning: false } })
  );
  await page.route('**/api/v1/explore', (route) =>
    route.fulfill({
      json: {
        rows: [],
        total_count: 0,
        cache_revision: 'cache-history',
        search_provenance: route.request().postDataJSON().query
          ? { lexical_index_revision: 'fts-history' }
          : {}
      }
    })
  );

  const explore = encodeURIComponent(JSON.stringify({ workspace: 'everything' }));
  await page.goto(`/?feature=preview&explore=${explore}`);
  const search = page.getByRole('searchbox', { name: 'Search messages' });
  await search.fill('alpha');
  await page.getByRole('button', { name: 'Search', exact: true }).click();
  await expect(search).toHaveValue('alpha');

  await search.fill('beta draft');
  await search.fill('beta');
  await page.getByRole('button', { name: 'Search', exact: true }).click();
  await expect(search).toHaveValue('beta');

  await page.goBack();
  await expect(search).toHaveValue('alpha');
  expect(new URL(page.url()).searchParams.get('feature')).toBe('preview');
  await page.goBack();
  await expect(search).toHaveValue('');
  await page.goForward();
  await expect(search).toHaveValue('alpha');
  await page.goForward();
  await expect(search).toHaveValue('beta');
});

test('End stops safely when a cursor repeats without progress', async ({ page }) => {
  const requests: Array<{ cursor?: string }> = [];
  await page.route('**/api/session', (route) =>
    route.fulfill({ json: { auth_mode: 'loopback', https: false, plain_http_warning: false } })
  );
  await page.route('**/api/v1/explore', async (route) => {
    const body = route.request().postDataJSON() as { cursor?: string };
    requests.push(body);
    await route.fulfill({
      json: {
        rows: [syntheticRow(body.cursor ? 2 : 1)],
        total_count: 3,
        cache_revision: 'cache-repeat',
        search_provenance: {},
        next_cursor: 'page:2'
      }
    });
  });

  await page.goto(`/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
  const grid = page.getByRole('grid', { name: 'Messages results' });
  await expect(grid.getByText('Synthetic subject 1')).toBeVisible();
  await grid.focus();
  await page.keyboard.press('End');

  await expect(page.getByRole('alert')).toContainText(/repeated a cursor|no row progress/i);
  expect(requests).toHaveLength(2);
  await expect(grid).toHaveAttribute('aria-busy', 'false');
});

test('paged focus and scroll restore through real back and reload', { tag: '@messages-scale' }, async ({ page }) => {
  const pageSize = benchmark ? 500 : 32;
  const targetPage = benchmark ? 11 : 4;
  const target = targetPage * pageSize;
  const total = target + pageSize;
  const requests: Array<{ cursor?: string; limit?: number }> = [];
  await page.route('**/api/session', (route) =>
    route.fulfill({ json: { auth_mode: 'loopback', https: false, plain_http_warning: false } })
  );
  await page.route('**/api/v1/explore', async (route) => {
    const body = route.request().postDataJSON() as { cursor?: string; limit?: number };
    requests.push(body);
    const offset = body.cursor ? Number(body.cursor.slice('page:'.length)) : 0;
    const count = Math.min(benchmark ? body.limit! : pageSize, total - offset);
    await route.fulfill({
      json: {
        rows: Array.from({ length: count }, (_, index) => syntheticRow(offset + index + 1)),
        total_count: total,
        cache_revision: 'cache-deep',
        search_provenance: {},
        ...(offset + count < total ? { next_cursor: `page:${offset + count}` } : {})
      }
    });
  });
  const state = {
    schemaVersion: 1,
    workspace: 'everything',
    query: '',
    searchMode: 'full_text',
    filters: [],
    groupingChain: [],
    presentation: 'table',
    sort: [{ field: 'occurred_at', direction: 'desc' }],
    columns: ['kind', 'people', 'title', 'excerpt', 'time', 'attachments'],
    columnWidths: { title: 340 },
    activeRow: `message:${target}`,
    selectedRow: null,
    inspectorPinned: false,
    conversationAnchor: null,
    scrollAnchor: { key: `message:${target - 10}`, offset: 7, row: target - 11 }
  };
  const url = `/?feature=preview&explore=${encodeURIComponent(JSON.stringify(state))}`;

  await page.goto(url);
  const grid = page.getByRole('grid', { name: 'Messages results' });
  const expectRestored = async () => {
    await expect(grid).toHaveAttribute('aria-activedescendant', new RegExp(`message-3a-${target}$`));
    await expect(grid.getByText(`Synthetic subject ${target}`, { exact: true })).toBeInViewport();
    expect(await grid.getByRole('row').count()).toBeLessThan(80);
  };
  await expectRestored();
  expect(requests).toHaveLength(benchmark ? 2 : targetPage);

  await page.getByRole('button', { name: 'Settings' }).click();
  await page.goBack();
  await expectRestored();

  await page.reload();
  await expectRestored();
  expect(requests.every(({ limit }) => (limit ?? 0) <= 5000)).toBe(true);
});

test('a keyboard move saves the scroll position that reload restores', async ({ page }) => {
  await page.route('**/api/session', (route) =>
    route.fulfill({ json: { auth_mode: 'loopback', https: false, plain_http_warning: false } })
  );
  await page.route('**/api/v1/explore', (route) => route.fulfill({ json: {
    rows: Array.from({ length: 1000 }, (_, index) => syntheticRow(index + 1)),
    total_count: 1000, cache_revision: 'keyboard-anchor', search_provenance: {}
  } }));
  await page.goto('/?workspace=everything');
  const grid = page.getByRole('grid', { name: 'Messages results' });
  const scroller = messagesScroller(grid);
  await expect(grid.getByText('Synthetic subject 1', { exact: true })).toBeVisible();
  // A scroll saves its position and makes the first row in view active.
  await scroller.evaluate((element) => {
    element.scrollTop = 300 * 36;
    element.dispatchEvent(new Event('scroll'));
  });
  await expect(grid).toHaveAttribute('aria-activedescendant', /message-3a-301$/);
  // Page Up is the grid's own key: it moves a page and scrolls, and the
  // position it leaves must replace the scrolled one.
  await grid.focus();
  await page.keyboard.press('PageUp');
  await expect(grid).not.toHaveAttribute('aria-activedescendant', /message-3a-301$/);
  await expect.poll(() => scroller.evaluate((element) => element.scrollTop)).toBeLessThan(300 * 36);
  const moved = await scroller.evaluate((element) => element.scrollTop);
  expect(moved).toBeGreaterThan(0);

  await page.reload();
  await expect.poll(() => scroller.evaluate((element) => element.scrollTop)).toBe(moved);
});
