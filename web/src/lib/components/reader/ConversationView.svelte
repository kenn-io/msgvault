<script lang="ts">
  import { LoadError, Button, overlayScrollbars } from '@kenn-io/kit-ui';
  import { onDestroy, setContext, tick, untrack } from 'svelte';
  import { SvelteSet } from 'svelte/reactivity';

  import { allDayDate } from '../../util/format';
  import {
    getConversation as generatedGetConversation,
    getTaskIntegrationStatus,
    getMessage as generatedGetMessage,
  } from '../../api/generated/api/api';
  import type { MessageDetail as GeneratedMessageDetail } from '../../api/generated/models';
  import type { APIClient } from '../../api/client';
  import type { ArchiveMessageDetail } from '../../archive/types';
  import { ArchiveMessageLoader } from '../../archive/message-loader.svelte';
  import type { MessageViewMode } from '../../archive/types';
  import { ExploreAPIError } from '../../explore/api';
  import { loadFailureFrom, type LoadFailure } from '../../explore/loader.svelte';
  import { isEmailMessageType } from '../../explore/models';
  import MessageCard from './MessageCard.svelte';
  import { gapLabel } from './mail-thread';
  import ChatThread from './ChatThread.svelte';
  import { CHAT_BUBBLE_TYPES } from './chat-thread';
  import { conversationTaskStatusKey, type TaskStatusLoader, type ConversationTaskStatus } from '../tasks/task-status';
  import { reportError, reportAction, reportWhenVisible } from '../../telemetry/actions';

  type APIMessageDetail = GeneratedMessageDetail;
  type PageDirection = 'before' | 'after';
  const PAGE_SIZE = 25;

  let {
    client,
    conversationId,
    anchorId,
    titleAnchorId,
    loadMissingTitle = false,
    anchorTitle = $bindable(''),
    onAnchorChange = undefined,
    start = undefined,
    end = undefined,
    onOpenPerson = undefined,
    onOpenSettings = undefined,
    onOpenMeeting = undefined,
  }: {
    client: APIClient;
    onOpenPerson?: (participantID: number) => void;
    onOpenSettings?: () => void;
    onOpenMeeting?: (meeting: import('../../api/generated/models').MeetingRef) => void;
    conversationId: number;
    anchorId: number;
    /** Stable message ID whose title names the selected thread. */
    titleAnchorId: number;
    loadMissingTitle?: boolean;
    /** Title of the selected message; empty until the window loads. */
    anchorTitle?: string;
    onAnchorChange?: (anchorId: number) => void;
    /** Lower UTC bound (RFC3339, inclusive) restricting the window — e.g. a
     * chat burst's local day. Omit for the default unbounded window. */
    start?: string;
    /** Upper UTC bound (RFC3339, exclusive) restricting the window. */
    end?: string;
  } = $props();

  const apiClient = untrack(() => client);
  const taskStatusController = new AbortController();
  let taskStatus: ReturnType<TaskStatusLoader> | undefined;
  let latestTaskStatus = $state<ConversationTaskStatus['latest']>();
  setContext<ConversationTaskStatus>(conversationTaskStatusKey, {
    load: () => taskStatus ??= getTaskIntegrationStatus({ ...apiClient, signal: taskStatusController.signal }).catch((cause): Awaited<ReturnType<TaskStatusLoader>> => ({
      data: { state: 'unreachable', message: cause instanceof Error ? cause.message : 'Task integration status is unavailable.' },
      response: Response.error(),
    })).then(response => {
      latestTaskStatus = response.data ?? { state: 'unreachable', message: response.error?.message ?? 'Task integration status is unavailable.' };
      return response;
    }).finally(() => { taskStatus = undefined; }),
    get latest() { return latestTaskStatus; },
  });
  onDestroy(() => taskStatusController.abort());
  let scroller = $state<HTMLElement>();
  let messages = $state<APIMessageDetail[]>([]);
  let activeAnchor = $state(0);
  let lastReportedAnchor = 0;
  $effect(() => {
    if (!expanded.has(activeAnchor)) {
      lastReportedAnchor = 0;
      return;
    }
    const message = messages.find((message) => message.id === activeAnchor);
    if (!message || message.body_omitted || loading || error) return;
    let cancelPending = () => {};
    const report = () => {
      cancelPending();
      cancelPending = reportWhenVisible(() => {
        lastReportedAnchor = message.id;
        void reportAction(apiClient, 'message_opened');
      });
    };
    window.addEventListener('focus', report);
    if (message.id !== lastReportedAnchor) untrack(report);
    return () => {
      cancelPending();
      window.removeEventListener('focus', report);
    };
  });
  // The tab follows the opened item. When that item is outside the loaded
  // window, the message the thread opened at names it instead, and the title
  // then stays put while other messages expand.
  let titleKey = '';
  let titleRequestKey = '';
  const titleLoader = new ArchiveMessageLoader();
  let windowAnchorId = $state(0);
  let openedAnchorId = 0;
  let openedTitle = '';
  let openedTitleId = 0;
  $effect(() => {
    const key = `${conversationId}:${titleAnchorId}`;
    if (key !== titleKey) {
      titleLoader.cancel();
      titleKey = key;
      titleRequestKey = '';
      openedAnchorId = untrack(() => anchorId);
      openedTitle = '';
      openedTitleId = 0;
    }
    const anchor = messages.find((message) => message.id === titleAnchorId) ??
      messages.find((message) => message.id === openedAnchorId);
    if (windowAnchorId && titleAnchorId !== windowAnchorId && (anchor?.id === titleAnchorId || (loadMissingTitle && anchorId === windowAnchorId))) {
      const requestKey = `${key}:${windowAnchorId}`;
      if (requestKey !== titleRequestKey) {
        titleRequestKey = requestKey;
        untrack(() => { void titleLoader.load(apiClient, titleAnchorId); });
      }
      const detail = titleLoader.detail;
      if (detail?.id === titleAnchorId) {
        openedTitle = detail.tab_title || '(untitled)';
        openedTitleId = detail.id;
      } else if (openedTitleId !== titleAnchorId) openedTitle = '';
    } else if (anchor?.id === windowAnchorId) {
      openedTitle = anchor.tab_title || '(untitled)';
      openedTitleId = anchor.id;
    }
    anchorTitle = openedTitle;
  });
  onDestroy(() => { titleLoader.cancel(); anchorTitle = ''; });
  let loading = $state(true);
  let error = $state('');
  let loadFailure = $state<LoadFailure>({ unreachable: false });
  let hasBefore = $state(false);
  let hasAfter = $state(false);
  let total = $state(0);
  let paging = $state<PageDirection | ''>('');
  let pageError = $state<{ direction: PageDirection; message: string }>();
  let viewModes = $state<Record<number, MessageViewMode>>({});
  const expanded = new SvelteSet<number>();
  const taskSetupMessageID = $derived(messages.find(message => expanded.has(message.id) && isEmailMessageType(message.message_type ?? ''))?.id);
  const loadingBodies = new SvelteSet<number>();
  let bodyErrors = $state<Record<number, string>>({});
  const reportedBodyErrors = new Set<number>();
  $effect(() => {
    const pending: (() => void)[] = [];
    for (const id of reportedBodyErrors) {
      if (!bodyErrors[id]) reportedBodyErrors.delete(id);
    }
    for (const message of messages) {
      const id = message.id;
      if (!bodyErrors[id] || !expanded.has(id) || reportedBodyErrors.has(id) || loading || error) continue;
      pending.push(reportError(() => apiClient, () => 'message', undefined, () => reportedBodyErrors.add(id)));
    }
    return () => pending.forEach((cancel) => cancel());
  });
  let controller: AbortController | undefined;
  let generation = 0;
  let loadedWindow: { conversation: number; start?: string; end?: string } | undefined;
  const anchorLoaded = $derived(messages.some((message) => message.id === activeAnchor));
  const loadedIDs = $derived(messages.map((message) => message.id));
  // A chat (WhatsApp, iMessage, SMS…) reads as bubbles; mail and meetings keep the cards.
  const isChat = $derived(messages.length > 0 && messages.every((message) => CHAT_BUBBLE_TYPES.has((message.message_type ?? '').toLowerCase())));
  function selectChatMessage(id: number): void {
    expanded.add(id);
    ensureBody(id);
    if (id === activeAnchor) return;
    activeAnchor = id;
    onAnchorChange?.(id);
  }
  $effect(() => { if (error) return reportError(() => apiClient, () => 'message'); });

  // Expansion is local: a new anchor that is already inside the loaded
  // window expands in place without refetching. A different conversation,
  // different bounds, or an anchor outside the window reloads it.
  $effect(() => {
    const requestedConversation = conversationId;
    const requestedAnchor = anchorId;
    const requestedStart = start;
    const requestedEnd = end;
    if (loadedWindow?.conversation === requestedConversation && loadedWindow.start === requestedStart && loadedWindow.end === requestedEnd && untrack(() => messages.some((message) => message.id === requestedAnchor))) {
      if (untrack(() => activeAnchor) !== requestedAnchor) void revealAnchor(requestedAnchor);
      activeAnchor = requestedAnchor;
      untrack(() => {
        expanded.add(requestedAnchor);
        ensureBody(requestedAnchor);
      });
      return;
    }
    activeAnchor = requestedAnchor;
    // The target differs from the loaded window (another conversation, other
    // bounds, or an anchor outside the slice), so the on-screen thread is
    // stale — drop it now so the loading state shows instead of the previous
    // conversation lingering under the new title while the request pends.
    messages = [];
    void loadConversation(requestedConversation, requestedAnchor, requestedStart, requestedEnd);
  });

  onDestroy(() => {
    generation += 1;
    controller?.abort();
  });

  function errorMessage(value: unknown, fallback: string): string {
    return typeof value === 'object' && value !== null && 'message' in value ? String(value.message) : fallback;
  }

  async function loadConversation(
    requestedConversation: number,
    requestedAnchor: number,
    requestedStart: string | undefined,
    requestedEnd: string | undefined,
  ): Promise<void> {
    generation += 1;
    const requestGeneration = generation;
    controller?.abort();
    const requestController = new AbortController();
    controller = requestController;
    loading = true;
    error = '';
    loadFailure = { unreachable: false };
    paging = '';
    pageError = undefined;
    try {
      const {
        data,
        error: responseError,
        response,
      } = await generatedGetConversation(
        { id: requestedConversation },
        {
          anchor: requestedAnchor,
          before: PAGE_SIZE,
          after: PAGE_SIZE,
          ...(requestedStart ? { start: requestedStart } : {}),
          ...(requestedEnd ? { end: requestedEnd } : {}),
        },
        { ...apiClient, signal: requestController.signal },
      );
      if (requestGeneration !== generation || requestController.signal.aborted) return;
      loading = false;
      if (!data) {
        messages = [];
        loadedWindow = undefined;
        error = errorMessage(responseError, `Could not load conversation (${response.status})`);
        loadFailure = loadFailureFrom(new ExploreAPIError(response.status, responseError));
        return;
      }
      messages = data.messages ?? [];
      windowAnchorId = data.anchor_id;
      activeAnchor = data.anchor_id;
      hasBefore = data.has_before;
      hasAfter = data.has_after;
      total = data.total;
      loadedWindow = { conversation: requestedConversation, start: requestedStart, end: requestedEnd };
      expanded.clear();
      expanded.add(data.anchor_id);
      loadingBodies.clear();
      bodyErrors = {};
      ensureBody(data.anchor_id);
      void revealAnchor(data.anchor_id);
    } catch (requestError) {
      if (
        requestGeneration !== generation ||
        requestController.signal.aborted ||
        (requestError instanceof DOMException && requestError.name === 'AbortError')
      )
        return;
      loading = false;
      messages = [];
      loadedWindow = undefined;
      const detail = requestError instanceof Error && requestError.message ? `: ${requestError.message}` : '';
      error = `Conversation network error${detail}`;
      loadFailure = { unreachable: requestError instanceof TypeError };
    }
  }

  // Pages extend the loaded window from its first or last message. The
  // anchor, expanded cards and fetched bodies stay as they are; a page that
  // lands after the conversation changed is dropped.
  async function loadPage(direction: PageDirection): Promise<void> {
    const edge = direction === 'before' ? messages[0] : messages.at(-1);
    if (paging || !edge || !loadedWindow) return;
    const requestGeneration = generation;
    const bounds = loadedWindow;
    const side = direction === 'before' ? 'earlier' : 'later';
    paging = direction;
    pageError = undefined;
    try {
      const { data, error: responseError, response } = await generatedGetConversation(
        { id: bounds.conversation },
        {
          anchor: edge.id,
          before: direction === 'before' ? PAGE_SIZE : 0,
          after: direction === 'after' ? PAGE_SIZE : 0,
          ...(bounds.start ? { start: bounds.start } : {}),
          ...(bounds.end ? { end: bounds.end } : {}),
        },
        apiClient,
      );
      if (requestGeneration !== generation) return;
      if (!data) {
        pageError = { direction, message: errorMessage(responseError, `Could not load ${side} messages (${response.status})`) };
        return;
      }
      const known = new Set(messages.map((message) => message.id));
      const added = (data.messages ?? []).filter((message) => !known.has(message.id));
      // Prepending pushes the cards down; keep the first one where the reader
      // sees it, whether or not the browser already anchored the scroll.
      const firstCard = direction === 'before' ? cardFor(edge.id) : undefined;
      const offset = firstCard && scroller ? firstCard.offsetTop - scroller.scrollTop : undefined;
      const focusedEdge = document.activeElement?.closest('.page-edge');
      messages = direction === 'before' ? [...added, ...messages] : [...messages, ...added];
      if (direction === 'before') hasBefore = data.has_before;
      else hasAfter = data.has_after;
      total = data.total;
      await tick();
      if (requestGeneration !== generation || !scroller) return;
      // Rendering can replace the edge element (a chat bubble moves into an earlier run), so measure it again.
      const edgeCard = direction === 'before' ? cardFor(edge.id) : undefined;
      if (edgeCard && offset !== undefined) scroller.scrollTop = edgeCard.offsetTop - offset;
      // The clicked button is gone once its end is reached; keep focus in the thread.
      if (focusedEdge && !focusedEdge.isConnected) scroller.focus({ preventScroll: true });
    } catch (requestError) {
      if (requestGeneration !== generation) return;
      const detail = requestError instanceof Error && requestError.message ? `: ${requestError.message}` : '';
      pageError = { direction, message: `Could not load ${side} messages${detail}` };
    } finally {
      if (requestGeneration === generation) paging = '';
    }
  }

  function cardFor(id: number): HTMLElement | undefined {
    return scroller?.querySelector<HTMLElement>(`[data-message-id="${id}"]`) ?? undefined;
  }

  async function revealAnchor(id: number): Promise<void> {
    await tick();
    const card = cardFor(id);
    if (!card || !scroller) return;
    scroller.scrollTop = Math.max(0, card.offsetTop - 8);
  }

  function toggleMessage(id: number): void {
    if (expanded.has(id)) {
      expanded.delete(id);
      return;
    }
    expanded.add(id);
    ensureBody(id);
    if (id !== activeAnchor) {
      activeAnchor = id;
      onAnchorChange?.(id);
    }
  }

  // Bodies past the server's inline budget arrive flagged body_omitted with
  // only a snippet; the full body loads on demand through the single-message
  // endpoint when the card expands.
  function ensureBody(id: number): void {
    const message = messages.find((entry) => entry.id === id);
    if (!message?.body_omitted || loadingBodies.has(id)) return;
    void loadBody(id);
  }

  async function loadBody(id: number): Promise<void> {
    const requestGeneration = generation;
    loadingBodies.add(id);
    if (id in bodyErrors) {
      const { [id]: _cleared, ...rest } = bodyErrors;
      bodyErrors = rest;
    }
    try {
      const { data, error: responseError, response } = await generatedGetMessage({ id }, apiClient);
      if (requestGeneration !== generation) return;
      if (!data) {
        bodyErrors = {
          ...bodyErrors,
          [id]: errorMessage(responseError, `Could not load message body (${response.status})`),
        };
        return;
      }
      messages = messages.map((entry) =>
        entry.id === id ? { ...entry, body: data.body, body_html: data.body_html, body_omitted: false, deleted_at: data.deleted_at } : entry,
      );
    } catch (requestError) {
      if (requestGeneration !== generation) return;
      const detail = requestError instanceof Error && requestError.message ? `: ${requestError.message}` : '';
      bodyErrors = { ...bodyErrors, [id]: `Could not load message body${detail}` };
    } finally {
      loadingBodies.delete(id);
    }
  }

  function changeViewMode(id: number, mode: MessageViewMode): void {
    viewModes = { ...viewModes, [id]: mode };
  }

  function archiveDetail(message: APIMessageDetail): ArchiveMessageDetail {
    return {
      id: message.id,
      conversationId: message.conversation_id ?? conversationId,
      subject: message.subject,
      sender: message.is_from_me ? 'You' : message.from,
      senderParticipantID: message.is_from_me ? undefined : message.from_participant_id,
      ownerParticipantID: message.is_from_me ? message.from_participant_id : undefined,
      recipientParticipants: message.to_participants?.map((recipient) => ({ display: recipient.display, participantID: recipient.participant_id })),
      recipients: message.to ?? [],
      sentAt: message.sent_at,
      allDayDate: allDayDate(message.calendar),
      snippet: message.snippet,
      messageType: message.message_type,
      replyToMessageId: message.reply_to_message_id,
      sourceMessageId: message.source_message_id,
      reactions: message.reactions,
      relatedMessageId: message.related_message_id,
      fromMe: message.is_from_me,
      isDraft: message.is_draft,
      deletedFromSource: Boolean(message.deleted_at),
      bodyOmitted: message.body_omitted,
      linkedMessageIds: message.linked_message_ids,
      body: message.body,
      bodyHtml: message.body_html,
      attachments: (message.attachments ?? []).map((attachment) => ({
        id: attachment.id,
        stored: Boolean(attachment.content_hash),
        filename: attachment.filename,
        mimeType: attachment.mime_type,
        sizeBytes: attachment.size_bytes,
      })),
    };
  }
