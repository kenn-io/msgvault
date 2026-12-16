import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { afterEach, expect, it, vi } from 'vitest';
import { createAPIClient } from '../../api/client';
import { ADD_SOURCE_KINDS, type CommandSourceKind } from '../../sources/add-source';
import AddSourceDialog from './AddSourceDialog.svelte';
import { resetMailFileImport } from '../../sources/mail-file-import.test-support';

afterEach(resetMailFileImport);
afterEach(() => vi.restoreAllMocks());

const kind = (id: string) => ADD_SOURCE_KINDS.find(item => item.id === id) as CommandSourceKind;
const encoder = new TextEncoder();
type Call = { method: string; path: string; body?: Record<string, unknown>; signal: AbortSignal };

/** A fake daemon: the sign-in stream stays open until the test sends its events. */
function daemon({ googleClient = false, microsoftClient = false, redirectURI = 'http://localhost:8089/callback/microsoft', jobs = [{ status: 'done', processed: 3, added: 3 }] as Record<string, unknown>[], holdRegistration = false, savedSchedule = {} as Record<string, unknown>, refuseSchedule = '' } = {}) {
  const calls: Call[] = [];
  let releaseRegistration = () => {};
  const registration = holdRegistration ? new Promise<void>(resolve => (releaseRegistration = resolve)) : Promise.resolve();
  let send: (event: Record<string, unknown>) => void = () => { throw new Error('No sign-in stream is open'); };
  let imports = 0;
  const client = createAPIClient(async input => {
    const request = input as Request;
    const path = new URL(request.url).pathname;
    const body = request.method === 'POST' ? await request.json() as Record<string, unknown> : undefined;
    calls.push({ method: request.method, path, body, signal: request.signal });
    if (path === '/api/v1/mail-sign-in' && request.method === 'GET') return Response.json({ google_client: googleClient, microsoft_client: microsoftClient, microsoft_redirect_uri: redirectURI });
    if (path === '/api/v1/mail-sign-in') {
      return new Response(new ReadableStream({
        start(controller) {
          send = event => controller.enqueue(encoder.encode(`${JSON.stringify(event)}\n`));
          request.signal.addEventListener('abort', () => controller.error(new DOMException('Aborted', 'AbortError')));
        },
      }));
    }
    if (path === '/api/v1/cli/run') {
      await registration;
      const args = body?.args as string[];
      const identifier = args[0] === 'add-imap' ? 'imaps://reader%40example.com@imap.example.com:993' :
        args[0] === 'add-o365' ? 'imaps://reader%40example.com@outlook.office365.com:993' : 'reader@example.com';
      return new Response(`${JSON.stringify({ type: 'stdout', data: `Account added.\n${JSON.stringify({ source_id: 42, identifier })}\n` })}\n{"type":"complete"}\n`);
    }
    if (path === '/api/v1/sources/42/sync-settings') return Response.json({ schedule: '', enabled: false, pending_restart: false, ...savedSchedule }, { headers: { ETag: '"one"' } });
    if (path === '/api/v1/accounts') return refuseSchedule
      ? Response.json({ message: refuseSchedule }, { status: 500 })
      : Response.json({ status: 'created', message: 'Account added' }, { status: 201 });
    const job = jobs[Math.min(imports++, jobs.length - 1)];
    return Response.json({ account: 'reader@example.com', job_id: 'job', processed: 0, added: 0, skipped: 0, created_at: '2026-01-01T00:00:00Z', started_at: null, finished_at: null, ...job });
  });
  const posts = (path: string) => calls.filter(call => call.method === 'POST' && call.path === `/api/v1${path}`);
  return { client, calls, posts, send: (event: Record<string, unknown>) => send(event), releaseRegistration: () => releaseRegistration() };
}

function open(id: string, fake: ReturnType<typeof daemon>, props: Record<string, unknown> = {}) {
  return render(AddSourceDialog, { kind: kind(id), client: fake.client, onOpenSettings: () => {}, ...props });
}

