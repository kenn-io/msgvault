<script lang="ts">
  import InlineNotice from '../common/InlineNotice.svelte';
  import { untrack } from 'svelte';
  import type { APIClient } from '../../api/client';
  import type { DirectoryController } from '../../directory/controller.svelte';
  import { formatContactDate } from '../../directory/labels';
  import PersonFields from './PersonFields.svelte';
  import DetailRow from './DetailRow.svelte';
  import DetailSection from './DetailSection.svelte';
  import EmptyLine from '../common/EmptyLine.svelte';
  import PersonMeetings from './PersonMeetings.svelte';
  import PersonFacts from './PersonFacts.svelte';
  import OrganizationEmploymentTab from '../directory/OrganizationEmploymentTab.svelte';
  import RelationshipsTab from '../directory/RelationshipsTab.svelte';
  import PersonNetwork from '../directory/PersonNetwork.svelte';
  import PersonOpenLoops from '../directory/PersonOpenLoops.svelte';
  import PersonAgenda from '../directory/PersonAgenda.svelte';
  import PersonBriefCard from '../directory/PersonBriefCard.svelte';
  let { client, directory, personID, onOpenPerson = () => undefined, onAnnounce, onOpenSettings, sweepConfigured, onOpenMeeting }:
    { client: APIClient; directory: DirectoryController; personID: number; onOpenPerson?: (id: number) => void;
      onOpenMeeting?: (meeting: import('../../api/generated/models').MeetingRef) => void; sweepConfigured?: boolean; onAnnounce?: (text: string) => void; onOpenSettings?: (category?: string) => void } = $props();
  let organizationRequest = $state<{ id: number; key: number }>();
  let requestKey = 0;
  const profile = $derived(directory.selectedPersonID === personID ? directory.profile : null);
  const entity = $derived(directory.selectedPersonID === personID ? directory.entity : null);
  const bundle = $derived(directory.selectedPersonID === personID ? directory.detail : null);
  $effect(() => { const owner = profile, collection = entity; if (owner) untrack(() => { void owner.reloadDefinitions(); void collection?.load(); }); });
</script>

<div class="details">
  {#if directory.detailLoading}<p role="status">Loading details…</p>{/if}
  {#if bundle}
    {@const errors = Object.entries(bundle.errors).filter(([section]) => section !== 'attributes' || !profile).map(([, message]) => message)}
    {#if bundle.personNotFound}<InlineNotice message="This person isn't in your archive anymore." />
    {:else if errors.length}<InlineNotice message="Couldn't load these details." details={errors.join('\n')} actionLabel="Retry" onaction={() => void (profile ? profile.reload() : directory.loadSelection(personID))} />{/if}
  {/if}
  {#if profile}
    {@const contact = bundle?.contactState}
    <PersonFields controller={profile} {onAnnounce} overdue={contact?.cadence_status === 'overdue'}>
      {#snippet summary()}
        {#if contact && (contact.interaction_count > 0 || contact.last_contact_at)}
          <DetailRow label="Last contact">
            <span>{#if contact.last_contact_at}{formatContactDate(contact.last_contact_at)}{' · '}{/if}{contact.interaction_count.toLocaleString()} {contact.interaction_count === 1 ? 'interaction' : 'interactions'}</span>
          </DetailRow>
        {/if}
      {/snippet}
    </PersonFields>
    {#if entity}
      <OrganizationEmploymentTab controller={entity} {personID} {organizationRequest} {onOpenPerson} />
      <RelationshipsTab {client} controller={entity} {personID} personName={profile.person?.display_name} {onOpenPerson} />
      <PersonNetwork controller={entity} {onOpenPerson} onOpenOrganization={(id) => organizationRequest = { id, key: ++requestKey }} />
    {/if}
    <PersonOpenLoops {client} {personID} refreshKey={String(profile.person?.revision)} />
    <PersonAgenda {client} {personID} refreshKey={String(profile.person?.revision)} {onAnnounce} onSetUp={() => onOpenSettings?.('tasks')} />
    <PersonFacts {client} {personID} {profile} {entity} onManageFields={() => onOpenSettings?.('people_catalog')} refreshKey={profile.person} onSetUp={sweepConfigured === false ? () => onOpenSettings?.('people_catalog') : undefined} />
    <PersonBriefCard {client} {personID} refreshKey={String(profile.person?.revision)} {onAnnounce} onSetUp={sweepConfigured === false ? () => onOpenSettings?.('people_catalog') : undefined} />
    {#if profile.person}
      {#if profile.person.participant_ids.length > 0}<PersonMeetings {client} {personID} refreshKey={String(profile.person.revision)} {onOpenMeeting} />
      {:else}<DetailSection title="Meetings"><EmptyLine message="No meetings yet" /></DetailSection>{/if}
    {/if}
  {/if}
</div>
<style>
  /* L2: sections 24 apart; the pane around them fills to 880 and ends 32 below the last one. */
  .details { display: flex; min-width: 0; flex-direction: column; gap: var(--space-section); }
  .details > p { margin: 0; color: var(--text-muted); font-size: var(--type-meta-size); line-height: var(--type-meta-line); }
</style>
