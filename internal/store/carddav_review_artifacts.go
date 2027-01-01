package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/vcard"
)

type CardDAVPendingCreateApprovalPlan struct {
	Fence         CardDAVReviewArtifactFence
	Body          []byte
	ApprovalToken string
}

func CardDAVPendingReviewFence(source *CardDAVPublicationReviewSource) (CardDAVReviewArtifactFence, error) {
	p := source.Publication
	fence, err := CardDAVCurrentReviewFence(source, p.OutgoingBody, p.Href)
	if err != nil {
		return CardDAVReviewArtifactFence{}, err
	}
	fence.Kind = CardDAVReviewPending
	fence.Href = p.Href
	return fence, nil
}

// cardDAVReviewTokenMatches reports whether token approves both the planned
// fence and the current one.
func cardDAVReviewTokenMatches(token string, planned, current CardDAVReviewArtifactFence) (bool, error) {
	plannedToken, err := CardDAVReviewToken(planned)
	if err != nil {
		return false, err
	}
	currentToken, err := CardDAVReviewToken(current)
	if err != nil {
		return false, err
	}
	return plannedToken == token && currentToken == token, nil
}

func (s *Store) reviewArtifactError(err error) error {
	if s.dialect.IsSerializationFailureError(err) || errors.Is(err, ErrVCardProjectionConflict) || errors.Is(err, carddavrecord.ErrStalePlan) || errors.Is(err, carddavrecord.ErrPublicationNotFound) || errors.Is(err, carddavrecord.ErrConflictStale) {
		return ErrCardDAVReviewStale
	}
	return err
}

func (s *Store) validatePendingCreateTx(ctx context.Context, tx *loggedTx, pending carddavrecord.Publication) (*carddavrecord.Publication, error) {
	current, err := s.lockCardDAVPublicationOperationTx(ctx, tx, pending.PersonID, pending.AddressBookID)
	if err != nil {
		return nil, err
	}
	if current.PendingOperation != carddavrecord.MutationCreate || current.MutationRevision != pending.MutationRevision || current.Href != pending.Href ||
		current.ConnectionGeneration != pending.ConnectionGeneration || current.BookSyncRevision != pending.BookSyncRevision || current.MappingRevision != pending.MappingRevision || !bytes.Equal(current.OutgoingBody, pending.OutgoingBody) {
		return nil, carddavrecord.ErrStalePlan
	}
	var generation, revision int64
	if err := tx.QueryRowContext(ctx, `SELECT connection_generation FROM carddav_accounts WHERE id=(SELECT account_id FROM carddav_address_books WHERE id=?)`, current.AddressBookID).Scan(&generation); err != nil {
		return nil, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT sync_revision FROM carddav_address_books WHERE id=?`, current.AddressBookID).Scan(&revision); err != nil {
		return nil, err
	}
	if generation != current.ConnectionGeneration || revision != current.BookSyncRevision {
		return nil, carddavrecord.ErrStalePlan
	}
	resource, err := carddavrecord.FindResource(ctx, tx, current.AddressBookID, current.Href, s.dialect.SelectForUpdate())
	if err != nil && !errors.Is(err, carddavrecord.ErrResourceNotFound) {
		return nil, err
	}
	if resource != nil && (resource.PersonID == nil || *resource.PersonID != current.PersonID || resource.MappingRevision != current.MappingRevision) {
		return nil, carddavrecord.ErrStalePlan
	}
	if resource == nil && current.MappingRevision != 0 {
		return nil, carddavrecord.ErrStalePlan
	}
	return current, nil
}

// ValidateCardDAVPendingCreateRetryContext checks immutable authorization after
// canonical absence has been observed. The service holds the person operation guard.
func (s *Store) ValidateCardDAVPendingCreateRetryContext(ctx context.Context, pending carddavrecord.Publication) error {
	return s.withCardDAVWrite(ctx, "validate CardDAV pending create retry", nil, func(tx *loggedTx) error {
		current, err := s.validatePendingCreateTx(ctx, tx, pending)
		if err != nil {
			return err
		}
		if !current.HasExactBodyApproval() {
			var hasConflict bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM carddav_conflicts
				WHERE address_book_id = ? AND href = ? AND status = ?)`,
				current.AddressBookID, current.Href, carddavrecord.ConflictUnresolved).Scan(&hasConflict); err != nil {
				return err
			}
			if hasConflict {
				// A pending keep_local create cannot be approved through
				// PreviewPendingCreate (which rejects conflicts) or
				// PreviewConflictPublication (which rejects pending operations).
				// Treat canonical absence as stale so recovery releases the
				// pending request and restores the mapping revision for review.
				return ErrCardDAVReviewStale
			}
			return ErrCardDAVInferenceReviewRequired
		}
		handles, err := s.loadPersonVCardChatHandlesTx(ctx, tx, current.PersonID, current.AddressBookID, current.Href, nil)
		if err != nil {
			return err
		}
		return validateCardDAVRetryHandles(current.OutgoingEnvelopeMetadata, handles)
	})
}

