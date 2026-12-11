import { expect, test, type Page } from '@playwright/test';

import {
  assertCardDAVForbiddenMarkersAbsent,
  CARD_DAV_FORBIDDEN_MARKERS,
  installCardDAV
} from './e2e/fixtures/carddav';

// Browser boundary: Playwright proves the built Svelte application's request
// construction, state transitions, keyboard/focus behavior, responsive UI,
// and accessibility through intercepted HTTP transport. It is not live
// CardDAV-server or live Go-backend integration. Task 4 generated-client/API
// tests and the controller request tests own exact wire-contract proof.

test('keyboard journey configures CardDAV, reconciles roles, syncs history, and resolves a conflict', async ({ page }) => {
  const fixture = await installCardDAV(page);
  await page.goto(`/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'settings' }))}`);

  const cardDAVCategory = page.getByRole('button', { name: 'Contacts', exact: true });
  await cardDAVCategory.focus();
  await page.keyboard.press('Enter');
  await expect(page.getByRole('heading', { name: 'Contacts', exact: true })).toBeVisible();
  await expect(page.getByText('Not configured', { exact: true })).toBeVisible();
  await expect(page.getByRole('alert')).toHaveText('CardDAV account discovery is missing. Test and save the account again.');
  expect(fixture.requests.filter(({ path }) => /carddav\/(books|conflicts)$/.test(path))).toEqual([]);

  await page.getByLabel('Base URL').fill('https://carddav.example.test/');
  await page.getByLabel('Username').fill('synthetic-user');
  await page.getByLabel('Password').fill(fixture.password);
  const enabled = page.getByRole('switch', { name: 'Enabled' });
  await enabled.focus();
  await page.keyboard.press('Space');
  const presets = page.getByRole('combobox', { name: 'Presets: Off' });
  await presets.focus();
  await page.keyboard.press('Enter');
  await page.getByRole('option', { name: 'Custom' }).click();
  await page.getByLabel('Schedule').fill('0 2 * * *');

  const testConnection = page.getByRole('button', { name: 'Test CardDAV connection' });
  await testConnection.focus();
  await page.keyboard.press('Enter');
  await expect(page.getByText('Connection successful. Found 2 address books.')).toBeVisible();

  const save = page.getByRole('button', { name: 'Save CardDAV account' });
  await save.focus();
  await page.keyboard.press('Enter');
  await expect(page.getByText('CardDAV account saved. Found 2 address books.')).toBeVisible();

  expect(fixture.requests.filter(({ path }) => path === '/api/v1/carddav/account/test')).toEqual([{
    method: 'POST',
    path: '/api/v1/carddav/account/test',
    query: {},
    body: {
      connection: 'default',
      base_url: 'https://carddav.example.test/',
      username: 'synthetic-user',
      enabled: true,
      schedule: '0 2 * * *'
    },
    passwordMatched: true
  }]);
  expect(fixture.requests.filter(({ path }) => path === '/api/v1/carddav/account')).toEqual([{
    method: 'PUT',
    path: '/api/v1/carddav/account',
    query: {},
    body: {
      connection: 'default',
      base_url: 'https://carddav.example.test/',
      username: 'synthetic-user',
      enabled: true,
      schedule: '0 2 * * *'
    },
    passwordMatched: true
  }]);
  expect(JSON.stringify(fixture.requests)).not.toContain(fixture.password);

  await expect(page.getByLabel('CardDAV status summary')).toContainText('Configured');
  await expect(page.getByLabel('CardDAV status summary')).toContainText('Runtime available');
  await expect(page.getByText('Scheduled sync enabled')).toBeVisible();

  const publishHere = page.getByRole('checkbox', { name: 'Publish here for Synthetic publishing' });
  await publishHere.focus();
  await page.keyboard.press('Space');
  await expect(publishHere).toBeChecked();
  await expect(page.getByRole('checkbox', { name: 'Sync contacts for Synthetic publishing' })).toBeChecked();

  const applyRoles = page.getByRole('button', { name: 'Apply roles for Synthetic publishing' });
  await applyRoles.focus();
  await page.keyboard.press('Enter');
  await expect(page.getByRole('alert')).toContainText('Current books were refreshed; review and apply again.');
  expect(fixture.requests.filter(({ path }) => path === '/api/v1/carddav/books/6')).toEqual([{
    method: 'PATCH',
    path: '/api/v1/carddav/books/6',
    query: {},
    body: { subscribed: true, lookup_source: false, write_target: true }
  }]);

  await applyRoles.focus();
  await page.keyboard.press('Enter');
  await expect(page.getByText('Address-book roles saved. All books were refreshed.')).toBeVisible();
  expect(fixture.requests.filter(({ path }) => path === '/api/v1/carddav/books/6')).toHaveLength(2);
  expect(fixture.requests.filter(({ path }) => path === '/api/v1/carddav/books/6')[1]?.body).toEqual({
    subscribed: true,
    lookup_source: false,
    write_target: true
  });

  const sync = page.getByRole('button', { name: 'Sync now' });
  await sync.focus();
  await page.keyboard.press('Enter');
  const activeSync = page.getByLabel('Active CardDAV sync');
  await expect(activeSync).toContainText('1 updated');
  await expect(activeSync).toContainText('2 updated');
  await expect(page.getByLabel('Latest CardDAV sync')).toContainText('Succeeded');
  expect(fixture.requests.filter(({ path }) => path === '/api/v1/carddav/sync')).toEqual([{
    method: 'POST', path: '/api/v1/carddav/sync', query: {}, body: { full: false, connection: 'default' }
  }]);

  const loadMore = page.getByRole('button', { name: 'Load more history' });
  await loadMore.focus();
  await page.keyboard.press('Enter');
  await expect(page.getByRole('table', { name: 'CardDAV sync history' }).getByRole('row')).toHaveCount(4);
  expect(fixture.requests.filter(({ path, query }) => path === '/api/v1/carddav/runs' && query.before_id === '90'))
    .toEqual([{ method: 'GET', path: '/api/v1/carddav/runs', query: { connection: 'default', limit: '25', before_id: '90' } }]);

  const conflictRow = page.getByRole('button', { name: 'Review conflict 41 in Synthetic contacts' });
  await conflictRow.focus();
  await page.keyboard.press('Enter');

  await submitConflictChoice(page, 'Use msgvault version', 'Restore in address book');
  await expect(page.getByRole('alert')).toContainText('The latest versions are shown; choose again.');
  const refreshedChoice = page.getByRole('button', { name: 'Use msgvault version' }).first();
  await expect(refreshedChoice).toBeFocused();
  await expect(refreshedChoice).toBeEnabled();
  expect(fixture.requests.filter(({ path }) => path === '/api/v1/carddav/conflicts/41/resolve')).toEqual([{
    method: 'POST',
    path: '/api/v1/carddav/conflicts/41/resolve',
    query: {},
    body: { choice: 'keep_local' }
  }]);

  await submitConflictChoice(page, 'Use msgvault version', 'Restore in address book');
  await expect(conflictRow).toHaveCount(0);
  await expect(page.getByRole('heading', { name: 'Unresolved conflicts' })).toBeFocused();
  expect(fixture.requests.filter(({ path }) => path === '/api/v1/carddav/conflicts/41/resolve')).toHaveLength(2);
  const requestLedger = JSON.stringify(fixture.requests);
  for (const marker of CARD_DAV_FORBIDDEN_MARKERS) expect(requestLedger).not.toContain(marker);
  await assertCardDAVForbiddenMarkersAbsent(page);
});

