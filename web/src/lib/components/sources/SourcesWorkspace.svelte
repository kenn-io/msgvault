<script lang="ts">
  import { reportError } from '../../telemetry/actions';
  import {
    listCardDAVConnections as generatedListCardDAVConnections,
    listSourceStatus as generatedListSourceStatus,
    triggerSync as generatedTriggerSync,
  } from '../../api/generated/api/api';
  import { Button, Chip, PageHeader, Table, TableHeaderCell } from '@kenn-io/kit-ui';
  import { onDestroy, onMount, untrack } from 'svelte';
  import type { APIClient } from '../../api/client';
  import type { CardDAVConnectionResponse, SourceStatus } from '../../api/generated/models';
  import { CardDAVController } from '../../carddav/controller.svelte';
  import { SvelteMap } from 'svelte/reactivity';
  import { contactCanSync, contactLabel, contactLastGood, contactRunState } from '../../sources/contacts';
  import { isOnDemandSourceType, needsReanchor, sourceDetails, sourceRunState, sourceTypeLabel, syncRunning, syncUnavailableLabel } from '../../sources/labels';
  import { formatDateTime } from '../../util/format';
  import InlineNotice from '../common/InlineNotice.svelte';
  import { operationStateChip } from '../../operations/labels';
  import AddSourceDialog from './AddSourceDialog.svelte';
  import type { CommandSourceKind } from '../../sources/add-source';
  import { mailFileImport } from '../../sources/mail-file-import.svelte';
  import { importSummary } from '../../sources/mail-file';
  import ContactPanel from './ContactPanel.svelte';
  import ReconnectGmailDialog from './ReconnectGmailDialog.svelte';
  import SourcePanel from './SourcePanel.svelte';

  type Source = SourceStatus;
  type RequestError = { message: string; details?: string; tone?: 'info' };
  const MIN_POLL_MS = 500;
  const MAX_POLL_MS = 8000;

  // Re-read idle scheduled sources to observe queued syncs.
  const IDLE_POLL_MS = 30_000;
  let {
    client,
    requestTimeoutMs = 20_000,
    maxAwaitingPolls = 6,
    maxLockHoldPolls = 8,
    onOpenOperations = () => undefined,
    onStatusChange = () => undefined,
    onOpenSettings = () => undefined,
  }: {
    client: APIClient;
    onOpenOperations?: () => void;
    onStatusChange?: () => void;
    requestTimeoutMs?: number;
    maxAwaitingPolls?: number;
    maxLockHoldPolls?: number;
    /** Opens a Settings category, such as `carddav` for the contacts account. */
    onOpenSettings?: (categoryID: string, connection?: string) => void;
  } = $props();

  let sources = $state<Source[]>([]);
  let connections = $state<CardDAVConnectionResponse[]>([]);
  const contactControllers = new SvelteMap<string, CardDAVController>();
  const contacts = $derived(connections.map(connection => ({
    ...connection,
    status: contactControllers.get(connection.connection)?.status ?? connection.status,
  })));
  let contactsLoading = $state(true);
  let contactsRequest: AbortController | undefined;
  let selected = $state<string>();
  let adding = $state(false);
  let reconnecting = $state<Source>();
  // The kind whose steps the dialog opens at; unset opens the choices.
  let addingKind = $state<CommandSourceKind>();
  let loading = $state(true);
  const initialLoading = $derived((loading || contactsLoading) && !sources.length && !contacts.length);
  const STALE_STATUS_MESSAGE = 'Automatic refresh paused. Source status may be stale.';
  let lockStatusStale = $state(false);
  let awaitingState = $state<'idle' | 'awaiting' | 'not_observed'>('idle');
  let statusError = $state<RequestError>();
  let contactsError = $state<RequestError>();
  let triggerError = $state<RequestError>();
  let triggerErrorSourceID = $state<number>();
  let triggerErrorRunID: number | undefined;
  let triggering = $state<string>();
  $effect(() => {
    if (triggerError && triggerError.tone !== 'info') return reportError(() => client, () => 'sync');
  });
  let controller: AbortController | undefined;
  let timer: ReturnType<typeof setTimeout> | undefined;
  let generation = 0;
  let pollDelay = MIN_POLL_MS;
  let progress = new Map<number, number>();
  let awaitingSourceID = $state<number>();
  let awaitingBaselineRunID: number | undefined;
  let awaitingAttempts = 0;
  let lockHoldPolls = 0;
  let hasLoadedStatus = false;
  let disposed = false;

  const selectedSource = $derived(
    selected?.startsWith('source:') ? sources.find((source) => `source:${source.id}` === selected) : undefined,
  );
  const selectedContact = $derived(
    selected?.startsWith('contacts:')
      ? contacts.find((connection) => `contacts:${connection.connection}` === selected)
      : undefined,
  );

  onMount(() => {
    const visibilityChanged = (): void => {
      if (document.hidden) {
        stopPolling();
        loading = false;
        contactsRequest?.abort();
        contactsLoading = false;
      } else {
        pollDelay = MIN_POLL_MS;
        refresh();
      }
    };
    document.addEventListener('visibilitychange', visibilityChanged);
    refresh();
    return () => document.removeEventListener('visibilitychange', visibilityChanged);
  });
  // A mail-file import can add a source and messages whether it finishes, fails, or is stopped.
  let importsSeen = mailFileImport.ended;
  $effect(() => {
    if (mailFileImport.ended === importsSeen) return;
    importsSeen = mailFileImport.ended;
    untrack(refresh);
  });
  const importDetails = $derived([mailFileImport.output.trimEnd(), mailFileImport.details.trim()].filter(Boolean).join('\n\n'));
  onDestroy(() => {
    disposed = true;
    stopPolling();
    contactsRequest?.abort();
    for (const controller of contactControllers.values()) controller.destroy();
  });

  async function loadContacts(): Promise<void> {
    if (disposed || document.hidden) {
      contactsLoading = false;
      return;
    }
    if (!connections.length) contactsLoading = true;
    contactsRequest?.abort();
    const request = contactsRequest = new AbortController();
    const statusRevisions = new Map(Array.from(contactControllers.values(), controller => [controller, controller.statusRevision]));
    const signal = AbortSignal.any([request.signal, AbortSignal.timeout(requestTimeoutMs)]);
    try {
      const { data, error: responseError } = await generatedListCardDAVConnections({ ...client, signal });
      if (signal.aborted || disposed) return;
      if (!data) throw new Error(messageFor(responseError, "Can't load contacts."));
      connections = data.connections.filter((connection) => !connection.orphaned);
      const names = new Set(connections.map(connection => connection.connection));
      for (const [name, controller] of contactControllers) {
        if (!names.has(name)) {
          controller.destroy();
          contactControllers.delete(name);
        }
      }
      for (const connection of connections) {
        let controller = contactControllers.get(connection.connection);
        if (!controller) {
          controller = new CardDAVController(client, document, connection.connection);
          contactControllers.set(connection.connection, controller);
          statusRevisions.set(controller, controller.statusRevision);
        }
        void controller.refreshFromConnection(connection.status, statusRevisions.get(controller));
      }
      contactsError = undefined;
    } catch (cause) {
      if (!request.signal.aborted && !disposed) contactsError = signal.aborted && signal.reason?.name === 'TimeoutError'
        ? { message: 'Loading contact accounts timed out; retry in a moment.' }
        : { message: "Couldn't load your contact accounts.", details: cause instanceof Error && cause.message ? cause.message : "Can't load contacts." };
    } finally {
      if (contactsRequest === request) {
        contactsRequest = undefined;
        contactsLoading = false;
        if (!loading && !sources.length && !contacts.length && !statusError && !contactsError && !addingKind) adding = false;
      }
    }
  }
  function stopPolling(clearAwaiting = true): void {
    generation += 1;
    controller?.abort();
    controller = undefined;
    if (timer !== undefined) clearTimeout(timer);
    timer = undefined;
    if (clearAwaiting) {
      awaitingSourceID = undefined;
      awaitingBaselineRunID = undefined;
      awaitingAttempts = 0;
      awaitingState = 'idle';
    }
  }
  // A completed run can disappear from active_sync while the scheduler still
  // holds the sync lock (e.g. cache rebuild after the run): the source then
  // reports sync_unavailable_reason 'sync_already_running' with no active
  // sync. Polling must continue through that window or "Sync now" would stay
  // unavailable until a remount.
  function schedulerHoldsSyncLock(source: Source): boolean {
    return source.sync_unavailable_reason === 'sync_already_running';
  }
  function isOnDemandSource(source: Source): boolean {
    return isOnDemandSourceType(source.source_type);
  }
  // Later status failures may retry in the background. A failed first load
  // waits for the user's Retry action so its error stays visible.
  function schedulePoll(delay: number, allowIdle = false, lockHold = false): void {
    if (disposed || document.hidden) return;
    if (
      !allowIdle &&
      !sources.some((source) => syncRunning(source) || source.scheduler_queued || (schedulerHoldsSyncLock(source) && lockHoldPolls < maxLockHoldPolls)) &&
      awaitingSourceID === undefined
    )
      return;
    if (timer !== undefined) clearTimeout(timer);
    timer = setTimeout(() => {
      timer = undefined;
      if (lockHold) lockHoldPolls += 1;
      void load();
    }, delay);
  }
  async function load(): Promise<void> {
    if (disposed) return;
    if (document.hidden) {
      loading = false;
      return;
    }
    if (!sources.length) loading = true;
    const requestGeneration = ++generation;
    controller?.abort();
    const requestController = (controller = new AbortController());
    const signal = AbortSignal.any([requestController.signal, AbortSignal.timeout(requestTimeoutMs)]);
    try {
      const { data, error: responseError, response } = await generatedListSourceStatus(undefined, { ...client, signal });
      if (requestGeneration !== generation || disposed) return;
      if (!data) throw new Error(messageFor(responseError, 'Unable to load source status.'));
      const next = (data.sources ?? []).filter(source => !source.retired);
      sources = next;
      // The upgrade notice lasts as long as the upgrade. A newer run supersedes a start error.
      if (triggerError?.tone === 'info') {
        if (response.headers.get('X-Msgvault-Archive-Upgrade') !== 'pending') triggerError = undefined;
      } else if (triggerError && next.some(source => source.id === triggerErrorSourceID && source.latest_sync?.id !== triggerErrorRunID)) {
        triggerError = undefined;
      }
      if (next.length) loading = false;
      let nextDelay: number | undefined;
      let lockHoldPoll = false;
      let advanced = false;
      const nextProgress = new Map<number, number>();
      for (const source of next) {
        if (!source.active_sync) continue;
        const processed = source.active_sync.messages_processed;
        nextProgress.set(source.id, processed);
        if (processed > (progress.get(source.id) ?? -1)) advanced = true;
      }
      progress = nextProgress;
      const awaitedSource =
        awaitingSourceID === undefined ? undefined : next.find((source) => source.id === awaitingSourceID);
      const acceptedRunObserved =
        Boolean(awaitedSource?.active_sync) ||
        (awaitedSource?.latest_sync != null && awaitedSource.latest_sync.id !== awaitingBaselineRunID);
      if (acceptedRunObserved) {
        awaitingSourceID = undefined;
        awaitingBaselineRunID = undefined;
        awaitingAttempts = 0;
        awaitingState = 'idle';
        pollDelay = MIN_POLL_MS;
      } else if (awaitingSourceID !== undefined) {
        awaitingAttempts += 1;
        if (awaitingAttempts >= maxAwaitingPolls) {
          awaitingSourceID = undefined;
          awaitingState = 'not_observed';
        } else {
          awaitingState = 'awaiting';
          nextDelay = pollDelay;
          pollDelay = Math.min(MAX_POLL_MS, pollDelay * 2);
        }
      }
      const hasActiveSync = next.some(syncRunning);
      const hasLockHold = next.some(schedulerHoldsSyncLock);
      if (hasActiveSync || next.some((source) => source.scheduler_queued)) {
        lockHoldPolls = 0;
        lockStatusStale = false;
        pollDelay = advanced ? MIN_POLL_MS : Math.min(MAX_POLL_MS, pollDelay * 2);
        nextDelay = pollDelay;
      } else if (hasLockHold && lockHoldPolls < maxLockHoldPolls) {
        lockStatusStale = false;
        pollDelay = Math.min(MAX_POLL_MS, pollDelay * 2);
        nextDelay = pollDelay;
        lockHoldPoll = true;
      } else if (hasLockHold) {
        lockStatusStale = true;
      } else {
        lockHoldPolls = 0;
        lockStatusStale = false;
      }
      statusError = undefined;
      hasLoadedStatus = true;
      if (nextDelay !== undefined) {
        schedulePoll(nextDelay, false, lockHoldPoll);
      } else if (!lockStatusStale && next.some((source) => source.scheduled)) {
        schedulePoll(IDLE_POLL_MS, true);
      }
    } catch (cause) {
      if (requestGeneration !== generation || disposed || requestController.signal.aborted) return;
      statusError = signal.aborted && signal.reason?.name === 'TimeoutError'
        ? { message: 'Loading source status timed out; the server may be busy, so retry in a moment.' }
        : { message: "Couldn't load your sources.", details: cause instanceof Error ? cause.message : 'Unable to load source status.' };
      if (!hasLoadedStatus) return;
      if (lockHoldPolls >= maxLockHoldPolls && sources.some(schedulerHoldsSyncLock) &&
        !sources.some((source) => syncRunning(source) || source.scheduler_queued) && awaitingSourceID === undefined) {
        lockStatusStale = true;
        return;
      }
      if (awaitingSourceID !== undefined) {
        awaitingAttempts += 1;
        if (awaitingAttempts >= maxAwaitingPolls) {
          awaitingSourceID = undefined;
          awaitingState = 'not_observed';
        } else {
          awaitingState = 'awaiting';
          const nextDelay = pollDelay;
          pollDelay = Math.min(MAX_POLL_MS, pollDelay * 2);
          schedulePoll(nextDelay, true);
        }
      } else {
        const nextDelay = pollDelay;
        pollDelay = Math.min(MAX_POLL_MS, pollDelay * 2);
        schedulePoll(nextDelay, true, sources.some(schedulerHoldsSyncLock) &&
          !sources.some((source) => syncRunning(source) || source.scheduler_queued));
      }
    } finally {
      if (requestGeneration === generation) {
        controller = undefined;
        loading = false;
        if (!contactsLoading && !sources.length && !contacts.length && !statusError && !contactsError && !addingKind) adding = false;
      }
    }
  }
  async function syncNow(source: Source): Promise<void> {
    if (!source.can_sync || triggering) return;
    triggering = source.identifier;
    triggerError = undefined;
    triggerErrorSourceID = source.id;
    triggerErrorRunID = source.latest_sync?.id;
    const signal = AbortSignal.timeout(requestTimeoutMs);
    try {
      const {
        data,
        error: responseError,
        response,
      } = await generatedTriggerSync({ account: source.identifier }, { source_type: source.source_type }, {
        ...client,
        signal,
      });
      if (response.status !== 202 || !data) {
        // Text shared with writeOperationGateBusyWithUpgradeFailed in internal/api/operation_gate.go.
        if (messageFor(responseError, '').startsWith('archive upgrade has been running for ')) {
          triggerError = { message: "Couldn't start the sync because msgvault was upgrading your archive. Try again in a few minutes.", tone: 'info' };
          return;
        }
        throw new Error(messageFor(responseError, `Unable to start sync for ${source.identifier}.`));
      }
      stopPolling();
      pollDelay = MIN_POLL_MS;
      awaitingSourceID = source.id;
      awaitingBaselineRunID = source.latest_sync?.id;
      awaitingAttempts = 0;
      awaitingState = 'awaiting';
      await load();
    } catch (cause) {
      if (disposed) return;
      triggerError = signal.aborted
        ? { message: 'Starting sync timed out. Check source status before trying again.' }
        : { message: "Couldn't start the sync.", details: cause instanceof Error ? cause.message : `Unable to start sync for ${source.identifier}.` };
      schedulePoll(MIN_POLL_MS);
    } finally {
      triggering = undefined;
      onStatusChange();
    }
  }
  // A new sign-in is only useful once mail flows again, so the sync starts by itself.
  function reconnected(source: Source): void {
    reconnecting = undefined;
    const current = sources.find(({ id }) => id === source.id) ?? source;
    if (current.can_sync && !triggering) void syncNow(current);
    else refresh();
  }
  async function syncContacts(connection: CardDAVConnectionResponse): Promise<void> {
    await contactControllers.get(connection.connection)?.sync();
    if (!disposed) onStatusChange();
  }
  function staleLastResult(source: Source): boolean {
    const resultAt = source.latest_sync?.completed_at ?? source.latest_sync?.started_at;
    if (!resultAt) return false;
    const timestamp = Date.parse(resultAt);
    return Number.isFinite(timestamp) && Date.now() - timestamp > 24 * 60 * 60 * 1000;
  }
  function label(source: Source): string {
    return source.display_name || source.identifier;
  }
  function messageFor(value: unknown, fallback: string): string {
    return typeof value === 'object' && value !== null && 'message' in value && typeof value.message === 'string'
      ? value.message
      : fallback;
  }
  export function openAddSource(kind: CommandSourceKind | undefined = undefined): void {
    addingKind = kind;
    adding = true;
  }
  export function refresh(): void {
    stopPolling(false);
    lockHoldPolls = 0;
    lockStatusStale = false;
    statusError = undefined;
    pollDelay = MIN_POLL_MS;
    void load();
    void loadContacts();
  }
  function toggle(key: string): void {
    const next = selected === key ? undefined : key;
    selected = next;
  }
  // A timeout has no details: the sync may have started, so it keeps "Sync now".
  function syncFailed(source: Source): boolean {
    return Boolean(triggerError?.details) && triggerErrorSourceID === source.id;
  }
  function syncing(source: Source): boolean {
    return (
      triggering === source.identifier ||
      awaitingSourceID === source.id ||
      syncRunning(source)
    );
  }
