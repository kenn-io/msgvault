import AxeBuilder from '@axe-core/playwright';
import { expect, test, type Page } from '@playwright/test';
import { expectKitTheme, selectKitOption, selectWorkspace, setKitTheme, setTemporaryDensity, stubOperationStatus } from '../kit-ui';
import { assertCardDAVForbiddenMarkersAbsent, installCardDAV } from './fixtures/carddav';
import { installDirectoryReviewArchive, installMixedArchive } from './fixtures/mixed-archive';
import { installOperations } from './fixtures/operations';
import { installTimeline } from '../timeline-fixture';
import { sourceStatus } from '../../src/lib/jobs/fixtures.test-support';

async function openPersonFacts(page: Page): Promise<void> {
  await page.goto('/?explore=' + encodeURIComponent(JSON.stringify({ workspace: 'relationships', directoryPersonID: 42 })));
  await expect(page.getByRole('radio', { name: 'Messages', exact: true })).toBeVisible();
  await page.getByRole('radio', { name: 'Details', exact: true }).click();
  await page.getByRole('region', { name: 'Facts', exact: true }).getByRole('button', { name: 'Show', exact: true }).click();
}

async function assertNoViolations(page: Page, label: string) {
  const result = await new AxeBuilder({ page }).analyze();
  expect(result.violations, `${label}: ${result.violations.map((v) => `${v.id}: ${v.help}`).join('; ')}`)
    .toEqual([]);
}

for (const theme of ['light', 'dark'] as const) {
  test(`${theme} Past runs, detail, failure, and narrow states have no axe violations`, async ({ page }) => {
    test.slow();
    const fixture = await installOperations(page);
    await page.goto('/?workspace=everything');
    await setKitTheme(page, theme);
    const openHistory = async () => {
      const opener = page.getByRole('button', { name: 'Open navigation' });
      if (await opener.isVisible()) await opener.click();
      await page.getByRole('button', { name: /Sync status:/ }).click();
      await page.getByRole('menuitem', { name: 'Past runs' }).click();
    };
    await openHistory();
    await expect(page.getByRole('dialog', { name: 'Past runs' })).toBeVisible();
    await assertNoViolations(page, `Past runs ${theme}`);
    await page.getByRole('button', { name: 'Open CardDAV sync run' }).click();
    await expect(page.getByRole('region', { name: 'Operation run detail' })).toContainText('CardDAV sync failed.');
    await assertNoViolations(page, `Run detail ${theme}`);
    await page.setViewportSize({ width: 390, height: 844 });
    await assertNoViolations(page, `Narrow run detail ${theme}`);
    await page.keyboard.press('Escape');
    fixture.failNextHistory();
    await page.reload();
    await openHistory();
    await expect(page.getByRole('dialog', { name: 'Past runs' }).getByRole('alert').filter({ hasText: 'Unable to load operation history.' })).toBeVisible();
    await assertNoViolations(page, `History failure ${theme}`);
    await page.keyboard.press('Escape');
    fixture.setOperationConfigured('visual_embedding', false);
    await page.reload();
    await openHistory();
    await page.getByRole('button', { name: 'Open Visual embedding run' }).click();
    await page.getByRole('button', { name: 'Open Visual attachment status' }).click();
    await expect(page.getByRole('button', { name: 'Open visual attachment settings' })).toBeVisible();
    await assertNoViolations(page, `Visual setup ${theme}`);
  });
}

