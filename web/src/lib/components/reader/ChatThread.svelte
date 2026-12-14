<script lang="ts">
  import { Button } from '@kenn-io/kit-ui';
  import FileText from '@lucide/svelte/icons/file-text';
  import Film from '@lucide/svelte/icons/film';
  import ImageIcon from '@lucide/svelte/icons/image';
  import Lock from '@lucide/svelte/icons/lock';
  import Music from '@lucide/svelte/icons/music';
  import Video from '@lucide/svelte/icons/video';

  import type { APIClient } from '../../api/client';
  import type { ArchiveAttachment, ArchiveMessageDetail, MessageViewMode } from '../../archive/types';
  import { formatBytes } from '../../util/format';
  import IdentityAvatar from '../common/IdentityAvatar.svelte';
  import MediaThumbnail from '../files/MediaThumbnail.svelte';
  import { isSupportedThumbnailMIME } from '../files/preview-bytes';
  import MessageTasks from '../tasks/MessageTasks.svelte';
  import ContentFrame from './ContentFrame.svelte';
  import MessageMenu from './MessageMenu.svelte';
  import MessageRecordings from './MessageRecordings.svelte';
  import PersonLink from './PersonLink.svelte';
  import { bubbleText, chatRuns, isEmojiOnly, linkify, senderKey, splitSender } from './chat-thread';

  let {
    messages,
    title = '',
    pageTitle = '',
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
    /** The title the surrounding page already shows, so the header doesn't repeat it on a phone. */
    pageTitle?: string;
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
    name: string;
    address: string;
    participantID?: number;
    count: number;
  }

  // On a phone the page's top bar already names the person, so the header keeps the name for screen readers only.
  let narrow = $state(false);
  $effect(() => {
    const query = window.matchMedia('(max-width: 640px)');
    const update = () => narrow = query.matches;
    update();
    query.addEventListener('change', update);
    return () => query.removeEventListener('change', update);
  });
  let menuError = $state('');
  let viewModes = $state<Record<number, MessageViewMode>>({});
  // Audio attachments the selected bubble shows as recordings instead of a file tile.
  let recorded = $state<{ messageID: number; ids: number[] }>({ messageID: 0, ids: [] });
  let tasksRefresh = $state(0);
  const days = $derived(chatRuns(messages));
  // The owner's own participant IDs, known from the messages they sent.
  const ownerIDs = $derived(new Set(messages.flatMap((message) => (message.ownerParticipantID === undefined ? [] : [message.ownerParticipantID]))));
  // The people in this window, most active first: the senders heard from, or
  // the recipients when only the owner's messages are loaded.
  const people = $derived.by(() => {
    const byKey = new Map<string, Person>();
    const add = (key: string, display: string, participantID: number | undefined, weight: number) => {
      const entry = byKey.get(key) ?? { key, ...splitSender(display), participantID, count: 0 };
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
        if (!message.fromMe && ownerIDs.size === 0) continue;
        add(`participant:${recipient.participantID}`, recipient.display, recipient.participantID, message.fromMe ? 1 : 0);
      }
    }
    return [...byKey.values()].sort((a, b) => b.count - a.count);
  });
  // A group shows each sender's name and avatar; a one-to-one chat does not.
  const isGroup = $derived(people.length > 1);
  const headLimit = 6;
  let allPeople = $state(false);
  const headPeople = $derived(allPeople ? people : people.slice(0, headLimit));
  /** A group message's recipients, so a silent one stays reachable even when no sent message names the owner. */
  function groupRecipients(message: ArchiveMessageDetail) {
    const all = message.recipientParticipants ?? [];
    return all.length > 1 ? all.filter((recipient) => !ownerIDs.has(recipient.participantID)) : [];
  }

  const labels: Record<string, string> = { image: 'Photo', video: 'Video', gif: 'GIF', audio: 'Audio' };
  function iconFor(mediaType: string | undefined) {
    switch (mediaType) {
      case 'image': return ImageIcon;
      case 'video': return Video;
      case 'gif': return Film;
      case 'audio': return Music;
      default: return FileText;
    }
  }
  /** Photos the bounded preview can decode; everything else is a download tile. */
  function previewable(attachment: ArchiveAttachment): boolean {
    return Boolean(client && attachment.stored && isSupportedThumbnailMIME(attachment.mimeType));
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
    return message.fromMe ? 'You' : splitSender(message.sender).name || 'Unknown sender';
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
    <IdentityAvatar label={(isGroup ? title : people[0]?.name) || '?'} size={32} />
    <div class="chat-head-text">
      {#if isGroup || people.length === 0}
        <strong>{title || people.map((p) => p.name).join(', ') || 'Chat'}</strong>
        {#if isGroup}
          <span class="chat-head-sub" class:wrap={allPeople}>{#each headPeople as person, index (person.key)}{#if index > 0}, {/if}<PersonLink name={person.name} participantID={person.participantID} onOpenPerson={onOpenPerson ? (id) => onOpenPerson?.(id, activeId) : undefined} />{/each}{#if !allPeople && people.length > headLimit} <button type="button" class="more-people" onclick={() => allPeople = true}>and {people.length - headLimit} more</button>{/if}</span>
        {/if}
      {:else}
        <strong class:kit-sr-only={narrow && people[0].name === pageTitle}><PersonLink name={people[0].name} participantID={people[0].participantID} onOpenPerson={onOpenPerson ? (id) => onOpenPerson?.(id, activeId) : undefined} /></strong>
        {@const sub = [title !== people[0].name ? title : '', people[0].address].filter(Boolean).join(' · ')}
        {#if sub}<span class="chat-head-sub">{sub}</span>{/if}
      {/if}
    </div>
  </header>
  <div class="chat-body">
    {#each days as day (day.key)}
      <div class="day" role="separator"><span>{day.label}</span></div>
      {#each day.runs as run (run.messages[0].id)}
        {@const out = run.fromMe}
        {@const head = run.messages[0]}
        <div class="run" class:out class:in={!out}>
          {#if isGroup && !out}
            <span class="run-face"><IdentityAvatar label={splitSender(head.sender).name || '?'} size={28} /></span>
          {/if}
          <div class="col">
            {#each run.messages as message, index (message.id)}
              {@const body = bubbleText(message.body || message.snippet || '')}
              {@const subject = message.subject?.trim() ?? ''}
              {@const showSubject = subject !== '' && subject !== body.trim()}
              {@const photos = message.attachments.filter(previewable)}
              {@const files = message.attachments.filter((a) => !previewable(a))}
              {@const emoji = isEmojiOnly(body) && message.attachments.length === 0}
              {@const last = index === run.messages.length - 1}
              {@const active = message.id === activeId}
              {@const formatted = active && showFormatted(message)}
              {@const recordedHere = active && recorded.messageID === message.id ? recorded.ids : []}
              {@const named = isGroup && !out && index === 0}
              <!-- svelte-ignore a11y_no_noninteractive_element_interactions, a11y_no_noninteractive_tabindex -- the
                   bubble is selectable by click or Enter; links and buttons inside it stay their own targets. -->
              <article
                class="bubble"
                class:tail={last}
                class:emoji
                class:has-media={photos.length > 0}
                class:active
                class:has-html={formatted}
                data-message-id={message.id}
                aria-label={`Message ${message.id}`}
                aria-current={active ? 'true' : undefined}
                tabindex="0"
                onclick={() => onSelect?.(message.id)}
                onkeydown={(event) => selectFromKeyboard(event, message.id)}
              >
                {#if named}
                  <span class="sender"><PersonLink name={splitSender(message.sender).name || 'Unknown sender'} participantID={message.senderParticipantID} onOpenPerson={onOpenPerson ? (id) => onOpenPerson?.(id, message.id) : undefined} /></span>
                {:else}
                  <span class="kit-sr-only">{senderName(message)}: </span>
                {/if}
                {#each photos as attachment (attachment.id)}
                  <a class="media" href={`/api/v1/files/${attachment.id}/content`} target="_blank" rel="noopener noreferrer">
                    {#if client}<MediaThumbnail {client} file={thumbnailFile(attachment)} />{/if}
                  </a>
                {/each}
                {#if showSubject}<strong class="subject">{subject}</strong>{/if}
                {#each files.filter((a) => !recordedHere.includes(a.id)) as attachment (attachment.id)}
                  {@const Icon = iconFor(attachment.mediaType)}
                  {@const label = labels[attachment.mediaType ?? ''] ?? 'File'}
                  <svelte:element
                    this={attachment.stored ? 'a' : 'span'}
                    class="file"
                    href={attachment.stored ? `/api/v1/files/${attachment.id}/content` : undefined}
                    download={attachment.stored ? attachment.filename : undefined}
                  >
                    <Icon size={20} aria-hidden="true" />
                    <span class="file-text">
                      <span class="file-name">{attachment.filename || label}</span>
                      <small>{attachment.stored ? (attachment.sizeBytes > 0 ? formatBytes(attachment.sizeBytes) : label) : 'Not archived'}</small>
                    </span>
                  </svelte:element>
                {/each}
                {#if active && client && message.attachments.length > 0}
                  <MessageRecordings {client} {message} messageId={message.id} embedded onRecordings={(ids) => recorded = { messageID: message.id, ids }} />
                {/if}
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
                <time datetime={message.sentAt} data-mono>{time(message.sentAt)}</time>
              </article>
              {#if active}
                {@const recipients = groupRecipients(message)}
                {#if recipients.length > 0}
                  <span class="recipients">to {#each recipients as recipient, recipientIndex (recipient.participantID)}{#if recipientIndex > 0}, {/if}<PersonLink name={splitSender(recipient.display).name} participantID={recipient.participantID} onOpenPerson={onOpenPerson ? (id) => onOpenPerson?.(id, message.id) : undefined} />{/each}</span>
                {/if}
                {#if message.relatedMessageId}
                  <a class="related" href={`/messages/${message.relatedMessageId}`}>
                    {message.messageType === 'meeting_transcript' ? 'Open conversation' : 'Open meeting'}
                  </a>
                {/if}
                {#if client}
                  <div class="tools">
                    <MessageMenu {client} {message} hasRenderableHTML={hasRenderableHTML(message)} viewMode={viewModes[message.id] ?? 'html'} onViewModeChange={setViewMode} {onOpenSettings} onTaskDialogClose={() => tasksRefresh++} onError={(error) => menuError = error} />
                    {#if menuError}<span role="alert">{menuError}</span>{/if}
                  </div>
                  <div class="extras">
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
  <p class="chat-foot"><span><Lock size={12} aria-hidden="true" />Read-only archive · {messages.length} messages in view</span></p>
</div>

<style>
  .chat {
    --chat-in: color-mix(in srgb, var(--text-muted) 14%, var(--bg-surface));
    --chat-out: color-mix(in srgb, var(--accent-blue) 26%, var(--bg-surface));
    /* kit-ui-check-ignore: the time and badge sit on a photo, so they need fixed white on a dark scrim. */
    --chat-on-photo: #fff;
    /* kit-ui-check-ignore: see --chat-on-photo. */
    --chat-scrim: rgb(0 0 0 / 40%);
    display: flex;
    min-height: 100%;
    flex: none;
    flex-direction: column;
    background: var(--bg-canvas);
  }

  .chat-head {
    position: sticky;
    z-index: 2;
    top: 0;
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

  .chat-head-sub {
    overflow: hidden;
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .chat-head-sub.wrap { white-space: normal; }

  .more-people {
    padding: 0;
    border: 0;
    background: none;
    color: var(--link-ink);
    cursor: pointer;
    font: inherit;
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

  .run-face { flex: none; }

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
    font-size: 14.5px;
    line-height: 1.4;
    overflow-wrap: anywhere;
    cursor: default;
  }

  .out .bubble { background: var(--chat-out); }

  .in .bubble:not(:first-child) { border-top-left-radius: 5px; }
  .in .bubble:not(.tail) { border-bottom-left-radius: 5px; }
  .out .bubble:not(:first-child) { border-top-right-radius: 5px; }
  .out .bubble:not(.tail) { border-bottom-right-radius: 5px; }

  /* The selected bubble is marked by its border, so the keyboard focus ring stays the only outline. */
  .bubble.active { border-color: color-mix(in srgb, var(--focus-color) 70%, var(--border-default)); }

  .bubble:focus-visible {
    outline: var(--focus-ring);
    outline-offset: 2px;
  }

  .bubble.emoji {
    display: flex;
    align-items: flex-end;
    gap: 8px;
    padding: 0 2px 4px;
    border: 0;
    background: none;
    box-shadow: none;
    font-size: 36px;
    line-height: 1.15;
  }

  .bubble.has-media { width: min(300px, 100%); padding: 3px; }
  .bubble.has-html { width: 100%; }
  .col:has(.has-html) { width: min(72%, 520px); }
  .html { min-width: 0; padding: 2px 4px; }
  .subject { display: block; margin-bottom: 2px; font-size: 14.5px; font-weight: 600; }
  .bubble.has-media .subject { margin-inline: 6px; }
  .bubble.has-media .sender,
  .bubble.has-media .file { margin-inline: 6px; }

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

  /* The time floats after the last line of text, as on a phone. */
  time {
    float: right;
    margin: 6px 0 -4px 10px;
    color: color-mix(in srgb, currentColor 55%, transparent);
    font-size: 11px;
    font-variant-numeric: tabular-nums;
    line-height: 1;
    white-space: nowrap;
  }
  .text { display: inline; }
  .bubble::after { display: table; clear: both; content: ''; }

  .bubble.emoji::after { display: none; }
  .bubble.emoji time { float: none; margin: 0 0 6px; }

  .bubble.has-media:not(:has(.text)) time {
    position: absolute;
    right: 10px;
    bottom: 10px;
    margin: 0;
    color: var(--chat-on-photo);
    text-shadow: 0 1px 2px var(--chat-scrim);
  }

  .bubble.has-media .text { display: block; padding: 4px 6px 2px; }
  .bubble.has-media time { margin-right: 6px; margin-bottom: 2px; }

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
  .bubble.has-media :global(.recordings) { margin-inline: 6px; }

  .related { font-size: var(--font-size-xs); }

  .tools {
    display: flex;
    align-items: center;
    gap: var(--space-2);
    color: var(--text-danger);
    font-size: var(--font-size-xs);
  }

  .chat-foot {
    position: sticky;
    bottom: 0;
    display: flex;
    justify-content: center;
    margin: 0;
    padding: var(--space-2) var(--space-4) var(--space-3);
    background: linear-gradient(transparent, var(--bg-canvas) 45%);
  }

  .chat-foot span {
    display: flex;
    align-items: center;
    gap: var(--space-2);
    padding: 6px 13px;
    border-radius: 999px;
    background: var(--bg-surface);
    box-shadow: var(--shadow-sm);
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }
</style>