test('keyboard conflict resolution submits once and returns focus to the queue', async ({ page }) => {
  const fixture = await installCardDAV(page, { configured: true, staleConflictOnce: false });
  const release = fixture.holdNextConflictResolution();
  await openCardDAVSettings(page);

  const conflictRow = page.getByRole('button', { name: 'Review conflict 41 in Synthetic contacts' });
  await conflictRow.focus();
  await page.keyboard.press('Enter');
  const choice = page.getByRole('button', { name: 'Use address book version' }).first();
  await choice.focus();
  await page.keyboard.press('Enter');
  const dialog = page.getByRole('dialog', { name: 'Keep contact deleted' });
  const submit = dialog.getByRole('button', { name: 'Keep contact deleted' });
  await submit.focus();
  await page.keyboard.press('Enter');
  await expect.poll(() => mutationCount(fixture.requests, '/api/v1/carddav/conflicts/41/resolve')).toBe(1);

  release();
  await expect(dialog).toHaveCount(0);
  await expect(conflictRow).toHaveCount(0);
  await expect(page.getByRole('heading', { name: 'Unresolved conflicts' })).toBeFocused();
});

test('keyboard publication ambiguity locks mutation, retries GET only, and repeats a keyed handoff', async ({ page }) => {
  test.slow();
  await installDirectoryPerson42(page);
  const fixture = await installCardDAV(page, { configured: true });
  await page.goto(`/?explore=${encodeURIComponent(JSON.stringify({
    workspace: 'directory', directoryPersonID: 42
  }))}`);

  await page.getByRole('button', { name: 'More actions', exact: true }).click();
  await page.getByRole('menuitem', { name: 'Publish to address book…', exact: true }).click();
  const publish = page.getByRole('switch', { name: 'Publish person to CardDAV' });
  await expect(publish).toBeVisible();
  await expect(page.getByText(/^Attributes:/)).toHaveCount(0);
  await publish.focus();
  await page.keyboard.press('Space');
  const unpublish = page.getByRole('switch', { name: 'Remove person from CardDAV' });
  await expect(unpublish).toBeFocused();
  await expect(page.getByRole('status', { name: 'Operation status' }))
    .toContainText('Published this person to CardDAV in Synthetic contacts.');
  expect(mutationCount(fixture.requests, '/api/v1/carddav/publications/42', 'POST')).toBe(1);

  fixture.failNextPublicationRead();
  await page.keyboard.press('Space');
  const publicationRegion = page.getByRole('region', { name: 'CardDAV publication' });
  await expect(publicationRegion.getByRole('alert'))
    .toContainText('Current CardDAV publication state is unknown.');
  await expect(unpublish).toHaveCount(0);
  await expect(publicationRegion.getByRole('switch')).toHaveCount(0);
  expect(mutationCount(fixture.requests, '/api/v1/carddav/publications/42', 'DELETE')).toBe(1);
  const readsBeforeRetry = mutationCount(fixture.requests, '/api/v1/carddav/publications/42', 'GET');

  const retry = page.getByRole('button', { name: 'Retry CardDAV publication state' });
  await retry.focus();
  await page.keyboard.press('Enter');
  const handoff = page.getByRole('button', { name: 'Review CardDAV conflict 42' });
  await expect(handoff).toBeVisible();
  expect(mutationCount(fixture.requests, '/api/v1/carddav/publications/42', 'GET')).toBe(readsBeforeRetry + 1);
  expect(mutationCount(fixture.requests, '/api/v1/carddav/publications/42', 'DELETE')).toBe(1);

  await handoff.focus();
  await page.keyboard.press('Enter');
  await expect(page.getByRole('heading', { name: 'Conflict comparison' })).toBeFocused();
  await expect(page.getByText('Resolved using the msgvault version.')).toBeVisible();
  expect(mutationCount(fixture.requests, '/api/v1/carddav/conflicts/42', 'GET')).toBe(1);
  await expect(page.getByRole('dialog')).toHaveCount(0);

  await page.goBack();
  await expect(page.getByRole('heading', { name: 'Archive Person' })).toBeVisible();
  await page.getByRole('button', { name: 'More actions', exact: true }).click();
  await page.getByRole('menuitem', { name: 'Publish to address book…', exact: true }).click();
  const repeatedHandoff = page.getByRole('button', { name: 'Review CardDAV conflict 42' });
  await repeatedHandoff.focus();
  await page.keyboard.press('Enter');
  await expect(page.getByRole('heading', { name: 'Conflict comparison' })).toBeFocused();
  expect(mutationCount(fixture.requests, '/api/v1/carddav/conflicts/42', 'GET')).toBe(2);
  await assertCardDAVForbiddenMarkersAbsent(page);
});

