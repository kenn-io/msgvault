import { getContext, onDestroy, setContext } from 'svelte';
import { getVisualAttachmentStatus } from '../api/generated/api/api';
import type { APIClient } from '../api/client';
import { IntegrationReadiness } from '../kata/kata-ready.svelte';

export const visualReadinessKey = Symbol('visual-readiness');
export class VisualReadiness extends IntegrationReadiness {
  // The built-in model: searching before an index is active starts its setup.
  local = $state(false);

  constructor(client: APIClient) {
    let setLocal: () => void = () => undefined;
    super(async signal => {
      // A 503 also covers daemon initialization, so it stays inconclusive.
      const { data, response } = await getVisualAttachmentStatus({ ...client, signal });
      if (!response.ok) return undefined;
      if (data?.local) {
        setLocal();
        return true;
      }
      return data?.generation?.state === 'active' && data.generation.consented ? true : undefined;
    });
    setLocal = () => { this.local = true; };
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
