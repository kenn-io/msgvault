import { flushSync } from 'svelte';
import { describe, expect, it, onTestFinished, vi } from 'vitest';

import { createAPIClient } from '../api/client';
import { ARCHIVE_PROBE_MS as PROBE, ExploreLoader, type ExploreLoaderCallbacks } from './loader.svelte';
import { CACHE_REFRESH_POLL_MS as RETRY } from './refresh-watch';
import { END_BULK_PAGES } from './paging';
import { ExploreState } from './state.svelte';

function exploreResponse(overrides: Record<string, unknown> = {}) {
  return {
    rows: [],
    total_count: 0,
    cache_revision: 'cache-1',
    search_provenance: {},
    ...overrides
  };
}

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

function callbacks(overrides: Partial<ExploreLoaderCallbacks> = {}): ExploreLoaderCallbacks {
  return {
    isEnabled: () => true,
    onPredicateChange: () => undefined,
    onPagingNotice: () => undefined,
    onRestorationFocus: () => undefined,
    ...overrides
  };
}

/** Constructs an ExploreLoader inside a standalone effect root (the loader
 * relies on `$effect` internally, which requires an active reactive root
 * outside of a component). Returns the loader plus a teardown that disposes
 * both the root and the loader. */
function setup(
  fetchFn: typeof fetch,
  state: ExploreState,
  callbackOverrides: Partial<ExploreLoaderCallbacks> = {}
): { loader: ExploreLoader; cleanup: () => void } {
  const client = createAPIClient(fetchFn);
  let loader!: ExploreLoader;
  const disposeRoot = $effect.root(() => {
    loader = new ExploreLoader(client, state, callbacks(callbackOverrides));
  });
  flushSync();
  return {
    loader,
    cleanup: () => {
      loader.destroy();
      disposeRoot();
    }
  };
}

