import { disabledTaskLookup, taskLookup } from '../tasks/fixtures.test-support';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { mount, tick, unmount } from 'svelte';
import { fromStore, writable } from 'svelte/store';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { createCaptureClient } from '../../telemetry/capture.test-support';
import ConversationView from './ConversationView.svelte';

const telemetryEvents: unknown[] = [];
const telemetryRequests: Promise<void>[] = [];
beforeEach(() => { telemetryEvents.length = 0; telemetryRequests.length = 0; });
afterEach(() => { vi.useRealTimers(); vi.restoreAllMocks(); });
function mockOffsetTop(getter: (this: HTMLElement) => number) {
  vi.spyOn(HTMLElement.prototype, 'offsetTop', 'get').mockImplementation(getter);
}
const createAPIClient = (fetchFn: typeof fetch) => createCaptureClient(async (input, init) => {
  const path = new URL((input as Request).url).pathname;
  if (path === '/api/v1/integrations/tasks/status') return Response.json({ state: 'disabled', message: 'Task integration is disabled.' });
  const lookup = /^\/api\/v1\/messages\/(\d+)\/tasks$/.exec(path);
  if (lookup) return Response.json(disabledTaskLookup(Number(lookup[1])));
  return fetchFn(input, init);
}, telemetryEvents, telemetryRequests);
function message(id: number, type = 'email') {
  return {
    id,
    conversation_id: 7,
    subject: `Message subject ${id}`,
    message_type: type,
    from: 'alice@example.com',
    to: ['bob@example.com'],
    sent_at: `2026-01-0${id}T12:00:00Z`,
    snippet: `Preview ${id}`,
    labels: [],
    has_attachments: false,
    size_bytes: 10,
    body: `Body ${id}`,
    body_html: `<p>Body ${id}</p>`,
    attachments: []
  };
}

function omittedMessage(id: number) {
  return { ...message(id), body: '', body_html: '', body_omitted: true };
}

