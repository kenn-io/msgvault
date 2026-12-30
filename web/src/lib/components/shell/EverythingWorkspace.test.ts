import { lanes } from '../../../test/operations';
import { sourceStatus } from '../../jobs/fixtures.test-support';
import { recordingMessage, recordingTranscript, recordingSearchReport } from '../../archive/recording-fixtures.test-support';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { appShortcuts } from '@kenn-io/kit-ui';
import { tick } from 'svelte';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import { meetingAction, meetingActions, meetingFixtureResponse } from '../../meetings/fixtures.test-support';
import { createCaptureClient } from '../../telemetry/capture.test-support';
import { IntegrationReadiness } from '../../kata/kata-ready.svelte';
import { mediaReadinessKey } from '../../search/media-ready.svelte';
import { searchModePreference } from '../../search/modes';
import { END_BULK_PAGES } from '../../explore/paging';
import { sourceGroup } from '../../explore/fixtures.test-support';
import { ExploreState, parseExploreURLState } from '../../explore/state.svelte';
import AppShell from './AppShell.svelte';
import { emulateScrollLayout, scrollBoxOf } from '../explore/everything-table.test-support';
import { entries, golden } from '../../timeline/fixtures.test-support';

vi.mock('../../telemetry/screen-views', () => ({ startScreenViewReporting: () => () => {} }));

const telemetryEvents: Array<{ event: string; properties: { kind: string } }> = [];
beforeEach(() => { telemetryEvents.length = 0; searchModePreference.reset(); });
const createAPIClient = (fetchFn: typeof fetch, localFetch: typeof fetch = async () => Response.json({ host: 'archive.example.test', enabled: true, provider: 'builtin', download_bytes: 0, phase: 'idle', done_bytes: 0, total_bytes: 0 })) => createCaptureClient(async (input, init) => {
  const path = new URL(input instanceof Request ? input.url : String(input)).pathname;
  if (path === '/api/v1/deletions') return Response.json({ manifests: [] });
  if (path === '/api/v1/embeddings/local') return localFetch(input, init);
  if (path === '/api/v1/saved-views') return Response.json({ saved_views: [] });
  // A source keeps Messages on its results instead of first-run setup.
  if (path === '/api/v1/sources/status') return Response.json({ sources: [sourceStatus({ id: 900 })] });
  if (path === '/api/v1/operations/status') return Response.json({ lanes: lanes() });
  if (path === '/api/v1/identity/match-candidates') return Response.json({ candidates: [] });
  return fetchFn(input, init);
}, telemetryEvents);

function renderRecordingShell(client: ReturnType<typeof createAPIClient>, state: ExploreState, probe: (signal: AbortSignal) => Promise<boolean | undefined> = async () => true) {
  const readiness = new IntegrationReadiness(probe);
  const view = render(AppShell, { props: { client, state }, context: new Map([[mediaReadinessKey, readiness]]) });
  return { ...view, unmount: () => { view.unmount(); readiness.dispose(); } };
}

function exploreResponse(overrides: Record<string, unknown> = {}) {
  return {
    rows: [],
    total_count: 0,
    cache_revision: 'cache-1',
    search_provenance: {},
    ...overrides
  };
}

async function snapshotFixture(request: Request, rows: Array<{ key: string; label: string; count: number; estimated_bytes: number; latest_at: string }>, coParticipants: Array<{ key: string; label: string; count: number }> = []) {
  const path = new URL(request.url).pathname;
  if (path.endsWith('/coverage')) return Response.json({ status: 'ready', eligible_count: rows.length, embedded_count: rows.length, percentage: 100, vector_generation: 7, cache_revision: 'cache-1', actions: [] });
  if (path.endsWith('/explore/files')) return Response.json({ files: [], total_count: 0, cache_revision: 'cache-1' });
  if (path.endsWith('/explore/groups')) {
    const body = await request.clone().json();
    const selected = rows.find(row => row.key === body.group_key);
    return Response.json({ rows: body.group_key ? rows.filter(row => row.key === body.group_key) : rows, ...(selected ? { overview: { first_at: '2026-07-01T12:00:00Z', activity: [{ bucket: '2026-07', count: selected.count }], co_participants: coParticipants } } : {}), total_count: body.group_key ? 1 : rows.length, cache_revision: 'cache-1', search_provenance: { vector_generation: 7 }, candidate_snapshot_id: 'table-snapshot' });
  }
}

