import { lane, lanes } from './test/operations';
import canonical from '../tests/e2e/fixtures/operations-public.json';
import type { OperationRunsResponse } from './lib/api/generated/models';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { afterEach, expect, it } from 'vitest';

import App from './App.svelte';
import { createSessionController } from './lib/api/session.svelte';
import { jobLane, sourceStatus, syncRunStatus } from './lib/jobs/fixtures.test-support';
import { openImportStream, resetMailFileImport } from './lib/sources/mail-file-import.test-support';

function sessionFor(handle: (request: Request, path: string) => Promise<Response | undefined> | Response | undefined) {
  return createSessionController(async input => {
    const request = input instanceof Request ? input : new Request(input);
    const path = new URL(request.url).pathname;
    const response = await handle(request, path);
    if (response) return response;
    if (path === '/api/session') return Response.json({ auth_mode: 'loopback', https: false });
    if (path === '/api/v1/settings') return Response.json({ settings: [], pending_restart: false });
    if (path === '/api/v1/saved-views') return Response.json({ saved_views: [] });
    if (path === '/api/v1/sources/status') return Response.json({ sources: [] });
    if (path === '/api/v1/operations/status') return Response.json({ lanes: lanes() });
    if (path === '/api/v1/telemetry/events') return Response.json({ status: 'disabled' }, { status: 202 });
    return Response.json({}, { status: 404 });
  });
}

afterEach(async () => {
  await resetMailFileImport();
  cleanup();
  window.history.replaceState(null, '', '/');
});

it.each([
  { workspace: 'Settings Contacts', url: '/?workspace=settings', action: 'Sync now', contacts: true, build: false },
  { workspace: 'Sources', url: '/?workspace=sources', action: 'Sync now Example archive', contacts: false, build: false },
  { workspace: 'Settings Overview', url: '/?workspace=settings', action: 'Build index, Search by meaning', contacts: false, build: true },
  { workspace: 'Messages', url: '/?workspace=everything&mode=hybrid', action: 'Build index', contacts: false, build: true },
])('refreshes shell status after an action in $workspace', async ({ workspace, url, action, contacts, build }) => {
  window.history.replaceState(null, '', url);
  let completed = false;
  const cardDAVStatus = {
    configured: true, available: true, credential_configured: true,
    enabled: true, scheduled: false, schedule: '',
  };
  const session = sessionFor((request, path) => {
    if (path === '/api/v1/operations/status') {
      return Response.json({ lanes: completed ? lanes(...(contacts ? [lane('carddav_sync', { latest: (canonical as OperationRunsResponse).runs.find(run => run.kind === 'carddav_sync') })] : build ? [jobLane('message_embedding')] : [])) : lanes() });
    }
    if (path === '/api/v1/sources/status') return Response.json({ sources: [sourceStatus(completed && workspace === 'Sources' ? {
      latest_sync: syncRunStatus({ status: 'failed', error_message: 'Source sync failed' }),
    } : {})] });
    if (path === '/api/v1/carddav/connections') return Response.json({ connections: [{ connection: 'default', status: cardDAVStatus }] });
    if (path === '/api/v1/carddav/status') return Response.json(cardDAVStatus);
    if (path === '/api/v1/carddav/books') return Response.json({ books: [] });
    if (path === '/api/v1/carddav/runs') return Response.json({ runs: [] });
    if (path === '/api/v1/carddav/conflicts') return Response.json({ conflicts: [] });
    if (path === '/api/v1/search/coverage') return Response.json({
      eligible_count: 10, embedded_count: completed && workspace !== 'Messages' ? 10 : 0,
      percentage: completed && workspace !== 'Messages' ? 100 : 0, cache_revision: 'cache-1',
      status: completed && workspace !== 'Messages' ? 'ready' : 'unavailable', actions: completed ? [] : ['build_index'],
    });
    if (request.method === 'POST' && path === '/api/v1/carddav/sync') {
      completed = true;
      return Response.json({ status: 'failed', connections: [{ connection: 'default', status: 'failed' }] });
    }
    if (request.method === 'POST' && path === '/api/v1/sync/archive%40example.com') {
      completed = true;
      return Response.json({ message: 'accepted' }, { status: 202 });
    }
    if (request.method === 'POST' && path === '/api/v1/cli/run') {
      completed = true;
      return new Response('{"type":"complete","error":"Embedding endpoint failed"}\n');
    }
  });
  render(App, { session });
  await screen.findByRole('button', { name: 'Sync status: Idle' });
  if (contacts) await fireEvent.click(await screen.findByRole('button', { name: 'Contacts' }));
  const trigger = await screen.findByRole('button', { name: action });
  await waitFor(() => expect(trigger.matches(':disabled')).toBe(false));
  await fireEvent.click(trigger);
  if (build) await fireEvent.click(screen.getByRole('button', { name: 'Confirm full rebuild' }));
  await screen.findByRole('button', { name: 'Sync status: Needs attention' });
});

