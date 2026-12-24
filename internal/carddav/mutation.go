package carddav

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vcard"
	"go.kenn.io/msgvault/internal/vcardmap"
)

type Mutation struct {
	// autoPublishBookID pins new automatic publications to the book just pulled.
	autoPublishBookID int64
	explicitPublish   bool
	PersonID          int64
	Desired           bool
	// A nonzero ExpectedAddressBookID must match the write target and any
	// existing publication. For an unpublished person, record an exclusion
	// from automatic publication.
	ExpectedAddressBookID int64
}

func (s *Service) PublishPerson(ctx context.Context, personID int64) error {
	return s.mutate(ctx, Mutation{PersonID: personID, Desired: true, explicitPublish: true})
}

func (s *Service) UnpublishPerson(ctx context.Context, personID int64) error {
	return s.UnpublishPersonFromBook(ctx, personID, 0)
}

// UnpublishPersonFromBook unpublishes only from expectedBookID when it is
// nonzero; zero keeps UnpublishPerson's behavior.
func (s *Service) UnpublishPersonFromBook(ctx context.Context, personID, expectedBookID int64) error {
	return s.mutate(ctx, Mutation{PersonID: personID, Desired: false, ExpectedAddressBookID: expectedBookID})
}

// ReconcilePublications runs in person-ID order. A person's failure does not
// prevent later people from being considered; an account-wide retry gate stops
// the sweep immediately.
func (s *Service) ReconcilePublications(ctx context.Context) error {
	if err := s.recoverPendingConflictMutations(ctx); err != nil {
		return err
	}
	return s.reconcilePublications(ctx, nil, false, nil)
}

// recoverPendingPublications resolves only ambiguous in-flight mutations.
// Sync calls it before pull so a successful remote write whose response was
// lost is not mistaken for a new remote edit. Settled desired publications
// remain in the normal post-pull reconciliation phase.
func (s *Service) recoverPendingPublications(ctx context.Context) (map[int64]bool, error) {
	recovered := make(map[int64]bool)
	if err := s.recoverPendingConflictMutations(ctx); err != nil {
		return recovered, err
	}
	return recovered, s.reconcilePublications(ctx, recovered, true, nil)
}

func (s *Service) reconcilePublications(ctx context.Context, recovered map[int64]bool, pendingOnly bool, result *SyncResult) error {
	ids, err := s.scopedPublicationIDs(ctx, pendingOnly)
	if err != nil {
		return err
	}
	var failures []error
	for _, personID := range ids {
		if recovered[personID] {
			continue
		}
		operation, err := s.reconcilePersonPublication(ctx, personID, pendingOnly)
		if isGlobalSyncFailure(ctx, err) {
			return err
		}
		if publicationNeedsReview(err) || (pendingOnly && errors.Is(err, ErrGroupCard)) ||
			(result != nil && publicationMappingBlocked(err)) {
			if result != nil {
				result.PublicationHeld++
			}
			continue
		}
		if pendingOnly && operation != "" {
			recovered[personID] = true
		}
		if err != nil {
			// Only a rejected create has no existing mapping that pull could advance.
			if pendingOnly {
				if _, rejected := errors.AsType[*StatusError](err); !rejected || operation != store.CardDAVMutationCreate {
					return err
				}
			}
			failures = append(failures, s.publicationFailure(ctx, personID, err))
		}
	}
	return errors.Join(failures...)
}

