<script lang="ts">
  import {
    Button,
    Chip,
    EmptyState,
    LoadError,
    MEDIA,
    type SortDirection,
    TableHeaderCell,
    Tooltip,
    VirtualTable
  } from '@kenn-io/kit-ui';
  import { onDestroy, tick, untrack } from 'svelte';
  import { MediaQuery } from 'svelte/reactivity';

  import type {
    EntryRow,
    ExploreCacheUnavailable,
    ExploreColumn,
    ExploreFilter,
    ExploreScrollAnchor
  } from '../../explore/models';
  import type { LoadFailure } from '../../explore/loader.svelte';
  import { EXPLORE_COLUMNS } from '../../explore/labels';
  import { isDeletedFromSource, providerMailboxStatus } from '../../explore/mailbox-state';
  import { DEFAULT_EXPLORE_COLUMNS, isEmailMessageType } from '../../explore/models';
  import type { ExploreSelectionState } from '../../explore/state.svelte';
  import { rebaseVirtualScroll, RowGeometry, scrollPositionAnchor, tableViewportHeight } from '../../theme/preferences.svelte';
  import { formatBytes, formatShortDate as formatTime } from '../../util/format';
  import SelectionCheckbox from '../common/SelectionCheckbox.svelte';
  import { cardTitle } from './conversation-card';
  import ConversationCard from './ConversationCard.svelte';
  import IdentityBadge from './IdentityBadge.svelte';
  import RowKind from './RowKind.svelte';

  interface Props {
    rows: EntryRow[];
    selection?: ExploreSelectionState;
    filters?: ExploreFilter[];
    columns?: ExploreColumn[];
    columnWidths?: Partial<Record<ExploreColumn, number>>;
    /** Rows as table lines, or as conversation cards (avatar, title, last words, channel). */
    layout?: 'table' | 'cards';
    loading?: boolean;
    loadingMore?: boolean;
    hasMore?: boolean;
    totalCount?: number;
    generation?: number;
    error?: string;
    loadFailure?: LoadFailure;
    pageError?: string;
    errorAction?: { label: string; onclick: () => void };
    unavailable?: ExploreCacheUnavailable;
    focusedKey?: string | null;
    inspectedKey?: string | null;
    scrollAnchor?: ExploreScrollAnchor | null;
    restoring?: boolean;
    onOpen?: (row: EntryRow) => void;
    onScrollAnchor?: (key: string, offset: number, row: number) => void;
    onLoadMore?: () => Promise<unknown>;
    onLoadThroughEnd?: () => Promise<void>;
    onActiveKey?: (key: string) => void;
    onVisibleRows?: (rowKeys: string[]) => void;
    onRetry?: () => void;
    /** The server's time order. With `onTimeSort`, the Time header toggles it. */
    timeSort?: SortDirection;
    onTimeSort?: () => void;
    /** No scope, search, or filter narrows the rows, so none means nothing is saved. */
    unfiltered?: boolean;
  }

  let {
    rows,
    selection,
    filters = [],
    columns: providedColumns = DEFAULT_EXPLORE_COLUMNS,
    columnWidths = {},
    layout = 'table',
    loading = false,
    loadingMore = false,
    hasMore = false,
    totalCount = undefined,
    generation = 0,
    error = '',
    loadFailure = undefined,
    pageError = '',
    errorAction = undefined,
    unavailable = undefined,
    focusedKey = null,
    inspectedKey = null,
    scrollAnchor = null,
    restoring = false,
    onOpen = undefined,
    onScrollAnchor = undefined,
    onLoadMore = undefined,
    onLoadThroughEnd = undefined,
    onActiveKey = undefined,
    onVisibleRows = undefined,
    onRetry = undefined,
    timeSort = 'desc',
    onTimeSort = undefined,
    unfiltered = false
  }: Props = $props();

  const compact = new MediaQuery(MEDIA.compact);
  const geometry = new RowGeometry();
  const cards = $derived(layout === 'cards');
  // A card holds a title, two lines of preview and a meta line, with room for a larger phone font.
  const CARD_HEIGHT = 88;
  const rowHeight = $derived(cards ? (geometry.height === undefined ? undefined : CARD_HEIGHT) : geometry.height);
  const OVERSCAN = 6;
  const NOT_IN_CACHE_REASON = 'Not in the cache yet. Reload after it updates to select this email.';
  // Ask for the next page while this many rows still lie ahead.
  const LOAD_AHEAD_ROWS = 200;

  let table = $state<ReturnType<typeof VirtualTable<EntryRow>>>();
  // The element that scrolls the rows: VirtualTable's own box.
  let scrollBox = $state<HTMLElement>();
  let scrollTop = $state(0);
  let viewport = $state(360);
  let renderedRange = $state<[number, number]>([0, 0]);
  let activeKey = $state<string | null>(untrack(() => focusedKey ?? rows[0]?.key ?? null));
  const visibleColumns = $derived(providedColumns);
  // The cell carrying the deleted mark: the widest text column still shown. A
  // phone's excerpt has a line to itself, so the mark there leaves the subject whole.
  const markColumn = $derived(
    compact.current && visibleColumns.includes('excerpt')
      ? 'excerpt'
      : (['title', 'people', 'excerpt', 'time', 'size', 'attachments', 'kind'] as const).find((column) => visibleColumns.includes(column))
  );
  const columnCount = $derived((cards ? 1 : visibleColumns.length) + (selection ? 1 : 0));
  // Rows show only once the row height is known and no state replaces them.
  const tableRows = $derived(unavailable || error || rowHeight === undefined ? [] : rows);
  let restoredAnchor = '';
  let previousRowCount = untrack(() => rows.length);
  let suppressedScrollTop: number | undefined;
  let densityRebasing = false;
  let commandScrolling = false;
  let scrollIntent = 0;
  let visibleRowSignature = '';
  let previousRowHeight = untrack(() => rowHeight);

  $effect(() => {
    const nextHeight = rowHeight;
    const previousHeight = previousRowHeight;
    previousRowHeight = nextHeight;
    if (!scrollBox || nextHeight === undefined || previousHeight === undefined || previousHeight === nextHeight) return;
    const element = scrollBox;
    densityRebasing = true;
    scrollIntent += 1;
    const preservedKey = activeKey;
    const focusedIndex = activeKey ? rows.findIndex((row) => row.key === activeKey) : -1;
    const rebased = rebaseVirtualScroll(scrollTop, previousHeight, nextHeight, focusedIndex, untrack(() => viewport));
    const expectedScrollHeight = rows.length * nextHeight;
    requestAnimationFrame(() => applyDensityRebase(
      element, nextHeight, expectedScrollHeight, rebased, preservedKey
    ));
  });

  $effect(() => {
    if (!focusedKey) return;
    const index = rows.findIndex((row) => row.key === focusedKey);
    if (index >= 0) {
      const isRestoring = untrack(() => restoring);
      activeKey = focusedKey;
      if (!isRestoring || !scrollAnchor) scrollActiveIntoView(index);
      if (isRestoring && scrollBox) suppressedScrollTop = scrollBox.scrollTop;
    }
  });

  $effect(() => {
    const height = rowHeight;
    if (!scrollBox || !scrollAnchor || height === undefined) return;
    const signature = anchorSignature(scrollAnchor);
    if (signature === restoredAnchor) return;
    const index = rows.findIndex((row) => row.key === scrollAnchor.key);
    if (index < 0) return;
    const element = scrollBox;
    const target = index * height + Math.min(scrollAnchor.offset, height - 1);
    const intent = scrollIntent;
    restoredAnchor = signature;
    afterVirtualLayout(element, rows.length * height, () => {
      if (scrollBox !== element || restoredAnchor !== signature || scrollIntent !== intent) return;
      element.scrollTop = target;
      scrollTop = element.scrollTop;
      suppressedScrollTop = element.scrollTop;
    });
  });

  $effect(() => {
    rows;
    if (rows.length < previousRowCount) restoredAnchor = '';
    previousRowCount = rows.length;
    if (rows.length === 0) activeKey = null;
    else {
      const key = untrack(() => activeKey);
      const index = key ? rows.findIndex((row) => row.key === key) : -1;
      const anchorWasRestored = scrollAnchor !== null &&
        restoredAnchor === anchorSignature(scrollAnchor);
      if (index < 0 && !restoring) {
        activeKey = rows[0]!.key;
        onActiveKey?.(activeKey);
      }
      else if (!anchorWasRestored) scrollActiveIntoView(index);
    }
  });

  // The scroll box is VirtualTable's own; the grid reads and restores its
  // position the same way the rows' anchors and density rebasing need.
  $effect(() => {
    const element = scrollBox;
    if (!element) return;
    viewport = measuredViewport(element);
    element.addEventListener('scroll', handleScroll, { passive: true });
    const observer = typeof ResizeObserver === 'undefined'
      ? undefined
      : new ResizeObserver(() => { viewport = measuredViewport(element); });
    observer?.observe(element);
    return () => {
      element.removeEventListener('scroll', handleScroll);
      observer?.disconnect();
    };
  });

  const renderedRows = $derived(tableRows.slice(renderedRange[0], renderedRange[1]));
  const accessibilityRowCount = $derived.by(() => {
    if (loading || loadingMore || unavailable || error || pageError) return -1;
    if (tableRows.length === 0) return 1;
    return totalCount ?? rows.length;
  });

  $effect(() => {
    const keys = renderedRows.filter((row) => row.kind === 'conversation').map((row) => row.key);
    const signature = keys.join('\u0000');
    if (signature === visibleRowSignature) return;
    visibleRowSignature = signature;
    onVisibleRows?.(keys);
  });
  const activeIndex = $derived(activeKey ? rows.findIndex((row) => row.key === activeKey) : -1);
  // The table reads its active row once per rendered row, so the lookup over
  // every loaded row is kept, not repeated on each read.
  const tableActiveIndex = $derived(tableRows === rows ? activeIndex : -1);
  const activeRow = $derived(activeIndex >= 0 ? rows[activeIndex] : undefined);
  // Selection actions read the cache, so a row it lacks is never selected.
  const selectableKeys = $derived(rows.filter((row) => !row.not_in_cache).map((row) => row.key));
  const allLoadedSelected = $derived(
    selectableKeys.length > 0 && selectableKeys.every((key) => selection?.isSelected(key))
  );
  const someLoadedSelected = $derived(
    selectableKeys.some((key) => selection?.isSelected(key))
  );
  const selectionMode = $derived(selection?.active ?? false);

  // How each column takes its width. The text columns share the spare width
  // as CSS grid `minmax(min, Nfr)` tracks did; a phone shows rows as cards,
  // so every column there simply fills the box.
  function columnLayout(column: ExploreColumn): { width?: number; fill?: number; minWidth?: number } {
    if (compact.current) return { fill: 1, minWidth: 0 };
    const configured = columnWidths[column];
    if (configured !== undefined) return { width: configured };
    // A narrow column widens when it has to carry the deleted mark.
    if (column === markColumn && column !== 'title' && column !== 'people' && column !== 'excerpt') return { fill: 1, minWidth: 200 };
    if (column === 'kind') return { fill: 0.7, minWidth: 86 };
    if (column === 'people') return { fill: 1.2, minWidth: 150 };
    if (column === 'title') return { fill: 1.5, minWidth: 180 };
    if (column === 'excerpt') return { fill: 2, minWidth: 220 };
    if (column === 'time') return { width: 112 };
    if (column === 'attachments') return { width: 42 };
    return { width: 76 };
  }

  function columnLabel(column: ExploreColumn): string | undefined {
    return EXPLORE_COLUMNS.find((entry) => entry.id === column)?.label;
  }

  onDestroy(() => geometry.destroy());

  function rowId(row: EntryRow): string {
    const encoded = row.key.replace(
      /[^a-zA-Z0-9_-]/g,
      (character) => `-${character.codePointAt(0)?.toString(16) ?? 'x'}-`
    );
    return `everything-row-${encoded}`;
  }

  function anchorSignature(anchor: ExploreScrollAnchor): string {
    return `${generation}:${anchor.key}:${anchor.offset}:${rows.length}`;
  }

  function people(row: EntryRow): string {
    const labels = (row.participant_labels ?? [])
      .map((label) => label.trim())
      .filter((label) => label !== '');
    return labels.length > 0 ? labels.join(', ') : row.source_identifier;
  }

  // VirtualTable reports the active row it moved to by index; the grid keeps
  // a stable key. A table emptied by a state keeps the key until rows return.
  function isRowSelected(row: EntryRow): boolean {
    return !row.not_in_cache && Boolean(selection?.isSelected(row.key));
  }

  function toggleRow(row: EntryRow, range: boolean): void {
    if (row.not_in_cache) return;
    selection?.toggle(row.key, selectableKeys.indexOf(row.key), selectableKeys, range);
  }

  function setActiveIndex(index: number): void {
    if (index < 0) return;
    const key = tableRows[index]?.key;
    if (!key || key === activeKey) return;
    activeKey = key;
    onActiveKey?.(key);
  }

  function scrollActiveIntoView(index: number): void {
    const height = rowHeight;
    if (!scrollBox || height === undefined) return;
    const top = index * height;
    const bottom = top + height;
    const visibleHeight = measuredViewport(scrollBox);
    let target = scrollBox.scrollTop;
    if (top < target) target = top;
    else if (bottom > target + visibleHeight) target = bottom - visibleHeight;
    scrollTop = target;
    scrollBox.scrollTop = target;
    scrollTop = scrollBox.scrollTop;
  }

  function measuredViewport(element: HTMLElement): number {
    return tableViewportHeight(
      element.clientHeight,
      element.querySelector('thead')?.offsetHeight || 30,
      window.innerHeight
    );
  }

  function applyDensityRebase(
    element: HTMLElement,
    height: number,
    expectedScrollHeight: number,
    rebased: number,
    preservedKey: string | null,
  ): void {
    afterVirtualLayout(element, expectedScrollHeight, () => {
      if (scrollBox !== element || previousRowHeight !== height) return;
      suppressedScrollTop = rebased;
      element.scrollTop = rebased;
      scrollTop = element.scrollTop;
      if (!restoring) persistAnchor(height);
      suppressedScrollTop = element.scrollTop;
      if (preservedKey && rows.some((row) => row.key === preservedKey)) {
        activeKey = preservedKey;
        onActiveKey?.(preservedKey);
      }
      requestAnimationFrame(() => {
        if (previousRowHeight === height) densityRebasing = false;
      });
    });
  }

  function afterVirtualLayout(
    element: HTMLElement,
    expectedScrollHeight: number,
    callback: () => void
  ): void {
    if (!element.isConnected) return;
    if (element.scrollHeight === 0 || (
      element.scrollHeight >= expectedScrollHeight && element.clientHeight <= window.innerHeight
    )) {
      callback();
      return;
    }
    requestAnimationFrame(() => afterVirtualLayout(
      element, expectedScrollHeight, callback
    ));
  }

  // Move the active row, loading the next page first when the move passes the
  // last loaded row, and scroll it into view as the grid's own keys do. The
  // scroll anchor follows the move, so a page that loads later, or Back, finds
  // the view where the move left it rather than where the last scroll did.
  async function moveTo(index: number): Promise<void> {
    const height = rowHeight;
    if (rows.length === 0 || height === undefined) return;
    if (index >= rows.length && hasMore && !loadingMore) await onLoadMore?.();
    commandScrolling = true;
    scrollIntent += 1;
    const nextIndex = Math.max(0, Math.min(rows.length - 1, index));
    const nextKey = rows[nextIndex]?.key ?? null;
    activeKey = nextKey;
    if (activeKey) onActiveKey?.(activeKey);
    await tick();
    table?.moveTo(nextIndex);
    if (scrollBox) {
      scrollTop = scrollBox.scrollTop;
      if (!restoring) persistAnchor(height);
    }
    if (!scrollBox || scrollBox.scrollHeight === 0) commandScrolling = false;
    else requestAnimationFrame(() => requestAnimationFrame(() => {
      commandScrolling = false;
    }));
    await tick();
  }

  // The grid's own keys move the active row (Down, Up, Home), open it
  // (Enter), and reach the header from the first row. These add j and k,
  // pages that load as they pass the last row, End through every page, and
  // selection.
  async function handleKeydown(event: KeyboardEvent & { currentTarget: EventTarget & HTMLTableElement }): Promise<void> {
    const height = rowHeight;
    if (event.target !== event.currentTarget || rows.length === 0 || height === undefined) return;
    if (event.metaKey || event.ctrlKey || event.altKey) return;
    const page = Math.max(1, Math.floor(viewport / height));
    let target: number | undefined;
    if (event.key === 'j' || (event.key === 'ArrowDown' && activeIndex >= rows.length - 1 && hasMore)) {
      target = activeIndex + 1;
    } else if (event.key === 'k') target = activeIndex - 1;
    else if (event.key === 'PageDown') target = activeIndex + page;
    else if (event.key === 'PageUp') target = activeIndex - page;
    if (target !== undefined) {
      event.preventDefault();
      await moveTo(target);
      if (event.key === 'j' || event.key === 'PageDown') loadAhead(activeIndex);
    } else if (event.key === 'End') {
      event.preventDefault();
      if (hasMore) await onLoadThroughEnd?.();
      await moveTo(rows.length - 1);
    } else if (event.key === ' ' && activeRow && selection) {
      event.preventDefault();
      toggleRow(activeRow, event.shiftKey);
    } else if (event.key.toLowerCase() === 'a' && selection) {
      event.preventDefault();
      const firstVisible = Math.max(0, Math.ceil(scrollTop / height));
      const lastVisible = Math.min(
        rows.length - 1,
        Math.ceil((scrollTop + viewport) / height) - 1
      );
      selection.selectVisible(rows.slice(firstVisible, lastVisible + 1)
        .filter((row) => !row.not_in_cache).map((row) => row.key));
    } else if (event.key === 'x' && selection) {
      event.preventDefault();
      selection.clear();
    }
  }

  function handleScroll(): void {
    scrollTop = scrollBox?.scrollTop ?? 0;
    const height = rowHeight;
    if (height === undefined || tableRows.length === 0) return;
    if (densityRebasing || commandScrolling) return;
    if (suppressedScrollTop !== undefined) {
      const isProgrammaticRestoration = Math.abs(scrollTop - suppressedScrollTop) < 0.5;
      suppressedScrollTop = undefined;
      if (isProgrammaticRestoration) return;
    }
    const { index } = scrollPositionAnchor(scrollTop, height, rows.length);
    const row = rows[index];
    const lastVisible = Math.min(
      rows.length - 1,
      Math.ceil((scrollTop + viewport) / height) - 1
    );
    if (row && !restoring) {
      if (activeIndex < index || activeIndex > lastVisible) {
        activeKey = row.key;
        onActiveKey?.(row.key);
      }
      persistAnchor(height);
    }
    const renderedEnd = Math.min(rows.length, Math.ceil((scrollTop + viewport) / height) + OVERSCAN);
    loadAhead(renderedEnd, OVERSCAN);
  }

  // After a failed page, only a caller that names a retry distance asks again.
  function loadAhead(reached: number, retryWithin = -1): void {
    const within = pageError ? retryWithin : LOAD_AHEAD_ROWS;
    if (!restoring && hasMore && !loadingMore && reached >= rows.length - within) void onLoadMore?.();
  }

  function persistAnchor(height: number): void {
    const { index, offset } = scrollPositionAnchor(scrollTop, height, rows.length);
    const row = rows[index];
    if (row) onScrollAnchor?.(row.key, offset, index);
  }

  function toggleLoadedSelection(): void {
    if (allLoadedSelected) selection?.clear();
    else selection?.selectVisible(selectableKeys);
  }
