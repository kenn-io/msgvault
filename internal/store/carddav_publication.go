package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/vcard"
)

type CardDAVPublicationPlan struct {
	// AutoPublish only enrolls a still-eligible person in AddressBookID.
	AutoPublish bool
	// Only an explicit publish or review approval revokes an opt-out.
	ExplicitPublish          bool
	SourceFence              *CardDAVReviewArtifactFence
	OutgoingEnvelopeMetadata []byte
	PersonID                 int64
	Desired                  bool
	AddressBookID            int64
	Href                     string
	OutgoingBody             []byte
	OutgoingSemanticHash     string
	LocalHash                string
	// ExpectedAddressBookID, when nonzero, refuses the plan unless both the
	// person's publication and the plan's write-target book are that book.
	ExpectedAddressBookID int64
	// DiscardUnsavedDetails confirms deleting synced card details not kept in
	// the person profile when unpublishing.
	DiscardUnsavedDetails bool
	// ExpectedCardETag pins DiscardUnsavedDetails to the exact card version
	// whose unsaved details the caller confirmed.
	ExpectedCardETag string
}

// CardDAVUnsavedCardDetailsError reports that unpublishing would delete synced
// card details not kept in the person profile, or that the caller's ETag
// confirmation no longer matches the current synced card version.
type CardDAVUnsavedCardDetailsError struct {
	Details  []string
	CardETag string
}

func (e *CardDAVUnsavedCardDetailsError) Error() string {
	if len(e.Details) == 0 {
		return "CardDAV card has details not saved in the person profile"
	}
	return "CardDAV card has details not saved in the person profile: " + strings.Join(e.Details, ", ")
}

// CardDAVPublicationStateSource contains only the safe fields needed to derive
// the public publication state. Mutation evidence remains in the publication
// table and never gets copied into this read model.
type CardDAVPublicationStateSource struct {
	InferenceReviewRequired bool
	PersonID                int64
	HasPublication          bool
	Desired                 bool
	PendingOperation        carddavrecord.MutationOperation
	AddressBookID           int64
	AddressBookName         string
	ConflictID              int64
	ProspectiveBookID       int64
	ProspectiveName         string
	UnsavedCardDetails      []string
	UnsavedCardDetailsETag  string
}

type CardDAVCanonicalMutation struct {
	Publication carddavrecord.Publication
	Remote      carddavrecord.RemoteResource
	Tombstone   bool
}

func (input CardDAVCanonicalMutation) confirmsWrite(current *carddavrecord.Publication) bool {
	remote := input.Remote
	if input.Tombstone || remote.Href != current.Href || len(remote.RemoteBody) == 0 ||
		remote.RemoteETag == "" || remote.SemanticHash == "" {
		return false
	}
	if remote.SemanticHash == current.OutgoingSemanticHash {
		return true
	}
	if len(current.OutgoingEnvelopeMetadata) == 0 {
		return false
	}
	prepared, err := vcard.UnmarshalResourceMetadata(current.OutgoingEnvelopeMetadata)
	return err == nil && prepared.MatchesCardDAVChatRewrite(remote.RemoteBody, current.OutgoingSemanticHash)
}

func (s *Store) PrepareCardDAVPublicationContext(
	ctx context.Context, plan CardDAVPublicationPlan,
) (*carddavrecord.Publication, error) {
	if plan.PersonID <= 0 || plan.AddressBookID <= 0 || strings.TrimSpace(plan.Href) == "" {
		return nil, carddavrecord.ErrInvalidPlan
	}
	if plan.Desired && (len(plan.OutgoingBody) == 0 || plan.OutgoingSemanticHash == "" || plan.LocalHash == "") {
		return nil, carddavrecord.ErrInvalidPlan
	}
	return s.prepareCardDAVPublicationContext(ctx, plan, nil)
}

func (s *Store) prepareCardDAVPublicationContext(ctx context.Context, plan CardDAVPublicationPlan, review *CardDAVReviewedPublicationPlan) (*carddavrecord.Publication, error) {
	var prepared *carddavrecord.Publication
	var options *sql.TxOptions
	if review != nil {
		options = &sql.TxOptions{Isolation: sql.LevelRepeatableRead}
	}
	err := s.withCardDAVWrite(ctx, "prepare CardDAV publication", options, func(tx *loggedTx) error {
		var err error
		prepared, err = s.prepareCardDAVPublicationTx(ctx, tx, plan, review)
		return err
	})
	if review != nil && (s.dialect.IsSerializationFailureError(err) || errors.Is(err, ErrVCardProjectionConflict) || errors.Is(err, carddavrecord.ErrStalePlan) || errors.Is(err, carddavrecord.ErrNoWriteTarget)) {
		return nil, ErrCardDAVReviewStale
	}
	return prepared, err
}