func (s *Service) publishByPolicy(ctx context.Context, book store.CardDAVAddressBook, result *SyncResult) error {
	ids, held, err := s.store.ListCardDAVAutoPublishPersonIDsContext(ctx, book.AccountID)
	if err != nil {
		return err
	}
	result.PublicationHeld += held
	if len(ids) == 0 {
		return nil
	}
	// Each successful pull advances this revision. Rotate so a slow or
	// review-blocked prefix cannot consume every short sync window.
	start := int(book.SyncRevision % int64(len(ids)))
	deadline, limited := ctx.Deadline()
	if limited {
		deadline = deadline.Add(-min(time.Minute, time.Until(deadline)/5))
	}
	var failures []error
	for i := range ids {
		if limited && !time.Now().Before(deadline) {
			return errors.Join(append(failures, errPublicationIncomplete)...)
		}
		id := ids[(start+i)%len(ids)]
		err := s.mutate(ctx, Mutation{PersonID: id, Desired: true, autoPublishBookID: book.ID})
		switch {
		case err == nil:
			continue
		case isGlobalSyncFailure(ctx, err):
			return err
		case publicationNeedsReview(err), publicationMappingBlocked(err):
			result.PublicationHeld++
		case errors.Is(err, store.ErrCardDAVNoWriteTarget), errors.Is(err, store.ErrPersonNotFound),
			errors.Is(err, store.ErrCardDAVPublicationChanged), errors.Is(err, store.ErrCardDAVPublicationPending):
			continue
		default:
			failures = append(failures, s.publicationFailure(ctx, id, err))
		}
	}
	return errors.Join(failures...)
}

type publicationError struct {
	person string
	cause  error
}

func (e *publicationError) Error() string {
	return fmt.Sprintf("CardDAV publication failed for %s.", e.person)
}

func (e *publicationError) Unwrap() error { return e.cause }

func (s *Service) publicationFailure(ctx context.Context, id int64, err error) error {
	label := fmt.Sprintf("person %d", id)
	if person, lookupErr := s.store.GetPersonContext(ctx, id); lookupErr == nil && person.DisplayName != nil {
		label = fmt.Sprintf("%q (person %d)", *person.DisplayName, id)
	}
	return &publicationError{person: label, cause: err}
}

func publicationNeedsReview(err error) bool {
	return errors.Is(err, ErrCardDAVConflictPending) || errors.Is(err, store.ErrCardDAVInferenceReviewRequired) ||
		errors.Is(err, store.ErrCardDAVPublicationHeld)
}

func publicationMappingBlocked(err error) bool {
	return errors.Is(err, ErrGroupCard) || errors.Is(err, store.ErrCardDAVResourceAmbiguous)
}