test('binding conflict list stays with its sentence and separates wrapped items', async ({ page }) => {
  await installCardDAV(page, { configured: true });
  await page.route('**/api/v1/carddav/sync', (route) => route.fulfill({ json: {
    books: 1, created: 0, updated: 0, removed: 0, binding_conflicts: 2
  } }));
  await page.route('**/api/v1/carddav/participant-bindings', (route) => route.fulfill({ json: {
    cards_scanned: 4, participants_bound: 0, participants_unbound: 0, conflicts: 2,
    conflict_details: [
      { participant_id: 11, person_ids: [3, 5], reason: 'shared_address' },
      { participant_id: 14, person_ids: [2, 4], reason: 'existing_person' }
    ]
  } }));
  await openCardDAVSettings(page);
  await page.getByRole('button', { name: 'Sync now' }).click();
  const sentence = page.getByText('2 CardDAV binding conflicts archive‑wide as of the last manual sync.', { exact: true });
  await expect(sentence).toBeVisible();
  await page.getByRole('button', { name: 'Show conflicts' }).click();
  const list = page.getByRole('list', { name: 'CardDAV binding conflicts' });
  await expect(list).toBeVisible();
  const box = async (locator: ReturnType<Page['locator']>) => (await locator.boundingBox())!;
  const sentenceBox = await box(sentence);
  const listBox = await box(list);
  const nextBox = await box(page.getByText('Manual sync connection:', { exact: false }));
  // The list reads as part of its sentence: closer to it than to the next row, and in its color.
  expect(listBox.y - (sentenceBox.y + sentenceBox.height)).toBeLessThan(nextBox.y - (listBox.y + listBox.height));
  const color = (locator: ReturnType<Page['locator']>) => locator.evaluate((element) => getComputedStyle(element).color);
  expect(await color(list)).toBe(await color(sentence));

  await page.setViewportSize({ width: 390, height: 844 });
  const items = list.getByRole('listitem');
  const first = await box(items.nth(0));
  const second = await box(items.nth(1));
  const metrics = await items.nth(0).evaluate((element) => {
    const style = getComputedStyle(element);
    return { lineHeight: parseFloat(style.lineHeight), fontSize: parseFloat(style.fontSize) };
  });
  expect(first.height).toBeGreaterThan(metrics.lineHeight * 1.5);
  // Space between wrapped items exceeds the space between lines inside one item.
  expect(second.y - (first.y + first.height)).toBeGreaterThanOrEqual(metrics.lineHeight - metrics.fontSize);
});

