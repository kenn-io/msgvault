import { expect, test, type Locator } from '@playwright/test';
import { recordingMessage, recordingSearchHit, recordingSearchReport } from '../src/lib/archive/recording-fixtures.test-support';
import { mockArchiveLayout, row } from './archive-layout';

function exploreURLState(overrides: Record<string, unknown> = {}) {
  return {
    schemaVersion: 1,
    workspace: 'everything',
    query: '',
    searchMode: 'full_text',
    filters: [],
    groupingChain: [],
    presentation: 'table',
    sort: [{ field: 'occurred_at', direction: 'desc' }],
    columns: ['kind', 'people', 'title', 'excerpt', 'time', 'attachments'],
    columnWidths: {},
    activeRow: null,
    selectedRow: null,
    inspectorPinned: false,
    conversationAnchor: null,
    scrollAnchor: null,
    ...overrides
  };
}

test('selected rows keep a visible fill in hosted Quiet dark mode', async ({ page }) => {
  await page.emulateMedia({ colorScheme: 'dark' });
  await page.addInitScript(() => Object.assign(globalThis, { __KIT_UI_HOST_THEME__: 'quiet' }));
  await mockArchiveLayout(page);
  await page.route('**/api/v1/explore', route => route.fulfill({ json: {
    rows: [row, { ...row, key: 'message:2', title: 'Second message' }, { ...row, key: 'message:3', title: 'Third message' }],
    total_count: 3, cache_revision: 'cache-theme', search_provenance: {}
  } }));
  await page.route('**/api/v1/relationships', route => route.fulfill({ json: {
    rows: [{
      canonical_id: 42, display_label: 'Example Person', last_at: '2026-07-18T12:00:00Z',
      member_ids: [42], score: 2,
      signals: {
        last_interaction_at: '2026-07-18T12:00:00Z', meeting_count: 0,
        meetings_together: 0, modalities: 1, received_from_them: 1,
        sent_count: 1, sent_to_them: 1
      }
    }], total_count: 1, cache_revision: 'theme-colors', identity_revision: 1
  } }));
  await page.route('**/api/v1/participants/42', route => route.fulfill({ json: {
    id: 42, display_label: 'Example Person', display_name: 'Example Person', partial_label: false,
    identifiers: [], activity_count: 2, file_count: 0, source_counts: [],
    first_at: '2026-07-17T12:00:00Z', last_at: '2026-07-18T12:00:00Z', cache_revision: 'theme-colors'
  } }));
  await page.route('**/api/v1/media/search/status', route => route.fulfill({ json: { configured: true } }));
  await page.route('**/api/v1/media/search?*', route => route.fulfill({ json: recordingSearchReport({
    results: [recordingSearchHit({ message_id: 1, containing_title: 'Synthetic archive subject' })]
  }) }));
  await page.route('**/api/v1/messages/1', route => route.fulfill({ json: {
    ...recordingMessage, id: 1, subject: 'Synthetic archive subject'
  } }));

  await page.goto('/?workspace=everything');
  const hoverFill = await page.evaluate(() => {
    const probe = document.createElement('div');
    probe.style.backgroundColor = 'var(--bg-surface-hover)';
    document.body.append(probe);
    const fill = getComputedStyle(probe).backgroundColor;
    probe.remove();
    return fill;
  });

  const messages = page.getByRole('grid', { name: 'Messages results' });
  await expect(messages.locator('.data-row')).toHaveCount(3);
  await messages.getByText('Synthetic archive subject', { exact: true }).click();
  await page.mouse.move(0, 0);
  await expect(messages.locator('.data-row--inspected')).toHaveCount(1);
  await expect(messages.locator('.data-row--inspected')).toHaveCSS('background-color', hoverFill);
  await messages.getByRole('checkbox', { name: 'Select Synthetic archive subject' }).check();
  await page.mouse.move(0, 0);
  const selectedMessage = messages.locator('.data-row--selected');
  await expect(selectedMessage).toHaveCount(1);
  await expect.poll(() => selectedMessage.evaluate(row => getComputedStyle(row).backgroundImage)).toContain(hoverFill);

  await page.goto(`/?explore=${encodeURIComponent(JSON.stringify(exploreURLState({ groupingChain: ['source'] })))}`);
  const groups = page.getByRole('grid', { name: 'Messages grouped by source' });
  await groups.getByText('archive@example.com', { exact: true }).click();
  await page.mouse.move(0, 0);
  await expect(groups.locator('.group-row--inspected')).toHaveCSS('background-color', hoverFill);

  await page.goto('/?workspace=relationships');
  const people = page.getByRole('grid', { name: 'People results' });
  await people.getByText('Example Person', { exact: true }).click();
  await page.mouse.move(0, 0);
  await expect(people.locator('.row.open')).toHaveCSS('background-color', hoverFill);

  await page.goto(`/?explore=${encodeURIComponent(JSON.stringify(exploreURLState({ query: 'quarterly' })))}`);
  const recording = page.getByRole('region', { name: 'Media search' });
  const hit = recording.getByRole('link', { name: 'Synthetic archive subject' });
  await hit.click();
  await page.mouse.move(0, 0);
  await expect(hit).toHaveAttribute('aria-current', 'true');
  await expect(hit).toHaveCSS('background-color', hoverFill);
});

