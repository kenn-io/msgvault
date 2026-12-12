import { describe, expect, it } from 'vitest';
import type { SearchByMeaningState, SearchByMeaningLabels } from '@kenn-io/kit-ui';
import type { LocalEmbeddingsStatus } from '../api/generated/models';
import { embeddingStatus } from '../../test/operations';
import { localSearchLabels, localSearchState } from './local-embeddings';

const off: LocalEmbeddingsStatus = { host: 'archive.example.test', enabled: false, provider: '', phase: 'idle', done_bytes: 0, total_bytes: 0, download_bytes: 290000000 };

describe('local search row', () => {
  it.each<{ name: string; status: LocalEmbeddingsStatus; state: SearchByMeaningState; labels?: Partial<SearchByMeaningLabels> }>([
    { name: 'off on another machine', status: off, state: { kind: 'off', downloadBytes: 290000000, host: 'archive.example.test' } },
    { name: 'off on this machine', status: { ...off, host: '' }, state: { kind: 'off', downloadBytes: 290000000 } },
    { name: 'downloaded on this machine', labels: { downloaded: undefined }, status: { ...off, host: '', download_bytes: 0 }, state: { kind: 'downloaded' } },
    { name: 'downloaded', labels: { downloaded: 'Already on archive.example.test' }, status: { ...off, download_bytes: 0 }, state: { kind: 'downloaded' } },
    { name: 'Ollama not set up', labels: { downloaded: 'Uses Ollama on archive.example.test' }, status: { ...off, provider: 'ollama' }, state: { kind: 'downloaded' } },
    { name: 'Ollama', labels: { keepsIndex: '' }, status: { ...off, enabled: true, provider: 'ollama' }, state: { kind: 'ollama' } },
    { name: 'custom path on a shared host', labels: { on: 'On · embed.example.test/team-a' }, status: { ...off, enabled: true, provider: 'server', server: 'embed.example.test/team-a', download_bytes: 0 }, state: { kind: 'on' } },
    { name: 'one of several servers on a host', labels: { on: 'On · alpha' }, status: { ...off, enabled: true, provider: 'server', server: 'embed.example.test:4600/api/v1/servers/alpha', download_bytes: 0 }, state: { kind: 'on' } },
    { name: 'built-in Nomic with a smaller model ready', labels: { ollama: 'On', useBuiltIn: 'Switch' }, status: { ...off, enabled: true, provider: 'builtin', download_bytes: 45000000, upgrade: true }, state: { kind: 'ollama-other', itemCount: 10, rebuildMs: 0 } },
    { name: 'on', status: { ...off, enabled: true, provider: 'builtin', download_bytes: 0 }, state: { kind: 'on' } },
    { name: 'waiting for setup', labels: { downloading: 'Preparing' }, status: { ...off, running: true }, state: { kind: 'downloading', doneBytes: 0, totalBytes: 290000000 } },
    { name: 'downloading', labels: { downloading: undefined }, status: { ...off, phase: 'downloading', running: true, done_bytes: 1000000, total_bytes: 290000000 }, state: { kind: 'downloading', doneBytes: 1000000, totalBytes: 290000000 } },
    { name: 'indexing', status: { ...off, enabled: true, provider: 'builtin', download_bytes: 0, running: true, phase: 'indexing' }, state: { kind: 'indexing', done: 0, total: 10 } },
  ])('$name', ({ status, state, labels: expectedLabels }) => {
    expect(localSearchState(status, embeddingStatus)).toEqual(state);
    const labels = localSearchLabels(status);
    for (const key of Object.keys(expectedLabels ?? {}) as (keyof SearchByMeaningLabels)[]) expect(labels[key]).toBe(expectedLabels![key]);
  });
});

describe('indexing progress during a switch', () => {
  const switching: LocalEmbeddingsStatus = { ...off, enabled: true, provider: 'builtin', download_bytes: 0, running: true, phase: 'indexing', upgrade: true };
  const oldIndex = { ...embeddingStatus, current: 600, eligible: 600, pending: 0, eta_seconds: 12 };

  it('does not show the old index as progress of the new one', () => {
    expect(localSearchState(switching, oldIndex)).toEqual({ kind: 'indexing', done: 0, total: 600 });
  });

  it('shows the new index once it is being built', () => {
    const building = { ...oldIndex, current: 168, generation: { ...oldIndex.generation, id: 2, state: 'building' } };
    expect(localSearchState(switching, building)).toEqual({ kind: 'indexing', done: 168, total: 600, etaMs: 12000 });
  });

  it('shows an index that already serves as progress outside a switch', () => {
    expect(localSearchState({ ...switching, upgrade: false }, oldIndex)).toEqual({ kind: 'indexing', done: 600, total: 600, etaMs: 12000 });
  });
});

describe('built-in search with no index', () => {
  const noIndex: LocalEmbeddingsStatus = { ...off, enabled: true, provider: 'builtin', download_bytes: 0, needs_index: true };

  it('offers Build index, or Retry once an unfinished index exists', () => {
    expect(localSearchState(noIndex, embeddingStatus)).toEqual({ kind: 'ollama-other', itemCount: 10, rebuildMs: 0 });
    expect(localSearchLabels(noIndex, embeddingStatus).useBuiltIn).toBe('Build index');
    expect(localSearchLabels(noIndex, { ...embeddingStatus, generation: { ...embeddingStatus.generation, state: 'building' } }).useBuiltIn).toBe('Retry');
    expect(localSearchLabels(noIndex, embeddingStatus).rebuild).toContain('isn’t built yet');
  });

  it('leaves a running or queued build alone', () => {
    for (const state of ['running', 'queued']) {
      const busy = { ...embeddingStatus, job: { ...embeddingStatus.job, state } };
      expect(localSearchState(noIndex, busy)).toEqual({ kind: 'indexing', done: busy.current, total: busy.eligible, ...(busy.eta_seconds ? { etaMs: busy.eta_seconds * 1000 } : {}) });
      expect(localSearchLabels(noIndex, busy).useBuiltIn).toBeUndefined();
    }
  });

  it('keeps the Nomic notice for a switch', () => {
    expect(localSearchLabels({ ...noIndex, needs_index: false, upgrade: true }, embeddingStatus).rebuild).toContain('smaller built-in model');
  });

  it('renders progress without generation data', () => {
    const { generation: _generation, ...bare } = embeddingStatus;
    expect(localSearchState({ ...noIndex, phase: 'indexing', running: true, upgrade: true }, bare as typeof embeddingStatus)).toEqual({ kind: 'indexing', done: 0, total: 10 });
  });
});
