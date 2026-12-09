import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { expect, it, vi } from 'vitest';
import { createAPIClient } from '../../api/client';
import { AGENT_SETUP_PROMPT } from '../../sources/add-source';
import FirstRun from './FirstRun.svelte';

function client(register: () => Response | Promise<Response>) {
  return createAPIClient(async input => {
    const path = new URL((input as Request).url).pathname;
    if (path === '/api/v1/cli/run') return register();
    return Response.json({ account: 'reader@example.com', job_id: 'job', processed: 1, added: 1, skipped: 0, created_at: '2026-01-01T00:00:00Z', started_at: null, finished_at: null, status: 'running' });
  });
}

async function addIMAP() {
  await fireEvent.click(screen.getByRole('tab', { name: 'IMAP' }));
  await fireEvent.input(screen.getByLabelText('Server'), { target: { value: 'imap.example.com' } });
  await fireEvent.input(screen.getByLabelText('Username'), { target: { value: 'reader@example.com' } });
  await fireEvent.input(screen.getByLabelText('Password'), { target: { value: 'synthetic-password' } });
  await fireEvent.click(screen.getByRole('button', { name: 'Add mailbox' }));
}

const props = { onimport: () => {}, onOpenContacts: () => {}, ondone: () => {} };
const registeredIMAP = () => new Response('{"type":"stdout","data":"{\\"source_id\\":42,\\"identifier\\":\\"imaps://reader%40example.com@imap.example.com:993\\"}\\n"}\n{"type":"complete"}\n');

it('keeps other sources open after a failed connection', async () => {
  const onadded = vi.fn(), onpartial = vi.fn();
  render(FirstRun, { ...props, onadded, onpartial, client: client(() => Response.json({ message: 'connection test failed: connection refused' }, { status: 502 })) });
  await addIMAP();
  await screen.findByText('connection test failed: connection refused');
  expect(onpartial).toHaveBeenCalledOnce();
  expect(onadded).not.toHaveBeenCalled();
  await fireEvent.click(screen.getByRole('tab', { name: 'Gmail' }));
  expect(screen.getByRole('tab', { name: 'Gmail' }).getAttribute('aria-selected')).toBe('true');
});

it('holds the first sync in view once the account is added', async () => {
  const onadded = vi.fn();
  render(FirstRun, { ...props, onadded, onpartial: () => {}, client: client(registeredIMAP) });
  await addIMAP();
  await screen.findByText('First sync running · 1 processed · 1 added');
  expect(onadded).toHaveBeenCalledOnce();
  for (const name of ['Gmail', 'Microsoft', 'Other sources']) expect((screen.getByRole('tab', { name }) as HTMLButtonElement).disabled).toBe(true);
});

it('keeps the IMAP tab while its account is being added', async () => {
  let finishRegistration!: (response: Response) => void;
  render(FirstRun, { ...props, onadded: () => {}, onpartial: () => {}, client: client(() => new Promise(resolve => (finishRegistration = resolve))) });
  await addIMAP();
  await screen.findByText('Adding reader@example.com…');
  await fireEvent.click(screen.getByRole('tab', { name: 'Gmail' }));
  finishRegistration(registeredIMAP());
  await screen.findByText('First sync running · 1 processed · 1 added');
  expect(screen.getByRole('tab', { name: 'IMAP' }).getAttribute('aria-selected')).toBe('true');
  expect(screen.getByRole('button', { name: 'Done' })).toBeDefined();
});

it('follows a server typed after a preset', async () => {
  render(FirstRun, { ...props, onadded: () => {}, onpartial: () => {}, client: client(() => Response.json({})) });
  await fireEvent.click(screen.getByRole('tab', { name: 'IMAP' }));
  await fireEvent.click(screen.getByRole('radio', { name: 'iCloud' }));
  expect(screen.getByRole('link', { name: 'Create one' }).getAttribute('href')).toBe('https://support.apple.com/en-us/102654');
  await fireEvent.input(screen.getByLabelText('Server'), { target: { value: 'imap.example.com' } });
  expect(screen.getByRole('radio', { name: 'Other' }).getAttribute('aria-checked')).toBe('true');
  expect(screen.queryByRole('link', { name: 'Create one' })).toBeNull();
  await fireEvent.input(screen.getByLabelText('Server'), { target: { value: 'imap.fastmail.com' } });
  expect(screen.getByRole('radio', { name: 'Fastmail' }).getAttribute('aria-checked')).toBe('true');
});

