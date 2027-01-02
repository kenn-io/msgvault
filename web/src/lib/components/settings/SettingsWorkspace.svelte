<script lang="ts">
  import PeopleCatalogSettings from './PeopleCatalogSettings.svelte';
  import {
    getLocalEmbeddings,
    enableLocalEmbeddings,
    disableLocalEmbeddings,
    getEmbeddingStatus as generatedGetEmbeddingStatus,
    getSettings as generatedGetSettings,
    getVisualAttachmentStatus as generatedGetVisualAttachmentStatus,
    patchSettings as generatedPatchSettings,
    runCLI as generatedRunCLI,
  } from '../../api/generated/api/api';
  import { requireCompletedCLIRun } from '../../api/cli-run';
  import { Card, Disclosure, SettingsLayout, Toggle, Button, IconButton, EmptyState, type SettingsCategory } from '@kenn-io/kit-ui';
  import { getContext, onMount, onDestroy, tick, untrack } from 'svelte';
  import type { APIClient } from '../../api/client';
  import { sentenceCase } from '../../explore/labels';
  import type {
    EmbeddingStatus,
    LocalEmbeddingsStatus,
    PersonEnrichmentProviderSetting as GeneratedPersonEnrichmentProviderSetting,
    ProviderCredentialResponse as GeneratedProviderCredentialResponse,
    SettingUpdate as GeneratedSettingUpdate,
    SettingsResponse as GeneratedSettingsResponse,
    Status as VisualStatus,
  } from '../../api/generated/models';
  import { createExploreAPI } from '../../explore/api';
  import { settingsNavigationTarget, type CardDAVSettingsRequest, type SettingsNavigationTarget } from '../../carddav/navigation';
  import { appearance, type DensityPreference, type ThemePreference } from '../../theme/preferences.svelte';
  import { PeopleInferenceController } from '../../settings/people-inference-controller.svelte';
  import { runOperationAction } from '../../operations/actions';
  import type { OperationsController } from '../../operations/controller.svelte';
  import { pendingSecret } from '../../settings/secrets';
  import { restartAndReconnect } from '../../settings/restart';
  import { provideUnsavedForms } from '../../settings/unsaved-forms.svelte';
  import type { SearchCoverageValue } from '../../search/modes';
  import {
    isChange,
    isIncompleteNumber,
    persistedValue,
    readOnlyValue,
    typedValue,
    valueText,
    type SettingState,
    type SettingGroupState,
  } from '../../settings/catalog';
  import { localSearchState, localSearchLabels } from '../../settings/local-embeddings';
  import { overviewRows, type OverviewAction } from '../../settings/overview';
  import {
    EDITED_WITH,
    LABELS,
    OPTION_LABELS,
    RAIL,
    layoutCategory,
    type Block,
    type CategoryID,
  } from '../../settings/layout';
  import RefreshCwIcon from '@lucide/svelte/icons/refresh-cw';
  import CardDAVSettingsWorkspace from './CardDAVSettingsWorkspace.svelte';
  import PeopleInferenceSettings from './PeopleInferenceSettings.svelte';
  import PersonEnrichmentProviderCard from './PersonEnrichmentProviderCard.svelte';
  import PersonEnrichmentProviderCreator from './PersonEnrichmentProviderCreator.svelte';
  import SecretField from './SecretField.svelte';
  import ProviderCredentialControl from './ProviderCredentialControl.svelte';
  import SettingField from './SettingField.svelte';
  import TelegramChatPicker from './TelegramChatPicker.svelte';
  import type { SelectionMode } from './SyncSelection.svelte';
  import type { OperationStatusAuthority } from '../../explore/models';
  import SettingsOverview from './SettingsOverview.svelte';
  import InlineNotice from '../common/InlineNotice.svelte';

  // Theme and density live in this browser, so they apply at once and stay
  // out of Save changes.
  const browserField = { group: 'browser', kind: 'string', description: '', restart_required: false } as const;
  const THEME_FIELD: SettingState = { ...browserField, key: 'theme', label: 'Theme', options: ['system', 'light', 'dark'] };
  const DENSITY_FIELD: SettingState = { ...browserField, key: 'density', label: 'Density', options: ['compact', 'comfortable'] };

  type SecretUpdate = { action: 'set'; value: string } | { action: 'clear' };
  type SettingUpdate = GeneratedSettingUpdate;
  type ProviderSetting = GeneratedPersonEnrichmentProviderSetting;
  type CredentialResponse = GeneratedProviderCredentialResponse;
  type SettingsDocument = GeneratedSettingsResponse;

  let {
    client,
    operationsController,
    plainHTTPWarning = false,
    cardDAVRequest = undefined,
    navigationTarget = undefined,
    category = 'overview',
    onCategoryChange = () => undefined,
    onSources = () => undefined,
    onOpenStatus = () => undefined,
    onCardDAVRequestConsumed = () => undefined,
    onSearchModeSaved = () => undefined,
    onStatusChange = () => undefined,
    onDirectoryChange,
    onOpenPerson,
  }: {
    client: APIClient;
    operationsController: OperationsController;
    plainHTTPWarning?: boolean;
    cardDAVRequest?: CardDAVSettingsRequest;
    navigationTarget?: SettingsNavigationTarget;
    category?: string;
    onSources?: () => void;
    onOpenStatus?: (authority: OperationStatusAuthority) => void;
    onCategoryChange?: (categoryID: string) => void;
    onCardDAVRequestConsumed?: (key: number) => void;
    onSearchModeSaved?: (mode: string) => void;
    onStatusChange?: () => void;
    onDirectoryChange?: () => void | Promise<void>;
    onOpenPerson?: (personID: number) => void;
  } = $props();

  let settings = $state<SettingState[]>([]);
  let groups = $state<SettingGroupState[]>([]);
  let providers = $state<ProviderSetting[]>([]);
  let etag = $state('');
  let credentialETag = $state('');
  let drafts = $state<Record<string, unknown>>({});
  let secretUpdates = $state<Record<string, SecretUpdate>>({});
  const inference = new PeopleInferenceController(untrack(() => client), () => loadSettings(true));
  onDestroy(() => inference.destroy());
  let pendingRestart = $state(false);
  let restarting = $state(false);
  let restartError = $state('');
  const restartController = new AbortController();
  onDestroy(() => restartController.abort());

  async function restartDaemon() {
    if (restarting || unsaved) return;
    restarting = true;
    restartError = '';
    try {
      await restartAndReconnect(client, restartController.signal, async signal => { await loadSettings(true, signal); refreshFeatureStatus(); onStatusChange(); });
    } catch (cause) {
      if (!restartController.signal.aborted) restartError = cause instanceof Error ? cause.message : "Couldn't restart msgvault.";
    } finally {
      restarting = false;
    }
  }
  let loading = $state(true);
  let loaded = $state(false);
  let saving = $state(false);
  // The sweep controller stays busy through its settings refresh, and
  // provider writes start a sweep refresh before releasing their lock.
  // Keep both guards here so category changes cannot break the ETag handoff.
  let providerSaving = $state(false);
  const configSaving = $derived(saving || providerSaving || inference.busy);
  function beginProviderSave(): (() => void) | undefined {
    if (configSaving) return;
    providerSaving = true;
    return () => { providerSaving = false; };
  }
  let error = $state('');
  let buildError = $state('');
  let buildNotice = $state('');
  // The start action whose build failed, so its button offers Retry while the error shows.
  let buildFailedID = $state('');
  let activeCategory = $state(untrack(() => category));
  let peopleInference = $state<PeopleInferenceSettings>();
  let root = $state<HTMLElement>();
  let embeddingStatus = $state<EmbeddingStatus>();
  let localStatus = $state<LocalEmbeddingsStatus>();
  let localError = $state('');
  let localPosting = $state(false);
  let localTurningOff = $state(false);
  let localTimer: ReturnType<typeof setTimeout> | undefined;
  const localController = new AbortController();
  onDestroy(() => { localController.abort(); clearTimeout(localTimer); });
  async function loadLocalSearch(): Promise<void> {
    let dropped = false;
    try {
      const { data, response, error } = await getLocalEmbeddings({ ...client, signal: localController.signal });
      if (localController.signal.aborted || localTurningOff) return;
      // A rejection with a diagnostic, such as a malformed config, ends what this page can follow.
      if (!response.ok && error?.message) {
        // Drop the old status so the row offers a Retry that reads status again rather than Turn on.
        localStatus = undefined;
        localError = error.message;
      }
      if (!response.ok || !data) return;
      const active = data.running || data.phase !== 'idle';
      const indexing = localStatus && localStatus.phase !== 'indexing' && data.phase === 'indexing';
      const ended = !active && localStatus && (localStatus.running || localStatus.phase !== 'idle');
      if ((indexing || ended) && configSaving) { dropped = true; return; }
      localStatus = data;
      localError = data.error ?? '';
      if (active) statusRevision += 1;
      if (indexing || ended) await loadSettings(true);
      if (ended) refreshFeatureStatus();
    } catch { /* Keep observing an active setup after a temporary request failure. */ }
    finally {
      // With no status to show, offer a Retry.
      if (!localStatus && !localError && !localController.signal.aborted) localError = "Couldn't check built-in search.";
      clearTimeout(localTimer);
      if (!localController.signal.aborted && (dropped || localStatus && (localStatus.running || localStatus.phase !== 'idle'))) localTimer = setTimeout(() => void loadLocalSearch(), 1000);
    }
  }
  async function turnOnLocalSearch(): Promise<void> {
    if (localPosting || localStatus?.running || (localStatus && localStatus.phase !== 'idle')) return;
    localPosting = true;
    localError = '';
    error = '';
    try {
      const { data, response, error } = await enableLocalEmbeddings(client);
      if (!response.ok || !data) throw new Error(error?.message || 'Could not turn on search by meaning.');
      localStatus = data;
      clearTimeout(localTimer);
      void loadLocalSearch();
    } catch (cause) { localError = cause instanceof Error ? cause.message : 'Could not turn on search by meaning.'; }
    finally { localPosting = false; }
  }
  async function turnOffLocalSearch(): Promise<void> {
    if (localPosting) return;
    localPosting = localTurningOff = true;
    error = '';
    try {
      const { response, error: failed } = await disableLocalEmbeddings(client);
      if (!response.ok) throw new Error(failed?.message || "Couldn't turn off search by meaning.");
      localTurningOff = false;
      localStatus = undefined;
      void loadLocalSearch();
      refreshFeatureStatus();
      if (!configSaving) await loadSettings(true);
    } catch (cause) {
      localTurningOff = false;
      // Reloading can clear the page notice, so report the failure after it.
      await loadLocalSearch();
      error = cause instanceof Error ? cause.message : "Couldn't turn off search by meaning.";
    } finally { localPosting = localTurningOff = false; }
  }
  const localSearch = $derived(localStatus ? localSearchState(localStatus, embeddingStatus) : undefined);
  const searchTabRow = $derived(Boolean(localStatus || localError));
  let visualStatus = $state<VisualStatus>();
  const operationStatus = $derived(operationsController.snapshot);
  const lanes = $derived(operationStatus.statusLanes.flatMap(lane => lane.kinds));
  let coverage = $state<Pick<SearchCoverageValue, 'status' | 'actions'>>();
  let building = $state<Record<string, boolean>>({});
  let consumedCategoryRequestKey: number | undefined;
  let focusedNavigationSettingKey: string | undefined;

  const categories: SettingsCategory[] = RAIL.map(({ id, label }) => ({ id, label }));
  const label = $derived(categories.find((candidate) => candidate.id === activeCategory)?.label ?? '');
  const layout = $derived(layoutCategory(activeCategory as CategoryID, settings, groups));
  const dirtyCount = $derived(Object.keys(drafts).length + Object.keys(secretUpdates).length + blockedOnlyCount());
  const draftNeedsRestart = $derived(settings.some(setting => setting.restart_required && isDirty(setting.key)));
  const unsavedForms = provideUnsavedForms();
  const unsaved = $derived(dirtyCount > 0 || unsavedForms.any);
  let pendingLeave = $state<{ leave: () => void; stay?: () => void }>();
  const registerLeave = getContext<((hold?: (leave: () => void, stay?: () => void) => boolean, cancel?: () => void) => void) | undefined>('msgvault:hold-settings-leave');
  registerLeave?.(
    // A pending save carries the bar's drafts, but never a self-saving form's edits.
    (leave, stay) => ((dirtyCount > 0 && !saving) || unsavedForms.any) && (pendingLeave = { leave, stay }, true),
    () => { pendingLeave = undefined; }
  );
  onDestroy(() => registerLeave?.(undefined));
  function focusStay(node: HTMLElement) {
    node.querySelector('button')?.focus();
  }
  function stay() {
    pendingLeave?.stay?.();
    pendingLeave = undefined;
  }
  function discardAndLeave() {
    const leave = pendingLeave?.leave;
    pendingLeave = undefined;
    discardChanges();
    unsavedForms.discard();
    leave?.();
  }
  // An emptied number field is a draft in progress, not a value: it keeps the
  // row on, cannot be saved, and never stands in for the off value.
  // Fields that cannot be saved yet, with the reason the save bar shows.
  let saveBlocks = $state<Record<string, string>>({});
  let selectionModes = $state<Record<string, SelectionMode | undefined>>({});
  const saveBlock = $derived(Object.values(saveBlocks)[0]);
  /** A blocked field with no draft, such as a mode switch on empty lists, still counts as a change so Discard shows. */
  function blockedOnlyCount(): number {
    return Object.keys(saveBlocks).filter((key) => !isFieldDirty(key)).length;
  }
  function blockSave(key: string, reason: string | undefined) {
    if (saveBlocks[key] === reason) return;
    const next = { ...saveBlocks };
    if (reason) next[key] = reason;
    else delete next[key];
    saveBlocks = next;
  }
  const incompleteDrafts = $derived(Object.entries(drafts).filter(([key, value]) => isIncompleteNumber(find(key), value)).length);
  const features = $derived(overviewRows(lanes, embeddingStatus, visualStatus, coverage));

  let peopleCatalog = $state<PeopleCatalogSettings>();
  const catalog = $derived(peopleCatalog?.providerCatalog());
  const fieldsError = $derived(catalog?.error ?? '');
  const fieldsReady = $derived(!!catalog && !catalog.loading && !fieldsError);
  const locationKey = $derived(catalog?.targets.find(t => t.universal_id === '2068efb0-9808-498b-ac3a-8e0a87d4513a' && !t.sensitive)?.key ?? '');
  const fields = $derived.by(() => {
    if (!catalog) return [];
    const labels = new Map(catalog.definitions.map(d => [d.slug, d.label]));
    return catalog.targets.map(t => ({ key: t.key, label: t.kind === 'employment' ? 'Work' : labels.get(t.slug) || t.description || sentenceCase(t.slug), sensitive: t.sensitive })).sort((a, b) => a.label.localeCompare(b.label));
  });

  onMount(() => {
    void loadSettings(false);
    void loadLocalSearch();
  });

  let followedCategory = untrack(() => category);
  $effect(() => {
    if (category === followedCategory) return;
    followedCategory = category;
    activeCategory = category;
  });
  // Any navigation while a leave is pending cancels it. A rail click stays
  // first, so an unindexed held entry gets Settings back before the push.
  $effect(() => {
    void [category, navigationTarget];
    untrack(() => { pendingLeave = undefined; });
  });
  function selectCategory(categoryID: string): void {
    stay();
    onCategoryChange(activeCategory = categoryID);
  }

  // Refresh index counts when a build starts or ends.
  let statusRevision = $state(0);
  // Changes when a build starts or ends elsewhere, such as in another tab.
  const messageRun = $derived.by(() => {
    const found = lanes.find(lane => lane.kind === 'message_embedding');
    return [found?.active?.id, found?.latest?.id, found?.latest?.state].join();
  });
  $effect(() => {
    if (activeCategory !== 'overview' && !(activeCategory === 'search' && searchTabRow)) return;
    void [statusRevision, messageRun, Object.keys(building)];
    const controller = new AbortController();
    void createExploreAPI(client).coverage([], controller.signal)
      .catch(() => ({ status: 'unavailable' as const, actions: [] }))
      .then(value => { if (!controller.signal.aborted) coverage = value; });
    void generatedGetEmbeddingStatus(undefined, { ...client, signal: controller.signal })
      .then(({ data, response }) => {
        if (!controller.signal.aborted) embeddingStatus = response.ok ? data : undefined;
      })
      .catch(() => { if (!controller.signal.aborted) embeddingStatus = undefined; });
    if (activeCategory === 'overview') {
      void generatedGetVisualAttachmentStatus({ ...client, signal: controller.signal })
        .then(({ data, response }) => {
          if (!controller.signal.aborted) visualStatus = response.ok ? data : undefined;
        })
        .catch(() => { if (!controller.signal.aborted) visualStatus = undefined; });
    }
    return () => controller.abort();
  });

  function refreshFeatureStatus(): void {
    buildNotice = '';
    statusRevision += 1;
    void operationsController.refreshStatus();
    void loadLocalSearch();
  }

  async function build(id: string, run: () => Promise<void>): Promise<void> {
    if (building[id]) return;
    building[id] = true;
    buildError = '';
    buildNotice = '';
    buildFailedID = '';
    try {
      const operation = run();
      onStatusChange();
      await operation;
      // The daemon keeps a failed local setup's error, which a finished index build settles.
      if (id === 'messages') localError = '';
    } catch (cause) {
      buildError = cause instanceof Error ? cause.message : "Can't build the index.";
      buildFailedID = id;
    } finally {
      delete building[id];
      statusRevision += 1;
      onStatusChange();
    }
  }

  async function focusSetting(categoryID: string | undefined, settingKey: string | undefined): Promise<void> {
    if (categoryID) selectCategory(categoryID);
    await tick();
    const field = settingKey
      ? root?.querySelector<HTMLElement>(`[data-setting-key="${settingKey}"]`)
      : root?.querySelector<HTMLElement>('#settings-category-heading');
    field?.closest('details')?.setAttribute('open', '');
    field?.focus();
  }
  function setUp(action: Extract<OverviewAction, { kind: 'settings' }>): void {
    const target = settingsNavigationTarget(action.target.settingsAuthority);
    void focusSetting(target?.categoryID ?? action.target.settingsCategory, target?.settingKey);
  }
  function startFeature(action: Extract<OverviewAction, { kind: 'start' }>): void {
    void build(action.id, async () => {
      if (action.id === 'messages') return createExploreAPI(client).runCoverageAction('build_index', coverage?.status ?? 'unavailable');
      const result = await runOperationAction(action.id, client, action.confirms);
      if (result.outcome === 'pending') buildNotice = result.message ?? '';
      else if (result.outcome !== 'succeeded') throw new Error(result.message);
    });
  }
  // Retries a failed local search build by finishing or topping up the index, as setup does.
  function retryLocalBuild(): void {
    void build('messages', async () => {
      const { data, error, response } = await generatedRunCLI({ args: ['embeddings', 'build', '--backstop', '--yes'] }, client);
      if (!response.ok) throw new Error(apiErrorMessage(error, "Can't build the index."));
      requireCompletedCLIRun(data ?? '');
    });
  }

  $effect(() => {
    const target = navigationTarget;
    if (target) {
      activeCategory = target.categoryID;
      if (loading || target.settingKey === focusedNavigationSettingKey) return;
      void focusSetting(undefined, target.settingKey);
      focusedNavigationSettingKey = target.settingKey;
      return;
    }
    focusedNavigationSettingKey = undefined;
  });

  $effect(() => {
    const request = cardDAVRequest;
    if (!request || request.key === consumedCategoryRequestKey) return;
    activeCategory = 'carddav';
    if (request.conflictID === undefined && request.connection === undefined) {
      consumedCategoryRequestKey = request.key;
      onCardDAVRequestConsumed(request.key);
    }
  });

  async function loadSettings(retainDrafts: boolean, signal?: AbortSignal): Promise<void> {
    if (!retainDrafts) loading = true;
    try {
      const [{ data: document, error: responseError, response }] = await Promise.all([generatedGetSettings({ ...client, signal }), inference.load(signal)]);
      if (!document) throw new Error(apiErrorMessage(responseError, "Can't load settings."));
      loaded = true;
      adoptSettings(document.settings);
      groups = document.groups;
      providers = document.person_enrichment_providers ?? [];
      pendingRestart = document.pending_restart;
      etag = response.headers.get('ETag') ?? '';
      credentialETag = response.headers.get('Credential-ETag') ?? document.credential_etag ?? '';
      if (retainDrafts) pruneSettledDrafts();
      else discardChanges();
      error = '';
    } catch (cause) {
      if (signal) throw cause;
      error = cause instanceof Error ? cause.message : "Can't load settings.";
    } finally {
      loading = false;
    }
  }
  function find(key: string): SettingState | undefined {
    return settings.find((candidate) => candidate.key === key);
  }
  function currentValue(setting: SettingState): unknown {
    return Object.hasOwn(drafts, setting.key) ? drafts[setting.key] : persistedValue(setting);
  }
  function setDraft(key: string, value: unknown) {
    const setting = find(key);
    if (setting && !isChange(setting, value)) {
      const next = { ...drafts };
      delete next[key];
      drafts = next;
      return;
    }
    drafts = { ...drafts, [key]: value };
  }
  // Only the search switch and the text provider rows follow the shared server;
  // other inherited rows are plain defaults and stay editable.
  function sharedLocked(setting: SettingState | undefined): boolean {
    return Boolean(setting?.inherited)
      && (setting!.key === 'vector.enabled' || setting!.key.startsWith('vector.embeddings.'));
  }
  // A chat selection is one edit of both lists and its mode. When the stored
  // lists change under it, the edit no longer applies, so it is dropped and the
  // picker shows the stored selection.
  const SELECTION_KEYS = ['telegram.chats', 'telegram.exclude_chats'];
  function storedSelection(list: readonly SettingState[]): string {
    return JSON.stringify(SELECTION_KEYS.map((key) => {
      const setting = list.find((candidate) => candidate.key === key);
      return setting ? persistedValue(setting) : undefined;
    }));
  }
  function adoptSettings(next: SettingState[]) {
    if (storedSelection(settings) !== storedSelection(next)) {
      drafts = Object.fromEntries(Object.entries(drafts).filter(([key]) => !SELECTION_KEYS.includes(key)));
      selectionModes = {};
      blockSave('telegram.chats', undefined);
    }
    settings = next;
  }
  // After a reload that keeps local edits, drop the ones the daemon already
  // holds: a draft equal to the new persisted value, or a clear for a secret
  // that is no longer configured. Rows the shared search server now owns lock,
  // so their edits go too.
  function pruneSettledDrafts() {
    drafts = Object.fromEntries(Object.entries(drafts).filter(([key, value]) => !sharedLocked(find(key)) && isChange(find(key), value)));
    secretUpdates = Object.fromEntries(Object.entries(secretUpdates).filter(([key, update]) => !sharedLocked(find(key)) && (update.action === 'set' || find(key)?.secret?.configured)));
  }
  function setSecret(setting: SettingState, value: string) {
    secretUpdates = { ...secretUpdates, [setting.key]: { action: 'set', value } };
  }
  // Clearing drops a key that is still waiting, and stages the removal of a stored one.
  function clearSecret(setting: SettingState) {
    const configured = setting.secret?.configured;
    const next = { ...secretUpdates };
    delete next[setting.key];
    if (configured) next[setting.key] = { action: 'clear' };
    secretUpdates = next;
  }
  function discardChanges() {
    drafts = {};
    selectionModes = {};
    saveBlocks = {};
    secretUpdates = {};
  }
  // The save bar takes the focused button with it, so focus moves to the
  // category heading.
  async function focusCategoryHeading() {
    await tick();
    root?.querySelector<HTMLElement>('#settings-category-heading')?.focus();
  }
  function discard() {
    discardChanges();
    void focusCategoryHeading();
  }
  function isDirty(key: string): boolean {
    return key in drafts || key in secretUpdates;
  }
  /** A field is changed when its setting, or a setting it also edits, is. */
  function isFieldDirty(key: string): boolean {
    return isDirty(key) || Object.entries(EDITED_WITH).some(([other, owner]) => owner === key && isDirty(other));
  }

  async function saveSettings() {
    if (configSaving || dirtyCount === 0) return;
    const updates: SettingUpdate[] = [
      ...Object.entries(drafts)
        .filter(([key]) => !find(key)?.read_only)
        .map(([key, value]) => ({ key, value: typedValue(find(key), value) })),
      ...Object.entries(secretUpdates).map(([key, secret]) => ({ key, secret })),
    ];
    saving = true;
    error = '';
    try {
      const {
        data: result,
        error: responseError,
        response,
      } = await generatedPatchSettings({ updates }, { ...client, headers: { 'If-Match': etag } });
      if (response.status === 412) {
        await loadSettings(true);
        error = 'The settings changed on disk. The latest are loaded. Review your changes and save again.';
        if (dirtyCount === 0) void focusCategoryHeading();
        return;
      }
      if (!result) {
        error = apiErrorMessage(responseError, "Can't save settings.");
        return;
      }
      settings = result.settings;
      providers = result.person_enrichment_providers ?? providers;
      pendingRestart = result.pending_restart;
      etag = response.headers.get('ETag') ?? etag;
      credentialETag = response.headers.get('Credential-ETag') ?? result.credential_etag ?? credentialETag;
      discardChanges();
      void Promise.all([focusCategoryHeading(), inference.load()]);
      const saved = find('web.default_search_mode');
      const mode = saved && persistedValue(saved);
      if (typeof mode === 'string' && updates.some(({ key }) => key === 'web.default_search_mode')) {
        onSearchModeSaved(mode);
      }
    } catch (cause) {
      error = cause instanceof Error ? cause.message : "Can't save settings.";
    } finally {
      refreshFeatureStatus();
      saving = false;
      onStatusChange();
    }
  }
  function apiErrorMessage(responseError: unknown, fallback: string): string {
    if (typeof responseError === 'object' && responseError !== null && 'message' in responseError) {
      const message = (responseError as { message?: unknown }).message;
      if (typeof message === 'string' && message) return message;
    }
    return fallback;
  }
  function credentialSaved(response: CredentialResponse, nextETag: string) {
    credentialETag = nextETag;
    pendingRestart = pendingRestart || response.pending_restart;
    settings = settings.map((setting) =>
      setting.credential_id === response.credential_id ? { ...setting, secret: response.state } : setting,
    );
    providers = providers.map((provider) =>
      provider.credential_id === response.credential_id ? { ...provider, credential: response.state } : provider,
    );
  }
  function credentialDisabledReason(credentialID: string): string {
    return Object.hasOwn(drafts, `${credentialID}.endpoint`) ? 'Save endpoint settings first before changing this credential.' : '';
  }
  function providerSaved(document: SettingsDocument, nextETag: string) {
    adoptSettings(document.settings);
    providers = document.person_enrichment_providers ?? providers;
    pendingRestart = document.pending_restart;
    [etag, credentialETag] = [nextETag, document.credential_etag || credentialETag];
    void inference.load();
  }
  function rowLabel(setting: SettingState): string {
    if (Object.hasOwn(LABELS, setting.key)) return LABELS[setting.key]!;
    return setting.label || humanizeKey(setting.key);
  }
  function humanizeKey(key: string): string {
    const words = (key.split('.').at(-1) ?? key).replaceAll('_', ' ');
    return words.charAt(0).toUpperCase() + words.slice(1);
  }
  // Rows that only matter once something else is on stay out of the way until then.
  function visible(setting: SettingState): boolean {
    if (setting.key.startsWith('vector.people.') && setting.key !== 'vector.people.enabled') {
      return isDirty(setting.key) || Boolean(currentValue(find('vector.people.enabled') ?? setting));
    }
    return true;
  }
  function rowFields(row: string | readonly string[]): SettingState[] {
    return (typeof row === 'string' ? [row] : [...row])
      .map(find)
      .filter((setting): setting is SettingState => setting !== undefined && !setting.read_only && visible(setting) && !Object.hasOwn(EDITED_WITH, setting.key));
  }
  function stringList(value: unknown): string[] {
    return Array.isArray(value) ? value.map(String) : [];
  }
  function isSwitch(setting: SettingState): boolean {
    return setting.kind === 'boolean' && !(setting.options && setting.options.length > 0);
  }