async function fillIMAP() {
  await fireEvent.input(screen.getByLabelText('Server'), { target: { value: 'imap.example.com' } });
  await fireEvent.input(screen.getByLabelText('Username'), { target: { value: 'reader@example.com' } });
  await fireEvent.input(screen.getByLabelText('Password'), { target: { value: 'synthetic-password' } });
}

it.each(['client file', 'Workspace'])("adds Gmail on a fresh install from the client file through the first sync (%s)", async scenario => {
  if (scenario === 'client file') {
    const fake = daemon({ holdRegistration: true, jobs: [{ status: 'running', processed: 2, added: 1 }, { status: 'done', processed: 3, added: 3, summary: { added: 3, errors: 1, processed: 3, skipped: 0, updated: 0 } }] });
    const openPage = vi.spyOn(window, 'open').mockReturnValue(null);
    const view = open('gmail', fake);
    await screen.findByText('Google client file');
    await fireEvent.click(screen.getByText('How do I get a client file?'));
    expect(screen.getByText(/Test users/)).toBeDefined();
    expect(screen.getByText(/Desktop app/)).toBeDefined();
    const button = screen.getByRole('button', { name: 'Sign in with Google' }) as HTMLButtonElement;
    expect(button.disabled).toBe(true);
    await fireEvent.change(view.container.querySelector('input[type=file]')!, { target: { files: [new File(['{"installed":{}}'], 'client.json', { type: 'application/json' })] } });
    await fireEvent.input(screen.getByLabelText('Email address'), { target: { value: 'reader@example.com' } });
    await waitFor(() => expect(button.disabled).toBe(false));
    await fireEvent.click(button);
    await screen.findByText('Open the sign-in page to finish signing in to Google');
    expect(screen.queryByRole('button', { name: 'Open sign-in page' })).toBeNull();
    fake.send({ type: 'url', url: 'https://example.com/authorize' });
    const openButton = await screen.findByRole('button', { name: 'Open sign-in page' });
    expect(screen.queryByRole('link', { name: 'Open sign-in page' })).toBeNull();
    expect(openPage).not.toHaveBeenCalled();
    await fireEvent.click(openButton);
    expect(openPage).toHaveBeenCalledWith('https://example.com/authorize', '_blank', 'noreferrer');
    expect(fake.posts('/mail-sign-in')[0].body).toEqual({ provider: 'gmail', email: 'reader@example.com', client_json: '{"installed":{}}' });
    fake.send({ type: 'complete' });
    await screen.findByText('Adding reader@example.com…');
    expect(screen.queryByRole('button', { name: 'Open sign-in page' })).toBeNull();
    fake.releaseRegistration();
    await screen.findByText('First sync running · 2 processed · 1 added');
    expect(screen.getByRole('button', { name: 'Done' })).toBeDefined();
    await screen.findByText('First sync finished · 3 added · 1 errors', undefined, { timeout: 4000 });
    expect(screen.getByRole('button', { name: 'Back to Add source' })).toBeDefined();
    expect(fake.posts('/cli/run')[0].body?.args).toEqual(expect.arrayContaining(['add-account', '--', 'reader@example.com']));
    expect(fake.posts('/imports')[0].body).toEqual({ account: 'reader@example.com', source_id: 42 });
    expect(fake.posts('/accounts')[0].body).toEqual({ email: 'reader@example.com', schedule: '', enabled: true });
    await fireEvent.click(screen.getByRole('button', { name: 'Back to Add source' }));
    expect(screen.getByRole('list', { name: 'Source kinds' })).toBeDefined();
  } else {
    const fake = daemon();
    const client = createAPIClient(async input => {
      const request = input as Request;
      const url = new URL(request.url);
      if (request.method === 'GET' && url.pathname === '/api/v1/mail-sign-in') {
        return Response.json({ google_client: true, google_service_account: true, microsoft_client: false, microsoft_redirect_uri: 'http://localhost:8089/callback/microsoft' });
      }
      return fake.client.fetch(input);
    });
    render(AddSourceDialog, { kind: kind('gmail'), client, onOpenSettings: () => {} });
    await screen.findByText('Uses administrator-approved Google Workspace access.');
    expect(screen.queryByText('Google client file')).toBeNull();
    await fireEvent.input(screen.getByLabelText('Email address'), { target: { value: 'reader@example.com' } });
    const button = screen.getByRole('button', { name: 'Add mailbox' }) as HTMLButtonElement;
    await waitFor(() => expect(button.disabled).toBe(false));
    await fireEvent.click(button);
    await screen.findByText('First sync finished · 3 added');
    expect(fake.posts('/mail-sign-in')).toHaveLength(0);
    expect(screen.queryByRole('button', { name: 'Open sign-in page' })).toBeNull();
  }
}, 15_000);

