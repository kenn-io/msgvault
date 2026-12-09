<script lang="ts">
  import {
    saveCardDAVAccount as generatedSaveCardDAVAccount,
    testCardDAVAccount as generatedTestCardDAVAccount,
  } from '../../api/generated/api/api';
  import { Disclosure, Button, CopyValue, SettingsSection, TextInput, Toggle, SelectDropdown } from '@kenn-io/kit-ui';
  import { onDestroy, untrack } from 'svelte';
  import type { APIClient } from '../../api/client';
  import type { CardDAVAccountRequest as GeneratedCardDAVAccountRequest } from '../../api/generated/models';
  import { authorizeGoogleContacts, pageUnreachable } from '../../settings/google-authorization';
  import { shellQuote } from '../../settings/shell-quote';
  import { authorizeMicrosoftContacts, type CardDAVAccountValues } from '../../carddav/account-settings';
  import CronField from './CronField.svelte';
  import InlineNotice from '../common/InlineNotice.svelte';
  import { trackUnsavedForm } from '../../settings/unsaved-forms.svelte';
  type CardDAVAccountRequest = GeneratedCardDAVAccountRequest;
  type Action = 'test' | 'save' | 'authorize';
  let {
    client,
    values,
    connection = undefined,
    onSaved = () => undefined,
    onAuthorized = () => undefined,
  }: {
    client: APIClient;
    values: CardDAVAccountValues;
    connection?: string;
    onSaved?: () => void | Promise<void>;
    onAuthorized?: () => void | Promise<void>;
  } = $props();
  const initialValues = untrack(() => values);
  let provider = $state(initialValues.provider);
  let oauthApp = $state(initialValues.oauthApp);
  let persistedProvider = $state(initialValues.provider);
  let persistedOAuthApp = $state(initialValues.oauthApp);
  const googleURL = 'https://www.googleapis.com/.well-known/carddav';
  const graphURL = 'https://graph.microsoft.com/v1.0';
  const google = $derived(provider === 'google');
  const microsoft = $derived(provider === 'microsoft');
  const oauth = $derived(google || microsoft);
  function selectProvider(value: string) {
    provider = value;
    password = '';
    if (value !== 'google') oauthApp = '';
  }
  let baseURL = $state(initialValues.baseURL);
  let username = $state(initialValues.username);
  function authorizationCommand(shell: 'posix' | 'cmd'): string {
    return `msgvault carddav authorize-${provider} ${shellQuote(username || 'you@example.com', shell)}${google && oauthApp ? ` --oauth-app ${shellQuote(oauthApp, shell)}` : ''}`;
  }
  let password = $state('');
  let persistedBaseURL = $state(initialValues.baseURL);
  let persistedUsername = $state(initialValues.username);
  let persistedPasswordConfigured = $state(initialValues.passwordConfigured);
  let enabled = $state(initialValues.enabled);
  let schedule = $state(initialValues.schedule);
  let persistedEnabled = $state(initialValues.enabled);
  let persistedSchedule = $state(initialValues.schedule);
  const uid = $props.id();
  let activeAction = $state<Action | undefined>();
  let error = $state('');
  let status = $state('');
  let microsoftCode = $state<{ uri: string; code: string } | undefined>();
  let googleSignInURL = $state('');
  const systemBrowserSignIn = pageUnreachable();
  let testedTuple = $state('');
  let requestController: AbortController | undefined;
  let actionGeneration = 0;
  let disposed = false;
  trackUnsavedForm({
    dirty: () => password !== '' || provider !== persistedProvider || oauthApp !== persistedOAuthApp ||
      baseURL !== persistedBaseURL || username !== persistedUsername || enabled !== persistedEnabled ||
      schedule !== persistedSchedule,
    discard: () => {
      provider = persistedProvider;
      oauthApp = persistedOAuthApp;
      baseURL = persistedBaseURL;
      username = persistedUsername;
      enabled = persistedEnabled;
      schedule = persistedSchedule;
      password = '';
    },
  });
  $effect(() => {
    const snapshot = values;
    untrack(() => reconcileSettings(snapshot));
  });
  $effect(() => {
    const tuple = identityTuple();
    if (testedTuple !== '' && tuple !== testedTuple) {
      testedTuple = '';
      status = '';
    }
  });
  onDestroy(() => {
    disposed = true;
    actionGeneration += 1;
    password = '';
    requestController?.abort();
    requestController = undefined;
  });
  function reconcileSettings(next: CardDAVAccountValues) {
    if (provider === persistedProvider) provider = next.provider;
    if (oauthApp === persistedOAuthApp) oauthApp = next.oauthApp;
    persistedProvider = next.provider;
    persistedOAuthApp = next.oauthApp;
    if (baseURL === persistedBaseURL) baseURL = next.baseURL;
    if (username === persistedUsername) username = next.username;
    if (enabled === persistedEnabled) enabled = next.enabled;
    if (schedule === persistedSchedule) schedule = next.schedule;
    persistedBaseURL = next.baseURL;
    persistedUsername = next.username;
    persistedPasswordConfigured = next.passwordConfigured;
    persistedEnabled = next.enabled;
    persistedSchedule = next.schedule;
  }
  function requestBody(): CardDAVAccountRequest {
    const body: CardDAVAccountRequest = {
      connection,
      base_url: baseURL,
      username,
      enabled,
      schedule,
    };
    if (google) { body.provider = 'google'; body.oauth_app = oauthApp; body.base_url = googleURL; }
    else if (microsoft) { body.provider = 'microsoft'; body.base_url = graphURL; }
    else if (password !== '') body.password = password;
    return body;
  }
  function identityTuple(): string {
    return `${provider}\u0000${oauthApp}\u0000${baseURL}\u0000${username}`;
  }
  function canReusePersistedPassword(): boolean {
    return provider === persistedProvider && oauthApp === persistedOAuthApp && persistedPasswordConfigured && baseURL === persistedBaseURL && username === persistedUsername;
  }
  // Only a stored account can be switched off without its password; a blank
  // form has nothing to disable.
  function canDisableWithoutPassword(): boolean {
    return provider === persistedProvider && oauthApp === persistedOAuthApp && !enabled && persistedBaseURL !== '' && baseURL === persistedBaseURL && username === persistedUsername;
  }
  function passwordRequiredForSave(): boolean {
    return !oauth && !canReusePersistedPassword() && !canDisableWithoutPassword();
  }
  function validatePassword(allowCredentialFreeDisable: boolean): boolean {
    if (oauth || canReusePersistedPassword() || password !== '' || (allowCredentialFreeDisable && canDisableWithoutPassword()))
      return true;
    status = '';
    error = 'Password is required for a new or changed CardDAV account.';
    return false;
  }
  async function connectGoogle() {
    if (activeAction !== undefined) return;
    if (!username.trim()) { error = 'Enter your Google account email first.'; return; }
    const controller = new AbortController();
    requestController = controller;
    const generation = ++actionGeneration;
    activeAction = 'authorize';
    error = '';
    status = '';
    try {
      await authorizeGoogleContacts(client, username, oauthApp, controller.signal, connection, (url) => { if (current(generation)) googleSignInURL = url; });
      if (current(generation)) {
        await onAuthorized();
        if (current(generation)) status = 'Google Contacts authorized. Test and save the connection to use it.';
      }
    } catch (cause) {
      if (current(generation)) {
        error = cause instanceof Error ? cause.message : 'Google sign-in failed.';
        // A sign-in can save the token and still fail afterward, as when scheduling fails.
        await onAuthorized();
      }
    } finally {
      if (current(generation)) { googleSignInURL = ''; activeAction = undefined; requestController = undefined; }
    }
  }
  async function connectMicrosoft() {
    if (activeAction !== undefined) return;
    if (!username.trim()) { error = 'Enter your Microsoft account email first.'; return; }
    const controller = new AbortController();
    requestController = controller;
    const generation = ++actionGeneration;
    activeAction = 'authorize';
    error = '';
    status = '';
    microsoftCode = undefined;
    try {
      await authorizeMicrosoftContacts(client, username, controller.signal, (uri, code) => { if (current(generation)) microsoftCode = { uri, code }; });
      if (current(generation)) {
        await onAuthorized();
        if (current(generation)) status = 'Microsoft Contacts authorized. Test and save the connection.';
      }
    } catch (cause) {
      if (current(generation)) error = cause instanceof Error ? cause.message : 'Microsoft sign-in failed.';
    } finally {
      if (current(generation)) { microsoftCode = undefined; activeAction = undefined; requestController = undefined; }
    }
  }
  async function testConnection() {
    if (activeAction !== undefined || !validatePassword(false)) return;
    requestController?.abort();
    const controller = new AbortController();
    requestController = controller;
    const generation = ++actionGeneration;
    activeAction = 'test';
    error = '';
    status = '';
    try {
      const { data, error: responseError } = await generatedTestCardDAVAccount(requestBody(), {
        ...client,
        signal: controller.signal,
      });
      if (!current(generation, controller.signal)) return;
      if (!data) throw new Error(apiErrorMessage(responseError, 'Unable to test the CardDAV connection.'));
      testedTuple = identityTuple();
      status = `Connection successful. Found ${data.books} address ${data.books === 1 ? 'book' : 'books'}.`;
    } catch (cause) {
      if (!current(generation, controller.signal)) return;
      error = cause instanceof Error ? cause.message : 'Unable to test the CardDAV connection.';
    } finally {
      if (current(generation)) {
        if (requestController === controller) requestController = undefined;
        activeAction = undefined;
      }
    }
  }
  async function saveAccount() {
    if (activeAction !== undefined || !validatePassword(true)) return;
    requestController?.abort();
    const controller = new AbortController();
    requestController = controller;
    const generation = ++actionGeneration;
    activeAction = 'save';
    error = '';
    status = '';
    try {
      const { data, error: responseError } = await generatedSaveCardDAVAccount(requestBody(), {
        ...client,
        signal: controller.signal,
      });
      if (!current(generation, controller.signal)) return;
      if (!data) throw new Error(apiErrorMessage(responseError, 'Unable to save the CardDAV account.'));
      const passwordConfigured = persistedPasswordConfigured || password !== '';
      baseURL = data.base_url;
      username = data.username;
      enabled = data.enabled;
      schedule = data.schedule ?? '';
      persistedProvider = provider;
      persistedOAuthApp = oauthApp;
      persistedBaseURL = data.base_url;
      persistedUsername = data.username;
      persistedPasswordConfigured = passwordConfigured;
      persistedEnabled = data.enabled;
      persistedSchedule = data.schedule ?? '';
      password = '';
      testedTuple = '';
      status = `CardDAV account saved. Found ${data.books} address ${data.books === 1 ? 'book' : 'books'}.`;
      void onSaved();
    } catch (cause) {
      if (!current(generation, controller.signal)) return;
      error = cause instanceof Error ? cause.message : 'Unable to save the CardDAV account.';
    } finally {
      if (current(generation)) {
        if (requestController === controller) requestController = undefined;
        activeAction = undefined;
      }
    }
  }
  function apiErrorMessage(responseError: unknown, fallback: string): string {
    if (typeof responseError === 'object' && responseError !== null && 'message' in responseError) {
      const message = (
        responseError as {
          message?: unknown;
        }
      ).message;
      if (typeof message === 'string' && message) return message;
    }
    return fallback;
  }
  function current(generation: number, signal: AbortSignal | undefined = undefined): boolean {
    return !disposed && generation === actionGeneration && !signal?.aborted;
  }
