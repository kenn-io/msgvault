import { tick, untrack } from 'svelte';

import type { APIClient } from '../api/client';
import type {
  EntryRow,
  ExplorePredicate,
  ExploreCacheUnavailable,
  ExploreGroupDimension,
  ExploreGroupResult,
  ExploreGroupRow,
  ExploreResult,
  ExploreSearchMode,
  FileMIMEFamily
} from './models';
import { createExploreAPI, ExploreAPIError, type ExploreAPI, type TimelineScope } from './api';
import { parseAttachmentSelection } from './attachment-authority';
import { watchCacheRefresh } from './refresh-watch';
import { parseArchiveMeetingSelection } from '../meetings/archive-selection';
import { parseRecordingSelection } from '../archive/recording-selection';
import { parseArchiveSelection } from '../archive/selection';
import { parseGroupSelection } from './group-context';
import { END_BULK_PAGES, EXPLORE_BULK_ROWS, LOAD_THROUGH_END_MAX_PAGES } from './paging';
import { canonicalFingerprint, predicateFingerprint } from './selection';
import type { ExploreState } from './state.svelte';

export type PageLoadOutcome =
  | { status: 'advanced' }
  | { status: 'exhausted' }
  | { status: 'failed' | 'aborted' | 'stale' };

/** Cross-cutting seams the loader cannot own itself: `sortNotice` is shared
 * with the Files-shell grouped view and the reverse-sort-attempt message
 * (AppShell), `selection` is a shell-wide object, and grid focus restoration
 * depends on AppShell's `currentGrid()` DOM query (shared across workspaces).
 * The loader calls these at the exact points the original AppShell effect
 * wrote to that shared state, preserving imperative last-write-wins order. */
export interface ExploreLoaderCallbacks {
  isEnabled: () => boolean;
  predicate?: () => ExplorePredicate;
  onPredicateChange: () => void;
  onPagingNotice: (message: string | null) => void;
  onRestorationFocus: () => void;
  onSearchAccepted?: (query: string, mode: ExploreSearchMode, signal: AbortSignal, count?: number) => void;
}

const REPEATED_CURSOR_NOTICE = 'Pagination stopped because the server repeated a cursor without progress.';
const NO_PROGRESS_NOTICE = 'Pagination stopped because the next page made no row progress.';
const REVISION_CHANGED_NOTICE = 'Results changed while loading another page. Reload this view.';
export const END_PAUSE_NOTICE =
  'End paused loading to keep the table responsive; press End again to continue or refine the filters.';
const CACHE_BUILD_RETRY_DELAY_MS = 1_000;
export const ARCHIVE_PROBE_MS = 5_000;

/** Whether the list came straight from the archive because the analytics cache has no messages yet. */
export const servedFromArchive = (cacheRevision: string): boolean => cacheRevision.startsWith('live-');

function samePageAuthority(
  next: Pick<ExploreResult, 'cacheRevision' | 'searchProvenance' | 'candidateSnapshotId'>,
  first: Pick<ExploreResult, 'cacheRevision' | 'searchProvenance' | 'candidateSnapshotId'>
): boolean {
  return next.cacheRevision === first.cacheRevision &&
    canonicalFingerprint(next.searchProvenance) === canonicalFingerprint(first.searchProvenance) &&
    next.candidateSnapshotId === first.candidateSnapshotId;
}

/** What a failed load can report: the HTTP status, or that the server never
 * answered. `explained` means the server's message says what went wrong and
 * can stand as the title; a 500's cannot. */
export type LoadFailure = { code?: number; unreachable: boolean; explained?: boolean; message?: string };

export function loadFailureFrom(cause: unknown): LoadFailure {
  const message = (cause as Partial<Error> | undefined)?.message;
  if (!(cause instanceof ExploreAPIError)) return { message, unreachable: cause instanceof TypeError };
  const explained = cause.explained && cause.code !== undefined && cause.status !== 500;
  return { code: cause.status, message, unreachable: false, explained };
}

/**
 * Owns the Everything workspace's row/group loading: the main
 * per-predicate load, cursor paging (including the End-key drain-to-end),
 * and deep-link restoration walk that pages forward until a durable
 * selection/scroll/active key becomes visible again.
 *
 * The same load path also serves the Files-shell grouped view (AppShell
 * gates on `workspace === 'files' && groupingChain.length > 0` in addition
 * to `workspace === 'everything'`), so this class is shared by both call
 * sites rather than owned exclusively by EverythingWorkspace.
 */
