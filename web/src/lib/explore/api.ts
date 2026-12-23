import { requireCompletedCLIRun } from '../api/cli-run';
import { runCLI as generatedRunCLI } from '../api/generated/api/api';
import {
  getDomainTimeline,
  getParticipantTimeline,
  countExploreMatches as generatedCountExploreMatches,
  explore as generatedExplore,
  exploreGroups as generatedExploreGroups,
  getSearchCoverage as generatedGetSearchCoverage,
  groupFiles as generatedGroupFiles,
  listExploreFiles as generatedListExploreFiles,
} from '../api/generated/exploration/exploration';
import type { APIClient } from '../api/client';
import type {
  ExploreCacheUnavailable,
  ExploreFilter,
  ExploreFilesLoadResult,
  ExploreFilesResponse,
  ExploreRequestGroupDimension,
  ExploreGroupLoadResult,
  ExploreGroupsPredicate,
  ExploreGroupsResponse,
  ExploreLoadResult,
  ExplorePredicate,
  ExploreResponse,
  ExploreResult,
  FileGroupsResponse,
  FileMIMEFamily,
} from './models';
import {
  parseSearchCoverage,
  type SearchCoverageAction,
  type SearchCoverageStatus,
  type SearchCoverageValue,
} from '../search/modes';
export interface VisibleLexicalCounts {
  counts: Record<string, number>;
  cacheRevision: string;
  lexicalRevision: string;
  canonicalQueryHash: string;
}
function isCacheUnavailable(value: unknown): value is ExploreCacheUnavailable {
  if (typeof value !== 'object' || value === null) return false;
  const candidate = value as Partial<ExploreCacheUnavailable>;
  return (
    typeof candidate.error === 'string' &&
    typeof candidate.message === 'string' &&
    typeof candidate.readiness === 'string' &&
    typeof candidate.recovery_action === 'string'
  );
}
function normalize(data: ExploreResponse): ExploreResult {
  return {
    rows: data.rows,
    warnings: data.warnings,
    totalCount: data.total_count,
    cacheRevision: data.cache_revision,
    searchProvenance: data.search_provenance,
    candidateSnapshotId: data.candidate_snapshot_id,
    candidatePoolSaturated: data.candidate_pool_saturated ?? false,
    searchDeletionScope: data.search_deletion_scope,
    nextCursor: data.next_cursor,
  };
}
function normalizeGroups(data: ExploreGroupsResponse | FileGroupsResponse): Extract<
  ExploreGroupLoadResult,
  {
    status: 'ready';
  }
>['result'] {
  // File-group responses never declare a deletion scope; on the union that
  // access widens to unknown, so keep only the declared string form.
  const scope = data.search_deletion_scope;
  const warnings = 'warnings' in data ? data.warnings : undefined;
  return {
    rows: data.rows,
    overview: (data as ExploreGroupsResponse).overview,
    warnings: Array.isArray(warnings) ? warnings : undefined,
    totalCount: data.total_count,
    cacheRevision: data.cache_revision,
    searchProvenance: data.search_provenance,
    candidateSnapshotId: data.candidate_snapshot_id,
    searchDeletionScope: typeof scope === 'string' ? scope : undefined,
    nextCursor: data.next_cursor,
  };
}
function normalizeFiles(data: ExploreFilesResponse): Extract<
  ExploreFilesLoadResult,
  {
    status: 'ready';
  }
