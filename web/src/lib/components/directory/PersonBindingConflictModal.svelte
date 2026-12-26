<script lang="ts">
  import {
    getPersonProfile as generatedGetPersonProfile,
    mergePersons as generatedMergePersons,
  } from '../../api/generated/api/api';
  import {
    appShortcuts,
    Button,
    Checkbox,
    Modal,
    SegmentedControl,
    showFlash,
    Spinner,
    type SegmentedControlOption,
  } from '@kenn-io/kit-ui';
  import { flushSync, onDestroy, onMount, untrack } from 'svelte';
  import { createBrowserRequestID } from '../../api/request-id';
  import { isRetryableStatus } from '../../directory/controller.svelte';
  import type { APIClient } from '../../api/client';
  import {
    isMatchingPersonETag,
    isPersonMergeRevisionConflict,
    validatePersonMergeRequired,
    type PersonMergeSuccess,
    type ValidatedPersonMergeRequired,
  } from '../../directory/person-merge';
  const PROFILE_RELOAD_RETRY_DELAYS_MS = [500, 1000, 2000];
  const PROFILE_RELOAD_TIMEOUT_MS = 10_000;
  const PROFILE_RELOAD_MAX_RETRY_AFTER_MS = 30_000;
  type Profile = ValidatedPersonMergeRequired['profiles'][number];
  interface Props {
    client: APIClient;
    conflict: ValidatedPersonMergeRequired;
    onOpenProfile: (personID: number) => void;
    onSuccess: (success: PersonMergeSuccess) => void | Promise<void>;
    onClose: () => void;
  }
  let { client, conflict, onOpenProfile, onSuccess, onClose }: Props = $props();
  let profiles = $state<[Profile, Profile]>(untrack(() => [conflict.profiles[0], conflict.profiles[1]]));
  let survivorID = $state<number | null>(null);
  let confirmed = $state(false);
  let pending = $state(false);
  let completed = $state(false);
  let error = $state<string | null>(null);
  let idempotencyKey = $state<string | null>(null);
  let reloadRequired = $state(false);
  let publishHint = $state<string | null>(null);
  const busy = $derived(pending && !reloadRequired);
  let requestGeneration = 0;
  let disposed = false;
  let abortController: AbortController | undefined;
  let releaseShortcutScope: (() => void) | undefined;
  const options = $derived<SegmentedControlOption[]>(
    profiles.map((profile) => ({
      value: String(profile.person.id),
      label: profileLabel(profile),
    })),
  );
  onMount(() => {
    releaseShortcutScope = appShortcuts.pushScope('person-binding-conflict-modal');
  });
  onDestroy(() => {
    disposed = true;
    requestGeneration += 1;
    abortController?.abort();
    releaseShortcutScope?.();
  });
  // The open dialog shows the hint itself, so the flash appears only once it closes.
  // It stays until dismissed: the duration is the longest a browser timer allows.
  onDestroy(() => {
    if (publishHint) showFlash(publishHint, { tone: 'info', durationMs: 2_147_483_647 });
  });
  function refusalMessage(refusal: { error?: string; message?: string } | undefined, survivor: Profile): string {
    if (refusal?.error !== 'person_carddav_published') return refusal?.message ?? 'The people could not be merged.';
    return `Unpublish these people before merging. For each published one, open the profile, choose More actions, then Publish to address book…, and turn off the switch under CardDAV publication. Then merge again, open ${profileName(survivor)}'s profile, and turn that switch on the same way.`;
  }
  function profileName(profile: Profile): string {
    return profile.person.display_name?.trim() || `Person ${profile.person.id}`;
  }
  function profileLabel(profile: Profile): string {
    return `${profileName(profile)} (Person ${profile.person.id})`;
  }
  function selectSurvivor(value: string): void {
    const nextID = Number(value);
    if (nextID === survivorID) return;
    survivorID = nextID;
    confirmed = false;
    idempotencyKey = null;
    error = null;
  }
  async function finish(success: PersonMergeSuccess): Promise<void> {
    try {
      await onSuccess(success);
    } catch {
      error = 'People were merged, but the surrounding view could not be refreshed.';
    }
  }
  function requestClose(): void {
    if (busy || completed) return;
    onClose();
  }
  async function loadProfile(personID: number, signal: AbortSignal): Promise<Profile> {
    for (let attempt = 0; ; attempt++) {
      let result: Awaited<ReturnType<typeof generatedGetPersonProfile>> | undefined;
      try {
        result = await generatedGetPersonProfile({ id: personID }, {
          ...client,
          signal: AbortSignal.any([signal, AbortSignal.timeout(PROFILE_RELOAD_TIMEOUT_MS)]),
        });
      } catch {
        // Retry failed requests after the backoff.
      }
      if (result && !isRetryableStatus(result.response.status)) {
        const etag = result.response.headers.get('ETag');
        if (!result.data || result.data.id !== personID || !isMatchingPersonETag(etag, personID)) {
          throw new Error('Invalid profile');
        }
        return { person: result.data, etag };
      }
      let delay = PROFILE_RELOAD_RETRY_DELAYS_MS[attempt];
      if (delay === undefined) throw new Error('Profile reload failed');
      const retryAfter = result?.response.headers.get('Retry-After');
      if (retryAfter) {
        const requestedDelay = /^\d+$/.test(retryAfter)
          ? Number(retryAfter) * 1000
          : Date.parse(retryAfter) - Date.now();
        if (requestedDelay > PROFILE_RELOAD_MAX_RETRY_AFTER_MS) throw new Error('Profile reload deferred');
        if (Number.isFinite(requestedDelay)) {
          delay = Math.max(delay, requestedDelay);
        }
      }
      await new Promise<void>((resolve) => setTimeout(resolve, delay));
      if (signal.aborted) throw new Error('Profile reload aborted');
    }
  }
  async function reloadProfiles(generation: number, signal: AbortSignal): Promise<void> {
    const controller = new AbortController();
    const reloadSignal = AbortSignal.any([signal, controller.signal]);
    try {
      const refreshed = await Promise.all(profiles.map((profile) => loadProfile(profile.person.id, reloadSignal)));
      if (disposed || generation !== requestGeneration) return;
      const next = validatePersonMergeRequired({
        error: 'person_merge_required',
        message: conflict.message,
        profiles: refreshed,
      });
      if (!next) {
        error = "The profiles changed, but couldn't be reloaded. Retry profile reload.";
        return;
      }
      profiles = next.profiles;
      survivorID = null;
      confirmed = false;
      idempotencyKey = null;
      reloadRequired = false;
      error = 'The profiles changed. Review them, choose which to keep, and confirm the merge.';
    } catch (cause) {
      if (disposed || generation !== requestGeneration || signal.aborted) return;
      error = "The profiles changed, but couldn't be reloaded. Retry profile reload.";
    } finally {
      controller.abort();
    }
  }
  async function retryProfileReload(): Promise<void> {
    if (pending || completed || !reloadRequired) return;
    pending = true;
    error = null;
    abortController = new AbortController();
    const generation = ++requestGeneration;
    try {
      await reloadProfiles(generation, abortController.signal);
    } finally {
      if (!disposed && generation === requestGeneration) pending = false;
    }
  }
  async function submit(): Promise<void> {
    if (pending || completed || reloadRequired || !confirmed || survivorID === null) return;
    const survivor = profiles.find((profile) => profile.person.id === survivorID);
    const absorbed = profiles.find((profile) => profile.person.id !== survivorID);
    if (!survivor || !absorbed) return;
    idempotencyKey ??= createBrowserRequestID();
    pending = true;
    error = null;
    abortController = new AbortController();
    const generation = ++requestGeneration;
    try {
      const response = await generatedMergePersons(
        { id: survivor.person.id },
        { absorbed_person_id: absorbed.person.id },
        {
          ...client,
          signal: abortController.signal,
          headers: {
            'If-Match': `${survivor.etag}, ${absorbed.etag}`,
            'Idempotency-Key': idempotencyKey,
          },
        },
      );
      if (disposed || generation !== requestGeneration) return;
      if (response.data) {
        completed = true;
        const responseETag = response.response.headers.get('ETag');
        const success: PersonMergeSuccess = {
          result: response.data,
          survivor: response.data.person,
          responseETag: isMatchingPersonETag(responseETag, response.data.person.id) ? responseETag : null,
        };
        if (response.data.carddav_publish_opt_out) {
          publishHint = `CardDAV sync won't add or update the merged person. To publish them, open ${profileName({ person: success.survivor, etag: '' })}'s profile and choose More actions, then Publish to address book…, and turn on the switch under CardDAV publication.`;
          flushSync();
        }
        await finish(success);
        return;
      }
      confirmed = false;
      idempotencyKey = null;
      if (isPersonMergeRevisionConflict(response.error)) {
        reloadRequired = true;
        await reloadProfiles(generation, abortController.signal);
      } else {
        error = refusalMessage(response.error, survivor);
      }
    } catch (cause) {
      if (disposed || generation !== requestGeneration || abortController.signal.aborted) return;
      error = cause instanceof Error ? cause.message : 'The merge request could not be sent.';
    } finally {
      if (!disposed && generation === requestGeneration) pending = false;
    }
  }
