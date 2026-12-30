import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import SettingsWorkspace from './SettingsWorkspace.svelte';
import { createAPIClient } from '../../api/client';
import { OperationsController } from '../../operations/controller.svelte';
import { embeddingStatus, lane, lanes, visualStatus } from '../../../test/operations';
import { chooseSelectOption } from '../../../test/kit-ui';

type Setting = Record<string, unknown>;

const providerDefaults = {
  allowed_identifiers: [], target_keys: [], allow_sensitive_targets: false,
  retention_posture: '', training_posture: '', refresh_interval: '24h', request_timeout: '30s',
  poll_interval: '1s', max_job_age: '1h', max_retries: 2, max_requests_per_run: 10, max_requests_per_day: 100,
  num_results: 1, mode: 'people'
};
const primaryProvider = { ...providerDefaults, name: 'primary', kind: 'exa', enabled: false, endpoint: 'https://provider.example.test', credential_id: 'people.enrichment/primary', credential: { configured: false, source: 'none' } };
const inferenceProfile = {
  name: 'primary', preset_id: 'openrouter', protocol: 'openai-chat', model: 'model-one', endpoint: 'https://provider.example.test/v1',
  credential_source: 'stored', credential_configured: true, credential_revision: '"key-a"', checked: false,
  consent_active: false, fingerprint: 'fingerprint-primary', selected: false, output_mode: 'strict_schema',
  allowed_sources: ['conversation_text'], source_since: '2025-01-01', allow_sensitive: true,
  retention_posture: 'No retention', training_posture: 'No training'
};

function typed(value: unknown): Record<string, unknown> {
  if (typeof value === 'boolean') return { boolean: value };
  if (typeof value === 'number') return Number.isInteger(value) ? { integer: value } : { number: value };
  if (Array.isArray(value)) return { strings: value };
  return { string: value };
}

function setting(key: string, group: string, kind: string, value: unknown, extra: Setting = {}): Setting {
  return {
    key, group, kind, label: key, restart_required: true,
    value: value === undefined ? undefined : typed(value), ...extra
  };
}

function settingsDoc(overrides: Setting = {}) {
  return {
    groups: [{ id: 'browser', label: 'Browser' }, { id: 'server', label: 'Server' }, { id: 'archive', label: 'Archive' }, { id: 'deletion', label: 'Deletion' }, { id: 'integrations', label: 'Integrations' }, { id: 'enrichment', label: 'People lookups' }, { id: 'sources', label: 'Sources' }, { id: 'attachments', label: 'Attachments' }, { id: 'search', label: 'Search', sections: [
      { id: 'people', label: 'Person embeddings', description: 'Sends consented person fields to the text embedding provider.' },
      { id: 'visual', label: 'Visual attachment search', description: 'Hosted providers receive your images. The built-in model keeps them on your server. Semantic search must also be on.' }
    ] }],
    settings: [
      setting('web.default_search_mode', 'browser', 'string', 'full_text', {
        label: 'Default search mode', restart_required: false, options: ['full_text', 'semantic', 'hybrid'] }),
      setting('server.api_port', 'server', 'integer', 0, { label: 'API port', read_only: true, validation: { off: { value: '0', label: 'The daemon reuses the last automatic port if available' } } }),
      setting('server.bind_addr', 'server', 'string', '127.0.0.1', { label: 'Bind address', read_only: true }),
      setting('server.api_key', 'server', 'secret', undefined, {
        label: 'API key', read_only: true, secret: { configured: true, source: 'environment', hint: 'abc…xyz' } }),
      setting('server.daemon_idle_timeout', 'server', 'string', '20m0s', { label: 'Idle timeout' }),
      setting('log.sql_trace', 'server', 'boolean', false, { label: 'Trace every SQL statement' }),
      setting('activity.timezone', 'archive', 'string', 'UTC', { label: 'Timezone' }),
      setting('deletion.remote_enabled', 'deletion', 'boolean', false, { label: 'Allow deletion from the source server', restart_required: false }),
      setting('analytics.builder_threads', 'archive', 'integer', 4, { label: 'Builder threads' }),
      setting('sync.rate_limit_qps', 'sources', 'integer', 5, { label: 'Requests per second' }),
      setting('vector.enabled', 'search', 'boolean', false, { label: 'Semantic search' }),
      setting('vector.embeddings.endpoint', 'search', 'string', '', { label: 'Text embedding endpoint' }),
      setting('vector.embeddings.model', 'search', 'string', '', { label: 'Text embedding model' }),
      setting('vector.embeddings.api_key', 'search', 'secret', undefined, {
        label: 'Text embedding API key', credential_id: 'vector.embeddings', restart_required: true,
        secret: { configured: false, source: 'none' } }),
      setting('vector.search.rrf_k', 'search', 'integer', 60, { label: 'RRF constant' }),
      setting('integrations.kata.enabled', 'integrations', 'boolean', false, { label: 'Kata person agendas' }),
      setting('integrations.kata.api_key', 'integrations', 'secret', undefined, {
        label: 'Kata API key', secret: { configured: false, source: 'none' } }),
      setting('integrations.tasks.enabled', 'integrations', 'boolean', true, { label: 'Task integration' }),
      setting('beeper.schedule', 'sources', 'string', '', { label: 'Beeper schedule' }),
      setting('discord.media', 'attachments', 'boolean', true, { label: 'Download Discord attachments' }),
      setting('people.enrichment.enabled', 'enrichment', 'boolean', false, { label: 'Enable person enrichment' }),
    ],
    person_enrichment_providers: [],
    credential_etag: '"credential-a"',
    pending_restart: false,
    instance_id: 'first',
    ...overrides
  };
}

interface Seen { method: string; path: string; ifMatch: string | null; query?: string; body?: unknown }

function fixture(doc: ReturnType<typeof settingsDoc> = settingsDoc(), extra?: (request: Request) => Response | undefined | Promise<Response | undefined>) {
  const seen: Seen[] = [];
  let etag = 1;
  const client = createAPIClient(vi.fn<typeof fetch>(async (input) => {
    const request = input as Request;
    const path = new URL(request.url).pathname;
    const body = request.body ? await request.clone().json() : undefined;
    seen.push({ method: request.method, path, query: new URL(request.url).search, ifMatch: request.headers.get('If-Match'), body });
    const custom = await extra?.(request);
    if (custom) return custom;
    if (path === '/api/v1/person-fact-targets') return Response.json({ targets: [{ key: '2068efb0-9808-498b-ac3a-8e0a87d4513a', universal_id: '2068efb0-9808-498b-ac3a-8e0a87d4513a', kind: 'attribute', slug: 'location', sensitive: false, description: 'Location' }] });
    if (path === '/api/v1/settings' && request.method === 'GET') {
      return Response.json(doc, { headers: { ETag: `"s${etag}"`, 'Credential-ETag': '"credential-a"' } });
    }
    if (path === '/api/v1/settings' && request.method === 'PATCH') {
      for (const update of (body as { updates: { key: string; value?: Record<string, unknown> }[] }).updates) {
        const target = (doc.settings as Setting[]).find((candidate) => candidate.key === update.key);
        if (target) {
          if (update.value) target.value = update.value;
          if (target.restart_required) doc.pending_restart = true;
        }
      }
      etag += 1;
      return Response.json(doc, { headers: { ETag: `"s${etag}"` } });
    }
    if (path.startsWith('/api/v1/settings/person-enrichment/providers/') && request.method === 'PUT') {
      doc.person_enrichment_providers = (doc.person_enrichment_providers as Record<string, unknown>[]).map(provider => path.endsWith('/' + provider.name) ? { ...provider, ...body as object } : provider) as never[];
      etag += 1;
      return Response.json(doc, { headers: { ETag: `"s${etag}"` } });
    }
    if (path.startsWith('/api/v1/settings/provider-credentials/')) {
      const credentialID = decodeURIComponent(path.split('/').at(-1)!);
      return Response.json(
        { credential_id: credentialID, state: { configured: true, source: 'stored', hint: '•••' }, pending_restart: credentialID.startsWith('vector.') },
        { headers: { ETag: '"credential-b"' } }
      );
    }
    if (path === '/api/v1/operations/status') return Response.json({ lanes: lanes() });
    if (path === '/api/v1/relationship-types') return Response.json({ relationship_types: [] });
    if (path === '/api/v1/attribute-definitions') return Response.json({ definitions: [] });
    if (path.startsWith('/api/v1/carddav')) {
      if (path.endsWith('/connections')) return Response.json({ connections: [] });
      if (path.endsWith('/status')) {
        return Response.json({ configured: false, available: false, credential_configured: false, enabled: false,
          scheduled: false, schedule: '' });
      }
      if (path.endsWith('/books')) return Response.json({ books: [] });
      if (path.endsWith('/runs')) return Response.json({ runs: [] });
      return Response.json({ conflicts: [] });
    }
    // A working custom provider.
    if (path === '/api/v1/embeddings/local') return Response.json({ enabled: true, provider: 'configured', phase: 'idle', running: false });
    if (path.includes('/embeddings/status')) return Response.json({}, { status: 503 });
    if (path.includes('/multimodal/status')) return Response.json({}, { status: 503 });
    if (path.includes('/settings/people-inference')) {
      return Response.json({ profiles: [], configured_enabled: false, running_enabled: false, pending_restart: false },
        { headers: { ETag: '"p1"' } });
    }
    return Response.json({}, { status: 404 });
  }));
  const operationsController = new OperationsController(client);
  controllers.push(operationsController);
  void operationsController.refreshStatus();
  return { client, seen, operationsController, onStatusChange: () => void operationsController.refreshStatus(true) };
}

const controllers: OperationsController[] = [];
beforeEach(() => {
  // Settings tests exercise edits and saves, not the host's full IANA catalog.
  // kit-ui measures every zone label when sizing the picker.
  const supportedValuesOf = Intl.supportedValuesOf;
  vi.spyOn(Intl, 'supportedValuesOf').mockImplementation(key =>
    key === 'timeZone' ? ['America/New_York', 'Europe/Berlin'] : supportedValuesOf(key)
  );
});
afterEach(() => {
  controllers.splice(0).forEach(controller => controller.destroy());
  vi.useRealTimers();
  vi.restoreAllMocks();
});

it('shows the restart cue before saving only while a restart-required draft is pending', async () => {
  const doc = settingsDoc();
  doc.settings.push(setting('log.enabled', 'server', 'boolean', false, { restart_required: true }));
  const { client, operationsController, onStatusChange, seen } = fixture(doc);
  render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'browser' });
  await chooseSelectOption(await screen.findByLabelText('Search opens in'), 'Best match');
  const footer = screen.getByText('1 unsaved change').parentElement!;
  expect(within(footer).queryByText('Restart required after saving.')).toBeNull();
  await fireEvent.click(screen.getByRole('button', { name: 'Advanced' }));
  await fireEvent.click(await screen.findByRole('switch', { name: 'Keep logs' }));
  expect(within(footer).getByText('Restart required after saving.')).toBeDefined();
  expect(within(footer).getByText('2 unsaved changes.')).toBeDefined();
  expect(seen.some(request => request.method === 'PATCH')).toBe(false);
  await fireEvent.click(screen.getByRole('switch', { name: 'Keep logs' }));
  expect(within(footer).queryByText('Restart required after saving.')).toBeNull();
  expect(within(footer).getByText('1 unsaved change')).toBeDefined();
});

it('shows restart guidance after saving a restart-required setting', async () => {
  const doc = settingsDoc();
  doc.settings.push(setting('log.enabled', 'server', 'boolean', false, { restart_required: true }));
  const { client, operationsController, onStatusChange } = fixture(doc);
  render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'advanced' });
  await fireEvent.click(await screen.findByRole('switch', { name: 'Keep logs' }));
  await fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
  await screen.findByText(/Restart pending/);
});

it.each([
  ['downloading', 'indexing'],
  ['downloading', 'idle'],
  ['idle', 'indexing'],
] as const)('defers local search transition from %s to %s during a provider save', async (start, phase) => {
  vi.useFakeTimers();
  let finishWrite!: () => void;
  let finishStatus!: () => void;
  const write = new Promise<void>(resolve => { finishWrite = resolve; });
  const status = new Promise<void>(resolve => { finishStatus = resolve; });
  let localReads = 0;
  const { client, operationsController, onStatusChange, seen } = fixture(settingsDoc({ person_enrichment_providers: [primaryProvider] }), async request => {
    const path = new URL(request.url).pathname;
    if (path === '/api/v1/embeddings/local' && request.method === 'POST') return Response.json(localStatus({}), { status: 202 });
    if (path === '/api/v1/embeddings/local') {
      if (++localReads === 1) return Response.json(start === 'idle' ? localStatus({}) : localStatus({ phase: start, running: true }));
      await status;
      return Response.json(localStatus({ enabled: true, provider: 'builtin', phase, running: phase === 'indexing' }));
    }
    if (path.endsWith('/providers/primary') && request.method === 'PUT') await write;
    return undefined;
  });
  const view = render(SettingsWorkspace, { client, operationsController, onStatusChange, category: start === 'idle' ? 'search' : 'people_catalog' });
  await act(async () => { await vi.advanceTimersByTimeAsync(0); });
  if (start === 'idle') {
    await fireEvent.click(screen.getByRole('button', { name: 'Turn on' }));
    await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    await view.rerender({ category: 'people_catalog' });
  }
  await fireEvent.click(screen.getByRole('button', { name: 'Save primary provider' }));
  try {
    await act(async () => { if (start === 'idle') await vi.advanceTimersByTimeAsync(0); else await vi.runOnlyPendingTimersAsync(); });
    expect(seen.some(request => request.method === 'PUT')).toBe(true);
    const reads = seen.filter(request => request.path === '/api/v1/settings' && request.method === 'GET').length;
    await act(async () => { finishStatus(); await status; });
    await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    expect(seen.filter(request => request.path === '/api/v1/settings' && request.method === 'GET')).toHaveLength(reads);
    await act(async () => { finishWrite(); await write; await vi.advanceTimersByTimeAsync(0); });
    const afterSave = seen.filter(request => request.path === '/api/v1/settings' && request.method === 'GET').length;
    await act(async () => { await vi.runOnlyPendingTimersAsync(); });
    expect(seen.filter(request => request.path === '/api/v1/settings' && request.method === 'GET')).toHaveLength(afterSave + 1);
  } finally {
    finishStatus();
    finishWrite();
    vi.useRealTimers();
  }
});

it.each([
  [true, false, 'advanced'],
  [false, true, 'advanced'],
  [true, true, 'people_catalog'],
  [false, false, 'people_catalog']
])('renders restart guidance for settings %s and inference %s in %s', async (settingsPending, inferencePending, category) => {
  const { client, operationsController, onStatusChange, seen } = fixture(settingsDoc({ pending_restart: settingsPending }), request => {
    if (new URL(request.url).pathname.includes('/settings/people-inference')) {
      return Response.json({ profiles: [], configured_enabled: true, running_enabled: true, running_name: 'previous', pending_restart: inferencePending }, { headers: { ETag: '"p1"' } });
    }
  });
  render(SettingsWorkspace, { client, operationsController, onStatusChange, category });
  await waitFor(() => expect(seen.some(request => request.path.includes('/settings/people-inference'))).toBe(true));
  if (inferencePending && category === 'people_catalog') await screen.findByText(/running daemon still uses/);
  if (!settingsPending && !inferencePending) {
    await screen.findByText('Add a profile');
    expect(screen.queryByRole('button', { name: 'Restart now' })).toBeNull();
    return;
  }
  const button = await screen.findByRole('button', { name: 'Restart now' });
  const notice = button.closest('[role="status"]')!;
  expect(notice.getAttribute('data-tone')).toBe('warning');
  if (settingsPending && !inferencePending) {
    expect(notice.textContent).toContain('Restart pending.');
  }
});

