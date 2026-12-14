<script lang="ts">
  import { Button } from '@kenn-io/kit-ui';
  import FileText from '@lucide/svelte/icons/file-text';

  import type { APIClient } from '../../api/client';
  import type { ArchiveAttachment, ArchiveMessageDetail, MessageViewMode } from '../../archive/types';
  import { formatBytes } from '../../util/format';
  import MediaThumbnail, { MAX_THUMBNAIL_BYTES } from '../files/MediaThumbnail.svelte';
  import { isSupportedThumbnailMIME } from '../files/preview-bytes';
  import MessageTasks from '../tasks/MessageTasks.svelte';
  import ContentFrame from './ContentFrame.svelte';
  import MessageMenu from './MessageMenu.svelte';
  import MessageRecordings from './MessageRecordings.svelte';
  import PersonLink from './PersonLink.svelte';
  import { bubbleText, chatRuns, linkify, senderKey, splitSender } from './chat-thread';

  let {
    messages,
    title = '',
    activeId,
    client = undefined,
    bodyPending = () => false,
    bodyErrors = {},
    onSelect = undefined,
    onLoadBody = undefined,
    onOpenPerson = undefined,
    onOpenSettings = undefined,
  }: {
    messages: ArchiveMessageDetail[];
    /** The conversation's own name, such as a WhatsApp group's subject. */
    title?: string;
    /** The message the thread opened at, or the one last selected. */
    activeId: number;
    client?: APIClient;
    bodyPending?: (id: number) => boolean;
    /** Failed full-message loads, by message ID. */
    bodyErrors?: Record<number, string>;
    onSelect?: (id: number) => void;
    /** Loads, or retries loading, a body that the conversation window sent as a snippet only. */
    onLoadBody?: (id: number) => void;
    onOpenPerson?: (participantID: number, messageID: number) => void;
    onOpenSettings?: () => void;
  } = $props();

  interface Person {
    key: string;
    /** The sender or recipient as archived, such as "Sam <sam@example.com>", so shared names stay distinct. */
    identity: string;
    participantID?: number;
    count: number;
  }

  let menuError = $state('');
  let viewModes = $state<Record<number, MessageViewMode>>({});
  let tasksRefresh = $state(0);
  const days = $derived(chatRuns(messages));
  // The owner's own participant IDs, known from the messages they sent.
  const ownerIDs = $derived(new Set(messages.flatMap((message) => (message.ownerParticipantID === undefined ? [] : [message.ownerParticipantID]))));
  // The people in this window, most active first: the senders heard from, or
  // the recipients when only the owner's messages are loaded.
  const people = $derived.by(() => {
    const byKey = new Map<string, Person>();
    const add = (key: string, display: string, participantID: number | undefined, weight: number) => {
      const entry = byKey.get(key) ?? { key, identity: display.trim(), participantID, count: 0 };
      entry.count += weight;
      byKey.set(key, entry);
    };
    for (const message of messages) {
      if (!message.fromMe && message.sender) add(senderKey(message), message.sender, message.senderParticipantID, 1);
    }
    // Recipients count for nothing in the ordering, so senders stay first, but each stays reachable.
    for (const message of messages) {
      for (const recipient of message.recipientParticipants ?? []) {
        if (ownerIDs.has(recipient.participantID)) continue;
        // Without a sent message the owner is unknown: a lone recipient of an incoming message is the owner, several are a group.
        if (!message.fromMe && ownerIDs.size === 0 && (message.recipientParticipants?.length ?? 0) < 2) continue;
        add(`participant:${recipient.participantID}`, recipient.display, recipient.participantID, message.fromMe ? 1 : 0);
      }
    }
    return [...byKey.values()].sort((a, b) => b.count - a.count);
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
  function time(value: string): string {
    return new Date(value).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
  }
  function hasRenderableHTML(message: ArchiveMessageDetail): boolean {
    return typeof message.bodyHtml === 'string' && message.bodyHtml.trim() !== '';
  }
  function showFormatted(message: ArchiveMessageDetail): boolean {
    return hasRenderableHTML(message) && (viewModes[message.id] ?? 'html') === 'html';
  }
  function setViewMode(id: number, mode: MessageViewMode): void {
    viewModes = { ...viewModes, [id]: mode };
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
    <div class="chat-head-text">
      {#if isGroup || people.length === 0}
        <strong>{title || people.map((p) => p.identity).join(', ') || 'Chat'}</strong>
        {#if isGroup}
          <span class="chat-head-sub">{#each people as person, index (person.key)}{#if index > 0}, {/if}<PersonLink name={person.identity} participantID={person.participantID} onOpenPerson={onOpenPerson ? (id) => onOpenPerson?.(id, activeId) : undefined} />{/each}</span>
        {/if}
      {:else}
        <strong class="identity"><PersonLink name={people[0].identity} participantID={people[0].participantID} onOpenPerson={onOpenPerson ? (id) => onOpenPerson?.(id, activeId) : undefined} /></strong>
        <!-- A title that only repeats the person's name or identity adds nothing. -->
        {#if title && title !== people[0].identity && title !== splitSender(people[0].identity).name}<span class="chat-head-sub">{title}</span>{/if}
      {/if}
    </div>
  </header>
  <div class="chat-body">
    {#each days as day (day.key)}
      <div class="day" role="separator"><span>{day.label}</span></div>
      {#each day.runs as run (run.messages[0].id)}
        {@const out = run.fromMe}
        <div class="run" class:out class:in={!out}>
          <div class="col">
            {#each run.messages as message, index (message.id)}
              {@const body = bubbleText(message.body || message.snippet || '', message.messageType)}
              {@const subject = message.subject?.trim() ?? ''}
              {@const showSubject = subject !== '' && subject !== body.trim()}
              {@const photos = message.attachments.filter(previewable)}
              {@const files = message.attachments.filter((a) => !previewable(a))}
              {@const active = message.id === activeId}
              {@const formatted = active && showFormatted(message)}
              {@const named = isGroup && !out && index === 0}
              <!-- svelte-ignore a11y_no_noninteractive_element_interactions, a11y_no_noninteractive_tabindex -- the
                   bubble is selectable by click or Enter; links and buttons inside it stay their own targets. -->
              <article
                class="bubble"
                class:has-media={photos.length > 0}
                class:active
                class:has-html={formatted}
                data-message-id={message.id}
                aria-label={`Message ${message.id}`}
                aria-current={active ? 'true' : undefined}
                tabindex="0"
                onclick={(event) => selectFromClick(event, message.id)}
                onkeydown={(event) => selectFromKeyboard(event, message.id)}
              >
                {#if named}
                  <span class="sender"><PersonLink name={senderName(message)} participantID={message.senderParticipantID} onOpenPerson={onOpenPerson ? (id) => onOpenPerson?.(id, message.id) : undefined} /></span>
                {:else}
                  <span class="kit-sr-only">{senderName(message)}: </span>
                {/if}
                {#each photos as attachment (attachment.id)}
                  <a class="media" href={`/api/v1/files/${attachment.id}/content`} target="_blank" rel="noopener noreferrer">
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
                  <div class="html"><ContentFrame {client} messageId={message.id} html={message.bodyHtml ?? ''} title="Message body" onShowPlainText={() => setViewMode(message.id, 'text')} /></div>
                {:else if body.trim()}
                  <p class="text">{#each linkify(body) as part, partIndex (partIndex)}{#if part.href}<a href={part.href} target="_blank" rel="noopener noreferrer">{part.text}</a>{:else}{part.text}{/if}{/each}</p>
                {/if}
                {#if message.bodyOmitted}
                  {#if bodyErrors[message.id]}
                    <span class="body-error">
                      <span role="alert">{bodyErrors[message.id]}</span>
                      <Button label="Retry" size="sm" surface="soft" onclick={() => onLoadBody?.(message.id)} />
                    </span>
                  {:else}
                    <button type="button" class="more" disabled={bodyPending(message.id)} onclick={(event) => { event.stopPropagation(); onLoadBody?.(message.id); }}>
                      {bodyPending(message.id) ? 'Loading…' : 'Show the whole message'}
                    </button>
                  {/if}
                {/if}
                {#if active && message.relatedMessageId}
                  <a class="related" href={`/messages/${message.relatedMessageId}`}>
                    {message.messageType === 'meeting_transcript' ? 'Open conversation' : 'Open meeting'}
                  </a>
                {/if}
                <time datetime={message.sentAt} data-mono>{time(message.sentAt)}</time>
              </article>
              {#if active}
                {@const recipients = messageRecipients(message)}
                {#if recipients.length > 0}
                  <span class="recipients">to {#each recipients as recipient, recipientIndex (recipient.participantID)}{#if recipientIndex > 0}, {/if}<PersonLink name={recipient.display} participantID={recipient.participantID} onOpenPerson={onOpenPerson ? (id) => onOpenPerson?.(id, message.id) : undefined} />{/each}</span>
                {/if}
                {#if client}
                  <div class="tools">
                    <MessageMenu {client} {message} hasRenderableHTML={hasRenderableHTML(message)} viewMode={viewModes[message.id] ?? 'html'} onViewModeChange={setViewMode} {onOpenSettings} onTaskDialogClose={() => tasksRefresh++} onError={(error) => menuError = error} />
                    {#if menuError}<span role="alert">{menuError}</span>{/if}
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

  .chat-head-text {
    display: grid;
    min-width: 0;
    flex: 1;
  }

  .chat-head-text strong {
    overflow: hidden;
    color: var(--text-primary);
    font-size: var(--font-size-md, 15px);
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  /* One person's identity wraps, so the address that tells them apart is never cut off. */
  .chat-head-text strong.identity {
    overflow-wrap: anywhere;
    white-space: normal;
  }

  .chat-head-sub {
    max-height: 5em;
    overflow-y: auto;
    color: var(--text-muted);
    font-size: var(--font-size-xs);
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

  .related { font-size: var(--font-size-xs); }

  .tools {
    display: flex;
    align-items: center;
    gap: var(--space-2);
    color: var(--text-danger);
    font-size: var(--font-size-xs);
  }
</style>