>['result'] {
  return {
    files: data.files,
    totalCount: data.total_count,
    cacheRevision: data.cache_revision,
    searchProvenance: data.search_provenance,
    candidateSnapshotId: data.candidate_snapshot_id,
    searchDeletionScope: data.search_deletion_scope,
    nextCursor: data.next_cursor,
  };
}
export function refreshPending(response: Response): boolean {
  return response.headers.get('X-Msgvault-Analytics-Refresh') === 'pending';
}
/** The engine that served `response`, which a refresh watch compares against. */
export function servedEngine(response: Response): string | undefined {
  return response.headers.get('X-Msgvault-Analytics-Engine') ?? undefined;
}
function messageFor(error: unknown, status: number): string {
  return typeof error === 'object' && error !== null && 'message' in error
    ? String(error.message)
    : `Exploration request failed (${status})`;
}
function retryDelay(signal?: AbortSignal): Promise<void> {
  signal?.throwIfAborted();
  return new Promise((resolve, reject) => {
    const timer = setTimeout(() => {
      signal?.removeEventListener('abort', abort);
      resolve();
    }, 1000);
    function abort() {
      clearTimeout(timer);
      reject(signal?.reason);
    }
    signal?.addEventListener('abort', abort, { once: true });
  });
}
export class ExploreAPIError extends Error {
  readonly code: string | undefined;
  /** False when `message` is a stand-in for a body that carried none. */
  readonly explained: boolean;
  constructor(readonly status: number, error: unknown) {
    super(messageFor(error, status));
    this.explained = typeof error === 'object' && error !== null && 'message' in error && Boolean(error.message);
    this.code = typeof error === 'object' && error !== null && 'error' in error && typeof error.error === 'string'
      ? error.error : undefined;
  }
}
export interface ExploreAPI {
  explore(predicate: ExplorePredicate, signal?: AbortSignal): Promise<ExploreLoadResult>;
  groups(
    predicate: ExploreGroupsPredicate,
    dimension: ExploreRequestGroupDimension,
    signal?: AbortSignal,
  ): Promise<ExploreGroupLoadResult>;
  fileGroups(
    predicate: ExplorePredicate,
    filenameQuery: string,
    mimeFamilies: FileMIMEFamily[],
    dimension: ExploreRequestGroupDimension,
    signal?: AbortSignal,
  ): Promise<ExploreGroupLoadResult>;
  files(predicate: ExplorePredicate, signal?: AbortSignal): Promise<ExploreFilesLoadResult>;
  coverage(filters: ExploreFilter[], signal?: AbortSignal): Promise<SearchCoverageValue>;
  matchCounts(predicate: ExplorePredicate, rowKeys: string[], signal?: AbortSignal): Promise<VisibleLexicalCounts>;
  runCoverageAction(action: SearchCoverageAction, status: SearchCoverageStatus, signal?: AbortSignal): Promise<void>;
}
export type TimelineScope = { kind: 'person'; id: number } | { kind: 'domain'; domain: string };
export function createExploreAPI(client: APIClient, scope?: TimelineScope): ExploreAPI {
  return {
    async explore(predicate, signal) {
      const options = { ...client, signal };
      for (let attempt = 1; ; attempt++) {
        const { data, error, response } = await (scope?.kind === 'person'
          ? getParticipantTimeline({ id: scope.id }, predicate, options)
          : scope?.kind === 'domain'
            ? getDomainTimeline({ domain: scope.domain }, predicate, options)
            : generatedExplore(predicate, options));
        if (data) return { status: 'ready', result: normalize(data), refreshPending: refreshPending(response), servedEngine: servedEngine(response) };
        if (response.status === 503 && isCacheUnavailable(error)) {
          return { status: 'unavailable', unavailable: error };
        }
        if (attempt < 10 && response.status === 503 && response.headers.get('X-Msgvault-Archive-Upgrade') === 'pending' && typeof error === 'object' && error !== null && 'error' in error && error.error === 'query_timeout') {
          await retryDelay(signal);
          continue;
        }
        throw new ExploreAPIError(response.status, error);
      }
    },
    async groups(predicate, dimension, signal) {
      const body = {
        ...(predicate.cursor ? { cursor: predicate.cursor } : {}),
        ...(predicate.filters ? { filters: predicate.filters } : {}),
        ...(predicate.query ? { query: predicate.query, search_mode: predicate.search_mode } : {}),
        ...(predicate.group_key ? { group_key: predicate.group_key } : {}),
        ...('sent_only' in predicate ? { sent_only: Boolean(predicate.sent_only) } : {}),
        timezone: predicate.timezone ?? (dimension === 'day' ? undefined : Intl.DateTimeFormat().resolvedOptions().timeZone),
        grouping: [dimension],
        ...(['year', 'month'].includes(dimension) ? { sort: [{ field: 'key' as const, direction: 'desc' as const }] } : {}),
        limit: predicate.limit,
        presentation: 'table' as const,
      };
      const { data, error, response } = await generatedExploreGroups(body, {
        ...client,
        signal,
      });
      if (data) return { status: 'ready', result: normalizeGroups(data), refreshPending: refreshPending(response), servedEngine: servedEngine(response) };
      if (response.status === 503 && isCacheUnavailable(error)) {
        return { status: 'unavailable', unavailable: error };
      }
      throw new ExploreAPIError(response.status, error);
    },
    async fileGroups(predicate, filenameQuery, mimeFamilies, dimension, signal) {
      const { cursor, ...context } = predicate;
      const { data, error, response } = await generatedGroupFiles(
        {
          predicate: context,
          ...(filenameQuery ? { filename_query: filenameQuery } : {}),
          ...(mimeFamilies.length ? { mime_families: mimeFamilies } : {}),
          grouping: [dimension],
          ...(['year', 'month'].includes(dimension) ? { sort: [{ field: 'key' as const, direction: 'desc' as const }] } : {}),
          limit: predicate.limit,
          ...(cursor ? { cursor } : {}),
        },
        {
          ...client,
          signal,
        },
      );
      if (data) return { status: 'ready', result: normalizeGroups(data), refreshPending: refreshPending(response), servedEngine: servedEngine(response) };
      if (response.status === 503 && isCacheUnavailable(error)) {
        return { status: 'unavailable', unavailable: error };
      }
      throw new ExploreAPIError(response.status, error);
    },
    async files(predicate, signal) {
      const { cursor, ...context } = predicate;
      const { data, error, response } = await generatedListExploreFiles(
        { predicate: context, limit: 100, ...(cursor ? { cursor } : {}) },
        {
          ...client,
          signal,
        },
      );
      if (data) return { status: 'ready', result: normalizeFiles(data) };
      if (response.status === 503 && isCacheUnavailable(error)) {
        return { status: 'unavailable', unavailable: error };
      }
      throw new ExploreAPIError(response.status, error);
    },
    async coverage(filters, signal) {
      const { data, error, response } = await generatedGetSearchCoverage(
        { filters },
        {
          ...client,
          signal,
        },
      );
      const coverage = parseSearchCoverage(data);
      if (coverage) return coverage;
      if (data) throw new Error('Semantic coverage response is incompatible with this browser');
      if (response.status === 503 && isCacheUnavailable(error) && error.readiness === 'building') {
        return {
          eligible_count: 0,
          embedded_count: 0,
          percentage: 0,
          cache_revision: '',
          status: 'initializing',
          detail: error.message,
          actions: [],
        };
      }
      throw new Error(messageFor(error, response.status));
    },
    async matchCounts(predicate, rowKeys, signal) {
      const { data, error, response } = await generatedCountExploreMatches(
        { predicate, row_keys: rowKeys },
        {
          ...client,
          signal,
        },
      );
      if (!data) throw new Error(messageFor(error, response.status));
      return {
        counts: Object.fromEntries(data.counts.map((entry) => [entry.row_key, entry.count])),
        cacheRevision: data.cache_revision,
        lexicalRevision: data.lexical_index_revision,
        canonicalQueryHash: data.canonical_query_hash,
      };
    },
    async runCoverageAction(action, status, signal) {
      if (action === 'retry') return;
      // Another tab may have finished the first build since coverage was loaded.
      const args = status === 'unavailable'
        ? ['embeddings', 'build', '--yes', '--setup-if-needed', '--backstop']
        : ['embeddings', 'build', '--full-rebuild', '--yes'];
      const { data, error, response } = await generatedRunCLI(
        { args },
        {
          ...client,
          signal,
        },
      );
      if (!response.ok) throw new Error(messageFor(error, response.status));
      requireCompletedCLIRun(data ?? '');
    },
  };
}
