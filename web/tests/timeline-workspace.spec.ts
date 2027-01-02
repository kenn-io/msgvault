import { expect, test, type Locator, type Page } from '@playwright/test';
import { exploreHistoryState } from './explore-state';
import { selectWorkspace } from './kit-ui';
import { installTimeline } from './timeline-fixture';

function timeline(page: Page): Locator {
  return page.getByRole('main', { name: 'Timeline' });
}

async function expectNoHorizontalOverflow(page: Page): Promise<void> {
  const overflow = await timeline(page).evaluate((root) =>
    [root, ...root.querySelectorAll<HTMLElement>('.body, .content, .controls')]
      .map((element) => element.scrollWidth - element.clientWidth));
  expect(Math.max(...overflow)).toBeLessThanOrEqual(0);
}

test.beforeEach(async ({ page }) => {
  await page.clock.setFixedTime(new Date('2026-10-22T15:00:00Z'));
});

test('opens from the sidebar on the latest days and steps between days', async ({ page }) => {
  const { requests } = await installTimeline(page);
  await page.goto('/');
  await selectWorkspace(page, 'Timeline');
  const view = timeline(page);
  await expect(view.getByRole('tab', { name: 'Day' })).toHaveAttribute('aria-selected', 'true');
  for (const name of ['Open loops', 'Upcoming', 'Thursday, Oct 22', 'Wednesday, Oct 21']) {
    await expect(view.getByRole('heading', { name, exact: true })).toBeVisible();
  }
  // Rows read in the archive's time zone, with no references or raw enums.
  const planning = view.getByRole('region', { name: 'Thursday, Oct 22' }).getByRole('listitem').filter({ hasText: 'Planning review' });
  await expect(planning).toContainText('9:00 – 9:30 AM');
  await expect(view).not.toContainText(/msg:|conv:|evt:|inbound|reply_owed/);
  await expect(view.getByText('Hidden text', { exact: true })).toBeVisible();
  await expect(view).not.toContainText('Travel dates');
  // The archive's zone is not this browser's, so the page names it.
  await expect(view.getByText('Times are in Central Time.')).toBeVisible();
  // The date control reflects the window the daemon chose.
  await expect(view.getByRole('button', { name: 'Date' })).toContainText('Oct 22, 2026');

  await view.getByRole('button', { name: 'Previous day' }).click();
  await expect(view.getByRole('button', { name: 'Date' })).toContainText('Oct 20, 2026');
  await expect(view.getByText('No activity', { exact: true })).toHaveCount(1);
  expect(requests.at(-1)!.get('date')).toBe('2026-10-20');

  await view.getByRole('button', { name: 'Next day' }).click();
  await expect(view.getByRole('heading', { name: 'Wednesday, Oct 21', exact: true })).toBeVisible();
  expect(requests.at(-1)!.get('date')).toBe('2026-10-21');

  await view.getByRole('button', { name: 'Date' }).click();
  await page.getByRole('dialog', { name: 'Select date' }).getByRole('gridcell', { name: 'Friday, October 9, 2026' }).click();
  await expect(view.getByRole('heading', { name: 'Friday, Oct 9', exact: true })).toBeVisible();
  expect(requests.at(-1)!.get('date')).toBe('2026-10-09');

  await view.getByRole('button', { name: 'Today' }).click();
  await expect(view.getByRole('heading', { name: 'Open loops', exact: true })).toBeVisible();
  expect(requests.at(-1)!.get('date')).toBeNull();

  // Each step is a history entry.
  await page.goBack();
  await expect(view.getByRole('heading', { name: 'Friday, Oct 9', exact: true })).toBeVisible();
  await expectNoHorizontalOverflow(page);
});

test('finds a person, resolves an ambiguous name, and links to People', async ({ page }) => {
  const { requests } = await installTimeline(page);
  await page.goto('/?workspace=timeline');
  const view = timeline(page);
  await view.getByRole('tab', { name: 'Person' }).click();
  const search = view.getByRole('searchbox', { name: 'Find a person' });
  const people = view.getByRole('region', { name: 'People' });
  await expect(people.getByRole('button')).toHaveCount(3);

  await search.fill('Alex');
  await expect(people.getByRole('button')).toHaveText([/Alex Example/, /Alexis Placeholder/]);
  await search.press('Enter');
  // The typed name matches two people; they replace the list.
  await expect(people.getByText('More than one match')).toBeVisible();
  await expect(people.getByRole('button')).toHaveText([/Alex Example.*alex@example\.test/, /Jordan Sample.*jordan@example\.test/]);
  await people.getByRole('button', { name: /Alex Example/ }).click();

  await expect(view.getByRole('heading', { name: 'Alex Example', level: 2 })).toBeVisible();
  expect(requests.at(-1)!.get('with')).toBe('person:7');
  // The picker gives way to the loaded person.
  await expect(people).toBeHidden();
  await expect(view.getByText('alex@example.test · 42 interactions · Mostly email · Last contact Oct 21 · Overdue since Oct 15')).toBeVisible();
  await expect(view.getByText("Some messages haven't been checked for open loops yet.")).toBeVisible();
  await expect(view.getByText('2 messages could not be read, so a reply in one may have settled a loop listed here.')).toBeVisible();
  await expect(view.getByText("1 recurring calendar event couldn't be expanded, so meetings may be missing.")).toBeVisible();
  await view.getByText('Details', { exact: true }).click();
  await expect(view.getByText('evt:90: recurrence rule is not supported')).toBeVisible();

  const before = requests.length;
  await view.getByRole('button', { name: 'Check more' }).click();
  await expect.poll(() => requests.length).toBe(before + 1);
  expect(requests.at(-1)!.get('with')).toBe('person:7');

  await view.getByRole('heading', { name: 'Alex Example', level: 2 }).getByRole('link').click();
  await expect(page.getByRole('main', { name: 'People' })).toBeVisible();
  expect(await exploreHistoryState(page)).toMatchObject({ workspace: 'relationships', directoryPersonID: 7 });

  await page.goBack();
  await expect(view.getByRole('tab', { name: 'Person' })).toHaveAttribute('aria-selected', 'true');
  await expect(view.getByRole('heading', { name: 'Alex Example', level: 2 })).toBeVisible();
});

