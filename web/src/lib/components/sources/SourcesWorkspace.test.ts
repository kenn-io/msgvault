import { tick } from 'svelte';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { CardDAVConnectionResponse, CardDAVRunResponse, CardDAVStatusResponse } from '../../api/generated/models';

import { createCaptureClient } from '../../telemetry/capture.test-support';
import SourcesWorkspace from './SourcesWorkspace.svelte';
import { openImportStream, resetMailFileImport } from '../../sources/mail-file-import.test-support';
import { mailFileImport } from '../../sources/mail-file-import.svelte';
import { ADD_SOURCE_KINDS, type CommandSourceKind } from '../../sources/add-source';
import { formatDateTime } from '../../util/format';
import { cardDAVRepairCopy } from '../../carddav/account-settings';
import { sourceStatus, syncRunStatus } from '../../jobs/fixtures.test-support';

function source(overrides: Record<string, unknown> = {}) {
  return sourceStatus({ display_name: 'Archive', ...overrides });
}

function run(status: string, processed: number, overrides: Record<string, unknown> = {}) {
  return syncRunStatus({
    id: 9, started_at: '2026-07-19T10:00:00Z', completed_at: ['running', 'paused'].includes(status) ? null : '2026-07-19T10:01:00Z', status,
    messages_processed: processed, messages_added: processed, ...overrides
  });
}

const contact = {
  connection: 'default', orphaned: false,
  status: {
    configured: true, available: true, credential_configured: true, enabled: false, scheduled: false, schedule: '', scheduler_running: false,
    account: { base_url: 'https://contacts.example.com/', username: 'user-a' },
    latest: { id: 1, state: 'succeeded', started_at: '2026-07-19T10:00:00Z', finished_at: '2026-07-19T10:00:05Z',
      books: 1, created: 4, updated: 0, removed: 0, trigger: 'manual', full: false, account_id: 1 },
    latest_successful: { id: 1, state: 'succeeded', started_at: '2026-07-19T10:00:00Z',
      finished_at: '2026-07-19T10:00:05Z', books: 1, created: 4, updated: 0, removed: 0, trigger: 'manual',
      full: false, account_id: 1 }
  }
} satisfies CardDAVConnectionResponse;

type Handler = (url: URL, request: Request) => Response | Promise<Response> | undefined;

// Routes the sources page reads. A handler answers first; anything else is empty.
function api(sources: unknown[], handler: Handler = () => undefined, contacts: Array<{ connection: string; status: unknown }> = []) {
  return vi.fn<typeof fetch>(async (input) => {
    const request = input as Request;
    const url = new URL(request.url);
    const custom = handler(url, request);
    if (custom) return custom;
    if (url.pathname.endsWith('/sources/status')) return Response.json({ sources });
    if (url.pathname.endsWith('/carddav/connections')) return Response.json({ connections: contacts });
    if (url.pathname.endsWith('/carddav/status')) return Response.json(contacts.find(contact => contact.connection === url.searchParams.get('connection'))?.status);
    if (url.pathname.endsWith('/carddav/books')) return Response.json({ books: [] });
    if (url.pathname.endsWith('/carddav/runs')) return Response.json({ runs: [] });
    if (url.pathname.endsWith('/sync-settings')) return Response.json({ enabled: false, schedule: '', pending_restart: false }, { headers: { ETag: '"one"' } });
    return Response.json({}, { status: 404 });
  });
}

afterEach(async () => {
  vi.useRealTimers();
  vi.restoreAllMocks();
  await resetMailFileImport();
});

const createAPIClient = (fetchFn: typeof fetch) => createCaptureClient(async (input, init) => {
  const request = input instanceof Request ? input : new Request(input, init);
  if (new URL(request.url).pathname.endsWith('/carddav/connections')) return Response.json({ connections: [] });
  return fetchFn(input, init);
}, []);
const NOT_OBSERVED = "The sync was requested, but it hasn't started yet.";

