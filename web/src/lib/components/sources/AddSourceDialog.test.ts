import { act, fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { expect, it } from 'vitest';
import { createAPIClient } from '../../api/client';
import { ADD_SOURCE_KINDS, type CommandSourceKind } from '../../sources/add-source';
import AddSourceDialog from './AddSourceDialog.svelte';

const kind = (id: string) => ADD_SOURCE_KINDS.find(item => item.id === id) as CommandSourceKind;
const encoder = new TextEncoder();
type Call = { method: string; path: string; body?: Record<string, unknown>; signal: AbortSignal };

/** A fake daemon: the sign-in stream stays open until the test sends its events. */
function daemon({ googleClient = false, microsoftClient = false, redirectURI = 'http://localhost:8089/callback/microsoft', jobs = [{ status: 'done', processed: 3, added: 3 }] as Record<string, unknown>[] } = {}) {
  const calls: Call[] = [];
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
    if (path === '/api/v1/cli/run') return new Response('{"type":"stdout","data":"Account added.\\n{\\"source_id\\":42}\\n"}\n{"type":"complete"}\n');
    const job = jobs[Math.min(imports++, jobs.length - 1)];
    return Response.json({ account: 'reader@example.com', job_id: 'job', processed: 0, added: 0, skipped: 0, created_at: '2026-01-01T00:00:00Z', started_at: null, finished_at: null, ...job });
  });
  const posts = (path: string) => calls.filter(call => call.method === 'POST' && call.path === `/api/v1${path}`);
  return { client, calls, posts, send: (event: Record<string, unknown>) => send(event) };
}

function open(id: string, fake: ReturnType<typeof daemon>, props: Record<string, unknown> = {}) {
  return render(AddSourceDialog, { kind: kind(id), client: fake.client, onOpenSettings: () => {}, ...props });
}

async function fillIMAP() {
  await fireEvent.input(screen.getByLabelText('Server'), { target: { value: 'imap.example.com' } });
  await fireEvent.input(screen.getByLabelText('Username'), { target: { value: 'reader@example.com' } });
  await fireEvent.input(screen.getByLabelText('Password'), { target: { value: 'synthetic-password' } });
}

it.each(['gmail', 'microsoft'])('guides first-time %s client setup in the dialog', async provider => {
  open(provider, daemon());
  const help = await screen.findByText(provider === 'gmail' ? 'How do I get a client file?' : 'How do I get a client ID?');
  await fireEvent.click(help);
  if (provider === 'gmail') {
    expect(screen.getByText(/Test users/)).toBeDefined();
    expect(screen.getByText(/Desktop app/)).toBeDefined();
  } else {
    expect(screen.getByText(/IMAP.AccessAsUser.All/)).toBeDefined();
    expect(screen.getByText('http://localhost:8089/callback/microsoft')).toBeDefined();
  }
});

it('adds Gmail on a fresh install from the client file through the first sync', async () => {
  const fake = daemon({ jobs: [{ status: 'running', processed: 2, added: 1 }, { status: 'done', processed: 3, added: 3, summary: { added: 3, errors: 1, processed: 3, skipped: 0, updated: 0 } }] });
  const view = open('gmail', fake);
  await screen.findByText('Google client file');
  const button = screen.getByRole('button', { name: 'Sign in with Google' }) as HTMLButtonElement;
  expect(button.disabled).toBe(true);
  await fireEvent.change(view.container.querySelector('input[type=file]')!, { target: { files: [new File(['{"installed":{}}'], 'client.json', { type: 'application/json' })] } });
  await fireEvent.input(screen.getByLabelText('Email address'), { target: { value: 'reader@example.com' } });
  await waitFor(() => expect(button.disabled).toBe(false));
  await fireEvent.click(button);
  await screen.findByText('Finish signing in to Google in your browser');
  fake.send({ type: 'url', url: 'https://example.com/authorize' });
  expect((await screen.findByRole('link', { name: 'Open sign-in page' })).getAttribute('href')).toBe('https://example.com/authorize');
  expect(fake.posts('/mail-sign-in')[0].body).toEqual({ provider: 'gmail', email: 'reader@example.com', client_json: '{"installed":{}}' });
  fake.send({ type: 'complete' });
  await screen.findByText('First sync running · 2 processed · 1 added');
  expect(screen.getByRole('button', { name: 'Done' })).toBeDefined();
  await screen.findByText('First sync finished · 3 added · 1 errors', undefined, { timeout: 4000 });
  expect(screen.getByRole('button', { name: 'Back to Add source' })).toBeDefined();
  expect(fake.posts('/cli/run')[0].body?.args).toEqual(expect.arrayContaining(['add-account', '--', 'reader@example.com']));
  expect(fake.posts('/imports')[0].body).toEqual({ source_id: 42 });
  await fireEvent.click(screen.getByRole('button', { name: 'Back to Add source' }));
  expect(screen.getByRole('list', { name: 'Source kinds' })).toBeDefined();
}, 15_000);