// A message table the shell's reader and Display commands act on.
export type MessagesTable = { state: ExploreState; loader: ExploreLoader; openRow: (row: EntryRow) => void; resultsWidth: number; readingTitle?: string };

export class ExploreLoader {
  rows = $state<EntryRow[]>([]);
  groupRows = $state<ExploreGroupRow[]>([]);
  resultGeneration = $state(0);
  result = $state<ExploreResult>();
  unavailable = $state<ExploreCacheUnavailable>();
  loading = $state(false);
  loadingMore = $state(false);
  error = $state('');
  errorKind = $state<'other' | undefined>();
  errorCode = $state<string | undefined>();
  /** Set beside `error` when a fetch failed. */
  loadFailure = $state<LoadFailure>();
  /** Cursor-page failure. Kept apart from `error` so a failed later page
   * never hides the rows already loaded; while `nextCursor` survived (a
   * transient failure) a retry re-attempts the same page. */
  pageError = $state('');
  nextCursor = $state<string>();
  resultFingerprint = $state('');
  restoring = $state(false);

  private readonly state: ExploreState;
  private readonly api: ExploreAPI;
  private readonly client: APIClient;
  private readonly callbacks: ExploreLoaderCallbacks;
  submitted = $state(false);
  private requestGeneration = 0;
  private requestController: AbortController | undefined;
  private pagePredicate: ReturnType<ExploreState['predicate']> | undefined;
  private pageGrouping: ExploreGroupDimension | undefined;
  private pageGroupsFiles = false;
  private pageKind: 'entries' | 'groups' = 'entries';
  private pageFileFilenameQuery = '';
  private pageFileMIMEFamilies: FileMIMEFamily[] = [];
  private pageAuthority: Pick<ExploreResult, 'cacheRevision' | 'searchProvenance' | 'candidateSnapshotId'> | undefined;
  private pageRequest: Promise<PageLoadOutcome> | undefined;
  private seenCursors = new Set<string>();
  private restorationCycleCompleted = false;
  private selectionFingerprint = '';
  private cacheBuildRetry: ReturnType<typeof setTimeout> | undefined;
  private stopRefreshWatch: (() => void) | undefined;
  private archiveProbe: ReturnType<typeof setTimeout> | undefined;
  private readonly scoped: boolean;
  #retryRevision = $state(0);

  constructor(client: APIClient, state: ExploreState, callbacks: ExploreLoaderCallbacks, scope?: TimelineScope) {
    this.state = state;
    this.client = client;
    this.api = createExploreAPI(client, scope);
    this.scoped = scope !== undefined;
    this.callbacks = callbacks;

    // Declared as a constructor-local (rather than a class field) because a
    // $derived field initializer referencing `this.state` would run before
    // the constructor body above assigns it; TS's field-initializer-order
    // check flags that even though $derived itself is evaluated lazily.
    const requestFingerprint = $derived(predicateFingerprint(this.callbacks.predicate?.() ?? this.state.predicate()));

    $effect(() => {
      if (this.state.peekRestorationEpoch() === undefined) this.restoring = false;
    });

    $effect(() => this.runLoad(requestFingerprint));
  }