describe('SourcesWorkspace', () => {
  it('hides retired sources but keeps imports and history-only sources', async () => {
    const fetchFn = api([
      source({ id: 1, display_name: 'Old bridge', retired: true, sync_unavailable_reason: 'source_not_schedulable' }),
      source({ id: 2, display_name: 'Import', source_type: 'mbox', sync_unavailable_reason: 'source_not_schedulable' }),
      source({ id: 3, display_name: 'History', source_type: 'beeper', sync_unavailable_reason: 'history_only' }),
    ]);
    render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
    await screen.findByRole('button', { name: 'Details for Import' });
    screen.getByRole('button', { name: 'Details for History' });
    expect(screen.queryByRole('button', { name: 'Details for Old bridge' })).toBeNull();
  });

  describe('mail file import', () => {
    async function startImport(path = '/mail/a.mbox') {
      await fireEvent.input(await screen.findByLabelText('File location'), { target: { value: path } });
      await fireEvent.input(screen.getByLabelText('Email address'), { target: { value: 'reader@example.com' } });
      await fireEvent.click(screen.getByRole('button', { name: 'Import' }));
    }

    it('keeps a failed first import and its way back after the new source replaces the first-run page', async () => {
      let imported = false;
      const fetchFn = api([], (url) => {
        if (url.pathname === '/api/v1/sources/status') return Response.json({ sources: imported ? [source({ source_type: 'mbox' })] : [] });
        if (url.pathname === '/api/v1/cli/run') {
          imported = true;
          return new Response('{"type":"stdout","data":"Import complete (with errors).\\nResult: added=3 with_errors=true file=a.mbox\\n  Added:          3 messages\\n"}\n{"type":"stderr","data":"Error: import completed with 1 error\\n"}\n{"type":"failed","error":"exit status 1"}\n');
        }
      });
      render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
      await startImport();
      await screen.findByRole('button', { name: 'Details for Archive' });
      screen.getByText('Added 3 new messages from “a.mbox”. The importer reported errors. See Details.');
      expect(screen.queryByText('exit status 1')).toBeNull();
      expect(screen.getByText(/Added: +3 messages[^]*Error: import completed with 1 error/).closest('details')?.open).toBe(false);
      expect(screen.queryByLabelText('File location')).toBeNull();
      await fireEvent.click(screen.getByRole('button', { name: 'Add source…' }));
      expect((await screen.findByLabelText('File location') as HTMLInputElement).value).toBe('/mail/a.mbox');
      expect((screen.getByLabelText('Email address') as HTMLInputElement).value).toBe('reader@example.com');
    });

    it.each([
      ['a.mbox', 'import completed with 2 errors'],
      ['a.pst', 'import completed with errors'],
    ])('shows the summary when importing %s completes with errors', async (file, error) => {
      const fetchFn = api([], (url) => {
        if (url.pathname === '/api/v1/cli/run') return new Response(`{"type":"stdout","data":"Import complete (with errors).\\nResult: added=3 with_errors=true file=${file}\\n"}\n{"type":"stderr","data":"Error: ${error}\\n"}\n{"type":"failed","error":"exit status 1"}\n`);
      });
      render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
      await startImport(`/mail/${file}`);
      const notice = await screen.findByRole('alert');
      within(notice).getByText(`Added 3 new messages from “${file}”. The importer reported errors. See Details.`);
    });

    it.each([
      { cause: 'walk folders: unreadable root folder', events: '{"type":"stderr","data":"Error: walk folders: unreadable root folder\\n"}\n{"type":"failed","error":"exit status 1"}\n' },
      { cause: 'signal: killed', events: '{"type":"error","error":"signal: killed"}\n' },
    ])('keeps the reason of another failure as the notice after a summary reporting errors: $cause', async ({ cause, events }) => {
      const fetchFn = api([], (url) => {
        if (url.pathname === '/api/v1/cli/run') return new Response(`{"type":"stdout","data":"Import failed.\\nResult: added=0 with_errors=true file=a.pst\\n"}\n${events}`);
      });
      render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
      await startImport('/mail/a.pst');
      await screen.findByText(cause);
      expect(screen.queryByText(/The importer reported errors/)).toBeNull();
    });

    it('keeps an import running when Sources closes and shows it on return', async () => {
      let signal: AbortSignal | undefined;
      const fetchFn = api([], (url, request) => {
        if (url.pathname === '/api/v1/cli/run') { signal = request.signal; return openImportStream(request).response; }
      });
      const view = render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
      await startImport();
      await waitFor(() => expect(signal).toBeDefined());
      view.unmount();
      expect(signal?.aborted).toBe(false);
      render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
      await screen.findByText('Importing a.mbox… a large file can take a while');
    });

    it('names the file without the quotes pasted around its path', async () => {
      const fetchFn = api([], (url, request) => {
        if (url.pathname === '/api/v1/cli/run') return openImportStream(request).response;
      });
      render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
      await startImport('"C:\\Users\\me\\Downloads\\export.mbox"');
      await screen.findByText('Importing export.mbox… a large file can take a while');
    });

    it('says plainly when the file is missing and keeps the cause under Details', async () => {
      const stderr = 'Error: file not found: "All mail.mbox": export file: stat /home/you/Downlods/All mail.mbox: no such file or directory\n';
      const fetchFn = api([], (url) => {
        if (url.pathname === '/api/v1/cli/run') return new Response(`${JSON.stringify({ type: 'stderr', data: stderr })}\n{"type":"failed"}\n`);
      });
      render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
      await startImport('/home/you/Downlods/All mail.mbox');
      await screen.findByText("Can't find All mail.mbox at that location. Check the path, or use Look in Downloads.");
      screen.getByText(stderr.trim());
    });

    it('waits for the importer to exit after Cancel', async () => {
      let signal: AbortSignal | undefined, runId = '';
      const cancelled: string[] = [];
      let finish!: (event: string) => void;
      const fetchFn = api([], (url, request) => {
        if (url.pathname === '/api/v1/cli/run') {
          signal = request.signal;
          const stream = openImportStream(request); finish = stream.finish;
          return request.clone().json().then(body => { runId = body.run_id; return stream.response; });
        }
        if (request.method === 'DELETE' && url.pathname.startsWith('/api/v1/cli/runs/')) {
          cancelled.push(decodeURIComponent(url.pathname.split('/').pop()!));
          return Response.json({ status: 'stopping' }, { status: 202 });
        }
      });
      render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
      await startImport();
      await fireEvent.click(await screen.findByRole('button', { name: 'Cancel' }));
      await screen.findByText('Stopping a.mbox…');
      // The action stays in place, disabled, so the notice keeps its height while stopping.
      expect((screen.getByRole('button', { name: 'Cancel' }) as HTMLButtonElement).disabled).toBe(true);
      await waitFor(() => expect(cancelled).toEqual([runId]));
      expect(signal?.aborted).toBe(false);
      expect(screen.queryByText('Stopped importing a.mbox. Import it again to resume.')).toBeNull();
      expect((screen.getByRole('button', { name: /^Import$/ }) as HTMLButtonElement).disabled).toBe(true);
      finish(`${JSON.stringify({ type: 'stdout', data: 'Import interrupted. Run again to resume.\nResult: added=1 with_errors=false file=a.mbox\nNot imported:\n  Skipped folder: Deleted Items\n' })}\n${JSON.stringify({ type: 'stderr', data: 'Skipped attachment warning\n' })}\n${JSON.stringify({ type: 'outcome', data: 'interrupted' })}\n${JSON.stringify({ type: 'error', error: 'interrupted' })}`);
      await screen.findByText('Stopped importing a.mbox. Import it again to resume.');
      await fireEvent.click(screen.getByText('Details'));
      expect(screen.getByText(/Skipped folder: Deleted Items/)).toBeDefined();
      expect(screen.getByText(/Skipped attachment warning/)).toBeDefined();
    });

    it('shows a failed stop request and lets the user retry', async () => {
      const fetchFn = api([], (url, request) => {
        if (url.pathname === '/api/v1/cli/run') return openImportStream(request).response;
        if (request.method === 'DELETE' && url.pathname.startsWith('/api/v1/cli/runs/')) throw new Error('Connection lost');
      });
      render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
      await startImport();
      await fireEvent.click(await screen.findByRole('button', { name: 'Cancel' }));
      await screen.findByText("Couldn't stop importing a.mbox. It's still running.");
      await fireEvent.click(screen.getByText('Details'));
      screen.getByText('Connection lost');
      expect(screen.queryByRole('button', { name: 'Cancel' })).toBeNull();
      expect((screen.getByRole('button', { name: 'Try again' }) as HTMLButtonElement).disabled).toBe(false);
    });

    it('says what the import added and keeps what the importer printed under Details until dismissed', async () => {
      const fetchFn = api([], (url) => {
        if (url.pathname === '/api/v1/cli/run') return new Response('{"type":"stdout","data":"Import complete.\\nResult: added=3 with_errors=false file=a.mbox\\n  Added:          3 messages\\n  Skipped:        2 messages\\n"}\n{"type":"stderr","data":"Skipped message 7: larger than 128 MiB\\n"}\n{"type":"complete"}\n');
      });
      render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
      await startImport();
      await screen.findByText('Added 3 new messages from “a.mbox”.');
      await fireEvent.click(screen.getByText('Details'));
      screen.getByText('Import complete.\nResult: added=3 with_errors=false file=a.mbox\n  Added:          3 messages\n  Skipped:        2 messages\n\nSkipped message 7: larger than 128 MiB', { normalizer: text => text });
      mailFileImport.path = '/mail/b.mbox';
      await tick();
      screen.getByText('Added 3 new messages from “a.mbox”.');
      await fireEvent.click(screen.getByRole('button', { name: 'Dismiss' }));
      expect(screen.queryByText('Added 3 new messages from “a.mbox”.')).toBeNull();
    });
  });

  it('refreshes source status after restarting the first schedule', async () => {
    let restarted = false;
    const fetchFn = api([source({ source_type: 'gmail', scheduled: false, can_sync: false, sync_unavailable_reason: 'sync_not_configured' })], (url, request) => {
      if (url.pathname === '/api/v1/sources/status' && request.method === 'GET') return Response.json({ sources: [source({ source_type: 'gmail', scheduled: restarted, can_sync: restarted, sync_unavailable_reason: restarted ? '' : 'sync_not_configured' })] });
      if (url.pathname === '/api/v1/sources/1/sync-settings' && request.method === 'GET') return Response.json({ enabled: true, schedule: '0 2 * * *', skip_spam_trash: false, pending_restart: !restarted }, { headers: { ETag: '"one"' } });
      if (url.pathname === '/api/v1/daemon/restart' && request.method === 'POST') { restarted = true; return new Response(null, { status: 202 }); }
      if (url.pathname === '/api/v1/settings' && request.method === 'GET') return Response.json({ instance_id: restarted ? 'after' : 'before' });
    });
    render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
    await fireEvent.click(await screen.findByRole('button', { name: 'Details for Archive' }));
    await fireEvent.click(await screen.findByRole('button', { name: 'Restart now' }));
    expect(await screen.findByRole('button', { name: 'Sync now Archive' }, { timeout: 5000 })).toBeDefined();
  });
  it('summarizes mail an import left out', async () => {
    const fetchFn = api([source({ source_type: 'mbox', can_sync: false, sync_unavailable_reason: 'source_not_schedulable', latest_sync: run('completed', 3, { item_errors: [{ source_message_id: 'm', phase: 'ingest', error_kind: 'mbox_read', error_message: 'bad header', created_at: '2026-07-19T10:01:00Z' }] }),
      unresolved: { total: 3, groups: [
        { cause: 'unreadable', count: 2, examples: ['mail.mbox, message 4'] }, { cause: 'other', count: 1, examples: [] }] } })]);
    render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
    expect(within(await screen.findByRole('row', { name: /Archive/ })).getByText('Partial')).toBeDefined();
    await fireEvent.click(screen.getByRole('button', { name: 'Details for Archive' }));
    const summary = await screen.findByRole('region', { name: '3 messages not imported' });
    const status = within(screen.getByRole('region', { name: 'Sync' })).getByText('Imported file — nothing to sync');
    expect(status.compareDocumentPosition(summary) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    const first = within(summary).getByText("Couldn't read 2 messages from the file. Import this file again to retry.");
    expect(within(first).getByText('mail.mbox, message 4')).toBeDefined();
    expect(within(summary).getByText("Couldn't import 1 message.")).toBeDefined();
    expect(screen.getByText('1 failed item listed')).toBeDefined();
  });
  it.each([
    { from: { from_imports: true }, retry: 'import the file again' },
    { from: { from_syncs: true }, retry: 'sync again' },
    { from: { from_imports: true, from_syncs: true }, retry: 'import the file again and sync again' },
  ])('advises a retry that matches where failures came from: $retry', async ({ from, retry }) => {
    const fetchFn = api([source({ source_type: 'gmail', can_sync: true, latest_sync: run('completed', 1),
      unresolved: { total: 2, ...from, groups: [{ cause: 'save', count: 1, examples: [] }, { cause: 'too_large', count: 1, examples: [] }] } })]);
    render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
    await fireEvent.click(await screen.findByRole('button', { name: 'Details for Archive' }));
    const summary = await screen.findByRole('region', { name: '2 messages not imported' });
    expect(within(summary).getByText(`Couldn't save 1 message. Check disk space and permissions, then ${retry}.`)).toBeDefined();
  });
  it('tells synced mail to import an oversized file again', async () => {
    const fetchFn = api([source({ source_type: 'imap', can_sync: true, latest_sync: run('completed', 1),
      unresolved: { total: 1, from_imports: true, groups: [{ cause: 'too_large', count: 1, examples: [] }] } })]);
    render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
    await fireEvent.click(await screen.findByRole('button', { name: 'Details for Archive' }));
    const summary = await screen.findByRole('region', { name: '1 message not imported' });
    expect(within(summary).getByText('1 message is over the size limit. To retry, import the file again.')).toBeDefined();
  });
  it('says attachment omissions leave messages not fully imported', async () => {
    const fetchFn = api([source({ source_type: 'pst', can_sync: false, sync_unavailable_reason: 'source_not_schedulable', latest_sync: run('completed', 3),
      unresolved: { total: 2, from_pst: true, groups: [{ cause: 'folders', count: 1, examples: ['a.pst › Archive'] }, { cause: 'attachments_too_large', count: 2, examples: ['a.pst › "Plans" in Sent Messages'] }] } })]);
    render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
    await fireEvent.click(await screen.findByRole('button', { name: 'Details for Archive' }));
    const summary = await screen.findByRole('region', { name: '2 messages not fully imported' });
    expect(within(summary).getByText("Left out attachments from 2 messages because they're over the size limit.")).toBeDefined();
    expect(within(summary).getByText("Couldn't read 1 folder.")).toBeDefined();
  });
  const pstSteps = 'To retry what the PST import left out, import the PST again with --no-resume and no --skip-folder.';
  const storageSteps = 'To save missing attachments and images, import again without --no-attachments.';
  const imageSteps = 'Turn on Archive remote images in Settings › Sources';
  const scheduledImap = { source_type: 'imap', can_sync: true, scheduled: true, sync_unavailable_reason: undefined };
  const unschedulablePst = { source_type: 'pst', can_sync: false, sync_unavailable_reason: 'source_not_schedulable' };
  type Advice = { pst?: boolean, files?: boolean, syncs?: boolean, storage?: boolean, images?: boolean };
  it.each([
    ['PST source, folders and oversized attachments', unschedulablePst, { pst: true, storage: true }, [['folders', 1], ['attachments_too_large', 2]]],
    ['scheduled IMAP-typed PST, folders only', scheduledImap, { pst: true }, [['folders', 1]]],
    ['scheduled IMAP-typed PST, oversized attachments only', scheduledImap, { pst: true, storage: true }, [['attachments_too_large', 1]]],
    ['scheduled IMAP-typed PST, unsaved message', scheduledImap, { pst: true }, [['save', 1]]],
    ['IMAP-typed PST and sync, oversized message and download', scheduledImap, { pst: true, syncs: true }, [['too_large', 1], ['download', 1]]],
    ['IMAP-typed PST and sync, missing attachments', scheduledImap, { pst: true, syncs: true, storage: true }, [['attachments', 1]]],
    ['PST and MBOX on a scheduled source', scheduledImap, { pst: true, files: true }, [['too_large', 2]]],
    ['PST and MBOX on a PST source', unschedulablePst, { pst: true, files: true }, [['folders', 1], ['too_large', 1]]],
    ['MBOX missing images with archiving off', scheduledImap, { files: true, storage: true, images: true }, [['attachments', 1]]],
    ['PST missing images with archiving off', unschedulablePst, { pst: true, storage: true, images: true }, [['too_large', 1]]],
  ] as [string, Record<string, unknown>, Advice, [string, number][]][])('gives each kind of omission its own retry advice: %s', async (_, kind, advice, causes) => {
    const fetchFn = api([source({ ...kind, latest_sync: run('completed', 3), unresolved: { total: 2, from_pst: advice.pst, from_imports: advice.files, from_syncs: advice.syncs,
      imports_need_attachments: advice.storage, remote_images_off: advice.images, groups: causes.map(([cause, count]) => ({ cause, count, examples: [] })) } })]);
    render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
    await fireEvent.click(await screen.findByRole('button', { name: 'Details for Archive' }));
    const text = (await screen.findByRole('region', { name: /imported/ })).textContent ?? '';
    expect(text.split(pstSteps).length - 1).toBe(advice.pst ? 1 : 0);
    expect(/import (this|the) file again/i.test(text)).toBe(Boolean(advice.files));
    expect(text.includes('sync again')).toBe(Boolean(advice.syncs));
    expect(text.split(storageSteps).length - 1).toBe(advice.storage ? 1 : 0);
    expect(text.includes(imageSteps)).toBe(Boolean(advice.images));
  });
  it('names folder-only omissions without a message count', async () => {
    const fetchFn = api([source({ source_type: 'pst', can_sync: false, sync_unavailable_reason: 'source_not_schedulable', latest_sync: run('completed', 1),
      unresolved: { total: 0, from_pst: true, groups: [{ cause: 'folders', count: 1, examples: ['a.pst › Archive'] }] } })]);
    render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
    await fireEvent.click(await screen.findByRole('button', { name: 'Details for Archive' }));
    expect(await screen.findByRole('region', { name: 'Not imported' })).toBeDefined();
  });
  it('says missing attachments leave messages not fully imported', async () => {
    const fetchFn = api([source({ source_type: 'imap', scheduled: false, sync_unavailable_reason: 'scheduler_unavailable', latest_sync: run('completed', 3), unresolved: { total: 3, attachments_dir: '/archive/attachments', remote_images_off: true, groups: [{ cause: 'attachments', count: 2, examples: [] }, { cause: 'download', count: 1, examples: [] }] } })]);
    render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
    await fireEvent.click(await screen.findByRole('button', { name: 'Details for Archive' }));
    const summary = await screen.findByRole('region', { name: '3 messages not fully imported' });
    expect(within(summary).getByText("Couldn't archive attachments or images from 2 messages. Check disk space and permissions for /archive/attachments. Turn on Archive remote images in Settings › Sources, then run the sync command below.")).toBeDefined();
    expect(within(summary).getByText("Couldn't download 1 message. To retry, run the sync command below.")).toBeDefined();
  });
  it('shows the remote images setting when another cause hides the image failure', async () => {
    const fetchFn = api([source({ source_type: 'mbox', can_sync: false, sync_unavailable_reason: 'source_not_schedulable', latest_sync: run('completed', 1),
      unresolved: { total: 1, remote_images_off: true, groups: [{ cause: 'too_large', count: 1, examples: [] }] } })]);
    render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
    await fireEvent.click(await screen.findByRole('button', { name: 'Details for Archive' }));
    const summary = await screen.findByRole('region', { name: '1 message not imported' });
    expect(within(summary).getByText('Turn on Archive remote images in Settings › Sources.')).toBeDefined();
  });
  it('keeps failure details beside the summary', async () => {
    const fetchFn = api([source({ source_type: 'gmail', latest_sync: run('completed', 1, { item_errors: [{ source_message_id: 'm', phase: 'fetch', error_kind: 'remote_image_error', error_message: 'image exceeds size limit', created_at: '2026-07-19T10:01:00Z' }] }),
      unresolved: { total: 1, groups: [{ cause: 'attachments', count: 1, examples: [] }] } })]);
    render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
    await fireEvent.click(await screen.findByRole('button', { name: 'Details for Archive' }));
    expect(await screen.findByRole('region', { name: '1 message not fully imported' })).toBeDefined();
    expect(screen.getByText('1 failed item listed')).toBeDefined();
  });

  it('says how many failed items are listed when the run has more errors', async () => {
    const itemErrors = Array.from({ length: 10 }, (_, index) => ({ source_message_id: `${index}.emlx`, phase: 'ingest', error_kind: 'emlx_file', error_message: `${index}.emlx: empty file`, created_at: '2026-07-19T10:01:00Z' }));
    const fetchFn = api([source({ source_type: 'apple-mail', can_sync: false, sync_unavailable_reason: 'source_not_schedulable', latest_sync: run('completed', 3, { errors_count: 11, item_errors: itemErrors }) })]);
    render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
    await fireEvent.click(await screen.findByRole('button', { name: 'Details for Archive' }));
    const runs = within(await screen.findByRole('region', { name: 'Runs' }));
    expect(runs.getByText(/11 errors/)).toBeDefined();
    expect(runs.getByText('10 failed items listed')).toBeDefined();
  });

  it('shows a Discord package skip cause and its recorded example', async () => {
    const path = 'Messages/c200000000000000001/messages.json';
    const examples = [`${path} · record 1: empty record`, `${path} · record 2: field /Attachments: JSON [ cannot decode as string: malformed record`, 'Messages/other/messages.json · record 1: missing id'];
    const fetchFn = api([source({ display_name: 'Discord archive', source_type: 'discord_package',
      latest_sync: run('completed', 4, { id: 9, skipped_count: 4 }), last_successful_sync: run('completed', 4, { id: 9, skipped_count: 4 }),
      unresolved: { total: 4, groups: [{ cause: 'discord_skipped_rows', count: 4, examples }] }
    })]);
    render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
    await fireEvent.click(await screen.findByRole('button', { name: 'Details for Discord archive' }));
    const summary = await screen.findByRole('region', { name: '4 messages not imported' });
    expect(within(summary).getByRole('heading', { name: '4 messages not imported' })).toBeDefined();
    expect(within(summary).getByText('Import this file again to retry.')).toBeDefined();
    expect(within(summary).getAllByText(path)).toHaveLength(1);
    expect(within(summary).getByText('record 1: empty record')).toBeDefined();
    expect(within(summary).getByText('record 2: malformed — Attachments field: expected text, got a list')).toBeDefined();
    expect(within(summary).getByText('Messages/other/messages.json')).toBeDefined();
    expect(within(screen.getByRole('dialog', { name: 'Discord archive' })).getAllByText('Partial')).toHaveLength(2);
    const runs = within(await screen.findByRole('region', { name: 'Runs' }));
    expect(runs.getByText('Partial')).toBeDefined();
    expect(runs.getByText('4 skipped').classList.contains('warning')).toBe(true);
    expect(runs.getByText('4 skipped').parentElement?.textContent).toBe('4 processed · 4 added · 4 skipped');
  });

  it('keeps a skipped Discord package run partial after a later failure', async () => {
    const fetchFn = api([source({ display_name: 'Discord archive', source_type: 'discord_package',
      latest_sync: run('failed', 5, { id: 10, skipped_count: 2 }),
      last_successful_sync: run('completed', 4, { id: 9, skipped_count: 1 })
    })]);
    render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
    await fireEvent.click(await screen.findByRole('button', { name: 'Details for Discord archive' }));
    const runs = within(await screen.findByRole('region', { name: 'Runs' }));
    expect(runs.getByText('Failed')).toBeDefined();
    expect(runs.getByText('Partial')).toBeDefined();
  });

  it('says how to resume a cancelled mail file import', async () => {
    const imported = (id: number, type: string, status: string, name: string) => source({
      id, source_type: type, identifier: `reader${id}@example.com`, display_name: name, latest_sync: run(status, 5)
    });
    render(SourcesWorkspace, { client: createAPIClient(api([
      imported(1, 'mbox', 'cancelled', 'Takeout'), imported(2, 'pst', 'cancelled', 'old.pst'),
      imported(3, 'gmail', 'cancelled', 'Mail'), imported(4, 'mbox', 'completed', 'Done'),
    ])) });
    await screen.findByRole('button', { name: 'Details for Takeout' });
    expect(screen.getAllByText(/^To resume,/).map(line => line.textContent)).toEqual([
      'To resume, import the cancelled file again with reader1@example.com.',
      'To resume, import the cancelled file again with reader2@example.com.',
    ]);
  });

  it('shows a scheduler handoff as queued without concealing a real failure', async () => {
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({ sources: [
      source({ display_name: 'Resuming archive', scheduled: true, scheduler_queued: true,
        can_sync: false, sync_unavailable_reason: 'sync_already_running', latest_sync: run('cancelled', 5) }),
      source({ id: 2, display_name: 'Broken archive', scheduled: true, scheduler_queued: true,
        can_sync: false, sync_unavailable_reason: 'sync_already_running',
        latest_sync: run('failed', 0, { errors_count: 1, error_message: 'Channel unavailable' }) })
    ] }));
    render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
    expect(await screen.findByText('Queued')).toBeDefined();
    expect(screen.getByText('Failed')).toBeDefined();
    expect(screen.getAllByText('Sync queued')).toHaveLength(2);
    expect(screen.queryByText('Sync in progress')).toBeNull();
    await fireEvent.click(screen.getByRole('button', { name: 'Details for Broken archive' }));
    expect(await screen.findByText('Channel unavailable')).toBeDefined();
  });

  it('shows a scheduled sync that queues after the page opens until it starts', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const queuedAt = '2026-10-01T15:04:00Z';
    let current = source({ scheduled: true });
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({ sources: [current] }));
    const rendered = render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
    await screen.findByText('Archive');
    expect(screen.queryByText('Queued since', { exact: false })).toBeNull();

    current = source({ scheduled: true, scheduler_queued: true, scheduler_queued_at: queuedAt,
      can_sync: false, sync_unavailable_reason: 'sync_already_running' });
    await vi.advanceTimersByTimeAsync(30_000);
    const queued = screen.getByText('Queued since', { exact: false });
    expect(queued.querySelector('time')?.getAttribute('datetime')).toBe(queuedAt);

    current = source({ scheduled: true, can_sync: false, sync_unavailable_reason: 'sync_already_running',
      active_sync: run('running', 7) });
    await vi.advanceTimersByTimeAsync(8_000);
    expect(screen.getByText('7 processed')).toBeDefined();
    expect(screen.queryByText('Queued since', { exact: false })).toBeNull();
    rendered.unmount();
  });

  it.each(['after accepted sync', 'manual refresh'])('recovers a status-load failure in the open source panel: %s', async action => {
    let statusReads = 0;
    const fetchFn = api([source()], (url, request) => {
      if (request.method === 'POST' && url.pathname === '/api/v1/sync/archive%40example.com') {
        return Response.json({ status: 'accepted', message: 'started' }, { status: 202 });
      }
      if (url.pathname.endsWith('/sources/status') && ++statusReads === 2) {
        return Response.json({ message: 'Source status unavailable' }, { status: 500 });
      }
    });
    const rendered = render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
    await fireEvent.click(await screen.findByRole('button', { name: 'Details for Archive' }));
    const panel = screen.getByRole('dialog', { name: 'Archive' });

    if (action === 'after accepted sync') {
      await fireEvent.click(within(panel).getByRole('button', { name: /^Sync now$/ }));
    } else {
      rendered.component.refresh();
    }

    const alert = await within(panel).findByRole('alert');
    expect(within(alert).getByText("Couldn't load your sources.")).toBeDefined();
    const details = within(alert).getByText('Details').closest('details')!;
    expect(details.textContent).toContain('Source status unavailable');
    await fireEvent.click(within(alert).getByRole('button', { name: 'Retry' }));
    await waitFor(() => expect(statusReads).toBe(3));
    await waitFor(() => expect(within(panel).queryByText('Source status unavailable')).toBeNull());
    expect(screen.getByRole('dialog', { name: 'Archive' })).toBe(panel);
  });

  it('shows a readable type and a muted reason with the raw code in its tooltip', async () => {
    const fetchFn = api([source({ id: 1, identifier: 'import@example.com', display_name: 'Imported', can_sync: false, sync_unavailable_reason: 'source_not_schedulable', source_type: 'mbox' })]);
    render(SourcesWorkspace, { client: createAPIClient(fetchFn) });

    expect(await screen.findByText('Mbox import')).toBeDefined();
    await fireEvent.click(screen.getByRole('button', { name: 'Details for Imported' }));
    expect(await screen.findByText('Mbox import · import@example.com')).toBeDefined();
    expect(within(screen.getByRole('region', { name: 'Sync' })).getByText('Imported file — nothing to sync')).toBeDefined();
    await fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    expect(screen.getByText('Imported file — nothing to sync').getAttribute('title')).toBe('source_not_schedulable');
    expect(screen.queryByText('source_not_schedulable')).toBeNull();
    expect(screen.getByRole('columnheader', { name: 'Status' })).toBeDefined();
  });

  it('shows status and only exposes Sync now from server capability truth', async () => {
    const fetchFn = api([
      source({ source_type: 'imap' }),
      source({ id: 2, source_type: 'teams', identifier: 'readonly@example.com', display_name: null,
        scheduled: false })
    ]);
    render(SourcesWorkspace, { client: createAPIClient(fetchFn) });

    expect(await screen.findByRole('table', { name: 'Sources' })).toBeDefined();
    expect(screen.getByText('Archive')).toBeDefined();
    expect(screen.getByRole('columnheader', { name: 'Last good sync' })).toBeDefined();
    expect(screen.getByRole('button', { name: 'Sync now Archive' })).toBeDefined();
    expect(screen.queryByRole('button', { name: 'Sync now readonly@example.com' })).toBeNull();
    expect(screen.getByText('Sync not set up')).toBeDefined();
    await fireEvent.click(screen.getByRole('button', { name: 'Details for Archive' }));
    expect(await screen.findByRole('switch', { name: 'Sync on a schedule' })).toBeDefined();
    await fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    await fireEvent.click(screen.getByRole('button', { name: 'Details for readonly@example.com' }));
    expect(screen.getByText('Not scheduled')).toBeDefined();
    expect(within(screen.getByRole('table', { name: 'Sources' })).getAllByText('Never synced')).toHaveLength(2);
  });

  it('shows an inline command when IMAP sync is unavailable', async () => {
    render(SourcesWorkspace, { client: createAPIClient(api([source({ source_type: 'imap', last_successful_sync: run('completed', 1), scheduled: false, sync_unavailable_reason: 'scheduler_unavailable' })])) });
    await fireEvent.click(await screen.findByRole('button', { name: 'Details for Archive' }));
    const sync = screen.getByRole('region', { name: 'Sync' });
    const command = 'msgvault sync --source-id 1';
    expect(within(sync).getByText(command).tagName).toBe('CODE');
    expect(within(sync).getByText(command).parentElement?.classList.contains('muted')).toBe(false);
    expect(within(sync).queryByRole('button', { name: /copy/i })).toBeNull();
  });

  it.each([
    { display_name: null, title: 'import@example.com', subtitle: 'Mbox import' },
    { display_name: '', title: 'import@example.com', subtitle: 'Mbox import' },
    { display_name: 'import@example.com', title: 'import@example.com', subtitle: 'Mbox import' },
    { display_name: 'Imported', title: 'Imported', subtitle: 'Mbox import · import@example.com' },
  ])('shows a distinct source subtitle for display name "$display_name"', async ({ display_name, title, subtitle }) => {
    render(SourcesWorkspace, { client: createAPIClient(api([source({
      source_type: 'mbox', identifier: 'import@example.com', display_name,
      can_sync: false, scheduled: false, sync_unavailable_reason: 'source_not_schedulable'
    })])) });

    await fireEvent.click(await screen.findByRole('button', { name: `Details for ${title}` }));
    const panel = screen.getByRole('dialog', { name: title });
    expect(within(panel).getByRole('heading', { name: title })).toBeDefined();
    expect(within(panel).getByText(subtitle, { exact: true })).toBeDefined();
    expect(within(panel).getAllByText(title, { exact: true })).toHaveLength(1);
  });

  it.each([
    ['meeting_import', 'local-meetings', 'Local Meetings', 'Meeting import'],
    ['message_import', 'feeds', 'Feeds', 'Message import']
  ])('presents %s sources as on-demand API sources', async (sourceType, identifier, title, label) => {
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({ sources: [source({
      source_type: sourceType,
      identifier,
      display_name: title,
      can_sync: false,
      scheduled: false,
      sync_unavailable_reason: 'source_not_schedulable'
    })] }));
    render(SourcesWorkspace, { client: createAPIClient(fetchFn) });

    expect(await screen.findByText('On demand')).toBeDefined();
    await fireEvent.click(screen.getByRole('button', { name: `Details for ${title}` }));
    const panel = screen.getByRole('dialog', { name: title });
    expect(within(within(panel).getByRole('region', { name: 'Schedule' })).getByText('On demand')).toBeDefined();
    expect(within(panel).getAllByText('On demand')).toHaveLength(1);
    expect(within(panel).queryByRole('region', { name: 'Sync' })).toBeNull();
    expect(screen.getByText(`${label} · ${identifier}`)).toBeDefined();
    expect(screen.queryByText('Not scheduled')).toBeNull();
    expect(screen.queryByText('source_not_schedulable')).toBeNull();
    expect(screen.queryByRole('button', { name: `Sync now ${title}` })).toBeNull();
  });

  it('names Slackdump and Discord skips in run summaries', async () => {
    const fetchFn = api([source({
      source_type: 'slackdump',
      latest_sync: run('failed', 4, { skipped_count: 1, errors_count: 1 }),
      last_successful_sync: run('completed', 4, { id: 8, skipped_count: 2 })
    }), source({ id: 2, display_name: 'Mail', source_type: 'imap',
      latest_sync: run('failed', 4, { skipped_count: 1 })
    }), source({ id: 3, display_name: 'Discord archive', source_type: 'discord_package',
      latest_sync: run('completed', 5, { skipped_count: 4 })
    })]);
    render(SourcesWorkspace, { client: createAPIClient(fetchFn) });

    await fireEvent.click(await screen.findByRole('button', { name: 'Details for Archive' }));
    const panel = screen.getByRole('dialog', { name: 'Archive' });
    expect(within(panel).getByText('4 processed · 4 added · 1 conversation without a folder · 1 error')).toBeDefined();
    expect(within(panel).getByText('4 processed · 4 added · 2 conversations without a folder')).toBeDefined();
    await fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    await fireEvent.click(screen.getByRole('button', { name: 'Details for Mail' }));
    const mailPanel = screen.getByRole('dialog', { name: 'Mail' });
    expect(within(mailPanel).getByText('4 processed · 4 added')).toBeDefined();
    await fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    await fireEvent.click(screen.getByRole('button', { name: 'Details for Discord archive' }));
    const discordPanel = screen.getByRole('dialog', { name: 'Discord archive' });
    expect(within(discordPanel).getByText(/4 skipped/)).toBeDefined();
  });

  it('shows authoritative schedule, fresh result, and bounded item error details', async () => {
    const latest = run('completed', 10, {
      completed_at: '2026-07-19T11:30:00Z', errors_count: 1,
      item_errors: [{
        source_message_id: 'm-1', phase: 'ingest', error_kind: 'mime_error',
        error_message: 'Malformed MIME header', created_at: '2026-07-19T11:30:00Z'
      }]
    });
    const fetchFn = api([source({
      source_type: 'teams', scheduled: true, schedule: '0 */6 * * *', next_sync_at: '2026-07-19T18:00:00Z', latest_sync: latest,
      last_successful_sync: run('completed', 4, { id: 8, started_at: '2026-07-18T08:00:00Z', completed_at: '2026-07-18T08:15:00Z' })
    })]);
    vi.setSystemTime(new Date('2026-07-19T12:00:00Z'));
    render(SourcesWorkspace, { client: createAPIClient(fetchFn) });

    await fireEvent.click(await screen.findByRole('button', { name: 'Details for Archive' }));
    const summary = await screen.findByText('At :00 past every 6th hour');
    expect(summary.getAttribute('title')).toBe('0 */6 * * *');
    expect(screen.queryByText('0 */6 * * *')).toBeNull();
    const row = screen.getByRole('row', { name: /Archive/ });
    expect(within(row).getByText('Partial')).toBeDefined();
    expect(within(row).getByText(formatDateTime('2026-07-19T18:00:00Z')).closest('span')!.textContent).toBe(`Next sync ${formatDateTime('2026-07-19T18:00:00Z')}`);
    expect(within(screen.getByRole('region', { name: 'Schedule' })).getByTitle(formatDateTime('2026-07-19T18:00:00Z', 'long'))).toBeDefined();
    expect(screen.getByText('10 processed · 10 added · 1 error')).toBeDefined();
    expect(screen.queryByTitle(/T\d\d:\d\d:\d\dZ$/)).toBeNull();
    expect(screen.queryByText('This result may be out of date.')).toBeNull();
    const runs = within(screen.getByRole('region', { name: 'Runs' }));
    const latestRow = runs.getByText('10 processed · 10 added · 1 error').closest('li')!;
    const previousRow = runs.getByText('4 processed · 4 added').closest('li')!;
    expect(within(latestRow).getByText('1 failed item listed')).toBeDefined();
    await fireEvent.click(within(latestRow).getByText('1 failed item listed'));
    expect(within(latestRow).getByText('Malformed MIME header')).toBeDefined();
    expect(within(previousRow).queryByText('1 failed item listed')).toBeNull();
  });

  it('explains a failed Discord channel without repeating the count or the backend error', async () => {
    const latest = run('completed', 2, {
      errors_count: 2,
      item_errors: [{
        source_message_id: '301', phase: 'fetch', error_kind: 'discord_fetch_error',
        error_message: 'Discord channel announcements (301): page backward before 100: discord channel messages: HTTP 400 (Discord code 50035)',
        created_at: '2026-07-19T10:01:00Z'
      }, {
        source_message_id: '302', phase: 'fetch', error_kind: 'discord_fetch_error',
        error_message: 'Discord channel general (302): discord public archived threads: HTTP 503',
        created_at: '2026-07-19T10:02:00Z'
      }]
    });
    render(SourcesWorkspace, { client: createAPIClient(api([source({ source_type: 'discord', latest_sync: latest })])) });
    await fireEvent.click(await screen.findByRole('button', { name: 'Details for Archive' }));
    const row = within(screen.getByRole('region', { name: 'Runs' })).getByText('2 processed · 2 added').closest('li')!;
    expect(within(row).getAllByText(/2 channels failed/)).toHaveLength(1);
    await fireEvent.click(within(row).getByText('2 channels failed'));
    expect(within(row).getByText('Discord channel announcements (ID 301)').tagName).toBe('STRONG');
    expect(within(row).getByText(/Some of its content couldn't be fetched this sync\. The next sync will try again\. Discord error code 50035\./)).toBeDefined();
    expect(within(row).getByText('Discord channel general (ID 302)').tagName).toBe('STRONG');
    expect(within(row).getByText(/Discord returned HTTP 503\./)).toBeDefined();
    expect(within(row).queryByText(/discord channel messages/)).toBeNull();
  });

  it('shows the last successful sync with a readable full date in its tooltip', async () => {
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({ sources: [source({
      last_successful_sync: run('completed', 4, { completed_at: '2026-07-18T08:15:00Z' })
    })] }));
    render(SourcesWorkspace, { client: createAPIClient(fetchFn) });

    const timestamp = await screen.findByTitle(formatDateTime('2026-07-18T08:15:00Z', 'long'));
    expect(timestamp.textContent).toBe(formatDateTime('2026-07-18T08:15:00Z'));
    expect(screen.queryByTitle('2026-07-18T08:15:00Z')).toBeNull();
  });

  it('names a terminal result older than the documented threshold as stale', async () => {
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({ sources: [source({
      latest_sync: run('completed', 10, { completed_at: '2026-07-17T11:00:00Z' })
    })] }));
    vi.setSystemTime(new Date('2026-07-19T12:00:00Z'));
    render(SourcesWorkspace, { client: createAPIClient(fetchFn) });

    expect(await screen.findByText('This result may be out of date.')).toBeDefined();
  });

  it('disables the other source panel while a start is pending and posts its next enabled click', async () => {
    let finish!: (response: Response) => void;
    const posts: string[] = [];
    const fetchFn = api([
      source(), source({ id: 2, display_name: 'Other', identifier: 'other@example.com' })
    ], (url, request) => {
      if (request.method !== 'POST') return;
      posts.push(url.pathname);
      if (posts.length === 1) return new Promise<Response>(resolve => { finish = resolve; });
      return Response.json({ message: 'Other sync rejected' }, { status: 500 });
    });
    const view = render(SourcesWorkspace, { client: createCaptureClient(fetchFn, []) });
    try {
      await fireEvent.click(await screen.findByRole('button', { name: 'Sync now Archive' }));
      await waitFor(() => expect(posts).toEqual(['/api/v1/sync/archive%40example.com']));
      await fireEvent.click(screen.getByRole('button', { name: 'Details for Other' }));
      const panel = screen.getByRole('dialog', { name: 'Other' });
      const button = within(panel).getByRole('button', { name: /^Sync now$/ });
      expect((button as HTMLButtonElement).disabled).toBe(true);
      finish(Response.json({ message: 'Archive sync rejected' }, { status: 500 }));
      await waitFor(() => expect((button as HTMLButtonElement).disabled).toBe(false));
      await fireEvent.click(button);
      expect(await within(panel).findByText('Other sync rejected')).toBeDefined();
      expect(within(panel).getByText("Couldn't start the sync.")).toBeDefined();
      expect(posts).toEqual(['/api/v1/sync/archive%40example.com', '/api/v1/sync/other%40example.com']);
    } finally { view.unmount(); }
  });

  it('keeps the sync notice until the archive upgrade ends, even if a newer run appears', async () => {
    const events: unknown[] = [];
    const notice = 'msgvault is still upgrading your archive. Try syncing again when it finishes.';
    let pending = true;
    let latest = run('failed', 0);
    const fetchFn = api([], (url, request) => {
      if (request.method === 'POST') return Response.json({ error: 'operation_in_progress', message: 'archive upgrade has been running for 12s' }, { status: 503 });
      if (url.pathname.endsWith('/sources/status')) return Response.json({ sources: [source({ latest_sync: latest })] }, {
        headers: pending ? { 'X-Msgvault-Archive-Upgrade': 'pending' } : {}
      });
    });
    render(SourcesWorkspace, { client: createCaptureClient(fetchFn, events) });
    await screen.findByText('Failed');
    await fireEvent.click(screen.getByRole('button', { name: 'Sync now Archive' }));
    await screen.findByText(notice);
    expect(screen.queryByText("Couldn't start the sync.")).toBeNull();
    expect(screen.getByRole('button', { name: 'Sync now Archive' }).textContent).toContain('Sync now');
    expect(events).toEqual([]);

    latest = run('completed', 3, { id: 10 });
    await fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
    await waitFor(() => expect(screen.queryByText('Failed')).toBeNull());
    expect(screen.getByText(notice)).toBeDefined();

    pending = false;
    await fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
    await waitFor(() => expect(screen.queryByText(notice)).toBeNull());
  });

  it('clears the sync notice by itself once the archive upgrade ends on an unscheduled source', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const notice = 'msgvault is still upgrading your archive. Try syncing again when it finishes.';
    let pending = true;
    const fetchFn = api([], (url, request) => {
      if (request.method === 'POST') return Response.json({ error: 'operation_in_progress', message: 'archive upgrade has been running for 12s' }, { status: 503 });
      if (url.pathname.endsWith('/sources/status')) return Response.json({ sources: [{ ...source(), scheduled: false }] }, {
        headers: pending ? { 'X-Msgvault-Archive-Upgrade': 'pending' } : {}
      });
    });
    const view = render(SourcesWorkspace, { client: createCaptureClient(fetchFn, []) });
    await fireEvent.click(await screen.findByRole('button', { name: 'Sync now Archive' }));
    await screen.findByText(notice);
    pending = false;
    await vi.advanceTimersByTimeAsync(30_000);
    await waitFor(() => expect(screen.queryByText(notice)).toBeNull());
    view.unmount();
  });

  it('keeps the empty page in place while it re-reads status', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let reads = 0;
    const fetchFn = api([], url => {
      if (!url.pathname.endsWith('/sources/status')) return undefined;
      reads += 1;
      return Response.json({ sources: [] });
    });
    const view = render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
    await waitFor(() => expect(view.container.querySelector('main')?.textContent).not.toContain('Loading…'));
    await vi.advanceTimersByTimeAsync(0);
    const chooser = view.container.querySelector('main')!.lastElementChild;
    await vi.advanceTimersByTimeAsync(30_000);
    expect(reads).toBe(2);
    expect(view.container.querySelector('main')!.lastElementChild).toBe(chooser);
    view.unmount();
  });

  it('shows the sync error and Retry when the archive upgrade failed', async () => {
    const message = 'archive upgrade failed and is retrying every minute; writes stay paused until it succeeds. Check the daemon log.';
    const fetchFn = api([], (url, request) => {
      if (request.method === 'POST') return Response.json({ error: 'operation_in_progress', message }, { status: 503 });
      if (url.pathname.endsWith('/sources/status')) return Response.json({ sources: [source()] }, { headers: { 'X-Msgvault-Archive-Upgrade': 'pending' } });
    });
    render(SourcesWorkspace, { client: createCaptureClient(fetchFn, []) });
    await fireEvent.click(await screen.findByRole('button', { name: 'Sync now Archive' }));
    const alert = await screen.findByRole('alert');
    within(alert).getByText("Couldn't start the sync.");
    expect(within(alert).getByText(message).closest('details')?.open).toBe(false);
    expect(screen.getByRole('button', { name: 'Retry sync Archive' }).textContent).toContain('Retry');
  });

  it('reports each rejected click despite an unchanged stored run, and drops Retry once a newer run appears', async () => {
    const events: unknown[] = [];
    let latest = run('failed', 0);
    const fetchFn = api([], (url, request) => {
      if (request.method === 'POST') return Response.json({ message: 'Credentials unavailable' }, { status: 500 });
      if (url.pathname.endsWith('/sources/status')) return Response.json({ sources: [source({ latest_sync: latest })] });
    });
    render(SourcesWorkspace, { client: createCaptureClient(fetchFn, events) });
    await screen.findByText('Failed');
    expect(events).toEqual([]);
    for (const [count, name] of [[1, 'Sync now Archive'], [2, 'Retry sync Archive']] as const) {
      await fireEvent.click(screen.getByRole('button', { name }));
      await screen.findByText('Credentials unavailable');
      await waitFor(() => expect(events).toHaveLength(count));
    }
    await fireEvent.click(screen.getByRole('button', { name: 'Details for Archive' }));
    expect(within(screen.getByRole('dialog', { name: 'Archive' })).getByRole('button', { name: /^Retry sync$/ })).toBeDefined();
    expect(events).toEqual(Array(2).fill({ event: 'error_shown', properties: { surface: 'web', kind: 'sync' } }));
    await fireEvent.click(screen.getByRole('button', { name: 'Details for Archive' }));
    latest = run('succeeded', 3, { id: 10 });
    await fireEvent.click(await screen.findByRole('button', { name: 'Refresh' }));
    expect(await screen.findByRole('button', { name: 'Sync now Archive' })).toBeDefined();
    expect(screen.queryByText('Credentials unavailable')).toBeNull();
  });

  it('shows panel failure repair and queued or executing sync controls', async () => {
    const fetchFn = api([
      source({ identifier: 'archive@example.com', display_name: 'Alex', can_sync: false, scheduled: false,
        sync_unavailable_reason: 'sync_not_configured',
        latest_sync: run('failed', 0, {
          error_message: 'oauth2: token expired and refresh token is invalid (invalid_grant)' }) }),
      source({ id: 2, display_name: 'Waiting', identifier: 'waiting@example.com', can_sync: false, scheduler_queued: true, sync_unavailable_reason: 'sync_already_running', latest_sync: run('completed', 5) }), source({ id: 3, display_name: 'Executing', identifier: 'executing@example.com', scheduler_queued: true, scheduler_started_at: '2026-07-19T10:00:00Z', active_sync: null, latest_sync: run('completed', 5) }),
    ]);
    render(SourcesWorkspace, { client: createCaptureClient(fetchFn, []) });

    await fireEvent.click(await screen.findByRole('button', { name: 'Details for Alex' }));
    expect(await screen.findByText('oauth2: token expired and refresh token is invalid (invalid_grant)')).toBeDefined();
    const syncSection = screen.getByRole('region', { name: 'Sync' });
    expect(within(syncSection).getByText('msgvault sync-full --source-id 1').tagName).toBe('CODE');
    expect(within(syncSection).queryByRole('button', { name: /^Copy / })).toBeNull();

    await fireEvent.click(screen.getByRole('button', { name: 'Details for Alex' }));
    await waitFor(() => expect(screen.queryByText(/invalid_grant/)).toBeNull());
    const queued = screen.getByRole('row', { name: /Waiting/ });
    expect(within(queued).getByText('Sync queued')).toBeDefined();
    const executing = screen.getByRole('row', { name: /Executing/ });
    expect(within(executing).getByText('Syncing…')).toBeDefined();
  });

  it('shows shared attachment rules and opens the existing Sources settings editor', async () => {
    const onOpenSettings = vi.fn();
    const settings = [{ key: 'beeper.media', kind: 'boolean', value: { boolean: true } }, { key: 'beeper.max_media_mb', kind: 'integer', value: { integer: 0 }, validation: { off: { value: '0', label: 'Beeper default of 250 MiB' } } }];
    const fetchFn = api([source({ source_type: 'beeper', identifier: 'beeper', display_name: 'Beeper', scheduled: true, schedule: '0 3 * * *', next_sync_at: '2026-07-19T11:00:00Z' })], url => url.pathname.endsWith('/settings') ? Response.json({ settings }) : undefined);
    render(SourcesWorkspace, { client: createCaptureClient(fetchFn, []), onOpenSettings });
    await fireEvent.click(await screen.findByRole('button', { name: 'Details for Beeper' }));
    await screen.findByText('Beeper default of 250 MiB');
    expect(screen.getByText('Defaults for Beeper accounts. Account settings can override these values.')).toBeDefined();
    expect(screen.getByText('On')).toBeDefined();
    await fireEvent.click(screen.getByRole('button', { name: 'Edit in Settings › Sources' }));
    expect(onOpenSettings).toHaveBeenCalledExactlyOnceWith('sources');
  });

  it('says Telegram attachment rules apply to every account', async () => {
    const settings = [{ key: 'telegram.media', kind: 'boolean', value: { boolean: false } }, { key: 'telegram.max_media_mb', kind: 'integer', value: { integer: 8 } }];
    const fetchFn = api([source({ source_type: 'telegram_sync', identifier: '1001', display_name: 'Ada' })], url => url.pathname.endsWith('/settings') ? Response.json({ settings }) : undefined);
    render(SourcesWorkspace, { client: createCaptureClient(fetchFn, []) });
    await fireEvent.click(await screen.findByRole('button', { name: 'Details for Ada' }));
    await screen.findByText('Off');
    expect(screen.getByText(/^Rules for all .+ accounts\.$/)).toBeDefined();
    expect(screen.queryByText(/can override/)).toBeNull();
  });

  it('turns Sync now into Retry sync after a contacts sync fails', async () => {
    let posts = 0;
    const fetch = api([], (_url, request) => {
      if (request.method !== 'POST') return;
      posts += 1;
      return Response.json({ message: 'rejected' }, { status: 400 });
    }, [contact]);
    const view = render(SourcesWorkspace, { client: createCaptureClient(fetch, []) });
    const syncNow = await screen.findByRole('button', { name: 'Sync now user-a' });
    await waitFor(() => expect((syncNow as HTMLButtonElement).disabled).toBe(false));
    await fireEvent.click(syncNow);
    await fireEvent.click(await screen.findByRole('button', { name: 'Retry sync user-a' }));
    await waitFor(() => expect(posts).toBe(2));
    await fireEvent.click(screen.getByRole('button', { name: 'Details for user-a' }));
    expect(within(screen.getByRole('dialog')).getByRole('button', { name: 'Retry sync' })).toBeDefined();
    view.unmount();
  });

  it('keeps contacts usable when mail status fails', async () => {
    const fetch = api([], url => url.pathname.endsWith('/sources/status') ? Response.json({ message: 'Mail status unavailable' }, { status: 500 }) : undefined, [contact]);
    const view = render(SourcesWorkspace, { client: createCaptureClient(fetch, []) });
    expect(await screen.findByRole('button', { name: 'Details for user-a' })).toBeDefined();
    await waitFor(() => expect((screen.getByRole('button', { name: 'Sync now user-a' }) as HTMLButtonElement).disabled).toBe(false));
    expect(screen.getByRole('alert').textContent).toContain('Mail status unavailable');
    view.unmount();
  });

  it('uses Connections for idle contacts without reading statuses or address books', async () => {
    const fetch = api([source()], () => undefined, [contact]);
    const view = render(SourcesWorkspace, { client: createCaptureClient(fetch, []) });
    expect(await screen.findByRole('button', { name: 'Details for user-a' })).toBeDefined();
    const table = screen.getByRole('table', { name: 'Sources' });
    expect(within(table).getByRole('rowheader', { name: 'Contacts' })).toBeDefined();
    expect(within(table).getAllByText('Contacts', { exact: true })).toHaveLength(1);
    expect(screen.queryByText('No sources yet')).toBeNull();
    expect((screen.getByRole('button', { name: 'Sync now Archive' }) as HTMLButtonElement).disabled).toBe(false);
    expect((screen.getByRole('button', { name: 'Sync now user-a' }) as HTMLButtonElement).disabled).toBe(false);
    expect(fetch.mock.calls.map(([input]) => new URL((input as Request).url).pathname).sort()).toEqual(['/api/v1/carddav/connections', '/api/v1/sources/status']);
    view.unmount();
  });

  it('observes an initially idle scheduled contacts sync through completion while Sources stays open', async () => {
    vi.useFakeTimers();
    const scheduled = { ...contact, status: { ...contact.status, enabled: true, scheduled: true, schedule: '0 * * * *' } };
    let status: CardDAVStatusResponse = { ...scheduled.status };
    const fetch = api([], url => {
      if (url.pathname.endsWith('/carddav/status') && url.searchParams.get('connection') === 'default') return Response.json(status);
    }, [scheduled]);
    const view = render(SourcesWorkspace, { client: createCaptureClient(fetch, []) });
    try {
      await vi.advanceTimersByTimeAsync(0);
      const row = screen.getByRole('row', { name: /user-a/ });
      expect(within(row).getByText('Succeeded')).toBeDefined();

      const active: CardDAVRunResponse = { ...contact.status.latest, id: 2, state: 'running', trigger: 'scheduled',
        started_at: '2026-07-20T10:00:00Z', finished_at: undefined };
      status = { ...scheduled.status, active, scheduler_running: true };
      await vi.advanceTimersByTimeAsync(30_000);
      expect(within(row).getByText('Running')).toBeDefined();

      const latest: CardDAVRunResponse = { ...active, state: 'succeeded', finished_at: '2026-07-20T10:00:05Z', created: 7 };
      status = { ...scheduled.status, latest, latest_successful: latest };
      await vi.advanceTimersByTimeAsync(500);
      expect(within(row).getByText('Succeeded')).toBeDefined();
      expect(row.querySelector('time')?.getAttribute('datetime')).toBe('2026-07-20T10:00:05Z');
    } finally { view.unmount(); }
  });

  it.each(['before', 'during'])('keeps the newer contacts sync result in the row and panel after an older connections refresh resolves: refresh started %s sync', async refreshStarted => {
    vi.useFakeTimers();
    let finishRefresh!: (response: Response) => void;
    let finishSync!: (response: Response) => void;
    let connectionsReads = 0;
    const older = { ...contact, status: { ...contact.status, latest: { ...contact.status.latest,
      state: 'failed', error_code: 'upstream_failed', error_message: 'Previous sync failed.' } } };
    const latest = { ...contact.status.latest, id: 2, created: 7,
      started_at: '2026-07-20T10:00:00Z', finished_at: '2026-07-20T10:00:05Z' };
    const fetch = api([], (url, request) => {
      if (url.pathname.endsWith('/carddav/connections') && ++connectionsReads === 2) {
        return new Promise<Response>(resolve => { finishRefresh = resolve; });
      }
      if (url.pathname.endsWith('/carddav/sync') && request.method === 'POST') {
        return new Promise<Response>(resolve => { finishSync = resolve; });
      }
      if (url.pathname.endsWith('/carddav/status')) return Response.json({ ...contact.status, latest, latest_successful: latest });
    }, [older]);
    const view = render(SourcesWorkspace, { client: createCaptureClient(fetch, []) });
    try {
      await vi.advanceTimersByTimeAsync(0);
      await fireEvent.click(screen.getByRole('button', { name: 'Details for user-a' }));
      const row = screen.getByRole('row', { name: /user-a/ });
      const panel = screen.getByRole('dialog', { name: 'user-a' });
      expect(within(panel).getByText('Previous sync failed.')).toBeDefined();

      if (refreshStarted === 'during') {
        await fireEvent.click(within(row).getByRole('button', { name: 'Sync now user-a' }));
        await vi.advanceTimersByTimeAsync(0);
        expect(finishSync).toBeTypeOf('function');
      }
      view.component.refresh();
      await vi.advanceTimersByTimeAsync(0);
      expect(connectionsReads).toBe(2);

      if (refreshStarted === 'before') {
        await fireEvent.click(within(row).getByRole('button', { name: 'Sync now user-a' }));
        await vi.advanceTimersByTimeAsync(0);
      }
      finishSync(Response.json({ status: 'succeeded' }));
      await vi.advanceTimersByTimeAsync(0);
      expect(within(row).getByText('Succeeded')).toBeDefined();
      expect(within(panel).getByText(/7 new/)).toBeDefined();

      finishRefresh(Response.json({ connections: [older] }));
      await vi.advanceTimersByTimeAsync(0);
      expect(within(row).getByText('Succeeded')).toBeDefined();
      expect(within(row).getByTitle(formatDateTime('2026-07-20T10:00:05Z', 'long'))).toBeDefined();
      expect(within(panel).getByText('Succeeded')).toBeDefined();
      expect(within(panel).getByText(/Last good sync/).textContent).toContain(formatDateTime('2026-07-20T10:00:05Z'));
      expect(within(panel).getByText(/7 new/)).toBeDefined();
      expect(within(panel).queryByText('Previous sync failed.')).toBeNull();
    } finally { view.unmount(); }
  });

  it.each([
    ['idle', 'history'],
    ['scheduled', 'status'],
  ])('keeps the reconciled contacts result when an older %s Connections refresh resolves while %s is pending', async (schedule, pending) => {
    vi.useFakeTimers();
    let finishRefresh!: (response: Response) => void;
    let finishStatus!: (response: Response) => void;
    let finishHistory!: (response: Response) => void;
    let connectionsReads = 0;
    let syncStarted = false;
    const older = { ...contact, status: { ...contact.status, scheduled: schedule === 'scheduled', latest: { ...contact.status.latest,
      state: 'failed', error_code: 'upstream_failed', error_message: 'Previous sync failed.' } } };
    const latest = { ...contact.status.latest, id: 2, created: 7,
      started_at: '2026-07-20T10:00:00Z', finished_at: '2026-07-20T10:00:05Z' };
    const current = { ...older.status, latest, latest_successful: latest };
    let reconciliationStatus: Request | undefined;
    const fetch = api([], (url, request) => {
      if (url.pathname.endsWith('/carddav/connections') && ++connectionsReads === 2) {
        return new Promise<Response>(resolve => { finishRefresh = resolve; });
      }
      if (url.pathname.endsWith('/carddav/sync') && request.method === 'POST') {
        syncStarted = true;
        return Response.json({ status: 'succeeded' });
      }
      if (url.pathname.endsWith('/carddav/status')) {
        if (!syncStarted) return Response.json(older.status);
        if (reconciliationStatus) return Response.json(current);
        reconciliationStatus = request;
        return new Promise<Response>(resolve => { finishStatus = resolve; });
      }
      if (url.pathname.endsWith('/carddav/runs')) {
        return new Promise<Response>(resolve => { finishHistory = resolve; });
      }
    }, [older]);
    const view = render(SourcesWorkspace, { client: createCaptureClient(fetch, []) });
    try {
      await vi.advanceTimersByTimeAsync(0);
      await fireEvent.click(screen.getByRole('button', { name: 'Details for user-a' }));
      const row = screen.getByRole('row', { name: /user-a/ });
      const panel = screen.getByRole('dialog', { name: 'user-a' });
      view.component.refresh();
      await vi.advanceTimersByTimeAsync(0);
      await fireEvent.click(within(row).getByRole('button', { name: 'Sync now user-a' }));
      await vi.advanceTimersByTimeAsync(0);
      expect(reconciliationStatus).toBeDefined();
      if (pending === 'history') {
        finishStatus(Response.json(current));
        await vi.advanceTimersByTimeAsync(0);
        expect(within(row).getByText('Succeeded')).toBeDefined();
      }

      finishRefresh(Response.json({ connections: [older] }));
      await vi.advanceTimersByTimeAsync(0);
      if (pending === 'status') finishStatus(Response.json(current));
      finishHistory(Response.json({ runs: [latest] }));
      await vi.advanceTimersByTimeAsync(0);

      expect(within(row).getByText('Succeeded')).toBeDefined();
      expect(row.querySelector('time')?.getAttribute('datetime')).toBe('2026-07-20T10:00:05Z');
      expect(within(panel).getByText(/7 new/)).toBeDefined();
      expect(within(panel).queryByText('Previous sync failed.')).toBeNull();
      expect(within(row).queryByText('Sync state unknown.')).toBeNull();
      expect((within(row).getByRole('button', { name: 'Sync now user-a' }) as HTMLButtonElement).disabled).toBe(false);
    } finally { view.unmount(); }
  });

  it('offers contacts sync-state retry in the row and panel', async () => {
    let statusReads = 0;
    const fetch = api([], url => {
      if (url.pathname.endsWith('/carddav/status') && ++statusReads === 1) return Response.json({}, { status: 500 });
      if (url.pathname.endsWith('/carddav/sync')) return Response.json({ status: 'succeeded' });
    }, [contact]);
    const view = render(SourcesWorkspace, { client: createCaptureClient(fetch, []) });
    await waitFor(() => expect((screen.getByRole('button', { name: 'Sync now user-a' }) as HTMLButtonElement).disabled).toBe(false));
    await fireEvent.click(screen.getByRole('button', { name: 'Sync now user-a' }));
    const table = screen.getByRole('table', { name: 'Sources' });
    await within(table).findByRole('button', { name: 'Retry sync state' });
    expect((within(table).getByRole('button', { name: 'Sync now user-a' }) as HTMLButtonElement).disabled).toBe(true);
    await fireEvent.click(screen.getByRole('button', { name: 'Details for user-a' }));
    const panel = screen.getByRole('dialog', { name: 'user-a' });
    await fireEvent.click(within(panel).getByRole('button', { name: 'Retry sync state' }));
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Retry sync state' })).toBeNull());
    expect((within(table).getByRole('button', { name: 'Sync now user-a' }) as HTMLButtonElement).disabled).toBe(false);
    view.unmount();
  });

  it.each([{ state: 'messages', empty: false }, { state: 'contacts', empty: false }, { state: 'sources first', empty: true }, { state: 'contacts first', empty: true }, { state: 'delayed gmail', empty: true }] as const)('handles an Add source request during initial archive loading, $state', async ({ state, empty }) => {
    let releaseStatus!: (response: Response) => void, releaseContacts!: (response: Response) => void;
    const status = new Promise<Response>(resolve => { releaseStatus = resolve; });
    const contacts = new Promise<Response>(resolve => { releaseContacts = resolve; });
    let statusReads = 0, contactReads = 0;
    const view = render(SourcesWorkspace, { client: createCaptureClient(api([], url => {
      if (url.pathname.endsWith('/sources/status')) return ++statusReads === 1 ? status : Response.json({ sources: [source()] });
      if (url.pathname.endsWith('/carddav/connections')) return ++contactReads === 1 ? contacts : Response.json({ connections: [] });
      return undefined;
    }), []) });
    expect(await screen.findByText('Loading…')).toBeDefined();
    expect(screen.queryByRole('list', { name: 'Source kinds' })).toBeNull();
    if (state === 'delayed gmail') {
      view.component.openAddSource(ADD_SOURCE_KINDS.find(kind => kind.id === 'gmail') as CommandSourceKind);
      await fireEvent.input(within(await screen.findByRole('dialog', { name: 'Add Gmail' })).getByLabelText('Email address'), { target: { value: 'reader@example.org' } });
    } else view.component.openAddSource();
    const finishStatus = () => releaseStatus(Response.json({ sources: state === 'messages' ? [source()] : [] }));
    const finishContacts = () => releaseContacts(Response.json({ connections: state === 'contacts' ? [contact] : [] }));
    (state === 'contacts first' ? finishContacts : finishStatus)();
    await tick();
    (state === 'contacts first' ? finishStatus : finishContacts)();
    if (empty) {
      await screen.findByText('Add your first source');
      if (state === 'delayed gmail') {
        expect((within(screen.getByRole('dialog', { name: 'Add Gmail' })).getByLabelText('Email address') as HTMLInputElement).value).toBe('reader@example.org');
        await fireEvent.click(screen.getByRole('button', { name: 'Back to Add source' }));
      }
      expect(screen.queryByRole('dialog')).toBeNull();
      expect(screen.getByRole('list', { name: 'Source kinds' })).toBeDefined();
      document.dispatchEvent(new Event('visibilitychange'));
      await screen.findByRole('table', { name: 'Sources' });
      expect(screen.queryByRole('dialog', { name: 'Add source' })).toBeNull();
    } else {
      await screen.findByRole('table', { name: 'Sources' });
      expect(within(await screen.findByRole('dialog', { name: 'Add source' })).getByRole('list', { name: 'Source kinds' })).toBeDefined();
    }
    view.unmount();
  });

  it('keeps source steps and their filled field through a status poll', async () => {
    let reads = 0;
    const view = render(SourcesWorkspace, { client: createCaptureClient(api([], url => {
      if (!url.pathname.endsWith('/sources/status')) return undefined;
      return Response.json({ sources: ++reads === 1 ? [] : [source()] });
    }), []) });
    await fireEvent.click(await screen.findByRole('button', { name: /^Gmail Includes/ }));
    const email = within(await screen.findByRole('dialog', { name: 'Add Gmail' })).getByLabelText('Email address');
    await fireEvent.input(email, { target: { value: 'reader@example.org' } });
    document.dispatchEvent(new Event('visibilitychange'));
    await screen.findByRole('table', { name: 'Sources' });
    expect(screen.queryByText('Add your first source')).toBeNull();
    expect(within(screen.getByRole('dialog', { name: 'Add Gmail' })).getByLabelText('Email address')).toBe(email);
    expect((email as HTMLInputElement).value).toBe('reader@example.org');
    view.unmount();
  });

  it('opens sync history from an empty workspace', async () => {
    const onOpenOperations = vi.fn();
    render(SourcesWorkspace, { client: createCaptureClient(api([]), []), onOpenOperations });
    await screen.findByText('Add your first source');
    await fireEvent.click(screen.getByRole('button', { name: 'Sync history' }));
    expect(onOpenOperations).toHaveBeenCalledOnce();
  });


  it('opens existing CardDAV setup and closes the picker', async () => {
    const onOpenSettings = vi.fn();
    render(SourcesWorkspace, { client: createCaptureClient(api([source()]), []), onOpenSettings });
    await screen.findByRole('table', { name: 'Sources' });
    await fireEvent.click(screen.getByRole('button', { name: 'Add source…' }));
    expect(within(screen.getByRole('dialog', { name: 'Add source' })).getByRole('list', { name: 'Source kinds' })).toBeDefined();
    await fireEvent.click(await screen.findByRole('button', { name: /^Contacts Google/ }));
    expect(onOpenSettings).toHaveBeenCalledWith('carddav');
    expect(screen.queryByRole('dialog', { name: 'Add source' })).toBeNull();
  });

  it('keeps polling through idle races until the accepted run completes', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let statusReads = 0;
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      if (request.method === 'POST') return Response.json({ status: 'accepted', message: 'started' }, { status: 202 });
      statusReads += 1;
      if (statusReads === 1) return Response.json({ sources: [source()] });
      if (statusReads <= 3) return Response.json({ sources: [source()] });
      if (statusReads === 4) return Response.json({ sources: [source({ can_sync: false, sync_unavailable_reason: 'sync_already_running', active_sync: run('running', 5) })] });
      return Response.json({ sources: [source({ latest_sync: run('completed', 8, { completed_at: '2026-07-19T10:01:00Z' }) })] });
    });
    const rendered = render(SourcesWorkspace, { client: createAPIClient(fetchFn) });

    await fireEvent.click(await screen.findByRole('button', { name: 'Sync now Archive' }));
    expect(requests[1]!.method).toBe('POST');

    await vi.advanceTimersByTimeAsync(500);
    expect(screen.getByText('Awaiting accepted sync run…')).toBeDefined();
    await vi.advanceTimersByTimeAsync(1_000);
    await waitFor(() => expect(screen.getByText('5 processed')).toBeDefined());
    expect(screen.getByText('Running')).toBeDefined();
    await vi.advanceTimersByTimeAsync(500);
    await waitFor(() => expect(screen.getByText('Succeeded')).toBeDefined());

    expect(requests.every((request) => request.headers.get('Accept') !== 'text/event-stream')).toBe(true);
    expect(requests.every((request) => ['/api/v1/sources/status', '/api/v1/sync/archive%40example.com'].includes(new URL(request.url).pathname))).toBe(true);
    rendered.unmount();
  });

  it('keeps polling while the scheduler still holds the sync lock after a run completes', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let statusReads = 0;
    const completed = () => run('completed', 8, { completed_at: '2026-07-19T10:01:00Z' });
    const fetchFn = vi.fn<typeof fetch>(async () => {
      statusReads += 1;
      if (statusReads === 1) {
        return Response.json({ sources: [source({
          can_sync: false, sync_unavailable_reason: 'sync_already_running', active_sync: run('running', 5)
        })] });
      }
      // The run has completed (no active_sync), but the scheduler still
      // reports sync_already_running while it rebuilds caches.
      if (statusReads <= 3) {
        return Response.json({ sources: [source({
          can_sync: false, sync_unavailable_reason: 'sync_already_running', latest_sync: completed()
        })] });
      }
      return Response.json({ sources: [source({ latest_sync: completed() })] });
    });
    const rendered = render(SourcesWorkspace, { client: createAPIClient(fetchFn) });

    await screen.findByText('5 processed');
    await vi.advanceTimersByTimeAsync(500);
    await waitFor(() => expect(statusReads).toBe(2));
    expect(screen.getByText('Sync in progress')).toBeDefined();
    expect(screen.queryByRole('button', { name: 'Sync now Archive' })).toBeNull();

    // Polling continues (with backoff) while the lock is held...
    await vi.advanceTimersByTimeAsync(1_000);
    await waitFor(() => expect(statusReads).toBe(3));
    await vi.advanceTimersByTimeAsync(2_000);
    await waitFor(() => expect(statusReads).toBe(4));

    // ...and stops once the lock clears and Sync now is available again.
    await waitFor(() => expect(screen.getByRole('button', { name: 'Sync now Archive' })).toBeDefined());
    await vi.advanceTimersByTimeAsync(8_000);
    expect(statusReads).toBe(4);
    rendered.unmount();
  });

  it('observes an accepted sync that finishes between status polls', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let statusReads = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (request.method === 'POST') {
        return Response.json({ status: 'accepted', message: 'started' }, { status: 202 });
      }
      statusReads += 1;
      if (statusReads === 1) {
        return Response.json({ sources: [source({
          latest_sync: run('completed', 4, { id: 9, completed_at: '2026-07-19T10:00:00Z' })
        })] });
      }
      return Response.json({ sources: [source({
        latest_sync: run('completed', 7, { id: 10, completed_at: '2026-07-19T10:01:00Z' })
      })] });
    });
    const rendered = render(SourcesWorkspace, { client: createAPIClient(fetchFn) });

    await fireEvent.click(await screen.findByRole('button', { name: 'Sync now Archive' }));
    await waitFor(() => expect(statusReads).toBe(2));

    expect(screen.getByText('Succeeded')).toBeDefined();
    await waitFor(() => expect(screen.queryByText('Awaiting accepted sync run…')).toBeNull());
    expect(screen.queryByText(NOT_OBSERVED)).toBeNull();
    rendered.unmount();
  });

  it('stops awaiting an accepted run at the configured cap with a named state', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let reads = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (request.method === 'POST') return Response.json({ status: 'accepted', message: 'started' }, { status: 202 });
      reads += 1;
      return Response.json({ sources: [source()] });
    });
    const rendered = render(SourcesWorkspace, {
      client: createAPIClient(fetchFn), maxAwaitingPolls: 3
    });

    await fireEvent.click(await screen.findByRole('button', { name: 'Sync now Archive' }));
    await vi.advanceTimersByTimeAsync(500);
    await vi.advanceTimersByTimeAsync(1_000);

    expect(await screen.findByText(NOT_OBSERVED)).toBeDefined();
    expect(reads).toBe(4);
    await vi.advanceTimersByTimeAsync(8_000);
    expect(reads).toBe(4);
    rendered.unmount();
  });

  it('sends source_type and triggers successfully for a generic (non-account) source', async () => {
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      if (request.method === 'POST') return Response.json({ status: 'accepted', message: 'started' }, { status: 202 });
      return Response.json({ sources: [source({
        id: 3, source_type: 'granola', identifier: 'default', display_name: 'Granola'
      })] });
    });
    const rendered = render(SourcesWorkspace, { client: createAPIClient(fetchFn) });

    await fireEvent.click(await screen.findByRole('button', { name: 'Sync now Granola' }));

    const triggerRequest = requests.find((request) => request.method === 'POST');
    expect(triggerRequest).toBeDefined();
    const triggerURL = new URL(triggerRequest!.url);
    expect(triggerURL.pathname).toBe('/api/v1/sync/default');
    expect(triggerURL.searchParams.get('source_type')).toBe('granola');
    expect(screen.queryByRole('alert')).toBeNull();
    rendered.unmount();
  });

  it('releases Sync now buttons after a timeout and refreshes status without retriggering', async () => {
    let statusReads = 0;
    let triggers = 0;
    const fetchFn = vi.fn<typeof fetch>((input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (request.method === 'POST') {
        triggers += 1;
        return new Promise<Response>((_resolve, reject) => {
          request.signal.addEventListener('abort', () => reject(request.signal.reason), { once: true });
        });
      }
      statusReads += 1;
      return Promise.resolve(Response.json({ sources: [
        source(statusReads === 1 ? {} : {
          can_sync: false, sync_unavailable_reason: 'sync_already_running', active_sync: run('running', 5)
        }),
        source({ id: 2, identifier: 'other@example.com', display_name: 'Other' })
      ] }));
    });
    const rendered = render(SourcesWorkspace, {
      client: createAPIClient(fetchFn), requestTimeoutMs: 20
    });

    const archiveButton = await screen.findByRole<HTMLButtonElement>('button', { name: 'Sync now Archive' });
    const otherButton = screen.getByRole<HTMLButtonElement>('button', { name: 'Sync now Other' });
    await fireEvent.click(archiveButton);
    expect(archiveButton.disabled).toBe(true);
    expect(otherButton.disabled).toBe(true);
    const alert = await screen.findByRole('alert');
    expect(within(alert).getByText('Starting sync timed out. Check source status before trying again.')).toBeDefined();
    expect(archiveButton.disabled).toBe(false);
    expect(otherButton.disabled).toBe(false);
    await fireEvent.click(screen.getByRole('button', { name: 'Details for Archive' }));
    const panel = screen.getByRole('dialog', { name: 'Archive' });
    const panelAlert = within(panel).getByRole('alert');
    expect(within(panelAlert).getByText('Starting sync timed out. Check source status before trying again.')).toBeDefined();
    expect(within(panelAlert).queryByText('Details')).toBeNull();
    await fireEvent.click(within(panelAlert).getByRole('button', { name: 'Refresh' }));
    expect(await screen.findByText('5 processed')).toBeDefined();
    expect((screen.getByRole('button', { name: 'Sync now Archive' }) as HTMLButtonElement).disabled).toBe(true);
    expect(triggers).toBe(1);
    rendered.unmount();
  });

  it.each(['throw', 'malformed body'])('holds a first-load %s error until manual Retry', async failure => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let reads = 0;
    const events: unknown[] = [], requests: Promise<void>[] = [];
    const fetchFn = vi.fn<typeof fetch>(async input => {
      const path = new URL((input as Request).url).pathname;
      if (path.endsWith('/carddav/connections')) return Response.json({ connections: [] });
      if (!path.endsWith('/sources/status')) return Response.json({}, { status: 404 });
      reads += 1;
      if (reads === 1) {
        if (failure === 'throw') throw new Error('status endpoint unreachable');
        return Response.json({ sources: {} });
      }
      return Response.json({ sources: [source()] });
    });
    const rendered = render(SourcesWorkspace, { client: createCaptureClient(fetchFn, events, requests) });

    const alert = await screen.findByRole('alert');
    if (failure === 'throw') expect(alert.textContent).toContain('status endpoint unreachable');
    expect(reads).toBe(1);
    await tick();
    await Promise.all(requests);
    expect(events).toEqual([]);
    await fireEvent.click(screen.getByRole('button', { name: 'Add source…' }));
    expect(screen.getByRole('dialog', { name: 'Add source' })).toBeDefined();
    await fireEvent.click(within(screen.getByRole('dialog', { name: 'Add source' })).getByRole('button', { name: 'Close' }));

    await vi.advanceTimersByTimeAsync(8_000);
    expect(reads).toBe(1);
    await fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    await waitFor(() => expect(reads).toBe(2));
    expect(await screen.findByText('Archive')).toBeDefined();
    expect(screen.queryByRole('alert')).toBeNull();
    rendered.unmount();
  });

  it("continues polling source A when source B's trigger is rejected", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let statusReads = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (request.method === 'POST') {
        return Response.json({ error: 'sync_error', message: 'sync already running elsewhere' }, { status: 409 });
      }
      statusReads += 1;
      return Response.json({ sources: [
        source({
          id: 1, identifier: 'active@example.com', display_name: 'Active', can_sync: false,
          sync_unavailable_reason: 'sync_already_running', active_sync: run('running', statusReads)
        }),
        source({ id: 2, identifier: 'ready@example.com', display_name: 'Ready' })
      ] });
    });
    const rendered = render(SourcesWorkspace, { client: createAPIClient(fetchFn) });

    await screen.findByText('1 processed');
    await fireEvent.click(screen.getByRole('button', { name: 'Sync now Ready' }));
    expect((await screen.findByRole('alert')).textContent).toContain('already running elsewhere');
    await vi.advanceTimersByTimeAsync(500);

    await waitFor(() => expect(screen.getByText('2 processed')).toBeDefined());
    expect(screen.getByRole('alert').textContent).toContain('already running elsewhere');
    expect(statusReads).toBe(2);
    rendered.unmount();
  });

  it('aborts a stale status poll when unmounted', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const signals: AbortSignal[] = [];
    let statusReads = 0;
    const fetchFn = vi.fn<typeof fetch>((input) => {
      const request = input instanceof Request ? input : new Request(input);
      statusReads += 1;
      signals.push(request.signal);
      if (statusReads === 1) {
        return Promise.resolve(Response.json({ sources: [source({
          can_sync: false, sync_unavailable_reason: 'sync_already_running', active_sync: run('running', 5)
        })] }));
      }
      return new Promise<Response>(() => undefined);
    });
    const rendered = render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
    await screen.findByText('5 processed');
    await vi.advanceTimersByTimeAsync(500);
    await waitFor(() => expect(signals).toHaveLength(2));

    rendered.unmount();

    expect(signals[1]!.aborted).toBe(true);
  });

  it('aborts a stalled first status load and offers Retry', async () => {
    const signals: AbortSignal[] = [];
    const fetchFn = vi.fn<typeof fetch>((input) => {
      const request = input instanceof Request ? input : new Request(input);
      signals.push(request.signal);
      if (signals.length > 1) return Promise.resolve(Response.json({ sources: [source()] }));
      return new Promise<Response>((_resolve, reject) => {
        request.signal.addEventListener('abort', () => reject(request.signal.reason), { once: true });
      });
    });
    const rendered = render(SourcesWorkspace, {
      client: createAPIClient(fetchFn), requestTimeoutMs: 20
    });

    const alert = await screen.findByRole('alert');
    const guidance = within(alert).getByText('Loading source status timed out; the server may be busy, so retry in a moment.');
    expect(guidance).toBeDefined();
    expect(within(alert).queryByText('Details')).toBeNull();
    expect(signals[0]!.aborted).toBe(true);
    expect(screen.queryByText('Loading…')).toBeNull();
    await fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(await screen.findByText('Archive')).toBeDefined();
    rendered.unmount();
  });

  it('defers loading in a hidden tab and bounds the visible reload', async () => {
    const hidden = vi.spyOn(document, 'hidden', 'get').mockReturnValue(true);
    const fetchFn = vi.fn<typeof fetch>((input) => {
      const request = input instanceof Request ? input : new Request(input);
      return new Promise<Response>((_resolve, reject) => {
        request.signal.addEventListener('abort', () => reject(request.signal.reason), { once: true });
      });
    });
    const rendered = render(SourcesWorkspace, { client: createAPIClient(fetchFn), requestTimeoutMs: 20 });

    expect(screen.queryByText('Loading…')).toBeNull();
    expect(fetchFn).not.toHaveBeenCalled();
    hidden.mockReturnValue(false);
    document.dispatchEvent(new Event('visibilitychange'));
    expect((await screen.findByRole('alert')).textContent).toMatch(/timed out/i);
    expect(fetchFn).toHaveBeenCalledOnce();
    rendered.unmount();
  });

  it('bounds a later status poll after the first load succeeds', async () => {
    let reads = 0;
    const fetchFn = vi.fn<typeof fetch>((input) => {
      const request = input instanceof Request ? input : new Request(input);
      reads += 1;
      if (reads === 1) return Promise.resolve(Response.json({ sources: [source({
        can_sync: false, sync_unavailable_reason: 'sync_already_running', active_sync: run('running', 1)
      })] }));
      return new Promise<Response>((_resolve, reject) => {
        request.signal.addEventListener('abort', () => reject(request.signal.reason), { once: true });
      });
    });
    const rendered = render(SourcesWorkspace, {
      client: createAPIClient(fetchFn), requestTimeoutMs: 20
    });

    expect(await screen.findByText('1 processed')).toBeDefined();
    expect((await screen.findByRole('alert')).textContent).toMatch(/timed out/i);
    expect(reads).toBe(2);
    rendered.unmount();
  });

  it('resumes bounded polling after an active-sync status timeout', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let reads = 0;
    let timedOutSignal: AbortSignal | undefined;
    const fetchFn = vi.fn<typeof fetch>((input) => {
      const request = input instanceof Request ? input : new Request(input);
      reads += 1;
      if (reads === 2) {
        timedOutSignal = request.signal;
        return new Promise<Response>((_resolve, reject) => {
          request.signal.addEventListener('abort', () => reject(request.signal.reason), { once: true });
        });
      }
      if (reads === 1) return Promise.resolve(Response.json({ sources: [source({
        can_sync: false, sync_unavailable_reason: 'sync_already_running', active_sync: run('running', 1)
      })] }));
      return Promise.resolve(Response.json({ sources: [source({
        latest_sync: run('completed', 3, { completed_at: '2026-07-19T10:01:00Z' })
      })] }));
    });
    const rendered = render(SourcesWorkspace, {
      client: createAPIClient(fetchFn), requestTimeoutMs: 20
    });

    expect(await screen.findByText('1 processed')).toBeDefined();
    await vi.advanceTimersByTimeAsync(10_000);
    await waitFor(() => expect(timedOutSignal?.aborted).toBe(true));
    await vi.advanceTimersByTimeAsync(10_000);
    expect(reads).toBe(3);
    expect(screen.queryByRole('alert')).toBeNull();
    rendered.unmount();
  });

  it('keeps a newer load pending when an obsolete request settles', async () => {
    let resolveOld: ((value: Response) => void) | undefined;
    let resolveNew: ((value: Response) => void) | undefined;
    const fetchFn = vi.fn<typeof fetch>(() => new Promise<Response>((resolve) => {
      if (!resolveOld) resolveOld = resolve;
      else resolveNew = resolve;
    }));
    const rendered = render(SourcesWorkspace, { client: createAPIClient(fetchFn) });
    await waitFor(() => expect(fetchFn).toHaveBeenCalledOnce());

    const hidden = vi.spyOn(document, 'hidden', 'get').mockReturnValue(true);
    document.dispatchEvent(new Event('visibilitychange'));
    hidden.mockReturnValue(false);
    document.dispatchEvent(new Event('visibilitychange'));
    await waitFor(() => expect(fetchFn).toHaveBeenCalledTimes(2));
    resolveOld!(Response.json({ sources: [source({ display_name: 'Obsolete' })] }));
    await Promise.resolve();
    expect(screen.getByText('Loading…')).toBeDefined();
    expect(screen.queryByText('Obsolete')).toBeNull();

    resolveNew!(Response.json({ sources: [source()] }));
    expect(await screen.findByText('Archive')).toBeDefined();
    rendered.unmount();
  });

  it.each(['table', 'panel'])('recovers capped polling from the source %s', async surface => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let reads = 0;
    const held = source({ can_sync: false, sync_unavailable_reason: 'sync_already_running' });
    const fetchFn = api([], url => url.pathname.endsWith('/sources/status')
      ? Response.json({ sources: [++reads <= 4 ? held : source({ latest_sync: run('completed', 7) })] }) : undefined);
    const rendered = render(SourcesWorkspace, {
      client: createAPIClient(fetchFn), maxLockHoldPolls: 3
    });

    await screen.findByRole('button', { name: 'Details for Archive' });
    if (surface === 'panel') {
      await fireEvent.click(screen.getByRole('button', { name: 'Details for Archive' }));
    }
    const panel = surface === 'panel' ? screen.getByRole('dialog', { name: 'Archive' }) : undefined;
    const scope = within(panel ?? rendered.container);
    if (panel) expect(scope.getByText('Never synced')).toBeDefined();
    await vi.advanceTimersByTimeAsync(30_000);
    expect(reads).toBe(4);
    const message = 'Automatic refresh paused. Source status may be stale.';
    expect(scope.getByText(message)).toBeDefined();
    await vi.advanceTimersByTimeAsync(30_000);
    expect(reads).toBe(4);
    await fireEvent.click(scope.getByRole('button', { name: 'Refresh' }));
    if (panel) await waitFor(() => expect(scope.getByText('7 processed · 7 added')).toBeDefined());
    else await waitFor(() => expect(reads).toBe(5));
    expect(reads).toBe(5);
    await waitFor(() => expect(scope.queryByText(message)).toBeNull());
    if (panel) expect(scope.queryByText('Never synced')).toBeNull();
    if (panel) expect(screen.getByRole('dialog', { name: 'Archive' })).toBe(panel);
    rendered.unmount();
  });

  it('resets the lock-hold poll budget after a real active sync appears', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let reads = 0;
    const held = source({ can_sync: false, sync_unavailable_reason: 'sync_already_running' });
    const fetchFn = vi.fn<typeof fetch>(async () => {
      reads += 1;
      if (reads === 3) return Response.json({ sources: [source({
        can_sync: false, sync_unavailable_reason: 'sync_already_running', active_sync: run('running', 1)
      })] });
      return Response.json({ sources: [held] });
    });
    const rendered = render(SourcesWorkspace, {
      client: createAPIClient(fetchFn), maxLockHoldPolls: 2
    });

    await screen.findByText('Sync in progress');
    await vi.advanceTimersByTimeAsync(30_000);
    expect(reads).toBe(6);
    expect(screen.getByText(/Automatic refresh paused/)).toBeDefined();
    rendered.unmount();
  });

  it('does not bypass the lock-poll cap after a status error', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let reads = 0;
    const fetchFn = vi.fn<typeof fetch>(async () => {
      reads += 1;
      if (reads === 1) return Response.json({ sources: [source({
        can_sync: false, sync_unavailable_reason: 'sync_already_running'
      })] });
      throw new Error('status unavailable');
    });
    const rendered = render(SourcesWorkspace, {
      client: createAPIClient(fetchFn), maxLockHoldPolls: 1
    });

    expect(await screen.findByText('Sync in progress')).toBeDefined();
    await vi.advanceTimersByTimeAsync(30_000);
    expect(reads).toBe(2);
    expect(screen.getByRole('alert').textContent).toContain('status unavailable');
    rendered.unmount();
  });

  it('counts timed-out lock-hold retries toward the poll cap', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let reads = 0;
    const timedOutSignals: AbortSignal[] = [];
    const fetchFn = vi.fn<typeof fetch>((input) => {
      const request = input instanceof Request ? input : new Request(input);
      reads += 1;
      if (reads === 1) return Promise.resolve(Response.json({ sources: [source({
        can_sync: false, sync_unavailable_reason: 'sync_already_running'
      })] }));
      timedOutSignals.push(request.signal);
      return new Promise<Response>((_resolve, reject) => {
        request.signal.addEventListener('abort', () => reject(request.signal.reason), { once: true });
      });
    });
    const rendered = render(SourcesWorkspace, {
      client: createAPIClient(fetchFn), requestTimeoutMs: 20, maxLockHoldPolls: 3
    });

    expect(await screen.findByText('Sync in progress')).toBeDefined();
    for (let expectedReads = 2; expectedReads <= 4; expectedReads += 1) {
      await vi.advanceTimersByTimeAsync(10_000);
      expect(reads).toBe(expectedReads);
      await waitFor(() => expect(timedOutSignals[expectedReads - 2]?.aborted).toBe(true));
    }
    await vi.advanceTimersByTimeAsync(10_000);
    expect(reads).toBe(4);
    expect(screen.getByText(/Automatic refresh paused/)).toBeDefined();
    rendered.unmount();
  });
});