describe('EverythingWorkspace', () => {
  it('opens a Timeline conversation in the Messages reader', async () => {
    window.history.replaceState(null, '', '/');
    const item = { ...entries[1]!, open: [
      { tool: 'list_messages', args: { conversation_id: 1 } },
      { tool: 'get_message', args: { id: 1 } },
    ] };
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const url = new URL((input as Request).url);
      if (url.pathname === '/api/v1/timeline') return Response.json({ ...golden(), days: [], history: [item, { ...item, ref: 'conv:9', open: [{ tool: 'list_messages', args: { conversation_id: 9 } }, { tool: 'get_message', args: { id: 9 } }] }], upcoming: [], open_loops: [] });
      if (url.pathname === '/api/v1/messages/1') return Response.json({ id: 1, conversation_id: 1, tab_title: 'Imported mail' });
      if (url.pathname === '/api/v1/conversations/1') return Response.json({
        id: 1, anchor_id: Number(url.searchParams.get('anchor')), messages: [
          { id: 1, conversation_id: 1, subject: 'Imported mail', tab_title: 'Imported mail', message_type: 'email', from: 'alice@example.com', to: ['bob@example.com'], sent_at: '2026-10-22T10:00:00Z', snippet: 'Hello', labels: [], has_attachments: false, size_bytes: 10, body: 'Hello', attachments: [] },
          { id: 2, conversation_id: 1, subject: 'Another message', tab_title: 'Another message', message_type: 'email', from: 'bob@example.com', to: ['alice@example.com'], sent_at: '2026-10-22T11:00:00Z', snippet: 'Reply', labels: [], has_attachments: false, size_bytes: 10, body: 'Reply', attachments: [] },
        ].filter(message => url.searchParams.get('anchor') !== '2' || message.id === 2), has_before: false, has_after: false, total: 2
      });
      return Response.json(exploreResponse());
    });
    const state = new ExploreState(window);
    state.replaceTransient({ workspace: 'timeline' });
    const view = render(AppShell, { client: createAPIClient(fetchFn), state });
    let initialMounted = true;
    try {
      await fireEvent.click((await screen.findAllByRole('link', { name: 'Conversation' }))[0]!);
      expect(await screen.findByRole('button', { name: 'Collapse message 1 from alice@example.com' })).toBeTruthy();
      await waitFor(() => expect(document.title).toBe('Imported mail · Messages · msgvault'));
      await fireEvent.click(screen.getByRole('button', { name: /bob@example.com.*Reply/ }));
      await waitFor(() => expect(state.current.conversationAnchor).toBe('2'));
      expect(screen.getByRole('complementary', { name: 'Reading pane: Imported mail' })).toBeTruthy();
      expect(document.title).toBe('Imported mail · Messages · msgvault');
      view.unmount();
      state.destroy();
      initialMounted = false;
      const reloadedState = new ExploreState(window);
      const reloaded = render(AppShell, { client: createAPIClient(fetchFn), state: reloadedState });
      try {
        expect(await screen.findByRole('complementary', { name: 'Reading pane: Imported mail' })).toBeTruthy();
        expect(document.title).toBe('Imported mail · Messages · msgvault');
        expect(await screen.findByRole('button', { name: 'Collapse message 2 from bob@example.com' })).toBeTruthy();
      } finally {
        reloaded.unmount();
        reloadedState.destroy();
      }
      expect(fetchFn.mock.calls.some(([input]) => {
        const url = new URL((input as Request).url);
        return url.pathname === '/api/v1/conversations/1' && url.searchParams.get('anchor') === '1';
      })).toBe(true);
      expect(fetchFn.mock.calls.some(([input]) => new URL((input as Request).url).pathname === '/api/v1/conversations/9')).toBe(false);
    } finally {
      if (initialMounted) {
        view.unmount();
        state.destroy();
      }
    }
  });

  it('opens scoped Action items after choosing the canonical Meeting kind', async () => {
    window.history.replaceState(null, '', '/');
    const meetingRequests: Array<{ path: string; body: unknown }> = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input as Request;
      const path = new URL(request.url).pathname;
      if (path.endsWith('/explore/groups')) return Response.json({ rows: [{ key: 'meeting', count: 4 }] });
      if (path.endsWith('/accounts')) return Response.json({ accounts: [] });
      if (path.endsWith('/identities')) return Response.json({ identities: [] });
      if (path.startsWith('/api/v1/meetings/')) {
        meetingRequests.push({ path, body: await request.clone().json() });
        if (path.endsWith('/actions')) return Response.json(meetingActions({ rows: [meetingAction()], total_count: 1 }));
        return meetingFixtureResponse(path)!;
      }
      return Response.json(exploreResponse());
    });
    const state = new ExploreState(window);
    const view = render(AppShell, { client: createAPIClient(fetchFn), state });
    try {
      await screen.findByText('0 items');
      expect(screen.queryByRole('region', { name: 'Meeting summary' })).toBeNull();
      await fireEvent.click(screen.getByRole('button', { name: 'Filter' }));
      await fireEvent.click(await screen.findByRole('checkbox', { name: 'Meeting' }));
      await fireEvent.click(screen.getByRole('button', { name: 'Filter' }));
      const summary = await screen.findByRole('region', { name: 'Meeting summary' });
      expect(await within(summary).findByText(/4 meetings/)).toBeTruthy();
      await fireEvent.click(await within(summary).findByRole('button', { name: 'Action items · 1' }));
      const dialog = await screen.findByRole('dialog', { name: 'Action items' });
      expect(await within(dialog).findByText('Prepare review')).toBeTruthy();
      for (const path of ['/api/v1/meetings/metrics', '/api/v1/meetings/actions']) {
        expect(meetingRequests).toContainEqual({ path, body: expect.objectContaining({ explore: expect.objectContaining({
          predicate: expect.objectContaining({ filters: [{ dimension: 'kind', values: ['meeting'] }] }),
          cache_revision: 'cache-1',
        }) }) });
      }
    } finally {
      view.unmount();
      state.destroy();
    }
  });

  it('hides unconfigured recording search and preserves the layout across navigation', async () => {
    window.history.replaceState(null, '', '/');
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json(exploreResponse()));
    const probe = vi.fn(async () => false);
    const state = new ExploreState(window);
    state.replaceTransient({ workspace: 'everything', query: 'quarterly', searchMode: 'full_text' });
    const view = renderRecordingShell(createAPIClient(fetchFn), state, probe);
    try {
      await screen.findByText('0 items');
      vi.useFakeTimers();
      state.commitSearch('different', 'full_text');
      await tick();
      await vi.advanceTimersByTimeAsync(300);
      state.commitNavigation({ workspace: 'files' });
      await tick();
      state.commitNavigation({ workspace: 'everything' });
      await tick();
      await vi.advanceTimersByTimeAsync(300);
      expect(probe).toHaveBeenCalledOnce();
      expect(screen.queryByRole('region', { name: 'Recordings' })).toBeNull();
      expect(screen.queryByRole('heading', { name: /^Results/ })).toBeNull();
      expect(screen.queryByRole('button', { name: 'Retry' })).toBeNull();
      expect(document.querySelector('.results-primary--recordings')).toBeNull();
      expect(fetchFn.mock.calls.some(([input]) => new URL((input as Request).url).pathname.endsWith('/media/search'))).toBe(false);
    } finally {
      view.unmount();
      state.destroy();
      vi.useRealTimers();
    }
  });

  it('retries recording details and distinguishes missing messages', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything', query: 'quarterly', searchMode: 'full_text', selectedRow: 'recording:9' }))}`);
    const message = recordingMessage;
    let messageStatus = 500;
    const exploreBodies: Array<{ cursor?: string }> = [];
    const fetchFn = vi.fn<typeof fetch>(async input => {
      const request = input as Request;
      const path = new URL(request.url).pathname;
      if (path.endsWith('/explore')) exploreBodies.push(await request.clone().json());
      if (path.endsWith('/media/search')) return Response.json(recordingSearchReport());
      if (path.endsWith('/messages/9/recordings')) return Response.json(recordingTranscript);
      if (path.endsWith('/messages/9')) return messageStatus === 200 ? Response.json(message) : Response.json({ error: 'unavailable' }, { status: messageStatus });
      if (path.endsWith('/conversations/2')) return Response.json({ id: 2, messages: [message], anchor_id: 9, has_before: false, has_after: false, total: 1 });
      return Response.json(exploreResponse({ next_cursor: 'more' }));
    });
    const state = new ExploreState(window);
    const view = renderRecordingShell(createAPIClient(fetchFn), state);
    try {
      const link = await screen.findByRole('link', { name: 'Team chat' });
      await screen.findByText('Could not load this message.');
      await waitFor(() => expect(telemetryEvents.filter(e => e.event === 'error_shown')).toEqual([{ event: 'error_shown', properties: { surface: 'web', kind: 'message' } }]));
      messageStatus = 200;
      await fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
      const pane = await screen.findByRole('complementary', { name: 'Reading pane: Team chat' });
      expect(await within(pane).findByText('Source recording')).toBeTruthy();
      expect(await within(pane).findByText('Quarterly numbers in the source transcript')).toBeTruthy();
      expect(screen.getByRole('heading', { name: 'Results 0 items' })).toBeTruthy();
      expect(link.getAttribute('aria-current')).toBe('true');
      expect(exploreBodies.length).toBeGreaterThan(0);
      expect(exploreBodies.filter(body => body.cursor)).toHaveLength(0);
      await fireEvent.click(screen.getByRole('button', { name: 'Close reading pane' }));
      messageStatus = 404;
      await fireEvent.click(await screen.findByRole('link', { name: 'Team chat' }));
      await screen.findByText('This message is no longer available.');
      expect(screen.getByRole('complementary', { name: 'Reading pane: Message' })).toBeDefined();
      expect(screen.getByRole('navigation', { name: 'Primary' })).toBeDefined();
      await waitFor(() => expect(telemetryEvents.filter(e => e.event === 'error_shown')).toEqual([
        { event: 'error_shown', properties: { surface: 'web', kind: 'message' } },
        { event: 'error_shown', properties: { surface: 'web', kind: 'message' } },
      ]));
      expect(screen.queryByRole('link', { name: 'Team chat' })).toBeNull();
      expect(screen.queryByText('Quarterly numbers')).toBeNull();
      await fireEvent.click(screen.getByRole('button', { name: 'Close reading pane' }));
      await waitFor(() => expect(screen.queryByRole('complementary', { name: /Reading pane/ })).toBeNull());
      expect(parseExploreURLState(location.search).selectedRow).toBeNull();
      expect(screen.getByRole('main', { name: 'Messages' })).toBeDefined();
      expect(location.pathname).toBe('/');
      expect(screen.queryByText('Quarterly numbers')).toBeNull();
      expect(screen.queryByRole('button', { name: 'Retry' })).toBeNull();
    } finally {
      view.unmount();
      state.destroy();
    }
  });

  it('uses the single Person filter for recording search', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything', query: 'quarterly', searchMode: 'full_text', filters: [{ dimension: 'participant', values: ['7'] }] }))}`);
    const fetchFn = vi.fn<typeof fetch>(async input => {
      const url = new URL((input as Request).url);
      return Response.json(url.pathname.endsWith('/media/search') ? recordingSearchReport() : exploreResponse());
    });
    const state = new ExploreState(window);
    const view = renderRecordingShell(createAPIClient(fetchFn), state);
    try {
      await screen.findByText('Quarterly numbers');
      const request = fetchFn.mock.calls.find(([input]) => new URL((input as Request).url).pathname.endsWith('/media/search'))![0] as Request;
      expect(new URL(request.url).searchParams.get('participant_id')).toBe('7');
    } finally {
      view.unmount();
      state.destroy();
    }
  });

  it.each([
    { searchMode: 'semantic' }, { filters: [{ dimension: 'source', values: ['1'] }] },
    { groupingChain: ['kind'] },
    { filters: [{ dimension: 'participant', values: ['1', '2'] }] },
    { filters: [{ dimension: 'participant', values: ['1'] }, { dimension: 'participant', values: ['2'] }] },
    ...['1e3', '0x7', '7.0'].map(value => ({ filters: [{ dimension: 'participant', values: [value] }] })),
  ])('shows recording search hints for configured unsupported queries %j', async patch => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything', query: 'quarterly', searchMode: 'full_text', ...patch }))}`);
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json(exploreResponse()));
    const state = new ExploreState(window);
    const view = renderRecordingShell(createAPIClient(fetchFn), state);
    try {
      await screen.findByText('groupingChain' in patch ? '0 groups' : '0 items');
      expect(await screen.findByRole('region', { name: 'Recordings' })).toBeTruthy();
      expect(screen.getByRole('heading', { name: /^Results/ })).toBeTruthy();
      expect(document.querySelector('.results-primary--recordings')).toBeTruthy();
      await vi.advanceTimersByTimeAsync(300);
      expect(fetchFn.mock.calls.some(([input]) => new URL((input as Request).url).pathname.endsWith('/media/search'))).toBe(false);
    } finally {
      view.unmount();
      state.destroy();
      vi.useRealTimers();
    }
  });

  it.each([
    { dimension: 'participant', key: '42', label: 'Person Example', bucket: '2026-07' },
    { dimension: 'domain', key: 'example.net', label: 'example.net', bucket: '2026-07' },
    { dimension: 'source', key: '7', label: 'person@example.com (mail.example.com:993)', bucket: '2026-07' },
    { dimension: 'kind', key: 'meeting', label: 'Meeting', bucket: '2026-07' },
    { dimension: 'message_type', key: 'email', label: 'Email', bucket: '2026-07' },
    { dimension: 'mailing_list', key: 'list@example.net', label: 'list@example.net', bucket: '2026-07' },
    { dimension: 'month', key: '2026-07', label: 'Jul 2026', bucket: '2026-07-18' },
    { dimension: 'year', key: '2026', label: '2026', bucket: '2026-07' }
  ] as const)('opens the selected $dimension row using the table scope', async ({ dimension, key, label, bucket }) => {
    window.history.replaceState(null, '', '/');
    const detailRequests: Array<{ group_key?: string; filters?: Array<{ dimension: string; values: string[] }> }> = [];
    const meetingRequests: Array<{ explore?: { predicate?: { filters?: Array<{ dimension: string; values: string[] }> } } }> = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input as Request;
      const path = new URL(request.url).pathname;
      if (path.startsWith('/api/v1/meetings/')) {
        meetingRequests.push(await request.clone().json());
        return meetingFixtureResponse(path)!;
      }
      if (path.endsWith('/explore/files')) return Response.json({ files: [], total_count: 0, cache_revision: 'cache-1' });
      if (!path.endsWith('/groups')) return Response.json(exploreResponse());
      const body = await request.clone().json() as typeof detailRequests[number];
      if (body.group_key) detailRequests.push(body);
      const narrowed = (body.filters?.length ?? 0) > 1;
      return Response.json({
        rows: [{ key, label: dimension === 'source' ? 'imaps://person@example.com@mail.example.com:993' : label, count: narrowed ? 9 : 1, ...(dimension === 'month' || dimension === 'year' ? { total_items: narrowed ? 9 : 1 } : {}), estimated_bytes: narrowed ? 99 : 42, latest_at: narrowed ? '2026-07-17T12:00:00Z' : '2026-07-18T12:00:00Z' }],
        ...(body.group_key ? { overview: {
          first_at: narrowed ? '2026-07-17T12:00:00Z' : '2026-07-01T12:00:00Z',
          activity: [{ bucket, count: narrowed ? 9 : 1 }], co_participants: [{ key: '1', label: narrowed ? 'Wrong Person' : 'Selected Person', count: 1 }]
        } } : {}),
        total_count: 1, cache_revision: 'cache-1', search_provenance: {}
      });
    });
    const state = new ExploreState(window);
    state.replaceTransient({ groupingChain: [dimension], filters: [{ dimension: 'domain', values: ['example.com'] }] });
    const baseClient = createAPIClient(fetchFn);
    const client = { fetch: (async (input, init) => {
      const url = input instanceof Request ? input.url : new URL(String(input), window.location.href);
      if (new URL(url).pathname === '/api/v1/sources/status' && dimension === 'source') return Response.json({ sources: [
        { id: 7, source_type: 'imap', identifier: 'imaps://person@example.com@mail.example.com:993', display_name: null, can_sync: false, scheduled: false, active_sync: null, latest_sync: null, last_successful_sync: null, last_sync_at: null, next_sync_at: null, updated_at: '2026-07-18T12:00:00Z' },
        { id: 8, source_type: 'gmail', identifier: 'person@example.com', display_name: null, can_sync: false, scheduled: false, active_sync: null, latest_sync: null, last_successful_sync: null, last_sync_at: null, next_sync_at: null, updated_at: '2026-07-18T12:00:00Z' }
      ] });
      return baseClient.fetch(input, init);
    }) satisfies typeof fetch };
    const rendered = render(AppShell, { client, state });
    try {
      const grid = await screen.findByRole('grid', { name: `Messages grouped by ${dimension}` });
      if (dimension === 'source') expect(await within(grid).findByRole('button', { name: `Show items in ${label}` })).toBeDefined();
      await fireEvent.click(await within(grid).findByText(label));
      const pane = await screen.findByRole('complementary', { name: `Reading pane: ${label}` });
      await waitFor(() => expect(detailRequests.length).toBeGreaterThan(0));
      expect(detailRequests.at(-1)!.group_key).toBe(key);
      expect(detailRequests.at(-1)!.filters).toEqual([{ dimension: 'domain', values: ['example.com'] }]);
      expect(await within(pane).findByText('Selected Person')).toBeDefined();
      if (dimension === 'participant') {
        await waitFor(() => expect(meetingRequests.length).toBeGreaterThan(0));
        expect(meetingRequests[0]?.explore?.predicate?.filters).toEqual([
          { dimension: 'domain', values: ['example.com'] }, { dimension: 'participant', values: ['42'] }
        ]);
      }
    } finally {
      rendered.unmount();
      state.destroy();
    }
  });

  it.each([
    ['participant', '42', 'Person Example', 'semantic'],
    ['participant', '42', 'Person Example', 'hybrid'],
    ['domain', 'example.net', 'example.net', 'semantic'],
    ['domain', 'example.net', 'example.net', 'hybrid'],
  ] as const)('uses the selected %s snapshot for %s (%s) in %s search', async (dimension, key, label, searchMode) => {
    window.history.replaceState(null, '', '/');
    let snapshot = 0;
    let expire = true;
    const rows = [{ key, label, count: 8, estimated_bytes: 42, latest_at: '2026-07-18T12:00:00Z' }];
    const meetingRequests: Array<{ path: string; body: { explore?: { predicate?: { filters?: Array<{ dimension: string; values: string[] }> }; candidate_snapshot_id?: string; cache_revision?: string } } }> = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input as Request;
      const path = new URL(request.url).pathname;
      const fixture = await snapshotFixture(request, rows, [{ key: '1', label: 'Overview Person', count: 1 }]);
      if (fixture) return fixture;
      if (path === '/api/v1/explore') {
        const body = await request.clone().json();
        expect(body).toMatchObject({ query: 'planning', search_mode: searchMode, filters: [{ dimension, values: [key] }], limit: 1 });
        expect(body.candidate_snapshot_id).toBeUndefined();
        expect(body.cursor).toBeUndefined();
        snapshot += 1;
        return Response.json(exploreResponse({ cache_revision: `cache-${snapshot + 1}`, search_provenance: { vector_generation: 7 }, candidate_snapshot_id: `group-${snapshot}` }));
      }
      if (path.startsWith('/api/v1/meetings/')) {
        const body = await request.clone().json() as typeof meetingRequests[number]['body'];
        meetingRequests.push({ path, body });
        const valid = body.explore?.predicate?.filters?.some((filter) => filter.dimension === dimension && filter.values[0] === key) && body.explore?.candidate_snapshot_id === `group-${snapshot}` && body.explore?.cache_revision === `cache-${snapshot + 1}` && snapshot > 0;
        if (!valid) return Response.json({ error: 'snapshot_mismatch', message: 'Search snapshot does not match filters' }, { status: 409 });
        if (expire) return Response.json({ error: 'meeting_scope_changed', message: 'Meetings changed' }, { status: 409 });
        if (path.endsWith('/actions')) return Response.json(meetingActions({ rows: [meetingAction()], total_count: 1 }));
        return meetingFixtureResponse(path)!;
      }
      return Response.json(exploreResponse());
    });
    const state = new ExploreState(window);
    state.replaceTransient({ query: 'planning', searchMode, groupingChain: [dimension] });
    const view = render(AppShell, { client: createAPIClient(fetchFn), state });
    try {
      const grid = await screen.findByRole('grid', { name: `Messages grouped by ${dimension}` });
      await fireEvent.click(await within(grid).findByText(label));
      const pane = await screen.findByRole('complementary', { name: `Reading pane: ${label}` });
      expect(await within(pane).findByText('Overview Person')).toBeDefined();
      const reload = await within(pane).findByRole('button', { name: 'Reload meeting activity' });
      await waitFor(() => expect(snapshot).toBe(1));
      expire = false;
      await fireEvent.click(reload);
      expect(await within(pane).findByText(/4 meetings/)).toBeDefined();
      expect(await within(pane).findByText('Prepare review')).toBeDefined();
      expect(snapshot).toBe(2);
      for (const path of ['/api/v1/meetings/metrics', '/api/v1/meetings/actions']) {
        expect(meetingRequests).toContainEqual({ path, body: expect.objectContaining({ explore: expect.objectContaining({ candidate_snapshot_id: 'group-2', cache_revision: 'cache-3' }) }) });
      }
    } finally { view.unmount(); state.destroy(); }
  });

  it.each([
    { dimension: 'kind', key: 'meeting', label: 'Meeting', narrowedRequests: 0, unavailable: false },
    { dimension: 'participant', key: '42', label: 'Person Example', narrowedRequests: 1, unavailable: false },
    { dimension: 'domain', key: 'example.net', label: 'example.net', narrowedRequests: 1, unavailable: true },
  ] as const)('keeps the $dimension overview when meeting authority cannot load', async ({ dimension, key, label, narrowedRequests, unavailable }) => {
    window.history.replaceState(null, '', '/');
    const rows = [{ key, label, count: 8, estimated_bytes: 42, latest_at: '2026-07-18T12:00:00Z' }];
    let requests = 0;
    const fetchFn = vi.fn<typeof fetch>(async input => {
      const request = input as Request;
      const path = new URL(request.url).pathname;
      const fixture = await snapshotFixture(request, rows, [{ key: '1', label: 'Overview Person', count: 1 }]);
      if (fixture) return fixture;
      if (path === '/api/v1/explore') {
        requests += 1;
        return unavailable
          ? Response.json({ error: 'cache_unavailable', message: 'Cache unavailable', readiness: 'building', recovery_action: '' }, { status: 503 })
          : Response.json({ error: 'search_failed', message: 'Search failed' }, { status: 500 });
      }
      return Response.json(exploreResponse());
    });
    const state = new ExploreState(window);
    state.replaceTransient({ query: 'planning', searchMode: 'semantic', groupingChain: [dimension] });
    const view = render(AppShell, { client: createAPIClient(fetchFn), state });
    try {
      const grid = await screen.findByRole('grid', { name: `Messages grouped by ${dimension}` });
      await fireEvent.click(await within(grid).findByText(label));
      const pane = await screen.findByRole('complementary', { name: `Reading pane: ${label}` });
      await waitFor(() => expect(requests).toBe(narrowedRequests));
      await new Promise(resolve => setTimeout(resolve, 0));
      expect(await within(pane).findByText('Overview Person')).toBeDefined();
      if (dimension !== 'kind') expect(within(pane).getByText(/Reload this group to load meeting activity/)).toBeDefined();
    } finally { view.unmount(); state.destroy(); }
  });

  it('discards a superseded group snapshot request', async () => {
    window.history.replaceState(null, '', '/');
    let firstSignal: AbortSignal | undefined;
    let resolveFirst: ((response: Response) => void) | undefined;
    const meetingSnapshots: string[] = [];
    const rows = [{ key: '1', label: 'First Person', count: 1, estimated_bytes: 42, latest_at: '2026-07-18T12:00:00Z' }, { key: '2', label: 'Second Person', count: 2, estimated_bytes: 84, latest_at: '2026-07-18T12:00:00Z' }];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input as Request;
      const path = new URL(request.url).pathname;
      const fixture = await snapshotFixture(request, rows);
      if (fixture) return fixture;
      if (path === '/api/v1/explore') {
        const body = await request.clone().json();
        if (body.filters[0].values[0] === '1') {
          firstSignal = request.signal;
          return new Promise<Response>(resolve => { resolveFirst = resolve; });
        }
        return Response.json(exploreResponse({ candidate_snapshot_id: 'second-snapshot', search_provenance: { vector_generation: 7 } }));
      }
      if (path.startsWith('/api/v1/meetings/')) {
        const body = await request.clone().json();
        meetingSnapshots.push(body.explore.candidate_snapshot_id);
        return meetingFixtureResponse(path)!;
      }
      return Response.json(exploreResponse());
    });
    const state = new ExploreState(window);
    state.replaceTransient({ query: 'planning', searchMode: 'semantic', groupingChain: ['participant'] });
    const view = render(AppShell, { client: createAPIClient(fetchFn), state });
    try {
      const grid = await screen.findByRole('grid', { name: 'Messages grouped by participant' });
      await fireEvent.click(await within(grid).findByText('First Person'));
      await waitFor(() => expect(resolveFirst).toBeDefined());
      await fireEvent.click(within(grid).getByText('Second Person'));
      await waitFor(() => expect(firstSignal?.aborted).toBe(true));
      const pane = await screen.findByRole('complementary', { name: 'Reading pane: Second Person' });
      await within(pane).findByText(/4 meetings/);
      resolveFirst!(Response.json(exploreResponse({ candidate_snapshot_id: 'first-snapshot', search_provenance: { vector_generation: 7 } })));
      await tick();
      expect(meetingSnapshots).toContain('second-snapshot');
      expect(meetingSnapshots).not.toContain('first-snapshot');
      expect(screen.getByRole('complementary', { name: 'Reading pane: Second Person' })).toBeDefined();
    } finally { view.unmount(); state.destroy(); }
  });

  function entry(index: number) {
    return {
      key: `message:${index}`,
      kind: 'message',
      message_type: 'email',
      conversation_type: 'email',
      title: `Synthetic subject ${index}`,
      preview: `Synthetic excerpt ${index}`,
      occurred_at: '2026-07-18T12:00:00Z',
      source_id: 1,
      source_identifier: 'archive@example.com',
      source_type: 'synthetic',
      participant_labels: ['Example Person'],
      participant_ids: [1],
      attachment_count: 0,
      attachment_size: 0,
      has_attachments: false,
      deleted_from_source: false,
      message_count: 1,
      match: {}
    };
  }

  it('leaves searching to the global search box', () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const state = new ExploreState(window);
    render(AppShell, { client: createAPIClient(vi.fn<typeof fetch>(async () => Response.json(exploreResponse()))), state, enabled: false });
    const main = screen.getByRole('main', { name: 'Messages' });
    expect(within(main).queryByRole('search')).toBeNull();
    expect(screen.getAllByRole('search')).toHaveLength(1);
    expect(screen.queryByRole('contentinfo', { name: 'Keyboard shortcuts' })).toBeNull();
    expect(within(main).queryByText('Keyboard shortcuts')).toBeNull();
    state.destroy();
  });

  it('explains the full-text candidate limit', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json(exploreResponse({
      rows: [entry(1)], candidate_pool_saturated: true
    })));
    const state = new ExploreState(window);
    state.replaceTransient({ query: 'meeting', searchMode: 'full_text' });
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });

    expect(await screen.findByText('Searched only the 10,000 most recent matches.')).toBeDefined();
    rendered.unmount();
    state.destroy();
  });

  it('explains how to refine a semantic search when the candidate pool is capped', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(input instanceof Request ? input.url : String(input)).pathname;
      if (path.endsWith('/coverage')) return Response.json({
        status: 'ready', eligible_count: 2, embedded_count: 2, percentage: 100,
        cache_revision: 'cache-1', actions: []
      });
      return Response.json(exploreResponse({
        rows: [entry(1), entry(2)],
        candidate_pool_saturated: true
      }));
    });
    const state = new ExploreState(window);
    state.replaceTransient({ query: 'vacation plans', searchMode: 'semantic' });
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });

    expect(await screen.findByText('2 results shown')).toBeDefined();
    expect(screen.getByText(/More results may match\./)).toBeDefined();
    expect(screen.queryByText('Warning')).toBeNull();
    expect(screen.getByText(/from:alice@example\.com/)).toBeDefined();
    expect(screen.getByText(/after:2025-01-01/)).toBeDefined();
    expect(screen.getByText(/label:important/)).toBeDefined();

    const searchInput = screen.getByRole('searchbox', { name: 'Search messages' });
    const refineButton = screen.getByRole('button', { name: 'Refine search' });
    await fireEvent.click(refineButton);
    expect(document.activeElement).toBe(searchInput);

    rendered.unmount();
    state.destroy();
  });

  it('keeps requested Semantic mode selected while showing incomplete coverage and a search error', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/coverage')) return Response.json({
        status: 'incomplete', eligible_count: 2, embedded_count: 1, percentage: 50,
        vector_generation: 7, cache_revision: 'cache-1', actions: []
      });
      return Response.json({ error: 'vector_initializing', message: 'Vector search is still building.' }, { status: 503 });
    });
    const state = new ExploreState(window);
    state.replaceSearchDraft('alpha', 'semantic');
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });

    expect(await screen.findByText(/Semantic index: 50% of 2 items/)).toBeDefined();
    expect(await screen.findByText('Search by meaning is starting. Try again in a moment.')).toBeDefined();
    expect(screen.getByRole('radio', { name: 'Semantic' }).getAttribute('aria-checked')).toBe('true');
    expect(state.current.searchMode).toBe('semantic');
    rendered.unmount();
    state.destroy();
  });

  it('polls initializing semantic coverage until it reaches a terminal state', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    let coverageCalls = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(input instanceof Request ? input.url : String(input)).pathname;
      if (path.endsWith('/coverage')) {
        coverageCalls += 1;
        return Response.json({
          status: coverageCalls === 1 ? 'initializing' : 'ready', eligible_count: 2,
          embedded_count: coverageCalls === 1 ? 0 : 2, percentage: coverageCalls === 1 ? 0 : 100,
          cache_revision: 'cache-1', actions: []
        });
      }
      return Response.json(exploreResponse());
    });
    const state = new ExploreState(window);
    state.replaceSearchDraft('', 'semantic');
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    try {
      await screen.findByText('Semantic index is initializing.');
      await vi.advanceTimersByTimeAsync(2_000);
      expect(await screen.findByText('Semantic index: 100% of 2 items.')).toBeDefined();
      expect(coverageCalls).toBeGreaterThanOrEqual(2);
    } finally {
      rendered.unmount();
      state.destroy();
      vi.useRealTimers();
    }
  });

  it('polls a structured cache-building coverage response until coverage is ready', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    let coverageCalls = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(input instanceof Request ? input.url : String(input)).pathname;
      if (path.endsWith('/coverage')) {
        coverageCalls += 1;
        if (coverageCalls === 1) return Response.json({
          error: 'analytical_cache_unavailable', message: 'The analytical cache is being prepared',
          readiness: 'building', recovery_action: ''
        }, { status: 503 });
        return Response.json({
          status: 'ready', eligible_count: 2, embedded_count: 2, percentage: 100,
          cache_revision: 'cache-1', actions: []
        });
      }
      return Response.json(exploreResponse());
    });
    const state = new ExploreState(window);
    state.replaceSearchDraft('', 'semantic');
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    try {
      expect(await screen.findByText('Semantic index is initializing.')).toBeDefined();
      await vi.advanceTimersByTimeAsync(1_000);
      expect(await screen.findByText('Semantic index: 100% of 2 items.')).toBeDefined();
      expect(coverageCalls).toBe(2);
    } finally {
      rendered.unmount();
      state.destroy();
      vi.useRealTimers();
    }
  });

  it('backs off exponentially while semantic coverage stays initializing', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    let coverageCalls = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(input instanceof Request ? input.url : String(input)).pathname;
      if (path.endsWith('/coverage')) {
        coverageCalls += 1;
        return Response.json({
          status: 'initializing', eligible_count: 2, embedded_count: 0, percentage: 0,
          cache_revision: 'cache-1', actions: []
        });
      }
      return Response.json(exploreResponse());
    });
    const state = new ExploreState(window);
    state.replaceSearchDraft('', 'semantic');
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    try {
      await screen.findByText('Semantic index is initializing.');
      expect(coverageCalls).toBe(1);

      await vi.advanceTimersByTimeAsync(1_000);
      expect(coverageCalls).toBe(2);

      await vi.advanceTimersByTimeAsync(2_000);
      expect(coverageCalls).toBe(3);

      await vi.advanceTimersByTimeAsync(4_000);
      expect(coverageCalls).toBe(4);
    } finally {
      rendered.unmount();
      state.destroy();
      vi.useRealTimers();
    }
  });


  it('resets the poll backoff after a coverage error so a later retry starts at 1s again', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    let coverageCalls = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(input instanceof Request ? input.url : String(input)).pathname;
      if (path.endsWith('/coverage')) {
        coverageCalls += 1;
        // The first two calls back off normally, then fail once, then the
        // manual retry (call 4) and its follow-up poll (call 5) resume
        // initializing.
        if (coverageCalls === 3) throw new Error('Coverage endpoint unavailable.');
        return Response.json({
          status: 'initializing', eligible_count: 2, embedded_count: 0, percentage: 0,
          cache_revision: 'cache-1', actions: []
        });
      }
      return Response.json(exploreResponse());
    });
    const state = new ExploreState(window);
    state.replaceSearchDraft('', 'semantic');
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    try {
      await screen.findByText('Semantic index is initializing.');
      expect(coverageCalls).toBe(1);

      await vi.advanceTimersByTimeAsync(1_000);
      expect(coverageCalls).toBe(2);

      await vi.advanceTimersByTimeAsync(2_000);
      expect(await screen.findByText('Coverage endpoint unavailable.')).toBeDefined();
      expect(coverageCalls).toBe(3);

      await fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
      await waitFor(() => expect(coverageCalls).toBe(4));
      await screen.findByText('Semantic index is initializing.');

      // If the backoff counter had not been reset on the error, this poll
      // would be scheduled several seconds out instead of at 1s.
      await vi.advanceTimersByTimeAsync(1_000);
      expect(coverageCalls).toBe(5);
    } finally {
      rendered.unmount();
      state.destroy();
      vi.useRealTimers();
    }
  });


  it('does not install a coverage poll after an aborted request settles during teardown', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    let resolveCoverage!: (response: Response) => void;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(input instanceof Request ? input.url : String(input)).pathname;
      if (path.endsWith('/coverage')) return new Promise<Response>((resolve) => { resolveCoverage = resolve; });
      return Response.json(exploreResponse());
    });
    const state = new ExploreState(window);
    state.replaceSearchDraft('', 'semantic');
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    await waitFor(() => expect(resolveCoverage).toBeTypeOf('function'));

    rendered.unmount();
    resolveCoverage(Response.json({
      status: 'initializing', eligible_count: 2, embedded_count: 0,
      percentage: 0, cache_revision: 'cache-1', actions: []
    }));
    await Promise.resolve();
    await Promise.resolve();
    expect(vi.getTimerCount()).toBe(0);
    await vi.advanceTimersByTimeAsync(2_000);

    expect(fetchFn.mock.calls.filter(([input]) => new URL(input instanceof Request ? input.url : String(input)).pathname.endsWith('/coverage'))).toHaveLength(1);
    state.destroy();
    vi.useRealTimers();
  });


  it('runs a full rebuild for stale coverage and refreshes the named status after completion', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const requests: Request[] = [];
    let coverageCalls = 0;
    let finishBuild!: (response: Response) => void;
    const pendingBuild = new Promise<Response>((resolve) => { finishBuild = resolve; });
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/coverage')) {
        coverageCalls += 1;
        return Response.json({
          status: coverageCalls === 1 ? 'stale' : 'ready',
          eligible_count: 2, embedded_count: 2, percentage: 100,
          vector_generation: coverageCalls === 1 ? 7 : 8,
          cache_revision: 'cache-1', actions: coverageCalls === 1 ? ['build_index'] : []
        });
      }
      if (path.endsWith('/cli/run')) return pendingBuild;
      return Response.json(exploreResponse());
    });
    const state = new ExploreState(window);
    state.replaceSearchDraft('', 'semantic');
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });

    await screen.findByText('Semantic search is unavailable; check the index.');
    await fireEvent.click(screen.getByRole('button', { name: 'Build index' }));
    expect(requests.some((request) => new URL(request.url).pathname.endsWith('/cli/run'))).toBe(false);
    await fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
    expect(requests.some((request) => new URL(request.url).pathname.endsWith('/cli/run'))).toBe(false);

    await fireEvent.click(screen.getByRole('button', { name: 'Build index' }));
    await fireEvent.click(screen.getByRole('button', { name: 'Confirm full rebuild' }));
    await screen.findByText('Semantic index is initializing.');
    expect(screen.queryByRole('button', { name: 'Build index' })).toBeNull();
    finishBuild(new Response(`${JSON.stringify({ type: 'complete' })}\n`, {
      headers: { 'Content-Type': 'application/x-ndjson' }
    }));
    await screen.findByText('Semantic index: 100% of 2 items.');

    expect(coverageCalls).toBe(2);
    const cliRequest = requests.find((request) => new URL(request.url).pathname.endsWith('/cli/run'));
    await expect(cliRequest?.clone().json()).resolves.toEqual({
      args: ['embeddings', 'build', '--full-rebuild', '--yes']
    });
    expect(screen.getByRole('radio', { name: 'Semantic' }).getAttribute('aria-checked')).toBe('true');
    rendered.unmount();
    state.destroy();
  });


  it('surfaces a streamed build failure without switching the requested mode', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/coverage')) return Response.json({
        status: 'stale', eligible_count: 2, embedded_count: 1, percentage: 50,
        vector_generation: 7, cache_revision: 'cache-1', actions: ['build_index']
      });
      if (path.endsWith('/cli/run')) return new Response([
        JSON.stringify({ type: 'stdout', data: 'starting\n' }),
        JSON.stringify({ type: 'error', error: 'embedding endpoint failed' })
      ].join('\n') + '\n', { headers: { 'Content-Type': 'application/x-ndjson' } });
      return Response.json(exploreResponse());
    });
    const state = new ExploreState(window);
    state.replaceSearchDraft('', 'hybrid');
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });

    await screen.findByText('Semantic search is unavailable; check the index.');
    await fireEvent.click(screen.getByRole('button', { name: 'Build index' }));
    await fireEvent.click(screen.getByRole('button', { name: 'Confirm full rebuild' }));

    expect(await screen.findByText('embedding endpoint failed')).toBeDefined();
    expect(screen.getByRole('radio', { name: 'Hybrid' }).getAttribute('aria-checked')).toBe('true');
    expect(state.current.searchMode).toBe('hybrid');
    rendered.unmount();
    state.destroy();
  });


  it('uses selection preflight as the sole authority for shell actions', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const preflightRequests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (new URL(request.url).pathname.endsWith('/explore/preflight')) {
        preflightRequests.push(request);
        return Response.json({
          count: 1, deletable_count: 1, estimated_bytes: 10, cache_revision: 'cache-1', search_provenance: {},
          unavailable_actions: [
            { action: 'export', reason: 'selection_contains_items_without_exportable_files' },
            { action: 'open_in_source', reason: 'trusted_source_link_unavailable' }
          ],
          action_targets: [],
          operation_token: 'operation-1', expires_at: '2026-07-19T10:05:00Z'
        });
      }
      return Response.json(exploreResponse({ rows: [entry(1)], total_count: 1 }));
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    const grid = await screen.findByRole('grid', { name: 'Messages results' });
    await screen.findByText('Synthetic subject 1');
    grid.focus();
    await fireEvent.keyDown(grid, { key: ' ' });

    const exportButton = await screen.findByRole('button', { name: 'Export selection' });
    expect((exportButton as HTMLButtonElement).disabled).toBe(true);
    const body = await preflightRequests[0]!.clone().json();
    expect(body.selection).toMatchObject({
      mode: 'explicit', row_keys: ['message:1'], cache_revision: 'cache-1'
    });

    rendered.unmount();
    state.destroy();
  });


  it('downloads the exact server-authorized raw message export target', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const requests: Request[] = [];
    const createObjectURL = vi.spyOn(URL, 'createObjectURL').mockReturnValue('blob:raw-message');
    const revokeObjectURL = vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => undefined);
    const anchorClick = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => undefined);
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/explore/preflight')) return Response.json({
        count: 1, deletable_count: 1, estimated_bytes: 10, cache_revision: 'cache-1', search_provenance: {},
        unavailable_actions: [{ action: 'open_in_source', reason: 'trusted_source_link_unavailable' }],
        action_targets: [{ action: 'export', message_id: 1, filename: 'message-1.eml' }],
        operation_token: 'operation-1', expires_at: '2026-07-19T10:05:00Z'
      });
      if (path.endsWith('/cli/message/raw')) {
        return new Response('raw mime', { headers: { 'Content-Type': 'message/rfc822' } });
      }
      return Response.json(exploreResponse({ rows: [entry(1)], total_count: 1 }));
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    const grid = await screen.findByRole('grid', { name: 'Messages results' });
    await screen.findByText('Synthetic subject 1');
    grid.focus();
    await fireEvent.keyDown(grid, { key: ' ' });

    await fireEvent.click(await screen.findByRole('button', { name: 'Export selection' }));

    await waitFor(() => expect(requests.some((request) => {
      const url = new URL(request.url);
      return url.pathname.endsWith('/cli/message/raw') && url.searchParams.get('id') === '1';
    })).toBe(true));
    await waitFor(() => expect(createObjectURL).toHaveBeenCalledOnce());
    expect(anchorClick).toHaveBeenCalledOnce();
    expect(revokeObjectURL).toHaveBeenCalledWith('blob:raw-message');
    rendered.unmount();
    state.destroy();
  });


  it('offers meeting export only when every selected row is a meeting', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/explore/preflight')) {
        return Response.json({
          count: 1, deletable_count: 1, estimated_bytes: 10, cache_revision: 'cache-1', search_provenance: {},
          unavailable_actions: [], action_targets: [],
          operation_token: 'operation-1', expires_at: '2026-09-12T17:00:00Z',
        });
      }
      return Response.json(exploreResponse({
        rows: [
          { ...entry(1), message_type: 'email', anchor_message_id: 101 },
          { ...entry(2), message_type: 'meeting_transcript', anchor_message_id: 102 },
        ],
        total_count: 2,
      }));
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    const grid = await screen.findByRole('grid', { name: 'Messages results' });
    await screen.findByText('Synthetic subject 2');
    grid.focus();
    await fireEvent.keyDown(grid, { key: ' ' });
    await waitFor(() => expect(selectionStatus().textContent).toBe('1 selected'));
    expect(screen.queryByRole('button', { name: 'Meeting context…' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Export meeting context' })).toBeNull();

    await fireEvent.keyDown(grid, { key: 'j' });
    await fireEvent.keyDown(grid, { key: ' ' });
    await waitFor(() => expect(selectionStatus().textContent).toBe('2 selected'));
    expect(screen.queryByRole('button', { name: 'Meeting context…' })).toBeNull();

    await fireEvent.keyDown(grid, { key: 'k' });
    await fireEvent.keyDown(grid, { key: ' ' });
    await waitFor(() => expect(selectionStatus().textContent).toBe('1 selected'));
    await fireEvent.click(screen.getByRole('button', { name: 'Meeting context…' }));
    expect(screen.getByRole('button', { name: 'Export meeting context' })).toBeDefined();
    rendered.unmount();
    state.destroy();
  });

  it('exports exact explicit meeting row keys retained while later pages load', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const contextRequests: Request[] = [];
    let resolveNext!: (response: Response) => void;
    let pageRequests = 0;
    vi.spyOn(URL, 'createObjectURL').mockReturnValue('blob:meeting-context');
    vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => undefined);
    vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => undefined);
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/explore/preflight')) {
        return Response.json({
          count: 2, deletable_count: 2, estimated_bytes: 20, cache_revision: 'cache-7', search_provenance: {},
          unavailable_actions: [{ action: 'export', reason: 'raw_export_unavailable' }], action_targets: [],
          operation_token: 'operation-1', expires_at: '2026-09-12T17:00:00Z',
        });
      }
      if (path.endsWith('/meetings/context')) {
        contextRequests.push(request);
        return Response.json({
          schema_version: 1, format: 'json', content: '{"meetings":[]}', content_bytes: 15,
          truncated: false, omitted_message_ids: [],
        });
      }
      if (path.endsWith('/explore')) {
        pageRequests += 1;
        if (pageRequests === 1) {
          return Response.json(exploreResponse({
            rows: [{
              ...entry(7), message_type: 'meeting_transcript', source_type: 'zoom',
              source_identifier: 'synthetic-zoom', anchor_message_id: 107,
            }],
            total_count: 2, cache_revision: 'cache-7', search_provenance: {}, next_cursor: 'page-2',
          }));
        }
        return new Promise<Response>((resolve) => {
          resolveNext = resolve;
        });
      }
      return Response.json({}, { status: 404 });
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    const grid = await screen.findByRole('grid', { name: 'Messages results' });
    await screen.findByText('Synthetic subject 7');
    grid.focus();
    await fireEvent.keyDown(grid, { key: ' ' });
    await waitFor(() => expect(selectionStatus().textContent).toBe('1 selected'));
    const end = fireEvent.keyDown(grid, { key: 'End' });
    await waitFor(() => expect(resolveNext).toBeTypeOf('function'));

    resolveNext(Response.json(exploreResponse({
      rows: [{
        ...entry(91), message_type: 'meeting_transcript', source_type: 'teams',
        source_identifier: 'synthetic-teams', anchor_message_id: 191,
      }],
      total_count: 2, cache_revision: 'cache-7', search_provenance: {},
    })));
    await end;
    const secondRow = (await screen.findByText('Synthetic subject 91')).closest('tr')!;
    await fireEvent.pointerDown(secondRow);
    await fireEvent.keyDown(grid, { key: ' ' });
    await waitFor(() => expect(selectionStatus().textContent).toBe('2 selected'));
    await fireEvent.click(screen.getByRole('button', { name: 'Meeting context…' }));
    await fireEvent.click(screen.getByRole('button', { name: 'Export meeting context' }));

    await waitFor(() => expect(contextRequests).toHaveLength(1));
    const body = await contextRequests[0]!.clone().json();
    expect(body.selection).toMatchObject({
      mode: 'explicit',
      row_keys: ['message:7', 'message:91'],
      cache_revision: 'cache-7',
      search_provenance: {},
    });
    expect(body).toMatchObject({ format: 'json', include_transcript: false });
    rendered.unmount();
    state.destroy();
  });

  it('withholds context export when all canonical meetings include a transcript and a note', async () => {
    window.history.replaceState(null, '', '/');
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL((input as Request).url).pathname;
      if (path.endsWith('/explore/preflight')) return Response.json({
        count: 2, deletable_count: 2, estimated_bytes: 40, cache_revision: 'cache-1',
        search_provenance: {}, unavailable_actions: [], action_targets: [],
        operation_token: 'operation-1', expires_at: '2026-09-12T17:00:00Z',
      });
      const meetingResponse = meetingFixtureResponse(path);
      if (meetingResponse) return meetingResponse;
      return Response.json(exploreResponse({
        rows: [
          { ...entry(7), message_type: 'meeting_transcript', anchor_message_id: 107 },
          { ...entry(8), message_type: 'meeting_note', anchor_message_id: 108 },
        ],
        total_count: 2,
      }));
    });
    const state = new ExploreState(window);
    state.replaceTransient({ filters: [{ dimension: 'kind', values: ['meeting'] }] });
    const view = render(AppShell, { client: createAPIClient(fetchFn), state });
    try {
      const grid = await screen.findByRole('grid', { name: 'Messages results' });
      await screen.findByText('Synthetic subject 8');
      grid.focus();
      await fireEvent.keyDown(grid, { key: ' ' });
      expect(screen.getByRole('button', { name: 'Meeting context…' })).toBeTruthy();
      await fireEvent.click(screen.getByRole('button', { name: 'Select all 2 matching' }));
      await waitFor(() => expect(selectionStatus().textContent).toBe('All 2 matching items selected'));
      expect(screen.queryByRole('button', { name: 'Meeting context…' })).toBeNull();
    } finally {
      view.unmount();
      state.destroy();
    }
  });

  it('passes all-matching exclusions and full search authority to meeting context unchanged', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const preflightSelections: unknown[] = [];
    let contextSelection: unknown;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/explore/preflight')) {
        const body = await request.clone().json();
        preflightSelections.push(body.selection);
        return Response.json({
          count: 4, deletable_count: 4, estimated_bytes: 40, cache_revision: 'cache-search',
          search_provenance: { lexical_index_revision: 'fts-9', vector_generation: 9 },
          unavailable_actions: [], action_targets: [],
          operation_token: 'operation-2', expires_at: '2026-09-12T17:00:00Z',
        });
      }
      if (path.endsWith('/meetings/context')) {
        const body = await request.clone().json();
        contextSelection = body.selection;
        return Response.json(
          { error: 'selection_not_all_meetings', message: 'Meeting context selections may contain only meetings' },
          { status: 400 },
        );
      }
      const meetingResponse = meetingFixtureResponse(path);
      if (meetingResponse) return meetingResponse;
      return Response.json(exploreResponse({
        rows: [
          { ...entry(7), message_type: 'meeting_transcript', anchor_message_id: 107 },
          { ...entry(8), message_type: 'email', anchor_message_id: 108 },
        ],
        total_count: 5,
        cache_revision: 'cache-search',
        search_provenance: { lexical_index_revision: 'fts-9', vector_generation: 9 },
        candidate_snapshot_id: 'snapshot-5',
      }));
    });
    const state = new ExploreState(window);
    state.replaceTransient({
      query: 'planning', searchMode: 'hybrid',
      filters: [{ dimension: 'message_type', values: ['meeting_transcript'] }]
    });
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    const grid = await screen.findByRole('grid', { name: 'Messages results' });
    await screen.findByText('Synthetic subject 8');
    grid.focus();
    await fireEvent.keyDown(grid, { key: 'A' });
    await fireEvent.click(screen.getByRole('button', { name: 'Select all 5 matching' }));
    await fireEvent.keyDown(grid, { key: ' ' });
    await fireEvent.click(screen.getByRole('button', { name: 'Meeting context…' }));
    await fireEvent.click(screen.getByRole('button', { name: 'Export meeting context' }));

    expect((await screen.findByRole('alert')).textContent).toContain('Select meetings only');
    expect(contextSelection).toMatchObject({
      mode: 'all_matching',
      exclusions: ['message:7'],
      cache_revision: 'cache-search',
      search_provenance: { lexical_index_revision: 'fts-9', vector_generation: 9 },
      candidate_snapshot_id: 'snapshot-5',
    });
    expect(preflightSelections).toContainEqual(contextSelection);
    rendered.unmount();
    state.destroy();
  });


  it('records a transient scroll anchor without refetching the durable predicate', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      return Response.json({
        rows: [
          {
            key: 'message:1',
            kind: 'message',
            message_type: 'email',
            conversation_type: 'email',
            title: 'Synthetic subject',
            preview: 'Synthetic excerpt',
            occurred_at: '2026-07-18T12:00:00Z',
            source_id: 1,
            source_identifier: 'archive@example.com',
            source_type: 'synthetic',
            participant_labels: ['Example Person'],
            participant_ids: [1],
            attachment_count: 0,
            attachment_size: 0,
            has_attachments: false,
            deleted_from_source: false,
            message_count: 1,
            match: {}
          }
        ],
        total_count: 1,
        cache_revision: 'cache-1',
        search_provenance: { lexical_index_revision: 'fts-1' }
      });
    });
    const state = new ExploreState(window);
    render(AppShell, { client: createAPIClient(fetchFn), state, enabled: true });
    const grid = await screen.findByRole('grid', { name: 'Messages results' });
    await waitFor(() => expect(requests).toHaveLength(1));
    await screen.findByText('Synthetic subject');

    Object.defineProperty(scrollBoxOf(grid), 'scrollTop', { configurable: true, value: 12, writable: true });
    await fireEvent.scroll(scrollBoxOf(grid));
    await waitFor(() => expect(state.current.scrollAnchor).toEqual({ key: 'message:1', offset: 12, row: 0 }));

    expect(requests).toHaveLength(1);
    state.destroy();
  });


  it('does not refetch when an equal-content filters array replaces the current one by reference', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      return Response.json(exploreResponse());
    });
    const state = new ExploreState(window);
    render(AppShell, { client: createAPIClient(fetchFn), state, enabled: true });
    await screen.findByRole('grid', { name: 'Messages results' });
    await waitFor(() => expect(requests).toHaveLength(1));

    state.replaceTransient({ filters: [{ dimension: 'domain', values: ['example.com'] }] });
    await waitFor(() => expect(requests).toHaveLength(2));

    // A fresh array with the same filter content must not change the
    // canonical predicate fingerprint, so no new request should fire.
    state.replaceTransient({ filters: [{ dimension: 'domain', values: ['example.com'] }] });
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(requests).toHaveLength(2);

    // A genuine content change is a different fingerprint and must refetch.
    state.replaceTransient({ filters: [{ dimension: 'domain', values: ['other.example'] }] });
    await waitFor(() => expect(requests).toHaveLength(3));
    state.destroy();
  });


  it('debounces rapid visible conversation churn into one exact-count request', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const countRequests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/match-counts')) {
        countRequests.push(request);
        const body = await request.clone().json();
        return Response.json({
          counts: body.row_keys.map((row_key: string) => ({ row_key, count: 1 })),
          cache_revision: 'cache-1', lexical_index_revision: 'fts-1',
          canonical_query_hash: 'query-1'
        });
      }
      return Response.json(exploreResponse({
        rows: Array.from({ length: 100 }, (_, index) => ({
          ...entry(index + 1), kind: 'conversation', message_type: 'sms'
        })),
        total_count: 100,
        search_provenance: { lexical_index_revision: 'fts-1' }
      }));
    });
    const state = new ExploreState(window);
    state.replaceTransient({ query: 'alpha', searchMode: 'full_text' });
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    try {
      const grid = await screen.findByRole('grid', { name: 'Messages results' }) as HTMLDivElement;
      await screen.findByText('Synthetic subject 1');
      // Each scroll moves the rendered rows by one, 20 ms apart: every change
      // lands inside the 60 ms debounce of the one before it.
      emulateScrollLayout(grid);
      for (const scrollTop of [36, 72, 108, 144]) {
        Object.defineProperty(scrollBoxOf(grid), 'scrollTop', { configurable: true, value: scrollTop, writable: true });
        await fireEvent.scroll(scrollBoxOf(grid));
        await vi.advanceTimersByTimeAsync(20);
      }
      expect(screen.getByText('Synthetic subject 20')).toBeDefined();

      await vi.advanceTimersByTimeAsync(100);
      await waitFor(() => expect(countRequests).toHaveLength(1));
      // The one request counts the rows on screen after the last scroll.
      const { row_keys: rowKeys } = await countRequests[0]!.clone().json() as { row_keys: string[] };
      expect(rowKeys).toContain('message:20');
    } finally {
      rendered.unmount();
      state.destroy();
      vi.useRealTimers();
    }
  });


  it('keeps a cached exact lexical match count across a workspace round-trip away from Everything and back', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    let matchCountCalls = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/match-counts')) {
        matchCountCalls += 1;
        return Response.json({
          counts: [{ row_key: 'message:1', count: 3 }], cache_revision: 'cache-1',
          lexical_index_revision: 'fts-1', canonical_query_hash: 'query-1'
        });
      }
      return Response.json(exploreResponse({
        rows: [{ ...entry(1), kind: 'conversation', message_type: 'sms' }], total_count: 1,
        search_provenance: { lexical_index_revision: 'fts-1' }
      }));
    });
    const state = new ExploreState(window);
    state.replaceTransient({ query: 'alpha', searchMode: 'full_text' });
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    try {
      await screen.findByText('Synthetic subject 1');
      await vi.advanceTimersByTimeAsync(100);
      await waitFor(() => expect(matchCountCalls).toBe(1));
      await screen.findByText('3 lexical matches');

      // Leave Everything (destroying EverythingWorkspace) and come back.
      const nav = screen.getByRole('navigation', { name: 'Primary' });
      await fireEvent.click(screen.getByRole('button', { name: 'Settings' }));
      expect(screen.queryByRole('main', { name: 'Messages' })).toBeNull();
      await fireEvent.click(within(nav).getByRole('button', { name: 'Messages' }));

      await screen.findByText('Synthetic subject 1');
      await vi.advanceTimersByTimeAsync(100);

      // The cached count must be reused, not refetched, after the round-trip.
      expect(await screen.findByText('3 lexical matches')).toBeDefined();
      expect(matchCountCalls).toBe(1);
    } finally {
      rendered.unmount();
      state.destroy();
      vi.useRealTimers();
    }
  });

  it('refetches a persisted group reading-pane detail after the analytical cache rebuilds', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    let cacheRevision = 'cache-1';
    let count = 12;
    let label = 'Group Seven v1';
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/groups')) {
        const row = { key: '7', label, count, estimated_bytes: 42, latest_at: '2026-07-18T12:00:00Z' };
        const body = await request.clone().json();
        return Response.json({ ...(body.group_key ? { overview: { first_at: '2026-07-01T12:00:00Z', activity: [{ bucket: '2026-07', count }], co_participants: [] } } : {}), rows: [row], total_count: 1, cache_revision: cacheRevision, search_provenance: {} });
      }
      return Response.json(exploreResponse({ cache_revision: cacheRevision }));
    });
    const state = new ExploreState(window);
    state.commitNavigation({ groupingChain: ['source'] });
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    await screen.findByText('Group Seven v1');

    await fireEvent.click(screen.getByRole('button', { name: 'Show items in Group Seven v1' }));
    expect(await screen.findByRole('complementary', { name: 'Reading pane: Group Seven v1' })).toBeDefined();
    expect(await screen.findByText(/12 items/)).toBeDefined();

    // Leave Everything via a workspace switch (destroying EverythingWorkspace,
    // but not the session that persists the loaded detail — commitWorkspace
    // resets selectedRow to null, so a normal round-trip through the
    // Everything tab would already wipe the cached detail; use Back instead,
    // which restores the exact prior committed state — including the same
    // selected group — while still tearing down and recreating the
    // component) and simulate an analytical cache rebuild — same key and
    // predicate, but the underlying data changed — while away.
    const nav = screen.getByRole('navigation', { name: 'Primary' });
    await fireEvent.click(screen.getByRole('button', { name: 'Settings' }));
    expect(screen.queryByRole('main', { name: 'Messages' })).toBeNull();
    cacheRevision = 'cache-2';
    count = 99;
    label = 'Group Seven v2';
    window.history.back();
    await new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));

    // Must reflect the rebuilt data, not the detail persisted from before
    // the rebuild under the same group key and predicate.
    expect(await screen.findByRole('complementary', { name: 'Reading pane: Group Seven v2' })).toBeDefined();
    expect(await screen.findByText(/99 items/)).toBeDefined();
    expect(screen.queryByText(/12 items/)).toBeNull();
    rendered.unmount();
    state.destroy();
  });

  // This coverage previously drove AppShell into the legacy People branch
  // (workspace: 'people') to exercise debouncedSearchPatch's integration
  // mechanics. normalize() now eagerly rewrites 'people' to 'relationships'
  // on every navigation, so that branch is unreachable through ExploreState.
  // The same debounce/flush/cancel mechanics are still live and reachable
  // through the Files workspace's filename-query input, so these three
  // tests exercise them there instead.

  it('aborts an in-flight exact-count request on visible churn and on destroy', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const countSignals: AbortSignal[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (new URL(request.url).pathname.endsWith('/match-counts')) {
        countSignals.push(request.signal);
        return new Promise<Response>(() => undefined);
      }
      return Response.json(exploreResponse({
        rows: Array.from({ length: 100 }, (_, index) => ({
          ...entry(index + 1), kind: 'conversation', message_type: 'sms'
        })),
        total_count: 100,
        search_provenance: { lexical_index_revision: 'fts-1' }
      }));
    });
    const state = new ExploreState(window);
    state.replaceTransient({ query: 'alpha', searchMode: 'full_text' });
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    try {
      const grid = await screen.findByRole('grid', { name: 'Messages results' }) as HTMLDivElement;
      await vi.advanceTimersByTimeAsync(60);
      await waitFor(() => expect(countSignals).toHaveLength(1));

      emulateScrollLayout(grid);
      Object.defineProperty(scrollBoxOf(grid), 'scrollTop', { configurable: true, value: 180, writable: true });
      await fireEvent.scroll(scrollBoxOf(grid));
      expect(countSignals[0]!.aborted).toBe(true);
      await vi.advanceTimersByTimeAsync(60);
      await waitFor(() => expect(countSignals).toHaveLength(2));

      rendered.unmount();
      expect(countSignals[1]!.aborted).toBe(true);
    } finally {
      state.destroy();
      vi.useRealTimers();
    }
  });


  it('uses one analytical context for grouped and timeline presentations', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url).pathname;
      if (!path.endsWith('/telemetry/events')) requests.push(request);
      return Response.json(exploreResponse({ rows: [entry(1)], total_count: 1 }));
    });
    const state = new ExploreState(window);
    state.commitNavigation({ groupingChain: ['source'] });
    state.commitSearch('quarterly', 'full_text');
    const rendered = renderRecordingShell(createAPIClient(fetchFn), state);

    await waitFor(() => expect(requests).toHaveLength(1));
    expect(new URL(requests[0]!.url).pathname).toBe('/api/v1/explore/groups');

    state.commitNavigation({ groupingChain: [], presentation: 'timeline' });
    expect(await screen.findByRole('region', { name: 'Canonical activity timeline' })).toBeDefined();
    expect(await screen.findByText('Synthetic subject 1')).toBeDefined();
    expect(screen.queryByRole('region', { name: 'Recordings' })).toBeNull();
    expect(screen.queryByRole('heading', { name: /^Results/ })).toBeNull();
    expect(document.querySelector('.results-primary--recordings')).toBeNull();
    expect(new URL(requests.at(-1)!.url).pathname).toBe('/api/v1/explore');

    state.commitNavigation({ presentation: 'files' });
    expect(state.current).toMatchObject({ workspace: 'files', presentation: 'files' });
    expect(await screen.findByRole('main', { name: 'Files' })).toBeDefined();
    expect(screen.queryByRole('grid', { name: 'Files in current context' })).toBeNull();
    expect(screen.queryByRole('region', { name: 'Recordings' })).toBeNull();
    rendered.unmount();
    state.destroy();
  });


  it('renders dense group rows and drills a supported dimension into entry filters', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      if (new URL(request.url).pathname.endsWith('/groups')) {
        return Response.json({
          rows: [sourceGroup],
          total_count: 1,
          cache_revision: 'cache-1',
          search_provenance: {}
        });
      }
      return Response.json(exploreResponse());
    });
    const state = new ExploreState(window);
    state.replaceTransient({ groupingChain: ['source'] });
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });

    await screen.findByText('Example source');
    await fireEvent.click(screen.getByRole('button', { name: 'Show items in Example source' }));
    await waitFor(() => expect(requests).toHaveLength(3));

    const entryRequest = requests.find((request) => new URL(request.url).pathname === '/api/v1/explore');
    const detailRequest = requests.find((request) => {
      const path = new URL(request.url).pathname;
      return path.endsWith('/groups') && request !== requests[0];
    });
    expect(entryRequest).toBeDefined();
    expect(detailRequest).toBeDefined();
    await expect(entryRequest!.clone().json()).resolves.toMatchObject({
      filters: [{ dimension: 'source', values: ['7'] }]
    });
    await expect(detailRequest!.clone().json()).resolves.toMatchObject({
      filters: [{ dimension: 'source', values: ['7'] }],
      grouping: ['source'],
      group_key: '7',
      limit: 1
    });
    expect(state.current.groupingChain).toEqual([]);
    rendered.unmount();
    state.destroy();
  });


  it('drills and selects a People group during semantic search end-to-end', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const meetingResponse = meetingFixtureResponse(new URL(request.url).pathname);
      if (meetingResponse) return meetingResponse;
      requests.push(request);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/coverage')) return Response.json({
        status: 'ready', eligible_count: 3, embedded_count: 3, percentage: 100,
        vector_generation: 7, cache_revision: 'cache-1', actions: []
      });
      if (path.endsWith('/explore/files')) return Response.json({
        files: [], total_count: 0, cache_revision: 'cache-1',
        search_provenance: { vector_generation: 7 }, candidate_snapshot_id: 'snapshot-files'
      });
      if (path.endsWith('/groups')) {
        const body = await request.clone().json();
        const filtered = Array.isArray(body.filters) && body.filters.length > 0;
        return Response.json({
          rows: filtered
            ? [{ key: '2', label: 'Bob', count: 1, estimated_bytes: 300, latest_at: '2026-07-18T12:00:00Z' }]
            : [
                { key: '1', label: 'Alice', count: 3, estimated_bytes: 630, latest_at: '2026-07-18T12:00:00Z' },
                { key: '2', label: 'Bob', count: 1, estimated_bytes: 300, latest_at: '2026-07-18T12:00:00Z' }
              ],
          total_count: filtered ? 1 : 2,
          cache_revision: 'cache-1',
          search_provenance: { vector_generation: 7 },
          candidate_snapshot_id: 'snapshot-groups'
        });
      }
      return Response.json(exploreResponse({
        rows: [entry(3)], total_count: 1,
        search_provenance: { vector_generation: 7 },
        candidate_snapshot_id: 'snapshot-entries'
      }));
    });
    const state = new ExploreState(window);
    state.replaceSearchDraft('alpha', 'semantic');
    state.replaceTransient({ groupingChain: ['participant'] });
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });

    await screen.findByText('Bob');
    await fireEvent.click(screen.getByRole('button', { name: 'Show items in Bob' }));
    await screen.findByText('Synthetic subject 3');

    const entryRequest = requests.find((request) => new URL(request.url).pathname === '/api/v1/explore');
    expect(entryRequest).toBeDefined();
    const entryBody = await entryRequest!.clone().json();
    expect(entryBody).toMatchObject({
      query: 'alpha',
      search_mode: 'semantic',
      filters: [{ dimension: 'participant', values: ['2'] }]
    });
    expect(entryBody.candidate_snapshot_id).toBeUndefined();

    const groupsBodies = async () => Promise.all(requests
      .filter((request) => new URL(request.url).pathname === '/api/v1/explore/groups')
      .map((request) => request.clone().json()));
    await waitFor(async () => {
      expect((await groupsBodies()).some((body) => body.group_key === '2')).toBe(true);
    });
    expect((await groupsBodies()).filter(body => body.group_key === '2')).toHaveLength(1);
    const detailBody = (await groupsBodies()).find((body) => body.group_key === '2');
    expect(detailBody).toMatchObject({
      query: 'alpha',
      search_mode: 'semantic',
      filters: [{ dimension: 'participant', values: ['2'] }],
      grouping: ['participant'],
      group_key: '2',
      limit: 1
    });
    expect(detailBody.candidate_snapshot_id).toBeUndefined();
    expect(state.current.selectedRow).toBe('group:participant:2');
    expect(state.current.filters).toEqual([{ dimension: 'participant', values: ['2'] }]);
    expect(state.current.groupingChain).toEqual([]);
    rendered.unmount();
    state.destroy();
  });


  it('aborts superseded and destroyed requests without destroying injected state', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const signals: AbortSignal[] = [];
    const fetchFn = vi.fn<typeof fetch>((input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (new URL(request.url).pathname.endsWith('/media/search')) return Promise.resolve(Response.json({}, { status: 503 }));
      signals.push(request.signal);
      return new Promise<Response>(() => undefined);
    });
    const state = new ExploreState(window);
    const destroy = vi.spyOn(state, 'destroy');
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    await waitFor(() => expect(signals).toHaveLength(1));

    state.commitSearch('next generation', 'full_text');
    await waitFor(() => expect(signals).toHaveLength(2));
    expect(signals[0]!.aborted).toBe(true);

    rendered.unmount();
    expect(signals[1]!.aborted).toBe(true);
    expect(destroy).not.toHaveBeenCalled();
    state.destroy();
  });


  it('invalidates a late-settling noncompliant request before destroy aborts it', async () => {
    const initialState = {
      schemaVersion: 1, workspace: 'everything', query: '', searchMode: 'full_text', filters: [],
      groupingChain: [], presentation: 'table', sort: [{ field: 'occurred_at', direction: 'desc' }],
      columns: ['kind', 'people', 'title', 'excerpt', 'time', 'attachments'], columnWidths: {},
      activeRow: 'message:1200', selectedRow: null, inspectorPinned: true,
      conversationAnchor: null, scrollAnchor: { key: 'message:1190', offset: 5 }
    };
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify(initialState))}`);
    let resolveRequest: ((response: Response) => void) | undefined;
    const fetchFn = vi.fn<typeof fetch>(() => new Promise<Response>((resolve) => { resolveRequest = resolve; }));
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    await waitFor(() => expect(fetchFn).toHaveBeenCalledOnce());

    rendered.unmount();
    resolveRequest?.(Response.json(exploreResponse({
      rows: [entry(1)], total_count: 1200, next_cursor: 'page:500'
    })));
    await new Promise((resolve) => setTimeout(resolve, 20));

    expect(fetchFn).toHaveBeenCalledOnce();
    state.destroy();
  });


  it('counts listed mail the cache lacks, and selects only what the cache has', async ({ onTestFinished }) => {
    window.history.replaceState(null, '', '/');
    const rows = [1, 2, 3, 4, 5].map((index) => ({ ...entry(index), not_in_cache: index <= 2 }));
    const fetchFn = vi.fn<typeof fetch>(async (input) => Response.json(new URL((input as Request).url).pathname.endsWith('/explore/preflight')
      ? { count: 3, deletable_count: 3, estimated_bytes: 30, cache_revision: 'cache-1', search_provenance: {}, unavailable_actions: [], action_targets: [], operation_token: 'operation-1', expires_at: '2027-07-19T10:05:00Z' }
      : exploreResponse({ rows, total_count: 3 })));
    const state = new ExploreState(window);
    const view = render(AppShell, { client: createAPIClient(fetchFn), state });
    onTestFinished(() => { view.unmount(); state.destroy(); });
    const grid = await screen.findByRole('grid', { name: 'Messages results' });
    await screen.findByText('Synthetic subject 5');

    expect(await screen.findByText('5 items')).toBeTruthy();
    expect(grid.getAttribute('aria-rowcount')).toBe('6');
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Select all selectable items' }));
    await fireEvent.click(await screen.findByRole('button', { name: 'Select all 3 matching' }));
    expect(await screen.findByText('All 3 selected')).toBeTruthy();
  });

  it('does not count archive-listed mail twice', async ({ onTestFinished }) => {
    window.history.replaceState(null, '', '/');
    const rows = [1, 2, 3].map((index) => ({ ...entry(index), not_in_cache: true }));
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json(exploreResponse({ rows, total_count: 3, cache_revision: 'live-1' })));
    const state = new ExploreState(window);
    const view = render(AppShell, { client: createAPIClient(fetchFn), state });
    onTestFinished(() => { view.unmount(); state.destroy(); });
    await screen.findByText('Synthetic subject 3');

    expect(await screen.findByText('3 items')).toBeTruthy();
  });

  it('loads cursor pages from grid interaction and deduplicates stable server keys', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      const body = await request.clone().json();
      return Response.json(
        body.cursor
          ? exploreResponse({ rows: [entry(2), entry(3)], total_count: 3 })
          : exploreResponse({ rows: [entry(1), entry(2)], total_count: 3, next_cursor: 'page-2' })
      );
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    const grid = await screen.findByRole('grid', { name: 'Messages results' }) as HTMLDivElement;
    await screen.findByText('Synthetic subject 2');

    Object.defineProperty(scrollBoxOf(grid), 'scrollTop', { configurable: true, value: 36, writable: true });
    await fireEvent.scroll(scrollBoxOf(grid));

    await screen.findByText('Synthetic subject 3');
    expect(requests).toHaveLength(2);
    await expect(requests[1]!.clone().json()).resolves.toMatchObject({ cursor: 'page-2' });
    expect(screen.getAllByText('Synthetic subject 2')).toHaveLength(1);
    rendered.unmount();
    state.destroy();
  });


  it('loads through cursor pages to restore a concrete selected row from a direct URL', async () => {
    const initialState = {
      schemaVersion: 1, workspace: 'everything', query: '', searchMode: 'full_text', filters: [],
      groupingChain: [], presentation: 'table', sort: [{ field: 'occurred_at', direction: 'desc' }],
      columns: ['kind', 'people', 'title', 'excerpt', 'time', 'attachments'], columnWidths: {},
      activeRow: null, selectedRow: 'message:1200', inspectorPinned: true,
      conversationAnchor: null, scrollAnchor: null
    };
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify(initialState))}`);
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      const body = await request.clone().json();
      const offset = body.cursor ? Number(String(body.cursor).slice('page:'.length)) : 0;
      return Response.json(exploreResponse({
        rows: Array.from({ length: 500 }, (_, index) => entry(offset + index + 1)),
        total_count: 1500,
        ...(offset + 500 < 1500 ? { next_cursor: `page:${offset + 500}` } : {})
      }));
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });

    expect(await screen.findByRole('complementary', { name: 'Reading pane: Synthetic subject 1200' })).toBeDefined();
    expect(requests).toHaveLength(3);
    expect(state.current.selectedRow).toBe('message:1200');
    rendered.unmount();
    state.destroy();
  });


  it('restores every required durable identity while retaining page-one focus geometry', async () => {
    const initialState = {
      schemaVersion: 1, workspace: 'everything', query: '', searchMode: 'full_text', filters: [],
      groupingChain: [], presentation: 'table', sort: [{ field: 'occurred_at', direction: 'desc' }],
      columns: ['kind', 'people', 'title', 'excerpt', 'time', 'attachments'], columnWidths: {},
      activeRow: 'message:1', selectedRow: 'message:1200', inspectorPinned: true,
      conversationAnchor: null, scrollAnchor: { key: 'message:1', offset: 7 }
    };
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify(initialState))}`);
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      const body = await request.clone().json();
      const offset = body.cursor ? Number(String(body.cursor).slice('page:'.length)) : 0;
      return Response.json(exploreResponse({
        rows: Array.from({ length: 500 }, (_, index) => entry(offset + index + 1)),
        total_count: 1500,
        ...(offset + 500 < 1500 ? { next_cursor: `page:${offset + 500}` } : {})
      }));
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });

    expect(await screen.findByRole('complementary', { name: 'Reading pane: Synthetic subject 1200' })).toBeDefined();
    const grid = screen.getByRole('grid', { name: 'Messages results' }) as HTMLDivElement;
    await waitFor(() => expect(grid.getAttribute('aria-activedescendant')).toBe('everything-row-message-3a-1'));
    await waitFor(() => expect(scrollBoxOf(grid).scrollTop).toBe(7));
    expect(requests).toHaveLength(3);
    expect(state.current.activeRow).toBe('message:1');
    expect(state.current.scrollAnchor).toEqual({ key: 'message:1', offset: 7 });
    expect(state.current.selectedRow).toBe('message:1200');
    rendered.unmount();
    state.destroy();
  });


  it('exhausts finite pages once when a distinct selected row is missing', async () => {
    const initialState = {
      schemaVersion: 1, workspace: 'everything', query: '', searchMode: 'full_text', filters: [],
      groupingChain: [], presentation: 'table', sort: [{ field: 'occurred_at', direction: 'desc' }],
      columns: ['kind', 'people', 'title', 'excerpt', 'time', 'attachments'], columnWidths: {},
      activeRow: 'message:1', selectedRow: 'message:missing', inspectorPinned: true,
      conversationAnchor: null, scrollAnchor: { key: 'message:1', offset: 0 }
    };
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify(initialState))}`);
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      const body = await request.clone().json();
      return Response.json(body.cursor
        ? exploreResponse({ rows: [entry(2)], total_count: 2 })
        : exploreResponse({ rows: [entry(1)], total_count: 2, next_cursor: 'page:1' }));
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });

    expect((await screen.findByRole('alert')).textContent).toContain('selected entry is no longer available');
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(requests).toHaveLength(2);
    expect(state.current.activeRow).toBe('message:1');
    expect(state.current.selectedRow).toBe('message:missing');
    rendered.unmount();
    state.destroy();
  });


  it('retries the explore page from a reading pane whose cache is unavailable', async () => {
    const initialState = {
      schemaVersion: 1, workspace: 'everything', query: '', searchMode: 'full_text', filters: [],
      groupingChain: [], presentation: 'table', sort: [{ field: 'occurred_at', direction: 'desc' }],
      columns: ['kind', 'people', 'title', 'excerpt', 'time', 'attachments'], columnWidths: {},
      activeRow: 'message:1', selectedRow: 'message:1', inspectorPinned: true,
      conversationAnchor: null, scrollAnchor: { key: 'message:1', offset: 0 }
    };
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify(initialState))}`);
    let explores = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (!new URL(request.url).pathname.endsWith('/explore')) return Response.json(exploreResponse());
      if (++explores === 1) {
        return Response.json({ error: 'cache_unavailable', message: 'Cache missing.', readiness: 'absent', recovery_action: 'msgvault build-cache' }, { status: 503 });
      }
      return Response.json(exploreResponse({ rows: [entry(1)], total_count: 1 }));
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    try {
      const pane = await screen.findByRole('complementary', { name: /^Reading pane/ });
      await within(pane).findByText(/Cache missing\./);
      await fireEvent.click(within(pane).getByRole('button', { name: 'Retry' }));
      expect(await screen.findByRole('complementary', { name: 'Reading pane: Synthetic subject 1' })).toBeDefined();
      expect(explores).toBe(2);
    } finally {
      rendered.unmount();
      state.destroy();
    }
  });


  it('restores a later selected row with earlier focus geometry through Back and Forward', async () => {
    const initialState = {
      schemaVersion: 1, workspace: 'everything', query: '', searchMode: 'full_text', filters: [],
      groupingChain: [], presentation: 'table', sort: [{ field: 'occurred_at', direction: 'desc' }],
      columns: ['kind', 'people', 'title', 'excerpt', 'time', 'attachments'], columnWidths: {},
      activeRow: 'message:1', selectedRow: 'message:1200', inspectorPinned: true,
      conversationAnchor: null, scrollAnchor: { key: 'message:1', offset: 4 }
    };
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify(initialState))}`);
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      const body = await request.clone().json();
      const offset = body.cursor ? Number(String(body.cursor).slice('page:'.length)) : 0;
      return Response.json(exploreResponse({
        rows: Array.from({ length: 500 }, (_, index) => entry(offset + index + 1)),
        total_count: 1500,
        ...(offset + 500 < 1500 ? { next_cursor: `page:${offset + 500}` } : {})
      }));
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    await screen.findByRole('complementary', { name: 'Reading pane: Synthetic subject 1200' });
    await fireEvent.click(screen.getByRole('button', { name: 'Settings' }));
    expect(screen.queryByRole('complementary', { name: 'Reading pane: Synthetic subject 1200' })).toBeNull();

    window.history.back();
    await new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));
    expect(await screen.findByRole('complementary', { name: 'Reading pane: Synthetic subject 1200' })).toBeDefined();
    const grid = screen.getByRole('grid', { name: 'Messages results' }) as HTMLDivElement;
    await waitFor(() => expect(requests).toHaveLength(6));
    await waitFor(() => expect(grid.getAttribute('aria-activedescendant')).toBe('everything-row-message-3a-1'));
    await waitFor(() => expect(scrollBoxOf(grid).scrollTop).toBe(4));

    window.history.forward();
    await new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));
    await waitFor(() => expect(screen.getByRole('button', { name: 'Settings' }).getAttribute('aria-current')).toBe('page'));
    expect(screen.queryByRole('complementary', { name: 'Reading pane: Synthetic subject 1200' })).toBeNull();
    rendered.unmount();
    state.destroy();
  });


  it('rehydrates an exact aggregate selection after the grouped rows are absent', async () => {
    const initialState = {
      schemaVersion: 1, workspace: 'everything', query: 'alpha', searchMode: 'full_text',
      filters: [{ dimension: 'domain', values: ['example.com'] }], groupingChain: [],
      presentation: 'table', sort: [{ field: 'occurred_at', direction: 'desc' }],
      columns: ['kind', 'people', 'title', 'excerpt', 'time', 'attachments'], columnWidths: {},
      activeRow: null, selectedRow: 'group:participant:42', inspectorPinned: true,
      conversationAnchor: null, scrollAnchor: null
    };
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify(initialState))}`);
    const groupRequests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const meetingResponse = meetingFixtureResponse(new URL(request.url).pathname);
      if (meetingResponse) return meetingResponse;
      if (new URL(request.url).pathname.endsWith('/groups')) {
        groupRequests.push(request);
        const body = await request.clone().json();
        return Response.json({
          ...(body.group_key ? { overview: { first_at: '2026-07-01T12:00:00Z', activity: [{ bucket: '2026-07', count: 3 }], co_participants: [] } } : {}),
          rows: [{ key: '42', label: 'Alice Example', count: 3, estimated_bytes: 512, latest_at: '2026-07-18T12:00:00Z' }],
          total_count: 1, cache_revision: 'cache-1', search_provenance: { lexical_index_revision: 'fts-1' }
        });
      }
      if (new URL(request.url).pathname.endsWith('/files')) {
        return Response.json({ files: [], total_count: 0, cache_revision: 'cache-1', search_provenance: {} });
      }
      return Response.json(exploreResponse({ search_provenance: { lexical_index_revision: 'fts-1' } }));
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });

    const reading = await screen.findByRole('complementary', { name: 'Reading pane: Alice Example' });
    expect(within(reading).getByText(/3 items/)).toBeDefined();
    expect(groupRequests).toHaveLength(1);
    await expect(groupRequests[0]!.clone().json()).resolves.toMatchObject({
      filters: [
        { dimension: 'domain', values: ['example.com'] }
      ],
      query: 'alpha',
      search_mode: 'full_text',
      grouping: ['participant'],
      group_key: '42',
      limit: 1,
      presentation: 'table'
    });
    rendered.unmount();
    state.destroy();
  });


  it('hydrates the requested participant group when a co-participant ranks first', async () => {
    const initialState = {
      schemaVersion: 1, workspace: 'everything', query: '', searchMode: 'full_text',
      filters: [{ dimension: 'participant', values: ['2'] }], groupingChain: [],
      presentation: 'table', sort: [{ field: 'occurred_at', direction: 'desc' }],
      columns: ['kind', 'people', 'title', 'excerpt', 'time', 'attachments'], columnWidths: {},
      activeRow: null, selectedRow: 'group:participant:2', inspectorPinned: true,
      conversationAnchor: null, scrollAnchor: null
    };
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify(initialState))}`);
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const meetingResponse = meetingFixtureResponse(new URL(request.url).pathname);
      if (meetingResponse) return meetingResponse;
      if (new URL(request.url).pathname.endsWith('/groups')) {
        const body = await request.clone().json();
        // Filtering by participant 2 does not make them the sole group:
        // co-participant Alice appears on every matching entry and ranks
        // first, so an unkeyed top-1 request would resolve the wrong group.
        // The daemon's group_key filter returns the exact match instead.
        const rows = [
          { key: '1', label: 'Alice', count: 8, estimated_bytes: 800, latest_at: '2026-07-18T12:00:00Z' },
          { key: '2', label: 'Bob', count: 5, estimated_bytes: 500, latest_at: '2026-07-18T12:00:00Z' }
        ];
        const matched = body.group_key
          ? rows.filter((row) => row.key === body.group_key)
          : rows.slice(0, body.limit ?? rows.length);
        return Response.json({
          ...(body.group_key ? { overview: { first_at: '2026-07-01T12:00:00Z', activity: [{ bucket: '2026-07', count: 5 }], co_participants: [] } } : {}),
          rows: matched, total_count: body.group_key ? matched.length : rows.length,
          cache_revision: 'cache-1', search_provenance: {}
        });
      }
      if (new URL(request.url).pathname.endsWith('/files')) {
        return Response.json({ files: [], total_count: 0, cache_revision: 'cache-1', search_provenance: {} });
      }
      return Response.json(exploreResponse());
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });

    const reading = await screen.findByRole('complementary', { name: 'Reading pane: Bob' });
    expect(within(reading).getByText(/5 items/)).toBeDefined();
    expect(screen.queryByRole('complementary', { name: 'Reading pane: Alice' })).toBeNull();
    rendered.unmount();
    state.destroy();
  });


  it('hydrates a group ranked beyond any bounded page walk with one keyed request', async () => {
    const initialState = {
      schemaVersion: 1, workspace: 'everything', query: '', searchMode: 'full_text',
      filters: [{ dimension: 'participant', values: ['2'] }], groupingChain: [],
      presentation: 'table', sort: [{ field: 'occurred_at', direction: 'desc' }],
      columns: ['kind', 'people', 'title', 'excerpt', 'time', 'attachments'], columnWidths: {},
      activeRow: null, selectedRow: 'group:participant:2', inspectorPinned: true,
      conversationAnchor: null, scrollAnchor: null
    };
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify(initialState))}`);
    const groupRequests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const meetingResponse = meetingFixtureResponse(new URL(request.url).pathname);
      if (meetingResponse) return meetingResponse;
      if (new URL(request.url).pathname.endsWith('/groups')) {
        groupRequests.push(request);
        const body = await request.clone().json();
        // Bob ranks 601st: a paging client capped at 5 pages of 100 rows
        // would never reach him. The daemon's group_key filter returns the
        // exact match; unkeyed requests page the ranked co-participants.
        const ranked = Array.from({ length: 600 }, (_, index) => ({
          key: `co-${index}`, label: `Co-participant ${index}`, count: 601 - index,
          estimated_bytes: 90, latest_at: '2026-07-18T12:00:00Z'
        }));
        ranked.push({ key: '2', label: 'Bob', count: 5, estimated_bytes: 500, latest_at: '2026-07-18T12:00:00Z' });
        if (body.group_key) {
          const matched = ranked.filter((row) => row.key === body.group_key);
          return Response.json({
            overview: { first_at: '2026-07-01T12:00:00Z', activity: [{ bucket: '2026-07', count: 5 }], co_participants: [] },
          rows: matched, total_count: matched.length,
            cache_revision: 'cache-1', search_provenance: {}
          });
        }
        const offset = body.cursor ? Number(body.cursor) : 0;
        const page = ranked.slice(offset, offset + (body.limit ?? 100));
        const next = offset + page.length;
        return Response.json({
          rows: page, total_count: ranked.length, cache_revision: 'cache-1', search_provenance: {},
          ...(next < ranked.length ? { next_cursor: String(next) } : {})
        });
      }
      if (new URL(request.url).pathname.endsWith('/files')) {
        return Response.json({ files: [], total_count: 0, cache_revision: 'cache-1', search_provenance: {} });
      }
      return Response.json(exploreResponse());
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });

    const reading = await screen.findByRole('complementary', { name: 'Reading pane: Bob' });
    expect(within(reading).getByText(/5 items/)).toBeDefined();
    expect(groupRequests).toHaveLength(1);
    await expect(groupRequests[0]!.clone().json()).resolves.toMatchObject({
      group_key: '2',
      limit: 1
    });
    rendered.unmount();
    state.destroy();
  });


  it('reports an absent group key truthfully instead of selecting a top-ranked wrong group', async () => {
    const initialState = {
      schemaVersion: 1, workspace: 'everything', query: '', searchMode: 'full_text',
      filters: [{ dimension: 'participant', values: ['2'] }], groupingChain: [],
      presentation: 'table', sort: [{ field: 'occurred_at', direction: 'desc' }],
      columns: ['kind', 'people', 'title', 'excerpt', 'time', 'attachments'], columnWidths: {},
      activeRow: null, selectedRow: 'group:participant:2', inspectorPinned: true,
      conversationAnchor: null, scrollAnchor: null
    };
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify(initialState))}`);
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (new URL(request.url).pathname.endsWith('/groups')) {
        return Response.json({
          rows: [{ key: '1', label: 'Alice', count: 8, estimated_bytes: 800, latest_at: '2026-07-18T12:00:00Z' }],
          total_count: 1, cache_revision: 'cache-1', search_provenance: {}
        });
      }
      return Response.json(exploreResponse());
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });

    expect((await screen.findByRole('alert')).textContent).toContain('selected group is no longer available');
    expect(screen.queryByRole('complementary', { name: 'Reading pane: Alice' })).toBeNull();
    expect(state.current.selectedRow).toBe('group:participant:2');
    rendered.unmount();
    state.destroy();
  });


  it('keeps missing concrete and aggregate selections visible as truthful inspector states', async () => {
    const state = new ExploreState(window);
    state.commitNavigation({ selectedRow: 'message:missing' });
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (new URL(request.url).pathname.endsWith('/groups')) return Response.json({
        rows: [], total_count: 0, cache_revision: 'cache-1', search_provenance: {}
      });
      return Response.json(exploreResponse());
    });
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });

    expect((await screen.findByRole('alert')).textContent).toContain('selected entry is no longer available');
    expect(state.current.selectedRow).toBe('message:missing');

    state.commitNavigation({ selectedRow: 'group:domain:missing.example' });
    await waitFor(() => {
      expect(screen.getByRole('alert').textContent).toContain('selected group is no longer available');
    });
    expect(state.current.selectedRow).toBe('group:domain:missing.example');
    rendered.unmount();
    state.destroy();
  });


  it('preserves cache-unavailable truth while restoring aggregate details', async () => {
    const state = new ExploreState(window);
    state.commitNavigation({ selectedRow: 'group:domain:example.com' });
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (new URL(request.url).pathname.endsWith('/groups')) return Response.json({
        error: 'cache_unavailable',
        message: 'The analytical cache is absent.',
        readiness: 'absent',
        recovery_action: 'msgvault build-cache'
      }, { status: 503 });
      return Response.json(exploreResponse());
    });
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('The analytical cache is absent.');
    expect(alert.textContent).toContain('msgvault build-cache');
    expect(state.current.selectedRow).toBe('group:domain:example.com');
    rendered.unmount();
    state.destroy();
  });


  it('aborts superseded aggregate detail restoration and ignores a late stale response', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const pending: Array<{
      request: Request;
      resolve: (response: Response) => void;
    }> = [];
    const fetchFn = vi.fn<typeof fetch>((input) => {
      const request = input instanceof Request ? input : new Request(input);
      const meetingResponse = meetingFixtureResponse(new URL(request.url).pathname);
      if (meetingResponse) return Promise.resolve(meetingResponse);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/groups')) {
        return new Promise<Response>((resolve) => pending.push({ request, resolve }));
      }
      if (path.endsWith('/files')) {
        return Promise.resolve(Response.json({
          files: [], total_count: 0, cache_revision: 'cache-1', search_provenance: {}
        }));
      }
      return Promise.resolve(Response.json(exploreResponse()));
    });
    const state = new ExploreState(window);
    state.commitNavigation({ selectedRow: 'group:domain:first.example' });
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    await waitFor(() => expect(pending).toHaveLength(1));

    state.commitNavigation({ selectedRow: 'group:domain:second.example' });
    await waitFor(() => expect(pending).toHaveLength(2));
    expect(pending[0]!.request.signal.aborted).toBe(true);
    pending[1]!.resolve(Response.json({
      rows: [{ key: 'second.example', label: 'Second domain', count: 2 }],
      total_count: 1, cache_revision: 'cache-1', search_provenance: {}
    }));
    expect(await screen.findByRole('complementary', { name: 'Reading pane: Second domain' })).toBeDefined();

    pending[0]!.resolve(Response.json({
      rows: [{ key: 'first.example', label: 'Stale first domain', count: 9 }],
      total_count: 1, cache_revision: 'cache-1', search_provenance: {}
    }));
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(screen.queryByText('Stale first domain')).toBeNull();
    expect(state.current.selectedRow).toBe('group:domain:second.example');
    rendered.unmount();
    state.destroy();
  });


  it('rejects a cursor page whose committed cache revision changed', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const body = await request.clone().json();
      return Response.json(
        body.cursor
          ? exploreResponse({ rows: [entry(2)], total_count: 2, cache_revision: 'cache-2' })
          : exploreResponse({ rows: [entry(1)], total_count: 2, next_cursor: 'page-2' })
      );
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    const grid = await screen.findByRole('grid', { name: 'Messages results' }) as HTMLDivElement;
    await screen.findByText('Synthetic subject 1');

    grid.focus();
    await fireEvent.keyDown(grid, { key: 'End' });

    expect((await screen.findByRole('alert')).textContent).toMatch(/results changed/i);
    expect(screen.queryByText('Synthetic subject 2')).toBeNull();
    expect(fetchFn).toHaveBeenCalledTimes(2);
    rendered.unmount();
    state.destroy();
  });


  it('stops End cursor draining after a network error without automatic retry', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const body = await request.clone().json();
      if (body.cursor) throw new Error('Network disconnected.');
      return Response.json(exploreResponse({ rows: [entry(1)], total_count: 2, next_cursor: 'page-2' }));
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    const grid = await screen.findByRole('grid', { name: 'Messages results' });
    await screen.findByText('Synthetic subject 1');

    grid.focus();
    await fireEvent.keyDown(grid, { key: 'End' });

    expect((await screen.findByRole('alert')).textContent).toContain('Network disconnected.');
    expect(fetchFn).toHaveBeenCalledTimes(2);
    rendered.unmount();
    state.destroy();
  });


  it('preserves a deep durable key when automatic restoration fails mid-page', async () => {
    const deepState = {
      schemaVersion: 1, workspace: 'everything', query: '', searchMode: 'full_text', filters: [],
      groupingChain: [], presentation: 'table', sort: [{ field: 'occurred_at', direction: 'desc' }],
      columns: ['kind', 'people', 'title', 'excerpt', 'time', 'attachments'], columnWidths: {},
      activeRow: 'message:5000', selectedRow: null, inspectorPinned: true,
      conversationAnchor: null, scrollAnchor: { key: 'message:4990', offset: 3 }
    };
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify(deepState))}`);
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const body = await request.clone().json();
      if (body.cursor) throw new Error('Restoration network failed.');
      return Response.json(exploreResponse({ rows: [entry(1)], total_count: 5000, next_cursor: 'page-2' }));
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });

    expect(await screen.findByText('Error code: unknown')).toBeDefined();
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(state.current.activeRow).toBe('message:5000');
    expect(state.current.scrollAnchor).toEqual({ key: 'message:4990', offset: 3 });
    rendered.unmount();
    state.destroy();
  });


  it('retries a failed deep restoration without replacing its durable focus', async () => {
    const deepState = {
      schemaVersion: 1, workspace: 'everything', query: '', searchMode: 'full_text', filters: [],
      groupingChain: [], presentation: 'table', sort: [{ field: 'occurred_at', direction: 'desc' }],
      columns: ['kind', 'people', 'title', 'excerpt', 'time', 'attachments'], columnWidths: {},
      activeRow: 'message:1200', selectedRow: null, inspectorPinned: true,
      conversationAnchor: null, scrollAnchor: { key: 'message:1190', offset: 3 }
    };
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify(deepState))}`);
    let failedOnce = false;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const body = await request.clone().json();
      const offset = body.cursor ? Number(String(body.cursor).slice('page:'.length)) : 0;
      if (offset === 500 && !failedOnce) {
        failedOnce = true;
        throw new Error('Restoration network failed.');
      }
      return Response.json(exploreResponse({
        rows: Array.from({ length: 500 }, (_, index) => entry(offset + index + 1)),
        total_count: 1500,
        ...(offset + 500 < 1500 ? { next_cursor: `page:${offset + 500}` } : {})
      }));
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });

    expect(await screen.findByText('Error code: unknown')).toBeDefined();
    expect(state.current.activeRow).toBe('message:1200');
    expect(state.current.scrollAnchor).toEqual({ key: 'message:1190', offset: 3 });
    await fireEvent.click(screen.getByRole('button', { name: 'Try again' }));

    const grid = screen.getByRole('grid', { name: 'Messages results' }) as HTMLDivElement;
    await waitFor(() => expect(scrollBoxOf(grid).scrollTop).toBe(1189 * 36 + 3));
    // The restored scroll position windows row 1200 in, which the grid then names.
    emulateScrollLayout(grid);
    await waitFor(() => expect(grid.getAttribute('aria-activedescendant')).toBe('everything-row-message-3a-1200'));
    expect(state.current.activeRow).toBe('message:1200');
    expect(state.current.scrollAnchor).toEqual({ key: 'message:1190', offset: 3 });
    expect(fetchFn).toHaveBeenCalledTimes(5);
    rendered.unmount();
    state.destroy();
  });


  it('cancels an in-flight restoration when a newer committed navigation wins', async () => {
    const deepState = {
      schemaVersion: 1, workspace: 'everything', query: '', searchMode: 'full_text', filters: [],
      groupingChain: [], presentation: 'table', sort: [{ field: 'occurred_at', direction: 'desc' }],
      columns: ['kind', 'people', 'title', 'excerpt', 'time', 'attachments'], columnWidths: {},
      activeRow: 'message:1200', selectedRow: null, inspectorPinned: true,
      conversationAnchor: null, scrollAnchor: { key: 'message:1190', offset: 3 }
    };
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify(deepState))}`);
    let resolveSecond: ((response: Response) => void) | undefined;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const body = await request.clone().json();
      if (body.cursor) return new Promise<Response>((resolve) => { resolveSecond = resolve; });
      return Response.json(exploreResponse({ rows: [entry(1)], total_count: 1200, next_cursor: 'page:500' }));
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    await waitFor(() => expect(fetchFn).toHaveBeenCalledTimes(2));

    state.commitNavigation({ selectedRow: 'message:1' });
    expect(state.peekRestorationEpoch()).toBeUndefined();
    resolveSecond?.(Response.json(exploreResponse({ rows: [entry(2)], total_count: 1200 })));

    const grid = screen.getByRole('grid', { name: 'Messages results' });
    await waitFor(() => expect(grid.getAttribute('aria-activedescendant')).toBe('everything-row-message-3a-1'));
    expect(fetchFn).toHaveBeenCalledTimes(2);
    rendered.unmount();
    state.destroy();
  });


  it('stops End cursor draining at a page-level cache-unavailable response', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const body = await request.clone().json();
      if (body.cursor) return Response.json({
        error: 'cache_unavailable', message: 'Cache publication changed.', readiness: 'building',
        recovery_action: 'msgvault build-cache'
      }, { status: 503 });
      return Response.json(exploreResponse({ rows: [entry(1)], total_count: 2, next_cursor: 'page-2' }));
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    const grid = await screen.findByRole('grid', { name: 'Messages results' });
    await screen.findByText('Synthetic subject 1');

    grid.focus();
    await fireEvent.keyDown(grid, { key: 'End' });

    expect((await screen.findByRole('alert')).textContent).toContain('Cache publication changed.');
    expect(fetchFn).toHaveBeenCalledTimes(2);
    rendered.unmount();
    state.destroy();
  });


  it('stops End cursor draining after a repeated cursor without retrying forever', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      const body = await request.clone().json();
      return Response.json(body.cursor
        ? exploreResponse({ rows: [entry(2)], total_count: 3, next_cursor: 'page-2' })
        : exploreResponse({ rows: [entry(1)], total_count: 3, next_cursor: 'page-2' }));
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    const grid = await screen.findByRole('grid', { name: 'Messages results' });
    await screen.findByText('Synthetic subject 1');

    grid.focus();
    await fireEvent.keyDown(grid, { key: 'End' });

    expect((await screen.findByRole('alert')).textContent).toMatch(/cursor|progress/i);
    expect(requests).toHaveLength(2);
    rendered.unmount();
    state.destroy();
  });


  it('stops End when an advancing cursor page adds no new stable keys', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      const body = await request.clone().json();
      return Response.json(body.cursor
        ? exploreResponse({ rows: [entry(1)], total_count: 3, next_cursor: 'page-3' })
        : exploreResponse({ rows: [entry(1)], total_count: 3, next_cursor: 'page-2' }));
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    const grid = await screen.findByRole('grid', { name: 'Messages results' });
    await screen.findByText('Synthetic subject 1');

    grid.focus();
    await fireEvent.keyDown(grid, { key: 'End' });

    expect((await screen.findByRole('alert')).textContent).toMatch(/no row progress/i);
    expect(requests).toHaveLength(2);
    rendered.unmount();
    state.destroy();
  });


  it('clears the End pause notice once a later press reaches the true end', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    let explorePostCount = 0;
    const totalPages = 1 + END_BULK_PAGES + 2;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url).pathname;
      if (path !== '/api/v1/explore') return Response.json(exploreResponse());
      explorePostCount += 1;
      const page = explorePostCount;
      return Response.json(exploreResponse({
        rows: [entry(page)], total_count: 10_000,
        ...(page < totalPages ? { next_cursor: `cursor-${page}` } : {})
      }));
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    const grid = await screen.findByRole('grid', { name: 'Messages results' });
    await screen.findByText('Synthetic subject 1');

    grid.focus();
    await fireEvent.keyDown(grid, { key: 'End' });
    await waitFor(() => expect(explorePostCount).toBe(1 + END_BULK_PAGES));
    expect(await screen.findByText(/press End again to continue/)).toBeDefined();

    await fireEvent.keyDown(grid, { key: 'End' });
    await waitFor(() => expect(explorePostCount).toBe(totalPages));
    await waitFor(() => expect(
      screen.getByRole('status', { name: 'Sort status' }).textContent
    ).toBe(''));
    rendered.unmount();
    state.destroy();
  });


  it('does not restore a predicate-A key into local predicate B but Back restores A', async () => {
    const initialState = {
      schemaVersion: 1, workspace: 'everything', query: 'alpha', searchMode: 'full_text', filters: [],
      groupingChain: [], presentation: 'table', sort: [{ field: 'occurred_at', direction: 'desc' }],
      columns: ['kind', 'people', 'title', 'excerpt', 'time', 'attachments'], columnWidths: {},
      activeRow: 'message:1200', selectedRow: null, inspectorPinned: true,
      conversationAnchor: null, scrollAnchor: { key: 'message:1190', offset: 5 }
    };
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify(initialState))}`);
    const alphaRequests: Request[] = [];
    const betaRequests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const body = await request.clone().json();
      const target = body.query === 'beta' ? betaRequests : alphaRequests;
      target.push(request);
      const offset = body.cursor ? Number(String(body.cursor).slice('page:'.length)) : 0;
      const rows = Array.from({ length: 500 }, (_, index) => body.query === 'beta'
        ? { ...entry(offset + index + 1), key: `beta:${offset + index + 1}` }
        : entry(offset + index + 1));
      return Response.json(exploreResponse({
        rows,
        total_count: 1500,
        search_provenance: { lexical_index_revision: `fts-${body.query}` },
        ...(offset + 500 < 1500 ? { next_cursor: `page:${offset + 500}` } : {})
      }));
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    await waitFor(() => expect(alphaRequests).toHaveLength(3));
    expect(state.current.activeRow).toBe('message:1200');

    const search = screen.getByRole('searchbox', { name: 'Search messages' });
    await fireEvent.input(search, { target: { value: 'beta' } });
    await waitFor(() => expect(betaRequests.length).toBeGreaterThan(0));
    await new Promise((resolve) => setTimeout(resolve, 20));

    expect(betaRequests).toHaveLength(1);
    expect(state.current.activeRow).not.toBe('message:1200');
    expect(state.current.scrollAnchor).toBeNull();
    await fireEvent.click(screen.getByRole('button', { name: /^Search$/ }));

    window.history.back();
    await new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));
    await waitFor(() => expect(alphaRequests).toHaveLength(6));
    expect(state.current.activeRow).toBe('message:1200');
    expect(state.current.scrollAnchor).toEqual({ key: 'message:1190', offset: 5 });
    rendered.unmount();
    state.destroy();
  });


  it('joins an in-flight cursor request before End continues draining', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const requests: Request[] = [];
    let resolveSecond: ((response: Response) => void) | undefined;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      const body = await request.clone().json();
      if (!body.cursor) return Response.json(exploreResponse({ rows: [entry(1)], total_count: 3, next_cursor: 'page-2' }));
      if (body.cursor === 'page-2') return new Promise<Response>((resolve) => { resolveSecond = resolve; });
      return Response.json(exploreResponse({ rows: [entry(3)], total_count: 3 }));
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    const grid = await screen.findByRole('grid', { name: 'Messages results' }) as HTMLDivElement;
    await screen.findByText('Synthetic subject 1');
    await fireEvent.scroll(scrollBoxOf(grid));
    await waitFor(() => expect(requests).toHaveLength(2));
    await waitFor(() => expect(resolveSecond).toBeTypeOf('function'));

    grid.focus();
    const end = fireEvent.keyDown(grid, { key: 'End' });
    resolveSecond?.(Response.json(exploreResponse({ rows: [entry(2)], total_count: 3, next_cursor: 'page-3' })));
    await end;

    await screen.findByText('Synthetic subject 3');
    expect(requests).toHaveLength(3);
    rendered.unmount();
    state.destroy();
  });


  it('accepts search provenance with canonical field order across cursor pages', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const body = await request.clone().json();
      return Response.json(body.cursor
        ? exploreResponse({ rows: [entry(2)], total_count: 2, search_provenance: { vector_generation: 4, lexical_index_revision: 'fts-1' } })
        : exploreResponse({ rows: [entry(1)], total_count: 2, next_cursor: 'page-2', search_provenance: { lexical_index_revision: 'fts-1', vector_generation: 4 } }));
    });
    const state = new ExploreState(window);
    state.replaceTransient({ query: 'alpha', searchMode: 'hybrid' });
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    const grid = await screen.findByRole('grid', { name: 'Messages results' });
    await screen.findByText('Synthetic subject 1');
    await fireEvent.scroll(scrollBoxOf(grid));

    await screen.findByText('Synthetic subject 2');
    expect(screen.queryByRole('alert')).toBeNull();
    rendered.unmount();
    state.destroy();
  });


  it('renders grouped cache failure as a named retry panel instead of empty groups', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    let calls = 0;
    const fetchFn = vi.fn<typeof fetch>(async () => {
      calls += 1;
      if (calls === 1) return Response.json({
        error: 'cache_unavailable', message: 'Cache missing.', readiness: 'absent',
        recovery_action: 'msgvault build-cache'
      }, { status: 503 });
      return Response.json({ rows: [], total_count: 0, cache_revision: 'cache-1', search_provenance: {} });
    });
    const state = new ExploreState(window);
    state.replaceTransient({ groupingChain: ['source'] });
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });

    expect((await screen.findByRole('alert')).textContent).toContain('Cache missing.');
    expect(screen.queryByText('No groups match this view.')).toBeNull();
    await fireEvent.click(screen.getByRole('button', { name: 'Retry cache check' }));
    await waitFor(() => expect(calls).toBe(2));
    rendered.unmount();
    state.destroy();
  });


  it('clears stale group rows while a changed grouping request is loading', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    let resolveNext: ((response: Response) => void) | undefined;
    let calls = 0;
    const fetchFn = vi.fn<typeof fetch>(async () => {
      calls += 1;
      if (calls === 1) return Response.json({
        rows: [{ key: '7', label: 'Old source group', count: 2, estimated_bytes: 42, latest_at: '2026-07-18T12:00:00Z' }],
        total_count: 1, cache_revision: 'cache-1', search_provenance: {}
      });
      return new Promise<Response>((resolve) => { resolveNext = resolve; });
    });
    const state = new ExploreState(window);
    state.replaceTransient({ groupingChain: ['source'] });
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    await screen.findByText('Old source group');

    state.commitNavigation({ groupingChain: ['month'] });
    await waitFor(() => expect(calls).toBe(2));

    expect(screen.queryByText('Old source group')).toBeNull();
    expect(screen.getByText('Loading grouped results…')).toBeDefined();
    resolveNext?.(Response.json({ rows: [], total_count: 0, cache_revision: 'cache-1', search_provenance: {} }));
    rendered.unmount();
    state.destroy();
  });


  it('restores the durable grouped active key and scroll anchor after drill Back', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const groupRows = Array.from({ length: 30 }, (_, index) => ({
      key: String(index + 1), label: `Source ${index + 1}`, count: index + 1,
      estimated_bytes: 42, latest_at: '2026-07-18T12:00:00Z'
    }));
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      return new URL(request.url).pathname.endsWith('/groups')
        ? Response.json({ rows: groupRows, total_count: 30, cache_revision: 'cache-1', search_provenance: {} })
        : Response.json(exploreResponse());
    });
    const state = new ExploreState(window);
    state.commitNavigation({ groupingChain: ['source'] });
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    const grid = await screen.findByRole('grid', { name: 'Messages grouped by source' }) as HTMLDivElement;
    await screen.findByText('Source 2');
    Object.defineProperty(grid, 'scrollTop', { configurable: true, value: 36, writable: true });
    await fireEvent.scroll(grid);
    await waitFor(() => expect(state.current).toMatchObject({
      activeRow: 'group:source:2', scrollAnchor: { key: 'group:source:2', offset: 0 }
    }));
    await fireEvent.click(screen.getByRole('button', { name: 'Show items in Source 2' }));

    window.history.back();
    await new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));
    const restored = await screen.findByRole('grid', { name: 'Messages grouped by source' });
    await waitFor(() => expect(restored.getAttribute('aria-activedescendant')).toBe('everything-group-3Asource-3A2'));
    expect(state.current.activeRow).toBe('group:source:2');
    expect(state.current.scrollAnchor).toEqual({ key: 'group:source:2', offset: 0 });
    rendered.unmount();
    state.destroy();
  });


  it('restores an inspected drilled group across Back and Forward after grouped rows are cleared', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const detailRequests: unknown[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url).pathname;
      if (path === '/api/v1/sources/status') return Response.json({ sources: [] });
      if (!path.endsWith('/groups')) return Response.json(exploreResponse());
      const body = await request.clone().json() as { filters?: Array<{ dimension: string; values: string[] }> };
      if (body.filters?.some((filter) => filter.dimension === 'source' && filter.values.includes('7'))) detailRequests.push(body);
      return Response.json({
        rows: [{
          key: '7',
          label: 'alpha.example',
          count: 12,
          estimated_bytes: 42,
          latest_at: '2026-07-18T12:00:00Z'
        }],
        total_count: 1,
        cache_revision: 'cache-1',
        search_provenance: {}
      });
    });
    const state = new ExploreState(window);
    state.commitNavigation({ groupingChain: ['source'] });
    const client = createAPIClient(fetchFn);
    const rendered = render(AppShell, { client, state });
    await screen.findByRole('button', { name: 'Show items in alpha.example' });

    await fireEvent.click(screen.getByRole('button', { name: 'Show items in alpha.example' }));
    expect(await screen.findByRole('complementary', { name: 'Reading pane: alpha.example' })).toBeDefined();
    expect(detailRequests.length).toBeGreaterThan(0);
    expect(screen.queryByRole('grid', { name: 'Messages grouped by source' })).toBeNull();
    expect(state.current.selectedRow).toBe('group:source:7');

    window.history.back();
    await new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));
    expect(await screen.findByRole('grid', { name: 'Messages grouped by source' })).toBeDefined();
    expect(state.current.selectedRow).toBeNull();

    const previousDetailRequests = detailRequests.length;
    window.history.forward();
    await new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));
    await waitFor(() => expect(detailRequests.length).toBeGreaterThan(previousDetailRequests));
    expect(await screen.findByRole('complementary', { name: 'Reading pane: alpha.example' })).toBeDefined();
    expect(state.current.selectedRow).toBe('group:source:7');
    rendered.unmount();
    state.destroy();
  });


  it('reapplies a retained group anchor across same-count result generations', async () => {
    const initialState = {
      schemaVersion: 1, workspace: 'everything', query: '', searchMode: 'full_text', filters: [],
      groupingChain: ['source'], presentation: 'table', sort: [{ field: 'occurred_at', direction: 'desc' }],
      columns: ['kind', 'people', 'title', 'excerpt', 'time', 'attachments'], columnWidths: {},
      activeRow: 'group:source:20', selectedRow: null, inspectorPinned: true,
      conversationAnchor: null, scrollAnchor: { key: 'group:source:15', offset: 4 }
    };
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify(initialState))}`);
    let generation = 0;
    const fetchFn = vi.fn<typeof fetch>(async () => {
      generation += 1;
      return Response.json({
        rows: Array.from({ length: 30 }, (_, index) => ({
          key: String(index + 1), label: `Generation ${generation} Source ${index + 1}`,
          count: index + 1, estimated_bytes: 42, latest_at: '2026-07-18T12:00:00Z'
        })),
        total_count: 30, cache_revision: 'cache-1', search_provenance: {}
      });
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    const grid = await screen.findByRole('grid', { name: 'Messages grouped by source' }) as HTMLDivElement;
    await screen.findByText('Generation 1 Source 20');
    await waitFor(() => expect(grid.scrollTop).toBe(14 * 36 + 4));
    expect(grid.getAttribute('aria-activedescendant')).toBe('everything-group-3Asource-3A20');

    grid.scrollTop = 0;
    state.replaceTransient({ filters: [{ dimension: 'source', values: ['20'] }] });
    await screen.findByText('Generation 2 Source 20');

    await waitFor(() => expect(grid.scrollTop).toBe(14 * 36 + 4));
    expect(grid.getAttribute('aria-activedescendant')).toBe('everything-group-3Asource-3A20');
    expect(state.current.activeRow).toBe('group:source:20');
    expect(state.current.scrollAnchor).toEqual({ key: 'group:source:15', offset: 4 });
    rendered.unmount();
    state.destroy();
  });


  it('retries grouped deep restoration with exact focus and scroll state', async () => {
    const initialState = {
      schemaVersion: 1, workspace: 'everything', query: '', searchMode: 'full_text', filters: [],
      groupingChain: ['source'], presentation: 'table', sort: [{ field: 'occurred_at', direction: 'desc' }],
      columns: ['kind', 'people', 'title', 'excerpt', 'time', 'attachments'], columnWidths: {},
      activeRow: 'group:source:1200', selectedRow: null, inspectorPinned: true,
      conversationAnchor: null, scrollAnchor: { key: 'group:source:1190', offset: 3 }
    };
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify(initialState))}`);
    let failedOnce = false;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const body = await request.clone().json();
      const offset = body.cursor ? Number(String(body.cursor).slice('page:'.length)) : 0;
      if (offset === 500 && !failedOnce) {
        failedOnce = true;
        throw new Error('Grouped restoration interrupted.');
      }
      return Response.json({
        rows: Array.from({ length: 500 }, (_, index) => ({
          key: String(offset + index + 1), label: `Source ${offset + index + 1}`,
          count: offset + index + 1, estimated_bytes: 42, latest_at: '2026-07-18T12:00:00Z'
        })),
        total_count: 1500,
        cache_revision: 'cache-1',
        search_provenance: {},
        ...(offset + 500 < 1500 ? { next_cursor: `page:${offset + 500}` } : {})
      });
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });

    expect(await screen.findByText('Error code: unknown')).toBeDefined();
    expect(state.current.activeRow).toBe('group:source:1200');
    expect(state.current.scrollAnchor).toEqual({ key: 'group:source:1190', offset: 3 });
    await fireEvent.click(screen.getByRole('button', { name: 'Try again' }));

    const grid = screen.getByRole('grid', { name: 'Messages grouped by source' }) as HTMLDivElement;
    await waitFor(() => expect(grid.getAttribute('aria-activedescendant')).toBe('everything-group-3Asource-3A1200'));
    await waitFor(() => expect(grid.scrollTop).toBe(1189 * 36 + 3));
    expect(state.current.activeRow).toBe('group:source:1200');
    expect(state.current.scrollAnchor).toEqual({ key: 'group:source:1190', offset: 3 });
    expect(fetchFn).toHaveBeenCalledTimes(5);
    rendered.unmount();
    state.destroy();
  });

  it.each([
    ['participant', '42', '42', [{ dimension: 'participant', values: ['42'] }]],
    ['month', '2026-07', 'Jul 2026', [
      { dimension: 'after', values: ['2026-07-01T00:00:00-04:00'] },
      { dimension: 'before', values: ['2026-08-01T00:00:00-04:00'] },
    ]],
  ] as const)('drills %s groups into a changed URL predicate', async (dimension, key, name, expectedFilters) => {
    if (dimension === 'month') vi.stubEnv('TZ', 'America/New_York');
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (new URL(request.url).pathname.endsWith('/groups')) return Response.json({
        rows: [{ key, label: key, count: 2, estimated_bytes: 42, latest_at: '2026-07-18T12:00:00Z' }],
        total_count: 1, cache_revision: 'cache-1', search_provenance: {}
      });
      return Response.json(exploreResponse());
    });
    const state = new ExploreState(window);
    state.replaceTransient({
      groupingChain: [dimension],
      activeRow: `group:${dimension}:${key}`,
      scrollAnchor: { key: `group:${dimension}:${key}`, offset: 4 }
    });
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    try {
      await fireEvent.click(await screen.findByRole('button', { name: `Show items in ${name}` }));

      expect(state.current.filters).toEqual(expectedFilters);
      expect(parseExploreURLState(window.location.search).filters).toEqual(expectedFilters);
      expect(state.current.groupingChain).toEqual([]);
      expect(state.current.scrollAnchor).toBeNull();
    } finally {
      rendered.unmount();
      state.destroy();
      vi.unstubAllEnvs();
    }
  });


  it('removes all-matching promotion while a newer predicate generation is loading', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    let resolveNext: ((response: Response) => void) | undefined;
    let calls = 0;
    const fetchFn = vi.fn<typeof fetch>(async () => {
      calls += 1;
      if (calls === 1) {
        return Response.json(exploreResponse({ rows: [entry(1), entry(2)], total_count: 2 }));
      }
      return new Promise<Response>((resolve) => { resolveNext = resolve; });
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    const grid = await screen.findByRole('grid', { name: 'Messages results' });
    await screen.findByText('Synthetic subject 2');
    grid.focus();
    await fireEvent.keyDown(grid, { key: 'A' });
    expect(screen.getByRole('button', { name: 'Select all 2 matching' })).toBeDefined();

    state.commitSearch('new predicate', 'full_text');
    await waitFor(() => expect(calls).toBe(2));
    expect(screen.queryByRole('button', { name: 'Select all 2 matching' })).toBeNull();

    resolveNext?.(Response.json(exploreResponse({
      rows: [entry(3)],
      total_count: 1,
      search_provenance: { lexical_index_revision: 'fts-2' }
    })));
    rendered.unmount();
    state.destroy();
  });


  it('opens, resizes, and closes the bottom reading pane with size persistence and focus restoration', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    window.localStorage.removeItem('msgvault.reading-pane.size');
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json(exploreResponse({
      rows: [entry(1), entry(2)], total_count: 2
    })));
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    const grid = await screen.findByRole('grid', { name: 'Messages results' });
    await screen.findByText('Synthetic subject 1');
    grid.focus();

    await fireEvent.keyDown(grid, { key: 'Enter' });
    expect(await screen.findByRole('complementary', { name: 'Reading pane: Synthetic subject 1' })).toBeDefined();
    expect(state.current.selectedRow).toBe('message:1');
    // A bottom split, never a modal drawer over the results.
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(document.querySelector('.kit-detail-drawer-overlay')).toBeNull();

    // Keyboard resize on the split handle persists the size locally (not in the URL).
    await fireEvent.keyDown(screen.getByRole('separator', { name: 'Resize reading pane' }), { key: 'ArrowUp' });
    const persisted = window.localStorage.getItem('msgvault.reading-pane.size');
    expect(persisted).not.toBeNull();
    expect(parseExploreURLState(window.location.search)).not.toHaveProperty('inspectorWidth');
    await fireEvent.click(screen.getByRole('button', { name: 'Close reading pane' }));

    await waitFor(() => expect(document.activeElement).toBe(grid));
    expect(state.current.selectedRow).toBeNull();
    window.history.back();
    await new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));
    expect(await screen.findByRole('complementary', { name: 'Reading pane: Synthetic subject 1' })).toBeDefined();
    expect(window.localStorage.getItem('msgvault.reading-pane.size')).toBe(persisted);
    window.localStorage.removeItem('msgvault.reading-pane.size');
    rendered.unmount();
    state.destroy();
  });


  it('carries the in-thread anchor in the URL by replacement so Back/Forward restore the same message', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const row = { ...entry(1), anchor_message_id: 1, conversation_id: 7 };
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url).pathname;
      if (path.startsWith('/api/v1/conversations/')) {
        const anchor = Number(new URL(request.url).searchParams.get('anchor'));
        return Response.json({
        id: 7,
        anchor_id: anchor,
        messages: [1, 2].map((id) => ({
          id, conversation_id: 7, subject: `${row.title} ${id}`, message_type: 'email',
          from: 'alice@example.com', to: ['bob@example.com'], sent_at: row.occurred_at,
          snippet: row.preview, labels: [], has_attachments: false, size_bytes: 10,
          body: `Archived body ${id}`, body_html: `<p>Archived body ${id}</p>`, attachments: []
        })),
        has_before: false, has_after: false, total: 2
      });
      }
      return Response.json(exploreResponse({ rows: [row], total_count: 1 }));
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    const grid = await screen.findByRole('grid', { name: 'Messages results' });
    await screen.findByText(row.title);
    grid.focus();
    const priorSearch = window.location.search;
    await fireEvent.keyDown(grid, { key: 'Enter' });

    // The thread renders directly in the reading pane: the anchor message is
    // expanded, its sibling collapsed.
    const reading = await screen.findByRole('complementary', { name: `Reading pane: ${row.title}` });
    expect(await within(reading).findByRole('button', { name: 'Collapse message 1 from alice@example.com' })).toBeDefined();

    // Expanding another message moves the in-thread anchor. The anchor is
    // committed by replacement onto the pane's own history entry, so a
    // single Back closes the pane and restores the pre-open URL exactly.
    await fireEvent.click(within(reading).getByRole('button', { expanded: false, name: /^alice@example\.com/ }));
    await waitFor(() => expect(state.current.conversationAnchor).toBe('2'));
    expect(within(reading).getByRole('button', { name: 'Collapse message 2 from alice@example.com' })).toBeDefined();

    window.history.back();
    await new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));
    await waitFor(() => expect(state.current.selectedRow).toBeNull());
    expect(state.current.conversationAnchor).toBeNull();
    expect(window.location.search).toBe(priorSearch);
    await waitFor(() => expect(document.activeElement).toBe(grid));

    // Forward restores the pane at the exact in-thread message it left off.
    window.history.forward();
    await new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));
    await waitFor(() => expect(state.current.conversationAnchor).toBe('2'));
    const restored = await screen.findByRole('complementary', { name: `Reading pane: ${row.title}` });
    expect(await within(restored).findByRole('button', { name: 'Collapse message 2 from alice@example.com' })).toBeDefined();

    await fireEvent.keyDown(restored, { key: 'Escape' });
    await waitFor(() => expect(state.current.selectedRow).toBeNull());
    await waitFor(() => expect(document.activeElement).toBe(grid));
    rendered.unmount();
    state.destroy();
  });


  it('suspends application shortcuts inside editable reading-pane content and keeps reader navigation live outside it', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json(exploreResponse({
      rows: [entry(1), entry(2)], total_count: 2
    })));
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });
    const grid = await screen.findByRole('grid', { name: 'Messages results' });
    await screen.findByText('Synthetic subject 2');
    grid.focus();
    await fireEvent.keyDown(grid, { key: 'Enter' });
    const reading = await screen.findByRole('complementary', { name: 'Reading pane: Synthetic subject 1' });

    // Editable content inside the pane suspends application shortcuts.
    const editor = document.createElement('textarea');
    reading.append(editor);
    editor.focus();
    await waitFor(() => expect(appShortcuts.activeScope()).toBe('everything-editable'));
    const modified = new KeyboardEvent('keydown', {
      key: 'k', ctrlKey: true, bubbles: true, cancelable: true
    });
    editor.dispatchEvent(modified);
    expect(modified.defaultPrevented).toBe(false);
    editor.remove();
    await waitFor(() => expect(appShortcuts.activeScope()).toBe('root'));

    // Outside editable content, reader navigation stays live: 'l' advances
    // the open item without the grid holding focus.
    await fireEvent.keyDown(reading, { key: 'l' });
    await waitFor(() => expect(state.current.selectedRow).toBe('message:2'));
    expect(screen.getByRole('complementary', { name: 'Reading pane: Synthetic subject 2' })).toBeDefined();

    await fireEvent.keyDown(reading, { key: 'Escape' });
    await waitFor(() => expect(state.current.selectedRow).toBeNull());
    expect(appShortcuts.activeScope()).toBe('root');
    rendered.unmount();
    state.destroy();
  });

  it('advances the main load, inspector detail, and coverage effects exactly once each for a single filter commit', async () => {
    const initialState = {
      schemaVersion: 1, workspace: 'everything', query: '', searchMode: 'hybrid', filters: [],
      groupingChain: [], presentation: 'table', sort: [{ field: 'occurred_at', direction: 'desc' }],
      columns: ['kind', 'people', 'title', 'excerpt', 'time', 'attachments'], columnWidths: {},
      activeRow: null, selectedRow: 'group:source:7', inspectorPinned: true,
      conversationAnchor: null, scrollAnchor: null
    };
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify(initialState))}`);
    const counts = { explore: 0, groups: 0, coverage: 0 };
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/explore/groups')) {
        counts.groups += 1;
        return Response.json({
          rows: [sourceGroup],
          total_count: 1, cache_revision: 'cache-1', search_provenance: {}
        });
      }
      if (path.endsWith('/search/coverage')) {
        counts.coverage += 1;
        return Response.json({
          status: 'ready', eligible_count: 10, embedded_count: 10, percentage: 100,
          cache_revision: 'cache-1', actions: []
        });
      }
      counts.explore += 1;
      return Response.json(exploreResponse({ rows: [entry(1)], total_count: 1 }));
    });
    const state = new ExploreState(window);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });

    await screen.findByText('Synthetic subject 1');
    await screen.findByText('Example source');
    await waitFor(() => expect(counts).toEqual({ explore: 1, groups: 1, coverage: 1 }));

    state.commitNavigation({ filters: [{ dimension: 'source', values: ['99'] }] });
    await waitFor(() => expect(counts.explore).toBe(2));
    await waitFor(() => expect(counts).toEqual({ explore: 2, groups: 2, coverage: 2 }));
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(counts).toEqual({ explore: 2, groups: 2, coverage: 2 });

    rendered.unmount();
    state.destroy();
  });

  it.each(['semantic', 'hybrid'] as const)('discloses active-only scope for %s entry and group results', async (searchMode) => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/search/coverage')) return Response.json({
        status: 'ready', eligible_count: 2, embedded_count: 2, percentage: 100,
        vector_generation: 7, cache_revision: 'cache-1', actions: []
      });
      if (path.endsWith('/explore/groups')) return Response.json({
        rows: [{ key: '7', label: 'Example source', count: 2, estimated_bytes: 42, latest_at: '2026-07-18T12:00:00Z' }],
        total_count: 1, cache_revision: 'cache-1',
        search_provenance: { vector_generation: 7 },
        search_deletion_scope: 'active'
      });
      return Response.json(exploreResponse({
        rows: [entry(1)], total_count: 1,
        search_provenance: { vector_generation: 7 },
        candidate_snapshot_id: 'snapshot-1',
        search_deletion_scope: 'active'
      }));
    });
    const state = new ExploreState(window);
    state.replaceSearchDraft('alpha', searchMode);
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });

    await screen.findByText('Synthetic subject 1');
    expect(await screen.findByText('Semantic search covers active messages only.')).toBeDefined();

    state.commitNavigation({ groupingChain: ['source'] });
    await screen.findByText('Example source');
    expect(screen.getByText('Semantic search covers active messages only.')).toBeDefined();
    rendered.unmount();
    state.destroy();
  });

  it('shows no deletion-scope notice when a lexical response declares none', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/match-counts')) return Response.json({
        counts: [], cache_revision: 'cache-1',
        lexical_index_revision: 'fts-1', canonical_query_hash: 'query-1'
      });
      return Response.json(exploreResponse({
        rows: [entry(1)], total_count: 1,
        search_provenance: { lexical_index_revision: 'fts-1' }
      }));
    });
    const state = new ExploreState(window);
    state.replaceSearchDraft('alpha', 'full_text');
    const rendered = render(AppShell, { client: createAPIClient(fetchFn), state });

    await screen.findByText('Synthetic subject 1');
    expect(screen.queryByText(/active messages only/)).toBeNull();
    rendered.unmount();
    state.destroy();
  });
});

function selectionStatus(): HTMLElement {
  return screen.getByRole('status', { name: 'Selection status' });
}

it('checks local availability once and opens Settings from the full-text results hint', async () => {
  window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything', searchMode: 'full_text' }))}`);
  const methods: string[] = [];
  const fetchFn: typeof fetch = async input => {
    const request = input as Request;
    if (new URL(request.url).pathname === '/api/v1/embeddings/local') {
      methods.push(request.method);
      return Response.json({ host: 'archive.example.test', enabled: false, provider: 'configured', phase: 'idle', download_bytes: 290000000, done_bytes: 0, total_bytes: 0 });
    }
    return Response.json(exploreResponse());
  };
  const client = createAPIClient(fetchFn, fetchFn);
  const state = new ExploreState(window);
  const view = render(AppShell, { client, state });
  await waitFor(() => expect(methods).toEqual(['GET']));
  expect(screen.queryByRole('button', { name: 'Turn on' })).toBeNull();
  state.replaceSearchDraft('orchard', 'full_text');
  await screen.findByRole('button', { name: 'Turn on' });
  state.replaceSearchDraft('pear', 'full_text');
  // The hint steps aside while the new query loads.
  await waitFor(() => expect(screen.queryByRole('button', { name: 'Turn on' })).toBeNull());
  await screen.findByRole('button', { name: 'Turn on' });
  expect(methods).toEqual(['GET']);
  await fireEvent.click(screen.getByRole('button', { name: 'Turn on' }));
  await waitFor(() => expect(state.current.workspace).toBe('settings'));
  expect(state.current.settingsCategory).toBe('overview');
  expect(screen.queryByText(/Search by meaning is off/)).toBeNull();
  expect(methods.filter(method => method !== 'GET')).toEqual([]);
  view.unmount();
  state.destroy();
});

