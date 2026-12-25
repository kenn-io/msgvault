<script lang="ts">
  import XIcon from '@lucide/svelte/icons/x';
  import { Disclosure, Button, CopyValue, IconButton, copyToClipboard } from '@kenn-io/kit-ui';

  import type { DomainSummary, PersonSummary } from '../../explore/models';
  import { dialTarget } from '../../people/contact-links';
  import type { LinkOutcome } from '../../relationships/controller.svelte';
  import { identityChipText } from '../../relationships/identity-chip';
  import DetailRow from './DetailRow.svelte';
  import DetailSection from './DetailSection.svelte';

  let { detail, onUnlinkParticipants, onAnnounce, profileParticipants, listedInDetails = [] }:
    {
      profileParticipants?: number[];
      detail: PersonSummary | DomainSummary | null;
      onUnlinkParticipants: (a: number, b: number) => Promise<LinkOutcome>;
      onAnnounce?: (message: string) => void;
      /** Details already lists this profile's own emails and phones, so they show once, there. */
      listedInDetails?: (Pick<import('../../api/generated/models').PersonContactPoint, 'address_kind' | 'normalized_value'> & Partial<Pick<import('../../api/generated/models').PersonContactPoint, 'original_value'>>)[];
    } = $props();
  let confirmingParticipantID = $state<number | null>(null);
  let expanded = $state<Record<string, boolean>>({});
  let unlinking = $state(false);
  let unlinkError = $state<string | null>(null);

  function isPersonDetail(value: PersonSummary | DomainSummary): value is PersonSummary {
    return 'identifiers' in value;
  }

  /** The open person's id, or null for a domain/empty detail. Read again
   * after every `await` in the mutation flows below instead of trusting a
   * value captured before the await: `detail` is a reactive prop, and
   * navigating to a different person (or a domain, or clearing the target)
   * while a link/unlink call is in flight replaces it out from under the
   * pending promise. */
  function currentPersonID(): number | null {
    return detail && isPersonDetail(detail) ? detail.id : null;
  }

  /** Cluster members (from PersonCluster.member_ids) with no row in
   * `identifiers` at all — e.g. linked purely by a manual participant link
   * with no stored email/phone evidence. Without a fallback chip for these,
   * such a member has no detach control anywhere in the UI: the identifier
   * loop below never renders anything for it. */
  const unrepresentedMembers = $derived.by((): number[] => {
    if (!detail || !isPersonDetail(detail) || !detail.cluster) return [];
    const known = new Set(identifiers.map((identifier) => identifier.participant_id));
    return (detail.cluster.member_ids ?? []).filter((id) => id !== detail.id && !known.has(id));
  });
  function addressKey(type: string, value: string): string {
    const trimmed = value.trim();
    const normalized = type === 'email' ? trimmed.toLowerCase() : type === 'phone' ? dialTarget(trimmed) ?? trimmed : trimmed;
    return `${type}:${normalized}`;
  }
  /** Each address shows once: with a saved profile, this person's own emails and phones are in Details,
   * and this section keeps only what it alone offers, linked profiles' addresses with Unlink and other identifiers. */
  const identifiers = $derived.by(() => {
    if (!detail || !isPersonDetail(detail)) return [];
    const all = detail.identifiers ?? [];
    const listed = new Set(listedInDetails.flatMap(point => [point.normalized_value, point.original_value].filter((value): value is string => !!value).map(value => addressKey(point.address_kind, value))));
    return all.filter(identifier => identifier.participant_id !== detail.id || !listed.has(addressKey(identifier.type, identifier.value)));
  });
  /** Unlinking keeps a saved profile's bindings, so say so before the user confirms. */
  const sharedAfterUnlink = $derived.by(() => {
    if (!detail || !isPersonDetail(detail) || !detail.profile || confirmingParticipantID === null) return '';
    // The saved profile didn't load, so sharing can't be ruled out.
    if (!profileParticipants) return ' Both contacts may still share one saved profile.';
    if (!profileParticipants.includes(confirmingParticipantID)) return '';
    return detail.cluster?.member_ids.some(id => id !== confirmingParticipantID && profileParticipants.includes(id))
      ? ' Both contacts will still share one saved profile.' : '';
  });
  const empty = $derived(identifiers.length === 0 && unrepresentedMembers.length === 0 && unlinkError === null);

  /** Evidence detail lives in the chip tooltip, in human words — internal
   * provenance identifiers never reach user-visible text. */
  function identifierTooltip(identifier: { type: string; is_primary: boolean; provenance: string }): string {
    const parts = [identifier.type, identifier.is_primary ? 'primary' : 'secondary'];
    if (identifier.provenance === 'participant_identifiers') parts.push('stored identifier');
    else if (identifier.provenance === 'participants') parts.push('archived address');
    else if (identifier.provenance) parts.push(identifier.provenance.replaceAll('_', ' '));
    return parts.join(' · ');
  }

  function memberFor(participantID: number) {
    return detail && isPersonDetail(detail)
      ? detail.cluster?.members?.find((member) => member.participant_id === participantID) : undefined;
  }

  function edgesFor(participantID: number) {
    return detail && isPersonDetail(detail)
      ? (detail.cluster?.edges ?? []).filter((edge) => edge.participant_a === participantID || edge.participant_b === participantID)
      : [];
  }

  async function copyIdentifier(value: string): Promise<void> {
    const copied = await copyToClipboard(value);
    onAnnounce?.(copied ? 'Copied' : "Couldn't copy.");
  }

  // Reset a pending confirmation when the open person changes.
  let lastPersonID: number | null = null;
  $effect(() => {
    // Reloads briefly clear detail; keep the current person's UI state.
    if (!detail) return;
    const currentID = isPersonDetail(detail) ? detail.id : null;
    if (currentID === lastPersonID) return;
    lastPersonID = currentID;
    confirmingParticipantID = null;
    unlinkError = null;
    expanded = {};
  });

  function startUnlink(participantID: number): void {
    confirmingParticipantID = participantID;
    unlinkError = null;
  }

  function cancelUnlink(): void {
    confirmingParticipantID = null;
    unlinkError = null;
  }

  // Detaching one identity means removing every link edge that touches it,
  // not just one. A cluster built from hand-linked pairs can be a chain
  // rather than a star (a-b, b-c, c-d), so a member in the middle can be a
  // cut vertex joined to the rest through more than one edge; leaving any
  // incident edge in place would keep it joined via that edge even though
  // the user asked to detach it. Edges are removed sequentially and each
  // call is independently idempotent, so a retry after a partial failure
  // (network error mid-sequence) is always safe — already-removed edges
  // 200 as no-ops.
  async function confirmUnlink(participantID: number): Promise<void> {
    if (!detail || !isPersonDetail(detail) || !detail.cluster || unlinking) return;
    const id = detail.id;
    const incident = (detail.cluster.edges ?? []).filter(
      (edge) => edge.participant_a === participantID || edge.participant_b === participantID
    );
    if (incident.length === 0) {
      confirmingParticipantID = null;
      return;
    }
    unlinking = true;
    unlinkError = null;
    try {
      // The edge set was captured above, and the whole sequence runs to
      // completion even if the user navigates away mid-loop: stopping after
      // the current edge would persist a half-split cluster (some aliases
      // detached, others still merged) with no error anywhere. Navigating
      // away only makes the outcomes stale for THIS component's state
      // (which the $effect above already reset for whoever is open now), so
      // staleness suppresses the UI writes, never the mutations.
      for (const edge of incident) {
        const outcome = await onUnlinkParticipants(edge.participant_a, edge.participant_b);
        const stale = currentPersonID() !== id;
        if (!outcome.ok) {
          // A genuine failure still ends the sequence — every call is
          // idempotent, so re-confirming retries the remaining edges safely.
          if (!stale) unlinkError = outcome.message;
          return;
        }
      }
      if (currentPersonID() === id) confirmingParticipantID = null;
    } finally {
      unlinking = false;
    }
  }