func (s *Service) reconcilePersonPublication(ctx context.Context, personID int64, pendingOnly bool) (store.CardDAVMutationOperation, error) {
	release, err := s.store.AcquireCardDAVPersonOperation(ctx, personID)
	if err != nil {
		return "", err
	}
	defer release()
	publication, err := s.store.GetCardDAVPublicationContext(ctx, personID)
	if errors.Is(err, store.ErrCardDAVPublicationNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if pendingOnly && publication.PendingOperation == "" {
		return "", nil
	}
	return publication.PendingOperation, s.mutateUnlocked(ctx, Mutation{PersonID: personID, Desired: publication.Desired})
}

func (s *Service) mutate(ctx context.Context, mutation Mutation) error {
	if s == nil || s.store == nil {
		return errors.New("CardDAV service is not configured")
	}
	release, err := s.store.AcquireCardDAVPersonOperation(ctx, mutation.PersonID)
	if err != nil {
		return err
	}
	defer release()
	return s.mutateUnlocked(ctx, mutation)
}

func (s *Service) mutateUnlocked(ctx context.Context, mutation Mutation) error {
	if s == nil || s.store == nil || s.remote == nil || mutation.PersonID <= 0 {
		return errors.New("CardDAV service is not configured")
	}
	operationCtx, cancel := context.WithTimeout(ctx, s.operationTimeout())
	defer cancel()
	if mutation.autoPublishBookID != 0 {
		if err := s.checkRetry(operationCtx); err != nil {
			return err
		}
		return s.publishCurrentUnlocked(operationCtx, mutation, "")
	}
	existing, publicationErr := s.store.GetCardDAVPublicationContext(operationCtx, mutation.PersonID)
	if publicationErr == nil && existing.AddressBookID > 0 {
		if err := s.requireOwnBook(operationCtx, existing.AddressBookID); err != nil {
			return err
		}
	}
	if err := s.checkRetry(operationCtx); err != nil {
		return err
	}
	if expected := mutation.ExpectedAddressBookID; expected != 0 &&
		(mutation.Desired || !errors.Is(publicationErr, store.ErrCardDAVPublicationNotFound)) &&
		(publicationErr != nil || existing.AddressBookID != expected) {
		if publicationErr != nil && !errors.Is(publicationErr, store.ErrCardDAVPublicationNotFound) {
			return publicationErr
		}
		return store.ErrCardDAVPublicationChanged
	}
	if publicationErr == nil && existing.PendingOperation != "" {
		if conflict, conflictErr := s.store.GetUnresolvedCardDAVConflictForMappingContext(
			operationCtx, existing.AddressBookID, existing.Href,
		); conflictErr == nil {
			return &ConflictError{ID: conflict.ID}
		} else if !errors.Is(conflictErr, store.ErrCardDAVConflictNotFound) {
			return conflictErr
		}
		if existing.Desired != mutation.Desired {
			if !mutation.Desired && existing.PendingOperation == store.CardDAVMutationCreate {
				return s.cancelPendingCreateUnlocked(operationCtx, existing, mutation.ExpectedAddressBookID)
			}
			return store.ErrCardDAVPublicationPending
		}
		existing.RecoveryOnly, existing.ExpectedAddressBookID = true, mutation.ExpectedAddressBookID
		return s.executeMutation(operationCtx, existing)
	} else if publicationErr != nil && !errors.Is(publicationErr, store.ErrCardDAVPublicationNotFound) {
		return publicationErr
	}
	if !mutation.Desired && errors.Is(publicationErr, store.ErrCardDAVPublicationNotFound) {
		// A person queued for automatic publication may have no intent yet.
		// Leave any imported source card intact.
		books, err := s.scopedBooks(operationCtx)
		if err != nil {
			return err
		}
		if book, ok := writeTarget(books); ok {
			if mutation.ExpectedAddressBookID != 0 && book.ID != mutation.ExpectedAddressBookID {
				return store.ErrCardDAVPublicationChanged
			}
			return s.store.OptOutUnpublishedCardDAVPersonContext(operationCtx, book.ID, mutation.PersonID)
		}
		if mutation.ExpectedAddressBookID != 0 {
			return store.ErrCardDAVPublicationChanged
		}
		_, err = s.store.GetPersonContext(operationCtx, mutation.PersonID)
		return err
	}

	if mutation.Desired {
		return s.publishCurrentUnlocked(operationCtx, mutation, "")
	}

	account, err := s.scopedAccount(operationCtx)
	if err != nil {
		return err
	}
	if account == nil {
		return store.ErrCardDAVNoWriteTarget
	}
	books, err := s.scopedBooks(operationCtx)
	if err != nil {
		return err
	}
	book, ok := writeTarget(books)
	if !ok {
		return store.ErrCardDAVNoWriteTarget
	}
	person, err := s.store.GetPersonContext(operationCtx, mutation.PersonID)
	if err != nil {
		return err
	}
	resource, err := s.store.GetCardDAVResourceForPersonContext(operationCtx, book.ID, mutation.PersonID)
	if err != nil && !errors.Is(err, store.ErrCardDAVResourceNotFound) {
		return err
	}
	if errors.Is(err, store.ErrCardDAVResourceNotFound) {
		resource = nil
	}
	if resource != nil {
		if conflict, conflictErr := s.store.GetUnresolvedCardDAVConflictForMappingContext(
			operationCtx, resource.AddressBookID, resource.Href,
		); conflictErr == nil {
			return &ConflictError{ID: conflict.ID}
		} else if !errors.Is(conflictErr, store.ErrCardDAVConflictNotFound) {
			return conflictErr
		}
	}
	href, err := s.publicationHref(book.CanonicalURL, person.VCardUID)
	if err != nil {
		return err
	}
	if resource != nil {
		href = resource.Href
	}
	plan := store.CardDAVPublicationPlan{
		PersonID: mutation.PersonID, Desired: mutation.Desired,
		AddressBookID: book.ID, Href: href, ExpectedAddressBookID: mutation.ExpectedAddressBookID,
	}

	prepared, err := s.store.PrepareCardDAVPublicationContext(operationCtx, plan)
	if err != nil {
		return err
	}
	if prepared.Noop {
		return nil
	}
	prepared.ExpectedAddressBookID = mutation.ExpectedAddressBookID
	return s.executeMutation(operationCtx, prepared)
}

func writeTarget(books []store.CardDAVAddressBook) (store.CardDAVAddressBook, bool) {
	for _, book := range books {
		if book.IsWriteTarget && book.IsSubscribed {
			return book, true
		}
	}
	return store.CardDAVAddressBook{}, false
}

func (s *Service) renderPublicationCard(
	ctx context.Context, person store.Person, book store.CardDAVAddressBook,
	resource *store.CardDAVResource,
) ([]byte, string, error) {
	envelope, hash, err := s.renderPublicationEnvelope(ctx, person, book, resource)
	if err != nil {
		return nil, "", err
	}
	return envelope.StoredBody, hash, nil
}

// renderPublicationEnvelope returns the local card with its ownership
// metadata and the person fingerprint it was rendered from.
func (s *Service) renderPublicationEnvelope(
	ctx context.Context, person store.Person, book store.CardDAVAddressBook,
	resource *store.CardDAVResource,
) (vcard.ResourceEnvelope, string, error) {
	snapshot, err := s.store.LoadPersonVCardSnapshotContext(ctx, person.ID)
	if err != nil {
		return vcard.ResourceEnvelope{}, "", err
	}
	source := &store.CardDAVPublicationReviewSource{Person: snapshot.Profile.Person, Snapshot: snapshot, Book: book, Resource: resource}
	if resource != nil {
		source.Envelope, err = s.store.GetVCardResourceEnvelopeContext(ctx, fmt.Sprintf("carddav:%d", book.ID), resource.Href)
		if err != nil {
			return vcard.ResourceEnvelope{}, "", err
		}
		source.Publication, err = s.store.GetCardDAVPublicationContext(ctx, person.ID)
		if err != nil && !errors.Is(err, store.ErrCardDAVPublicationNotFound) {
			return vcard.ResourceEnvelope{}, "", err
		}
		source.HasImportedNameHistory, err = s.store.HasCardDAVImportedNameHistoryContext(ctx, book.ID, person.ID, resource.Href)
		if err != nil {
			return vcard.ResourceEnvelope{}, "", err
		}
	}
	envelope, err := s.preparePublicationEnvelope(source)
	if err != nil {
		return vcard.ResourceEnvelope{}, "", err
	}
	return envelope, snapshot.Fingerprint, nil
}

func (s *Service) preparePublicationEnvelope(source *store.CardDAVPublicationReviewSource) (vcard.ResourceEnvelope, error) {
	person, book, resource, snapshot := source.Person, source.Book, source.Resource, source.Snapshot
	var err error
	var envelope vcard.ResourceEnvelope
	version := publicationVersion(book.SupportedVCardVersions)
	if resource != nil {
		if source.Envelope == nil {
			return vcard.ResourceEnvelope{}, store.ErrVCardResourceNotFound
		}
		envelope = source.Envelope.ResourceEnvelope
		if envelope.RenderMetadata.StoredVersion == vcard.Version30 || envelope.RenderMetadata.StoredVersion == vcard.Version40 {
			version = envelope.RenderMetadata.StoredVersion
		}
		envelope, err = adoptLegacyPublicationFullName(source, envelope)
		if err != nil {
			return vcard.ResourceEnvelope{}, err
		}
	} else {
		href, err := s.publicationHref(book.CanonicalURL, person.VCardUID)
		if err != nil {
			return vcard.ResourceEnvelope{}, err
		}
		// The projector must own FN so scalar renames update it and a typed
		// formatted name can replace it. Rendering supplies a nameless fallback.
		raw := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:" + vcard.EscapeText(person.VCardUID) +
			"\r\nEND:VCARD\r\n")
		envelope, err = vcard.ParseResourceEnvelope(raw)
		if err != nil {
			return vcard.ResourceEnvelope{}, err
		}
		envelope.SourceRef = fmt.Sprintf("carddav:%d", book.ID)
		envelope.SourceResourceUID = href
		envelope.Href = envelope.SourceResourceUID
		envelope.CanonicalPersonUID = person.VCardUID
	}
	prepared, err := vcardmap.ProjectPersonEnvelope(*snapshot, envelope)
	if err != nil {
		return vcard.ResourceEnvelope{}, fmt.Errorf("project person for CardDAV publication: %w", err)
	}

	edits := redundantParticipantContacts(prepared, snapshot.Profile.ContactPoints)
	for _, occurrence := range prepared.PropertyTree {
		if serverOwnedProperties[strings.ToUpper(occurrence.Property.Name)] {
			edits = append(edits, vcard.PropertyEdit{Identity: occurrence.Identity, Delete: true})
		}
	}
	if len(edits) > 0 {
		prepared, err = prepared.MergeProperties(edits)
		if err != nil {
			return vcard.ResourceEnvelope{}, err
		}
	}
	if len(source.InitialContacts) > 0 {
		prepared, err = appendParticipantContacts(prepared, source.InitialContacts)
		if err != nil {
			return vcard.ResourceEnvelope{}, err
		}
	}
	return prepared.PrepareWireRender(version)
}