func (s *Store) prepareCardDAVPublicationTx(ctx context.Context, tx *loggedTx, plan CardDAVPublicationPlan, review *CardDAVReviewedPublicationPlan) (*carddavrecord.Publication, error) {
	var prepared *carddavrecord.Publication
	err := func() error {
		account, err := carddavrecord.GetAccountForBook(ctx, tx.Tx, s.Rebind, plan.AddressBookID)
		if err != nil {
			return err
		}
		if account == nil {
			return carddavrecord.ErrNoWriteTarget
		}
		if lock := s.dialect.RowWriterLockSQL("carddav_accounts", "connection_generation"); lock != "" {
			if _, err := tx.ExecContext(ctx, lock, account.ID); err != nil {
				return err
			}
		}
		if gate, err := carddavrecord.GetRetryAfter(ctx, tx, account.ID); err != nil {
			return err
		} else if gate != nil && gate.After(time.Now()) {
			return &carddavrecord.RetryAfterError{AccountID: account.ID, Until: *gate}
		}
		var generation int64
		if err := tx.QueryRowContext(ctx, `SELECT connection_generation FROM carddav_accounts
			WHERE id = ?`+s.dialect.SelectForUpdate(), account.ID).Scan(&generation); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return carddavrecord.ErrNoWriteTarget
			}
			return fmt.Errorf("lock CardDAV publication account: %w", err)
		}
		var bookRevision int64
		var canCreate, canUpdate, canDelete sql.NullBool
		if err := tx.QueryRowContext(ctx, `SELECT sync_revision, can_create, can_update, can_delete
			FROM carddav_address_books
			WHERE id = ? AND is_write_target = TRUE AND is_subscribed = TRUE`+
			s.dialect.SelectForUpdate(), plan.AddressBookID).Scan(
			&bookRevision, &canCreate, &canUpdate, &canDelete,
		); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return carddavrecord.ErrNoWriteTarget
			}
			return fmt.Errorf("lock CardDAV publication book: %w", err)
		}
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}

		if s.cardDAVReviewPersonLockHook != nil {
			s.cardDAVReviewPersonLockHook()
		}
		if err := s.lockPersonVCardProjectionTx(ctx, tx, plan.PersonID, plan.LocalHash); err != nil {
			return err
		}
		// The candidate list and render both predate these book and person locks.
		if plan.AutoPublish {
			eligible, err := carddavrecord.AutoPublishEligible(ctx, tx, plan.AddressBookID, plan.PersonID)
			if err != nil {
				return err
			}
			if !eligible {
				prepared = &carddavrecord.Publication{PersonID: plan.PersonID, Noop: true}
				return nil
			}
		}
		inference, err := s.getCardDAVInferenceExportStateTx(ctx, tx, plan.PersonID)
		if err != nil {
			return err
		}
		// Unpublishing clears desired before confirmation or conflict capture.
		// Its tombstone must use the same handle-free fingerprint throughout.
		var publishBookID int64
		if plan.Desired {
			publishBookID = plan.AddressBookID
		}
		snapshot, err := s.loadPersonVCardSnapshotTx(ctx, tx, plan.PersonID, publishBookID, "")
		if err != nil {
			return err
		}
		if len(plan.OutgoingEnvelopeMetadata) > 0 {
			if _, err := validateCardDAVPublicationMetadata(plan.OutgoingBody, plan.OutgoingEnvelopeMetadata,
				fmt.Sprintf("carddav:%d", plan.AddressBookID), plan.Href, snapshot.Profile.Person.VCardUID); err != nil {
				return err
			}
		}
		if plan.Desired && snapshot.Fingerprint != plan.LocalHash {
			return carddavrecord.ErrStalePlan
		}
		current, err := carddavrecord.GetPublication(ctx, tx, plan.PersonID, s.dialect.SelectForUpdate())
		if err != nil && !errors.Is(err, carddavrecord.ErrPublicationNotFound) {
			return err
		}
		if plan.ExpectedAddressBookID != 0 && (err != nil ||
			current.AddressBookID != plan.ExpectedAddressBookID || plan.AddressBookID != plan.ExpectedAddressBookID) {
			return carddavrecord.ErrPublicationChanged
		}
		if err == nil && current.PendingOperation != "" {
			if review != nil {
				return ErrCardDAVReviewStale
			}
			if current.Desired != plan.Desired {
				return carddavrecord.ErrPublicationPending
			}
			current.RecoveryOnly = true
			prepared = current
			return nil
		}

		resource, err := carddavrecord.FindResourceForPerson(ctx, tx, plan.AddressBookID, plan.PersonID, s.dialect.SelectForUpdate())
		if err != nil && !errors.Is(err, carddavrecord.ErrResourceNotFound) {
			return err
		}
		if plan.SourceFence != nil || review != nil {
			source, err := s.loadCardDAVPublicationReviewSourceTx(ctx, tx, plan.PersonID)
			if err != nil {
				return err
			}
			fence, err := CardDAVCurrentReviewFence(source, plan.OutgoingBody, plan.Href)
			if err != nil {
				return err
			}
			token, err := CardDAVReviewToken(fence)
			if err != nil {
				return err
			}
			if plan.SourceFence != nil {
				planned, err := CardDAVReviewToken(*plan.SourceFence)
				if err != nil {
					return err
				}
				if source.Conflict != nil || token != planned {
					return carddavrecord.ErrStalePlan
				}
			}
			if review != nil {
				reviewed, err := CardDAVReviewToken(review.Fence)
				if err != nil {
					return err
				}
				if source.Conflict != nil || token != review.ApprovalToken || reviewed != review.ApprovalToken ||
					review.Fence.PersonFingerprint != plan.LocalHash || review.Fence.Kind != CardDAVReviewCurrent {
					return ErrCardDAVReviewStale
				}
			}
		}
		if review != nil {
			if err := s.approveCardDAVInferenceTx(ctx, tx, inference, generation, plan.AddressBookID, review.Fence.PublicationVersion); err != nil {
				return err
			}
		} else if plan.Desired {
			publicationVersion, err := s.effectiveCardDAVPublicationVersionTx(ctx, tx, plan.PersonID, plan.AddressBookID)
			if err != nil {
				return err
			}
			if inference.ReviewRequired(generation, plan.AddressBookID, publicationVersion) {
				return ErrCardDAVInferenceReviewRequired
			}
		}
		if plan.Desired && plan.ExplicitPublish {
			if _, err := tx.ExecContext(ctx, `DELETE FROM carddav_publication_optouts
				WHERE address_book_id = ? AND person_id = ?`, plan.AddressBookID, plan.PersonID); err != nil {
				return fmt.Errorf("clear CardDAV publication opt-out: %w", err)
			}
		}
		if plan.Desired && resource == nil {
			_, hrefErr := carddavrecord.FindResource(ctx, tx, plan.AddressBookID, plan.Href, s.dialect.SelectForUpdate())
			if hrefErr == nil {
				return carddavrecord.ErrPublicationMismatch
			}
			if !errors.Is(hrefErr, carddavrecord.ErrResourceNotFound) {
				return hrefErr
			}
		}
		if !plan.Desired && errors.Is(err, carddavrecord.ErrResourceNotFound) {
			if err := recordCardDAVPublishOptOutTx(ctx, tx, plan.AddressBookID, plan.PersonID); err != nil {
				return err
			}
			if err := s.clearPersonCardDAVInferenceApprovalTx(ctx, tx, plan.PersonID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM carddav_publications WHERE person_id = ?`, plan.PersonID); err != nil {
				return fmt.Errorf("clear absent CardDAV publication: %w", err)
			}
			prepared = &carddavrecord.Publication{PersonID: plan.PersonID, Desired: false, Noop: true}
			return nil
		}

		operation := carddavrecord.MutationCreate
		remoteETag := ""
		mappingRevision, previousMappingRevision := int64(0), int64(0)
		if resource != nil {
			if resource.MappingStatus != carddavrecord.MappingMapped || resource.PersonID == nil || *resource.PersonID != plan.PersonID {
				return carddavrecord.ErrPublicationMismatch
			}
			if resource.Href != plan.Href {
				return carddavrecord.ErrPublicationMismatch
			}
			if etag := strings.TrimSpace(resource.RemoteETag); etag == "" || etag == "*" {
				return carddavrecord.ErrInvalidPlan
			}
			if !plan.Desired && current != nil && current.AddressBookID == plan.AddressBookID {
				details, cardETag, unsavedErr := s.cardDAVUnsavedDetailsTx(
					ctx, tx, plan.AddressBookID, plan.PersonID, resource.Href, resource.RemoteETag,
				)
				if unsavedErr != nil {
					return unsavedErr
				}
				if len(details) > 0 && (!plan.DiscardUnsavedDetails || strings.TrimSpace(plan.ExpectedCardETag) != cardETag) {
					return &CardDAVUnsavedCardDetailsError{Details: details, CardETag: cardETag}
				}
			}
			if plan.Desired && plan.OutgoingSemanticHash == resource.RemoteSemanticHash {
				if len(plan.OutgoingEnvelopeMetadata) > 0 {
					if err := s.putCardDAVPublicationEnvelopeTx(ctx, tx, plan.AddressBookID, plan.PersonID, resource.Href,
						plan.OutgoingBody, plan.OutgoingEnvelopeMetadata, resource.RemoteBody); err != nil {
						return err
					}
				}
				if _, err := tx.ExecContext(ctx, `UPDATE carddav_resources SET
					local_hash = ?, updated_at = `+s.dialect.Now()+` WHERE id = ?`,
					snapshot.Fingerprint, resource.ID); err != nil {
					return fmt.Errorf("refresh unchanged CardDAV publication ledger: %w", err)
				}
				_, err = tx.ExecContext(ctx, `INSERT INTO carddav_publications (
					person_id, desired, address_book_id, href
				) VALUES (?, TRUE, ?, ?)
				ON CONFLICT(person_id) DO UPDATE SET
					desired = TRUE, address_book_id = excluded.address_book_id,
					href = excluded.href, pending_operation = NULL,
					outgoing_body = NULL, outgoing_semantic_hash = NULL,
					approved_body_sha256 = NULL, approved_inference_revision = NULL,
					approved_mutation_revision = NULL, outgoing_envelope_metadata = NULL,
					local_hash = NULL, remote_etag = NULL,
					connection_generation = NULL, book_sync_revision = NULL,
					mapping_revision = NULL, previous_mapping_revision = NULL,
					create_recovery_used = FALSE, pending_started_at = NULL,
					updated_at = `+s.dialect.Now(), plan.PersonID, plan.AddressBookID, plan.Href)
				if err != nil {
					return fmt.Errorf("persist unchanged CardDAV publication: %w", err)
				}
				prepared, err = carddavrecord.GetPublication(ctx, tx, plan.PersonID, "")
				if err == nil {
					prepared.Noop = true
				}
				return err
			}
			if plan.Desired {
				operation = carddavrecord.MutationUpdate
			} else {
				operation = carddavrecord.MutationDelete
			}
			remoteETag = resource.RemoteETag
			previousMappingRevision = resource.MappingRevision
			mappingRevision = resource.MappingRevision + 1
		}
		var requiredCapability sql.NullBool
		switch operation {
		case carddavrecord.MutationCreate:
			requiredCapability = canCreate
		case carddavrecord.MutationUpdate:
			requiredCapability = canUpdate
		case carddavrecord.MutationDelete:
			requiredCapability = canDelete
		}
		if cardDAVCapabilityDenied(requiredCapability) {
			return ErrCardDAVReadOnlyAddressBook
		}
		if resource != nil {
			result, err := tx.ExecContext(ctx, `UPDATE carddav_resources SET
				mapping_revision = ?, updated_at = `+s.dialect.Now()+`
				WHERE id = ? AND mapping_revision = ?`, mappingRevision, resource.ID, resource.MappingRevision)
			if err != nil {
				return fmt.Errorf("advance CardDAV mutation fence: %w", err)
			}
			if affected, _ := result.RowsAffected(); affected != 1 {
				return carddavrecord.ErrStalePlan
			}
		}
		outgoingBody, outgoingHash := plan.OutgoingBody, plan.OutgoingSemanticHash
		if operation == carddavrecord.MutationDelete {
			outgoingBody, outgoingHash = nil, ""
		}
		nextMutationRevision := int64(1)
		if current != nil {
			nextMutationRevision = current.MutationRevision + 1
		}
		now := time.Now().UTC()
		_, err = tx.ExecContext(ctx, `INSERT INTO carddav_publications (
			person_id, desired, address_book_id, href, pending_operation,
			outgoing_body, outgoing_semantic_hash, local_hash, remote_etag,
			connection_generation, book_sync_revision, mapping_revision,
			previous_mapping_revision, create_recovery_used, mutation_revision,
			pending_started_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, NULLIF(?, ''), ?, NULLIF(?, ''), ?, ?, ?, ?, FALSE, ?, ?, `+s.dialect.Now()+`)
		ON CONFLICT(person_id) DO UPDATE SET
			desired = excluded.desired, address_book_id = excluded.address_book_id,
			href = excluded.href, pending_operation = excluded.pending_operation,
			outgoing_body = excluded.outgoing_body,
			approved_body_sha256 = NULL, approved_inference_revision = NULL,
			approved_mutation_revision = NULL, outgoing_envelope_metadata = NULL,
			outgoing_semantic_hash = excluded.outgoing_semantic_hash,
			local_hash = excluded.local_hash, remote_etag = excluded.remote_etag,
			connection_generation = excluded.connection_generation,
			book_sync_revision = excluded.book_sync_revision,
			mapping_revision = excluded.mapping_revision,
			previous_mapping_revision = excluded.previous_mapping_revision,
			create_recovery_used = FALSE, mutation_revision = excluded.mutation_revision,
			pending_started_at = excluded.pending_started_at, updated_at = `+s.dialect.Now(),
			plan.PersonID, plan.Desired, plan.AddressBookID, plan.Href, operation,
			outgoingBody, outgoingHash, snapshot.Fingerprint, remoteETag,
			generation, bookRevision, mappingRevision, previousMappingRevision,
			nextMutationRevision, timeValue(&now))
		if err != nil {
			return fmt.Errorf("persist CardDAV publication intent: %w", err)
		}
		if plan.Desired {
			if _, err := tx.ExecContext(ctx, `UPDATE carddav_publications SET approved_body_sha256 = ?,
    approved_inference_revision = ?, approved_mutation_revision = mutation_revision, outgoing_envelope_metadata = ? WHERE person_id = ?`,
				carddavrecord.BodySHA256(plan.OutgoingBody), inference.InferenceRevision, nullableCardDAVMetadata(plan.OutgoingEnvelopeMetadata), plan.PersonID); err != nil {
				return err
			}
		}
		prepared, err = carddavrecord.GetPublication(ctx, tx, plan.PersonID, "")
		return err
	}()
	return prepared, err
}

func (s *Store) GetCardDAVPublicationStateSourceContext(
	ctx context.Context, personID int64,
) (*CardDAVPublicationStateSource, error) {
	if personID <= 0 {
		return nil, ErrPersonNotFound
	}
	var source *CardDAVPublicationStateSource
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		if _, err := s.getPersonTx(ctx, tx, personID); err != nil {
			return err
		}
		if s.cardDAVPublicationStateReadHook != nil {
			s.cardDAVPublicationStateReadHook()
		}
		current := &CardDAVPublicationStateSource{PersonID: personID}
		var publicationHref string
		var pendingOperation sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT desired, address_book_id, href, pending_operation
			FROM carddav_publications WHERE person_id = ?`, personID).Scan(
			&current.Desired, &current.AddressBookID, &publicationHref, &pendingOperation)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("get CardDAV publication state: %w", err)
		}
		if err == nil {
			current.HasPublication = true
			current.PendingOperation = carddavrecord.MutationOperation(pendingOperation.String)
			err = tx.QueryRowContext(ctx, `SELECT id, display_name
				FROM carddav_address_books WHERE id = ?`, current.AddressBookID).Scan(
				&current.AddressBookID, &current.AddressBookName)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrCardDAVAddressBookNotFound
			}
			if err != nil {
				return fmt.Errorf("get CardDAV publication address book: %w", err)
			}
			err = tx.QueryRowContext(ctx, `SELECT id FROM carddav_conflicts
				WHERE address_book_id = ? AND href = ? AND status = 'unresolved'`,
				current.AddressBookID, publicationHref).Scan(&current.ConflictID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("get CardDAV publication conflict: %w", err)
			}
			if current.Desired {
				envelopeHref := publicationHref
				var resourceHref, resourceETag string
				resErr := tx.QueryRowContext(ctx, `SELECT href, remote_etag FROM carddav_resources
					WHERE address_book_id = ? AND person_id = ?`,
					current.AddressBookID, personID).Scan(&resourceHref, &resourceETag)
				if resErr == nil && resourceHref != "" {
					envelopeHref = resourceHref
				} else if resErr != nil && !errors.Is(resErr, sql.ErrNoRows) {
					return fmt.Errorf("get CardDAV publication resource href: %w", resErr)
				}
				if envelopeHref != "" {
					details, cardETag, envErr := s.cardDAVUnsavedDetailsTx(
						ctx, tx, current.AddressBookID, personID, envelopeHref, resourceETag,
					)
					if envErr != nil {
						return fmt.Errorf("get CardDAV publication envelope: %w", envErr)
					}
					if len(details) > 0 {
						current.UnsavedCardDetails = details
						current.UnsavedCardDetailsETag = cardETag
					}
				}
			}
			source = current
			return s.loadCardDAVPublicationReviewRequiredTx(ctx, tx, current)
		}
		err = tx.QueryRowContext(ctx, `SELECT id, display_name
			FROM carddav_address_books
			WHERE is_write_target = TRUE AND is_subscribed = TRUE
			ORDER BY discovery_index, id LIMIT 1`).Scan(
			&current.ProspectiveBookID, &current.ProspectiveName)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("get prospective CardDAV publication book: %w", err)
		}
		source = current
		return s.loadCardDAVPublicationReviewRequiredTx(ctx, tx, current)
	})
	return source, err
}