describe('ExploreLoader', () => {
  it('closes Past runs over loaded Messages without another archive request', async ({ onTestFinished }) => {
    window.history.replaceState(null, '', '/');
    const state = new ExploreState(window);
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json(exploreResponse({ rows: [entry(1)], total_count: 1 })));
    const { loader, cleanup } = setup(fetchFn, state);
    onTestFinished(() => { cleanup(); state.destroy(); });
    await vi.waitFor(() => expect(loader.rows).toHaveLength(1));
    expect(fetchFn).toHaveBeenCalledOnce();
    state.openOperationHistory({});
    state.openOperationHistory({ operationRunID: `op2.${'a'.repeat(32)}.exampleRun` });
    flushSync();
    const popped = new Promise(resolve => window.addEventListener('popstate', resolve, { once: true }));
    state.closeOperationHistory();
    await popped;
    flushSync();
    await vi.waitFor(() => expect(loader.loading).toBe(false));
    expect(state.current.operationHistory).toBe(false);
    expect(fetchFn).toHaveBeenCalledOnce();
    expect(loader.rows.map(row => row.key)).toEqual(['message:1']);
  });

  it('consumes an empty search submission once and excludes grouping changes and retries', async ({ onTestFinished }) => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const state = new ExploreState(window), onSearchAccepted = vi.fn();
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json(exploreResponse()));
    const { loader, cleanup } = setup(fetchFn, state, { onSearchAccepted });
    onTestFinished(() => { cleanup(); state.destroy(); });
    await vi.waitFor(() => expect(loader.loading).toBe(false));
    fetchFn.mockResolvedValueOnce(Response.json({
      error: 'analytical_cache_unavailable', message: 'The analytical cache is being prepared',
      readiness: 'building', recovery_action: ''
    }, { status: 503 }));
    loader.submitted = true;
    state.commitSearch('missing', 'full_text'); flushSync();
    await vi.waitFor(() => expect(loader.unavailable?.readiness).toBe('building'));
    await vi.waitFor(() => expect(onSearchAccepted).toHaveBeenLastCalledWith('missing', 'full_text', expect.any(AbortSignal), 0), { timeout: 5000 });
    onSearchAccepted.mockClear();
    loader.retry(); flushSync();
    await vi.waitFor(() => expect(onSearchAccepted).toHaveBeenCalledOnce());
    expect(onSearchAccepted).toHaveBeenLastCalledWith('missing', 'full_text', expect.any(AbortSignal), undefined);
    onSearchAccepted.mockClear();
    state.commitGrouping('source'); flushSync();
    await vi.waitFor(() => expect(onSearchAccepted).toHaveBeenCalledOnce());
    expect(onSearchAccepted).toHaveBeenLastCalledWith('missing', 'full_text', expect.any(AbortSignal), undefined);
  });

  it('reports current successful results across retries', async ({ onTestFinished }) => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything', query: 'needle' }))}`);
    const onSearchAccepted = vi.fn(), state = new ExploreState(window);
    let resolveStale!: (response: Response) => void;
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json(exploreResponse({ rows: [entry(1)] }))).mockResolvedValueOnce(Response.json(exploreResponse())).mockImplementationOnce(() => new Promise<Response>((resolve) => { resolveStale = resolve; })).mockResolvedValueOnce(Response.json({ error: 'archive unavailable' }, { status: 500 }));
    const { loader, cleanup } = setup(fetchFn, state, { onSearchAccepted });
    onTestFinished(() => { cleanup(); state.destroy(); });
    await vi.waitFor(() => expect(onSearchAccepted.mock.calls).toEqual([['needle', 'full_text', expect.any(AbortSignal), undefined]]), { timeout: 5000 });
    state.commitSearch('other', 'semantic'); flushSync();
    await vi.waitFor(() => expect(fetchFn).toHaveBeenCalledTimes(2));
    state.commitSearch('replacement', 'full_text'); flushSync();
    await vi.waitFor(() => expect(loader.error).toBe('Exploration request failed (500)'));
    expect(onSearchAccepted).toHaveBeenCalledTimes(1);
    resolveStale(Response.json(exploreResponse({ rows: [entry(99)] })));
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(loader.rows).toEqual([]);
    expect(onSearchAccepted.mock.calls).toEqual([['needle', 'full_text', expect.any(AbortSignal), undefined]]);
    expect(onSearchAccepted.mock.calls[0]![2].aborted).toBe(true);
    loader.retry();
    await vi.waitFor(() => expect(loader.rows).toHaveLength(1));
    expect(onSearchAccepted.mock.calls).toEqual([['needle', 'full_text', expect.any(AbortSignal), undefined], ['replacement', 'full_text', expect.any(AbortSignal), undefined]]);
    loader.retry();
    await vi.waitFor(() => expect(onSearchAccepted.mock.calls).toEqual([['needle', 'full_text', expect.any(AbortSignal), undefined], ['replacement', 'full_text', expect.any(AbortSignal), undefined], ['replacement', 'full_text', expect.any(AbortSignal), undefined]]));
  });
  it('issues exactly one fetch for one filter commit', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    let exploreCount = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(input instanceof Request ? input.url : String(input)).pathname;
      if (path !== '/api/v1/explore') return Response.json(exploreResponse());
      exploreCount += 1;
      return Response.json(exploreResponse({ rows: [entry(1)] }));
    });
    const state = new ExploreState(window);
    const { loader, cleanup } = setup(fetchFn, state);
    await vi.waitFor(() => expect(loader.rows).toHaveLength(1));
    expect(exploreCount).toBe(1);

    state.commitNavigation({ filters: [{ dimension: 'source', values: ['1'] }] });
    flushSync();
    await vi.waitFor(() => expect(exploreCount).toBe(2));

    cleanup();
    state.destroy();
  });

  it('does not refetch when an equal-content filters array replaces the current one by reference', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    let exploreCount = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(input instanceof Request ? input.url : String(input)).pathname;
      if (path !== '/api/v1/explore') return Response.json(exploreResponse());
      exploreCount += 1;
      return Response.json(exploreResponse({ rows: [entry(1)] }));
    });
    const state = new ExploreState(window);
    const { cleanup } = setup(fetchFn, state);
    await vi.waitFor(() => expect(exploreCount).toBe(1));

    state.replaceTransient({ activeRow: 'message:1' });
    flushSync();
    await new Promise((resolve) => setTimeout(resolve, 10));
    expect(exploreCount).toBe(1);

    cleanup();
    state.destroy();
  });

  it.each([
    { action: 'End', savedRow: null, anchored: false, limits: [500, 5000, 5000] },
    { action: 'Back', savedRow: 10500, anchored: true, limits: [500, 5000, 5000] },
    { action: 'End during a scroll request', savedRow: null, anchored: false, limits: [500, 500, 5000, 4500] },
    { action: 'Back', savedRow: 600, anchored: true, limits: [500, 500] },
    { action: 'Back', savedRow: 600, anchored: false, limits: [500, 500] }
  ])('requests $limits for $action (saved row $savedRow, anchored: $anchored)', async ({ action, savedRow, anchored, limits: expected }) => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const limits: number[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input as Request;
      if (new URL(request.url).pathname !== '/api/v1/explore') return Response.json(exploreResponse());
      const { cursor, limit } = await request.clone().json();
      limits.push(limit);
      const offset = Number(cursor ?? 0);
      return Response.json(exploreResponse({
        rows: Array.from({ length: limit }, (_, index) => entry(offset + index + 1)),
        total_count: 40_000, next_cursor: String(offset + limit)
      }));
    });
    const state = new ExploreState(window);
    if (savedRow !== null) {
      const activeRow = `message:${savedRow}` as const;
      state.replaceTransient({ activeRow, scrollAnchor: anchored ? { key: activeRow, offset: 0, row: savedRow - 1 } : null });
    }
    const { loader, cleanup } = setup(fetchFn, state);
    if (action === 'Back') {
      await vi.waitFor(() => expect(state.peekRestorationEpoch()).toBeUndefined(), { timeout: 5000 });
    } else {
      await vi.waitFor(() => expect(loader.rows).toHaveLength(500));
      if (action !== 'End') void loader.loadMore();
      await loader.loadThroughEnd();
    }
    expect(limits).toEqual(expected);
    expect(loader.rows.at(-1)?.key).toBe(`message:${expected.reduce((sum, limit) => sum + limit, 0)}`);
    cleanup();
    state.destroy();
  });

  it('clears the paging notice once a later loadThroughEnd reaches the true end', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    let explorePostCount = 0;
    const totalPages = 1 + END_BULK_PAGES + 2;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(input instanceof Request ? input.url : String(input)).pathname;
      if (path !== '/api/v1/explore') return Response.json(exploreResponse());
      explorePostCount += 1;
      const page = explorePostCount;
      return Response.json(exploreResponse({
        rows: [entry(page)], total_count: 10_000,
        ...(page < totalPages ? { next_cursor: `cursor-${page}` } : {})
      }));
    });
    const state = new ExploreState(window);
    const notices: (string | null)[] = [];
    const { loader, cleanup } = setup(fetchFn, state, { onPagingNotice: (message) => notices.push(message) });
    await vi.waitFor(() => expect(loader.rows).toHaveLength(1));

    await loader.loadThroughEnd();
    expect(explorePostCount).toBe(1 + END_BULK_PAGES);
    expect(notices).toEqual([expect.stringContaining('press End again to continue')]);

    await loader.loadThroughEnd();
    expect(explorePostCount).toBe(totalPages);
    expect(notices.at(-1)).toBeNull();

    cleanup();
    state.destroy();
  });

  it('walks cursor pages during restoration until the durable selected row becomes visible', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    let explorePostCount = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(input instanceof Request ? input.url : String(input)).pathname;
      if (path !== '/api/v1/explore') return Response.json(exploreResponse());
      explorePostCount += 1;
      const page = explorePostCount;
      return Response.json(exploreResponse({
        rows: [entry(page)], total_count: 10_000,
        ...(page < 4 ? { next_cursor: `cursor-${page}` } : {})
      }));
    });
    const state = new ExploreState(window);
    state.replaceTransient({ selectedRow: 'message:3' });
    const restorationFocusCalls: number[] = [];
    const { loader, cleanup } = setup(fetchFn, state, {
      onRestorationFocus: () => restorationFocusCalls.push(1)
    });

    await vi.waitFor(() => expect(loader.rows.some((row) => row.key === 'message:3')).toBe(true));
    expect(explorePostCount).toBe(3);
    await vi.waitFor(() => expect(state.peekRestorationEpoch()).toBeUndefined());
    expect(restorationFocusCalls).toEqual([]);

    cleanup();
    state.destroy();
  });

  it('keeps loaded rows and retries the same cursor after a transient load-more failure', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const cursorsSeen: (string | undefined)[] = [];
    let cursorCalls = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input as Request;
      if (new URL(request.url).pathname !== '/api/v1/explore') return Response.json(exploreResponse());
      const body = await request.clone().json() as { cursor?: string };
      if (!body.cursor) {
        return Response.json(exploreResponse({ rows: [entry(1)], total_count: 2, next_cursor: 'cursor-1' }));
      }
      cursorsSeen.push(body.cursor);
      cursorCalls += 1;
      if (cursorCalls === 1) return Response.json({ message: 'Synthetic page failure' }, { status: 500 });
      return Response.json(exploreResponse({ rows: [entry(2)], total_count: 2 }));
    });
    const state = new ExploreState(window);
    const { loader, cleanup } = setup(fetchFn, state);
    await vi.waitFor(() => expect(loader.rows).toHaveLength(1));

    const failed = await loader.loadMore();
    expect(failed.status).toBe('failed');
    expect(loader.rows).toHaveLength(1);
    expect(loader.pageError).toBe('Synthetic page failure');
    expect(loader.error).toBe('');
    expect(loader.unavailable).toBeUndefined();
    expect(loader.nextCursor).toBe('cursor-1');

    const retried = await loader.loadMore();
    expect(retried.status).toBe('exhausted');
    expect(cursorsSeen).toEqual(['cursor-1', 'cursor-1']);
    expect(loader.rows.map((row) => row.key)).toEqual(['message:1', 'message:2']);
    expect(loader.pageError).toBe('');

    cleanup();
    state.destroy();
  });

  it('does not flip the global unavailable state when a cursor page returns 503', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input as Request;
      if (new URL(request.url).pathname !== '/api/v1/explore') return Response.json(exploreResponse());
      const body = await request.clone().json() as { cursor?: string };
      if (!body.cursor) {
        return Response.json(exploreResponse({ rows: [entry(1)], total_count: 2, next_cursor: 'cursor-1' }));
      }
      return Response.json({
        error: 'cache_unavailable',
        message: 'The analytical cache is rebuilding.',
        readiness: 'building',
        recovery_action: 'msgvault build-cache'
      }, { status: 503 });
    });
    const state = new ExploreState(window);
    const { loader, cleanup } = setup(fetchFn, state);
    await vi.waitFor(() => expect(loader.rows).toHaveLength(1));

    const outcome = await loader.loadMore();

    expect(outcome.status).toBe('failed');
    expect(loader.rows).toHaveLength(1);
    expect(loader.unavailable).toBeUndefined();
    expect(loader.error).toBe('');
    expect(loader.pageError).toBe('The analytical cache is rebuilding.');
    expect(loader.nextCursor).toBe('cursor-1');

    cleanup();
    state.destroy();
  });

  it('automatically retries the initial view when the analytical cache finishes building', async () => {
    vi.useFakeTimers();
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    let calls = 0;
    const fetchFn = vi.fn<typeof fetch>(async () => {
      calls += 1;
      if (calls === 1) {
        return Response.json({
          error: 'analytical_cache_unavailable',
          message: 'The analytical cache is being prepared',
          readiness: 'building',
          recovery_action: ''
        }, { status: 503 });
      }
      return Response.json(exploreResponse({ rows: [entry(1)] }));
    });
    const state = new ExploreState(window);
    const { loader, cleanup } = setup(fetchFn, state);
    try {
      await vi.advanceTimersByTimeAsync(0);
      expect(calls).toBe(1);
      expect(loader.unavailable?.readiness).toBe('building');

      await vi.advanceTimersByTimeAsync(1_000);
      flushSync();
      await vi.advanceTimersByTimeAsync(0);

      expect(calls).toBe(2);
      expect(loader.rows.map((row) => row.key)).toEqual(['message:1']);
      expect(loader.unavailable).toBeUndefined();
    } finally {
      cleanup();
      state.destroy();
      vi.useRealTimers();
    }
  });

  describe('while the daemon prepares its analytical cache', () => {
    const pending = { headers: { 'X-Msgvault-Analytics-Refresh': 'pending' } };
    function serve(archive: { revision: string; rows: number[]; settled: boolean; engine?: string }) {
      const requests: Array<{ limit?: number; cursor?: string }> = [];
      const fetchFn = vi.fn<typeof fetch>(async (input) => {
        if (new URL((input as Request).url).pathname === '/health') {
          requests.push({});
          return Response.json({ status: 'ok', analytics_engine: archive.engine ?? 'duckdb' }, archive.settled ? undefined : pending);
        }
        const body = await (input as Request).clone().json() as { limit?: number; cursor?: string };
        requests.push(body);
        const headers = { headers: { ...(archive.settled ? {} : pending.headers), 'X-Msgvault-Analytics-Engine': archive.engine ?? 'duckdb' } };
        if (body.cursor) {
          return Response.json(exploreResponse({ rows: [entry(archive.rows[1]!)], cache_revision: archive.revision }), headers);
        }
        const rows = body.limit === 1 ? [] : [entry(archive.rows[0]!)];
        return Response.json(exploreResponse({
          rows, cache_revision: archive.revision, next_cursor: body.limit === 1 ? undefined : 'cursor-1'
        }), headers);
      });
      return { fetchFn, requests };
    }
    async function open(fetchFn: typeof fetch) {
      vi.useFakeTimers();
      window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
      const state = new ExploreState(window);
      const { loader, cleanup } = setup(fetchFn, state);
      await vi.advanceTimersByTimeAsync(0);
      return { loader, close: () => { cleanup(); state.destroy(); vi.useRealTimers(); } };
    }

    it('reloads the open list when a new cache is published', async () => {
      const archive = { revision: 'cache-1', rows: [1, 2], settled: false };
      const { fetchFn } = serve(archive);
      const { loader, close } = await open(fetchFn);
      try {
        expect(loader.rows.map((row) => row.key)).toEqual(['message:1']);
        archive.revision = 'cache-2';
        archive.rows = [3, 4];
        archive.settled = true;
        await vi.advanceTimersByTimeAsync(RETRY);
        flushSync();
        await vi.advanceTimersByTimeAsync(0);
        expect(loader.rows.map((row) => row.key)).toEqual(['message:3']);
      } finally {
        close();
      }
    });

    it('stops probing without reloading once the daemon finishes with the same cache', async () => {
      const archive = { revision: 'cache-1', rows: [1, 2], settled: false };
      const { fetchFn, requests } = serve(archive);
      const { loader, close } = await open(fetchFn);
      try {
        archive.settled = true;
        await vi.advanceTimersByTimeAsync(10 * RETRY);
        flushSync();
        expect(requests.map((request) => request.limit)).toEqual([500, undefined, undefined, 1]);
        expect(loader.rows.map((row) => row.key)).toEqual(['message:1']);
      } finally {
        close();
      }
    });

    it('keeps probing when the daemon switched engines but the cache is still provisional', async () => {
      const archive = { revision: 'cache-1', rows: [1, 2], settled: false, engine: 'sql-fallback' };
      const { fetchFn, requests } = serve(archive);
      const { loader, close } = await open(fetchFn);
      try {
        archive.engine = 'duckdb';
        await vi.advanceTimersByTimeAsync(3 * RETRY);
        flushSync();
        expect(requests.map((request) => request.limit)).toEqual([500, undefined, undefined, 1, undefined, undefined]);
        expect(loader.rows.map((row) => row.key)).toEqual(['message:1']);
      } finally {
        close();
      }
    });

    it('reloads when the daemon switches to live results before the rebuild finishes', async () => {
      const archive = { revision: 'cache-1', rows: [1, 2], settled: false, engine: 'duckdb' };
      const { fetchFn } = serve(archive);
      const { loader, close } = await open(fetchFn);
      try {
        await vi.advanceTimersByTimeAsync(RETRY);
        archive.engine = 'sql-fallback';
        archive.revision = 'live-2';
        archive.rows = [3, 4];
        await vi.advanceTimersByTimeAsync(RETRY);
        flushSync();
        await vi.advanceTimersByTimeAsync(0);
        expect(loader.rows.map((row) => row.key)).toEqual(['message:3']);
      } finally {
        close();
      }
    });
  });

  describe('while the archive can hold mail the open list lacks', () => {
    async function open(
      url: Record<string, unknown> = {}, scope?: { kind: 'person'; id: number },
      initial: { saved?: boolean; revision?: string; not_in_cache?: boolean } = {}
    ) {
      vi.useFakeTimers();
      window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything', ...url }))}`);
      const archive = { saved: false, failing: false, revision: 'cache-1', not_in_cache: false };
      Object.assign(archive, initial);
      const limits: Array<number | undefined> = [];
      const filters: unknown[] = [];
      const fetchFn = vi.fn<typeof fetch>(async (input) => {
        const body = await (input as Request).clone().json() as { limit?: number; filters?: unknown[] };
        limits.push(body.limit);
        filters.push(body.filters);
        if (archive.failing) return Response.json({ error: 'archive unavailable' }, { status: 500 });
        return Response.json(exploreResponse({
          cache_revision: archive.revision, ...(archive.saved ? { rows: [{ ...entry(1), not_in_cache: archive.not_in_cache }], total_count: 1 } : {})
        }));
      });
      const state = new ExploreState(window);
      let loader!: ExploreLoader;
      const disposeRoot = $effect.root(() => {
        loader = new ExploreLoader(createAPIClient(fetchFn), state, callbacks(), scope);
      });
      flushSync();
      onTestFinished(() => {
        loader.destroy();
        disposeRoot();
        state.destroy();
        vi.restoreAllMocks();
        vi.useRealTimers();
      });
      await vi.advanceTimersByTimeAsync(0);
      return { loader, archive, limits, filters };
    }

    it('loads the first saved mail by itself, after a failed probe', async () => {
      const { loader, archive, limits } = await open();
      await vi.advanceTimersByTimeAsync(PROBE);
      archive.failing = true;
      await vi.advanceTimersByTimeAsync(PROBE);
      expect(loader.error).toBe('');
      archive.failing = false;
      archive.saved = true;
      await vi.advanceTimersByTimeAsync(PROBE);
      flushSync();
      await vi.advanceTimersByTimeAsync(0);
      expect(loader.rows.map((row) => row.key)).toEqual(['message:1']);
      await vi.advanceTimersByTimeAsync(3 * PROBE);
      expect(limits).toEqual([500, 1, 1, 1, 500]);
    });

    it.each([
      ['a search', { query: 'needle' }, undefined],
      ['a scope', {}, { kind: 'person' as const, id: 1 }]
    ])('sends no probes under %s', async (_name, url, scope) => {
      const { limits } = await open(url, scope);
      await vi.advanceTimersByTimeAsync(3 * PROBE);
      expect(limits).toEqual([500]);
    });

    const source = [{ dimension: 'source', values: ['1'] }];

    it('loads the first saved mail into an empty filtered list', async () => {
      const { loader, archive, limits, filters } = await open({ filters: source });
      await vi.advanceTimersByTimeAsync(PROBE);
      archive.saved = true;
      await vi.advanceTimersByTimeAsync(PROBE);
      flushSync();
      await vi.advanceTimersByTimeAsync(3 * PROBE);
      expect(loader.rows.map((row) => row.key)).toEqual(['message:1']);
      expect(limits).toEqual([500, 1, 1, 500]);
      expect(filters).toEqual([source, source, source, source]);
    });

    it.each([
      ['unfiltered', {}, []],
      ['filtered', { filters: source }, source]
    ])('reloads an %s archive list once the cache has published', async (_name, url, sent) => {
      const { loader, archive, limits, filters } = await open(url, undefined, { saved: true, revision: 'live-1', not_in_cache: true });
      archive.revision = 'live-2';
      await vi.advanceTimersByTimeAsync(2 * PROBE);
      expect(limits).toEqual([500, 1, 1]);
      archive.revision = 'cache-2';
      await vi.advanceTimersByTimeAsync(PROBE);
      flushSync();
      await vi.advanceTimersByTimeAsync(3 * PROBE);
      expect(limits).toEqual([500, 1, 1, 1, 500]);
      expect(filters.at(-1)).toEqual(sent);
      expect(loader.result?.cacheRevision).toBe('cache-2');
    });

    it('sends no probes for a live list when no empty cache is waiting to fill', async () => {
      const { limits } = await open({}, undefined, { saved: true, revision: 'live-1' });
      await vi.advanceTimersByTimeAsync(3 * PROBE);
      expect(limits).toEqual([500]);
    });

    it('waits for a hidden tab to become visible', async () => {
      const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden');
      const { limits } = await open();
      await vi.advanceTimersByTimeAsync(3 * PROBE);
      expect(limits).toEqual([500]);
      visibility.mockReturnValue('visible');
      await vi.advanceTimersByTimeAsync(PROBE);
      expect(limits).toEqual([500, 1]);
    });

    it('stops probing once destroyed', async () => {
      const { loader, limits } = await open();
      loader.destroy();
      await vi.advanceTimersByTimeAsync(3 * PROBE);
      expect(limits).toEqual([500]);
    });
  });

  it('keeps loaded groups and retries the same grouped cursor after a failure', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    let cursorCalls = 0;
    const group = (index: number) => ({
      key: String(index), label: `Group ${index}`, count: index,
      estimated_bytes: 10, latest_at: '2026-07-18T12:00:00Z'
    });
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input as Request;
      if (new URL(request.url).pathname !== '/api/v1/explore/groups') return Response.json(exploreResponse());
      const body = await request.clone().json() as { cursor?: string };
      if (!body.cursor) {
        return Response.json(exploreResponse({ rows: [group(1)], total_count: 2, next_cursor: 'group-cursor-1' }));
      }
      cursorCalls += 1;
      if (cursorCalls === 1) return Response.json({ message: 'Synthetic group page failure' }, { status: 500 });
      return Response.json(exploreResponse({ rows: [group(2)], total_count: 2 }));
    });
    const state = new ExploreState(window);
    state.commitGrouping('source');
    const { loader, cleanup } = setup(fetchFn, state);
    await vi.waitFor(() => expect(loader.groupRows).toHaveLength(1));

    const failed = await loader.loadMore();
    expect(failed.status).toBe('failed');
    expect(loader.groupRows).toHaveLength(1);
    expect(loader.pageError).toBe('Synthetic group page failure');
    expect(loader.error).toBe('');

    const retried = await loader.loadMore();
    expect(retried.status).toBe('exhausted');
    expect(loader.groupRows.map((row) => row.key)).toEqual(['1', '2']);
    expect(loader.pageError).toBe('');

    cleanup();
    state.destroy();
  });

  it.each([
    { workspace: 'everything', grouped: false, endpoint: '/api/v1/explore' },
    { workspace: 'everything', grouped: true, endpoint: '/api/v1/explore/groups' },
    { workspace: 'files', grouped: true, endpoint: '/api/v1/files/groups' }
  ])('restarts $workspace pagination after a 409 on $endpoint', async ({ workspace, grouped, endpoint }) => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace }))}`);
    const cursors: (string | undefined)[] = [];
    const row = (index: number) => grouped ? {
      key: String(index), label: `Group ${index}`, count: index,
      estimated_bytes: 10, latest_at: '2026-07-18T12:00:00Z'
    } : entry(index);
    const fetchFn = vi.fn<typeof fetch>(async input => {
      const request = input as Request;
      expect(new URL(request.url).pathname).toBe(endpoint);
      const body = await request.clone().json() as { cursor?: string };
      cursors.push(body.cursor);
      if (body.cursor === 'old-cursor') return Response.json({
        error: 'archive_revision_changed', message: 'The committed analytical cache changed; restart pagination'
      }, { status: 409 });
      return Response.json(exploreResponse({
        rows: [row(cursors.length === 1 ? 1 : 2)], total_count: 2,
        cache_revision: cursors.length === 1 ? 'cache-1' : 'cache-2',
        next_cursor: cursors.length === 1 ? 'old-cursor' : 'new-cursor'
      }));
    });
    const state = new ExploreState(window);
    if (grouped) state.commitGrouping('source');
    const { loader, cleanup } = setup(fetchFn, state);
    onTestFinished(() => { cleanup(); state.destroy(); });
    const rows = () => grouped ? loader.groupRows : loader.rows;
    await vi.waitFor(() => expect(rows()).toHaveLength(1));

    expect((await loader.loadMore()).status).toBe('failed');
    expect(rows().map(row => row.key)).toEqual([grouped ? '1' : 'message:1']);
    expect(loader.pageError).toContain('Reload this view.');
    expect(loader.error).toBe('');
    expect(loader.nextCursor).toBeUndefined();

    loader.retry();
    flushSync();
    await vi.waitFor(() => expect(rows().map(row => row.key)).toEqual([grouped ? '2' : 'message:2']));
    expect(cursors).toEqual([undefined, 'old-cursor', undefined]);
    expect(loader.nextCursor).toBe('new-cursor');
    expect(loader.pageError).toBe('');
  });

  it('keeps a terminal authority-change failure inline while dropping the cursor', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input as Request;
      if (new URL(request.url).pathname !== '/api/v1/explore') return Response.json(exploreResponse());
      const body = await request.clone().json() as { cursor?: string };
      if (!body.cursor) {
        return Response.json(exploreResponse({ rows: [entry(1)], total_count: 2, next_cursor: 'cursor-1' }));
      }
      return Response.json(exploreResponse({
        rows: [entry(2)], total_count: 2, cache_revision: 'cache-2'
      }));
    });
    const state = new ExploreState(window);
    const { loader, cleanup } = setup(fetchFn, state);
    await vi.waitFor(() => expect(loader.rows).toHaveLength(1));

    const outcome = await loader.loadMore();

    expect(outcome.status).toBe('failed');
    expect(loader.rows).toHaveLength(1);
    expect(loader.pageError).toContain('Reload this view.');
    expect(loader.error).toBe('');
    expect(loader.nextCursor).toBeUndefined();

    cleanup();
    state.destroy();
  });

  it.each([
    ['a server error', async () => Response.json({ message: 'Synthetic initial failure' }, { status: 500 }),
      'Synthetic initial failure', { code: 500, unreachable: false, explained: false, message: 'Synthetic initial failure' }],
    ['a rejected fetch', async () => { throw new TypeError('network unreachable'); },
      'network unreachable', { unreachable: true, message: 'network unreachable' }],
    ['an unreadable answer', async () => { throw new Error('Synthetic failure'); },
      'Synthetic failure', { unreachable: false, message: 'Synthetic failure' }],
    ['a server explanation', async () => Response.json(
      { error: 'query_resource_exhausted', message: 'Try narrowing the results with filters.' }, { status: 503 }
    ), 'Try narrowing the results with filters.', { code: 503, unreachable: false, explained: true, message: 'Try narrowing the results with filters.' }],
    ['a bad search', async () => Response.json(
      { error: 'invalid_query', message: 'Synthetic invalid query' }, { status: 400 }
    ), 'Synthetic invalid query', { code: 400, unreachable: false, explained: true, message: 'Synthetic invalid query' }],
    ['a code with no message', async () => Response.json({ error: 'query_resource_exhausted' }, { status: 503 }),
      'Exploration request failed (503)', { code: 503, unreachable: false, explained: false, message: 'Exploration request failed (503)' }],
    ['a crash that names a code', async () => Response.json(
      { error: 'internal_error', message: 'Synthetic internal failure' }, { status: 500 }
    ), 'Synthetic internal failure', { code: 500, unreachable: false, explained: false, message: 'Synthetic internal failure' }]
  ])('keeps %s on the global error state until the next load', async (_name, respond, message, failure) => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    const fetchFn = vi.fn<typeof fetch>(respond as () => Promise<Response>);
    const state = new ExploreState(window);
    const { loader, cleanup } = setup(fetchFn, state);

    await vi.waitFor(() => expect(loader.error).toBe(message));
    expect(loader.loadFailure).toEqual(failure);
    expect(loader.rows).toHaveLength(0);
    expect(loader.pageError).toBe('');
    fetchFn.mockImplementation(async () => Response.json(exploreResponse()));
    loader.retry();
    flushSync();
    expect(loader.error).toBe('');
    expect(loader.loadFailure).toBeUndefined();

    cleanup();
    state.destroy();
  });

  it('records the status of a later page that fails while restoring', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    let pages = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      if (new URL((input as Request).url).pathname !== '/api/v1/explore') return Response.json(exploreResponse());
      pages += 1;
      if (pages > 1) return Response.json({ message: 'Synthetic page failure' }, { status: 502 });
      return Response.json(exploreResponse({ rows: [entry(1)], total_count: 3, next_cursor: 'cursor-1' }));
    });
    const state = new ExploreState(window);
    state.replaceTransient({ selectedRow: 'message:3' });
    const { loader, cleanup } = setup(fetchFn, state);

    await vi.waitFor(() => expect(loader.error).toBe('Synthetic page failure'));
    expect(loader.loadFailure).toMatchObject({ code: 502, unreachable: false, explained: false });

    cleanup();
    state.destroy();
  });

  it('ignores a superseded cursor-page failure', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    let rejectCursorPage: ((cause: Error) => void) | undefined;
    let exploreCalls = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input as Request;
      if (new URL(request.url).pathname !== '/api/v1/explore') return Response.json(exploreResponse());
      const body = await request.clone().json() as { cursor?: string };
      exploreCalls += 1;
      if (body.cursor) {
        return new Promise<Response>((_, reject) => {
          rejectCursorPage = reject;
        });
      }
      return Response.json(exploreResponse({
        rows: [entry(exploreCalls)], total_count: 2,
        ...(exploreCalls === 1 ? { next_cursor: 'cursor-1' } : {})
      }));
    });
    const state = new ExploreState(window);
    const { loader, cleanup } = setup(fetchFn, state);
    await vi.waitFor(() => expect(loader.rows).toHaveLength(1));

    const pending = loader.loadMore();
    await vi.waitFor(() => expect(rejectCursorPage).toBeDefined());
    state.commitNavigation({ filters: [{ dimension: 'source', values: ['1'] }] });
    flushSync();
    rejectCursorPage!(new Error('Synthetic superseded failure'));

    const outcome = await pending;
    expect(outcome.status).toBe('stale');
    expect(loader.pageError).toBe('');
    expect(loader.error).toBe('');

    cleanup();
    state.destroy();
  });

  it('clears stale rows and result the moment a fresh predicate load starts', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    let resolveSecond: ((response: Response) => void) | undefined;
    let exploreCalls = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(input instanceof Request ? input.url : String(input)).pathname;
      if (path !== '/api/v1/explore') return Response.json(exploreResponse());
      exploreCalls += 1;
      if (exploreCalls === 1) {
        return Response.json(exploreResponse({ rows: [entry(1)], total_count: 1 }));
      }
      return new Promise<Response>((resolve) => {
        resolveSecond = resolve;
      });
    });
    const state = new ExploreState(window);
    const { loader, cleanup } = setup(fetchFn, state);
    await vi.waitFor(() => expect(loader.rows).toHaveLength(1));
    expect(loader.result).toBeDefined();

    state.commitNavigation({ filters: [{ dimension: 'source', values: ['1'] }] });
    flushSync();

    expect(loader.rows).toHaveLength(0);
    expect(loader.result).toBeUndefined();
    expect(loader.loading).toBe(true);

    await vi.waitFor(() => expect(resolveSecond).toBeDefined());
    resolveSecond!(Response.json(exploreResponse({ rows: [entry(2)], total_count: 1 })));
    await vi.waitFor(() => expect(loader.rows.map((row) => row.key)).toEqual(['message:2']));
    expect(loader.result?.totalCount).toBe(1);
    expect(loader.loading).toBe(false);

    cleanup();
    state.destroy();
  });

  it('ignores a superseded fresh-load response that resolves after a newer predicate load', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    let resolveFirst: ((response: Response) => void) | undefined;
    let exploreCalls = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(input instanceof Request ? input.url : String(input)).pathname;
      if (path !== '/api/v1/explore') return Response.json(exploreResponse());
      exploreCalls += 1;
      if (exploreCalls === 1) {
        return new Promise<Response>((resolve) => {
          resolveFirst = resolve;
        });
      }
      return Response.json(exploreResponse({ rows: [entry(2)], total_count: 1 }));
    });
    const state = new ExploreState(window);
    const { loader, cleanup } = setup(fetchFn, state);
    await vi.waitFor(() => expect(resolveFirst).toBeDefined());

    state.commitNavigation({ filters: [{ dimension: 'source', values: ['1'] }] });
    flushSync();
    await vi.waitFor(() => expect(loader.rows.map((row) => row.key)).toEqual(['message:2']));

    resolveFirst!(Response.json(exploreResponse({ rows: [entry(1)], total_count: 1 })));
    await new Promise((resolve) => setTimeout(resolve, 10));
    expect(loader.rows.map((row) => row.key)).toEqual(['message:2']);
    expect(loader.error).toBe('');

    cleanup();
    state.destroy();
  });

  it('exhausts finite pages once when a distinct selected row is missing', async () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    let explorePostCount = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(input instanceof Request ? input.url : String(input)).pathname;
      if (path !== '/api/v1/explore') return Response.json(exploreResponse());
      explorePostCount += 1;
      const page = explorePostCount;
      return Response.json(exploreResponse({
        rows: [entry(page)], total_count: 10_000,
        ...(page < 3 ? { next_cursor: `cursor-${page}` } : {})
      }));
    });
    const state = new ExploreState(window);
    state.replaceTransient({ selectedRow: 'message:missing' });
    const { loader, cleanup } = setup(fetchFn, state);

    await vi.waitFor(() => expect(state.peekRestorationEpoch()).toBeUndefined());
    expect(explorePostCount).toBe(3);
    expect(loader.nextCursor).toBeUndefined();

    cleanup();
    state.destroy();
  });
});

it.each(['archive-meeting:42', 'conversation:42'])('excludes %s while restoring the actual active and scroll rows', async (selectedRow) => {
  window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything', selectedRow, activeRow: 'message:2', scrollAnchor: { key: 'message:2', offset: 4 } }))}`);
  const requests: string[] = [];
  const fetchFn = vi.fn<typeof fetch>(async (input) => {
    const request = input instanceof Request ? input : new Request(input);
    const body = await request.clone().json(); requests.push(body.cursor ?? 'first');
    if (!body.cursor) return Response.json(exploreResponse({ rows: [entry(1)], next_cursor: 'page-2', total_count: 3 }));
    if (body.cursor === 'page-2') return Response.json(exploreResponse({ rows: [entry(2)], next_cursor: 'page-3', total_count: 3 }));
    return Response.json(exploreResponse({ rows: [entry(3)], total_count: 3 }));
  });
  const state = new ExploreState(window); const { loader, cleanup } = setup(fetchFn, state);
  await vi.waitFor(() => { expect(loader.loading).toBe(false); expect(loader.restoring).toBe(false); expect(loader.rows).toHaveLength(2); });
  expect(requests).toEqual(['first', 'page-2']);
  expect(state.current.selectedRow).toBe(selectedRow);
  cleanup(); state.destroy();
});
