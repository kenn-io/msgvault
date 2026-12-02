import { describe, expect, it, vi } from 'vitest';

import { createAPIClient } from '../api/client';
import type { FileMetadata, FileSearchRow } from './models';
import { createExploreAPI, ExploreAPIError } from './api';
import { sourceGroup } from './fixtures.test-support';

type RequiredNonNullableString<T, K extends keyof T> =
  {} extends Pick<T, K> ? false : null extends T[K] ? false : T[K] extends string ? true : false;
const generatedFileStringContract: [
  RequiredNonNullableString<FileMetadata, 'filename'>,
  RequiredNonNullableString<FileMetadata, 'mime_type'>,
  RequiredNonNullableString<FileSearchRow, 'filename'>,
  RequiredNonNullableString<FileSearchRow, 'mime_type'>
] = [true, true, true, true];

describe('ExploreAPI routing', () => {
  it('cancels an archive upgrade retry while waiting', async () => {
    vi.useFakeTimers();
    try {
      const fetchFn = vi.fn<typeof fetch>().mockResolvedValue(Response.json(
        { error: 'query_timeout', message: 'Timed out' },
        { status: 503, headers: { 'X-Msgvault-Archive-Upgrade': 'pending' } }
      ));
      const controller = new AbortController();
      const api = createExploreAPI(createAPIClient(fetchFn));
      const result = api.explore({ filters: [], presentation: 'table' }, controller.signal);
      const reason = new DOMException('Cancelled', 'AbortError');
      const rejected = expect(result).rejects.toBe(reason);
      await vi.waitFor(() => expect(fetchFn).toHaveBeenCalledTimes(1));
      await vi.advanceTimersByTimeAsync(0);
      expect(vi.getTimerCount()).toBe(1);
      controller.abort(reason);
      await rejected;
      expect(vi.getTimerCount()).toBe(0);
      await vi.advanceTimersByTimeAsync(1000);
      expect(fetchFn).toHaveBeenCalledTimes(1);
    } finally {
      vi.useRealTimers();
    }
  });

  it.each([
    { header: 'pending', outcome: 'retry' },
    { header: '', outcome: 'error' },
    { header: 'pending', outcome: 'timeout' }
  ])('handles a query timeout for upgrade header $header with $outcome', async ({ header, outcome }) => {
    vi.useFakeTimers();
    try {
      const fetchFn = vi.fn<typeof fetch>()
        .mockResolvedValueOnce(Response.json({ error: 'query_timeout', message: 'Timed out' }, { status: 503, headers: header ? { 'X-Msgvault-Archive-Upgrade': header } : {} }))
        .mockImplementation(async () => outcome === 'timeout'
          ? Response.json({ error: 'query_timeout', message: 'Timed out' }, { status: 503, headers: { 'X-Msgvault-Archive-Upgrade': 'pending' } })
          : Response.json({ rows: [], total_count: 0, cache_revision: 'cache-1', search_provenance: {} }));
      const api = createExploreAPI(createAPIClient(fetchFn));
      const result = api.explore({ filters: [], presentation: 'table' });
      if (outcome === 'timeout') {
        let failure: unknown;
        const caught = result.catch(error => { failure = error; });
        await vi.waitFor(() => expect(fetchFn).toHaveBeenCalledTimes(1));
        await vi.advanceTimersByTimeAsync(10000);
        await caught;
        expect(failure).toBeInstanceOf(ExploreAPIError);
        expect(fetchFn).toHaveBeenCalledTimes(10);
      } else if (outcome === 'retry') {
        await vi.waitFor(() => expect(fetchFn).toHaveBeenCalledTimes(1));
        await vi.advanceTimersByTimeAsync(1000);
        await expect(result).resolves.toMatchObject({ status: 'ready' });
        expect(fetchFn).toHaveBeenCalledTimes(2);
      } else {
        await expect(result).rejects.toThrow();
        expect(fetchFn).toHaveBeenCalledTimes(1);
      }
    } finally {
      vi.useRealTimers();
    }
  });

  it('keeps public TypeScript file metadata strings required and non-nullable', () => {
    expect(generatedFileStringContract).toEqual([true, true, true, true]);
  });
  it('loads filtered semantic coverage and exact visible lexical counts', async () => {
    const paths: string[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      paths.push(new URL(request.url).pathname);
      if (new URL(request.url).pathname.endsWith('/coverage')) {
        return Response.json({
          status: 'incomplete', eligible_count: 2, embedded_count: 1, percentage: 50,
          vector_generation: 7, cache_revision: 'cache-2', actions: []
        });
      }
      return Response.json({
        counts: [{ row_key: 'conversation:1', count: 3 }], cache_revision: 'cache-2',
        lexical_index_revision: 'fts-2', canonical_query_hash: 'query-2'
      });
    });
    const api = createExploreAPI(createAPIClient(fetchFn));

    const coverage = await api.coverage([{ dimension: 'source', values: ['1'] }]);
    const counts = await api.matchCounts(
      { query: 'alpha', search_mode: 'hybrid', filters: [], presentation: 'table' },
      ['conversation:1']
    );

    expect(coverage).toMatchObject({ status: 'incomplete', eligible_count: 2, embedded_count: 1 });
    expect(counts.counts).toEqual({ 'conversation:1': 3 });
    expect(counts.canonicalQueryHash).toBe('query-2');
    expect(paths).toEqual(['/api/v1/search/coverage', '/api/v1/explore/match-counts']);
  });

  it('maps transient analytical cache preparation to initializing coverage', async () => {
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({
      error: 'analytical_cache_unavailable', message: 'The analytical cache is being prepared',
      readiness: 'building', recovery_action: ''
    }, { status: 503 }));
    const api = createExploreAPI(createAPIClient(fetchFn));

    await expect(api.coverage([])).resolves.toMatchObject({
      status: 'initializing', eligible_count: 0, embedded_count: 0,
      percentage: 0, cache_revision: '', actions: [],
      detail: 'The analytical cache is being prepared'
    });
  });

  it.each([{ scope: undefined, path: '/api/v1/explore' }, { scope: { kind: 'person', id: 42 }, path: '/api/v1/participants/42/timeline' }, { scope: { kind: 'domain', domain: 'example.net' }, path: '/api/v1/domains/example.net/timeline' }] as const)('passes cursors and cancellation through $path requests', async ({ scope, path }) => {
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      return Response.json({
        rows: [],
        total_count: 50_000,
        cache_revision: 'cache-1',
        search_provenance: {},
        next_cursor: 'page-2'
      });
    });
    const controller = new AbortController();
    const api = createExploreAPI(createAPIClient(fetchFn), scope);

    await api.explore({ filters: [], presentation: 'table', limit: 500, cursor: 'page-1' }, controller.signal);

    expect(requests).toHaveLength(1);
    expect(new URL(requests[0]!.url).pathname).toBe(path);
    controller.abort();
    expect(requests[0]!.signal.aborted).toBe(true);
    await expect(requests[0]!.json()).resolves.toMatchObject({ cursor: 'page-1', limit: 500 });
  });

  it('routes grouped predicates to the groups endpoint with one active dimension', async () => {
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      return Response.json({
        rows: [sourceGroup],
        total_count: 1,
        cache_revision: 'cache-1',
        search_provenance: {}
      });
    });
    const api = createExploreAPI(createAPIClient(fetchFn));

    const loaded = await api.groups(
      {
        filters: [{ dimension: 'source', values: ['2'] }],
        grouping: ['source', 'year'],
        presentation: 'table',
        sort: [{ field: 'occurred_at', direction: 'desc' }],
        limit: 500,
        cursor: 'groups-2'
      },
      'source'
    );

    expect(loaded.status).toBe('ready');
    expect(new URL(requests[0]!.url).pathname).toBe('/api/v1/explore/groups');
    await expect(requests[0]!.json()).resolves.toEqual({
      filters: [{ dimension: 'source', values: ['2'] }],
      grouping: ['source'],
      presentation: 'table',
      limit: 500,
      cursor: 'groups-2',
      timezone: expect.any(String)
    });
  });

  it('sets group timezones and newest-first calendar sorting', async () => {
    vi.stubEnv('TZ', 'America/Chicago');
    try {
      const requests: Request[] = [];
      const api = createExploreAPI(createAPIClient(async (input) => {
        requests.push(input as Request);
        return Response.json({ rows: [], total_count: 0, cache_revision: 'cache-1', search_provenance: {} });
      }));
      await api.groups({ limit: 1 }, 'day');
      await api.groups({ limit: 1 }, 'month');
      await api.groups({ limit: 1, timezone: 'Europe/London' }, 'day');
      expect(await requests[0]!.json()).not.toHaveProperty('timezone');
      expect(await requests[1]!.json()).toMatchObject({ timezone: 'America/Chicago' });
      expect(await requests[2]!.json()).toMatchObject({ timezone: 'Europe/London' });
      for (const dimension of ['month', 'year', 'participant'] as const) {
        await api.groups({ limit: 1 }, dimension);
        await api.fileGroups({ limit: 1 }, '', [], dimension);
        const grouped = requests.splice(3);
        expect(grouped).toHaveLength(2);
        for (const request of grouped) {
          expect((await request.json()).sort).toEqual(dimension === 'participant' ? undefined : [{ field: 'key', direction: 'desc' }]);
        }
      }
    } finally { vi.unstubAllEnvs(); }
  });

  it('routes grouped Files exclusively through the file population with file constraints', async () => {
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      return Response.json({
        rows: [{ key: '7', label: 'Example source', count: 2, estimated_bytes: 300, latest_at: '2026-07-18T12:00:00Z' }],
        total_count: 1, cache_revision: 'cache-files', search_provenance: {}
      });
    });
    const api = createExploreAPI(createAPIClient(fetchFn));

    const loaded = await api.fileGroups(
      { filters: [{ dimension: 'source', values: ['7'] }], presentation: 'table', limit: 500 },
      'invoice', ['pdf'], 'participant'
    );

    expect(loaded.status).toBe('ready');
    expect(requests).toHaveLength(1);
    expect(new URL(requests[0]!.url).pathname).toBe('/api/v1/files/groups');
    await expect(requests[0]!.json()).resolves.toEqual({
      predicate: { filters: [{ dimension: 'source', values: ['7'] }], presentation: 'table', limit: 500 },
      filename_query: 'invoice', mime_families: ['pdf'], grouping: ['participant'], limit: 500
    });
  });

  it('preserves full-text warnings in entry and grouped results', async () => {
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({
      rows: [], total_count: 0, cache_revision: 'cache-1', search_provenance: {},
      warnings: ['OR was matched as a literal word; use " | " between alternatives.']
    }));
    const api = createExploreAPI(createAPIClient(fetchFn));
    const predicate = { query: 'alpha OR beta', search_mode: 'full_text' as const, filters: [], presentation: 'table' as const, limit: 500 };
    const entries = await api.explore(predicate);
    const groups = await api.groups(predicate, 'source');
    expect(entries.status === 'ready' && entries.result.warnings).toHaveLength(1);
    expect(groups.status === 'ready' && groups.result.warnings).toHaveLength(1);
  });

  it('preserves the declared active-only deletion scope for entry and grouped results', async () => {
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const grouped = new URL(request.url).pathname.endsWith('/explore/groups');
      return Response.json({
        rows: [], total_count: 0, cache_revision: 'cache-1',
        search_provenance: { vector_generation: 7 },
        ...(grouped ? {} : { candidate_snapshot_id: 'snapshot-1' }),
        search_deletion_scope: 'active'
      });
    });
    const api = createExploreAPI(createAPIClient(fetchFn));

    const entries = await api.explore({ query: 'alpha', search_mode: 'semantic', filters: [], presentation: 'table' });
    const groups = await api.groups(
      { query: 'alpha', search_mode: 'semantic', filters: [], presentation: 'table', limit: 500 },
      'source'
    );

    expect(entries.status === 'ready' && entries.result.searchDeletionScope).toBe('active');
    expect(groups.status === 'ready' && groups.result.searchDeletionScope).toBe('active');
  });

  it('leaves the deletion scope absent when a lexical response does not declare one', async () => {
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({
      rows: [], total_count: 0, cache_revision: 'cache-1',
      search_provenance: { lexical_index_revision: 'fts-1' }
    }));
    const api = createExploreAPI(createAPIClient(fetchFn));

    const entries = await api.explore({ query: 'alpha', search_mode: 'full_text', filters: [], presentation: 'table' });
    const groups = await api.groups(
      { query: 'alpha', search_mode: 'full_text', filters: [], presentation: 'table', limit: 500 },
      'source'
    );

    expect(entries.status === 'ready' && entries.result.searchDeletionScope).toBeUndefined();
    expect(groups.status === 'ready' && groups.result.searchDeletionScope).toBeUndefined();
  });

  it('loads one bounded attachment-fact page with cancellation and canonical context', async () => {
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      return Response.json({
        files: [{
          key: 'message:4:file:8', entry_key: 'message:4', message_id: 4,
          occurred_at: '2026-07-18T12:00:00Z', source_id: 1,
          source_identifier: 'archive@example.com', title: 'Synthetic entry',
          filename: 'notes.txt', size: 42
        }],
        total_count: 230,
        cache_revision: 'cache-2',
        search_provenance: { lexical_index_revision: 'fts-2' },
        next_cursor: 'files-2'
      });
    });
    const controller = new AbortController();
    const api = createExploreAPI(createAPIClient(fetchFn));

    const loaded = await api.files({
      query: 'pasta', search_mode: 'full_text',
      filters: [{ dimension: 'participant', values: ['42'] }],
      presentation: 'files', limit: 500, cursor: 'files-1'
    }, controller.signal);

    expect(loaded.status).toBe('ready');
    expect(loaded).toMatchObject({
      result: { totalCount: 230, nextCursor: 'files-2', files: [{ filename: 'notes.txt' }] }
    });
    expect(new URL(requests[0]!.url).pathname).toBe('/api/v1/explore/files');
    await expect(requests[0]!.clone().json()).resolves.toEqual({
      predicate: {
        query: 'pasta', search_mode: 'full_text',
        filters: [{ dimension: 'participant', values: ['42'] }],
        presentation: 'files', limit: 500
      },
      cursor: 'files-1', limit: 100
    });
    controller.abort();
    expect(requests[0]!.signal.aborted).toBe(true);
  });

  it('uses a non-interactive full rebuild and accepts only a completed NDJSON stream', async () => {
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      return new Response([
        JSON.stringify({ type: 'stdout', data: 'Building generation 2\n' }),
        JSON.stringify({ type: 'complete' })
      ].join('\n') + '\n', { headers: { 'Content-Type': 'application/x-ndjson' } });
    });
    const api = createExploreAPI(createAPIClient(fetchFn));

    await api.runCoverageAction('build_index', 'stale');

    expect(requests).toHaveLength(1);
    await expect(requests[0]!.json()).resolves.toEqual({
      args: ['embeddings', 'build', '--full-rebuild', '--yes']
    });
  });

  it.each([
    ['error event', [
      { type: 'stdout', data: 'started\n' },
      { type: 'error', error: 'embedding endpoint failed' }
    ]],
    ['failed completion', [
      { type: 'complete', error: 'generation activation failed' }
    ]]
  ])('rejects a successful HTTP response containing a streamed %s', async (_name, events) => {
    const fetchFn = vi.fn<typeof fetch>(async () => new Response(
      events.map((event) => JSON.stringify(event)).join('\n') + '\n',
      { headers: { 'Content-Type': 'application/x-ndjson' } }
    ));
    const api = createExploreAPI(createAPIClient(fetchFn));

    await expect(api.runCoverageAction('build_index', 'incomplete'))
      .rejects.toThrow(/failed|activation/i);
  });
});
