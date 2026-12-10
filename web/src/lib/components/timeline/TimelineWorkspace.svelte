<script lang="ts">
  import { Button, DatePicker, NumberInput, PageHeader, SearchInput, Tabs, TextInput } from '@kenn-io/kit-ui';
  import { onDestroy, onMount } from 'svelte';
  import type { TimelineEntry } from '../../api/generated/models';
  import type { TimelineController, TimelineTab } from '../../timeline/controller.svelte';
  import TimelineEntryView from './TimelineEntry.svelte';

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

  const hasContent = $derived.by(() => {
    if (!result) return false;
    const hasDays = (result.days ?? []).some(
      (day) => (day.meetings?.length ?? 0) + (day.bursts?.length ?? 0) + (day.notes?.length ?? 0) > 0,
    );
    return hasDays
      || (result.history?.length ?? 0) > 0
      || (result.upcoming?.length ?? 0) > 0
      || (result.open_loops?.length ?? 0) > 0;
  });

  onMount(() => {
    if (controller.tab === 'day' && !controller.result) void controller.day();
    else if (controller.tab === 'person') void controller.searchPeople();
  });
  onDestroy(() => controller.cancel());

  function onTabChange(id: string): void {
    if (id === 'day' || id === 'person' || id === 'around') void controller.selectTab(id);
  }
</script>