it('requires saving or discarding a draft before restart', async () => {
  const { client, operationsController, onStatusChange } = fixture(settingsDoc({ pending_restart: true }));
  const view = render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'advanced' });
  const field = await screen.findByLabelText('Stop when idle after');
  await fireEvent.input(field, { target: { value: '15m' } });
  expect(screen.queryByRole('button', { name: 'Restart now' })).toBeNull();
  expect(screen.getByText(/Save or discard your unsaved changes first/)).toBeDefined();
  await fireEvent.click(screen.getByRole('button', { name: 'Discard' }));
  expect(screen.getByRole('button', { name: 'Restart now' })).toBeDefined();
  view.unmount();

  const contact = fixture(settingsDoc({ pending_restart: true }), async request => {
    const path = new URL(request.url).pathname;
    if (path === '/api/v1/carddav/status') return Response.json({ configured: false, available: false, credential_configured: false, enabled: false, scheduled: false, schedule: '' });
  });
  render(SettingsWorkspace, { ...contact, category: 'carddav' });
  await fireEvent.input(await screen.findByLabelText('Base URL'), { target: { value: 'https://contacts.example.test/' } });
  expect(screen.queryByRole('button', { name: 'Restart now' })).toBeNull();
  expect(screen.getByText(/Save or discard your unsaved changes first/)).toBeDefined();
});

it('shows restart errors and keeps fields locked during the request', async () => {
  let reads = 0;
  let finish!: (response: Response) => void;
  const { client, operationsController, onStatusChange, seen } = fixture(settingsDoc({ pending_restart: true }), request => {
    const path = new URL(request.url).pathname;
    if (path === '/api/v1/settings' && request.method === 'GET' && ++reads === 2) return Response.json({ message: 'Settings unavailable' }, { status: 503 });
    if (path === '/api/v1/daemon/restart') return new Promise<Response>(resolve => { finish = resolve; });
  });
  render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'advanced' });
  const field = await screen.findByLabelText('Stop when idle after');
  await fireEvent.click(await screen.findByRole('button', { name: 'Restart now' }));
  await screen.findByText('Settings unavailable');
  expect(seen.some(request => request.path === '/api/v1/daemon/restart')).toBe(false);
  await fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
  await waitFor(() => expect(finish).toBeDefined());
  expect(field.matches(':disabled')).toBe(true);
  await act(async () => { finish(Response.json({ message: 'Invalid configuration' }, { status: 400 })); });
  await screen.findByText('Invalid configuration');
  expect(field.matches(':disabled')).toBe(false);
  expect(screen.getByRole('button', { name: 'Retry' })).toBeDefined();
});

it.each(['accepted', 'lost'] as const)('waits for the replacement after a %s restart response', async outcome => {
  let started = false;
  let probes = 0;
  let phase: 'stalled' | 'network' | 'unavailable' | 'same' | 'new' = 'stalled';
  let finish!: () => void;
  const doc = settingsDoc({ pending_restart: true });
  const { client, operationsController } = fixture(doc, request => {
    const path = new URL(request.url).pathname;
    if (path === '/api/v1/daemon/restart') {
      started = true;
      return new Promise<Response>((resolve, reject) => { finish = () => outcome === 'accepted' ? resolve(new Response(null, { status: 202 })) : reject(new TypeError('Network error')); });
    }
    if (started && path === '/api/v1/settings') {
      probes += 1;
      if (phase === 'stalled') return new Promise<Response>((_resolve, reject) => request.signal.addEventListener('abort', () => reject(request.signal.reason), { once: true }));
      if (phase === 'network') throw new TypeError('Network error');
      if (phase === 'unavailable') return Response.json({}, { status: 503 });
      if (phase === 'new') {
        doc.instance_id = 'second';
        doc.pending_restart = false;
        doc.settings.find(candidate => candidate.key === 'server.daemon_idle_timeout')!.value = { string: '15m0s' };
      }
    }
  });
  const onStatusChange = vi.fn();
  render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'advanced' });
  const field = await screen.findByLabelText<HTMLInputElement>('Stop when idle after');
  const initialValue = field.value;
  const button = await screen.findByRole('button', { name: 'Restart now' });
  vi.useFakeTimers();
  vi.spyOn(AbortSignal, 'timeout').mockImplementation(ms => {
    const controller = new AbortController();
    setTimeout(() => controller.abort(new DOMException('Timed out', 'TimeoutError')), ms);
    return controller.signal;
  });
  await fireEvent.click(button);
  await act(async () => { await vi.advanceTimersByTimeAsync(11_000); });
  expect(probes).toBe(0);
  expect(field.matches(':disabled')).toBe(true);
  await act(async () => { finish(); await vi.advanceTimersByTimeAsync(1000); });
  expect(probes).toBeGreaterThan(0);
  phase = 'network';
  await act(async () => { await vi.advanceTimersByTimeAsync(11_000); });
  expect(field.matches(':disabled')).toBe(true);
  phase = 'unavailable';
  await act(async () => { await vi.advanceTimersByTimeAsync(121_000); });
  expect(field.matches(':disabled')).toBe(true);
  phase = 'same';
  await act(async () => { await vi.advanceTimersByTimeAsync(1000); });
  expect(field.matches(':disabled')).toBe(true);
  phase = 'new';
  await act(async () => { await vi.advanceTimersByTimeAsync(1000); });
  expect(field.matches(':disabled')).toBe(false);
  expect(field.value).not.toBe(initialValue);
  expect(onStatusChange).toHaveBeenCalledOnce();
});

it.each(['post', 'poll', 'reload'] as const)('cancels restart during %s when leaving Settings', async phase => {
  let started = false;
  let polls = 0;
  let requestSignal: AbortSignal | undefined;
  const doc = settingsDoc({ pending_restart: true });
  const { client, operationsController, onStatusChange } = fixture(doc, request => {
    const path = new URL(request.url).pathname;
    if (path === '/api/v1/daemon/restart') {
      started = true;
      if (phase === 'post') return new Promise<Response>((_resolve, reject) => {
        requestSignal = request.signal;
        request.signal.addEventListener('abort', () => reject(request.signal.reason), { once: true });
      });
      if (phase === 'reload') { doc.instance_id = 'second'; doc.pending_restart = false; }
      return new Response(null, { status: 202 });
    }
    if (started && path === '/api/v1/settings') { polls += 1; if (phase === 'poll') requestSignal = request.signal; }
    if (started && phase === 'reload' && path === '/api/v1/settings/people-inference') return new Promise<Response>((_resolve, reject) => {
      requestSignal = request.signal;
      request.signal.addEventListener('abort', () => reject(request.signal.reason), { once: true });
    });
  });
  const { unmount } = render(SettingsWorkspace, { client, operationsController, onStatusChange });
  await fireEvent.click(await screen.findByRole('button', { name: 'Restart now' }));
  await waitFor(() => expect(started).toBe(true));
  if (phase === 'poll') await waitFor(() => expect(polls).toBeGreaterThan(0), { timeout: 5000 });
  else await waitFor(() => expect(requestSignal).toBeDefined(), { timeout: 5000 });
  unmount();
  expect(requestSignal?.aborted).toBe(true);
});

it('warns before leaving with drafts, keeps them on Stay, and discards before continuing', async () => {
  const { client, operationsController, onStatusChange } = fixture();
  let hold: ((leave: () => void, stay?: () => void) => boolean) | undefined;
  let cancel: (() => void) | undefined;
  const { unmount, rerender } = render(SettingsWorkspace, {
    props: { client, operationsController, onStatusChange, category: 'advanced' },
    context: new Map([['msgvault:hold-settings-leave', (next: typeof hold, nextCancel: typeof cancel) => {
      hold = next; cancel = nextCancel;
      return () => { if (hold === next) hold = undefined; cancel = undefined; };
    }]])
  });
  const field = await screen.findByLabelText('Stop when idle after');
  await fireEvent.input(field, { target: { value: '15m' } });
  const firstLeave = vi.fn();
  expect(hold?.(firstLeave)).toBe(true);
  const stay = await screen.findByRole('button', { name: 'Stay' });
  expect(screen.getByText('Leave Settings and discard unsaved changes?')).toBeDefined();
  expect(document.activeElement).toBe(stay);
  await fireEvent.click(stay);
  expect(field).toHaveProperty('value', '15m');
  expect(firstLeave).not.toHaveBeenCalled();
  const leave = vi.fn();
  expect(hold?.(leave)).toBe(true);
  await screen.findByRole('button', { name: 'Discard and leave' });
  cancel?.();
  await waitFor(() => expect(screen.queryByRole('button', { name: 'Discard and leave' })).toBeNull());
  expect(leave).not.toHaveBeenCalled();
  expect(screen.getByLabelText('Stop when idle after')).toHaveProperty('value', '15m');
  const railStay = vi.fn();
  expect(hold?.(leave, railStay)).toBe(true);
  await screen.findByRole('button', { name: 'Discard and leave' });
  await fireEvent.click(screen.getByRole('button', { name: 'Contacts' }));
  expect(screen.queryByRole('button', { name: 'Discard and leave' })).toBeNull();
  expect(railStay).toHaveBeenCalledOnce();
  expect(leave).not.toHaveBeenCalled();
  await fireEvent.click(screen.getByRole('button', { name: 'Advanced' }));
  expect(screen.getByLabelText('Stop when idle after')).toHaveProperty('value', '15m');
  expect(hold?.(leave)).toBe(true);
  await screen.findByRole('button', { name: 'Discard and leave' });
  await rerender({ category: 'carddav' });
  expect(screen.queryByRole('button', { name: 'Discard and leave' })).toBeNull();
  expect(leave).not.toHaveBeenCalled();
  await fireEvent.click(screen.getByRole('button', { name: 'Advanced' }));
  expect(screen.getByLabelText('Stop when idle after')).toHaveProperty('value', '15m');
  await fireEvent.click(screen.getByRole('button', { name: 'Contacts' }));
  expect(hold?.(firstLeave)).toBe(true);
  const latestLeave = vi.fn(() => {
    const event = new Event('beforeunload', { cancelable: true });
    window.dispatchEvent(event);
    expect(event.defaultPrevented).toBe(false);
  });
  expect(hold?.(latestLeave)).toBe(true);
  await fireEvent.click(await screen.findByRole('button', { name: 'Discard and leave' }));
  expect(firstLeave).not.toHaveBeenCalled();
  expect(latestLeave).toHaveBeenCalledOnce();
  await fireEvent.click(screen.getByRole('button', { name: 'Advanced' }));
  expect(screen.getByLabelText('Stop when idle after')).toHaveProperty('value', '20m0s');
  expect(hold?.(firstLeave)).toBe(false);
  unmount();
  expect(hold).toBeUndefined();
});

it('blocks reload only while Settings has unsaved drafts', async () => {
  const { client, operationsController, onStatusChange } = fixture();
  render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'advanced' });
  const field = await screen.findByLabelText('Stop when idle after');
  const clean = new Event('beforeunload', { cancelable: true });
  window.dispatchEvent(clean);
  expect(clean.defaultPrevented).toBe(false);
  await fireEvent.input(field, { target: { value: '15m' } });
  const dirty = new Event('beforeunload', { cancelable: true });
  window.dispatchEvent(dirty);
  expect(dirty.defaultPrevented).toBe(true);
  await fireEvent.click(screen.getByRole('button', { name: 'Discard' }));
  const discarded = new Event('beforeunload', { cancelable: true });
  window.dispatchEvent(discarded);
  expect(discarded.defaultPrevented).toBe(false);
});

it('refreshes shared Contacts status after saving a disabled account', async () => {
  let enabled = true;
  const status = () => ({
    configured: true, available: true, credential_configured: true, enabled,
    scheduled: false, schedule: '',
    account: { base_url: 'https://contacts.example.test/', username: 'user@example.com' }
  });
  const { client, operationsController, onStatusChange } = fixture(settingsDoc(), async request => {
    const path = new URL(request.url).pathname;
    if (path === '/api/v1/operations/status') {
      return Response.json({ lanes: lanes(lane('carddav_sync', { configured: enabled })) });
    }
    if (path === '/api/v1/carddav/connections') {
      return Response.json({ connections: [{ connection: 'default', status: status() }] });
    }
    if (path === '/api/v1/carddav/status') return Response.json(status());
    if (path === '/api/v1/carddav/account' && request.method === 'PUT') {
      const body = await request.json();
      enabled = body.enabled;
      return Response.json({ ...body, books: 0 });
    }
  });
  render(SettingsWorkspace, { client, operationsController, onStatusChange });
  const contacts = (await screen.findByText('Contacts', { selector: '.row__name' })).closest('li')!;
  expect(within(contacts).getByText('On')).toBeDefined();
  await fireEvent.click(screen.getByRole('button', { name: 'Contacts' }));
  await waitFor(() => expect(screen.getByLabelText('Username')).toHaveProperty('value', 'user@example.com'));
  await fireEvent.click(screen.getByRole('switch', { name: 'Enabled' }));
  await fireEvent.click(screen.getByRole('button', { name: 'Save CardDAV account' }));
  await screen.findByText('CardDAV account saved. Found 0 address books.');
  await fireEvent.click(screen.getByRole('button', { name: 'Overview' }));
  const updatedContacts = (await screen.findByText('Contacts', { selector: '.row__name' })).closest('li')!;
  await waitFor(() => expect(within(updatedContacts).getByText('Off')).toBeDefined());
});

it.each([
  ['provider settings', 'people_catalog', 'primary endpoint'],
  ['People sweep profile', 'people_catalog', 'Model ID'],
  ['contact account', 'carddav', 'Base URL'],
] as const)('warns before leaving with an unsaved %s and drops it on leave', async (_form, category, label) => {
  const provider = primaryProvider;
  const { client, operationsController, onStatusChange, seen } = fixture(settingsDoc({ person_enrichment_providers: [provider] }));
  let hold: ((leave: () => void) => boolean) | undefined;
  render(SettingsWorkspace, {
    props: { client, operationsController, onStatusChange, category },
    context: new Map([['msgvault:hold-settings-leave', (next: typeof hold) => { hold = next; }]])
  });
  const field = await screen.findByLabelText(label);
  const saved = (field as HTMLInputElement).value;
  expect(hold?.(vi.fn())).toBe(false);
  await fireEvent.input(field, { target: { value: 'https://changed.example.test' } });
  expect(screen.queryByRole('button', { name: 'Save changes' })).toBeNull();
  const reload = new Event('beforeunload', { cancelable: true });
  window.dispatchEvent(reload);
  expect(reload.defaultPrevented).toBe(true);
  const leave = vi.fn();
  expect(hold?.(leave)).toBe(true);
  await fireEvent.click(await screen.findByRole('button', { name: 'Discard and leave' }));
  expect(leave).toHaveBeenCalledOnce();
  expect(screen.getByLabelText(label)).toHaveProperty('value', saved);
  expect(hold?.(vi.fn())).toBe(false);
  expect(seen.filter(request => request.method !== 'GET')).toEqual([]);
});

it('keeps a People provider check through an unrelated settings save', async () => {
  let revision = '"s1"';
  let checked = false;
  const doc = settingsDoc();
  const { client, operationsController, onStatusChange, seen } = fixture(doc, request => {
    const path = new URL(request.url).pathname;
    if (path === '/api/v1/settings') {
      if (request.method === 'PATCH') revision = '"s2"';
      return Response.json(doc, { headers: { ETag: revision } });
    }
    if (path.includes('/settings/people-inference')) {
      if (path.endsWith('/check')) {
        checked = true;
        return Response.json({ ok: true, fingerprint: 'fingerprint-primary' });
      }
      return Response.json({
        profiles: [{ ...inferenceProfile, checked, consent_active: path.endsWith('/consent') }],
        configured_enabled: false, running_enabled: false, pending_restart: false,
      }, { headers: { ETag: revision } });
    }
  });
  const profileReads = () => seen.filter(request => request.method === 'GET' && request.path.endsWith('/settings/people-inference')).length;
  render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'people_catalog' });
  await fireEvent.click(await screen.findByRole('button', { name: 'Check provider' }));
  await fireEvent.click(await screen.findByLabelText('I confirm this exact disclosure'));
  const readsBeforeSave = profileReads();
  await fireEvent.click(screen.getByRole('switch', { name: 'Look people up' }));
  await fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
  await waitFor(() => expect(profileReads()).toBeGreaterThan(readsBeforeSave));
  await waitFor(() => expect(screen.getByRole('button', { name: 'Grant consent' })).toHaveProperty('disabled', false));
  await fireEvent.click(screen.getByRole('button', { name: 'Grant consent' }));
  await waitFor(() => expect(seen.find(request => request.path.endsWith('/consent'))?.ifMatch).toBe('"s2"'));
  expect(seen.filter(request => request.path.endsWith('/check'))).toHaveLength(1);
});