it('publishes source rows while the optional contacts request waits', async () => {
  vi.useFakeTimers();
  let reads = 0;
  const client = createCaptureClient(async input => (input as Request).url.endsWith('/sources/status')
    ? Response.json({ sources: [++reads === 1 ? source({ can_sync: false, sync_unavailable_reason: 'sync_already_running', active_sync: run('running', 5, { messages_added: 3, errors_count: 2 }) }) : source({ latest_sync: run('completed', 8) })] })
    : new Promise<Response>(() => undefined), []);
  const view = render(SourcesWorkspace, { client });
  try {
    await vi.advanceTimersByTimeAsync(0);
    expect(screen.getByText('5 processed')).toBeDefined();
    expect(screen.getByText('3 added · 2 errors')).toBeDefined();
    await vi.advanceTimersByTimeAsync(1000);
    expect(screen.getByText('Succeeded')).toBeDefined();
    expect(reads).toBe(2);
  } finally { view.unmount(); }
});

it('shows how long a repeatedly failing source has been failing', async () => {
  const failingSince = '2026-11-27T08:00:00Z';
  render(SourcesWorkspace, { client: createCaptureClient(api([source({
    display_name: 'Beeper', consecutive_failures: 180, failing_since: failingSince,
    latest_sync: run('failed', 0, { error_message: 'unauthorized (401): mint a new token' })
  })]), []) });
  await fireEvent.click(await screen.findByRole('button', { name: 'Details for Beeper' }));
  const failure = within(screen.getByRole('region', { name: 'Failure' }));
  expect(failure.getByText(`Failing since ${formatDateTime(failingSince)}: 180 failed syncs in a row`)).toBeDefined();
  expect(failure.getByText('unauthorized (401): mint a new token')).toBeDefined();
});

