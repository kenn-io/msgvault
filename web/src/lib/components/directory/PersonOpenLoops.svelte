<script lang="ts">
  import DetailSection from '../people/DetailSection.svelte';
  import InlineNotice from '../common/InlineNotice.svelte';
  import { Button } from '@kenn-io/kit-ui';
  import type { APIClient } from '../../api/client';
  import { formatContactDate } from '../../directory/labels';
  import { listLoops } from '../../api/generated/api/api';
  import type { LoopBehindSource, LoopItem } from '../../api/generated/models';
  import { sourceDetails, sourceMailbox, sourceTypeLabel } from '../../sources/labels';
  import { formatRelativeTime } from '../../util/format';

  // refreshKey changes when the person's identities change, so the list reloads.
  interface Props { client: APIClient; personID: number; refreshKey?: string }
  let { client, personID, refreshKey }: Props = $props();
  const limit = 200;
  let showAll = $state(false);
  let items = $state<LoopItem[]>([]);
  let loading = $state(true);
  type Action = 'check' | 'page';
  let pending = $state<Action>();
  let retry = $state<Action>();
  let nextCursor = $state<string>();
  let failed = $state(false);
  let truncated = $state(false);
  let coverageIncomplete = $state(false);
  let unreadable = $state(0);
  let behind = $state<LoopBehindSource[]>([]);
  let behindUnknown = $state(false);
  let loadMore = $state<(action: Action) => void>(() => {});

  $effect(() => {
    const selectedID = personID;
    const selectedClient = client;
    void refreshKey;
    const controller = new AbortController();
    loading = true;
    items = [];
    showAll = false;
    truncated = false;
    coverageIncomplete = false;
    unreadable = 0;
    behind = [];
    behindUnknown = false;
    failed = false;

    async function load(action?: Action) {
      pending = action;
      retry = undefined;
      // New evidence can move a previously shown question onto a later page.
      // Refresh through the last visible anchor before replacing any rows.
      const last = action === 'check' && showAll ? items.at(-1) : undefined;
      const rows = action === 'page' ? [...items] : [];
      let incomplete = action === 'page' && coverageIncomplete;
      let cursor = action === 'page' ? nextCursor : undefined;
      try {
        for (;;) {
          const { data } = await listLoops(
            { person_id: selectedID, limit, cursor },
            { ...selectedClient, signal: controller.signal },
          );
          if (controller.signal.aborted) return;
          if (!data) throw new Error('Open loops are unavailable.');
          const page = data.items ?? [];
          if (action === 'page' && data.coverage_incomplete && page.length === 0) {
            coverageIncomplete = true;
            retry = action;
            return;
          }
          rows.push(...page);
          incomplete ||= Boolean(data.coverage_incomplete);
          const end = page.at(-1);
          if (last && data.next_cursor && end &&
              Date.parse(end.owed_since_at) <= Date.parse(last.owed_since_at) &&
              !page.some((item) => item.anchor_message_id === last.anchor_message_id)) {
            cursor = data.next_cursor;
            continue;
          }
          items = rows;
          nextCursor = data.next_cursor;
          truncated = Boolean(data.truncated);
          coverageIncomplete = incomplete;
          unreadable = data.skipped_unparseable ?? 0;
          behind = data.behind_sources ?? [];
          behindUnknown = Boolean(data.behind_sources_unknown);
          break;
        }
      } catch {
        if (controller.signal.aborted) return;
        if (action) retry = action;
        else failed = true;
      } finally {
        if (!controller.signal.aborted) {
          pending = undefined;
          loading = false;
        }
      }
    }
    loadMore = load;
    void load();
    return () => controller.abort();
  });

  const shown = $derived(showAll ? items : items.slice(0, 5));
  const groups = $derived([
    { kind: 'reply_owed', label: 'Waiting on you', items: shown.filter((loop) => loop.kind === 'reply_owed') },
    { kind: 'awaiting_reply', label: 'Waiting on them', items: shown.filter((loop) => loop.kind !== 'reply_owed') },
  ]);

  function ageLabel(since: string): string {
    const seconds = Math.max(0, (Date.now() - Date.parse(since)) / 1000);
    if (seconds >= 86400) return `${Math.floor(seconds / 86400)}d`;
    if (seconds >= 3600) return `${Math.floor(seconds / 3600)}h`;
    return `${Math.floor(seconds / 60)}m`;
  }

  function behindLabel(source: LoopBehindSource): string {
    const address = source.source_type === 'imap' ? sourceMailbox(source.identifier) : source.identifier;
    const name = source.display_name || address;
    const synced = source.last_synced_at ? `last synced ${formatRelativeTime(source.last_synced_at)}` : 'never synced';
    return [name, ...sourceDetails(name, sourceTypeLabel(source.source_type), address), synced].join(' · ');
  }
