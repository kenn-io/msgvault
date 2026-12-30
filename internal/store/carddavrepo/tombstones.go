package carddavrepo

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/dbcore"
)

func (r *Repository) PrepareConflictTombstone(
	ctx context.Context, conflictID, expectedMappingRevision int64, expectedReviewRevision *int64,
	remote carddavrecord.RemoteResource,
) (*carddavrecord.Publication, error) {
	if conflictID <= 0 || expectedMappingRevision <= 0 || strings.TrimSpace(remote.Href) == "" ||
		strings.TrimSpace(remote.RemoteETag) == "" || remote.RemoteETag == "*" ||
		len(remote.RemoteBody) == 0 || strings.TrimSpace(remote.SemanticHash) == "" {
		return nil, carddavrecord.ErrInvalidPlan
	}
	if len(remote.RemoteBody) > carddavrecord.MaxConflictSnapshotBytes {
		return nil, carddavrecord.ErrConflictTooLarge
	}
	identity, err := carddavrecord.GetConflictIdentity(ctx, r.core, conflictID)
	if err != nil {
		return nil, err
	}
	if r.prepareTombstoneHook != nil {
		r.prepareTombstoneHook()
	}
	var prepared *carddavrecord.Publication
	err = r.core.Write(ctx, "prepare CardDAV local tombstone", func(tx dbcore.Tx) error {
		var generation int64
		if err := tx.QueryRowContext(ctx, `SELECT connection_generation FROM carddav_accounts
			WHERE id = (SELECT account_id FROM carddav_address_books WHERE id = ?)`+r.core.SelectForUpdate(), identity.AddressBookID).Scan(&generation); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return carddavrecord.ErrNoWriteTarget
			}
			return err
		}
		book, err := carddavrecord.LockConflictBook(ctx, tx, identity.AddressBookID, r.core.SelectForUpdate())
		if err != nil {
			return err
		}
		if err := tx.LockIdentityMutation(ctx); err != nil {
			return err
		}
		mapping, err := carddavrecord.FindResource(ctx, tx, identity.AddressBookID, identity.Href, r.core.SelectForUpdate())
		if errors.Is(err, carddavrecord.ErrResourceNotFound) {
			return carddavrecord.ErrConflictStale
		}
		if err != nil {
			return err
		}
		conflict, err := carddavrecord.GetConflict(ctx, tx, conflictID, r.core.SelectForUpdate())
		if errors.Is(err, carddavrecord.ErrConflictNotFound) {
			return carddavrecord.ErrConflictStale
		}
		if err != nil {
			return err
		}
		if conflict.Status != carddavrecord.ConflictUnresolved || !conflict.LocalTombstone ||
			conflict.RemoteTombstone || conflict.AddressBookID != identity.AddressBookID ||
			conflict.Href != identity.Href || remote.Href != identity.Href ||
			conflict.MappingRevision != expectedMappingRevision ||
			!carddavrecord.ReviewRevisionMatches(conflict, expectedReviewRevision) ||
			mapping.AddressBookID != conflict.AddressBookID || mapping.Href != conflict.Href ||
			mapping.MappingRevision != expectedMappingRevision {
			return carddavrecord.ErrConflictStale
		}
		if err := carddavrecord.ValidateTombstoneMapping(ctx, tx, conflict, mapping, r.core.SelectForUpdate()); err != nil {
			return err
		}
		if conflict.PendingOperation != "" {
			if _, err := carddavrecord.ValidatePendingTombstone(ctx, tx, conflict, r.core.SelectForUpdate()); err != nil {
				return err
			}
			prepared = publicationFromConflict(conflict)
			prepared.RecoveryOnly = true
			return nil
		}
		if conflict.RemoteChanged(remote.RemoteETag, false) {
			return carddavrecord.ErrConflictStale
		}
		if !carddavrecord.BookAllowsMutation(book, carddavrecord.MutationDelete) {
			return carddavrecord.ErrNoWriteTarget
		}
		nextRevision := mapping.MappingRevision + 1
		result, err := tx.ExecContext(ctx, `UPDATE carddav_resources SET
			mapping_revision = ?, updated_at = `+r.core.Now()+`
			WHERE id = ? AND mapping_revision = ?`, nextRevision, mapping.ID, mapping.MappingRevision)
		if err != nil {
			return fmt.Errorf("advance keep-local tombstone mapping fence: %w", err)
		}
		if affected, _ := result.RowsAffected(); affected != 1 {
			return carddavrecord.ErrConflictStale
		}
		now := time.Now().UTC()
		row := tx.QueryRowContext(ctx, `UPDATE carddav_conflicts SET
			review_revision = review_revision + 1, approved_local_body_sha256 = NULL,
			approved_local_inference_revision = NULL, approved_conflict_revision = NULL, local_envelope_metadata = NULL,
			remote_etag = ?, remote_body = ?, remote_tombstone = FALSE,
			mapping_revision = ?, pending_operation = ?, connection_generation = ?,
			book_sync_revision = ?, previous_mapping_revision = ?, pending_started_at = ?,
			updated_at = `+r.core.Now()+`
			WHERE id = ? AND status = 'unresolved' AND mapping_revision = ?
			RETURNING `+carddavrecord.ConflictColumns,
			remote.RemoteETag, remote.RemoteBody, nextRevision, carddavrecord.MutationDelete,
			generation, book.SyncRevision, mapping.MappingRevision, now,
			conflict.ID, conflict.MappingRevision)
		conflict, err = carddavrecord.ScanConflict(row)
		if errors.Is(err, sql.ErrNoRows) {
			return carddavrecord.ErrConflictStale
		}
		if err != nil {
			return fmt.Errorf("persist keep-local tombstone intent: %w", err)
		}
		prepared = publicationFromConflict(conflict)
		return nil
	})
	return prepared, err
}