it.each(['failed', 'partial'])('shows the latest contacts %s error in the account panel', async state => {
  const connection = { ...contact, status: { ...contact.status, latest: { ...contact.status.latest, state, error_code: 'upstream_failed', error_message: 'CardDAV server request failed.' } } };
  const view = render(SourcesWorkspace, { client: createCaptureClient(api([], () => undefined, [connection]), []) });
  try {
    await fireEvent.click(await screen.findByRole('button', { name: 'Details for user-a' }));
    expect(within(screen.getByRole('region', { name: 'Failure' })).getByText('CardDAV server request failed.')).toBeDefined();
  } finally { view.unmount(); }
});

it('shows OAuth app repair instructions for contacts rather than assuming expiry', async () => {
  const onOpenSettings = vi.fn();
  render(SourcesWorkspace, { client: createCaptureClient(api([], () => undefined, [{ ...contact, status: { ...contact.status, repair_reason: 'google_authorization_required', latest: { ...contact.status.latest, state: 'partial', error_code: 'upstream_failed', error_message: 'CardDAV server request failed.' } } }]), []), onOpenSettings });
  await fireEvent.click(await screen.findByRole('button', { name: 'Details for user-a' }));
  expect(within(screen.getByRole('region', { name: 'Failure' })).getByText(cardDAVRepairCopy.google_authorization_required)).toBeDefined();
  expect(screen.queryByText('CardDAV server request failed.')).toBeNull();
  await fireEvent.click(screen.getByRole('button', { name: 'Open Settings › Contacts' }));
  expect(onOpenSettings).toHaveBeenCalledExactlyOnceWith('carddav', 'default');
});