</script>

<Modal
  title="Resolve person merge"
  ariaLabel="Resolve person merge"
  closeLabel="Close person merge"
  closable={!busy && !completed}
  closeOnOverlayClick={!busy && !completed}
  onclose={requestClose}
  maxWidth="min(680px, calc(100vw - 32px))"
>
  <div class="conflict" aria-busy={pending}>
    <p>
      These identities already belong to different durable profiles. Inspect both profiles, then choose the one that
      survives.
    </p>

    <div class="profiles">
      {#each profiles as profile (profile.person.id)}
        <article>
          <strong>{profileName(profile)}</strong>
          <span>Person {profile.person.id}, revision {profile.person.revision}</span>
          <Button
            surface="soft"
            label={`Open ${profileName(profile)} profile`}
            disabled={pending}
            onclick={() => onOpenProfile(profile.person.id)}
          />
        </article>
      {/each}
    </div>

    <SegmentedControl
      ariaLabel="Merge survivor"
      {options}
      value={survivorID === null ? '' : String(survivorID)}
      onchange={selectSurvivor}
      disabled={pending || completed || reloadRequired}
      block
    />

    <Checkbox
      checked={confirmed}
      label="I understand this consolidates both profiles into the selected survivor."
      disabled={survivorID === null || pending || completed || reloadRequired}
      onchange={(checked) => {
        confirmed = checked;
      }}
    />

    <div class="feedback">
      {#if reloadRequired && pending}<p class="loading" role="status"><span aria-hidden="true"><Spinner size={16} /></span> Reloading profiles…</p>{/if}
      {#if error}<p class="error" role="alert">{error}</p>{/if}
      {#if completed}<p role="status">People merged.</p>{/if}
      {#if publishHint}<p role="status">{publishHint}</p>{/if}
    </div>
  </div>

  {#snippet footer()}
    <Button surface="soft" label="Cancel" disabled={busy || completed} onclick={requestClose} />
    {#if !completed}
      {#if reloadRequired && !pending}
        <Button
          surface="soft"
          label="Retry profile reload"
          disabled={pending}
          onclick={() => void retryProfileReload()}
        />
      {/if}
      <Button
        tone="info"
        surface="solid"
        label="Merge into selected survivor"
        disabled={pending || reloadRequired || survivorID === null || !confirmed}
        onclick={() => void submit()}
      />
    {/if}
  {/snippet}
</Modal>

<style>
  .conflict {
    display: grid;
    gap: var(--space-4);
    min-width: min(34rem, calc(100vw - 64px));
  }
  p {
    margin: 0;
  }
  .profiles {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: var(--space-3);
  }
  article {
    display: grid;
    align-content: start;
    gap: var(--space-2);
    padding: var(--space-4);
    border: var(--border-width) solid var(--border-default);
    border-radius: var(--radius-sm);
    background: var(--bg-inset);
  }
  article span {
    color: var(--text-muted);
    font-size: var(--font-size-sm);
  }
  .feedback {
    display: grid;
    gap: var(--space-4);
    min-height: 20px;
  }
  .loading {
    display: flex;
    align-items: center;
    gap: var(--space-4);
    color: var(--text-muted);
  }
  .error {
    color: var(--text-danger);
  }
  @media (max-width: 640px) {
    .feedback {
      min-height: 32px;
    }
    .profiles {
      grid-template-columns: 1fr;
    }
  }
</style>
