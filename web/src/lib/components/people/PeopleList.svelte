<script module lang="ts">
  export interface PeopleRow {
    /** `cluster:N`, `domain:name`, or `person:N` for a saved person listed on its own. */
    key: string;
    label: string;
    /** "42 messages", or the organization for a saved person. */
    detail: string;
    cadence?: string;
    cadenceOverdue?: boolean;
    lastAt?: string;
    saved: boolean;
    /** The saved profile also covers another row. */
    sharedProfile?: boolean;
    domain: boolean;
  }
</script>

<script lang="ts">
  import type { Snippet } from 'svelte';
  import {
    Button,
    Chip,
    FilterDropdown,
    EmptyState,
    IconButton,
    overlayScrollbars,
    SegmentedControl,
    SelectDropdown,
    Tooltip,
    type FilterDropdownSection,
  } from '@kenn-io/kit-ui';
  import BookmarkCheck from '@lucide/svelte/icons/bookmark-check';
  import X from '@lucide/svelte/icons/x';

  import type { ExploreCacheUnavailable } from '../../explore/models';
  import { ExploreSelectionState } from '../../explore/state.svelte';
  import { compactDate as relativeDate } from '../../util/dates';
  import type { RelationshipFacet } from '../../relationships/models';
  import IdentityAvatar from '../common/IdentityAvatar.svelte';
  import SelectionCheckbox from '../common/SelectionCheckbox.svelte';

  const LOAD_MORE_PROXIMITY_PX = 240;

  interface FilterChip {
    id: string;
    label: string;
    onremove: () => void;
  }

  interface Props {
    cadenceControls?: Snippet;
    blocked?: boolean;
    rows: PeopleRow[];
    loading: boolean;
    loadingMore?: boolean;
    pageRecovery?: 'retry' | 'reload' | null;
    hasMore?: boolean;
    /** "99 people" once the total is known. */
    countLabel?: string;
    error: string | null;
    degraded: ExploreCacheUnavailable | null;
    buildingCache?: boolean;
    onBuildCache?: () => void;
    facet: RelationshipFacet;
    savedOnly: boolean;
    query: string;
    activeKey: string | null;
    selection: ExploreSelectionState;
    filterSections: FilterDropdownSection[];
    filterCount: number;
    onResetFilters: () => void;
    chips: FilterChip[];
    sort: string;
    sortOptions: Array<{ value: string; label: string }>;
    /** Linking requires observed people, in addition to a selection count. */
    canMerge: boolean;
    canDelete?: boolean;
    onDelete?: () => void;
    onFacetChange: (facet: RelationshipFacet) => void;
    onSortChange: (value: string) => void;
    onOpen: (key: string) => void;
    onLoadMore?: () => void;
    onRetry?: () => void;
    onMerge: () => void;
  }

  let {
    rows,
    cadenceControls,
    blocked = false,
    loading,
    loadingMore = false,
    pageRecovery = null,
    hasMore = false,
    countLabel = '',
    error,
    degraded,
    buildingCache = false,
    onBuildCache = undefined,
    facet,
    savedOnly,
    query,
    activeKey,
    selection,
    filterSections,
    filterCount,
    onResetFilters,
    chips,
    sort,
    sortOptions,
    canMerge,
    canDelete = false,
    onDelete,
    onFacetChange,
    onSortChange,
    onOpen,
    onLoadMore = undefined,
    onRetry = undefined,
    onMerge,
  }: Props = $props();

  let listHost = $state<HTMLElement>();
  let gridElement = $state<HTMLDivElement>();
  let focusKey = $state<string | null>(null);
  let pointerFocus = $state(false);

  const orderedKeys = $derived(rows.map((row) => row.key));
  const focusIndex = $derived(focusKey === null ? -1 : orderedKeys.indexOf(focusKey));
  const anySelected = $derived(selection.count > 0);

  $effect(() => {
    if (focusKey !== null && orderedKeys.includes(focusKey)) return;
    focusKey = activeKey && orderedKeys.includes(activeKey) ? activeKey : (orderedKeys[0] ?? null);
  });

  function editableTarget(target: EventTarget | null): boolean {
    return Boolean((target as HTMLElement | null)?.closest('input, textarea, select, [contenteditable]:not([contenteditable="false"])'));
  }

  function moveTo(index: number): void {
    if (rows.length === 0) return;
    const next = Math.max(0, Math.min(rows.length - 1, index));
    focusKey = rows[next]!.key;
    const key = focusKey;
    Array.from(gridElement?.querySelectorAll<HTMLElement>('[data-row-key]') ?? [])
      .find((element) => element.dataset.rowKey === key)
      ?.scrollIntoView({ block: 'nearest' });
  }

  function handleKeydown(event: KeyboardEvent): void {
    pointerFocus = false;
    if (editableTarget(event.target) || rows.length === 0) return;
    if (event.metaKey || event.ctrlKey || event.altKey) return;
    if (event.key === 'j' || event.key === 'ArrowDown') moveTo(focusIndex + 1);
    else if (event.key === 'k' || event.key === 'ArrowUp') moveTo(focusIndex - 1);
    else if (event.key === 'Enter' && focusIndex >= 0) onOpen(rows[focusIndex]!.key);
    else if (event.key === ' ' && focusIndex >= 0 && !rows[focusIndex]!.domain) {
      selection.toggle(rows[focusIndex]!.key, focusIndex, orderedKeys, event.shiftKey);
    } else return;
    event.preventDefault();
    event.stopPropagation();
  }

  function handleScroll(): void {
    if (!gridElement || !hasMore || loadingMore || loading) return;
    const remaining = gridElement.scrollHeight - gridElement.scrollTop - gridElement.clientHeight;
    if (remaining <= LOAD_MORE_PROXIMITY_PX) onLoadMore?.();
  }

  function selectAllLoaded(): void {
    selection.selectVisible(rows.filter((row) => !row.domain).map((row) => row.key));
  }