func (s *Store) ApprovePendingCardDAVCreateContext(ctx context.Context, plan CardDAVPendingCreateApprovalPlan) (*carddavrecord.Publication, error) {
	var approved *carddavrecord.Publication
	err := s.withCardDAVWrite(ctx, "approve pending CardDAV create", &sql.TxOptions{Isolation: sql.LevelRepeatableRead}, func(tx *loggedTx) error {
		identity, err := carddavrecord.GetPublication(ctx, tx, plan.Fence.PersonID, "")
		if err != nil {
			return err
		}
		if identity.AddressBookID != plan.Fence.AddressBookID {
			return ErrCardDAVReviewStale
		}
		current, err := s.validatePendingCreateTx(ctx, tx, *identity)
		if err != nil {
			return err
		}
		source, err := s.loadCardDAVPublicationReviewSourceTx(ctx, tx, current.PersonID)
		if err != nil {
			return err
		}
		fence, err := CardDAVPendingReviewFence(source)
		if err != nil {
			return err
		}
		approvedToken, err := cardDAVReviewTokenMatches(plan.ApprovalToken, plan.Fence, fence)
		if err != nil {
			return err
		}
		if source.Conflict != nil || plan.Fence.Kind != CardDAVReviewPending || !approvedToken || !bytes.Equal(current.OutgoingBody, plan.Body) {
			return ErrCardDAVReviewStale
		}
		// Older frozen bytes retain their captured inference revision.
		// Legacy intents without a captured revision retain zero inference approval.
		approvedInferenceRevision := int64(0)
		if current.ApprovedInferenceRevision != nil {
			approvedInferenceRevision = *current.ApprovedInferenceRevision
		}
		var storedVersion vcard.Version
		if source.Envelope != nil {
			storedVersion = source.Envelope.RenderMetadata.StoredVersion
		}
		var pendingVersion vcard.Version
		if len(current.OutgoingEnvelopeMetadata) > 0 {
			if envelope, parseErr := vcard.UnmarshalResourceMetadata(current.OutgoingEnvelopeMetadata); parseErr == nil {
				pendingVersion = envelope.RenderMetadata.StoredVersion
			}
		} else if len(current.OutgoingBody) > 0 {
			if envelope, parseErr := vcard.ParseResourceEnvelope(current.OutgoingBody); parseErr == nil {
				pendingVersion = envelope.RenderMetadata.StoredVersion
			}
		}
		if current.LocalHash == source.Snapshot.Fingerprint &&
			pendingVersion != "" && pendingVersion == source.Book.PublicationVersion(storedVersion) {
			if err := s.approveCardDAVInferenceTx(ctx, tx, source.Inference, source.ConnectionGeneration, source.Book.ID); err != nil {
				return err
			}
			approvedInferenceRevision = source.Inference.InferenceRevision
		}
		_, err = tx.ExecContext(ctx, `UPDATE carddav_publications SET approved_body_sha256=?, approved_inference_revision=?, approved_mutation_revision=mutation_revision WHERE person_id=?`, carddavrecord.BodySHA256(current.OutgoingBody), approvedInferenceRevision, current.PersonID)
		if err != nil {
			return err
		}
		approved, err = carddavrecord.GetPublication(ctx, tx, current.PersonID, "")
		return err
	})
	return approved, s.reviewArtifactError(err)
}

// CancelAbsentCardDAVCreateContext consumes canonical absence under the same
// durable fences as replay. Deleting the intent also removes all artifact metadata.
func (s *Store) CancelAbsentCardDAVCreateContext(ctx context.Context, pending carddavrecord.Publication) error {
	return s.withCardDAVWrite(ctx, "cancel absent CardDAV create", nil, func(tx *loggedTx) error {
		current, err := s.validatePendingCreateTx(ctx, tx, pending)
		if err != nil {
			return err
		}
		if current.MappingRevision != 0 {
			// Pull may have materialized this create before the remote card was
			// removed. Canonical absence permits removing that exact mapping,
			// while retaining the local person and its inference debt.
			if current.PreviousMappingRevision != 0 {
				return carddavrecord.ErrPublicationPending
			}
			resource, err := carddavrecord.FindResource(ctx, tx, current.AddressBookID, current.Href, s.dialect.SelectForUpdate())
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM identity_match_candidates WHERE (left_kind=? AND left_id=?) OR (right_kind=? AND right_id=?)`, IdentityMatchCardDAVResource, resource.ID, IdentityMatchCardDAVResource, resource.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM vcard_resource_envelopes WHERE source_ref=? AND source_resource_uid=?`, fmt.Sprintf("carddav:%d", current.AddressBookID), current.Href); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM carddav_resources WHERE id=?`, resource.ID); err != nil {
				return err
			}
		}
		if err := s.clearPersonCardDAVInferenceApprovalTx(ctx, tx, current.PersonID); err != nil {
			return err
		}
		if err := recordCardDAVPublishOptOutTx(ctx, tx, current.AddressBookID, current.PersonID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM carddav_publications WHERE person_id=? AND mutation_revision=?`, current.PersonID, current.MutationRevision)
		return err
	})
}

