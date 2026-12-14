import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { createAPIClient } from '../../api/client';
import type { ArchiveAttachment, ArchiveMessageDetail } from '../../archive/types';
import { MAX_THUMBNAIL_BYTES } from '../files/MediaThumbnail.svelte';
import { KataReadiness, kataReadinessKey } from '../../kata/kata-ready.svelte';
import ChatThread from './ChatThread.svelte';

function bubble(id: number, overrides: Partial<ArchiveMessageDetail> = {}): ArchiveMessageDetail {
  return {
    id,
    conversationId: 7,
    subject: '',
    sender: 'Alice <+15550100>',
    senderParticipantID: 11,
    recipients: ['You'],
    sentAt: `2026-01-05T12:0${id}:00Z`,
    snippet: `Snippet ${id}`,
    messageType: 'whatsapp',
    body: `Body ${id}`,
    attachments: [],
    ...overrides,
  };
}

function mine(id: number, overrides: Partial<ArchiveMessageDetail> = {}): ArchiveMessageDetail {
  return bubble(id, { sender: 'You', senderParticipantID: undefined, ownerParticipantID: 99, fromMe: true, ...overrides });
}

const paths = (fetchFn: ReturnType<typeof vi.fn<typeof fetch>>) => fetchFn.mock.calls.map(([input]) => new URL((input as Request).url).pathname);

