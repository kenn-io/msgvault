<script lang="ts">
  import { Disclosure, Button, Chip, CopyCommand } from '@kenn-io/kit-ui';
  import { onMount, onDestroy, type Snippet } from 'svelte';
  import { getSettings } from '../../api/generated/api/api';
  import type { APIClient } from '../../api/client';
  import type { SourceStatus, Setting, SyncRunItemStatus } from '../../api/generated/models';
  import { persistedValue, readOnlyValue } from '../../settings/catalog';
  import { scheduleSummary } from '../../settings/cron';
  import { historyOnlyCommand, isOnDemandSourceType, needsReanchor, sourceDetails, sourceFailure, sourceRunState, sourceTypeLabel, syncRunning, syncCommand, syncUnavailableLabel, SOURCE_SETTING_PREFIX, SOURCE_SETTINGS_WITHOUT_OVERRIDES } from '../../sources/labels';
  import { operationStateChip } from '../../operations/labels';
  import { formatDateTime } from '../../util/format';
  import SidePanel from '../common/SidePanel.svelte';
  import MailAccountSyncSettings from './MailAccountSyncSettings.svelte';

  let { client, source, syncing = false, starting = false, syncLabel = 'Sync now', notice, onSync, onReconnect, onRestart, onclose, onOpenSettings }: {
    client: APIClient;
    source: SourceStatus;
    syncing?: boolean;
    starting?: boolean;
    syncLabel?: string;
    notice: Snippet;
    onSync: () => void;
    onReconnect: () => void;
    onRestart: () => void;
    onclose: () => void;
    onOpenSettings: () => void;
  } = $props();
  const ATTACHMENTS = [
    ['media', 'Download attachments'], ['media_scope', 'From'],
    ['media_max_participants', 'Skip chats with more people than'], ['max_media_mb', 'Largest file (MiB)'],
  ] as const;
  let settings = $state<Setting[]>([]);
  let loading = $state(false);
  let error = $state('');
  let controller: AbortController | undefined;
  const prefix = $derived(SOURCE_SETTING_PREFIX[source.source_type]);
  const mail = $derived(['gmail', 'imap', 'msmail'].includes(source.source_type));
  const title = $derived(source.display_name || source.identifier);
  const details = $derived(sourceDetails(title, sourceTypeLabel(source.source_type), source.identifier));
  // Reconnect replaces the stored error, which says to run a command.
  const failure = $derived(source.needs_sign_in ? undefined : sourceFailure(source));
  const failingSince = $derived(source.consecutive_failures && source.failing_since ? `Failing since ${formatDateTime(source.failing_since)}: ${source.consecutive_failures.toLocaleString()} failed syncs in a row` : '');
  const chip = $derived(operationStateChip(sourceRunState(source) ?? 'Never synced'));
  const lastGood = $derived(source.last_successful_sync?.completed_at);
  const latest = $derived(source.latest_sync);
  const unresolved = $derived(source.unresolved);
  const runs = $derived([latest, source.last_successful_sync?.id !== latest?.id ? source.last_successful_sync : undefined].filter((run): run is NonNullable<typeof run> => Boolean(run)));
  const attachments = $derived(ATTACHMENTS.flatMap(([suffix, label]) => {
    const setting = settings.find(setting => setting.key === `${prefix}.${suffix}`);
    return setting ? [{ setting, label }] : [];
  }));
  onMount(() => { if (prefix) void load(); });
  onDestroy(() => controller?.abort());
  async function load(): Promise<void> {
    controller?.abort();
    const current = controller = new AbortController();
    loading = true;
    try {
      const { data } = await getSettings({ ...client, signal: current.signal });
      if (current.signal.aborted) return;
      if (!data) throw new Error("Can't load attachment rules.");
      settings = data.settings;
      error = '';
    } catch (cause) {
      if (!current.signal.aborted) error = cause instanceof Error ? cause.message : "Can't load attachment rules.";
    } finally { if (!current.signal.aborted) loading = false; }
  }
  type RunCounts = { messages_processed: number; messages_added: number; skipped_count?: number; errors_count: number; item_errors?: SyncRunItemStatus[] };
  const channelsOnly = (items: SyncRunItemStatus[]) => items.every(item => item.error_kind === 'discord_fetch_error');
  function runLine(run: RunCounts, sourceType: string, detailed: boolean): string {
    const parts = [`${run.messages_processed.toLocaleString()} processed`, `${run.messages_added.toLocaleString()} added`];
    const skipped = run.skipped_count ?? 0;
    if (sourceType === 'slackdump' && skipped > 0) parts.push(`${skipped.toLocaleString()} ${skipped === 1 ? 'conversation' : 'conversations'} without a folder`);
    const channels = run.item_errors?.length === run.errors_count && channelsOnly(run.item_errors);
    if (run.errors_count > 0 && !(channels && detailed)) parts.push(`${run.errors_count.toLocaleString()} ${run.errors_count === 1 ? 'error' : 'errors'}`);
    return parts.join(' · ');
  }
  function channelFailure(item: SyncRunItemStatus): [string, string] | undefined {
    const prefix = 'Discord channel ';
    if (item.error_kind !== 'discord_fetch_error' || !item.error_message.startsWith(prefix)) return;
    const id = item.source_message_id;
    const named = item.error_message.indexOf(` (${id}): `, prefix.length);
    const name = named < 0 ? '' : item.error_message.slice(prefix.length, named);
    if (named < 0 && !item.error_message.startsWith(`${id}: `, prefix.length)) return;
    const [, status, code] = [...item.error_message.matchAll(/HTTP (\d+)(?: \(Discord code (\d+)\))?/g)].at(-1) ?? [];
    const cause = code ? ` Discord error code ${code}.` : status ? ` Discord returned HTTP ${status}.` : '';
    return [`Discord channel ${name ? `${name} ` : ''}(ID ${id})`, `Some of its content couldn't be fetched this sync. The next sync will try again.${cause}`];
  }
  function discordExamples(examples: string[]): { path: string; records: string[] }[] {
    const groups: { path: string; records: string[] }[] = [];
    for (const example of examples) {
      const separator = example.indexOf(' · ');
      const path = separator < 0 ? '' : example.slice(0, separator);
      let record = separator < 0 ? example : example.slice(separator + 3);
      record = record.replace(/^(record \d+): field \/([^:]+): JSON (\[|\{|number|true|false|null) cannot decode as string: malformed record$/, (_match, ordinal: string, field: string, kind: string) => {
        const actual: Record<string, string> = { '[': 'a list', '{': 'an object', number: 'a number', true: 'a boolean', false: 'a boolean', null: 'null' };
        return `${ordinal}: malformed — ${field} field: expected text, got ${actual[kind]}`;
      });
      let group = groups.at(-1);
      if (!group || group.path !== path) {
        group = { path, records: [] };
        groups.push(group);
      }
      group.records.push(record);
    }
    return groups;
  }
  const messages = (n: number) => `${n.toLocaleString()} ${n === 1 ? 'message' : 'messages'}`;
  const storage = () => `Check disk space and permissions${unresolved?.attachments_dir ? ` for ${unresolved.attachments_dir}` : ''}`;
  // Without Sync now, a retry runs the command shown under Sync.
  const again = $derived(source.can_sync || !syncCommand(source) ? 'sync again' : 'run the sync command below');
  // Each kind of omission gets its own retry advice, shown when it applies:
  // only a re-import retries another file import's failures, and a sync
  // leaves them. A PST import settles its own only when it starts over and
  // skips no folders, so its steps show once below the causes, whatever the
  // scheduling or causes.
  const pst = $derived(Boolean(unresolved?.from_pst));
  const files = $derived(Boolean(unresolved?.from_imports));
  const reimport = $derived(files ? 'import the file again' : '');
  // An older summary without origins means a sync left them out.
  const syncs = $derived(Boolean(unresolved?.from_syncs) || !files && !pst);
  const retry = $derived([reimport, syncs ? again : ''].filter(Boolean).join(' and '));
  // A file import's first cause already says to import the file again.
  const imagesHint = $derived(`Turn on Archive remote images in Settings › Sources${mail && retry ? `, then ${retry}` : ''}.`);
  const CAUSES: Record<string, (n: number) => string> = {
    unreadable: n => `Couldn't read ${messages(n)} from the file.${mail && reimport ? ` To retry, ${reimport}.` : ''}`,
    too_large: n => `${messages(n)} ${n === 1 ? 'is' : 'are'} over the size limit.${mail && reimport ? ` To retry, ${reimport}.` : ''}`,
    attachments_too_large: n => `Left out attachments from ${messages(n)} because they're over the size limit.`,
    folders: n => `Couldn't read ${n.toLocaleString()} ${n === 1 ? 'folder' : 'folders'}.`,
    download: n => `Couldn't download ${messages(n)}. To retry, ${again}.`,
    save: n => `Couldn't save ${messages(n)}. ${storage()}${mail && retry ? `, then ${retry}` : ''}.`,
    attachments: n => `Couldn't archive attachments or images from ${messages(n)}. ${storage()}.${unresolved?.remote_images_off ? ` ${imagesHint}` : mail && retry ? ` To retry, ${retry}.` : ''}`,
  };
  // Causes where the message is archived but some of its content is missing.
  const PARTIAL = ['attachments', 'attachments_too_large'];
</script>

<SidePanel {title} {onclose}>
  <div class="panel">
    <div class="summary">
      {#if details.length > 0}<span class="type">{details.join(' · ')}</span>{/if}
      <div class="status">
        <Chip size="sm" tone={chip.tone} dot uppercase={false}>{chip.label}</Chip>
        <span class="muted">{lastGood ? `Last good sync ${formatDateTime(lastGood)}` : 'No good sync yet'}</span>
        {#if source.needs_sign_in && !syncing}<Button size="sm" tone="info" surface="soft" label="Reconnect" onclick={onReconnect} />
        {:else if source.can_sync}<Button size="sm" tone="info" surface="soft" label={syncRunning(source) ? 'Syncing…' : syncing ? 'Starting…' : syncLabel} disabled={starting || syncing} onclick={onSync} />{/if}
      </div>
    </div>
    {#if source.sync_unavailable_reason === 'source_not_schedulable' && !isOnDemandSourceType(source.source_type) && !source.can_sync && !syncing}
      <section class="block" aria-label="Sync"><span class="muted">{syncUnavailableLabel(source.sync_unavailable_reason)}</span></section>
    {/if}
    {#if unresolved}
      <section class="block" aria-labelledby="unresolved-heading">
        <h3 id="unresolved-heading">{unresolved.total ? `${messages(unresolved.total)} not ${unresolved.groups.some(group => PARTIAL.includes(group.cause)) ? 'fully ' : ''}imported` : 'Not imported'}</h3>
        <ul class="causes">
          {#each unresolved.groups as group, index (group.cause)}
            <li>{#if group.cause === 'discord_skipped_rows'}<span class="muted">Import this file again to retry.</span>{:else}{CAUSES[group.cause]?.(group.count) ?? `Couldn't import ${messages(group.count)}.`}{index === 0 && source.sync_unavailable_reason === 'source_not_schedulable' && (files || !pst) ? ' Import this file again to retry.' : ''}{/if}
              {#if group.examples.length > 0}
                {#if group.cause === 'discord_skipped_rows'}
                  <ul class="examples discord-examples">{#each discordExamples(group.examples) as file, index (index)}<li>{#if file.path}<div>{file.path}</div>{/if}<ul>{#each file.records as record, index (index)}<li>{record}</li>{/each}</ul></li>{/each}</ul>
                {:else}<ul class="examples">{#each group.examples as example, index (index)}<li>{example}</li>{/each}</ul>{/if}
              {/if}
            </li>
          {/each}
        </ul>
        {#if pst}<p class="retry">To retry what the PST import left out, import the PST again with <code>--no-resume</code> and no <code>--skip-folder</code>.</p>{/if}
        {#if unresolved.imports_need_attachments}<p class="retry">To save missing attachments and images, import again without <code>--no-attachments</code>.</p>{/if}
        {#if unresolved.remote_images_off && !unresolved.groups.some(group => group.cause === 'attachments')}<p class="causes">{imagesHint}</p>{/if}
      </section>
    {/if}
    {@render notice()}
    {#if failure || failingSince}<section class="block" aria-label="Failure">{#if failingSince}<p class="failure"><strong>{failingSince}</strong></p>{/if}{#if failure}<p class="failure">{failure}</p>{/if}{#if !source.needs_sign_in && source.scheduler_last_error && source.scheduler_last_error !== failure}<p class="failure">{source.scheduler_last_error}</p>{/if}</section>{/if}
    {#if source.sync_unavailable_reason !== 'source_not_schedulable' && !isOnDemandSourceType(source.source_type) && !source.can_sync && (!syncing || needsReanchor(source))}
      {@const command = syncCommand(source)}
      {@const retireCommand = historyOnlyCommand(source)}
      <section class="block" class:sync-command={!mail} aria-label="Sync">
        <span class="muted">{needsReanchor(source) ? syncUnavailableLabel(source.sync_unavailable_reason) : source.scheduler_queued && !syncRunning(source) ? 'Sync queued' : syncUnavailableLabel(source.sync_unavailable_reason)}</span>
        {#if needsReanchor(source) && command && retireCommand}
          <span class="muted">Account still exists</span>
          <CopyCommand {command} />
          <span class="muted">Account removed</span>
          <CopyCommand command={retireCommand} />
        {:else if command}
          {#if mail}<span>Run <code>{command}</code> to sync.</span>{:else}<CopyCommand {command} />{/if}
        {:else}
          {#if source.sync_unavailable_hint}<span class="muted">{source.sync_unavailable_hint}</span>{/if}
          {#if retireCommand}
            <span class="muted">Optional: keep as history</span>
            <CopyCommand command={retireCommand} />
          {/if}
        {/if}
      </section>
    {/if}
    {#if mail}
      {#key source.id}<MailAccountSyncSettings {client} sourceID={source.id} sourceType={source.source_type} {onRestart} />{/key}
    {:else}
    <section class="block" aria-label="Schedule">
      <h3>Schedule</h3>
      <span class="muted" title={source.scheduled ? source.schedule : undefined}>{source.scheduled ? source.schedule ? scheduleSummary(source.schedule) : 'Schedule unavailable' : isOnDemandSourceType(source.source_type) ? 'On demand' : 'Not scheduled'}</span>
      {#if source.scheduled && source.next_sync_at}<span class="muted">Next sync <time datetime={source.next_sync_at} title={formatDateTime(source.next_sync_at, 'long')}>{formatDateTime(source.next_sync_at)}</time></span>{/if}
    </section>
    {/if}
    {#if prefix}
      <section class="block" aria-label="Attachments">
        <h3>Attachment rules</h3>
        <span class="muted">{SOURCE_SETTINGS_WITHOUT_OVERRIDES.has(source.source_type) ? `Rules for all ${sourceTypeLabel(source.source_type)} accounts.` : `Defaults for ${sourceTypeLabel(source.source_type)} accounts. Account settings can override these values.`}</span>
        {#if loading}<span class="muted">Loading…</span>{:else if error}<p class="failure" role="alert">{error}</p><Button label="Retry" onclick={() => void load()} />{:else}
          {#each attachments as { setting, label } (setting.key)}<div class="field"><span class="label">{label}</span><span>{setting.kind === 'boolean' ? persistedValue(setting) ? 'On' : 'Off' : readOnlyValue(setting)}</span></div>{/each}
        {/if}
      </section>
      <Button size="sm" label="Edit in Settings › Sources" onclick={onOpenSettings} />
    {/if}
    {#if runs.length > 0}
      <section class="block" aria-label="Runs">
        <h3>Runs</h3>
        <ul class="runs">
          {#each runs as run (run.id)}
            {@const runChip = operationStateChip(source.source_type === 'discord_package' && run.status === 'completed' && (run.skipped_count ?? 0) > 0 ? 'partial' : sourceRunState({ latest_sync: run, active_sync: null }) ?? run.status)}
            <li><Chip size="sm" tone={runChip.tone} dot uppercase={false}>{runChip.label}</Chip><time datetime={run.started_at}>{formatDateTime(run.started_at)}</time><span class="muted">{runLine(run, source.source_type, run.id === latest?.id && !!run.item_errors?.length)}{#if source.source_type === 'discord_package' && run.skipped_count}{' · '}<span class="warning">{run.skipped_count.toLocaleString()} skipped</span>{/if}</span>
              {#if run.id === latest?.id && run.item_errors?.length}
                {@const itemErrors = run.item_errors}
                <Disclosure variant="plain" class="item-errors">{#snippet summary()}{itemErrors.length.toLocaleString()} {channelsOnly(itemErrors) ? `${itemErrors.length === 1 ? 'channel' : 'channels'} failed` : `failed ${itemErrors.length === 1 ? 'item' : 'items'} listed`}{/snippet}<ul>{#each itemErrors as item (`${item.source_message_id}:${item.phase}:${item.created_at}`)}{@const failure = channelFailure(item)}<li>{#if failure}<strong>{failure[0]}</strong>: {failure[1]}{:else}{item.error_message}{/if}</li>{/each}</ul></Disclosure>
              {/if}
            </li>
          {/each}
        </ul>
      </section>
    {/if}
  </div>
</SidePanel>

<style>
  .panel :global(.item-errors) {
    flex-basis: 100%;
  }

  .panel :global(.item-errors .kit-disclosure__summary) {
    cursor: pointer;
  }

  .panel :global(.item-errors ul) {
    display: grid;
    list-style: disc;
    gap: var(--space-1);
    margin: var(--space-2) 0 0;
    padding-left: var(--space-4);
    color: var(--text-danger);
    font-size: var(--font-size-xs);
  }

  .panel {
    display: grid;
    gap: var(--section-gap);
    padding: var(--pane-pad-y) var(--pane-pad-x);
  }
  .summary,
  .block {
    display: grid;
    gap: var(--field-gap);
    min-width: 0;
  }
  .block {
    justify-items: start;
  }
  .sync-command { font-size: var(--font-size-sm); }
  .status {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--control-gap);
  }
  .type,
  .muted {
    color: var(--text-muted);
    font-size: var(--font-size-sm);
  }
  .failure {
    margin: 0;
    color: var(--text-danger);
    font-size: var(--font-size-md);
  }
  h3 {
    margin: 0;
    color: var(--text-primary);
    font-size: var(--font-size-md);
    font-weight: var(--font-weight-semibold);
  }
  .field {
    display: grid;
    width: 100%;
    gap: var(--label-gap);
  }
  .label {
    color: var(--text-secondary);
    font-size: var(--font-size-xs);
  }
  .runs,
  .causes,
  .examples {
    display: grid;
    width: 100%;
    gap: var(--field-gap);
    margin: 0;
    padding: 0;
    list-style: none;
  }
  .discord-examples { margin-top: var(--space-2); }
  .discord-examples ul { margin: 0; padding-left: var(--space-4); list-style: none; }
  .warning { color: var(--status-warning-ink); }
  .causes,
  .retry {
    font-size: var(--font-size-sm);
  }
  .retry {
    margin: 0;
  }
  .retry code {
    white-space: nowrap;
  }
  #unresolved-heading {
    color: var(--status-warning-ink);
  }
  .examples {
    gap: var(--label-gap);
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    overflow-wrap: anywhere;
  }
  .runs > li {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--label-gap) var(--control-gap);
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
  }
</style>
