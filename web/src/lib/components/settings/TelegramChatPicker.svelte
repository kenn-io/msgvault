<script lang="ts" module>
  import type { TelegramChat } from '../../api/generated/models';

  const GROUPS = [
    { id: 'private', title: 'People' },
    { id: 'group', title: 'Groups' },
    { id: 'channel', title: 'Channels' },
    { id: 'bot', title: 'Bots' },
    { id: 'saved', title: 'Saved Messages' },
  ];

  /** One chat per key; a later list wins, so Telegram replaces archived titles. */
  export function mergeChats(...lists: readonly (readonly TelegramChat[])[]): TelegramChat[] {
    const byKey = new Map<string, TelegramChat>();
    for (const chat of lists.flat()) byKey.set(chat.key, chat);
    return [...byKey.values()].sort((a, b) => a.title.localeCompare(b.title));
  }

  /** Puts chats with a username last, so a merge keeps the username that another archive recorded. */
  export function usernamesLast(chats: readonly TelegramChat[]): TelegramChat[] {
    return [...chats].sort((a, b) => Number(Boolean(a.username)) - Number(Boolean(b.username)));
  }
</script>

<script lang="ts">
  import { Button } from '@kenn-io/kit-ui';
  import { onDestroy } from 'svelte';
  import RefreshCwIcon from '@lucide/svelte/icons/refresh-cw';
  import type { APIClient } from '../../api/client';
  import { listTelegramChats, refreshTelegramChats } from '../../api/generated/api/api';
  import type { TelegramChatsAccountError } from '../../api/generated/models';
  import SyncSelection, { type SelectionMode } from './SyncSelection.svelte';

  let {
    client,
    included,
    excluded,
    mode = $bindable(),
    onchange,
    onblock,
  }: {
    client: APIClient;
    included: readonly string[];
    excluded: readonly string[];
    mode?: SelectionMode;
    onchange: (included: string[], excluded: string[]) => void;
    onblock?: (reason: string | undefined) => void;
  } = $props();

  let archived = $state<TelegramChat[]>([]);
  let live = $state<Record<string, TelegramChat[]>>({});
  let accountErrors = $state<TelegramChatsAccountError[]>([]);
  let requestError = $state('');
  let refreshing = $state(false);
  let refreshed = $state(false);
  let refreshController: AbortController | undefined;

  onDestroy(() => refreshController?.abort());

  const chats = $derived(mergeChats(archived, ...Object.values(live)));
  const items = $derived(chats.map((chat) => ({ key: chat.key, title: chat.username ? `${chat.title} @${chat.username}` : chat.title, group: chat.type })));
  const failed = $derived(accountErrors.length > 0 || requestError !== '');

  let localError = $state('');
  let localAttempt = $state(0);

  $effect(() => {
    void localAttempt;
    const controller = new AbortController();
    localError = '';
    listTelegramChats({ ...client, signal: controller.signal })
      .then(({ data }) => {
        if (data) archived = usernamesLast(data.chats);
        else localError = 'Could not load the archived chats.';
      })
      .catch(() => {
        if (!controller.signal.aborted) localError = 'Could not load the archived chats.';
      });
    return () => controller.abort();
  });

  async function refresh() {
    refreshing = true;
    refreshed = false;
    requestError = '';
    try {
      refreshController = new AbortController();
      const { data, response, error } = await refreshTelegramChats({ ...client, signal: refreshController.signal });
      if (!response.ok || !data) {
        requestError = error?.message ?? 'Could not refresh the chat list.';
        return;
      }
      if (data.chats.length === 0 && data.errors.length === 0) {
        requestError = 'No Telegram account. Add one with msgvault add-telegram.';
        return;
      }
      const failedAccounts = new Set(data.errors.map((failure) => failure.account));
      const next = Object.fromEntries(Object.entries(live).filter(([account]) => failedAccounts.has(account)));
      for (const chat of data.chats) (next[chat.account] ??= []).push(chat);
      live = next;
      accountErrors = data.errors;
      refreshed = true;
    } catch {
      requestError = 'Could not refresh the chat list.';
    } finally {
      refreshing = false;
    }
  }
</script>

<SyncSelection noun="chats" bind:mode {items} groups={GROUPS} {included} {excluded} {onchange} {onblock}>
  {#snippet actions()}
    <Button
      size="sm"
      surface="soft"
      label={failed ? 'Retry refresh' : 'Refresh chat list'}
      busy={refreshing}
      busyLabel="Refreshing chat list"
      title="Ask Telegram for the current list of chats"
      onclick={() => void refresh()}
    >
      <RefreshCwIcon size={14} aria-hidden="true" />
    </Button>
    <span class="status" role="status">
      {#if refreshing}Refreshing…{:else if refreshed && !failed}Chat list updated{/if}
    </span>
  {/snippet}
  {#snippet messages()}
    {#if localError}
      <p class="error" role="alert">
        {localError}
        <Button size="sm" surface="soft" label="Load again" onclick={() => localAttempt++} />
      </p>
    {/if}
    {#if requestError}<p class="error" role="alert">{requestError}</p>{/if}
    {#each accountErrors as failure (failure.account)}
      <p class="error" role="alert">{failure.account}: {failure.message}</p>
    {/each}
  {/snippet}
</SyncSelection>

<style>
  .status {
    color: var(--text-muted);
    font-size: var(--font-size-sm);
  }
  .error {
    margin: 0;
    color: var(--accent-red);
    font-size: var(--font-size-sm);
  }
</style>
