<script lang="ts">
  import { onDestroy } from 'svelte';
  import { Spinner, TextInput } from '@kenn-io/kit-ui';
  import type { APIClient } from '../../api/client';
  import type { SourceStatus } from '../../api/generated/models';
  import { googleAnswer, reconnectGmail, returnGoogleAnswer, type SignInPage } from '../../sources/mail-account';
  import Dialog from '../common/Dialog.svelte';
  import InlineNotice from '../common/InlineNotice.svelte';

  let { client, source, onclose, ondone }: {
    client: APIClient;
    source: SourceStatus;
    onclose: () => void;
    ondone: () => void;
  } = $props();

  let page = $state<SignInPage>();
  let address = $state('');
  let addressError = $state('');
  let sending = $state(false);
  let error = $state('');
  // Closing the dialog or starting over cancels the sign-in on the daemon.
  let attempt = new AbortController();
  onDestroy(() => attempt.abort());
  void start();

  const message = (cause: unknown) => (cause instanceof Error && cause.message ? cause.message : 'Google sign-in failed');

  async function start(): Promise<void> {
    const current = (attempt = new AbortController());
    page = undefined;
    address = addressError = error = '';
    sending = false;
    try {
      await reconnectGmail(client, source.id, value => { page = value; }, current.signal);
      if (!current.signal.aborted) ondone();
    } catch (cause) {
      if (current.signal.aborted) return;
      current.abort();
      error = message(cause);
    }
  }

  async function finish(): Promise<void> {
    const answer = googleAnswer(address);
    if (!answer) {
      addressError = 'That address has no sign-in code. Copy the whole address of the localhost page.';
      return;
    }
    addressError = '';
    sending = true;
    const { signal } = attempt;
    try {
      await returnGoogleAnswer(client, answer, signal);
    } catch (cause) {
      if (signal.aborted) return;
      addressError = message(cause);
      sending = false;
    }
  }

  function primary(): void {
    if (error) void start();
    else if (address.trim()) void finish();
    else window.open(page!.url, '_blank', 'noreferrer');
  }
</script>

<Dialog title={`Reconnect ${source.identifier}`} {onclose}
  primaryLabel={error ? 'Try again' : address.trim() ? 'Finish' : 'Open sign-in page'}
  primaryDisabled={!error && (!page || sending)} onprimary={primary}>
  <div class="steps">
    {#if error}<InlineNotice message={error} />
    {:else}
      <p class="waiting"><Spinner size={12} label="Waiting for sign-in" /><span role="status">Waiting for Google sign-in</span></p>
      {#if page?.loopback}
        <div class="field">
          <label>Localhost page address<TextInput block bind:value={address} placeholder="http://localhost:8089/callback?…" /></label>
          {#if addressError}<p role="alert">{addressError}</p>
          {:else}<p>After you approve, Google opens a localhost page. If it doesn't load, copy its whole address and paste it here.</p>{/if}
        </div>
      {/if}
    {/if}
  </div>
</Dialog>

<style>
  /* Same steps as Add source: 16 apart, with a field's label and hint 4 from it. */
  .steps { display: grid; gap: var(--space-pane); min-width: 0; }
  .field, label { display: grid; gap: var(--space-tight); min-width: 0; }
  label { color: var(--text-primary); font-size: var(--type-meta-size); font-weight: 600; line-height: var(--type-meta-line); }
  .waiting { display: flex; align-items: center; gap: var(--space-tight); }
  p { margin: 0; color: var(--text-secondary); font-size: var(--type-meta-size); line-height: var(--type-meta-line); }
  p[role='alert'] { color: var(--status-error-ink); }
</style>