it.each([
  { outcome: 'succeeds', failing: false }, { outcome: 'fails', failing: false }, { outcome: 'is cancelled', failing: false },
  { outcome: 'succeeds', failing: true }, { outcome: 'fails', failing: true }, { outcome: 'is cancelled', failing: true },
])('shows a mail-file import in the sidebar on every page until it $outcome (another source failing: $failing)', async ({ outcome, failing }) => {
  window.history.replaceState(null, '', '/?workspace=sources');
  const other = sourceStatus(failing ? { latest_sync: syncRunStatus({ status: 'failed', error_message: 'Source sync failed' }) } : {});
  const imported = sourceStatus({ id: 2, identifier: 'reader@example.com', display_name: 'Imported mail', source_type: 'mbox', scheduled: false, sync_unavailable_reason: 'source_not_schedulable' });
  let ended = false, sourceReads = 0;
  let finish: ((event: string) => void) | undefined;
  const session = sessionFor((request, path) => {
    if (path === '/api/v1/sources/status') { sourceReads++; return Response.json({ sources: ended ? [other, imported] : [other] }); }
    if (request.method === 'POST' && path === '/api/v1/cli/run') {
      const stream = openImportStream(request);
      finish = stream.finish;
      request.signal.addEventListener('abort', () => { ended = true; });
      return stream.response;
    }
  });
  const idle = failing ? 'Needs attention' : 'Idle';
  const openMenu = async () => {
    await fireEvent.click(screen.getByRole('button', { name: /^Sync status: / }));
    return within(await screen.findByRole('menu', { name: 'Running jobs and failures' }));
  };
  render(App, { session });
  await screen.findByRole('button', { name: `Sync status: ${idle}` });

  await fireEvent.click(await screen.findByRole('button', { name: 'Add source…' }));
  await fireEvent.input(await screen.findByLabelText('File location'), { target: { value: '/mail/sample.mbox' } });
  await fireEvent.input(screen.getByLabelText('Email address'), { target: { value: 'reader@example.com' } });
  await fireEvent.click(screen.getByRole('button', { name: 'Import' }));
  await screen.findByRole('button', { name: `Sync status: ${failing ? 'Needs attention' : 'Running'}` });
  let menu = await openMenu();
  menu.getByRole('menuitem', { name: /Importing sample\.mbox/ });
  if (failing) menu.getByRole('menuitem', { name: /Example archive/ });
  await waitFor(() => expect(finish).toBeDefined());
  const readsBeforeEnd = sourceReads;

  if (outcome === 'is cancelled') {
    // The import's row leads back to Sources, where its notice cancels it.
    await fireEvent.click(menu.getByRole('menuitem', { name: /Importing sample\.mbox/ }));
    await fireEvent.click(await screen.findByRole('button', { name: 'Cancel' }));
  } else {
    await fireEvent.keyDown(document.activeElement ?? document.body, { key: 'Escape' });
    await fireEvent.click(within(screen.getByRole('navigation', { name: 'Primary' })).getByRole('button', { name: 'Messages' }));
    await screen.findByRole('main', { name: 'Messages' });
    ended = true;
    finish!(outcome === 'succeeds' ? '{"type":"complete"}' : '{"type":"failed","error":"exit status 1"}');
  }
  await screen.findByRole('button', { name: `Sync status: ${idle}` });
  await waitFor(() => expect(sourceReads).toBeGreaterThan(readsBeforeEnd));
  if (outcome !== 'is cancelled') expect(screen.getByRole('main', { name: 'Messages' })).toBeDefined();
  menu = await openMenu();
  await waitFor(() => expect(menu.queryByRole('menuitem', { name: /Importing/ })).toBeNull());
  expect(menu.queryByRole('menuitem', { name: /Example archive/ }) !== null).toBe(failing);
});