test('card review covers the publish pop-up it opens from', async ({ page }) => {
  await installDirectoryPerson42(page);
  await installCardDAV(page, { configured: true });
  await page.route('**/api/v1/carddav/publications/42', (route) => route.request().method() === 'POST'
    ? route.fulfill({ status: 409, json: { error: 'carddav_inference_review_required', message: 'Synthetic review required.' } })
    : route.fallback());
  await page.route('**/api/v1/carddav/publications/42/preview', (route) => route.fulfill({ json: {
    person_id: 42, kind: 'pending', approval_token: 'synthetic-token', address_book: { id: 6, name: 'Synthetic contacts' },
    vcard: 'BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Archive Person\r\nEND:VCARD\r\n'
  } }));

  for (const viewport of [{ width: 1280, height: 900 }, { width: 390, height: 844 }]) {
    await page.setViewportSize(viewport);
    await page.goto(`/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'directory', directoryPersonID: 42 }))}`);
    await page.getByRole('button', { name: 'More actions', exact: true }).click();
    await page.getByRole('menuitem', { name: 'Publish to address book…', exact: true }).click();
    await page.getByRole('switch', { name: 'Publish person to CardDAV' }).click();
    const review = await page.getByRole('dialog', { name: 'Review changes' }).boundingBox();
    const popUp = await page.getByRole('dialog', { name: 'Publish to address book' }).boundingBox();
    if (!review || !popUp) throw new Error('both dialogs should render');
    expect(review.y, `${viewport.width}px: review top`).toBeLessThanOrEqual(popUp.y);
    expect(review.y + review.height, `${viewport.width}px: review bottom`).toBeGreaterThanOrEqual(popUp.y + popUp.height);
  }
});