</script>

{#snippet lastGood(value: string | null | undefined)}
  {#if value}
    <time datetime={value} title={formatDateTime(value, 'long')}>{formatDateTime(value)}</time>
  {:else}
    <span class="muted">Never</span>
  {/if}
{/snippet}

{#snippet syncErrorNotice()}
  {#if triggerError}<InlineNotice {...triggerError} actionLabel="Refresh" onaction={refresh} />{/if}
{/snippet}

{#snippet statusErrorNotice()}
  {#if statusError}<InlineNotice {...statusError} actionLabel="Retry" onaction={refresh} />{/if}
{/snippet}

<main class="sources" aria-label="Sources">
  <PageHeader title="Sources">
    {#snippet actions()}
      <Button size="sm" label="Sync history" onclick={onOpenOperations} />
      {#if statusError || contactsError || sources.length > 0 || contacts.length > 0}
        <Button size="sm" tone="info" surface="solid" label="Add source…" onclick={() => openAddSource()} />
      {/if}
    {/snippet}
  </PageHeader>
  {#if statusError}{@render statusErrorNotice()}{/if}
  {#if contactsError}<InlineNotice {...contactsError} actionLabel="Retry" onaction={refresh} />{/if}
  {#if lockStatusStale}<div class="notice" role="status"><span>{STALE_STATUS_MESSAGE}</span><Button size="sm" label="Refresh" onclick={refresh} /></div>{/if}
  {#if awaitingState === 'awaiting'}<p role="status">Awaiting accepted sync run…</p>{:else if awaitingState === 'not_observed'}<div class="notice" role="status"><span>The sync was requested, but it hasn't started yet.</span><Button size="sm" label="Refresh" onclick={refresh} /></div>{/if}
  {#if triggerError}{@render syncErrorNotice()}{/if}
  {#if mailFileImport.state === 'running' && mailFileImport.error}<InlineNotice message={`Couldn't stop importing ${mailFileImport.fileName}. It's still running.`} details={mailFileImport.error} actionLabel="Try again" onaction={() => void mailFileImport.cancel(client)} />
  {:else if mailFileImport.state === 'running'}<InlineNotice tone="info" message={`Importing ${mailFileImport.fileName}… a large file can take a while`} actionLabel="Cancel" onaction={() => void mailFileImport.cancel(client)} />
  {:else if mailFileImport.state === 'stopping'}<InlineNotice tone="info" message={`Stopping ${mailFileImport.fileName}…`} actions={[{ label: 'Cancel', onclick: () => {}, disabled: true }]} />
  {:else if mailFileImport.state === 'done'}<InlineNotice tone="info" message={importSummary(mailFileImport.output)!} details={importDetails} actionLabel="Dismiss" onaction={() => mailFileImport.dismiss()} />
  {:else if mailFileImport.state === 'failed' && /^import completed with (\d+ )?errors?/.test(mailFileImport.error)}<InlineNotice message={importSummary(mailFileImport.output)!} details={importDetails} actionLabel="Dismiss" onaction={() => mailFileImport.dismiss()} />
  {:else if mailFileImport.state === 'failed'}<InlineNotice message={mailFileImport.error} details={mailFileImport.details} actionLabel="Dismiss" onaction={() => mailFileImport.dismiss()}>{#if mailFileImport.output.trim()}<pre class="import-output">{mailFileImport.output.trimEnd()}</pre>{/if}</InlineNotice>
  {:else if mailFileImport.state === 'stopped'}<InlineNotice tone="info" message={`Stopped importing ${mailFileImport.fileName}. Import it again to resume.`} details={importDetails} actionLabel="Dismiss" onaction={() => mailFileImport.dismiss()} />{/if}
  {#if initialLoading}<p class="muted" role="status">Loading…</p>
  {:else if sources.length === 0 && contacts.length === 0}
    {#if !loading && !contactsLoading && !statusError && !contactsError}<AddSourceDialog {client} inline onchoose={openAddSource} {onOpenSettings} />{/if}
  {:else}
    <Table aria-label="Sources" zebra={false} class="source-table" unsorted>
      {#snippet header()}
        <TableHeaderCell label="Source" />
        <TableHeaderCell label="Status" />
        <TableHeaderCell label="Last good sync" />
        <TableHeaderCell label="Sync now" />
      {/snippet}
      {#each sources as source (source.id)}
        {@const key = `source:${source.id}`}
        {@const state = sourceRunState(source)}
        {@const chip = operationStateChip(state ?? 'Never synced')}
        <tr class:selected={selected === key} aria-selected={selected === key} onclick={() => toggle(key)}>
          <td>
            <div class="name">
              <button
                type="button"
                class="name__button"
                aria-label={`Details for ${label(source)}`}
                onclick={(event) => {
                  event.stopPropagation();
                  toggle(key);
                }}>{label(source)}</button
              >
              {#each sourceDetails(label(source), sourceTypeLabel(source.source_type)) as detail (detail)}<span class="muted">{detail}</span>{/each}
            </div>
          </td>
          <td><div class="name"><Chip size="sm" tone={chip.tone} dot uppercase={false}>{chip.label}</Chip>{#if (source.source_type === 'mbox' || source.source_type === 'pst') && state === 'cancelled'}<span class="muted resume">To resume, import the cancelled file again with {source.identifier}.</span>{/if}{#if source.active_sync}<span class="muted">{source.active_sync.messages_processed.toLocaleString()} processed</span><span class="muted">{source.active_sync.messages_added.toLocaleString()} added · {source.active_sync.errors_count.toLocaleString()} errors</span>{:else if staleLastResult(source)}<span class="muted">This result may be out of date.</span>{/if}
            {#if source.scheduler_queued_at && !source.active_sync}
              <span class="muted">Queued since <time datetime={source.scheduler_queued_at} title={formatDateTime(source.scheduler_queued_at, 'long')}>{formatDateTime(source.scheduler_queued_at)}</time></span>
            {/if}
            {#if source.scheduled && source.next_sync_at}
              <span class="muted">Next sync <time datetime={source.next_sync_at} title={formatDateTime(source.next_sync_at, 'long')}>{formatDateTime(source.next_sync_at)}</time></span>
            {/if}
          </div></td>
          <td class="when">{@render lastGood(source.last_successful_sync?.completed_at)}</td>
          <td class="action">
            {#if source.needs_sign_in && !syncing(source)}
              <Button
                size="sm"
                tone="info"
                surface="soft"
                label="Reconnect"
                ariaLabel={`Reconnect ${label(source)}`}
                onclick={(event) => {
                  event.stopPropagation();
                  reconnecting = source;
                }}
              />
            {:else if !needsReanchor(source) && (source.can_sync || syncing(source))}
              <Button
                size="sm"
                tone="info"
                surface="soft"
                label={source.scheduler_queued && !syncRunning(source) ? 'Sync queued' : syncRunning(source) ? 'Syncing…' : syncing(source) ? 'Starting…' : syncFailed(source) ? 'Retry' : 'Sync now'}
                ariaLabel={`${syncFailed(source) ? 'Retry sync' : 'Sync now'} ${label(source)}`}
                disabled={Boolean(triggering) || syncing(source)}
                onclick={(event) => {
                  event.stopPropagation();
                  void syncNow(source);
                }}
              />
            {:else}
              <span class="muted" title={isOnDemandSource(source) ? undefined : source.sync_unavailable_reason}>{needsReanchor(source) ? syncUnavailableLabel(source.sync_unavailable_reason) : source.scheduler_queued && !syncRunning(source) ? 'Sync queued' : isOnDemandSource(source) ? 'On demand' : syncUnavailableLabel(source.sync_unavailable_reason)}</span>
            {/if}
          </td>
        </tr>
      {/each}
      {#if contacts.length > 0}
        <tr class="group"><th scope="rowgroup" colspan="4">Contacts</th></tr>
        {#each contacts as connection (connection.connection)}
          {@const key = `contacts:${connection.connection}`}
          {@const controller = contactControllers.get(connection.connection)!}
          {@const state = contactRunState(connection.status)}
          {@const chip = operationStateChip(state ?? 'Never synced')}
          {@const syncFailed = Boolean(controller.syncError) && !controller.syncUnknown}
          <tr class:selected={selected === key} aria-selected={selected === key} onclick={() => toggle(key)}>
            <td>
              <div class="name">
                <button
                  type="button"
                  class="name__button"
                  aria-label={`Details for ${contactLabel(connection)}`}
                  onclick={(event) => {
                    event.stopPropagation();
                    toggle(key);
                  }}>{contactLabel(connection)}</button
                >
              </div>
            </td>
            <td><div class="name"><Chip size="sm" tone={chip.tone} dot uppercase={false}>{chip.label}</Chip>
              {#if controller.statusError}<span class="muted" role="alert">{controller.statusError}</span><Button size="sm" label="Retry" onclick={() => void controller.retryStatus()} />{/if}
              {#if controller.syncUnknown}<span class="muted" role="alert">Sync state unknown.</span><Button size="sm" label="Retry sync state" disabled={controller.syncPending} onclick={() => void controller.retrySyncState()} />{/if}
              {#if controller.syncError}<span class="muted" role="alert">{controller.syncError}</span>{/if}
            </div></td>
            <td class="when">{@render lastGood(contactLastGood(connection.status))}</td>
            <td class="action">
              {#if contactCanSync(connection.status) || controller.syncPending}
                <Button
                  size="sm"
                  tone="info"
                  surface="soft"
                  label={controller.syncPending ? 'Syncing…' : syncFailed ? 'Retry' : 'Sync now'}
                  ariaLabel={`${syncFailed ? 'Retry sync' : 'Sync now'} ${contactLabel(connection)}`}
                  disabled={!controller.canSync}
                  onclick={(event) => {
                    event.stopPropagation();
                    void syncContacts(connection);
                  }}
                />
              {:else}
                <span class="muted">{connection.status.active ? 'Sync in progress' : connection.status.available ? 'Account needs attention' : 'Contacts unavailable'}</span>
              {/if}
            </td>
          </tr>
        {/each}
      {/if}
    </Table>
  {/if}
</main>

{#if selectedSource}
  {#key selectedSource.id}
    <SourcePanel
      {client}
      source={selectedSource}
      syncing={syncing(selectedSource)}
      starting={Boolean(triggering)}
      syncLabel={syncFailed(selectedSource) ? 'Retry sync' : 'Sync now'}
      onSync={() => void syncNow(selectedSource)}
      onReconnect={() => (reconnecting = selectedSource)}
      onRestart={refresh}
      onclose={() => (selected = undefined)}
      onOpenSettings={() => onOpenSettings('sources')}
    >
      {#snippet notice()}
        {#if triggerErrorSourceID === selectedSource.id && triggerError}
          {@render syncErrorNotice()}
        {:else if statusError}
          {@render statusErrorNotice()}
        {:else if lockStatusStale}
          <div class="notice" role="status"><span>{STALE_STATUS_MESSAGE}</span><Button size="sm" label="Refresh" onclick={refresh} /></div>
        {/if}
      {/snippet}
    </SourcePanel>
  {/key}
{:else if selectedContact}
  <ContactPanel
    connection={selectedContact}
    controller={contactControllers.get(selectedContact.connection)!}
    onSync={() => void syncContacts(selectedContact)}
    onclose={() => (selected = undefined)}
    onOpenSettings={() => onOpenSettings('carddav', selectedContact.connection)}
  />
{/if}

{#if adding && (addingKind !== undefined || sources.length > 0 || contacts.length > 0 || statusError || contactsError)}
  <AddSourceDialog {client} onback={sources.length === 0 && contacts.length === 0 ? () => (adding = false) : undefined} bind:kind={addingKind} onclose={() => (adding = false)} ondone={() => { adding = false; refresh(); }} onpartial={() => { refresh(); onStatusChange(); }} onadded={(sourceID) => { onStatusChange(); awaitingSourceID = sourceID; awaitingBaselineRunID = sources.find(source => source.id === sourceID)?.latest_sync?.id; awaitingAttempts = 0; awaitingState = 'awaiting'; refresh(); }} {onOpenSettings} />
{/if}

{#if reconnecting}
  {@const source = reconnecting}
  <ReconnectGmailDialog {client} {source} onclose={() => (reconnecting = undefined)} ondone={() => reconnected(source)} />
{/if}

<style>
  .sources > :global(.kit-page-header) {
    --page-header-parent-gap: var(--section-gap);
  }

  .sources {
    display: flex;
    min-height: 0;
    flex: 1;
    flex-direction: column;
    gap: var(--section-gap);
    padding: var(--space-5) var(--page-gutter) var(--space-4);
  }
  /* The importer pads its summary into columns, so it keeps a fixed-width font. */
  .import-output {
    max-height: 16rem;
    margin: 0;
    overflow: auto;
    font-family: var(--font-mono);
    font-size: var(--type-small-size);
    line-height: var(--type-small-line);
    white-space: pre-wrap;
    overflow-wrap: anywhere;
  }
  .muted {
    color: var(--text-muted);
    font-size: var(--font-size-sm);
  }
  :global(.kit-table-wrapper.source-table) {
    min-height: 0;
    flex: 0 1 auto;
    border: 1px solid var(--border-muted);
    border-radius: var(--radius-md);
  }
  :global(.source-table .kit-table) {
    background: var(--bg-surface);
  }
  :global(.source-table tbody td) {
    padding-inline: var(--pane-pad-x);
    vertical-align: middle;
  }
  :global(.source-table thead th) {
    padding-inline: var(--pane-pad-x);
  }
  :global(.source-table tbody tr:not(.group)) {
    cursor: pointer;
  }
  tr.selected {
    background: var(--bg-surface-hover);
  }
  .group th {
    padding: var(--pane-pad-y) var(--pane-pad-x);
    border-bottom: 1px solid var(--border-muted);
    background: var(--bg-inset);
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    font-weight: var(--font-weight-semibold);
    text-align: left;
  }
  .name {
    display: grid;
    min-width: 0;
    gap: var(--label-gap);
  }
  .name :global(.kit-chip) {
    justify-self: start;
  }
  .name__button {
    justify-self: start;
    padding: 0;
    border: 0;
    background: none;
    color: var(--text-primary);
    font: inherit;
    font-size: var(--font-size-md);
    font-weight: var(--font-weight-medium);
    cursor: pointer;
    text-align: left;
  }
  .name__button:focus-visible {
    outline: var(--focus-ring);
    outline-offset: 2px;
  }
  .resume {
    min-width: 24ch;
    text-wrap: balance;
  }
  .when {
    white-space: nowrap;
  }
  .action {
    text-align: right;
    white-space: nowrap;
  }
  .notice {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--control-gap);
    padding: var(--pane-pad-y) var(--pane-pad-x);
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-subtle);
  }
</style>
