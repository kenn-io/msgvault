<script lang="ts">
  import type { Snippet } from 'svelte';
  import { Chip, IconButton, KbdBadge, overlayScrollbars, Tooltip } from '@kenn-io/kit-ui';
  import CircleHelp from '@lucide/svelte/icons/circle-help';
  import LogOut from '@lucide/svelte/icons/log-out';
  import PanelLeftClose from '@lucide/svelte/icons/panel-left-close';
  import PanelLeftOpen from '@lucide/svelte/icons/panel-left-open';
  import X from '@lucide/svelte/icons/x';

  import type { SavedView } from '../../api/generated/models';
  import type { ExploreWorkspace } from '../../explore/models';
  import SavedViewRow from './SavedViewRow.svelte';
  import type { JobsStore } from '../../jobs/jobs.svelte';
  import type { JobTarget } from '../../jobs/jobs';
  import { supportsSavedViewSchema, type CanonicalState } from '../../saved-views/canonical';
  import SyncStatusMenu from './SyncStatusMenu.svelte';
  import { DELETIONS_ITEM, NAVIGATION_ITEMS, SETTINGS_ITEM, type NavigationItem } from './navigation';

  interface Props {
    /** Replaces the wordmark while the sidebar is expanded. */
    corner?: Snippet;
    onPastRuns: () => void;
    active: ExploreWorkspace;
    collapsed: boolean;
    showCollapseToggle: boolean;
    jobs: JobsStore;
    onOpenJob: (target: JobTarget) => void;
    views?: SavedView[];
    deletionsStaged?: boolean;
    duplicateCount?: number;
    viewsError?: string;
    onRetryViews?: () => void;
    onNavigate: (id: ExploreWorkspace) => void;
    onToggleCollapsed: () => void;
    onOpenHelp: () => void;
    onCloseNavigation?: () => void;
    onLogout?: () => void;
    onOpenView?: (view: SavedView) => void;
    onRenameView?: (view: SavedView, name: string) => Promise<string | undefined>;
    onDescribeView?: (view: SavedView, description: string) => Promise<string | undefined>;
    onDeleteView?: (view: SavedView) => void;
  }

  let {
    corner = undefined,
    onPastRuns,
    active,
    collapsed,
    showCollapseToggle,
    jobs,
    onOpenJob,
    views = [],
    deletionsStaged = false,
    duplicateCount = 0,
    viewsError = undefined,
    onRetryViews = undefined,
    onNavigate,
    onToggleCollapsed,
    onOpenHelp,
    onCloseNavigation = undefined,
    onLogout = undefined,
    onOpenView = () => undefined,
    onRenameView = async () => undefined,
    onDescribeView = undefined,
    onDeleteView = () => undefined,
  }: Props = $props();

  const SettingsIcon = SETTINGS_ITEM.icon;
  const items = $derived(deletionsStaged ? [...NAVIGATION_ITEMS, DELETIONS_ITEM] : NAVIGATION_ITEMS);
  const groupedViews = $derived.by(() => {
    const messages: SavedView[] = [];
    const files: SavedView[] = [];
    for (const view of views) {
      const target = supportsSavedViewSchema(view.schema_version) &&
        (view.canonical_state as CanonicalState)?.presentation === 'files' ? files : messages;
      target.push(view);
    }
    return { messages, files };
  });

  function nestedViews(item: NavigationItem): SavedView[] {
    if (item.id === 'everything') return groupedViews.messages;
    if (item.id === 'files') return groupedViews.files;
    return [];
  }
</script>