for (const theme of ['light', 'dark'] as const) {
  test(`${theme} Timeline views, notices, and the people picker have no axe violations`, async ({ page }) => {
    test.slow();
    await installTimeline(page);
    await page.goto('/?workspace=timeline');
    await setKitTheme(page, theme);
    const view = page.getByRole('main', { name: 'Timeline' });
    await expect(view.getByRole('heading', { name: 'Thursday, Oct 22', exact: true })).toBeVisible();
    await assertNoViolations(page, `Timeline day ${theme}`);
    await view.getByRole('button', { name: 'Previous day' }).click();
    await expect(view.getByText('No activity', { exact: true })).toBeVisible();
    await assertNoViolations(page, `Timeline empty day ${theme}`);

    await view.getByRole('tab', { name: 'Person' }).click();
    const people = view.getByRole('region', { name: 'People' });
    await expect(people.getByRole('button', { name: /Alex Example/ })).toBeVisible();
    await assertNoViolations(page, `Timeline people ${theme}`);
    await people.getByRole('button', { name: /Alex Example/ }).click();
    await expect(view.getByRole('heading', { name: 'Alex Example', level: 2 })).toBeVisible();
    await view.getByText('Details', { exact: true }).click();
    await assertNoViolations(page, `Timeline person ${theme}`);

    await view.getByRole('listitem').filter({ hasText: 'Thanks for the notes' }).getByRole('button', { name: 'Around' }).click();
    await expect(view.locator('[aria-current="true"]')).toBeVisible();
    await assertNoViolations(page, `Timeline around ${theme}`);
    await page.setViewportSize({ width: 390, height: 844 });
    await assertNoViolations(page, `Narrow Timeline around ${theme}`);
  });
}

for (const theme of ['light', 'dark'] as const) {
  test(`${theme} Manage pages and their states have no axe violations`, async ({ page }) => {
    test.slow();
    await installMixedArchive(page);
    await page.route('**/api/v1/settings', (route) => route.fulfill({ headers: { ETag: '"settings"' }, json: {
      groups: [
        { id: 'browser', label: 'Appearance', description: 'How the web app looks.' },
        { id: 'server', label: 'Daemon', description: 'How the daemon runs.' },
        { id: 'search', label: 'Search', description: 'Semantic search.' }
      ],
      settings: [
        { key: 'web.theme', group: 'browser', label: 'Theme', kind: 'string', value: { string: 'system' },
          options: ['system', 'light', 'dark'], restart_required: false },
        { key: 'web.density', group: 'browser', label: 'Density', kind: 'string', value: { string: 'compact' },
          options: ['compact', 'comfortable'], restart_required: false },
        { key: 'server.log_level', group: 'server', label: 'Log level', kind: 'string',
          value: { string: 'info' }, restart_required: true },
        { key: 'vector.enabled', group: 'search', label: 'Semantic search', kind: 'boolean',
          value: { boolean: false }, restart_required: true }
      ],
      pending_restart: false
    } }));
    await page.route('**/api/v1/sources/status', (route) => route.fulfill({ json: { sources: [{
      id: 1, source_type: 'mbox', identifier: 'import@example.com', display_name: 'Synthetic import',
      last_sync_at: null, updated_at: '2026-07-19T10:00:00Z', active_sync: null, last_successful_sync: null,
      can_sync: false, sync_unavailable_reason: 'source_not_schedulable', scheduled: false, next_sync_at: null,
      latest_sync: { id: 9, source_id: 1, started_at: '2026-07-19T10:00:00Z', completed_at: '2026-07-19T10:01:00Z',
        status: 'failed', messages_processed: 1, messages_added: 0, messages_updated: 0, errors_count: 1,
        error_message: 'Synthetic failure', item_errors: [{ source_message_id: 'm-1', phase: 'ingest',
          error_kind: 'mime_error', error_message: 'Malformed MIME header', created_at: '2026-07-19T10:01:00Z' }] }
    }] } }));
    await page.goto('/');
    await setKitTheme(page, theme);

    await selectWorkspace(page, 'Sources');
    await page.getByRole('button', { name: 'Details for Synthetic import' }).click();
    await page.getByText('1 failed item listed', { exact: true }).click();
    await expect(page.getByText('Malformed MIME header')).toBeVisible();
    await assertNoViolations(page, `Sources row detail ${theme}`);

    await selectWorkspace(page, 'Staged deletions');
    await expect(page.getByText('Nothing staged')).toBeVisible();
    await assertNoViolations(page, `Deletions empty ${theme}`);

    await page.route('**/api/v1/deletions', (route) => route.fulfill({ json: { manifests: [
      { id: 'batch-pending', status: 'pending', created_at: '2026-07-19T10:00:00Z', created_by: 'api',
        description: 'Reviewed selection', message_count: 3 },
      { id: 'batch-done', status: 'completed', created_at: '2026-07-18T10:00:00Z', created_by: 'api',
        description: 'Older cleanup', message_count: 12 },
      { id: 'batch-cancelled', status: 'cancelled', created_at: '2026-07-17T10:00:00Z', created_by: 'api',
        description: 'Withdrawn selection', message_count: 1 }
    ] } }));
    await page.route('**/api/v1/deletions/batch-done', (route) => route.fulfill({ json: {
      id: 'batch-done', status: 'completed', created_at: '2026-07-18T10:00:00Z', created_by: 'api',
      description: 'Older cleanup', message_count: 12, account: 'archive@example.com',
      execution: { succeeded: 11, failed: 1, failed_ids: ['msg-1'] }
    } }));
    await selectWorkspace(page, 'Messages');
    await selectWorkspace(page, 'Staged deletions');
    const manifests = page.getByRole('table', { name: 'Staged deletions' });
    await expect(manifests.getByText('Deleted', { exact: true })).toBeVisible();
    await assertNoViolations(page, `Deletions manifests table ${theme}`);
    await manifests.getByRole('row').filter({ has: page.getByRole('cell', { name: '12', exact: true }) }).getByRole('button', { name: /^Open batch from / }).click();
    await expect(page.getByRole('dialog', { name: /^Staged / }).getByText('archive@example.com')).toBeVisible();
    await assertNoViolations(page, `Deletions manifest detail ${theme}`);

    await selectWorkspace(page, 'Messages');
    const grid = page.getByRole('grid', { name: 'Messages results' });
    await grid.focus();
    await page.keyboard.press('Space');
    await page.keyboard.press('d');
    const review = page.getByRole('dialog', { name: 'Review deletion' });
    await expect(review).toBeVisible();
    await expect(review.getByRole('button', { name: 'Stage 1 message', exact: true })).toBeVisible();
    await assertNoViolations(page, `Deletions review ${theme}`);
    await page.keyboard.press('Escape');

    await selectWorkspace(page, 'Settings');
    await page.getByRole('button', { name: 'Appearance', exact: true }).click();
    await selectKitOption(page, 'Theme', theme === 'light' ? 'Dark' : 'Light');
    await expect(page.getByRole('button', { name: 'Save changes' })).toBeVisible();
    const nav = page.getByRole('main', { name: 'Settings' }).getByRole('navigation');
    for (const category of await nav.getByRole('button').all()) {
      await category.click();
      await assertNoViolations(page, `Settings ${await category.textContent()} with a draft ${theme}`);
    }
  });
}

