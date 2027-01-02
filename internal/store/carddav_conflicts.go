package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/dbcore"
	"go.kenn.io/msgvault/internal/vcard"
)

type CardDAVConflictRemoteResolution struct {
	ExpectedPersonID        int64
	ConflictID              int64
	ExpectedMappingRevision int64
	// ExpectedReviewRevision, when set, is the conflict revision the owner
	// approved; any other revision is stale.
	ExpectedReviewRevision *int64
	Remote                 carddavrecord.RemoteResource
	RemoteTombstone        bool
}

type CardDAVConflictLocalPlan struct {
	ExpectedPersonID        int64
	ConflictID              int64
	ExpectedMappingRevision int64
	ExpectedReviewRevision  *int64
	RemoteETag              string
	RemoteTombstone         bool
	OutgoingSemanticHash    string
	// OutgoingEnvelopeMetadata maps LocalBody lines to fields when the
	// conflict has no reviewed metadata of its own.
	OutgoingEnvelopeMetadata []byte
}

func (s *Store) PrepareCardDAVConflictLocalContext(
	ctx context.Context, plan CardDAVConflictLocalPlan,
) (*carddavrecord.Publication, error) {
	if plan.ConflictID <= 0 || plan.ExpectedMappingRevision <= 0 ||
		(!plan.RemoteTombstone && (strings.TrimSpace(plan.RemoteETag) == "" || plan.RemoteETag == "*")) ||
		strings.TrimSpace(plan.OutgoingSemanticHash) == "" {
		return nil, carddavrecord.ErrInvalidPlan
	}
	var prepared *carddavrecord.Publication
	err := s.withCardDAVWrite(ctx, "prepare CardDAV local resolution", nil, func(tx *loggedTx) error {
		source, err := s.lockCardDAVConflictReviewTx(ctx, tx, plan.ConflictID)
		if err != nil {
			return err
		}
		if plan.ExpectedPersonID != 0 && plan.ExpectedPersonID != source.Person.ID {
			return ErrCardDAVReviewStale
		}
		conflict, mapping, snapshot, book, generation := source.Conflict, source.Resource, source.Snapshot, source.Book, source.ConnectionGeneration
		if !carddavrecord.ReviewRevisionMatches(conflict, plan.ExpectedReviewRevision) {
			return carddavrecord.ErrConflictStale
		}
		if len(conflict.LocalMutationIntent) > 0 {
			prepared, err = conflict.LocalMutationPublication()
			if err == nil {
				if prepared.PersonID != source.Person.ID {
					return ErrCardDAVReviewStale
				}
				prepared.RecoveryOnly = true
			}
			return err
		}
		if conflict.MappingRevision != plan.ExpectedMappingRevision || conflict.LocalTombstone || len(conflict.LocalBody) == 0 {
			return carddavrecord.ErrConflictStale
		}
		operation := carddavrecord.MutationUpdate
		remoteETag := plan.RemoteETag
		if plan.RemoteTombstone {
			operation = carddavrecord.MutationCreate
			remoteETag = ""
		}
		if !carddavrecord.BookAllowsMutation(book, operation) {
			return carddavrecord.ErrNoWriteTarget
		}
		publication, publicationErr := carddavrecord.GetPublication(ctx, tx, *mapping.PersonID,
			s.dialect.SelectForUpdate())
		if publicationErr != nil && !errors.Is(publicationErr, carddavrecord.ErrPublicationNotFound) {
			return publicationErr
		}
		if publicationErr == nil && publication.PendingOperation != "" {
			if publication.AddressBookID != conflict.AddressBookID || publication.Href != conflict.Href ||
				publication.PreviousMappingRevision != conflict.MappingRevision ||
				publication.MappingRevision != mapping.MappingRevision {
				return carddavrecord.ErrConflictStale
			}
			publication.RecoveryOnly = true
			publication.ResolutionConflictID = conflict.ID
			prepared = publication
			return nil
		}
		if source.Inference.InferenceRevision > 0 && !conflict.HasExactLocalApproval(source.Inference, generation, book.SyncRevision) {
			return ErrCardDAVInferenceReviewRequired
		}
		if snapshot.Fingerprint != conflict.LocalHash {
			return carddavrecord.ErrConflictStale
		}
		if conflict.RemoteChanged(plan.RemoteETag, plan.RemoteTombstone) {
			if conflict.ApprovedConflictRevision == nil {
				return carddavrecord.ErrConflictStale
			}
			return ErrCardDAVReviewStale
		}
		if mapping.MappingRevision != plan.ExpectedMappingRevision {
			return carddavrecord.ErrConflictStale
		}
		if len(conflict.LocalEnvelopeMetadata) == 0 && len(plan.OutgoingEnvelopeMetadata) > 0 {
			if _, err := validateCardDAVPublicationMetadata(conflict.LocalBody, plan.OutgoingEnvelopeMetadata,
				fmt.Sprintf("carddav:%d", book.ID), mapping.Href, source.Person.VCardUID); err != nil {
				return err
			}
			conflict.LocalEnvelopeMetadata = plan.OutgoingEnvelopeMetadata
		}
		if !book.IsWriteTarget || publication == nil || !publication.Desired || publication.AddressBookID != conflict.AddressBookID || publication.Href != conflict.Href {
			prepared, err = s.prepareCardDAVConflictIntentTx(ctx, tx, source, operation, remoteETag, plan.OutgoingSemanticHash)
			return err
		}
		nextMappingRevision := mapping.MappingRevision + 1
		result, err := tx.ExecContext(ctx, `UPDATE carddav_resources SET
			mapping_revision = ?, updated_at = `+s.dialect.Now()+`
			WHERE id = ? AND mapping_revision = ?`, nextMappingRevision, mapping.ID, mapping.MappingRevision)
		if err != nil {
			return err
		}
		if affected, _ := result.RowsAffected(); affected != 1 {
			return carddavrecord.ErrConflictStale
		}
		mutationRevision := int64(1)
		if publication != nil {
			mutationRevision = publication.MutationRevision + 1
		}
		now := time.Now().UTC()
		_, err = tx.ExecContext(ctx, `INSERT INTO carddav_publications (
			person_id, desired, address_book_id, href, pending_operation,
			outgoing_body, outgoing_semantic_hash, local_hash, remote_etag,
			connection_generation, book_sync_revision, mapping_revision,
			previous_mapping_revision, create_recovery_used, mutation_revision,
			pending_started_at, updated_at
		) VALUES (?, TRUE, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), ?, ?, ?, ?, FALSE, ?, ?, `+s.dialect.Now()+`)
		ON CONFLICT(person_id) DO UPDATE SET
			desired = TRUE, address_book_id = excluded.address_book_id, href = excluded.href,
			pending_operation = excluded.pending_operation, outgoing_body = excluded.outgoing_body,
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
			*mapping.PersonID, conflict.AddressBookID, conflict.Href, operation,
			conflict.LocalBody, plan.OutgoingSemanticHash, conflict.LocalHash, remoteETag,
			generation, book.SyncRevision, nextMappingRevision, mapping.MappingRevision,
			mutationRevision, timeValue(&now))
		if err != nil {
			return fmt.Errorf("prepare keep-local CardDAV conflict mutation: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE carddav_publications SET approved_body_sha256=?, approved_inference_revision=?, approved_mutation_revision=mutation_revision, outgoing_envelope_metadata=? WHERE person_id=?`, carddavrecord.BodySHA256(conflict.LocalBody), source.Inference.InferenceRevision, nullableCardDAVMetadata(conflict.LocalEnvelopeMetadata), source.Person.ID); err != nil {
			return err
		}
		if conflict.HasExactLocalApproval(source.Inference, generation, book.SyncRevision) {
			approvedVersion := cardDAVBodyVCardVersion(conflict.LocalBody, conflict.LocalEnvelopeMetadata)
			if approvedVersion == "" {
				approvedVersion = source.PublicationVersion()
			}
			if err := s.approveCardDAVInferenceTx(ctx, tx, source.Inference, generation, book.ID, approvedVersion); err != nil {
				return err
			}
		}
		prepared, err = carddavrecord.GetPublication(ctx, tx, *mapping.PersonID, "")
		if err == nil {
			prepared.ResolutionConflictID = conflict.ID
		}
		return err
	})
	return prepared, err
}