// RefreshCardDAVPublicationFenceContext refuses with
// carddavrecord.ErrPublicationChanged, before any change, when expectedAddressBookID
// is nonzero and the pending publication is in another book.
func (s *Store) RefreshCardDAVPublicationFenceContext(
	ctx context.Context, personID, expectedAddressBookID int64,
) (*carddavrecord.Publication, error) {
	identity, err := carddavrecord.GetPublication(ctx, s.db, personID, "")
	if err != nil {
		return nil, err
	}
	var publication *carddavrecord.Publication
	err = s.withCardDAVWrite(ctx, "refresh CardDAV publication fence", nil, func(tx *loggedTx) error {
		current, err := s.lockCardDAVPublicationOperationTx(ctx, tx, personID, identity.AddressBookID)
		if err != nil {
			return err
		}
		if expectedAddressBookID != 0 && current.AddressBookID != expectedAddressBookID {
			return carddavrecord.ErrPublicationChanged
		}
		if current.PendingOperation == "" {
			return carddavrecord.ErrPublicationNotFound
		}
		var generation, bookRevision int64
		if err := tx.QueryRowContext(ctx, `SELECT connection_generation FROM carddav_accounts WHERE id = (SELECT account_id FROM carddav_address_books WHERE id = ?)`, current.AddressBookID).Scan(&generation); err != nil {
			return err
		}
		if generation != current.ConnectionGeneration {
			return carddavrecord.ErrStalePlan
		}
		if err := tx.QueryRowContext(ctx, `SELECT sync_revision FROM carddav_address_books WHERE id = ?`, current.AddressBookID).Scan(&bookRevision); err != nil {
			return err
		}
		mappingRevision := int64(0)
		resource, resourceErr := carddavrecord.FindResourceForPerson(ctx, tx, current.AddressBookID, personID, s.dialect.SelectForUpdate())
		if current.PreviousMappingRevision > 0 {
			if resourceErr != nil && (current.PendingOperation != carddavrecord.MutationDelete || !errors.Is(resourceErr, carddavrecord.ErrResourceNotFound)) {
				return resourceErr
			}
		} else if resourceErr != nil && !errors.Is(resourceErr, carddavrecord.ErrResourceNotFound) {
			return resourceErr
		}
		if resource != nil {
			if resource.Href != current.Href {
				return carddavrecord.ErrPublicationMismatch
			}
			mappingRevision = resource.MappingRevision
		}
		_, err = tx.ExecContext(ctx, `UPDATE carddav_publications SET
			book_sync_revision = ?, mapping_revision = ?, updated_at = `+s.dialect.Now()+`
			WHERE person_id = ? AND mutation_revision = ?`,
			bookRevision, mappingRevision, personID, current.MutationRevision)
		if err != nil {
			return err
		}
		publication, err = carddavrecord.GetPublication(ctx, tx, personID, "")
		return err
	})
	return publication, err
}

