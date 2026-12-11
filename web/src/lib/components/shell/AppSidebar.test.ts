import { appShortcuts, initShortcuts } from '@kenn-io/kit-ui';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { describe, expect, it, vi } from 'vitest';

import { view } from './fixtures.test-support';
import { lanes as operationLanes } from '../../../test/operations';
import { createAPIClient } from '../../api/client';
import { JobsStore } from '../../jobs/jobs.svelte';
import { collectJobs, jobsHealth } from '../../jobs/jobs';
import { sourceStatus, syncRunStatus } from '../../jobs/fixtures.test-support';
import { OperationsController } from '../../operations/controller.svelte';
import { mailFileImport } from '../../sources/mail-file-import.svelte';
import { resetMailFileImport } from '../../sources/mail-file-import.test-support';
import ImportMailFile from '../sources/ImportMailFile.svelte';
import AppSidebar from './AppSidebar.svelte';

const jobs = { items: [], health: 'ok', loaded: true, refresh: vi.fn() } as unknown as JobsStore;

function renderSidebar(overrides: Record<string, unknown> = {}) {
  const props = {
    active: 'everything' as const,
    collapsed: false,
    showCollapseToggle: true,
    jobs,
    onPastRuns: vi.fn(),
    onOpenJob: vi.fn(),
    onNavigate: vi.fn(),
    onToggleCollapsed: vi.fn(),
    onOpenHelp: vi.fn(),
    ...overrides,
  };
  const view = render(AppSidebar, props);
  return { ...props, rerender: view.rerender, container: view.container, unmount: view.unmount };
}

const primary = () => within(screen.getByRole('navigation', { name: 'Primary' }));

describe('AppSidebar', () => {
  it('calls log out', async () => {
    const onLogout = vi.fn();
    renderSidebar({ onLogout });
    await fireEvent.click(screen.getByRole('button', { name: 'Log out' }));
    expect(onLogout).toHaveBeenCalledOnce();
  });

  it.each([4, 500])('shows a waiting badge of %s', duplicateCount => {
    renderSidebar({ duplicateCount });
    expect(primary().getByRole('button', { name: duplicateCount === 500 ? 'People 500+' : 'People 4' }).textContent).toContain(duplicateCount === 500 ? '500+' : '4');
  });

  it('lists four places with the active one current', () => {
    renderSidebar();
    expect(
      primary()
        .getAllByRole('button')
        .map((b) => b.getAttribute('aria-label')),
    ).toEqual(['Messages', 'People', 'Files', 'Sources']);
    expect(primary().getByRole('button', { name: 'Messages' }).getAttribute('aria-current')).toBe('page');
    expect(primary().getByRole('button', { name: 'Files' }).hasAttribute('aria-current')).toBe(false);
  });

  it('nests saved views under the place they open', async () => {
    const onOpenView = vi.fn();
    const budget = view(1, 'Budget threads');
    renderSidebar({ views: [
      budget, view(2, 'PDF invoices', 'files'),
    ], onOpenView });
    const messages = within(screen.getByRole('list', { name: 'Messages saved views' }));
    const files = within(screen.getByRole('list', { name: 'Files saved views' }));
    expect(messages.getByRole('button', { name: 'Budget threads' })).toBeTruthy();
    expect(messages.queryByRole('button', { name: 'PDF invoices' })).toBeNull();
    expect(files.getByRole('button', { name: 'PDF invoices' })).toBeTruthy();
    await fireEvent.click(messages.getByRole('button', { name: 'Budget threads' }));
    expect(onOpenView).toHaveBeenCalledWith(budget);
  });

  it('keeps full accessible names in the icon rail and hides saved views', () => {
    renderSidebar({ collapsed: true, views: [view(1, 'Budget threads')] });
    expect(screen.getByRole('button', { name: 'Settings' })).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Budget threads' })).toBeNull();
    expect(screen.queryByText('Settings')).toBeNull();
  });

  it('lists running jobs and failures in the status menu and opens their source', async () => {
    const onOpenJob = vi.fn();
    const store = {
      items: [
        { id: 'f', name: 'Work Gmail', state: 'failed', detail: 'Gmail sign-in expired', target: { kind: 'source' } },
        { id: 'r', name: 'CardDAV sync', state: 'running', detail: '', target: { kind: 'status', authority: 'getCardDAVStatus' } },
      ],
      health: 'failed',
      archiveUpgradePending: true,
      loaded: true,
      refresh: vi.fn(),
    } as unknown as JobsStore;
    renderSidebar({ jobs: store, onOpenJob });
    await fireEvent.click(screen.getByRole('button', { name: /Sync status: Needs attention/ }));
    expect(store.refresh).toHaveBeenCalled();
    expect(screen.getByText(/Saved results may be out of date/)).toBeTruthy();
    expect(screen.getByRole('menuitem', { name: /Work Gmail/ }).textContent).toContain('Gmail sign-in expired');
    expect(screen.getByRole('menuitem', { name: /CardDAV sync/ }).textContent).toContain('Running');
    await fireEvent.click(screen.getByRole('menuitem', { name: /Work Gmail/ }));
    expect(onOpenJob).toHaveBeenCalledWith({ kind: 'source' });
  });

  it('keeps focus on the toggle when the parent switches the sidebar to the rail', async () => {
    const { rerender, onToggleCollapsed } = renderSidebar();
    const toggle = screen.getByRole('button', { name: 'Collapse sidebar' });
    toggle.focus();
    await fireEvent.click(toggle);
    expect(onToggleCollapsed).toHaveBeenCalledOnce();
    await rerender({ collapsed: true });
    expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Expand sidebar' }));
  });
});

