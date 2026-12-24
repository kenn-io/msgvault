import { requestOf } from '../directory/entity-fixtures.test-support';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { createAPIClient } from '../api/client';
import { CardDAVController, type CardDAVBookRoles } from './controller.svelte';

const idleStatus = {
  configured: true,
  available: true,
  credential_configured: true,
  enabled: false,
  scheduled: false,
  schedule: '',
  scheduler_running: false
};

function run(id: number, state: 'running' | 'succeeded' = 'running', updated = 0) {
  return {
    id,
    account_id: 1,
    connection: 'default',
    trigger: 'manual' as const,
    full: false,
    state,
    started_at: '2026-08-28T10:00:00Z',
    ...(state === 'running' ? {} : { finished_at: '2026-08-28T10:01:00Z' }),
    books: 2,
    created: 1,
    updated,
    removed: 0
  };
}

function book(id: number, overrides: Record<string, unknown> = {}) {
  return {
    id,
    name: `Synthetic book ${id}`,
    url: `https://forbidden-url-${id}.example.test/dav`,
    subscribed: false,
    lookup_source: false,
    write_target: false,
    needs_full_reconcile: false,
    ...overrides
  };
}

function deferredResponse() {
  let resolve!: (response: Response) => void;
  const promise = new Promise<Response>((settle) => { resolve = settle; });
  return { promise, resolve };
}

afterEach(() => {
  vi.useRealTimers();
  Object.defineProperty(document, 'hidden', { configurable: true, value: false });
});

