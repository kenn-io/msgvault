import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { describe, expect, it, onTestFinished, vi } from 'vitest';
import { createAPIClient } from '../../api/client';
import { parseExploreURLState } from '../../explore/state.svelte';
import { TimelineController } from '../../timeline/controller.svelte';
import { entries, golden } from '../../timeline/fixtures';
import TimelineWorkspace from './TimelineWorkspace.svelte';

function setup(fetchFn: typeof fetch = vi.fn(async () => Response.json(golden()))) {
  const controller = new TimelineController(createAPIClient(fetchFn));
  onTestFinished(() => controller.destroy());
  const navigation = {
    onOpenMessage: vi.fn(),
    onOpenConversation: vi.fn(),
    onOpenPerson: vi.fn(),
    onOpenMeeting: vi.fn(),
  };
  const view = render(TimelineWorkspace, { controller, ...navigation });
  return { controller, fetchFn, ...navigation, ...view };
}

describe('TimelineWorkspace', () => {
  it('renders Day sections through the generated client', async () => {
    const { fetchFn } = setup();
    await screen.findByText('Authored daily note');
    for (const name of ['Open loops', 'Upcoming', 'Meetings', 'Conversations', 'Notes']) {
      expect(screen.getByRole('heading', { name })).toBeTruthy();
    }
    const request = vi.mocked(fetchFn).mock.calls[0]![0] as Request;
    expect(new URL(request.url).pathname).toBe('/api/v1/timeline');
    expect(new URL(request.url).searchParams.get('format')).toBe('json');
  });

  it('suppresses untrusted text and people when hidden_text is set', async () => {
    const value = golden();
    value.upcoming = [{ ...entries[0]!, hidden_text: true }];
    value.days = [];
    value.open_loops = [];
    setup(vi.fn(async () => Response.json(value)));
    const warning = await screen.findByText('Hidden text. Open the original message to inspect.');
    const row = warning.closest('article')!;
    expect(row.textContent).not.toContain('Planning meeting');
    expect(row.textContent).not.toContain('Alex Example');
  });

  it('renders snippets as escaped plain text', async () => {
    setup(vi.fn(async () => Response.json({ ...golden(), days: [], upcoming: [], open_loops: [], history: [entries[2]!] })));
    await screen.findByText('<img src=x onerror=alert(1)>');
    expect(document.querySelector('article img')).toBeNull();
  });

  it('reuses directory search and resolves 409 ambiguity candidates', async () => {
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input as Request;
      requests.push(request);
      const url = new URL(request.url);
      if (url.pathname === '/api/v1/people/directory') {
        return Response.json({
          people: [{
            id: 7,
            display_name: 'Alex Example',
            vcard_uid: 'example-7',
            revision: 1,
            carddav_bindings: [],
            categories: [],
            organizations: ['Example Org'],
            contact_state: 'active',
          }],
        });
      }
      if (url.searchParams.get('with') === 'Alex') {
        return Response.json({
          error: 'ambiguous_reference',
          message: 'Choose a person from candidates',
          candidates: [{
            person_id: 7,
            participant_id: 17,
            display_name: 'Alex Choice',
            address: 'alex@example.test',
          }],
        }, { status: 409 });
      }
      return Response.json(golden());
    });
    const { controller } = setup(fetchFn);
    await fireEvent.click(screen.getByRole('tab', { name: 'Person' }));
    await fireEvent.input(screen.getByRole('searchbox', { name: 'Find a person' }), { target: { value: 'Alex' } });
    await waitFor(() => expect((screen.getByRole('button', { name: 'Search people' }) as HTMLButtonElement).disabled).toBe(false));
    await fireEvent.click(screen.getByRole('button', { name: 'Search people' }));
    await screen.findByText('Alex Example');
    expect(requests.some((r) => new URL(r.url).pathname === '/api/v1/people/directory' && new URL(r.url).searchParams.get('q') === 'Alex')).toBe(true);
    await fireEvent.click(screen.getByRole('button', { name: 'Show person timeline' }));
    const candidate = await screen.findByRole('button', { name: /Alex Choice.*alex@example.test/ });
    await fireEvent.click(candidate);
    await waitFor(() => expect(controller.result).not.toBeNull());
    expect(new URL(requests.at(-1)!.url).searchParams.get('with')).toBe('person:7');
  });

  it.each(entries)('uses the exact $kind anchor_ref for Around', async (entry) => {
    const requests: Request[] = [];
    setup(vi.fn(async (input) => {
      requests.push(input as Request);
      return Response.json({ ...golden(), days: [], upcoming: [], open_loops: [], history: [entry] });
    }));
    await fireEvent.click(await screen.findByRole('button', { name: 'Around' }));
    await waitFor(() => expect(requests).toHaveLength(2));
    expect(new URL(requests[1]!.url).searchParams.get('around')).toBe(entry.anchor_ref);
    expect(screen.getByRole('tab', { name: 'Around' }).getAttribute('aria-selected')).toBe('true');
  });

  it.each([{ before: 0, after: 0 }, { before: 2, after: 3 }])('sends numeric neighbor inputs $before/$after without replacing zero', async ({ before, after }) => {
    const requests: Request[] = [];
    setup(vi.fn(async (input) => {
      requests.push(input as Request);
      return Response.json(golden());
    }));
    await screen.findByText('Authored daily note');
    await fireEvent.click(screen.getByRole('tab', { name: 'Around' }));
    const beforeInput = screen.getByRole('spinbutton', { name: 'Before' }) as HTMLInputElement;
    const afterInput = screen.getByRole('spinbutton', { name: 'After' }) as HTMLInputElement;
    expect(beforeInput.value).toBe('5');
    expect(afterInput.value).toBe('5');
    await fireEvent.input(screen.getByRole('textbox', { name: 'Anchor' }), { target: { value: 'msg:14' } });
    await fireEvent.input(beforeInput, { target: { value: String(before) } });
    await fireEvent.input(afterInput, { target: { value: String(after) } });
    await fireEvent.click(screen.getByRole('button', { name: 'Show around' }));
    await waitFor(() => expect(requests).toHaveLength(2));
    const query = new URL(requests[1]!.url).searchParams;
    expect(query.get('around')).toBe('msg:14');
    expect(query.get('before')).toBe(String(before));
    expect(query.get('after')).toBe(String(after));
  });

  it('shows omitted sections and truncation only when present', async () => {
    const withWarnings = { ...golden(), omitted_sections: ['meetings', 'upcoming'], truncated: true };
    const { controller } = setup(vi.fn<typeof fetch>()
      .mockResolvedValueOnce(Response.json(withWarnings))
      .mockResolvedValueOnce(Response.json(golden())));
    const omitted = await screen.findByLabelText('Omitted timeline sections');
    expect(omitted.textContent).toContain('meetings, upcoming');
    expect(screen.getByText(/Capped to per-section limits/)).toBeTruthy();
    await controller.load({ mode: 'day' });
    await waitFor(() => expect(screen.queryByLabelText('Omitted timeline sections')).toBeNull());
    expect(screen.queryByText(/Capped to per-section limits/)).toBeNull();
  });

  it('routes entries to the existing reader, conversation, person, and meeting paths', async () => {
    const { onOpenMessage, onOpenConversation, onOpenPerson, onOpenMeeting } = setup(vi.fn(async () =>
      Response.json({ ...golden(), days: [], upcoming: [], open_loops: [], history: [entries[0]!, entries[1]!, entries[2]!] })));
    const messageRow = await screen.findByRole('article', { name: 'message msg:14' });
    const read = within(messageRow).getByRole('link', { name: 'Open message' });
    expect(read.getAttribute('href')).toBe('/messages/14');
    await fireEvent.click(read);
    expect(onOpenMessage).toHaveBeenCalledWith(14);

    const burstRow = screen.getByRole('article', { name: 'burst conv:3' });
    const thread = within(burstRow).getByRole('link', { name: 'Open conversation' });
    expect(parseExploreURLState(new URL(thread.getAttribute('href')!, document.baseURI).search).selectedRow).toBe('conversation:3');
    await fireEvent.click(thread);
    expect(onOpenConversation).toHaveBeenCalledWith(3, 13);

    await fireEvent.click(within(messageRow).getByRole('link', { name: 'Alex Example' }));
    expect(onOpenPerson).toHaveBeenCalledWith(7);

    const meetingRow = screen.getByRole('article', { name: 'meeting evt:1@20261022T100000Z' });
    const meeting = within(meetingRow).getByRole('link', { name: 'Open meeting' });
    expect(meeting.getAttribute('href')).toBe('/messages/11');
    await fireEvent.click(meeting);
    expect(onOpenMeeting).toHaveBeenCalledWith(11);
  });

  it('opens the original message when a calendar meeting has no linked transcript', async () => {
    const unlinked = {
      ...entries[0]!,
      meeting: { ...entries[0]!.meeting!, linked_transcript_ids: [] },
      open: [entries[0]!.open[0]!],
    };
    const { onOpenMessage } = setup(vi.fn(async () =>
      Response.json({ ...golden(), days: [], upcoming: [], open_loops: [], history: [unlinked] })));
    const row = await screen.findByRole('article', { name: `meeting ${unlinked.ref}` });
    const original = within(row).getByRole('link', { name: 'Open original message' });
    expect(original.getAttribute('href')).toBe('/messages/1');
    await fireEvent.click(original);
    expect(onOpenMessage).toHaveBeenCalledWith(1);
  });

  it('restarts people search after remounting so Load more people still works', async () => {
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input as Request;
      requests.push(request);
      const url = new URL(request.url);
      if (url.pathname === '/api/v1/people/directory') {
        if (url.searchParams.get('cursor') === 'page-2') {
          return Response.json({
            people: [{
              id: 8,
              display_name: 'Jordan Second',
              vcard_uid: 'example-8',
              revision: 1,
              carddav_bindings: [],
              categories: [],
              organizations: [],
              contact_state: 'active',
            }],
          });
        }
        return Response.json({
          people: [{
            id: 7,
            display_name: 'Alex First',
            vcard_uid: 'example-7',
            revision: 1,
            carddav_bindings: [],
            categories: [],
            organizations: [],
            contact_state: 'active',
          }],
          next_cursor: 'page-2',
        });
      }
      return Response.json(golden());
    });
    const controller = new TimelineController(createAPIClient(fetchFn));
    onTestFinished(() => controller.destroy());

    const firstMount = render(TimelineWorkspace, { controller });
    await fireEvent.click(screen.getByRole('tab', { name: 'Person' }));
    await screen.findByText('Alex First');
    await fireEvent.click(screen.getByRole('button', { name: 'Alex First' }));
    await waitFor(() => expect(controller.result).not.toBeNull());

    firstMount.unmount();
    render(TimelineWorkspace, { controller });
    const loadMore = await screen.findByRole('button', { name: 'Load more people' });
    await fireEvent.click(loadMore);
    await screen.findByText('Jordan Second');
    expect(requests.some((r) => new URL(r.url).pathname === '/api/v1/people/directory' && new URL(r.url).searchParams.get('cursor') === 'page-2')).toBe(true);
  });

  it('formats all-day meetings using their calendar date without shifting backward in western timezones', async () => {
    const allDayMeeting = {
      ...entries[0]!,
      time: '2026-10-22T00:00:00Z',
      meeting: {
        ...entries[0]!.meeting!,
        all_day: true,
        start: '2026-10-22T00:00:00Z',
        end: '2026-10-23T00:00:00Z',
        start_date: '2026-10-22',
      },
    };
    const value = {
      ...golden(),
      timezone: 'America/Los_Angeles',
      open_loops: [],
      upcoming: [],
      days: [{ date: '2026-10-22', meetings: [allDayMeeting], bursts: [], notes: [] }],
    };
    setup(vi.fn(async () => Response.json(value)));
    const row = await screen.findByRole('article', { name: `meeting ${allDayMeeting.ref}` });
    const timeEl = row.querySelector('time');
    expect(timeEl?.getAttribute('datetime')).toBe('2026-10-22');
    expect(timeEl?.textContent).toContain('22');
    expect(timeEl?.textContent).not.toContain('21');
  });
});
