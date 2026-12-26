<script lang="ts">
  import { Button, Chip } from '@kenn-io/kit-ui';
  import FileText from '@lucide/svelte/icons/file-text';

  import type { APIClient } from '../../api/client';
  import type { ArchiveAttachment, ArchiveMessageDetail, MessageViewMode } from '../../archive/types';
  import { formatBytes } from '../../util/format';
  import MediaThumbnail, { MAX_THUMBNAIL_BYTES } from '../files/MediaThumbnail.svelte';
  import { isSupportedThumbnailMIME } from '../files/preview-bytes';
  import { browserTimeZone, clock } from '../../timeline/format';
  import MessageTasks from '../tasks/MessageTasks.svelte';
  import ContentFrame from './ContentFrame.svelte';
  import MessageMenu from './MessageMenu.svelte';
  import MessageRecordings from './MessageRecordings.svelte';
  import PersonLink from './PersonLink.svelte';
  import ReplyQuote from './ReplyQuote.svelte';
  import { bubbleText, chatRuns, hasHTMLBody, linkify, reactionText, senderKey } from './chat-thread';

  let {
    messages,
    activeId,
    client = undefined,
    bodyPending = () => false,
    bodyErrors = {},
    viewModes = {},
    onViewModeChange = () => {},
    onSelect = undefined,
    onOpenPerson = undefined,
    onOpenSettings = undefined,
  }: {
    messages: ArchiveMessageDetail[];
    /** The message the thread opened at, or the one last selected. */
    activeId: number;
    client?: APIClient;
    bodyPending?: (id: number) => boolean;
    /** Failed full-message loads, by message ID. */
    bodyErrors?: Record<number, string>;
    /** The chosen view of each message, by message ID; unset means formatted. */
    viewModes?: Record<number, MessageViewMode>;
    onViewModeChange?: (id: number, mode: MessageViewMode) => void;
    /** Selects a message, and loads or retries its body if the window sent only a snippet. */
    onSelect?: (id: number) => void;
    onOpenPerson?: (participantID: number, messageID: number) => void;
    onOpenSettings?: () => void;
  } = $props();

  interface Person {
    key: string;
    /** The sender or recipient as archived, such as "Sam <sam@example.com>", so shared names stay distinct. */
    identity: string;
    participantID?: number;
  }

  let tasksRefresh = $state(0);
  const days = $derived(chatRuns(messages));
  const byID = $derived(new Map(messages.map((message) => [message.id, message])));
  // The owner's own participant IDs, known from the messages they sent.
  const ownerIDs = $derived(new Set(messages.flatMap((message) => (message.ownerParticipantID === undefined ? [] : [message.ownerParticipantID]))));
  // The people in this window: the senders heard from and the recipients of
  // the owner's messages.
  const people = $derived.by(() => {
    const byKey = new Map<string, Person>();
    const add = (key: string, display: string, participantID: number | undefined) => {
      if (!byKey.has(key)) byKey.set(key, { key, identity: display.trim(), participantID });
    };
    for (const message of messages) {
      if (!message.fromMe && message.sender) add(senderKey(message), message.sender, message.senderParticipantID);
    }
    for (const message of messages) {
      if (!message.fromMe) continue;
      for (const recipient of messageRecipients(message)) {
        add(`participant:${recipient.participantID}`, recipient.display, recipient.participantID);
      }
    }
    return [...byKey.values()];
  });
  // A group shows each sender's name; a one-to-one chat does not.
  const isGroup = $derived(people.length > 1);
  /** A message's recipients other than the owner, so a silent one stays reachable. */
  function messageRecipients(message: ArchiveMessageDetail) {
    return (message.recipientParticipants ?? []).filter((recipient) => !ownerIDs.has(recipient.participantID));
  }

  /** Photos the bounded preview can decode, within its size limit; everything else is a download tile. */
  function previewable(attachment: ArchiveAttachment): boolean {
    return Boolean(client && attachment.stored && isSupportedThumbnailMIME(attachment.mimeType) && attachment.sizeBytes <= MAX_THUMBNAIL_BYTES);
  }
  function thumbnailFile(attachment: ArchiveAttachment) {
    return {
      id: attachment.id,
      filename: attachment.filename,
      mime_type: attachment.mimeType,
      mime_family: 'image',
      size_bytes: attachment.sizeBytes,
      content_state: 'unverified' as const,
      content_available: null,
    };
  }
  function showFormatted(message: ArchiveMessageDetail): boolean {
    return hasHTMLBody(message) && (viewModes[message.id] ?? 'html') === 'html';
  }
  function senderName(message: ArchiveMessageDetail): string {
    return message.fromMe ? 'You' : message.sender.trim() || 'Unknown sender';
  }
  function selectFromClick(event: MouseEvent, id: number): void {
    // A click on a link or button inside the bubble belongs to that control.
    if ((event.target as Element).closest('a, button, input, select, textarea, summary')) return;
    onSelect?.(id);
  }
  function selectFromKeyboard(event: KeyboardEvent, id: number): void {
    // Enter and Space on a link or button inside the bubble belong to that control.
    if (event.target !== event.currentTarget || (event.key !== 'Enter' && event.key !== ' ')) return;
    event.preventDefault();
    onSelect?.(id);
  }
