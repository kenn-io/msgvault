import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { beforeEach, expect, it, vi } from 'vitest';
import { sourceStatus, syncRunStatus } from '../../jobs/fixtures.test-support';
import { createCaptureClient } from '../../telemetry/capture.test-support';
import SourcesWorkspace from './SourcesWorkspace.svelte';

const dialog = vi.hoisted(() => ({ onadded: undefined as ((sourceID: number) => void) | undefined, onpartial: undefined as (() => void) | undefined }));
vi.mock('./AddSourceDialog.svelte', async importOriginal => {
  const actual = await importOriginal<typeof import('./AddSourceDialog.svelte')>();
  return { default: (anchor: Parameters<typeof actual.default>[0], props: Parameters<typeof actual.default>[1]) => {
    dialog.onadded = props.onadded;
    dialog.onpartial = props.onpartial;
    return actual.default(anchor, props);
  } };
});

beforeEach(() => { dialog.onadded = undefined; dialog.onpartial = undefined; });

it.each([false, true])('keeps watching a source until its new sync appears (re-added: %s)', async readded => {
  let added = false, reads = 0;
  const oldRun = syncRunStatus({ id: 8, source_id: 42 });
  const client = createCaptureClient(async input => {
    const path = new URL((input as Request).url).pathname;
    if (path.endsWith('/sources/status')) {
      if (added) reads++;
      const source = sourceStatus({ id: 42, display_name: 'Mailbox', ...(readded ? { latest_sync: oldRun } : {}), ...(reads > 1 ? { active_sync: syncRunStatus({ id: 9, source_id: 42, status: 'running', completed_at: null }) } : {}) });
      return Response.json({ sources: readded || added ? [source] : [sourceStatus({ display_name: 'Archive' })] });
    }
    if (path.endsWith('/carddav/connections')) return Response.json({ connections: [] });
    return Response.json({}, { status: 404 });
  }, []);
  const onStatusChange = vi.fn();
  const view = render(SourcesWorkspace, { client, onStatusChange });
  try {
    await screen.findByText(readded ? 'Mailbox' : 'Archive');
    await fireEvent.click(screen.getByRole('button', { name: 'Add source…' }));
    await waitFor(() => expect(dialog.onadded).toBeDefined());
    added = true;
    await act(() => dialog.onadded!(42));
    expect(onStatusChange).toHaveBeenCalled();
    const row = await screen.findByRole('row', { name: /Mailbox/ });
    await fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    await waitFor(() => expect(within(row).getByText('Running')).toBeDefined(), { timeout: 5000 });
    expect(reads).toBeGreaterThan(1);
  } finally { view.unmount(); }
}, 10_000);

it('refreshes Sources when registration may have saved a mailbox', async () => {
  let saved = false;
  const client = createCaptureClient(async input => {
    const path = new URL((input as Request).url).pathname;
    if (path.endsWith('/sources/status')) return Response.json({ sources: saved ? [sourceStatus({ id: 42, display_name: 'Mailbox' })] : [sourceStatus({ display_name: 'Archive' })] });
    if (path.endsWith('/carddav/connections')) return Response.json({ connections: [] });
    return Response.json({}, { status: 404 });
  }, []);
  const onStatusChange = vi.fn();
  const view = render(SourcesWorkspace, { client, onStatusChange });
  try {
    await screen.findByText('Archive');
    await fireEvent.click(screen.getByRole('button', { name: 'Add source…' }));
    await waitFor(() => expect(dialog.onpartial).toBeDefined());
    saved = true;
    await act(() => dialog.onpartial!());
    expect(await screen.findByRole('row', { name: /Mailbox/ })).toBeDefined();
    expect(onStatusChange).toHaveBeenCalled();
  } finally { view.unmount(); }
});
