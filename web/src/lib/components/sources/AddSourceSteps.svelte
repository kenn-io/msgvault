<script lang="ts">
  import { onDestroy } from 'svelte';
  import { Button, CopyCommand, CopyValue, Disclosure, NumberInput, SegmentedControl, SelectDropdown, Spinner, TextInput } from '@kenn-io/kit-ui';
  import type { APIClient } from '../../api/client';
  import type { ImportJobResponse } from '../../api/generated/models/importJobResponse';
  import type { MailSignInStatus } from '../../api/generated/models/mailSignInStatus';
  import { importStatus, registerAccount, scheduleNewAccount, signIn, signInStatus, startImport } from '../../sources/mail-account';
  import { IMAP_PRESETS, type CommandSourceKind } from '../../sources/add-source';
  import InlineNotice from '../common/InlineNotice.svelte';

  let { kind, client, ondone, onregistering = () => {}, onadded = () => {}, onpartial = () => {}, autofocus = true, adding = $bindable(false), primaryLabel = $bindable(''), primaryDisabled = $bindable(true), onprimary = $bindable<() => void>(() => {}) }: {
    kind: CommandSourceKind; client: APIClient; ondone: () => void;
    /** Focus the first field on open; off where the form sits on a page. */
    autofocus?: boolean;
    /** Account registration is starting; the source may appear in Sources before sync starts. */
    onregistering?: () => void;
    /** The account is registered, so closing should refresh Sources to show its first sync. */
    onadded?: (sourceID: number) => void;
    onpartial?: () => void;
    /** The account is being registered or its sync started; closing now still adds it. */
    adding?: boolean;
    primaryLabel?: string; primaryDisabled?: boolean; onprimary?: () => void;
  } = $props();

  const provider = $derived(kind.id === 'gmail' ? 'Google' : 'Microsoft');
  let email = $state(''), clientID = $state(''), clientJSON = $state(''), fileName = $state('');
  let host = $state(''), username = $state(''), password = $state(''), port = $state<number | null>(null), security = $state('tls');
  const preset = $derived(IMAP_PRESETS.find(item => item.host === host.trim().toLowerCase()));
  let status = $state<MailSignInStatus>();
  let lookupError = $state('');
  let settingsRevision = $state(0);
  let stage = $state<'form' | 'waiting' | 'adding' | 'syncing' | 'done' | 'failed'>('form');
  let scheduleError = $state('');
  let error = $state(''), urls = $state<string[]>([]), account = $state(''), job = $state<ImportJobResponse>();
  // The daemon's source identifier (for IMAP, a URL) starts the sync; `account` keeps what the user entered.
  let sourceID = 0, identifier = '';
  let authorized = $state<{ email: string; readonly: boolean }>();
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
  const retryRegistration = $derived(kind.id !== 'imap' && authorized?.email === email.trim());
  const savedClient = $derived(kind.id === 'gmail' ? status?.google_client : status?.microsoft_client);
  const valid = $derived(kind.id === 'imap'
    ? !!host.trim() && !!username.trim() && !!password && (port === null || (Number.isInteger(port) && port > 0 && port <= 65535))
    : !!status && /^[^\s@]+@[^\s@]+$/.test(email.trim()) && (savedClient || (kind.id === 'gmail' ? !!clientJSON : !!clientID.trim())));

  $effect(() => {
    // While adding, the button keeps its last label, disabled, so it changes once: to Done when the sync runs, or back on failure.
    if (stage !== 'adding') primaryLabel = stage === 'waiting' ? (urls.length ? 'Open sign-in page' : '') : stage === 'form' ? (retryRegistration ? 'Retry' : kind.id === 'imap' || (kind.id === 'gmail' && status?.google_service_account) ? 'Add mailbox' : `Sign in with ${provider}`) : stage === 'failed' ? 'Retry sync' : 'Done';
    primaryDisabled = stage === 'form' ? !valid : stage === 'adding';
    adding = stage === 'adding';
    onprimary = () => { if (stage === 'form') void begin(); else if (stage === 'failed') void sync(attempt.signal); else if (stage === 'waiting') window.open(urls[urls.length - 1], '_blank', 'noreferrer'); else ondone(); };
  });
  $effect(() => {
    if (kind.id === 'imap') return;
    void settingsRevision;
    const controller = new AbortController();
    lookupError = '';
    signInStatus(client, controller.signal)
      .then(value => { if (!controller.signal.aborted) { status = value; } }, e => { if (!controller.signal.aborted) lookupError = message(e, 'Could not read sign-in settings'); });
    return () => controller.abort();
  });
  onDestroy(() => attempt.abort());

  // The CLI prints its advice on a `hint:` line after the error; it shows as its own line in the regular text color.
  const [failure, advice] = $derived((error || lookupError).split(/\n+hint: */, 2));
  function sentence(text: string): string { const t = text.trim(); return t.charAt(0).toUpperCase() + t.slice(1) + (/[.!?]$/.test(t) ? '' : '.'); }
  function message(e: unknown, fallback: string): string { return e instanceof Error && e.message ? e.message : fallback; }
  function startOver(): void { attempt.abort(); attempt = new AbortController(); urls = []; settingsRevision++; stage = 'form'; }

  async function begin(): Promise<void> {
    const { signal } = attempt;
    error = '';
    let registering = false;
    try {
      let readonly = retryRegistration ? authorized!.readonly : false;
      if (kind.id !== 'imap' && !retryRegistration && !(kind.id === 'gmail' && status?.google_service_account)) {
        urls = [];
        stage = 'waiting';
        readonly = await signIn(client, { provider: kind.id === 'gmail' ? 'gmail' : 'microsoft', email: email.trim(), ...(!savedClient && kind.id === 'gmail' ? { client_json: clientJSON } : {}), ...(!savedClient && kind.id === 'microsoft' ? { client_id: clientID.trim() } : {}) }, url => urls = [...urls, url], signal);
        if (signal.aborted) return;
        if (!savedClient && status) status = { ...status, [kind.id === 'gmail' ? 'google_client' : 'microsoft_client']: true };
      }
      if (kind.id !== 'imap') authorized = { email: email.trim(), readonly };
      if (primaryLabel === 'Open sign-in page') primaryLabel = '';
      stage = 'adding';
      registering = true;
      onregistering();
      account = kind.id === 'imap' ? username.trim() : email.trim();
      const args = kind.id === 'imap'
        ? ['add-imap', `--host=${host.trim()}`, `--username=${username.trim()}`, ...(port ? [`--port=${port}`] : []), ...(security === 'starttls' ? ['--starttls'] : [])]
        : kind.id === 'gmail' ? ['add-account', ...(readonly ? ['--readonly'] : []), '--', account] : ['add-o365', '--oauth-preflighted', '--', account];
      const registered = await registerAccount(client, args, kind.id === 'imap' ? password : undefined);
      sourceID = registered.sourceID;
      identifier = registered.identifier;
      registering = false;
      password = '';
      // No abort signal: closing the dialog still adds the account, so it still gets its schedule.
      try { await scheduleNewAccount(client, sourceID, identifier); }
      catch (e) { scheduleError = message(e, 'Could not save the sync schedule'); }
      await sync(signal);
    } catch (e) {
      if (registering) onpartial();
      if (signal.aborted) return;
      error = message(e, 'Could not add the account');
      if (kind.id !== 'imap' && !retryRegistration) settingsRevision++;
      stage = 'form';
    }
  }

  // Closing stops only the polling: the import starts and runs on the daemon, and Sources shows it.
  async function sync(signal: AbortSignal): Promise<void> {
    error = ''; stage = 'adding';
    try {
      if (!job || job.status === 'failed') {
        try { job = await startImport(client, identifier, sourceID); } finally { onadded(sourceID); }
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
      <div><SegmentedControl ariaLabel="Provider" value={preset?.id ?? 'other'} options={[...IMAP_PRESETS.map(item => ({ value: item.id, label: item.name })), { value: 'other', label: 'Other' }]}
        onchange={value => { host = IMAP_PRESETS.find(item => item.id === value)?.host ?? ''; port = null; security = 'tls'; }} /></div>
      <label>Server<TextInput block bind:value={host} placeholder="imap.example.com" {autofocus} /></label>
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
              <Disclosure variant="plain" title="How do I get a client file?">
                <ol>
                  <li>In <a href="https://console.cloud.google.com/" target="_blank" rel="noreferrer">Google Cloud</a>, create or select a project and <a href="https://console.cloud.google.com/apis/library/gmail.googleapis.com" target="_blank" rel="noreferrer">enable the Gmail API</a>.</li>
                  <li>In <a href="https://console.cloud.google.com/auth/branding" target="_blank" rel="noreferrer">Google Auth Platform</a>, set up the consent screen. For personal Gmail, choose External and add your email under Audience → Test users.</li>
                  <li>Under <a href="https://console.cloud.google.com/auth/clients" target="_blank" rel="noreferrer">Clients</a>, create a Desktop app client and download its JSON file.</li>
                  <li>Choose the downloaded file here.</li>
                </ol>
                <a href="https://msgvault.io/docs/guides/oauth-setup/#google-setup-troubleshooting" target="_blank" rel="noreferrer">Troubleshooting</a>
              </Disclosure>
            {/if}
          {/if}
        </div>
      {:else if status && !savedClient}
        <div class="client">
          <label>Application (client) ID<TextInput block bind:value={clientID} /></label>
          <Disclosure variant="plain" title="How do I get a client ID?">
            <p>An Outlook.com-only account needs a work or free Entra tenant to register an app.</p>
            <ol>
              <li>In <a href="https://portal.azure.com/" target="_blank" rel="noreferrer">Microsoft Entra</a>, open App registrations → New registration. Choose accounts in any organizational directory and personal Microsoft accounts.</li>
              <li>Choose Mobile and desktop applications for the redirect URI and enter:</li>
            </ol>
            <div class="wrap-value"><CopyValue value={status.microsoft_redirect_uri} label="redirect URI" wrap /></div>
            <ol start="3">
              <li>Add the delegated permission IMAP.AccessAsUser.All. Under Authentication, enable Allow public client flows.</li>
              <li>Copy the Application (client) ID from Overview and paste it here.</li>
            </ol>
            <a href={kind.docs} target="_blank" rel="noreferrer">Troubleshooting</a>
          </Disclosure>
        </div>
      {/if}
      <label>Email address<TextInput block bind:value={email} placeholder="you@example.com" {autofocus} /></label>
    {/if}
  {:else if stage === 'waiting'}
    <p class="waiting"><Spinner size={12} label="Waiting for sign-in" /><span role="status">{urls.length > 1 ? 'Microsoft needs one more approval. Open sign-in page again.' : `Open the sign-in page to finish signing in to ${provider}`}</span></p>
    {#if kind.id === 'microsoft' && status && new URL(status.microsoft_redirect_uri).protocol === 'https:'}
      <p>Msgvault uses a self-signed certificate for its local return address. If your browser warns about that address, choose Advanced and continue.</p>
    {/if}
    <div class="forward">
      <p>Using msgvault from another computer? Forward the sign-in port first, with your SSH login in place of user@server:</p>
      <CopyCommand command={`ssh -L "${signInForward}" user@server`} />
    </div>
    <div><Button label="Start over" onclick={startOver} /></div>
  {:else if stage === 'adding'}<p role="status">Adding {account}…</p>
  {:else if stage === 'syncing'}
    <p role="status">First sync running · {(job?.processed ?? 0).toLocaleString()} processed · {(job?.added ?? 0).toLocaleString()} added</p>
    <p>The sync continues if you leave; Sources shows its progress</p>
  {:else if stage === 'done'}
    <InlineNotice tone="success" message={`First sync finished · ${(job?.summary?.added ?? job?.added ?? 0).toLocaleString()} added${job?.summary?.errors ? ` · ${job.summary.errors.toLocaleString()} errors` : ''}`} />
  {/if}
  {#if scheduleError}<InlineNotice message={`New mail won't sync on its own. Turn on "Sync on a schedule" in this account's panel, save, and restart msgvault.`} details={scheduleError} />{/if}
  {#if failure}<div role="alert" class="failure"><p class="error">{failure}</p>{#if advice}<p>{sentence(advice)}</p>{/if}</div>{/if}
  {#if stage === 'form' && kind.id === 'imap'}
    {#if preset}<p>{preset.name} requires an app password. <a href={preset.appPasswords} target="_blank" rel="noreferrer">Create one</a></p>
    {:else}<p>Use an app password if your provider offers one.</p>{/if}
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
  ol { display: grid; gap: var(--space-tight); padding-left: 1.5em; color: var(--text-secondary); font-size: var(--type-meta-size); line-height: var(--type-meta-line); }
  /* The spinner is 4 from the line it marks, centered on it. */
  .waiting { display: flex; align-items: center; gap: var(--space-tight); }
  /* The command sits 4 under its lead-in, like a field under its label. */
  .forward { display: grid; gap: var(--space-tight); min-width: 0; font-size: var(--type-meta-size); }
  /* A long redirect URI wraps inside its copy control so all of it stays readable. */
  .wrap-value { min-width: 0; }
  .row { display: grid; grid-template-columns: 1fr 1fr; gap: var(--space-pane); }
  .row :global(.security) { width: 100%; max-width: none; }
  p { margin: 0; color: var(--text-secondary); font-size: var(--type-meta-size); line-height: var(--type-meta-line); }
  /* The advice sits 4 under the failure it explains, in the secondary color. */
  .failure { display: grid; gap: var(--space-tight); }
  .failure .error { color: var(--status-error-ink); white-space: pre-wrap; }
  a { justify-self: start; color: var(--link-ink); font-size: var(--type-meta-size); line-height: var(--type-meta-line); text-decoration: none; }
  a:hover { text-decoration: underline; }
  @media (max-width: 640px) { .row { grid-template-columns: 1fr; } }
</style>