it('opens the new sign-in page for Microsoft\'s second consent', async () => {
  const fake = daemon();
  const openPage = vi.spyOn(window, 'open').mockReturnValue(null);
  open('microsoft', fake);
  await fireEvent.click(await screen.findByText('How do I get a client ID?'));
  expect(screen.getByText(/IMAP.AccessAsUser.All/)).toBeDefined();
  expect(screen.getByRole('button', { name: 'Copy redirect URI: http://localhost:8089/callback/microsoft' })).toBeDefined();
  await fireEvent.input(await screen.findByLabelText('Application (client) ID'), { target: { value: '00000000-0000-0000-0000-000000000001' } });
  await fireEvent.input(screen.getByLabelText('Email address'), { target: { value: 'reader@example.com' } });
  await fireEvent.click(screen.getByRole('button', { name: 'Sign in with Microsoft' }));
  await waitFor(() => expect(fake.posts('/mail-sign-in')).toHaveLength(1));
  fake.send({ type: 'url', url: 'https://example.com/first' });
  await fireEvent.click(await screen.findByRole('button', { name: 'Open sign-in page' }));
  expect(openPage).toHaveBeenLastCalledWith('https://example.com/first', '_blank', 'noreferrer');
  expect(screen.queryByRole('button', { name: 'Done' })).toBeNull();
  const status = screen.getByText('Open the sign-in page to finish signing in to Microsoft');
  expect(status.getAttribute('role')).toBe('status');
  fake.send({ type: 'url', url: 'https://example.com/second' });
  await waitFor(() => expect(status.textContent).toContain('Open sign-in page again'));
  await fireEvent.click(screen.getByRole('button', { name: 'Open sign-in page' }));
  expect(openPage).toHaveBeenLastCalledWith('https://example.com/second', '_blank', 'noreferrer');
  fake.send({ type: 'complete' });
  await screen.findByText('First sync finished · 3 added');
  expect(fake.posts('/mail-sign-in')[0].body?.client_id).toBe('00000000-0000-0000-0000-000000000001');
  expect(fake.posts('/cli/run')[0].body?.args).toEqual(expect.arrayContaining(['add-o365', '--oauth-preflighted', '--', 'reader@example.com']));
});

it('keeps the fields filled and shows a sign-in error under the form', async () => {
  const fake = daemon({ microsoftClient: true });
  open('microsoft', fake);
  await fireEvent.input(await screen.findByLabelText('Email address'), { target: { value: 'reader@example.com' } });
  expect(screen.queryByLabelText('Application (client) ID')).toBeNull();
  await fireEvent.click(screen.getByRole('button', { name: 'Sign in with Microsoft' }));
  await waitFor(() => expect(fake.posts('/mail-sign-in')).toHaveLength(1));
  fake.send({ type: 'error', error: 'You signed in as other@example.com; sign in as reader@example.com or change the address.' });
  expect((await screen.findByRole('alert')).textContent).toContain('You signed in as other@example.com');
  expect((screen.getByLabelText('Email address') as HTMLInputElement).value).toBe('reader@example.com');
  expect(fake.posts('/cli/run')).toHaveLength(0);
});

