import { fireEvent, render, screen } from '@testing-library/svelte';
import { expect, it, vi } from 'vitest';

import type { JobsStore } from '../../jobs/jobs.svelte';
import SyncStatusMenu from './SyncStatusMenu.svelte';

it('retries a failed job status refresh and keeps the menu open', async () => {
  const refresh = vi.fn(async () => undefined);
  const store = { items: [], loaded: true, health: 'unavailable', error: 'Unable to refresh all job status.', refresh } as unknown as JobsStore;
  render(SyncStatusMenu, { store, collapsed: false, onOpen: vi.fn(), onPastRuns: vi.fn() });
  await fireEvent.click(screen.getByRole('button', { name: /Sync status/ }));
  await fireEvent.click(screen.getByRole('menuitem', { name: 'Retry' }));
  expect(refresh).toHaveBeenLastCalledWith(true);
  expect(screen.getByRole('menuitem', { name: 'Retry' })).toBeDefined();
});
