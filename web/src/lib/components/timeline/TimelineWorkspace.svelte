<script lang="ts">
  import { Button, DatePicker, EmptyState, IconButton, NumberInput, overlayScrollbars, PageHeader, SearchInput, Spinner, Tabs, TextInput } from '@kenn-io/kit-ui';
  import ChevronLeft from '@lucide/svelte/icons/chevron-left';
  import ChevronRight from '@lucide/svelte/icons/chevron-right';
  import { onDestroy, onMount, tick, untrack } from 'svelte';
  import type { TimelineDay, TimelineEntry } from '../../api/generated/models';
  import { channelLabel } from '../../directory/labels';
  import { defaultExploreURLState, serializeExploreURLState } from '../../explore/state.svelte';
  import { NEIGHBOR_MAX, type TimelineController, type TimelineTab } from '../../timeline/controller.svelte';
  import { REBUILD_MESSAGE } from '../../timeline/api';
  import { browserTimeZone, civilDateLabel, dateLabel, dateTimeLabel, dayHeading, localDate, timeZoneName, windowLabel } from '../../timeline/format';
  import { bufferedCallback } from '../../util/buffered-callback';
  import EmptyLine from '../common/EmptyLine.svelte';
  import InlineNotice from '../common/InlineNotice.svelte';
  import DetailSection from '../people/DetailSection.svelte';
  import TimelineEntryView from './TimelineEntry.svelte';

  const PEOPLE_SEARCH_DEBOUNCE_MS = 250;
  // A date in a message stays on one line, so a phone never breaks 2026-12-15 after a hyphen.
  const DATE_TEXT = /(\d{4}-\d{2}-\d{2}|YYYY-MM-DD)/;
  const OMITTED_SECTIONS: Record<string, string> = {
    meetings: 'meetings',
    upcoming: 'upcoming meetings',
    open_loops: 'open loops',
    notes: 'notes',
  };

  interface Props {
    controller: TimelineController;
    onOpenMessage?: (id: number) => void;
    onOpenConversation?: (conversationID: number, messageID?: number) => void;
    onOpenPerson?: (id: number) => void;
    onOpenMeeting?: (messageID: number) => void;
  }

  let {
    controller,
    onOpenMessage,
    onOpenConversation,
    onOpenPerson,
    onOpenMeeting,
  }: Props = $props();

  const tabs: { id: TimelineTab; label: string }[] = [
    { id: 'day', label: 'Day' },
    { id: 'person', label: 'Person' },
    { id: 'around', label: 'Around' },
  ];
  const navigation = $derived({ onOpenMessage, onOpenConversation, onOpenPerson, onOpenMeeting });
  const result = $derived(controller.result);
  const directory = $derived(controller.directory);
  const timezone = $derived(result?.timezone ?? 'UTC');
  const now = $derived(result?.now ?? '');
  const currentYear = $derived(localDate(now, timezone).slice(0, 4));

  let results = $state<HTMLElement>();
  // The picker replaces a loaded person's timeline while the search box is in use.
  let pickerExpanded = $state(false);
  let anchorDraft = $state('');
  $effect(() => { anchorDraft = controller.anchor; });

  const showPicker = $derived(
    controller.tab === 'person' && (pickerExpanded || !controller.personRef || controller.candidates.length > 0),
  );
  const shownDate = $derived(controller.date || (result?.mode === 'day' ? result.window.to : null));
  const days = $derived(result?.days ?? []);
  const hasContent = $derived.by(() => {
    if (!result) return false;
    return days.some(dayHasActivity)
      || (result.history?.length ?? 0) > 0
      || (result.upcoming?.length ?? 0) > 0
      || (result.open_loops?.length ?? 0) > 0
      || Boolean(result.person?.brief?.text)
      || (result.person?.agenda?.length ?? 0) > 0;
  });
  // Meetings a calendar series could not produce are absent, not known to be none.
  const meetingsMissing = $derived((result?.calendar_warnings?.length ?? 0) > 0);
  const emptyTitle = $derived(meetingsMissing || result?.activity_uninitialized ? 'No activity to show' : 'No activity');
  const notices = $derived.by(() => {
    if (!result) return [];
    const lines: string[] = [];
    if (result.loops_incomplete) lines.push("Some messages haven't been checked for open loops yet.");
    const unreadable = result.loops_skipped_unparseable ?? 0;
    if (unreadable > 0) {
      lines.push(`${unreadable === 1 ? '1 message' : `${unreadable} messages`} could not be read, so a reply in ${unreadable === 1 ? 'it' : 'one'} may have settled a loop listed here.`);
    }
    const warnings = result.calendar_warnings?.length ?? 0;
    if (warnings > 0) {
      lines.push(`${warnings === 1 ? '1 recurring calendar event' : `${warnings} recurring calendar events`} couldn't be expanded, so meetings may be missing.`);
    }
    if (result.activity_uninitialized) lines.push('Conversations will appear when activity has been indexed.');
    if (result.omitted_sections?.length) {
      lines.push(`This access doesn't include ${result.omitted_sections.map((key) => OMITTED_SECTIONS[key] ?? key.replaceAll('_', ' ')).join(', ')}.`);
    }
    if (result.truncated) lines.push('Some sections reached their limit, so not everything is shown.');
    return lines;
  });
  const calendarDetails = $derived(
    (result?.calendar_warnings ?? []).map((warning) => `${warning.ref}: ${warning.reason}`).join('\n') || undefined,
  );
  const noticeTone = $derived(
    meetingsMissing || result?.activity_uninitialized || (result?.loops_skipped_unparseable ?? 0) > 0 ? 'warning' : 'info',
  );
  const personSummary = $derived.by(() => {
    const person = result?.person;
    if (!person) return '';
    // Keep-in-touch due dates are UTC days, as in People.
    const due = person.cadence_due_at ? civilDateLabel(person.cadence_due_at.slice(0, 10), currentYear) : '';
    const cadence = person.cadence_status === 'overdue'
      ? due ? `Overdue since ${due}` : 'Overdue'
      : person.cadence_status === 'ok' && due ? `Due ${due}` : '';
    return [
      person.address,
      person.interaction_count ? `${person.interaction_count.toLocaleString()} ${person.interaction_count === 1 ? 'interaction' : 'interactions'}` : '',
      person.inferred_channel ? `Mostly ${channelLabel(person.inferred_channel).toLowerCase()}` : '',
      person.last_contact_at ? `Last contact ${dateLabel(person.last_contact_at, timezone, now)}` : '',
      cadence,
    ].filter(Boolean).join(' · ');
  });
  // Times read in the archive's zone. Where that is not the browser's zone, the page says so,
  // because an unlabeled time reads as local.
  const zoneNote = $derived.by(() => {
    if (!result || result.timezone === browserTimeZone()) return '';
    const name = timeZoneName(result.timezone, result.now);
    return result.timezone_is_default
      ? `Times are in ${name}, the default. Set [activity].timezone to change it.`
      : `Times are in ${name}.`;
  });
  const aroundHeading = $derived.by(() => {
    if (result?.mode !== 'anchor' || !result.anchor) return 'Around';
    const centered = result.history?.find((entry) => entry.anchor)?.meeting;
    if (centered?.all_day && centered.start_date) return `Around ${civilDateLabel(centered.start_date, currentYear)}`;
    if (result.anchor.kind === 'date') return `Around ${civilDateLabel(result.anchor.ref, currentYear)}`;
    return `Around ${dateTimeLabel(result.anchor.time, timezone, now)}`;
  });

  const searchPeople = bufferedCallback((query: string) => void controller.searchPeople(query), PEOPLE_SEARCH_DEBOUNCE_MS);

  onMount(() => { void controller.applyURLState(controller.urlState()); });
  const awaitingIndex = () => controller.error === REBUILD_MESSAGE || controller.result?.activity_pending || controller.result?.activity_uninitialized;
  $effect(() => {
    const timer = setInterval(() => { if (!document.hidden && !controller.loading && !controller.candidates.length && (controller.result || controller.error || awaitingIndex())) void controller.reload(); }, awaitingIndex() ? 10_000 : 60_000);
    return () => clearInterval(timer);
  });
  onDestroy(() => {
    searchPeople.cancel();
    controller.cancel();
  });
  $effect(() => { if (showPicker) untrack(() => controller.ensurePeople()); });

  // An Around view opens on the entry it is centered on.
  // A reread of the same view leaves the scroll and focus where the reader put them.
  let centeredOn: unknown;
  $effect(() => {
    const loaded = result;
    const view = loaded?.anchor ? untrack(() => `${loaded.anchor!.ref} ${controller.before} ${controller.after} ${loaded.history?.some((entry) => entry.anchor)}`) : loaded;
    if (view === centeredOn) return;
    centeredOn = view;
    if (loaded?.mode !== 'anchor') return;
    void tick().then(() => {
      const row = results?.querySelector<HTMLElement>('[data-anchor]');
      if (!row) return;
      row.scrollIntoView({ block: 'center' });
      // Typing in Before or After reruns the view; the caret stays where it is.
      if (!editableTarget(document.activeElement)) row.querySelector<HTMLElement>('[data-row-focus]')?.focus({ preventScroll: true });
    });
  });

  function dayHasActivity(day: TimelineDay): boolean {
    return (day.meetings?.length ?? 0) + (day.bursts?.length ?? 0) + (day.notes?.length ?? 0) > 0;
  }

  function personHref(id: number): string {
    return `/${serializeExploreURLState({ ...defaultExploreURLState, workspace: 'relationships', directoryPersonID: id })}`;
  }

  function onTabChange(id: string): void {
    if (id !== 'day' && id !== 'person' && id !== 'around') return;
    pickerExpanded = false;
    controller.selectTab(id);
  }

  function typePerson(value: string): void {
    controller.personQuery = value;
    controller.candidates = [];
    pickerExpanded = true;
    searchPeople(value);
  }

  function choosePerson(reference: string): void {
    searchPeople.cancel();
    pickerExpanded = false;
    controller.showPerson(reference);
  }

  // A person picked from the list replaces the search that found them.
  function pickPerson(choose: () => void): void {
    searchPeople.cancel();
    pickerExpanded = false;
    controller.personQuery = '';
    choose();
  }

  // Clearing the search returns to the person already on screen.
  function closePicker(): void {
    if (controller.personRef) pickerExpanded = false;
  }

  function personKeydown(event: KeyboardEvent): void {
    if (event.key === 'Enter' && controller.personQuery.trim()) {
      event.preventDefault();
      choosePerson(controller.personQuery);
    } else if (event.key === 'Escape' && pickerExpanded && controller.personRef) {
      event.preventDefault();
      closePicker();
    }
  }

  function applyAnchor(): void {
    if (anchorDraft.trim() && anchorDraft.trim() !== controller.anchor) controller.showAround(anchorDraft);
  }

  function setNeighbors(before: number | null, after: number | null): void {
    const valid = (value: number | null): value is number =>
      value !== null && Number.isInteger(value) && value >= 0 && value <= NEIGHBOR_MAX;
    if (valid(before) && valid(after)) controller.setNeighbors(before, after);
  }

  function editableTarget(target: EventTarget | null): boolean {
    return target instanceof Element
      && Boolean(target.closest('input, textarea, select, [contenteditable]:not([contenteditable="false"])'));
  }

  function rowTargets(): HTMLElement[] {
    return Array.from(results?.querySelectorAll<HTMLElement>('[data-row-focus]') ?? []);
  }

  function focusRow(targets: HTMLElement[], index: number): void {
    const target = targets[Math.max(0, Math.min(targets.length - 1, index))];
    target?.focus({ preventScroll: true });
    target?.closest('[data-timeline-row]')?.scrollIntoView({ block: 'nearest' });
  }

  // j and k move between rows, Enter opens the focused row, and a shows activity around it.
  function handleKeydown(event: KeyboardEvent): void {
    if (editableTarget(event.target) || event.metaKey || event.ctrlKey || event.altKey) return;
    const targets = rowTargets();
    if (targets.length === 0) return;
    const active = document.activeElement?.closest('[data-timeline-row]');
    const current = active ? targets.findIndex((target) => active.contains(target)) : -1;
    if (event.key === 'j' || event.key === 'ArrowDown') focusRow(targets, current + 1);
    else if (event.key === 'k' || event.key === 'ArrowUp') focusRow(targets, current < 0 ? 0 : current - 1);
    else if (event.key === 'Home') focusRow(targets, 0);
    else if (event.key === 'End') focusRow(targets, targets.length - 1);
    else if (event.key === 'a' && !event.shiftKey && current >= 0) active?.querySelector<HTMLElement>('[data-around] button')?.click();
    else if (event.key === 'Enter' && current >= 0 && !(event.target instanceof Element && event.target.closest('a, button'))) targets[current]!.click();
    else return;
    event.preventDefault();
    event.stopPropagation();
  }
