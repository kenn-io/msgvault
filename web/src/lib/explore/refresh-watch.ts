import type { APIClient } from '../api/client';
import { health } from '../api/generated/system/system';
import { refreshPending } from './api';

export const CACHE_REFRESH_POLL_MS = 1_000;

/** While the daemon still prepares its analytical cache, a view it served can
 * be replaced. Poll the daemon's status and call `onSettled` once the refresh
 * ends or the engine serving requests differs from `servedBy`, the engine that
 * served the view, polling again if it fails. Returns a function that stops
 * the watch. */
export function watchCacheRefresh(client: APIClient, servedBy: string | undefined, onSettled: () => void | Promise<void>): () => void {
  let stopped = false;
  let timer: ReturnType<typeof setTimeout> | undefined;
  const poll = (engine: string | undefined, delay: number): void => {
    timer = setTimeout(() => {
      void (async () => {
        try {
          const { data, response } = await health({ ...client, cache: 'no-store' });
          if (stopped) return;
          if (!response.ok) throw new Error(`health ${response.status}`);
          const current = data?.analytics_engine ?? '';
          if (refreshPending(response) && (engine === undefined || current === engine)) {
            poll(current, CACHE_REFRESH_POLL_MS);
            return;
          }
          await onSettled();
        } catch {
          if (!stopped) poll(engine, CACHE_REFRESH_POLL_MS);
        }
      })();
    }, delay);
  };
  poll(servedBy, 0);
  return () => {
    stopped = true;
    clearTimeout(timer);
  };
}
