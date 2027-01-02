import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { afterEach, expect, it, vi } from 'vitest';
import { createAPIClient } from '../../api/client';
import { sourceStatus, syncRunStatus } from '../../jobs/fixtures.test-support';
import { receiveGoogleCallback } from '../../settings/google-return';
import SourcesWorkspace from './SourcesWorkspace.svelte';

const encoder = new TextEncoder();
const STATE = 'msgvault-oauth-synthetic';
const GOOGLE_PAGE = `https://accounts.example/auth?state=${STATE}`;

afterEach(() => {
  vi.restoreAllMocks();
  window.history.replaceState(null, '', '/');
});

/** A daemon with one Gmail source that needs a sign-in. Its sign-in stream stays open until `send`. */
function daemon() {
  const signIns: { sourceID: unknown; signal: AbortSignal }[] = [];
  const answers: unknown[] = [];
  const synced: string[] = [];
  let refuse = '';
  let send: (event: Record<string, unknown>) => void = () => { throw new Error('No sign-in stream is open'); };
  const client = createAPIClient(async input => {
    const request = input as Request;
    const { pathname } = new URL(request.url);
    if (pathname === '/api/v1/sources/status') return Response.json({ sources: [sourceStatus({
      id: 7, identifier: 'reader@example.com', display_name: 'Reader', needs_sign_in: synced.length === 0,
      latest_sync: synced.length ? syncRunStatus({ id: 10 }) : syncRunStatus({ id: 9, status: 'failed', error_message: "token is expired; re-authorize with 'msgvault add-account'" }),
    })] });
    if (pathname === '/api/v1/carddav/connections') return Response.json({ connections: [] });
    if (pathname === '/api/v1/mail-sign-in/reconnect') {
      signIns.push({ sourceID: (await request.json() as { source_id: unknown }).source_id, signal: request.signal });
      return new Response(new ReadableStream({ start(controller) { send = event => controller.enqueue(encoder.encode(`${JSON.stringify(event)}\n`)); } }));
    }
    if (pathname === '/api/v1/mail-sign-in/callback') {
      answers.push(await request.json());
      return refuse ? Response.json({ error: 'sign_in_expired', message: refuse }, { status: 409 }) : Response.json({ status: 'ok', message: '' });
    }
    if (pathname.startsWith('/api/v1/sync/')) { synced.push(pathname); return Response.json({ status: 'accepted', message: '' }, { status: 202 }); }
    return Response.json({}, { status: 404 });
  });
  return { client, signIns, answers, synced, send: (event: Record<string, unknown>) => send(event), refuse: (message: string) => { refuse = message; } };
}

async function openReconnect(api: ReturnType<typeof daemon>, loopback: boolean) {
  render(SourcesWorkspace, { client: api.client });
  await fireEvent.click(await screen.findByRole('button', { name: 'Reconnect Reader' }));
  const dialog = await screen.findByRole('dialog', { name: 'Reconnect reader@example.com' });
  await waitFor(() => expect(api.signIns).toHaveLength(1));
  expect(api.signIns[0]!.sourceID).toBe(7);
  api.send({ type: 'url', url: GOOGLE_PAGE, loopback });
  const open = vi.spyOn(window, 'open').mockReturnValue(null);
  const button = within(dialog).getByRole('button', { name: 'Open sign-in page' }) as HTMLButtonElement;
  await waitFor(() => expect(button.disabled).toBe(false));
  await fireEvent.click(button);
  expect(open).toHaveBeenCalledWith(GOOGLE_PAGE, '_blank', 'noreferrer');
  return within(dialog);
}

it('offers Reconnect in place of Sync now and the command-line advice', async () => {
  const api = daemon();
  render(SourcesWorkspace, { client: api.client });
  const row = await screen.findByRole('row', { name: /Reader/ });
  within(row).getByText('Needs sign-in');
  expect(within(row).queryByRole('button', { name: /Sync now/ })).toBeNull();
  await fireEvent.click(within(row).getByRole('button', { name: 'Details for Reader' }));
  const panel = within(await screen.findByRole('dialog', { name: 'Reader' }));
  panel.getByRole('button', { name: 'Reconnect' });
  expect(panel.queryByText(/add-account/)).toBeNull();
});

it('finishes from the pasted localhost address, then syncs', async () => {
  const api = daemon();
  const dialog = await openReconnect(api, true);
  const address = dialog.getByLabelText('Localhost page address');
  await fireEvent.input(address, { target: { value: 'http://localhost:8089/' } });
  await fireEvent.click(dialog.getByRole('button', { name: 'Finish' }));
  dialog.getByText(/has no sign-in code/);
  expect(api.answers).toEqual([]);

  // Some browsers leave the scheme out of a copied address.
  await fireEvent.input(address, { target: { value: ` localhost:8089/callback?state=${STATE}&code=4%2Fone-time&scope=email ` } });
  api.refuse('That address is from another sign-in.');
  await fireEvent.click(dialog.getByRole('button', { name: 'Finish' }));
  await dialog.findByText('That address is from another sign-in.');
  api.refuse('');
  await fireEvent.click(dialog.getByRole('button', { name: 'Finish' }));
  await waitFor(() => expect(api.answers).toHaveLength(2));
  expect(api.answers[1]).toEqual({ state: STATE, code: '4/one-time' });
  api.send({ type: 'complete' });
  await waitFor(() => expect(api.synced).toEqual(['/api/v1/sync/reader%40example.com']));
  expect(screen.queryByRole('dialog', { name: /^Reconnect/ })).toBeNull();
});

it('finishes by itself when Google returns to msgvault', async () => {
  const api = daemon();
  const dialog = await openReconnect(api, false);
  expect(dialog.queryByLabelText('Localhost page address')).toBeNull();
  // The page Google opens, in another tab of the same browser.
  vi.spyOn(window, 'close').mockImplementation(() => undefined);
  window.history.replaceState(null, '', `/?state=${STATE}&code=one-time`);
  expect(receiveGoogleCallback()).toBe(true);
  expect(window.location.search).toBe('');
  await waitFor(() => expect(api.answers).toEqual([{ state: STATE, code: 'one-time' }]));
  api.send({ type: 'complete' });
  await waitFor(() => expect(api.synced).toHaveLength(1));
});

it('shows why sign-in failed, starts over, and cancels when closed', async () => {
  const api = daemon();
  const dialog = await openReconnect(api, true);
  api.send({ type: 'error', error: 'You signed in as other@example.com.' });
  await dialog.findByText('You signed in as other@example.com.');
  expect(api.synced).toEqual([]);
  await fireEvent.click(dialog.getByRole('button', { name: 'Try again' }));
  await waitFor(() => expect(api.signIns).toHaveLength(2));
  await fireEvent.click(dialog.getByRole('button', { name: 'Cancel' }));
  await waitFor(() => expect(api.signIns[1]!.signal.aborted).toBe(true));
});