describe('CardDAVController', () => {
  it('keeps history available when status fails without requesting runtime books', async () => {
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = requestOf(input);
      requests.push(request);
      const path = new URL(request.url).pathname;
      if (path === '/api/v1/carddav/status') {
        return Response.json({ error: 'carddav_unavailable', message: 'private marker' }, { status: 503 });
      }
      if (path === '/api/v1/carddav/books') return Response.json({ books: [book(3)] });
      if (path === '/api/v1/carddav/runs') return Response.json({ runs: [] });
      throw new Error(`Unexpected ${request.method} ${path}`);
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));

    await controller.load();

    expect(requests.map((request) => new URL(request.url).pathname).sort()).toEqual([
      '/api/v1/carddav/runs',
      '/api/v1/carddav/status'
    ]);
    expect(new URL(requests.find((request) => new URL(request.url).pathname.endsWith('/runs'))!.url).searchParams.get('limit')).toBe('25');
    expect(controller.status).toBeUndefined();
    expect(controller.statusError).toBe('Unable to load CardDAV status.');
    expect(controller.books).toEqual([]);
    expect(controller.booksLoading).toBe(false);
    expect(controller.runs).toEqual([]);
    expect(controller.runsError).toBeNull();
    controller.destroy();
  });

  it('blocks sync after a failed status refresh instead of using stale status', async () => {
    let statusReads = 0;
    let posts = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = requestOf(input);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/status')) {
        statusReads += 1;
        if (statusReads === 1) return Response.json(idleStatus);
        return Response.json({ error: 'unavailable' }, { status: 503 });
      }
      if (path.endsWith('/books')) return Response.json({ books: [book(3)] });
      if (path.endsWith('/runs')) return Response.json({ runs: [] });
      posts += 1;
      return Response.json({ run: run(1) });
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));
    await controller.load();
    expect(controller.canSync).toBe(true);

    await controller.retryStatus();

    expect(controller.statusError).toBe('Unable to load CardDAV status.');
    expect(controller.canSync).toBe(false);
    expect(controller.books.map(({ id, name }) => ({ id, name }))).toEqual([{ id: 3, name: 'Synthetic book 3' }]);
    await controller.sync();
    expect(posts).toBe(0);
    controller.destroy();
  });

  it('says how many people a sync held back', async () => {
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(requestOf(input).url).pathname;
      if (path.endsWith('/status')) return Response.json(idleStatus);
      if (path.endsWith('/books')) return Response.json({ books: [] });
      if (path.endsWith('/runs')) return Response.json({ runs: [] });
      return Response.json({ books: 1, created: 0, updated: 0, removed: 0, publication_held: 1 });
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));
    await controller.load();

    await controller.sync();

    expect(controller.syncStatus).toBe('CardDAV sync completed. Held back 1 person.');
    controller.destroy();
  });

  it('names the rejected person when a one-connection sync fails', async () => {
    const message = 'CardDAV publication failed for "Synthetic Person" (person 1).';
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(requestOf(input).url).pathname;
      if (path.endsWith('/status')) return Response.json(idleStatus);
      if (path.endsWith('/books')) return Response.json({ books: [] });
      if (path.endsWith('/runs')) return Response.json({ runs: [] });
      return Response.json({ error: 'carddav_publication_failed', message }, { status: 502 });
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));
    await controller.load();

    await controller.sync('work');

    expect(controller.syncError).toBe(message);
    controller.destroy();
  });

  it('restores sync after an idle Connections summary replaces a failed status read', async () => {
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = requestOf(input);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/status')) return Response.json({ error: 'unavailable' }, { status: 503 });
      if (path.endsWith('/runs')) return Response.json({ runs: [] });
      if (path.endsWith('/sync')) return Response.json({ error: 'unavailable' }, { status: 503 });
      throw new Error(`Unexpected ${request.method} ${path}`);
    });
    const controller = new CardDAVController(createAPIClient(fetchFn), document, 'default');
    await controller.refreshFromConnection(idleStatus, controller.statusRevision);
    await controller.sync();
    await controller.retrySyncState();
    expect(controller.statusError).toBe('Unable to load CardDAV status.');
    expect(controller.syncUnknown).toBe(true);
    expect(controller.canSync).toBe(false);

    await controller.refreshFromConnection(idleStatus, controller.statusRevision);

    expect(controller.syncUnknown).toBe(false);
    expect(controller.statusError).toBeNull();
    expect(controller.canSync).toBe(true);
    controller.destroy();
  });

  it.each(['before books settle', 'after books settle'])('loads books when a recovery poll supersedes a status retry that finishes %s', async (completion) => {
    vi.useFakeTimers();
    const retryStatus = deferredResponse();
    const books = deferredResponse();
    let statusReads = 0;
    let bookReads = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = requestOf(input);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/status')) {
        statusReads += 1;
        if (statusReads === 1) return Response.json({ ...idleStatus, available: false, active: run(8) });
        if (statusReads === 2) return retryStatus.promise;
        return Response.json({ ...idleStatus, active: run(8) });
      }
      if (path.endsWith('/books')) {
        bookReads += 1;
        return books.promise;
      }
      if (path.endsWith('/runs')) return Response.json({ runs: [] });
      throw new Error(`Unexpected ${request.method} ${path}`);
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));
    await controller.load();
    expect(bookReads).toBe(0);

    const retry = controller.retryStatus();
    document.dispatchEvent(new Event('visibilitychange'));
    await vi.advanceTimersByTimeAsync(500);
    expect(controller.status?.available).toBe(true);
    expect(bookReads).toBe(1);
    expect(controller.booksLoading).toBe(true);

    if (completion === 'before books settle') {
      retryStatus.resolve(Response.json({ ...idleStatus, available: false, active: run(8) }));
      await retry;
      expect(controller.booksLoading).toBe(true);
    }
    books.resolve(Response.json({ books: [book(3)] }));
    await vi.advanceTimersByTimeAsync(0);
    if (completion === 'after books settle') {
      retryStatus.resolve(Response.json({ ...idleStatus, available: false, active: run(8) }));
      await retry;
    }

    expect(controller.books.map(({ id, name }) => ({ id, name }))).toEqual([{ id: 3, name: 'Synthetic book 3' }]);
    expect(controller.booksLoading).toBe(false);
    expect(controller.booksError).toBeNull();
    expect(bookReads).toBe(1);
    controller.destroy();
  });

  it('loads books on polled availability recovery and allows retry after a failed book read', async () => {
    vi.useFakeTimers();
    let available = false;
    let running = true;
    let failBooks = true;
    let bookReads = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = requestOf(input);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/status')) return Response.json({ ...idleStatus, available, ...(running ? { active: run(8) } : {}) });
      if (path.endsWith('/books')) {
        bookReads += 1;
        return failBooks
          ? Response.json({ error: 'unavailable' }, { status: 503 })
          : Response.json({ books: [book(3)] });
      }
      if (path.endsWith('/runs')) return Response.json({ runs: [] });
      throw new Error(`Unexpected ${request.method} ${path}`);
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));
    await controller.load();
    await vi.advanceTimersByTimeAsync(500);
    expect(bookReads).toBe(0);

    available = true;
    await vi.advanceTimersByTimeAsync(1_000);
    expect(controller.booksError).toBe('Unable to load CardDAV address books.');
    expect(controller.booksLoading).toBe(false);
    expect(controller.canSetBookRoles).toBe(false);

    failBooks = false;
    await controller.retryBooks();
    expect(controller.books.map(({ id }) => id)).toEqual([3]);
    expect(controller.booksError).toBeNull();
    expect(controller.canSetBookRoles).toBe(true);
    expect(bookReads).toBe(2);

    available = false;
    running = false;
    document.dispatchEvent(new Event('visibilitychange'));
    await vi.advanceTimersByTimeAsync(500);
    expect(controller.status?.active).toBeUndefined();
    expect(bookReads).toBe(2);
    controller.destroy();
  });

  it('blocks address-book role writes after a failed refresh instead of using stale books', async () => {
    let bookReads = 0;
    let patches = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = requestOf(input);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/status')) return Response.json(idleStatus);
      if (path.endsWith('/books')) {
        if (request.method === 'PATCH') {
          patches += 1;
          return Response.json(book(1));
        }
        bookReads += 1;
        if (bookReads === 1) return Response.json({ books: [book(1)] });
        return Response.json({ error: 'unavailable' }, { status: 503 });
      }
      if (path.endsWith('/runs')) return Response.json({ runs: [] });
      throw new Error(`Unexpected ${request.method} ${path}`);
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));
    await controller.load();
    expect(controller.canSetBookRoles).toBe(true);

    await controller.load();

    expect(controller.booksError).toBe('Unable to load CardDAV address books.');
    expect(controller.canSetBookRoles).toBe(false);
    await controller.setBookRoles(1, { subscribed: true, lookup_source: false, write_target: false });
    expect(patches).toBe(0);
    controller.destroy();
  });

  it('uses progress-aware polling, caps backoff, pauses while hidden, and reconciles terminal state', async () => {
    vi.useFakeTimers();
    let statusReads = 0;
    let bookReads = 0;
    let runReads = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(requestOf(input).url).pathname;
      if (path === '/api/v1/carddav/books') {
        bookReads += 1;
        return Response.json({ books: [book(1)] });
      }
      if (path === '/api/v1/carddav/runs') {
        runReads += 1;
        return Response.json({ runs: [] });
      }
      statusReads += 1;
      if (statusReads <= 2) return Response.json({ ...idleStatus, active: run(8, 'running', 1) });
      if (statusReads === 3) return Response.json({ ...idleStatus, active: run(8, 'running', 2) });
      if (statusReads <= 8) return Response.json({ ...idleStatus, active: run(8, 'running', 2) });
      return Response.json({ ...idleStatus, latest: run(8, 'succeeded', 2) });
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));
    await controller.load();

    await vi.advanceTimersByTimeAsync(500); // unchanged -> next 1s
    await vi.advanceTimersByTimeAsync(1_000); // progress -> next 500ms
    await vi.advanceTimersByTimeAsync(500); // unchanged -> 1s
    await vi.advanceTimersByTimeAsync(1_000); // unchanged -> 2s
    await vi.advanceTimersByTimeAsync(2_000); // unchanged -> 4s
    expect(statusReads).toBe(6);
    await vi.advanceTimersByTimeAsync(4_000); // unchanged -> capped 8s
    expect(statusReads).toBe(7);
    await vi.advanceTimersByTimeAsync(7_999);
    expect(statusReads).toBe(7);
    await vi.advanceTimersByTimeAsync(1);
    expect(statusReads).toBe(8);

    Object.defineProperty(document, 'hidden', { configurable: true, value: true });
    document.dispatchEvent(new Event('visibilitychange'));
    await vi.advanceTimersByTimeAsync(8_000);
    expect(statusReads).toBe(8);

    Object.defineProperty(document, 'hidden', { configurable: true, value: false });
    document.dispatchEvent(new Event('visibilitychange'));
    await vi.advanceTimersByTimeAsync(499);
    expect(statusReads).toBe(8);
    await vi.advanceTimersByTimeAsync(1);
    expect(statusReads).toBe(9);
    await vi.waitFor(() => expect(bookReads).toBe(2));
    expect(runReads).toBe(2);
    expect(controller.status?.active).toBeUndefined();
    controller.destroy();
  });

  it('discovers a scheduled sync queued after load and follows it to completion', async () => {
    vi.useFakeTimers();
    let stage: 'idle' | 'queued' | 'running' | 'done' = 'idle';
    let statusReads = 0;
    let bookReads = 0;
    let runReads = 0;
    const scheduledStatus = { ...idleStatus, enabled: true, scheduled: true, schedule: '0 * * * *' };
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(requestOf(input).url).pathname;
      if (path === '/api/v1/carddav/books') {
        bookReads += 1;
        return Response.json({ books: [book(1)] });
      }
      if (path === '/api/v1/carddav/runs') {
        runReads += 1;
        return Response.json({ runs: [] });
      }
      statusReads += 1;
      if (stage === 'queued') return Response.json({ ...scheduledStatus, queued_at: '2026-10-01T15:04:00Z' });
      if (stage === 'running') return Response.json({ ...scheduledStatus, scheduler_running: true });
      if (stage === 'done') return Response.json({ ...scheduledStatus, latest: run(9, 'succeeded') });
      return Response.json(scheduledStatus);
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));
    await controller.load();
    expect(controller.canSync).toBe(true);

    stage = 'queued';
    await vi.advanceTimersByTimeAsync(29_999);
    expect(statusReads).toBe(1);
    await vi.advanceTimersByTimeAsync(1);
    expect(controller.status?.queued_at).toBe('2026-10-01T15:04:00Z');

    stage = 'running';
    await vi.advanceTimersByTimeAsync(500);
    expect(controller.status?.queued_at).toBeUndefined();
    expect(controller.canSync).toBe(false);

    stage = 'done';
    await vi.advanceTimersByTimeAsync(500);
    await vi.waitFor(() => expect([bookReads, runReads]).toEqual([2, 2]));
    expect(controller.canSync).toBe(true);
    const doneReads = statusReads;
    await vi.advanceTimersByTimeAsync(30_000);
    expect(statusReads).toBe(doneReads + 1);
    expect([bookReads, runReads]).toEqual([2, 2]);
    controller.destroy();
  });

  it('does not let an older idle poll overwrite a newer active status read', async () => {
    vi.useFakeTimers();
    const olderPoll = deferredResponse();
    const newerRunsRead = deferredResponse();
    let statusReads = 0;
    let bookReads = 0;
    let runReads = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(requestOf(input).url).pathname;
      if (path.endsWith('/books')) {
        bookReads += 1;
        return Response.json({ books: [] });
      }
      if (path.endsWith('/runs')) {
        runReads += 1;
        if (runReads === 2) return newerRunsRead.promise;
        return Response.json({ runs: [] });
      }
      statusReads += 1;
      if (statusReads === 1) return Response.json({ ...idleStatus, active: run(12, 'running', 1) });
      if (statusReads === 2) return olderPoll.promise;
      return Response.json({ ...idleStatus, active: run(12, 'running', 2) });
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));
    await controller.load();
    await vi.advanceTimersByTimeAsync(500);
    expect(statusReads).toBe(2);

    const refresh = controller.retrySyncState();
    await vi.advanceTimersByTimeAsync(0);
    expect(controller.status?.active?.updated).toBe(2);
    olderPoll.resolve(Response.json({ ...idleStatus, latest: run(12, 'succeeded', 2) }));
    await vi.advanceTimersByTimeAsync(0);

    expect(controller.status?.active?.updated).toBe(2);
    expect(controller.status?.latest).toBeUndefined();
    expect([bookReads, runReads]).toEqual([1, 2]);
    newerRunsRead.resolve(Response.json({ runs: [] }));
    await refresh;
    controller.destroy();
  });

  it('does not let an older ordinary read reactivate status after a newer terminal poll', async () => {
    vi.useFakeTimers();
    const olderRead = deferredResponse();
    let statusReads = 0;
    let bookReads = 0;
    let runReads = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(requestOf(input).url).pathname;
      if (path.endsWith('/books')) {
        bookReads += 1;
        return Response.json({ books: [] });
      }
      if (path.endsWith('/runs')) {
        runReads += 1;
        return Response.json({ runs: [] });
      }
      statusReads += 1;
      if (statusReads === 1) return Response.json({ ...idleStatus, active: run(13, 'running', 1) });
      if (statusReads === 2) return olderRead.promise;
      return Response.json({ ...idleStatus, latest: run(13, 'succeeded', 2) });
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));
    await controller.load();

    const retry = controller.retryStatus();
    expect(statusReads).toBe(2);
    await vi.advanceTimersByTimeAsync(500);
    expect(statusReads).toBe(3);
    await vi.advanceTimersByTimeAsync(0);
    expect(controller.status?.latest?.state).toBe('succeeded');
    expect(controller.statusLoading).toBe(false);
    expect([bookReads, runReads]).toEqual([2, 2]);

    olderRead.resolve(Response.json({ ...idleStatus, active: run(13, 'running', 1) }));
    await retry;
    expect(controller.status?.active).toBeUndefined();
    expect(controller.status?.latest?.state).toBe('succeeded');
    controller.destroy();
  });

  it('resumes polling after a newer failed ordinary read supersedes an in-flight poll', async () => {
    vi.useFakeTimers();
    const olderPoll = deferredResponse();
    const newerRead = deferredResponse();
    let statusReads = 0;
    let bookReads = 0;
    let runReads = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(requestOf(input).url).pathname;
      if (path.endsWith('/books')) {
        bookReads += 1;
        return Response.json({ books: [] });
      }
      if (path.endsWith('/runs')) {
        runReads += 1;
        return Response.json({ runs: [] });
      }
      statusReads += 1;
      if (statusReads === 1) return Response.json({ ...idleStatus, active: run(14, 'running', 1) });
      if (statusReads === 2) return olderPoll.promise;
      if (statusReads === 3) return newerRead.promise;
      return Response.json({ ...idleStatus, latest: run(14, 'succeeded', 2) });
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));
    await controller.load();
    await vi.advanceTimersByTimeAsync(500);
    expect(statusReads).toBe(2);

    const retry = controller.retryStatus();
    expect(statusReads).toBe(3);
    newerRead.resolve(Response.json({ error: 'carddav_unavailable' }, { status: 503 }));
    await retry;
    expect(controller.statusError).toBe('Unable to load CardDAV status.');
    expect(controller.status?.active?.updated).toBe(1);

    olderPoll.resolve(Response.json({ ...idleStatus, active: run(14, 'running', 2) }));
    await vi.advanceTimersByTimeAsync(0);
    expect(controller.status?.active?.updated).toBe(1);
    await vi.advanceTimersByTimeAsync(499);
    expect(statusReads).toBe(3);
    await vi.advanceTimersByTimeAsync(1);

    expect(statusReads).toBe(4);
    expect(controller.status?.active).toBeUndefined();
    expect(controller.status?.latest?.state).toBe('succeeded');
    expect(controller.statusError).toBeNull();
    expect([bookReads, runReads]).toEqual([2, 2]);
    controller.destroy();
  });

  it('lets a newer successful poll satisfy a superseded retrySyncState status read', async () => {
    vi.useFakeTimers();
    const olderRead = deferredResponse();
    const newerPoll = deferredResponse();
    let statusReads = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(requestOf(input).url).pathname;
      if (path.endsWith('/books')) return Response.json({ books: [] });
      if (path.endsWith('/runs')) return Response.json({ runs: [] });
      statusReads += 1;
      if (statusReads === 1) return Response.json({ ...idleStatus, active: run(15, 'running', 1) });
      if (statusReads === 2) return olderRead.promise;
      return newerPoll.promise;
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));
    await controller.load();
    controller.syncUnknown = true;

    const retry = controller.retrySyncState();
    expect(statusReads).toBe(2);
    await vi.advanceTimersByTimeAsync(500);
    expect(statusReads).toBe(3);

    olderRead.resolve(Response.json({ error: 'carddav_unavailable' }, { status: 503 }));
    await retry;
    expect(controller.syncUnknown).toBe(true);

    newerPoll.resolve(Response.json({ ...idleStatus, active: run(15, 'running', 2) }));
    await vi.advanceTimersByTimeAsync(0);

    expect(controller.syncPending).toBe(false);
    expect(controller.syncUnknown).toBe(false);
    expect(controller.status?.active?.updated).toBe(2);
    controller.destroy();
  });

  it('aborts a stale poll and ignores its late completion after destroy', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const deferred = deferredResponse();
    const signals: AbortSignal[] = [];
    let statusReads = 0;
    const fetchFn = vi.fn<typeof fetch>((input) => {
      const request = requestOf(input);
      const path = new URL(request.url).pathname;
      if (path === '/api/v1/carddav/books') return Promise.resolve(Response.json({ books: [] }));
      if (path === '/api/v1/carddav/runs') return Promise.resolve(Response.json({ runs: [] }));
      statusReads += 1;
      signals.push(request.signal);
      if (statusReads === 1) return Promise.resolve(Response.json({ ...idleStatus, active: run(9) }));
      return deferred.promise;
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));
    await controller.load();
    await vi.advanceTimersByTimeAsync(500);
    await vi.waitFor(() => expect(signals).toHaveLength(2));

    controller.destroy();
    expect(signals[1]!.aborted).toBe(true);
    deferred.resolve(Response.json({ ...idleStatus, active: run(99) }));
    await Promise.resolve();
    expect(controller.status?.active?.id).toBe(9);
  });

  it('sends the manual sync body, suppresses duplicates, and reconciles ambiguous results with GET only', async () => {
    const sync = deferredResponse();
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>((input) => {
      const request = requestOf(input);
      requests.push(request);
      const path = new URL(request.url).pathname;
      if (path === '/api/v1/carddav/status') return Promise.resolve(Response.json(idleStatus));
      if (path === '/api/v1/carddav/books') return Promise.resolve(Response.json({ books: [] }));
      if (path === '/api/v1/carddav/runs') return Promise.resolve(Response.json({ runs: [] }));
      if (path === '/api/v1/carddav/sync') return sync.promise;
      throw new Error(`Unexpected ${request.method} ${path}`);
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));
    await controller.load();

    const first = controller.sync();
    await vi.waitFor(() => expect(requests.filter((request) => request.method === 'POST')).toHaveLength(1));
    await controller.sync();
    expect(requests.filter((request) => request.method === 'POST')).toHaveLength(1);
    const request = requests.find((candidate) => candidate.method === 'POST')!;
    await expect(request.clone().json()).resolves.toEqual({ full: false });
    sync.resolve(Response.json({ error: 'sync_failed', message: 'unsafe detail' }, { status: 503 }));
    await first;

    expect(requests.filter((candidate) => candidate.method === 'POST')).toHaveLength(1);
    expect(requests.filter((candidate) => candidate.method === 'GET' && new URL(candidate.url).pathname.endsWith('/status'))).toHaveLength(2);
    expect(requests.filter((candidate) => candidate.method === 'GET' && new URL(candidate.url).pathname.endsWith('/runs'))).toHaveLength(2);
    expect(controller.syncError).toBe('Unable to complete CardDAV sync. Current state was refreshed.');

    controller.destroy();
  });

  it('keeps sync blocked through failed ambiguity reconciliation and retries only the reads', async () => {
    const statusReconcile = deferredResponse();
    const runsReconcile = deferredResponse();
    let statusReads = 0;
    let runsReads = 0;
    let posts = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = requestOf(input);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/books')) return Response.json({ books: [] });
      if (path.endsWith('/status')) {
        statusReads += 1;
        if (statusReads === 1 || statusReads === 3) return Response.json(idleStatus);
        return statusReconcile.promise;
      }
      if (path.endsWith('/runs')) {
        runsReads += 1;
        if (runsReads === 1 || runsReads === 3) return Response.json({ runs: [] });
        return runsReconcile.promise;
      }
      posts += 1;
      return Response.json({ error: 'sync_failed', message: 'uncertain' }, { status: posts === 1 ? 503 : 400 });
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));
    await controller.load();

    const action = controller.sync();
    await vi.waitFor(() => expect([statusReads, runsReads]).toEqual([2, 2]));
    await controller.sync();
    expect(posts).toBe(1);
    statusReconcile.resolve(Response.json({ error: 'unavailable', message: 'unsafe' }, { status: 503 }));
    runsReconcile.resolve(Response.json({ error: 'unavailable', message: 'unsafe' }, { status: 503 }));
    await action;

    expect(controller.syncUnknown).toBe(true);
    expect(controller.canSync).toBe(false);
    await controller.retrySyncState();
    expect([statusReads, runsReads, posts]).toEqual([3, 3, 1]);
    expect(controller.syncUnknown).toBe(false);
    expect(controller.canSync).toBe(true);
    controller.destroy();
  });

  it('sends the complete normalized role tuple and reloads every book after success', async () => {
    const requests: Request[] = [];
    let booksRead = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = requestOf(input);
      requests.push(request);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/status')) return Response.json(idleStatus);
      if (path.endsWith('/runs')) return Response.json({ runs: [] });
      if (request.method === 'GET' && path.endsWith('/books')) {
        booksRead += 1;
        return Response.json({ books: [book(1, { write_target: booksRead > 1, subscribed: booksRead > 1, publish_policy: booksRead > 1 ? "all" : "manual" }), book(2)] });
      }
      if (request.method === 'PATCH') return Response.json(book(1, { write_target: true, subscribed: true }));
      throw new Error(`Unexpected ${request.method} ${path}`);
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));
    await controller.load();

    await controller.setBookRoles(1, { subscribed: false, lookup_source: true, write_target: true, publish_policy: 'all' });

    const patch = requests.find((request) => request.method === 'PATCH')!;
    expect(new URL(patch.url).pathname).toBe('/api/v1/carddav/books/1');
    await expect(patch.clone().json()).resolves.toEqual({ subscribed: true, lookup_source: true, write_target: true, publish_policy: 'all' });
    expect(booksRead).toBe(2);
    expect(controller.rolesFor(controller.books[0]!).publish_policy).toBe('all');
    expect(controller.books.find((candidate) => candidate.id === 1)?.write_target).toBe(true);
    expect(controller.bookDraft(1)).toBeUndefined();
    controller.destroy();
  });

  it('blocks role mutations until status confirms a ready CardDAV runtime', async () => {
    let statusReads = 0;
    let patches = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = requestOf(input);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/status')) {
        statusReads += 1;
        if (statusReads === 1) return Response.json({ error: 'unavailable', message: 'unsafe' }, { status: 503 });
        return Response.json(idleStatus);
      }
      if (request.method === 'GET' && path.endsWith('/books')) return Response.json({ books: [book(1)] });
      if (path.endsWith('/runs')) return Response.json({ runs: [] });
      patches += 1;
      return Response.json(book(1, { subscribed: true }));
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));
    await controller.load();

    expect(controller.canSetBookRoles).toBe(false);
    await controller.setBookRoles(1, { subscribed: true, lookup_source: false, write_target: false });
    expect(patches).toBe(0);

    await controller.retryStatus();
    expect(controller.canSetBookRoles).toBe(true);
    await controller.setBookRoles(1, { subscribed: true, lookup_source: false, write_target: false });
    expect(patches).toBe(1);
    controller.destroy();
  });

  it('retains intended roles across stale reconciliation and makes failed reconciliation GET-only', async () => {
    let booksRead = 0;
    let patches = 0;
    const requests: Request[] = [];
    const intended: CardDAVBookRoles = { subscribed: true, lookup_source: true, write_target: false };
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = requestOf(input);
      requests.push(request);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/status')) return Response.json(idleStatus);
      if (path.endsWith('/runs')) return Response.json({ runs: [] });
      if (request.method === 'GET' && path.endsWith('/books')) {
        booksRead += 1;
        if (booksRead === 3) return Response.json({ error: 'unavailable', message: 'unsafe marker' }, { status: 503 });
        return Response.json({ books: [book(1)] });
      }
      patches += 1;
      return Response.json({ error: 'carddav_conflict', message: 'stale' }, { status: patches === 1 ? 409 : 503 });
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));
    await controller.load();

    await controller.setBookRoles(1, intended);
    expect(patches).toBe(1);
    expect(controller.bookDraft(1)).toEqual(intended);
    expect(controller.booksUnknown).toBe(false);

    await controller.setBookRoles(1, intended);
    expect(patches).toBe(2);
    expect(controller.booksUnknown).toBe(true);
    expect(controller.bookDraft(1)).toEqual(intended);
    await controller.setBookRoles(1, intended);
    expect(patches).toBe(2);

    await controller.retryBooks();
    expect(booksRead).toBe(4);
    expect(controller.booksUnknown).toBe(false);
    expect(patches).toBe(2);
    controller.destroy();
  });

  it('keeps role writes blocked until stale reconciliation finishes', async () => {
    const reconcile = deferredResponse();
    let booksRead = 0;
    let patches = 0;
    const intended: CardDAVBookRoles = { subscribed: true, lookup_source: false, write_target: false };
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = requestOf(input);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/status')) return Response.json(idleStatus);
      if (path.endsWith('/runs')) return Response.json({ runs: [] });
      if (request.method === 'GET') {
        booksRead += 1;
        if (booksRead === 1) return Response.json({ books: [book(1)] });
        return reconcile.promise;
      }
      patches += 1;
      return Response.json({ error: 'carddav_conflict', message: 'stale' }, { status: patches === 1 ? 409 : 400 });
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));
    await controller.load();

    const action = controller.setBookRoles(1, intended);
    await vi.waitFor(() => expect(booksRead).toBe(2));
    await controller.setBookRoles(1, intended);
    expect(patches).toBe(1);
    reconcile.resolve(Response.json({ books: [book(1)] }));
    await action;
    controller.destroy();
  });

  it('retains history and retries the same cursor, replaces the head, and deduplicates appended runs', async () => {
    const cursors: Array<string | null> = [];
    let cursorFailure = true;
    let head = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = requestOf(input);
      const url = new URL(request.url);
      if (url.pathname.endsWith('/status')) return Response.json(idleStatus);
      if (url.pathname.endsWith('/books')) return Response.json({ books: [] });
      const cursor = url.searchParams.get('before_id');
      cursors.push(cursor);
      if (cursor === '8' && cursorFailure) {
        cursorFailure = false;
        return Response.json({ error: 'unavailable', message: 'unsafe marker' }, { status: 503 });
      }
      if (cursor === '8') return Response.json({ runs: [run(9, 'succeeded'), run(8, 'succeeded'), run(7, 'succeeded')] });
      head += 1;
      return head === 1
        ? Response.json({ runs: [run(10, 'succeeded'), run(9, 'succeeded')], next_before_id: 8 })
        : Response.json({ runs: [run(12, 'succeeded')], next_before_id: 11 });
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));
    await controller.load();
    expect(controller.runs.map(({ id }) => id)).toEqual([10, 9]);

    await controller.loadMoreRuns();
    expect(controller.runs.map(({ id }) => id)).toEqual([10, 9]);
    expect(controller.runsPageError).toBe('Unable to load more CardDAV history.');
    await controller.retryRuns();
    expect(cursors).toEqual([null, '8', '8']);
    expect(controller.runs.map(({ id }) => id)).toEqual([10, 9, 8, 7]);

    await controller.refreshRuns();
    expect(controller.runs.map(({ id }) => id)).toEqual([12]);
    expect(controller.nextBeforeID).toBe(11);
    controller.destroy();
  });
});

