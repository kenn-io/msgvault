<script lang="ts">
  import { Button, SelectDropdown } from '@kenn-io/kit-ui';
  import { listCLIAccounts, repairAccountAttribution } from '../../api/generated/api/api';
  import type { CliAccountResponse } from '../../api/generated/models';
  import type { APIClient } from '../../api/client';
  import type { ExploreFilter } from '../../explore/models';
  import { sameFilterID } from '../../explore/models';
  import { sourceMailbox } from '../../sources/labels';

  let {
    client,
    filters,
    onChange,
    showSingleMailbox = false,
    showLabel = true,
  }: {
    client: APIClient;
    filters: ExploreFilter[];
    onChange: (filters: ExploreFilter[]) => void;
    showSingleMailbox?: boolean;
    /** False shows the bare picker, always, to stand in for a heading. */
    showLabel?: boolean;
  } = $props();
  type Option = { value: string; label: string; sourceID: string };

  // Waits between catalog reads while the daemon reports the account catalog
  // unavailable, so the picker recovers once a slow first read finishes.
  const retryDelaysMs = [2000, 5000, 10000, 20000, 30000];
  const retryWindowMs = 300000;

  let options = $state<Option[]>([]);
  // Every catalog entry by key, including those a source does not list
  // because its mail is not divided, so a saved pick keeps its label.
  let known = $state(new Map<string, Option>());
  let loading = $state(true);
  let error = $state('');
  let pending = $state<{ id: number; email: string; count: number }[]>([]);
  let repairing = $state<number[]>([]);
  let requested = $state<number[]>([]);
  let repairError = $state('');
  let retryRepair: (id: number) => void = () => {};
  let reread: () => void = () => {};
  let unavailable = $state(false);
  let retrying = $state(false);
  const selected = $derived(filters.find((f) => f.dimension === 'account')?.values[0] ?? '');
  const sourceIDs = $derived(filters.filter((f) => f.dimension === 'source').flatMap((f) => f.values));
  const visibleOptions = $derived([
    { value: '', label: 'All accounts' },
    ...options.filter((o) => sourceIDs.length === 0 || includesSource(o.sourceID) || o.value === selected),
    ...(selected && !loading && !options.some((o) => o.value === selected)
      ? [known.get(selected) ?? { value: selected, label: `${selected} (unavailable)` }]
      : []),
  ]);

  // A pick from a source the source filter no longer includes would only
  // empty the results, so it is dropped.
  $effect(() => {
    if (!selected || sourceIDs.length === 0) return;
    const pick = known.get(selected);
    if (pick && !includesSource(pick.sourceID)) select('');
  });

  function includesSource(id: string): boolean {
    return sourceIDs.some((sourceID) => sameFilterID(sourceID, id));
  }

  // List a source's children when they divide its mail, or when some of it
  // has no confirmed account or still waits for repair.
  function showChildren(account: CliAccountResponse): boolean {
    const children = account.virtual_accounts ?? [];
    const mailbox = sourceMailbox(account.email);
    let named = 0;
    for (const child of children) {
      if (child.unattributed) {
        if (child.message_count + child.source_deleted_count > 0 || (child.pending_count ?? 0) > 0) return true;
      } else if ((child.account_address ?? '').toLowerCase() !== mailbox) {
        return true;
      } else {
        named += 1;
      }
    }
    return named > 1;
  }

  function readOptions(accounts: CliAccountResponse[]): {
    options: Option[];
    known: Map<string, Option>;
    pending: { id: number; email: string; count: number }[];
  } {
    const pendingCounts: { id: number; email: string; count: number }[] = [];
    const all = new Map<string, Option>();
    const read = accounts.flatMap((account) => {
      const children = account.virtual_accounts ?? [];
      const count = children.reduce((total, child) => total + (child.pending_count ?? 0), 0);
      if (count > 0) pendingCounts.push({ id: account.id, email: account.email, count });
      const entries = children.map((child) => {
        const name = child.unattributed ? 'Unattributed' : (child.account_address ?? '');
        return {
          value: child.key,
          label: `${account.email} / ${name} (${child.message_count})`,
          sourceID: String(child.source_id),
        };
      });
      for (const entry of entries) all.set(entry.value, entry);
      return showSingleMailbox || showChildren(account) ? entries : [];
    });
    return { options: read, known: all, pending: pendingCounts };
  }

  $effect(() => {
    const lifetime = new AbortController();
    let controller = new AbortController();
    let timer: ReturnType<typeof setTimeout> | undefined;
    let attempt = 0;
    let retryUntil = Date.now() + retryWindowMs;
    let shown = 0;
    let blocked = false;

    const scheduleRetry = (failed = false): void => {
      clearTimeout(timer);
      if (blocked || lifetime.signal.aborted) return;
      // Reread only while something is still settling; an idle catalog stays put.
      if (pending.length === 0 && !unavailable && !failed) {
        attempt = 0;
        retryUntil = Date.now() + retryWindowMs;
        retrying = false;
        return;
      }
      const delay = retryDelaysMs[Math.min(attempt++, retryDelaysMs.length - 1)];
      retrying = (!failed && !unavailable) || Date.now() + delay <= retryUntil;
      if (retrying) timer = setTimeout(load, delay);
    };
    const load = (): void => {
      controller.abort();
      controller = new AbortController();
      const signal = controller.signal;
      void listCLIAccounts({ ...client, signal }).then(({ data, response }) => {
        if (signal.aborted) return;
        if (response.status === 401 || response.status === 403) {
          blocked = true;
          retrying = false;
          error = 'Unable to load accounts.';
          return;
        }
        if (!data) {
          if (!unavailable && pending.length === 0) error = 'Unable to load accounts.';
          scheduleRetry(true);
          return;
        }
        error = '';
        const read = readOptions(data.accounts);
        unavailable = data.virtual_accounts_unavailable === true;
        if (!unavailable || shown === 0) {
          options = read.options;
          known = read.known;
          pending = read.pending;
          requested = requested.filter((id) => read.pending.some((source) => source.id === id));
          shown = read.options.length;
        }
        if (!unavailable) retryUntil = Date.now() + retryWindowMs;
        scheduleRetry();
      }).catch((cause: unknown) => {
        if (signal.aborted) return;
        if (!unavailable && pending.length === 0) error = cause instanceof Error ? cause.message : 'Unable to load accounts.';
        scheduleRetry(true);
      }).finally(() => {
        if (!signal.aborted) loading = false;
      });
    };
    retryRepair = (id: number): void => {
      clearTimeout(timer);
      retryUntil = Date.now() + retryWindowMs;
      attempt = 0;
      repairError = '';
      requested = requested.filter((sourceID) => sourceID !== id);
      repairing = [...repairing, id];
      controller.abort();
      void repairAccountAttribution({ sourceId: id }, { ...client, signal: lifetime.signal }).then(({ response }) => {
        if (!response.ok) throw new Error('Repair failed');
        if (!lifetime.signal.aborted) requested = [...requested, id];
      }).catch(() => {
        if (!lifetime.signal.aborted) repairError = 'Unable to retry account matching.';
      }).finally(() => {
        if (!lifetime.signal.aborted) {
          repairing = repairing.filter((sourceID) => sourceID !== id);
          load();
        }
      });
    };
    reread = load;
    loading = true;
    error = '';
    load();
    return () => {
      lifetime.abort();
      controller.abort();
      clearTimeout(timer);
    };
  });

  // A sync can add an account at any time, so opening the picker reads the
  // catalog again. Keyboard focus covers a picker the user is about to open; a
  // pointer's focus is not visible, and its press has already read it.
  function rereadOnOpen(event: Event): void {
    const trigger = (event.target as Element).closest('[aria-haspopup="listbox"]');
    if (!trigger) return;
    // An open list owns its keys, and focus returning from a pick is not an opening.
    if (event.type !== 'pointerdown' && trigger.getAttribute('aria-expanded') === 'true') return;
    if (event instanceof KeyboardEvent && !['Enter', ' ', 'ArrowDown', 'ArrowUp'].includes(event.key)) return;
    reread();
  }

  function select(value: string): void {
    const other = filters.filter((f) => f.dimension !== 'account');
    onChange(value ? [...other, { dimension: 'account', values: [value] }] : other);
  }