  private runLoad(requestFingerprint: string): void {
    const submitted = untrack(() => this.submitted);
    this.submitted = false;
    this.clearCacheBuildRetry();
    clearTimeout(this.archiveProbe);
    const workspace = this.state.current.workspace;
    const restorationEpoch = this.state.restorationEpoch;
    void this.#retryRevision;
    const predicate = untrack(() => this.callbacks.predicate?.() ?? this.state.predicate());
    const fingerprint = requestFingerprint;
    if (fingerprint !== this.selectionFingerprint) {
      untrack(() => this.callbacks.onPredicateChange());
      this.selectionFingerprint = fingerprint;
    }
    const filesGrouping = workspace === 'files' && this.state.current.groupingChain.length > 0;
    const fileFilenameQuery = this.state.current.fileFilenameQuery;
    const fileMIMEFamilies = this.state.current.fileMIMEFamilies;
    if (!this.callbacks.isEnabled() || (workspace !== 'everything' && !filesGrouping)) {
      if (workspace === 'files' && !filesGrouping) this.submitted = submitted;
      this.requestGeneration += 1;
      this.requestController?.abort();
      this.loading = false;
      // Session bootstrap temporarily disables the shell before its first
      // request. Preserve that initial URL restoration until authority is
      // available. Enabled workspaces without their own analytical grid have
      // no row-loading phase, so acknowledge their history epoch here.
      if (this.callbacks.isEnabled() && workspace !== 'files') {
        const epoch = untrack(() => this.state.peekRestorationEpoch());
        if (epoch !== undefined) this.state.acknowledgeRestoration(epoch);
        this.restoring = false;
        this.restorationCycleCompleted = true;
      }
      return;
    }
    this.requestController?.abort();
    this.requestController = new AbortController();
    const controller = this.requestController;
    const generation = ++this.requestGeneration;
    this.resultGeneration = generation;
    this.nextCursor = undefined;
    this.pageAuthority = undefined;
    this.pagePredicate = predicate;
    this.pageGrouping = undefined;
    this.pageGroupsFiles = filesGrouping;
    const grouping = this.state.current.groupingChain;
    this.pageKind = grouping.length > 0 ? 'groups' : 'entries';
    this.pageFileFilenameQuery = fileFilenameQuery;
    this.pageFileMIMEFamilies = fileMIMEFamilies;
    this.pageRequest = undefined;
    this.seenCursors = new Set<string>();
    const restoreEpoch = untrack(() => this.state.peekRestorationEpoch());
    const restoreTargets = restoreEpoch === restorationEpoch ? untrack(() => this.restorationKeys()) : [];
    this.restoring = restoreTargets.length > 0;
    this.loadingMore = false;
    this.loading = true;
    this.error = '';
    this.errorKind = undefined;
    this.errorCode = undefined;
    this.loadFailure = undefined;
    this.pageError = '';
    this.unavailable = undefined;
    // A fresh predicate load must not leave the previous result visible and
    // interactive under the new search/filter state: stale rows would route
    // clicks to the wrong context, and a stale count/authority could be read
    // against the new predicate mid-flight. Clearing here drops the tables
    // into their loading skeletons until the new response lands.
    this.rows = [];
    this.groupRows = [];
    this.result = undefined;
    const request = grouping.length > 0
      ? (filesGrouping
        ? this.api.fileGroups(
          predicate, fileFilenameQuery, fileMIMEFamilies,
          (this.pageGrouping = grouping[0]!), controller.signal
        )
        : this.api.groups(predicate, (this.pageGrouping = grouping[0]!), controller.signal))
      : this.api.explore({ ...predicate, grouping: undefined, presentation: 'table' }, controller.signal);
    void request
      .then((loaded) => {
        if (generation !== this.requestGeneration) return;
        if (loaded.status !== 'unavailable') {
          this.callbacks.onSearchAccepted?.(predicate.query ?? '', predicate.search_mode ?? 'full_text', controller.signal, submitted ? loaded.result.rows.length : undefined);
        }
        if (loaded.status === 'unavailable') {
          this.rows = [];
          this.groupRows = [];
          this.result = undefined;
          this.unavailable = loaded.unavailable;
          if (loaded.unavailable.readiness === 'building') {
            this.cacheBuildRetry = setTimeout(() => {
              this.cacheBuildRetry = undefined;
              if (generation === this.requestGeneration && !controller.signal.aborted) {
                this.submitted = submitted;
                this.#retryRevision += 1;
              }
            }, CACHE_BUILD_RETRY_DELAY_MS);
          }
          return;
        }
        let publishWatched = false;
        if (this.pageKind === 'entries') {
          const entryResult = loaded.result as ExploreResult;
          this.result = entryResult;
          this.rows = entryResult.rows;
          this.groupRows = [];
          this.resultFingerprint = fingerprint;
          this.pageAuthority = entryResult;
          const empty = entryResult.rows.length === 0;
          const archive = servedFromArchive(entryResult.cacheRevision);
          if (!this.scoped && !predicate.query && (empty || archive)) {
            this.watchArchive(generation, controller, predicate, empty);
            publishWatched = archive;
          }
        } else {
          const groupResult = loaded.result as ExploreGroupResult;
          this.result = {
            rows: [],
            warnings: groupResult.warnings,
            totalCount: groupResult.totalCount,
            cacheRevision: groupResult.cacheRevision,
            searchProvenance: groupResult.searchProvenance,
            candidateSnapshotId: groupResult.candidateSnapshotId,
            candidatePoolSaturated: false,
            searchDeletionScope: groupResult.searchDeletionScope,
            nextCursor: groupResult.nextCursor
          };
          this.rows = [];
          this.groupRows = groupResult.rows;
          this.resultFingerprint = fingerprint;
          this.pageAuthority = groupResult;
        }
        this.nextCursor = loaded.result.nextCursor;
        if (loaded.refreshPending && !publishWatched) this.watchCacheRefresh(generation, controller, loaded.servedEngine);
      })
      .catch((cause: unknown) => {
        if (generation !== this.requestGeneration) return;
        if (cause instanceof DOMException && cause.name === 'AbortError') return;
        if (cause instanceof ExploreAPIError && cause.code === 'vector_not_enabled' && predicate.search_mode !== 'full_text') {
          // Search by meaning is off, so the same search runs again by words. Retiring
          // this request keeps its error, loading end, and restoration from applying.
          this.requestGeneration += 1;
          this.submitted = submitted;
          this.state.applySearchMode('full_text');
          return;
        }
        this.rows = [];
        this.groupRows = [];
        this.result = undefined;
        this.error = cause instanceof Error ? cause.message : 'Could not load Messages.';
        this.errorCode = cause instanceof ExploreAPIError ? cause.code : undefined;
        this.loadFailure = loadFailureFrom(cause);
      })
      .finally(() => {
        if (generation === this.requestGeneration) {
          this.loading = false;
          void this.restoreDeepState(generation, restoreEpoch, restoreTargets);
        }
      });
  }

