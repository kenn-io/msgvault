import { expect, it, vi } from 'vitest';
import { lanes as operationLanes } from '../../test/operations';
import { createAPIClient } from '../api/client';
import { JobsStore } from './jobs.svelte';
import { jobLane, sourceStatus, syncRunStatus } from './fixtures.test-support';
import canonical from '../../../tests/e2e/fixtures/operations-public.json';
import type { OperationRunSummary } from '../api/generated/models';
import { OperationsController } from '../operations/controller.svelte';
import { mailFileImport } from '../sources/mail-file-import.svelte';
import { openImportStream, resetMailFileImport } from '../sources/mail-file-import.test-support';

const active = canonical.runs.find(run => run.kind === 'visual_embedding') as OperationRunSummary;
const knownJobs = [
  { name: 'failures', sources: [sourceStatus({ scheduler_last_error: 'Token expired' })], lanes: [jobLane('person_embedding')], details: ['Token expired', 'Upstream operation failed.'], health: 'failed' },
  { name: 'running work', sources: [], lanes: [jobLane('visual_embedding', { active, latest: active })], details: [''], health: 'running' },
];

it.each(knownJobs.flatMap(fixture => ['sources', 'operations', 'history'].map(failedEndpoint => ({ ...fixture, failedEndpoint }))))('keeps known $name when $failedEndpoint cannot refresh', async ({ sources, lanes, details, health, failedEndpoint }) => {
  let failing = false;
  const client = createAPIClient(async input => {
    const path = new URL(input instanceof Request ? input.url : String(input)).pathname;
    const source = path.includes('/sources');
    if (failing && failedEndpoint !== 'history' && source === (failedEndpoint === 'sources')) return Response.json({}, { status: 500 });
    return Response.json(source ? { sources } : { lanes: operationLanes(...lanes.map(lane => failing && failedEndpoint === 'history' ? { ...lane, active: undefined, latest: undefined, history_availability: 'unavailable' as const, unavailable_code: `${lane.kind}_history_unavailable` } : lane)) });
  });
  const operations = new OperationsController(client);
  const store = new JobsStore(client, operations);
  await store.refresh();
  expect(store.items.map(item => item.detail)).toEqual(details);
  const targets = store.items.map(item => item.target);
  failing = true;
  if (failedEndpoint === 'history') await operations.refreshStatus();
  else await store.refresh();
  expect(store.items.map(item => item.detail)).toEqual(details);
  expect(store.health).toBe(health);
  expect(store.items.map(item => item.target)).toEqual(targets);
  expect(store.error).toBe('Unable to refresh all job status.');
  failing = false;
  await store.refresh();
  expect(store.error).toBeUndefined();
  store.dispose();
  operations.destroy();
});

it.each([true, false])('reports unavailable history only for configured lanes, configured=%s', async configured => {
  const client = createAPIClient(async input => {
    const path = new URL(input instanceof Request ? input.url : String(input)).pathname;
    return Response.json(path.includes('/sources') ? { sources: [] } : { lanes: operationLanes(jobLane('person_embedding', { configured, latest: undefined, history_availability: 'unavailable', unavailable_code: 'person_embedding_history_unavailable' })) });
  });
  const operations = new OperationsController(client);
  const store = new JobsStore(client, operations);
  await store.refresh();
  expect(store.health).toBe(configured ? 'unavailable' : 'ok');
  expect(Boolean(store.error)).toBe(configured);
  store.dispose();
  operations.destroy();
});

it('discards a held source observation after a newer refresh', async () => {
  let changed = false;
  let hold = false;
  let release!: () => void;
  let captured!: () => void;
  let oldSnapshot!: Response;
  const capturedStatus = new Promise<void>(resolve => { captured = resolve; });
  const gate = new Promise<void>(resolve => { release = resolve; });
  const client = createAPIClient(async input => {
    const source = new URL((input as Request).url).pathname.includes('/sources');
    const snapshot = Response.json(source ? { sources: [sourceStatus({
      active_sync: changed ? syncRunStatus({ status: 'running', completed_at: null }) : null,
      can_sync: !changed, sync_unavailable_reason: changed ? 'sync_already_running' : undefined,
    })] } : { lanes: operationLanes() });
    if (hold && source) { hold = false; oldSnapshot = snapshot; captured(); await gate; }
    return snapshot;
  });
  const operations = new OperationsController(client);
  const store = new JobsStore(client, operations);
  try {
    await store.refresh();
    expect(store.health).toBe('ok');
    hold = true;
    const stale = store.refresh();
    await capturedStatus;
    changed = true;
    await store.refresh();
    expect(store.health).toBe('running');
    release();
    await stale;
    expect(oldSnapshot.bodyUsed).toBe(true);
    expect(store.health).toBe('running');
  } finally {
    release();
    store.dispose();
    operations.destroy();
  }
});

