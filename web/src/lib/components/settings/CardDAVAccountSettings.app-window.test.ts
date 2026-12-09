/**
 * @vitest-environment-options {"url": "https://msgvault.kenn.invalid/"}
 */
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { createAPIClient } from '../../api/client';
import type { CardDAVAccountValues } from '../../carddav/account-settings';
import CardDAVAccountSettings from './CardDAVAccountSettings.svelte';

const values: CardDAVAccountValues = { provider: 'google', oauthApp: 'Work App', baseURL: '', username: 'bob@example.com', passwordConfigured: false, enabled: false, schedule: '' };
const consent = 'https://accounts.google.com/o/oauth2/auth?redirect_uri=http%3A%2F%2Flocalhost%3A8089%2Fcallback';

function signInStream(request: Request, finish: Promise<void>) {
  const encoder = new TextEncoder();
  return new Response(new ReadableStream({
    async start(controller) {
      request.signal.addEventListener('abort', () => controller.error(new DOMException('Aborted', 'AbortError')), { once: true });
      controller.enqueue(encoder.encode(`${JSON.stringify({ type: 'url', url: consent })}\n`));
      await finish;
      controller.enqueue(encoder.encode('{"type":"complete"}\n'));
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
});