type CardDAVConflictLocalApprovalPlan struct {
	Fence            CardDAVReviewArtifactFence
	Body             []byte
	EnvelopeMetadata []byte
	ApprovalToken    string
}

func (s *Store) LoadCardDAVConflictReviewSourceContext(ctx context.Context, conflictID int64) (*CardDAVPublicationReviewSource, error) {
	var source *CardDAVPublicationReviewSource
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		var err error
		source, err = s.loadCardDAVConflictReviewSourceTx(ctx, tx, conflictID)
		return err
	})
	return source, err
}

func (s *Store) loadCardDAVConflictReviewSourceTx(ctx context.Context, tx *loggedTx, conflictID int64) (*CardDAVPublicationReviewSource, error) {
	conflict, err := carddavrecord.GetConflict(ctx, tx, conflictID, "")
	if err != nil {
		return nil, err
	}
	if conflict.Status != carddavrecord.ConflictUnresolved || conflict.LocalTombstone {
		return nil, carddavrecord.ErrConflictStale
	}
	resource, err := carddavrecord.ScanResource(tx.QueryRowContext(ctx, carddavrecord.ResourceSelect+` WHERE address_book_id=? AND href=?`, conflict.AddressBookID, conflict.Href))
	if err != nil {
		return nil, err
	}
	if resource.PersonID == nil {
		return nil, carddavrecord.ErrConflictStale
	}
	snapshot, err := s.loadPersonVCardSnapshotTx(ctx, tx, *resource.PersonID, conflict.AddressBookID, conflict.Href)
	if err != nil {
		return nil, err
	}
	inference, err := s.getCardDAVInferenceExportStateTx(ctx, tx, *resource.PersonID)
	if err != nil {
		return nil, err
	}
	account, err := carddavrecord.GetAccountForBook(ctx, tx.Tx, s.Rebind, conflict.AddressBookID)
	if err != nil {
		return nil, err
	}
	if account == nil {
		return nil, carddavrecord.ErrConflictStale
	}
	books, err := carddavrecord.ListAddressBooks(ctx, tx.Tx, s.Rebind, account.ID)
	if err != nil {
		return nil, err
	}
	var book carddavrecord.AddressBook
	for _, candidate := range books {
		if candidate.ID == conflict.AddressBookID {
			book = candidate
			break
		}
	}
	if book.ID == 0 || !book.IsSubscribed {
		return nil, carddavrecord.ErrNoWriteTarget
	}
	publication, err := carddavrecord.GetPublication(ctx, tx, *resource.PersonID, "")
	if err != nil && !errors.Is(err, carddavrecord.ErrPublicationNotFound) {
		return nil, err
	}
	envelope, err := s.findVCardResourceEnvelopeTx(ctx, tx, fmt.Sprintf("carddav:%d", book.ID), resource.Href)
	if err != nil {
		return nil, err
	}
	hasImportedNames, err := carddavrecord.HasImportedNameHistory(ctx, tx, book.ID, *resource.PersonID, resource.Href)
	if err != nil {
		return nil, err
	}
	return &CardDAVPublicationReviewSource{Person: snapshot.Profile.Person, Snapshot: snapshot, Inference: inference, ConnectionGeneration: account.ConnectionGeneration, Book: book, Publication: publication, Resource: resource, Envelope: envelope, Conflict: conflict, HasImportedNameHistory: hasImportedNames}, nil
}

func CardDAVConflictReviewFence(source *CardDAVPublicationReviewSource, body []byte) (CardDAVReviewArtifactFence, error) {
	fence, err := CardDAVCurrentReviewFence(source, body, source.Conflict.Href)
	if err != nil {
		return CardDAVReviewArtifactFence{}, err
	}
	fence.Kind = CardDAVReviewConflict
	id, revision, etag := source.Conflict.ID, source.Conflict.ReviewRevision, source.Conflict.RemoteETag
	fence.ConflictID, fence.ConflictRevision, fence.RemoteETag = &id, &revision, &etag
	return fence, nil
}