it('offers source setup only after a successful empty source read and keeps it through refresh failures', async () => {
  let sources: ReturnType<typeof sourceStatus>[] = [];
  let failing = true;
  const client = createAPIClient(async input => {
    const path = new URL(input instanceof Request ? input.url : String(input)).pathname;
    if (path.includes('/sources')) return failing ? Response.json({}, { status: 500 }) : Response.json({ sources });
    return Response.json({ lanes: operationLanes() });
  });
  const operations = new OperationsController(client);
  const store = new JobsStore(client, operations);
  try {
    expect(store.noSources).toBe(false);
    await store.refresh();
    expect(store.noSources).toBe(false);
    failing = false;
    await store.refresh();
    expect(store.noSources).toBe(true);
    failing = true;
    await store.refresh();
    expect(store.noSources).toBe(true);
    expect(store.error).toBe('Unable to refresh all job status.');
    failing = false;
    sources = [sourceStatus()];
    await store.refresh();
    expect(store.noSources).toBe(false);
    failing = true;
    await store.refresh();
    expect(store.noSources).toBe(false);
    failing = false;
    sources = [];
    await store.refresh();
    expect(store.noSources).toBe(true);
  } finally {
    store.dispose();
    operations.destroy();
  }
});

it('tracks the archive upgrade across source refreshes', async () => {
  let upgrade = 'pending';
  let sourceFails = false;
  const client = createAPIClient(async input => {
    const path = new URL(input instanceof Request ? input.url : String(input)).pathname;
    if (path.includes('/sources')) {
      if (sourceFails) throw new Error('network failure');
      return Response.json({ sources: [sourceStatus({ scheduler_last_error: 'Token expired' })] }, { headers: upgrade ? { 'X-Msgvault-Archive-Upgrade': upgrade } : {} });
    }
    return Response.json({ lanes: operationLanes() });
  });
  const operations = new OperationsController(client);
  const store = new JobsStore(client, operations);
  try {
    await store.refresh();
    expect(store.archiveUpgradePending).toBe(true);
    sourceFails = true;
    await store.refresh();
    expect(store.archiveUpgradePending).toBe(true);
    sourceFails = false;
    upgrade = '';
    await store.refresh();
    expect(store.archiveUpgradePending).toBe(false);
  } finally { store.dispose(); operations.destroy(); }
});

it.each(['succeeds', 'fails', 'is cancelled'])('lists a running mail-file import and rereads jobs when it %s', async outcome => {
  let sources: ReturnType<typeof sourceStatus>[] = [];
  let finish!: (event: string) => void;
  let release!: () => void;
  let jobStatus: Promise<void> | undefined;
  const client = createAPIClient(async input => {
    const request = input as Request;
    const path = new URL(request.url).pathname;
    if (path.includes('/sources')) return Response.json({ sources });
    if (path === '/api/v1/cli/run') {
      const stream = openImportStream(request);
      finish = stream.finish;
      return stream.response;
    }
    await jobStatus;
    return Response.json({ lanes: operationLanes() });
  });
  const operations = new OperationsController(client);
  const store = new JobsStore(client, operations);
  try {
    await store.refresh();
    mailFileImport.path = '/mail/sample.mbox';
    mailFileImport.email = 'reader@example.com';
    void mailFileImport.start(client);
    expect(store.items.map(item => item.name)).toEqual(['Importing sample.mbox']);

    // The source status must update even while the operation read is still pending.
    jobStatus = new Promise<void>(resolve => { release = resolve; });
    sources = [sourceStatus({ id: 2, source_type: 'mbox', display_name: 'Imported mail', scheduled: false, sync_unavailable_reason: 'source_not_schedulable' })];
    await vi.waitFor(() => expect(finish).toBeDefined());
    if (outcome === 'is cancelled') mailFileImport.cancel();
    else finish(outcome === 'succeeds' ? '{"type":"complete"}' : '{"type":"failed","error":"exit status 1"}');

    await vi.waitFor(() => expect(store.sources.get('2')?.displayName).toBe('Imported mail'));
    expect(store.items).toEqual([]);
  } finally {
    release?.();
    await resetMailFileImport();
    store.dispose();
    operations.destroy();
  }
});