it('scopes manual sync to the selected connection and resets binding conflicts', async () => {
  const requests: Request[] = [];
  const nextSync = deferredResponse();
  let posts = 0;
  const client = createAPIClient(async (input) => {
    const request = requestOf(input);
    requests.push(request);
    const url = new URL(request.url);
    if (request.method === 'POST') {
      if (++posts === 1) return Response.json({ books: 0, created: 0, updated: 0, removed: 0, binding_conflicts: 1 });
      return nextSync.promise;
    }
    if (url.pathname.endsWith('/status')) return Response.json(idleStatus);
    if (url.pathname.endsWith('/books')) return Response.json({ books: [] });
    return Response.json({ runs: [] });
  });
  const controller = new CardDAVController(client);
  await controller.load();
  await controller.sync('work');
  expect(
    await requests
      .find((r) => r.method === 'POST')!
      .clone()
      .json()
  ).toEqual({ full: false, connection: 'work' });
  expect(
    requests.filter((r) => r.method === 'GET').every((r) => !new URL(r.url).searchParams.has('connection'))
  ).toBe(true);
  expect(controller.bindingConflicts).toBe(1);
  const pending = controller.sync('work');
  expect(controller.bindingConflicts).toBeUndefined();
  nextSync.resolve(Response.json({ books: 0, created: 0, updated: 0, removed: 0 }));
  await pending;
  controller.destroy();
});

