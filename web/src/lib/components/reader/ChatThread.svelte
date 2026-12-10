<script lang="ts">
  import FileText from '@lucide/svelte/icons/file-text';
  import Film from '@lucide/svelte/icons/film';
  import ImageIcon from '@lucide/svelte/icons/image';
  import Lock from '@lucide/svelte/icons/lock';
  import Mic from '@lucide/svelte/icons/mic';
  import Music from '@lucide/svelte/icons/music';
  import Sticker from '@lucide/svelte/icons/sticker';
  import Video from '@lucide/svelte/icons/video';

  import type { APIClient } from '../../api/client';
  import type { ArchiveAttachment, ArchiveMessageDetail, MessageViewMode } from '../../archive/types';
  import { formatBytes } from '../../util/format';
  import IdentityAvatar from '../common/IdentityAvatar.svelte';
  import MessageMenu from './MessageMenu.svelte';
  import PersonLink from './PersonLink.svelte';
  import { chatBody, chatRuns, chatStyle, isEmojiOnly, linkify, senderHue, splitSender } from './chat-thread';
  import Forward from '@lucide/svelte/icons/forward';

  let {
    messages,
    title = '',
    activeId,
    client = undefined,
    bodyPending = () => false,
    onSelect = undefined,
    onLoadBody = undefined,
    onOpenPerson = undefined,
    onOpenSettings = undefined,
  }: {
    messages: ArchiveMessageDetail[];
    /** The conversation's own name, such as a WhatsApp group's subject. */
    title?: string;
    /** The message the thread opened at, or the one last clicked. */
    activeId: number;
    client?: APIClient;
    bodyPending?: (id: number) => boolean;
    onSelect?: (id: number) => void;
    /** Loads a body that the conversation window sent as a snippet only. */
    onLoadBody?: (id: number) => void;
    onOpenPerson?: (participantID: number, messageID: number) => void;
    onOpenSettings?: () => void;
  } = $props();

  let menuError = $state('');
  const style = $derived(chatStyle(messages));
  const days = $derived(chatRuns(messages));
  // A group shows each sender's name and avatar; a one-to-one chat does not.
  const isGroup = $derived(new Set(messages.filter((m) => !m.fromMe).map((m) => m.sender)).size > 1);
  // The people heard from in this window, most active first.
  const people = $derived.by(() => {
    const byName = new Map<string, { name: string; address: string; participantID?: number; count: number }>();
    for (const message of messages) {
      if (message.fromMe || !message.sender) continue;
      const entry = byName.get(message.sender) ?? { ...splitSender(message.sender), participantID: message.senderParticipantID, count: 0 };
      entry.count += 1;
      entry.participantID ??= message.senderParticipantID;
      byName.set(message.sender, entry);
    }
    return [...byName.values()].sort((a, b) => b.count - a.count);
  });
  const network = $derived(({ whatsapp: 'WhatsApp', imessage: 'iMessage', sms: 'SMS', chat: 'Chat' } as const)[style]);

  const labels: Record<string, string> = {
    image: 'Photo', video: 'Video', gif: 'GIF', audio: 'Audio',
    voice_note: 'Voice note', sticker: 'Sticker', document: 'Document',
  };
  function iconFor(mediaType: string | undefined) {
    switch (mediaType) {
      case 'image': return ImageIcon;
      case 'video': return Video;
      case 'gif': return Film;
      case 'audio': return Music;
      case 'voice_note': return Mic;
      case 'sticker': return Sticker;
      default: return FileText;
    }
  }
  function visual(attachment: ArchiveAttachment): boolean {
    return ['image', 'video', 'gif', 'sticker'].includes(attachment.mediaType ?? '') ||
      (!attachment.mediaType && attachment.mimeType.startsWith('image/'));
  }
  /** HEIC and TIFF photos download instead: most browsers cannot draw them. */
  function browserImage(mimeType: string): boolean {
    return /^image\/(jpeg|png|gif|webp|avif|svg\+xml)$/.test(mimeType);
  }
  function time(value: string): string {
    return new Date(value).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
  }
  function parse(message: ArchiveMessageDetail) {
    const parsed = chatBody(message.body || message.snippet || '', message.attachments.length > 0);
    const placeholder: ArchiveAttachment[] = parsed.placeholder
      ? [{ id: -message.id, filename: parsed.placeholder.filename, mimeType: '', sizeBytes: 0, mediaType: parsed.placeholder.mediaType }]
      : [];
    // iMessage stores each link preview as .pluginPayloadAttachment files; the link itself is in the text.
    const real = message.attachments.filter((a) => !a.filename.endsWith('.pluginPayloadAttachment'));
    return { ...parsed, attachments: [...real, ...placeholder] };
  }
</script>

