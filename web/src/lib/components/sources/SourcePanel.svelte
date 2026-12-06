<script lang="ts">
  import { Disclosure, Button, Chip } from '@kenn-io/kit-ui';
  import { onMount, onDestroy, type Snippet } from 'svelte';
  import { getSettings } from '../../api/generated/api/api';
  import type { APIClient } from '../../api/client';
  import type { SourceStatus, Setting, SyncRunItemStatus } from '../../api/generated/models';
  import { persistedValue, readOnlyValue } from '../../settings/catalog';
  import { scheduleSummary } from '../../settings/cron';
  import { isMailSummary, isOnDemandSourceType, sourceDetails, sourceFailure, sourceRunState, sourceTypeLabel, syncRunning, syncCommand, syncUnavailableLabel, SOURCE_SETTING_PREFIX } from '../../sources/labels';
  import { operationStateChip } from '../../operations/labels';
  import { formatDateTime } from '../../util/format';
  import SidePanel from '../common/SidePanel.svelte';
  import CommandLine from './CommandLine.svelte';
  import MailAccountSyncSettings from './MailAccountSyncSettings.svelte';

  let { client, source, syncing = false, starting = false, notice, onSync, onRestart, onclose, onOpenSettings }: {
    client: APIClient;
    source: SourceStatus;
    syncing?: boolean;
    starting?: boolean;
    notice: Snippet;
    onSync: () => void;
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
  const mailSummary = $derived(isMailSummary(source.source_type) || source.unresolved?.groups.some(group => ['import-mbox', 'import-eml', 'import-maildir', 'import-pst'].includes(group.retry)));
  const title = $derived(source.display_name || source.identifier);
  const details = $derived(sourceDetails(title, sourceTypeLabel(source.source_type), source.identifier));
  const failure = $derived(sourceFailure(source));
  const failingSince = $derived(source.consecutive_failures && source.failing_since ? `Failing since ${formatDateTime(source.failing_since)}: ${source.consecutive_failures.toLocaleString()} failed syncs in a row` : '');
  const chip = $derived(operationStateChip(sourceRunState(source) ?? 'Never synced'));
  const lastGood = $derived(source.last_successful_sync?.completed_at);
  const latest = $derived(source.latest_sync);
  const unresolved = $derived(source.unresolved);
  const hasPstWarnings = $derived(unresolved?.groups.some(group => group.retry === 'import-pst') ?? false);
  const runs = $derived([latest, source.last_successful_sync, mailSummary ? source.unresolved_sync : undefined]
    .filter((run, index, all): run is NonNullable<typeof run> => Boolean(run) && all.findIndex(other => other?.id === run?.id) === index));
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
  function count(n: number, noun: string): string {
    return `${n.toLocaleString()} ${n === 1 ? noun : `${noun}s`}`;
  }
  function causeLine(cause: string, n: number, attachmentPath?: string, examples: string[] = []): string {
    switch (cause) {
      case 'too_large': return `${count(n, 'message')} ${n === 1 ? 'exceeds' : 'exceed'} the 128 MiB import limit and can't be imported.`;
      case 'unreadable': return `Couldn't read ${count(n, 'message')} from the export. Check that the files are complete and msgvault can read them.`;
      case 'gmail_refused': case 'msmail_refused': return `${cause === 'gmail_refused' ? 'Gmail' : 'Microsoft'} refused access to ${count(n, 'message')}. Check your account permissions or reauthorize ${cause === 'gmail_refused' ? 'Gmail' : 'Microsoft'}.`;
      case 'imap_access_denied': return `IMAP denied access to ${count(n, 'message')}. Check your mailbox permissions.`;
      case 'gmail_rate_limited': return `Gmail temporarily limited requests for ${count(n, 'message')}.`;
      case 'disk_full': return `Couldn't save ${count(n, 'message')} because the disk is full. Free up space.`;
      case 'permission': return `Couldn't save ${count(n, 'message')} because permission was denied.`;
      case 'attachment_permission': return `Can't write to ${attachmentPath}. Check that it's a folder you can write to.`;
      case 'parse_failed': return `Couldn't parse ${count(n, 'message')}.`;
      case 'delete_failed': return `Couldn't record deletion for ${count(n, 'message')}.`;
      case 'download_failed': return `Couldn't download ${count(n, 'message')}.`;
      case 'label_refresh_failed': return `Couldn't refresh labels for ${count(n, 'message')}.`;
      case 'not_stored': return `Couldn't save ${count(n, 'message')} to the archive.`;
      case 'attachments': return `Couldn't download attachments or images for ${count(n, 'message')}.`;
      case 'image_archiving_disabled': return `Enable remote image archiving to finish downloading images for ${count(n, 'message')}.`;
      case 'remote_image_limit': return `${count(n, 'message')} ${n === 1 ? 'has' : 'have'} more than 64 remote images. The remaining images cannot be archived.`;
      case 'remote_image_size_limit': return `${count(n, 'message')} ${n === 1 ? 'links' : 'link'} to images over the 10 MiB limit. Those images can't be archived.`;
      case 'remote_image_unsupported': return `${count(n, 'message')} ${n === 1 ? 'links' : 'link'} to unsupported image content. SVG images can't be archived.`;
      case 'remote_image_unsupported_mixed': return `${count(n, 'message')} ${n === 1 ? 'links' : 'link'} to unsupported image content. SVG images can't be archived. Other linked images couldn't be downloaded.`;
      case 'pst_attachment_budget': {
        const limit = examples[0]?.match(/attachment budget of (.+?) exhausted/)?.[1];
        return `${count(n, 'attachment')} exceeded the per-message ${limit ? `limit of ${limit.replace(/(\d) (B|KiB|MiB|GiB|TiB)\b/g, '$1\u00a0$2')}` : 'attachment limit'}.`;
      }
      case 'pst_attachments': return n === 1 && /could not be read: .*damaged/i.test(examples[0] ?? '') ? "1 attachment couldn't be read because it was damaged." : `${count(n, 'attachment')} couldn't be imported during a PST import.`;
      case 'pst_folder': return `Couldn't read ${count(n, 'folder')} from the PST file.`;
      default: return `Couldn't finish processing ${count(n, 'message')}.`;
    }
  }
  function itemExample(example: string, cause: string): string {
    if (cause !== 'pst_attachment_budget' && !(cause === 'pst_attachments' && /could not be read: .*damaged/i.test(example))) return example;
    const match = /^Message ("(?:\\.|[^"\\])*") in (.*): attachment ("(?:\\.|[^"\\])*") \(([^)]*)\)/.exec(example);
    if (!match) return example;
    return `“${match[1].slice(1, -1)}” in ${match[2]}: ${match[3].slice(1, -1)} (${match[4]}).`;
  }