func (s *Store) CommitCardDAVConflictLocalTombstoneContext(
	ctx context.Context, input CardDAVCanonicalMutation,
) error {
	pending := input.Publication
	identity, err := carddavrecord.GetConflictIdentity(ctx, s.db, pending.ResolutionConflictID)
	if err != nil {
		return err
	}
	return s.withCardDAVWrite(ctx, "commit CardDAV local tombstone", nil, func(tx *loggedTx) error {
		var generation int64
		if err := tx.QueryRowContext(ctx, `SELECT connection_generation FROM carddav_accounts
			WHERE id = (SELECT account_id FROM carddav_address_books WHERE id = ?)`+s.dialect.SelectForUpdate(), identity.AddressBookID).Scan(&generation); err != nil {
			return err
		}
		book, err := carddavrecord.LockConflictBook(ctx, tx, identity.AddressBookID, s.dialect.SelectForUpdate())
		if err != nil {
			return err
		}
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}
		mapping, err := carddavrecord.FindResource(ctx, tx, identity.AddressBookID, identity.Href, s.dialect.SelectForUpdate())
		if err != nil {
			return carddavrecord.ErrConflictStale
		}
		conflict, err := carddavrecord.GetConflict(ctx, tx, pending.ResolutionConflictID,
			s.dialect.SelectForUpdate())
		if err != nil {
			return err
		}
		if conflict.AddressBookID != identity.AddressBookID || conflict.Href != identity.Href ||
			mapping.AddressBookID != conflict.AddressBookID || mapping.Href != conflict.Href {
			return carddavrecord.ErrConflictStale
		}
		validatedMapping, err := carddavrecord.ValidatePendingTombstone(ctx, tx, conflict, s.dialect.SelectForUpdate())
		if err != nil {
			return err
		}
		if pending.MappingRevision != conflict.MappingRevision ||
			pending.ConnectionGeneration != conflict.ConnectionGeneration ||
			pending.BookSyncRevision != conflict.BookSyncRevision || !input.Tombstone {
			return carddavrecord.ErrPublicationMismatch
		}
		if generation != conflict.ConnectionGeneration || book.SyncRevision != conflict.BookSyncRevision {
			return carddavrecord.ErrStalePlan
		}
		_, err = s.completeCardDAVConflictLocalTombstoneTx(ctx, tx, conflict, validatedMapping)
		return err
	})
}

