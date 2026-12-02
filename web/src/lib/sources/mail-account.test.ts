import { describe, expect, it } from 'vitest';
import { createAPIClient } from '../api/client';
import { registerAccount, signIn } from './mail-account';

describe('mail account setup', () => {
  it('sends the IMAP password only in the environment and returns the structured source ID', async () => {
    let body: { args: string[]; env: Record<string, string> } | undefined;
    const client = createAPIClient(async input => {
      body = await (input as Request).json();
      return new Response('{"type":"stdout","data":"IMAP account added successfully!\\n{\\"source_id\\":42,\\"identifier\\":\\"reader@example.com\\"}\\n"}\n{"type":"complete"}\n');
    });
    await expect(registerAccount(client, ['add-imap', '--host=imap.example.com', '--username=reader'], 'synthetic-password')).resolves.toEqual({ sourceID: 42, identifier: 'reader@example.com' });
    expect(body?.env.MSGVAULT_IMAP_PASSWORD).toBe('synthetic-password');
    expect(body?.args).toEqual(['add-imap', '--result-json', '--host=imap.example.com', '--username=reader']);
  });

  it.each([
    ['Error: reader@example.com and r.eader@example.com hold stored tokens\nRevoke access and re-add the account.\nCalendar and Drive need separate authorization.\n', 'reader@example.com and r.eader@example.com hold stored tokens\nRevoke access and re-add the account.\nCalendar and Drive need separate authorization.'],
    ['unrelated command output\n', 'exit status 1'],
  ])('shows the command error from stderr or the failure event', async (stderr, expected) => {
    const client = createAPIClient(async () => new Response(`${JSON.stringify({ type: 'stderr', data: stderr })}\n${JSON.stringify({ type: 'error', error: 'exit status 1' })}\n`));
    await expect(registerAccount(client, ['add-account'])).rejects.toThrow(expected);
  });

  it('rejects a completed registration without a source ID', async () => {
    const client = createAPIClient(async () => new Response('{"type":"stdout","data":"Source ID: 42\\n"}\n{"type":"complete"}\n'));
    await expect(registerAccount(client, ['add-imap'])).rejects.toThrow('did not return a source ID');
  });

  it('hands over each consent page as it arrives, then the result', async () => {
    let release!: () => void;
    const released = new Promise<void>(resolve => (release = resolve));
    const encoder = new TextEncoder();
    const client = createAPIClient(async () => new Response(new ReadableStream({
      async start(controller) {
        controller.enqueue(encoder.encode('{"type":"url","url":"https://example.com/first"}\n{"type":"u'));
        controller.enqueue(encoder.encode('rl","url":"https://example.com/second"}\n'));
        await released;
        controller.enqueue(encoder.encode('{"type":"complete"}\n'));
        controller.close();
      },
    })));
    const urls: string[] = [];
    const result = signIn(client, { provider: 'microsoft', email: 'reader@example.com' }, url => {
      urls.push(url);
      if (urls.length === 2) release();
    }, new AbortController().signal);
    await expect(result).resolves.toBe(false);
    expect(urls).toEqual(['https://example.com/first', 'https://example.com/second']);
  });

  it('reports sign-in errors from the request', async () => {
    const refused = createAPIClient(async () => Response.json({ error: 'client_configured', message: 'A client is already configured' }, { status: 409 }));
    await expect(signIn(refused, { provider: 'gmail', email: 'reader@example.com', client_json: '{}' }, () => {}, new AbortController().signal)).rejects.toThrow('A client is already configured');
  });
});