// FenceCardDAVCreateCollisionContext materializes the canonical resource that
// won a conditional create race. The mapping gives the normal conflict ledger
// a durable base revision instead of leaving an unresolvable create intent.
func (s *Store) FenceCardDAVCreateCollisionContext(
	ctx context.Context, pending carddavrecord.Publication, remote carddavrecord.RemoteResource,
) (*carddavrecord.Publication, error) {
	if pending.PersonID <= 0 || pending.PendingOperation != carddavrecord.MutationCreate ||
		remote.Href != pending.Href || remote.RemoteETag == "" || len(remote.RemoteBody) == 0 ||
		remote.SemanticHash == "" || remote.SemanticHash == pending.OutgoingSemanticHash {
		return nil, carddavrecord.ErrInvalidPlan
	}
	var fenced *carddavrecord.Publication
	err := s.withCardDAVWrite(ctx, "fence CardDAV create collision", nil, func(tx *loggedTx) error {
		if err := s.lockCardDAVPublicationTargetTx(ctx, tx, pending.AddressBookID); err != nil {
			return err
		}
		if s.cardDAVCollisionIdentityLockHook != nil {
			s.cardDAVCollisionIdentityLockHook()
		}
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}
		current, err := s.lockCardDAVPublicationOperationTx(ctx, tx, pending.PersonID, pending.AddressBookID)
		if err != nil {
			return err
		}
		if current.MutationRevision != pending.MutationRevision ||
			current.PendingOperation != carddavrecord.MutationCreate || current.AddressBookID != pending.AddressBookID ||
			current.Href != remote.Href || current.MappingRevision != 0 {
			return carddavrecord.ErrStalePlan
		}
		var generation, bookRevision int64
		if err := tx.QueryRowContext(ctx, `SELECT connection_generation FROM carddav_accounts
			WHERE id = (SELECT account_id FROM carddav_address_books WHERE id = ?)`+s.dialect.SelectForUpdate(), current.AddressBookID).Scan(&generation); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT sync_revision FROM carddav_address_books
			WHERE id = ?`+s.dialect.SelectForUpdate(), current.AddressBookID).Scan(&bookRevision); err != nil {
			return err
		}
		if generation != current.ConnectionGeneration || bookRevision != current.BookSyncRevision {
			return carddavrecord.ErrStalePlan
		}
		resource, err := carddavrecord.FindResource(ctx, tx, current.AddressBookID, current.Href, s.dialect.SelectForUpdate())
		if errors.Is(err, carddavrecord.ErrResourceNotFound) {
			var personRevision, resourceID int64
			if err := tx.QueryRowContext(ctx, `SELECT revision FROM persons WHERE id = ?`, current.PersonID).
				Scan(&personRevision); err != nil {
				return err
			}
			if err := tx.QueryRowContext(ctx, `INSERT INTO carddav_resources (
				address_book_id, href, remote_uid, remote_etag, remote_body,
				remote_semantic_hash, local_hash, mapping_status, mapping_revision,
				governance, person_id, person_revision_at_bind
			) VALUES (?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?, 1, ?, ?, ?) RETURNING id`,
				current.AddressBookID, remote.Href, remote.RemoteUID, remote.RemoteETag,
				remote.RemoteBody, remote.SemanticHash, current.LocalHash,
				carddavrecord.MappingMapped, carddavrecord.GovernanceLocal, current.PersonID, personRevision).
				Scan(&resourceID); err != nil {
				return fmt.Errorf("materialize CardDAV create collision: %w", err)
			}
			resource, err = carddavrecord.FindResource(ctx, tx, current.AddressBookID, current.Href, s.dialect.SelectForUpdate())
		}
		if err != nil {
			return err
		}
		if resource.PersonID == nil || *resource.PersonID != current.PersonID ||
			resource.MappingStatus != carddavrecord.MappingMapped {
			return carddavrecord.ErrPublicationMismatch
		}
		if err := s.putCardDAVEnvelopeTx(ctx, tx, current.AddressBookID, current.PersonID, remote); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE carddav_publications SET
			mapping_revision = ?, previous_mapping_revision = ?, updated_at = `+s.dialect.Now()+`
			WHERE person_id = ? AND mutation_revision = ? AND pending_operation = ?`,
			resource.MappingRevision, resource.MappingRevision, current.PersonID,
			current.MutationRevision, carddavrecord.MutationCreate)
		if err != nil {
			return fmt.Errorf("fence CardDAV create collision: %w", err)
		}
		if affected, _ := result.RowsAffected(); affected != 1 {
			return carddavrecord.ErrStalePlan
		}
		fenced, err = carddavrecord.GetPublication(ctx, tx, current.PersonID, "")
		return err
	})
	return fenced, err
}