it.each([
  { view: 'table', code: 'index_stale', detail: 'embedding scope account missing; fix [vector.embed.scope] accounts and restart the daemon', message: 'Check the embedding account scope in Settings and restart.', patch: {}, path: '/api/v1/explore' },
  { view: 'table', code: 'vector_initializing', detail: 'Terminal instructions', message: 'Search by meaning is starting. Try again in a moment.', patch: {}, path: '/api/v1/explore' },
  { view: 'table', code: 'index_stale', detail: 'if this is a one-off account-scoped generation, set matching [vector.embed.scope] accounts and restart the daemon; otherwise run `msgvault embeddings build --full-rebuild` to rebuild', message: 'Check the embedding account scope in Settings and restart, or rebuild the search index.', patch: {}, path: '/api/v1/explore' },
  { view: 'grouped results', code: 'vector_init_failed', detail: 'Terminal instructions', message: "Search by meaning couldn't start.", patch: { groupingChain: ['source'] as Array<'source'> }, path: '/api/v1/explore/groups' },
  { view: 'timeline', code: 'vector_initializing', detail: 'Terminal instructions', message: 'Search by meaning is starting. Try again in a moment.', patch: { presentation: 'timeline' as const }, path: '/api/v1/explore' },
])('offers settings for $code in $view: $message', async ({ code, detail, message, patch, path }) => {
  window.history.replaceState(null, '', '/');
  let requests = 0;
  const client = createAPIClient(async input => {
    if (new URL((input as Request).url).pathname === path) {
      requests += 1;
      if (requests === 1) return Response.json({ error: code, message: detail }, { status: 503 });
    }
    return Response.json(exploreResponse());
  });
  const state = new ExploreState(window);
  state.replaceTransient({ query: 'example', searchMode: 'semantic', ...patch });
  const view = render(AppShell, { client, state });
  try {
    await screen.findByText(message);
    expect(screen.getByRole('button', { name: 'Try again' })).toBeDefined();
    await fireEvent.click(screen.getByRole('button', { name: 'Open Settings' }));
    await waitFor(() => expect(state.current).toMatchObject({ workspace: 'settings', settingsCategory: 'overview' }));
    state.commitNavigation({ workspace: 'everything' });
    await waitFor(() => expect(requests).toBe(2));
    await waitFor(() => expect(screen.queryByText(message)).toBeNull());
    expect(state.current.searchMode).toBe('semantic');
  } finally { view.unmount(); state.destroy(); }
});

