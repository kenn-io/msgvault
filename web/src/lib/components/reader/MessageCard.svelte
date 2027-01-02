<script lang="ts">
  import { Button, Chip, Disclosure } from '@kenn-io/kit-ui';
  import ChevronUp from '@lucide/svelte/icons/chevron-up';
  import { isEmailMessageType } from '../../explore/models';
  import { hasHTMLBody, reactionText } from './chat-thread';
  import MessageMenu from './MessageMenu.svelte';
  import PersonLink from './PersonLink.svelte';
  import MessageTasks from '../tasks/MessageTasks.svelte';
  import { formatShortDateTime } from '../../util/format';
  import MeetingActions from '../meetings/MeetingActions.svelte';
  import type { MeetingRef } from '../../api/generated/models';

  import type { APIClient } from '../../api/client';
  import type { ArchiveMessageDetail, MessageViewMode } from '../../archive/types';
  import IdentityAvatar from '../common/IdentityAvatar.svelte';
  import ContentFrame from './ContentFrame.svelte';
  import { freshSnippet, splitReply } from './mail-thread';
  import MessageRecordings from './MessageRecordings.svelte';
  import RelatedCopies from './RelatedCopies.svelte';
  import ReplyQuote from './ReplyQuote.svelte';

  interface Props {
    message: ArchiveMessageDetail;
    /** The loaded message this one replies to. */
    replyTarget?: ArchiveMessageDetail;
    expanded: boolean;
    showTaskSetup?: boolean;
    /** The thread's current anchor — announced via aria-current and used by
     * the thread to scroll the card into view. */
    anchor?: boolean;
    viewMode?: MessageViewMode;
    sanitizationFailed?: boolean;
    /** The body was omitted from the window response and is being fetched. */
    bodyPending?: boolean;
    /** The on-demand body fetch failed; shown in place of the body. */
    bodyError?: string;
    onRetryBody?: (id: number) => void;
    onToggle?: (id: number) => void;
    onViewModeChange?: (id: number, mode: MessageViewMode) => void;
    client?: APIClient;
    onOpenPerson?: (participantID: number) => void;
    onOpenSettings?: () => void;
    onOpenMeeting?: (meeting: MeetingRef) => void;
    /** IDs of the messages the thread has loaded. */
    loadedIDs?: number[];
  }

  let {
    message,
    replyTarget = undefined,
    expanded,
    showTaskSetup = true,
    anchor = false,
    viewMode = 'html',
    sanitizationFailed = false,
    bodyPending = false,
    bodyError = '',
    onRetryBody = undefined,
    onToggle,
    onViewModeChange,
    onOpenPerson = undefined,
    onOpenSettings = undefined,
    onOpenMeeting = undefined,
    client = undefined,
    loadedIDs = []
  }: Props = $props();

  let tasksRefresh = $state(0);
  let menuError = $state('');

  const hasRenderableHTML = $derived(hasHTMLBody(message) && !sanitizationFailed);
  const renderAsHTML = $derived(hasRenderableHTML && viewMode === 'html');
  const isMail = $derived(isEmailMessageType(message.messageType ?? ''));
  // Mail quotes what it answers in its own body; a chat reply does not.
  const isChatReply = $derived(!isMail && Boolean(message.replyToMessageId));
  // A reply's quoted history and signature fold away, so the card shows what was new.
  const reply = $derived(isMail ? splitReply(message.body ?? '') : { fresh: message.body ?? '', folded: '' });
  // The body can be the HTML fallback, so use the snippet when HTML is available.
  const collapsedText = $derived(
    isMail ? freshSnippet(message.bodyHtml ? '' : message.body ?? '') || freshSnippet(message.snippet ?? '') || message.subject : message.snippet || message.subject
  );
  // Only an address like <ana@x.com> is dropped; <Europe> is part of the name.
  const stripAddress = (name: string) => name.replace(/\s*<[^<>@\s]+@[^<>\s]+>\s*$/, '').trim();
  const senderName = $derived(stripAddress(message.sender) || message.sender);
  const firstRecipient = $derived(stripAddress(message.recipientParticipants?.[0]?.display ?? message.recipients[0] ?? ''));
  const otherRecipients = $derived(Math.max(0, (message.recipientParticipants?.length ?? message.recipients.length) - 1));
