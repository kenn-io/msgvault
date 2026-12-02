import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { expect, it, vi } from 'vitest';
import { sourceStatus, syncRunStatus } from '../../jobs/fixtures.test-support';
import { createCaptureClient } from '../../telemetry/capture.test-support';
import SourcesWorkspace from './SourcesWorkspace.svelte';

const dialog = vi.hoisted(() => ({ onadded: undefined as ((sourceID: number) => void) | undefined }));
vi.mock('./AddSourceDialog.svelte', async importOriginal => {
  const actual = await importOriginal<typeof import('./AddSourceDialog.svelte')>();
  return { default: (anchor: Parameters<typeof actual.default>[0], props: Parameters<typeof actual.default>[1]) => {
    dialog.onadded = props.onadded;
    return actual.default(anchor, props);
  } };
});

it('keeps watching a newly added source until its first sync appears', async () => {
  let added = false, reads = 0;
  const client = createCaptureClient(async input => {
    const path = new URL((input as Request).url).pathname;
    if (path.endsWith('/sources/status')) {
      const sources = [sourceStatus({ display_name: 'Archive' })];
      if (added) {
        reads++;
        sources.push(sourceStatus({ id: 42, display_name: 'New mailbox', identifier: 'reader@example.com', ...(reads > 1 ? { active_sync: syncRunStatus({ id: 9, source_id: 42, status: 'running', completed_at: null, messages_processed: 2 }) } : {}) }));
      }
      return Response.json({ sources });
    }
    if (path.endsWith('/carddav/connections')) return Response.json({ connections: [] });
    return Response.json({}, { status: 404 });
  }, []);
  const view = render(SourcesWorkspace, { client });
  try {
    await screen.findByText('Archive');
    await fireEvent.click(screen.getByRole('button', { name: 'Add source…' }));
    await waitFor(() => expect(dialog.onadded).toBeDefined());
    added = true;
    await act(() => dialog.onadded!(42));
    const row = await screen.findByRole('row', { name: /New mailbox/ });
    await fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    await waitFor(() => expect(within(row).getByText('Running')).toBeDefined(), { timeout: 5000 });
    expect(reads).toBeGreaterThan(1);
  } finally { view.unmount(); }
}, 10_000);

it('keeps watching a re-added source until its new sync appears', async () => {
  let readded = false, reads = 0;
  const oldRun = syncRunStatus({ id: 8, source_id: 42 });
  const client = createCaptureClient(async input => {
    const path = new URL((input as Request).url).pathname;
    if (path.endsWith('/sources/status')) {
      if (readded) reads++;
      return Response.json({ sources: [sourceStatus({ id: 42, display_name: 'Mailbox', latest_sync: oldRun, ...(reads > 1 ? { active_sync: syncRunStatus({ id: 9, source_id: 42, status: 'running', completed_at: null }) } : {}) })] });
    }
    if (path.endsWith('/carddav/connections')) return Response.json({ connections: [] });
    return Response.json({}, { status: 404 });
  }, []);
  const view = render(SourcesWorkspace, { client });
  try {
    const row = await screen.findByRole('row', { name: /Mailbox/ });
    await fireEvent.click(screen.getByRole('button', { name: 'Add source…' }));
    await waitFor(() => expect(dialog.onadded).toBeDefined());
    readded = true;
    await act(() => dialog.onadded!(42));
    await fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    await waitFor(() => expect(within(row).getByText('Running')).toBeDefined(), { timeout: 5000 });
    expect(reads).toBeGreaterThan(1);
  } finally { view.unmount(); }
}, 10_000);