<section class="timeline-workspace" aria-label="Timeline">
  <PageHeader title="Timeline" />
  <Tabs {tabs} value={controller.tab} ariaLabel="Timeline view" onchange={onTabChange}>
    {#snippet children()}
    {#if controller.tab === 'day'}
      <form onsubmit={(event) => { event.preventDefault(); void controller.day(); }}>
        <DatePicker value={controller.date || null} onchange={(date) => { controller.date = date; }} ariaLabel="Date" />
        <Button type="submit" label="Show day" disabled={controller.loading} />
      </form>
    {:else if controller.tab === 'person'}
      <form onsubmit={(event) => { event.preventDefault(); void controller.searchPeople(); }}>
        <SearchInput
          ariaLabel="Find a person"
          placeholder="Name, email, or person reference"
          value={controller.personQuery}
          oninput={(value) => { controller.personQuery = value; }}
        />
        <Button type="submit" label="Search people" disabled={directory.loading} />
        <Button
          label="Show person timeline"
          disabled={!controller.personQuery.trim() || controller.loading}
          onclick={() => void controller.person()}
        />
      </form>
      {#if directory.error}
        <p role="alert">{directory.error}</p>
      {/if}
      {#if directory.rows.length}
        <ul class="directory-results" aria-label="Saved people">
          {#each directory.rows as row (row.id)}
            <li>
              <button
                type="button"
                class:selected={result?.person?.person_id === row.id}
                onclick={() => void controller.person(`person:${row.id}`)}
              >
                <span class="person-name">{row.display_name || 'Unnamed person'}</span>
                {#if row.organizations[0] || row.primary_channel}
                  <span class="muted">{row.organizations[0] ?? row.primary_channel}</span>
                {/if}
              </button>
            </li>
          {/each}
        </ul>
        {#if directory.cursor}
          <Button
            label={directory.loadingMore ? 'Loading…' : 'Load more people'}
            surface="soft"
            size="sm"
            disabled={directory.loadingMore}
            onclick={() => void directory.loadNextPage()}
          />
        {/if}
      {/if}
    {:else}
      <form onsubmit={(event) => { event.preventDefault(); void controller.around(); }}>
        <label>
          Anchor
          <TextInput bind:value={controller.anchor} placeholder="msg:42, conv:7, evt:12, or date" />
        </label>
        <NumberInput
          ariaLabel="Before"
          min={0}
          max={50}
          step={1}
          required
          value={controller.before}
          oninput={(value) => { if (value !== null) controller.before = value; }}
        />
        <NumberInput
          ariaLabel="After"
          min={0}
          max={50}
          step={1}
          required
          value={controller.after}
          oninput={(value) => { if (value !== null) controller.after = value; }}
        />
        <Button type="submit" label="Show around" disabled={!controller.anchor.trim() || controller.loading} />
      </form>
    {/if}

    {#if controller.loading}<p role="status">Loading timeline…</p>{/if}
    {#if controller.error}<p role="alert">{controller.error}</p>{/if}

    {#if controller.candidates.length}
      <section aria-label="Person candidates" class="candidates">
        <h2>Choose a person</h2>
        <div class="candidate-list">
          {#each controller.candidates as candidate, index (`${candidate.person_id ?? candidate.participant_id ?? candidate.address}:${index}`)}
            <Button
              label={`${candidate.display_name} · ${candidate.address}`}
              surface="soft"
              onclick={() => void controller.chooseCandidate(candidate)}
            />
          {/each}
        </div>
      </section>
    {/if}

    {#if result}
      <p class="muted">
        {result.window.from} – {result.window.to} · {result.timezone}{result.timezone_is_default ? ' (default timezone)' : ''}
      </p>

      {#if result.person}
        <section aria-label="Person timeline summary" class="person-summary">
          <h2>{result.person.name}</h2>
          <p class="muted">
            {[
              result.person.address,
              result.person.interaction_count ? `${result.person.interaction_count} interactions` : '',
              result.person.inferred_channel ? `primary: ${result.person.inferred_channel}` : '',
              result.person.cadence_status && result.person.cadence_status !== 'unknown'
                ? `${result.person.cadence_status}${result.person.cadence_due_at ? ` · due ${result.person.cadence_due_at}` : ''}`
                : '',
            ].filter(Boolean).join(' · ')}
          </p>
          {#if result.person.brief?.text}<p class="prose">{result.person.brief.text}</p>{/if}
          {#if result.person.agenda?.length}
            <ul class="agenda" aria-label="Agenda">
              {#each result.person.agenda as item, index (index)}
                <li class="prose">{item}</li>
              {/each}
            </ul>
          {/if}
        </section>
      {/if}

      {#if result.open_loops?.length}
        {@render section('Open loops', result.open_loops)}
      {/if}

      {#if result.upcoming?.length}
        {@render section('Upcoming', result.upcoming)}
      {/if}

      {#each result.days ?? [] as day (day.date)}
        <section aria-label={day.date}>
          <h2>{day.date}</h2>
          {#if day.meetings?.length}{@render section('Meetings', day.meetings)}{/if}
          {#if day.bursts?.length}{@render section('Conversations', day.bursts)}{/if}
          {#if day.notes?.length}{@render section('Notes', day.notes)}{/if}
          {#if !(day.meetings?.length || day.bursts?.length || day.notes?.length)}
            <p class="muted">No archived activity.</p>
          {/if}
        </section>
      {/each}

      {#if result.history?.length}
        {@render section('Activity', result.history)}
      {/if}

      {#if !hasContent}
        <p class="muted">No activity in this window.</p>
      {/if}

      {#if result.omitted_sections?.length}
        <p class="muted" aria-label="Omitted timeline sections">Not shown: {result.omitted_sections.join(', ')}</p>
      {/if}

      {#if result.loops_incomplete}
        <p class="muted">Open loops coverage is incomplete. Reload to finish scanning.</p>
      {/if}

      {#if result.truncated}
        <p class="muted">Capped to per-section limits. Narrow the date range to see more.</p>
      {/if}
    {/if}
    {/snippet}
  </Tabs>
</section>

{#snippet section(title: string, rows: TimelineEntry[])}
  <section aria-label={title}>
    <h3>{title}</h3>
    {#each rows as entry, index (`${entry.kind}:${entry.ref}:${entry.anchor_ref}:${index}`)}
      <TimelineEntryView
        {entry}
        timezone={result?.timezone ?? 'UTC'}
        onAround={(reference) => void controller.around(reference)}
        {...navigation}
      />
    {/each}
  </section>
{/snippet}

<style>
  .timeline-workspace {
    padding: var(--space-5) var(--page-gutter);
    overflow-y: auto;
    height: 100%;
  }
  form, .candidate-list {
    display: flex;
    flex-wrap: wrap;
    align-items: end;
    gap: var(--space-3);
    margin: var(--space-4) 0;
  }
  label {
    display: flex;
    flex-direction: column;
    gap: var(--space-1);
  }
  .directory-results {
    list-style: none;
    padding: 0;
    margin: 0 0 var(--space-4);
    border: 1px solid var(--border-muted);
    border-radius: var(--radius-md);
    max-height: 14rem;
    overflow-y: auto;
  }
  .directory-results li + li {
    border-top: 1px solid var(--border-muted);
  }
  .directory-results button {
    width: 100%;
    display: flex;
    justify-content: space-between;
    align-items: center;
    gap: var(--space-3);
    padding: var(--space-2) var(--space-3);
    background: var(--bg-surface);
    border: 0;
    color: var(--text-primary);
    text-align: left;
    cursor: pointer;
  }
  .directory-results button:hover,
  .directory-results button.selected {
    background: var(--bg-surface-hover);
  }
  .person-name {
    font-weight: 500;
  }
  h2, h3 {
    margin-top: var(--space-5);
  }
  .muted {
    color: var(--text-muted);
    font-size: var(--font-size-sm);
  }
  .prose {
    white-space: pre-wrap;
    overflow-wrap: anywhere;
  }
  .agenda {
    margin: var(--space-2) 0;
    padding-left: var(--space-4);
  }
</style>