<aside class="sidebar" class:sidebar--rail={collapsed} aria-label="Sidebar" {@attach overlayScrollbars({ axis: 'y' })}>
  <div class="sidebar__brand">{#if corner && !collapsed}<div class="sidebar__corner">{@render corner()}</div>{:else}msgvault{/if}{#if onCloseNavigation}<IconButton ariaLabel="Close navigation" onclick={onCloseNavigation}><X size={18} /></IconButton>{/if}</div>
  <nav aria-label="Primary">
    <ul>
      {#each items as item (item.id)}
        {@const Icon = item.icon}
        {@const nested = collapsed ? [] : nestedViews(item)}
        <li>
          <Tooltip text={item.label} side={collapsed ? 'right' : 'bottom'}>
            <button
              type="button"
              class="sidebar__item"
              aria-label={item.id === 'relationships' && duplicateCount > 0 ? `${item.label} ${duplicateCount >= 500 ? '500+' : duplicateCount}` : item.label}
              aria-current={(item.id === active) ? 'page' : undefined}
              onclick={() => onNavigate(item.id)}
            >
              <Icon size={18} aria-hidden="true" />
              {#if !collapsed}<span class="sidebar__label">{item.label}</span>{/if}
              {#if item.id === 'relationships' && duplicateCount > 0}<Chip size="sm">{duplicateCount >= 500 ? '500+' : duplicateCount}</Chip>{/if}
            </button>
          </Tooltip>
          {#if item.id === 'everything' && !collapsed && viewsError}
            <div class="sidebar__views-error" role="alert">
              <span>Couldn't load saved views.</span>
              <button type="button" onclick={onRetryViews}>Retry</button>
            </div>
          {/if}
          {#if nested.length > 0}
            <ul class="sidebar__views" aria-label={`${item.label} saved views`}>
              {#each nested as view (view.id)}
                <li><SavedViewRow {view} onOpen={onOpenView} onRename={onRenameView} onDescribe={onDescribeView} onDelete={onDeleteView} /></li>
              {/each}
            </ul>
          {/if}
        </li>
      {/each}
    </ul>
  </nav>
  <div class="sidebar__footer">
    <Tooltip text={SETTINGS_ITEM.label} side={collapsed ? 'right' : 'bottom'}>
      <button
        type="button"
        class="sidebar__item sidebar__item--footer"
        aria-label={SETTINGS_ITEM.label}
        aria-current={active === 'settings' ? 'page' : undefined}
        onclick={() => onNavigate('settings')}
      >
        <SettingsIcon size={18} aria-hidden="true" />
        {#if !collapsed}<span class="sidebar__label">{SETTINGS_ITEM.label}</span>{/if}
      </button>
    </Tooltip>
    <Tooltip text="Help" side={collapsed ? 'right' : 'bottom'}>
      <button type="button" class="sidebar__item sidebar__item--footer" aria-label="Help" onclick={onOpenHelp}>
        <CircleHelp size={18} aria-hidden="true" />
        {#if !collapsed}<span class="sidebar__label">Help</span><KbdBadge keys={['?']} />{/if}
      </button>
    </Tooltip>
    {#if onLogout}
      <Tooltip text="Log out" side={collapsed ? 'right' : 'bottom'}>
        <button type="button" class="sidebar__item sidebar__item--footer" aria-label="Log out" onclick={onLogout}>
          <LogOut size={18} aria-hidden="true" />
          {#if !collapsed}<span class="sidebar__label">Log out</span>{/if}
        </button>
      </Tooltip>
    {/if}
    <SyncStatusMenu {onPastRuns} store={jobs} {collapsed} onOpen={onOpenJob} />
    {#if showCollapseToggle}
      <Tooltip text={collapsed ? 'Expand sidebar' : 'Collapse sidebar'} side={collapsed ? 'right' : 'bottom'}>
        <button
          type="button"
          class="sidebar__item sidebar__item--footer"
          aria-label={collapsed ? 'Expand sidebar' : 'Collapse sidebar'}
          onclick={onToggleCollapsed}
        >
          {#if collapsed}
            <PanelLeftOpen size={18} aria-hidden="true" />
          {:else}
            <PanelLeftClose size={18} aria-hidden="true" /><span class="sidebar__label">Collapse</span>
          {/if}
        </button>
      </Tooltip>
    {/if}
  </div>
</aside>

<style>
  .sidebar {
    display: flex;
    width: var(--nav-width);
    height: 100%;
    flex-direction: column;
    gap: var(--space-3);
    padding: var(--space-3) var(--space-3);
    overflow-y: auto;
    background: var(--bg-sidebar, var(--bg-surface));
    border-right: 1px solid var(--border-default);
  }

  .sidebar--rail {
    width: var(--nav-rail-width);
    align-items: center;
    padding-inline: var(--space-3);
  }

  /* The same buttons serve both modes so focus survives a toggle; labels show as tooltips only in the rail. */
  .sidebar :global(.kit-tooltip-trigger) {
    display: flex;
    width: 100%;
  }

  .sidebar--rail :global(.kit-tooltip-trigger) {
    width: auto;
  }

  .sidebar:not(.sidebar--rail) :global(.kit-tooltip:not(.saved-view-reason)) {
    display: none;
  }

  .sidebar__brand {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-2);
    padding: var(--space-2) var(--pane-pad-x);
    color: var(--text-primary);
    font-size: var(--font-size-md);
    font-weight: 650;
  }

  /* The corner keeps a control's height when it is empty, and a picker in it
     fills the row and ellipsizes long names. */
  .sidebar__corner {
    flex: 1;
    min-width: 0;
    min-height: var(--control-h);
    font-size: var(--font-size-sm);
    font-weight: normal;
  }
  .sidebar__corner :global(.account-filter label),
  .sidebar__corner :global(.account-filter .kit-select-dropdown) {
    flex: 1;
    min-width: 0;
    max-width: none;
  }

  .sidebar--rail .sidebar__brand {
    visibility: hidden;
  }

  nav {
    flex: 1;
    padding-top: var(--space-3);
  }

  ul {
    display: flex;
    flex-direction: column;
    gap: var(--space-1);
    margin: 0;
    padding: 0;
    list-style: none;
  }

  .sidebar__views {
    margin: var(--space-1) 0 var(--space-3) calc(var(--pane-pad-x) + var(--space-4));
    border-left: 1px solid var(--border-muted);
  }

  .sidebar__views-error {
    margin-left: calc(var(--pane-pad-x) + var(--space-4));
    padding: var(--space-2) var(--pane-pad-x);
    color: var(--text-muted);
    font-size: var(--font-size-sm);
  }

  .sidebar__views-error button {
    padding: 0;
    border: 0;
    background: transparent;
    color: var(--text-secondary);
    text-decoration: underline;
    cursor: pointer;
  }

  .sidebar__item {
    display: flex;
    width: 100%;
    min-height: var(--nav-item-height);
    align-items: center;
    gap: var(--control-gap);
    padding: 0 var(--pane-pad-x);
    border: 0;
    border-radius: var(--radius-md);
    background: transparent;
    color: var(--text-secondary);
    font-size: var(--font-size-md);
    text-align: left;
    cursor: pointer;
  }

  .sidebar__item--footer {
    font-size: var(--font-size-sm);
  }

  .sidebar--rail .sidebar__item {
    width: var(--nav-item-height);
    min-height: var(--nav-item-height);
    justify-content: center;
    padding: 0;
  }

  @media (hover: none), (pointer: coarse) {
    .sidebar nav > ul > li,
    .sidebar .sidebar__views > li {
      display: grid;
      grid-template-columns: minmax(0, 1fr);
      grid-template-rows: minmax(44px, auto);
    }

    .sidebar--rail .sidebar__item {
      width: 44px;
      min-height: 44px;
    }

    .sidebar__footer .sidebar__item {
      min-height: 44px;
    }

    .sidebar--rail {
      padding-inline: 0;
    }
  }

  .sidebar__label {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .sidebar__item:hover {
    background: var(--bg-surface-hover);
    color: var(--text-primary);
  }

  .sidebar__item[aria-current='page'] {
    background: var(--selected-list-bg);
    color: var(--text-primary);
    font-weight: 600;
  }

  .sidebar__item :global(.kit-kbd-badge) {
    margin-left: auto;
  }

  .sidebar--rail li {
    position: relative;
  }

  .sidebar__footer {
    display: flex;
    flex-direction: column;
    gap: var(--space-1);
    padding-top: var(--space-3);
    border-top: 1px solid var(--border-muted);
  }
</style>
