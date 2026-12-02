<script lang="ts">
  import { onDestroy } from 'svelte';
  import { Button, Disclosure, NumberInput, SelectDropdown, Spinner, TextInput } from '@kenn-io/kit-ui';
  import type { APIClient } from '../../api/client';
  import type { ImportJobResponse } from '../../api/generated/models/importJobResponse';
  import type { MailSignInStatus } from '../../api/generated/models/mailSignInStatus';
  import { importStatus, registerAccount, signIn, signInStatus, startImport } from '../../sources/mail-account';
  import type { CommandSourceKind } from '../../sources/add-source';
  import InlineNotice from '../common/InlineNotice.svelte';
  import CommandLine from './CommandLine.svelte';

  let { kind, client, ondone, onadded = () => {}, primaryLabel = $bindable(''), primaryDisabled = $bindable(true), onprimary = $bindable<() => void>(() => {}) }: {
    kind: CommandSourceKind; client: APIClient; ondone: () => void;
    /** The account is registered, so closing should refresh Sources to show its first sync. */
    onadded?: (sourceID: number) => void;
    primaryLabel?: string; primaryDisabled?: boolean; onprimary?: () => void;
  } = $props();

  const provider = $derived(kind.id === 'gmail' ? 'Google' : 'Microsoft');
  let email = $state(''), clientID = $state(''), clientJSON = $state(''), fileName = $state('');
  let host = $state(''), username = $state(''), password = $state(''), port = $state<number | null>(null), security = $state('tls');
  let status = $state<MailSignInStatus>();
  let statusEmail = $state(''), lookupError = $state(''), lookupRevision = $state(0);
  let stage = $state<'form' | 'waiting' | 'adding' | 'syncing' | 'done' | 'failed'>('form');
  let error = $state(''), urls = $state<string[]>([]), account = $state(''), job = $state<ImportJobResponse>();
  let signedIn = $state<{ requested: string; email: string; readonly: boolean }>();
  let sourceID = 0;
  // One controller per attempt: Start over, Back, and closing abort the sign-in stream and stop polling.
  let attempt = new AbortController();
  let fileInput = $state<HTMLInputElement>();

  // Google's sign-in listener is fixed at 8089; Microsoft's follows its saved redirect URI.
  const signInForward = $derived.by(() => {
    if (kind.id === 'gmail' || !status) return '8089:localhost:8089';
    const url = new URL(status.microsoft_redirect_uri);
    const port = url.port || (url.protocol === 'https:' ? '443' : '80');
    return `${url.hostname === 'localhost' ? '' : `${url.hostname}:`}${port}:${url.hostname}:${port}`;
  });
  const canRetryRegistration = $derived(kind.id !== 'imap' && signedIn?.requested === email.trim());
  const savedClient = $derived(kind.id === 'gmail' ? status?.google_client : status?.microsoft_client);
  const valid = $derived(kind.id === 'imap'
    ? !!host.trim() && !!username.trim() && !!password && (port === null || (Number.isInteger(port) && port > 0 && port <= 65535))
    : !!status && statusEmail === email.trim() && /^[^\s@]+@[^\s@]+$/.test(email.trim()) && (savedClient || (kind.id === 'gmail' ? !!clientJSON : !!clientID.trim())));

  $effect(() => {
    primaryLabel = stage === 'waiting' ? '' : stage === 'form' ? (canRetryRegistration ? 'Retry' : kind.id === 'imap' || (kind.id === 'gmail' && status?.google_service_account) ? 'Add mailbox' : `Sign in with ${provider}`) : stage === 'failed' ? 'Retry sync' : 'Done';
    primaryDisabled = stage === 'form' ? !valid : stage === 'adding';
    onprimary = () => { if (stage === 'form') void begin(); else if (stage === 'failed') void sync(attempt.signal); else ondone(); };
  });
  $effect(() => {
    if (kind.id === 'imap') return;
    void lookupRevision;
    const address = email.trim();
    const lookup = /^[^\s@]+@[^\s@]+$/.test(address) ? address : '';
    const controller = new AbortController();
    // The last answer stays on screen so the client field doesn't flicker per keystroke; Sign in waits for this address's answer.
    lookupError = '';
    signInStatus(client, kind.id === 'gmail' ? 'gmail' : 'microsoft', lookup, controller.signal)
      .then(value => { if (!controller.signal.aborted) { status = value; statusEmail = lookup; } }, e => { if (!controller.signal.aborted) lookupError = message(e, 'Could not read sign-in settings'); });
    return () => controller.abort();
  });
  onDestroy(() => attempt.abort());

  function message(e: unknown, fallback: string): string { return e instanceof Error && e.message ? e.message : fallback; }
  function startOver(): void { attempt.abort(); attempt = new AbortController(); urls = []; statusEmail = ''; lookupRevision++; stage = 'form'; }

  async function begin(): Promise<void> {
    const { signal } = attempt;
    error = '';
    try {
      let readonly = canRetryRegistration ? signedIn!.readonly : false;
      let signedInEmail = canRetryRegistration ? signedIn!.email : email.trim();
      if (kind.id !== 'imap' && !canRetryRegistration && !(kind.id === 'gmail' && status?.google_service_account)) {
        urls = [];
        account = email.trim();
        stage = 'waiting';
        const result = await signIn(client, { provider: kind.id === 'gmail' ? 'gmail' : 'microsoft', email: email.trim(), ...(!savedClient && kind.id === 'gmail' ? { client_json: clientJSON } : {}), ...(!savedClient && kind.id === 'microsoft' ? { client_id: clientID.trim() } : {}) }, url => urls = [...urls, url], signal);
        readonly = result.readonly;
        signedInEmail = result.email || signedInEmail;
        signedIn = { requested: email.trim(), email: signedInEmail, readonly };
        // A supplied client is saved now; a later attempt uses it instead of sending it again.
        if (!savedClient && status) status = { ...status, [kind.id === 'gmail' ? 'google_client' : 'microsoft_client']: true };
      }
      stage = 'adding';
      account = kind.id === 'imap' ? username.trim() : signedInEmail;
      const args = kind.id === 'imap'
        ? ['add-imap', `--host=${host.trim()}`, `--username=${username.trim()}`, ...(port ? [`--port=${port}`] : []), ...(security === 'starttls' ? ['--starttls'] : [])]
        : kind.id === 'gmail' ? ['add-account', ...(readonly ? ['--readonly'] : []), '--', account] : ['add-o365', '--oauth-preflighted', '--', account];
      sourceID = await registerAccount(client, args, kind.id === 'imap' ? password : undefined);
      password = '';
      await sync(signal);
    } catch (e) {
      if (signal.aborted) return;
      error = message(e, 'Could not add the account');
      if (kind.id !== 'imap' && !canRetryRegistration) { statusEmail = ''; lookupRevision++; }
      stage = 'form';
    }
  }

  // Closing stops only the polling: the import starts and runs on the daemon, and Sources shows it.
  async function sync(signal: AbortSignal): Promise<void> {
    error = '';
    try {
      if (!job || job.status === 'failed') {
        try { job = await startImport(client, sourceID); } finally { onadded(sourceID); }
      } else if (job.status !== 'pending' && job.status !== 'running') job = await importStatus(client, job.job_id, signal);
      stage = 'syncing';
      while (job.status === 'pending' || job.status === 'running') {
        await new Promise(resolve => setTimeout(resolve, 1500));
        if (signal.aborted) return;
        job = await importStatus(client, job.job_id, signal);
      }
      if (job.status === 'done') stage = 'done'; else { error = job.error || (job.status === 'failed' ? 'First sync failed' : `Unexpected sync status: ${job.status}`); stage = 'failed'; }
    } catch (e) {
      if (signal.aborted) return;
      error = message(e, 'First sync failed');
      stage = 'failed';
    }
  }

  async function chooseFile(event: Event): Promise<void> {
    const file = (event.currentTarget as HTMLInputElement).files?.[0];
    fileName = file?.name ?? '';
    clientJSON = file ? await file.text() : '';
  }