it.each([
  { state: 'running', processed: 0, detail: 'yesterday' },
  { state: 'running', processed: 42, detail: '42 messages so far · yesterday' },
  { state: 'queued', processed: 0, detail: undefined },
] as const)('shows a $state job with $processed processed messages', async ({ state, processed, detail }) => {
  vi.setSystemTime(new Date('2026-08-31T11:00:00Z'));
  try {
    const items = collectJobs([sourceStatus(state === 'queued' ? { scheduler_queued: true } : {
      active_sync: syncRunStatus({ status: 'running', completed_at: null, messages_processed: processed }),
    })], []);
    const store = { items, health: jobsHealth(items), loaded: true, refresh: vi.fn() } as unknown as JobsStore;
    renderSidebar({ jobs: store });
    const label = state === 'queued' ? 'Queued' : 'Running';
    await fireEvent.click(screen.getByRole('button', { name: `Sync status: ${label}` }));
    const row = within(screen.getByRole('menuitem', { name: /Example archive/ }));
    expect(row.getAllByText(label)).toHaveLength(1);
    if (detail) expect(row.getByText(detail)).toBeDefined();
  } finally {
    vi.useRealTimers();
  }
});

it('shows a saved-view read error above the last rows and offers Retry', async () => {
  const onRetryViews = vi.fn();
  renderSidebar({ views: [view(1, 'Budget')], viewsError: "Couldn't load saved views.", onRetryViews });
  expect(screen.getByRole('alert').textContent).toContain("Couldn't load saved views.");
  expect(screen.getByRole('button', { name: 'Budget' })).toBeTruthy();
  await fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
  expect(onRetryViews).toHaveBeenCalledOnce();
});

it.each([['unavailable', 'Loading'], ['running', 'Running'], ['failed', 'Needs attention']])('shows %s health before the first job status fetch as %s', (health, label) => {
  renderSidebar({ jobs: { ...jobs, loaded: false, health } });
  expect(screen.getByRole('button', { name: `Sync status: ${label}` })).toBeTruthy();
});

it('Sync status typeahead keeps page shortcuts suspended', async () => {
  const detachShortcuts = initShortcuts();
  const pageShortcut = vi.fn();
  const unregister = appShortcuts.register('v', pageShortcut);
  const rendered = renderSidebar({ jobs: { ...jobs, health: 'running', items: [
    { id: 'visual', name: 'Visual embedding', state: 'running', detail: '', target: { kind: 'status', authority: 'getVisualAttachmentStatus' } },
  ] } });
  try {
    await fireEvent.click(screen.getByRole('button', { name: 'Sync status: Running' }));
    const first = (await screen.findAllByRole('menuitem'))[0]!;
    first.focus();
    await fireEvent.keyDown(first, { key: 'v' });
    expect(pageShortcut).not.toHaveBeenCalled();
    expect(screen.getByRole('menu').contains(document.activeElement)).toBe(true);
  } finally {
    rendered.unmount();
    unregister();
    detachShortcuts();
  }
});

it.each(['succeeds', 'fails', 'is cancelled'])('shows a mail-file import in the status menu and rereads jobs when it %s', async outcome => {
  const broken = sourceStatus({ display_name: 'Work Gmail', scheduler_last_error: 'Token expired' });
  let sources = [broken];
  let finish!: (event: string) => void;
  let release!: () => void;
  let jobStatus: Promise<void> | undefined;
  const client = createAPIClient(async input => {
    const request = input as Request;
    const path = new URL(request.url).pathname;
    if (path.includes('/sources')) return Response.json({ sources });
    if (path === '/api/v1/cli/run') return new Response(new ReadableStream({
      start(controller) {
        finish = event => { controller.enqueue(new TextEncoder().encode(`${event}\n`)); controller.close(); };
        request.signal.addEventListener('abort', () => controller.error(new DOMException('Aborted', 'AbortError')));
      },
    }));
    await jobStatus;
    return Response.json({ lanes: operationLanes() });
  });
  const operations = new OperationsController(client);
  const store = new JobsStore(client, operations);
  try {
    renderSidebar({ jobs: store });
    render(ImportMailFile, { client });
    await fireEvent.input(screen.getByLabelText('File location'), { target: { value: '"C:\\mail\\sample.mbox"' } });
    await fireEvent.input(screen.getByLabelText('Email address'), { target: { value: 'reader@example.com' } });
    await fireEvent.click(screen.getByRole('button', { name: 'Import' }));
    await fireEvent.click(screen.getByRole('button', { name: /Sync status/ }));
    expect(await screen.findByRole('menuitem', { name: /Importing sample\.mbox/ })).toBeTruthy();
    expect(await screen.findByRole('menuitem', { name: /Work Gmail/ })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Sync status: Needs attention' })).toBeTruthy();
    await waitFor(() => expect(store.loaded).toBe(true));

    // The source status must update even while the operation read is still pending.
    jobStatus = new Promise<void>(resolve => { release = resolve; });
    sources = [broken, sourceStatus({ id: 2, display_name: 'Imported mail', scheduler_last_error: 'Disk full' })];
    await waitFor(() => expect(finish).toBeDefined());
    if (outcome === 'is cancelled') mailFileImport.cancel();
    else finish(outcome === 'succeeds' ? '{"type":"complete"}' : '{"type":"failed","error":"exit status 1"}');

    expect(await screen.findByRole('menuitem', { name: /Imported mail/ })).toBeTruthy();
    expect(screen.queryByRole('menuitem', { name: /Importing sample\.mbox/ })).toBeNull();
  } finally {
    release?.();
    await resetMailFileImport();
    store.dispose();
    operations.destroy();
  }
});