describe('ConversationView', () => {
  it.each([{ type: 'email', hasGap: true }, { type: 'calendar_event', hasGap: false }])('shows a gap between $type cards: $hasGap', async ({ type, hasGap }) => {
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({
      id: 7, anchor_id: 1, messages: [message(1, type), message(2, type)],
      has_before: false, has_after: false, total: 2
    }));
    render(ConversationView, { client: createAPIClient(fetchFn), conversationId: 7, anchorId: 1, titleAnchorId: 1 });
    await screen.findByRole('article', { name: 'Message 1' });
    expect(Boolean(screen.queryByText('1 day later'))).toBe(hasGap);
  });

  it('loads the selected omitted message while it stays collapsed', async () => {
    const fetchFn = vi.fn<typeof fetch>(async input => {
      const path = new URL((input as Request).url).pathname;
      if (path === '/api/v1/messages/1') return Response.json({ ...message(1), tab_title: 'Selected title' });
      return Response.json({ id: 7, anchor_id: 2, messages: [omittedMessage(1), message(2), omittedMessage(3)], has_before: false, has_after: false, total: 3 });
    });
    render(ConversationView, { client: createAPIClient(fetchFn), conversationId: 7, anchorId: 2, titleAnchorId: 1 });
    await screen.findByRole('article', { name: 'Message 2' });
    await waitFor(() => expect(fetchFn.mock.calls.some(([input]) => new URL((input as Request).url).pathname === '/api/v1/messages/1')).toBe(true));
    expect(screen.getByRole('button', { name: /Preview 1/ })).toBeTruthy();
    expect(screen.queryByRole('article', { name: 'Message 1' })).toBeNull();
    expect(fetchFn.mock.calls.some(([input]) => new URL((input as Request).url).pathname === '/api/v1/messages/3')).toBe(false);
  });

  it('keeps the selected title while its detail reloads with a new window', async () => {
    const detailRequests: Array<(response: Response) => void> = [];
    const fetchFn = vi.fn<typeof fetch>(async input => {
      const url = new URL((input as Request).url);
      if (url.pathname === '/api/v1/messages/1') return new Promise<Response>(resolve => { detailRequests.push(resolve); });
      const anchor = Number(url.searchParams.get('anchor'));
      const anchorMessage = { ...message(anchor), tab_title: `Title ${anchor}` };
      return Response.json({ id: 7, anchor_id: anchor, messages: anchor === 2 ? [anchorMessage] : [message(1), anchorMessage], has_before: false, has_after: false, total: 3 });
    });
    const anchor = writable(2);
    const currentAnchor = fromStore(anchor);
    let title = '';
    const target = document.createElement('div');
    document.body.append(target);
    const component = mount(ConversationView, { target, props: {
      client: createAPIClient(fetchFn), conversationId: 7,
      get anchorId() { return currentAnchor.current; }, titleAnchorId: 1,
      get anchorTitle() { return title; }, set anchorTitle(value: string) { title = value; }
    } });
    try {
      await waitFor(() => expect(title).toBe('Title 2'));
      anchor.set(3);
      await waitFor(() => expect(detailRequests).toHaveLength(1));
      expect(title).toBe('');
      detailRequests[0]!(Response.json({ ...message(1), tab_title: 'Selected title' }));
      await waitFor(() => expect(title).toBe('Selected title'));
      anchor.set(4);
      await waitFor(() => expect(detailRequests).toHaveLength(2));
      expect(title).toBe('Selected title');
    } finally {
      for (const release of detailRequests) release(Response.json({ ...message(1), tab_title: 'Selected title' }));
      await unmount(component);
      target.remove();
    }
  });

  it('loads the thread with the anchor expanded and the rest as one-line collapsed cards', async () => {
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      return Response.json({
        id: 7, anchor_id: 2, messages: [message(1), message(2), message(3)],
        has_before: false, has_after: false, total: 3
      });
    });

    render(ConversationView, {
      props: { client: createAPIClient(fetchFn), conversationId: 7, anchorId: 2, titleAnchorId: 2 }
    });

    const anchorCard = await screen.findByRole('article', { name: 'Message 2' });
    expect(anchorCard.getAttribute('aria-current')).toBe('true');
    expect(anchorCard.textContent).toContain('alice@example.com');
    expect(anchorCard.textContent).toContain('to bob@example.com');
    expect(screen.getByRole('button', { name: /Preview 1/ })).toBeTruthy();
    expect(screen.getByRole('button', { name: /Preview 3/ })).toBeTruthy();
    expect(screen.queryByRole('article', { name: 'Message 1' })).toBeNull();
    const url = new URL(requests[0]!.url);
    expect(url.pathname).toBe('/api/v1/conversations/7');
    expect(url.searchParams.get('anchor')).toBe('2');
  });

  it('opens chat and mail participants from API identities', async () => {
    const onOpenPerson = vi.fn();
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({
      id: 7, anchor_id: 2,
      messages: [
        { ...message(2, 'whatsapp'), from: '', from_participant_id: 11, is_from_me: true, to: ['You', 'Chat recipient'], to_participants: [{ display: 'You', participant_id: 11 }, { display: 'Chat recipient', participant_id: 33 }] },
        { ...message(3, 'whatsapp'), from: 'Chat sender', from_participant_id: 22 }
      ],
      has_before: false, has_after: false, total: 2
    }));
    const chat = render(ConversationView, { client: createAPIClient(fetchFn), conversationId: 7, anchorId: 2, titleAnchorId: 2, onOpenPerson });

    await screen.findByRole('article', { name: /^Message 2 from / });
    expect(screen.getByRole('article', { name: /^Message 3 from / }).textContent).toContain('Body 3');
    const header = screen.getByRole('banner');
    await fireEvent.click(within(header).getByRole('button', { name: 'Chat sender' }));
    expect(onOpenPerson).toHaveBeenCalledWith(22);
    expect(within(header).queryByRole('button', { name: 'You' })).toBeNull();
    await fireEvent.click(within(header).getByRole('button', { name: 'Chat recipient' }));
    expect(onOpenPerson).toHaveBeenCalledWith(33);
    chat.unmount();
    onOpenPerson.mockClear();

    const mailFetch = vi.fn<typeof fetch>(async () => Response.json({
      id: 7, anchor_id: 2,
      messages: [
        { ...message(2), from: '', from_participant_id: 11, is_from_me: true },
        { ...message(3), from: 'Mail sender', from_participant_id: 22, to: ['Mail recipient'], to_participants: [{ display: 'Mail recipient', participant_id: 33 }] }
      ],
      has_before: false, has_after: false, total: 2
    }));
    render(ConversationView, { client: createAPIClient(mailFetch), conversationId: 7, anchorId: 2, titleAnchorId: 2, onOpenPerson });

    const ownCard = await screen.findByRole('article', { name: 'Message 2' });
    expect(ownCard.textContent).toContain('You');
    expect(within(ownCard).queryByRole('button', { name: 'You' })).toBeNull();
    expect(ownCard.textContent).not.toContain('Unknown sender');
    await fireEvent.click(screen.getByRole('button', { name: /Preview 3/ }));
    const incomingCard = screen.getByRole('article', { name: 'Message 3' });
    await fireEvent.click(within(incomingCard).getByRole('button', { name: 'Mail sender' }));
    expect(onOpenPerson).toHaveBeenNthCalledWith(1, 22);
    await fireEvent.click(within(incomingCard).getByRole('button', { name: 'Mail recipient' }));
    expect(onOpenPerson).toHaveBeenNthCalledWith(2, 33);
  });

  it.each([['mms', true], ['slack', false], ['email', false]])('renders an sms and %s conversation as chat bubbles: %s', async (second, isChat) => {
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({
      id: 7, anchor_id: 2, messages: [message(1, 'sms'), message(2, second)], has_before: false, has_after: false, total: 2
    }));
    render(ConversationView, { client: createAPIClient(fetchFn), conversationId: 7, anchorId: 2, titleAnchorId: 2 });
    if (isChat) {
      expect(await screen.findByRole('banner')).toBeTruthy();
      expect(screen.getByRole('article', { name: /^Message 1 from / }).textContent).toContain('Body 1');
      expect(screen.queryByRole('button', { name: /Preview 1/ })).toBeNull();
    } else {
      expect(await screen.findByRole('button', { name: /Preview 1/ })).toBeTruthy();
      expect(screen.queryByRole('banner')).toBeNull();
    }
  });

  it('retries a failed chat bubble body load', async () => {
    let bodyRequests = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const url = new URL((input as Request).url);
      if (url.pathname === '/api/v1/messages/2') {
        bodyRequests += 1;
        if (bodyRequests === 1) return Response.json({ error: 'internal_error', message: 'Failed to retrieve message' }, { status: 500 });
        return Response.json({ ...message(2, 'whatsapp'), body: 'Recovered body 2', body_html: '' });
      }
      return Response.json({ id: 7, anchor_id: 2, messages: [{ ...omittedMessage(2), message_type: 'whatsapp' }], has_before: false, has_after: false, total: 1 });
    });
    render(ConversationView, { client: createAPIClient(fetchFn), conversationId: 7, anchorId: 2, titleAnchorId: 2 });
    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('Failed to retrieve message');
    await fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    await screen.findByText('Recovered body 2');
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('keeps the reading position when earlier messages join the first bubble run', async () => {
    const chat = (id: number) => ({ ...message(id, 'whatsapp'), sent_at: `2026-01-05T12:0${id}:00Z` });
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const url = new URL((input as Request).url);
      if (url.searchParams.get('before') === '25' && url.searchParams.get('after') === '0') {
        return Response.json({ id: 7, anchor_id: 2, messages: [chat(1), chat(2)], has_before: false, has_after: false, total: 2 });
      }
      return Response.json({ id: 7, anchor_id: 2, messages: [chat(2)], has_before: true, has_after: false, total: 2 });
    });
    // Message 2 sits 50px lower once message 1 is above it; a detached element reports 0, as in a browser.
    mockOffsetTop(function () {
      if (!this.isConnected) return 0;
      const id = Number(this.getAttribute('data-message-id') ?? 0);
      return id * 100 + (id === 2 && document.querySelector('[data-message-id="1"]') ? 50 : 0);
    });
    render(ConversationView, { client: createAPIClient(fetchFn), conversationId: 7, anchorId: 2, titleAnchorId: 2 });
    await screen.findByRole('article', { name: /^Message 2 from / });
    const scroller = screen.getByRole('region', { name: 'Conversation thread' });
    await waitFor(() => expect(scroller.scrollTop).toBe(2 * 100 - 8));
    scroller.scrollTop = 70;
    await fireEvent.click(screen.getByRole('button', { name: 'Load earlier messages' }));
    await screen.findByRole('article', { name: /^Message 1 from / });
    await waitFor(() => expect(scroller.scrollTop).toBe(120));
  });

  it('leaves the thread where it is when a clicked bubble becomes the anchor', async () => {
    mockOffsetTop(function () { return Number(this.getAttribute('data-message-id') ?? 0) * 100; });
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({
      id: 7, anchor_id: 2, messages: [message(1, 'whatsapp'), message(2, 'whatsapp'), message(3, 'whatsapp')],
      has_before: false, has_after: false, total: 3
    }));
    const props = { client: createAPIClient(fetchFn), conversationId: 7, anchorId: 2, titleAnchorId: 2 };
    const onAnchorChange = vi.fn();
    const rendered = render(ConversationView, { ...props, onAnchorChange });
    const bubble = await screen.findByRole('article', { name: /^Message 3 from / });
    const scroller = screen.getByRole('region', { name: 'Conversation thread' });
    await waitFor(() => expect(scroller.scrollTop).toBe(2 * 100 - 8));

    scroller.scrollTop = 70;
    await fireEvent.click(bubble);
    expect(onAnchorChange).toHaveBeenCalledWith(3);
    await rendered.rerender({ ...props, anchorId: 3, onAnchorChange });
    await tick();
    expect(scroller.scrollTop).toBe(70);
  });

  it('passes the draft mark from the window to the card', async () => {
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({
      id: 7, anchor_id: 1, messages: [{ ...message(1), is_draft: true }],
      has_before: false, has_after: false, total: 1
    }));
    render(ConversationView, { client: createAPIClient(fetchFn), conversationId: 7, anchorId: 1, titleAnchorId: 1 });
    expect(await screen.findByText('Draft')).toBeTruthy();
  });

  it('marks a message the window reports as deleted at the source', async () => {
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({
      id: 7, anchor_id: 1, messages: [{ ...message(1), deleted_at: '2026-02-01T00:00:00Z' }],
      has_before: false, has_after: false, total: 1
    }));
    render(ConversationView, { client: createAPIClient(fetchFn), conversationId: 7, anchorId: 1, titleAnchorId: 1 });
    expect(await screen.findByText('Deleted from source')).toBeTruthy();
  });

  it.each([true, false])('refreshes the source deletion mark when loading an omitted body (deleted: %s)', async (deleted) => {
    const timestamp = '2026-02-01T00:00:00Z';
    const fetchFn = vi.fn<typeof fetch>(async input => {
      if (new URL((input as Request).url).pathname === '/api/v1/messages/1') {
        return Response.json({ ...message(1), body_html: '', deleted_at: deleted ? timestamp : undefined });
      }
      return Response.json({
        id: 7, anchor_id: 2, messages: [{ ...omittedMessage(1), deleted_at: deleted ? undefined : timestamp }, message(2)],
        has_before: false, has_after: false, total: 2
      });
    });
    render(ConversationView, { client: createAPIClient(fetchFn), conversationId: 7, anchorId: 2, titleAnchorId: 2 });
    await fireEvent.click(await screen.findByRole('button', { name: /Preview 1/ }));
    const card = within(await screen.findByRole('article', { name: 'Message 1' }));
    await card.findByText('Body 1');
    expect(Boolean(card.queryByText('Deleted from source'))).toBe(deleted);
  });

  it('passes linked message IDs from the window to the card', async () => {
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({
      id: 7, anchor_id: 1, messages: [{ ...message(1), linked_message_ids: [8] }],
      has_before: false, has_after: false, total: 1
    }));
    render(ConversationView, { client: createAPIClient(fetchFn), conversationId: 7, anchorId: 1, titleAnchorId: 1 });
    const link = await screen.findByRole('link', { name: 'Linked message 8' });
    expect(link.getAttribute('href')).toBe('/messages/8');
  });

  it('shows linked message IDs on an active imported chat message', async () => {
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({
      id: 7, anchor_id: 1, messages: [{ ...message(1, 'whatsapp'), linked_message_ids: [8] }],
      has_before: false, has_after: false, total: 1
    }));
    render(ConversationView, { client: createAPIClient(fetchFn), conversationId: 7, anchorId: 1, titleAnchorId: 1 });
    const link = await screen.findByRole('link', { name: 'Linked message 8' });
    expect(link.getAttribute('href')).toBe('/messages/8');
  });

  it('sends optional start/end bounds when scoping to a chat burst day', async () => {
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      return Response.json({
        id: 7, anchor_id: 2, messages: [message(2)], has_before: false, has_after: false, total: 1
      });
    });

    render(ConversationView, {
      props: {
        client: createAPIClient(fetchFn), conversationId: 7, anchorId: 2, titleAnchorId: 2,
        start: '2026-07-19T00:00:00.000Z', end: '2026-07-20T00:00:00.000Z'
      }
    });

    await screen.findByRole('article', { name: 'Message 2' });
    const url = new URL(requests[0]!.url);
    expect(url.searchParams.get('start')).toBe('2026-07-19T00:00:00.000Z');
    expect(url.searchParams.get('end')).toBe('2026-07-20T00:00:00.000Z');
  });

  it('switches an expanded message to plain text through its overflow control', async () => {
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({
      id: 7, anchor_id: 2, messages: [message(2)], has_before: false, has_after: false, total: 1
    }));
    render(ConversationView, {
      props: { client: createAPIClient(fetchFn), conversationId: 7, anchorId: 2, titleAnchorId: 2 }
    });

    await screen.findByRole('article', { name: 'Message 2' });
    await fireEvent.click(screen.getByRole('button', { name: /^More actions for alice@example.com on Jan 2/ }));
    await fireEvent.click(screen.getByRole('menuitem', { name: 'Show plain text' }));
    expect(screen.getByText('Body 2')).toBeDefined();
  });

  it('expands additional messages inline without refetching and reports the anchor change', async () => {
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({ id: 7, anchor_id: 2, messages: [message(1), message(2)], has_before: false, has_after: false, total: 2 }));
    const onAnchorChange = vi.fn();
    render(ConversationView, { client: createAPIClient(fetchFn), conversationId: 7, anchorId: 2, titleAnchorId: 2, onAnchorChange });
    await screen.findByRole('article', { name: 'Message 2' });
    await fireEvent.click(screen.getByRole('button', { name: /Preview 1/ }));
    expect(await screen.findByRole('article', { name: 'Message 1' })).toBeTruthy();
    expect(screen.getByRole('article', { name: 'Message 2' })).toBeTruthy();
    expect(onAnchorChange).toHaveBeenCalledWith(1);
    expect(fetchFn.mock.calls.filter(([input]) => (input as Request).url.includes('/conversations/'))).toHaveLength(1);
  });

  it.each([
    { state: 'disabled', cached: true },
    { state: 'unreachable', cached: true },
    { state: 'unreachable', cached: false },
  ])('shares pending Tasks probes and one $state notice with cached=$cached', async ({ state, cached }) => {
    const lookedUp: number[] = [];
    let releaseStatus!: () => void;
    const statusPending = new Promise<void>(resolve => { releaseStatus = resolve; });
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL((input as Request).url).pathname;
      if (path.endsWith('/tasks/status')) {
        await statusPending;
        return Response.json({ state, message: state === 'disabled' ? 'Task integration is disabled.' : 'Task service is unreachable.' });
      }
      const taskMessage = /^\/api\/v1\/messages\/(\d+)\/tasks$/.exec(path);
      if (taskMessage) { lookedUp.push(Number(taskMessage[1])); return Response.json(taskLookup({ state: state === 'unreachable' ? 'unavailable' : state, complete: false, tasks: cached ? [{ id: `task-${taskMessage[1]}`, title: `Linked task ${taskMessage[1]}` }] : [] }, Number(taskMessage[1]))); }
      return Response.json({
        id: 7, anchor_id: 2, messages: [message(1), message(2)],
        has_before: false, has_after: false, total: 2
      });
    });
    const client = createCaptureClient(fetchFn, telemetryEvents, telemetryRequests);
    const view = render(ConversationView, {
      props: { client, conversationId: 7, anchorId: 2, titleAnchorId: 2 }
    });

    await screen.findByRole('article', { name: 'Message 2' });
    await fireEvent.click(screen.getByRole('button', { name: /Preview 1/ }));
    releaseStatus();

    await waitFor(() => expect(lookedUp.sort()).toEqual([1, 2]));
    await waitFor(() => expect(screen.queryByText('Loading linked tasks…')).toBeNull());
    if (state === 'disabled') await waitFor(() => expect(screen.getAllByRole('button', { name: 'Set up' })).toHaveLength(1));
    else expect(screen.getAllByText('Task integration unreachable: Task service is unreachable.')).toHaveLength(1);
    expect(fetchFn.mock.calls.filter(([input]) => (input as Request).url.endsWith('/tasks/status'))).toHaveLength(1);
    view.unmount();
  });

  it.each(['ready', 'HTTP 500', 'rejected fetch', 'unreachable'])('updates every card after the latest Tasks status probe returns %s', async (latest) => {
    const recovered = latest === 'ready';
    let statusCalls = 0;
    const client = createCaptureClient(async (input) => {
      const path = new URL((input as Request).url).pathname;
      if (path.endsWith('/tasks/status')) {
        if (++statusCalls === 1) return Response.json({ state: recovered ? 'unreachable' : 'ready', project: 'example', message: 'Task service is unreachable.' });
        if (latest === 'ready') return Response.json({ state: 'ready', project: 'example' });
        if (statusCalls > 2) return Response.json({ state: 'ready', project: 'example' });
        if (latest === 'unreachable') return Response.json({ state: 'unreachable', message: 'Task service is unreachable.' });
        if (latest === 'rejected fetch') throw new Error('Tasks status could not be read.');
        return Response.json({ message: 'Tasks status could not be read.' }, { status: 500 });
      }
      const lookup = /messages\/(\d+)\/tasks$/.exec(path);
      if (lookup) return Response.json(taskLookup({ state: recovered && lookup[1] === '1' ? 'unavailable' : 'ready', complete: !recovered, tasks: [{ id: `task-${lookup[1]}`, title: `Cached task ${lookup[1]}` }] }, Number(lookup[1])));
      return Response.json({ id: 7, anchor_id: 1, messages: [message(1), message(2)], has_before: false, has_after: false, total: 2 });
    }, telemetryEvents, telemetryRequests);
    render(ConversationView, { client, conversationId: 7, anchorId: 1, titleAnchorId: 1 });
    await screen.findByText('Cached task 1');
    await fireEvent.click(screen.getByRole('button', { name: /Preview 2/ }));
    expect(await screen.findByText('Cached task 2')).toBeDefined();
    expect(screen.getByText('Cached task 1')).toBeDefined();
    expect(statusCalls).toBe(2);
    const owner = within(screen.getByRole('article', { name: 'Message 1' }));
    if (recovered) {
      expect(owner.getByRole('alert')).toBeDefined();
    } else {
      expect(owner.getByRole('alert').textContent).toContain(latest === 'unreachable'
        ? 'Task integration unreachable: Task service is unreachable.'
        : 'Task integration unreachable: Tasks status could not be read.');
    }
    await fireEvent.click(screen.getByRole('button', { name: /^More actions for alice@example.com on Jan 2/ }));
    await fireEvent.click(screen.getByRole('menuitem', { name: 'Add to task…' }));
    expect(await screen.findByRole('dialog', { name: 'Add to task' })).toBeDefined();
    await waitFor(() => expect(statusCalls).toBe(3));
  });

  it('collapses an expanded message back to its one-line card', async () => {
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({
      id: 7, anchor_id: 2, messages: [message(1), message(2)],
      has_before: false, has_after: false, total: 2
    }));
    render(ConversationView, {
      props: { client: createAPIClient(fetchFn), conversationId: 7, anchorId: 2, titleAnchorId: 2 }
    });

    await screen.findByRole('article', { name: 'Message 2' });
    await fireEvent.click(screen.getByRole('button', { name: /Collapse message 2/ }));
    expect(screen.queryByRole('article', { name: 'Message 2' })).toBeNull();
    expect(screen.getByRole('button', { name: /Preview 2/ })).toBeTruthy();
    expect(fetchFn).toHaveBeenCalledTimes(1);
  });

  it('scrolls the requested anchor into view on an anchor change within the loaded window', async () => {
    // jsdom reports offsetTop as 0 everywhere; derive it from the message id
    // so revealAnchor's scroll target is observable per card.
    mockOffsetTop(function () { return Number(this.getAttribute('data-message-id') ?? 0) * 100; });
    const fetchFn = vi.fn<typeof fetch>(async input => {
      if (new URL((input as Request).url).pathname === '/api/v1/messages/3') return Response.json(message(3));
      return Response.json({
        id: 7, anchor_id: 2, messages: [message(1), message(2), message(3)],
        has_before: false, has_after: false, total: 3
      });
    });
    const client = createAPIClient(fetchFn);
    const rendered = render(ConversationView, {
      props: { client, conversationId: 7, anchorId: 2, titleAnchorId: 2 }
    });
    await screen.findByRole('article', { name: 'Message 2' });
    const scroller = screen.getByRole('region', { name: 'Conversation thread' });
    await waitFor(() => expect(scroller.scrollTop).toBe(2 * 100 - 8));

    scroller.scrollTop = 0;
    await rendered.rerender({ client, conversationId: 7, anchorId: 3, titleAnchorId: 3 });

    expect(await screen.findByRole('article', { name: 'Message 3' })).toBeTruthy();
    await waitFor(() => expect(scroller.scrollTop).toBe(3 * 100 - 8));
    await waitFor(() => expect(fetchFn.mock.calls.map(([input]) => new URL((input as Request).url).pathname)).toEqual([
      '/api/v1/conversations/7',
      '/api/v1/messages/3'
    ]));
  });

  it('refetches only when the requested anchor falls outside the loaded window', async () => {
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      const anchor = Number(new URL(request.url).searchParams.get('anchor'));
      return Response.json({
        id: 7, anchor_id: anchor,
        messages: anchor > 90 ? [message(anchor % 10), { ...message(9), id: anchor }] : [message(1), message(2)],
        has_before: false, has_after: false, total: 2
      });
    });
    const client = createAPIClient(fetchFn);
    const rendered = render(ConversationView, {
      props: { client, conversationId: 7, anchorId: 2, titleAnchorId: 2 }
    });
    await screen.findByRole('article', { name: 'Message 2' });

    await rendered.rerender({ client, conversationId: 7, anchorId: 99, titleAnchorId: 99 });
    await waitFor(() => expect(requests).toHaveLength(2));
    expect(new URL(requests[1]!.url).searchParams.get('anchor')).toBe('99');
    expect(await screen.findByRole('article', { name: 'Message 99' })).toBeTruthy();
  });

  it('hides the previous thread while a different conversation loads', async () => {
    const pending = new Map<number, (response: Response) => void>();
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const conversation = Number(new URL(request.url).pathname.split('/').at(-1));
      return await new Promise<Response>((resolve) => {
        pending.set(conversation, resolve);
      });
    });
    const client = createAPIClient(fetchFn);
    const rendered = render(ConversationView, {
      props: { client, conversationId: 7, anchorId: 2, titleAnchorId: 2 }
    });
    await waitFor(() => expect(pending.get(7)).toBeDefined());
    pending.get(7)!(Response.json({
      id: 7, anchor_id: 2, messages: [message(1), message(2)],
      has_before: false, has_after: false, total: 2
    }));
    await screen.findByRole('article', { name: 'Message 2' });

    await rendered.rerender({ client, conversationId: 8, anchorId: 80, titleAnchorId: 80 });
    await waitFor(() => expect(pending.get(8)).toBeDefined());

    // The stale thread disappears immediately; loading is shown while B pends.
    expect(screen.queryByRole('article', { name: 'Message 2' })).toBeNull();
    expect(screen.queryByRole('button', { name: /Preview 1/ })).toBeNull();
    expect(screen.getByRole('status').textContent).toContain('Loading conversation');

    pending.get(8)!(Response.json({
      id: 8, anchor_id: 80, messages: [{ ...message(9), id: 80 }],
      has_before: false, has_after: false, total: 1
    }));
    expect(await screen.findByRole('article', { name: 'Message 80' })).toBeTruthy();
  });

  it('ignores a late response from an abandoned conversation after navigating away', async () => {
    const pending = new Map<number, (response: Response) => void>();
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const conversation = Number(new URL(request.url).pathname.split('/').at(-1));
      return await new Promise<Response>((resolve) => {
        pending.set(conversation, resolve);
      });
    });
    const client = createAPIClient(fetchFn);
    const rendered = render(ConversationView, {
      props: { client, conversationId: 7, anchorId: 2, titleAnchorId: 2 }
    });
    await waitFor(() => expect(pending.get(7)).toBeDefined());

    await rendered.rerender({ client, conversationId: 8, anchorId: 80, titleAnchorId: 80 });
    await waitFor(() => expect(pending.get(8)).toBeDefined());
    pending.get(8)!(Response.json({
      id: 8, anchor_id: 80, messages: [{ ...message(9), id: 80 }],
      has_before: false, has_after: false, total: 1
    }));
    await screen.findByRole('article', { name: 'Message 80' });

    pending.get(7)!(Response.json({
      id: 7, anchor_id: 2, messages: [message(1), message(2)],
      has_before: false, has_after: false, total: 2
    }));
    await new Promise((resolve) => setTimeout(resolve, 0));

    expect(screen.getByRole('article', { name: 'Message 80' })).toBeTruthy();
    expect(screen.queryByRole('article', { name: 'Message 2' })).toBeNull();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('aborts a superseded window load and ignores stale resolve or reject settlements', async () => {
    const pending = new Map<number, {
      request: Request;
      resolve: (response: Response) => void;
      reject: (error: unknown) => void;
    }>();
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const anchor = Number(new URL(request.url).searchParams.get('anchor'));
      if (anchor === 2) return Response.json({
        id: 7, anchor_id: 2, messages: [message(1), message(2), message(3)],
        has_before: false, has_after: false, total: 3
      });
      return await new Promise<Response>((resolve, reject) => {
        pending.set(anchor, { request, resolve, reject });
      });
    });
    const client = createAPIClient(fetchFn);
    const rendered = render(ConversationView, {
      props: { client, conversationId: 7, anchorId: 2, titleAnchorId: 2 }
    });
    await screen.findByRole('article', { name: 'Message 2' });

    await rendered.rerender({ client, conversationId: 7, anchorId: 98, titleAnchorId: 98 });
    await waitFor(() => expect(pending.get(98)).toBeDefined());
    await rendered.rerender({ client, conversationId: 7, anchorId: 99, titleAnchorId: 99 });
    await waitFor(() => expect(pending.get(99)).toBeDefined());

    expect(pending.get(98)?.request.signal.aborted).toBe(true);
    pending.get(99)?.resolve(Response.json({
      id: 7, anchor_id: 99, messages: [message(1), { ...message(9), id: 99 }],
      has_before: false, has_after: false, total: 2
    }));
    pending.get(98)?.reject(new TypeError('stale network failure'));

    expect(await screen.findByRole('article', { name: 'Message 99' })).toBeTruthy();
    expect(screen.queryByRole('alert')).toBeNull();
    expect(fetchFn).toHaveBeenCalledTimes(3);
  });

  it('surfaces a named network failure without an unhandled rejection', async () => {
    const fetchFn = vi.fn<typeof fetch>(async () => {
      throw new TypeError('connection refused');
    });
    render(ConversationView, {
      props: { client: createAPIClient(fetchFn), conversationId: 7, anchorId: 2, titleAnchorId: 2 }
    });

    expect(await screen.findByText("Couldn't reach the server. Error code: network")).toBeDefined();
    await waitFor(() => expect(telemetryEvents).toEqual([{ event: 'error_shown', properties: { surface: 'web', kind: 'message' } }]));
  });

  it('silently ignores AbortError request settlements', async () => {
    const fetchFn = vi.fn<typeof fetch>(async () => {
      throw new DOMException('superseded', 'AbortError');
    });
    render(ConversationView, {
      props: { client: createAPIClient(fetchFn), conversationId: 7, anchorId: 2, titleAnchorId: 2 }
    });

    await waitFor(() => expect(fetchFn).toHaveBeenCalledOnce());
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('names unavailable conversation states and retries the load', async () => {
    let failed = false;
    const fetchFn = vi.fn<typeof fetch>(async () => {
      if (failed) return Response.json({ id: 7, anchor_id: 2, messages: [message(2)], has_before: false, has_after: false, total: 1 });
      failed = true;
      return Response.json({ error: 'conversation_unavailable', message: 'Conversation details are unavailable' }, { status: 503 });
    });
    render(ConversationView, {
      props: { client: createAPIClient(fetchFn), conversationId: 7, anchorId: 2, titleAnchorId: 2 }
    });

    expect(await screen.findByText('Error code: 503')).toBeDefined();
    expect(screen.getAllByText('Conversation details are unavailable')).not.toHaveLength(0);
    expect(screen.queryByText("Can't load conversation")).toBeNull();
    await fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
    expect(await screen.findByRole('article', { name: 'Message 2' })).toBeTruthy();
    expect(screen.queryByText("Can't load conversation")).toBeNull();
  });

  it('reports each failed body while earlier errors stay expanded', async () => {
    const client = createAPIClient(async (input) => {
      const path = new URL((input as Request).url).pathname;
      if (path.includes('/messages/')) return Response.json({ message: 'Body unavailable' }, { status: 500 });
      return Response.json({ id: 7, anchor_id: 1, messages: [omittedMessage(1), omittedMessage(2)], has_before: false, has_after: false, total: 2 });
    });
    render(ConversationView, { props: { client, conversationId: 7, anchorId: 1, titleAnchorId: 1 } });
    await screen.findByRole('alert');
    await waitFor(() => expect(telemetryEvents).toHaveLength(1));
    await fireEvent.click(screen.getByRole('button', { name: /Preview 2/ }));
    await waitFor(() => expect(screen.getAllByRole('alert')).toHaveLength(2));
    await waitFor(() => expect(telemetryEvents).toEqual([
      { event: 'error_shown', properties: { surface: 'web', kind: 'message' } },
      { event: 'error_shown', properties: { surface: 'web', kind: 'message' } },
    ]));
  });

  it.each(['collapsed pending', 'collapse', 'navigate', 'unmount', 'retry'])(
    'reports body failures only while displayed: %s', async (action) => {
      const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue(
        action === 'collapsed pending' ? 'visible' : 'hidden',
      );
      let resolveBody!: (response: Response) => void;
      const client = createAPIClient(async (input) => {
        if (new URL((input as Request).url).pathname.includes('/messages/')) {
          return new Promise<Response>((resolve) => { resolveBody = resolve; });
        }
        return Response.json({ id: 7, anchor_id: 1, messages: [omittedMessage(1)], has_before: false, has_after: false, total: 1 });
      });
      const view = render(ConversationView, { props: { client, conversationId: 7, anchorId: 1, titleAnchorId: 1 } });
      await screen.findByText('Loading message…');
      if (action === 'collapsed pending') await fireEvent.click(screen.getByRole('button', { name: /Collapse message 1/ }));
      resolveBody(Response.json({ message: 'Body unavailable' }, { status: 500 }));
      if (action === 'collapsed pending') {
        await tick();
        await tick();
        expect(screen.queryByRole('alert')).toBeNull();
      } else {
        await screen.findByRole('alert');
        if (action === 'collapse' || action === 'retry') {
          await fireEvent.click(screen.getByRole('button', { name: /Collapse message 1/ }));
          if (action === 'retry') {
            await fireEvent.click(screen.getByRole('button', { name: /Preview 1/ }));
            await screen.findByText('Loading message…');
          }
        } else if (action === 'navigate') {
          await view.rerender({ client, conversationId: 8, anchorId: 1, titleAnchorId: 1 });
          await screen.findByText('Loading message…');
        } else if (action === 'unmount') view.unmount();
      }
      visibility.mockReturnValue('visible');
      await fireEvent(document, new Event('visibilitychange'));
      await fireEvent(window, new Event('focus'));
      await Promise.all(telemetryRequests);
      expect(telemetryEvents).toEqual([]);
      visibility.mockRestore();
    },
  );

  it('keeps omitted-body messages as snippet cards without fetching their bodies', async () => {
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      return Response.json({
        id: 7, anchor_id: 2, messages: [omittedMessage(1), message(2), omittedMessage(3)],
        has_before: false, has_after: false, total: 3
      });
    });

    render(ConversationView, {
      props: { client: createAPIClient(fetchFn), conversationId: 7, anchorId: 2, titleAnchorId: 2 }
    });

    await screen.findByRole('article', { name: 'Message 2' });
    expect(screen.getByText('Preview 1')).toBeTruthy();
    expect(screen.getByText('Preview 3')).toBeTruthy();
    expect(requests).toHaveLength(1);
    expect(new URL(requests[0]!.url).pathname).toBe('/api/v1/conversations/7');
  });

  it.each(['visible', 'visibilitychange', 'focus', 'destroy'])('fetches an omitted body and reports once readable after %s', async (trigger) => {
    const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue(trigger === 'visible' ? 'visible' : 'hidden');
    const requests: Request[] = [];
    let resolveBody!: (response: Response) => void;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      const url = new URL(request.url);
      if (url.pathname === '/api/v1/messages/1') {
        return new Promise<Response>((resolve) => { resolveBody = resolve; });
      }
      return Response.json({
        id: 7, anchor_id: 1, messages: [omittedMessage(1), message(2)],
        has_before: false, has_after: false, total: 2
      });
    });

    const client = createAPIClient(fetchFn);
    const view = render(ConversationView, { props: { client, conversationId: 7, anchorId: 1, titleAnchorId: 1 } });

    await screen.findByText('Loading message…');
    expect(screen.queryByText('Fetched body 1')).toBeNull();
    await tick();
    await Promise.all(telemetryRequests);
    expect(telemetryEvents).toHaveLength(0);
    resolveBody(Response.json({ ...message(1), body: 'Fetched body 1', body_html: '' }));

    const card = await screen.findByRole('article', { name: 'Message 1' });
    await waitFor(() => expect(card.textContent).toContain('Fetched body 1'));
    expect(requests).toHaveLength(2);
    expect(new URL(requests[1]!.url).pathname).toBe('/api/v1/messages/1');
    if (trigger !== 'visible') {
      await tick();
      await Promise.all(telemetryRequests);
      expect(telemetryEvents).toHaveLength(0);
      if (trigger === 'destroy') view.unmount();
      visibility.mockReturnValue('visible');
      if (trigger === 'visibilitychange') await fireEvent(document, new Event('visibilitychange'));
      else await fireEvent(window, new Event('focus'));
    }
    if (trigger === 'destroy') {
      await tick();
      await Promise.all(telemetryRequests);
      expect(telemetryEvents).toHaveLength(0);
    } else {
      await waitFor(() => expect(telemetryEvents).toEqual([{ event: 'message_opened', properties: { surface: 'web' } }]));
    }
    visibility.mockRestore();
  });

  it('surfaces a failed body fetch inside the card and retries on re-expand or Retry', async () => {
    let bodyRequests = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const url = new URL(request.url);
      if (url.pathname === '/api/v1/messages/1') {
        bodyRequests += 1;
        if (bodyRequests <= 2) {
          return Response.json({ error: 'internal_error', message: 'Failed to retrieve message' },
            { status: 500 });
        }
        return Response.json({ ...message(1), body: 'Recovered body 1', body_html: '' });
      }
      return Response.json({
        id: 7, anchor_id: 2, messages: [omittedMessage(1), message(2)],
        has_before: false, has_after: false, total: 2
      });
    });

    render(ConversationView, {
      props: { client: createAPIClient(fetchFn), conversationId: 7, anchorId: 2, titleAnchorId: 2 }
    });

    await screen.findByRole('article', { name: 'Message 2' });
    await fireEvent.click(screen.getByRole('button', { name: /Preview 1/ }));
    expect((await screen.findByRole('alert')).textContent).toContain('Failed to retrieve message');

    await fireEvent.click(screen.getByRole('button', { name: /Collapse message 1/ }));
    await fireEvent.click(screen.getByRole('button', { name: /Preview 1/ }));
    await waitFor(() => expect(bodyRequests).toBe(2));
    await fireEvent.click(await screen.findByRole('button', { name: 'Retry' }));
    const card = await screen.findByRole('article', { name: 'Message 1' });
    await waitFor(() => expect(card.textContent).toContain('Recovered body 1'));
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('ignores a stale body response after navigating to another conversation', async () => {
    let resolveBody: ((response: Response) => void) | undefined;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const url = new URL(request.url);
      if (url.pathname === '/api/v1/messages/1') {
        return await new Promise<Response>((resolve) => {
          resolveBody = resolve;
        });
      }
      const conversation = Number(url.pathname.split('/').at(-1));
      if (conversation === 8) {
        return Response.json({
          id: 8, anchor_id: 80, messages: [{ ...message(9), id: 80 }],
          has_before: false, has_after: false, total: 1
        });
      }
      return Response.json({
        id: 7, anchor_id: 2, messages: [omittedMessage(1), message(2)],
        has_before: false, has_after: false, total: 2
      });
    });
    const client = createAPIClient(fetchFn);
    const rendered = render(ConversationView, {
      props: { client, conversationId: 7, anchorId: 2, titleAnchorId: 2 }
    });
    await screen.findByRole('article', { name: 'Message 2' });
    await fireEvent.click(screen.getByRole('button', { name: /Preview 1/ }));
    await waitFor(() => expect(resolveBody).toBeDefined());

    await rendered.rerender({ client, conversationId: 8, anchorId: 80, titleAnchorId: 80 });
    await screen.findByRole('article', { name: 'Message 80' });
    resolveBody!(Response.json({
      ...message(1), body: 'Stale body 1', body_html: '<p>Stale body 1</p>'
    }));
    await new Promise((resolve) => setTimeout(resolve, 0));

    expect(screen.getByRole('article', { name: 'Message 80' })).toBeTruthy();
    expect(screen.queryByText('Stale body 1')).toBeNull();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('pages through messages while preserving bodies and scroll position', async () => {
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input as Request;
      requests.push(request);
      const url = new URL(request.url);
      if (url.pathname === '/api/v1/messages/2') return Response.json({ ...message(2), body: 'Fetched body', body_html: '' });
      if (url.searchParams.get('anchor') === '2' && url.searchParams.get('after') === '0') {
        return Response.json({ id: 7, anchor_id: 2, messages: [message(1), omittedMessage(2)], has_before: false, has_after: true, total: 3 });
      }
      if (url.searchParams.get('before') === '0') return Response.json({ id: 7, anchor_id: 2, messages: [omittedMessage(2), message(3)], has_before: true, has_after: false, total: 3 });
      return Response.json({ id: 7, anchor_id: 2, messages: [omittedMessage(2)], has_before: true, has_after: true, total: 3 });
    });
    render(ConversationView, { props: { client: createAPIClient(fetchFn), conversationId: 7, anchorId: 2, titleAnchorId: 2, start: '2026-01-01', end: '2026-01-05' } });
    await screen.findByText('Fetched body');
    expect(screen.getByRole('status').textContent).toBe('Showing 1 of 3 messages');
    const scroller = screen.getByRole('region', { name: 'Conversation thread' });
    const card = scroller.querySelector<HTMLElement>('[data-message-id="2"]')!;
    Object.defineProperty(card, 'offsetTop', { configurable: true, get: () => scroller.querySelector('[data-message-id="1"]') ? 320 : 200 });
    scroller.scrollTop = 70;
    await fireEvent.click(screen.getByRole('button', { name: 'Load earlier messages' }));
    await screen.findByRole('button', { name: /Preview 1/ });
    await waitFor(() => expect(scroller.scrollTop).toBe(190));
    expect(screen.queryByRole('button', { name: 'Load earlier messages' })).toBeNull();
    expect(screen.getAllByRole('article', { name: 'Message 2' })).toHaveLength(1);
    expect(screen.getByText('Fetched body')).toBeTruthy();
    let url = new URL(requests.at(-1)!.url);
    expect([url.searchParams.get('anchor'), url.searchParams.get('before'), url.searchParams.get('after')]).toEqual(['2', '25', '0']);
    await fireEvent.click(screen.getByRole('button', { name: 'Load later messages' }));
    await screen.findByRole('button', { name: /Preview 3/ });
    expect(screen.queryByRole('button', { name: 'Load later messages' })).toBeNull();
    url = new URL(requests.at(-1)!.url);
    expect([url.searchParams.get('anchor'), url.searchParams.get('before'), url.searchParams.get('after'), url.searchParams.get('start'), url.searchParams.get('end')]).toEqual(['2', '0', '25', '2026-01-01', '2026-01-05']);
  });

  it('keeps messages on failure and disables page buttons while retrying', async () => {
    let resolvePage!: (response: Response) => void;
    let pages = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const url = new URL((input as Request).url);
      if (url.searchParams.get('after') === '0') {
        pages++;
        if (pages === 1) return Response.json({ message: 'Page unavailable' }, { status: 500 });
        return new Promise<Response>(resolve => { resolvePage = resolve; });
      }
      return Response.json({ id: 7, anchor_id: 2, messages: [message(2)], has_before: true, has_after: true, total: 3 });
    });
    render(ConversationView, { props: { client: createAPIClient(fetchFn), conversationId: 7, anchorId: 2, titleAnchorId: 2 } });
    await fireEvent.click(await screen.findByRole('button', { name: 'Load earlier messages' }));
    expect((await screen.findByRole('alert')).textContent).toContain('Page unavailable');
    expect(screen.getByRole('article', { name: 'Message 2' })).toBeTruthy();
    await fireEvent.click(screen.getByRole('button', { name: 'Retry earlier messages' }));
    expect(screen.getByRole('button', { name: 'Load earlier messages' }).getAttribute('aria-disabled')).toBe('true');
    expect(screen.getByRole('button', { name: 'Load later messages' }).getAttribute('aria-disabled')).toBe('true');
    await fireEvent.click(screen.getByRole('button', { name: 'Load later messages' }));
    expect(fetchFn).toHaveBeenCalledTimes(3);
    resolvePage(Response.json({ id: 7, anchor_id: 2, messages: [message(1), message(2)], has_before: false, has_after: true, total: 3 }));
    await screen.findByRole('button', { name: /Preview 1/ });
    await waitFor(() => expect(screen.getByRole('button', { name: 'Load later messages' }).getAttribute('aria-disabled')).toBeNull());
  });

  it('discards a page response after changing conversations', async () => {
    let resolvePage!: (response: Response) => void;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const url = new URL((input as Request).url);
      if (url.pathname.endsWith('/8')) return Response.json({ id: 8, anchor_id: 3, messages: [message(3)], has_before: false, has_after: false, total: 1 });
      if (url.searchParams.get('after') === '0') return new Promise<Response>(resolve => { resolvePage = resolve; });
      return Response.json({ id: 7, anchor_id: 2, messages: [message(2)], has_before: true, has_after: false, total: 2 });
    });
    const client = createAPIClient(fetchFn);
    const view = render(ConversationView, { props: { client, conversationId: 7, anchorId: 2, titleAnchorId: 2 } });
    await fireEvent.click(await screen.findByRole('button', { name: 'Load earlier messages' }));
    await view.rerender({ client, conversationId: 8, anchorId: 3, titleAnchorId: 3 });
    await screen.findByRole('article', { name: 'Message 3' });
    resolvePage(Response.json({ id: 7, anchor_id: 2, messages: [message(1), message(2)], has_before: false, has_after: false, total: 2 }));
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(screen.queryByRole('button', { name: /Preview 1/ })).toBeNull();
    expect(screen.getByRole('article', { name: 'Message 3' })).toBeTruthy();
  });

  it('names the answered sender without their number', async () => {
    const chat = (id: number) => ({ ...message(id, 'whatsapp'), from: 'Ann Lee <+15550100>' });
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({
      id: 7, anchor_id: 2, messages: [chat(1), { ...chat(2), reply_to_message_id: 1 }], has_before: false, has_after: false, total: 2
    }));
    render(ConversationView, { client: createAPIClient(fetchFn), conversationId: 7, anchorId: 2, titleAnchorId: 2 });
    const reply = await screen.findByRole('article', { name: /^Message 2 from / });
    expect(reply.textContent).toContain('replying to Ann Lee: Preview 1');
  });

  // Slack stores a thread's first message as the parent, not the one answered.
  it('labels a Slack quote as the thread it is in', async () => {
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({
      id: 7, anchor_id: 2, messages: [message(1, 'slack'), { ...message(2, 'slack'), reply_to_message_id: 1 }], has_before: false, has_after: false, total: 2
    }));
    render(ConversationView, { client: createAPIClient(fetchFn), conversationId: 7, anchorId: 2, titleAnchorId: 2 });
    const reply = await screen.findByRole('article', { name: 'Message 2' });
    expect(reply.textContent).toContain('in thread alice@example.com: Preview 1');
    expect(reply.textContent).not.toContain('replying to');
  });

  // A Teams channel stores a thread's first post as the parent; a Teams chat quote names the message answered.
  it.each([['channel:team:chan:2', 'in thread'], ['chat:room:2', 'replying to']])('labels the Teams quote of %s', async (source, verb) => {
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({
      id: 7, anchor_id: 2, messages: [message(1, 'teams'), { ...message(2, 'teams'), source_message_id: source, reply_to_message_id: 1 }], has_before: false, has_after: false, total: 2
    }));
    render(ConversationView, { client: createAPIClient(fetchFn), conversationId: 7, anchorId: 2, titleAnchorId: 2 });
    const reply = await screen.findByRole('article', { name: 'Message 2' });
    expect(reply.textContent).toContain(`${verb} alice@example.com: Preview 1`);
  });
});
