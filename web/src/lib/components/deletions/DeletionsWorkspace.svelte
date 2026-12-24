<script lang="ts" module>
  import type { ChipTone } from '@kenn-io/kit-ui';
  import { sentenceCase } from '../../explore/labels';

  const BATCH_STATUS: Readonly<Record<string, { label: string; tone: ChipTone }>> = {
    pending: { label: 'Staged', tone: 'info' },
    in_progress: { label: 'Deleting', tone: 'info' },
    completed: { label: 'Deleted', tone: 'success' },
    failed: { label: 'Failed', tone: 'danger' },
    cancelled: { label: 'Cancelled', tone: 'muted' },
  };

  function batchStatus(status: string, succeeded?: number): { label: string; tone: ChipTone } {
    // The list sends a success count only for failed batches.
    if (status === 'failed' && succeeded) return { label: 'Partly failed', tone: 'warning' };
    return Object.hasOwn(BATCH_STATUS, status)
      ? BATCH_STATUS[status]!
      : { label: sentenceCase(status), tone: 'neutral' };
  }
</script>

<script lang="ts">
  import { messageCount } from '../../util/format';
  import { Button, Checkbox, Chip, CopyCommand, CopyValue, LoadError, PageHeader, Table, TableHeaderCell } from '@kenn-io/kit-ui';
  import { onDestroy, onMount } from 'svelte';
  import { getDeletion } from '../../api/generated/api/api';
  import type { APIClient } from '../../api/client';
  import type { DeletionsController } from '../../deletions/controller.svelte';
  import type {
    DeletionManifestSummary as GeneratedDeletionManifestSummary,
    DeletionManifestDetail,
  } from '../../api/generated/models';
  import { formatBytes, formatDateTime } from '../../util/format';
  import { EmptyState } from '@kenn-io/kit-ui';
  import SidePanel from '../common/SidePanel.svelte';
  import Dialog from '../common/Dialog.svelte';
  import InlineNotice from '../common/InlineNotice.svelte';

  type Batch = GeneratedDeletionManifestSummary;
  const DELETE_COMMAND = 'msgvault delete-staged';
  let { client, controller, onChanged = () => undefined }: { client: APIClient; controller: DeletionsController; onChanged?: () => void } = $props();
  const batches = $derived(controller.batches);
  const loading = $derived(controller.loading);
  let selectedID = $state<string>();
  let panelDetail = $state<DeletionManifestDetail>();
  let detailError = $state('');
  let showCancelled = $state(false);
  let cancelError = $state('');
  let confirmCancel = $state<Batch>();
  let cancelling = $state(false);
  let detailGeneration = 0;
  let detailRequest: AbortController | undefined;
  onDestroy(close);

  const cancelledCount = $derived(batches.filter((batch) => batch.status === 'cancelled').length);
  const rows = $derived(
    batches.filter(
      (batch) => showCancelled || batch.status !== 'cancelled',
    ),
  );

  onMount(() => void load());
  async function load(): Promise<void> { await controller.refresh(); }
  const selectedBatch = $derived(batches.find(batch => batch.id === selectedID));
  const selectedState = $derived(selectedBatch && `${selectedBatch.status} ${selectedBatch.succeeded}`);
  $effect(() => {
    if (selectedID && selectedState) void readDetail(selectedID);
  });
  function open(batch: Batch): void {
    if (selectedID === batch.id) { close(); return; }
    selectedID = batch.id;
  }
  async function readDetail(id: string): Promise<void> {
    const generation = ++detailGeneration;
    detailRequest?.abort();
    panelDetail = undefined;
    detailError = '';
    const request = detailRequest = new AbortController();
    try {
      const { data } = await getDeletion({ id }, { ...client, signal: request.signal });
      if (generation !== detailGeneration || request.signal.aborted) return;
      panelDetail = data;
      if (!data) detailError = "Can't load batch details.";
    } catch {
      if (generation !== detailGeneration || request.signal.aborted) return;
      panelDetail = undefined;
      detailError = "Can't load batch details.";
    }
  }
  function close(): void { detailGeneration++; detailRequest?.abort(); selectedID = undefined; }

  async function cancelManifest(): Promise<void> {
    if (!confirmCancel || cancelling) return;
    const batch = confirmCancel;
    cancelling = true;
    cancelError = '';
    try {
      await controller.cancel(batch.id);
      confirmCancel = undefined;
      onChanged();
    } catch (cause) {
      cancelError = cause instanceof Error ? cause.message : "Can't cancel the batch.";
    } finally { cancelling = false; }
  }

  function cancelPrompt(batch: Batch): string {
    // The count keeps changing while a batch runs, and the list omits it.
    const remaining = batch.status === 'in_progress' ? 'messages'
      : batch.succeeded ? messageCount(batch.message_count - batch.succeeded) : undefined;
    return remaining
      ? `Cancel deletion of the remaining ${remaining}? Messages already deleted stay deleted.`
      : `Cancel deletion of ${messageCount(batch.message_count)} from the source?`;
  }

  const cancellable = (status: string): boolean => ['pending', 'in_progress', 'failed'].includes(status);
