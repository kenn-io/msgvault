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
  it('selects a bubble with Enter or Space, but leaves keys on its links to the link', async () => {
    const onSelect = vi.fn();
    render(ChatThread, { messages: [bubble(1, { body: 'see https://example.org/a' }), bubble(2)], activeId: 2, onSelect });
    const first = screen.getByRole('article', { name: /^Message 1 from / });
    expect(first.getAttribute('tabindex')).toBe('0');
    // Unselected bubbles tell screen readers how to reach actions and transcripts.
    expect(first.getAttribute('aria-description')).toBe('Press Enter or Space for actions and transcripts');
    expect(screen.getByRole('article', { name: /^Message 2 from / }).hasAttribute('aria-description')).toBe(false);
    const link = within(first).getByRole('link');
    link.addEventListener('click', (event) => event.preventDefault());
    await fireEvent.click(link);
    await fireEvent.keyDown(link, { key: 'Enter' });
    expect(onSelect).not.toHaveBeenCalled();
    await fireEvent.keyDown(first, { key: 'Enter' });
    await fireEvent.keyDown(first, { key: ' ' });
    await fireEvent.keyDown(first, { key: 'a' });
    expect(onSelect).toHaveBeenCalledTimes(2);
    expect(onSelect).toHaveBeenCalledWith(1);
    await fireEvent.click(first);
    expect(onSelect).toHaveBeenCalledTimes(3);
  });

  it('quotes the message a reply answers and shows reactions', () => {
    render(ChatThread, { messages: [
      bubble(1, { snippet: 'Dinner on Friday?', reactions: [{ type: 'emoji', value: '👎' }] }),
      bubble(2, { replyToMessageId: 1 }),
      bubble(3, { replyToMessageId: 99 }),
      bubble(4, { messageType: 'imessage', replyToMessageId: 1 }),
    ], activeId: 1 });
    const article = (id: number) => screen.getByRole('article', { name: new RegExp(`^Message ${id} from `) });
    expect(within(article(1)).getByText('Reactions: 👎')).toBeTruthy();
    expect(article(2).textContent).toContain('replying to Alice: Dinner on Friday?');
    expect(article(3).textContent).toContain('replying to an earlier message');
    expect(article(4).textContent).toContain('in thread Alice: Dinner on Friday?');
  });

  it('shows reactions when a preview cuts off the imported reaction list', () => {
    const body = 'a'.repeat(185) + '\n\n[reacted: 👍 (Ann Lee)]';
    const reactions = [{ type: 'emoji', value: '👍' }];
    render(ChatThread, { messages: [
      bubble(1, { messageType: 'fbmessenger', body: '', snippet: body.slice(0, 200), reactions }),
      bubble(2, { body: 'What does [reacted: mean?', reactions }),
      bubble(3, { messageType: 'instagram', body, reactions }),
      bubble(4, { messageType: 'fbmessenger', body: '', snippet: body, reactions }),
    ], activeId: 2 });
    expect(screen.getAllByText('Reactions: 👍')).toHaveLength(2);
  });

  it('counts repeated reactions under a visible label', () => {
    const reactions = ['like', 'dislike', 'like'].map((value) => ({ type: 'emoji', value }));
    render(ChatThread, { messages: [bubble(1, { reactions })], activeId: 1 });
    expect(screen.getByText('Reactions: like ×2 dislike')).toBeTruthy();
  });

  it('never quotes the HTML of a message without a text preview', () => {
    const html = '<p><img src="cid:x"></p>';
    render(ChatThread, { messages: [
      bubble(1, { messageType: 'teams', snippet: '', body: html, bodyHtml: html }),
      bubble(2, { replyToMessageId: 1 }),
    ], activeId: 2 });
    const reply = screen.getByRole('article', { name: /^Message 2 from / });
    expect(reply.textContent).toContain('replying to Alice');
    expect(reply.textContent).not.toContain('<img');
  });

  it('marks only the source-deleted bubble', () => {
    render(ChatThread, { messages: [bubble(1), mine(2, { deletedFromSource: true })], activeId: 1 });
    expect(within(screen.getByRole('article', { name: 'Message 2 from You' })).getByText('Deleted from source')).toBeTruthy();
    expect(within(screen.getByRole('article', { name: /^Message 1 from / })).queryByText('Deleted from source')).toBeNull();
  });

  it('marks an unsent draft in a one-to-one chat', () => {
    render(ChatThread, { messages: [bubble(1), mine(2, { isDraft: true })], activeId: 1 });
    expect(within(screen.getByRole('article', { name: 'Message 2 from You' })).getByText('Draft')).toBeTruthy();
    expect(within(screen.getByRole('article', { name: /^Message 1 from / })).queryByText('Draft')).toBeNull();
  });

  it('keeps a silent recipient reachable', async () => {
    const onOpenPerson = vi.fn();
    const recipients = [{ display: 'Bea <+15550111>', participantID: 21 }, { display: 'You', participantID: 99 }];
    const incoming = bubble(1, { recipientParticipants: recipients });
    const { container, rerender } = render(ChatThread, { messages: [incoming], activeId: 1, onOpenPerson });
    const header = screen.getByRole('banner');
    expect(screen.getByRole('article', { name: 'Message 1 from Alice <+15550100>' }).textContent).toContain('Alice <+15550100>: ');
    // Before the owner writes, only the sender is listed; Bea opens from the recipient line.
    expect(header.textContent?.trim()).toBe('Alice <+15550100>');
    await fireEvent.click(within(container.querySelector<HTMLElement>('.recipients')!).getByRole('button', { name: 'Bea <+15550111>' }));
    expect(onOpenPerson).toHaveBeenCalledWith(21, 1);
    onOpenPerson.mockClear();

    await rerender({ messages: [incoming, mine(2, { recipientParticipants: [...recipients, { display: 'Bea (work)', participantID: 21 }, { display: 'Alice <+15550100>', participantID: 11 }] })], activeId: 2 });
    expect(screen.getByRole('article', { name: 'Message 2 from You' }).textContent).toContain('You: ');
    expect(container.querySelector('.recipients')?.textContent).toBe('to Bea <+15550111>, Bea (work), Alice <+15550100>');
    expect(within(header).queryByRole('button', { name: 'You' })).toBeNull();
    expect(within(header).getAllByRole('button', { name: 'Alice <+15550100>' })).toHaveLength(1);
    expect(within(header).getAllByRole('button', { name: 'Bea <+15550111>' })).toHaveLength(1);
    await fireEvent.click(within(header).getByRole('button', { name: 'Bea <+15550111>' }));
    expect(onOpenPerson).toHaveBeenCalledWith(21, 2);

    const first = 'Sam <sam@example.com>';
    const second = 'Sam <sam@example.org>';
    await rerender({ messages: [
      bubble(1, { sender: first, senderParticipantID: 1 }),
      bubble(2, { sender: second, senderParticipantID: 2 }),
      bubble(3, { sender: second, senderParticipantID: 2, recipientParticipants: [{ display: first, participantID: 1 }] }),
    ], activeId: 3 });
    await fireEvent.click(within(header).getByRole('button', { name: second }));
    expect(onOpenPerson).toHaveBeenCalledWith(2, 3);
    expect(within(screen.getByRole('article', { name: /^Message 1 from / })).getByRole('button', { name: first })).toBeTruthy();
    expect(screen.getByRole('article', { name: /^Message 3 from / }).textContent).toContain(`${second}: `);
    await fireEvent.click(within(container.querySelector<HTMLElement>('.recipients')!).getByRole('button', { name: first }));
    expect(onOpenPerson).toHaveBeenCalledWith(1, 3);
  });

  it('renders the selected message through the archived content frame and offers its plain text', async () => {
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({ message_id: 1, recordings: [] }));
    const html = '<p>See <a href="https://example.org/guide">the guide</a></p>';
    const onViewModeChange = vi.fn();
    const { container, rerender } = render(ChatThread, {
      messages: [bubble(1, { body: 'See the guide', bodyHtml: html }), bubble(2, { body: 'Second', bodyHtml: html })],
      activeId: 1,
      client: createAPIClient(fetchFn),
      onViewModeChange,
    });
    // Only the selected bubble loads a frame; the other keeps its plain text.
    await waitFor(() => expect(container.querySelectorAll('iframe')).toHaveLength(1));
    expect(screen.getByText('Second')).toBeTruthy();
    await fireEvent.click(await screen.findByRole('button', { name: /^More actions for .+ on / }));
    await fireEvent.click(await screen.findByRole('menuitem', { name: /plain text/i }));
    expect(onViewModeChange).toHaveBeenCalledWith(1, 'text');
    await rerender({ viewModes: { 1: 'text' } });
    expect(container.querySelector('iframe')).toBeNull();
    expect(screen.getByText('See the guide')).toBeTruthy();
  });

  it('tells markup from prose when the plain and HTML bodies are identical', async () => {
    const html = '<p>Lunch at <b>noon</b></p>';
    const prose = 'The meeting moved to the small room because 3 < 5 people are coming, so bring your own chair. '.repeat(2).trim();
    const onSelect = vi.fn();
    const image = '<img src="cid:photo">';
    const messages = [
      bubble(1, { body: html, bodyHtml: html, snippet: 'Lunch at noon' }),
      bubble(2, { body: prose, bodyHtml: prose, snippet: prose.slice(0, 100) }),
      bubble(3),
      bubble(4, { body: image, bodyHtml: image, snippet: '' }),
    ];
    const { container, rerender } = render(ChatThread, { messages, activeId: 3, onSelect });
    const more = (id: number) => within(container.querySelector<HTMLElement>(`[data-message-id="${id}"]`)!).queryByRole('button', { name: 'Show the whole message' });
    expect(more(1)).toBeTruthy();
    expect(more(3)).toBeNull();
    await fireEvent.click(more(4)!);
    expect(onSelect).toHaveBeenCalledExactlyOnceWith(4);
    await rerender({ activeId: 4 });
    expect(more(4)).toBeNull();
    const text = (id: number) => screen.getByRole('article', { name: new RegExp(`^Message ${id} from `) }).querySelector('.text')?.textContent;
    // Unselected: markup gives way to the snippet, tagless prose stays whole.
    expect(text(1)).toBe('Lunch at noon');
    expect(text(2)).toBe(prose);
    // Selected in plain text: both show in full.
    await rerender({ activeId: 1, viewModes: { 1: 'text', 2: 'text' } });
    expect(text(1)).toBe(html);
    await rerender({ activeId: 2 });
    expect(text(2)).toBe(prose);
  });

  it('shows the subject above text that differs from it, and in place of an empty body', () => {
    render(ChatThread, {
      messages: [
        bubble(1, { subject: 'Order #4', body: 'Where is my parcel?' }),
        bubble(2, { subject: 'Ticket closed', body: '', snippet: '' }),
        bubble(3, { subject: 'Same line', body: 'Same line' }),
        bubble(4, { body: '  indented\nline  ', messageType: 'chatwoot', relatedMessageId: 90 }),
      ],
      activeId: 4,
    });
    expect(within(screen.getByRole('article', { name: /^Message 1 from / })).getByText('Order #4')).toBeTruthy();
    expect(within(screen.getByRole('article', { name: /^Message 2 from / })).getByText('Ticket closed')).toBeTruthy();
    expect(within(screen.getByRole('article', { name: /^Message 3 from / })).getAllByText('Same line')).toHaveLength(1);
    const fourth = screen.getByRole('article', { name: /^Message 4 from / });
    expect(fourth.querySelector('.text')?.textContent).toBe('  indented\nline  ');
    expect(within(fourth).getByRole('link', { name: 'Open meeting' }).getAttribute('href')).toBe('/messages/90');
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
      const view = render(ChatThread, { props: { messages: [bubble(1, { attachments: [{ ...attachments[0], id: 4 }] }), bubble(2, { attachments }), bubble(3)], activeId: 2, client: api }, context: new Map([[kataReadinessKey, readiness]]) });
      await waitFor(() => expect(paths(fetchFn)).toContain('/api/v1/messages/2/recordings'));
      expect(paths(fetchFn)).not.toContain('/api/v1/messages/1/recordings');
      await waitFor(() => expect(view.container.querySelector('.recordings')).not.toBeNull());
      const article = screen.getByRole('article', { name: /^Message 2 from / });
      expect(within(article).getByRole('link', { name: /voice\.ogg/ }).getAttribute('href')).toBe('/api/v1/files/5/content');
      await waitFor(() => expect(paths(fetchFn).filter((path) => path.endsWith('/kata/issues'))).toHaveLength(1));
      expect(await screen.findAllByRole('button', { name: /^More actions for .+ on / })).toHaveLength(1);
      await view.rerender({ activeId: 3 });
      await waitFor(() => expect(paths(fetchFn).filter((path) => path.endsWith('/kata/issues'))).toHaveLength(2));
      expect(paths(fetchFn)).not.toContain('/api/v1/messages/3/recordings');
    } finally {
      readiness.dispose();
    }
  });

  it('keeps the snippet and offers Retry when the full message fails to load', async () => {
    const onSelect = vi.fn();
    const messages = [bubble(1, { body: '', snippet: 'Only a snippet', bodyOmitted: true }), bubble(2)];
    const { rerender } = render(ChatThread, { messages, activeId: 1, bodyErrors: {}, onSelect, bodyPending: () => true });
    expect((screen.getByRole('button', { name: 'Loading…' }) as HTMLButtonElement).disabled).toBe(true);

    await rerender({ activeId: 2, bodyPending: () => false });
    await fireEvent.click(screen.getByRole('button', { name: 'Show the whole message' }));
    expect(onSelect).toHaveBeenCalledExactlyOnceWith(1);
    onSelect.mockClear();

    await rerender({ activeId: 1, bodyErrors: { 1: 'Failed to retrieve message' } });
    expect(screen.getByRole('alert').textContent).toBe('Failed to retrieve message');
    expect(screen.getByText('Only a snippet')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Show the whole message' })).toBeNull();
    await fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(onSelect).toHaveBeenCalledExactlyOnceWith(1);
  });

  it('previews photos through the bounded thumbnail and falls back to a download tile', async () => {
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      if (new URL((input as Request).url).pathname === '/api/v1/files/8/content') {
        return new Response(new Uint8Array([0xff, 0xd8, 0xff, 0xc0, 0, 7, 8, 0, 1, 0, 1]), { headers: { 'Content-Type': 'image/jpeg' } });
      }
      return Response.json({ message_id: 1, recordings: [] });
    });
    vi.stubGlobal('URL', class extends URL {
      static createObjectURL() { return 'blob:thumbnail'; }
      static revokeObjectURL() {}
    });
    const attachments: ArchiveAttachment[] = [
      { id: 4, stored: true, filename: 'huge.jpg', mimeType: 'image/jpeg', sizeBytes: MAX_THUMBNAIL_BYTES + 1 },
      { id: 6, stored: true, filename: 'IMG_1.heic', mimeType: 'image/heic', sizeBytes: 2_000 },
      { id: 7, stored: false, filename: 'gone.jpg', mimeType: 'image/jpeg', sizeBytes: 2_000 },
      { id: 8, stored: true, filename: 'limit.jpg', mimeType: 'image/jpeg', sizeBytes: MAX_THUMBNAIL_BYTES },
    ];
    const unnamed: ArchiveAttachment[] = [{ id: 9, stored: true, filename: '', mimeType: 'image/jpeg', sizeBytes: 2_000 }];
    render(ChatThread, { messages: [bubble(1, { attachments }), bubble(2, { attachments: unnamed })], activeId: 1, client: createAPIClient(fetchFn) });
    const article = screen.getByRole('article', { name: /^Message 1 from / });
    expect(within(article).getByRole('link', { name: /huge\.jpg/ }).getAttribute('download')).toBe('huge.jpg');
    const atLimit = await within(article).findByRole('img', { name: 'Thumbnail limit.jpg' });
    expect(atLimit.closest('a')?.getAttribute('href')).toBe('/api/v1/files/8/content');
    expect(atLimit.closest('a')?.getAttribute('aria-label')).toBe('limit.jpg');
    expect(atLimit.closest('a')?.getAttribute('title')).toBe('limit.jpg');
    expect(within(article).getByRole('link', { name: /IMG_1\.heic/ }).getAttribute('download')).toBe('IMG_1.heic');
    expect(within(article).getByText('Not archived')).toBeTruthy();
    expect(within(screen.getByRole('article', { name: /^Message 2 from / })).getByRole('link', { name: 'Attachment' }).getAttribute('title')).toBe('Attachment');
  });
});