</script>

<div class="chat">
  <header class="chat-head">
    <strong>{#each people as person, index (person.key)}{#if index > 0}{', '}{/if}<PersonLink name={person.identity} participantID={person.participantID} onOpenPerson={onOpenPerson ? (id) => onOpenPerson?.(id, activeId) : undefined} />{:else}Chat{/each}</strong>
  </header>
  <div class="chat-body">
    {#each days as day (day.key)}
      <div class="day" role="separator"><span>{day.label}</span></div>
      {#each day.runs as run (run.messages[0].id)}
        {@const out = run.fromMe}
        <div class="run" class:out class:in={!out}>
          <div class="col">
            {#each run.messages as message, index (message.id)}
              {@const active = message.id === activeId}
              {@const htmlPreview = !active && message.body === message.bodyHtml && /<[a-z!\/?]/i.test(message.body)}
              {@const body = bubbleText(htmlPreview ? message.snippet : message.body || message.snippet || '', message)}
              {@const subject = message.subject?.trim() ?? ''}
              {@const showSubject = subject !== '' && subject !== body.trim()}
              {@const photos = message.attachments.filter(previewable)}
              {@const files = message.attachments.filter((a) => !previewable(a))}
              {@const formatted = active && showFormatted(message)}
              {@const importedReactions = !formatted && (message.messageType === 'fbmessenger' || message.messageType === 'instagram') && body.includes('[reacted: ') && body.endsWith(')]')}
              {@const named = isGroup && !out && index === 0}
              <!-- svelte-ignore a11y_no_noninteractive_element_interactions, a11y_no_noninteractive_tabindex -- the
                   bubble is selectable by click or Enter; links and buttons inside it stay their own targets. -->
              <article
                class="bubble"
                class:has-media={photos.length > 0}
                class:active
                class:has-html={formatted}
                data-message-id={message.id}
                aria-label={`Message ${message.id} from ${senderName(message)}`}
                aria-current={active ? 'true' : undefined}
                {...active ? {} : { 'aria-description': 'Press Enter or Space for actions and transcripts' }}
                tabindex="0"
                onclick={(event) => selectFromClick(event, message.id)}
                onkeydown={(event) => selectFromKeyboard(event, message.id)}
              >
                {#if named}
                  <span class="sender"><PersonLink name={senderName(message)} participantID={message.senderParticipantID} onOpenPerson={onOpenPerson ? (id) => onOpenPerson?.(id, message.id) : undefined} /></span>
                {:else}
                  <span class="kit-sr-only">{senderName(message)}: </span>
                {/if}
                {#if message.isDraft}<span class="mark"><Chip size="xs" tone="warning">Draft</Chip></span>{/if}
                {#if message.deletedFromSource}<span class="mark"><Chip size="xs" tone="danger">Deleted from source</Chip></span>{/if}
                {#if message.replyToMessageId}<ReplyQuote target={byID.get(message.replyToMessageId)} thread={message.messageType === 'imessage'} />{/if}
                {#each photos as attachment (attachment.id)}
                  {@const name = attachment.filename || 'Attachment'}
                  <a class="media" href={`/api/v1/files/${attachment.id}/content`} title={name} aria-label={name} target="_blank" rel="noopener noreferrer">
                    {#if client}<MediaThumbnail {client} file={thumbnailFile(attachment)} />{/if}
                  </a>
                {/each}
                {#if showSubject}<strong class="subject">{subject}</strong>{/if}
                {#each files as attachment (attachment.id)}
                  <svelte:element
                    this={attachment.stored ? 'a' : 'span'}
                    class="file"
                    href={attachment.stored ? `/api/v1/files/${attachment.id}/content` : undefined}
                    download={attachment.stored ? attachment.filename : undefined}
                  >
                    <FileText size={20} aria-hidden="true" />
                    <span class="file-text">
                      <span class="file-name">{attachment.filename || 'Attachment'}</span>
                      <small>{attachment.stored ? (attachment.sizeBytes > 0 ? formatBytes(attachment.sizeBytes) : '') : 'Not archived'}</small>
                    </span>
                  </svelte:element>
                {/each}
                {#if formatted}
                  <div class="html"><ContentFrame {client} messageId={message.id} html={message.bodyHtml ?? ''} title="Message body" onShowPlainText={() => onViewModeChange(message.id, 'text')} /></div>
                {:else if body.trim()}
                  <p class="text">{#each linkify(body) as part, partIndex (partIndex)}{#if part.href}<a href={part.href} target="_blank" rel="noopener noreferrer">{part.text}</a>{:else}{part.text}{/if}{/each}</p>
                {/if}
                {#if message.bodyOmitted || htmlPreview}
                  {#if message.bodyOmitted && bodyErrors[message.id]}
                    <span class="body-error">
                      <span role="alert">{bodyErrors[message.id]}</span>
                      <Button label="Retry" size="sm" surface="soft" onclick={() => onSelect?.(message.id)} />
                    </span>
                  {:else}
                    <button type="button" class="more" disabled={bodyPending(message.id)} onclick={() => onSelect?.(message.id)}>
                      {bodyPending(message.id) ? 'Loading…' : 'Show the whole message'}
                    </button>
                  {/if}
                {/if}
                {#if active}
                  {#if message.relatedMessageId}
                    <a class="related" href={`/messages/${message.relatedMessageId}`}>
                      Open meeting
                    </a>
                  {/if}
                  {#each message.linkedMessageIds ?? [] as linkedID (linkedID)}
                    <a class="related" href={`/messages/${linkedID}`}>Linked message {linkedID}</a>
                  {/each}
                {/if}
                {#if message.reactions?.length && !importedReactions}<p class="reactions">Reactions: {reactionText(message.reactions)}</p>{/if}
                <time datetime={message.sentAt} data-mono>{clock(message.sentAt, browserTimeZone())}</time>
              </article>
              {#if active}
                {@const recipients = messageRecipients(message)}
                {#if recipients.length > 0}
                  <span class="recipients">to {#each recipients as recipient, recipientIndex}{#if recipientIndex > 0}{', '}{/if}<PersonLink name={recipient.display} participantID={recipient.participantID} onOpenPerson={onOpenPerson ? (id) => onOpenPerson?.(id, message.id) : undefined} />{/each}</span>
                {/if}
                {#if client}
                  <div class="tools">
                    <MessageMenu {client} {message} hasRenderableHTML={hasHTMLBody(message)} viewMode={viewModes[message.id] ?? 'html'} {onViewModeChange} {onOpenSettings} onTaskDialogClose={() => tasksRefresh++} />
                  </div>
                  <div class="extras">
                    {#if message.attachments.length > 0}<MessageRecordings {client} {message} messageId={message.id} />{/if}
                    <MessageTasks {client} messageId={message.id} title={message.subject} refresh={tasksRefresh} showSetup={false} onsettings={onOpenSettings} />
                  </div>
                {/if}
              {/if}
            {/each}
          </div>
        </div>
      {/each}
    {/each}
  </div>
</div>

<style>
  .chat {
    --chat-in: color-mix(in srgb, var(--text-muted) 14%, var(--bg-surface));
    --chat-out: color-mix(in srgb, var(--accent-blue) 26%, var(--bg-surface));
    display: flex;
    min-height: 100%;
    flex: none;
    flex-direction: column;
    background: var(--bg-canvas);
  }

  .chat-head {
    display: flex;
    align-items: center;
    gap: var(--space-3);
    padding: var(--space-2) var(--pane-pad-x);
    border-bottom: 1px solid var(--border-muted);
    background: var(--bg-surface);
  }

  /* Identities wrap, so the address that tells people apart is never cut off. */
  .chat-head strong {
    min-width: 0;
    flex: 1;
    max-height: 5em;
    overflow-y: auto;
    overflow-wrap: anywhere;
    color: var(--text-primary);
    font-size: var(--font-size-md, 15px);
  }

  .recipients { color: var(--text-muted); font-size: var(--font-size-xs); }

  .chat-body {
    width: 100%;
    max-width: 780px;
    flex: 1;
    margin: 0 auto;
    padding: var(--space-2) var(--pane-pad-x) var(--space-6);
  }

  .day {
    display: flex;
    justify-content: center;
    margin: var(--space-5) 0 var(--space-2);
  }

  .day span {
    padding: 3px 10px;
    border-radius: 8px;
    background: var(--bg-surface);
    box-shadow: var(--shadow-sm);
    color: var(--text-secondary);
    font-size: var(--font-size-xs);
    font-weight: 500;
  }

  .run {
    display: flex;
    align-items: flex-end;
    gap: var(--space-2);
    margin-top: var(--space-3);
  }

  .run.out { justify-content: flex-end; }

  .col {
    display: flex;
    min-width: 0;
    max-width: min(72%, 520px);
    flex-direction: column;
    align-items: flex-start;
    gap: 2px;
  }

  .out .col { align-items: flex-end; }

  .bubble {
    position: relative;
    max-width: 100%;
    padding: 5px 8px 6px 9px;
    border-radius: 12px;
    border: 1px solid var(--border-default);
    background: var(--chat-in);
    box-shadow: var(--shadow-sm);
    color: var(--text-primary);
    font-size: 14px;
    line-height: 1.4;
    overflow-wrap: anywhere;
    cursor: default;
  }

  .out .bubble { background: var(--chat-out); }

  /* The selected bubble is marked by its border, so the keyboard focus ring stays the only outline. */
  .bubble.active { border-color: color-mix(in srgb, var(--focus-color) 70%, var(--border-default)); }

  .bubble:focus-visible {
    outline: var(--focus-ring);
    outline-offset: 2px;
  }

  .bubble.has-media { width: min(300px, 100%); }
  .bubble.has-html { width: 100%; }
  .col:has(.has-html) { width: min(72%, 520px); }
  .html { min-width: 0; padding: 2px 4px; }
  .subject { display: block; margin-bottom: 2px; font-size: 14px; font-weight: 600; }

  .sender {
    display: block;
    margin-bottom: 2px;
    color: var(--text-secondary);
    font-size: 12.5px;
    font-weight: 600;
  }

  /* The chip's tint is translucent: back it with the pane surface, so it matches
   * the email thread's chip on a colored bubble. */
  .mark {
    display: flex;
    width: fit-content;
    margin-bottom: 2px;
    border-radius: 999px;
    background: var(--bg-surface);
  }

  .reactions {
    margin: 4px 0 0;
    color: var(--text-secondary);
    font-size: 12px;
  }

  .text {
    margin: 0;
    white-space: pre-wrap;
  }

  .text a { color: var(--link-ink); }
  .out .text a { color: inherit; text-decoration: underline; }

  time {
    display: block;
    margin-top: 2px;
    color: var(--text-muted);
    font-size: 11px;
    font-variant-numeric: tabular-nums;
  }

  .media {
    display: block;
    width: 100%;
    overflow: hidden;
    border-radius: 9px;
    margin-bottom: 2px;
  }

  .file {
    display: flex;
    min-width: 240px;
    align-items: center;
    gap: var(--space-3);
    margin-bottom: 4px;
    padding: 9px 11px;
    border-radius: 9px;
    background: color-mix(in srgb, currentColor 7%, transparent);
    color: inherit;
    text-decoration: none;
  }

  a.file:hover { background: color-mix(in srgb, currentColor 12%, transparent); }

  .file-text { display: grid; min-width: 0; }
  .file-name { overflow: hidden; font-size: 13.5px; font-weight: 500; text-overflow: ellipsis; white-space: nowrap; }
  .file small { color: color-mix(in srgb, currentColor 60%, transparent); font-size: 11.5px; }

  .more {
    display: block;
    margin-top: 4px;
    padding: 0;
    border: 0;
    background: none;
    color: var(--link-ink);
    cursor: pointer;
    font: inherit;
    font-size: var(--font-size-xs);
  }

  .out .more { color: inherit; text-decoration: underline; }

  .body-error {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-2);
    margin-top: 4px;
    color: var(--text-danger);
    font-size: var(--font-size-xs);
  }

  .col:has(.extras) { width: min(72%, 520px); }
  .extras { align-self: stretch; }
  /* These carry the pane's side padding; in the thread they line up with the bubble edge instead. */
  .extras :global(.recordings),
  .extras :global(.recordings-error),
  .extras :global(.task-group) { padding-inline: 0; }

  .related { display: block; font-size: var(--font-size-xs); }

  .tools {
    display: flex;
    align-items: center;
  }
</style>
