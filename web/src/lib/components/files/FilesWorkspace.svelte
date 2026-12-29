<script lang="ts" module>
  import { formatDate } from '../../util/format';
  function people(row: FileSearchRow): string {
    const labels = row.participant_labels ?? [];
    const domains = row.participant_domains ?? [];
    return [...labels, ...domains].join(', ') || '—';
  }
  function relationship(row: FileSearchRow | PersonFileSearchRow): string {
    const provenance = (row as Partial<PersonFileSearchRow>).person_provenance;
    if (!provenance) return '—';
    const labels: string[] = [];
    if (provenance.directions?.includes('from_person')) labels.push('From them');
    if (provenance.directions?.includes('to_person')) {
      const roles = (provenance.roles ?? []).filter((role) => role === 'to' || role === 'cc' || role === 'bcc');
      labels.push(`To them${roles.length ? ` (${roles.join(', ')})` : ''}`);
    }
    if (provenance.directions?.includes('group')) labels.push('Group conversation');
    return labels.join(' · ') || '—';
  }
  function availability(row: FileSearchRow): string {
    if (row.content_state === 'local_content') return 'Local content';
    if (row.content_state === 'unverified') return 'Not checked';
    if (row.content_state === 'missing_blob') return 'File missing';
    if (row.content_state === 'url_only') return 'URL only';
    return 'Metadata only';
  }
</script>