</script>

<svelte:window onbeforeunload={(event) => { if (unsaved) event.preventDefault(); }} />

{#snippet settingsFooter()}
  {#if pendingLeave}
    <span class="unsaved" role="status">Leave Settings and discard unsaved changes?</span>
    <span use:focusStay>
      <Button label="Stay" tone="neutral" surface="outline" onclick={stay} />
    </span>
    <Button label="Discard and leave" tone="info" surface="solid" onclick={discardAndLeave} />
  {:else}
    <span class="unsaved" role="status">
      {`${dirtyCount} unsaved ${dirtyCount === 1 ? 'change' : 'changes'}${incompleteDrafts > 0 ? '. Enter a number to save.' : saveBlock ? `. ${saveBlock}` : draftNeedsRestart ? '.' : ''}`}
      {#if draftNeedsRestart}<span>Restart required after saving.</span>{/if}
    </span>
    <Button label="Discard" disabled={saving} onclick={discard} />
    <Button
      disabled={configSaving || incompleteDrafts > 0 || saveBlock !== undefined}
      tone="info"
      surface="solid"
      label={saving ? 'Saving…' : 'Save changes'}
      onclick={() => void saveSettings()}
    />
  {/if}
{/snippet}

<!-- One setting: a switch, a key, or a labelled field. A setting kept outside
     config.toml passes its own value and onchange. -->
{#snippet control(
  setting: SettingState,
  value: unknown = currentValue(setting),
  onchange: (value: unknown) => void = (next) => setDraft(setting.key, next),
  describedBy?: string,
)}
  {@const text = rowLabel(setting)}
  {@const on = Boolean(currentValue(setting))}
  {@const locked = sharedLocked(setting)}
  <fieldset class="setting-lock" disabled={locked}>
  <div
    class="setting"
    class:setting--switch={isSwitch(setting)}
    class:setting--changed={isFieldDirty(setting.key)}
    data-setting-key={setting.key}
    tabindex="-1"
  >
    {#if isSwitch(setting)}
      <Toggle ariaLabel={text} ariaDescribedby={describedBy} checked={on} onchange={(checked) => setDraft(setting.key, checked)} />
      <span class="setting__label">{text}</span>
      {#if setting.key === 'vector.enabled' && locked}
        <div class="setting__notice"><InlineNotice tone="info" message="Using the shared search server" /></div>
      {/if}
    {:else}
      <span class="setting__label">{text}</span>
      <div class="setting__control">
        {#if setting.kind === 'secret'}
          {@const shown = pendingSecret(setting.secret, secretUpdates[setting.key])}
          {#if setting.credential_id}
            <ProviderCredentialControl
              {client}
              credentialID={setting.credential_id}
              label={text}
              credentialState={setting.secret}
              {credentialETag}
              disabledReason={credentialDisabledReason(setting.credential_id)}
              restartRequired={Boolean(setting.restart_required)}
              onSaved={credentialSaved}
              onConflict={() => loadSettings(true)}
            />
          {:else}
          <SecretField
            label={text}
            configured={shown.configured}
            hint={shown.hint}
            source={setting.secret?.source}
            disabled={setting.secret?.source === 'environment'}
            onreplace={(value) => {
              setSecret(setting, value);
              return true;
            }}
            onclear={shown.configured
              ? () => clearSecret(setting)
              : undefined}
          />
          {/if}
        {:else if setting.key === 'telegram.chats'}
          {@const excludeSetting = find('telegram.exclude_chats')}
          <TelegramChatPicker
            {client}
            included={stringList(currentValue(setting))}
            excluded={excludeSetting ? stringList(currentValue(excludeSetting)) : []}
            bind:mode={selectionModes[setting.key]}
            onchange={(included, excluded) => {
              setDraft('telegram.chats', included);
              if (excludeSetting) setDraft('telegram.exclude_chats', excluded);
            }}
            onblock={(reason) => blockSave(setting.key, reason)}
          />
        {:else}
          <SettingField
            {setting}
            label={text}
            {value}
            optionLabels={OPTION_LABELS[setting.key]}
            {onchange}
          />
        {/if}
      </div>
      {#if setting.validation?.hint}<small class="setting__hint">{setting.validation.hint}</small>{/if}
    {/if}
    {#if isFieldDirty(setting.key)}<span class="kit-sr-only"> (unsaved)</span>{/if}
  </div>
  </fieldset>
{/snippet}

{#snippet featureStatus(rows: typeof features)}
  {#if operationStatus.statusError}
    <EmptyState title="Can't load status"><Button label="Retry" onclick={refreshFeatureStatus} /></EmptyState>
  {:else if !operationStatus.statusReadable}
    <p class="state" role="status">Loading…</p>
  {:else}
    <SettingsOverview
      {localSearch}
      localLabels={localStatus ? localSearchLabels(localStatus) : undefined}
      followedServer={localStatus?.provider === 'server'}
      localEnabled={localStatus?.enabled || Boolean(localStatus?.error)} turningOff={localTurningOff} onLocalSearchOff={() => void turnOffLocalSearch()}
      {localError} onLocalSearch={() => void turnOnLocalSearch()} onRetry={refreshFeatureStatus} onRetryBuild={retryLocalBuild} failedBuild={buildFailedID === 'messages' && coverage?.status === 'initializing' ? '' : buildFailedID}
      onDetails={onOpenStatus} {onSources} {rows} working={building} onSetUp={(action) => void setUp(action)} onStart={startFeature} />
  {/if}
{/snippet}

{#snippet blocks(list: readonly Block[])}
  {#each list as block, index (index)}
    {#if block.description || block.rows.some(row => rowFields(row).length > 0)}
    <section class="block" aria-label={block.title}>
      {#if block.title}
        <div class="block__head">
          <h3>{block.title}</h3>
          {#if block.description}<p class="setting__hint">{block.description}</p>{/if}
        </div>
      {/if}
      <div class="rows">
      {#each block.rows as row, rowIndex (rowIndex)}
        {@const fields = rowFields(row)}
        {@const hintId = rowIndex === 0 && !block.title && block.description ? `setting-block-hint-${block.section ?? index}` : undefined}
        {#if fields.length > 0}
          <div class="row">
            <div class="fields">
              {#each fields as setting (setting.key)}{@render control(setting, undefined, undefined, fields.length === 1 ? hintId : undefined)}{/each}
            </div>
            <!-- An untitled block's description belongs to the switch that leads it. -->
            {#if hintId}<p id={hintId} class="setting__hint">{block.description}</p>{/if}
          </div>
        {/if}
      {/each}
      </div>
    </section>
    {/if}
  {/each}
{/snippet}

<main class="settings" bind:this={root} aria-label="Settings" data-form>
  <h1 class="kit-sr-only">Settings</h1>
  {#if loading || !loaded}<h2 class="settings-title">Settings</h2>{/if}
  {#if loading}
    <p class="state" role="status">Loading…</p>
  {:else if !loaded}
    <EmptyState title="Can't load settings"><Button label="Retry" onclick={() => void loadSettings(false)} /></EmptyState>
  {:else}
    <SettingsLayout
      {categories}
      bind:active={() => activeCategory, selectCategory}
      footer={pendingLeave || dirtyCount > 0 ? settingsFooter : undefined}
    >
      {#snippet panel(activeId)}
        <div class="notices">
          {#if plainHTTPWarning && activeId === 'advanced'}
            <InlineNotice tone="warning" message="This connection uses plain HTTP. Use HTTPS for remote access." />
          {/if}
          {#if error}<p class="notice notice--error" role="alert">{error}</p>{/if}
          {#if buildError && (activeId === 'overview' || (activeId === 'search' && searchTabRow && buildFailedID === 'messages'))}<p class="notice notice--error" role="alert">{buildError}</p>{/if}
          {#if buildNotice && activeId === 'overview'}<InlineNotice tone="info" message={buildNotice} />{/if}
          {#if pendingRestart || inference.status?.pending_restart}
            <div class="restart-notice"><InlineNotice tone="warning" message={unsaved ? 'Restart pending. Save or discard your unsaved changes first, because restarting reloads Settings.' : restarting ? "Restarting msgvault… This page reconnects when it's back. If it doesn't, start msgvault again on its computer." : restartError || 'Restart pending.'} actions={restarting || unsaved ? undefined : [{ label: restartError ? 'Retry' : 'Restart now', onclick: () => void restartDaemon() }]} /></div>
          {/if}
        </div>

        {#snippet category()}
          <div class="category-heading">
            <h2 id="settings-category-heading" tabindex="-1">{label}</h2>
            {#if activeId === 'overview' || activeId === 'search'}
              <IconButton class="feature-refresh" ariaLabel="Refresh feature status" onclick={refreshFeatureStatus}><RefreshCwIcon size={16} /></IconButton>
            {/if}
          </div>

          <fieldset class="settings-fields" disabled={saving || restarting}>
          {#if activeId === 'overview'}
            {@render featureStatus(features)}
          {:else if activeId === 'carddav'}
            <CardDAVSettingsWorkspace
              {onStatusChange}
              {client}
              {settings}
              {cardDAVRequest}
              {onCardDAVRequestConsumed}
              onSettingsRefresh={async () => {
                await loadSettings(true);
                onStatusChange();
              }}
            />
          {:else}
            {#if activeId === 'search' && searchTabRow}
              {@render featureStatus(features.filter(row => row.id === 'message_embedding').map(row => row.action?.kind === 'settings' ? { ...row, action: undefined } : row))}
            {/if}

            {#if activeId === 'browser'}
              <div class="rows">
                <div class="fields">
                  {@render control(THEME_FIELD, appearance.theme, (value) => appearance.setTheme(value as ThemePreference))}
                  {@render control(DENSITY_FIELD, appearance.density, (value) => appearance.setDensity(value as DensityPreference))}
                </div>
                {@render blocks(layout.blocks)}
              </div>
            {:else}
              {@render blocks(layout.blocks)}
            {/if}

            {#if activeId === 'people_catalog'}
              <section class="block" aria-label="Providers">
                <h3>Providers</h3>
                {#if fieldsError}
                  <InlineNotice message="Couldn't load the fields." actionLabel="Retry" onaction={() => void peopleCatalog?.reloadFields()} details={fieldsError} />
                {:else if !fieldsReady}
                  <p class="fields-status" role="status">Loading fields…</p>
                {/if}
                <div class="provider-list">
                  {#each providers as provider, index (provider.name + ":" + index)}
                    <PersonEnrichmentProviderCard
                      {fields}
                      {fieldsReady}
                      {client}
                      {provider}
                      configETag={etag}
                      {configSaving}
                      {beginProviderSave}
                      {credentialETag}
                      onSaved={providerSaved}
                      onConfigConflict={() => loadSettings(true)}
                      onCredentialSaved={(response, nextETag) => {
                        credentialSaved(response, nextETag);
                        void loadSettings(true);
                      }}
                      onCredentialConflict={() => loadSettings(true)}
                    />
                  {/each}
                  <div class="provider-add">
                    {#each ['exa', 'sixtyfour'] as kind (kind)}
                      <PersonEnrichmentProviderCreator
                        {locationKey}
                        {fieldsReady}
                        {client}
                        kind={kind as ProviderSetting['kind']}
                        existingNames={providers.map((provider) => provider.name)}
                        configETag={etag}
                        {configSaving}
                        {beginProviderSave}
                        onSaved={providerSaved}
                        onConflict={() => loadSettings(true)}
                      />
                    {/each}
                  </div>
                </div>
              </section>
              <PeopleInferenceSettings {client} controller={inference} {configSaving} bind:this={peopleInference} />
              <PeopleCatalogSettings bind:this={peopleCatalog} {client} {onDirectoryChange} {onOpenPerson} onFieldsChanged={saved => {
                peopleInference?.refreshFields(saved);
                void loadSettings(true);
              }} />
            {/if}

            {#if layout.advanced.length > 0 || layout.config.length > 0}
            <div class="disclosures">
            {#if layout.advanced.length > 0}
              <Disclosure variant="plain" title="Advanced" class="disclosure">
                <div class="fields fields--list">
                  {#each layout.advanced as setting (setting.key)}{@render control(setting)}{/each}
                </div>
              </Disclosure>
            {/if}

            {#if layout.config.length > 0}
              <Disclosure variant="plain" title="Set in config.toml" class="disclosure">
                <dl class="config">
                  {#each layout.config as setting (setting.key)}
                    <div data-setting-key={setting.key}>
                      <dt>{rowLabel(setting)}</dt>
                      <dd data-mono>{readOnlyValue(setting)}</dd>
                    </div>
                  {/each}
                </dl>
              </Disclosure>
            {/if}
            </div>
            {/if}
          {/if}
          </fieldset>
        {/snippet}

        <!-- Contacts is already a stack of titled cards. -->
        {#if activeId === 'carddav'}
          {@render category()}
        {:else}
          <Card padding="none" class="settings-card">{@render category()}</Card>
        {/if}
      {/snippet}
    </SettingsLayout>
  {/if}
</main>

<style>
  .settings-fields {
    display: flex;
    flex-direction: column;
    gap: var(--space-7);
    min-width: 0;
    margin: 0;
    padding: 0;
    border: 0;
  }
  .settings {
    display: flex;
    flex: 1;
    flex-direction: column;
    min-height: 0;
    width: 100%;
    background: var(--bg-surface);
    line-height: 1.45;
  }
  .settings-title {
    padding: var(--space-6);
    font-size: var(--font-size-lg);
    font-weight: 650;
  }
  .settings :global(.kit-settings) {
    background: var(--bg-primary);
  }
  /* Positioning contains the rows' absolutely positioned screen-reader labels,
     which otherwise stretch the document past the viewport and add a second
     scrollbar. */
  .settings :global(.kit-settings__scroll) {
    position: relative;
  }
  .settings :global(.kit-settings__panel),
  .settings :global(.kit-settings__footer) {
    padding: var(--pane-pad-y) var(--pane-pad-x);
  }
  @media (max-width: 760px) {
    .settings :global(.kit-settings__sidebar) {
      padding-inline: calc(var(--pane-pad-x) - var(--space-4));
    }
    .settings :global(.kit-settings__title) {
      padding-left: var(--space-4);
    }
    /* A dropdown takes its own line, as wide as the card. */
    .setting:not(.setting--switch) > .setting__control:has(:global(.field[data-size='md'])) {
      flex-basis: 100%;
    }
    .setting__control :global(.field[data-size='md']),
    .setting__control :global(.field[data-size='md'] .kit-select-dropdown) {
      width: 100%;
      max-width: none;
    }
  }
  .settings :global(.kit-settings__nav-item) {
    line-height: var(--type-meta-line);
  }
  /* A picker's value is field text, Body on its own line height rather than the page's 1.45. */
  .settings :global(.kit-typeahead__value-text) {
    line-height: var(--type-body-line);
  }
  .state {
    padding: var(--space-6);
    color: var(--text-muted);
  }

  .notices:empty {
    display: none;
  }
  .notices {
    display: grid;
    gap: var(--field-gap);
  }
  /* A notice is padded 12 (L6) with Meta text. */
  .notices :global(.kit-notice) {
    padding: var(--space-box);
    gap: var(--control-gap);
  }
  .restart-notice :global(.kit-notice.kit-notice) {
    border-color: var(--status-warning-ink);
  }
  .notice {
    margin: 0;
    padding: var(--space-box);
    border: 1px solid var(--status-warning-ink);
    border-radius: var(--radius-md);
    background: var(--status-warning-bg);
    color: var(--status-warning-ink);
    font-size: var(--type-meta-size);
    line-height: var(--type-meta-line);
  }
  .notice--error {
    border-color: var(--status-error-ink);
    background: var(--status-error-bg);
    color: var(--status-error-ink);
  }

  .category-heading {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--control-gap);
  }
  .category-heading :global(.feature-refresh) {
    --kit-control-height: 44px;
    margin: -8px;
  }
  h2 {
    margin: 0;
    line-height: var(--type-page-line);
    font-size: var(--type-page-size);
    font-weight: var(--font-weight-semibold);
    letter-spacing: -0.01em;
  }
  /* The card sits close to the page colour, where kit-ui's muted dark edge disappears. */
  .settings :global(.settings-card) {
    border-color: var(--edge-box, var(--border-default));
  }
  .settings :global(.settings-card .category-heading) {
    padding: var(--card-pad-block) var(--card-pad-inline);
    border-bottom: 1px solid var(--edge-divider, var(--border-muted));
  }
  .settings :global(.settings-card h2) {
    font-size: var(--font-size-md);
  }
  .settings :global(.settings-card .settings-fields) {
    padding: var(--card-pad-inline);
  }
  h3 {
    margin: 0;
    font-size: var(--type-heading-size);
    line-height: var(--type-heading-line);
    font-weight: var(--font-weight-semibold);
  }

  .block {
    display: grid;
    gap: var(--space-5);
    min-width: 0;
  }
  .block__head,
  .row {
    display: grid;
    gap: var(--control-gap);
    min-width: 0;
  }
  .rows,
  .fields {
    display: grid;
    gap: var(--section-gap);
    min-width: 0;
  }
  .fields--list {
    gap: var(--section-gap);
    margin-top: var(--field-gap);
  }

  /* A switch sits first, then its label and status. Other settings put the
     label on the left and the field on the right, wrapping when narrow. */
  /* A bare wrapper: the row keeps its place in the grid. */
  .setting-lock {
    display: contents;
  }
  .setting {
    display: grid;
    gap: var(--space-tight);
    min-width: 0;
    border-radius: var(--radius-sm);
  }
  .setting:focus-visible {
    outline: var(--focus-ring);
    outline-offset: 4px;
  }
  .setting--switch {
    grid-template-columns: auto 1fr;
    align-items: center;
    justify-content: start;
    gap: var(--control-gap);
  }
  /* The notice hangs under the switch it explains, as wide as its text. */
  .setting__notice {
    grid-column: 1 / -1;
    justify-self: start;
    max-width: 100%;
    min-width: 0;
  }
  .setting:not(.setting--switch) {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-tight) var(--section-gap);
  }
  /* The label takes the free width, so the field sits right; a wrapped field
     starts under its label. */
  .setting:not(.setting--switch) > .setting__label {
    flex: 1 1 12rem;
  }
  .setting:not(.setting--switch) > .setting__control {
    max-width: 100%;
  }
  .setting:not(.setting--switch) > .setting__hint {
    flex-basis: 100%;
  }
  .setting__label {
    color: var(--text-primary);
    font-size: var(--type-body-size);
    line-height: var(--type-body-line);
  }
  .setting--switch .setting__label {
    /* Centering the line box leaves the letters looking high beside the switch. */
    position: relative;
    top: 1px;
  }
  .setting--changed .setting__label::after {
    content: '';
    display: inline-block;
    width: 6px;
    height: 6px;
    margin-left: var(--space-4);
    border-radius: 50%;
    background: var(--accent-amber);
    vertical-align: middle;
  }
  .setting__control {
    display: flex;
    align-items: center;
    gap: var(--control-gap);
    min-width: 0;
  }
  .setting__hint {
    margin: 0;
    color: var(--text-muted);
    font-size: var(--type-small-size);
    line-height: var(--type-small-line);
  }

  .disclosures {
    display: grid;
    gap: var(--field-gap);
  }
  .disclosures :global(.disclosure[open]) {
    padding-bottom: var(--space-5);
  }
  /* A fold row is 28: Meta text, centered by its padding. */
  .disclosures :global(.disclosure.disclosure > .kit-disclosure__summary) {
    padding-block: calc((var(--control-h) - var(--type-meta-line)) / 2);
    color: var(--text-secondary);
    font-size: var(--type-meta-size);
    line-height: var(--type-meta-line);
  }
  .config {
    display: grid;
    gap: var(--field-gap);
    margin: var(--field-gap) 0 0;
  }
  /* Label | value rows on the one label column, like Details. */
  .config div {
    display: grid;
    grid-template-columns: var(--detail-label-width) minmax(0, 1fr);
    align-items: baseline;
    gap: var(--space-group);
  }
  .config dt {
    color: var(--text-secondary);
    font-size: var(--type-meta-size);
    line-height: var(--type-meta-line);
  }
  .config dd {
    margin: 0;
    font-size: var(--type-body-size);
    line-height: var(--type-body-line);
    overflow-wrap: anywhere;
    color: var(--text-primary);
  }
  .provider-list {
    display: grid;
    gap: var(--field-gap);
  }
  .fields-status {
    margin: 0;
    color: var(--text-muted);
    font-size: var(--type-meta-size);
    line-height: var(--type-meta-line);
  }
  .provider-add {
    display: flex;
    flex-wrap: wrap;
    gap: var(--control-gap);
  }
  .unsaved {
    margin-right: auto;
    color: var(--text-secondary);
    font-size: var(--type-meta-size);
    line-height: var(--type-meta-line);
  }
</style>
