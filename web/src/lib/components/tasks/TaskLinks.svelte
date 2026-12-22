<script module lang="ts">
  import { Setting } from '@kenn-io/kit-ui';

  const setupHidden = new Setting('msgvault.tasks.setup-notice-hidden', false, {
    parse: (text) => text === 'true' ? true : text === 'false' ? false : undefined
  });
</script>

<script lang="ts">
  import { getContext } from 'svelte';
  import { conversationTaskStatusKey, type ConversationTaskStatus } from './task-status';
  import { createBrowserRequestID } from '../../api/request-id';
  import {
    createOrLinkMessageTask as generatedCreateOrLinkMessageTask,
    getTaskIntegrationStatus as generatedGetTaskIntegrationStatus,
    listMessageTasks as generatedListMessageTasks,
    searchIntegrationTasks as generatedSearchIntegrationTasks,
    unlinkMessageTask as generatedUnlinkMessageTask,
  } from '../../api/generated/api/api';
  import { Button } from '@kenn-io/kit-ui';
  import type { APIClient } from '../../api/client';
  import type {
    TaskLinkLookupResponse as GeneratedTaskLinkLookupResponse,
    TaskLinkOutboundMetadata as GeneratedTaskLinkOutboundMetadata,
    TaskSummary as GeneratedTaskSummary,
  } from '../../api/generated/models';
  import TaskIssuePicker from '../common/TaskIssuePicker.svelte';
  import CreateTaskDialog from './CreateTaskDialog.svelte';
  import TaskMetadataDisclosure from './TaskMetadataDisclosure.svelte';
  import DetailRow from '../people/DetailRow.svelte';
  import { kataReadiness } from '../../kata/kata-ready.svelte';
  import InlineNotice from '../common/InlineNotice.svelte';
  type Lookup = GeneratedTaskLinkLookupResponse;
  type OutboundMetadata = GeneratedTaskLinkOutboundMetadata;
  type Task = GeneratedTaskSummary;
  let {
    client,
    mode = 'list',
    showSetup = true,
    refresh = 0,
    action = $bindable('create'),
    actionReady = $bindable(false),
    present = $bindable(false),
    integrationState: reportedState = $bindable('loading'),
    busy = $bindable(false),
    oncomplete = undefined,
    oncancel = undefined,
    messageId,
    allDayDate,
    title,
    onsettings = () => undefined,
  }: {
    client: APIClient;
    mode?: 'list' | 'add';
    showSetup?: boolean;
    refresh?: number;
    action?: string;
    actionReady?: boolean;
    present?: boolean;
    integrationState?: string;
    busy?: boolean;
    oncomplete?: () => void;
    oncancel?: () => void;
    messageId: number;
    allDayDate?: string;
    title: string;
    onsettings?: () => void;
  } = $props();
  const kata = kataReadiness();
  function hideSetup(): void {
    setupHidden.set(true);
  }
  const conversationStatus = getContext<ConversationTaskStatus | undefined>(conversationTaskStatusKey);
  let loading = $state(true);
  let localStatus = $state<{ state: string; project?: string; message?: string }>({ state: 'loading' });
  const status = $derived(conversationStatus?.latest ?? localStatus);
  const integrationState = $derived(status.state);
  const integrationMessage = $derived(status.message ?? 'Task integration status is unavailable.');
  const project = $derived(status.project ?? '');
  let indexState = $state('loading');
  let reason = $state('');
  let lastScan = $state('');
  let tasks = $state<Task[]>([]);
  let selected = $state('');
  let mutating = $state(false);
  let error = $state('');
  let outboundMetadata = $state<OutboundMetadata | null>(null);
  let creationInitialized = $state(false);
  let generation = 0;
  let activeController: AbortController | null = null;
  let loadedMessageID: number | undefined;
  let existingLinkRetry:
    | {
        taskID: string;
        requestID: string;
        addedAt: string;
      }
    | undefined;
  $effect(() => {
    const selectedMessageID = messageId;
    const selectedClient = client;
    void refresh;
    void selectedClient;
    void loadFor(selectedMessageID);
    return () => activeController?.abort();
  });
  function resetForSelection(): void {
    loading = true;
    localStatus = { state: 'loading' };
    indexState = 'loading';
    reason = '';
    lastScan = '';
    tasks = [];
    selected = '';
    mutating = false;
    error = '';
    outboundMetadata = null;
    creationInitialized = false;
    existingLinkRetry = undefined;
  }
  async function loadFor(selectedMessageID: number): Promise<void> {
    const currentGeneration = ++generation;
    activeController?.abort();
    const controller = new AbortController();
    activeController = controller;
    if (loadedMessageID !== selectedMessageID) resetForSelection();
    else { loading = true; mutating = false; error = ''; }
    loadedMessageID = selectedMessageID;
    try {
      // The reverse-index response is independently authoritative and may
      // contain a safe last-good snapshot even when the live integration is
      // down, so both reads start together.
      const [statusResult, tasksResult] = await Promise.allSettled([
        conversationStatus?.load() ?? generatedGetTaskIntegrationStatus({
          ...client,
          signal: controller.signal,
        }),
        generatedListMessageTasks(
          { id: selectedMessageID },
          {
            ...client,
            signal: controller.signal,
          },
        ),
      ]);
      if (currentGeneration !== generation || controller.signal.aborted) return;
      if (statusResult.status === 'rejected') throw statusResult.reason;
      const status = statusResult.value;
      localStatus = status.data ?? { state: 'unavailable' };
      if (tasksResult.status === 'rejected') throw tasksResult.reason;
      const { data, error: responseError } = tasksResult.value;
      if (!data) throw new Error(messageFor(responseError, 'Unable to load linked tasks.'));
      apply(data);
    } catch (cause) {
      if (currentGeneration !== generation || controller.signal.aborted) return;
      indexState = 'unavailable';
      error = cause instanceof Error ? cause.message : 'Task integration is unavailable.';
    } finally {
      if (currentGeneration === generation) loading = false;
    }
  }
  function apply(data: Lookup): void {
    indexState = data.state;
    reason = data.reason ?? '';
    lastScan = data.last_scan ?? '';
    tasks = data.tasks ?? [];
    outboundMetadata = data.outbound_metadata;
  }
  async function loadTasks(query: string, signal: AbortSignal) {
    const { data, error } = await generatedSearchIntegrationTasks(query ? { q: query } : {}, { ...client, signal });
    if (!data) throw new Error(messageFor(error, 'Unable to search tasks.'));
    return { items: (data.tasks ?? []).map(task => ({ id: task.id, label: task.title, detail: task.id })), truncated: data.truncated };
  }
  async function linkExisting(taskID: string): Promise<void> {
    if (!taskID || mutating || !mutationReady) return;
    const selectedMessageID = messageId;
    const currentGeneration = generation;
    const retry =
      existingLinkRetry?.taskID === taskID
        ? existingLinkRetry
        : { taskID, requestID: createBrowserRequestID(), addedAt: new Date().toISOString() };
    existingLinkRetry = retry;
    mutating = true;
    busy = true;
    error = '';
    try {
      const { data, error: responseError } = await generatedCreateOrLinkMessageTask(
        { id: selectedMessageID },
        { task_id: taskID, added_at: retry.addedAt },
        {
          ...client,
          signal: activeController?.signal,
          headers: { 'X-Request-Id': retry.requestID },
        },
      );
      if (currentGeneration !== generation) return;
      if (!data) throw new Error(messageFor(responseError, 'Unable to link task.'));
      existingLinkRetry = undefined;
      selected = '';
      oncomplete?.();
    } catch (cause) {
      if (currentGeneration !== generation || activeController?.signal.aborted) return;
      error = cause instanceof Error ? cause.message : 'Unable to link task.';
    } finally {
      if (currentGeneration === generation) {
        mutating = false;
        busy = false;
      }
    }
  }
  async function unlink(taskID: string): Promise<void> {
    if (!taskID || mutating || !mutationReady) return;
    const selectedMessageID = messageId;
    const currentGeneration = generation;
    mutating = true;
    error = '';
    try {
      const { data, error: responseError } = await generatedUnlinkMessageTask(
        { id: selectedMessageID, taskId: taskID },
        {
          ...client,
          signal: activeController?.signal,
        },
      );
      if (currentGeneration !== generation) return;
      if (!data) throw new Error(messageFor(responseError, 'Unable to unlink task.'));
      await loadFor(selectedMessageID);
    } catch (cause) {
      if (currentGeneration !== generation || activeController?.signal.aborted) return;
      error = cause instanceof Error ? cause.message : 'Unable to unlink task.';
    } finally {
      if (currentGeneration === generation) mutating = false;
    }
  }
  function messageFor(value: unknown, fallback: string): string {
    return typeof value === 'object' && value !== null && 'message' in value && typeof value.message === 'string'
      ? value.message
      : fallback;
  }
  // Mutations go through the live task service, so a partial reverse index
  // only limits lookup completeness — it does not block create/link/unlink.
  const mutationReady = $derived(integrationState === 'ready' && (indexState === 'ready' || indexState === 'partial'));
  $effect(() => {
    if (mode === 'add' && mutationReady && outboundMetadata) creationInitialized = true;
  });
  const degraded = $derived(!mutationReady);
  const partialIndex = $derived(mutationReady && indexState === 'partial');
  const sessionOnlyIndex = $derived(mutationReady && reason === 'cache_persistence_unsupported');
  // The reader drops the disabled-integration setup notice when asked to, or unless Kata is known to be off; failures and the Add to task dialog keep theirs.
  const stateNoticeVisible = $derived(degraded && (showSetup || integrationState === 'ready') && !(mode === 'list' && integrationState === 'disabled' && (setupHidden.value || (kata && !kata.absent))));
  const rowsVisible = $derived(mode === 'list' && integrationState !== 'authentication_required' && indexState !== 'authentication_required' && tasks.length > 0);
  const noticeVisible = $derived(stateNoticeVisible || partialIndex || sessionOnlyIndex || !!error);
  $effect(() => {
    actionReady = mutationReady;
    reportedState = integrationState;
    present = mode === 'list' && ((!loading && noticeVisible) || rowsVisible);
  });
  const stateMessage = $derived(
    integrationState === 'disabled' ? integrationMessage || 'Task integration is disabled.'
      : integrationState !== 'ready' && integrationState !== 'loading'
      ? `Task integration ${integrationState}: ${integrationMessage || 'No status detail was provided.'}`
      : reason === 'cache_persistence_unsupported'
        ? 'Linked-task cache persistence is unavailable on this platform; current-session links may be shown.'
        : indexState === 'authentication_required'
          ? 'Authentication is required. Cached task titles are hidden until access is restored.'
          : indexState === 'incompatible'
            ? 'The configured task service is incompatible.'
            : indexState === 'partial'
              ? `Some linked tasks may be missing${lastScan ? ` (last scanned ${new Date(lastScan).toLocaleString()})` : ''}.`
              : indexState === 'stale'
                ? `The linked-task index is stale${lastScan ? ` (last scanned ${new Date(lastScan).toLocaleString()})` : ''}.`
                : indexState === 'unavailable'
                  ? 'The task service is unavailable; safe cached links may be shown.'
                  : indexState === 'disabled'
                    ? 'Task integration is disabled.'
                    : indexState === 'not_found'
                      ? 'The configured task service was not found.'
                      : indexState === 'wrong_project'
                        ? 'The configured task service has the wrong project or it is unavailable.'
                        : reason
                          ? `Task index: ${reason}.`
                          : 'Task integration status is unavailable.',
  );
