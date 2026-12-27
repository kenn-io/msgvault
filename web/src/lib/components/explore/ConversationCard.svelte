<script lang="ts">
  import { Chip } from '@kenn-io/kit-ui';
  import Paperclip from '@lucide/svelte/icons/paperclip';
  import type { EntryRow } from '../../explore/models';
  import IdentityAvatar from '../common/IdentityAvatar.svelte';
  import { sourceTypeLabel } from '../../sources/labels';
  import { isDeletedFromSource } from '../../explore/mailbox-state';
  import { formatShortDateTime } from '../../util/format';
  import { cardPreview, cardTitle } from './conversation-card';

  let { row }: { row: EntryRow } = $props();

  const title = $derived(cardTitle(row));
  const unread = $derived(row.read_state === 'unread');
</script>

<span class="card" class:card--unread={unread}>
  <span class="face"><IdentityAvatar
    label={title}
    seed={row.conversation_id !== undefined ? `conversation:${row.conversation_id}` : row.key}
    size={36}
  /></span>
  <span class="body">
    <span class="line">
      <strong class="title" title={title}>{title}</strong>
      {#if unread}<span class="unread-dot" role="img" aria-label="Unread"></span>{/if}
      <time datetime={row.all_day_date || row.occurred_at}>{formatShortDateTime(row.occurred_at, row.all_day_date)}</time>
    </span>
    <span class="preview">{cardPreview(row) || ' '}</span>
    <span class="meta">
      {#if row.is_draft}<span class="mark"><Chip size="xs" tone="warning">Draft</Chip></span>{/if}
      {#if isDeletedFromSource(row)}<span class="mark"><Chip size="xs" tone="danger">Deleted from source</Chip></span>{/if}
      <span class="meta-text">{sourceTypeLabel(row.source_type)}</span>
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

  /* On this line the chip takes no room from the title. It does not make the
     line taller than on other cards. */
  .mark {
    flex: 0 0 auto;
    margin-block: -3px;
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
