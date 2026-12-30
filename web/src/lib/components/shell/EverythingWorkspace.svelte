<script lang="ts">
  import { groupRowName, type SourceInventory } from '../../explore/labels';
  import { tasksSettingsDestination } from './navigation';
  import { Button, MEDIA, overlayScrollbars, PageHeader, SearchByMeaningHint } from '@kenn-io/kit-ui';
  import { onDestroy, tick, untrack, type Snippet } from 'svelte';
  import { MediaQuery } from 'svelte/reactivity';

  import { getLocalEmbeddings } from '../../api/generated/api/api';
  import type { LocalEmbeddingsStatus } from '../../api/generated/models';
  import type { APIClient } from '../../api/client';
  import { mediaReadiness } from '../../search/media-ready.svelte';
  import { reportError } from '../../telemetry/actions';
  import { ArchiveMessageLoader } from '../../archive/message-loader.svelte';
  import { parseArchiveSelection } from '../../archive/selection';
  import { parseRecordingSelection } from '../../archive/recording-selection';
  import type {
    MeetingRef,
    ExplorePreflightResponse as GeneratedExplorePreflightResponse,
    ExploreSelection as GeneratedExploreSelection,
  } from '../../api/generated/models';
  import type {
    EntryRow,
    AllMatchingExploreSelection,
    ExploreCacheUnavailable,
    ExploreGroupDimension,
    ExploreGroupRow,
    ExploreSearchMode,
    ExploreURLState,
    ExploreWorkspace,
  } from '../../explore/models';
  import { ranksByRelevance } from '../../explore/models';
  import { createExploreAPI } from '../../explore/api';
  import { filtersForGroup, parseGroupSelection } from '../../explore/group-context';
  import { findGroupDetail } from '../../explore/group-detail';
  import { servedFromArchive, type ExploreLoader } from '../../explore/loader.svelte';
  import { groupingByDimension } from '../../grouping/catalog';
  import { canonicalFingerprint, createAllMatchingSelection, predicateFingerprint } from '../../explore/selection';
  import type { ExploreSelectionState, ExploreState } from '../../explore/state.svelte';
  import { readerPosition } from '../../explore/reader-position.svelte';
  import ContextBar from '../explore/ContextBar.svelte';
  import EverythingTable from '../explore/EverythingTable.svelte';
  import GroupTable from '../explore/GroupTable.svelte';
  import SelectionBar from '../explore/SelectionBar.svelte';
  import SplitPane from '../layout/SplitPane.svelte';
  import { splitHandleSize } from '../layout/split-handle';
  import PersonTimeline from '../people/PersonTimeline.svelte';
  import SearchCoverage from '../search/SearchCoverage.svelte';
  import TranscriptHits from '../search/TranscriptHits.svelte';
  import ReadingPane, { type ReadingPaneSelection, type ReadingPaneStatus } from '../reader/ReadingPane.svelte';
  import { staleSearchMessage, type SearchCoverageAction } from '../../search/modes';
  import MessageMeetingSummary from '../meetings/MessageMeetingSummary.svelte';
  import {
    exploreMeetingScope,
    filtersToMeetingTranscripts,
    isMeetingTranscript,
    restrictsToMeetingTranscripts,
  } from '../../meetings/scopes';
  import type { EverythingSessionState } from './EverythingSessionState.svelte';

  type ExplorePreflight = GeneratedExplorePreflightResponse;
  const stackedListMin = 120, stackedReaderMin = 160;

  interface Props {
    sources?: SourceInventory;
    meetingContext?: { scope?: import('../../meetings/controller.svelte').MeetingPanelScope; error?: string };
    scope?: import('../../explore/models').ExploreFilter;
    conversationStart?: string;
    conversationEnd?: string;
    resultsWidth?: number;
    readingTitle?: string;
    client: APIClient;
    exploreState: ExploreState;
    loader: ExploreLoader;
    session: EverythingSessionState;
    selection: ExploreSelectionState;
    enabled: boolean;
    readingTargetKey: string | null;
    conversationAnchorId: number | undefined;
    sortNotice: string;
    searchInput: HTMLInputElement | undefined;
    selectionPreflight: ExplorePreflight | undefined;
    meetingSelection: GeneratedExploreSelection | undefined;
    exportSelection: () => void;
    /** Shown in place of the results. */
    firstRun?: Snippet;
    onReviewDeletion?: (mode: 'explicit' | 'all_matching') => void;
    commitNavigation: (patch: Partial<ExploreURLState>) => void;
    commitSearch: (query: string, mode: ExploreSearchMode) => void;
    commitWorkspace: (workspace: ExploreWorkspace) => void;
    commitGrouping: (dimension: ExploreGroupDimension) => void;
    fixedSortNotice: () => void;
    focusGrid: () => void;
    openRow: (row: EntryRow) => void;
    onOpenRecording: (messageID: number) => void;
    drillGroup: (row: ExploreGroupRow) => void;
    closeReadingPane: () => void;
    openRelationship: (participantID: number) => void;
    changeConversationAnchor: (anchorId: number) => void;
    onOpenMeeting?: (meeting: MeetingRef) => void;
    onSaveView: () => void;
    onStatusChange?: () => void;
  }

  let {
    sources = new Map(),
    meetingContext = undefined,
    scope = undefined,
    conversationStart = undefined,
    conversationEnd = undefined,
    resultsWidth = $bindable(0),
    readingTitle = $bindable(''),
    client,
    exploreState,
    loader,
    session,
    selection,
    enabled,
    readingTargetKey,
    conversationAnchorId,
    sortNotice,
    searchInput,
    selectionPreflight,
    meetingSelection,
    exportSelection,
    firstRun,
    onReviewDeletion,
    commitNavigation,
    commitSearch,
    commitWorkspace,
    commitGrouping,
    fixedSortNotice,
    focusGrid,
    openRow,
    onOpenRecording,
    drillGroup,
    closeReadingPane,
    openRelationship,
    changeConversationAnchor,
    onOpenMeeting = undefined,
    onSaveView,
    onStatusChange = () => undefined,
  }: Props = $props();

  const compact = new MediaQuery(MEDIA.compact);
  const solo = $derived(compact.current && Boolean(readingTargetKey) && !loader.error && !loader.unavailable);
  let resultsSplit: HTMLDivElement | undefined = $state();
  let previousSolo: boolean | undefined;
  $effect(() => {
    const currentSolo = solo;
    const changed = previousSolo !== undefined && previousSolo !== currentSolo;
    previousSolo = currentSolo;
    if (!changed || !untrack(() => readingTargetKey)) return;
    void tick().then(() => {
      const focused = document.activeElement;
      if (focused instanceof HTMLElement && focused !== document.body &&
        (focused.checkVisibility?.({ visibilityProperty: true }) ?? !resultsSplit?.querySelector('[data-pane="primary"]')?.contains(focused))) return;
      resultsSplit?.querySelector<HTMLButtonElement>('[data-reader-dismiss]')?.focus();
    });
  });

  const api = createExploreAPI(untrack(() => client));
  const recording = new ArchiveMessageLoader();
  $effect(() => { if (recording.error) return reportError(() => client, () => 'message'); });
  const readiness = mediaReadiness();
  const recordingSelection = $derived(parseRecordingSelection(readingTargetKey));
  const mediaParticipantID = $derived.by(() => {
    const filters = exploreState.current.filters;
    if (filters.length !== 1 || filters[0].dimension !== 'participant' || filters[0].values.length !== 1) return undefined;
    const value = filters[0].values[0];
    const id = Number(value);
    return /^[1-9]\d*$/.test(value) && Number.isSafeInteger(id) ? id : undefined;
  });
  const mediaSearchSupported = $derived(exploreState.current.searchMode === 'full_text'
    && (exploreState.current.filters.length === 0 || mediaParticipantID !== undefined)
    && exploreState.current.groupingChain.length === 0);
  // Table and Conversations show the same rows, one per line or one per card.
  const rowPresentation = $derived(exploreState.current.presentation === 'table' || exploreState.current.presentation === 'conversations');
  const mediaSearchVisible = $derived.by(() => {
    const query = exploreState.current.query.trim();
    return Boolean(enabled && readiness?.ready && query && rowPresentation);
  });

  $effect(() => {
    void readingDetailRetryRevision;
    void recording.load(client, recordingSelection);
    return () => recording.cancel();
  });

  // The cache's total leaves out loaded mail it doesn't have yet; the archive's counts it.
  const listedCount = $derived(loader.result?.totalCount === undefined ? undefined
    : loader.result.totalCount + (servedFromArchive(loader.result.cacheRevision) ? 0
      : loader.rows.filter((row) => row.not_in_cache).length));

  const unfiltered = $derived(!scope && !exploreState.current.query.trim() && exploreState.current.filters.length === 0);

  const countLabel = $derived.by(() => {
    const result = loader.result;
    if (loader.loading) return 'Counting…';
    if (!result || loader.error || loader.unavailable) return '';
    if (result.candidatePoolSaturated) {
      const shown = loader.rows.length;
      return `${shown.toLocaleString()} ${shown === 1 ? 'result' : 'results'} shown`;
    }
    if (listedCount === undefined) return '';
    const count = listedCount;
    const [one, many] = exploreState.current.groupingChain.length > 0 ? ['group', 'groups'] : ['item', 'items'];
    return `${count.toLocaleString()} ${count === 1 ? one : many}`;
  });

  const canPreviewRight = $derived(resultsWidth >= 960);
  // Conversation cards are a narrow column, so the reader always opens beside them.
  const previewRight = $derived(canPreviewRight &&
    (readerPosition.value === 'right' || exploreState.current.presentation === 'conversations'));
  const cardsBeside = $derived(previewRight && exploreState.current.presentation === 'conversations');

  // coverage, coveragePollAttempts/coveragePollKey, visibleLexicalRowKeys,
  // lexicalCountCache/canonicalQueryHashes, and readingGroupDetail/
  // readingDetailGeneration/readingDetailFingerprint live on `session`
  // (owned by AppShell) so they survive this component being destroyed and
  // recreated on a workspace round-trip. Timer handles, AbortControllers,
  // and other in-flight-request bookkeeping below stay local: they are
  // cleaned up in `onDestroy` and re-armed fresh on the next mount.
  let coverageRetryRevision = $state(0);
  let coveragePollTimer: ReturnType<typeof setTimeout> | undefined;
  let coverageRequestGeneration = 0;
  let coverageController: AbortController | undefined;
  let lexicalCountController: AbortController | undefined;
  let lexicalCountTimer: ReturnType<typeof setTimeout> | undefined;
  let lexicalCountRequestKey = '';
  let readingDetailRetryRevision = $state(0);
  let readingDetailLoading = $state(false);
  let readingDetailError = $state('');
  let readingDetailUnavailable = $state<ExploreCacheUnavailable>();
  let readingDetailController: AbortController | undefined;
  let readingDetailRequestIdentity = '';

  const allMatchingSelection = $derived.by((): AllMatchingExploreSelection | undefined => {
    if (!loader.result || loader.loading || loader.loadingMore) return undefined;
    const predicate = exploreState.predicate();
    if (!rowPresentation || exploreState.current.groupingChain.length > 0)
      return undefined;
    if (loader.resultFingerprint !== predicateFingerprint(predicate)) return undefined;
    // requestGeneration and resultGeneration are always equal while this
    // workspace is mounted: the loader syncs them together at request
    // start, and only its early-return branch (a different workspace)
    // advances one without the other.
    return createAllMatchingSelection(predicate, loader.result, loader.resultGeneration);
  });

  const readingSelection = $derived.by((): ReadingPaneSelection | undefined => {
    const selected = readingTargetKey;
    if (!selected) return undefined;
    if (recordingSelection) return recording.detail ? { kind: 'archive', message: recording.detail } : undefined;
    const entry = loader.rows.find((row) => row.key === selected);
    if (entry) return { kind: 'entry', row: entry };
    const group = parseGroupSelection(selected);
    return group &&
      session.readingGroupDetail?.kind === 'group' &&
      session.readingGroupDetail.dimension === group.dimension &&
      session.readingGroupDetail.key === group.key
      ? { ...session.readingGroupDetail, label: groupRowName(group.dimension, group.key, session.readingGroupDetail.label, group.dimension === 'source' ? sources : undefined).name }
      : undefined;
  });

  const readingState = $derived.by(
    (): {
      status: ReadingPaneStatus;
      message: string;
      unavailable?: ExploreCacheUnavailable;
    } => {
      const selected = readingTargetKey;
      if (!selected || readingSelection) return { status: 'ready', message: '' };
      if (recordingSelection) return { status: !recording.error ? 'loading' : recording.missing ? 'missing' : 'error', message: recording.missing ? 'This message is no longer available.' : 'Could not load this message.' };
      if (parseGroupSelection(selected)) {
        if (readingDetailUnavailable) {
          return {
            status: 'unavailable',
            message: readingDetailUnavailable.message,
            unavailable: readingDetailUnavailable,
          };
        }
        if (readingDetailLoading || !readingDetailError) return { status: 'loading', message: '' };
        return {
          status: 'missing',
          message: readingDetailError,
        };
      }
      if (loader.unavailable) {
        return { status: 'unavailable', message: loader.unavailable.message, unavailable: loader.unavailable };
      }
      if (loader.loading || loader.restoring) return { status: 'loading', message: '' };
      return {
        status: loader.error ? 'error' : 'missing',
        message: loader.error || 'The selected entry is no longer available in this context.',
      };
    },
  );

  let readingAnchorTitle = $state('');
  $effect(() => {
    const selected = readingSelection;
    readingTitle = selected?.kind === 'archive' ? selected.message.tab_title || '(untitled)' :
      selected?.kind === 'entry' || (!selected && parseArchiveSelection(readingTargetKey, 'conversation:') !== undefined) ? readingAnchorTitle : '';
  });

  const readingPredicateFingerprint = $derived(predicateFingerprint(exploreState.predicate()));

  $effect.pre(() => {
    const target = parseGroupSelection(readingTargetKey);
    void readingDetailRetryRevision;
    const fingerprint = readingPredicateFingerprint;
    const identity = `${fingerprint}|${readingTargetKey ?? ''}`;
    if (identity !== readingDetailRequestIdentity) {
      readingDetailRequestIdentity = identity;
      // Cancel before waiting for the new outer result. A delayed old lookup
      // must not publish group authority under the newly selected predicate.
      session.readingDetailGeneration += 1;
      readingDetailController?.abort();
      readingDetailController = undefined;
      const keepDetail = untrack(() => target && session.readingDetailFingerprint.startsWith(`${fingerprint}|`) &&
        session.readingGroupDetail?.kind === 'group' && session.readingGroupDetail.dimension === target.dimension && session.readingGroupDetail.key === target.key);
      if (!keepDetail) {
        session.readingGroupDetail = undefined;
        session.readingDetailFingerprint = '';
      }
    }
    // Tracked, not untracked like `predicate` below: a cache rebuild
    // invalidates a stale detail whether it happened before this mount
    // (`session` persisted the fingerprint across a prior workspace
    // round-trip that destroyed and recreated this component) or resolves
    // just after it, while this component was already waiting on it. Gated
    // below on `cacheRevision === undefined` so this settles the reuse
    // decision once per predicate/target rather than firing an extra,
    // wasted request the instant the main list's own load transitions from
    // "revision not yet known" (a fresh mount, before its own list request
    // has resolved even once) to whatever revision it turns out to be.
    const cacheRevision = loader.result?.cacheRevision;
    const outerAuthority = canonicalFingerprint({ cacheRevision, searchProvenance: loader.result?.searchProvenance, candidateSnapshotId: loader.result?.candidateSnapshotId });
    const predicate = untrack(() => exploreState.predicate());
    if (target && (cacheRevision === undefined || loader.loading || loader.resultFingerprint !== fingerprint)) {
      readingDetailLoading = true;
      readingDetailError = '';
      readingDetailUnavailable = undefined;
      return;
    }
    const loadedKey = target ? `${fingerprint}|${outerAuthority}|group:${target.dimension}:${target.key}` : '';
    // A workspace round-trip destroys and recreates this component, which
    // re-creates this effect and would otherwise unconditionally discard and
    // refetch the group detail below. If a previous mount already loaded
    // this exact group under this exact predicate — persisted on `session`,
    // which survives the round-trip — reuse it instead. Read through
    // `untrack` so this effect's dependencies stay limited to the selection
    // and predicate (matching the pre-persistence behavior); this effect
    // also writes `session.readingGroupDetail`/`readingDetailFingerprint`
    // below, and a tracked read of the same fields here would make the
    // effect re-trigger itself on every write.
    const canReuse = untrack(() =>
      Boolean(target && loadedKey === session.readingDetailFingerprint && session.readingGroupDetail),
    );
    if (canReuse) {
      readingDetailLoading = false;
      readingDetailError = '';
      readingDetailUnavailable = undefined;
      return;
    }
    session.readingDetailGeneration += 1;
    readingDetailController?.abort();
    readingDetailController = undefined;
    session.readingGroupDetail = undefined;
    session.readingDetailFingerprint = '';
    readingDetailError = '';
    readingDetailUnavailable = undefined;
    if (!target) {
      readingDetailLoading = false;
      return;
    }
    const filters = filtersForGroup(predicate.filters ?? [], target.dimension, target.key);
    if (!filters) {
      readingDetailLoading = false;
      readingDetailError = 'The selected group is not available in this context.';
      return;
    }
    const generation = session.readingDetailGeneration;
    const controller = new AbortController();
    readingDetailController = controller;
    readingDetailLoading = true;
    const detailPredicate = {
      ...predicate,
      cursor: undefined,
      candidate_snapshot_id: undefined,
      grouping: undefined,
      filters: predicate.filters,
      presentation: 'table' as const,
    };
    // Filtering by target.key does not make it the top-ranked group: every
    // co-participant/co-domain of the matching entries forms a group too, so
    // findGroupDetail resolves the exact key server-side via group_key.
    void findGroupDetail(api, detailPredicate, target.dimension, target.key, controller.signal)
      .then(async (lookup) => {
        if (generation !== session.readingDetailGeneration || controller.signal.aborted) return;
        if (lookup.status === 'unavailable') {
          readingDetailUnavailable = lookup.unavailable;
          return;
        }
        if (lookup.status === 'missing') {
          readingDetailError = 'The selected group is no longer available in this context.';
          return;
        }
        const hasMeetings = target.dimension === 'participant' || target.dimension === 'domain';
        const needsSnapshot = hasMeetings && lookup.authority.candidateSnapshotId && canonicalFingerprint(filters) !== canonicalFingerprint(predicate.filters ?? []);
        session.readingGroupDetail = {
          kind: 'group',
          dimension: target.dimension,
          key: target.key,
          label: lookup.row.label,
          count: lookup.row.count,
          estimatedBytes: lookup.row.estimated_bytes,
          latestAt: lookup.row.latest_at,
          overview: lookup.overview,
          meetingScope: hasMeetings && !needsSnapshot ? exploreMeetingScope({ ...detailPredicate, filters }, lookup.authority).explore : undefined,
        };
        session.readingDetailFingerprint = loadedKey;
        if (!needsSnapshot) return;
        try {
          const narrowed = await api.explore({ ...detailPredicate, filters, limit: 1 }, controller.signal);
          if (generation !== session.readingDetailGeneration || controller.signal.aborted || narrowed.status === 'unavailable') return;
          session.readingGroupDetail = { ...session.readingGroupDetail, meetingScope: exploreMeetingScope({ ...detailPredicate, filters }, narrowed.result).explore };
        } catch {
          // The group overview is still available without meeting authority.
        }
      })
      .catch((cause: unknown) => {
        if (generation !== session.readingDetailGeneration || controller.signal.aborted) return;
        readingDetailError = cause instanceof Error ? cause.message : 'Could not restore the selected group.';
      })
      .finally(() => {
        if (generation === session.readingDetailGeneration) readingDetailLoading = false;
      });
  });

  // The meeting context API rejects any selection that contains a non-meeting row.
  const canExportMeetings = $derived.by(() => {
    if (selection.mode === 'all_matching') return restrictsToMeetingTranscripts(exploreState.predicate());
    const selected = loader.rows.filter((row) => selection.isSelected(row.key));
    return selected.length > 0 && selected.every(isMeetingTranscript);
  });

  let meetingReloadRequestedAt: number | undefined;
  const meetingPredicateFingerprint = $derived(predicateFingerprint(exploreState.predicate()));
  const meetingScope = $derived(session.meetingOverview?.fingerprint === meetingPredicateFingerprint
    ? session.meetingOverview.scope : undefined);

  $effect.pre(() => {
    const fingerprint = meetingPredicateFingerprint;
    const predicate = exploreState.predicate();
    const result = loader.result;
    const loading = loader.loading;
    const generation = loader.resultGeneration;
    const resultFingerprint = loader.resultFingerprint;
    const isMeetingView = !meetingContext && exploreState.current.workspace === 'everything' && filtersToMeetingTranscripts(predicate);
    untrack(() => {
      if (!isMeetingView || session.meetingOverview?.fingerprint !== fingerprint) session.meetingOverview = undefined;
      if (!isMeetingView || !result || loading || resultFingerprint !== fingerprint) return;
      const scope = exploreMeetingScope(predicate, result);
      const explicitlyReloaded = meetingReloadRequestedAt !== undefined && generation !== meetingReloadRequestedAt;
      if (explicitlyReloaded) meetingReloadRequestedAt = undefined;
      if (!session.meetingOverview || explicitlyReloaded || canonicalFingerprint(scope) !== canonicalFingerprint(session.meetingOverview.scope)) {
        session.meetingOverview = { fingerprint, scope, refreshKey: (session.meetingOverview?.refreshKey ?? 0) + (explicitlyReloaded ? 1 : 0) };
      }
    });
  });

  function reloadOverviewMeetings(): void {
    meetingReloadRequestedAt = loader.resultGeneration;
    loader.retry();
  }

  function reloadGroupMeetings(): void {
    session.readingDetailFingerprint = '';
    readingDetailRetryRevision += 1;
  }

  let localSetup = $state<LocalEmbeddingsStatus>();
  const localSearchOff = $derived(localSetup && !localSetup.enabled && !localSetup.running && localSetup.phase === 'idle' && !loader.loading && Boolean(loader.result) && Boolean(exploreState.current.query.trim()));
  $effect(() => {
    localSetup = undefined;
    if (!enabled || exploreState.current.workspace !== 'everything' || exploreState.current.searchMode !== 'full_text') return;
    const controller = new AbortController();
    const load = () => void getLocalEmbeddings({ ...client, signal: controller.signal }).then(({ data, response }) => {
      if (!controller.signal.aborted && response.ok) localSetup = data;
    }).catch(() => undefined);
    load();
    // Another tab may have turned search on while this one was in the background.
    window.addEventListener('focus', load);
    return () => { controller.abort(); window.removeEventListener('focus', load); };
  });
  // Settings runs and follows the setup; the hint only opens it.
  function openSearchSettings(): void {
    commitNavigation({ workspace: 'settings', settingsCategory: 'overview', settingsAuthority: '', selectedRow: null, conversationAnchor: null });
  }
  const meaningMessages: Record<string, string> = {
    vector_not_enabled: 'Search by meaning is off.',
    vector_initializing: 'Search by meaning is starting. Try again in a moment.',
    vector_init_failed: "Search by meaning couldn't start."
  };
  const searchMessage = $derived(loader.errorCode === 'index_stale' ? staleSearchMessage(loader.error || loader.pageError) : meaningMessages[loader.errorCode ?? '']);
  const searchErrorAction = $derived(searchMessage ? { label: 'Open Settings', onclick: openSearchSettings } : undefined);

  const coverageFiltersFingerprint = $derived(canonicalFingerprint(exploreState.current.filters));

  $effect(() => {
    const workspace = exploreState.current.workspace;
    const mode = exploreState.current.searchMode;
    void coverageRetryRevision;
    void coverageFiltersFingerprint;
    const filters = untrack(() => exploreState.current.filters);
    const pollKey = `${workspace}|${mode}|${coverageFiltersFingerprint}`;
    if (pollKey !== session.coveragePollKey) {
      session.coveragePollKey = pollKey;
      session.coveragePollAttempts = 0;
    }
    if (coveragePollTimer !== undefined) {
      clearTimeout(coveragePollTimer);
      coveragePollTimer = undefined;
    }
    coverageController?.abort();
    const generation = ++coverageRequestGeneration;
    if (!enabled || workspace !== 'everything' || mode === 'full_text') {
      session.coverage = undefined;
      return;
    }
    coverageController = new AbortController();
    const controller = coverageController;
    void api
      .coverage(filters, controller.signal)
      .then((loaded) => {
        if (generation !== coverageRequestGeneration || controller.signal.aborted) return;
        session.coverage = loaded;
        if (loaded.status === 'initializing') {
          const delay = Math.min(10_000, 1_000 * 2 ** session.coveragePollAttempts);
          session.coveragePollAttempts += 1;
          coveragePollTimer = setTimeout(() => {
            coveragePollTimer = undefined;
            if (generation === coverageRequestGeneration) coverageRetryRevision += 1;
          }, delay);
        } else {
          session.coveragePollAttempts = 0;
        }
      })
      .catch((cause: unknown) => {
        if (generation !== coverageRequestGeneration || controller.signal.aborted) return;
        if (cause instanceof DOMException && cause.name === 'AbortError') return;
        session.coveragePollAttempts = 0;
        session.coverage = {
          eligible_count: session.coverage?.eligible_count ?? 0,
          embedded_count: session.coverage?.embedded_count ?? 0,
          percentage: session.coverage?.percentage ?? 0,
          cache_revision: session.coverage?.cache_revision ?? '',
          status: 'unavailable',
          detail: cause instanceof Error ? cause.message : 'Semantic coverage could not be loaded.',
          actions: ['retry'],
        };
      });
  });

  $effect(() => {
    const predicate = exploreState.predicate();
    const currentResult = loader.result;
    const rowKeys = [...session.visibleLexicalRowKeys].sort();
    if (lexicalCountTimer !== undefined) {
      clearTimeout(lexicalCountTimer);
      lexicalCountTimer = undefined;
    }
    if (
      !currentResult ||
      !predicate.query ||
      (predicate.search_mode !== 'full_text' && predicate.search_mode !== 'hybrid') ||
      loader.resultFingerprint !== predicateFingerprint(predicate) ||
      rowKeys.length === 0
    ) {
      lexicalCountController?.abort();
      lexicalCountController = undefined;
      lexicalCountRequestKey = '';
      return;
    }
    const lexicalRevision = currentResult.searchProvenance.lexical_index_revision;
    if (!lexicalRevision) return;
    const countPredicateFingerprint = predicateFingerprint(predicate);
    const canonicalHashKey = `${lexicalRevision}\u0000${countPredicateFingerprint}`;
    session.lexicalCountCache.invalidateRevision(currentResult.cacheRevision);
    const canonicalQueryHash = session.canonicalQueryHashes.get(canonicalHashKey);
    const cacheKey = session.lexicalCountCache.key({
      query: predicate.query,
      ...(canonicalQueryHash ? { canonicalQueryHash } : {}),
      cacheRevision: currentResult.cacheRevision,
      lexicalRevision,
      predicateFingerprint: countPredicateFingerprint,
      rowKeys,
    });
    const cached = canonicalQueryHash ? session.lexicalCountCache.get(cacheKey) : undefined;
    if (cached) {
      lexicalCountController?.abort();
      lexicalCountController = undefined;
      lexicalCountRequestKey = '';
      applyLexicalCounts(cached);
      return;
    }
    if (lexicalCountRequestKey === cacheKey) return;
    lexicalCountController?.abort();
    lexicalCountController = undefined;
    lexicalCountRequestKey = cacheKey;
    const countPredicate = {
      ...predicate,
      ...(currentResult.candidateSnapshotId ? { candidate_snapshot_id: currentResult.candidateSnapshotId } : {}),
    };
    lexicalCountTimer = setTimeout(() => {
      lexicalCountTimer = undefined;
      const controller = new AbortController();
      lexicalCountController = controller;
      void api
        .matchCounts(countPredicate, rowKeys, controller.signal)
        .then((loaded) => {
          if (
            controller.signal.aborted ||
            loaded.cacheRevision !== currentResult.cacheRevision ||
            loaded.lexicalRevision !== lexicalRevision
          )
            return;
          if (predicateFingerprint(exploreState.predicate()) !== countPredicateFingerprint) return;
          session.canonicalQueryHashes.delete(canonicalHashKey);
          while (session.canonicalQueryHashes.size >= 128) {
            const oldest = session.canonicalQueryHashes.keys().next().value;
            if (oldest === undefined) break;
            session.canonicalQueryHashes.delete(oldest);
          }
          session.canonicalQueryHashes.set(canonicalHashKey, loaded.canonicalQueryHash);
          const exactKey = session.lexicalCountCache.key({
            query: predicate.query!,
            canonicalQueryHash: loaded.canonicalQueryHash,
            cacheRevision: loaded.cacheRevision,
            lexicalRevision: loaded.lexicalRevision,
            predicateFingerprint: countPredicateFingerprint,
            rowKeys,
          });
          session.lexicalCountCache.set(exactKey, loaded.counts, loaded.cacheRevision);
          applyLexicalCounts(loaded.counts);
        })
        .catch((cause: unknown) => {
          if (!(cause instanceof DOMException && cause.name === 'AbortError')) {
            // Exact counts are supplementary. Search results retain their own named state.
          }
        })
        .finally(() => {
          if (lexicalCountController === controller) lexicalCountController = undefined;
          if (lexicalCountRequestKey === cacheKey) lexicalCountRequestKey = '';
        });
    }, 60);
  });

  function applyLexicalCounts(counts: Record<string, number>): void {
    // A persisted cache hit calls this synchronously from inside the
    // lexicalCount $effect below (the miss path only reaches it from an
    // async `.then`, outside that effect's tracked window). Reading
    // `loader.rows` untracked keeps this effect from depending on the very
    // state it writes here, which would otherwise re-trigger itself forever.
    const rows = untrack(() => loader.rows);
    loader.rows = rows.map((row) =>
      counts[row.key] === undefined
        ? row
        : {
            ...row,
            match: { ...row.match, lexical_match_count: counts[row.key] },
          },
    );
  }

  async function handleCoverageAction(action: SearchCoverageAction): Promise<void> {
    if (action === 'retry') {
      coverageRetryRevision += 1;
      return;
    }
    const status = session.coverage?.status ?? 'unavailable';
    if (session.coverage) {
      session.coverage = { ...session.coverage, status: 'initializing', detail: undefined, actions: [] };
    }
    try {
      await api.runCoverageAction(action, status);
      coverageRetryRevision += 1;
    } catch (cause) {
      session.coverage = {
        eligible_count: session.coverage?.eligible_count ?? 0,
        embedded_count: session.coverage?.embedded_count ?? 0,
        percentage: session.coverage?.percentage ?? 0,
        cache_revision: session.coverage?.cache_revision ?? '',
        status: 'unavailable',
        detail: cause instanceof Error ? cause.message : 'The semantic index action failed.',
        actions: ['retry'],
      };
    } finally {
      onStatusChange();
    }
  }

  function inspectGroup(row: ExploreGroupRow): void {
    const dimension = exploreState.current.groupingChain[0];
    if (dimension && groupingByDimension(dimension).drillable) {
      commitNavigation({ selectedRow: `group:${dimension}:${row.key}` });
    }
  }

  onDestroy(() => {
    session.meetingOverview = undefined;
    coverageRequestGeneration += 1;
    coverageController?.abort();
    if (coveragePollTimer !== undefined) clearTimeout(coveragePollTimer);
    if (lexicalCountTimer !== undefined) clearTimeout(lexicalCountTimer);
    lexicalCountController?.abort();
    session.readingDetailGeneration += 1;
    readingDetailController?.abort();
  });
  const relevanceRanked = $derived(ranksByRelevance(exploreState.current));
  const timeSort = $derived(exploreState.current.sort[0]?.direction ?? 'desc');
  function commitTimeSort(direction: 'asc' | 'desc'): void {
    if (direction === timeSort) return;
    // The reader resolves its entry from the loaded page, which starts over at the other end.
    commitNavigation({ sort: [{ field: 'occurred_at', direction }], activeRow: null, selectedRow: null, conversationAnchor: null, scrollAnchor: null });
  }
  const timeSortToggle = $derived(scope || relevanceRanked ? undefined : () => commitTimeSort(timeSort === 'asc' ? 'desc' : 'asc'));