func publicationVersion(advertised []string) vcard.Version {
	versions := slices.Clone(advertised)
	slices.Sort(versions)
	versions = slices.Compact(versions)
	if len(versions) == 1 && versions[0] == string(vcard.Version40) {
		return vcard.Version40
	}
	return vcard.Version30
}

func stripServerOwnedProperties(body []byte, version vcard.Version) ([]byte, error) {
	envelope, err := vcard.ParseResourceEnvelope(body)
	if err != nil {
		return nil, err
	}
	edits := make([]vcard.PropertyEdit, 0)
	for _, occurrence := range envelope.PropertyTree {
		if serverOwnedProperties[strings.ToUpper(occurrence.Property.Name)] {
			edits = append(edits, vcard.PropertyEdit{Identity: occurrence.Identity, Delete: true})
		}
	}
	if len(edits) > 0 {
		envelope, err = envelope.MergeProperties(edits)
		if err != nil {
			return nil, err
		}
	}
	return envelope.RenderView(version)
}

func (s *Service) executeMutation(ctx context.Context, pending *store.CardDAVPublication) (err error) {
	defer func() {
		// Clear the intent when a stored or fetched card is a group.
		if errors.Is(err, ErrGroupCard) {
			if rollbackErr := s.rollbackDefinitiveMutation(ctx, pending); rollbackErr != nil {
				err = fmt.Errorf("rollback group card publication: %w", rollbackErr)
			}
		}
		if pending.PersonID > 0 && errors.Is(err, ErrMicrosoftContactTooLarge) {
			slog.WarnContext(ctx, "CardDAV contact is over Outlook's 4 MB limit", "person_id", pending.PersonID)
			err = &ContactTooLargeError{PersonID: pending.PersonID, Err: err}
		}
	}()
	if err := s.requireOwnBook(ctx, pending.AddressBookID); err != nil {
		return err
	}
	books, err := s.scopedBooks(ctx)
	if err != nil {
		return err
	}
	book, ok := findCardDAVBook(books, pending.AddressBookID)
	conflictScoped := pending.ResolutionConflictID != 0
	if !ok || !book.IsSubscribed || (!book.IsWriteTarget && !conflictScoped) {
		return store.ErrCardDAVNoWriteTarget
	}
	if pending.RecoveryOnly {
		resolutionConflictID := pending.ResolutionConflictID
		var refreshed *store.CardDAVPublication
		var err error
		if pending.ConflictOwned {
			refreshed, err = s.store.RefreshCardDAVConflictLocalIntentContext(ctx, *pending)
		} else if resolutionConflictID != 0 && pending.PersonID == 0 {
			refreshed, err = s.store.RefreshCardDAVConflictMutationFenceContext(ctx, resolutionConflictID, pending.ExpectedConflictReviewRevision)
		} else {
			refreshed, err = s.store.RefreshCardDAVPublicationFenceContext(ctx, pending.PersonID, pending.ExpectedAddressBookID)
		}
		if err != nil {
			return err
		}
		refreshed.RecoveryOnly = true
		refreshed.ResolutionConflictID = resolutionConflictID
		pending = refreshed
		if pending.PendingOperation == store.CardDAVMutationCreate {
			return s.recoverCreate(ctx, pending)
		}
		remote, tombstone, err := s.fetchCanonical(ctx, pending.Href)
		if err != nil {
			return err
		}
		err = s.commitCardDAVCanonicalMutation(ctx, store.CardDAVCanonicalMutation{
			Publication: *pending, Remote: remote, Tombstone: tombstone,
		})
		if errors.Is(err, store.ErrCardDAVPublicationMismatch) {
			return s.captureCardDAVMutationConflict(ctx, pending, remote, tombstone, true)
		}
		return err
	}
	// Ordinary updates already checked the fenced source before preparation.
	if (conflictScoped && pending.PendingOperation == store.CardDAVMutationUpdate) || pending.PendingOperation == store.CardDAVMutationDelete {
		resource, err := s.store.GetCardDAVResourceContext(ctx, pending.AddressBookID, pending.Href)
		if err != nil && !errors.Is(err, store.ErrCardDAVResourceNotFound) {
			return err
		}
		if err == nil && len(resource.RemoteBody) > 0 {
			_, parseErr := parseRemotePersonCard(resource.RemoteBody)
			if errors.Is(parseErr, ErrGroupCard) {
				return ErrGroupCard
			}
		}
	}

	var write func(context.Context) error
	switch pending.PendingOperation {
	case store.CardDAVMutationCreate, store.CardDAVMutationUpdate:
		create := pending.PendingOperation == store.CardDAVMutationCreate
		write = func(ctx context.Context) error {
			return s.remote.Put(ctx, pending.Href, pending.OutgoingBody, pending.RemoteETag, create)
		}
	case store.CardDAVMutationDelete:
		write = func(ctx context.Context) error { return s.remote.Delete(ctx, pending.Href, pending.RemoteETag) }
	default:
		return store.ErrCardDAVInvalidPlan
	}
	err = s.gate(ctx, write)
	if err != nil {
		if status := retryStatus(err); status != nil || notSent(err) {
			// The rollback runs even when the caller's context is gone, or the
			// next run would take the unsent write for an ambiguous one.
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			if pending.ConflictOwned {
				return errors.Join(err, s.store.RollbackCardDAVConflictLocalIntentContext(ctx, *pending))
			}
			if pending.PersonID == 0 && pending.ResolutionConflictID != 0 {
				if rollbackErr := s.store.RollbackCardDAVConflictMutationContext(ctx, pending); rollbackErr != nil {
					return errors.Join(err, rollbackErr)
				}
				return err
			}
			// A write that was never sent keeps its intent, so reconcile sends
			// it later, without pausing the connection.
			var gate time.Time
			if status != nil {
				gate = time.Now().Add(status.RetryAfter).UTC()
			}
			if rollbackErr := s.store.RollbackCardDAVPublicationThrottleContext(ctx, pending, gate); rollbackErr != nil {
				return errors.Join(err, rollbackErr)
			}
			return err
		}
		canonicalTombstone := pending.PendingOperation == store.CardDAVMutationDelete &&
			isAbsentStatus(err)
		if canonicalTombstone {
			// The required canonical read below proves the same tombstone.
			return s.commitCanonical(ctx, pending)
		}
		if pending.PendingOperation == store.CardDAVMutationCreate && isStatus(err, http.StatusPreconditionFailed) {
			return s.commitCanonical(ctx, pending)
		}
		if isStatus(err, http.StatusPreconditionFailed) {
			remote, tombstone, fetchErr := s.fetchCanonical(ctx, pending.Href)
			if fetchErr != nil {
				return fetchErr
			}
			if pending.PendingOperation == store.CardDAVMutationDelete && tombstone {
				return s.commitCardDAVCanonicalMutation(ctx, store.CardDAVCanonicalMutation{
					Publication: *pending, Remote: remote, Tombstone: true,
				})
			}
			return s.captureCardDAVMutationConflict(ctx, pending, remote, tombstone, false)
		}
		if isDefinitiveMutationRejection(err) {
			if rollbackErr := s.rollbackDefinitiveMutation(ctx, pending); rollbackErr != nil {
				return errors.Join(err, rollbackErr)
			}
			return err
		}
		// Transport ambiguity and conditional failures retain the exact
		// intent. Mapped recovery never replays this request.
		return err
	}
	return s.commitCanonical(ctx, pending)
}