it.each(['error', 'timeout'])('recovers a contacts-only load %s without claiming the archive has no sources', async failure => {
  let contactsReads = 0;
  const fetch = vi.fn<typeof globalThis.fetch>(async input => {
    const request = input as Request;
    if (request.url.endsWith('/sources/status')) return Response.json({ sources: [] });
    if (request.url.endsWith('/carddav/connections')) {
      if (++contactsReads > 1) return Response.json({ connections: [contact] });
      if (failure === 'error') return Response.json({ message: 'Contacts upstream unavailable' }, { status: 500 });
      return new Promise<Response>((_resolve, reject) => request.signal.addEventListener('abort', () => reject(request.signal.reason), { once: true }));
    }
    if (request.url.includes('/carddav/status')) return Response.json(contact.status);
    if (request.url.includes('/carddav/books')) return Response.json({ books: [] });
    return Response.json({}, { status: 404 });
  });
  const view = render(SourcesWorkspace, { client: createCaptureClient(fetch, []), requestTimeoutMs: 20 });
  try {
    const alert = await screen.findByRole('alert');
    const message = failure === 'error' ? "Couldn't load your contact accounts." : 'Loading contact accounts timed out; retry in a moment.';
    expect(within(alert).getByText(message)).toBeDefined();
    if (failure === 'timeout') expect(within(alert).queryByText('Details')).toBeNull();
    if (failure === 'error') expect(alert.textContent).toContain('Contacts upstream unavailable');
    expect(screen.queryByText('No sources yet')).toBeNull();
    await fireEvent.click(screen.getByRole('button', { name: 'Add source…' }));
    expect(screen.getByRole('dialog', { name: 'Add source' })).toBeDefined();
    await fireEvent.click(within(screen.getByRole('dialog', { name: 'Add source' })).getByRole('button', { name: 'Close' }));
    await fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(await screen.findByRole('button', { name: 'Details for user-a' })).toBeDefined();
    expect(screen.queryByRole('alert')).toBeNull();
  } finally { view.unmount(); }
});

