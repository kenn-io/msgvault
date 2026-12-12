import type { SearchByMeaningState, SearchByMeaningLabels } from '@kenn-io/kit-ui';
import type { EmbeddingStatus, LocalEmbeddingsStatus } from '../api/generated/models';

export function localSearchState(status: LocalEmbeddingsStatus, embedding?: EmbeddingStatus): SearchByMeaningState {
  if (status.phase === 'downloading' || (status.running && status.phase === 'idle')) return { kind: 'downloading', doneBytes: status.done_bytes, totalBytes: status.total_bytes || status.download_bytes };
  if (status.phase === 'indexing') {
    // Until the daemon starts the new index, the counts describe the old one that still serves.
    const old = status.upgrade && embedding?.generation.state === 'active';
    return {
      kind: 'indexing', done: old ? 0 : Number(embedding?.current) || 0, total: Number(embedding?.eligible) || 0,
      ...(!old && embedding?.eta_seconds ? { etaMs: Number(embedding.eta_seconds) * 1000 } : {}),
    };
  }
  if (status.enabled && status.upgrade) return { kind: 'ollama-other', itemCount: Number(embedding?.eligible) || 0, rebuildMs: 0 };
  if (status.enabled) return { kind: status.provider === 'ollama' ? 'ollama' : 'on' };
  if (status.provider === 'ollama' || status.download_bytes === 0) return { kind: 'downloaded' };
  return { kind: 'off', downloadBytes: status.download_bytes, ...(status.host ? { host: status.host } : {}) };
}

export function localSearchLabels(status: LocalEmbeddingsStatus): Partial<SearchByMeaningLabels> {
  const where = status.host ? ` on ${status.host}` : '';
  const downloaded = status.provider === 'ollama' ? `Uses Ollama${where}` : where && `Already${where}`;
  return {
    ...(status.running && status.phase === 'idle' ? { downloading: 'Preparing' } : {}),
    ...(!status.enabled && downloaded ? { downloaded } : {}),
    ...(status.provider === 'server' && status.server ? { on: `On · ${serverName(status.server)}` } : {}),
    ...(status.enabled && status.upgrade ? {
      ollama: 'On',
      rebuild: 'A smaller built-in model is ready. Switching downloads it and rebuilds the index for {count} {items}; keyword search works meanwhile',
      useBuiltIn: 'Switch',
    } : {}),
    keepsIndex: '',
  };
}

// serverName shortens a named server's host and route, such as
// 127.0.0.1:4600/api/v1/servers/alpha, to its name, and keeps any other server's host and path.
function serverName(server: string): string {
  return /\/servers\/([^/]+)$/.exec(server)?.[1] ?? server;
}

export function sentence(message: string): string {
  return message && !/[.!?]$/.test(message) ? `${message}.` : message;
}