</script>

<section
  class="everything-table"
  class:selection-mode={selectionMode}
  class:everything-table--cards={cards}
  style:--card-row-height={cards ? `${CARD_HEIGHT}px` : undefined}
  aria-label="Messages table"
>
  <VirtualTable
    bind:this={table}
    bind:scroller={scrollBox}
    bind:activeIndex={() => tableActiveIndex, setActiveIndex}
    class="everything-table__frame"
    items={tableRows}
    rowKey={(row) => row.key}
    grid
    unsorted
    zebra={false}
    rowHeight={rowHeight}
    estimateRowHeight={rowHeight ?? 36}
    overscan={OVERSCAN}
    rowCount={accessibilityRowCount}
    aria-label="Messages results"
    aria-busy={loading || loadingMore}
    onkeydown={handleKeydown}
    onactivate={(row) => onOpen?.(row)}
    onrangechange={(start, end) => (renderedRange = [start, end])}
  >
    {#snippet header()}
      {#if selection}
        <TableHeaderCell width={32} resizable={false} class="selection-header">
          <SelectionCheckbox
            checked={allLoadedSelected}
            mixed={!allLoadedSelected && someLoadedSelected}
            label={allLoadedSelected ? 'Unselect all selectable items' : 'Select all selectable items'}
            inGrid
            onToggle={toggleLoadedSelection}
          />
        </TableHeaderCell>
      {/if}
      {#if cards}
        <TableHeaderCell fill={1} minWidth={0} resizable={false} class="header-cell">
          <span class="kit-sr-only">Conversation</span>
        </TableHeaderCell>
      {:else}{#each visibleColumns as column (column)}
        {@const layout = columnLayout(column)}
        {@const hidden = compact.current ? ' kit-sr-only' : ''}
        {#if column === 'attachments'}
          <TableHeaderCell {...layout} resizable={false} class={`header-cell header-cell--attachments${hidden}`}>
            <span aria-hidden="true">⌕</span><span class="kit-sr-only">Attachments</span>
          </TableHeaderCell>
        {:else if column === 'time' && onTimeSort && !compact.current}
          <TableHeaderCell
            {...layout}
            label={columnLabel(column)}
            numeric
            resizable={false}
            sortable
            sortDirection={timeSort}
            onsort={onTimeSort}
            class="header-cell header-cell--time"
          />
        {:else}
          <TableHeaderCell
            {...layout}
            label={columnLabel(column)}
            numeric={column === 'time' || column === 'size'}
            resizable={false}
            class={`header-cell header-cell--${column}${hidden}`}
          />
        {/if}
      {/each}{/if}
    {/snippet}
    {#snippet row(row, index, active)}
      <!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_noninteractive_element_interactions --
           The grid owns focus and opens its active row with Enter. -->
      <tr
        class="data-row"
        class:data-row--active={active}
        class:data-row--selected={isRowSelected(row)}
        class:data-row--inspected={inspectedKey === row.key}
        id={rowId(row)}
        data-row-key={row.key}
        aria-selected={selection ? isRowSelected(row) : undefined}
        aria-current={inspectedKey === row.key ? 'true' : undefined}
        onclick={() => onOpen?.(row)}
      >
        {#if selection}<td class="selection-cell">
          {#snippet checkbox()}
            <SelectionCheckbox
              checked={isRowSelected(row)}
              disabled={row.not_in_cache}
              label={row.not_in_cache
                ? NOT_IN_CACHE_REASON
                : `${isRowSelected(row) ? 'Unselect' : 'Select'} ${cards ? cardTitle(row) : row.title || 'item'}`}
              inGrid
              onToggle={(range) => {
                activeKey = row.key;
                onActiveKey?.(row.key);
                toggleRow(row, range);
              }}
            />
          {/snippet}
          {#if row.not_in_cache}
            <Tooltip text={NOT_IN_CACHE_REASON}>{@render checkbox()}</Tooltip>
          {:else}
            {@render checkbox()}
          {/if}
        </td>{/if}
        {#if cards}
          <td class="cell cell--card"><ConversationCard {row} /></td>
        {:else}{#each visibleColumns as column (column)}
          <td class={`cell cell--${column}`}>
            {#if column === 'kind'}
              <RowKind kind={row.kind} messageType={row.message_type} />
            {:else if column === 'people'}
              {@const label = people(row)}
              {#if compact.current}
                <span class="phone-sender">{row.kind === 'conversation' ? label : row.sender_label || label}</span>
              {:else}
                <span class="desktop-people"><Tooltip text={label}><span class="people-label" title={label}>{label}</span></Tooltip></span>
              {/if}
              {#if isEmailMessageType(row.message_type)}
                <IdentityBadge
                  senderIdentities={row.matched_sender_identities}
                  recipientIdentities={row.matched_recipient_identities}
                />
              {/if}
            {:else if column === 'title'}
              {#if row.is_draft}
                <span class="marked-title"><strong>{row.title || '(untitled)'}</strong><Chip size="xs" tone="warning">Draft</Chip></span>
              {:else}
                <strong>{row.title || '(untitled)'}</strong>
              {/if}
              {@const mailboxStatus = providerMailboxStatus(row, filters)}
              {#if mailboxStatus}<span class="mailbox-status">{mailboxStatus}</span>{/if}
            {:else if column === 'excerpt'}
              <span>
                {row.match.strongest_excerpt || row.preview}
                {#if row.match.lexical_match_count !== undefined}
                  <span class="match-count">{row.match.lexical_match_count} lexical matches</span>
                {/if}
              </span>
            {:else if column === 'time'}
              <time datetime={row.all_day_date || row.occurred_at} data-mono>{formatTime(row.occurred_at, row.all_day_date)}</time>
            {:else if column === 'attachments'}
              {#if row.has_attachments}
                <span class="attachment" aria-label={`${row.attachment_count} attachments`}>⌕</span>
              {:else}
                <span class="no-attachments" aria-label="No attachments">—</span>
              {/if}
            {:else if column === 'size'}
              <span data-mono>{formatBytes(row.attachment_size)}</span>
            {/if}
            <!-- On its own line on a desktop, so it neither clips the cell's text nor is clipped by it. -->
            {#if column === markColumn && isDeletedFromSource(row)}<span class="deleted-line"><Chip size="xs" tone="danger">Deleted from source</Chip></span>{/if}
          </td>
        {/each}{/if}
      </tr>
    {/snippet}
    {#snippet empty()}
      {#if unavailable}
        <tr class="state-row"><td colspan={columnCount}><div class="cache-unavailable" role="alert">
          <strong>{unavailable.readiness === 'building' ? 'Preparing analytical cache' : 'Analytical cache unavailable'}</strong>
          <span>{unavailable.message}</span>
          {#if unavailable.readiness === 'building'}
            <span>This view will refresh automatically.</span>
          {:else}
            <span>Rebuild it with <code>{unavailable.recovery_action}</code>, then retry.</span>
            <div><Button label="Retry cache check" tone="info" surface="outline" onclick={() => onRetry?.()} /></div>
          {/if}
        </div></td></tr>
      {:else if error}
        <tr class="state-row"><td colspan={columnCount}>
          <LoadError title={loadFailure && !loadFailure.explained ? "Can't load messages" : error} message={loadFailure?.message ?? error}
            code={loadFailure?.code} unreachable={loadFailure?.unreachable} onretry={() => onRetry?.()} align="top" />
          {#if errorAction}
            <div class="error-action"><Button label={errorAction.label} onclick={errorAction.onclick} /></div>
          {/if}
        </td></tr>
      {:else if loading && rows.length === 0}
        {#each { length: 10 } as _, index (index)}
          <tr class="skeleton-row" data-testid="everything-skeleton">
            {#if selection}<td class="skeleton-cell selection-cell"><i></i></td>{/if}
            {#each visibleColumns as column (column)}
              <td class="skeleton-cell"><i></i></td>
            {/each}
          </tr>
        {/each}
      {:else if rows.length === 0}
        <tr class="state-row"><td class="empty" colspan={columnCount}>
          {#if unfiltered}
            <EmptyState title="No items yet" />
          {:else}
            <EmptyState title="No items match this view" description="Adjust the search or clear filters to widen the view." />
          {/if}
        </td></tr>
      {:else}
        <tr class="state-row"><td colspan={columnCount}><p class="empty" role="status">Preparing table layout…</p></td></tr>
      {/if}
    {/snippet}
  </VirtualTable>
  {#if pageError}
    <!-- A failed cursor page keeps the rows already loaded. While the
         cursor survived (a transient failure), offer a quiet retry that
         re-attempts the same page; a terminal failure dropped the
         cursor, so the only recovery is reloading the view. -->
    <div class="page-error" role="alert">
      <span>{pageError}</span>
      {#if errorAction}
        <Button size="sm" surface="outline" label={errorAction.label} onclick={errorAction.onclick} />
      {/if}
      {#if hasMore}
        <Button size="sm" surface="outline" label="Retry loading more" onclick={() => void onLoadMore?.()} />
      {:else}
        <Button size="sm" surface="outline" label="Reload view" onclick={() => onRetry?.()} />
      {/if}
    </div>
  {/if}
  {#if loadingMore}
    <div class="page-progress" role="status">Loading more… {rows.length.toLocaleString()} loaded</div>
  {/if}
</section>

<style>
  .everything-table {
    display: flex;
    min-height: 0;
    flex: 1;
    flex-direction: column;
    overflow: hidden;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-surface);
    box-shadow: var(--shadow-sm);
  }

  /* VirtualTable's own box scrolls both ways, so the header stays stuck while
   * a narrow list scrolls sideways. Scroll positions are restored by the
   * grid itself, so the browser's scroll anchoring stays out of it. */
  .everything-table :global(.everything-table__frame) {
    flex: 1;
    min-height: 0;
    box-shadow: none;
  }

  .everything-table :global(.kit-table-viewport) {
    overflow-anchor: none;
  }

  /* The active row shows where the grid's focus is. */
  .everything-table :global(.kit-table:focus-visible) {
    outline: none;
  }

  /* Column headers use the small sentence-case label voice; the sheen under the
   * header hairline gives the sticky edge its machined depth. */
  .everything-table :global(thead th.kit-th) {
    height: 30px;
    padding: 0 var(--space-4);
    background: var(--bg-surface);
    box-shadow: inset 0 -1px 0 var(--border-default), 0 1px 0 var(--hairline-sheen);
    color: var(--text-muted);
    font-size: var(--font-size-2xs);
    font-weight: 600;
    white-space: nowrap;
  }

  .everything-table :global(thead th.selection-header) {
    padding: 0;
  }

  .everything-table :global(thead th.selection-header .kit-th__label) {
    display: flex;
    justify-content: center;
  }

  .everything-table :global(thead th.header-cell--attachments) {
    text-align: center;
  }

  .everything-table :global(.kit-th__sort-btn) {
    gap: var(--space-2);
    text-transform: inherit;
  }

  .everything-table :global(.kit-th__sort-btn:hover) {
    color: var(--text-primary);
  }

  /* Cells take their color and size from the row and their column; kit's
   * table cells set both, so the column rules below are scoped under the
   * row to outrank them. */
  .everything-table :global(tbody td) {
    padding: 0 var(--space-4);
    overflow: hidden;
    border-bottom: 0;
    color: inherit;
    font-size: inherit;
    text-overflow: ellipsis;
    vertical-align: middle;
    white-space: nowrap;
  }

  .selection-cell {
    text-align: center;
  }

  .everything-table :global(tbody td.selection-cell) {
    padding: 0;
  }

  /* Cells don't wrap, so the reason in a disabled checkbox's tooltip has to. */
  .selection-cell :global(.kit-tooltip) { white-space: normal; text-align: left; }

  .selection-cell :global(.selection-checkbox) {
    margin-inline: auto;
    opacity: 0;
    transform: scale(0.9);
    transition: opacity 80ms ease-out, transform 80ms ease-out;
  }

  .data-row:hover .selection-cell :global(.selection-checkbox),
  .data-row:focus-within .selection-cell :global(.selection-checkbox),
  .everything-table.selection-mode .selection-cell :global(.selection-checkbox) {
    opacity: 1;
    transform: scale(1);
  }

  /* Rows are exactly the row height VirtualTable windows them at; dividers
   * are drawn inside the row so they add no height. */
  .data-row,
  .skeleton-row {
    height: var(--table-row-height);
    box-shadow: inset 0 -1px 0 var(--border-muted);
  }

  /* The active row shows its accent bar; it takes a fill only while the
   * grid has keyboard focus (below). */
  .data-row {
    background: transparent;
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
    font-variant-numeric: tabular-nums;
    cursor: default;
    transition: background-color 80ms ease-out;
  }

  .data-row:nth-child(even) {
    background: color-mix(in srgb, var(--bg-inset) 45%, transparent);
  }

  .data-row:hover {
    background: var(--bg-surface-hover);
  }

  .data-row--active {
    border-start-start-radius: 0;
    border-end-start-radius: 0;
    box-shadow: inset 2px 0 0 var(--accent-blue), inset 0 -1px 0 var(--border-muted);
  }

  :global(.kit-table:focus-visible) .data-row--active:not(.data-row--selected):not(.data-row--inspected) {
    background: color-mix(in srgb, var(--accent-blue) 8%, var(--bg-surface));
  }

  /* Selected rows read as one block: the fill and the 3px accent run under each
   * row's divider, so neither a stripe, a rule, nor kit's hover breaks them. */
  .everything-table .data-row.data-row--selected {
    border-start-start-radius: 0;
    border-end-start-radius: 0;
    background: linear-gradient(to right, var(--accent-blue) 3px, var(--selected-list-bg, var(--selected-bg)) 3px);
    box-shadow: none;
  }

  /* Cards are taller than lines, stripe-free, and fill their row. */
  .everything-table--cards .data-row { height: var(--card-row-height); }
  .everything-table--cards .data-row:nth-child(even) { background: transparent; }
  .everything-table--cards .data-row:hover { background: var(--bg-surface-hover); }
  .everything-table--cards .data-row.data-row--inspected { background: var(--selected-list-bg); }
  .everything-table.everything-table--cards .data-row.data-row--selected {
    background: linear-gradient(to right, var(--accent-blue) 3px, var(--selected-list-bg, var(--selected-bg)) 3px);
  }
  .everything-table :global(tbody td.cell--card) { height: var(--card-row-height); padding: 0; white-space: normal; }

  .cell--people :global(.kit-tooltip) { white-space: normal; overflow-wrap: anywhere; }
  .cell--people :global(.kit-tooltip-trigger) { max-width: 100%; }
  .people-label { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }

  /* Tabular data columns sit on the right edge, mono-aligned. */
  .cell--time,
  .cell--size {
    text-align: right;
  }

  /* The row open in the reading pane shares the app-wide selection
   * language: 2px accent inset bar over the selected surface. */
  .data-row--inspected {
    border-start-start-radius: 0;
    border-end-start-radius: 0;
    background: var(--selected-list-bg);
    box-shadow: inset 2px 0 0 var(--accent-blue), inset 0 -1px 0 var(--border-muted);
  }

  .mailbox-status { display: block; color: var(--text-muted); font-size: var(--font-size-xs); overflow-wrap: anywhere; }

  .cell--title strong {
    color: var(--text-primary);
    font-weight: 600;
  }

  .data-row .cell--time,
  .data-row .cell--attachments,
  .data-row .cell--size {
    color: var(--text-muted);
  }

  /* The title gives way first, so a long one never hides the chip. */
  .marked-title {
    display: flex;
    align-items: center;
    gap: var(--space-2);
  }

  .marked-title strong {
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .marked-title :global(.kit-chip) {
    flex: none;
  }

  /* A compact row holds the subject and the mark with equal space above and below. */
  .data-row td:has(.deleted-line) {
    line-height: 1.25;
  }

  .deleted-line {
    display: flex;
    margin-bottom: 3px;
  }

  .deleted-line :global(.kit-chip) {
    min-height: 14px;
    padding-block: 0;
  }

  .match-count {
    margin-left: var(--space-3);
    color: var(--text-muted);
    font-size: var(--font-size-2xs);
  }

  .cell--attachments {
    text-align: center;
  }

  .attachment {
    color: var(--artifact-ink);
  }

  .empty {
    margin: 0;
    padding: var(--space-8);
    color: var(--text-muted);
    font-size: var(--font-size-sm);
    text-align: center;
  }

  .everything-table :global(tbody td.empty) {
    padding: var(--space-8);
    white-space: normal;
  }

  .everything-table :global(tbody tr.state-row > td) {
    padding: 0;
    overflow: visible;
    white-space: normal;
  }

  .skeleton-cell i {
    display: block;
    height: 10px;
    border-radius: var(--radius-sm);
    background: var(--bg-inset);
  }

  .cache-unavailable {
    display: grid;
    min-height: 200px;
    place-content: center;
    gap: var(--space-4);
    padding: var(--space-7);
    border: 1px solid var(--accent-amber);
    border-radius: var(--radius-md);
    background: var(--status-warning-bg);
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
  }

  .cache-unavailable strong {
    color: var(--text-primary);
    font-size: var(--font-size-lg);
  }

  .error-action {
    display: flex;
    justify-content: center;
  }

  /* The message's own bottom padding would set the action apart from its buttons. */
  td > :global(.kit-empty-state:has(~ .error-action)) {
    padding-bottom: var(--space-4);
  }

  .page-error {
    display: flex;
    align-items: center;
    justify-content: center;
    gap: var(--space-3);
    padding: var(--space-2) var(--space-4);
    border-top: 1px solid var(--border-muted);
    background: var(--bg-surface);
    color: var(--text-danger);
    font-size: var(--font-size-xs);
  }

  .page-progress {
    padding: var(--space-2) var(--space-4);
    border-top: 1px solid var(--border-muted);
    background: var(--bg-surface);
    color: var(--text-secondary);
    font-size: var(--font-size-xs);
    text-align: right;
  }

  code {
    padding: var(--space-1) var(--space-2);
    border-radius: var(--radius-sm);
    background: var(--bg-inset);
    color: var(--text-primary);
    font-family: var(--font-mono);
  }

  @media (prefers-reduced-motion: reduce) {
    *,
    *::before,
    *::after {
      scroll-behavior: auto !important;
    }
  }

  /* A phone shows each row as a card of three lines. The table lays out as
   * plain blocks there, since a row laid out as a grid inside a table would
   * shrink into its first column. */
  @media (max-width: 640px) {
    .everything-table :global(.kit-table),
    .everything-table :global(.kit-table > thead),
    .everything-table :global(.kit-table > tbody) {
      display: block;
    }
    /* Only the select-all checkbox shows in a phone's header. */
    .everything-table :global(.kit-table > thead > tr) {
      display: flex;
      align-items: center;
      padding: 0 var(--pane-pad-x);
    }
    .everything-table :global(thead th.kit-th) { box-shadow: none; }
    .everything-table :global(thead th.selection-header) { display: flex; align-items: center; width: 16px !important; }
    .data-row {
      display: grid;
      width: 100%;
      box-sizing: border-box;
      grid-template-columns: 16px minmax(0, 1fr) auto auto auto;
      grid-template-areas: 'kind people att size time' 'title title title title title' 'excerpt excerpt excerpt excerpt excerpt';
      align-content: center;
      column-gap: var(--control-gap);
      row-gap: var(--space-1);
      padding: var(--pane-pad-y) var(--pane-pad-x);
    }
    .everything-table :global(tbody .data-row > td) { display: block; padding: 0; }
    /* A state row fills the block too, or its message shrinks to the left edge. */
    .everything-table :global(tbody tr.state-row),
    .everything-table :global(tbody tr.state-row > td) { display: block; }
    .data-row:not(:has(.cell--size)) {
      grid-template-columns: 16px minmax(0, 1fr) auto auto;
      grid-template-areas: 'kind people att time' 'title title title title' 'excerpt excerpt excerpt excerpt';
    }
    .selection-cell { grid-area: kind; z-index: 1; }
    /* The tooltip sits inside this cell, so lift the cell over later rows' checkboxes. */
    .selection-cell:has(:global(.kit-tooltip)) { z-index: var(--z-tooltip); }
    .data-row:hover .selection-cell ~ .cell--kind :global(.row-kind), .data-row:focus-within .selection-cell ~ .cell--kind :global(.row-kind), .everything-table.selection-mode .selection-cell ~ .cell--kind :global(.row-kind) { visibility: hidden; }
    .data-row .cell--kind { grid-area: kind; justify-self: center; color: var(--artifact-ink); }
    .cell--kind :global(.row-kind__label) { display: none; }
    /* With Kind the only column, the mark sits beside the checkbox, across the row. */
    .data-row .cell--kind:has(.deleted-line) { display: flex; grid-column: 1 / -1; justify-self: start; gap: var(--control-gap); }
    .cell--kind:has(.deleted-line) :global(.row-kind) { width: 16px; }
    /* A card's height is fixed, so the mark shares the excerpt's line, or the subject's with no excerpt. */
    .data-row .cell--title:has(.deleted-line), .data-row .cell--excerpt:has(.deleted-line) { display: flex; align-items: center; gap: var(--space-2); }
    .cell--title:has(.deleted-line) > *, .cell--excerpt:has(.deleted-line) > * { min-width: 0; overflow: hidden; text-overflow: ellipsis; }
    .cell--title .deleted-line, .cell--excerpt .deleted-line { flex: none; margin-bottom: 0; }
    .data-row .cell--people { grid-area: people; font-weight: 500; }
    .data-row .cell--time { grid-area: time; font-size: var(--font-size-xs); }
    .cell--attachments { grid-area: att; }
    .no-attachments { display: none; }
    .data-row .cell--size { grid-area: size; font-size: var(--font-size-xs); }
    .cell--title { grid-area: title; }
    .data-row .cell--excerpt { grid-area: excerpt; color: var(--text-muted); font-size: var(--font-size-xs); }
    .skeleton-row { display: grid; width: 100%; box-sizing: border-box; grid-template-columns: minmax(0, 1fr); align-items: center; padding: 0 var(--pane-pad-x); }
    .everything-table :global(tbody .skeleton-row > td) { display: block; padding: 0; }
    .skeleton-cell:not(:first-child) { display: none; }
    /* A card row keeps the desktop columns: the checkbox column, then the card. */
    .everything-table--cards .data-row,
    .everything-table--cards .data-row:not(:has(.cell--size)) {
      grid-template-columns: minmax(0, 1fr);
      grid-template-areas: none;
      align-items: center;
      column-gap: 0;
      padding: 0;
    }
    .everything-table--cards .data-row:has(.selection-cell) { grid-template-columns: 32px minmax(0, 1fr); }
    .everything-table--cards .selection-cell { grid-area: auto; }
    .everything-table--cards :global(.kit-table > thead > tr) { padding: 0; }
    .everything-table--cards :global(thead th.selection-header) { justify-content: center; width: 32px !important; }
  }
</style>
