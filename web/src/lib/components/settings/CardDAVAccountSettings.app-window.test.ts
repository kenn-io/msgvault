/**
 * @vitest-environment-options {"url": "https://msgvault.example.invalid/"}
 */
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { createAPIClient } from '../../api/client';
import type { CardDAVAccountValues } from '../../carddav/account-settings';
import CardDAVAccountSettings from './CardDAVAccountSettings.svelte';
import CardDAVConnectionSettings from './CardDAVConnectionSettings.svelte';

const values: CardDAVAccountValues = { provider: 'google', oauthApp: 'Work App', baseURL: '', username: 'bob@example.com', passwordConfigured: false, enabled: false, schedule: '' };
const consent = 'https://accounts.google.com/o/oauth2/auth?redirect_uri=http%3A%2F%2Flocalhost%3A8089%2Fcallback';

function signInStream(request: Request, finish: Promise<void>, last = '{"type":"complete"}') {
  const encoder = new TextEncoder();
  return new Response(new ReadableStream({
    async start(controller) {
      request.signal.addEventListener('abort', () => controller.error(new DOMException('Aborted', 'AbortError')), { once: true });
      controller.enqueue(encoder.encode(`${JSON.stringify({ type: 'url', url: consent })}\n`));
      await finish;
      controller.enqueue(encoder.encode(`${last}\n`));
      controller.close();
    },
  }), { headers: { 'Content-Type': 'application/x-ndjson' } });
}

describe('CardDAVAccountSettings in an app window', () => {
  afterEach(() => { vi.restoreAllMocks(); });

  it('signs in to Google through the system browser', async () => {
    let finish!: () => void;
    const finished = new Promise<void>((resolve) => { finish = resolve; });
    const open = vi.spyOn(window, 'open').mockReturnValue(null);
    const fetchFn = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const request = input instanceof Request ? input : new Request(input, init);
      expect(new URL(request.url).pathname).toBe('/api/v1/carddav/google/sign-in');
      expect(await request.json()).toEqual({ connection: 'work', email: 'bob@example.com', oauth_app: 'Work App' });
      return signInStream(request, finished);
    });
    render(CardDAVAccountSettings, { client: createAPIClient(fetchFn), values, connection: 'work' });
    expect(screen.getByText('http://localhost:8089/callback')).toBeDefined();

    await fireEvent.click(screen.getByRole('button', { name: 'Connect Google' }));
    const link = await screen.findByRole('link', { name: 'Open sign-in page' });
    expect(link.getAttribute('href')).toBe(consent);
    expect(open).toHaveBeenCalledExactlyOnceWith(consent, '_blank', 'noreferrer');
    finish();

    expect(await screen.findByText('Google Contacts authorized. Test and save the connection to use it.')).toBeDefined();
    expect(screen.queryByRole('link', { name: 'Open sign-in page' })).toBeNull();
  });

  it('cancels a pending system-browser sign-in', async () => {
    vi.spyOn(window, 'open').mockReturnValue(null);
    const fetchFn = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const request = input instanceof Request ? input : new Request(input, init);
      if (request.signal.aborted) throw new DOMException('Aborted', 'AbortError');
      return signInStream(request, new Promise(() => undefined));
    });
    render(CardDAVAccountSettings, { client: createAPIClient(fetchFn), values });

    await fireEvent.click(screen.getByRole('button', { name: 'Connect Google' }));
    await screen.findByRole('link', { name: 'Open sign-in page' });
    await fireEvent.click(screen.getByRole('button', { name: 'Cancel sign-in' }));

    expect(await screen.findByText('Google sign-in canceled.')).toBeDefined();
    await waitFor(() => expect(screen.getByRole('button', { name: 'Connect Google' })).toBeDefined());
    expect(screen.queryByRole('link', { name: 'Open sign-in page' })).toBeNull();
  });

  it.each([
    { result: 'authorized', last: '{"type":"complete"}', message: 'Google Contacts authorized. Test and save the connection to use it.' },
    { result: 'authorized but not scheduled', last: '{"type":"error","error":"Google Contacts authorized, but scheduling failed. Save the CardDAV account to retry"}', message: 'Google Contacts authorized, but scheduling failed. Save the CardDAV account to retry' },
  ])('clears the repair notice after reauthorizing a saved connection ($result)', async ({ last, message }) => {
    vi.spyOn(window, 'open').mockReturnValue(null);
    let authorized = false;
    let statusReads = 0;
    const client = createAPIClient(async (input, init) => {
      const request = input instanceof Request ? input : new Request(input, init);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/google/sign-in')) {
        const response = signInStream(request, Promise.resolve(), last);
        authorized = true;
        return response;
      }
      if (path.endsWith('/status')) {
        statusReads++;
        return Response.json({ configured: true, available: true, credential_configured: authorized, enabled: true, scheduled: false, schedule: '', ...(authorized ? {} : { repair_reason: 'google_authorization_required' }) });
      }
      if (path.endsWith('/books')) return Response.json({ books: [] });
      return Response.json({ runs: [] });
    });
    render(CardDAVConnectionSettings, {
      client,
      values: { ...values, baseURL: 'https://www.googleapis.com/.well-known/carddav', enabled: true },
      connection: 'default', orphaned: false, onSaved: () => undefined, onAvailabilityChange: () => undefined,
    });
    expect((await screen.findByRole('alert')).textContent).toContain('Connect Google in CardDAV account settings');
    const readsBefore = statusReads;

    await fireEvent.click(screen.getByRole('button', { name: 'Connect Google' }));

    expect(await screen.findByText(message)).toBeDefined();
    await waitFor(() => {
      expect(statusReads).toBeGreaterThan(readsBefore);
      expect(screen.queryByText(/Connect Google in CardDAV account settings/)).toBeNull();
    });
  });

  it.each(['complete', 'cancel'])('releases the form without waiting on the status refresh (%s)', async (ending) => {
    vi.spyOn(window, 'open').mockReturnValue(null);
    const onAuthorized = vi.fn(() => new Promise<void>(() => undefined));
    const client = createAPIClient(async (input, init) => {
      const request = input instanceof Request ? input : new Request(input, init);
      return signInStream(request, ending === 'complete' ? Promise.resolve() : new Promise(() => undefined));
    });
    render(CardDAVAccountSettings, { client, values, onAuthorized });

    await fireEvent.click(screen.getByRole('button', { name: 'Connect Google' }));
    if (ending === 'cancel') {
      await screen.findByRole('link', { name: 'Open sign-in page' });
      await fireEvent.click(screen.getByRole('button', { name: 'Cancel sign-in' }));
    }

    const connect = await screen.findByRole('button', { name: 'Connect Google' });
    await waitFor(() => expect(onAuthorized).toHaveBeenCalledOnce());
    expect((connect as HTMLButtonElement).disabled).toBe(false);
    expect((screen.getByRole('button', { name: 'Test CardDAV connection' }) as HTMLButtonElement).disabled).toBe(false);
    expect((screen.getByRole('button', { name: 'Save CardDAV account' }) as HTMLButtonElement).disabled).toBe(false);
  });
});
