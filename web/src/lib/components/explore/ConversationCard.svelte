<script lang="ts">
  import Calendar from '@lucide/svelte/icons/calendar';
  import FileIcon from '@lucide/svelte/icons/file';
  import Hash from '@lucide/svelte/icons/hash';
  import Mail from '@lucide/svelte/icons/mail';
  import MessageCircle from '@lucide/svelte/icons/message-circle';
  import Paperclip from '@lucide/svelte/icons/paperclip';
  import Users from '@lucide/svelte/icons/users';
  import Video from '@lucide/svelte/icons/video';
  import type { EntryRow } from '../../explore/models';
  import IdentityAvatar from '../common/IdentityAvatar.svelte';
  import { cardMeta, cardPreview, cardTime, cardTitle, channelLabel, isGroupConversation } from './conversation-card';

  let { row }: { row: EntryRow } = $props();

  const title = $derived(cardTitle(row));
  const channel = $derived(channelLabel(row));
  const group = $derived(isGroupConversation(row.conversation_type));
  const unread = $derived(row.read_state === 'unread');
  const Icon = $derived.by(() => {
    if (channel === 'Mail') return Mail;
    if (channel === 'Calendar') return Calendar;
    if (channel === 'Meeting') return Video;
    if (channel === 'File') return FileIcon;
    if (row.conversation_type === 'channel') return Hash;
    if (group) return Users;
    return MessageCircle;
  });
</script>

<span class="card" class:card--unread={unread}>
  <span class="face"><IdentityAvatar
    label={title}
    seed={row.conversation_id !== undefined ? `conversation:${row.conversation_id}` : row.key}
    shape={row.conversation_type === 'channel' ? 'domain' : 'person'}
    size={36}
  /></span>
  <span class="body">
    <span class="line">
      <strong class="title" title={title}>{title}</strong>
      {#if unread}<span class="unread-dot" role="img" aria-label="Unread"></span>{/if}
      <time datetime={row.occurred_at}>{cardTime(row.occurred_at)}</time>
    </span>
    <span class="preview">{cardPreview(row) || ' '}</span>
    <span class="meta">
      <Icon size={12} aria-hidden="true" />
      <span class="meta-text">{cardMeta(row)}</span>
      {#if row.has_attachments}
        <span class="attachments">
          <Paperclip size={12} aria-hidden="true" />{row.attachment_count}<span class="kit-sr-only">{row.attachment_count === 1 ? ' attachment' : ' attachments'}</span>
        </span>
      {/if}
    </span>
  </span>
</span>

<style>
  .card {
    display: grid;
    height: 100%;
    grid-template-columns: 36px minmax(0, 1fr);
    align-items: center;
    gap: var(--space-4);
    padding: var(--space-2) var(--space-4);
  }

  .body {
    display: grid;
    min-width: 0;
    gap: 2px;
  }

  .line {
    display: flex;
    min-width: 0;
    align-items: baseline;
    gap: var(--space-3);
  }

  .title {
    min-width: 0;
    flex: 1;
    overflow: hidden;
    color: var(--text-primary);
    font-weight: 600;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  time {
    flex: 0 0 auto;
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    font-variant-numeric: tabular-nums;
  }

  .preview {
    display: -webkit-box;
    overflow: hidden;
    -webkit-box-orient: vertical;
    -webkit-line-clamp: 2;
    line-clamp: 2;
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
    line-height: 1.35;
    white-space: normal;
  }

  .meta {
    display: flex;
    min-width: 0;
    align-items: center;
    gap: var(--space-2);
    color: var(--text-muted);
    font-size: var(--font-size-2xs);
  }

  .meta-text {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .attachments {
    display: inline-flex;
    flex: 0 0 auto;
    align-items: center;
    gap: var(--space-1);
    font-variant-numeric: tabular-nums;
  }

  .card--unread .title { color: var(--text-primary); font-weight: 700; }

  .unread-dot {
    width: 8px;
    height: 8px;
    flex: 0 0 auto;
    align-self: center;
    border-radius: 50%;
    background: var(--accent-blue);
  }
</style>