</script>

{#if (loading && (showSetup || integrationState === 'ready' || integrationState === 'loading')) || rowsVisible || (!loading && noticeVisible) || (mode === 'add' && mutationReady && action !== 'create')}
<section class="task-links" class:add={mode === 'add'} aria-label="Linked tasks">
  {#if loading && !rowsVisible}<p role="status">Loading linked tasks…</p>
  {:else}
    {#if stateNoticeVisible && mode === 'list' && integrationState === 'disabled'}
      <InlineNotice tone="info" message={stateMessage} actions={[{ label: 'Set up', onclick: onsettings }, { label: "Don't show again", onclick: hideSetup }]} />
    {:else if stateNoticeVisible}
      <InlineNotice tone={integrationState === 'disabled' ? 'info' : 'error'} message={stateMessage} actionLabel={integrationState === 'disabled' ? 'Set up' : 'Open Settings'} onaction={onsettings} />
    {/if}
    {#if partialIndex}<InlineNotice message={stateMessage} />{/if}
    {#if sessionOnlyIndex}<InlineNotice tone="info" message="Linked-task index updates are available for this session but are not persisted to disk on this platform." />{/if}
    {#if rowsVisible}
      <p class="task-project">Tasks · {project}</p>
      {#each tasks as task (task.id)}
        <DetailRow>
          {task.title}
          {#snippet actions()}<Button size="sm" label="Unlink" ariaLabel={`Unlink ${task.title}`} disabled={loading || mutating || !mutationReady} onclick={() => void unlink(task.id)} />{/snippet}
        </DetailRow>
      {/each}
    {/if}
    {#if mutationReady && mode === 'add'}
      {#if action !== 'create'}
      <TaskIssuePicker load={loadTasks} noun="tasks" moreNote="Showing the first 25 tasks. Type to search the rest." empty={`No tasks in ${project} yet.`} disabled={busy} bind:selected />
      {#if error}<p role="alert">{error}</p>{/if}
      {#if outboundMetadata}<TaskMetadataDisclosure {messageId} archiveUID={outboundMetadata.archive_uid} conversationId={outboundMetadata.conversation_id} sourceType={outboundMetadata.source_type} sourceIdentifier={outboundMetadata.source_identifier} sourceMessageId={outboundMetadata.source_message_id} subject={outboundMetadata.subject} from={outboundMetadata.from} sentAt={outboundMetadata.sent_at} />{/if}
      <p class="disclosure">Bodies and attachments are never sent.</p>
      <div class="actions">
        <Button surface="soft" label="Cancel" disabled={busy} onclick={oncancel} />
        <Button tone={selected ? 'info' : 'neutral'} surface={selected ? 'solid' : 'soft'} label="Link task" disabled={busy || !mutationReady || !selected} onclick={() => void linkExisting(selected)} />
      </div>
      {/if}
    {/if}
    {#if error && (mode !== 'add' || action === 'create' || !mutationReady)}<InlineNotice message={error} />{/if}
  {/if}
</section>
{/if}

{#if mode === 'add' && creationInitialized && outboundMetadata}
  <div class="create-task" hidden={action !== 'create'}>
    <CreateTaskDialog
      bind:pending={busy}
      disabled={!mutationReady}
      {client}
      {messageId}
      {project}
      defaultTitle={title}
      archiveUID={outboundMetadata.archive_uid}
      conversationId={outboundMetadata.conversation_id}
      sourceType={outboundMetadata.source_type}
      sourceIdentifier={outboundMetadata.source_identifier}
      sourceMessageId={outboundMetadata.source_message_id}
      subject={outboundMetadata.subject}
      from={outboundMetadata.from}
      {allDayDate}
      sentAt={outboundMetadata.sent_at}
      onclose={oncancel}
      oncreated={() => oncomplete?.()}
    />
  </div>
{/if}

<style>
  .task-links {
    display: grid;
    gap: var(--space-3);
    padding: 0 var(--space-5) var(--space-5);
  }
  .task-links.add { padding: 0; gap: var(--space-6); }
  .task-project { color: var(--text-muted); font-size: var(--type-meta-size); line-height: var(--type-meta-line); }
  .disclosure { color: var(--text-secondary); font-size: 12px; }
  .actions { display: flex; justify-content: flex-end; gap: var(--space-4); }
  p {
    margin: 0;
  }
  [role='alert'] {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }
</style>
