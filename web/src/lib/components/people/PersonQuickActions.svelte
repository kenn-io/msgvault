<script lang="ts">
  import { Button, Menu, MenuContent, MenuItem, MenuTrigger } from '@kenn-io/kit-ui';
  import type { ContactRoutes } from '../../people/contact-links';

  let { name, routes, open = (href: string) => window.location.assign(href) }:
    { name: string; routes: ContactRoutes; open?: (href: string) => void } = $props();
  const actions = $derived([
    { label: 'Call', routes: routes.call, choice: 'a number' },
    { label: 'Message', routes: routes.message, choice: 'a number' },
    { label: 'Email', routes: routes.email, choice: 'an address' }
  ].filter(action => action.routes.length));
</script>

{#if actions.length}
  <div class="quick-actions touch-controls" role="group" aria-label="Quick actions">
    {#each actions as action (action.label)}
      {#if action.routes.length === 1}
        <Button class="quick-action" surface="soft" size="lg" label={action.label} ariaLabel={`${action.label} ${name}`} onclick={() => open(action.routes[0].href)} />
      {:else}
        <Menu class="quick-action-menu">
          <MenuTrigger class="quick-action" ariaLabel={`${action.label} ${name}, choose ${action.choice}`}>{action.label}</MenuTrigger>
          <MenuContent class="quick-action-choices" ariaLabel={`${action.label} ${name}`}>
            {#each action.routes as route (route.href)}
              <MenuItem textValue={route.label} onselect={() => open(route.href)}>{route.label}</MenuItem>
            {/each}
          </MenuContent>
        </Menu>
      {/if}
    {/each}
  </div>
{/if}

<style>
  .quick-actions { display: grid; grid-auto-flow: column; grid-auto-columns: minmax(0, 1fr); gap: var(--space-group); padding: var(--space-group) var(--space-pane); }
  .quick-actions :global(.quick-action) { width: 100%; min-width: 0; }
  .quick-actions :global(.kit-menu__trigger.quick-action:not([aria-expanded="true"])) { background: color-mix(in srgb, var(--text-muted) 8%, var(--bg-raised, var(--bg-inset))); }
  .quick-actions :global(.quick-action-choices) { width: min(320px, calc(100vw - 16px)); }
  @media (max-width: 640px) { .quick-actions { padding-inline: var(--page-gutter); } }
</style>
