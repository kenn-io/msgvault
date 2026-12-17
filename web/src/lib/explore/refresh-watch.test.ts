import { afterEach, describe, expect, it, vi } from 'vitest';

import { createAPIClient } from '../api/client';
import { CACHE_REFRESH_POLL_MS, watchCacheRefresh } from './refresh-watch';

describe('watchCacheRefresh', () => {
  afterEach(() => vi.useRealTimers());

  it('settles at once when the engine changed between the list response and the first check', async () => {
    vi.useFakeTimers();
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json(
      { status: 'ok', analytics_engine: 'duckdb' },
      { headers: { 'X-Msgvault-Analytics-Refresh': 'pending' } }
    ));
    const onSettled = vi.fn();
    const stop = watchCacheRefresh(createAPIClient(fetchFn), 'sql-fallback', onSettled);
    try {
      await vi.advanceTimersByTimeAsync(0);
      expect(onSettled).toHaveBeenCalledOnce();
      await vi.advanceTimersByTimeAsync(5 * CACHE_REFRESH_POLL_MS);
      expect(fetchFn).toHaveBeenCalledOnce();
    } finally {
      stop();
    }
  });
});
