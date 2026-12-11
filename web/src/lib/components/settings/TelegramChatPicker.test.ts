import { fireEvent, render, screen } from '@testing-library/svelte';
import { describe, expect, it, vi } from 'vitest';
import { createAPIClient } from '../../api/client';
import TelegramChatPicker, { mergeChats, usernamesLast } from './TelegramChatPicker.svelte';

type Chat = { account: string; key: string; type: 'private' | 'bot' | 'saved' | 'group' | 'channel'; title: string; username?: string };

const archived: Chat[] = [
  { account: 'user1', key: 'chat22', type: 'group', title: 'Book club' },
  { account: 'user1', key: 'user33', type: 'private', title: 'Grace Example', username: 'grace' },
];
const live: Chat[] = [
  { account: 'user1', key: 'user11', type: 'private', title: 'Ada Example' },
  { account: 'user1', key: 'chat22', type: 'group', title: 'Book club (renamed)' },
];

function chatsClient(refreshBody: unknown = { chats: live, errors: [] }) {
  const requests: string[] = [];
  const client = createAPIClient(async (input) => {
    const request = input instanceof Request ? input : new Request(input);
    const url = new URL(request.url);
    requests.push(`${request.method} ${url.pathname}`);
    if (request.method === 'GET' && url.pathname === '/api/v1/telegram/chats') return Response.json({ chats: archived, errors: [] });
    if (request.method === 'POST' && url.pathname === '/api/v1/telegram/chats/refresh') return Response.json(refreshBody);
    throw new Error(`Unexpected ${request.method} ${url.pathname}`);
  });
  return { client, requests };
}

describe('Telegram chat picker', () => {
  it('keeps one chat per key and lets the later list win', () => {
    expect(mergeChats([archived[0]], live).map((chat) => chat.title)).toEqual(['Ada Example', 'Book club (renamed)']);
  });

  it('keeps the username of an archived chat that another archive lists without one', () => {
    const synced: Chat = { account: 'user1', key: 'user33', type: 'private', title: 'Grace Example', username: 'grace' };
    const imported: Chat = { account: 'export', key: 'user33', type: 'private', title: 'Grace Example' };
    expect(mergeChats(usernamesLast([synced, imported]))[0].username).toBe('grace');
    expect(mergeChats([synced], [imported])[0].username).toBeUndefined();
  });

  it('names chips from the local list without asking Telegram', async () => {
    const { client, requests } = chatsClient();
    render(TelegramChatPicker, { client, included: ['chat22'], excluded: [], onchange: vi.fn() });
    expect(await screen.findByText('Book club')).toBeTruthy();
    expect(requests).toEqual(['GET /api/v1/telegram/chats']);
  });

  it('shows a stored username next to the title without asking Telegram', async () => {
    const { client, requests } = chatsClient();
    render(TelegramChatPicker, { client, included: [], excluded: [], onchange: vi.fn() });
    await fireEvent.click(screen.getByRole('button', { name: /Choose exceptions/ }));
    expect(await screen.findByText('Grace Example @grace')).toBeTruthy();
    expect(requests).toEqual(['GET /api/v1/telegram/chats']);
  });

  it('cancels a refresh when the picker closes, so Telegram is not held', async () => {
    let signal: AbortSignal | undefined;
    const client = createAPIClient(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (request.method === 'GET') return Response.json({ chats: archived, errors: [] });
      signal = request.signal;
      return new Promise<Response>(() => {});
    });
    const { unmount } = render(TelegramChatPicker, { client, included: [], excluded: [], onchange: vi.fn() });
    await fireEvent.click(screen.getByRole('button', { name: 'Refresh chat list' }));
    await vi.waitFor(() => expect(signal).toBeDefined());
    unmount();
    expect(signal!.aborted).toBe(true);
  });

  it('reports a failed archived chat load and loads again without Telegram', async () => {
    const requests: string[] = [];
    let failures = 1;
    const client = createAPIClient(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request.method + ' ' + new URL(request.url).pathname);
      if (failures-- > 0) return Response.json({ error: 'boom' }, { status: 500 });
      return Response.json({ chats: archived, errors: [] });
    });
    render(TelegramChatPicker, { client, included: ['chat22'], excluded: [], onchange: vi.fn() });
    expect((await screen.findByRole('alert')).textContent).toContain('Could not load the archived chats.');
    await fireEvent.click(screen.getByRole('button', { name: 'Load again' }));
    expect(await screen.findByText('Book club')).toBeTruthy();
    expect(screen.queryByRole('alert')).toBeNull();
    expect(requests).toEqual(['GET /api/v1/telegram/chats', 'GET /api/v1/telegram/chats']);
  });

  it('asks Telegram only when the user refreshes the list', async () => {
    const { client, requests } = chatsClient();
    render(TelegramChatPicker, { client, included: ['chat22'], excluded: [], onchange: vi.fn() });
    await screen.findByText('Book club');
    await fireEvent.click(screen.getByRole('button', { name: /Choose chats/ }));
    expect(requests).toEqual(['GET /api/v1/telegram/chats']);

    await fireEvent.click(screen.getByRole('button', { name: /Refresh chat list/ }));
    expect(await screen.findByText('Chat list updated')).toBeTruthy();
    expect(requests).toEqual(['GET /api/v1/telegram/chats', 'POST /api/v1/telegram/chats/refresh']);
    expect(screen.getAllByText('Book club (renamed)').length).toBeGreaterThan(0);
  });

  it('drops a chat that a later refresh no longer returns', async () => {
    const bodies = [
      { chats: live, errors: [] },
      { chats: [live[1]], errors: [] },
    ];
    const client = createAPIClient(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (request.method === 'GET') return Response.json({ chats: archived, errors: [] });
      return Response.json(bodies.shift());
    });
    render(TelegramChatPicker, { client, included: [], excluded: [], onchange: vi.fn() });
    const refresh = screen.getByRole('button', { name: /Refresh chat list/ });
    await fireEvent.click(refresh);
    await screen.findByText('Chat list updated');
    await fireEvent.click(screen.getByRole('button', { name: /Choose exceptions/ }));
    expect(await screen.findByText('Ada Example')).toBeTruthy();
    await fireEvent.click(refresh);
    await vi.waitFor(() => expect(screen.queryByText('Ada Example')).toBeNull());
  });

  it('tells the user to add an account when a refresh finds none', async () => {
    const { client } = chatsClient({ chats: [], errors: [] });
    render(TelegramChatPicker, { client, included: [], excluded: [], onchange: vi.fn() });
    await fireEvent.click(screen.getByRole('button', { name: /Refresh chat list/ }));
    expect((await screen.findByRole('alert')).textContent).toContain('No Telegram account. Add one with msgvault add-telegram.');
    expect(screen.queryByText('Chat list updated')).toBeNull();
  });

  it('shows each account that failed and offers to retry', async () => {
    const { client } = chatsClient({ chats: [], errors: [{ account: 'user1', code: 'busy', message: 'A sync is using this account. Try again when it ends.' }] });
    render(TelegramChatPicker, { client, included: [], excluded: [], onchange: vi.fn() });
    await fireEvent.click(screen.getByRole('button', { name: /Refresh chat list/ }));
    expect(await screen.findByText('user1: A sync is using this account. Try again when it ends.')).toBeTruthy();
    expect(screen.getByRole('button', { name: /Retry refresh/ })).toBeTruthy();
  });
});
