import { expect, it, vi } from 'vitest';

import { createAPIClient } from '../api/client';
import { authorizeMicrosoftContacts } from './account-settings';

it('keeps waiting through a transient failure and a browser clock ahead of the daemon', async () => {
  vi.useFakeTimers();
  try {
    let checks = 0;
    const cancel = vi.fn();
    const client = createAPIClient(async (input, init) => {
      const request = input instanceof Request ? input : new Request(input, init);
      if (request.method === 'POST') return Response.json({ state: 'one', verification_uri: 'https://microsoft.com/devicelogin', user_code: 'ABCD', expires_at: '2000-01-01T00:00:00Z' });
      if (request.method === 'DELETE') { cancel(); return Response.json({ status: 'ok' }); }
      checks++;
      if (checks === 1) throw new Error('Network lost');
      if (checks === 2) return Response.json({ status: 'pending' });
      return Response.json({ status: 'authorized' });
    });
    const result = authorizeMicrosoftContacts(client, 'person@example.com', new AbortController().signal, vi.fn());
    await vi.advanceTimersByTimeAsync(6000);
    await expect(result).resolves.toBeUndefined();
    expect(checks).toBe(3);
    expect(cancel).not.toHaveBeenCalled();
  } finally {
    vi.useRealTimers();
  }
});

it.each(['failed', 'stalled'])('preserves cancellation when cleanup %s', async (cleanup) => {
  vi.useFakeTimers();
  try {
    const controller = new AbortController();
    const client = createAPIClient(async (input, init) => {
      const request = input instanceof Request ? input : new Request(input, init);
      if (request.method === 'POST') return Response.json({ state: 'one', verification_uri: 'https://microsoft.com/devicelogin', user_code: 'ABCD', expires_at: '2099-01-01T00:00:00Z' });
      if (cleanup === 'failed') throw new Error('Network lost during cleanup');
      return new Promise<Response>((_, reject) => request.signal.addEventListener('abort', () => reject(new DOMException('Aborted', 'AbortError')), { once: true }));
    });
    const result = authorizeMicrosoftContacts(client, 'person@example.com', controller.signal, vi.fn());
    const outcome = result.catch((error: Error) => error.message);
    await vi.advanceTimersByTimeAsync(0);
    controller.abort();
    await vi.advanceTimersByTimeAsync(2000);
    expect(await outcome).toBe('Microsoft sign-in cancelled.');
  } finally {
    vi.useRealTimers();
  }
});

it.each([408, 429, 502])('retries status %s', async (status) => {
  vi.useFakeTimers();
  try {
    let checks = 0;
    const client = createAPIClient(async (input, init) => {
      const request = input instanceof Request ? input : new Request(input, init);
      if (request.method === 'POST') return Response.json({ state: 'one', verification_uri: 'https://microsoft.com/devicelogin', user_code: 'ABCD', expires_at: '2099-01-01T00:00:00Z' });
      if (++checks === 1) return Response.json({}, { status });
      return Response.json({ status: 'authorized' });
    });
    const result = authorizeMicrosoftContacts(client, 'person@example.com', new AbortController().signal, vi.fn());
    await vi.advanceTimersByTimeAsync(4000);
    await expect(result).resolves.toBeUndefined();
    expect(checks).toBe(2);
  } finally { vi.useRealTimers(); }
});

it('stops after repeated transient failures and cancels the pending sign-in', async () => {
  vi.useFakeTimers();
  try {
    let cancelled = false;
    const client = createAPIClient(async (input, init) => {
      const request = input instanceof Request ? input : new Request(input, init);
      if (request.method === 'POST') return Response.json({ state: 'one', verification_uri: 'https://microsoft.com/devicelogin', user_code: 'ABCD', expires_at: '2099-01-01T00:00:00Z' });
      if (request.method === 'DELETE') { cancelled = true; return Response.json({ status: 'ok' }); }
      return Response.json({}, { status: 503 });
    });
    const result = authorizeMicrosoftContacts(client, 'person@example.com', new AbortController().signal, vi.fn());
    const outcome = result.catch((error: Error) => error.message);
    await vi.advanceTimersByTimeAsync(60000);
    expect(await outcome).toContain('Lost contact with the daemon');
    expect(cancelled).toBe(true);
  } finally { vi.useRealTimers(); }
});

it('reports cancellation while a status request is in flight', async () => {
  vi.useFakeTimers();
  try {
    const controller = new AbortController();
    const client = createAPIClient(async (input, init) => {
      const request = input instanceof Request ? input : new Request(input, init);
      if (request.method === 'POST') return Response.json({ state: 'one', verification_uri: 'https://microsoft.com/devicelogin', user_code: 'ABCD', expires_at: '2099-01-01T00:00:00Z' });
      if (request.method === 'DELETE') return Response.json({ status: 'ok' });
      return new Promise<Response>((_, reject) => request.signal.addEventListener('abort', () => reject(new DOMException('This operation was aborted', 'AbortError')), { once: true }));
    });
    const result = authorizeMicrosoftContacts(client, 'person@example.com', controller.signal, vi.fn());
    const outcome = result.catch((error: Error) => error.message);
    await vi.advanceTimersByTimeAsync(2000);
    controller.abort();
    expect(await outcome).toBe('Microsoft sign-in cancelled.');
  } finally { vi.useRealTimers(); }
});