func (s *Service) recoverCreate(ctx context.Context, pending *store.CardDAVPublication) error {
	remote, tombstone, err := s.fetchCanonical(ctx, pending.Href)
	if err != nil {
		return err
	}
	if !tombstone {
		err := s.commitCardDAVCanonicalMutation(ctx, store.CardDAVCanonicalMutation{
			Publication: *pending, Remote: remote,
		})
		if errors.Is(err, store.ErrCardDAVPublicationMismatch) {
			return s.captureCardDAVCreateConflict(ctx, pending, remote)
		}
		return err
	}
	validateRetry := s.store.ValidateCardDAVPendingCreateRetryContext
	if pending.ConflictOwned {
		validateRetry = s.store.ValidateCardDAVConflictCreateRetryContext
	}
	if err := validateRetry(ctx, *pending); err != nil {
		if pending.ConflictOwned && (errors.Is(err, store.ErrCardDAVReviewStale) || errors.Is(err, store.ErrCardDAVNoWriteTarget)) {
			// Canonical absence settles the ambiguous create. Release its stale
			// or unavailable authorization so the conflict can be resolved again.
			return errors.Join(err, s.store.RollbackCardDAVConflictLocalIntentContext(ctx, *pending))
		}
		return err
	}
	// A canonical 404 makes another conditional create safe. Do not gate this
	// retry durably: a transient PUT failure or process exit would otherwise
	// strand the pending publication forever. Concurrent attempts are still
	// fenced by If-None-Match: * and the publication mutation revision.
	err = s.gate(ctx, func(ctx context.Context) error {
		return s.remote.Put(ctx, pending.Href, pending.OutgoingBody, "", true)
	})
	if err != nil && !isStatus(err, http.StatusPreconditionFailed) {
		if status := retryStatus(err); status != nil {
			gate := time.Now().Add(status.RetryAfter).UTC()
			if pending.ConflictOwned {
				_ = s.store.RollbackCardDAVConflictLocalIntentContext(ctx, *pending)
			} else {
				_ = s.store.RollbackCardDAVPublicationThrottleContext(ctx, pending, gate)
			}
		}
		if isDefinitiveMutationRejection(err) {
			if rollbackErr := s.rollbackDefinitiveMutation(ctx, pending); rollbackErr != nil {
				return errors.Join(err, rollbackErr)
			}
		}
		return err
	}
	return s.commitCanonical(ctx, pending)
}