func (s *Store) completeCardDAVConflictLocalTombstoneTx(
	ctx context.Context, tx *loggedTx, conflict *carddavrecord.Conflict, mapping *carddavrecord.Resource,
) (*carddavrecord.Conflict, error) {
	retainPerson := mapping.PersonID != nil
	removed, err := s.removeCardDAVResourceWithPersonRetentionTx(
		ctx, tx, conflict.AddressBookID, conflict.Href, retainPerson)
	if err != nil {
		return nil, err
	}
	if !removed {
		return nil, carddavrecord.ErrConflictStale
	}
	if retainPerson {
		if err := recordCardDAVPublishOptOutTx(ctx, tx, conflict.AddressBookID, *mapping.PersonID); err != nil {
			return nil, err
		}
		if err := s.clearPersonCardDAVInferenceApprovalTx(ctx, tx, *mapping.PersonID); err != nil {
			return nil, err
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM carddav_publications
			WHERE person_id = ? AND desired = FALSE AND address_book_id = ? AND href = ?`,
			*mapping.PersonID, conflict.AddressBookID, conflict.Href)
		if err != nil {
			return nil, fmt.Errorf("clear resolved CardDAV unpublish intent: %w", err)
		}
		if affected, _ := result.RowsAffected(); affected != 1 {
			return nil, carddavrecord.ErrConflictStale
		}
	}
	return s.resolveCardDAVConflictAuditTx(ctx, tx, s.dialect,
		conflict.ID, carddavrecord.ResolutionKeepLocal)
}

func (s *Store) preparePendingCardDAVConflictTombstoneFromPullTx(
	ctx context.Context, tx *loggedTx, book carddavrecord.AddressBook, connectionGeneration int64,
	capture carddavrecord.ConflictCapture,
) (*carddavrecord.Conflict, *carddavrecord.Resource, error) {
	conflict, err := carddavrecord.ScanConflict(tx.QueryRowContext(ctx,
		`SELECT `+carddavrecord.ConflictColumns+` FROM carddav_conflicts
		 WHERE address_book_id = ? AND href = ? AND status = 'unresolved'`+
			s.dialect.SelectForUpdate(), book.ID, capture.Href))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("lock pulled CardDAV tombstone conflict: %w", err)
	}
	if conflict.PendingOperation == "" {
		return nil, nil, nil
	}
	mapping, err := carddavrecord.ValidatePendingTombstone(ctx, tx, conflict, s.dialect.SelectForUpdate())
	if err != nil {
		return nil, nil, err
	}
	if !capture.LocalTombstone || !capture.RemoteTombstone ||
		capture.AddressBookID != conflict.AddressBookID || capture.Href != conflict.Href ||
		capture.ExpectedMappingRevision != mapping.MappingRevision ||
		capture.BaseLocalHash != mapping.LocalHash || capture.LocalHash != mapping.LocalHash ||
		capture.BaseRemoteHash != mapping.RemoteSemanticHash ||
		capture.BaseRemoteETag != mapping.RemoteETag ||
		conflict.ConnectionGeneration != connectionGeneration ||
		conflict.BookSyncRevision != book.SyncRevision {
		return nil, nil, carddavrecord.ErrConflictStale
	}
	return conflict, mapping, nil
}

func (s *Store) RecordCardDAVPublicationConflictContext(
	ctx context.Context, pending carddavrecord.Publication, capture carddavrecord.ConflictCapture,
) (*carddavrecord.Conflict, error) {
	return s.recordCardDAVPublicationConflictContext(ctx, pending, capture, false)
}

func (s *Store) RecordCardDAVPublicationConflictRetainingIntentContext(
	ctx context.Context, pending carddavrecord.Publication, capture carddavrecord.ConflictCapture,
) (*carddavrecord.Conflict, error) {
	return s.recordCardDAVPublicationConflictContext(ctx, pending, capture, true)
}

func (s *Store) recordCardDAVPublicationConflictContext(
	ctx context.Context, pending carddavrecord.Publication, capture carddavrecord.ConflictCapture,
	retainOversizeIntent bool,
) (*carddavrecord.Conflict, error) {
	if err := validateCardDAVConflictCapture(capture); err != nil {
		if errors.Is(err, carddavrecord.ErrConflictTooLarge) {
			rollbackErr := s.rollbackOversizedCardDAVPublicationConflictContext(
				ctx, pending, retainOversizeIntent)
			if rollbackErr != nil {
				return nil, errors.Join(err, rollbackErr)
			}
		}
		return nil, err
	}
	var conflict *carddavrecord.Conflict
	err := s.withCardDAVWrite(ctx, "record CardDAV publication conflict", nil, func(tx *loggedTx) error {
		current, err := s.lockCardDAVPublicationOperationTx(ctx, tx, pending.PersonID, pending.AddressBookID)
		if err != nil {
			return err
		}
		if current.MutationRevision != pending.MutationRevision ||
			current.PendingOperation != pending.PendingOperation ||
			current.AddressBookID != capture.AddressBookID || current.Href != capture.Href ||
			current.MappingRevision != capture.ExpectedMappingRevision {
			return carddavrecord.ErrConflictStale
		}
		conflict, err = s.recordCardDAVConflictTx(ctx, tx, capture, cardDAVConflictRecordOptions{
			allowIntentTombstone:    true,
			deferParticipantCleanup: true,
		})
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE carddav_publications SET
			pending_operation = NULL, outgoing_body = NULL,
			approved_body_sha256 = NULL, approved_inference_revision = NULL,
			approved_mutation_revision = NULL, outgoing_envelope_metadata = NULL,
			outgoing_semantic_hash = NULL, local_hash = NULL, remote_etag = NULL,
			connection_generation = NULL, book_sync_revision = NULL,
			mapping_revision = NULL, previous_mapping_revision = NULL,
			create_recovery_used = FALSE, pending_started_at = NULL,
			updated_at = `+s.dialect.Now()+`
			WHERE person_id = ? AND mutation_revision = ?`, current.PersonID, current.MutationRevision)
		if err != nil {
			return fmt.Errorf("clear conflicted CardDAV publication intent: %w", err)
		}
		if affected, _ := result.RowsAffected(); affected != 1 {
			return carddavrecord.ErrConflictStale
		}
		return s.cleanupCardDAVParticipantBindingsTx(ctx, tx)
	})
	return conflict, err
}