</script>

{#if detail && isPersonDetail(detail) && !empty}
<DetailSection title="Linked addresses">
  <div class="addresses" role="group" aria-label="Known addresses">
      {#key detail.id}
      <div class="identities">
        <div class="identifiers" role="group" aria-label="Linked identities">
        {#each identifiers as identifier (`${identifier.participant_id}:${identifier.type}:${identifier.value}`)}
          {@const isOtherMember = !!detail.cluster && identifier.participant_id !== detail.id}
          {@const opaque = identifier.type !== 'email' && identifier.type !== 'phone'}
          {@const edges = isOtherMember ? edgesFor(identifier.participant_id) : []}
          {@const member = memberFor(identifier.participant_id)}
          {@const text = identityChipText(identifier, member, edges)}
          {@const memberName = identifier.participant_display_name || member?.display_name}
          {@const chipName = opaque
            ? `${text.title} identifier for ${memberName ? `${memberName} (profile ${identifier.participant_id})` : `profile ${identifier.participant_id}`}`
            : identifier.display_value?.trim() || identifier.value}
          {@const identityKey = JSON.stringify([identifier.participant_id, identifier.type, identifier.value])}
          {@const distinct = !opaque && text.title !== identifier.value}
          {@const scopeDetail = distinct ? text.detail.slice(identifier.value.length).replace(/^ · /, '') : text.detail}
          {@const relation = isOtherMember ? (edges.some((edge) => edge.link_origin) ? '' : 'linked') : 'this profile'}
          {@const label = identifier.service_label || (identifier.type === 'email' ? 'Email' : identifier.type === 'phone' ? 'Phone' : 'Address')}
          <DetailRow label={label === text.title ? undefined : label}>
            <div class="identity" role="group" aria-label={`Identity ${chipName}`}>
              {#if !opaque && !distinct}<div class="visible-address"><CopyValue value={identifier.value} label={label} ariaLabel={`Copy ${identifier.value}`} wrap /></div>{/if}
              <Disclosure variant="plain" open={!!expanded[identityKey]} ontoggle={(open) => { expanded[identityKey] = open; }}>
                {#snippet summary()}{!opaque && !distinct ? 'Details' : text.title}{/snippet}
                {#if distinct && expanded[identityKey]}<div class="revealed"><CopyValue value={identifier.value} label={label} ariaLabel={`Copy ${identifier.value}`} wrap /></div>{/if}
                <p>{[text.subtitle, relation, scopeDetail, identifierTooltip(identifier)].filter(Boolean).join(' · ')}</p>
              </Disclosure>
            </div>
            {#snippet actions()}
              {#if opaque || (distinct && !expanded[identityKey])}<Button label="Copy" ariaLabel={`Copy ${opaque ? chipName : identifier.value}`} size="sm" onclick={() => void copyIdentifier(identifier.value)} />{/if}
              {#if isOtherMember && confirmingParticipantID !== identifier.participant_id}<Button label="Unlink" ariaLabel={`Unlink ${chipName}`} size="sm" onclick={() => startUnlink(identifier.participant_id)} />{/if}
            {/snippet}
            {#if isOtherMember && confirmingParticipantID === identifier.participant_id}
              <span class="chip-confirm" role="group" aria-label={`Confirm unlinking ${chipName}`}>
                <span>Unlink this address?{sharedAfterUnlink}</span>
                <Button label="Unlink" tone="danger" surface="solid" size="sm" disabled={unlinking} onclick={() => void confirmUnlink(identifier.participant_id)} />
                <Button label="Cancel" size="sm" disabled={unlinking} onclick={cancelUnlink} />
              </span>
            {/if}
          </DetailRow>
        {/each}
        {#each unrepresentedMembers as memberID (memberID)}
          {@const member = memberFor(memberID)}
          {@const text = identityChipText(undefined, member, edgesFor(memberID))}
          {@const chipName = `profile ${member?.display_name ? `${text.title} (${memberID})` : member?.email || member?.phone || memberID}`}
          <DetailRow label="Person"><span aria-label={`Linked ${chipName}`}>{text.title}<small>{text.subtitle}</small></span>
            {#if confirmingParticipantID === memberID}
              <span class="chip-confirm" role="group" aria-label={`Confirm unlinking ${chipName}`}>
                <span>Not the same person?{sharedAfterUnlink}</span>
                <Button
                  label="Unlink"
                  tone="danger"
                  surface="solid"
                  size="sm"
                  disabled={unlinking}
                  onclick={() => void confirmUnlink(memberID)}
                />
                <Button label="Cancel" surface="soft" size="sm" disabled={unlinking} onclick={cancelUnlink} />
              </span>
            {:else}
              <IconButton
                class="chip-unlink"
                size="sm"
                tone="danger"
                ariaLabel={`Unlink ${chipName}`}
                onclick={() => startUnlink(memberID)}
              >
                <XIcon size="12" aria-hidden="true" />
              </IconButton>
            {/if}
          </DetailRow>
        {/each}
        </div>
        {#if unlinkError}
          <p class="unlink-error" role="alert">{unlinkError}</p>
        {/if}
      </div>
      {/key}
  </div>
</DetailSection>
{/if}

<style>
  .addresses { display: grid; gap: var(--field-gap); }
  p { margin: 0; }
  .identities, .identifiers, .identity { min-width: 0; }
  .identifiers { display: grid; }
  .visible-address { max-width: calc(100% - 14px - var(--space-3) + var(--space-2) + 1px); margin-left: calc(14px + var(--space-3) - var(--space-2) - 1px); }
  .revealed { max-width: calc(100% + var(--space-2) + 1px); margin-left: calc(-1 * (var(--space-2) + 1px)); }
  /* The row's own bottom padding ends an open disclosure; its content adds none. */
  .identity :global(.kit-disclosure--plain > .kit-disclosure__content) { padding-bottom: 0; }
  /* A visible address's chip is the row's first line: 20 of text, 2 of padding and 1 of border on each side. Center the actions on it. */
  .identifiers :global(.detail-row:has(> .value > .identity > .visible-address) > .actions) { margin-top: calc((var(--type-body-line) + 6px - var(--control-h)) / 2); }
  .chip-confirm { display: flex; flex-wrap: wrap; align-items: center; gap: var(--control-gap); margin-top: var(--space-box); }
  .unlink-error { color: var(--text-danger); }
  /* On a phone the label goes above, so a long address gets the label column's width. */
  @media (max-width: 640px) {
    .identifiers :global(.detail-row:has(> .label)) { flex-wrap: wrap; }
    /* The chevron icon draws its glyph 4 inside its box; start the label at the glyph. */
    .identifiers :global(.detail-row > .label) { width: 100%; padding-left: var(--space-2); }
  }
  .addresses :global(.kit-disclosure p), small { color: var(--text-muted); font-size: var(--font-size-sm); overflow-wrap: anywhere; }
</style>
