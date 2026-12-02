import { fireEvent, render, screen } from '@testing-library/svelte';
import { expect, it, vi } from 'vitest';
import { createAPIClient } from '../../api/client';
import CardDAVConnectionSettings from './CardDAVConnectionSettings.svelte';

it('refreshes the repair notice after Microsoft sign-in', async () => {
  let authorized = false;
  const client = createAPIClient(async (input, init) => {
    const request = input instanceof Request ? input : new Request(input, init);
    const path = new URL(request.url).pathname;
    if (path.endsWith('/microsoft/authorize') && request.method === 'POST') return Response.json({ state: 'one', verification_uri: 'https://microsoft.com/devicelogin', user_code: 'ABCD', expires_at: '2099-01-01T00:00:00Z' });
    if (path.endsWith('/microsoft/authorize/one')) { authorized = true; return Response.json({ status: 'authorized' }); }
    if (path.endsWith('/status')) return Response.json({ configured: true, available: true, credential_configured: authorized, enabled: true, scheduled: false, schedule: '', ...(authorized ? {} : { repair_reason: 'microsoft_authorization_required' }) });
    if (path.endsWith('/books')) return Response.json({ books: [] });
    return Response.json({ runs: [] });
  });
  const rendered = render(CardDAVConnectionSettings, {
    client,
    values: { provider: 'microsoft', oauthApp: '', baseURL: 'https://graph.microsoft.com/v1.0', username: 'person@example.com', passwordConfigured: false, enabled: true, schedule: '' },
    connection: 'default', orphaned: false, onSaved: () => undefined, onAvailabilityChange: () => undefined,
  });
  await screen.findByRole('alert');
  vi.useFakeTimers();
  try {
    await fireEvent.click(screen.getByRole('button', { name: 'Sign in with Microsoft…' }));
    await vi.advanceTimersByTimeAsync(2000);
    expect(screen.queryByRole('alert')).toBeNull();
  } finally {
    rendered.unmount();
    vi.useRealTimers();
  }
});
