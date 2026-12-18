<script lang="ts">
  import FileIcon from '@lucide/svelte/icons/file';
  import { Button, Card, TextInput } from '@kenn-io/kit-ui';
  import type { APIClient } from '../../api/client';
  import type { MailFile } from '../../api/generated/models/mailFile';
  import { listMailFiles, mailFileExamplePath } from '../../sources/mail-file';
  import { mailFileImport as job } from '../../sources/mail-file-import.svelte';
  import { formatBytes } from '../../util/format';
  import InlineNotice from '../common/InlineNotice.svelte';

  let { client, onstart = () => {} }: { client: APIClient; onstart?: () => void } = $props();

  let looking = $state(false), found = $state<MailFile[]>(), lookupError = $state('');

  const emailValid = $derived(/^[^\s@]+@[^\s@]+$/.test(job.email.trim()));
  const busy = $derived((job.state === 'running' || job.state === 'stopping'));

  async function lookInDownloads(): Promise<void> {
    looking = true; lookupError = ''; found = undefined;
    try { found = await listMailFiles(client); }
    catch (err) { lookupError = err instanceof Error ? err.message : String(err); }
    finally { looking = false; }
  }
</script>

<section aria-labelledby="import-mail-file-heading">
<Card level="default" padding="none"><div class="import">
  <header>
    <FileIcon size={16} aria-hidden="true" />
    <div>
      <h3 id="import-mail-file-heading">Import a mail file</h3>
      <p>Google Takeout (.zip or .mbox) or Outlook (.pst)</p>
    </div>
  </header>
  <div class="fields">
    <div class="field">
      <label for="import-mail-file-path">File location</label>
      <TextInput id="import-mail-file-path" block bind:value={job.path} placeholder={mailFileExamplePath()} disabled={busy} />
      <p>A path on the computer running msgvault. Look in Downloads checks that computer's Downloads folder.</p>
    </div>
    <div class="field">
      <label for="import-mail-file-email">Email address</label>
      <div class="submit">
        <TextInput id="import-mail-file-email" block type="email" bind:value={job.email} placeholder="you@example.com" disabled={busy} invalid={!!job.email.trim() && !emailValid} />
        <Button tone="info" surface="solid" label="Import" disabled={busy || !job.path.trim() || !emailValid} onclick={() => { void job.start(client); onstart(); }} />
      </div>
      {#if job.email.trim() && !emailValid}<p role="alert">Enter a full address, e.g. you@example.com</p>{/if}
    </div>
  </div>
  <footer>
    <button type="button" class="link" disabled={looking || busy} onclick={lookInDownloads}>Look in Downloads</button>
    {#if lookupError}<InlineNotice message={lookupError} />
    {:else if found?.length === 0}<p>No .zip, .mbox, or .pst files in Downloads. Enter the file location above.</p>
    {:else if found}
      <ul aria-label="Found in Downloads">
        {#each found as file (file.path)}
          <li><button type="button" class="link" disabled={busy} onclick={() => (job.path = file.path)}>{file.name} · {formatBytes(file.size_bytes)}</button></li>
        {/each}
      </ul>
    {/if}
  </footer>
</div></Card>
</section>

<style>
  /* Header, fields, and footer are rows split by 1px dividers, each padded like the Sources table's cells. */
  .import { display: grid; min-width: 0; }
  .import > * { padding: var(--space-pane) var(--pane-pad-x); min-width: 0; }
  .import > * + * { border-top: 1px solid var(--border-muted); }
  header { display: flex; align-items: flex-start; gap: var(--space-group); color: var(--text-secondary); }
  /* The 16px icon centers on the title's 20px line. */
  header :global(svg) { flex: none; margin-top: 2px; }
  h3 { margin: 0; color: var(--text-primary); font-size: var(--type-body-size); font-weight: 600; line-height: var(--type-body-line); }
  /* A field's label (Meta, 600) is 4 above it; fields are 16 apart. */
  .fields { display: grid; gap: var(--space-pane); }
  label, .field { display: grid; gap: var(--space-tight); min-width: 0; color: var(--text-primary); font-size: var(--type-meta-size); font-weight: 600; line-height: var(--type-meta-line); }
  /* The button takes the field's height (32 in a dialog) instead of the 28 control height. */
  .submit { display: grid; grid-template-columns: 1fr auto; gap: var(--space-group); align-items: stretch; }
  footer { display: grid; gap: var(--space-group); justify-items: start; }
  ul { display: grid; gap: var(--space-tight); margin: 0; padding: 0; list-style: none; }
  p { margin: 0; color: var(--text-secondary); font-size: var(--type-meta-size); font-weight: 400; line-height: var(--type-meta-line); }
  p[role='alert'] { color: var(--status-error-ink); }
  .link { padding: 0; border: 0; background: none; color: var(--link-ink); font: inherit; font-size: var(--type-meta-size); line-height: var(--type-meta-line); text-align: start; cursor: pointer; }
  .link:hover:not(:disabled) { text-decoration: underline; }
  .link:disabled { color: var(--text-muted); cursor: default; }
  @media (max-width: 640px) { .submit { grid-template-columns: 1fr; justify-items: start; } }
</style>
