import { expect, test, type Locator } from '@playwright/test';
import { mockArchiveLayout } from './archive-layout';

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
    await expect(page.getByRole('button', { name: 'Messages', current: 'page' })).toHaveCSS('background-color', hosted ? 'rgb(38, 40, 43)' : 'rgb(29, 31, 40)');
    await expect(table).toHaveCSS('background-color', await backgroundColor(table, 'var(--bg-surface)'));
    await expect(filter).toHaveCSS('background-color', await backgroundColor(filter, 'var(--bg-raised, var(--bg-inset))'));
    if (hosted) {
      await page.emulateMedia({ colorScheme: 'light' });
      await expect(page.getByRole('button', { name: 'Messages', current: 'page' })).toHaveCSS('background-color', 'rgb(242, 244, 247)');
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
  await expect(page.getByRole('button', { name: 'Messages', current: 'page' })).toHaveCSS('background-color', 'rgb(50, 58, 72)');
});
