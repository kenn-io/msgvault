package activityrepo

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/store/dbcore"
)

const projectionPendingQuery = `SELECT CASE WHEN ` + activityrecord.ProjectionPendingSQL + ` THEN 1 ELSE 0 END`

const (
	contactBatchDefault = 500
)

// MarkContactStateDirtyContext invalidates existing contact-state rows for the
// selected people. People without a computed row are intentionally a no-op.
func (r *Repository) MarkContactStateDirtyContext(
	ctx context.Context,
	personIDs ...int64,
) error {
	return r.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if err := tx.LockIdentityMutation(ctx); err != nil {
			return err
		}
		return activityrecord.MarkContactsDirty(ctx, tx, personIDs...)
	})
}

// MarkAllContactStateDirtyContext invalidates every existing contact-state
// row. It does not create rows for people without computed state.
func (r *Repository) MarkAllContactStateDirtyContext(ctx context.Context) error {
	return r.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if err := tx.LockIdentityMutation(ctx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE person_contact_state
			SET dirty_at = COALESCE(dirty_at, %s)
		`, tx.Now())); err != nil {
			return fmt.Errorf("mark all contact state dirty: %w", err)
		}
		return nil
	})
}

// StaleContactStatePersonsContext returns people whose stored contact state is
// explicitly dirty, stamped against an older identity epoch, or missing even
// though direct activity evidence exists.
func (r *Repository) StaleContactStatePersonsContext(
	ctx context.Context,
	limit int,
) ([]int64, error) {
	if limit <= 0 {
		limit = contactBatchDefault
	}
	var personIDs []int64
	err := r.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if err := tx.LockIdentityMutation(ctx); err != nil {
			return err
		}
		identityRevision, err := dbcore.IdentityRevision(ctx, tx)
		if err != nil {
			return err
		}
		accountRevision, err := dbcore.AccountIdentityRevision(ctx, tx)
		if err != nil {
			return err
		}
		// Walk people in ID order so LIMIT can stop the scan. Only people
		// without state need a probe for eligible direct evidence.
		rows, err := tx.QueryContext(ctx, `
			SELECT p.id
			FROM persons p LEFT JOIN person_contact_state pcs ON pcs.person_id = p.id
			WHERE pcs.dirty_at IS NOT NULL
			   OR pcs.identity_revision <> ?
			   OR pcs.account_identity_revision <> ?
			   OR (pcs.person_id IS NULL AND EXISTS (
					SELECT 1 FROM activity_event_persons aep
					WHERE aep.person_id = p.id AND aep.evidence = 'direct'
					  AND `+r.rules.EventEligible+`
			   ))
			ORDER BY p.id
			LIMIT ?
		`, identityRevision, accountRevision, limit)
		if err != nil {
			return fmt.Errorf("select stale contact state: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var personID int64
			if err := rows.Scan(&personID); err != nil {
				return fmt.Errorf("scan stale contact person: %w", err)
			}
			personIDs = append(personIDs, personID)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate stale contact people: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("close stale contact people: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return personIDs, nil
}

// RecomputeContactStateContext authoritatively rebuilds selected people from
// the spine. A reconciled same-epoch pass clears dirtiness; otherwise the
// rebuilt facts remain explicitly stale.
func (r *Repository) RecomputeContactStateContext(
	ctx context.Context,
	personIDs []int64,
	revisions activityrecord.Revisions,
) error {
	if len(personIDs) == 0 {
		return nil
	}
	unique := make(map[int64]struct{}, len(personIDs))
	for _, personID := range personIDs {
		if personID <= 0 {
			return fmt.Errorf("%w: contact person id must be positive",
				activityrecord.ErrInvalid)
		}
		unique[personID] = struct{}{}
	}
	return r.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if err := tx.LockIdentityMutation(ctx); err != nil {
			return err
		}
		identity, err := dbcore.IdentityRevision(ctx, tx)
		if err != nil {
			return err
		}
		account, err := dbcore.AccountIdentityRevision(ctx, tx)
		if err != nil {
			return err
		}
		if identity != revisions.IdentityRevision ||
			account != revisions.AccountIdentityRevision {
			return &ErrProjectionStale{Reason: "identity epoch changed"}
		}
		// A change may be queued after this check and before the commit. Readers
		// treat a contact as stale while anything is queued, so it is never
		// reported as current before that change is projected.
		var pending int64
		if err := tx.QueryRowContext(ctx, projectionPendingQuery).Scan(&pending); err != nil {
			return fmt.Errorf("count pending activity projections: %w", err)
		}
		if pending > 0 {
			return &ErrProjectionStale{
				Reason: "activity projection queue is not drained",
			}
		}
		personIDs := slices.Sorted(maps.Keys(unique))
		if err := activityrecord.LockContactPersons(ctx, tx, r.contactLockChunk, personIDs); err != nil {
			return err
		}
		reconciled, err := activityrecord.EpochReconciled(ctx, tx, revisions)
		if err != nil {
			return err
		}
		for _, personID := range personIDs {
			if err := activityrecord.RecomputeContact(
				ctx, tx, r.rules, personID, revisions, reconciled); err != nil {
				return err
			}
		}
		return nil
	})
}
