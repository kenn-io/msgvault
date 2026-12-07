import { expect, test } from '@playwright/test';
import { person } from '../src/lib/directory/person-fixtures.test-support';
import { emptyProfile } from '../src/lib/directory/profile-fixtures.test-support';
import { installDirectoryReviewArchive } from './e2e/fixtures/mixed-archive';

test.use({ viewport: { width: 390, height: 844 }, hasTouch: true, colorScheme: 'dark' });

test('shows contact actions on a phone and lets the user choose a number', async ({ page }) => {
  await installDirectoryReviewArchive(page);
  const profile = emptyProfile({ ...person(7, 4, [701, 702], 'Synthetic One'), created_at: '2026-01-01T00:00:00Z', updated_at: '2026-01-02T00:00:00Z' });
  const envelope = { id: 1, ordinal: 0, source: 'user', created_at: '2026-01-01T00:00:00Z', updated_at: '2026-01-02T00:00:00Z', vcard: {} };
  profile.contact_points = [
    { person_id: 7, address_kind: 'phone', original_value: '555 010 2030', identity_key: 'phone-1', normalized_value: '5550102030', normalization: 'phone', normalization_version: 1, envelope },
    { person_id: 7, address_kind: 'phone', original_value: '555 010 2040', identity_key: 'phone-2', normalized_value: '5550102040', normalization: 'phone', normalization_version: 1, envelope: { ...envelope, id: 2 } },
    { person_id: 7, address_kind: 'email', original_value: 'one@example.com', identity_key: 'email-1', normalized_value: 'one@example.com', normalization: 'email', normalization_version: 1, envelope: { ...envelope, id: 3 } }
  ];
  await page.route('**/api/v1/people/7/profile', route => route.fulfill({ headers: { ETag: '"person-7-r4"' }, json: profile }));
  const errors: string[] = [];
  page.on('pageerror', error => errors.push(error.message));
  await page.goto('/?explore=' + encodeURIComponent(JSON.stringify({ workspace: 'relationships', directoryPersonID: 7 })));
  const group = page.getByRole('group', { name: 'Quick actions' });
  await expect(group).toBeVisible();
  const buttons = group.getByRole('button');
  await expect(buttons).toHaveCount(3);
  const sizes = await buttons.evaluateAll(elements => elements.map(element => ({ width: element.getBoundingClientRect().width, height: element.getBoundingClientRect().height })));
  expect(sizes.every(size => size.height >= 44 && Math.abs(size.width - sizes[0].width) < 1)).toBe(true);
  await group.getByRole('button', { name: 'Call Synthetic One, choose a number' }).click();
  await expect(page.getByRole('menuitem', { name: '555 010 2040' })).toBeVisible();
  expect(errors).toEqual([]);
});