it('aborts sign-in and refreshes saved client status on Start over', async () => {
  const fake = daemon();
  let saved = false;
  const client = createAPIClient(async input => {
    const request = input as Request;
    if (request.method === 'GET' && new URL(request.url).pathname === '/api/v1/mail-sign-in') {
      return Response.json({ google_client: saved, microsoft_client: false, microsoft_redirect_uri: 'http://localhost:8089/callback/microsoft' });
    }
    return fake.client.fetch(input);
  });
  const view = render(AddSourceDialog, { kind: kind('gmail'), client, onOpenSettings: () => {} });
  await screen.findByText('Google client file');
  await fireEvent.change(view.container.querySelector('input[type=file]')!, { target: { files: [new File(['{}'], 'client.json')] } });
  await fireEvent.input(screen.getByLabelText('Email address'), { target: { value: 'reader@example.com' } });
  await waitFor(() => expect((screen.getByRole('button', { name: 'Sign in with Google' }) as HTMLButtonElement).disabled).toBe(false));
  await fireEvent.click(screen.getByRole('button', { name: 'Sign in with Google' }));
  await waitFor(() => expect(fake.posts('/mail-sign-in')).toHaveLength(1));
  saved = true;
  await fireEvent.click(screen.getByRole('button', { name: 'Start over' }));
  expect(fake.posts('/mail-sign-in')[0].signal.aborted).toBe(true);
  expect((screen.getByLabelText('Email address') as HTMLInputElement).value).toBe('reader@example.com');
  await screen.findByText('Uses the Google credentials saved in msgvault.');
  expect(screen.queryByText('Google client file')).toBeNull();
  await waitFor(() => expect((screen.getByRole('button', { name: 'Sign in with Google' }) as HTMLButtonElement).disabled).toBe(false));
  expect(screen.queryByRole('alert')).toBeNull();
  await fireEvent.click(screen.getByRole('button', { name: 'Sign in with Google' }));
  await waitFor(() => expect(fake.posts('/mail-sign-in')).toHaveLength(2));
  view.unmount();
  expect(fake.posts('/mail-sign-in')[1].signal.aborted).toBe(true);
  expect(fake.posts('/cli/run')).toHaveLength(0);
});



it.each(['Gmail', 'IMAP'])('keeps account setup after registration fails (%s)', async scenario => {
  if (scenario === 'Gmail') {
    const fake = daemon({ googleClient: true });
    let registrations = 0, refreshed = 0;
    const client = createAPIClient(async input => {
      const request = input as Request;
      if (new URL(request.url).pathname === '/api/v1/cli/run' && registrations++ === 0) return new Response('{"type":"error","error":"account saved, but could not finish setup"}\n');
      return fake.client.fetch(input);
    });
    render(AddSourceDialog, { kind: kind('gmail'), client, onOpenSettings: () => {}, onpartial: () => refreshed++ });
    await fireEvent.input(await screen.findByLabelText('Email address'), { target: { value: 'reader@example.com' } });
    const button = screen.getByRole('button', { name: 'Sign in with Google' }) as HTMLButtonElement;
    await waitFor(() => expect(button.disabled).toBe(false));
    await fireEvent.click(button);
    await waitFor(() => expect(fake.posts('/mail-sign-in')).toHaveLength(1));
    fake.send({ type: 'complete', readonly: true });
    await screen.findByText('account saved, but could not finish setup');
    expect(refreshed).toBe(1);
    expect(fake.posts('/imports')).toHaveLength(0);
    await fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    await screen.findByText('First sync finished · 3 added');
    expect(registrations).toBe(2);
    expect(fake.posts('/mail-sign-in')).toHaveLength(1);
    expect(fake.posts('/cli/run')[0].body?.args).toEqual(expect.arrayContaining(['add-account', '--readonly', '--', 'reader@example.com']));
    expect(fake.posts('/imports')[0].body).toEqual({ account: 'reader@example.com', source_id: 42 });
  } else {
    const fake = daemon();
    let registrations = 0;
    const client = createAPIClient(async input => {
      const request = input as Request;
      if (new URL(request.url).pathname === '/api/v1/cli/run' && registrations++ === 0) return new Response('{"type":"error","error":"Registration failed"}\n');
      return fake.client.fetch(input);
    });
    render(AddSourceDialog, { kind: kind('imap'), client, onOpenSettings: () => {} });
    await fillIMAP();
    await fireEvent.click(screen.getByRole('button', { name: 'Add mailbox' }));
    expect((await screen.findByRole('alert')).textContent).toBe('Registration failed');
    expect(fake.posts('/imports')).toHaveLength(0);
    expect((screen.getByLabelText('Server') as HTMLInputElement).value).toBe('imap.example.com');
  }
});

