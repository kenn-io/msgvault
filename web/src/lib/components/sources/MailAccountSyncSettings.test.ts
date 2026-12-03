import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { expect, it, vi } from 'vitest';
import { createAPIClient } from '../../api/client';
import { formatDateTime } from '../../util/format';
import MailAccountSyncSettings from './MailAccountSyncSettings.svelte';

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

it.each([
  { status: 412, message: 'Settings changed elsewhere.' }
])('keeps a Gmail draft after a $status response', async ({ status, message }) => {
  const fetcher = vi.fn<typeof fetch>(async (input) => {
    const request = input as Request;
    if (request.method === 'PUT') return Response.json({ message }, { status });
    return Response.json({ enabled: false, schedule: '0 2 * * *', skip_spam_trash: false, pending_restart: false }, { headers: { ETag: '"one"' } });
  });
  render(MailAccountSyncSettings, { client: createAPIClient(fetcher), sourceID: 1, sourceType: 'gmail' });
  const toggle = await screen.findByRole('switch', { name: 'Skip Spam and Trash' });
  await fireEvent.click(toggle);
  await fireEvent.click(screen.getByRole('button', { name: 'Save' }));
  await waitFor(() => expect(screen.getByText(message)).toBeDefined());
  expect((toggle as HTMLInputElement).checked).toBe(true);
  if (status === 412) expect(screen.getByRole('button', { name: 'Reload' })).toBeDefined();
});

it('shows the pending restart from the server when reopened', async () => {
  const fetcher = vi.fn<typeof fetch>(async () => Response.json({ enabled: true, schedule: '0 2 * * *', skip_spam_trash: true, pending_restart: true }, { headers: { ETag: '"one"' } }));
  render(MailAccountSyncSettings, { client: createAPIClient(fetcher), sourceID: 1, sourceType: 'gmail' });
  expect(await screen.findByRole('button', { name: 'Restart now' })).toBeDefined();
  expect(screen.getByText('Changes apply after restart. Scheduled syncs and Sync now use the previous settings until then.')).toBeDefined();
});

it('shows the Gmail import rule for the legacy empty source type', async () => {
  const fetcher = vi.fn<typeof fetch>(async () => Response.json({ enabled: false, schedule: '', skip_spam_trash: false, pending_restart: false }, { headers: { ETag: '"one"' } }));
  render(MailAccountSyncSettings, { client: createAPIClient(fetcher), sourceID: 1, sourceType: '' });
  expect(await screen.findByRole('switch', { name: 'Skip Spam and Trash' })).toBeDefined();
  expect(screen.queryByRole('button', { name: 'Restart now' })).toBeNull();
  expect(screen.queryByLabelText('Skip folders')).toBeNull();
});

it('shows Retry when settings cannot load', async () => {
  const fetcher = vi.fn<typeof fetch>(async () => Response.json({ message: 'Unable to load settings.' }, { status: 409 }));
  render(MailAccountSyncSettings, { client: createAPIClient(fetcher), sourceID: 1, sourceType: 'gmail' });
  expect(await screen.findByText('Unable to load settings.')).toBeDefined();
  expect(screen.getByRole('button', { name: 'Retry' })).toBeDefined();
  expect(screen.queryByRole('switch', { name: 'Sync on a schedule' })).toBeNull();
});

it('saves a schedule without unchanged import rules', async () => {
  let sent: unknown;
  const fetcher = vi.fn<typeof fetch>(async (input) => {
    const request = input as Request;
    if (request.method === 'PUT') {
      expect(new URL(request.url).pathname).toBe('/api/v1/sources/1/sync-settings');
      sent = await request.json();
      return Response.json({ enabled: true, schedule: '0 2 * * *', skip_spam_trash: false, pending_restart: true }, { headers: { ETag: '"two"' } });
    }
    expect(request.method).toBe('GET');
    expect(new URL(request.url).pathname).toBe('/api/v1/sources/1/sync-settings');
    return Response.json({ enabled: false, schedule: '0 2 * * *', skip_spam_trash: false, pending_restart: false }, { headers: { ETag: '"one"' } });
  });
  render(MailAccountSyncSettings, { client: createAPIClient(fetcher), sourceID: 1, sourceType: 'gmail' });
  await fireEvent.click(await screen.findByRole('switch', { name: 'Sync on a schedule' }));
  await fireEvent.click(screen.getByRole('button', { name: 'Save' }));
  await waitFor(() => expect(sent).toEqual({ enabled: true, schedule: '0 2 * * *' }));
});


it('names other sources sharing the schedule', async () => {
  const fetcher = vi.fn<typeof fetch>(async () => Response.json({ enabled: true, schedule: '0 2 * * *', shared_schedule: ['Teams'], pending_restart: false }, { headers: { ETag: '"one"' } }));
  render(MailAccountSyncSettings, { client: createAPIClient(fetcher), sourceID: 1, sourceType: 'gmail' });
  expect(await screen.findByText('This schedule also syncs Teams for this address.')).toBeDefined();
});