</script>

<div class="steps">
  {#if stage === 'form'}
    {#if kind.id === 'imap'}
      <label>Server<TextInput block bind:value={host} placeholder="imap.example.com" autofocus /></label>
      <div class="row">
        <label>Port<NumberInput block min={1} max={65535} placeholder={security === 'starttls' ? '143' : '993'} bind:value={port} /></label>
        <label>Security<SelectDropdown class="security" title="Security" value={security} options={[{ value: 'tls', label: 'SSL/TLS' }, { value: 'starttls', label: 'STARTTLS' }]} onchange={value => security = value} /></label>
      </div>
      <label>Username<TextInput block bind:value={username} placeholder="you@example.com" /></label>
      <label>Password<TextInput type="password" block bind:value={password} autocomplete="current-password" /></label>
    {:else}
      <!-- The client field waits for the saved settings; the address can be typed meanwhile. -->
      {#if kind.id === 'gmail'}
        <div class="client">
          {#if status}
            {#if savedClient}<p>{status.google_service_account ? "Uses administrator-approved Google Workspace access." : "Uses the Google credentials saved in msgvault."}</p>
            {:else}
              <div class="field">
                <span id="client-file-label">Google client file</span>
                <div class="file-choice">
                  <Button label="Choose file…" ariaLabel="Choose Google client file" onclick={() => fileInput?.click()} />
                  <span>{fileName || 'No file chosen'}</span>
                  <input bind:this={fileInput} type="file" accept=".json,application/json" aria-labelledby="client-file-label" onchange={chooseFile} hidden />
                </div>
              </div>
            {/if}
          {/if}
          <Disclosure variant="plain" title="How do I get a client file?">
            <ol>
              <li><a href="https://console.cloud.google.com/projectcreate" target="_blank" rel="noreferrer">Create a Cloud project</a>.</li>
              <li><a href="https://console.cloud.google.com/apis/library/gmail.googleapis.com" target="_blank" rel="noreferrer">Enable the Gmail API</a>.</li>
              <li><a href="https://console.cloud.google.com/auth/audience" target="_blank" rel="noreferrer">Set Audience to External</a> and add this address under Test users.</li>
              <li>In <a href="https://console.cloud.google.com/auth/clients" target="_blank" rel="noreferrer">Clients</a>, create a Desktop app client and download its JSON.</li>
            </ol>
            <a href={kind.docs} target="_blank" rel="noreferrer">Setup guide</a>
          </Disclosure>
        </div>
      {:else if status && !savedClient}<label>Application (client) ID<TextInput block bind:value={clientID} /></label>{/if}
      <label>Email address<TextInput block bind:value={email} placeholder="you@example.com" autofocus /></label>
    {/if}
  {:else if stage === 'waiting'}
    <p class="waiting"><Spinner size={12} label="Waiting for sign-in" />{urls.length > 1 ? 'Microsoft needs one more approval for mail access' : `Finish signing in to ${provider} in your browser`}</p>
    {#if kind.id === 'microsoft' && status && new URL(status.microsoft_redirect_uri).protocol === 'https:'}
      <p>Microsoft’s local return address uses a self-signed certificate generated by msgvault. If your browser warns, choose “Advanced → Accept the risk and continue.”</p>
    {/if}
    {#if !['localhost', '127.0.0.1', '[::1]'].includes(location.hostname)}
      <div class="forward">
        <p>Using msgvault from another computer? Forward the sign-in port first, with your SSH login in place of user@server:</p>
        <CommandLine command={`ssh -L ${signInForward} user@server`} />
      </div>
    {/if}
    {#if urls.length}<a href={urls[urls.length - 1]} target="_blank" rel="noreferrer">Open sign-in page</a>{/if}
    <div><Button label="Start over" onclick={startOver} /></div>
  {:else if stage === 'adding'}<p role="status">Adding {account}…</p>
  {:else if stage === 'syncing'}
    <p role="status">First sync running · {(job?.processed ?? 0).toLocaleString()} processed · {(job?.added ?? 0).toLocaleString()} added</p>
    <p>You can close this; Sources keeps showing its progress</p>
  {:else if stage === 'done'}
    <InlineNotice tone="success" message={`First sync finished · ${(job?.summary?.added ?? job?.added ?? 0).toLocaleString()} added${job?.summary?.errors ? ` · ${job.summary.errors.toLocaleString()} errors` : ''}`} />
  {/if}
  {#if error || lookupError}<p role="alert">{error || lookupError}</p>{/if}
  {#if stage === 'form'}
    {#if kind.id === 'microsoft'}
      <Disclosure variant="plain" title="How do I get a client ID?">
        <ol>
          <li>In <a href="https://portal.azure.com/#view/Microsoft_AAD_RegisteredApps/ApplicationsListBlade" target="_blank" rel="noreferrer">App registrations</a>, select New registration.</li>
          <li>Choose accounts in any organizational directory and personal Microsoft accounts.</li>
          <li>Add a Mobile and desktop redirect URI: <CommandLine command={status?.microsoft_redirect_uri || 'http://localhost:8089/callback/microsoft'} /></li>
          <li>Add the delegated permission IMAP.AccessAsUser.All.</li>
          <li>Turn on Allow public client flows, then copy the Application (client) ID from Overview.</li>
        </ol>
        <a href={kind.docs} target="_blank" rel="noreferrer">Setup guide</a>
      </Disclosure>
    {:else if kind.id === 'imap'}
      <Disclosure variant="plain" title="Which password?">
        <p>Gmail, iCloud, Yahoo, and other providers with two-step sign-in need an app password from the provider's security settings.</p>
        <a href={kind.docs} target="_blank" rel="noreferrer">Setup guide</a>
      </Disclosure>
    {/if}
  {/if}
</div>

<style>
  /* Steps 16 apart; a field's label (Meta, 600) is 4 above it. */
  .steps { display: grid; gap: var(--space-pane); min-width: 0; }
  label, .field { display: grid; gap: var(--space-tight); color: var(--text-primary); font-size: var(--type-meta-size); font-weight: 600; line-height: var(--type-meta-line); }
  .file-choice { display: flex; align-items: center; gap: var(--space-group); min-width: 0; color: var(--text-secondary); font-weight: 400; }
  .file-choice span { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  /* The client file's guidance sits 8 under its picker, closer than the next field. */
  .client { display: grid; gap: var(--space-group); min-width: 0; }
  /* The spinner is 4 from the line it marks, centered on it. */
  .waiting { display: flex; align-items: center; gap: var(--space-tight); }
  /* The command sits 4 under its lead-in, like a field under its label. */
  .forward { display: grid; gap: var(--space-tight); min-width: 0; }
  .row { display: grid; grid-template-columns: 1fr 1fr; gap: var(--space-pane); }
  .row :global(.security) { width: 100%; max-width: none; }
  p, ol { margin: 0; color: var(--text-secondary); font-size: var(--type-meta-size); line-height: var(--type-meta-line); }
  p[role='alert'] { color: var(--status-error-ink); }
  ol { display: grid; gap: var(--space-group); padding-left: var(--space-pane); margin-block: var(--space-group); }
  a { justify-self: start; color: var(--link-ink); font-size: var(--type-meta-size); line-height: var(--type-meta-line); text-decoration: none; }
  a:hover { text-decoration: underline; }
  @media (max-width: 640px) { .row { grid-template-columns: 1fr; } }
</style>