for (const theme of ['light', 'dark'] as const) {
  for (const density of ['compact', 'comfortable'] as const) {
    test(`${theme}/${density} primary workspaces and representative states have no axe violations`, async ({ page }) => {
      test.slow();
      await installMixedArchive(page);
      await page.unroute('**/api/v1/participants/12/files/search');
      await page.route('**/api/v1/participants/12/files/search', async (route) => {
        const body = route.request().postDataJSON() as { mime_families?: string[] };
        const media = body.mime_families?.includes('image');
        return route.fulfill({ json: {
          files: [{
            id: media ? 8 : 7, key: media ? 'file:8' : 'file:7', entry_key: 'message:100001',
            message_id: 100001, conversation_id: 100001, occurred_at: '2026-01-03T12:00:00Z',
            source_id: 1, source_type: 'synthetic', source_identifier: 'archive@example.com',
            containing_title: 'Synthetic email', filename: media ? 'archive-photo.png' : 'archive-notes.pdf',
            mime_type: media ? 'image/png' : 'application/pdf', mime_family: media ? 'image' : 'pdf',
            size_bytes: 2048, content_state: 'metadata_only', content_available: false,
            person_provenance: {
              participant_ids: [12], roles: ['from', 'conversation_member'],
              directions: ['from_person', 'group']
            }
          }],
          total_count: 1, cache_revision: 'mixed-100k', search_provenance: {}
        } });
      });
      await page.goto('/');
      await setKitTheme(page, theme);
      await setTemporaryDensity(page, density === 'compact' ? 'Compact' : 'Comfortable');

      await selectWorkspace(page, 'People');
      // Walk each pane so every layout gets its own axe pass.
      const hub = page.getByRole('main', { name: 'People' });
      await expect(hub).toBeVisible();
      const relationshipList = page.getByRole('grid', { name: 'People results' });
      await expect(relationshipList.getByText('Archive Person')).toBeVisible();
      await assertNoViolations(page, `Relationships list ${theme}/${density}`);
      await relationshipList.getByText('Archive Person').click();
      await expect(page.getByRole('heading', { name: 'Archive Person' })).toBeVisible();
      const relationshipTimeline = page.getByRole('grid', { name: 'Messages results' });
      await expect(relationshipTimeline.locator('[data-row-key]').first()).toBeVisible();
      await assertNoViolations(page, `Relationships timeline ${theme}/${density}`);
      await page.getByRole('radio', { name: 'Files', exact: true }).click();
      await expect(page.getByRole('grid', { name: 'Files results' }).getByText('archive-notes.pdf')).toBeVisible();
      await assertNoViolations(page, `Person files ${theme}/${density}`);
      await page.getByRole('radio', { name: 'Media' }).click();
      await expect(page.getByRole('button', { name: 'Open archive-photo.png' })).toBeVisible();
      await assertNoViolations(page, `Person media ${theme}/${density}`);
      await page.getByRole('radio', { name: 'Messages' }).click();
      await expect(relationshipTimeline).toBeVisible();
      await relationshipTimeline.focus();
      await page.keyboard.press('Enter');
      await expect(page.getByRole('complementary', { name: /Reading pane/ })).toBeVisible();
      await assertNoViolations(page, `Relationships reading pane ${theme}/${density}`);
      await page.keyboard.press('Escape');

      await selectWorkspace(page, 'Messages');
      const grid = page.getByRole('grid', { name: 'Messages results' });
      await expect(grid.locator('[data-row-key]').first()).toBeVisible();
      await assertNoViolations(page, `Everything ${theme}/${density}`);
      await grid.focus();
      await page.keyboard.press('Enter');
      await expect(page.getByRole('complementary', { name: /Reading pane/ })).toBeVisible();
      await assertNoViolations(page, `reading pane ${theme}/${density}`);
      await page.keyboard.press('Escape');

      await page.keyboard.press('Shift+/');
      const keyboardHelp = page.getByRole('dialog', { name: 'Keyboard shortcuts' });
      await expect(keyboardHelp).toBeVisible();
      await assertNoViolations(page, `modal ${theme}/${density}`);
      await keyboardHelp.getByRole('button', { name: 'Close' }).click();

      await selectWorkspace(page, 'People');
      await page.getByRole('complementary', { name: 'People', exact: true }).getByRole('button', { name: 'Filter', exact: true }).click();
      await page.getByText('Saved', { exact: true }).click();
      await page.keyboard.press('Escape');
      await expect(page.getByRole('grid', { name: 'People results' }).getByText('Archive Person')).toBeVisible();
      await assertNoViolations(page, `Saved People ${theme}/${density}`);

      for (const workspace of ['Files', 'Sources', 'Staged deletions', 'Settings']) {
        await selectWorkspace(page, workspace);
        await expect(page.getByRole('main', { name: workspace, exact: true })).toBeVisible();
        await assertNoViolations(page, `${workspace} ${theme}/${density}`);
        if (workspace === 'Files') {
          const files = page.getByRole('grid', { name: 'Files results' });
          await files.focus();
          await page.keyboard.press('Enter');
          const viewer = page.getByRole('dialog', { name: 'View synthetic.txt' });
          await expect(viewer).toBeVisible();
          await assertNoViolations(page, `viewer ${theme}/${density}`);
          await viewer.getByRole('button', { name: 'Close file viewer' }).click();
        }
      }
    });
  }
}