  /** The newest row matching `predicate`, the whole archive by default, with its cache revision. */
  private probeArchive(controller: AbortController, predicate: ExplorePredicate = { filters: [] }): ReturnType<ExploreAPI['explore']> {
    return this.api.explore({ ...predicate, grouping: undefined, presentation: 'table', limit: 1 }, controller.signal);
  }

  /** While the daemon still prepares its analytical cache, the cache can
   * replace what this view shows. Once the refresh ends or the engine serving
   * requests changes, reload if the cache revision changed. */
  private watchCacheRefresh(generation: number, controller: AbortController, servedBy: string | undefined): void {
    this.clearCacheBuildRetry();
    this.stopRefreshWatch = watchCacheRefresh(this.client, servedBy, async () => {
      if (generation !== this.requestGeneration || controller.signal.aborted) return;
      const probe = await this.probeArchive(controller);
      if (generation !== this.requestGeneration || controller.signal.aborted) return;
      if (probe.status === 'unavailable' || probe.result.cacheRevision !== this.pageAuthority?.cacheRevision) {
        this.#retryRevision += 1;
      } else if (probe.refreshPending) {
        this.watchCacheRefresh(generation, controller, probe.servedEngine);
      }
    });
  }

  /** A first sync saves mail without the daemon announcing a refresh. Recheck
   * while the tab is visible, and reload an empty list once a row for it exists,
   * or a list served from the archive once the cache has published. */
  private watchArchive(generation: number, controller: AbortController, predicate: ExplorePredicate, empty: boolean): void {
    this.archiveProbe = setTimeout(() => {
      void (async () => {
        if (document.visibilityState === 'visible') {
          try {
            const probe = await this.probeArchive(controller, predicate);
            if (generation !== this.requestGeneration) return;
            if (probe.status !== 'unavailable' &&
              (empty ? probe.result.rows.length > 0 : !servedFromArchive(probe.result.cacheRevision))) {
              this.#retryRevision += 1;
              return;
            }
          } catch {
            // The next probe tries again.
          }
        }
        if (generation === this.requestGeneration) this.watchArchive(generation, controller, predicate, empty);
      })();
    }, ARCHIVE_PROBE_MS);
  }

  /** A deep-restoration walk behaves like one composite initial load: its
   * retry must restart from page one, so failures while restoring keep the
   * established global-error "Retry restoration" contract. Interactive
   * pagination failures go to `pageError` so loaded rows stay visible. */
  private failPage(message: string, code?: string, failure?: LoadFailure): void {
    this.errorCode = code;
    if (this.restoring) {
      this.error = message;
      this.loadFailure = failure;
    } else this.pageError = message;
  }

  /** Terminal pagination failures (repeated cursor, no row progress,
   * changed page authority) keep the rows already loaded but drop the
   * cursor: the only recovery is a fresh reload of the view. */
  private failPaging(message: string): PageLoadOutcome {
    this.failPage(message);
    this.nextCursor = undefined;
    return { status: 'failed' };
  }