</script>

<SidePanel {title} {onclose}>
  <div class="panel">
    {#snippet unresolvedWarnings()}
    {#if mailSummary && unresolved && unresolved.total > 0}
      <section class="block" aria-labelledby="unresolved-heading">
        <h3 id="unresolved-heading">{unresolved.groups.some(group => group.cause.startsWith('pst_')) ? `${count(unresolved.total, 'import warning')}` : `${count(unresolved.total, 'message')} ${unresolved.groups.some(group => ['delete_failed', 'imap_access_denied', 'label_refresh_failed', 'unknown'].includes(group.cause)) ? unresolved.total === 1 ? 'needs attention' : 'need attention' : `not ${unresolved.groups.some(group => ['attachments', 'attachment_permission', 'disk_full', 'image_archiving_disabled', 'remote_image_limit', 'remote_image_size_limit', 'remote_image_unsupported', 'remote_image_unsupported_mixed'].includes(group.cause)) ? 'fully imported' : 'imported'}`}`}</h3>
        {#if unresolved.groups.some(group => group.retry === 'import-pst')}<div class="retry">To clear earlier warnings, retry with the original, unchanged PST. A replacement won't clear them.</div>{/if}
        <ul class="causes">
          {#each unresolved.groups as group (`${group.cause}:${group.retry}:${group.retry_path ?? ""}`)}
            <li>
              {causeLine(group.cause, group.count, group.attachment_path, group.examples)}
              {#if (group.cause !== 'too_large' || group.retry === 'import-mbox') && !['remote_image_limit', 'remote_image_size_limit', 'remote_image_unsupported', 'pst_attachment_budget'].includes(group.cause)}
                <div class="retry">{#if group.retry === 'import-pst'}Import {#if group.retry_path}<code>{group.retry_path}</code>{' '}{/if}again with <code class="flag">--no-resume</code> to retry.{:else if group.retry === 'sync-full' && source.can_sync}Sync now can't retry this. Run the full sync command below.{:else}{group.retry.startsWith('sync') ? 'Sync again' : group.retry_path ? `Import ${group.retry_path} again` : 'Run the import again'} to retry.{/if}</div>
              {/if}
              {#if group.examples.length > 0}<ul class="examples">{#each group.examples as example, index (index)}<li><span>{itemExample(example, group.cause).replace(/(\d) (B|KiB|MiB|GiB|TiB)\b/g, '$1\u00a0$2')}</span>{#if group.retry === 'import-pst' && group.retry_path && (group.cause === 'too_large' || group.cause === 'pst_attachment_budget')}{' · '}<code>{group.retry_path}</code>{/if}</li>{/each}</ul>{:else if group.retry === 'import-pst' && group.retry_path && (group.cause === 'too_large' || group.cause === 'pst_attachment_budget')}<code>{group.retry_path}</code>{/if}
            </li>
          {/each}
        </ul>
      </section>
    {/if}
    {/snippet}
    {#if !hasPstWarnings}{@render unresolvedWarnings()}{/if}
    {#if source.can_sync && unresolved?.groups.some(group => group.retry === 'sync-full')}<code>msgvault sync-full --source-id {source.id}</code>{/if}
    <div class="summary">
      {#if details.length > 0}<span class="type">{details.join(' · ')}</span>{/if}
      <div class="status">
        <Chip size="sm" tone={chip.tone} dot uppercase={false}>{chip.label}</Chip>
        <span class="muted">{lastGood ? `Last good sync ${formatDateTime(lastGood)}` : 'No good sync yet'}</span>
        {#if source.can_sync}<Button size="sm" tone="info" surface="soft" label={syncRunning(source) ? 'Syncing…' : syncing ? 'Starting…' : 'Sync now'} disabled={starting || syncing} onclick={onSync} />{/if}
      </div>
    </div>
    {#if hasPstWarnings}{@render unresolvedWarnings()}{/if}
    {@render notice()}
    {#if failure || failingSince}<section class="block" aria-label="Failure">{#if failingSince}<p class="failure"><strong>{failingSince}</strong></p>{/if}{#if failure}<p class="failure">{failure}</p>{/if}{#if source.scheduler_last_error && source.scheduler_last_error !== failure}<p class="failure">{source.scheduler_last_error}</p>{/if}</section>{/if}
    {#if !isOnDemandSourceType(source.source_type) && !source.can_sync && !syncing}
      {@const command = !mail ? syncCommand(source) : undefined}
      <section class="block" aria-label="Sync">
        <span class="muted">{source.scheduler_queued && !syncRunning(source) ? 'Sync queued' : syncUnavailableLabel(source.sync_unavailable_reason)}</span>
        {#if mail && !syncRunning(source)}<code>msgvault {unresolved?.groups.some(group => group.retry === 'sync-full') || source.source_type !== 'msmail' && !source.last_successful_sync ? 'sync-full' : 'sync'} --source-id {source.id}</code>{/if}
        {#if command}<CommandLine {command} />{/if}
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
        <span class="muted">Defaults for {sourceTypeLabel(source.source_type)} accounts. Account settings can override these values.</span>
        {#if loading}<span class="muted">Loading…</span>{:else if error}<p class="failure" role="alert">{error}</p><Button label="Retry" onclick={() => void load()} />{:else}
          {#each attachments as { setting, label } (setting.key)}<div class="field"><span class="label">{label}</span><span>{setting.kind === 'boolean' ? persistedValue(setting) ? 'On' : 'Off' : readOnlyValue(setting)}</span></div>{/each}
        {/if}
      </section>
      <Button size="sm" label="Edit in Settings › Sources" onclick={onOpenSettings} />
    {/if}
    {#if runs.length > 0}
      <section class="block" aria-label="Runs">
        <h3>Runs</h3>
        <ul class="runs" class:mail-runs={mailSummary}>
          {#each runs as run (run.id)}
            {@const runChip = operationStateChip((mailSummary && run.status === 'completed' ? source.unresolved_run_ids.includes(run.id) ? 'partial' : 'succeeded' : sourceRunState({ latest_sync: run, active_sync: null })) ?? run.status)}
            <li><Chip size="sm" tone={runChip.tone} dot uppercase={false}>{runChip.label}</Chip><time datetime={run.started_at}>{formatDateTime(run.started_at)}</time><span class="muted">{runLine(run, source.source_type, !mailSummary && run.id === latest?.id && !!run.item_errors?.length)}</span>
              {#if !mailSummary && run.id === latest?.id && run.item_errors?.length}
                {@const itemErrors = run.item_errors}
                <Disclosure variant="plain" class="item-errors">{#snippet summary()}{itemErrors.length.toLocaleString()} {channelsOnly(itemErrors) ? itemErrors.length === 1 ? 'channel' : 'channels' : itemErrors.length === 1 ? 'item' : 'items'} failed{/snippet}<ul>{#each itemErrors as item (`${item.source_message_id}:${item.phase}:${item.created_at}`)}{@const failure = channelFailure(item)}<li>{#if failure}<strong>{failure[0]}</strong>: {failure[1]}{:else}{item.error_message}{/if}</li>{/each}</ul></Disclosure>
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
  .causes {
    color: var(--text-primary);
    font-size: var(--font-size-sm);
  }
  .examples {
    gap: var(--label-gap);
    margin-top: var(--label-gap);
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    overflow-wrap: anywhere;
  }
  .retry .flag {
    white-space: nowrap;
  }
  .runs > li {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--label-gap) var(--control-gap);
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
  }
  .mail-runs > li .muted {
    flex-basis: 100%;
  }
</style>
