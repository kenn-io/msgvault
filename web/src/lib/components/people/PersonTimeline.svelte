<script lang="ts">
  import type { SortDirection } from '@kenn-io/kit-ui';
  import type { EntryRow, ExploreCacheUnavailable, ExploreFilter } from '../../explore/models';
  import { untrack } from 'svelte';
  import type { LoadFailure } from '../../explore/loader.svelte';
  import { ExploreSelectionState } from '../../explore/state.svelte';
  import type { ExploreScrollAnchor } from '../../explore/models';
  import EverythingTable from '../explore/EverythingTable.svelte';

  interface Props {
    rows: EntryRow[];
    filters?: ExploreFilter[];
    totalCount?: number;
    loading?: boolean;
    loadingMore?: boolean;
    hasMore?: boolean;
    generation?: number;
    error?: string;
    loadFailure?: LoadFailure;
    errorAction?: { label: string; onclick: () => void };
    pageError?: string;
    unavailable?: ExploreCacheUnavailable;
    onOpen?: (row: EntryRow) => void;
    onRetry?: () => void;
    onLoadMore?: () => Promise<unknown>;
    onLoadThroughEnd?: () => Promise<void>;
    selection?: ExploreSelectionState;
    focusedKey?: string | null;
    inspectedKey?: string | null;
    scrollAnchor?: ExploreScrollAnchor | null;
    restoring?: boolean;
    onActiveKey?: (key: string) => void;
    onScrollAnchor?: (key: string, offset: number, row: number) => void;
    onVisibleRows?: (keys: string[]) => void;
    timeSort?: SortDirection;
    onTimeSort?: () => void;
    unfiltered?: boolean;
  }

  let { rows, filters = [], totalCount = undefined, loading = false, loadingMore = false, hasMore = false,
    generation = 0, error = '', loadFailure = undefined, errorAction = undefined, pageError = '', unavailable = undefined, onOpen = undefined, onRetry = undefined,
    onLoadMore = undefined, onLoadThroughEnd = undefined, selection: providedSelection = undefined,
    focusedKey = null, inspectedKey = null, scrollAnchor = null, restoring = false,
    onActiveKey = undefined, onScrollAnchor = undefined, onVisibleRows = undefined, timeSort = 'desc', onTimeSort = undefined, unfiltered = false }: Props = $props();
  const selection = untrack(() => providedSelection ?? new ExploreSelectionState());
</script>

<section class="timeline" aria-label="Canonical activity timeline">
  <header>
    <h2>Activity</h2>
    <span>{totalCount === undefined ? 'Bounded timeline' : `${totalCount.toLocaleString()} items`}</span>
  </header>
  <EverythingTable {rows} {filters} {selection} {loading} {loadingMore} {hasMore} {generation} {error} {loadFailure} {errorAction}
    {pageError} {unavailable} {totalCount} {onOpen} {onRetry} {onLoadMore} {onLoadThroughEnd}
    {focusedKey} {inspectedKey} {scrollAnchor} {restoring} {onActiveKey} {onScrollAnchor} {onVisibleRows}
    {timeSort} {onTimeSort} {unfiltered} />
</section>

<style>
  .timeline { display: flex; min-height: 320px; flex-direction: column; gap: var(--space-3); }
  header { display: flex; align-items: end; justify-content: space-between; }
  header h2 { margin: 0; }
  header h2 { font-size: var(--font-size-lg); }
  header span { color: var(--text-muted); font-size: var(--font-size-xs); }
</style>