async function installDirectoryPerson42(page: Page): Promise<void> {
  const T = '2026-08-28T12:00:00Z';
  const person = {
    id: 42, revision: 1, display_name: 'Archive Person',
    participant_ids: [12], vcard_uid: 'urn:uuid:archive-person',
    created_at: T, updated_at: T,
  };
  await page.route('**/api/v1/explore*', (route) => route.fulfill({ json: { explore: null } }));
  await page.route('**/api/v1/sources/status', (route) => route.fulfill({ json: { sources: [] } }));
  await page.route('**/api/v1/people/directory*', (route) => route.fulfill({ json: { people: [
    { id: 42, revision: 1, display_name: 'Archive Person', primary_channel: 'email', contact_state: 'active', categories: [], organizations: [] },
  ] } }));
  await page.route('**/api/v1/people/42', (route) => route.fulfill({ json: person }));
  await page.route('**/api/v1/people/42/profile', (route) => route.fulfill({ json: {
    person, names: [{ person_id: 42, name_kind: 'preferred', original_value: 'Archive Person', formatted: 'Archive Person', is_derived: false, envelope: { id: 1, sensitive: false, source: 'synthetic', created_at: T } }],
    contact_points: [], addresses: [], dates: [], categories: [], media: [],
  } }));
  await page.route('**/api/v1/people/42/tracking', (route) => route.fulfill({ json: { person_id: 42, tracked: false, tracked_at: null } }));
  await page.route('**/api/v1/people/42/contact-state', (route) => route.fulfill({ json: { person_id: 42, cadence_status: 'ok', computed_at: T, interaction_count: 0, stale: false, last_contact_at: null } }));
  await page.route('**/api/v1/people/42/attributes*', (route) => route.fulfill({ json: { person_id: 42, attributes: [] } }));
  await page.route('**/api/v1/people/42/employments', (route) => route.fulfill({ json: { employments: [] } }));
  await page.route('**/api/v1/people/42/relationships', (route) => route.fulfill({ json: { relationships: [] } }));
  await page.route('**/api/v1/people/42/merges*', (route) => route.fulfill({ json: { merges: [], limit: 100, offset: 0 } }));
  await page.route('**/api/v1/people/42/network*', (route) => route.fulfill({ json: { root_person_id: 42, depth: 1, truncated: false, nodes: [], edges: [] } }));
  await page.route('**/api/v1/people/42/days*', (route) => route.fulfill({ json: { person_id: 42, days: [], total_count: 0 } }));
  await page.route('**/api/v1/people/42/files/search', (route) => route.fulfill({ json: { files: [], total_count: 0, cache_revision: '', search_provenance: {} } }));
  await page.route('**/api/v1/participants/12', (route) => route.fulfill({ json: {
    id: 12, display_label: 'Archive Person', display_name: 'Archive Person', partial_label: false,
    identifiers: [], activity_count: 0, file_count: 0, source_counts: [],
    first_at: null, last_at: null, cache_revision: '',
  } }));
  await page.route('**/api/v1/relationship-types', (route) => route.fulfill({ json: { relationship_types: [] } }));
}

async function openCardDAVSettings(page: Page): Promise<void> {
  await page.goto(`/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'settings' }))}`);
  const category = page.getByRole('button', { name: 'Contacts', exact: true });
  await category.focus();
  await page.keyboard.press('Enter');
  await expect(page.getByRole('heading', { name: 'Contacts', exact: true })).toBeVisible();
}

function mutationCount(
  requests: Array<{ method: string; path: string }>,
  path: string,
  method = 'POST'
): number {
  return requests.filter((request) => request.path === path && request.method === method).length;
}

async function submitConflictChoice(page: Page, label: string, confirmationLabel: string): Promise<void> {
  const choice = page.getByRole('button', { name: label }).first();
  await choice.focus();
  await page.keyboard.press('Enter');
  const dialog = page.getByRole('dialog', { name: confirmationLabel });
  await expect(dialog).toBeVisible();
  const submit = dialog.getByRole('button', { name: confirmationLabel });
  await submit.focus();
  await page.keyboard.press('Enter');
  await expect(dialog).toHaveCount(0);
}