func (r *Repository) RefreshConflictMutationFence(
	ctx context.Context, conflictID int64, expectedReviewRevision *int64,
) (*carddavrecord.Publication, error) {
	var refreshed *carddavrecord.Publication
	err := r.core.Write(ctx, "refresh CardDAV conflict mutation fence", func(tx dbcore.Tx) error {
		conflict, err := carddavrecord.GetConflict(ctx, tx, conflictID, r.core.SelectForUpdate())
		if err != nil {
			return err
		}
		if !carddavrecord.ReviewRevisionMatches(conflict, expectedReviewRevision) {
			return carddavrecord.ErrConflictStale
		}
		mapping, err := carddavrecord.ValidatePendingTombstone(ctx, tx, conflict, r.core.SelectForUpdate())
		if err != nil {
			return err
		}
		var generation, bookRevision int64
		if err := tx.QueryRowContext(ctx, `SELECT connection_generation FROM carddav_accounts
			WHERE id = (SELECT account_id FROM carddav_address_books WHERE id = ?)`, conflict.AddressBookID).Scan(&generation); err != nil {
			return err
		}
		if generation != conflict.ConnectionGeneration {
			return carddavrecord.ErrStalePlan
		}
		if err := tx.QueryRowContext(ctx, `SELECT sync_revision FROM carddav_address_books
			WHERE id = ?`, conflict.AddressBookID).Scan(&bookRevision); err != nil {
			return err
		}
		row := tx.QueryRowContext(ctx, `UPDATE carddav_conflicts SET
			review_revision = review_revision + 1, approved_local_body_sha256 = NULL,
			approved_local_inference_revision = NULL, approved_conflict_revision = NULL, local_envelope_metadata = NULL,
			book_sync_revision = ?, mapping_revision = ?, updated_at = `+r.core.Now()+`
			WHERE id = ? AND status = 'unresolved' AND pending_operation = ?
			RETURNING `+carddavrecord.ConflictColumns,
			bookRevision, mapping.MappingRevision, conflict.ID, carddavrecord.MutationDelete)
		conflict, err = carddavrecord.ScanConflict(row)
		if errors.Is(err, sql.ErrNoRows) {
			return carddavrecord.ErrConflictStale
		}
		if err != nil {
			return err
		}
		refreshed = publicationFromConflict(conflict)
		refreshed.RecoveryOnly = true
		return nil
	})
	return refreshed, err
}

