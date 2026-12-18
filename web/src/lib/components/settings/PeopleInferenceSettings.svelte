<script lang="ts">
  import { Button, Checkbox, RadioGroup, SelectDropdown, TextInput } from '@kenn-io/kit-ui';
  import type { APIClient } from '../../api/client';
  import type { PeopleInferencePresetCreateRequest } from '../../api/generated/models';
  import { credentialStatus, PeopleInferenceController } from '../../settings/people-inference-controller.svelte';
  import TrackedFieldsList from './TrackedFieldsList.svelte';
  import { trackUnsavedForm } from '../../settings/unsaved-forms.svelte';

  let { client, controller, configSaving = false }: {
    client: APIClient;
    controller: PeopleInferenceController;
    configSaving?: boolean;
  } = $props();
  const busy = $derived(controller.busy || configSaving);
  let trackedFields = $state<TrackedFieldsList>();
  export function refreshFields(saved?: { slug: string; sensitive: boolean }): void { trackedFields?.refresh(saved); }
  let chosenProvider = $state<PeopleInferencePresetCreateRequest['preset_id']>('openai');
  const sharedLabel = $derived(controller.status?.shared_label);
  const sharedModel = $derived(controller.status?.shared_model ?? '');
  // A shared selection falls back to OpenAI when the other app stops offering it.
  const provider = $derived(chosenProvider === 'shared' && !sharedLabel ? 'openai' : chosenProvider);
  const providerOptions = $derived([
    { value: 'openai', label: 'OpenAI Platform' }, { value: 'openrouter', label: 'OpenRouter' }, { value: 'venice', label: 'Venice' },
    ...(sharedLabel ? [{ value: 'shared', label: `Provider set in ${sharedLabel}` }] : []),
  ]);
  const sharedUnavailableNote = 'The other app no longer offers this provider. Reload once it does, then check it again.';
  let name = $state('');
  let model = $state('');
  let key = $state('');
  let replacementKey = $state('');
  let allowedSources = $state<string[]>([]);
  let sourceSince = $state('');
  let sourceUntil = $state('');
  let sensitiveChoice = $state('');
  let retentionPosture = $state('');
  let trainingPosture = $state('');
  let removeConfirmationName = $state('');
  trackUnsavedForm({
    dirty: () => Boolean(name || model || key || replacementKey || allowedSources.length || sourceSince || sourceUntil ||
      sensitiveChoice || retentionPosture || trainingPosture),
    discard: () => {
      name = model = key = replacementKey = sourceSince = sourceUntil = '';
      sensitiveChoice = retentionPosture = trainingPosture = '';
      allowedSources = [];
    },
  });

  async function createProfile(): Promise<void> {
    const stableName = name.trim();
    if (!/^[A-Za-z0-9._:-]+$/.test(stableName)) {
      controller.error = 'Enter a valid profile name using letters, digits, dots, underscores, colons, or hyphens.';
      return;
    }
    const shared = provider === 'shared';
    if (!shared && (!model.trim() || !key) || allowedSources.length === 0 || !sourceSince ||
      !retentionPosture.trim() || !trainingPosture.trim() || !sensitiveChoice) {
      controller.error = shared ? 'Complete the archive disclosure policy before creating a profile.'
        : 'Complete the model, key, and archive disclosure policy before creating a profile.';
      return;
    }
    await controller.create(stableName, {
      preset_id: provider, model: shared ? sharedModel : model.trim(), allowed_sources: allowedSources,
      source_since: sourceSince, source_until: sourceUntil || undefined,
      allow_sensitive: sensitiveChoice === 'allow',
      retention_posture: retentionPosture.trim(), training_posture: trainingPosture.trim(),
    }, shared ? '' : key);
    key = '';
    if (controller.status?.profiles.some((profile) => profile.name === stableName)) {
      name = '';
      model = '';
      allowedSources = [];
      sourceSince = '';
      sourceUntil = '';
      sensitiveChoice = '';
      retentionPosture = '';
      trainingPosture = '';
    }
  }

  async function saveReplacementKey(): Promise<void> {
    await controller.saveKey(replacementKey);
    replacementKey = '';
  }

  function setSource(source: string, checked: boolean): void {
    allowedSources = checked ? [...allowedSources, source] : allowedSources.filter((item) => item !== source);
  }
</script>