func (s *Store) CommitCardDAVPublicationContext(
	ctx context.Context, input CardDAVCanonicalMutation,
) error {
	pending := input.Publication
	return s.withCardDAVWrite(ctx, "commit CardDAV publication", nil, func(tx *loggedTx) error {
		current, err := s.lockCardDAVPublicationOperationTx(ctx, tx, pending.PersonID, pending.AddressBookID)
		if err != nil {
			return err
		}
		if current.MutationRevision != pending.MutationRevision || current.PendingOperation != pending.PendingOperation {
			return carddavrecord.ErrStalePlan
		}
		var generation, bookRevision int64
		if err := tx.QueryRowContext(ctx, `SELECT connection_generation FROM carddav_accounts WHERE id = (SELECT account_id FROM carddav_address_books WHERE id = ?)`+
			s.dialect.SelectForUpdate(), current.AddressBookID).Scan(&generation); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT sync_revision FROM carddav_address_books WHERE id = ?`+
			s.dialect.SelectForUpdate(), current.AddressBookID).Scan(&bookRevision); err != nil {
			return err
		}
		if generation != current.ConnectionGeneration || bookRevision != current.BookSyncRevision {
			return carddavrecord.ErrStalePlan
		}
		snapshot, err := s.loadPersonVCardSnapshotTx(ctx, tx, current.PersonID, current.AddressBookID, current.Href)
		if err != nil {
			return err
		}
		if snapshot.Fingerprint != current.LocalHash && current.PendingOperation != carddavrecord.MutationCreate {
			return carddavrecord.ErrPublicationMismatch
		}
		if current.PendingOperation == carddavrecord.MutationDelete {
			if !input.Tombstone {
				return carddavrecord.ErrPublicationMismatch
			}
			if err := recordCardDAVPublishOptOutTx(ctx, tx, current.AddressBookID, current.PersonID); err != nil {
				return err
			}
			if err := s.clearPersonCardDAVInferenceApprovalTx(ctx, tx, current.PersonID); err != nil {
				return err
			}
			resource, err := carddavrecord.FindResourceForPerson(ctx, tx, current.AddressBookID, current.PersonID, s.dialect.SelectForUpdate())
			if errors.Is(err, carddavrecord.ErrResourceNotFound) && current.MappingRevision == 0 {
				_, err = tx.ExecContext(ctx, `DELETE FROM carddav_publications WHERE person_id = ?`, current.PersonID)
				return err
			}
			if err != nil {
				return err
			}
			if resource.MappingRevision != current.MappingRevision || resource.Href != current.Href {
				return carddavrecord.ErrStalePlan
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM identity_match_candidates
				WHERE (left_kind = ? AND left_id = ?) OR (right_kind = ? AND right_id = ?)`,
				IdentityMatchCardDAVResource, resource.ID, IdentityMatchCardDAVResource, resource.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM vcard_resource_envelopes
				WHERE source_ref = ? AND source_resource_uid = ?`, fmt.Sprintf("carddav:%d", current.AddressBookID), current.Href); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM carddav_resources WHERE id = ?`, resource.ID); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `DELETE FROM carddav_publications WHERE person_id = ?`, current.PersonID); err != nil {
				return err
			}
			if err := s.resolvePublicationConflictAuditTx(ctx, tx, pending); err != nil {
				return err
			}
			if pending.ResolutionConflictID == 0 {
				return s.cleanupCardDAVParticipantBindingsTx(ctx, tx)
			}
			return nil
		}
		if !input.confirmsWrite(current) {
			return carddavrecord.ErrPublicationMismatch
		}
		var resource *carddavrecord.Resource
		if current.PendingOperation == carddavrecord.MutationCreate {
			resource, err = carddavrecord.FindResourceForPerson(ctx, tx, current.AddressBookID, current.PersonID, s.dialect.SelectForUpdate())
			if errors.Is(err, carddavrecord.ErrResourceNotFound) && current.MappingRevision == 0 {
				var personRevision int64
				if err := tx.QueryRowContext(ctx, `SELECT revision FROM persons WHERE id = ?`, current.PersonID).Scan(&personRevision); err != nil {
					return err
				}
				var resourceID int64
				if err := tx.QueryRowContext(ctx, `INSERT INTO carddav_resources (
				address_book_id, href, remote_uid, remote_etag, remote_body,
				remote_semantic_hash, local_hash, mapping_status, mapping_revision,
				governance, locally_published, person_id, person_revision_at_bind
			) VALUES (?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?, 1, ?, TRUE, ?, ?) RETURNING id`,
					current.AddressBookID, input.Remote.Href, input.Remote.RemoteUID,
					input.Remote.RemoteETag, input.Remote.RemoteBody, input.Remote.SemanticHash,
					current.LocalHash, carddavrecord.MappingMapped, carddavrecord.GovernanceLocal,
					current.PersonID, personRevision).Scan(&resourceID); err != nil {
					return fmt.Errorf("commit CardDAV remote create: %w", err)
				}
			} else {
				if err != nil {
					return err
				}
				if resource.Href != current.Href || resource.MappingRevision != current.MappingRevision {
					return carddavrecord.ErrStalePlan
				}
				_, err = tx.ExecContext(ctx, `UPDATE carddav_resources SET
					remote_uid = NULLIF(?, ''), remote_etag = ?, remote_body = ?,
					remote_semantic_hash = ?, local_hash = ?, mapping_status = ?,
					governance = ?, locally_published = locally_published OR EXISTS (
						SELECT 1 FROM carddav_publications publication
						WHERE publication.person_id = carddav_resources.person_id
						  AND publication.address_book_id = carddav_resources.address_book_id
						  AND publication.href = carddav_resources.href
						  AND publication.created_at < carddav_resources.created_at
					), updated_at = `+s.dialect.Now()+` WHERE id = ?`,
					input.Remote.RemoteUID, input.Remote.RemoteETag, input.Remote.RemoteBody,
					input.Remote.SemanticHash, current.LocalHash, carddavrecord.MappingMapped,
					carddavrecord.GovernanceLocal, resource.ID)
				if err != nil {
					return err
				}
			}
		} else {
			resource, err = carddavrecord.FindResourceForPerson(ctx, tx, current.AddressBookID, current.PersonID, s.dialect.SelectForUpdate())
			if err != nil {
				return err
			}
			if resource.MappingRevision != current.MappingRevision || resource.Href != current.Href {
				return carddavrecord.ErrStalePlan
			}
			_, err = tx.ExecContext(ctx, `UPDATE carddav_resources SET
				remote_uid = NULLIF(?, ''), remote_etag = ?, remote_body = ?,
				remote_semantic_hash = ?, local_hash = ?, mapping_status = ?,
				governance = ?, locally_published = locally_published OR EXISTS (
					SELECT 1 FROM carddav_publications publication
					WHERE publication.person_id = carddav_resources.person_id
					  AND publication.address_book_id = carddav_resources.address_book_id
					  AND publication.href = carddav_resources.href
					  AND publication.created_at < carddav_resources.created_at
				), updated_at = `+s.dialect.Now()+` WHERE id = ?`,
				input.Remote.RemoteUID, input.Remote.RemoteETag, input.Remote.RemoteBody,
				input.Remote.SemanticHash, current.LocalHash, carddavrecord.MappingMapped,
				carddavrecord.GovernanceLocal, resource.ID)
			if err != nil {
				return err
			}
		}
		if len(current.OutgoingEnvelopeMetadata) > 0 {
			if err := s.putCardDAVPublicationEnvelopeTx(ctx, tx, current.AddressBookID, current.PersonID, input.Remote.Href,
				current.OutgoingBody, current.OutgoingEnvelopeMetadata, input.Remote.RemoteBody); err != nil {
				return err
			}
		} else if err := s.putCardDAVEnvelopeTx(ctx, tx, current.AddressBookID, current.PersonID, input.Remote); err != nil {
			return err
		}

		result, err := tx.ExecContext(ctx, `UPDATE carddav_publications SET desired = TRUE,
			pending_operation = NULL, outgoing_body = NULL,
			approved_body_sha256 = NULL, approved_inference_revision = NULL,
			approved_mutation_revision = NULL, outgoing_envelope_metadata = NULL,
			outgoing_semantic_hash = NULL, local_hash = NULL, remote_etag = NULL,
			connection_generation = NULL, book_sync_revision = NULL,
			mapping_revision = NULL, previous_mapping_revision = NULL,
			create_recovery_used = FALSE, pending_started_at = NULL,
			updated_at = `+s.dialect.Now()+` WHERE person_id = ? AND mutation_revision = ?`,
			current.PersonID, current.MutationRevision)
		if err != nil {
			return err
		}
		if affected, _ := result.RowsAffected(); affected != 1 {
			return carddavrecord.ErrStalePlan
		}
		if err := s.resolvePublicationConflictAuditTx(ctx, tx, pending); err != nil {
			return err
		}
		if pending.ResolutionConflictID == 0 {
			return s.cleanupCardDAVParticipantBindingsTx(ctx, tx)
		}
		return nil
	})
}

