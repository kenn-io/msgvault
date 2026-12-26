import { getContext, onDestroy, setContext } from 'svelte';
import { getVisualAttachmentStatus } from '../api/generated/api/api';
import type { APIClient } from '../api/client';
import { IntegrationReadiness } from '../kata/kata-ready.svelte';

export const visualReadinessKey = Symbol('visual-readiness');
export class VisualReadiness extends IntegrationReadiness {
  // The built-in model: searching before an index is active starts its setup.
  local = $state(false);
  // Built-in, no active index, and no search on this page has reported on the models yet.
  downloadUnannounced = $state(false);

  constructor(client: APIClient) {
    let setLocal: (indexed: boolean) => void = () => undefined;
    super(async signal => {
      // A 503 also covers daemon initialization, so it stays inconclusive.
      const { data, response } = await getVisualAttachmentStatus({ ...client, signal });
      if (!response.ok) return undefined;
      // A retired index waits for a daemon restart, so a search can't start setup.
      if (data?.local && data.generation?.state !== 'retired') {
        setLocal(data.generation?.state === 'active');
        return true;
      }
      return data?.generation?.state === 'active' && data.generation.consented ? true : undefined;
    });
    setLocal = indexed => { this.local = true; this.downloadUnannounced = !indexed; };
  }
}

export function provideVisualReadiness(client: APIClient): VisualReadiness {
  const readiness = new VisualReadiness(client);
  onDestroy(() => readiness.dispose());
  return setContext(visualReadinessKey, readiness);
}
export function visualReadiness(): VisualReadiness | undefined {
  return getContext<VisualReadiness | undefined>(visualReadinessKey);
}