async function backgroundColor(element: Locator, expression: string): Promise<string> {
  return element.evaluate((el, value) => {
    const probe = document.createElement('span');
    probe.style.backgroundColor = value;
    el.appendChild(probe);
    const color = getComputedStyle(probe).backgroundColor;
    probe.remove();
    return color;
  }, expression);
}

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
    const body = page.locator('body');
    const sidebar = page.locator('aside.sidebar');
    const table = page.getByRole('region', { name: 'Messages table' });
    const filter = page.getByRole('button', { name: 'Filter' });
    await expect(body).toHaveCSS('background-color', await backgroundColor(body, 'var(--bg-primary)'));
    await expect(sidebar).toHaveCSS('background-color', await backgroundColor(sidebar, 'var(--bg-sidebar, var(--bg-surface))'));
    const current = page.getByRole('button', { name: 'Messages', current: 'page' });
    if (hosted) {
      const strongFill = await backgroundColor(current, 'var(--selected-strong-bg)');
      expect(strongFill).not.toBe(await backgroundColor(current, 'var(--bg-surface-hover)'));
      await expect(current).toHaveCSS('background-color', strongFill);
    } else {
      await expect(current).toHaveCSS('background-color', 'rgb(29, 31, 40)');
    }
    await expect(table).toHaveCSS('background-color', await backgroundColor(table, 'var(--bg-surface)'));
    await expect(filter).toHaveCSS('background-color', await backgroundColor(filter, 'var(--bg-raised, var(--bg-inset))'));
    if (hosted) {
      await page.emulateMedia({ colorScheme: 'light' });
      await expect(current).toHaveCSS('background-color', 'rgb(242, 244, 247)');
    }
  });
}

test('kit.app base font sizes preserve kit-ui touch type scale', async ({ page }) => {
  await mockArchiveLayout(page);
  await page.goto('/?workspace=everything');
  await expect(page.getByText('Synthetic archive subject')).toBeVisible();

  const root = page.locator('html');
  await expect(page.locator('body')).toHaveCSS('font-size', '14px');
  expect(Number.parseFloat(await root.evaluate((el) => getComputedStyle(el).getPropertyValue('--font-size-md')))).toBeCloseTo(0.875);

  await root.evaluate((el) => el.classList.add('kit-type-touch'));
  await expect(page.locator('body')).toHaveCSS('font-size', '16px');
  expect(Number.parseFloat(await root.evaluate((el) => getComputedStyle(el).getPropertyValue('--font-size-md')))).toBeCloseTo(1);
  expect(Number.parseFloat(await root.evaluate((el) => getComputedStyle(el).getPropertyValue('--font-size-2xl')))).toBeCloseTo(1.75);
});