it('publishes usable contacts when mail status pends', async () => {
  vi.useFakeTimers();
  let reads = 0;
  const client = createCaptureClient(api([], url => {
    if (url.pathname.endsWith('/sources/status')) return new Promise<Response>(() => undefined);
    if (url.pathname.endsWith('/carddav/status') && url.searchParams.get('connection') === 'slow') return new Promise<Response>(() => undefined);
    if (url.pathname.endsWith('/carddav/status')) return Response.json(++reads === 1
      ? { ...contact.status, active: { ...contact.status.latest, state: 'running', finished_at: null } }
      : contact.status);
  }, [{ ...contact, status: { ...contact.status, active: { ...contact.status.latest, state: 'running', finished_at: null } } }, { ...contact, connection: 'slow', status: { ...contact.status, active: { ...contact.status.latest, state: 'running', finished_at: null }, account: { ...contact.status.account, username: 'user-b' } } }]), []);
  const view = render(SourcesWorkspace, { client });
  try {
    await vi.advanceTimersByTimeAsync(0);
    expect(within(screen.getByRole('row', { name: /user-a/ })).getByText('Running')).toBeDefined();
    await vi.advanceTimersByTimeAsync(1000);
    expect(within(screen.getByRole('row', { name: /user-a/ })).getByText('Succeeded')).toBeDefined();
    expect((screen.getByRole('button', { name: 'Sync now user-a' }) as HTMLButtonElement).disabled).toBe(false);
    expect(within(screen.getByRole('row', { name: /user-b/ })).getByText('Sync in progress')).toBeDefined();
  } finally { view.unmount(); }
});

