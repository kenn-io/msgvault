import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { afterEach, describe, expect, it, onTestFinished, vi } from 'vitest';
import { createAPIClient } from '../../api/client';
import type { TimelineResult } from '../../api/generated/models';
import { parseExploreURLState } from '../../explore/state.svelte';
import { TimelineController } from '../../timeline/controller.svelte';
import { entries, golden } from '../../timeline/fixtures.test-support';
import TimelineWorkspace from './TimelineWorkspace.svelte';

type Responder = (url: URL, request: Request) => Response | Promise<Response>;

function directoryPerson(id: number, name: string, organizations: string[] = []) {
  return { id, display_name: name, vcard_uid: `example-${id}`, revision: 1, carddav_bindings: [], categories: [], organizations, contact_state: 'active' };
}

function setup(respond: Responder = () => Response.json(golden())) {
  const requests: URL[] = [];
  const fetchFn = vi.fn<typeof fetch>(async (input) => {
    const request = input as Request;
    const url = new URL(request.url);
    requests.push(url);
    return respond(url, request);
  });
  const controller = new TimelineController(createAPIClient(fetchFn));
  onTestFinished(() => controller.destroy());
  const navigation = {
    onOpenMessage: vi.fn(),
    onOpenConversation: vi.fn(),
    onOpenPerson: vi.fn(),
    onOpenMeeting: vi.fn(),
  };
  const view = render(TimelineWorkspace, { controller, ...navigation });
  const timeline = () => requests.filter((url) => url.pathname === '/api/v1/timeline');
  return { controller, requests, timeline, ...navigation, ...view };
}

// Picks a day from the open calendar, which shows the month of the current value or today.
async function pickAround(date: string): Promise<void> {
  await fireEvent.click(screen.getByRole('button', { name: /^Around date/ }));
  await fireEvent.click(within(screen.getByRole('dialog')).getByRole('gridcell', { name: (_, el) => el.getAttribute('data-date') === date }));
}

function only(patch: Partial<TimelineResult>): TimelineResult {
  return { ...golden(), days: [], upcoming: [], open_loops: [], ...patch };
}

function row(text: string | RegExp): HTMLElement {
  return screen.getByText(text).closest('li')!;
}

afterEach(() => {
  vi.useRealTimers();
});