func (s *Service) rollbackDefinitiveMutation(
	ctx context.Context, pending *store.CardDAVPublication,
) error {
	if pending.ConflictOwned {
		return s.store.RollbackCardDAVConflictLocalIntentContext(ctx, *pending)
	}
	if pending.PersonID == 0 && pending.ResolutionConflictID != 0 {
		return s.store.RollbackCardDAVConflictMutationContext(ctx, pending)
	}
	return s.store.RollbackCardDAVPublicationContext(ctx, pending)
}

func isDefinitiveMutationRejection(err error) bool {
	var status *StatusError
	return errors.As(err, &status) && status.StatusCode >= http.StatusBadRequest &&
		status.StatusCode < http.StatusInternalServerError &&
		status.StatusCode != http.StatusRequestTimeout &&
		status.StatusCode != http.StatusTooManyRequests &&
		status.StatusCode != http.StatusPreconditionFailed
}

func (s *Service) commitCanonical(ctx context.Context, pending *store.CardDAVPublication) error {
	remote, tombstone, err := s.fetchCanonical(ctx, pending.Href)
	if err != nil {
		return err
	}
	err = s.commitCardDAVCanonicalMutation(ctx, store.CardDAVCanonicalMutation{
		Publication: *pending, Remote: remote, Tombstone: tombstone,
	})
	if errors.Is(err, store.ErrCardDAVPublicationMismatch) {
		if pending.PendingOperation == store.CardDAVMutationCreate && !tombstone {
			return s.captureCardDAVCreateConflict(ctx, pending, remote)
		}
		return s.captureCardDAVMutationConflict(ctx, pending, remote, tombstone, true)
	}
	return err
}