it('drops a People provider check after another tab replaces its key', async () => {
  let checked = false;
  const doc = settingsDoc();
  const { client, operationsController, onStatusChange, seen } = fixture(doc, request => {
    const path = new URL(request.url).pathname;
    if (path.includes('/settings/people-inference')) {
      if (path.endsWith('/check')) {
        checked = true;
        return Response.json({ ok: true, fingerprint: 'fingerprint-primary' });
      }
      return Response.json({
        profiles: [{ ...inferenceProfile, checked }],
        configured_enabled: false, running_enabled: false, pending_restart: false,
      }, { headers: { ETag: '"s1"' } });
    }
  });
  render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'people_catalog' });
  await fireEvent.click(await screen.findByRole('button', { name: 'Check provider' }));
  await fireEvent.click(await screen.findByLabelText('I confirm this exact disclosure'));
  // Replacing the key elsewhere revokes the check; the policy fingerprint stays the same.
  checked = false;
  await fireEvent.click(screen.getByRole('button', { name: 'Reload people sweep settings' }));
  await waitFor(() => expect(screen.queryByLabelText('I confirm this exact disclosure')).toBeNull());
  expect(screen.queryByRole('button', { name: 'Grant consent' })).toBeNull();
  expect(seen.some(request => request.path.endsWith('/consent'))).toBe(false);
});

it('warns before a reload drops an API key typed into its dialog', async () => {
  const { client, operationsController, onStatusChange, seen } = fixture();
  let hold: ((leave: () => void) => boolean) | undefined;
  render(SettingsWorkspace, {
    props: { client, operationsController, onStatusChange, category: 'tasks' },
    context: new Map([['msgvault:hold-settings-leave', (next: typeof hold) => { hold = next; }]])
  });
  await fireEvent.click(await screen.findByRole('button', { name: 'Add API key' }));
  await fireEvent.input(screen.getByLabelText('New API key'), { target: { value: 'synthetic-key' } });
  expect(screen.queryByRole('button', { name: 'Save changes' })).toBeNull();
  const reload = new Event('beforeunload', { cancelable: true });
  window.dispatchEvent(reload);
  expect(reload.defaultPrevented).toBe(true);
  const leave = vi.fn();
  expect(hold?.(leave)).toBe(true);
  await fireEvent.click(await screen.findByRole('button', { name: 'Discard and leave' }));
  expect(leave).toHaveBeenCalledOnce();
  expect(screen.queryByLabelText('New API key')).toBeNull();
  expect(hold?.(vi.fn())).toBe(false);
  expect(seen.filter(request => request.method !== 'GET')).toEqual([]);
});

it('keeps a failed Overview action error on Overview', async () => {
  const { client, operationsController, onStatusChange } = fixture(settingsDoc(), request => {
    if (request.url.endsWith('/operations/status')) return Response.json({ lanes: lanes(lane('carddav_sync', { supported_actions: ['carddav_sync'] })) });
    if (request.url.endsWith('/carddav/sync')) throw new Error('Synthetic sync failure');
    if (request.url.endsWith('/embeddings/local')) return Response.json(localStatus({}));
  });
  render(SettingsWorkspace, { client, operationsController, onStatusChange });
  await fireEvent.click(await screen.findByRole('button', { name: 'Sync now, Contacts' }));
  expect((await screen.findByRole('alert')).textContent).toContain('Synthetic sync failure');
  await fireEvent.click(screen.getByRole('button', { name: 'Advanced' }));
  expect(screen.queryByRole('alert')).toBeNull();
  await fireEvent.click(screen.getByRole('button', { name: 'Search by meaning' }));
  expect(await screen.findByRole('button', { name: 'Turn on' })).toBeDefined();
  expect(screen.queryByRole('alert')).toBeNull();
  await fireEvent.click(screen.getByRole('button', { name: 'Overview' }));
  expect((await screen.findByRole('alert')).textContent).toContain('Synthetic sync failure');
});

describe('SettingsWorkspace', () => {
  it('shows the Settings title while loading and after a failed request', async () => {
    let release!: () => void;
    const pending = new Promise<void>(resolve => { release = resolve; });
    let reads = 0;
    const { client, operationsController, onStatusChange } = fixture(settingsDoc(), async request => {
      if (new URL(request.url).pathname === '/api/v1/settings' && request.method === 'GET' && ++reads === 1) {
        await pending;
        return Response.json({ message: 'Temporary settings read failure' }, { status: 503 });
      }
    });
    render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'advanced' });
    expect(screen.getByRole('heading', { name: 'Settings', level: 2 })).toBeDefined();
    release();
    await screen.findByText("Can't load settings");
    expect(screen.getByRole('heading', { name: 'Settings', level: 2 })).toBeDefined();
    await fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    const sidebar = (await screen.findByRole('navigation', { name: 'Settings' })).closest('.kit-settings__sidebar') as HTMLElement;
    expect(within(sidebar).getByRole('heading', { name: 'Settings', level: 2 })).toBeDefined();
  });

  it('titles Settings and lists the categories in order, opening the one it is given', async () => {
    const { client, operationsController, onStatusChange } = fixture();
    render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'advanced' });
    await screen.findByRole('heading', { name: 'Advanced', level: 2 });
    expect(screen.getByRole('heading', { name: 'Settings', level: 1 })).toBeDefined();
    const sidebar = window.document.querySelector<HTMLElement>('.kit-settings__sidebar')!;
    expect(within(sidebar).getByRole('heading', { name: 'Settings', level: 2 })).toBeDefined();
    const names = [...window.document.querySelectorAll('.kit-settings__nav-item')].map((item) => item.textContent?.trim());
    expect(names).toEqual([
      'Overview', 'Appearance', 'Search by meaning', 'People', 'Connections', 'Contacts', 'Sources', 'Advanced'
    ]);
  });

  it('opens People when setting up People lookups from Overview', async () => {
    const { client, operationsController } = fixture();
    const onCategoryChange = vi.fn();
    render(SettingsWorkspace, { client, operationsController, onCategoryChange });
    await fireEvent.click(await screen.findByRole('button', { name: 'Set up People lookups' }));
    expect(onCategoryChange).toHaveBeenCalledWith('people_catalog');
    await screen.findByRole('heading', { name: 'People', level: 2 });
  });

  it('updates tracked field names after editing a field on People', async () => {
    const definitions = [
      { id: 41, slug: 'favorite_color', label: 'Favorite color', description: 'A preferred color', object_type: 'person', value_type: 'text', field_type: 'text', cardinality: 'single', display_order: 0, ownership: 'user', is_active: true, is_sensitive: false, revision: 1, is_deletable: true },
      { id: 42, slug: 'favorite_plant', label: 'Favorite plant', description: 'A preferred plant', object_type: 'person', value_type: 'text', field_type: 'text', cardinality: 'single', display_order: 1, ownership: 'user', is_active: true, is_sensitive: false, revision: 1, is_deletable: true }
    ];
    const { client, operationsController } = fixture(settingsDoc(), async request => {
      const path = new URL(request.url).pathname;
      if (path.endsWith('/attribute-definitions')) return Response.json({ definitions });
      if (path.endsWith('/attribute-definitions/41')) {
        if (request.method === 'PATCH') Object.assign(definitions[0]!, await request.json());
        return Response.json(definitions[0], { headers: { ETag: '"field-41"' } });
      }
      if (path.endsWith('/person-fact-targets')) return Response.json({ targets: definitions.map(field => ({
        key: `field:${field.slug}`, kind: 'attribute', slug: field.slug, description: field.description, sensitive: false
      })) });
    });
    render(SettingsWorkspace, { client, operationsController, category: 'people_catalog' });
    const tracked = await screen.findByRole('region', { name: 'Fields kept updated' });
    await within(tracked).findByText('Favorite color');
    await within(tracked).findByText('Favorite plant');
    const edit = await screen.findByRole('button', { name: 'Edit Favorite color' });
    const disclosure = within(tracked).getByText('Show sensitive fields').closest('details')!;
    await fireEvent.click(within(tracked).getByText('Show sensitive fields'));
    await within(tracked).findByText('No sensitive fields');
    expect(disclosure.open).toBe(true);
    await fireEvent.click(edit);
    await fireEvent.input(await screen.findByRole('textbox', { name: 'Name' }), { target: { value: 'Preferred color' } });
    await fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
    await within(tracked).findByText('Preferred color');
    expect(within(tracked).getByText('Favorite plant')).toBeDefined();
    expect(within(tracked).queryByText('Favorite color')).toBeNull();
    expect(disclosure.open).toBe(true);
  });

  it('removes a newly sensitive field from the tracked list when the target refresh fails', async () => {
    const definitions = [
      { id: 41, slug: 'favorite_color', label: 'Favorite color', description: 'A preferred color', object_type: 'person', value_type: 'text', field_type: 'text', cardinality: 'single', display_order: 0, ownership: 'user', is_active: true, is_sensitive: false, revision: 1, is_deletable: true },
      { id: 42, slug: 'favorite_plant', label: 'Favorite plant', description: 'A preferred plant', object_type: 'person', value_type: 'text', field_type: 'text', cardinality: 'single', display_order: 1, ownership: 'user', is_active: true, is_sensitive: false, revision: 1, is_deletable: true }
    ];
    let saved = false;
    const { client, operationsController } = fixture(settingsDoc(), async request => {
      const path = new URL(request.url).pathname;
      if (path.endsWith('/attribute-definitions')) return Response.json({ definitions });
      if (path.endsWith('/attribute-definitions/41')) {
        if (request.method === 'PATCH') {
          Object.assign(definitions[0]!, await request.json());
          saved = true;
        }
        return Response.json(definitions[0], { headers: { ETag: '"field-41"' } });
      }
      if (path.endsWith('/person-fact-targets')) {
        if (saved) return Response.json({ message: 'Synthetic lookup unavailable' }, { status: 503 });
        return Response.json({ targets: definitions.map(field => ({
          key: `field:${field.slug}`, kind: 'attribute', slug: field.slug, description: field.description, sensitive: field.is_sensitive
        })) });
      }
    });
    render(SettingsWorkspace, { client, operationsController, category: 'people_catalog' });
    const tracked = await screen.findByRole('region', { name: 'Fields kept updated' });
    await within(tracked).findByText('Favorite color');
    await within(tracked).findByText('Favorite plant');
    await fireEvent.click(await screen.findByRole('button', { name: 'Edit Favorite color' }));
    await fireEvent.click(await screen.findByRole('checkbox', { name: 'Sensitive' }));
    await fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
    await within(tracked).findByText("Couldn't load the fields kept updated.");
    expect(definitions[0]!.is_sensitive).toBe(true);
    const nonsensitive = within(tracked.querySelector('ul')!);
    expect(nonsensitive.getByText('Favorite plant')).toBeDefined();
    expect(nonsensitive.queryByText('Favorite color')).toBeNull();
  });

  it('shows the plain-HTTP warning on Advanced only', async () => {
    const { client, operationsController, onStatusChange } = fixture();
    const view = render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'browser', plainHTTPWarning: true });
    await screen.findByRole('heading', { name: 'Appearance', level: 2 });
    expect(screen.queryByText(/plain HTTP/)).toBeNull();
    await view.rerender({ client, category: 'advanced', plainHTTPWarning: true });
    expect(await screen.findByText(/plain HTTP/)).toBeDefined();
  });

  it('keeps tuning behind Advanced and host values behind Set in config.toml', async () => {
    const { client, operationsController, onStatusChange } = fixture();
    render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'advanced' });
    await screen.findByRole('heading', { name: 'Advanced' });
    expect(screen.getByLabelText('Stop when idle after')).toBeDefined();
    const advanced = screen.getByText('Advanced', { selector: '.kit-disclosure__title' }).closest('details')!;
    expect(within(advanced).getByRole('switch', { name: 'Trace every SQL statement' })).toBeDefined();
    const config = screen.getByText('Set in config.toml').closest('details')!;
    expect(within(config).getByText('Bind address')).toBeDefined();
    expect(within(config).getByText('127.0.0.1')).toBeDefined();
    expect(within(config).getByText('The daemon reuses the last automatic port if available')).toBeDefined();
    expect(within(advanced).getByLabelText('Builder threads')).toBeDefined();
  });

  it('lets the browser allow staged deletions to reach the source server', async () => {
    const { client, operationsController, onStatusChange, seen } = fixture();
    render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'advanced' });
    await fireEvent.click(await screen.findByRole('switch', { name: 'Allow deletion from the source server' }));
    await fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
    await waitFor(() => expect(seen.find(entry => entry.method === 'PATCH')?.body).toEqual({
      updates: [{ key: 'deletion.remote_enabled', value: { boolean: true } }],
    }));
  });

  it('reverts and discards edits and retains a conflicted draft', async () => {
    let conflicts = 1;
    const doc = settingsDoc();
    const { client, operationsController, onStatusChange, seen } = fixture(doc, request => {
      if (request.method === 'GET' && request.url.endsWith('/settings')) return Response.json(doc, { headers: { ETag: conflicts ? '"s1"' : '"s-reloaded"' } });
      if (request.method === 'PATCH' && conflicts-- > 0) return Response.json({ error: 'conflict' }, { status: 412 });
    });
    render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'advanced' });
    await fireEvent.click(await screen.findByRole('switch', { name: 'Trace every SQL statement' }));
    await fireEvent.click(screen.getByRole('switch', { name: 'Trace every SQL statement' }));
    expect(screen.queryByRole('button', { name: 'Save changes' })).toBeNull();
    await fireEvent.click(screen.getByRole('switch', { name: 'Trace every SQL statement' }));
    await fireEvent.click(screen.getByRole('button', { name: 'Discard' }));
    expect(screen.queryByRole('button', { name: 'Save changes' })).toBeNull();
    await fireEvent.click(screen.getByRole('switch', { name: 'Trace every SQL statement' }));
    await fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
    expect((await screen.findByRole('alert')).textContent).toContain('The settings changed on disk');
    expect(seen.filter(request => request.method === 'GET' && request.path === '/api/v1/settings')).toHaveLength(2);
    expect(screen.getByText('1 unsaved change.')).toBeDefined();
    await fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
    await waitFor(() => expect(seen.filter(entry => entry.method === 'PATCH')).toHaveLength(2));
    const patch = seen.filter(entry => entry.method === 'PATCH').at(-1)!;
    expect(patch.ifMatch).toBe('"s-reloaded"');
  });

  it('never treats an emptied number as a value and blocks saving it', async () => {
    const { client, operationsController, onStatusChange } = fixture();
    render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'sources' });
    await screen.findByRole('heading', { name: 'Sources', level: 2 });
    const field = screen.getByLabelText('Requests per second') as HTMLInputElement;
    await fireEvent.input(field, { target: { value: '' } });
    expect(screen.getByText(/Enter a number to save/)).toBeDefined();
    expect((screen.getByRole('button', { name: 'Save changes' }) as HTMLButtonElement).disabled).toBe(true);
  });

  it('holds a typed secret until Save changes, then sends it with the settings', async () => {
    const { client, operationsController, onStatusChange, seen } = fixture();
    render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'tasks' });
    await fireEvent.click(await screen.findByRole('button', { name: 'Add API key' }));
    await fireEvent.input(screen.getByLabelText('New API key'), { target: { value: 'synthetic-key' } });
    await fireEvent.click(screen.getByRole('button', { name: 'Save API key' }));
    expect(seen.some((entry) => entry.method === 'PATCH')).toBe(false);
    expect(screen.getByText('1 unsaved change.')).toBeDefined();
    await fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
    await waitFor(() => expect(seen.some((entry) => entry.method === 'PATCH')).toBe(true));
    expect(seen.find((entry) => entry.method === 'PATCH')!.body).toEqual({
      updates: [{ key: 'integrations.kata.api_key', secret: { action: 'set', value: 'synthetic-key' } }]
    });
  });

  it('focuses an incoming Set up link without committing another navigation', async () => {
    const { client, operationsController, onStatusChange } = fixture();
    const onCategoryChange = vi.fn();
    render(SettingsWorkspace, {
      client, operationsController, onStatusChange, category: 'search', onCategoryChange,
      navigationTarget: { authority: 'semantic_search', categoryID: 'search', settingKey: 'vector.enabled' }
    });
    await screen.findByRole('heading', { name: 'Search by meaning' });
    await waitFor(() => expect((window.document.activeElement as HTMLElement | null)?.dataset['settingKey'])
      .toBe('vector.enabled'));
    expect(onCategoryChange).not.toHaveBeenCalled();
  });

});