it.each([
  { view: 'table', path: '/api/v1/explore', patch: {}, label: 'First message' },
  { view: 'grouped results', path: '/api/v1/explore/groups', patch: { groupingChain: ['source'] as Array<'source'> }, label: 'Example source' },
])('searches by words once search by meaning is off: $view', async ({ path, patch, label }) => {
  searchModePreference.set('hybrid');
  window.history.replaceState(null, '', '/');
  const modes: string[] = [];
  const row = 'groupingChain' in patch ? { key: '1', label, count: 1, estimated_bytes: 0, latest_at: '2026-07-18T12:00:00Z' } : { key: 'message:1', kind: 'email', title: label, occurred_at: '2026-07-18T12:00:00Z', first_at: '2026-07-18T12:00:00Z', message_type: 'email', conversation_type: 'email', source_id: 1, source_type: 'gmail', source_identifier: 'owner@example.com', participant_labels: [], participant_ids: [], attachment_count: 0, attachment_size: 0, message_count: 1, deleted_from_source: false, conversation_id: 1, anchor_message_id: 1, match: {} };
  const client = createAPIClient(async input => {
    const request = input as Request;
    if (new URL(request.url).pathname !== path) return Response.json(exploreResponse());
    const body = await request.clone().json();
    modes.push(body.search_mode);
    if (body.search_mode !== 'full_text') return Response.json({ error: 'vector_not_enabled', message: 'Search is off' }, { status: 503 });
    return Response.json(exploreResponse({ rows: [row], total_count: 1 }));
  }, async () => Response.json({ host: 'archive.example.test', enabled: false, provider: 'builtin', phase: 'idle', download_bytes: 0, done_bytes: 0, total_bytes: 0 }));
  const state = new ExploreState(window);
  state.replaceTransient({ query: 'orchard', searchMode: 'hybrid', ...patch });
  const view = render(AppShell, { client, state });
  try {
    await screen.findByText(label);
    await screen.findByRole('button', { name: 'Turn on' });
    expect(modes).toEqual(['hybrid', 'full_text']);
    expect(state.current.searchMode).toBe('full_text');
    expect(screen.queryByText('Search by meaning is off.')).toBeNull();
    expect(searchModePreference.value).toBe('hybrid');
  } finally {
    view.unmount();
    state.destroy();
    searchModePreference.set(undefined);
  }
});