test('opens a row in Messages and returns to the same view', async ({ page }) => {
  await installTimeline(page);
  await page.route('**/api/v1/sources/status', (route) => route.fulfill({ json: {
    sources: [{ id: 1, source_type: 'gmail', identifier: 'owner@example.test', message_count: 1 }],
  } }));
  const noteEmail = {
    id: 19, conversation_id: 5, subject: 'Thanks for the notes', message_type: 'email',
    from: 'Alex Example <alex@example.test>', to: ['owner@example.test'],
    sent_at: '2026-10-21T20:10:00Z', body: 'Thanks for sending over the survey notes.', attachments: [],
  };
  await page.route('**/api/v1/messages/19', (route) => route.fulfill({ json: noteEmail }));
  await page.route('**/api/v1/conversations/5**', (route) => route.fulfill({ json: {
    id: 5, anchor_id: 19, has_before: false, has_after: false, total: 1, messages: [noteEmail],
  } }));
  await page.goto('/?workspace=timeline');
  const view = timeline(page);
  await view.getByRole('tab', { name: 'Person' }).click();
  await view.getByRole('region', { name: 'People' }).getByRole('button', { name: /Alex Example/ }).click();
  const row = view.getByRole('region', { name: 'Activity' }).getByRole('listitem').filter({ hasText: 'Thanks for the notes' });
  await expect(row.getByRole('link', { name: 'Thanks for the notes' })).toHaveAttribute('href', '/messages/19');
  await row.getByRole('link', { name: 'Thanks for the notes' }).click();
  await expect(view).toBeHidden();
  expect(await exploreHistoryState(page)).toMatchObject({ workspace: 'everything', selectedRow: 'recording:19' });
  await expect(page.getByText('Thanks for sending over the survey notes.', { exact: true })).toBeVisible();

  await page.goBack();
  await expect(view.getByRole('tab', { name: 'Person' })).toHaveAttribute('aria-selected', 'true');
  await expect(view.getByRole('heading', { name: 'Alex Example', level: 2 })).toBeVisible();
  await expect(row).toBeVisible();
});

test('opens a meeting transcript over the timeline and closes it with Escape', async ({ page }) => {
  await installTimeline(page);
  await page.goto('/?workspace=timeline');
  const view = timeline(page);
  const meeting = view.getByRole('region', { name: 'Thursday, Oct 22' }).getByRole('listitem').filter({ hasText: 'Planning review' });
  // Every linked transcript has its own link.
  await expect(meeting.getByRole('link', { name: 'Transcript 2' })).toHaveAttribute('href', '/messages/12');
  await meeting.getByRole('link', { name: 'Planning review' }).click();
  const reader = page.getByRole('dialog', { name: 'Archived meeting', exact: true });
  await expect(reader.getByText('Planning review transcript', { exact: true })).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(reader).toBeHidden();
  await expect(view.getByRole('heading', { name: 'Thursday, Oct 22', exact: true })).toBeVisible();
  await expect(view.getByRole('tab', { name: 'Day' })).toHaveAttribute('aria-selected', 'true');
});