it('shows the handshake failure and security guidance when adding an IMAP mailbox', async () => {
  const fake = daemon();
  const client = createAPIClient(async input => {
    const request = input as Request;
    if (new URL(request.url).pathname === '/api/v1/cli/run') {
      const stderr = "Error: connect to IMAP: tls: first record does not look like a TLS handshake\nhint: Check that the Security choice and port match your mail server's settings\n";
      return new Response(`${JSON.stringify({ type: 'stderr', data: stderr })}\n${JSON.stringify({ type: 'error', error: 'exit status 1' })}\n`);
    }
    return fake.client.fetch(input);
  });
  render(AddSourceDialog, { kind: kind('imap'), client, onOpenSettings: () => {} });
  await fillIMAP();
  await fireEvent.click(screen.getByRole('button', { name: 'Add mailbox' }));
  const alert = await screen.findByRole('alert');
  expect(alert.textContent).toContain('first record does not look like a TLS handshake');
  expect(alert.textContent).toContain("Check that the Security choice and port match your mail server's settings");
  expect(fake.posts('/imports')).toHaveLength(0);
});

it.each(['failed', 'status error'])('retries the first sync after %s', async failure => {
  const fake = daemon({ jobs: failure === 'failed' ? [{ status: 'failed', error: 'Mailbox unavailable' }] : [{ status: 'running' }, { status: 'done' }] });
  let statusReads = 0, attempts = 0;
  let retryBody: unknown;
  let finish!: (response: Response) => void;
  const client = createAPIClient(async input => {
    const request = input as Request;
    const path = new URL(request.url).pathname;
    if (failure === 'status error' && path === '/api/v1/imports/job' && statusReads++ === 0) return Response.json({ message: 'Temporary error' }, { status: 503 });
    if (failure === 'failed' && request.method === 'POST' && path === '/api/v1/imports' && ++attempts > 1) {
      retryBody = await request.json();
      return new Promise<Response>(resolve => { finish = resolve; });
    }
    return fake.client.fetch(input);
  });
  render(AddSourceDialog, { kind: kind('imap'), client, onOpenSettings: () => {} });
  await fillIMAP();
  await fireEvent.click(screen.getByRole('button', { name: 'Add mailbox' }));
  await screen.findByText(failure === 'failed' ? 'Mailbox unavailable' : 'Temporary error', undefined, { timeout: 4000 });
  const retry = screen.getByRole('button', { name: 'Retry sync' });
  await fireEvent.click(retry);
  if (failure === 'failed') {
    await fireEvent.click(retry);
    expect(attempts).toBe(2);
    expect(retryBody).toEqual({ account: 'imaps://reader%40example.com@imap.example.com:993', source_id: 42 });
    finish(Response.json({ account: 'reader@example.com', job_id: 'job', status: 'done', processed: 0, added: 0, skipped: 0, created_at: '2026-01-01T00:00:00Z', started_at: null, finished_at: null }));
  }
  await screen.findByText('First sync finished · 0 added', undefined, { timeout: 4000 });
  expect(fake.posts('/cli/run')).toHaveLength(1);
  expect(fake.posts('/imports')).toHaveLength(1);
}, 10_000);