describe('ChatThread', () => {
  afterEach(() => vi.unstubAllGlobals());
  it('offers an unknown attachment type as a download', () => {
    const attachments: ArchiveAttachment[] = [
      { id: 3, stored: true, filename: 'AB12.pluginPayloadAttachment', mimeType: 'application/octet-stream', sizeBytes: 12 },
    ];
    render(ChatThread, { messages: [bubble(1, { attachments })], activeId: 1 });
    expect(screen.getByRole('link', { name: /AB12\.pluginPayloadAttachment/ }).getAttribute('download')).toBe('AB12.pluginPayloadAttachment');
  });

  it('names the sender in every bubble, including one-to-one chats', () => {
    render(ChatThread, { messages: [bubble(1), mine(2)], activeId: 1 });
    expect(screen.getByRole('article', { name: 'Message 1' }).textContent).toContain('Alice <+15550100>: ');
    expect(screen.getByRole('article', { name: 'Message 2' }).textContent).toContain('You: ');
  });

  it('selects a bubble with Enter or Space, but leaves keys on its links to the link', async () => {
    const onSelect = vi.fn();
    render(ChatThread, { messages: [bubble(1, { body: 'see https://example.org/a' }), bubble(2)], activeId: 2, onSelect });
    const first = screen.getByRole('article', { name: 'Message 1' });
    expect(first.getAttribute('tabindex')).toBe('0');
    await fireEvent.keyDown(within(first).getByRole('link'), { key: 'Enter' });
    expect(onSelect).not.toHaveBeenCalled();
    await fireEvent.keyDown(first, { key: 'Enter' });
    await fireEvent.keyDown(first, { key: ' ' });
    await fireEvent.keyDown(first, { key: 'a' });
    expect(onSelect).toHaveBeenCalledTimes(2);
    expect(onSelect).toHaveBeenCalledWith(1);
  });

  it.each(['owner only', 'mixed group', 'incoming group'])('keeps a silent recipient reachable: %s', async (scenario) => {
    const onOpenPerson = vi.fn();
    const recipients = [{ display: 'Bea <+15550111>', participantID: 21 }, { display: 'You', participantID: 99 }];
    const messages = scenario === 'owner only' ? [mine(1, { recipientParticipants: recipients })] :
      scenario === 'mixed group' ? [bubble(1, { recipientParticipants: recipients }), mine(2, { recipientParticipants: recipients })] :
      [bubble(1, { recipientParticipants: [...recipients].reverse() })];
    render(ChatThread, { messages, title: scenario === 'owner only' ? undefined : 'Trail crew', activeId: 1, onOpenPerson });
    const header = screen.getByRole('banner');
    if (scenario !== 'incoming group') expect(within(header).queryByRole('button', { name: 'You' })).toBeNull();
    if (scenario === 'mixed group') expect(within(header).getAllByRole('button', { name: 'Alice <+15550100>' })).toHaveLength(1);
    await fireEvent.click(within(header).getByRole('button', { name: 'Bea <+15550111>' }));
    expect(onOpenPerson).toHaveBeenCalledWith(21, 1);
  });

  it('keeps the sole recipient of an incoming message reachable in a group window', async () => {
    const onOpenPerson = vi.fn();
    const messages = [
      bubble(1, { recipientParticipants: [{ display: 'Bea <+15550111>', participantID: 21 }] }),
      bubble(2, { sender: 'Cy <+15550122>', senderParticipantID: 12 }),
    ];
    const { container } = render(ChatThread, { messages, title: 'Trail crew', activeId: 1, onOpenPerson });
    await fireEvent.click(within(container.querySelector<HTMLElement>('.recipients')!).getByRole('button', { name: 'Bea <+15550111>' }));
    expect(onOpenPerson).toHaveBeenCalledWith(21, 1);
  });

  it('keeps a click on a link inside an unselected bubble from selecting it', async () => {
    const onSelect = vi.fn();
    render(ChatThread, { messages: [bubble(1, { body: 'see https://example.org/a' }), bubble(2)], activeId: 2, onSelect });
    const first = screen.getByRole('article', { name: 'Message 1' });
    const link = within(first).getByRole('link');
    link.addEventListener('click', (event) => event.preventDefault());
    await fireEvent.click(link);
    expect(onSelect).not.toHaveBeenCalled();
    await fireEvent.click(first);
    expect(onSelect).toHaveBeenCalledWith(1);
  });

  it('keeps silent group recipients in the header of an incoming-only window', async () => {
    const onOpenPerson = vi.fn();
    const to = [{ display: 'Bea <+15550111>', participantID: 21 }, { display: 'Cy <+15550122>', participantID: 22 }];
    render(ChatThread, { messages: [bubble(1, { recipientParticipants: to })], title: 'Trail crew', activeId: 1, onOpenPerson });
    const header = screen.getByRole('banner');
    expect(within(header).queryByRole('button', { name: 'You' })).toBeNull();
    await fireEvent.click(within(header).getByRole('button', { name: 'Cy <+15550122>' }));
    expect(onOpenPerson).toHaveBeenCalledWith(22, 1);
  });

  it('keeps the owner out of the header of a one-to-one incoming-only chat', () => {
    render(ChatThread, { messages: [bubble(1, { recipientParticipants: [{ display: 'You', participantID: 99 }] })], activeId: 1 });
    expect(within(screen.getByRole('banner')).queryByRole('button', { name: 'You' })).toBeNull();
  });

  it('renders a stored image above the preview limit as a named download tile', () => {
    const attachments: ArchiveAttachment[] = [
      { id: 4, stored: true, filename: 'huge.jpg', mimeType: 'image/jpeg', sizeBytes: MAX_THUMBNAIL_BYTES + 1 },
      { id: 5, stored: true, filename: 'small.jpg', mimeType: 'image/jpeg', sizeBytes: MAX_THUMBNAIL_BYTES },
    ];
    const { container } = render(ChatThread, { messages: [bubble(1, { attachments })], activeId: 1, client: createAPIClient(vi.fn<typeof fetch>(async () => new Response('', { status: 404 }))) });
    expect(screen.getByRole('link', { name: /huge\.jpg/ }).getAttribute('download')).toBe('huge.jpg');
    expect(container.querySelectorAll('a.media')).toHaveLength(1);
  });

  it('lists every participant in the header, however many', async () => {
    const onOpenPerson = vi.fn();
    const senders = Array.from({ length: 8 }, (_, index) => bubble(index + 1, { sender: `Person ${index + 1}`, senderParticipantID: 100 + index }));
    render(ChatThread, { messages: senders, title: 'Big group', activeId: 1, onOpenPerson });
    const header = screen.getByRole('banner');
    expect(within(header).getAllByRole('button')).toHaveLength(8);
    await fireEvent.click(within(header).getByRole('button', { name: 'Person 8' }));
    expect(onOpenPerson).toHaveBeenCalledWith(107, 1);
  });

  it('renders the selected message through the archived content frame and offers its plain text', async () => {
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({ message_id: 1, recordings: [] }));
    const html = '<p>See <a href="https://example.org/guide">the guide</a></p>';
    const { container } = render(ChatThread, {
      messages: [bubble(1, { body: 'See the guide', bodyHtml: html }), bubble(2, { body: 'Second', bodyHtml: html })],
      activeId: 1,
      client: createAPIClient(fetchFn),
    });
    // Only the selected bubble loads a frame; the other keeps its plain text.
    await waitFor(() => expect(container.querySelectorAll('iframe')).toHaveLength(1));
    expect(screen.getByText('Second')).toBeTruthy();
    await fireEvent.click(await screen.findByRole('button', { name: /^More actions for .+ on / }));
    await fireEvent.click(await screen.findByRole('menuitem', { name: /plain text/i }));
    expect(container.querySelector('iframe')).toBeNull();
    expect(screen.getByText('See the guide')).toBeTruthy();
  });

  it('shows the subject above text that differs from it, and in place of an empty body', () => {
    render(ChatThread, {
      messages: [
        bubble(1, { subject: 'Order #4', body: 'Where is my parcel?' }),
        bubble(2, { subject: 'Ticket closed', body: '', snippet: '' }),
        bubble(3, { subject: 'Same line', body: 'Same line' }),
      ],
      activeId: 1,
    });
    expect(within(screen.getByRole('article', { name: 'Message 1' })).getByText('Order #4')).toBeTruthy();
    expect(within(screen.getByRole('article', { name: 'Message 2' })).getByText('Ticket closed')).toBeTruthy();
    expect(within(screen.getByRole('article', { name: 'Message 3' })).getAllByText('Same line')).toHaveLength(1);
  });

  it('keeps leading and trailing whitespace of the text as written', () => {
    render(ChatThread, { messages: [bubble(1, { body: '  indented\nline  ' })], activeId: 1 });
    expect(screen.getByRole('article', { name: 'Message 1' }).querySelector('.text')?.textContent).toBe('  indented\nline  ');
  });

  it('loads recordings for the selected bubble only, beside its audio tile', async () => {
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL((input as Request).url).pathname;
      if (path.endsWith('/kata/status')) return Response.json({ state: 'ready', project: 'example' });
      if (path.endsWith('/kata/issues')) return Response.json({ issues: [], truncated: false });
      return Response.json({ message_id: 2, recordings: [{ attachment_id: 5, filename: 'voice.ogg', size_bytes: 44, state: 'processing' }] });
    });
    const attachments: ArchiveAttachment[] = [{ id: 5, stored: true, filename: 'voice.ogg', mimeType: 'audio/ogg', sizeBytes: 44 }];
    const api = createAPIClient(fetchFn);
    const readiness = new KataReadiness(api);
    try {
      const view = render(ChatThread, { props: { messages: [bubble(1, { attachments }), bubble(2, { attachments }), bubble(3)], activeId: 2, client: api }, context: new Map([[kataReadinessKey, readiness]]) });
      await waitFor(() => expect(paths(fetchFn)).toContain('/api/v1/messages/2/recordings'));
      expect(paths(fetchFn)).not.toContain('/api/v1/messages/1/recordings');
      await waitFor(() => expect(view.container.querySelector('.recordings')).not.toBeNull());
      const article = screen.getByRole('article', { name: 'Message 2' });
      expect(within(article).getByRole('link', { name: /voice\.ogg/ }).getAttribute('href')).toBe('/api/v1/files/5/content');
      await waitFor(() => expect(paths(fetchFn).filter((path) => path.endsWith('/kata/issues'))).toHaveLength(1));
      await view.rerender({ activeId: 3 });
      await waitFor(() => expect(paths(fetchFn).filter((path) => path.endsWith('/kata/issues'))).toHaveLength(2));
      expect(paths(fetchFn)).not.toContain('/api/v1/messages/3/recordings');
    } finally {
      readiness.dispose();
    }
  });

  it('asks for no recordings when the selected message has no attachments', async () => {
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL((input as Request).url).pathname;
      if (path.endsWith('/kata/status')) return Response.json({ state: 'ready', project: 'example' });
      if (path.endsWith('/kata/issues')) return Response.json({ issues: [], truncated: false });
      return new Response('nope', { status: 500 });
    });
    const api = createAPIClient(fetchFn);
    const readiness = new KataReadiness(api);
    try {
      render(ChatThread, { props: { messages: [bubble(1)], activeId: 1, client: api }, context: new Map([[kataReadinessKey, readiness]]) });
      await waitFor(() => expect(paths(fetchFn).some((path) => path.endsWith('/kata/issues'))).toBe(true));
      expect(paths(fetchFn).filter((path) => path.endsWith('/recordings'))).toHaveLength(0);
      expect(screen.queryByText(/Could not load recordings/)).toBeNull();
    } finally {
      readiness.dispose();
    }
  });

  it('tells people with the same display name apart by their full identity', async () => {
    const onOpenPerson = vi.fn();
    const first = 'Sam <sam@example.com>';
    const second = 'Sam <sam@example.org>';
    render(ChatThread, {
      messages: [
        bubble(1, { sender: first, senderParticipantID: 1 }),
        bubble(2, { sender: second, senderParticipantID: 2 }),
        bubble(3, { sender: second, senderParticipantID: 2, recipientParticipants: [{ display: first, participantID: 1 }] }),
      ],
      title: 'Team',
      activeId: 3,
      onOpenPerson,
    });
    const header = screen.getByRole('banner');
    await fireEvent.click(within(header).getByRole('button', { name: second }));
    expect(onOpenPerson).toHaveBeenCalledWith(2, 3);
    expect(within(screen.getByRole('article', { name: 'Message 1' })).getByRole('button', { name: first })).toBeTruthy();
    expect(screen.getByRole('article', { name: 'Message 3' }).textContent).toContain(`${second}: `);
    await fireEvent.click(within(document.querySelector<HTMLElement>('.recipients')!).getByRole('button', { name: first }));
    expect(onOpenPerson).toHaveBeenCalledWith(1, 3);
  });

  it.each(['Alice', 'Alice <+15550100>'])('shows the address once in a one-to-one header titled %s', (title) => {
    render(ChatThread, { messages: [bubble(1)], title, activeId: 1 });
    expect(screen.getByRole('banner').textContent?.trim()).toBe('Alice <+15550100>');
  });

  it('keeps the snippet and offers Retry when the full message fails to load', async () => {
    const onLoadBody = vi.fn();
    const messages = [bubble(1, { body: '', snippet: 'Only a snippet', bodyOmitted: true })];
    const { rerender } = render(ChatThread, { messages, activeId: 1, bodyErrors: {}, onLoadBody, bodyPending: () => true });
    expect((screen.getByRole('button', { name: 'Loading…' }) as HTMLButtonElement).disabled).toBe(true);

    await rerender({ bodyPending: () => false, bodyErrors: { 1: 'Failed to retrieve message' } });
    expect(screen.getByRole('alert').textContent).toBe('Failed to retrieve message');
    expect(screen.getByText('Only a snippet')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Show the whole message' })).toBeNull();
    await fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(onLoadBody).toHaveBeenCalledWith(1);
  });

  it('links the related message inside the selected bubble', () => {
    render(ChatThread, { messages: [bubble(1, { relatedMessageId: 90 })], activeId: 1 });
    const link = within(screen.getByRole('article', { name: 'Message 1' })).getByRole('link', { name: 'Open meeting' });
    expect(link.getAttribute('href')).toBe('/messages/90');
  });

  it('offers the message menu and linked Kata issues on the selected bubble only', async () => {
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL((input as Request).url).pathname;
      if (path.endsWith('/kata/status')) return Response.json({ state: 'ready', project: 'example' });
      if (path.endsWith('/kata/issues')) return Response.json({ issues: [], truncated: false });
      return Response.json({ message_id: 1, recordings: [] });
    });
    const api = createAPIClient(fetchFn);
    const readiness = new KataReadiness(api);
    try {
      const view = render(ChatThread, { props: { messages: [bubble(1), bubble(2)], activeId: 1, client: api }, context: new Map([[kataReadinessKey, readiness]]) });
      await waitFor(() => expect(paths(fetchFn).filter((path) => path.endsWith('/kata/issues'))).toHaveLength(1));
      expect(await screen.findAllByRole('button', { name: /^More actions for .+ on / })).toHaveLength(1);
      await view.rerender({ activeId: 2 });
      await waitFor(() => expect(paths(fetchFn).filter((path) => path.endsWith('/kata/issues'))).toHaveLength(2));
    } finally {
      readiness.dispose();
    }
  });

  it('previews photos through the bounded thumbnail and falls back to a download tile', async () => {
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      if (['/api/v1/files/5/content', '/api/v1/files/8/content'].includes(new URL((input as Request).url).pathname)) {
        return new Response(new Uint8Array([0xff, 0xd8, 0xff, 0xc0, 0, 7, 8, 0, 1, 0, 1]), { headers: { 'Content-Type': 'image/jpeg' } });
      }
      return Response.json({ message_id: 1, recordings: [] });
    });
    vi.stubGlobal('URL', class extends URL {
      static createObjectURL() { return 'blob:thumbnail'; }
      static revokeObjectURL() {}
    });
    const attachments: ArchiveAttachment[] = [
      { id: 5, stored: true, filename: 'photo.jpg', mimeType: 'image/jpeg', sizeBytes: 20 },
      { id: 6, stored: true, filename: 'IMG_1.heic', mimeType: 'image/heic', sizeBytes: 2_000 },
      { id: 7, stored: false, filename: 'gone.jpg', mimeType: 'image/jpeg', sizeBytes: 2_000 },
      { id: 8, stored: true, filename: 'limit.jpg', mimeType: 'image/jpeg', sizeBytes: MAX_THUMBNAIL_BYTES },
    ];
    render(ChatThread, { messages: [bubble(1, { attachments })], activeId: 1, client: createAPIClient(fetchFn) });
    const article = screen.getByRole('article', { name: 'Message 1' });
    const photo = await within(article).findByRole('img', { name: 'Thumbnail photo.jpg' });
    expect(photo.closest('a')?.getAttribute('href')).toBe('/api/v1/files/5/content');
    const atLimit = await within(article).findByRole('img', { name: 'Thumbnail limit.jpg' });
    expect(atLimit.closest('a')?.getAttribute('href')).toBe('/api/v1/files/8/content');
    expect(within(article).getByRole('link', { name: /IMG_1\.heic/ }).getAttribute('download')).toBe('IMG_1.heic');
    expect(within(article).getByText('Not archived')).toBeTruthy();
  });
});