</script>

{#snippet terminalCommands()}
  <p>POSIX shell</p>
  <code class="authorization-command">{authorizationCommand('posix')}</code>
  <p>Command Prompt</p>
  <p>Start Command Prompt with <code>cmd /d /v:off</code>, then paste:</p>
  <code class="authorization-command">{authorizationCommand('cmd')}</code>
{/snippet}

<SettingsSection title="CardDAV account">
  {#if error}<InlineNotice message={error} />{/if}
  {#if status}<InlineNotice tone="success" message={status} />{/if}

  <form
    onsubmit={(event) => {
      event.preventDefault();
      void saveAccount();
    }}
  >
    <label>
      Provider
      <SelectDropdown title="CardDAV provider" value={provider} options={[{ value: '', label: 'Other CardDAV server' }, { value: 'google', label: 'Google Contacts' }, { value: 'microsoft', label: 'Microsoft 365 or Outlook.com' }]} onchange={selectProvider} disabled={activeAction !== undefined} />
    </label>
    <div class="fields">
      {#if !oauth}
      <div class="field">
        <label class="field__label" for={`${uid}-url`}>Base URL</label>
        <TextInput id={`${uid}-url`} type="url" bind:value={baseURL} disabled={activeAction !== undefined} required block />
      </div>
      {/if}
      <div class="field">
        <label class="field__label" for={`${uid}-username`}>{google ? 'Google account email' : microsoft ? 'Microsoft account email' : 'Username'}</label>
        <TextInput
          id={`${uid}-username`}
          autocomplete="username"
          bind:value={username}
          disabled={activeAction !== undefined}
          required
          block
        />
      </div>
    {#if google}
      <label>
        OAuth app
        <TextInput bind:value={oauthApp} disabled={activeAction !== undefined} placeholder="Default Google OAuth app" block />
      </label>
      <div class="actions">
        <Button label={activeAction === 'authorize' ? 'Waiting for Google…' : 'Connect Google'} disabled={activeAction !== undefined} onclick={() => void connectGoogle()} />
        {#if activeAction === 'authorize'}<Button label="Cancel sign-in" onclick={() => requestController?.abort()} />{/if}
      </div>
      {#if googleSignInURL}<a href={googleSignInURL} target="_blank" rel="noreferrer">Open sign-in page</a>{/if}
      {#if systemBrowserSignIn}
        <p>Using a Web application OAuth client? Register <code>http://localhost:8089/callback</code> as an authorized redirect URI. A Desktop app client needs none. Keep existing permissions checked when granting contacts access.</p>
      {:else}
        <p>Register <code>{window.location.origin}/</code> as an authorized redirect URI in your Google OAuth app. Keep existing permissions checked when granting contacts access.</p>
      {/if}
      <p>Your contacts account and OAuth app can differ from your mail accounts. A matching Google authorization is reused; otherwise, CardDAV stores separate credentials.</p>
      <Disclosure variant="plain">{#snippet summary()}Authorize from the terminal instead{/snippet}
        {@render terminalCommands()}
        <p>For a remote daemon, copy the authorized token to that host before testing. <a href="https://msgvault.io/docs/usage/people-carddav/#google-contacts" target="_blank" rel="noreferrer">Google Contacts setup</a></p>
      </Disclosure>
    {:else if microsoft}
      <div class="actions">
        <Button label="Sign in with Microsoft…" disabled={activeAction !== undefined} onclick={() => void connectMicrosoft()} />
        {#if activeAction === 'authorize'}<Button label="Cancel sign-in" onclick={() => requestController?.abort()} />{/if}
      </div>
      {#if microsoftCode}
        <div class="device-code">
          <p>Open <a href={microsoftCode.uri} target="_blank" rel="noreferrer">Microsoft sign-in</a> and enter <CopyValue value={microsoftCode.code} label="code" /></p>
        </div>
      {/if}
      <p class="field__hint">Your Microsoft app registration needs the delegated <code>Contacts.ReadWrite</code> permission. <a href="https://msgvault.io/docs/usage/people-carddav/#microsoft-contacts" target="_blank" rel="noreferrer">Microsoft Contacts setup</a></p>
    {:else}
      <div class="field">
        <label class="field__label" for={`${uid}-password`}>Password</label>
        <TextInput
          id={`${uid}-password`}
          type="password"
          autocomplete="current-password"
          bind:value={password}
          disabled={activeAction !== undefined}
          required={passwordRequiredForSave()}
          ariaDescribedby={`${uid}-password-hint`}
          block
        />
        <span class="field__hint" id={`${uid}-password-hint`}>
          {passwordRequiredForSave()
            ? 'Required for a new or changed account.'
            : canReusePersistedPassword()
              ? 'Leave blank to keep the stored password.'
              : 'Not needed to disable the account.'}
        </span>
      </div>
      {/if}
    </div>
    <div class="field">
      <div class="field__head">
        <span class="field__label">Automatic sync</span>
        <Toggle bind:checked={enabled} disabled={activeAction !== undefined} label="Enabled" />
      </div>
      <CronField label="Schedule" bind:value={schedule} disabled={activeAction !== undefined} />
    </div>

    <div class="actions">
      <Button
        disabled={activeAction !== undefined}
        label={activeAction === 'test' ? 'Testing…' : 'Test CardDAV connection'}
        onclick={() => void testConnection()}
      />
      <Button
        type="submit"
        disabled={activeAction !== undefined}
        tone="info"
        surface="solid"
        label={activeAction === 'save' ? 'Saving…' : 'Save CardDAV account'}
      />
    </div>
  </form>
</SettingsSection>

<style>
  .authorization-command { overflow-wrap: anywhere; user-select: all; }
  p { margin: 0; color: var(--text-secondary); }
  form {
    display: grid;
    gap: var(--space-5);
  }
  /* The Layout scale: 16 between fields, 4 from a label to its field and from a field to its hint. */
  .fields {
    display: grid;
    gap: var(--space-pane);
  }
  .fields,
  .field {
    max-width: 26rem;
  }
  .field {
    display: grid;
    gap: var(--space-tight);
  }
  .field__head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-group);
  }
  form label:not(.field__label) {
    display: grid;
    gap: var(--space-tight);
    max-width: 26rem;
  }
  form label:not(.field__label),
  .field__label {
    color: var(--text-secondary);
    font-size: var(--type-meta-size);
    line-height: var(--type-meta-line);
    font-weight: 500;
  }
  .field__hint {
    color: var(--text-muted);
    font-size: var(--type-small-size);
    line-height: var(--type-small-line);
  }
  .actions {
    display: flex;
    flex-wrap: wrap;
    gap: var(--space-group);
  }
  .device-code :global(.kit-copy-value-wrap) { vertical-align: -0.05em; }
</style>
