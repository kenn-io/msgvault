import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { describe, expect, it, vi } from 'vitest';

import { createAPIClient } from '../../api/client';
import type { ArchiveAttachment, ArchiveMessageDetail } from '../../archive/types';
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
  it('shows bracketed text as written and keeps every attachment', () => {
    const attachments: ArchiveAttachment[] = [
      { id: 3, stored: true, filename: 'AB12.pluginPayloadAttachment', mimeType: 'application/octet-stream', sizeBytes: 12, mediaType: 'document' },
    ];
    render(ChatThread, { messages: [bubble(1, { body: '[video] is the tag I use', attachments })], activeId: 1 });
    expect(screen.getByText('[video] is the tag I use')).toBeTruthy();
    expect(screen.getByText('AB12.pluginPayloadAttachment')).toBeTruthy();
  });

  it('names the sender in every bubble, including one-to-one chats', () => {
    render(ChatThread, { messages: [bubble(1), mine(2)], activeId: 1 });
    expect(screen.getByRole('article', { name: 'Message 1' }).textContent).toContain('Alice: ');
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

  it('keeps the counterpart in the header when only the owner has written', async () => {
    const onOpenPerson = vi.fn();
    render(ChatThread, {
      messages: [mine(1, { recipientParticipants: [{ display: 'Bea <+15550111>', participantID: 21 }, { display: 'You', participantID: 99 }] })],
      activeId: 1,
      onOpenPerson,
    });
    const header = screen.getByRole('banner');
    expect(header.textContent).toContain('+15550111');
    expect(within(header).queryByRole('button', { name: 'You' })).toBeNull();
    await fireEvent.click(within(header).getByRole('button', { name: 'Bea' }));
    expect(onOpenPerson).toHaveBeenCalledWith(21, 1);
  });

  it('keeps a group recipient who has not written reachable in the header', async () => {
    const onOpenPerson = vi.fn();
    const recipients = [
      { display: 'Bea <+15550111>', participantID: 21 },
      { display: 'You', participantID: 99 },
    ];
    render(ChatThread, {
      messages: [bubble(1, { recipientParticipants: recipients }), mine(2, { recipientParticipants: recipients })],
      title: 'Trail crew',
      activeId: 1,
      onOpenPerson,
    });
    const header = screen.getByRole('banner');
    expect(within(header).queryByRole('button', { name: 'You' })).toBeNull();
    await fireEvent.click(within(header).getByRole('button', { name: 'Bea' }));
    expect(onOpenPerson).toHaveBeenCalledWith(21, 1);
    expect(within(header).getAllByRole('button', { name: 'Alice' })).toHaveLength(1);
  });

  it('keeps a silent group recipient reachable when the window holds only incoming messages', async () => {
    const onOpenPerson = vi.fn();
    render(ChatThread, {
      messages: [bubble(1, { recipientParticipants: [{ display: 'You', participantID: 99 }, { display: 'Bea <+15550111>', participantID: 21 }] })],
      title: 'Trail crew',
      activeId: 1,
      onOpenPerson,
    });
    await fireEvent.click(screen.getByRole('button', { name: 'Bea' }));
    expect(onOpenPerson).toHaveBeenCalledWith(21, 1);
  });

  it('expands the header list to reach participants beyond the sixth', async () => {
    const onOpenPerson = vi.fn();
    const senders = Array.from({ length: 7 }, (_, index) => bubble(index + 1, { sender: `Person ${index + 1}`, senderParticipantID: 100 + index }));
    render(ChatThread, { messages: senders, title: 'Big group', activeId: 1, onOpenPerson });
    const header = screen.getByRole('banner');
    expect(within(header).queryByRole('button', { name: 'Person 7' })).toBeNull();
    await fireEvent.click(within(header).getByRole('button', { name: 'and 1 more' }));
    await fireEvent.click(within(header).getByRole('button', { name: 'Person 7' }));
    expect(onOpenPerson).toHaveBeenCalledWith(106, 1);
  });

  it('renders the selected message through the archived content frame and offers its plain text', async () => {
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({ message_id: 1, recordings: [] }));
    const html = '<p>See <a href="https://example.org/guide">the guide</a></p>';
    const { container } = render(ChatThread, {
      messages: [bubble(1, { body: 'See the guide', bodyHtml: html }), bubble(2, { body: 'Second', bodyHtml: html })],
      activeId: 1,
      client: createAPIClient(fetchFn),
    });
    await waitFor(() => expect(container.querySelector('iframe')?.getAttribute('srcdoc')).toContain('the guide'));
    // Only the selected bubble loads a frame; the other keeps its plain text.
    expect(container.querySelectorAll('iframe')).toHaveLength(1);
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

  it('shows a voice note once, as its recording, when the selected bubble has one', async () => {
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({
      message_id: 1,
      recordings: [{ attachment_id: 5, filename: 'voice.ogg', size_bytes: 44, state: 'processing' }],
    }));
    const attachments: ArchiveAttachment[] = [{ id: 5, stored: true, filename: 'voice.ogg', mimeType: 'audio/ogg', sizeBytes: 44, mediaType: 'audio' }];
    render(ChatThread, { messages: [bubble(1, { attachments })], activeId: 1, client: createAPIClient(fetchFn) });
    const article = screen.getByRole('article', { name: 'Message 1' });
    await waitFor(() => expect(article.querySelector('.recordings')).not.toBeNull());
    await waitFor(() => expect(article.querySelectorAll('.file')).toHaveLength(0));
    expect(within(article).getAllByText('voice.ogg')).toHaveLength(1);
    expect(within(article).getByRole('link', { name: 'voice.ogg' }).getAttribute('href')).toBe('/api/v1/files/5/content');
  });

  it('tells people with the same display name apart by participant', async () => {
    const onOpenPerson = vi.fn();
    render(ChatThread, {
      messages: [bubble(1, { sender: 'Sam', senderParticipantID: 1 }), bubble(2, { sender: 'Sam', senderParticipantID: 2 })],
      title: 'Team',
      activeId: 1,
      onOpenPerson,
    });
    const header = screen.getByRole('banner');
    const people = within(header).getAllByRole('button', { name: 'Sam' });
    expect(people).toHaveLength(2);
    await fireEvent.click(people[1]!);
    expect(onOpenPerson).toHaveBeenCalledWith(2, 1);
    // Each sender starts a run, so each bubble names its sender.
    expect(screen.getByRole('article', { name: 'Message 1' }).querySelector('.sender')).not.toBeNull();
    expect(screen.getByRole('article', { name: 'Message 2' }).querySelector('.sender')).not.toBeNull();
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

  it('links the related message of the selected bubble', () => {
    render(ChatThread, { messages: [bubble(1, { relatedMessageId: 90 })], activeId: 1 });
    expect(screen.getByRole('link', { name: 'Open meeting' }).getAttribute('href')).toBe('/messages/90');
  });

  it('loads recordings for the selected bubble with attachments', async () => {
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({ message_id: 2, recordings: [] }));
    const attachments: ArchiveAttachment[] = [{ id: 5, stored: true, filename: 'voice.ogg', mimeType: 'audio/ogg', sizeBytes: 44, mediaType: 'audio' }];
    render(ChatThread, { messages: [bubble(1, { attachments }), bubble(2, { attachments })], activeId: 2, client: createAPIClient(fetchFn) });
    await waitFor(() => expect(paths(fetchFn)).toContain('/api/v1/messages/2/recordings'));
    expect(paths(fetchFn)).not.toContain('/api/v1/messages/1/recordings');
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
    const view = render(ChatThread, { props: { messages: [bubble(1), bubble(2)], activeId: 1, client: api }, context: new Map([[kataReadinessKey, readiness]]) });
    await waitFor(() => expect(paths(fetchFn).filter((path) => path.endsWith('/kata/issues'))).toHaveLength(1));
    expect(await screen.findAllByRole('button', { name: /^More actions for .+ on / })).toHaveLength(1);
    await view.rerender({ activeId: 2 });
    await waitFor(() => expect(paths(fetchFn).filter((path) => path.endsWith('/kata/issues'))).toHaveLength(2));
    readiness.dispose();
  });

  it('previews photos through the bounded thumbnail and falls back to a download tile', async () => {
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({ message_id: 1, recordings: [] }));
    const attachments: ArchiveAttachment[] = [
      { id: 5, stored: true, filename: 'big.jpg', mimeType: 'image/jpeg', sizeBytes: 50_000_000, mediaType: 'image' },
      { id: 6, stored: true, filename: 'IMG_1.heic', mimeType: 'image/heic', sizeBytes: 2_000, mediaType: 'image' },
      { id: 7, stored: false, filename: 'gone.jpg', mimeType: 'image/jpeg', sizeBytes: 2_000, mediaType: 'image' },
    ];
    render(ChatThread, { messages: [bubble(1, { attachments })], activeId: 1, client: createAPIClient(fetchFn) });
    const article = screen.getByRole('article', { name: 'Message 1' });
    // Over the preview size limit: the bounded thumbnail shows its own failure state and links to the file.
    expect(within(article).getByText('No preview').closest('a')?.getAttribute('href')).toBe('/api/v1/files/5/content');
    expect(article.querySelector('img')).toBeNull();
    expect(paths(fetchFn)).not.toContain('/api/v1/files/5/content');
    expect(within(article).getByRole('link', { name: /IMG_1\.heic/ }).getAttribute('download')).toBe('IMG_1.heic');
    expect(within(article).getByText('Not archived')).toBeTruthy();
  });
});
