import { expect, test } from '@playwright/test';
import { installOperations } from './e2e/fixtures/operations';
import { embeddingStatus, lane, lanes } from '../src/test/operations';

test('Build index confirmation preserves feature labels at 768px', async ({ page }) => {
  await page.setViewportSize({ width: 768, height: 844 });
  await installOperations(page);
  await page.route('**/api/v1/embeddings/local', route => route.fulfill({ json: {
    host: 'archive.example.test', enabled: true, provider: 'configured',
    phase: 'idle', download_bytes: 0, done_bytes: 0, total_bytes: 0
  } }));
  await page.route('**/api/v1/search/coverage', route => route.fulfill({ json: {
    eligible_count: 10, embedded_count: 0, percentage: 0, cache_revision: 'cache-1',
    status: 'unavailable', actions: ['build_index']
  } }));
  await page.goto(`/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'settings' }))}`);
  await page.getByRole('button', { name: 'Build index, Search by meaning' }).click();
  await expect(page.getByRole('button', { name: 'Confirm build' })).toBeVisible();
  const rows = page.getByRole('list', { name: 'Features' }).locator('li');
  for (const row of await rows.all()) {
    const geometry = await row.evaluate(element => {
      const range = document.createRange();
      // The search-by-meaning row's name comes from its kit-ui component.
      range.selectNodeContents(element.querySelector('.row__name, .kit-search-by-meaning__name')!);
      const text = range.getBoundingClientRect();
      const chip = element.querySelector('.row__chip, .kit-chip')!.getBoundingClientRect();
      return { name: range.toString().trim(), textRight: text.right, chipLeft: chip.left };
    });
    expect(geometry.textRight, geometry.name).toBeLessThanOrEqual(geometry.chipLeft);
  }
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(768);
});

for (const width of [1280, 390]) {
  for (const provider of width === 1280 ? ['builtin', 'ollama'] : ['ollama']) {
    test(`failed setup groups index status and error for ${provider} at ${width}px`, async ({ page }) => {
      await page.setViewportSize({ width, height: 1020 });
      await installOperations(page);
      await page.route('**/api/v1/operations/status', route => route.fulfill({ json: {
        lanes: lanes(lane('message_embedding'))
      } }));
      await page.route('**/api/v1/embeddings/status**', route => route.fulfill({ json: {
        ...embeddingStatus, current: 4, pending: 6
      } }));
      await page.route('**/api/v1/embeddings/local', route => route.fulfill({ json: {
        host: 'archive.example.test', enabled: true, provider, download_bytes: 0, phase: 'idle',
        done_bytes: 0, total_bytes: 0, error: 'embedding endpoint failed'
      } }));
      await page.route('**/api/v1/search/coverage', route => route.fulfill({ json: {
        eligible_count: 10, embedded_count: 4, percentage: 40, cache_revision: 'cache-1',
        status: 'incomplete', actions: ['build_index']
      } }));
      await page.goto(`/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'settings' }))}`);
      const row = page.locator('[data-feature="message_embedding"]');
      await expect(row.locator('.row__coverage')).toBeVisible();
      const coverage = await row.locator('.row__coverage').boundingBox();
      const action = await row.getByRole('button', { name: 'Retry, Search by meaning' }).boundingBox();
      expect(coverage).not.toBeNull();
      expect(action).not.toBeNull();
      if (width === 1280) expect(Math.abs(coverage!.y + coverage!.height / 2 - action!.y - action!.height / 2)).toBeLessThanOrEqual(1);
      else expect(coverage!.y + coverage!.height).toBeLessThanOrEqual(action!.y);
      const spacing = await row.evaluate(element => {
        const name = element.querySelector('.kit-search-by-meaning__name')!.getBoundingClientRect();
        const line = element.querySelector('.kit-search-by-meaning__line')?.getBoundingClientRect();
        const coverage = element.querySelector('.row__coverage')!.getBoundingClientRect();
        const error = element.querySelector('.row__error')!.getBoundingClientRect();
        return { firstGap: coverage.y - (line ?? name).bottom, errorGap: error.y - coverage.bottom, rowPadding: parseFloat(getComputedStyle(element).paddingTop), rowGap: parseFloat(getComputedStyle(element).rowGap) };
      });
      expect(spacing.firstGap).toBeGreaterThan(spacing.errorGap);
      expect(spacing.firstGap).toBeLessThanOrEqual(spacing.rowPadding + (provider === 'ollama' ? spacing.rowGap : 0));
      expect(spacing.errorGap).toBeGreaterThanOrEqual(0);
      await expect(row.getByRole('button', { name: /^Retry/ })).toHaveCount(1);
      await expect(row.getByRole('button', { name: 'Build index, Search by meaning' })).toHaveCount(1);
      await expect(row.getByRole('button', { name: 'Turn off, Search by meaning' })).toHaveCount(1);
      if (provider === 'ollama') await expect(row.getByRole('button')).toHaveText(['Retry', 'Build index', 'Turn off']);
    });
  }
}

test('failed start with search off keeps Retry and Turn off on one line', async ({ page }) => {
  await installOperations(page);
  await page.route('**/api/v1/embeddings/local', route => route.fulfill({ json: {
    host: 'archive.example.test', enabled: false, provider: 'builtin', phase: 'idle', download_bytes: 290000000,
    done_bytes: 0, total_bytes: 0, error: 'embedding endpoint failed'
  } }));
  await page.goto(`/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'settings' }))}`);
  const row = page.locator('[data-feature="message_embedding"]');
  const retry = await row.getByRole('button', { name: 'Retry', exact: true }).boundingBox();
  const off = await row.getByRole('button', { name: 'Turn off, Search by meaning' }).boundingBox();
  expect(off!.y).toBe(retry!.y);
});

test('local search hint follows results', async ({ page }) => {
  await installOperations(page);
  await page.route('**/api/v1/embeddings/local', route => route.fulfill({ json: {
    host: 'archive.example.test', enabled: false, provider: '', phase: 'idle', download_bytes: 290000000, done_bytes: 0, total_bytes: 0
  } }));
  await page.goto(`/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything', query: 'launch', searchMode: 'full_text' }))}`);
  const hint = page.locator('.local-search-hint');
  await hint.waitFor({ state: 'visible' });
  const tableGap = await hint.evaluate(element => element.getBoundingClientRect().y - document.querySelector('.results-split')!.getBoundingClientRect().bottom);
  expect(tableGap).toBeGreaterThan(0);
});

test('phone Appearance dropdowns fill the card', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await installOperations(page);
  await page.goto(`/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'settings' }))}`);
  await page.getByRole('button', { name: 'Appearance', exact: true }).click();
  for (const name of ['Theme', 'Density']) {
    const dropdown = page.getByRole('combobox', { name: new RegExp(`^${name}`) });
    await expect(dropdown).toBeVisible();
    const gap = await dropdown.evaluate(element => {
      const fields = element.closest('.settings-fields')!;
      return fields.getBoundingClientRect().right - parseFloat(getComputedStyle(fields).paddingRight)
        - element.getBoundingClientRect().right;
    });
    expect(Math.abs(gap), name).toBeLessThanOrEqual(1);
  }
});