// Role queries walk the hidden width sizers kit-ui's Typeahead adds to every
// select on the Sources page, which takes jsdom about 9s, over the 5s default.
it('keeps attachment off values and cron schedules editable under Sources', async () => {
  const doc = settingsDoc();
  doc.settings.push(setting('discord.max_media_mb', 'attachments', 'integer', 0, {
    label: 'Maximum attachment size', validation: { minimum: 0, off: { value: '0', label: 'Provider default', suggest: '50', on_minimum: 1 } }
  }));
  doc.settings.push(setting('slack.schedule', 'sources', 'string', '0 3 * * *', { label: 'Slack schedule', validation: { format: 'cron' } }));
  const { client, operationsController, onStatusChange, seen } = fixture(doc);
  render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'sources' });
  await fireEvent.click(await screen.findByRole('switch', { name: 'Set Discord maximum size (MiB)' }));
  expect((screen.getByLabelText('Discord maximum size (MiB)') as HTMLInputElement).value).toBe('50');
  await chooseSelectOption(screen.getByRole('combobox', { name: 'Presets: Every day at 03:00' }), 'Every 15 minutes');
  await fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
  await waitFor(() => expect(seen.find(request => request.method === 'PATCH')?.body).toEqual({ updates: [
    { key: 'discord.max_media_mb', value: { integer: 50 } },
    { key: 'slack.schedule', value: { string: '*/15 * * * *' } }
  ] }));
}, 30_000);

it.each([
  ['bad/name', 'Names can use letters'],
  ['primary', 'already exists'],
] as const)('validates Exa provider %s', async (name, error) => {
  const doc = settingsDoc({ person_enrichment_providers: [{ name: 'primary', kind: 'exa', enabled: false, endpoint: 'https://api.exa.ai/search', credential_id: 'people.enrichment/primary', credential: { configured: false, source: 'none' }, ...providerDefaults }] });
  const { client, operationsController, onStatusChange, seen } = fixture(doc);
  render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'people_catalog' });
  await fireEvent.click(await screen.findByRole('button', { name: 'Add Exa' }));
  await fireEvent.input(screen.getByLabelText('Exa name'), { target: { value: name } });
  const form = screen.getByRole('form', { name: 'Add Exa' });
  await fireEvent.submit(form);
  await waitFor(() => expect(within(form).getByRole('alert').textContent).toContain(error));
  expect(seen.filter(request => request.method !== 'GET')).toEqual([]);
});

it('locks fields and newly mounted category controls without holding leave while a save waits', async () => {
  let finish!: (response: Response) => void;
  const pending = new Promise<Response>(resolve => { finish = resolve; });
  const doc = settingsDoc();
  const { client, operationsController, onStatusChange, seen } = fixture(doc, request => request.method === 'PATCH' ? pending : undefined);
  let hold: ((leave: () => void) => boolean) | undefined;
  render(SettingsWorkspace, {
    props: { client, operationsController, onStatusChange, category: 'advanced' },
    context: new Map([['msgvault:hold-settings-leave', (next: typeof hold) => { hold = next; }]])
  });
  await fireEvent.input(await screen.findByLabelText('Stop when idle after'), { target: { value: '15m' } });
  await fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
  try {
    await waitFor(() => expect(seen.some(request => request.method === 'PATCH')).toBe(true));
    expect(hold?.(vi.fn())).toBe(false);
    expect(screen.queryByText('Leave Settings and discard unsaved changes?')).toBeNull();
    expect(screen.getByLabelText('Stop when idle after').matches(':disabled')).toBe(true);
    await fireEvent.click(screen.getByRole('button', { name: 'Sources' }));
    expect((await screen.findByLabelText('Beeper schedule')).matches(':disabled')).toBe(true);
  } finally {
    finish(Response.json(doc, { headers: { ETag: '"s2"' } }));
  }
  await waitFor(() => expect(screen.getByLabelText('Beeper schedule').matches(':disabled')).toBe(false));
});

it('holds leave for a self-saving form while an ordinary save waits', async () => {
  let finish!: (response: Response) => void;
  const pending = new Promise<Response>(resolve => { finish = resolve; });
  const provider = primaryProvider;
  const doc = settingsDoc({ person_enrichment_providers: [provider] });
  const { client, operationsController, onStatusChange, seen } = fixture(doc, request => request.method === 'PATCH' ? pending : undefined);
  let hold: ((leave: () => void) => boolean) | undefined;
  render(SettingsWorkspace, {
    props: { client, operationsController, onStatusChange, category: 'people_catalog' },
    context: new Map([['msgvault:hold-settings-leave', (next: typeof hold) => { hold = next; }]])
  });
  await fireEvent.input(await screen.findByLabelText('primary endpoint'), { target: { value: 'https://changed.example.test' } });
  await fireEvent.click(screen.getByRole('switch', { name: 'Look people up' }));
  await fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
  try {
    await waitFor(() => expect(seen.some(request => request.method === 'PATCH')).toBe(true));
    const leave = vi.fn();
    expect(hold?.(leave)).toBe(true);
    expect(leave).not.toHaveBeenCalled();
  } finally {
    finish(Response.json(doc, { headers: { ETag: '"s2"' } }));
  }
});

it.each([
  ['update', 'disable', 'provider'],
  ['create', 'enable', 'provider'],
  ['update', 'enable', 'sweep'],
  ['create', 'disable', 'sweep'],
  ['update', 'workspace', 'provider'],
  ['create', 'workspace', 'provider'],
] as const)('serializes provider %s and %s through refresh (%s first)', async (action, change, first) => {
  let finishWrite!: () => void;
  let finishRefresh!: () => void;
  const pending = new Promise<void>(resolve => { finishWrite = resolve; });
  const refresh = new Promise<void>(resolve => { finishRefresh = resolve; });
  let refreshing = false;
  let revision = 1;
  let enabled = change === 'disable';
  let checked = false;
  let consented = false;
  const provider = primaryProvider;
  const doc = settingsDoc({ person_enrichment_providers: [provider] });
  const { client, operationsController, onStatusChange, seen } = fixture(doc, async request => {
    const path = new URL(request.url).pathname;
    const sweep = path.includes('/settings/people-inference');
    const put = path.includes('/person-enrichment/providers/');
    if (!sweep && !put && path !== '/api/v1/settings') return;
    if (path.endsWith('/check')) {
      checked = true;
      return Response.json({ ok: true, fingerprint: inferenceProfile.fingerprint });
    }
    if (path.endsWith('/consent')) consented = true;
    if (put || request.method === 'PATCH' || path.endsWith('/disable') || path.endsWith('/select')) {
      if (revision === 1) await pending;
      if (request.headers.get('If-Match') !== `"s${revision}"`) return Response.json({ message: 'Config changed' }, { status: 412 });
      revision++;
      if (sweep) enabled = change === 'enable';
    } else if (revision === 2 && request.method === 'GET') {
      refreshing = true;
      await refresh;
    }
    return Response.json(sweep ? {
      profiles: [{ ...inferenceProfile, checked, consent_active: consented }],
      configured_name: 'primary', configured_enabled: enabled, running_enabled: false, pending_restart: enabled,
    } : doc, { headers: { ETag: `"s${revision}"` } });
  });
  render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'people_catalog' });
  await screen.findByText('model-one');
  const button = (name: string) => screen.getByRole('button', { name });
  const sweepButton = () => button(change === 'disable' ? 'Disable people sweep' : 'Select and enable');
  if (change === 'enable') {
    await fireEvent.click(button('Check provider'));
    await fireEvent.click(await screen.findByLabelText('I confirm this exact disclosure'));
    await fireEvent.click(button('Grant consent'));
    await waitFor(() => expect(sweepButton()).toHaveProperty('disabled', false));
  }
  if (change === 'workspace') await fireEvent.click(screen.getByRole('switch', { name: 'Look people up' }));
  if (action === 'create' || change === 'workspace') {
    await fireEvent.click(button('Add Exa'));
    await fireEvent.input(screen.getByLabelText('Exa name'), { target: { value: 'secondary' } });
  }
  const form = () => screen.getByRole('form', { name: 'Add Exa' });
  const providerButton = () => action === 'update' ? button('Save primary provider') : within(form()).getByRole('button', { name: 'Add Exa' });
  const saveProvider = () => action === 'create' ? fireEvent.submit(form()) : fireEvent.click(providerButton());
  const second = change === 'workspace' ? () => button('Save changes') : first === 'provider' ? sweepButton : providerButton;
  const saveSecond = change === 'workspace' ? () => fireEvent.click(second()) : first === 'provider' ? () => fireEvent.click(sweepButton()) : saveProvider;
  const writes = () => seen.filter(r => r.method === 'PUT' || r.method === 'PATCH' || r.path.endsWith('/disable') || r.path.endsWith('/select')).map(r => r.ifMatch);
  try {
    if (first === 'provider') await saveProvider();
    else await fireEvent.click(sweepButton());
    await waitFor(() => expect(writes()).toEqual(['"s1"']));
    expect(second()).toHaveProperty('disabled', true);
    if (change === 'workspace') {
      expect(action === 'create' ? button('Save primary provider') : within(form()).getByRole('button', { name: 'Add Exa' })).toHaveProperty('disabled', true);
      if (action === 'update') await fireEvent.submit(form());
      await fireEvent.click(button('Contacts'));
      expect(second()).toHaveProperty('disabled', true);
    }
    expect(writes()).toEqual(['"s1"']);
    finishWrite();
    await waitFor(() => expect(refreshing).toBe(true));
    if (action === 'update' && change !== 'workspace') {
      await fireEvent.click(button('Contacts'));
      await fireEvent.click(button('People'));
    }
    expect(second()).toHaveProperty('disabled', true);
    expect(writes()).toEqual(['"s1"']);
  } finally {
    finishWrite();
    finishRefresh();
  }
  await waitFor(() => expect(second()).toHaveProperty('disabled', false));
  await saveSecond();
  await waitFor(() => expect(writes()).toEqual(['"s1"', '"s2"']));
});

it('keeps credential and provider saves immediate while workspace drafts remain pending', async () => {
  const provider = primaryProvider;
  const { client, operationsController, onStatusChange, seen } = fixture(settingsDoc({ person_enrichment_providers: [provider] }));
  const writes = () => seen.filter(request => request.method !== 'GET' && request.path !== '/api/v1/search/coverage').map(({ method, path, ifMatch }) => [method, path, ifMatch]);
  render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'search' });
  await fireEvent.input(await screen.findByLabelText('Endpoint'), { target: { value: 'https://new.example.test' } });
  expect((screen.getByRole('button', { name: 'Add API key' }) as HTMLButtonElement).disabled).toBe(true);
  expect(screen.getByText('Save endpoint settings first before changing this credential.')).toBeDefined();
  await fireEvent.click(screen.getByRole('button', { name: 'Discard' }));
  await fireEvent.click(screen.getByRole('button', { name: 'Add API key' }));
  expect(screen.getByRole('dialog').textContent).toContain('The daemon uses it after a restart.');
  await fireEvent.input(screen.getByLabelText('New API key'), { target: { value: 'synthetic-key' } });
  await fireEvent.click(screen.getByRole('button', { name: 'Save API key' }));
  await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  expect(screen.queryByRole('button', { name: 'Save changes' })).toBeNull();

  await fireEvent.click(screen.getByRole('button', { name: 'People' }));
  await fireEvent.input(await screen.findByLabelText('primary endpoint'), { target: { value: 'https://changed.example.test' } });
  expect(screen.getByText('Save provider settings first before changing this credential.')).toBeDefined();
  await fireEvent.click(screen.getByRole('switch', { name: 'Look people up' }));
  await fireEvent.click(screen.getByRole('button', { name: 'Save primary provider' }));
  await waitFor(() => expect(seen.some(request => request.path.endsWith('/providers/primary'))).toBe(true));
  expect(screen.getByText('1 unsaved change.')).toBeDefined();
  await fireEvent.click(screen.getByRole('button', { name: 'Contacts' }));
  expect(screen.getByText('1 unsaved change.')).toBeDefined();
  expect(writes()).toEqual([
    ['PUT', '/api/v1/settings/provider-credentials/vector.embeddings', '"credential-a"'],
    ['PUT', '/api/v1/settings/person-enrichment/providers/primary', '"s1"']
  ]);
  expect(seen.find(request => request.path.endsWith('/providers/primary'))?.body).toMatchObject({ endpoint: 'https://changed.example.test' });
});

it('warns before a hosted visual build and refreshes the Overview row afterward', async () => {
  let body: unknown;
  const { client, operationsController, onStatusChange } = fixture(settingsDoc(), async request => {
    if (request.url.endsWith('/operations/status')) return Response.json({ lanes: lanes(lane('visual_embedding', { supported_actions: body ? [] : ['visual_build'] })) });
    if (request.url.endsWith('/multimodal/status')) return Response.json({ ...visualStatus, local: false });
    if (request.url.endsWith('/multimodal/build')) {
      body = await request.json();
      return Response.json({});
    }
  });
  render(SettingsWorkspace, { client, operationsController, onStatusChange });
  const name = 'Build visual index, Visual search';
  const description = 'Sends attachments and photos in email bodies to your search provider. With Voyage, also sends part of the message text.';
  const button = await screen.findByRole('button', { name, description });
  expect(screen.getByText(description)).toBeDefined();
  await fireEvent.click(button);
  await waitFor(() => expect(body).toEqual({ consent: true }));
  await waitFor(() => expect(screen.queryByRole('button', { name })).toBeNull());
});

it('requests a built-in visual build without consent and warns if the provider became hosted', async () => {
  let local = true;
  let body: unknown;
  const { client, operationsController, onStatusChange } = fixture(settingsDoc(), async request => {
    if (request.url.endsWith('/operations/status')) return Response.json({ lanes: lanes(lane('visual_embedding', { supported_actions: ['visual_build'] })) });
    if (request.url.endsWith('/multimodal/status')) return Response.json({ ...visualStatus, local });
    if (request.url.endsWith('/multimodal/build')) {
      body = await request.json();
      local = false;
      return Response.json({ error: 'visual_consent_required', message: 'Confirm the upload.' }, { status: 400 });
    }
  });
  render(SettingsWorkspace, { client, operationsController, onStatusChange });
  const description = 'Downloads any missing photo models (about 650\u00a0MB).';
  const button = await screen.findByRole('button', { name: 'Build visual index, Visual search', description });
  expect(screen.queryByText('Sends attachments and photos in email bodies to your search provider. With Voyage, also sends part of the message text.')).toBeNull();
  await fireEvent.click(button);
  await waitFor(() => expect(body).toEqual({ consent: false }));
  await screen.findByText('Your search provider changed. Start again to confirm the upload.');
  await screen.findByText('Sends attachments and photos in email bodies to your search provider. With Voyage, also sends part of the message text.');
});

it('says the photo models are downloading after Build visual index', async () => {
  const message = 'Downloading photo models (about 650 MB). Photos are indexed once the download finishes.';
  let builds = 0;
  const { client, operationsController, onStatusChange } = fixture(settingsDoc(), request => {
    if (request.url.endsWith('/operations/status')) return Response.json({ lanes: lanes(lane('visual_embedding', { supported_actions: ['visual_build'] })) });
    if (request.url.endsWith('/multimodal/status')) return Response.json({ ...visualStatus, local: true });
    if (request.url.endsWith('/multimodal/build')) return builds++ === 1 ? Response.json(visualStatus) : Response.json({ error: 'visual_models_downloading', message }, { status: 503 });
  });
  render(SettingsWorkspace, { client, operationsController, onStatusChange });
  await fireEvent.click(await screen.findByRole('button', { name: 'Build visual index, Visual search' }));
  await screen.findByText(message);
  expect(screen.queryByRole('alert')).toBeNull();
  await fireEvent.click(screen.getByRole('button', { name: 'Build visual index, Visual search' }));
  await vi.waitFor(() => expect(screen.queryByText(message)).toBeNull());
  const button = screen.getByRole<HTMLButtonElement>('button', { name: 'Build visual index, Visual search' });
  await vi.waitFor(() => expect(button.disabled).toBe(false));
  await fireEvent.click(button);
  await screen.findByText(message);
  await fireEvent.click(screen.getByRole('button', { name: 'Refresh feature status' }));
  await vi.waitFor(() => expect(screen.queryByText(message)).toBeNull());
});