</script>

{#if !showLabel || options.length > 0 || selected || error || unavailable || pending.length > 0}
  <div class="account-filter">
    <label onpointerdown={rereadOnOpen} onkeydowncapture={rereadOnOpen}
      onfocusin={(event) => (event.target as Element).matches(':focus-visible') && rereadOnOpen(event)}>
      {#if showLabel}<span>Account:</span>{/if}
      <SelectDropdown title="Account" options={visibleOptions} value={selected} disabled={loading} onchange={select} />
    </label>
    {#if error}<span role="alert">{error}</span>{/if}
    {#if unavailable}<span role="status">{retrying ? 'Loading accounts…' : 'Accounts unavailable'}</span>{/if}
    {#if repairError}<span role="alert">{repairError}</span>{/if}
    {#each pending as source (source.id)}
      <div class="pending-source">
        <span role="status">{source.email}: {source.count} {source.count === 1 ? 'message' : 'messages'} to match.</span>
        <div class="retry-line">
          <Button size="sm" surface="soft" label={repairing.includes(source.id) ? 'Retrying…' : 'Retry'} disabled={repairing.includes(source.id)} onclick={() => retryRepair(source.id)} />
          {#if requested.includes(source.id)}<span role="status">Retry requested</span>{/if}
        </div>
      </div>
    {/each}
  </div>
{/if}

<style>
  .account-filter,
  label {
    display: flex;
    align-items: center;
    gap: var(--space-2);
  }
  .account-filter {
    flex-wrap: wrap;
  }
  .pending-source {
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    flex-basis: 100%;
    gap: var(--space-2);
  }
  .pending-source + .pending-source {
    margin-top: var(--space-2);
  }
  .retry-line {
    display: flex;
    align-items: center;
    gap: var(--space-2);
  }
  span {
    color: var(--text-muted);
  }
</style>
