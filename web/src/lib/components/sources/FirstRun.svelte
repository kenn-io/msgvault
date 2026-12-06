<script lang="ts">
  import { onDestroy } from 'svelte';
  import { Button, Card, Tabs, copyToClipboard } from '@kenn-io/kit-ui';
  import CheckIcon from '@lucide/svelte/icons/check';
  import CopyIcon from '@lucide/svelte/icons/copy';
  import type { APIClient } from '../../api/client';
  import { ADD_SOURCE_KINDS, AGENT_SETUP_PROMPT, type CommandSourceKind } from '../../sources/add-source';
  import AddSourceSteps from './AddSourceSteps.svelte';
  import ImportMailFile from './ImportMailFile.svelte';

  interface Props {
    client: APIClient;
    /** Account registration started: keep setup mounted through registration and first sync. */
    onregistering?: () => void;
    /** An account is registered: its first sync runs here until Done. */
    onadded: () => void;
    /** Adding failed, possibly after the account was saved. */
    onpartial: () => void;
    ondone: () => void;
    onimport: () => void;
    onOpenContacts: () => void;
    onAnnounce?: (message: string) => void;
  }

  let { client, onregistering, onadded, onpartial, ondone, onimport, onOpenContacts, onAnnounce }: Props = $props();

  const DOCS = 'https://msgvault.io/docs';
  const OTHER_SOURCES = [
    { heading: 'Mail exports', links: [
      { label: 'Apple Mail', href: `${DOCS}/usage/importing/#import-emlx` },
      { label: 'EML files', href: `${DOCS}/usage/importing/#import-eml` },
      { label: 'Maildir', href: `${DOCS}/usage/importing/#import-maildir` },
    ] },
    { heading: 'Chats and texts', links: [
      { label: 'iMessage', href: `${DOCS}/usage/text-messages/#import-imessage` },
      { label: 'WhatsApp', href: `${DOCS}/usage/text-messages/#import-whatsapp` },
      { label: 'Telegram', href: `${DOCS}/usage/text-messages/#import-telegram` },
      { label: 'Slack', href: `${DOCS}/usage/slack/` },
      { label: 'Discord', href: `${DOCS}/usage/discord/` },
    ] },
    { heading: 'Calendars and contacts', links: [
      { label: 'Google Calendar', href: `${DOCS}/usage/calendar/` },
    ] },
  ];

  const mailKinds = ADD_SOURCE_KINDS.filter((kind): kind is CommandSourceKind => 'docs' in kind);
  const tabs = [...mailKinds.map(kind => ({ id: kind.id, label: kind.id === 'imap' ? 'IMAP' : kind.name })), { id: 'other', label: 'Other sources' }];
  let tab = $state('gmail');
  // Other tabs lock from registration on: leaving the tab would not stop the account being added.
  let added = $state(false), adding = $state(false);
  let primaryLabel = $state(''), primaryDisabled = $state(true), onprimary = $state<() => void>(() => {});
  const kind = $derived(mailKinds.find(item => item.id === tab));
  let destroyed = false;
  const startRegistration = () => { if (!destroyed) onregistering?.(); };
  const registered = () => { if (!added) { added = true; onadded(); } };

  const DOC_LINKS = [
    ...mailKinds.map(item => ({ label: `${item.id === 'imap' ? 'IMAP' : item.name} guide`, href: item.docs })),
    { label: 'Mail file imports', href: `${DOCS}/usage/importing/` },
    { label: 'All sources', href: `${DOCS}/guides/sources/` },
    { label: 'Agent quickstart', href: `${DOCS}/guides/agent-quickstart/` },
  ];
  // Backticked spans in the prompt are commands, shown as inline code.
  const promptParts = AGENT_SETUP_PROMPT.split('`');
  let copyOutcome = $state<string>();
  let copyReset: ReturnType<typeof setTimeout> | undefined;
  async function copyPrompt(): Promise<void> {
    copyOutcome = await copyToClipboard(AGENT_SETUP_PROMPT) ? 'Copied' : "Couldn't copy";
    onAnnounce?.(copyOutcome);
    clearTimeout(copyReset);
    copyReset = setTimeout(() => (copyOutcome = undefined), 2000);
  }
  onDestroy(() => { destroyed = true; clearTimeout(copyReset); });
</script>

