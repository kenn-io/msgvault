import { render, screen, within } from '@testing-library/svelte';
import { afterEach, expect, it } from 'vitest';
import App from './App.svelte';
import { parseExploreURLState } from './lib/explore/state.svelte';
import { createSessionController } from './lib/api/session.svelte';

afterEach(() => history.replaceState(null, '', '/'));

function archiveSession(messageType: string, requested: string[] = [], started: Promise<void> = Promise.resolve()) {
  const message = {
    id: 42001, source_id: 3, source_message_id: 'source-message', conversation_id: 71,
    subject: 'Linked message', message_type: messageType, from: 'sender@example.com',
    to: ['reader@example.com'], sent_at: '2020-01-01T12:00:00Z', snippet: 'Old message',
    labels: [], has_attachments: false, size_bytes: 20, body: 'The requested old message', attachments: [],
  };
  return createSessionController(async (input) => {
    const request = input instanceof Request ? input : new Request(input);
    const url = new URL(request.url);
    requested.push(url.pathname + url.search);
    if (url.pathname === '/api/session') return started.then(() => Response.json({ auth_mode: 'loopback', https: false, plain_http_warning: false }));
    if (url.pathname === '/api/v1/settings') return Response.json({ settings: [], pending_restart: false });
    if (url.pathname === '/api/v1/explore') {
      return Response.json({ rows: [], total_count: 0, cache_revision: 'links', search_provenance: {} });
    }
    if (url.pathname === '/api/v1/messages/42001') return Response.json(message);
    if (url.pathname === '/api/v1/conversations/71') {
      expect(url.searchParams.get('anchor')).toBe('42001');
      expect(url.searchParams.get('before')).toBe('25');
      expect(url.searchParams.get('after')).toBe('25');
      return Response.json({ id: 71, anchor_id: 42001, messages: [message], has_before: true, has_after: true, total: 100000 });
    }
    return Response.json({ message: 'Unexpected request' }, { status: 404 });
  });
}

it.each(['email', 'whatsapp'])('opens a direct %s message in the shell', async (messageType) => {
  history.replaceState(null, '', '/messages/42001');
  const requested: string[] = [];
  render(App, { session: archiveSession(messageType, requested) });
  const reader = await screen.findByRole('complementary', { name: 'Reading pane: Linked message' });
  expect((await within(reader).findByRole('article', { name: /^Message 42001( from |$)/ })).textContent).toContain('The requested old message');
  expect(screen.getByRole('navigation', { name: 'Primary' })).toBeDefined();
  expect(screen.getByRole('searchbox', { name: 'Search messages' })).toBeDefined();
  expect(location.pathname).toBe('/');
  expect(parseExploreURLState(location.search).selectedRow).toBe('recording:42001');
  expect(requested.filter((path) => path === '/api/v1/messages/42001')).toHaveLength(1);
});

it('opens a message link a host app pushes into the open shell', async () => {
  render(App, { session: archiveSession('email') });
  await screen.findByRole('searchbox', { name: 'Search messages' });
  history.pushState(null, '', '/messages/42001');
  dispatchEvent(new PopStateEvent('popstate'));
  const reader = await screen.findByRole('complementary', { name: 'Reading pane: Linked message' });
  expect((await within(reader).findByRole('article', { name: /^Message 42001( from |$)/ })).textContent).toContain('The requested old message');
  expect(location.pathname).toBe('/');
  expect(parseExploreURLState(location.search).selectedRow).toBe('recording:42001');
});

it('opens a message link a host app pushes while the page is starting', async () => {
  let start!: () => void;
  render(App, { session: archiveSession('email', [], new Promise<void>(resolve => { start = resolve; })) });
  history.pushState(null, '', '/messages/42001');
  dispatchEvent(new PopStateEvent('popstate'));
  start();
  const reader = await screen.findByRole('complementary', { name: 'Reading pane: Linked message' });
  expect((await within(reader).findByRole('article', { name: /^Message 42001( from |$)/ })).textContent).toContain('The requested old message');
  expect(location.pathname).toBe('/');
});