it.each(['registration', 'first sync'])('notifies the owner when closed during %s', async stage => {
  const fake = daemon({ jobs: [{ status: 'running', processed: 1, added: 1 }] });
  let finish!: (response: Response) => void;
  const client = createAPIClient(async input => stage === 'registration' && new URL((input as Request).url).pathname.endsWith('/cli/run')
    ? new Promise<Response>(resolve => { finish = resolve; })
    : fake.client.fetch(input));
  let closed = 0, done = 0, refreshed = 0;
  const view = render(AddSourceDialog, { kind: kind('imap'), client, onOpenSettings: () => {}, onclose: () => closed++, ondone: () => done++, onadded: () => refreshed++ });
  await fillIMAP();
  await fireEvent.click(screen.getByRole('button', { name: 'Add mailbox' }));
  if (stage === 'registration') {
    await waitFor(() => expect(finish).toBeDefined());
    view.unmount();
    finish(new Response('{"type":"stdout","data":"{\\"source_id\\":42,\\"identifier\\":\\"imaps://reader%40example.com@imap.example.com:993\\"}\\n"}\n{"type":"complete"}\n'));
    await waitFor(() => expect(refreshed).toBe(1));
  } else {
    await screen.findByText('The sync continues if you leave; Sources shows its progress');
    await fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    expect({ closed, done }).toEqual({ closed: 0, done: 1 });
  }
});

it('shows the entered username and keeps the primary action steady while adding IMAP', async () => {
  const fake = daemon({ jobs: [{ status: 'running', processed: 1, added: 1 }] });
  let finish!: (response: Response) => void;
  let args: unknown;
  const client = createAPIClient(async input => {
    const request = input as Request;
    if (!new URL(request.url).pathname.endsWith('/cli/run')) return fake.client.fetch(input);
    args = (await request.json() as { args: unknown }).args;
    return new Promise<Response>(resolve => { finish = resolve; });
  });
  render(AddSourceDialog, { kind: kind('imap'), client, onOpenSettings: () => {} });
  await fillIMAP();
  await fireEvent.click(screen.getByRole('combobox', { name: /Security: SSL\/TLS/ }));
  await fireEvent.click(screen.getByRole('option', { name: 'STARTTLS' }));
  expect(screen.getByPlaceholderText('143')).toBeDefined();
  await fireEvent.click(screen.getByRole('button', { name: 'Add mailbox' }));
  await screen.findByText('Adding reader@example.com…');
  expect((screen.getByRole('button', { name: 'Add mailbox' }) as HTMLButtonElement).disabled).toBe(true);
  expect(screen.queryByRole('button', { name: 'Done' })).toBeNull();
  finish(new Response('{"type":"stdout","data":"{\\"source_id\\":42,\\"identifier\\":\\"imap://reader%40example.com@imap.example.com:143\\"}\\n"}\n{"type":"complete"}\n'));
  await screen.findByText('First sync running · 1 processed · 1 added');
  expect((screen.getByRole('button', { name: 'Done' }) as HTMLButtonElement).disabled).toBe(false);
  expect(screen.queryByText(/imaps:/)).toBeNull();
  expect(args).toEqual(expect.arrayContaining(['--host=imap.example.com', '--username=reader@example.com', '--starttls']));
  expect(fake.posts('/imports')[0].body).toEqual({ account: 'imap://reader%40example.com@imap.example.com:143', source_id: 42 });
});