</script>

<main class="deletions touch-controls" aria-label="Staged deletions">
  <PageHeader title="Staged deletions">
    {#snippet actions()}
      {#if cancelledCount > 0}
        <Checkbox bind:checked={showCancelled} label={`Show cancelled (${cancelledCount})`} />
      {/if}
    {/snippet}
  </PageHeader>
  {#if controller.loadFailure && batches.length > 0}
    <InlineNotice message="Can't load staged deletions." actionLabel="Retry" onaction={() => void load()} />
  {/if}

  {#if loading}
    <p class="muted" role="status">Loading…</p>
  {:else if controller.loadFailure && batches.length === 0}
    {@const failure = controller.loadFailure}
    <LoadError title={failure?.explained && failure.message ? failure.message : "Can't load staged deletions"} message={failure?.message} code={failure?.code}
      unreachable={failure?.unreachable} onretry={() => void load()} align="top" />
  {:else if rows.length === 0}
    <EmptyState title="Nothing staged" />
  {:else}
    <Table aria-label="Staged deletions" zebra={false} class="batch-table" unsorted>
      {#snippet header()}
        <TableHeaderCell label="Date" />
        <TableHeaderCell label="Messages" />
        <TableHeaderCell label="Account" />
        <TableHeaderCell label="Status" />
      {/snippet}
      {#each rows as batch (batch.id)}
        {@const chip = batchStatus(batch.status, batch.succeeded)}
        <tr class:selected={selectedID === batch.id} aria-selected={selectedID === batch.id} onclick={() => void open(batch)}>
          <td>
            <button
              type="button"
              class="row-button"
              aria-label={`Open batch from ${formatDateTime(batch.created_at)}`}
              onclick={(event) => {
                event.stopPropagation();
                void open(batch);
              }}>{formatDateTime(batch.created_at)}</button
            >
          </td>
          <td>{batch.message_count.toLocaleString()}</td>
          <td>{batch.account || 'Account unavailable'}</td>
          <td><Chip size="sm" tone={chip.tone} dot uppercase={false}>{chip.label}</Chip></td>
        </tr>
      {/each}
    </Table>
  {/if}

  <footer class="end">
    <CopyCommand command={DELETE_COMMAND} />
  </footer>
</main>

{#snippet cancelAction()}
  <Button
    tone="danger"
    surface="soft"
    label="Cancel batch"
    onclick={() => { cancelError = ''; confirmCancel = batches.find((batch) => batch.id === selectedID); }}
  />
{/snippet}

{#if selectedID && selectedBatch}
  {@const status = panelDetail?.status ?? selectedBatch.status}
  {@const chip = batchStatus(status, panelDetail?.execution?.succeeded ?? selectedBatch.succeeded)}
  <SidePanel
    title={`Staged ${formatDateTime(selectedBatch.created_at)}`}
    onclose={close}
    footer={cancellable(status) ? cancelAction : undefined}
  >
    <div class="panel touch-controls">
      {#if detailError}<InlineNotice message={detailError} actionLabel="Retry" onaction={() => void readDetail(selectedID!)} />{/if}
      <div class="line">
        <Chip size="sm" tone={chip.tone} dot uppercase={false}>{chip.label}</Chip>
        {#if panelDetail}<span class="muted">{panelDetail.account || 'Account unavailable'}</span>
        {:else if !detailError}<span class="muted">Loading…</span>{/if}
      </div>
      {#if panelDetail?.description}<p>{panelDetail.description}</p>{/if}
      <section class="block" aria-label="Messages">
        <h3>{messageCount(selectedBatch.message_count)}</h3>
        {#if panelDetail?.summary}
          <span class="muted">
            {formatBytes(panelDetail.summary.total_size_bytes)}{#if panelDetail.summary.date_range?.[0]} · {panelDetail.summary.date_range[0].slice(0, 10)} to {panelDetail.summary.date_range[1]?.slice(0, 10)}{/if}
          </span>
          {#if panelDetail.summary.top_senders?.length}
            <ul class="senders">
              {#each panelDetail.summary.top_senders as sender (sender.sender)}
                <li><span>{sender.sender}</span><span class="muted">{sender.count.toLocaleString()}</span></li>
              {/each}
            </ul>
          {/if}
        {/if}
      </section>
      {#if panelDetail?.execution}
        <span class="muted">
          {panelDetail.execution.succeeded.toLocaleString()} deleted · {panelDetail.execution.failed.toLocaleString()} failed
        </span>
        {#if panelDetail.execution.failed_ids?.length}
          <section class="block" aria-label="Failed message IDs">
            <h3>Failed message IDs</h3>
            {#each panelDetail.execution.failed_ids as id}<code>{id}</code>{/each}
          </section>
        {/if}
      {/if}
      <div class="id">
        <span class="muted">Batch ID</span>
        <CopyValue value={selectedBatch.id} label="batch ID" ariaLabel="Copy batch ID" wrap />
      </div>
    </div>
  </SidePanel>
{/if}

{#if confirmCancel}
  <Dialog title="Cancel deletion batch?" onclose={() => { if (!cancelling) confirmCancel = undefined; }} cancelLabel="Keep staged" cancelDisabled={cancelling} primaryLabel={cancelling ? 'Cancelling…' : 'Cancel batch'} primaryDisabled={cancelling} onprimary={() => void cancelManifest()}>
    <p>{cancelPrompt(batches.find((batch) => batch.id === confirmCancel?.id) ?? confirmCancel)}</p>
    {#if cancelError}<p role="alert">{cancelError}</p>{/if}
  </Dialog>
{/if}

<style>
  .deletions > :global(.kit-page-header) {
    --page-header-parent-gap: var(--section-gap);
  }

  .deletions {
    display: flex;
    min-height: 0;
    flex: 1;
    flex-direction: column;
    gap: var(--section-gap);
    padding: var(--space-5) var(--page-gutter) var(--space-4);
  }
  .muted {
    margin: 0;
    color: var(--text-muted);
    font-size: var(--font-size-sm);
  }
  :global(.kit-table-wrapper.batch-table) {
    min-height: 0;
    flex: 0 1 auto;
    border: 1px solid var(--border-muted);
    border-radius: var(--radius-md);
  }
  :global(.batch-table .kit-table) {
    background: var(--bg-surface);
  }
  :global(.batch-table tbody td),
  :global(.batch-table thead th) {
    padding-inline: var(--pane-pad-x);
    vertical-align: middle;
  }
  :global(.batch-table tbody tr) {
    cursor: pointer;
  }
  tr.selected {
    background: var(--bg-surface-hover);
  }
  .row-button {
    padding: 0;
    border: 0;
    background: none;
    color: var(--text-primary);
    font: inherit;
    font-size: var(--font-size-md);
    font-weight: var(--font-weight-medium);
    cursor: pointer;
    text-align: left;
  }
  .row-button:focus-visible {
    outline: var(--focus-ring);
    outline-offset: 2px;
  }
  .end {
    margin-top: auto;
    padding-top: var(--section-gap);
  }
  .panel {
    display: grid;
    gap: var(--section-gap);
    padding: var(--pane-pad-y) var(--pane-pad-x);
  }
  .line {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--control-gap);
  }
  .block {
    display: grid;
    gap: var(--field-gap);
  }
  h3 {
    margin: 0;
    font-size: var(--font-size-md);
    font-weight: var(--font-weight-semibold);
  }
  .senders {
    display: grid;
    gap: var(--label-gap);
    margin: 0;
    padding: 0;
    list-style: none;
    font-size: var(--font-size-sm);
  }
  .senders li {
    display: flex;
    justify-content: space-between;
    gap: var(--control-gap);
  }
  .id {
    display: grid;
    justify-items: start;
    gap: var(--label-gap);
  }
  code {
    min-width: 0;
    overflow-wrap: anywhere;
    font-family: var(--font-mono);
    font-size: var(--font-size-xs);
  }
</style>