func (s *Store) rollbackOversizedCardDAVPublicationConflictContext(
	ctx context.Context, pending carddavrecord.Publication, retainIntent bool,
) error {
	return s.withCardDAVWrite(ctx, "roll back CardDAV oversized publication conflict", nil, func(tx *loggedTx) error {
		current, err := s.lockCardDAVPublicationOperationTx(ctx, tx, pending.PersonID, pending.AddressBookID)
		if err != nil {
			return err
		}
		if current.MutationRevision != pending.MutationRevision ||
			current.PendingOperation != pending.PendingOperation ||
			current.AddressBookID != pending.AddressBookID || current.Href != pending.Href ||
			current.MappingRevision != pending.MappingRevision ||
			current.PreviousMappingRevision != pending.PreviousMappingRevision {
			return carddavrecord.ErrConflictStale
		}
		resource, err := carddavrecord.FindResourceForPerson(ctx, tx, current.AddressBookID,
			current.PersonID, s.dialect.SelectForUpdate())
		if err != nil || resource.Href != current.Href || resource.MappingRevision != current.MappingRevision {
			return carddavrecord.ErrConflictStale
		}
		if current.PendingOperation == carddavrecord.MutationCreate {
			if err := s.rollbackCardDAVCreateFenceTx(ctx, tx, current, resource, pending.ResolutionConflictID); err != nil {
				return err
			}
			if current.MappingRevision == current.PreviousMappingRevision && pending.ResolutionConflictID == 0 {
				result, err := tx.ExecContext(ctx, `DELETE FROM carddav_publications
					WHERE person_id = ? AND mutation_revision = ? AND pending_operation = ?`,
					current.PersonID, current.MutationRevision, carddavrecord.MutationCreate)
				if err != nil {
					return fmt.Errorf("cancel oversized CardDAV create publication: %w", err)
				}
				if affected, _ := result.RowsAffected(); affected != 1 {
					return carddavrecord.ErrConflictStale
				}
				return nil
			}
		} else if current.PreviousMappingRevision <= 0 {
			return carddavrecord.ErrConflictStale
		}
		if current.PendingOperation != carddavrecord.MutationCreate {
			result, err := tx.ExecContext(ctx, `UPDATE carddav_resources SET
				mapping_revision = ?, updated_at = `+s.dialect.Now()+`
				WHERE id = ? AND mapping_revision = ?`,
				current.PreviousMappingRevision, resource.ID, current.MappingRevision)
			if err != nil {
				return fmt.Errorf("restore oversized CardDAV conflict mapping fence: %w", err)
			}
			if affected, _ := result.RowsAffected(); affected != 1 {
				return carddavrecord.ErrConflictStale
			}
		}
		var result sql.Result
		if retainIntent {
			result, err = tx.ExecContext(ctx, `UPDATE carddav_publications SET
				mapping_revision = ?, previous_mapping_revision = ?,
				updated_at = `+s.dialect.Now()+`
				WHERE person_id = ? AND mutation_revision = ? AND pending_operation = ?`,
				current.PreviousMappingRevision, current.PreviousMappingRevision,
				current.PersonID, current.MutationRevision, current.PendingOperation)
		} else {
			result, err = tx.ExecContext(ctx, `UPDATE carddav_publications SET
				pending_operation = NULL, outgoing_body = NULL,
				approved_body_sha256 = NULL, approved_inference_revision = NULL,
				approved_mutation_revision = NULL, outgoing_envelope_metadata = NULL,
				outgoing_semantic_hash = NULL, local_hash = NULL, remote_etag = NULL,
				connection_generation = NULL, book_sync_revision = NULL,
				mapping_revision = NULL, previous_mapping_revision = NULL,
				create_recovery_used = FALSE, pending_started_at = NULL,
				updated_at = `+s.dialect.Now()+`
				WHERE person_id = ? AND mutation_revision = ? AND pending_operation = ?`,
				current.PersonID, current.MutationRevision, current.PendingOperation)
		}
		if err != nil {
			return fmt.Errorf("restore oversized CardDAV publication intent: %w", err)
		}
		if affected, _ := result.RowsAffected(); affected != 1 {
			return carddavrecord.ErrConflictStale
		}
		return nil
	})
}

func validateCardDAVConflictCapture(capture carddavrecord.ConflictCapture) error {
	if capture.AddressBookID <= 0 || strings.TrimSpace(capture.Href) == "" ||
		capture.ExpectedMappingRevision <= 0 || strings.TrimSpace(capture.BaseLocalHash) == "" ||
		strings.TrimSpace(capture.LocalHash) == "" ||
		strings.TrimSpace(capture.BaseRemoteHash) == "" || strings.TrimSpace(capture.BaseRemoteETag) == "" {
		return carddavrecord.ErrInvalidPlan
	}
	if (!capture.LocalTombstone && len(capture.LocalBody) == 0) ||
		(!capture.RemoteTombstone && len(capture.RemoteBody) == 0) {
		return carddavrecord.ErrInvalidPlan
	}
	size := 0
	if !capture.LocalTombstone {
		size += len(capture.LocalBody)
	}
	if !capture.RemoteTombstone {
		size += len(capture.RemoteBody)
	}
	if size > carddavrecord.MaxConflictSnapshotBytes {
		return carddavrecord.ErrConflictTooLarge
	}
	return nil
}

func (s *Store) RecordCardDAVConflictContext(
	ctx context.Context, capture carddavrecord.ConflictCapture,
) (*carddavrecord.Conflict, error) {
	if err := validateCardDAVConflictCapture(capture); err != nil {
		return nil, err
	}
	var conflict *carddavrecord.Conflict
	err := s.withCardDAVWrite(ctx, "record CardDAV conflict", nil, func(tx *loggedTx) error {
		if err := s.lockCardDAVPublicationTargetTx(ctx, tx, capture.AddressBookID); err != nil {
			return err
		}
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}

		var err error
		conflict, err = s.recordCardDAVConflictTx(ctx, tx, capture, cardDAVConflictRecordOptions{preserveExistingLocalTombstone: true})
		return err
	})
	return conflict, err
}

type cardDAVConflictRecordOptions struct {
	deferParticipantCleanup        bool
	allowIntentTombstone           bool
	supersedePendingIntent         bool
	preserveExistingLocalTombstone bool
}

