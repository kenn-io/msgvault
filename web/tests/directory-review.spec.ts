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
      const center = (box: DOMRect) => box.top + box.height / 2;
      return { chip: center(element.querySelector('.kit-copy-value__value')!.getBoundingClientRect()), actions: [...element.querySelectorAll('.actions button')].map(button => center(button.getBoundingClientRect())) };
    });
    expect(positions.actions).toHaveLength(1);
    for (const center of positions.actions) expect(Math.abs(center - positions.chip)).toBeLessThanOrEqual(2);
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
  const visible = 'visible.linked@example.com';
  await page.route(/\/api\/v1\/participants\/(?:701|702)$/, route => route.fulfill({ json: {
    id: 701, display_label: 'Synthetic One', partial_label: false,
    profile: person(7, 4, [701, 702], 'Synthetic One'),
    identifiers: [
      { type: 'email', value: visible, participant_id: 702, is_primary: false, provenance: 'participant_identifiers' },
      { type: 'email', value: address, display_value: 'Alternate account', participant_id: 702, is_primary: true, provenance: 'participant_identifiers' },
    ],
    cluster: { canonical_id: 701, member_ids: [701, 702], edges: [{ participant_a: 701, participant_b: 702 }] },
    activity_count: 3, file_count: 0, source_counts: [], first_at: '2026-01-01T00:00:00Z', last_at: '2026-01-01T00:00:00Z', cache_revision: 'synthetic',
  } }));
  await page.goto('/?explore=' + encodeURIComponent(JSON.stringify({ workspace: 'relationships', directoryPersonID: 7 })));
  await page.getByRole('radio', { name: 'Details', exact: true }).click();
  const group = page.getByRole('group', { name: 'Known addresses' });
  await group.scrollIntoViewIfNeeded();
  await expect(group.getByRole('button', { name: `Copy ${visible}` })).toBeInViewport();
  await expect(group.getByText(address, { exact: true })).toHaveCount(0);
  const identity = group.getByRole('group', { name: 'Identity Alternate account', exact: true });
  const row = identity.locator('xpath=ancestor::div[contains(@class, "detail-row")][1]');
  await identity.locator('summary').click();
  const copy = row.getByRole('button', { name: `Copy ${address}` });
  await expect(copy).toHaveCount(1);
  await expect(copy).toBeInViewport();
  await expect(row.getByRole('button', { name: 'Unlink Alternate account' })).toBeInViewport();
  const geometry = await row.evaluate(element => {
    const value = element.querySelector('.kit-copy-value__value')!;
    const text = value.getBoundingClientRect();
    const title = element.querySelector('.kit-disclosure__title')!.getBoundingClientRect();
    const paragraphs = [...element.querySelectorAll('.kit-disclosure p')].map(item => item.getBoundingClientRect());
    const labelText = document.createRange();
    labelText.selectNodeContents(element.querySelector('.label')!);
    const chevron = element.querySelector('.kit-disclosure__chevron path')!.getBoundingClientRect();
    const content = element.querySelector('.kit-disclosure__content')!.getBoundingClientRect();
    return { left: Math.abs(text.left - title.left), lines: text.height / parseFloat(getComputedStyle(value).lineHeight), right: element.querySelector('.kit-copy-value')!.getBoundingClientRect().right, viewport: window.innerWidth, paragraphs: paragraphs.length, below: paragraphs[0]!.top >= text.bottom,
      gap: getComputedStyle(element.querySelector('.kit-copy-value')!).columnGap,
      labelToChevron: Math.abs(labelText.getBoundingClientRect().left - chevron.left),
      tail: content.bottom - paragraphs[0]!.bottom };
  });
  expect(geometry.gap, 'the copy icon sits 8 from the address').toBe('8px');
  expect(geometry.labelToChevron, 'the stacked label starts at the chevron').toBeLessThanOrEqual(1);
  expect(geometry.tail, 'the open disclosure adds nothing below its metadata').toBe(0);
  expect(geometry.lines, 'the revealed address reads in at most two lines').toBeLessThanOrEqual(2.1);
  expect(geometry.left, 'its text lines up with the title').toBeLessThanOrEqual(1);
  expect(geometry.right).toBeLessThanOrEqual(geometry.viewport);
  expect(geometry.paragraphs, 'its metadata stays together').toBe(1);
  expect(geometry.below, 'under the address').toBe(true);
});