describe('TimelineWorkspace', () => {
  it('renders the Day sections through the generated client', async () => {
    const { timeline } = setup();
    await screen.findByText('Authored daily note');
    for (const name of ['Open loops', 'Upcoming', 'Thursday, Oct 22', 'Meetings', 'Conversations', 'Notes']) {
      expect(screen.getByRole('heading', { name })).toBeTruthy();
    }
    // Sections hang off the result heading, with no level skipped.
    expect(screen.getByRole('heading', { level: 2 }).textContent).toMatch(/Oct 21\s–\s22, 2026/);
    expect(timeline()[0]!.pathname).toBe('/api/v1/timeline');
    expect(Object.fromEntries(timeline()[0]!.searchParams)).toEqual({ mode: 'day', format: 'json' });
    // The date control shows the window the daemon chose.
    expect(screen.getByRole('button', { name: /^Date/ }).textContent).toContain('Oct 22, 2026');
  });

  it('shows older activity separately from recent days', async () => {
    setup(() => Response.json({ ...golden(), history: [entries[1]!] }));
    await screen.findByText('Authored daily note');
    expect(screen.getByRole('heading', { name: 'Older activity' })).toBeTruthy();
    expect(within(screen.getByRole('region', { name: 'Older activity' })).getByText('A conversation preview')).toBeTruthy();
  });

  it('labels rows for people: no references, raw enums, or repeated dates', async () => {
    setup();
    await screen.findByText('Authored daily note');
    const page = document.querySelector('main')!.textContent!;
    for (const raw of ['msg:', 'conv:', 'evt:', 'note:', 'inbound', 'outbound', 'reply_owed', 'burst', '◀']) {
      expect(page).not.toContain(raw);
    }
    const day = within(screen.getByRole('region', { name: 'Thursday, Oct 22' }));
    // Under a day heading a row shows its time alone, and a meeting its end.
    const meeting = day.getByText('Planning meeting').closest('li')!;
    expect(meeting.querySelector('time')!.textContent!.trim()).toMatch(/^10:00\s–\s11:00\sAM$/);
    const conversation = day.getByText('A conversation preview').closest('li')!;
    expect(conversation.querySelector('time')!.textContent!.trim()).toMatch(/^10:00\sAM$/);
    expect(conversation.querySelector('.meta')!.textContent!.replace(/\s+/g, ' ').trim()).toBe('Email · 2 received · 1 sent · Alex Example');
    // Sections that span days carry the date.
    const owed = within(screen.getByRole('region', { name: 'Open loops' })).getByText('Follow up on proposal').closest('li')!;
    expect(owed.querySelector('time')!.textContent!.trim()).toBe('Oct 20');
    expect(owed.querySelector('.meta')!.textContent!.replace(/\s+/g, ' ').trim()).toBe('Waiting on you · Email · Alex Example');
  });

  it('marks truncated text and keeps a hidden row to its trusted details', async () => {
    const truncated = { ...entries[1]!, burst: { ...entries[1]!.burst!, untrusted_text: { text: 'Cut off mid', truncated: true } } };
    const hidden = { ...entries[2]!, hidden_text: true };
    setup(() => Response.json(only({ history: [truncated, hidden] })));
    expect(await screen.findByRole('link', { name: 'Cut off mid…' })).toBeTruthy();
    const link = screen.getByRole('link', { name: 'Hidden text' });
    expect(link.getAttribute('href')).toBe('/messages/14');
    const hiddenRow = link.closest('li')!;
    expect(hiddenRow.textContent).not.toContain('onerror');
    expect(hiddenRow.textContent).not.toContain('Alex Example');
    expect(hiddenRow.querySelector('.meta')!.textContent!.trim()).toBe('Email · Received');
    expect(hiddenRow.querySelector('time')!.textContent).toMatch(/Oct 22/);
  });

  it('renders snippets as escaped plain text', async () => {
    setup(() => Response.json(only({ history: [entries[2]!] })));
    await screen.findByText('<img src=x onerror=alert(1)>');
    expect(document.querySelector('li img')).toBeNull();
  });

  it('searches people as the name is typed and lists the candidates of an ambiguous name in place', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { controller, requests, timeline } = setup((url) => {
      if (url.pathname === '/api/v1/people/directory') {
        const q = url.searchParams.get('q') ?? '';
        return Response.json({ people: [directoryPerson(7, 'Alex Example', ['Example Org']), directoryPerson(9, 'Morgan Sample')].filter((person) => person.display_name.includes(q)) });
      }
      if (url.searchParams.get('with') === 'Alex') {
        return Response.json({
          error: 'ambiguous_reference',
          message: 'Choose a person from candidates',
          candidates: [
            { person_id: 7, participant_id: 17, display_name: 'Alex Choice', address: 'alex@example.test' },
            { participant_id: 23, display_name: 'Alex Other', address: 'other@example.test' },
          ],
        }, { status: 409 });
      }
      return Response.json(url.searchParams.get('mode') === 'relationship'
        ? only({ mode: 'relationship', person: { person_id: 7, name: 'Alex Example' }, history: [entries[1]!] })
        : golden());
    });
    await fireEvent.click(screen.getByRole('tab', { name: 'Person' }));
    const people = within(await screen.findByRole('region', { name: 'People' }));
    await people.findByRole('button', { name: /Morgan Sample/ });

    const search = screen.getByRole('searchbox', { name: 'Find a person' });
    await fireEvent.input(search, { target: { value: 'Alex' } });
    await vi.advanceTimersByTimeAsync(250);
    await waitFor(() => expect(people.queryByRole('button', { name: /Morgan Sample/ })).toBeNull());
    expect(people.getByRole('button', { name: /Alex Example/ }).textContent).toContain('Example Org');
    expect(requests.filter((url) => url.pathname === '/api/v1/people/directory').at(-1)!.searchParams.get('q')).toBe('Alex');

    const composing = [{ isComposing: true }, { keyCode: 229 }];
    for (const mark of composing) await fireEvent.keyDown(search, { key: 'Enter', ...mark });
    await vi.advanceTimersByTimeAsync(250);
    expect(timeline().filter((url) => url.searchParams.has('with'))).toHaveLength(0);

    await fireEvent.keyDown(search, { key: 'Enter' });
    await screen.findByText('More than one match');
    // The typed name stays beside the matches it produced.
    expect((search as HTMLInputElement).value).toBe('Alex');
    const matches = within(screen.getByRole('region', { name: 'People' }));
    expect(matches.getAllByRole('button').map((button) => button.textContent!.replace(/\s+/g, ' ').trim()))
      .toEqual(['Alex Choice alex@example.test', 'Alex Other other@example.test']);
    await fireEvent.click(matches.getByRole('button', { name: /Alex Choice/ }));
    await waitFor(() => expect(controller.result?.person?.name).toBe('Alex Example'));
    expect(timeline().at(-1)!.searchParams.get('with')).toBe('person:7');
    // The list gives way to the person once loaded, and typing brings it back.
    expect(screen.queryByRole('region', { name: 'People' })).toBeNull();
    expect((search as HTMLInputElement).value).toBe('');
    await fireEvent.input(search, { target: { value: 'Mor' } });
    expect(screen.getByRole('region', { name: 'People' })).toBeTruthy();
    // Safari sends the Escape that dismisses a word after the box is already empty.
    await fireEvent.input(search, { target: { value: '' } });
    for (const mark of composing) await fireEvent.keyDown(search, { key: 'Escape', ...mark });
    expect(screen.getByRole('region', { name: 'People' })).toBeTruthy();
    await fireEvent.keyDown(search, { key: 'Escape' });
    expect(screen.queryByRole('region', { name: 'People' })).toBeNull();
    expect(screen.getByRole('heading', { name: 'Alex Example', level: 2 })).toBeTruthy();
  });

  it('reports a failed page of people and recovers by retrying it or starting the search over', async () => {
    let failures: 'network' | 'gone' | 'none' = 'network';
    setup((url) => {
      if (url.pathname !== '/api/v1/people/directory') return Response.json(golden());
      if (url.searchParams.get('cursor') !== 'page-2') return Response.json({ people: [directoryPerson(7, 'Alex First')], next_cursor: 'page-2' });
      if (failures === 'network') throw new TypeError('network down');
      if (failures === 'gone') return Response.json({ error: 'invalid_cursor', message: 'The list changed. Start again.' }, { status: 400 });
      return Response.json({ people: [directoryPerson(8, 'Jordan Second')] });
    });
    await fireEvent.click(screen.getByRole('tab', { name: 'Person' }));
    const people = within(await screen.findByRole('region', { name: 'People' }));
    await fireEvent.click(await people.findByRole('button', { name: 'Load more' }));
    const alert = await people.findByRole('alert');
    expect(alert.textContent).toContain('network down');
    // A page that can still load is retried from where it stopped.
    failures = 'gone';
    await fireEvent.click(within(alert).getByRole('button', { name: 'Retry' }));
    await waitFor(() => expect(people.getByRole('alert').textContent).toContain('The list changed. Start again.'));
    expect(people.getByRole('button', { name: /Alex First/ })).toBeTruthy();
    // A cursor the daemon rejected cannot be retried, so the search starts over.
    failures = 'none';
    await fireEvent.click(within(people.getByRole('alert')).getByRole('button', { name: 'Reload' }));
    await waitFor(() => expect(people.queryByRole('alert')).toBeNull());
    await fireEvent.click(await people.findByRole('button', { name: 'Load more' }));
    await people.findByRole('button', { name: /Jordan Second/ });
  });

  it('lists people again after remounting, so more can still be loaded', async () => {
    const { controller, unmount } = setup((url) => {
      if (url.pathname !== '/api/v1/people/directory') return Response.json(golden());
      return url.searchParams.get('cursor') === 'page-2'
        ? Response.json({ people: [directoryPerson(8, 'Jordan Second')] })
        : Response.json({ people: [directoryPerson(7, 'Alex First')], next_cursor: 'page-2' });
    });
    await fireEvent.click(screen.getByRole('tab', { name: 'Person' }));
    await screen.findByRole('button', { name: /Alex First/ });
    unmount();
    render(TimelineWorkspace, { controller });
    await fireEvent.click(await screen.findByRole('button', { name: 'Load more' }));
    await screen.findByRole('button', { name: /Jordan Second/ });
  });

  it('links the person to People and summarizes the relationship in plain words', async () => {
    const { onOpenPerson } = setup((url) => Response.json(url.searchParams.get('mode') === 'relationship'
      ? only({
          mode: 'relationship',
          timezone: 'America/Chicago',
          timezone_is_default: true,
          person: {
            person_id: 7, name: 'Alex Example', address: 'alex@example.test', interaction_count: 1200,
            inferred_channel: 'chat', last_contact_at: '2026-10-21T02:00:00Z',
            cadence_status: 'overdue', cadence_due_at: '2026-10-15T00:00:00Z',
            brief: { text: 'Leads the survey', truncated: true }, agenda: ['Confirm dates'], agenda_truncated: true,
          },
          history: [entries[1]!],
        })
      : golden()));
    await fireEvent.click(screen.getByRole('tab', { name: 'Person' }));
    await fireEvent.input(screen.getByRole('searchbox', { name: 'Find a person' }), { target: { value: 'person:7' } });
    await fireEvent.keyDown(screen.getByRole('searchbox', { name: 'Find a person' }), { key: 'Enter' });
    const heading = await screen.findByRole('heading', { name: 'Alex Example', level: 2 });
    const link = within(heading).getByRole('link');
    expect(parseExploreURLState(new URL(link.getAttribute('href')!, document.baseURI).search)).toMatchObject({ workspace: 'relationships', directoryPersonID: 7 });
    await fireEvent.click(link);
    expect(onOpenPerson).toHaveBeenCalledWith(7);
    // Last contact reads in the archive's zone; the keep-in-touch date is a UTC day.
    expect(screen.getByText('alex@example.test · 1,200 interactions · Mostly chat · Last contact Oct 20 · Overdue since Oct 15')).toBeTruthy();
    const page = document.querySelector('main')!.textContent!;
    for (const raw of ['America/Chicago', 'default timezone', 'primary:', 'overdue ·', '2026-10-']) expect(page).not.toContain(raw);
    expect(within(screen.getByRole('region', { name: 'Brief' })).getByText('Leads the survey…')).toBeTruthy();
    const agendaRegion = within(screen.getByRole('region', { name: 'Agenda' }));
    expect(agendaRegion.getByText('Confirm dates')).toBeTruthy();
    expect(agendaRegion.getByText('More agenda items exist.')).toBeTruthy();
  });

  it('names the zone the times are in when it is not the browser zone', async () => {
    const here = new Intl.DateTimeFormat().resolvedOptions().timeZone;
    const elsewhere = here === 'Pacific/Auckland' ? 'America/Chicago' : 'Pacific/Auckland';
    let response: Partial<TimelineResult> = { timezone: elsewhere };
    const { controller } = setup(() => Response.json({ ...golden(), ...response }));
    // A time with no zone beside it reads as local, so a meeting would be planned for the wrong hour.
    await screen.findByText(`Times are in ${elsewhere === 'Pacific/Auckland' ? 'New Zealand Time' : 'Central Time'}.`);

    response = { timezone: 'UTC', timezone_is_default: true };
    await controller.reload();
    if (here === 'UTC') expect(screen.queryByText(/^Times are in/)).toBeNull();
    else expect(screen.getByText('Times are in UTC, the default. Set [activity].timezone to change it.')).toBeTruthy();

    response = { timezone: here };
    await controller.reload();
    await waitFor(() => expect(screen.queryByText(/^Times are in/)).toBeNull());
  });

  it('reads the days up to today again when the workspace reopens', async () => {
    let today = '2026-10-22';
    const { controller, timeline, unmount } = setup(() => Response.json(only({ window: { from: today, to: today }, days: [{ date: today }] })));
    await waitFor(() => expect(screen.getByRole('button', { name: /^Date/ }).textContent).toContain('Oct 22, 2026'));
    unmount();
    today = '2026-10-23';
    render(TimelineWorkspace, { controller });
    await waitFor(() => expect(screen.getByRole('button', { name: /^Date/ }).textContent).toContain('Oct 23, 2026'));
    expect(timeline()).toHaveLength(2);
  });

  it.each(entries)('uses the exact $kind anchor_ref for Around', async (entry) => {
    const { timeline } = setup(() => Response.json(only({ history: [entry] })));
    await fireEvent.click(await screen.findByRole('button', { name: 'Around' }));
    await waitFor(() => expect(timeline()).toHaveLength(2));
    expect(timeline()[1]!.searchParams.get('around')).toBe(entry.anchor_ref);
    expect(screen.getByRole('tab', { name: 'Around' }).getAttribute('aria-selected')).toBe('true');
  });

  it.each([{ before: 0, after: 0 }, { before: 2, after: 3 }])('reruns Around as the neighbor counts change to $before/$after', async ({ before, after }) => {
    vi.useFakeTimers({ toFake: ['Date'], now: new Date('2026-10-15T12:00:00Z') });
    const { timeline } = setup();
    await screen.findByText('Authored daily note');
    await fireEvent.click(screen.getByRole('tab', { name: 'Around' }));
    expect(screen.getByText('No date or entry chosen')).toBeTruthy();
    const beforeInput = screen.getByRole('spinbutton', { name: 'Before' }) as HTMLInputElement;
    const afterInput = screen.getByRole('spinbutton', { name: 'After' }) as HTMLInputElement;
    expect([beforeInput.value, afterInput.value]).toEqual(['5', '5']);
    await pickAround('2026-10-22');
    await waitFor(() => expect(timeline().at(-1)!.searchParams.get('around')).toBe('2026-10-22'));
    await fireEvent.input(beforeInput, { target: { value: String(before) } });
    await fireEvent.input(afterInput, { target: { value: String(after) } });
    await waitFor(() => expect(Object.fromEntries(timeline().at(-1)!.searchParams))
      .toMatchObject({ around: '2026-10-22', before: String(before), after: String(after) }));
    // An emptied count is not a count; the view keeps the last valid one.
    const sent = timeline().length;
    await fireEvent.input(beforeInput, { target: { value: '' } });
    expect(timeline()).toHaveLength(sent);
  });

  it('keeps the day of an item anchor in the Around picker while it reloads, and lets that day be picked', async () => {
    const anchorResult = only({ mode: 'anchor', anchor: { ref: entries[2]!.anchor_ref, kind: 'message', time: entries[2]!.time }, history: [{ ...entries[2]!, anchor: true }] });
    let hold = false;
    const { timeline } = setup((url) => {
      if (url.searchParams.get('mode') !== 'anchor') return Response.json(only({ history: [entries[2]!] }));
      return hold ? new Promise<Response>(() => {}) : Response.json(anchorResult);
    });
    await fireEvent.click(await screen.findByRole('button', { name: 'Around' }));
    await waitFor(() => expect(screen.getByRole('button', { name: /^Around date/ }).textContent).toContain('Oct 22, 2026'));
    hold = true;
    const sent = timeline().length;
    await fireEvent.input(screen.getByRole('spinbutton', { name: 'Before' }), { target: { value: '2' } });
    await waitFor(() => expect(timeline().length).toBeGreaterThan(sent));
    expect(timeline().at(-1)!.searchParams.get('around')).toBe(entries[2]!.anchor_ref);
    expect(screen.getByRole('button', { name: /^Around date/ }).textContent).toContain('Oct 22, 2026');
    // Picking the anchor's own day switches the view from the item to that day.
    hold = false;
    await pickAround('2026-10-22');
    await waitFor(() => expect(timeline().at(-1)!.searchParams.get('around')).toBe('2026-10-22'));
  });

  it('shows the day of a noncanonical item anchor the server resolves to its canonical ref', async () => {
    const { controller } = setup((url) => Response.json(url.searchParams.get('mode') === 'anchor'
      ? only({ mode: 'anchor', anchor: { ref: 'msg:14', kind: 'message', time: entries[2]!.time }, history: [{ ...entries[2]!, anchor: true }] })
      : only({ history: [entries[2]!] })));
    await screen.findByRole('button', { name: 'Around' });
    await controller.applyURLState({ ...controller.urlState(), timelineTab: 'around', timelineAround: 'MSG:014' });
    await waitFor(() => expect(screen.getByRole('button', { name: /^Around date/ }).textContent).toContain('Oct 22, 2026'));
  });

  it('gathers what may be missing into one notice above the results', async () => {
    let incomplete = true;
    const { timeline } = setup(() => Response.json(incomplete
      ? {
          ...golden(),
          loops_incomplete: true,
          loops_skipped_unparseable: 1,
          calendar_warnings: [{ ref: 'evt:90', reason: 'recurrence rule is not supported' }, { ref: 'evt:91', reason: 'too many occurrences' }],
          omitted_sections: ['open_loops', 'notes'],
          truncated: true,
        }
      : golden()));
    const lead = await screen.findByText("Some messages haven't been checked for open loops yet.");
    const notice = lead.closest('.inline-notice') as HTMLElement;
    expect(within(notice).getByText('1 message could not be read, so a reply in it may have settled a loop listed here.')).toBeTruthy();
    expect(within(notice).getByText("2 recurring calendar events couldn't be expanded, so meetings may be missing.")).toBeTruthy();
    expect(within(notice).getByText("This access doesn't include open loops, notes.")).toBeTruthy();
    expect(within(notice).getByText('Some sections reached their limit, so not everything is shown.')).toBeTruthy();
    expect(notice.querySelector('pre')!.textContent).toBe('evt:90: recurrence rule is not supported\nevt:91: too many occurrences');
    expect(document.querySelectorAll('.inline-notice')).toHaveLength(1);
    expect(notice.compareDocumentPosition(screen.getByRole('region', { name: 'Open loops' })) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(notice.textContent).not.toMatch(/open_loops|Narrow the date range/);

    incomplete = false;
    await fireEvent.click(within(notice).getByRole('button', { name: 'Check more' }));
    await waitFor(() => expect(document.querySelector('.inline-notice')).toBeNull());
    expect(timeline()).toHaveLength(2);
  });

  it('shows one empty state for a day with nothing, and says when meetings could not be read', async () => {
    let warnings = false;
    const { controller } = setup(() => Response.json(only({
      window: { from: '2026-10-20', to: '2026-10-20' },
      days: [{ date: '2026-10-20' }],
      ...(warnings ? { calendar_warnings: [{ ref: 'evt:90', reason: 'recurrence rule is not supported' }] } : {}),
    })));
    await screen.findByText('No activity');
    expect(screen.getAllByText(/^No activity/)).toHaveLength(1);
    expect(screen.queryByRole('heading', { level: 3 })).toBeNull();

    warnings = true;
    await controller.reload();
    await screen.findByText('No activity to show');
    expect(screen.getByText("1 recurring calendar event couldn't be expanded, so meetings may be missing.")).toBeTruthy();
  });

  it.each(['uninitialized', 'rebuild error', 'rebuild error followed by network error'])('refreshes after %s until imported activity appears', async (state) => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let ready = false;
    let attempt = 0;
    const { timeline } = setup(() => {
      attempt++;
      if (state === 'rebuild error followed by network error' && attempt === 2) throw new TypeError('network down');
      if (ready) return Response.json(golden());
      return state === 'uninitialized'
        ? Response.json(only({ activity_uninitialized: true }))
        : Response.json({ error: 'activity_rebuild_required' }, { status: 503 });
    });
    await screen.findByText(state === 'uninitialized'
      ? 'Activity, history, and contact details may be incomplete until indexing finishes.'
      : 'Activity needs to be rebuilt. Try again shortly.');
    ready = true;
    await vi.advanceTimersByTimeAsync(60_000);
    if (state === 'rebuild error followed by network error') {
      await screen.findByText('network down');
      await vi.advanceTimersByTimeAsync(60_000);
      await waitFor(() => expect(timeline().length).toBeGreaterThan(2));
    }
    await screen.findByText('Authored daily note');
    vi.useRealTimers();
  });

  it('refreshes imported mail when visible, but not while hidden', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let imported = false;
    const { timeline } = setup(() => Response.json(imported ? golden() : only({})));
    await screen.findByText('No activity');
    imported = true;
    const hidden = vi.spyOn(document, 'hidden', 'get').mockReturnValue(true);
    onTestFinished(() => hidden.mockRestore());
    const reads = timeline().length;
    await vi.advanceTimersByTimeAsync(60_000);
    expect(timeline()).toHaveLength(reads);
    expect(screen.getByText('No activity')).toBeTruthy();
    expect(screen.queryByText('Authored daily note')).toBeNull();
    hidden.mockReturnValue(false);
    await vi.advanceTimersByTimeAsync(60_000);
    await waitFor(() => expect(timeline().length).toBeGreaterThan(reads));
    await screen.findByText('Authored daily note');
    vi.useRealTimers();
  });

  it('does not scroll an Around view back to its entry when it rereads', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const scroll = vi.fn();
    const original = Element.prototype.scrollIntoView;
    Element.prototype.scrollIntoView = scroll;
    onTestFinished(() => { Element.prototype.scrollIntoView = original; });
    const around = () => Response.json(only({
      mode: 'anchor',
      activity_pending: true,
      anchor: { ref: 'msg:14', kind: 'message', time: entries[2]!.time },
      history: [entries[1]!, { ...entries[2]!, anchor: true }],
    }));
    const { controller, timeline } = setup(around);
    controller.showAround('msg:14');
    await waitFor(() => expect(scroll).toHaveBeenCalledTimes(1));
    const reads = timeline().length;
    await vi.advanceTimersByTimeAsync(10_000);
    await waitFor(() => expect(timeline().length).toBeGreaterThan(reads));
    await waitFor(() => expect(controller.loading).toBe(false));
    expect(scroll).toHaveBeenCalledTimes(1);
    vi.useRealTimers();
  });

  it('says so in a day with nothing beside days that have activity', async () => {
    setup(() => Response.json(only({ days: [golden().days![0]!, { date: '2026-10-21' }] })));
    const quiet = within(await screen.findByRole('region', { name: 'Wednesday, Oct 21' }));
    expect(quiet.getByText('No activity')).toBeTruthy();
    expect(screen.getAllByText('No activity')).toHaveLength(1);
  });

  it('keeps the day on screen while another loads, and offers Retry when a load fails', async () => {
    const pending: Array<(response: Response) => void> = [];
    let first = true;
    const { timeline } = setup(() => {
      if (!first) return new Promise<Response>((resolve) => pending.push(resolve));
      first = false;
      return Response.json(golden());
    });
    await screen.findByText('Authored daily note');
    const results = document.querySelector('[data-timeline-rows]')!;
    expect(results.getAttribute('aria-busy')).toBe('false');

    await fireEvent.click(screen.getByRole('button', { name: 'Previous day' }));
    await waitFor(() => expect(pending).toHaveLength(1));
    expect(timeline().at(-1)!.searchParams.get('date')).toBe('2026-10-20');
    expect(results.getAttribute('aria-busy')).toBe('true');
    expect(screen.getByText('Authored daily note')).toBeTruthy();
    expect(screen.getByRole('status', { name: 'Loading timeline' })).toBeTruthy();

    // The day that failed has no rows of its own to keep.
    pending[0]!(Response.json({ error: 'internal_error', message: 'Failed to build timeline' }, { status: 500 }));
    await screen.findByText("Can't load the timeline");
    expect(screen.getByText('Failed to build timeline')).toBeTruthy();
    expect(screen.queryByText('Authored daily note')).toBeNull();

    await fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    await waitFor(() => expect(pending).toHaveLength(2));
    expect(screen.getByRole('status').textContent).toContain('Loading timeline…');
    pending[1]!(Response.json(golden()));
    await screen.findByText('Authored daily note');
  });

  it('keeps the rows and offers Retry when reading the same view again fails', async () => {
    let fail = false;
    const { controller } = setup(() => fail
      ? Response.json({ error: 'internal_error', message: 'Failed to build timeline' }, { status: 500 })
      : Response.json(golden()));
    await screen.findByText('Authored daily note');
    fail = true;
    await controller.reload();
    const notice = (await screen.findByText("Couldn't refresh the timeline.")).closest('.inline-notice') as HTMLElement;
    expect(screen.getByText('Authored daily note')).toBeTruthy();
    fail = false;
    await fireEvent.click(within(notice).getByRole('button', { name: 'Retry' }));
    await waitFor(() => expect(screen.queryByText("Couldn't refresh the timeline.")).toBeNull());
  });

  it('steps days from the date control and returns to today', async () => {
    const { timeline } = setup((url) => {
      const date = url.searchParams.get('date');
      return Response.json(date ? only({ window: { from: date, to: date }, days: [{ date }] }) : golden());
    });
    await screen.findByText('Authored daily note');
    // A second step before the first day arrives still moves one more day.
    await fireEvent.click(screen.getByRole('button', { name: 'Next day' }));
    await fireEvent.click(screen.getByRole('button', { name: 'Next day' }));
    await waitFor(() => expect(timeline().at(-1)!.searchParams.get('date')).toBe('2026-10-24'));
    await waitFor(() => expect(screen.getByRole('button', { name: /^Date/ }).textContent).toContain('Oct 24, 2026'));
    await fireEvent.click(screen.getByRole('button', { name: 'Previous day' }));
    await waitFor(() => expect(timeline().at(-1)!.searchParams.get('date')).toBe('2026-10-23'));
    await fireEvent.click(screen.getByRole('button', { name: 'Today' }));
    await screen.findByText('Authored daily note');
    expect(timeline().at(-1)!.searchParams.has('date')).toBe(false);
  });

  it('opens each row where it belongs: reader, conversation, person, and meeting', async () => {
    const twoTranscripts = { ...entries[0]!, meeting: { ...entries[0]!.meeting!, linked_transcript_ids: [11, 12] } };
    const { onOpenMessage, onOpenConversation, onOpenPerson, onOpenMeeting } = setup(() =>
      Response.json(only({ history: [twoTranscripts, entries[1]!, entries[2]!] })));
    const messageRow = row(await screen.findByText('<img src=x onerror=alert(1)>').then((element) => element.textContent!));
    const read = within(messageRow).getByRole('link', { name: '<img src=x onerror=alert(1)>' });
    expect(read.getAttribute('href')).toBe('/messages/14');
    await fireEvent.click(read);
    expect(onOpenMessage).toHaveBeenCalledWith(14);
    // A modified click is left to the browser.
    await fireEvent.click(read, { ctrlKey: true });
    expect(onOpenMessage).toHaveBeenCalledTimes(1);

    const burstRow = row('A conversation preview');
    expect(within(burstRow).getByRole('link', { name: 'A conversation preview' }).getAttribute('href')).toBe('/messages/13');
    const thread = within(burstRow).getByRole('link', { name: 'Conversation' });
    expect(parseExploreURLState(new URL(thread.getAttribute('href')!, document.baseURI).search)).toMatchObject({ selectedRow: 'conversation:3', conversationAnchor: '13' });
    await fireEvent.click(thread);
    expect(onOpenConversation).toHaveBeenCalledWith(3, 13);
    // Row actions are plain links and buttons, not a landmark per row.
    expect(document.querySelector('li nav')).toBeNull();

    await fireEvent.click(within(messageRow).getByRole('link', { name: 'Alex Example' }));
    expect(onOpenPerson).toHaveBeenCalledWith(7);

    const meetingRow = row('Planning meeting');
    const meeting = within(meetingRow).getByRole('link', { name: 'Planning meeting' });
    expect(meeting.getAttribute('href')).toBe('/messages/11');
    await fireEvent.click(meeting);
    expect(onOpenMeeting).toHaveBeenCalledWith(11);
    // The second transcript has its own link instead of a count.
    const second = within(meetingRow).getByRole('link', { name: 'Transcript 2' });
    expect(second.getAttribute('href')).toBe('/messages/12');
    await fireEvent.click(second);
    expect(onOpenMeeting).toHaveBeenLastCalledWith(12);
    expect(meetingRow.textContent).not.toMatch(/\d transcripts?/);
  });

  it('opens the original message when a calendar meeting has no linked transcript', async () => {
    const unlinked = {
      ...entries[0]!,
      meeting: { ...entries[0]!.meeting!, linked_transcript_ids: [] },
      open: [entries[0]!.open[0]!],
    };
    const { onOpenMessage, onOpenMeeting } = setup(() => Response.json(only({ history: [unlinked] })));
    const original = await screen.findByRole('link', { name: 'Planning meeting' });
    expect(original.getAttribute('href')).toBe('/messages/1');
    await fireEvent.click(original);
    expect(onOpenMessage).toHaveBeenCalledWith(1);
    expect(onOpenMeeting).not.toHaveBeenCalled();
  });

  it('labels focus time', async () => {
    const focus = { ...entries[0]!, meeting: { ...entries[0]!.meeting!, event_type: 'focusTime' } };
    setup(() => Response.json(only({ history: [focus] })));
    const link = await screen.findByRole('link', { name: 'Planning meeting' });
    expect(link.closest('li')!.querySelector('.meta')!.textContent).toMatch(/^\s*Focus time/);
  });

  it('starts a chat row with its name, even when the text is hidden', async () => {
    const chat = { ...entries[2]!, message: { ...entries[2]!.message!, conversation_title: 'Weekend plan' } };
    setup(() => Response.json(only({ history: [chat, { ...chat, ref: 'msg:99', hidden_text: true }] })));
    await screen.findByText('Hidden text');
    const [shown, hidden] = [...document.querySelectorAll('.meta')].map((meta) => meta.textContent!.trim());
    expect(shown).toMatch(/^Weekend plan · /);
    expect(hidden).toMatch(/^Weekend plan · /);
  });

  it('shows an all-day meeting on its calendar date in a zone west of UTC', async () => {
    const allDayMeeting = {
      ...entries[0]!,
      time: '2026-10-22T00:00:00Z',
      meeting: {
        ...entries[0]!.meeting!,
        all_day: true,
        start: '2026-10-22T00:00:00Z',
        end: '2026-10-23T00:00:00Z',
        start_date: '2026-10-22',
        end_date: '2026-10-23',
      },
    };
    const offsite = { ...allDayMeeting, ref: 'evt:2@20261022', meeting: { ...allDayMeeting.meeting, untrusted_text: { text: 'Offsite' }, end_date: '2026-10-25' } };
    setup(() => Response.json(only({
      timezone: 'America/Los_Angeles',
      upcoming: [allDayMeeting, offsite],
      days: [{ date: '2026-10-22', meetings: [allDayMeeting] }],
    })));
    const upcoming = within(await screen.findByRole('region', { name: 'Upcoming' }));
    const oneDay = upcoming.getByText('Planning meeting').closest('li')!.querySelector('time')!;
    expect(oneDay.getAttribute('datetime')).toBe('2026-10-22');
    expect(oneDay.textContent!.replace(/\s+/g, ' ').trim()).toBe('Oct 22 All day');
    // The calendar's end date is the day after the last one.
    expect(upcoming.getByText('Offsite').closest('li')!.querySelector('time')!.textContent!.replace(/\s+/g, ' ').trim()).toBe('Oct 22 – Oct 24 All day');
    const day = within(screen.getByRole('region', { name: 'Thursday, Oct 22' }));
    expect(day.getByText('Planning meeting').closest('li')!.querySelector('time')!.textContent!.trim()).toBe('All day');
  });

  it('moves between rows with j and k, opens with Enter, and shows Around with a', async () => {
    const { timeline, onOpenMessage } = setup((url) => Response.json(url.searchParams.get('mode') === 'anchor'
      ? only({ mode: 'anchor', anchor: { ref: 'msg:14', kind: 'message', time: entries[2]!.time }, history: [entries[1]!, entries[2]!, entries[3]!] })
      : only({ history: [entries[1]!, entries[2]!, entries[4]!] })));
    await screen.findByText('A conversation preview');
    const rows = document.querySelector<HTMLElement>('[data-timeline-rows]')!;
    const press = (key: string) => fireEvent.keyDown(document.activeElement ?? rows, { key });

    rows.focus();
    await press('j');
    expect(document.activeElement).toBe(screen.getByRole('link', { name: 'A conversation preview' }));
    await press('j');
    await press('j');
    // A note opens nothing, and still takes focus so the keys keep moving.
    expect(document.activeElement).toBe(screen.getByText('Authored daily note'));
    await press('j');
    expect(document.activeElement).toBe(screen.getByText('Authored daily note'));
    await press('k');
    const message = screen.getByRole('link', { name: '<img src=x onerror=alert(1)>' });
    expect(document.activeElement).toBe(message);
    // Enter on the link is the browser's own activation, so the keys leave it alone.
    expect(await press('Enter')).toBe(true);
    await fireEvent.click(message);
    expect(onOpenMessage).toHaveBeenCalledWith(14);

    await press('a');
    await waitFor(() => expect(timeline().at(-1)!.searchParams.get('around')).toBe('msg:14'));
    // The Around view opens on the entry it is centered on.
    const centered = await waitFor(() => {
      const current = document.querySelector('[aria-current="true"]');
      expect(current).not.toBeNull();
      return current!;
    });
    expect(centered.textContent).toContain('<img src=x onerror=alert(1)>');
    await waitFor(() => expect(document.activeElement).toBe(within(centered as HTMLElement).getByRole('link', { name: '<img src=x onerror=alert(1)>' })));
    expect(screen.getByRole('heading', { level: 2 }).textContent).toMatch(/^Around Oct 22, 10:00\sAM$/);
  });
});