</script>

<main class="timeline" aria-label="Timeline">
  <div class="heading">
    <PageHeader title="Timeline" />
    <Tabs {tabs} value={controller.tab} ariaLabel="Timeline view" onchange={onTabChange} />
  </div>

  <div class="controls">
    {#if controller.tab === 'day'}
      <IconButton ariaLabel="Previous day" onclick={() => controller.stepDay(-1)}><ChevronLeft size={14} aria-hidden="true" /></IconButton>
      <DatePicker value={shownDate} ariaLabel="Date" onchange={(date) => controller.showDate(date)} />
      <IconButton ariaLabel="Next day" onclick={() => controller.stepDay(1)}><ChevronRight size={14} aria-hidden="true" /></IconButton>
      <Button label="Today" onclick={() => controller.showToday()} />
    {:else if controller.tab === 'person'}
      <div class="person-search">
        <SearchInput
          block
          ariaLabel="Find a person"
          placeholder="Name or email"
          value={controller.personQuery}
          oninput={typePerson}
          onkeydown={personKeydown}
          onclear={closePicker}
        />
      </div>
    {:else}
      <form class="around" onsubmit={(event) => { event.preventDefault(); applyAnchor(); }}>
        <label class="field anchor-field">
          <span>Around</span>
          <span class="anchor"><TextInput block bind:value={anchorDraft} placeholder="Date, like 2026-10-22" onchange={applyAnchor} /></span>
        </label>
        <label class="field">
          <span>Before</span>
          <span class="neighbors"><NumberInput block min={0} max={NEIGHBOR_MAX} step={1} required value={controller.before} oninput={(value) => setNeighbors(value, controller.after)} /></span>
        </label>
        <label class="field">
          <span>After</span>
          <span class="neighbors"><NumberInput block min={0} max={NEIGHBOR_MAX} step={1} required value={controller.after} oninput={(value) => setNeighbors(controller.before, value)} /></span>
        </label>
      </form>
    {/if}
    {#if controller.loading && result}<span class="busy"><Spinner size={14} label="Loading timeline" /></span>{/if}
  </div>

  <div class="body" {@attach overlayScrollbars({ axis: 'y' })}>
    <div class="content">
      {#if showPicker}
        {@render picker()}
      {:else if result}
        <!-- svelte-ignore a11y_no_static_element_interactions -- Row keys reach the focused row's own link and button. -->
        <div class="results" aria-busy={controller.loading} data-timeline-rows tabindex="-1" bind:this={results} onkeydown={handleKeydown}>
          {#if controller.error}
            <InlineNotice message="Couldn't refresh the timeline." details={controller.error} actionLabel="Retry" onaction={() => void controller.reload()} />
          {/if}
          {#if notices.length}
            <InlineNotice
              tone={noticeTone}
              message={notices[0]!}
              details={calendarDetails}
              actions={result.loops_incomplete ? [{ label: 'Check more', onclick: () => void controller.reload(), disabled: controller.loading }] : undefined}
            >
              {#each notices.slice(1) as line (line)}<p class="notice-line">{line}</p>{/each}
            </InlineNotice>
          {/if}

          {#if result.mode === 'relationship' && result.person}
            <header class="result-head">
              <h2>
                {#if result.person.person_id}
                  <a
                    href={personHref(result.person.person_id)}
                    onclick={(event) => {
                      if (!onOpenPerson || event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
                      event.preventDefault();
                      onOpenPerson(result.person!.person_id!);
                    }}
                  >{result.person.name}</a>
                {:else}{result.person.name}{/if}
              </h2>
              {#if personSummary}<p class="summary">{personSummary}</p>{/if}
              {#if zoneNote}<p class="summary">{zoneNote}</p>{/if}
            </header>
          {:else if result.mode === 'anchor'}
            <header class="result-head">
              <h2>{aroundHeading}</h2>
              {#if zoneNote}<p class="summary">{zoneNote}</p>{/if}
            </header>
          {:else}
            <h2 class="kit-sr-only">{windowLabel(result.window.from, result.window.to)}</h2>
            {#if zoneNote}<p class="summary">{zoneNote}</p>{/if}
          {/if}

          {#if !hasContent}
            <EmptyState title={emptyTitle} />
          {:else}
            {#if result.person?.brief?.text}
              <DetailSection title="Brief"><p class="prose">{result.person.brief.text}{result.person.brief.truncated ? '…' : ''}</p></DetailSection>
            {/if}
            {#if result.person?.agenda?.length}
              <DetailSection title="Agenda">
                <ul class="agenda">
                  {#each result.person.agenda as item, index (index)}<li class="prose">{item}</li>{/each}
                </ul>
              </DetailSection>
            {/if}
            {#if result.open_loops?.length}
              <DetailSection title="Open loops">{@render rows(result.open_loops, true)}</DetailSection>
            {/if}
            {#if result.upcoming?.length}
              <DetailSection title="Upcoming">{@render rows(result.upcoming, true)}</DetailSection>
            {/if}
            {#each days as day (day.date)}
              <DetailSection title={dayHeading(day.date, currentYear)}>
                {#if dayHasActivity(day)}
                  <div class="groups">
                    {@render group('Meetings', day.meetings)}
                    {@render group('Conversations', day.bursts)}
                    {@render group('Notes', day.notes)}
                  </div>
                {:else}
                  <EmptyLine message={emptyTitle} />
                {/if}
              </DetailSection>
            {/each}
            {#if result.history?.length}
              {#if result.mode === 'anchor'}
                {@render rows(result.history, true)}
              {:else}
                <DetailSection title={result.mode === 'day' ? 'Older activity' : 'Activity'}>{@render rows(result.history, true)}</DetailSection>
              {/if}
            {/if}
          {/if}
        </div>
      {:else if controller.loading}
        <p class="state" role="status"><span aria-hidden="true"><Spinner size={14} label="" /></span> Loading timeline…</p>
      {:else if controller.error}
        <EmptyState class="load-error" title="Can't load the timeline">
          <p class="error-text">{#each controller.error.split(DATE_TEXT) as part, i (i)}{#if i % 2}<span class="date">{part}</span>{:else}{part}{/if}{/each}</p>
          <Button label="Retry" onclick={() => void controller.reload()} />
        </EmptyState>
      {:else if controller.tab === 'around'}
        <EmptyState title="No date or entry chosen" />
      {/if}
    </div>
  </div>
</main>

{#snippet rows(entries: TimelineEntry[], showDate: boolean)}
  <ul class="rows">
    {#each entries as entry, index (`${entry.kind}:${entry.ref}:${entry.anchor_ref}:${index}`)}
      <TimelineEntryView {entry} {timezone} {now} {showDate} onAround={(reference) => controller.showAround(reference)} {...navigation} />
    {/each}
  </ul>
{/snippet}

{#snippet group(title: string, entries: TimelineEntry[] | undefined)}
  {#if entries?.length}
    <div class="group">
      <h4>{title}</h4>
      {@render rows(entries, false)}
    </div>
  {/if}
{/snippet}

{#snippet picker()}
  <section class="picker" aria-label="People">
    {#if controller.candidates.length}
      <p class="picker-note">More than one match</p>
      <ul>
        {#each controller.candidates as candidate, index (`${candidate.person_id ?? candidate.participant_id ?? candidate.address}:${index}`)}
          <li>
            <button class="kit-control-states" type="button" onclick={() => pickPerson(() => controller.chooseCandidate(candidate))}>
              <span class="person-name">{candidate.display_name || candidate.address}</span>
              {#if candidate.display_name && candidate.address}<span class="person-detail">{candidate.address}</span>{/if}
            </button>
          </li>
        {/each}
      </ul>
    {:else if directory.error}
      <InlineNotice message="Couldn't load people." details={directory.error} actionLabel="Retry" onaction={() => void controller.searchPeople()} />
    {:else if directory.rows.length === 0 && directory.loading}
      <p class="state" role="status"><span aria-hidden="true"><Spinner size={14} label="" /></span> Loading people…</p>
    {:else if directory.rows.length === 0}
      <EmptyState
        title={controller.personQuery.trim() ? 'No saved people match' : 'No saved people yet'}
        description={controller.personQuery.trim() ? 'Press Enter to look through everyone in the archive.' : undefined}
      />
    {:else}
      <ul aria-busy={directory.loading || directory.loadingMore}>
        {#each directory.rows as row (row.id)}
          <li>
            <button class="kit-control-states" type="button" aria-current={result?.person?.person_id === row.id ? 'true' : undefined} onclick={() => pickPerson(() => controller.showPerson(`person:${row.id}`))}>
              <span class="person-name">{row.display_name || 'Unnamed person'}</span>
              {#if row.organizations[0] || row.primary_channel}
                <span class="person-detail">{row.organizations[0] ?? channelLabel(row.primary_channel ?? '')}</span>
              {/if}
            </button>
          </li>
        {/each}
      </ul>
      {#if directory.pageError}
        <div class="page-error" role="alert">
          <span>{directory.pageError}</span>
          {#if directory.pageRecovery === 'reload'}
            <Button size="sm" surface="outline" label="Reload" onclick={() => void directory.reloadFirstPage()} />
          {:else if directory.cursor}
            <Button size="sm" surface="outline" label="Retry" onclick={() => void directory.loadNextPage()} />
          {/if}
        </div>
      {:else if directory.cursor}
        <div class="more">
          <Button label={directory.loadingMore ? 'Loading…' : 'Load more'} surface="soft" size="sm" disabled={directory.loadingMore} onclick={() => void directory.loadNextPage()} />
        </div>
      {/if}
    {/if}
  </section>
{/snippet}

<style>
  /* The title, tabs, and the tab's controls stay put; the results scroll under them at a readable width. */
  .timeline { display: flex; min-height: 0; height: 100%; flex-direction: column; background: var(--bg-canvas); }
  .heading { --page-header-gap: 0px; display: grid; gap: var(--field-gap); padding: var(--space-5) var(--page-gutter) 0; }
  .controls { display: flex; flex-wrap: wrap; align-items: end; gap: var(--control-gap); min-height: var(--control-h); padding: var(--space-group) var(--page-gutter); border-bottom: 1px solid var(--border-muted); }
  .person-search { width: min(100%, 24rem); }
  .around { display: flex; flex-wrap: wrap; align-items: end; gap: var(--control-gap); min-width: 0; }
  .field { display: grid; gap: var(--space-1); color: var(--text-secondary); font-size: var(--type-meta-size); line-height: var(--type-meta-line); }
  /* The anchor gives up width first, so all three fields stay on one line on a phone. */
  .anchor-field { flex: 1 1 9rem; max-width: 14rem; }
  .anchor, .neighbors { display: block; min-width: 0; }
  .neighbors { width: 5.5rem; }
  /* The error reads as the empty state's description: muted, centered, and 380px at most, with the Retry button a step below it. */
  .timeline :global(.load-error .kit-empty-state__actions) { flex-direction: column; align-items: center; gap: calc(var(--space-4) + var(--space-2)); margin-top: 0; }
  .error-text { margin: 0; max-width: 380px; color: var(--text-muted); font-size: var(--font-size-sm); line-height: 1.45; text-wrap: balance; }
  .date { white-space: nowrap; }
  .busy { display: inline-flex; align-items: center; height: var(--control-h); }
  .body { min-height: 0; flex: 1; overflow-y: auto; overflow-wrap: anywhere; }
  .content { box-sizing: border-box; max-width: 56rem; padding: var(--space-pane) var(--page-gutter) var(--space-section); container: timeline / inline-size; }
  .results { display: grid; gap: var(--space-section); min-width: 0; outline: none; transition: opacity 120ms ease-out; }
  .results[aria-busy='true'] { opacity: 0.6; }
  .result-head { display: grid; gap: var(--space-1); min-width: 0; }
  h2 { margin: 0; font-size: var(--type-title-size); line-height: var(--type-title-line); overflow-wrap: anywhere; }
  h2 a { border-radius: var(--radius-sm); color: inherit; text-decoration: none; }
  h2 a:hover { text-decoration: underline; }
  h2 a:focus-visible { outline: var(--focus-ring); outline-offset: 2px; }
  .summary, .notice-line { margin: 0; }
  .summary { color: var(--text-muted); font-size: var(--type-meta-size); line-height: var(--type-meta-line); overflow-wrap: anywhere; }
  .rows, .agenda, .picker ul { margin: 0; padding: 0; list-style: none; }
  .groups { display: grid; gap: var(--space-pane); }
  .group { display: grid; min-width: 0; }
  h4 { margin: 0; color: var(--text-muted); font-size: var(--type-meta-size); font-weight: var(--font-weight-medium, 500); line-height: var(--type-meta-line); }
  .prose { margin: 0; white-space: pre-wrap; overflow-wrap: anywhere; }
  /* The bullets sit inside the text column. */
  .agenda { display: grid; gap: var(--space-2); padding-left: 1.25em; list-style: disc; }
  .state { display: flex; align-items: center; gap: var(--space-2); margin: 0; color: var(--text-muted); font-size: var(--type-meta-size); line-height: var(--type-meta-line); }

  /* One person per row: the name, then the organization or channel at the right. */
  .picker { display: grid; gap: var(--space-group); min-width: 0; }
  .picker-note { margin: 0; color: var(--text-muted); font-size: var(--type-meta-size); line-height: var(--type-meta-line); }
  .picker ul { border: 1px solid var(--border-muted); border-radius: var(--radius-md); overflow: hidden; }
  .picker li + li { border-top: 1px solid var(--border-muted); }
  .picker li button {
    display: flex;
    width: 100%;
    min-height: var(--person-list-item-h, 44px);
    align-items: center;
    justify-content: space-between;
    gap: var(--space-group);
    padding: var(--space-2) var(--space-box);
    border: 0;
    background: var(--bg-surface);
    color: var(--text-primary);
    font: inherit;
    text-align: left;
    cursor: pointer;
  }
  .picker li button:hover { background: var(--bg-surface-hover); }
  .picker li button[aria-current='true'] { border-start-start-radius: 0; border-end-start-radius: 0; background: var(--selected-list-bg); box-shadow: inset 2px 0 0 var(--accent-blue); }
  .picker li button:focus-visible { outline: var(--focus-ring); outline-offset: -2px; }
  .person-name { min-width: 0; overflow: hidden; font-weight: var(--font-weight-medium, 500); text-overflow: ellipsis; white-space: nowrap; }
  .person-detail { flex: none; max-width: 50%; overflow: hidden; color: var(--text-muted); font-size: var(--type-meta-size); text-overflow: ellipsis; white-space: nowrap; }
  .page-error { display: flex; align-items: center; justify-content: space-between; gap: var(--control-gap); padding: var(--space-group) var(--space-box); border-radius: var(--radius-md); background: color-mix(in srgb, var(--accent-red) 10%, transparent); font-size: var(--type-meta-size); line-height: var(--type-meta-line); }
</style>