// lockCardDAVConflictReviewTx follows account/book/person/publication/resource/conflict
// order even when the requested conflict belongs to a subscribed non-write book.
func (s *Store) lockCardDAVConflictReviewTx(ctx context.Context, tx *loggedTx, conflictID int64) (*CardDAVPublicationReviewSource, error) {
	identity, err := carddavrecord.GetConflict(ctx, tx, conflictID, "")
	if err != nil {
		return nil, err
	}
	if err := s.lockCardDAVPublicationTargetTx(ctx, tx, identity.AddressBookID); err != nil {
		return nil, err
	}
	if _, err := carddavrecord.LockConflictBook(ctx, tx, identity.AddressBookID, s.dialect.SelectForUpdate()); err != nil {
		return nil, err
	}
	if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
		return nil, err
	}

	// The mapping probe only determines which person must be locked; its identity
	// is checked again after acquiring the resource lock.
	var personID sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT person_id FROM carddav_resources WHERE address_book_id=? AND href=?`, identity.AddressBookID, identity.Href).Scan(&personID); err != nil {
		return nil, err
	}
	if !personID.Valid {
		return nil, carddavrecord.ErrConflictStale
	}
	if s.cardDAVReviewPersonLockHook != nil {
		s.cardDAVReviewPersonLockHook()
	}
	if err := s.lockPersonVCardProjectionTx(ctx, tx, personID.Int64, ""); err != nil {
		return nil, err
	}
	if _, err := carddavrecord.GetPublication(ctx, tx, personID.Int64, s.dialect.SelectForUpdate()); err != nil && !errors.Is(err, carddavrecord.ErrPublicationNotFound) {
		return nil, err
	}
	resource, err := carddavrecord.FindResource(ctx, tx, identity.AddressBookID, identity.Href, s.dialect.SelectForUpdate())
	if err != nil {
		return nil, err
	}
	if resource.PersonID == nil || *resource.PersonID != personID.Int64 {
		return nil, carddavrecord.ErrConflictStale
	}
	if _, err := carddavrecord.GetConflict(ctx, tx, conflictID, s.dialect.SelectForUpdate()); err != nil {
		return nil, err
	}
	return s.loadCardDAVConflictReviewSourceTx(ctx, tx, conflictID)
}

func (s *Store) ApproveCardDAVConflictLocalContext(ctx context.Context, plan CardDAVConflictLocalApprovalPlan) error {
	if plan.Fence.ConflictID == nil {
		return carddavrecord.ErrInvalidPlan
	}
	err := s.withCardDAVWrite(ctx, "approve local CardDAV resolution", &sql.TxOptions{Isolation: sql.LevelRepeatableRead}, func(tx *loggedTx) error {
		source, err := s.lockCardDAVConflictReviewTx(ctx, tx, *plan.Fence.ConflictID)
		if err != nil {
			return err
		}
		fence, err := CardDAVConflictReviewFence(source, plan.Body)
		if err != nil {
			return err
		}
		approvedToken, err := cardDAVReviewTokenMatches(plan.ApprovalToken, plan.Fence, fence)
		if err != nil {
			return err
		}
		if len(source.Conflict.LocalMutationIntent) > 0 || plan.Fence.Kind != CardDAVReviewConflict || !approvedToken ||
			source.Conflict.MappingRevision != source.Resource.MappingRevision || (source.Publication != nil && source.Publication.PendingOperation != "") {
			return ErrCardDAVReviewStale
		}
		if len(plan.Body)+len(source.Conflict.RemoteBody) > carddavrecord.MaxConflictSnapshotBytes {
			return carddavrecord.ErrConflictTooLarge
		}
		if _, err := validateCardDAVPublicationMetadata(plan.Body, plan.EnvelopeMetadata, fmt.Sprintf("carddav:%d", source.Book.ID), source.Resource.Href, source.Person.VCardUID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE carddav_conflicts SET local_body=?, local_hash=?, local_inference_revision=?,
   review_revision=review_revision+1, approved_local_body_sha256=?, approved_local_inference_revision=?,
   approved_conflict_revision=review_revision+1, local_envelope_metadata=?, connection_generation=?, book_sync_revision=?, updated_at=`+s.dialect.Now()+` WHERE id=?`,
			plan.Body, source.Snapshot.Fingerprint, source.Inference.InferenceRevision, carddavrecord.BodySHA256(plan.Body), source.Inference.InferenceRevision, plan.EnvelopeMetadata, source.ConnectionGeneration, source.Book.SyncRevision, source.Conflict.ID)
		return err
	})
	return s.reviewArtifactError(err)
}