<section class="first-run" aria-labelledby="first-run-heading">
  <header>
    <h2 id="first-run-heading">Add your first source</h2>
    <p>msgvault keeps a searchable copy of your mail and chats on the computer it runs on.</p>
  </header>

  <Card level="default" padding="none">
    <Tabs tabs={tabs.map(item => ({ ...item, disabled: (added || adding) && item.id !== tab }))} bind:value={tab} ariaLabel="Source kinds">
      {#snippet children(id)}
        <div class="panel">
          {#if kind}
            {#key id}<AddSourceSteps {kind} {client} {ondone} autofocus={false} onregistering={startRegistration} onadded={registered} {onpartial} bind:adding bind:primaryLabel bind:primaryDisabled bind:onprimary />{/key}
            {#if primaryLabel}<div><Button tone="info" surface="solid" label={primaryLabel} disabled={primaryDisabled} onclick={onprimary} /></div>{/if}
          {:else}
            <ImportMailFile {client} onstart={onimport} />
            <div class="groups">
              {#each OTHER_SOURCES as group (group.heading)}
                <div class="group">
                  <h3>{group.heading}</h3>
                  <ul>
                    {#each group.links as link (link.href)}<li><a href={link.href} target="_blank" rel="noreferrer">{link.label}</a></li>{/each}
                    {#if group === OTHER_SOURCES.at(-1)}<li><button type="button" class="link" onclick={onOpenContacts}>Contacts</button></li>{/if}
                  </ul>
                </div>
              {/each}
            </div>
          {/if}
        </div>
      {/snippet}
    </Tabs>
  </Card>

  <Card level="default" padding="none">
    <div class="agent">
      <div class="agent__head">
        <h3>Set up with your coding agent</h3>
        <Button size="sm" label={copyOutcome ?? 'Copy prompt'} onclick={() => void copyPrompt()}>
          {#if copyOutcome === 'Copied'}<CheckIcon size={14} aria-hidden="true" />{:else}<CopyIcon size={14} aria-hidden="true" />{/if}
        </Button>
      </div>
      <p class="prompt">{#each promptParts as part, index (index)}{#if index % 2 === 1}<code>{part}</code>{:else}{part}{/if}{/each}</p>
    </div>
  </Card>

  <nav aria-label="Documentation">
    {#each DOC_LINKS as link (link.href)}<a href={link.href} target="_blank" rel="noreferrer">{link.label}</a>{/each}
  </nav>
</section>

<style>
  /* Header, tabs card, agent card, and docs links stack 16 apart at the dialog's medium width. */
  .first-run { display: grid; gap: var(--space-pane); max-width: var(--dialog-width-medium); min-width: 0; }
  header { display: grid; gap: var(--space-tight); }
  h2 { margin: 0; font-size: var(--type-title-size); line-height: var(--type-title-line); }
  h3 { margin: 0; color: var(--text-primary); font-size: var(--type-body-size); font-weight: 600; line-height: var(--type-body-line); }
  p { margin: 0; color: var(--text-secondary); font-size: var(--type-body-size); line-height: var(--type-body-line); }
  /* The selected tab's content is padded like the Sources table's cells; the tab panel already pads its top. */
  .panel { display: grid; gap: var(--space-pane); padding: 0 var(--pane-pad-x) var(--space-pane); min-width: 0; }
  .groups { display: grid; grid-template-columns: repeat(auto-fit, minmax(10rem, 1fr)); gap: var(--space-pane); }
  .group { display: grid; gap: var(--space-tight); align-content: start; }
  .group h3 { color: var(--text-secondary); font-size: var(--type-meta-size); line-height: var(--type-meta-line); }
  ul { display: grid; gap: var(--space-tight); margin: 0; padding: 0; list-style: none; }
  .agent { display: grid; gap: var(--space-group); padding: var(--space-pane) var(--pane-pad-x); }
  .agent__head { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: var(--space-group); }
  .prompt { color: var(--text-primary); overflow-wrap: anywhere; }
  .prompt code { padding: 0 var(--space-tight); border-radius: var(--radius-sm); background: var(--bg-inset); font-family: var(--font-mono); font-size: 0.92em; white-space: nowrap; }
  nav { display: flex; flex-wrap: wrap; gap: var(--space-group) var(--space-pane); }
  a, .link { justify-self: start; color: var(--link-ink); font-size: var(--type-meta-size); line-height: var(--type-meta-line); text-decoration: none; }
  .link { padding: 0; border: 0; background: none; font: inherit; font-size: var(--type-meta-size); cursor: pointer; text-align: start; }
  a:hover, .link:hover { text-decoration: underline; }
</style>
