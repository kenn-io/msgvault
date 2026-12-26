<script lang="ts">
  import type { ArchiveMessageDetail } from '../../archive/types';
  import { bubbleText } from './chat-thread';

  /** Names the message a reply answers, or its thread's first; without a target, that is outside the loaded window. */
  let { target, thread = false }: { target?: ArchiveMessageDetail; thread?: boolean } = $props();

  const label = $derived.by(() => {
    if (!target) return { who: thread ? 'in thread' : 'replying to an earlier message' };
    const name = target.sender.replace(/\s*<[^<>]*>\s*$/, '').trim() || target.sender.trim() || 'Unknown sender';
    const text = bubbleText(target.snippet, target).trim() || target.attachments[0]?.filename;
    return { who: `${thread ? 'in thread' : 'replying to'} ${name}${text ? ':' : ''}`, text };
  });
</script>

<span class="reply-quote">
  <span class="line"><span aria-hidden="true">↳</span> {label.who}</span>
  {#if label.text}<span class="line">{label.text}</span>{/if}
</span>

<style>
  .reply-quote {
    display: block;
    margin-bottom: 4px;
    padding-left: var(--space-2);
    border-left: 2px solid var(--text-muted);
    border-radius: 0;
    color: var(--text-secondary);
    font-size: var(--font-size-xs);
  }

  .line {
    display: block;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
</style>