func (s *Store) resolvePublicationConflictAuditTx(
	ctx context.Context, tx *loggedTx, pending carddavrecord.Publication,
) error {
	if pending.ResolutionConflictID == 0 {
		return nil
	}
	var writeTarget bool
	if err := tx.QueryRowContext(ctx, `SELECT is_write_target FROM carddav_address_books WHERE id=?`, pending.AddressBookID).Scan(&writeTarget); err != nil {
		return err
	}
	if !writeTarget {
		if _, err := tx.ExecContext(ctx, `DELETE FROM carddav_publications WHERE person_id=? AND address_book_id=? AND href=? AND mutation_revision=?`, pending.PersonID, pending.AddressBookID, pending.Href, pending.MutationRevision); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE person_carddav_inference_state SET approved_revision=0,approved_connection_generation=NULL,approved_address_book_id=NULL,approved_vcard_version=NULL WHERE person_id=? AND approved_address_book_id=?`, pending.PersonID, pending.AddressBookID); err != nil {
			return err
		}
	}
	_, err := s.resolveCardDAVConflictAuditTx(ctx, tx, s.dialect,
		pending.ResolutionConflictID, carddavrecord.ResolutionKeepLocal)
	return err
}

// RollbackCardDAVPublicationThrottleContext clears a pending write but keeps its
// intent. A zero retryAfter does not pause the connection, for a write that
// was never sent, such as one blocked on sign-in.
func (s *Store) RollbackCardDAVPublicationThrottleContext(
	ctx context.Context, pending *carddavrecord.Publication, retryAfter time.Time,
) error {
	return s.rollbackCardDAVPublicationContext(ctx, pending, &retryAfter)
}

// RollbackCardDAVPublicationContext clears a definitively rejected remote
// mutation and restores the mapping fence advanced while preparing it.
func (s *Store) RollbackCardDAVPublicationContext(
	ctx context.Context, pending *carddavrecord.Publication,
) error {
	return s.rollbackCardDAVPublicationContext(ctx, pending, nil)
}

func (s *Store) rollbackCardDAVPublicationContext(
	ctx context.Context, pending *carddavrecord.Publication, retryAfter *time.Time,
) error {
	if pending == nil {
		return carddavrecord.ErrInvalidPlan
	}
	return s.withCardDAVWrite(ctx, "roll back CardDAV publication", nil, func(tx *loggedTx) error {
		current, err := s.lockCardDAVPublicationOperationTx(ctx, tx, pending.PersonID, pending.AddressBookID)
		if err != nil {
			return err
		}
		if current.MutationRevision != pending.MutationRevision || current.PendingOperation != pending.PendingOperation {
			return carddavrecord.ErrStalePlan
		}
		if current.PendingOperation == carddavrecord.MutationCreate && current.PreviousMappingRevision > 0 {
			resource, err := carddavrecord.FindResource(ctx, tx, current.AddressBookID, current.Href, s.dialect.SelectForUpdate())
			if err != nil {
				return err
			}
			if err := s.rollbackCardDAVCreateFenceTx(ctx, tx, current, resource, pending.ResolutionConflictID); err != nil {
				return err
			}
		}

		if current.PendingOperation != carddavrecord.MutationCreate {
			result, err := tx.ExecContext(ctx, `UPDATE carddav_resources SET
				mapping_revision = ?, updated_at = `+s.dialect.Now()+`
				WHERE address_book_id = ? AND person_id = ? AND href = ? AND mapping_revision = ?`,
				current.PreviousMappingRevision, current.AddressBookID, current.PersonID,
				current.Href, current.MappingRevision)
			if err != nil {
				return err
			}
			if affected, _ := result.RowsAffected(); affected != 1 {
				return carddavrecord.ErrStalePlan
			}
		}
		if retryAfter == nil && current.PendingOperation == carddavrecord.MutationCreate &&
			current.PreviousMappingRevision == 0 && pending.ResolutionConflictID == 0 {
			result, err := tx.ExecContext(ctx, `DELETE FROM carddav_publications
				WHERE person_id = ? AND mutation_revision = ?`, current.PersonID, current.MutationRevision)
			if err != nil {
				return err
			}
			if affected, _ := result.RowsAffected(); affected != 1 {
				return carddavrecord.ErrStalePlan
			}
			return nil
		}
		desired := true
		if retryAfter != nil {
			desired = current.Desired
			// If a throttled unpublish still has a live card with unsaved
			// details, restore desired=true so the card is not reported as
			// unpublished and sync does not wedge on an unconfirmed delete.
			if !desired && current.PendingOperation == carddavrecord.MutationDelete {
				var resourceETag string
				resErr := tx.QueryRowContext(ctx, `SELECT remote_etag FROM carddav_resources
					WHERE address_book_id = ? AND person_id = ? AND href = ?`,
					current.AddressBookID, current.PersonID, current.Href).Scan(&resourceETag)
				if resErr != nil && !errors.Is(resErr, sql.ErrNoRows) {
					return resErr
				}
				if resErr == nil {
					details, _, unsavedErr := s.cardDAVUnsavedDetailsTx(
						ctx, tx, current.AddressBookID, current.PersonID, current.Href, resourceETag,
					)
					if unsavedErr != nil {
						return unsavedErr
					}
					if len(details) > 0 {
						desired = true
					}
				}
			}
		}
		result, err := tx.ExecContext(ctx, `UPDATE carddav_publications SET
			desired = ?,
			pending_operation = NULL, outgoing_body = NULL,
			approved_body_sha256 = NULL, approved_inference_revision = NULL,
			approved_mutation_revision = NULL, outgoing_envelope_metadata = NULL,
			outgoing_semantic_hash = NULL, local_hash = NULL, remote_etag = NULL,
			connection_generation = NULL, book_sync_revision = NULL,
			mapping_revision = NULL, previous_mapping_revision = NULL,
			create_recovery_used = FALSE, pending_started_at = NULL,
			updated_at = `+s.dialect.Now()+`
			WHERE person_id = ? AND mutation_revision = ?`, desired, current.PersonID, current.MutationRevision)
		if err != nil {
			return err
		}
		if affected, _ := result.RowsAffected(); affected != 1 {
			return carddavrecord.ErrStalePlan
		}
		if retryAfter != nil && !retryAfter.IsZero() {
			account, err := carddavrecord.GetAccountForBook(ctx, tx.Tx, s.Rebind, current.AddressBookID)
			if err != nil {
				return err
			}
			if account == nil {
				return ErrCardDAVAddressBookNotFound
			}
			return carddavrecord.SetRetryAfter(ctx, tx, *retryAfter, account.ID, s.dialect.Now())
		}
		return nil
	})
}

// OptOutUnpublishedCardDAVPersonContext handles explicit removal before a
// first publication. A concurrent publication must go through normal deletion.
func (s *Store) OptOutUnpublishedCardDAVPersonContext(ctx context.Context, bookID, personID int64) error {
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		_, err := s.lockCardDAVPublicationOperationTx(ctx, tx, personID, bookID)
		if err == nil {
			return carddavrecord.ErrPublicationChanged
		}
		if !errors.Is(err, carddavrecord.ErrPublicationNotFound) {
			return err
		}
		var target bool
		if err := tx.QueryRowContext(ctx, `SELECT is_write_target FROM carddav_address_books WHERE id = ?`, bookID).Scan(&target); err != nil {
			return err
		}
		if !target {
			return carddavrecord.ErrNoWriteTarget
		}
		return recordCardDAVPublishOptOutTx(ctx, tx, bookID, personID)
	})
}

// A remote deletion can also remove the imported person. Only retained
// people need an opt-out, whether or not they had a publication.
func recordCardDAVPublishOptOutTx(ctx context.Context, tx *loggedTx, bookID, personID int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO carddav_publication_optouts (address_book_id, person_id)
		SELECT ?, id FROM persons WHERE id = ? ON CONFLICT DO NOTHING`, bookID, personID)
	return err
}