test.describe('touch pointer type scale', () => {
  test.use({ hasTouch: true, isMobile: true });

  test('uses kit-ui touch font sizes on coarse pointers', async ({ page }) => {
    await mockArchiveLayout(page);
    await page.goto('/?workspace=everything');
    await expect(page.getByText('Synthetic archive subject')).toBeVisible();
    await expect(page.locator('body')).toHaveCSS('font-size', '16px');
    expect(Number.parseFloat(await page.locator('html').evaluate((el) => getComputedStyle(el).getPropertyValue('--font-size-2xl')))).toBeCloseTo(1.75);
  });
});

test('host theme overrides kit.app tokens in light and dark modes while high contrast wins', async ({ page }) => {
  await page.addInitScript(() => {
    const subscribers = new Set<(value: unknown) => void>();
    let current: unknown = {
      name: 'harbor',
      tokens: {
        light: {
          '--bg-primary': '#e9eef2',
          '--text-primary': '#17191c',
          '--radius-md': '10px',
          '--font-size-md': '0.9375rem',
        },
        dark: {
          '--bg-primary': '#1a2128',
          '--text-primary': '#eef1f4',
          '--radius-md': '10px',
          '--font-size-md': '0.9375rem',
        },
      },
    };
    Object.assign(globalThis, {
      __KIT_UI_HOST_THEME_CHOICE__: {
        subscribe(run: (value: unknown) => void) {
          subscribers.add(run);
          run(current);
          return () => subscribers.delete(run);
        },
      },
      __setHostThemeChoice__: (next: unknown) => {
        current = next;
        for (const run of subscribers) run(next);
      },
    });
  });

  await page.emulateMedia({ colorScheme: 'light' });
  await mockArchiveLayout(page);
  await page.goto('/?workspace=everything');
  await expect(page.getByText('Synthetic archive subject')).toBeVisible();

  const root = page.locator('html');
  await expect(root).toHaveAttribute('data-kit-theme', 'harbor');
  await expect(page.locator('body')).toHaveCSS('background-color', 'rgb(233, 238, 242)');
  await expect(page.locator('body')).toHaveCSS('font-size', '15px');
  expect(await root.evaluate((el) => getComputedStyle(el).getPropertyValue('--radius-md').trim())).toBe('10px');
  expect(Number.parseFloat(await root.evaluate((el) => getComputedStyle(el).getPropertyValue('--font-size-md')))).toBeCloseTo(0.9375);

  // High contrast remains unlayered and beats kit.host in light mode.
  await root.evaluate((el) => el.classList.add('high-contrast'));
  await expect(page.locator('body')).toHaveCSS('color', 'rgb(0, 0, 0)');
  await root.evaluate((el) => el.classList.remove('high-contrast'));

  // Switching to dark mode uses the host's dark tokens cleanly.
  await page.emulateMedia({ colorScheme: 'dark' });
  await expect(root).toHaveClass(/\bdark\b/);
  await expect(page.locator('body')).toHaveCSS('background-color', 'rgb(26, 33, 40)');
  await expect(page.locator('body')).toHaveCSS('color', 'rgb(238, 241, 244)');

  // High contrast still wins over kit.host in dark mode.
  await root.evaluate((el) => el.classList.add('high-contrast'));
  await expect(page.locator('body')).toHaveCSS('color', 'rgb(255, 255, 255)');
  await root.evaluate((el) => el.classList.remove('high-contrast'));

  // Switching live to a built-in workspace theme from themes.css applies its palette.
  await page.evaluate(() => {
    (globalThis as unknown as { __setHostThemeChoice__: (next: unknown) => void }).__setHostThemeChoice__('slate');
  });
  await expect(root).toHaveAttribute('data-kit-theme', 'slate');
  await expect(page.locator('body')).toHaveCSS('background-color', await backgroundColor(page.locator('body'), 'var(--bg-primary)'));
  const current = page.getByRole('button', { name: 'Messages', current: 'page' });
  await expect(current).toHaveCSS('background-color', await backgroundColor(current, 'var(--selected-strong-bg)'));
});