for (const width of [390, 1440]) test(`copy feedback and hover keep short contact rows in place at ${width}`, async ({ page }) => {
  await page.setViewportSize({ width, height: 844 });
  await installDirectoryReviewArchive(page);
  const emails = ['person3@example.com', 'person4@example.com'];
  const profile = emptyProfile({ ...person(7, 4, [701, 702], 'Synthetic One'), created_at: '2026-01-01T00:00:00Z', updated_at: '2026-01-02T00:00:00Z' });
  profile.contact_points = emails.map((email, index) => ({ person_id: 7, identity_key: `synthetic-${index}`, address_kind: 'email' as const, original_value: email, normalized_value: email, normalization: 'email' as const, normalization_version: 1, envelope: { id: 11 + index, ordinal: index, source: 'user', created_at: '2026-01-01T00:00:00Z', updated_at: '2026-01-02T00:00:00Z', vcard: {} } }));
  await page.route('**/api/v1/people/7/profile', route => route.fulfill({ headers: { ETag: '"person-7-r4"' }, json: profile }));
  await page.addInitScript(() => { Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText: async () => {} } }); });
  await page.goto('/?explore=' + encodeURIComponent(JSON.stringify({ workspace: 'relationships', directoryPersonID: 7 })));
  await page.getByRole('radio', { name: 'Details', exact: true }).click();
  const copy = page.getByRole('button', { name: `Copy ${emails[0]}` });
  const row = page.locator('.detail-row').filter({ has: copy });
  const next = page.getByRole('button', { name: `Copy ${emails[1]}` });
  await expect(copy).toBeVisible();
  const layout = async () => ({
    lines: await copy.locator('.kit-copy-value__value').evaluate(element => Math.round(element.getBoundingClientRect().height / parseFloat(getComputedStyle(element).lineHeight))),
    chip: (await copy.boundingBox())!.width,
    edit: (await row.getByText('Edit', { exact: true }).boundingBox())!,
    next: (await next.boundingBox())!.y,
  });
  await page.mouse.move(0, 0);
  const resting = await layout();
  await copy.hover();
  expect(await layout(), 'hover leaves the row in place').toEqual(resting);
  await copy.click();
  await expect(copy).toContainText('Copied');
  expect(await layout(), '"Copied" leaves the row in place').toEqual(resting);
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
  await copy.click();
  await expect.poll(() => page.evaluate(() => (window as Window & { copied?: string }).copied)).toBe(email);
  const feedback = copy.getByText('Copied', { exact: true });
  await expect(feedback).toBeVisible();
  const lines = await feedback.evaluate(element => element.getBoundingClientRect().height / parseFloat(getComputedStyle(element).lineHeight));
  expect(lines, '"Copied" stays on one line').toBeLessThan(1.5);
  expect((await copy.boundingBox())!.x + (await copy.boundingBox())!.width).toBeLessThanOrEqual(390);
  const cue = (await row.getByText('Edit', { exact: true }).boundingBox())!;
  expect(cue.y, 'Edit wraps below the long address').toBeGreaterThanOrEqual((await copy.boundingBox())!.y + (await copy.boundingBox())!.height);
  expect(Math.abs(cue.x - (await row.locator('.kit-copy-value__value').boundingBox())!.x), 'a wrapped Edit lines up with the value').toBeLessThanOrEqual(2);
  await page.setViewportSize({ width: 1440, height: 900 });
  const wideCue = (await row.getByText('Edit', { exact: true }).boundingBox())!;
  const wideChip = (await copy.boundingBox())!;
  expect(wideCue.x - (wideChip.x + wideChip.width), 'Edit sits apart from the copy control').toBeGreaterThanOrEqual(4);
  await page.mouse.click(wideCue.x + wideCue.width / 2, wideCue.y + wideCue.height / 2);
  await expect(page.getByRole('button', { name: 'Save contact point' })).toBeVisible();
});