<section class="people-inference" aria-label="People sweep settings">
  <header>
    <h2>People sweep</h2>
    <p>A synthetic check and your consent are required before use.</p>
    <Button disabled={controller.loading || busy} onclick={() => void controller.load()} label="Reload people sweep settings" />
  </header>

  {#if controller.loading}
    <p role="status">Loading people sweep settings…</p>
  {:else if !controller.status}
    <p role="alert">{controller.error || 'Unable to load people sweep settings.'}</p>
  {:else}
    {#if controller.error}<p role="alert" class="error">{controller.error}</p>{/if}
    {#if controller.status.pending_restart}
      <p role="status">The running daemon still uses {controller.status.running_name || 'no profile'}.</p>
    {/if}
    <div class="state">
      <p><strong>Configured:</strong> {controller.status.configured_name || 'None'} ({controller.status.configured_enabled ? 'enabled' : 'disabled'})</p>
      <p><strong>Running:</strong> {controller.status.running_name || 'None'} ({controller.status.running_enabled ? 'enabled' : 'disabled'})</p>
      {#if controller.status.configured_enabled}
        <Button disabled={busy} onclick={() => void controller.disable()} label="Disable people sweep" />
      {/if}
    </div>

    <form class="form" onsubmit={(event) => { event.preventDefault(); void createProfile(); }}>
      <h3>Add a profile</h3>
      <SelectDropdown title="Provider" value={provider} disabled={busy}
        options={providerOptions}
        onchange={(value) => { chosenProvider = value as typeof chosenProvider; key = ''; }} />
      <label>Profile name<TextInput bind:value={name} required autocomplete="off" disabled={busy} block /></label>
      {#if provider === 'shared'}
        <p class="note">Model {sharedModel}, set by {sharedLabel}</p>
      {:else}
        <label>Model ID<TextInput bind:value={model} required autocomplete="off" block /></label>
        <label>API key<TextInput type="password" bind:value={key} autocomplete="new-password" required block /></label>
      {/if}
      <fieldset>
        <legend>Archive source classes</legend>
        <Checkbox label="Conversation text" checked={allowedSources.includes('conversation_text')} onchange={(checked) => setSource('conversation_text', checked)} />
        <Checkbox label="Meeting text" checked={allowedSources.includes('meeting_text')} onchange={(checked) => setSource('meeting_text', checked)} />
      </fieldset>
      <label>Archive data since (YYYY-MM-DD)<TextInput bind:value={sourceSince} placeholder="YYYY-MM-DD" required block /></label>
      <label>Archive data until (optional, YYYY-MM-DD)<TextInput bind:value={sourceUntil} placeholder="YYYY-MM-DD" block /></label>
      <div class="disclosure-policy">
        <RadioGroup legend="Sensitive archive content" name="sensitive-content" required
          value={sensitiveChoice} onchange={(value) => sensitiveChoice = value ?? ''}
          options={[{ value: 'allow', label: 'Allow sensitive content' }, { value: 'exclude', label: 'Exclude sensitive content' }]} />
        <p>Real sweeps send archive text to this provider. Excluding sensitive content permits only the synthetic check.</p>
      </div>
      <label>Retention statement<TextInput bind:value={retentionPosture} required autocomplete="off" block /></label>
      <label>Training statement<TextInput bind:value={trainingPosture} required autocomplete="off" block /></label>
      <Button type="submit" disabled={busy} label="Create profile" />
    </form>

    {#if controller.status.profiles.length}
      <div class="profile">
        <h3>Profile setup</h3>
        <SelectDropdown title="Profile" value={controller.selectedName} disabled={busy}
          options={controller.status.profiles.map((profile) => ({ value: profile.name, label: profile.name }))}
          onchange={(value) => { removeConfirmationName = ''; replacementKey = ''; controller.choose(value); }} />
        {#if controller.selectedProfile}
          {@const profile = controller.selectedProfile}
          {@const sharedGone = profile.shared && !profile.credential_env}
          <dl>
            <div><dt>Provider</dt><dd>{profile.shared ? (sharedGone ? 'Shared provider unavailable' : `Provider set in ${sharedLabel ?? 'the other app'}`) : profile.preset_id || profile.protocol}</dd></div>
            <div><dt>Model</dt><dd>{profile.model || 'Not configured'}</dd></div>
            <div><dt>Credential</dt><dd>{sharedGone ? 'Unavailable' : credentialStatus(profile)}</dd></div>
            <div><dt>Last check</dt><dd>{profile.checked ? 'Checked for this profile' : 'Not checked'}</dd></div>
            <div><dt>Consent</dt><dd>{profile.consent_active ? 'Granted for this profile' : 'Not granted'}</dd></div>
          </dl>
          {#if profile.protocol !== 'codex_app_server' && profile.credential_source !== 'env' && !profile.shared}
            <form class="replacement-key" onsubmit={(event) => { event.preventDefault(); void saveReplacementKey(); }}>
              <label>Replacement API key<TextInput type="password" bind:value={replacementKey} autocomplete="new-password" required block /></label>
              <Button type="submit" disabled={busy} label="Save API key" />
            </form>
          {/if}
          <div class="actions">
            <Button disabled={busy || sharedGone || !profile.credential_configured || profile.protocol === 'codex_app_server'} onclick={() => void controller.check()} label="Check provider" />
            <Button disabled={busy || !controller.canSelect} onclick={() => void controller.select()} label="Select and enable" />
            {#if profile.consent_active}
              <Button disabled={busy} onclick={() => void controller.revoke()} label="Revoke consent" />
            {/if}
            {#if removeConfirmationName !== controller.selectedName}
              <Button disabled={busy || controller.status.profiles.length < 2 || (controller.status.configured_enabled && controller.status.configured_name === controller.selectedName)} onclick={() => removeConfirmationName = controller.selectedName} label="Remove profile" />
            {/if}
          </div>
          {#if sharedGone}
            <p class="note">{sharedUnavailableNote}</p>
          {:else if profile.shared && !profile.checked}
            <p class="note">The shared provider is new or changed. Check it again, then grant consent.</p>
          {/if}
          {#if controller.status.profiles.length < 2}
            <p class="note">Add another profile before removing this one.</p>
          {/if}
          {#if removeConfirmationName === controller.selectedName}
            <div>
              <p>Removing {removeConfirmationName} removes its stored credential and saved policy. This cannot be undone.</p>
              <Button disabled={busy || controller.status.profiles.length < 2} onclick={() => {
                const target = removeConfirmationName;
                removeConfirmationName = '';
                void controller.remove(target);
              }} label="Confirm removal" />
              <Button disabled={busy} onclick={() => removeConfirmationName = ''} label="Cancel removal" />
            </div>
          {/if}
          {#if controller.checkedProfile}
            {@const disclosure = controller.checkedProfile}
            <section class="disclosure" aria-label="Archive disclosure">
              <h4>Review archive disclosure</h4>
              <p>Source classes: {disclosure.allowed_sources.join(', ') || 'None'}</p>
              <p>Date bounds: {disclosure.source_since || 'Unbounded'} to {disclosure.source_until || 'Unbounded'}</p>
              <p>Sensitive content: {disclosure.allow_sensitive ? 'Allowed' : 'Excluded'}</p>
              <p>{disclosure.shared ? `Provider: the provider set in ${sharedLabel ?? 'another app'}` : `Provider endpoint: ${disclosure.endpoint}`}</p>
              <p>Retention: {disclosure.retention_posture}</p>
              <p>Training: {disclosure.training_posture}</p>
              <Checkbox bind:checked={controller.disclosureConfirmed} label="I confirm this exact disclosure" />
              <Button disabled={busy || !controller.canConsent} onclick={() => void controller.consent()} label="Grant consent" />
            </section>
          {/if}
        {/if}
      </div>
    {/if}
  {/if}
  <TrackedFieldsList {client} bind:this={trackedFields} />
</section>

<style>
  /* Matches the Settings form: small labels, 6px inside a field, 16px between fields. */
  .people-inference { display: grid; gap: var(--space-7); min-width: 0; overflow-wrap: anywhere; }
  p { margin: 0; }
  h2, h3, h4 { margin: 0; font-size: var(--font-size-md); font-weight: var(--font-weight-semibold); }
  h4 { font-size: var(--font-size-sm); }
  header { display: grid; justify-items: start; gap: var(--control-gap); }
  header p { color: var(--text-muted); font-size: var(--font-size-xs); }
  .state { display: grid; justify-items: start; gap: var(--space-2); font-size: var(--font-size-sm); }
  .form, .profile, .disclosure, .replacement-key { display: grid; gap: var(--section-gap); min-width: 0; }
  .form, .profile { border: 1px solid var(--border-muted); border-radius: var(--radius-md); padding: var(--pane-pad-x); }
  label { display: grid; gap: var(--control-gap); min-width: 0; color: var(--text-secondary); font-size: var(--font-size-xs); }
  fieldset, .disclosure-policy { display: grid; gap: var(--space-3); min-width: 0; margin: 0; padding: 0; border: 0; }
  legend { margin-bottom: var(--control-gap); padding: 0; color: var(--text-secondary); font-size: var(--font-size-xs); }
  .disclosure-policy p { color: var(--text-muted); font-size: var(--font-size-2xs); }
  dl { display: grid; gap: var(--space-2); margin: 0; font-size: var(--font-size-sm); }
  dl div { display: grid; grid-template-columns: 6rem minmax(0, 1fr); gap: var(--space-3); }
  dt { color: var(--text-muted); }
  dd { margin: 0; }
  .actions { display: flex; flex-wrap: wrap; gap: var(--control-gap); }
  .note { color: var(--text-muted); font-size: var(--font-size-xs); }
  .error { color: var(--danger); }
</style>
