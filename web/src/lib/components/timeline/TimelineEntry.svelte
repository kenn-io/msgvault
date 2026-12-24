<script lang="ts">
  import { Button } from '@kenn-io/kit-ui';
  import type { TimelineEntry, TimelinePerson } from '../../api/generated/models';
  import { channelLabel } from '../../directory/labels';
  import { defaultExploreURLState, serializeExploreURLState } from '../../explore/state.svelte';
  import { allDayLastDate, civilDateLabel, clock, clockRange, dateLabel, localDate } from '../../timeline/format';

  const PEOPLE_SHOWN = 3;

  interface Props {
    entry: TimelineEntry;
    timezone: string;
    /** The daemon's clock, so dates in the current year omit it. */
    now: string;
    /** Rows under a day heading show the time alone. */
    showDate?: boolean;
    onAround: (reference: string) => void;
    onOpenMessage?: (id: number) => void;
    onOpenConversation?: (conversationID: number, messageID?: number) => void;
    onOpenPerson?: (id: number) => void;
    onOpenMeeting?: (messageID: number) => void;
  }

  let {
    entry,
    timezone,
    now,
    showDate = false,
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
  const title = $derived.by(() => {
    if (entry.hidden_text) return 'Hidden text';
    const body = text?.text.trim() ? `${text.text}${text.truncated ? '…' : ''}` : '';
    return body || (entry.meeting ? '(no title)' : entry.note ? '' : '(no subject)');
  });
  const people = $derived<TimelinePerson[]>(
    entry.hidden_text
      ? []
      : entry.meeting?.attendees
        ?? entry.burst?.people
        ?? entry.message?.people
        ?? (entry.loop ? [entry.loop.person] : []),
  );
  const messageID = $derived(safeID(entry.open?.find((open) => open.tool === 'get_message')?.args.id));
  const conversationID = $derived(safeID(entry.open?.find((open) => open.tool === 'list_messages')?.args.conversation_id));
  const transcriptIDs = $derived(
    entry.kind === 'meeting'
      ? (entry.meeting?.linked_transcript_ids ?? []).flatMap((id) => safeID(id) ?? [])
      : [],
  );
  const calendarMessageID = $derived(
    entry.kind === 'meeting'
      ? messageIDFromEventRef(entry.open?.find((open) => open.tool === 'get_meeting_record')?.args.ref)
        ?? messageIDFromEventRef(entry.ref)
      : undefined,
  );
  const anchorMessageID = $derived(messageID ?? safeID(entry.burst?.anchor_message_id));
  // What the title opens: a meeting's transcript, the message, or the conversation.
  const primary = $derived.by((): { href: string; open?: () => void; conversation?: boolean } | undefined => {
    const transcriptID = entry.kind === 'meeting' ? transcriptIDs[0] ?? messageID : undefined;
    if (transcriptID) return { href: `/messages/${transcriptID}`, open: onOpenMeeting && (() => onOpenMeeting(transcriptID)) };
    const id = messageID ?? calendarMessageID;
    if (id) return { href: `/messages/${id}`, open: onOpenMessage && (() => onOpenMessage(id)) };
    if (conversationID) {
      return {
        href: conversationHref(conversationID, anchorMessageID),
        open: onOpenConversation && (() => onOpenConversation(conversationID, anchorMessageID)),
        conversation: true,
      };
    }
    return undefined;
  });
  const currentYear = $derived(localDate(now, timezone).slice(0, 4));
  const when = $derived.by((): { date?: string; clock?: string; datetime: string } | undefined => {
    if (entry.loop) return { date: dateLabel(entry.loop.owed_since, timezone, now), datetime: entry.loop.owed_since };
    const meeting = entry.meeting;
    if (meeting?.all_day) {
      // An all-day meeting belongs to its calendar date in every time zone.
      const start = /^\d{4}-\d{2}-\d{2}/.exec(meeting.start_date || meeting.start || entry.time)?.[0] ?? '';
      const last = allDayLastDate(start, meeting.end_date);
      const date = last > start
        ? `${civilDateLabel(start, currentYear)} – ${civilDateLabel(last, currentYear)}`
        : showDate ? civilDateLabel(start, currentYear) : undefined;
      return { date, clock: 'All day', datetime: start };
    }
    if (entry.note) {
      return showDate ? { date: dateLabel(entry.time, timezone, now), datetime: entry.time } : undefined;
    }
    if (!entry.time) return undefined;
    return {
      date: showDate ? dateLabel(entry.time, timezone, now) : undefined,
      clock: meeting ? clockRange(meeting.start || entry.time, meeting.end, timezone) : clock(entry.time, timezone),
      datetime: entry.time,
    };
  });
  const details = $derived.by(() => {
    const parts: string[] = [];
    if (entry.meeting?.event_type === 'focusTime') parts.push('Focus time');
    if (entry.meeting?.status?.toLowerCase() === 'cancelled') parts.push('Cancelled');
    const chat = entry.burst?.conversation_title ?? entry.message?.conversation_title;
    if (chat && !entry.hidden_text) parts.push(chat);
    if (entry.burst) {
      parts.push(channelLabel(entry.burst.channel));
      if (entry.burst.inbound > 0) parts.push(`${entry.burst.inbound} received`);
      if (entry.burst.outbound > 0) parts.push(`${entry.burst.outbound} sent`);
    }
    if (entry.message) {
      parts.push(channelLabel(entry.message.channel));
      if (entry.message.direction === 'inbound') parts.push('Received');
      else if (entry.message.direction === 'outbound') parts.push('Sent');
    }
    if (entry.loop) {
      parts.push(entry.loop.kind === 'reply_owed' ? 'Waiting on you' : 'Waiting on them');
      parts.push(channelLabel(entry.loop.channel));
    }
    if (entry.note?.author && !entry.hidden_text) parts.push(entry.note.author);
    return parts;
  });

  function safeID(value: unknown): number | undefined {
    return typeof value === 'number' && Number.isSafeInteger(value) && value > 0 ? value : undefined;
  }

  function messageIDFromEventRef(value: unknown): number | undefined {
    if (typeof value !== 'string') return undefined;
    const match = /^evt:(\d+)(?:@|$)/.exec(value);
    return match ? safeID(Number(match[1])) : undefined;
  }

  // A modified click keeps the browser's own behavior, such as opening a new tab.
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

  function personName(person: TimelinePerson): string {
    return person.name || person.address || 'Unnamed person';
  }
</script>

<li class="entry" class:anchor={entry.anchor} data-timeline-row data-anchor={entry.anchor ? '' : undefined} aria-current={entry.anchor ? 'true' : undefined}>
  <div class="when">
    {#if when}
      <time datetime={when.datetime}>
        {#if when.date}<span class="date">{when.date}</span>{/if}
        {#if when.clock}<span class="clock">{when.clock}</span>{/if}
      </time>
    {/if}
  </div>
  <div class="main">
    {#if primary}
      <a class="title" class:hidden-text={entry.hidden_text} data-row-focus href={primary.href} onclick={(event) => navigate(event, primary.open)}>{title}</a>
    {:else}
      <span class="title" class:hidden-text={entry.hidden_text} data-row-focus tabindex="-1">{title}</span>
    {/if}
    {#if details.length || people.length}
      <p class="meta">
        {details.join(' · ')}{#if details.length && people.length}{' · '}{/if}{#each people.slice(0, PEOPLE_SHOWN) as person, index (`${person.person_id ?? person.participant_id ?? person.name}:${index}`)}{@const personID = safeID(person.person_id)}{#if index > 0}{', '}{/if}{#if personID}<a href={personHref(personID)} onclick={(event) => navigate(event, onOpenPerson && (() => onOpenPerson(personID)))}>{personName(person)}</a>{:else}{personName(person)}{/if}{/each}{#if people.length > PEOPLE_SHOWN}{` +${people.length - PEOPLE_SHOWN}`}{/if}
      </p>
    {/if}
  </div>
  <div class="actions">
    {#each transcriptIDs.slice(1) as transcriptID, index (transcriptID)}
      <a href={`/messages/${transcriptID}`} onclick={(event) => navigate(event, onOpenMeeting && (() => onOpenMeeting(transcriptID)))}>Transcript {index + 2}</a>
    {/each}
    {#if conversationID && !primary?.conversation}
      <a
        href={conversationHref(conversationID, anchorMessageID)}
        onclick={(event) => navigate(event, onOpenConversation && (() => onOpenConversation(conversationID, anchorMessageID)))}
      >Conversation</a>
    {/if}
    {#if entry.anchor_ref}
      <span data-around><Button label="Around" class="text-action" onclick={() => onAround(entry.anchor_ref)} /></span>
    {/if}
  </div>
</li>

<style>
  /* A fixed time column, then the title over its Meta line, then the row's text actions. */
  .entry {
    position: relative;
    display: grid;
    grid-template-columns: var(--timeline-time-column, 7.5rem) minmax(0, 1fr) auto;
    align-items: baseline;
    gap: 0 var(--space-group);
    padding: var(--row-pad-y) 0;
    border-top: 1px solid var(--border-muted);
    font-size: var(--type-body-size);
    line-height: var(--type-body-line);
  }
  .entry:first-child { border-top: 0; }
  /* The entry an Around view is centered on carries a bar in the gutter, so its text stays on the column. */
  .entry.anchor::before {
    content: '';
    position: absolute;
    inset-block: 0;
    left: calc(-1 * var(--space-group));
    width: 2px;
    background: var(--accent-blue);
  }
  .when { min-width: 0; color: var(--text-muted); font-size: var(--type-meta-size); line-height: var(--type-body-line); font-variant-numeric: tabular-nums; }
  time { display: grid; }
  .date { color: var(--text-secondary); }
  .main { display: grid; min-width: 0; }
  .title {
    justify-self: start;
    max-width: 100%;
    border-radius: var(--radius-sm);
    color: var(--text-primary);
    font-weight: var(--font-weight-medium, 500);
    text-decoration: none;
    white-space: pre-wrap;
    overflow-wrap: anywhere;
  }
  a.title:hover { text-decoration: underline; }
  .title.hidden-text { color: var(--text-muted); font-weight: inherit; font-style: italic; }
  .title:focus-visible, .meta a:focus-visible, .actions a:focus-visible { outline: var(--focus-ring); outline-offset: 2px; }
  .meta { margin: 0; color: var(--text-muted); font-size: var(--type-meta-size); line-height: var(--type-meta-line); overflow-wrap: anywhere; }
  /* A person's name inside the Meta sentence is underlined, so it reads as a link without relying on color. */
  .meta a { border-radius: var(--radius-sm); color: var(--text-secondary); text-decoration: underline; text-decoration-color: color-mix(in srgb, currentColor 35%, transparent); text-underline-offset: 2px; }
  .meta a:hover { text-decoration-color: currentColor; }
  .actions { display: flex; align-items: baseline; gap: var(--space-box); font-size: var(--type-meta-size); line-height: var(--type-meta-line); white-space: nowrap; }
  .actions a { border-radius: var(--radius-sm); color: var(--link-ink); text-decoration: none; }
  .actions a:hover { text-decoration: underline; }
  [data-around] { display: inline-flex; }

  /* In a narrow pane the row stacks: the time on one line, the title and Meta, then the actions. */
  @container timeline (max-width: 34rem) {
    .entry { grid-template-columns: minmax(0, 1fr); }
    time { display: flex; gap: var(--space-2); }
  }
</style>
