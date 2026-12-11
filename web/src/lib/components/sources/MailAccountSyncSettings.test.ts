import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { expect, it, vi } from 'vitest';
import { createAPIClient } from '../../api/client';
import { formatDateTime } from '../../util/format';
import MailAccountSyncSettings from './MailAccountSyncSettings.svelte';

it('reconnects when the restart response is lost', async () => {
  let restarted = false;
  const onRestart = vi.fn();
  const fetcher = vi.fn<typeof fetch>(async (input) => {
    const request = input as Request;
    if (request.method === 'POST') { restarted = true; throw new TypeError('connection lost'); }
    if (new URL(request.url).pathname === '/api/v1/settings') return Response.json({ instance_id: restarted ? 'new' : 'old' });
    return Response.json({ enabled: false, schedule: '', skip_spam_trash: false, pending_restart: !restarted }, { headers: { ETag: '"one"' } });
  });
  render(MailAccountSyncSettings, { client: createAPIClient(fetcher), sourceID: 1, sourceType: 'gmail', onRestart });
  await fireEvent.click(await screen.findByRole('button', { name: 'Restart now' }));
  await waitFor(() => expect(onRestart).toHaveBeenCalledOnce(), { timeout: 5000 });
});

it('saves IMAP folder names with commas and restarts', async () => {
  let restarted = false;
  let loads = 0;
  let polls = 0;
  let loadsAtOldResponse = 0;
  let refreshedAtOldResponse = false;
  const onRestart = vi.fn();
  const fetcher = vi.fn<typeof fetch>(async (input) => {
    const request = input as Request;
    const path = new URL(request.url).pathname;
    if (request.method === 'POST') { expect(path).toBe('/api/v1/daemon/restart'); restarted = true; return new Response(null, { status: 202 }); }
    if (request.method === 'PUT') {
      expect(path).toBe('/api/v1/sources/1/sync-settings');
      expect(await request.json()).toEqual({ skip_folders: ['Junk', 'Lists, Work'] });
      expect(request.headers.get('If-Match')).toBe('"one"');
      return Response.json({ enabled: true, schedule: '0 */6 * * *', next_sync_at: '2026-07-19T18:00:00Z', skip_folders: ['Junk', 'Lists, Work'], pending_restart: true }, { headers: { ETag: '"two"' } });
    }
    if (path !== '/api/v1/sources/1/sync-settings') {
      expect(path).toBe('/api/v1/settings');
      expect(request.method).toBe('GET');
      if (restarted) polls++;
      if (polls === 1) { loadsAtOldResponse = loads; refreshedAtOldResponse = onRestart.mock.calls.length > 0; }
      return Response.json({ instance_id: polls < 2 ? 'old' : 'new' });
    }
    expect(request.method).toBe('GET');
    loads++;
    return Response.json({ enabled: true, schedule: '0 */6 * * *', next_sync_at: '2026-07-19T18:00:00Z', skip_folders: restarted ? ['Junk', 'Lists, Work'] : ['Junk'], pending_restart: false }, { headers: { ETag: '"one"' } });
  });
  render(MailAccountSyncSettings, { client: createAPIClient(fetcher), sourceID: 1, sourceType: 'imap', onRestart });
  const input = await screen.findByLabelText('Skip folders');
  expect(screen.getByText('At :00 past every 6th hour', { selector: 'span' })).toBeDefined();
  expect(screen.getByText(formatDateTime('2026-07-19T18:00:00Z'))).toBeDefined();
  await fireEvent.input(input, { target: { value: 'Junk\nLists, Work' } });
  await fireEvent.click(screen.getByRole('button', { name: 'Save' }));
  await fireEvent.click(await screen.findByRole('button', { name: 'Restart now' }));
  await waitFor(() => expect(restarted).toBe(true));
  await waitFor(() => expect(loads).toBe(2), { timeout: 5000 });
  await waitFor(() => expect(onRestart).toHaveBeenCalledOnce());
  expect(polls).toBe(2);
  expect(loadsAtOldResponse).toBe(1);
  expect(refreshedAtOldResponse).toBe(false);
  await waitFor(() => expect(screen.queryByText('Restarting…')).toBeNull());
  expect(((await screen.findByLabelText('Skip folders')) as HTMLTextAreaElement).value).toBe('Junk\nLists, Work');
});