func (s *Service) captureCardDAVCreateConflict(
	ctx context.Context, pending *store.CardDAVPublication, remote store.CardDAVRemoteResource,
) error {
	if pending.ConflictOwned {
		return s.captureCardDAVMutationConflict(ctx, pending, remote, false, true)
	}
	if pending.MappingRevision > 0 {
		return s.recordPublicationConflict(ctx, pending, remote, false, true)
	}
	fenced, err := s.store.FenceCardDAVCreateCollisionContext(ctx, *pending, remote)
	if err != nil {
		return err
	}
	return s.recordPublicationConflict(ctx, fenced, remote, false, true)
}

func (s *Service) commitCardDAVCanonicalMutation(
	ctx context.Context, input store.CardDAVCanonicalMutation,
) error {
	if input.Publication.ConflictOwned {
		return s.store.CommitCardDAVConflictLocalIntentContext(ctx, input)
	}
	if input.Publication.ResolutionConflictID != 0 && input.Publication.PersonID == 0 {
		return s.store.CommitCardDAVConflictLocalTombstoneContext(ctx, input)
	}

	return s.store.CommitCardDAVPublicationContext(ctx, input)
}

func (s *Service) captureCardDAVMutationConflict(
	ctx context.Context, pending *store.CardDAVPublication,
	remote store.CardDAVRemoteResource, tombstone, retainOversizeIntent bool,
) error {
	if pending.ConflictOwned {
		if err := s.store.ResetCardDAVConflictLocalIntentContext(ctx, *pending, remote, tombstone); err != nil {
			return err
		}
		return &ConflictError{ID: pending.ResolutionConflictID}
	}
	if pending.ResolutionConflictID == 0 || pending.PersonID != 0 {
		return s.recordPublicationConflict(ctx, pending, remote, tombstone, retainOversizeIntent)
	}
	if tombstone {
		return s.commitCardDAVCanonicalMutation(ctx, store.CardDAVCanonicalMutation{
			Publication: *pending, Remote: remote, Tombstone: true,
		})
	}
	conflict, err := s.store.ResetCardDAVConflictLocalTombstoneContext(
		ctx, pending.ResolutionConflictID, remote)
	if err != nil {
		return err
	}
	return &ConflictError{ID: conflict.ID}
}