it('opens the mail-file import and contacts from other sources', async () => {
  const onimport = vi.fn(), onOpenContacts = vi.fn();
  render(FirstRun, { ...props, onimport, onOpenContacts, onadded: () => {}, onpartial: () => {}, client: client(() => Response.json({})) });
  await fireEvent.click(screen.getByRole('tab', { name: 'Other sources' }));
  await fireEvent.click(screen.getByRole('button', { name: 'Contacts' }));
  expect(onOpenContacts).toHaveBeenCalledOnce();
  await fireEvent.input(screen.getByLabelText('File location'), { target: { value: '/home/demo/Downloads/All mail.mbox' } });
  await fireEvent.input(screen.getByLabelText('Email address'), { target: { value: 'reader@example.com' } });
  await fireEvent.click(screen.getByRole('button', { name: 'Import' }));
  expect(onimport).toHaveBeenCalledOnce();
});

it('announces when the agent prompt cannot be copied', async () => {
  const onAnnounce = vi.fn();
  const originalClipboard = navigator.clipboard;
  const originalExecCommand = Object.getOwnPropertyDescriptor(document, 'execCommand');
  Object.defineProperty(document, 'execCommand', { configurable: true, value: vi.fn(() => false) });
  Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText: vi.fn(async () => { throw new DOMException('Clipboard permission denied', 'NotAllowedError'); }) } });
  try {
    render(FirstRun, { ...props, onAnnounce, onadded: () => {}, onpartial: () => {}, client: client(() => Response.json({})) });
    await fireEvent.click(screen.getByRole('button', { name: 'Copy prompt' }));
    await screen.findByRole('button', { name: "Couldn't copy" });
    expect(onAnnounce.mock.calls).toEqual([["Couldn't copy"]]);
  } finally {
    if (originalExecCommand) Object.defineProperty(document, 'execCommand', originalExecCommand);
    else Reflect.deleteProperty(document, 'execCommand');
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: originalClipboard });
  }
});

it('copies the agent prompt with its commands marked for the agent', async () => {
  const writeText = vi.fn(async () => undefined);
  const originalClipboard = navigator.clipboard;
  Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText } });
  try {
    const onAnnounce = vi.fn();
    render(FirstRun, { ...props, onAnnounce, onadded: () => {}, onpartial: () => {}, client: client(() => Response.json({})) });
    expect(screen.getByText('msgvault agent setup').tagName).toBe('CODE');
    await fireEvent.click(screen.getByRole('button', { name: 'Copy prompt' }));
    await waitFor(() => expect(writeText.mock.calls).toEqual([[AGENT_SETUP_PROMPT]]));
    await screen.findByRole('button', { name: 'Copied' });
    expect(onAnnounce.mock.calls).toEqual([['Copied']]);
  } finally {
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: originalClipboard });
  }
});

it('opens the streamed Google sign-in page from its primary button', async () => {
  const openPage = vi.spyOn(window, 'open').mockReturnValue(null);
  const encoder = new TextEncoder();
  const signInClient = createAPIClient(async input => {
    const request = input as Request;
    if (request.method === 'GET') return Response.json({ google_client: true, microsoft_client: false, microsoft_redirect_uri: 'http://localhost:8089/callback/microsoft' });
    return new Response(new ReadableStream({ start: controller => controller.enqueue(encoder.encode(`${JSON.stringify({ type: 'url', url: 'https://example.com/authorize' })}\n`)) }));
  });
  try {
    render(FirstRun, { ...props, onadded: () => {}, onpartial: () => {}, client: signInClient });
    await screen.findByText('Uses the Google credentials saved in msgvault.');
    await fireEvent.input(screen.getByLabelText('Email address'), { target: { value: 'reader@example.com' } });
    await fireEvent.click(screen.getByRole('button', { name: 'Sign in with Google' }));
    await fireEvent.click(await screen.findByRole('button', { name: 'Open sign-in page' }));
    expect(openPage).toHaveBeenCalledWith('https://example.com/authorize', '_blank', 'noreferrer');
  } finally {
    openPage.mockRestore();
  }
});