it.each([
  { view: 'table', path: '/api/v1/explore', groupingChain: [] as Array<'source'>, label: 'First message' },
  { view: 'grouped', path: '/api/v1/explore/groups', groupingChain: ['source'] as Array<'source'>, label: 'Example source' },
])('offers settings after a stale index on a later $view page', async ({ path, groupingChain, label }) => {
  window.history.replaceState(null, '', '/');
  let pageRequests = 0;
  const client = createAPIClient(async input => {
    const request = input as Request;
    if (new URL(request.url).pathname !== path) return Response.json(exploreResponse());
    const body = await request.clone().json();
    if (body.cursor && ++pageRequests === 1) return Response.json({ error: 'index_stale', message: 'if this is a one-off account-scoped generation, set matching [vector.embed.scope] accounts and restart the daemon; otherwise run `msgvault embeddings build --full-rebuild` to rebuild' }, { status: 503 });
    const row = groupingChain.length ? { key: '1', label, count: 1, estimated_bytes: 0, latest_at: '2026-07-18T12:00:00Z' } : { key: 'message:1', kind: 'email', title: label, occurred_at: '2026-07-18T12:00:00Z', first_at: '2026-07-18T12:00:00Z', message_type: 'email', conversation_type: 'email', source_id: 1, source_type: 'gmail', source_identifier: 'owner@example.com', participant_labels: [], participant_ids: [], attachment_count: 0, attachment_size: 0, message_count: 1, deleted_from_source: false, conversation_id: 1, anchor_message_id: 1, match: {} };
    return Response.json(exploreResponse({ rows: [body.cursor ? { ...row, key: '2', label: 'Second source', title: 'Second message' } : row], total_count: 2, next_cursor: body.cursor ? undefined : 'page-2' }));
  });
  const state = new ExploreState(window);
  state.replaceTransient({ query: 'example', searchMode: 'semantic', groupingChain });
  const view = render(AppShell, { client, state });
  try {
    await screen.findByText(label);
    const grid = screen.getByRole('grid', { name: groupingChain.length ? 'Messages grouped by source' : 'Messages results' });
    grid.focus();
    await fireEvent.keyDown(grid, { key: 'End' });
    await screen.findByText('Check the embedding account scope in Settings and restart, or rebuild the search index.');
    expect(screen.getByText(label)).toBeDefined();
    expect(screen.getByRole('button', { name: 'Open Settings' })).toBeDefined();
    await fireEvent.click(screen.getByRole('button', { name: 'Retry loading more' }));
    await screen.findByText(groupingChain.length ? 'Second source' : 'Second message');
    expect(screen.getByText(label)).toBeDefined();
    expect(pageRequests).toBe(2);
  } finally { view.unmount(); state.destroy(); }
});