</script>

{#snippet pageControl(direction: PageDirection)}
  {@const side = direction === 'before' ? 'earlier' : 'later'}
  <div class="page-edge">
    {#if direction === 'before' && total > 0}
      <span role="status">Showing {messages.length.toLocaleString()} of {total.toLocaleString()} messages</span>
    {/if}
    {#if pageError?.direction === direction}<span role="alert">{pageError.message}</span>{/if}
    <Button
      label={pageError?.direction === direction ? `Retry ${side} messages` : `Load ${side} messages`}
      size="sm"
      surface="outline"
      busy={paging !== ''}
      onclick={() => void loadPage(direction)}
    />
  </div>
{/snippet}

<!-- svelte-ignore a11y_no_noninteractive_tabindex -- the thread scroller is
     a keyboard-scrollable reading surface and the focus target Escape
     returns to from inside an archived content frame. -->
<section class="conversation-view" aria-label="Conversation thread" tabindex="0" bind:this={scroller} {@attach overlayScrollbars()}>
  {#if loading && messages.length === 0}
    <p role="status">Loading conversation…</p>
  {:else if error}
    <LoadError title={loadFailure.explained ? error : "Can't load conversation"} message={error} code={loadFailure.code} unreachable={loadFailure.unreachable}
      onretry={() => void loadConversation(conversationId, anchorId, start, end)} align="top" />
  {:else}
    {#if hasBefore}{@render pageControl('before')}{/if}
    {#if isChat}
      <ChatThread
        client={apiClient}
        messages={messages.map(archiveDetail)}
        activeId={activeAnchor}
        bodyPending={(id) => loadingBodies.has(id)}
        {bodyErrors}
        {viewModes}
        onViewModeChange={changeViewMode}
        onSelect={selectChatMessage}
        onOpenPerson={onOpenPerson ? (participantID, messageID) => {
          onAnchorChange?.(messageID);
          onOpenPerson?.(participantID);
        } : undefined}
        {onOpenSettings}
      />
    {:else}
    <div class="message-thread">
      {#each messages as message, index (message.id)}
        {@const pause = index > 0 && isEmailMessageType(message.message_type ?? '') && isEmailMessageType(messages[index - 1]!.message_type ?? '')
          ? gapLabel(
            { sentAt: messages[index - 1]!.sent_at, fromMe: messages[index - 1]!.is_from_me },
            { sentAt: message.sent_at, fromMe: message.is_from_me })
          : ''}
        {#if pause}<p class="thread-gap">{pause}</p>{/if}
        <MessageCard
          onOpenPerson={onOpenPerson ? (participantID) => {
            onAnchorChange?.(message.id);
            onOpenPerson?.(participantID);
          } : undefined}
          {onOpenSettings}
          {onOpenMeeting}
          client={apiClient}
          message={archiveDetail(message)}
          replyTarget={messages.filter((other) => other.id === message.reply_to_message_id).map(archiveDetail)[0]}
          expanded={expanded.has(message.id)}
          showTaskSetup={message.id === taskSetupMessageID}
          anchor={message.id === activeAnchor}
          viewMode={viewModes[message.id] ?? 'html'}
          bodyPending={loadingBodies.has(message.id)}
          bodyError={bodyErrors[message.id] ?? ''}
          loadedIDs={loadedIDs}
          onToggle={toggleMessage}
          onViewModeChange={changeViewMode}
          onRetryBody={(id) => void loadBody(id)}
        />
      {/each}
    </div>
    {/if}
    {#if hasAfter}{@render pageControl('after')}{/if}
    {#if !anchorLoaded}
      <p role="alert">The selected message is not available in this conversation window.</p>
    {/if}
  {/if}
</section>

<style>
  /* The pause between two mails, so a reader sees who kept whom waiting. */
  .thread-gap {
    margin: 0;
    padding: var(--space-1) var(--pane-pad-x);
    border-bottom: 1px solid var(--border-muted);
    color: var(--text-muted);
    font-size: var(--font-size-2xs);
  }

  .conversation-view {
    position: relative;
    display: flex;
    min-height: 0;
    flex: 1;
    flex-direction: column;
    overflow: auto;
    outline: none;
  }

  .conversation-view:focus-visible {
    outline: var(--focus-ring);
    outline-offset: -2px;
  }

  .message-thread {
    display: flex;
    flex-direction: column;
  }

  .message-thread > :global(.message-card:last-child) {
    border-bottom: 0;
  }

  .page-edge {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-2) var(--space-3);
  }

  .page-edge,
  .conversation-view > [role='status'],
  .conversation-view > [role='alert'] {
    margin: 0;
    padding: var(--pane-pad-y) var(--pane-pad-x);
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }
</style>
