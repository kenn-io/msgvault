import { person } from '../src/lib/directory/person-fixtures.test-support';
import { emptyProfile } from '../src/lib/directory/profile-fixtures.test-support';
import { expect, test } from '@playwright/test';
import type { PersonContactPoint } from '../src/lib/api/generated/models';
import { installDirectoryReviewArchive, installMixedArchive } from './e2e/fixtures/mixed-archive';
const peopleURL = '/?explore=' + encodeURIComponent(JSON.stringify({ workspace: 'relationships' }));

test('Person Details aligns desktop and phone content and uses shared phone editor sizes', async ({ page }) => {
  await installDirectoryReviewArchive(page);
  const profile = emptyProfile({ ...person(7, 4, [701, 702], 'Synthetic One'), created_at: '2026-01-01T00:00:00Z', updated_at: '2026-01-02T00:00:00Z' });
  profile.names = [{ person_id: 7, name_kind: 'preferred', original_value: 'Synthetic One', formatted: 'Synthetic One', is_derived: false, envelope: { id: 1, ordinal: 0, source: 'user', created_at: '2026-01-01T00:00:00Z', updated_at: '2026-01-02T00:00:00Z', vcard: {} } }];
  await page.route('**/api/v1/people/7/profile', route => route.fulfill({ headers: { ETag: '"person-7-r4"' }, json: profile }));
  await page.setViewportSize({ width: 1440, height: 900 });
  await page.goto('/?explore=' + encodeURIComponent(JSON.stringify({ workspace: 'relationships', directoryPersonID: 7 })));
  await page.getByRole('radio', { name: 'Details', exact: true }).click();
  const geometry = await page.evaluate(() => {
    const box = (element: Element | null) => element!.getBoundingClientRect();
    const person = document.querySelector('section.person-page')!;
    const pane = person.querySelector<HTMLElement>('[data-scroll-pane]')!;
    const style = getComputedStyle(pane);
    const content = box(pane.firstElementChild);
    return {
      overlay: pane.hasAttribute('data-kit-overlay-scroll-viewport'),
      gutter: pane.offsetWidth - pane.clientWidth, left: content.left - box(pane).left, right: box(pane).right - content.right,
      padding: [style.paddingTop, style.paddingBottom],
    };
  });
  expect(geometry.overlay, 'the Details pane uses overlay scrollbars').toBe(true);
  expect(geometry.gutter, 'the Details pane takes no scrollbar gutter').toBe(0);
  expect(geometry.padding, 'Details has 16 above its sections and 32 after them').toEqual(['16px', '32px']);
  expect(geometry.left, 'content is inset 16 at the left').toBe(16);
  expect(geometry.right, 'and 16 at the right').toBe(16);

  await page.setViewportSize({ width: 390, height: 844 });
  // The shell switches to its phone layout a frame after the resize, so wait for the pane to fit before measuring.
  await expect.poll(() => page.evaluate(() => {
    const pane = document.querySelector('section.person-page [data-scroll-pane]')!;
    return pane.scrollWidth - pane.clientWidth;
  }), { message: 'nothing is wider than the pane' }).toBe(0);
  const phone = await page.evaluate(() => {
    const person = document.querySelector('section.person-page')!;
    const row = person.querySelector('.fields .detail-row:has(.actions)')!;
    const label = row.querySelector('.label')!.getBoundingClientRect(), value = row.querySelector('.value')!.getBoundingClientRect();
    return { label: label.width, sameLine: Math.abs(label.top - value.top), right: person.getBoundingClientRect().right - row.getBoundingClientRect().right };
  });
  expect(phone.label, 'the label column is 120 on a phone').toBe(120);
  expect(phone.sameLine, 'the value stays beside its label').toBeLessThanOrEqual(2);
  expect(phone.right, 'the phone keeps its 8px right gutter while the whole person pane scrolls').toBe(8);

  await page.getByRole('button', { name: 'Add phone', exact: true }).click();
  const form = page.getByRole('form', { name: 'Edit contact points' });
  for (const field of [form.locator('.kit-text-input').first(), form.locator('select')]) {
    expect(await field.evaluate(element => ({ height: element.getBoundingClientRect().height, font: getComputedStyle(element).fontSize }))).toEqual({ height: 32, font: '16px' });
  }
  await form.getByRole('button', { name: 'Cancel', exact: true }).click();
  const personPage = page.getByRole('group', { name: 'Person page', exact: true });
  await page.mouse.move(200, 700);
  await page.mouse.wheel(0, 500);
  await expect.poll(() => personPage.evaluate(element => element.querySelector('header')!.getBoundingClientRect().bottom - element.getBoundingClientRect().top), { message: 'the person header scrolls out of the phone Details viewport' }).toBeLessThanOrEqual(0);
});