</script>

<svelte:element this={scope ? 'div' : 'main'} class="everything-workspace" aria-label={scope ? undefined : 'Messages'}>
  {#if !scope}<PageHeader title="Messages">
    {#snippet actions()}{#if !firstRun}<Button surface="outline" label="Save view…" onclick={onSaveView} />{/if}{/snippet}
  </PageHeader>{/if}

  {#if firstRun}
    <div class="first-run">{@render firstRun()}</div>
  {:else}
  <ContextBar
    messages
    lockedFilter={scope}
    {client}
    query={exploreState.current.query}
    searchMode={exploreState.current.searchMode}
    filters={exploreState.current.filters}
    groupingChain={exploreState.current.groupingChain}
    countLabel={mediaSearchVisible ? '' : countLabel}
    sort={exploreState.current.groupingChain.length > 0 ? undefined : scope ? {
      options: [{ value: 'newest', label: 'Newest first' }],
      value: 'newest',
      note: 'Other orders aren’t available yet',
      onchange: fixedSortNotice,
    } : relevanceRanked ? {
      options: [{ value: 'relevance', label: 'Most relevant' }],
      value: 'relevance',
      note: 'Search by meaning ranks by relevance',
      onchange: fixedSortNotice,
    } : {
      options: [{ value: 'desc', label: 'Newest first' }, { value: 'asc', label: 'Oldest first' }],
      value: timeSort,
      onchange: (value) => commitTimeSort(value === 'asc' ? 'asc' : 'desc'),
    }}
    presentation={exploreState.current.presentation}
    onPresentationChange={(presentation) =>
      commitNavigation({
        ...(presentation === 'files' ? { workspace: 'files' as const } : {}),
        presentation,
        activeRow: null,
        selectedRow: null,
        scrollAnchor: null,
      })}
    onAddGroup={(dimension) => commitGrouping(dimension)}
    onRemoveGroup={(index) =>
      commitNavigation({
        groupingChain: exploreState.current.groupingChain.filter((_, position) => position !== index),
        activeRow: null,
        scrollAnchor: null,
      })}
    onClearFilters={() => commitNavigation({ filters: [], activeRow: null, scrollAnchor: null })}
    onFiltersChange={(filters) =>
      commitNavigation({
        filters,
        activeRow: null,
        selectedRow: null,
        scrollAnchor: null,
      })}
    onRemoveQuery={() => commitSearch('', exploreState.current.searchMode)}
    onRemoveFilter={(index) =>
      commitNavigation({
        filters: exploreState.current.filters.filter((_, position) => position !== index),
        activeRow: null,
        selectedRow: null,
        scrollAnchor: null,
      })}
  >
  </ContextBar>
  <span class="kit-sr-only" role="status" aria-label="Sort status" aria-live="polite">{sortNotice}</span>

  {#each loader.result?.warnings ?? [] as warning}
    <p class="scope-note" role="status">{warning}</p>
  {/each}

  {#if loader.result?.candidatePoolSaturated}
    <div class="search-limit" role="status">
      <p>
        <span class="search-limit__title">{exploreState.current.searchMode === 'full_text' ? 'Searched only the 10,000 most recent matches.' : 'More results may match.'}</span>
        Narrow with from:alice@example.com, after:2025-01-01, or label:important.
      </p>
      <Button label="Refine search" size="sm" surface="soft" onclick={() => searchInput?.focus()} />
    </div>
  {/if}

  <!-- The failed search already says that search by meaning is off. -->
  {#if session.coverage && !(session.coverage.status === 'disabled' && loader.error && loader.errorCode === 'vector_not_enabled')}
    <SearchCoverage
      requestedMode={exploreState.current.searchMode}
      coverage={session.coverage}
      onaction={handleCoverageAction}
    />
  {/if}

  {#if loader.result?.searchDeletionScope === 'active'}
    <p class="scope-note" role="status">Semantic search covers active messages only.</p>
  {/if}

  {#if meetingContext?.error}<p role="status">{meetingContext.error}</p>{/if}
  {#if meetingContext?.scope || meetingScope}
    <div class="meeting-overview" {@attach overlayScrollbars({ axis: 'y' })}>
      <MessageMeetingSummary {client} scope={(meetingContext?.scope ?? meetingScope)!} refreshKey={String(session.meetingOverview?.refreshKey ?? 0)}
        onReloadScope={reloadOverviewMeetings} {onOpenMeeting} />
    </div>
  {/if}

  <div
    class="results-split"
    class:results-split--open={Boolean(readingTargetKey)}
    class:results-split--right={previewRight}
    class:results-split--solo={solo}
    style:min-height={scope && readingTargetKey && !previewRight && !solo ? `${stackedListMin + stackedReaderMin + splitHandleSize}px` : undefined}
    bind:this={resultsSplit}
    bind:clientWidth={resultsWidth}
  >
    <SplitPane
      ariaLabel="Resize reading pane"
      storageKey={cardsBeside ? 'msgvault.reading-pane.cards-size' : previewRight ? 'msgvault.reading-pane.right-size' : 'msgvault.reading-pane.size'}
      orientation={previewRight ? 'horizontal' : 'vertical'}
      initialFraction={cardsBeside ? 0.3 : previewRight ? 0.45 : 0.55}
      minPrimary={previewRight ? 360 : stackedListMin}
      minSecondary={previewRight ? 400 : stackedReaderMin}
      collapsed={!readingTargetKey}
    >
      {#snippet primary()}
        <div class="results-primary" class:results-primary--recordings={mediaSearchVisible}>
          {#if mediaSearchVisible}
            <TranscriptHits
              {client}
              participantID={mediaParticipantID}
              missingMessageID={recording.missing ? recordingSelection : undefined}
              query={exploreState.current.query}
              supported={mediaSearchSupported}
              selectedMessageID={recordingSelection}
              onOpen={(hit) => onOpenRecording(hit.message_id)}
            />
            <h2 class="results-heading">Results <span class="count" aria-live="polite">{countLabel}</span></h2>
          {/if}
          {#if exploreState.current.groupingChain.length > 0}
            <GroupTable {sources}
              rows={loader.groupRows}
              dimension={exploreState.current.groupingChain[0]!}
              loading={loader.loading}
              loadingMore={loader.loadingMore}
              hasMore={Boolean(loader.nextCursor)}
              totalCount={loader.result?.totalCount}
              generation={loader.resultGeneration}
              error={loader.error && (searchMessage ?? loader.error)}
              loadFailure={loader.loadFailure}
              errorAction={searchErrorAction}
              pageError={loader.pageError && (searchMessage ?? loader.pageError)}
              unavailable={loader.unavailable}
              drillable={groupingByDimension(exploreState.current.groupingChain[0]!).drillable}
              focusedKey={exploreState.current.activeRow}
              inspectedKey={readingTargetKey}
              scrollAnchor={exploreState.current.scrollAnchor}
              restoring={loader.restoring}
              onDrill={drillGroup}
              onInspect={inspectGroup}
              onLoadMore={loader.loadMore}
              onLoadThroughEnd={loader.loadThroughEnd}
              onActiveKey={(activeRow) => exploreState.replaceTransient({ activeRow })}
              onScrollAnchor={(key, offset) => exploreState.replaceTransient({ scrollAnchor: { key, offset } })}
              onRetry={loader.retry}
            />
          {:else}
            {#if exploreState.current.presentation === 'timeline'}
              <PersonTimeline
                rows={loader.rows}
                filters={exploreState.current.filters}
                {selection}
                loading={loader.loading}
                loadingMore={loader.loadingMore}
                hasMore={Boolean(loader.nextCursor)}
                totalCount={listedCount}
                generation={loader.resultGeneration}
                unavailable={loader.unavailable}
                error={loader.error && (searchMessage ?? loader.error)}
                loadFailure={loader.loadFailure}
                errorAction={searchErrorAction}
                pageError={loader.pageError && (searchMessage ?? loader.pageError)}
                focusedKey={exploreState.current.activeRow}
                inspectedKey={readingTargetKey}
                scrollAnchor={exploreState.current.scrollAnchor}
                restoring={loader.restoring}
                onOpen={openRow}
                onScrollAnchor={(key, offset, row) => exploreState.replaceTransient({ scrollAnchor: { key, offset, row } })}
                onLoadMore={loader.loadMore}
                onLoadThroughEnd={loader.loadThroughEnd}
                onActiveKey={(activeRow) => exploreState.replaceTransient({ activeRow })}
                onVisibleRows={(rowKeys) => {
                  session.visibleLexicalRowKeys = rowKeys;
                }}
                onRetry={loader.retry}
                {timeSort}
                onTimeSort={timeSortToggle}
                {unfiltered}
              />
            {:else}
              <EverythingTable
                rows={loader.rows}
                filters={exploreState.current.filters}
                layout={exploreState.current.presentation === 'conversations' ? 'cards' : 'table'}
                selection={scope ? undefined : selection}
                columns={exploreState.current.columns}
                columnWidths={exploreState.current.columnWidths}
                focusedKey={exploreState.current.activeRow}
                inspectedKey={readingTargetKey}
                scrollAnchor={exploreState.current.scrollAnchor}
                restoring={loader.restoring}
                loading={loader.loading}
                loadingMore={loader.loadingMore}
                hasMore={Boolean(loader.nextCursor)}
                totalCount={listedCount}
                generation={loader.resultGeneration}
                unavailable={loader.unavailable}
                error={loader.error && (searchMessage ?? loader.error)}
                loadFailure={loader.loadFailure}
                errorAction={searchErrorAction}
                pageError={loader.pageError && (searchMessage ?? loader.pageError)}
                onOpen={openRow}
                onScrollAnchor={(key, offset, row) => exploreState.replaceTransient({ scrollAnchor: { key, offset, row } })}
                onLoadMore={loader.loadMore}
                onLoadThroughEnd={loader.loadThroughEnd}
                onActiveKey={(activeRow) => exploreState.replaceTransient({ activeRow })}
                onVisibleRows={(rowKeys) => {
                  session.visibleLexicalRowKeys = rowKeys;
                }}
                onRetry={loader.retry}
                {timeSort}
                onTimeSort={timeSortToggle}
                {unfiltered}
              />
            {/if}
            {#if !scope}<SelectionBar
              {selection}
              totalCount={loader.result?.totalCount}
              allMatching={allMatchingSelection}
              preflight={selectionPreflight}
              {client}
              {meetingSelection}
              {canExportMeetings}
              onExport={exportSelection}
              {onReviewDeletion}
              onClear={focusGrid}
            />
            {/if}
          {/if}
        </div>
      {/snippet}
      {#snippet secondary()}
        {#if readingTargetKey}
          <ReadingPane
            {client}
            selection={readingSelection}
            targetKey={readingTargetKey}
            status={readingState.status}
            statusMessage={readingState.message}
            onRetry={recordingSelection && !recording.missing ? () => readingDetailRetryRevision += 1
              : readingState.status !== 'unavailable' ? undefined
              : parseGroupSelection(readingTargetKey) ? reloadGroupMeetings : () => loader.retry()}
            unavailable={readingState.unavailable}
            predicate={exploreState.predicate()}
            onClose={closeReadingPane}
            back={solo}
            {onOpenMeeting}
            onReloadMeetings={reloadGroupMeetings}
            onOpenSettings={() => commitNavigation(tasksSettingsDestination())}
            onOpenPerson={openRelationship}
            {conversationStart}
            {conversationEnd}
            {conversationAnchorId}
            conversationTitleAnchorId={Number(exploreState.current.conversationTitleAnchor) || undefined}
            bind:anchorTitle={readingAnchorTitle}
            onConversationAnchorChange={changeConversationAnchor}
          />
        {/if}
      {/snippet}
    </SplitPane>
  </div>
  {/if}

  {#if localSearchOff && localSetup}
    <div class="local-search-hint">
      <SearchByMeaningHint onturnon={openSearchSettings} />
    </div>
  {/if}

</svelte:element>

<style>
  .local-search-hint { margin: 0; line-height: 1.45; }
  .local-search-hint :global(.kit-search-by-meaning-hint) { font-size: var(--font-size-xs); text-wrap: balance; }
  .local-search-hint :global(button) { text-decoration: underline; }
  .everything-workspace {
    display: flex;
    width: 100%;
    min-width: 0;
    min-height: 0;
    flex: 1;
    flex-direction: column;
    gap: var(--space-4);
    padding: var(--space-5) var(--page-gutter) var(--space-4);
    overflow: hidden;
  }

  /* The panel scrolls inside the page, below the header. */
  .first-run { min-height: 0; overflow-y: auto; }
  .meeting-overview { width: 100%; max-width: 100%; min-width: 0; max-height: 42vh; overflow-x: hidden; overflow-y: auto; flex: none; }

  .scope-note {
    margin: 0;
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }

  .search-limit {
    display: flex;
    min-width: 0;
    min-height: 32px;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-4);
    padding: var(--space-2) var(--space-3);
    background: var(--bg-inset);
    border: var(--border-width) solid var(--border-muted);
    border-radius: var(--radius-md);
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
  }

  .search-limit p {
    min-width: 0;
    margin: 0;
    line-height: 1.4;
  }

  .search-limit__title {
    margin-right: var(--space-1);
    color: var(--text-primary);
    font-weight: var(--font-weight-semibold);
  }

  .results-split {
    contain: size;
    display: flex;
    min-width: 0;
    min-height: 200px;
    flex: 1;
    overflow: hidden;
  }

  .results-split--solo :global([data-split-pane]) { position: relative; }
  .results-split--solo :global([data-pane='primary']) {
    position: absolute;
    inset: 0;
    visibility: hidden;
  }
  .results-split--solo :global(.handle-reset) { display: none; }
  .results-split.results-split--solo :global([data-pane='secondary']) {
    flex-grow: 1;
    flex-shrink: 1;
    border: 0;
  }
  .results-split--solo :global(.reading-pane) {
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
  }

  .results-primary {
    display: flex;
    min-width: 0;
    height: 100%;
    flex-direction: column;
  }
  .results-primary--recordings { container: results / size; min-height: 0; gap: var(--space-3); }
  .results-heading { margin: 0; font-size: var(--font-size-sm); font-weight: var(--font-weight-semibold); }
  .results-heading .count { color: var(--text-secondary); font-size: var(--font-size-xs); font-weight: var(--font-weight-normal); font-variant-numeric: tabular-nums; }

  /* The reading pane provides its own surface; the split's secondary pane
   * frames it on every edge except the one beside the drag handle. The
   * handle is the divider, so neither frame draws a border on that edge. */
  .results-split :global([data-pane='secondary']) {
    border: 1px solid var(--border-default);
    border-top: 0;
    border-radius: 0 0 var(--radius-md) var(--radius-md);
  }

  .results-split--open:not(.results-split--right) :global(:is(.everything-table, .group-table)) {
    border-bottom: 0;
    border-bottom-left-radius: 0;
    border-bottom-right-radius: 0;
  }

  .results-split--open.results-split--right :global(:is(.everything-table, .group-table)) {
    border-right: 0;
    border-top-right-radius: 0;
    border-bottom-right-radius: 0;
  }

  .results-split--right :global([data-pane]) {
    overflow: hidden;
  }

  .results-split--right :global([data-pane='secondary']) {
    border-top: 1px solid var(--border-default);
    border-left: 0;
    border-radius: 0 var(--radius-md) var(--radius-md) 0;
  }
</style>
