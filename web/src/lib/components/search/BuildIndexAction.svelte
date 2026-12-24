<script lang="ts">
  import { Button } from '@kenn-io/kit-ui';

  let { onconfirm, label = 'Build index', size = 'md', surface = 'outline', ariaLabel = 'Build index', disabled = false, resumable = false }: {
    onconfirm: () => void;
    label?: string;
    size?: 'sm' | 'md';
    surface?: 'outline' | 'soft';
    ariaLabel?: string;
    disabled?: boolean;
    /** The build continues an unfinished index if its settings and account scope still match. */
    resumable?: boolean;
  } = $props();
  let confirming = $state(false);
</script>

<span class="build-index-action">
  {#if confirming}
    <span>{resumable ? "Build the semantic index? Any finished work is kept if your settings and account scope still match." : 'Start a full rebuild of the semantic index?'}</span>
    <Button label="Cancel" {size} {disabled} tone="neutral" surface="outline" onclick={() => (confirming = false)} />
    <Button label={resumable ? 'Confirm build' : 'Confirm full rebuild'} {size} {disabled} tone="info" surface="solid" onclick={() => { confirming = false; onconfirm(); }} />
  {:else}
    <Button {label} {ariaLabel} {size} {disabled} tone="info" {surface} onclick={() => (confirming = true)} />
  {/if}
</span>

<style>
  .build-index-action {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--control-gap);
  }
</style>