test('People Filter restores History on reload and To review on Back', async ({ page }) => {
  await installDirectoryReviewArchive(page);
  await page.goto(peopleURL);
  await page.getByRole('button', { name: 'Filter', exact: true }).click();
  await page.getByText('Possible duplicates', { exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Possible duplicates' })).toBeVisible();
  await page.getByRole('radio', { name: 'History', exact: true }).click();
  await expect(page.getByText('Nothing decided yet')).toBeVisible();
  await page.reload();
  await expect(page.getByRole('radio', { name: 'History', exact: true })).toBeChecked();
  await page.goBack();
  await expect(page.getByRole('radio', { name: 'To review', exact: true })).toBeChecked();
  await page.getByRole('radio', { name: 'History', exact: true }).click();
  await page.getByRole('button', { name: 'Back to People' }).click();
  await page.getByRole('button', { name: 'Filter', exact: true }).click();
  await page.getByText('Possible duplicates', { exact: true }).click();
  await expect(page.getByRole('radio', { name: 'To review', exact: true })).toBeChecked();
});

async function openHistoryForLayout(page: import('@playwright/test').Page, width: number) {
  await installDirectoryReviewArchive(page);
  const errors: string[] = [];
  page.on('pageerror', error => errors.push(error.message));
  const profile = { id: 7, name: 'Synthetic One' };
  const envelope = (id: number) => ({ id, ordinal: 0, source: 'user', actor: 'user', confidence: 1, active_from: '2026-01-01T00:00:00Z', created_at: '2026-01-01T00:00:00Z', updated_at: '2026-01-01T00:00:00Z', vcard: {} });
  const earlierName = 'SyntheticEarlierName'.repeat(12);
  await page.setViewportSize({ width, height: 900 });
  await page.route(`**/api/v1/people/${profile.id}/profile/history`, route => route.fulfill({ json: {
    person: { id: profile.id, revision: 4, display_name: profile.name, participant_ids: [], vcard_uid: `synthetic-${profile.id}`, created_at: '2026-01-01T00:00:00Z', updated_at: '2026-07-01T00:00:00Z' },
    names: width === 1440 ? [{ person_id: profile.id, name_kind: 'formatted', formatted: profile.name, original_value: profile.name, is_derived: false, envelope: envelope(71) }] : [{ person_id: profile.id, name_kind: 'formatted', formatted: earlierName, original_value: earlierName, is_derived: false, envelope: { ...envelope(71), active_until: '2026-06-01T00:00:00Z', superseded_at: '2026-06-02T00:00:00Z' } }],
    contact_points: width === 1440 ? [{ identity_key: '["email","","","one@example.org"]', person_id: profile.id, address_kind: 'email', original_value: 'one@example.org', normalized_value: 'one@example.org', normalization: 'email', normalization_version: 1, envelope: envelope(72) } satisfies PersonContactPoint] : [],
    addresses: [], dates: [], categories: [], media: [], observations: [],
  } }));
  await page.goto('/?explore=' + encodeURIComponent(JSON.stringify({ workspace: 'relationships', directoryPersonID: 7 })));
  await page.getByRole('button', { name: 'More actions', exact: true }).click();
  await page.getByRole('menuitem', { name: 'History', exact: true }).click();
  const dialog = page.getByRole('dialog', { name: 'History', exact: true });
  return { dialog, errors, profile, earlierName };
}

test('History follows the Layout scale', async ({ page }) => {
  const { dialog, errors, profile } = await openHistoryForLayout(page, 1440);
  const names = dialog.getByRole('heading', { name: 'Names', exact: true });
  const email = dialog.getByRole('heading', { name: 'Email and phone', exact: true });
  await expect(email).toBeVisible();
  const rect = (locator: import('@playwright/test').Locator) => locator.evaluate(el => { const r = el.getBoundingClientRect(); return { top: r.top, bottom: r.bottom, height: r.height }; });
  const nameHeading = await rect(names);
  const nameRow = await rect(dialog.locator('.detail-row', { hasText: profile.name }));
  const emailHeading = await rect(email);
  expect.soft(nameRow.top - nameHeading.bottom, 'heading to rows').toBe(8);
  expect.soft(nameRow.height, 'two-line row').toBe(54);
  expect.soft(emailHeading.top - nameRow.bottom, 'between groups').toBe(24);
  expect(errors).toEqual([]);
});

test('History fits a phone', async ({ page }) => {
  const { dialog, errors, earlierName } = await openHistoryForLayout(page, 390);
  await dialog.getByText('1 earlier value', { exact: true }).click();
  await expect(dialog.getByText(earlierName)).toBeVisible();
  expect(await dialog.locator('.profile-history').evaluate(element => element.scrollWidth <= element.clientWidth)).toBe(true);
  expect(errors).toEqual([]);
});

test('address actions align with the first text line while details opens', async ({ page }) => {
  await installMixedArchive(page);
  await page.route('**/api/v1/participants/12', route => route.fulfill({ json: {
    id: 12, display_label: 'Archive Person', partial_label: false, identifiers: [
      { type: 'email', value: 'linked@example.com', participant_id: 34, is_primary: true, provenance: 'participant_identifiers' }
    ], activity_count: 3, file_count: 1, source_counts: [], cache_revision: 'synthetic',
    cluster: { canonical_id: 12, member_ids: [12, 34], edges: [{ participant_a: 12, participant_b: 34 }] }
  } }));
  await page.goto('/?explore=' + encodeURIComponent(JSON.stringify({ workspace: 'relationships', relationshipTarget: 'cluster:12' })));
  await page.getByRole('radio', { name: 'Details', exact: true }).click();
  const identity = page.getByRole('group', { name: 'Identity linked@example.com', exact: true });
  const row = identity.locator('..').locator('..');
  const summary = identity.locator('summary');
  for (const expanded of [false, true]) {
    if (expanded) await summary.click();
    const positions = await row.evaluate(element => {
      const text = document.createRange(); text.selectNodeContents(element.querySelector('summary')!);
      const bounds = text.getBoundingClientRect();
      return { text: bounds.top + bounds.height / 2, actions: [...element.querySelectorAll('button')].map(button => { const box = button.getBoundingClientRect(); return box.top + box.height / 2; }) };
    });
    expect(positions.actions).toHaveLength(2);
    for (const center of positions.actions) expect(Math.abs(center - positions.text)).toBeLessThanOrEqual(2);
  }
});

for (const width of [1440, 390]) {
  test(`first source choices align with their heading at ${width}`, async ({ page }) => {
    await installDirectoryReviewArchive(page);
    await page.route('**/api/v1/sources/status', route => route.fulfill({ json: { sources: [] } }));
    await page.route('**/api/v1/carddav/connections', route => route.fulfill({ json: { connections: [] } }));
    await page.setViewportSize({ width, height: 1000 });
    await page.goto('/?workspace=sources');
    const heading = page.getByRole('heading', { name: 'Add your first source', exact: true });
    await expect(heading).toBeVisible();
    const label = page.getByRole('button', { name: /^Gmail Includes/ }).getByText('Gmail', { exact: true });
    const titleBounds = await heading.boundingBox();
    const labelBounds = await label.boundingBox();
    expect(Math.abs(labelBounds!.x - titleBounds!.x)).toBeLessThanOrEqual(1);
  });
}

test('linked addresses keep long values and unlink controls visible on a phone', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await installDirectoryReviewArchive(page);
  const address = 'long.linked.contact.address.for.display@example.com';
  await page.route(/\/api\/v1\/participants\/(?:701|702)$/, route => route.fulfill({ json: {
    id: 701, display_label: 'Synthetic One', partial_label: false,
    profile: person(7, 4, [701, 702], 'Synthetic One'),
    identifiers: [
      { type: 'email', value: address, participant_id: 702, is_primary: true, provenance: 'participant_identifiers' },
      { type: 'email', value: 'hidden.address@example.com', display_value: 'Alternate account', participant_id: 701, is_primary: false, provenance: 'participant_identifiers' },
    ],
    cluster: { canonical_id: 701, member_ids: [701, 702], edges: [{ participant_a: 701, participant_b: 702 }] },
    activity_count: 3, file_count: 0, source_counts: [], first_at: '2026-01-01T00:00:00Z', last_at: '2026-01-01T00:00:00Z', cache_revision: 'synthetic',
  } }));
  await page.goto('/?explore=' + encodeURIComponent(JSON.stringify({ workspace: 'relationships', directoryPersonID: 7 })));
  await page.getByRole('radio', { name: 'Details', exact: true }).click();
  const group = page.getByRole('group', { name: 'Known addresses' });
  await group.scrollIntoViewIfNeeded();
  const copy = group.getByRole('button', { name: `Copy ${address}` });
  const unlink = group.getByRole('button', { name: `Unlink ${address}` });
  await expect(copy).toBeInViewport();
  await expect(unlink).toBeInViewport();
  const geometry = await copy.evaluate(element => {
    const value = element.querySelector('.kit-copy-value__value')!;
    const text = value.getBoundingClientRect(), button = element.getBoundingClientRect();
    return { textRight: text.right, buttonRight: button.right, textHeight: text.height, lineHeight: parseFloat(getComputedStyle(value).lineHeight), viewport: window.innerWidth };
  });
  expect(geometry.buttonRight).toBeLessThanOrEqual(geometry.viewport);
  expect(geometry.textRight).toBeLessThanOrEqual(geometry.buttonRight);
  expect(geometry.textHeight).toBeGreaterThan(geometry.lineHeight);
  const alignment = await group.evaluate(element => {
    const text = element.querySelector('.kit-copy-value__value')!.getBoundingClientRect();
    const summary = Array.from(element.querySelectorAll('summary')).find(item => item.textContent?.includes('Alternate account'))!;
    const chevron = summary.querySelector('.kit-disclosure__chevron')!.getBoundingClientRect();
    return Math.abs(text.left - chevron.right - parseFloat(getComputedStyle(summary).gap));
  });
  expect(alignment).toBeLessThanOrEqual(1);
  await expect(group.getByText('hidden.address@example.com', { exact: true })).toHaveCount(0);
});

test('copy feedback keeps a long contact row stable on a phone', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await installDirectoryReviewArchive(page);
  const email = 'long.synthetic.contact.address.for.testing@example.com';
  const profile = emptyProfile({ ...person(7, 4, [701, 702], 'Synthetic One'), created_at: '2026-01-01T00:00:00Z', updated_at: '2026-01-02T00:00:00Z' });
  profile.contact_points = [{ person_id: 7, identity_key: 'synthetic-email', address_kind: 'email', original_value: email, normalized_value: email, normalization: 'email', normalization_version: 1, envelope: { id: 11, ordinal: 0, source: 'user', created_at: '2026-01-01T00:00:00Z', updated_at: '2026-01-02T00:00:00Z', vcard: {} } }];
  await page.route('**/api/v1/people/7/profile', route => route.fulfill({ headers: { ETag: '"person-7-r4"' }, json: profile }));
  await page.addInitScript(() => { Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText: async (text: string) => { (window as Window & { copied?: string }).copied = text; } } }); });
  await page.goto('/?explore=' + encodeURIComponent(JSON.stringify({ workspace: 'relationships', directoryPersonID: 7 })));
  await page.getByRole('radio', { name: 'Details', exact: true }).click();
  const copy = page.getByRole('button', { name: `Copy ${email}` });
  const row = page.locator('.detail-row').filter({ has: copy });
  await expect(copy).toBeVisible();
  await copy.hover();
  const box = (await copy.boundingBox())!;
  const icon = (await copy.locator('.kit-copy-value__icon').boundingBox())!;
  expect(icon.x).toBeGreaterThanOrEqual(box.x);
  expect(icon.x + icon.width).toBeLessThanOrEqual(box.x + box.width);
  expect(icon.y).toBeGreaterThanOrEqual(box.y);
  const before = (await row.boundingBox())!.height;
  await copy.click();
  await expect.poll(() => page.evaluate(() => (window as Window & { copied?: string }).copied)).toBe(email);
  expect((await row.boundingBox())!.height).toBe(before);
  const feedback = (await copy.getByText('Copied', { exact: true }).boundingBox())!;
  expect(feedback.x).toBeGreaterThanOrEqual(box.x);
  expect(feedback.x + feedback.width).toBeLessThanOrEqual(box.x + box.width);
  expect(Math.abs((box.x + box.width - feedback.x - feedback.width) - (box.x + box.width - icon.x - icon.width))).toBeLessThanOrEqual(1);
  expect(feedback.y).toBeGreaterThanOrEqual(box.y);
  expect(feedback.y + feedback.height).toBeLessThanOrEqual(box.y + box.height);
  const cue = (await row.getByText('Edit', { exact: true }).boundingBox())!;
  await page.mouse.click(cue.x + cue.width / 2, cue.y + cue.height / 2);
  await expect(page.getByRole('button', { name: 'Save contact point' })).toBeVisible();
});