it('scopes selected status, books, history and sync requests to their connection', async () => {
  const requests: Request[] = [];
  const client = createAPIClient(async (input) => {
    const request = requestOf(input);
    requests.push(request);
    const url = new URL(request.url);
    if (request.method === 'POST') return Response.json({ books: 0, created: 0, updated: 0, removed: 0 });
    if (url.pathname.endsWith('/status')) return Response.json(idleStatus);
    if (url.pathname.endsWith('/books')) return Response.json({ books: [] });
    return Response.json({ runs: [] });
  });
  const controller = new CardDAVController(client, undefined, 'work');
  await controller.load();
  await controller.sync();
  expect(
    await requests
      .find((r) => r.method === 'POST')!
      .clone()
      .json()
  ).toEqual({ full: false, connection: 'work' });
  expect(
    requests
      .filter((r) => r.method === 'GET')
      .every((r) => new URL(r.url).searchParams.get('connection') === 'work')
  ).toBe(true);
  controller.destroy();
});

it.each(['partial', 'failed'] as const)('names a connection whose sync is %s', async (status) => {
  let bookReads = 0;
  const client = createAPIClient(async (input) => {
    const request = requestOf(input);
    const path = new URL(request.url).pathname;
    if (request.method === 'POST')
      return Response.json({
        books: 1,
        created: 1,
        updated: 0,
        removed: 0,
        status,
        connections: [
          {
            connection: 'work',
            status,
            error_code: 'sync_failed',
            error_message: 'private upstream detail',
            books: 1,
            created: 1,
            updated: 0,
            removed: 0
          },
          {
            connection: 'personal',
            status,
            error_code: 'publication_failed',
            error_message: 'CardDAV publication failed for Alice.',
            books: 1,
            created: 1,
            updated: 0,
            removed: 0
          }
        ]
      });
    if (path.endsWith('/books')) bookReads += 1;
    return Response.json(
      path.endsWith('/status') ? idleStatus : path.endsWith('/books') ? { books: [] } : { runs: [] }
    );
  });
  const controller = new CardDAVController(client);
  await controller.load();
  await controller.sync();
  expect(controller.syncError).toContain('work');
  expect(controller.syncError).toContain('Alice');
  expect(controller.syncError).not.toContain('private upstream');
  expect(controller.syncStatus).toBeNull();
  expect(bookReads).toBe(status === 'partial' ? 2 : 1);
  controller.destroy();
});