it('keeps feature rows during refresh and recovers from a later status failure', async () => {
  let finish!: (response: Response) => void;
  let reads = 0;
  let coverageReads = 0;
  let finishCoverage!: (response: Response) => void;
  const pendingCoverage = new Promise<Response>(resolve => { finishCoverage = resolve; });
  const coverage = { eligible_count: 10, embedded_count: 0, percentage: 0, cache_revision: 'cache-1', status: 'unavailable', actions: ['build_index'] };
  const pending = new Promise<Response>(resolve => { finish = resolve; });
  const { client, operationsController, onStatusChange } = fixture(settingsDoc(), request => {
    if (request.url.includes('/search/coverage')) return ++coverageReads === 2 ? pendingCoverage : Response.json(coverage);
    if (request.url.endsWith('/operations/status')) {
      reads += 1;
      if (reads === 3) return Response.json({ message: 'Unavailable' }, { status: 503 });
      if (reads > 3) return Response.json({ lanes: lanes(lane('visual_embedding')) });
      return reads === 1 ? Response.json({ lanes: lanes(lane('visual_embedding', { active: { id: 'run-1', kind: 'visual_embedding', lane: 'visual_attachments', state: 'running', started_at: '2026-01-01T00:00:00Z', counters: [] } })) }) : pending;
    }
  });
  render(SettingsWorkspace, { client, operationsController, onStatusChange });
  await screen.findByText('Running');
  await screen.findByRole('button', { name: 'Build index, Search by meaning' });
  await fireEvent.click(screen.getByRole('button', { name: 'Refresh feature status' }));
  try {
    await waitFor(() => {
      expect(reads).toBe(2);
      expect(coverageReads).toBe(2);
    });
    expect(screen.getByText('Running')).toBeDefined();
    expect(screen.getByRole('button', { name: 'Build index, Search by meaning' })).toBeDefined();
  } finally {
    finish(Response.json({ lanes: lanes(lane('visual_embedding')) }));
    finishCoverage(Response.json(coverage));
  }
  await within(document.querySelector<HTMLElement>('[data-feature="visual_embedding"]')!).findByText('On');
  await fireEvent.click(screen.getByRole('button', { name: 'Refresh feature status' }));
  await screen.findByText("Can't load status");
  await fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
  await waitFor(() => expect(within(document.querySelector<HTMLElement>('[data-feature="visual_embedding"]')!).getByText('On')).toBeDefined());
});

it.each(['full_text', 'semantic'])('offers approved search defaults and preserves stored %s until a new choice', async stored => {
  const doc = settingsDoc();
  doc.settings.find(item => item.key === 'web.default_search_mode')!.value = typed(stored);
  const { client, operationsController, onStatusChange, seen } = fixture(doc);
  const onSearchModeSaved = vi.fn();
  render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'browser', onSearchModeSaved });
  const trigger = await screen.findByRole('combobox', { name: /^Search opens in:/ });
  expect(trigger.textContent).toContain(stored === 'semantic' ? 'Semantic' : 'Exact words');
  expect(screen.queryByText('1 unsaved change')).toBeNull();
  await fireEvent.click(trigger);
  const semantic = screen.queryByRole('option', { name: 'Semantic' });
  if (stored === 'semantic') {
    expect((semantic as HTMLButtonElement).disabled).toBe(true);
    return;
  }
  expect(semantic).toBeNull();
  await fireEvent.click(screen.getByRole('option', { name: 'Best match' }));
  await chooseSelectOption(screen.getByLabelText('Theme'), 'Dark');
  expect(screen.getByText('1 unsaved change')).toBeDefined();
  await fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
  await waitFor(() => expect(screen.queryByText(/^\d+ unsaved changes?/)).toBeNull());
  expect(seen.find(request => request.method === 'PATCH')?.body).toEqual({ updates: [{ key: 'web.default_search_mode', value: { string: 'hybrid' } }] });
  expect(onSearchModeSaved).toHaveBeenCalledWith('hybrid');
});

it('keeps edited People search details visible when switching the feature off', async () => {
  const doc = settingsDoc();
  doc.settings.push(setting('vector.people.enabled', 'search', 'boolean', false), setting('vector.people.retention_posture', 'search', 'string', 'standard'));
  const { client, operationsController, onStatusChange, seen } = fixture(doc);
  render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'search' });
  const toggle = await screen.findByRole('switch', { name: 'Search people' });
  expect(screen.queryByLabelText('How long the provider keeps data')).toBeNull();
  await fireEvent.click(toggle);
  await fireEvent.input(screen.getByLabelText('How long the provider keeps data'), { target: { value: 'zero' } });
  await fireEvent.click(toggle);
  expect((screen.getByLabelText('How long the provider keeps data') as HTMLInputElement).value).toBe('zero');
  await fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
  await waitFor(() => expect(screen.queryByText(/^\d+ unsaved changes?/)).toBeNull());
  expect(seen.find(request => request.method === 'PATCH')?.body).toEqual({ updates: [{ key: 'vector.people.retention_posture', value: { string: 'zero' } }] });
  await waitFor(() => expect(screen.queryByLabelText('How long the provider keeps data')).toBeNull());
});

it.each([
  'settings save', 'provider save', 'Server settings save and return',
  'settings conflict', 'provider save conflict', 'provider create conflict',
] as const)('refreshes People profiles and revision after %s', async (trigger) => {
  let revision = '"s1"';
  let consented = false;
  let selected = false;
  const checkedFingerprints = new Set<string>();
  const provider = primaryProvider;
  const doc = settingsDoc({ person_enrichment_providers: [provider] });
  const { client, operationsController, onStatusChange, seen } = fixture(doc, async request => {
    const path = new URL(request.url).pathname;
    if (path === '/api/v1/settings' || path.includes('/person-enrichment/providers/')) {
      if (request.method !== 'GET') {
        if (trigger.includes('conflict') && (trigger !== 'provider create conflict' || revision === '"s1"')) {
          revision = '"s2"';
          return Response.json({ message: 'Config changed' }, { status: 412 });
        }
        if (trigger === 'provider create conflict') {
          revision = '"s3"';
          return Response.json({ ...doc, person_enrichment_providers: [{ name: 'exa-primary', ...await request.json(), credential: { configured: false, source: 'none' }, credential_id: 'people.enrichment/exa-primary' }] }, { headers: { ETag: revision } });
        }
        revision = '"s2"';
      }
      return Response.json(doc, { headers: { ETag: revision } });
    }
    if (path.includes('/settings/people-inference')) {
      if (request.method !== 'GET' && request.headers.get('If-Match') !== revision) return Response.json({ message: 'Config changed' }, { status: 412 });
      // The daemon's fingerprint covers the model, so the changed profile needs a new check.
      const fingerprint = revision === '"s1"' ? 'fingerprint-primary' : 'fingerprint-two';
      if (path.endsWith('/check')) {
        checkedFingerprints.add(fingerprint);
        return Response.json({ ok: true, fingerprint });
      }
      if (path.endsWith('/consent')) consented = true;
      if (path.endsWith('/select')) selected = true;
      return Response.json({
        profiles: [{ ...inferenceProfile, model: revision === '"s1"' ? 'model-one' : 'model-two', fingerprint, checked: checkedFingerprints.has(fingerprint), consent_active: consented }],
        configured_enabled: selected, running_enabled: false, pending_restart: selected,
      }, { headers: { ETag: revision } });
    }
  });
  render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'people_catalog' });
  await screen.findByText('model-one');
  await fireEvent.click(screen.getByRole('button', { name: 'Check provider' }));
  await screen.findByLabelText('I confirm this exact disclosure');
  if (trigger === 'Server settings save and return') {
    await fireEvent.click(screen.getByRole('button', { name: 'Advanced' }));
    await fireEvent.input(await screen.findByLabelText('Stop when idle after'), { target: { value: '15m' } });
    await fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Save changes' })).toBeNull());
    await fireEvent.click(screen.getByRole('button', { name: 'People' }));
  } else if (trigger === 'settings save' || trigger === 'settings conflict') {
    await fireEvent.click(screen.getByRole('switch', { name: 'Look people up' }));
    await fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
    if (trigger === 'settings conflict') await screen.findByText('The settings changed on disk. The latest are loaded. Review your changes and save again.');
  } else if (trigger === 'provider create conflict') {
    await fireEvent.click(screen.getByRole('button', { name: 'Add Exa' }));
    await fireEvent.input(screen.getByLabelText('Exa name'), { target: { value: 'exa-primary' } });
    await fireEvent.submit(screen.getByRole('form', { name: 'Add Exa' }));
    await screen.findByText('The settings changed on disk. The latest are loaded. Try again.');
  } else {
    await fireEvent.input(screen.getByLabelText('primary endpoint'), { target: { value: 'https://changed.example.test' } });
    await fireEvent.click(screen.getByRole('button', { name: 'Save primary provider' }));
    if (trigger === 'provider save conflict') await screen.findByText('The settings changed on disk. The latest are loaded. Review this provider and save again.');
  }
  await screen.findByText('model-two');
  expect(screen.queryByLabelText('I confirm this exact disclosure')).toBeNull();
  await fireEvent.click(screen.getByRole('button', { name: 'Check provider' }));
  await screen.findByLabelText('I confirm this exact disclosure');
  expect(seen.filter(request => request.path.endsWith('/check')).map(request => request.ifMatch)).toEqual(['"s1"', '"s2"']);

  if (trigger === 'Server settings save and return') {
    await fireEvent.click(screen.getByLabelText('I confirm this exact disclosure'));
    await fireEvent.click(screen.getByRole('button', { name: 'Grant consent' }));
    await waitFor(() => expect(screen.getByRole('button', { name: 'Select and enable' })).toHaveProperty('disabled', false));
    await fireEvent.click(screen.getByRole('button', { name: 'Select and enable' }));
    await waitFor(() => expect(selected).toBe(true));
    expect(seen.find(request => request.path.endsWith('/select'))?.ifMatch).toBe('"s2"');
    expect(screen.queryByText('People sweep settings changed on disk. Reload and review your changes before trying again.')).toBeNull();
  }
  if (trigger === 'provider create conflict') {
    await fireEvent.submit(screen.getByRole('form', { name: 'Add Exa' }));
    await screen.findByRole('article', { name: 'exa-primary' });
    const writes = seen.filter(request => request.method === 'PUT');
    expect(writes.map(request => request.ifMatch)).toEqual(['"s1"', '"s2"']);
    expect(writes[1].body).toMatchObject({ kind: 'exa', enabled: false, endpoint: 'https://api.exa.ai/search', mode: 'people', num_results: 1, allowed_identifiers: ['public_profile_url'], target_keys: ['2068efb0-9808-498b-ac3a-8e0a87d4513a'], allow_sensitive_targets: false, retention_posture: '', training_posture: '', refresh_interval: '720h', request_timeout: '1m', max_retries: 5, max_requests_per_run: 10, max_requests_per_day: 100 });
    expect(writes[1].body).not.toHaveProperty('api_key_env');
    expect(writes[1].body).not.toHaveProperty('max_cost_usd_micros_per_day');
  }
});

it('refreshes the shared config revision when creating a profile succeeds before its key fails', async () => {
  let revision = '"s1"';
  let created = false;
  const doc = settingsDoc();
  const { client, operationsController, onStatusChange, seen } = fixture(doc, request => {
    const path = new URL(request.url).pathname;
    if (path === '/api/v1/settings' && request.method === 'GET') return Response.json(doc, { headers: { ETag: revision } });
    if (path.includes('/settings/people-inference')) {
      if (request.method === 'PUT' && path.endsWith('/key')) return Response.json({ message: 'Key store unavailable' }, { status: 503 });
      if (request.method === 'PUT') { created = true; revision = '"s2"'; }
      return Response.json({ profiles: created ? [inferenceProfile] : [], configured_enabled: false, running_enabled: false, pending_restart: created }, { headers: { ETag: revision } });
    }
    if (request.method === 'PATCH' && request.headers.get('If-Match') !== revision) return Response.json({ message: 'Config changed' }, { status: 412 });
  });
  render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'advanced' });
  await fireEvent.input(await screen.findByLabelText('Stop when idle after'), { target: { value: '15m' } });
  await fireEvent.click(screen.getByRole('button', { name: 'People' }));
  for (const [label, value] of [['Profile name', 'primary'], ['Model ID', 'model-one'], ['API key', 'synthetic-profile-key'], ['Archive data since (YYYY-MM-DD)', '2025-01-01'], ['Retention statement', 'No retention'], ['Training statement', 'No training']]) {
    await fireEvent.input(await screen.findByLabelText(label), { target: { value } });
  }
  await fireEvent.click(screen.getByRole('checkbox', { name: 'Conversation text' }));
  await fireEvent.click(screen.getByRole('radio', { name: 'Exclude sensitive content' }));
  await fireEvent.click(screen.getByRole('button', { name: 'Create profile' }));
  await screen.findByText('Key store unavailable');
  await fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
  await waitFor(() => expect(seen.find(request => request.method === 'PATCH')?.ifMatch).toBe('"s2"'));
});

it('clears the settings load error after a successful Retry', async () => {
  let reads = 0;
  const { client, operationsController, onStatusChange } = fixture(settingsDoc(), request => {
    if (new URL(request.url).pathname === '/api/v1/settings' && request.method === 'GET' && ++reads === 1) {
      return Response.json({ message: 'Temporary settings read failure' }, { status: 503 });
    }
  });
  render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'browser' });
  await screen.findByText("Can't load settings");
  await fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
  await screen.findByLabelText('Theme');
  expect(screen.queryByRole('alert')).toBeNull();
});

it('marks failed coverage refreshes unavailable without hiding Overview', async () => {
  let coverageReads = 0;
  const { client, operationsController, onStatusChange } = fixture(settingsDoc(), request => {
    if (request.url.endsWith('/operations/status')) return Response.json({ lanes: lanes(lane('message_embedding')) });
    if (request.url.includes('/search/coverage')) {
      return ++coverageReads === 1
        ? Response.json({ eligible_count: 10, embedded_count: 0, percentage: 0, cache_revision: 'cache-1', status: 'unavailable', actions: ['build_index'] })
        : Response.json({ error: 'vector_generation_changed' }, { status: 503 });
    }
  });
  render(SettingsWorkspace, { client, operationsController, onStatusChange });
  await screen.findByRole('button', { name: 'Build index, Search by meaning' });
  await fireEvent.click(screen.getByRole('button', { name: 'Refresh feature status' }));
  const features = screen.getByRole('list', { name: 'Features' });
  const row = features.querySelector<HTMLElement>('[data-feature="message_embedding"]')!;
  await waitFor(() => expect(within(row).queryByRole('button', { name: 'Build index, Search by meaning' })).toBeNull());
  expect(within(row).getByText('Unavailable')).toBeDefined();
  expect(within(features).getByText('Source sync')).toBeDefined();
});

it('follows an index build started and ended elsewhere', async () => {
  let running = false;
  let failed = false;
  const run = (state: 'running' | 'failed') => ({ id: 'run-1', kind: 'message_embedding' as const, lane: 'messages' as const, state, started_at: '2026-01-01T00:00:00Z', counters: [] });
  const { client, operationsController, onStatusChange } = fixture(settingsDoc(), request => {
    if (request.url.endsWith('/operations/status')) {
      return Response.json({ lanes: lanes(lane('message_embedding', running ? { active: run('running') } : failed ? { latest: run('failed') } : {})) });
    }
    if (request.url.includes('/search/coverage')) {
      return Response.json({ eligible_count: 10, embedded_count: 0, percentage: 0, cache_revision: 'cache-1', status: running ? 'initializing' : 'unavailable', actions: running ? [] : ['build_index'] });
    }
  });
  render(SettingsWorkspace, { client, operationsController, onStatusChange });
  const name = 'Build index, Search by meaning';
  await screen.findByRole('button', { name });
  running = true;
  await operationsController.refreshStatus(true);
  await waitFor(() => expect(screen.queryByRole('button', { name })).toBeNull());
  running = false;
  failed = true;
  await operationsController.refreshStatus(true);
  await screen.findByRole('button', { name });
});

