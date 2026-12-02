import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { expect, it, vi } from 'vitest';
import { createAPIClient } from '../../api/client';
import MailAccountSyncSettings from './MailAccountSyncSettings.svelte';

it('saves IMAP folder names with commas and opens restart settings', async () => {
  const openSettings = vi.fn();
  const fetcher = vi.fn<typeof fetch>(async (input) => {
    const request = input as Request;
    if (request.method === 'PUT') {
      expect(await request.json()).toEqual({ skip_folders: ['Junk', 'Lists, Work'] });
      expect(request.headers.get('If-Match')).toBe('"one"');
      return Response.json({ enabled: true, schedule: '0 2 * * *', skip_folders: ['Junk', 'Lists, Work'], pending_restart: true }, { headers: { ETag: '"two"' } });
    }
    return Response.json({ enabled: true, schedule: '0 2 * * *', skip_folders: ['Junk'], pending_restart: false }, { headers: { ETag: '"one"' } });
  });
  render(MailAccountSyncSettings, { client: createAPIClient(fetcher), sourceID: 1, sourceType: 'imap', onOpenSettings: openSettings });
  const input = await screen.findByLabelText('Skip folders');
  await fireEvent.input(input, { target: { value: 'Junk\nLists, Work' } });
  await fireEvent.click(screen.getByRole('button', { name: 'Save' }));
  await fireEvent.click(await screen.findByRole('button', { name: 'Restart in Settings' }));
  expect(openSettings).toHaveBeenCalledOnce();
});

it('keeps a Gmail draft after a conflict', async () => {
  const fetcher = vi.fn<typeof fetch>(async (input) => {
    const request = input as Request;
    if (request.method === 'PUT') return Response.json({ message: 'Changed' }, { status: 412 });
    return Response.json({ enabled: false, schedule: '0 2 * * *', skip_spam_trash: false, pending_restart: false }, { headers: { ETag: '"one"' } });
  });
  render(MailAccountSyncSettings, { client: createAPIClient(fetcher), sourceID: 1, sourceType: 'gmail', onOpenSettings: vi.fn() });
  const toggle = await screen.findByRole('switch', { name: 'Skip Spam and Trash' });
  await fireEvent.click(toggle);
  await fireEvent.click(screen.getByRole('button', { name: 'Save' }));
  await waitFor(() => expect(screen.getByText('Settings changed elsewhere.')).toBeDefined());
  expect((toggle as HTMLInputElement).checked).toBe(true);
  expect(screen.getByRole('button', { name: 'Reload' })).toBeDefined();
});

it('shows the pending restart from the server when reopened', async () => {
  const openSettings = vi.fn();
  const fetcher = vi.fn<typeof fetch>(async () => Response.json({ enabled: true, schedule: '0 2 * * *', skip_spam_trash: true, pending_restart: true }, { headers: { ETag: '"one"' } }));
  render(MailAccountSyncSettings, { client: createAPIClient(fetcher), sourceID: 1, sourceType: 'gmail', onOpenSettings: openSettings });
  await fireEvent.click(await screen.findByRole('button', { name: 'Restart in Settings' }));
  expect(openSettings).toHaveBeenCalledOnce();
});

it('shows the Gmail import rule for the legacy empty source type', async () => {
  const fetcher = vi.fn<typeof fetch>(async () => Response.json({ enabled: false, schedule: '', skip_spam_trash: false, pending_restart: false }, { headers: { ETag: '"one"' } }));
  render(MailAccountSyncSettings, { client: createAPIClient(fetcher), sourceID: 1, sourceType: '', onOpenSettings: vi.fn() });
  expect(await screen.findByRole('switch', { name: 'Skip Spam and Trash' })).toBeDefined();
  expect(screen.queryByRole('button', { name: 'Restart in Settings' })).toBeNull();
  expect(screen.queryByLabelText('Skip folders')).toBeNull();
});

it('shows Retry when settings cannot load', async () => {
  const fetcher = vi.fn<typeof fetch>(async () => Response.json({ message: 'Restart msgvault to finish updating schedules' }, { status: 409 }));
  render(MailAccountSyncSettings, { client: createAPIClient(fetcher), sourceID: 1, sourceType: 'gmail', onOpenSettings: vi.fn() });
  expect(await screen.findByText('Restart msgvault to finish updating schedules')).toBeDefined();
  expect(screen.getByRole('button', { name: 'Retry' })).toBeDefined();
  expect(screen.queryByRole('switch', { name: 'Sync on a schedule' })).toBeNull();
});

it('keeps the draft when schedule conversion is pending', async () => {
  const fetcher = vi.fn<typeof fetch>(async (input) => {
    const request = input as Request;
    if (request.method === 'PUT') return Response.json({ message: 'Restart msgvault to finish updating schedules' }, { status: 409 });
    return Response.json({ enabled: false, schedule: '', skip_spam_trash: false, pending_restart: false }, { headers: { ETag: '"one"' } });
  });
  render(MailAccountSyncSettings, { client: createAPIClient(fetcher), sourceID: 1, sourceType: 'gmail', onOpenSettings: vi.fn() });
  const toggle = await screen.findByRole('switch', { name: 'Skip Spam and Trash' });
  await fireEvent.click(toggle);
  await fireEvent.click(screen.getByRole('button', { name: 'Save' }));
  expect(await screen.findByText('Restart msgvault to finish updating schedules')).toBeDefined();
  expect((toggle as HTMLInputElement).checked).toBe(true);
});

it('saves a schedule without unchanged import rules', async () => {
  const fetcher = vi.fn<typeof fetch>(async (input) => {
    const request = input as Request;
    if (request.method === 'PUT') {
      expect(await request.json()).toEqual({ enabled: true, schedule: '0 2 * * *' });
      return Response.json({ enabled: true, schedule: '0 2 * * *', skip_spam_trash: false, pending_restart: true }, { headers: { ETag: '"two"' } });
    }
    return Response.json({ enabled: false, schedule: '0 2 * * *', skip_spam_trash: false, pending_restart: false }, { headers: { ETag: '"one"' } });
  });
  render(MailAccountSyncSettings, { client: createAPIClient(fetcher), sourceID: 1, sourceType: 'gmail', onOpenSettings: vi.fn() });
  await fireEvent.click(await screen.findByRole('switch', { name: 'Sync on a schedule' }));
  await fireEvent.click(screen.getByRole('button', { name: 'Save' }));
  expect(await screen.findByRole('button', { name: 'Restart in Settings' })).toBeDefined();
});
