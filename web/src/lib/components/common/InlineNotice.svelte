<script lang="ts">
  import type { Snippet } from 'svelte';
  import { Disclosure, Notice, overlayScrollbars, type NoticeTone } from '@kenn-io/kit-ui';

  interface Props {
    tone?: NoticeTone;
    /** One sentence that says what happened. */
    message: string;
    children?: Snippet;
    /** The original error, folded under Details inside the notice. */
    details?: string;
    actionLabel?: string;
    onaction?: () => void;
    /** Text actions in place of the single action, left to right at the right of the sentence. */
    actions?: { label: string; onclick: () => void; disabled?: boolean }[];
  }

  let { tone = 'error', message, children = undefined, details = undefined, actionLabel = undefined, onaction = undefined, actions = undefined }: Props = $props();
  const buttons = $derived(actions?.length ? actions : actionLabel && onaction ? [{ label: actionLabel, onclick: onaction, disabled: false }] : []);
</script>

<div class="inline-notice">
  <Notice {tone}>
    {#if buttons.length}
      <div class="inline-notice__lead"><p>{message}</p><span>{#each buttons as action (action.label)}<button class="kit-control-states" type="button" disabled={action.disabled} onclick={action.onclick}>{action.label}</button>{/each}</span></div>
    {:else}<p>{message}</p>{/if}
    {@render children?.()}
    {#if details}<Disclosure variant="plain" title="Details"><pre {@attach overlayScrollbars()}>{details}</pre></Disclosure>{/if}
  </Notice>
</div>

<style>
  /* A box padded 12 all round, with related lines a group gap apart. The mark sits on the sentence's first line, and the
   * actions are underlined text at the right of the sentence, each with a control-height target that takes only one
   * line in layout, so they add no height. On a phone they move under the sentence, above Details.
   * Classes repeat to outrank Notice's scoped rules, which are as specific as a single class here. */
  .inline-notice { min-width: 0; }
  .inline-notice :global(.kit-notice.kit-notice) { grid-template-columns: auto minmax(0, 1fr); padding: var(--space-box); gap: var(--space-group); }
  /* kit-ui-check-ignore: Notice has no class prop for its tone heading, so the kit-sr-only recipe hides it from view while screen readers keep it. */
  .inline-notice :global(.kit-notice .kit-notice__tone.kit-notice__tone) { position: absolute; width: 1px; height: 1px; margin: -1px; padding: 0; overflow: hidden; clip-path: inset(50%); white-space: nowrap; border: 0; }
  .inline-notice :global(.kit-notice .kit-notice__mark.kit-notice__mark) { margin-top: calc((var(--type-meta-line) - 8px) / 2); }
  .inline-notice :global(.kit-notice .kit-notice__body.kit-notice__body) { display: grid; gap: var(--space-group); font-size: var(--type-meta-size); line-height: var(--type-meta-line); }
  .inline-notice__lead { --target-overhang: calc((var(--control-h) - var(--type-meta-line)) / 2); display: grid; grid-template-columns: minmax(0, 1fr) auto; align-items: start; gap: var(--space-group); }
  .inline-notice__lead span { display: flex; gap: var(--space-group); }
  .inline-notice__lead button { min-height: var(--control-h); margin: calc(-1 * var(--target-overhang)) 0; padding: 0; background: transparent; border: 0; border-radius: var(--radius-sm); color: var(--text-primary); cursor: pointer; font: inherit; font-size: var(--type-meta-size); line-height: var(--type-meta-line); text-decoration: underline; text-underline-offset: 3px; }
  .inline-notice__lead button:hover:not(:disabled) { text-decoration-thickness: 2px; }
  .inline-notice__lead button:disabled { color: var(--text-muted); cursor: default; text-decoration: none; }
  .inline-notice__lead button:focus-visible { outline: var(--focus-ring); outline-offset: 2px; }
  /* Details' summary pads 4 above and below its line: take that from the box's padding so the bottom matches the top, and pull the 14px chevron's drawn stroke, which sits 5px in from its box, onto the sentence's left edge. */
  .inline-notice :global(.kit-disclosure .kit-disclosure__summary.kit-disclosure__summary) { margin: calc(-1 * var(--space-2)) 0 calc(-1 * var(--space-2)) -5px; font-size: var(--type-meta-size); line-height: var(--type-meta-line); }
  @media (max-width: 640px) {
    .inline-notice__lead { grid-template-columns: minmax(0, 1fr); }
    .inline-notice__lead span { justify-self: start; }
  }
  @media (hover: none), (pointer: coarse) {
    :global(.touch-controls) .inline-notice { --control-h: 44px; }
  }
  p { margin: 0; }
  pre { max-height: 16rem; margin: 0; overflow: auto; white-space: pre-wrap; overflow-wrap: anywhere; font-size: var(--type-small-size); line-height: var(--type-small-line); }
</style>
