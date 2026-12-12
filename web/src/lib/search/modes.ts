import { Setting } from '@kenn-io/kit-ui';
import type { ExploreSearchMode } from '../explore/models';
import type { SearchCoverageResponse as GeneratedSearchCoverageResponse } from '../api/generated/models';

export type SearchCoverageValue = GeneratedSearchCoverageResponse;
export type SearchCoverageStatus = SearchCoverageValue['status'];
export type SearchCoverageAction = SearchCoverageValue['actions'][number];

const SEARCH_COVERAGE_STATUSES = new Set<SearchCoverageStatus>([
  'disabled',
  'initializing',
  'stale',
  'incomplete',
  'unavailable',
  'ready',
]);
const SEARCH_COVERAGE_ACTIONS = new Set<SearchCoverageAction>(['retry', 'build_index']);

export function parseSearchCoverage(value: unknown): SearchCoverageValue | undefined {
  if (typeof value !== 'object' || value === null) return undefined;
  const candidate = value as Partial<SearchCoverageValue>;
  if (
    typeof candidate.status !== 'string' ||
    !SEARCH_COVERAGE_STATUSES.has(candidate.status as SearchCoverageStatus) ||
    typeof candidate.eligible_count !== 'number' ||
    !Number.isInteger(candidate.eligible_count) ||
    typeof candidate.embedded_count !== 'number' ||
    !Number.isInteger(candidate.embedded_count) ||
    typeof candidate.percentage !== 'number' ||
    !Number.isFinite(candidate.percentage) ||
    typeof candidate.cache_revision !== 'string' ||
    !Array.isArray(candidate.actions) ||
    !candidate.actions.every(
      (action) => typeof action === 'string' && SEARCH_COVERAGE_ACTIONS.has(action as SearchCoverageAction),
    ) ||
    (candidate.vector_generation !== undefined &&
      (typeof candidate.vector_generation !== 'number' || !Number.isInteger(candidate.vector_generation))) ||
    (candidate.vector_fingerprint !== undefined && typeof candidate.vector_fingerprint !== 'string') ||
    (candidate.detail !== undefined && typeof candidate.detail !== 'string')
  )
    return undefined;
  return candidate as SearchCoverageValue;
}

export type SearchModeStorage = Pick<Storage, 'getItem' | 'setItem'>;

export const SEARCH_MODE_PREFERENCE_KEY = 'msgvault-search-mode';
export const SEARCH_MODES: readonly ExploreSearchMode[] = ['full_text', 'semantic', 'hybrid'];

export function availableSearchModeStorage(): SearchModeStorage | null {
  return {
    getItem: (key) => new Setting<ExploreSearchMode | undefined>(key, undefined, { parse: parseSearchMode }).value ?? null,
    setItem: (key, value) => {
      const mode = parseSearchMode(value);
      if (mode) new Setting<ExploreSearchMode | undefined>(key, undefined, { parse: parseSearchMode }).set(mode);
    }
  };
}

export function parseSearchMode(value: unknown): ExploreSearchMode | undefined {
  return SEARCH_MODES.includes(value as ExploreSearchMode) ? (value as ExploreSearchMode) : undefined;
}

export function loadRememberedSearchMode(storage: SearchModeStorage | null): ExploreSearchMode | undefined {
  try {
    return parseSearchMode(storage?.getItem(SEARCH_MODE_PREFERENCE_KEY));
  } catch {
    return undefined;
  }
}

export function rememberSearchMode(mode: ExploreSearchMode, storage: SearchModeStorage | null): void {
  try {
    storage?.setItem(SEARCH_MODE_PREFERENCE_KEY, mode);
  } catch {
    // Storage may be disabled. URL state remains authoritative for this view.
  }
}

export function resolveInitialSearchMode(
  explicitURLMode: ExploreSearchMode | undefined,
  storage: SearchModeStorage | null,
  configuredDefault?: ExploreSearchMode,
): ExploreSearchMode {
  return explicitURLMode ?? loadRememberedSearchMode(storage) ?? configuredDefault ?? 'full_text';
}

export function explicitSearchModeFromURL(search: string, parameter = 'explore'): ExploreSearchMode | undefined {
  const parameters = new URLSearchParams(search.startsWith('?') ? search.slice(1) : search);
  if (parameters.has('mode')) return parseSearchMode(parameters.get('mode'));
  const encoded = parameters.get(parameter);
  if (encoded === null) return undefined;
  try {
    const value = JSON.parse(encoded) as { searchMode?: unknown };
    return parseSearchMode(value.searchMode);
  } catch {
    return undefined;
  }
}

interface LexicalCountKeyInput {
  query: string;
  canonicalQueryHash?: string;
  cacheRevision: string;
  lexicalRevision: string;
  rowKeys: string[];
  predicateFingerprint?: string;
}

interface LexicalCountEntry {
  counts: Record<string, number>;
  revision: string;
}

function canonicalQuery(query: string): string {
  const tokens = query.trim().match(/"(?:\\.|[^"\\])*"|\S+/g) ?? [];
  return tokens
    .map((token) => token.replace(/\s+/g, ' '))
    .sort()
    .join(' ');
}

export class VisibleLexicalCountCache {
  private readonly entries = new Map<string, LexicalCountEntry>();
  private activeRevision = '';

  constructor(private readonly maximum = 128) {}

  get size(): number {
    return this.entries.size;
  }

  key(input: LexicalCountKeyInput): string {
    return JSON.stringify([
      input.canonicalQueryHash ?? canonicalQuery(input.query),
      input.cacheRevision,
      input.lexicalRevision,
      input.predicateFingerprint ?? '',
      [...new Set(input.rowKeys)].sort(),
    ]);
  }

  get(key: string): Record<string, number> | undefined {
    const entry = this.entries.get(key);
    if (!entry) return undefined;
    this.entries.delete(key);
    this.entries.set(key, entry);
    return { ...entry.counts };
  }

  set(key: string, counts: Record<string, number>, revision = this.activeRevision): void {
    if (this.entries.has(key)) this.entries.delete(key);
    while (this.entries.size >= this.maximum) {
      const oldest = this.entries.keys().next().value as string | undefined;
      if (oldest === undefined) break;
      this.entries.delete(oldest);
    }
    this.entries.set(key, { counts: { ...counts }, revision });
  }

  invalidateRevision(revision: string): void {
    if (this.activeRevision === revision) return;
    this.activeRevision = revision;
    for (const [key, entry] of this.entries) {
      if (entry.revision !== revision) this.entries.delete(key);
    }
  }
}

export function staleSearchMessage(detail: string | undefined): string {
  if (detail?.endsWith('retry in a moment for the recovery step')) return 'Search recovery is still being checked. Retry in a moment.';
  if (detail?.endsWith('fix [vector.embed.scope] accounts and restart the daemon')) return 'Check the embedding account scope in Settings and restart.';
  if (detail?.includes('the configured embedding scope now resolves to ')) return 'The embedding account scope changed. Restart, then rebuild the search index if the new scope is intended.';
  if (detail?.includes('if this is a one-off account-scoped generation')) return 'Check the embedding account scope in Settings and restart, or rebuild the search index.';
  return detail?.endsWith('to search with them')
    ? 'Search by meaning needs a restart to use your saved settings.'
    : 'The search index needs rebuilding.';
}