it.each([
  { name: 'Search by meaning', kind: 'message_embedding' as const, path: '/embeddings/status', status: { ...embeddingStatus, current: 2, pending: 8 } },
  { name: 'Visual search', kind: 'visual_embedding' as const, path: '/multimodal/status', status: { ...visualStatus, current: 2 } },
])('clears $name progress when a refresh fails over the network', async ({ name, kind, path, status }) => {
  let offline = false;
  const { client, operationsController, onStatusChange } = fixture(settingsDoc(), request => {
    if (request.url.endsWith('/operations/status')) return Response.json({ lanes: lanes(lane(kind, { active: { id: 'run-1', kind, lane: lane(kind).lane, state: 'running', started_at: '2026-01-01T00:00:00Z', counters: [] } })) });
    if (request.url.endsWith(path)) {
      if (offline) throw new TypeError('Failed to fetch');
      return Response.json(status);
    }
  });
  render(SettingsWorkspace, { client, operationsController, onStatusChange });
  await screen.findByRole('list', { name: 'Features' });
  const row = document.querySelector<HTMLElement>(`[data-feature="${kind}"]`)!;
  await within(row).findByText('Building 2 of 10');
  offline = true;
  await fireEvent.click(screen.getByRole('button', { name: 'Refresh feature status' }));
  expect(await within(row).findByText('Running')).toBeDefined();
  expect(within(row).queryByText('Building 2 of 10')).toBeNull();
});

it('refreshes a pending message rebuild and keeps Contacts available', async () => {
  let building = false;
  let reads = 0;
  let finish!: (response: Response) => void;
  let sent!: () => void;
  const pending = new Promise<Response>(resolve => { finish = resolve; });
  // The fake server reads the build request's body before it records the build, so
  // later status reads wait for it the way the daemon registers a build on arrival.
  const buildSent = new Promise<void>(resolve => { sent = resolve; });
  const status = () => Response.json({ lanes: lanes(lane('message_embedding', building ? { active: { id: 'build-1', kind: 'message_embedding', lane: 'messages', state: 'running', started_at: '2026-01-01T00:00:00Z', counters: [] } } : {}), lane('carddav_sync', { supported_actions: ['carddav_sync'] })) });
  const { client, operationsController, onStatusChange, seen } = fixture(settingsDoc(), request => {
    if (request.url.endsWith('/operations/status')) return ++reads === 1 ? status() : buildSent.then(status);
    if (request.url.includes('/search/coverage')) return Response.json({ eligible_count: 10, embedded_count: 0, percentage: 0, cache_revision: 'cache-1', status: 'unavailable', actions: ['build_index'] });
    if (request.url.endsWith('/cli/run')) { building = true; sent(); return pending; }
  });
  render(SettingsWorkspace, { client, operationsController, onStatusChange });
  await fireEvent.click(await screen.findByRole('button', { name: 'Build index, Search by meaning' }));
  try {
    await fireEvent.click(screen.getByRole('button', { name: 'Confirm build' }));
    await waitFor(() => expect(seen.some(request => request.path === '/api/v1/cli/run')).toBe(true));
    const row = document.querySelector<HTMLElement>('[data-feature="message_embedding"]')!;
    await waitFor(() => {
      expect(within(row).getByText('Running')).toBeDefined();
      const button = within(row).getByRole('button', { name: 'Build index, Search by meaning' });
      expect(button).toHaveProperty('disabled', true);
      expect(button.textContent).toContain('Working…');
    });
    expect(seen.filter(request => request.path === '/api/v1/operations/status')).toHaveLength(2);
    expect(screen.getByRole('button', { name: 'Sync now, Contacts' })).toHaveProperty('disabled', false);
  } finally {
    building = false;
    finish(new Response('{"type":"complete"}\n'));
  }
  await waitFor(() => expect(screen.getByRole('button', { name: 'Build index, Search by meaning' })).toHaveProperty('disabled', false));
});

const localStatus = (status: Record<string, unknown> = {}) => ({ host: 'archive.example.test', enabled: false, provider: '', download_bytes: 290000000, done_bytes: 0, total_bytes: 0, phase: 'idle', running: false, ...status });
const localPosts = (seen: Seen[]) => seen.filter(request => request.path === '/api/v1/embeddings/local' && request.method === 'POST');

it.each(['http 503', 'network'] as const)('shows status diagnostics and refreshes after an initial %s failure', async failure => {
  let reads = 0;
  const { client, operationsController, seen } = fixture(settingsDoc(), async request => {
    if (new URL(request.url).pathname !== '/api/v1/embeddings/local') return;
    if (++reads === 1) {
      if (failure === 'network') throw new TypeError('Network interrupted');
      return Response.json({ error: 'unavailable', message: 'sqlite-vec support is not compiled in; rebuild with `make build`, then re-run setup' }, { status: 503 });
    }
    if (reads === 2) return Response.json(localStatus({ phase: 'downloading', running: true, done_bytes: 1000, total_bytes: 290000000 }));
    return Response.json({ error: 'unavailable', message: 'toml: line 3: expected value but found "=" instead' }, { status: 503 });
  });
  render(SettingsWorkspace, { client, operationsController });
  await screen.findByRole('button', { name: 'Set up Search by meaning' });
  const generic = document.querySelector<HTMLElement>('[data-feature="message_embedding"]')!;
  expect(within(generic).queryByRole('button', { name: 'Turn on' })).toBeNull();
  if (failure === 'http 503') expect((await within(generic).findByRole('alert')).textContent).toBe('sqlite-vec support is not compiled in; rebuild with `make build`, then re-run setup.');
  await fireEvent.click(failure === 'http 503' ? within(generic).getByRole('button', { name: 'Retry, Search by meaning' }) : screen.getByRole('button', { name: 'Refresh feature status' }));
  await screen.findByRole('progressbar', { name: 'Search by meaning setup' });
  const row = document.querySelector<HTMLElement>('[data-feature="message_embedding"]')!;
  expect((await within(row).findByRole('alert', {}, { timeout: 3000 })).textContent).toBe('toml: line 3: expected value but found "=" instead.');
  expect(within(row).queryByRole('progressbar', { name: 'Search by meaning setup' })).toBeNull();
  expect(within(row).queryByRole('button', { name: 'Turn on' })).toBeNull();
  await fireEvent.click(within(row).getByRole('button', { name: 'Retry, Search by meaning' }));
  await waitFor(() => expect(reads).toBe(4));
  expect(localPosts(seen)).toEqual([]);
});

it.each(['http', 'network'] as const)('turns on local search once and keeps unrelated drafts after %s polling failure', async failure => {
  let phase = 'idle';
  let enabled = false;
  let failed = false;
  let retrying = false;
  let releaseActivation!: () => void;
  let releaseRetry!: () => void;
  const activation = new Promise<void>(resolve => { releaseActivation = resolve; });
  const retry = new Promise<void>(resolve => { releaseRetry = resolve; });
  const { client, operationsController, seen } = fixture(settingsDoc(), async request => {
    if (new URL(request.url).pathname !== '/api/v1/embeddings/local') return;
    if (request.method === 'POST') {
      phase = 'indexing'; enabled = true;
      await activation;
      return Response.json(localStatus({ host: '', download_bytes: 0, running: true }), { status: 202 });
    } else if (phase !== 'idle' && !failed) {
      failed = true;
      if (failure === 'network') throw new TypeError('Network interrupted');
      return new Response('', { status: 503 });
    } else if (phase !== 'idle' && !retrying) {
      retrying = true;
      await retry;
    }
    return Response.json(localStatus({ enabled, provider: enabled ? 'builtin' : '', phase, running: phase !== 'idle' }));
  });
  render(SettingsWorkspace, { client, operationsController, category: 'browser' });
  await chooseSelectOption(await screen.findByLabelText('Search opens in'), 'Best match');
  await fireEvent.click(screen.getByRole('button', { name: 'Overview' }));
  const turnOn = await screen.findByRole('button', { name: 'Turn on' });
  await fireEvent.click(turnOn);
  await fireEvent.click(turnOn);
  expect(localPosts(seen).map(request => request.body)).toEqual([undefined]);
  releaseActivation();
  await screen.findByRole('status', { name: 'Search by meaning setup' });
  expect(screen.queryByRole('dialog')).toBeNull();
  await waitFor(() => expect(failed).toBe(true));
  await waitFor(() => expect(retrying).toBe(true), { timeout: 3000 });
  expect(screen.getByText('Keyword search works meanwhile')).toBeDefined();
  phase = 'idle'; enabled = true;
  releaseRetry();
  await screen.findByText('On', {}, { timeout: 3000 });
  expect(screen.queryByRole('status', { name: 'Search by meaning setup' })).toBeNull();
  expect(screen.getByText('1 unsaved change')).toBeDefined();
});

it('reloads settings once when a followed setup starts indexing', async () => {
  vi.useFakeTimers();
  let phase = 'downloading';
  const doc = settingsDoc();
  const { client, operationsController, seen } = fixture(doc, request => {
    if (new URL(request.url).pathname !== '/api/v1/embeddings/local') return;
    return Response.json(localStatus({ phase, running: true }));
  });
  render(SettingsWorkspace, { client, operationsController, category: 'search' });
  await act(async () => { await vi.advanceTimersByTimeAsync(0); });
  const toggle = () => screen.getByRole('switch', { name: 'Semantic search' }) as HTMLInputElement;
  const settingsReads = () => seen.filter(request => request.path === '/api/v1/settings' && request.method === 'GET').length;
  expect(toggle().checked).toBe(false);
  const mounted = settingsReads();
  // Setup saves the switch before it starts indexing.
  phase = 'indexing';
  (doc.settings as Setting[]).find(candidate => candidate.key === 'vector.enabled')!.value = typed(true);
  await act(async () => { await vi.advanceTimersByTimeAsync(5000); });
  expect(toggle().checked).toBe(true);
  expect(settingsReads()).toBe(mounted + 1);
});

it.each([
  { coverage: 'incomplete', counts: { eligible_count: 10, embedded_count: 2, percentage: 20 }, actions: [] },
  { coverage: 'unavailable', counts: { eligible_count: 0, embedded_count: 0, percentage: 0 }, actions: ['build_index'] },
] as const)('retries a failed local search setup with a $coverage index', async ({ coverage, counts, actions }) => {
  const { client, operationsController, seen } = fixture(settingsDoc(), request => {
    const path = new URL(request.url).pathname;
    if (path === '/api/v1/operations/status') return Response.json({ lanes: lanes(lane('message_embedding')) });
    if (path === '/api/v1/search/coverage') return Response.json({ ...counts, cache_revision: 'cache-1', status: coverage, actions });
    if (path === '/api/v1/embeddings/local' && request.method === 'POST') return Response.json(localStatus({ enabled: true, provider: 'builtin', running: true }), { status: 202 });
    if (path === '/api/v1/embeddings/local') return Response.json(localStatus({ enabled: true, provider: 'builtin', error: 'Index build failed.' }));
  });
  render(SettingsWorkspace, { client, operationsController });
  await screen.findByRole('list', { name: 'Features' });
  const row = () => document.querySelector<HTMLElement>('[data-feature="message_embedding"]')!;
  await waitFor(() => expect(within(row()).getByText('Index build failed.')).toBeDefined(), { timeout: 3000 });
  expect(within(row()).getAllByRole('button', { name: 'Retry, Search by meaning' })).toHaveLength(1);
  await fireEvent.click(within(row()).getByRole('button', { name: 'Retry, Search by meaning' }));
  await waitFor(() => expect(localPosts(seen)).toHaveLength(1));
  expect(seen.filter(request => request.path === '/api/v1/cli/run')).toEqual([]);
});

it('builds the index after a failed local status read without turning on local search', async () => {
  const { client, operationsController, seen } = fixture(settingsDoc(), request => {
    const path = new URL(request.url).pathname;
    if (path === '/api/v1/operations/status') return Response.json({ lanes: lanes(lane('message_embedding')) });
    if (path === '/api/v1/search/coverage') return Response.json({ eligible_count: 10, embedded_count: 0, percentage: 0, cache_revision: 'cache-1', status: 'unavailable', actions: ['build_index'] });
    if (path === '/api/v1/cli/run') return new Response('{"type":"complete"}\n');
    if (path === '/api/v1/embeddings/local' && request.method === 'GET') return Response.json({ error: 'unavailable', message: 'toml: line 3: expected value but found "=" instead' }, { status: 503 });
  });
  render(SettingsWorkspace, { client, operationsController });
  await fireEvent.click(await screen.findByRole('button', { name: 'Build index, Search by meaning' }));
  await fireEvent.click(screen.getByRole('button', { name: 'Confirm build' }));
  await waitFor(() => expect(seen.filter(request => request.path === '/api/v1/cli/run')).toHaveLength(1));
  await waitFor(() => expect(screen.getByRole('button', { name: 'Build index, Search by meaning' })).toHaveProperty('disabled', false));
  expect(localPosts(seen)).toEqual([]);
});

it.each([
  { provider: 'configured', local: { enabled: true, provider: 'configured' } },
  { provider: 'built-in', local: { enabled: true, provider: 'builtin' } },
] as const)('offers Retry on the $provider row when a failed build leaves no Build index', async ({ local }) => {
  let runs = 0;
  let finish!: (response: Response) => void;
  const pending = new Promise<Response>(resolve => { finish = resolve; });
  const { client, operationsController, seen } = fixture(settingsDoc(), request => {
    const path = new URL(request.url).pathname;
    if (path === '/api/v1/operations/status') return Response.json({ lanes: lanes(lane('message_embedding')) });
    // The failed build left a partial index and nothing running, so the server offers no build action.
    if (path === '/api/v1/search/coverage') return Response.json(runs ? { eligible_count: 10, embedded_count: 2, percentage: 20, cache_revision: 'cache-1', status: 'incomplete', actions: [] } : { eligible_count: 10, embedded_count: 0, percentage: 0, cache_revision: 'cache-1', status: 'unavailable', actions: ['build_index'] });
    if (path === '/api/v1/cli/run') return ++runs === 1 ? Response.json({ error: 'internal', message: 'embedding endpoint failed' }, { status: 500 }) : pending;
    if (path === '/api/v1/embeddings/local') return Response.json(localStatus(local));
  });
  render(SettingsWorkspace, { client, operationsController });
  const row = () => document.querySelector<HTMLElement>('[data-feature="message_embedding"]')!;
  await fireEvent.click(await screen.findByRole('button', { name: 'Build index, Search by meaning' }));
  await fireEvent.click(screen.getByRole('button', { name: 'Confirm build' }));
  await waitFor(() => expect(within(row()).queryByRole('button', { name: 'Build index, Search by meaning' })).toBeNull());
  const retry = await within(row()).findByRole('button', { name: 'Retry, Search by meaning' });
  // Matches the Retry a failed build shows while Build index is still offered.
  expect(retry.classList.contains('kit-button--info')).toBe(true);
  await fireEvent.click(retry);
  try {
    await waitFor(() => expect(seen.filter(request => request.path === '/api/v1/cli/run')).toHaveLength(2));
    expect(seen.filter(request => request.path === '/api/v1/cli/run')[1].body).toEqual({ args: ['embeddings', 'build', '--backstop', '--yes'] });
    const working = within(row()).getByRole('button', { name: 'Retry, Search by meaning' });
    expect(working).toHaveProperty('disabled', true);
    expect(working.textContent).toContain('Working…');
  } finally {
    finish(new Response('{"type":"complete"}\n'));
  }
});

it('offers no Retry when the build is rejected because another one is already running', async () => {
  let runs = 0;
  const { client, operationsController, onStatusChange } = fixture(settingsDoc(), request => {
    const path = new URL(request.url).pathname;
    if (path === '/api/v1/operations/status') return Response.json({ lanes: lanes(lane('message_embedding')) });
    if (path === '/api/v1/search/coverage') return Response.json(runs ? { eligible_count: 10, embedded_count: 0, percentage: 0, cache_revision: 'cache-1', status: 'initializing', actions: [] } : { eligible_count: 10, embedded_count: 0, percentage: 0, cache_revision: 'cache-1', status: 'unavailable', actions: ['build_index'] });
    if (path === '/api/v1/cli/run') { runs += 1; return Response.json({ error: 'conflict', message: 'a build is already running' }, { status: 409 }); }
  });
  render(SettingsWorkspace, { client, operationsController, onStatusChange });
  await fireEvent.click(await screen.findByRole('button', { name: 'Build index, Search by meaning' }));
  await fireEvent.click(screen.getByRole('button', { name: 'Confirm build' }));
  const row = document.querySelector<HTMLElement>('[data-feature="message_embedding"]')!;
  await within(row).findByText('Initializing');
  await waitFor(() => expect(screen.getByRole('alert').textContent).toContain('already running'));
  expect(within(row).queryByRole('button', { name: 'Retry, Search by meaning' })).toBeNull();
});

