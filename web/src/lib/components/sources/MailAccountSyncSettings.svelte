<script lang="ts">
  import { Button, Toggle } from '@kenn-io/kit-ui';
  import { onMount, onDestroy } from 'svelte';
  import type { APIClient } from '../../api/client';
  import { getSourceSyncSettings, putSourceSyncSettings } from '../../api/generated/api/api';
  import type { MailSyncSettings as Settings, MailSyncUpdate } from '../../api/generated/models';
  import { formatDateTime } from '../../util/format';
  import CronField from '../settings/CronField.svelte';
  import InlineNotice from '../common/InlineNotice.svelte';

  let { client, sourceID, sourceType, onOpenSettings }: { client: APIClient; sourceID: number; sourceType: string; onOpenSettings: () => void } = $props();
  let original = $state<Settings>();
  let etag = $state('');
  let schedule = $state('');
  let enabled = $state(false);
  let skipSpamTrash = $state(false);
  let folders = $state('');
  let loading = $state(true);
  let saving = $state(false);
  let error = $state('');
  let conflict = $state(false);
  let controller: AbortController | undefined;
  const uid = $props.id();
  const gmail = $derived(sourceType === '' || sourceType === 'gmail');
  const imap = $derived(sourceType === 'imap');
  const dirty = $derived(original !== undefined && (enabled !== original.enabled || schedule !== original.schedule || (gmail && skipSpamTrash !== original.skip_spam_trash) || (imap && folders !== (original.skip_folders ?? []).join('\n'))));
  onMount(() => { void load(); });
  onDestroy(() => controller?.abort());
  function adopt(data: Settings) {
    original = data; schedule = data.schedule; enabled = data.enabled;
    skipSpamTrash = data.skip_spam_trash ?? false; folders = (data.skip_folders ?? []).join('\n');
  }
  async function load() {
    controller?.abort();
    const current = controller = new AbortController();
    loading = true; error = ''; conflict = false;
    try {
      const result = await getSourceSyncSettings({ sourceId: sourceID }, { ...client, signal: current.signal });
      if (!result.data) throw new Error(result.error?.message ?? 'Unable to load settings.');
      etag = result.response.headers.get('ETag') ?? '';
      adopt(result.data);
    } catch (cause) { if (!current.signal.aborted) error = cause instanceof Error ? cause.message : 'Unable to load settings.'; }
    finally { if (!current.signal.aborted) loading = false; }
  }
  async function save() {
    controller?.abort();
    const current = controller = new AbortController();
    saving = true; error = ''; conflict = false;
    const body: MailSyncUpdate = {};
    if (enabled !== original?.enabled || schedule !== original?.schedule) { body.schedule = schedule; body.enabled = enabled; }
    if (gmail && skipSpamTrash !== original?.skip_spam_trash) body.skip_spam_trash = skipSpamTrash;
    if (imap && folders !== (original?.skip_folders ?? []).join('\n')) body.skip_folders = folders.split('\n').map(value => value.trim()).filter(Boolean);
    try {
      const result = await putSourceSyncSettings({ sourceId: sourceID }, body, { ...client, signal: current.signal, headers: { 'If-Match': etag } });
      if (current.signal.aborted) return;
      if (result.response.status === 412) { conflict = true; return; }
      if (!result.data) throw new Error(result.error?.message ?? 'Unable to save settings.');
      etag = result.response.headers.get('ETag') ?? '';
      adopt(result.data);
    } catch (cause) { if (!current.signal.aborted) error = cause instanceof Error ? cause.message : 'Unable to save settings.'; }
    finally { if (!current.signal.aborted) saving = false; }
  }
  function toggleSchedule(value: boolean) { enabled = value; if (value && !schedule) schedule = '0 2 * * *'; }
</script>

<section class="block" aria-label="Schedule and import rules" data-form>
  <h3>Schedule and import rules</h3>
  {#if loading}<span class="muted">Loading…</span>
  {:else if error && !original}<InlineNotice message={error} actionLabel="Retry" onaction={() => void load()} />
  {:else if original}
    <Toggle label="Sync on a schedule" checked={enabled} onchange={toggleSchedule} disabled={saving} />
    {#if enabled}<CronField label="Schedule" bind:value={schedule} required disabled={saving} />{/if}
    {#if original.next_sync_at}<span class="muted">Next sync <time datetime={original.next_sync_at}>{formatDateTime(original.next_sync_at)}</time></span>{/if}
    {#if gmail}
      <Toggle label="Skip Spam and Trash" bind:checked={skipSpamTrash} disabled={saving} />
      <span class="muted">New mail in Spam or Trash isn't archived. Mail already archived stays.</span>
    {:else if imap}
      <label for={`${uid}-skip-folders`}>Skip folders</label>
      <textarea id={`${uid}-skip-folders`} bind:value={folders} disabled={saving} rows="3"></textarea>
      <span class="muted">One full folder name per line, such as Junk. Case doesn't matter.</span>
    {/if}
    {#if conflict}<InlineNotice message="Settings changed elsewhere." actionLabel="Reload" onaction={() => void load()} />{/if}
    {#if error}<InlineNotice message={error} />{/if}
    {#if original.pending_restart}<InlineNotice tone="warning" message="Saved. Restart msgvault to apply." actionLabel="Restart in Settings" onaction={onOpenSettings} />{/if}
    {#if dirty}<div class="actions"><Button label="Cancel" disabled={saving} onclick={() => adopt(original!)} /><Button label={saving ? 'Saving…' : 'Save'} disabled={saving} onclick={() => void save()} /></div>{/if}
  {/if}
</section>

<style>
  .block { display: grid; gap: var(--field-gap); min-width: 0; }
  h3 { margin: 0; color: var(--text-primary); font-size: var(--font-size-md); font-weight: var(--font-weight-semibold); }
  .muted { color: var(--text-muted); font-size: var(--font-size-sm); }
  label { color: var(--text-secondary); font-size: var(--font-size-sm); }
  textarea { width: 100%; box-sizing: border-box; resize: vertical; font: inherit; color: var(--text-primary); background: var(--bg-canvas); border: 1px solid var(--border-default); border-radius: var(--radius-sm); }
  .actions { display: flex; justify-content: flex-end; gap: var(--control-gap); }
</style>
