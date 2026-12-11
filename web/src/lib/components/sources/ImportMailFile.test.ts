import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, expect, it } from 'vitest';
import { createAPIClient } from '../../api/client';
import { mailFileImport } from '../../sources/mail-file-import.svelte';
import ImportMailFile from './ImportMailFile.svelte';
import { resetMailFileImport } from '../../sources/mail-file-import.test-support';

afterEach(resetMailFileImport);

type Call = { path: string; body?: Record<string, unknown> };

/** A fake daemon: the import stream answers with `stream`, or stays open when it is unset. */
function daemon({ stream, files = [] as Record<string, unknown>[] }: { stream?: string; files?: Record<string, unknown>[] } = {}) {
  const calls: Call[] = [];
  const client = createAPIClient(async input => {
    const request = input as Request;
    const path = new URL(request.url).pathname;
    const body = request.method === 'POST' ? await request.json() as Record<string, unknown> : undefined;
    calls.push({ path, body });
    if (path === '/api/v1/mail-files') return Response.json({ files });
    if (stream !== undefined) return new Response(stream);
    return new Response(new ReadableStream({
      start(controller) { request.signal.addEventListener('abort', () => controller.error(new DOMException('Aborted', 'AbortError'))); },
    }));
  });
  const runs = () => calls.filter(call => call.path === '/api/v1/cli/run');
  return { client, runs };
}

async function fill(path: string, email = 'reader@example.com') {
  await fireEvent.input(screen.getByLabelText('File location'), { target: { value: path } });
  await fireEvent.input(screen.getByLabelText('Email address'), { target: { value: email } });
}

const importButton = () => screen.getByRole('button', { name: 'Import' }) as HTMLButtonElement;

it('imports the entered file and email', async () => {
  const path = '/mail/Downloads/All mail.mbox';
  const fake = daemon({ stream: '{"type":"stdout","data":"Import complete.\\n"}\n{"type":"complete"}\n' });
  render(ImportMailFile, { client: fake.client });
  await fill(path);
  await fireEvent.click(importButton());
  await waitFor(() => expect(mailFileImport.state).toBe('done'));
  expect(fake.runs()[0].body?.args).toEqual(['import-mbox', '--', 'reader@example.com', path]);
});

it('disables Import for a bad email and says why', async () => {
  render(ImportMailFile, { client: daemon().client });
  await fill('/mail/a.mbox', 'reader');
  expect(importButton().disabled).toBe(true);
  screen.getByText('Enter a full address, e.g. you@example.com');
});

it('disables the form while an import runs', async () => {
  const fake = daemon();
  render(ImportMailFile, { client: fake.client });
  await fill('/mail/a.mbox');
  await fireEvent.click(importButton());
  await waitFor(() => expect(fake.runs()).toHaveLength(1));
  expect(importButton().disabled).toBe(true);
  expect((screen.getByLabelText('File location') as HTMLInputElement).disabled).toBe(true);
});

it('tells apart same-named files in Downloads and fills the location from one', async () => {
  const files = [
    { name: 'Takeout/Mail/All mail Including Spam and Trash.mbox', path: '/mail/Downloads/Takeout/Mail/All mail Including Spam and Trash.mbox', size_bytes: 3435973837 },
    { name: 'Takeout (1)/Mail/All mail Including Spam and Trash.mbox', path: '/mail/Downloads/Takeout (1)/Mail/All mail Including Spam and Trash.mbox', size_bytes: 3435973837 },
  ];
  render(ImportMailFile, { client: daemon({ files }).client });
  await fireEvent.click(screen.getByRole('button', { name: 'Look in Downloads' }));
  await fireEvent.click(await screen.findByRole('button', { name: /Takeout \(1\)\/Mail\/All mail Including Spam and Trash.mbox · .+/ }));
  screen.getByRole('button', { name: /Takeout\/Mail\/All mail Including Spam and Trash.mbox · .+/ });
  expect((screen.getByLabelText('File location') as HTMLInputElement).value).toBe(files[1].path);
});

it('says the file must be on the computer running msgvault', () => {
  render(ImportMailFile, { client: daemon().client });
  screen.getByText(/^A path on the computer running msgvault\./);
});

it('says when Downloads has no mail files', async () => {
  render(ImportMailFile, { client: daemon().client });
  await fireEvent.click(screen.getByRole('button', { name: 'Look in Downloads' }));
  await screen.findByText(/^No .mbox or .pst files in Downloads./);
});

it.each([
  'export file: stat /home/you/Downlods/All mail.mbox: no such file or directory',
  'fingerprint pst: open /home/you/Downlods/All mail.mbox: no such file or directory',
])('says plainly when the file is missing and keeps %s under Details', async cause => {
  const stderr = `Error: file not found: "All mail.mbox"\nhint: ${cause}\n`;
  const fake = daemon({ stream: `${JSON.stringify({ type: 'stderr', data: stderr })}\n{"type":"failed"}\n` });
  render(ImportMailFile, { client: fake.client });
  await fill('/home/you/Downlods/All mail.mbox');
  await fireEvent.click(importButton());
  await waitFor(() => expect(mailFileImport.state).toBe('failed'));
  expect(mailFileImport.error).toBe("Can't find All mail.mbox at that location. Check the path, or use Look in Downloads.");
  expect(mailFileImport.details).toBe(stderr.trim());
});