it('offers Retry after a manual index build fails and drops it once a build succeeds', async () => {
  let runs = 0;
  const { client, operationsController, seen } = fixture(settingsDoc(), request => {
    const path = new URL(request.url).pathname;
    if (path === '/api/v1/operations/status') return Response.json({ lanes: lanes(lane('message_embedding')) });
    if (path === '/api/v1/search/coverage') return Response.json({ eligible_count: 10, embedded_count: 0, percentage: 0, cache_revision: 'cache-1', status: 'unavailable', actions: ['build_index'] });
    if (path === '/api/v1/cli/run') return ++runs === 1 ? Response.json({ error: 'internal', message: 'disk full' }, { status: 500 }) : new Response('{"type":"complete"}\n');
  });
  render(SettingsWorkspace, { client, operationsController });
  const row = () => document.querySelector<HTMLElement>('[data-feature="message_embedding"]')!;
  await fireEvent.click(await screen.findByRole('button', { name: 'Build index, Search by meaning' }));
  await fireEvent.click(screen.getByRole('button', { name: 'Confirm build' }));
  await waitFor(() => expect(within(row()).getByRole('button', { name: 'Retry, Search by meaning' })).toBeDefined());
  expect(screen.getByRole('alert').textContent).toContain('disk full');
  await fireEvent.click(within(row()).getByRole('button', { name: 'Retry, Search by meaning' }));
  await fireEvent.click(within(row()).getByRole('button', { name: 'Confirm build' }));
  await waitFor(() => expect(within(row()).getByRole('button', { name: 'Build index, Search by meaning' })).toBeDefined());
  expect(screen.queryByRole('alert')).toBeNull();
  expect(seen.filter(request => request.path === '/api/v1/cli/run')).toHaveLength(2);
});

const unavailableCoverage = { eligible_count: 10, embedded_count: 0, percentage: 0, cache_revision: 'cache-1', status: 'unavailable', actions: ['build_index'] };
const searchRow = () => document.querySelector<HTMLElement>('[data-feature="message_embedding"]')!;
const savedCustom = { provider: 'configured', download_bytes: 0, host: '' };

it('offers Retry and Turn off for a saved custom provider that failed to start', async () => {
  let fixed = false;
  const { client, operationsController, seen } = fixture(settingsDoc(), request => {
    const path = new URL(request.url).pathname;
    if (path === '/api/v1/operations/status') return Response.json({ lanes: lanes(lane('message_embedding')) });
    if (path === '/api/v1/search/coverage') return Response.json(unavailableCoverage);
    if (path === '/api/v1/embeddings/local' && request.method === 'POST') { fixed = true; return Response.json(localStatus({ ...savedCustom, running: true }), { status: 202 }); }
    if (path === '/api/v1/embeddings/local') return Response.json(fixed ? localStatus({ ...savedCustom, enabled: true }) : localStatus({ ...savedCustom, error: "Search by meaning couldn't start: key saved for a different provider" }));
  });
  render(SettingsWorkspace, { client, operationsController });
  expect((await within(await screen.findByRole('list', { name: 'Features' })).findByText("Search by meaning couldn't start: key saved for a different provider.")).tagName).toBe('P');
  expect(within(searchRow()).getByRole('button', { name: 'Turn off, Search by meaning' })).toBeDefined();
  await fireEvent.click(within(searchRow()).getByRole('button', { name: 'Retry' }));
  expect(localPosts(seen)).toHaveLength(1);
  await waitFor(() => expect(within(searchRow()).queryByRole('alert')).toBeNull(), { timeout: 3000 });
  await waitFor(() => expect(within(searchRow()).queryByRole('button', { name: 'Retry' })).toBeNull(), { timeout: 3000 });
  await within(searchRow()).findByRole('button', { name: 'Turn off, Search by meaning' });
  expect(localPosts(seen)).toHaveLength(1);
});

it('shows a saved custom provider only while startup runs or after it failed', async () => {
  vi.useFakeTimers();
  let reads = 0;
  let release!: () => void;
  const startup = new Promise<void>(resolve => { release = resolve; });
  const { client, operationsController, seen } = fixture(settingsDoc(), async request => {
    const path = new URL(request.url).pathname;
    if (path === '/api/v1/operations/status') return Response.json({ lanes: lanes(lane('message_embedding')) });
    if (path === '/api/v1/search/coverage') return Response.json({ error: 'unavailable', message: 'coverage unavailable' }, { status: 503 });
    if (path === '/api/v1/embeddings/local') {
      reads += 1;
      if (reads === 1) return Response.json(localStatus({ ...savedCustom, running: true }));
      if (reads >= 2) { await startup; return Response.json(localStatus({ ...savedCustom, error: "Search by meaning couldn't start: model files are missing" })); }
    }
  });
  render(SettingsWorkspace, { client, operationsController });
  await act(async () => { await vi.advanceTimersByTimeAsync(0); });
  expect(within(screen.getByRole('list', { name: 'Features' })).getByText('Turning on')).toBeDefined();
  expect(within(searchRow()).queryByRole('button', { name: 'Retry' })).toBeNull();
  release();
  await act(async () => { await vi.advanceTimersByTimeAsync(1000); });
  expect(within(searchRow()).getByRole('alert').textContent).toBe("Search by meaning couldn't start: model files are missing.");
  expect(within(searchRow()).getByRole('button', { name: 'Retry' })).toBeDefined();
  const localReads = () => seen.filter(request => request.path === '/api/v1/embeddings/local' && request.method === 'GET').length;
  const settled = localReads();
  await act(async () => { await vi.advanceTimersByTimeAsync(5000); });
  expect(localReads()).toBe(settled);
});

it.each([
  { state: 'on with Ollama', local: { enabled: true, provider: 'ollama', download_bytes: 0 }, chip: 'On · Ollama' },
  { state: 'indexing', local: { enabled: true, provider: 'builtin', phase: 'indexing', running: true }, chip: 'Turning on' },
])('turns off search by meaning while it is $state', async ({ local, chip }) => {
  let off = false;
  let finish!: () => void;
  const stopped = new Promise<void>(resolve => { finish = resolve; });
  const { client, operationsController, seen } = fixture(settingsDoc(), async request => {
    const path = new URL(request.url).pathname;
    if (path === '/api/v1/operations/status') return Response.json({ lanes: lanes(lane('message_embedding')) });
    if (path === '/api/v1/search/coverage') return Response.json(readyCoverage);
    if (path !== '/api/v1/embeddings/local') return;
    if (request.method === 'DELETE') { await stopped; off = true; return new Response(null, { status: 204 }); }
    return Response.json(localStatus(off ? { provider: local.provider, download_bytes: 0 } : local));
  });
  render(SettingsWorkspace, { client, operationsController });
  const turnOff = await screen.findByRole('button', { name: 'Turn off, Search by meaning' });
  expect(within(searchRow()).getByText(chip, { selector: '.kit-chip__label' })).toBeDefined();
  await fireEvent.click(turnOff);
  expect(turnOff).toHaveProperty('disabled', true);
  finish();
  await within(searchRow()).findByRole('button', { name: 'Turn on' });
  expect(within(searchRow()).queryByRole('button', { name: 'Turn off, Search by meaning' })).toBeNull();
  expect(seen.filter(request => request.method === 'GET' && request.path === '/api/v1/settings').length).toBeGreaterThan(1);
  expect(screen.queryByRole('alert')).toBeNull();
  expect(seen.filter(request => request.path === '/api/v1/embeddings/local' && request.method === 'DELETE')).toHaveLength(1);
  expect(localPosts(seen)).toEqual([]);
});

it('offers no Turn off during the first download', async () => {
  const { client, operationsController } = fixture(settingsDoc(), request => {
    if (new URL(request.url).pathname === '/api/v1/operations/status') return Response.json({ lanes: lanes(lane('message_embedding')) });
    if (new URL(request.url).pathname === '/api/v1/embeddings/local') return Response.json(localStatus({ enabled: true, provider: 'builtin', phase: 'downloading', running: true }));
  });
  render(SettingsWorkspace, { client, operationsController });
  await within(await screen.findByRole('list', { name: 'Features' })).findByText('Turning on');
  expect(within(searchRow()).queryByRole('button', { name: /Turn o/ })).toBeNull();
});

it('keeps search on and reports a failed Turn off without turning it on', async () => {
  const { client, operationsController, seen } = fixture(settingsDoc(), request => {
    const path = new URL(request.url).pathname;
    if (path === '/api/v1/operations/status') return Response.json({ lanes: lanes(lane('message_embedding')) });
    if (path === '/api/v1/search/coverage') return Response.json(readyCoverage);
    if (path !== '/api/v1/embeddings/local') return;
    if (request.method === 'DELETE') return Response.json({ error: 'unavailable', message: 'config.toml is read-only' }, { status: 503 });
    return Response.json(localStatus({ enabled: true, provider: 'builtin' }));
  });
  render(SettingsWorkspace, { client, operationsController });
  await fireEvent.click(await screen.findByRole('button', { name: 'Turn off, Search by meaning' }));
  expect((await screen.findByRole('alert')).textContent).toContain('config.toml is read-only');
  expect(within(searchRow()).queryByRole('button', { name: /Retry/ })).toBeNull();
  expect(screen.getByRole('button', { name: 'Turn off, Search by meaning' })).toHaveProperty('disabled', false);
  expect(localPosts(seen)).toEqual([]);
});

it('offers a disabled custom provider Turn on', async () => {
  const { client, operationsController, seen } = fixture(settingsDoc(), request => {
    const path = new URL(request.url).pathname;
    if (path === '/api/v1/operations/status') return Response.json({ lanes: lanes(lane('message_embedding')) });
    if (path === '/api/v1/embeddings/local') return Response.json(localStatus(savedCustom), { status: request.method === 'POST' ? 202 : 200 });
  });
  render(SettingsWorkspace, { client, operationsController });
  await fireEvent.click(await screen.findByRole('button', { name: 'Turn on' }));
  await waitFor(() => expect(localPosts(seen)).toHaveLength(1));
});

const readyCoverage = { eligible_count: 10, embedded_count: 10, percentage: 100, cache_revision: 'cache-1', status: 'ready', actions: [] };

it('shows a failed provider setup and retries it through Turn on while an older index stays ready', async () => {
  let phase = 'failed';
  const { client, operationsController, seen } = fixture(settingsDoc(), request => {
    const path = new URL(request.url).pathname;
    if (path === '/api/v1/operations/status') return Response.json({ lanes: lanes(lane('message_embedding')) });
    if (path === '/api/v1/search/coverage') return Response.json(readyCoverage);
    if (path === '/api/v1/embeddings/local' && request.method === 'POST') { phase = 'running'; return Response.json(localStatus({ ...savedCustom, enabled: true, running: true }), { status: 202 }); }
    if (path === '/api/v1/embeddings/local') {
      if (phase === 'running') { phase = 'done'; return Response.json(localStatus({ ...savedCustom, enabled: true, running: true })); }
      return Response.json(localStatus({ ...savedCustom, enabled: true, ...(phase === 'failed' ? { error: 'Index publication failed.' } : {}) }));
    }
  });
  render(SettingsWorkspace, { client, operationsController });
  await within(await screen.findByRole('list', { name: 'Features' })).findByText('Index publication failed.');
  await fireEvent.click(within(searchRow()).getByRole('button', { name: 'Retry, Search by meaning' }));
  await waitFor(() => expect(localPosts(seen)).toHaveLength(1));
  await waitFor(() => expect(within(searchRow()).queryByRole('alert')).toBeNull(), { timeout: 4000 });
  await waitFor(() => expect(within(searchRow()).queryByRole('button', { name: /Retry/ })).toBeNull(), { timeout: 4000 });
  expect(seen.filter(request => request.path === '/api/v1/cli/run')).toEqual([]);
});

it('retries a failed provider setup through Turn on while the index is incomplete', async () => {
  let failed = true;
  const { client, operationsController, seen } = fixture(settingsDoc(), request => {
    const path = new URL(request.url).pathname;
    if (path === '/api/v1/operations/status') return Response.json({ lanes: lanes(lane('message_embedding')) });
    if (path === '/api/v1/search/coverage') return Response.json({ eligible_count: 10, embedded_count: 2, percentage: 20, cache_revision: 'cache-1', status: 'incomplete', actions: [] });
    if (path === '/api/v1/embeddings/local' && request.method === 'POST') { failed = false; return Response.json(localStatus({ ...savedCustom, enabled: true, running: true }), { status: 202 }); }
    if (path === '/api/v1/embeddings/local') return Response.json(localStatus({ ...savedCustom, enabled: true, ...(failed ? { error: 'Index publication failed.' } : {}) }));
  });
  render(SettingsWorkspace, { client, operationsController });
  await within(await screen.findByRole('list', { name: 'Features' })).findByText('Index publication failed.');
  await fireEvent.click(within(searchRow()).getByRole('button', { name: 'Retry, Search by meaning' }));
  await waitFor(() => expect(localPosts(seen)).toHaveLength(1));
  expect(seen.filter(request => request.path === '/api/v1/cli/run')).toEqual([]);
});

it('keeps a followed server with an incomplete index retrying its build', async () => {
  const { client, operationsController, seen } = fixture(settingsDoc(), request => {
    const path = new URL(request.url).pathname;
    if (path === '/api/v1/operations/status') return Response.json({ lanes: lanes(lane('message_embedding')) });
    if (path === '/api/v1/search/coverage') return Response.json({ eligible_count: 10, embedded_count: 2, percentage: 20, cache_revision: 'cache-1', status: 'incomplete', actions: [] });
    if (path === '/api/v1/cli/run') return new Response('{"type":"complete"}\n');
    if (path === '/api/v1/embeddings/local') return Response.json(localStatus({ enabled: true, provider: 'server', server: 'embed.example.test/team-a', download_bytes: 0, error: 'Index build failed.' }));
  });
  render(SettingsWorkspace, { client, operationsController });
  await within(await screen.findByRole('list', { name: 'Features' })).findByText('Index build failed.');
  await fireEvent.click(within(searchRow()).getByRole('button', { name: 'Retry, Search by meaning' }));
  await waitFor(() => expect(seen.filter(request => request.path === '/api/v1/cli/run')).toHaveLength(1));
  expect(localPosts(seen)).toEqual([]);
});

it('keeps a followed server whose index chip says On free of the setup error and Retry', async () => {
  const { client, operationsController } = fixture(settingsDoc(), request => {
    const path = new URL(request.url).pathname;
    if (path === '/api/v1/operations/status') return Response.json({ lanes: lanes(lane('message_embedding')) });
    if (path === '/api/v1/search/coverage') return Response.json(readyCoverage);
    if (path === '/api/v1/embeddings/local') return Response.json(localStatus({ enabled: true, provider: 'server', server: 'embed.example.test/team-a', download_bytes: 0, error: 'Index build failed.' }));
  });
  render(SettingsWorkspace, { client, operationsController });
  await screen.findByText('On · embed.example.test/team-a');
  expect(within(searchRow()).queryByRole('alert')).toBeNull();
  expect(within(searchRow()).queryByRole('button', { name: /Retry/ })).toBeNull();
});