for (const theme of ['light', 'dark'] as const) {
  test(`${theme} menus, selection bar, Save view dialog, and navigation have no axe violations`, async ({ page }) => {
    await installMixedArchive(page);
    await page.goto(`/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    await setKitTheme(page, theme);
    const grid = page.getByRole('grid', { name: 'Messages results' });
    await expect(grid.locator('[data-row-key]').first()).toBeVisible();

    await page.getByRole('button', { name: 'Display' }).click();
    await expect(page.getByRole('menuitemradio', { name: 'Compact' })).toBeVisible();
    await assertNoViolations(page, `Display menu ${theme}`);
    await expect(page.getByRole('menuitem', { name: /^Size/ })).toBeVisible();
    await page.keyboard.press('Escape');
    await expect(page.getByRole('menuitem', { name: /^Size/ })).toHaveCount(0);

    await grid.focus();
    await page.keyboard.press('Home');
    await page.keyboard.press('Space');
    await expect(page.getByRole('status').filter({ hasText: '1 selected' })).toBeVisible();
    await expect(page.getByRole('button', { name: 'Review deletion…' })).toBeVisible();
    await assertNoViolations(page, `selection bar ${theme}`);
    await page.getByRole('button', { name: 'Clear selection' }).click();

    await page.getByRole('button', { name: 'Save view…' }).click();
    const saveView = page.getByRole('dialog', { name: 'Save view' });
    await expect(saveView.getByRole('textbox', { name: 'Name' })).toBeFocused();
    await assertNoViolations(page, `Save view dialog ${theme}`);
    await saveView.getByRole('button', { name: 'Cancel' }).click();
    await expect(saveView).toHaveCount(0);

    await selectWorkspace(page, 'Files');
    await expect(page.getByRole('grid', { name: 'Files results' }).getByText('synthetic.txt')).toBeVisible();
    await page.getByRole('button', { name: 'Filter', exact: true }).click();
    const filter = page.getByRole('dialog', { name: 'Filter', exact: true });
    await expect(filter.getByRole('checkbox', { name: 'Images', exact: true })).toBeVisible();
    await assertNoViolations(page, `Filter popover ${theme}`);
    await page.keyboard.press('Escape');
    await expect(filter).toHaveCount(0);

    await page.getByRole('button', { name: 'Collapse sidebar' }).click();
    await page.getByRole('navigation', { name: 'Primary' }).getByRole('button', { name: 'Messages' }).hover();
    await expect(page.getByRole('tooltip', { name: 'Messages' })).toBeVisible();
    await assertNoViolations(page, `rail tooltip ${theme}`);

    await page.setViewportSize({ width: 420, height: 860 });
    await page.getByRole('button', { name: 'Open navigation' }).click();
    await expect(page.getByRole('navigation', { name: 'Primary' })).toBeVisible();
    await assertNoViolations(page, `narrow navigation menu ${theme}`);
  });
}

const PERSON_SECTIONS = ['Messages', 'Files', 'Details'];

for (const theme of ['light', 'dark'] as const) {
  test(`${theme} Directory filters and every person section have no axe violations`, async ({ page }) => {
    test.slow();
    await installMixedArchive(page);
    await page.setViewportSize({ width: 1280, height: 900 });
    await page.goto(`/?explore=${encodeURIComponent(JSON.stringify({
      workspace: 'relationships', relationshipSaved: true, directoryLastContactAfter: '2026-01-01'
    }))}`);
    await setKitTheme(page, theme);

    const directory = page.getByRole('main', { name: 'People' });
    await directory.getByRole('button', { name: 'Filter', exact: true }).click();
    await page.getByText('Profile filters', { exact: true }).click();
    await page.keyboard.press('Escape');
    await expect(directory.getByRole('group', { name: 'Profile filters' })).toBeVisible();
    await expect(directory.getByRole('button', { name: /^Remove Last contacted after .*$/ })).toBeVisible();
    await assertNoViolations(page, `Directory filters ${theme}`);

    await directory.getByRole('row', { name: /Archive Person/ }).click();
    const detail = page.getByRole('group', { name: 'Person page' });
    await expect(detail.getByRole('heading', { name: 'Archive Person' })).toBeVisible();
    for (const section of PERSON_SECTIONS) {
      const tab = detail.getByRole('radiogroup', { name: 'Person tabs' }).getByRole('radio', { name: section, exact: true });
      await tab.click();
      await expect(tab).toBeChecked();
      await assertNoViolations(page, `Person ${section} ${theme}`);
    }
    for (const depth of [2, 3]) {
      await detail.getByRole('radio', { name: `${depth} steps` }).click();
      const network = detail.getByRole('region', { name: `Network at ${depth} steps` });
      await expect(network).toHaveAttribute('aria-busy', 'false');
      await expect(network.getByRole('button', { name: 'Shared Organization' })).toBeVisible();
      await assertNoViolations(page, `Person Details ${depth} steps ${theme}`);
    }
  });

  test(`${theme} Possible duplicates and imported connections have no axe violations`, async ({ page }) => {
    await installDirectoryReviewArchive(page);
    await page.goto(`/?explore=${encodeURIComponent(JSON.stringify({
      workspace: 'relationships', peopleDuplicates: true
    }))}`);
    await setKitTheme(page, theme);
    await expect(page.locator('#duplicate-17')).toBeVisible();
    await assertNoViolations(page, `Possible duplicates ${theme}`);

    for (const viewport of [{ width: 1280, height: 900 }, { width: 390, height: 844 }]) {
      await page.setViewportSize(viewport);
      await page.goto(`/?explore=${encodeURIComponent(JSON.stringify({
        workspace: 'relationships', directoryPersonID: 7
      }))}`);
      await setKitTheme(page, theme);
      await expect(page.getByRole('radio', { name: 'Messages', exact: true })).toBeVisible();
      await page.getByRole('radio', { name: 'Details', exact: true }).click();
      await expect(page.getByText(/^Friend · from a contact file/)).toBeVisible();
      await assertNoViolations(page, `Imported relationships ${theme} ${viewport.width}`);
    }
  });
}

test('People duplicates, merge, split, and Fact gate have no axe violations', async ({ page }) => {
  test.slow();
  await installDirectoryReviewArchive(page);
  await page.goto('/?explore=' + encodeURIComponent(JSON.stringify({ workspace: 'relationships', peopleDuplicates: true })));
  await expect(page.locator('#duplicate-17')).toBeVisible();
  await page.locator('#duplicate-19').getByRole('button', { name: 'Merge', exact: true }).click();
  await page.getByRole('button', { name: 'Back to People' }).click();
  await expect(page.getByRole('dialog', { name: 'Resolve person merge' })).toBeVisible();
  await assertNoViolations(page, 'Directory person merge');
  await page.setViewportSize({ width: 390, height: 844 });
  await openPersonFacts(page);
  await expect(page.getByRole('radiogroup', { name: 'Fact ledger section' })).toBeVisible();
  await assertNoViolations(page, 'Directory Fact ledger narrow');
  await page.setViewportSize({ width: 1280, height: 720 });

  await page.evaluate(() => fetch('/api/v1/people/7/merge', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', 'If-Match': '"person-7-r4", "person-9-r2"', 'Idempotency-Key': 'synthetic-accessibility-merge' },
    body: JSON.stringify({ absorbed_person_id: 9 })
  }).then(() => undefined));
  await page.goto(`/?explore=${encodeURIComponent(JSON.stringify({
    workspace: 'relationships', relationshipSaved: true, directoryPersonID: 7
  }))}`);
  await page.getByRole('button', { name: 'More actions', exact: true }).click();
  await page.getByRole('menuitem', { name: 'History', exact: true }).click();
  const dialog = page.getByRole('dialog', { name: 'History' });
  await dialog.getByRole('region', { name: 'Merges' }).getByRole('button', { name: /^Open .+ merged into .+ · / }).click();
  const detail = page.getByRole('region', { name: 'Merge detail' });
  await expect(detail).toBeVisible();
  await assertNoViolations(page, 'Directory merge history detail');
  await detail.getByRole('button', { name: 'Split…' }).click();
  const splitCancel = page.getByRole('dialog').getByRole('button', { name: /^Back to .+ merged into / });
  await expect(splitCancel).toBeEnabled();
  await expect(splitCancel).toHaveCSS('opacity', '1');
  await assertNoViolations(page, 'Directory split modal');
});

for (const mode of ['failed', 'malformed'] as const) {
  test(`Directory Fact claims fail closed with an accessible ${mode} target catalog`, async ({ page }) => {
    const fixture = await installDirectoryReviewArchive(page);
    if (mode === 'failed') fixture.failFactCatalog();
    else fixture.malformFactCatalog();
    await openPersonFacts(page);

    const fact = page.getByRole('region', { name: 'Facts' });
    await fact.getByRole('radio', { name: 'Claims' }).click();
    await expect(fact.getByRole('status', {
      name: 'Fact value hidden until target sensitivity is verified.'
    })).toBeVisible();
    await expect(fact).not.toContainText('Allowed synthetic sensitive value.');
    await expect(fact.getByRole('button', { name: 'Reveal sensitive fact value' })).toHaveCount(0);
    await assertNoViolations(page, `Directory Fact ledger ${mode} catalog`);
  });
}

test('Directory Fact claims stay private and accessible while the target catalog is deferred', async ({ page }) => {
  const fixture = await installDirectoryReviewArchive(page);
  const releaseCatalog = fixture.deferFactCatalog();
  await openPersonFacts(page);

  const fact = page.getByRole('region', { name: 'Facts' });
  await fact.getByRole('radio', { name: 'Claims' }).click();
  await expect(fact.getByRole('status', {
    name: 'Fact value hidden until target sensitivity is verified.'
  })).toBeVisible();
  await expect(fact).not.toContainText('Allowed synthetic sensitive value.');
  await assertNoViolations(page, 'Directory Fact ledger deferred catalog');

  releaseCatalog();
  await expect(fact.getByRole('button', { name: 'Reveal sensitive fact value' })).toBeVisible();
  await expect(fact).not.toContainText('Allowed synthetic sensitive value.');
});

test('CardDAV account, operations, conflicts, modal, and publication are accessible at desktop and narrow widths', async ({ page }) => {
  test.slow();
  await installMixedArchive(page);
  await installCardDAV(page, { configured: true, staleConflictOnce: false });

  for (const viewport of [
    { label: 'desktop', width: 1280, height: 900 },
    { label: 'narrow', width: 390, height: 844 }
  ]) {
    await page.setViewportSize({ width: viewport.width, height: viewport.height });
    await page.goto(`/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'settings' }))}`);
    const cardDAVCategory = page.getByRole('button', { name: 'Contacts', exact: true });
    await cardDAVCategory.focus();
    await page.keyboard.press('Enter');

    await expect(page.getByLabel('CardDAV status summary')).toContainText('Configured');
    await expect(page.getByLabel('CardDAV status summary')).toContainText('Runtime available');
    await expect(page.getByLabel('CardDAV status summary')).toContainText('Credential ready');
    await expect(page.getByText('Scheduled sync enabled')).toBeVisible();
    await expect(page.getByRole('table', { name: 'CardDAV sync history' })).toContainText('Succeeded');
    await assertNoViolations(page, `CardDAV account and operations ${viewport.label}`);
    await assertCardDAVForbiddenMarkersAbsent(page);

    const conflictRow = page.getByRole('button', { name: 'Review conflict 41 in Synthetic contacts' });
    await conflictRow.focus();
    await page.keyboard.press('Enter');
    const baseBox = await page.getByLabel('Last synced version contact details').boundingBox();
    const localBox = await page.getByLabel('msgvault contact details').boundingBox();
    expect(baseBox).not.toBeNull();
    expect(localBox).not.toBeNull();
    if (viewport.label === 'desktop') expect(Math.abs(baseBox!.y - localBox!.y)).toBeLessThan(2);
    else expect(localBox!.y).toBeGreaterThan(baseBox!.y + baseBox!.height - 2);
    await assertNoViolations(page, `CardDAV conflict detail ${viewport.label}`);
    await assertCardDAVForbiddenMarkersAbsent(page);

    const keepLocal = page.getByRole('button', { name: 'Use msgvault version' }).first();
    await keepLocal.focus();
    await page.keyboard.press('Enter');
    await expect(page.getByRole('dialog', { name: 'Restore in address book' })).toBeVisible();
    await assertNoViolations(page, `CardDAV conflict modal ${viewport.label}`);
    await assertCardDAVForbiddenMarkersAbsent(page);
    await page.keyboard.press('Escape');
    await expect(keepLocal).toBeFocused();

    await page.goto(`/?explore=${encodeURIComponent(JSON.stringify({
      workspace: 'relationships', relationshipSaved: true, directoryPersonID: 42
    }))}`);
    await page.getByRole('button', { name: 'More actions', exact: true }).click();
    await page.getByRole('menuitem', { name: 'Publish to address book…', exact: true }).click();
    const publication = page.getByRole('region', { name: 'CardDAV publication' });
    await expect(publication).toContainText('Not published');
    await expect(publication).toContainText('Desired publication: Unpublished');
    await expect(publication).toContainText('Publication address book: Synthetic contacts.');
    await expect(publication.getByRole('switch', { name: 'Publish person to CardDAV' })).toBeEnabled();
    await assertNoViolations(page, `CardDAV publication ${viewport.label}`);
    await assertCardDAVForbiddenMarkersAbsent(page);
  }
});

for (const theme of ['light', 'dark'] as const) {
  for (const density of ['compact', 'comfortable'] as const) {
    test(`${theme}/${density} login, loading, empty, error, and degraded states have no axe violations`, async ({ page }) => {
      await stubOperationStatus(page);
      // An archive without sources shows first-run setup in place of the results.
      let sources = [sourceStatus({ scheduled: false })];
      await page.route('**/api/v1/sources/status', route => route.fulfill({ json: { sources } }));
      let sessionRequired = true;
      let exploreMode: 'loading' | 'empty' | 'error' | 'degraded' = 'loading';
      await page.addInitScript(({ theme, density }) => {
        sessionStorage.setItem('msgvault.appearance.override', JSON.stringify({ theme, density }));
      }, { theme, density });
      await page.route('**/api/session', (route) => route.fulfill({ json: sessionRequired
        ? { auth_mode: 'required', https: true, plain_http_warning: false }
        : { auth_mode: 'loopback', https: false, plain_http_warning: false } }));
      await page.route('**/api/v1/saved-views', route => route.fulfill({ json: { saved_views: [] } }));
      await page.route('**/api/v1/settings', (route) => route.fulfill({ json: {
        settings: [
          { key: 'web.theme', value: { string: 'light' } },
          { key: 'web.density', value: { string: 'compact' } }
        ], pending_restart: false
      } }));
      await page.route('**/api/v1/explore', async (route) => {
        if (exploreMode === 'loading') return new Promise(() => {});
        if (exploreMode === 'error') return route.fulfill({
          status: 500, json: { error: 'internal_error', message: 'Synthetic request failure.' }
        });
        if (exploreMode === 'degraded') return route.fulfill({ status: 503, json: {
          error: 'analytical_cache_unavailable', message: 'Synthetic cache unavailable.',
          readiness: 'absent', recovery_action: 'msgvault build-cache'
        } });
        return route.fulfill({ json: {
          rows: [], total_count: 0, cache_revision: 'empty', search_provenance: {}
        } });
      });

      // This test exercises Everything's own loading/empty/error/degraded
      // states, not the Relationships hub, so it lands there explicitly
      // rather than relying on whatever the default landing workspace is.
      await page.goto(`/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
      await expectKitTheme(page, theme);
      await expect(page.locator('html')).toHaveAttribute('data-density', density);
      await expect(page.getByRole('main', { name: 'Authentication' })).toBeVisible();
      await expect(page.getByLabel('API key')).toBeVisible();
      await assertNoViolations(page, `login ${theme}/${density}`);

      sessionRequired = false;
      await page.reload();
      const grid = page.getByRole('grid', { name: 'Messages results' });
      await expect(grid).toHaveAttribute('aria-busy', 'true');
      await expect(page.getByTestId('everything-skeleton').first()).toBeVisible();
      await assertNoViolations(page, `loading ${theme}/${density}`);

      exploreMode = 'empty';
      sources = [];
      await page.reload();
      await expect(page.getByRole('heading', { name: 'Add your first source' })).toBeVisible();
      await assertNoViolations(page, `empty archive ${theme}/${density}`);

      sources = [sourceStatus({ scheduled: false })];
      await page.goto('/?workspace=everything');
      await expect(page.getByText('No items match this view')).toBeVisible();
      await assertNoViolations(page, `empty view with a source ${theme}/${density}`);

      exploreMode = 'error';
      await page.reload();
      await expect(page.getByText("Can't load messages")).toBeVisible();
      await expect(page.getByText('Error code: 500')).toBeVisible();
      await assertNoViolations(page, `error ${theme}/${density}`);

      exploreMode = 'degraded';
      await page.reload();
      const degraded = page.getByRole('alert');
      await expect(degraded).toContainText('Analytical cache unavailable');
      await expect(degraded).toContainText('Synthetic cache unavailable.');
      await expect(degraded).toContainText('msgvault build-cache');
      await assertNoViolations(page, `degraded ${theme}/${density}`);
    });
  }
}