test('centers an Around view on its entry and moves between rows from the keyboard', async ({ page }) => {
  const { requests } = await installTimeline(page);
  await page.goto('/?workspace=timeline');
  const view = timeline(page);
  await view.getByRole('tab', { name: 'Around' }).click();
  await view.getByRole('spinbutton', { name: 'Before' }).fill('30');
  await view.getByRole('tab', { name: 'Day' }).click();

  const draft = view.getByRole('listitem').filter({ hasText: 'Draft agenda for the harbor survey kickoff' });
  await draft.getByRole('link', { name: /Draft agenda/ }).focus();
  await page.keyboard.press('a');
  await expect(view.getByRole('tab', { name: 'Around' })).toHaveAttribute('aria-selected', 'true');
  expect(Object.fromEntries(requests.at(-1)!)).toMatchObject({ mode: 'anchor', around: 'msg:13', before: '30', after: '5' });

  // Thirty rows sit above the centered entry; it is scrolled into view and focused.
  const centered = view.locator('[aria-current="true"]');
  await expect(centered).toContainText('Draft agenda for the harbor survey kickoff');
  await expect(centered).toBeInViewport({ ratio: 1 });
  await expect(centered.getByRole('link', { name: /Draft agenda/ })).toBeFocused();
  expect(await view.locator('.body').evaluate((body) => body.scrollTop)).toBeGreaterThan(0);

  await page.keyboard.press('j');
  await expect(view.getByRole('link', { name: 'Neighboring message 1', exact: true })).toBeFocused();
  await page.keyboard.press('k');
  await page.keyboard.press('k');
  await expect(view.getByRole('link', { name: 'Neighboring message -1', exact: true })).toBeFocused();

  // Changing a neighbor count reruns the view.
  await view.getByRole('spinbutton', { name: 'After' }).fill('2');
  await expect(view.getByRole('link', { name: 'Neighboring message 3', exact: true })).toHaveCount(0);
  expect(requests.at(-1)!.get('after')).toBe('2');

  // j and k reach the rows without a focused row, and Keyboard Help lists the Timeline key.
  await view.getByRole('heading', { name: /^Around/ }).click();
  await page.keyboard.press('j');
  await expect(view.getByRole('link', { name: 'Neighboring message -30', exact: true })).toBeFocused();
  await page.keyboard.press('?');
  await expect(page.getByRole('dialog', { name: 'Keyboard shortcuts' }).getByText('Show activity around the focused Timeline entry')).toBeVisible();
});

test('restores the tab, date, person, and anchor after a reload', async ({ page }) => {
  await installTimeline(page);
  await page.goto('/?workspace=timeline');
  const view = timeline(page);

  await view.getByRole('button', { name: 'Previous day' }).click();
  await expect(view.getByText('No activity', { exact: true })).toBeVisible();
  await page.reload();
  await expect(view.getByRole('button', { name: 'Date' })).toContainText('Oct 20, 2026');
  await expect(view.getByText('No activity', { exact: true })).toBeVisible();

  await view.getByRole('tab', { name: 'Person' }).click();
  await view.getByRole('region', { name: 'People' }).getByRole('button', { name: /Alex Example/ }).click();
  await expect(view.getByRole('heading', { name: 'Alex Example', level: 2 })).toBeVisible();
  await page.reload();
  await expect(view.getByRole('tab', { name: 'Person' })).toHaveAttribute('aria-selected', 'true');
  await expect(view.getByRole('heading', { name: 'Alex Example', level: 2 })).toBeVisible();

  await view.getByRole('listitem').filter({ hasText: 'Thanks for the notes' }).getByRole('button', { name: 'Around' }).click();
  await expect(view.getByRole('heading', { name: 'Around Oct 22, 10:20 AM' })).toBeVisible();
  await page.reload();
  await expect(view.getByRole('tab', { name: 'Around' })).toHaveAttribute('aria-selected', 'true');
  await expect(view.getByRole('heading', { name: 'Around Oct 22, 10:20 AM' })).toBeVisible();
  // The other tabs keep what they showed.
  await view.getByRole('tab', { name: 'Day' }).click();
  await expect(view.getByRole('button', { name: 'Date' })).toContainText('Oct 20, 2026');
});

for (const [name, width, height] of [['desktop', 1440, 900], ['phone', 390, 844]] as const) {
  test(`keeps the header fixed and fits a ${name} viewport`, async ({ page }) => {
    await page.setViewportSize({ width, height });
    await installTimeline(page);
    await page.goto('/?workspace=timeline');
    const view = timeline(page);
    await expect(view.getByRole('heading', { name: 'Thursday, Oct 22', exact: true })).toBeVisible();
    await expectNoHorizontalOverflow(page);

    const top = async () => (await view.getByRole('tablist', { name: 'Timeline view' }).boundingBox())!.y;
    const before = await top();
    await view.locator('.body').evaluate((body) => { body.scrollTop = body.scrollHeight; });
    await expect(view.getByText('Thanks for the notes')).toBeInViewport();
    expect(await top()).toBe(before);

    // The time, title, and actions share columns across rows.
    if (name === 'desktop') {
      const edges = await view.locator('[data-timeline-row]').evaluateAll((rows) => rows.map((row) => ({
        when: Math.round(row.querySelector('.when')!.getBoundingClientRect().left),
        main: Math.round(row.querySelector('.main')!.getBoundingClientRect().left),
        actions: Math.round(row.querySelector('.actions')!.getBoundingClientRect().right),
      })));
      expect(new Set(edges.map((edge) => edge.when)).size).toBe(1);
      expect(new Set(edges.map((edge) => edge.main)).size).toBe(1);
      expect(new Set(edges.map((edge) => edge.actions)).size).toBe(1);
    }

    await view.getByRole('tab', { name: 'Person' }).click();
    await view.getByRole('region', { name: 'People' }).getByRole('button', { name: /Alex Example/ }).click();
    await expect(view.getByRole('heading', { name: 'Alex Example', level: 2 })).toBeVisible();
    await expectNoHorizontalOverflow(page);
  });
}
