<script lang="ts" module>
  export interface SelectionItem {
    key: string;
    title: string;
    group: string;
  }

  export interface SelectionGroup {
    id: string;
    title: string;
  }

  export type SelectionMode = 'except' | 'only';

  /** The mode the saved lists describe: a non-empty include list means only those. */
  export function modeOf(included: readonly string[]): SelectionMode {
    return included.length > 0 ? 'only' : 'except';
  }

  export function toggled(keys: readonly string[], key: string): string[] {
    return keys.includes(key) ? keys.filter((item) => item !== key) : [...keys, key];
  }
</script>

<script lang="ts">
  import { Chip, ChipStack, FilterDropdown, RadioGroup, type FilterDropdownSection } from '@kenn-io/kit-ui';
  import type { Snippet } from 'svelte';

  let {
    noun,
    items,
    groups,
    included,
    excluded,
    allowOnly = true,
    mode: chosenMode = $bindable(),
    onchange,
    onblock,
    actions,
    messages,
  }: {
    /** Plural noun for the items, such as "chats" or "channels". */
    noun: string;
    items: readonly SelectionItem[];
    groups: readonly SelectionGroup[];
    included: readonly string[];
    excluded: readonly string[];
    /** False for sources that can only skip items, such as mail folders. */
    allowOnly?: boolean;
    /** The mode the user chose; bind it to keep the choice when the picker remounts. */
    mode?: SelectionMode;
    onchange: (included: string[], excluded: string[]) => void;
    /** Reports why the selection cannot be saved, or undefined when it can. */
    onblock?: (reason: string | undefined) => void;
    actions?: Snippet;
    messages?: Snippet;
  } = $props();

  const mode = $derived<SelectionMode>(allowOnly ? (chosenMode ?? modeOf(included)) : 'except');
  const selected = $derived([...new Set(mode === 'only' ? included.filter((key) => !excluded.includes(key)) : excluded)]);
  const titles = $derived(new Map(items.map((item) => [item.key, item.title])));
  const empty = $derived(mode === 'only' && selected.length === 0 ? `Choose at least one of the ${noun} to sync.` : undefined);
  // Only a selection the user made blocks Save; a saved config shows the warning but stays as it is.
  const blocked = $derived(chosenMode ? empty : undefined);

  $effect(() => onblock?.(blocked));

  function writeSelection(keys: string[], target: SelectionMode) {
    chosenMode = target;
    if (target === 'only') onchange(keys, []);
    else onchange([], keys);
  }

  function switchMode(next: SelectionMode) {
    if (next === mode) return;
    chosenMode = next;
    onchange([], []);
  }

  const sections = $derived.by<FilterDropdownSection[]>(() => {
    const item = (key: string, title: string) => ({
      id: key,
      label: title,
      description: key,
      active: mode === 'only' && selected.includes(key),
      excluded: mode === 'except' && selected.includes(key),
      onSelect: () => writeSelection(toggled(selected, key), mode),
    });
    const known = new Set(items.map((entry) => entry.key));
    const out: FilterDropdownSection[] = groups
      .map((group) => ({ title: group.title, items: items.filter((entry) => entry.group === group.id).map((entry) => item(entry.key, entry.title)) }))
      .filter((section) => section.items.length > 0);
    const unknown = selected.filter((key) => !known.has(key));
    if (unknown.length > 0) out.push({ title: 'Not in the list', items: unknown.map((key) => item(key, key)) });
    return out;
  });

  const summary = $derived(
    selected.length === 0 ? (mode === 'only' ? '' : `All ${noun}`) : mode === 'only' ? `Only these ${noun}` : `All ${noun} except`,
  );
</script>

<div class="selection">
  {#if allowOnly}
    <RadioGroup
      legend="Sync"
      options={[
        { value: 'except', label: `All ${noun} except selected` },
        { value: 'only', label: `Only selected ${noun}` },
      ]}
      value={mode}
      onchange={(value) => value && switchMode(value as SelectionMode)}
    />
  {/if}
  <div class="selection__bar">
    <FilterDropdown
      label={mode === 'only' ? `Choose ${noun}` : 'Choose exceptions'}
      showBadge={false}
      excludedLabel="not synced"
      {sections}
      searchable
      searchPlaceholder={`Search ${noun}`}
      emptyLabel={items.length === 0 ? `No ${noun} yet.` : `No matching ${noun}`}
      minWidth="22rem"
      resetLabel="Clear selection"
      onReset={() => writeSelection([], mode)}
    />
    {@render actions?.()}
  </div>
  {@render messages?.()}
  {#if empty}
    <p class="selection__blocked" role="alert">{empty}</p>
  {:else}
    <div class="selection__summary">
      <span class="selection__label">{summary}</span>
      {#if selected.length > 0}
        <ChipStack items={selected} wrap size="sm" maxVisible={12} ariaLabel={summary}>
          {#snippet chip(key)}
            <Chip size="sm" tone="neutral" uppercase={false} title={key}>{titles.get(key) ?? key}</Chip>
          {/snippet}
        </ChipStack>
      {/if}
    </div>
  {/if}
</div>

<style>
  .selection {
    display: grid;
    gap: var(--space-3);
    max-width: 36rem;
  }
  .selection__bar {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-3);
  }
  :global(.kit-settings__scroll:has(.selection__bar .kit-filter-dropdown__panel)) {
    overflow-anchor: none;
  }
  .selection__bar :global(.kit-filter-dropdown__panel) {
    width: min(22rem, var(--kit-filter-dropdown-max-width, calc(100vw - 16px)));
  }
  .selection__summary {
    display: grid;
    gap: var(--space-2);
  }
  .selection__label {
    color: var(--text-muted);
    font-size: var(--font-size-sm);
  }
  .selection__blocked {
    margin: 0;
    color: var(--accent-amber);
    font-size: var(--font-size-sm);
  }
</style>