func copyCardDAVPublishOptOutsTx(ctx context.Context, tx *loggedTx, fromID, toID int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO carddav_publication_optouts (address_book_id, person_id)
		SELECT address_book_id, ? FROM carddav_publication_optouts
		WHERE person_id = ? ON CONFLICT DO NOTHING`, toID, fromID)
	return err
}

func cardDAVCardVersionToken(remoteETag string, storedBody []byte) string {
	if etag := strings.TrimSpace(remoteETag); etag != "" {
		return etag
	}
	if len(storedBody) == 0 {
		return ""
	}
	return "sha256:" + carddavrecord.BodySHA256(storedBody)
}

func (s *Store) cardDAVUnsavedDetailsTx(
	ctx context.Context, tx *loggedTx, bookID, personID int64, href, remoteETag string,
) ([]string, string, error) {
	envelope, err := s.findVCardResourceEnvelopeTx(ctx, tx, fmt.Sprintf("carddav:%d", bookID), href)
	if errors.Is(err, ErrVCardResourceNotFound) || envelope == nil {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	savedTypes, err := s.loadPersonContactPointTypeTokensTx(ctx, tx, personID)
	if err != nil {
		return nil, "", err
	}
	var displayName sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT display_name FROM persons WHERE id = ?`, personID).Scan(&displayName); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, "", fmt.Errorf("load person display name for unsaved CardDAV details: %w", err)
	}
	details := vcard.UnsavedCardDetailsWithSaved(envelope.ResourceEnvelope, vcard.SavedCardDetails{
		ContactPointTypes: savedTypes,
		DisplayName:       displayName.String,
	})
	if len(details) == 0 {
		return nil, "", nil
	}
	return details, cardDAVCardVersionToken(remoteETag, envelope.StoredBody), nil
}

