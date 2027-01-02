import {
  approveCardDAVPublication as generatedApproveCardDAVPublication,
  getCardDAVPublication as generatedGetCardDAVPublication,
  previewCardDAVPublication as generatedPreviewCardDAVPublication,
  publishCardDAVPerson as generatedPublishCardDAVPerson,
  unpublishCardDAVPerson as generatedUnpublishCardDAVPerson,
} from '../api/generated/api/api';
import type { APIClient } from '../api/client';
import { CARDDAV_PAUSED_FOR_UPGRADE_MESSAGE, isCardDAVPausedForUpgrade } from './controller.svelte';
import type {
  CardDAVAddressBookIdentityResponse as GeneratedCardDAVAddressBookIdentityResponse,
  CardDAVPublicationResponse as GeneratedCardDAVPublicationResponse,
} from '../api/generated/models';
type GeneratedPublication = GeneratedCardDAVPublicationResponse;
type GeneratedBook = GeneratedCardDAVAddressBookIdentityResponse;
export type CardDAVPublicationAction = 'publish' | 'unpublish' | 'approve';
export type CardDAVPublicationBook = Pick<GeneratedBook, 'id' | 'name'>;
export type CardDAVPublication = Pick<GeneratedPublication, 'person_id' | 'state' | 'desired'> &
  Partial<Pick<GeneratedPublication, 'pending_operation' | 'conflict_id'>> & {
    address_book?: CardDAVPublicationBook;
    unsaved_card_details?: string[];
    unsaved_card_details_etag?: string;
  };
export type CardDAVUnpublishConfirmation = {
  details: string[];
  etag?: string;
  addressBookName?: string;
  changed?: boolean;
};
export type CardDAVPublicationOutcome =
  | {
      kind: 'confirmed';
      action: CardDAVPublicationAction;
    }
  | {
      kind: 'reconciled';
      action: CardDAVPublicationAction;
    }
  | {
      kind: 'unknown';
      action: CardDAVPublicationAction;
    }
  | {
      kind: 'error';
      action: CardDAVPublicationAction;
    }
  | {
      kind: 'review';
    }
  | {
      kind: 'confirm_unpublish';
    }
  | {
      kind: 'ignored';
    };
/** The contact card approval would publish, and the token that approves it. */
export type CardDAVPublicationReview = {
  vcard: string;
  token: string;
  /** The name of the address book approval publishes to. */
  addressBookName: string;
  /** The card changed after an earlier preview of it. */
  changed: boolean;
};
type Snapshot =
  | {
      ok: true;
      value: CardDAVPublication;
    }
  | {
      ok: false;
      unavailable: boolean;
    };