it('shows when Gmail uses administrator-approved Workspace access', async () => {
  const fake = daemon();
  const client = createAPIClient(async input => {
    const request = input as Request;
    if (request.method === 'GET' && new URL(request.url).pathname === '/api/v1/mail-sign-in') {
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
  expect(screen.queryByRole('link', { name: 'Open sign-in page' })).toBeNull();
});

it('registers the read-only Gmail grant without another sign-in', async () => {
  const fake = daemon({ googleClient: true });
  open('gmail', fake);
  await fireEvent.input(await screen.findByLabelText('Email address'), { target: { value: 'reader@example.com' } });
  const button = screen.getByRole('button', { name: 'Sign in with Google' }) as HTMLButtonElement;
  await waitFor(() => expect(button.disabled).toBe(false));
  await fireEvent.click(button);
  await waitFor(() => expect(fake.posts('/mail-sign-in')).toHaveLength(1));
  fake.send({ type: 'complete', readonly: true });
  await screen.findByText('First sync finished · 3 added');
  expect(fake.posts('/cli/run')[0].body?.args).toEqual(expect.arrayContaining(['add-account', '--readonly', '--', 'reader@example.com']));
});

it('shows a new link for Microsoft\'s second consent', async () => {
  const fake = daemon();
  open('microsoft', fake);
  await fireEvent.input(await screen.findByLabelText('Application (client) ID'), { target: { value: '00000000-0000-0000-0000-000000000001' } });
  await fireEvent.input(screen.getByLabelText('Email address'), { target: { value: 'reader@example.com' } });
  await fireEvent.click(screen.getByRole('button', { name: 'Sign in with Microsoft' }));
  await waitFor(() => expect(fake.posts('/mail-sign-in')).toHaveLength(1));
  fake.send({ type: 'url', url: 'https://example.com/first' });
  expect((await screen.findByRole('link', { name: 'Open sign-in page' })).getAttribute('href')).toBe('https://example.com/first');
  expect(screen.queryByRole('button', { name: 'Done' })).toBeNull();
  fake.send({ type: 'url', url: 'https://example.com/second' });
  await screen.findByText('Microsoft needs one more approval for mail access');
  expect(screen.getByRole('link', { name: 'Open sign-in page' }).getAttribute('href')).toBe('https://example.com/second');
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
  expect(screen.queryByRole('alert')).toBeNull();
  await screen.findByText('Uses the Google credentials saved in msgvault.');
  expect(screen.queryByText('Google client file')).toBeNull();
  await waitFor(() => expect((screen.getByRole('button', { name: 'Sign in with Google' }) as HTMLButtonElement).disabled).toBe(false));
  await fireEvent.click(screen.getByRole('button', { name: 'Sign in with Google' }));
  await waitFor(() => expect(fake.posts('/mail-sign-in')).toHaveLength(2));
  view.unmount();
  expect(fake.posts('/mail-sign-in')[1].signal.aborted).toBe(true);
  expect(fake.posts('/cli/run')).toHaveLength(0);
});

it('adds an IMAP mailbox with STARTTLS', async () => {
  const fake = daemon();
  open('imap', fake);
  await fillIMAP();
  await fireEvent.click(screen.getByRole('combobox', { name: /Security: SSL\/TLS/ }));
  await fireEvent.click(screen.getByRole('option', { name: 'STARTTLS' }));
  expect(screen.getByPlaceholderText('143')).toBeDefined();
  await fireEvent.click(screen.getByRole('button', { name: 'Add mailbox' }));
  await screen.findByText('First sync finished · 3 added');
  const run = fake.posts('/cli/run')[0].body!;
  expect(run.args).toEqual(expect.arrayContaining(['--host=imap.example.com', '--username=reader@example.com', '--starttls']));
});

it.each(['imap', 'gmail'])('handles a registration error for %s', async provider => {
  const fake = daemon({ googleClient: true });
  let registrations = 0;
  const client = createAPIClient(async input => {
    const request = input as Request;
    if (new URL(request.url).pathname === '/api/v1/cli/run' && registrations++ === 0) return new Response('{"type":"error","error":"Registration failed"}\n');
    return fake.client.fetch(input);
  });
  render(AddSourceDialog, { kind: kind(provider), client, onOpenSettings: () => {} });
  if (provider === 'imap') {
    await fillIMAP();
    await fireEvent.click(screen.getByRole('button', { name: 'Add mailbox' }));
  } else {
    await fireEvent.input(await screen.findByLabelText('Email address'), { target: { value: 'reader@example.com' } });
    await waitFor(() => expect((screen.getByRole('button', { name: 'Sign in with Google' }) as HTMLButtonElement).disabled).toBe(false));
    await fireEvent.click(screen.getByRole('button', { name: 'Sign in with Google' }));
    await waitFor(() => expect(fake.posts('/mail-sign-in')).toHaveLength(1));
    fake.send({ type: 'complete' });
  }
  expect((await screen.findByRole('alert')).textContent).toBe('Registration failed');
  expect(fake.posts('/imports')).toHaveLength(0);
  if (provider === 'imap') {
    expect((screen.getByLabelText('Server') as HTMLInputElement).value).toBe('imap.example.com');
  } else {
    await fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    await screen.findByText('First sync finished · 3 added');
    expect(fake.posts('/mail-sign-in')).toHaveLength(1);
  }
});

it('retries registration after the mailbox was saved but setup failed', async () => {
  const fake = daemon({ googleClient: true });
  let registrations = 0, refreshed = 0;
  const client = createAPIClient(async input => {
    const request = input as Request;
    if (new URL(request.url).pathname === '/api/v1/cli/run' && registrations++ === 0) return new Response('{"type":"error","error":"account saved, but could not finish setup"}\n');
    if (request.method === 'GET' && new URL(request.url).searchParams.get('email') && registrations) return Response.json({ message: 'already added' }, { status: 409 });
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
  await fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
  await screen.findByText('First sync finished · 3 added');
  expect(registrations).toBe(2);
  expect(fake.posts('/mail-sign-in')).toHaveLength(1);
  expect(fake.posts('/cli/run')[0].body?.args).toEqual(expect.arrayContaining(['add-account', '--readonly', '--', 'reader@example.com']));
  expect(fake.posts('/imports')[0].body).toEqual({ source_id: 42 });
});

it.each(['failed', 'status error'])('retries the first sync after %s', async failure => {
  const fake = daemon({ jobs: failure === 'failed' ? [{ status: 'failed', error: 'Mailbox unavailable' }, { status: 'done', processed: 0, added: 0 }] : [{ status: 'running' }, { status: 'done' }] });
  let statusReads = 0;
  const client = createAPIClient(async input => {
    const request = input as Request;
    if (failure === 'status error' && new URL(request.url).pathname === '/api/v1/imports/job' && statusReads++ === 0) return Response.json({ message: 'Temporary error' }, { status: 503 });
    return fake.client.fetch(input);
  });
  render(AddSourceDialog, { kind: kind('imap'), client, onOpenSettings: () => {} });
  await fillIMAP();
  await fireEvent.click(screen.getByRole('button', { name: 'Add mailbox' }));
  await screen.findByText(failure === 'failed' ? 'Mailbox unavailable' : 'Temporary error', undefined, { timeout: 4000 });
  await fireEvent.click(screen.getByRole('button', { name: 'Retry sync' }));
  await screen.findByText('First sync finished · 0 added', undefined, { timeout: 4000 });
  expect(fake.posts('/cli/run')).toHaveLength(1);
  expect(fake.posts('/imports').map(call => call.body)).toEqual(failure === 'failed' ? [{ source_id: 42 }, { source_id: 42 }] : [{ source_id: 42 }]);
}, 10_000);

it('does not report an unfamiliar import status as a finished sync', async () => {
  const fake = daemon({ jobs: [{ status: 'cancelled' }] });
  open('imap', fake);
  await fillIMAP();
  await fireEvent.click(screen.getByRole('button', { name: 'Add mailbox' }));
  expect((await screen.findByRole('alert')).textContent).toContain('cancelled');
  expect(screen.queryByText(/First sync finished/)).toBeNull();
  const reads = fake.calls.filter(call => call.method === 'GET' && call.path === '/api/v1/imports/job').length;
  await fireEvent.click(screen.getByRole('button', { name: 'Retry sync' }));
  await waitFor(() => expect(fake.calls.filter(call => call.method === 'GET' && call.path === '/api/v1/imports/job').length).toBeGreaterThan(reads));
  expect(fake.posts('/imports')).toHaveLength(1);
});

it('starts only one retry while the import response is pending', async () => {
  const fake = daemon({ jobs: [{ status: 'failed', error: 'Sync failed' }] });
  let attempts = 0;
  let finish!: (response: Response) => void;
  const client = createAPIClient(async input => {
    const request = input as Request;
    if (request.method === 'POST' && new URL(request.url).pathname === '/api/v1/imports' && ++attempts > 1) {
      return new Promise<Response>(resolve => { finish = resolve; });
    }
    return fake.client.fetch(input);
  });
  render(AddSourceDialog, { kind: kind('imap'), client, onOpenSettings: () => {} });
  await fillIMAP();
  await fireEvent.click(screen.getByRole('button', { name: 'Add mailbox' }));
  const retry = await screen.findByRole('button', { name: 'Retry sync' });
  await fireEvent.click(retry);
  await fireEvent.click(retry);
  expect(attempts).toBe(2);
  finish(Response.json({ account: 'reader@example.com', job_id: 'job', status: 'done', processed: 0, added: 0, skipped: 0, created_at: '2026-01-01T00:00:00Z', started_at: null, finished_at: null }));
  await screen.findByText('First sync finished · 0 added');
});

it('refreshes Sources when closed during the first sync', async () => {
  const fake = daemon({ jobs: [{ status: 'running', processed: 1, added: 1 }] });
  let closed = 0, done = 0;
  open('imap', fake, { onclose: () => closed++, ondone: () => done++ });
  await fillIMAP();
  await fireEvent.click(screen.getByRole('button', { name: 'Add mailbox' }));
  await screen.findByText('You can close this; Sources keeps showing its progress');
  await fireEvent.click(screen.getByRole('button', { name: 'Close' }));
  expect({ closed, done }).toEqual({ closed: 0, done: 1 });
});

it('refreshes Sources when registration finishes after closing', async () => {
  const fake = daemon();
  let finish!: (response: Response) => void;
  const client = createAPIClient(async input => new URL((input as Request).url).pathname.endsWith('/cli/run')
    ? new Promise<Response>(resolve => { finish = resolve; })
    : fake.client.fetch(input));
  let refreshed = 0;
  const view = render(AddSourceDialog, { kind: kind('imap'), client, onOpenSettings: () => {}, onadded: () => refreshed++ });
  await fillIMAP();
  await fireEvent.click(screen.getByRole('button', { name: 'Add mailbox' }));
  await waitFor(() => expect(finish).toBeDefined());
  view.unmount();
  finish(new Response('{"type":"stdout","data":"{\\"source_id\\":42}\\n"}\n{"type":"complete"}\n'));
  await waitFor(() => expect(refreshed).toBe(1));
});

it.each([
  ['gmail', 'https://localhost:8443/callback', 'ssh -L 8089:localhost:8089 user@server'],
  ['microsoft', 'https://localhost/callback', 'ssh -L 443:localhost:443 user@server'],
  ['microsoft', 'https://localhost:8443/callback', 'ssh -L 8443:localhost:8443 user@server'],
  ['microsoft', 'http://localhost:8089/callback', 'ssh -L 8089:localhost:8089 user@server'],
  ['microsoft', 'http://127.0.0.2:18089/callback', 'ssh -L 127.0.0.2:18089:127.0.0.2:18089 user@server'],
  ['microsoft', 'http://[::1]:18089/callback', 'ssh -L [::1]:18089:[::1]:18089 user@server'],
])('shows forwarding for %s %s', async (provider, redirectURI, command) => {
  const original = window.location;
  Object.defineProperty(window, 'location', { configurable: true, value: { ...original, hostname: 'archive.example.com' } });
  try {
    const fake = daemon({ googleClient: true, microsoftClient: true, redirectURI });
    open(provider, fake);
    await fireEvent.input(await screen.findByLabelText('Email address'), { target: { value: 'reader@example.com' } });
    await fireEvent.click(screen.getByRole('button', { name: provider === 'gmail' ? 'Sign in with Google' : 'Sign in with Microsoft' }));
    await screen.findByText(/Using msgvault from another computer/);
    expect(screen.getByRole('button', { name: `Copy ${command}` })).toBeDefined();
    if (provider === 'microsoft' && redirectURI.startsWith('https:')) expect(screen.getByText(/self-signed certificate/)).toBeDefined();
  } finally {
    Object.defineProperty(window, 'location', { configurable: true, value: original });
  }
});

it.each([false, true])('handles Workspace access with an existing mailbox: %s', async existing => {
  const fake = daemon();
  const client = createAPIClient(async input => {
    const request = input as Request;
    const url = new URL(request.url);
    if (request.method === 'GET' && url.pathname === '/api/v1/mail-sign-in') {
      if (existing && url.searchParams.get('email') === 'reader@example.com') return Response.json({ message: 'This Gmail account is already added. Use a different address.' }, { status: 409 });
      return Response.json({ google_client: true, google_service_account: true, microsoft_client: false, microsoft_redirect_uri: 'http://localhost:8089/callback/microsoft' });
    }
    return fake.client.fetch(input);
  });
  render(AddSourceDialog, { kind: kind('gmail'), client, onOpenSettings: () => {} });
  await screen.findByText('Uses administrator-approved Google Workspace access.');
  expect(screen.queryByText('Google client file')).toBeNull();
  await fireEvent.input(screen.getByLabelText('Email address'), { target: { value: 'reader@example.com' } });
  const button = screen.getByRole('button', { name: 'Add mailbox' }) as HTMLButtonElement;
  if (existing) {
    expect((await screen.findByRole('alert')).textContent).toContain('already added');
    expect(button.disabled).toBe(true);
    expect(fake.posts('/cli/run')).toHaveLength(0);
    expect(fake.posts('/imports')).toHaveLength(0);
  } else {
    await waitFor(() => expect(button.disabled).toBe(false));
    await fireEvent.click(button);
    await screen.findByText('First sync finished · 3 added');
    expect(fake.posts('/mail-sign-in')).toHaveLength(0);
    expect(screen.queryByRole('link', { name: 'Open sign-in page' })).toBeNull();
  }
});

it.each(['stale response', 'failed lookup'])('handles address lookup: %s', async scenario => {
  if (scenario === 'stale response') {
  const fake = daemon();
  let releaseOld: () => void = () => {};
  let oldStarted = false;
  let oldFinished!: () => void;
  const oldDone = new Promise<void>(resolve => oldFinished = resolve);
  const client = createAPIClient(async input => {
    const request = input as Request;
    const url = new URL(request.url);
    if (request.method === 'GET' && url.pathname === '/api/v1/mail-sign-in') {
      const email = url.searchParams.get('email');
      if (email === 'saved@example.com') {
        oldStarted = true;
        await new Promise<void>(resolve => releaseOld = resolve);
        const response = Response.json({ google_client: true, microsoft_client: false, microsoft_redirect_uri: 'http://localhost:8089/callback/microsoft' });
        oldFinished();
        return response;
      }
    }
    return fake.client.fetch(input);
  });
  render(AddSourceDialog, { kind: kind('gmail'), client, onOpenSettings: () => {} });
  await screen.findByText('Google client file');
  await fireEvent.input(screen.getByLabelText('Email address'), { target: { value: 'saved@example.com' } });
  await waitFor(() => expect(oldStarted).toBe(true));
  await fireEvent.input(screen.getByLabelText('Email address'), { target: { value: 'other@example.com' } });
  await act(async () => { releaseOld(); await oldDone; });
  expect(screen.queryByText('Uses the Google credentials saved in msgvault.')).toBeNull();
  expect(screen.getByText('Google client file')).toBeDefined();
  expect((screen.getByRole('button', { name: 'Sign in with Google' }) as HTMLButtonElement).disabled).toBe(true);
    return;
  }

  const fake = daemon({ googleClient: true });
  let failing = true;
  let release: () => void = () => {};
  const client = createAPIClient(async input => {
    const request = input as Request;
    const url = new URL(request.url);
    if (request.method === 'GET' && url.pathname === '/api/v1/mail-sign-in') {
      const email = url.searchParams.get('email');
      if (email === 'broken@example.com' && failing) return Response.json({ title: 'Lookup failed', detail: 'Lookup failed' }, { status: 500 });
      if (email === 'reader@example.com') await new Promise<void>(resolve => release = resolve);
    }
    return fake.client.fetch(input);
  });
  render(AddSourceDialog, { kind: kind('gmail'), client, onOpenSettings: () => {} });
  await screen.findByText('Uses the Google credentials saved in msgvault.');
  await fireEvent.input(screen.getByLabelText('Email address'), { target: { value: 'broken@example.com' } });
  await screen.findByRole('alert');
  failing = false;
  await fireEvent.input(screen.getByLabelText('Email address'), { target: { value: 'reader@example.com' } });
  expect(screen.queryByRole('alert')).toBeNull();
  // The saved-client line stays put while the new address is checked, but Sign in waits for it.
  expect(screen.getByText('Uses the Google credentials saved in msgvault.')).toBeDefined();
  const button = screen.getByRole('button', { name: 'Sign in with Google' }) as HTMLButtonElement;
  expect(button.disabled).toBe(true);
  release();
  await waitFor(() => expect(button.disabled).toBe(false));
});
