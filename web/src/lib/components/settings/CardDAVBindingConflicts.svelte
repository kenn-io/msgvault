<script lang="ts">
  import { Button, Spinner } from '@kenn-io/kit-ui';
  import type { Snippet } from 'svelte';

  import type { CardDAVController } from '../../carddav/controller.svelte';
  import type {
    CardDAVParticipantBindingConflict,
    CardDAVParticipantBindingConflictReason,
  } from '../../api/generated/models';

  let { controller, sentence }: { controller: CardDAVController; sentence: Snippet } = $props();

  // Keep in step with cardDAVParticipantBindingConflictExplanation in the CLI.
  const reasonCopy: Record<CardDAVParticipantBindingConflictReason, string> = {
    shared_address: 'address shared by multiple people',
    existing_person: 'participant already belongs to another person',
  };

  let preview = $state<Promise<CardDAVParticipantBindingConflict[]>>();

  function show(): void {
    preview = controller.previewBindingConflicts();
  }
</script>

<div class="binding-conflicts">
  <div class="row">
    {@render sentence()}
    <Button
      size="sm"
      label={preview ? 'Hide conflicts' : 'Show conflicts'}
      onclick={() => (preview ? (preview = undefined) : show())}
    />
  </div>
  {#if preview}
    <div class="preview">
      {#await preview}
        <p class="working"><Spinner size={14} label="Loading binding conflicts" /> Loading binding conflicts…</p>
      {:then conflicts}
        {#if conflicts.length === 0}
          <p>No binding conflicts remain.</p>
        {:else}
          <ul aria-label="CardDAV binding conflicts">
            {#each conflicts as conflict (conflict.participant_id)}
              <li>Participant {conflict.participant_id}: {reasonCopy[conflict.reason]}, people {conflict.person_ids.join(', ')}</li>
            {/each}
          </ul>
        {/if}
      {:catch}
        <div class="row">
          <p role="alert">Unable to load CardDAV binding conflicts.</p>
          <Button size="sm" label="Retry binding conflicts" onclick={show} />
        </div>
      {/await}
    </div>
  {/if}
</div>

<style>
  /* The open list sits close under its sentence and keeps a gap before the next row. */
  .binding-conflicts {
    display: grid;
    flex: 1;
    min-width: 0;
  }
  .preview {
    padding: var(--space-2) 0 var(--space-4);
  }
  .row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-3);
  }
  .working {
    display: flex;
    align-items: center;
    gap: var(--space-2);
  }
  p,
  ul {
    margin: 0;
    font-size: var(--font-size-sm);
  }
  ul {
    display: grid;
    gap: var(--space-3);
    padding: 0;
    list-style: none;
  }
  /* Wrapped lines indent under their item so items stay apart on narrow screens. */
  li {
    padding-left: var(--space-5);
    text-indent: calc(-1 * var(--space-5));
  }

  @media (max-width: 760px) {
    .row {
      align-items: flex-start;
      flex-direction: column;
    }
  }
</style>