</script>

{#if expanded}
  <article
    class="message-card message-card--expanded"
    aria-label={`Message ${message.id}`}
    aria-current={anchor ? 'true' : undefined}
    data-message-id={message.id}
  >
    <div class="card-header">
      <IdentityAvatar label={message.sender || '?'} size={24} />
      <div class="header-content">
        <span class="header-line">
          <span class="sender-line">
            <strong class="sender"><PersonLink name={message.sender || 'Unknown sender'} participantID={message.senderParticipantID} {onOpenPerson} /></strong>
            {#if message.isDraft}<Chip size="xs" tone="warning">Draft</Chip>{/if}
          </span>
          <time datetime={message.allDayDate || message.sentAt} data-mono>{formatShortDateTime(message.sentAt, message.allDayDate)}</time>
        </span>
        {#if message.recipients.length > 0}
          <span class="recipients">to {#if message.recipientParticipants}{#each message.recipientParticipants as recipient, index}{#if index > 0}, {/if}<PersonLink name={recipient.display} participantID={recipient.participantID} {onOpenPerson} />{/each}{:else}{message.recipients.join(', ')}{/if}</span>
        {/if}
        <!-- On its own line, so it takes no width from the sender on a phone. -->
        {#if message.deletedFromSource}<span><Chip size="xs" tone="danger">Deleted from source</Chip></span>{/if}
        <button type="button" class="collapse-target" aria-label={`Collapse message ${message.id} from ${message.sender || 'unknown sender'}`} aria-expanded="true" onclick={() => onToggle?.(message.id)}>{#if message.subject}{message.subject}{:else}<ChevronUp size={16} aria-hidden="true" />{/if}</button>
      </div>
      <MessageMenu {client} {message} {hasRenderableHTML} {viewMode} {onViewModeChange} {onOpenSettings} onTaskDialogClose={() => tasksRefresh++} onError={(error) => menuError = error} />
    </div>

    {#if message.relatedMessageId}
      <a class="related-message" href={`/messages/${message.relatedMessageId}`}>
        {message.messageType === 'meeting_transcript' ? 'Open conversation' : 'Open meeting'}
      </a>
    {/if}
    {#each message.linkedMessageIds ?? [] as linkedID (linkedID)}
      <a class="related-message" href={`/messages/${linkedID}`}>Linked message {linkedID}</a>
    {/each}
    {#if menuError}<p class="sanitize-notice" role="alert">{menuError}</p>{/if}
    {#if client && (!message.messageType || message.messageType === 'email')}
      <div class="card-actions"><RelatedCopies {client} messageID={message.id} {loadedIDs} /></div>
    {/if}

    {#if sanitizationFailed}
      <p class="sanitize-notice" role="alert">Could not render HTML formatting. Showing plain text.</p>
    {/if}

    <div class="body-reveal">
      <section class="card-body" aria-label="Message body">
        {#if isChatReply}<ReplyQuote target={replyTarget} thread={message.messageType === 'slack' || (message.messageType === 'teams' && message.sourceMessageId?.startsWith('channel:'))} />{/if}
        {#if bodyError}
          <div class="body-error">
            <p class="body-state" role="alert">{bodyError}</p>
            {#if onRetryBody}<Button label="Retry" size="sm" surface="soft" onclick={() => onRetryBody?.(message.id)} />{/if}
          </div>
        {:else if bodyPending}
          <p class="body-state" role="status">Loading message…</p>
        {:else if renderAsHTML}
          <ContentFrame
            {client}
            messageId={message.id}
            mail={isMail}
            html={message.bodyHtml ?? ''}
            title="Message body"
            onShowPlainText={onViewModeChange ? () => onViewModeChange?.(message.id, 'text') : undefined}
          />
        {:else}
          <pre>{reply.fresh}</pre>
          {#if reply.folded}
            <Disclosure variant="plain" class="folded-text" title="Quoted text and signature">
              <pre>{reply.folded}</pre>
            </Disclosure>
          {/if}
        {/if}
        {#if message.reactions?.length}<p class="reactions">Reactions: {reactionText(message.reactions)}</p>{/if}
      </section>
    </div>

    {#if client}
      {#if message.messageType === 'meeting_transcript'}<MeetingActions compact {client} request={{ scope: { message_ids: [message.id] }, limit: 200 }} {onOpenMeeting} />{/if}
      <MessageTasks {client} messageId={message.id} title={message.subject} email={isEmailMessageType(message.messageType ?? '')} refresh={tasksRefresh} showSetup={showTaskSetup} onsettings={onOpenSettings} />
    {/if}
    {#if message.attachments.length > 0}
      <ul class="attachments" aria-label="Attachments">
        {#each message.attachments as attachment (attachment.id)}
          <li>
            {#if attachment.stored}
              <a href={`/api/v1/files/${attachment.id}/content`} download={attachment.filename}>
                {attachment.filename || '(unnamed file)'}
              </a>
            {:else}
              <span>{attachment.filename || '(unnamed file)'} (not downloaded)</span>
            {/if}
          </li>
        {/each}
      </ul>
    {/if}
    {#if client && message.attachments.length > 0}
      <MessageRecordings {client} {message} messageId={message.id} />
    {/if}
  </article>
{:else}
  <button
    type="button"
    class="message-card message-card--collapsed"
    aria-expanded="false"
    data-message-id={message.id}
    onclick={() => onToggle?.(message.id)}
  >
    <IdentityAvatar label={message.sender || '?'} size={24} />
    <span class="collapsed-content">
      <span class="collapsed-line" class:chat={!isMail}>
        <span class="collapsed-sender">{senderName || 'Unknown sender'}</span>
        {#if message.isDraft}<Chip size="xs" tone="warning">Draft</Chip>{/if}
        {#if isMail && firstRecipient}
          <span class="collapsed-recipients">to {firstRecipient}{otherRecipients > 0 ? ` +${otherRecipients}` : ''}</span>
        {/if}
        <span class="collapsed-snippet">{collapsedText}</span>
        <time datetime={message.allDayDate || message.sentAt} data-mono>{formatShortDateTime(message.sentAt, message.allDayDate)}</time>
      </span>
      {#if isChatReply}<ReplyQuote target={replyTarget} thread={message.messageType === 'slack' || (message.messageType === 'teams' && message.sourceMessageId?.startsWith('channel:'))} />{/if}
      {#if message.reactions?.length}<span class="reactions">Reactions: {reactionText(message.reactions)}</span>{/if}
      <!-- On its own line, so the date stays on a narrow row. -->
      {#if message.deletedFromSource}<span><Chip size="xs" tone="danger">Deleted from source</Chip></span>{/if}
    </span>
  </button>
{/if}

<style>
  .message-card {
    min-width: 0;
    border-bottom: 1px solid var(--border-muted);
  }

  .message-card--collapsed {
    display: flex;
    width: 100%;
    align-items: flex-start;
    gap: var(--space-4);
    padding: var(--space-3) var(--pane-pad-x);
    border: 0;
    border-bottom: 1px solid var(--border-muted);
    background: none;
    color: var(--text-secondary);
    cursor: pointer;
    font: inherit;
    text-align: left;
    transition: background-color 80ms ease-out;
  }

  .message-card--collapsed:hover {
    background: var(--bg-surface-hover);
  }

  .collapsed-content { container-type: inline-size; display: grid; grid-template-columns: minmax(0, 1fr); min-width: 0; flex: 1; gap: 2px; }
  .collapsed-content :global(.reply-quote) { margin-bottom: 0; }
  .collapsed-line + .reactions { margin-top: 0; }

  .collapsed-line {
    display: flex;
    min-width: 0;
    min-height: 24px;
    align-items: center;
    gap: var(--space-4);
  }

  .body-reveal {
    display: grid;
    grid-template-rows: 1fr;
  }

  .body-reveal > .card-body {
    min-height: 0;
    overflow: hidden;
  }

  @media (prefers-reduced-motion: no-preference) {
    .body-reveal {
      animation: body-expand 180ms ease-out;
    }

    @keyframes body-expand {
      from {
        grid-template-rows: 0fr;
        opacity: 0;
      }

      to {
        grid-template-rows: 1fr;
        opacity: 1;
      }
    }
  }

  .chat .collapsed-snippet { flex: 1 0 4em; }
  .collapsed-sender {
    min-width: 0;
    flex: 0 1 auto;
    max-width: 220px;
    overflow: hidden;
    color: var(--text-primary);
    font-size: var(--font-size-sm);
    font-weight: 600;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  /* The recipient shortens before the time is pushed out of a narrow row. */
  .collapsed-recipients {
    min-width: 0;
    flex: 0 999999 auto;
    max-width: 180px;
    overflow: hidden;
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .reactions {
    margin: var(--space-2) 0 0;
    color: var(--text-secondary);
    font-size: 12px;
  }
  span.reactions { color: var(--text-muted); }

  .card-body :global(.folded-text) {
    margin-top: var(--space-3);
  }

  .collapsed-snippet {
    min-width: 0;
    flex: 1;
    overflow: hidden;
    font-size: var(--font-size-sm);
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .message-card time {
    flex: none;
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    font-variant-numeric: tabular-nums;
    white-space: nowrap;
  }

  @container (max-width: 26rem) {
    /* Sender and time share the first line; recipient and preview take the second. */
    .collapsed-line { flex-wrap: wrap; align-items: baseline; row-gap: 1px; }
    .collapsed-line::after { content: ''; flex-basis: 100%; order: 1; }
    /* A first line as tall as the avatar keeps the two centred. */
    .collapsed-sender { flex: 1 1 0; max-width: max-content; line-height: 24px; }
    .collapsed-line time { margin-left: auto; font-size: var(--font-size-2xs); }
    .collapsed-recipients, .collapsed-snippet { order: 2; }
  }

  .related-message {
    display: inline-block;
    margin: var(--space-5) var(--pane-pad-x) var(--space-3);
    font-size: var(--font-size-xs);
  }

  .card-actions {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-2);
    padding: var(--space-3) var(--space-4) 0;
  }

  .card-header {
    display: flex;
    align-items: flex-start;
    gap: var(--space-3);
    padding: var(--space-3) var(--pane-pad-x) 0;
  }

  .header-content { display: grid; min-width: 0; flex: 1; gap: 2px; }

  .collapse-target {
    display: grid;
    min-width: 0;
    flex: 1;
    gap: 2px;
    padding: 0;
    border: 0;
    background: none;
    cursor: pointer;
    font: inherit;
    text-align: left;
  }

  .header-line {
    display: flex;
    min-width: 0;
    align-items: baseline;
    justify-content: space-between;
    gap: var(--space-4);
  }

  .sender-line {
    display: flex;
    min-width: 0;
    align-items: center;
    gap: var(--space-2);
  }

  .sender {
    min-width: 0;
    overflow: hidden;
    color: var(--text-primary);
    font-size: var(--font-size-sm);
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .recipients {
    overflow: hidden;
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    text-overflow: ellipsis;
    white-space: nowrap;
  }


  .sanitize-notice {
    margin: var(--space-2) var(--pane-pad-x) 0;
    color: var(--text-secondary);
    font-size: var(--font-size-xs);
  }

  .body-state {
    margin: 0;
    color: var(--text-muted);
    font-size: var(--font-size-sm);
  }

  .body-error {
    display: grid;
    justify-items: start;
    gap: var(--space-2);
  }

  .card-body {
    padding: var(--space-3) var(--pane-pad-x) var(--space-4);
  }

  .attachments {
    margin: 0;
    padding: 0 var(--pane-pad-x) var(--space-4);
    font-size: var(--font-size-sm);
    list-style: none;
  }

  /* Plain text renders on the theme surface with theme text, in the same
   * reading type and measure as themed HTML mail. */
  pre {
    max-width: 680px;
    margin: 0;
    overflow-wrap: break-word;
    color: var(--text-primary);
    font-family: var(--font-sans);
    font-size: 14px;
    line-height: 1.55;
    white-space: pre-wrap;
  }
</style>