</script>

<DetailSection title="Open loops">
  {#snippet control()}{#if !loading && !failed && items.length > 0}<span class="muted">{items.length}{truncated ? '+' : ''} open</span>{/if}{/snippet}
  <div class="open-loops">
  {#if loading}<p class="muted" role="status">Loading…</p>
  {:else if failed}<InlineNotice message="Couldn't load open loops." />
  {:else if items.length === 0 && coverageIncomplete}<p class="muted">No open loops found. Some messages haven't been checked yet.</p>
  {:else if items.length === 0}<p class="muted">Nothing open with this person.</p>
  {:else}
    {#each groups as group (group.kind)}
      {#if group.items.length > 0}
        <div class="group">
          <h4>{group.label}</h4>
          <ul>
            {#each group.items as loop (loop.anchor_message_id)}
              <li>
                <a href={`/messages/${loop.anchor_message_id}`} title={loop.summary || '(no subject)'}>{loop.summary || '(no subject)'}</a>
                <span class="muted" title={`Since ${formatContactDate(loop.owed_since_at)}`}>{ageLabel(loop.owed_since_at)}</span>
              </li>
            {/each}
          </ul>
        </div>
      {/if}
    {/each}
    {#if retry === 'page'}<p role="alert">Couldn't load more open loops.</p>{/if}
    {#if shown.length < items.length || nextCursor}
      <div><Button size="sm" label={pending === 'page' ? 'Loading…' : 'Show more'} disabled={!!pending}
        onclick={() => {
          if (shown.length < items.length) showAll = true;
          else loadMore('page');
        }} /></div>
    {/if}
  {/if}
  {#if !loading && !failed && unreadable > 0}
    <p class="muted">
      {unreadable === 1 ? '1 message' : `${unreadable} messages`} could not be read, so a reply in {unreadable === 1 ? 'it' : 'one'} may have settled a loop.
    </p>
  {/if}
  {#if !loading && !failed && behindUnknown}
    <p class="muted">Couldn't read when accounts last synced, so newer messages may be missing.</p>
  {/if}
  {#if !loading && !failed && behind.length > 0}
    <div class="group behind muted">
      <p>Newer messages may be missing from:</p>
      <ul>
        {#each behind as source (`${source.source_type}:${source.identifier}`)}
          <li><span>{behindLabel(source)}</span><span>{source.hint}</span></li>
        {/each}
      </ul>
    </div>
  {/if}
  {#if !loading && !failed && coverageIncomplete}
    {#if retry === 'check'}<p role="alert">Couldn't check more archive history.</p>{/if}
    <div><Button size="sm" label={pending === 'check' ? 'Checking…' : 'Check more'} disabled={!!pending} onclick={() => loadMore('check')} /></div>
  {/if}
</div>
</DetailSection>

<style>
  .open-loops { display: grid; gap: var(--space-2); min-width: 0; }
  h4, p, ul { margin: 0; }
  h4 { color: var(--text-muted); font-size: var(--font-size-sm); font-weight: 500; }
  .group { display: grid; gap: var(--space-1); }
  ul { display: grid; gap: var(--space-1); padding: 0; list-style: none; }
  li { display: flex; align-items: baseline; justify-content: space-between; gap: var(--space-3); min-width: 0; }
  a { min-width: 0; overflow: hidden; color: var(--link-ink); text-decoration: none; text-overflow: ellipsis; white-space: nowrap; }
  a:hover { text-decoration: underline; }
  li > span { flex: none; }
  .behind, .behind ul { gap: var(--space-3); }
  .behind li { display: grid; gap: 0; overflow-wrap: anywhere; }
  .muted { color: var(--text-muted); font-size: var(--type-meta-size); line-height: var(--type-meta-line); }
  [role="alert"] { color: var(--text-danger); }
</style>
