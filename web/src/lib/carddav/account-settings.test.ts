import { expect, it, vi } from 'vitest';

import { createAPIClient } from '../api/client';
import { authorizeMicrosoftContacts } from './account-settings';

it.each(['network', 408, 429, 503] as const)('retries %s and stops after repeated failures', async (failure) => {
  vi.useFakeTimers();
  try {
    let checks = 0;
    let cancelled = false;
    let giveUp = false;
    const client = createAPIClient(async (input, init) => {
      const request = input instanceof Request ? input : new Request(input, init);
      if (request.method === 'POST') return Response.json({ state: 'one', verification_uri: 'https://microsoft.com/devicelogin', user_code: 'ABCD', expires_at: '2099-01-01T00:00:00Z' });
      if (request.method === 'DELETE') { cancelled = true; return Response.json({ status: 'ok' }); }
      checks++;
      if (!giveUp && checks > 1) return Response.json({ status: 'authorized' });
      if (failure === 'network') throw new Error('Network lost');
      return Response.json({}, { status: failure });
    });
    const result = authorizeMicrosoftContacts(client, 'person@example.com', new AbortController().signal, vi.fn());
    await vi.advanceTimersByTimeAsync(4000);
    await expect(result).resolves.toBeUndefined();
    expect(checks).toBe(2);
    expect(cancelled).toBe(false);
    giveUp = true;
    const retry = authorizeMicrosoftContacts(client, 'person@example.com', new AbortController().signal, vi.fn());
    const outcome = retry.catch((error: Error) => error.message);
    await vi.advanceTimersByTimeAsync(60000);
    expect(await outcome).toContain('Lost contact with the daemon');
    expect(cancelled).toBe(true);
  } finally { vi.useRealTimers(); }
});

it.each(['failed', 'stalled', 'in-flight'])('preserves cancellation when %s', async (mode) => {
  vi.useFakeTimers();
  try {
    const controller = new AbortController();
    const client = createAPIClient(async (input, init) => {
      const request = input instanceof Request ? input : new Request(input, init);
      if (request.method === 'POST') return Response.json({ state: 'one', verification_uri: 'https://microsoft.com/devicelogin', user_code: 'ABCD', expires_at: '2099-01-01T00:00:00Z' });
      if (mode === 'in-flight' && request.method === 'DELETE') return Response.json({ status: 'ok' });
      if (mode === 'failed') throw new Error('Network lost during cleanup');
      return new Promise<Response>((_, reject) => request.signal.addEventListener('abort', () => reject(new DOMException('This operation was aborted', 'AbortError')), { once: true }));
    });
    const result = authorizeMicrosoftContacts(client, 'person@example.com', controller.signal, vi.fn());
    const outcome = result.catch((error: Error) => error.message);
    await vi.advanceTimersByTimeAsync(mode === 'in-flight' ? 2000 : 0);
    controller.abort();
    await vi.advanceTimersByTimeAsync(2000);
    expect(await outcome).toBe('Microsoft sign-in cancelled.');
  } finally { vi.useRealTimers(); }
});
