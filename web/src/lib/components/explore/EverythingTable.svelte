<script lang="ts">
  import { Button, EmptyState, LoadError, MEDIA, overlayScrollbars, Tooltip, virtualSlice } from '@kenn-io/kit-ui';
  import { onDestroy, onMount, tick, untrack } from 'svelte';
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
  import { providerMailboxStatus } from '../../explore/mailbox-state';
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
    onScrollAnchor?: (key: string, offset: number) => void;
    onLoadMore?: () => Promise<unknown>;
    onLoadThroughEnd?: () => Promise<void>;
    onActiveKey?: (key: string) => void;
    onVisibleRows?: (rowKeys: string[]) => void;
    onRetry?: () => void;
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
    onRetry = undefined
  }: Props = $props();

  const compact = new MediaQuery(MEDIA.compact);
  const geometry = new RowGeometry();
  const cards = $derived(layout === 'cards');
  // A card holds a title, two lines of preview and a meta line, with room for a larger phone font.
  const CARD_HEIGHT = 88;
  const rowHeight = $derived(cards ? (geometry.height === undefined ? undefined : CARD_HEIGHT) : geometry.height);
  const OVERSCAN = 6;

  let tableHost = $state<HTMLElement>();
  let gridElement = $state<HTMLDivElement>();
  let headerElement = $state<HTMLDivElement>();
  let scrollTop = $state(0);
  let viewport = $state(360);
  let activeKey = $state<string | null>(untrack(() => focusedKey ?? rows[0]?.key ?? null));
  const visibleColumns = $derived(providedColumns);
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
    if (!gridElement || nextHeight === undefined || previousHeight === undefined || previousHeight === nextHeight) return;
    const element = gridElement;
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
      if (isRestoring && gridElement) suppressedScrollTop = gridElement.scrollTop;
    }
  });

  $effect(() => {
    const height = rowHeight;
    if (!gridElement || !scrollAnchor || height === undefined) return;
    const signature = anchorSignature(scrollAnchor);
    if (signature === restoredAnchor) return;
    const index = rows.findIndex((row) => row.key === scrollAnchor.key);
    if (index < 0) return;
    const element = gridElement;
    const target = index * height + Math.min(scrollAnchor.offset, height - 1);
    const intent = scrollIntent;
    restoredAnchor = signature;
    afterVirtualLayout(element, rows.length * height, () => {
      if (gridElement !== element || restoredAnchor !== signature || scrollIntent !== intent) return;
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

  const slice = $derived.by(() => {
    const height = rowHeight;
    if (height === undefined) return undefined;
    return virtualSlice({
      scrollTop,
      viewport,
      count: rows.length,
      overscan: OVERSCAN,
      fixedHeight: height,
      heightOf: () => height
    });
  });
  const renderedRows = $derived(slice ? rows.slice(slice.start, slice.end) : []);
  const accessibilityRowCount = $derived.by(() => {
    if (loading || loadingMore || unavailable || error || pageError) return undefined;
    if (rows.length === 0 || !slice || rowHeight === undefined) return 2;
    return (totalCount ?? rows.length) + 1;
  });

  $effect(() => {
    const keys = renderedRows.filter((row) => row.kind === 'conversation').map((row) => row.key);
    const signature = keys.join('\u0000');
    if (signature === visibleRowSignature) return;
    visibleRowSignature = signature;
    onVisibleRows?.(keys);
  });
  const activeIndex = $derived(activeKey ? rows.findIndex((row) => row.key === activeKey) : -1);
  const activeRow = $derived(activeIndex >= 0 ? rows[activeIndex] : undefined);
  const orderedKeys = $derived(rows.map((row) => row.key));
  const allLoadedSelected = $derived(
    orderedKeys.length > 0 && orderedKeys.every((key) => selection?.isSelected(key))
  );
  const someLoadedSelected = $derived(
    orderedKeys.some((key) => selection?.isSelected(key))
  );
  const selectionMode = $derived(selection?.mode === 'all_matching' || (selection?.count ?? 0) > 0);
  const template = $derived(
    [
      ...(selection ? ['32px'] : []),
      ...(cards ? ['minmax(0, 1fr)'] : visibleColumns.map((column) => {
        const configured = columnWidths[column];
        if (configured !== undefined) return `${configured}px`;
        if (column === 'kind') return 'minmax(86px, 0.7fr)';
        if (column === 'people') return 'minmax(150px, 1.2fr)';
        if (column === 'title') return 'minmax(180px, 1.5fr)';
        if (column === 'excerpt') return 'minmax(220px, 2fr)';
        if (column === 'time') return '112px';
        if (column === 'attachments') return '42px';
        return '76px';
      }))
    ].join(' ')
  );

  onMount(() => {
    if (!gridElement) return;
    viewport = measuredViewport(gridElement);
    if (typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(() => {
      if (gridElement) viewport = measuredViewport(gridElement);
    });
    observer.observe(gridElement);
    if (headerElement) observer.observe(headerElement);
    return () => observer.disconnect();
  });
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


  function scrollActiveIntoView(index: number): void {
    const height = rowHeight;
    if (!gridElement || height === undefined) return;
    const top = index * height;
    const bottom = top + height;
    const visibleHeight = measuredViewport(gridElement);
    let target = gridElement.scrollTop;
    if (top < target) target = top;
    else if (bottom > target + visibleHeight) target = bottom - visibleHeight;
    scrollTop = target;
    gridElement.scrollTop = target;
    scrollTop = gridElement.scrollTop;
  }

  function measuredViewport(element: HTMLDivElement): number {
    return tableViewportHeight(
      element.clientHeight,
      headerElement?.offsetHeight || 30,
      window.innerHeight
    );
  }

  function applyDensityRebase(
    element: HTMLDivElement,
    height: number,
    expectedScrollHeight: number,
    rebased: number,
    preservedKey: string | null,
  ): void {
    afterVirtualLayout(element, expectedScrollHeight, () => {
      if (gridElement !== element || previousRowHeight !== height) return;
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
    element: HTMLDivElement,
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

  function waitForVirtualLayout(element: HTMLDivElement, expectedScrollHeight: number): Promise<void> {
    return new Promise((resolve) => afterVirtualLayout(element, expectedScrollHeight, resolve));
  }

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
    if (!gridElement || gridElement.scrollHeight === 0) commandScrolling = false;
    else requestAnimationFrame(() => requestAnimationFrame(() => {
      commandScrolling = false;
    }));
    if (gridElement) await waitForVirtualLayout(gridElement, rows.length * height);
    scrollActiveIntoView(nextIndex);
    activeKey = nextKey;
    if (activeKey) onActiveKey?.(activeKey);
    await tick();
  }

  function editableTarget(target: EventTarget | null): boolean {
    const element = target as HTMLElement | null;
    return Boolean(
      element?.closest('input, textarea, select, [contenteditable]:not([contenteditable="false"]), iframe')
    );
  }

  async function handleKeydown(event: KeyboardEvent): Promise<void> {
    const height = rowHeight;
    if (event.target !== gridElement || editableTarget(event.target) || rows.length === 0 || height === undefined) return;
    if (event.metaKey || event.ctrlKey || event.altKey) return;
    if (event.key === 'j' || event.key === 'ArrowDown') await moveTo(activeIndex + 1);
    else if (event.key === 'k' || event.key === 'ArrowUp') await moveTo(activeIndex - 1);
    else if (event.key === 'Home') await moveTo(0);
    else if (event.key === 'End') {
      if (hasMore) await onLoadThroughEnd?.();
      await moveTo(rows.length - 1);
    }
    else if (event.key === 'PageDown') await moveTo(activeIndex + Math.max(1, Math.floor(viewport / height)));
    else if (event.key === 'PageUp') await moveTo(activeIndex - Math.max(1, Math.floor(viewport / height)));
    else if (event.key === ' ' && activeRow && selection) {
      selection.toggle(activeRow.key, activeIndex, rows.map((row) => row.key), event.shiftKey);
    } else if (event.key.toLowerCase() === 'a' && selection) {
      const firstVisible = Math.max(0, Math.ceil(scrollTop / height));
      const lastVisible = Math.min(
        rows.length - 1,
        Math.ceil((scrollTop + viewport) / height) - 1
      );
      selection.selectVisible(rows.slice(firstVisible, lastVisible + 1).map((row) => row.key));
    } else if (event.key === 'x' && selection) {
      selection.clear();
    } else if (event.key === 'Enter' && activeRow) {
      onOpen?.(activeRow);
    } else return;
    event.preventDefault();
  }

  function handleScroll(): void {
    scrollTop = gridElement?.scrollTop ?? 0;
    const height = rowHeight;
    if (height === undefined || !slice) return;
    if (densityRebasing || commandScrolling) return;
    if (suppressedScrollTop !== undefined) {
      const isProgrammaticRestoration = Math.abs(scrollTop - suppressedScrollTop) < 0.5;
      suppressedScrollTop = undefined;
      if (isProgrammaticRestoration) return;
    }
    const { index } = scrollPositionAnchor(scrollTop, height, rows.length);
    const row = rows[index];
    if (row && !restoring) {
      const lastVisible = Math.min(
        rows.length - 1,
        Math.ceil((scrollTop + viewport) / height) - 1
      );
      if (activeIndex < index || activeIndex > lastVisible) {
        activeKey = row.key;
        onActiveKey?.(row.key);
      }
      persistAnchor(height);
    }
    if (!restoring && hasMore && !loadingMore && slice.end >= rows.length - OVERSCAN) void onLoadMore?.();
  }

  function persistAnchor(height: number): void {
    const { index, offset } = scrollPositionAnchor(scrollTop, height, rows.length);
    const row = rows[index];
    if (row) onScrollAnchor?.(row.key, offset);
  }

  function toggleLoadedSelection(): void {
    if (allLoadedSelected) selection?.clear();
    else selection?.selectVisible(orderedKeys);
  }
</script>

<section class="everything-table" aria-label="Messages table" bind:this={tableHost}>
  <div
    class="table-grid"
    bind:this={gridElement}
    role="grid"
    aria-label="Messages results"
    aria-rowcount={accessibilityRowCount}
    aria-colcount={(cards ? 1 : visibleColumns.length) + (selection ? 1 : 0)}
    aria-busy={loading || loadingMore}
    aria-activedescendant={activeRow ? rowId(activeRow) : undefined}
    class:selection-mode={selectionMode}
    class:table-grid--cards={cards}
    style:--card-row-height={cards ? `${CARD_HEIGHT}px` : undefined}
    tabindex="0"
    onkeydown={handleKeydown}
    onscroll={handleScroll}
    {@attach overlayScrollbars({ host: tableHost, insetTop: () => headerElement })}
  >
    <div class="table-header" bind:this={headerElement} role="row" style:--row-template={template}>
      {#if selection}<span role="columnheader" class="selection-header">
        <SelectionCheckbox
          checked={allLoadedSelected}
          mixed={!allLoadedSelected && someLoadedSelected}
          label={allLoadedSelected ? 'Unselect all loaded items' : 'Select all loaded items'}
          inGrid
          onToggle={toggleLoadedSelection}
        />
      </span>{/if}
      {#if cards}
        <span role="columnheader" class="header-cell kit-sr-only">Conversation</span>
      {:else}
        {#each visibleColumns as column (column)}
          <span
            role="columnheader"
            class={['header-cell', `header-cell--${column}`, compact.current && 'kit-sr-only']}
            aria-label={column === 'attachments' ? 'Attachments' : undefined}
          >
            {column === 'attachments' ? '⌕' : EXPLORE_COLUMNS.find((entry) => entry.id === column)?.label}
          </span>
        {/each}
      {/if}
    </div>
    <div
      class="table-body"
      role="rowgroup"
    >
      {#if unavailable}
        <div role="row"><div role="gridcell" aria-colspan={visibleColumns.length + 1}><div class="cache-unavailable" role="alert">
            <strong>{unavailable.readiness === 'building' ? 'Preparing analytical cache' : 'Analytical cache unavailable'}</strong>
            <span>{unavailable.message}</span>
            {#if unavailable.readiness === 'building'}
              <span>This view will refresh automatically.</span>
            {:else}
              <span>Rebuild it with <code>{unavailable.recovery_action}</code>, then retry.</span>
              <div><Button label="Retry cache check" tone="info" surface="outline" onclick={() => onRetry?.()} /></div>
            {/if}
          </div>
        </div>
        </div>
      {:else if error}
        <div role="row"><div role="gridcell" aria-colspan={visibleColumns.length + 1}>
          <LoadError title={loadFailure && !loadFailure.explained ? "Can't load messages" : error} message={loadFailure?.message ?? error}
            code={loadFailure?.code} unreachable={loadFailure?.unreachable} onretry={() => onRetry?.()} align="top" />
          {#if errorAction}
            <div class="error-action"><Button label={errorAction.label} onclick={errorAction.onclick} /></div>
          {/if}
        </div></div>
      {:else if loading && rows.length === 0}
        <div class="skeletons">
          {#each { length: 10 } as _, index (index)}
            <div
              class="skeleton-row"
              data-testid="everything-skeleton"
              role="row"
              style:--row-template={template}
            >
              {#if selection}<span class="skeleton-cell selection-cell" role="gridcell"><i></i></span>{/if}
              {#each visibleColumns as column (column)}
                <span class="skeleton-cell" role="gridcell"><i></i></span>
              {/each}
            </div>
          {/each}
        </div>
      {:else if rows.length === 0}
        <div role="row"><div class="empty" role="gridcell" aria-colspan={visibleColumns.length + 1}>
          <EmptyState title="No items match this view" description="Adjust the search or clear filters to widen the view." />
        </div></div>
      {:else if !slice || rowHeight === undefined}
        <div role="row"><div role="gridcell" aria-colspan={visibleColumns.length + 1}><p class="empty" role="status">Preparing table layout…</p></div></div>
      {:else}
        <div class="virtual-spacer" style:height={`${slice.totalHeight}px`}>
          <div class="virtual-window" style:top={`${slice.topPad}px`}>
            {#each renderedRows as row, offset (row.key)}
              {@const index = slice.start + offset}
              <!-- svelte-ignore a11y_click_events_have_key_events, a11y_interactive_supports_focus --
                   The grid owns focus and opens its active row with Enter. -->
              <div
                class="data-row"
                class:data-row--active={index === activeIndex}
                class:data-row--selected={selection?.isSelected(row.key)}
                class:data-row--inspected={inspectedKey === row.key}
                id={rowId(row)}
                data-row-key={row.key}
                role="row"
                aria-rowindex={index + 2}
                aria-selected={selection?.isSelected(row.key)}
                aria-current={inspectedKey === row.key ? 'true' : undefined}
                style:--row-template={template}
                onpointerdown={() => {
                  activeKey = row.key;
                  onActiveKey?.(row.key);
                  // Scrolling the grid into view here would move the row out
                  // from under the pointer before mouseup, and the click would be lost.
                  gridElement?.focus({ preventScroll: true });
                }}
                onclick={() => onOpen?.(row)}
              >
                {#if selection}<span class="selection-cell" role="gridcell">
                  <SelectionCheckbox
                    checked={selection.isSelected(row.key)}
                    label={`${selection.isSelected(row.key) ? 'Unselect' : 'Select'} ${cards ? cardTitle(row) : row.title || 'item'}`}
                    inGrid
                    onToggle={(range) => {
                      activeKey = row.key;
                      onActiveKey?.(row.key);
                      selection?.toggle(row.key, index, orderedKeys, range);
                    }}
                  />
                </span>{/if}
                {#if cards}
                  <span class="cell cell--card" role="gridcell"><ConversationCard {row} /></span>
                {:else}
                  {#each visibleColumns as column (column)}
                    <span class={`cell cell--${column}`} role="gridcell">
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
                        <strong>{row.title || '(untitled)'}</strong>
                        {@const mailboxStatus = providerMailboxStatus(row, filters)}
                        {#if mailboxStatus}<span class="mailbox-status">{mailboxStatus}</span>{/if}
                      {:else if column === 'excerpt'}
                        {row.match.strongest_excerpt || row.preview}
                        {#if row.match.lexical_match_count !== undefined}
                          <span class="match-count">{row.match.lexical_match_count} lexical matches</span>
                        {/if}
                      {:else if column === 'time'}
                        <time datetime={row.occurred_at} data-mono>{formatTime(row.occurred_at)}</time>
                      {:else if column === 'attachments'}
                        {#if row.has_attachments}
                          <span class="attachment" aria-label={`${row.attachment_count} attachments`}>⌕</span>
                        {:else}
                          <span class="no-attachments" aria-label="No attachments">—</span>
                        {/if}
                      {:else if column === 'size'}
                        <span data-mono>{formatBytes(row.attachment_size)}</span>
                      {/if}
                    </span>
                  {/each}
                {/if}
              </div>
            {/each}
          </div>
        </div>
      {/if}
      {#if pageError}
        <!-- A failed cursor page keeps the rows already loaded. While the
             cursor survived (a transient failure), offer a quiet retry that
             re-attempts the same page; a terminal failure dropped the
             cursor, so the only recovery is reloading the view. -->
        <div role="row"><div role="gridcell" aria-colspan={visibleColumns.length + 1}>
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
        </div></div>
      {/if}
      {#if loadingMore}
        <div role="row"><div role="gridcell" aria-colspan={visibleColumns.length + 1}>
          <div class="page-progress" role="status">Loading more… {rows.length.toLocaleString()} loaded</div>
        </div></div>
      {/if}
    </div>
  </div>
</section>

<style>
  .error-action {
    display: flex;
    justify-content: center;
  }
  /* The message's own bottom padding would set the action apart from its buttons. */
  [role='gridcell'] > :global(.kit-empty-state:has(~ .error-action)) {
    padding-bottom: var(--space-4);
  }
  .cell--people :global(.kit-tooltip) { white-space: normal; overflow-wrap: anywhere; }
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

  .table-header,
  .data-row {
    display: grid;
    align-items: center;
    grid-template-columns: var(--row-template);
  }

  .table-grid {
    display: flex;
    min-height: 0;
    flex: 1;
    flex-direction: column;
    overflow: auto;
    overflow-anchor: none;
    outline: none;
  }

  .table-grid:focus-visible {
    outline: none;
  }

  /* Column headers use the small sentence-case label voice; the sheen under the
   * header hairline gives the sticky edge its machined depth. */
  .table-header {
    position: sticky;
    z-index: 1;
    top: 0;
    flex: 0 0 auto;
    min-height: 30px;
    border-bottom: 1px solid var(--border-default);
    background: var(--bg-surface);
    box-shadow: 0 1px 0 var(--hairline-sheen);
    color: var(--text-muted);
    font-size: var(--font-size-2xs);
    font-weight: 600;
  }

  .header-cell--time,
  .header-cell--size {
    text-align: right;
  }

  .table-header span,
  .cell {
    min-width: 0;
    padding: 0 var(--space-4);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .selection-header,
  .selection-cell {
    display: grid;
    min-width: 0;
    place-items: center;
  }

  .selection-cell :global(.selection-checkbox) {
    opacity: 0;
    transform: scale(0.9);
    transition: opacity 80ms ease-out, transform 80ms ease-out;
  }

  .data-row:hover .selection-cell :global(.selection-checkbox),
  .data-row:focus-within .selection-cell :global(.selection-checkbox),
  .table-grid.selection-mode .selection-cell :global(.selection-checkbox) {
    opacity: 1;
    transform: scale(1);
  }

  .table-body {
    position: relative;
    min-height: 200px;
    flex: 0 0 auto;
  }

  .virtual-spacer {
    position: relative;
    min-width: 900px;
  }

  .virtual-window {
    position: absolute;
    inset: 0 0 auto;
  }

  .data-row,
  .skeleton-row {
    height: var(--table-row-height);
    border-bottom: 1px solid var(--border-muted);
  }

  /* Cards are taller than lines, stripe-free, and fill their row. */
  .table-grid--cards .virtual-spacer { min-width: 0; }
  .table-grid--cards .data-row { height: var(--card-row-height); }
  .table-grid--cards .data-row:nth-child(even) { background: transparent; }
  .table-grid--cards .data-row:hover { background: var(--bg-surface-hover); }
  .table-grid--cards .data-row--inspected { background: var(--selected-list-bg); }
  .table-grid--cards .cell--card { height: 100%; padding: 0; white-space: normal; }

  .data-row {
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
    box-shadow: inset 2px 0 0 var(--accent-blue);
  }

  .table-grid:focus-visible .data-row--active:not(.data-row--selected):not(.data-row--inspected) {
    background: color-mix(in srgb, var(--accent-blue) 8%, var(--bg-surface));
  }

  /* Selected rows read as one block: the fill and the 3px accent run under each
   * row's divider, so neither a stripe nor a rule breaks them. */
  .data-row.data-row--selected,
  .table-grid--cards .data-row.data-row--selected {
    border-start-start-radius: 0;
    border-end-start-radius: 0;
    border-bottom-color: transparent;
    background: linear-gradient(to right, var(--accent-blue) 3px, var(--selected-list-bg, var(--selected-bg)) 3px);
    box-shadow: none;
  }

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
    box-shadow: inset 2px 0 0 var(--accent-blue);
  }

  .mailbox-status { display: block; color: var(--text-muted); font-size: var(--font-size-xs); overflow-wrap: anywhere; }

  .cell--title strong {
    color: var(--text-primary);
    font-weight: 600;
  }

  .cell--time,
  .cell--attachments,
  .cell--size {
    color: var(--text-muted);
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

  .skeletons {
    min-height: 200px;
  }

  .skeleton-row {
    grid-template-columns: var(--row-template);
    display: grid;
    align-items: center;
  }

  .skeleton-cell {
    min-width: 0;
    padding: 0 var(--space-4);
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

  .page-error {
    position: sticky;
    bottom: 0;
    display: flex;
    align-items: center;
    justify-content: center;
    gap: var(--space-3);
    padding: var(--space-2) var(--space-4);
    background: var(--bg-surface);
    color: var(--text-danger);
    font-size: var(--font-size-xs);
  }

  .page-progress {
    position: sticky;
    bottom: 0;
    padding: var(--space-2) var(--space-4);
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
  @media (max-width: 640px) {
    .virtual-spacer { min-width: 0; }
    .data-row {
      grid-template-columns: 16px minmax(0, 1fr) auto auto auto;
      grid-template-areas: 'kind people att size time' 'title title title title title' 'excerpt excerpt excerpt excerpt excerpt';
      align-content: center;
      column-gap: var(--control-gap);
      row-gap: var(--space-1);
      padding: var(--pane-pad-y) var(--pane-pad-x);
    }
    .cell, .selection-cell { padding: 0; }
    .data-row:not(:has(.cell--size)) {
      grid-template-columns: 16px minmax(0, 1fr) auto auto;
      grid-template-areas: 'kind people att time' 'title title title title' 'excerpt excerpt excerpt excerpt';
    }
    .selection-cell { grid-area: kind; z-index: 1; }
    .data-row:hover .selection-cell ~ .cell--kind, .data-row:focus-within .selection-cell ~ .cell--kind, .selection-mode .selection-cell ~ .cell--kind { visibility: hidden; }
    .cell--kind { grid-area: kind; justify-self: center; color: var(--artifact-ink); }
    .cell--kind :global(.row-kind__label) { display: none; }
    .cell--people { grid-area: people; font-weight: 500; }
    .cell--time { grid-area: time; font-size: var(--font-size-xs); }
    .cell--attachments { grid-area: att; }
    .no-attachments { display: none; }
    .cell--size { grid-area: size; font-size: var(--font-size-xs); }
    .cell--title { grid-area: title; }
    .cell--excerpt { grid-area: excerpt; color: var(--text-muted); font-size: var(--font-size-xs); }
    .table-header { grid-template-columns: 16px; padding: 0 var(--pane-pad-x); box-shadow: none; }
    .table-header .selection-header { padding: 0; }
    .skeleton-row { grid-template-columns: minmax(0, 1fr); }
    .skeleton-cell:not(:first-child) { display: none; }
    /* A card row keeps the desktop columns: the checkbox column, then the card. */
    .table-grid--cards .data-row,
    .table-grid--cards .data-row:not(:has(.cell--size)) {
      grid-template-columns: var(--row-template);
      grid-template-areas: none;
      column-gap: 0;
      padding: 0;
    }
    .table-grid--cards .selection-cell,
    .table-grid--cards .cell--card { grid-area: auto; }
    .table-grid--cards .table-header { grid-template-columns: var(--row-template); padding: 0; }
  }
</style>