  private async performLoadMore(limit?: number): Promise<PageLoadOutcome> {
    if (!this.nextCursor || !this.pagePredicate || !this.requestController || !this.pageAuthority) {
      return { status: 'exhausted' };
    }
    const generation = this.requestGeneration;
    const cursor = this.nextCursor;
    if (this.seenCursors.has(cursor)) {
      return this.failPaging(REPEATED_CURSOR_NOTICE);
    }
    const first = this.pageAuthority;
    const previousCount = this.pageKind === 'groups' ? this.groupRows.length : this.rows.length;
    this.loadingMore = true;
    this.pageError = '';
    this.errorCode = undefined;
    try {
      const predicate = { ...this.pagePredicate, cursor };
      const loaded = this.pageKind === 'groups' && this.pageGrouping
        ? (this.pageGroupsFiles
          ? await this.api.fileGroups(
            predicate, this.pageFileFilenameQuery, this.pageFileMIMEFamilies,
            this.pageGrouping, this.requestController.signal
          )
          : await this.api.groups(predicate, this.pageGrouping, this.requestController.signal))
        : await this.api.explore({ ...predicate, limit: limit ?? predicate.limit, grouping: undefined, presentation: 'table' }, this.requestController.signal);
      if (generation !== this.requestGeneration) return { status: 'stale' };
      if (loaded.status === 'unavailable') {
        if (this.restoring) {
          this.unavailable = loaded.unavailable;
          this.nextCursor = undefined;
          return { status: 'failed' };
        }
        // A cursor-page 503 must not wipe the rows already loaded: keep them
        // (and the cursor, so a retry re-attempts the same page) and surface
        // a pagination error instead of flipping the global unavailable state.
        this.pageError = loaded.unavailable.message;
        return { status: 'failed' };
      }
      if (!samePageAuthority(loaded.result, first)) {
        return this.failPaging(REVISION_CHANGED_NOTICE);
      }
      this.seenCursors.add(cursor);
      const followingCursor = loaded.result.nextCursor;
      if (this.pageKind === 'entries') {
        const entryResult = loaded.result as ExploreResult;
        const merged = new Map(this.rows.map((row) => [row.key, row]));
        for (const row of entryResult.rows) merged.set(row.key, row);
        this.rows = [...merged.values()];
        this.nextCursor = followingCursor;
        this.result = { ...entryResult, rows: this.rows, nextCursor: followingCursor };
      } else {
        const groupResult = loaded.result as ExploreGroupResult;
        const merged = new Map(this.groupRows.map((row) => [row.key, row]));
        for (const row of groupResult.rows) merged.set(row.key, row);
        this.groupRows = [...merged.values()];
        this.nextCursor = followingCursor;
      }
      const currentCount = this.pageKind === 'groups' ? this.groupRows.length : this.rows.length;
      if (followingCursor && (followingCursor === cursor || this.seenCursors.has(followingCursor))) {
        return this.failPaging(REPEATED_CURSOR_NOTICE);
      }
      if (followingCursor && currentCount === previousCount) {
        return this.failPaging(NO_PROGRESS_NOTICE);
      }
      return followingCursor ? { status: 'advanced' } : { status: 'exhausted' };
    } catch (cause: unknown) {
      if (generation !== this.requestGeneration) return { status: 'stale' };
      if (cause instanceof DOMException && cause.name === 'AbortError') return { status: 'aborted' };
      if (cause instanceof ExploreAPIError && cause.status === 409 && cause.code === 'archive_revision_changed') {
        return this.failPaging(REVISION_CHANGED_NOTICE);
      }
      this.failPage(
        cause instanceof Error ? cause.message : 'Could not load more Messages results.',
        cause instanceof ExploreAPIError ? cause.code : undefined,
        loadFailureFrom(cause)
      );
      return { status: 'failed' };
    } finally {
      if (generation === this.requestGeneration) this.loadingMore = false;
    }
  }

  /** Dedupes concurrent callers (e.g. a keyboard repeat and a scroll-edge
   * trigger firing in the same tick) onto one in-flight page request. */
  loadMore = (limit?: number): Promise<PageLoadOutcome> => {
    if (this.pageRequest) return this.pageRequest;
    const pending = this.performLoadMore(limit);
    this.pageRequest = pending;
    void pending.finally(() => {
      if (this.pageRequest === pending) this.pageRequest = undefined;
    });
    return pending;
  };