<script lang="ts">
  import InlineNotice from '../common/InlineNotice.svelte';
  import EmptyLine from '../common/EmptyLine.svelte';
  import {
    searchDomainFiles as generatedSearchDomainFiles,
    searchFiles as generatedSearchFiles,
    searchParticipantFiles as generatedSearchParticipantFiles,
    searchPersonFiles as generatedSearchPersonFiles,
  } from '../../api/generated/exploration/exploration';
  import {
    Button,
    Checkbox,
    isComposingKey,
    LoadError,
    MEDIA,
    overlayScrollbars,
    SearchInput,
    SegmentedControl,
    Toggle,
    Tooltip,
    virtualSlice,
  } from '@kenn-io/kit-ui';
  import { onDestroy, tick, untrack, type Snippet } from 'svelte';
  import { MediaQuery } from 'svelte/reactivity';
  import type { APIClient } from '../../api/client';
  import ArrowDownIcon from '@lucide/svelte/icons/arrow-down';
  import ArrowUpIcon from '@lucide/svelte/icons/arrow-up';
  import { sourceDisplayName } from '../../sources/labels';
  import { ExploreAPIError, refreshPending, servedEngine } from '../../explore/api';
  import { watchCacheRefresh } from '../../explore/refresh-watch';
  import { loadFailureFrom, type LoadFailure } from '../../explore/loader.svelte';
  import { analyticalAuthority } from '../../explore/authority';
  import { FILE_FAMILY_LABELS, fileTypeLabel } from '../../explore/labels';
  import type {
    ExploreCacheUnavailable,
    ExplorePredicate,
    FileMIMEFamily,
    FileSearchResponse,
    FileSearchRow,
    FileSearchSort,
    PersonFileDirection,
    PersonFileSearchResponse,
    PersonFileSearchRow,
  } from '../../explore/models';
  import { isRetryableStatus } from '../../relationships/controller.svelte';
  import { rebaseVirtualScroll, RowGeometry, tableViewportHeight } from '../../theme/preferences.svelte';
  import { formatBytes } from '../../util/format';
  import { reportError, reportAction, reportSearch, reportWhenVisible } from '../../telemetry/actions';
  import { VISUAL_MODELS_DOWNLOAD } from '../../operations/labels';
  import { visualReadiness } from '../../search/visual-ready.svelte';
  import RowKind from '../explore/RowKind.svelte';
  import FileFilters from './FileFilters.svelte';
  import FileViewer from './FileViewer.svelte';
  import PersonMediaGallery from './PersonMediaGallery.svelte';

  type IdentityFileScope =
    | {
        kind: 'person';
        id: number;
      }
    /** A durable Directory person; unlike analytical participants it uses the People API. */
    | {
        kind: 'durable-person';
        id: number;
      }
    | {
        kind: 'domain';
        domain: string;
      };
  interface PendingRestoration {
    generation: number;
    epoch: number;
    activeKey: string | null;
  }
  type WorkspaceFileRow = FileSearchRow | PersonFileSearchRow;
  const ALL_MIME_FAMILIES: FileMIMEFamily[] = [
    'image',
    'pdf',
    'audio',
    'video',
    'text',
    'document',
    'archive',
    'other',
  ];
  const PERSON_MEDIA_FAMILIES: FileMIMEFamily[] = ['image', 'video'];
  const PERSON_FILE_FAMILIES: FileMIMEFamily[] = ['pdf', 'audio', 'text', 'document', 'archive', 'other'];
  const PERSON_PRESENTATIONS = [
    { value: 'media', label: 'Media' },
    { value: 'files', label: 'Files' },
  ];
  interface Props {
    submitted?: boolean;
    client: APIClient;
    predicate: ExplorePredicate;
    identityScope?: IdentityFileScope;
    expectedAuthority?: string;
    embedded?: boolean;
    showHeader?: boolean;
    toolbar?: Snippet<[Snippet, () => void, boolean]>;
    fileCount?: number | null;
    fileCountLoading?: boolean;
    sort: FileSearchSort;
    filenameQuery?: string;
    mimeFamilies?: FileMIMEFamily[];
    personPresentation?: 'media' | 'files';
    personDirections?: PersonFileDirection[];
    activeKey?: string | null;
    selectedKey?: string | null;
    restorationEpoch?: number;
    onSortChange?: (sort: FileSearchSort) => void;
    onActiveKey?: (key: string) => void;
    onSelectedKey?: (key: string | null, options?: { replace?: boolean }) => void;
    onFilenameQueryChange?: (query: string) => void;
    onMIMEFamiliesChange?: (families: FileMIMEFamily[]) => void;
    onPersonPresentationChange?: (presentation: 'media' | 'files') => void;
    onPersonDirectionsChange?: (directions: PersonFileDirection[]) => void;
    onRestorationComplete?: (epoch: number) => void;
    onConfigureVisualSearch?: () => void;
    /** A search by meaning found it off; the caller changes the predicate to search by words. */
    onSearchByMeaningOff?: () => void;
    onOpenTaskSettings?: () => void;
    onOpenItem?: (entryKey: string) => void;
    onOpenConversation?: (entryKey: string, messageID: number, conversationID: number) => void;
  }
  let {
    submitted = $bindable(false),
    client,
    predicate,
    identityScope = undefined,
    expectedAuthority = undefined,
    embedded = false,
    showHeader = true,
    toolbar = undefined,
    fileCount = $bindable(null),
    fileCountLoading = $bindable(false),
    sort,
    filenameQuery = '',
    mimeFamilies = [],
    personPresentation: providedPersonPresentation = 'files',
    personDirections: providedPersonDirections = ['from_person'],
    activeKey: providedActiveKey = null,
    selectedKey = null,
    restorationEpoch = undefined,
    onSortChange = undefined,
    onActiveKey = undefined,
    onSelectedKey = undefined,
    onFilenameQueryChange = undefined,
    onMIMEFamiliesChange = undefined,
    onPersonPresentationChange = undefined,
    onPersonDirectionsChange = undefined,
    onRestorationComplete = undefined,
    onConfigureVisualSearch = undefined,
    onSearchByMeaningOff = undefined,
    onOpenTaskSettings = undefined,
    onOpenItem = undefined,
    onOpenConversation = undefined,
  }: Props = $props();
  const visual = visualReadiness();
  const compact = new MediaQuery(MEDIA.compact);
  const geometry = new RowGeometry('--table-short-row-height');
  const rowHeight = $derived(geometry.height);
  const OVERSCAN = 6;
  let rows = $state<WorkspaceFileRow[]>([]);
  let totalCount = $state(0);
  $effect(() => {
    fileCount = loading || error || unavailable ? null : totalCount;
    fileCountLoading = loading;
  });
  let nextCursor = $state<string>();
  let loading = $state(true);
  let loadingMore = $state(false);
  let error = $state('');
  // Set beside `error` when a request failed, not for client-side notices.
  let loadFailure = $state<LoadFailure>();
  let rejectedImages = $state(0);
  $effect(() => { rejectedImages; if (error || pageError || unavailable && unavailable.readiness !== 'building') return reportError(() => client, () => predicate.query?.trim() || hostedVisualSearch ? 'search' : 'other'); });
  let pageError = $state('');
  let unavailable = $state<ExploreCacheUnavailable>();
  let tableHost = $state<HTMLElement>();
  let grid = $state<HTMLDivElement>();
  let headerElement = $state<HTMLDivElement>();
  let viewport = $state(360);
  let scrollTop = $state(0);
  let activeKey = $state<string | null>(untrack(() => providedActiveKey));
  let viewerFile = $state<WorkspaceFileRow>();
  const viewerIndex = $derived(viewerFile ? rows.findIndex((row) => row.key === viewerFile?.key) : -1);
  let pendingViewerKey = $state<string | null>(null);
  let viewerReturnFocus = $state<HTMLElement>();
  let returningViewerKey: string | null = null;
  let previousRestorationEpoch = untrack(() => restorationEpoch);
  let controller: AbortController | undefined;
  let cacheBuildRetry: ReturnType<typeof setTimeout> | undefined;
  let stopRefreshWatch: (() => void) | undefined;
  let generation = 0;
  let cacheRevision = '';
  let pageAuthority = '';
  let seenCursors = new Set<string>();
  let requestSignature = '';
  let previousRowHeight = untrack(() => rowHeight);
  let pendingRestoration = $state<PendingRestoration>();
  let hostedVisualSearch = $state(false);
  let visualQuery = $state('');
  let visualQueryDraft = $state('');
  // Why the built-in model can't rank this listing yet; while set, its pages are ordinary matches.
  let visualNotice = $state('');
  let visualQueryDebounce: ReturnType<typeof setTimeout> | undefined;
  // Set only while one input event is being handled.
  let composingInput = false;
  // Each committed visual query is a billable hosted embedding request, so
  // keystrokes edit a local draft and commit only after a typing pause.
  function commitVisualQuery(value: string) {
    visualQueryDraft = value;
    clearTimeout(visualQueryDebounce);
    if (composingInput) return;
    if (value) removeVisualImage();
    visualQueryDebounce = setTimeout(() => {
      visualQuery = visualQueryDraft.trim();
    }, 600);
  }
  // Closing Filter removes the box before any compositionend, so take its text then.
  function commitVisualQueryOnRemoval(box: Element) {
    const input = box.querySelector('input')!;
    return () => commitVisualQuery(input.value);
  }
  let visualImageBase64 = $state('');
  let visualImageName = $state('');
  let visualImageRevision = $state(0);
  let visualImageSelection = 0;
  let visualImageInput = $state<HTMLInputElement>();
  let completingRestoration = '';
  // The restoration epoch that has not been acknowledged yet. It outlives a
  // cursor failure inside restoreDeepState so retry and reload can resume the
  // deep restoration instead of abandoning later-page targets. Cleared only
  // when the epoch is acknowledged or the request signature changes.
  let unacknowledgedRestorationEpoch: number | undefined;
  let previousSelectedKey = untrack(() => selectedKey);
  let personPresentation = $state<'media' | 'files'>(untrack(() => providedPersonPresentation));
  let personDirections = $state<PersonFileDirection[]>(untrack(() => providedPersonDirections));
  const personScoped = $derived(identityScope?.kind === 'person' || identityScope?.kind === 'durable-person');
  const visibleMIMEFamilies = $derived(
    personScoped ? (personPresentation === 'media' ? PERSON_MEDIA_FAMILIES : PERSON_FILE_FAMILIES) : ALL_MIME_FAMILIES,
  );
  const effectiveMIMEFamilies = $derived.by(() => {
    if (!personScoped) return mimeFamilies;
    const selected = mimeFamilies.filter((family) => visibleMIMEFamilies.includes(family));
    return selected.length > 0 ? selected : visibleMIMEFamilies;
  });
  const columnCount = $derived(8 + (personScoped ? 1 : 0));
  // Flexible columns shrink to ellipsis; below MIN_TABLE_WIDTH the grid scrolls sideways instead.
  const columns = $derived(
    [
      '112px',
      'minmax(0, 1.5fr)',
      'minmax(0, 1fr)',
      '82px',
      ...(personScoped ? ['minmax(0, 1.2fr)'] : []),
      'minmax(0, 1fr)',
      'minmax(0, 1fr)',
      'minmax(0, 1.3fr)',
      '120px',
    ].join(' '),
  );
  const mediaRows = $derived(rows as PersonFileSearchRow[]);
  $effect(() => {
    personPresentation = providedPersonPresentation;
  });
  $effect(() => {
    personDirections = providedPersonDirections;
  });
  $effect(() => {
    const signature = JSON.stringify({
      predicate,
      identityScope,
      expectedAuthority,
      sort,
      filenameQuery,
      mimeFamilies: effectiveMIMEFamilies,
      directions: personScoped ? personDirections : undefined,
      personPresentation: personScoped ? personPresentation : undefined,
      restorationEpoch,
      hostedVisualSearch,
      visualQuery,
      visualImageName,
      visualImageRevision,
    });
    signature;
    if (signature === requestSignature && !submitted) return;
    const isInitialLoad = requestSignature === '';
    requestSignature = signature;
    const restoring = restorationEpoch !== previousRestorationEpoch;
    previousRestorationEpoch = restorationEpoch;
    unacknowledgedRestorationEpoch = restorationEpoch;
    // The refreshed context may exclude the file the viewer is showing —
    // close it rather than let its download/open actions keep targeting a
    // file outside the new predicate or identity scope. A controlled
    // selection becomes pending until the refreshed listing resolves its
    // row (reopening the viewer with fresh data) or settles without it.
    // The initial load is exempt: there is no stale viewer yet, and deep
    // restoration owns resolving a mount-time controlled selection.
    if (!isInitialLoad) {
      if (restoring && !selectedKey) returningViewerKey = untrack(() => viewerFile?.key) ?? null;
      viewerFile = undefined;
      pendingViewerKey = untrack(() => selectedKey) ?? null;
    }
    const { generation: currentGeneration, signal } = restartListing();
    void loadPage(currentGeneration, undefined, signal).then((loaded) => {
      if (loaded) return restoreDeepState(currentGeneration, restorationEpoch, signal);
    });
  });
  $effect(() => {
    if (providedActiveKey && rows.some((row) => row.key === providedActiveKey)) activeKey = providedActiveKey;
  });
  // Controlled-selection sync: history navigation (Back/Forward) rewrites
  // selectedKey from the URL, so a transition to null must also close an open
  // viewer. Only a transition closes it — an unchanged null selection leaves
  // locally opened viewers alone when this component is used uncontrolled.
  // A transition to a key whose row has not loaded yet must also close the
  // stale viewer immediately — its download and open actions would target the
  // previous file — and remember the requested key until it resolves or the
  // listing settles without it.
  $effect(() => {
    const controlledKey = selectedKey;
    const keyChanged = controlledKey !== previousSelectedKey;
    previousSelectedKey = controlledKey;
    if (controlledKey) {
      const file = rows.find((row) => row.key === controlledKey);
      if (file) {
        viewerFile = file;
        pendingViewerKey = null;
      } else if (keyChanged) {
        viewerFile = undefined;
        pendingViewerKey = controlledKey;
      }
    } else if (keyChanged) {
      viewerFile = undefined;
      pendingViewerKey = null;
    }
  });
  const pendingViewerState = $derived.by(() => {
    if (!pendingViewerKey || viewerFile) return undefined;
    if (rows.some((row) => row.key === pendingViewerKey)) return undefined;
    if (loading || loadingMore) return 'pending';
    if (error || pageError || unavailable) return 'missing';
    return nextCursor ? 'pending' : 'missing';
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
      heightOf: () => height,
    });
  });
  const renderedRows = $derived(slice ? rows.slice(slice.start, slice.end) : []);
  const accessibilityRowCount = $derived.by(() => {
    if (loading || loadingMore || unavailable || error) return undefined;
    if (rows.length === 0 || !slice || rowHeight === undefined) return 2;
    return totalCount + 1;
  });
  const activeIndex = $derived(activeKey ? rows.findIndex((row) => row.key === activeKey) : -1);
  const activeRow = $derived(activeIndex >= 0 ? rows[activeIndex] : rows[0]);
  const renderedActiveRow = $derived(
    activeRow && renderedRows.some((row) => row.key === activeRow.key) ? activeRow : undefined,
  );
  $effect(() => {
    const pending = pendingRestoration;
    const height = rowHeight;
    if (!pending || height === undefined) return;
    const signature = `${pending.generation}:${pending.epoch}`;
    if (completingRestoration === signature) return;
    completingRestoration = signature;
    void completeDeepRestoration(pending, height, signature);
  });
  $effect(() => {
    const nextHeight = rowHeight;
    const previousHeight = previousRowHeight;
    previousRowHeight = nextHeight;
    if (!grid || nextHeight === undefined || previousHeight === undefined || previousHeight === nextHeight) return;
    const element = grid;
    const rebased = rebaseVirtualScroll(scrollTop, previousHeight, nextHeight, activeIndex, untrack(() => viewport));
    const expectedScrollHeight = rows.length * nextHeight;
    requestAnimationFrame(() => applyDensityRebase(element, nextHeight, expectedScrollHeight, rebased));
  });
  $effect(() => {
    const element = grid;
    const header = headerElement;
    if (!element || !header) return;
    viewport = measuredViewport(element, header);
    if (typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(() => {
      viewport = measuredViewport(element, header);
    });
    observer.observe(element);
    observer.observe(header);
    return () => observer.disconnect();
  });
  onDestroy(() => {
    controller?.abort();
    clearCacheBuildRetry();
    geometry.destroy();
  });
  function restartListing(): {
    generation: number;
    signal: AbortSignal;
  } {
    const currentGeneration = ++generation;
    clearCacheBuildRetry();
    controller?.abort();
    const nextController = new AbortController();
    controller = nextController;
    rows = [];
    totalCount = 0;
    nextCursor = undefined;
    cacheRevision = '';
    pageAuthority = '';
    seenCursors = new Set<string>();
    error = '';
    loadFailure = undefined;
    pageError = '';
    unavailable = undefined;
    visualNotice = '';
    pendingRestoration = undefined;
    completingRestoration = '';
    loading = true;
    return { generation: currentGeneration, signal: nextController.signal };
  }
  export function reloadListing(): void {
    // Reload restarts from page one; when a restoration epoch is still
    // unacknowledged the deep restoration restarts against the fresh listing.
    const epoch = unacknowledgedRestorationEpoch;
    const { generation: currentGeneration, signal } = restartListing();
    void loadPage(currentGeneration, undefined, signal).then((loaded) => {
      if (loaded) return restoreDeepState(currentGeneration, epoch, signal);
    });
  }
  let pageLoad: Promise<boolean> | undefined;
  function loadPage(currentGeneration: number, cursor: string | undefined, signal: AbortSignal): Promise<boolean> {
    pageLoad = requestPage(currentGeneration, cursor, signal);
    return pageLoad;
  }
  async function requestPage(
    currentGeneration: number,
    cursor: string | undefined,
    signal: AbortSignal,
  ): Promise<boolean> {
    if (cursor) {
      if (seenCursors.has(cursor)) {
        failPaging('Pagination stopped because the server repeated a cursor without progress.');
        return false;
      }
    }
    const searchSubmitted = !cursor && submitted;
    submitted = false;
    const requestPredicate = { ...predicate };
    const body = {
      predicate: requestPredicate,
      sort,
      limit: 500,
      ...(filenameQuery ? { filename_query: filenameQuery } : {}),
      ...(hostedVisualSearch && !visualNotice && visualQuery.trim() ? { visual_query: visualQuery.trim() } : {}),
      ...(hostedVisualSearch && visualImageBase64 ? { visual_image_base64: visualImageBase64 } : {}),
      ...(effectiveMIMEFamilies.length ? { mime_families: effectiveMIMEFamilies } : {}),
      ...(cursor ? { cursor } : {}),
    };
    let searchResponse;
    try {
      searchResponse =
        identityScope?.kind === 'durable-person'
          ? await generatedSearchPersonFiles(
              { id: identityScope.id },
              { ...body, directions: personDirections },
              {
                ...client,
                signal,
              },
            )
          : identityScope?.kind === 'person'
            ? await generatedSearchParticipantFiles(
                { id: identityScope.id },
                { ...body, directions: personDirections },
                {
                  ...client,
                  signal,
                },
              )
            : identityScope?.kind === 'domain'
              ? await generatedSearchDomainFiles({ domain: identityScope.domain }, body, {
                  ...client,
                  signal,
                })
              : await generatedSearchFiles(body, {
                  ...client,
                  signal,
                });
    } catch (cause: unknown) {
      if (!signal.aborted && currentGeneration === generation) {
        const message = cause instanceof Error ? cause.message : 'Files could not be loaded.';
        // A network throw is transient: keep the cursor so a retry can
        // re-attempt the same page.
        if (cursor) pageError = message;
        else {
          error = message;
          loadFailure = loadFailureFrom(cause);
        }
        loading = false;
        loadingMore = false;
      }
      return false;
    }
    const { data, error: responseError, response } = searchResponse;
    if (signal.aborted || currentGeneration !== generation) return false;
    loading = false;
    loadingMore = false;
    if (!data) {
      const message =
        responseError && typeof responseError === 'object' && 'message' in responseError
          ? String(responseError.message)
          : 'Files could not be loaded.';
      // Cursor-page failures must not wipe the rows already loaded. A
      // transient status (429, 5xx — including a 503 mid-scroll) keeps the
      // cursor and surfaces a retryable page error; any other status (e.g. a
      // revision-changed 409) rejected the cursor itself, so retrying it
      // would fail forever — clear it and offer a reload instead.
      if (cursor) {
        if (isRetryableStatus(response.status)) pageError = message;
        else failPaging(message);
      } else if (visual?.local && body.visual_query && new ExploreAPIError(response.status, responseError).code === 'visual_search_not_ready') {
        visualNotice = message;
        visual.downloadUnannounced = false;
        loading = true;
        return requestPage(currentGeneration, undefined, signal);
      } else if (onSearchByMeaningOff && requestPredicate.search_mode !== 'full_text' && new ExploreAPIError(response.status, responseError).code === 'vector_not_enabled') {
        loading = true;
        submitted = searchSubmitted;
        onSearchByMeaningOff();
      } else if (response.status === 503 && isCacheUnavailable(responseError)) {
        unavailable = responseError;
        if (responseError.readiness === 'building') {
          cacheBuildRetry = setTimeout(() => {
            cacheBuildRetry = undefined;
            if (currentGeneration === generation && !signal.aborted) { submitted = searchSubmitted; reloadListing(); }
          }, 1000);
        }
      } else {
        error = message;
        loadFailure = loadFailureFrom(new ExploreAPIError(response.status, responseError));
      }
      return false;
    }
    const result = data as FileSearchResponse | PersonFileSearchResponse;
    const authority = analyticalAuthority(result);
    if (!cursor) {
      if (expectedAuthority && authority !== expectedAuthority) {
        failPaging('Results changed while loading related files. Reload this view.');
        return false;
      }
      cacheRevision = result.cache_revision;
      pageAuthority = authority;
    } else if (result.cache_revision !== cacheRevision || authority !== pageAuthority) {
      failPaging('Results changed while loading another page. Reload this view.');
      return false;
    }
    if (!cursor) {
      if (visual && body.visual_query) visual.downloadUnannounced = false;
      reportWhenVisible(() => reportSearch(client, requestPredicate.query ?? '', requestPredicate.search_mode ?? 'full_text', searchSubmitted && !body.visual_query && !body.visual_image_base64 ? (result.files ?? []).length : undefined), signal);
      if (body.visual_query || body.visual_image_base64) reportWhenVisible(() => {
        if (searchSubmitted && (result.files ?? []).length === 0) void reportAction(client, 'search_empty', 'search_type', 'semantic');
        return reportAction(client, 'search_run', 'search_type', 'semantic');
      }, signal);
    }
    if (cursor) seenCursors.add(cursor);
    error = '';
    pageError = '';
    const previousCount = rows.length;
    const merged = new Map(rows.map((row) => [row.key, row]));
    for (const row of result.files ?? []) merged.set(row.key, row);
    rows = [...merged.values()];
    totalCount = result.total_count;
    const followingCursor = result.next_cursor;
    if (followingCursor && (followingCursor === cursor || seenCursors.has(followingCursor))) {
      failPaging('Pagination stopped because the server repeated a cursor without progress.');
      return false;
    }
    if (cursor && followingCursor && rows.length === previousCount) {
      failPaging('Pagination stopped because the next page made no row progress.');
      return false;
    }
    nextCursor = followingCursor;
    if (!cursor && refreshPending(response)) {
      clearCacheBuildRetry();
      stopRefreshWatch = watchCacheRefresh(client, servedEngine(response), () => {
        stopRefreshWatch = undefined;
        if (currentGeneration === generation && !signal.aborted) { submitted = searchSubmitted; reloadListing(); }
      });
    }
    if (!activeKey && rows[0]) {
      activeKey = rows[0].key;
      onActiveKey?.(activeKey);
    }
    return true;
  }
  function clearCacheBuildRetry(): void {
    stopRefreshWatch?.();
    stopRefreshWatch = undefined;
    if (cacheBuildRetry === undefined) return;
    clearTimeout(cacheBuildRetry);
    cacheBuildRetry = undefined;
  }
  function isCacheUnavailable(value: unknown): value is ExploreCacheUnavailable {
    return typeof value === 'object' && value !== null && 'readiness' in value && 'recovery_action' in value;
  }
  function failPaging(message: string): void {
    error = message;
    loadFailure = undefined;
    nextCursor = undefined;
    loading = false;
    loadingMore = false;
  }
  async function restoreDeepState(
    currentGeneration: number,
    epoch: number | undefined,
    signal: AbortSignal | undefined,
  ): Promise<void> {
    if (epoch === undefined || !signal) return;
    const focusKey = returningViewerKey ?? providedActiveKey;
    const targets = [focusKey, selectedKey].filter((key): key is string => Boolean(key));
    while (
      currentGeneration === generation &&
      !signal.aborted &&
      nextCursor &&
      targets.some((key) => !rows.some((row) => row.key === key))
    ) {
      loadingMore = true;
      if (!(await loadPage(currentGeneration, nextCursor, signal))) return;
    }
    if (currentGeneration !== generation || signal.aborted) return;
    if (focusKey && rows.some((row) => row.key === focusKey)) {
      activeKey = focusKey;
    }
    pendingRestoration = {
      generation: currentGeneration,
      epoch,
      activeKey: focusKey,
    };
  }
  async function completeDeepRestoration(
    pending: PendingRestoration,
    height: number,
    signature: string,
  ): Promise<void> {
    try {
      if (!isCurrentRestoration(pending)) return;
      const target = pending.activeKey ? rows.find((row) => row.key === pending.activeKey) : undefined;
      if (target) activeKey = target.key;
      await tick();
      if (!isCurrentRestoration(pending) || !grid) return;
      if (target) {
        const index = rows.findIndex((row) => row.key === target.key);
        if (index < 0) return;
        grid.scrollTop = index * height;
        scrollTop = grid.scrollTop;
        await tick();
        if (!isCurrentRestoration(pending) || !renderedRows.some((row) => row.key === target.key)) return;
        if (!grid?.querySelector(`#${rowID(target)}`)) return;
      }
      if (returningViewerKey && target) {
        onActiveKey?.(target.key);
        grid.focus();
      }
      returningViewerKey = null;
      pendingRestoration = undefined;
      if (unacknowledgedRestorationEpoch === pending.epoch) unacknowledgedRestorationEpoch = undefined;
      onRestorationComplete?.(pending.epoch);
    } finally {
      if (completingRestoration === signature) completingRestoration = '';
    }
  }
  function isCurrentRestoration(pending: PendingRestoration): boolean {
    return (
      pending.generation === generation &&
      pendingRestoration?.generation === pending.generation &&
      pendingRestoration.epoch === pending.epoch
    );
  }
  async function loadMore(): Promise<void> {
    if (loadingMore) { await pageLoad; return; }
    if (!nextCursor || !controller) return;
    pageError = '';
    // A transient cursor failure may have interrupted restoreDeepState. Resume
    // the restoration loop so later-page targets are still found, scrolled to,
    // and the epoch acknowledged only after focus completes. pendingRestoration
    // set means the loop already handed off; page normally in that case.
    if (unacknowledgedRestorationEpoch !== undefined && pendingRestoration === undefined) {
      const loadedCount = rows.length;
      await restoreDeepState(generation, unacknowledgedRestorationEpoch, controller.signal);
      if (rows.length > loadedCount || pageError || error || !nextCursor) return;
    }
    loadingMore = true;
    await loadPage(generation, nextCursor, controller.signal);
  }
  // The last ticked box can't be cleared: a person's files need a direction.
  function isOnlyPersonDirection(direction: PersonFileDirection): boolean {
    return personDirections.length === 1 && personDirections[0] === direction;
  }

  function togglePersonDirection(direction: PersonFileDirection): void {
    if (personDirections.includes(direction)) {
      personDirections = personDirections.filter((value) => value !== direction);
      onPersonDirectionsChange?.(personDirections);
      return;
    }
    const order: PersonFileDirection[] = ['from_person', 'to_person', 'group'];
    personDirections = order.filter((value) => value === direction || personDirections.includes(value));
    onPersonDirectionsChange?.(personDirections);
  }
  function choosePersonPresentation(presentation: 'media' | 'files'): void {
    if (personPresentation === presentation) return;
    personPresentation = presentation;
    onPersonPresentationChange?.(presentation);
    onMIMEFamiliesChange?.([]);
  }
  function chooseSort(field: FileSearchSort['field']): void {
    const direction = sort.field === field && sort.direction === 'asc' ? 'desc' : 'asc';
    onSortChange?.({ field, direction });
  }
  function rowID(row: WorkspaceFileRow): string {
    return `file-row-${row.id}`;
  }
  function open(row: WorkspaceFileRow, returnFocus: HTMLElement | undefined = grid, options: { replace?: boolean } | undefined = undefined): void {
    activeKey = row.key;
    onActiveKey?.(row.key);
    viewerReturnFocus = returnFocus;
    viewerFile = row;
    pendingViewerKey = null;
    onSelectedKey?.(row.key, options);
  }
  async function step(delta: -1 | 1): Promise<void> {
    const current = viewerFile;
    if (!current || viewerIndex < 0) return;
    const target = viewerIndex + delta;
    if (target < 0 || target >= totalCount) return;
    if (target >= rows.length) { await loadMore(); await tick(); }
    if (viewerFile !== current || !rows[target]) return;
    move(target);
    if (nextCursor && !pageError && target >= rows.length - OVERSCAN) void loadMore();
    const gallery = viewerReturnFocus?.closest('.media-gallery');
    const returnFocus = gallery?.querySelector<HTMLElement>(`[data-file-id="${rows[target].id}"]`) ?? viewerReturnFocus;
    open(rows[target], returnFocus, { replace: true });
  }
  function move(index: number): void {
    const height = rowHeight;
    if (height === undefined) return;
    const next = Math.max(0, Math.min(rows.length - 1, index));
    const row = rows[next];
    if (!row) return;
    activeKey = row.key;
    onActiveKey?.(row.key);
    const top = next * height;
    const visibleHeight = grid && headerElement ? measuredViewport(grid, headerElement) : viewport;
    if (grid && top < grid.scrollTop) grid.scrollTop = top;
    else if (grid && top + height > grid.scrollTop + visibleHeight) grid.scrollTop = top + height - visibleHeight;
  }
  function measuredViewport(element: HTMLDivElement, header: HTMLDivElement | undefined): number {
    return tableViewportHeight(element.clientHeight, header?.offsetHeight || 34, window.innerHeight);
  }
  function applyDensityRebase(
    element: HTMLDivElement,
    height: number,
    expectedScrollHeight: number,
    rebased: number,
  ): void {
    if (grid !== element || previousRowHeight !== height) return;
    if (!element.isConnected) return;
    if (
      element.scrollHeight !== 0 &&
      (element.scrollHeight < expectedScrollHeight || element.clientHeight > window.innerHeight)
    ) {
      requestAnimationFrame(() => applyDensityRebase(element, height, expectedScrollHeight, rebased));
      return;
    }
    element.scrollTop = rebased;
    scrollTop = element.scrollTop;
  }
  function pageRowCount(height: number): number {
    const visibleHeight = grid && headerElement ? measuredViewport(grid, headerElement) : viewport;
    return Math.max(1, Math.floor(visibleHeight / height));
  }
  async function moveAcrossLoadedBoundary(index: number): Promise<void> {
    if (index < rows.length || !nextCursor || loadingMore) {
      move(index);
      return;
    }
    const loadedCount = rows.length;
    await loadMore();
    await tick();
    if (rows.length > loadedCount) move(index);
  }
  function handleKeydown(event: KeyboardEvent): void {
    const height = rowHeight;
    if (event.target !== grid || rows.length === 0 || height === undefined) return;
    if (event.key === 'ArrowDown' || event.key === 'j') move(activeIndex + 1);
    else if (event.key === 'ArrowUp' || event.key === 'k') move(activeIndex - 1);
    else if (event.key === 'PageDown') void moveAcrossLoadedBoundary(activeIndex + pageRowCount(height));
    else if (event.key === 'PageUp') move(activeIndex - pageRowCount(height));
    else if (event.key === 'Home') move(0);
    else if (event.key === 'End') move(rows.length - 1);
    else if (event.key === 'Enter') open(rows[Math.max(0, activeIndex)]!, event.currentTarget as HTMLElement);
    else return;
    event.preventDefault();
  }
  function handleScroll(): void {
    scrollTop = grid?.scrollTop ?? 0;
    if (!slice) return;
    if (nextCursor && !loadingMore && slice.end >= rows.length - OVERSCAN) void loadMore();
  }
  async function chooseVisualImage(event: Event): Promise<void> {
    const input = event.currentTarget as HTMLInputElement;
    const file = input.files?.[0];
    if (!file) return;
    const selection = ++visualImageSelection;
    if (file.size > 20 * 1024 * 1024) {
      error = 'Visual query images must be 20 MiB or smaller.';
      loadFailure = undefined;
      rejectedImages += 1;
      input.value = '';
      return;
    }
    const dataURL = await new Promise<string>((resolve, reject) => {
      const reader = new FileReader();
      reader.onerror = () => reject(reader.error ?? new Error('Could not read the query image.'));
      reader.onload = () => resolve(String(reader.result));
      reader.readAsDataURL(file);
    });
    if (selection !== visualImageSelection) return;
    submitted = true;
    visualQuery = visualQueryDraft = '';
    visualImageName = file.name;
    visualImageBase64 = dataURL.slice(dataURL.indexOf(',') + 1);
    visualImageRevision += 1;
    clearTimeout(visualQueryDebounce);
  }
  function removeVisualImage(): void {
    if (!visualImageBase64 && !visualImageName) return;
    visualImageBase64 = '';
    visualImageName = '';
    visualImageRevision += 1;
  }
  function clearVisualSearch(): void {
    clearTimeout(visualQueryDebounce);
    visualQuery = visualQueryDraft = '';
    visualImageSelection += 1;
    removeVisualImage();
    if (visualImageInput) visualImageInput.value = '';
  }
</script>

{#snippet sortHeader(field: FileSearchSort['field'], label: string)}
  <!-- kit-ui-check-ignore: the virtualized div grid owns focus and deep restoration; kit TableHeaderCell renders a <th> and needs kit Table. -->
  <span class={`header--${field}`} role="columnheader" aria-sort={sort.field === field ? (sort.direction === 'asc' ? 'ascending' : 'descending') : 'none'}>
    <button type="button" aria-label={`Sort by ${label.toLowerCase()}`} onclick={() => chooseSort(field)}>
      {label}
      {#if sort.field === field}
        {#if sort.direction === 'asc'}<ArrowUpIcon size="12" aria-hidden="true" />{:else}<ArrowDownIcon size="12" aria-hidden="true" />{/if}
      {/if}
    </button>
  </span>
{/snippet}

<svelte:element
  this={embedded ? (showHeader ? 'section' : 'div') : 'main'}
  class="files-workspace"
  aria-label={embedded && !showHeader ? undefined : 'Files'}
>
  {#if showHeader}
    <header class="workspace-header">
      <div><h1>{personScoped ? 'Attachments' : 'Files'}</h1></div>
      {#if !loading && !error && !unavailable}
        <span aria-live="polite"
          >{totalCount.toLocaleString()} {personPresentation === 'media' && personScoped ? 'media items' : 'files'}</span
        >
      {/if}
    </header>
  {/if}

  {#snippet controls()}
  <div class="file-controls" aria-label="File filters">
    {#if personScoped}
      <SegmentedControl
        options={PERSON_PRESENTATIONS}
        value={personPresentation}
        ariaLabel="Attachment presentation"
        onchange={(value) => choosePersonPresentation(value as 'media' | 'files')}
      />
      <div class="direction-controls" aria-label="Relationship directions">
        <Checkbox
          checked={personDirections.includes('from_person')}
          label="From them"
          disabled={isOnlyPersonDirection('from_person')}
          onchange={() => togglePersonDirection('from_person')}
        />
        <Checkbox
          checked={personDirections.includes('to_person')}
          label="To them"
          disabled={isOnlyPersonDirection('to_person')}
          onchange={() => togglePersonDirection('to_person')}
        />
        <Checkbox
          checked={personDirections.includes('group')}
          label="Group conversations"
          disabled={isOnlyPersonDirection('group')}
          onchange={() => togglePersonDirection('group')}
        />
      </div>
    {/if}
    {#if visual?.ready}<Toggle bind:checked={hostedVisualSearch} label="Visual search" />{:else if onConfigureVisualSearch}<span>Visual search · <Button size="sm" label="Set up" onclick={onConfigureVisualSearch} /></span>{/if}
    {#if hostedVisualSearch}
      <!-- A word an input method is still composing waits. Capture reads that before the
           box reports the text; no composition outlives its event, since a rebuilt box
           never gets its compositionend. -->
      <label
        {@attach commitVisualQueryOnRemoval}
        oninputcapture={(event) => { composingInput = (event as unknown as InputEvent).isComposing; }}
        oninput={() => { composingInput = false; }}
        oncompositionstart={() => clearTimeout(visualQueryDebounce)}
        oncompositionend={(event) => commitVisualQuery((event.target as HTMLInputElement).value)}
      >
        {#if !visual?.local}Visual query{/if}
        <SearchInput
          value={visualQueryDraft}
          ariaLabel="Search attachment pixels"
          placeholder="Describe what is visible"
          oninput={commitVisualQuery}
          onkeydown={(event) => { if (!isComposingKey(event) && event.key === 'Enter' && visualQueryDraft.trim()) { clearTimeout(visualQueryDebounce); submitted = true; visualQuery = visualQueryDraft.trim(); } }}
        />
      </label>
      {#if !visual?.local}
        <label>
          Query image
          <input
            type="file"
            bind:this={visualImageInput}
            accept="image/jpeg,image/png,image/webp"
            onchange={(event) => void chooseVisualImage(event)}
          />
        </label>
        {#if visualImageName}
          <span>{visualImageName}</span>
          <Button size="sm" surface="outline" label="Remove query image" onclick={removeVisualImage} />
        {/if}
        <span class="hosted-disclosure">The query is sent to the configured visual embedding provider.</span>
      {:else if visual.downloadUnannounced}
        <span class="hosted-disclosure">{VISUAL_MODELS_DOWNLOAD}</span>
      {/if}
    {/if}
  </div>
  {/snippet}
  {#if toolbar}
    {@render toolbar(controls, clearVisualSearch, hostedVisualSearch && Boolean(visualQuery.trim() || visualImageBase64))}
  {:else}
    <div class="embedded-controls" {@attach overlayScrollbars()}>
      <div class="embedded-filters">
        <FileFilters {filenameQuery} mimeFamilies={personScoped ? effectiveMIMEFamilies : mimeFamilies} available={visibleMIMEFamilies} keepOne={personScoped} onFilenameQueryChange={(value) => onFilenameQueryChange?.(value)} onMIMEFamiliesChange={(value) => onMIMEFamiliesChange?.(value)} />
      </div>
      {@render controls()}
    </div>
  {/if}

  {#if visualNotice}
    <InlineNotice tone="info" message={`${visualNotice.replace(/\.?$/, '.')} Showing files that match your other filters.`} />
  {/if}

  {#if personScoped && personPresentation === 'media'}
    <PersonMediaGallery
      {client}
      rows={mediaRows}
      {loading}
      {loadingMore}
      hasMore={Boolean(nextCursor)}
      error={unavailable?.message || error}
      {pageError}
      onOpen={(row, returnFocus) => open(row, returnFocus)}
      onLoadMore={() => {
        void loadMore();
      }}
      onReload={reloadListing}
    />
  {:else}
    <section class="files-table" aria-label="Files table" bind:this={tableHost}>
      <div
        class="files-grid"
        bind:this={grid}
        role="grid"
        aria-label="Files results"
        aria-rowcount={accessibilityRowCount}
        aria-colcount={columnCount}
        aria-busy={loading ||
          loadingMore ||
          pendingRestoration !== undefined ||
          (restorationEpoch !== undefined && rowHeight === undefined)}
        aria-activedescendant={renderedActiveRow ? rowID(renderedActiveRow) : undefined}
        tabindex="0"
        onkeydown={handleKeydown}
        onscroll={handleScroll}
        {@attach overlayScrollbars({ host: tableHost, insetTop: () => headerElement })}
      >
        <div class="table-header" style:--row-template={columns} bind:this={headerElement} role="row">
          {@render sortHeader('occurred_at', 'Date')}
          {@render sortHeader('filename', 'Filename')}
          <span role="columnheader" class={[compact.current && 'kit-sr-only']}>Type</span>
          {@render sortHeader('size', 'Size')}
          {#if personScoped}<span role="columnheader" class={[compact.current && 'kit-sr-only']}>Direction</span>{/if}
          <span role="columnheader" class={[compact.current && 'kit-sr-only']}>People</span>
          <span role="columnheader" class={[compact.current && 'kit-sr-only']}>Source</span>
          <span role="columnheader" class={[compact.current && 'kit-sr-only']}>Message</span>
          <span role="columnheader" class={[compact.current && 'kit-sr-only']}>Availability</span>
        </div>
        <div class="table-body" role="rowgroup">
          {#if unavailable?.readiness === 'building'}
            <div role="row">
              <div role="gridcell" aria-colspan={columnCount}>
                <InlineNotice tone="info" message="Preparing analytical cache…" />
              </div>
            </div>
          {:else if unavailable}
            <div role="row">
              <div role="gridcell" aria-colspan={columnCount}>
                <InlineNotice message={unavailable.message} />
              </div>
            </div>
          {:else if error && rows.length === 0}
            <div role="row">
              <div role="gridcell" aria-colspan={columnCount}>
                {#if loadFailure}
                  <LoadError title={loadFailure.explained ? error : "Can't load files"} message={error} code={loadFailure.code}
                    unreachable={loadFailure.unreachable} onretry={reloadListing} align="top" />
                {:else}
                  <InlineNotice message={error} actionLabel="Retry request" onaction={reloadListing} />
                {/if}
              </div>
            </div>
          {:else if loading && rows.length === 0}
            <div role="row">
              <div role="gridcell" aria-colspan={columnCount}>
                <div class="notice" role="status">Loading files…</div>
              </div>
            </div>
          {:else if rows.length === 0}
            <div role="row">
              <div role="gridcell" aria-colspan={columnCount}>
                <EmptyLine message="No files match this view." />
              </div>
            </div>
          {:else if !slice || rowHeight === undefined}
            <div role="row">
              <div role="gridcell" aria-colspan={columnCount}>
                <div class="notice" role="status">Preparing files layout…</div>
              </div>
            </div>
          {:else}
            <div class="virtual-spacer" style:height={`${slice.totalHeight}px`}>
              <div class="virtual-window" style:top={`${slice.topPad}px`}>
                {#each renderedRows as row, offset (row.key)}
                  {@const index = slice.start + offset}
                  <!-- svelte-ignore a11y_click_events_have_key_events, a11y_interactive_supports_focus --
                       The grid owns focus and opens its active file with Enter. -->
                  <div
                    id={rowID(row)}
                    class="data-row"
                    style:--row-template={columns}
                    class:data-row--active={index === activeIndex}
                    role="row"
                    aria-rowindex={index + 2}
                    onpointerdown={() => {
                      activeKey = row.key;
                      onActiveKey?.(row.key);
                      grid?.focus();
                    }}
                    onclick={(event) => {
                      if (!(event.target as Element).closest('button')) {
                        open(row);
                      }
                    }}
                  >
                    <span class="file-kind" aria-hidden="true"><RowKind kind="file" messageType="" /></span>
                    <span class="cell--date" role="gridcell" aria-colindex={1}
                      ><time datetime={row.occurred_at} data-mono>{formatDate(row.occurred_at)}</time></span
                    >
                    <span
                      class="cell--name"
                      role="gridcell"
                      aria-colindex={2}
                      title={row.search_explain ? `Match score ${row.search_explain.rrf.toFixed(4)}` : undefined}
                    >
                      <Tooltip text={row.filename || '(unnamed)'}><strong title={row.filename || '(unnamed)'}>{row.filename || '(unnamed)'}</strong></Tooltip>
                    </span>
                    <span class="cell--type" role="gridcell" aria-colindex={3} title={row.mime_type || row.mime_family}
                      >{fileTypeLabel(row.mime_type, row.mime_family, row.filename)}</span
                    >
                    <span class="cell--size" role="gridcell" aria-colindex={4} data-mono>{formatBytes(row.size_bytes)}</span>
                    {#if personScoped}<span class="cell--direction" role="gridcell" aria-colindex={5}>{relationship(row)}</span>{/if}
                    <span class="cell--people" role="gridcell" aria-colindex={personScoped ? 6 : 5}>
                      {#if compact.current}
                        <span class="phone-sender">{row.sender_label || people(row)}</span>
                      {:else}
                        <span class="desktop-people">{people(row)}</span>
                      {/if}
                    </span>
                    <span class="cell--source" role="gridcell" aria-colindex={personScoped ? 7 : 6}>{row.source_identifier.includes('://') ? sourceDisplayName(row.source_type, row.source_identifier) : row.source_identifier}</span>
                    <span class="cell--message" role="gridcell" aria-colindex={personScoped ? 8 : 7}>
                      {#if onOpenItem}
                        {@const openItem = onOpenItem}
                        <button
                          type="button"
                          class="containing-link"
                          aria-label={`Open containing item ${row.containing_title || row.entry_key}`}
                          onclick={() => openItem(row.entry_key)}>{row.containing_title || row.entry_key}</button
                        >
                      {:else}
                        {row.containing_title || row.entry_key}
                      {/if}
                    </span>
                    <span class="cell--availability" class:local-content={row.content_state === 'local_content'} role="gridcell" aria-colindex={personScoped ? 9 : 8}>{availability(row)}</span>
                  </div>
                {/each}
              </div>
            </div>
          {/if}
          {#if error && rows.length > 0}
            <!-- Pagination that cannot continue (results changed underneath the
               cursor) stays visible next to the rows already loaded; Reload
               restarts the listing from page one. -->
            <div role="row">
              <div role="gridcell" aria-colspan={columnCount}>
                <InlineNotice message={error} actionLabel="Reload files" onaction={reloadListing} />
              </div>
            </div>
          {/if}
          {#if pageError}
            <div role="row">
              <div role="gridcell" aria-colspan={columnCount}>
                <InlineNotice message={pageError} actionLabel="Retry loading more files" onaction={() => void loadMore()} />
              </div>
            </div>
          {/if}
          {#if loadingMore}<div role="row">
              <div role="gridcell" aria-colspan={columnCount}>
                <div class="progress" role="status">Loading more…</div>
              </div>
            </div>{/if}
          {#if pendingViewerState === 'pending'}
            <div role="row">
              <div role="gridcell" aria-colspan={columnCount}>
                <div class="progress" role="status">Opening file…</div>
              </div>
            </div>
          {:else if pendingViewerState === 'missing'}
            <div role="row">
              <div role="gridcell" aria-colspan={columnCount}>
                <InlineNotice message="The selected file is not in the current results." />
              </div>
            </div>
          {/if}
        </div>
      </div>
    </section>
  {/if}
</svelte:element>

{#if viewerFile}
  <FileViewer
    {client}
    file={viewerFile}
    position={viewerIndex >= 0 ? { index: viewerIndex, total: totalCount } : undefined}
    onStep={viewerIndex >= 0 ? (delta) => { void step(delta); } : undefined}
    canStepForward={viewerIndex + 1 < rows.length || !!nextCursor && !pageError && !error}
    notice={viewerIndex + 1 >= rows.length && totalCount > rows.length ? pageError || error : ''}
    returnFocus={viewerReturnFocus ?? grid}
    onClose={() => {
      viewerFile = undefined;
      onSelectedKey?.(null);
    }}
    {onOpenItem}
    {onOpenTaskSettings}
    {onOpenConversation}
  />
{/if}

<style>
  .data-row :global(.kit-tooltip) { white-space: normal; overflow-wrap: anywhere; }
  .files-workspace {
    display: flex;
    min-width: 0;
    min-height: 0;
    flex: 1;
    flex-direction: column;
    gap: var(--space-4);
  }
  .workspace-header {
    display: flex;
    flex: none;
    align-items: baseline;
    justify-content: space-between;
  }
  h1 {
    margin: 0;
    font-family: var(--font-sans);
    font-size: var(--font-size-xl);
    font-weight: 650;
    line-height: 1.2;
  }
  .workspace-header span {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }
  .file-controls,
  .direction-controls {
    display: flex;
    align-items: center;
    gap: var(--space-3);
  }
  .file-controls,
  .direction-controls {
    flex-wrap: wrap;
  }
  .file-controls label {
    display: flex;
    align-items: center;
    gap: var(--control-gap);
    color: var(--text-secondary);
    font-size: var(--font-size-xs);
  }
  .hosted-disclosure {
    color: var(--text-muted);
    font-size: var(--font-size-2xs);
  }
  .files-table {
    display: flex;
    min-height: 102px;
    flex: 1 0 102px;
    flex-direction: column;
    overflow: hidden;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-surface);
  }
  .embedded-controls {
    display: grid;
    min-height: 0;
    flex: 0 1 auto;
    gap: var(--space-4);
    overflow: auto;
  }
  .embedded-filters { display: flex; flex-wrap: wrap; gap: var(--section-gap); }
  .files-grid {
    display: flex;
    min-height: 0;
    flex: 1;
    flex-direction: column;
    overflow: auto;
    overflow-anchor: none;
    outline: none;
  }
  .files-grid:focus-visible { box-shadow: inset 0 0 0 2px var(--accent-blue); }
  .table-header,
  .data-row {
    display: grid;
    align-items: center;
    min-width: 840px;
    grid-template-columns: var(--row-template);
  }
  .table-header {
    position: sticky;
    z-index: 1;
    top: 0;
    min-height: var(--table-header-height);
    flex: 0 0 auto;
    border-bottom: 1px solid var(--border-default);
    background: var(--bg-surface);
    box-shadow: 0 1px 0 var(--hairline-sheen);
    color: var(--text-muted);
    font-size: var(--font-size-2xs);
    font-weight: 600;
  }
  .table-header span,
  .data-row span {
    min-width: 0;
    padding: 0 var(--space-3);
    overflow: hidden;
    text-align: left;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .data-row .desktop-people { padding: 0; }
  .table-header button {
    width: 100%;
    height: var(--table-header-height);
    padding: 0;
    border: 0;
    background: transparent;
    color: inherit;
    cursor: pointer;
    font: inherit;
    text-align: left;
    text-transform: inherit;
  }
  .data-row :global(.kit-tooltip-trigger) { max-width: 100%; }
  .data-row strong { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .containing-link {
    max-width: 100%;
    padding: 0;
    overflow: hidden;
    border: 0;
    background: transparent;
    color: var(--accent-blue);
    cursor: pointer;
    font: inherit;
    text-align: left;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .data-row--active .containing-link {
    color: var(--active-ink);
  }
  .containing-link:hover {
    text-decoration: underline;
  }
  .table-body {
    position: relative;
    min-height: 220px;
    flex: 0 0 auto;
    outline: none;
  }
  .virtual-spacer {
    position: relative;
  }
  .virtual-window {
    position: absolute;
    inset: 0 0 auto;
  }
  .data-row {
    height: var(--table-short-row-height);
    border-bottom: 1px solid var(--border-muted);
    color: var(--text-secondary);
    font-size: var(--font-size-xs);
    cursor: default;
  }
  .data-row--active {
    background: color-mix(in srgb, var(--accent-blue) 12%, var(--bg-surface));
  }
  .notice {
    display: flex;
    min-height: 180px;
    align-items: center;
    justify-content: center;
    gap: var(--space-3);
    flex-direction: column;
    color: var(--text-secondary);
  }
  .progress {
    position: sticky;
    bottom: 0;
    padding: var(--space-2);
    background: var(--bg-inset);
    text-align: center;
  }
  .file-kind { display: none; }
  @media (max-width: 640px) {
    .table-header, .data-row { min-width: 0; }
    .table-header { display: flex; gap: var(--space-2); padding: 0 var(--pane-pad-x); }
    .table-header > span { padding: 0; }
    .table-header button { width: auto; height: 26px; padding: 0 var(--space-3); border: 1px solid var(--border-default); border-radius: var(--radius-sm); background: var(--bg-inset); }
    .data-row {
      grid-template-columns: 22px auto auto minmax(0, 1fr) auto;
      grid-template-areas: 'icon name name name avail' 'date date size people people';
      align-content: center;
      gap: var(--space-1) 0;
      padding: var(--pane-pad-y) var(--pane-pad-x);
    }
    .data-row span { padding: 0; }
    .data-row .file-kind { display: block; grid-area: icon; color: var(--artifact-ink); }
    .file-kind :global(.row-kind__label) { display: none; }
    .cell--name { grid-area: name; color: var(--text-primary); font-size: var(--font-size-sm); }
    .cell--date { grid-area: date; }
    .cell--size { grid-area: size; }
    .cell--people { grid-area: people; }
    .cell--size::before, .cell--people::before { content: ' · '; white-space: pre; }
    .data-row .cell--availability { grid-area: avail; color: var(--text-muted); text-align: right; }
    .cell--type, .cell--direction, .cell--source, .cell--message, .local-content { display: none; }
  }
</style>
