import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { describe, expect, it, vi } from 'vitest';

import SearchCoverage from './SearchCoverage.svelte';
import type { SearchCoverageValue } from '../../search/modes';

const base: SearchCoverageValue = {
  eligible_count: 12_430, embedded_count: 10_441, percentage: 84,
  cache_revision: 'cache-1', actions: [], status: 'incomplete'
};

describe('SearchCoverage', () => {
  it.each([
    ['disabled', 'Semantic search is disabled'],
    ['initializing', 'Semantic index is initializing'],
    ['stale', 'Semantic search is unavailable; check the index'],
    ['incomplete', 'Semantic index: 84% of 12,430 items'],
    ['unavailable', 'Semantic index is unavailable'],
    ['ready', 'Semantic index: 100% of 12,430 items']
  ] as const)('renders honest %s copy', (status, copy) => {
    render(SearchCoverage, {
      props: {
        coverage: {
          ...base,
          status,
          embedded_count: status === 'ready' ? 12_430 : base.embedded_count,
          percentage: status === 'ready' ? 100 : base.percentage
        }
      }
    });
    expect(screen.getByRole('status').textContent).toContain(copy);
  });

  it('states that semantic-only results exclude unembedded content', () => {
    render(SearchCoverage, { props: { requestedMode: 'semantic', coverage: { ...base, status: 'incomplete' } } });
    expect(screen.getByRole('status').textContent).toContain("Items not yet prepared for semantic search won't appear");
  });

  it('offers only daemon-supported actions', async () => {
    const onaction = vi.fn();
    render(SearchCoverage, {
      props: { coverage: { ...base, status: 'unavailable', actions: ['retry'] }, onaction }
    });

    expect(screen.queryByRole('button', { name: 'Build index' })).toBeNull();
    await fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(onaction).toHaveBeenCalledWith('retry');
  });

  it('says finished work is kept before building an unavailable index', async () => {
    const onaction = vi.fn();
    render(SearchCoverage, {
      props: { coverage: { ...base, status: 'unavailable', actions: ['build_index'] }, onaction }
    });

    await fireEvent.click(screen.getByRole('button', { name: 'Build index' }));
    expect(screen.getByText("Build the semantic index? Any finished work is kept if your settings and account scope still match.")).toBeDefined();
    expect(screen.queryByText(/full rebuild/i)).toBeNull();
    await fireEvent.click(screen.getByRole('button', { name: 'Confirm build' }));
    expect(onaction).toHaveBeenCalledExactlyOnceWith('build_index');
  });

  it('disables Build index while the build it started is pending', async () => {
    let finish!: () => void;
    const onaction = vi.fn(() => new Promise<void>(resolve => { finish = resolve; }));
    render(SearchCoverage, {
      props: { coverage: { ...base, status: 'unavailable', actions: ['build_index'] }, onaction }
    });
    const button = () => screen.getByRole('button', { name: 'Build index' });

    await fireEvent.click(button());
    await fireEvent.click(screen.getByRole('button', { name: 'Confirm build' }));
    expect(button()).toHaveProperty('disabled', true);
    finish();
    await waitFor(() => expect(button()).toHaveProperty('disabled', false));
  });

  it('requires explicit confirmation before requesting a full rebuild', async () => {
    const onaction = vi.fn();
    render(SearchCoverage, {
      props: { coverage: { ...base, status: 'stale', actions: ['build_index'] }, onaction }
    });

    await fireEvent.click(screen.getByRole('button', { name: 'Build index' }));
    expect(onaction).not.toHaveBeenCalled();
    expect(screen.getByText('Start a full rebuild of the semantic index?')).toBeDefined();

    await fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
    expect(onaction).not.toHaveBeenCalled();
    expect(screen.queryByRole('button', { name: 'Confirm full rebuild' })).toBeNull();

    await fireEvent.click(screen.getByRole('button', { name: 'Build index' }));
    await fireEvent.click(screen.getByRole('button', { name: 'Confirm full rebuild' }));
    expect(onaction).toHaveBeenCalledOnce();
    expect(onaction).toHaveBeenCalledWith('build_index');
  });
});

it.each([
  { detail: 'embedding scope account missing; fix [vector.embed.scope] accounts and restart the daemon', message: 'Check the embedding account scope in Settings and restart.' },
  { detail: 'if this is a one-off account-scoped generation, set matching [vector.embed.scope] accounts and restart the daemon; otherwise run `msgvault embeddings build --full-rebuild` to rebuild', message: 'Check the embedding account scope in Settings and restart, or rebuild the search index.' },
  { detail: 'the embedding settings in config.toml changed after the daemon started; run `msgvault daemon restart` to search with them', message: 'Search by meaning needs a restart to use your saved settings.' },
  { detail: 'the configured embedding scope now resolves to "src-9" but vector search was initialized with "src-7"; restart the daemon to reinitialize, then run `msgvault embeddings build --full-rebuild` if the new scope is intended', message: 'The embedding account scope changed. Restart, then rebuild the search index if the new scope is intended.' },
  { detail: 'the vector index is stale; the daemon could not yet check whether a restart or a rebuild fixes this; retry in a moment for the recovery step', message: 'Search recovery is still being checked. Retry in a moment.' },
  { detail: 'the vector index is stale; update msgvault to use the current search index', message: 'Update msgvault to use this search index.' },
])('shows the server recovery choice for stale search: $message', ({ detail, message }) => {
  render(SearchCoverage, { coverage: { ...base, status: 'stale', detail } });
  expect(screen.getByText(message)).toBeDefined();
  expect(screen.queryByText(detail)).toBeNull();
});