export class CardDAVPublicationController {
  personID = $state<number>();
  publication = $state<CardDAVPublication>();
  loading = $state(false);
  pendingAction = $state<CardDAVPublicationAction | 'review'>();
  review = $state<CardDAVPublicationReview>();
  unpublishConfirm = $state<CardDAVUnpublishConfirmation>();
  error = $state<string | null>(null);
  unavailable = $state(false);
  stateUnknown = $state(false);
  announcement = $state<string | null>(null);
  private readonly client: APIClient;
  private disposed = false;
  private generation = 0;
  private readGeneration = 0;
  private mutationGeneration = 0;
  /** The mutation whose card preview failed, and whether that card had changed; a newer mutation or person makes it stale. */
  private failedPreview?: { mutation: number; changed: boolean };
  private readAbort?: AbortController;
  private mutationAbort?: AbortController;
  constructor(client: APIClient) {
    this.client = client;
  }
  async setPerson(personID: number): Promise<void> {
    if (this.disposed || !Number.isSafeInteger(personID) || personID <= 0) return;
    this.generation += 1;
    this.readGeneration += 1;
    this.mutationGeneration += 1;
    this.readAbort?.abort();
    this.mutationAbort?.abort();
    this.readAbort = undefined;
    this.mutationAbort = undefined;
    this.personID = personID;
    this.publication = undefined;
    this.loading = true;
    this.pendingAction = undefined;
    this.error = null;
    this.unavailable = false;
    this.stateUnknown = false;
    this.announcement = null;
    this.review = undefined;
    this.unpublishConfirm = undefined;
    await this.load();
  }
  async load(): Promise<void> {
    if (this.personID === undefined || this.disposed) return;
    await this.readState(this.personID);
  }
  async retryState(): Promise<CardDAVPublicationOutcome | undefined> {
    if (this.failedPreview?.mutation === this.mutationGeneration) return await this.mutate('publish', this.failedPreview.changed);
    if (this.personID !== undefined && !this.disposed && !this.loading) await this.readState(this.personID);
  }
  async publish(): Promise<CardDAVPublicationOutcome> {
    return await this.mutate('publish');
  }
  async unpublish(): Promise<CardDAVPublicationOutcome> {
    if (!this.isActionAllowed('unpublish')) return { kind: 'ignored' };
    const details = this.publication?.unsaved_card_details;
    if (details && details.length > 0) {
      this.error = null;
      this.announcement = null;
      this.unpublishConfirm = {
        details: [...details],
        etag: this.publication?.unsaved_card_details_etag,
        addressBookName: this.publication?.address_book?.name,
      };
      return { kind: 'confirm_unpublish' };
    }
    return await this.mutate('unpublish');
  }
  async confirmUnpublish(): Promise<CardDAVPublicationOutcome> {
    const etag = this.unpublishConfirm?.etag ?? this.publication?.unsaved_card_details_etag;
    return await this.mutate('unpublish', undefined, true, etag);
  }
  cancelUnpublishConfirm(): void {
    if (this.pendingAction === undefined) this.unpublishConfirm = undefined;
  }
  async approve(): Promise<CardDAVPublicationOutcome> {
    return await this.mutate('approve');
  }
  cancelReview(): void {
    if (this.pendingAction === undefined) this.review = undefined;
  }
  canPublish(): boolean {
    return this.isActionAllowed('publish');
  }
  canUnpublish(): boolean {
    return this.isActionAllowed('unpublish');
  }
  destroy(): void {
    if (this.disposed) return;
    this.disposed = true;
    this.generation += 1;
    this.readGeneration += 1;
    this.mutationGeneration += 1;
    this.readAbort?.abort();
    this.mutationAbort?.abort();
    this.readAbort = undefined;
    this.mutationAbort = undefined;
  }
  private async mutate(
    action: CardDAVPublicationAction,
    retryChanged?: boolean,
    discardUnsavedDetails = false,
    expectedCardETag?: string,
  ): Promise<CardDAVPublicationOutcome> {
    const personID = this.personID;
    if (personID === undefined || !this.isActionAllowed(action)) return { kind: 'ignored' };
    const context = this.generation;
    const mutation = ++this.mutationGeneration;
    const controller = new AbortController();
    this.mutationAbort?.abort();
    this.mutationAbort = controller;
    this.pendingAction = action;
    this.error = null;
    this.announcement = null;
    try {
      if (retryChanged !== undefined) return await this.loadReview(personID, action, retryChanged, controller.signal, context, mutation);
      const result =
        action === 'approve'
          ? await generatedApproveCardDAVPublication(
              { personId: personID },
              { approval_token: this.review!.token },
              {
                ...this.client,
                signal: controller.signal,
              },
            )
          : action === 'publish'
          ? await generatedPublishCardDAVPerson(
              { personId: personID },
              {
                ...this.client,
                signal: controller.signal,
              },
            )
          : await generatedUnpublishCardDAVPerson(
              { personId: personID },
              discardUnsavedDetails
                ? {
                    discard_unsaved_details: true,
                    ...(expectedCardETag ? { expected_card_etag: expectedCardETag } : {}),
                  }
                : undefined,
              {
                ...this.client,
                signal: controller.signal,
              },
            );
      if (!this.currentMutation(context, mutation, personID, controller.signal)) return { kind: 'ignored' };
      if (action === 'approve' && result.response.status === 409 && result.error?.error === 'carddav_review_stale')
        return await this.loadReview(personID, action, true, controller.signal, context, mutation);
      this.review = undefined;
      this.unpublishConfirm = undefined;
      const confirmed = result.data ? safePublication(result.data) : undefined;
      if (confirmed?.person_id === personID) {
        this.applyConfirmed(confirmed, action);
        return { kind: 'confirmed', action };
      }
      if (isCardDAVPausedForUpgrade(result.response.status, result.error?.error)) {
        this.error = CARDDAV_PAUSED_FOR_UPGRADE_MESSAGE;
        return { kind: 'error', action };
      }
      if (result.response.status === 409 && result.error?.error === 'carddav_inference_review_required') {
        return await this.loadReview(personID, action, false, controller.signal, context, mutation);
      }
      if (
        action === 'unpublish' &&
        result.response.status === 409 &&
        result.error?.error === 'carddav_unsaved_card_details'
      ) {
        const snapshot = await this.fetchState(personID, controller.signal);
        if (!this.currentMutation(context, mutation, personID, controller.signal)) return { kind: 'ignored' };
        if (snapshot.ok && snapshot.value.person_id === personID) {
          this.publication = snapshot.value;
          if (snapshot.value.unsaved_card_details?.length) {
            this.unpublishConfirm = {
              details: [...snapshot.value.unsaved_card_details],
              etag: snapshot.value.unsaved_card_details_etag,
              addressBookName: snapshot.value.address_book?.name,
              changed: discardUnsavedDetails,
            };
            return { kind: 'confirm_unpublish' };
          }
        }
        this.error = result.error.message || 'Unpublishing deletes card details msgvault does not keep in this profile.';
        return { kind: 'error', action };
      }
      if (result.error?.message && (result.response.status === 413 ||
        result.error.error === 'carddav_resource_ambiguous')) {
        this.error = result.error.message;
        return { kind: 'error', action };
      }
      if (result.response.status === 400 || result.response.status === 404) {
        this.error =
          action === 'unpublish'
            ? 'Unable to remove this person from CardDAV.'
            : 'Unable to publish this person to CardDAV.';
        return { kind: 'error', action };
      }
      return await this.reconcileMutation(personID, action, context, mutation);
    } catch {
      if (!this.currentMutation(context, mutation, personID, controller.signal)) return { kind: 'ignored' };
      this.review = undefined;
      this.unpublishConfirm = undefined;
      return await this.reconcileMutation(personID, action, context, mutation);
    } finally {
      if (this.currentMutation(context, mutation, personID)) {
        if (this.mutationAbort === controller) this.mutationAbort = undefined;
        this.pendingAction = undefined;
      }
    }
  }
  /** Loads the card a publish needs approved; a card that can't be previewed shows the server's reason. */
  private async loadReview(
    personID: number,
    action: CardDAVPublicationAction,
    changed: boolean,
    signal: AbortSignal,
    context: number,
    mutation: number,
  ): Promise<CardDAVPublicationOutcome> {
    this.pendingAction = 'review';
    try {
      const result = await generatedPreviewCardDAVPublication({ personId: personID }, { ...this.client, signal });
      if (!this.currentMutation(context, mutation, personID, signal)) return { kind: 'ignored' };
      const preview = result.data;
      if (preview?.kind === 'conflict') {
        this.review = undefined;
        return await this.reconcileMutation(personID, action, context, mutation);
      }
      if (
        preview?.person_id === personID && (preview.kind === 'current' || preview.kind === 'pending') &&
        typeof preview.vcard === 'string' &&
        preview.approval_token &&
        preview.address_book
      ) {
        this.review = {
          vcard: preview.vcard,
          token: preview.approval_token,
          addressBookName: preview.address_book.name,
          changed,
        };
        if (changed) this.announcement = 'The contact card changed. Check it again before publishing.';
        return { kind: 'review' };
      }
      this.error = result.error?.message || 'Unable to load the contact card for review.';
    } catch {
      if (!this.currentMutation(context, mutation, personID, signal)) return { kind: 'ignored' };
      this.error = 'Unable to load the contact card for review.';
    }
    this.review = undefined;
    this.failedPreview = { mutation, changed };
    return { kind: 'error', action };
  }
  private async reconcileMutation(
    personID: number,
    action: CardDAVPublicationAction,
    context: number,
    mutation: number,
  ): Promise<CardDAVPublicationOutcome> {
    const reconciled = await this.readState(personID);
    if (!this.currentMutation(context, mutation, personID)) return { kind: 'ignored' };
    if (reconciled) {
      this.error = null;
      this.announcement = 'CardDAV publication state refreshed.';
      return { kind: 'reconciled', action };
    }
    this.stateUnknown = true;
    this.error = 'Current CardDAV publication state is unknown. Retry state before changing publication.';
    return { kind: 'unknown', action };
  }
  private async readState(personID: number): Promise<boolean> {
    if (this.disposed || this.personID !== personID) return false;
    const context = this.generation;
    const request = ++this.readGeneration;
    this.readAbort?.abort();
    const controller = new AbortController();
    this.readAbort = controller;
    this.loading = true;
    this.error = null;
    const snapshot = await this.fetchState(personID, controller.signal);
    if (!this.currentRead(context, request, personID, controller.signal)) return false;
    if (snapshot.ok && snapshot.value.person_id === personID) {
      this.publication = snapshot.value;
      this.unavailable = false;
      this.stateUnknown = false;
    } else if (!snapshot.ok && snapshot.unavailable) {
      this.publication = undefined;
      this.unavailable = true;
      this.stateUnknown = false;
    } else {
      this.publication = undefined;
      this.unavailable = false;
      this.stateUnknown = true;
      this.error = 'Unable to load CardDAV publication state.';
    }
    if (this.readAbort === controller) this.readAbort = undefined;
    this.loading = false;
    return snapshot.ok && snapshot.value.person_id === personID;
  }
  private async fetchState(personID: number, signal: AbortSignal): Promise<Snapshot> {
    try {
      const { data, error } = await generatedGetCardDAVPublication(
        { personId: personID },
        {
          ...this.client,
          signal,
        },
      );
      const value = data ? safePublication(data) : undefined;
      if (value) return { ok: true, value };
      return { ok: false, unavailable: error?.error === 'carddav_unavailable' };
    } catch {
      return { ok: false, unavailable: false };
    }
  }
  private isActionAllowed(action: CardDAVPublicationAction): boolean {
    if (this.disposed || this.loading || this.pendingAction !== undefined || this.stateUnknown) return false;
    const publication = this.publication;
    if (!publication || publication.person_id !== this.personID) return false;
    if (action === 'approve') return this.review !== undefined;
    if (action === 'publish') return publication.state === 'unpublished' && publication.address_book !== undefined;
    return publication.state === 'published';
  }
  private applyConfirmed(publication: CardDAVPublication, action: CardDAVPublicationAction): void {
    this.publication = publication;
    this.unavailable = false;
    this.stateUnknown = false;
    this.error = null;
    const book = publication.address_book?.name;
    if (publication.state === 'pending') {
      this.announcement = 'CardDAV publication change is pending.';
    } else if (publication.state === 'conflict') {
      this.announcement = 'CardDAV publication needs conflict review.';
    } else if (publication.state === 'published') {
      this.announcement = `Published this person to CardDAV${book ? ` in ${book}` : ''}.`;
    } else {
      this.announcement = `Removed this person from CardDAV${book ? ` in ${book}` : ''}.`;
    }
  }
  private current(generation: number, personID: number, signal?: AbortSignal): boolean {
    return !this.disposed && this.generation === generation && this.personID === personID && !signal?.aborted;
  }
  private currentRead(generation: number, request: number, personID: number, signal?: AbortSignal): boolean {
    return this.current(generation, personID, signal) && this.readGeneration === request;
  }
  private currentMutation(generation: number, mutation: number, personID: number, signal?: AbortSignal): boolean {
    return this.current(generation, personID, signal) && this.mutationGeneration === mutation;
  }
}
function safePublication(value: GeneratedPublication): CardDAVPublication | undefined {
  if (!Number.isSafeInteger(value.person_id) || value.person_id <= 0) return undefined;
  const addressBook =
    value.address_book && Number.isSafeInteger(value.address_book.id) && value.address_book.id > 0
      ? { id: value.address_book.id, name: value.address_book.name }
      : undefined;
  const conflictID =
    value.conflict_id !== undefined && Number.isSafeInteger(value.conflict_id) && value.conflict_id > 0
      ? value.conflict_id
      : undefined;
  const unsavedDetails = Array.isArray(value.unsaved_card_details)
    ? value.unsaved_card_details.map((item) => (typeof item === 'string' ? item.trim() : '')).filter((item) => item.length > 0)
    : [];
  const unsavedETag =
    typeof value.unsaved_card_details_etag === 'string' && value.unsaved_card_details_etag.trim().length > 0
      ? value.unsaved_card_details_etag.trim()
      : undefined;
  return {
    person_id: value.person_id,
    state: value.state,
    desired: value.desired,
    ...(addressBook ? { address_book: addressBook } : {}),
    ...(value.pending_operation !== undefined ? { pending_operation: value.pending_operation } : {}),
    ...(conflictID !== undefined ? { conflict_id: conflictID } : {}),
    ...(unsavedDetails.length > 0 ? { unsaved_card_details: unsavedDetails } : {}),
    ...(unsavedETag !== undefined ? { unsaved_card_details_etag: unsavedETag } : {}),
  };
}
