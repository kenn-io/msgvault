<script lang="ts">
  import type { ArchiveMessageDetail } from '../../archive/types';
  import { bubbleText } from './chat-thread';

  /** Names the message a reply answers; without a target, it is outside the loaded window. */
  let { target, thread = false }: { target?: ArchiveMessageDetail; thread?: boolean } = $props();

  const label = $derived.by(() => {
    // Slack records the thread's first message, not the one answered.
    if (!target) return thread ? 'in thread' : 'replying to an earlier message';
    const name = target.sender.replace(/\s*<[^<>]*>\s*$/, '').trim() || target.sender.trim() || 'Unknown sender';
    const text = bubbleText(target.snippet, target).trim() || target.attachments[0]?.filename;
    return `${thread ? 'in thread' : 'replying to'} ${name}${text ? `: ${text}` : ''}`;
  });
</script>

<span class="reply-quote"><span aria-hidden="true">↳</span> {label}</span>

<style>
  .reply-quote {
    display: -webkit-box;
    overflow: hidden;
    margin-bottom: 4px;
    padding-left: var(--space-2);
    border-left: 2px solid var(--text-muted);
    border-radius: 0;
    color: var(--text-secondary);
    font-size: var(--font-size-xs);
    overflow-wrap: anywhere;
    -webkit-box-orient: vertical;
    -webkit-line-clamp: 2;
    line-clamp: 2;
  }
</style>