func (r *Repository) ResetConflictTombstone(
	ctx context.Context, conflictID int64, remote carddavrecord.RemoteResource,
) (*carddavrecord.Conflict, error) {
	if conflictID <= 0 || remote.Href == "" || remote.RemoteETag == "" ||
		len(remote.RemoteBody) == 0 || remote.SemanticHash == "" {
		return nil, carddavrecord.ErrInvalidPlan
	}
	if len(remote.RemoteBody) > carddavrecord.MaxConflictSnapshotBytes {
		return nil, carddavrecord.ErrConflictTooLarge
	}
	var reset *carddavrecord.Conflict
	err := r.core.Write(ctx, "reset CardDAV local tombstone", func(tx dbcore.Tx) error {
		conflict, err := carddavrecord.GetConflict(ctx, tx, conflictID, r.core.SelectForUpdate())
		if err != nil {
			return err
		}
		mapping, err := carddavrecord.ValidatePendingTombstone(ctx, tx, conflict, r.core.SelectForUpdate())
		if err != nil || remote.Href != conflict.Href {
			return carddavrecord.ErrConflictStale
		}
		result, err := tx.ExecContext(ctx, `UPDATE carddav_resources SET
			mapping_revision = ?, updated_at = `+r.core.Now()+`
			WHERE id = ? AND mapping_revision = ?`,
			conflict.PreviousMappingRevision, mapping.ID, conflict.MappingRevision)
		if err != nil {
			return fmt.Errorf("restore keep-local tombstone mapping fence: %w", err)
		}
		if affected, _ := result.RowsAffected(); affected != 1 {
			return carddavrecord.ErrConflictStale
		}
		row := tx.QueryRowContext(ctx, `UPDATE carddav_conflicts SET
			review_revision = review_revision + 1, approved_local_body_sha256 = NULL,
			approved_local_inference_revision = NULL, approved_conflict_revision = NULL, local_envelope_metadata = NULL,
			remote_etag = ?, remote_body = ?, remote_tombstone = FALSE,
			mapping_revision = previous_mapping_revision, pending_operation = NULL,
			connection_generation = NULL, book_sync_revision = NULL,
			previous_mapping_revision = NULL, pending_started_at = NULL,
			updated_at = `+r.core.Now()+` WHERE id = ? AND status = 'unresolved'
			RETURNING `+carddavrecord.ConflictColumns,
			remote.RemoteETag, remote.RemoteBody, conflict.ID)
		reset, err = carddavrecord.ScanConflict(row)
		if errors.Is(err, sql.ErrNoRows) {
			return carddavrecord.ErrConflictStale
		}
		return err
	})
	return reset, err
}

// RollbackConflictMutation clears a definitively rejected
// keep-local tombstone and restores its mapping fence without changing the
// canonical remote snapshot retained by the unresolved conflict.
func (r *Repository) RollbackConflictMutation(
	ctx context.Context, pending *carddavrecord.Publication,
) error {
	if pending == nil || pending.ResolutionConflictID <= 0 ||
		pending.PendingOperation != carddavrecord.MutationDelete {
		return carddavrecord.ErrInvalidPlan
	}
	return r.core.Write(ctx, "roll back CardDAV conflict mutation", func(tx dbcore.Tx) error {
		conflict, err := carddavrecord.GetConflict(ctx, tx, pending.ResolutionConflictID,
			r.core.SelectForUpdate())
		if err != nil {
			return err
		}
		mapping, err := carddavrecord.ValidatePendingTombstone(ctx, tx, conflict, r.core.SelectForUpdate())
		if err != nil || conflict.MappingRevision != pending.MappingRevision ||
			conflict.PreviousMappingRevision != pending.PreviousMappingRevision {
			return carddavrecord.ErrConflictStale
		}
		result, err := tx.ExecContext(ctx, `UPDATE carddav_resources SET
			mapping_revision = ?, updated_at = `+r.core.Now()+`
			WHERE id = ? AND mapping_revision = ?`,
			conflict.PreviousMappingRevision, mapping.ID, conflict.MappingRevision)
		if err != nil {
			return fmt.Errorf("restore rejected keep-local tombstone mapping fence: %w", err)
		}
		if affected, _ := result.RowsAffected(); affected != 1 {
			return carddavrecord.ErrConflictStale
		}
		result, err = tx.ExecContext(ctx, `UPDATE carddav_conflicts SET
			review_revision = review_revision + 1, approved_local_body_sha256 = NULL,
			approved_local_inference_revision = NULL, approved_conflict_revision = NULL, local_envelope_metadata = NULL,
			mapping_revision = previous_mapping_revision, pending_operation = NULL,
			connection_generation = NULL, book_sync_revision = NULL,
			previous_mapping_revision = NULL, pending_started_at = NULL,
			updated_at = `+r.core.Now()+`
			WHERE id = ? AND status = 'unresolved' AND pending_operation = ?`,
			conflict.ID, carddavrecord.MutationDelete)
		if err != nil {
			return err
		}
		if affected, _ := result.RowsAffected(); affected != 1 {
			return carddavrecord.ErrConflictStale
		}
		return nil
	})
}

func publicationFromConflict(conflict *carddavrecord.Conflict) *carddavrecord.Publication {
	return &carddavrecord.Publication{
		Desired: false, AddressBookID: conflict.AddressBookID, Href: conflict.Href,
		PendingOperation: conflict.PendingOperation, RemoteETag: conflict.RemoteETag,
		ConnectionGeneration: conflict.ConnectionGeneration, BookSyncRevision: conflict.BookSyncRevision,
		MappingRevision: conflict.MappingRevision, PreviousMappingRevision: conflict.PreviousMappingRevision,
		PendingStartedAt: conflict.PendingStartedAt, ResolutionConflictID: conflict.ID,
	}
}
