import { render } from '@testing-library/svelte';
import { expect, it, vi } from 'vitest';
import { createAPIClient } from '../api/client';
import VisualReadiness from './VisualReadiness.test-support.svelte';

it.each([
  { name: 'active generation without consent', body: { generation: { state: 'active', consented: false } }, ready: false },
  { name: 'inactive generation', body: { generation: { state: 'building', consented: true } }, ready: false },
  { name: 'active consented generation', body: { generation: { state: 'active', consented: true } }, ready: true },
  { name: 'built-in model with a building index', body: { local: true, generation: { state: 'building', consented: false } }, ready: true },
  { name: 'built-in model with an active index', body: { local: true, generation: { state: 'active', consented: true } }, ready: true },
  { name: 'built-in model with a retired index', body: { local: true, generation: { state: 'retired', consented: false } }, ready: false, local: false },
  { name: 'hosted model with a building index', body: { local: false, generation: { state: 'building', consented: true } }, ready: false },
])('reports visual search readiness as $ready for $name', async ({ body, ready, local = body.local === true }) => {
  vi.useFakeTimers();
  const fetchFn = vi.fn<typeof fetch>(async () => Response.json(body));
  const view = render(VisualReadiness, { client: createAPIClient(fetchFn) });
  try {
    await vi.advanceTimersByTimeAsync(0);
    expect(view.container.textContent).toContain(`Ready: ${ready}`);
    expect(view.container.textContent).toContain(`Local: ${local}`);
    expect(view.container.textContent).toContain(`Download unannounced: ${local && body.generation?.state !== 'active'}`);
  } finally {
    view.unmount();
    vi.useRealTimers();
  }
});