it('shows Beeper re-anchor guidance even when a stale running sync is present', async () => {
  const activeRun = run('running', 3);
  const beeperSource = source({
    id: 42,
    source_type: 'beeper',
    identifier: 'signal',
    display_name: 'Signal',
    can_sync: false,
    scheduled: false,
    sync_unavailable_reason: 'reanchor_required',
    active_sync: activeRun,
    latest_sync: activeRun,
  });
  const view = render(SourcesWorkspace, {
    client: createCaptureClient(api([beeperSource], url => {
      if (url.pathname.endsWith('/settings')) return Response.json({ settings: [] });
    }), []),
  });
  try {
    const row = await screen.findByRole('row', { name: /Signal/ });
    expect(within(row).getByText('Re-anchor required')).toBeDefined();
    expect(within(row).queryByText('Syncing…')).toBeNull();
    expect(within(row).getByText('Running')).toBeDefined();

    await fireEvent.click(within(row).getByRole('button', { name: /Signal/ }));
    const syncSection = await screen.findByRole('region', { name: 'Sync' });
    expect(within(syncSection).getByText('Re-anchor required')).toBeDefined();
    expect(within(syncSection).getByRole('button', { name: 'Copy command: msgvault sync-beeper reanchor --account signal' })).toBeDefined();
    expect(within(syncSection).getByRole('button', { name: 'Copy command: msgvault update-account --source-id 42 --history-only' })).toBeDefined();
  } finally { view.unmount(); }
});