func (s *Store) recordCardDAVConflictTx(
	ctx context.Context, tx *loggedTx, capture carddavrecord.ConflictCapture,
	options cardDAVConflictRecordOptions,
) (*carddavrecord.Conflict, error) {
	var mappingID, revision int64
	var baseLocalHash, baseRemoteHash, baseRemoteETag string
	var personID sql.NullInt64
	var mappingStatus carddavrecord.MappingStatus
	if err := tx.QueryRowContext(ctx, `SELECT id, mapping_revision, local_hash,
		remote_semantic_hash, remote_etag, person_id, mapping_status FROM carddav_resources
		WHERE address_book_id = ? AND href = ?`+s.dialect.SelectForUpdate(),
		capture.AddressBookID, capture.Href).Scan(&mappingID, &revision, &baseLocalHash,
		&baseRemoteHash, &baseRemoteETag, &personID, &mappingStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, carddavrecord.ErrConflictStale
		}
		return nil, fmt.Errorf("lock CardDAV conflict mapping: %w", err)
	}
	if capture.ExpectedPersonID != 0 && (!personID.Valid || personID.Int64 != capture.ExpectedPersonID) {
		return nil, ErrCardDAVReviewStale
	}
	existing, existingErr := carddavrecord.ScanConflict(tx.QueryRowContext(ctx, `SELECT `+carddavrecord.ConflictColumns+` FROM carddav_conflicts WHERE address_book_id=? AND href=? AND status='unresolved'`, capture.AddressBookID, capture.Href))
	if existingErr == nil && len(existing.LocalMutationIntent) > 0 {
		// Keep the sync token unchanged until recovery settles this operation;
		// accepting the plan here would discard its new remote snapshot.
		return nil, carddavrecord.ErrPublicationPending
	}
	if existingErr != nil && !errors.Is(existingErr, sql.ErrNoRows) {
		return nil, existingErr
	}
	if !options.allowIntentTombstone && personID.Valid {
		pub, pubErr := carddavrecord.GetPublication(ctx, tx, personID.Int64, s.dialect.SelectForUpdate())
		if pubErr != nil && !errors.Is(pubErr, carddavrecord.ErrPublicationNotFound) {
			return nil, pubErr
		}
		if pub != nil && pub.PendingOperation != "" &&
			pub.AddressBookID == capture.AddressBookID && pub.Href == capture.Href {
			// Keep the sync token and mapping revision unchanged until recovery
			// settles this pending publication mutation.
			return nil, carddavrecord.ErrPublicationPending
		}
	}
	if revision != capture.ExpectedMappingRevision || baseLocalHash != capture.BaseLocalHash ||
		baseRemoteHash != capture.BaseRemoteHash || baseRemoteETag != capture.BaseRemoteETag ||
		mappingStatus != carddavrecord.MappingMapped {
		return nil, carddavrecord.ErrConflictStale
	}
	currentLocalHash := baseLocalHash
	localTombstone := !personID.Valid
	if personID.Valid {
		snapshot, err := s.loadPersonVCardSnapshotTx(ctx, tx, personID.Int64, capture.AddressBookID, capture.Href)
		if err != nil {
			return nil, err
		}
		currentLocalHash = snapshot.Fingerprint
	}
	preservedLocalTombstone := false
	if options.preserveExistingLocalTombstone && capture.LocalTombstone && !localTombstone {
		var existing bool
		err := tx.QueryRowContext(ctx, `SELECT local_tombstone FROM carddav_conflicts
			WHERE address_book_id = ? AND href = ? AND status = 'unresolved'`,
			capture.AddressBookID, capture.Href).Scan(&existing)
		preservedLocalTombstone = err == nil && existing
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("load existing CardDAV tombstone intent: %w", err)
		}
	}
	if preservedLocalTombstone {
		currentLocalHash = baseLocalHash
	}
	if (!options.allowIntentTombstone && !preservedLocalTombstone && localTombstone != capture.LocalTombstone) ||
		currentLocalHash != capture.LocalHash {
		return nil, carddavrecord.ErrConflictStale
	}
	var localInferenceRevision *int64
	if personID.Valid {
		state, err := s.getCardDAVInferenceExportStateTx(ctx, tx, personID.Int64)
		if err != nil {
			return nil, err
		}
		localInferenceRevision = &state.InferenceRevision
	}
	if existingErr == nil && (!options.supersedePendingIntent || existing.PendingOperation == "") &&
		existing.MappingRevision == revision && existing.BaseLocalHash == capture.BaseLocalHash &&
		existing.LocalHash == capture.LocalHash && existing.BaseRemoteHash == capture.BaseRemoteHash &&
		existing.BaseRemoteETag == capture.BaseRemoteETag && existing.RemoteETag == capture.RemoteETag &&
		existing.LocalTombstone == capture.LocalTombstone && existing.RemoteTombstone == capture.RemoteTombstone &&
		dbcore.EqualOptionalInt64(existing.LocalInferenceRevision, localInferenceRevision) &&
		(capture.LocalTombstone || bytes.Equal(existing.LocalBody, capture.LocalBody)) &&
		(capture.RemoteTombstone || bytes.Equal(existing.RemoteBody, capture.RemoteBody)) {
		return existing, nil
	}
	nextRevision := revision + 1
	result, err := tx.ExecContext(ctx, `UPDATE carddav_resources SET
		mapping_revision = ?, updated_at = `+s.dialect.Now()+`
		WHERE id = ? AND mapping_revision = ?`, nextRevision, mappingID, revision)
	if err != nil {
		return nil, fmt.Errorf("advance CardDAV conflict mapping fence: %w", err)
	}
	if affected, _ := result.RowsAffected(); affected != 1 {
		return nil, carddavrecord.ErrConflictStale
	}
	row := tx.QueryRowContext(ctx, `INSERT INTO carddav_conflicts (
		address_book_id, href, base_local_hash, local_hash, base_remote_hash,
		base_remote_etag, remote_etag, mapping_revision, local_body,
		remote_body, local_tombstone, remote_tombstone, local_inference_revision
	) VALUES (?, ?, ?, ?, ?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?)
	ON CONFLICT(address_book_id, href) WHERE status = 'unresolved' DO UPDATE SET
			review_revision = carddav_conflicts.review_revision + 1, approved_local_body_sha256 = NULL,
			approved_local_inference_revision = NULL, approved_conflict_revision = NULL, local_envelope_metadata = NULL,
		base_local_hash = excluded.base_local_hash,
		local_hash = excluded.local_hash, local_inference_revision = excluded.local_inference_revision,
		base_remote_hash = excluded.base_remote_hash,
		base_remote_etag = excluded.base_remote_etag,
		remote_etag = excluded.remote_etag,
		mapping_revision = excluded.mapping_revision,
		local_body = excluded.local_body,
		remote_body = excluded.remote_body,
		local_tombstone = excluded.local_tombstone,
		remote_tombstone = excluded.remote_tombstone,
		updated_at = `+s.dialect.Now()+`
	RETURNING `+carddavrecord.ConflictColumns,
		capture.AddressBookID, capture.Href, capture.BaseLocalHash, capture.LocalHash,
		capture.BaseRemoteHash, capture.BaseRemoteETag, capture.RemoteETag,
		nextRevision, nullableConflictBody(capture.LocalBody, capture.LocalTombstone),
		nullableConflictBody(capture.RemoteBody, capture.RemoteTombstone),
		capture.LocalTombstone, capture.RemoteTombstone, localInferenceRevision)
	conflict, err := carddavrecord.ScanConflict(row)
	if err != nil {
		return nil, fmt.Errorf("record CardDAV conflict: %w", err)
	}
	if options.supersedePendingIntent && conflict.PendingOperation != "" {
		conflict, err = carddavrecord.ScanConflict(tx.QueryRowContext(ctx, `UPDATE carddav_conflicts SET
			review_revision = review_revision + 1, approved_local_body_sha256 = NULL,
			approved_local_inference_revision = NULL, approved_conflict_revision = NULL, local_envelope_metadata = NULL,
			pending_operation = NULL, connection_generation = NULL, book_sync_revision = NULL,
			previous_mapping_revision = NULL, pending_started_at = NULL,
			updated_at = `+s.dialect.Now()+` WHERE id = ? AND status = 'unresolved'
			RETURNING `+carddavrecord.ConflictColumns, conflict.ID))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, carddavrecord.ErrConflictStale
		}
		if err != nil {
			return nil, fmt.Errorf("supersede refreshed CardDAV conflict intent: %w", err)
		}
	}
	if !options.deferParticipantCleanup {
		if err := s.cleanupCardDAVParticipantBindingsTx(ctx, tx); err != nil {
			return nil, err
		}
	}

	return conflict, nil
}