<div class={`chat chat--${style}`}>
  <header class="chat-head">
    <IdentityAvatar label={(isGroup ? title : people[0]?.name) || '?'} size={32} />
    <div class="chat-head-text">
      {#if isGroup || people.length === 0}
        <strong>{title || people.map((p) => p.name).join(', ') || 'Chat'}</strong>
        {#if isGroup}
          <span class="chat-head-sub">{#each people.slice(0, 6) as person, index (person.name)}{#if index > 0}, {/if}<PersonLink name={person.name} participantID={person.participantID} onOpenPerson={onOpenPerson ? (id) => onOpenPerson?.(id, activeId) : undefined} />{/each}{#if people.length > 6} and {people.length - 6} more{/if}</span>
        {/if}
      {:else}
        <strong><PersonLink name={people[0].name} participantID={people[0].participantID} onOpenPerson={onOpenPerson ? (id) => onOpenPerson?.(id, activeId) : undefined} /></strong>
        {@const sub = [title !== people[0].name ? title : '', people[0].address].filter(Boolean).join(' · ')}
        {#if sub}<span class="chat-head-sub">{sub}</span>{/if}
      {/if}
    </div>
    <span class="chat-network">{network}</span>
  </header>
  <div class="chat-body">
    {#each days as day (day.key)}
      <div class="day" role="separator"><span>{day.label}</span></div>
      {#each day.runs as run (run.messages[0].id)}
        {@const out = run.fromMe}
        {@const head = run.messages[0]}
        <div class="run" class:out class:in={!out} style={`--sender-hue: ${senderHue(head.sender)}`}>
          {#if isGroup && !out}
            <span class="run-face"><IdentityAvatar label={splitSender(head.sender).name || '?'} size={28} /></span>
          {/if}
          <div class="col">
            {#each run.messages as message, index (message.id)}
              {@const parsed = parse(message)}
              {@const body = parsed.text}
              {@const visuals = parsed.attachments.filter(visual)}
              {@const files = parsed.attachments.filter((a) => !visual(a))}
              {@const emoji = isEmojiOnly(body) && parsed.attachments.length === 0 && !parsed.forwarded}
              {@const last = index === run.messages.length - 1}
              <!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_noninteractive_element_interactions -- the
                   bubble is a reading surface; the message menu and links inside it are the keyboard targets. -->
              <article
                class="bubble"
                class:tail={last}
                class:emoji
                class:has-media={visuals.length > 0}
                class:active={message.id === activeId}
                data-message-id={message.id}
                aria-label={`Message ${message.id}`}
                aria-current={message.id === activeId ? 'true' : undefined}
                onclick={() => onSelect?.(message.id)}
              >
                {#if isGroup && !out && index === 0}
                  <span class="sender"><PersonLink name={splitSender(message.sender).name || 'Unknown sender'} participantID={message.senderParticipantID} onOpenPerson={onOpenPerson ? (id) => onOpenPerson?.(id, message.id) : undefined} /></span>
                {/if}
                {#if parsed.forwarded}<span class="forwarded"><Forward size={12} aria-hidden="true" />Forwarded</span>{/if}
                {#each visuals as attachment (attachment.id)}
                  {@const Icon = iconFor(attachment.mediaType)}
                  {@const label = labels[attachment.mediaType ?? ''] ?? 'Image'}
                  {#if attachment.stored && browserImage(attachment.mimeType)}
                    <a class="media" href={`/api/v1/files/${attachment.id}/content`} target="_blank" rel="noopener noreferrer">
                      <img src={`/api/v1/files/${attachment.id}/content`} alt={attachment.filename || label} loading="lazy" />
                    </a>
                  {:else}
                    {@const href = attachment.stored ? `/api/v1/files/${attachment.id}/content` : undefined}
                    <svelte:element this={href ? 'a' : 'span'} class="media media--missing" {href}
                      download={attachment.stored ? attachment.filename : undefined}>
                      <Icon size={22} aria-hidden="true" />
                      <span>{label}</span>
                      <small>{attachment.stored ? `Download ${(attachment.filename.split('.').pop() ?? '').toUpperCase()}` : 'Not archived'}</small>
                    </svelte:element>
                  {/if}
                {/each}
                {#each files as attachment (attachment.id)}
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
                {#if body}
                  <p class="text">{#each linkify(body) as part, partIndex (partIndex)}{#if part.href}<a href={part.href} target="_blank" rel="noopener noreferrer">{part.text}</a>{:else}{part.text}{/if}{/each}</p>
                {/if}
                {#if message.bodyOmitted}
                  <button type="button" class="more" disabled={bodyPending(message.id)} onclick={(event) => { event.stopPropagation(); onLoadBody?.(message.id); }}>
                    {bodyPending(message.id) ? 'Loading…' : 'Show the whole message'}
                  </button>
                {/if}
                <time datetime={message.sentAt} data-mono>{time(message.sentAt)}</time>
              </article>
              {#if message.id === activeId && client}
                <div class="tools">
                  <MessageMenu {client} {message} hasRenderableHTML={false} viewMode={'text' as MessageViewMode} {onOpenSettings} onError={(error) => menuError = error} />
                  {#if menuError}<span role="alert">{menuError}</span>{/if}
                </div>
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
    --chat-in: var(--bg-surface);
    --chat-out: color-mix(in srgb, var(--accent-green) 22%, var(--bg-surface));
    --chat-out-ink: var(--text-primary);
    --chat-bg: color-mix(in srgb, var(--accent-amber) 5%, var(--bg-canvas));
    --chat-dot: color-mix(in srgb, var(--text-muted) 14%, transparent);
    /* kit-ui-check-ignore: the time and badge sit on a photo, so they need fixed white on a dark scrim. */
    --chat-on-photo: #fff;
    /* kit-ui-check-ignore: see --chat-on-photo. */
    --chat-scrim: rgb(0 0 0 / 40%);
    display: flex;
    min-height: 100%;
    flex: none;
    flex-direction: column;
    background-color: var(--chat-bg);
    background-image: radial-gradient(var(--chat-dot) 1px, transparent 1.3px);
    background-size: 22px 22px;
  }

  /* iMessage: blue bubbles out, grey in, plain background. SMS: green out. */
  .chat--imessage,
  .chat--sms {
    --chat-in: color-mix(in srgb, var(--text-muted) 16%, var(--bg-surface));
    --chat-out: var(--accent-blue);
    /* kit-ui-check-ignore: text on a solid accent bubble stays white in both themes, as on a phone. */
    --chat-out-ink: #fff;
    --chat-bg: var(--bg-canvas);
    background-image: none;
  }

  .chat--sms { --chat-out: var(--accent-green); }

  .chat-head {
    position: sticky;
    z-index: 2;
    top: 0;
    display: flex;
    align-items: center;
    gap: var(--space-3);
    padding: var(--space-2) var(--pane-pad-x);
    border-bottom: 1px solid var(--border-muted);
    background: color-mix(in srgb, var(--bg-surface) 88%, transparent);
    backdrop-filter: saturate(1.4) blur(12px);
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

  .chat-network {
    flex: none;
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }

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
    padding: 6px 9px 7px 10px;
    border-radius: 12px;
    background: var(--chat-in);
    box-shadow: var(--shadow-sm);
    color: var(--text-primary);
    font-size: 14.5px;
    line-height: 1.4;
    overflow-wrap: anywhere;
    cursor: default;
  }

  .out .bubble {
    background: var(--chat-out);
    color: var(--chat-out-ink);
  }

  .in .bubble:not(:first-child) { border-top-left-radius: 5px; }
  .in .bubble:not(.tail) { border-bottom-left-radius: 5px; }
  .out .bubble:not(:first-child) { border-top-right-radius: 5px; }
  .out .bubble:not(.tail) { border-bottom-right-radius: 5px; }

  .bubble.active {
    outline: 2px solid color-mix(in srgb, var(--focus-color) 55%, transparent);
    outline-offset: 2px;
  }

  .bubble.emoji {
    padding: 0 2px 14px;
    background: none;
    box-shadow: none;
    font-size: 36px;
    line-height: 1.15;
  }

  .bubble.has-media { padding: 3px; }
  .bubble.has-media .sender,
  .bubble.has-media .file { margin-inline: 6px; }

  .sender {
    display: block;
    margin-bottom: 2px;
    color: oklch(0.55 0.14 var(--sender-hue));
    font-size: 12.5px;
    font-weight: 600;
  }

  .forwarded {
    display: flex;
    align-items: center;
    gap: 4px;
    margin: 0 0 3px 2px;
    color: color-mix(in srgb, currentColor 60%, transparent);
    font-size: 12px;
    font-style: italic;
  }

  .has-media .forwarded { margin: 3px 6px 2px; }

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
    position: relative;
    display: block;
    overflow: hidden;
    border-radius: 9px;
    margin-bottom: 2px;
  }

  .media img {
    display: block;
    max-width: min(300px, 100%);
    max-height: 320px;
    object-fit: cover;
  }


  .media--missing {
    display: grid;
    width: 220px;
    height: 140px;
    place-content: center;
    justify-items: center;
    gap: 2px;
    background: color-mix(in srgb, var(--text-muted) 14%, transparent);
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
    text-decoration: none;
  }

  .media--missing small { color: var(--text-muted); font-size: var(--font-size-xs); }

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
    background: linear-gradient(transparent, var(--chat-bg) 45%);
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