describe('Search by meaning tab', () => {
  it('turns on built-in search without an endpoint when no provider is set', async () => {
    const { client, operationsController, seen } = fixture(settingsDoc(), request => {
      if (new URL(request.url).pathname !== '/api/v1/embeddings/local') return;
      return Response.json(localStatus({}), { status: request.method === 'POST' ? 202 : 200 });
    });
    render(SettingsWorkspace, { client, operationsController, category: 'search' });
    await fireEvent.click(await screen.findByRole('button', { name: 'Turn on' }));
    await waitFor(() => expect(localPosts(seen)).toHaveLength(1));
    expect(seen.filter(request => request.method === 'PATCH')).toEqual([]);
    expect(seen.filter(request => request.path === '/api/v1/multimodal/status')).toEqual([]);
  });

  it('offers Turn off after saving a custom provider', async () => {
    let custom = false;
    const { client, operationsController } = fixture(settingsDoc(), request => {
      const path = new URL(request.url).pathname;
      if (path === '/api/v1/settings' && request.method === 'PATCH') { custom = true; return; }
      if (path === '/api/v1/embeddings/local') return Response.json(localStatus(custom ? { ...savedCustom, enabled: true } : {}));
    });
    render(SettingsWorkspace, { client, operationsController, category: 'search' });
    await screen.findByRole('button', { name: 'Turn on' });
    await fireEvent.input(screen.getByLabelText('Endpoint'), { target: { value: 'https://embed.example.test/v1' } });
    await fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
    await screen.findByRole('button', { name: 'Turn off, Search by meaning' });
    expect(screen.queryByRole('button', { name: 'Turn on' })).toBeNull();
  });

  it('clears a failed save error when Turn on is clicked', async () => {
    const { client, operationsController } = fixture(settingsDoc(), request => {
      const path = new URL(request.url).pathname;
      if (path === '/api/v1/settings' && request.method === 'PATCH') return Response.json({ error: 'invalid', message: 'Text embedding endpoint is required.' }, { status: 400 });
      if (path === '/api/v1/embeddings/local') return Response.json(localStatus({}), { status: request.method === 'POST' ? 202 : 200 });
    });
    render(SettingsWorkspace, { client, operationsController, category: 'search' });
    await screen.findByRole('button', { name: 'Turn on' });
    await fireEvent.click(screen.getByRole('switch', { name: 'Semantic search' }));
    await fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
    await screen.findByText('Text embedding endpoint is required.');
    await fireEvent.click(screen.getByRole('button', { name: 'Turn on' }));
    await waitFor(() => expect(screen.queryByText('Text embedding endpoint is required.')).toBeNull());
  });

  it.each(['network', 'empty 503'] as const)('offers Retry when the first local status read fails (%s)', async failure => {
    let reads = 0;
    const { client, operationsController, seen } = fixture(settingsDoc(), request => {
      if (new URL(request.url).pathname !== '/api/v1/embeddings/local') return;
      if (++reads > 1) return Response.json(localStatus({}));
      if (failure === 'network') throw new TypeError('Network interrupted');
      return new Response('', { status: 503 });
    });
    render(SettingsWorkspace, { client, operationsController, category: 'search' });
    expect((await screen.findByRole('alert')).textContent).toBe("Couldn't check built-in search.");
    expect(screen.queryByRole('button', { name: 'Set up Search by meaning' })).toBeNull();
    await fireEvent.click(screen.getByRole('button', { name: 'Retry, Search by meaning' }));
    expect(await screen.findByRole('button', { name: 'Turn on' })).toBeDefined();
    expect(screen.queryByRole('alert')).toBeNull();
    expect(localPosts(seen)).toEqual([]);
  });
});

function sharedSearchDoc(inherited: boolean) {
  const doc = settingsDoc();
  doc.settings.push(setting('vector.embeddings.dimension', 'search', 'integer', 0, { label: 'Dimension' }));
  doc.settings.push(setting('vector.preprocess.strip_html', 'search', 'boolean', true, { label: 'Strip HTML', inherited: true }));
  for (const candidate of doc.settings as Setting[]) {
    const key = candidate.key as string;
    if (inherited && (key === 'vector.enabled' || key.startsWith('vector.embeddings.'))) candidate.inherited = true;
    if (inherited && key === 'vector.enabled') candidate.value = typed(true);
  }
  return doc;
}

// jsdom's `disabled` property ignores a disabled fieldset; `:disabled` follows it, as browsers do.
const locked = (element: HTMLElement) => element.matches(':disabled');

describe('shared search server', () => {
  it('locks the switch and provider rows under a notice while leaving other settings editable', async () => {
    const doc = sharedSearchDoc(true);
    const { client, operationsController, onStatusChange } = fixture(doc);
    render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'search' });
    expect(await screen.findByText('Using the shared search server')).toBeDefined();
    const toggle = screen.getByRole('switch', { name: 'Semantic search' }) as HTMLInputElement;
    expect(toggle.checked).toBe(true);
    expect(locked(toggle)).toBe(true);
    expect(locked(screen.getByLabelText('Endpoint'))).toBe(true);
    expect(locked(screen.getByLabelText('Model'))).toBe(true);
    expect(locked(screen.getByLabelText('Dimension'))).toBe(true);
    expect(locked(screen.getByLabelText('RRF constant'))).toBe(false);
    expect(locked(screen.getByRole('switch', { name: 'Strip HTML' }))).toBe(false);
  });

  it('leaves the fields editable with no notice when the user chose their own provider', async () => {
    const { client, operationsController, onStatusChange } = fixture(sharedSearchDoc(false));
    render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'search' });
    expect(await screen.findByRole('switch', { name: 'Semantic search' })).toBeDefined();
    expect(screen.queryByText('Using the shared search server')).toBeNull();
    expect(locked(screen.getByRole('switch', { name: 'Semantic search' }))).toBe(false);
    expect(locked(screen.getByLabelText('Endpoint'))).toBe(false);
  });

  it('drops an endpoint draft when a reload shows the shared server took over the row', async () => {
    const doc = sharedSearchDoc(false);
    let conflicted = false;
    const { client, operationsController, onStatusChange, seen } = fixture(doc, request => {
      if (request.method !== 'PATCH' || conflicted) return undefined;
      conflicted = true;
      for (const candidate of doc.settings as Setting[]) {
        const key = candidate.key as string;
        if (key === 'vector.enabled' || key.startsWith('vector.embeddings.')) candidate.inherited = true;
        if (key === 'vector.enabled') candidate.value = typed(true);
        if (key === 'vector.embeddings.endpoint') candidate.value = typed('https://shared.example.test/v1');
      }
      return Response.json({ error: 'conflict' }, { status: 412 });
    });
    render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'search' });
    await fireEvent.input(await screen.findByLabelText('Endpoint'), { target: { value: 'https://typed.example.test' } });
    await fireEvent.input(screen.getByLabelText('RRF constant'), { target: { value: '70' } });
    expect(screen.getByText('2 unsaved changes.')).toBeDefined();
    await fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
    await screen.findByText('Using the shared search server');
    expect(screen.getByText('1 unsaved change.')).toBeDefined();
    expect((screen.getByLabelText('Endpoint') as HTMLInputElement).value).toBe('https://shared.example.test/v1');
    await waitFor(() => expect((screen.getByRole('button', { name: 'Save changes' }) as HTMLButtonElement).disabled).toBe(false));
    await fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
    await waitFor(() => expect(seen.filter(request => request.method === 'PATCH')).toHaveLength(2));
    expect(seen.filter(request => request.method === 'PATCH').at(-1)!.body).toEqual({ updates: [{ key: 'vector.search.rrf_k', value: { integer: 70 } }] });
  });
});

it('clears a Telegram chat save block when Discard runs from another category', async () => {
  const doc = settingsDoc();
  doc.settings.push(
    setting('telegram.chats', 'sources', 'string_array', ['chat22'], { label: 'Telegram chats' }),
    setting('telegram.exclude_chats', 'sources', 'string_array', [], { label: 'Telegram excluded chats' }),
  );
  const { client, operationsController, onStatusChange } = fixture(doc, request => {
    if (new URL(request.url).pathname === '/api/v1/telegram/chats') return Response.json({ chats: [], errors: [] });
    return undefined;
  });
  render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'sources' });
  await fireEvent.click(await screen.findByRole('button', { name: /Choose chats/ }));
  const row = (await screen.findAllByRole('button', { name: /chat22/ })).find(button => button.hasAttribute('aria-pressed'))!;
  await fireEvent.click(row);
  await screen.findByText(/Choose at least one of the chats to sync/, { selector: '[role="alert"]' });
  await waitFor(() => expect(screen.getByRole('button', { name: 'Save changes' })).toHaveProperty('disabled', true));

  await fireEvent.click(screen.getByRole('button', { name: 'Advanced' }));
  await fireEvent.click(screen.getByRole('button', { name: 'Discard' }));
  await fireEvent.input(await screen.findByLabelText('Stop when idle after'), { target: { value: '15m' } });
  expect(screen.getByRole('button', { name: 'Save changes' })).toHaveProperty('disabled', false);
});

it('offers Discard after switching empty Telegram chat lists to only mode', async () => {
  const doc = settingsDoc();
  doc.settings.push(
    setting('telegram.chats', 'sources', 'string_array', [], { label: 'Telegram chats' }),
    setting('telegram.exclude_chats', 'sources', 'string_array', [], { label: 'Telegram excluded chats' }),
  );
  const { client, operationsController, onStatusChange } = fixture(doc, request => {
    if (new URL(request.url).pathname === '/api/v1/telegram/chats') return Response.json({ chats: [], errors: [] });
    return undefined;
  });
  render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'sources' });
  await fireEvent.click(await screen.findByRole('radio', { name: 'Only selected chats' }));
  expect(screen.getByRole('button', { name: 'Save changes' })).toHaveProperty('disabled', true);
  await fireEvent.click(screen.getByRole('button', { name: 'Discard' }));
  expect(screen.getByRole('radio', { name: 'All chats except selected' })).toHaveProperty('checked', true);
  expect(screen.queryByRole('button', { name: 'Save changes' })).toBeNull();
});

function telegramConflictFixture(changeLists: boolean) {
  const doc = settingsDoc();
  doc.settings.push(
    setting('telegram.chats', 'sources', 'string_array', [], { label: 'Telegram chats' }),
    setting('telegram.exclude_chats', 'sources', 'string_array', [], { label: 'Telegram excluded chats' }),
  );
  const chats = [{ account: 'user1', key: 'chat22', type: 'group', title: 'Book Club' }];
  let conflicts = 1;
  return fixture(doc, request => {
    if (new URL(request.url).pathname === '/api/v1/telegram/chats') return Response.json({ chats, errors: [] });
    if (request.method === 'PATCH' && conflicts-- > 0) {
      if (changeLists) doc.settings.find(item => item.key === 'telegram.chats')!.value = { strings: ['user33'] };
      return Response.json({ error: 'conflict' }, { status: 412 });
    }
    return undefined;
  });
}

async function excludeBookClubAndSave() {
  await fireEvent.click(await screen.findByRole('button', { name: /Choose exceptions/ }));
  const row = (await screen.findAllByRole('button', { name: /Book Club/ })).find(button => button.hasAttribute('aria-pressed'))!;
  await fireEvent.click(row);
  await fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
  await screen.findByText(/The settings changed on disk/);
}

it('keeps a Telegram chat selection when a reload leaves the chat lists unchanged', async () => {
  const { client, operationsController, onStatusChange, seen } = telegramConflictFixture(false);
  render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'sources' });
  await excludeBookClubAndSave();
  await fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
  await waitFor(() => expect(seen.filter(entry => entry.method === 'PATCH')).toHaveLength(2));
  expect(seen.filter(entry => entry.method === 'PATCH').at(-1)!.body).toEqual({ updates: [
    { key: 'telegram.exclude_chats', value: { strings: ['chat22'] } },
  ] });
});

it('drops a Telegram chat selection when a reload changes the chat lists', async () => {
  const { client, operationsController, onStatusChange } = telegramConflictFixture(true);
  render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'sources' });
  await excludeBookClubAndSave();
  await waitFor(() => expect(screen.queryByRole('button', { name: 'Save changes' })).toBeNull());
  expect(screen.getByRole('radio', { name: 'Only selected chats' })).toHaveProperty('checked', true);
});

it('shows the reranking upload disclosure beside the toggle before enabling', async () => {
  const disclosure = "Sends each reranked query and its top candidates' text to the configured provider. Semantic search must also be on.";
  const doc = settingsDoc();
  const searchGroup = doc.groups.find(group => group.id === 'search')!;
  searchGroup.sections = [...(searchGroup.sections ?? []), { id: 'rerank', label: 'Search reranking', description: disclosure }];
  doc.settings.push(
    setting('vector.rerank.enabled', 'search', 'boolean', false, { label: 'Search reranking', section: 'rerank' }),
    setting('vector.rerank.endpoint', 'search', 'string', '', { label: 'Reranker endpoint', section: 'rerank' }),
    setting('vector.rerank.model', 'search', 'string', '', { label: 'Reranker model', section: 'rerank' }),
    setting('vector.rerank.api_key', 'search', 'secret', undefined, {
      label: 'Reranker API key', section: 'rerank', credential_id: 'vector.rerank',
      secret: { configured: false, source: 'none' },
    }),
    setting('vector.rerank.default', 'search', 'boolean', false, { label: 'Rerank by default', section: 'rerank' }),
  );
  const { client, operationsController, onStatusChange } = fixture(doc);
  render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'search' });
  const toggle = await screen.findByRole('switch', { name: 'Search reranking' });
  expect((toggle as HTMLInputElement).checked).toBe(false);
  const hint = screen.getByText(disclosure);
  expect(hint.id).toBeTruthy();
  expect(toggle.getAttribute('aria-describedby')).toBe(hint.id);
});

it('shows duplicate-provider notices on both cards', async () => {
  const provider = { ...primaryProvider, notice: 'Duplicate provider name' };
  const { client, operationsController, onStatusChange } = fixture(settingsDoc({ person_enrichment_providers: [provider, { ...provider }] }));
  render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'people_catalog' });
  expect(await screen.findAllByText('Duplicate provider name')).toHaveLength(2);
});

it('saves provider fields by key and clears unavailable fields', async () => {
  const doc = settingsDoc({ person_enrichment_providers: [{ ...primaryProvider, notice: 'Check fields', target_keys: ['no-description'] }] });
  const { client, operationsController, onStatusChange, seen } = fixture(doc, request => {
    // The field still exists, but without a description it isn't a target.
    if (new URL(request.url).pathname === '/api/v1/attribute-definitions') return Response.json({ definitions: [
      { id: 41, universal_id: 'no-description', slug: 'favorite_color', label: 'Favorite color', object_type: 'person', value_type: 'text', field_type: 'text', cardinality: 'single', display_order: 0, ownership: 'user', is_active: true, is_sensitive: false, revision: 1, is_deletable: true },
    ] });
    return undefined;
  });
  render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'people_catalog' });
  await screen.findByText('Check fields');
  await fireEvent.click(await screen.findByRole('checkbox', { name: 'Unavailable field' }));
  await fireEvent.click(screen.getByRole('checkbox', { name: 'Location' }));
  await fireEvent.click(screen.getByRole('button', { name: 'Save primary provider' }));
  await waitFor(() => expect(seen.find(r => r.method === 'PUT')?.body).toMatchObject({ target_keys: ['2068efb0-9808-498b-ac3a-8e0a87d4513a'] }));
});

it('refreshes the provider notice after saving an API key', async () => {
  const provider = { ...primaryProvider, enabled: true, notice: 'Lookups are waiting for an API key.' };
  const doc = settingsDoc({ person_enrichment_providers: [provider] });
  const { client, operationsController, onStatusChange } = fixture(doc, request => {
    if (request.method === 'PUT' && request.url.includes('/provider-credentials/')) {
      provider.credential = { configured: true, source: 'stored' };
      provider.notice = 'Needs consent.';
    }
    return undefined;
  });
  render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'people_catalog' });
  await screen.findByText('Lookups are waiting for an API key.');
  await fireEvent.click(screen.getByRole('button', { name: 'Add API key for primary' }));
  await fireEvent.input(screen.getByLabelText('New API key for primary'), { target: { value: 'synthetic-key' } });
  await fireEvent.click(screen.getByRole('button', { name: 'Save API key for primary' }));
  await screen.findByText('Needs consent.');
});

it('offers no API key for a provider that has no key state', async () => {
  const doc = settingsDoc({ person_enrichment_providers: [{ ...primaryProvider, credential: undefined }] });
  const { client, operationsController, onStatusChange } = fixture(doc);
  render(SettingsWorkspace, { client, operationsController, onStatusChange, category: 'people_catalog' });
  await screen.findByRole('article', { name: 'primary' });
  expect(screen.queryByRole('button', { name: 'Add API key for primary' })).toBeNull();
});
