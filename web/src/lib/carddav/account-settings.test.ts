import { expect, it, vi } from 'vitest';

import { createAPIClient } from '../api/client';
import { authorizeMicrosoftContacts } from './account-settings';

it.each(['succeeds', 'failed', 'stalled'])('keeps a successful Microsoft sign-in when cleanup %s', async (cleanup) => {
  vi.useFakeTimers();
  try {
    const client = createAPIClient(async (input, init) => {
      const request = input instanceof Request ? input : new Request(input, init);
      if (request.method === 'POST') return Response.json({ state: 'one', verification_uri: 'https://microsoft.com/devicelogin', user_code: 'ABCD', expires_at: '2099-01-01T00:00:00Z' });
      if (request.method === 'GET') return Response.json({ status: 'authorized' });
      if (cleanup === 'succeeds') return Response.json({ status: 'ok' });
      if (cleanup === 'failed') throw new Error('Network lost during cleanup');
      return new Promise<Response>((_, reject) => {
        request.signal.addEventListener('abort', () => reject(new DOMException('Aborted', 'AbortError')), { once: true });
      });
    });
    const showCode = vi.fn();
    const result = authorizeMicrosoftContacts(client, 'bob@example.com', new AbortController().signal, showCode);
    await vi.advanceTimersByTimeAsync(0);
    expect(showCode).toHaveBeenCalledWith('https://microsoft.com/devicelogin', 'ABCD');
    await vi.advanceTimersByTimeAsync(2000);
    await vi.advanceTimersByTimeAsync(2000);
    await expect(result).resolves.toBeUndefined();
  } finally {
    vi.useRealTimers();
  }
});