func (s *Store) loadPersonContactPointTypeTokensTx(
	ctx context.Context, tx *loggedTx, personID int64,
) (map[int64][]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, type_tokens
		FROM person_contact_points
		WHERE person_id = ? AND superseded_at IS NULL AND type_tokens IS NOT NULL`, personID)
	if err != nil {
		return nil, fmt.Errorf("load person contact point type tokens: %w", err)
	}
	defer func() { _ = rows.Close() }()
	result := make(map[int64][]string)
	for rows.Next() {
		var id int64
		var raw sql.NullString
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, fmt.Errorf("scan person contact point type tokens: %w", err)
		}
		if tokens := splitTypeTokens(nullStringPtr(raw)); len(tokens) > 0 {
			result[id] = tokens
		}
	}
	return result, rows.Err()
}

// GetPersonContactPointSavedTypeLabelsContext returns saved TYPE tokens for a
// person's active email and phone contact points keyed by
// "EMAIL\x00<lowercased-value>" or "TEL\x00<lowercased-value>".
func (s *Store) GetPersonContactPointSavedTypeLabelsContext(
	ctx context.Context, personID int64,
) (map[string][]string, error) {
	if personID <= 0 {
		return map[string][]string{}, nil
	}
	result := make(map[string][]string)
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		rows, err := tx.QueryContext(ctx, `SELECT address_kind, original_value, uri, type_tokens
			FROM person_contact_points
			WHERE person_id = ? AND superseded_at IS NULL AND type_tokens IS NOT NULL
			  AND address_kind IN (?, ?)`, personID, ContactAddressEmail, ContactAddressPhone)
		if err != nil {
			return fmt.Errorf("load person contact point saved labels: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var kind ContactAddressKind
			var originalValue string
			var uri, rawTokens sql.NullString
			if err := rows.Scan(&kind, &originalValue, &uri, &rawTokens); err != nil {
				return fmt.Errorf("scan person contact point saved labels: %w", err)
			}
			tokens := splitTypeTokens(nullStringPtr(rawTokens))
			if len(tokens) == 0 {
				continue
			}
			prop := "EMAIL"
			if kind == ContactAddressPhone {
				prop = "TEL"
			}
			val := strings.TrimSpace(originalValue)
			if uri.Valid && strings.TrimSpace(uri.String) != "" {
				u := strings.TrimSpace(uri.String)
				if kind == ContactAddressPhone {
					u = strings.TrimPrefix(u, "tel:")
				}
				key := prop + "\x00" + strings.ToLower(strings.TrimSpace(u))
				result[key] = append(result[key], tokens...)
			}
			if val != "" {
				key := prop + "\x00" + strings.ToLower(val)
				result[key] = append(result[key], tokens...)
			}
		}
		return rows.Err()
	})
	return result, err
}

// RestoreCardDAVPublicationDesiredContext restores desired=true on a settled
// unpublish intent when the live card gained unsaved details before retry.
func (s *Store) RestoreCardDAVPublicationDesiredContext(ctx context.Context, personID int64) error {
	return s.withCardDAVWrite(ctx, "restore CardDAV publication desired", nil, func(tx *loggedTx) error {
		_, err := tx.ExecContext(ctx, `UPDATE carddav_publications
			SET desired = TRUE, updated_at = `+s.dialect.Now()+`
			WHERE person_id = ? AND desired = FALSE AND pending_operation IS NULL`, personID)
		return err
	})
}
