import type { APIClient } from '../api/client';
import { getSettings, restartDaemon } from '../api/generated/api/api';

export async function restartAndReconnect(client: APIClient, signal: AbortSignal, refresh: (signal: AbortSignal) => Promise<void>): Promise<void> {
  const current = await getSettings({ ...client, signal: AbortSignal.any([signal, AbortSignal.timeout(10_000)]) });
  if (!current.data) throw new Error(current.error?.message ?? "Can't load settings.");
  const result = await restartDaemon({ ...client, signal }).catch(() => undefined);
  if (result && !result.response.ok) throw new Error(result.error?.message ?? "Couldn't restart msgvault.");
  while (!signal.aborted) {
    await new Promise<void>((resolve) => {
      const done = () => { clearTimeout(timer); signal.removeEventListener('abort', done); resolve(); };
      const timer = setTimeout(done, 1000);
      signal.addEventListener('abort', done, { once: true });
    });
    if (signal.aborted) break;
    try {
      const probeSignal = AbortSignal.any([signal, AbortSignal.timeout(10_000)]);
      const settings = await getSettings({ ...client, signal: probeSignal });
      if (settings.data && settings.data.instance_id !== current.data.instance_id) {
        await refresh(probeSignal);
        return;
      }
    } catch { /* The daemon is draining or starting. */ }
  }
}