it('keeps a Gmail draft after a 412 response', async () => {
  let sent: unknown;
  const fetcher = vi.fn<typeof fetch>(async (input) => {
    const request = input as Request;
    if (request.method === 'PUT') {
      sent = await request.json();
      return Response.json({ message: 'The config file changed; reload settings and retry' }, { status: 412 });
    }
    return Response.json({ enabled: false, schedule: '0 2 * * *', skip_spam_trash: false, pending_restart: false }, { headers: { ETag: '"one"' } });
  });
  render(MailAccountSyncSettings, { client: createAPIClient(fetcher), sourceID: 1, sourceType: 'gmail' });
  const toggle = await screen.findByRole('switch', { name: 'Sync on a schedule' });
  await fireEvent.click(toggle);
  await fireEvent.click(screen.getByRole('button', { name: 'Save' }));
  await waitFor(() => expect(screen.getByText('Settings changed elsewhere.')).toBeDefined());
  expect(sent).toEqual({ enabled: true, schedule: '0 2 * * *' });
  expect((toggle as HTMLInputElement).checked).toBe(true);
  expect(screen.getByRole('button', { name: 'Reload' })).toBeDefined();
});

it.each([true, false])('shows Gmail settings with pending restart %s', async (pending) => {
  const fetcher = vi.fn<typeof fetch>(async () => Response.json({ enabled: true, schedule: '0 2 * * *', skip_spam_trash: true, shared_schedule: ['Teams'], pending_restart: pending }, { headers: { ETag: '"one"' } }));
  render(MailAccountSyncSettings, { client: createAPIClient(fetcher), sourceID: 1, sourceType: 'gmail' });
  expect(await screen.findByRole('switch', { name: 'Skip Spam and Trash' })).toBeDefined();
  expect(screen.getByText('This schedule also syncs Teams for this address.')).toBeDefined();
  expect(screen.queryByLabelText('Skip folders')).toBeNull();
  if (pending) {
    expect(screen.getByRole('button', { name: 'Restart now' })).toBeDefined();
    expect(screen.getByText('Changes apply after restart. Scheduled syncs and Sync now use the previous settings until then.')).toBeDefined();
  } else {
    expect(screen.queryByRole('button', { name: 'Restart now' })).toBeNull();
  }
});

it('shows Retry when settings cannot load', async () => {
  const fetcher = vi.fn<typeof fetch>(async () => Response.json({ message: 'Unable to load settings.' }, { status: 500 }));
  render(MailAccountSyncSettings, { client: createAPIClient(fetcher), sourceID: 1, sourceType: 'gmail' });
  expect(await screen.findByText('Unable to load settings.')).toBeDefined();
  expect(screen.getByRole('button', { name: 'Retry' })).toBeDefined();
  expect(screen.queryByRole('switch', { name: 'Sync on a schedule' })).toBeNull();
});

it('points to manual sync when disabling the schedule', async () => {
  let disabled = false;
  let restarted = false;
  const onRestart = vi.fn();
  const fetcher = vi.fn<typeof fetch>(async (input) => {
    const request = input as Request;
    const path = new URL(request.url).pathname;
    if (request.method === 'PUT') {
      expect(await request.json()).toEqual({ enabled: false, schedule: '0 2 * * *' });
      disabled = true;
    }
    if (request.method === 'POST') { restarted = true; return new Response(null, { status: 202 }); }
    if (path === '/api/v1/settings') return Response.json({ instance_id: restarted ? 'new' : 'old' });
    return Response.json({ enabled: !disabled, schedule: '0 2 * * *', pending_restart: disabled && !restarted }, { headers: { ETag: '"one"' } });
  });
  render(MailAccountSyncSettings, { client: createAPIClient(fetcher), sourceID: 42, sourceType: 'imap', onRestart });
  await fireEvent.click(await screen.findByRole('switch', { name: 'Sync on a schedule' }));
  expect(screen.getByText('After restart, the sync button is replaced by the manual command under Sync.')).toBeDefined();
  await fireEvent.click(screen.getByRole('button', { name: 'Save' }));
  await fireEvent.click(await screen.findByRole('button', { name: 'Restart now' }));
  await waitFor(() => expect(onRestart).toHaveBeenCalledOnce(), { timeout: 5000 });
  expect(screen.getByText('After restart, the sync button is replaced by the manual command under Sync.')).toBeDefined();
  expect(screen.queryByRole('button', { name: 'Restart now' })).toBeNull();
});