it('shows config filter recovery hints for Beeper and non-Beeper sources', async () => {
  const excludedBeeper = source({
    id: 43,
    source_type: 'beeper',
    identifier: 'whatsapp',
    display_name: 'WhatsApp',
    can_sync: false,
    scheduled: false,
    sync_unavailable_reason: 'excluded_by_config',
    sync_unavailable_hint: 'Excluded by beeper.exclude_accounts. Remove "whatsapp" from exclude_accounts and run \'msgvault daemon restart\' to resume syncing, or run \'msgvault update-account --source-id 43 --history-only\' to keep it as history.',
  });
  const unlistedGcal = source({
    id: 44,
    source_type: 'gcal',
    identifier: 'user@example.com/holidays',
    display_name: 'Holidays',
    can_sync: false,
    scheduled: false,
    sync_unavailable_reason: 'not_in_allowlist',
    sync_unavailable_hint: "Not in gcal.calendars. Add it to gcal.calendars and run 'msgvault daemon restart' to resume syncing.",
  });
  const view = render(SourcesWorkspace, {
    client: createCaptureClient(api([excludedBeeper, unlistedGcal], url => {
      if (url.pathname.endsWith('/settings')) return Response.json({ settings: [] });
    }), []),
  });
  try {
    const beeperRow = await screen.findByRole('row', { name: /WhatsApp/ });
    await fireEvent.click(within(beeperRow).getByRole('button', { name: /WhatsApp/ }));
    const beeperSync = await screen.findByRole('region', { name: 'Sync' });
    expect(within(beeperSync).getByText('Excluded by config')).toBeDefined();
    expect(within(beeperSync).getByText(/Remove "whatsapp" from exclude_accounts and run 'msgvault daemon restart'/)).toBeDefined();
    expect(within(beeperSync).getByText('Optional: keep as history')).toBeDefined();
    expect(within(beeperSync).getByRole('button', { name: 'Copy command: msgvault update-account --source-id 43 --history-only' })).toBeDefined();

    const gcalRow = await screen.findByRole('row', { name: /Holidays/ });
    await fireEvent.click(within(gcalRow).getByRole('button', { name: /Holidays/ }));
    const gcalSync = await screen.findByRole('region', { name: 'Sync' });
    expect(within(gcalSync).getByText('Not in allowlist')).toBeDefined();
    expect(within(gcalSync).getByText(/Add it to gcal\.calendars and run 'msgvault daemon restart'/)).toBeDefined();
    expect(within(gcalSync).queryByText('Optional: keep as history')).toBeNull();
  } finally { view.unmount(); }
});