</script>

<aside class="people-list" aria-label="People" bind:this={listHost}>
  <div class="toolbar touch-controls">
    <div class="toolbar-row">
      <SegmentedControl
        ariaLabel="List"
        value={facet}
        options={[
          { value: 'people', label: 'People' },
          { value: 'domains', label: 'Domains' },
        ]}
        onchange={(value) => onFacetChange(value as RelationshipFacet)}
      />
      {#if facet === 'people'}
        <FilterDropdown
          label="Filter"
          sections={filterSections}
          badgeCount={filterCount}
          resetLabel="Clear filters"
          onReset={onResetFilters}
          searchable
          searchPlaceholder="Find a filter"
        />
      {/if}
      <SelectDropdown class="sort-select" title="Sort" value={sort} options={sortOptions} onchange={onSortChange} />
    </div>
    {#if chips.length > 0}
      <div class="chips">
        {#each chips as chip (chip.id)}
          <Chip size="sm" tone="neutral" uppercase={false}>
            {chip.label}
            {#snippet trailing()}
              <IconButton size="sm" ariaLabel={`Remove ${chip.label}`} onclick={chip.onremove}>
                <X size={12} aria-hidden="true" />
              </IconButton>
            {/snippet}
          </Chip>
        {/each}
      </div>
    {/if}
    {@render cadenceControls?.()}
    {#if countLabel && rows.length > 0 && !degraded}<span class="count" aria-live="polite">{countLabel}</span>{/if}
  </div>

  {#if blocked}
    <!-- The controls explain the incompatible context; no unrelated rows or empty claim. -->
  {:else if degraded && (buildingCache || degraded.readiness === 'building')}
    <EmptyState title="Preparing the people list…" />
  {:else if error && (degraded || rows.length === 0)}
    <EmptyState title={error}>{#if onRetry}<Button label="Retry" onclick={onRetry} />{/if}</EmptyState>
  {:else if degraded}
    <EmptyState title="The people list needs the analytics cache"><Button label="Build the people list" onclick={onBuildCache} /></EmptyState>
  {:else}
    {#if error}
      <div class="list-error" role="alert">
        <span>{error}</span>
        {#if pageRecovery === 'reload'}<Button size="sm" surface="outline" label="Reload" onclick={onRetry} />
        {:else if hasMore}<Button size="sm" surface="outline" label="Retry" onclick={() => onLoadMore?.()} />{/if}
      </div>
    {/if}
    <div
      class="rows"
      class:selection-mode={anySelected}
      class:pointer-focus={pointerFocus}
      role="grid"
      aria-label="People results"
      aria-busy={loading || loadingMore}
      tabindex="0"
      data-scroll
      bind:this={gridElement}
      onkeydown={handleKeydown}
      onscroll={handleScroll}
      {@attach overlayScrollbars({ host: listHost })}
    >
      {#if loading && rows.length === 0}
        <p class="list-status" role="status">Loading…</p>
      {:else if rows.length === 0}
        <EmptyState
          title={query.trim() || filterCount > 0 ? 'No matches' : facet === 'domains' ? 'No domains yet' : 'No people yet'}
        />
      {:else}
        {#each rows as row, index (row.key)}
          <!-- svelte-ignore a11y_click_events_have_key_events, a11y_interactive_supports_focus --
               The grid owns focus and opens its active row with Enter. -->
          <div
            class="row"
            class:open={row.key === activeKey}
            class:focus={row.key === focusKey}
            role="row"
            data-row-key={row.key}
            aria-selected={row.key === activeKey}
            onpointerdown={() => {
              pointerFocus = true;
              focusKey = row.key;
              gridElement?.focus();
            }}
            onclick={(event) => {
              if (event.button === 0) onOpen(row.key);
            }}
          >
            <div role="gridcell">
              <span class="avatar-slot">
                <!-- kit-ui-check-ignore: this tile gives way to selection while the row is hovered or focused. -->
                <span class="avatar">
                  <IdentityAvatar label={row.label} seed={row.key} shape={row.domain ? 'domain' : 'person'} size={32} />
                </span>
                {#if !row.domain}
                  <SelectionCheckbox
                    checked={selection.isSelected(row.key)}
                    label={`${selection.isSelected(row.key) ? 'Unselect' : 'Select'} ${row.label}`}
                    inGrid
                    onToggle={(range) => { focusKey = row.key; selection.toggle(row.key, index, orderedKeys, range); }}
                  />
                {/if}
              </span>
              <div class="body">
                <div class="line">
                  <span class="name" title={row.label}>{row.label}</span>
                  {#if row.saved && !savedOnly}
                    <Tooltip text="Saved"><span class="saved" role="img" aria-label="Saved"><BookmarkCheck size={12} aria-hidden="true" /></span></Tooltip>
                  {/if}
                  {#if row.lastAt}<span class="when" data-mono>{relativeDate(row.lastAt)}</span>{/if}
                </div>
                {#if row.detail || row.sharedProfile}<span class="detail" data-mono>{[row.detail, row.sharedProfile ? 'Shared profile' : ''].filter(Boolean).join(' · ')}</span>{/if}
                {#if row.cadence}<span class="cadence" class:overdue={row.cadenceOverdue}>{row.cadence}</span>{/if}
              </div>
            </div>
          </div>
        {/each}
        {#if loadingMore}<p class="list-status" role="status">Loading…</p>{/if}
      {/if}
    </div>
  {/if}

  {#if selection.count > 0}
    <div class="selection-bar" data-toolbar><span>{selection.count} selected</span>
      <Button label="Select loaded" onclick={selectAllLoaded} /><Button label="Clear selection" onclick={() => selection.clear()} />
      <Button label="Merge" disabled={!canMerge} onclick={onMerge} />
      {#if canDelete}<Button label="Delete" tone="danger" onclick={onDelete} />{/if}
    </div>
  {/if}
</aside>

<style>
  .selection-bar { display: flex; align-items: center; gap: var(--control-gap); flex-wrap: wrap; padding: var(--space-3); }
  .people-list {
    display: flex;
    min-width: 0;
    min-height: 0;
    height: 100%;
    flex: 1;
    flex-direction: column;
    overflow: hidden;
    background: var(--bg-primary);
  }

  .toolbar {
    display: flex;
    flex-direction: column;
    gap: var(--control-gap);
    padding: var(--pane-pad-y) var(--pane-pad-x);
    border-bottom: 1px solid var(--border-muted);
  }

  .toolbar-row {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--control-gap);
  }

  .toolbar-row :global(.sort-select) {
    min-width: 0;
  }

  .toolbar-row > :global(*) {
    flex: none;
  }

  .chips {
    display: flex;
    flex-wrap: wrap;
    gap: var(--control-gap);
  }

  .count {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }

  .rows {
    display: flex;
    min-height: 0;
    flex: 1;
    flex-direction: column;
    overflow: auto;
    outline: none;
  }

  .rows:focus-visible:not(.pointer-focus) {
    outline: var(--focus-ring);
    outline-offset: -2px;
  }

  .row {
    flex: none;
    cursor: default;
    border-start-start-radius: 0;
    border-end-start-radius: 0;
    box-shadow: inset 2px 0 0 transparent;
  }

  /* A 52 row: the 32 avatar, 12, then the text block, both centered on the row, 16 from the pane's sides.
   * A one-line row has no reserved second line, so its name centers on the avatar. */
  .row [role='gridcell'] {
    display: flex;
    min-height: var(--person-list-item-h);
    box-sizing: border-box;
    align-items: center;
    gap: var(--space-box);
    padding: 0 var(--space-pane);
  }

  .row:hover {
    background: var(--bg-surface-hover);
  }

  .row.focus:not(.open) {
    background: var(--bg-surface-hover);
  }

  .row.open {
    border-start-start-radius: 0;
    border-end-start-radius: 0;
    background: var(--selected-list-bg);
    box-shadow: inset 2px 0 0 var(--accent-blue);
  }

  .avatar-slot {
    position: relative;
    display: grid;
    width: 32px;
    height: 32px;
    flex: none;
    place-items: center;
  }

  /* kit-ui-check-ignore: the custom identity tile swaps with the selection control. */
  .avatar,
  .avatar-slot :global(.selection-checkbox) {
    position: absolute;
    transition:
      opacity 80ms ease-out,
      transform 80ms ease-out;
  }

  .avatar-slot :global(.selection-checkbox) {
    opacity: 0;
    transform: scale(0.9);
  }

  /* kit-ui-check-ignore: the tile gives way to selection while a row is active. */
  .row:hover .avatar,
  /* kit-ui-check-ignore: the tile gives way to selection while a row is active. */
  .row:focus-within .avatar,
  /* kit-ui-check-ignore: the tile gives way to selection while a row is active. */
  .rows.selection-mode .avatar {
    opacity: 0;
    transform: scale(0.9);
  }

  .row:hover .avatar-slot :global(.selection-checkbox),
  .row:focus-within .avatar-slot :global(.selection-checkbox),
  .rows.selection-mode .avatar-slot :global(.selection-checkbox) {
    opacity: 1;
    transform: scale(1);
  }

  /* Body over Meta, with no gap: the line heights carry the spacing. */
  .body {
    display: flex;
    min-width: 0;
    flex: 1;
    flex-direction: column;
  }

  .line {
    display: flex;
    align-items: center;
    gap: var(--space-group);
  }

  .name {
    min-width: 0;
    overflow: hidden;
    color: var(--text-primary);
    font-size: var(--type-body-size);
    line-height: var(--type-body-line);
    font-weight: var(--font-weight-medium, 500);
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .saved {
    display: inline-flex;
    flex: none;
    color: var(--accent-blue);
  }

  .when {
    flex: none;
    margin-left: auto;
    color: var(--text-muted);
    font-size: var(--type-small-size);
    line-height: var(--type-small-line);
  }

  .detail {
    overflow: hidden;
    color: var(--text-muted);
    font-size: var(--type-meta-size);
    line-height: var(--type-meta-line);
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .cadence { color: var(--text-muted); font-size: var(--font-size-xs); overflow-wrap: anywhere; }
  .cadence.overdue { color: var(--status-warning-ink); }

  .list-status {
    margin: 0;
    padding: var(--pane-pad-y) var(--pane-pad-x);
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }

  .list-error {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--control-gap);
    padding: var(--pane-pad-y) var(--pane-pad-x);
    background: color-mix(in srgb, var(--accent-red) 10%, transparent);
    color: var(--text-primary);
    font-size: var(--font-size-xs);
  }
</style>
