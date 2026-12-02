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
  expect(fake.posts('/cli/run')[0].body?.args).toEqual(['add-account', '--result-json', '--', 'reader@example.com']);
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
  await screen.findByText('Adding reader@example.com…');
  expect(screen.queryByText('Finish signing in to Google in your browser')).toBeNull();
  fake.send({ type: 'complete', email: 'reader@example.com' });
  await screen.findByText('First sync finished · 3 added');
  expect(fake.posts('/cli/run')[0].body?.args).toEqual(['add-account', '--result-json', '--', 'reader@example.com']);
});

it('registers a read-only Gmail grant with --readonly and hides a saved client file', async () => {
  const fake = daemon({ googleClient: true });
  open('gmail', fake);
  await screen.findByText('Uses the Google credentials saved in msgvault.');
  expect(screen.queryByText('Google client file')).toBeNull();
  expect(screen.queryByText('Which password?')).toBeNull();
  await fireEvent.input(screen.getByLabelText('Email address'), { target: { value: 'reader@example.com' } });
  await waitFor(() => expect((screen.getByRole('button', { name: 'Sign in with Google' }) as HTMLButtonElement).disabled).toBe(false));
  await fireEvent.click(screen.getByRole('button', { name: 'Sign in with Google' }));
  await waitFor(() => expect(fake.posts('/mail-sign-in')).toHaveLength(1));
  expect(fake.posts('/mail-sign-in')[0].body).toEqual({ provider: 'gmail', email: 'reader@example.com' });
  fake.send({ type: 'complete', readonly: true, email: 'Reader@example.com' });
  await screen.findByText('First sync finished · 3 added');
  expect(fake.posts('/cli/run')[0].body?.args).toEqual(['add-account', '--result-json', '--readonly', '--', 'Reader@example.com']);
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
  expect(fake.posts('/cli/run')[0].body?.args).toEqual(['add-o365', '--result-json', '--oauth-preflighted', '--', 'reader@example.com']);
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

it('aborts the sign-in on Start over and on close', async () => {
  const fake = daemon({ googleClient: true });
  const view = open('gmail', fake);
  await fireEvent.input(await screen.findByLabelText('Email address'), { target: { value: 'reader@example.com' } });
  await fireEvent.click(screen.getByRole('button', { name: 'Sign in with Google' }));
  await waitFor(() => expect(fake.posts('/mail-sign-in')).toHaveLength(1));
  await fireEvent.click(screen.getByRole('button', { name: 'Start over' }));
  expect(fake.posts('/mail-sign-in')[0].signal.aborted).toBe(true);
  expect((screen.getByLabelText('Email address') as HTMLInputElement).value).toBe('reader@example.com');
  expect(screen.queryByRole('alert')).toBeNull();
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
  expect(screen.getByText('Which password?')).toBeDefined();
  await fireEvent.click(screen.getByRole('combobox', { name: /Security: SSL\/TLS/ }));
  await fireEvent.click(screen.getByRole('option', { name: 'STARTTLS' }));
  expect(screen.getByPlaceholderText('143')).toBeDefined();
  await fireEvent.click(screen.getByRole('button', { name: 'Add mailbox' }));
  await screen.findByText('First sync finished · 3 added');
  const run = fake.posts('/cli/run')[0].body!;
  expect(run.args).toEqual(expect.arrayContaining(['--host=imap.example.com', '--username=reader@example.com', '--starttls']));
});

it('shows a registration error and keeps the fields', async () => {
  const fake = daemon();
  const failing = createAPIClient(async input => (new URL((input as Request).url).pathname.endsWith('/cli/run')
    ? new Response('{"type":"error","error":"Registration failed"}\n')
    : fake.client.fetch(input)));
  render(AddSourceDialog, { kind: kind('imap'), client: failing, onOpenSettings: () => {} });
  await fillIMAP();
  await fireEvent.click(screen.getByRole('button', { name: 'Add mailbox' }));
  expect((await screen.findByRole('alert')).textContent).toBe('Registration failed');
  expect((screen.getByLabelText('Server') as HTMLInputElement).value).toBe('imap.example.com');
  expect(fake.posts('/imports')).toHaveLength(0);
});

it('retries a failed first sync by source without adding the account again', async () => {
  const fake = daemon({ jobs: [{ status: 'failed', error: 'Mailbox unavailable' }, { status: 'done', processed: 0, added: 0 }] });
  open('imap', fake);
  await fillIMAP();
  await fireEvent.click(screen.getByRole('button', { name: 'Add mailbox' }));
  await screen.findByText('Mailbox unavailable');
  await fireEvent.click(screen.getByRole('button', { name: 'Retry sync' }));
  await screen.findByText('First sync finished · 0 added');
  expect(fake.posts('/cli/run')).toHaveLength(1);
  expect(fake.posts('/imports').map(call => call.body)).toEqual([{ source_id: 42 }, { source_id: 42 }]);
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

it('resumes watching the same running import after a temporary status error', async () => {
  const fake = daemon({ jobs: [{ status: 'running' }, { status: 'done' }] });
  let statusReads = 0;
  const client = createAPIClient(async input => {
    const request = input as Request;
    if (new URL(request.url).pathname === '/api/v1/imports/job' && statusReads++ === 0) return Response.json({ message: 'Temporary error' }, { status: 503 });
    return fake.client.fetch(input);
  });
  render(AddSourceDialog, { kind: kind('imap'), client, onOpenSettings: () => {} });
  await fillIMAP();
  await fireEvent.click(screen.getByRole('button', { name: 'Add mailbox' }));
  await screen.findByText('Temporary error', undefined, { timeout: 4000 });
  await fireEvent.click(screen.getByRole('button', { name: 'Retry sync' }));
  await screen.findByText('First sync finished · 0 added', undefined, { timeout: 4000 });
  expect(fake.posts('/imports')).toHaveLength(1);
}, 10_000);

it('shows port forwarding instructions for a remote browser', async () => {
  const original = window.location;
  Object.defineProperty(window, 'location', { configurable: true, value: { ...original, hostname: 'archive.example.com' } });
  try {
    const fake = daemon({ googleClient: true });
    open('gmail', fake);
    await fireEvent.input(await screen.findByLabelText('Email address'), { target: { value: 'reader@example.com' } });
    await fireEvent.click(screen.getByRole('button', { name: 'Sign in with Google' }));
    await screen.findByText(/Using msgvault from another computer/);
    expect(screen.getByRole('button', { name: 'Copy ssh -L 8089:localhost:8089 user@server' })).toBeDefined();
  } finally {
    Object.defineProperty(window, 'location', { configurable: true, value: original });
  }
});

it('uses port 443 for a Microsoft HTTPS callback without an explicit port', async () => {
  const original = window.location;
  Object.defineProperty(window, 'location', { configurable: true, value: { ...original, hostname: 'archive.example.com' } });
  try {
    const fake = daemon({ microsoftClient: true, redirectURI: 'https://localhost/callback' });
    open('microsoft', fake);
    await fireEvent.input(await screen.findByLabelText('Email address'), { target: { value: 'reader@example.com' } });
    await fireEvent.click(screen.getByRole('button', { name: 'Sign in with Microsoft' }));
    await screen.findByText(/Using msgvault from another computer/);
    expect(screen.getByRole('button', { name: 'Copy ssh -L 443:localhost:443 user@server' })).toBeDefined();
  } finally {
    Object.defineProperty(window, 'location', { configurable: true, value: original });
  }
});

it.each([
  ['microsoft', 'https://localhost:8443/callback', true],
  ['microsoft', 'http://localhost:8089/callback', false],
  ['gmail', 'https://localhost:8443/callback', false],
])('shows certificate guidance only for an HTTPS Microsoft callback (%s, %s)', async (provider, redirectURI, visible) => {
  const fake = daemon({ googleClient: true, microsoftClient: true, redirectURI });
  open(provider, fake);
  await fireEvent.input(await screen.findByLabelText('Email address'), { target: { value: 'reader@example.com' } });
  await fireEvent.click(screen.getByRole('button', { name: provider === 'gmail' ? 'Sign in with Google' : 'Sign in with Microsoft' }));
  await screen.findByText(/Finish signing in to/);
  const guidance = screen.queryByText('Microsoft’s local return address uses a self-signed certificate generated by msgvault. If your browser warns, choose “Advanced → Accept the risk and continue.”');
  expect(!!guidance).toBe(visible);
});

it.each([
  ['http://127.0.0.2:18089/callback', 'ssh -L 127.0.0.2:18089:127.0.0.2:18089 user@server'],
  ['http://[::1]:18089/callback', 'ssh -L [::1]:18089:[::1]:18089 user@server'],
])('forwards the configured Microsoft callback host for %s', async (redirectURI, command) => {
  const original = window.location;
  Object.defineProperty(window, 'location', { configurable: true, value: { ...original, hostname: 'archive.example.com' } });
  try {
    const fake = daemon({ microsoftClient: true, redirectURI });
    open('microsoft', fake);
    await fireEvent.input(await screen.findByLabelText('Email address'), { target: { value: 'reader@example.com' } });
    await fireEvent.click(screen.getByRole('button', { name: 'Sign in with Microsoft' }));
    await screen.findByText(/Using msgvault from another computer/);
    expect(screen.getByRole('button', { name: `Copy ${command}` })).toBeDefined();
  } finally {
    Object.defineProperty(window, 'location', { configurable: true, value: original });
  }
});

it('allows an existing named Gmail account without a default client', async () => {
  const fake = daemon();
  const client = createAPIClient(async input => {
    const request = input as Request;
    const url = new URL(request.url);
    if (request.method === 'GET' && url.pathname === '/api/v1/mail-sign-in' && url.searchParams.get('email') === 'reader@example.com') {
      return Response.json({ google_client: true, microsoft_client: false, microsoft_redirect_uri: 'http://localhost:8089/callback/microsoft' });
    }
    return fake.client.fetch(input);
  });
  render(AddSourceDialog, { kind: kind('gmail'), client, onOpenSettings: () => {} });
  await screen.findByText('Google client file');
  await fireEvent.input(screen.getByLabelText('Email address'), { target: { value: 'reader@example.com' } });
  await screen.findByText('Uses the Google credentials saved in msgvault.');
  const button = screen.getByRole('button', { name: 'Sign in with Google' }) as HTMLButtonElement;
  expect(button.disabled).toBe(false);
});

it('allows an existing named Microsoft account without asking for a client ID', async () => {
  const fake = daemon();
  let lookupProvider: string | null = null;
  const client = createAPIClient(async input => {
    const request = input as Request;
    const url = new URL(request.url);
    if (request.method === 'GET' && url.pathname === '/api/v1/mail-sign-in' && url.searchParams.get('email') === 'reader@example.com') {
      lookupProvider = url.searchParams.get('provider');
      return Response.json({ google_client: false, microsoft_client: true, microsoft_redirect_uri: 'http://localhost:8089/callback/microsoft' });
    }
    return fake.client.fetch(input);
  });
  render(AddSourceDialog, { kind: kind('microsoft'), client, onOpenSettings: () => {} });
  await screen.findByLabelText('Application (client) ID');
  await fireEvent.input(screen.getByLabelText('Email address'), { target: { value: 'reader@example.com' } });
  await waitFor(() => expect(screen.queryByLabelText('Application (client) ID')).toBeNull());
  const button = screen.getByRole('button', { name: 'Sign in with Microsoft' }) as HTMLButtonElement;
  await waitFor(() => expect(button.disabled).toBe(false));
  expect(lookupProvider).toBe('microsoft');
});

it('ignores a slower lookup for an address that was changed', async () => {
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
});

it('keeps Sign in off until the new address is looked up, then clears a failed lookup', async () => {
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

it('retries registration without asking for consent again', async () => {
  const fake = daemon({ googleClient: true });
  let registrations = 0;
  const client = createAPIClient(async input => {
    const request = input as Request;
    if (new URL(request.url).pathname === '/api/v1/cli/run' && registrations++ === 0) {
      return new Response('{"type":"error","error":"Registration failed"}\n');
    }
    return fake.client.fetch(input);
  });
  render(AddSourceDialog, { kind: kind('gmail'), client, onOpenSettings: () => {} });
  await fireEvent.input(await screen.findByLabelText('Email address'), { target: { value: 'reader@example.com' } });
  await waitFor(() => expect((screen.getByRole('button', { name: 'Sign in with Google' }) as HTMLButtonElement).disabled).toBe(false));
  await fireEvent.click(screen.getByRole('button', { name: 'Sign in with Google' }));
  await waitFor(() => expect(fake.posts('/mail-sign-in')).toHaveLength(1));
  fake.send({ type: 'complete', email: 'reader@example.com' });
  await screen.findByText('Registration failed');
  await fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
  await waitFor(() => expect(registrations).toBe(2));
  expect(fake.posts('/mail-sign-in')).toHaveLength(1);
  await screen.findByText('First sync finished · 3 added');
});