  loadThroughEnd = async (): Promise<void> => {
    const entries = this.pageKind === 'entries';
    const maxPages = entries ? END_BULK_PAGES : LOAD_THROUGH_END_MAX_PAGES;
    const stopAt = this.rows.length + END_BULK_PAGES * EXPLORE_BULK_ROWS;
    // Count an in-flight scroll page toward the row budget, not as a bulk request.
    if (entries && this.pageRequest) {
      const outcome = await this.pageRequest;
      if (outcome.status !== 'advanced' && outcome.status !== 'exhausted') return;
    }
    let pages = 0;
    while (this.nextCursor && !this.requestController?.signal.aborted) {
      const remaining = stopAt - this.rows.length;
      if (pages >= maxPages || (entries && remaining <= 0)) {
        this.callbacks.onPagingNotice(END_PAUSE_NOTICE);
        return;
      }
      const outcome = await this.loadMore(entries ? Math.min(remaining, EXPLORE_BULK_ROWS) : undefined);
      if (outcome.status !== 'advanced') break;
      pages += 1;
    }
    if (!this.nextCursor) this.callbacks.onPagingNotice(null);
  };

  private restorationKeys(): string[] {
    const current = this.state.current;
    const selectedAttachmentID = parseAttachmentSelection(current.selectedRow);
    const selected = selectedAttachmentID === undefined && parseArchiveMeetingSelection(current.selectedRow) === undefined && !parseRecordingSelection(current.selectedRow) && parseArchiveSelection(current.selectedRow, 'conversation:') === undefined ? current.selectedRow : null;
    return [...new Set([
      current.activeRow,
      current.scrollAnchor?.key,
      selected && !parseGroupSelection(selected) ? selected : undefined
    ].filter((key): key is string => Boolean(key)))];
  }

  private hasRestorationKey(key: string): boolean {
    if (this.pageKind === 'groups' && this.pageGrouping) {
      return this.groupRows.some((row) => `group:${this.pageGrouping}:${row.key}` === key);
    }
    return this.rows.some((row) => row.key === key);
  }

  private async restoreDeepState(
    generation: number,
    epoch: number | undefined,
    keys: string[]
  ): Promise<void> {
    if (epoch === undefined || keys.length === 0) {
      if (generation === this.requestGeneration) {
        const shouldRestoreFocus = epoch !== undefined && this.restorationCycleCompleted &&
          this.state.current.selectedRow === null;
        if (epoch !== undefined) this.state.acknowledgeRestoration(epoch);
        this.restoring = false;
        this.restorationCycleCompleted = true;
        if (shouldRestoreFocus) {
          await tick();
          this.callbacks.onRestorationFocus();
        }
      }
      return;
    }
    const savedRows = (this.state.current.scrollAnchor?.row ?? -1) + 1;
    while (
      generation === this.requestGeneration &&
      this.state.peekRestorationEpoch() === epoch &&
      this.nextCursor &&
      keys.some((key) => !this.hasRestorationKey(key))
    ) {
      // Ask only as far as the saved position; past it, or without one, page as usual.
      const page = this.pagePredicate?.limit ?? 500;
      const ahead = Math.ceil((savedRows - this.rows.length) / page) * page;
      const outcome = await this.loadMore(Math.min(EXPLORE_BULK_ROWS, Math.max(page, ahead)));
      if (outcome.status === 'advanced') continue;
      if (outcome.status !== 'exhausted') return;
      break;
    }
    if (
      generation === this.requestGeneration &&
      this.state.peekRestorationEpoch() === epoch &&
      (keys.every((key) => this.hasRestorationKey(key)) ||
        (this.pageAuthority !== undefined && !this.nextCursor && !this.error && !this.pageError && !this.unavailable))
    ) {
      await tick();
      if (generation === this.requestGeneration && this.state.peekRestorationEpoch() === epoch) {
        this.state.acknowledgeRestoration(epoch);
        this.restoring = false;
        this.restorationCycleCompleted = true;
        if (this.state.current.selectedRow === null) this.callbacks.onRestorationFocus();
      }
    }
  }

  /** Forces a fresh load of the current predicate (e.g. a named retry
   * action after a failed request), without changing any URL state. */
  retry = (): void => {
    this.clearCacheBuildRetry();
    this.#retryRevision += 1;
  };

  destroy = (): void => {
    this.clearCacheBuildRetry();
    clearTimeout(this.archiveProbe);
    this.requestGeneration += 1;
    this.requestController?.abort();
  };

  private clearCacheBuildRetry(): void {
    this.stopRefreshWatch?.();
    this.stopRefreshWatch = undefined;
    if (this.cacheBuildRetry === undefined) return;
    clearTimeout(this.cacheBuildRetry);
    this.cacheBuildRetry = undefined;
  }
}
