import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { expect, it, vi } from 'vitest';
import { createAPIClient } from '../../api/client';
import { AGENT_SETUP_PROMPT } from '../../sources/add-source';
import FirstRun from './FirstRun.svelte';

function client(register: () => Response) {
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
  render(FirstRun, { ...props, onadded, onpartial: () => {}, client: client(() => new Response('{"type":"stdout","data":"{\\"source_id\\":42,\\"identifier\\":\\"imaps://reader%40example.com@imap.example.com:993\\"}\\n"}\n{"type":"complete"}\n')) });
  await addIMAP();
  await screen.findByText('First sync running · 1 processed · 1 added');
  expect(onadded).toHaveBeenCalledOnce();
  for (const name of ['Gmail', 'Microsoft', 'Other sources']) expect((screen.getByRole('tab', { name }) as HTMLButtonElement).disabled).toBe(true);
});

it('copies the agent prompt with its commands marked for the agent', async () => {
  const writeText = vi.fn(async () => undefined);
  const originalClipboard = navigator.clipboard;
  Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText } });
  try {
    render(FirstRun, { ...props, onadded: () => {}, onpartial: () => {}, client: client(() => Response.json({})) });
    expect(screen.getByText('msgvault agent setup').tagName).toBe('CODE');
    await fireEvent.click(screen.getByRole('button', { name: 'Copy prompt' }));
    await waitFor(() => expect(writeText.mock.calls).toEqual([[AGENT_SETUP_PROMPT]]));
    await screen.findByRole('button', { name: 'Copied' });
  } finally {
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: originalClipboard });
  }
});
