<script lang="ts">
  import { Button } from '@kenn-io/kit-ui';
  import type { TimelineEntry, TimelinePerson } from '../../api/generated/models';
  import { defaultExploreURLState, serializeExploreURLState } from '../../explore/state.svelte';

  interface Props {
    entry: TimelineEntry;
    timezone: string;
    onAround: (reference: string) => void;
    onOpenMessage?: (id: number) => void;
    onOpenConversation?: (conversationID: number, messageID?: number) => void;
    onOpenPerson?: (id: number) => void;
    onOpenMeeting?: (messageID: number) => void;
  }

  let {
    entry,
    timezone,
    onAround,
    onOpenMessage,
    onOpenConversation,
    onOpenPerson,
    onOpenMeeting,
  }: Props = $props();

  const text = $derived(
    entry.meeting?.untrusted_text
    ?? entry.burst?.untrusted_text
    ?? entry.message?.untrusted_text
    ?? entry.loop?.untrusted_text
    ?? entry.note?.untrusted_text,
  );
  const people = $derived<TimelinePerson[]>(
    entry.meeting?.attendees
    ?? entry.burst?.people
    ?? entry.message?.people
    ?? (entry.loop ? [entry.loop.person] : []),
  );
  const messageID = $derived(safeID(entry.open?.find((open) => open.tool === 'get_message')?.args.id));
  const conversationID = $derived(safeID(entry.open?.find((open) => open.tool === 'list_messages')?.args.conversation_id));
  const transcriptID = $derived(
    entry.kind === 'meeting'
      ? safeID(entry.meeting?.linked_transcript_ids?.[0]) ?? messageID
      : undefined,
  );
  const calendarMessageID = $derived(
    entry.kind === 'meeting'
      ? messageIDFromEventRef(entry.open?.find((open) => open.tool === 'get_meeting_record')?.args.ref)
        ?? messageIDFromEventRef(entry.ref)
      : undefined,
  );
  const anchorMessageID = $derived(messageID ?? safeID(entry.burst?.anchor_message_id));
  const allDayDate = $derived.by(() => {
    if (entry.meeting?.all_day !== true) return undefined;
    const raw = entry.meeting.start_date || entry.meeting.start || entry.time;
    const match = /^(\d{4}-\d{2}-\d{2})/.exec(raw);
    return match ? match[1] : undefined;
  });

  function safeID(value: unknown): number | undefined {
    return typeof value === 'number' && Number.isSafeInteger(value) && value > 0 ? value : undefined;
  }

  function messageIDFromEventRef(value: unknown): number | undefined {
    if (typeof value !== 'string') return undefined;
    const match = /^evt:(\d+)(?:@|$)/.exec(value);
    return match ? safeID(Number(match[1])) : undefined;
  }

  function navigate(event: MouseEvent, action: (() => void) | undefined): void {
    if (!action || event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
    event.preventDefault();
    action();
  }

  function personHref(id: number): string {
    return `/${serializeExploreURLState({
      ...defaultExploreURLState,
      workspace: 'relationships',
      directoryPersonID: id,
    })}`;
  }

  function conversationHref(id: number, anchorID: number | undefined = undefined): string {
    return `/${serializeExploreURLState({
      ...defaultExploreURLState,
      workspace: 'everything',
      selectedRow: `conversation:${id}`,
      conversationAnchor: anchorID ? String(anchorID) : null,
    })}`;
  }

  function civilDateLabel(dateOnly: string): string {
    const date = new Date(`${dateOnly}T00:00:00Z`);
    if (Number.isNaN(date.getTime())) return dateOnly;
    try {
      return new Intl.DateTimeFormat(undefined, { timeZone: 'UTC', dateStyle: 'medium' }).format(date);
    } catch {
      return dateOnly;
    }
  }

  function timeLabel(value: string, dateOnly = false): string {
    const date = new Date(value);
    if (Number.isNaN(date.getTime())) return '';
    try {
      return new Intl.DateTimeFormat(
        undefined,
        dateOnly ? { timeZone: timezone, dateStyle: 'medium' } : { timeZone: timezone, dateStyle: 'medium', timeStyle: 'short' },
      ).format(date);
    } catch {
      return value;
    }
  }
</script>

<article class:anchor={entry.anchor} aria-label={entry.hidden_text ? 'Timeline entry with hidden text' : `${entry.kind} ${entry.ref}`}>
  {#if entry.hidden_text}
    <p class="hidden-warning">Hidden text. Open the original message to inspect.</p>
  {:else}
    <header>
      <span class="kind">{entry.anchor ? '◀ ' : ''}{entry.kind}</span>
      {#if allDayDate}
        <time datetime={allDayDate}>{civilDateLabel(allDayDate)}</time>
      {:else if entry.time}
        <time datetime={entry.time}>{timeLabel(entry.time)}</time>
      {/if}
      {#if entry.meeting?.all_day}<span>All day</span>{/if}
      {#if entry.meeting?.linked_transcript_ids?.length}
        <span>{entry.meeting.linked_transcript_ids.length} {entry.meeting.linked_transcript_ids.length === 1 ? 'transcript' : 'transcripts'}</span>
      {/if}
      <span class="ref">{entry.ref}</span>
    </header>
    {#if text?.text}<p class="preview">{text.text}</p>{/if}
    {#if entry.burst}
      <p class="detail">
        {entry.burst.channel} · {entry.burst.inbound} received · {entry.burst.outbound} sent
      </p>
    {/if}
    {#if entry.message}
      <p class="detail">{entry.message.channel} · {entry.message.direction}</p>
    {/if}
    {#if entry.loop}
      <p class="detail">
        {entry.loop.kind === 'reply_owed' ? 'Reply owed' : 'Awaiting reply'} · {entry.loop.channel} · since {timeLabel(entry.loop.owed_since, true)}
      </p>
    {/if}
    {#if entry.note?.author}
      <p class="detail">{entry.note.author}</p>
    {/if}
    {#if people.length}
      <ul class="people" aria-label="People">
        {#each people as person, index (`${person.person_id ?? person.participant_id ?? person.name}:${index}`)}
          <li>
            {#if safeID(person.person_id)}
              <a
                href={personHref(person.person_id!)}
                onclick={(event) => navigate(event, onOpenPerson ? () => onOpenPerson!(person.person_id!) : undefined)}
              >{person.name || person.address || 'Unnamed person'}</a>
            {:else}
              <span>{person.name || person.address || 'Unnamed person'}</span>
            {/if}
          </li>
        {/each}
      </ul>
    {/if}
  {/if}
  <div class="actions">
    <nav aria-label="Open entry">
      {#if transcriptID}
        <a
          href={`/messages/${transcriptID}`}
          onclick={(event) => navigate(event, onOpenMeeting ? () => onOpenMeeting!(transcriptID!) : undefined)}
        >Open meeting</a>
      {:else if messageID}
        <a
          href={`/messages/${messageID}`}
          onclick={(event) => navigate(event, onOpenMessage ? () => onOpenMessage!(messageID!) : undefined)}
        >Open message</a>
      {:else if calendarMessageID}
        <a
          href={`/messages/${calendarMessageID}`}
          onclick={(event) => navigate(event, onOpenMessage ? () => onOpenMessage!(calendarMessageID!) : undefined)}
        >Open original message</a>
      {/if}
      {#if conversationID}
        <a
          href={conversationHref(conversationID, anchorMessageID)}
          onclick={(event) => navigate(event, onOpenConversation ? () => onOpenConversation!(conversationID!, anchorMessageID) : undefined)}
        >Open conversation</a>
      {/if}
    </nav>
    {#if entry.anchor_ref}
      <Button label="Around" surface="soft" size="sm" onclick={() => onAround(entry.anchor_ref)} />
    {/if}
  </div>
</article>

<style>
  article {
    padding: var(--space-3);
    border-bottom: 1px solid var(--border-muted);
  }
  article.anchor {
    border-left: 3px solid var(--text-primary);
    border-start-start-radius: 0;
    border-end-start-radius: 0;
  }
  header, .actions, nav, .people, .people li {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-2);
  }
  header, .detail, .ref {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }
  .kind {
    text-transform: capitalize;
    font-weight: 600;
  }
  .preview {
    white-space: pre-wrap;
    overflow-wrap: anywhere;
    margin: var(--space-2) 0;
  }
  .people {
    list-style: none;
    padding: 0;
    margin: var(--space-2) 0;
  }
  .actions {
    margin-top: var(--space-2);
  }
  .hidden-warning {
    color: var(--text-muted);
    margin: 0;
  }
</style>