func nullableConflictBody(body []byte, tombstone bool) any {
	if tombstone {
		return nil
	}
	return body
}

// releaseRejectedCardDAVRenameTx handles keep-remote when the remote edit left
// a label-owned FN in place. If the display label has changed since that FN was
// rendered, the choice rejects the rename: dropping FN ownership lets rebase
// import the accepted FN instead of replaying the rename. Otherwise the label
// keeps owning FN so later renames still reach the card.
func (s *Store) releaseRejectedCardDAVRenameTx(
	ctx context.Context, tx *loggedTx, personID int64, envelope *vcard.ResourceEnvelope,
) error {
	var displayName sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT display_name FROM persons WHERE id = ?`, personID).Scan(&displayName); err != nil {
		return fmt.Errorf("load display label for CardDAV keep-remote: %w", err)
	}
	label := strings.TrimSpace(displayName.String)
	renamed := false
	for _, owner := range envelope.NativeMappings {
		if !cardDAVScalarFullNameMapping(owner, envelope.SourceRef, personID) {
			continue
		}
		index := slices.IndexFunc(envelope.PropertyTree, func(occurrence vcard.PropertyOccurrence) bool {
			return occurrence.Identity.Equal(owner.Identity)
		})
		if index < 0 {
			renamed = true
			continue
		}
		value, err := vcard.FullNameValue(envelope.RenderMetadata.StoredVersion, envelope.PropertyTree[index].Property)
		if err != nil {
			return fmt.Errorf("decode retained CardDAV FN: %w", err)
		}
		renamed = renamed || strings.TrimSpace(value) != label
	}
	for _, occurrence := range envelope.PropertyTree {
		if strings.EqualFold(occurrence.Property.Name, "FN") && occurrence.GeneratedFullName && label != "" {
			renamed = true
		}
	}
	if !renamed {
		return nil
	}
	for index := range envelope.PropertyTree {
		if strings.EqualFold(envelope.PropertyTree[index].Property.Name, "FN") {
			envelope.PropertyTree[index].GeneratedFullName = false
		}
		envelope.PropertyTree[index].GeneratedName = false
	}
	envelope.NativeMappings = slices.DeleteFunc(envelope.NativeMappings, func(owner vcard.NativeMapping) bool {
		return cardDAVScalarFullNameMapping(owner, envelope.SourceRef, personID)
	})
	envelope.Residue = vcard.ResidueWithMappings(envelope.PropertyTree, envelope.NativeMappings)
	return nil
}

func (s *Store) ResolveCardDAVConflictRemoteContext(
	ctx context.Context, input CardDAVConflictRemoteResolution,
) (*carddavrecord.Conflict, error) {
	if input.ConflictID <= 0 || input.ExpectedMappingRevision <= 0 {
		return nil, carddavrecord.ErrInvalidPlan
	}
	identity, err := carddavrecord.GetConflictIdentity(ctx, s.db, input.ConflictID)
	if err != nil {
		return nil, err
	}
	if s.cardDAVConflictResolveSnapshotHook != nil {
		s.cardDAVConflictResolveSnapshotHook()
	}
	var resolved *carddavrecord.Conflict
	err = s.withCardDAVWrite(ctx, "resolve CardDAV conflict remotely", nil, func(tx *loggedTx) error {
		book, err := carddavrecord.LockConflictBook(ctx, tx, identity.AddressBookID, s.dialect.SelectForUpdate())
		if err != nil {
			return err
		}
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}
		mapping, err := carddavrecord.FindResource(ctx, tx, identity.AddressBookID, identity.Href, s.dialect.SelectForUpdate())
		if err != nil || mapping.MappingRevision != input.ExpectedMappingRevision {
			return carddavrecord.ErrConflictStale
		}
		if input.ExpectedPersonID != 0 && (mapping.PersonID == nil || *mapping.PersonID != input.ExpectedPersonID) {
			return ErrCardDAVReviewStale
		}
		conflict, err := carddavrecord.GetConflict(ctx, tx, input.ConflictID, s.dialect.SelectForUpdate())
		if err != nil {
			if errors.Is(err, carddavrecord.ErrConflictNotFound) {
				return carddavrecord.ErrConflictStale
			}
			return err
		}
		if conflict.Status != carddavrecord.ConflictUnresolved ||
			conflict.AddressBookID != identity.AddressBookID || conflict.Href != identity.Href ||
			conflict.MappingRevision != input.ExpectedMappingRevision ||
			!carddavrecord.ReviewRevisionMatches(conflict, input.ExpectedReviewRevision) ||
			mapping.AddressBookID != conflict.AddressBookID || mapping.Href != conflict.Href {
			return carddavrecord.ErrConflictStale
		}
		if len(conflict.LocalMutationIntent) > 0 {
			return carddavrecord.ErrPublicationPending
		}
		publicationPersonID := mapping.PersonID
		if input.RemoteTombstone != conflict.RemoteTombstone {
			return carddavrecord.ErrConflictStale
		}
		if input.RemoteTombstone {
			removed, err := s.removeCardDAVResourceTx(ctx, tx, conflict.AddressBookID, conflict.Href)
			if err != nil {
				return err
			}
			if !removed {
				return carddavrecord.ErrConflictStale
			}
		} else {
			if input.Remote.Href != conflict.Href || input.Remote.RemoteETag != conflict.RemoteETag ||
				!bytes.Equal(input.Remote.RemoteBody, conflict.RemoteBody) || input.Remote.SemanticHash == "" {
				return carddavrecord.ErrConflictStale
			}
			var preparedEnvelope *vcard.ResourceEnvelope
			if mapping.PersonID != nil {
				envelope, dropped, err := s.prepareCardDAVEnvelopeTx(ctx, tx, book.ID, *mapping.PersonID, input.Remote)
				if err != nil {
					return err
				}
				if err := s.releaseRejectedCardDAVRenameTx(ctx, tx, *mapping.PersonID, &envelope); err != nil {
					return err
				}
				unsafe, err := s.cardDAVRebaseDisplacesOwnerTx(ctx, tx, book.ID, *mapping.PersonID, input.Remote.Href, envelope, dropped)
				if err != nil {
					return err
				}
				if unsafe {
					return fmt.Errorf("%w: %w", carddavrecord.ErrRemoteProtected, vcard.ErrResourceOwnershipMismatch)
				}
				publication, publicationErr := carddavrecord.GetPublication(ctx, tx, *mapping.PersonID, "")
				if publicationErr != nil && !errors.Is(publicationErr, carddavrecord.ErrPublicationNotFound) {
					return publicationErr
				}
				if publicationErr == nil && publication.AddressBookID == book.ID && publication.Href == input.Remote.Href {
					publicationEnvelope := envelope
					publicationEnvelope.RenderMetadata.RenderRequired = true
					if _, err := publicationEnvelope.PrepareCanonicalRender(); err != nil {
						return fmt.Errorf("%w: %w", carddavrecord.ErrRemoteInvalid, err)
					}
				}
				preparedEnvelope = &envelope
				if _, err := tx.ExecContext(ctx, `UPDATE carddav_resources SET owns_display_name = TRUE
					WHERE id = ? AND EXISTS (SELECT 1 FROM persons WHERE id = ? AND display_name IS NULL)
					AND EXISTS (SELECT 1 FROM person_names WHERE `+carddavrecord.ImportedSourceFilter+` AND name_kind = ?)`,
					mapping.ID, *mapping.PersonID, *mapping.PersonID, ProvenanceCardDAVImport,
					fmt.Sprintf("carddav:%d", book.ID), mapping.Href, PersonNameFormatted); err != nil {
					return fmt.Errorf("accept remote ownership of cleared imported display name: %w", err)
				}
			}
			// Restore publishing before applyCardDAVResourceTx hashes the local
			// projection so it includes the book's enabled chat handles.
			if publicationPersonID != nil {
				if _, err := tx.ExecContext(ctx, `UPDATE carddav_publications SET
					desired = TRUE, pending_operation = NULL, outgoing_body = NULL,
					approved_body_sha256 = NULL, approved_inference_revision = NULL,
					approved_mutation_revision = NULL, outgoing_envelope_metadata = NULL,
					outgoing_semantic_hash = NULL, local_hash = NULL, remote_etag = NULL,
					connection_generation = NULL, book_sync_revision = NULL,
					mapping_revision = NULL, previous_mapping_revision = NULL,
					create_recovery_used = FALSE, pending_started_at = NULL,
					updated_at = `+s.dialect.Now()+` WHERE person_id = ? AND address_book_id=? AND href=?`,
					*publicationPersonID, conflict.AddressBookID, conflict.Href); err != nil {
					return fmt.Errorf("retain CardDAV remote publication choice: %w", err)
				}
			}
			_, changed, err := s.applyCardDAVResourceTx(ctx, tx, book, input.Remote, false, preparedEnvelope, cardDAVRebaseAcceptRemote, &cardDAVParticipantHolders{})
			if err != nil {
				return err
			}
			if !changed {
				return carddavrecord.ErrConflictStale
			}
		}
		resolved, err = s.resolveCardDAVConflictAuditTx(ctx, tx, s.dialect, conflict.ID,
			carddavrecord.ResolutionKeepRemote)
		return err
	})
	return resolved, err
}

func (s *Store) ResolveCardDAVConflictLocalTombstoneContext(
	ctx context.Context, conflictID, expectedMappingRevision int64, expectedReviewRevision *int64,
) (*carddavrecord.Conflict, error) {
	if conflictID <= 0 || expectedMappingRevision <= 0 {
		return nil, carddavrecord.ErrInvalidPlan
	}
	identity, err := carddavrecord.GetConflictIdentity(ctx, s.db, conflictID)
	if err != nil {
		return nil, err
	}
	var resolved *carddavrecord.Conflict
	err = s.withCardDAVWrite(ctx, "resolve CardDAV local tombstone", nil, func(tx *loggedTx) error {
		if _, err := carddavrecord.LockConflictBook(ctx, tx, identity.AddressBookID, s.dialect.SelectForUpdate()); err != nil {
			return err
		}
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}
		mapping, err := carddavrecord.FindResource(ctx, tx, identity.AddressBookID, identity.Href, s.dialect.SelectForUpdate())
		if err != nil || mapping.MappingRevision != expectedMappingRevision {
			return carddavrecord.ErrConflictStale
		}
		conflict, err := carddavrecord.GetConflict(ctx, tx, conflictID, s.dialect.SelectForUpdate())
		if err != nil {
			if errors.Is(err, carddavrecord.ErrConflictNotFound) {
				return carddavrecord.ErrConflictStale
			}
			return err
		}
		if conflict.Status != carddavrecord.ConflictUnresolved || !conflict.LocalTombstone ||
			conflict.AddressBookID != identity.AddressBookID || conflict.Href != identity.Href ||
			conflict.MappingRevision != expectedMappingRevision ||
			!carddavrecord.ReviewRevisionMatches(conflict, expectedReviewRevision) ||
			mapping.AddressBookID != conflict.AddressBookID || mapping.Href != conflict.Href {
			return carddavrecord.ErrConflictStale
		}
		if err := carddavrecord.ValidateTombstoneMapping(ctx, tx, conflict, mapping, s.dialect.SelectForUpdate()); err != nil {
			return err
		}
		resolved, err = s.completeCardDAVConflictLocalTombstoneTx(ctx, tx, conflict, mapping)
		return err
	})
	return resolved, err
}

func (s *Store) resolveCardDAVConflictAuditTx(
	ctx context.Context, tx *loggedTx, dialect Dialect, id int64,
	resolution carddavrecord.ConflictResolution,
) (*carddavrecord.Conflict, error) {
	if resolution != carddavrecord.ResolutionKeepLocal && resolution != carddavrecord.ResolutionKeepRemote {
		return nil, carddavrecord.ErrConflictResolution
	}
	conflict, err := carddavrecord.ScanConflict(tx.QueryRowContext(ctx, `UPDATE carddav_conflicts SET
			review_revision = review_revision + 1, approved_local_body_sha256 = NULL,
			approved_local_inference_revision = NULL, approved_conflict_revision = NULL, local_envelope_metadata = NULL,
		status = 'resolved', resolution = ?, resolved_at = `+dialect.Now()+`,
		pending_operation = NULL, connection_generation = NULL, book_sync_revision = NULL,
		previous_mapping_revision = NULL, pending_started_at = NULL,
		updated_at = `+dialect.Now()+`
		WHERE id = ? AND status = 'unresolved' RETURNING `+carddavrecord.ConflictColumns,
		resolution, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, carddavrecord.ErrConflictStale
	}
	if err != nil {
		return nil, fmt.Errorf("resolve CardDAV conflict audit: %w", err)
	}
	if err := s.cleanupCardDAVParticipantBindingsTx(ctx, tx); err != nil {
		return nil, err
	}

	return conflict, nil
}

// demoteCardDAVCreateCollisionTx retires unaccepted collision evidence before
// a rejected or oversized create intent is cleared. Callers hold account/book,
// identity and person locks in that order.
func (s *Store) demoteCardDAVCreateCollisionTx(ctx context.Context, tx *loggedTx, current *carddavrecord.Publication, resource *carddavrecord.Resource) error {
	if current.MappingRevision <= 0 || current.PreviousMappingRevision != current.MappingRevision ||
		resource.RemoteSemanticHash == current.OutgoingSemanticHash {
		return carddavrecord.ErrConflictStale
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM identity_match_candidates
		WHERE (left_kind = ? AND left_id = ?) OR (right_kind = ? AND right_id = ?)`,
		IdentityMatchCardDAVResource, resource.ID, IdentityMatchCardDAVResource, resource.ID); err != nil {
		return fmt.Errorf("delete oversized CardDAV create collision candidates: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM vcard_resource_envelopes
		WHERE source_ref = ? AND source_resource_uid = ?`,
		fmt.Sprintf("carddav:%d", current.AddressBookID), current.Href); err != nil {
		return fmt.Errorf("delete oversized CardDAV create collision envelope: %w", err)
	}
	result, err := tx.ExecContext(ctx, `UPDATE carddav_resources SET
		local_hash = remote_semantic_hash, mapping_status = ?,
		mapping_revision = mapping_revision + 1, governance = ?,
		person_id = NULL, person_revision_at_bind = NULL,
		updated_at = `+s.dialect.Now()+`
		WHERE id = ? AND person_id = ? AND mapping_revision = ?`,
		carddavrecord.MappingUnbound, carddavrecord.GovernanceNone, resource.ID,
		current.PersonID, current.MappingRevision)
	if err != nil {
		return fmt.Errorf("demote oversized CardDAV create collision: %w", err)
	}
	if affected, _ := result.RowsAffected(); affected != 1 {
		return carddavrecord.ErrConflictStale
	}
	return s.cleanupCardDAVParticipantBindingsTx(ctx, tx)
}

// rollbackCardDAVCreateFenceTx distinguishes a fenced conditional-create
// collision from a keep-local recreation. A collision records the same
// mapping revision as both fences and must be demoted; a recreation advances
// the existing mapping fence and should restore its previous revision. A
// recovered conflict intent may already have equal fences after an earlier
// rollback, so its durable conflict ID makes that state a no-op.
func (s *Store) rollbackCardDAVCreateFenceTx(
	ctx context.Context, tx *loggedTx, current *carddavrecord.Publication, resource *carddavrecord.Resource,
	resolutionConflictID int64,
) error {
	if current.MappingRevision == current.PreviousMappingRevision {
		if resolutionConflictID > 0 {
			return nil
		}
		return s.demoteCardDAVCreateCollisionTx(ctx, tx, current, resource)
	}
	if current.PreviousMappingRevision <= 0 || current.MappingRevision != current.PreviousMappingRevision+1 {
		return carddavrecord.ErrConflictStale
	}
	result, err := tx.ExecContext(ctx, `UPDATE carddav_resources SET
		mapping_revision = ?, updated_at = `+s.dialect.Now()+`
		WHERE id = ? AND address_book_id = ? AND person_id = ? AND href = ? AND mapping_revision = ?`,
		current.PreviousMappingRevision, resource.ID, current.AddressBookID, current.PersonID,
		current.Href, current.MappingRevision)
	if err != nil {
		return fmt.Errorf("restore CardDAV create mapping fence: %w", err)
	}
	if affected, _ := result.RowsAffected(); affected != 1 {
		return carddavrecord.ErrConflictStale
	}
	return nil
}