it('reports carddav_paused_for_upgrade without reconciling on book role update and manual sync', async () => {
  let bookReads = 0;
  let statusReads = 0;
  const client = createAPIClient(async (input) => {
    const request = requestOf(input);
    const path = new URL(request.url).pathname;
    if (request.method === 'PATCH' || request.method === 'POST') {
      return Response.json(
        { error: 'carddav_paused_for_upgrade', message: 'CardDAV changes are paused until the archive upgrade finishes.' },
        { status: 503 }
      );
    }
    if (path.endsWith('/status')) {
      statusReads += 1;
      return Response.json(idleStatus);
    }
    if (path.endsWith('/books')) {
      bookReads += 1;
      return Response.json({
        books: [
          {
            id: 2,
            connection: 'work',
            name: 'Personal',
            url: 'https://contacts.example.com/personal/',
            is_write_target: false,
            is_subscribed: true,
            is_lookup_source: true
          }
        ]
      });
    }
    return Response.json({ runs: [] });
  });
  const controller = new CardDAVController(client);
  await controller.load();
  expect(bookReads).toBe(1);
  expect(statusReads).toBe(1);

  await controller.setBookRoles(2, { write_target: true, subscribed: true, lookup_source: true });
  expect(bookReads).toBe(1);
  expect(controller.bookStatus).toBeNull();
  expect(controller.booksUnknown).toBe(false);
  expect(controller.bookError).toBe(
    'CardDAV changes are paused until the archive upgrade finishes. Try again after it finishes; if this continues, check the daemon log.'
  );

  await controller.sync();
  expect(statusReads).toBe(1);
  expect(bookReads).toBe(1);
  expect(controller.syncStatus).toBeNull();
  expect(controller.syncUnknown).toBe(false);
  expect(controller.syncError).toBe(
    'CardDAV changes are paused until the archive upgrade finishes. Try again after it finishes; if this continues, check the daemon log.'
  );
  controller.destroy();
});
