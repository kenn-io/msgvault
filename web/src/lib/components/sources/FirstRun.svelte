<script lang="ts">
  import { Button, Card, CopyButton, Tabs } from '@kenn-io/kit-ui';
  import type { APIClient } from '../../api/client';
  import { ADD_SOURCE_KINDS, AGENT_SETUP_PROMPT, type CommandSourceKind } from '../../sources/add-source';
  import AddSourceSteps from './AddSourceSteps.svelte';
  import ImportMailFile from './ImportMailFile.svelte';

  interface Props {
    client: APIClient;
    /** An account is registered: its first sync runs here until Done. */
    onadded: () => void;
    /** Adding failed, possibly after the account was saved. */
    onpartial: () => void;
    ondone: () => void;
    onimport: () => void;
    onOpenContacts: () => void;
  }

  let { client, onadded, onpartial, ondone, onimport, onOpenContacts }: Props = $props();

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
  let added = $state(false);
  let primaryLabel = $state(''), primaryDisabled = $state(true), onprimary = $state<() => void>(() => {});
  const kind = $derived(mailKinds.find(item => item.id === tab));
  const registered = () => { if (!added) { added = true; onadded(); } };
</script>

<section class="first-run" aria-labelledby="first-run-heading">
  <header>
    <h2 id="first-run-heading">Add your first source</h2>
    <p>msgvault keeps a searchable copy of your mail and chats on the computer it runs on.</p>
  </header>

  <Card level="default" padding="none">
    <Tabs tabs={tabs.map(item => ({ ...item, disabled: added && item.id !== tab }))} bind:value={tab} ariaLabel="Source kinds">
      {#snippet children(id)}
        <div class="panel">
          {#if kind}
            {#key id}<AddSourceSteps {kind} {client} {ondone} autofocus={false} onadded={registered} {onpartial} bind:primaryLabel bind:primaryDisabled bind:onprimary />{/key}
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
            <a href={`${DOCS}/guides/sources/`} target="_blank" rel="noreferrer">All sources</a>
          {/if}
        </div>
      {/snippet}
    </Tabs>
  </Card>

  <Card level="default" padding="none">
    <div class="agent">
      <div class="agent__head">
        <h3>Ask your coding agent to set up msgvault</h3>
        <CopyButton text={AGENT_SETUP_PROMPT} ariaLabel="Copy prompt" title="Copy prompt" />
      </div>
      <p class="prompt">{AGENT_SETUP_PROMPT}</p>
    </div>
  </Card>

  <nav aria-label="Documentation">
    <a href={`${DOCS}/setup/`} target="_blank" rel="noreferrer">Setup guide</a>
    <a href={`${DOCS}/guides/sources/`} target="_blank" rel="noreferrer">All sources</a>
    <a href={`${DOCS}/guides/oauth-setup/`} target="_blank" rel="noreferrer">OAuth setup</a>
    <a href={`${DOCS}/guides/agent-quickstart/`} target="_blank" rel="noreferrer">Agent quickstart</a>
  </nav>
</section>

<style>
  /* Header, tabs card, agent card, and docs links stack 16 apart at the dialog's medium width. */
  .first-run { display: grid; gap: var(--space-pane); max-width: var(--dialog-width-medium); min-width: 0; }
  header { display: grid; gap: var(--space-tight); }
  h2 { margin: 0; font-size: var(--type-title-size); line-height: var(--type-title-line); }
  h3 { margin: 0; color: var(--text-primary); font-size: var(--type-body-size); font-weight: 600; line-height: var(--type-body-line); }
  p { margin: 0; color: var(--text-secondary); font-size: var(--type-body-size); line-height: var(--type-body-line); }
  /* The selected tab's content is padded like the Sources table's cells. */
  .panel { display: grid; gap: var(--space-pane); padding: var(--space-pane) var(--pane-pad-x); min-width: 0; }
  .groups { display: grid; grid-template-columns: repeat(auto-fit, minmax(10rem, 1fr)); gap: var(--space-pane); }
  .group { display: grid; gap: var(--space-tight); align-content: start; }
  .group h3 { color: var(--text-secondary); font-size: var(--type-meta-size); line-height: var(--type-meta-line); }
  ul { display: grid; gap: var(--space-tight); margin: 0; padding: 0; list-style: none; }
  .agent { display: grid; gap: var(--space-group); padding: var(--space-pane) var(--pane-pad-x); }
  .agent__head { display: flex; align-items: center; justify-content: space-between; gap: var(--space-group); }
  .prompt { padding: var(--space-group); border-radius: var(--radius-sm); background: var(--bg-inset); color: var(--text-primary); overflow-wrap: anywhere; }
  nav { display: flex; flex-wrap: wrap; gap: var(--space-group) var(--space-pane); }
  a, .link { justify-self: start; color: var(--link-ink); font-size: var(--type-meta-size); line-height: var(--type-meta-line); text-decoration: none; }
  .link { padding: 0; border: 0; background: none; font: inherit; font-size: var(--type-meta-size); cursor: pointer; text-align: start; }
  a:hover, .link:hover { text-decoration: underline; }
</style>