it.each([
  ['schedules a new IMAP account before the first sync', {}, '', ['/accounts', '/imports']],
  ['keeps a schedule turned off', { schedule: '0 5 * * *', enabled: false }, '', ['/imports']],
  ['warns and still runs the first sync when the schedule cannot be saved', {}, 'refusing to save config', ['/accounts', '/imports']],
])('%s', async (_, savedSchedule: Record<string, unknown>, refuseSchedule: string, posted: string[]) => {
  const fake = daemon({ savedSchedule, refuseSchedule });
  open('imap', fake);
  await fillIMAP();
  await fireEvent.click(screen.getByRole('button', { name: 'Add mailbox' }));
  await screen.findByText('First sync finished · 3 added');
  expect(fake.calls.filter(call => call.method === 'POST').map(call => call.path.replace('/api/v1', ''))).toEqual(['/cli/run', ...posted]);
  if (posted.includes('/accounts')) expect(fake.posts('/accounts')[0].body).toEqual({ email: 'imaps://reader%40example.com@imap.example.com:993', schedule: '', enabled: true });
  if (refuseSchedule) {
    const notice = within(screen.getByRole('alert'));
    notice.getByText(`New mail won't sync on its own. Turn on "Sync on a schedule" in this account's panel, save, and restart msgvault.`);
    await fireEvent.click(notice.getByText('Details'));
    notice.getByText(refuseSchedule);
  } else {
    expect(screen.queryByRole('alert')).toBeNull();
  }
});

it('fills a provider preset over earlier server settings', async () => {
  const fake = daemon();
  open('imap', fake);
  await fillIMAP();
  await fireEvent.input(screen.getByPlaceholderText('993'), { target: { value: '143' } });
  await fireEvent.click(screen.getByRole('combobox', { name: /Security: SSL\/TLS/ }));
  await fireEvent.click(screen.getByRole('option', { name: 'STARTTLS' }));
  await fireEvent.click(screen.getByRole('radio', { name: 'iCloud' }));
  expect((screen.getByLabelText('Server') as HTMLInputElement).value).toBe('imap.mail.me.com');
  expect(screen.getByRole('link', { name: 'Create one' }).getAttribute('href')).toBe('https://support.apple.com/en-us/102654');
  await fireEvent.click(screen.getByRole('button', { name: 'Add mailbox' }));
  await screen.findByText('First sync finished · 3 added');
  const args = fake.posts('/cli/run')[0].body?.args as string[];
  expect(args).toEqual(expect.arrayContaining(['add-imap', '--host=imap.mail.me.com', '--username=reader@example.com']));
  expect(args.filter(arg => arg === '--starttls' || arg.startsWith('--port'))).toEqual([]);
});

it.each([
  ['gmail', 'https://localhost:8443/callback', 'ssh -L "8089:localhost:8089" user@server'],
  ['microsoft', 'https://localhost/callback', 'ssh -L "443:localhost:443" user@server'],
  ['microsoft', 'https://localhost:8443/callback', 'ssh -L "8443:localhost:8443" user@server'],
  ['microsoft', 'http://127.0.0.2:18089/callback', 'ssh -L "127.0.0.2:18089:127.0.0.2:18089" user@server'],
  ['microsoft', 'http://[::1]:18089/callback', 'ssh -L "[::1]:18089:[::1]:18089" user@server'],
])('shows forwarding for %s %s', async (provider, redirectURI, command) => {
  const fake = daemon({ googleClient: true, microsoftClient: true, redirectURI });
  open(provider, fake);
  await fireEvent.input(await screen.findByLabelText('Email address'), { target: { value: 'reader@example.com' } });
  await fireEvent.click(screen.getByRole('button', { name: provider === 'gmail' ? 'Sign in with Google' : 'Sign in with Microsoft' }));
  expect(await screen.findByRole('button', { name: `Copy command: ${command}` })).toBeDefined();
  if (provider === 'microsoft' && redirectURI.startsWith('https:')) expect(screen.getByText(/self-signed certificate/)).toBeDefined();
});

it('closes when a mail file import starts', async () => {
  const onclose = vi.fn();
  render(AddSourceDialog, { client: daemon().client, onOpenSettings: () => {}, onclose });
  await fireEvent.input(await screen.findByLabelText('File location'), { target: { value: '/mail/a.mbox' } });
  await fireEvent.input(screen.getByLabelText('Email address'), { target: { value: 'reader@example.com' } });
  await fireEvent.click(screen.getByRole('button', { name: 'Import' }));
  expect(onclose).toHaveBeenCalledOnce();
});