func isStatus(err error, code int) bool {
	var status *StatusError
	return errors.As(err, &status) && status.StatusCode == code
}

// notSent reports a write that failed before it was sent: the connection
// needs a new OAuth sign-in, or the Remote said so.
func notSent(err error) bool {
	return errors.Is(err, ErrGoogleAuthorizationRequired) || errors.Is(err, ErrMicrosoftAuthorizationRequired) ||
		errors.Is(err, ErrWriteNotSent)
}

func retryStatus(err error) *StatusError {
	status, ok := errors.AsType[*StatusError](err)
	if !ok || (status.StatusCode != http.StatusTooManyRequests && status.RetryAfter <= 0) {
		return nil
	}
	return status
}

func isAbsentStatus(err error) bool {
	return isStatus(err, http.StatusNotFound) || isStatus(err, http.StatusGone)
}

func isAbsentStatusCode(code int) bool {
	return code == http.StatusNotFound || code == http.StatusGone
}

func (s *Service) recoverPendingConflictMutations(ctx context.Context) error {
	var failures []error
	conflicts, err := s.scopedConflicts(ctx)
	if err != nil {
		return err
	}
	for _, conflict := range conflicts {
		if len(conflict.LocalMutationIntent) == 0 {
			continue
		}
		err := s.ResolveConflict(ctx, conflict.ID, ResolutionKeepLocal)
		if isGlobalSyncFailure(ctx, err) {
			return err
		}
		if publicationNeedsReview(err) || errors.Is(err, ErrGroupCard) {
			continue
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("recover CardDAV conflict %d: %w", conflict.ID, err))
		}
	}
	return errors.Join(failures...)
}
